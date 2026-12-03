package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/assembledhq/143/internal/api/handlers"
	"github.com/assembledhq/143/internal/api/middleware"
	"github.com/assembledhq/143/internal/cache"
	"github.com/assembledhq/143/internal/config"
	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	"github.com/assembledhq/143/internal/services/claudecodeauth"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/assembledhq/143/internal/services/codexauth"
	githubratelimit "github.com/assembledhq/143/internal/services/github/ratelimit"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/pashagolub/pgxmock/v4"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestNewRouter_EncryptionKeyValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		masterKey string
		expectErr bool
	}{
		{
			name:      "returns error when encryption key is too short",
			masterKey: "short",
			expectErr: true,
		},
		{
			name:      "allows startup when encryption key is unset",
			masterKey: "",
			expectErr: false,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{EncryptionMasterKey: tt.masterKey}
			codexSvc := codexauth.NewService(nil, zerolog.Nop())
			claudeSvc := claudecodeauth.NewService(nil, zerolog.Nop())
			router, _, _, _, _, err := NewRouter(cfg, nil, zerolog.Nop(), nil, codexSvc, claudeSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
			if tt.expectErr {
				require.Error(t, err, "NewRouter should return an error when encryption key is invalid")
				require.Nil(t, router, "NewRouter should not construct a router with an invalid encryption key")
				return
			}

			require.NoError(t, err, "NewRouter should not return an error when encryption key is unset")
			require.NotNil(t, router, "NewRouter should construct a router when encryption key is unset")
		})
	}
}

func TestInternalProjectProposalRouteIsUnavailable(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{}
	codexSvc := codexauth.NewService(nil, zerolog.Nop())
	claudeSvc := claudecodeauth.NewService(nil, zerolog.Nop())
	router, _, _, _, _, err := NewRouter(cfg, nil, zerolog.Nop(), nil, codexSvc, claudeSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	require.NoError(t, err, "router should build for route availability test")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/projects/propose", bytes.NewBufferString(`{}`))
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	require.Equal(t, http.StatusNotFound, rr.Code, "PM-only internal project proposal endpoint should be absent")
}

func TestRemovedPMAutopilotRoutesAreUnavailable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		method string
		path   string
	}{
		{name: "autopilot queue", method: http.MethodGet, path: "/api/v1/autopilot/queue"},
		{name: "PM status", method: http.MethodGet, path: "/api/v1/pm/status"},
		{name: "PM analysis", method: http.MethodPost, path: "/api/v1/pm/analyze"},
		{name: "PM document pins list", method: http.MethodGet, path: "/api/v1/pm/document-set-pins"},
		{name: "PM document pins create", method: http.MethodPost, path: "/api/v1/pm/document-set-pins"},
		{name: "project run", method: http.MethodPost, path: "/api/v1/projects/" + uuid.NewString() + "/run"},
		{name: "project cycles", method: http.MethodGet, path: "/api/v1/projects/" + uuid.NewString() + "/cycles"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{}
			router, _, _, _, _, err := NewRouter(
				cfg,
				nil,
				zerolog.Nop(),
				nil,
				codexauth.NewService(nil, zerolog.Nop()),
				claudecodeauth.NewService(nil, zerolog.Nop()),
				nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
			)
			require.NoError(t, err, "router should build for removed route test")

			req := httptest.NewRequest(tt.method, tt.path, nil)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)

			require.Equal(t, http.StatusNotFound, rr.Code, "removed product route should be absent")
		})
	}
}

func TestSessionThreadPatchRouteIsBuilderWorkflowOnly(t *testing.T) {
	t.Parallel()

	source, err := os.ReadFile("router.go")
	require.NoError(t, err, "router.go should be readable for route grouping regression test")

	readGroupStart := strings.Index(string(source), `RequireRole("admin", "builder", "member", "viewer")`)
	builderGroupStart := strings.Index(string(source), `RequireRole("admin", "builder", "member")`)
	memberWriteGroupStart := strings.Index(string(source), `RequireRole("admin", "member")`)
	patchRoute := strings.Index(string(source), `r.Patch("/api/v1/sessions/{id}/threads/{tid}", sessionThreadHandler.UpdateThread)`)

	require.NotEqual(t, -1, readGroupStart, "router should still define an all-roles readable route group")
	require.NotEqual(t, -1, builderGroupStart, "router should still define a builder workflow route group")
	require.NotEqual(t, -1, memberWriteGroupStart, "router should still define an admin/member-only route group")
	require.NotEqual(t, -1, patchRoute, "thread update PATCH route should be registered")
	require.Greater(t, patchRoute, builderGroupStart, "thread update PATCH route should live in the builder workflow group")
	require.Less(t, patchRoute, memberWriteGroupStart, "thread update PATCH route should not be widened into the admin/member-only settings group")
	require.Greater(t, builderGroupStart, readGroupStart, "builder workflow route group should follow the all-roles readable group")
}

func TestSessionRenamePatchRouteIsBuilderWorkflowOnly(t *testing.T) {
	t.Parallel()

	source, err := os.ReadFile("router.go")
	require.NoError(t, err, "router.go should be readable for session rename route grouping regression test")

	route := `r.Patch("/api/v1/sessions/{id}", sessionHandler.Update)`
	readGroupStart := strings.Index(string(source), `RequireRole("admin", "builder", "member", "viewer")`)
	builderGroupStart := strings.Index(string(source), `RequireRole("admin", "builder", "member")`)
	memberWriteGroupStart := strings.Index(string(source), `RequireRole("admin", "member")`)
	patchRoute := strings.Index(string(source), route)

	require.NotEqual(t, -1, readGroupStart, "router should still define an all-roles readable route group")
	require.NotEqual(t, -1, builderGroupStart, "router should still define a builder workflow route group")
	require.NotEqual(t, -1, memberWriteGroupStart, "router should still define an admin/member-only route group")
	require.Equal(t, 1, strings.Count(string(source), route), "session rename PATCH route should be registered exactly once so it cannot also stay in the viewer-readable group")
	require.Greater(t, patchRoute, builderGroupStart, "session rename PATCH route should live in the builder workflow group because it also renames the linked PR")
	require.Less(t, patchRoute, memberWriteGroupStart, "session rename PATCH route should not be narrowed into the admin/member-only settings group")
	require.Greater(t, builderGroupStart, readGroupStart, "builder workflow route group should follow the all-roles readable group")
}

func TestPreviewPolicyMutationRouteIsAdminOnly(t *testing.T) {
	t.Parallel()

	source, err := os.ReadFile("router.go")
	require.NoError(t, err, "router.go should be readable for preview policy route grouping regression test")
	adminGroupStart := strings.Index(string(source), `RequireRole("admin")`)
	policyRoute := strings.Index(string(source), `r.Put("/api/v1/repositories/{repository_id}/preview-policy", branchPreviewHandler.UpdatePolicy)`)

	require.NotEqual(t, -1, adminGroupStart, "router should still define an admin-only route group")
	require.NotEqual(t, -1, policyRoute, "preview policy mutation route should be registered")
	require.Greater(t, policyRoute, adminGroupStart, "preview policy mutation route should live in the admin-only group")
}

func TestPreviewDiagnosticReadsAreViewerReadableButMutationsAreBuilderOnly(t *testing.T) {
	t.Parallel()

	source, err := os.ReadFile("router.go")
	require.NoError(t, err, "router.go should be readable for preview diagnostic route grouping regression test")

	readGroupStart := strings.Index(string(source), `RequireRole("admin", "builder", "member", "viewer")`)
	builderGroupStart := strings.Index(string(source), `RequireRole("admin", "builder", "member")`)
	sessionConsoleRoute := strings.Index(string(source), `r.Get("/api/v1/sessions/{id}/preview/console", previewHandler.ReadConsole)`)
	previewConsoleRoute := strings.Index(string(source), `r.Get("/api/v1/previews/{preview_id}/console", previewHandler.ReadConsole)`)
	sessionScreenshotRoute := strings.Index(string(source), `r.Post("/api/v1/sessions/{id}/preview/screenshot", previewHandler.CaptureScreenshot)`)
	sessionInteractRoute := strings.Index(string(source), `r.Post("/api/v1/sessions/{id}/preview/interact", previewHandler.ExecuteInteraction)`)
	sessionObserveRoute := strings.Index(string(source), `r.Post("/api/v1/sessions/{id}/preview/observe", previewHandler.Observe)`)
	sessionWatchRoute := strings.Index(string(source), `r.Post("/api/v1/sessions/{id}/preview/watch", previewHandler.WatchBrowser)`)
	sessionActRoute := strings.Index(string(source), `r.Post("/api/v1/sessions/{id}/preview/act", previewHandler.Act)`)
	controlReadRoute := strings.Index(string(source), `r.Get("/api/v1/sessions/{id}/preview/control", previewHandler.GetBrowserControl)`)
	humanActRoute := strings.Index(string(source), `r.Post("/api/v1/sessions/{id}/preview/control/act", previewHandler.HumanAct)`)
	previewScreenshotRoute := strings.Index(string(source), `r.Post("/api/v1/previews/{preview_id}/screenshot", previewHandler.CaptureScreenshot)`)
	previewInteractRoute := strings.Index(string(source), `r.Post("/api/v1/previews/{preview_id}/interact", previewHandler.ExecuteInteraction)`)
	updateRoute := strings.Index(string(source), `r.Post("/api/v1/sessions/{id}/preview/update", previewHandler.UpdatePreview)`)
	restartRoute := strings.Index(string(source), `r.Post("/api/v1/sessions/{id}/preview/restart", previewHandler.RestartPreview)`)

	require.NotEqual(t, -1, readGroupStart, "router should still define viewer-readable routes")
	require.NotEqual(t, -1, builderGroupStart, "router should still define builder workflow routes")
	require.NotEqual(t, -1, sessionConsoleRoute, "session console route should be registered")
	require.NotEqual(t, -1, previewConsoleRoute, "preview-id console route should be registered")
	require.NotEqual(t, -1, sessionScreenshotRoute, "session screenshot route should be registered")
	require.NotEqual(t, -1, sessionInteractRoute, "session interact route should be registered")
	require.NotEqual(t, -1, sessionObserveRoute, "session observe route should be registered")
	require.NotEqual(t, -1, sessionWatchRoute, "session watch route should be registered")
	require.NotEqual(t, -1, sessionActRoute, "session act route should be registered")
	require.NotEqual(t, -1, controlReadRoute, "browser control read route should be registered")
	require.NotEqual(t, -1, humanActRoute, "human browser input route should be registered")
	require.NotEqual(t, -1, previewScreenshotRoute, "preview-id screenshot route should be registered")
	require.NotEqual(t, -1, previewInteractRoute, "preview-id interact route should be registered")
	require.NotEqual(t, -1, updateRoute, "preview update route should be registered")
	require.NotEqual(t, -1, restartRoute, "preview restart route should be registered")
	require.Greater(t, sessionConsoleRoute, readGroupStart, "session console should live in the readable group")
	require.Less(t, sessionConsoleRoute, builderGroupStart, "session console should not require builder workflow access")
	require.Greater(t, previewConsoleRoute, readGroupStart, "preview-id console should live in the readable group")
	require.Less(t, previewConsoleRoute, builderGroupStart, "preview-id console should not require builder workflow access")
	require.Greater(t, sessionScreenshotRoute, builderGroupStart, "session screenshot should require builder workflow access because it persists outputs")
	require.Greater(t, sessionInteractRoute, builderGroupStart, "session interact should require builder workflow access because it drives the app")
	require.Greater(t, sessionWatchRoute, readGroupStart, "side-effect-free session watch should be available to preview readers")
	require.Less(t, sessionWatchRoute, builderGroupStart, "session watch should not require builder workflow access")
	require.Greater(t, sessionObserveRoute, builderGroupStart, "configurable session observe should require builder workflow access")
	require.Greater(t, sessionActRoute, builderGroupStart, "session act should require builder workflow access because it drives the app")
	require.Greater(t, controlReadRoute, readGroupStart, "browser control state should be viewer readable")
	require.Less(t, controlReadRoute, builderGroupStart, "browser control state should not require mutation access")
	require.Greater(t, humanActRoute, builderGroupStart, "human browser input should require builder workflow access")
	require.Greater(t, previewScreenshotRoute, builderGroupStart, "preview-id screenshot should require builder workflow access because it persists outputs")
	require.Greater(t, previewInteractRoute, builderGroupStart, "preview-id interact should require builder workflow access because it drives the app")
	require.Greater(t, updateRoute, builderGroupStart, "preview update should remain builder workflow access")
	require.Greater(t, restartRoute, builderGroupStart, "preview restart should remain builder workflow access")
}

func TestSandboxPreviewRoutesUseInternalSessionScope(t *testing.T) {
	t.Parallel()
	source, err := os.ReadFile("router.go")
	require.NoError(t, err, "router.go should be readable for sandbox preview route regression test")
	// Every internal route is wrapped by the per-target tool gate (design
	// doc 125), so the registration names the gate and the tool.
	ensureRoute := strings.Index(string(source), `r.Post("/sessions/{id}/preview/ensure", toolGate.Require("preview:ensure", internalAgentPreviewHandler.Ensure))`)
	observeRoute := strings.Index(string(source), `r.Post("/sessions/{id}/preview/observe", toolGate.Require("preview:observe", internalAgentPreviewHandler.Observe))`)
	actRoute := strings.Index(string(source), `r.Post("/sessions/{id}/preview/act", toolGate.Require("preview:act", internalAgentPreviewHandler.Act))`)
	controlRoute := strings.Index(string(source), `r.Get("/sessions/{id}/preview/control", toolGate.Require("preview:control", internalAgentPreviewHandler.BrowserControl))`)
	handoffRoute := strings.Index(string(source), `r.Post("/sessions/{id}/preview/control/request-handoff", toolGate.Require("preview:request_handoff", internalAgentPreviewHandler.RequestHumanHandoff))`)
	require.NotEqual(t, -1, ensureRoute, "sandbox ensure route should be registered")
	require.NotEqual(t, -1, observeRoute, "sandbox observe route should be registered")
	require.NotEqual(t, -1, actRoute, "sandbox act route should be registered")
	require.NotEqual(t, -1, controlRoute, "sandbox control-state route should be registered")
	require.NotEqual(t, -1, handoffRoute, "sandbox handoff route should be registered")
}

func TestNewRouter_WiresLinearWebhookSigningSecret(t *testing.T) {
	t.Parallel()

	source, err := os.ReadFile("router.go")
	require.NoError(t, err, "router.go should be readable for webhook wiring regression test")

	handlerConstruction := strings.Index(string(source), `handlers.NewIngestionWebhookHandler`)
	require.NotEqual(t, -1, handlerConstruction, "router should construct the ingestion webhook handler")

	setRequireSecret := strings.Index(string(source), `ingestionWebhookHandler.SetRequireSecret(cfg.Env == "production")`)
	setGlobalSecret := strings.Index(string(source), `ingestionWebhookHandler.SetGlobalLinearWebhookSecret(cfg.LinearWebhookSigningSecret)`)

	require.NotEqual(t, -1, setRequireSecret, "router should still wire production signature enforcement")
	require.NotEqual(t, -1, setGlobalSecret, "router should wire LINEAR_WEBHOOK_SIGNING_SECRET into Linear webhook verification")
	require.Greater(t, setGlobalSecret, handlerConstruction, "global Linear webhook secret should be set after handler construction")
	require.Greater(t, setGlobalSecret, setRequireSecret, "global Linear webhook secret wiring should live with the webhook verification setup")
}

func TestNewRouter_WiresCodeReviewTriggerConfig(t *testing.T) {
	t.Parallel()

	source, err := os.ReadFile("router.go")
	require.NoError(t, err, "router.go should be readable for code review trigger wiring regression test")

	serviceConstruction := strings.Index(string(source), `codereviewsvc.NewService`)
	require.NotEqual(t, -1, serviceConstruction, "router should construct the code review trigger service")

	appReviewerConfig := strings.Index(string(source), `AppReviewerLogins: cfg.CodeReviewAppReviewerLogins`)
	aliasConfig := strings.Index(string(source), `AliasLogins:       cfg.CodeReviewAliasLogins`)
	teamConfig := strings.Index(string(source), `TeamSlugs:         cfg.CodeReviewTeamSlugs`)
	setService := strings.Index(string(source), `webhookHandler.SetCodeReviewService(codeReviewSvc, pullRequestStore)`)
	threadServiceConstruction := strings.Index(string(source), `threadSvc := threadservice.NewService`)
	setThreadCanceller := strings.Index(string(source), `codeReviewSvc.SetThreadCanceller(threadSvc)`)

	require.NotEqual(t, -1, appReviewerConfig, "router should pass configured app reviewer logins into the code review service")
	require.NotEqual(t, -1, aliasConfig, "router should pass configured alias reviewer logins into the code review service")
	require.NotEqual(t, -1, teamConfig, "router should pass configured team slugs into the code review service")
	require.NotEqual(t, -1, setService, "router should wire the code review service into GitHub webhooks")
	require.NotEqual(t, -1, threadServiceConstruction, "router should construct the thread service used to cancel superseded reviews")
	require.NotEqual(t, -1, setThreadCanceller, "router should wire superseded review cancellation into the code review service")
	require.Greater(t, appReviewerConfig, serviceConstruction, "code review app reviewer config should be part of service construction")
	require.Greater(t, aliasConfig, serviceConstruction, "code review alias config should be part of service construction")
	require.Greater(t, teamConfig, serviceConstruction, "code review team config should be part of service construction")
	require.Greater(t, setService, teamConfig, "webhook handler should receive the configured service")
	require.Greater(t, setThreadCanceller, threadServiceConstruction, "code review cancellation should use the configured thread service")
}

func TestNewRouter_MountsCodeReviewGitHubTriggerSetupAsAdminOnly(t *testing.T) {
	t.Parallel()

	source, err := os.ReadFile("router.go")
	require.NoError(t, err, "router.go should be readable for code review GitHub trigger route regression test")

	readRoute := strings.Index(string(source), `r.Get("/api/v1/code-review-github-trigger", codeReviewHandler.GetGitHubTrigger)`)
	adminGroup := strings.Index(string(source), `// Admin-only routes`)
	setupRoute := strings.Index(string(source), `r.Post("/api/v1/code-review-github-trigger/setup", codeReviewHandler.SetupGitHubTrigger)`)
	deleteRoute := strings.Index(string(source), `r.Delete("/api/v1/code-review-github-trigger", codeReviewHandler.DeleteGitHubTrigger)`)

	require.NotEqual(t, -1, readRoute, "router should expose trigger status as a read route")
	require.NotEqual(t, -1, adminGroup, "router should keep an admin-only route block")
	require.NotEqual(t, -1, setupRoute, "router should expose trigger setup route")
	require.NotEqual(t, -1, deleteRoute, "router should expose trigger delete route")
	require.Less(t, readRoute, adminGroup, "trigger status should stay in the read-only org route block")
	require.Greater(t, setupRoute, adminGroup, "trigger setup should stay in the admin-only route block")
	require.Greater(t, deleteRoute, adminGroup, "trigger delete should stay in the admin-only route block")
}

func TestNewRouter_MountsCodeReviewBulkRetryAsAdminOnly(t *testing.T) {
	t.Parallel()

	source, err := os.ReadFile("router.go")
	require.NoError(t, err, "router.go should be readable for code review bulk retry route regression test")

	memberGroup := strings.Index(string(source), `RequireRole("admin", "member")`)
	singleRetry := strings.Index(string(source), `r.Post("/api/v1/code-reviews/{id}/retry", codeReviewHandler.Retry)`)
	adminGroup := strings.Index(string(source), `// Admin-only routes`)
	bulkRetry := strings.Index(string(source), `r.Post("/api/v1/code-reviews/bulk-retry", codeReviewHandler.BulkRetry)`)

	require.NotEqual(t, -1, memberGroup, "router should keep an admin/member route block")
	require.NotEqual(t, -1, singleRetry, "router should expose the single retry route")
	require.NotEqual(t, -1, adminGroup, "router should keep an admin-only route block")
	require.NotEqual(t, -1, bulkRetry, "router should expose the bulk retry route")
	require.Greater(t, singleRetry, memberGroup, "single retry should stay available to members")
	require.Less(t, singleRetry, adminGroup, "single retry should not be narrowed to admins")
	require.Greater(t, bulkRetry, adminGroup, "bulk retry should stay in the admin-only route block")
}

func testRouterPrivateKeyPEM(t *testing.T) string {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err, "rsa key generation should not return an error")

	block := &pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	}
	return string(pem.EncodeToMemory(block))
}

func TestNewRouter_GitHubAppConfigBuildsRouter(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		GitHubAppID:         143,
		GitHubAppPrivateKey: testRouterPrivateKeyPEM(t),
	}
	codexSvc := codexauth.NewService(nil, zerolog.Nop())
	claudeSvc := claudecodeauth.NewService(nil, zerolog.Nop())

	router, _, _, _, _, err := NewRouter(cfg, nil, zerolog.Nop(), nil, codexSvc, claudeSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	require.NoError(t, err, "NewRouter should build successfully when GitHub App credentials are valid")
	require.NotNil(t, router, "NewRouter should construct a router when GitHub App credentials are valid")
}

func TestNewRouter_WithRedisWiringBuildsRouter(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{}
	codexSvc := codexauth.NewService(nil, zerolog.Nop())
	claudeSvc := claudecodeauth.NewService(nil, zerolog.Nop())

	router, _, _, _, _, err := NewRouter(cfg, nil, zerolog.Nop(), nil, codexSvc, claudeSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, &cache.Client{}, &cache.SessionStreams{})
	require.NoError(t, err, "router construction should accept optional Redis dependencies")
	require.NotNil(t, router, "router should still be constructed with Redis wiring enabled")
}

func TestResolveRouterCodingCredentialStoreUsesSharedStore(t *testing.T) {
	t.Parallel()

	shared := db.NewCodingCredentialStore(nil, nil)
	got := resolveRouterCodingCredentialStore(nil, nil, shared)

	require.Same(t, shared, got, "router should reuse the process-level coding credential store when one is supplied")
}

func TestResolveRouterCodingCredentialStoreCreatesFallback(t *testing.T) {
	t.Parallel()

	got := resolveRouterCodingCredentialStore(nil, nil, nil)

	require.NotNil(t, got, "router should create a coding credential store when no shared store is supplied")
}

func TestNewRouter_BuildsWithoutOptionalReviewWiring(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{}
	codexSvc := codexauth.NewService(nil, zerolog.Nop())
	claudeSvc := claudecodeauth.NewService(nil, zerolog.Nop())

	router, _, _, _, _, err := NewRouter(cfg, nil, zerolog.Nop(), nil, codexSvc, claudeSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	require.NoError(t, err, "NewRouter should still construct the router without session-review wiring")
	require.NotNil(t, router, "NewRouter should still construct the router without session-review wiring")
}

func TestNewRouter_PublicAuthRoutesWarmAndRequireCSRF(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		CSRFSigningKey: "test-signing-key-that-is-long-enough",
	}
	codexSvc := codexauth.NewService(nil, zerolog.Nop())
	claudeSvc := claudecodeauth.NewService(nil, zerolog.Nop())

	router, _, _, _, _, err := NewRouter(cfg, nil, zerolog.Nop(), nil, codexSvc, claudeSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	require.NoError(t, err, "NewRouter should build successfully for public auth CSRF wiring")
	require.NotNil(t, router, "NewRouter should construct a router for public auth CSRF wiring")

	providersReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/providers", nil)
	providersRR := httptest.NewRecorder()
	router.ServeHTTP(providersRR, providersReq)

	require.Equal(t, http.StatusOK, providersRR.Code, "public auth provider lookup should still succeed")
	var csrfCookie *http.Cookie
	for _, cookie := range providersRR.Result().Cookies() {
		if cookie.Name == middleware.CSRFCookieName {
			csrfCookie = cookie
			break
		}
	}
	require.NotNil(t, csrfCookie, "public auth provider lookup should warm a CSRF cookie for the login form")
	require.False(t, csrfCookie.HttpOnly, "CSRF cookie must be readable by the frontend login form")

	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"email":"preview-admin@143.dev","password":"preview"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRR := httptest.NewRecorder()
	router.ServeHTTP(loginRR, loginReq)

	require.Equal(t, http.StatusForbidden, loginRR.Code, "public email login should require a CSRF token before reaching the handler")
	require.Contains(t, loginRR.Body.String(), "missing CSRF cookie", "missing public auth CSRF should return the middleware error")
}

func TestNewRouter_InternalPreviewRoutesSkipGlobalBodyLimit(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Mode:          "worker",
		NodeID:        "worker-a",
		SessionSecret: "test-session-secret",
	}
	codexSvc := codexauth.NewService(nil, zerolog.Nop())
	claudeSvc := claudecodeauth.NewService(nil, zerolog.Nop())

	router, _, _, _, _, err := NewRouter(cfg, nil, zerolog.Nop(), nil, codexSvc, claudeSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	require.NoError(t, err, "NewRouter should build successfully for worker preview route tests")
	require.NotNil(t, router, "NewRouter should construct a router for worker preview route tests")

	req := httptest.NewRequest(http.MethodPost, "/internal/preview/start", bytes.NewReader(bytes.Repeat([]byte("a"), 2<<20)))
	req.RemoteAddr = "10.0.0.10:1234"
	rr := httptest.NewRecorder()

	router.ServeHTTP(rr, req)

	require.Equal(t, http.StatusUnauthorized, rr.Code, "internal preview routes should reach preview auth instead of the global body limit")
}

func TestNewRouter_InternalPreviewRoutesSkipGlobalRateLimit(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Mode:          "worker",
		NodeID:        "worker-a",
		SessionSecret: "test-session-secret",
	}
	codexSvc := codexauth.NewService(nil, zerolog.Nop())
	claudeSvc := claudecodeauth.NewService(nil, zerolog.Nop())

	router, _, _, _, _, err := NewRouter(cfg, nil, zerolog.Nop(), nil, codexSvc, claudeSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	require.NoError(t, err, "NewRouter should build successfully for worker preview route tests")
	require.NotNil(t, router, "NewRouter should construct a router for worker preview route tests")

	for i := 0; i < 25; i++ {
		req := httptest.NewRequest(http.MethodPost, "/internal/preview/start", http.NoBody)
		req.RemoteAddr = "10.0.0.10:1234"
		rr := httptest.NewRecorder()

		router.ServeHTTP(rr, req)

		require.Equal(t, http.StatusUnauthorized, rr.Code, "internal preview routes should bypass the global IP limiter on every request")
	}
}

// repoRowCols is the column list LinearAgent bootstrap tests use when mocking
// the repositories table. Kept in one place so reordering models.Repository
// doesn't silently desync the test fixtures.
var repoRowCols = []string{
	"id", "org_id", "integration_id", "github_id", "full_name", "default_branch",
	"private", "language", "description", "clone_url", "installation_id", "status",
	"last_synced_at", "context_quality", "settings", "created_at", "updated_at",
}

func repoRow(id, orgID uuid.UUID, fullName string) []any {
	now := time.Now().UTC()
	return []any{
		id, orgID, uuid.New(), int64(1), fullName, "main",
		false, nil, nil, "https://github.com/" + fullName + ".git", int64(1), "active",
		nil, nil, json.RawMessage(`{}`), now, now,
	}
}

// TestLinearAgentBootstrapAdapter_AutoEnablesWhenUnset pins the convenience
// default: on a fresh install (Enabled == nil) the adapter flips it to true.
// Re-auth that hits this path again is idempotent — the second pass sees
// Enabled = &true and leaves it alone.
func TestLinearAgentBootstrapAdapter_AutoEnablesWhenUnset(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	now := time.Now().UTC()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err)
	defer mock.Close()

	// First call: settings have no LinearAgent at all. Expect a SELECT, a
	// repo list returning 0 rows (so DefaultRepoID stays nil), and an
	// UPDATE that flips Enabled to true.
	mock.ExpectQuery("SELECT .+ FROM organizations").
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"id", "name", "settings", "created_at", "updated_at"}).
			AddRow(orgID, "Acme", json.RawMessage(`{}`), now, now))
	mock.ExpectQuery("SELECT .+ FROM repositories").
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(repoRowCols))
	var capturedSettings []byte
	mock.ExpectExec("UPDATE organizations SET settings").
		WithArgs(capturingArgRouter(&capturedSettings), pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	adapter := linearAgentBootstrapAdapter{
		orgs:   db.NewOrganizationStore(mock),
		repos:  db.NewRepositoryStore(mock),
		logger: zerolog.Nop(),
	}
	require.NoError(t, adapter.Bootstrap(context.Background(), orgID))

	// capturedSettings now holds the LinearAgentSettings sub-document
	// (the surgical jsonb_set merge target), not the whole OrgSettings.
	var got models.LinearAgentSettings
	require.NoError(t, json.Unmarshal(capturedSettings, &got))
	require.NotNil(t, got.Enabled, "Enabled must be set so future calls treat the choice as explicit and idempotent")
	require.True(t, *got.Enabled, "fresh install should auto-enable the inbound agent")
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestLinearAgentBootstrapAdapter_PreservesExplicitDisable proves that an
// admin who turned the agent off does not get retro-enabled by a later
// re-authorize. The pointer-vs-zero distinction is load-bearing here: nil
// means "no opinion", &false means "the admin said no".
func TestLinearAgentBootstrapAdapter_PreservesExplicitDisable(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	now := time.Now().UTC()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err)
	defer mock.Close()

	priorSettings := json.RawMessage(`{"linear_agent":{"enabled":false}}`)
	mock.ExpectQuery("SELECT .+ FROM organizations").
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"id", "name", "settings", "created_at", "updated_at"}).
			AddRow(orgID, "Acme", priorSettings, now, now))
	mock.ExpectQuery("SELECT .+ FROM repositories").
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows(repoRowCols))
	// No UPDATE expected — nothing mutated, so no DB write should fire.

	adapter := linearAgentBootstrapAdapter{
		orgs:   db.NewOrganizationStore(mock),
		repos:  db.NewRepositoryStore(mock),
		logger: zerolog.Nop(),
	}
	require.NoError(t, adapter.Bootstrap(context.Background(), orgID))
	require.NoError(t, mock.ExpectationsWereMet(), "no UPDATE should fire when neither Enabled nor DefaultRepoID changed")
}

// TestLinearAgentBootstrapAdapter_AutoPicksSoleRepoAsDefault pins the
// "easy setup" affordance for the team→repo mapping: when the org has
// exactly one connected GitHub repo, that repo becomes DefaultRepoID so
// the agent works on the very first assignment without any manual
// mapping configuration.
func TestLinearAgentBootstrapAdapter_AutoPicksSoleRepoAsDefault(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	repoID := uuid.New()
	now := time.Now().UTC()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err)
	defer mock.Close()

	mock.ExpectQuery("SELECT .+ FROM organizations").
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"id", "name", "settings", "created_at", "updated_at"}).
			AddRow(orgID, "Acme", json.RawMessage(`{}`), now, now))
	rows := pgxmock.NewRows(repoRowCols).AddRow(repoRow(repoID, orgID, "acme/web")...)
	mock.ExpectQuery("SELECT .+ FROM repositories").
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(rows)
	var capturedSettings []byte
	mock.ExpectExec("UPDATE organizations SET settings").
		WithArgs(capturingArgRouter(&capturedSettings), pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	adapter := linearAgentBootstrapAdapter{
		orgs:   db.NewOrganizationStore(mock),
		repos:  db.NewRepositoryStore(mock),
		logger: zerolog.Nop(),
	}
	require.NoError(t, adapter.Bootstrap(context.Background(), orgID))

	var got models.LinearAgentSettings
	require.NoError(t, json.Unmarshal(capturedSettings, &got))
	require.NotNil(t, got.DefaultRepoID, "single-repo org should auto-set DefaultRepoID")
	require.Equal(t, repoID, *got.DefaultRepoID, "DefaultRepoID must point at the lone connected repo")
	require.NotNil(t, got.Enabled, "Enabled flip should still happen alongside the default-repo set")
	require.True(t, *got.Enabled)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestLinearAgentBootstrapAdapter_SkipsDefaultRepoWhenMultipleRepos asserts
// the no-surprise rule: with 2+ repos, the adapter refuses to guess and
// leaves DefaultRepoID nil. Admins pick explicitly in that case.
func TestLinearAgentBootstrapAdapter_SkipsDefaultRepoWhenMultipleRepos(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	now := time.Now().UTC()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err)
	defer mock.Close()

	mock.ExpectQuery("SELECT .+ FROM organizations").
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"id", "name", "settings", "created_at", "updated_at"}).
			AddRow(orgID, "Acme", json.RawMessage(`{}`), now, now))
	rows := pgxmock.NewRows(repoRowCols).
		AddRow(repoRow(uuid.New(), orgID, "acme/web")...).
		AddRow(repoRow(uuid.New(), orgID, "acme/api")...)
	mock.ExpectQuery("SELECT .+ FROM repositories").
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(rows)
	var capturedSettings []byte
	mock.ExpectExec("UPDATE organizations SET settings").
		WithArgs(capturingArgRouter(&capturedSettings), pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	adapter := linearAgentBootstrapAdapter{
		orgs:   db.NewOrganizationStore(mock),
		repos:  db.NewRepositoryStore(mock),
		logger: zerolog.Nop(),
	}
	require.NoError(t, adapter.Bootstrap(context.Background(), orgID))

	var got models.LinearAgentSettings
	require.NoError(t, json.Unmarshal(capturedSettings, &got))
	require.Nil(t, got.DefaultRepoID, "multi-repo org must NOT have a guessed default — admin picks explicitly")
	require.NotNil(t, got.Enabled, "Enabled flip is independent of repo-count guard")
	require.True(t, *got.Enabled)
	require.NoError(t, mock.ExpectationsWereMet())
}

// capturingArgRouter mirrors handlers.capturingArg for use inside router_test.go.
// Captures the matched pgxmock arg into the target so assertions can inspect
// the post-merge settings JSON written by the bootstrap adapter.
func capturingArgRouter(dst *[]byte) pgxmock.Argument {
	return capturingArgRouterImpl{dst: dst}
}

type capturingArgRouterImpl struct{ dst *[]byte }

func (c capturingArgRouterImpl) Match(v any) bool {
	switch b := v.(type) {
	case []byte:
		*c.dst = append((*c.dst)[:0], b...)
	case json.RawMessage:
		*c.dst = append((*c.dst)[:0], b...)
	case string:
		*c.dst = append((*c.dst)[:0], b...)
	default:
		return false
	}
	return true
}

func TestResolveGitHubRateLimitControllerSharesLocalCooldowns(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, source, destination string }{
		{name: "API throttle reaches worker", source: "api", destination: "worker"},
		{name: "worker throttle reaches API", source: "worker", destination: "api"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{GitHubRateLimitMode: "enforce", GitHubAppID: 1, Env: "test", GitHubRateLimitInstallationAllowlist: []int64{123, 456}}
			process, err := ResolveGitHubRateLimitController(cfg, nil, zerolog.Nop(), nil)
			require.NoError(t, err, "startup controller should construct without Redis")
			source, err := ResolveGitHubRateLimitController(cfg, nil, zerolog.Nop(), process)
			require.NoError(t, err, "source graph should reuse its process controller")
			destination, err := ResolveGitHubRateLimitController(cfg, nil, zerolog.Nop(), process)
			require.NoError(t, err, "destination graph should reuse its process controller")
			require.Same(t, source, destination, "API and worker graphs must share local fallback state")
			ctx := context.Background()
			permit, err := source.Before(ctx, githubratelimit.Scope{InstallationID: 123, Caller: tt.source})
			require.NoError(t, err, "first source request should be admitted")
			observed := source.Observe(ctx, permit, githubratelimit.Observation{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": []string{"300"}}})
			require.NotNil(t, observed.Deferral, "source throttle should create a cooldown")
			_, err = destination.Before(ctx, githubratelimit.Scope{InstallationID: 123, Caller: tt.destination})
			var deferral *githubratelimit.Deferral
			require.ErrorAs(t, err, &deferral, "other graph should defer immediately without Redis")
			require.Equal(t, observed.Deferral.RetryAt, deferral.RetryAt, "both graphs should share the exact retained cooldown")
			_, err = destination.Before(ctx, githubratelimit.Scope{InstallationID: 456, Caller: tt.destination})
			require.NoError(t, err, "other installations should remain independent")
		})
	}
}

func TestResolveGitHubRateLimitControllerStandaloneConfiguration(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, mode string
		expected   githubratelimit.Mode
		wantErr    bool
	}{
		{name: "default observation", expected: githubratelimit.ModeObserve},
		{name: "normalized configuration", mode: " ENFORCE ", expected: githubratelimit.ModeEnforce},
		{name: "explicit disabled", mode: "off", expected: githubratelimit.ModeOff},
		{name: "invalid mode", mode: "invalid", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			controller, err := ResolveGitHubRateLimitController(&config.Config{GitHubRateLimitMode: tt.mode}, nil, zerolog.Nop(), nil)
			if tt.wantErr {
				require.Error(t, err, "standalone construction should reject invalid policy")
				return
			}
			require.NoError(t, err, "standalone API/worker construction should accept supported policy")
			require.Equal(t, tt.expected, controller.Mode(), "standalone graphs should use the same default and normalization")
		})
	}
}

func TestNewRouterUsesInjectedGitHubController(t *testing.T) {
	t.Parallel()
	controller, err := ResolveGitHubRateLimitController(&config.Config{}, nil, zerolog.Nop(), nil)
	require.NoError(t, err, "shared controller should initialize")
	// A graph must not construct a second controller from its config when an
	// already validated process controller is supplied.
	cfg := &config.Config{GitHubRateLimitMode: "must-not-be-reconstructed"}
	router, _, _, _, _, err := NewRouter(cfg, nil, zerolog.Nop(), nil, codexauth.NewService(nil, zerolog.Nop()), claudecodeauth.NewService(nil, zerolog.Nop()), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, RouterSharedDependencies{GitHubRateLimitController: controller})
	require.NoError(t, err, "router should reuse the injected controller without rebuilding policy")
	require.NotNil(t, router, "shared controller should support ordinary router construction")
}

// TestInternalRoutesAreToolGated pins that every route under
// /api/v1/internal is registered through the per-target tool gate, so a
// new internal route cannot bypass the allowlist by omission.
func TestInternalRoutesAreToolGated(t *testing.T) {
	t.Parallel()
	source, err := os.ReadFile("router.go")
	require.NoError(t, err, "router.go should be readable")
	text := string(source)
	start := strings.Index(text, `r.Route("/api/v1/internal", func(r chi.Router) {`)
	require.NotEqual(t, -1, start, "internal route group exists")
	end := strings.Index(text[start:], "\n\t\t})")
	require.NotEqual(t, -1, end, "internal route group closes")
	group := text[start : start+end]
	registrations := 0
	for _, line := range strings.Split(group, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "r.Get(") && !strings.HasPrefix(trimmed, "r.Post(") && !strings.HasPrefix(trimmed, "r.Put(") && !strings.HasPrefix(trimmed, "r.Patch(") && !strings.HasPrefix(trimmed, "r.Delete(") {
			continue
		}
		registrations++
		require.Contains(t, trimmed, `toolGate.Require("`, "internal route is tool-gated: %s", trimmed)
	}
	require.Greater(t, registrations, 50, "the internal route group was found and scanned")
}

func TestRouterReportsOnlyConfiguredAdmissionWriter(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		configured bool
		want       models.CodeReviewAdmissionContractVersion
	}{{"unconfigured API", false, ""}, {"configured API", true, models.CodeReviewAdmissionContractV1}} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{Mode: "api"}
			if tt.configured {
				cfg.GitHubAppID = 143
				cfg.GitHubAppPrivateKey = testRouterPrivateKeyPEM(t)
			}
			evidence := codereviewsvc.NewAdmissionProcessEvidence("api", "synthetic-build")
			codexSvc := codexauth.NewService(nil, zerolog.Nop())
			claudeSvc := claudecodeauth.NewService(nil, zerolog.Nop())
			router, _, _, _, _, err := NewRouter(cfg, nil, zerolog.Nop(), nil, codexSvc, claudeSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, RouterSharedDependencies{CodeReviewAdmissionEvidence: evidence})
			require.NoError(t, err, "actual router graph should build with or without configured GitHub snapshots")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/healthz", nil))
			var actual models.CodeReviewAdmissionProcessEvidence
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &actual), "read process evidence from the actual routed health endpoint")
			require.Equal(t, models.CodeReviewAdmissionProcessEvidence{InstanceID: evidence.Evidence().InstanceID, BuildSHA: "synthetic-build", ContractVersion: tt.want}, actual, "router must report actual gate wiring rather than a compiled capability flag")
		})
	}
}

func TestMountRepositoryReviewPolicyRoutesEnforcesActiveOrgRole(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, role, method, suffix string
		status                     int
	}{
		{name: "viewer reads effective policy", role: "viewer", method: http.MethodGet, status: http.StatusOK},
		{name: "viewer cannot patch", role: "viewer", method: http.MethodPatch, status: http.StatusForbidden},
		{name: "viewer cannot reset", role: "viewer", method: http.MethodPost, suffix: "/reset", status: http.StatusForbidden},
		{name: "viewer cannot list arbitrary versions", role: "viewer", method: http.MethodGet, suffix: "/versions", status: http.StatusForbidden},
		{name: "viewer cannot compare arbitrary versions", role: "viewer", method: http.MethodGet, suffix: "/compare", status: http.StatusForbidden},
		{name: "viewer cannot preview a reset", role: "viewer", method: http.MethodPost, suffix: "/reset/preview", status: http.StatusForbidden},
		{name: "viewer cannot restore an arbitrary version", role: "viewer", method: http.MethodPost, suffix: "/versions/" + uuid.NewString() + "/restore", status: http.StatusForbidden},
		{name: "admin reaches rollout write gate", role: "admin", method: http.MethodPatch, status: http.StatusConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			orgID, repoID := uuid.New(), uuid.New()
			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "initialize a scoped policy store fixture")
			t.Cleanup(mock.Close)
			if tt.status != http.StatusForbidden {
				mock.ExpectQuery("FROM repositories r").WithArgs(orgID, repoID).
					WillReturnRows(pgxmock.NewRows([]string{"org", "repo", "repo_revision", "max_repo_version", "org_revision"}).AddRow(nil, nil, 0, 0, 0))
			}
			r := chi.NewRouter()
			mountRepositoryReviewPolicyRoutes(r, handlers.NewCodeReviewHandler(db.NewCodeReviewStore(mock), nil))
			req := httptest.NewRequest(tt.method, "/api/v1/repositories/"+repoID.String()+"/code-review-policy"+tt.suffix, nil)
			ctx := middleware.WithOrgID(req.Context(), orgID)
			ctx = middleware.WithActiveRole(ctx, tt.role)
			// The old primary-organization role must not grant rights here.
			req = req.WithContext(middleware.WithUser(ctx, &models.User{ID: uuid.New(), Role: models.RoleAdmin}))
			out := httptest.NewRecorder()
			r.ServeHTTP(out, req)
			require.Equal(t, tt.status, out.Code, "the endpoint should gate by the authenticated active organization's role: %s", out.Body.String())
			require.NoError(t, mock.ExpectationsWereMet(), "forbidden routes must stop before storage")
		})
	}
}
