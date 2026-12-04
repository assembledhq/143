package deploy_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFleetRegistryPreflightPrecedesMutation(t *testing.T) {
	t.Parallel()

	const sha = "0123456789abcdef0123456789abcdef01234567"
	const token = "synthetic-registry-token"
	probes := []string{"registry:app:app-a.invalid", "registry:app:app-b.invalid", "registry:worker:worker-a.invalid", "registry:worker:worker-b.invalid"}
	admissions := []string{"admission:worker-a.invalid", "admission:worker-b.invalid"}
	deploys := []string{"deploy:app:app-a.invalid", "deploy:app:app-b.invalid", "deploy:worker:worker-a.invalid", "deploy:worker:worker-b.invalid"}
	tests := []struct {
		name            string
		required        string
		tag             string
		token           string
		failed          string
		probeExit       string
		probeFailsOnce  bool
		failedAdmission string
		exitCode        int
		events          []string
	}{
		{name: "all selected hosts checked before deployment", required: "1", tag: sha, token: token, events: slices.Concat(probes, admissions, deploys)},
		{name: "missing credentials stop before host access", required: "1", tag: sha, exitCode: 40},
		{name: "mutable tag stops before host access", required: "1", tag: "latest", token: token, exitCode: 40},
		{name: "app authentication failure prevents mutation", required: "1", tag: sha, token: token, failed: "app-b.invalid", probeExit: "41", exitCode: 41, events: probes[:2]},
		{name: "last worker manifest failure prevents app mutation", required: "1", tag: sha, token: token, failed: "worker-b.invalid", probeExit: "42", exitCode: 42, events: probes},
		{name: "transient registry failure can pass after one retry", required: "1", tag: sha, token: token, failed: "worker-a.invalid", probeExit: "43", probeFailsOnce: true, events: slices.Concat(probes[:3], probes[2:], admissions, deploys)},
		{name: "persistent registry failure still prevents mutation", required: "1", tag: sha, token: token, failed: "worker-a.invalid", probeExit: "43", exitCode: 43, events: slices.Concat(probes[:3], probes[2:3])},
		{name: "unknown probe failures are unavailable", required: "1", tag: sha, token: token, failed: "worker-a.invalid", probeExit: "93", exitCode: 43, events: probes[:3]},
		{name: "worker admission failure still prevents app mutation", required: "1", tag: sha, token: token, failedAdmission: "worker-b.invalid", exitCode: 44, events: slices.Concat(probes, admissions)},
		{name: "manual deploy preserves its existing registry behavior", tag: "manual-tag", events: slices.Concat(admissions, deploys)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			scripts := filepath.Join(root, "deploy", "scripts")
			require.NoError(t, os.MkdirAll(scripts, 0o755), "fixture should isolate fleet execution")
			fleet, err := os.ReadFile("scripts/deploy-fleet.sh")
			require.NoError(t, err, "fixture should exercise the actual fleet control flow")
			require.NoError(t, os.WriteFile(filepath.Join(scripts, "deploy-fleet.sh"), fleet, 0o755), "fixture should run the actual fleet script")
			require.NoError(t, os.WriteFile(filepath.Join(scripts, "deploy-ghcr-check.sh"), []byte(`#!/usr/bin/env bash
set -euo pipefail
[ "$#" = 4 ] && [ "$3" = synthetic-key ] && [ "$4" = "$EXPECTED_TAG" ] || exit 94
[ "$DEPLOY_GHCR_USERNAME" = synthetic-registry-user ] && [ "$DEPLOY_GHCR_TOKEN" = synthetic-registry-token ] || exit 95
printf 'registry:%s:%s\n' "$1" "$2" >> "$TRACE"
if [ "$2" = "$FAILED_HOST" ]; then
  if [ "$PROBE_FAILS_ONCE" = true ]; then
    [ ! -e "$TRACE.retry" ] || exit 0
    : > "$TRACE.retry"
  fi
  printf 'synthetic-private-registry-error: %s\n' "$2" >&2
  exit "$PROBE_EXIT"
fi
`), 0o755), "fixture should record exact image preflight inputs without connecting to a host")
			require.NoError(t, os.WriteFile(filepath.Join(scripts, "deploy-worker-admission.sh"), []byte(`#!/usr/bin/env bash
set -euo pipefail
printf 'admission:%s\n' "$1" >> "$TRACE"
[ "$1" != "$FAILED_ADMISSION_HOST" ]
`), 0o755), "fixture should make the preexisting worker gate observable")
			require.NoError(t, os.WriteFile(filepath.Join(scripts, "deploy.sh"), []byte(`#!/usr/bin/env bash
set -euo pipefail
printf 'deploy:%s:%s\n' "$1" "$2" >> "$TRACE"
`), 0o755), "fixture should record mutation ordering without touching a host")

			tracePath := filepath.Join(root, "trace")
			logs := filepath.Join(root, "logs")
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, "bash", filepath.Join(scripts, "deploy-fleet.sh"), "synthetic-key", tt.tag)
			command.Env = []string{
				"PATH=/usr/bin:/bin", "HOME=" + root, "TRACE=" + tracePath, "EXPECTED_TAG=" + tt.tag,
				"DEPLOY_GHCR_REQUIRED=" + tt.required, "DEPLOY_GHCR_USERNAME=synthetic-registry-user", "DEPLOY_GHCR_TOKEN=" + tt.token,
				"FAILED_HOST=" + tt.failed, "PROBE_EXIT=" + tt.probeExit, "PROBE_FAILS_ONCE=" + strconv.FormatBool(tt.probeFailsOnce),
				"DEPLOY_FLEET_LOG_DIR=" + logs,
				"FAILED_ADMISSION_HOST=" + tt.failedAdmission,
				"FLEET_HOSTS=app:app-a.invalid,app:app-b.invalid,redis:redis.invalid,worker:worker-a.invalid,worker:worker-b.invalid",
				"WORKER_BLUE_GREEN_MIN_FREE_DISK_MB=10000", "WORKER_BLUE_GREEN_MIN_FREE_INODES=100000",
				"WORKER_BLUE_GREEN_PULL_DISK_BUDGET_MB=16000", "WORKER_BLUE_GREEN_PULL_INODE_BUDGET=1000000",
			}
			output, err := command.CombinedOutput()
			if tt.exitCode == 0 {
				require.NoError(t, err, "a fully admitted fleet should complete: %s", output)
			} else {
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr, "a failed preflight should stop the fleet script: %s", output)
				require.Equal(t, tt.exitCode, exitErr.ExitCode(), "fleet should report the fixed status for this refusal: %s", output)
			}
			require.NotContains(t, string(output), token, "registry credentials should not appear in fleet output")
			require.NotContains(t, string(output), "synthetic-private-registry-error", "raw registry diagnostics should stay in private logs")
			trace, readErr := os.ReadFile(tracePath)
			if len(tt.events) == 0 {
				require.ErrorIs(t, readErr, os.ErrNotExist, "invalid registry inputs should never attempt any host access")
				return
			}
			require.NoError(t, readErr, "fixture should record all host operations")
			require.Equal(t, tt.events, strings.Split(strings.TrimSpace(string(trace)), "\n"), "each role must pass preflight before the fleet can mutate any host")
		})
	}
}
