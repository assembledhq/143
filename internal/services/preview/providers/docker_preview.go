// Package providers implements PreviewCapableProvider backends.
package providers

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/google/uuid"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/rs/zerolog"
	"golang.org/x/sync/singleflight"

	"github.com/assembledhq/143/internal/metrics"
	"github.com/assembledhq/143/internal/models"
	"github.com/assembledhq/143/internal/services/agent"
	"github.com/assembledhq/143/internal/services/preview"
)

// Compile-time check.
var _ preview.PreviewCapableProvider = (*DockerPreviewProvider)(nil)
var _ preview.PreviewBuildSnapshotPrewarmProvider = (*DockerPreviewProvider)(nil)
var _ preview.PreviewCachePrewarmProvider = (*DockerPreviewProvider)(nil)
var _ preview.PreviewSoftRestartProvider = (*DockerPreviewProvider)(nil)
var _ preview.PreviewHandleAcknowledgementProvider = (*DockerPreviewProvider)(nil)

// DockerPreviewClient defines the subset of the Docker API used for preview infrastructure.
type DockerPreviewClient interface {
	ContainerCreate(ctx context.Context, config *container.Config, hostConfig *container.HostConfig, networkingConfig *network.NetworkingConfig, platform *ocispec.Platform, containerName string) (container.CreateResponse, error)
	ContainerStart(ctx context.Context, containerID string, options container.StartOptions) error
	ContainerStop(ctx context.Context, containerID string, options container.StopOptions) error
	ContainerRemove(ctx context.Context, containerID string, options container.RemoveOptions) error
	ContainerInspect(ctx context.Context, containerID string) (container.InspectResponse, error)
	ContainerExecCreate(ctx context.Context, containerID string, config container.ExecOptions) (container.ExecCreateResponse, error)
	ContainerExecAttach(ctx context.Context, execID string, config container.ExecAttachOptions) (types.HijackedResponse, error)
	ContainerExecInspect(ctx context.Context, execID string) (container.ExecInspect, error)
	// ImageInspect / ImagePull are used to lazy-pull preview infrastructure
	// images on first use, so worker hosts don't need to pre-pull every
	// supported template (postgres:17-alpine, redis:7-alpine, mysql:8, …).
	ImageInspect(ctx context.Context, ref string, opts ...client.ImageInspectOption) (image.InspectResponse, error)
	ImagePull(ctx context.Context, ref string, options image.PullOptions) (io.ReadCloser, error)
}

// imagePullTimeout bounds how long a single infrastructure image pull can
// take before we give up. 5 minutes is generous for postgres-alpine over a
// reasonable connection but stops a wedged registry from blocking the
// preview start indefinitely.
const imagePullTimeout = 5 * time.Minute

// SandboxExecutor defines the exec interface needed from the sandbox provider
// for running preview service processes inside the sandbox.
type SandboxExecutor interface {
	ExecStream(ctx context.Context, sb *agent.Sandbox, cmd string, onLine func(line []byte), stderr io.Writer) (int, error)
	Exec(ctx context.Context, sb *agent.Sandbox, cmd string, stdout, stderr io.Writer) (int, error)
	ReadFile(ctx context.Context, sb *agent.Sandbox, path string) ([]byte, error)
}

// DockerPreviewProvider implements PreviewCapableProvider using Docker.
// It manages infrastructure sidecars as Docker containers and application
// services as processes inside the existing agent sandbox.
//
// SECURITY — network isolation:
// Preview infrastructure containers join the sandbox's Docker bridge network
// (default "143-sandbox"), which every sandbox on the worker shares. Docker
// bridges allow inter-container traffic by default, so on production workers
// deploy/scripts/sandbox-firewall.sh default-denies traffic between
// containers on the bridge and deploy/scripts/sandbox-netpolicy.sh allows a
// sandbox to reach only the infrastructure labelled with its own sandbox ID
// (infrastructureSandboxLabel) or, for older infrastructure, its own session.
// Worker and single-node hosts get those rules from
// reconcile-worker-host.sh. Local development runs without them, keeps
// Docker's open bridge, and must treat every preview on the host as one trust
// domain.
//
// See docs/design/overall.md for the worker network model.
type DockerPreviewProvider struct {
	client   DockerPreviewClient
	executor SandboxExecutor
	network  string // Docker network for preview infrastructure
	logger   zerolog.Logger
	dialer   previewDialer

	mu       sync.RWMutex
	previews map[string]*previewState // handle → state

	// Cleanup ownership survives removal from the serving map. Cleanup is
	// serialized per handle/record so unrelated preview traffic never waits
	// for Docker or database cleanup calls.
	cleanupMu               sync.Mutex
	cleanupHandleGates      map[string]*infrastructureCleanupGate
	cleanupReconcileMu      sync.Mutex
	cleanupPendingCursor    int
	cleanupPersistedCursor  int
	cleanupContainerCursor  int
	cleanupVolumeCursor     int
	cleanupLocalOwnerCursor int
	cleanupRecords          map[string]*infrastructureCleanupRecord
	stopCalls               singleflight.Group
	workerNodeID            string
	cleanupResolver         preview.InfrastructureCleanupResolver
	cleanupStartupCutoff    time.Time
	cleanupMetrics          *metrics.PreviewInfrastructureCleanupMetrics

	// imagePulls deduplicates concurrent pulls of the same image ref. Two
	// preview starts hitting an absent image at the same moment share a
	// single pull instead of fanning out N redundant streams.
	imagePulls singleflight.Group

	dependencyCache            preview.DependencyCache
	packageManagerCacheEnabled bool

	// testParallelBuildDrainGrace overrides parallelBuildCancelDrainGrace in
	// tests; zero means the production default.
	testParallelBuildDrainGrace           time.Duration
	testInfrastructureCleanupPhaseTimeout time.Duration
}

type previewDialer func(ctx context.Context, addr string) (net.Conn, error)

func defaultPreviewDialer(ctx context.Context, addr string) (net.Conn, error) {
	var dialer net.Dialer
	return dialer.DialContext(ctx, "tcp", addr)
}

// previewState tracks all running components of a preview.
type previewState struct {
	handle        string
	starting      bool
	acknowledged  bool
	stopRequested bool
	launchCancel  context.CancelFunc
	sandbox       *agent.Sandbox
	config        *models.PreviewConfig
	opts          preview.StartPreviewOptions

	// Infrastructure containers (keyed by infra_name).
	infra map[string]*preview.InfraHandle

	// Application service processes (keyed by service_name).
	services map[string]*serviceState

	// cancelFn stops all service goroutines.
	cancelFn context.CancelFunc

	// wg tracks background goroutines so StopPreview can wait for them.
	wg sync.WaitGroup

	primaryPort int

	deferredCacheSaves []func()

	// Build-output cache slots for this launch. The fields are written once
	// during the install phase (before service goroutines start) and read by
	// the save paths, so they need no locking. The *SaveOnce guards guarantee a
	// single save per set regardless of which path (checkpoint, post-ready, or
	// failure flush) triggers it.
	//
	// The workdir set holds workspace-relative build-tool caches (e.g. turbo),
	// populated while services boot, saved after readiness. The home set holds
	// $HOME-rooted compiled-output caches (Go's GOCACHE/GOMODCACHE), populated
	// by the build phase, saved synchronously at the build checkpoint so an
	// expensive cold compile warms subsequent launches even if this one later
	// fails its readiness probe.
	buildCacheKey              string
	buildCachePaths            []string
	buildCacheRestoredChecksum string
	buildCacheRestoredHit      *preview.DependencyCacheHit
	buildCacheColdSampleHit    *preview.DependencyCacheHit
	buildCacheSaveOnce         sync.Once

	buildCacheHomeSets []*previewBuildCacheSet

	installProducerDuration    time.Duration
	serviceBuildDuration       time.Duration
	buildCacheProducerDuration time.Duration
	buildCacheBenefitRecorded  bool
}

type previewBuildCacheSet struct {
	name             string
	key              string
	paths            []string
	restoredChecksum string
	restoredHit      *preview.DependencyCacheHit
	coldSampleHit    *preview.DependencyCacheHit
	// restoreErr is this set's lookup/restore failure, surfaced through the
	// shared build_cache_home_restore phase end so a phase that degraded to a
	// cold build is not reported as clean. Written by the set's own goroutine
	// and read only after wg.Wait().
	restoreErr error
	saveOnce   sync.Once
}

// serviceState tracks a running application service process.
type serviceState struct {
	name   string
	pid    int
	port   int
	status models.PreviewServiceStatus
	err    string

	// outputTail holds the last serviceTailLines stdout/stderr lines captured
	// from the service process. It is appended to from the ExecStream onLine
	// callback under d.mu and is surfaced to the observer when the service
	// fails so the user can see why it exited.
	outputTail []string
}

func (s *previewState) deferCacheSave(save func()) {
	if s == nil || save == nil {
		return
	}
	s.deferredCacheSaves = append(s.deferredCacheSaves, save)
}

// runDeferredCacheSaves starts the saves that were held back until after the
// readiness-critical path. Each one is registered on state.wg — the same
// treatment savePreviewBuildCache gives its uploads — so a stop that arrives
// moments after readiness (a prewarm stops the instant the preview is ready)
// waits out the archive instead of racing sandbox teardown. The wait is bounded
// by StopPreviewWithBackgroundWait, so this cannot hang an interactive stop.
//
// The Add happens here, in the caller's goroutine, rather than inside each save:
// StopPreview may call wg.Wait() as soon as this returns, and an Add racing that
// Wait would not be observed.
func (s *previewState) runDeferredCacheSaves() {
	for _, save := range s.takeDeferredCacheSaves() {
		s.wg.Add(1)
		go func(fn func()) {
			defer s.wg.Done()
			fn()
		}(save)
	}
}

// runDeferredCacheSavesAndWait drains the deferred saves and blocks until they
// finish or budget expires. Callers that own the sandbox and destroy it on
// return — the build-snapshot prewarm — need the wait: a fire-and-forget drain
// there would be killed by teardown, which is the failure mode the whole job
// exists to avoid.
//
// The wait deliberately ignores ctx cancellation, for the same reason the saves
// themselves detach via WithoutCancel: honouring an expired job deadline here
// would abandon the upload mid-flight and destroy the sandbox out from under it.
// budget is therefore the only ceiling, and it is what keeps a stuck blob store
// from running the job far past its own deadline.
//
// Unlike runDeferredCacheSaves this uses a local WaitGroup rather than state.wg:
// the caller is blocking on the result here and there is no StopPreview to
// coordinate with.
func (s *previewState) runDeferredCacheSavesAndWait(ctx context.Context, budget time.Duration) error {
	saves := s.takeDeferredCacheSaves()
	if len(saves) == 0 {
		return nil
	}
	var wg sync.WaitGroup
	for _, save := range saves {
		wg.Add(1)
		go func(fn func()) {
			defer wg.Done()
			fn()
		}(save)
	}
	return waitForGroupBounded(context.WithoutCancel(ctx), &wg, budget)
}

// takeDeferredCacheSaves removes and returns the queued saves. Both drain
// helpers go through it so a save can never be started twice.
func (s *previewState) takeDeferredCacheSaves() []func() {
	if s == nil || len(s.deferredCacheSaves) == 0 {
		return nil
	}
	saves := append([]func(){}, s.deferredCacheSaves...)
	s.deferredCacheSaves = nil
	return saves
}

// serviceTailLines is the size of the per-service stdout/stderr ring buffer
// that the provider keeps so it can replay the tail to the observer when a
// service exits non-zero.
const serviceTailLines = 200

// defaultServiceBuildTimeout bounds a single service's build command. Cold
// monorepo compiles (e.g. a from-scratch `go build`) can run for several
// minutes, so the default is generous; the build cache makes warm builds far
// faster.
const defaultServiceBuildTimeout = 30 * time.Minute

// defaultServiceReadinessTimeout is how long a service has to pass its
// readiness probe when the config does not set ready.timeout_seconds. With the
// build phase compiling outputs ahead of start, services should bind quickly;
// the default still leaves generous headroom for first-request warmup while
// failing a genuinely broken service reasonably fast. Configs with unusually
// slow boots should set ready.timeout_seconds explicitly.
const defaultServiceReadinessTimeout = 180 * time.Second

// serviceExitTailLines is the number of trailing non-blank stdout/stderr
// lines folded into the user-visible exit error from formatServiceExitError.
// Three is enough to capture a typical shell error like "/bin/sh: 1: npm:
// not found" plus one or two contextual lines, while staying short enough
// not to crowd the rest of the launch error in a UI banner.
const serviceExitTailLines = 3

// serviceExitTailRunes caps the rune length of the joined tail rendered
// into a service-exit error so a runaway log line (a stack trace, a
// minified JSON dump) cannot inflate the API response. Sized to leave
// room for the wrapping "preview service did not pass its readiness probe…"
// chrome that classifyLaunchError prepends.
const serviceExitTailRunes = 200

const previewDialTimeout = 5 * time.Second

// DockerPreviewOption configures a DockerPreviewProvider.
type DockerPreviewOption func(*DockerPreviewProvider)

// WithPreviewNetwork sets the Docker network for preview infrastructure containers.
func WithPreviewNetwork(network string) DockerPreviewOption {
	return func(p *DockerPreviewProvider) {
		p.network = network
	}
}

// WithPreviewDialer overrides worker-to-sandbox TCP dialing. It is intended
// for tests; production uses the default net.Dialer path.
func WithPreviewDialer(dialer previewDialer) DockerPreviewOption {
	return func(p *DockerPreviewProvider) {
		if dialer != nil {
			p.dialer = dialer
		}
	}
}

func WithDependencyCache(cache preview.DependencyCache) DockerPreviewOption {
	return func(p *DockerPreviewProvider) {
		p.dependencyCache = cache
	}
}

func WithPackageManagerCacheEnabled(enabled bool) DockerPreviewOption {
	return func(p *DockerPreviewProvider) {
		p.packageManagerCacheEnabled = enabled
	}
}

// NewDockerPreviewProvider creates a new Docker-based preview provider.
func NewDockerPreviewProvider(
	client DockerPreviewClient,
	executor SandboxExecutor,
	logger zerolog.Logger,
	opts ...DockerPreviewOption,
) *DockerPreviewProvider {
	p := &DockerPreviewProvider{
		client:                     client,
		executor:                   executor,
		network:                    "143-sandbox",
		logger:                     logger,
		dialer:                     defaultPreviewDialer,
		previews:                   make(map[string]*previewState),
		cleanupRecords:             make(map[string]*infrastructureCleanupRecord),
		cleanupStartupCutoff:       time.Now(),
		packageManagerCacheEnabled: true,
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// =============================================================================
// StartPreview
// =============================================================================

func (d *DockerPreviewProvider) StartPreview(ctx context.Context, sb *agent.Sandbox, cfg *models.PreviewConfig, opts preview.StartPreviewOptions, observer preview.ServiceObserver) (result *preview.PreviewHandle, startErr error) {
	handle, err := generateHandle()
	if err != nil {
		return nil, fmt.Errorf("generate preview handle: %w", err)
	}
	// Use context.Background() so service processes outlive the StartPreview call.
	// The cancelFn is stored in previewState and called by StopPreview.
	svcCtx, cancelFn := context.WithCancel(context.Background())
	ctx, launchCancel := context.WithCancel(ctx)
	defer launchCancel()

	state := &previewState{
		handle:       handle,
		starting:     true,
		launchCancel: launchCancel,
		sandbox:      sb,
		config:       cfg,
		opts:         opts,
		infra:        make(map[string]*preview.InfraHandle),
		services:     make(map[string]*serviceState),
		cancelFn:     cancelFn,
	}

	releaseGate, gateErr := d.lockInfrastructureHandle(ctx, handle)
	if gateErr != nil {
		cancelFn()
		return nil, fmt.Errorf("register preview handle: %w", gateErr)
	}
	d.mu.Lock()
	if _, exists := d.previews[handle]; exists {
		d.mu.Unlock()
		releaseGate()
		cancelFn()
		return nil, fmt.Errorf("preview handle %q already exists (duplicate handle collision)", handle)
	}
	d.previews[handle] = state
	d.mu.Unlock()
	releaseGate()
	defer func() {
		d.mu.Lock()
		state.starting = false
		stopped := state.stopRequested
		d.mu.Unlock()
		if stopped {
			result = nil
			if startErr == nil {
				startErr = fmt.Errorf("preview stopped during launch: %w", context.Canceled)
			}
			d.cleanupState(handle)
		}
	}()

	infraCreds := make(map[string]preview.InfraCredential)
	var svcEnvs map[string]map[string]string
	if err := func() (phaseErr error) {
		// Phase 1: Provision infrastructure containers.
		if len(cfg.Infrastructure) > 0 {
			notifyPhaseStart(observer, "provision_infrastructure")
			phaseStarted := time.Now()
			for name, infraCfg := range cfg.Infrastructure {
				tmpl, ok := preview.LookupInfraTemplate(infraCfg.Template)
				if !ok {
					phaseErr = fmt.Errorf("unknown infrastructure template %q", infraCfg.Template)
					notifyPhaseEnd(observer, "provision_infrastructure", phaseErr)
					metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "provision_infrastructure", time.Since(phaseStarted))
					return phaseErr
				}

				ih, err := d.provisionInfra(ctx, sb, handle, name, infraCfg, tmpl, opts)
				if err != nil {
					phaseErr = fmt.Errorf("provision infrastructure %q: %w", name, err)
					notifyPhaseEnd(observer, "provision_infrastructure", phaseErr)
					metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "provision_infrastructure", time.Since(phaseStarted))
					return phaseErr
				}
				d.mu.Lock()
				if state.stopRequested {
					d.mu.Unlock()
					return fmt.Errorf("%w: preview stopped during infrastructure creation", preview.ErrInfraStartFailed)
				}
				state.infra[name] = ih
				d.mu.Unlock()
				infraCreds[name] = ih.Credential
			}
			notifyPhaseEnd(observer, "provision_infrastructure", nil)
			metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "provision_infrastructure", time.Since(phaseStarted))
		}

		// Phase 2: Wait for infrastructure health.
		if len(state.infra) > 0 {
			notifyPhaseStart(observer, "infrastructure_health")
			phaseStarted := time.Now()
			for name, ih := range state.infra {
				infraCfg := cfg.Infrastructure[name]
				tmpl, _ := preview.LookupInfraTemplate(infraCfg.Template)
				if err := d.waitForInfraHealth(ctx, ih.ContainerID, tmpl); err != nil {
					phaseErr = fmt.Errorf("%w: infrastructure %q (%s): %v", preview.ErrInfraUnhealthy, name, infraCfg.Template, err)
					notifyPhaseEnd(observer, "infrastructure_health", phaseErr)
					metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "infrastructure_health", time.Since(phaseStarted))
					return phaseErr
				}
				d.logger.Info().Str("infra", name).Str("template", infraCfg.Template).Msg("infrastructure healthy")
			}
			notifyPhaseEnd(observer, "infrastructure_health", nil)
			metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "infrastructure_health", time.Since(phaseStarted))
		}

		// Phase 3: Run init scripts.
		if previewConfigHasInitScripts(cfg) {
			notifyPhaseStart(observer, "init_scripts")
			phaseStarted := time.Now()
			for name, infraCfg := range cfg.Infrastructure {
				if infraCfg.InitScript == "" {
					continue
				}
				ih := state.infra[name]
				if err := d.runInitScript(ctx, sb, ih, infraCfg); err != nil {
					phaseErr = fmt.Errorf("%w: infrastructure %q script %q: %v", preview.ErrInitScriptFailed, name, infraCfg.InitScript, err)
					notifyPhaseEnd(observer, "init_scripts", phaseErr)
					metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "init_scripts", time.Since(phaseStarted))
					return phaseErr
				}
				d.logger.Info().Str("infra", name).Str("script", infraCfg.InitScript).Msg("init script completed")
			}
			notifyPhaseEnd(observer, "init_scripts", nil)
			metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "init_scripts", time.Since(phaseStarted))
		}

		// Phase 4: Run the platform-managed install phase before services start.
		if err := d.runPreviewInstall(ctx, state, cfg.Install, opts, observer); err != nil {
			phaseErr = fmt.Errorf("%w: %v", preview.ErrInstallFailed, err)
			return phaseErr
		}

		// Phase 4.5: Restore boot-time build caches (e.g. turbo's local cache)
		// after install — install commands like `npm ci` wipe node_modules and
		// would delete a tree restored earlier — and before services start so
		// boot-time builds get cache hits. Failures degrade to a cold build.
		// The home-rooted set (Go's GOCACHE/GOMODCACHE) is restored alongside so
		// the build phase's `go build` is incremental.
		if !opts.SkipServiceBuild {
			d.restorePreviewBuildCache(ctx, state, cfg.Install, opts, observer)
			d.restorePreviewBuildCacheHome(ctx, state, cfg.Install, opts, observer)
		} else {
			d.logger.Info().Msg("build cache restore skipped for exact-revision warm resume")
		}

		// Phase 4.6: Run per-service build commands. This is deliberately before
		// runtime secret files (so build steps cannot read app secrets) and
		// before services start (so compilation happens off the readiness-probe
		// hot path). On success the home build cache is saved asynchronously
		// after readiness (see below); on any failure from here on it is flushed
		// synchronously before cleanup, so an expensive cold compile warms
		// subsequent launches even when this launch fails.
		if !opts.SkipServiceBuild {
			if err := d.runServiceBuilds(ctx, state, cfg, opts, observer); err != nil {
				phaseErr = fmt.Errorf("%w: %v", preview.ErrServiceBuildFailed, err)
				return phaseErr
			}
		} else {
			d.logger.Info().Msg("service builds skipped for exact-revision warm resume")
		}

		// Phase 5: Write generated runtime secret files after install so install
		// hooks cannot read preview-runtime app secrets.
		if len(cfg.RuntimeSecretFiles) > 0 {
			notifyPhaseStart(observer, "runtime_secret_files")
			phaseStarted := time.Now()
			if err := d.writeRuntimeSecretFiles(ctx, sb, cfg.RuntimeSecretFiles); err != nil {
				phaseErr = fmt.Errorf("write preview secret files: %w", err)
				notifyPhaseEnd(observer, "runtime_secret_files", phaseErr)
				metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "runtime_secret_files", time.Since(phaseStarted))
				return phaseErr
			}
			notifyPhaseEnd(observer, "runtime_secret_files", nil)
			metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "runtime_secret_files", time.Since(phaseStarted))
		}

		// Phase 6: Build service environment with injected credentials.
		svcEnvs = d.buildServiceEnvs(cfg, infraCreds, opts.ExtraEnv)
		return nil
	}(); err != nil {
		// A build-phase failure reaches here after `go build` may have populated
		// GOCACHE; flush so even a failed compile warms the next launch.
		d.flushBuildCachesBeforeCleanup(svcCtx, state, cfg.Install, opts, observer)
		d.cleanupState(handle)
		return nil, err
	}

	// Phase 6: Start application services in dependency order
	// (support services first, then primary).
	primaryPort := 0
	if err := func() (phaseErr error) {
		notifyPhaseStart(observer, "start_services")
		phaseStarted := time.Now()
		defer func() {
			notifyPhaseEnd(observer, "start_services", phaseErr)
			metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "start_services", time.Since(phaseStarted))
		}()
		for name, svcCfg := range cfg.Services {
			if name == cfg.Primary {
				continue // primary starts last
			}
			if err := d.startService(svcCtx, state, name, svcCfg, svcEnvs[name], observer); err != nil {
				phaseErr = fmt.Errorf("start service %q: %w", name, err)
				return phaseErr
			}
		}
		// Start primary service.
		if primaryCfg, ok := cfg.Services[cfg.Primary]; ok {
			primaryPort = primaryCfg.Port
			if err := d.startService(svcCtx, state, cfg.Primary, primaryCfg, svcEnvs[cfg.Primary], observer); err != nil {
				phaseErr = fmt.Errorf("start primary service %q: %w", cfg.Primary, err)
				return phaseErr
			}
		}
		return nil
	}(); err != nil {
		d.flushBuildCachesBeforeCleanup(svcCtx, state, cfg.Install, opts, observer)
		d.cleanupState(handle)
		return nil, err
	}
	state.primaryPort = primaryPort

	// Phase 7: Wait for readiness probes.
	//
	// Progressive preview: when cfg.Progressive is true and this is a
	// multi-service config, report readiness as soon as the primary service
	// passes its probe. Support services continue starting in the background.
	// The caller receives a PartiallyReady flag on the handle so the manager
	// can set the correct status.
	partiallyReady := false
	if err := func() (phaseErr error) {
		notifyPhaseStart(observer, "readiness")
		phaseStarted := time.Now()
		defer func() {
			notifyPhaseEnd(observer, "readiness", phaseErr)
			metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "readiness", time.Since(phaseStarted))
		}()

		if cfg.Progressive && len(cfg.Services) > 1 {
			// Wait for primary first.
			if primaryCfg, ok := cfg.Services[cfg.Primary]; ok {
				timeout := defaultServiceReadinessTimeout
				if primaryCfg.Ready.TimeoutSeconds > 0 {
					timeout = time.Duration(primaryCfg.Ready.TimeoutSeconds) * time.Second
				}
				if err := d.waitForReadiness(ctx, state, cfg.Primary, primaryCfg.Port, primaryCfg.Ready.HTTPPath, timeout); err != nil {
					errMsg, tail := d.recordServiceReadinessFailure(state, cfg.Primary, err)
					notifyServiceFailed(observer, cfg.Primary, errMsg, tail)
					phaseErr = fmt.Errorf("%w: primary service %q (port %d): %s", preview.ErrServiceNotReady, cfg.Primary, primaryCfg.Port, errMsg)
					return phaseErr
				}
				if err := d.verifyPrimaryReachable(ctx, state, cfg.Primary, primaryCfg.Port); err != nil {
					errMsg, tail := d.recordServiceReadinessFailure(state, cfg.Primary, err)
					notifyServiceFailed(observer, cfg.Primary, errMsg, tail)
					phaseErr = fmt.Errorf("%w: primary service %q (port %d): %s", preview.ErrServiceNotReady, cfg.Primary, primaryCfg.Port, errMsg)
					return phaseErr
				}
				d.mu.Lock()
				state.services[cfg.Primary].status = models.PreviewServiceStatusReady
				pid := state.services[cfg.Primary].pid
				d.mu.Unlock()
				d.logger.Info().Str("service", cfg.Primary).Int("port", primaryCfg.Port).Msg("primary service ready (progressive)")
				notifyServiceReady(observer, cfg.Primary, primaryCfg.Port, pid)
				partiallyReady = true
				d.warmPrimaryRoute(svcCtx, state, cfg.Primary, primaryCfg.Port, primaryCfg.Ready.HTTPPath)
			}

			readinessStarted := phaseStarted
			// Monitor every support service concurrently. A slow probe must not
			// hide an already-exited sibling until its own timeout expires.
			state.wg.Add(1)
			go func() {
				defer state.wg.Done()
				failure := d.waitForServiceReadinessSet(svcCtx, svcCtx, state, cfg, supportServiceNames(cfg), observer, false, "progressive")
				readinessElapsed := time.Since(readinessStarted)
				if !opts.SkipServiceBuild {
					d.recordBuildCacheProducerBenefits(svcCtx, state, state.serviceBuildDuration+readinessElapsed, failure == nil)
					// All services finished their readiness window: boot-time
					// builds are done, so capture the build caches now. Both saves
					// are async; the launch is already reported ready.
					d.savePreviewBuildCache(svcCtx, state, cfg.Install, opts, observer)
					d.savePreviewBuildCacheHome(svcCtx, state, cfg.Install, opts, observer)
				}
			}()
			return nil
		}

		// Standard: monitor all services at once and fail on the first exit or
		// failed probe, regardless of map iteration order.
		if failure := d.waitForServiceReadinessSet(ctx, svcCtx, state, cfg, allServiceNames(cfg), observer, true, "standard"); failure != nil {
			phaseErr = fmt.Errorf("%w: service %q (port %d): %s", preview.ErrServiceNotReady, failure.name, failure.port, failure.message)
			return phaseErr
		}
		readinessElapsed := time.Since(phaseStarted)
		if !opts.SkipServiceBuild {
			d.recordBuildCacheProducerBenefits(ctx, state, state.serviceBuildDuration+readinessElapsed, true)
			// All services are ready: boot-time builds are done, so capture the
			// build caches now. Both saves are async so a large GOCACHE upload does
			// not delay returning the ready preview.
			d.savePreviewBuildCache(svcCtx, state, cfg.Install, opts, observer)
			d.savePreviewBuildCacheHome(svcCtx, state, cfg.Install, opts, observer)
		}
		return nil
	}(); err != nil {
		// Readiness failed, but boot-time builds may have populated their
		// caches (and a cold compile in the build phase certainly did). Persist
		// them synchronously before the sandbox is torn down so the next launch
		// is warm instead of repeating the work that just timed out.
		if !opts.SkipServiceBuild {
			d.recordBuildCacheProducerBenefits(svcCtx, state, 0, false)
			d.flushBuildCachesBeforeCleanup(svcCtx, state, cfg.Install, opts, observer)
		}
		d.cleanupState(handle)
		return nil, err
	}
	state.runDeferredCacheSaves()

	return &preview.PreviewHandle{
		Handle:           handle,
		PrimaryPort:      primaryPort,
		InfraCredentials: infraCreds,
		PartiallyReady:   partiallyReady,
	}, nil
}

// AcknowledgePreviewHandle releases the provider-to-manager persistence fence.
// A concurrent stop cannot resurrect a handle that has already been removed.
func (d *DockerPreviewProvider) AcknowledgePreviewHandle(handle string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if state, exists := d.previews[handle]; exists {
		state.acknowledged = true
	}
}

func (d *DockerPreviewProvider) PrewarmPreviewInstallCaches(ctx context.Context, sb *agent.Sandbox, cfg *models.PreviewConfig, opts preview.StartPreviewOptions, observer preview.ServiceObserver) error {
	if cfg == nil || cfg.Install == nil {
		return nil
	}
	state := &previewState{
		handle:  "preview-cache-prewarm-" + uuid.NewString(),
		sandbox: sb,
		config:  cfg,
		infra:   map[string]*preview.InfraHandle{},
	}
	return d.runPreviewInstallWithMode(ctx, state, cfg.Install, opts, observer, previewInstallRunMode{})
}

func (d *DockerPreviewProvider) PrewarmPreviewBuildSnapshot(ctx context.Context, sb *agent.Sandbox, cfg *models.PreviewConfig, opts preview.StartPreviewOptions, observer preview.ServiceObserver) error {
	if cfg == nil {
		return nil
	}
	state := &previewState{
		handle:   "preview-build-prewarm-" + uuid.NewString(),
		sandbox:  sb,
		config:   cfg,
		opts:     opts,
		infra:    map[string]*preview.InfraHandle{},
		services: map[string]*serviceState{},
	}
	// Hold the install-phase archives until after the build phase. The
	// package-manager cache owns HomeDir directories that a build still writes
	// to — `go build` populates GOMODCACHE for any module the install command
	// did not already fetch — so archiving at the end of install would capture
	// the module cache as it stood before the compile and permanently miss those
	// downloads. The launch path gets this ordering for free (its deferred saves
	// drain after readiness); this job has to ask for it.
	if err := d.runPreviewInstallWithMode(ctx, state, cfg.Install, opts, observer, previewInstallRunMode{saveAsync: true}); err != nil {
		return fmt.Errorf("%w: %v", preview.ErrInstallFailed, err)
	}
	d.restorePreviewBuildCache(ctx, state, cfg.Install, opts, observer)
	d.restorePreviewBuildCacheHome(ctx, state, cfg.Install, opts, observer)
	if err := d.runServiceBuilds(ctx, state, cfg, opts, observer); err != nil {
		// The install itself succeeded, so its caches are still worth keeping:
		// the next attempt should not repeat a download that already worked.
		d.drainPrewarmCacheSaves(ctx, state)
		d.flushBuildCachesBeforeCleanup(ctx, state, cfg.Install, opts, observer)
		return fmt.Errorf("%w: %v", preview.ErrServiceBuildFailed, err)
	}
	// Prewarm does not start services, so an explicit service build is its only
	// observable build-cache producer. With no build command there is no benefit
	// sample to record; treating zero elapsed time as a successful producer would
	// credit every restored cache with its full cold baseline.
	if state.serviceBuildDuration > 0 {
		d.recordBuildCacheProducerBenefits(ctx, state, state.serviceBuildDuration, true)
	}
	d.drainPrewarmCacheSaves(ctx, state)
	d.flushBuildCachesBeforeCleanup(ctx, state, cfg.Install, opts, observer)
	return nil
}

// drainPrewarmCacheSaves persists the install-phase archives the build-snapshot
// prewarm held back until after its build phase. Giving up is not an error for
// the job — the snapshot it produces is its primary output — but it does mean
// the next launch pays for whatever did not land, so say so.
func (d *DockerPreviewProvider) drainPrewarmCacheSaves(ctx context.Context, state *previewState) {
	if err := state.runDeferredCacheSavesAndWait(ctx, previewPrewarmCacheDrainTimeout); err != nil {
		d.logger.Warn().Err(err).
			Msg("preview build prewarm: giving up on install cache archives; sandbox teardown may truncate them")
	}
}

// SoftRestartPreview restarts application service processes in-place while
// preserving provisioned infrastructure containers and installed dependencies.
func (d *DockerPreviewProvider) SoftRestartPreview(ctx context.Context, handle string, observer preview.ServiceObserver) (*preview.PreviewHandle, error) {
	d.mu.RLock()
	state, ok := d.previews[handle]
	d.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("preview %q not found", handle)
	}
	if state.config == nil {
		return nil, fmt.Errorf("preview %q is missing config", handle)
	}

	notifyPhaseStart(observer, "soft_restart")
	phaseStarted := time.Now()
	var phaseErr error
	defer func() {
		notifyPhaseEnd(observer, "soft_restart", phaseErr)
		if state.opts.OrgID != uuid.Nil {
			metrics.RecordSessionPreviewPhaseDuration(ctx, state.opts.OrgID.String(), "soft_restart", time.Since(phaseStarted))
		}
	}()

	state.cancelFn()
	d.terminateServiceProcesses(state)
	if err := waitForGroupBounded(ctx, &state.wg, 30*time.Second); err != nil {
		d.logger.Warn().Err(err).Str("handle", handle).Msg("soft restart: proceeding before prior service goroutines fully stopped")
	}

	svcCtx, cancelFn := context.WithCancel(context.Background())
	d.mu.Lock()
	state.cancelFn = cancelFn
	state.services = make(map[string]*serviceState)
	d.mu.Unlock()
	restartSucceeded := false
	defer func() {
		if !restartSucceeded {
			cancelFn()
		}
	}()

	infraCreds := make(map[string]preview.InfraCredential)
	d.mu.RLock()
	for name, ih := range state.infra {
		if ih != nil {
			infraCreds[name] = ih.Credential
		}
	}
	d.mu.RUnlock()
	svcEnvs := d.buildServiceEnvs(state.config, infraCreds, state.opts.ExtraEnv)

	cfg := state.config
	for name, svcCfg := range cfg.Services {
		if name == cfg.Primary {
			continue
		}
		if err := d.startService(svcCtx, state, name, svcCfg, svcEnvs[name], observer); err != nil {
			phaseErr = fmt.Errorf("start service %q: %w", name, err)
			return nil, phaseErr
		}
	}
	primaryPort := 0
	if primaryCfg, ok := cfg.Services[cfg.Primary]; ok {
		primaryPort = primaryCfg.Port
		if err := d.startService(svcCtx, state, cfg.Primary, primaryCfg, svcEnvs[cfg.Primary], observer); err != nil {
			phaseErr = fmt.Errorf("start primary service %q: %w", cfg.Primary, err)
			return nil, phaseErr
		}
	}
	d.mu.Lock()
	state.primaryPort = primaryPort
	d.mu.Unlock()

	partiallyReady := false
	if cfg.Progressive && len(cfg.Services) > 1 {
		primaryCfg, ok := cfg.Services[cfg.Primary]
		if !ok {
			phaseErr = fmt.Errorf("primary service %q is missing", cfg.Primary)
			return nil, phaseErr
		}
		timeout := defaultServiceReadinessTimeout
		if primaryCfg.Ready.TimeoutSeconds > 0 {
			timeout = time.Duration(primaryCfg.Ready.TimeoutSeconds) * time.Second
		}
		if err := d.waitForReadiness(ctx, state, cfg.Primary, primaryCfg.Port, primaryCfg.Ready.HTTPPath, timeout); err != nil {
			errMsg, tail := d.recordServiceReadinessFailure(state, cfg.Primary, err)
			notifyServiceFailed(observer, cfg.Primary, errMsg, tail)
			phaseErr = fmt.Errorf("%w: primary service %q (port %d): %s", preview.ErrServiceNotReady, cfg.Primary, primaryCfg.Port, errMsg)
			return nil, phaseErr
		}
		if err := d.verifyPrimaryReachable(ctx, state, cfg.Primary, primaryCfg.Port); err != nil {
			errMsg, tail := d.recordServiceReadinessFailure(state, cfg.Primary, err)
			notifyServiceFailed(observer, cfg.Primary, errMsg, tail)
			phaseErr = fmt.Errorf("%w: primary service %q (port %d): %s", preview.ErrServiceNotReady, cfg.Primary, primaryCfg.Port, errMsg)
			return nil, phaseErr
		}
		d.mu.Lock()
		if ss, ok := state.services[cfg.Primary]; ok {
			ss.status = models.PreviewServiceStatusReady
			notifyServiceReady(observer, cfg.Primary, primaryCfg.Port, ss.pid)
		}
		d.mu.Unlock()
		partiallyReady = true
		d.warmPrimaryRoute(svcCtx, state, cfg.Primary, primaryCfg.Port, primaryCfg.Ready.HTTPPath)
		state.wg.Add(1)
		go d.waitForSupportServicesAfterSoftRestart(svcCtx, state, observer)
		restartSucceeded = true
		return &preview.PreviewHandle{Handle: handle, PrimaryPort: primaryPort, PartiallyReady: partiallyReady}, nil
	}

	if failure := d.waitForServiceReadinessSet(ctx, svcCtx, state, cfg, allServiceNames(cfg), observer, true, "soft restart"); failure != nil {
		phaseErr = fmt.Errorf("%w: service %q (port %d): %s", preview.ErrServiceNotReady, failure.name, failure.port, failure.message)
		return nil, phaseErr
	}
	restartSucceeded = true
	return &preview.PreviewHandle{Handle: handle, PrimaryPort: primaryPort}, nil
}

func (d *DockerPreviewProvider) waitForSupportServicesAfterSoftRestart(ctx context.Context, state *previewState, observer preview.ServiceObserver) {
	defer state.wg.Done()
	d.waitForServiceReadinessSet(ctx, ctx, state, state.config, supportServiceNames(state.config), observer, false, "soft restart")
}

type serviceReadinessFailure struct {
	name    string
	port    int
	message string
}

type serviceReadinessResult struct {
	name string
	port int
	err  error
}

func allServiceNames(cfg *models.PreviewConfig) []string {
	names := make([]string, 0, len(cfg.Services))
	for name := range cfg.Services {
		names = append(names, name)
	}
	return names
}

func supportServiceNames(cfg *models.PreviewConfig) []string {
	// Sized from the full map, not len-1: an empty Services map would make
	// len-1 a negative capacity, which panics in make.
	names := make([]string, 0, len(cfg.Services))
	for name := range cfg.Services {
		if name != cfg.Primary {
			names = append(names, name)
		}
	}
	return names
}

// waitForServiceReadinessSet starts every readiness monitor immediately. In
// standard mode the first failure cancels its siblings and returns; background
// progressive monitoring records every support-service outcome independently.
func (d *DockerPreviewProvider) waitForServiceReadinessSet(ctx, warmCtx context.Context, state *previewState, cfg *models.PreviewConfig, names []string, observer preview.ServiceObserver, failFast bool, mode string) *serviceReadinessFailure {
	if len(names) == 0 {
		return nil
	}
	monitorCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan serviceReadinessResult, len(names))
	for _, name := range names {
		svcCfg := cfg.Services[name]
		go func() {
			timeout := defaultServiceReadinessTimeout
			if svcCfg.Ready.TimeoutSeconds > 0 {
				timeout = time.Duration(svcCfg.Ready.TimeoutSeconds) * time.Second
			}
			err := d.waitForReadiness(monitorCtx, state, name, svcCfg.Port, svcCfg.Ready.HTTPPath, timeout)
			if err == nil && name == cfg.Primary {
				err = d.verifyPrimaryReachable(monitorCtx, state, name, svcCfg.Port)
			}
			results <- serviceReadinessResult{name: name, port: svcCfg.Port, err: err}
		}()
	}

	markReady := func(result serviceReadinessResult) int {
		d.mu.Lock()
		defer d.mu.Unlock()
		if ss, ok := state.services[result.name]; ok {
			ss.status = models.PreviewServiceStatusReady
			return ss.pid
		}
		return 0
	}

	var firstFailure *serviceReadinessFailure
	for range names {
		result := <-results
		if result.err != nil {
			errMsg, tail := d.recordServiceReadinessFailure(state, result.name, result.err)
			d.logger.Warn().Err(result.err).Str("service", result.name).Str("readiness_mode", mode).Strs("output_tail", tail).Msg("service readiness failed")
			notifyServiceFailed(observer, result.name, errMsg, tail)
			if firstFailure == nil {
				firstFailure = &serviceReadinessFailure{name: result.name, port: result.port, message: errMsg}
			}
			if failFast {
				cancel()
				// Siblings that already reported ready still have to land in
				// state.services and the observer log. The sequential version
				// recorded everything it had processed before the failure, and
				// that snapshot is how an operator tells "one service crashed"
				// apart from "nothing came up". Anything still in flight is
				// being cancelled and is not worth waiting for; drain only what
				// has already arrived, and skip warming a route on a launch
				// that is about to be torn down.
				for draining := true; draining; {
					select {
					case queued := <-results:
						if queued.err == nil {
							pid := markReady(queued)
							d.logger.Info().Str("service", queued.name).Int("port", queued.port).Str("readiness_mode", mode).Msg("service ready")
							notifyServiceReady(observer, queued.name, queued.port, pid)
						}
					default:
						draining = false
					}
				}
				return firstFailure
			}
			continue
		}

		pid := markReady(result)
		d.logger.Info().Str("service", result.name).Int("port", result.port).Str("readiness_mode", mode).Msg("service ready")
		notifyServiceReady(observer, result.name, result.port, pid)
		if result.name == cfg.Primary {
			svcCfg := cfg.Services[result.name]
			d.warmPrimaryRoute(warmCtx, state, result.name, result.port, svcCfg.Ready.HTTPPath)
		}
	}
	return firstFailure
}

func previewConfigHasInitScripts(cfg *models.PreviewConfig) bool {
	if cfg == nil {
		return false
	}
	for _, infraCfg := range cfg.Infrastructure {
		if infraCfg.InitScript != "" {
			return true
		}
	}
	return false
}

// =============================================================================
// StopPreview
// =============================================================================

// previewStopBackgroundWaitCap bounds how long StopPreview blocks on background
// work — chiefly the post-ready build-cache uploads it deliberately awaits so a
// prewarm persists its cache.
//
// The cap must exceed how long a real save takes, or a warm-policy launch — which
// calls StopPreview the instant the preview is ready — tears the sandbox down
// mid-archive and the save can never land. At 3 minutes that is exactly what
// happened: saves of a large monorepo's build tree run 150-330s, so ~88% were
// killed by teardown (the exec surfaces it as exit 128, or 137 when the SIGKILL
// wins the race) and the cached blob stayed frozen at whatever content last
// managed to save. Every subsequent launch then restored a stale cache and
// rebuilt from near-scratch. 10 minutes clears the observed distribution with
// headroom.
//
// This is the budget for stops nobody is waiting on — a prewarm job whose whole
// purpose is to leave a warm cache behind. Interactive stops use
// PreviewStopInteractiveWaitCap instead; see StopPreviewWithBackgroundWait.
const previewStopBackgroundWaitCap = 10 * time.Minute

// The interactive counterpart lives in the preview package as
// preview.PreviewStopInteractiveWaitCap, since the manager is what selects
// between the two and this package imports that one.

// previewCacheSaveTimeout is each cache save's own self-timeout, detached from
// the launch ctx. It bounds a save that is NOT racing a stop — an interactive
// preview that keeps serving while its cache uploads — so a wedged blob store
// cannot leak the goroutine indefinitely.
//
// It does not extend a save that outruns previewStopBackgroundWaitCap. Once the
// cap expires, Manager.StopPreviewWithReason destroys the branch preview's
// sandbox as its next step, so the archive exec dies regardless of how much of
// this timeout is left. The cap, not this value, is what a warm-policy save has
// to finish inside.
const previewCacheSaveTimeout = 15 * time.Minute

// Failure-path cache persistence is best effort and must never mask the launch
// error for minutes. Independent cache sets share this one wall-clock budget.
const previewFailureCacheFlushTimeout = 30 * time.Second

// previewFailureCacheFlushGrace bounds how long the failure-path flush waits
// for cancelled saves to unwind after the budget expires. Returning while a
// save is still driving the sandbox would let cleanup and teardown race it.
const previewFailureCacheFlushGrace = 5 * time.Second

// previewPrewarmCacheDrainTimeout bounds how long the build-snapshot prewarm
// blocks draining its install-phase archives after the build phase. Those saves
// detach from the job context so a deadline cannot truncate them mid-upload,
// which leaves this ceiling as the only thing stopping a wedged blob store from
// running the job far past PREVIEW_CACHE_PREWARM_TIMEOUT while it holds a
// sandbox and a prewarm capacity slot. It matches previewStopBackgroundWaitCap,
// the existing budget for machine-driven paths that are willing to wait on a
// cache upload.
const previewPrewarmCacheDrainTimeout = previewStopBackgroundWaitCap

// waitForGroupBounded blocks until wg is done, ctx is cancelled, or maxWait
// elapses — whichever first — returning a non-nil error only when it gives up
// before wg completed. The detached goroutine finishes wg and exits; closing
// done after the receiver moved on is harmless, and the saves run under
// context.WithoutCancel so they keep going regardless of which branch wins.
func waitForGroupBounded(ctx context.Context, wg *sync.WaitGroup, maxWait time.Duration) error {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return fmt.Errorf("timed out after %s waiting for preview background work", maxWait)
	}
}

// StopPreview tears the preview down using the full background-work budget. It
// is the right entry point for prewarm and other machine-driven stops; callers
// with a human waiting should use StopPreviewWithBackgroundWait.
func (d *DockerPreviewProvider) StopPreview(ctx context.Context, handle string) error {
	return d.StopPreviewWithBackgroundWait(ctx, handle, previewStopBackgroundWaitCap)
}

// StopPreviewWithBackgroundWait is StopPreview with an explicit ceiling on how
// long it blocks awaiting post-ready cache uploads, so the caller can trade
// cache warmth against how long it is willing to make someone wait.
func (d *DockerPreviewProvider) StopPreviewWithBackgroundWait(ctx context.Context, handle string, backgroundWait time.Duration) error {
	_, err, _ := d.stopCalls.Do(handle, func() (any, error) {
		return nil, d.stopPreviewWithBackgroundWait(ctx, context.Background(), handle, backgroundWait)
	})
	return err
}

// Background ownership reconciliation uses a phase-bound cleanup context and
// cancellable singleflight wait. Interactive stops keep independent teardown
// budgets even when their HTTP caller disconnects.
func (d *DockerPreviewProvider) stopPreviewForInfrastructureCleanup(ctx context.Context, handle string) error {
	done := d.stopCalls.DoChan(handle, func() (any, error) {
		return nil, d.stopPreviewWithBackgroundWait(ctx, ctx, handle, preview.PreviewStopInteractiveWaitCap)
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case result := <-done:
		return result.Err
	}
}

func (d *DockerPreviewProvider) stopPreviewWithBackgroundWait(ctx, cleanupCtx context.Context, handle string, backgroundWait time.Duration) error {
	d.mu.Lock()
	state, ok := d.previews[handle]
	var launchCancel context.CancelFunc
	if ok {
		state.stopRequested = true
		launchCancel = state.launchCancel
	}
	d.mu.Unlock()

	if !ok {
		return d.cleanupInfrastructureHandleContext(cleanupCtx, handle)
	}
	if launchCancel != nil {
		launchCancel()
	}

	// A non-positive budget is the caller asking for the default, not for zero
	// wait (preview.PreviewStopUseProviderBackgroundBudget).
	if backgroundWait <= 0 {
		backgroundWait = previewStopBackgroundWaitCap
	}

	// Cancel all service goroutines and wait for background work to finish. The
	// wait is bounded: it intentionally blocks on the post-ready build-cache
	// uploads (so a prewarm, which stops the moment the preview is ready,
	// persists its cache), but an interactive stop must not hang on a slow blob
	// store. See previewStopBackgroundWaitCap and PreviewStopInteractiveWaitCap
	// for how the two budgets are sized.
	state.cancelFn()
	d.terminateServiceProcesses(state)
	if err := waitForGroupBounded(ctx, &state.wg, backgroundWait); err != nil {
		d.logger.Warn().Err(err).Str("handle", handle).
			Msg("stop preview: proceeding before background work finished; an in-flight build cache save may be aborted by teardown")
	}

	// Also register legacy/exact local handles. Provision registers earlier,
	// including start failures that never become part of state.infra.
	d.mu.RLock()
	for _, ih := range state.infra {
		if ih != nil {
			d.rememberInfrastructure(ih.ContainerID, ih.Credential.Host, d.infrastructureOwner(handle, state.opts), false)
		}
	}
	d.mu.RUnlock()
	cleanupErr := d.cleanupInfrastructureHandleContext(cleanupCtx, handle)

	d.mu.Lock()
	delete(d.previews, handle)
	d.mu.Unlock()

	return cleanupErr
}

const serviceTerminateTimeout = 5 * time.Second

type serviceProcessTarget struct {
	name string
	pid  int
	port int
}

func (d *DockerPreviewProvider) terminateServiceProcesses(state *previewState) {
	if d.executor == nil || state.sandbox == nil {
		return
	}

	d.mu.RLock()
	targets := make([]serviceProcessTarget, 0, len(state.services))
	for name, ss := range state.services {
		targets = append(targets, serviceProcessTarget{
			name: name,
			pid:  ss.pid,
			port: ss.port,
		})
	}
	d.mu.RUnlock()
	sort.Slice(targets, func(i, j int) bool {
		return targets[i].name < targets[j].name
	})

	for _, target := range targets {
		if target.pid <= 0 && target.port <= 0 {
			continue
		}

		termCtx, cancel := context.WithTimeout(context.Background(), serviceTerminateTimeout)
		var stderr bytes.Buffer
		exitCode, err := d.executor.Exec(termCtx, state.sandbox, buildTerminateServiceProcessCmd(target.pid, target.port), io.Discard, &stderr)
		cancel()
		if err != nil {
			d.logger.Warn().Err(err).Str("service", target.name).Msg("failed to terminate preview service process")
			continue
		}
		if exitCode != 0 {
			d.logger.Warn().
				Str("service", target.name).
				Int("exit_code", exitCode).
				Str("stderr", strings.TrimSpace(stderr.String())).
				Msg("preview service process termination command exited non-zero")
		}
	}
}

func buildTerminateServiceProcessCmd(pid, port int) string {
	var explicitPID string
	if pid > 0 {
		explicitPID = fmt.Sprintf("printf '%%s\\n' %d", pid)
	} else {
		explicitPID = ":"
	}

	var portPIDs string
	if port > 0 {
		portPIDs = fmt.Sprintf(`{
	if command -v lsof >/dev/null 2>&1; then lsof -ti :%d 2>/dev/null || true; fi
	port_hex="$(printf '%%04X' %d)"
	for table in /proc/net/tcp /proc/net/tcp6; do
		[ -r "$table" ] || continue
		awk -v p="$port_hex" '$2 ~ ":" p "$" { print $10 }' "$table"
	done | while IFS= read -r inode; do
		[ -n "$inode" ] || continue
		for fd in /proc/[0-9]*/fd/*; do
			[ -e "$fd" ] || continue
			target="$(readlink "$fd" 2>/dev/null || true)"
			if [ "$target" = "socket:[$inode]" ]; then
				pid="${fd#/proc/}"
				pid="${pid%%%%/*}"
				printf '%%s\n' "$pid"
			fi
		done
	done
}`, port, port)
	} else {
		portPIDs = ":"
	}

	collectPIDs := fmt.Sprintf("{ %s; %s; } | awk 'NF && !seen[$1]++'", explicitPID, portPIDs)
	return fmt.Sprintf(`pids="$(%s)"; if [ -n "$pids" ]; then kill $pids 2>/dev/null || true; sleep 1; kill -9 $pids 2>/dev/null || true; fi`, collectPIDs)
}

// =============================================================================
// DialPreview
// =============================================================================

func (d *DockerPreviewProvider) DialPreview(ctx context.Context, handle string) (preview.PreviewStream, error) {
	d.mu.RLock()
	state, ok := d.previews[handle]
	d.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("preview %q not found", handle)
	}

	// In Docker, the sandbox container is on the same network. We connect
	// to the sandbox's IP on the primary service port.
	sandboxIP, err := d.getSandboxIP(ctx, state.sandbox.ID)
	if err != nil {
		return nil, fmt.Errorf("resolve sandbox IP: %w", err)
	}

	addr := net.JoinHostPort(sandboxIP, fmt.Sprintf("%d", state.primaryPort))
	conn, err := d.dialPreviewAddr(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("dial preview at %s: %w", addr, err)
	}

	return &tcpPreviewStream{Conn: conn}, nil
}

func (d *DockerPreviewProvider) verifyPrimaryReachable(ctx context.Context, state *previewState, name string, port int) error {
	sandboxIP, err := d.getSandboxIP(ctx, state.sandbox.ID)
	if err != nil {
		return fmt.Errorf("external reachability check failed for service %q: resolve sandbox IP: %w", name, err)
	}

	addr := net.JoinHostPort(sandboxIP, fmt.Sprintf("%d", port))
	conn, err := d.dialPreviewAddr(ctx, addr)
	if err != nil {
		return fmt.Errorf("external reachability check failed for service %q at %s: %w", name, addr, err)
	}
	if err := conn.Close(); err != nil {
		d.logger.Debug().Err(err).Str("service", name).Str("addr", addr).Msg("external preview reachability probe close failed")
	}
	return nil
}

func (d *DockerPreviewProvider) dialPreviewAddr(ctx context.Context, addr string) (net.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, previewDialTimeout)
	defer cancel()
	return d.dialer(dialCtx, addr)
}

// =============================================================================
// PreviewStatus
// =============================================================================

func (d *DockerPreviewProvider) PreviewStatus(ctx context.Context, handle string) (*preview.PreviewStatusSnapshot, error) {
	d.mu.RLock()
	state, ok := d.previews[handle]
	if !ok {
		d.mu.RUnlock()
		return nil, fmt.Errorf("preview %q not found", handle)
	}

	snap := &preview.PreviewStatusSnapshot{}

	// Copy service state under lock to avoid races with background goroutines.
	for name, ss := range state.services {
		snap.Services = append(snap.Services, preview.ServiceSnapshot{
			Name:   name,
			Status: ss.status,
			PID:    ss.pid,
			Port:   ss.port,
			Error:  ss.err,
		})
	}

	// Collect infra snapshot data under lock, then release before Docker API calls.
	type infraInfo struct {
		name, template, containerID, host string
		port                              int
	}
	infraList := make([]infraInfo, 0, len(state.infra))
	for name, ih := range state.infra {
		infraList = append(infraList, infraInfo{
			name: name, template: ih.Template, containerID: ih.ContainerID,
			host: ih.Credential.Host, port: ih.Credential.Port,
		})
	}
	d.mu.RUnlock()

	// Check actual container health outside the lock.
	for _, info := range infraList {
		infraStatus := models.PreviewInfraStatusHealthy
		if info.containerID != "" {
			inspectResp, err := d.client.ContainerInspect(ctx, info.containerID)
			if err != nil {
				infraStatus = models.PreviewInfraStatusUnhealthy
			} else if !inspectResp.State.Running {
				infraStatus = models.PreviewInfraStatusFailed
			}
		}
		snap.Infrastructure = append(snap.Infrastructure, preview.InfraSnapshot{
			Name:        info.name,
			Template:    info.template,
			ContainerID: info.containerID,
			Status:      infraStatus,
			Host:        info.host,
			Port:        info.port,
		})
	}

	return snap, nil
}

// =============================================================================
// Infrastructure provisioning
// =============================================================================

func (d *DockerPreviewProvider) provisionInfra(
	ctx context.Context,
	sb *agent.Sandbox,
	previewHandle, infraName string,
	infraCfg models.InfrastructureConfig,
	tmpl preview.InfraTemplate,
	launchOpts ...preview.StartPreviewOptions,
) (*preview.InfraHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: preview launch canceled: %v", preview.ErrInfraStartFailed, err)
	}
	networkName, err := d.resolveSandboxNetwork(ctx, sb.ID)
	if err != nil {
		return nil, fmt.Errorf("resolve sandbox network: %w", err)
	}

	handlePrefix := previewHandle
	if len(handlePrefix) > 12 {
		handlePrefix = handlePrefix[:12]
	}
	containerName := fmt.Sprintf("preview-%s-%s", infraName, handlePrefix)
	cred, err := buildInfraCredential(infraName, containerName, tmpl.DefaultPort)
	if err != nil {
		return nil, fmt.Errorf("generate credential for %q: %w", infraName, err)
	}

	// Ensure the image is on the host before asking Docker to create the
	// container. Worker hosts only pre-pull the 143-server / 143-sandbox /
	// headless-shell images; infrastructure templates (postgres-N,
	// redis-N, mysql-N) are pulled lazily on first use so adding a new
	// template doesn't require re-provisioning workers.
	if err := d.ensureImage(ctx, tmpl.Image); err != nil {
		return nil, err
	}
	imageConfig, err := d.client.ImageInspect(ctx, tmpl.Image)
	if err != nil {
		return nil, fmt.Errorf("%w: inspect image volumes: %v", preview.ErrInfraImageUnavailable, err)
	}
	var opts preview.StartPreviewOptions
	if len(launchOpts) > 0 {
		opts = launchOpts[0]
	}
	owner := d.infrastructureOwner(previewHandle, opts)
	labels := infrastructureLabels(owner, infraName, time.Now())
	labels[infrastructureSandboxLabel] = sb.ID
	var mounts []mount.Mount
	if imageConfig.Config != nil {
		paths := make([]string, 0, len(imageConfig.Config.Volumes))
		for target := range imageConfig.Config.Volumes {
			paths = append(paths, target)
		}
		sort.Strings(paths)
		for _, target := range paths {
			volumeLabels := infrastructureLabels(owner, infraName, time.Now())
			volumeLabels[infrastructureVolumeKindLabel] = "anonymous"
			mounts = append(mounts, mount.Mount{Type: mount.TypeVolume, Target: target, VolumeOptions: &mount.VolumeOptions{Labels: volumeLabels}})
		}
	}

	env := d.buildInfraEnv(infraCfg.Template, cred)
	memLimit := int64(tmpl.DefaultMemMB) * 1024 * 1024
	cpuNanos := int64(tmpl.DefaultCPU * 1e9)

	resp, err := d.client.ContainerCreate(ctx,
		&container.Config{
			Image:    tmpl.Image,
			Env:      env,
			Hostname: containerName,
			Labels:   labels,
		},
		&container.HostConfig{
			Resources: container.Resources{
				Memory:   memLimit,
				NanoCPUs: cpuNanos,
			},
			NetworkMode: container.NetworkMode(networkName),
			Mounts:      mounts,
			// The worker bridge allow-list trusts source addresses. Without
			// NET_RAW a process in this container (reachable by its session's
			// sandbox) can't forge ARP or IP to impersonate the worker.
			CapDrop: []string{"NET_RAW"},
		},
		&network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{
				networkName: {Aliases: []string{containerName}},
			},
		},
		nil,
		containerName,
	)
	if err != nil {
		// A transport failure may follow a successful daemon create. A name
		// conflict is never ours to clean up; all other uncertain results must
		// be inspected for the complete ownership tuple before removal.
		if (!definitiveInfrastructureCreateRejection(err) || resp.ID != "") && !cerrdefs.IsConflict(err) && validInfrastructureOwner(owner) {
			d.rememberInfrastructure(containerName, containerName, owner, true)
			if cleanupErr := d.cleanupInfrastructureHandle(previewHandle); cleanupErr != nil {
				d.logger.Warn().Err(cleanupErr).Str("handle", previewHandle).Msg("failed to clean up uncertain infrastructure creation")
			}
		}
		return nil, fmt.Errorf("%w: create container for image %q: %v", preview.ErrInfraStartFailed, tmpl.Image, err)
	}
	d.rememberInfrastructure(resp.ID, containerName, owner, false)
	if err := ctx.Err(); err != nil {
		if cleanupErr := d.cleanupInfrastructureHandle(previewHandle); cleanupErr != nil {
			d.logger.Warn().Err(cleanupErr).Str("handle", previewHandle).Msg("failed to remove infrastructure created after launch cancellation")
		}
		return nil, fmt.Errorf("%w: launch canceled after container creation: %v", preview.ErrInfraStartFailed, err)
	}

	if err := d.client.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		if cleanupErr := d.cleanupInfrastructureHandle(previewHandle); cleanupErr != nil {
			d.logger.Warn().Err(cleanupErr).Str("container_id", resp.ID).Msg("failed to remove container after start failure")
		}
		return nil, fmt.Errorf("%w: start container: %v", preview.ErrInfraStartFailed, err)
	}
	if err := ctx.Err(); err != nil {
		if cleanupErr := d.cleanupInfrastructureHandle(previewHandle); cleanupErr != nil {
			d.logger.Warn().Err(cleanupErr).Str("handle", previewHandle).Msg("failed to remove infrastructure started after launch cancellation")
		}
		return nil, fmt.Errorf("%w: launch canceled after container start: %v", preview.ErrInfraStartFailed, err)
	}

	return &preview.InfraHandle{
		InfraName:   infraName,
		Template:    infraCfg.Template,
		ContainerID: resp.ID,
		Credential:  cred,
	}, nil
}

// ensureImage makes sure the named image is present on the local Docker
// host, pulling it from the registry on demand if it isn't. Concurrent
// callers for the same image ref share a single pull (singleflight) so two
// preview starts hitting a missing image don't fan out two redundant
// streams.
//
// Failures are wrapped with preview.ErrInfraImageUnavailable so the HTTP
// handler can map them to a specific error code that names the image, rather
// than burying the cause inside a generic "failed to start preview".
func (d *DockerPreviewProvider) ensureImage(ctx context.Context, ref string) error {
	_, err, _ := d.imagePulls.Do(ref, func() (any, error) {
		return nil, d.pullImage(ctx, ref)
	})
	return err
}

func (d *DockerPreviewProvider) pullImage(ctx context.Context, ref string) error {
	if _, err := d.client.ImageInspect(ctx, ref); err == nil {
		return nil
	} else if !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("%w: inspect %q: %v", preview.ErrInfraImageUnavailable, ref, err)
	}

	d.logger.Info().Str("image", ref).Msg("preview infra image missing on host; pulling from registry")
	start := time.Now()

	pullCtx, cancel := context.WithTimeout(ctx, imagePullTimeout)
	defer cancel()

	rc, err := d.client.ImagePull(pullCtx, ref, image.PullOptions{})
	if err != nil {
		return fmt.Errorf("%w: pull %q: %v", preview.ErrInfraImageUnavailable, ref, err)
	}
	defer rc.Close()

	// Docker streams pull progress as one JSON object per line. Errors
	// surface as `{"errorDetail": {...}, "error": "..."}` events that the
	// daemon does NOT report via the ImagePull return value — if we just
	// drain to /dev/null we lose the actual reason (auth failure, manifest
	// unknown, rate limit) and only see "image not present after pull",
	// which is useless for debugging.
	if pullErr := scanPullStreamForError(rc); pullErr != nil {
		return fmt.Errorf("%w: pull %q: %v", preview.ErrInfraImageUnavailable, ref, pullErr)
	}

	// Confirm the image actually landed. Catches the rare case where the
	// stream finished cleanly but no errorDetail was emitted yet the image
	// isn't present (e.g., daemon-side race during prune).
	if _, err := d.client.ImageInspect(pullCtx, ref); err != nil {
		return fmt.Errorf("%w: image %q not present after pull: %v", preview.ErrInfraImageUnavailable, ref, err)
	}

	d.logger.Info().Str("image", ref).Dur("elapsed", time.Since(start)).Msg("preview infra image pulled successfully")
	return nil
}

// scanPullStreamForError reads Docker's pull-progress NDJSON stream, drains
// it (the pull only completes once the daemon-side reader is done), and
// returns the first errorDetail it sees (or nil for a clean pull). The
// stream format is documented at
// https://docs.docker.com/reference/api/engine/version/v1.45/#tag/Image/operation/ImageCreate
// — each line is a JSON object with optional `status`, `progress`,
// `errorDetail`, or `error` fields.
func scanPullStreamForError(r io.Reader) error {
	type pullEvent struct {
		Error       string `json:"error"`
		ErrorDetail struct {
			Message string `json:"message"`
		} `json:"errorDetail"`
	}
	var firstErr error
	scanner := bufio.NewScanner(r)
	// Pull progress events are short, but a Pulling-from line on a big
	// image can stretch; bump the buffer ceiling well above bufio's
	// default 64KiB so we never trip on it.
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev pullEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			// Malformed line; ignore and keep draining so the daemon
			// finishes writing.
			continue
		}
		if firstErr == nil {
			switch {
			case ev.ErrorDetail.Message != "":
				firstErr = fmt.Errorf("%s", ev.ErrorDetail.Message)
			case ev.Error != "":
				firstErr = fmt.Errorf("%s", ev.Error)
			}
		}
	}
	if err := scanner.Err(); err != nil && firstErr == nil {
		return fmt.Errorf("read pull stream: %w", err)
	}
	return firstErr
}

func (d *DockerPreviewProvider) buildInfraEnv(template string, cred preview.InfraCredential) []string {
	switch {
	case strings.HasPrefix(template, "postgres"):
		return []string{
			fmt.Sprintf("POSTGRES_USER=%s", cred.Username),
			fmt.Sprintf("POSTGRES_PASSWORD=%s", cred.Password),
			fmt.Sprintf("POSTGRES_DB=%s", cred.Database),
		}
	case strings.HasPrefix(template, "redis"):
		return []string{
			fmt.Sprintf("REDIS_PASSWORD=%s", cred.Password),
		}
	case strings.HasPrefix(template, "mysql"):
		return []string{
			fmt.Sprintf("MYSQL_ROOT_PASSWORD=%s", cred.Password),
			fmt.Sprintf("MYSQL_USER=%s", cred.Username),
			fmt.Sprintf("MYSQL_PASSWORD=%s", cred.Password),
			fmt.Sprintf("MYSQL_DATABASE=%s", cred.Database),
		}
	default:
		return nil
	}
}

func (d *DockerPreviewProvider) waitForInfraHealth(ctx context.Context, containerID string, tmpl preview.InfraTemplate) error {
	deadline := time.NewTimer(60 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("health check timed out after 60 seconds")
		case <-tick.C:
			// Run the health check command inside the container.
			execResp, err := d.client.ContainerExecCreate(ctx, containerID, container.ExecOptions{
				Cmd:          tmpl.HealthCmd,
				AttachStdout: true,
				AttachStderr: true,
			})
			if err != nil {
				continue // container might not be ready yet
			}

			attachResp, err := d.client.ContainerExecAttach(ctx, execResp.ID, container.ExecAttachOptions{})
			if err != nil {
				continue
			}
			// Drain buffered output before closing to prevent fd leaks.
			_, _ = io.Copy(io.Discard, attachResp.Reader)
			attachResp.Close()

			// Check exit code.
			inspectResp, err := d.client.ContainerExecInspect(ctx, execResp.ID)
			if err != nil {
				continue
			}
			if inspectResp.ExitCode == 0 {
				return nil
			}
		}
	}
}

func (d *DockerPreviewProvider) runInitScript(
	ctx context.Context,
	sb *agent.Sandbox,
	ih *preview.InfraHandle,
	infraCfg models.InfrastructureConfig,
) error {
	// Read the init script from the sandbox filesystem.
	scriptContent, err := d.executor.ReadFile(ctx, sb, infraCfg.InitScript)
	if err != nil {
		return fmt.Errorf("read init script %q: %w", infraCfg.InitScript, err)
	}

	// Pipe the script into the infrastructure container's client tool.
	var clientCmd []string
	switch {
	case strings.HasPrefix(infraCfg.Template, "postgres"):
		clientCmd = []string{"psql", "-U", ih.Credential.Username, "-d", ih.Credential.Database}
	case strings.HasPrefix(infraCfg.Template, "mysql"):
		clientCmd = []string{"sh", "-c", fmt.Sprintf("MYSQL_PWD=%s mysql -u %s %s", shellEscape(ih.Credential.Password), shellEscape(ih.Credential.Username), shellEscape(ih.Credential.Database))}
	default:
		return fmt.Errorf("init scripts not supported for template %q", infraCfg.Template)
	}

	execResp, err := d.client.ContainerExecCreate(ctx, ih.ContainerID, container.ExecOptions{
		Cmd:          clientCmd,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return fmt.Errorf("exec create for init script: %w", err)
	}

	attachResp, err := d.client.ContainerExecAttach(ctx, execResp.ID, container.ExecAttachOptions{})
	if err != nil {
		return fmt.Errorf("exec attach for init script: %w", err)
	}
	defer attachResp.Close()

	// Send script content to stdin.
	if _, err := attachResp.Conn.Write(scriptContent); err != nil {
		return fmt.Errorf("write init script to stdin: %w", err)
	}
	if err := attachResp.CloseWrite(); err != nil {
		return fmt.Errorf("close stdin for init script: %w", err)
	}

	// Wait for execution and check exit code.
	inspectCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-inspectCtx.Done():
			return inspectCtx.Err()
		case <-tick.C:
			inspect, err := d.client.ContainerExecInspect(inspectCtx, execResp.ID)
			if err != nil {
				return fmt.Errorf("inspect init script exec: %w", err)
			}
			if !inspect.Running {
				if inspect.ExitCode != 0 {
					return fmt.Errorf("init script exited with code %d", inspect.ExitCode)
				}
				return nil
			}
		}
	}
}

// =============================================================================
// Preview install management
// =============================================================================

const previewInstallRuntimeVersion = "docker-preview-install-v1"

type previewInstallCacheKey struct {
	RuntimeVersion  string                      `json:"runtime_version"`
	SandboxProvider string                      `json:"sandbox_provider,omitempty"`
	SandboxCacheABI string                      `json:"sandbox_cache_abi,omitempty"`
	Command         []string                    `json:"command"`
	Cwd             string                      `json:"cwd"`
	Lockfiles       []previewInstallLockfileKey `json:"lockfiles"`
	CleanPaths      []string                    `json:"clean_paths"`
	VerifyPaths     []string                    `json:"verify_paths"`
	TimeoutSeconds  int                         `json:"timeout_seconds"`
}

type previewInstallLockfileKey struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// previewInstallRunMode selects how the install phase treats cache work. The
// launch path optimizes for time-to-ready; prewarm jobs optimize for producing
// caches, which is the opposite trade in both fields.
type previewInstallRunMode struct {
	// saveAsync defers archive/upload work until after the readiness-critical
	// path. Prewarm jobs save synchronously because cache creation is the whole
	// job and there is no readiness path to protect.
	saveAsync bool
	// skipWhenAlreadyValid lets a launch whose sandbox already satisfies the
	// exact install marker and verify_paths return before any remote cache
	// lookup. Prewarm jobs must never take it: a prewarm sandbox cloned or
	// hydrated from a workspace that already installed would otherwise report
	// success while producing nothing.
	skipWhenAlreadyValid bool
}

func (d *DockerPreviewProvider) runPreviewInstall(ctx context.Context, state *previewState, install *models.PreviewInstallConfig, opts preview.StartPreviewOptions, observer preview.ServiceObserver) error {
	return d.runPreviewInstallWithMode(ctx, state, install, opts, observer, previewInstallRunMode{
		saveAsync:            true,
		skipWhenAlreadyValid: true,
	})
}

func (d *DockerPreviewProvider) runPreviewInstallWithMode(ctx context.Context, state *previewState, install *models.PreviewInstallConfig, opts preview.StartPreviewOptions, observer preview.ServiceObserver, mode previewInstallRunMode) error {
	if install == nil {
		return nil
	}
	timeout := time.Duration(install.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(preview.DefaultInstallTimeoutSeconds) * time.Second
	}

	dependencyPaths, dependencyCacheEnabled := preview.ResolvePreviewInstallCachePaths(install)
	cacheRestorableVerifyPaths := preview.CacheRestorablePreviewInstallVerifyPaths(install.VerifyPaths)
	packageManagerPaths, packageManagers, packageManagerCacheEnabled := preview.ResolvePreviewInstallPackageManagerCachePaths(install)
	var dependencyCacheKey string
	var dependencyLockfiles []preview.PreviewInstallLockfileKey
	var placementKey string
	var packageManagerCacheKey string
	var packageManagerLockfiles []preview.PreviewInstallLockfileKey
	var packageManagerPlacementKey string
	forceInstallAfterDependencyRestoreFailure := false
	// dependencyRestoredThisLaunch records that the install-output blob for
	// dependencyCacheKey was extracted into this sandbox during this launch,
	// making a post-hit save byte-identical re-archival of the same key.
	dependencyRestoredThisLaunch := false
	var packageManagerRestoredHit *preview.DependencyCacheHit
	var dependencyRestoredHit *preview.DependencyCacheHit
	var packageManagerColdSampleHit *preview.DependencyCacheHit
	var dependencyColdSampleHit *preview.DependencyCacheHit

	markerCheckStarted := time.Now()
	notifyPhaseStart(observer, "install_marker_check")
	cacheKey, err := d.computePreviewInstallCacheKey(ctx, state.sandbox, install)
	if err != nil {
		notifyPhaseEnd(observer, "install_marker_check", err)
		metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "install_marker_check", time.Since(markerCheckStarted))
		notifyInstallFailed(observer, err.Error(), nil)
		return err
	}
	markerPath := fmt.Sprintf(".143/cache/preview-install/%s.done", cacheKey)
	markerExists := d.previewInstallMarkerExists(ctx, state.sandbox, markerPath)
	// Equivalent to previewInstallCacheValid, minus its re-read of the marker
	// we just read. This runs on every warm launch, so the saved sandbox
	// round-trip is latency off the critical path. Matching that helper, an
	// empty verify_paths list is satisfied by the marker alone.
	//
	// This is intentionally a WorkDir-only signal. A startup snapshot can make
	// it true in a fresh sandbox while HomeDir is still cold because preview
	// snapshots archive WorkDir only. Only an explicitly retained sandbox may
	// use it to suppress the HomeDir package-manager restore below.
	installValidBeforeRestore := markerExists &&
		(len(cacheRestorableVerifyPaths) == 0 ||
			d.previewInstallVerifyPathsSatisfied(ctx, state.sandbox, cacheRestorableVerifyPaths))
	notifyPhaseEnd(observer, "install_marker_check", nil)
	metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "install_marker_check", time.Since(markerCheckStarted))
	validInstallFastPath := installValidBeforeRestore && mode.skipWhenAlreadyValid
	if validInstallFastPath && opts.RetainedSandbox {
		// The retained sandbox already satisfies the exact install key and its
		// declared output contract. Restoring either remote cache cannot improve
		// correctness and only adds archive download/extraction latency.
		//
		// Skipping the restore also skips the only place a launch would have
		// noticed that no remote entry backs this key, so queue a best-effort
		// repopulation behind readiness. Without it an evicted entry could only
		// ever be healed by a cold sandbox.
		notifyPackageManagerCacheRestore(observer, "skipped_install_valid", "", 0, nil)
		notifyDependencyCacheRestore(observer, "skipped_install_valid", "", 0, nil)
		if opts.OrgID != uuid.Nil {
			metrics.RecordSessionPackageManagerCacheRestore(ctx, opts.OrgID.String(), "skipped_install_valid", 0)
			metrics.RecordSessionDependencyCacheRestore(ctx, opts.OrgID.String(), "skipped_install_valid", 0)
		}
		d.logger.Info().Str("marker", markerPath).Msg("preview install cache hit in retained sandbox; remote restores skipped")
		d.deferMissingInstallOutputCacheSave(ctx, state, install, opts, observer, dependencyPaths, dependencyCacheEnabled, cacheKey)
		return nil
	}

	pathCache, hasPathCache := d.dependencyCache.(preview.PreviewPathCache)
	if d.packageManagerCacheEnabled && d.dependencyCache != nil && hasPathCache && packageManagerCacheEnabled && opts.OrgID != uuid.Nil && opts.RepositoryID != uuid.Nil {
		if len(packageManagerPaths) == 0 {
			notifyPackageManagerCacheRestore(observer, "skipped_no_paths", "", 0, nil)
			metrics.RecordSessionPackageManagerCacheRestore(ctx, opts.OrgID.String(), "skipped_no_paths", 0)
		} else {
			var keyErr error
			keyStarted := time.Now()
			notifyPhaseStart(observer, "package_manager_cache_key")
			packageManagerCacheKey, packageManagerLockfiles, keyErr = preview.ComputePreviewPackageManagerCacheKey(ctx, d.executor, state.sandbox, install, packageManagerPaths, packageManagers)
			if keyErr != nil {
				notifyPhaseEnd(observer, "package_manager_cache_key", keyErr)
				metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "package_manager_cache_key", time.Since(keyStarted))
				notifyPackageManagerCacheRestore(observer, "key_failed", "", 0, keyErr)
				metrics.RecordSessionPackageManagerCacheRestore(ctx, opts.OrgID.String(), "key_failed", 0)
				d.logger.Warn().Err(keyErr).Msg("preview package-manager cache key unavailable; continuing cold")
			} else {
				configDigest := opts.ConfigDigest
				if configDigest == "" {
					if digest, digestErr := preview.ComputePreviewConfigDigest(state.config); digestErr == nil {
						configDigest = digest
					}
				}
				computedPlacementKey, placementErr := preview.ComputePreviewDependencyCachePlacementKey(opts.OrgID, opts.RepositoryID, state.config.Name, configDigest, install, packageManagerPaths)
				if placementErr != nil {
					d.logger.Warn().Err(placementErr).Str("cache_key", packageManagerCacheKey).Msg("preview package-manager cache placement key unavailable")
				} else {
					packageManagerPlacementKey = computedPlacementKey
				}
				notifyPhaseEnd(observer, "package_manager_cache_key", nil)
				metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "package_manager_cache_key", time.Since(keyStarted))

				lookupStarted := time.Now()
				notifyPhaseStart(observer, "package_manager_cache_lookup")
				hit, findErr := pathCache.FindPathCache(ctx, opts.OrgID, opts.RepositoryID, models.PreviewCacheKindPackageManager, packageManagerCacheKey)
				if findErr != nil {
					notifyPhaseEnd(observer, "package_manager_cache_lookup", findErr)
					metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "package_manager_cache_lookup", time.Since(lookupStarted))
					notifyPackageManagerCacheRestore(observer, "restore_failed", packageManagerCacheKey, 0, findErr)
					metrics.RecordSessionPackageManagerCacheRestore(ctx, opts.OrgID.String(), "restore_failed", time.Since(lookupStarted))
					d.logger.Warn().Err(findErr).Str("cache_key", packageManagerCacheKey).Msg("preview package-manager cache lookup failed; continuing cold")
				} else if hit == nil {
					notifyPhaseEnd(observer, "package_manager_cache_lookup", nil)
					metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "package_manager_cache_lookup", time.Since(lookupStarted))
					notifyPackageManagerCacheRestore(observer, "miss", packageManagerCacheKey, 0, nil)
					metrics.RecordSessionPackageManagerCacheRestore(ctx, opts.OrgID.String(), "miss", time.Since(lookupStarted))
				} else {
					notifyPhaseEnd(observer, "package_manager_cache_lookup", nil)
					metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "package_manager_cache_lookup", time.Since(lookupStarted))
					restoreStarted := time.Now()
					notifyPhaseStart(observer, "package_manager_cache_restore")
					if restoreErr := pathCache.RestorePathCache(ctx, state.sandbox, hit, models.PreviewCacheRootHomeDir); restoreErr != nil {
						if errors.Is(restoreErr, preview.ErrDependencyCacheNotWorthRestoring) && hit.Entry.ProducerDurationMS == 0 {
							packageManagerColdSampleHit = hit
						}
						status := dependencyCacheRestoreStatus(restoreErr)
						notifyPhaseEnd(observer, "package_manager_cache_restore", restoreErr)
						notifyPackageManagerCacheRestore(observer, status, packageManagerCacheKey, hit.Entry.SizeBytes, restoreErr)
						metrics.RecordSessionPackageManagerCacheRestore(ctx, opts.OrgID.String(), status, time.Since(restoreStarted))
						metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "package_manager_cache_restore", time.Since(restoreStarted))
						d.logger.Warn().Err(restoreErr).Str("cache_key", packageManagerCacheKey).Msg("preview package-manager cache restore failed; continuing cold")
					} else {
						packageManagerRestoredHit = hit
						notifyPhaseEnd(observer, "package_manager_cache_restore", nil)
						notifyPackageManagerCacheRestore(observer, "restored", packageManagerCacheKey, hit.Entry.SizeBytes, nil)
						metrics.RecordSessionPackageManagerCacheRestore(ctx, opts.OrgID.String(), "restored", time.Since(restoreStarted))
						metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "package_manager_cache_restore", time.Since(restoreStarted))
						d.logger.Info().Str("cache_key", packageManagerCacheKey).Int64("size_bytes", hit.Entry.SizeBytes).Msg("preview package-manager cache restored")
					}
				}
			}
		}
	} else {
		notifyPackageManagerCacheRestore(observer, "disabled", "", 0, nil)
		if opts.OrgID != uuid.Nil {
			metrics.RecordSessionPackageManagerCacheRestore(ctx, opts.OrgID.String(), "disabled", 0)
		}
	}

	if validInstallFastPath {
		// A WorkDir startup snapshot already supplied the install outputs, so the
		// dependency-output archive cannot improve this launch. HomeDir is not in
		// that snapshot, however, and the package-manager lifecycle above must be
		// allowed to restore it before service builds run.
		notifyDependencyCacheRestore(observer, "skipped_install_valid", "", 0, nil)
		if opts.OrgID != uuid.Nil {
			metrics.RecordSessionDependencyCacheRestore(ctx, opts.OrgID.String(), "skipped_install_valid", 0)
		}
		// The valid WorkDir, not the HomeDir restore, caused preview.install to
		// skip. Record a zero-benefit observation so cost-aware admission does not
		// incorrectly credit the restore with the full cold-install baseline.
		d.recordCacheProducerBenefits(ctx, pathCache, nil, []*preview.DependencyCacheHit{packageManagerRestoredHit}, 0, true)
		d.logger.Info().Str("marker", markerPath).Msg("preview install cache hit; dependency restore skipped after HomeDir cache lifecycle")
		d.deferMissingInstallOutputCacheSave(ctx, state, install, opts, observer, dependencyPaths, dependencyCacheEnabled, cacheKey)
		return nil
	}

	if d.dependencyCache != nil && dependencyCacheEnabled && opts.OrgID != uuid.Nil && opts.RepositoryID != uuid.Nil {
		var keyErr error
		keyStarted := time.Now()
		notifyPhaseStart(observer, "dependency_cache_key")
		dependencyCacheKey, dependencyLockfiles, keyErr = preview.ComputePreviewDependencyCacheKey(ctx, d.executor, state.sandbox, install, dependencyPaths)
		if keyErr != nil {
			notifyPhaseEnd(observer, "dependency_cache_key", keyErr)
			metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "dependency_cache_key", time.Since(keyStarted))
			notifyDependencyCacheRestore(observer, "restore_failed", "", 0, keyErr)
			metrics.RecordSessionDependencyCacheRestore(ctx, opts.OrgID.String(), "restore_failed", 0)
			d.logger.Warn().Err(keyErr).Msg("preview dependency cache key unavailable; continuing cold")
		} else {
			configDigest := opts.ConfigDigest
			if configDigest == "" {
				if digest, digestErr := preview.ComputePreviewConfigDigest(state.config); digestErr == nil {
					configDigest = digest
				}
			}
			computedPlacementKey, placementErr := preview.ComputePreviewDependencyCachePlacementKey(opts.OrgID, opts.RepositoryID, state.config.Name, configDigest, install, dependencyPaths)
			if placementErr != nil {
				d.logger.Warn().Err(placementErr).Str("cache_key", dependencyCacheKey).Msg("preview dependency cache placement key unavailable")
			} else {
				placementKey = computedPlacementKey
			}
			notifyPhaseEnd(observer, "dependency_cache_key", nil)
			metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "dependency_cache_key", time.Since(keyStarted))
			if !markerExists && len(cacheRestorableVerifyPaths) == 0 {
				// Without declared verify_paths there is no contract proving a
				// restored tree reproduces install output, and commands like
				// `npm ci` wipe restored paths anyway — restoring first would
				// only add latency to a cold start that must run install.
				notifyDependencyCacheRestore(observer, "skipped_marker_missing", dependencyCacheKey, 0, nil)
				metrics.RecordSessionDependencyCacheRestore(ctx, opts.OrgID.String(), "skipped_marker_missing", 0)
				d.logger.Info().Str("cache_key", dependencyCacheKey).Str("marker", markerPath).Msg("preview dependency cache restore skipped: install marker absent and no verify_paths declared")
			} else {
				lookupStarted := time.Now()
				notifyPhaseStart(observer, "dependency_cache_lookup")
				hit, findErr := d.dependencyCache.Find(ctx, opts.OrgID, opts.RepositoryID, dependencyCacheKey)
				if findErr != nil {
					notifyPhaseEnd(observer, "dependency_cache_lookup", findErr)
					metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "dependency_cache_lookup", time.Since(lookupStarted))
					notifyDependencyCacheRestore(observer, "restore_failed", dependencyCacheKey, 0, findErr)
					metrics.RecordSessionDependencyCacheRestore(ctx, opts.OrgID.String(), "restore_failed", time.Since(lookupStarted))
					d.logger.Warn().Err(findErr).Str("cache_key", dependencyCacheKey).Msg("preview dependency cache lookup failed; continuing cold")
				} else if hit == nil {
					notifyPhaseEnd(observer, "dependency_cache_lookup", nil)
					metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "dependency_cache_lookup", time.Since(lookupStarted))
					notifyDependencyCacheRestore(observer, "miss", dependencyCacheKey, 0, nil)
					metrics.RecordSessionDependencyCacheRestore(ctx, opts.OrgID.String(), "miss", time.Since(lookupStarted))
					d.logger.Info().Str("cache_key", dependencyCacheKey).Msg("preview dependency cache miss")
				} else {
					notifyPhaseEnd(observer, "dependency_cache_lookup", nil)
					metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "dependency_cache_lookup", time.Since(lookupStarted))
					restoreStarted := time.Now()
					notifyPhaseStart(observer, "dependency_cache_restore")
					if restoreErr := d.dependencyCache.Restore(ctx, state.sandbox, hit); restoreErr != nil {
						if errors.Is(restoreErr, preview.ErrDependencyCacheNotWorthRestoring) && hit.Entry.ProducerDurationMS == 0 {
							dependencyColdSampleHit = hit
						}
						forceInstallAfterDependencyRestoreFailure = true
						status := dependencyCacheRestoreStatus(restoreErr)
						notifyPhaseEnd(observer, "dependency_cache_restore", restoreErr)
						notifyDependencyCacheRestore(observer, status, dependencyCacheKey, hit.Entry.SizeBytes, restoreErr)
						metrics.RecordSessionDependencyCacheRestore(ctx, opts.OrgID.String(), status, time.Since(restoreStarted))
						metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "dependency_cache_restore", time.Since(restoreStarted))
						d.logger.Warn().Err(restoreErr).Str("cache_key", dependencyCacheKey).Msg("preview dependency cache restore failed; continuing cold")
					} else {
						notifyPhaseEnd(observer, "dependency_cache_restore", nil)
						dependencyRestoredThisLaunch = true
						dependencyRestoredHit = hit
						restoreStatus := "restored"
						if !markerExists {
							// Cold start: the cache key proves this blob was
							// produced by this exact install command against
							// these exact lockfile contents on this sandbox
							// image. When the repo's declared verify_paths are
							// all present after restore, writing the marker
							// lets the install phase skip entirely.
							if d.previewInstallVerifyPathsSatisfied(ctx, state.sandbox, cacheRestorableVerifyPaths) {
								if markerErr := d.writePreviewInstallMarker(ctx, state.sandbox, markerPath); markerErr != nil {
									d.logger.Warn().Err(markerErr).Str("marker", markerPath).Msg("preview dependency cache restore satisfied verify_paths but marker write failed; running install")
								} else {
									restoreStatus = "restored_satisfied_install"
								}
							} else {
								d.logger.Info().Str("cache_key", dependencyCacheKey).Msg("preview dependency cache restored but verify_paths incomplete; running install")
							}
						}
						notifyDependencyCacheRestore(observer, restoreStatus, dependencyCacheKey, hit.Entry.SizeBytes, nil)
						metrics.RecordSessionDependencyCacheRestore(ctx, opts.OrgID.String(), restoreStatus, time.Since(restoreStarted))
						metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "dependency_cache_restore", time.Since(restoreStarted))
						d.logger.Info().Str("cache_key", dependencyCacheKey).Int64("size_bytes", hit.Entry.SizeBytes).Str("result", restoreStatus).Msg("preview dependency cache restored")
					}
				}
			}
		}
	} else {
		notifyDependencyCacheRestore(observer, "disabled", "", 0, nil)
		if opts.OrgID != uuid.Nil {
			metrics.RecordSessionDependencyCacheRestore(ctx, opts.OrgID.String(), "disabled", 0)
		}
	}

	// Restore runs only when the install marker exists, because first-ever
	// cold starts will run preview.install and clean_paths may wipe restored
	// files before the install command can use them. With a marker present,
	// restore can satisfy verify_paths and skip preview.install entirely.
	if !forceInstallAfterDependencyRestoreFailure && d.previewInstallCacheValid(ctx, state.sandbox, markerPath, cacheRestorableVerifyPaths) {
		if installValidBeforeRestore {
			// The sandbox already satisfied the contract before either restore
			// ran, so neither one caused this skip and neither may claim its
			// cold baseline as benefit. Only prewarm reaches this with an
			// already-valid install — the launch path short-circuits above —
			// and over-crediting here would corrupt the very signal cost-aware
			// admission uses to decide whether restoring is worth it.
			d.recordCacheProducerBenefits(ctx, pathCache, nil,
				[]*preview.DependencyCacheHit{dependencyRestoredHit, packageManagerRestoredHit}, 0, true)
		} else {
			// Only the workdir install-output restore can create verify_paths or
			// the install marker. The home-directory package-manager cache may
			// make a subsequently executed install faster, but it cannot cause
			// this skip.
			d.recordCacheProducerBenefits(ctx, pathCache,
				[]*preview.DependencyCacheHit{dependencyRestoredHit},
				[]*preview.DependencyCacheHit{packageManagerRestoredHit}, 0, true)
		}
		d.logger.Info().Str("marker", markerPath).Msg("preview install cache hit")
		if dependencyRestoredThisLaunch {
			// The blob for this exact key was just extracted into the
			// sandbox; re-archiving byte-identical content would burn
			// sandbox CPU/IO while services boot. Restore already touched
			// the cache entry and refreshed worker-local blobs.
			notifyDependencyCacheSave(observer, "skipped_fresh_restore", dependencyCacheKey, 0, nil)
			if opts.OrgID != uuid.Nil {
				metrics.RecordSessionDependencyCacheSave(ctx, opts.OrgID.String(), "skipped_fresh_restore", 0)
			}
			d.logger.Debug().Str("cache_key", dependencyCacheKey).Msg("preview dependency cache save skipped: blob restored this launch")
		} else {
			d.saveDependencyCache(ctx, state, install, opts, dependencyCacheKey, placementKey, dependencyPaths, dependencyLockfiles, observer, mode.saveAsync, 0)
		}
		return nil
	}
	if forceInstallAfterDependencyRestoreFailure {
		d.logger.Info().Str("marker", markerPath).Msg("preview install cache ignored after dependency cache restore failure")
	}

	cmd, err := buildPreviewInstallCommand(install, markerPath)
	if err != nil {
		notifyInstallFailed(observer, err.Error(), nil)
		return err
	}
	outputTail := make([]string, 0, serviceTailLines)
	appendTail := func(line []byte) {
		text := string(line)
		if len(outputTail) >= serviceTailLines {
			outputTail = outputTail[1:]
		}
		outputTail = append(outputTail, text)
		notifyInstallOutput(observer, text)
		d.logger.Debug().Str("output", text).Msg("preview install output")
	}
	installCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	installStarted := time.Now()
	stderrSplitter := &previewLineSplitter{onLine: appendTail}
	notifyPhaseStart(observer, "install_build")
	notifyPhaseStart(observer, "install_command")
	exitCode, err := d.executor.ExecStream(installCtx, state.sandbox, cmd, appendTail, stderrSplitter)
	stderrSplitter.flush()
	metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "install_build", time.Since(installStarted))
	if err != nil || exitCode != 0 {
		d.recordCacheProducerBenefits(ctx, pathCache, nil, []*preview.DependencyCacheHit{packageManagerRestoredHit, dependencyRestoredHit}, 0, false)
		errMsg := formatPreviewInstallError(exitCode, err, timeout, installCtx.Err())
		notifyPhaseEnd(observer, "install_command", fmt.Errorf("%s", errMsg))
		metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "install_command", time.Since(installStarted))
		notifyPhaseEnd(observer, "install_build", fmt.Errorf("%s", errMsg))
		notifyInstallFailed(observer, errMsg, outputTail)
		return fmt.Errorf("%s", errMsg)
	}
	notifyPhaseEnd(observer, "install_command", nil)
	state.installProducerDuration = time.Since(installStarted)
	d.recordCacheProducerBaselines(ctx, pathCache, []*preview.DependencyCacheHit{packageManagerColdSampleHit, dependencyColdSampleHit}, state.installProducerDuration)
	d.recordCacheProducerBenefits(ctx, pathCache, []*preview.DependencyCacheHit{packageManagerRestoredHit, dependencyRestoredHit}, nil, state.installProducerDuration, true)
	metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "install_command", time.Since(installStarted))
	notifyPhaseEnd(observer, "install_build", nil)
	d.logger.Info().Str("marker", markerPath).Msg("preview install completed")
	packageManagerProducerDurationMS := observedColdProducerDurationMS(state.installProducerDuration, packageManagerRestoredHit == nil)
	dependencyProducerDurationMS := observedColdProducerDurationMS(state.installProducerDuration, dependencyRestoredHit == nil)
	d.savePackageManagerCache(ctx, state, install, opts, packageManagerCacheKey, packageManagerPlacementKey, packageManagerPaths, packageManagers, packageManagerLockfiles, observer, mode.saveAsync, packageManagerProducerDurationMS)
	d.saveDependencyCache(ctx, state, install, opts, dependencyCacheKey, placementKey, dependencyPaths, dependencyLockfiles, observer, mode.saveAsync, dependencyProducerDurationMS)
	return nil
}

func (d *DockerPreviewProvider) savePackageManagerCache(ctx context.Context, state *previewState, install *models.PreviewInstallConfig, opts preview.StartPreviewOptions, cacheKey, placementKey string, paths, packageManagers []string, lockfiles []preview.PreviewInstallLockfileKey, observer preview.ServiceObserver, async bool, producerDurationMS int64) {
	pathCache, ok := d.dependencyCache.(preview.PreviewPathCache)
	if !d.packageManagerCacheEnabled || d.dependencyCache == nil || !ok || cacheKey == "" || len(paths) == 0 {
		notifyPackageManagerCacheSave(observer, "skipped", cacheKey, 0, nil)
		if opts.OrgID != uuid.Nil {
			metrics.RecordSessionPackageManagerCacheSave(context.Background(), opts.OrgID.String(), "skipped", 0)
		}
		return
	}
	lockHashes := make(map[string]string, len(lockfiles))
	for _, lockfile := range lockfiles {
		lockHashes[lockfile.Path] = lockfile.SHA256
	}
	metadata := preview.DependencyCacheMetadata{
		Kind:               models.PreviewCacheKindPackageManager,
		Root:               models.PreviewCacheRootHomeDir,
		OrgID:              opts.OrgID,
		RepoID:             opts.RepositoryID,
		SessionID:          opts.SessionID,
		PlacementKey:       placementKey,
		InstallCommand:     append([]string(nil), install.Command...),
		EffectivePaths:     append([]string(nil), paths...),
		PackageManagers:    append([]string(nil), packageManagers...),
		LockfileHashes:     lockHashes,
		Lockfiles:          lockfiles,
		ProducerDurationMS: producerDurationMS,
	}
	save := func() {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), previewCacheSaveTimeout)
		defer cancel()
		started := time.Now()
		result, err := pathCache.SavePathCache(saveCtx, state.sandbox, preview.PreviewPathCacheSaveSpec{
			Kind:     models.PreviewCacheKindPackageManager,
			Root:     models.PreviewCacheRootHomeDir,
			CacheKey: cacheKey,
			Paths:    paths,
			Metadata: metadata,
		})
		if err != nil {
			notifyPackageManagerCacheSave(observer, "save_failed", cacheKey, 0, err)
			metrics.RecordSessionPackageManagerCacheSave(saveCtx, opts.OrgID.String(), "save_failed", time.Since(started))
			d.logger.Warn().Err(err).Str("cache_key", cacheKey).Msg("preview package-manager cache save failed")
			return
		}
		notifyPackageManagerCacheSave(observer, "saved", cacheKey, result.SizeBytes, nil)
		metrics.RecordSessionPackageManagerCacheSave(saveCtx, opts.OrgID.String(), "saved", time.Since(started))
	}
	if async {
		state.deferCacheSave(save)
		return
	}
	save()
}

// deferMissingInstallOutputCacheSave queues a repopulation of the install-output
// cache for a launch that skipped both the remote restore and preview.install
// because the sandbox already satisfied the install contract. Such a launch
// never looks the key up, so an entry that was evicted, expired, or lost to a
// failed save on the cold launch that created this sandbox would otherwise stay
// missing until some unrelated cold sandbox happened to recreate it.
//
// Everything here — the key computation, the lookup, and the archive — runs
// behind readiness, so the fast path stays fast. When an entry already exists
// this costs one metadata query and nothing else.
//
// installCacheKey is the key whose marker validated at install time. Because the
// dependency key is computed later than that marker was trusted, the workspace
// could have moved underneath: an install script or a service running a
// lockfile-rewriting command (`npm install` rather than `npm ci`) would leave
// the tree matching the old lockfiles while the new key names the new ones.
// Recomputing the install key and requiring it to match closes that window.
func (d *DockerPreviewProvider) deferMissingInstallOutputCacheSave(ctx context.Context, state *previewState, install *models.PreviewInstallConfig, opts preview.StartPreviewOptions, observer preview.ServiceObserver, dependencyPaths []string, dependencyCacheEnabled bool, installCacheKey string) {
	if d.dependencyCache == nil || !dependencyCacheEnabled || len(dependencyPaths) == 0 {
		return
	}
	if opts.OrgID == uuid.Nil || opts.RepositoryID == uuid.Nil {
		return
	}
	state.deferCacheSave(func() {
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), previewCacheSaveTimeout)
		defer cancel()
		currentInstallKey, err := d.computePreviewInstallCacheKey(probeCtx, state.sandbox, install)
		if err != nil {
			d.logger.Warn().Err(err).Msg("preview install-output cache repopulation skipped: install key unavailable")
			return
		}
		if currentInstallKey != installCacheKey {
			d.logger.Info().
				Str("install_key", installCacheKey).
				Str("current_install_key", currentInstallKey).
				Msg("preview install-output cache repopulation skipped: workspace inputs changed after the install check")
			return
		}
		cacheKey, lockfiles, err := preview.ComputePreviewDependencyCacheKey(probeCtx, d.executor, state.sandbox, install, dependencyPaths)
		if err != nil {
			d.logger.Warn().Err(err).Msg("preview install-output cache repopulation skipped: cache key unavailable")
			return
		}
		hit, err := d.dependencyCache.Find(probeCtx, opts.OrgID, opts.RepositoryID, cacheKey)
		if err != nil {
			d.logger.Warn().Err(err).Str("cache_key", cacheKey).Msg("preview install-output cache repopulation skipped: lookup failed")
			return
		}
		if hit != nil {
			return
		}
		configDigest := opts.ConfigDigest
		if configDigest == "" {
			if digest, digestErr := preview.ComputePreviewConfigDigest(state.config); digestErr == nil {
				configDigest = digest
			}
		}
		var placementKey string
		if computed, placementErr := preview.ComputePreviewDependencyCachePlacementKey(opts.OrgID, opts.RepositoryID, state.config.Name, configDigest, install, dependencyPaths); placementErr != nil {
			d.logger.Warn().Err(placementErr).Str("cache_key", cacheKey).Msg("preview install-output cache repopulation placement key unavailable")
		} else {
			placementKey = computed
		}
		d.logger.Info().Str("cache_key", cacheKey).Msg("preview install-output cache missing behind a valid install marker; repopulating")
		// Already inside a deferred save goroutine: saving asynchronously here
		// would append to a queue that has been drained and will never run
		// again, so this save must be synchronous.
		//
		// The producer duration is unknown — no install ran — so it is recorded
		// as a legacy baseline, which forces one cold sample before the entry
		// takes part in cost-aware admission.
		d.saveDependencyCache(probeCtx, state, install, opts, cacheKey, placementKey, dependencyPaths, lockfiles, observer, false, 0)
	})
}

func (d *DockerPreviewProvider) saveDependencyCache(ctx context.Context, state *previewState, install *models.PreviewInstallConfig, opts preview.StartPreviewOptions, cacheKey, placementKey string, paths []string, lockfiles []preview.PreviewInstallLockfileKey, observer preview.ServiceObserver, async bool, producerDurationMS int64) {
	if d.dependencyCache == nil || cacheKey == "" || len(paths) == 0 {
		notifyDependencyCacheSave(observer, "skipped", cacheKey, 0, nil)
		if opts.OrgID != uuid.Nil {
			metrics.RecordSessionDependencyCacheSave(context.Background(), opts.OrgID.String(), "skipped", 0)
		}
		return
	}
	lockHashes := make(map[string]string, len(lockfiles))
	for _, lockfile := range lockfiles {
		lockHashes[lockfile.Path] = lockfile.SHA256
	}
	metadata := preview.DependencyCacheMetadata{
		Kind:               models.PreviewCacheKindInstallOutput,
		Root:               models.PreviewCacheRootWorkDir,
		OrgID:              opts.OrgID,
		RepoID:             opts.RepositoryID,
		SessionID:          opts.SessionID,
		PlacementKey:       placementKey,
		InstallCommand:     append([]string(nil), install.Command...),
		EffectivePaths:     append([]string(nil), paths...),
		LockfileHashes:     lockHashes,
		Lockfiles:          lockfiles,
		ProducerDurationMS: producerDurationMS,
	}
	// Build caches (e.g. turbo's dir inside node_modules) belong to the
	// build_output kind: keeping them out of install-output blobs avoids
	// archiving a concurrently-restored subtree and keeps the two kinds'
	// invalidation independent.
	excludePaths, _ := preview.ResolvePreviewBuildCachePaths(install)
	save := func() {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), previewCacheSaveTimeout)
		defer cancel()
		started := time.Now()
		pathCache, hasPathCache := d.dependencyCache.(preview.PreviewPathCache)
		var result preview.DependencyCacheSaveResult
		var err error
		if hasPathCache {
			result, err = pathCache.SavePathCache(saveCtx, state.sandbox, preview.PreviewPathCacheSaveSpec{
				Kind:         models.PreviewCacheKindInstallOutput,
				Root:         models.PreviewCacheRootWorkDir,
				CacheKey:     cacheKey,
				Paths:        paths,
				Metadata:     metadata,
				ExcludePaths: excludePaths,
			})
		} else {
			result, err = d.dependencyCache.Save(saveCtx, state.sandbox, cacheKey, paths, metadata)
		}
		if err != nil {
			notifyDependencyCacheSave(observer, "save_failed", cacheKey, 0, err)
			metrics.RecordSessionDependencyCacheSave(saveCtx, opts.OrgID.String(), "save_failed", time.Since(started))
			d.logger.Warn().Err(err).Str("cache_key", cacheKey).Msg("preview dependency cache save failed")
			return
		}
		notifyDependencyCacheSave(observer, "saved", cacheKey, result.SizeBytes, nil)
		metrics.RecordSessionDependencyCacheSave(saveCtx, opts.OrgID.String(), "saved", time.Since(started))
	}
	if async {
		state.deferCacheSave(save)
		return
	}
	save()
}

// logBuildCacheKeyDiagnostics emits one structured record capturing every input
// that feeds a build-output placement key, the resulting key, the exact bytes
// hashed, and the lookup outcome.
//
// TEMPORARY INSTRUMENTATION (diagnosing build-cache misses across launches whose
// config looks identical): emit it on two launches and diff the fields —
// key_payload_json alone usually shows what moved; config_json and the dual
// config_digest_* fields cover the case where the digest itself is the unstable
// input (e.g. opts.ConfigDigest empty → recomputed from a per-launch state.config).
// root is "workdir" or "home"; runtimeVersion is the matching slot constant;
// outcome is one of disabled|key_failed|hit|miss|lookup_failed. Safe to delete
// once the unstable input is identified.
func (d *DockerPreviewProvider) logBuildCacheKeyDiagnostics(
	state *previewState,
	opts preview.StartPreviewOptions,
	install *models.PreviewInstallConfig,
	root string,
	runtimeVersion string,
	paths []string,
	pathsEnabled bool,
	configDigestUsed string,
	computedKey string,
	outcome string,
	hitKey string,
) {
	var configName string
	if state != nil && state.config != nil {
		configName = state.config.Name
	}
	// Recompute the digest from state.config regardless of which source the key
	// actually used, so we can tell whether opts.ConfigDigest was empty and the
	// key fell back to a digest derived from a possibly per-launch state.config.
	recomputedDigest, _ := preview.ComputePreviewConfigDigest(stateConfig(state))
	digestSource := "opts.ConfigDigest"
	if strings.TrimSpace(opts.ConfigDigest) == "" {
		digestSource = "recomputed_from_state_config"
	}

	ev := d.logger.Info().
		Str("diag", "build_cache_key").
		Str("root", root).
		Str("runtime_version", runtimeVersion).
		Str("outcome", outcome).
		Str("preview_handle", previewHandle(state)).
		Str("org_id", opts.OrgID.String()).
		Str("repo_id", opts.RepositoryID.String()).
		Str("session_id", opts.SessionID.String()).
		Str("config_name", configName).
		Str("config_digest_used", configDigestUsed).
		Str("config_digest_opts", opts.ConfigDigest).
		Str("config_digest_recomputed", recomputedDigest).
		Str("config_digest_source", digestSource).
		Bool("paths_enabled", pathsEnabled).
		Strs("resolved_paths", paths).
		Str("computed_key", computedKey)
	if hitKey != "" {
		ev = ev.Str("hit_key", hitKey)
	}

	// Raw, pre-normalization install inputs so ordering/whitespace drift is visible.
	if install != nil {
		ev = ev.
			Strs("install_command", install.Command).
			Str("install_cwd", install.Cwd).
			Strs("install_lockfiles", install.Lockfiles).
			Strs("install_clean_paths", install.CleanPaths)
		if install.Cache != nil && install.Cache.Build != nil {
			if buildJSON, mErr := json.Marshal(install.Cache.Build); mErr == nil {
				ev = ev.RawJSON("install_cache_build", buildJSON)
			}
		}
	}

	// The exact bytes that get SHA-256'd into the key — the primary diff target.
	if dbgKey, payloadJSON, dErr := preview.PreviewBuildCacheKeyDebug(runtimeVersion, opts.OrgID, opts.RepositoryID, configName, configDigestUsed, install, paths); dErr == nil {
		ev = ev.Str("key_payload_json", payloadJSON)
		// Sanity check: the debug recompute must reproduce the production key.
		if computedKey != "" && dbgKey != computedKey {
			ev = ev.Str("key_payload_mismatch", dbgKey)
		}
	}

	// Full committed preview config feeding config_digest_recomputed. Runtime
	// secret env/files are json:"-" and excluded, so no secret values appear.
	if state != nil && state.config != nil {
		if cfgJSON, mErr := json.Marshal(state.config); mErr == nil {
			ev = ev.RawJSON("config_json", cfgJSON)
		}
	}

	ev.Msg("build cache key diagnostics")
}

func stateConfig(state *previewState) *models.PreviewConfig {
	if state == nil {
		return nil
	}
	return state.config
}

func previewHandle(state *previewState) string {
	if state == nil {
		return ""
	}
	return state.handle
}

// restorePreviewBuildCache restores the latest build-output blob (e.g.
// Turborepo's local cache) into the sandbox workdir. It runs after the install
// phase so install commands that wipe node_modules cannot delete the restored
// tree, and before services start so boot-time builds get cache hits.
func (d *DockerPreviewProvider) restorePreviewBuildCache(ctx context.Context, state *previewState, install *models.PreviewInstallConfig, opts preview.StartPreviewOptions, observer preview.ServiceObserver) {
	pathCache, hasPathCache := d.dependencyCache.(preview.PreviewPathCache)
	if d.dependencyCache == nil || !hasPathCache || opts.OrgID == uuid.Nil || opts.RepositoryID == uuid.Nil {
		notifyBuildCacheRestore(observer, "disabled", "", 0, nil)
		if opts.OrgID != uuid.Nil {
			metrics.RecordSessionBuildCacheRestore(ctx, opts.OrgID.String(), "disabled", 0)
		}
		return
	}
	paths, enabled := preview.ResolvePreviewBuildCachePaths(install)
	if !enabled {
		d.logBuildCacheKeyDiagnostics(state, opts, install, "workdir", preview.PreviewBuildCacheRuntimeVersion, paths, false, strings.TrimSpace(opts.ConfigDigest), "", "disabled", "")
		notifyBuildCacheRestore(observer, "disabled", "", 0, nil)
		metrics.RecordSessionBuildCacheRestore(ctx, opts.OrgID.String(), "disabled", 0)
		return
	}
	configDigest := opts.ConfigDigest
	if configDigest == "" {
		if digest, digestErr := preview.ComputePreviewConfigDigest(state.config); digestErr == nil {
			configDigest = digest
		}
	}
	cacheKey, err := preview.ComputePreviewBuildCacheKey(opts.OrgID, opts.RepositoryID, state.config.Name, configDigest, install, paths)
	if err != nil {
		d.logBuildCacheKeyDiagnostics(state, opts, install, "workdir", preview.PreviewBuildCacheRuntimeVersion, paths, true, configDigest, "", "key_failed", "")
		notifyBuildCacheRestore(observer, "key_failed", "", 0, err)
		metrics.RecordSessionBuildCacheRestore(ctx, opts.OrgID.String(), "key_failed", 0)
		d.logger.Warn().Err(err).Msg("preview build cache key unavailable; continuing cold")
		return
	}
	state.buildCacheKey = cacheKey
	state.buildCachePaths = paths

	lookupStarted := time.Now()
	notifyPhaseStart(observer, "build_cache_lookup")
	hit, findErr := pathCache.FindPathCache(ctx, opts.OrgID, opts.RepositoryID, models.PreviewCacheKindBuildOutput, cacheKey)
	notifyPhaseEnd(observer, "build_cache_lookup", findErr)
	metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "build_cache_lookup", time.Since(lookupStarted))
	{
		outcome := "hit"
		hitKey := ""
		if findErr != nil {
			outcome = "lookup_failed"
		} else if hit == nil {
			outcome = "miss"
		} else {
			hitKey = cacheKey // FindPathCache matched this exact key
		}
		d.logBuildCacheKeyDiagnostics(state, opts, install, "workdir", preview.PreviewBuildCacheRuntimeVersion, paths, true, configDigest, cacheKey, outcome, hitKey)
	}
	if findErr != nil {
		notifyBuildCacheRestore(observer, "restore_failed", cacheKey, 0, findErr)
		metrics.RecordSessionBuildCacheRestore(ctx, opts.OrgID.String(), "restore_failed", time.Since(lookupStarted))
		d.logger.Warn().Err(findErr).Str("cache_key", cacheKey).Msg("preview build cache lookup failed; continuing cold")
		return
	}
	if hit == nil {
		notifyBuildCacheRestore(observer, "miss", cacheKey, 0, nil)
		metrics.RecordSessionBuildCacheRestore(ctx, opts.OrgID.String(), "miss", time.Since(lookupStarted))
		d.logger.Info().Str("cache_key", cacheKey).Msg("preview build cache miss")
		return
	}
	restoreStarted := time.Now()
	notifyPhaseStart(observer, "build_cache_restore")
	restoreErr := pathCache.RestorePathCache(ctx, state.sandbox, hit, models.PreviewCacheRootWorkDir)
	notifyPhaseEnd(observer, "build_cache_restore", restoreErr)
	metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "build_cache_restore", time.Since(restoreStarted))
	if restoreErr != nil {
		if errors.Is(restoreErr, preview.ErrDependencyCacheNotWorthRestoring) && hit.Entry.ProducerDurationMS == 0 {
			state.buildCacheColdSampleHit = hit
		}
		status := dependencyCacheRestoreStatus(restoreErr)
		notifyBuildCacheRestore(observer, status, cacheKey, hit.Entry.SizeBytes, restoreErr)
		metrics.RecordSessionBuildCacheRestore(ctx, opts.OrgID.String(), status, time.Since(restoreStarted))
		d.logger.Warn().Err(restoreErr).Str("cache_key", cacheKey).Msg("preview build cache restore failed; continuing cold")
		return
	}
	var restoredMeta preview.DependencyCacheMetadata
	if err := json.Unmarshal(hit.Entry.Metadata, &restoredMeta); err == nil {
		state.buildCacheRestoredChecksum = restoredMeta.ChecksumSHA256
	}
	state.buildCacheRestoredHit = hit
	notifyBuildCacheRestore(observer, "restored", cacheKey, hit.Entry.SizeBytes, nil)
	metrics.RecordSessionBuildCacheRestore(ctx, opts.OrgID.String(), "restored", time.Since(restoreStarted))
	d.logger.Info().Str("cache_key", cacheKey).Int64("size_bytes", hit.Entry.SizeBytes).Msg("preview build cache restored")
}

func dependencyCacheRestoreStatus(err error) string {
	switch {
	case errors.Is(err, preview.ErrDependencyCacheNotWorthRestoring):
		return "skipped_cost"
	case errors.Is(err, context.DeadlineExceeded):
		return "restore_timeout"
	default:
		return "restore_failed"
	}
}

func observedProducerDurationMS(duration time.Duration) int64 {
	if duration <= 0 {
		return 0
	}
	return max(duration.Milliseconds(), int64(1))
}

func observedColdProducerDurationMS(duration time.Duration, producerWasCold bool) int64 {
	if !producerWasCold {
		return 0
	}
	return observedProducerDurationMS(duration)
}

func compactCacheHits(hits []*preview.DependencyCacheHit) []*preview.DependencyCacheHit {
	compacted := make([]*preview.DependencyCacheHit, 0, len(hits))
	seen := make(map[uuid.UUID]struct{}, len(hits))
	for _, hit := range hits {
		if hit == nil {
			continue
		}
		if hit.Entry.ID != uuid.Nil {
			if _, ok := seen[hit.Entry.ID]; ok {
				continue
			}
			seen[hit.Entry.ID] = struct{}{}
		}
		compacted = append(compacted, hit)
	}
	return compacted
}

// recordCacheProducerBenefits attributes only the end-to-end producer work
// actually avoided by a restore. Benefit-bearing hits share one aggregate
// budget, preventing several independently-restored caches from each claiming
// the full cold install/build duration. zeroBenefitHits record successful but
// non-contributing restores — a restore that demonstrably saved nothing because
// the work it would have avoided had already been done.
//
// A failed producer records nothing at all. The install or build never ran to
// completion, so there is no marginal benefit to observe; a zero sample there
// would be a measurement the launch did not make. Recording it anyway drags the
// admission average toward zero, so a branch that fails to build a few times in
// a row would switch off its own warm start and then be slower to fix.
func (d *DockerPreviewProvider) recordCacheProducerBenefits(ctx context.Context, cache preview.PreviewPathCache, benefitHits, zeroBenefitHits []*preview.DependencyCacheHit, producerElapsed time.Duration, producerSucceeded bool) {
	if cache == nil || !producerSucceeded {
		return
	}
	benefitHits = compactCacheHits(benefitHits)
	zeroBenefitHits = compactCacheHits(zeroBenefitHits)
	if len(benefitHits) == 0 && len(zeroBenefitHits) == 0 {
		return
	}

	var totalBenefit time.Duration
	if len(benefitHits) > 0 {
		var coldBaseline time.Duration
		for _, hit := range benefitHits {
			baseline := time.Duration(hit.Entry.ProducerDurationMS) * time.Millisecond
			if baseline > coldBaseline {
				coldBaseline = baseline
			}
		}
		if coldBaseline > producerElapsed {
			totalBenefit = coldBaseline - producerElapsed
		}
	}
	perHitBenefit := time.Duration(0)
	if len(benefitHits) > 0 {
		perHitBenefit = totalBenefit / time.Duration(len(benefitHits))
	}

	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	for _, hit := range benefitHits {
		if err := cache.RecordPathCacheProducerBenefit(recordCtx, hit, perHitBenefit); err != nil {
			d.logger.Warn().Err(err).Str("cache_key", hit.Entry.CacheKey).Msg("failed to record preview cache marginal producer benefit")
		}
	}
	for _, hit := range zeroBenefitHits {
		if err := cache.RecordPathCacheProducerBenefit(recordCtx, hit, 0); err != nil {
			d.logger.Warn().Err(err).Str("cache_key", hit.Entry.CacheKey).Msg("failed to record zero preview cache marginal producer benefit")
		}
	}
}

func (d *DockerPreviewProvider) recordCacheProducerBaselines(ctx context.Context, cache preview.PreviewPathCache, hits []*preview.DependencyCacheHit, baseline time.Duration) {
	if cache == nil || baseline <= 0 {
		return
	}
	hits = compactCacheHits(hits)
	if len(hits) == 0 {
		return
	}
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	for _, hit := range hits {
		if err := cache.RecordPathCacheProducerBaseline(recordCtx, hit, baseline); err != nil {
			d.logger.Warn().Err(err).Str("cache_key", hit.Entry.CacheKey).Msg("failed to record preview cache cold producer baseline")
		}
	}
}

func restoredBuildCacheHits(state *previewState) []*preview.DependencyCacheHit {
	if state == nil {
		return nil
	}
	hits := make([]*preview.DependencyCacheHit, 0, len(state.buildCacheHomeSets)+1)
	hits = append(hits, state.buildCacheRestoredHit)
	for _, set := range state.buildCacheHomeSets {
		hits = append(hits, set.restoredHit)
	}
	return compactCacheHits(hits)
}

func coldSampleBuildCacheHits(state *previewState) []*preview.DependencyCacheHit {
	if state == nil {
		return nil
	}
	hits := make([]*preview.DependencyCacheHit, 0, len(state.buildCacheHomeSets)+1)
	hits = append(hits, state.buildCacheColdSampleHit)
	for _, set := range state.buildCacheHomeSets {
		hits = append(hits, set.coldSampleHit)
	}
	return compactCacheHits(hits)
}

func (d *DockerPreviewProvider) recordBuildCacheProducerBenefits(ctx context.Context, state *previewState, producerElapsed time.Duration, producerSucceeded bool) {
	if state == nil || state.buildCacheBenefitRecorded {
		return
	}
	state.buildCacheBenefitRecorded = true
	if producerSucceeded {
		state.buildCacheProducerDuration = producerElapsed
	}
	if pathCache, ok := d.dependencyCache.(preview.PreviewPathCache); ok {
		if producerSucceeded {
			d.recordCacheProducerBaselines(ctx, pathCache, coldSampleBuildCacheHits(state), producerElapsed)
			d.recordCacheProducerBenefits(ctx, pathCache, restoredBuildCacheHits(state), nil, producerElapsed, true)
		} else {
			d.recordCacheProducerBenefits(ctx, pathCache, nil, restoredBuildCacheHits(state), 0, false)
		}
	}
}

// restorePreviewBuildCacheHome restores GOCACHE and GOMODCACHE as independent
// bounded blobs. The two restores run concurrently, so a slow module archive
// cannot serialize behind (or block) the compiled-object cache.
func (d *DockerPreviewProvider) restorePreviewBuildCacheHome(ctx context.Context, state *previewState, install *models.PreviewInstallConfig, opts preview.StartPreviewOptions, observer preview.ServiceObserver) {
	pathCache, hasPathCache := d.dependencyCache.(preview.PreviewPathCache)
	if d.dependencyCache == nil || !hasPathCache || opts.OrgID == uuid.Nil || opts.RepositoryID == uuid.Nil {
		return
	}
	paths, enabled := preview.ResolvePreviewBuildCacheHomePaths(install)
	if !enabled {
		d.logBuildCacheKeyDiagnostics(state, opts, install, "home", preview.PreviewBuildCacheHomeRuntimeVersion, paths, false, strings.TrimSpace(opts.ConfigDigest), "", "disabled", "")
		return
	}
	configDigest := opts.ConfigDigest
	if configDigest == "" {
		if digest, digestErr := preview.ComputePreviewConfigDigest(state.config); digestErr == nil {
			configDigest = digest
		}
	}
	sets := make([]*previewBuildCacheSet, 0, len(paths))
	for _, cachePath := range paths {
		name := "gocache"
		if cachePath == "go/pkg/mod" {
			name = "gomodcache"
		}
		cacheKey, err := preview.ComputePreviewBuildCacheHomeKey(opts.OrgID, opts.RepositoryID, state.config.Name, configDigest, install, []string{cachePath})
		if err != nil {
			d.logBuildCacheKeyDiagnostics(state, opts, install, "home_"+name, preview.PreviewBuildCacheHomeRuntimeVersion, []string{cachePath}, true, configDigest, "", "key_failed", "")
			d.logger.Warn().Err(err).Str("cache_set", name).Msg("preview home build cache key unavailable; continuing cold")
			continue
		}
		sets = append(sets, &previewBuildCacheSet{name: name, key: cacheKey, paths: []string{cachePath}})
	}
	state.buildCacheHomeSets = sets

	phaseStarted := time.Now()
	notifyPhaseStart(observer, "build_cache_home_restore")
	var wg sync.WaitGroup
	for _, set := range sets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			phasePrefix := "build_cache_home_" + set.name
			lookupStarted := time.Now()
			hit, findErr := pathCache.FindPathCache(ctx, opts.OrgID, opts.RepositoryID, models.PreviewCacheKindBuildOutput, set.key)
			metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), phasePrefix+"_lookup", time.Since(lookupStarted))
			if findErr != nil {
				set.restoreErr = findErr
				d.logger.Warn().Err(findErr).Str("cache_set", set.name).Str("cache_key", set.key).Msg("preview home build cache lookup failed; continuing cold")
				return
			}
			if hit == nil {
				notifyBuildCacheRestore(observer, "miss", set.key, 0, nil)
				metrics.RecordSessionBuildCacheRestore(ctx, opts.OrgID.String(), "miss", time.Since(lookupStarted))
				return
			}
			restoreStarted := time.Now()
			restoreErr := pathCache.RestorePathCache(ctx, state.sandbox, hit, models.PreviewCacheRootHomeDir)
			metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), phasePrefix+"_restore", time.Since(restoreStarted))
			if restoreErr != nil {
				if errors.Is(restoreErr, preview.ErrDependencyCacheNotWorthRestoring) && hit.Entry.ProducerDurationMS == 0 {
					set.coldSampleHit = hit
				}
				set.restoreErr = restoreErr
				status := dependencyCacheRestoreStatus(restoreErr)
				notifyBuildCacheRestore(observer, status, set.key, hit.Entry.SizeBytes, restoreErr)
				metrics.RecordSessionBuildCacheRestore(ctx, opts.OrgID.String(), status, time.Since(restoreStarted))
				d.logger.Warn().Err(restoreErr).Str("cache_set", set.name).Str("cache_key", set.key).Msg("preview home build cache restore skipped or failed; continuing cold")
				return
			}
			var restoredMeta preview.DependencyCacheMetadata
			if err := json.Unmarshal(hit.Entry.Metadata, &restoredMeta); err == nil {
				set.restoredChecksum = restoredMeta.ChecksumSHA256
			}
			set.restoredHit = hit
			notifyBuildCacheRestore(observer, "restored", set.key, hit.Entry.SizeBytes, nil)
			metrics.RecordSessionBuildCacheRestore(ctx, opts.OrgID.String(), "restored", time.Since(restoreStarted))
		}()
	}
	wg.Wait()
	// Surface every set's failure on the shared phase end. The pre-split path
	// reported its restore error here, and dropping it would report a phase
	// that degraded to a cold build as clean.
	var restoreErrs []error
	for _, set := range sets {
		if set.restoreErr != nil {
			restoreErrs = append(restoreErrs, fmt.Errorf("%s: %w", set.name, set.restoreErr))
		}
	}
	notifyPhaseEnd(observer, "build_cache_home_restore", errors.Join(restoreErrs...))
	metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "build_cache_home_restore", time.Since(phaseStarted))
}

// saveBuildCacheSet synchronously archives one build-output cache set (either
// the workdir or home root) under a latest-wins key: each save overwrites the
// same slot, and the build tool's own content hashing makes a stale blob
// degrade to partial hits rather than wrong output. SkipIfChecksum avoids
// re-uploading when the tree is byte-identical to what was restored. It is safe
// to call from a goroutine; idempotency across call sites is the caller's job
// (via the per-set sync.Once).
func (d *DockerPreviewProvider) saveBuildCacheSet(ctx context.Context, state *previewState, opts preview.StartPreviewOptions, observer preview.ServiceObserver, install *models.PreviewInstallConfig, root models.PreviewCacheRoot, cacheKey string, paths []string, skipIfChecksum string) {
	d.saveBuildCacheSetWithMode(ctx, state, opts, observer, install, root, cacheKey, paths, skipIfChecksum, true)
}

func (d *DockerPreviewProvider) saveBuildCacheSetWithMode(ctx context.Context, state *previewState, opts preview.StartPreviewOptions, observer preview.ServiceObserver, install *models.PreviewInstallConfig, root models.PreviewCacheRoot, cacheKey string, paths []string, skipIfChecksum string, detachFromCancellation bool) {
	pathCache, hasPathCache := d.dependencyCache.(preview.PreviewPathCache)
	if d.dependencyCache == nil || !hasPathCache || install == nil || cacheKey == "" || len(paths) == 0 {
		notifyBuildCacheSave(observer, "skipped", cacheKey, 0, nil)
		if opts.OrgID != uuid.Nil {
			metrics.RecordSessionBuildCacheSave(context.Background(), opts.OrgID.String(), "skipped", 0)
		}
		return
	}
	metadata := preview.DependencyCacheMetadata{
		Kind:           models.PreviewCacheKindBuildOutput,
		Root:           root,
		OrgID:          opts.OrgID,
		RepoID:         opts.RepositoryID,
		SessionID:      opts.SessionID,
		PlacementKey:   cacheKey,
		InstallCommand: append([]string(nil), install.Command...),
		EffectivePaths: append([]string(nil), paths...),
	}
	if skipIfChecksum == "" {
		metadata.ProducerDurationMS = observedProducerDurationMS(state.buildCacheProducerDuration)
	}
	saveParent := ctx
	if detachFromCancellation {
		saveParent = context.WithoutCancel(ctx)
	}
	saveCtx, cancel := context.WithTimeout(saveParent, previewCacheSaveTimeout)
	defer cancel()
	started := time.Now()
	result, err := pathCache.SavePathCache(saveCtx, state.sandbox, preview.PreviewPathCacheSaveSpec{
		Kind:           models.PreviewCacheKindBuildOutput,
		Root:           root,
		CacheKey:       cacheKey,
		Paths:          paths,
		Metadata:       metadata,
		SkipIfChecksum: skipIfChecksum,
	})
	switch {
	case err != nil:
		notifyBuildCacheSave(observer, "save_failed", cacheKey, 0, err)
		metrics.RecordSessionBuildCacheSave(saveCtx, opts.OrgID.String(), "save_failed", time.Since(started))
		d.logger.Warn().Err(err).Str("cache_key", cacheKey).Msg("preview build cache save failed")
	case result.Unchanged:
		notifyBuildCacheSave(observer, "unchanged", cacheKey, result.SizeBytes, nil)
		metrics.RecordSessionBuildCacheSave(saveCtx, opts.OrgID.String(), "unchanged", time.Since(started))
	case result.SizeBytes == 0:
		notifyBuildCacheSave(observer, "skipped_no_paths", cacheKey, 0, nil)
		metrics.RecordSessionBuildCacheSave(saveCtx, opts.OrgID.String(), "skipped_no_paths", time.Since(started))
	default:
		notifyBuildCacheSave(observer, "saved", cacheKey, result.SizeBytes, nil)
		metrics.RecordSessionBuildCacheSave(saveCtx, opts.OrgID.String(), "saved", time.Since(started))
		d.logger.Info().Str("cache_key", cacheKey).Int64("size_bytes", result.SizeBytes).Msg("preview build cache saved")
	}
}

// savePreviewBuildCache archives the workdir build-output paths (turbo and
// friends) once services have reported ready — the point in a launch where
// boot-time builds have populated their workspace-relative caches. The save
// runs asynchronously so it does not delay reporting the ready preview.
func (d *DockerPreviewProvider) savePreviewBuildCache(ctx context.Context, state *previewState, install *models.PreviewInstallConfig, opts preview.StartPreviewOptions, observer preview.ServiceObserver) {
	state.buildCacheSaveOnce.Do(func() {
		// Register on the wait group so StopPreview's wg.Wait() blocks until the
		// upload finishes. saveBuildCacheSet detaches from ctx (WithoutCancel +
		// its own timeout), so this never delays a normal serving launch — the
		// save almost always completes long before a user stop — but it does
		// guarantee a prewarm, which stops the preview the instant it is ready,
		// leaves a durably-saved build cache behind instead of racing teardown.
		state.wg.Add(1)
		go func() {
			defer state.wg.Done()
			d.saveBuildCacheSet(ctx, state, opts, observer, install, models.PreviewCacheRootWorkDir, state.buildCacheKey, state.buildCachePaths, state.buildCacheRestoredChecksum)
		}()
	})
}

// savePreviewBuildCacheHome archives the home-rooted build-output paths (Go's
// GOCACHE/GOMODCACHE) populated by the build phase, on the SUCCESS path once
// services are ready. It runs asynchronously so a large GOCACHE upload never
// blocks the launch hot path — the prebuilt binary has already started. Failure
// paths persist the same set synchronously via flushBuildCachesBeforeCleanup
// (the sync.Once makes the two mutually exclusive). SkipIfChecksum keeps a warm,
// incremental build's save to a near no-op.
func (d *DockerPreviewProvider) savePreviewBuildCacheHome(ctx context.Context, state *previewState, install *models.PreviewInstallConfig, opts preview.StartPreviewOptions, observer preview.ServiceObserver) {
	for _, set := range state.buildCacheHomeSets {
		set.saveOnce.Do(func() {
			state.wg.Add(1)
			go func() {
				defer state.wg.Done()
				d.saveBuildCacheSet(ctx, state, opts, observer, install, models.PreviewCacheRootHomeDir, set.key, set.paths, set.restoredChecksum)
			}()
		})
	}
}

// flushBuildCachesBeforeCleanup persists any not-yet-saved build caches on a
// failure path before the sandbox is torn down. Independent sets save
// concurrently under one shared budget: a launch
// that compiled in the build phase and/or populated boot-time caches but then
// failed still warms the next launch instead of repeating cold work. The home
// sets' sync.Once guards short-circuit if a success-path save already ran.
func (d *DockerPreviewProvider) flushBuildCachesBeforeCleanup(ctx context.Context, state *previewState, install *models.PreviewInstallConfig, opts preview.StartPreviewOptions, observer preview.ServiceObserver) {
	d.flushBuildCachesBeforeCleanupWithBudget(ctx, state, install, opts, observer, previewFailureCacheFlushTimeout)
}

func (d *DockerPreviewProvider) flushBuildCachesBeforeCleanupWithBudget(ctx context.Context, state *previewState, install *models.PreviewInstallConfig, opts preview.StartPreviewOptions, observer preview.ServiceObserver, budget time.Duration) {
	flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	defer cancel()
	var wg sync.WaitGroup
	launch := func(save func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			save()
		}()
	}
	for _, set := range state.buildCacheHomeSets {
		set.saveOnce.Do(func() {
			launch(func() {
				d.saveBuildCacheSetWithMode(flushCtx, state, opts, observer, install, models.PreviewCacheRootHomeDir, set.key, set.paths, set.restoredChecksum, false)
			})
		})
	}
	state.buildCacheSaveOnce.Do(func() {
		launch(func() {
			d.saveBuildCacheSetWithMode(flushCtx, state, opts, observer, install, models.PreviewCacheRootWorkDir, state.buildCacheKey, state.buildCachePaths, state.buildCacheRestoredChecksum, false)
		})
	})
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return
	case <-flushCtx.Done():
	}
	d.logger.Warn().Err(flushCtx.Err()).Dur("budget", budget).Msg("preview failure-path cache flush exceeded shared budget")
	// The budget bounds how long the flush may keep working, not whether this
	// function may return while saves are still driving state.sandbox. These
	// goroutines are deliberately not on state.wg (the caller is about to run
	// cleanupState, whose own wg wait would then block on them), so nothing
	// else stops teardown from racing an in-flight save or an observer event
	// from landing after the launch is reported failed. flushCtx is already
	// cancelled, so every save is unwinding; join them.
	cancel()
	select {
	case <-done:
	case <-time.After(previewFailureCacheFlushGrace):
		d.logger.Warn().Dur("grace", previewFailureCacheFlushGrace).
			Msg("preview failure-path cache flush did not unwind after cancellation; a save may still be touching the sandbox")
	}
}

func (d *DockerPreviewProvider) computePreviewInstallCacheKey(ctx context.Context, sb *agent.Sandbox, install *models.PreviewInstallConfig) (string, error) {
	lockfiles := make([]previewInstallLockfileKey, 0, len(install.Lockfiles))
	for _, lockfile := range install.Lockfiles {
		cleanPath, err := cleanPreviewInstallRepoPath(lockfile, false)
		if err != nil {
			return "", fmt.Errorf("preview.install.lockfiles path %q: %w", lockfile, err)
		}
		body, err := d.executor.ReadFile(ctx, sb, cleanPath)
		if err != nil {
			return "", fmt.Errorf("read preview.install lockfile %q: %w", cleanPath, err)
		}
		sum := sha256.Sum256(body)
		lockfiles = append(lockfiles, previewInstallLockfileKey{Path: cleanPath, SHA256: fmt.Sprintf("%x", sum[:])})
	}
	sort.Slice(lockfiles, func(i, j int) bool { return lockfiles[i].Path < lockfiles[j].Path })

	cwd := install.Cwd
	if cwd == "" {
		cwd = "."
	}
	if _, err := cleanPreviewInstallRepoPath(cwd, false); err != nil {
		return "", fmt.Errorf("preview.install.cwd %q: %w", cwd, err)
	}
	key := previewInstallCacheKey{
		RuntimeVersion: previewInstallRuntimeVersion,
		Command:        append([]string(nil), install.Command...),
		Cwd:            cwd,
		Lockfiles:      lockfiles,
		CleanPaths:     sortedStringCopy(install.CleanPaths),
		VerifyPaths:    sortedStringCopy(install.VerifyPaths),
		TimeoutSeconds: install.TimeoutSeconds,
	}
	if sb != nil {
		key.SandboxProvider = sb.Provider
		if sb.Metadata != nil {
			key.SandboxCacheABI = preview.SandboxCacheABIFromMetadata(sb.Metadata)
		}
	}
	payload, err := json.Marshal(key)
	if err != nil {
		return "", fmt.Errorf("marshal preview install cache key: %w", err)
	}
	sum := sha256.Sum256(payload)
	return fmt.Sprintf("%x", sum[:]), nil
}

func (d *DockerPreviewProvider) previewInstallCacheValid(ctx context.Context, sb *agent.Sandbox, markerPath string, verifyPaths []string) bool {
	if !d.previewInstallMarkerExists(ctx, sb, markerPath) {
		return false
	}
	for _, verifyPath := range verifyPaths {
		cleanPath, err := cleanPreviewInstallRepoPath(verifyPath, false)
		if err != nil {
			return false
		}
		if !d.previewInstallPathExists(ctx, sb, cleanPath) {
			return false
		}
	}
	return true
}

func (d *DockerPreviewProvider) previewInstallMarkerExists(ctx context.Context, sb *agent.Sandbox, markerPath string) bool {
	_, err := d.executor.ReadFile(ctx, sb, markerPath)
	return err == nil
}

// previewInstallVerifyPathsSatisfied reports whether every declared
// verify_path exists in the sandbox. An empty list reports false: without a
// declared contract there is no evidence that a restored dependency tree
// reproduces the install command's output.
func (d *DockerPreviewProvider) previewInstallVerifyPathsSatisfied(ctx context.Context, sb *agent.Sandbox, verifyPaths []string) bool {
	if len(verifyPaths) == 0 {
		return false
	}
	for _, verifyPath := range verifyPaths {
		cleanPath, err := cleanPreviewInstallRepoPath(verifyPath, false)
		if err != nil {
			return false
		}
		if !d.previewInstallPathExists(ctx, sb, cleanPath) {
			return false
		}
	}
	return true
}

func (d *DockerPreviewProvider) writePreviewInstallMarker(ctx context.Context, sb *agent.Sandbox, markerPath string) error {
	cmd := fmt.Sprintf("mkdir -p .143/cache/preview-install && printf 'ok\\n' > %s", shellEscape(markerPath))
	var stderr bytes.Buffer
	exitCode, err := d.executor.Exec(ctx, sb, cmd, io.Discard, &stderr)
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return fmt.Errorf("write install marker exited %d: %s", exitCode, stderr.String())
	}
	return nil
}

func (d *DockerPreviewProvider) previewInstallPathExists(ctx context.Context, sb *agent.Sandbox, repoPath string) bool {
	exitCode, err := d.executor.Exec(ctx, sb, "test -e "+shellEscape(repoPath), io.Discard, io.Discard)
	return err == nil && exitCode == 0
}

func buildPreviewInstallCommand(install *models.PreviewInstallConfig, markerPath string) (string, error) {
	var parts []string
	if len(install.CleanPaths) > 0 {
		cleanArgs := make([]string, 0, len(install.CleanPaths))
		for _, cleanPath := range install.CleanPaths {
			arg, err := cleanPreviewInstallRepoPath(cleanPath, true)
			if err != nil {
				return "", fmt.Errorf("preview.install.clean_paths path %q: %w", cleanPath, err)
			}
			cleanArgs = append(cleanArgs, arg)
		}
		parts = append(parts, "rm -rf -- "+strings.Join(cleanArgs, " "))
	}
	parts = append(parts, "mkdir -p .143/cache/preview-install")

	escapedCmd := make([]string, 0, len(install.Command))
	for _, arg := range install.Command {
		escapedCmd = append(escapedCmd, shellEscape(arg))
	}
	installCmd := strings.Join(escapedCmd, " ")
	cwd := install.Cwd
	if cwd == "" {
		cwd = "."
	}
	if cwd != "." {
		cleanCwd, err := cleanPreviewInstallRepoPath(cwd, false)
		if err != nil {
			return "", fmt.Errorf("preview.install.cwd %q: %w", cwd, err)
		}
		installCmd = fmt.Sprintf("(cd %s && %s)", shellEscape(cleanCwd), installCmd)
	}
	parts = append(parts, installCmd)
	parts = append(parts, fmt.Sprintf("printf 'ok\\n' > %s", shellEscape(markerPath)))
	return strings.Join(parts, " && "), nil
}

func cleanPreviewInstallRepoPath(raw string, allowGlob bool) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("empty path")
	}
	if strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("absolute paths are not allowed")
	}
	if strings.ContainsAny(raw, " \t\r\n;&|`$(){}[]<>!?\\\"'") {
		return "", fmt.Errorf("unsupported shell metacharacter")
	}
	if !allowGlob && strings.Contains(raw, "*") {
		return "", fmt.Errorf("glob paths are not allowed here")
	}
	clean := path.Clean(raw)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("path escapes the repo root")
	}
	if allowGlob {
		for _, part := range strings.Split(clean, "/") {
			if part == ".." {
				return "", fmt.Errorf("path escapes the repo root")
			}
		}
	}
	if allowGlob && clean == "." {
		return "", fmt.Errorf("path is too broad to clean")
	}
	return clean, nil
}

func sortedStringCopy(values []string) []string {
	copied := append([]string(nil), values...)
	sort.Strings(copied)
	return copied
}

func formatPreviewInstallError(exitCode int, err error, timeout time.Duration, ctxErr error) string {
	if ctxErr != nil {
		return fmt.Sprintf("timed out after %s", timeout)
	}
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("exited with code %d", exitCode)
}

func notifyInstallFailed(observer preview.ServiceObserver, errMsg string, tail []string) {
	if observer == nil {
		return
	}
	observer.OnInstallFailed(errMsg, tail)
}

func notifyDependencyCacheRestore(observer preview.ServiceObserver, status string, cacheKey string, sizeBytes int64, err error) {
	cacheObserver, ok := observer.(preview.CacheObserver)
	if !ok || cacheObserver == nil {
		return
	}
	cacheObserver.OnDependencyCacheRestore(status, cacheKey, sizeBytes, err)
}

func notifyDependencyCacheSave(observer preview.ServiceObserver, status string, cacheKey string, sizeBytes int64, err error) {
	cacheObserver, ok := observer.(preview.CacheObserver)
	if !ok || cacheObserver == nil {
		return
	}
	cacheObserver.OnDependencyCacheSave(status, cacheKey, sizeBytes, err)
}

func notifyPackageManagerCacheRestore(observer preview.ServiceObserver, status string, cacheKey string, sizeBytes int64, err error) {
	cacheObserver, ok := observer.(preview.CacheObserver)
	if !ok || cacheObserver == nil {
		return
	}
	cacheObserver.OnPackageManagerCacheRestore(status, cacheKey, sizeBytes, err)
}

func notifyPackageManagerCacheSave(observer preview.ServiceObserver, status string, cacheKey string, sizeBytes int64, err error) {
	cacheObserver, ok := observer.(preview.CacheObserver)
	if !ok || cacheObserver == nil {
		return
	}
	cacheObserver.OnPackageManagerCacheSave(status, cacheKey, sizeBytes, err)
}

func notifyBuildCacheRestore(observer preview.ServiceObserver, status string, cacheKey string, sizeBytes int64, err error) {
	cacheObserver, ok := observer.(preview.CacheObserver)
	if !ok || cacheObserver == nil {
		return
	}
	cacheObserver.OnBuildCacheRestore(status, cacheKey, sizeBytes, err)
}

func notifyBuildCacheSave(observer preview.ServiceObserver, status string, cacheKey string, sizeBytes int64, err error) {
	cacheObserver, ok := observer.(preview.CacheObserver)
	if !ok || cacheObserver == nil {
		return
	}
	cacheObserver.OnBuildCacheSave(status, cacheKey, sizeBytes, err)
}

// =============================================================================
// Service management
// =============================================================================

// notifyServiceOutput invokes observer.OnServiceOutput when observer is non-nil.
func notifyServiceOutput(observer preview.ServiceObserver, name, line string) {
	if observer == nil {
		return
	}
	observer.OnServiceOutput(name, line)
}

type installOutputObserver interface {
	OnInstallOutput(line string)
}

func notifyInstallOutput(observer preview.ServiceObserver, line string) {
	if observer == nil {
		return
	}
	if installObserver, ok := observer.(installOutputObserver); ok {
		installObserver.OnInstallOutput(line)
	}
}

// notifyServiceReady invokes observer.OnServiceReady when observer is non-nil.
// Centralised so callers can stay nil-safe without scattering checks.
func notifyServiceReady(observer preview.ServiceObserver, name string, port, pid int) {
	if observer == nil {
		return
	}
	observer.OnServiceReady(name, port, pid)
}

// notifyServiceFailed invokes observer.OnServiceFailed when observer is non-nil.
func notifyServiceFailed(observer preview.ServiceObserver, name, errMsg string, tail []string) {
	if observer == nil {
		return
	}
	observer.OnServiceFailed(name, errMsg, tail)
}

type phaseObserver interface {
	OnPhaseStart(name string)
	OnPhaseEnd(name string, err error)
}

func notifyPhaseStart(observer preview.ServiceObserver, name string) {
	if observer == nil {
		return
	}
	if phaseObserver, ok := observer.(phaseObserver); ok {
		phaseObserver.OnPhaseStart(name)
	}
}

func notifyPhaseEnd(observer preview.ServiceObserver, name string, err error) {
	if observer == nil {
		return
	}
	if phaseObserver, ok := observer.(phaseObserver); ok {
		phaseObserver.OnPhaseEnd(name, err)
	}
}

// recordServiceReadinessFailure snapshots the live service output before
// cleanup cancels the process. A timeout usually means the process is still
// running, so this is the only point where we can preserve boot progress such
// as "building binaries", "running migrations", or dependency downloads.
func (d *DockerPreviewProvider) recordServiceReadinessFailure(state *previewState, name string, err error) (string, []string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if ss, ok := state.services[name]; ok {
		ss.status = models.PreviewServiceStatusFailed
		ss.err = formatServiceReadinessError(err, ss.outputTail)
		return ss.err, append([]string(nil), ss.outputTail...)
	}
	return err.Error(), nil
}

func formatServiceReadinessError(err error, outputTail []string) string {
	base := err.Error()
	tail := truncatedTail(outputTail, serviceExitTailLines, serviceExitTailRunes)
	if tail == "" {
		return base
	}
	return base + "; last output: " + tail
}

// formatServiceExitError builds a human-readable exit message from a service's
// exit code plus the last few lines of its stdout/stderr. Bare "exited with
// code N" — especially the POSIX "command not found" code 127 — leaves the
// user staring at a number without any of the context the shell already
// printed to stderr (e.g. "/bin/sh: 1: npm: not found"). Surfacing the tail
// here lets that output reach the launch error returned to the API, not just
// the preview_logs row.
func formatServiceExitError(exitCode int, outputTail []string) string {
	hint := ""
	if exitCode == 127 {
		hint = " (command not found — check that the executable exists on the sandbox's $PATH or use an absolute path in .143/config.json)"
	}
	base := fmt.Sprintf("exited with code %d%s", exitCode, hint)
	tail := truncatedTail(outputTail, serviceExitTailLines, serviceExitTailRunes)
	if tail == "" {
		return base
	}
	return base + "; last output: " + tail
}

// truncatedTail returns up to the last maxLines non-blank lines of
// outputTail joined into a single string, capped at maxRunes runes with an
// ellipsis so a runaway log line can't blow up the surfacing error message.
// Returns "" when outputTail has no usable content.
//
// Walks from the newest line back so trailing blank lines (a service that
// ends with a flush of "\n\n" or pads its readiness logs with separators)
// don't degrade the message into a useless tail. We still bound the scan at
// the full ring buffer length, so an O(serviceTailLines) walk is the
// worst case.
func truncatedTail(outputTail []string, maxLines, maxRunes int) string {
	if len(outputTail) == 0 || maxLines <= 0 {
		return ""
	}
	parts := make([]string, 0, maxLines)
	for i := len(outputTail) - 1; i >= 0 && len(parts) < maxLines; i-- {
		trimmed := strings.TrimSpace(strings.TrimRight(outputTail[i], "\r\n"))
		if trimmed == "" {
			continue
		}
		parts = append(parts, trimmed)
	}
	if len(parts) == 0 {
		return ""
	}
	// parts is newest-first from the reverse walk; flip to chronological so
	// the joined message reads in the order the service actually printed.
	for lo, hi := 0, len(parts)-1; lo < hi; lo, hi = lo+1, hi-1 {
		parts[lo], parts[hi] = parts[hi], parts[lo]
	}
	joined := strings.Join(parts, " | ")
	if maxRunes > 0 {
		runes := []rune(joined)
		if len(runes) > maxRunes {
			joined = string(runes[:maxRunes]) + "…"
		}
	}
	return joined
}

// previewServiceBuildOrder returns service names with the primary last, so
// support services build before the primary (which may depend on their
// outputs), matching the start ordering. Support services are sorted for
// deterministic, reproducible build order.
func previewServiceBuildOrder(cfg *models.PreviewConfig) []string {
	names := make([]string, 0, len(cfg.Services))
	for name := range cfg.Services {
		if name == cfg.Primary {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	if _, ok := cfg.Services[cfg.Primary]; ok {
		names = append(names, cfg.Primary)
	}
	return names
}

// parallelBuildCancelDrainGrace bounds how long a failed parallel build phase
// waits for its cancelled siblings to return before reporting. Cancellation
// normally unblocks ExecStream immediately; this only covers a build command
// that outlives the cancelled stream, which must not be able to withhold the
// error for the full defaultServiceBuildTimeout.
const parallelBuildCancelDrainGrace = 30 * time.Second

// parallelBuildDrainGrace returns the drain budget, honouring the test-only
// override on the provider. Zero means the production default.
func (d *DockerPreviewProvider) parallelBuildDrainGrace() time.Duration {
	if d.testParallelBuildDrainGrace > 0 {
		return d.testParallelBuildDrainGrace
	}
	return parallelBuildCancelDrainGrace
}

type serviceBuildResult struct {
	name       string
	outputTail []string
	err        error
	// canceled records that this build's context was already done when the
	// command returned, i.e. it is cancellation fallout from a sibling failure
	// rather than a cause. It cannot be inferred from err: a build killed
	// mid-flight usually surfaces as a plain non-zero exit code (137) that
	// wraps no context error at all.
	canceled bool
}

// selectCausalBuildFailure picks which failure to report from a parallel build
// phase. Completion order is nondeterministic, so selection walks buildOrder
// (support-first, primary-last) for a stable answer, and prefers a build that
// failed on its own merits over one that was killed by a sibling's failure —
// reporting the victim would show the wrong service name and the wrong output
// tail. Any other genuine failure is folded into the message so a second broken
// build is not silently reduced to a log line.
func selectCausalBuildFailure(buildOrder []string, failures map[string]serviceBuildResult) (serviceBuildResult, bool) {
	var selected serviceBuildResult
	found := false
	for _, name := range buildOrder {
		result, failed := failures[name]
		if !failed || result.canceled {
			continue
		}
		selected, found = result, true
		break
	}
	if !found {
		// Everything that failed was cancellation fallout, which happens when
		// the cause was a timeout or the launch context itself going away.
		for _, name := range buildOrder {
			if result, failed := failures[name]; failed {
				return result, true
			}
		}
		return serviceBuildResult{}, false
	}
	var also []string
	for _, name := range buildOrder {
		if name == selected.name {
			continue
		}
		if result, failed := failures[name]; failed && !result.canceled {
			also = append(also, result.err.Error())
		}
	}
	if len(also) > 0 {
		selected.err = fmt.Errorf("%w (other failing builds: %s)", selected.err, strings.Join(also, "; "))
	}
	return selected, true
}

// runServiceBuilds runs each service's optional Build command to completion
// before any service starts. Builds are support-first and primary-last by
// default. Repositories may explicitly opt into parallel builds when every
// build command writes independent outputs. It is the place to compile
// outputs (e.g. `go build`) so the start command can exec a prebuilt binary
// off the readiness-probe hot path. Build commands run with the service's own
// Env plus the platform context env (ONEFORTYTHREE, ONEFORTYTHREE_ENV,
// PREVIEW_ORIGIN) so build steps can detect the preview runtime and gate
// build-time behavior — e.g. a static frontend baking a preview flag into its
// bundle. Injected infrastructure credentials and runtime secret bundles stay
// runtime-only, so build steps still cannot read app secrets. A non-zero exit
// or timeout fails the launch.
func (d *DockerPreviewProvider) runServiceBuilds(ctx context.Context, state *previewState, cfg *models.PreviewConfig, opts preview.StartPreviewOptions, observer preview.ServiceObserver) error {
	buildOrder := previewServiceBuildOrder(cfg)
	buildCount := 0
	for _, name := range buildOrder {
		if len(cfg.Services[name].Build) > 0 {
			buildCount++
		}
	}
	if buildCount == 0 {
		return nil
	}

	// When home build caching is active (a Go project), pin GOCACHE/GOMODCACHE
	// to the default $HOME locations the platform archives — GOCACHE via the
	// build cache, GOMODCACHE via whichever lifecycle owns it (see
	// ResolvePreviewBuildCacheHomePaths). Without the pin a base image that
	// overrides them could silently send the build's output somewhere no cache
	// captures. These are defaults: a service that sets them explicitly in its
	// own Env still wins.
	_, pinGoCacheEnv := preview.ResolvePreviewBuildCacheHomePaths(cfg.Install)

	parallel := cfg.ParallelBuilds && buildCount > 1
	notifyPhaseStart(observer, "service_build")
	phaseStarted := time.Now()
	d.logger.Info().Bool("parallel", parallel).Int("build_count", buildCount).Msg("preview service build phase started")
	runBuild := func(parentCtx context.Context, name string) serviceBuildResult {
		buildStarted := time.Now()
		svcCfg := cfg.Services[name]

		var cmdParts []string
		if svcCfg.Cwd != "" {
			cmdParts = append(cmdParts, "cd", shellEscape(svcCfg.Cwd), "&&")
		}
		if pinGoCacheEnv {
			// Raw (unescaped) so $HOME expands in the shell. Only set when the
			// service hasn't already chosen a location.
			//
			// GOTMPDIR is redirected off the container's default scratch dir.
			// That default is the small exec tmpfs at /var/tmp (512 MiB,
			// RAM-backed; see defaultScratchDir): a large module graph's compile
			// scratch overflows it ("no space left on device" writing the build
			// work dir) and, being RAM-backed, also draws down the memory cgroup.
			// Point the build's work dir at the disk-quota'd $HOME instead (go
			// build needs room, not exec). The dir must exist before the
			// toolchain will use it, and it lives outside the archived cache set
			// (.cache/go-build + go/pkg/mod) so scratch never bloats the cache.
			if _, ok := svcCfg.Env["GOTMPDIR"]; !ok {
				cmdParts = append(cmdParts, `mkdir -p "$HOME/.cache/go-build-tmp" &&`)
			}
			if _, ok := svcCfg.Env["GOCACHE"]; !ok {
				cmdParts = append(cmdParts, `GOCACHE="$HOME/.cache/go-build"`)
			}
			if _, ok := svcCfg.Env["GOMODCACHE"]; !ok {
				cmdParts = append(cmdParts, `GOMODCACHE="$HOME/go/pkg/mod"`)
			}
			if _, ok := svcCfg.Env["GOTMPDIR"]; !ok {
				cmdParts = append(cmdParts, `GOTMPDIR="$HOME/.cache/go-build-tmp"`)
			}
		}
		envKeys := make([]string, 0, len(svcCfg.Env))
		for k := range svcCfg.Env {
			envKeys = append(envKeys, k)
		}
		sort.Strings(envKeys)
		for _, k := range envKeys {
			cmdParts = append(cmdParts, fmt.Sprintf("%s=%s", k, shellEscape(svcCfg.Env[k])))
		}
		// Inject the platform context env (ONEFORTYTHREE, ONEFORTYTHREE_ENV,
		// PREVIEW_ORIGIN) after the service's own Env so the platform value wins,
		// matching buildServiceEnvs. This is the same non-secret context exposed at
		// runtime; infra credentials and secret bundles are deliberately not added
		// here, so build steps still cannot read app secrets.
		platformKeys := make([]string, 0, len(opts.ExtraEnv))
		for k := range opts.ExtraEnv {
			platformKeys = append(platformKeys, k)
		}
		sort.Strings(platformKeys)
		for _, k := range platformKeys {
			cmdParts = append(cmdParts, fmt.Sprintf("%s=%s", k, shellEscape(opts.ExtraEnv[k])))
		}
		escapedCmd := make([]string, len(svcCfg.Build))
		for i, c := range svcCfg.Build {
			escapedCmd[i] = shellEscape(c)
		}
		cmdParts = append(cmdParts, strings.Join(escapedCmd, " "))
		cmd := strings.Join(cmdParts, " ")

		outputTail := make([]string, 0, serviceTailLines)
		appendTail := func(line []byte) {
			text := string(line)
			if len(outputTail) >= serviceTailLines {
				outputTail = outputTail[1:]
			}
			outputTail = append(outputTail, text)
			notifyServiceOutput(observer, name, text)
			d.logger.Debug().Str("service", name).Str("output", text).Msg("service build output")
		}
		stderrSplitter := &previewLineSplitter{onLine: appendTail}
		buildCtx, cancel := context.WithTimeout(parentCtx, defaultServiceBuildTimeout)
		exitCode, err := d.executor.ExecStream(buildCtx, state.sandbox, cmd, appendTail, stderrSplitter)
		stderrSplitter.flush()
		cancel()
		// Sample the parent, not buildCtx: buildCtx is also done once its own
		// build timeout fires, and a timeout is a genuine cause.
		canceled := parentCtx.Err() != nil
		if err != nil || exitCode != 0 {
			if err != nil {
				d.logger.Warn().Err(err).Str("service", name).Bool("canceled", canceled).Int64("duration_ms", time.Since(buildStarted).Milliseconds()).Msg("service build failed")
				return serviceBuildResult{
					name:       name,
					outputTail: append([]string(nil), outputTail...),
					err:        fmt.Errorf("service %q build: %w", name, err),
					canceled:   canceled,
				}
			}
			errMsg := fmt.Sprintf("service %q build: %s", name, formatServiceExitError(exitCode, outputTail))
			d.logger.Warn().Int("exit_code", exitCode).Str("service", name).Bool("canceled", canceled).Int64("duration_ms", time.Since(buildStarted).Milliseconds()).Msg("service build failed")
			return serviceBuildResult{name: name, outputTail: append([]string(nil), outputTail...), err: errors.New(errMsg), canceled: canceled}
		}
		d.logger.Info().Str("service", name).Int64("duration_ms", time.Since(buildStarted).Milliseconds()).Msg("service build completed")
		return serviceBuildResult{name: name}
	}
	failBuild := func(result serviceBuildResult) error {
		state.serviceBuildDuration = 0
		d.recordBuildCacheProducerBenefits(ctx, state, 0, false)
		notifyServiceFailed(observer, result.name, result.err.Error(), result.outputTail)
		notifyPhaseEnd(observer, "service_build", result.err)
		metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "service_build", time.Since(phaseStarted))
		return result.err
	}

	if parallel {
		results := make(chan serviceBuildResult, buildCount)
		parallelCtx, cancelParallel := context.WithCancel(ctx)
		defer cancelParallel()
		for _, name := range buildOrder {
			if len(cfg.Services[name].Build) == 0 {
				continue
			}
			go func(serviceName string) {
				results <- runBuild(parallelCtx, serviceName)
			}(name)
		}
		failures := make(map[string]serviceBuildResult)
		// drainGrace stays nil (a nil channel blocks forever) until something
		// fails. After that it bounds how long a cancelled sibling may take to
		// notice: sequential builds surfaced a failure immediately, and a build
		// command that outlives the cancelled stream must not be able to hold the
		// error back for the full 30-minute build timeout. Abandoned goroutines
		// cannot leak — results is buffered for every build — and the sandbox is
		// torn down on this path anyway.
		var drainGrace <-chan time.Time
		collect := func(result serviceBuildResult) {
			if result.err == nil {
				return
			}
			failures[result.name] = result
			cancelParallel()
			if drainGrace == nil {
				drainGrace = time.After(d.parallelBuildDrainGrace())
			}
		}
	drain:
		for collected := 0; collected < buildCount; {
			select {
			case result := <-results:
				collected++
				collect(result)
			case <-drainGrace:
				// Take whatever already landed before giving up. select picks
				// uniformly among ready cases, so a result sitting in the buffer
				// can lose the race to this timer — and it could be the causal
				// failure, which would then be dropped from the report.
				for {
					select {
					case result := <-results:
						collected++
						collect(result)
					default:
						if collected < buildCount {
							d.logger.Warn().
								Int("collected", collected).
								Int("build_count", buildCount).
								Msg("preview service builds: giving up waiting for cancelled sibling builds")
						}
						break drain
					}
				}
			}
		}
		// Preserve deterministic support-first/primary-last error selection even
		// though completion order is intentionally nondeterministic. Prefer the
		// underlying build failure over sibling cancellation fallout, so the
		// reported service name and output tail belong to the actual cause.
		if selected, ok := selectCausalBuildFailure(buildOrder, failures); ok {
			return failBuild(selected)
		}
	} else {
		for _, name := range buildOrder {
			if len(cfg.Services[name].Build) == 0 {
				continue
			}
			if result := runBuild(ctx, name); result.err != nil {
				return failBuild(result)
			}
		}
	}
	notifyPhaseEnd(observer, "service_build", nil)
	state.serviceBuildDuration = time.Since(phaseStarted)
	metrics.RecordSessionPreviewPhaseDuration(ctx, opts.OrgID.String(), "service_build", state.serviceBuildDuration)
	d.logger.Info().Bool("parallel", parallel).Int("build_count", buildCount).Int64("duration_ms", state.serviceBuildDuration.Milliseconds()).Msg("preview service build phase completed")
	return nil
}

func (d *DockerPreviewProvider) startService(
	ctx context.Context,
	state *previewState,
	name string,
	svcCfg models.ServiceConfig,
	env map[string]string,
	observer preview.ServiceObserver,
) error {
	// Build the command with environment variables and working directory.
	var cmdParts []string

	// Change to working directory if specified.
	if svcCfg.Cwd != "" {
		cmdParts = append(cmdParts, "cd", shellEscape(svcCfg.Cwd), "&&")
	}

	// Set environment variables in sorted order for deterministic commands.
	envKeys := make([]string, 0, len(env))
	for k := range env {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	for _, k := range envKeys {
		cmdParts = append(cmdParts, fmt.Sprintf("%s=%s", k, shellEscape(env[k])))
	}

	// Always inject HOST=0.0.0.0 for binding.
	cmdParts = append(cmdParts, "HOST=0.0.0.0")

	// Add the actual command (each element shell-escaped).
	escapedCmd := make([]string, len(svcCfg.Command))
	for i, c := range svcCfg.Command {
		escapedCmd[i] = shellEscape(c)
	}
	cmdParts = append(cmdParts, strings.Join(escapedCmd, " "))

	cmd := strings.Join(cmdParts, " ")

	ss := &serviceState{
		name:   name,
		port:   svcCfg.Port,
		status: models.PreviewServiceStatusStarting,
	}
	// Write to services map under the lock. Background goroutines also hold
	// the lock when updating ss fields, so all access is synchronized.
	d.mu.Lock()
	state.services[name] = ss
	d.mu.Unlock()

	// Start the process in the background with a hard timeout.
	state.wg.Add(1)
	go func() {
		defer state.wg.Done()
		// Apply a hard timeout to prevent runaway service processes.
		svcCtx, cancel := context.WithTimeout(ctx, 2*time.Hour)
		defer cancel()

		// Detect the service PID after a short delay to allow the process to start.
		go func() {
			time.Sleep(500 * time.Millisecond)
			pidCmd := fmt.Sprintf("lsof -ti :%d | head -1", svcCfg.Port)
			var pidOut bytes.Buffer
			if exitCode, err := d.executor.Exec(svcCtx, state.sandbox, pidCmd, &pidOut, io.Discard); err == nil && exitCode == 0 {
				if pid, err := strconv.Atoi(strings.TrimSpace(pidOut.String())); err == nil && pid > 0 {
					d.mu.Lock()
					ss.pid = pid
					d.mu.Unlock()
				}
			}
		}()

		// appendTail records one line into the per-service ring buffer so we
		// can replay it to the observer when the service fails. The closure
		// is shared by stdout and stderr so a process that only logs errors
		// to stderr (every Go binary using log.Print, every `go build` error)
		// still surfaces a useful tail instead of an empty buffer.
		appendTail := func(line string) {
			shouldNotify := false
			d.mu.Lock()
			if len(ss.outputTail) >= serviceTailLines {
				ss.outputTail = ss.outputTail[1:]
			}
			ss.outputTail = append(ss.outputTail, line)
			shouldNotify = ss.status == models.PreviewServiceStatusStarting
			d.mu.Unlock()
			d.logger.Debug().Str("service", name).Str("output", line).Msg("service output")
			if shouldNotify {
				notifyServiceOutput(observer, name, line)
			}
		}
		stderrSplitter := &previewLineSplitter{onLine: func(line []byte) {
			appendTail(string(line))
		}}
		exitCode, err := d.executor.ExecStream(svcCtx, state.sandbox, cmd, func(line []byte) {
			// Copy the bytes because ExecStream reuses the slice across calls.
			appendTail(string(line))
		}, stderrSplitter)
		stderrSplitter.flush()

		d.mu.Lock()
		var tail []string
		// If svcCtx was canceled, the service was torn down intentionally
		// (StopPreview, or readiness-failure cleanup tearing down siblings).
		// ExecStream's hijacked-connection watcher closes the read mid-stream
		// in that case and returns a "read exec output" error, but that's the
		// expected shape of an intentional stop — not a real service failure.
		// Without this check, a healthy service torn down during cleanup would
		// be reported to observers as Failed instead of Stopped.
		stoppedByCancel := svcCtx.Err() != nil && err != nil
		failed := !stoppedByCancel && (err != nil || exitCode != 0)
		if failed {
			ss.status = models.PreviewServiceStatusFailed
			if err != nil {
				ss.err = err.Error()
			} else {
				ss.err = formatServiceExitError(exitCode, ss.outputTail)
			}
			tail = append([]string(nil), ss.outputTail...)
		} else {
			ss.status = models.PreviewServiceStatusStopped
		}
		errMsg := ss.err
		d.mu.Unlock()

		if failed {
			// Surface the tail at error level so it shows up in worker logs
			// for ops debugging — the ExecStream callback only logs each line
			// at debug, which is filtered out in production.
			evt := d.logger.Error().Str("service", name).Int("exit_code", exitCode).Err(err)
			if len(tail) > 0 {
				evt = evt.Strs("output_tail", tail)
			}
			evt.Msg("service exited")
			notifyServiceFailed(observer, name, errMsg, tail)
		}
	}()

	return nil
}

// readinessProbeAttemptTimeout caps how long a single curl-via-docker-exec
// call inside the sandbox is allowed to take. Without this, a wedged docker
// daemon can stretch the overall readiness budget far past its declared
// timeout — the for-select can only react to deadline.C *between* probe
// attempts, so a slow exec stalls the timer too.
const readinessProbeAttemptTimeout = 5 * time.Second

// primaryRouteWarmTimeout bounds the post-readiness warm request. Dev servers
// compiling a large route on demand can legitimately take tens of seconds —
// that is exactly the cost warming exists to absorb.
const primaryRouteWarmTimeout = 60 * time.Second

// warmPrimaryRoute fires one best-effort GET against the primary service's
// root route after it passes readiness. Dev servers compile routes on demand,
// so without this the user's first page load pays the compile cost; warming
// moves it into the launch window instead. Skipped when the readiness probe
// already targets "/" — that request warmed the route.
func (d *DockerPreviewProvider) warmPrimaryRoute(ctx context.Context, state *previewState, name string, port int, readyPath string) {
	if readyPath == "" || readyPath == "/" {
		return
	}
	state.wg.Add(1)
	go func() {
		defer state.wg.Done()
		warmCtx, cancel := context.WithTimeout(ctx, primaryRouteWarmTimeout)
		defer cancel()
		started := time.Now()
		cmd := fmt.Sprintf("curl -sf -o /dev/null --max-time %d %s",
			int(primaryRouteWarmTimeout.Seconds())-5,
			shellEscape(fmt.Sprintf("http://localhost:%d/", port)))
		exitCode, err := d.executor.Exec(warmCtx, state.sandbox, cmd, io.Discard, io.Discard)
		if err != nil || exitCode != 0 {
			d.logger.Debug().Err(err).Int("exit_code", exitCode).Str("service", name).Msg("primary route warm request did not succeed")
			return
		}
		d.logger.Info().Str("service", name).Dur("elapsed_ms", time.Since(started)).Msg("primary route warmed")
	}()
}

func (d *DockerPreviewProvider) waitForReadiness(ctx context.Context, state *previewState, name string, port int, httpPath string, timeout time.Duration) error {
	overallCtx, cancelOverall := context.WithTimeout(ctx, timeout)
	defer cancelOverall()
	deadline := time.Now().Add(timeout)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	// Use curl inside the sandbox to check readiness.
	// Shell-escape the path defensively even though ValidateConfig restricts characters.
	cmd := fmt.Sprintf("curl -sf -o /dev/null %s", shellEscape(fmt.Sprintf("http://localhost:%d%s", port, httpPath)))

	// Snapshot of the service status read each tick. If the goroutine
	// running the service in startService has already set Failed/Stopped
	// (i.e. the process exited before becoming ready), there is no point
	// continuing to poll — bail immediately with the captured error.
	checkExited := func() error {
		d.mu.RLock()
		defer d.mu.RUnlock()
		ss, ok := state.services[name]
		if !ok {
			return nil
		}
		switch ss.status {
		case models.PreviewServiceStatusFailed:
			if ss.err != "" {
				return fmt.Errorf("service %q exited before becoming ready: %s", name, ss.err)
			}
			return fmt.Errorf("service %q exited before becoming ready", name)
		case models.PreviewServiceStatusStopped:
			return fmt.Errorf("service %q stopped before becoming ready", name)
		}
		return nil
	}

	// timeoutErr maps overallCtx.Err() back to a caller-friendly error,
	// distinguishing a parent-ctx cancellation from our own deadline.
	timeoutErr := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("readiness probe timed out after %s", timeout)
	}

	for {
		// Check the wall-clock deadline first, before re-entering select. A
		// time.NewTimer + select on deadline.C used to handle this, but when
		// a hung Exec returned at the same instant as a buffered tick.C and
		// a buffered deadline.C, Go's select picked pseudo-randomly between
		// the two and a string of unlucky picks could stretch the loop far
		// past `timeout`. Wall-clock check makes the deadline deterministic.
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return timeoutErr()
		}
		if err := checkExited(); err != nil {
			return err
		}
		// Check overall deadline before re-entering select: if a hung Exec
		// just returned because per-attempt timeout cancelled it, both
		// tick.C and overallCtx.Done() may be ready and select would pick
		// uniformly at random. We want the deadline to win deterministically.
		if overallCtx.Err() != nil {
			return timeoutErr()
		}
		// Cap the per-attempt timeout at the remaining budget so a wedged
		// docker daemon cannot stretch the loop beyond `timeout` by even one
		// attempt's worth of time.
		attemptTimeout := readinessProbeAttemptTimeout
		if remaining < attemptTimeout {
			attemptTimeout = remaining
		}
		select {
		case <-overallCtx.Done():
			return timeoutErr()
		case <-tick.C:
			execCtx, cancel := context.WithTimeout(overallCtx, attemptTimeout)
			exitCode, _ := d.executor.Exec(execCtx, state.sandbox, cmd, io.Discard, io.Discard)
			cancel()
			if exitCode == 0 {
				return nil
			}
		}
	}
}

// =============================================================================
// Network helpers
// =============================================================================

func (d *DockerPreviewProvider) getSandboxIP(ctx context.Context, containerID string) (string, error) {
	inspect, err := d.client.ContainerInspect(ctx, containerID)
	if err != nil {
		return "", err
	}
	if inspect.NetworkSettings == nil {
		return "", fmt.Errorf("container %s has no network settings", containerID)
	}

	// Look for the IP on the preview network first, fall back to any network.
	if ep, ok := inspect.NetworkSettings.Networks[d.network]; ok && ep.IPAddress != "" {
		return ep.IPAddress, nil
	}
	for _, ep := range inspect.NetworkSettings.Networks {
		if ep.IPAddress != "" {
			return ep.IPAddress, nil
		}
	}

	return "", fmt.Errorf("no IP address found for container %s", containerID)
}

func (d *DockerPreviewProvider) resolveSandboxNetwork(ctx context.Context, containerID string) (string, error) {
	inspect, err := d.client.ContainerInspect(ctx, containerID)
	if err != nil {
		return "", err
	}

	if inspect.ContainerJSONBase != nil && inspect.HostConfig != nil {
		if networkName := inspect.HostConfig.NetworkMode.NetworkName(); networkName != "" {
			return networkName, nil
		}
	}
	if inspect.NetworkSettings == nil {
		return "", fmt.Errorf("container %s has no network settings", containerID)
	}

	if _, ok := inspect.NetworkSettings.Networks[d.network]; ok {
		return d.network, nil
	}
	for networkName := range inspect.NetworkSettings.Networks {
		return networkName, nil
	}

	return "", fmt.Errorf("no network found for container %s", containerID)
}

// =============================================================================
// Credential helpers
// =============================================================================

func (d *DockerPreviewProvider) buildServiceEnvs(cfg *models.PreviewConfig, infraCreds map[string]preview.InfraCredential, extraEnv map[string]string) map[string]map[string]string {
	envs := make(map[string]map[string]string, len(cfg.Services))

	// Start with service-declared env vars.
	for name, svc := range cfg.Services {
		env := make(map[string]string, len(svc.Env))
		for k, v := range svc.Env {
			env[k] = v
		}
		envs[name] = env
	}

	// Inject infrastructure credentials into services per inject_into + inject_env.
	for infraName, infraCfg := range cfg.Infrastructure {
		cred, ok := infraCreds[infraName]
		if !ok {
			continue
		}
		for envKey, templateVal := range infraCfg.InjectEnv {
			resolved := resolveCredentialTemplate(templateVal, cred)
			for _, targetSvc := range infraCfg.InjectInto {
				if env, ok := envs[targetSvc]; ok {
					env[envKey] = resolved
				}
			}
		}
	}

	// Inject resolved preview secret env into scoped services. These values are
	// applied after repo env and generated infrastructure credentials, but
	// before platform env so PREVIEW_ORIGIN and similar worker-owned values
	// remain authoritative.
	for service, secretEnv := range cfg.RuntimeSecretEnv {
		env, ok := envs[service]
		if !ok {
			continue
		}
		for key, value := range secretEnv {
			env[key] = value
		}
	}

	// Inject platform-level env vars (e.g. PREVIEW_ORIGIN) into every service,
	// overriding any user-declared value. Applied last so it wins over both
	// service.env and infrastructure.inject_env. Mutation in place is fine —
	// env is the same map reference stored in envs[svcName].
	for _, env := range envs {
		for k, v := range extraEnv {
			env[k] = v
		}
	}

	return envs
}

func (d *DockerPreviewProvider) writeRuntimeSecretFiles(ctx context.Context, sb *agent.Sandbox, files []models.PreviewRuntimeSecretFile) error {
	if len(files) == 0 {
		return nil
	}
	if d.executor == nil {
		return fmt.Errorf("sandbox executor is not configured")
	}
	for _, file := range files {
		cmd, err := buildWriteRuntimeSecretFileCmd(file)
		if err != nil {
			return err
		}
		var stderr bytes.Buffer
		exitCode, err := d.executor.Exec(ctx, sb, cmd, io.Discard, &stderr)
		if err != nil {
			return fmt.Errorf("write %s: %w", file.Path, err)
		}
		if exitCode != 0 {
			return fmt.Errorf("write %s exited with code %d: %s", file.Path, exitCode, strings.TrimSpace(stderr.String()))
		}
	}
	return nil
}

func buildWriteRuntimeSecretFileCmd(file models.PreviewRuntimeSecretFile) (string, error) {
	cleanPath := path.Clean(file.Path)
	if file.Path == "" || path.IsAbs(file.Path) || strings.HasPrefix(cleanPath, "../") || cleanPath == ".." {
		return "", fmt.Errorf("secret file path %q must stay inside the repo", file.Path)
	}
	for _, part := range strings.Split(cleanPath, "/") {
		if part == ".git" {
			return "", fmt.Errorf("secret file path %q must not target .git", file.Path)
		}
	}
	mode := file.Mode
	if mode == "" {
		mode = "0600"
	}
	if _, err := strconv.ParseUint(mode, 8, 32); err != nil {
		return "", fmt.Errorf("secret file mode %q is not octal", mode)
	}
	dir := path.Dir(cleanPath)
	encoded := base64.StdEncoding.EncodeToString(file.Content)
	return fmt.Sprintf(
		`set -eu; mkdir -p %s; umask 077; base64 -d > %s <<'__143_SECRET_FILE__'
%s
__143_SECRET_FILE__
chmod %s %s`,
		shellEscape(dir),
		shellEscape(cleanPath),
		encoded,
		shellEscape(mode),
		shellEscape(cleanPath),
	), nil
}

func resolveCredentialTemplate(template string, cred preview.InfraCredential) string {
	r := strings.NewReplacer(
		"{{host}}", cred.Host,
		"{{port}}", fmt.Sprintf("%d", cred.Port),
		"{{username}}", cred.Username,
		"{{password}}", cred.Password,
		"{{database}}", cred.Database,
	)
	return r.Replace(template)
}

// buildInfraCredential constructs a fully-populated InfraCredential. All five
// fields (Host, Port, Username, Password, Database) must be set on the
// returned value — resolveCredentialTemplate substitutes every one of them
// into the inject_env DSN and a zero Host/Port silently produces a broken URL
// that the consuming service tries to dial against localhost.
func buildInfraCredential(infraName, host string, port int) (preview.InfraCredential, error) {
	password, err := preview.RandomHex(16)
	if err != nil {
		return preview.InfraCredential{}, fmt.Errorf("generate infra credential password: %w", err)
	}
	return preview.InfraCredential{
		Host:     host,
		Port:     port,
		Username: fmt.Sprintf("preview_%s", infraName),
		Password: password,
		Database: "preview_db",
	}, nil
}

// =============================================================================
// Cleanup
// =============================================================================

func (d *DockerPreviewProvider) cleanupState(handle string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := d.StopPreview(ctx, handle); err != nil {
		d.logger.Warn().Err(err).Str("handle", handle).Msg("preview cleanup remains pending")
	}
}

// =============================================================================
// Helpers
// =============================================================================

func generateHandle() (string, error) {
	return preview.RandomHex(16)
}

func shellEscape(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// previewLineSplitter is an io.Writer that calls onLine for each newline-
// delimited line written to it. Used as the stderr sink for ExecStream so
// stderr is fed into the same per-service ring buffer as stdout. The trailing
// flush() drains a partial final line that wasn't terminated by '\n' (a
// common shape for `go build` errors and panic stacks that exit without a
// newline) so it isn't silently lost.
type previewLineSplitter struct {
	onLine func(line []byte)
	buf    bytes.Buffer
}

func (l *previewLineSplitter) Write(p []byte) (int, error) {
	n := len(p)
	l.buf.Write(p)
	for {
		line, err := l.buf.ReadBytes('\n')
		if err != nil {
			l.buf.Write(line)
			break
		}
		l.onLine(bytes.TrimRight(line, "\n"))
	}
	return n, nil
}

func (l *previewLineSplitter) flush() {
	if l.buf.Len() > 0 {
		l.onLine(l.buf.Bytes())
		l.buf.Reset()
	}
}

// tcpPreviewStream wraps a net.Conn as a PreviewStream.
type tcpPreviewStream struct {
	net.Conn
}

// Close closes the underlying TCP connection. Safe to call multiple times.
func (s *tcpPreviewStream) Close() error {
	if s.Conn == nil {
		return nil
	}
	return s.Conn.Close()
}
