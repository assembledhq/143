//go:build integration

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	"github.com/assembledhq/143/internal/services/agent"
	"github.com/assembledhq/143/internal/services/automations"
)

// turnHarness extends the dispatch harness with the orchestrator turn
// path's store adapter and a reserved, attempt-claimed run.
type turnHarness struct {
	*dispatchHarness
	store     *automations.TurnStore
	results   *db.AutomationRunResultStore
	messages  *db.SessionMessageStore
	run       models.AutomationRun
	outcome   automations.DispatchOutcome
	lockToken uuid.UUID
	jobID     uuid.UUID
}

// newTurnHarness reserves a fresh first turn and claims its attempt under
// a running job lease, the state the orchestrator sees when a turn starts.
func newTurnHarness(t *testing.T) *turnHarness {
	t.Helper()
	h := newDispatchHarness(t)
	ctx := context.Background()
	messages := db.NewSessionMessageStore(h.pool)
	results := db.NewAutomationRunResultStore(h.pool)
	th := &turnHarness{
		dispatchHarness: h,
		store:           automations.NewTurnStore(h.pool, h.sessions, h.runs, h.targets, results, messages),
		results:         results,
		messages:        messages,
	}
	run := h.push(t, "1111111111111111111111111111111111111111", recentDeliveryTime())
	th.outcome = h.dispatch(t, run, models.AgentTypeCodex)
	require.Equal(t, automations.DispatchReserved, th.outcome.Kind, "the first turn is reserved")
	th.lockToken = uuid.New()
	th.jobID = th.outcome.JobID
	_, err := h.pool.Exec(ctx, `UPDATE jobs SET status = 'running', lock_token = $2, lease_expires_at = now() + interval '5 minutes' WHERE id = $1`, th.jobID, th.lockToken)
	require.NoError(t, err, "lease the job")
	tx, err := h.pool.Begin(ctx)
	require.NoError(t, err, "begin claim")
	_, owned, err := h.runs.ClaimAttempt(ctx, tx, h.orgID, run.ID, th.jobID, th.lockToken)
	require.NoError(t, err, "claim attempt")
	require.NoError(t, tx.Commit(ctx), "commit claim")
	require.True(t, owned, "the lease holder owns the attempt")
	th.run = h.reload(t, run.ID)
	return th
}

func (h *turnHarness) session(t *testing.T) models.Session {
	t.Helper()
	session, err := h.sessions.GetByID(context.Background(), h.orgID, h.outcome.SessionID)
	require.NoError(t, err, "reload session")
	return session
}

func (h *turnHarness) generation(t *testing.T) models.AutomationTargetSession {
	t.Helper()
	return h.activeGeneration(t, *h.run.TargetID)
}

// TestAutomationTurn_ProvenanceWriterAndGuards proves an owned session's
// snapshot key moves only through PublishCheckpointWithProvenance, together
// with the generation's provenance, and that every other key writer leaves
// an owned session's key alone.
func TestAutomationTurn_ProvenanceWriterAndGuards(t *testing.T) {
	h := newTurnHarness(t)
	ctx := context.Background()
	sessionID := h.outcome.SessionID
	generation := h.generation(t)
	require.Equal(t, &generation.ID, sessionOwnerMarker(t, h.pool, h.orgID, sessionID), "the session is automation-owned")
	fp := "v1:abc"
	head := "1111111111111111111111111111111111111111"

	published, err := h.sessions.PublishCheckpoint(ctx, h.orgID, sessionID, h.lockToken, "agent-1", "snapshots/plain", models.CheckpointKindTurnComplete, models.CheckpointCapabilityFullResume, 10, time.Now(), nil, models.RuntimeStopReasonNone)
	require.NoError(t, err, "plain publish should not error")
	require.False(t, published, "PublishCheckpoint never installs a key on an owned session")

	_, err = h.sessions.PublishCheckpointWithProvenance(ctx, h.orgID, sessionID, h.lockToken, "agent-1", "", models.CheckpointKindTurnComplete, models.CheckpointCapabilityFullResume, 10, time.Now(), models.RuntimeStopReasonNone, models.CheckpointProvenance{GenerationID: generation.ID})
	require.Error(t, err, "provenance requires a key")

	published, err = h.sessions.PublishCheckpointWithProvenance(ctx, h.orgID, sessionID, h.lockToken, "agent-1", "snapshots/other-gen", models.CheckpointKindTurnComplete, models.CheckpointCapabilityFullResume, 10, time.Now(), models.RuntimeStopReasonNone, models.CheckpointProvenance{GenerationID: uuid.New(), HeadSHA: head})
	require.NoError(t, err, "wrong generation should not error")
	require.False(t, published, "a generation that does not own the session cannot publish")

	published, err = h.sessions.PublishCheckpointWithProvenance(ctx, h.orgID, sessionID, uuid.New(), "agent-1", "snapshots/other-lease", models.CheckpointKindTurnComplete, models.CheckpointCapabilityFullResume, 10, time.Now(), models.RuntimeStopReasonNone, models.CheckpointProvenance{GenerationID: generation.ID, HeadSHA: head})
	require.NoError(t, err, "wrong lease should not error")
	require.False(t, published, "the job fence rejects another lease")

	published, err = h.sessions.PublishCheckpointWithProvenance(ctx, h.orgID, sessionID, h.lockToken, "agent-1", "snapshots/turn1", models.CheckpointKindTurnComplete, models.CheckpointCapabilityFullResume, 10, time.Now(), models.RuntimeStopReasonNone, models.CheckpointProvenance{GenerationID: generation.ID, HeadSHA: head, DependencyFingerprint: &fp, ReviewComplete: true})
	require.NoError(t, err, "publish with provenance")
	require.True(t, published, "the owning generation publishes under its lease")
	session := h.session(t)
	require.Equal(t, "snapshots/turn1", *session.SnapshotKey, "the key is installed on the session")
	require.Equal(t, models.CheckpointKindTurnComplete, session.CheckpointKind, "checkpoint kind is recorded")
	require.Equal(t, "agent-1", *session.AgentSessionID, "the native agent session id is recorded")
	generation = h.generation(t)
	require.Equal(t, "snapshots/turn1", *generation.CheckpointSnapshotKey, "provenance names the installed key")
	require.Equal(t, head, *generation.CheckpointHeadSHA, "provenance records the head")
	require.Equal(t, fp, *generation.CheckpointDependencyFingerprint, "provenance records the fingerprint")
	require.True(t, *generation.CheckpointReviewComplete, "a completed turn's checkpoint is review-complete")

	published, err = h.sessions.PublishCheckpointWithProvenance(ctx, h.orgID, sessionID, h.lockToken, "agent-1", "snapshots/stop", models.CheckpointKindGracefulStop, models.CheckpointCapabilityFullResume, 10, time.Now(), models.RuntimeStopReasonUserCancel, models.CheckpointProvenance{GenerationID: generation.ID, HeadSHA: head, ReviewComplete: true})
	require.NoError(t, err, "graceful stop publish")
	require.True(t, published, "graceful stop publishes")
	generation = h.generation(t)
	require.False(t, *generation.CheckpointReviewComplete, "an interrupted checkpoint is never review-complete, whatever the caller says")
	require.Equal(t, "snapshots/stop", *generation.CheckpointSnapshotKey, "provenance follows the checkpoint")

	// Every other key writer leaves the owned session's key alone.
	require.NoError(t, h.sessions.UpdateTurnComplete(ctx, h.orgID, sessionID, 1, nil, "agent-1", "snapshots/bypass"), "turn complete")
	require.Equal(t, "snapshots/stop", *h.session(t).SnapshotKey, "UpdateTurnComplete does not replace an owned session's key")
	require.NoError(t, h.sessions.UpdateWorkspaceSnapshot(ctx, h.orgID, sessionID, "snapshots/bypass", nil), "workspace snapshot")
	require.Equal(t, "snapshots/stop", *h.session(t).SnapshotKey, "UpdateWorkspaceSnapshot does not replace an owned session's key")
	require.NoError(t, h.sessions.UpdateSnapshotInfo(ctx, h.orgID, sessionID, "agent-2", "snapshots/bypass"), "snapshot info")
	require.Equal(t, "snapshots/stop", *h.session(t).SnapshotKey, "UpdateSnapshotInfo does not replace an owned session's key")

	// A keyless publication (a recorded snapshot failure) still lands.
	errText := "upload failed"
	published, err = h.sessions.PublishCheckpoint(ctx, h.orgID, sessionID, h.lockToken, "", "", models.CheckpointKindGracefulStop, models.CheckpointCapabilityFullResume, 0, time.Now(), &errText, models.RuntimeStopReasonNone)
	require.NoError(t, err, "keyless publish")
	require.True(t, published, "an owned session records a checkpoint error without a key")
	session = h.session(t)
	require.Equal(t, "snapshots/stop", *session.SnapshotKey, "the key is untouched")
	require.Equal(t, errText, *session.CheckpointError, "the error is recorded")

	// Promotion of a pending key installs it and clears the provenance.
	require.NoError(t, h.sessions.SetPendingSnapshotKey(ctx, h.orgID, sessionID, "snapshots/pending"), "set pending")
	require.NoError(t, h.sessions.PromotePendingSnapshot(ctx, h.orgID, sessionID, "snapshots/pending"), "promote")
	require.Equal(t, "snapshots/pending", *h.session(t).SnapshotKey, "promotion installs the pending key")
	generation = h.generation(t)
	require.Nil(t, generation.CheckpointSnapshotKey, "promotion without captured provenance clears the generation's provenance")
	require.Nil(t, generation.CheckpointReviewComplete, "including the review flag")
}

// TestAutomationTurn_EndAttemptMarker proves the attempt end commits the
// session status write and the result marker together, and that a lost
// lease rolls both back.
func TestAutomationTurn_EndAttemptMarker(t *testing.T) {
	h := newTurnHarness(t)
	ctx := context.Background()
	sessionID := h.outcome.SessionID
	require.NotEqual(t, models.SessionStatusIdle, h.session(t).Status, "a fresh generation's session is pending until the agent starts")

	marker := &models.AutomationRunResult{
		RunID: h.run.ID, OrgID: h.orgID, Attempt: h.run.Attempt, AttemptLockToken: h.lockToken,
		ThreadID: *h.run.ThreadID, TurnNumber: *h.run.TurnNumber, Outcome: models.AutomationRunResultTurnCompleted, ReviewComplete: true, NativeContext: true,
	}
	err := h.store.EndAttempt(ctx, func(ctx context.Context, tx pgx.Tx, sessions agent.SessionStore) error {
		if err := sessions.UpdateTurnComplete(ctx, h.orgID, sessionID, 1, nil, "agent-1", ""); err != nil {
			return err
		}
		written, err := h.store.WriteResult(ctx, tx, h.orgID, h.jobID, marker)
		if err != nil {
			return err
		}
		require.True(t, written, "the lease holder writes the marker")
		_, err = h.store.RecordTurnDuration(ctx, tx, h.orgID, h.run.ID, h.lockToken, 1234)
		return err
	})
	require.NoError(t, err, "attempt end commits")
	session := h.session(t)
	require.Equal(t, models.SessionStatusIdle, session.Status, "the session is idle")
	require.Equal(t, 1, session.CurrentTurn, "the turn counted")
	stored, err := h.results.GetByRun(ctx, h.orgID, h.run.ID)
	require.NoError(t, err, "marker exists")
	require.Equal(t, models.AutomationRunResultTurnCompleted, stored.Outcome, "marker outcome")
	require.True(t, stored.ReviewComplete, "marker review flag")
	run := h.reload(t, h.run.ID)
	require.Equal(t, 1234, *run.TurnDurationMS, "turn duration recorded in the same transaction")

	// A second attempt end with a lost lease rolls everything back.
	_, err = h.pool.Exec(ctx, `UPDATE sessions SET status = 'running' WHERE id = $1`, sessionID)
	require.NoError(t, err, "put the session back to running")
	stale := *marker
	stale.Attempt = h.run.Attempt + 1
	stale.AttemptLockToken = uuid.New()
	stale.Outcome = models.AutomationRunResultAgentFailed
	err = h.store.EndAttempt(ctx, func(ctx context.Context, tx pgx.Tx, sessions agent.SessionStore) error {
		if err := sessions.UpdateResult(ctx, h.orgID, sessionID, models.SessionStatusFailed, &models.SessionResult{}); err != nil {
			return err
		}
		written, err := h.store.WriteResult(ctx, tx, h.orgID, h.jobID, &stale)
		if err != nil {
			return err
		}
		if !written {
			return agent.ErrAutomationAttemptLost
		}
		return nil
	})
	require.ErrorIs(t, err, agent.ErrAutomationAttemptLost, "a rejected marker fails the attempt end")
	require.Equal(t, models.SessionStatusRunning, h.session(t).Status, "the status write rolled back with the marker")
	stored, err = h.results.GetByRun(ctx, h.orgID, h.run.ID)
	require.NoError(t, err, "marker still exists")
	require.Equal(t, models.AutomationRunResultTurnCompleted, stored.Outcome, "the earlier marker stands")
}

// TestAutomationTurn_CompletePreflight proves a reserved run that could not
// start ends without a marker: terminal status, dispatch done, session and
// thread released without counting a turn, reservation message deleted,
// wake requested, pending ownership release applied; and that the fence
// rejects another lease.
func TestAutomationTurn_CompletePreflight(t *testing.T) {
	h := newTurnHarness(t)
	ctx := context.Background()
	sessionID := h.outcome.SessionID
	var messages int
	require.NoError(t, h.pool.QueryRow(ctx, `SELECT count(*) FROM session_messages WHERE org_id = $1 AND automation_run_id = $2`, h.orgID, h.run.ID).Scan(&messages), "count messages")
	require.Equal(t, 1, messages, "the reservation inserted the turn's user message")

	done, err := h.store.CompletePreflight(ctx, h.orgID, h.run.ID, uuid.New(), models.AutomationRunOutcomeStaleHead, "stale")
	require.NoError(t, err, "wrong lease should not error")
	require.False(t, done, "the fence rejects another lease")
	require.Equal(t, models.AutomationRunStatusRunning, h.reload(t, h.run.ID).Status, "the run is untouched")

	_, err = h.pool.Exec(ctx, `UPDATE automation_target_sessions SET ownership_release_pending = true WHERE id = $1`, h.generation(t).ID)
	require.NoError(t, err, "mark the release pending, as a retirement during execution would")
	done, err = h.store.CompletePreflight(ctx, h.orgID, h.run.ID, h.lockToken, models.AutomationRunOutcomeStaleHead, "the pull request head is no longer reachable")
	require.NoError(t, err, "preflight completes")
	require.True(t, done, "the lease holder completes the preflight")
	run := h.reload(t, h.run.ID)
	require.Equal(t, models.AutomationRunStatusSkipped, run.Status, "stale_head skips the run")
	require.Equal(t, models.AutomationRunDispatchDone, *run.DispatchState, "dispatch is done")
	require.Equal(t, models.AutomationRunOutcomeStaleHead, *run.OutcomeReason, "outcome recorded")
	session := h.session(t)
	require.Equal(t, models.SessionStatusIdle, session.Status, "the session is released")
	require.Equal(t, 0, session.CurrentTurn, "no turn was counted")
	var threadStatus string
	require.NoError(t, h.pool.QueryRow(ctx, `SELECT status FROM session_threads WHERE id = $1`, *h.run.ThreadID).Scan(&threadStatus), "thread status")
	require.Equal(t, "idle", threadStatus, "the primary thread is released")
	require.NoError(t, h.pool.QueryRow(ctx, `SELECT count(*) FROM session_messages WHERE org_id = $1 AND automation_run_id = $2`, h.orgID, h.run.ID).Scan(&messages), "count messages")
	require.Equal(t, 0, messages, "the reservation message is deleted because no assistant turn happened")
	target, err := h.targets.GetByID(ctx, h.orgID, *h.run.TargetID)
	require.NoError(t, err, "reload target")
	require.NotNil(t, target.WakeRequestedAt, "a wake is requested for the next waiter")
	require.Nil(t, sessionOwnerMarker(t, h.pool, h.orgID, sessionID), "the pending ownership release cleared the marker")
	_, err = h.results.GetByRun(ctx, h.orgID, h.run.ID)
	require.Error(t, err, "no marker is written for a preflight outcome")
}

// TestAutomationTurn_WorkspaceAndPromptBookkeeping proves the fenced
// workspace record, the prompt rewrite of the reservation message, the
// assistant message attribution, and the ordered summaries of completed
// turns.
func TestAutomationTurn_WorkspaceAndPromptBookkeeping(t *testing.T) {
	h := newTurnHarness(t)
	ctx := context.Background()
	sessionID := h.outcome.SessionID
	base := "0000000000000000000000000000000000000000"
	bytes := int64(4096)
	ms := 250

	recorded, err := h.store.RecordTurnWorkspace(ctx, h.orgID, h.run.ID, uuid.New(), models.AutomationTurnWorkspace{BaseSHA: base})
	require.NoError(t, err, "wrong lease should not error")
	require.False(t, recorded, "the fence rejects another lease")
	recorded, err = h.store.RecordTurnWorkspace(ctx, h.orgID, h.run.ID, h.lockToken, models.AutomationTurnWorkspace{BaseSHA: base, WorkerNodeID: "node-a", RestoreSnapshotBytes: &bytes, RestoreDurationMS: &ms})
	require.NoError(t, err, "record workspace")
	require.True(t, recorded, "the lease holder records the workspace")
	run := h.reload(t, h.run.ID)
	require.Equal(t, base, *run.BaseSHA, "base sha recorded")
	require.Equal(t, "node-a", *run.WorkerNodeID, "worker node recorded")
	require.Equal(t, bytes, *run.RestoreSnapshotBytes, "restore bytes recorded")
	require.Equal(t, ms, *run.RestoreDurationMS, "restore duration recorded")

	updated, err := h.store.UpdateTurnPrompt(ctx, h.orgID, h.run.ID, "rendered prompt")
	require.NoError(t, err, "update prompt")
	require.True(t, updated, "the reservation message is rewritten")
	var content string
	require.NoError(t, h.pool.QueryRow(ctx, `SELECT content FROM session_messages WHERE org_id = $1 AND automation_run_id = $2 AND role = 'user'`, h.orgID, h.run.ID).Scan(&content), "read prompt")
	require.Equal(t, "rendered prompt", content, "the transcript shows the rendered prompt")

	assistant := &models.SessionMessage{SessionID: sessionID, OrgID: h.orgID, ThreadID: h.run.ThreadID, TurnNumber: *h.run.TurnNumber, Role: models.MessageRoleAssistant, Content: "Looks good."}
	require.NoError(t, h.messages.Create(ctx, assistant), "create assistant message")
	require.NoError(t, h.store.TagAssistantMessage(ctx, h.orgID, sessionID, *h.run.ThreadID, *h.run.TurnNumber, h.run.ID), "tag assistant message")
	var tagged uuid.UUID
	require.NoError(t, h.pool.QueryRow(ctx, `SELECT automation_run_id FROM session_messages WHERE id = $1`, assistant.ID).Scan(&tagged), "read tag")
	require.Equal(t, h.run.ID, tagged, "the assistant message is attributed to the run")

	// Two completed turns, then a third run: summaries come back oldest
	// first with their heads.
	h.finishTurn(t, h.run, "1111111111111111111111111111111111111111")
	_, err = h.pool.Exec(ctx, `UPDATE automation_runs SET result_summary = 'first review' WHERE id = $1`, h.run.ID)
	require.NoError(t, err, "summarize the first turn")
	run2 := h.push(t, "2222222222222222222222222222222222222222", recentDeliveryTime().Add(time.Second))
	second := h.dispatch(t, run2, models.AgentTypeCodex)
	require.Equal(t, automations.DispatchReserved, second.Kind, "second turn reserved")
	h.finishTurn(t, run2, "2222222222222222222222222222222222222222")
	_, err = h.pool.Exec(ctx, `UPDATE automation_runs SET result_summary = 'second review', completed_at = now() + interval '1 second' WHERE id = $1`, run2.ID)
	require.NoError(t, err, "summarize the second turn")
	summaries, err := h.store.ListCompletedTurnSummaries(ctx, h.orgID, *h.run.TargetID, 1, 5)
	require.NoError(t, err, "list summaries")
	require.Len(t, summaries, 2, "both completed turns are listed")
	require.Equal(t, "first review", summaries[0].Summary, "oldest first")
	require.Equal(t, "1111111111111111111111111111111111111111", summaries[0].HeadSHA, "the first turn's head")
	require.Equal(t, "second review", summaries[1].Summary, "newest last")
	require.Equal(t, 2, summaries[1].TurnNumber, "turn numbers are carried")
	require.Equal(t, "2222222222222222222222222222222222222222", summaries[1].HeadSHA, "the second turn's resolved head")
}

// TestAutomationTurn_AttemptFenceHelpers proves the marker-free fences the
// drain and restore-fallback paths rely on.
func TestAutomationTurn_AttemptFenceHelpers(t *testing.T) {
	h := newTurnHarness(t)
	ctx := context.Background()

	sessionID := h.outcome.SessionID
	updated, err := h.store.EndInterruptedAttempt(ctx, h.orgID, h.run.ID, sessionID, uuid.New(), models.SessionStatusIdle)
	require.NoError(t, err, "interrupted end with another token")
	require.False(t, updated, "another token cannot end the attempt")
	require.NotEqual(t, models.SessionStatusIdle, h.session(t).Status, "the session is untouched")
	_, err = h.pool.Exec(ctx, `UPDATE jobs SET status = 'pending', lock_token = NULL WHERE id = $1`, h.jobID)
	require.NoError(t, err, "reclaim the job")
	updated, err = h.store.EndInterruptedAttempt(ctx, h.orgID, h.run.ID, sessionID, h.lockToken, models.SessionStatusIdle)
	require.NoError(t, err, "interrupted end after reclaim")
	require.False(t, updated, "a reclaimed job no longer ends the attempt")
	require.NotEqual(t, models.SessionStatusIdle, h.session(t).Status, "the session is untouched after the reclaim")
	_, err = h.pool.Exec(ctx, `UPDATE jobs SET status = 'running', lock_token = $2 WHERE id = $1`, h.jobID, h.lockToken)
	require.NoError(t, err, "restore the lease")
	// The attempt reached BeginRuntime before the drain: its deadlines are
	// the executing-turn marker the org quota counts.
	_, err = h.pool.Exec(ctx, `UPDATE sessions SET runtime_soft_deadline_at = now(), runtime_hard_deadline_at = now() WHERE id = $1`, sessionID)
	require.NoError(t, err, "install the executing-turn marker")
	updated, err = h.store.EndInterruptedAttempt(ctx, h.orgID, h.run.ID, sessionID, h.lockToken, models.SessionStatusIdle)
	require.NoError(t, err, "interrupted end")
	require.True(t, updated, "the lease holder ends the interrupted attempt")
	restored := h.session(t)
	require.Equal(t, models.SessionStatusIdle, restored.Status, "the session is restored in the same fenced statement")
	require.Nil(t, restored.RuntimeHardDeadlineAt, "the interrupted attempt no longer counts as executing")
	require.Nil(t, restored.RuntimeSoftDeadlineAt, "the soft deadline is cleared with the hard one")
	_, err = h.results.GetByRun(ctx, h.orgID, h.run.ID)
	require.Error(t, err, "the drain path writes no marker")

	tx, err := h.pool.Begin(ctx)
	require.NoError(t, err, "begin lock")
	locked, err := h.store.LockAttempt(ctx, tx, h.orgID, h.run.ID, uuid.New())
	require.NoError(t, err, "lock with another token")
	require.False(t, locked, "another token cannot lock the attempt")
	locked, err = h.store.LockAttempt(ctx, tx, h.orgID, h.run.ID, h.lockToken)
	require.NoError(t, err, "lock attempt")
	require.True(t, locked, "the lease holder locks the attempt")
	require.NoError(t, tx.Rollback(ctx), "release the lock")

	moved := "1111111111111111111111111111111111111111"
	recorded, err := h.store.RecordTurnBaseline(ctx, h.orgID, h.run.ID, uuid.New(), &moved)
	require.NoError(t, err, "baseline with another token")
	require.False(t, recorded, "the fence rejects another lease")
	recorded, err = h.store.RecordTurnBaseline(ctx, h.orgID, h.run.ID, h.lockToken, &moved)
	require.NoError(t, err, "baseline")
	require.True(t, recorded, "the lease holder moves the baseline")
	require.Equal(t, moved, *h.reload(t, h.run.ID).PreviousHeadSHA, "the baseline is persisted")

	baseline := "1111111111111111111111111111111111111111"
	recorded, err = h.store.RecordContinuationFallback(ctx, h.orgID, h.run.ID, uuid.New(), models.AutomationRunContinuationReasonRestoreFailed, &baseline)
	require.NoError(t, err, "fallback with another token")
	require.False(t, recorded, "the fence rejects another lease")
	recorded, err = h.store.RecordContinuationFallback(ctx, h.orgID, h.run.ID, h.lockToken, models.AutomationRunContinuationReasonRestoreFailed, &baseline)
	require.NoError(t, err, "fallback")
	require.True(t, recorded, "the lease holder records the fallback")
	run := h.reload(t, h.run.ID)
	require.Equal(t, models.AutomationRunContinuationReconstructed, *run.ContinuationMode, "the run is reconstructed")
	require.Equal(t, models.AutomationRunContinuationReasonRestoreFailed, *run.ContinuationReason, "with restore_failed")
	require.Equal(t, baseline, *run.PreviousHeadSHA, "the baseline moved to the last completed review")
}

// TestAutomationTurn_DispatchRestrictsCapabilitySnapshot proves both
// dispatch paths install the run's snapshot restricted to the positive
// per-target allowlist: write and publishing grants are dropped and the
// read capabilities are capped at read, whatever the organization granted.
func TestAutomationTurn_DispatchRestrictsCapabilitySnapshot(t *testing.T) {
	h := newDispatchHarness(t)
	ctx := context.Background()
	t0 := recentDeliveryTime()
	granted := `[{"id":"publishing","access_level":"publish","source":"policy","granted_at":"2026-09-19T10:00:00Z","config":{}},
		{"id":"session_history","access_level":"write","source":"policy","granted_at":"2026-09-19T10:00:00Z","config":{}},
		{"id":"slack_notifications","access_level":"write","source":"policy","granted_at":"2026-09-19T10:00:00Z","config":{}},
		{"id":"team_docs","access_level":"read","source":"policy","granted_at":"2026-09-19T10:00:00Z","config":{}}]`
	expect := func(t *testing.T, sessionID uuid.UUID) {
		t.Helper()
		session, err := h.sessions.GetByID(ctx, h.orgID, sessionID)
		require.NoError(t, err, "reload session")
		var ids []string
		for _, item := range session.CapabilitySnapshot {
			ids = append(ids, string(item.ID))
			require.Equal(t, models.AgentCapabilityAccessRead, item.AccessLevel, "%s is capped at read", item.ID)
		}
		require.Equal(t, []string{"session_history", "team_docs"}, ids, "only allowlisted capabilities survive")
	}

	run1 := h.push(t, "1111111111111111111111111111111111111111", t0)
	_, err := h.pool.Exec(ctx, `UPDATE automation_runs SET capability_snapshot = $2::jsonb WHERE id = $1`, run1.ID, granted)
	require.NoError(t, err, "grant the run a broad snapshot")
	run1 = h.reload(t, run1.ID)
	first := h.dispatch(t, run1, models.AgentTypeCodex)
	require.Equal(t, automations.DispatchReserved, first.Kind, "first run is reserved")
	expect(t, first.SessionID)

	h.finishTurn(t, run1, "1111111111111111111111111111111111111111")
	run2 := h.push(t, "2222222222222222222222222222222222222222", t0.Add(time.Second))
	_, err = h.pool.Exec(ctx, `UPDATE automation_runs SET capability_snapshot = $2::jsonb WHERE id = $1`, run2.ID, granted)
	require.NoError(t, err, "grant the second run a broad snapshot")
	run2 = h.reload(t, run2.ID)
	second := h.dispatch(t, run2, models.AgentTypeCodex)
	require.Equal(t, automations.DispatchReserved, second.Kind, "second run is reserved")
	require.Equal(t, models.AutomationRunContinuationContinued, second.ContinuationMode, "the second run continues")
	expect(t, second.SessionID)
}

// TestAutomationTurn_EndedAttemptReleasesItsOwnSandbox reproduces a turn that
// wrote its failed result, then lost its job lease to the renewal check that
// terminalizes jobs of terminal sessions, before its deferred teardown ran.
// The lease-fenced release refuses; the marker-fenced release still frees the
// attempt's own hold so the container can be destroyed, while refusing any
// attempt that did not end or whose run moved on.
func TestAutomationTurn_EndedAttemptReleasesItsOwnSandbox(t *testing.T) {
	h := newTurnHarness(t)
	ctx := context.Background()
	sessionID := h.outcome.SessionID
	container := "sandbox-" + uuid.NewString()
	_, err := h.pool.Exec(ctx, `UPDATE sessions SET container_id = $2, turn_holding_container = TRUE WHERE id = $1`, sessionID, container)
	require.NoError(t, err, "the attempt holds its sandbox")

	owned, _, _, err := h.store.ReleaseEndedTurnHold(ctx, h.orgID, sessionID, h.run.ID, h.lockToken)
	require.NoError(t, err, "release before the marker")
	require.False(t, owned, "an attempt that has not written its result cannot use the marker fence")

	marker := &models.AutomationRunResult{
		RunID: h.run.ID, OrgID: h.orgID, Attempt: h.run.Attempt, AttemptLockToken: h.lockToken,
		ThreadID: *h.run.ThreadID, TurnNumber: *h.run.TurnNumber, Outcome: models.AutomationRunResultAgentFailed,
	}
	err = h.store.EndAttempt(ctx, func(ctx context.Context, tx pgx.Tx, sessions agent.SessionStore) error {
		written, err := h.store.WriteResult(ctx, tx, h.orgID, h.jobID, marker)
		if err != nil {
			return err
		}
		require.True(t, written, "the lease holder writes its marker")
		return sessions.UpdateResult(ctx, h.orgID, sessionID, models.SessionStatusFailed, &models.SessionResult{})
	})
	require.NoError(t, err, "the failed attempt ends")

	// The executor's lease renewal sees the terminal session and fails the job.
	_, err = h.pool.Exec(ctx, `UPDATE jobs SET status = 'failed', lock_token = NULL, lease_expires_at = NULL WHERE id = $1`, h.jobID)
	require.NoError(t, err, "terminalize the job as the renewal check does")

	owned, _, _, err = h.store.ReleaseTurnHold(ctx, h.orgID, sessionID, h.run.ID, h.lockToken)
	require.NoError(t, err, "lease-fenced release")
	require.False(t, owned, "the lease fence refuses an attempt whose job is gone")
	require.True(t, h.session(t).TurnHoldingContainer, "the refused release leaves the hold")

	owned, _, _, err = h.store.ReleaseEndedTurnHold(ctx, h.orgID, sessionID, h.run.ID, uuid.New())
	require.NoError(t, err, "marker-fenced release with another token")
	require.False(t, owned, "another attempt's token cannot release this hold")

	owned, destroyNow, released, err := h.store.ReleaseEndedTurnHold(ctx, h.orgID, sessionID, h.run.ID, h.lockToken)
	require.NoError(t, err, "marker-fenced release")
	require.True(t, owned, "the ended attempt still owns its hold")
	require.True(t, destroyNow, "nothing else holds the sandbox")
	require.Equal(t, container, released, "the release names the attempt's container")
	require.False(t, h.session(t).TurnHoldingContainer, "the hold is released")

	cleared, err := h.sessions.FinalizeContainerDestroy(ctx, h.orgID, sessionID, container)
	require.NoError(t, err, "finalize destroy")
	require.True(t, cleared, "the teardown now owns the destroy")
	require.Nil(t, h.session(t).ContainerID, "the container reference is cleared before the destroy")
}

// TestAutomationTurn_EndedAttemptFenceRefusesAMovedRun proves the marker
// fence refuses once a newer attempt claimed the run or the run completed.
func TestAutomationTurn_EndedAttemptFenceRefusesAMovedRun(t *testing.T) {
	tests := []struct {
		name string
		move string
	}{
		{name: "a newer attempt claimed the run", move: `UPDATE automation_runs SET attempt_lock_token = gen_random_uuid() WHERE id = $1`},
		{name: "the run was completed", move: `UPDATE automation_runs SET dispatch_state = 'done' WHERE id = $1`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newTurnHarness(t)
			ctx := context.Background()
			sessionID := h.outcome.SessionID
			_, err := h.pool.Exec(ctx, `UPDATE sessions SET container_id = 'sandbox-held', turn_holding_container = TRUE WHERE id = $1`, sessionID)
			require.NoError(t, err, "the session's sandbox is held")
			marker := &models.AutomationRunResult{
				RunID: h.run.ID, OrgID: h.orgID, Attempt: h.run.Attempt, AttemptLockToken: h.lockToken,
				ThreadID: *h.run.ThreadID, TurnNumber: *h.run.TurnNumber, Outcome: models.AutomationRunResultAgentFailed,
			}
			err = h.store.EndAttempt(ctx, func(ctx context.Context, tx pgx.Tx, _ agent.SessionStore) error {
				_, err := h.store.WriteResult(ctx, tx, h.orgID, h.jobID, marker)
				return err
			})
			require.NoError(t, err, "write the marker")
			_, err = h.pool.Exec(ctx, tt.move, h.run.ID)
			require.NoError(t, err, "move the run on")

			owned, _, _, err := h.store.ReleaseEndedTurnHold(ctx, h.orgID, sessionID, h.run.ID, h.lockToken)
			require.NoError(t, err, "marker-fenced release")
			require.False(t, owned, "the fence refuses a run that moved on")
			require.True(t, h.session(t).TurnHoldingContainer, "the hold now belongs to whoever moved the run")
		})
	}
}

// TestAutomationTurn_GCReclaimsAbandonedTerminalSessionContainer proves the
// sandbox GC's CAS clears a terminal, unheld session's container only once no
// owner remains, against the real schema.
func TestAutomationTurn_GCReclaimsAbandonedTerminalSessionContainer(t *testing.T) {
	tests := []struct {
		name        string
		setup       string
		wantCleared bool
	}{
		{name: "a terminal unheld quiet session is reclaimed", wantCleared: true},
		{name: "an executing automation run keeps it", setup: `UPDATE automation_runs SET dispatch_state = 'executing' WHERE session_id = $1`},
		{name: "a turn hold keeps it", setup: `UPDATE sessions SET turn_holding_container = TRUE WHERE id = $1`},
		{name: "a non-terminal session keeps it", setup: `UPDATE sessions SET status = 'idle' WHERE id = $1`},
		{name: "recent activity keeps it", setup: `UPDATE sessions SET last_activity_at = now() WHERE id = $1`},
		{name: "a queued recovery keeps it", setup: `UPDATE sessions SET recovery_state = 'queued' WHERE id = $1`},
		{name: "a running thread keeps it", setup: `UPDATE session_threads SET status = 'running' WHERE session_id = $1`},
		{name: "a pending agent job keeps it", setup: `INSERT INTO jobs (org_id, queue, job_type, payload, status) SELECT org_id, 'default', 'continue_session', jsonb_build_object('session_id', id::text), 'pending' FROM sessions WHERE id = $1`},
		{name: "a code review session uses the review finalizers", setup: `UPDATE sessions SET origin = 'code_review' WHERE id = $1`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newTurnHarness(t)
			ctx := context.Background()
			sessionID := h.outcome.SessionID
			container := "sandbox-" + uuid.NewString()
			_, err := h.pool.Exec(ctx, `UPDATE automation_runs SET dispatch_state = 'done' WHERE id = $1`, h.run.ID)
			require.NoError(t, err, "the turn's run completed")
			_, err = h.pool.Exec(ctx, `UPDATE jobs SET status = 'failed', lock_token = NULL WHERE id = $1`, h.jobID)
			require.NoError(t, err, "the turn's job is gone")
			_, err = h.pool.Exec(ctx, `UPDATE session_threads SET status = 'failed' WHERE session_id = $1`, sessionID)
			require.NoError(t, err, "the turn's thread is terminal")
			_, err = h.pool.Exec(ctx, `UPDATE sessions SET status = 'failed', container_id = $2, turn_holding_container = FALSE, last_activity_at = now() - interval '1 hour' WHERE id = $1`, sessionID, container)
			require.NoError(t, err, "the teardown left the container referenced")
			if tt.setup != "" {
				_, err = h.pool.Exec(ctx, tt.setup, sessionID)
				require.NoError(t, err, "install the owner under test")
			}

			cleared, err := h.sessions.FinalizeAbandonedTerminalSessionContainer(ctx, h.orgID, sessionID, "another-container")
			require.NoError(t, err, "CAS with another container id")
			require.False(t, cleared, "the CAS only clears the expected container")
			cleared, err = h.sessions.FinalizeAbandonedTerminalSessionContainer(ctx, uuid.New(), sessionID, container)
			require.NoError(t, err, "CAS under another org")
			require.False(t, cleared, "the CAS is scoped to the session's org")

			cleared, err = h.sessions.FinalizeAbandonedTerminalSessionContainer(ctx, h.orgID, sessionID, container)
			require.NoError(t, err, "CAS")
			require.Equal(t, tt.wantCleared, cleared, "whether the GC owns the destroy")
			if tt.wantCleared {
				require.Nil(t, h.session(t).ContainerID, "the reference is cleared before the destroy")
			} else {
				require.Equal(t, container, *h.session(t).ContainerID, "the reference is kept for its owner")
			}
		})
	}
}
