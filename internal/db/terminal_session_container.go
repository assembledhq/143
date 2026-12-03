package db

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// FinalizeAbandonedTerminalSessionContainer clears the container reference of
// a terminal, non-review session whose turn ended without destroying its
// sandbox, so host GC can remove it well before the hard age limit. A turn
// whose teardown was fenced out (for example after losing its job lease) and a
// worker that died between its result and its teardown both leave this shape:
// a terminal status, no turn hold, and a container_id nothing will release.
//
// Every owner that could still use the sandbox is fenced in the same update:
// the turn hold, recovery, queued or running agent jobs, active threads,
// session executors, thread runtimes, previews, sandbox holders and executing
// automation runs. A quiet period after the session's last activity leaves the
// ordinary teardown time to finish first. A true result transfers physical
// destruction to the caller.
func (s *SessionStore) FinalizeAbandonedTerminalSessionContainer(ctx context.Context, orgID, sessionID uuid.UUID, expectedContainerID string) (bool, error) {
	tag, err := s.db.Exec(ctx, `
		UPDATE sessions s
		SET container_id = NULL,
		    worker_node_id = NULL,
		    sandbox_state = CASE WHEN COALESCE(s.snapshot_key, '') = '' THEN 'none' ELSE 'snapshotted' END
		WHERE s.org_id = @org_id
		  AND s.id = @id
		  AND s.container_id = @expected
		  AND s.origin IS DISTINCT FROM 'code_review'
		  AND s.status IN ('completed', 'failed', 'cancelled', 'skipped')
		  AND NOT s.turn_holding_container
		  AND COALESCE(s.recovery_state, '') NOT IN ('queued', 'recovering')
		  AND COALESCE(s.last_activity_at, s.created_at) < clock_timestamp() - interval '10 minutes'
		  AND NOT EXISTS (
		    SELECT 1 FROM jobs j
		    WHERE j.org_id = s.org_id
		      AND j.payload->>'session_id' = s.id::text
		      AND j.status IN ('pending', 'running')
		      AND j.job_type IN ('run_agent', 'continue_session', 'deliver_thread_inbox'))
		  AND NOT EXISTS (
		    SELECT 1 FROM session_threads t
		    WHERE t.org_id = s.org_id AND t.session_id = s.id
		      AND t.status IN ('pending', 'running', 'awaiting_input'))
		  AND NOT EXISTS (
		    SELECT 1 FROM session_executors e
		    WHERE e.org_id = s.org_id AND e.session_id = s.id
		      AND e.status IN ('starting', 'running', 'draining'))
		  AND NOT EXISTS (
		    SELECT 1 FROM thread_runtimes r
		    WHERE r.org_id = s.org_id AND r.session_id = s.id
		      AND r.status IN ('starting', 'live', 'paused', 'draining'))
		  AND NOT EXISTS (
		    SELECT 1 FROM preview_instances p
		    WHERE p.org_id = s.org_id AND p.session_id = s.id
		      AND p.preview_holding_container)
		  AND NOT EXISTS (
		    SELECT 1 FROM session_sandbox_holders h
		    WHERE h.org_id = s.org_id AND h.session_id = s.id
		      AND h.status IN ('active', 'draining')
		      AND h.expires_at > clock_timestamp())
		  AND NOT EXISTS (
		    SELECT 1 FROM automation_runs ar
		    WHERE ar.org_id = s.org_id AND ar.session_id = s.id
		      AND ar.dispatch_state = 'executing')`,
		pgx.NamedArgs{"org_id": orgID, "id": sessionID, "expected": expectedContainerID})
	if err != nil {
		return false, fmt.Errorf("finalize abandoned terminal session container: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}
