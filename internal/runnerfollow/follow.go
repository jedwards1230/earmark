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
//   - No retry loop. A follow target is requested once; whatever the runner
//     makes of it (success, failed) stays until the server's tag changes.
//   - Forward only. A follow target is replaced only by a strictly newer
//     release, so two replicas of different versions (a rolling update) cannot
//     flap the runner between them. Rolling the server back does not roll the
//     runner back; an operator pins the older tag for that.
//
// The write is a compare-and-set against the row the tick read
// (db.FollowRunnerVersion), so concurrent ticks from several replicas and a
// concurrent operator write are safe: at most one write lands, and never over
// an operator's.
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
// "-dirty" or pre-release suffix, a commit SHA — is not a release.
var releaseRe = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// ReleaseTag returns the git tag ("vX.Y.Z") for a release build's version, or
// ok=false when version is not a release (a dev or dirty build).
func ReleaseTag(version string) (tag string, ok bool) {
	v := strings.TrimSpace(version)
	if !releaseRe.MatchString(v) {
		return "", false
	}
	return "v" + strings.TrimPrefix(v, "v"), true
}

// parseTag splits a release tag into its three numbers.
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
// current desired version and source. Pure; see the package doc for the rules.
func Decide(tag string, cur db.RunnerDesired) bool {
	desired := ""
	if cur.Version != nil {
		desired = strings.TrimSpace(*cur.Version)
	}
	if desired == "" {
		// Nothing requested (never, or an operator cleared it): follow.
		return true
	}
	if cur.Source == nil || *cur.Source != db.RunnerVersionSourceFollow {
		// An operator's request, or one from a server predating 00021.
		return false
	}
	// Our own earlier target: replace it only with a strictly newer release.
	// The same tag is never re-requested, whatever state it ended in. A follow
	// target that is not a release tag can only have come from a writer that
	// does not know the source column — leave it to the operator.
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
		tctx, cancel := context.WithTimeout(ctx, tickTimeout)
		defer cancel()
		wrote, err := Tick(tctx, st, tag)
		switch {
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
