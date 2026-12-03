package providers

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/assembledhq/143/internal/models"
	"github.com/assembledhq/143/internal/services/agent"
	"github.com/assembledhq/143/internal/services/preview"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/google/uuid"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	if os.Getenv("GO_WANT_PREVIEW_PORT_LISTENER_HELPER") == "1" {
		runPreviewPortListenerHelper()
		return
	}
	os.Exit(m.Run())
}

type mockDockerPreviewClient struct {
	createConfig           *container.Config
	createHostConfig       *container.HostConfig
	createNetworkingConfig *network.NetworkingConfig
	inspectResp            container.InspectResponse

	// Image presence simulation:
	// - imagesPresent[ref] == true means ImageInspect returns success.
	// - imagePullCalls counts ImagePull invocations so tests can assert
	//   the lazy-pull path was (or was not) taken.
	// - imagePullErr, when set, makes ImagePull fail.
	// - imagePullPopulates, when true, flips imagesPresent[ref]=true
	//   after a successful pull so the post-pull verification inspect
	//   succeeds.
	// - imagePullBody, when set, replaces the default pull-stream payload
	//   so tests can inject errorDetail events.
	imagesPresent      map[string]bool
	imagePullCalls     int
	imagePullErr       error
	imagePullPopulates bool
	imagePullBody      string
	imagePullMu        sync.Mutex
}

func successfulPreviewDialer(_ context.Context, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	_ = server.Close()
	return client, nil
}

func previewReachableClient() *mockDockerPreviewClient {
	return &mockDockerPreviewClient{inspectResp: container.InspectResponse{
		NetworkSettings: &container.NetworkSettings{
			Networks: map[string]*network.EndpointSettings{
				"143-sandbox": {IPAddress: "172.30.0.2"},
			},
		},
	}}
}

func (m *mockDockerPreviewClient) ContainerCreate(_ context.Context, config *container.Config, hostConfig *container.HostConfig, networkingConfig *network.NetworkingConfig, _ *ocispec.Platform, _ string) (container.CreateResponse, error) {
	m.createConfig = config
	m.createHostConfig = hostConfig
	m.createNetworkingConfig = networkingConfig
	return container.CreateResponse{ID: "infra-1"}, nil
}

func (m *mockDockerPreviewClient) ContainerStart(_ context.Context, _ string, _ container.StartOptions) error {
	return nil
}

func (m *mockDockerPreviewClient) ContainerStop(_ context.Context, _ string, _ container.StopOptions) error {
	return nil
}

func (m *mockDockerPreviewClient) ContainerRemove(_ context.Context, _ string, _ container.RemoveOptions) error {
	return nil
}

func (m *mockDockerPreviewClient) ContainerInspect(_ context.Context, _ string) (container.InspectResponse, error) {
	return m.inspectResp, nil
}

func (m *mockDockerPreviewClient) ContainerExecCreate(_ context.Context, _ string, _ container.ExecOptions) (container.ExecCreateResponse, error) {
	return container.ExecCreateResponse{}, nil
}

func (m *mockDockerPreviewClient) ContainerExecAttach(_ context.Context, _ string, _ container.ExecAttachOptions) (types.HijackedResponse, error) {
	return types.HijackedResponse{}, nil
}

func (m *mockDockerPreviewClient) ContainerExecInspect(_ context.Context, _ string) (container.ExecInspect, error) {
	return container.ExecInspect{}, nil
}

func (m *mockDockerPreviewClient) ImageInspect(_ context.Context, ref string, _ ...client.ImageInspectOption) (image.InspectResponse, error) {
	m.imagePullMu.Lock()
	defer m.imagePullMu.Unlock()
	if m.imagesPresent[ref] {
		return image.InspectResponse{}, nil
	}
	return image.InspectResponse{}, cerrdefs.ErrNotFound
}

func (m *mockDockerPreviewClient) ImagePull(_ context.Context, ref string, _ image.PullOptions) (io.ReadCloser, error) {
	m.imagePullMu.Lock()
	m.imagePullCalls++
	if m.imagePullErr != nil {
		m.imagePullMu.Unlock()
		return nil, m.imagePullErr
	}
	if m.imagePullPopulates {
		if m.imagesPresent == nil {
			m.imagesPresent = map[string]bool{}
		}
		m.imagesPresent[ref] = true
	}
	body := m.imagePullBody
	m.imagePullMu.Unlock()
	if body == "" {
		body = `{"status":"Pulled"}`
	}
	return io.NopCloser(strings.NewReader(body)), nil
}

// gatedPullClient wraps the mock so ImagePull blocks on a shared channel —
// the singleflight dedup test needs concurrent callers to all queue up on
// the same key before any of them complete.
type gatedPullClient struct {
	*mockDockerPreviewClient
	gate <-chan struct{}
}

func (g *gatedPullClient) ImagePull(ctx context.Context, ref string, opts image.PullOptions) (io.ReadCloser, error) {
	<-g.gate
	return g.mockDockerPreviewClient.ImagePull(ctx, ref, opts)
}

type noopSandboxExecutor struct{}

func (n *noopSandboxExecutor) ExecStream(_ context.Context, _ *agent.Sandbox, _ string, _ func(line []byte), _ io.Writer) (int, error) {
	return 0, nil
}

func (n *noopSandboxExecutor) Exec(_ context.Context, _ *agent.Sandbox, _ string, _, _ io.Writer) (int, error) {
	return 0, nil
}

func (n *noopSandboxExecutor) ReadFile(_ context.Context, _ *agent.Sandbox, _ string) ([]byte, error) {
	return nil, nil
}

func TestBuildInfraEnv_Postgres(t *testing.T) {
	t.Parallel()
	d := &DockerPreviewProvider{}
	cred := preview.InfraCredential{
		Username: "preview_db",
		Password: "secret123",
		Database: "preview_db",
	}
	env := d.buildInfraEnv("postgres-17", cred)
	require.Contains(t, env, "POSTGRES_USER=preview_db")
	require.Contains(t, env, "POSTGRES_PASSWORD=secret123")
	require.Contains(t, env, "POSTGRES_DB=preview_db")
}

func TestNewDockerPreviewProvider_DefaultNetworkMatchesCompose(t *testing.T) {
	t.Parallel()

	provider := NewDockerPreviewProvider(nil, nil, zerolog.Nop())

	require.Equal(t, "143-sandbox", provider.network, "default preview network should match the sandbox bridge name")
}

func TestNewDockerPreviewProvider_WithPreviewNetworkOverride(t *testing.T) {
	t.Parallel()

	provider := NewDockerPreviewProvider(nil, nil, zerolog.Nop(), WithPreviewNetwork("custom-preview-net"))

	require.Equal(t, "custom-preview-net", provider.network, "explicit preview network option should override the default")
}

func TestProvisionInfra_UsesSandboxNetwork(t *testing.T) {
	t.Parallel()

	cli := &mockDockerPreviewClient{
		imagesPresent: map[string]bool{"postgres:17": true},
		inspectResp: container.InspectResponse{
			ContainerJSONBase: &container.ContainerJSONBase{
				HostConfig: &container.HostConfig{
					NetworkMode: container.NetworkMode("143-sandbox-custom"),
				},
			},
			NetworkSettings: &container.NetworkSettings{
				Networks: map[string]*network.EndpointSettings{
					"143-sandbox-custom": {IPAddress: "172.18.0.5"},
				},
			},
		},
	}
	provider := NewDockerPreviewProvider(cli, &noopSandboxExecutor{}, zerolog.Nop())

	handle, err := provider.provisionInfra(
		context.Background(),
		&agent.Sandbox{ID: "sandbox-1"},
		"preview-handle",
		"db",
		models.InfrastructureConfig{Template: "postgres-17"},
		preview.InfraTemplate{Image: "postgres:17", DefaultMemMB: 128, DefaultCPU: 0.25, DefaultPort: 5432},
	)

	require.NoError(t, err, "provisionInfra should use the sandbox network when creating infra containers")
	require.NotNil(t, handle, "provisionInfra should return a handle")
	require.Equal(t, container.NetworkMode("143-sandbox-custom"), cli.createHostConfig.NetworkMode, "infra containers should join the sandbox container network")
	require.Contains(t, cli.createNetworkingConfig.EndpointsConfig, "143-sandbox-custom", "network aliases should be attached to the sandbox network")
	require.Contains(t, cli.createHostConfig.CapDrop, "NET_RAW", "infra containers must not be able to spoof the worker's bridge address")
	require.Equal(t, "sandbox-1", cli.createConfig.Labels[infrastructureSandboxLabel], "infra containers should name their sandbox so the worker bridge allow-list lets only that sandbox reach them")
	require.Zero(t, cli.imagePullCalls, "image is already present; ensureImage must not pull")
}

// TestProvisionInfra_PullsMissingImage verifies the lazy-pull behavior:
// when the requested template image isn't on the host, provisionInfra
// pulls it before creating the container, so workers don't need every
// supported postgres/redis/mysql image pre-pulled at provision time.
func TestProvisionInfra_PullsMissingImage(t *testing.T) {
	t.Parallel()

	cli := &mockDockerPreviewClient{
		// Image starts absent; the pull populates it so the post-pull
		// verification inspect succeeds.
		imagesPresent:      map[string]bool{},
		imagePullPopulates: true,
		inspectResp: container.InspectResponse{
			ContainerJSONBase: &container.ContainerJSONBase{
				HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode("143-sandbox")},
			},
			NetworkSettings: &container.NetworkSettings{
				Networks: map[string]*network.EndpointSettings{"143-sandbox": {IPAddress: "172.18.0.5"}},
			},
		},
	}
	provider := NewDockerPreviewProvider(cli, &noopSandboxExecutor{}, zerolog.Nop())

	_, err := provider.provisionInfra(
		context.Background(),
		&agent.Sandbox{ID: "sandbox-1"},
		"preview-handle",
		"db",
		models.InfrastructureConfig{Template: "postgres-17"},
		preview.InfraTemplate{Image: "postgres:17-alpine", DefaultMemMB: 128, DefaultCPU: 0.25, DefaultPort: 5432},
	)

	require.NoError(t, err)
	require.Equal(t, 1, cli.imagePullCalls, "missing image should trigger exactly one pull")
}

// TestProvisionInfra_PullFailureSurfacesAsImageUnavailable verifies that
// when the registry pull fails, the caller receives ErrInfraImageUnavailable
// (the sentinel the HTTP handler maps to PREVIEW_INFRA_IMAGE_UNAVAILABLE).
// Bare network/registry errors must not bubble up unwrapped — that's what
// produced the opaque "failed to start preview" message before this fix.
func TestProvisionInfra_PullFailureSurfacesAsImageUnavailable(t *testing.T) {
	t.Parallel()

	cli := &mockDockerPreviewClient{
		imagesPresent: map[string]bool{},
		imagePullErr:  errors.New("registry unreachable"),
		// Provide a usable inspect response so resolveSandboxNetwork
		// succeeds; we want this test to fail in ensureImage, not earlier.
		inspectResp: container.InspectResponse{
			ContainerJSONBase: &container.ContainerJSONBase{
				HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode("143-sandbox")},
			},
			NetworkSettings: &container.NetworkSettings{
				Networks: map[string]*network.EndpointSettings{"143-sandbox": {IPAddress: "172.18.0.5"}},
			},
		},
	}
	provider := NewDockerPreviewProvider(cli, &noopSandboxExecutor{}, zerolog.Nop())

	_, err := provider.provisionInfra(
		context.Background(),
		&agent.Sandbox{ID: "sandbox-1"},
		"preview-handle",
		"db",
		models.InfrastructureConfig{Template: "postgres-17"},
		preview.InfraTemplate{Image: "postgres:17-alpine", DefaultMemMB: 128, DefaultCPU: 0.25, DefaultPort: 5432},
	)

	require.Error(t, err)
	require.ErrorIs(t, err, preview.ErrInfraImageUnavailable, "pull failures must wrap ErrInfraImageUnavailable so the handler can classify them")
	require.Contains(t, err.Error(), "postgres:17-alpine", "error must name the image so the user can debug")
	require.Contains(t, err.Error(), "registry unreachable", "error must include the underlying cause")
}

// TestProvisionInfra_PullStreamErrorDetailSurfaces verifies that registry
// errors which Docker reports as JSON `errorDetail` events inside the pull
// stream — rather than as an ImagePull return value — are surfaced to the
// caller. Without parsing the stream the user sees the useless message
// "image not present after pull"; with parsing they see the actual cause
// (manifest unknown, unauthorized, rate limit, …).
func TestProvisionInfra_PullStreamErrorDetailSurfaces(t *testing.T) {
	t.Parallel()

	cli := &mockDockerPreviewClient{
		imagesPresent: map[string]bool{},
		// Simulate Docker's NDJSON pull stream emitting an error event.
		imagePullBody: `{"status":"Pulling from library/postgres"}` + "\n" +
			`{"errorDetail":{"message":"manifest for postgres:99-alpine not found: manifest unknown"},"error":"manifest unknown"}` + "\n",
		inspectResp: container.InspectResponse{
			ContainerJSONBase: &container.ContainerJSONBase{
				HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode("143-sandbox")},
			},
			NetworkSettings: &container.NetworkSettings{
				Networks: map[string]*network.EndpointSettings{"143-sandbox": {IPAddress: "172.18.0.5"}},
			},
		},
	}
	provider := NewDockerPreviewProvider(cli, &noopSandboxExecutor{}, zerolog.Nop())

	_, err := provider.provisionInfra(
		context.Background(),
		&agent.Sandbox{ID: "sandbox-1"},
		"preview-handle",
		"db",
		models.InfrastructureConfig{Template: "postgres-17"},
		preview.InfraTemplate{Image: "postgres:99-alpine", DefaultMemMB: 128, DefaultCPU: 0.25, DefaultPort: 5432},
	)

	require.Error(t, err)
	require.ErrorIs(t, err, preview.ErrInfraImageUnavailable)
	require.Contains(t, err.Error(), "manifest for postgres:99-alpine not found", "errorDetail message must reach the user, not be swallowed by io.Discard")
}

// TestEnsureImage_SingleflightDedupes verifies that two concurrent
// ensureImage calls for the same ref share one underlying ImagePull call.
// Without dedup, every preview start that lands on a missing image would
// fan out a separate pull stream against the daemon — wasteful and prone
// to thundering-herd at boot.
func TestEnsureImage_SingleflightDedupes(t *testing.T) {
	t.Parallel()

	// pullGate blocks ImagePull until the test releases it, giving
	// concurrent callers time to all enter the singleflight before any
	// of them complete. Without this gate the first caller could finish
	// before the second arrives, defeating the dedup test.
	pullGate := make(chan struct{})
	cli := &gatedPullClient{
		mockDockerPreviewClient: &mockDockerPreviewClient{
			imagesPresent:      map[string]bool{},
			imagePullPopulates: true,
		},
		gate: pullGate,
	}
	provider := NewDockerPreviewProvider(cli, &noopSandboxExecutor{}, zerolog.Nop())

	const callers = 5
	errCh := make(chan error, callers)
	for i := 0; i < callers; i++ {
		go func() {
			errCh <- provider.ensureImage(context.Background(), "postgres:17-alpine")
		}()
	}
	// Release the pull and collect results.
	close(pullGate)
	for i := 0; i < callers; i++ {
		require.NoError(t, <-errCh)
	}
	require.Equal(t, 1, cli.imagePullCalls, "%d concurrent ensureImage callers should share a single underlying pull", callers)
}

func TestBuildInfraEnv_Redis(t *testing.T) {
	t.Parallel()
	d := &DockerPreviewProvider{}
	cred := preview.InfraCredential{Password: "redispass"}
	env := d.buildInfraEnv("redis-7", cred)
	require.Equal(t, []string{"REDIS_PASSWORD=redispass"}, env)
}

func TestBuildInfraEnv_MySQL(t *testing.T) {
	t.Parallel()
	d := &DockerPreviewProvider{}
	cred := preview.InfraCredential{
		Username: "preview_db",
		Password: "mysqlpass",
		Database: "preview_db",
	}
	env := d.buildInfraEnv("mysql-8", cred)
	require.Len(t, env, 4)
	require.Contains(t, env, "MYSQL_ROOT_PASSWORD=mysqlpass")
	require.Contains(t, env, "MYSQL_USER=preview_db")
	require.Contains(t, env, "MYSQL_PASSWORD=mysqlpass")
	require.Contains(t, env, "MYSQL_DATABASE=preview_db")
}

func TestBuildInfraEnv_Unknown(t *testing.T) {
	t.Parallel()
	d := &DockerPreviewProvider{}
	env := d.buildInfraEnv("unknown-1", preview.InfraCredential{})
	require.Nil(t, env)
}

func TestResolveCredentialTemplate(t *testing.T) {
	t.Parallel()
	cred := preview.InfraCredential{
		Host:     "preview-db-abc123",
		Port:     5432,
		Username: "preview_db",
		Password: "secret",
		Database: "preview_db",
	}
	result := resolveCredentialTemplate("postgres://{{username}}:{{password}}@{{host}}:{{port}}/{{database}}", cred)
	require.Equal(t, "postgres://preview_db:secret@preview-db-abc123:5432/preview_db", result)
}

// TestBuildInfraCredential_PopulatesAllFields locks in the invariant that the
// constructor populates every field consumed by resolveCredentialTemplate. A
// previous bug left Host/Port unset and produced a DSN with empty host/port,
// which the migrator silently dialed against [::1]:5432 instead of the real
// container.
func TestBuildInfraCredential_PopulatesAllFields(t *testing.T) {
	t.Parallel()
	cred, err := buildInfraCredential("db", "preview-db-abc123", 5432)
	require.NoError(t, err)
	require.Equal(t, "preview-db-abc123", cred.Host)
	require.Equal(t, 5432, cred.Port)
	require.Equal(t, "preview_db", cred.Username)
	require.Equal(t, "preview_db", cred.Database)
	require.Len(t, cred.Password, 32) // 16 bytes → 32 hex chars
}

func TestGenerateHandle(t *testing.T) {
	t.Parallel()
	h1, err := preview.RandomHex(16)
	require.NoError(t, err)
	h2, err := preview.RandomHex(16)
	require.NoError(t, err)
	require.Len(t, h1, 32)
	require.NotEqual(t, h1, h2)
}

func TestShellEscape(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input, want string
	}{
		{"simple", "'simple'"},
		{"with space", "'with space'"},
		{"it's", "'it'\\''s'"},
		{"", "''"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, shellEscape(tt.input))
		})
	}
}

func TestBuildServiceEnvs(t *testing.T) {
	t.Parallel()
	d := &DockerPreviewProvider{}

	cfg := &models.PreviewConfig{
		Primary: "web",
		Services: map[string]models.ServiceConfig{
			"web": {
				Port: 3000,
				Env:  map[string]string{"NODE_ENV": "development"},
			},
			"worker": {
				Port: 4000,
				Env:  map[string]string{"WORKER_THREADS": "2"},
			},
		},
		Infrastructure: map[string]models.InfrastructureConfig{
			"db": {
				Template:   "postgres-17",
				InjectEnv:  map[string]string{"DATABASE_URL": "postgres://{{username}}:{{password}}@{{host}}:{{port}}/{{database}}"},
				InjectInto: []string{"web", "worker"},
			},
		},
	}

	// Build the credential via the production constructor so this test
	// exercises the same wiring as provisionInfra. A prior version of this
	// test hand-rolled the InfraCredential literal with Host/Port set, which
	// hid a bug where the production path stored a credential with empty
	// Host/Port and produced an unconnectable DATABASE_URL.
	cred, err := buildInfraCredential("db", "preview-db-abc", 5432)
	require.NoError(t, err)
	infraCreds := map[string]preview.InfraCredential{"db": cred}
	expectedDSN := fmt.Sprintf("postgres://preview_db:%s@preview-db-abc:5432/preview_db", cred.Password)

	envs := d.buildServiceEnvs(cfg, infraCreds, nil)

	// web should have NODE_ENV + DATABASE_URL
	require.Equal(t, "development", envs["web"]["NODE_ENV"])
	require.Equal(t, expectedDSN, envs["web"]["DATABASE_URL"])

	// worker should have WORKER_THREADS + DATABASE_URL
	require.Equal(t, "2", envs["worker"]["WORKER_THREADS"])
	require.Equal(t, expectedDSN, envs["worker"]["DATABASE_URL"])
}

// TestBuildServiceEnvs_ExtraEnvOverrides verifies that platform-level extras
// (e.g. PREVIEW_ORIGIN) are applied to every service and win over both user
// env and infra-injected env.
func TestBuildServiceEnvs_ExtraEnvOverrides(t *testing.T) {
	t.Parallel()
	d := &DockerPreviewProvider{}

	cfg := &models.PreviewConfig{
		Primary: "web",
		Services: map[string]models.ServiceConfig{
			"web":    {Port: 3000, Env: map[string]string{"PREVIEW_ORIGIN": "user-wins"}},
			"worker": {Port: 9000},
		},
		Infrastructure: map[string]models.InfrastructureConfig{},
	}

	envs := d.buildServiceEnvs(cfg, nil, map[string]string{"PREVIEW_ORIGIN": "http://abc.preview.localhost:9090"})

	require.Equal(t, "http://abc.preview.localhost:9090", envs["web"]["PREVIEW_ORIGIN"], "extraEnv must override user-declared value")
	require.Equal(t, "http://abc.preview.localhost:9090", envs["worker"]["PREVIEW_ORIGIN"], "extraEnv must reach services with no user env")
}

func TestBuildServiceEnvs_RuntimeSecretEnvScopedBeforePlatformEnv(t *testing.T) {
	t.Parallel()
	d := &DockerPreviewProvider{}

	cfg := &models.PreviewConfig{
		Primary: "web",
		Services: map[string]models.ServiceConfig{
			"web":    {Port: 3000, Env: map[string]string{"DATABASE_URL": "repo", "PREVIEW_ORIGIN": "repo-origin"}},
			"worker": {Port: 9000},
		},
		Infrastructure: map[string]models.InfrastructureConfig{},
		RuntimeSecretEnv: map[string]map[string]string{
			"web": {"DATABASE_URL": "secret", "PREVIEW_ORIGIN": "secret-origin"},
		},
	}

	envs := d.buildServiceEnvs(cfg, nil, map[string]string{"PREVIEW_ORIGIN": "platform-origin"})

	require.Equal(t, "secret", envs["web"]["DATABASE_URL"], "runtime secret env should override repo env for scoped services")
	require.Equal(t, "platform-origin", envs["web"]["PREVIEW_ORIGIN"], "platform env should remain authoritative over secret env")
	require.Empty(t, envs["worker"]["DATABASE_URL"], "runtime secret env should not reach unscoped services")
}

func TestBuildServiceEnvs_NoInfra(t *testing.T) {
	t.Parallel()
	d := &DockerPreviewProvider{}

	cfg := &models.PreviewConfig{
		Primary: "web",
		Services: map[string]models.ServiceConfig{
			"web": {
				Port: 3000,
				Env:  map[string]string{"PORT": "3000"},
			},
		},
		Infrastructure: map[string]models.InfrastructureConfig{},
	}

	envs := d.buildServiceEnvs(cfg, nil, nil)
	require.Equal(t, "3000", envs["web"]["PORT"])
	require.Len(t, envs["web"], 1)
}

func TestTcpPreviewStream_NilClose(t *testing.T) {
	t.Parallel()
	s := &tcpPreviewStream{Conn: nil}
	require.NoError(t, s.Close())
}

// hangingSandboxExecutor blocks Exec on a per-call channel so tests can prove
// the readiness loop bounds each docker-exec attempt with a timeout instead
// of letting a wedged daemon stall the whole probe.
type hangingSandboxExecutor struct {
	calls   chan struct{}
	release chan struct{}
}

func (h *hangingSandboxExecutor) ExecStream(_ context.Context, _ *agent.Sandbox, _ string, _ func(line []byte), _ io.Writer) (int, error) {
	return 0, nil
}

func (h *hangingSandboxExecutor) Exec(ctx context.Context, _ *agent.Sandbox, _ string, _, _ io.Writer) (int, error) {
	if h.calls != nil {
		select {
		case h.calls <- struct{}{}:
		default:
		}
	}
	if h.release != nil {
		select {
		case <-h.release:
		case <-ctx.Done():
			return 1, ctx.Err()
		}
	} else {
		<-ctx.Done()
		return 1, ctx.Err()
	}
	return 1, nil
}

func (h *hangingSandboxExecutor) ReadFile(_ context.Context, _ *agent.Sandbox, _ string) ([]byte, error) {
	return nil, nil
}

// recordingObserver captures Ready/Failed calls so tests can assert the
// provider notified the observer at the right transitions. Safe for
// concurrent use because progressive support and the startService goroutine
// can both fire it at the same time.
type recordingObserver struct {
	mu                 sync.Mutex
	readyCalls         []recordedReady
	failedCalls        []recordedFailed
	installFailedCalls []recordedInstallFailed
	installOutputCalls []recordedInstallOutput
	outputCalls        []recordedOutput
	cacheRestores      []recordedCacheEvent
	cacheSaves         []recordedCacheEvent
	pmCacheRestores    []recordedCacheEvent
	pmCacheSaves       []recordedCacheEvent
	buildCacheRestores []recordedCacheEvent
	buildCacheSaves    []recordedCacheEvent
	phaseStarts        []string
	phaseEnds          []string
}

type recordedReady struct {
	name string
	port int
	pid  int
}

type recordedFailed struct {
	name   string
	errMsg string
	tail   []string
}

type recordedInstallFailed struct {
	errMsg string
	tail   []string
}

type recordedInstallOutput struct {
	line string
}

type recordedOutput struct {
	name string
	line string
}

type recordedCacheEvent struct {
	status    string
	cacheKey  string
	sizeBytes int64
	err       error
}

func (r *recordingObserver) OnDependencyCacheRestore(status string, cacheKey string, sizeBytes int64, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cacheRestores = append(r.cacheRestores, recordedCacheEvent{status: status, cacheKey: cacheKey, sizeBytes: sizeBytes, err: err})
}

func (r *recordingObserver) OnDependencyCacheSave(status string, cacheKey string, sizeBytes int64, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cacheSaves = append(r.cacheSaves, recordedCacheEvent{status: status, cacheKey: cacheKey, sizeBytes: sizeBytes, err: err})
}

func (r *recordingObserver) OnPackageManagerCacheRestore(status string, cacheKey string, sizeBytes int64, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pmCacheRestores = append(r.pmCacheRestores, recordedCacheEvent{status: status, cacheKey: cacheKey, sizeBytes: sizeBytes, err: err})
}

func (r *recordingObserver) OnPackageManagerCacheSave(status string, cacheKey string, sizeBytes int64, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pmCacheSaves = append(r.pmCacheSaves, recordedCacheEvent{status: status, cacheKey: cacheKey, sizeBytes: sizeBytes, err: err})
}

func (r *recordingObserver) OnBuildCacheRestore(status string, cacheKey string, sizeBytes int64, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buildCacheRestores = append(r.buildCacheRestores, recordedCacheEvent{status: status, cacheKey: cacheKey, sizeBytes: sizeBytes, err: err})
}

func (r *recordingObserver) OnBuildCacheSave(status string, cacheKey string, sizeBytes int64, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buildCacheSaves = append(r.buildCacheSaves, recordedCacheEvent{status: status, cacheKey: cacheKey, sizeBytes: sizeBytes, err: err})
}

func (r *recordingObserver) OnPhaseStart(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.phaseStarts = append(r.phaseStarts, name)
}

func (r *recordingObserver) OnPhaseEnd(name string, _ error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.phaseEnds = append(r.phaseEnds, name)
}

func (r *recordingObserver) OnServiceOutput(name, line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.outputCalls = append(r.outputCalls, recordedOutput{name: name, line: line})
}

func (r *recordingObserver) OnServiceReady(name string, port, pid int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.readyCalls = append(r.readyCalls, recordedReady{name: name, port: port, pid: pid})
}

func (r *recordingObserver) OnServiceFailed(name, errMsg string, tail []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failedCalls = append(r.failedCalls, recordedFailed{
		name:   name,
		errMsg: errMsg,
		tail:   append([]string(nil), tail...),
	})
}

func (r *recordingObserver) OnInstallFailed(errMsg string, tail []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.installFailedCalls = append(r.installFailedCalls, recordedInstallFailed{
		errMsg: errMsg,
		tail:   append([]string(nil), tail...),
	})
}

func (r *recordingObserver) OnInstallOutput(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.installOutputCalls = append(r.installOutputCalls, recordedInstallOutput{line: line})
}

func (r *recordingObserver) ready() []recordedReady {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedReady(nil), r.readyCalls...)
}

func (r *recordingObserver) failed() []recordedFailed {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedFailed(nil), r.failedCalls...)
}

func (r *recordingObserver) installFailed() []recordedInstallFailed {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedInstallFailed(nil), r.installFailedCalls...)
}

func (r *recordingObserver) installOutput() []recordedInstallOutput {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedInstallOutput(nil), r.installOutputCalls...)
}

func (r *recordingObserver) output() []recordedOutput {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedOutput(nil), r.outputCalls...)
}

func (r *recordingObserver) serviceFailures() []recordedFailed {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedFailed(nil), r.failedCalls...)
}

func (r *recordingObserver) dependencyCacheRestores() []recordedCacheEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedCacheEvent(nil), r.cacheRestores...)
}

func (r *recordingObserver) dependencyCacheSaves() []recordedCacheEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedCacheEvent(nil), r.cacheSaves...)
}

func (r *recordingObserver) packageManagerCacheRestores() []recordedCacheEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedCacheEvent(nil), r.pmCacheRestores...)
}

func (r *recordingObserver) buildCacheRestoreEvents() []recordedCacheEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedCacheEvent(nil), r.buildCacheRestores...)
}

func (r *recordingObserver) buildCacheSaveEvents() []recordedCacheEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedCacheEvent(nil), r.buildCacheSaves...)
}

func (r *recordingObserver) packageManagerCacheSaves() []recordedCacheEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedCacheEvent(nil), r.pmCacheSaves...)
}

func (r *recordingObserver) phasesStarted() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.phaseStarts...)
}

func (r *recordingObserver) phasesEnded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.phaseEnds...)
}

type fakeDependencyCache struct {
	mu                  sync.Mutex
	findHit             *preview.DependencyCacheHit
	findErr             error
	restoreErr          error
	saveErr             error
	pmFindHit           *preview.DependencyCacheHit
	pmFindErr           error
	pmRestoreErr        error
	pmSaveErr           error
	buildFindHit        *preview.DependencyCacheHit
	buildFindErr        error
	buildRestoreErr     error
	buildSaveErr        error
	finds               int
	restores            int
	saves               int
	savePaths           []string
	pathFinds           map[models.PreviewCacheKind]int
	pathRestores        map[models.PreviewCacheKind]int
	pathSaves           map[models.PreviewCacheKind]int
	restoreRoots        []models.PreviewCacheRoot
	saveSpecs           []preview.PreviewPathCacheSaveSpec
	producerBenefits    []time.Duration
	producerBenefitIDs  []uuid.UUID
	producerBaselines   []time.Duration
	producerBaselineIDs []uuid.UUID
	saveStarted         chan models.PreviewCacheKind
	// saveHook, when set, runs at the start of every SavePathCache. Tests use it
	// to observe save ordering relative to other launch phases.
	saveHook func(models.PreviewCacheKind)
	// findHook observes lookup ordering without racing a post-return counter.
	findHook func(models.PreviewCacheKind)
	// buildSaveBlock, when set, makes build-output saves block until the channel
	// is closed — used to prove StopPreview awaits the save.
	buildSaveBlock chan struct{}
}

func (f *fakeDependencyCache) Find(context.Context, uuid.UUID, uuid.UUID, string) (*preview.DependencyCacheHit, error) {
	return f.FindPathCache(context.Background(), uuid.Nil, uuid.Nil, models.PreviewCacheKindInstallOutput, "")
}

func (f *fakeDependencyCache) Restore(context.Context, *agent.Sandbox, *preview.DependencyCacheHit) error {
	return f.RestorePathCache(context.Background(), nil, nil, models.PreviewCacheRootWorkDir)
}

func (f *fakeDependencyCache) Save(ctx context.Context, sb *agent.Sandbox, cacheKey string, paths []string, metadata preview.DependencyCacheMetadata) (preview.DependencyCacheSaveResult, error) {
	return f.SavePathCache(ctx, sb, preview.PreviewPathCacheSaveSpec{
		Kind:     models.PreviewCacheKindInstallOutput,
		Root:     models.PreviewCacheRootWorkDir,
		CacheKey: cacheKey,
		Paths:    paths,
		Metadata: metadata,
	})
}

func (f *fakeDependencyCache) FindPathCache(_ context.Context, _ uuid.UUID, _ uuid.UUID, kind models.PreviewCacheKind, _ string) (*preview.DependencyCacheHit, error) {
	if f.findHook != nil {
		f.findHook(kind)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pathFinds == nil {
		f.pathFinds = map[models.PreviewCacheKind]int{}
	}
	f.pathFinds[kind]++
	switch kind {
	case models.PreviewCacheKindPackageManager:
		return f.pmFindHit, f.pmFindErr
	case models.PreviewCacheKindBuildOutput:
		return f.buildFindHit, f.buildFindErr
	default:
		f.finds++
		return f.findHit, f.findErr
	}
}

func (f *fakeDependencyCache) RestorePathCache(_ context.Context, _ *agent.Sandbox, hit *preview.DependencyCacheHit, root models.PreviewCacheRoot) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	kind := models.PreviewCacheKindInstallOutput
	if root == models.PreviewCacheRootHomeDir {
		kind = models.PreviewCacheKindPackageManager
	}
	if hit != nil && hit.Entry.CacheKind != "" {
		kind = hit.Entry.CacheKind
	}
	if f.pathRestores == nil {
		f.pathRestores = map[models.PreviewCacheKind]int{}
	}
	f.pathRestores[kind]++
	f.restoreRoots = append(f.restoreRoots, root)
	switch kind {
	case models.PreviewCacheKindPackageManager:
		return f.pmRestoreErr
	case models.PreviewCacheKindBuildOutput:
		return f.buildRestoreErr
	default:
		f.restores++
		return f.restoreErr
	}
}

func (f *fakeDependencyCache) SavePathCache(ctx context.Context, _ *agent.Sandbox, spec preview.PreviewPathCacheSaveSpec) (preview.DependencyCacheSaveResult, error) {
	if f.saveHook != nil {
		f.saveHook(spec.Kind)
	}
	if f.saveStarted != nil {
		select {
		case f.saveStarted <- spec.Kind:
		default:
		}
	}
	if f.buildSaveBlock != nil && spec.Kind == models.PreviewCacheKindBuildOutput {
		select {
		case <-f.buildSaveBlock:
		case <-ctx.Done():
			return preview.DependencyCacheSaveResult{}, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pathSaves == nil {
		f.pathSaves = map[models.PreviewCacheKind]int{}
	}
	f.pathSaves[spec.Kind]++
	f.saveSpecs = append(f.saveSpecs, spec)
	switch spec.Kind {
	case models.PreviewCacheKindPackageManager:
		return preview.DependencyCacheSaveResult{SizeBytes: 456}, f.pmSaveErr
	case models.PreviewCacheKindBuildOutput:
		return preview.DependencyCacheSaveResult{SizeBytes: 789}, f.buildSaveErr
	default:
		f.saves++
		f.savePaths = append([]string(nil), spec.Paths...)
		return preview.DependencyCacheSaveResult{SizeBytes: 123}, f.saveErr
	}
}

func (f *fakeDependencyCache) RecordPathCacheProducerBenefit(_ context.Context, hit *preview.DependencyCacheHit, benefit time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.producerBenefits = append(f.producerBenefits, benefit)
	if hit != nil {
		f.producerBenefitIDs = append(f.producerBenefitIDs, hit.Entry.ID)
	}
	return nil
}

func (f *fakeDependencyCache) RecordPathCacheProducerBaseline(_ context.Context, hit *preview.DependencyCacheHit, baseline time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.producerBaselines = append(f.producerBaselines, baseline)
	if hit != nil {
		f.producerBaselineIDs = append(f.producerBaselineIDs, hit.Entry.ID)
	}
	return nil
}

func (f *fakeDependencyCache) counts() (int, int, int, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.finds, f.restores, f.saves, append([]string(nil), f.savePaths...)
}

func (f *fakeDependencyCache) pathCounts() (map[models.PreviewCacheKind]int, map[models.PreviewCacheKind]int, map[models.PreviewCacheKind]int, []models.PreviewCacheRoot, []preview.PreviewPathCacheSaveSpec) {
	f.mu.Lock()
	defer f.mu.Unlock()
	finds := map[models.PreviewCacheKind]int{}
	for kind, count := range f.pathFinds {
		finds[kind] = count
	}
	restores := map[models.PreviewCacheKind]int{}
	for kind, count := range f.pathRestores {
		restores[kind] = count
	}
	saves := map[models.PreviewCacheKind]int{}
	for kind, count := range f.pathSaves {
		saves[kind] = count
	}
	return finds, restores, saves, append([]models.PreviewCacheRoot(nil), f.restoreRoots...), append([]preview.PreviewPathCacheSaveSpec(nil), f.saveSpecs...)
}

func TestDockerPreviewProvider_RecordCacheProducerBenefitsSharesMarginalBudget(t *testing.T) {
	t.Parallel()

	cache := &fakeDependencyCache{}
	provider := &DockerPreviewProvider{logger: zerolog.Nop()}
	firstID, secondID, zeroID := uuid.New(), uuid.New(), uuid.New()
	provider.recordCacheProducerBenefits(context.Background(), cache, []*preview.DependencyCacheHit{
		{Entry: models.PreviewDependencyCache{ID: firstID, CacheKey: "first", ProducerDurationMS: 100_000}},
		{Entry: models.PreviewDependencyCache{ID: secondID, CacheKey: "second", ProducerDurationMS: 100_000}},
	}, []*preview.DependencyCacheHit{
		{Entry: models.PreviewDependencyCache{ID: zeroID, CacheKey: "zero", ProducerDurationMS: 100_000}},
	}, 40*time.Second, true)

	cache.mu.Lock()
	benefits := append([]time.Duration(nil), cache.producerBenefits...)
	benefitIDs := append([]uuid.UUID(nil), cache.producerBenefitIDs...)
	cache.mu.Unlock()
	require.Equal(t, []time.Duration{30 * time.Second, 30 * time.Second, 0}, benefits, "restored caches should share only the aggregate cold-work savings and record non-contributors as zero")
	require.Equal(t, []uuid.UUID{firstID, secondID, zeroID}, benefitIDs, "benefit telemetry should be attributed to each restored cache exactly once")
}

func TestObservedColdProducerDurationMS(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		duration        time.Duration
		producerWasCold bool
		expected        int64
	}{
		{name: "cold producer preserves duration", duration: 1250 * time.Millisecond, producerWasCold: true, expected: 1250},
		{name: "sub-millisecond cold producer rounds up", duration: time.Microsecond, producerWasCold: true, expected: 1},
		{name: "warm producer leaves baseline unknown", duration: 30 * time.Second, producerWasCold: false, expected: 0},
		{name: "missing duration remains unknown", duration: 0, producerWasCold: true, expected: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.expected, observedColdProducerDurationMS(tt.duration, tt.producerWasCold), "producer baseline should only contain a measured cold duration")
		})
	}
}

func TestDockerPreviewProvider_RecordBuildCacheProducerBenefitsSharesWorkdirAndHomeBudget(t *testing.T) {
	t.Parallel()

	cache := &fakeDependencyCache{}
	provider := &DockerPreviewProvider{dependencyCache: cache, logger: zerolog.Nop()}
	workdirID, homeID := uuid.New(), uuid.New()
	state := &previewState{
		buildCacheRestoredHit: &preview.DependencyCacheHit{
			Entry: models.PreviewDependencyCache{ID: workdirID, CacheKey: "workdir", ProducerDurationMS: 100_000},
		},
		buildCacheHomeSets: []*previewBuildCacheSet{{
			name: "gocache",
			restoredHit: &preview.DependencyCacheHit{
				Entry: models.PreviewDependencyCache{ID: homeID, CacheKey: "home", ProducerDurationMS: 100_000},
			},
		}},
	}

	provider.recordBuildCacheProducerBenefits(context.Background(), state, 70*time.Second, true)
	// Repeated phase-end paths must not duplicate either cache's observation.
	provider.recordBuildCacheProducerBenefits(context.Background(), state, time.Second, true)

	cache.mu.Lock()
	benefits := append([]time.Duration(nil), cache.producerBenefits...)
	benefitIDs := append([]uuid.UUID(nil), cache.producerBenefitIDs...)
	cache.mu.Unlock()
	require.Equal(t, []time.Duration{15 * time.Second, 15 * time.Second}, benefits, "home and workdir caches should share the single end-to-end producer savings budget")
	require.Equal(t, []uuid.UUID{workdirID, homeID}, benefitIDs, "each build cache class should record exactly one shared-budget observation")
	require.Equal(t, 70*time.Second, state.buildCacheProducerDuration, "all build cache saves should retain the full build-plus-readiness producer duration")
}

func TestDockerPreviewProvider_RunServiceBuildsDefersBuildCacheBenefitUntilReadiness(t *testing.T) {
	t.Parallel()

	cache := &fakeDependencyCache{}
	provider := &DockerPreviewProvider{
		dependencyCache: cache,
		executor:        &fakeServiceExecutor{},
		logger:          zerolog.Nop(),
	}
	state := &previewState{sandbox: &agent.Sandbox{WorkDir: "/workspace/repo", HomeDir: "/home/codex"}}
	cfg := &models.PreviewConfig{
		Primary: "web",
		Services: map[string]models.ServiceConfig{
			"web": {Build: []string{"go", "build", "./cmd/web"}},
		},
	}

	err := provider.runServiceBuilds(context.Background(), state, cfg, preview.StartPreviewOptions{OrgID: uuid.New()}, nil)
	require.NoError(t, err, "explicit service build should complete")
	require.Positive(t, state.serviceBuildDuration, "service build duration should be retained for the final end-to-end observation")
	require.False(t, state.buildCacheBenefitRecorded, "explicit build completion must not finalize build-cache accounting before boot-time compilation finishes")

	cache.mu.Lock()
	benefits := append([]time.Duration(nil), cache.producerBenefits...)
	cache.mu.Unlock()
	require.Empty(t, benefits, "explicit build completion should not record a partial producer-benefit budget")
}

func TestDockerPreviewProvider_RecordCacheProducerBenefitsIgnoresFailedProducer(t *testing.T) {
	t.Parallel()

	cache := &fakeDependencyCache{}
	provider := &DockerPreviewProvider{logger: zerolog.Nop()}
	restored := []*preview.DependencyCacheHit{
		{Entry: models.PreviewDependencyCache{ID: uuid.New(), CacheKey: "package-manager", ProducerDurationMS: 100_000}},
		{Entry: models.PreviewDependencyCache{ID: uuid.New(), CacheKey: "install-artifact", ProducerDurationMS: 100_000}},
	}
	// This is the shape the install-failed and build-failed call sites use.
	provider.recordCacheProducerBenefits(context.Background(), cache, nil, restored, 0, false)

	cache.mu.Lock()
	benefits := append([]time.Duration(nil), cache.producerBenefits...)
	cache.mu.Unlock()
	require.Empty(t, benefits, "a failed install/build observes no marginal benefit, so it must not record a zero sample that drags the admission average down and disables a working cache")
}

func TestDockerPreviewProvider_RecordCacheProducerBaselinesPersistsLegacyColdSample(t *testing.T) {
	t.Parallel()

	cache := &fakeDependencyCache{}
	provider := &DockerPreviewProvider{logger: zerolog.Nop()}
	firstID, secondID := uuid.New(), uuid.New()
	provider.recordCacheProducerBaselines(context.Background(), cache, []*preview.DependencyCacheHit{
		{Entry: models.PreviewDependencyCache{ID: firstID, CacheKey: "first"}},
		{Entry: models.PreviewDependencyCache{ID: secondID, CacheKey: "second"}},
	}, 5*time.Second)

	cache.mu.Lock()
	baselines := append([]time.Duration(nil), cache.producerBaselines...)
	baselineIDs := append([]uuid.UUID(nil), cache.producerBaselineIDs...)
	cache.mu.Unlock()
	require.Equal(t, []time.Duration{5 * time.Second, 5 * time.Second}, baselines, "each legacy cache skipped for a cold sample should receive the observed producer baseline")
	require.Equal(t, []uuid.UUID{firstID, secondID}, baselineIDs, "baseline telemetry should target each legacy cache row exactly once")
}

func TestDockerPreviewProvider_FailureCacheFlushIsConcurrentAndSharedBudgeted(t *testing.T) {
	t.Parallel()

	saveStarted := make(chan models.PreviewCacheKind, 3)
	cache := &fakeDependencyCache{
		saveStarted:    saveStarted,
		buildSaveBlock: make(chan struct{}),
	}
	provider := &DockerPreviewProvider{dependencyCache: cache, logger: zerolog.Nop()}
	state := &previewState{
		sandbox:         &agent.Sandbox{WorkDir: "/workspace/repo", HomeDir: "/home/codex"},
		buildCacheKey:   "workdir",
		buildCachePaths: []string{"node_modules/.cache/turbo"},
		buildCacheHomeSets: []*previewBuildCacheSet{
			{name: "gocache", key: "gocache", paths: []string{".cache/go-build"}},
			{name: "gomodcache", key: "gomodcache", paths: []string{"go/pkg/mod"}},
		},
	}
	started := time.Now()
	provider.flushBuildCachesBeforeCleanupWithBudget(context.Background(), state, &models.PreviewInstallConfig{Command: []string{"go", "mod", "download"}}, preview.StartPreviewOptions{OrgID: uuid.New()}, nil, 50*time.Millisecond)

	require.Less(t, time.Since(started), time.Second, "failure-path cache flushing should return at the one shared budget")
	require.Equal(t, 3, len(saveStarted), "all independent cache sets should begin concurrently instead of serializing their individual timeouts")
}

// fakeServiceExecutor lets a single test customize what each kind of exec
// call returns. ExecStream simulates the long-running service process
// (npm run dev / sh script.sh); Exec handles the readiness curl probes
// and the per-service `lsof` PID detection.
type fakeServiceExecutor struct {
	execStreamFn func(ctx context.Context, cmd string, onLine func([]byte)) (int, error)
	execFn       func(ctx context.Context, cmd string) (int, error)
	readFileFn   func(ctx context.Context, path string) ([]byte, error)
}

func (f *fakeServiceExecutor) ExecStream(ctx context.Context, _ *agent.Sandbox, cmd string, onLine func(line []byte), _ io.Writer) (int, error) {
	if f.execStreamFn != nil {
		return f.execStreamFn(ctx, cmd, onLine)
	}
	return 0, nil
}

func (f *fakeServiceExecutor) Exec(ctx context.Context, _ *agent.Sandbox, cmd string, _, _ io.Writer) (int, error) {
	if f.execFn != nil {
		return f.execFn(ctx, cmd)
	}
	return 0, nil
}

func (f *fakeServiceExecutor) ReadFile(ctx context.Context, _ *agent.Sandbox, path string) ([]byte, error) {
	if f.readFileFn != nil {
		return f.readFileFn(ctx, path)
	}
	return nil, nil
}

type recordingStopExecutor struct {
	mu        sync.Mutex
	execCalls []string
}

func (r *recordingStopExecutor) ExecStream(ctx context.Context, _ *agent.Sandbox, _ string, _ func(line []byte), _ io.Writer) (int, error) {
	<-ctx.Done()
	return -1, ctx.Err()
}

func (r *recordingStopExecutor) Exec(_ context.Context, _ *agent.Sandbox, cmd string, _, _ io.Writer) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.execCalls = append(r.execCalls, cmd)
	return 0, nil
}

func (r *recordingStopExecutor) ReadFile(_ context.Context, _ *agent.Sandbox, _ string) ([]byte, error) {
	return nil, nil
}

func (r *recordingStopExecutor) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.execCalls...)
}

// TestNotifyService_NilSafe verifies the helper functions tolerate a nil
// observer — providers must work both when StartPreview is called from the
// manager (with an observer) and when it's called from a context that
// doesn't care about per-service updates.
func TestNotifyService_NilSafe(t *testing.T) {
	t.Parallel()
	require.NotPanics(t, func() { notifyServiceOutput(nil, "web", "booting") })
	require.NotPanics(t, func() { notifyServiceReady(nil, "web", 3000, 42) })
	require.NotPanics(t, func() { notifyServiceFailed(nil, "web", "boom", []string{"line"}) })
}

// TestNotifyService_InvokesObserver verifies the helpers forward arguments
// faithfully when the observer is non-nil.
func TestNotifyService_InvokesObserver(t *testing.T) {
	t.Parallel()
	obs := &recordingObserver{}
	notifyServiceOutput(obs, "web", "booting")
	notifyServiceReady(obs, "web", 3000, 42)
	notifyServiceFailed(obs, "server", "exited with code 126", []string{"hi", "bye"})

	output := obs.output()
	require.Len(t, output, 1)
	require.Equal(t, recordedOutput{name: "web", line: "booting"}, output[0])

	ready := obs.ready()
	require.Len(t, ready, 1)
	require.Equal(t, recordedReady{name: "web", port: 3000, pid: 42}, ready[0])

	failed := obs.failed()
	require.Len(t, failed, 1)
	require.Equal(t, "server", failed[0].name)
	require.Equal(t, "exited with code 126", failed[0].errMsg)
	require.Equal(t, []string{"hi", "bye"}, failed[0].tail)
}

func TestStartService_StreamsStartupOutputToObserver(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	exec := &fakeServiceExecutor{
		execFn: func(_ context.Context, _ string) (int, error) {
			return 1, nil
		},
		execStreamFn: func(ctx context.Context, _ string, onLine func([]byte)) (int, error) {
			onLine([]byte("running database migrations"))
			onLine([]byte("starting http server"))
			select {
			case <-release:
				return 0, nil
			case <-ctx.Done():
				return -1, ctx.Err()
			}
		},
	}
	d := NewDockerPreviewProvider(&mockDockerPreviewClient{}, exec, zerolog.Nop())
	obs := &recordingObserver{}

	state := &previewState{
		sandbox:  &agent.Sandbox{ID: "sb"},
		services: map[string]*serviceState{},
		cancelFn: func() {},
	}

	err := d.startService(
		context.Background(),
		state,
		"server",
		models.ServiceConfig{Command: []string{"go", "run", "."}, Port: 8080},
		nil,
		obs,
	)
	require.NoError(t, err, "startService should launch the service goroutine")

	require.Eventually(t, func() bool {
		return len(obs.output()) >= 2
	}, time.Second, 10*time.Millisecond, "observer should receive service output while the service is still starting")
	close(release)
	state.wg.Wait()

	require.Equal(t, []recordedOutput{
		{name: "server", line: "running database migrations"},
		{name: "server", line: "starting http server"},
	}, obs.output(), "observer should receive the exact startup output lines")
}

// TestStartService_FailureCapturesTailAndNotifies exercises the entire
// startService failure path: the goroutine streams output through onLine
// (which fills the ring buffer), then ExecStream returns a non-zero exit,
// and the deferred section copies the tail and fires the observer. This
// covers ~25 lines that previously had no test.
func TestStartService_FailureCapturesTailAndNotifies(t *testing.T) {
	t.Parallel()

	exec := &fakeServiceExecutor{
		execFn: func(_ context.Context, _ string) (int, error) {
			// lsof for PID detection: pretend nothing's listening.
			return 1, nil
		},
		execStreamFn: func(_ context.Context, _ string, onLine func([]byte)) (int, error) {
			onLine([]byte("starting up"))
			onLine([]byte("./bin/server: cannot execute"))
			return 126, nil
		},
	}
	d := NewDockerPreviewProvider(&mockDockerPreviewClient{}, exec, zerolog.Nop())
	obs := &recordingObserver{}

	state := &previewState{
		sandbox:  &agent.Sandbox{ID: "sb"},
		services: map[string]*serviceState{},
		cancelFn: func() {},
	}

	err := d.startService(
		context.Background(),
		state,
		"server",
		models.ServiceConfig{Command: []string{"sh", "preview-start.sh"}, Port: 8080},
		nil,
		obs,
	)
	require.NoError(t, err)
	state.wg.Wait()

	failed := obs.failed()
	require.Len(t, failed, 1, "observer should have been notified of the failure")
	require.Equal(t, "server", failed[0].name)
	require.Contains(t, failed[0].errMsg, "126")
	require.Equal(t, []string{"starting up", "./bin/server: cannot execute"}, failed[0].tail)
	require.Empty(t, obs.ready(), "should not see any Ready calls when the service exited non-zero")

	// Service status flipped to Failed in-memory so waitForReadiness can
	// fail-fast on it (covered by TestWaitForReadiness_FailsFastWhenServiceExited).
	d.mu.RLock()
	require.Equal(t, models.PreviewServiceStatusFailed, state.services["server"].status)
	d.mu.RUnlock()
}

// TestStartService_TailRingBufferBoundedAtServiceTailLines verifies that
// the per-service stdout/stderr ring buffer drops oldest lines after it
// fills, so a chatty service can't OOM the worker before it dies.
func TestStartService_TailRingBufferBoundedAtServiceTailLines(t *testing.T) {
	t.Parallel()

	totalLines := serviceTailLines + 50
	exec := &fakeServiceExecutor{
		execFn: func(_ context.Context, _ string) (int, error) { return 1, nil },
		execStreamFn: func(_ context.Context, _ string, onLine func([]byte)) (int, error) {
			for i := 0; i < totalLines; i++ {
				onLine([]byte(fmt.Sprintf("line-%d", i)))
			}
			return 1, nil
		},
	}
	d := NewDockerPreviewProvider(&mockDockerPreviewClient{}, exec, zerolog.Nop())
	obs := &recordingObserver{}
	state := &previewState{
		sandbox:  &agent.Sandbox{},
		services: map[string]*serviceState{},
		cancelFn: func() {},
	}

	err := d.startService(context.Background(), state, "web",
		models.ServiceConfig{Command: []string{"true"}, Port: 3000},
		nil, obs)
	require.NoError(t, err)
	state.wg.Wait()

	failed := obs.failed()
	require.Len(t, failed, 1)
	require.Len(t, failed[0].tail, serviceTailLines)
	// First retained line should be the (totalLines - serviceTailLines)th input.
	require.Equal(t, fmt.Sprintf("line-%d", totalLines-serviceTailLines), failed[0].tail[0])
	require.Equal(t, fmt.Sprintf("line-%d", totalLines-1), failed[0].tail[len(failed[0].tail)-1])
}

// TestFormatServiceExitError covers the user-visible error built from a
// service's non-zero exit. The bare exit number is opaque (especially the
// POSIX 127 "command not found"), so the formatted message has to:
//   - Decode 127 to a hint about $PATH / absolute paths in .143/config.json.
//   - Append the captured stdout/stderr tail so the user sees the real reason
//     (e.g. "/bin/sh: 1: npm: not found") in the API response, not just an
//     exit code.
func TestFormatServiceExitError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		exitCode int
		tail     []string
		want     []string // substrings we require to appear
		notWant  []string // substrings we require to be absent
	}{
		{
			name:     "code_127_includes_command_not_found_hint",
			exitCode: 127,
			tail:     []string{"/bin/sh: 1: npm: not found"},
			want:     []string{"127", "command not found", "$PATH", "npm: not found"},
		},
		{
			name:     "non_127_exit_omits_command_not_found_hint",
			exitCode: 1,
			tail:     []string{"crash boom"},
			want:     []string{"exited with code 1", "crash boom"},
			notWant:  []string{"command not found"},
		},
		{
			name:     "no_tail_keeps_message_terse",
			exitCode: 137,
			tail:     nil,
			want:     []string{"exited with code 137"},
			notWant:  []string{"last output"},
		},
		{
			name:     "tail_caps_to_last_three_lines",
			exitCode: 1,
			tail:     []string{"line-1", "line-2", "line-3", "line-4", "line-5"},
			want:     []string{"line-3", "line-4", "line-5"},
			notWant:  []string{"line-1", "line-2"},
		},
		{
			name:     "blank_tail_lines_filtered",
			exitCode: 1,
			tail:     []string{"", "  ", "real error"},
			want:     []string{"real error"},
			notWant:  []string{"last output:  "},
		},
		{
			// Trailing blanks must not degrade the surfacing error to a
			// bare "exited with code N" — services that pad readiness
			// output with blank-line separators (or end with a flushed
			// "\n\n") still need to expose their last real lines.
			name:     "trailing_blanks_look_back_for_real_content",
			exitCode: 1,
			tail:     []string{"line-A", "line-B", "real error", "", ""},
			want:     []string{"line-A", "line-B", "real error"},
			notWant:  []string{"last output: |"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := formatServiceExitError(tc.exitCode, tc.tail)
			for _, s := range tc.want {
				require.Contains(t, got, s, "want substring missing from %q", got)
			}
			for _, s := range tc.notWant {
				require.NotContains(t, got, s, "unwanted substring present in %q", got)
			}
		})
	}
}

// TestTruncatedTail_RuneCap guards the rune-based truncation: a single output
// line longer than maxRunes should be cut down with an ellipsis instead of
// flowing into the surfacing error message at full length, where it would
// crowd out the rest of the message in a constrained UI banner.
func TestTruncatedTail_RuneCap(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 500)
	got := truncatedTail([]string{long}, 3, 200)
	runes := []rune(got)
	require.LessOrEqual(t, len(runes), 201, "truncatedTail must respect maxRunes")
	require.Contains(t, got, "…", "truncated tail should end with an ellipsis")
}

// TestStartService_Code127IncludesCommandNotFoundHint is the integration-level
// regression guard: a service that exits 127 (the case that motivated this
// change) must surface a hint about $PATH and the captured stderr tail
// through the observer, so the user-visible launch error explains *why*
// instead of stopping at "exited with code 127".
func TestStartService_Code127IncludesCommandNotFoundHint(t *testing.T) {
	t.Parallel()

	exec := &fakeServiceExecutor{
		execFn: func(_ context.Context, _ string) (int, error) { return 1, nil },
		execStreamFn: func(_ context.Context, _ string, onLine func([]byte)) (int, error) {
			onLine([]byte("/bin/sh: 1: npm: not found"))
			return 127, nil
		},
	}
	d := NewDockerPreviewProvider(&mockDockerPreviewClient{}, exec, zerolog.Nop())
	obs := &recordingObserver{}
	state := &previewState{
		sandbox:  &agent.Sandbox{ID: "sb"},
		services: map[string]*serviceState{},
		cancelFn: func() {},
	}

	require.NoError(t, d.startService(
		context.Background(), state, "frontend",
		models.ServiceConfig{Command: []string{"npm", "run", "dev"}, Port: 3000},
		nil, obs,
	))
	state.wg.Wait()

	failed := obs.failed()
	require.Len(t, failed, 1)
	require.Contains(t, failed[0].errMsg, "127")
	require.Contains(t, failed[0].errMsg, "command not found")
	require.Contains(t, failed[0].errMsg, "npm: not found")
}

// TestWaitForReadiness_FailsFastWhenServiceStopped covers the second branch
// of checkExited: a service that exited cleanly (Stopped, not Failed) before
// becoming ready also short-circuits the loop.
func TestWaitForReadiness_FailsFastWhenServiceStopped(t *testing.T) {
	t.Parallel()
	d := NewDockerPreviewProvider(&mockDockerPreviewClient{}, &noopSandboxExecutor{}, zerolog.Nop())
	state := &previewState{
		sandbox:  &agent.Sandbox{},
		services: map[string]*serviceState{},
	}
	state.services["web"] = &serviceState{
		name:   "web",
		port:   3000,
		status: models.PreviewServiceStatusStopped,
	}
	err := d.waitForReadiness(context.Background(), state, "web", 3000, "/", 5*time.Second)
	require.Error(t, err)
	require.Contains(t, err.Error(), "stopped before becoming ready")
}

// TestStartPreview_ReadinessTimeoutSurfacesLiveTail verifies that a service
// that keeps running but never passes its readiness probe still exposes the
// current output tail. This is the dogfood-preview failure mode where the
// server may still be compiling or migrating when the readiness budget expires.
func TestStartPreview_ReadinessTimeoutSurfacesLiveTail(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, _ string, onLine func([]byte)) (int, error) {
			onLine([]byte("[143-preview] building binaries..."))
			onLine([]byte("go: downloading google.golang.org/genproto/googleapis/rpc"))
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, _ string) (int, error) {
			return 1, nil
		},
	}
	d := NewDockerPreviewProvider(&mockDockerPreviewClient{}, exec, zerolog.Nop())
	obs := &recordingObserver{}
	cfg := &models.PreviewConfig{
		Name:    "dogfood",
		Primary: "server",
		Services: map[string]models.ServiceConfig{
			"server": {
				Command: []string{"sh", ".143/preview-start.sh"},
				Port:    8080,
				Ready:   models.ReadinessProbe{HTTPPath: "/api/v1/health", TimeoutSeconds: 1},
			},
		},
	}

	_, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb"}, cfg, preview.StartPreviewOptions{}, obs)
	close(release)

	require.Error(t, err, "StartPreview should fail when readiness never passes")
	require.Contains(t, err.Error(), "readiness probe timed out", "error should explain readiness timeout")
	require.Contains(t, err.Error(), "[143-preview] building binaries...", "error should include live service output")
	require.Contains(t, err.Error(), "go: downloading", "error should include the most recent live service output")

	failed := obs.failed()
	require.Len(t, failed, 1, "observer should persist timeout diagnostics")
	require.Equal(t, "server", failed[0].name, "observer should identify the timed-out service")
	require.Contains(t, failed[0].errMsg, "readiness probe timed out", "observer error should explain readiness timeout")
	require.Equal(t, []string{
		"[143-preview] building binaries...",
		"go: downloading google.golang.org/genproto/googleapis/rpc",
	}, failed[0].tail, "observer should receive the live output tail")
}

// TestStartPreview_StandardMode_NotifiesObserverPerService runs StartPreview
// to completion in standard mode with two services, both of which become
// ready promptly, and asserts the observer received one OnServiceReady per
// service. This covers Phase 5 (startService) and the standard branch of
// Phase 6 (the readiness loop and notifyServiceReady call).
func TestStartPreview_StandardMode_NotifiesObserverPerService(t *testing.T) {
	t.Parallel()

	// Each service's exec stream blocks until the test releases it.
	release := make(chan struct{})
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, _ string, _ func([]byte)) (int, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			// curl readiness probes return 0 (ready); lsof PID detection
			// returns 1 (no listener). Distinguish by looking for "curl" in
			// the command.
			if strings.Contains(cmd, "curl") {
				return 0, nil
			}
			return 1, nil
		},
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer))
	obs := &recordingObserver{}

	cfg := &models.PreviewConfig{
		Name:    "test-app",
		Primary: "web",
		Services: map[string]models.ServiceConfig{
			"web":     {Command: []string{"npm", "run", "dev"}, Port: 3000, Ready: models.ReadinessProbe{HTTPPath: "/"}},
			"support": {Command: []string{"node", "worker.js"}, Port: 9000, Ready: models.ReadinessProbe{HTTPPath: "/"}},
		},
	}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb"}, cfg, preview.StartPreviewOptions{}, obs)
	require.NoError(t, err)
	require.NotNil(t, handle)
	require.Equal(t, 3000, handle.PrimaryPort)
	require.False(t, handle.PartiallyReady)

	ready := obs.ready()
	require.Len(t, ready, 2)
	names := []string{ready[0].name, ready[1].name}
	require.ElementsMatch(t, []string{"web", "support"}, names)

	// Cleanup.
	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle))
}

func TestStartPreview_StandardModeFailsFastWhenSiblingExits(t *testing.T) {
	t.Parallel()

	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			if strings.Contains(cmd, "crash-now") {
				return 17, nil
			}
			<-ctx.Done()
			return 0, ctx.Err()
		},
		execFn: func(_ context.Context, _ string) (int, error) { return 1, nil },
	}
	d := NewDockerPreviewProvider(&mockDockerPreviewClient{}, exec, zerolog.Nop())
	cfg := &models.PreviewConfig{
		Name:    "fail-fast",
		Primary: "slow",
		Services: map[string]models.ServiceConfig{
			"slow":  {Command: []string{"serve-forever"}, Port: 3000, Ready: models.ReadinessProbe{HTTPPath: "/", TimeoutSeconds: 10}},
			"crash": {Command: []string{"crash-now"}, Port: 3001, Ready: models.ReadinessProbe{HTTPPath: "/", TimeoutSeconds: 10}},
		},
	}

	started := time.Now()
	_, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb"}, cfg, preview.StartPreviewOptions{}, &recordingObserver{})
	require.Error(t, err, "StartPreview should fail when any service exits")
	require.Contains(t, err.Error(), "crash", "failure should identify the exited sibling")
	require.Less(t, time.Since(started), 3*time.Second, "an exited sibling should fail the launch before the slow service readiness timeout")
}

func TestWaitForServiceReadinessSet_ProgressiveFailureSuppressesBuildCacheBenefit(t *testing.T) {
	t.Parallel()

	cache := &fakeDependencyCache{}
	provider := &DockerPreviewProvider{
		dependencyCache: cache,
		executor:        &noopSandboxExecutor{},
		logger:          zerolog.Nop(),
	}
	cacheID := uuid.New()
	state := &previewState{
		sandbox: &agent.Sandbox{ID: "sb"},
		services: map[string]*serviceState{
			"support": {name: "support", port: 9000, status: models.PreviewServiceStatusFailed, err: "worker crashed"},
		},
		buildCacheRestoredHit: &preview.DependencyCacheHit{
			Entry: models.PreviewDependencyCache{ID: cacheID, CacheKey: "workdir", ProducerDurationMS: 100_000},
		},
	}
	cfg := &models.PreviewConfig{
		Primary: "web",
		Services: map[string]models.ServiceConfig{
			"support": {Port: 9000, Ready: models.ReadinessProbe{HTTPPath: "/"}},
		},
	}
	observer := &recordingObserver{}

	failure := provider.waitForServiceReadinessSet(context.Background(), context.Background(), state, cfg, []string{"support"}, observer, false, "progressive")
	require.NotNil(t, failure, "progressive monitoring should preserve a support-service failure for producer accounting")
	require.Equal(t, "support", failure.name, "progressive failure should identify the failed support service")
	provider.recordBuildCacheProducerBenefits(context.Background(), state, time.Second, failure == nil)

	cache.mu.Lock()
	benefits := append([]time.Duration(nil), cache.producerBenefits...)
	cache.mu.Unlock()
	require.Empty(t, benefits, "a failed progressive producer should not add a misleading build-cache benefit sample")
	require.Len(t, observer.failed(), 1, "progressive monitoring should still report the support-service failure")
}

func TestStartPreview_RunsPreviewInstallBeforeServices(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var mu sync.Mutex
	var streamCalls []string
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, onLine func([]byte)) (int, error) {
			mu.Lock()
			streamCalls = append(streamCalls, cmd)
			mu.Unlock()
			if strings.Contains(cmd, "'npm' 'ci'") {
				onLine([]byte("installed dependencies"))
				return 0, nil
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			if strings.HasPrefix(cmd, "test -e ") {
				return 0, nil
			}
			if strings.Contains(cmd, "curl") {
				return 0, nil
			}
			return 1, nil
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			switch {
			case path == "package-lock.json":
				return []byte(`{"lockfileVersion":3}`), nil
			case strings.Contains(path, ".143/cache/preview-install/"):
				return nil, os.ErrNotExist
			case path == "node_modules/.bin/next":
				return nil, os.ErrNotExist
			default:
				return nil, os.ErrNotExist
			}
		},
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer))
	cfg := previewInstallTestConfig()

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb"}, cfg, preview.StartPreviewOptions{}, &recordingObserver{})
	require.NoError(t, err, "StartPreview should succeed after preview.install completes")
	require.NotNil(t, handle, "StartPreview should return a handle")

	mu.Lock()
	calls := append([]string(nil), streamCalls...)
	mu.Unlock()
	require.Len(t, calls, 2, "preview.install and the service should each run once")
	require.Contains(t, calls[0], "'npm' 'ci'", "preview.install should run before any service command")
	require.Contains(t, calls[0], "rm -rf -- node_modules packages/*/node_modules", "preview.install should clean only declared clean paths")
	require.NotContains(t, calls[0], ".next", "preview.install cleanup should not remove undeclared paths")
	require.Contains(t, calls[1], "'npm' 'run' 'dev'", "service command should run after preview.install")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

func TestStartPreview_WritesRuntimeSecretFilesAfterPreviewInstall(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var mu sync.Mutex
	var events []string
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, onLine func([]byte)) (int, error) {
			mu.Lock()
			switch {
			case strings.Contains(cmd, "'npm' 'ci'"):
				events = append(events, "install")
				mu.Unlock()
				onLine([]byte("installed dependencies"))
				return 0, nil
			case strings.Contains(cmd, "'npm' 'run' 'dev'"):
				events = append(events, "service")
				mu.Unlock()
				select {
				case <-release:
				case <-ctx.Done():
				}
				return 0, nil
			default:
				events = append(events, "stream")
				mu.Unlock()
				return 0, nil
			}
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			mu.Lock()
			if strings.Contains(cmd, "__143_SECRET_FILE__") {
				events = append(events, "secret_file")
			}
			mu.Unlock()
			if strings.Contains(cmd, "curl") {
				return 0, nil
			}
			return 0, nil
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			switch {
			case path == "package-lock.json":
				return []byte(`{"lockfileVersion":3}`), nil
			case strings.Contains(path, ".143/cache/preview-install/"):
				return nil, os.ErrNotExist
			case path == "node_modules/.bin/next":
				return nil, os.ErrNotExist
			default:
				return nil, os.ErrNotExist
			}
		},
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer))
	cfg := previewInstallTestConfig()
	cfg.RuntimeSecretFiles = []models.PreviewRuntimeSecretFile{{
		Path:    "development.conf.json",
		Mode:    "0600",
		Content: []byte(`{"database_url":"postgres://"}`),
	}}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb"}, cfg, preview.StartPreviewOptions{}, &recordingObserver{})
	require.NoError(t, err, "StartPreview should succeed with runtime secret files")
	require.NotNil(t, handle, "StartPreview should return a handle")

	mu.Lock()
	got := append([]string(nil), events...)
	mu.Unlock()
	require.Equal(t, []string{"install", "secret_file", "service"}, got, "runtime secret files should be written after install and before services")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

func TestStartPreview_SkipsPreviewInstallWhenMarkerAndVerifyPathsExist(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var mu sync.Mutex
	var streamCalls []string
	var readPaths []string
	var execCalls []string
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			mu.Lock()
			streamCalls = append(streamCalls, cmd)
			mu.Unlock()
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			mu.Lock()
			execCalls = append(execCalls, cmd)
			mu.Unlock()
			if strings.HasPrefix(cmd, "test -e ") {
				return 0, nil
			}
			if strings.Contains(cmd, "curl") {
				return 0, nil
			}
			return 1, nil
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			mu.Lock()
			readPaths = append(readPaths, path)
			mu.Unlock()
			switch {
			case path == "package-lock.json":
				return []byte(`{"lockfileVersion":3}`), nil
			case strings.Contains(path, ".143/cache/preview-install/"):
				return []byte("ok\n"), nil
			case path == "node_modules/.bin/next":
				return []byte("binary"), nil
			default:
				return nil, os.ErrNotExist
			}
		},
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer))
	cfg := previewInstallTestConfig()

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb"}, cfg, preview.StartPreviewOptions{}, &recordingObserver{})
	require.NoError(t, err, "StartPreview should succeed when preview.install cache is valid")
	require.NotNil(t, handle, "StartPreview should return a handle")

	mu.Lock()
	calls := append([]string(nil), streamCalls...)
	paths := append([]string(nil), readPaths...)
	execs := append([]string(nil), execCalls...)
	mu.Unlock()
	require.Len(t, calls, 1, "valid install marker and verify path should skip preview.install command")
	require.NotContains(t, calls[0], "'npm' 'ci'", "service command should not include skipped install command")
	require.Contains(t, calls[0], "'npm' 'run' 'dev'", "service command should still start")
	require.Contains(t, paths, "package-lock.json", "install cache key should read declared lockfile")
	require.Contains(t, strings.Join(execs, "\n"), "test -e 'node_modules/.bin/next'", "install skip should verify declared verify path")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

func TestStartPreview_PreviewInstallFailureStopsBeforeServices(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var streamCalls []string
	exec := &fakeServiceExecutor{
		execStreamFn: func(_ context.Context, cmd string, onLine func([]byte)) (int, error) {
			mu.Lock()
			streamCalls = append(streamCalls, cmd)
			mu.Unlock()
			if strings.Contains(cmd, "'npm' 'ci'") {
				onLine([]byte("npm warn tar TAR_ENTRY_ERROR ENOENT"))
				onLine([]byte("npm error enoent Could not read package-lock.json"))
				return 1, nil
			}
			return 0, nil
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			if path == "package-lock.json" {
				return []byte(`{"lockfileVersion":3}`), nil
			}
			return nil, os.ErrNotExist
		},
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer))
	obs := &recordingObserver{}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb"}, previewInstallTestConfig(), preview.StartPreviewOptions{}, obs)
	require.Nil(t, handle, "StartPreview should not return a handle when preview.install fails")
	require.Error(t, err, "StartPreview should fail when preview.install exits non-zero")
	require.ErrorIs(t, err, preview.ErrInstallFailed, "StartPreview should classify install failures with ErrInstallFailed")

	mu.Lock()
	calls := append([]string(nil), streamCalls...)
	mu.Unlock()
	require.Len(t, calls, 1, "service command should not run after preview.install failure")
	require.Contains(t, calls[0], "'npm' 'ci'", "the only stream command should be preview.install")
	failures := obs.installFailed()
	require.Len(t, failures, 1, "observer should receive the install failure")
	require.Contains(t, failures[0].errMsg, "exited with code 1", "install failure should include the exit code")
	require.Equal(t, []string{
		"npm warn tar TAR_ENTRY_ERROR ENOENT",
		"npm error enoent Could not read package-lock.json",
	}, failures[0].tail, "observer should receive the install output tail")
}

func TestSoftRestartPreview_CancelsReplacementServicesOnReadinessFailure(t *testing.T) {
	t.Parallel()

	serviceStarted := make(chan struct{})
	serviceCanceled := make(chan struct{})
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, _ string, _ func([]byte)) (int, error) {
			close(serviceStarted)
			<-ctx.Done()
			close(serviceCanceled)
			return -1, ctx.Err()
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			if strings.Contains(cmd, "curl") || strings.Contains(cmd, "lsof") {
				return 1, nil
			}
			return 0, nil
		},
	}
	d := NewDockerPreviewProvider(&mockDockerPreviewClient{}, exec, zerolog.Nop())
	handle := "preview-soft-restart-fail"
	d.previews[handle] = &previewState{
		handle:  handle,
		sandbox: &agent.Sandbox{ID: "sb"},
		config: &models.PreviewConfig{
			Primary: "web",
			Services: map[string]models.ServiceConfig{
				"web": {
					Command: []string{"npm", "run", "dev"},
					Port:    3000,
					Ready:   models.ReadinessProbe{HTTPPath: "/", TimeoutSeconds: 1},
				},
			},
		},
		services: map[string]*serviceState{},
		infra:    map[string]*preview.InfraHandle{},
		cancelFn: func() {},
	}

	got, err := d.SoftRestartPreview(context.Background(), handle, &recordingObserver{})
	require.Nil(t, got, "soft restart should not return a handle when readiness fails")
	require.Error(t, err, "soft restart should fail when the replacement service never becomes ready")
	require.ErrorIs(t, err, preview.ErrServiceNotReady, "soft restart should preserve readiness failure classification")

	select {
	case <-serviceStarted:
	case <-time.After(2 * time.Second):
		require.Fail(t, "replacement service should have started before readiness failure")
	}
	select {
	case <-serviceCanceled:
	case <-time.After(2 * time.Second):
		require.Fail(t, "failed soft restart should cancel replacement service context")
	}
}

func TestStartPreview_ValidRetainedInstallSkipsRemoteCacheRestore(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var mu sync.Mutex
	var streamCalls []string
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			mu.Lock()
			streamCalls = append(streamCalls, cmd)
			mu.Unlock()
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, _ string) (int, error) {
			return 0, nil
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			switch path {
			case "package-lock.json":
				return []byte(`{"lockfileVersion":3}`), nil
			default:
				return []byte("ok"), nil
			}
		},
	}
	cache := &fakeDependencyCache{findHit: &preview.DependencyCacheHit{}}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))
	obs := &recordingObserver{}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID:           uuid.New(),
		RepositoryID:    uuid.New(),
		SessionID:       uuid.New(),
		RetainedSandbox: true,
	}, obs)
	require.NoError(t, err, "StartPreview should reuse an already valid retained install")
	require.NotNil(t, handle, "StartPreview should return a handle")

	// The readiness-critical path performs no lookup at all. A single existence
	// probe runs behind readiness so an evicted entry can still be healed; it
	// finds this entry present and archives nothing.
	require.Eventually(t, func() bool {
		finds, _, _, _ := cache.counts()
		return finds == 1
	}, 5*time.Second, 10*time.Millisecond, "the deferred repopulation probe should look the key up exactly once")
	finds, restores, saves, _ := cache.counts()
	require.Equal(t, 1, finds, "a valid retained install should only look the key up behind readiness")
	require.Equal(t, 0, restores, "a valid retained install should avoid archive extraction")
	require.Equal(t, 0, saves, "an entry that already exists must not be re-archived")
	restoresObserved := obs.dependencyCacheRestores()
	require.Len(t, restoresObserved, 1, "observer should receive one restore event")
	require.Equal(t, "skipped_install_valid", restoresObserved[0].status, "observer should explain that the retained install made restore unnecessary")
	savesObserved := obs.dependencyCacheSaves()
	require.Empty(t, savesObserved, "no remote restore means there is no cache save lifecycle to report")

	mu.Lock()
	calls := append([]string(nil), streamCalls...)
	mu.Unlock()
	require.Len(t, calls, 1, "valid marker after restore should skip preview.install and only start service")
	require.NotContains(t, calls[0], "'npm' 'ci'", "preview.install should be skipped when retained outputs already satisfy marker validation")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

// TestStartPreview_WorkdirSnapshotStillRestoresHomeCache guards the boundary
// between startup snapshots and retained sandboxes. A startup snapshot carries
// the install marker and dependency outputs from WorkDir, but it does not carry
// HomeDir. The valid marker may skip preview.install and the dependency-output
// restore, but it must not suppress a package-manager cache restore needed by a
// subsequent service build.
func TestStartPreview_WorkdirSnapshotStillRestoresHomeCache(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	exec := previewInstallValidMarkerExecutor(nil)
	exec.execStreamFn = func(ctx context.Context, _ string, _ func([]byte)) (int, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return 0, nil
	}
	packageManagerID := uuid.New()
	obs := &recordingObserver{}
	lookupAfterReady := make(chan bool, 1)
	cache := &fakeDependencyCache{pmFindHit: &preview.DependencyCacheHit{Entry: models.PreviewDependencyCache{
		ID: packageManagerID, CacheKind: models.PreviewCacheKindPackageManager,
	}}, findHook: func(kind models.PreviewCacheKind) {
		if kind == models.PreviewCacheKindInstallOutput {
			lookupAfterReady <- len(obs.ready()) > 0
		}
	}}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "snapshot", WorkDir: "/workspace/repo", HomeDir: "/home/codex"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, obs)
	require.NoError(t, err, "snapshot-backed preview should start from valid WorkDir install outputs")
	require.NotNil(t, handle, "snapshot-backed preview should return a handle")

	finds, restores, _, roots, _ := cache.pathCounts()
	require.Equal(t, 1, finds[models.PreviewCacheKindPackageManager], "fresh snapshot sandbox should look up the HomeDir package-manager cache")
	require.Equal(t, 1, restores[models.PreviewCacheKindPackageManager], "fresh snapshot sandbox should restore the HomeDir package-manager cache")
	require.Contains(t, roots, models.PreviewCacheRootHomeDir, "package-manager archive should extract into HomeDir")
	// The deferred probe may already have run when StartPreview returns. Check
	// its ordering against readiness rather than assuming a goroutine schedule.
	select {
	case afterReady := <-lookupAfterReady:
		require.True(t, afterReady, "dependency-output lookup must happen only after the service reports ready")
	case <-time.After(5 * time.Second):
		t.Fatal("deferred dependency-output probe did not run after readiness")
	}
	require.Zero(t, restores[models.PreviewCacheKindInstallOutput], "valid WorkDir outputs must not be replaced by a remote dependency archive")
	dependencyRestores := obs.dependencyCacheRestores()
	require.Len(t, dependencyRestores, 1, "dependency restore lifecycle should report one result")
	require.Equal(t, "skipped_install_valid", dependencyRestores[0].status, "valid snapshot outputs should explain why dependency extraction was skipped")
	packageManagerRestores := obs.packageManagerCacheRestores()
	require.Len(t, packageManagerRestores, 1, "HomeDir restore lifecycle should report one result")
	require.Equal(t, "restored", packageManagerRestores[0].status, "HomeDir package-manager cache should be restored")

	releaseOnce.Do(func() { close(release) })
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "snapshot-backed preview should stop cleanly")
}

func TestStartPreview_DependencyCacheRestoreSkippedWhenInstallMarkerMissing(t *testing.T) {
	t.Parallel()

	// Without declared verify_paths there is no contract proving a restored
	// tree reproduces install output, so a missing marker still skips the
	// lookup entirely.
	release := make(chan struct{})
	var mu sync.Mutex
	var streamCalls []string
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			mu.Lock()
			streamCalls = append(streamCalls, cmd)
			mu.Unlock()
			if strings.Contains(cmd, "'npm' 'ci'") {
				return 0, nil
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			if strings.Contains(cmd, "curl") {
				return 0, nil
			}
			return 1, nil
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			switch {
			case path == "package-lock.json":
				return []byte(`{"lockfileVersion":3}`), nil
			case strings.Contains(path, ".143/cache/preview-install/"):
				return nil, os.ErrNotExist
			default:
				return nil, os.ErrNotExist
			}
		},
	}
	cache := &fakeDependencyCache{findHit: &preview.DependencyCacheHit{Entry: models.PreviewDependencyCache{SizeBytes: 123}}}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))
	obs := &recordingObserver{}

	cfg := previewInstallTestConfig()
	cfg.Install.VerifyPaths = nil
	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo"}, cfg, preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, obs)
	require.NoError(t, err, "StartPreview should run install when the marker is absent")
	require.NotNil(t, handle, "StartPreview should return a handle")

	finds, restores, _, _ := cache.counts()
	require.Equal(t, 0, finds, "missing install marker without verify_paths should skip dependency cache lookup")
	require.Equal(t, 0, restores, "missing install marker without verify_paths should not restore dependency blobs that install will clean")
	restoresObserved := obs.dependencyCacheRestores()
	require.Len(t, restoresObserved, 1, "observer should receive one cache restore event")
	require.Equal(t, "skipped_marker_missing", restoresObserved[0].status, "observer should explain why restore was skipped")

	mu.Lock()
	calls := append([]string(nil), streamCalls...)
	mu.Unlock()
	require.Len(t, calls, 2, "missing marker should run install before starting service")
	require.Contains(t, calls[0], "'npm' 'ci'", "preview.install should run on first cold start")
	require.Contains(t, calls[1], "'npm' 'run' 'dev'", "service should start after install")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

func TestStartPreview_ColdStartRestoreSatisfiesVerifyPaths(t *testing.T) {
	t.Parallel()

	// Marker missing + verify_paths declared: a successful restore whose
	// verify paths all exist writes the install marker and skips install.
	release := make(chan struct{})
	var mu sync.Mutex
	var streamCalls []string
	markerWritten := false
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			mu.Lock()
			streamCalls = append(streamCalls, cmd)
			mu.Unlock()
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			if strings.Contains(cmd, ".143/cache/preview-install/") && strings.Contains(cmd, "printf") {
				mu.Lock()
				markerWritten = true
				mu.Unlock()
			}
			return 0, nil // curl, test -e, and marker writes all succeed
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			switch {
			case path == "package-lock.json":
				return []byte(`{"lockfileVersion":3}`), nil
			case strings.Contains(path, ".143/cache/preview-install/"):
				mu.Lock()
				written := markerWritten
				mu.Unlock()
				if written {
					return []byte("ok\n"), nil
				}
				return nil, os.ErrNotExist
			default:
				return nil, os.ErrNotExist
			}
		},
	}
	dependencyID := uuid.New()
	packageManagerID := uuid.New()
	cache := &fakeDependencyCache{
		findHit: &preview.DependencyCacheHit{Entry: models.PreviewDependencyCache{
			ID: dependencyID, SizeBytes: 123, ProducerDurationMS: 100_000,
		}},
		pmFindHit: &preview.DependencyCacheHit{Entry: models.PreviewDependencyCache{
			ID: packageManagerID, CacheKind: models.PreviewCacheKindPackageManager, ProducerDurationMS: 100_000,
		}},
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))
	obs := &recordingObserver{}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, obs)
	require.NoError(t, err, "StartPreview should succeed when restore satisfies verify_paths")
	require.NotNil(t, handle, "StartPreview should return a handle")

	finds, restores, saves, _ := cache.counts()
	require.Equal(t, 1, finds, "cold start with verify_paths should look up the dependency cache")
	require.Equal(t, 1, restores, "cold start with verify_paths should restore the dependency cache hit")
	require.Equal(t, 0, saves, "a blob restored this launch must not be re-archived under the same key")
	restoresObserved := obs.dependencyCacheRestores()
	require.Len(t, restoresObserved, 1, "observer should receive one cache restore event")
	require.Equal(t, "restored_satisfied_install", restoresObserved[0].status, "observer should record that the restore satisfied the install contract")
	savesObserved := obs.dependencyCacheSaves()
	require.Len(t, savesObserved, 1, "observer should receive one save event")
	require.Equal(t, "skipped_fresh_restore", savesObserved[0].status, "observer should explain why the save was skipped")
	cache.mu.Lock()
	benefits := append([]time.Duration(nil), cache.producerBenefits...)
	benefitIDs := append([]uuid.UUID(nil), cache.producerBenefitIDs...)
	cache.mu.Unlock()
	require.Equal(t, []uuid.UUID{dependencyID, packageManagerID}, benefitIDs, "only the dependency restore should receive causal credit for satisfying install outputs")
	require.Equal(t, []time.Duration{100 * time.Second, 0}, benefits, "package-manager restore should record zero benefit when no install command ran")

	mu.Lock()
	calls := append([]string(nil), streamCalls...)
	mu.Unlock()
	require.Len(t, calls, 1, "a satisfied restore should skip preview.install and only start the service")
	require.NotContains(t, calls[0], "'npm' 'ci'", "preview.install should not run after a satisfied restore")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

func TestStartPreview_PackageManagerCacheRestoresWhenInstallMarkerMissing(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var mu sync.Mutex
	var streamCalls []string
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			mu.Lock()
			streamCalls = append(streamCalls, cmd)
			mu.Unlock()
			if strings.Contains(cmd, "'npm' 'ci'") {
				return 0, nil
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			if strings.Contains(cmd, "curl") {
				return 0, nil
			}
			return 1, nil
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			switch {
			case path == "package-lock.json":
				return []byte(`{"lockfileVersion":3}`), nil
			case strings.Contains(path, ".143/cache/preview-install/"):
				return nil, os.ErrNotExist
			default:
				return nil, os.ErrNotExist
			}
		},
	}
	cache := &fakeDependencyCache{
		pmFindHit: &preview.DependencyCacheHit{Entry: models.PreviewDependencyCache{
			CacheKind: models.PreviewCacheKindPackageManager,
			SizeBytes: 99,
		}},
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))
	obs := &recordingObserver{}

	// VerifyPaths nil keeps this focused on package-manager behavior: with
	// declared verify_paths a missing marker now attempts the install-output
	// restore too (covered by ColdStartRestoreSatisfiesVerifyPaths).
	cfg := previewInstallTestConfig()
	cfg.Install.VerifyPaths = nil
	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo", HomeDir: "/home/codex"}, cfg, preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, obs)
	require.NoError(t, err, "StartPreview should continue after package-manager cache restore with a missing marker")
	require.NotNil(t, handle, "StartPreview should return a handle")

	finds, restores, _, roots, _ := cache.pathCounts()
	require.Equal(t, 1, finds[models.PreviewCacheKindPackageManager], "package-manager cache should be looked up even when marker is absent")
	require.Equal(t, 1, restores[models.PreviewCacheKindPackageManager], "package-manager cache should restore before install")
	require.Contains(t, roots, models.PreviewCacheRootHomeDir, "package-manager cache should restore relative to HomeDir")
	require.Equal(t, 0, finds[models.PreviewCacheKindInstallOutput], "missing marker without verify_paths should still skip install output lookup")
	restoresObserved := obs.packageManagerCacheRestores()
	require.Len(t, restoresObserved, 1, "observer should receive one package-manager restore event")
	require.Equal(t, "restored", restoresObserved[0].status, "observer should report package-manager restored")
	require.Eventually(t, func() bool {
		_, _, _, _, specs := cache.pathCounts()
		for _, spec := range specs {
			if spec.Kind == models.PreviewCacheKindPackageManager {
				return spec.Metadata.ProducerDurationMS == 0
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond, "a package-manager blob updated after a restore should keep its cold baseline unknown")

	mu.Lock()
	calls := append([]string(nil), streamCalls...)
	mu.Unlock()
	require.Len(t, calls, 2, "missing marker should run install before starting service")
	require.Contains(t, calls[0], "'npm' 'ci'", "preview.install should run after package-manager restore")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

func TestStartPreview_ColdStartRestoreIgnoresPlatformCacheVerifyPaths(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var mu sync.Mutex
	var streamCalls []string
	markerWritten := false
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			mu.Lock()
			streamCalls = append(streamCalls, cmd)
			mu.Unlock()
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			if strings.Contains(cmd, ".143/cache/preview-install/") && strings.Contains(cmd, "printf") {
				mu.Lock()
				markerWritten = true
				mu.Unlock()
				return 0, nil
			}
			if strings.Contains(cmd, "test -e '.143/cache/bin/webserver'") {
				return 1, nil
			}
			return 0, nil // curl and node_modules verify checks succeed
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			switch {
			case path == "package-lock.json":
				return []byte(`{"lockfileVersion":3}`), nil
			case strings.Contains(path, ".143/cache/preview-install/"):
				mu.Lock()
				written := markerWritten
				mu.Unlock()
				if written {
					return []byte("ok\n"), nil
				}
				return nil, os.ErrNotExist
			default:
				return nil, os.ErrNotExist
			}
		},
	}
	cache := &fakeDependencyCache{findHit: &preview.DependencyCacheHit{Entry: models.PreviewDependencyCache{SizeBytes: 123}}}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))
	obs := &recordingObserver{}
	cfg := previewInstallTestConfig()
	cfg.Install.VerifyPaths = []string{"node_modules/.bin/next", ".143/cache/bin/webserver"}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo"}, cfg, preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, obs)
	require.NoError(t, err, "StartPreview should succeed when restore satisfies cache-restorable verify_paths")
	require.NotNil(t, handle, "StartPreview should return a handle")

	mu.Lock()
	calls := append([]string(nil), streamCalls...)
	wroteMarker := markerWritten
	mu.Unlock()
	require.True(t, wroteMarker, "restore should write the install marker after cache-restorable verify paths are satisfied")
	require.Len(t, calls, 1, "preview.install should be skipped even when an ignored platform verify path is missing")
	require.Contains(t, calls[0], "'npm' 'run' 'dev'", "service should start after dependency restore satisfies install")
	restoresObserved := obs.dependencyCacheRestores()
	require.Len(t, restoresObserved, 1, "observer should receive one cache restore event")
	require.Equal(t, "restored_satisfied_install", restoresObserved[0].status, "observer should record that the restore satisfied the install contract")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

func TestStartPreview_PackageManagerCacheRestoreFailureContinuesCold(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var mu sync.Mutex
	var streamCalls []string
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			mu.Lock()
			streamCalls = append(streamCalls, cmd)
			mu.Unlock()
			if strings.Contains(cmd, "'npm' 'ci'") {
				return 0, nil
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			if strings.Contains(cmd, "curl") {
				return 0, nil
			}
			return 1, nil
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			if path == "package-lock.json" {
				return []byte(`{"lockfileVersion":3}`), nil
			}
			return nil, os.ErrNotExist
		},
	}
	cache := &fakeDependencyCache{
		pmFindHit: &preview.DependencyCacheHit{Entry: models.PreviewDependencyCache{
			CacheKind: models.PreviewCacheKindPackageManager,
			SizeBytes: 99,
		}},
		pmRestoreErr: fmt.Errorf("restore exploded"),
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))
	obs := &recordingObserver{}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo", HomeDir: "/home/codex"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, obs)

	require.NoError(t, err, "StartPreview should continue cold after package-manager cache restore failure")
	require.NotNil(t, handle, "StartPreview should return a handle")
	mu.Lock()
	calls := strings.Join(streamCalls, "\n")
	mu.Unlock()
	require.Contains(t, calls, "'npm' 'ci'", "preview.install should run after package-manager cache restore failure")
	restoresObserved := obs.packageManagerCacheRestores()
	require.NotEmpty(t, restoresObserved, "observer should record package-manager restore status")
	require.Equal(t, "restore_failed", restoresObserved[len(restoresObserved)-1].status, "observer should report package-manager restore failure")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

func TestStartPreview_PackageManagerCacheDisabledSkipsLookup(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			if strings.Contains(cmd, "'npm' 'ci'") {
				return 0, nil
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			if strings.Contains(cmd, "curl") {
				return 0, nil
			}
			return 1, nil
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			if path == "package-lock.json" {
				return []byte(`{"lockfileVersion":3}`), nil
			}
			return nil, os.ErrNotExist
		},
	}
	cache := &fakeDependencyCache{}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache), WithPackageManagerCacheEnabled(false))
	obs := &recordingObserver{}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo", HomeDir: "/home/codex"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, obs)

	require.NoError(t, err, "StartPreview should run with package-manager cache disabled")
	require.NotNil(t, handle, "StartPreview should return a handle")
	finds, _, _, _, _ := cache.pathCounts()
	require.Equal(t, 0, finds[models.PreviewCacheKindPackageManager], "disabled package-manager cache should not perform a lookup")
	restoresObserved := obs.packageManagerCacheRestores()
	require.NotEmpty(t, restoresObserved, "observer should record disabled package-manager status")
	require.Equal(t, "disabled", restoresObserved[0].status, "observer should report package-manager cache disabled")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

func TestStartPreview_InstallPhaseTimingBreakdown(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			if strings.Contains(cmd, "'npm' 'ci'") {
				return 0, nil
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			if strings.Contains(cmd, "curl") {
				return 0, nil
			}
			return 1, nil
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			switch {
			case path == "package-lock.json":
				return []byte(`{"lockfileVersion":3}`), nil
			case strings.Contains(path, ".143/cache/preview-install/"):
				return nil, os.ErrNotExist
			default:
				return nil, os.ErrNotExist
			}
		},
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer))
	obs := &recordingObserver{}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID: uuid.New(),
	}, obs)
	require.NoError(t, err, "StartPreview should succeed")
	require.NotNil(t, handle, "StartPreview should return a handle")

	started := obs.phasesStarted()
	ended := obs.phasesEnded()
	require.Subset(t, started, []string{"install_marker_check", "install_command"}, "install timing should break out marker check and command execution")
	require.Subset(t, ended, []string{"install_marker_check", "install_command"}, "install timing should close marker check and command execution phases")
	require.Contains(t, started, "install_build", "existing aggregate install phase should remain for compatibility")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

func TestStartPreview_InstallOutputStreamsToObserver(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, onLine func([]byte)) (int, error) {
			if strings.Contains(cmd, "'npm' 'ci'") {
				onLine([]byte("installing dependencies"))
				onLine([]byte("building preview webserver"))
				return 0, nil
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			if strings.Contains(cmd, "curl") {
				return 0, nil
			}
			return 1, nil
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			switch {
			case path == "package-lock.json":
				return []byte(`{"lockfileVersion":3}`), nil
			case strings.Contains(path, ".143/cache/preview-install/"):
				return nil, os.ErrNotExist
			default:
				return nil, os.ErrNotExist
			}
		},
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer))
	obs := &recordingObserver{}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID: uuid.New(),
	}, obs)
	require.NoError(t, err, "StartPreview should succeed")
	require.NotNil(t, handle, "StartPreview should return a handle")

	output := obs.installOutput()
	require.Equal(t, []recordedInstallOutput{
		{line: "installing dependencies"},
		{line: "building preview webserver"},
	}, output, "successful preview.install output should stream to the observer")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

func TestStartPreview_ValidInstallAvoidsMutatingDependencyRestoreFailure(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var mu sync.Mutex
	var streamCalls []string
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			mu.Lock()
			streamCalls = append(streamCalls, cmd)
			mu.Unlock()
			if strings.Contains(cmd, "'npm' 'ci'") {
				return 0, nil
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			if strings.HasPrefix(cmd, "test -e ") {
				return 0, nil
			}
			if strings.Contains(cmd, "curl") {
				return 0, nil
			}
			return 1, nil
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			switch {
			case path == "package-lock.json":
				return []byte(`{"lockfileVersion":3}`), nil
			case strings.Contains(path, ".143/cache/preview-install/"):
				return []byte("ok\n"), nil
			case path == "node_modules/.bin/next":
				return []byte("binary"), nil
			default:
				return nil, os.ErrNotExist
			}
		},
	}
	cache := &fakeDependencyCache{
		findHit:    &preview.DependencyCacheHit{Entry: models.PreviewDependencyCache{SizeBytes: 123}},
		restoreErr: fmt.Errorf("restore mutated dependency paths before failing"),
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))
	obs := &recordingObserver{}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, obs)
	require.NoError(t, err, "StartPreview should reuse valid retained outputs without attempting a remote restore")
	require.NotNil(t, handle, "StartPreview should return a handle")

	mu.Lock()
	calls := append([]string(nil), streamCalls...)
	mu.Unlock()
	require.Len(t, calls, 1, "valid retained outputs should skip both restore and preview.install")
	require.Contains(t, calls[0], "'npm' 'run' 'dev'", "service should start directly from retained install outputs")
	restoresObserved := obs.dependencyCacheRestores()
	require.Len(t, restoresObserved, 1, "observer should receive one restore event")
	require.Equal(t, "skipped_install_valid", restoresObserved[0].status, "observer should report why the risky restore was not attempted")
	// The deferred repopulation probe may look the key up behind readiness, but
	// it must never reach the mutating restore that this test is about.
	require.Never(t, func() bool {
		_, restores, _, _ := cache.counts()
		return restores > 0
	}, 250*time.Millisecond, 10*time.Millisecond, "valid retained outputs should never trigger dependency-cache extraction")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

func TestStartPreview_DependencyCacheMissRunsInstallAndSaves(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var mu sync.Mutex
	var streamCalls []string
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			mu.Lock()
			streamCalls = append(streamCalls, cmd)
			mu.Unlock()
			if strings.Contains(cmd, "'npm' 'ci'") {
				return 0, nil
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, _ string) (int, error) {
			return 0, nil
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			if path == "package-lock.json" {
				return []byte(`{"lockfileVersion":3}`), nil
			}
			return nil, os.ErrNotExist
		},
	}
	cache := &fakeDependencyCache{}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))
	obs := &recordingObserver{}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, obs)
	require.NoError(t, err, "StartPreview should run install after dependency cache miss")
	require.NotNil(t, handle, "StartPreview should return a handle")

	require.Eventually(t, func() bool {
		_, _, saves, paths := cache.counts()
		return saves == 1 && len(paths) > 0
	}, 2*time.Second, 10*time.Millisecond, "dependency cache should save asynchronously after install")
	_, restores, saves, paths := cache.counts()
	require.Equal(t, 0, restores, "dependency cache miss should not restore")
	require.Equal(t, 1, saves, "dependency cache miss should save after successful install")
	require.Contains(t, paths, "node_modules", "dependency cache save should include effective clean paths")

	mu.Lock()
	calls := strings.Join(streamCalls, "\n")
	mu.Unlock()
	require.Contains(t, calls, "'npm' 'ci'", "preview.install should run on dependency cache miss")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

func TestStartPreview_DefersCacheSavesUntilAfterReadiness(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	serviceStarted := make(chan struct{})
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			if strings.Contains(cmd, "'npm' 'ci'") {
				return 0, nil
			}
			close(serviceStarted)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, _ string) (int, error) {
			return 0, nil
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			if path == "package-lock.json" {
				return []byte(`{"lockfileVersion":3}`), nil
			}
			return nil, os.ErrNotExist
		},
	}
	cache := &fakeDependencyCache{saveStarted: make(chan models.PreviewCacheKind, 2)}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))

	done := make(chan *preview.PreviewHandle, 1)
	errs := make(chan error, 1)
	go func() {
		handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo", HomeDir: "/home/codex"}, previewInstallTestConfig(), preview.StartPreviewOptions{
			OrgID:        uuid.New(),
			RepositoryID: uuid.New(),
			SessionID:    uuid.New(),
		}, &recordingObserver{})
		if err != nil {
			errs <- err
			return
		}
		done <- handle
	}()

	require.Eventually(t, func() bool {
		select {
		case <-serviceStarted:
			return true
		default:
			return false
		}
	}, 2*time.Second, 10*time.Millisecond, "service should start before readiness can complete")

	select {
	case kind := <-cache.saveStarted:
		require.Failf(t, "cache save started before readiness", "cache kind %s started before StartPreview returned", kind)
	default:
	}

	var handle *preview.PreviewHandle
	select {
	case err := <-errs:
		require.NoError(t, err, "StartPreview should not fail")
	case handle = <-done:
	case <-time.After(2 * time.Second):
		require.Fail(t, "StartPreview should return after readiness")
	}
	require.NotNil(t, handle, "StartPreview should return a handle")

	require.Eventually(t, func() bool {
		_, _, saves, _, _ := cache.pathCounts()
		return saves[models.PreviewCacheKindInstallOutput] == 1 &&
			saves[models.PreviewCacheKindPackageManager] == 1
	}, 2*time.Second, 10*time.Millisecond, "cache saves should start after readiness")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

func TestStartPreview_PackageManagerAndDependencyCacheSavesAreIndependent(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			if strings.Contains(cmd, "'npm' 'ci'") {
				return 0, nil
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			if strings.Contains(cmd, "curl") {
				return 0, nil
			}
			return 1, nil
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			if path == "package-lock.json" {
				return []byte(`{"lockfileVersion":3}`), nil
			}
			return nil, os.ErrNotExist
		},
	}
	cache := &fakeDependencyCache{saveErr: fmt.Errorf("dependency output save failed")}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))
	obs := &recordingObserver{}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo", HomeDir: "/home/codex"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, obs)
	require.NoError(t, err, "StartPreview should continue even when dependency cache save fails asynchronously")
	require.NotNil(t, handle, "StartPreview should return a handle")

	require.Eventually(t, func() bool {
		_, _, saves, _, _ := cache.pathCounts()
		return saves[models.PreviewCacheKindInstallOutput] == 1 &&
			saves[models.PreviewCacheKindPackageManager] == 1
	}, 2*time.Second, 10*time.Millisecond, "both cache kinds should attempt independent saves after install")

	_, _, saves, _, specs := cache.pathCounts()
	require.Equal(t, 1, saves[models.PreviewCacheKindInstallOutput], "dependency output save should run once")
	require.Equal(t, 1, saves[models.PreviewCacheKindPackageManager], "package-manager cache save should run once")
	var packageManagerSpec *preview.PreviewPathCacheSaveSpec
	for i := range specs {
		if specs[i].Kind == models.PreviewCacheKindPackageManager {
			packageManagerSpec = &specs[i]
			break
		}
	}
	require.NotNil(t, packageManagerSpec, "package-manager save spec should be recorded")
	require.Equal(t, models.PreviewCacheRootHomeDir, packageManagerSpec.Root, "package-manager save should use the HomeDir root")
	require.Contains(t, packageManagerSpec.Paths, ".npm", "npm package-manager save should include the inferred npm cache path")
	pmSaves := obs.packageManagerCacheSaves()
	require.Len(t, pmSaves, 1, "observer should receive package-manager save result")
	require.Equal(t, "saved", pmSaves[0].status, "package-manager save should succeed independently from output save")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

func TestBuildPreviewInstallCommand_RecreatesMarkerDirAfterCleanup(t *testing.T) {
	t.Parallel()

	cmd, err := buildPreviewInstallCommand(&models.PreviewInstallConfig{
		Command:    []string{"bash", ".143/preview-install.sh"},
		CleanPaths: []string{".143/cache", "node_modules"},
	}, ".143/cache/preview-install/cache-key.done")
	require.NoError(t, err, "buildPreviewInstallCommand should accept repo-local clean paths")

	cleanIndex := strings.Index(cmd, "rm -rf -- .143/cache node_modules")
	mkdirAfterCleanIndex := strings.LastIndex(cmd, "mkdir -p .143/cache/preview-install")
	markerIndex := strings.Index(cmd, "printf 'ok\\n' > ")
	require.NotEqual(t, -1, cleanIndex, "install command should clean declared paths")
	require.NotEqual(t, -1, mkdirAfterCleanIndex, "install command should create the marker directory")
	require.NotEqual(t, -1, markerIndex, "install command should write the success marker")
	require.Contains(t, cmd, ".143/cache/preview-install/cache-key.done", "install command should write the expected marker path")
	require.Greater(t, mkdirAfterCleanIndex, cleanIndex, "install command should recreate the marker directory after cleanup")
	require.Less(t, mkdirAfterCleanIndex, markerIndex, "install command should recreate the marker directory before writing the marker")
}

func previewInstallTestConfig() *models.PreviewConfig {
	return &models.PreviewConfig{
		Name:    "test-app",
		Primary: "web",
		Install: &models.PreviewInstallConfig{
			Command:        []string{"npm", "ci"},
			Lockfiles:      []string{"package-lock.json"},
			CleanPaths:     []string{"node_modules", "packages/*/node_modules"},
			VerifyPaths:    []string{"node_modules/.bin/next"},
			TimeoutSeconds: 420,
		},
		Services: map[string]models.ServiceConfig{
			"web": {Command: []string{"npm", "run", "dev"}, Port: 3000, Ready: models.ReadinessProbe{HTTPPath: "/"}},
		},
	}
}

// previewInstallValidMarkerExecutor is a sandbox whose workspace already
// satisfies the exact install marker and the declared verify_paths — the shape
// of a retained preview sandbox, or of a prewarm sandbox cloned/hydrated from a
// workspace that already installed.
func previewInstallValidMarkerExecutor(onStream func(cmd string)) *fakeServiceExecutor {
	return &fakeServiceExecutor{
		execStreamFn: func(_ context.Context, cmd string, _ func([]byte)) (int, error) {
			if onStream != nil {
				onStream(cmd)
			}
			return 0, nil
		},
		execFn: func(_ context.Context, _ string) (int, error) { return 0, nil },
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			if path == "package-lock.json" {
				return []byte(`{"lockfileVersion":3}`), nil
			}
			return []byte("ok"), nil
		},
	}
}

// TestPrewarmPreviewInstallCaches_SavesEvenWhenSandboxInstallIsValid pins the
// one thing the prewarm job exists to do. Its sandbox is cloned or hydrated
// from a workspace that may already have installed, so it routinely arrives
// with a valid install marker. Taking the launch path's "already valid, skip
// everything" shortcut there would make the job report success while producing
// no cache at all — and the runner only schedules the job when the remote entry
// is missing, i.e. exactly when there is work to do.
func TestPrewarmPreviewInstallCaches_SavesEvenWhenSandboxInstallIsValid(t *testing.T) {
	t.Parallel()

	exec := previewInstallValidMarkerExecutor(nil)
	cache := &fakeDependencyCache{}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))
	obs := &recordingObserver{}

	err := d.PrewarmPreviewInstallCaches(context.Background(), &agent.Sandbox{ID: "prewarm", WorkDir: "/workspace/repo"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, obs)
	require.NoError(t, err, "prewarm should succeed against an already-installed workspace")

	_, _, saves, _ := cache.counts()
	require.Equal(t, 1, saves, "prewarm must archive the install output rather than reporting success for nothing")
	savesObserved := obs.dependencyCacheSaves()
	require.Len(t, savesObserved, 1, "prewarm should report the save it performed")
	require.Equal(t, "saved", savesObserved[0].status, "prewarm should report a completed save")
	restoresObserved := obs.dependencyCacheRestores()
	require.NotEmpty(t, restoresObserved, "prewarm should still run the normal restore lifecycle")
	for _, restore := range restoresObserved {
		require.NotEqual(t, "skipped_install_valid", restore.status, "prewarm must never take the launch path's skip")
	}
}

// TestStopPreview_WaitsForDeferredInstallCacheSave pins the reason the deferred
// saves are registered on state.wg. They are started after readiness, so a stop
// arriving moments later — a prewarm stops the instant the preview is ready —
// would otherwise destroy the sandbox out from under an archive that is still
// reading from it, and the cache the run existed to produce would be lost.
func TestStopPreview_WaitsForDeferredInstallCacheSave(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			if strings.Contains(cmd, "'npm' 'ci'") {
				return 0, nil
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, _ string) (int, error) { return 0, nil },
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			if strings.Contains(path, ".143/cache/preview-install/") {
				// Cold: install runs, so its archive is deferred past readiness.
				return nil, os.ErrNotExist
			}
			if path == "package-lock.json" {
				return []byte(`{"lockfileVersion":3}`), nil
			}
			return []byte("ok"), nil
		},
	}
	saveRunning := make(chan struct{})
	var saveRunningOnce sync.Once
	releaseSave := make(chan struct{})
	var releaseSaveOnce sync.Once
	t.Cleanup(func() { releaseSaveOnce.Do(func() { close(releaseSave) }) })
	cache := &fakeDependencyCache{}
	cache.saveHook = func(kind models.PreviewCacheKind) {
		if kind != models.PreviewCacheKindInstallOutput {
			return
		}
		saveRunningOnce.Do(func() { close(saveRunning) })
		<-releaseSave
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, nil)
	require.NoError(t, err, "StartPreview should succeed")
	require.NotNil(t, handle, "StartPreview should return a handle")

	select {
	case <-saveRunning:
	case <-time.After(10 * time.Second):
		require.Fail(t, "the install-output archive should start once readiness releases the deferred saves")
	}

	stopDone := make(chan error, 1)
	go func() { stopDone <- d.StopPreview(context.Background(), handle.Handle) }()
	select {
	case <-stopDone:
		require.Fail(t, "StopPreview must not return while a deferred install-output archive is still reading the sandbox")
	case <-time.After(200 * time.Millisecond):
	}

	releaseSaveOnce.Do(func() { close(releaseSave) })
	select {
	case stopErr := <-stopDone:
		require.NoError(t, stopErr, "StopPreview should succeed once the archive finishes")
	case <-time.After(10 * time.Second):
		require.Fail(t, "StopPreview should return once the deferred archive completes")
	}
	_, _, saves, _ := cache.counts()
	require.Equal(t, 1, saves, "the deferred install-output archive should have completed before teardown")
}

// TestPrewarmPreviewInstallCaches_AlreadyValidInstallRecordsNoRestoreBenefit
// guards the benefit attribution on the one path that still reaches the
// "install cache hit" branch with the contract already satisfied before any
// restore ran. Prewarm does not take the launch path's early return, so a
// restore can succeed there without having caused anything: the sandbox was
// already valid. Crediting it with its cold baseline would inflate the marginal
// benefit that cost-aware admission compares against restore cost, which is the
// signal deciding whether this cache gets restored at all.
func TestPrewarmPreviewInstallCaches_AlreadyValidInstallRecordsNoRestoreBenefit(t *testing.T) {
	t.Parallel()

	dependencyID := uuid.New()
	packageManagerID := uuid.New()
	exec := previewInstallValidMarkerExecutor(nil)
	cache := &fakeDependencyCache{
		findHit: &preview.DependencyCacheHit{Entry: models.PreviewDependencyCache{
			ID: dependencyID, SizeBytes: 123, ProducerDurationMS: 90_000,
		}},
		pmFindHit: &preview.DependencyCacheHit{Entry: models.PreviewDependencyCache{
			ID: packageManagerID, CacheKind: models.PreviewCacheKindPackageManager, ProducerDurationMS: 90_000,
		}},
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))

	err := d.PrewarmPreviewInstallCaches(context.Background(), &agent.Sandbox{ID: "prewarm", WorkDir: "/workspace/repo"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, nil)
	require.NoError(t, err, "prewarm should succeed against an already-installed workspace")

	cache.mu.Lock()
	benefits := append([]time.Duration(nil), cache.producerBenefits...)
	benefitIDs := append([]uuid.UUID(nil), cache.producerBenefitIDs...)
	cache.mu.Unlock()
	require.ElementsMatch(t, []uuid.UUID{dependencyID, packageManagerID}, benefitIDs,
		"both restores should record an observation so their cost history stays honest")
	for i, benefit := range benefits {
		require.Zero(t, benefit, "restore %d cannot claim benefit for a skip it did not cause", i)
	}
}

// TestStartPreview_ValidRetainedInstallRepopulatesMissingCache covers the other
// half of the skip: a launch that runs neither a restore nor an install is the
// only thing that would ever notice the remote entry backing its marker has
// been evicted. Without a repopulation behind readiness, that entry could only
// come back via an unrelated cold sandbox.
func TestStartPreview_ValidRetainedInstallRepopulatesMissingCache(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var mu sync.Mutex
	var streamCalls []string
	exec := previewInstallValidMarkerExecutor(nil)
	exec.execStreamFn = func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
		mu.Lock()
		streamCalls = append(streamCalls, cmd)
		mu.Unlock()
		select {
		case <-release:
		case <-ctx.Done():
		}
		return 0, nil
	}
	// findHit nil: the marker is valid but nothing backs it remotely.
	cache := &fakeDependencyCache{}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))
	obs := &recordingObserver{}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, obs)
	require.NoError(t, err, "StartPreview should reuse the valid retained install")
	require.NotNil(t, handle, "StartPreview should return a handle")

	mu.Lock()
	calls := append([]string(nil), streamCalls...)
	mu.Unlock()
	require.Len(t, calls, 1, "the fast path should skip preview.install and only start the service")
	require.NotContains(t, calls[0], "'npm' 'ci'", "preview.install should stay skipped")

	require.Eventually(t, func() bool {
		_, _, saves, _ := cache.counts()
		return saves == 1
	}, 5*time.Second, 10*time.Millisecond, "a missing entry behind a valid marker should be repopulated behind readiness")
	_, restores, _, _ := cache.counts()
	require.Zero(t, restores, "repopulation must not extract anything into the sandbox")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

// TestStartPreview_ProgressiveMode_NotifiesObserver covers Phase 6's
// progressive branch — primary becomes ready first (synchronously), support
// services come up in a background goroutine.
func TestStartPreview_ProgressiveMode_NotifiesObserver(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, _ string, _ func([]byte)) (int, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			if strings.Contains(cmd, "curl") {
				return 0, nil
			}
			return 1, nil
		},
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer))
	obs := &recordingObserver{}

	cfg := &models.PreviewConfig{
		Name:        "test-app",
		Primary:     "web",
		Progressive: true,
		Services: map[string]models.ServiceConfig{
			"web":     {Command: []string{"npm", "run", "dev"}, Port: 3000, Ready: models.ReadinessProbe{HTTPPath: "/"}},
			"support": {Command: []string{"node", "worker.js"}, Port: 9000, Ready: models.ReadinessProbe{HTTPPath: "/"}},
		},
	}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb"}, cfg, preview.StartPreviewOptions{}, obs)
	require.NoError(t, err)
	require.True(t, handle.PartiallyReady)

	// Primary should be ready synchronously — assert without waiting.
	require.Eventually(t, func() bool {
		for _, r := range obs.ready() {
			if r.name == "web" {
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "primary service should fire OnServiceReady before StartPreview returns")

	// Support service is polled in the background; allow time for it.
	require.Eventually(t, func() bool {
		for _, r := range obs.ready() {
			if r.name == "support" {
				return true
			}
		}
		return false
	}, 5*time.Second, 50*time.Millisecond, "support service should eventually fire OnServiceReady")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle))
}

// TestStartPreview_NilObserver_DoesNotPanic verifies that providers tolerate
// a nil observer — code paths in callers (e.g. tests, future internal
// callers) shouldn't be forced to construct a no-op observer just to call
// StartPreview.
func TestStartPreview_NilObserver_DoesNotPanic(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, _ string, _ func([]byte)) (int, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			if strings.Contains(cmd, "curl") {
				return 0, nil
			}
			return 1, nil
		},
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer))

	cfg := &models.PreviewConfig{
		Name:    "test-app",
		Primary: "web",
		Services: map[string]models.ServiceConfig{
			"web": {Command: []string{"npm", "start"}, Port: 3000, Ready: models.ReadinessProbe{HTTPPath: "/"}},
		},
	}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb"}, cfg, preview.StartPreviewOptions{}, nil)
	require.NoError(t, err)
	require.Equal(t, 3000, handle.PrimaryPort)

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle))
}

func TestStartPreview_DoesNotReportInstallBuildPhaseWithoutInstall(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, _ string, _ func([]byte)) (int, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			if strings.Contains(cmd, "curl") {
				return 0, nil
			}
			return 1, nil
		},
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer))
	obs := &recordingObserver{}

	cfg := &models.PreviewConfig{
		Name:    "test-app",
		Primary: "web",
		Services: map[string]models.ServiceConfig{
			"web": {Command: []string{"npm", "start"}, Port: 3000, Ready: models.ReadinessProbe{HTTPPath: "/"}},
		},
	}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb"}, cfg, preview.StartPreviewOptions{}, obs)
	require.NoError(t, err, "StartPreview should succeed without preview.install")
	require.NotContains(t, obs.phasesStarted(), "install_build", "install_build phase should only cover preview.install work")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

func TestPrewarmPreviewBuildSnapshotRunsBuildWithoutStartingServices(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var buildCalls int
	var serviceCalls int
	var buildCmd string
	exec := &fakeServiceExecutor{
		execStreamFn: func(_ context.Context, cmd string, _ func([]byte)) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			if strings.Contains(cmd, "build") {
				buildCalls++
				buildCmd = cmd
			}
			if strings.Contains(cmd, "start") {
				serviceCalls++
			}
			return 0, nil
		},
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer))
	cfg := &models.PreviewConfig{
		Name:    "test-app",
		Primary: "web",
		Services: map[string]models.ServiceConfig{
			"web": {
				Build:   []string{"npm", "run", "build"},
				Command: []string{"npm", "start"},
				Port:    3000,
				Ready:   models.ReadinessProbe{HTTPPath: "/"},
			},
		},
	}

	err := d.PrewarmPreviewBuildSnapshot(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo"}, cfg, preview.StartPreviewOptions{
		ExtraEnv: map[string]string{
			"ONEFORTYTHREE":     "true",
			"ONEFORTYTHREE_ENV": "preview",
		},
	}, nil)
	require.NoError(t, err, "PrewarmPreviewBuildSnapshot should complete service builds")

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, buildCalls, "PrewarmPreviewBuildSnapshot should run the service build command")
	require.Equal(t, 0, serviceCalls, "PrewarmPreviewBuildSnapshot should not start runtime services")
	require.Contains(t, buildCmd, "ONEFORTYTHREE_ENV='preview'", "build prewarm should expose preview mode to service build commands")
	require.Contains(t, buildCmd, "ONEFORTYTHREE='true'", "build prewarm should expose the 143 platform marker to service build commands")
}

func TestStartPreview_FailsWhenPrimaryPortNotExternallyReachable(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, _ string, _ func([]byte)) (int, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			if strings.Contains(cmd, "curl") {
				return 0, nil
			}
			return 1, nil
		},
	}
	dialErr := errors.New("tcp timeout")
	d := NewDockerPreviewProvider(
		&mockDockerPreviewClient{inspectResp: container.InspectResponse{
			NetworkSettings: &container.NetworkSettings{
				Networks: map[string]*network.EndpointSettings{
					"143-sandbox": {IPAddress: "172.30.0.9"},
				},
			},
		}},
		exec,
		zerolog.Nop(),
		WithPreviewDialer(func(_ context.Context, _ string) (net.Conn, error) {
			return nil, dialErr
		}),
	)
	obs := &recordingObserver{}

	cfg := &models.PreviewConfig{
		Name:    "test-app",
		Primary: "web",
		Services: map[string]models.ServiceConfig{
			"web": {Command: []string{"npm", "start"}, Port: 3000, Ready: models.ReadinessProbe{HTTPPath: "/"}},
		},
	}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb"}, cfg, preview.StartPreviewOptions{}, obs)
	close(release)

	require.Error(t, err, "StartPreview should fail when worker cannot dial the sandbox primary port")
	require.Nil(t, handle, "failed preview should not return a handle")
	require.ErrorIs(t, err, preview.ErrServiceNotReady, "external reachability failures should classify as service readiness failures")
	require.Contains(t, err.Error(), "external reachability check failed", "error should explain the worker-to-sandbox dial failure")
	require.Contains(t, err.Error(), "172.30.0.9:3000", "error should include the target address")

	failed := obs.failed()
	require.Len(t, failed, 1, "observer should receive the primary service reachability failure")
	require.Equal(t, "web", failed[0].name, "observer should identify the unreachable primary service")
	require.Contains(t, failed[0].errMsg, "external reachability check failed", "observer error should explain reachability failure")
}

func TestStopPreview_TerminatesServiceProcessesBeforeCleanup(t *testing.T) {
	t.Parallel()

	exec := &recordingStopExecutor{}
	d := NewDockerPreviewProvider(&mockDockerPreviewClient{}, exec, zerolog.Nop())
	handle := "preview-stop-test"
	cancelled := make(chan struct{})
	d.previews[handle] = &previewState{
		handle:   handle,
		sandbox:  &agent.Sandbox{ID: "sb"},
		infra:    map[string]*preview.InfraHandle{},
		services: map[string]*serviceState{},
		cancelFn: func() { close(cancelled) },
	}
	d.previews[handle].services["web"] = &serviceState{
		name:   "web",
		pid:    4242,
		port:   3000,
		status: models.PreviewServiceStatusReady,
	}
	d.previews[handle].services["worker"] = &serviceState{
		name:   "worker",
		port:   9000,
		status: models.PreviewServiceStatusReady,
	}

	err := d.StopPreview(context.Background(), handle)

	require.NoError(t, err, "StopPreview should complete service cleanup")
	select {
	case <-cancelled:
	default:
		require.Fail(t, "StopPreview should cancel service goroutines before cleanup")
	}
	calls := exec.calls()
	require.Len(t, calls, 2, "StopPreview should issue one termination command per service")
	require.Contains(t, strings.Join(calls, "\n"), "4242", "termination command should target the recorded service PID")
	require.Contains(t, strings.Join(calls, "\n"), ":3000", "termination command should target the ready service port")
	require.Contains(t, strings.Join(calls, "\n"), ":9000", "termination command should still use the port when PID detection has not populated")
}

func TestBuildTerminateServiceProcessCmd_IncludesProcFallbackForMissingLsof(t *testing.T) {
	t.Parallel()

	cmd := buildTerminateServiceProcessCmd(0, 8080)

	require.Contains(t, cmd, "/proc/net/tcp", "termination command should find listening sockets without lsof")
	require.Contains(t, cmd, "/proc/[0-9]*/fd/*", "termination command should map socket inodes back to owning processes")
}

func TestBuildTerminateServiceProcessCmd_KillsPortWithoutLsof(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "linux" {
		t.Skip("the /proc socket fallback is Linux-specific")
	}

	helper := exec.Command(os.Args[0], "-test.run=^$", "--")
	helper.Env = append(os.Environ(), "GO_WANT_PREVIEW_PORT_LISTENER_HELPER=1")
	stdout, err := helper.StdoutPipe()
	require.NoError(t, err, "helper stdout pipe should be created")
	helper.Stderr = os.Stderr
	require.NoError(t, helper.Start(), "helper listener should start")
	defer func() {
		if helper.Process != nil {
			_ = helper.Process.Kill()
		}
	}()

	scanner := bufio.NewScanner(stdout)
	require.True(t, scanner.Scan(), "helper should print its listening port")
	port, err := strconv.Atoi(strings.TrimSpace(scanner.Text()))
	require.NoError(t, err, "helper should print a numeric port")

	binDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "lsof"), []byte("#!/bin/sh\nexit 0\n"), 0o755), "fake lsof should be installed")
	term := exec.Command("sh", "-c", buildTerminateServiceProcessCmd(0, port))
	term.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
	output, err := term.CombinedOutput()
	require.NoError(t, err, "termination command should succeed without lsof output: %s", output)

	done := make(chan error, 1)
	go func() { done <- helper.Wait() }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		require.Fail(t, "termination command should kill the listener discovered by port")
	}
}

func runPreviewPortListenerHelper() {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	fmt.Println(ln.Addr().(*net.TCPAddr).Port)
	select {}
}

// TestWaitForReadiness_FailsFastWhenServiceExited verifies that the readiness
// loop bails immediately when the underlying service goroutine has set
// status=Failed, instead of polling for the entire (long) probe timeout.
// This was the worst part of the May 2026 16-minute preview-stuck incident:
// the user's `server` exited 126 in seconds but waitForReadiness kept curling
// a dead port for the full 4-minute budget.
func TestWaitForReadiness_FailsFastWhenServiceExited(t *testing.T) {
	t.Parallel()
	d := NewDockerPreviewProvider(&mockDockerPreviewClient{}, &noopSandboxExecutor{}, zerolog.Nop())
	state := &previewState{
		sandbox:  &agent.Sandbox{},
		services: map[string]*serviceState{},
	}
	state.services["server"] = &serviceState{
		name:   "server",
		port:   8080,
		status: models.PreviewServiceStatusFailed,
		err:    "exited with code 126",
	}
	// Use a generous timeout — the test asserts we return well before it.
	err := d.waitForReadiness(context.Background(), state, "server", 8080, "/health", 5*time.Second)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exited before becoming ready")
	require.Contains(t, err.Error(), "126")
}

// TestWaitForReadiness_BoundsExecPerAttempt verifies that each Exec call is
// wrapped in a per-attempt timeout, so a wedged docker daemon can't stretch
// the readiness budget. We give the loop a 2.5s overall timeout against an
// Exec that hangs forever; without per-attempt bounding the loop would never
// return because the deadline.C case can only fire between attempts.
func TestWaitForReadiness_BoundsExecPerAttempt(t *testing.T) {
	t.Parallel()
	hung := &hangingSandboxExecutor{calls: make(chan struct{}, 4)}
	d := NewDockerPreviewProvider(&mockDockerPreviewClient{}, hung, zerolog.Nop())
	state := &previewState{
		sandbox:  &agent.Sandbox{},
		services: map[string]*serviceState{},
	}
	state.services["web"] = &serviceState{
		name:   "web",
		port:   3000,
		status: models.PreviewServiceStatusStarting,
	}

	// Overall budget shorter than a single hung Exec would take if unbounded.
	// Per-attempt timeout (5s in production) is longer than this 2.5s overall
	// budget, so the test really exercises the deadline.C path between
	// attempts: the per-attempt timeout cancels the hung Exec, the loop
	// re-enters select, and deadline.C fires.
	start := time.Now()
	err := d.waitForReadiness(context.Background(), state, "web", 3000, "/", 2500*time.Millisecond)
	elapsed := time.Since(start)
	require.Error(t, err)
	require.Contains(t, err.Error(), "timed out")
	// Generous upper bound so this isn't flaky on a loaded CI host but small
	// enough to catch the regression where the loop stalls on a hung Exec.
	require.Less(t, elapsed, 30*time.Second, "readiness loop didn't honor its timeout under a hung Exec")
}

func TestStartPreview_BuildCacheRestoresAfterInstallAndSavesPostReady(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, _ string) (int, error) {
			return 0, nil
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			switch path {
			case "package-lock.json":
				return []byte(`{"lockfileVersion":3}`), nil
			default:
				return []byte("ok"), nil
			}
		},
	}
	cache := &fakeDependencyCache{
		findHit: &preview.DependencyCacheHit{},
		buildFindHit: &preview.DependencyCacheHit{
			Entry: models.PreviewDependencyCache{
				CacheKind: models.PreviewCacheKindBuildOutput,
				SizeBytes: 999,
				Metadata:  []byte(`{"checksum_sha256":"prior-checksum"}`),
			},
		},
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))
	obs := &recordingObserver{}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, obs)
	require.NoError(t, err, "StartPreview should succeed with a build cache hit")
	require.NotNil(t, handle, "StartPreview should return a handle")

	finds, restores, _, _, _ := cache.pathCounts()
	require.Equal(t, 1, finds[models.PreviewCacheKindBuildOutput], "build cache should be looked up once after install")
	require.Equal(t, 1, restores[models.PreviewCacheKindBuildOutput], "build cache hit should restore into the workdir")

	restoreEvents := obs.buildCacheRestoreEvents()
	require.Len(t, restoreEvents, 1, "observer should receive one build cache restore event")
	require.Equal(t, "restored", restoreEvents[0].status, "observer should report a restored build cache hit")

	// The post-ready save runs asynchronously once readiness completes.
	require.Eventually(t, func() bool {
		_, _, saves, _, _ := cache.pathCounts()
		return saves[models.PreviewCacheKindBuildOutput] == 1
	}, 5*time.Second, 10*time.Millisecond, "build cache should be saved once services report ready")

	_, _, _, _, specs := cache.pathCounts()
	var buildSpec *preview.PreviewPathCacheSaveSpec
	for i := range specs {
		if specs[i].Kind == models.PreviewCacheKindBuildOutput {
			buildSpec = &specs[i]
		}
	}
	require.NotNil(t, buildSpec, "build cache save spec should be recorded")
	require.Equal(t, models.PreviewCacheRootWorkDir, buildSpec.Root, "build cache should archive workdir-relative paths")
	require.Contains(t, buildSpec.Paths, "node_modules/.cache/turbo", "build cache should include the inferred turbo cache dir")
	require.Contains(t, buildSpec.Paths, ".turbo/cache", "build cache should include the legacy turbo cache dir")
	require.Equal(t, "prior-checksum", buildSpec.SkipIfChecksum, "post-ready save should skip upload when content matches the restored blob")

	require.Eventually(t, func() bool {
		return len(obs.buildCacheSaveEvents()) == 1
	}, 5*time.Second, 10*time.Millisecond, "observer should receive one build cache save event")
	require.Equal(t, "saved", obs.buildCacheSaveEvents()[0].status, "observer should report the post-ready save")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

// TestStopPreview_AwaitsBuildCacheSave proves the prewarm coordination
// guarantee: StopPreview blocks until the post-ready build-cache save finishes,
// so a session prewarm (which stops the preview the instant it is ready) leaves
// a durably-saved build cache behind instead of racing teardown.
func TestStopPreview_AwaitsBuildCacheSave(t *testing.T) {
	t.Parallel()

	// The service "process" must stay running until cancelled so readiness
	// succeeds via the dialer; an immediate return would look like a crashed
	// service and divert to the synchronous failure-path cache flush.
	release := make(chan struct{})
	defer close(release)
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, _ string, _ func([]byte)) (int, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn:     func(_ context.Context, _ string) (int, error) { return 0, nil },
		readFileFn: func(_ context.Context, _ string) ([]byte, error) { return []byte(`{"lockfileVersion":3}`), nil },
	}
	saveStarted := make(chan models.PreviewCacheKind, 8)
	buildSaveBlock := make(chan struct{})
	cache := &fakeDependencyCache{
		findHit: &preview.DependencyCacheHit{},
		buildFindHit: &preview.DependencyCacheHit{
			Entry: models.PreviewDependencyCache{
				CacheKind: models.PreviewCacheKindBuildOutput,
				SizeBytes: 999,
				Metadata:  []byte(`{"checksum_sha256":"prior-checksum"}`),
			},
		},
		saveStarted:    saveStarted,
		buildSaveBlock: buildSaveBlock,
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, nil)
	require.NoError(t, err, "StartPreview should succeed with a build cache hit")
	require.NotNil(t, handle)

	// Wait until the workdir build-cache save goroutine has started and is
	// blocked inside SavePathCache on buildSaveBlock.
	waitForBuildOutputSave := func() {
		deadline := time.After(5 * time.Second)
		for {
			select {
			case kind := <-saveStarted:
				if kind == models.PreviewCacheKindBuildOutput {
					return
				}
			case <-deadline:
				t.Fatal("build cache save never started")
			}
		}
	}
	waitForBuildOutputSave()

	// StopPreview must not return while the save is still in flight.
	stopErr := make(chan error, 1)
	go func() { stopErr <- d.StopPreview(context.Background(), handle.Handle) }()
	select {
	case <-stopErr:
		t.Fatal("StopPreview returned before the build cache save completed")
	case <-time.After(100 * time.Millisecond):
	}

	// Release the save; StopPreview should now complete and the save be recorded.
	close(buildSaveBlock)
	select {
	case err := <-stopErr:
		require.NoError(t, err, "StopPreview should clean up the started preview")
	case <-time.After(5 * time.Second):
		t.Fatal("StopPreview did not return after the build cache save was released")
	}
	_, _, saves, _, _ := cache.pathCounts()
	require.Equal(t, 1, saves[models.PreviewCacheKindBuildOutput], "the awaited build cache save should have completed before StopPreview returned")
}

// TestStopPreview_BoundedByContextWhenSaveStalls proves the other half of the
// trade-off: an interactive stop must not hang on a slow/stuck build-cache
// upload. With a stalled save, StopPreview returns when the caller's context
// expires instead of blocking on the save's full timeout.
func TestStopPreview_BoundedByContextWhenSaveStalls(t *testing.T) {
	t.Parallel()

	// Keep the service "process" running until cancelled so readiness succeeds
	// (see TestStopPreview_AwaitsBuildCacheSave).
	release := make(chan struct{})
	defer close(release)
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, _ string, _ func([]byte)) (int, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn:     func(_ context.Context, _ string) (int, error) { return 0, nil },
		readFileFn: func(_ context.Context, _ string) ([]byte, error) { return []byte(`{"lockfileVersion":3}`), nil },
	}
	saveStarted := make(chan models.PreviewCacheKind, 8)
	buildSaveBlock := make(chan struct{})
	// Release the stalled save at the end so the detached save goroutine exits.
	defer close(buildSaveBlock)
	cache := &fakeDependencyCache{
		findHit: &preview.DependencyCacheHit{},
		buildFindHit: &preview.DependencyCacheHit{
			Entry: models.PreviewDependencyCache{
				CacheKind: models.PreviewCacheKindBuildOutput,
				SizeBytes: 999,
				Metadata:  []byte(`{"checksum_sha256":"prior-checksum"}`),
			},
		},
		saveStarted:    saveStarted,
		buildSaveBlock: buildSaveBlock,
	}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, nil)
	require.NoError(t, err)
	require.NotNil(t, handle)

	deadline := time.After(5 * time.Second)
	for sawBuild := false; !sawBuild; {
		select {
		case kind := <-saveStarted:
			sawBuild = kind == models.PreviewCacheKindBuildOutput
		case <-deadline:
			t.Fatal("build cache save never started")
		}
	}

	// The save is stalled; a stop with a short-lived ctx must still return.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	require.NoError(t, d.StopPreview(ctx, handle.Handle), "StopPreview should proceed (best-effort) when the save stalls")
	require.Less(t, time.Since(start), 3*time.Second, "StopPreview must not block on a stalled save once the caller ctx expires")
}

func TestStartPreview_DependencyCacheSaveExcludesBuildCachePaths(t *testing.T) {
	t.Parallel()

	// Cold start: no install marker, install runs, and the post-install
	// dependency save must exclude turbo's dirs so the install-output blob
	// never absorbs build cache content.
	release := make(chan struct{})
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			if strings.Contains(cmd, "'npm' 'ci'") {
				return 0, nil
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, cmd string) (int, error) {
			if strings.Contains(cmd, "test -f") || strings.Contains(cmd, "test -e") {
				return 1, nil
			}
			return 0, nil
		},
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			switch path {
			case "package-lock.json":
				return []byte(`{"lockfileVersion":3}`), nil
			default:
				return []byte("ok"), nil
			}
		},
	}
	cache := &fakeDependencyCache{}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))
	obs := &recordingObserver{}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo"}, previewInstallTestConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, obs)
	require.NoError(t, err, "StartPreview should succeed on a cold install")
	require.NotNil(t, handle, "StartPreview should return a handle")

	require.Eventually(t, func() bool {
		_, _, _, _, specs := cache.pathCounts()
		for _, spec := range specs {
			if spec.Kind == models.PreviewCacheKindInstallOutput {
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "cold install should save the dependency cache")

	_, _, _, _, specs := cache.pathCounts()
	for _, spec := range specs {
		if spec.Kind != models.PreviewCacheKindInstallOutput {
			continue
		}
		require.Contains(t, spec.ExcludePaths, "node_modules/.cache/turbo", "dependency save should exclude the turbo cache subtree")
		require.Contains(t, spec.ExcludePaths, ".turbo/cache", "dependency save should exclude the legacy turbo cache subtree")
	}

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

func TestPreviewServiceBuildOrder(t *testing.T) {
	t.Parallel()

	cfg := &models.PreviewConfig{
		Primary: "webserver",
		Services: map[string]models.ServiceConfig{
			"webserver": {Command: []string{"./webserver"}},
			"worker":    {Command: []string{"./worker"}},
			"frontend":  {Command: []string{"npm", "start"}},
		},
	}

	order := previewServiceBuildOrder(cfg)
	require.Equal(t, []string{"frontend", "worker", "webserver"}, order,
		"support services build first in sorted order, primary last")

	// Missing primary entry: only support services, still sorted.
	cfg.Primary = "absent"
	require.Equal(t, []string{"frontend", "webserver", "worker"}, previewServiceBuildOrder(cfg),
		"absent primary should not be appended")
}

func TestDockerPreviewProvider_RunServiceBuildsConcurrency(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		parallel         bool
		secondStartsSoon bool
	}{
		{name: "sequential by default", parallel: false, secondStartsSoon: false},
		{name: "parallel when explicitly enabled", parallel: true, secondStartsSoon: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			started := make(chan string, 2)
			release := make(chan struct{})
			var releaseOnce sync.Once
			t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
			exec := &fakeServiceExecutor{execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
				started <- cmd
				select {
				case <-release:
					return 0, nil
				case <-ctx.Done():
					return -1, ctx.Err()
				}
			}}
			provider := &DockerPreviewProvider{executor: exec, logger: zerolog.Nop()}
			cfg := &models.PreviewConfig{
				Primary:        "web",
				ParallelBuilds: tt.parallel,
				Services: map[string]models.ServiceConfig{
					"api": {Build: []string{"build-api"}},
					"web": {Build: []string{"build-web"}},
				},
			}
			done := make(chan error, 1)
			go func() {
				done <- provider.runServiceBuilds(context.Background(), &previewState{sandbox: &agent.Sandbox{}}, cfg, preview.StartPreviewOptions{OrgID: uuid.New()}, nil)
			}()

			first := <-started
			require.NotEmpty(t, first, "the first configured build should start")
			if tt.secondStartsSoon {
				// Both builds are blocked on `release`, so the second start can
				// only be waiting on goroutine scheduling. Wait generously: the
				// timeout is the failure path here, not the assertion, so a
				// loaded machine cannot turn a correct run into a failure.
				select {
				case second := <-started:
					require.NotEqual(t, first, second, "parallel execution should start both distinct build commands")
				case <-time.After(10 * time.Second):
					require.Fail(t, "parallel execution should start both builds before either finishes")
				}
			} else {
				// The negative direction cannot be made timing-free, but it is
				// safe: the first build never returns until `release` closes, so
				// a slow machine only ever makes this assertion more true.
				select {
				case second := <-started:
					require.Fail(t, "a second build must wait until the first finishes unless parallel_builds is enabled", "unexpected concurrent build %q", second)
				case <-time.After(250 * time.Millisecond):
				}
			}

			releaseOnce.Do(func() { close(release) })
			require.NoError(t, <-done, "all service builds should finish after their shared test gate is released")
		})
	}
}

func TestDockerPreviewProvider_ParallelBuildFailureCancelsSiblings(t *testing.T) {
	t.Parallel()

	siblingCanceled := make(chan struct{})
	exec := &fakeServiceExecutor{execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
		if strings.Contains(cmd, "build-api") {
			return 1, nil
		}
		<-ctx.Done()
		close(siblingCanceled)
		return -1, ctx.Err()
	}}
	provider := &DockerPreviewProvider{executor: exec, logger: zerolog.Nop()}
	cfg := &models.PreviewConfig{
		Primary:        "web",
		ParallelBuilds: true,
		Services: map[string]models.ServiceConfig{
			"api": {Build: []string{"build-api"}},
			"web": {Build: []string{"build-web"}},
		},
	}

	err := provider.runServiceBuilds(context.Background(), &previewState{sandbox: &agent.Sandbox{}}, cfg, preview.StartPreviewOptions{OrgID: uuid.New()}, nil)
	require.Error(t, err, "a failed parallel build should fail the build phase")
	require.Contains(t, err.Error(), `service "api" build`, "the causal build failure should win over sibling cancellation")
	require.NotErrorIs(t, err, context.Canceled, "the causal build failure should win over sibling cancellation")
	select {
	case <-siblingCanceled:
	default:
		require.Fail(t, "a failed parallel build should cancel in-flight sibling builds")
	}
}

// TestDockerPreviewProvider_ParallelBuildReportsCauseNotCancellationVictim
// pins the hard case for error attribution: the failure comes from the primary
// (last in build order) while the support service (first in build order) is
// killed by the resulting cancellation and reports a plain non-zero exit code —
// no wrapped context.Canceled to filter on. Reporting the victim would show the
// user the wrong service name and the wrong output tail.
func TestDockerPreviewProvider_ParallelBuildReportsCauseNotCancellationVictim(t *testing.T) {
	t.Parallel()

	supportRunning := make(chan struct{})
	exec := &fakeServiceExecutor{execStreamFn: func(ctx context.Context, cmd string, onOut func([]byte)) (int, error) {
		if strings.Contains(cmd, "build-api") {
			close(supportRunning)
			<-ctx.Done()
			// A killed container process surfaces as an exit code, not as a
			// context error, which is exactly why cancellation has to be
			// tracked rather than sniffed out of the error.
			onOut([]byte("api: killed"))
			return 137, nil
		}
		<-supportRunning
		onOut([]byte("web: undefined symbol"))
		return 1, nil
	}}
	provider := &DockerPreviewProvider{executor: exec, logger: zerolog.Nop()}
	cfg := &models.PreviewConfig{
		Primary:        "web",
		ParallelBuilds: true,
		Services: map[string]models.ServiceConfig{
			"api": {Build: []string{"build-api"}},
			"web": {Build: []string{"build-web"}},
		},
	}
	obs := &recordingObserver{}

	err := provider.runServiceBuilds(context.Background(), &previewState{sandbox: &agent.Sandbox{}}, cfg, preview.StartPreviewOptions{OrgID: uuid.New()}, obs)
	require.Error(t, err, "a failed parallel build should fail the build phase")
	require.Contains(t, err.Error(), `service "web" build`, "the reported failure should be the build that actually failed")
	require.NotContains(t, err.Error(), `service "api" build`, "a build killed by sibling cancellation must not be reported as the cause")

	failures := obs.serviceFailures()
	require.Len(t, failures, 1, "exactly one build failure should be reported")
	require.Equal(t, "web", failures[0].name, "the observer should name the causal service")
	require.Contains(t, strings.Join(failures[0].tail, "\n"), "undefined symbol", "the observer should carry the causal build's output tail")
}

// TestDockerPreviewProvider_ParallelBuildFailureDoesNotWaitOutStuckSibling
// covers the drain bound. Sequential builds surfaced a failure the moment it
// happened; a parallel phase has to collect its siblings first, and a build
// command that outlives its cancelled stream must not be able to hold the error
// back for the full 30-minute build timeout.
func TestDockerPreviewProvider_ParallelBuildFailureDoesNotWaitOutStuckSibling(t *testing.T) {
	t.Parallel()

	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	exec := &fakeServiceExecutor{execStreamFn: func(_ context.Context, cmd string, _ func([]byte)) (int, error) {
		if strings.Contains(cmd, "build-web") {
			return 1, nil
		}
		// Deliberately ignores ctx: models a build process that survives the
		// cancelled exec stream.
		<-stuck
		return 0, nil
	}}
	provider := &DockerPreviewProvider{
		executor:                    exec,
		logger:                      zerolog.Nop(),
		testParallelBuildDrainGrace: 50 * time.Millisecond,
	}
	cfg := &models.PreviewConfig{
		Primary:        "web",
		ParallelBuilds: true,
		Services: map[string]models.ServiceConfig{
			"api": {Build: []string{"build-api"}},
			"web": {Build: []string{"build-web"}},
		},
	}

	done := make(chan error, 1)
	go func() {
		done <- provider.runServiceBuilds(context.Background(), &previewState{sandbox: &agent.Sandbox{}}, cfg, preview.StartPreviewOptions{OrgID: uuid.New()}, nil)
	}()
	select {
	case err := <-done:
		require.Error(t, err, "the build phase should fail")
		require.Contains(t, err.Error(), `service "web" build`, "the failure should name the build that actually failed")
	case <-time.After(10 * time.Second):
		require.Fail(t, "a failed parallel build must not wait out a sibling that ignores cancellation")
	}
}

func TestSelectCausalBuildFailure(t *testing.T) {
	t.Parallel()

	buildOrder := []string{"api", "worker", "web"}

	t.Run("prefers a genuine failure over cancellation fallout", func(t *testing.T) {
		t.Parallel()
		selected, ok := selectCausalBuildFailure(buildOrder, map[string]serviceBuildResult{
			"api": {name: "api", err: errors.New(`service "api" build: exited with code 137`), canceled: true},
			"web": {name: "web", err: errors.New(`service "web" build: exited with code 1`)},
		})
		require.True(t, ok, "a failure should be selected")
		require.Equal(t, "web", selected.name, "the cancellation victim must not be reported as the cause")
	})

	t.Run("reports every genuine failure", func(t *testing.T) {
		t.Parallel()
		selected, ok := selectCausalBuildFailure(buildOrder, map[string]serviceBuildResult{
			"api": {name: "api", err: errors.New(`service "api" build: missing header`)},
			"web": {name: "web", err: errors.New(`service "web" build: undefined symbol`)},
		})
		require.True(t, ok, "a failure should be selected")
		require.Equal(t, "api", selected.name, "selection should follow support-first build order")
		require.Contains(t, selected.err.Error(), "missing header", "the selected failure should be reported")
		require.Contains(t, selected.err.Error(), "undefined symbol", "a second genuine failure must not be dropped silently")
	})

	t.Run("falls back to cancellation fallout when that is all there is", func(t *testing.T) {
		t.Parallel()
		selected, ok := selectCausalBuildFailure(buildOrder, map[string]serviceBuildResult{
			"web": {name: "web", err: errors.New(`service "web" build: context canceled`), canceled: true},
		})
		require.True(t, ok, "an all-cancelled phase still has to report something")
		require.Equal(t, "web", selected.name, "the only failure should be reported")
	})

	t.Run("reports nothing when every build succeeded", func(t *testing.T) {
		t.Parallel()
		_, ok := selectCausalBuildFailure(buildOrder, map[string]serviceBuildResult{})
		require.False(t, ok, "a phase with no failures must not synthesize one")
	})
}

func TestStartPreview_ExactWarmResumeSkipsServiceBuilds(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	var mu sync.Mutex
	buildCalls := 0
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			if strings.Contains(cmd, "build-preview") {
				mu.Lock()
				buildCalls++
				mu.Unlock()
				return 0, nil
			}
			select {
			case <-release:
				return 0, nil
			case <-ctx.Done():
				return -1, ctx.Err()
			}
		},
		execFn: func(_ context.Context, _ string) (int, error) { return 0, nil },
		readFileFn: func(_ context.Context, _ string) ([]byte, error) {
			return []byte("ok\n"), nil
		},
	}
	cache := &fakeDependencyCache{
		buildFindHit: &preview.DependencyCacheHit{Entry: models.PreviewDependencyCache{CacheKind: models.PreviewCacheKindBuildOutput}},
	}
	provider := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))
	cfg := &models.PreviewConfig{
		Name:    "warm",
		Primary: "web",
		Install: &models.PreviewInstallConfig{
			Command:   []string{"sh", "install.sh"},
			Lockfiles: []string{"go.mod"},
		},
		Services: map[string]models.ServiceConfig{
			"web": {
				Build:   []string{"build-preview"},
				Command: []string{"run-preview"},
				Port:    3000,
				Ready:   models.ReadinessProbe{HTTPPath: "/"},
			},
		},
	}

	handle, err := provider.StartPreview(context.Background(), &agent.Sandbox{ID: "warm-sandbox", WorkDir: "/workspace/repo"}, cfg, preview.StartPreviewOptions{
		OrgID:            uuid.New(),
		RepositoryID:     uuid.New(),
		SessionID:        uuid.New(),
		SkipServiceBuild: true,
	}, nil)
	require.NoError(t, err, "an exact-revision warm resume should start from its retained build output")
	require.NotNil(t, handle, "warm resume should return a running preview handle")
	mu.Lock()
	require.Zero(t, buildCalls, "warm resume must not repeat service build commands")
	mu.Unlock()
	finds, restores, saves, _, _ := cache.pathCounts()
	require.Zero(t, finds[models.PreviewCacheKindBuildOutput], "warm resume must not restore remote build caches over retained outputs")
	require.Zero(t, restores[models.PreviewCacheKindBuildOutput], "warm resume must not extract remote build caches over retained outputs")
	require.Zero(t, saves[models.PreviewCacheKindBuildOutput], "warm resume must not re-archive build caches it did not produce")

	releaseOnce.Do(func() { close(release) })
	require.NoError(t, provider.StopPreview(context.Background(), handle.Handle), "warm preview should stop cleanly")
}

// goBuildPreviewConfig is a Go service with a build step and a go.mod lockfile,
// so the build phase runs and the home build cache (GOCACHE/GOMODCACHE) is
// active. The install command is JS-only, so the modules the build downloads are
// the interesting case: the package-manager cache owns go/pkg/mod here and must
// not archive it until after the build phase. Install is a no-op cache hit in
// these tests.
func goBuildPreviewConfig() *models.PreviewConfig {
	return &models.PreviewConfig{
		Name:    "test-app",
		Primary: "web",
		Install: &models.PreviewInstallConfig{
			Command:     []string{"npm", "ci"},
			Lockfiles:   []string{"package-lock.json", "go.mod"},
			VerifyPaths: []string{"node_modules/.bin/next"},
		},
		Services: map[string]models.ServiceConfig{
			"web": {
				Build:   []string{"go", "build", "-o", "bin/web", "./cmd/web"},
				Command: []string{"./bin/web"},
				Port:    3000,
				Ready:   models.ReadinessProbe{HTTPPath: "/"},
			},
		},
	}
}

// TestPrewarmPreviewBuildSnapshot_ArchivesModuleCacheAfterBuild pins the save
// ordering the package-manager cache depends on. That cache owns go/pkg/mod
// (only it restores before install), but a JS install command does not fill the
// module cache — the build phase's `go build` does. Archiving at the end of
// install would therefore capture the module cache as it stood before the
// compile and permanently miss every module the build downloaded. The launch
// path gets this ordering from its deferred saves; this job must ask for it.
func TestPrewarmPreviewBuildSnapshot_ArchivesModuleCacheAfterBuild(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var order []string
	record := func(event string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, event)
	}
	exec := &fakeServiceExecutor{
		execStreamFn: func(_ context.Context, cmd string, _ func([]byte)) (int, error) {
			switch {
			case strings.Contains(cmd, "cmd/web"):
				record("build")
			case strings.Contains(cmd, "'npm' 'ci'"):
				record("install")
			}
			return 0, nil
		},
		execFn: func(_ context.Context, _ string) (int, error) { return 0, nil },
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			if strings.Contains(path, ".143/cache/preview-install/") {
				// No marker: install must actually run, which is what makes the
				// package-manager cache save reachable.
				return nil, os.ErrNotExist
			}
			if path == "package-lock.json" {
				return []byte(`{"lockfileVersion":3}`), nil
			}
			return []byte("ok"), nil
		},
	}
	cache := &fakeDependencyCache{}
	cache.saveHook = func(kind models.PreviewCacheKind) { record("save:" + string(kind)) }
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))

	err := d.PrewarmPreviewBuildSnapshot(context.Background(), &agent.Sandbox{ID: "prewarm", WorkDir: "/workspace/repo", HomeDir: "/home/codex"}, goBuildPreviewConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, nil)
	require.NoError(t, err, "build-snapshot prewarm should succeed")

	mu.Lock()
	observed := append([]string(nil), order...)
	mu.Unlock()
	buildIdx := slices.Index(observed, "build")
	saveIdx := slices.Index(observed, "save:"+string(models.PreviewCacheKindPackageManager))
	require.GreaterOrEqual(t, buildIdx, 0, "the service build should run: %v", observed)
	require.GreaterOrEqual(t, saveIdx, 0, "the package-manager cache should be archived: %v", observed)
	require.Greater(t, saveIdx, buildIdx, "the module cache must be archived after the build that fills it: %v", observed)
}

// goBuildPreviewConfigWithoutPackageManagerCache is goBuildPreviewConfig with
// the package-manager lifecycle switched off, which is what makes the home build
// cache own go/pkg/mod in addition to .cache/go-build. Use it for assertions
// about the home set's contents; use goBuildPreviewConfig for the default
// ownership split.
func goBuildPreviewConfigWithoutPackageManagerCache() *models.PreviewConfig {
	cfg := goBuildPreviewConfig()
	packageManagerDisabled := false
	cfg.Install.Cache = &models.PreviewInstallCacheConfig{
		PackageManager: &models.PreviewPackageManagerCacheConfig{Enabled: &packageManagerDisabled},
	}
	return cfg
}

// TestStartPreview_BuildPhaseInjectsPlatformEnv verifies the platform context
// env (ONEFORTYTHREE, ONEFORTYTHREE_ENV, PREVIEW_ORIGIN) is exposed to service
// build commands, so build steps can detect the preview runtime — e.g. a static
// frontend baking a preview flag into its bundle.
func TestStartPreview_BuildPhaseInjectsPlatformEnv(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var mu sync.Mutex
	var buildCmd string
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			if strings.Contains(cmd, "cmd/web") {
				mu.Lock()
				buildCmd = cmd
				mu.Unlock()
				return 0, nil
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, _ string) (int, error) { return 0, nil },
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			if path == "package-lock.json" {
				return []byte(`{"lockfileVersion":3}`), nil
			}
			return []byte("ok"), nil
		},
	}
	cache := &fakeDependencyCache{findHit: &preview.DependencyCacheHit{}}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo", HomeDir: "/home/codex"}, goBuildPreviewConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
		ExtraEnv: map[string]string{
			"ONEFORTYTHREE":     "true",
			"ONEFORTYTHREE_ENV": "preview",
			"PREVIEW_ORIGIN":    "http://abc.preview.localhost:9090",
		},
	}, &recordingObserver{})
	require.NoError(t, err, "StartPreview should succeed")
	require.NotNil(t, handle, "StartPreview should return a handle")

	mu.Lock()
	require.Contains(t, buildCmd, "ONEFORTYTHREE_ENV='preview'", "build command should expose ONEFORTYTHREE_ENV so build steps can detect the preview runtime")
	require.Contains(t, buildCmd, "ONEFORTYTHREE='true'", "build command should expose the ONEFORTYTHREE marker")
	require.Contains(t, buildCmd, "PREVIEW_ORIGIN='http://abc.preview.localhost:9090'", "build command should expose PREVIEW_ORIGIN")
	mu.Unlock()

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

// TestStartPreview_BuildPhaseRunsBeforeStartAndSavesHomeCache covers the happy
// path: the build command compiles before the service starts, GOCACHE/GOMODCACHE
// are pinned to the archived default locations, and the home build cache is
// saved (asynchronously) after a successful launch.
func TestStartPreview_BuildPhaseRunsBeforeStartAndSavesHomeCache(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var mu sync.Mutex
	var order []string
	var buildCmd string
	exec := &fakeServiceExecutor{
		execStreamFn: func(ctx context.Context, cmd string, _ func([]byte)) (int, error) {
			// The build command is shell-escaped per-arg, so match on the build
			// target path rather than a "go build" substring.
			if strings.Contains(cmd, "cmd/web") {
				mu.Lock()
				order = append(order, "build")
				buildCmd = cmd
				mu.Unlock()
				return 0, nil
			}
			// Service run: block so the preview stays "running" until released.
			mu.Lock()
			order = append(order, "run")
			mu.Unlock()
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, nil
		},
		execFn: func(_ context.Context, _ string) (int, error) { return 0, nil },
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			if path == "package-lock.json" {
				return []byte(`{"lockfileVersion":3}`), nil
			}
			return []byte("ok"), nil
		},
	}
	// findHit makes install a no-op cache hit so ExecStream only sees the build
	// and the service run; buildFindHit nil so the build cache misses and saves.
	cache := &fakeDependencyCache{findHit: &preview.DependencyCacheHit{}}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))
	obs := &recordingObserver{}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo", HomeDir: "/home/codex"}, goBuildPreviewConfigWithoutPackageManagerCache(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, obs)
	require.NoError(t, err, "StartPreview should succeed")
	require.NotNil(t, handle, "StartPreview should return a handle")

	mu.Lock()
	require.NotEmpty(t, order, "an exec should have run")
	require.Equal(t, "build", order[0], "the build phase must run before any service starts")
	require.Contains(t, buildCmd, "cmd/web", "the build command should be the service Build")
	require.Contains(t, buildCmd, `GOCACHE="$HOME/.cache/go-build"`, "build env should pin GOCACHE to the archived default")
	require.Contains(t, buildCmd, `GOMODCACHE="$HOME/go/pkg/mod"`, "build env should pin GOMODCACHE to the archived default")
	// GOTMPDIR is steered off the small /var/tmp scratch tmpfs onto the
	// disk-quota'd $HOME so a large compile's work dir cannot exhaust it; the
	// dir is created first since the toolchain requires GOTMPDIR to exist.
	require.Contains(t, buildCmd, `GOTMPDIR="$HOME/.cache/go-build-tmp"`, "build env should redirect GOTMPDIR off the /var/tmp scratch tmpfs")
	require.Contains(t, buildCmd, `mkdir -p "$HOME/.cache/go-build-tmp" &&`, "the build should create GOTMPDIR before compiling")
	mu.Unlock()

	// GOCACHE and GOMODCACHE are saved as separate home-rooted blobs.
	require.Eventually(t, func() bool {
		_, _, _, _, specs := cache.pathCounts()
		var homePaths [][]string
		for _, spec := range specs {
			if spec.Kind == models.PreviewCacheKindBuildOutput && spec.Root == models.PreviewCacheRootHomeDir {
				homePaths = append(homePaths, spec.Paths)
			}
		}
		return len(homePaths) == 2
	}, 5*time.Second, 10*time.Millisecond, "both split home build caches should be saved after a successful launch")
	_, _, _, _, specs := cache.pathCounts()
	var homePaths [][]string
	for _, spec := range specs {
		if spec.Kind == models.PreviewCacheKindBuildOutput && spec.Root == models.PreviewCacheRootHomeDir {
			homePaths = append(homePaths, spec.Paths)
		}
	}
	require.ElementsMatch(t, [][]string{{".cache/go-build"}, {"go/pkg/mod"}}, homePaths, "GOCACHE and GOMODCACHE should occupy independent cache blobs")

	close(release)
	require.NoError(t, d.StopPreview(context.Background(), handle.Handle), "StopPreview should clean up the started preview")
}

// TestStartPreview_BuildFailureFlushesHomeCache covers the save-on-checkpoint
// guarantee: when the build command fails, the launch fails with
// ErrServiceBuildFailed but the home build cache is still flushed synchronously,
// so even a failed compile warms the next launch.
func TestStartPreview_BuildFailureFlushesHomeCache(t *testing.T) {
	t.Parallel()

	exec := &fakeServiceExecutor{
		execStreamFn: func(_ context.Context, cmd string, _ func([]byte)) (int, error) {
			if strings.Contains(cmd, "cmd/web") {
				return 1, nil // build fails
			}
			return 0, nil
		},
		execFn: func(_ context.Context, _ string) (int, error) { return 0, nil },
		readFileFn: func(_ context.Context, path string) ([]byte, error) {
			if path == "package-lock.json" {
				return []byte(`{"lockfileVersion":3}`), nil
			}
			return []byte("ok"), nil
		},
	}
	cache := &fakeDependencyCache{findHit: &preview.DependencyCacheHit{}}
	d := NewDockerPreviewProvider(previewReachableClient(), exec, zerolog.Nop(), WithPreviewDialer(successfulPreviewDialer), WithDependencyCache(cache))
	obs := &recordingObserver{}

	handle, err := d.StartPreview(context.Background(), &agent.Sandbox{ID: "sb", WorkDir: "/workspace/repo", HomeDir: "/home/codex"}, goBuildPreviewConfig(), preview.StartPreviewOptions{
		OrgID:        uuid.New(),
		RepositoryID: uuid.New(),
		SessionID:    uuid.New(),
	}, obs)
	require.Error(t, err, "StartPreview should fail when the build fails")
	require.ErrorIs(t, err, preview.ErrServiceBuildFailed, "failure should be classified as a build failure")
	require.Nil(t, handle, "no handle on a failed launch")

	// The flush is synchronous on the failure path, so the home save is already
	// recorded by the time StartPreview returns.
	_, _, _, _, specs := cache.pathCounts()
	foundHomeSave := false
	for _, spec := range specs {
		if spec.Kind == models.PreviewCacheKindBuildOutput && spec.Root == models.PreviewCacheRootHomeDir {
			foundHomeSave = true
		}
	}
	require.True(t, foundHomeSave, "a failed build should still flush the home build cache before cleanup")
}
