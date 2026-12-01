package runnerfollow

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jedwards1230/earmark/internal/db"
	elog "github.com/jedwards1230/earmark/internal/log"
)

func sp(s string) *string { return &s }

func TestReleaseTag(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"0.50.28", "v0.50.28", true}, // the release workflow's VERSION (image tag)
		{"v0.50.28", "v0.50.28", true},
		{" 1.2.3\n", "v1.2.3", true},
		{"10.0.0", "v10.0.0", true},
		{"dev", "", false},
		{"", "", false},
		{"unknown", "", false},
		{"0.50.28-dirty", "", false},
		{"v0.50.28-rc.1", "", false},
		{"0.50", "", false},
		{"01.2.3", "", false},
		{"vv1.2.3", "", false},
		{"9f1c2d3e4b5a69788796a5b4c3d2e1f001122334", "", false}, // a SHA is never the server's follow tag
		{"18446744073709551615.0.0", "v18446744073709551615.0.0", true}, // max uint64 still compares
		{"18446744073709551616.0.0", "", false},                         // overflows uint64: newer could never compare it
		{"v1.99999999999999999999.0", "", false},
		{"1.2.99999999999999999999", "", false},
	} {
		t.Run(tc.in, func(t *testing.T) {
			got, ok := ReleaseTag(tc.in)
			if got != tc.want || ok != tc.ok {
				t.Errorf("ReleaseTag(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestDecide(t *testing.T) {
	follow, operator := sp(db.RunnerVersionSourceFollow), sp(db.RunnerVersionSourceOperator)
	for _, tc := range []struct {
		name string
		tag  string
		cur  db.RunnerDesired
		want bool
	}{
		{"nothing requested", "v1.2.0", db.RunnerDesired{}, true},
		{"cleared (empty, stale source)", "v1.2.0", db.RunnerDesired{Version: sp(""), Source: follow}, true},
		{"operator SHA wins", "v1.2.0", db.RunnerDesired{Version: sp("9f1c2d3e4b5a69788796a5b4c3d2e1f001122334"), Source: operator}, false},
		{"operator older tag wins", "v1.2.0", db.RunnerDesired{Version: sp("v1.0.0"), Source: operator}, false},
		{"operator same tag stays operator's", "v1.2.0", db.RunnerDesired{Version: sp("v1.2.0"), Source: operator}, false},
		{"legacy NULL source is an operator's", "v1.2.0", db.RunnerDesired{Version: sp("v1.0.0")}, false},
		{"own target already requested", "v1.2.0", db.RunnerDesired{Version: sp("v1.2.0"), Source: follow}, false},
		{"own target, newer server", "v1.3.0", db.RunnerDesired{Version: sp("v1.2.0"), Source: follow}, true},
		{"own target, newer patch", "v1.2.10", db.RunnerDesired{Version: sp("v1.2.9"), Source: follow}, true},
		{"own target, newer major", "v2.0.0", db.RunnerDesired{Version: sp("v1.99.99"), Source: follow}, true},
		{"own target, older server (rolling update) never downgrades", "v1.1.0", db.RunnerDesired{Version: sp("v1.2.0"), Source: follow}, false},
		{"follow-marked non-release value is left alone", "v1.2.0", db.RunnerDesired{Version: sp("deadbeef"), Source: follow}, false},
		{"follow-marked SHA (a legacy writer's) is left alone", "v1.2.0", db.RunnerDesired{Version: sp("9f1c2d3e4b5a69788796a5b4c3d2e1f001122334"), Source: follow}, false},
		{"follow-marked dev value is left alone", "v1.2.0", db.RunnerDesired{Version: sp("v1.2.0-rc.1"), Source: follow}, false},
		{"attempt in flight: own target not replaced", "v1.3.0", db.RunnerDesired{Version: sp("v1.2.0"), Source: follow, UpdateInFlight: true}, false},
		{"attempt in flight: nothing written even when cleared", "v1.3.0", db.RunnerDesired{UpdateInFlight: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Decide(tc.tag, tc.cur); got != tc.want {
				t.Errorf("Decide(%q, %+v) = %v, want %v", tc.tag, tc.cur, got, tc.want)
			}
		})
	}
}

// fakeRow is an in-memory runner_control: the version/source/state columns the
// follower and the operator write, with the same compare-and-set semantics as
// db.FollowRunnerVersion.
type fakeRow struct {
	mu                     sync.Mutex
	desired, source, state *string
	// staleUpdating: an 'updating' state older than db.RunnerUpdateInFlightBound.
	staleUpdating     bool
	reads, writes     int
	readErr, writeErr error
	// onRead, when set, runs at the start of every read (outside the lock);
	// a non-nil error is returned as the read's.
	onRead func(ctx context.Context) error
	// interfere runs between the follower's read and its write (a concurrent
	// operator request or another replica's tick).
	interfere func(r *fakeRow)
}

func (r *fakeRow) RunnerDesiredVersion(ctx context.Context) (db.RunnerDesired, error) {
	if r.onRead != nil {
		if err := r.onRead(ctx); err != nil {
			r.mu.Lock()
			r.reads++
			r.mu.Unlock()
			return db.RunnerDesired{}, err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads++
	if r.readErr != nil {
		return db.RunnerDesired{}, r.readErr
	}
	return db.RunnerDesired{Version: r.desired, Source: r.source, UpdateInFlight: r.inFlight()}, nil
}

func (r *fakeRow) inFlight() bool { return deref(r.state) == "updating" && !r.staleUpdating }

func eq(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (r *fakeRow) FollowRunnerVersion(_ context.Context, tag string, prev db.RunnerDesired) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.writeErr != nil {
		return false, r.writeErr
	}
	if f := r.interfere; f != nil {
		r.interfere = nil
		f(r)
	}
	if !eq(r.desired, prev.Version) || !eq(r.source, prev.Source) || r.inFlight() {
		return false, nil
	}
	r.desired, r.source, r.state = sp(tag), sp(db.RunnerVersionSourceFollow), sp("requested")
	r.writes++
	return true, nil
}

// operatorSet / operatorClear mirror db.SetDesiredRunnerVersion / ClearRunnerUpdate.
func (r *fakeRow) operatorSet(v string) {
	r.desired, r.source, r.state = sp(v), sp(db.RunnerVersionSourceOperator), sp("requested")
}

// operatorClear empties the request; like ClearRunnerUpdate it keeps an
// in-flight 'updating' stamp (a clear cannot stop a started attempt).
func (r *fakeRow) operatorClear() {
	r.desired, r.source = nil, nil
	if !r.inFlight() {
		r.state, r.staleUpdating = sp("idle"), false
	}
}

// runnerStamp mirrors db.SetRunnerUpdateState: a stamp carrying the target it
// belongs to applies only while that target is still desired; nil is a legacy
// runner's unconditional stamp. Reports whether it applied.
func (r *fakeRow) runnerStamp(state string, version *string) bool {
	if version != nil && !eq(r.desired, version) {
		return false
	}
	r.state, r.staleUpdating = sp(state), false
	return true
}

func tick(t *testing.T, r *fakeRow, tag string) bool {
	t.Helper()
	wrote, err := Tick(context.Background(), r, tag)
	if err != nil {
		t.Fatalf("tick %s: %v", tag, err)
	}
	return wrote
}

func want(t *testing.T, r *fakeRow, desired, source, state string) {
	t.Helper()
	if !eq(r.desired, sp(desired)) || !eq(r.source, sp(source)) || !eq(r.state, sp(state)) {
		t.Fatalf("row = (%v, %v, %v), want (%s, %s, %s)", deref(r.desired), deref(r.source), deref(r.state), desired, source, state)
	}
}

func deref(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

// TestTickLifecycle walks the follower through the documented life of the row:
// follow, idempotent ticks, a failed target not retried, a new release, an
// operator override that survives releases, and a clear that resumes following.
func TestTickLifecycle(t *testing.T) {
	r := &fakeRow{}

	// Unset → the server tag is requested, once.
	if !tick(t, r, "v1.0.0") {
		t.Fatal("first tick did not request the server tag")
	}
	want(t, r, "v1.0.0", "follow", "requested")
	for range 3 {
		if tick(t, r, "v1.0.0") {
			t.Fatal("a repeated tick wrote again")
		}
	}
	if r.writes != 1 {
		t.Fatalf("writes = %d, want 1", r.writes)
	}

	// The runner fails the update: the same target is not re-requested.
	r.state = sp("failed")
	if tick(t, r, "v1.0.0") {
		t.Fatal("a failed follow target was re-requested")
	}
	want(t, r, "v1.0.0", "follow", "failed")

	// A new server release supersedes it.
	if !tick(t, r, "v1.1.0") {
		t.Fatal("a new server release was not requested")
	}
	want(t, r, "v1.1.0", "follow", "requested")

	// The runner succeeds; nothing more happens.
	r.state = sp("success")
	if tick(t, r, "v1.1.0") {
		t.Fatal("wrote after success")
	}
	want(t, r, "v1.1.0", "follow", "success")

	// An operator pins a branch SHA: it wins over this and later releases.
	sha := "9f1c2d3e4b5a69788796a5b4c3d2e1f001122334"
	r.operatorSet(sha)
	for _, tag := range []string{"v1.1.0", "v1.2.0", "v2.0.0"} {
		if tick(t, r, tag) {
			t.Fatalf("follower overwrote the operator's request on %s", tag)
		}
	}
	want(t, r, sha, "operator", "requested")

	// Clear → following resumes with the current server tag.
	r.operatorClear()
	if !tick(t, r, "v2.0.0") {
		t.Fatal("follow did not resume after a clear")
	}
	want(t, r, "v2.0.0", "follow", "requested")
}

// TestTickCompareAndSet: an operator write (or another replica's tick) landing
// between the read and the write wins; the follower's write is a no-op.
func TestTickCompareAndSet(t *testing.T) {
	r := &fakeRow{interfere: func(r *fakeRow) { r.operatorSet("v0.9.0") }}
	if tick(t, r, "v1.0.0") {
		t.Fatal("the follower wrote over a concurrent operator request")
	}
	want(t, r, "v0.9.0", "operator", "requested")
}

// TestTickTwoReplicas: replicas of different versions during a rolling update
// converge on the newer tag and never flap back.
func TestTickTwoReplicas(t *testing.T) {
	r := &fakeRow{}
	tick(t, r, "v1.0.0") // old replica first
	tick(t, r, "v1.1.0") // new replica
	for range 3 {
		tick(t, r, "v1.0.0")
		tick(t, r, "v1.1.0")
	}
	want(t, r, "v1.1.0", "follow", "requested")
	if r.writes != 2 {
		t.Fatalf("writes = %d, want 2", r.writes)
	}
}

func TestTickErrors(t *testing.T) {
	boom := errors.New("boom")
	if _, err := Tick(context.Background(), &fakeRow{readErr: boom}, "v1.0.0"); !errors.Is(err, boom) {
		t.Errorf("read error = %v, want boom", err)
	}
	if _, err := Tick(context.Background(), &fakeRow{writeErr: boom}, "v1.0.0"); !errors.Is(err, boom) {
		t.Errorf("write error = %v, want boom", err)
	}
}

// TestRunDevBuildNeverTouchesTheStore: a non-release build returns at once
// without reading or writing runner_control.
func TestRunDevBuildNeverTouchesTheStore(t *testing.T) {
	for _, v := range []string{"dev", "0.50.28-dirty", ""} {
		r := &fakeRow{}
		done := make(chan struct{})
		go func() {
			Run(context.Background(), r, v, time.Millisecond)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("Run(%q) did not return for a non-release build", v)
		}
		if r.reads != 0 || r.writes != 0 {
			t.Errorf("Run(%q): reads %d writes %d, want none", v, r.reads, r.writes)
		}
	}
}

// TestRunTicksAtStartupAndStops: a release build ticks immediately (before the
// first interval), keeps ticking, and returns when ctx is cancelled.
func TestRunTicksAtStartupAndStops(t *testing.T) {
	r := &fakeRow{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Run(ctx, r, "0.50.28", 10*time.Millisecond)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		reads := r.reads
		r.mu.Unlock()
		if reads >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d ticks", reads)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop on cancel")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.writes != 1 {
		t.Errorf("writes = %d, want 1 (idempotent ticks)", r.writes)
	}
	want(t, r, "v0.50.28", "follow", "requested")
}

// TestTickClearIsTheRetry: a failed follow target is never re-requested by
// ticks; an operator's clear re-arms following, so the next tick requests the
// same tag once — the operator's "retry the server release".
func TestTickClearIsTheRetry(t *testing.T) {
	r := &fakeRow{}
	tick(t, r, "v1.0.0")
	r.runnerStamp("failed", sp("v1.0.0"))
	for range 3 {
		if tick(t, r, "v1.0.0") {
			t.Fatal("a tick re-requested a failed follow target")
		}
	}
	want(t, r, "v1.0.0", "follow", "failed")

	r.operatorClear()
	if !tick(t, r, "v1.0.0") {
		t.Fatal("the clear did not re-arm following")
	}
	want(t, r, "v1.0.0", "follow", "requested")
	for range 3 {
		if tick(t, r, "v1.0.0") {
			t.Fatal("the retry was requested more than once")
		}
	}
	if r.writes != 2 {
		t.Fatalf("writes = %d, want 2 (first request + one retry)", r.writes)
	}
}

// TestTickReplacementVersusAttempt walks a target replacement against the
// runner's attempt at the old one (the stamps are target-scoped).
func TestTickReplacementVersusAttempt(t *testing.T) {
	t.Run("replaced before the runner stamps updating", func(t *testing.T) {
		r := &fakeRow{}
		tick(t, r, "v1.0.0")
		// The runner read (v1.0.0, requested); the follower moves on first.
		if !tick(t, r, "v1.1.0") {
			t.Fatal("the newer release was not requested")
		}
		if r.runnerStamp("updating", sp("v1.0.0")) || r.runnerStamp("failed", sp("v1.0.0")) {
			t.Fatal("a stamp for the replaced target applied")
		}
		want(t, r, "v1.1.0", "follow", "requested")
	})
	t.Run("during the fetch the follower waits", func(t *testing.T) {
		r := &fakeRow{}
		tick(t, r, "v1.0.0")
		r.runnerStamp("updating", sp("v1.0.0"))
		if tick(t, r, "v1.1.0") {
			t.Fatal("the follower replaced the target mid-attempt")
		}
		want(t, r, "v1.0.0", "follow", "updating")
		r.runnerStamp("failed", sp("v1.0.0"))
		if !tick(t, r, "v1.1.0") {
			t.Fatal("the follower did not move on once the attempt ended")
		}
		want(t, r, "v1.1.0", "follow", "requested")
	})
	t.Run("a stale updating does not block", func(t *testing.T) {
		r := &fakeRow{}
		tick(t, r, "v1.0.0")
		r.runnerStamp("updating", sp("v1.0.0"))
		r.staleUpdating = true // the runner died mid-update
		if !tick(t, r, "v1.1.0") {
			t.Fatal("a crashed attempt blocked following")
		}
		want(t, r, "v1.1.0", "follow", "requested")
	})
	t.Run("an attempt starting between read and write wins", func(t *testing.T) {
		r := &fakeRow{}
		tick(t, r, "v1.0.0")
		r.interfere = func(r *fakeRow) { r.runnerStamp("updating", sp("v1.0.0")) }
		if tick(t, r, "v1.1.0") {
			t.Fatal("the compare-and-set ignored an attempt that started meanwhile")
		}
		want(t, r, "v1.0.0", "follow", "updating")
	})
}

// TestTickClearMidAttempt: a clear while the runner is mid-attempt empties the
// request but keeps the 'updating' stamp, so the follower does not request a
// new target under a swap in progress; following resumes once the attempt is
// past the in-flight bound (the runner's target-scoped closing stamp no longer
// matches the emptied request, so the bound is what ends the wait).
func TestTickClearMidAttempt(t *testing.T) {
	r := &fakeRow{}
	tick(t, r, "v1.0.0")
	r.runnerStamp("updating", sp("v1.0.0"))
	r.operatorClear()
	if !eq(r.desired, nil) || !eq(r.source, nil) || deref(r.state) != "updating" {
		t.Fatalf("after a mid-attempt clear: (%s, %s, %s), want (<nil>, <nil>, updating)",
			deref(r.desired), deref(r.source), deref(r.state))
	}
	for _, tag := range []string{"v1.0.0", "v1.1.0"} {
		if tick(t, r, tag) {
			t.Fatalf("the clear let the follower request %s mid-attempt", tag)
		}
	}
	if r.runnerStamp("success", sp("v1.0.0")) {
		t.Fatal("the cleared attempt's stamp applied to an emptied request")
	}
	r.staleUpdating = true // the attempt ages past db.RunnerUpdateInFlightBound
	if !tick(t, r, "v1.1.0") {
		t.Fatal("following did not resume once the attempt was past the bound")
	}
	want(t, r, "v1.1.0", "follow", "requested")

	// Not in flight, a clear resets to idle as before.
	r.runnerStamp("failed", sp("v1.1.0"))
	r.operatorClear()
	if deref(r.state) != "idle" {
		t.Fatalf("state after a clear with no attempt in flight = %s, want idle", deref(r.state))
	}
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	b := &syncBuffer{}
	elog.SetOutput(b)
	t.Cleanup(func() { elog.SetOutput(nil) })
	return b
}

const tickFailedMsg = "runner follow tick failed"

// runUntil starts Run with a long interval (only the startup tick), waits for
// ready, cancels, and waits for Run to return.
func runUntil(t *testing.T, ctx context.Context, cancel context.CancelFunc, r *fakeRow, ready <-chan struct{}) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		Run(ctx, r, "0.50.28", time.Hour)
		close(done)
	}()
	if ready != nil {
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			t.Fatal("the startup tick never read")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop on cancel")
	}
}

// TestRunShutdownIsNotAnError: a tick cancelled mid-flight by shutdown logs
// nothing at Error level; a tick that fails while the server runs still does.
func TestRunShutdownIsNotAnError(t *testing.T) {
	t.Run("cancelled mid-tick", func(t *testing.T) {
		logs := captureLog(t)
		reading := make(chan struct{})
		var once sync.Once
		r := &fakeRow{onRead: func(ctx context.Context) error {
			once.Do(func() { close(reading) })
			<-ctx.Done()
			return ctx.Err()
		}}
		ctx, cancel := context.WithCancel(context.Background())
		runUntil(t, ctx, cancel, r, reading)
		if strings.Contains(logs.String(), tickFailedMsg) {
			t.Fatalf("a clean shutdown logged a tick failure:\n%s", logs.String())
		}
	})
	t.Run("a real failure is still logged", func(t *testing.T) {
		logs := captureLog(t)
		reading := make(chan struct{})
		var once sync.Once
		r := &fakeRow{onRead: func(context.Context) error {
			once.Do(func() { close(reading) })
			return errors.New("boom")
		}}
		ctx, cancel := context.WithCancel(context.Background())
		runUntil(t, ctx, cancel, r, reading)
		if !strings.Contains(logs.String(), tickFailedMsg) {
			t.Fatalf("a failed tick was not logged:\n%s", logs.String())
		}
	})
	t.Run("no tick after cancellation", func(t *testing.T) {
		r := &fakeRow{}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		runUntil(t, ctx, cancel, r, nil)
		if r.reads != 0 {
			t.Fatalf("reads = %d after cancellation, want 0", r.reads)
		}
	})
}
