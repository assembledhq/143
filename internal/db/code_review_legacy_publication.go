package db

import (
	"context"
	"encoding/json"

	"github.com/assembledhq/143/internal/models"

	"github.com/google/uuid"
)

// StageLegacyCodeReviewPublication persists the exact external request before
// the first send. The controller's original lease and payload identity own the
// write, and retries cannot replace a previously staged request.
func (s *CodeReviewStore) StageLegacyCodeReviewPublication(ctx context.Context, orgID, jobID, token, sessionID uuid.UUID, outputKey string, publication json.RawMessage) error {
	var id uuid.UUID
	return s.db.QueryRow(ctx, `
		UPDATE jobs
		SET payload = jsonb_set(payload, '{legacy_publication}', $6::jsonb)
		WHERE org_id=$1 AND id=$2 AND lock_token=$3 AND status='running' AND job_type='run_code_review'
		  AND lease_expires_at > clock_timestamp()
		  AND payload->>'session_id'=$4::text AND payload->>'review_output_key'=$5
		  AND NOT payload ? 'legacy_publication'
		RETURNING id
	`, orgID, jobID, token, sessionID, outputKey, publication).Scan(&id)
}

// LockLegacyCodeReviewPublicationJob holds the exact live controller lease.
func (s *CodeReviewStore) LockLegacyCodeReviewPublicationJob(ctx context.Context, orgID, jobID, token, sessionID uuid.UUID, outputKey string) error {
	var id uuid.UUID
	return s.db.QueryRow(ctx, `
		SELECT id FROM jobs WHERE org_id=$1 AND id=$2 AND lock_token=$3 AND status='running'
		  AND job_type='run_code_review' AND lease_expires_at > clock_timestamp()
		  AND payload->>'session_id'=$4::text AND payload->>'review_output_key'=$5
		FOR UPDATE
	`, orgID, jobID, token, sessionID, outputKey).Scan(&id)
}

// SetLegacyCodeReviewPublicationSendProof records affirmative evidence about
// provider write boundaries before the next attempt can change them.
func (s *CodeReviewStore) SetLegacyCodeReviewPublicationSendProof(ctx context.Context, orgID, jobID, token, sessionID uuid.UUID, outputKey string, noWrite, noFormalApproval bool) error {
	var id uuid.UUID
	return s.db.QueryRow(ctx, `
		UPDATE jobs
		SET payload = jsonb_set(jsonb_set(payload, '{legacy_publication,no_write_attempted}', to_jsonb($6::boolean)),
		                        '{legacy_publication,formal_approval_not_attempted}', to_jsonb($7::boolean))
		WHERE org_id=$1 AND id=$2 AND lock_token=$3 AND status='running' AND job_type='run_code_review'
		  AND lease_expires_at > clock_timestamp()
		  AND payload->>'session_id'=$4::text AND payload->>'review_output_key'=$5
		  AND payload ? 'legacy_publication'
		RETURNING id
	`, orgID, jobID, token, sessionID, outputKey, noWrite, noFormalApproval).Scan(&id)
}

// CompleteHistoricalCodeReview records a verified provider receipt from before
// durable verdict staging was available, without deriving a local verdict.
func (s *CodeReviewStore) CompleteHistoricalCodeReview(ctx context.Context, orgID, sessionID uuid.UUID, outputKey string, reviewID int64, reviewURL, providerBody string) error {
	if reviewID <= 0 {
		return ErrCodeReviewAssessmentState
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE code_review_session_metadata
		SET status='completed', phase=NULL, github_review_id=$4, github_review_url=NULLIF($5,''),
		    decision=NULL, acceptable=NULL, final_review_body=COALESCE(NULLIF($7,''),final_review_body),
		    status_code=NULL, status_message=$6, failure_reason=NULL,
		    retry_at=NULL, last_error_at=NULL, retryable_failure=false, completed_at=COALESCE(completed_at, now())
		WHERE org_id=$1 AND session_id=$2 AND review_output_key=$3 AND status IN ('queued','running')
	`, orgID, sessionID, outputKey, reviewID, reviewURL, models.CodeReviewHistoricalPublicationMessage, providerBody)
	if err == nil && tag.RowsAffected() != 1 {
		return ErrCodeReviewAssessmentState
	}
	return err
}
