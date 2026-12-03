package db

import (
	"context"
	"encoding/json"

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
