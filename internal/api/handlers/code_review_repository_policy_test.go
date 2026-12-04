package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/assembledhq/143/internal/api/middleware"
	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pashagolub/pgxmock/v4"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestRepositoryPolicyRollout(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		method       string
		wantStatus   int
		wantResponse string
		missingRepo  bool
	}{
		{name: "viewer reads inherited defaults with writes disabled", method: http.MethodGet, wantStatus: 200, wantResponse: `"repository_policy_writes":false`},
		{name: "admin cannot write with flag off", method: http.MethodPatch, wantStatus: 409, wantResponse: "CODE_REVIEW_CAPABILITY_UNAVAILABLE"},
		{name: "cross-tenant read with writes disabled", method: http.MethodGet, wantStatus: 404, wantResponse: "CODE_REVIEW_POLICY_NOT_FOUND", missingRepo: true},
		{name: "cross-tenant write with writes disabled", method: http.MethodPatch, wantStatus: 404, wantResponse: "CODE_REVIEW_POLICY_NOT_FOUND", missingRepo: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			orgID, repoID := uuid.New(), uuid.New()
			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "policy request should have a database fixture")
			t.Cleanup(mock.Close)
			query := mock.ExpectQuery("FROM repositories r").WithArgs(orgID, repoID)
			if tt.missingRepo {
				query.WillReturnError(pgx.ErrNoRows)
			} else {
				query.WillReturnRows(pgxmock.NewRows([]string{"org", "repo", "repo_revision", "max_repo_version", "current_org_version"}).
					AddRow(nil, nil, 0, 0, 0))
			}
			req := repositoryPolicyRequest(tt.method, orgID, repoID, `{"expected_revision":{"organization_version":0,"repository_version":0},"set":{"enabled":false}}`)
			rr := httptest.NewRecorder()
			h := NewCodeReviewHandler(db.NewCodeReviewStore(mock), nil)
			if tt.method == http.MethodGet {
				h.GetRepositoryPolicy(rr, req)
			} else {
				h.PatchRepositoryPolicy(rr, req)
			}
			require.Equal(t, tt.wantStatus, rr.Code, "rollout must preserve reads and scoped authorization: %s", rr.Body.String())
			require.Contains(t, rr.Body.String(), tt.wantResponse, "response should identify the rollout outcome")
			require.NoError(t, mock.ExpectationsWereMet(), "handler must only read the authenticated repository")
		})
	}
}

func TestRepositoryPolicyPatchRejectsInvalidRevisionAndDuplicateMembers(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, body, field string }{
		{name: "both revisions required", body: `{"expected_revision":{"organization_version":0}}`, field: "expected_revision"},
		{name: "duplicate operations rejected", body: `{"expected_revision":{"organization_version":0,"repository_version":0},"set":{"enabled":true,"enabled":false}}`, field: "enabled"},
		{name: "repeated set objects rejected", body: `{"expected_revision":{"organization_version":0,"repository_version":0},"set":{"enabled":true},"set":{"review_instructions":"Keep this edit"}}`, field: "set"},
		{name: "repeated inherit arrays rejected even with other set values", body: `{"expected_revision":{"organization_version":0,"repository_version":0},"set":{"enabled":true},"inherit":["enabled"],"inherit":["review_instructions"]}`, field: "inherit"},
		{name: "case-insensitive top-level duplicates rejected", body: `{"expected_revision":{"organization_version":0,"repository_version":0},"inherit":[],"INHERIT":["enabled"]}`, field: "inherit"},
		{name: "nested revision duplicate rejected", body: `{"expected_revision":{"organization_version":0,"repository_version":0,"repository_version":1},"inherit":["enabled"]}`, field: "repository_version"},
		{name: "null set remains invalid", body: `{"expected_revision":{"organization_version":0,"repository_version":0},"set":null}`, field: "set"},
		{name: "path supplies unique scope", body: `{"expected_revision":{"organization_version":0,"repository_version":0},"repository_id":"hidden"}`, field: "body"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := NewCodeReviewHandler(nil, nil)
			h.SetRepositoryPolicyWritesCapability(true)
			req := repositoryPolicyRequest(http.MethodPatch, uuid.New(), uuid.New(), tt.body)
			rr := httptest.NewRecorder()
			h.PatchRepositoryPolicy(rr, req)
			require.Equal(t, http.StatusBadRequest, rr.Code, "invalid mutations should fail before reaching storage")
			var result models.ErrorResponse
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result), "mutation errors should use the standard envelope")
			require.Equal(t, "CODE_REVIEW_POLICY_INVALID", result.Error.Code, "invalid mutations should use the policy error code")
			require.Equal(t, map[string]any{"field": tt.field}, result.Error.Details, "validation should identify the invalid field")
		})
	}
}

func TestRepositoryPolicyPatchReturnsCurrentRevision(t *testing.T) {
	t.Parallel()
	orgID, repoID := uuid.New(), uuid.New()
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "policy request should have a database fixture")
	t.Cleanup(mock.Close)
	mock.ExpectBegin()
	mock.ExpectExec("SET LOCAL lock_timeout = '2s'").WillReturnResult(pgxmock.NewResult("SET", 0))
	mock.ExpectExec("pg_advisory_xact_lock").WithArgs("code_review_policy:" + orgID.String()).WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mock.ExpectQuery("FROM repositories r").WithArgs(orgID, repoID).
		WillReturnRows(pgxmock.NewRows([]string{"org", "repo", "repo_revision", "max_repo_version", "org_revision"}).
			AddRow(nil, nil, 9, 9, 7))
	mock.ExpectRollback()
	h := NewCodeReviewHandler(db.NewCodeReviewStore(mock), nil)
	h.SetRepositoryPolicyWritesCapability(true)
	req := repositoryPolicyRequest(http.MethodPatch, orgID, repoID, `{"expected_revision":{"organization_version":7,"repository_version":8},"set":{"enabled":false},"source":"mixed"}`)
	rr := httptest.NewRecorder()
	h.PatchRepositoryPolicy(rr, req)
	require.Equal(t, http.StatusConflict, rr.Code, "mixed repository provenance should reach the optimistic conflict check")
	require.JSONEq(t, `{"error":{"code":"CODE_REVIEW_POLICY_VERSION_CONFLICT","message":"Policy changed. Reload before saving your edits.","details":{"current_revision":{"organization_version":7,"repository_version":9}}}}`, rr.Body.String(), "the complete current revision should support draft reconciliation")
	require.NoError(t, mock.ExpectationsWereMet(), "a stale write should not create or change rows")
}

func TestWriteOrganizationPolicyInheritanceConflict(t *testing.T) {
	t.Parallel()
	repoID := uuid.New()
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/code-review-policies", nil)
	rr := httptest.NewRecorder()
	mapped := writePolicyInheritanceConflict(rr, req, &db.CodeReviewPolicyInheritanceConflict{
		Repositories: []db.CodeReviewPolicyInheritanceIssue{{RepositoryID: repoID, Field: "automated_approval_policy"}},
	}, nil)
	require.True(t, mapped, "an invalidated inherited setting should use the inheritance conflict contract")
	require.Equal(t, http.StatusConflict, rr.Code, "inheritance conflict is an optimistic edit conflict")
	require.JSONEq(t, `{"error":{"code":"CODE_REVIEW_POLICY_INHERITANCE_CONFLICT","message":"the organization policy would invalidate repository policies","details":{"repositories":[{"repository_id":"`+repoID.String()+`","field":"automated_approval_policy"}]}}}`, rr.Body.String(), "conflict details should show the affected repository and field without the policy text")
}

func repositoryPolicyRequest(method string, orgID, repoID uuid.UUID, body string) *http.Request {
	req := httptest.NewRequest(method, "/api/v1/repositories/"+repoID.String()+"/code-review-policy", strings.NewReader(body))
	route := chi.NewRouteContext()
	route.URLParams.Add("repository_id", repoID.String())
	ctx := middleware.WithOrgID(req.Context(), orgID)
	role := models.RoleAdmin
	if method == http.MethodGet {
		role = models.RoleViewer
	}
	ctx = middleware.WithUser(ctx, &models.User{ID: uuid.New(), OrgID: orgID, Role: role})
	return req.WithContext(context.WithValue(ctx, chi.RouteCtxKey, route))
}

func TestInternalRepositoryPolicyBindsToAuthorizedSession(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		historyAccess bool
		want          int
	}{
		{name: "the policy read grant authorizes the session repository", historyAccess: true, want: http.StatusOK},
		{name: "no policy read grant", want: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var grants []models.AgentCapabilityID
			if tt.historyAccess {
				grants = append(grants, models.AgentCapabilityReviewFeedback)
			}
			fx := newInternalCodeReviewFixture(t, grants...)
			publicCapabilities := map[string]bool{"repository_policy_writes": true, "scheduling": true}
			fx.handler.SetPolicyCapabilities(func() map[string]bool { return publicCapabilities })
			if tt.historyAccess {
				fx.mock.ExpectQuery("FROM repositories r").WithArgs(fx.orgID, fx.repoID).
					WillReturnRows(pgxmock.NewRows([]string{"org", "repo", "repo_revision", "max_repo_version", "current_org_version"}).
						AddRow(nil, nil, 0, 0, 0))
			}
			req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/code-reviews/repository-policy?repository_id="+uuid.NewString(), nil)
			req.Header.Set("Authorization", "Bearer "+fx.token)
			out := httptest.NewRecorder()
			fx.handler.RepositoryPolicy(out, req)
			require.Equal(t, tt.want, out.Code, "policy reads should be authorized by the bound session: %s", out.Body.String())
			if tt.historyAccess {
				var payload models.SingleResponse[models.CodeReviewRepositoryPolicy]
				require.NoError(t, json.Unmarshal(out.Body.Bytes(), &payload), "repository policy should use the public resolved shape")
				require.Equal(t, fx.repoID, payload.Data.RepositoryID, "a query parameter must not select a different repository")
				require.Equal(t, map[string]bool{"repository_policy_writes": false, "scheduling": true}, payload.Data.Capabilities, "the agent should retain read-side capabilities and see repository writes disabled")
				require.True(t, publicCapabilities["repository_policy_writes"], "agent response must not mutate the public capability map")
			}
			require.NoError(t, fx.mock.ExpectationsWereMet(), "the repository read should use authenticated claims only")
		})
	}
}

func TestInternalPolicyByIDRejectsSiblingRepository(t *testing.T) {
	t.Parallel()
	fx := newInternalCodeReviewFixture(t, models.AgentCapabilityReviewFeedback)
	policyID := uuid.New()
	row := internalCodeReviewPolicyRow(fx.orgID, 6, "sibling guidance", "sibling approval guidance")
	siblingID := uuid.New()
	row[0], row[2] = policyID, &siblingID
	fx.mock.ExpectQuery("FROM code_review_policies").
		WithArgs(pgx.NamedArgs{"org_id": fx.orgID, "id": policyID}).
		WillReturnRows(pgxmock.NewRows(internalCodeReviewPolicyColumns).AddRow(row...))
	req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/code-reviews/policies/"+policyID.String(), nil)
	req.Header.Set("Authorization", "Bearer "+fx.token)
	req = withChiURLParam(req, "policy_id", policyID.String())
	rec := httptest.NewRecorder()
	fx.handler.PolicyByID(rec, req)
	require.Equal(t, http.StatusNotFound, rec.Code, "sibling repositories' historical policy IDs must be out of scope: %s", rec.Body.String())
	require.NotContains(t, rec.Body.String(), "sibling guidance", "the error must not expose sibling policy content")
	require.NoError(t, fx.mock.ExpectationsWereMet(), "only the requested tenant-bound policy should be loaded")
}

func TestOrganizationPolicyPatchChecksAuthenticatedOrganization(t *testing.T) {
	t.Parallel()

	originOrg, fallbackOrg := uuid.New(), uuid.New()
	tests := []struct {
		name      string
		pathOrg   string
		headerOrg string
		status    int
		code      string
	}{
		{name: "scoped path refuses fallback with no header", pathOrg: originOrg.String(), status: http.StatusConflict, code: "CODE_REVIEW_POLICY_ORG_MISMATCH"},
		{name: "scoped path remains authoritative if header matches fallback", pathOrg: originOrg.String(), headerOrg: fallbackOrg.String(), status: http.StatusConflict, code: "CODE_REVIEW_POLICY_ORG_MISMATCH"},
		{name: "legacy patch refuses fallback with explicit header", headerOrg: originOrg.String(), status: http.StatusConflict, code: "CODE_REVIEW_POLICY_ORG_MISMATCH"},
		{name: "scoped path matching the authenticated workspace reaches payload validation", pathOrg: fallbackOrg.String(), status: http.StatusBadRequest, code: "CODE_REVIEW_POLICY_INVALID"},
		{name: "legacy patch without a header reaches payload validation", status: http.StatusBadRequest, code: "CODE_REVIEW_POLICY_INVALID"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler := NewCodeReviewHandler(nil, nil)
			url := "/api/v1/code-review-policies"
			if tt.pathOrg != "" {
				url = "/api/v1/organizations/" + tt.pathOrg + "/code-review-policy"
			}
			req := httptest.NewRequest(http.MethodPatch, url, strings.NewReader(`{"config":{"review_instructions":"synthetic draft"}}`))
			if tt.pathOrg != "" {
				req = withChiURLParam(req, "org_id", tt.pathOrg)
			}
			if tt.headerOrg != "" {
				req.Header.Set(middleware.ActiveOrgHeader, tt.headerOrg)
			}
			ctx := middleware.WithOrgID(req.Context(), fallbackOrg)
			req = req.WithContext(middleware.WithUser(ctx, &models.User{ID: uuid.New(), OrgID: fallbackOrg, Role: models.RoleAdmin}))
			rr := httptest.NewRecorder()

			handler.PatchPolicy(rr, req)

			require.Equal(t, tt.status, rr.Code, "scope checks should run before validating or saving the policy")
			require.Contains(t, rr.Body.String(), tt.code, "the error should identify scope or payload validation")
			require.NotContains(t, rr.Body.String(), "synthetic draft", "the response should omit draft content")
		})
	}
}

func TestOrganizationPolicyPatchRejectsRepositoryHints(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, query, body string }{
		{name: "repository in query", query: "?repository_id=wrong", body: `{"expected_version":2,"config":{"enabled":false}}`},
		{name: "repository id at root", body: `{"expected_version":2,"repository_id":"wrong","config":{"enabled":false}}`},
		{name: "repository id inside config", body: `{"expected_version":2,"config":{"repository_id":"wrong","enabled":false}}`},
		{name: "repository scope", body: `{"expected_version":2,"scope":"repository","config":{"enabled":false}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := NewCodeReviewHandler(nil, nil)
			req := httptest.NewRequest(http.MethodPatch, "/api/v1/code-review-policies"+tt.query, strings.NewReader(tt.body))
			orgID := uuid.New()
			ctx := middleware.WithOrgID(req.Context(), orgID)
			req = req.WithContext(middleware.WithUser(ctx, &models.User{ID: uuid.New(), OrgID: orgID, Role: models.RoleAdmin}))
			rr := httptest.NewRecorder()
			h.PatchPolicy(rr, req)
			require.Equal(t, http.StatusBadRequest, rr.Code, "repository hints should be rejected before any organization write")
			require.Contains(t, rr.Body.String(), "CODE_REVIEW_POLICY_SCOPE_UNSUPPORTED", "the response should identify the misplaced scope")
		})
	}
}

func TestAgentOrganizationPolicyPutRejectsRepositoryScope(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, body string }{
		{name: "top-level repository hint", body: `{"expected_version":0,"repository_id":"wrong","config":{"enabled":false},"reason":"Pilot"}`},
		{name: "nested mixed-case repository hint", body: `{"expected_version":1,"config":{"enabled":false,"Repository_ID":"wrong","repository_id":null},"reason":"Pilot"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fx := newInternalCodeReviewWriteFixture(t)
			req := newUpdatePolicyRequest(t, fx, tt.body)
			out := httptest.NewRecorder()
			fx.handler.UpdatePolicy(out, req)
			require.Equal(t, http.StatusBadRequest, out.Code, "an agent must not use repository scope on the organization route")
			require.Contains(t, out.Body.String(), "CODE_REVIEW_POLICY_SCOPE_UNSUPPORTED", "the rejection should identify scope rather than a stale edit token")
			require.NoError(t, fx.mock.ExpectationsWereMet(), "scope mismatch should fail before policy database access")
		})
	}
}

func TestReviewDetailReturnsRecordedPolicyToViewer(t *testing.T) {
	t.Parallel()

	fx := newInternalCodeReviewFixture(t)
	reviewID, policyID := uuid.New(), uuid.New()
	review := internalCodeReviewListRow(fx, reviewID, fx.sessionID, nil)
	review[5] = policyID
	fx.mock.ExpectQuery("m.session_id = @session_id").
		WithArgs(pgx.NamedArgs{"org_id": fx.orgID, "session_id": fx.sessionID}).
		WillReturnRows(pgxmock.NewRows(internalCodeReviewListColumns).AddRow(review...))
	version := internalCodeReviewPolicyRow(fx.orgID, 3, "recorded instructions", "recorded approval guidance")
	version[0], version[2] = policyID, &fx.repoID
	fx.mock.ExpectQuery("FROM code_review_policies").
		WithArgs(pgx.NamedArgs{"org_id": fx.orgID, "id": policyID}).
		WillReturnRows(pgxmock.NewRows(internalCodeReviewPolicyColumns).AddRow(version...))

	h := NewCodeReviewHandler(db.NewCodeReviewStore(fx.mock), nil)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/code-reviews/"+fx.sessionID.String(), nil)
	req = withChiURLParam(req, "id", fx.sessionID.String())
	ctx := middleware.WithOrgID(req.Context(), fx.orgID)
	req = req.WithContext(middleware.WithUser(ctx, &models.User{ID: uuid.New(), OrgID: fx.orgID, Role: models.RoleViewer}))
	out := httptest.NewRecorder()
	h.Get(out, req)

	require.Equal(t, http.StatusOK, out.Code, "a viewer must be able to inspect the policy for this decision: %s", out.Body.String())
	var result models.SingleResponse[models.CodeReviewListItem]
	require.NoError(t, json.Unmarshal(out.Body.Bytes(), &result), "the review detail envelope should carry the snapshot")
	require.NotNil(t, result.Data.PolicySnapshot, "the review detail should include retained evidence")
	snapshot := result.Data.PolicySnapshot
	require.True(t, snapshot.Available, "the referenced version should be retained")
	require.Equal(t, policyID, snapshot.PolicyID, "the response should identify the policy bound to the decision")
	require.Equal(t, 3, snapshot.Version, "the response should carry the immutable policy version")
	require.Equal(t, models.CodeReviewDecisionPolicyRepository, snapshot.Scope, "a legacy repository policy retains repository scope")
	require.NotNil(t, snapshot.Config, "the historical configuration should be exposed to read roles")
	require.Equal(t, "recorded instructions", snapshot.Config.ReviewInstructions, "the response should expose retained historical instructions")
	require.NoError(t, fx.mock.ExpectationsWereMet(), "review detail should load the bound policy without consulting current settings")
}

func TestOrganizationPolicyWritersReportChildConflicts(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		method string
		body   string
	}{
		{name: "legacy PUT", method: http.MethodPut, body: `{"config":{"enabled":true,"approval_mode":"approve_acceptable","automated_approval_policy":"Approve docs"}}`},
		{name: "merge PATCH", method: http.MethodPatch, body: `{"config":{"approval_mode":"approve_acceptable"},"expected_version":2}`},
		{name: "restore", method: http.MethodPost, body: `{"expected_version":2}`},
		{name: "agent PUT", method: http.MethodPut, body: `{"config":{"approval_mode":"approve_acceptable"},"expected_version":2,"reason":"Enable trusted approval"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fx := newInternalCodeReviewWriteFixture(t)
			store := db.NewCodeReviewStore(fx.mock)
			handler := NewCodeReviewHandler(store, nil)
			handler.SetPolicyHistoryService(codereviewsvc.NewPolicyHistoryService(store, nil, zerolog.Nop()))
			orgRow := internalCodeReviewPolicyRow(fx.orgID, 2, "", "Organization approval guidance")
			orgRow[6] = models.CodeReviewApprovalModeCommentOnly
			expectCurrent := func() {
				fx.mock.ExpectQuery("FROM code_review_policies").WithArgs(pgx.NamedArgs{"org_id": fx.orgID}).
					WillReturnRows(pgxmock.NewRows(internalCodeReviewPolicyColumns).AddRow(orgRow...))
			}
			policyID := uuid.New()
			switch tt.name {
			case "agent PUT":
				expectCurrent()
			case "restore":
				old := internalCodeReviewPolicyRow(fx.orgID, 1, "", "Historical approval guidance")
				old[0], old[3] = policyID, false
				for range 2 {
					fx.mock.ExpectQuery("FROM code_review_policies").WithArgs(pgx.NamedArgs{"org_id": fx.orgID, "id": policyID}).
						WillReturnRows(pgxmock.NewRows(internalCodeReviewPolicyColumns).AddRow(old...))
				}
			}
			fx.mock.ExpectBegin()
			fx.mock.ExpectExec("SET LOCAL lock_timeout = '2s'").WillReturnResult(pgxmock.NewResult("SET", 0))
			fx.mock.ExpectExec("pg_advisory_xact_lock").WithArgs("code_review_policy:" + fx.orgID.String()).
				WillReturnResult(pgxmock.NewResult("SELECT", 1))
			fx.mock.ExpectQuery("SELECT COALESCE").WithArgs(pgx.NamedArgs{"org_id": fx.orgID}).
				WillReturnRows(pgxmock.NewRows([]string{"version"}).AddRow(2))
			expectCurrent()
			child := internalCodeReviewPolicyRow(fx.orgID, 4, "", "")
			child[2], child[6] = &fx.repoID, models.CodeReviewApprovalModeCommentOnly
			child[17] = map[string]json.RawMessage{"automated_approval_policy": json.RawMessage(`""`)}
			fx.mock.ExpectQuery("repository_id IS NOT NULL AND active").WithArgs(fx.orgID).
				WillReturnRows(pgxmock.NewRows(append(append([]string{}, internalCodeReviewPolicyColumns...), "max_version")).AddRow(append(child, 4)...))
			fx.mock.ExpectRollback()

			req := httptest.NewRequest(tt.method, "/api/v1/code-review-policies", strings.NewReader(tt.body))
			ctx := middleware.WithOrgID(req.Context(), fx.orgID)
			req = req.WithContext(middleware.WithUser(ctx, &models.User{ID: uuid.New(), OrgID: fx.orgID, Role: models.RoleAdmin}))
			out := httptest.NewRecorder()
			switch tt.name {
			case "legacy PUT":
				handler.PutPolicy(out, req)
			case "merge PATCH":
				handler.PatchPolicy(out, req)
			case "restore":
				handler.RestorePolicyVersion(out, withChiURLParam(req, "policy_id", policyID.String()))
			case "agent PUT":
				fx.handler.UpdatePolicy(out, newUpdatePolicyRequest(t, fx, tt.body))
			}
			require.Equal(t, http.StatusConflict, out.Code, "an invalidated child should conflict in every organization writer: %s", out.Body.String())
			require.JSONEq(t, `{"error":{"code":"CODE_REVIEW_POLICY_INHERITANCE_CONFLICT","message":"the organization policy would invalidate repository policies","details":{"repositories":[{"repository_id":"`+fx.repoID.String()+`","field":"automated_approval_policy"}]}}}`, out.Body.String(), "all writers must expose the same scoped remediation details")
			require.NoError(t, fx.mock.ExpectationsWereMet(), "no writer should deactivate or insert a policy when inheritance fails")
		})
	}
}

func TestRepositoryPolicyPatchRejectsNULWithCanonicalField(t *testing.T) {
	t.Parallel()

	orgID, repoID := uuid.New(), uuid.New()
	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "initialize an isolated policy store")
	t.Cleanup(mock.Close)
	mock.ExpectBegin()
	mock.ExpectExec("SET LOCAL lock_timeout = '2s'").WillReturnResult(pgxmock.NewResult("SET", 0))
	mock.ExpectExec("pg_advisory_xact_lock").WithArgs("code_review_policy:" + orgID.String()).
		WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mock.ExpectQuery("FROM repositories r").WithArgs(orgID, repoID).
		WillReturnRows(pgxmock.NewRows([]string{"org", "repo", "repo_revision", "max_repo_version", "current_org_version"}).
			AddRow(nil, nil, 0, 0, 0))
	mock.ExpectRollback()

	h := NewCodeReviewHandler(db.NewCodeReviewStore(mock), nil)
	h.SetRepositoryPolicyWritesCapability(true)
	req := repositoryPolicyRequest(http.MethodPatch, orgID, repoID, `{"expected_revision":{"organization_version":0,"repository_version":0},"set":{"automated_approval_policy":"invalid\u0000text"}}`)
	out := httptest.NewRecorder()
	h.PatchRepositoryPolicy(out, req)
	require.Equal(t, http.StatusBadRequest, out.Code, "a NUL should fail typed validation instead of reaching PostgreSQL text encoding")
	require.JSONEq(t, `{"error":{"code":"CODE_REVIEW_POLICY_INVALID","message":"policy values must not contain NUL characters","details":{"field":"automated_approval_policy"}}}`,
		out.Body.String(), "the field error should preserve the guidance setting name")
	require.NoError(t, mock.ExpectationsWereMet(), "invalid text should not materialize an organization default or create a repository version")
}

func TestCodeReviewPolicyWritesReturnRetryableContention(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		repository bool
	}{
		{name: "organization patch"},
		{name: "repository patch", repository: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			orgID, repoID := uuid.New(), uuid.New()
			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "initialize isolated policy writer")
			t.Cleanup(mock.Close)
			mock.ExpectBegin()
			mock.ExpectExec("SET LOCAL lock_timeout = '2s'").WillReturnResult(pgxmock.NewResult("SET", 0))
			mock.ExpectExec("pg_advisory_xact_lock").WithArgs("code_review_policy:" + orgID.String()).
				WillReturnError(&pgconn.PgError{Code: "55P03"})
			mock.ExpectRollback()

			h := NewCodeReviewHandler(db.NewCodeReviewStore(mock), nil)
			h.SetRepositoryPolicyWritesCapability(true)
			out := httptest.NewRecorder()
			if tt.repository {
				h.PatchRepositoryPolicy(out, repositoryPolicyRequest(http.MethodPatch, orgID, repoID,
					`{"expected_revision":{"organization_version":0,"repository_version":0},"set":{"enabled":false}}`))
			} else {
				req := httptest.NewRequest(http.MethodPatch, "/api/v1/code-review-policies", strings.NewReader(`{"config":{"enabled":false},"expected_version":0}`))
				ctx := middleware.WithOrgID(req.Context(), orgID)
				req = req.WithContext(middleware.WithUser(ctx, &models.User{ID: uuid.New(), OrgID: orgID, Role: models.RoleAdmin}))
				h.PatchPolicy(out, req)
			}
			require.Equal(t, http.StatusServiceUnavailable, out.Code, "a busy policy write should be explicitly retryable")
			require.Equal(t, "2", out.Header().Get("Retry-After"), "the editor should receive a retry hint")
			require.JSONEq(t, `{"error":{"code":"CODE_REVIEW_POLICY_WRITE_UNAVAILABLE","message":"A review publication or another policy change is using these settings. Retry your draft in a moment."}}`,
				out.Body.String(), "the frontend draft recovery code should be reusable on both scopes")
			require.NoError(t, mock.ExpectationsWereMet(), "the timed-out transaction must roll back before a retry")
		})
	}
}
