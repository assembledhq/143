package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/assembledhq/143/internal/api/middleware"
	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
)

func (h *CodeReviewHandler) SetRepositoryPolicyWritesCapability(enabled bool) {
	h.repositoryPolicyWrites = enabled
}

func (h *CodeReviewHandler) PolicyCapabilities() map[string]bool {
	scheduler, ok := h.retryService.(codeReviewSchedulingService)
	return map[string]bool{
		"scheduling":                 ok && scheduler.SchedulingEnabled(),
		"conditional_recheck":        h.conditionalRecheckCapability,
		"automatic_evidence_recheck": false,
		"review_history":             h.reviewHistoryCapability,
		"repository_policy_writes":   h.repositoryPolicyWrites,
	}
}

func writeRepositoryPolicy(w http.ResponseWriter, state models.CodeReviewRepositoryPolicy, capabilities map[string]bool) {
	state.Capabilities = capabilities
	writeJSON(w, http.StatusOK, models.SingleResponse[models.CodeReviewRepositoryPolicy]{Data: state})
}

func repositoryPolicyRepoID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	repoID, err := uuid.Parse(chi.URLParam(r, "repository_id"))
	if err != nil || repoID == uuid.Nil {
		writeError(w, r, http.StatusNotFound, "REPOSITORY_NOT_FOUND", "repository not found")
		return uuid.Nil, false
	}
	return repoID, true
}

func (h *CodeReviewHandler) GetRepositoryPolicy(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryPolicyRepoID(w, r)
	if !ok {
		return
	}
	state, err := h.store.GetRepositoryReviewPolicy(r.Context(), middleware.OrgIDFromContext(r.Context()), repoID)
	if err != nil {
		writeRepositoryPolicyError(w, r, err)
		return
	}
	writeRepositoryPolicy(w, state, h.PolicyCapabilities())
}

type repositoryOverrideSet map[string]json.RawMessage

func (s *repositoryOverrideSet) UnmarshalJSON(raw []byte) error {
	if len(raw) == 0 || raw[0] != '{' {
		return &models.CodeReviewPolicyValidationError{Field: "set", Message: "set must be an object"}
	}
	return json.Unmarshal(raw, (*map[string]json.RawMessage)(s))
}

type repositoryPolicyExpectedRevision struct {
	OrganizationVersion *int `json:"organization_version"`
	RepositoryVersion   *int `json:"repository_version"`
}

type repositoryPolicyEditRequest struct {
	ExpectedRevision repositoryPolicyExpectedRevision  `json:"expected_revision"`
	Set              repositoryOverrideSet             `json:"set"`
	Inherit          []string                          `json:"inherit"`
	Source           models.CodeReviewPolicyEditSource `json:"source"`
}

func (r *repositoryPolicyEditRequest) UnmarshalJSON(raw []byte) error {
	members := json.NewDecoder(bytes.NewReader(raw))
	members.UseNumber()
	if err := validateRepositoryPolicyJSONMembers(members); err != nil {
		return err
	}
	type request repositoryPolicyEditRequest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode((*request)(r))
}

// Scan object members before typed decoding can merge or overwrite values.
func validateRepositoryPolicyJSONMembers(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		seen := make(map[string]struct{})
		for decoder.More() {
			token, err := decoder.Token()
			if err != nil {
				return err
			}
			key := token.(string) // JSON object keys are strings.
			// encoding/json accepts case-insensitive aliases for struct fields.
			foldedKey := strings.ToLower(strings.ToUpper(key))
			if _, duplicate := seen[foldedKey]; duplicate {
				return &models.CodeReviewPolicyValidationError{Field: foldedKey, Message: "duplicate policy request member"}
			}
			seen[foldedKey] = struct{}{}
			if err := validateRepositoryPolicyJSONMembers(decoder); err != nil {
				return err
			}
		}
	case json.Delim('['):
		for decoder.More() {
			if err := validateRepositoryPolicyJSONMembers(decoder); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = decoder.Token()
	return err
}

func (h *CodeReviewHandler) PatchRepositoryPolicy(w http.ResponseWriter, r *http.Request) {
	h.editRepositoryPolicy(w, r, middleware.OrgIDFromContext(r.Context()), models.CodeReviewRepositoryPolicyEditKind, false)
}

func (h *CodeReviewHandler) ResetRepositoryPolicy(w http.ResponseWriter, r *http.Request) {
	h.editRepositoryPolicy(w, r, middleware.OrgIDFromContext(r.Context()), models.CodeReviewRepositoryPolicyReset, false)
}

func (h *CodeReviewHandler) RestoreRepositoryPolicyVersion(w http.ResponseWriter, r *http.Request) {
	h.editRepositoryPolicy(w, r, middleware.OrgIDFromContext(r.Context()), models.CodeReviewRepositoryPolicyRestore, false)
}

func (h *CodeReviewHandler) PreviewRepositoryPolicyReset(w http.ResponseWriter, r *http.Request) {
	h.editRepositoryPolicy(w, r, middleware.OrgIDFromContext(r.Context()), models.CodeReviewRepositoryPolicyReset, true)
}

func (h *CodeReviewHandler) PreviewRepositoryPolicyRestore(w http.ResponseWriter, r *http.Request) {
	h.editRepositoryPolicy(w, r, middleware.OrgIDFromContext(r.Context()), models.CodeReviewRepositoryPolicyRestore, true)
}

func (h *CodeReviewHandler) editRepositoryPolicy(w http.ResponseWriter, r *http.Request, orgID uuid.UUID, kind models.CodeReviewRepositoryPolicyChangeKind, preview bool) {
	repoID, ok := repositoryPolicyRepoID(w, r)
	if !ok {
		return
	}
	user := middleware.UserFromContext(r.Context())
	if user == nil {
		writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "user is required")
		return
	}
	var restoreID *uuid.UUID
	if kind == models.CodeReviewRepositoryPolicyRestore {
		id, err := uuid.Parse(chi.URLParam(r, "policy_id"))
		if err != nil {
			writeError(w, r, http.StatusNotFound, "CODE_REVIEW_POLICY_VERSION_NOT_FOUND", "code review policy version not found")
			return
		}
		restoreID = &id
	}
	// Resolve scope before returning a rollout conflict, including for
	// cross-tenant or missing repositories.
	if !h.repositoryPolicyWrites && !preview {
		if _, err := h.store.GetRepositoryReviewPolicy(r.Context(), orgID, repoID); err != nil {
			writeRepositoryPolicyError(w, r, err)
			return
		}
		if restoreID != nil {
			if _, err := codereviewsvc.LoadRepositoryPolicyVersion(r.Context(), h.store, orgID, repoID, *restoreID); err != nil {
				writeRepositoryPolicyError(w, r, err)
				return
			}
		}
		writeRepositoryPolicyError(w, r, &codereviewsvc.RepositoryPolicyCapabilityError{Field: "repository_policy_writes"})
		return
	}
	var req repositoryPolicyEditRequest
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&req); err != nil {
		var validation *models.CodeReviewPolicyValidationError
		if errors.As(err, &validation) {
			writeRepositoryPolicyError(w, r, err)
			return
		}
		writeErrorWithDetails(w, r, http.StatusBadRequest, "CODE_REVIEW_POLICY_INVALID", "invalid policy request body", map[string]string{"field": "body"}, err)
		return
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		writeErrorWithDetails(w, r, http.StatusBadRequest, "CODE_REVIEW_POLICY_INVALID", "expected one policy request object", map[string]string{"field": "body"})
		return
	}
	expected := req.ExpectedRevision
	if expected.OrganizationVersion == nil || expected.RepositoryVersion == nil || *expected.OrganizationVersion < 0 || *expected.RepositoryVersion < 0 {
		writeErrorWithDetails(w, r, http.StatusBadRequest, "CODE_REVIEW_POLICY_INVALID", "both nonnegative expected revision versions are required", map[string]string{"field": "expected_revision"})
		return
	}
	if req.Source == "" {
		req.Source = models.CodeReviewPolicyEditSourceManual
	}
	if err := req.Source.ValidateRepository(); err != nil {
		writeErrorWithDetails(w, r, http.StatusBadRequest, "CODE_REVIEW_POLICY_INVALID", "invalid policy edit source", map[string]string{"field": "source"}, err)
		return
	}
	if kind != models.CodeReviewRepositoryPolicyEditKind && (req.Set != nil || req.Inherit != nil) {
		writeErrorWithDetails(w, r, http.StatusBadRequest, "CODE_REVIEW_POLICY_INVALID", "reset and restore only accept a revision", map[string]string{"field": "expected_revision"})
		return
	}
	edit := models.CodeReviewRepositoryPolicyEdit{
		ExpectedRevision: models.CodeReviewRepositoryPolicyRevision{
			OrganizationVersion: *expected.OrganizationVersion,
			RepositoryVersion:   *expected.RepositoryVersion,
		},
		Set: req.Set, Inherit: req.Inherit,
		Reset: kind == models.CodeReviewRepositoryPolicyReset, RestorePolicyID: restoreID,
	}
	caps := h.PolicyCapabilities()
	rules := codereviewsvc.RepositoryPolicyCapabilities{Scheduling: caps["scheduling"], ConditionalReview: caps["conditional_recheck"]}
	if preview {
		state, err := codereviewsvc.PreviewRepositoryPolicyRestore(r.Context(), h.store, orgID, repoID, edit, rules)
		if err != nil {
			writeRepositoryPolicyError(w, r, err)
			return
		}
		writeRepositoryPolicy(w, state, caps)
		return
	}
	state, err := h.store.EditRepositoryReviewPolicy(r.Context(), orgID, repoID, edit, &user.ID, rules.Validate)
	if err != nil {
		writeRepositoryPolicyError(w, r, err)
		return
	}
	h.emitRepositoryPolicyAudit(r, state, req.Source, edit)
	writeRepositoryPolicy(w, state, caps)
}

func (h *CodeReviewHandler) emitRepositoryPolicyAudit(r *http.Request, state models.CodeReviewRepositoryPolicy, source models.CodeReviewPolicyEditSource, edit models.CodeReviewRepositoryPolicyEdit) {
	if state.EditPolicyID == nil {
		return
	}
	action := models.AuditActionCodeReviewPolicyUpdated
	sourceValue := string(source)
	switch {
	case edit.RestorePolicyID != nil:
		action = models.AuditActionCodeReviewPolicyRestored
		sourceValue = "restore"
	case state.EditChangeKind != nil && *state.EditChangeKind == models.CodeReviewRepositoryPolicyReset:
		action = models.AuditActionCodeReviewPolicyReset
		sourceValue = "reset"
	}
	details := marshalAuditDetails(*zerolog.Ctx(r.Context()), map[string]any{
		"scope": "repository", "repository_id": state.RepositoryID, "source": sourceValue,
		"revision": state.Revision, "expected_revision": edit.ExpectedRevision,
		"policy_id": state.EditPolicyID, "effective_policy_id": state.EffectivePolicyID,
		"changed_keys": state.ChangedKeys, "restored_from_policy_id": edit.RestorePolicyID,
	})
	id := state.EditPolicyID.String()
	emitUserAudit(h.audit, r, action, models.AuditResourceCodeReviewPolicy, &id, details)
}

func (h *CodeReviewHandler) ListRepositoryPolicyVersions(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryPolicyRepoID(w, r)
	if !ok {
		return
	}
	beforeVersion, limit, ok := parsePolicyVersionPage(w, r)
	if !ok {
		return
	}
	page, err := codereviewsvc.ListRepositoryPolicyHistory(r.Context(), h.store, middleware.OrgIDFromContext(r.Context()), repoID, beforeVersion, limit)
	if err != nil {
		writeRepositoryPolicyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (h *CodeReviewHandler) CompareRepositoryPolicyVersions(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryPolicyRepoID(w, r)
	if !ok {
		return
	}
	newerID, olderID, ok := parsePolicyComparison(w, r)
	if !ok {
		return
	}
	comparison, err := codereviewsvc.CompareRepositoryPolicyVersions(r.Context(), h.store, middleware.OrgIDFromContext(r.Context()), repoID, newerID, olderID)
	if err != nil {
		writeRepositoryPolicyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, models.SingleResponse[codereviewsvc.RepositoryPolicyComparison]{Data: comparison})
}

func parsePolicyVersionPage(w http.ResponseWriter, r *http.Request) (*int, int, bool) {
	limit := queryInt(r, "limit", 15)
	if limit <= 0 || limit > 50 {
		limit = 15
	}
	if rawCursor := strings.TrimSpace(r.URL.Query().Get("cursor")); rawCursor != "" {
		version, err := strconv.ParseInt(rawCursor, 10, 32)
		if err != nil || version <= 0 {
			writeError(w, r, http.StatusBadRequest, "INVALID_CURSOR", "cursor must be a positive policy version")
			return nil, 0, false
		}
		parsed := int(version)
		return &parsed, limit, true
	}
	return nil, limit, true
}

func parsePolicyComparison(w http.ResponseWriter, r *http.Request) (uuid.UUID, uuid.UUID, bool) {
	newerID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("newer_id")))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_NEWER_POLICY_ID", "newer_id must be a valid policy ID")
		return uuid.Nil, uuid.Nil, false
	}
	olderID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("older_id")))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_OLDER_POLICY_ID", "older_id must be a valid policy ID")
		return uuid.Nil, uuid.Nil, false
	}
	return newerID, olderID, true
}

func writeRepositoryPolicyError(w http.ResponseWriter, r *http.Request, err error) {
	if writePolicyWriteBusy(w, r, err) {
		return
	}
	var revision *db.CodeReviewRepositoryPolicyConflict
	var capability *codereviewsvc.RepositoryPolicyCapabilityError
	var validation *models.CodeReviewPolicyValidationError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, r, http.StatusNotFound, "CODE_REVIEW_POLICY_NOT_FOUND", "repository or policy version not found")
	case errors.Is(err, codereviewsvc.ErrCodeReviewPolicyComparisonOrder):
		writeError(w, r, http.StatusBadRequest, "INVALID_POLICY_COMPARISON", "newer_id must identify a newer policy version", err)
	case errors.As(err, &revision):
		writeErrorWithDetails(w, r, http.StatusConflict, "CODE_REVIEW_POLICY_VERSION_CONFLICT", "Policy changed. Reload before saving your edits.", map[string]any{"current_revision": revision.Revision}, err)
	case errors.As(err, &capability):
		writeErrorWithDetails(w, r, http.StatusConflict, "CODE_REVIEW_CAPABILITY_UNAVAILABLE", err.Error(), map[string]string{"field": capability.Field}, err)
	case errors.As(err, &validation):
		writeErrorWithDetails(w, r, http.StatusBadRequest, "CODE_REVIEW_POLICY_INVALID", err.Error(), map[string]string{"field": validation.Field}, err)
	default:
		writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_POLICY_FAILED", "failed to process repository review policy", err)
	}
}

func writePolicyWriteBusy(w http.ResponseWriter, r *http.Request, err error) bool {
	if !errors.Is(err, db.ErrCodeReviewPolicyWriteBusy) {
		return false
	}
	w.Header().Set("Retry-After", "2")
	writeError(w, r, http.StatusServiceUnavailable, "CODE_REVIEW_POLICY_WRITE_UNAVAILABLE",
		"A review publication or another policy change is using these settings. Retry your draft in a moment.", err)
	return true
}

func writePolicyInheritanceConflict(w http.ResponseWriter, r *http.Request, err error, readableRepository *uuid.UUID) bool {
	var conflict *db.CodeReviewPolicyInheritanceConflict
	if !errors.As(err, &conflict) {
		return false
	}
	issues := conflict.Repositories
	if readableRepository != nil {
		issues = make([]db.CodeReviewPolicyInheritanceIssue, 0)
		for _, issue := range conflict.Repositories {
			if issue.RepositoryID == *readableRepository {
				issues = append(issues, issue)
			}
		}
	}
	writeErrorWithDetails(w, r, http.StatusConflict, "CODE_REVIEW_POLICY_INHERITANCE_CONFLICT",
		"the organization policy would invalidate repository policies", map[string]any{"repositories": issues}, err)
	return true
}
