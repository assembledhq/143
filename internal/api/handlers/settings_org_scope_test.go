package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/assembledhq/143/internal/api/middleware"
	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v4"
	"github.com/stretchr/testify/require"
)

func TestSettingsPatchBindsToAuthenticatedOrganization(t *testing.T) {
	t.Parallel()
	const matching = "00000000-0000-4000-a000-000000000096"
	const revoked = "00000000-0000-4000-a000-000000000001"
	tests := []struct {
		name    string
		headers []string
		status  int
	}{
		{name: "legacy request omits workspace", status: http.StatusOK},
		{name: "workspace matches authenticated organization", headers: []string{matching}, status: http.StatusOK},
		{name: "hex case and surrounding HTTP whitespace are harmless", headers: []string{" " + strings.ToUpper(matching) + " "}, status: http.StatusOK},
		{name: "revoked workspace cannot write fallback organization", headers: []string{revoked}, status: http.StatusConflict},
		{name: "malformed header", headers: []string{"invalid"}, status: http.StatusConflict},
		{name: "malformed UUID wrapper", headers: []string{"x" + matching + "y"}, status: http.StatusConflict},
		{name: "supplied blank header", headers: []string{" "}, status: http.StatusConflict},
		{name: "ambiguous repeated headers", headers: []string{matching, revoked}, status: http.StatusConflict},
		{name: "ambiguous repeated identical headers", headers: []string{matching, matching}, status: http.StatusConflict},
		{name: "ambiguous combined header", headers: []string{matching + ", " + revoked}, status: http.StatusConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			orgID := uuid.MustParse(matching)
			var store *db.OrganizationStore
			if tt.status == http.StatusOK {
				mock, err := pgxmock.NewPool()
				require.NoError(t, err, "create a database fixture for an authorized write")
				t.Cleanup(mock.Close)
				t.Cleanup(func() {
					require.NoError(t, mock.ExpectationsWereMet(), "read and write only the authenticated workspace")
				})
				now := time.Now()
				mock.ExpectQuery("SELECT .+ FROM organizations WHERE id").
					WithArgs(pgx.NamedArgs{"id": orgID}).
					WillReturnRows(pgxmock.NewRows(orgColumns()).AddRow(orgID, "Workspace B",
						json.RawMessage(`{"opencode_routing":{"require_openrouter":true}}`), now, now))
				mock.ExpectQuery("UPDATE organizations").
					WithArgs(pgx.NamedArgs{"id": orgID, "name": "Workspace B",
						"settings": json.RawMessage(`{"opencode_routing":{"require_openrouter":false}}`)}).
					WillReturnRows(pgxmock.NewRows([]string{"updated_at"}).AddRow(now))
				store = db.NewOrganizationStore(mock)
			}
			// Rejected requests use no store: even attempting the first read
			// would fail instead of returning the expected workspace conflict.
			handler := NewSettingsHandler(store, nil)
			router := chi.NewRouter()
			router.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ctx := middleware.WithOrgID(r.Context(), orgID)
					next.ServeHTTP(w, r.WithContext(ctx))
				})
			})
			router.Patch("/api/v1/settings", handler.Update)
			req := httptest.NewRequest(http.MethodPatch, "/api/v1/settings",
				strings.NewReader(`{"settings":{"opencode_routing":{"require_openrouter":false}}}`))
			for _, value := range tt.headers {
				req.Header.Add(middleware.ActiveOrgHeader, value)
			}
			out := httptest.NewRecorder()
			router.ServeHTTP(out, req)
			require.Equal(t, tt.status, out.Code, "enforce the declared workspace on the actual settings PATCH path")
			if tt.status == http.StatusConflict {
				var response models.ErrorResponse
				require.NoError(t, json.Unmarshal(out.Body.Bytes(), &response), "read the conflict envelope")
				require.Equal(t, "SETTINGS_ORG_MISMATCH", response.Error.Code, "surface an actionable workspace conflict")
			} else {
				var response models.SingleResponse[models.Organization]
				require.NoError(t, json.Unmarshal(out.Body.Bytes(), &response), "read the saved workspace settings")
				require.Equal(t, orgID, response.Data.ID, "the response must identify the authenticated workspace")
				require.JSONEq(t, `{"opencode_routing":{"require_openrouter":false}}`, string(response.Data.Settings), "allow the authorized routing change")
			}
		})
	}
}
