package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/assembledhq/143/internal/llm"
	"github.com/caarlos0/env/v11"
	"github.com/joho/godotenv"
	"github.com/rs/zerolog"
)

// Default demo credentials. Must stay in sync with the envDefault tags on
// Config.DemoEmail / Config.DemoPassword and with the seeded admin row in
// .143/seed/10_identity.sql, where the password is stored as a bcrypt hash.
// Overriding DemoPassword via env without regenerating the seed hash results
// in a login-page banner that advertises credentials that won't actually sign
// in, so LogStatus warns about this at boot.
const (
	defaultDemoEmail    = "preview-admin@143.dev"
	defaultDemoPassword = "preview"
)

type Config struct {
	// Environment
	Env string `env:"ENV" envDefault:"development"`

	// Core
	DatabaseURL             string        `env:"DATABASE_URL"                envDefault:"postgres://onefortythree:dev@localhost:5432/onefortythree?sslmode=disable"`
	DatabaseMaxConns        int32         `env:"DATABASE_MAX_CONNS"          envDefault:"0"`
	DatabaseMaxConnIdleTime time.Duration `env:"DATABASE_MAX_CONN_IDLE_TIME" envDefault:"0"`
	Port                    int           `env:"PORT"                  envDefault:"8080"`
	LogLevel                string        `env:"LOG_LEVEL"             envDefault:"info"`
	SessionSecret           string        `env:"SESSION_SECRET"` // #nosec G117 -- env config field
	PreviewRPCSecrets       []string      `env:"PREVIEW_RPC_SECRETS"   envSeparator:","`
	NodeID                  string        `env:"NODE_ID"`
	// WorkerPrivateIP identifies the provisioned physical Docker host across
	// worker generations. It must be stable and unique per machine.
	WorkerPrivateIP    string   `env:"WORKER_PRIVATE_IP"`
	NodeRegion         string   `env:"NODE_REGION"`
	BaseURL            string   `env:"BASE_URL"              envDefault:"http://localhost:8080"`
	FrontendURL        string   `env:"FRONTEND_URL"`
	CORSAllowedOrigins []string `env:"CORS_ALLOWED_ORIGINS"  envSeparator:","`
	Mode               string   `env:"MODE"                  envDefault:"all"`
	// DemoMode tells the server it is running a dogfood preview with seeded
	// data and no real GitHub App. Enables a credential banner on the login
	// page and short-circuits GitHub client construction.
	DemoMode bool `env:"DEMO_MODE" envDefault:"false"`
	// DemoEmail / DemoPassword are the credentials rendered in the login-page
	// banner when DemoMode is on. Defaults must match the seeded admin in
	// .143/seed/10_identity.sql and the constants above.
	DemoEmail    string `env:"DEMO_EMAIL"    envDefault:"preview-admin@143.dev"`
	DemoPassword string `env:"DEMO_PASSWORD" envDefault:"preview"`
	// CLIDistDir is the directory holding the cross-compiled 143-tools
	// binaries plus checksums.txt, baked into the server image by the
	// Dockerfile cli stage. The /install.sh and /download/143-tools/*
	// routes serve from here; they 404 when the directory is absent
	// (e.g. `go run` in local dev without `make build-cli`).
	CLIDistDir string `env:"CLI_DIST_DIR" envDefault:"/opt/143/cli"`
	// CLIMinSupportedVersion, when set to an orderable version (dotted
	// numerics, e.g. "1.4.0"), causes authenticated requests from a CLI
	// advertising an older `User-Agent: 143-tools/<version>` to fail with
	// 426 CLI_UPDATE_REQUIRED so breaking API changes have a clean failure
	// mode. Empty (the default) disables enforcement; non-orderable CLI
	// versions (git SHAs, "dev") are never blocked.
	CLIMinSupportedVersion string `env:"CLI_MIN_SUPPORTED_VERSION"`
	// WorkerProcessCount controls how many worker loops run inside a single
	// server process when MODE is "worker" or "all". Increase this on larger
	// hosts to process more jobs/sandboxes in parallel.
	WorkerProcessCount int `env:"WORKER_PROCESS_COUNT" envDefault:"2"`
	// WorkerMaxActiveSandboxes controls the live container admission cap for
	// this worker node. 0 derives from the final WorkerProcessCount; values >0
	// are explicit per-node caps.
	WorkerMaxActiveSandboxes int `env:"WORKER_MAX_ACTIVE_SANDBOXES" envDefault:"0"`
	// SessionExecutorImage is the server image used for executor containers.
	// Production worker compose defaults this to the same 143-server tag as
	// the worker so executor code and worker dispatcher code roll together.
	SessionExecutorImage string `env:"SESSION_EXECUTOR_IMAGE"`
	// SessionExecutorDockerNetwork optionally attaches executor containers to
	// the same Docker network as worker-side dependencies such as chrome.
	SessionExecutorDockerNetwork string `env:"SESSION_EXECUTOR_DOCKER_NETWORK"`
	// SessionExecutorExtraBinds adds host bind mounts to durable session
	// executor containers. Single-node deployments use this to share local
	// snapshot/upload storage with executor containers; multi-node production
	// deployments should prefer S3-compatible storage.
	SessionExecutorExtraBinds []string `env:"SESSION_EXECUTOR_EXTRA_BINDS" envSeparator:","`
	// SessionExecutorStopTimeout is the Docker stop timeout for executor
	// containers. Routine deploys should not stop active executors, but this
	// keeps maintenance/emergency stops aligned with runtime policy.
	SessionExecutorStopTimeout time.Duration `env:"SESSION_EXECUTOR_STOP_TIMEOUT" envDefault:"2h"`
	// SessionExecutorGCInterval schedules host-local cleanup of old, stopped
	// executor containers with matching terminal database ownership. Zero disables
	// cleanup. Images, volumes, and worker generations are always preserved.
	SessionExecutorGCInterval  time.Duration `env:"SESSION_EXECUTOR_GC_INTERVAL" envDefault:"5m"`
	SessionExecutorRetention   time.Duration `env:"SESSION_EXECUTOR_RETENTION" envDefault:"24h"`
	SessionExecutorGCBatchSize int           `env:"SESSION_EXECUTOR_GC_BATCH_SIZE" envDefault:"100"`
	SessionExecutorGCTimeout   time.Duration `env:"SESSION_EXECUTOR_GC_TIMEOUT" envDefault:"30s"`
	// SessionExecutorGCListTimeout bounds the Docker inventory listing that
	// precedes each pass. It is separate from SessionExecutorGCTimeout because
	// listing cost grows with the stopped-container backlog the collector exists
	// to drain; sharing one deadline let a large backlog stop collection entirely.
	SessionExecutorGCListTimeout time.Duration `env:"SESSION_EXECUTOR_GC_LIST_TIMEOUT" envDefault:"2m"`
	// WorkerDrainTimeout is how long graceful shutdown waits for in-flight
	// worker jobs to finish before cancelling the worker context. Coding
	// turns routinely run 5–15 minutes (per-org cap is even higher), so a
	// short window cuts them off mid-execution and produces orphaned thread
	// rows when partial DB state lands.
	//
	// Outer caps (must be ≥ this value):
	//   - docker-compose.worker.yml stop_grace_period (3h) — binding
	//     SIGKILL deadline once Docker issues `docker stop`; this is the
	//     real ceiling on a deploy.
	//   - deploy/scripts/deploy.sh drain_worker_service polls for up to
	//     WORKER_DEPLOY_DRAIN_TIMEOUT_SECONDS seconds (default 14400s)
	//     waiting for the SIGTERM'd container to exit, but `--force-recreate`
	//     afterwards hits stop_grace_period anyway, so the polling ceiling
	//     must cover both job drain and preview drain.
	WorkerDrainTimeout time.Duration `env:"WORKER_DRAIN_TIMEOUT" envDefault:"45m"`
	// WorkerPreviewDrainTimeout is how long a draining worker keeps its HTTP
	// listener and preview proxy alive after worker jobs have drained so
	// existing previews survive routine worker deploys. During this window the
	// node is marked draining, so new preview cold starts avoid it, but
	// already-owned preview traffic remains routable.
	WorkerPreviewDrainTimeout time.Duration `env:"WORKER_PREVIEW_DRAIN_TIMEOUT" envDefault:"2h"`

	// GitHub OAuth
	GitHubOAuthClientID     string `env:"GITHUB_OAUTH_CLIENT_ID"`
	GitHubOAuthClientSecret string `env:"GITHUB_OAUTH_CLIENT_SECRET"`
	GitHubOAuthRedirectURI  string `env:"GITHUB_OAUTH_REDIRECT_URI"`

	// Google OAuth
	GoogleOAuthClientID     string `env:"GOOGLE_OAUTH_CLIENT_ID"`
	GoogleOAuthClientSecret string `env:"GOOGLE_OAUTH_CLIENT_SECRET"`

	// Linear OAuth
	LinearOAuthClientID     string `env:"LINEAR_OAUTH_CLIENT_ID"`
	LinearOAuthClientSecret string `env:"LINEAR_OAUTH_CLIENT_SECRET"`

	// LinearWebhookSigningSecret is the per-OAuth-app HMAC secret Linear
	// shows once in the OAuth application dashboard. The same secret signs
	// every webhook delivery from every workspace the app is installed in —
	// it is a property of the OAuth app, not of the install. In the SaaS /
	// multi-tenant deployment this lives here next to the OAuth client
	// credentials. Self-hosted deployments may instead store a per-org
	// override in LinearConfig.WebhookSecret; verifyProviderSignature falls
	// back to this global secret when the per-org override is empty so both
	// deployment shapes work simultaneously.
	LinearWebhookSigningSecret string `env:"LINEAR_WEBHOOK_SIGNING_SECRET"`

	// LinearAgentEnabled is a process-wide kill switch for the Linear agent
	// feature (issue assignment / @-mention triggers a 143 session). When
	// false, the dispatcher records the webhook delivery for audit and
	// returns 200 immediately without doing any work — even if individual
	// orgs have opted in via org_settings.linear_agent.enabled. Lets us
	// disable the inbound path globally during incidents without poking
	// every org's settings. Defaults to false so phase-1 ships dark.
	LinearAgentEnabled bool `env:"LINEAR_AGENT_ENABLED" envDefault:"false"`

	// AgentPRPublicationEnabled gates agent-initiated publication execution.
	// Defaults on after the staged rollout; operators can still stop execution
	// without mutating stored organization or personal policy.
	AgentPRPublicationEnabled bool `env:"AGENT_PR_PUBLICATION_ENABLED" envDefault:"true"`
	// AgentPRPromptEnabled independently gates the model instruction that
	// advertises agent-initiated publication.
	AgentPRPromptEnabled bool `env:"AGENT_PR_PROMPT_ENABLED" envDefault:"true"`
	// PrePRReviewEnabled gates execution of the pre-publication review cycle.
	PrePRReviewEnabled bool `env:"PRE_PR_REVIEW_ENABLED" envDefault:"true"`
	// SessionActivityCapsulesEnabled is the rendering-only emergency rollback
	// switch. Phase recording remains enabled when this is false.
	SessionActivityCapsulesEnabled bool `env:"SESSION_ACTIVITY_CAPSULES_ENABLED" envDefault:"true"`
	// SessionActivityCapsulesActor and Reason make emergency flag changes
	// attributable in the structured operational audit log without carrying
	// transcript content.
	SessionActivityCapsulesActor  string `env:"SESSION_ACTIVITY_CAPSULES_ACTOR" envDefault:"deployment"`
	SessionActivityCapsulesReason string `env:"SESSION_ACTIVITY_CAPSULES_REASON" envDefault:"process configuration"`

	// Sentry OAuth
	SentryOAuthClientID     string `env:"SENTRY_OAUTH_CLIENT_ID"`
	SentryOAuthClientSecret string `env:"SENTRY_OAUTH_CLIENT_SECRET"`
	SentryDSN               string `env:"SENTRY_DSN"`
	SentryEnvironment       string `env:"SENTRY_ENVIRONMENT"`

	// Slack OAuth
	SlackOAuthClientID     string `env:"SLACK_OAUTH_CLIENT_ID"`
	SlackOAuthClientSecret string `env:"SLACK_OAUTH_CLIENT_SECRET"`
	SlackSigningSecret     string `env:"SLACK_SIGNING_SECRET"`
	SlackSummaryModel      string `env:"SLACK_SUMMARY_MODEL" envDefault:"gpt-5.4-nano"`

	// PagerDuty OAuth / incident integration
	PagerDutyOAuthClientID      string `env:"PAGERDUTY_OAUTH_CLIENT_ID"`
	PagerDutyOAuthClientSecret  string `env:"PAGERDUTY_OAUTH_CLIENT_SECRET"`
	PagerDutyIntegrationEnabled bool   `env:"PAGERDUTY_INTEGRATION_ENABLED" envDefault:"true"`

	// GitHub App
	GitHubAppID                             int64    `env:"GITHUB_APP_ID"`
	GitHubAppClientID                       string   `env:"GITHUB_APP_CLIENT_ID"`
	GitHubAppClientSecret                   string   `env:"GITHUB_APP_CLIENT_SECRET"`
	GitHubAppPrivateKey                     string   `env:"GITHUB_APP_PRIVATE_KEY"`
	GitHubWebhookSecret                     string   `env:"GITHUB_WEBHOOK_SECRET"`
	GitHubAppSlug                           string   `env:"GITHUB_APP_SLUG"`
	GitHubRateLimitMode                     string   `env:"GITHUB_RATE_LIMIT_MODE" envDefault:"observe"`
	GitHubRateLimitInstallationAllowlist    []int64  `env:"GITHUB_RATE_LIMIT_INSTALLATION_ALLOWLIST" envSeparator:","`
	CodeReviewAppReviewerLogins             []string `env:"CODE_REVIEW_APP_REVIEWER_LOGINS" envSeparator:","`
	CodeReviewAliasLogins                   []string `env:"CODE_REVIEW_ALIAS_LOGINS"        envSeparator:","`
	CodeReviewTeamSlugs                     []string `env:"CODE_REVIEW_TEAM_SLUGS"          envSeparator:","`
	CodeReviewAssessmentsEnabled            bool     `env:"CODE_REVIEW_ASSESSMENTS_ENABLED" envDefault:"false"`
	CodeReviewRechecksEnabled               bool     `env:"CODE_REVIEW_RECHECKS_ENABLED" envDefault:"false"`
	CodeReviewHistoryEnabled                bool     `env:"CODE_REVIEW_HISTORY_ENABLED" envDefault:"false"`
	CodeReviewDisputeReassessmentsEnabled   bool     `env:"CODE_REVIEW_DISPUTE_REASSESSMENTS_ENABLED" envDefault:"true"`
	CodeReviewDisputeMaxActiveReassessments int      `env:"CODE_REVIEW_DISPUTE_MAX_ACTIVE_REASSESSMENTS" envDefault:"1000"`
	// CodeReviewCodexReviewsPerCredential caps an org's in-flight reviews at
	// this many per healthy org-scope OpenAI subscription while its review
	// roster runs Codex. Zero disables the pacing. The count includes reviews
	// still preparing their workspace, so it runs ahead of the Codex streams
	// actually open on each subscription; 9 keeps bursts below the
	// per-subscription load where upstream 429s have been observed without
	// queueing ordinary peaks.
	CodeReviewCodexReviewsPerCredential int `env:"CODE_REVIEW_CODEX_REVIEWS_PER_CREDENTIAL" envDefault:"9"`

	GitHubBackgroundQuotaReserve  int64         `env:"GITHUB_BACKGROUND_QUOTA_RESERVE" envDefault:"0"`
	GitHubBackgroundQuotaInterval time.Duration `env:"GITHUB_BACKGROUND_QUOTA_INTERVAL" envDefault:"1m"`
	// How old an open pull request's GitHub snapshot must be before the
	// background health sweep re-reads it. Raising it saves GitHub core quota
	// but delays recovery from dropped webhooks. Interactive reads and
	// automatic repair keep their own freshness budgets.
	PRHealthSweepStaleAfter time.Duration `env:"PR_HEALTH_SWEEP_STALE_AFTER" envDefault:"10m"`

	// Rolling 24h ceilings on dispute intake from untrusted GitHub authors.
	// Tunable because they are the only brake on third-party LLM and GitHub
	// spend on public repositories.
	CodeReviewDisputeUntrustedIntakePerLogin       int `env:"CODE_REVIEW_DISPUTE_UNTRUSTED_INTAKE_PER_LOGIN"        envDefault:"5"`
	CodeReviewDisputeUntrustedIntakePerPullRequest int `env:"CODE_REVIEW_DISPUTE_UNTRUSTED_INTAKE_PER_PULL_REQUEST" envDefault:"20"`
	// Enable only after all agent workers have the preparation job handler.
	CodeReviewWorkspacePreparationEnabled bool `env:"CODE_REVIEW_WORKSPACE_PREPARATION_ENABLED" envDefault:"false"`

	// CSRF
	CSRFSigningKey string `env:"CSRF_SIGNING_KEY"`

	// Encryption
	EncryptionMasterKey           string `env:"ENCRYPTION_MASTER_KEY"`
	PreviewSecretBundleKEK        string `env:"PREVIEW_SECRET_BUNDLE_KEK"`
	PreviewSecretBundleKEKVersion string `env:"PREVIEW_SECRET_BUNDLE_KEK_VERSION" envDefault:"preview-secret-bundles-v1"`

	// LLM
	LLMModel           string `env:"LLM_MODEL"`
	LLMReasoningEffort string `env:"LLM_REASONING_EFFORT"`
	PlatformLLMModel   string `env:"PLATFORM_LLM_MODEL"    envDefault:"gpt-5.4-nano"`
	AnthropicAPIKey    string `env:"ANTHROPIC_API_KEY"`
	AnthropicBaseURL   string `env:"ANTHROPIC_BASE_URL"`
	OpenAIAPIKey       string `env:"OPENAI_API_KEY"`
	OpenAIBaseURL      string `env:"OPENAI_BASE_URL"`
	OpenAIAPIType      string `env:"OPENAI_API_TYPE"       envDefault:"chat"`
	OpenRouterAPIKey   string `env:"OPENROUTER_API_KEY"`
	OpenRouterBaseURL  string `env:"OPENROUTER_BASE_URL"`
	OpenRouterAppName  string `env:"OPENROUTER_APP_NAME"   envDefault:"143"`
	OpenRouterSiteURL  string `env:"OPENROUTER_SITE_URL"`
	GeminiAPIKey       string `env:"GEMINI_API_KEY"`
	GeminiBaseURL      string `env:"GEMINI_BASE_URL"`

	// SMTP (optional — invitation emails are logged to console when not configured)
	SMTPHost     string `env:"SMTP_HOST"`
	SMTPPort     string `env:"SMTP_PORT"     envDefault:"587"`
	SMTPUsername string `env:"SMTP_USERNAME"`
	SMTPPassword string `env:"SMTP_PASSWORD"`
	SMTPFrom     string `env:"SMTP_FROM"`

	// Sandbox
	SandboxRuntime       string `env:"SANDBOX_RUNTIME" envDefault:"runc"`
	SandboxRequireGVisor bool   `env:"SANDBOX_REQUIRE_GVISOR" envDefault:"false"`
	// SandboxHealthCheckImage is the small image used by worker startup to
	// prove Docker can launch a container under the configured runtime. Worker
	// hosts lazy-pull it if missing so fresh hosts do not depend on image cache
	// state; override this to use a private mirror.
	SandboxHealthCheckImage string `env:"SANDBOX_HEALTH_CHECK_IMAGE" envDefault:"busybox:1.36.1"`
	// SandboxRequireDiskQuota fails sandbox startup when Docker cannot enforce
	// SANDBOX_DISK_LIMIT_GB via StorageOpt. Production worker deploys set this
	// true by default; local dev can leave it false for ext4 Docker installs.
	SandboxRequireDiskQuota bool `env:"SANDBOX_REQUIRE_DISK_QUOTA" envDefault:"false"`
	// SandboxResolvConf, when set, is bind-mounted read-only at /etc/resolv.conf
	// inside every sandbox container. Required under runsc on user-defined
	// networks because gVisor's netstack can't reach Docker's embedded DNS at
	// 127.0.0.11 and the HostConfig.DNS field doesn't replace it on user
	// networks. The file lives on the worker host (e.g. /etc/143/sandbox-resolv.conf)
	// and typically contains "nameserver 1.1.1.1\nnameserver 8.8.8.8". Leaving
	// this empty falls back to whatever resolv.conf Docker injects.
	SandboxResolvConf string `env:"SANDBOX_RESOLV_CONF"`
	// StaticEgressPublicIP is the public IPv4 customers should allowlist.
	StaticEgressPublicIP string `env:"STATIC_EGRESS_PUBLIC_IP"`
	// SandboxAuthSocketDir is the on-host directory under which per-session
	// GitHub credential sockets are created (one Unix-domain socket per
	// session, bind-mounted into the container). The orchestrator must be
	// able to mkdir / chmod this path; the directory is provisioned out of
	// band by deploy/scripts/provision.sh next to the resolv.conf file. Local
	// development can leave it empty and use the legacy GITHUB_TOKEN env-var
	// fallback. Production worker/all modes reject an empty value so sandbox
	// credentials always use the repository-scoped socket flow.
	SandboxAuthSocketDir string `env:"SANDBOX_AUTH_SOCKET_DIR" envDefault:"/var/run/143/sandbox-auth"`
	// Data retention
	DataRetentionWebhookDays              int `env:"DATA_RETENTION_WEBHOOK_DAYS" envDefault:"30"`
	DataRetentionLogsDays                 int `env:"DATA_RETENTION_LOGS_DAYS"    envDefault:"90"`
	DataRetentionJobsDays                 int `env:"DATA_RETENTION_JOBS_DAYS"    envDefault:"30"`
	DataRetentionSlackInboundPayloadDays  int `env:"DATA_RETENTION_SLACK_INBOUND_PAYLOAD_DAYS" envDefault:"14"`
	DataRetentionSlackInboundPayloadBatch int `env:"DATA_RETENTION_SLACK_INBOUND_PAYLOAD_BATCH" envDefault:"1000"`

	// Upload storage (images/files attached to session messages)
	UploadStorageDir string        `env:"UPLOAD_STORAGE_DIR"      envDefault:".data/uploads"`
	UploadS3Bucket   string        `env:"UPLOAD_S3_BUCKET"`
	UploadS3Prefix   string        `env:"UPLOAD_S3_PREFIX"        envDefault:"uploads"`
	UploadS3Endpoint string        `env:"UPLOAD_S3_ENDPOINT"` // e.g. https://mybucket.s3.amazonaws.com
	UploadS3Region   string        `env:"UPLOAD_S3_REGION"        envDefault:"us-east-1"`
	UploadMaxAge     time.Duration `env:"UPLOAD_MAX_AGE"    envDefault:"2160h"` // 90 days

	// Interactive session snapshots
	SnapshotStorageDir     string        `env:"SNAPSHOT_STORAGE_DIR"         envDefault:".data/snapshots"`
	SnapshotS3Bucket       string        `env:"SNAPSHOT_S3_BUCKET"`
	SnapshotS3Prefix       string        `env:"SNAPSHOT_S3_PREFIX"           envDefault:"snapshots"`
	SnapshotS3Region       string        `env:"SNAPSHOT_S3_REGION"           envDefault:"us-east-1"`
	SnapshotS3Endpoint     string        `env:"SNAPSHOT_S3_ENDPOINT"`
	SnapshotS3UsePathStyle bool          `env:"SNAPSHOT_S3_USE_PATH_STYLE"   envDefault:"false"`
	SessionMaxIdleAge      time.Duration `env:"SESSION_MAX_IDLE_AGE"         envDefault:"2h"`
	SessionReaperInterval  time.Duration `env:"SESSION_REAPER_INTERVAL"      envDefault:"5m"`
	SessionMaxSnapshotAge  time.Duration `env:"SESSION_MAX_SNAPSHOT_AGE" envDefault:"720h"` // 30 days
	// SessionMaxRunningAge is the safety-net cutoff after which the reaper
	// fails sessions stuck in "running". Must be at or above
	// reaper.minRunningAgeFloor (max per-org timeout + handler cleanup
	// buffer + orchestrator bookkeeping margin); the reaper raises any
	// lower value and logs a warning.
	SessionMaxRunningAge time.Duration `env:"SESSION_MAX_RUNNING_AGE" envDefault:"150m"`

	// SessionFilesCacheDir is where the file-context API stages extracted
	// session workspace snapshots when a session's sandbox container has
	// already been torn down. The first read for a given snapshot pays a
	// download + extract; subsequent reads serve straight off this dir.
	// Empty disables the snapshot fallback (file-context returns NO_SANDBOX
	// the moment the container is gone, which is the pre-Phase-6 behavior).
	SessionFilesCacheDir string `env:"SESSION_FILES_CACHE_DIR" envDefault:".data/session-files-cache"`

	// SessionFilesCacheMaxBytes is the soft cap for the on-disk LRU. When
	// total extracted bytes exceed this, the oldest entries are evicted.
	// 5 GiB by default; raise on hosts that review many sessions in
	// parallel and have spare disk.
	SessionFilesCacheMaxBytes int64 `env:"SESSION_FILES_CACHE_MAX_BYTES" envDefault:"5368709120"`

	// Preview system
	ChromeWSURL                             string        `env:"CHROME_WS_URL"`                                                            // e.g. "ws://chrome:9222"
	PreviewOriginTemplate                   string        `env:"PREVIEW_ORIGIN_TEMPLATE"  envDefault:"http://{id}.preview.localhost:9090"` // {id} replaced with preview ID
	PreviewGatewayPort                      int           `env:"PREVIEW_GATEWAY_PORT"     envDefault:"9090"`
	PreviewInternalBaseURL                  string        `env:"PREVIEW_INTERNAL_BASE_URL"`
	PreviewSnapshotCacheDir                 string        `env:"PREVIEW_SNAPSHOT_CACHE_DIR" envDefault:".data/preview-snapshots"`
	PreviewHMRBlobDir                       string        `env:"PREVIEW_HMR_BLOB_DIR"     envDefault:".data/preview-hmr"`
	PreviewDependencyCacheBucket            string        `env:"PREVIEW_DEPENDENCY_CACHE_BUCKET"`
	PreviewDependencyCachePrefix            string        `env:"PREVIEW_DEPENDENCY_CACHE_PREFIX" envDefault:"preview-dependency-cache"`
	PreviewDependencyCacheS3Region          string        `env:"PREVIEW_DEPENDENCY_CACHE_S3_REGION"`
	PreviewDependencyCacheS3Endpoint        string        `env:"PREVIEW_DEPENDENCY_CACHE_S3_ENDPOINT"`
	PreviewDependencyCacheS3UsePathStyle    bool          `env:"PREVIEW_DEPENDENCY_CACHE_S3_USE_PATH_STYLE" envDefault:"false"`
	PreviewDependencyCacheLocalDir          string        `env:"PREVIEW_DEPENDENCY_CACHE_LOCAL_DIR" envDefault:"/var/cache/143/preview-dependency-cache"`
	PreviewDependencyCacheLocalMaxBytes     int64         `env:"PREVIEW_DEPENDENCY_CACHE_LOCAL_MAX_BYTES" envDefault:"10737418240"`
	PreviewDependencyCacheRetentionDays     int           `env:"PREVIEW_DEPENDENCY_CACHE_RETENTION_DAYS" envDefault:"30"`
	PreviewDependencyCacheKeepNewestPerRepo int           `env:"PREVIEW_DEPENDENCY_CACHE_KEEP_NEWEST_PER_REPO" envDefault:"50"`
	PreviewDependencyCacheCleanupInterval   time.Duration `env:"PREVIEW_DEPENDENCY_CACHE_CLEANUP_INTERVAL" envDefault:"1h"`
	PreviewPackageManagerCacheEnabled       bool          `env:"PREVIEW_PACKAGE_MANAGER_CACHE_ENABLED" envDefault:"true"`
	PreviewCachePrewarmEnabled              bool          `env:"PREVIEW_CACHE_PREWARM_ENABLED" envDefault:"false"`
	PreviewCachePrewarmTimeout              time.Duration `env:"PREVIEW_CACHE_PREWARM_TIMEOUT" envDefault:"15m"`
	PreviewCachePrewarmPriority             int           `env:"PREVIEW_CACHE_PREWARM_PRIORITY" envDefault:"-50"`
	PreviewIdleTimeout                      time.Duration `env:"PREVIEW_IDLE_TIMEOUT" envDefault:"30m"`
	PRPreviewSurfacesEnabled                bool          `env:"PR_PREVIEW_SURFACES_ENABLED" envDefault:"true"`

	// Concurrency caps for the preview subsystem. Each StartPreview checks
	// these before hydrating a sandbox, so an overloaded worker returns a
	// clear "capacity reached" 503 rather than thrashing. Defaults are
	// tuned for an 8GB single-worker deployment (most-restrictive of user
	// and org, then a per-worker safety net).
	//
	// Semantics of 0: fall back to the compile-time default in
	// internal/services/preview/manager.go (currently 4 per user, 5 per
	// org, 3 per worker). 0 does NOT mean "unlimited" — if you genuinely
	// want to disable a cap, raise it to a large sentinel like 1_000_000.
	// Any value > 0 is used verbatim.
	PreviewMaxPerUser   int `env:"PREVIEW_MAX_PER_USER"   envDefault:"0"`
	PreviewMaxPerOrg    int `env:"PREVIEW_MAX_PER_ORG"    envDefault:"0"`
	PreviewMaxPerWorker int `env:"PREVIEW_MAX_PER_WORKER" envDefault:"0"`

	// Telemetry (OpenTelemetry)
	OTLPEndpoint string `env:"OTEL_EXPORTER_OTLP_ENDPOINT"` // e.g. "otel-collector:4318" or "https://otlp.grafana.net"
	OTLPInsecure bool   `env:"OTEL_EXPORTER_OTLP_INSECURE" envDefault:"false"`
	// RuntimeStatsInterval controls how often the worker samples per-container
	// memory/CPU usage and emits container.{memory,cpu}.{used,utilization}
	// histograms. Operators use these to size SANDBOX_* limits against actual
	// consumption rather than allocation. Set to 0 to disable sampling.
	RuntimeStatsInterval time.Duration `env:"RUNTIME_STATS_INTERVAL" envDefault:"30s"`
	// SandboxGCInterval controls worker-local cleanup of provider-labeled
	// sandbox containers. The GC destroys old managed containers that no
	// session row references and hard-expires idle referenced containers only
	// after a DB finalize CAS wins. Set to 0 to disable.
	SandboxGCInterval time.Duration `env:"SANDBOX_GC_INTERVAL" envDefault:"5m"`
	SandboxGCGrace    time.Duration `env:"SANDBOX_GC_GRACE"    envDefault:"30m"`
	SandboxGCHardMax  time.Duration `env:"SANDBOX_GC_HARD_MAX" envDefault:"24h"`

	// Redis (optional)
	RedisTopology   string `env:"REDIS_TOPOLOGY" envDefault:"standalone"`
	RedisURL        string `env:"REDIS_URL"`
	RedisPrivateIP  string `env:"REDIS_PRIVATE_IP"`
	RedisAddrs      string `env:"REDIS_ADDRS"`
	RedisMasterName string `env:"REDIS_MASTER_NAME"`
	RedisPassword   string `env:"REDIS_PASSWORD"`
	RedisPoolSize   int    `env:"REDIS_POOL_SIZE" envDefault:"0"`
}

// ResolvePreviewDependencyCacheLocalDir normalizes the optional worker-local
// dependency cache path. Sentinel values disable L1 while keeping shared L2
// dependency caching available.
func ResolvePreviewDependencyCacheLocalDir(value string) string {
	trimmed := strings.TrimSpace(value)
	switch strings.ToLower(trimmed) {
	case "", "off", "none", "disabled":
		return ""
	default:
		return trimmed
	}
}

// Load reads configuration from env files and environment variables.
//
// Precedence (highest wins):
//  1. Real env vars (CI, Docker, secret manager, SOPS decrypt)
//  2. .env.local (personal overrides, gitignored)
//  3. .env (shared defaults, gitignored)
func Load() *Config {
	// godotenv does NOT overwrite already-set variables, so real env vars
	// always win. .env.local is listed first so it takes precedence over .env.
	_ = godotenv.Load(".env.local", ".env")

	cfg := &Config{}
	if err := env.Parse(cfg); err != nil {
		// Fall back to zero-value config rather than crashing — LogStatus
		// will surface missing values at startup.
		return cfg
	}

	// Default FRONTEND_URL and CORS_ALLOWED_ORIGINS to BASE_URL when not
	// explicitly set. In production the frontend proxies API calls so all
	// three share the same origin.
	if cfg.FrontendURL == "" {
		cfg.FrontendURL = cfg.BaseURL
	}
	if len(cfg.CORSAllowedOrigins) == 0 {
		cfg.CORSAllowedOrigins = []string{cfg.FrontendURL}
	}

	// Default GitHub OAuth redirect URI to BASE_URL + callback path.
	if cfg.GitHubOAuthRedirectURI == "" {
		cfg.GitHubOAuthRedirectURI = cfg.BaseURL + "/api/v1/auth/github/callback"
	}
	if cfg.WorkerProcessCount <= 0 {
		cfg.WorkerProcessCount = 2
	}
	if cfg.WorkerMaxActiveSandboxes < 0 {
		cfg.WorkerMaxActiveSandboxes = 0
	}
	// These three normalizers deliberately differ. The reassessment ceiling
	// treats a non-positive value as "unbounded", so a misconfigured 0 would
	// remove the ceiling rather than tighten it -- halting reassessments is
	// what CODE_REVIEW_DISPUTE_REASSESSMENTS_ENABLED is for. The intake
	// ceilings have no such switch, so 0 legitimately means "no ceiling" there
	// and only a negative value is nonsense.
	if cfg.CodeReviewDisputeMaxActiveReassessments <= 0 {
		cfg.CodeReviewDisputeMaxActiveReassessments = 1000
	}
	if cfg.CodeReviewDisputeUntrustedIntakePerLogin < 0 {
		cfg.CodeReviewDisputeUntrustedIntakePerLogin = 5
	}
	if cfg.CodeReviewDisputeUntrustedIntakePerPullRequest < 0 {
		cfg.CodeReviewDisputeUntrustedIntakePerPullRequest = 20
	}
	if cfg.DatabaseMaxConns < 0 {
		cfg.DatabaseMaxConns = 0
	}
	if cfg.DatabaseMaxConnIdleTime < 0 {
		cfg.DatabaseMaxConnIdleTime = 0
	}
	cfg.PreviewRPCSecrets = normalizePreviewRPCSecrets(cfg.PreviewRPCSecrets, cfg.SessionSecret)

	// Fall back to SessionSecret for CSRF signing if not explicitly set.
	if cfg.CSRFSigningKey == "" {
		cfg.CSRFSigningKey = cfg.SessionSecret
	}

	if cfg.RedisURL == "" && cfg.RedisTopology == "standalone" && cfg.RedisPrivateIP != "" {
		cfg.RedisURL = "redis://:" + cfg.RedisPassword + "@" + cfg.RedisPrivateIP + ":6379/0"
	}

	return cfg
}

func normalizePreviewRPCSecrets(secrets []string, sessionSecret string) []string {
	normalized := make([]string, 0, len(secrets))
	for _, secret := range secrets {
		secret = strings.TrimSpace(secret)
		if secret == "" {
			continue
		}
		normalized = append(normalized, secret)
	}
	if len(normalized) == 0 && strings.TrimSpace(sessionSecret) != "" {
		normalized = append(normalized, strings.TrimSpace(sessionSecret))
	}
	return normalized
}

// GitHubAppEnabled reports whether the GitHub App integration should be
// wired up. Requires both app credentials and a non-demo environment: in
// DemoMode we skip GitHub App construction so the dogfood preview can boot
// with placeholder credentials without 500-ing on integration calls.
func (c *Config) GitHubAppEnabled() bool {
	return !c.DemoMode && c.GitHubAppID != 0 && c.GitHubAppPrivateKey != ""
}

// previewOriginHostIsLocal reports whether the template's host resolves to
// a loopback address in the way a browser would — i.e. the literal
// "localhost", any "*.localhost" subdomain (RFC 6761), or a loopback IP.
// Used by LogStatus to warn when PREVIEW_ORIGIN_TEMPLATE is still
// unconfigured in production. A simple substring search would false-
// positive on legitimate hostnames like "localhost.example.com".
func previewOriginHostIsLocal(template string) bool {
	// Replace the placeholder with something parseable. We only care about
	// the host, so the value of the replacement doesn't matter as long as
	// it's a valid DNS label.
	candidate := strings.ReplaceAll(template, "{id}", "x")
	u, err := url.Parse(candidate)
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	if host == "" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	host = strings.ToLower(host)
	return host == "localhost" || strings.HasSuffix(host, ".localhost")
}

// LLMConfig returns the llm.Config derived from this Config.
func (c *Config) LLMConfig() llm.Config {
	return llm.Config{
		Model:             llm.ModelName(c.LLMModel),
		ReasoningEffort:   llm.ReasoningEffort(c.LLMReasoningEffort),
		AnthropicAPIKey:   c.AnthropicAPIKey,
		AnthropicBaseURL:  c.AnthropicBaseURL,
		OpenAIAPIKey:      c.OpenAIAPIKey,
		OpenAIBaseURL:     c.OpenAIBaseURL,
		OpenAIAPIType:     c.OpenAIAPIType,
		OpenRouterAPIKey:  c.OpenRouterAPIKey,
		OpenRouterBaseURL: c.OpenRouterBaseURL,
		OpenRouterAppName: c.OpenRouterAppName,
		OpenRouterSiteURL: c.OpenRouterSiteURL,
		GeminiAPIKey:      c.GeminiAPIKey,
		GeminiBaseURL:     c.GeminiBaseURL,
	}
}

// PlatformLLMConfig returns the llm.Config for platform-internal features
// (titles, PR descriptions, project generation, validation, prioritization).
// Uses the cheap PLATFORM_LLM_MODEL (default: gpt-5.4-nano) regardless of what
// LLM_MODEL is set to, keeping internal feature costs low.
func (c *Config) PlatformLLMConfig() llm.Config {
	return llm.Config{
		Model:             llm.ModelName(c.PlatformLLMModel),
		ReasoningEffort:   llm.ReasoningEffort(c.LLMReasoningEffort),
		AnthropicAPIKey:   c.AnthropicAPIKey,
		AnthropicBaseURL:  c.AnthropicBaseURL,
		OpenAIAPIKey:      c.OpenAIAPIKey,
		OpenAIBaseURL:     c.OpenAIBaseURL,
		OpenAIAPIType:     c.OpenAIAPIType,
		OpenRouterAPIKey:  c.OpenRouterAPIKey,
		OpenRouterBaseURL: c.OpenRouterBaseURL,
		OpenRouterAppName: c.OpenRouterAppName,
		OpenRouterSiteURL: c.OpenRouterSiteURL,
		GeminiAPIKey:      c.GeminiAPIKey,
		GeminiBaseURL:     c.GeminiBaseURL,
	}
}

// maskSecret masks a secret string, showing the first 4 and last 4 characters.
func maskSecret(s string) string {
	if len(s) <= 8 {
		return "••••••••"
	}
	return s[:4] + "••••" + s[len(s)-4:]
}

// SafeLLMEnv returns a map of LLM provider names to masked API keys for
// providers that have server-level keys configured. This lets the frontend
// show whether platform fallback is available without leaking secrets.
func (c *Config) SafeLLMEnv() map[string]string {
	result := make(map[string]string)
	if c.AnthropicAPIKey != "" {
		result["anthropic"] = maskSecret(c.AnthropicAPIKey)
	}
	if c.OpenAIAPIKey != "" {
		result["openai"] = maskSecret(c.OpenAIAPIKey)
	}
	if c.OpenRouterAPIKey != "" {
		result["openrouter"] = maskSecret(c.OpenRouterAPIKey)
	}
	if c.GeminiAPIKey != "" {
		result["gemini"] = maskSecret(c.GeminiAPIKey)
	}
	return result
}

// LogStatus logs which features are configured and which are missing.
// Call this at startup so contributors immediately see what's working.
func (c *Config) LogStatus(logger zerolog.Logger) {
	features := []struct {
		name       string
		configured bool
		detail     string
	}{
		{"Database", c.DatabaseURL != "", ""},
		{"GitHub OAuth", c.GitHubOAuthClientID != "" && c.GitHubOAuthClientSecret != "", "login"},
		{"Google OAuth", c.GoogleOAuthClientID != "" && c.GoogleOAuthClientSecret != "", "login"},
		{"Linear OAuth", c.LinearOAuthClientID != "" && c.LinearOAuthClientSecret != "", "integration auth"},
		{"Sentry OAuth", c.SentryOAuthClientID != "" && c.SentryOAuthClientSecret != "", "integration auth"},
		{"Backend Sentry", c.SentryDSN != "", "automatic API 5xx + panic reporting"},
		{"GitHub App", c.GitHubAppEnabled(), "webhooks, PRs"},
		{"GitHub App User Auth", c.GitHubAppClientID != "" && c.GitHubAppClientSecret != "", "user-authored PRs"},
		{"Credential encryption", c.EncryptionMasterKey != "", "encrypted credential storage"},
	}

	for _, f := range features {
		evt := logger.Info()
		if !f.configured {
			evt = logger.Warn()
		}
		e := evt.Bool("configured", f.configured).Str("feature", f.name)
		if f.detail != "" {
			e = e.Str("enables", f.detail)
		}
		e.Msg("feature status")
	}

	// LLM providers
	var providers []string
	if c.AnthropicAPIKey != "" {
		providers = append(providers, "anthropic")
	}
	if c.OpenAIAPIKey != "" {
		providers = append(providers, fmt.Sprintf("openai_%s", c.OpenAIAPIType))
	}
	if c.OpenRouterAPIKey != "" {
		providers = append(providers, "openrouter")
	}
	if c.GeminiAPIKey != "" {
		providers = append(providers, "gemini")
	}

	llmModel := c.LLMModel
	if llmModel == "" {
		llmModel = "(default: gpt-5.4-mini)"
	}
	if len(providers) > 0 {
		logger.Info().
			Str("model", llmModel).
			Strs("providers", providers).
			Int("chain_length", len(providers)).
			Msg("LLM configured")
	} else if c.LLMModel != "" {
		logger.Warn().
			Str("model", c.LLMModel).
			Msg("LLM model set but no provider API keys configured — LLM checks will be skipped")
	} else {
		logger.Warn().
			Msg("LLM not configured (set at least one provider API key) — LLM checks will be skipped")
	}

	if c.SessionSecret == "" {
		logger.Warn().Msg("SESSION_SECRET is empty — sessions will not survive restarts")
	}

	if c.CSRFSigningKey == "" {
		logger.Warn().Msg("CSRF_SIGNING_KEY is empty — CSRF protection will be ineffective")
	}

	if c.Env == "production" && c.PreviewSecretBundleKEK == "" {
		logger.Warn().Msg("PREVIEW_SECRET_BUNDLE_KEK is not set — preview secret bundles fall back to ENCRYPTION_MASTER_KEY rather than a dedicated key-encryption key. Set PREVIEW_SECRET_BUNDLE_KEK for key separation so a leaked master key does not also expose preview bundle secrets.")
	}

	if c.Env == "production" && previewOriginHostIsLocal(c.PreviewOriginTemplate) {
		logger.Warn().Str("preview_origin_template", c.PreviewOriginTemplate).Msg("PREVIEW_ORIGIN_TEMPLATE points at localhost in production — preview URLs in PR comments and the gateway will not resolve. Set PREVIEW_ORIGIN_TEMPLATE to e.g. https://{id}.preview.example.com.")
	}

	if c.DemoMode {
		logger.Warn().Msg("DEMO_MODE is enabled — GitHub integrations are stubbed, seeded credentials are public. Do not use this configuration for production data.")
		// The seeded admin in .143/seed/10_identity.sql stores a bcrypt hash of
		// defaultDemoPassword. Overriding DEMO_PASSWORD without regenerating
		// the hash leaves the login-page banner pointing at credentials that
		// do not log in.
		if c.DemoPassword != defaultDemoPassword || c.DemoEmail != defaultDemoEmail {
			logger.Warn().
				Msg("DEMO_EMAIL or DEMO_PASSWORD overridden but the seeded admin in .143/seed/10_identity.sql still uses the defaults — the login banner will advertise credentials that don't sign in. Regenerate the bcrypt hash in the seed, or unset the override.")
		}
		// Operators enabling DemoMode on top of real GitHub App credentials
		// will see integrations silently no-op. Call that out so the cause
		// is easy to find in logs.
		if c.GitHubAppID != 0 && c.GitHubAppPrivateKey != "" {
			logger.Warn().Msg("DEMO_MODE suppresses the configured GitHub App — integrations will be skipped. Unset DEMO_MODE to re-enable.")
		}
	}
}

func (c *Config) SentryEnvironmentOrDefault() string {
	if c.SentryEnvironment != "" {
		return c.SentryEnvironment
	}
	return c.Env
}

// ValidateSecrets checks that security-sensitive configuration values meet
// minimum strength requirements when running in production.
func (c *Config) ValidateSecrets() error {
	switch strings.ToLower(strings.TrimSpace(c.GitHubRateLimitMode)) {
	case "", "off", "observe", "enforce":
	default:
		return errors.New("GITHUB_RATE_LIMIT_MODE must be one of off, observe, or enforce")
	}
	for _, installationID := range c.GitHubRateLimitInstallationAllowlist {
		if installationID <= 0 {
			return errors.New("GITHUB_RATE_LIMIT_INSTALLATION_ALLOWLIST entries must be positive")
		}
	}
	if c.GitHubBackgroundQuotaReserve < 0 {
		return errors.New("GITHUB_BACKGROUND_QUOTA_RESERVE must not be negative")
	}
	if (c.GitHubBackgroundQuotaReserve > 0 || c.GitHubBackgroundQuotaInterval != 0) && (c.GitHubBackgroundQuotaInterval < time.Second || c.GitHubBackgroundQuotaInterval > 15*time.Minute) {
		return errors.New("GITHUB_BACKGROUND_QUOTA_INTERVAL must be between 1s and 15m")
	}
	if c.PRHealthSweepStaleAfter < time.Minute || c.PRHealthSweepStaleAfter > 48*time.Hour {
		return errors.New("PR_HEALTH_SWEEP_STALE_AFTER must be a duration between 1m and 48h")
	}
	// Retention day validation applies in all environments.
	if c.DataRetentionWebhookDays < 0 || c.DataRetentionLogsDays < 0 || c.DataRetentionJobsDays < 0 || c.DataRetentionSlackInboundPayloadDays < 0 || c.DataRetentionSlackInboundPayloadBatch < 0 || c.PreviewDependencyCacheRetentionDays < 0 || c.PreviewDependencyCacheKeepNewestPerRepo < 0 {
		return errors.New("DATA_RETENTION_* values, PREVIEW_DEPENDENCY_CACHE_RETENTION_DAYS, and PREVIEW_DEPENDENCY_CACHE_KEEP_NEWEST_PER_REPO values must not be negative")
	}
	if (c.Mode == "worker" || c.Mode == "all") && c.SandboxHostID() == "" {
		return errors.New("WORKER_PRIVATE_IP must be a stable, unique Docker host IP in worker/all mode; set it in .env or .env.local (not a container hostname, loopback, unspecified, or multicast address), or use MODE=api without worker loops")
	}

	if c.Env != "production" {
		return nil
	}

	if c.SessionSecret == "" || c.SessionSecret == "changeme" || len(c.SessionSecret) < 32 {
		return errors.New("SESSION_SECRET must be set to a strong random value in production (min 32 characters)")
	}

	if c.EncryptionMasterKey == "" {
		return errors.New("ENCRYPTION_MASTER_KEY must be set in production")
	}
	if len(c.EncryptionMasterKey) < 32 {
		return errors.New("ENCRYPTION_MASTER_KEY must be at least 32 characters")
	}

	if c.CSRFSigningKey == "" || len(c.CSRFSigningKey) < 32 {
		return errors.New("CSRF_SIGNING_KEY must be set to a strong random value in production (min 32 characters)")
	}

	if c.GitHubWebhookSecret == "" {
		return errors.New("GITHUB_WEBHOOK_SECRET must be set in production")
	}
	if (c.Mode == "worker" || c.Mode == "all") && strings.TrimSpace(c.SandboxAuthSocketDir) == "" {
		return errors.New("SANDBOX_AUTH_SOCKET_DIR must be set in production worker/all mode")
	}

	return nil
}
