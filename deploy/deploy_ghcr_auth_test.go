package deploy_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDeployRegistrySSHScopesCredentialsToRemoteCommand(t *testing.T) {
	t.Parallel()
	const username = "synthetic-ci-actor"
	const token = "ghs_synthetic_deploy_token"
	const remoteCommand = `set -euo pipefail
docker pull ghcr.io/example/synthetic-image:immutable < /dev/null
printf 'remote command finished\n'
`
	const operatorConfig = `{"auths":{"ghcr.io":{"auth":"b3BlcmF0b3I6Zml4dHVyZQ=="}}}`
	auth := base64.StdEncoding.EncodeToString([]byte(username + ":" + token))
	script := extractTopLevelShellFunction(t, workerRolloutScript(t), "remote_shell_quote", "worker_rollout_guard")
	scripts, err := filepath.Abs("scripts")
	require.NoError(t, err, "the wrapper should be loaded from the real deployment scripts")

	tests := []struct {
		name       string
		credential string
		dockerExit string
		wantExit   int
		wantOutput string
	}{
		{name: "authenticated command cleans up on success", credential: token, dockerExit: "0", wantOutput: "remote command finished\n"},
		{name: "authenticated command cleans up on failure", credential: token, dockerExit: "41", wantExit: 41},
		{name: "manual command keeps existing Docker config", dockerExit: "0", wantOutput: "remote command finished\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			bin := filepath.Join(root, "bin")
			home := filepath.Join(root, "home")
			scratch := filepath.Join(root, "remote scratch")
			defaultConfigDir := filepath.Join(home, ".docker")
			for _, directory := range []string{bin, scratch, defaultConfigDir} {
				require.NoError(t, os.MkdirAll(directory, 0o700), "the isolated host fixture should have its own directories")
			}
			defaultConfig := filepath.Join(defaultConfigDir, "config.json")
			require.NoError(t, os.WriteFile(defaultConfig, []byte(operatorConfig), 0o600), "seed the host's ordinary Docker credential configuration")

			// OpenSSH joins the remote arguments with spaces and passes the result to
			// a shell. Drop the runner environment to model a fresh remote session.
			const ssh = `#!/bin/bash
set -euo pipefail
printf '%s\0' "$@" > "$FIXTURE_ROOT/ssh-args"
env > "$FIXTURE_ROOT/ssh-env"
[ "$1" = '-o' ] && [ "$2" = 'BatchMode=yes' ]
shift 2
[ "$1" = 'deploy@synthetic.invalid' ]
shift
cat > "$FIXTURE_ROOT/ssh-stdin"
env -i PATH="$PATH" HOME="$HOME" TMPDIR="$TMPDIR" FIXTURE_ROOT="$FIXTURE_ROOT" \
    FIXTURE_DOCKER_EXIT="$FIXTURE_DOCKER_EXIT" bash -c "$*" < "$FIXTURE_ROOT/ssh-stdin"
`
			const docker = `#!/bin/bash
set -euo pipefail
printf '%s\0' "$@" > "$FIXTURE_ROOT/docker-args"
env > "$FIXTURE_ROOT/docker-env"
config_dir="${DOCKER_CONFIG:-$HOME/.docker}"
printf '%s\n' "$config_dir" > "$FIXTURE_ROOT/docker-config-path"
LC_ALL=C ls -ld "$config_dir" > "$FIXTURE_ROOT/docker-config-directory"
cp -p "$config_dir/config.json" "$FIXTURE_ROOT/observed-config"
exit "$FIXTURE_DOCKER_EXIT"
`
			require.NoError(t, os.WriteFile(filepath.Join(bin, "ssh"), []byte(ssh), 0o700), "mock SSH to exercise transport framing without a network connection")
			require.NoError(t, os.WriteFile(filepath.Join(bin, "docker"), []byte(docker), 0o700), "mock Docker to capture config while the remote command uses it")

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/bin/bash", "-c", "set -euo pipefail\n"+script+`
SSH_OPTS=(-o BatchMode=yes)
HOST=synthetic.invalid
SCRIPT_DIR="$FIXTURE_SCRIPTS"
label="literal \$ and quote: '"
run_registry_ssh "$(remote_env_assignment FIXTURE_LABEL "$label")" bash -s
`)
			cmd.Dir = root
			cmd.Stdin = strings.NewReader(remoteCommand)
			cmd.Env = []string{
				"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + home, "TMPDIR=" + scratch,
				"FIXTURE_ROOT=" + root, "FIXTURE_SCRIPTS=" + scripts, "FIXTURE_DOCKER_EXIT=" + tt.dockerExit,
				"DEPLOY_GHCR_USERNAME=" + username, "DEPLOY_GHCR_TOKEN=" + tt.credential,
			}
			output, runErr := cmd.CombinedOutput()
			require.NoError(t, ctx.Err(), "the mock SSH and deployed command should finish within the test deadline")
			if tt.wantExit == 0 {
				require.NoError(t, runErr, "a successful remote command should produce success: %s", output)
			} else {
				var exitErr *exec.ExitError
				require.ErrorAs(t, runErr, &exitErr, "the remote Docker failure should propagate through SSH")
				require.Equal(t, tt.wantExit, exitErr.ExitCode(), "config cleanup must preserve the remote command exit code")
			}
			require.Equal(t, tt.wantOutput, string(output), "SSH and the wrapper should emit only ordinary remote command output")

			read := func(name string) string {
				t.Helper()
				data, readErr := os.ReadFile(filepath.Join(root, name))
				require.NoError(t, readErr, "the test fixture should record %s", name)
				return string(data)
			}
			for _, trace := range []string{"ssh-args", "ssh-env", "docker-args", "docker-env"} {
				data := read(trace)
				require.NotContains(t, data, token, "the job token must travel only over stdin, outside %s", trace)
				require.NotContains(t, data, auth, "reversible auth material must travel only over stdin, outside %s", trace)
				if tt.credential != "" {
					require.NotContains(t, data, username, "the authenticated wrapper should frame the login identity on stdin, outside %s", trace)
				}
			}
			require.Contains(t, read("docker-env"), "FIXTURE_LABEL=literal $ and quote: '\n", "SSH should preserve existing remote environment assignment quoting")
			require.Equal(t, "pull\x00ghcr.io/example/synthetic-image:immutable\x00", read("docker-args"), "the wrapper should execute the original Docker command unchanged")
			configPath := strings.TrimSuffix(read("docker-config-path"), "\n")
			if tt.credential == "" {
				require.Equal(t, remoteCommand, read("ssh-stdin"), "manual deploy should send the original input directly to SSH")
				require.Equal(t, defaultConfigDir, configPath, "manual deploy should read the usual host credentials")
				require.Equal(t, operatorConfig, read("observed-config"), "manual deploy should retain existing host authentication")
			} else {
				require.Equal(t, username+"\n"+token+"\n"+remoteCommand, read("ssh-stdin"), "authenticated deploy should frame credentials separately from the exact original input")
				require.Equal(t, scratch, filepath.Dir(configPath), "authenticated deploy should use an isolated temporary directory")
				require.True(t, strings.HasPrefix(read("docker-config-directory"), "drwx------"), "other host users must not read the temporary Docker directory")
				configInfo, statErr := os.Stat(filepath.Join(root, "observed-config"))
				require.NoError(t, statErr, "the mock should preserve the active config file's mode")
				require.Equal(t, os.FileMode(0o600), configInfo.Mode().Perm(), "the temporary Docker credential file must be owner-only")
				var config map[string]map[string]map[string]string
				require.NoError(t, json.Unmarshal([]byte(read("observed-config")), &config), "Docker should receive a well-formed client config")
				require.Equal(t, map[string]map[string]map[string]string{"auths": {"ghcr.io": {"auth": auth}}}, config, "the temporary config should hold only the GHCR job credentials")
			}
			entries, listErr := os.ReadDir(scratch)
			require.NoError(t, listErr, "the isolated scratch directory should remain inspectable")
			require.Empty(t, entries, "remote command completion or failure must leave no credential files behind")
			require.Equal(t, operatorConfig, read(filepath.Join("home", ".docker", "config.json")), "the host's persistent Docker credential configuration must remain intact")
		})
	}
}
