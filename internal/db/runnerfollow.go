package db

// The runner's desired version and who owns it (CONTRACT §1.4 "Following the
// server version", migration 00021). Two writers share
// runner_control.desired_runner_version: an operator (SetDesiredRunnerVersion,
// ClearRunnerUpdate — the control API and the dashboard) and, when
// RUNNER_FOLLOW_SERVER_VERSION is on, `earmark mcp` following its own release
// tag (internal/runnerfollow). desired_runner_version_source records which one
// wrote the current value; the decision whether the follower may overwrite it
// is internal/runnerfollow's, and FollowRunnerVersion only applies it if the
// row is still what the follower read.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// desired_runner_version_source values (migration 00021). NULL means no
// request, or one written by a server that predates the column — treated as an
// operator's.
const (
	RunnerVersionSourceOperator = "operator"
	RunnerVersionSourceFollow   = "follow"
)

// RunnerUpdateInFlightBound is how long a runner_update_state 'updating'
// stamp counts as an attempt in flight. While one is, the follower does not
// replace the target (the runner is fetching / swapping / restarting into it);
// past the bound the attempt is presumed crashed — a runner that dies
// mid-update never stamps success or failed — so following is not blocked
// forever. A real attempt (fetch, --self-check, swap, re-exec, model load and
// the new process's first poll) takes a few minutes at most.
const RunnerUpdateInFlightBound = 15 * time.Minute

// updateInFlightSQL is true while runner_control holds an 'updating' stamp
// younger than the bound passed as seconds in $%d. Evaluated on the database
// clock (runner_update_at is stamped with now() there).
const updateInFlightSQL = `COALESCE(runner_control.runner_update_state = 'updating'
	       AND runner_control.runner_update_at > now() - make_interval(secs => $%d::double precision), false)`

// RunnerDesired is runner_control's desired runner version and its owner.
// Both nil for a missing row or no request.
type RunnerDesired struct {
	Version *string // desired_runner_version
	Source  *string // desired_runner_version_source
	// UpdateInFlight: the runner reported 'updating' less than
	// RunnerUpdateInFlightBound ago — it is mid-attempt at Version.
	UpdateInFlight bool
}

var (
	runnerDesiredSQL = fmt.Sprintf(`
		SELECT desired_runner_version, desired_runner_version_source, %s
		  FROM runner_control WHERE id = 1`, fmt.Sprintf(updateInFlightSQL, 1))
	followRunnerVersionSQL = followRunnerVersionBase + `
	   AND NOT ` + fmt.Sprintf(updateInFlightSQL, 4)
	// clearRunnerUpdateSQL (ClearRunnerUpdate) empties the request and its
	// owner; the state resets to 'idle' unless an attempt is in flight, whose
	// 'updating' stamp (state and timestamp) it keeps so the follower's guard
	// still holds. SET expressions all read the pre-update row.
	clearRunnerUpdateSQL = fmt.Sprintf(`
		UPDATE runner_control
		SET desired_runner_version = NULL,
		    desired_runner_version_source = NULL,
		    runner_update_state = CASE WHEN %[1]s THEN runner_control.runner_update_state ELSE 'idle' END,
		    runner_update_error = NULL,
		    runner_update_at = CASE WHEN %[1]s THEN runner_control.runner_update_at ELSE now() END,
		    updated_at = now(),
		    updated_by = $1
		WHERE id = 1`, fmt.Sprintf(updateInFlightSQL, 2))
)

// RunnerDesiredVersion reads the desired runner version, its source and
// whether an update attempt is in flight. A missing row reads as no request.
func (db *DB) RunnerDesiredVersion(ctx context.Context) (RunnerDesired, error) {
	var d RunnerDesired
	err := db.pool.QueryRow(ctx, runnerDesiredSQL, RunnerUpdateInFlightBound.Seconds()).
		Scan(&d.Version, &d.Source, &d.UpdateInFlight)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunnerDesired{}, nil
	}
	if err != nil {
		return RunnerDesired{}, fmt.Errorf("read desired runner version: %w", err)
	}
	return d, nil
}

// followRunnerVersionBase (+ the in-flight guard, followRunnerVersionSQL)
// requests tag as the follower — desired version, source 'follow', state
// 'requested', error cleared, runner_update_at stamped — only if the row still
// holds the (version, source) the caller decided on (a compare-and-set: an
// operator write or another replica's tick in between makes it a no-op) and
// the runner is not mid-attempt (an 'updating' stamp younger than
// RunnerUpdateInFlightBound — so an attempt starting between the read and the
// write also makes it a no-op). It never writes updated_at / updated_by: those
// belong to the pause, bounded-run and phase writers, and gpu-arbiter's legacy
// resume reads updated_by. A missing row is created, as every control writer
// does.
const followRunnerVersionBase = `
	INSERT INTO runner_control (id, desired_runner_version, desired_runner_version_source,
	                            runner_update_state, runner_update_error, runner_update_at)
	VALUES (1, $1, 'follow', 'requested', NULL, now())
	ON CONFLICT (id) DO UPDATE
	   SET desired_runner_version        = EXCLUDED.desired_runner_version,
	       desired_runner_version_source = 'follow',
	       runner_update_state           = 'requested',
	       runner_update_error           = NULL,
	       runner_update_at              = now()
	 WHERE runner_control.desired_runner_version IS NOT DISTINCT FROM $2
	   AND runner_control.desired_runner_version_source IS NOT DISTINCT FROM $3`

// FollowRunnerVersion writes tag as the follower's desired runner version if
// runner_control still holds prev's version and source (the value the caller
// read and decided to replace) and no update attempt is in flight. Reports
// whether it wrote. The caller validates tag.
func (db *DB) FollowRunnerVersion(ctx context.Context, tag string, prev RunnerDesired) (bool, error) {
	if tag == "" {
		return false, errors.New("follow runner version: empty tag")
	}
	ct, err := db.pool.Exec(ctx, followRunnerVersionSQL, tag, prev.Version, prev.Source,
		RunnerUpdateInFlightBound.Seconds())
	if err != nil {
		return false, fmt.Errorf("follow runner version: %w", err)
	}
	return ct.RowsAffected() == 1, nil
}
