package deploy_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const syslogLimitsScript = "scripts/install-syslog-limits.sh"

// Ubuntu 24.04's stock /etc/logrotate.d/rsyslog: weekly with delaycompress,
// which keeps a whole week of a log flood uncompressed in syslog.1.
const stockRsyslogLogrotate = `/var/log/syslog
/var/log/mail.log
/var/log/kern.log
/var/log/auth.log
/var/log/user.log
/var/log/cron.log
{
	rotate 4
	weekly
	missingok
	notifempty
	compress
	delaycompress
	sharedscripts
	postrotate
		/usr/lib/rsyslog/rsyslog-rotate
	endscript
}
`

const stockRsyslogConf = `# /etc/rsyslog.conf configuration file for rsyslog
module(load="imuxsock") # provides support for local system logging
#module(load="immark")  # provides --MARK-- message capability
module(load="imklog" permitnonkernelfacility="on")
$IncludeConfig /etc/rsyslog.d/*.conf
`

// syslogLimitsHost is a fake host root plus fake logrotate, rsyslogd,
// systemctl and docker binaries that record every invocation.
type syslogLimitsHost struct {
	root  string
	bin   string
	calls string
}

func newSyslogLimitsHost(t *testing.T) syslogLimitsHost {
	t.Helper()

	tmp := t.TempDir()
	h := syslogLimitsHost{
		root:  filepath.Join(tmp, "root"),
		bin:   filepath.Join(tmp, "bin"),
		calls: filepath.Join(tmp, "calls.log"),
	}
	h.write(t, "etc/logrotate.conf", "su root adm\ninclude /etc/logrotate.d\n", 0o644)
	h.write(t, "etc/logrotate.d/rsyslog", stockRsyslogLogrotate, 0o644)
	h.write(t, "etc/rsyslog.conf", stockRsyslogConf, 0o644)
	h.write(t, "usr/lib/rsyslog/rsyslog-rotate", "#!/bin/sh\n", 0o755)

	require.NoError(t, os.MkdirAll(h.bin, 0o755), "test should create the fake bin dir")
	fakes := map[string]string{
		// Rejects the new policy when FAKE_LOGROTATE_REJECT is set, the way a
		// real duplicate-entry conflict with another logrotate.d file would.
		"logrotate": `#!/usr/bin/env bash
printf 'logrotate %s\n' "$*" >> "$CALLS"
if [ -n "${FAKE_LOGROTATE_REJECT:-}" ] && grep -q dateext "$SYSLOG_LIMITS_ROOT/etc/logrotate.d/rsyslog"; then
  echo "error: rsyslog:24 duplicate log entry for /var/log/messages" >&2
  exit 1
fi
`,
		"rsyslogd": `#!/usr/bin/env bash
printf 'rsyslogd %s\n' "$*" >> "$CALLS"
`,
		"systemctl": `#!/usr/bin/env bash
printf 'systemctl %s\n' "$*" >> "$CALLS"
if [ "$1" = cat ] && [ -n "${FAKE_NO_LOGROTATE_TIMER:-}" ]; then
  exit 1
fi
if [ -n "${FAKE_FAIL_SYSTEMCTL:-}" ] && [ "$*" = "$FAKE_FAIL_SYSTEMCTL" ]; then
  exit 1
fi
`,
		"docker": `#!/usr/bin/env bash
printf 'docker %s\n' "$*" >> "$CALLS"
`,
	}
	for name, body := range fakes {
		require.NoError(t, os.WriteFile(filepath.Join(h.bin, name), []byte(body), 0o755), "test should write fake %s", name)
	}
	return h
}

func (h syslogLimitsHost) write(t *testing.T, rel, content string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(h.root, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755), "test should create %s parent", rel)
	require.NoError(t, os.WriteFile(path, []byte(content), mode), "test should write %s", rel)
}

func (h syslogLimitsHost) read(t *testing.T, rel string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(h.root, rel))
	require.NoError(t, err, "test should read %s", rel)
	return string(content)
}

func (h syslogLimitsHost) run(t *testing.T, extraEnv ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", syslogLimitsScript)
	// /usr/sbin is left off PATH so a real rsyslogd or logrotate on the test
	// machine can never be reached.
	cmd.Env = append([]string{
		"PATH=" + h.bin + ":/usr/bin:/bin",
		"SYSLOG_LIMITS_ROOT=" + h.root,
		"CALLS=" + h.calls,
	}, extraEnv...)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func (h syslogLimitsHost) callLog(t *testing.T) string {
	t.Helper()
	content, err := os.ReadFile(h.calls)
	if os.IsNotExist(err) {
		return ""
	}
	require.NoError(t, err, "test should read the fake call log")
	return string(content)
}

// stagedFiles returns leftovers from the helper's write-then-rename staging.
func (h syslogLimitsHost) stagedFiles(t *testing.T) []string {
	t.Helper()
	var leftovers []string
	err := filepath.Walk(h.root, func(path string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if strings.HasSuffix(path, "~") {
			leftovers = append(leftovers, path)
		}
		return nil
	})
	require.NoError(t, err, "test should walk the fake host root")
	return leftovers
}

// syslogStanza returns the logrotate stanza that rotates /var/log/syslog.
func syslogStanza(t *testing.T, policy string) string {
	t.Helper()
	start := strings.Index(policy, "\n/var/log/syslog\n")
	require.NotEqual(t, -1, start, "policy should list /var/log/syslog on its own line")
	end := strings.Index(policy[start:], "}")
	require.NotEqual(t, -1, end, "syslog stanza should close")
	return policy[start : start+end+1]
}

func TestInstallSyslogLimitsBoundsHostSyslog(t *testing.T) {
	t.Parallel()

	h := newSyslogLimitsHost(t)
	output, err := h.run(t)
	require.NoError(t, err, "first run should apply every syslog limit: %s", output)

	policy := h.read(t, "etc/logrotate.d/rsyslog")
	require.Equal(t, 1, strings.Count(policy, "/var/log/syslog\n"), "exactly one stanza may own /var/log/syslog, or logrotate skips the whole file as a duplicate")
	stanza := syslogStanza(t, policy)
	require.Contains(t, stanza, "maxsize 256M", "syslog should rotate as soon as it passes the size cap, not only on the daily tick")
	require.Contains(t, stanza, "rotate 7", "syslog should keep a bounded number of rotated files")
	require.Contains(t, stanza, "compress", "rotated syslog files should be compressed")
	require.NotContains(t, stanza, "delaycompress", "the first rotation must be compressed; delaycompress keeps a whole week of a flood uncompressed in syslog.1")
	require.Contains(t, stanza, "dateext", "dateext names keep the new policy from renaming over a legacy numbered syslog.1")
	require.Contains(t, stanza, "dateformat -%Y%m%d%H%M%S", "maxsize can rotate more than once a day, so dateext names need a time component")
	require.Contains(t, stanza, "/usr/lib/rsyslog/rsyslog-rotate", "rsyslog must reopen its log after rotation")
	for _, path := range []string{"/var/log/mail.log", "/var/log/kern.log", "/var/log/auth.log", "/var/log/user.log", "/var/log/cron.log"} {
		require.Contains(t, policy, path+"\n", "the rewritten policy should keep rotating stock rsyslog output %s", path)
	}

	timer := h.read(t, "etc/systemd/system/logrotate.timer.d/143-hourly.conf")
	require.Contains(t, timer, "OnCalendar=\nOnCalendar=hourly", "the drop-in should reset the stock daily schedule and run logrotate hourly")

	rsyslogConf := h.read(t, "etc/rsyslog.conf")
	require.Contains(t, rsyslogConf, `module(load="imuxsock" SysSock.RateLimit.Interval="30" SysSock.RateLimit.Burst="1000")`, "rsyslog should rate-limit each process on the system socket journald forwards to")
	require.NotContains(t, rsyslogConf, "module(load=\"imuxsock\") #", "the stock imuxsock load line should be replaced, not duplicated")
	require.Contains(t, rsyslogConf, `module(load="imklog" permitnonkernelfacility="on")`, "other rsyslog.conf lines should be preserved")

	calls := h.callLog(t)
	require.Contains(t, calls, "systemctl daemon-reload", "the timer drop-in needs a daemon-reload")
	require.Contains(t, calls, "systemctl restart logrotate.timer", "the timer should be restarted so the hourly schedule takes effect")
	require.Contains(t, calls, "rsyslogd -N1 -f", "the rate-limited rsyslog.conf should be validated before it goes live")
	require.Contains(t, calls, "systemctl restart rsyslog", "imuxsock module parameters only take effect on an rsyslog restart")
	require.NotContains(t, calls, "docker", "bounding host syslog must never touch docker")
	require.NotContains(t, calls, "restart docker", "bounding host syslog must never restart docker")
	require.Empty(t, h.stagedFiles(t), "staged files should be renamed into place or removed")

	// Second run: steady state must change nothing and restart nothing.
	require.NoError(t, os.Remove(h.calls), "test should reset the fake call log")
	output, err = h.run(t)
	require.NoError(t, err, "second run should succeed: %s", output)
	require.Equal(t, policy, h.read(t, "etc/logrotate.d/rsyslog"), "second run should leave the logrotate policy untouched")
	require.Equal(t, rsyslogConf, h.read(t, "etc/rsyslog.conf"), "second run should leave rsyslog.conf untouched")
	calls = h.callLog(t)
	require.NotContains(t, calls, "daemon-reload", "steady-state deploys should not reload systemd")
	require.NotContains(t, calls, "restart", "steady-state deploys should not restart any service")
	require.Empty(t, h.stagedFiles(t), "an unchanged run should not leave staged files behind")
}

func TestInstallSyslogLimitsRestoresPolicyLogrotateRejects(t *testing.T) {
	t.Parallel()

	h := newSyslogLimitsHost(t)
	output, err := h.run(t, "FAKE_LOGROTATE_REJECT=1")
	require.Error(t, err, "a rejected policy should be reported as a failure: %s", output)
	require.Contains(t, output, "duplicate log entry for /var/log/messages", "the new logrotate errors should be printed for the operator")
	require.Equal(t, stockRsyslogLogrotate, h.read(t, "etc/logrotate.d/rsyslog"), "a policy logrotate rejects must not stay live, because logrotate would then skip the whole file")
	require.Contains(t, h.read(t, "etc/rsyslog.conf"), "SysSock.RateLimit.Burst", "a logrotate failure should not stop the independent rate limit")
	require.Empty(t, h.stagedFiles(t), "rollback should not leave staged or backup files that logrotate or rsyslog could read")
}

// A config that never went live must not stay on disk: the next run would see
// no difference and never retry.
func TestInstallSyslogLimitsRollsBackWhenAReloadFails(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		failing     string
		rolledBack  func(t *testing.T, h syslogLimitsHost)
		appliedNext func(t *testing.T, h syslogLimitsHost)
	}{
		{
			name:    "rsyslog restart",
			failing: "restart rsyslog",
			rolledBack: func(t *testing.T, h syslogLimitsHost) {
				require.Equal(t, stockRsyslogConf, h.read(t, "etc/rsyslog.conf"), "rsyslog.conf should be restored when rsyslog cannot restart with the rate limit")
				require.Equal(t, 2, strings.Count(h.callLog(t), "systemctl restart rsyslog"), "rsyslog should be restarted again on the restored config")
			},
			appliedNext: func(t *testing.T, h syslogLimitsHost) {
				require.Contains(t, h.read(t, "etc/rsyslog.conf"), "SysSock.RateLimit.Burst", "the next run should retry the rate limit")
			},
		},
		{
			name:    "systemd reload",
			failing: "daemon-reload",
			rolledBack: func(t *testing.T, h syslogLimitsHost) {
				require.NoFileExists(t, filepath.Join(h.root, "etc/systemd/system/logrotate.timer.d/143-hourly.conf"), "the timer drop-in should be removed when systemd cannot load it")
			},
			appliedNext: func(t *testing.T, h syslogLimitsHost) {
				require.FileExists(t, filepath.Join(h.root, "etc/systemd/system/logrotate.timer.d/143-hourly.conf"), "the next run should retry the hourly timer")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := newSyslogLimitsHost(t)
			output, err := h.run(t, "FAKE_FAIL_SYSTEMCTL="+tc.failing)
			require.Error(t, err, "a failed %s should be reported: %s", tc.failing, output)
			tc.rolledBack(t, h)
			require.Contains(t, h.read(t, "etc/logrotate.d/rsyslog"), "maxsize 256M", "the size cap does not depend on %s and should still be installed", tc.failing)
			require.Empty(t, h.stagedFiles(t), "rollback should not leave staged or backup files behind")

			output, err = h.run(t)
			require.NoError(t, err, "the next run should succeed once %s works: %s", tc.failing, output)
			tc.appliedNext(t, h)
		})
	}
}

func TestInstallSyslogLimitsLeavesPolicyWhenStagingFails(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	h := newSyslogLimitsHost(t)
	logrotateDir := filepath.Join(h.root, "etc/logrotate.d")
	require.NoError(t, os.Chmod(logrotateDir, 0o555), "test should make logrotate.d read-only")
	t.Cleanup(func() { _ = os.Chmod(logrotateDir, 0o755) })

	output, err := h.run(t)
	require.Error(t, err, "a failed write should be reported: %s", output)
	require.Equal(t, stockRsyslogLogrotate, h.read(t, "etc/logrotate.d/rsyslog"), "a failed write must leave the live policy untouched")
}

func TestInstallSyslogLimitsLeavesHandTunedConfigAlone(t *testing.T) {
	t.Parallel()

	h := newSyslogLimitsHost(t)
	custom := "module(load=\"imuxsock\" SysSock.Annotate=\"on\")\n$IncludeConfig /etc/rsyslog.d/*.conf\n"
	h.write(t, "etc/rsyslog.conf", custom, 0o644)

	output, err := h.run(t, "FAKE_NO_LOGROTATE_TIMER=1")
	require.Error(t, err, "skipped pieces should be reported as a failure: %s", output)
	require.Equal(t, custom, h.read(t, "etc/rsyslog.conf"), "custom imuxsock settings should be left alone")
	require.NoFileExists(t, filepath.Join(h.root, "etc/systemd/system/logrotate.timer.d/143-hourly.conf"), "no timer drop-in without a logrotate.timer unit")
	require.Contains(t, h.read(t, "etc/logrotate.d/rsyslog"), "maxsize 256M", "the size cap should still be installed when other pieces are skipped")
	require.NotContains(t, h.callLog(t), "restart", "skipped pieces should not restart anything")
}

func TestInstallSyslogLimitsIsNoopWithoutRsyslog(t *testing.T) {
	t.Parallel()

	h := newSyslogLimitsHost(t)
	require.NoError(t, os.Remove(filepath.Join(h.root, "etc/rsyslog.conf")), "test should remove rsyslog.conf")
	require.NoError(t, os.Remove(filepath.Join(h.bin, "rsyslogd")), "test should remove the fake rsyslogd")

	output, err := h.run(t)
	require.NoError(t, err, "a host without rsyslog has no /var/log/syslog to bound: %s", output)
	require.Equal(t, stockRsyslogLogrotate, h.read(t, "etc/logrotate.d/rsyslog"), "nothing should change without rsyslog")
	require.Empty(t, h.callLog(t), "nothing should run without rsyslog")
}

// TestSyslogPolicyKeepsLegacySyslog1 rotates with the real logrotate. The
// stock delaycompress policy left an uncompressed syslog.1; a numbered
// compress policy would rename the live file over it on its first run, which
// deletes it. Removing that file is an operator decision, not a deploy side
// effect.
func TestSyslogPolicyKeepsLegacySyslog1(t *testing.T) {
	t.Parallel()

	logrotate, err := exec.LookPath("logrotate")
	if err != nil {
		logrotate = "/usr/sbin/logrotate"
		if _, statErr := os.Stat(logrotate); statErr != nil {
			t.Skip("logrotate is not installed")
		}
	}

	h := newSyslogLimitsHost(t)
	output, err := h.run(t)
	require.NoError(t, err, "test should generate the policy: %s", output)
	stanza := syslogStanza(t, h.read(t, "etc/logrotate.d/rsyslog"))

	logDir := t.TempDir()
	stanza = strings.Replace(stanza, "/var/log/syslog", filepath.Join(logDir, "syslog"), 1)
	stanza = strings.Replace(stanza, "/usr/lib/rsyslog/rsyslog-rotate", "true", 1)
	conf := filepath.Join(t.TempDir(), "syslog.conf")
	require.NoError(t, os.WriteFile(conf, []byte(stanza+"\n"), 0o644), "test should write the rotation config")
	require.NoError(t, os.WriteFile(filepath.Join(logDir, "syslog"), []byte("live line\n"), 0o644), "test should write the live log")
	require.NoError(t, os.WriteFile(filepath.Join(logDir, "syslog.1"), []byte("legacy uncompressed rotation\n"), 0o644), "test should write the legacy syslog.1")

	cmd := exec.Command(logrotate, "--force", "--state", filepath.Join(logDir, "state"), conf)
	output2, err := cmd.CombinedOutput()
	require.NoError(t, err, "logrotate should rotate with the generated policy: %s", output2)

	legacy, err := os.ReadFile(filepath.Join(logDir, "syslog.1"))
	require.NoError(t, err, "the legacy syslog.1 should still exist after rotation")
	require.Equal(t, "legacy uncompressed rotation\n", string(legacy), "rotation must not overwrite the legacy syslog.1")
	rotated, err := filepath.Glob(filepath.Join(logDir, "syslog-*.gz"))
	require.NoError(t, err, "test should glob rotated files")
	require.Len(t, rotated, 1, "the live file should rotate straight to a compressed dateext file")
}

func TestHostSyslogLimitsAreWiredIntoWorkerProvisioningAndDeploys(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile("scripts/install-syslog-limits.sh")
	require.NoError(t, err, "test should read install-syslog-limits.sh")
	require.NotContains(t, string(script), "restart docker", "the syslog helper runs on routine deploys, so it must never restart docker")

	logRotation, err := os.ReadFile("scripts/install-log-rotation.sh")
	require.NoError(t, err, "test should read install-log-rotation.sh")
	logRotationText := string(logRotation)
	helperCall := strings.Index(logRotationText, `bash "$SYSLOG_LIMITS"`)
	require.NotEqual(t, -1, helperCall, "install-log-rotation.sh --host-syslog should run the sibling syslog helper; it is the sudo entry point existing hosts already allow")
	earlyExit := strings.Index(logRotationText, "skipping docker restart")
	require.NotEqual(t, -1, earlyExit, "install-log-rotation.sh should keep its steady-state early exit")
	require.Less(t, helperCall, earlyExit, "the syslog helper must run before the daemon.json early exit, or steady-state deploys never apply it")
	require.Contains(t, logRotationText, `elif ! bash "$SYSLOG_LIMITS"; then`, "a syslog helper failure should warn without blocking the daemon.json update")

	deploy, err := os.ReadFile("scripts/deploy.sh")
	require.NoError(t, err, "test should read deploy.sh")
	deployText := string(deploy)
	require.Contains(t, deployText, `LOG_ROTATION_HOST_SYSLOG_ARG=" --host-syslog"`, "worker deploys should ask install-log-rotation.sh to bound host syslog")
	require.Contains(t, deployText, "install-log-rotation.sh $LOG_MAX_SIZE $LOG_MAX_FILE$LOG_ROTATION_HOST_SYSLOG_ARG", "the deploy+sudo log rotation call should pass the worker syslog flag")
	require.Contains(t, deployText, "install-syslog-limits.sh.new", "deploy.sh should stage the syslog helper as .new before renaming it into place")
	require.Contains(t, deployText, "mv /opt/143/deploy/scripts/install-syslog-limits.sh.new /opt/143/deploy/scripts/install-syslog-limits.sh", "deploy.sh should atomically rename the staged syslog helper")
	dockerDaemonFiles := extractFingerprintListVar(t, deployText, "WORKER_DOCKER_DAEMON_FINGERPRINT_FILES")
	require.NotContains(t, dockerDaemonFiles, "install-syslog-limits.sh", "the syslog helper never restarts docker, so later policy changes should roll out on routine deploys instead of forcing maintenance")

	provision, err := os.ReadFile("scripts/provision.sh")
	require.NoError(t, err, "test should read provision.sh")
	require.Contains(t, string(provision), `root@"$HOST" "/opt/143/deploy/scripts/install-syslog-limits.sh"`, "worker provisioning should bound host syslog")

	cloudInit, err := os.ReadFile("cloud-init/worker.yml")
	require.NoError(t, err, "test should read worker cloud-init")
	cloudInitText := string(cloudInit)
	install := strings.Index(cloudInitText, "- bash /opt/143/deploy/scripts/install-syslog-limits.sh")
	require.NotEqual(t, -1, install, "worker cloud-init should bound host syslog on first boot")
	require.Less(t, strings.Index(cloudInitText, "cp -r /tmp/143-repo/deploy /opt/143/deploy"), install, "cloud-init should run the helper after copying deploy scripts")
	require.Less(t, install, strings.Index(cloudInitText, "docker compose -f docker-compose.worker.yml up"), "cloud-init should bound syslog before the worker starts")
}
