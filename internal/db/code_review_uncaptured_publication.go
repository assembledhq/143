package db

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/assembledhq/143/internal/models"
	"github.com/google/uuid"
)

// LockPolicyForPublication takes a shared lock in the publication transaction.
// Policy writers acquire the exclusive lock for the same organization.
func (s *CodeReviewStore) LockPolicyForPublication(ctx context.Context, orgID uuid.UUID) error {
	if _, err := s.db.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))`, codeReviewPolicyLockKey(orgID)); err != nil {
		return fmt.Errorf("acquire code review policy publication lock: %w", err)
	}
	return nil
}

func codeReviewPolicyLockKey(orgID uuid.UUID) string {
	return "code_review_policy:" + orgID.String()
}

func (s *CodeReviewStore) GetUncapturedPublicationIntent(ctx context.Context, orgID, sessionID uuid.UUID) (json.RawMessage, error) {
	var request json.RawMessage
	err := s.db.QueryRow(ctx, `SELECT request FROM code_review_uncaptured_publications WHERE org_id=$1 AND session_id=$2`, orgID, sessionID).Scan(&request)
	return request, err
}

// RecordUncapturedPublicationIntent runs outside the publication lock
// transaction so the intent survives a lost provider response or rollback.
func (s *CodeReviewStore) RecordUncapturedPublicationIntent(ctx context.Context, orgID, sessionID uuid.UUID, request json.RawMessage) error {
	tag, err := s.db.Exec(ctx, `INSERT INTO code_review_uncaptured_publications (org_id,session_id,request)
 SELECT org_id,session_id,$3 FROM code_review_session_metadata
 WHERE org_id=$1 AND session_id=$2 AND status='running' AND github_review_id IS NULL
 ON CONFLICT (org_id,session_id) DO NOTHING`, orgID, sessionID, request)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrCodeReviewAssessmentState
	}
	return nil
}

// ClearUncapturedPublicationIntent runs in the same transaction as recording
// the matching GitHub receipt.
func (s *CodeReviewStore) ClearUncapturedPublicationIntent(ctx context.Context, orgID, sessionID uuid.UUID) error {
	_, err := s.db.Exec(ctx, `DELETE FROM code_review_uncaptured_publications WHERE org_id=$1 AND session_id=$2`, orgID, sessionID)
	return err
}

func (s *CodeReviewStore) LockUncapturedPublicationReviewStatus(ctx context.Context, orgID, sessionID uuid.UUID) (models.CodeReviewSessionStatus, error) {
	var status models.CodeReviewSessionStatus
	err := s.db.QueryRow(ctx, `SELECT status FROM code_review_session_metadata WHERE org_id=$1 AND session_id=$2 FOR UPDATE`, orgID, sessionID).Scan(&status)
	return status, err
}

// PublishUncapturedCompletion emits the update only after the publication
// transaction has committed the review and its receipt.
func (s *CodeReviewStore) PublishUncapturedCompletion(ctx context.Context, metadata *models.CodeReviewSessionMetadata) {
	s.publishUpdated(ctx, *metadata)
}

// HasUnreconciledReviewSummaryEdit protects the sole provider marker for an
// uncertain update from being overwritten by a different review attempt.
// Older workers can record the receipt without clearing the companion intent;
// a recorded receipt must not leave subsequent summary edits blocked.
func (s *CodeReviewStore) HasUnreconciledReviewSummaryEdit(ctx context.Context, orgID, prID, exceptSessionID uuid.UUID, githubReviewID int64) (bool, error) {
	var pending bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS(
 SELECT 1 FROM code_review_uncaptured_publications p
 JOIN code_review_session_metadata m ON m.org_id=p.org_id AND m.session_id=p.session_id
 WHERE p.org_id=$1 AND m.pull_request_id=$2 AND p.session_id<>$3
 AND m.github_review_id IS NULL
 AND p.request->'Request'->>'ExistingReviewID'=$4::bigint::text)`, orgID, prID, exceptSessionID, githubReviewID).Scan(&pending)
	return pending, err
}

// Original controller payloads preserve the exact output identity. Recovery
// is read-only and bounded by the common publication reconciliation window.
func (s *CodeReviewScheduleStore) repairUncapturedPublicationJobs(ctx context.Context) error {
	_, err := s.db.Exec(ctx, `INSERT INTO jobs(org_id,queue,job_type,payload,priority,dedupe_key,run_at,max_attempts)
 SELECT p.org_id,'agent','run_code_review',original.payload,5,original.dedupe_key,now(),8
 FROM code_review_uncaptured_publications p
 JOIN code_review_session_metadata m ON m.org_id=p.org_id AND m.session_id=p.session_id
 JOIN LATERAL (SELECT j.payload,j.dedupe_key,j.status,j.updated_at FROM jobs j
   WHERE j.org_id=m.org_id AND j.queue='agent' AND j.job_type='run_code_review'
   AND j.payload->>'session_id'=m.session_id::text AND j.payload->>'review_output_key'=m.review_output_key
   AND j.dedupe_key='code_review:'||m.review_output_key
   ORDER BY j.created_at DESC,j.id DESC LIMIT 1) original ON true
 WHERE p.created_at > now()-make_interval(secs => $1) AND m.github_review_id IS NULL
 AND original.status NOT IN ('pending','running') AND original.updated_at < now()-interval '1 minute'
 ORDER BY original.updated_at,p.created_at,p.session_id LIMIT 100 ON CONFLICT DO NOTHING`,
		CodeReviewPublicationReconciliationWindow.Seconds())
	return err
}
