package db

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// CodeReviewPublicationTarget describes a stored choice or a protected
// provider summary. It is read under the PR publication lock.
type CodeReviewPublicationTarget struct {
	SeparateReview   bool
	ProtectedSummary bool
	LiveIntent       bool
	IntentCreatedAt  *time.Time
}

func (s *CodeReviewStore) GetReviewSummaryPublicationTarget(ctx context.Context, orgID, prID, sessionID uuid.UUID, publicationKey string, githubReviewID int64) (CodeReviewPublicationTarget, error) {
	var target CodeReviewPublicationTarget
	err := s.db.QueryRow(ctx, `SELECT
 EXISTS(SELECT 1 FROM code_review_separate_publications WHERE org_id=$1 AND session_id=$3 AND publication_key=$4),
 COUNT(*)>0, COALESCE(bool_or(p.created_at > now()-make_interval(secs => $6)),false), MAX(p.created_at)
 FROM code_review_uncaptured_publications p
 JOIN code_review_session_metadata m ON m.org_id=p.org_id AND m.session_id=p.session_id
 WHERE p.org_id=$1 AND m.pull_request_id=$2
 AND (p.session_id<>$3 OR p.request->'Request'->>'OutputKey'<>$4)
 AND m.github_review_id IS NULL
 AND p.request->'Request'->>'ExistingReviewID'=$5::bigint::text`,
		orgID, prID, sessionID, publicationKey, githubReviewID, CodeReviewPublicationReconciliationWindow.Seconds()).
		Scan(&target.SeparateReview, &target.ProtectedSummary, &target.LiveIntent, &target.IntentCreatedAt)
	return target, err
}

// RecordSeparatePublicationTarget commits the chosen provider route before
// attempting a send. The choice survives an uncertain response and independent
// reconciliation of the earlier summary.
func (s *CodeReviewStore) RecordSeparatePublicationTarget(ctx context.Context, orgID, sessionID uuid.UUID, publicationKey string) error {
	_, err := s.db.Exec(ctx, `INSERT INTO code_review_separate_publications(org_id,session_id,publication_key)
 VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, orgID, sessionID, publicationKey)
	return err
}
