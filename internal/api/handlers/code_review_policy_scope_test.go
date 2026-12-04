package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/assembledhq/143/internal/api/middleware"
	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestOrganizationPolicyWritersRejectRepositoryScope(t *testing.T) {
	t.Parallel()
	writers := []struct {
		name, method string
	}{
		{name: "public PUT", method: http.MethodPut},
		{name: "organization PATCH", method: http.MethodPatch},
		{name: "organization restore", method: http.MethodPost},
		{name: "agent PUT", method: http.MethodPut},
	}
	tests := []struct {
		name, fields, duplicate string
	}{
		{name: "top-level repository scope", fields: `"Scope":"repository","config":{"enabled":false}`},
		{name: "nested repository scope", fields: `"Config":{"Scope":"repository","enabled":false}`},
		{name: "nested repository id", fields: `"config":{"Repository_ID":"repo","enabled":false}`},
		{name: "top-level exact duplicate", fields: `"scope":"repository","scope":"organization","config":{"enabled":false}`, duplicate: "scope"},
		{name: "top-level case alias", fields: `"repository_id":"repo","Repository_ID":null,"config":{"enabled":false}`, duplicate: "repository_id"},
		{name: "nested exact duplicate", fields: `"config":{"scope":"repository","scope":"organization","enabled":false}`, duplicate: "scope"},
		{name: "nested case alias", fields: `"config":{"Policy_Repository_ID":"repo","policy_repository_id":null,"enabled":false}`, duplicate: "policy_repository_id"},
		{name: "exact config duplicate", fields: `"config":{"scope":"repository"},"config":{"enabled":false}`, duplicate: "config"},
		{name: "config case alias", fields: `"CONFIG":{"scope":"repository"},"config":{"enabled":false}`, duplicate: "config"},
	}
	for _, writer := range writers {
		for _, tt := range tests {
			t.Run(writer.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				fx := newInternalCodeReviewWriteFixture(t)
				handler := NewCodeReviewHandler(db.NewCodeReviewStore(fx.mock), nil)
				handler.policyHistory = &codeReviewPolicyHistoryHandlerStub{}
				body := `{"expected_version":1,"reason":"Pilot",` + tt.fields + `}`
				request := httptest.NewRequest(writer.method, "/api/v1/code-review-policies", strings.NewReader(body))
				ctx := middleware.WithOrgID(request.Context(), fx.orgID)
				request = request.WithContext(middleware.WithUser(ctx, &models.User{ID: uuid.New(), OrgID: fx.orgID, Role: models.RoleAdmin}))
				out := httptest.NewRecorder()
				switch writer.name {
				case "public PUT":
					handler.PutPolicy(out, request)
				case "organization PATCH":
					handler.PatchPolicy(out, request)
				case "organization restore":
					handler.RestorePolicyVersion(out, withChiURLParam(request, "policy_id", uuid.NewString()))
				case "agent PUT":
					fx.handler.UpdatePolicy(out, newUpdatePolicyRequest(t, fx, body))
				}
				require.Equal(t, http.StatusBadRequest, out.Code, "reject an ambiguous policy write before any storage call")
				var response models.ErrorResponse
				require.NoError(t, json.Unmarshal(out.Body.Bytes(), &response), "the response must be a standard API error")
				require.Equal(t, "CODE_REVIEW_POLICY_SCOPE_UNSUPPORTED", response.Error.Code, "the rejection must identify ambiguous policy scope")
				if tt.duplicate != "" {
					require.Equal(t, map[string]any{"field": tt.duplicate}, response.Error.Details, "identify the repeated scope-bearing field")
				}
				require.NoError(t, fx.mock.ExpectationsWereMet(), "a scope ambiguity must not reach the policy store")
			})
		}
	}
}

func TestDecodeOrganizationPolicyRequestPreservesUnrelatedUnknownFields(t *testing.T) {
	t.Parallel()
	body := `{"Scope":"organization","legacy":1,"legacy":2,"Config":{"enabled":true,"future":1,"future":2}}`
	request := httptest.NewRequest(http.MethodPut, "/api/v1/code-review-policies", strings.NewReader(body))
	out := httptest.NewRecorder()
	var req struct {
		organizationPolicyScopeHints
		Config json.RawMessage `json:"config"`
	}
	require.True(t, decodeOrganizationPolicyRequest(out, request, request.Body, &req, "INVALID_BODY", "invalid request body"),
		"the scope guard should tolerate unrelated unknown legacy fields and a unique case alias")
	require.JSONEq(t, `"organization"`, string(req.Scope), "retain the accepted explicit organization scope")
	require.JSONEq(t, `{"enabled":true,"future":2}`, string(req.Config), "do not change legacy config decoding of unrelated fields")
}

func TestLegacyOrganizationPolicyWritersBindActiveOrganization(t *testing.T) {
	t.Parallel()
	orgID := uuid.New()
	other := uuid.NewString()
	tests := []struct {
		name        string
		headers     []string
		status      int
		putCode     string
		restoreCode string
	}{
		{name: "stale", headers: []string{other}, status: 409, putCode: "CODE_REVIEW_POLICY_ORG_MISMATCH", restoreCode: "CODE_REVIEW_POLICY_ORG_MISMATCH"},
		{name: "malformed", headers: []string{"x" + orgID.String() + "y"}, status: 409, putCode: "CODE_REVIEW_POLICY_ORG_MISMATCH", restoreCode: "CODE_REVIEW_POLICY_ORG_MISMATCH"},
		{name: "empty", headers: []string{""}, status: 409, putCode: "CODE_REVIEW_POLICY_ORG_MISMATCH", restoreCode: "CODE_REVIEW_POLICY_ORG_MISMATCH"},
		{name: "ambiguous", headers: []string{orgID.String(), other}, status: 409, putCode: "CODE_REVIEW_POLICY_ORG_MISMATCH", restoreCode: "CODE_REVIEW_POLICY_ORG_MISMATCH"},
		{name: "matching", headers: []string{orgID.String()}, status: 400, putCode: "INVALID_BODY", restoreCode: "EXPECTED_VERSION_REQUIRED"},
		{name: "headerless", status: 400, putCode: "INVALID_BODY", restoreCode: "EXPECTED_VERSION_REQUIRED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := NewCodeReviewHandler(nil, nil)
			h.policyHistory = &codeReviewPolicyHistoryHandlerStub{}
			// The nil store makes any attempted read or write fail the test.
			endpoints := []struct {
				method string
				handle http.HandlerFunc
				code   string
			}{
				{http.MethodPut, h.PutPolicy, tt.putCode},
				{http.MethodPost, h.RestorePolicyVersion, tt.restoreCode},
			}
			for _, endpoint := range endpoints {
				req := httptest.NewRequest(endpoint.method, "/api/v1/code-review-policies", strings.NewReader(`{}`))
				for _, value := range tt.headers {
					req.Header.Add(middleware.ActiveOrgHeader, value)
				}
				req = withChiURLParam(req, "policy_id", uuid.NewString())
				req = req.WithContext(middleware.WithOrgID(req.Context(), orgID))
				out := httptest.NewRecorder()
				endpoint.handle(out, req)
				var response models.ErrorResponse
				require.NoError(t, json.Unmarshal(out.Body.Bytes(), &response), "the response should be an API error")
				require.Equal(t, tt.status, out.Code, "enforce scope before validating the body or hitting storage")
				require.Equal(t, endpoint.code, response.Error.Code, "identify the scope or payload failure")
			}
		})
	}
}

func TestParsePolicyVersionPageEnforcesPostgresIntegerRange(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, cursor string
		version      int
	}{
		{name: "largest supported version", cursor: "2147483647", version: 2147483647},
		{name: "one past supported range", cursor: "2147483648"},
		{name: "zero", cursor: "0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/code-review-policies/versions?cursor="+tt.cursor, nil)
			out := httptest.NewRecorder()
			version, limit, ok := parsePolicyVersionPage(out, req)
			if tt.version != 0 {
				require.True(t, ok, "valid cursor must continue to the database")
				require.Equal(t, &tt.version, version, "keep the exact bounded version")
				require.Equal(t, 15, limit, "keep the default page size")
				return
			}
			require.False(t, ok, "invalid cursor must stop before the database query")
			require.Equal(t, http.StatusBadRequest, out.Code, "out-of-range cursors are client errors")
			var response models.ErrorResponse
			require.NoError(t, json.Unmarshal(out.Body.Bytes(), &response), "the response should be an API error")
			require.Equal(t, "INVALID_CURSOR", response.Error.Code, "the error should identify the cursor")
		})
	}
}
