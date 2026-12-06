package config

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/assembledhq/143/internal/llm"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

//nolint:paralleltest // uses t.Setenv
func TestLoad_UsesDefaults(t *testing.T) {
	// Unset all vars that have defaults so env.Parse falls back to envDefault tags.
	// t.Setenv("FOO", "") sets the var to empty string. caarlos0/env treats empty
	// string the same as unset when the field has an envDefault, so defaults apply.
	t.Setenv("PORT", "")
	t.Setenv("DATABASE_URL", "")
	t.Setenv("DATABASE_MAX_CONNS", "")
	t.Setenv("DATABASE_MAX_CONN_IDLE_TIME", "")
	t.Setenv("LOG_LEVEL", "")
	t.Setenv("BASE_URL", "")
	t.Setenv("FRONTEND_URL", "")
	t.Setenv("CORS_ALLOWED_ORIGINS", "")
	t.Setenv("MODE", "")
	t.Setenv("DEMO_EMAIL", "")
	t.Setenv("DEMO_PASSWORD", "")
	t.Setenv("SANDBOX_HEALTH_CHECK_IMAGE", "")
	t.Setenv("PREVIEW_DEPENDENCY_CACHE_LOCAL_DIR", "")
	t.Setenv("PREVIEW_PACKAGE_MANAGER_CACHE_ENABLED", "")
	t.Setenv("PREVIEW_CACHE_PREWARM_ENABLED", "")
	t.Setenv("PREVIEW_CACHE_PREWARM_TIMEOUT", "")
	t.Setenv("PREVIEW_CACHE_PREWARM_PRIORITY", "")
	t.Setenv("PREVIEW_IDLE_TIMEOUT", "")
	t.Setenv("AGENT_PR_PUBLICATION_ENABLED", "")
	t.Setenv("AGENT_PR_PROMPT_ENABLED", "")
	t.Setenv("PRE_PR_REVIEW_ENABLED", "")
	// Prevent .env files from interfering with defaults
	t.Setenv("GITHUB_OAUTH_CLIENT_ID", "")
	t.Setenv("GITHUB_OAUTH_CLIENT_SECRET", "")
	t.Setenv("GITHUB_APP_ID", "")
	t.Setenv("GITHUB_RATE_LIMIT_MODE", "")
	t.Setenv("GITHUB_RATE_LIMIT_INSTALLATION_ALLOWLIST", "")
	t.Setenv("GITHUB_BACKGROUND_QUOTA_RESERVE", "")
	t.Setenv("GITHUB_BACKGROUND_QUOTA_INTERVAL", "")
	t.Setenv("PR_HEALTH_SWEEP_STALE_AFTER", "")
	t.Setenv("OPENAI_API_TYPE", "")
	t.Setenv("OPENROUTER_APP_NAME", "")
	t.Setenv("CODE_REVIEW_ASSESSMENTS_ENABLED", "")
	t.Setenv("CODE_REVIEW_RECHECKS_ENABLED", "")
	t.Setenv("CODE_REVIEW_HISTORY_ENABLED", "")
	t.Setenv("CODE_REVIEW_DISPUTE_REASSESSMENTS_ENABLED", "")
	t.Setenv("CODE_REVIEW_DISPUTE_MAX_ACTIVE_REASSESSMENTS", "")
	t.Setenv("CODE_REVIEW_CODEX_REVIEWS_PER_CREDENTIAL", "")

	cfg := Load()

	require.Equal(t, 8080, cfg.Port, "Load should default to port 8080")
	require.Equal(t, "postgres://onefortythree:dev@localhost:5432/onefortythree?sslmode=disable", cfg.DatabaseURL, "Load should default the database URL")
	require.Equal(t, int32(0), cfg.DatabaseMaxConns, "Load should default database max connections to pgxpool defaults")
	require.Equal(t, time.Duration(0), cfg.DatabaseMaxConnIdleTime, "Load should default database idle timeout to pgxpool defaults")
	require.Equal(t, "info", cfg.LogLevel, "Load should default log level to info")
	require.Equal(t, "http://localhost:8080", cfg.BaseURL, "Load should default base URL")
	require.Equal(t, "http://localhost:8080", cfg.FrontendURL, "FrontendURL should default to BaseURL")
	require.Equal(t, []string{"http://localhost:8080"}, cfg.CORSAllowedOrigins, "CORS origins should default to FrontendURL")
	require.Equal(t, int64(0), cfg.GitHubAppID, "Load should default GitHub app ID to zero")
	require.Equal(t, "observe", cfg.GitHubRateLimitMode, "Load should default GitHub cooldowns to observation mode")
	require.Equal(t, int64(0), cfg.GitHubBackgroundQuotaReserve, "background quota budgeting should default disabled")
	require.Equal(t, time.Minute, cfg.GitHubBackgroundQuotaInterval, "enabled budgeting should default to periodic minute admission")
	require.Equal(t, 10*time.Minute, cfg.PRHealthSweepStaleAfter, "Load should default the background health sweep to the ten-minute stale threshold")
	require.False(t, cfg.CodeReviewAssessmentsEnabled, "assessment capture should default disabled")
	require.False(t, cfg.CodeReviewRechecksEnabled, "recheck admission should default disabled")
	require.False(t, cfg.CodeReviewHistoryEnabled, "review history should require an explicit rollout opt-in")
	require.Empty(t, cfg.GitHubRateLimitInstallationAllowlist, "Load should default to no installation allowlist")
	require.Equal(t, "all", cfg.Mode, "Load should default mode to all")
	require.Equal(t, defaultDemoEmail, cfg.DemoEmail, "Load should default demo email to seeded admin")
	require.Equal(t, defaultDemoPassword, cfg.DemoPassword, "Load should default demo password to seeded preview password")
	require.Equal(t, 2, cfg.WorkerProcessCount, "Load should default worker process count to 2")
	require.Equal(t, 0, cfg.WorkerMaxActiveSandboxes, "Load should default worker max active sandboxes to derived mode")
	require.Equal(t, 2*time.Hour, cfg.WorkerPreviewDrainTimeout, "Load should default worker preview drain timeout to two hours")
	require.Equal(t, "chat", cfg.OpenAIAPIType, "Load should default OpenAI API type to chat")
	require.Equal(t, "143", cfg.OpenRouterAppName, "Load should default OpenRouter app name to 143")
	require.Equal(t, "busybox:1.36.1", cfg.SandboxHealthCheckImage, "Load should default the sandbox health-check image to a pinned busybox tag")
	require.Equal(t, "/var/cache/143/preview-dependency-cache", cfg.PreviewDependencyCacheLocalDir, "Load should default dependency cache local L1 storage to the production worker host cache path")
	require.True(t, cfg.PreviewPackageManagerCacheEnabled, "Load should enable package-manager caches by default")
	require.False(t, cfg.PreviewCachePrewarmEnabled, "Load should disable preview cache prewarming by default")
	require.Equal(t, 15*time.Minute, cfg.PreviewCachePrewarmTimeout, "Load should default preview cache prewarm timeout")
	require.Equal(t, -50, cfg.PreviewCachePrewarmPriority, "Load should default preview cache prewarm to low priority")
	require.Equal(t, 30*time.Minute, cfg.PreviewIdleTimeout, "Load should default preview idle retention to thirty minutes")
	require.True(t, cfg.PagerDutyIntegrationEnabled, "Load should enable PagerDuty integration by default")
	require.True(t, cfg.CodeReviewDisputeReassessmentsEnabled, "Load should enable guarded dispute reassessments by default")
	require.Equal(t, 1000, cfg.CodeReviewDisputeMaxActiveReassessments, "Load should retain a positive operator-wide reassessment ceiling by default")
	require.Equal(t, 9, cfg.CodeReviewCodexReviewsPerCredential, "Load should pace Codex review admission per subscription by default")
	require.True(t, cfg.AgentPRPublicationEnabled, "Load should enable agent PR publication after staged rollout")
	require.True(t, cfg.AgentPRPromptEnabled, "Load should enable the agent PR prompt after staged rollout")
	require.True(t, cfg.PrePRReviewEnabled, "Load should enable pre-PR review after staged rollout")
}

func TestResolvePreviewDependencyCacheLocalDir(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		value string
		want  string
	}{
		{
			name:  "keeps configured path",
			value: "/mnt/fast-cache/preview-dependency-cache",
			want:  "/mnt/fast-cache/preview-dependency-cache",
		},
		{
			name:  "trims configured path",
			value: "  /mnt/fast-cache/preview-dependency-cache  ",
			want:  "/mnt/fast-cache/preview-dependency-cache",
		},
		{
			name:  "off disables local cache",
			value: "off",
			want:  "",
		},
		{
			name:  "disabled disables local cache",
			value: "DISABLED",
			want:  "",
		},
		{
			name:  "none disables local cache",
			value: " none ",
			want:  "",
		},
		{
			name:  "blank disables local cache after explicit normalization",
			value: "   ",
			want:  "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := ResolvePreviewDependencyCacheLocalDir(tt.value)

			require.Equal(t, tt.want, got, "local dependency cache path should normalize opt-out sentinels and configured paths")
		})
	}
}

//nolint:paralleltest // uses t.Setenv
func TestLoad_UsesEnvironmentOverrides(t *testing.T) {
	t.Setenv("PORT", "9090")
	t.Setenv("DATABASE_URL", "postgres://custom")
	t.Setenv("DATABASE_MAX_CONNS", "12")
	t.Setenv("DATABASE_MAX_CONN_IDLE_TIME", "5m")
	t.Setenv("LOG_LEVEL", "debug")
	t.Setenv("BASE_URL", "https://api.example.com")
	t.Setenv("FRONTEND_URL", "https://app.example.com")
	t.Setenv("CORS_ALLOWED_ORIGINS", "https://one.example.com,https://two.example.com")
	t.Setenv("MODE", "worker")
	t.Setenv("WORKER_PROCESS_COUNT", "4")
	t.Setenv("WORKER_MAX_ACTIVE_SANDBOXES", "7")
	t.Setenv("WORKER_PREVIEW_DRAIN_TIMEOUT", "90m")
	t.Setenv("PREVIEW_IDLE_TIMEOUT", "45m")
	t.Setenv("PR_PREVIEW_SURFACES_ENABLED", "false")
	t.Setenv("GITHUB_APP_ID", "12345")
	t.Setenv("GITHUB_RATE_LIMIT_MODE", "enforce")
	t.Setenv("GITHUB_RATE_LIMIT_INSTALLATION_ALLOWLIST", "42,99")
	t.Setenv("GITHUB_BACKGROUND_QUOTA_RESERVE", "100")
	t.Setenv("GITHUB_BACKGROUND_QUOTA_INTERVAL", "2m")
	t.Setenv("PR_HEALTH_SWEEP_STALE_AFTER", "90m")
	t.Setenv("CODE_REVIEW_APP_REVIEWER_LOGINS", "143-code-reviewer,143-reviewer")
	t.Setenv("CODE_REVIEW_ALIAS_LOGINS", "ai-reviewer,bot-reviewer")
	t.Setenv("CODE_REVIEW_TEAM_SLUGS", "ai-reviewers,platform-review")
	t.Setenv("CODE_REVIEW_ASSESSMENTS_ENABLED", "true")
	t.Setenv("CODE_REVIEW_RECHECKS_ENABLED", "true")
	t.Setenv("CODE_REVIEW_HISTORY_ENABLED", "true")
	t.Setenv("CODE_REVIEW_DISPUTE_REASSESSMENTS_ENABLED", "false")
	t.Setenv("CODE_REVIEW_DISPUTE_MAX_ACTIVE_REASSESSMENTS", "25")
	t.Setenv("CODE_REVIEW_CODEX_REVIEWS_PER_CREDENTIAL", "0")
	t.Setenv("SANDBOX_HEALTH_CHECK_IMAGE", "registry.example.com/health/busybox:1.36.1")
	t.Setenv("PAGERDUTY_OAUTH_CLIENT_ID", "pd-client")
	t.Setenv("PAGERDUTY_OAUTH_CLIENT_SECRET", "pd-secret")
	t.Setenv("PAGERDUTY_INTEGRATION_ENABLED", "false")

	cfg := Load()

	require.Equal(t, 9090, cfg.Port, "Load should read PORT from the environment")
	require.Equal(t, "postgres://custom", cfg.DatabaseURL, "Load should read DATABASE_URL from the environment")
	require.Equal(t, int32(12), cfg.DatabaseMaxConns, "Load should parse DATABASE_MAX_CONNS from the environment")
	require.Equal(t, 5*time.Minute, cfg.DatabaseMaxConnIdleTime, "Load should parse DATABASE_MAX_CONN_IDLE_TIME from the environment")
	require.Equal(t, "debug", cfg.LogLevel, "Load should read LOG_LEVEL from the environment")
	require.Equal(t, "https://api.example.com", cfg.BaseURL, "Load should read BASE_URL from the environment")
	require.Equal(t, "https://app.example.com", cfg.FrontendURL, "Load should read FRONTEND_URL from the environment")
	require.Equal(t, []string{"https://one.example.com", "https://two.example.com"}, cfg.CORSAllowedOrigins, "Load should split CORS origins from the environment")
	require.Equal(t, int64(12345), cfg.GitHubAppID, "Load should parse GITHUB_APP_ID from the environment")
	require.Equal(t, "enforce", cfg.GitHubRateLimitMode, "Load should parse the rollout mode")
	require.Equal(t, []int64{42, 99}, cfg.GitHubRateLimitInstallationAllowlist, "Load should parse the installation allowlist")
	require.Equal(t, int64(100), cfg.GitHubBackgroundQuotaReserve, "Load should parse the opt-in reserve")
	require.Equal(t, 2*time.Minute, cfg.GitHubBackgroundQuotaInterval, "Load should parse periodic background admission")
	require.Equal(t, 90*time.Minute, cfg.PRHealthSweepStaleAfter, "Load should parse the background health sweep stale threshold")
	require.Equal(t, "worker", cfg.Mode, "Load should read MODE from the environment")
	require.Equal(t, 4, cfg.WorkerProcessCount, "Load should parse WORKER_PROCESS_COUNT from the environment")
	require.Equal(t, 7, cfg.WorkerMaxActiveSandboxes, "Load should parse WORKER_MAX_ACTIVE_SANDBOXES from the environment")
	require.Equal(t, 90*time.Minute, cfg.WorkerPreviewDrainTimeout, "Load should parse WORKER_PREVIEW_DRAIN_TIMEOUT from the environment")
	require.Equal(t, 45*time.Minute, cfg.PreviewIdleTimeout, "Load should read PREVIEW_IDLE_TIMEOUT from the environment")
	require.False(t, cfg.PRPreviewSurfacesEnabled, "Load should read PR_PREVIEW_SURFACES_ENABLED from the environment")
	require.Equal(t, []string{"143-code-reviewer", "143-reviewer"}, cfg.CodeReviewAppReviewerLogins, "Load should split CODE_REVIEW_APP_REVIEWER_LOGINS from the environment")
	require.Equal(t, []string{"ai-reviewer", "bot-reviewer"}, cfg.CodeReviewAliasLogins, "Load should split CODE_REVIEW_ALIAS_LOGINS from the environment")
	require.Equal(t, []string{"ai-reviewers", "platform-review"}, cfg.CodeReviewTeamSlugs, "Load should split CODE_REVIEW_TEAM_SLUGS from the environment")
	require.True(t, cfg.CodeReviewAssessmentsEnabled, "Load should read assessment capture flag")
	require.True(t, cfg.CodeReviewRechecksEnabled, "Load should read recheck admission flag")
	require.True(t, cfg.CodeReviewHistoryEnabled, "Load should read the review history rollout flag")
	require.False(t, cfg.CodeReviewDisputeReassessmentsEnabled, "Load should parse the dispute reassessment kill switch")
	require.Equal(t, 25, cfg.CodeReviewDisputeMaxActiveReassessments, "Load should parse the operator-wide active reassessment ceiling")
	require.Equal(t, 0, cfg.CodeReviewCodexReviewsPerCredential, "Load should let operators disable Codex review pacing")
	require.Equal(t, "registry.example.com/health/busybox:1.36.1", cfg.SandboxHealthCheckImage, "Load should read SANDBOX_HEALTH_CHECK_IMAGE from the environment")
	require.Equal(t, "pd-client", cfg.PagerDutyOAuthClientID, "Load should read PAGERDUTY_OAUTH_CLIENT_ID from the environment")
	require.Equal(t, "pd-secret", cfg.PagerDutyOAuthClientSecret, "Load should read PAGERDUTY_OAUTH_CLIENT_SECRET from the environment")
	require.False(t, cfg.PagerDutyIntegrationEnabled, "Load should read PAGERDUTY_INTEGRATION_ENABLED from the environment")
}

//nolint:paralleltest // uses t.Setenv
func TestLoad_PreviewSecretBundleKEKVersion(t *testing.T) {
	t.Setenv("PREVIEW_SECRET_BUNDLE_KEK_VERSION", "preview-secrets-2026-05")

	cfg := Load()

	require.Equal(t, "preview-secrets-2026-05", cfg.PreviewSecretBundleKEKVersion, "Load should read PREVIEW_SECRET_BUNDLE_KEK_VERSION from the environment")
}

//nolint:paralleltest // uses t.Setenv
func TestLoad_PreviewRPCSecrets(t *testing.T) {
	t.Setenv("SESSION_SECRET", "session-secret")
	t.Setenv("PREVIEW_RPC_SECRETS", " new-secret , old-secret ,, ")

	cfg := Load()

	require.Equal(t, []string{"new-secret", "old-secret"}, cfg.PreviewRPCSecrets, "Load should parse PREVIEW_RPC_SECRETS in signing order and drop empty entries")
}

//nolint:paralleltest // uses t.Setenv
func TestLoad_PreviewRPCSecretsFallbackToSessionSecret(t *testing.T) {
	t.Setenv("SESSION_SECRET", "session-secret")
	t.Setenv("PREVIEW_RPC_SECRETS", "")

	cfg := Load()

	require.Equal(t, []string{"session-secret"}, cfg.PreviewRPCSecrets, "Load should fall back to SESSION_SECRET for preview RPC compatibility when PREVIEW_RPC_SECRETS is unset")
}

//nolint:paralleltest // uses t.Setenv
func TestLoad_DerivesStandaloneRedisURL(t *testing.T) {
	t.Setenv("REDIS_URL", "")
	t.Setenv("REDIS_TOPOLOGY", "standalone")
	t.Setenv("REDIS_PRIVATE_IP", "10.0.0.50")
	t.Setenv("REDIS_PASSWORD", "secret")

	cfg := Load()

	require.Equal(t, "redis://:secret@10.0.0.50:6379/0", cfg.RedisURL, "Load should derive the standalone Redis URL from private IP and password")
}

//nolint:paralleltest // uses t.Setenv
func TestLoad_LLMConfig(t *testing.T) {
	t.Setenv("LLM_MODEL", "claude-sonnet-4-5")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	t.Setenv("OPENROUTER_API_KEY", "sk-or-test")

	cfg := Load()
	llmCfg := cfg.LLMConfig()

	require.Equal(t, llm.ModelName("claude-sonnet-4-5"), llmCfg.Model)
	require.Equal(t, "sk-ant-test", llmCfg.AnthropicAPIKey)
	require.Equal(t, "sk-or-test", llmCfg.OpenRouterAPIKey)
	require.Equal(t, "chat", llmCfg.OpenAIAPIType, "OpenAI API type should default to chat")
}

//nolint:paralleltest // uses t.Setenv
func TestLoad_SnapshotS3Config(t *testing.T) {
	t.Setenv("SNAPSHOT_STORAGE_DIR", "/var/lib/143/snapshots")
	t.Setenv("SNAPSHOT_S3_BUCKET", "session-snapshots")
	t.Setenv("SNAPSHOT_S3_PREFIX", "sessions")
	t.Setenv("SNAPSHOT_S3_REGION", "us-west-2")
	t.Setenv("SNAPSHOT_S3_ENDPOINT", "https://r2.example.com")
	t.Setenv("SNAPSHOT_S3_USE_PATH_STYLE", "true")

	cfg := Load()

	require.Equal(t, "/var/lib/143/snapshots", cfg.SnapshotStorageDir, "Load should read SNAPSHOT_STORAGE_DIR from the environment")
	require.Equal(t, "session-snapshots", cfg.SnapshotS3Bucket, "Load should read SNAPSHOT_S3_BUCKET from the environment")
	require.Equal(t, "sessions", cfg.SnapshotS3Prefix, "Load should read SNAPSHOT_S3_PREFIX from the environment")
	require.Equal(t, "us-west-2", cfg.SnapshotS3Region, "Load should read SNAPSHOT_S3_REGION from the environment")
	require.Equal(t, "https://r2.example.com", cfg.SnapshotS3Endpoint, "Load should read SNAPSHOT_S3_ENDPOINT from the environment")
	require.True(t, cfg.SnapshotS3UsePathStyle, "Load should parse SNAPSHOT_S3_USE_PATH_STYLE from the environment")
}

//nolint:paralleltest // uses t.Setenv
func TestPlatformLLMConfig_PropagatesGeminiFields(t *testing.T) {
	t.Setenv("PLATFORM_LLM_MODEL", "gpt-5.4-nano")
	t.Setenv("GEMINI_API_KEY", "AIza-test-key")
	t.Setenv("GEMINI_BASE_URL", "https://gemini.example.com")

	cfg := Load()
	platform := cfg.PlatformLLMConfig()

	require.Equal(t, llm.ModelName("gpt-5.4-nano"), platform.Model, "platform model should come from PLATFORM_LLM_MODEL")
	require.Equal(t, "AIza-test-key", platform.GeminiAPIKey, "platform config must propagate GEMINI_API_KEY")
	require.Equal(t, "https://gemini.example.com", platform.GeminiBaseURL, "platform config must propagate GEMINI_BASE_URL")
}

//nolint:paralleltest // uses t.Setenv
func TestLogStatus_AllConfigured(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test")
	t.Setenv("GITHUB_OAUTH_CLIENT_ID", "gh-id")
	t.Setenv("GITHUB_OAUTH_CLIENT_SECRET", "gh-secret")
	t.Setenv("GOOGLE_OAUTH_CLIENT_ID", "go-id")
	t.Setenv("GOOGLE_OAUTH_CLIENT_SECRET", "go-secret")
	t.Setenv("GITHUB_APP_ID", "123")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "key")
	t.Setenv("ENCRYPTION_MASTER_KEY", "master-key")
	t.Setenv("LLM_MODEL", "claude-sonnet-4-5")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	t.Setenv("GEMINI_API_KEY", "AIza-test")
	t.Setenv("SESSION_SECRET", "secret")

	cfg := Load()
	// LogStatus should not panic.
	require.NotPanics(t, func() {
		cfg.LogStatus(zerolog.Nop())
	})
}

//nolint:paralleltest // uses t.Setenv
func TestLogStatus_IncludesGeminiProvider(t *testing.T) {
	t.Setenv("LLM_MODEL", "gemini-2.5-pro")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "AIza-test-key")
	t.Setenv("SESSION_SECRET", "test-secret")

	cfg := Load()
	var buf bytes.Buffer
	logger := zerolog.New(&buf)
	cfg.LogStatus(logger)

	require.Contains(t, buf.String(), "gemini", "LogStatus should mention the gemini provider")
}

//nolint:paralleltest // uses t.Setenv
func TestLogStatus_NothingConfigured(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("GITHUB_OAUTH_CLIENT_ID", "")
	t.Setenv("GITHUB_OAUTH_CLIENT_SECRET", "")
	t.Setenv("GOOGLE_OAUTH_CLIENT_ID", "")
	t.Setenv("GOOGLE_OAUTH_CLIENT_SECRET", "")
	t.Setenv("GITHUB_APP_ID", "0")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "")
	t.Setenv("ENCRYPTION_MASTER_KEY", "")
	t.Setenv("LLM_MODEL", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("SESSION_SECRET", "")

	cfg := Load()
	require.NotPanics(t, func() {
		cfg.LogStatus(zerolog.Nop())
	})
}

//nolint:paralleltest // uses t.Setenv
func TestLogStatus_LLMModelWithoutProviders(t *testing.T) {
	t.Setenv("LLM_MODEL", "claude-sonnet-4-5")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("SESSION_SECRET", "test-secret")

	cfg := Load()
	require.NotPanics(t, func() {
		cfg.LogStatus(zerolog.Nop())
	})
}

//nolint:paralleltest // uses t.Setenv
func TestSafeLLMEnv_MasksAPIKeys(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-api3-abcdef1234567890")
	t.Setenv("OPENAI_API_KEY", "sk-proj-abcdefgh1234")
	t.Setenv("OPENROUTER_API_KEY", "sk-or-v1-abcdefgh5678")
	t.Setenv("GEMINI_API_KEY", "AIzaSy-abcdefgh1234")

	cfg := Load()
	safe := cfg.SafeLLMEnv()

	require.Len(t, safe, 4, "should include all four providers")
	require.Equal(t, "sk-a••••7890", safe["anthropic"])
	require.Equal(t, "sk-p••••1234", safe["openai"])
	require.Equal(t, "sk-o••••5678", safe["openrouter"])
	require.Equal(t, "AIza••••1234", safe["gemini"])
}

//nolint:paralleltest // uses t.Setenv
func TestSafeLLMEnv_Empty(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")

	cfg := Load()
	safe := cfg.SafeLLMEnv()

	require.Empty(t, safe, "should return empty map when no keys configured")
}

//nolint:paralleltest // uses t.Setenv
func TestSafeLLMEnv_PartialKeys(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-api3-abcdef1234567890")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")

	cfg := Load()
	safe := cfg.SafeLLMEnv()

	require.Len(t, safe, 1, "should only include configured providers")
	require.Contains(t, safe, "anthropic")
	require.NotContains(t, safe, "openai")
	require.NotContains(t, safe, "openrouter")
}

func TestValidateSecrets_DevelopmentAllowsMissing(t *testing.T) {
	t.Parallel()

	cfg := &Config{Env: "development", PRHealthSweepStaleAfter: 10 * time.Minute}
	require.NoError(t, cfg.ValidateSecrets(), "development env should allow missing secrets")
}

func TestValidateSecrets_GitHubRateLimitConfiguration(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		mode      string
		allowlist []int64
		expectErr bool
	}{
		{name: "zero value uses observe default", mode: ""},
		{name: "off is valid", mode: "off"},
		{name: "observe is valid", mode: "observe"},
		{name: "enforce with positive allowlist is valid", mode: "enforce", allowlist: []int64{42}},
		{name: "unknown mode is rejected", mode: "enabled", expectErr: true},
		{name: "nonpositive installation is rejected", mode: "observe", allowlist: []int64{0}, expectErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := (&Config{Env: "development", GitHubRateLimitMode: tt.mode, GitHubRateLimitInstallationAllowlist: tt.allowlist, PRHealthSweepStaleAfter: 10 * time.Minute}).ValidateSecrets()
			if tt.expectErr {
				require.Error(t, err, "invalid GitHub rate-limit configuration should fail startup validation")
				return
			}
			require.NoError(t, err, "valid GitHub rate-limit configuration should pass startup validation")
		})
	}
}

func TestValidateSecrets_ProductionMissingSessionSecret(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		PRHealthSweepStaleAfter: 10 * time.Minute,
		Env:                     "production",
		SessionSecret:           "",
		EncryptionMasterKey:     strings.Repeat("k", 32),
	}
	err := cfg.ValidateSecrets()
	require.Error(t, err, "missing SessionSecret in production should error")
	require.Contains(t, err.Error(), "SESSION_SECRET")
}

func TestValidateSecrets_ProductionWeakSessionSecret(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		PRHealthSweepStaleAfter: 10 * time.Minute,
		Env:                     "production",
		SessionSecret:           "changeme",
		EncryptionMasterKey:     strings.Repeat("k", 32),
	}
	err := cfg.ValidateSecrets()
	require.Error(t, err, "weak SessionSecret in production should error")
	require.Contains(t, err.Error(), "SESSION_SECRET")
}

func TestValidateSecrets_ProductionShortSessionSecret(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		PRHealthSweepStaleAfter: 10 * time.Minute,
		Env:                     "production",
		SessionSecret:           "short",
		EncryptionMasterKey:     strings.Repeat("k", 32),
	}
	err := cfg.ValidateSecrets()
	require.Error(t, err, "short SessionSecret in production should error")
	require.Contains(t, err.Error(), "SESSION_SECRET")
}

func TestSentryEnvironmentOrDefault(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		cfg      Config
		expected string
	}{
		{
			name:     "returns explicit sentry environment when configured",
			cfg:      Config{Env: "production", SentryEnvironment: "staging"},
			expected: "staging",
		},
		{
			name:     "falls back to app environment when sentry environment is empty",
			cfg:      Config{Env: "production"},
			expected: "production",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.expected, tt.cfg.SentryEnvironmentOrDefault(), "SentryEnvironmentOrDefault should return the expected environment")
		})
	}
}

func TestValidateSecrets_ProductionMissingEncryptionKey(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		PRHealthSweepStaleAfter: 10 * time.Minute,
		Env:                     "production",
		SessionSecret:           strings.Repeat("s", 32),
		EncryptionMasterKey:     "",
		CSRFSigningKey:          strings.Repeat("c", 32),
	}
	err := cfg.ValidateSecrets()
	require.Error(t, err, "missing EncryptionMasterKey in production should error")
	require.Contains(t, err.Error(), "ENCRYPTION_MASTER_KEY")
}

func TestValidateSecrets_ProductionShortEncryptionKey(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		PRHealthSweepStaleAfter: 10 * time.Minute,
		Env:                     "production",
		SessionSecret:           strings.Repeat("s", 32),
		EncryptionMasterKey:     "short",
		CSRFSigningKey:          strings.Repeat("c", 32),
	}
	err := cfg.ValidateSecrets()
	require.Error(t, err, "short EncryptionMasterKey in production should error")
	require.Contains(t, err.Error(), "ENCRYPTION_MASTER_KEY")
}

func TestValidateSecrets_ProductionAllValid(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		PRHealthSweepStaleAfter: 10 * time.Minute,
		Env:                     "production",
		Mode:                    "all",
		WorkerPrivateIP:         "192.0.2.1",
		SessionSecret:           strings.Repeat("s", 32),
		EncryptionMasterKey:     strings.Repeat("k", 32),
		CSRFSigningKey:          strings.Repeat("c", 32),
		GitHubWebhookSecret:     "github-webhook-secret",
		SandboxAuthSocketDir:    "/var/run/143/sandbox-auth",
	}
	require.NoError(t, cfg.ValidateSecrets(), "valid production config should not error")
}

func TestValidateSecrets_ProductionWorkerRequiresSandboxAuthSocket(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		mode string
	}{
		{name: "combined mode", mode: "all"},
		{name: "worker mode", mode: "worker"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &Config{
				PRHealthSweepStaleAfter: 10 * time.Minute,
				Env:                     "production",
				Mode:                    tt.mode,
				WorkerPrivateIP:         "192.0.2.1",
				SessionSecret:           strings.Repeat("s", 32),
				EncryptionMasterKey:     strings.Repeat("k", 32),
				CSRFSigningKey:          strings.Repeat("c", 32),
				GitHubWebhookSecret:     "github-webhook-secret",
			}

			err := cfg.ValidateSecrets()
			require.Error(t, err, "production workers should fail closed without the sandbox auth socket")
			require.Contains(t, err.Error(), "SANDBOX_AUTH_SOCKET_DIR", "validation should identify the missing credential socket")
		})
	}
}

func TestValidateSecrets_NegativeRetentionDays(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		PRHealthSweepStaleAfter:  10 * time.Minute,
		Env:                      "development",
		DataRetentionWebhookDays: -1,
	}
	err := cfg.ValidateSecrets()
	require.Error(t, err, "negative retention days should error")
	require.Contains(t, err.Error(), "DATA_RETENTION")
}

func TestValidateSecrets_ProductionMissingCSRFKey(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		PRHealthSweepStaleAfter: 10 * time.Minute,
		Env:                     "production",
		SessionSecret:           strings.Repeat("s", 32),
		EncryptionMasterKey:     strings.Repeat("k", 32),
		CSRFSigningKey:          "",
	}
	err := cfg.ValidateSecrets()
	require.Error(t, err, "missing CSRF_SIGNING_KEY in production should error")
	require.Contains(t, err.Error(), "CSRF_SIGNING_KEY")
}

func TestValidateSecrets_ProductionMissingGitHubWebhookSecret(t *testing.T) {
	t.Parallel()

	cfg := &Config{
		PRHealthSweepStaleAfter: 10 * time.Minute,
		Env:                     "production",
		SessionSecret:           strings.Repeat("s", 32),
		EncryptionMasterKey:     strings.Repeat("k", 32),
		CSRFSigningKey:          strings.Repeat("c", 32),
	}
	err := cfg.ValidateSecrets()
	require.Error(t, err, "missing GITHUB_WEBHOOK_SECRET in production should error")
	require.Contains(t, err.Error(), "GITHUB_WEBHOOK_SECRET")
}

func TestGitHubAppEnabled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cfg  Config
		want bool
	}{
		{
			name: "fully configured",
			cfg:  Config{GitHubAppID: 123, GitHubAppPrivateKey: "key"},
			want: true,
		},
		{
			name: "missing app id",
			cfg:  Config{GitHubAppPrivateKey: "key"},
			want: false,
		},
		{
			name: "missing private key",
			cfg:  Config{GitHubAppID: 123},
			want: false,
		},
		{
			name: "demo mode disables even with credentials",
			cfg:  Config{GitHubAppID: 123, GitHubAppPrivateKey: "key", DemoMode: true},
			want: false,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, tc.cfg.GitHubAppEnabled())
		})
	}
}

func TestLogStatus_DemoModeWarns(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := zerolog.New(&buf)

	cfg := &Config{
		SessionSecret:  "s",
		CSRFSigningKey: "c",
		DemoMode:       true,
	}
	cfg.LogStatus(logger)

	require.Contains(t, buf.String(), "DEMO_MODE is enabled", "LogStatus should warn when DemoMode is set")
}

func TestLogStatus_DemoCredentialOverrideWarns(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		cfg      Config
		wantWarn bool
	}{
		{
			name: "default credentials do not warn",
			cfg: Config{
				SessionSecret:  "s",
				CSRFSigningKey: "c",
				DemoMode:       true,
				DemoEmail:      defaultDemoEmail,
				DemoPassword:   defaultDemoPassword,
			},
			wantWarn: false,
		},
		{
			name: "overridden email warns",
			cfg: Config{
				SessionSecret:  "s",
				CSRFSigningKey: "c",
				DemoMode:       true,
				DemoEmail:      "other@143.dev",
				DemoPassword:   defaultDemoPassword,
			},
			wantWarn: true,
		},
		{
			name: "overridden password warns",
			cfg: Config{
				SessionSecret:  "s",
				CSRFSigningKey: "c",
				DemoMode:       true,
				DemoEmail:      defaultDemoEmail,
				DemoPassword:   "different",
			},
			wantWarn: true,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			tc.cfg.LogStatus(zerolog.New(&buf))

			if tc.wantWarn {
				require.Contains(t, buf.String(), "DEMO_EMAIL or DEMO_PASSWORD overridden", "LogStatus should warn about mismatched seeded credentials")
			} else {
				require.NotContains(t, buf.String(), "DEMO_EMAIL or DEMO_PASSWORD overridden", "LogStatus should not warn when seeded credentials match defaults")
			}
		})
	}
}

// TestLogStatus_DemoSuppressesGitHubApp covers the boot-time warning emitted
// when DemoMode is on but GitHub App credentials are also configured — the
// integration is silently suppressed, so we log once at startup so the cause
// is easy to find in logs.
func TestLogStatus_DemoSuppressesGitHubApp(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		cfg      Config
		wantWarn bool
	}{
		{
			name: "demo on + github app creds warns",
			cfg: Config{
				SessionSecret:       "s",
				CSRFSigningKey:      "c",
				DemoMode:            true,
				GitHubAppID:         123,
				GitHubAppPrivateKey: "key",
			},
			wantWarn: true,
		},
		{
			name: "demo on + no github app creds does not warn",
			cfg: Config{
				SessionSecret:  "s",
				CSRFSigningKey: "c",
				DemoMode:       true,
			},
			wantWarn: false,
		},
		{
			name: "demo off + github app creds does not warn",
			cfg: Config{
				SessionSecret:       "s",
				CSRFSigningKey:      "c",
				GitHubAppID:         123,
				GitHubAppPrivateKey: "key",
			},
			wantWarn: false,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			tc.cfg.LogStatus(zerolog.New(&buf))

			if tc.wantWarn {
				require.Contains(t, buf.String(), "DEMO_MODE suppresses the configured GitHub App")
			} else {
				require.NotContains(t, buf.String(), "DEMO_MODE suppresses the configured GitHub App")
			}
		})
	}
}

func TestLogStatus_PreviewOriginTemplateLocalhostInProduction(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		cfg      Config
		wantWarn bool
	}{
		{
			name: "production + localhost template warns",
			cfg: Config{
				Env:                   "production",
				SessionSecret:         "s",
				CSRFSigningKey:        "c",
				PreviewOriginTemplate: "http://{id}.preview.localhost:9090",
			},
			wantWarn: true,
		},
		{
			name: "production + custom localhost variant warns",
			cfg: Config{
				Env:                   "production",
				SessionSecret:         "s",
				CSRFSigningKey:        "c",
				PreviewOriginTemplate: "http://localhost:8080/{id}",
			},
			wantWarn: true,
		},
		{
			name: "production + real host does not warn",
			cfg: Config{
				Env:                   "production",
				SessionSecret:         "s",
				CSRFSigningKey:        "c",
				PreviewOriginTemplate: "https://{id}.preview.example.com",
			},
			wantWarn: false,
		},
		{
			name: "production + host containing 'localhost' as substring does not warn",
			cfg: Config{
				Env:                   "production",
				SessionSecret:         "s",
				CSRFSigningKey:        "c",
				PreviewOriginTemplate: "https://{id}.preview.localhost.example.com",
			},
			wantWarn: false,
		},
		{
			name: "production + loopback IP warns",
			cfg: Config{
				Env:                   "production",
				SessionSecret:         "s",
				CSRFSigningKey:        "c",
				PreviewOriginTemplate: "http://127.0.0.1:9090/{id}",
			},
			wantWarn: true,
		},
		{
			name: "development + localhost does not warn",
			cfg: Config{
				Env:                   "development",
				SessionSecret:         "s",
				CSRFSigningKey:        "c",
				PreviewOriginTemplate: "http://{id}.preview.localhost:9090",
			},
			wantWarn: false,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			tc.cfg.LogStatus(zerolog.New(&buf))

			if tc.wantWarn {
				require.Contains(t, buf.String(), "PREVIEW_ORIGIN_TEMPLATE points at localhost")
			} else {
				require.NotContains(t, buf.String(), "PREVIEW_ORIGIN_TEMPLATE points at localhost")
			}
		})
	}
}

func TestPreviewOriginHostIsLocal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		template string
		want     bool
	}{
		{name: "localhost host", template: "http://localhost:9090/{id}", want: true},
		{name: "wildcard localhost subdomain", template: "http://{id}.preview.localhost:9090", want: true},
		{name: "loopback IPv4", template: "http://127.0.0.1:9090/{id}", want: true},
		{name: "loopback IPv6", template: "http://[::1]:9090/{id}", want: true},
		{name: "real host", template: "https://{id}.preview.example.com", want: false},
		{name: "substring localhost in real host", template: "https://{id}.localhost.example.com", want: false},
		// url.Parse error branch: stray percent escape
		{name: "malformed percent escape", template: "http://%zz", want: false},
		// u.Host == "" branch: no authority component
		{name: "relative path without scheme", template: "relative/path", want: false},
		{name: "scheme only", template: "http:", want: false},
		// u.Hostname() == "" branch: authority with port but empty host
		{name: "empty host with port", template: "http://:8080/{id}", want: false},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, previewOriginHostIsLocal(tc.template))
		})
	}
}

func TestValidateSecretsWorkerSandboxIdentity(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, mode, ip string
		wantError      bool
	}{
		{"worker missing identity", "worker", "", true},
		{"combined missing identity", "all", "", true},
		{"worker hostname is invalid", "worker", "container-name", true},
		{"combined invalid IP", "all", "999.0.0.1", true},
		{"unspecified is not physical identity", "all", "0.0.0.0", true},
		{"loopback is not unique across machines", "worker", "127.0.0.1", true},
		{"multicast is not physical identity", "all", "ff02::1", true},
		{"API missing identity is unaffected", "api", "", false},
		{"API invalid identity is unaffected", "api", "hostname", false},
		{"worker provisioned identity", "worker", "192.0.2.1", false},
		{"combined provisioned IPv6", "all", "2001:db8::1", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := (&Config{Env: "development", Mode: tt.mode, WorkerPrivateIP: tt.ip, PRHealthSweepStaleAfter: 10 * time.Minute}).ValidateSecrets()
			if tt.wantError {
				require.ErrorContains(t, err, "WORKER_PRIVATE_IP must be a stable, unique Docker host IP", "startup must stop with an actionable identity requirement")
				require.ErrorContains(t, err, ".env or .env.local", "startup message must identify how to configure the worker")
			} else {
				require.NoError(t, err, "valid worker identity or API-only mode must start normally")
			}
		})
	}
}

func TestLoadPRSizeLimitOverrideActivation(t *testing.T) {
	// Environment variables are process-wide, so these cases run sequentially.
	tests := []struct {
		name    string
		value   string
		enabled bool
	}{
		{name: "unset during rolling deploy"},
		{name: "explicitly suspended", value: "false"},
		{name: "enabled after fleet verification", value: "true", enabled: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CODE_REVIEW_PR_SIZE_LIMIT_OVERRIDES_ENABLED", tt.value)
			cfg := Load()
			require.Equal(t, tt.enabled, cfg.CodeReviewPRSizeLimitOverridesEnabled, "saved PR size limit overrides must require explicit activation")
		})
	}
}
