package codereview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	threadsvc "github.com/assembledhq/143/internal/services/thread"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var errRecheckAdmissionChanged = errors.New("review inputs changed during admission")
var errRecheckNeedsFull = errors.New("review requires a full assessment")

func (s *Service) requestAssessmentReview(ctx context.Context, req ScheduleRequestInput, fromWake ...bool) (ScheduleRequestResult, error) {
	if s.scheduling == nil || !s.scheduling.rechecksEnabled || s.scheduling.assessmentCapture == nil {
		return ScheduleRequestResult{}, fmt.Errorf("code review rechecks unavailable")
	}
	recovering := len(fromWake) > 0 && fromWake[0]
	if req.Mode == models.CodeReviewForceFresh && (strings.TrimSpace(req.Reason) == "" || utf8.RuneCountInString(req.Reason) > 2000) {
		return ScheduleRequestResult{}, fmt.Errorf("force_fresh requires a reason of at most 2000 characters")
	}
	state, err := s.GetSchedule(ctx, req.OrgID, req.PullRequestID)
	if errors.Is(err, pgx.ErrNoRows) {
		latest, loadErr := s.metadata.GetLatestByPullRequest(ctx, req.OrgID, req.PullRequestID)
		if errors.Is(loadErr, pgx.ErrNoRows) {
			repoID, repoErr := s.scheduling.store.GetRepositoryIDForPR(ctx, req.OrgID, req.PullRequestID)
			if repoErr != nil {
				return ScheduleRequestResult{}, repoErr
			}
			state.RepositoryID = repoID
		} else if loadErr != nil {
			return ScheduleRequestResult{}, loadErr
		} else {
			state.RepositoryID = latest.RepositoryID
		}
	} else if err != nil {
		return ScheduleRequestResult{}, err
	}
	requestContext := assessmentRequestContext(req)
	ordinaryHash, err := reviewRequestHash(req.PullRequestID, req.Mode, requestContext, false)
	if err != nil {
		return ScheduleRequestResult{}, err
	}
	forcedHash, err := reviewRequestHash(req.PullRequestID, req.Mode, requestContext, true)
	if err != nil {
		return ScheduleRequestResult{}, err
	}
	legacyHash, err := reviewRequestHash(req.PullRequestID, models.CodeReviewReviewNow, requestContext, false)
	if err != nil {
		return ScheduleRequestResult{}, err
	}
	kind := "github"
	if req.RequesterID != nil {
		kind = "ui"
	}
	if !recovering {
		existing, lookupErr := s.scheduling.store.GetRequestByIdentity(ctx, req.OrgID, kind, req.RequestID.String())
		if lookupErr == nil {
			legacyReplay := req.Mode == models.CodeReviewRecheck && existing.Mode == models.CodeReviewReviewNow && existing.InputHash == legacyHash
			if !legacyReplay && (existing.Mode != req.Mode || (existing.InputHash != ordinaryHash && existing.InputHash != forcedHash)) {
				return ScheduleRequestResult{}, db.ErrCodeReviewRequestConflict
			}
			return s.existingAssessmentRequestResult(ctx, req, existing)
		}
		if !errors.Is(lookupErr, pgx.ErrNoRows) {
			return ScheduleRequestResult{}, lookupErr
		}
	}
	resolved, err := s.policies.ResolveRepositoryReviewPolicy(ctx, req.OrgID, state.RepositoryID)
	if err != nil {
		return ScheduleRequestResult{}, err
	}
	if !resolved.Config.Enabled {
		return s.rejectDisabledEvidenceAdmission(ctx, req, kind, state, recovering)
	}
	if req.Mode == models.CodeReviewRecheck && !resolved.Config.ContinuationPolicy.Effective().Enabled {
		return s.requestLegacyAssessmentReview(ctx, req, state.RepositoryID, requestContext, recovering)
	}
	if req.Mode == models.CodeReviewForceFresh {
		return s.requestFullAssessmentReview(ctx, req, state.RepositoryID, requestContext, true, recovering)
	}
	forcedPending, err := pendingForcedFull(state.PendingInput)
	if err != nil {
		return ScheduleRequestResult{}, err
	}
	if forcedPending {
		return s.queuePendingAssessmentCapture(ctx, req, state.RepositoryID, requestContext, ordinaryHash, kind)
	}
	baseline, baselineErr := s.scheduling.store.GetLatestFullBaseline(ctx, req.OrgID, req.PullRequestID)
	if errors.Is(baselineErr, pgx.ErrNoRows) {
		return s.requestLegacyAssessmentReview(ctx, req, state.RepositoryID, requestContext, recovering)
	}
	if baselineErr != nil {
		return ScheduleRequestResult{}, baselineErr
	}
	// Capture network and image bytes outside the PR transaction. A fresh UUID
	// keeps each attempted snapshot immutable even when a prior request failed.
	captured, captureErr := s.scheduling.assessmentCapture.CaptureAssessmentInputs(ctx, AssessmentInputCaptureRequest{
		OrgID: req.OrgID, RepositoryID: state.RepositoryID, PullRequestID: req.PullRequestID,
		SessionID: baseline.SessionID, AssessmentID: uuid.New(), RequestContext: requestContext,
	})
	if errors.Is(captureErr, ErrAssessmentPolicyDisabled) {
		return s.rejectDisabledEvidenceAdmission(ctx, req, kind, state, recovering)
	}
	if errors.Is(captureErr, ErrReviewIneligible) {
		cancelClosed := recovering && captured.Snapshot.State != "" && captured.Snapshot.State != "open"
		return s.rejectIneligibleAssessmentCapture(ctx, req, state.RepositoryID, ordinaryHash, kind, state, cancelClosed, captureErr)
	}
	if errors.Is(captureErr, ErrAssessmentReuseUnavailable) || errors.Is(captureErr, models.ErrInvalidCodeReviewGuidanceFile) || errors.Is(captureErr, models.ErrIncompleteCodeReviewGuidance) {
		return s.failRecheckCapture(ctx, req, state.RepositoryID, ordinaryHash, kind, captureErr, state)
	}
	if captureErr != nil {
		return s.queuePendingAssessmentCapture(ctx, req, state.RepositoryID, requestContext, ordinaryHash, kind, recheckCaptureFailureAttempt{cause: captureErr, expected: state})
	}
	// Capacity and active-work waits preserve request age. Only an actual
	// successful capture ends this request's provider-failure episode.
	captureTargetChanged := false
	if err := s.scheduling.store.WithLockedPR(ctx, req.OrgID, state.RepositoryID, req.PullRequestID, func(tx pgx.Tx, current *models.CodeReviewPRState) error {
		if !captureFailureTargetMatches(current, state) {
			captureTargetChanged = true
			return nil
		}
		if current.PendingRequestID == nil || (current.HeadSHA != "" && current.HeadSHA != captured.Snapshot.HeadSHA) || (current.BaseSHA != "" && current.BaseSHA != captured.Snapshot.BaseSHA) || (current.BaseRef != "" && current.BaseRef != captured.Snapshot.BaseRef) {
			return nil
		}
		_, err := tx.Exec(ctx, `UPDATE code_review_requests SET capture_failure_started_at=NULL,capture_failure_clock_tracked=true WHERE org_id=$1 AND id=$2 AND source_kind=$3 AND source_identity=$4 AND mode=$5 AND input_hash IN ($6,$7) AND status='pending'`, req.OrgID, current.PendingRequestID, kind, req.RequestID.String(), req.Mode, ordinaryHash, forcedHash)
		return err
	}); err != nil {
		return ScheduleRequestResult{}, err
	}
	if captureTargetChanged {
		return s.queuePendingAssessmentCapture(ctx, req, state.RepositoryID, requestContext, ordinaryHash, kind, recheckCaptureFailureAttempt{expected: state})
	}
	latest, err := s.scheduling.store.GetLatestAssessment(ctx, req.OrgID, req.PullRequestID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return ScheduleRequestResult{}, err
	}
	var previous *RecheckPrevious
	if err == nil {
		manifest, decodeErr := decodeAssessmentManifest(latest.InputManifest)
		if decodeErr == nil {
			previous = &RecheckPrevious{Inputs: manifest, Completed: latest.Status == models.CodeReviewAssessmentCompleted,
				EvidenceValidated: latest.Status == models.CodeReviewAssessmentCompleted && len(latest.StructuredOutcome) > 0}
		}
		if latest.ReviewScope == models.CodeReviewScopeEvidenceOnly && latest.Status == models.CodeReviewAssessmentFailed {
			previous = &RecheckPrevious{Completed: true, EvidenceValidated: false}
		}
	}
	policy := captured.Policy.Config()
	if !policy.ContinuationPolicy.Effective().Enabled {
		return s.requestLegacyAssessmentReview(ctx, req, state.RepositoryID, requestContext, recovering)
	}
	baselineFacts := baselineForPlanning(baseline, policy, captured.Files)
	plan := PlanReviewRecheck(RecheckPlanInput{Current: &captured.Manifest, Baseline: baselineFacts, Previous: previous})
	if plan.Route == RecheckRouteWait {
		return s.queuePendingAssessmentCapture(ctx, req, state.RepositoryID, requestContext, ordinaryHash, kind, recheckCaptureFailureAttempt{expected: state})
	}
	if plan.Route == RecheckRouteFull && !(latest.Status == models.CodeReviewAssessmentReserved || latest.Status == models.CodeReviewAssessmentRunning || latest.Status == models.CodeReviewAssessmentPublishing) {
		return s.requestFullAssessmentReview(ctx, req, state.RepositoryID, requestContext, true, recovering)
	}
	result, err := s.admitCapturedAssessment(ctx, req, captured, baseline, latest, plan, ordinaryHash, kind, requestContext, state)
	if errors.Is(err, ErrReviewIneligible) {
		return s.rejectDisabledEvidenceAdmission(ctx, req, kind, state, recovering)
	}
	if errors.Is(err, errRecheckNeedsFull) {
		return s.requestFullAssessmentReview(ctx, req, state.RepositoryID, requestContext, true, recovering)
	}
	if errors.Is(err, errRecheckAdmissionChanged) {
		return s.queuePendingAssessmentCapture(ctx, req, state.RepositoryID, requestContext, ordinaryHash, kind, recheckCaptureFailureAttempt{expected: state})
	}
	return result, err
}

func assessmentRequestContext(req ScheduleRequestInput) *ReviewRequestContext {
	overrideSizeLimits := req.Mode == models.CodeReviewReviewNow && req.OverrideSizeLimits
	useReviewHistory := req.Mode == models.CodeReviewReviewNow && req.UseReviewHistory
	if req.RequestContext != nil {
		request := normalizeReviewRequestContext(req.RequestContext)
		if request != nil {
			request.UseReviewHistory = request.UseReviewHistory || useReviewHistory
			if overrideSizeLimits {
				request.OverrideSizeLimits = true
				request.OverrideReviewSessionID = req.OverrideReviewSessionID
			}
			return request
		}
	}
	if strings.TrimSpace(req.Reason) == "" && !overrideSizeLimits && !useReviewHistory {
		return nil
	}
	request := &ReviewRequestContext{Source: "ui", Body: strings.TrimSpace(req.Reason), OverrideSizeLimits: overrideSizeLimits, UseReviewHistory: useReviewHistory}
	if overrideSizeLimits {
		request.OverrideReviewSessionID = req.OverrideReviewSessionID
	}
	return request
}

func decodeAssessmentManifest(raw json.RawMessage) (ReviewInputManifest, error) {
	var m ReviewInputManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, err
	}
	return m, ValidateReviewInputManifest(m)
}

func pendingForcedFull(raw json.RawMessage) (bool, error) {
	if len(raw) == 0 {
		return false, nil
	}
	var pending scheduledReviewIntent
	if err := json.Unmarshal(raw, &pending); err != nil {
		return false, err
	}
	return pending.Mode == models.CodeReviewForceFresh || pending.Force, nil
}

func baselineForPlanning(a models.CodeReviewAssessment, policy models.CodeReviewPolicyConfig, files []PullRequestFile) *RecheckBaseline {
	m, err := decodeAssessmentManifest(a.InputManifest)
	if err != nil {
		return nil
	}
	b := &RecheckBaseline{Inputs: m, CompletedFull: a.Status == models.CodeReviewAssessmentCompleted && a.ReviewScope == models.CodeReviewScopeFull, CoverageComplete: a.CoverageComplete}
	if !b.CompletedFull || !b.CoverageComplete {
		return b
	}
	var outcome struct {
		DescriptionAssessments []struct {
			Key    string `json:"key"`
			Status string `json:"status"`
		} `json:"description_assessments"`
		RiskReasons      []models.CodeReviewRiskReason `json:"risk_reasons"`
		CoverageComplete bool                          `json:"coverage_complete"`
	}
	requirements := ApplicableDescriptionRequirements(policy, files)
	if err := json.Unmarshal(a.StructuredOutcome, &outcome); err != nil || !outcome.CoverageComplete || len(outcome.DescriptionAssessments) != len(requirements) {
		b.CoverageComplete = false
		return b
	}
	var storedReasons []models.CodeReviewRiskReason
	if err := json.Unmarshal(a.RiskReasonDetails, &storedReasons); err != nil || len(storedReasons) != len(outcome.RiskReasons) {
		b.CoverageComplete = false
		return b
	}
	for i, r := range outcome.RiskReasons {
		if r.Code != storedReasons[i].Code {
			b.CoverageComplete = false
			return b
		}
		b.RiskReasons = append(b.RiskReasons, r.Code)
	}
	byKey := make(map[string]models.CodeReviewDescriptionRequirement, len(requirements))
	for _, r := range requirements {
		if r.Key == "" {
			b.CoverageComplete = false
			return b
		}
		byKey[r.Key] = r
	}
	seen := make(map[string]bool, len(byKey))
	for _, r := range outcome.DescriptionAssessments {
		requirement, ok := byKey[r.Key]
		if !ok || seen[r.Key] {
			b.CoverageComplete = false
			return b
		}
		seen[r.Key] = true
		switch r.Status {
		case "missing":
			if requirement.Required {
				b.MissingRequirements = append(b.MissingRequirements, RecheckMissingRequirement{ID: r.Key, EvidenceKind: string(requirement.EvidenceKind)})
			}
		case "satisfied", "not_applicable":
		default:
			b.CoverageComplete = false
			return b
		}
	}
	return b
}

func (s *Service) existingAssessmentRequestResult(ctx context.Context, req ScheduleRequestInput, record db.CodeReviewRequestRecord) (ScheduleRequestResult, error) {
	state, err := s.GetSchedule(ctx, req.OrgID, req.PullRequestID)
	if err != nil {
		return ScheduleRequestResult{}, err
	}
	disposition := models.CodeReviewRequestQueued
	switch record.Status {
	case "satisfied":
		disposition = models.CodeReviewRequestReused
	case "joined":
		disposition = models.CodeReviewRequestJoined
	case "cancelled", "superseded", "failed":
		disposition = models.CodeReviewRequestCancelled
	}
	result := ScheduleRequestResult{RequestID: req.RequestID, SessionID: record.SessionID, AssessmentID: record.AssessmentID, Disposition: disposition, Schedule: state}
	if record.Mode == models.CodeReviewRecheck && record.Status == "failed" && record.SessionID == nil && record.AssessmentID == nil {
		return result, ErrRecheckUnavailable
	}
	return result, nil
}

func (s *Service) requestFullAssessmentReview(ctx context.Context, req ScheduleRequestInput, repoID uuid.UUID, context *ReviewRequestContext, force, recovering bool) (ScheduleRequestResult, error) {
	source := req.TriggerSource
	if source == "" {
		source = models.CodeReviewTriggerSourceSlashCommand
	}
	input := ReviewChangedInput{OrgID: req.OrgID, RepositoryID: repoID, PullRequestID: req.PullRequestID, ExplicitRequest: !recovering, GitHubDeliveryID: req.RequestID.String(), RequestContext: context, ChangeReason: assessmentFullFallbackReason, TriggerSource: source}
	result, err := s.scheduleReview(ctx, input, req.Mode, force, req.RequesterID)
	if err != nil {
		return ScheduleRequestResult{}, err
	}
	state, err := s.GetSchedule(ctx, req.OrgID, req.PullRequestID)
	if err != nil {
		return ScheduleRequestResult{}, err
	}
	disposition := models.CodeReviewRequestQueued
	if result.Reused {
		disposition = models.CodeReviewRequestJoined
		if !result.Deferred {
			disposition = models.CodeReviewRequestReused
		}
	}
	if result.IgnoredReason == "cancelled" {
		disposition = models.CodeReviewRequestCancelled
	}
	var sessionID *uuid.UUID
	if result.SessionID != uuid.Nil {
		sessionID = &result.SessionID
	}
	return ScheduleRequestResult{RequestID: req.RequestID, SessionID: sessionID, Disposition: disposition, Schedule: state}, nil
}

func (s *Service) requestLegacyAssessmentReview(ctx context.Context, req ScheduleRequestInput, repoID uuid.UUID, requestContext *ReviewRequestContext, recovering bool) (ScheduleRequestResult, error) {
	req.Mode = models.CodeReviewReviewNow
	return s.requestFullAssessmentReview(ctx, req, repoID, requestContext, false, recovering)
}

type recheckCaptureFailureAttempt struct {
	cause    error
	expected models.CodeReviewPRState
}

func captureFailureTargetMatches(current *models.CodeReviewPRState, expected models.CodeReviewPRState) bool {
	closedDuringCapture := current.State == models.CodeReviewScheduleClosed && expected.State != models.CodeReviewScheduleClosed
	return !closedDuringCapture && captureRequestOwnersMatch(current.PendingRequestID, expected.PendingRequestID) && current.Generation == expected.Generation && current.HeadSHA == expected.HeadSHA && current.BaseSHA == expected.BaseSHA && current.BaseRef == expected.BaseRef
}

func captureRequestOwnersMatch(current, expected *uuid.UUID) bool {
	return current == nil && expected == nil || current != nil && expected != nil && *current == *expected
}

func (s *Service) queuePendingAssessmentCapture(ctx context.Context, req ScheduleRequestInput, repoID uuid.UUID, context *ReviewRequestContext, hash, kind string, captureFailure ...recheckCaptureFailureAttempt) (ScheduleRequestResult, error) {
	var result ScheduleRequestResult
	failed := false
	err := s.scheduling.store.WithLockedPR(ctx, req.OrgID, repoID, req.PullRequestID, func(tx pgx.Tx, state *models.CodeReviewPRState) error {
		var err error
		failed, err = s.queuePendingAssessmentCaptureInTx(ctx, tx, state, req, context, hash, kind, &result, captureFailure...)
		return err
	})
	if err != nil {
		return result, err
	}
	if failed {
		record, err := s.scheduling.store.GetRequestByIdentity(ctx, req.OrgID, kind, req.RequestID.String())
		if err != nil {
			return result, err
		}
		s.logger.Warn().Err(captureFailure[0].cause).Str("org_id", req.OrgID.String()).Str("pull_request_id", req.PullRequestID.String()).Str("request_id", req.RequestID.String()).Msg("evidence recheck capture episode expired")
		return s.existingAssessmentRequestResult(ctx, req, record)
	}
	state, err := s.GetSchedule(ctx, req.OrgID, req.PullRequestID)
	if err != nil {
		return result, err
	}
	result.RequestID = req.RequestID
	result.Schedule = state
	return result, nil
}

// The caller holds the PR lock; a stale outcome may requeue intake but
// cannot mutate a newer capture episode or replace a newer explicit owner.
func (s *Service) queuePendingAssessmentCaptureInTx(ctx context.Context, tx pgx.Tx, state *models.CodeReviewPRState, req ScheduleRequestInput, context *ReviewRequestContext, hash, kind string, result *ScheduleRequestResult, captureFailure ...recheckCaptureFailureAttempt) (bool, error) {
	actualFailure := len(captureFailure) > 0 && captureFailure[0].cause != nil
	id, duplicate, err := db.RecordCodeReviewRequest(ctx, tx, req.OrgID, state.RepositoryID, req.PullRequestID, kind, req.RequestID.String(), req.Mode, hash, state.Generation+1, req.RequesterID)
	if err != nil {
		return false, err
	}
	if duplicate {
		var status string
		var sessionID, assessmentID *uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT status,session_id,assessment_id FROM code_review_requests WHERE org_id=$1 AND id=$2`, req.OrgID, id).Scan(&status, &sessionID, &assessmentID); err != nil {
			return false, err
		}
		if status != "pending" {
			result.Disposition = models.CodeReviewRequestJoined
			if status == "satisfied" {
				result.Disposition = models.CodeReviewRequestReused
			} else if status == "cancelled" || status == "superseded" || status == "failed" {
				result.Disposition = models.CodeReviewRequestCancelled
			}
			result.SessionID = sessionID
			result.AssessmentID = assessmentID
			return false, nil
		}
		if !actualFailure && (len(captureFailure) == 0 || captureFailureTargetMatches(state, captureFailure[0].expected)) && state.PendingRequestID != nil && *state.PendingRequestID == id {
			result.Disposition = models.CodeReviewRequestQueued
			return false, nil
		}
	}
	if len(captureFailure) > 0 && !captureFailureTargetMatches(state, captureFailure[0].expected) {
		// A revision change fences the old capture's outcome and episode
		// clock. Only an owner installed during that capture supersedes
		// the caller; automatic synchronization may have no explicit owner.
		result.Disposition = models.CodeReviewRequestQueued
		newerOwner := state.PendingRequestID != nil && *state.PendingRequestID != id && !captureRequestOwnersMatch(state.PendingRequestID, captureFailure[0].expected.PendingRequestID)
		if newerOwner || state.State == models.CodeReviewScheduleClosed {
			status := "superseded"
			if state.State == models.CodeReviewScheduleClosed {
				status = "cancelled"
			}
			_, err := tx.Exec(ctx, `UPDATE code_review_requests SET status=$3 WHERE org_id=$1 AND id=$2 AND status='pending'`, req.OrgID, id, status)
			result.Disposition = models.CodeReviewRequestCancelled
			return false, err
		}
		if state.PendingRequestID != nil && *state.PendingRequestID == id {
			// The same request already owns the newer target. Preserve its
			// exact intent, age, retry deadline and unknown/known episode.
			return false, nil
		}
		actualFailure = false
	}
	if actualFailure {
		now := s.scheduling.now()
		var started time.Time
		// A legacy request's absent clock is unknown, rather than proof of
		// success. Preserve its old deadline until a real capture ends it.
		if err := tx.QueryRow(ctx, `UPDATE code_review_requests SET capture_failure_started_at=COALESCE(capture_failure_started_at,CASE WHEN capture_failure_clock_tracked THEN $3::timestamptz ELSE COALESCE($4::timestamptz,$3::timestamptz) END),capture_failure_clock_tracked=true WHERE org_id=$1 AND id=$2 AND status='pending' RETURNING capture_failure_started_at`, req.OrgID, id, now, state.FirstPendingAt).Scan(&started); err != nil {
			return false, err
		}
		if now.Sub(started) >= 15*time.Minute {
			return true, failRecheckCaptureInTx(ctx, tx, state, req.OrgID, id)
		}
	}
	forcePending, err := pendingForcedFull(state.PendingInput)
	if err != nil {
		return false, err
	}
	if forcePending {
		_, err = tx.Exec(ctx, `UPDATE code_review_requests SET status='superseded' WHERE org_id=$1 AND id=$2 AND status='pending'`, req.OrgID, id)
		result.Disposition = models.CodeReviewRequestCancelled
		return false, err
	}
	if state.PendingRequestID != nil && *state.PendingRequestID != id {
		if _, err := tx.Exec(ctx, `UPDATE code_review_requests SET status='superseded' WHERE org_id=$1 AND id=$2 AND status='pending'`, req.OrgID, *state.PendingRequestID); err != nil {
			return false, err
		}
	}
	if state.Generation == 0 {
		state.Generation = 1
	}
	if _, err := tx.Exec(ctx, `UPDATE code_review_requests SET target_generation=$3 WHERE org_id=$1 AND id=$2 AND status='pending'`, req.OrgID, id, state.Generation); err != nil {
		return false, err
	}
	source := req.TriggerSource
	if source == "" {
		source = models.CodeReviewTriggerSourceSlashCommand
	}
	input := ReviewChangedInput{OrgID: req.OrgID, RepositoryID: state.RepositoryID, PullRequestID: req.PullRequestID, ExplicitRequest: true, GitHubDeliveryID: req.RequestID.String(), RequestContext: context, TriggerSource: source}
	state.PendingInput, err = db.EncodeCodeReviewScheduleInput(scheduledReviewIntent{Input: input, Mode: models.CodeReviewRecheck, RequesterID: req.RequesterID})
	if err != nil {
		return false, err
	}
	state.PendingRequestID = &id
	now := s.scheduling.now()
	if state.FirstPendingAt == nil {
		state.FirstPendingAt = &now
	}
	state.State = models.CodeReviewScheduleWaiting
	state.WaitReason = models.CodeReviewWaitContext
	retry := now.Add(15 * time.Second)
	if state.RetryAt != nil && state.RetryAt.After(retry) {
		retry = *state.RetryAt
	}
	state.RetryAt = &retry
	result.Disposition = models.CodeReviewRequestQueued
	return false, db.UpsertCodeReviewWake(ctx, tx, req.OrgID, req.PullRequestID, retry)
}

func (s *Service) admitCapturedAssessment(ctx context.Context, req ScheduleRequestInput, captured AssessmentInputCaptureResult, baseline, previous models.CodeReviewAssessment, plan RecheckPlan, hash, kind string, requestContext *ReviewRequestContext, expected models.CodeReviewPRState) (ScheduleRequestResult, error) {
	var result ScheduleRequestResult
	err := s.scheduling.store.WithLockedPR(ctx, req.OrgID, captured.Manifest.Code.RepositoryID, req.PullRequestID, func(tx pgx.Tx, state *models.CodeReviewPRState) error {
		assessments := db.NewCodeReviewAssessmentStore(tx)
		current, err := assessments.GetLatestForPR(ctx, req.OrgID, req.PullRequestID)
		if err != nil {
			return err
		}
		if current.ID != previous.ID {
			return fmt.Errorf("%w: predecessor changed", errRecheckAdmissionChanged)
		}
		currentBaseline, err := assessments.GetByID(ctx, req.OrgID, baseline.ID)
		if err != nil || currentBaseline.Status != models.CodeReviewAssessmentCompleted {
			return fmt.Errorf("%w: full baseline changed", errRecheckAdmissionChanged)
		}
		resolved, err := db.NewCodeReviewStore(tx).ResolveRepositoryReviewPolicy(ctx, req.OrgID, state.RepositoryID)
		if err != nil {
			return err
		}
		if !resolved.Config.Enabled {
			return ErrReviewIneligible
		}
		if resolved.Policy == nil || resolved.Policy.ID != captured.Policy.ID || resolved.Policy.Version != captured.Policy.Version || !resolved.Config.ContinuationPolicy.Effective().Enabled {
			return errRecheckNeedsFull
		}
		if state.RepositoryID != captured.Manifest.Code.RepositoryID || captured.Manifest.Code.HeadSHA != captured.Snapshot.HeadSHA || captured.Manifest.Code.BaseSHA != captured.Snapshot.BaseSHA || captured.Manifest.Code.BaseRef != captured.Snapshot.BaseRef {
			return fmt.Errorf("%w: captured revision changed", errRecheckAdmissionChanged)
		}
		if !captureFailureTargetMatches(state, expected) || plan.Route != RecheckRouteFull && (state.HeadSHA != "" && state.HeadSHA != captured.Snapshot.HeadSHA || state.BaseSHA != "" && state.BaseSHA != captured.Snapshot.BaseSHA || state.BaseRef != "" && state.BaseRef != captured.Snapshot.BaseRef) {
			return fmt.Errorf("%w: pending target changed during capture", errRecheckAdmissionChanged)
		}
		// The pull request store was refreshed by capture; the admission lock
		// verifies it still names the same immutable target.
		pr, err := db.NewPullRequestStore(tx).GetByID(ctx, req.OrgID, req.PullRequestID)
		if err != nil {
			return err
		}
		if pr.HeadSHA == nil || *pr.HeadSHA != captured.Manifest.Code.HeadSHA || pr.BaseSHA == nil || *pr.BaseSHA != captured.Manifest.Code.BaseSHA {
			return fmt.Errorf("%w: synchronized pull request changed", errRecheckAdmissionChanged)
		}
		requestID, duplicate, err := db.RecordCodeReviewRequest(ctx, tx, req.OrgID, state.RepositoryID, req.PullRequestID, kind, req.RequestID.String(), req.Mode, hash, state.Generation+1, req.RequesterID)
		if err != nil {
			return err
		}
		if duplicate {
			var status string
			var existingAssessment, sessionID *uuid.UUID
			if err := tx.QueryRow(ctx, `SELECT status,assessment_id,session_id FROM code_review_requests WHERE org_id=$1 AND id=$2`, req.OrgID, requestID).Scan(&status, &existingAssessment, &sessionID); err != nil {
				return err
			}
			if status != "pending" {
				result = ScheduleRequestResult{RequestID: req.RequestID, AssessmentID: existingAssessment, SessionID: sessionID, Disposition: models.CodeReviewRequestJoined}
				return settleCapturedAssessmentPending(ctx, tx, state, requestID, current)
			}
		}
		forcePending, err := pendingForcedFull(state.PendingInput)
		if err != nil {
			return err
		}
		if forcePending {
			_, err = tx.Exec(ctx, `UPDATE code_review_requests SET status='superseded' WHERE org_id=$1 AND id=$2 AND status='pending'`, req.OrgID, requestID)
			result = ScheduleRequestResult{RequestID: req.RequestID, Disposition: models.CodeReviewRequestCancelled}
			return err
		}
		if current.Status == models.CodeReviewAssessmentReserved || current.Status == models.CodeReviewAssessmentRunning || current.Status == models.CodeReviewAssessmentPublishing {
			if current.InputDigest == captured.Manifest.InputDigest {
				_, err = tx.Exec(ctx, `UPDATE code_review_requests SET status='joined',assessment_id=$3,session_id=$4 WHERE org_id=$1 AND id=$2 AND status='pending'`, req.OrgID, requestID, current.ID, current.SessionID)
				if err != nil {
					return err
				}
				result = ScheduleRequestResult{RequestID: req.RequestID, AssessmentID: &current.ID, SessionID: &current.SessionID, Disposition: models.CodeReviewRequestJoined}
				return settleCapturedAssessmentPending(ctx, tx, state, requestID, current)
			}
			result = ScheduleRequestResult{RequestID: req.RequestID, Disposition: models.CodeReviewRequestQueued}
			return queuePendingAssessmentInTx(ctx, s, tx, state, req, requestContext, requestID)
		}
		active, err := db.HasActiveCodeReview(ctx, tx, req.OrgID, req.PullRequestID, codeReviewJobEnqueueGracePeriod)
		if err != nil {
			return err
		}
		if active {
			result = ScheduleRequestResult{RequestID: req.RequestID, Disposition: models.CodeReviewRequestQueued}
			return queuePendingAssessmentInTx(ctx, s, tx, state, req, requestContext, requestID)
		}
		facts := baselineForPlanning(currentBaseline, resolved.Config, captured.Files)
		manifest, decodeErr := decodeAssessmentManifest(current.InputManifest)
		var predecessor *RecheckPrevious
		if decodeErr == nil {
			predecessor = &RecheckPrevious{Inputs: manifest, Completed: current.Status == models.CodeReviewAssessmentCompleted, EvidenceValidated: current.Status == models.CodeReviewAssessmentCompleted && len(current.StructuredOutcome) > 0}
		}
		lockedPlan := PlanReviewRecheck(RecheckPlanInput{Current: &captured.Manifest, Baseline: facts, Previous: predecessor})
		if lockedPlan != plan {
			return fmt.Errorf("%w: locked plan %s/%s differs from %s/%s", errRecheckAdmissionChanged, lockedPlan.Route, lockedPlan.Reason, plan.Route, plan.Reason)
		}
		if lockedPlan.Route == RecheckRouteFull {
			return errRecheckNeedsFull
		}
		if lockedPlan.Route == RecheckRouteReuse {
			_, err = tx.Exec(ctx, `UPDATE code_review_requests SET status='satisfied',assessment_id=$3,session_id=$4 WHERE org_id=$1 AND id=$2 AND status='pending'`, req.OrgID, requestID, current.ID, current.SessionID)
			if err != nil {
				return err
			}
			state.CurrentAssessmentID = &current.ID
			result = ScheduleRequestResult{RequestID: req.RequestID, AssessmentID: &current.ID, SessionID: &current.SessionID, Disposition: models.CodeReviewRequestReused}
			return settleCapturedAssessmentPending(ctx, tx, state, requestID, current)
		}
		if lockedPlan.Route != RecheckRouteEvidenceOnly {
			return errRecheckAdmissionChanged
		}
		if s.sandboxAdmission {
			available, err := db.CodeReviewSandboxAvailable(ctx, tx, req.OrgID, currentBaseline.SessionID)
			if err != nil {
				return err
			}
			if !available {
				result = ScheduleRequestResult{RequestID: req.RequestID, Disposition: models.CodeReviewRequestQueued}
				if err := queuePendingAssessmentInTx(ctx, s, tx, state, req, requestContext, requestID); err != nil {
					return err
				}
				state.WaitReason = models.CodeReviewWaitCapacity
				return nil
			}
		}
		if captured.VisualEvidence.AssessmentID == nil || *captured.VisualEvidence.AssessmentID == uuid.Nil {
			return errRecheckAdmissionChanged
		}
		assessmentID := *captured.VisualEvidence.AssessmentID
		manifestRaw, err := json.Marshal(captured.Manifest)
		if err != nil {
			return err
		}
		generation := current.Generation + 1
		var priorPublished *uuid.UUID
		published, err := assessments.GetLatestPublishedForPR(ctx, req.OrgID, req.PullRequestID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			priorPublished = &published.ID
		}
		capture := models.CodeReviewAssessmentCapture{ID: assessmentID, OrgID: req.OrgID, RepositoryID: state.RepositoryID, PullRequestID: req.PullRequestID, PolicyID: captured.Policy.ID, SessionID: currentBaseline.SessionID, Generation: generation, SourceAssessmentID: &currentBaseline.ID, PreviousAssessmentID: &current.ID, PreviousPublishedAssessmentID: priorPublished,
			BaseSHA: captured.Manifest.Code.BaseSHA, BaseRef: captured.Manifest.Code.BaseRef, HeadSHA: captured.Manifest.Code.HeadSHA, InputVersion: captured.Manifest.InputVersion,
			CodeDigest: captured.Manifest.CodeDigest, ContractDigest: captured.Manifest.ContractDigest, IntentDigest: captured.Manifest.IntentDigest, VisualDigest: captured.Manifest.VisualDigest, RequestDigest: captured.Manifest.RequestDigest, GateDigest: captured.Manifest.GateDigest, InputDigest: captured.Manifest.InputDigest, InputManifest: manifestRaw,
			ReviewScope: models.CodeReviewScopeEvidenceOnly, RouteReason: models.CodeReviewAssessmentRouteReason(lockedPlan.Reason), PublicationKey: "code-review-assessment:" + assessmentID.String()}
		_, _, err = assessments.Create(ctx, capture)
		if err != nil {
			return err
		}
		if err = assessments.LinkVisualEvidence(ctx, req.OrgID, assessmentID); err != nil {
			return err
		}
		_, err = db.NewJobStore(tx).EnqueueWithOpts(ctx, req.OrgID, db.EnqueueOpts{Queue: "agent", JobType: models.JobTypeRunCodeReviewRecheck, Payload: struct {
			OrgID        uuid.UUID `json:"org_id"`
			AssessmentID uuid.UUID `json:"assessment_id"`
		}{req.OrgID, assessmentID}, DedupeKey: recheckDedupePtr("code_review_recheck:" + assessmentID.String()), Priority: 5, MaxAttempts: 8})
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE code_review_requests SET assessment_id=$3,session_id=$4,target_generation=$5 WHERE org_id=$1 AND id=$2`, req.OrgID, requestID, assessmentID, currentBaseline.SessionID, state.Generation)
		if err != nil {
			return err
		}
		state.ActiveAssessmentID = &assessmentID
		state.CurrentAssessmentID = &assessmentID
		state.ActiveSessionID = &currentBaseline.SessionID
		state.State = models.CodeReviewScheduleRunning
		state.WaitReason = models.CodeReviewWaitNone
		state.PendingInput = nil
		state.PendingRequestID = nil
		state.FirstPendingAt = nil
		state.EligibleAt = nil
		state.RetryAt = nil
		result = ScheduleRequestResult{RequestID: req.RequestID, AssessmentID: &assessmentID, SourceAssessmentID: &currentBaseline.ID, SessionID: &currentBaseline.SessionID, Disposition: models.CodeReviewRequestQueued}
		return nil
	})
	if err != nil {
		return ScheduleRequestResult{}, err
	}
	state, err := s.GetSchedule(ctx, req.OrgID, req.PullRequestID)
	if err != nil {
		return ScheduleRequestResult{}, err
	}
	result.Schedule = state
	return result, nil
}

func recheckDedupePtr(v string) *string { return &v }

type evidenceReviewThreadCanceller interface {
	CancelThreadTurn(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, int) (models.SessionThread, error)
}

// Force fresh is already durable before this runs. The marker and exact-turn
// cancellation remain recoverable if delivering the interrupt fails or the
// process stops before delivery. The completed full baseline is never changed.
func (s *Service) cancelForcedEvidenceAssessment(ctx context.Context, orgID, prID uuid.UUID) error {
	state, err := s.scheduling.store.Get(ctx, orgID, prID)
	if err != nil {
		return err
	}
	var assessmentID uuid.UUID
	var dispatch *models.CodeReviewRecheckDispatch
	err = s.scheduling.store.WithLockedPR(ctx, orgID, state.RepositoryID, prID, func(tx pgx.Tx, current *models.CodeReviewPRState) error {
		if current.PendingRequestID == nil || current.PendingInput == nil {
			return nil
		}
		var pending scheduledReviewIntent
		if err := json.Unmarshal(current.PendingInput, &pending); err != nil {
			return err
		}
		if pending.Mode != models.CodeReviewForceFresh || !pending.Force {
			return nil
		}
		err := tx.QueryRow(ctx, `SELECT a.id FROM code_review_revision_assessments a
 WHERE a.org_id=$1 AND a.pull_request_id=$2 AND a.review_scope='evidence_only'
 AND ((a.id=$3 AND a.status IN ('reserved','running','publishing')) OR
 (a.status='cancelled' AND a.failure_detail LIKE 'force_fresh:%' AND EXISTS(
 SELECT 1 FROM code_review_recheck_dispatches d
 JOIN session_threads t ON t.org_id=d.org_id AND t.id=d.thread_id AND t.session_id=d.session_id
 JOIN sessions s ON s.org_id=d.org_id AND s.id=d.session_id
 WHERE d.org_id=a.org_id AND d.assessment_id=a.id AND d.status='cancelled'
 AND s.code_review_owner_pr_id=a.pull_request_id AND t.current_turn=d.expected_turn-1
 AND t.status IN ('pending','running','awaiting_input','cancelled'))))
 ORDER BY a.generation DESC LIMIT 1`, orgID, prID, current.ActiveAssessmentID).Scan(&assessmentID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Match the dispatch completion lock order before changing its assessment.
		rows, err := tx.Query(ctx, `SELECT j.id FROM jobs j JOIN code_review_recheck_dispatches d ON d.org_id=j.org_id AND d.job_id=j.id WHERE d.org_id=$1 AND d.assessment_id=$2 FOR UPDATE OF j,d`, orgID, assessmentID)
		if err != nil {
			return err
		}
		if _, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID]); err != nil {
			return err
		}
		marker := "force_fresh:" + current.PendingRequestID.String()
		tag, err := tx.Exec(ctx, `UPDATE code_review_revision_assessments SET status='cancelled',failure_detail=$3,completed_at=now()
 WHERE org_id=$1 AND id=$2 AND review_scope='evidence_only' AND publication_receipt IS NULL AND github_review_id IS NULL
 AND ((status IN ('reserved','running') AND publication_state='not_started') OR (status='publishing' AND publication_state='reserved'))`, orgID, assessmentID, marker)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			// Recovery retains the request that originally cancelled this turn,
			// even if a newer force request now owns replacement admission.
			err := tx.QueryRow(ctx, `SELECT failure_detail FROM code_review_revision_assessments WHERE org_id=$1 AND id=$2 AND status='cancelled' AND failure_detail LIKE 'force_fresh:%'`, orgID, assessmentID).Scan(&marker)
			if errors.Is(err, pgx.ErrNoRows) {
				assessmentID = uuid.Nil
				return nil
			}
			if err != nil {
				return err
			}
		}
		turn, err := db.NewCodeReviewRecheckStore(tx).Get(ctx, orgID, assessmentID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if turn.Status != models.CodeReviewRecheckDispatchPending && turn.Status != models.CodeReviewRecheckDispatchRunning && turn.Status != models.CodeReviewRecheckDispatchCancelled {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE code_review_recheck_dispatches SET status='cancelled',failure_detail=$3,completed_at=COALESCE(completed_at,now()),updated_at=now() WHERE org_id=$1 AND assessment_id=$2 AND status IN ('pending','running')`, orgID, assessmentID, marker); err != nil {
			return err
		}
		tag, err = tx.Exec(ctx, `UPDATE session_threads SET cancel_requested_at=COALESCE(cancel_requested_at,now()) WHERE org_id=$1 AND id=$2 AND session_id=$3 AND current_turn=$4-1 AND status IN ('pending','running','awaiting_input')`, orgID, turn.ThreadID, turn.SessionID, turn.ExpectedTurn)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			dispatch = &turn
		}
		return nil
	})
	if err != nil || assessmentID == uuid.Nil {
		return err
	}
	if dispatch != nil {
		canceller, ok := s.threadCanceller.(evidenceReviewThreadCanceller)
		if !ok {
			return errors.New("evidence review thread cancellation unavailable")
		}
		if _, err := canceller.CancelThreadTurn(ctx, orgID, dispatch.SessionID, dispatch.ThreadID, dispatch.ExpectedTurn); err != nil && !errors.Is(err, threadsvc.ErrThreadNotCancellable) {
			return err
		}
	}
	if err := s.scheduling.store.WithLockedPR(ctx, orgID, state.RepositoryID, prID, func(tx pgx.Tx, _ *models.CodeReviewPRState) error {
		_, err := db.NewCodeReviewRecheckStore(tx).ReconcileDrainedTerminalTurnInTx(ctx, orgID, tx, assessmentID)
		return err
	}); err != nil {
		return err
	}
	return s.scheduling.store.SettleAssessment(ctx, orgID, assessmentID)
}

// The caller holds the PR lock. Mutate only that request's pending state so a
// capture finishing after a newer admission cannot erase the newer intent.
func clearAssessmentPendingRequest(state *models.CodeReviewPRState, requestID uuid.UUID) bool {
	if state.PendingRequestID == nil || *state.PendingRequestID != requestID {
		return false
	}
	state.PendingInput, state.PendingRequestID = nil, nil
	state.FirstPendingAt, state.EligibleAt, state.RetryAt = nil, nil, nil
	return true
}

func settleCapturedAssessmentPending(ctx context.Context, tx pgx.Tx, state *models.CodeReviewPRState, requestID uuid.UUID, current models.CodeReviewAssessment) error {
	if !clearAssessmentPendingRequest(state, requestID) || state.State == models.CodeReviewScheduleClosed {
		return nil
	}
	active, err := db.HasActiveCodeReview(ctx, tx, state.OrgID, state.PullRequestID, codeReviewJobEnqueueGracePeriod)
	if err != nil {
		return err
	}
	state.State, state.WaitReason = models.CodeReviewScheduleIdle, models.CodeReviewWaitNone
	if active {
		state.State = models.CodeReviewScheduleRunning
	} else if current.Status == models.CodeReviewAssessmentCompleted && current.HeadSHA == state.HeadSHA && current.BaseSHA == state.BaseSHA && current.BaseRef == state.BaseRef {
		state.State = models.CodeReviewScheduleCovered
	}
	return nil
}

// A fresh request reports ineligibility directly. A wake already owns a
// persisted request and must settle it instead of retrying a disabled policy.
func (s *Service) rejectDisabledEvidenceAdmission(ctx context.Context, req ScheduleRequestInput, kind string, expected models.CodeReviewPRState, recovering bool) (ScheduleRequestResult, error) {
	if !recovering {
		return ScheduleRequestResult{}, ErrReviewIneligible
	}
	err := s.scheduling.store.WithLockedPR(ctx, req.OrgID, expected.RepositoryID, req.PullRequestID, func(tx pgx.Tx, state *models.CodeReviewPRState) error {
		if state.PendingRequestID == nil || !captureFailureTargetMatches(state, expected) {
			return nil
		}
		record, err := db.NewCodeReviewScheduleStore(tx).GetRequestByIdentity(ctx, req.OrgID, kind, req.RequestID.String())
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil || record.ID != *state.PendingRequestID || record.Status != "pending" {
			return err
		}
		resolved, err := db.NewCodeReviewStore(tx).ResolveRepositoryReviewPolicy(ctx, req.OrgID, state.RepositoryID)
		if err != nil || resolved.Config.Enabled {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE code_review_requests SET status='cancelled' WHERE org_id=$1 AND id=$2 AND status='pending'`, req.OrgID, record.ID); err != nil {
			return err
		}
		clearAssessmentPendingRequest(state, record.ID)
		switch {
		case state.State == models.CodeReviewScheduleClosed:
		case state.ActiveAssessmentID != nil || state.ActiveSessionID != nil:
			state.State, state.WaitReason = models.CodeReviewScheduleRunning, models.CodeReviewWaitActive
		default:
			state.State, state.WaitReason = models.CodeReviewSchedulePaused, models.CodeReviewWaitPolicy
		}
		return nil
	})
	// Reconciliation rechecks the locked state after this call. If a newer
	// target won the race, its own pending intent and wake stay intact.
	return ScheduleRequestResult{}, err
}

func (s *Service) rejectIneligibleAssessmentCapture(ctx context.Context, req ScheduleRequestInput, repoID uuid.UUID, hash, kind string, expected models.CodeReviewPRState, cancelClosed bool, cause error) (ScheduleRequestResult, error) {
	var record db.CodeReviewRequestRecord
	err := s.scheduling.store.WithLockedPR(ctx, req.OrgID, repoID, req.PullRequestID, func(tx pgx.Tx, state *models.CodeReviewPRState) error {
		if !captureFailureTargetMatches(state, expected) {
			var queued ScheduleRequestResult
			if _, err := s.queuePendingAssessmentCaptureInTx(ctx, tx, state, req, assessmentRequestContext(req), hash, kind, &queued, recheckCaptureFailureAttempt{expected: expected}); err != nil {
				return err
			}
			var err error
			record, err = db.NewCodeReviewScheduleStore(tx).GetRequestByIdentity(ctx, req.OrgID, kind, req.RequestID.String())
			return err
		}
		if !cancelClosed {
			return cause
		}
		requestID, _, err := db.RecordCodeReviewRequest(ctx, tx, req.OrgID, repoID, req.PullRequestID, kind, req.RequestID.String(), req.Mode, hash, state.Generation+1, req.RequesterID)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE code_review_requests SET status='cancelled' WHERE org_id=$1 AND id=$2 AND status='pending'`, req.OrgID, requestID); err != nil {
			return err
		}
		if clearAssessmentPendingRequest(state, requestID) {
			state.State, state.WaitReason = models.CodeReviewScheduleClosed, models.CodeReviewWaitNone
		}
		record, err = db.NewCodeReviewScheduleStore(tx).GetRequestByIdentity(ctx, req.OrgID, kind, req.RequestID.String())
		return err
	})
	if err != nil {
		return ScheduleRequestResult{}, err
	}
	return s.existingAssessmentRequestResult(ctx, req, record)
}

func queuePendingAssessmentInTx(ctx context.Context, s *Service, tx pgx.Tx, state *models.CodeReviewPRState, req ScheduleRequestInput, requestContext *ReviewRequestContext, requestID uuid.UUID) error {
	if state.PendingRequestID != nil && *state.PendingRequestID != requestID {
		if _, err := tx.Exec(ctx, `UPDATE code_review_requests SET status='superseded' WHERE org_id=$1 AND id=$2 AND status='pending'`, req.OrgID, *state.PendingRequestID); err != nil {
			return err
		}
	}
	source := req.TriggerSource
	if source == "" {
		source = models.CodeReviewTriggerSourceSlashCommand
	}
	input := ReviewChangedInput{OrgID: req.OrgID, RepositoryID: state.RepositoryID, PullRequestID: req.PullRequestID, ExplicitRequest: true, GitHubDeliveryID: req.RequestID.String(), RequestContext: requestContext, TriggerSource: source}
	var err error
	state.PendingInput, err = db.EncodeCodeReviewScheduleInput(scheduledReviewIntent{Input: input, Mode: models.CodeReviewRecheck, RequesterID: req.RequesterID})
	if err != nil {
		return err
	}
	preservingRequest := state.PendingRequestID != nil && *state.PendingRequestID == requestID
	state.PendingRequestID = &requestID
	now := s.scheduling.now()
	if !preservingRequest || state.FirstPendingAt == nil {
		state.FirstPendingAt = &now
	}
	state.State = models.CodeReviewScheduleWaiting
	state.WaitReason = models.CodeReviewWaitActive
	retry := now.Add(15 * time.Second)
	state.RetryAt = &retry
	return db.UpsertCodeReviewWake(ctx, tx, req.OrgID, req.PullRequestID, retry)
}

// RefreshUnsentEvidenceAssessment retires an obsolete evidence turn only when
// its publication has provably not started. Admission then captures fresh
// inputs and chooses another evidence turn or a full review. A pending user
// request keeps its existing wake and takes precedence over this replacement.
// Repeating the call uses the same request identity after an interrupted retry.
func (s *Service) RefreshUnsentEvidenceAssessment(ctx context.Context, orgID, assessmentID uuid.UUID, reason string) error {
	if s.scheduling == nil || s.scheduling.store == nil {
		return errors.New("review scheduling unavailable")
	}
	if strings.TrimSpace(reason) == "" || utf8.RuneCountInString(reason) > 2000 {
		return errors.New("refresh reason must be 1 to 2000 characters")
	}
	a, err := s.scheduling.store.GetAssessmentByID(ctx, orgID, assessmentID)
	if err != nil {
		return err
	}
	if a.ReviewScope != models.CodeReviewScopeEvidenceOnly {
		return errors.New("refresh requires an evidence assessment")
	}
	manifest, err := decodeAssessmentManifest(a.InputManifest)
	if err != nil {
		return err
	}
	const detailPrefix = "evidence_recheck:"
	detail := detailPrefix + reason
	alreadyQueued := false
	err = s.scheduling.store.WithLockedPR(ctx, orgID, a.RepositoryID, a.PullRequestID, func(tx pgx.Tx, state *models.CodeReviewPRState) error {
		current, err := db.NewCodeReviewAssessmentStore(tx).GetByID(ctx, orgID, assessmentID)
		if err != nil {
			return err
		}
		if current.ReviewScope != models.CodeReviewScopeEvidenceOnly || current.Generation != a.Generation || current.InputDigest != a.InputDigest {
			return db.ErrCodeReviewAssessmentState
		}
		if current.Status == models.CodeReviewAssessmentSuperseded && current.FailureDetail != nil && (strings.HasPrefix(*current.FailureDetail, "evidence_recheck_queued:") || strings.HasPrefix(*current.FailureDetail, "evidence_recheck_failed:")) {
			alreadyQueued = true
			return nil
		}
		if current.Status == models.CodeReviewAssessmentSuperseded && current.FailureDetail != nil && strings.HasPrefix(*current.FailureDetail, detailPrefix) {
			return nil
		}
		if state.ActiveAssessmentID == nil || *state.ActiveAssessmentID != assessmentID {
			return db.ErrCodeReviewAssessmentState
		}
		switch {
		case (current.Status == models.CodeReviewAssessmentReserved || current.Status == models.CodeReviewAssessmentRunning) && current.PublicationState == models.CodeReviewPublicationNotStarted:
			return db.NewCodeReviewAssessmentStore(tx).Supersede(ctx, orgID, assessmentID, a.Generation, a.InputDigest, detail)
		case current.Status == models.CodeReviewAssessmentPublishing && current.PublicationState == models.CodeReviewPublicationReserved:
			return db.NewCodeReviewAssessmentStore(tx).SupersedeUnsentPublication(ctx, orgID, assessmentID, a.Generation, a.InputDigest, detail)
		default:
			return db.ErrCodeReviewAssessmentState
		}
	})
	if err != nil {
		return err
	}
	if alreadyQueued {
		return nil
	}
	if err := s.scheduling.store.SettleAssessment(ctx, orgID, assessmentID); err != nil {
		return err
	}
	state, err := s.GetSchedule(ctx, orgID, a.PullRequestID)
	if err != nil {
		return err
	}
	if len(state.PendingInput) > 0 {
		return s.scheduling.store.MarkEvidenceRefreshQueued(ctx, orgID, assessmentID)
	}
	if state.ActiveAssessmentID != nil && *state.ActiveAssessmentID != assessmentID {
		replacement, err := s.scheduling.store.GetAssessmentByID(ctx, orgID, *state.ActiveAssessmentID)
		if err != nil {
			return err
		}
		if replacement.PullRequestID != a.PullRequestID || replacement.Generation <= a.Generation {
			return db.ErrCodeReviewAssessmentState
		}
		return s.scheduling.store.MarkEvidenceRefreshQueued(ctx, orgID, assessmentID)
	}
	requestID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("code-review-evidence-refresh:"+assessmentID.String()))
	_, err = s.requestAssessmentReview(ctx, ScheduleRequestInput{OrgID: orgID, PullRequestID: a.PullRequestID, RequestID: requestID, Mode: models.CodeReviewRecheck,
		RequestContext: normalizeReviewRequestContext(&ReviewRequestContext{Source: "assessment_refresh", Body: manifest.Request.SubstantiveText, UseReviewHistory: manifest.Request.UseReviewHistory})})
	if errors.Is(err, ErrRecheckUnavailable) || errors.Is(err, ErrReviewIneligible) {
		return s.scheduling.store.MarkEvidenceRefreshFailed(ctx, orgID, assessmentID)
	}
	if err != nil {
		return err
	}
	return s.scheduling.store.MarkEvidenceRefreshQueued(ctx, orgID, assessmentID)
}

const assessmentFullFallbackReason = "assessment.full_fallback"

// FallbackAssessmentToFull is the supervisor's idempotent recovery path after
// it has terminally failed or superseded an assessment. The caller must
// record the terminal outcome before invoking this method.
func (s *Service) FallbackAssessmentToFull(ctx context.Context, orgID, assessmentID uuid.UUID, reason string) error {
	if strings.TrimSpace(reason) == "" || utf8.RuneCountInString(reason) > 2000 {
		return errors.New("fallback reason must be 1 to 2000 characters")
	}
	if !s.SchedulingEnabled() {
		return errors.New("review scheduling unavailable")
	}
	a, err := s.scheduling.store.GetAssessmentByID(ctx, orgID, assessmentID)
	if err != nil {
		return err
	}
	if a.ReviewScope == models.CodeReviewScopeFull {
		if a.FailureDetail != nil && a.Status == models.CodeReviewAssessmentSuperseded {
			if retirement := models.FullReviewRetirementReason(*a.FailureDetail); retirement != "" {
				return s.scheduling.store.SettleIneligibleFullReview(ctx, orgID, a.RepositoryID, a.PullRequestID, a.SessionID, &a.ID, retirement)
			}
		}
		const restartLimit = 3
		const reason = "Review cancelled after three consecutive attempts could not publish on unchanged analysis inputs. Push a new revision or explicitly request a fresh review to retry."
		stopped, err := s.scheduling.store.StopFullReviewFallbackLoop(ctx, orgID, assessmentID, restartLimit, reason)
		if err != nil {
			return err
		}
		if stopped {
			s.logger.Warn().Str("org_id", orgID.String()).Str("assessment_id", assessmentID.String()).Str("pull_request_id", a.PullRequestID.String()).Msg("cancelled automatic code review restart loop")
			return nil
		}
	}
	if (a.ReviewScope != models.CodeReviewScopeEvidenceOnly && a.ReviewScope != models.CodeReviewScopeFull) || (a.Status != models.CodeReviewAssessmentFailed && a.Status != models.CodeReviewAssessmentCompleted && a.Status != models.CodeReviewAssessmentSuperseded) {
		return errors.New("assessment must be terminal before a full fallback")
	}
	requestID := models.FullReviewFallbackRequestID(assessmentID)
	var manifest ReviewInputManifest
	if err := json.Unmarshal(a.InputManifest, &manifest); err != nil {
		return fmt.Errorf("decode fallback request input: %w", err)
	}
	// Recovery explains why work was restarted; it must not replace the human
	// request that the captured assessment was intended to answer.
	input := ReviewChangedInput{
		OrgID: orgID, RepositoryID: a.RepositoryID, PullRequestID: a.PullRequestID,
		ExplicitRequest: true, GitHubDeliveryID: requestID.String(), ChangeReason: assessmentFullFallbackReason,
		TriggerSource:  models.CodeReviewTriggerSourceSlashCommand,
		RequestContext: &ReviewRequestContext{Source: "assessment_fallback", Body: manifest.Request.SubstantiveText, UseReviewHistory: manifest.Request.UseReviewHistory},
	}
	if a.ReviewScope == models.CodeReviewScopeFull {
		source, err := s.metadata.GetBySessionID(ctx, orgID, a.SessionID)
		if err != nil {
			return fmt.Errorf("load the source review for assessment fallback: %w", err)
		}
		parent, err := s.sessions.GetByID(ctx, orgID, a.SessionID)
		if err != nil {
			return fmt.Errorf("load the source review authorization for assessment fallback: %w", err)
		}
		input.TriggerSource = source.TriggerSource
		input.AutomaticRecovery, err = s.recoveryIsAutomatic(ctx, orgID, a.RepositoryID, a.PullRequestID, a.SessionID, parent.RevisionContext, source.TriggerSource)
		if err != nil {
			return fmt.Errorf("decode the source review authorization for assessment fallback: %w", err)
		}
		// Only the original full review can authorize a size override. Dispatch checks
		// the comparison again, and the risk policy decides whether to honor it.
		original := reviewRequestContextForComparison(codeReviewRevisionRequestContext(parent.RevisionContext), a.HeadSHA, a.BaseSHA, a.BaseRef)
		if original != nil && original.OverrideSizeLimits {
			input.RequestContext.OverrideSizeLimits = true
			input.RequestContext.OverrideSizeLimitsHeadSHA = original.OverrideSizeLimitsHeadSHA
			input.RequestContext.OverrideSizeLimitsBaseSHA = original.OverrideSizeLimitsBaseSHA
			input.RequestContext.OverrideSizeLimitsBaseRef = original.OverrideSizeLimitsBaseRef
		}
	}
	_, err = s.scheduleReview(ctx, input, models.CodeReviewForceFresh, true, nil)
	if err != nil {
		return err
	}
	return s.scheduling.store.MarkFallbackQueued(ctx, orgID, assessmentID)
}
