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
// override, or nil when no one has overridden its size limits. Only the
// requester's public GitHub login is returned, never a name or email, because
// it is published in review bodies. The requester
// may belong to the org through a membership, so users is joined by ID only.
func (s *CodeReviewStore) GetSizeLimitOverride(ctx context.Context, orgID, prID uuid.UUID) (*models.CodeReviewSizeLimitOverride, error) {
	var override models.CodeReviewSizeLimitOverride
	err := s.db.QueryRow(ctx, `SELECT COALESCE(u.github_login,''),o.head_sha,o.created_at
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

// SizeLimitOverrideAllowedForPublication takes the organization's policy lock
// in shared mode for the rest of the caller's transaction, then reports whether
// the active policy allows size limit overrides. Call it on a store bound to the
// publication transaction: a policy save then waits for the send to finish, and
// a send waits for a committed save to become visible, so a revoked waiver can't
// be overtaken by an approval that relies on it.
func (s *CodeReviewStore) SizeLimitOverrideAllowedForPublication(ctx context.Context, orgID uuid.UUID) (bool, error) {
	if _, err := s.db.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))`, codeReviewPolicyLockKey(orgID)); err != nil {
		return false, fmt.Errorf("acquire shared code review policy lock: %w", err)
	}
	policy, err := s.ResolvePolicy(ctx, orgID)
	if err != nil {
		return false, err
	}
	return policy.Config.RiskPolicy.AllowSizeLimitOverride, nil
}
