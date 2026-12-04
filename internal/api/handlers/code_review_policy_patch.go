package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/assembledhq/143/internal/api/middleware"
	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

func (h *CodeReviewHandler) PatchPolicy(w http.ResponseWriter, r *http.Request) {
	orgID := middleware.OrgIDFromContext(r.Context())
	user := middleware.UserFromContext(r.Context())
	if user == nil {
		writeError(w, r, 401, "UNAUTHORIZED", "user is required")
		return
	}
	if rejectOrganizationPolicyWriteOrg(w, r, orgID) {
		return
	}
	var req struct {
		Config          json.RawMessage                   `json:"config"`
		ExpectedVersion *int                              `json:"expected_version"`
		Source          models.CodeReviewPolicyEditSource `json:"source"`
	}
	const invalidRequest = "config and a nonnegative expected_version are required"
	if !decodeOrganizationPolicyRequest(w, r, r.Body, &req, "CODE_REVIEW_POLICY_INVALID", invalidRequest) {
		return
	}
	if req.ExpectedVersion == nil || *req.ExpectedVersion < 0 || len(req.Config) == 0 {
		writeError(w, r, http.StatusBadRequest, "CODE_REVIEW_POLICY_INVALID", invalidRequest)
		return
	}
	var supplied map[string]json.RawMessage
	if err := json.Unmarshal(req.Config, &supplied); err != nil {
		writeError(w, r, 400, "CODE_REVIEW_POLICY_INVALID", "config must be an object")
		return
	}
	if _, present := supplied["scheduling_policy"]; present {
		scheduler, enabled := h.retryService.(codeReviewSchedulingService)
		if !enabled || !scheduler.SchedulingEnabled() {
			writeError(w, r, 409, "CODE_REVIEW_CAPABILITY_UNAVAILABLE", "review scheduling is not enabled")
			return
		}
	}
	if raw, present := supplied["continuation_policy"]; present {
		var requested models.CodeReviewContinuationPolicy
		if string(raw) != "null" {
			if err := json.Unmarshal(raw, &requested); err != nil {
				writeError(w, r, 400, "CODE_REVIEW_POLICY_INVALID", "invalid continuation policy", err)
				return
			}
		}
		if (requested.Enabled && !h.conditionalRecheckCapability) || requested.AutomaticEvidenceRechecks {
			writeError(w, r, 409, "CODE_REVIEW_CAPABILITY_UNAVAILABLE", "code review continuation is not available")
			return
		}
	}
	if req.Source == "" {
		req.Source = models.CodeReviewPolicyEditSourceManual
	}
	if err := req.Source.Validate(); err != nil {
		writeError(w, r, 400, "INVALID_SOURCE", "invalid policy edit source", err)
		return
	}
	record, err := h.store.PatchPolicy(r.Context(), orgID, req.Config, *req.ExpectedVersion, &user.ID)
	if errors.Is(err, db.ErrCodeReviewPolicyVersionConflict) {
		current, loadErr := h.store.ResolvePolicy(r.Context(), orgID)
		if loadErr != nil {
			writeError(w, r, 500, "CODE_REVIEW_POLICY_LOAD_FAILED", "failed to load current policy", loadErr)
			return
		}
		version := 0
		if current.Policy != nil {
			version = current.Policy.Version
		}
		writeErrorWithDetails(w, r, 409, "CODE_REVIEW_POLICY_VERSION_CONFLICT", "Policy changed. Reload before saving your edits.", map[string]int{"current_version": version}, err)
		return
	}
	if err != nil {
		if writePolicyWriteBusy(w, r, err) || writePolicyInheritanceConflict(w, r, err, nil) {
			return
		}
		var validation *models.CodeReviewPolicyValidationError
		if errors.As(err, &validation) {
			writeErrorWithDetails(w, r, 400, "CODE_REVIEW_POLICY_INVALID", "invalid policy", map[string]string{"field": validation.Field}, err)
			return
		}
		writeError(w, r, 500, "CODE_REVIEW_POLICY_SAVE_FAILED", "failed to save policy", err)
		return
	}
	writeJSON(w, 200, models.SingleResponse[models.CodeReviewPolicyRecord]{Data: record})
	details := marshalAuditDetails(*zerolog.Ctx(r.Context()), map[string]any{"scope": "organization", "source": req.Source, "version": record.Version, "changed_keys": record.ChangedKeys, "repository_versions": record.PropagatedRepositoryVersions})
	id := record.ID.String()
	emitUserAudit(h.audit, r, models.AuditActionCodeReviewPolicyUpdated, models.AuditResourceCodeReviewPolicy, &id, details)
}

func rejectOrganizationPolicyWriteOrg(w http.ResponseWriter, r *http.Request, orgID uuid.UUID) bool {
	// Authentication may fall back to another membership. The scoped URL and
	// any explicit workspace header must both agree with the resolved org.
	scopedOrg := chi.URLParam(r, "org_id")
	if (scopedOrg == "" || (orgID != uuid.Nil && strings.EqualFold(scopedOrg, orgID.String()))) &&
		activeOrgHeaderMatches(r, orgID) {
		return false
	}
	writeError(w, r, http.StatusConflict, "CODE_REVIEW_POLICY_ORG_MISMATCH", "Switch back to the organization to save this draft.")
	return true
}

// Preserve legacy decoding of unrelated fields while rejecting misplaced
// repository settings at the organization endpoint.
type organizationPolicyScopeHints struct {
	RepositoryID       json.RawMessage `json:"repository_id"`
	PolicyRepositoryID json.RawMessage `json:"policy_repository_id"`
	Scope              json.RawMessage `json:"scope"`
}

func rejectRepositoryPolicyScope(w http.ResponseWriter, r *http.Request, hints organizationPolicyScopeHints) bool {
	query := r.URL.Query()
	nonNull := func(raw json.RawMessage) bool {
		value := bytes.TrimSpace(raw)
		return len(value) > 0 && !bytes.Equal(value, []byte("null"))
	}
	var bodyScope string
	scopeHint := nonNull(hints.Scope) && (json.Unmarshal(hints.Scope, &bodyScope) != nil || bodyScope != "organization")
	for _, scope := range query["scope"] {
		scopeHint = scopeHint || scope != "organization"
	}
	if !nonNull(hints.RepositoryID) && !nonNull(hints.PolicyRepositoryID) && !scopeHint &&
		!query.Has("repository_id") && !query.Has("policy_repository_id") {
		return false
	}
	writeError(w, r, http.StatusBadRequest, "CODE_REVIEW_POLICY_SCOPE_UNSUPPORTED", "use the repository policy endpoint for repository scope")
	return true
}

func rejectRepositoryPolicyConfigScope(w http.ResponseWriter, r *http.Request, supplied map[string]json.RawMessage) bool {
	// Inspect every alias so a compatible value under one spelling cannot
	// hide a repository hint under another spelling.
	for key, value := range supplied {
		var hints organizationPolicyScopeHints
		switch {
		case strings.EqualFold(key, "repository_id"):
			hints.RepositoryID = value
		case strings.EqualFold(key, "policy_repository_id"):
			hints.PolicyRepositoryID = value
		case strings.EqualFold(key, "scope"):
			hints.Scope = value
		default:
			continue
		}
		if rejectRepositoryPolicyScope(w, r, hints) {
			return true
		}
	}
	return false
}

// Decode the first JSON value as before, checking scope-bearing members while
// their original spelling and order are still available.
func decodeOrganizationPolicyRequest(w http.ResponseWriter, r *http.Request, body io.Reader, dst any, invalidCode, invalidMessage string) bool {
	if rejectRepositoryPolicyScope(w, r, organizationPolicyScopeHints{}) {
		return false
	}
	var raw json.RawMessage
	err := json.NewDecoder(body).Decode(&raw)
	if err == nil {
		var duplicate string
		duplicate, err = duplicateOrganizationPolicyScopeMember(raw, true)
		if duplicate != "" {
			writeErrorWithDetails(w, r, http.StatusBadRequest, "CODE_REVIEW_POLICY_SCOPE_UNSUPPORTED", "policy scope members may be specified only once", map[string]string{"field": duplicate})
			return false
		}
	}
	if err == nil {
		var supplied map[string]json.RawMessage
		if json.Unmarshal(raw, &supplied) == nil {
			if rejectRepositoryPolicyConfigScope(w, r, supplied) {
				return false
			}
			for key, value := range supplied {
				if !strings.EqualFold(key, "config") {
					continue
				}
				var config map[string]json.RawMessage
				if json.Unmarshal(value, &config) == nil && rejectRepositoryPolicyConfigScope(w, r, config) {
					return false
				}
			}
		}
		err = json.Unmarshal(raw, dst)
	}
	if err != nil {
		writeError(w, r, http.StatusBadRequest, invalidCode, invalidMessage, err)
		return false
	}
	return true
}

func duplicateOrganizationPolicyScopeMember(raw json.RawMessage, envelope bool) (string, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return "", err
	}
	seen := make(map[string]bool)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return "", err
		}
		key := token.(string) // JSON object keys are strings.
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return "", err
		}
		var member string
		switch {
		case strings.EqualFold(key, "scope"):
			member = "scope"
		case strings.EqualFold(key, "repository_id"):
			member = "repository_id"
		case strings.EqualFold(key, "policy_repository_id"):
			member = "policy_repository_id"
		case envelope && strings.EqualFold(key, "config"):
			member = "config"
		default:
			continue
		}
		if seen[member] {
			return member, nil
		}
		seen[member] = true
		if member == "config" {
			if duplicate, err := duplicateOrganizationPolicyScopeMember(value, false); duplicate != "" || err != nil {
				return duplicate, err
			}
		}
	}
	return "", nil
}
