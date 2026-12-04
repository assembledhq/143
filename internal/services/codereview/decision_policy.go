package codereview

import (
	"context"
	"errors"

	"github.com/assembledhq/143/internal/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type decisionPolicyReader interface {
	GetPolicyByID(ctx context.Context, orgID, policyID uuid.UUID) (models.CodeReviewPolicyRecord, error)
}

// LoadDecisionPolicySnapshot reads the immutable policy attached to the decision.
func LoadDecisionPolicySnapshot(ctx context.Context, store decisionPolicyReader, orgID, repoID, policyID uuid.UUID) (models.CodeReviewDecisionPolicySnapshot, error) {
	snapshot := models.CodeReviewDecisionPolicySnapshot{PolicyID: policyID}
	if policyID == uuid.Nil {
		return snapshot, nil
	}
	record, err := store.GetPolicyByID(ctx, orgID, policyID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && record.RepositoryID != nil && *record.RepositoryID != repoID) {
		return snapshot, nil
	}
	if err != nil {
		return snapshot, err
	}
	snapshot.Available = true
	snapshot.Version = record.Version
	snapshot.Scope = models.CodeReviewDecisionPolicyOrganization
	if record.RepositoryID != nil {
		snapshot.Scope = models.CodeReviewDecisionPolicyRepository
	}
	config := record.Config()
	snapshot.Config = &config
	return snapshot, nil
}
