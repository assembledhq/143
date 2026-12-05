package api

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/go-chi/chi/v5"
	chiMiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog"

	"github.com/assembledhq/143/internal/api/gateway"
	"github.com/assembledhq/143/internal/api/handlers"
	"github.com/assembledhq/143/internal/api/middleware"
	"github.com/assembledhq/143/internal/auth"
	"github.com/assembledhq/143/internal/cache"
	"github.com/assembledhq/143/internal/config"
	"github.com/assembledhq/143/internal/crypto"
	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/llm"
	"github.com/assembledhq/143/internal/metrics"
	"github.com/assembledhq/143/internal/models"
	"github.com/assembledhq/143/internal/observability"
	"github.com/assembledhq/143/internal/services/agent"
	"github.com/assembledhq/143/internal/services/agentcapabilities"
	"github.com/assembledhq/143/internal/services/automationactions"
	"github.com/assembledhq/143/internal/services/automations"
	"github.com/assembledhq/143/internal/services/claudecodeauth"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/assembledhq/143/internal/services/codexauth"
	"github.com/assembledhq/143/internal/services/codingcredentials"
	"github.com/assembledhq/143/internal/services/domains"
	"github.com/assembledhq/143/internal/services/email"
	ghservice "github.com/assembledhq/143/internal/services/github"
	githubratelimit "github.com/assembledhq/143/internal/services/github/ratelimit"
	githubtelemetry "github.com/assembledhq/143/internal/services/github/telemetry"
	"github.com/assembledhq/143/internal/services/ingestion"
	"github.com/assembledhq/143/internal/services/linear"
	"github.com/assembledhq/143/internal/services/ownerloss"
	"github.com/assembledhq/143/internal/services/packagecredentials"
	pagerdutysvc "github.com/assembledhq/143/internal/services/pagerduty"
	"github.com/assembledhq/143/internal/services/preview"
	"github.com/assembledhq/143/internal/services/publicationintent"
	"github.com/assembledhq/143/internal/services/reviewbundle"
	reviewloopservice "github.com/assembledhq/143/internal/services/reviewloop"
	"github.com/assembledhq/143/internal/services/sandbox"
	"github.com/assembledhq/143/internal/services/storage"
	threadservice "github.com/assembledhq/143/internal/services/thread"
	"github.com/assembledhq/143/internal/services/workspace"
)

const (
	uploadAPIPath             = "/api/v1/uploads"
	uploadFilesURLPrefix      = "/api/v1/uploads/files"
	uploadFilesRoutePattern   = uploadFilesURLPrefix + "/*"
	uploadMaxRequestBodyMiB   = 11
	uploadMaxRequestBodyBytes = uploadMaxRequestBodyMiB << 20
)

func contextFromShutdown(shutdownCh <-chan struct{}) context.Context {
	if shutdownCh == nil {
		return context.Background()
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-shutdownCh
		cancel()
	}()
	return ctx
}

// RouterSharedDependencies reuses process-scoped state across the API and worker
// graphs. Omitting it preserves isolated construction for API-only callers.
type RouterSharedDependencies struct {
	CodingCredentialStore       *db.CodingCredentialStore
	GitHubRateLimitController   *githubratelimit.Controller
	CodeReviewAdmissionEvidence *codereviewsvc.AdmissionProcessEvidence
}

// ResolveGitHubRateLimitController returns the process controller when one is
// supplied, or constructs an isolated controller for standalone service graphs.
func ResolveGitHubRateLimitController(cfg *config.Config, redisClient *cache.Client, logger zerolog.Logger, shared *githubratelimit.Controller) (*githubratelimit.Controller, error) {
	if shared != nil {
		return shared, nil
	}
	return githubratelimit.NewController(githubratelimit.Config{
		Mode:        githubratelimit.Mode(strings.ToLower(strings.TrimSpace(cfg.GitHubRateLimitMode))),
		Environment: cfg.Env, AppID: cfg.GitHubAppID,
		InstallationAllowlist: cfg.GitHubRateLimitInstallationAllowlist,
		Cache:                 redisClient, Logger: logger, Owner: cfg.NodeID + ":github",
		BackgroundQuotaReserve:  cfg.GitHubBackgroundQuotaReserve,
		BackgroundQuotaInterval: cfg.GitHubBackgroundQuotaInterval,
	})
}

func NewRouter(cfg *config.Config, pool *pgxpool.Pool, logger zerolog.Logger, sentryReporter observability.Reporter, codexAuthSvc *codexauth.Service, claudeCodeAuthSvc *claudecodeauth.Service, llmClient llm.Client, fileReader sandbox.FileReader, canceller handlers.SessionCanceller, threadCanceller *agent.ThreadCancelRegistry, previewProvider preview.PreviewCapableProvider, snapshotExecutor preview.SnapshotExecutor, sandboxProvider agent.SandboxProvider, sandboxCapacity *agent.SandboxCapacityGate, snapshotStore storage.SnapshotStore, orgSettingsInvalidator handlers.OrgSettingsInvalidator, shutdownCh <-chan struct{}, redisClient *cache.Client, sessionStreams *cache.SessionStreams, sharedDependencies ...RouterSharedDependencies) (*chi.Mux, *http.Server, *preview.RecycleWorker, io.Closer, *preview.Manager, error) {
	var shared RouterSharedDependencies
	if len(sharedDependencies) > 0 {
		shared = sharedDependencies[0]
	}
	githubRateLimitController, err := ResolveGitHubRateLimitController(cfg, redisClient, logger, shared.GitHubRateLimitController)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	// Create stores
	orgStore := db.NewOrganizationStore(pool)
	userStore := db.NewUserStore(pool)
	authSessionStore := db.NewAuthSessionStore(pool)
	membershipStore := db.NewOrganizationMembershipStore(pool)
	repoStore := db.NewRepositoryStore(pool)
	integrationStore := db.NewIntegrationStore(pool)
	githubInstallationStore := db.NewGitHubInstallationStore(pool)
	issueStore := db.NewIssueStore(pool)
	sessionStore := db.NewSessionStore(pool)
	sessionIssueLinkStore := db.NewSessionIssueLinkStore(pool)
	sessionIssueSnapshotStore := db.NewSessionTurnIssueSnapshotStore(pool)
	sessionLogStore := db.NewSessionLogStore(pool)
	sessionQuestionStore := db.NewSessionQuestionStore(pool)
	sessionHumanInputStore := db.NewSessionHumanInputRequestStore(pool)
	slackInstallationStore := db.NewSlackInstallationStore(pool)
	slackOrgSelectionStore := db.NewSlackOrgSelectionStore(pool)
	slackInboundEventStore := db.NewSlackInboundEventStore(pool)
	sessionAttributionStore := db.NewSessionAttributionStore(pool)
	slackUserLinkStore := db.NewSlackUserLinkStore(pool)
	slackBotSettingsStore := db.NewSlackBotSettingsStore(pool)
	slackChannelSettingsStore := db.NewSlackChannelSettingsStore(pool)
	slackSessionLinkStore := db.NewSlackSessionLinkStore(pool)
	pullRequestStore := db.NewPullRequestStore(pool)
	pullRequestFeedbackStore := db.NewPullRequestFeedbackStore(pool)
	sessionChangesetStore := db.NewSessionChangesetStore(pool)
	sessionPublicationStore := db.NewSessionPublicationStore(pool)
	webhookDeliveryStore := db.NewWebhookDeliveryStore(pool)
	jobStore := db.NewJobStore(pool)
	pullRequestFeedbackStore.SetJobStore(jobStore)
	pagerDutyIntegrationStore := db.NewPagerDutyIntegrationStore(pool)
	pagerDutyServiceRepoMappingStore := db.NewPagerDutyServiceRepoMappingStore(pool)
	pagerDutyIncidentStore := db.NewPagerDutyIncidentStore(pool)
	pagerDutyInboundEventStore := db.NewPagerDutyInboundEventStore(pool)
	sessionStore.SetLogger(logger)
	sessionLogStore.SetLogger(logger)
	jobStore.SetLogger(logger)
	if sessionStreams != nil {
		sessionStore.SetStreams(sessionStreams)
		sessionLogStore.SetStreams(sessionStreams)
	}
	if redisClient != nil {
		jobStore.SetNotifier(cache.NewJobNotifier(redisClient, logger))
	}
	priorityScoreStore := db.NewPriorityScoreStore(pool)
	complexityEstimateStore := db.NewComplexityEstimateStore(pool)
	deployStore := db.NewDeployStore(pool)
	reviewCommentStore := db.NewReviewCommentStore(pool)
	memoryStore := db.NewMemoryStore(pool)
	invitationStore := db.NewInvitationStore(pool)
	projectStore := db.NewProjectStore(pool)
	projectTaskStore := db.NewProjectTaskStore(pool)
	projectAttachmentStore := db.NewProjectAttachmentStore(pool)
	projectSpecStore := db.NewProjectSpecStore(pool)
	referenceDocumentStore := db.NewReferenceDocumentStore(pool)
	evalTaskStore := db.NewEvalTaskStore(pool)
	evalRunStore := db.NewEvalRunStore(pool)
	evalBatchStore := db.NewEvalBatchStore(pool)
	evalBootstrapStore := db.NewEvalBootstrapStore(pool)
	evalDatasetStore := db.NewEvalDatasetStore(pool)
	evalReleaseGateStore := db.NewEvalReleaseGateStore(pool)
	sessionReviewCommentStore := db.NewSessionReviewCommentStore(pool)
	previewStore := db.NewPreviewStore(pool)
	previewBrowserSessionStore := db.NewPreviewBrowserSessionStore(pool)
	previewAPITokenStore := db.NewPreviewAPITokenStore(pool)
	apiClientStore := db.NewAPIClientStore(pool)
	apiTokenStore := db.NewAPITokenStore(pool)
	apiIdempotencyStore := db.NewAPIIdempotencyStore(pool)
	agentCapabilityPolicyStore := db.NewAgentCapabilityPolicyStore(pool)
	sessionHistoryStore := db.NewSessionHistoryStore(pool)
	externalAPIRateLimiter := middleware.NewExternalAPIRateLimiter(middleware.DefaultExternalAPIRateLimitConfig())
	nodeStore := db.NewNodeStore(pool)
	auditLogStore := db.NewAuditLogStore(pool)
	auditEmitter := db.NewAuditEmitter(auditLogStore, logger)

	// Create credential store with optional encryption.
	var cryptoSvc *crypto.Service
	if cfg.EncryptionMasterKey != "" {
		var err error
		cryptoSvc, err = crypto.NewService(cfg.EncryptionMasterKey)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
	}
	credentialStore := db.NewOrgCredentialStore(pool, cryptoSvc)
	userCredentialStore := db.NewUserCredentialStore(pool, cryptoSvc)
	codingCredentialStore := resolveRouterCodingCredentialStore(pool, cryptoSvc, shared.CodingCredentialStore)
	previewSecretCrypto := cryptoSvc
	if cfg.PreviewSecretBundleKEK != "" {
		var previewSecretErr error
		previewSecretCrypto, previewSecretErr = crypto.NewService(cfg.PreviewSecretBundleKEK)
		if previewSecretErr != nil {
			return nil, nil, nil, nil, nil, previewSecretErr
		}
	}
	previewSecretBundleStore := db.NewPreviewSecretBundleStore(pool, previewSecretCrypto, cfg.PreviewSecretBundleKEKVersion)

	// Create services
	ingestionSvc := ingestion.NewService(issueStore, webhookDeliveryStore, jobStore, logger)

	// Create PRService if GitHub App credentials are configured.
	var prService *ghservice.PRService
	var automationActionTokens automationactions.InstallationTokens
	var appUserAuthSvc *ghservice.AppUserAuthService
	if cfg.GitHubAppID != 0 && cfg.GitHubAppPrivateKey != "" {
		ghSvc, err := ghservice.NewService(cfg.GitHubAppID, cfg.GitHubAppPrivateKey, logger)
		if err != nil {
			logger.Warn().Err(err).Msg("failed to initialize GitHub App service, PR webhooks will be disabled")
		} else {
			ghSvc.SetRateLimitController(githubRateLimitController, logger)
			automationActionTokens = ghSvc
			if strings.TrimSpace(cfg.GitHubAppSlug) == "" {
				logger.Warn().Msg("GITHUB_APP_SLUG is unset. Automation review attribution requires an App ID in GitHub's review payloads")
			}
			prService = ghservice.NewPRService(
				ghSvc, pullRequestStore, sessionStore, issueStore,
				deployStore, repoStore, jobStore, logger,
			)
			prService.SetRateLimitController(githubRateLimitController)
			prService.SetChangesetStore(sessionChangesetStore)
			prService.SetPublicationStore(sessionPublicationStore)
			prService.SetAppBaseURL(cfg.FrontendURL)
			prService.SetPRPreviewSurfacesEnabled(cfg.PRPreviewSurfacesEnabled)
			prService.SetHealthSweepStaleAfter(cfg.PRHealthSweepStaleAfter)
			prService.SetReviewCommentStore(reviewCommentStore)
			prService.SetPullRequestFeedbackStore(pullRequestFeedbackStore)
			prService.SetIntegrationStore(integrationStore)
			prService.SetSandboxPushDeps(sandboxProvider, snapshotStore)
			// Linear milestone enqueuer fires post-PR-event Linear writes.
			prService.SetLinearMilestoneEnqueuer(linear.MilestoneEnqueuerFor(jobStore, logger))
		}
	}
	if cfg.GitHubAppClientID != "" && cfg.GitHubAppClientSecret != "" {
		appUserAuthSvc = ghservice.NewAppUserAuthService(userCredentialStore, cfg.GitHubAppClientID, cfg.GitHubAppClientSecret, cfg.BaseURL, logger)
	}

	// Create handlers
	healthHandler := handlers.NewHealthHandler(pool)
	healthHandler.SetDrainingSignal(shutdownCh)
	if shared.CodeReviewAdmissionEvidence != nil {
		healthHandler.SetAdmissionEvidence(shared.CodeReviewAdmissionEvidence.Evidence)
	}
	if redisClient != nil {
		healthHandler.SetRedisHealthCheck(redisClient.Healthy)
	}
	authHandler := handlers.NewAuthHandler(cfg, pool, userStore, authSessionStore, invitationStore, membershipStore)
	applicationConfigHandler := handlers.NewApplicationConfigHandler(cfg.SessionActivityCapsulesEnabled)
	applicationConfig := applicationConfigHandler.Config()
	logger.Info().
		Bool("session_activity_capsules_enabled", applicationConfig.SessionActivityCapsulesEnabled).
		Str("revision", applicationConfig.Revision).
		Time("updated_at", applicationConfig.UpdatedAt).
		Str("actor", cfg.SessionActivityCapsulesActor).
		Str("reason", cfg.SessionActivityCapsulesReason).
		Msg("session activity capsule rendering configuration activated")
	authHandler.SetGitHubHTTPClient(githubtelemetry.NewHTTPClient(10*time.Second, logger))
	// CLI login flow stores (browser-based `143-tools login`, join-token JIT).
	cliAuthCodeStore := db.NewCLIAuthCodeStore(pool)
	userCLITokenStore := db.NewUserCLITokenStore(pool)
	orgJoinTokenStore := db.NewOrgJoinTokenStore(pool, cryptoSvc)
	authHandler.SetCLIAuthStores(cliAuthCodeStore, userCLITokenStore, orgJoinTokenStore, orgStore)
	joinTokenHandler := handlers.NewJoinTokenHandler(orgJoinTokenStore, cfg.BaseURL)
	// Local agent gateway: executes integration tools server-side for
	// logged-in CLIs, so org credentials never land on laptops.
	cliToolsHandler := handlers.NewCLIToolsHandler(credentialStore, logger)
	cliToolsHandler.SetAuditEmitter(auditEmitter)
	organizationsHandler := handlers.NewOrganizationsHandler(pool)
	repoHandler := handlers.NewRepositoryHandler(repoStore, orgStore)
	if prService != nil {
		repoHandler.SetPRService(prService)
	}
	slackMetrics, slackMetricsErr := metrics.NewSlackbotMetrics()
	if slackMetricsErr != nil {
		logger.Warn().Err(slackMetricsErr).Msg("failed to initialize Slackbot metrics")
	}
	pagerDutyMetrics, pagerDutyMetricsErr := metrics.NewPagerDutyMetrics()
	if pagerDutyMetricsErr != nil {
		logger.Warn().Err(pagerDutyMetricsErr).Msg("failed to initialize PagerDuty metrics")
	}
	integrationOpts := []handlers.IntegrationHandlerOption{
		handlers.WithSentryOAuth(cfg.SentryOAuthClientID, cfg.SentryOAuthClientSecret),
		handlers.WithGitHubIntegrationOAuth(cfg.GitHubOAuthClientID, cfg.GitHubOAuthClientSecret),
		handlers.WithGitHubHTTPClient(githubtelemetry.NewControlledHTTPClient(30*time.Second, logger, githubRateLimitController, "integration_repositories")),
		handlers.WithGitHubAppSlug(cfg.GitHubAppSlug),
		handlers.WithGitHubInstallationStore(githubInstallationStore),
		handlers.WithIntegrationMembershipStore(membershipStore),
		handlers.WithGitHubSetupSigningKey(firstNonEmpty(cfg.CSRFSigningKey, cfg.SessionSecret)),
		handlers.WithSlackOAuth(cfg.SlackOAuthClientID, cfg.SlackOAuthClientSecret),
		handlers.WithSlackInstallationStore(slackInstallationStore),
		handlers.WithSlackBotSettingsStore(slackBotSettingsStore),
		handlers.WithSlackUserLinkStore(slackUserLinkStore),
		handlers.WithExternalUserIdentityStores(db.NewExternalUserLinkStore(pool), db.NewExternalUserLinkSuggestionStore(pool)),
		handlers.WithSlackChannelSettingsStore(slackChannelSettingsStore),
		handlers.WithSlackbotMetrics(slackMetrics),
		handlers.WithWebhookDeliveryStore(webhookDeliveryStore),
	}
	// If the GitHub App service is available, let the integration handler list
	// installation repos for explicit repository claims.
	if cfg.GitHubAppID != 0 && cfg.GitHubAppPrivateKey != "" {
		ghSvc, err := ghservice.NewService(cfg.GitHubAppID, cfg.GitHubAppPrivateKey, logger)
		if err == nil {
			ghSvc.SetRateLimitController(githubRateLimitController, logger)
			integrationOpts = append(integrationOpts, handlers.WithGitHubApp(ghSvc, repoStore))
			authHandler.SetGitHubOrgAutoJoinDeps(githubInstallationStore, ghSvc)
		}
	}
	if appUserAuthSvc != nil {
		integrationOpts = append(integrationOpts, handlers.WithGitHubAppUserAuth(appUserAuthSvc))
	}
	integrationHandler := handlers.NewIntegrationHandler(
		integrationStore,
		credentialStore,
		cfg.LinearOAuthClientID,
		cfg.LinearOAuthClientSecret,
		cfg.BaseURL,
		cfg.FrontendURL,
		integrationOpts...,
	)
	integrationHandler.SetLinearJobStore(jobStore)
	integrationHandler.SetGitHubRosterJobStore(jobStore)
	sessionMessageStore := db.NewSessionMessageStore(pool)
	pagerDutySessionStarter := pagerdutysvc.NewSessionStarter(sessionStore, sessionMessageStore, jobStore, logger)
	pagerDutySessionStarter.SetProviderStateStore(db.NewPagerDutyProviderStateStore(pool))
	pagerDutyWritebacks := pagerdutysvc.NewWritebackService(pagerdutysvc.WritebackDeps{
		Integrations:  pagerDutyIntegrationStore,
		Credentials:   credentialStore,
		Incidents:     pagerDutyIncidentStore,
		ProviderState: db.NewPagerDutyProviderStateStore(pool),
		FrontendURL:   cfg.FrontendURL,
		Audit:         auditEmitter,
		Metrics:       pagerDutyMetrics,
		Logger:        logger,
	})
	pagerDutySessionStarter.SetWritebacker(pagerDutyWritebacks)
	pagerDutyIntegrationHandler := handlers.NewPagerDutyIntegrationHandler(handlers.PagerDutyIntegrationHandlerConfig{
		Integrations:          integrationStore,
		Credentials:           credentialStore,
		CredentialReader:      credentialStore,
		CredentialDisabler:    credentialStore,
		PagerDutyIntegrations: pagerDutyIntegrationStore,
		Mappings:              pagerDutyServiceRepoMappingStore,
		Repositories:          repoStore,
		Incidents:             pagerDutyIncidentStore,
		SessionStarter:        pagerDutySessionStarter,
		WebhookFailures:       webhookDeliveryStore,
		BaseURL:               cfg.BaseURL,
		FrontendURL:           cfg.FrontendURL,
		Disabled:              !cfg.PagerDutyIntegrationEnabled,
		OAuthClientID:         cfg.PagerDutyOAuthClientID,
		OAuthClientSecret:     cfg.PagerDutyOAuthClientSecret,
		Metrics:               pagerDutyMetrics,
		Logger:                logger,
	})
	webhookHandler := handlers.NewWebhookHandler(cfg, orgStore, userStore, repoStore, integrationStore, prService)
	webhookHandler.SetGitHubInstallationStore(githubInstallationStore)
	slackbotHandler := handlers.NewSlackbotHandler(
		handlers.SlackbotHandlerConfig{
			SigningSecret: cfg.SlackSigningSecret,
			FrontendURL:   cfg.FrontendURL,
		},
		slackInstallationStore,
		slackInboundEventStore,
		jobStore,
	)
	slackbotHandler.SetLogger(logger)
	slackbotHandler.SetOrgSelectionStore(slackOrgSelectionStore)
	slackbotHandler.SetWebhookDeliveries(webhookDeliveryStore)
	if slackMetrics != nil {
		slackbotHandler.SetMetrics(slackMetrics)
	}
	containerUsageStore := db.NewContainerUsageStore(pool)
	usageRollupStore := db.NewUsageRollupStore(pool)
	usageHandler := handlers.NewUsageHandler(
		containerUsageStore,
		handlers.WithRollupStore(usageRollupStore),
		handlers.WithMembershipStore(membershipStore),
	)
	settingsHandler := handlers.NewSettingsHandler(orgStore, cfg.SafeLLMEnv())
	agentCapabilitySvc := agentcapabilities.NewService(agentCapabilityPolicyStore)
	agentCapabilitySvc.SetHumanInputRequestWriter(sessionHumanInputStore)
	agentCapabilitySvc.SetApprovedGrantAppender(agentCapabilityPolicyStore)
	agentCapabilitiesHandler := handlers.NewAgentCapabilitiesHandler(agentCapabilityPolicyStore, agentCapabilitySvc)
	settingsHandler.SetStaticEgressStatus(handlers.StaticEgressStatus{
		Available:         cfg.StaticEgressPublicIP != "",
		PublicIP:          cfg.StaticEgressPublicIP,
		UnavailableReason: agent.StaticEgressUnavailableReason(cfg.StaticEgressPublicIP),
	})
	settingsHandler.SetRuntimeStatusCounters(sessionStore, previewStore)
	settingsHandler.SetRuntimeStatusFleetCapacity(jobStore)
	issueHandler := handlers.NewIssueHandler(issueStore)
	sessionThreadStore := db.NewSessionThreadStore(pool)
	sessionThreadStore.SetLogger(logger)
	if sessionStreams != nil {
		sessionThreadStore.SetStreams(sessionStreams)
	}
	threadInboxStore := db.NewThreadInboxStore(pool)
	threadRuntimeStore := db.NewThreadRuntimeStore(pool)
	sessionSandboxHolderStore := db.NewSessionSandboxHolderStore(pool)
	reviewLoopStore := db.NewSessionReviewLoopStore(pool)
	codeReviewStore := db.NewCodeReviewStore(pool)
	codeReviewStore.SetJobStore(jobStore)
	codeReviewStreams := cache.NewCodeReviewStreams(redisClient, logger)
	codeReviewStore.SetStreams(codeReviewStreams)
	codeReviewStore.SetLogger(logger)
	codeReviewSvc := codereviewsvc.NewService(codeReviewStore, codeReviewStore, sessionStore, jobStore, logger, codereviewsvc.Config{
		AppReviewerLogins: cfg.CodeReviewAppReviewerLogins,
		AliasLogins:       cfg.CodeReviewAliasLogins,
		TeamSlugs:         cfg.CodeReviewTeamSlugs,
	})
	codeReviewSvc.SetReviewStatusCommentJobs(jobStore)
	codeReviewSvc.SetGitHubTriggerStore(codeReviewStore)
	if prService != nil {
		codeReviewSvc.SetRetryDependencies(pullRequestStore, prService)
		codeReviewSvc.SetRetryCandidateStore(codeReviewStore)
		codeReviewSvc.SetScheduling(db.NewCodeReviewScheduleStore(pool), prService)
		codeReviewSvc.SetSandboxAdmission()
		codeReviewSvc.SetCodexCredentialBudget(cfg.CodeReviewCodexReviewsPerCredential)
		codeReviewSvc.SetSchedulingStreams(codeReviewStreams)
	}
	if shared.CodeReviewAdmissionEvidence != nil {
		shared.CodeReviewAdmissionEvidence.ConfigureAPI(codeReviewSvc)
	}
	codeReviewDisputeStore := db.NewCodeReviewDisputeStore(pool)
	codeReviewDisputeStore.SetJobStore(jobStore)
	codeReviewDisputeSvc := codereviewsvc.NewDisputeService(
		codeReviewDisputeStore,
		codeReviewStore,
		pullRequestStore,
		jobStore,
		llmClient,
		cfg.FrontendURL,
		logger,
		codereviewsvc.DisputeConfig{
			ReassessmentsEnabled:    cfg.CodeReviewDisputeReassessmentsEnabled,
			MaxActiveReassessments:  cfg.CodeReviewDisputeMaxActiveReassessments,
			IntakePerUntrustedLogin: cfg.CodeReviewDisputeUntrustedIntakePerLogin,
			IntakePerPullRequest:    cfg.CodeReviewDisputeUntrustedIntakePerPullRequest,
		},
	)
	codeReviewDisputeSvc.SetAuditEmitter(auditEmitter)
	codeReviewDisputeSvc.SetReviewRequestQueuer(codeReviewSvc)
	codeReviewDisputeSvc.SetFeedbackReleaser(pullRequestFeedbackStore)
	if prService != nil {
		codeReviewDisputeSvc.SetPullRequestSnapshotter(prService)
	}
	codeReviewTriggerSetupSvc := codereviewsvc.NewGitHubTriggerSetupService(codeReviewStore, repoStore, appUserAuthSvc, logger)
	codeReviewInsightStore := db.NewCodeReviewInsightStore(pool)
	if prService != nil {
		prService.SetCodeReviewInsightStore(codeReviewInsightStore)
	}
	webhookHandler.SetCodeReviewService(codeReviewSvc, pullRequestStore)
	webhookHandler.SetCodeReviewDisputeService(codeReviewDisputeSvc)
	sessionThreadFileEventStore := db.NewSessionThreadFileEventStore(pool)
	sessionViewStore := db.NewSessionViewStore(pool)
	pullRequestHandler := handlers.NewPullRequestHandler(prService)
	if prService != nil {
		pullRequestHandler.SetFeedbackService(prService)
	}
	codeReviewHandler := handlers.NewCodeReviewHandler(codeReviewStore, repoStore)
	codeReviewExportHandler := handlers.NewCodeReviewExportHandler(codereviewsvc.NewHistoricalExportService(db.NewCodeReviewExportStore(pool)))
	codeReviewHandler.SetContinuationCapabilities(cfg.CodeReviewAssessmentsEnabled, cfg.CodeReviewRechecksEnabled)
	codeReviewHandler.SetReviewHistoryCapability(cfg.CodeReviewHistoryEnabled)
	codeReviewHandler.SetRepositoryPolicyWritesCapability(cfg.CodeReviewRepositoryPolicyWritesEnabled)
	codeReviewHandler.SetAssessments(db.NewCodeReviewAssessmentStore(pool), db.NewCodeReviewRecheckStore(pool), pullRequestStore)
	codeReviewHandler.SetRetryService(codeReviewSvc)
	if prService != nil {
		// Bulk retry needs the candidate store and retry dependencies, which
		// are wired only with GitHub integration; otherwise the handler 503s.
		codeReviewHandler.SetBulkRetryService(codeReviewSvc)
	}
	codeReviewHandler.SetAuditEmitter(auditEmitter)
	codeReviewHandler.SetPolicyHistoryService(codereviewsvc.NewPolicyHistoryService(codeReviewStore, auditLogStore, logger))
	codeReviewHandler.SetGitHubTriggerSetupService(codeReviewTriggerSetupSvc)
	codeReviewHandler.SetDisputeService(codeReviewDisputeSvc)
	prHealthStreams := cache.NewPullRequestStreams(redisClient, logger)
	publicationIntentCoordinator := publicationintent.NewCoordinator(
		sessionStore,
		sessionChangesetStore,
		pullRequestStore,
		orgStore,
		userStore,
		sessionPublicationStore,
		jobStore,
		logger,
	)
	publicationIntentCoordinator.SetRepositoryStore(repoStore)
	publicationIntentCoordinator.SetAutomationPRIntentStores(db.NewAutomationRunStore(pool), db.NewSessionPRIntentStore(pool))
	publicationIntentCoordinator.SetPublicationEnabled(cfg.AgentPRPublicationEnabled)
	publicationIntentCoordinator.SetReviewEnabled(cfg.PrePRReviewEnabled)
	sessionHandler := handlers.NewSessionHandler(
		sessionStore,
		sessionLogStore,
		sessionQuestionStore,
		pullRequestStore,
		issueStore,
		repoStore,
		orgStore,
		jobStore,
		sessionMessageStore,
		sessionThreadStore,
		llmClient,
		logger,
	)
	// Per-target continuity (design doc 125): a session an automation
	// generation owns accepts no human turn.
	sessionHandler.SetAutomationOwnershipGuard(sessionStore)
	sessionHandler.SetChangesetStore(sessionChangesetStore)
	sessionHandler.SetPublicationStore(sessionPublicationStore)
	sessionHandler.SetViewStore(sessionViewStore)
	sessionHandler.SetIssueLinkStore(sessionIssueLinkStore)
	sessionHandler.SetIssueSnapshotStore(sessionIssueSnapshotStore)
	sessionHandler.SetSlackSessionLinkStore(slackSessionLinkStore)
	sessionHandler.SetReviewCommentStore(sessionReviewCommentStore)
	sessionHandler.SetReviewLoopStore(reviewLoopStore)
	sessionHandler.SetHumanInputRequestStore(sessionHumanInputStore)
	sessionHandler.SetCapabilityService(agentCapabilitySvc)
	sessionHandler.SetUserStore(userStore)
	// Policy remains visible while execution is killed; kill switches stop
	// side effects and never rewrite or hide customer settings.
	sessionHandler.SetPublicationPolicyEnabled(true)
	sessionHandler.SetPrePRReviewEnabled(true)
	sessionHandler.SetPublicationIntentCoordinator(publicationIntentCoordinator, true)
	sessionHandler.SetThreadInboxStore(threadInboxStore)
	sessionHandler.SetSessionSandboxHolderStore(sessionSandboxHolderStore)
	sessionHandler.SetTxStarter(pool)

	// Inbound-agent metrics. Constructed once and shared between the
	// linear.Service (so HandleAgentMilestone records milestone emits)
	// and the dispatcher (so webhook deliveries record). Failure here is
	// non-fatal; nil-safe RecordX helpers degrade to no-ops.
	linearAgentMetrics, err := metrics.NewLinearAgentMetrics()
	if err != nil {
		logger.Warn().Err(err).Msg("failed to register linear_agent metrics; continuing without dispatcher/writer metrics")
	}

	// Linear session-linking: detection, primary resolution + context
	// snapshotting, attachment/comment writes, state-sync transitions —
	// see design 62. Wired here so it's available to CreateManual; the
	// worker gets its own instance via buildServices in cmd/server/main.go.
	// Both call linear.Build so wiring stays in lockstep.
	linearService := linear.Build(linear.BuildDeps{
		Pool:               pool,
		Logger:             logger,
		Integrations:       integrationStore,
		IntegrationsWriter: integrationStore,
		Credentials:        credentialStore,
		CredentialsWriter:  credentialStore,
		Issues:             issueStore,
		Sessions:           sessionStore,
		IssueLinks:         sessionIssueLinkStore,
		Orgs:               orgStore,
		Jobs:               jobStore,
		OAuthClient: linear.OAuthClientCreds{
			ClientID:     cfg.LinearOAuthClientID,
			ClientSecret: cfg.LinearOAuthClientSecret,
		},
		AppBaseURL:   cfg.FrontendURL,
		AgentMetrics: linearAgentMetrics,
	})
	if sessionStreams != nil {
		// Republish session status on every link change so the detail view
		// re-fetches the enriched LinkedIssues without a manual reload.
		linearService.SetLinksChangedNotifier(func(ctx context.Context, orgID, sessionID uuid.UUID, _ string) {
			session, err := sessionStore.GetByID(ctx, orgID, sessionID)
			if err != nil {
				return
			}
			_ = sessionStreams.PublishStatus(ctx, &session)
		})
	}
	sessionHandler.SetLinearLinker(linearService)
	// Refresh-aware Linear tokens for the local agent gateway, same resolver
	// the sandbox env injection uses.
	cliToolsHandler.SetLinearTokenResolver(linearService)
	// Wire the inline team-key refresh hook so the Linear OAuth callback
	// can populate the allowlist synchronously before falling back to the
	// worker enqueue. See HandleLinearOAuthCallback for the two-tier
	// strategy.
	integrationHandler.SetLinearTeamKeyRefresher(linearService.RefreshTeamKeys)
	// Drop the in-process team-key cache as soon as the integration is
	// disconnected so post-disconnect session creates can't admit
	// bare-identifier matches via a stale cache.
	integrationHandler.SetLinearTeamKeyCacheInvalidator(linearService.InvalidateTeamKeyCache)
	// Auto-enable the inbound agent + auto-pick the org's only repo as the
	// default mapping when the OAuth callback grants agent scopes. Both are
	// idempotent and only apply when the admin hasn't already configured
	// the corresponding field — re-auth never clobbers an explicit choice.
	linearAgentBootstrap := linearAgentBootstrapAdapter{orgs: orgStore, repos: repoStore, logger: logger}
	integrationHandler.SetLinearAgentBootstrapper(linearAgentBootstrap.Bootstrap)
	sessionHandler.SetShutdownSignal(shutdownCh)
	sessionHandler.SetSnapshotStore(snapshotStore)
	sessionHandler.SetPRCredentialStore(userCredentialStore)
	sessionHandler.SetPRAuthCredentialChecker(appUserAuthSvc)
	sessionHandler.SetPRAuthFlow(cfg.CSRFSigningKey, cfg.FrontendURL)
	sessionHandler.SetStreams(sessionStreams)
	sessionHandler.SetMembershipStore(membershipStore)
	pullRequestHandler.SetStreams(prHealthStreams)
	pullRequestHandler.SetMembershipStore(membershipStore)
	codeReviewHandler.SetStreams(codeReviewStreams)
	codeReviewHandler.SetMembershipStore(membershipStore)
	if prService != nil {
		sessionHandler.SetPRTitleSyncer(prService)
	}
	threadSvc := threadservice.NewService(
		sessionThreadStore,
		sessionStore,
		sessionMessageStore,
		sessionLogStore,
		jobStore,
		logger,
	)
	threadSvc.SetThreadInboxStore(threadInboxStore, pool)
	threadSvc.SetThreadRuntimeStore(threadRuntimeStore)
	threadSvc.SetFileEventStore(sessionThreadFileEventStore)
	if threadCanceller != nil {
		threadSvc.SetCanceller(threadCanceller)
	}
	codeReviewSvc.SetThreadCanceller(threadSvc)
	threadSvc.SetOwnerLossOrchestrator(ownerloss.NewService(
		sessionStore,
		db.NewSessionExecutorStore(pool),
		jobStore,
		jobStore,
		logger,
	))
	// Wire review-comment resolution so SendThreadMessage can resolve
	// comments atomically with the message create — same invariant the
	// session-level SendMessage already enforces. Without this, the
	// "submitted comments stick around for the next turn" bug surfaces on
	// any session whose follow-up flows through a thread tab.
	threadSvc.SetReviewCommentResolver(pool, sessionReviewCommentStore)
	// Wire the question store so a follow-up sent to an awaiting_input
	// session via a thread tab flips the latest pending question to
	// 'answered' atomically with the message create — same invariant the
	// session-level handler maintains. Without this, question state
	// diverges from the resumed run on the thread surface.
	threadSvc.SetQuestionStore(sessionQuestionStore)
	// Wire durable human-input requests so a free-text answer sent through a
	// thread composer clears the pending request and passes its id into the
	// resumed agent run.
	threadSvc.SetHumanInputRequestStore(sessionHumanInputStore)
	transcriptStore := db.NewSessionTranscriptStore(pool)
	threadSvc.SetTranscriptStore(transcriptStore)
	sessionThreadHandler := handlers.NewSessionThreadHandler(threadSvc)
	sessionThreadHandler.SetChangesetStore(sessionChangesetStore)
	sessionThreadHandler.SetAuditEmitter(auditEmitter)
	sessionThreadHandler.SetLogger(logger)
	// Mirror sessionHandler.SetLinearLinker so Linear refs typed into a
	// thread tab follow-up get the same fail-soft mid-session linking the
	// legacy session surface already provides.
	sessionThreadHandler.SetLinearLinker(linearService)
	reviewLoopSvc := reviewloopservice.NewService(reviewLoopStore, reviewloopservice.RuntimeAdapter{
		Sessions: sessionStore,
		Threads:  threadSvc,
	})
	reviewLoopHandler := handlers.NewReviewLoopHandler(reviewLoopSvc, reviewLoopStore)
	priorityHandler := handlers.NewPriorityHandler(priorityScoreStore, complexityEstimateStore, jobStore)
	ingestionWebhookHandler := handlers.NewIngestionWebhookHandler(webhookDeliveryStore, integrationStore, credentialStore, ingestionSvc, logger)
	pagerDutyWebhookHandler := handlers.NewPagerDutyWebhookHandler(handlers.PagerDutyWebhookHandlerConfig{
		Webhooks:              webhookDeliveryStore,
		Integrations:          integrationStore,
		PagerDutyIntegrations: pagerDutyIntegrationStore,
		Credentials:           credentialStore,
		InboundEvents:         pagerDutyInboundEventStore,
		Jobs:                  jobStore,
		Incidents:             pagerDutyIncidentStore,
		IssueIngester:         ingestionSvc,
		IssueStatuses:         issueStore,
		Mappings:              pagerDutyServiceRepoMappingStore,
		Repositories:          repoStore,
		SessionStarter:        pagerDutySessionStarter,
		Metrics:               pagerDutyMetrics,
		RequireSecret:         cfg.Env == "production",
		Logger:                logger,
	})
	pagerDutyWebhookHandler.SetAuditEmitter(auditEmitter)
	// Reject unsigned webhook deliveries in production. Local dev keeps
	// the historical fail-open behavior so loopback test POSTs work
	// without configuring credentials.
	ingestionWebhookHandler.SetRequireSecret(cfg.Env == "production")
	// Shared per-OAuth-app HMAC secret for Linear. Used by the SaaS
	// deployment where one Linear OAuth app handles every workspace.
	// Self-hosted deployments leave this empty and store per-org
	// overrides on LinearConfig.WebhookSecret instead.
	ingestionWebhookHandler.SetGlobalLinearWebhookSecret(cfg.LinearWebhookSigningSecret)

	// Linear inbound-agent dispatcher. Wired here so HandleLinear can branch
	// AgentSessionEvent webhooks into the agent path. Behind the feature
	// flag — see cfg.LinearAgentEnabled. Settings loader resolves
	// org_settings.linear_agent.enabled per-org so a single org can opt
	// in even before the org-level default flips. ClientForOrg uses the
	// existing linear.Service credential resolution so the agent path
	// uses the same actor=app token the rest of the writes do. Metrics
	// recorder is shared with linearService.HandleAgentMilestone so a
	// single OTel meter sees both inbound dispatches and outbound emits.
	linearAgentSettingsView := db.LinearAgentSettingsView{Orgs: orgStore, Repos: repoStore}
	linearAgentDispatcher := handlers.NewLinearAgentDispatcher(handlers.LinearAgentDispatcherConfig{
		Logger:         logger,
		AgentSessions:  linearService.AgentSessionStore(),
		Activities:     linearService.AgentActivityStore(),
		Jobs:           jobStore,
		Metrics:        linearAgentMetrics,
		FeatureEnabled: cfg.LinearAgentEnabled,
		Credentials:    credentialStore,
		SettingsLoader: linearAgentSettingsView.LoadAgentSettings,
		ClientForOrg: func(ctx context.Context, orgID uuid.UUID) (linear.Client, error) {
			return linearService.ClientForOrg(ctx, orgID)
		},
	})
	if linearAgentDispatcher != nil {
		ingestionWebhookHandler.SetLinearAgentDispatcher(linearAgentDispatcher)
	}

	// Linear agent settings handler — exposes the team→repo mapping CRUD
	// and install-status surfaces consumed by the settings UI.
	linearAgentSettingsHandler := handlers.NewLinearAgentSettingsHandler(handlers.LinearAgentSettingsConfig{
		Mappings:      db.NewLinearTeamRepoMappingStore(pool),
		TeamKeys:      db.NewLinearTeamKeyStore(pool),
		Credentials:   credentialStore,
		Settings:      linearAgentSettingsView,
		AgentSessions: linearService.AgentSessionStore(),
		Activities:    linearService.AgentActivityStore(),
		Orgs:          linearAgentOrgWriterAdapter{orgs: orgStore, repos: repoStore},
		Logger:        logger,
	})
	credentialHandler := handlers.NewCredentialHandler(credentialStore)
	credentialHandler.SetSelfHeal(orgStore, cfg.SafeLLMEnv())
	previewSecretBundleHandler := handlers.NewPreviewSecretBundleHandler(previewSecretBundleStore)
	packageRegistryCredentialHandler := handlers.NewPackageRegistryCredentialHandler(packagecredentials.NewService(db.NewPackageRegistryCredentialStore(pool), cryptoSvc), auditEmitter)
	memoryHandler := handlers.NewMemoryHandler(memoryStore, reviewCommentStore)
	// Unified coding-credentials handler — see docs/design/future/65-unified-coding-credentials.md.
	codingCredentialHandler := handlers.NewCodingCredentialHandler(codingCredentialStore, orgStore)
	codingCredentialHandler.SetRateLimitChecker(codingcredentials.New(codingCredentialStore))
	var emailSender email.Sender
	if cfg.SMTPHost != "" && cfg.SMTPFrom != "" {
		emailSender = email.NewSMTPSender(email.SMTPConfig{
			Host:     cfg.SMTPHost,
			Port:     cfg.SMTPPort,
			Username: cfg.SMTPUsername,
			Password: cfg.SMTPPassword,
			From:     cfg.SMTPFrom,
		})
		logger.Info().Str("smtp_host", cfg.SMTPHost).Msg("SMTP email sender configured")
	}
	teamHandler := handlers.NewTeamHandler(userStore, membershipStore, authSessionStore, invitationStore, orgStore, cfg.FrontendURL, emailSender)
	teamHandler.SetGitHubHTTPClient(githubtelemetry.NewControlledHTTPClient(10*time.Second, logger, githubRateLimitController, "team_user_search"))
	teamHandler.SetRepositoryStore(repoStore)
	teamHandler.SetCLITokenStore(userCLITokenStore)
	orgDomainStore := db.NewOrganizationDomainStore(pool)
	orgDomainsHandler := handlers.NewOrgDomainsHandler(orgDomainStore, membershipStore, userStore, domains.NewVerifier())
	authHandler.SetOrgDomainStore(orgDomainStore)
	// emailSender may still be nil here (SMTP unset) — the verification flow
	// degrades to logged links rather than disabling itself.
	authHandler.SetEmailVerificationDeps(db.NewEmailVerificationStore(pool), emailSender)
	apiClientHandler := handlers.NewAPIClientHandler(apiClientStore, apiTokenStore)
	apiClientHandler.SetTxStarter(pool)
	apiClientHandler.SetLogger(logger)
	if cfg.GitHubAppID != 0 && cfg.GitHubAppPrivateKey != "" {
		ghSvc, err := ghservice.NewService(cfg.GitHubAppID, cfg.GitHubAppPrivateKey, logger)
		if err == nil {
			ghSvc.SetRateLimitController(githubRateLimitController, logger)
			teamHandler.SetGitHubIntegration(integrationStore, ghSvc)
		}
	}

	projectHandler := handlers.NewProjectHandler(projectStore, projectTaskStore, projectAttachmentStore, projectSpecStore)
	projectHandler.SetRepositoryStore(repoStore)

	automationStore := db.NewAutomationStore(pool)
	automationRunStore := db.NewAutomationRunStore(pool)
	automationEventTriggerStore := db.NewAutomationEventTriggerStore(pool)
	automationGoalImprovementStore := db.NewAutomationGoalImprovementStore(pool)
	automationHandler := handlers.NewAutomationHandler(automationStore, automationRunStore)
	automationHandler.SetJobStore(jobStore)
	automationHandler.SetEventTriggerStore(automationEventTriggerStore)
	automationHandler.SetRepositoryStore(repoStore)
	automationHandler.SetOrgStore(orgStore)
	automationHandler.SetCodingCredentialStore(codingCredentialStore)
	automationHandler.SetPool(pool)
	automationHandler.SetAutomationTargetStore(db.NewAutomationTargetStore(pool))
	automationHandler.SetCapabilityDependencies(agentCapabilityPolicyStore, agentCapabilitySvc)
	automationGoalImprovementService := automations.NewGoalImprovementService(automationGoalImprovementStore, automationStore, automationRunStore, sessionStore, jobStore, pool, llmClient)
	automationGoalImprovementService.SetAuditEmitter(auditEmitter)
	automationHandler.SetGoalImprovementService(automationGoalImprovementService)
	automationHandler.SetCanceller(canceller)
	automationHandler.SetLogger(logger)
	linearAutomationTriggerer := automations.NewLinearEventTriggerService(automationEventTriggerStore, automationStore, automationRunStore, jobStore, pool, logger)
	linearAutomationTriggerer.SetCapabilityResolver(agentCapabilitySvc)
	linearAutomationTriggerer.SetDefaultRepositoryResolver(linearAgentSettingsView)
	ingestionWebhookHandler.SetLinearAutomationTriggerer(linearAutomationTriggerer)

	prTemplateStore := db.NewPRTemplateStore(pool)
	githubStatusHandler := handlers.NewGitHubStatusHandler(
		userCredentialStore, orgStore,
		cfg.GitHubAppClientID, cfg.GitHubAppClientSecret,
		cfg.BaseURL, cfg.FrontendURL,
	)
	githubStatusHandler.SetPRAuthFlow(cfg.CSRFSigningKey)
	githubStatusHandler.SetAppUserAuth(appUserAuthSvc)

	// Wire user credential store and LLM client into PR service.
	if prService != nil {
		githubAutomationTriggerer := automations.NewGitHubEventTriggerService(automationStore, automationRunStore, jobStore, pool, logger)
		githubAutomationTriggerer.SetActions(db.NewAutomationActionStore(pool))
		githubAutomationTriggerer.SetCapabilityResolver(agentCapabilitySvc)
		githubAutomationTriggerer.SetLabelResolver(prService)
		githubAutomationTriggerer.SetTargetStores(db.NewAutomationTargetStore(pool), automationRunStore)
		prService.SetAutomationEventTriggerer(githubAutomationTriggerer)
		// The webhook path runs on this instance, so per-target continuity's
		// lifecycle notification is wired here, not only on the worker's.
		prService.SetAutomationTargetLifecycle(automations.NewTargetLifecycle(
			pool,
			db.NewAutomationTargetStore(pool),
			automations.NewTurnCompleter(pool, automationRunStore, db.NewAutomationTargetStore(pool), jobStore, logger),
			logger,
		))
		prService.SetSessionMessageStore(sessionMessageStore)
		prService.SetSessionThreadStore(sessionThreadStore)
		prService.SetSessionReviewLoopStore(reviewLoopStore)
		prService.SetAppUserAuth(appUserAuthSvc)
		prService.SetUserStore(userStore)
		prService.SetOrgStore(orgStore)
		prService.SetLLMClient(llmClient)
		prService.SetPRTemplateStore(prTemplateStore)
		prService.SetAuditEmitter(auditEmitter)
		prService.SetRedisClient(redisClient)
		prService.SetPullRequestStreams(prHealthStreams)
	}

	// Wire user credential store into auth handler for token storage on login.
	authHandler.SetUserCredentialStore(userCredentialStore)

	// Wire audit emitter into all handlers that perform state changes.
	authHandler.SetAuditEmitter(auditEmitter)
	integrationHandler.SetAuditEmitter(auditEmitter)
	pagerDutyIntegrationHandler.SetAuditEmitter(auditEmitter)
	organizationsHandler.SetAuditEmitter(auditEmitter)
	sessionHandler.SetAuditEmitter(auditEmitter)
	sessionHandler.SetAttributionStore(sessionAttributionStore)
	if canceller != nil {
		sessionHandler.SetCanceller(canceller)
	}
	teamHandler.SetAuditEmitter(auditEmitter)
	orgDomainsHandler.SetAuditEmitter(auditEmitter)
	apiClientHandler.SetAuditEmitter(auditEmitter)
	settingsHandler.SetAuditEmitter(auditEmitter)
	settingsHandler.SetLogger(logger)
	if orgSettingsInvalidator != nil {
		settingsHandler.SetOrgSettingsInvalidator(orgSettingsInvalidator)
		codingCredentialHandler.SetOrgSettingsInvalidator(orgSettingsInvalidator)
	}
	credentialHandler.SetAuditEmitter(auditEmitter)
	previewSecretBundleHandler.SetAuditEmitter(auditEmitter)
	projectHandler.SetAuditEmitter(auditEmitter)
	automationHandler.SetAuditEmitter(auditEmitter)
	projectAttachmentHandler := handlers.NewProjectAttachmentHandler(projectAttachmentStore, projectStore)
	projectSpecHandler := handlers.NewProjectSpecHandler(projectSpecStore, projectStore)
	projectAnalysisHandler := handlers.NewProjectAnalysisHandler(projectStore, projectSpecStore, projectAttachmentStore, projectTaskStore)
	codexAuthHandler := handlers.NewCodexAuthHandler(codexAuthSvc, logger)
	claudeCodeAuthHandler := handlers.NewClaudeCodeAuthHandler(claudeCodeAuthSvc, logger)
	referenceDocumentHandler := handlers.NewReferenceDocumentHandler(referenceDocumentStore, credentialStore)
	referenceDocumentHandler.SetAuditEmitter(auditEmitter)
	evalHandler := handlers.NewEvalHandler(evalTaskStore, evalRunStore, evalBatchStore, evalBootstrapStore, jobStore, pool)
	evalHandler.SetAuditEmitter(auditEmitter)
	evalHandler.SetSessionStore(sessionStore)
	evalHandler.SetDatasetStore(evalDatasetStore)
	evalHandler.SetReleaseGateStore(evalReleaseGateStore)
	evalHandler.SetRepositoryStore(repoStore)
	if prService != nil && sandboxProvider != nil {
		evalHandler.SetCandidateValidator(handlers.NewEvalCandidateValidator(repoStore, prService, sandboxProvider))
	}
	// Redis-backed pub/sub for the eval batch + bootstrap detail SSEs. nil
	// when redisClient is nil — handlers will return 503 and the frontend
	// will continue to fall back to its existing polling path.
	evalBatchStreams := cache.NewEvalBatchStreams(redisClient, logger)
	evalBootstrapStreams := cache.NewEvalBootstrapStreams(redisClient, logger)
	evalHandler.SetBatchStreams(evalBatchStreams)
	evalHandler.SetBootstrapStreams(evalBootstrapStreams)
	evalHandler.SetMembershipStore(membershipStore)
	auditLogHandler := handlers.NewAuditLogHandler(auditLogStore)
	sessionReviewCommentHandler := handlers.NewSessionReviewCommentHandler(sessionReviewCommentStore, sessionStore, logger)
	sessionReviewCommentHandler.SetAuditEmitter(auditEmitter)
	sessionReviewCommentHandler.SetMessageAndJobStores(sessionMessageStore, sessionThreadStore, jobStore)
	// Initialize the session-files snapshot cache so that file-context reads
	// keep working after the live container is torn down. The cache is
	// best-effort: a build error here is logged and the handler falls back
	// to its pre-Phase-6 behavior (NO_SANDBOX once the container is gone).
	var sessionFilesSnapshotCache *workspace.SnapshotCache
	if snapshotStore != nil && cfg.SessionFilesCacheDir != "" {
		sc, scErr := workspace.NewSnapshotCache(snapshotStore, cfg.SessionFilesCacheDir, cfg.SessionFilesCacheMaxBytes, logger)
		if scErr != nil {
			logger.Warn().Err(scErr).Str("cache_dir", cfg.SessionFilesCacheDir).Msg("failed to initialize session-files snapshot cache — snapshot fallback disabled")
		} else {
			sessionFilesSnapshotCache = sc
		}
	}
	var reviewBundleReader *reviewbundle.CachedReader
	if snapshotStore != nil {
		reviewBundleReader = reviewbundle.NewCachedReader(snapshotStore, reviewbundle.DefaultCacheBytes)
	}
	sessionComposerHandler := handlers.NewSessionComposerHandlerWithWorkspace(repoStore, sessionStore, prService, fileReader, sessionFilesSnapshotCache, redisClient, logger)
	sessionFileHandler := handlers.NewSessionFileHandler(sessionStore, repoStore, fileReader, sessionFilesSnapshotCache, reviewBundleReader, logger)

	// Preview system: inspector, snapshot cache, HMR watcher, manager, recycler, gateway.
	var previewInspector preview.PreviewInspector
	var inspectorCloser io.Closer // returned for graceful shutdown
	if (cfg.Mode == "worker" || cfg.Mode == "all") && cfg.ChromeWSURL != "" {
		// Convert env-friendly "{id}" placeholder to chromedp inspector's "{{.PreviewID}}" format.
		inspectorURLTemplate := strings.Replace(cfg.PreviewOriginTemplate, "{id}", "{{.PreviewID}}", 1) + "{{.Path}}"
		cdpInspector := preview.NewChromeDPInspector(preview.ChromeDPInspectorConfig{
			RemoteURL:          cfg.ChromeWSURL,
			PreviewURLTemplate: inspectorURLTemplate,
		}, logger)
		previewInspector = cdpInspector
		inspectorCloser = cdpInspector
	}

	var previewSnapshotCache *preview.SnapshotCache
	if (cfg.Mode == "worker" || cfg.Mode == "all") && cfg.PreviewSnapshotCacheDir != "" && snapshotExecutor != nil {
		var scErr error
		previewSnapshotCache, scErr = preview.NewSnapshotCache(preview.SnapshotCacheConfig{
			Store:        previewStore,
			Executor:     snapshotExecutor,
			Logger:       logger,
			WorkerNodeID: cfg.NodeID,
			CacheDir:     cfg.PreviewSnapshotCacheDir,
		})
		if scErr != nil {
			logger.Warn().Err(scErr).Msg("failed to initialize preview snapshot cache — caching disabled")
			previewSnapshotCache = nil
		}
	}

	var hmrWatcher *preview.HMRWatcher
	if previewInspector != nil && (cfg.Mode == "worker" || cfg.Mode == "all") && cfg.PreviewHMRBlobDir != "" {
		var hmrErr error
		hmrWatcher, hmrErr = preview.NewHMRWatcher(preview.HMRWatcherConfig{
			Inspector: previewInspector,
			Store:     previewStore,
			RuntimeStamper: preview.DBPreviewRuntimeRevisionStamper{
				PreviewStore: previewStore,
				SessionStore: sessionStore,
			},
			Logger:  logger,
			BlobDir: cfg.PreviewHMRBlobDir,
		})
		if hmrErr != nil {
			logger.Warn().Err(hmrErr).Msg("failed to initialize HMR watcher — auto-screenshot disabled")
			hmrWatcher = nil
		}
	}

	previewManager := preview.NewManager(preview.ManagerConfig{
		Store:                  previewStore,
		SessionStore:           sessionStore,
		OrgSettingsStore:       orgStore,
		Provider:               previewProvider,
		SandboxProvider:        sandboxProvider,
		Inspector:              previewInspector,
		SnapshotCache:          previewSnapshotCache,
		SecretResolver:         preview.NewPreviewSecretResolver(previewSecretBundleStore),
		AuditEmitter:           auditEmitter,
		HMRWatcher:             hmrWatcher,
		Logger:                 logger,
		WorkerNodeID:           cfg.NodeID,
		PreviewInternalBaseURL: cfg.PreviewInternalBaseURL,
		PreviewOriginTemplate:  cfg.PreviewOriginTemplate,
		MaxPerUser:             cfg.PreviewMaxPerUser,
		MaxPerOrg:              cfg.PreviewMaxPerOrg,
		MaxPerWorker:           cfg.PreviewMaxPerWorker,
		PreviewIdleTimeout:     cfg.PreviewIdleTimeout,
	})

	recycleWorker := preview.NewRecycleWorker(preview.RecycleWorkerConfig{
		Manager: previewManager,
		Logger:  logger,
	})
	if cfg.Mode == "worker" || cfg.Mode == "all" {
		recycleWorker.Start()
		cleanupWorker := preview.NewCleanupWorker(preview.CleanupWorkerConfig{
			Manager:     previewManager,
			Logger:      logger,
			IdleTimeout: cfg.PreviewIdleTimeout,
		})
		cleanupWorker.Start()
	} else {
		recycleWorker = nil
	}

	workerSelector := preview.NewWorkerSelectorWithOptions(nodeStore, previewStore, preview.WorkerSelectorOptions{
		MaxPreviewsPerWorker: cfg.PreviewMaxPerWorker,
		PreferredRegion:      cfg.NodeRegion,
	})
	previewRPCSecrets := cfg.PreviewRPCSecrets
	if len(previewRPCSecrets) == 0 && strings.TrimSpace(cfg.SessionSecret) != "" {
		previewRPCSecrets = []string{cfg.SessionSecret}
	}
	previewRPCKeyring, err := auth.NewPreviewTokenKeyring(previewRPCSecrets)
	if err != nil {
		logger.Warn().Err(err).Msg("preview RPC keyring is not configured; preview worker RPC will be unavailable")
		previewRPCKeyring = auth.PreviewTokenKeyring{}
	}
	workerClient := preview.NewWorkerPreviewClientWithKeyring(previewRPCKeyring)
	settingsHandler.SetStaticEgressWorkerChecker(workerSelector)

	// Preview gateway (separate HTTP listener for <id>.preview.* origins).
	// gwSrv is stored so callers can shut it down gracefully.
	var gwSrv *http.Server
	if cfg.PreviewGatewayPort > 0 && cfg.Mode != "worker" {
		gw := gateway.NewGateway(gateway.GatewayConfig{
			Store:                 previewStore,
			Manager:               previewManager,
			WorkerSelector:        workerSelector,
			HMRWatcher:            hmrWatcher,
			Logger:                logger,
			AppOrigin:             cfg.FrontendURL,
			CookieSecret:          []byte(cfg.SessionSecret),
			PreviewTokenKeyring:   previewRPCKeyring,
			PreviewOriginTemplate: cfg.PreviewOriginTemplate,
		})
		addr := fmt.Sprintf(":%d", cfg.PreviewGatewayPort)
		logger.Info().Str("addr", addr).Msg("starting preview gateway")
		gwSrv = &http.Server{Addr: addr, Handler: gw, ReadHeaderTimeout: 10 * time.Second}
		// Use a listener to detect port-in-use errors synchronously before
		// returning from NewRouter, rather than silently failing in a goroutine.
		gwListener, listenErr := net.Listen("tcp", addr)
		if listenErr != nil {
			return nil, nil, nil, nil, nil, fmt.Errorf("preview gateway listen on %s: %w", addr, listenErr)
		}
		go func() {
			if gwErr := gwSrv.Serve(gwListener); gwErr != nil && gwErr != http.ErrServerClosed {
				logger.Error().Err(gwErr).Msg("preview gateway failed")
			}
		}()
		reachabilityMonitor := preview.NewReachabilityMonitor(preview.ReachabilityMonitorConfig{
			Store:  previewStore,
			Logger: logger,
		})
		go reachabilityMonitor.Start(contextFromShutdown(shutdownCh))
	}

	previewHandler := handlers.NewPreviewHandler(previewManager, previewStore, sessionStore, repoStore, fileReader, sandboxProvider, snapshotStore, logger)
	previewVerificationHandler := handlers.NewPreviewVerificationHandler(db.NewPreviewVerificationRunStore(pool))
	var browserInspector preview.SessionBrowserInspector
	if resolved, ok := previewInspector.(preview.SessionBrowserInspector); ok {
		browserInspector = resolved
	}
	previewHandler.SetBrowserSessionService(preview.NewBrowserSessionService(previewBrowserSessionStore, browserInspector, previewManager))
	branchPreviewHandler := handlers.NewBranchPreviewHandler(previewStore, repoStore, prService, previewManager, cfg.FrontendURL, cfg.PreviewOriginTemplate)
	previewHandler.SetAutomationOwnershipGuard(sessionStore)
	sessionReviewCommentHandler.SetAutomationOwnershipGuard(sessionStore)
	previewHandler.SetAuditEmitter(auditEmitter)
	branchPreviewHandler.SetAuditEmitter(auditEmitter)
	previewHandler.SetJobStore(jobStore)
	previewHandler.SetWorkerRuntime(workerSelector, workerClient, cfg.NodeID)
	previewHandler.SetStaticEgressRuntime(orgStore, agent.ResolveStaticEgressRuntimeConfig(cfg.StaticEgressPublicIP))
	branchPreviewHandler.SetWorkerRuntime(jobStore, workerSelector)
	branchPreviewHandler.SetSessionPreviewRestarter(previewHandler)
	branchPreviewHandler.SetPreviewCachePrewarm(cfg.PreviewCachePrewarmEnabled, cfg.PreviewCachePrewarmPriority)
	branchPreviewHandler.SetStaticEgressSettings(orgStore, cfg.StaticEgressPublicIP)
	branchPreviewHandler.SetAPITokenStore(previewAPITokenStore)
	sessionHandler.SetWorkerRuntime(workerSelector, workerClient, cfg.NodeID)
	previewHandler.SetSandboxCapacityGate(sandboxCapacity)
	internalPreviewHandler := handlers.NewInternalPreviewHandlerWithKeyring(previewHandler, previewManager, cfg.NodeID, previewRPCKeyring, logger)
	internalPreviewHandler.SetSessionCancelRuntime(sessionStore, canceller)
	previewStopper := preview.NewWorkerStopper(previewStore, workerSelector, workerClient, cfg.NodeID, previewManager)
	branchPreviewHandler.SetStopper(previewStopper)
	if prService != nil {
		prService.SetPreviewTeardown(previewStore, previewStopper)
		prService.SetAutoPreviewStarter(branchPreviewHandler)
		prService.SetPreviewOriginTemplate(cfg.PreviewOriginTemplate)
	}

	// Upload store: use S3 if configured, otherwise fall back to local filesystem.
	var uploadStore storage.UploadStore
	if cfg.UploadS3Bucket != "" {
		awsCfg, awsErr := awsconfig.LoadDefaultConfig(context.Background(),
			awsconfig.WithRegion(cfg.UploadS3Region),
		)
		if awsErr != nil {
			logger.Warn().Err(awsErr).Msg("failed to load AWS config for upload S3 — falling back to file uploads")
			uploadStore = storage.NewFileUploadStore(cfg.UploadStorageDir, uploadFilesURLPrefix)
		} else {
			s3Client := s3.NewFromConfig(awsCfg)
			uploadStore = storage.NewS3UploadStore(s3Client, cfg.UploadS3Bucket, cfg.UploadS3Prefix)
			logger.Info().Str("bucket", cfg.UploadS3Bucket).Str("prefix", cfg.UploadS3Prefix).Msg("upload S3 store configured")
		}
	} else {
		uploadStore = storage.NewFileUploadStore(cfg.UploadStorageDir, uploadFilesURLPrefix)
	}
	if prService != nil && automationActionTokens != nil {
		visualEvidence := codereviewsvc.NewVisualEvidenceService(prService, codeReviewStore, repoStore, automationActionTokens, uploadStore, logger)
		codeReviewSubmitter := codereviewsvc.NewGitHubSubmitter(
			automationActionTokens,
			codereviewsvc.WithGitHubSubmitterHTTPClient(githubtelemetry.NewControlledHTTPClient(15*time.Second, logger, githubRateLimitController, "code_review")),
		)
		inputCapture := codereviewsvc.NewAssessmentInputCaptureService(codeReviewStore, pullRequestStore, repoStore, orgStore, prService, visualEvidence, codeReviewSubmitter)
		inputCapture.SetExternalContextResolver(agent.CodeReviewExternalContextResolver{Credentials: credentialStore, Orgs: orgStore, GitHubTools: true, SessionTools: cfg.BaseURL != "" && cfg.SessionSecret != ""})
		if checker, ok := automationActionTokens.(interface {
			IsActiveTeamMember(context.Context, int64, string, string, string) (bool, error)
		}); ok {
			inputCapture.SetAuthorTeamMembershipChecker(checker)
		}
		codeReviewSvc.SetAssessmentContinuation(inputCapture, cfg.CodeReviewAssessmentsEnabled && cfg.CodeReviewRechecksEnabled)
	}
	previewHandler.SetUploadStore(uploadStore)
	uploadHandler := handlers.NewUploadHandler(uploadStore)
	uploadHandler.SetMembershipStore(membershipStore)

	r := chi.NewRouter()

	// Common middleware shared by both public/API routes and worker preview RPC.
	r.Use(chiMiddleware.RequestID)
	r.Use(middleware.LogContext(logger))
	r.Use(middleware.Logging(logger, sentryReporter))
	r.Use(middleware.Recoverer(logger, sentryReporter))
	r.Use(middleware.CORS(cfg.CORSAllowedOrigins))
	r.Use(middleware.Metrics)

	// Public routes (no auth)
	r.Get("/healthz", healthHandler.Healthz)
	r.Get("/readyz", healthHandler.Readyz)
	r.Handle("/metrics", promhttp.Handler())
	if cfg.Mode == "worker" || cfg.Mode == "all" {
		r.Get("/internal/preview/auth-check", internalPreviewHandler.AuthCheck)
		r.Post("/internal/sessions/{sessionID}/cancel", internalPreviewHandler.CancelSession)
		r.Post("/internal/preview/start", internalPreviewHandler.StartPreview)
		r.Post("/internal/preview/stop-session", internalPreviewHandler.StopActivePreviewForSession)
		r.Post("/internal/preview/{previewID}/stop", internalPreviewHandler.StopPreview)
		r.Post("/internal/preview/{previewID}/soft-restart", internalPreviewHandler.SoftRestartPreview)
		r.Post("/internal/preview/{previewID}/recycle", internalPreviewHandler.RecyclePreview)
		r.Post("/internal/preview/{previewID}/screenshot", internalPreviewHandler.CaptureScreenshot)
		r.Post("/internal/preview/{previewID}/observe", internalPreviewHandler.Observe)
		r.Post("/internal/preview/{previewID}/act", internalPreviewHandler.Act)
		r.Post("/internal/preview/{previewID}/human-act", internalPreviewHandler.HumanAct)
		r.Post("/internal/preview/{previewID}/inspect", internalPreviewHandler.InspectElement)
		r.Get("/internal/preview/{previewID}/console", internalPreviewHandler.ReadConsole)
		r.Post("/internal/preview/{previewID}/interact", internalPreviewHandler.ExecuteInteraction)
		r.Post("/internal/preview/{previewID}/multi-viewport", internalPreviewHandler.CaptureMultiViewport)
		r.Post("/internal/preview/{previewID}/visual-diff", internalPreviewHandler.ComputeVisualDiff)
		r.Post("/internal/preview/{previewID}/assert", internalPreviewHandler.RunAssertions)
		r.HandleFunc("/internal/preview/{previewID}/proxy", internalPreviewHandler.Proxy)
		r.HandleFunc("/internal/preview/{previewID}/proxy/*", internalPreviewHandler.Proxy)
	}

	apiRoutes := chi.NewRouter()
	apiRoutes.Use(middleware.MaxBodySizeForPaths(middleware.DefaultMaxBodyBytes, map[string]int64{
		uploadAPIPath: uploadMaxRequestBodyBytes,
	})) // 1MB default request body limit; uploads allow a 10MB file plus multipart overhead.
	apiRoutes.Use(middleware.RateLimit(middleware.DefaultRateLimitConfig()))

	apiRoutes.Group(func(r chi.Router) {
		// CLI distribution routes (no auth — fetched by `curl | sh` and the
		// CLI's update command, not the JSON API client). Served outside
		// /api/v1 except for the version endpoint; the production Caddyfile
		// routes /install* and /download/* to this server explicitly.
		cliDistHandler := handlers.NewCLIDistributionHandler(cfg.BaseURL, cfg.CLIDistDir, cfg.CLIMinSupportedVersion)
		r.Get("/install.sh", cliDistHandler.InstallScript)
		r.Get("/install/{join_token}", cliDistHandler.InstallScript)
		r.Get("/download/143-tools/checksums.txt", cliDistHandler.Checksums)
		r.Get("/download/143-tools/{os}/{arch}", cliDistHandler.DownloadBinary)
		r.Get("/api/v1/cli/version", cliDistHandler.Version)

		// Webhook routes (no auth — called by external services, signature verified per-provider)
		r.Route("/api/v1/webhooks", func(r chi.Router) {
			r.Post("/github", webhookHandler.HandleGitHub)
			r.Post("/sentry", ingestionWebhookHandler.HandleSentry)
			r.Post("/linear", ingestionWebhookHandler.HandleLinear)
			r.Post("/pagerduty", pagerDutyWebhookHandler.Handle)
			r.Post("/pagerduty/start-session", pagerDutyWebhookHandler.HandleStartSessionAction)
		})

		// Internal API routes (token-based auth — called by sandbox agents)
		internalIssueHandler := handlers.NewInternalIssueHandler(issueStore, sessionStore, jobStore, orgStore, cfg.SessionSecret, logger)
		internalPullRequestHandler := handlers.NewInternalPullRequestHandler(sessionStore, pullRequestStore, jobStore, cfg.SessionSecret, logger)
		internalPullRequestHandler.SetChangesetStore(sessionChangesetStore)
		internalPullRequestHandler.SetThreadStore(sessionThreadStore)
		internalPullRequestHandler.SetAuditEmitter(auditEmitter)
		internalPullRequestHandler.SetPublicationIntentCoordinator(publicationIntentCoordinator)
		if prService != nil {
			internalPullRequestHandler.SetPullRequestUpdater(prService)
		}
		internalSessionTabsHandler := handlers.NewInternalSessionTabsHandler(threadSvc, sessionStore, orgStore, cfg.SessionSecret, logger)
		internalAutomationHandler := handlers.NewInternalAutomationHandler(automationHandler, sessionStore, automationStore, cfg.SessionSecret)
		internalSlackMessageHandler := handlers.NewInternalSlackMessageHandler(sessionStore, slackInstallationStore, credentialStore, db.NewSlackOutboundMessageStore(pool), cfg.SessionSecret, logger)
		internalEvalHandler := handlers.NewInternalEvalHandler(evalBootstrapStore, sessionStore, cfg.SessionSecret, logger)
		internalAutomationGoalImprovementHandler := handlers.NewInternalAutomationGoalImprovementHandler(automationGoalImprovementService, sessionStore, cfg.SessionSecret, logger)
		internalAgentCapabilitiesHandler := handlers.NewInternalAgentCapabilitiesHandler(agentCapabilitySvc, sessionStore, cfg.SessionSecret)
		internalAgentPreviewHandler := handlers.NewInternalAgentPreviewHandler(previewHandler, sessionStore, cfg.SessionSecret, logger)
		internalSessionHistoryHandler := handlers.NewInternalSessionHistoryHandler(sessionHistoryStore, sessionStore, sessionMessageStore, cfg.SessionSecret)
		internalCodeReviewHandler := handlers.NewInternalCodeReviewHandler(codeReviewStore, sessionStore, cfg.SessionSecret)
		internalCodeReviewHandler.SetPolicyCapabilities(codeReviewHandler.PolicyCapabilities)
		internalCodeReviewHandler.SetAuditEmitter(auditEmitter)
		internalCodeReviewHistoryHandler := handlers.NewInternalCodeReviewHistoryHandler(db.NewCodeReviewHistoryStore(pool), sessionStore, cfg.SessionSecret)
		internalChangesetHandler := handlers.NewInternalChangesetHandler(sessionStore, sessionHandler, cfg.SessionSecret)
		internalSessionTabsHandler.SetAuditEmitter(auditEmitter)
		// Every internal route names its tool so the per-target allowlist
		// (design doc 125) is enforced server-side on every call.
		toolGate := handlers.NewInternalToolGate(cfg.SessionSecret)
		automationActions := automationactions.New(db.NewAutomationActionStore(pool), automationactions.NewProviders(automationActionTokens, credentialStore, ingestion.NewSlackAPIClient(logger),
			automationactions.WithGitHubAppIdentity(cfg.GitHubAppID, cfg.GitHubAppSlug),
			automationactions.WithGitHubHTTPClient(githubtelemetry.NewControlledHTTPClient(4*time.Second, logger, githubRateLimitController, "automation_action"))), logger)
		automationActionHandler := handlers.NewInternalAutomationActionHandler(sessionStore, automationActions, cfg.SessionSecret)
		r.Route("/api/v1/internal", func(r chi.Router) {
			r.Get("/sessions/{id}/preview", toolGate.Require("preview:status", internalAgentPreviewHandler.Status))
			r.Post("/sessions/{id}/preview/ensure", toolGate.Require("preview:ensure", internalAgentPreviewHandler.Ensure))
			r.Post("/sessions/{id}/preview/update", toolGate.Require("preview:update", internalAgentPreviewHandler.Update))
			r.Post("/sessions/{id}/preview/restart", toolGate.Require("preview:restart", internalAgentPreviewHandler.Restart))
			r.Delete("/sessions/{id}/preview", toolGate.Require("preview:stop", internalAgentPreviewHandler.Stop))
			r.Post("/sessions/{id}/preview/observe", toolGate.Require("preview:observe", internalAgentPreviewHandler.Observe))
			r.Post("/sessions/{id}/preview/act", toolGate.Require("preview:act", internalAgentPreviewHandler.Act))
			r.Get("/sessions/{id}/preview/control", toolGate.Require("preview:control", internalAgentPreviewHandler.BrowserControl))
			r.Post("/sessions/{id}/preview/control/request-handoff", toolGate.Require("preview:request_handoff", internalAgentPreviewHandler.RequestHumanHandoff))
			r.Post("/sessions/{id}/preview/screenshot", toolGate.Require("preview:screenshot", internalAgentPreviewHandler.Screenshot))
			r.Get("/sessions/{id}/preview/console", toolGate.Require("preview:console", internalAgentPreviewHandler.Console))
			r.Post("/sessions/{id}/preview/inspect", toolGate.Require("preview:inspect", internalAgentPreviewHandler.Inspect))
			r.Post("/sessions/{id}/preview/interact", toolGate.Require("preview:interact", internalAgentPreviewHandler.Interact))
			r.Post("/sessions/{id}/preview/multi-viewport", toolGate.Require("preview:multi_viewport", internalAgentPreviewHandler.MultiViewport))
			r.Post("/sessions/{id}/preview/visual-diff", toolGate.Require("preview:visual_diff", internalAgentPreviewHandler.VisualDiff))
			r.Post("/sessions/{id}/preview/assert", toolGate.Require("preview:assert", internalAgentPreviewHandler.Assert))
			r.Post("/issues", toolGate.Require("issue:create", internalIssueHandler.Create))
			r.Post("/session/pr", toolGate.Require("pr:create", internalPullRequestHandler.Create))
			r.Patch("/session/pr", toolGate.Require("pr:update", internalPullRequestHandler.Update))
			r.Post("/sessions/{sessionID}/pr", toolGate.Require("pr:create", internalPullRequestHandler.Create))
			r.Patch("/sessions/{sessionID}/pr", toolGate.Require("pr:update", internalPullRequestHandler.Update))
			r.Get("/sessions/{id}/changesets", toolGate.Require("changesets:list", internalChangesetHandler.List))
			r.Get("/sessions/{id}/changesets/split-status", toolGate.Require("changesets:status", internalChangesetHandler.Status))
			r.Post("/sessions/{id}/changesets", toolGate.Require("changesets:create", internalChangesetHandler.Create))
			r.Post("/sessions/{id}/changesets/{changeset_id}/materialize", toolGate.Require("changesets:materialize", internalChangesetHandler.Materialize))
			r.Post("/sessions/{id}/changesets/{changeset_id}/publish", toolGate.Require("changesets:publish", internalChangesetHandler.Publish))
			r.Post("/sessions/{id}/changesets/publish-stack", toolGate.Require("changesets:publish_stack", internalChangesetHandler.PublishStack))
			r.Post("/sessions/{id}/changesets/{changeset_id}/restack-descendants", toolGate.Require("changesets:restack", internalChangesetHandler.Restack))
			r.Post("/sessions/{id}/changesets/{changeset_id}/import-remote", toolGate.Require("changesets:import_remote", internalChangesetHandler.ImportRemote))
			r.Post("/sessions/{id}/changesets/{changeset_id}/confirm-restack", toolGate.Require("changesets:confirm_restack", internalChangesetHandler.ConfirmRestack))
			r.Post("/sessions/{id}/changesets/verify", toolGate.Require("changesets:verify", internalChangesetHandler.Verify))
			r.Get("/sessions/{id}/changesets/diff", toolGate.Require("changesets:diff", internalChangesetHandler.Diff))
			r.Post("/automation/actions", toolGate.Require("automation:execute-action", automationActionHandler.Request))
			r.Post("/automation/actions/resume", toolGate.Require("automation:execute-action", automationActionHandler.Resume))
			r.Get("/automation/actions", toolGate.Require("automation:action-status", automationActionHandler.Status))
			r.Post("/slack/messages", toolGate.Require("slack:send", internalSlackMessageHandler.Send))
			r.Post("/automations", toolGate.Require("automation:create", internalAutomationHandler.Create))
			r.Patch("/automations/{id}", toolGate.Require("automation:update", internalAutomationHandler.Update))
			r.Post("/automations/{id}/run", toolGate.Require("automation:run", internalAutomationHandler.RunNow))
			r.Post("/automations/{id}/pause", toolGate.Require("automation:pause", internalAutomationHandler.Pause))
			r.Post("/automations/{id}/resume", toolGate.Require("automation:resume", internalAutomationHandler.Resume))
			r.Post("/eval/candidates", toolGate.Require("eval:add", internalEvalHandler.AddCandidate))
			r.Post("/evals/bootstrap/{bootstrap_run_id}/candidates", toolGate.Require("eval:add", internalEvalHandler.AddCandidate))
			r.Post("/automation-goal-improvements/{improvement_id}/complete", toolGate.Require("automation-goal-improvement:complete", internalAutomationGoalImprovementHandler.Complete))
			r.Get("/agent-capabilities/effective", toolGate.Require("capability:list", internalAgentCapabilitiesHandler.Effective))
			r.Post("/agent-capabilities/requests", toolGate.Require("capability:request", internalAgentCapabilitiesHandler.Request))
			r.Get("/session-history/search", toolGate.Require("session-history:search", internalSessionHistoryHandler.Search))
			r.Get("/session-history/{session_id}", toolGate.Require("session-history:get", internalSessionHistoryHandler.Get))
			r.Get("/session-history/{session_id}/threads/{thread_id}/messages", toolGate.Require("session-history:messages", internalSessionHistoryHandler.Messages))
			r.Get("/code-reviews", toolGate.Require("code-review-history:list", internalCodeReviewHandler.List))
			r.Get("/code-reviews/policy", toolGate.Require("code-review-history:policy", internalCodeReviewHandler.Policy))
			r.Get("/code-reviews/repository-policy", toolGate.Require("code-review-history:policy", internalCodeReviewHandler.RepositoryPolicy))
			r.Put("/code-reviews/policy", toolGate.Require("code-review-history:update_policy", internalCodeReviewHandler.UpdatePolicy))
			r.Get("/code-reviews/policies/{policy_id}", toolGate.Require("code-review-history:policy", internalCodeReviewHandler.PolicyByID))
			r.Get("/code-reviews/{session_id}", toolGate.Require("code-review-history:get", internalCodeReviewHandler.Get))
			r.Get("/code-review-history/prior-rounds", toolGate.Require("code-review-history:prior-rounds", internalCodeReviewHistoryHandler.List))
			r.Get("/code-review-history/prior-rounds/{session_id}", toolGate.Require("code-review-history:prior-round", internalCodeReviewHistoryHandler.Get))
			r.Get("/code-review-history/prior-rounds/{session_id}/threads/{thread_id}/messages", toolGate.Require("code-review-history:prior-messages", internalCodeReviewHistoryHandler.Messages))
			r.Get("/session-tabs", toolGate.Require("session-tabs:list", internalSessionTabsHandler.List))
			r.Post("/session-tabs", toolGate.Require("session-tabs:create", internalSessionTabsHandler.Create))
			r.Get("/session-tabs/{thread_id}", toolGate.Require("session-tabs:get", internalSessionTabsHandler.Get))
			r.Get("/session-tabs/{thread_id}/messages", toolGate.Require("session-tabs:messages", internalSessionTabsHandler.Messages))
			r.Post("/session-tabs/{thread_id}/messages", toolGate.Require("session-tabs:send", internalSessionTabsHandler.SendMessage))
		})

		// Public team routes (token-based, no auth). AcceptInvitation looks the
		// token up server-side, so it's the same brute-force shape as the
		// authenticated ClaimInvitation endpoint: rate-limit it on the same
		// 10/min-per-IP budget. ClaimRateLimit's user-bucket branch is skipped
		// for anonymous callers (no user in context), so it degrades to the IP
		// bucket only — exactly the guarantee this public route needs.
		r.With(middleware.ClaimRateLimit(10)).Post("/api/v1/team/invitations/accept", teamHandler.AcceptInvitation)

		// CLI code-for-token exchange. Deliberately OUTSIDE the CSRF-wrapped
		// auth group: the CLI has no CSRF cookie/header, and the one-time
		// code + verifier binding is a strictly stronger anti-forgery
		// guarantee than the double-submit cookie. Same 10/min brute-force
		// budget as the invitation endpoints — each request names an opaque
		// code the server looks up.
		r.With(middleware.ClaimRateLimit(10)).Post("/api/v1/auth/cli/exchange", authHandler.CLIExchange)

		// Auth routes (no auth). CSRF still wraps this group so safe public
		// auth reads warm the double-submit cookie before email login/register.
		r.Group(func(r chi.Router) {
			r.Use(middleware.CSRF(cfg.CSRFSigningKey, logger))
			r.Get("/api/v1/auth/providers", authHandler.Providers)
			r.Get("/api/v1/auth/github/login", authHandler.Login)
			r.Get("/api/v1/auth/github/callback", authHandler.Callback)
			// CLI browser-login entry point: stores the loopback port /
			// challenge / join cookies and chains into the GitHub Login
			// redirect above.
			r.Get("/api/v1/auth/cli/start", authHandler.CLIStart)
			r.Get("/api/v1/auth/google/login", authHandler.GoogleLogin)
			r.Get("/api/v1/auth/google/callback", authHandler.GoogleCallback)
			r.Post("/api/v1/auth/register", authHandler.Register)
			r.Post("/api/v1/auth/login", authHandler.EmailLogin)
			// Public: the verification link may be opened on a device with
			// no session; the single-use token is the credential. Shares the
			// claim endpoints' rate limit — same token-guessing surface.
			r.With(middleware.ClaimRateLimit(10)).Post("/api/v1/auth/email-verifications/confirm", authHandler.ConfirmEmailVerification)
		})

		// Slack callbacks are public from the session-cookie perspective and
		// authenticate with Slack's request signature before any payload routing.
		r.Post("/api/v1/webhooks/slack/events", slackbotHandler.Events)
		r.Post("/api/v1/webhooks/slack/commands", slackbotHandler.Commands)
		r.Post("/api/v1/webhooks/slack/interactions", slackbotHandler.Interactions)

		// Protected routes (authenticated)
		r.Group(func(r chi.Router) {
			r.Use(middleware.Auth(middleware.AuthStores{
				Sessions:         authSessionStore,
				Users:            userStore,
				Memberships:      membershipStore,
				PreviewAPITokens: previewAPITokenStore,
				APITokens:        apiTokenStore,
				UserCLITokens:    userCLITokenStore,
				Audit:            auditEmitter,
			}, []byte(cfg.CSRFSigningKey), logger))
			r.Use(middleware.CLIVersionGate(cfg.CLIMinSupportedVersion))
			r.Use(middleware.LogContext(logger))
			r.Use(externalAPIRateLimiter.Middleware())
			r.Use(middleware.ExternalAPIIdempotency(apiIdempotencyStore, logger))
			r.Use(middleware.CSRF(cfg.CSRFSigningKey, logger))

			// Zero-membership-safe endpoints: a user whose only membership was
			// just revoked still needs to load /auth/me to see the empty state,
			// Logout to drop the session, and POST /invitations/claim to redeem
			// a fresh invite. These routes intentionally do NOT go through
			// OrgContext (which 403s on uuid.Nil) or RequireRole (which 403s on
			// empty active role).
			r.Get("/api/v1/auth/me", authHandler.Me)
			r.Get("/api/v1/application-config", applicationConfigHandler.Get)
			r.Post("/api/v1/session-activity-events", applicationConfigHandler.RecordSessionActivityEvent)
			r.Patch("/api/v1/auth/me/settings", authHandler.UpdateSettings)
			// Memberships is zero-membership-safe for the same reason /auth/me
			// is: a user whose only org was just revoked still needs to see the
			// empty list so the switcher can render an invite-me state rather
			// than a 403 spinner.
			r.Get("/api/v1/auth/memberships", authHandler.Memberships)
			r.Post("/api/v1/auth/active-org", authHandler.SetActiveOrg)
			r.Post("/api/v1/auth/logout", authHandler.Logout)
			// Self-service CLI token management (list devices, revoke).
			// Zero-membership-safe: a user removed from their last org must
			// still be able to see and kill their own CLI credentials, and
			// `143-tools logout` must work for them.
			r.Get("/api/v1/auth/cli-tokens", authHandler.ListCLITokens)
			r.Delete("/api/v1/auth/cli-tokens/{id}", authHandler.RevokeCLIToken)
			// GitHub App setup callbacks are validated against a signed setup
			// intent inside the handler. Keep them outside OrgContext so a
			// stale active org in another tab cannot block linking to the
			// intended org recorded in the state token.
			r.Get("/api/v1/integrations/github/callback", integrationHandler.HandleGitHubOAuthCallback)
			r.Get("/api/v1/integrations/github/installed", integrationHandler.HandleGitHubAppInstalled)
			// Available to any authenticated user (no RequireRole) — an invited
			// user may not yet have a role in the target org when they claim.
			// Rate-limited per-IP and per-user at 10/minute: the endpoint is a
			// natural brute-force target because each request names an opaque
			// token the server looks up, so tightening beyond the default 20 rps
			// IP limit forces any enumeration attempt into detectable territory.
			r.With(middleware.ClaimRateLimit(10)).Post("/api/v1/invitations/claim", authHandler.ClaimInvitation)

			// In-app pending-invitation surface (org switcher dot + dropdown
			// section). Sits alongside /invitations/claim outside the
			// OrgContext block because invitations span organizations and
			// matter most to users with no usable active org (e.g. a fresh
			// signup or someone removed from their last org). The mutation
			// routes share the claim endpoint's 10/min ClaimRateLimit since
			// they are equivalent brute-force surfaces — the URL names a
			// specific invitation row that the server validates against the
			// session's email/github_login.
			r.Get("/api/v1/invitations/pending", authHandler.ListPendingInvitations)
			r.With(middleware.ClaimRateLimit(10)).Post("/api/v1/invitations/{id}/accept", authHandler.AcceptInvitationByID)
			r.With(middleware.ClaimRateLimit(10)).Post("/api/v1/invitations/{id}/decline", authHandler.DeclineInvitationByID)

			// Domain-based joinable-workspace surface ("Join Acme — your
			// domain is verified"). Same placement rationale as the pending
			// invitations routes: spans orgs and must work for users with
			// zero memberships. Join shares the claim rate limit — it is the
			// same shape of brute-force surface (caller names a target org,
			// server re-validates eligibility against the session's
			// provider-verified email domain).
			r.Get("/api/v1/orgs/joinable", orgDomainsHandler.ListJoinable)
			r.With(middleware.ClaimRateLimit(10)).Post("/api/v1/orgs/{id}/join", orgDomainsHandler.Join)

			// Resend the email-verification link to the caller's own
			// address. Tight limit: each call sends an email, so the
			// budget is "user mashing resend", not bulk traffic.
			r.With(middleware.ClaimRateLimit(3)).Post("/api/v1/auth/email-verifications", authHandler.SendEmailVerification)

			// Creating a new org is zero-membership-safe for the same reason the
			// other routes in this block are: a user whose only membership was
			// just revoked must be able to create a fresh org to recover, and
			// OrgContext would 403 them before they could. Rate-limited 5/hour
			// per user and per IP to cap spam: a human creates maybe one org per
			// onboarding, so a bucket any larger is just room for scripted abuse.
			// The prune goroutine inside the limiter runs for the life of the
			// process; context.Background() is the right lifetime here.
			r.With(middleware.CreateOrgRateLimit(context.Background(), 5)).Post("/api/v1/organizations", organizationsHandler.Create)

			// Read-only routes (all roles: admin, builder, member, viewer)
			r.Group(func(r chi.Router) {
				r.Use(middleware.OrgContext)
				r.Use(middleware.RequireRole("admin", "builder", "member", "viewer"))

				r.Get("/api/v1/version", healthHandler.Version)
				r.Get("/api/v1/code-reviews", codeReviewHandler.List)
				r.Get("/api/v1/code-reviews/export", codeReviewExportHandler.Export)
				r.Get("/api/v1/code-reviews/export/{id}", codeReviewExportHandler.Status)
				r.Get("/api/v1/code-reviews/stats", codeReviewHandler.Stats)
				r.Get("/api/v1/code-reviews/analytics", codeReviewHandler.Analytics)
				r.Get("/api/v1/code-reviews/stream", codeReviewHandler.StreamUpdates)
				r.Get("/api/v1/code-reviews/prompt-examples", codeReviewHandler.PromptExamples)
				r.Post("/api/v1/code-reviews/policy-events", codeReviewHandler.PolicyEvent)
				r.Get("/api/v1/code-reviews/{id}", codeReviewHandler.Get)
				r.Get("/api/v1/code-reviews/{id}/evidence", codeReviewHandler.Evidence)
				r.Get("/api/v1/code-review-assessments/{id}", codeReviewHandler.GetAssessment)
				r.Get("/api/v1/code-review-assessments/{id}/evidence", codeReviewHandler.AssessmentEvidence)
				r.Get("/api/v1/code-review-policies", codeReviewHandler.GetPolicy)
				r.Get("/api/v1/code-review-targets", codeReviewHandler.ListPendingSchedules)
				r.Get("/api/v1/pull-requests/{id}/code-review", codeReviewHandler.GetSchedule)
				r.Get("/api/v1/code-review-github-trigger", codeReviewHandler.GetGitHubTrigger)
				r.Get("/api/v1/code-review-github-triggers", codeReviewHandler.ListGitHubTriggers)

				// GitHub connection status for PR authorship
				r.Get("/api/v1/users/me/github-status", githubStatusHandler.GetStatus)

				// Personal and resolved credential views
				r.Get("/api/v1/settings/credentials/personal", handlers.LegacyCredentialsGone)
				r.Get("/api/v1/settings/credentials/resolved", handlers.LegacyCredentialsGone)
				r.Get("/api/v1/settings/credentials/team", handlers.LegacyCredentialsGone)
				// Unified coding-credentials reads are safe for every org role:
				// personal/resolved reads are scoped to the caller, and org rows
				// are the same read-only fallback metadata already shown on
				// settings pages.
				r.Get("/api/v1/coding-credentials", codingCredentialHandler.List)
				r.Get("/api/v1/coding-credentials/stack-settings", codingCredentialHandler.GetStackSettings)

				r.Get("/api/v1/repositories", repoHandler.List)
				r.Get("/api/v1/repositories/summary", repoHandler.Summary)
				r.Get("/api/v1/repositories/{id}", repoHandler.Get)
				r.Get("/api/v1/repositories/{id}/branches", repoHandler.ListBranches)
				r.Get("/api/v1/repositories/{id}/preview-secret-bundles", previewSecretBundleHandler.List)
				r.Get("/api/v1/repositories/{id}/preview-secret-bundles/{name}", previewSecretBundleHandler.Get)
				r.Get("/api/v1/preview-secret-bundles/{id}", previewSecretBundleHandler.GetByID)
				r.Get("/api/v1/session-composer/files", sessionComposerHandler.ListFileMentions)
				r.Get("/api/v1/session-composer/slash-commands", sessionComposerHandler.ListSlashCommands)
				r.Get("/api/v1/session-composer/slash-commands/details", sessionComposerHandler.GetSlashCommandDetail)
				r.Get("/api/v1/integrations", integrationHandler.ListIntegrations)
				r.Get("/api/v1/integrations/pagerduty", pagerDutyIntegrationHandler.List)
				r.Get("/api/v1/integrations/pagerduty/mappings", pagerDutyIntegrationHandler.ListMappings)
				r.Get("/api/v1/integrations/pagerduty/incidents", pagerDutyIntegrationHandler.ListIncidents)
				r.Get("/api/v1/integrations/pagerduty/incidents/{incident_id}", pagerDutyIntegrationHandler.GetIncident)
				r.Get("/api/v1/issues", issueHandler.List)
				r.Get("/api/v1/issues/{id}", issueHandler.Get)
				r.Get("/api/v1/issues/{id}/priority", priorityHandler.GetPriorityScore)
				r.Get("/api/v1/issues/{id}/complexity", priorityHandler.GetComplexity)
				r.Get("/api/v1/priority-scores", priorityHandler.ListPriorityScores)
				r.Get("/api/v1/memories/*", memoryHandler.ListByRepo)
				r.Get("/api/v1/review-comments", memoryHandler.ListComments)
				r.Get("/api/v1/sessions", sessionHandler.List)
				r.Get("/api/v1/sessions/counts", sessionHandler.Counts)
				r.Get("/api/v1/sessions/{id}", sessionHandler.Get)
				r.Get("/api/v1/sessions/{id}/changesets", sessionHandler.ListChangesets)
				r.Get("/api/v1/sessions/{id}/changesets/split-status", sessionHandler.GetChangesetSplitStatus)
				r.Get("/api/v1/sessions/{id}/diff", sessionHandler.GetDiff)
				r.Get("/api/v1/sessions/{id}/logs", sessionHandler.GetLogs)
				r.Get("/api/v1/sessions/{id}/logs/stream", sessionHandler.StreamLogs)
				r.Get("/api/v1/sessions/{id}/logs/{log_id}", sessionHandler.GetLogDetail)
				r.Get("/api/v1/sessions/{id}/pr", sessionHandler.GetPullRequest)
				r.Get("/api/v1/sessions/{id}/questions", sessionHandler.ListQuestions)
				r.Get("/api/v1/sessions/{id}/human-input-requests", sessionHandler.ListHumanInputRequests)
				r.Get("/api/v1/sessions/{id}/messages", sessionHandler.ListMessages)
				r.Get("/api/v1/sessions/{id}/timeline", sessionHandler.GetTimeline)
				r.Get("/api/v1/sessions/{id}/threads", sessionThreadHandler.ListThreads)
				r.Get("/api/v1/sessions/{id}/threads/{tid}", sessionThreadHandler.GetThread)
				r.Get("/api/v1/sessions/{id}/threads/{tid}/messages", sessionThreadHandler.GetThreadMessages)
				r.Get("/api/v1/sessions/{id}/threads/{tid}/logs", sessionThreadHandler.GetThreadLogs)
				r.Get("/api/v1/sessions/{id}/threads/{tid}/transcript", sessionThreadHandler.GetThreadTranscript)
				r.Get("/api/v1/sessions/{id}/threads/{tid}/inbox/recoverable", sessionThreadHandler.ListRecoverableInboxEntries)
				r.Get("/api/v1/sessions/{id}/thread-file-events", sessionThreadHandler.ListThreadFileEvents)
				r.Get("/api/v1/sessions/{id}/review-loops", reviewLoopHandler.List)
				r.Get("/api/v1/sessions/{id}/review-loops/{loop_id}", reviewLoopHandler.Get)
				r.Get("/api/v1/sessions/{id}/review-comments", sessionReviewCommentHandler.List)
				r.Get("/api/v1/sessions/{id}/usage", usageHandler.ListBySession)
				r.Get("/api/v1/usage", usageHandler.GetSummary)
				r.Get("/api/v1/previews", branchPreviewHandler.List)
				r.Get("/api/v1/previews/current", branchPreviewHandler.ListCurrent)
				r.Get("/api/v1/previews/current/{preview_group_id}", branchPreviewHandler.GetCurrent)
				r.Get("/api/v1/previews/current/{preview_group_id}/history", branchPreviewHandler.CurrentHistory)
				r.Get("/api/v1/previews/configs", branchPreviewHandler.GetConfigOptions)
				r.Get("/api/v1/previews/links/{link_type}/*", branchPreviewHandler.ResolveLink)
				r.Get("/api/v1/previews/github/{owner}/{repo}/pull/{number}", branchPreviewHandler.GetPullRequest)
				r.Get("/api/v1/previews/{preview_id}", branchPreviewHandler.Get)
				r.Get("/api/v1/sessions/{id}/preview", previewHandler.GetPreview)
				r.Get("/api/v1/sessions/{id}/preview/logs", previewHandler.GetLogs)
				r.Get("/api/v1/sessions/{id}/preview/services", previewHandler.GetServices)
				r.Get("/api/v1/sessions/{id}/preview/console", previewHandler.ReadConsole)
				r.Post("/api/v1/sessions/{id}/preview/watch", previewHandler.WatchBrowser)
				r.Get("/api/v1/sessions/{id}/preview/control", previewHandler.GetBrowserControl)
				r.Get("/api/v1/sessions/{id}/preview/snapshots", previewHandler.GetSnapshots)
				r.Get("/api/v1/sessions/{id}/preview/verifications", previewVerificationHandler.ListBySession)
				r.Get("/api/v1/previews/{preview_id}/console", previewHandler.ReadConsole)
				r.Get("/api/v1/previews/{preview_id}/services", previewHandler.GetServices)
				r.Get("/api/v1/previews/{preview_id}/snapshots", previewHandler.GetSnapshots)
				r.Get("/api/v1/pull-requests/stream", pullRequestHandler.StreamUpdates)
				r.Get("/api/v1/pull-requests/{id}/health", pullRequestHandler.GetHealth)
				r.Get("/api/v1/pull-requests/{id}/feedback-follow-through", pullRequestHandler.GetFeedbackFollowThrough)
				r.Get("/api/v1/repos/{owner}/{repo}/preview/detect", previewHandler.DetectReadiness)
				r.Get(uploadFilesRoutePattern, uploadHandler.ServeUpload)
				r.Get("/api/v1/sessions/{id}/files", sessionFileHandler.ListFiles)
				r.Get("/api/v1/sessions/{id}/files/content", sessionFileHandler.GetFileContent)
				r.Get("/api/v1/sessions/{id}/files/context", sessionFileHandler.GetFileContext)
				r.Get("/api/v1/sessions/{id}/composer/files", sessionComposerHandler.ListSessionFileMentions)
				r.Get("/api/v1/settings", settingsHandler.Get)
				r.Get("/api/v1/settings/network", settingsHandler.GetNetworkStatus)
				r.Get("/api/v1/settings/runtime/status", settingsHandler.GetRuntimeStatus)
				r.Get("/api/v1/settings/llm-defaults", settingsHandler.GetLLMDefaults)
				r.Get("/api/v1/settings/llm-models", settingsHandler.GetLLMModels)
				r.Get("/api/v1/settings/opencode-models", settingsHandler.GetOpenCodeModels)
				r.Get("/api/v1/agent-capabilities", agentCapabilitiesHandler.Catalog)
				r.Get("/api/v1/settings/agent/capabilities", agentCapabilitiesHandler.GetSessionDefault)
				// Automations (read-only)
				r.Get("/api/v1/automations", automationHandler.List)
				r.Get("/api/v1/automations/{id}", automationHandler.Get)
				r.Get("/api/v1/automations/{id}/runs", automationHandler.ListRuns)
				r.Get("/api/v1/automations/{id}/runs/{rid}", automationHandler.GetRun)
				r.Get("/api/v1/automations/{id}/stats", automationHandler.Stats)
				r.Get("/api/v1/automations/{id}/capabilities", agentCapabilitiesHandler.GetAutomationPolicy)
				r.Get("/api/v1/automations/{id}/event-triggers", automationHandler.ListEventTriggers)
				r.Get("/api/v1/automations/{id}/goal-improvements", automationHandler.ListGoalImprovements)
				r.Get("/api/v1/automations/goal-improvements/{improvement_id}", automationHandler.GetGoalImprovement)

				r.Get("/api/v1/projects", projectHandler.List)
				r.Get("/api/v1/projects/{id}", projectHandler.Get)
				r.Get("/api/v1/projects/{id}/attachments", projectAttachmentHandler.List)
				r.Get("/api/v1/projects/{id}/specs", projectSpecHandler.List)
				r.Get("/api/v1/projects/{id}/specs/{specId}", projectSpecHandler.Get)
				r.Get("/api/v1/reference-documents", referenceDocumentHandler.List)
				r.Get("/api/v1/reference-documents/{docId}", referenceDocumentHandler.Get)
				r.Get("/api/v1/reference-documents/{docId}/versions", referenceDocumentHandler.ListVersions)
				r.Get("/api/v1/reference-context-set-pins", referenceDocumentHandler.ListDocumentSetPins)
				r.Get("/api/v1/reference-context-set-pins/{pinId}", referenceDocumentHandler.GetDocumentSetPin)

			})

			// Builder workflow routes. Builders can create and iterate on work,
			// plus manage their personal coding-agent/auth setup, but they do not
			// inherit the broader member settings/repo/project mutation surface.
			r.Group(func(r chi.Router) {
				r.Use(middleware.OrgContext)
				r.Use(middleware.RequireRole("admin", "builder", "member"))
				r.Post("/api/v1/code-reviews/export/{id}/release", codeReviewExportHandler.Release)

				// Local agent gateway: tool list + server-proxied execution for
				// `143-tools mcp serve` and local CLI tool calls. Builder-tier
				// like the rest of the create-and-iterate surface; viewers
				// cannot reach integration write tools.
				r.Get("/api/v1/cli/tools", cliToolsHandler.ListTools)
				r.Post("/api/v1/cli/tools/invoke", cliToolsHandler.Invoke)

				// Coding-agents config reads. Builders and members can view what's
				// configured (so /settings/agent renders read-only when needed);
				// org-scope mutations stay admin-only.
				r.Get("/api/v1/settings/coding-auths", handlers.LegacyCredentialsGone)
				r.Get("/api/v1/settings/codex-auth/subscriptions", codexAuthHandler.List)
				r.Get("/api/v1/settings/claude-code-auth/subscriptions", claudeCodeAuthHandler.List)

				// Codex / Claude OAuth subscription flows. Org-scope writes are
				// admin-gated inside each handler (see resolveOAuthScope);
				// personal-scope writes are available to builders and members
				// because they target the caller's own credential rows. Routing
				// both into the builder workflow group lets a single endpoint
				// serve both cases — the handler decides based on the request's
				// scope param.
				r.Post("/api/v1/settings/codex-auth/initiate", codexAuthHandler.Initiate)
				r.Get("/api/v1/settings/codex-auth/status", codexAuthHandler.Status)
				r.Post("/api/v1/settings/codex-auth/disconnect", codexAuthHandler.DisconnectAll) // legacy compat
				r.Delete("/api/v1/settings/codex-auth/subscriptions/{id}", codexAuthHandler.DisconnectByPath)

				r.Post("/api/v1/settings/claude-code-auth/initiate", claudeCodeAuthHandler.Initiate)
				r.Post("/api/v1/settings/claude-code-auth/complete", claudeCodeAuthHandler.Complete)
				r.Post("/api/v1/settings/claude-code-auth/oauth-token", claudeCodeAuthHandler.StoreOAuthToken)
				r.Post("/api/v1/settings/claude-code-auth/disconnect", claudeCodeAuthHandler.DisconnectAll) // legacy compat
				r.Delete("/api/v1/settings/claude-code-auth/subscriptions/{id}", claudeCodeAuthHandler.DisconnectByPath)

				// Unified coding-credentials writes. Personal-scope mutations live
				// in this group because they target the requester's own credentials
				// and do not require admin privileges for builders or members. The
				// handler enforces "admin only when scope=org" via
				// resolveScopeFromBody; per-row Move and bulk Reorder both rely on
				// that gate, so both can sit here without allowing non-admins to
				// reorder the org stack.
				// See docs/design/future/65-unified-coding-credentials.md.
				r.Post("/api/v1/coding-credentials", codingCredentialHandler.Create)
				r.Post("/api/v1/coding-credentials/{id}/check-rate-limit", codingCredentialHandler.CheckRateLimit)
				r.Post("/api/v1/coding-credentials/{id}/retry-rate-limit", codingCredentialHandler.RetryRateLimit)
				r.Patch("/api/v1/coding-credentials/{id}", codingCredentialHandler.Update)
				r.Delete("/api/v1/coding-credentials/{id}", codingCredentialHandler.Delete)
				r.Patch("/api/v1/coding-credentials/{id}/move", codingCredentialHandler.Move)
				r.Patch("/api/v1/coding-credentials/reorder", codingCredentialHandler.Reorder)
				r.Patch("/api/v1/coding-credentials/stack-settings", codingCredentialHandler.UpdateStackSettings)

				// Personal credential management
				r.Put("/api/v1/settings/credentials/personal/{provider}", handlers.LegacyCredentialsGone)
				r.Delete("/api/v1/settings/credentials/personal/{provider}", handlers.LegacyCredentialsGone)
				r.Get("/api/v1/users/me/external-identities", integrationHandler.ListMyExternalIdentities)
				r.Delete("/api/v1/users/me/external-identities/{id}", integrationHandler.DeleteMyExternalIdentity)
				r.With(middleware.ClaimRateLimit(10)).Post("/api/v1/integrations/external-user-link-claims/{token}/claim", integrationHandler.ClaimExternalUserLink)
				r.Post("/api/v1/integrations/slack/user-links/me", integrationHandler.LinkSlackUserMe)
				r.Delete("/api/v1/integrations/slack/user-links/me", integrationHandler.UnlinkSlackUserMe)

				// GitHub connection for user-authored PRs
				r.Get("/api/v1/users/me/github/connect", githubStatusHandler.StartConnect)
				r.Get("/api/v1/users/me/github/callback", githubStatusHandler.HandleConnectCallback)
				r.Post("/api/v1/users/me/github/disconnect", githubStatusHandler.Disconnect)

				r.Post("/api/v1/issues/{id}/fix", sessionHandler.TriggerFix)
				r.Post(uploadAPIPath, uploadHandler.Upload)

				r.Post("/api/v1/sessions/{id}/view", sessionHandler.RecordView)
				r.Post("/api/v1/sessions", sessionHandler.CreateExternal)
				r.Post("/api/v1/sessions/manual", sessionHandler.CreateManual)
				r.Post("/api/v1/sessions/{id}/questions/{qid}/answer", sessionHandler.AnswerQuestion)
				r.Post("/api/v1/sessions/{id}/human-input-requests/{request_id}/answer", sessionHandler.AnswerHumanInputRequest)
				r.Post("/api/v1/sessions/{id}/human-input-requests/{request_id}/cancel", sessionHandler.CancelHumanInputRequest)
				r.Post("/api/v1/sessions/{id}/messages", sessionHandler.SendMessage)
				// Renaming a session also syncs the linked GitHub PR title.
				r.Patch("/api/v1/sessions/{id}", sessionHandler.Update)
				r.Post("/api/v1/sessions/{id}/title/regenerate", sessionHandler.RegenerateTitle)
				r.Post("/api/v1/sessions/{id}/end", sessionHandler.EndSession)
				r.Post("/api/v1/sessions/{id}/retry", sessionHandler.RetrySession)
				r.Post("/api/v1/sessions/{id}/cancel", sessionHandler.CancelSession)
				r.Post("/api/v1/sessions/{id}/archive", sessionHandler.ArchiveSession)
				r.Post("/api/v1/sessions/{id}/unarchive", sessionHandler.UnarchiveSession)
				r.Post("/api/v1/sessions/{id}/threads", sessionThreadHandler.CreateThread)
				r.Patch("/api/v1/sessions/{id}/threads/{tid}", sessionThreadHandler.UpdateThread)
				r.Post("/api/v1/sessions/{id}/threads/{tid}/archive", sessionThreadHandler.ArchiveThread)
				r.Post("/api/v1/sessions/{id}/threads/{tid}/messages", sessionThreadHandler.SendThreadMessage)
				r.Post("/api/v1/sessions/{id}/threads/{tid}/end", sessionThreadHandler.EndThread)
				r.Post("/api/v1/sessions/{id}/threads/{tid}/cancel", sessionThreadHandler.CancelThread)
				r.Post("/api/v1/sessions/{id}/threads/{tid}/inbox/{entry_id}/retry", sessionThreadHandler.RetryInboxEntry)
				r.Post("/api/v1/sessions/{id}/threads/{tid}/fork", sessionThreadHandler.ForkThread)
				r.Post("/api/v1/sessions/{id}/threads/{tid}/revert", sessionThreadHandler.RevertThread)
				r.Post("/api/v1/sessions/{id}/review-loops", reviewLoopHandler.Start)
				r.Post("/api/v1/sessions/{id}/review-loops/{loop_id}/cancel", reviewLoopHandler.Cancel)
				r.Post("/api/v1/sessions/{id}/review-comments", sessionReviewCommentHandler.Create)
				r.Post("/api/v1/previews", branchPreviewHandler.Create)
				r.Post("/api/v1/previews/current/{preview_group_id}/stop", branchPreviewHandler.StopCurrent)
				r.Post("/api/v1/previews/current/{preview_group_id}/restart", branchPreviewHandler.RestartCurrent)
				r.Post("/api/v1/previews/current/{preview_group_id}/start-latest", branchPreviewHandler.StartLatestCurrent)
				r.Post("/api/v1/previews/{preview_id}/stop", branchPreviewHandler.Stop)
				r.Post("/api/v1/previews/{preview_id}/restart", branchPreviewHandler.Restart)
				r.Post("/api/v1/previews/{preview_id}/start-latest", branchPreviewHandler.StartLatest)
				r.Post("/api/v1/previews/{preview_id}/bootstrap", branchPreviewHandler.MintBootstrapToken)
				r.Post("/api/v1/sessions/{id}/preview", previewHandler.StartPreview)
				r.Delete("/api/v1/sessions/{id}/preview", previewHandler.StopPreview)
				r.Post("/api/v1/sessions/{id}/preview/ensure", previewHandler.EnsurePreview)
				r.Post("/api/v1/sessions/{id}/preview/restart", previewHandler.RestartPreview)
				r.Post("/api/v1/sessions/{id}/preview/update", previewHandler.UpdatePreview)
				r.Post("/api/v1/sessions/{id}/preview/bootstrap", previewHandler.MintBootstrapToken)
				r.Patch("/api/v1/sessions/{id}/preview/lifetime", previewHandler.SetLifetime)
				r.Post("/api/v1/sessions/{id}/preview/screenshot", previewHandler.CaptureScreenshot)
				r.Post("/api/v1/sessions/{id}/preview/observe", previewHandler.Observe)
				r.Post("/api/v1/sessions/{id}/preview/act", previewHandler.Act)
				r.Post("/api/v1/sessions/{id}/preview/control/acquire", previewHandler.AcquireHumanControl)
				r.Post("/api/v1/sessions/{id}/preview/control/return", previewHandler.ReturnAgentControl)
				r.Post("/api/v1/sessions/{id}/preview/control/request-handoff", previewHandler.RequestHumanHandoff)
				r.Post("/api/v1/sessions/{id}/preview/control/act", previewHandler.HumanAct)
				r.Post("/api/v1/sessions/{id}/preview/inspect", previewHandler.InspectElement)
				r.Post("/api/v1/sessions/{id}/preview/interact", previewHandler.ExecuteInteraction)
				r.Post("/api/v1/sessions/{id}/preview/multi-viewport", previewHandler.CaptureMultiViewport)
				r.Post("/api/v1/sessions/{id}/preview/visual-diff", previewHandler.ComputeVisualDiff)
				r.Post("/api/v1/sessions/{id}/preview/assert", previewHandler.RunAssertions)
				r.Post("/api/v1/previews/{preview_id}/screenshot", previewHandler.CaptureScreenshot)
				r.Post("/api/v1/previews/{preview_id}/observe", previewHandler.Observe)
				r.Post("/api/v1/previews/{preview_id}/act", previewHandler.Act)
				r.Post("/api/v1/previews/{preview_id}/inspect", previewHandler.InspectElement)
				r.Post("/api/v1/previews/{preview_id}/interact", previewHandler.ExecuteInteraction)
				r.Post("/api/v1/previews/{preview_id}/multi-viewport", previewHandler.CaptureMultiViewport)
				r.Post("/api/v1/previews/{preview_id}/visual-diff", previewHandler.ComputeVisualDiff)
				r.Post("/api/v1/previews/{preview_id}/assert", previewHandler.RunAssertions)
				r.Post("/api/v1/sessions/{id}/preview/design-feedback", previewHandler.SubmitDesignFeedback)
				r.Post("/api/v1/sessions/{id}/review-comments/send", sessionReviewCommentHandler.SendToAgent)
				r.Patch("/api/v1/sessions/{id}/review-comments/{commentId}", sessionReviewCommentHandler.Update)
				r.Delete("/api/v1/sessions/{id}/review-comments/{commentId}", sessionReviewCommentHandler.Delete)

			})

			// PR shipping routes. Builders may create PRs only through handler-
			// enforced org guardrails such as the pre-PR review requirement.
			r.Group(func(r chi.Router) {
				r.Use(middleware.OrgContext)
				r.Use(middleware.RequireRole("admin", "builder", "member"))

				r.Post("/api/v1/sessions/{id}/pr", sessionHandler.CreatePR)
				r.Post("/api/v1/sessions/{id}/changesets", sessionHandler.CreateChangeset)
				r.Post("/api/v1/sessions/{id}/changesets/split", sessionHandler.InitializeChangesetSplit)
				r.Patch("/api/v1/sessions/{id}/changesets/{changeset_id}", sessionHandler.UpdateChangeset)
				r.Put("/api/v1/sessions/{id}/changesets/{changeset_id}/split-paths", sessionHandler.ReplaceChangesetSplitPaths)
				r.Post("/api/v1/sessions/{id}/changesets/{changeset_id}/materialize", sessionHandler.MaterializeChangeset)
				r.Post("/api/v1/sessions/{id}/changesets/{changeset_id}/publish", sessionHandler.PublishChangeset)
				r.Post("/api/v1/sessions/{id}/changesets/publish-stack", sessionHandler.PublishChangesetStack)
				r.Post("/api/v1/sessions/{id}/changesets/{changeset_id}/restack-descendants", sessionHandler.RestackChangesetDescendants)
				r.Post("/api/v1/sessions/{id}/changesets/{changeset_id}/import-remote", sessionHandler.ImportChangesetRemote)
				r.Post("/api/v1/sessions/{id}/changesets/{changeset_id}/confirm-restack", sessionHandler.ConfirmChangesetRestack)
				r.Post("/api/v1/sessions/{id}/changesets/verify", sessionHandler.VerifyChangesetSplit)
				r.Put("/api/v1/sessions/{id}/changesets/split-omissions", sessionHandler.ReplaceChangesetSplitOmissions)
				r.Post("/api/v1/sessions/{id}/changesets/accept-split", sessionHandler.AcceptChangesetSplit)
				r.Put("/api/v1/sessions/{id}/changesets/order", sessionHandler.ReorderChangesets)
				r.Post("/api/v1/sessions/{id}/changesets/{changeset_id}/fold", sessionHandler.FoldChangeset)
				r.Post("/api/v1/sessions/{id}/branch", sessionHandler.CreateBranch)
				r.Post("/api/v1/sessions/{id}/pr/push", sessionHandler.PushChangesToPR)
			})

			// Member settings / operations routes. Builders do not inherit this
			// broader org-management surface; PR shipping lives in the guarded
			// route group above.
			r.Group(func(r chi.Router) {
				r.Use(middleware.OrgContext)
				r.Use(middleware.RequireRole("admin", "member"))

				r.Patch("/api/v1/repositories/{id}", repoHandler.Update)
				r.Post("/api/v1/code-reviews/{id}/retry", codeReviewHandler.Retry)
				r.Post("/api/v1/pull-requests/{id}/code-review/requests", codeReviewHandler.RequestReviewNow)
				r.Patch("/api/v1/pull-requests/{id}/code-review", codeReviewHandler.PauseSchedule)
				r.Post("/api/v1/code-reviews/{id}/disputes", codeReviewHandler.CreateDispute)
				r.Get("/api/v1/code-reviews/{id}/disputes", codeReviewHandler.ListSessionDisputes)
				r.Post("/api/v1/code-review-disputes/{id}/escalate", codeReviewHandler.EscalateDispute)
				r.Post("/api/v1/repositories/{id}/disconnect", repoHandler.Disconnect)
				r.Post("/api/v1/repositories/{id}/reconnect", repoHandler.Reconnect)

				// Team roster read — sits in the admin+member group (not the
				// all-roles read group) so viewers and builders cannot enumerate
				// org members.
				r.Get("/api/v1/team/members", teamHandler.ListMembers)

				// Eval reads — admin+member only so viewers/builders cannot
				// enumerate eval tasks or runs. Eval writes are gated even more
				// tightly (admin-only) further down.
				r.Get("/api/v1/evals/tasks", evalHandler.ListTasks)
				r.Get("/api/v1/evals/tasks/{id}", evalHandler.GetTask)
				r.Get("/api/v1/evals/tasks/{id}/runs", evalHandler.ListRuns)
				r.Get("/api/v1/evals/runs/{runId}", evalHandler.GetRun)
				r.Get("/api/v1/evals/batch", evalHandler.ListBatches)
				r.Get("/api/v1/evals/batch/{batchId}", evalHandler.GetBatch)
				r.Get("/api/v1/evals/batch/{batchId}/stream", evalHandler.StreamBatchUpdates)
				r.Get("/api/v1/evals/bootstrap/candidates", evalHandler.GetBootstrapCandidates)
				r.Get("/api/v1/evals/bootstrap/{runId}/stream", evalHandler.StreamBootstrapUpdates)
				r.Get("/api/v1/evals/datasets", evalHandler.ListDatasets)
				r.Get("/api/v1/evals/release-gates", evalHandler.ListReleaseGates)

				r.Post("/api/v1/pull-requests/{id}/repair/fix-tests", pullRequestHandler.FixTests)
				r.Patch("/api/v1/pull-requests/{id}/feedback-follow-through", pullRequestHandler.UpdateFeedbackFollowThrough)
				r.Post("/api/v1/pull-requests/{id}/feedback-follow-through/{batch}/retry", pullRequestHandler.RetryFeedbackFollowThrough)
				r.Post("/api/v1/pull-requests/{id}/repair/resolve-conflicts", pullRequestHandler.ResolveConflicts)
				r.Post("/api/v1/pull-requests/{id}/merge", pullRequestHandler.Merge)
				r.Post("/api/v1/pull-requests/{id}/merge-when-ready", pullRequestHandler.QueueMergeWhenReady)
				r.Delete("/api/v1/pull-requests/{id}/merge-when-ready", pullRequestHandler.CancelMergeWhenReady)

				// Automations (write)
				r.Post("/api/v1/automations", automationHandler.CreatePublic)
				r.Post("/api/v1/automations/schedule-preview", automationHandler.PreviewSchedule)
				goalImproveLimit := middleware.RateLimit(middleware.RateLimitConfig{OrgRequestsPerSecond: 2, IPRequestsPerSecond: 2})
				goalImproveApplyLimit := middleware.RateLimit(middleware.RateLimitConfig{OrgRequestsPerSecond: 10, IPRequestsPerSecond: 5})
				r.With(goalImproveLimit).Post("/api/v1/automations/goal-improvements", automationHandler.CreateDraftGoalImprovement)
				r.With(goalImproveLimit).Post("/api/v1/automations/{id}/goal-improvements", automationHandler.CreateSavedGoalImprovement)
				r.With(goalImproveApplyLimit).Post("/api/v1/automations/goal-improvements/{improvement_id}/cancel", automationHandler.CancelGoalImprovement)
				r.With(goalImproveApplyLimit).Post("/api/v1/automations/{id}/goal-improvements/{improvement_id}/apply", automationHandler.ApplyGoalImprovement)
				r.Patch("/api/v1/automations/{id}", automationHandler.Update)
				r.Patch("/api/v1/automations/{id}/capabilities", agentCapabilitiesHandler.PatchAutomationPolicy)
				r.Put("/api/v1/automations/{id}/event-triggers", automationHandler.ReplaceEventTriggers)
				r.Delete("/api/v1/automations/{id}", automationHandler.Delete)
				r.Post("/api/v1/automations/{id}/run", automationHandler.RunNow)
				r.Post("/api/v1/automations/{id}/pause", automationHandler.Pause)
				r.Post("/api/v1/automations/{id}/resume", automationHandler.Resume)
				r.Post("/api/v1/automations/bulk", automationHandler.Bulk)

				r.Post("/api/v1/projects", projectHandler.Create)
				r.Patch("/api/v1/projects/{id}", projectHandler.Update)
				r.Delete("/api/v1/projects/{id}", projectHandler.Delete)
				r.Post("/api/v1/projects/{id}/start", projectHandler.Start)
				r.Post("/api/v1/projects/{id}/archive", projectHandler.Archive)
				r.Post("/api/v1/projects/{id}/unarchive", projectHandler.Unarchive)
				r.Post("/api/v1/projects/{id}/tasks", projectHandler.CreateTask)
				r.Patch("/api/v1/projects/{id}/tasks/{taskId}", projectHandler.UpdateTask)
				r.Delete("/api/v1/projects/{id}/tasks/{taskId}", projectHandler.DeleteTask)
				r.Post("/api/v1/projects/{id}/tasks/{taskId}/retry", projectHandler.RetryTask)
				r.Post("/api/v1/projects/{id}/attachments", projectAttachmentHandler.Create)
				r.Patch("/api/v1/projects/{id}/attachments/{attachmentId}", projectAttachmentHandler.Update)
				r.Delete("/api/v1/projects/{id}/attachments/{attachmentId}", projectAttachmentHandler.Delete)
				r.Post("/api/v1/projects/{id}/specs", projectSpecHandler.Create)
				r.Patch("/api/v1/projects/{id}/specs/{specId}", projectSpecHandler.Update)
				r.Delete("/api/v1/projects/{id}/specs/{specId}", projectSpecHandler.Delete)
				r.Post("/api/v1/projects/{id}/ai/improve", projectAnalysisHandler.Improve)
				r.Post("/api/v1/reference-documents", referenceDocumentHandler.Create)
				r.Post("/api/v1/reference-documents/discover/notion", referenceDocumentHandler.DiscoverNotion)
				r.Patch("/api/v1/reference-documents/{docId}", referenceDocumentHandler.Update)
				r.Delete("/api/v1/reference-documents/{docId}", referenceDocumentHandler.Delete)
				r.Post("/api/v1/reference-documents/{docId}/sync", referenceDocumentHandler.SyncFromNotion)
				r.Post("/api/v1/reference-documents/{docId}/restore", referenceDocumentHandler.RestoreVersion)
				r.Post("/api/v1/reference-context-set-pins", referenceDocumentHandler.CreateDocumentSetPin)
			})

			// Admin-only routes
			mountRepositoryReviewPolicyRoutes(r, codeReviewHandler)

			r.Group(func(r chi.Router) {
				r.Use(middleware.OrgContext)
				r.Use(middleware.RequireRole("admin"))

				r.Delete("/api/v1/repositories/{id}", repoHandler.Delete)
				r.Post("/api/v1/issues/{id}/reprioritize", priorityHandler.Reprioritize)
				r.Get("/api/v1/previews/policies", branchPreviewHandler.ListPolicies)
				r.Get("/api/v1/code-review-policies/versions", codeReviewHandler.ListPolicyVersions)
				r.Get("/api/v1/code-review-policies/compare", codeReviewHandler.ComparePolicyVersions)
				r.Post("/api/v1/code-review-policies/versions/{policy_id}/restore", codeReviewHandler.RestorePolicyVersion)
				r.Put("/api/v1/code-review-policies", codeReviewHandler.PutPolicy)
				r.Patch("/api/v1/code-review-policies", codeReviewHandler.PatchPolicy)
				r.Patch("/api/v1/organizations/{org_id}/code-review-policy", codeReviewHandler.PatchPolicy)

				r.Post("/api/v1/code-review-github-trigger/setup", codeReviewHandler.SetupGitHubTrigger)
				r.Delete("/api/v1/code-review-github-trigger", codeReviewHandler.DeleteGitHubTrigger)
				r.Post("/api/v1/code-reviews/bulk-retry", codeReviewHandler.BulkRetry)
				r.Post("/api/v1/code-reviews/{id}/agent-results", codeReviewHandler.CreateAgentResult)
				r.Post("/api/v1/code-reviews/{id}/findings", codeReviewHandler.CreateFinding)
				r.Get("/api/v1/code-review-disputes", codeReviewHandler.ListDisputeQueue)
				r.Patch("/api/v1/code-review-disputes/{id}", codeReviewHandler.UpdateDispute)
				r.Put("/api/v1/repositories/{repository_id}/preview-policy", branchPreviewHandler.UpdatePolicy)
				r.Post("/api/v1/repositories/{repository_id}/preview-policy/test-preview", branchPreviewHandler.TestPolicyPreview)
				r.Get("/api/v1/previews/api-tokens", branchPreviewHandler.ListAPITokens)
				r.Post("/api/v1/previews/api-tokens", branchPreviewHandler.CreateAPIToken)
				r.Delete("/api/v1/previews/api-tokens/{token_id}", branchPreviewHandler.RevokeAPIToken)
				r.Get("/api/v1/repositories/{id}/package-registry-credentials", packageRegistryCredentialHandler.List)
				r.Post("/api/v1/repositories/{id}/package-registry-credentials", packageRegistryCredentialHandler.Create)
				r.Put("/api/v1/repositories/{id}/package-registry-credentials/{credential_id}", packageRegistryCredentialHandler.Rotate)
				r.Delete("/api/v1/repositories/{id}/package-registry-credentials/{credential_id}", packageRegistryCredentialHandler.Delete)
				r.Post("/api/v1/repositories/{id}/preview-secret-bundles", previewSecretBundleHandler.Upsert)
				r.Delete("/api/v1/repositories/{id}/preview-secret-bundles/{name}", previewSecretBundleHandler.Delete)
				r.Patch("/api/v1/preview-secret-bundles/{id}", previewSecretBundleHandler.Patch)
				r.Delete("/api/v1/preview-secret-bundles/{id}", previewSecretBundleHandler.DeleteByID)
				r.Post("/api/v1/preview-secret-bundles/{id}/test", previewSecretBundleHandler.Test)
				r.Post("/api/v1/preview-secret-bundles/{id}/reveal", previewSecretBundleHandler.Reveal)
				r.Patch("/api/v1/settings", settingsHandler.Update)
				r.Patch("/api/v1/settings/agent/capabilities", agentCapabilitiesHandler.PatchSessionDefault)
				r.Post("/api/v1/memories", memoryHandler.Create)
				r.Patch("/api/v1/memories/{id}", memoryHandler.UpdateStatus)
				r.Put("/api/v1/memories/{id}", memoryHandler.UpdateRule)

				// Org credential management. Reads (List) live in the admin+member
				// group above so members can view the coding-agents settings page
				// in read-only mode; mutations stay admin-only here.
				r.Get("/api/v1/settings/credentials", credentialHandler.List)
				r.Put("/api/v1/settings/credentials/{provider}", credentialHandler.Update)
				r.Delete("/api/v1/settings/credentials/{provider}", credentialHandler.Delete)
				r.Post("/api/v1/settings/coding-auths", handlers.LegacyCredentialsGone)
				r.Patch("/api/v1/settings/coding-auths/reorder", handlers.LegacyCredentialsGone)
				r.Patch("/api/v1/settings/coding-auths/{id}", handlers.LegacyCredentialsGone)
				r.Delete("/api/v1/settings/coding-auths/{id}", handlers.LegacyCredentialsGone)

				// Team default credential management
				r.Put("/api/v1/settings/credentials/team/{provider}", handlers.LegacyCredentialsGone)
				r.Delete("/api/v1/settings/credentials/team/{provider}", handlers.LegacyCredentialsGone)

				// Codex / Claude OAuth subscription endpoints moved to the
				// admin+member group above. The handlers' resolveOAuthScope
				// keeps the admin gate on org-scope traffic, so members
				// disconnecting their own personal subscription doesn't
				// require elevating them to admin.

				// Usage timeseries, breakdown, and export (admin-only)
				r.Get("/api/v1/usage/timeseries", usageHandler.GetTimeseries)
				r.Get("/api/v1/usage/breakdown", usageHandler.GetBreakdown)
				r.Get("/api/v1/usage/export", usageHandler.ExportCSV)

				// Audit logs
				r.Get("/api/v1/audit-logs", auditLogHandler.List)
				r.Get("/api/v1/audit-logs/{id}", auditLogHandler.Get)
				r.Post("/api/v1/api-keys", apiClientHandler.CreateAPIKey)
				r.Get("/api/v1/api-keys", apiClientHandler.List)
				r.Get("/api/v1/api-keys/{id}", apiClientHandler.Get)
				r.Patch("/api/v1/api-keys/{id}", apiClientHandler.Update)
				r.Delete("/api/v1/api-keys/{id}", apiClientHandler.Delete)
				r.Get("/api/v1/api-keys/{id}/tokens", apiClientHandler.ListTokens)
				r.Post("/api/v1/api-keys/{id}/tokens", apiClientHandler.CreateToken)
				r.Delete("/api/v1/api-keys/{id}/tokens/{token_id}", apiClientHandler.RevokeToken)

				// Team management. The roster read (GET /team/members) is registered
				// in the admin+member group above; mutations and invite flows stay
				// admin-only here.
				r.Patch("/api/v1/team/members/{id}/role", teamHandler.ChangeRole)
				r.Delete("/api/v1/team/members/{id}", teamHandler.RemoveMember)

				// Org join links for zero-config CLI onboarding
				// (curl .../install/<token> | sh). Admin-only: creating one
				// hands out org membership.
				r.Post("/api/v1/org/join-tokens", joinTokenHandler.Create)
				r.Get("/api/v1/org/join-tokens", joinTokenHandler.List)
				r.Get("/api/v1/org/join-tokens/{id}/link", joinTokenHandler.GetLink)
				r.Delete("/api/v1/org/join-tokens/{id}", joinTokenHandler.Revoke)
				r.Get("/api/v1/team/invitations", teamHandler.ListInvitations)
				r.Post("/api/v1/team/invitations", teamHandler.CreateInvitation)
				r.Delete("/api/v1/team/invitations/{id}", teamHandler.RevokeInvitation)
				r.Get("/api/v1/team/github/status", teamHandler.GitHubInviteStatus)
				r.Get("/api/v1/team/github/users", teamHandler.SearchGitHubUsers)

				// Verified email domains for auto-join (domain capture).
				// Admin-only: verifying a domain changes who can enter the
				// org without an invitation.
				r.Get("/api/v1/team/domains", orgDomainsHandler.List)
				r.Post("/api/v1/team/domains", orgDomainsHandler.Create)
				r.Post("/api/v1/team/domains/{id}/verify", orgDomainsHandler.Verify)
				r.Patch("/api/v1/team/domains/{id}", orgDomainsHandler.Update)
				r.Delete("/api/v1/team/domains/{id}", orgDomainsHandler.Delete)
				r.Get("/api/v1/team/github-orgs", integrationHandler.ListGitHubOrgAutoJoin)
				r.Patch("/api/v1/team/github-orgs/{installation_id}", integrationHandler.UpdateGitHubOrgAutoJoin)
				r.Get("/api/v1/integrations/external-user-links", integrationHandler.ListExternalUserLinks)
				r.Post("/api/v1/integrations/external-user-links", integrationHandler.CreateExternalUserLink)
				r.Delete("/api/v1/integrations/external-user-links/{id}", integrationHandler.DeleteExternalUserLink)
				r.Get("/api/v1/integrations/external-user-link-suggestions", integrationHandler.ListExternalUserLinkSuggestions)
				r.Get("/api/v1/integrations/external-unmapped-users", integrationHandler.ListUnmappedExternalUsers)
				r.Post("/api/v1/integrations/external-user-link-suggestions/{id}/approve", integrationHandler.ApproveExternalUserLinkSuggestion)
				r.Post("/api/v1/integrations/external-user-link-suggestions/{id}/dismiss", integrationHandler.DismissExternalUserLinkSuggestion)

				// Integration management (OAuth flows + connect/disconnect/sync).
				// Connecting an integration is an org-wide trust decision, so members
				// shouldn't be able to wire prod Slack/GitHub/Linear/Sentry/Notion.
				r.Get("/api/v1/integrations/linear/login", integrationHandler.StartLinearOAuth)
				r.Get("/api/v1/integrations/linear/callback", integrationHandler.HandleLinearOAuthCallback)
				r.Post("/api/v1/integrations/linear/connect", integrationHandler.ConnectLinear)
				// Linear agent settings: install status + team→repo mappings.
				// Admin-only enforced by the surrounding middleware tier.
				r.Get("/api/v1/integrations/linear/agent", linearAgentSettingsHandler.GetStatus)
				r.Patch("/api/v1/integrations/linear/agent", linearAgentSettingsHandler.PatchSettings)
				r.Get("/api/v1/integrations/linear/agent/mappings", linearAgentSettingsHandler.ListMappings)
				r.Post("/api/v1/integrations/linear/agent/mappings", linearAgentSettingsHandler.UpsertMapping)
				r.Delete("/api/v1/integrations/linear/agent/mappings/{id}", linearAgentSettingsHandler.DeleteMapping)
				// Operator debug surface — read-only listings of the
				// inbound agent rows + activity log so an admin can
				// answer "what did we send for AgentSession X".
				r.Get("/api/v1/integrations/linear/agent/sessions", linearAgentSettingsHandler.ListSessions)
				r.Get("/api/v1/integrations/linear/agent/sessions/{id}", linearAgentSettingsHandler.GetSession)
				r.Get("/api/v1/integrations/sentry/login", integrationHandler.StartSentryOAuth)
				r.Get("/api/v1/integrations/sentry/callback", integrationHandler.HandleSentryOAuthCallback)
				r.Post("/api/v1/integrations/sentry/connect", integrationHandler.ConnectSentry)
				r.Get("/api/v1/integrations/github/login", integrationHandler.StartGitHubOAuth)
				r.Post("/api/v1/integrations/github/connect", integrationHandler.ConnectGitHub)
				r.Post("/api/v1/integrations/github/sync", integrationHandler.SyncGitHubRepos)
				r.Get("/api/v1/integrations/github/repositories", integrationHandler.ListGitHubInstallationRepositories)
				r.Post("/api/v1/integrations/github/repositories/claim", integrationHandler.ClaimGitHubInstallationRepositories)
				r.Get("/api/v1/integrations/slack/login", integrationHandler.StartSlackOAuth)
				r.Get("/api/v1/integrations/slack/callback", integrationHandler.HandleSlackOAuthCallback)
				r.Post("/api/v1/integrations/slack/connect", integrationHandler.ConnectSlack)
				r.Get("/api/v1/integrations/slack/bot", integrationHandler.GetSlackBot)
				r.Post("/api/v1/integrations/slack/bot/reinstall", integrationHandler.ReinstallSlackBot)
				r.Get("/api/v1/integrations/slack/health", integrationHandler.GetSlackHealth)
				r.Get("/api/v1/integrations/slack/settings", integrationHandler.GetSlackSettings)
				r.Patch("/api/v1/integrations/slack/settings", integrationHandler.PatchSlackSettings)
				r.Get("/api/v1/integrations/slack/channels", integrationHandler.ListSlackChannels)
				r.Patch("/api/v1/integrations/slack/channels", integrationHandler.UpdateSlackChannels)
				r.Patch("/api/v1/integrations/slack/channels/{slack_channel_id}", integrationHandler.PatchSlackChannelSettings)
				r.Get("/api/v1/integrations/slack/user-links", integrationHandler.ListSlackUserLinks)
				r.Post("/api/v1/integrations/slack/user-links", integrationHandler.UpsertSlackUserLinkAdmin)
				r.Delete("/api/v1/integrations/slack/user-links/{id}", integrationHandler.DeleteSlackUserLinkAdmin)
				r.Delete("/api/v1/integrations/github/disconnect", integrationHandler.DisconnectIntegration)
				r.Delete("/api/v1/integrations/sentry/disconnect", integrationHandler.DisconnectIntegration)
				r.Delete("/api/v1/integrations/linear/disconnect", integrationHandler.DisconnectIntegration)
				r.Delete("/api/v1/integrations/slack/disconnect", integrationHandler.DisconnectIntegration)
				r.Post("/api/v1/integrations/notion/connect", integrationHandler.ConnectNotion)
				r.Delete("/api/v1/integrations/notion/disconnect", integrationHandler.DisconnectIntegration)
				r.Post("/api/v1/integrations/circleci/connect", integrationHandler.ConnectCircleCI)
				r.Delete("/api/v1/integrations/circleci/disconnect", integrationHandler.DisconnectIntegration)
				r.Post("/api/v1/integrations/mezmo/connect", integrationHandler.ConnectMezmo)
				r.Delete("/api/v1/integrations/mezmo/disconnect", integrationHandler.DisconnectIntegration)
				r.Get("/api/v1/integrations/pagerduty/login", pagerDutyIntegrationHandler.StartOAuth)
				r.Get("/api/v1/integrations/pagerduty/callback", pagerDutyIntegrationHandler.HandleOAuthCallback)
				r.Post("/api/v1/integrations/pagerduty", pagerDutyIntegrationHandler.Connect)
				r.Post("/api/v1/integrations/pagerduty/connect", pagerDutyIntegrationHandler.Connect)
				r.Patch("/api/v1/integrations/pagerduty", pagerDutyIntegrationHandler.Patch)
				r.Delete("/api/v1/integrations/pagerduty", pagerDutyIntegrationHandler.Delete)
				r.Post("/api/v1/integrations/pagerduty/test", pagerDutyIntegrationHandler.Test)
				r.Get("/api/v1/integrations/pagerduty/services", pagerDutyIntegrationHandler.ListServices)
				r.Get("/api/v1/integrations/pagerduty/webhook-setup", pagerDutyIntegrationHandler.GetWebhookSetup)
				r.Post("/api/v1/integrations/pagerduty/webhook-setup", pagerDutyIntegrationHandler.CreateWebhookSetup)
				r.Post("/api/v1/integrations/pagerduty/mappings", pagerDutyIntegrationHandler.UpsertMapping)
				r.Post("/api/v1/integrations/pagerduty/incidents/{incident_id}/session", pagerDutyIntegrationHandler.StartIncidentSession)
				r.Delete("/api/v1/integrations/pagerduty/disconnect", pagerDutyIntegrationHandler.Delete)

				// Eval write routes (admin-only — creating tasks shapes org-wide eval setup).
				r.Post("/api/v1/evals/tasks", evalHandler.CreateTask)
				r.Patch("/api/v1/evals/tasks/{id}", evalHandler.UpdateTask)
				r.Delete("/api/v1/evals/tasks/{id}", evalHandler.ArchiveTask)
				r.Post("/api/v1/evals/tasks/{id}/runs", evalHandler.StartRun)
				r.Post("/api/v1/evals/batch", evalHandler.StartBatch)
				r.Post("/api/v1/evals/compare", evalHandler.StartCompare)
				r.Post("/api/v1/evals/bootstrap", evalHandler.Bootstrap)
				r.Post("/api/v1/evals/bootstrap/accept", evalHandler.AcceptBootstrapCandidates)
				r.Patch("/api/v1/evals/bootstrap/candidates/{candidate_id}", evalHandler.ReviewBootstrapCandidate)
				r.Post("/api/v1/evals/datasets", evalHandler.CreateDataset)
				r.Post("/api/v1/evals/datasets/{datasetId}/tasks", evalHandler.AddDatasetTask)
				r.Post("/api/v1/evals/release-gates", evalHandler.UpsertReleaseGate)
			})
		})
	})

	r.Mount("/", apiRoutes)

	return r, gwSrv, recycleWorker, inspectorCloser, previewManager, nil
}

// linearAgentOrgWriterAdapter persists the per-org Enabled flag by
// loading the existing settings, mutating only the LinearAgent.Enabled
// field, and writing back the merged JSON. Read-modify-write is fine
// here because the org settings JSONB is a low-write-volume blob and
// any concurrent admin edits would land seconds apart at worst.
type linearAgentOrgWriterAdapter struct {
	orgs  *db.OrganizationStore
	repos *db.RepositoryStore
}

func (a linearAgentOrgWriterAdapter) SetLinearAgentEnabled(ctx context.Context, orgID uuid.UUID, enabled bool) error {
	settings, err := a.loadLinearAgentSettings(ctx, orgID)
	if err != nil {
		return err
	}
	settings.Enabled = &enabled
	// Surgical merge of just the linear_agent sub-key so a concurrent
	// admin edit to a sibling settings key (e.g. agent_config) isn't
	// clobbered.
	return a.orgs.MergeLinearAgentSettings(ctx, orgID, settings)
}

func (a linearAgentOrgWriterAdapter) SetLinearAgentSettings(ctx context.Context, orgID uuid.UUID, settings models.LinearAgentSettings) error {
	if a.orgs == nil {
		return fmt.Errorf("organization store unavailable")
	}
	if settings.DefaultRepoID != nil {
		if a.repos == nil {
			return fmt.Errorf("repository store unavailable")
		}
		repo, err := a.repos.GetByID(ctx, orgID, *settings.DefaultRepoID)
		if err != nil {
			return fmt.Errorf("%w: %w", handlers.ErrInvalidDefaultRepo, err)
		}
		if repo.Status != "active" {
			return fmt.Errorf("%w: repository is disconnected", handlers.ErrInvalidDefaultRepo)
		}
	}
	return a.orgs.MergeLinearAgentSettings(ctx, orgID, settings)
}

func (a linearAgentOrgWriterAdapter) loadLinearAgentSettings(ctx context.Context, orgID uuid.UUID) (models.LinearAgentSettings, error) {
	if a.orgs == nil {
		return models.LinearAgentSettings{}, fmt.Errorf("organization store unavailable")
	}
	org, err := a.orgs.GetByID(ctx, orgID)
	if err != nil {
		return models.LinearAgentSettings{}, fmt.Errorf("load org: %w", err)
	}
	parsed, err := models.ParseOrgSettings(org.Settings)
	if err != nil {
		return models.LinearAgentSettings{}, fmt.Errorf("parse org settings: %w", err)
	}
	return parsed.LinearAgent, nil
}

// linearAgentBootstrapAdapter applies the post-OAuth convenience defaults
// for the inbound agent feature. Two independent steps, both gated on
// "admin hasn't expressed an opinion yet" so an idempotent re-auth never
// overrides an explicit user choice:
//
//  1. Flip LinearAgent.Enabled to true when it is still nil. Once the admin
//     has explicitly disabled (or re-enabled) the agent, that wins.
//  2. Set LinearAgent.DefaultRepoID to the org's lone connected repo when
//     the org has exactly one and no default is configured yet. Multi-repo
//     orgs intentionally fall through — picking arbitrarily would surprise.
type linearAgentBootstrapAdapter struct {
	orgs   *db.OrganizationStore
	repos  *db.RepositoryStore
	logger zerolog.Logger
}

func (a linearAgentBootstrapAdapter) Bootstrap(ctx context.Context, orgID uuid.UUID) error {
	if a.orgs == nil {
		return fmt.Errorf("organization store unavailable")
	}
	org, err := a.orgs.GetByID(ctx, orgID)
	if err != nil {
		return fmt.Errorf("load org: %w", err)
	}
	parsed, err := models.ParseOrgSettings(org.Settings)
	if err != nil {
		return fmt.Errorf("parse org settings: %w", err)
	}

	mutated := false
	if parsed.LinearAgent.Enabled == nil {
		enabled := true
		parsed.LinearAgent.Enabled = &enabled
		mutated = true
	}

	if parsed.LinearAgent.DefaultRepoID == nil && a.repos != nil {
		repos, err := a.repos.ListByOrg(ctx, orgID, db.RepositoryFilters{})
		if err != nil {
			// Don't fail the whole bootstrap — the enable flip is still
			// valuable on its own, and the default-repo picker is a pure
			// convenience.
			a.logger.Warn().Err(err).Str("org_id", orgID.String()).
				Msg("linear agent bootstrap: failed to list repos; skipping default-repo auto-set")
		} else if len(repos) == 1 {
			repoID := repos[0].ID
			parsed.LinearAgent.DefaultRepoID = &repoID
			mutated = true
		}
	}

	if !mutated {
		return nil
	}

	// Surgical jsonb_set merge — see MergeLinearAgentSettings for why.
	return a.orgs.MergeLinearAgentSettings(ctx, orgID, parsed.LinearAgent)
}

func resolveRouterCodingCredentialStore(pool *pgxpool.Pool, cryptoSvc *crypto.Service, shared ...*db.CodingCredentialStore) *db.CodingCredentialStore {
	if len(shared) > 0 && shared[0] != nil {
		return shared[0]
	}
	return db.NewCodingCredentialStore(pool, cryptoSvc)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func mountRepositoryReviewPolicyRoutes(r chi.Router, h *handlers.CodeReviewHandler) {
	const path = "/api/v1/repositories/{repository_id}/code-review-policy"
	r.With(middleware.OrgContext, middleware.RequireRole("admin", "builder", "member", "viewer")).Get(path, h.GetRepositoryPolicy)
	admin := r.With(middleware.OrgContext, middleware.RequireRole("admin"))
	admin.Patch(path, h.PatchRepositoryPolicy)
	admin.Post(path+"/reset", h.ResetRepositoryPolicy)
	admin.Post(path+"/reset/preview", h.PreviewRepositoryPolicyReset)
	admin.Get(path+"/versions", h.ListRepositoryPolicyVersions)
	admin.Get(path+"/compare", h.CompareRepositoryPolicyVersions)
	admin.Post(path+"/versions/{policy_id}/restore", h.RestoreRepositoryPolicyVersion)
	admin.Post(path+"/versions/{policy_id}/restore/preview", h.PreviewRepositoryPolicyRestore)
}
