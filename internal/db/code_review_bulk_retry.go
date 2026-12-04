package db

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/assembledhq/143/internal/models"
)

// ListRetryCandidates returns, per pull request, the latest failed attempt in
// the filter window, oldest first. Rows are not pre-filtered by retry
// eligibility: the caller derives a skip reason from the joined eligibility facts so
// an operator can see why a failed review will not be retried. The newer
// attempt and approval checks span all attempts, not just the window, matching
// the retry service's latest-attempt and prior-approval guards.
func (s *CodeReviewStore) ListRetryCandidates(ctx context.Context, orgID uuid.UUID, filter models.CodeReviewRetryCandidateFilter) ([]models.CodeReviewRetryCandidate, error) {
	statusCodes := make([]string, 0, len(filter.StatusCodes))
	for _, code := range filter.StatusCodes {
		statusCodes = append(statusCodes, string(code))
	}
	reasonPattern := ""
	if reason := strings.TrimSpace(filter.ReasonContains); reason != "" {
		reasonPattern = "%" + escapeLike(reason) + "%"
	}
	triggerSource := ""
	if filter.TriggerSource != nil {
		triggerSource = string(*filter.TriggerSource)
	}
	var afterCreatedAt *time.Time
	var afterID *uuid.UUID
	if filter.AfterCreatedAt != nil && filter.AfterID != nil {
		afterCreatedAt, afterID = filter.AfterCreatedAt, filter.AfterID
	}

	rows, err := s.db.Query(ctx, `
		WITH picked AS (
			SELECT DISTINCT ON (pull_request_id) `+codeReviewMetadataColumns+`
			FROM code_review_session_metadata
			WHERE org_id = @org_id
			  AND status = 'failed'
			  AND created_at >= @created_after
			  AND created_at < @created_before
			  AND (cardinality(@status_codes::text[]) = 0 OR status_code = ANY(@status_codes::text[]))
			  AND (@reason_pattern::text = ''
			       OR failure_reason ILIKE @reason_pattern::text
			       OR status_message ILIKE @reason_pattern::text)
			  AND (@trigger_source::text = '' OR trigger_source = @trigger_source::text)
			ORDER BY pull_request_id, created_at DESC, id DESC
		)
		SELECT m.*,
		       pr.github_repo,
		       pr.github_pr_number,
		       pr.status AS pull_request_status,
		       health.head_sha AS current_head_sha,
		       NOT `+codeReviewEffectivePolicyEnabledSQL+` AS policy_disabled,
		       EXISTS (
		           SELECT 1 FROM code_review_session_metadata newer
		           WHERE newer.org_id = m.org_id
		             AND newer.pull_request_id = m.pull_request_id
		             AND (newer.created_at, newer.id) > (m.created_at, m.id)
		       ) AS has_newer_attempt,
		       EXISTS (
		           SELECT 1 FROM code_review_session_metadata approved
		           WHERE approved.org_id = m.org_id
		             AND approved.pull_request_id = m.pull_request_id
		             AND approved.status = 'completed'
		             AND (approved.decision = 'approved' OR approved.provider_approval_verified)
		             AND approved.github_review_id IS NOT NULL
		           UNION ALL
		           SELECT 1 FROM code_review_revision_assessments assessment
		           WHERE assessment.org_id = m.org_id
		             AND assessment.pull_request_id = m.pull_request_id
		             AND assessment.status = 'completed'
		             AND assessment.decision = 'approved'
		             AND assessment.publication_state = 'confirmed'
		             AND assessment.github_review_id IS NOT NULL
		       ) AS pull_request_approved
		FROM picked m
		JOIN pull_requests pr
		  ON pr.org_id = m.org_id AND pr.id = m.pull_request_id
		LEFT JOIN pull_request_health_current health
		  ON health.org_id = m.org_id AND health.pull_request_id = m.pull_request_id
		WHERE @after_created_at::timestamptz IS NULL
		   OR (m.created_at, m.id) > (@after_created_at::timestamptz, @after_id::uuid)
		ORDER BY m.created_at, m.id
		LIMIT @limit`, pgx.NamedArgs{
		"org_id":           orgID,
		"created_after":    filter.CreatedAfter,
		"created_before":   filter.CreatedBefore,
		"status_codes":     statusCodes,
		"reason_pattern":   reasonPattern,
		"trigger_source":   triggerSource,
		"after_created_at": afterCreatedAt,
		"after_id":         afterID,
		"limit":            filter.Limit,
	})
	if err != nil {
		return nil, fmt.Errorf("query code review retry candidates: %w", err)
	}
	candidates, err := pgx.CollectRows(rows, pgx.RowToStructByName[models.CodeReviewRetryCandidate])
	if err != nil {
		return nil, fmt.Errorf("collect code review retry candidates: %w", err)
	}
	return candidates, nil
}
