package codereview

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type RepositoryPolicyStore interface {
	GetRepositoryReviewPolicy(ctx context.Context, orgID, repoID uuid.UUID) (models.CodeReviewRepositoryPolicy, error)
	ListRepositoryReviewPolicyVersions(ctx context.Context, orgID, repoID uuid.UUID, beforeVersion *int, limit int) ([]models.CodeReviewPolicyRecord, error)
	GetPolicyByID(ctx context.Context, orgID, policyID uuid.UUID) (models.CodeReviewPolicyRecord, error)
}

type RepositoryPolicyCapabilities struct {
	Scheduling        bool
	ConditionalReview bool
}

type RepositoryPolicyCapabilityError struct {
	Field string
}

func (e *RepositoryPolicyCapabilityError) Error() string {
	return fmt.Sprintf("capability for %s is unavailable", e.Field)
}

// Validate checks explicit activations. Existing configured choices and
// inherited choices remain usable for editing after a capability is withdrawn.
func (c RepositoryPolicyCapabilities) Validate(_ models.CodeReviewPolicyConfig, next models.CodeReviewPolicyConfig, newlyPinned []string) error {
	for _, field := range newlyPinned {
		continuation := next.ContinuationPolicy.Effective()
		switch field {
		case "continuation_policy.enabled":
			if continuation.Enabled && !c.ConditionalReview {
				return &RepositoryPolicyCapabilityError{Field: field}
			}
		case "continuation_policy.automatic_evidence_rechecks":
			if continuation.AutomaticEvidenceRechecks {
				return &RepositoryPolicyCapabilityError{Field: field}
			}
		case "scheduling_policy.automatic_re_review":
			if next.SchedulingPolicy.Effective().AutomaticReReview && !c.Scheduling {
				return &RepositoryPolicyCapabilityError{Field: field}
			}
		case "scheduling_policy.quiet_period_seconds", "scheduling_policy.minimum_interval_seconds":
			if !c.Scheduling {
				return &RepositoryPolicyCapabilityError{Field: field}
			}
		}
	}
	return nil
}

func LoadRepositoryPolicyVersion(ctx context.Context, store decisionPolicyReader, orgID, repoID, policyID uuid.UUID) (models.CodeReviewPolicyRecord, error) {
	record, err := store.GetPolicyByID(ctx, orgID, policyID)
	if err != nil {
		return models.CodeReviewPolicyRecord{}, err
	}
	if record.RepositoryID == nil || *record.RepositoryID != repoID || record.RepositoryOverrides == nil || record.BaseOrgPolicyID == nil {
		return models.CodeReviewPolicyRecord{}, pgx.ErrNoRows
	}
	return record, nil
}

// PreviewRepositoryPolicyRestore validates the same candidate as a reset or
// restore. The eventual write must still match the preview's revision.
func PreviewRepositoryPolicyRestore(ctx context.Context, store RepositoryPolicyStore, orgID, repoID uuid.UUID, edit models.CodeReviewRepositoryPolicyEdit, capabilities RepositoryPolicyCapabilities) (models.CodeReviewRepositoryPolicy, error) {
	state, err := store.GetRepositoryReviewPolicy(ctx, orgID, repoID)
	if err != nil {
		return models.CodeReviewRepositoryPolicy{}, err
	}
	if state.Revision != edit.ExpectedRevision {
		return models.CodeReviewRepositoryPolicy{}, &db.CodeReviewRepositoryPolicyConflict{Revision: state.Revision}
	}
	overrides := make(map[string]json.RawMessage)
	if edit.RestorePolicyID != nil {
		target, err := LoadRepositoryPolicyVersion(ctx, store, orgID, repoID, *edit.RestorePolicyID)
		if err != nil {
			return models.CodeReviewRepositoryPolicy{}, err
		}
		overrides = target.RepositoryOverrides
	}
	config, err := models.ComposeCodeReviewRepositoryPolicy(state.OrganizationConfig, overrides)
	if err != nil {
		return models.CodeReviewRepositoryPolicy{}, err
	}
	currentValues, err := models.CodeReviewRepositoryPolicyValues(state.Config)
	if err != nil {
		return models.CodeReviewRepositoryPolicy{}, err
	}
	nextValues, err := models.CodeReviewRepositoryPolicyValues(config)
	if err != nil {
		return models.CodeReviewRepositoryPolicy{}, err
	}
	keys := make([]string, 0, len(overrides))
	newlyPinned := make([]string, 0, len(overrides))
	for key := range overrides {
		keys = append(keys, key)
		if !slices.Contains(state.OverriddenKeys, key) || !bytes.Equal(currentValues[key], nextValues[key]) {
			newlyPinned = append(newlyPinned, key)
		}
	}
	slices.Sort(keys)
	slices.Sort(newlyPinned)
	if err := capabilities.Validate(state.Config, config, newlyPinned); err != nil {
		return models.CodeReviewRepositoryPolicy{}, err
	}
	if !slices.Equal(state.OverriddenKeys, keys) || len(newlyPinned) > 0 {
		// The proposed revision has no execution identity until it is saved.
		state.EffectivePolicyID = nil
		state.EffectivePolicyVersion = nil
	}
	state.Config = config
	state.OverriddenKeys = keys
	return state, nil
}

func ListRepositoryPolicyHistory(ctx context.Context, store RepositoryPolicyStore, orgID, repoID uuid.UUID, beforeVersion *int, limit int) (models.ListResponse[models.CodeReviewPolicyRecord], error) {
	records, err := store.ListRepositoryReviewPolicyVersions(ctx, orgID, repoID, beforeVersion, limit+1)
	if err != nil {
		return models.ListResponse[models.CodeReviewPolicyRecord]{}, err
	}
	cursor := ""
	if len(records) > limit {
		records = records[:limit]
		cursor = strconv.Itoa(records[len(records)-1].Version)
	}
	if len(records) == 0 {
		// An owned repository with no revisions has an empty list. Absent and
		// cross-tenant repositories are 404, even for an exhausted cursor.
		if _, err := store.GetRepositoryReviewPolicy(ctx, orgID, repoID); err != nil {
			return models.ListResponse[models.CodeReviewPolicyRecord]{}, err
		}
	}
	if records == nil {
		records = []models.CodeReviewPolicyRecord{}
	}
	return models.ListResponse[models.CodeReviewPolicyRecord]{Data: records, Meta: models.PaginationMeta{NextCursor: cursor}}, nil
}

type RepositoryPolicyFieldChange struct {
	models.CodeReviewPolicyFieldChange
	BeforeOverridden bool `json:"before_overridden"`
	AfterOverridden  bool `json:"after_overridden"`
}

type RepositoryPolicyComparison struct {
	Newer   models.CodeReviewPolicyRecord `json:"newer"`
	Older   models.CodeReviewPolicyRecord `json:"older"`
	Changes []RepositoryPolicyFieldChange `json:"changes"`
}

func CompareRepositoryPolicyVersions(ctx context.Context, store RepositoryPolicyStore, orgID, repoID, newerID, olderID uuid.UUID) (RepositoryPolicyComparison, error) {
	newer, err := LoadRepositoryPolicyVersion(ctx, store, orgID, repoID, newerID)
	if err != nil {
		return RepositoryPolicyComparison{}, err
	}
	older, err := LoadRepositoryPolicyVersion(ctx, store, orgID, repoID, olderID)
	if err != nil {
		return RepositoryPolicyComparison{}, err
	}
	if newer.Version <= older.Version {
		return RepositoryPolicyComparison{}, ErrCodeReviewPolicyComparisonOrder
	}
	for _, record := range []*models.CodeReviewPolicyRecord{&newer, &older} {
		base, err := store.GetPolicyByID(ctx, orgID, *record.BaseOrgPolicyID)
		if err != nil {
			return RepositoryPolicyComparison{}, err
		}
		record.BaseOrgPolicyVersion = base.Version
	}
	changes, err := repositoryPolicyChanges(older, newer)
	if err != nil {
		return RepositoryPolicyComparison{}, err
	}
	return RepositoryPolicyComparison{Newer: newer, Older: older, Changes: changes}, nil
}

func repositoryPolicyChanges(before, after models.CodeReviewPolicyRecord) ([]RepositoryPolicyFieldChange, error) {
	beforeValues, err := models.CodeReviewRepositoryPolicyValues(before.Config())
	if err != nil {
		return nil, err
	}
	afterValues, err := models.CodeReviewRepositoryPolicyValues(after.Config())
	if err != nil {
		return nil, err
	}
	changes := make([]RepositoryPolicyFieldChange, 0)
	for path, afterValue := range afterValues {
		beforeValue := beforeValues[path]
		_, beforePin := before.RepositoryOverrides[path]
		_, afterPin := after.RepositoryOverrides[path]
		if beforePin == afterPin && bytes.Equal(beforeValue, afterValue) {
			continue
		}
		kind := models.CodeReviewPolicyChangeKindValue
		switch {
		case path == models.CodeReviewPolicyFieldReviewInstructions || path == models.CodeReviewPolicyFieldAutomatedApprovalPolicy:
			kind = models.CodeReviewPolicyChangeKindText
		case bytes.HasPrefix(afterValue, []byte("[")) || bytes.HasPrefix(beforeValue, []byte("[")):
			kind = models.CodeReviewPolicyChangeKindList
		}
		changes = append(changes, RepositoryPolicyFieldChange{
			CodeReviewPolicyFieldChange: models.CodeReviewPolicyFieldChange{
				CodeReviewPolicyChangedField: models.CodeReviewPolicyChangedField{Path: path, Label: policyFieldLabel(path), Kind: kind},
				Before:                       beforeValue, After: afterValue,
			},
			BeforeOverridden: beforePin, AfterOverridden: afterPin,
		})
	}
	slices.SortFunc(changes, func(a, b RepositoryPolicyFieldChange) int {
		if order := policyFieldSortKey(a.Path) - policyFieldSortKey(b.Path); order != 0 {
			return order
		}
		return strings.Compare(a.Path, b.Path)
	})
	return changes, nil
}
