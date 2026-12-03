package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/assembledhq/143/internal/models"
)

// Per-target continuity: the orchestrator turn path (design doc 125,
// "Workspace Preparation", "Completion"). These writes are made by the
// worker running a reserved turn, so every one of them is fenced by the
// attempt lock token and the job row, as the result marker is.

// automationRunAttemptFence restricts a write to the run's executing
// attempt under the caller's job lease.
const automationRunAttemptFence = `
		  AND r.dispatch_state = 'executing'
		  AND r.attempt_lock_token = @lock_token
		  AND EXISTS (
			SELECT 1 FROM jobs j
			WHERE j.id = r.job_id AND j.org_id = r.org_id
			  AND j.status = 'running' AND j.lock_token = @lock_token)`

// RecordTurnWorkspace stores the prepared workspace's facts on the executing
// run. Returns false when the attempt fence rejects the write.
func (s *AutomationRunStore) RecordTurnWorkspace(ctx context.Context, orgID, runID, lockToken uuid.UUID, ws models.AutomationTurnWorkspace) (bool, error) {
	if lockToken == uuid.Nil {
		return false, errors.New("record automation turn workspace: lock token is required")
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE automation_runs r
		SET base_sha = COALESCE(NULLIF(@base_sha, ''), base_sha),
		    worker_node_id = COALESCE(NULLIF(@worker_node_id, ''), worker_node_id),
		    restore_snapshot_bytes = COALESCE(@restore_snapshot_bytes, restore_snapshot_bytes),
		    restore_duration_ms = COALESCE(@restore_duration_ms, restore_duration_ms),
		    updated_at = now()
		WHERE r.id = @id AND r.org_id = @org_id`+automationRunAttemptFence,
		pgx.NamedArgs{
			"id": runID, "org_id": orgID, "lock_token": lockToken,
			"base_sha": ws.BaseSHA, "worker_node_id": ws.WorkerNodeID,
			"restore_snapshot_bytes": ws.RestoreSnapshotBytes, "restore_duration_ms": ws.RestoreDurationMS,
		})
	if err != nil {
		return false, fmt.Errorf("record automation turn workspace: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// RecordTurnDuration stores how long the attempt's agent execution took, in
// the transaction that ends the attempt. Returns false when the attempt
// fence rejects the write.
func (s *AutomationRunStore) RecordTurnDuration(ctx context.Context, q DBTX, orgID, runID, lockToken uuid.UUID, durationMS int) (bool, error) {
	if q == nil {
		q = s.db
	}
	tag, err := q.Exec(ctx, `
		UPDATE automation_runs r
		SET turn_duration_ms = @turn_duration_ms, updated_at = now()
		WHERE r.id = @id AND r.org_id = @org_id`+automationRunAttemptFence,
		pgx.NamedArgs{"id": runID, "org_id": orgID, "lock_token": lockToken, "turn_duration_ms": durationMS})
	if err != nil {
		return false, fmt.Errorf("record automation turn duration: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// EndInterruptedAttempt restores the session's pre-turn status for an
// interrupted (drained) attempt without a marker. The run and job rows are
// locked and validated in the same statement as the session write, so a
// paused worker whose job was reclaimed between a check and a write cannot
// reset the next attempt's session: the lock waits for a concurrent claim
// and the predicate is re-evaluated after it. Execution has stopped, so the
// runtime deadlines (the executing-turn marker CountExecutingByOrg reads)
// are cleared with the status: a continuation's pre-turn status is running,
// and leaving the pair in place would make the drained, queued turn count
// against the org quota until it restarts. Returns whether the session was
// updated.
func (s *AutomationRunStore) EndInterruptedAttempt(ctx context.Context, orgID, runID, sessionID, lockToken uuid.UUID, status models.SessionStatus) (bool, error) {
	if lockToken == uuid.Nil {
		return false, errors.New("end interrupted attempt: lock token is required")
	}
	tag, err := s.db.Exec(ctx, `
		WITH owned AS (
			SELECT r.id
			FROM automation_runs r
			JOIN jobs j ON j.id = r.job_id AND j.org_id = r.org_id
			WHERE r.id = @id AND r.org_id = @org_id AND r.session_id = @session_id
			  AND r.dispatch_state = 'executing'
			  AND r.attempt_lock_token = @lock_token
			  AND j.status = 'running' AND j.lock_token = @lock_token
			FOR UPDATE OF r, j
		)
		UPDATE sessions s
		SET status = @status,
		    runtime_soft_deadline_at = NULL,
		    runtime_hard_deadline_at = NULL,
		    last_activity_at = now()
		FROM owned
		WHERE s.id = @session_id AND s.org_id = @org_id`,
		pgx.NamedArgs{"id": runID, "org_id": orgID, "session_id": sessionID, "lock_token": lockToken, "status": status})
	if err != nil {
		return false, fmt.Errorf("end interrupted automation attempt: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// LockAttempt locks the run and job rows of an executing attempt inside
// tx and reports whether the attempt still holds its lease. A concurrent
// attempt claim (which locks the same job row) waits until tx ends, so a
// destructive action taken while the lock is held cannot race a takeover.
func (s *AutomationRunStore) LockAttempt(ctx context.Context, tx pgx.Tx, orgID, runID, lockToken uuid.UUID) (bool, error) {
	if lockToken == uuid.Nil {
		return false, errors.New("lock automation attempt: lock token is required")
	}
	var id uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT r.id
		FROM automation_runs r
		JOIN jobs j ON j.id = r.job_id AND j.org_id = r.org_id
		WHERE r.id = @id AND r.org_id = @org_id
		  AND r.dispatch_state = 'executing'
		  AND r.attempt_lock_token = @lock_token
		  AND j.status = 'running' AND j.lock_token = @lock_token
		FOR UPDATE OF r, j`,
		pgx.NamedArgs{"id": runID, "org_id": orgID, "lock_token": lockToken}).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock automation attempt: %w", err)
	}
	return true, nil
}

// LockEndedAttempt locks the run row of an attempt that has already ended
// itself and reports whether it is still the run's current, uncompleted
// attempt. "Ended" means the attempt's result marker for the current attempt
// is committed under lockToken. Unlike LockAttempt it does not require a live
// job lease: the attempt's own terminal session write can make the lease
// renewal terminalize the job before the attempt's deferred teardown runs, yet
// the session's turn hold still belongs to that attempt. A newer attempt
// rotates attempt_lock_token and a completion moves the run out of executing,
// so both refuse the lock; the row lock serializes this against either.
func (s *AutomationRunStore) LockEndedAttempt(ctx context.Context, tx pgx.Tx, orgID, runID, lockToken uuid.UUID) (bool, error) {
	if lockToken == uuid.Nil {
		return false, errors.New("lock ended automation attempt: lock token is required")
	}
	var id uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT r.id
		FROM automation_runs r
		WHERE r.id = @id AND r.org_id = @org_id
		  AND r.dispatch_state = 'executing'
		  AND r.attempt_lock_token = @lock_token
		  AND EXISTS (
			SELECT 1 FROM automation_run_results m
			WHERE m.run_id = r.id AND m.org_id = r.org_id
			  AND m.attempt = r.attempt AND m.attempt_lock_token = @lock_token)
		FOR UPDATE OF r`,
		pgx.NamedArgs{"id": runID, "org_id": orgID, "lock_token": lockToken}).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock ended automation attempt: %w", err)
	}
	return true, nil
}

// RecordTurnBaseline replaces the run's delta baseline when the turn loses
// the context the reservation assumed (native resume failed after a
// checkpoint restore): the baseline becomes the last completed review.
func (s *AutomationRunStore) RecordTurnBaseline(ctx context.Context, orgID, runID, lockToken uuid.UUID, baselineHeadSHA *string) (bool, error) {
	tag, err := s.db.Exec(ctx, `
		UPDATE automation_runs r
		SET previous_head_sha = @previous_head_sha, updated_at = now()
		WHERE r.id = @id AND r.org_id = @org_id`+automationRunAttemptFence,
		pgx.NamedArgs{"id": runID, "org_id": orgID, "lock_token": lockToken, "previous_head_sha": baselineHeadSHA})
	if err != nil {
		return false, fmt.Errorf("record automation turn baseline: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// RecordContinuationFallback records that a continued turn could not
// restore its checkpoint and is rebuilding the workspace in the same
// session (design doc 125, readiness "rebuild" with restore_failed). The
// delta baseline moves with it: native context is gone, so the last
// completed review is the baseline, or none.
func (s *AutomationRunStore) RecordContinuationFallback(ctx context.Context, orgID, runID, lockToken uuid.UUID, reason models.AutomationRunContinuationReason, baselineHeadSHA *string) (bool, error) {
	if err := reason.Validate(); err != nil {
		return false, err
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE automation_runs r
		SET continuation_mode = @mode, continuation_reason = @reason, previous_head_sha = @previous_head_sha, updated_at = now()
		WHERE r.id = @id AND r.org_id = @org_id`+automationRunAttemptFence,
		pgx.NamedArgs{"id": runID, "org_id": orgID, "lock_token": lockToken, "mode": models.AutomationRunContinuationReconstructed, "reason": reason, "previous_head_sha": baselineHeadSHA})
	if err != nil {
		return false, fmt.Errorf("record automation continuation fallback: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ListCompletedTurnSummaries returns the completed runs of a generation in
// completion order, oldest first, bounded to the newest limit rows. The
// head is the run's resolved head when dispatch resolved one, else the
// delivered head from the run's snapshot.
func (s *AutomationRunStore) ListCompletedTurnSummaries(ctx context.Context, orgID, targetID uuid.UUID, generation, limit int) ([]models.AutomationTurnSummary, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.db.Query(ctx, `
		SELECT id, COALESCE(resolved_head_sha, config_snapshot->'github'->>'head_sha', ''), COALESCE(turn_number, 0),
		       COALESCE(result_summary, ''), to_char(completed_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
		FROM (
			SELECT id, resolved_head_sha, config_snapshot, turn_number, result_summary, completed_at
			FROM automation_runs
			WHERE org_id = @org_id AND target_id = @target_id AND target_generation = @generation
			  AND status = 'completed' AND outcome_reason = 'turn_completed'
			ORDER BY completed_at DESC, id DESC
			LIMIT @limit
		) newest
		ORDER BY completed_at ASC, id ASC`,
		pgx.NamedArgs{"org_id": orgID, "target_id": targetID, "generation": generation, "limit": limit})
	if err != nil {
		return nil, fmt.Errorf("list completed automation turn summaries: %w", err)
	}
	defer rows.Close()
	var out []models.AutomationTurnSummary
	for rows.Next() {
		var item models.AutomationTurnSummary
		if err := rows.Scan(&item.RunID, &item.HeadSHA, &item.TurnNumber, &item.Summary, &item.CompletedAt); err != nil {
			return nil, fmt.Errorf("scan automation turn summary: %w", err)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// CompleteExecutingPreflight ends a reserved run that could not start its
// turn (design doc 125, "Executing preflight outcomes"): an unreachable
// head (stale_head), a lifecycle change since reservation (pr_closed), or
// a failed repository authorization (repository_unavailable). Fenced by the
// attempt lock token and the job row, in one transaction it sets the run's
// terminal status and dispatch_state done, returns the session and its
// primary thread (pending for a fresh generation, running for a claimed
// one) to idle without advancing turn counters, deletes the user
// message the reservation inserted, requests a target wake, and applies a
// pending ownership release. No result marker is written. Returns false
// when the fence rejects the write.
func (s *AutomationRunStore) CompleteExecutingPreflight(ctx context.Context, tx pgx.Tx, orgID, runID, lockToken uuid.UUID, outcome models.AutomationRunOutcomeReason, summary string) (uuid.UUID, bool, error) {
	switch outcome {
	case models.AutomationRunOutcomeStaleHead, models.AutomationRunOutcomePRClosed, models.AutomationRunOutcomeRepositoryUnavailable:
	default:
		return uuid.Nil, false, fmt.Errorf("complete executing preflight: %q is not a preflight outcome", outcome)
	}
	if lockToken == uuid.Nil {
		return uuid.Nil, false, errors.New("complete executing preflight: lock token is required")
	}
	// Target first, then job, then the run: the order every per-target
	// writer uses, so a preflight and a recovery or a lifecycle change
	// cannot deadlock. The caller holds a live lease, so nothing is
	// revoked.
	if err := lockAutomationRunLifecycle(ctx, tx, orgID, runID, false); err != nil {
		if errors.Is(err, ErrAutomationTargetNotFound) {
			return uuid.Nil, false, nil
		}
		return uuid.Nil, false, err
	}
	var sessionID, threadID, targetID uuid.UUID
	err := tx.QueryRow(ctx, `
		UPDATE automation_runs r
		SET status = @status, dispatch_state = 'done', outcome_reason = @outcome,
		    completed_at = now(), result_summary = NULLIF(@summary, ''), updated_at = now()
		WHERE r.id = @id AND r.org_id = @org_id`+automationRunAttemptFence+`
		RETURNING r.session_id, r.thread_id, r.target_id`,
		pgx.NamedArgs{"id": runID, "org_id": orgID, "lock_token": lockToken, "status": outcome.RunStatus(), "outcome": outcome, "summary": summary},
	).Scan(&sessionID, &threadID, &targetID)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("complete executing preflight: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE sessions SET status = 'idle', last_activity_at = now()
		WHERE id = @id AND org_id = @org_id AND status IN ('pending', 'running')`,
		pgx.NamedArgs{"id": sessionID, "org_id": orgID}); err != nil {
		return uuid.Nil, false, fmt.Errorf("release session after preflight: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE session_threads SET status = 'idle'
		WHERE id = @id AND org_id = @org_id AND status IN ('pending', 'running')`,
		pgx.NamedArgs{"id": threadID, "org_id": orgID}); err != nil {
		return uuid.Nil, false, fmt.Errorf("release thread after preflight: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM session_messages
		WHERE org_id = @org_id AND automation_run_id = @run_id AND role = 'user' AND source = @source`,
		pgx.NamedArgs{"org_id": orgID, "run_id": runID, "source": models.SessionMessageSourceAutomationTurn}); err != nil {
		return uuid.Nil, false, fmt.Errorf("delete reservation message after preflight: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE automation_targets SET wake_requested_at = now(), updated_at = now()
		WHERE id = @id AND org_id = @org_id`,
		pgx.NamedArgs{"id": targetID, "org_id": orgID}); err != nil {
		return uuid.Nil, false, fmt.Errorf("request wake after preflight: %w", err)
	}
	if err := applyPendingOwnershipRelease(ctx, tx, orgID, sessionID); err != nil {
		return uuid.Nil, false, err
	}
	return targetID, true, nil
}

// applyPendingOwnershipRelease clears the session's owner marker when the
// owning generation was retired while a run executed
// (ownership_release_pending), and resets the flag.
func applyPendingOwnershipRelease(ctx context.Context, q DBTX, orgID, sessionID uuid.UUID) error {
	_, err := q.Exec(ctx, `
		WITH released AS (
			UPDATE automation_target_sessions g
			SET ownership_release_pending = false, updated_at = now()
			FROM sessions s
			WHERE s.id = @session_id AND s.org_id = @org_id
			  AND g.id = s.automation_owner_generation_id AND g.org_id = s.org_id
			  AND g.ownership_release_pending
			RETURNING g.id
		)
		UPDATE sessions s
		SET automation_owner_generation_id = NULL
		FROM released r
		WHERE s.id = @session_id AND s.org_id = @org_id AND s.automation_owner_generation_id = r.id`,
		pgx.NamedArgs{"session_id": sessionID, "org_id": orgID})
	if err != nil {
		return fmt.Errorf("apply pending ownership release: %w", err)
	}
	return nil
}

// CompleteThreadTurnForAttempt writes the primary thread's turn result in
// the caller's transaction, under the attempt fence and the run row lock. The worker's ordinary thread write is not
// fenced, so a worker that paused past its lease could otherwise overwrite
// the status, turn number, provider session id, summary, and diff of a
// turn that has since been claimed by another run (design doc 125,
// "Retry and recovery"). Returns false when the attempt is no longer ours,
// in which case the thread belongs to a later turn and is left alone.
func (s *AutomationRunStore) CompleteThreadTurnForAttempt(ctx context.Context, tx pgx.Tx, orgID, runID, lockToken, threadID uuid.UUID, turn int, result *models.SessionResult, agentSessionID string) (bool, error) {
	return s.setThreadTurnForAttempt(ctx, tx, orgID, runID, lockToken, threadID, models.ThreadStatusIdle, turn, result, agentSessionID)
}

// FailThreadTurnForAttempt drives the primary thread terminal under the
// same fence, for the failure paths that would otherwise mark a thread a
// later turn is already running on.
func (s *AutomationRunStore) FailThreadTurnForAttempt(ctx context.Context, tx pgx.Tx, orgID, runID, lockToken, threadID uuid.UUID, status models.ThreadStatus, result *models.SessionResult) (bool, error) {
	return s.setThreadTurnForAttempt(ctx, tx, orgID, runID, lockToken, threadID, status, 0, result, "")
}

func (s *AutomationRunStore) setThreadTurnForAttempt(ctx context.Context, tx pgx.Tx, orgID, runID, lockToken, threadID uuid.UUID, status models.ThreadStatus, turn int, result *models.SessionResult, agentSessionID string) (bool, error) {
	if lockToken == uuid.Nil {
		return false, errors.New("complete automation thread turn: lock token is required")
	}
	// The run row is locked first, so the ownership this write is fenced by
	// cannot change while the statement waits for the thread row: a
	// recovery or a later attempt claim blocks behind the same lock.
	owned, lockErr := s.LockAttempt(ctx, tx, orgID, runID, lockToken)
	if lockErr != nil {
		return false, lockErr
	}
	if !owned {
		return false, nil
	}
	var summary, diff, failureCategory *string
	var failureExplanation *string
	if result != nil {
		summary, diff, failureCategory = result.ResultSummary, result.Diff, result.FailureCategory
		failureExplanation = sessionResultFailureExplanation(result)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE session_threads th
		SET status = @status,
		    current_turn = CASE WHEN @current_turn::int > 0 THEN @current_turn::int ELSE th.current_turn END,
		    last_activity_at = now(),
		    completed_at = CASE
		        WHEN @status IN ('completed', 'failed', 'cancelled') THEN now()
		        ELSE th.completed_at
		    END,
		    agent_session_id = COALESCE(@agent_session_id, th.agent_session_id),
		    result_summary = COALESCE(@result_summary, th.result_summary),
		    diff = COALESCE(@diff, th.diff),
		    failure_explanation = @failure_explanation,
		    failure_category = @failure_category
		WHERE th.id = @thread_id AND th.org_id = @org_id
		  AND EXISTS (
			SELECT 1 FROM automation_runs r
			WHERE r.id = @id AND r.org_id = @org_id`+automationRunAttemptFence+`)`,
		pgx.NamedArgs{
			"thread_id": threadID, "org_id": orgID, "id": runID, "lock_token": lockToken,
			"current_turn": turn, "agent_session_id": emptyStringNil(agentSessionID),
			"result_summary": summary, "diff": diff, "status": status,
			"failure_explanation": failureExplanation, "failure_category": failureCategory,
		})
	if err != nil {
		return false, fmt.Errorf("complete automation thread turn: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
