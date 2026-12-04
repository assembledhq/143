package db

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/assembledhq/143/internal/models"
)

var ErrCodeReviewPolicyWriteBusy = errors.New("code review policy write is temporarily busy")

type CodeReviewRepositoryPolicyConflict struct {
	Revision models.CodeReviewRepositoryPolicyRevision
}

func (e *CodeReviewRepositoryPolicyConflict) Error() string {
	return ErrCodeReviewPolicyVersionConflict.Error()
}
func (e *CodeReviewRepositoryPolicyConflict) Unwrap() error {
	return ErrCodeReviewPolicyVersionConflict
}

type CodeReviewPolicyInheritanceIssue struct {
	RepositoryID uuid.UUID `json:"repository_id"`
	Field        string    `json:"field"`
}

type CodeReviewPolicyInheritanceConflict struct {
	Repositories []CodeReviewPolicyInheritanceIssue
}

func (e *CodeReviewPolicyInheritanceConflict) Error() string {
	return "organization policy would invalidate customized repository policies"
}

type repositoryPolicyState struct {
	organization, repository                                        *models.CodeReviewPolicyRecord
	repositoryVersion, maxRepositoryVersion, maxOrganizationVersion int
}

func (state repositoryPolicyState) resolved() models.CodeReviewResolvedPolicy {
	switch {
	case state.repository != nil:
		return models.CodeReviewResolvedPolicy{Config: state.repository.Config(), Source: "repository", Policy: state.repository}
	case state.organization != nil:
		return models.CodeReviewResolvedPolicy{Config: state.organization.Config(), Source: "organization", Policy: state.organization}
	default:
		return models.CodeReviewResolvedPolicy{Config: models.DefaultCodeReviewPolicyConfig(), Source: "default"}
	}
}

func (state repositoryPolicyState) forEditor(repoID uuid.UUID) models.CodeReviewRepositoryPolicy {
	resolved := state.resolved()
	parent := repositoryPolicyState{organization: state.organization}.resolved()
	if parent.Policy == nil {
		parent.Config = models.ResolveCodeReviewPolicyConfig(&parent.Config)
		resolved.Config = parent.Config
	}
	result := models.CodeReviewRepositoryPolicy{
		RepositoryID:       repoID,
		Config:             models.CompleteCodeReviewRepositoryPolicyConfig(resolved.Config),
		OrganizationConfig: models.CompleteCodeReviewRepositoryPolicyConfig(parent.Config),
		OverriddenKeys:     []string{},
		Revision: models.CodeReviewRepositoryPolicyRevision{
			OrganizationVersion: state.maxOrganizationVersion, RepositoryVersion: state.repositoryVersion,
		},
	}
	if state.repository != nil {
		result.OverriddenKeys = slices.Sorted(maps.Keys(state.repository.RepositoryOverrides))
	}
	if resolved.Policy != nil {
		result.EffectivePolicyID = &resolved.Policy.ID
		result.EffectivePolicyVersion = &resolved.Policy.Version
	}
	return result
}

// readRepositoryPolicyState uses one statement so a reader always sees the
// two scopes and the editor token from the same MVCC snapshot. For the legacy
// organization record, match scanCodeReviewPolicy's omission of empty continuation.
func (s *CodeReviewStore) readRepositoryPolicyState(ctx context.Context, orgID, repoID uuid.UUID) (repositoryPolicyState, error) {
	var state repositoryPolicyState
	var orgJSON []byte
	if err := s.db.QueryRow(ctx, `
		SELECT
			(SELECT CASE WHEN p.continuation_policy = '{}'::jsonb
				THEN to_jsonb(p) - 'continuation_policy' ELSE to_jsonb(p) END
			 FROM code_review_policies p
			 WHERE p.org_id = r.org_id AND p.repository_id IS NULL AND p.active),
			(SELECT to_jsonb(p) FROM code_review_policies p
			 WHERE p.org_id = r.org_id AND p.repository_id = r.id AND p.active),
			(SELECT COALESCE(MAX(p.version), 0) FROM code_review_policies p
			 WHERE p.org_id = r.org_id AND p.repository_id = r.id AND p.repository_overrides IS NOT NULL),
			(SELECT COALESCE(MAX(p.version), 0) FROM code_review_policies p
			 WHERE p.org_id = r.org_id AND COALESCE(p.repository_id, '00000000-0000-0000-0000-000000000000'::uuid) = r.id),
			(SELECT COALESCE(MAX(p.version), 0) FROM code_review_policies p
			 WHERE p.org_id = r.org_id AND COALESCE(p.repository_id, '00000000-0000-0000-0000-000000000000'::uuid) = '00000000-0000-0000-0000-000000000000'::uuid)
		FROM repositories r
		WHERE r.org_id = $1 AND r.id = $2`, orgID, repoID).Scan(
		&orgJSON, &state.repository, &state.repositoryVersion, &state.maxRepositoryVersion, &state.maxOrganizationVersion,
	); err != nil {
		return repositoryPolicyState{}, fmt.Errorf("read repository code review policy: %w", err)
	}
	if orgJSON != nil {
		if err := json.Unmarshal(orgJSON, &state.organization); err != nil {
			return repositoryPolicyState{}, fmt.Errorf("decode organization code review policy: %w", err)
		}
		// Match the legacy row decoder for historically absent scheduling.
		if scheduling := state.organization.SchedulingPolicy; scheduling != nil && *scheduling == (models.CodeReviewSchedulingPolicy{}) {
			state.organization.SchedulingPolicy = nil
		}
	}
	return state, nil
}

func (s *CodeReviewStore) ResolveRepositoryReviewPolicy(ctx context.Context, orgID, repoID uuid.UUID) (models.CodeReviewResolvedPolicy, error) {
	state, err := s.readRepositoryPolicyState(ctx, orgID, repoID)
	if err != nil {
		return models.CodeReviewResolvedPolicy{}, err
	}
	return state.resolved(), nil
}

func (s *CodeReviewStore) GetRepositoryReviewPolicy(ctx context.Context, orgID, repoID uuid.UUID) (models.CodeReviewRepositoryPolicy, error) {
	state, err := s.readRepositoryPolicyState(ctx, orgID, repoID)
	if err != nil {
		return models.CodeReviewRepositoryPolicy{}, err
	}
	return state.forEditor(repoID), nil
}

func (s *CodeReviewStore) HasRepositoryReviewPolicyHistory(ctx context.Context, orgID uuid.UUID) (bool, error) {
	var exists bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM code_review_policies WHERE org_id = $1 AND repository_overrides IS NOT NULL)
	`, orgID).Scan(&exists)
	return exists, err
}

// EnsureRepositoryReviewPolicy materializes the default once. An admission
// transaction that already owns locks retains ownership of the write.
func (s *CodeReviewStore) EnsureRepositoryReviewPolicy(ctx context.Context, orgID, repoID uuid.UUID) (models.CodeReviewResolvedPolicy, error) {
	state, err := s.readRepositoryPolicyState(ctx, orgID, repoID)
	if err != nil || state.organization != nil {
		return state.resolved(), err
	}
	if tx, ok := s.db.(pgx.Tx); ok {
		return ensureRepositoryPolicyInTx(ctx, tx, orgID, repoID)
	}
	tx, err := beginPolicyTransaction(ctx, s.db)
	if err != nil {
		return models.CodeReviewResolvedPolicy{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	policy, err := ensureRepositoryPolicyInTx(ctx, tx, orgID, repoID)
	if err != nil {
		return models.CodeReviewResolvedPolicy{}, err
	}
	return policy, tx.Commit(ctx)
}

func ensureRepositoryPolicyInTx(ctx context.Context, tx pgx.Tx, orgID, repoID uuid.UUID) (models.CodeReviewResolvedPolicy, error) {
	if err := lockCodeReviewPolicy(ctx, tx, orgID); err != nil {
		return models.CodeReviewResolvedPolicy{}, err
	}
	state, err := NewCodeReviewStore(tx).readRepositoryPolicyState(ctx, orgID, repoID)
	if err != nil {
		return models.CodeReviewResolvedPolicy{}, err
	}
	if state.organization == nil {
		if err := materializeOrgPolicy(ctx, tx, orgID, &state); err != nil {
			return models.CodeReviewResolvedPolicy{}, err
		}
	}
	return state.resolved(), nil
}

// Materialization only creates the first snapshot. A publisher without a
// matching committed policy ID cannot send, so it does not need a write fence.
func materializeOrgPolicy(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, state *repositoryPolicyState) error {
	record, err := insertPolicyRecord(ctx, tx, policyInsert{
		orgID: orgID, active: true, version: state.maxOrganizationVersion + 1, config: models.DefaultCodeReviewPolicyConfig(),
	})
	if err != nil {
		return err
	}
	state.organization = &record
	state.maxOrganizationVersion = record.Version
	return nil
}

func beginPolicyTransaction(ctx context.Context, conn DBTX) (pgx.Tx, error) {
	starter, ok := conn.(TxStarter)
	if !ok {
		return nil, fmt.Errorf("save code review policy requires transaction support")
	}
	tx, err := starter.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin code review policy tx: %w", err)
	}
	return tx, nil
}

func beginCodeReviewPolicyWriter(ctx context.Context, conn DBTX) (pgx.Tx, error) {
	tx, err := beginPolicyTransaction(ctx, conn)
	if err != nil {
		return nil, err
	}
	// Releasing a savepoint would keep SET LOCAL in the caller's transaction.
	// Nested writes use the lock budget chosen by that transaction's owner.
	_, transaction := conn.(pgx.Tx)
	_, canBeginTopLevel := conn.(interface {
		BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
	})
	if transaction && !canBeginTopLevel {
		return tx, nil
	}
	// Bound each organization lock or publication fence wait within the HTTP
	// request timeout. The setting ends with the writer's transaction.
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
		defer func() { _ = tx.Rollback(ctx) }()
		return nil, fmt.Errorf("bound code review policy writer lock wait: %w", err)
	}
	return tx, nil
}

func classifyCodeReviewPolicyWriteError(err error) error {
	var postgres *pgconn.PgError
	if errors.As(err, &postgres) && postgres.Code == "55P03" {
		return fmt.Errorf("%w: %w", ErrCodeReviewPolicyWriteBusy, err)
	}
	return err
}

func lockCodeReviewPolicy(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "code_review_policy:"+orgID.String()); err != nil {
		return fmt.Errorf("acquire code review policy lock: %w", err)
	}
	return nil
}

// RunWithCodeReviewPublicationPolicyFence protects a final policy read and
// outbound publication against committed organization and repository edits.
// The caller already owns the PR publication transaction. Rolling back the
// savepoint releases the read locks before receipt and scheduler settlement;
// keep durable writes outside the savepoint.
func RunWithCodeReviewPublicationPolicyFence(ctx context.Context, conn DBTX, orgID, repoID uuid.UUID, fn func(DBTX) error) (err error) {
	tx, ok := conn.(pgx.Tx)
	if !ok {
		return errors.New("code review publication policy fence requires a transaction")
	}
	fence, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if releaseErr := fence.Rollback(releaseCtx); releaseErr != nil {
			err = errors.Join(err, fmt.Errorf("release code review publication policy fence: %w", releaseErr))
		}
	}()
	if err := lockCodeReviewPolicyPublication(ctx, fence, orgID, nil, true); err != nil {
		return err
	}
	if err := lockCodeReviewPolicyPublication(ctx, fence, orgID, &repoID, true); err != nil {
		return err
	}
	return fn(fence)
}

func lockCodeReviewPolicyPublication(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, repoID *uuid.UUID, shared bool) error {
	key := "code_review_policy_publication:" + orgID.String()
	if repoID != nil {
		key += ":" + repoID.String()
	}
	query := "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))"
	if shared {
		query = "SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))"
	}
	if _, err := tx.Exec(ctx, query, key); err != nil {
		return fmt.Errorf("acquire code review publication policy fence: %w", err)
	}
	return nil
}

func deactivatePolicy(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, repoID *uuid.UUID) error {
	if _, err := tx.Exec(ctx, `
		UPDATE code_review_policies SET active = false
		WHERE org_id = $1 AND active AND repository_id IS NOT DISTINCT FROM $2::uuid
	`, orgID, repoID); err != nil {
		return fmt.Errorf("inactivate code review policy: %w", err)
	}
	return nil
}

type policyInsert struct {
	orgID     uuid.UUID
	repoID    *uuid.UUID
	active    bool
	version   int
	config    models.CodeReviewPolicyConfig
	userID    *uuid.UUID
	overrides map[string]json.RawMessage
	baseID    *uuid.UUID
	kind      *models.CodeReviewRepositoryPolicyChangeKind
}

const insertPolicySQL = `
	INSERT INTO code_review_policies (
		org_id, repository_id, active, version, enabled, approval_mode, review_instructions, automated_approval_policy,
		description_policy, risk_policy, agent_roster, inline_comment_limit, created_by_user_id, scheduling_policy,
		continuation_policy, repository_overrides, base_org_policy_id, repository_change_kind
	) VALUES (
		@org_id, @repo_id, @active, @version, @enabled, @approval_mode, @review_instructions, @automated_approval_policy,
		@description_policy, @risk_policy, @agent_roster, @inline_comment_limit, @created_by_user_id, @scheduling_policy,
		@continuation_policy, @repository_overrides, @base_org_policy_id, @repository_change_kind
	)`

func (insert policyInsert) args() (pgx.NamedArgs, error) {
	config := insert.config
	if insert.repoID == nil {
		// Preserve the legacy organization row encoding of effective options.
		effective := config.SchedulingPolicy.Effective()
		config.SchedulingPolicy = &models.CodeReviewSchedulingPolicy{
			AutomaticReReview: &effective.AutomaticReReview, QuietPeriodSeconds: &effective.QuietPeriodSeconds,
			MinimumIntervalSeconds: &effective.MinimumIntervalSeconds,
		}
	}
	description, risk, roster, err := marshalCodeReviewPolicyParts(config)
	if err != nil {
		return nil, err
	}
	scheduling, err := json.Marshal(config.SchedulingPolicy)
	if err != nil {
		return nil, err
	}
	continuation, err := json.Marshal(config.ContinuationPolicy.Effective())
	if err != nil {
		return nil, err
	}
	var overrides any
	if insert.overrides != nil {
		overrides = insert.overrides
	}
	return pgx.NamedArgs{
		"org_id": insert.orgID, "repo_id": insert.repoID, "active": insert.active, "version": insert.version,
		"enabled": config.Enabled, "approval_mode": config.ApprovalMode, "review_instructions": config.ReviewInstructions,
		"automated_approval_policy": config.AutomatedApprovalPolicy, "description_policy": description,
		"risk_policy": risk, "agent_roster": roster, "inline_comment_limit": config.InlineCommentLimit,
		"created_by_user_id": insert.userID, "scheduling_policy": scheduling, "continuation_policy": continuation,
		"repository_overrides": overrides, "base_org_policy_id": insert.baseID, "repository_change_kind": insert.kind,
	}, nil
}

func insertPolicyRecord(ctx context.Context, tx pgx.Tx, insert policyInsert) (models.CodeReviewPolicyRecord, error) {
	args, err := insert.args()
	if err != nil {
		return models.CodeReviewPolicyRecord{}, err
	}
	rows, err := tx.Query(ctx, insertPolicySQL+" RETURNING "+codeReviewPolicyColumns, args)
	if err != nil {
		return models.CodeReviewPolicyRecord{}, fmt.Errorf("insert code review policy: %w", err)
	}
	return collectOneCodeReviewPolicy(rows)
}

func (s *CodeReviewStore) enqueuePolicyRankRefresh(ctx context.Context, tx pgx.Tx, orgID, revisionID uuid.UUID) (uuid.UUID, error) {
	if s.jobs == nil {
		return uuid.Nil, nil
	}
	dedupeKey := "rank_code_review_disputes:policy:" + orgID.String() + ":" + revisionID.String()
	id, err := s.jobs.EnqueueInTxWithOpts(ctx, tx, orgID, EnqueueOpts{
		Queue: "feedback", JobType: models.JobTypeRankCodeReviewDispute,
		Payload: models.CodeReviewInsightPayload{OrgID: orgID}, Priority: 2,
		DedupeKey: &dedupeKey, MaxAttempts: 6,
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("enqueue policy supersession rank refresh: %w", err)
	}
	return id, nil
}

func (s *CodeReviewStore) EditRepositoryReviewPolicy(
	ctx context.Context, orgID, repoID uuid.UUID, edit models.CodeReviewRepositoryPolicyEdit, userID *uuid.UUID,
	validate func(current, next models.CodeReviewPolicyConfig, newlyPinned []string) error,
) (_ models.CodeReviewRepositoryPolicy, returnedErr error) {
	defer func() { returnedErr = classifyCodeReviewPolicyWriteError(returnedErr) }()
	tx, err := beginCodeReviewPolicyWriter(ctx, s.db)
	if err != nil {
		return models.CodeReviewRepositoryPolicy{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockCodeReviewPolicy(ctx, tx, orgID); err != nil {
		return models.CodeReviewRepositoryPolicy{}, err
	}
	store := NewCodeReviewStore(tx)
	state, err := store.readRepositoryPolicyState(ctx, orgID, repoID)
	if err != nil {
		return models.CodeReviewRepositoryPolicy{}, err
	}
	current := state.forEditor(repoID)
	if current.Revision != edit.ExpectedRevision {
		return models.CodeReviewRepositoryPolicy{}, &CodeReviewRepositoryPolicyConflict{Revision: current.Revision}
	}
	var prior map[string]json.RawMessage
	if state.repository != nil {
		prior = state.repository.RepositoryOverrides
	}
	next, kind, err := repositoryPolicyEdit(ctx, store, orgID, repoID, prior, edit)
	if err != nil {
		return models.CodeReviewRepositoryPolicy{}, err
	}
	config, err := models.ComposeCodeReviewRepositoryPolicy(current.OrganizationConfig, next)
	if err != nil {
		return models.CodeReviewRepositoryPolicy{}, err
	}
	changedKeys, err := repositoryPolicyChangedKeys(current.Config, config, prior, next)
	if err != nil {
		return models.CodeReviewRepositoryPolicy{}, err
	}
	if len(changedKeys) == 0 {
		return current, nil
	}
	if validate != nil {
		var newlyPinned []string
		for _, key := range changedKeys {
			if _, pinned := next[key]; pinned {
				newlyPinned = append(newlyPinned, key)
			}
		}
		if err := validate(current.Config, config, newlyPinned); err != nil {
			return models.CodeReviewRepositoryPolicy{}, err
		}
	}
	if state.organization == nil {
		if err := materializeOrgPolicy(ctx, tx, orgID, &state); err != nil {
			return models.CodeReviewRepositoryPolicy{}, err
		}
	}
	if err := lockCodeReviewPolicyPublication(ctx, tx, orgID, &repoID, false); err != nil {
		return models.CodeReviewRepositoryPolicy{}, err
	}
	if err := deactivatePolicy(ctx, tx, orgID, &repoID); err != nil {
		return models.CodeReviewRepositoryPolicy{}, err
	}
	record, err := insertPolicyRecord(ctx, tx, policyInsert{
		orgID: orgID, repoID: &repoID, active: len(next) > 0, version: state.maxRepositoryVersion + 1,
		config: config, userID: userID, overrides: next, baseID: &state.organization.ID, kind: &kind,
	})
	if err != nil {
		return models.CodeReviewRepositoryPolicy{}, err
	}
	rankJobID, err := s.enqueuePolicyRankRefresh(ctx, tx, orgID, record.ID)
	if err != nil {
		return models.CodeReviewRepositoryPolicy{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return models.CodeReviewRepositoryPolicy{}, err
	}
	if rankJobID != uuid.Nil {
		s.jobs.Notify(ctx, rankJobID)
	}
	state.repositoryVersion = record.Version
	state.repository = nil
	if record.Active {
		state.repository = &record
	}
	result := state.forEditor(repoID)
	result.EditPolicyID = &record.ID
	result.EditChangeKind = record.RepositoryChangeKind
	result.ChangedKeys = changedKeys
	return result, nil
}

func repositoryPolicyEdit(
	ctx context.Context, store *CodeReviewStore, orgID, repoID uuid.UUID, prior map[string]json.RawMessage, edit models.CodeReviewRepositoryPolicyEdit,
) (map[string]json.RawMessage, models.CodeReviewRepositoryPolicyChangeKind, error) {
	next := make(map[string]json.RawMessage, len(prior)+len(edit.Set))
	kind := models.CodeReviewRepositoryPolicyEditKind
	switch {
	case edit.Reset:
		kind = models.CodeReviewRepositoryPolicyReset
	case edit.RestorePolicyID != nil:
		historical, err := store.GetPolicyByID(ctx, orgID, *edit.RestorePolicyID)
		if err != nil {
			return nil, "", err
		}
		if historical.RepositoryID == nil || *historical.RepositoryID != repoID || historical.RepositoryOverrides == nil {
			return nil, "", pgx.ErrNoRows
		}
		maps.Copy(next, historical.RepositoryOverrides)
		kind = models.CodeReviewRepositoryPolicyRestore
	default:
		maps.Copy(next, prior)
		maps.Copy(next, edit.Set)
		seen := make(map[string]bool, len(edit.Inherit))
		for _, key := range edit.Inherit {
			if !models.IsCodeReviewRepositoryPolicyKey(key) {
				return nil, "", &models.CodeReviewPolicyValidationError{Field: key, Message: "unknown repository policy field"}
			}
			if _, set := edit.Set[key]; set || seen[key] {
				return nil, "", &models.CodeReviewPolicyValidationError{Field: key, Message: "each field can be edited only once"}
			}
			seen[key] = true
			delete(next, key)
		}
	}
	if len(next) == 0 {
		kind = models.CodeReviewRepositoryPolicyReset
	}
	return next, kind, nil
}

func repositoryPolicyChangedKeys(
	before, after models.CodeReviewPolicyConfig, beforeOverrides, afterOverrides map[string]json.RawMessage,
) ([]string, error) {
	oldValues, err := models.CodeReviewRepositoryPolicyValues(before)
	if err != nil {
		return nil, err
	}
	newValues, err := models.CodeReviewRepositoryPolicyValues(after)
	if err != nil {
		return nil, err
	}
	var changed []string
	for _, key := range slices.Sorted(maps.Keys(newValues)) {
		_, wasPinned := beforeOverrides[key]
		_, isPinned := afterOverrides[key]
		if wasPinned != isPinned || !bytes.Equal(oldValues[key], newValues[key]) {
			changed = append(changed, key)
		}
	}
	return changed, nil
}

type repositoryPolicyUpdate struct {
	record      models.CodeReviewPolicyRecord
	config      models.CodeReviewPolicyConfig
	version     int
	changedKeys []string
}

func prepareRepositoryPolicyUpdates(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, config models.CodeReviewPolicyConfig) ([]repositoryPolicyUpdate, error) {
	rows, err := tx.Query(ctx, `
		SELECT `+codeReviewPolicyColumns+`,
			(SELECT MAX(past.version) FROM code_review_policies past
			 WHERE past.org_id = policy.org_id
				AND COALESCE(past.repository_id, '00000000-0000-0000-0000-000000000000'::uuid) = policy.repository_id)
		FROM code_review_policies policy WHERE org_id = $1 AND repository_id IS NOT NULL AND active
		ORDER BY repository_id`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var updates []repositoryPolicyUpdate
	var issues []CodeReviewPolicyInheritanceIssue
	for rows.Next() {
		var version int
		record, err := scanCodeReviewPolicy(rows, &version)
		if err != nil {
			return nil, err
		}
		composed, err := models.ComposeCodeReviewRepositoryPolicyForOrganizationEdit(config, record.RepositoryOverrides)
		if err != nil {
			validationErrors := []error{err}
			if joined, ok := err.(interface{ Unwrap() []error }); ok {
				validationErrors = joined.Unwrap()
			}
			for _, validationErr := range validationErrors {
				var validation *models.CodeReviewPolicyValidationError
				if !errors.As(validationErr, &validation) {
					return nil, err
				}
				issues = append(issues, CodeReviewPolicyInheritanceIssue{RepositoryID: *record.RepositoryID, Field: validation.Field})
			}
			continue
		}
		changed, err := repositoryPolicyChangedKeys(record.Config(), composed, record.RepositoryOverrides, record.RepositoryOverrides)
		if err != nil {
			return nil, err
		}
		if len(changed) > 0 {
			updates = append(updates, repositoryPolicyUpdate{record: record, config: composed, version: version + 1, changedKeys: changed})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(issues) != 0 {
		return nil, &CodeReviewPolicyInheritanceConflict{Repositories: issues}
	}
	return updates, nil
}

func saveRepositoryPolicyUpdates(ctx context.Context, tx pgx.Tx, orgID, baseID uuid.UUID, userID *uuid.UUID, updates []repositoryPolicyUpdate) ([]models.CodeReviewRepositoryPolicyRevisionChange, error) {
	if len(updates) == 0 {
		return nil, nil
	}
	oldIDs := make([]uuid.UUID, 0, len(updates))
	versions := make([]models.CodeReviewRepositoryPolicyRevisionChange, len(updates))
	batch := &pgx.Batch{}
	kind := models.CodeReviewRepositoryPolicyOrgEdit
	for i, update := range updates {
		oldIDs = append(oldIDs, update.record.ID)
		args, err := (policyInsert{
			orgID: orgID, repoID: update.record.RepositoryID, active: true, version: update.version,
			config: update.config, userID: userID, overrides: update.record.RepositoryOverrides, baseID: &baseID, kind: &kind,
		}).args()
		if err != nil {
			return nil, err
		}
		version := &versions[i]
		*version = models.CodeReviewRepositoryPolicyRevisionChange{
			RepositoryID: *update.record.RepositoryID, PreviousPolicyID: update.record.ID,
			Version: update.version, ChangedKeys: update.changedKeys,
		}
		batch.Queue(insertPolicySQL+" RETURNING id", args).QueryRow(func(row pgx.Row) error {
			return row.Scan(&version.PolicyID)
		})
	}
	if _, err := tx.Exec(ctx, `
		UPDATE code_review_policies SET active = false WHERE org_id = $1 AND id = ANY($2)
	`, orgID, oldIDs); err != nil {
		return nil, fmt.Errorf("deactivate updated repository policies: %w", err)
	}
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return nil, fmt.Errorf("insert updated repository policies: %w", err)
	}
	return versions, nil
}

func (s *CodeReviewStore) ListRepositoryReviewPolicyVersions(
	ctx context.Context, orgID, repoID uuid.UUID, beforeVersion *int, limit int,
) ([]models.CodeReviewPolicyRecord, bool, error) {
	if limit <= 0 {
		limit = 25
	}
	limit = min(limit, 50)
	rows, err := s.db.Query(ctx, `
		SELECT `+codeReviewPolicyColumns+`,
			(SELECT version FROM code_review_policies base WHERE base.org_id = p.org_id AND base.id = p.base_org_policy_id)
		FROM code_review_policies p
		WHERE p.org_id = $1 AND p.repository_id = $2 AND p.repository_overrides IS NOT NULL
			AND ($3::int IS NULL OR p.version < $3)
		ORDER BY p.version DESC
		LIMIT $4`, orgID, repoID, beforeVersion, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	result := make([]models.CodeReviewPolicyRecord, 0, limit+1)
	for rows.Next() {
		var baseVersion int
		record, err := scanCodeReviewPolicy(rows, &baseVersion)
		if err != nil {
			return nil, false, err
		}
		record.BaseOrgPolicyVersion = baseVersion
		result = append(result, record)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	pageSize := min(len(result), limit)
	baseIDs := make([]uuid.UUID, 0, pageSize)
	for i := range pageSize {
		if i+1 == len(result) || len(result[i+1].RepositoryOverrides) == 0 {
			baseIDs = append(baseIDs, *result[i].BaseOrgPolicyID)
		}
	}
	bases, err := s.loadRepositoryPolicyHistoryBases(ctx, orgID, baseIDs)
	if err != nil {
		return nil, false, err
	}
	for i := range pageSize {
		var older models.CodeReviewPolicyRecord
		if i+1 < len(result) && len(result[i+1].RepositoryOverrides) > 0 {
			older = result[i+1]
		} else {
			// After a reset, subsequent parent edits are inherited immediately
			// without a repository revision. Diff the next edit against its own
			// parent so those changes aren't attributed to the repository edit.
			var ok bool
			older, ok = bases[*result[i].BaseOrgPolicyID]
			if !ok {
				return nil, false, fmt.Errorf("organization base for repository policy is missing")
			}
		}
		result[i].ChangedKeys, err = repositoryPolicyChangedKeys(older.Config(), result[i].Config(), older.RepositoryOverrides, result[i].RepositoryOverrides)
		if err != nil {
			return nil, false, err
		}
	}
	return result[:pageSize], len(result) > pageSize, nil
}

// loadRepositoryPolicyHistoryBases shares one lookup for all rows following
// a reset in the requested history page.
func (s *CodeReviewStore) loadRepositoryPolicyHistoryBases(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]models.CodeReviewPolicyRecord, error) {
	bases := make(map[uuid.UUID]models.CodeReviewPolicyRecord, len(ids))
	if len(ids) == 0 {
		return bases, nil
	}
	rows, err := s.db.Query(ctx, `SELECT `+codeReviewPolicyColumns+`
		FROM code_review_policies WHERE org_id = $1 AND id = ANY($2) AND repository_id IS NULL`, orgID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		base, err := scanCodeReviewPolicy(rows)
		if err != nil {
			return nil, err
		}
		bases[base.ID] = base
	}
	return bases, rows.Err()
}
