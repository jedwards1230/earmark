package runnerfollow

// Postgres proof of the follower (CONTRACT §1.4 "Following the server
// version", migration 00021) against the real runner_control row and the real
// operator / runner writers. Skipped unless EARMARK_TEST_DATABASE_URL points
// at a server the test may create and drop databases on (see
// internal/db/migrate_integration_test.go).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jedwards1230/earmark/internal/config"
	"github.com/jedwards1230/earmark/internal/db"
)

// integrationDB creates a throwaway migrated database; it returns the earmark
// handle and a raw connection for direct SQL.
func integrationDB(t *testing.T) (*db.DB, *pgx.Conn) {
	t.Helper()
	admin := os.Getenv("EARMARK_TEST_DATABASE_URL")
	if admin == "" {
		t.Skip("EARMARK_TEST_DATABASE_URL not set; skipping Postgres integration test")
	}
	ctx := context.Background()
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "earmark_it_" + hex.EncodeToString(b[:])
	ac, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ac.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	_ = ac.Close(ctx)
	t.Cleanup(func() {
		c, err := pgx.Connect(context.Background(), admin)
		if err != nil {
			return
		}
		defer func() { _ = c.Close(context.Background()) }()
		_, _ = c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	})
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	d, err := db.New(&config.Config{
		DatabaseURL: u.String(),
		ChunkSize:   512,
		AIEndpoints: []config.AIEndpoint{{ID: "e", Type: config.AIEndpointTypeEmbeddings, Model: "nomic-embed-text"}},
		AIRoles:     &config.AIRoles{Embeddings: "e"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	conn, err := pgx.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return d, conn
}

// controlRow is the slice of runner_control the follower touches, plus the
// columns it must never touch.
type controlRow struct {
	Desired, Source, State, Error, UpdatedBy, Phase *string
	UpdateAt, UpdatedAt                             *time.Time
}

func readRow(t *testing.T, conn *pgx.Conn) controlRow {
	t.Helper()
	var r controlRow
	if err := conn.QueryRow(context.Background(), `
		SELECT desired_runner_version, desired_runner_version_source, runner_update_state,
		       runner_update_error, updated_by, phase, runner_update_at, updated_at
		  FROM runner_control WHERE id = 1`).Scan(&r.Desired, &r.Source, &r.State, &r.Error,
		&r.UpdatedBy, &r.Phase, &r.UpdateAt, &r.UpdatedAt); err != nil {
		t.Fatalf("read runner_control: %v", err)
	}
	return r
}

func mustTick(t *testing.T, d *db.DB, tag string) bool {
	t.Helper()
	wrote, err := Tick(context.Background(), d, tag)
	if err != nil {
		t.Fatalf("tick %s: %v", tag, err)
	}
	return wrote
}

func wantRow(t *testing.T, conn *pgx.Conn, desired, source, state string) controlRow {
	t.Helper()
	r := readRow(t, conn)
	if deref(r.Desired) != desired || deref(r.Source) != source || deref(r.State) != state {
		t.Fatalf("row = (%s, %s, %s), want (%s, %s, %s)",
			deref(r.Desired), deref(r.Source), deref(r.State), desired, source, state)
	}
	return r
}

func exec(t *testing.T, conn *pgx.Conn, sql string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func TestIntegrationFollowLifecycle(t *testing.T) {
	d, conn := integrationDB(t)
	ctx := context.Background()

	// Another writer's state the follower must leave alone: a legacy
	// gpu-arbiter hold (phase + updated_by, which its resume reads) and an
	// old updated_at.
	exec(t, conn, `UPDATE runner_control SET phase = 'analyze', updated_by = 'gpu-arbiter:yield:transcribe',
		updated_at = '2026-01-01T00:00:00Z' WHERE id = 1`)

	// Unset → the server tag is requested.
	if !mustTick(t, d, "v1.0.0") {
		t.Fatal("first tick did not write")
	}
	r := wantRow(t, conn, "v1.0.0", "follow", "requested")
	if r.Error != nil || r.UpdateAt == nil || time.Since(*r.UpdateAt) > time.Minute {
		t.Fatalf("runner_update_error/at: %v %v", r.Error, r.UpdateAt)
	}
	if deref(r.UpdatedBy) != "gpu-arbiter:yield:transcribe" || deref(r.Phase) != "analyze" ||
		r.UpdatedAt == nil || !r.UpdatedAt.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("the follower touched another writer's columns: %+v", r)
	}

	// Both readers report the source.
	if st, err := d.RunnerControl(ctx); err != nil || deref(st.DesiredRunnerVersionSource) != "follow" {
		t.Fatalf("RunnerControl source = %v, %v", st.DesiredRunnerVersionSource, err)
	}
	if qs, err := d.GetServiceStatus(ctx); err != nil || deref(qs.DesiredRunnerVersionSource) != "follow" {
		t.Fatalf("GetServiceStatus source: %v", err)
	}

	// Idempotent: repeated ticks are reads only.
	before := readRow(t, conn).UpdateAt
	for range 3 {
		if mustTick(t, d, "v1.0.0") {
			t.Fatal("a repeated tick wrote")
		}
	}
	if after := readRow(t, conn).UpdateAt; !after.Equal(*before) {
		t.Fatal("a repeated tick restamped runner_update_at")
	}

	// The runner fails the update: no retry for the same server tag.
	failMsg := "candidate failed --self-check"
	if _, err := d.SetRunnerUpdateState(ctx, "failed", &failMsg, nil); err != nil {
		t.Fatal(err)
	}
	if mustTick(t, d, "v1.0.0") {
		t.Fatal("a failed follow target was re-requested")
	}
	if r := wantRow(t, conn, "v1.0.0", "follow", "failed"); deref(r.Error) != failMsg {
		t.Fatalf("the failure detail was lost: %v", deref(r.Error))
	}

	// A new server release supersedes the failed target.
	if !mustTick(t, d, "v1.1.0") {
		t.Fatal("a new server release was not requested")
	}
	if r := wantRow(t, conn, "v1.1.0", "follow", "requested"); r.Error != nil {
		t.Fatal("the old failure detail survived a new request")
	}

	// Success marking is the runner's and unaffected: it re-execs, heartbeats
	// the new version and stamps success; the follower then has nothing to do.
	if err := d.RunnerHeartbeat(ctx, "v1.1.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetRunnerUpdateState(ctx, "success", nil, nil); err != nil {
		t.Fatal(err)
	}
	if mustTick(t, d, "v1.1.0") {
		t.Fatal("wrote after success")
	}
	wantRow(t, conn, "v1.1.0", "follow", "success")

	// An operator tries a branch: it wins, across server releases.
	sha := "9f1c2d3e4b5a69788796a5b4c3d2e1f001122334"
	if err := d.SetDesiredRunnerVersion(ctx, sha, "api"); err != nil {
		t.Fatal(err)
	}
	wantRow(t, conn, sha, "operator", "requested")
	for _, tag := range []string{"v1.1.0", "v1.2.0", "v2.0.0"} {
		if mustTick(t, d, tag) {
			t.Fatalf("the follower overwrote the operator's request on %s", tag)
		}
	}
	// The runner's own transitions keep the operator's ownership.
	if _, err := d.SetRunnerUpdateState(ctx, "failed", &failMsg, nil); err != nil {
		t.Fatal(err)
	}
	if mustTick(t, d, "v2.0.0") {
		t.Fatal("the follower took over a failed operator request")
	}
	wantRow(t, conn, sha, "operator", "failed")

	// Clear → the ownership marker goes with it, and following resumes.
	if err := d.ClearRunnerUpdate(ctx, "api"); err != nil {
		t.Fatal(err)
	}
	if r := readRow(t, conn); r.Desired != nil || r.Source != nil || deref(r.State) != "idle" {
		t.Fatalf("after clear: %+v", r)
	}
	if !mustTick(t, d, "v2.0.0") {
		t.Fatal("follow did not resume after a clear")
	}
	wantRow(t, conn, "v2.0.0", "follow", "requested")

	// A request written by a server predating 00021 (no source) is an
	// operator's.
	exec(t, conn, `UPDATE runner_control SET desired_runner_version = 'v0.9.0',
		desired_runner_version_source = NULL, runner_update_state = 'requested' WHERE id = 1`)
	if mustTick(t, d, "v2.0.0") {
		t.Fatal("the follower overwrote a legacy (NULL source) request")
	}

	// The CHECK admits only the two owners.
	if _, err := conn.Exec(ctx, `UPDATE runner_control SET desired_runner_version_source = 'someone'`); err == nil {
		t.Fatal("desired_runner_version_source accepted an unknown owner")
	}

	// A missing row is created, as every control writer does.
	exec(t, conn, `DELETE FROM runner_control`)
	if !mustTick(t, d, "v2.0.0") {
		t.Fatal("no write on a missing row")
	}
	wantRow(t, conn, "v2.0.0", "follow", "requested")
}

// TestIntegrationFollowCompareAndSet: a follower write decided on a stale read
// never lands over an operator's request made in between.
func TestIntegrationFollowCompareAndSet(t *testing.T) {
	d, conn := integrationDB(t)
	ctx := context.Background()

	stale, err := d.RunnerDesiredVersion(ctx) // nothing requested
	if err != nil || stale.Version != nil || stale.Source != nil {
		t.Fatalf("fresh read: %+v, %v", stale, err)
	}
	if err := d.SetDesiredRunnerVersion(ctx, "v0.5.0", "dashboard"); err != nil {
		t.Fatal(err)
	}
	wrote, err := d.FollowRunnerVersion(ctx, "v1.0.0", stale)
	if err != nil || wrote {
		t.Fatalf("stale compare-and-set: wrote=%v err=%v", wrote, err)
	}
	wantRow(t, conn, "v0.5.0", "operator", "requested")
	if _, err := d.FollowRunnerVersion(ctx, "", stale); err == nil {
		t.Fatal("an empty tag was accepted")
	}
}

// TestIntegrationFollowReplicas: several replicas ticking at once write once;
// replicas of two versions (a rolling update) settle on the newer and never
// flap back.
func TestIntegrationFollowReplicas(t *testing.T) {
	d, conn := integrationDB(t)

	var writes atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			wrote, err := Tick(context.Background(), d, "v1.0.0")
			if err != nil {
				t.Error(err)
			}
			if wrote {
				writes.Add(1)
			}
		})
	}
	wg.Wait()
	if n := writes.Load(); n != 1 {
		t.Fatalf("%d replicas wrote, want 1", n)
	}
	wantRow(t, conn, "v1.0.0", "follow", "requested")

	writes.Store(0)
	for range 4 {
		for _, tag := range []string{"v1.1.0", "v1.0.0"} {
			wg.Go(func() {
				wrote, err := Tick(context.Background(), d, tag)
				if err != nil {
					t.Error(err)
				}
				if wrote {
					writes.Add(1)
				}
			})
		}
	}
	wg.Wait()
	if n := writes.Load(); n != 1 {
		t.Fatalf("%d writes during the rolling update, want 1", n)
	}
	wantRow(t, conn, "v1.1.0", "follow", "requested")
}

// stamp is the runner's target-scoped (version != "") or legacy (version ==
// "") update-state write; it reports whether it applied.
func stamp(t *testing.T, d *db.DB, state, version string, errMsg *string) bool {
	t.Helper()
	var v *string
	if version != "" {
		v = &version
	}
	applied, err := d.SetRunnerUpdateState(context.Background(), state, errMsg, v)
	if err != nil {
		t.Fatalf("stamp %s %s: %v", state, version, err)
	}
	return applied
}

// TestIntegrationFollowVersusRunnerAttempt: the follower replacing a target
// and the runner's attempt at the old one, against the real SQL (CONTRACT §1.4
// "Following the server version", PUT /api/v1/asr/update-state's version).
func TestIntegrationFollowVersusRunnerAttempt(t *testing.T) {
	ctx := context.Background()
	boom := "fetch failed"

	t.Run("replaced before the runner stamps updating", func(t *testing.T) {
		d, conn := integrationDB(t)
		mustTick(t, d, "v1.0.0")
		// The runner read (v1.0.0, requested) and is about to start; the
		// server is upgraded and its follower ticks first.
		if !mustTick(t, d, "v1.1.0") {
			t.Fatal("the newer release was not requested")
		}
		if stamp(t, d, "updating", "v1.0.0", nil) || stamp(t, d, "failed", "v1.0.0", &boom) {
			t.Fatal("a stamp for the replaced target applied")
		}
		if r := wantRow(t, conn, "v1.1.0", "follow", "requested"); r.Error != nil {
			t.Fatalf("stale failure detail leaked onto the new target: %s", deref(r.Error))
		}
		// The new target is then attempted and stamped normally.
		if !stamp(t, d, "updating", "v1.1.0", nil) || !stamp(t, d, "success", "v1.1.0", nil) {
			t.Fatal("a stamp for the current target did not apply")
		}
		wantRow(t, conn, "v1.1.0", "follow", "success")
	})

	t.Run("during the fetch the follower waits", func(t *testing.T) {
		d, conn := integrationDB(t)
		mustTick(t, d, "v1.0.0")
		if !stamp(t, d, "updating", "v1.0.0", nil) {
			t.Fatal("updating did not apply")
		}
		cur, err := d.RunnerDesiredVersion(ctx)
		if err != nil || !cur.UpdateInFlight {
			t.Fatalf("in-flight read: %+v, %v", cur, err)
		}
		for range 3 {
			if mustTick(t, d, "v1.1.0") {
				t.Fatal("the follower replaced the target mid-attempt")
			}
		}
		wantRow(t, conn, "v1.0.0", "follow", "updating")
		if !stamp(t, d, "failed", "v1.0.0", &boom) {
			t.Fatal("the attempt's own failure did not apply")
		}
		if !mustTick(t, d, "v1.1.0") {
			t.Fatal("the follower did not move on once the attempt ended")
		}
		wantRow(t, conn, "v1.1.0", "follow", "requested")
	})

	t.Run("an attempt starting between read and write wins", func(t *testing.T) {
		d, conn := integrationDB(t)
		mustTick(t, d, "v1.0.0")
		read, err := d.RunnerDesiredVersion(ctx) // (v1.0.0, follow), not in flight
		if err != nil || read.UpdateInFlight {
			t.Fatalf("read: %+v, %v", read, err)
		}
		stamp(t, d, "updating", "v1.0.0", nil)
		if wrote, err := d.FollowRunnerVersion(ctx, "v1.1.0", read); err != nil || wrote {
			t.Fatalf("compare-and-set over a fresh attempt: wrote=%v err=%v", wrote, err)
		}
		wantRow(t, conn, "v1.0.0", "follow", "updating")
	})

	t.Run("a stale updating does not block", func(t *testing.T) {
		d, conn := integrationDB(t)
		mustTick(t, d, "v1.0.0")
		stamp(t, d, "updating", "v1.0.0", nil)
		// The runner died mid-update: the stamp ages past the bound.
		exec(t, conn, `UPDATE runner_control SET runner_update_at = now() - $1 * interval '1 second'`,
			(db.RunnerUpdateInFlightBound + time.Minute).Seconds())
		if !mustTick(t, d, "v1.1.0") {
			t.Fatal("a crashed attempt blocked following")
		}
		wantRow(t, conn, "v1.1.0", "follow", "requested")
	})

	t.Run("a clear mid-attempt keeps the follower out", func(t *testing.T) {
		d, conn := integrationDB(t)
		mustTick(t, d, "v1.0.0")
		stamp(t, d, "updating", "v1.0.0", nil)
		started := readRow(t, conn).UpdateAt
		if err := d.ClearRunnerUpdate(ctx, "dashboard"); err != nil {
			t.Fatal(err)
		}
		// The request and its owner are gone; the attempt's stamp is not.
		r := readRow(t, conn)
		if r.Desired != nil || r.Source != nil || deref(r.State) != "updating" {
			t.Fatalf("after a mid-attempt clear: (%s, %s, %s), want (<nil>, <nil>, updating)",
				deref(r.Desired), deref(r.Source), deref(r.State))
		}
		if started == nil || r.UpdateAt == nil || !r.UpdateAt.Equal(*started) {
			t.Fatalf("runner_update_at moved from %v to %v: the clear restarted the in-flight bound", started, r.UpdateAt)
		}
		if deref(r.UpdatedBy) != "dashboard" {
			t.Fatalf("updated_by = %s, want dashboard", deref(r.UpdatedBy))
		}
		for _, tag := range []string{"v1.0.0", "v1.1.0"} {
			if mustTick(t, d, tag) {
				t.Fatalf("the clear let the follower request %s mid-attempt", tag)
			}
		}
		// The attempt's own closing stamp is target-scoped and the request is
		// empty, so it does not apply; the bound ends the wait.
		if stamp(t, d, "success", "v1.0.0", nil) {
			t.Fatal("the cleared attempt's stamp applied to an emptied request")
		}
		exec(t, conn, `UPDATE runner_control SET runner_update_at = now() - $1 * interval '1 second'`,
			(db.RunnerUpdateInFlightBound + time.Minute).Seconds())
		if !mustTick(t, d, "v1.1.0") {
			t.Fatal("following did not resume once the attempt was past the bound")
		}
		wantRow(t, conn, "v1.1.0", "follow", "requested")
	})

	t.Run("a clear over a stale updating resets to idle", func(t *testing.T) {
		d, conn := integrationDB(t)
		mustTick(t, d, "v1.0.0")
		stamp(t, d, "updating", "v1.0.0", nil)
		exec(t, conn, `UPDATE runner_control SET runner_update_at = now() - $1 * interval '1 second'`,
			(db.RunnerUpdateInFlightBound + time.Minute).Seconds())
		if err := d.ClearRunnerUpdate(ctx, "api"); err != nil {
			t.Fatal(err)
		}
		r := readRow(t, conn)
		if r.Desired != nil || r.Source != nil || deref(r.State) != "idle" {
			t.Fatalf("after clearing a crashed attempt: (%s, %s, %s), want (<nil>, <nil>, idle)",
				deref(r.Desired), deref(r.Source), deref(r.State))
		}
		if r.UpdateAt == nil || time.Since(*r.UpdateAt) > time.Minute {
			t.Fatalf("runner_update_at = %v, want restamped by the clear", r.UpdateAt)
		}
	})

	t.Run("legacy runner without version writes unconditionally", func(t *testing.T) {
		d, conn := integrationDB(t)
		mustTick(t, d, "v1.0.0")
		mustTick(t, d, "v1.1.0")
		if !stamp(t, d, "failed", "", &boom) {
			t.Fatal("the legacy stamp did not apply")
		}
		if r := wantRow(t, conn, "v1.1.0", "follow", "failed"); deref(r.Error) != boom {
			t.Fatalf("error = %q", deref(r.Error))
		}
	})
}

// TestIntegrationFollowClearIsTheRetry: a failed follow target is not
// re-requested by ticks; a clear re-arms following, which re-requests the same
// tag exactly once (the operator's "retry the server release").
func TestIntegrationFollowClearIsTheRetry(t *testing.T) {
	d, conn := integrationDB(t)
	ctx := context.Background()
	boom := "candidate failed --self-check"

	mustTick(t, d, "v1.0.0")
	stamp(t, d, "updating", "v1.0.0", nil)
	stamp(t, d, "failed", "v1.0.0", &boom)
	for range 3 {
		if mustTick(t, d, "v1.0.0") {
			t.Fatal("a tick re-requested a failed follow target")
		}
	}
	wantRow(t, conn, "v1.0.0", "follow", "failed")

	if err := d.ClearRunnerUpdate(ctx, "dashboard"); err != nil {
		t.Fatal(err)
	}
	if !mustTick(t, d, "v1.0.0") {
		t.Fatal("the clear did not re-arm following")
	}
	if r := wantRow(t, conn, "v1.0.0", "follow", "requested"); r.Error != nil {
		t.Fatal("the old failure detail survived the retry")
	}
	for range 3 {
		if mustTick(t, d, "v1.0.0") {
			t.Fatal("the retry was requested more than once")
		}
	}
}

// TestIntegrationFollowLegacyWriterValue: a pre-00021 server writing an
// operator's SHA over a follow target keeps the 'follow' marker; the value is
// not a release tag the follower could have written, so it is left alone.
func TestIntegrationFollowLegacyWriterValue(t *testing.T) {
	d, conn := integrationDB(t)
	mustTick(t, d, "v1.0.0")
	sha := "9f1c2d3e4b5a69788796a5b4c3d2e1f001122334"
	exec(t, conn, `UPDATE runner_control SET desired_runner_version = $1,
		runner_update_state = 'requested' WHERE id = 1`, sha) // source untouched, as a legacy writer does
	for _, tag := range []string{"v1.0.0", "v1.1.0", "v2.0.0"} {
		if mustTick(t, d, tag) {
			t.Fatalf("the follower overwrote a legacy writer's SHA on %s", tag)
		}
	}
	wantRow(t, conn, sha, "follow", "requested")
}
