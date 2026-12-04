package db

import (
	"context"
	"encoding/json"

	"github.com/assembledhq/143/internal/models"

	"github.com/google/uuid"
)

// StageLegacyCodeReviewPublication persists the exact external request before
// the first send. The controller's lease and payload identity own the write.
// Replacing a proven unsent approval requires RestageUnsentLegacyApproval.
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

// RestageUnsentLegacyApproval replaces a proven unsent approval immediately
// before sending the revalidated non-approval. The new payload remains known
// unsent until the controller begins the next provider attempt.
func (s *CodeReviewStore) RestageUnsentLegacyApproval(ctx context.Context, orgID, jobID, token, sessionID uuid.UUID, outputKey string, publication json.RawMessage) error {
	var id uuid.UUID
	return s.db.QueryRow(ctx, `
		UPDATE jobs
		SET payload = jsonb_set(payload, '{legacy_publication}', $6::jsonb)
		WHERE org_id=$1 AND id=$2 AND lock_token=$3 AND status='running' AND job_type='run_code_review'
		  AND lease_expires_at > clock_timestamp()
		  AND payload->>'session_id'=$4::text AND payload->>'review_output_key'=$5
		  AND payload#>'{legacy_publication,no_write_attempted}' = 'true'::jsonb
		  AND payload#>>'{legacy_publication,Request,Decision}' = 'approved'
		  AND ($6::jsonb)#>>'{Request,Decision}' IN ('comment_only', 'needs_human_review', 'blocked')
		  AND ($6::jsonb)#>>'{Request,HeadSHA}' = payload#>>'{legacy_publication,Request,HeadSHA}'
		  AND ($6::jsonb)#>>'{Request,OutputKey}' = $5
		  AND ($6::jsonb)->'no_write_attempted' = 'true'::jsonb
		  AND NOT ($6::jsonb ? 'formal_approval_not_attempted')
		  AND EXISTS (
		      SELECT 1 FROM code_review_session_metadata m
		      WHERE m.org_id=$1 AND m.session_id=$4::uuid AND m.review_output_key=$5
		        AND m.status IN ('queued','running') AND m.github_review_id IS NULL
		  )
		RETURNING id
	`, orgID, jobID, token, sessionID, outputKey, publication).Scan(&id)
}

// BeginLegacyCodeReviewPublicationSend consumes prior knowledge that the
// provider has not received a write. This update must commit before the send.
func (s *CodeReviewStore) BeginLegacyCodeReviewPublicationSend(ctx context.Context, orgID, jobID, token, sessionID uuid.UUID, outputKey string) error {
	var id uuid.UUID
	return s.db.QueryRow(ctx, `
		UPDATE jobs
		SET payload = jsonb_set(payload, '{legacy_publication}',
			(payload->'legacy_publication') || jsonb_build_object(
				'no_write_attempted', false, 'formal_approval_not_attempted', false, 'send_attempt_token', $3::uuid))
		WHERE org_id=$1 AND id=$2 AND lock_token=$3 AND status='running' AND job_type='run_code_review'
		  AND lease_expires_at > clock_timestamp()
		  AND payload->>'session_id'=$4::text AND payload->>'review_output_key'=$5
		  AND (payload#>'{legacy_publication,no_write_attempted}' = 'true'::jsonb
		       OR payload#>'{legacy_publication,formal_approval_not_attempted}' = 'true'::jsonb)
		RETURNING id
	`, orgID, jobID, token, sessionID, outputKey).Scan(&id)
}

// RestoreLegacyCodeReviewUnstartedSend records affirmative evidence about a
// write or formal approval that never started, even if the lease expired. The
// caller must hold the PR publication lock and own the exact provider attempt.
func (s *CodeReviewStore) RestoreLegacyCodeReviewUnstartedSend(ctx context.Context, orgID, jobID, attemptToken, sessionID uuid.UUID, outputKey string, noWrite, noFormal bool) error {
	var id uuid.UUID
	return s.db.QueryRow(ctx, `
		UPDATE jobs
		SET payload = jsonb_set(payload, '{legacy_publication}',
			((payload->'legacy_publication') - 'send_attempt_token') || jsonb_build_object(
				'no_write_attempted', $6::boolean, 'formal_approval_not_attempted', $7::boolean))
		WHERE org_id=$1 AND id=$2 AND job_type='run_code_review'
		  AND payload->>'session_id'=$4::text AND payload->>'review_output_key'=$5
		  AND payload#>>'{legacy_publication,send_attempt_token}'=$3::text
		RETURNING id
	`, orgID, jobID, attemptToken, sessionID, outputKey, noWrite, noFormal).Scan(&id)
}

// The outer review metadata row is already tenant- and PR-scoped. Correlate
// the controller by its durable job and immutable publication identities.
const unresolvedLegacyRollingApprovalSQL = `EXISTS(
	SELECT 1 FROM jobs j
	WHERE j.org_id=m.org_id AND j.queue='agent' AND j.job_type='run_code_review'
	  AND j.dedupe_key='code_review:'||m.review_output_key
	  AND j.payload->>'session_id'=m.session_id::text
	  AND j.payload->>'review_output_key'=m.review_output_key
	  AND j.payload#>>'{legacy_publication,Request,Decision}'='approved'
	  AND j.payload#>>'{legacy_publication,Request,ExistingReviewID}' NOT IN ('0','')
	  AND j.payload#>'{legacy_publication,no_write_attempted}' IS DISTINCT FROM 'true'::jsonb
	  AND j.payload#>'{legacy_publication,summary_restored}' IS DISTINCT FROM 'true'::jsonb
)`

// HasUnresolvedLegacyRollingApproval guards the marker needed to settle an
// attempted rolling approval, including after the original job exhausts retries.
func (s *CodeReviewStore) HasUnresolvedLegacyRollingApproval(ctx context.Context, orgID, prID uuid.UUID, onlySessionID, exceptSessionID *uuid.UUID) (bool, error) {
	var held bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1
		FROM code_review_session_metadata m
		WHERE m.org_id=$1 AND m.pull_request_id=$2 AND m.status<>'completed'
		  AND ($3::uuid IS NULL OR m.session_id=$3) AND ($4::uuid IS NULL OR m.session_id<>$4)
		  AND `+unresolvedLegacyRollingApprovalSQL+`
	)`, orgID, prID, onlySessionID, exceptSessionID).Scan(&held)
	return held, err
}

// RecordLegacyCodeReviewSummaryRestored releases the marker hold only when the
// provider verified restoration and the original job still owns the attempt.
func (s *CodeReviewStore) RecordLegacyCodeReviewSummaryRestored(ctx context.Context, orgID, jobID, token, sessionID uuid.UUID, outputKey string, policyHandoff bool) error {
	var id uuid.UUID
	return s.db.QueryRow(ctx, `
		UPDATE jobs SET payload=jsonb_set(payload,'{legacy_publication}',
			(payload->'legacy_publication') || jsonb_build_object(
				'summary_restored', true, 'summary_restored_for_policy_change', $6::boolean))
		WHERE org_id=$1 AND id=$2 AND lock_token=$3 AND status='running' AND job_type='run_code_review'
		  AND lease_expires_at > clock_timestamp()
		  AND payload->>'session_id'=$4::text AND payload->>'review_output_key'=$5
		  AND payload#>'{legacy_publication,formal_approval_not_attempted}' = 'true'::jsonb
		RETURNING id`, orgID, jobID, token, sessionID, outputKey, policyHandoff).Scan(&id)
}

// CheckLegacyCodeReviewPublicationJob verifies the live controller without
// blocking job lease renewal during provider I/O.
func (s *CodeReviewStore) CheckLegacyCodeReviewPublicationJob(ctx context.Context, orgID, jobID, token, sessionID uuid.UUID, outputKey string) error {
	var id uuid.UUID
	return s.db.QueryRow(ctx, `
		SELECT id FROM jobs WHERE org_id=$1 AND id=$2 AND lock_token=$3 AND status='running'
		  AND job_type='run_code_review' AND lease_expires_at > clock_timestamp()
		  AND payload->>'session_id'=$4::text AND payload->>'review_output_key'=$5
	`, orgID, jobID, token, sessionID, outputKey).Scan(&id)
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
// A verified standalone approval remains available to scheduling separately.
func (s *CodeReviewStore) CompleteHistoricalCodeReview(ctx context.Context, orgID, sessionID uuid.UUID, outputKey string, reviewID int64, reviewURL, providerBody, verifiedApprovalCommit string) error {
	if reviewID <= 0 {
		return ErrCodeReviewAssessmentState
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE code_review_session_metadata
		SET status='completed', phase=NULL, github_review_id=$4, github_review_url=NULLIF($5,''),
		    decision=NULL, acceptable=NULL, final_review_body=COALESCE(NULLIF($7,''),final_review_body),
		    provider_approval_verified=($8::text <> '' AND lower(head_sha)=lower($8)),
		    status_code=NULL, status_message=$6, failure_reason=NULL,
		    retry_at=NULL, last_error_at=NULL, retryable_failure=false, completed_at=COALESCE(completed_at, now())
		WHERE org_id=$1 AND session_id=$2 AND review_output_key=$3 AND status IN ('queued','running')
		  AND (github_review_id IS NULL OR github_review_id=$4)
	`, orgID, sessionID, outputKey, reviewID, reviewURL, models.CodeReviewHistoricalPublicationMessage, providerBody, verifiedApprovalCommit)
	if err == nil && tag.RowsAffected() != 1 {
		return ErrCodeReviewAssessmentState
	}
	return err
}
