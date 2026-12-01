// Package runnerfollow makes the ASR runner follow the server's own release
// (RUNNER_FOLLOW_SERVER_VERSION, CONTRACT §1.4 "Following the server
// version"): `earmark mcp` writes its release tag into
// runner_control.desired_runner_version, and the runner's existing self-update
// (DB or HTTP mode alike) does the rest. Merge → release → image bump → the
// runner updates itself, with no re-pin on the runner host.
//
// The rules, all in Decide:
//
//   - Only a release build follows: ReleaseTag accepts X.Y.Z / vX.Y.Z and
//     nothing else, so a dev or dirty build never writes.
//   - An operator request wins. The follower overwrites only an empty request
//     or one it wrote itself (desired_runner_version_source 'follow'); an
//     operator's (or a pre-00021 server's, source NULL) stands until it is
//     cleared, after which the next tick requests the server tag again.
//   - No automatic retry loop. Ticks request a follow target once; whatever
//     the runner makes of it (success, failed) stays until the server's tag
//     changes. An operator's clear is the explicit retry: it empties the
//     request, so the next tick requests the server tag again — including one
//     that just failed.
//   - Forward only. A follow target is replaced only by a strictly newer
//     release, so two replicas of different versions (a rolling update) cannot
//     flap the runner between them. Rolling the server back does not roll the
//     runner back; an operator pins the older tag for that.
//   - Never mid-attempt. While the runner reports 'updating' (younger than
//     db.RunnerUpdateInFlightBound) nothing is written: the attempt finishes
//     against the target it started on. A stale 'updating' (a runner that died
//     mid-update) no longer blocks. The runner's own state stamps are
//     target-scoped too (they carry the version they belong to), so an attempt
//     at a replaced target cannot mark the new one.
//
// The write is a compare-and-set against the row the tick read
// (db.FollowRunnerVersion), so concurrent ticks from several replicas, a
// concurrent operator write and an attempt starting in between are safe: at
// most one write lands, never over an operator's, never mid-attempt.
package runnerfollow

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jedwards1230/earmark/internal/db"
	elog "github.com/jedwards1230/earmark/internal/log"
)

// Interval is how often the follower re-checks runner_control. One primary-key
// read per tick; a write only when the server's tag is not yet requested.
const Interval = time.Minute

// tickTimeout bounds one tick's database work.
const tickTimeout = 10 * time.Second

// releaseRe matches a release build's version: the release workflow stamps
// X.Y.Z (the image tag); the git tag is vX.Y.Z. Anything else — "dev", a
// "-dirty" or pre-release suffix, a commit SHA — is not a release. The regexp
// alone admits components too large for uint64; parseTag rejects those, and
// ReleaseTag goes through it so every tag it accepts is one newer can compare.
var releaseRe = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// ReleaseTag returns the git tag ("vX.Y.Z") for a release build's version, or
// ok=false when version is not a release (a dev or dirty build).
func ReleaseTag(version string) (tag string, ok bool) {
	v := strings.TrimSpace(version)
	if _, ok := parseTag(v); !ok {
		return "", false
	}
	return "v" + strings.TrimPrefix(v, "v"), true
}

// parseTag splits a release tag into its three numbers; ok=false when tag is
// not X.Y.Z / vX.Y.Z or a component overflows uint64.
func parseTag(tag string) ([3]uint64, bool) {
	m := releaseRe.FindStringSubmatch(strings.TrimSpace(tag))
	if m == nil {
		return [3]uint64{}, false
	}
	var out [3]uint64
	for i := range out {
		n, err := strconv.ParseUint(m[i+1], 10, 64)
		if err != nil {
			return [3]uint64{}, false
		}
		out[i] = n
	}
	return out, true
}

// newer reports whether release tag a is strictly newer than b. Both must
// parse.
func newer(a, b string) bool {
	x, okA := parseTag(a)
	y, okB := parseTag(b)
	if !okA || !okB {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}

// Decide reports whether the follower should request tag given the row's
// current desired version, source and in-flight state. Pure; see the package
// doc for the rules.
func Decide(tag string, cur db.RunnerDesired) bool {
	if cur.UpdateInFlight {
		// The runner is mid-attempt; let it finish against its target.
		return false
	}
	desired := ""
	if cur.Version != nil {
		desired = strings.TrimSpace(*cur.Version)
	}
	if desired == "" {
		// Nothing requested: never, or an operator cleared it — the clear is
		// the operator's retry, so a tag that failed is requested again.
		return true
	}
	if cur.Source == nil || *cur.Source != db.RunnerVersionSourceFollow {
		// An operator's request, or one from a server predating 00021.
		return false
	}
	// Our own earlier target: replace it only with a strictly newer release.
	// A tick never re-requests the same tag, whatever state it ended in (only
	// a clear, above, does). A follow target that is not a release tag can
	// only have come from a writer that does not know the source column (a
	// pre-00021 server kept the 'follow' marker while writing an operator's
	// SHA) — newer() refuses to parse it, so it is left to the operator.
	return newer(tag, desired)
}

// Store is the database capability the follower needs. *db.DB implements it.
type Store interface {
	RunnerDesiredVersion(ctx context.Context) (db.RunnerDesired, error)
	FollowRunnerVersion(ctx context.Context, tag string, prev db.RunnerDesired) (bool, error)
}

var _ Store = (*db.DB)(nil)

// Tick reads runner_control once and, when Decide says so, requests tag.
// Idempotent: once tag is requested, every later tick is a read only. Reports
// whether it wrote.
func Tick(ctx context.Context, st Store, tag string) (bool, error) {
	cur, err := st.RunnerDesiredVersion(ctx)
	if err != nil {
		return false, err
	}
	if !Decide(tag, cur) {
		return false, nil
	}
	wrote, err := st.FollowRunnerVersion(ctx, tag, cur)
	if err != nil {
		return false, fmt.Errorf("request runner %s: %w", tag, err)
	}
	return wrote, nil
}

// Run follows serverVersion until ctx is done: one tick at once, then one per
// interval. It returns immediately — logging why — when serverVersion is not a
// release. A failed tick is logged (once per distinct error) and retried on
// the next interval; it never stops the loop.
func Run(ctx context.Context, st Store, serverVersion string, interval time.Duration) {
	logger := elog.NewLogger("runnerfollow")
	tag, ok := ReleaseTag(serverVersion)
	if !ok {
		logger.Warn("RUNNER_FOLLOW_SERVER_VERSION is on but this is not a release build; the runner's desired version is left alone",
			"server_version", serverVersion)
		return
	}
	logger.Info("runner follows the server release", "tag", tag, "interval", interval)

	var lastErr string
	tick := func() {
		if ctx.Err() != nil {
			// Shutting down: a tick that fired alongside ctx.Done() (select
			// picks either) does no work.
			return
		}
		tctx, cancel := context.WithTimeout(ctx, tickTimeout)
		defer cancel()
		wrote, err := Tick(tctx, st, tag)
		switch {
		case err != nil && ctx.Err() != nil:
			// Cancelled mid-tick: a clean shutdown, not a failure to report.
			// (The tick's own timeout leaves ctx alive and is logged below.)
			return
		case err != nil:
			if err.Error() != lastErr {
				lastErr = err.Error()
				logger.Error("runner follow tick failed; retrying next interval", "tag", tag, "error", err)
			}
		case wrote:
			lastErr = ""
			logger.Info("requested runner self-update to the server release", "tag", tag)
		default:
			lastErr = ""
		}
	}

	tick()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			tick()
		}
	}
}
