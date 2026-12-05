package db

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/assembledhq/143/internal/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// RecordCodeReviewSizeLimitOverride keeps the first accepted override for a
// pull request. Later requests leave its origin unchanged.
func RecordCodeReviewSizeLimitOverride(ctx context.Context, tx DBTX, orgID, prID uuid.UUID, requestedBy *uuid.UUID, headSHA string) error {
	headSHA = strings.TrimSpace(headSHA)
	if headSHA == "" {
		return errors.New("record size limit override: head SHA is required")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO code_review_size_limit_overrides(org_id,pull_request_id,requested_by,head_sha)
 SELECT $1,$2,$3,$4 WHERE EXISTS(SELECT 1 FROM pull_requests WHERE org_id=$1 AND id=$2)
 ON CONFLICT(org_id,pull_request_id) DO NOTHING`, orgID, prID, requestedBy, headSHA); err != nil {
		return fmt.Errorf("record size limit override: %w", err)
	}
	return nil
}

// GetSizeLimitOverride returns the pull request's accepted size limit
// override, or nil when no one has overridden its size limits. The requester
// may belong to the org through a membership, so users is joined by ID only.
func (s *CodeReviewStore) GetSizeLimitOverride(ctx context.Context, orgID, prID uuid.UUID) (*models.CodeReviewSizeLimitOverride, error) {
	var override models.CodeReviewSizeLimitOverride
	err := s.db.QueryRow(ctx, `SELECT COALESCE(NULLIF(u.github_login,''),u.name,''),o.head_sha,o.created_at
 FROM code_review_size_limit_overrides o
 LEFT JOIN users u ON u.id=o.requested_by
 WHERE o.org_id=$1 AND o.pull_request_id=$2`, orgID, prID).Scan(&override.RequestedBy, &override.HeadSHA, &override.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read size limit override: %w", err)
	}
	return &override, nil
}
