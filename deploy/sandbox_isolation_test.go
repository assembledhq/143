package deploy_test

import (
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The sandbox bridge isolation scripts mutate host netfilter state, so these
// tests run them against fakes for docker, iptables, iptables-restore,
// ip6tables, modprobe, sysctl and netfilter-persistent placed first on PATH.
// The fakes keep chain contents in files, which lets the tests assert the
// final rule order and that reruns are idempotent.

const fakeDockerScript = `#!/usr/bin/env bash
set -euo pipefail
echo "docker $*" >> "$FAKE_LOG"
if [ "$1" = "network" ] && [ "$2" = "inspect" ]; then
  dir="$FAKE_DOCKER/networks/$3"
  shift 3
  [ -d "$dir" ] || exit 1
  if [ "$#" -eq 0 ]; then echo '[]'; exit 0; fi
  [ "$1" = "-f" ] || exit 2
  case "$2" in
    *IPAM.Config*Gateway*) if [ -f "$dir/gateway" ]; then cat "$dir/gateway"; fi ;;
    *IPAM.Config*) cat "$dir/subnet" ;;
    *.Containers*) if [ -f "$dir/members" ]; then cat "$dir/members"; fi ;;
    *bridge.name*) echo "<no value>" ;;
    '{{.Id}}') cat "$dir/id" ;;
    *) exit 3 ;;
  esac
  exit 0
fi
if [ "$1" = "info" ]; then
  echo "${FAKE_DOCKER_FIREWALL_BACKEND:-iptables}"
  exit 0
fi
if [ "$1" = "version" ]; then
  echo "${FAKE_DOCKER_VERSION:-29.0.0}"
  exit 0
fi
if [ "$1" = "inspect" ]; then
  if [ "${FAKE_DOCKER_INSPECT_FAIL:-}" = "1" ]; then exit 1; fi
  shift
  [ "$1" = "-f" ] || exit 2
  shift
  rc=0
  fmt="$1"
  shift
  for id in "$@"; do
    if [[ "$fmt" == *egress_hosts* ]] && [ -f "$FAKE_DOCKER/containers/$id" ]; then
      cat "$FAKE_DOCKER/containers/$id.egress"
    elif [ -f "$FAKE_DOCKER/containers/$id" ]; then
      cat "$FAKE_DOCKER/containers/$id"
    else
      echo "error: no such object: $id" >&2
      rc=1
    fi
  done
  exit "$rc"
fi
exit 4
`

// Shared by the iptables fakes: delete the first exact match of $2 from file
// $1, or insert $3 at 1-based position $2 of file $1.
const fakeNetfilterLib = `
nf_delete() {
  local file="$1" rule="$2"
  touch "$file"
  awk -v r="$rule" '!done && $0 == r { done = 1; next } { print } END { exit done ? 0 : 1 }' "$file" > "$file.tmp" || { rm -f "$file.tmp"; echo "fake: no rule to delete: $rule" >&2; exit 7; }
  mv "$file.tmp" "$file"
}
nf_insert() {
  local file="$1" pos="$2" rule="$3"
  touch "$file"
  awk -v r="$rule" -v p="$pos" 'NR == p { print r; ins = 1 } { print } END { if (!ins) print r }' "$file" > "$file.tmp"
  mv "$file.tmp" "$file"
}
`

const fakeIptablesScript = `#!/usr/bin/env bash
set -euo pipefail
` + fakeNetfilterLib + `
echo "iptables $*" >> "$FAKE_LOG"
chains="$FAKE_NF/v4"
if [ "$1" = "-t" ]; then
  [ "$2" = filter ] || chains="$FAKE_NF/v4-$2"
  shift 2
fi
mkdir -p "$chains"
# Built-in chains always exist.
touch "$chains/FORWARD" "$chains/INPUT" "$chains/PREROUTING"
case "$1" in
  -N) if [ -e "$chains/$2" ]; then exit 1; fi; : > "$chains/$2" ;;
  -F) [ -e "$chains/$2" ] || exit 1; : > "$chains/$2" ;;
  -C)
    chain="$2"; shift 2
    # FAKE_FORWARD_BROKEN simulates a host where nothing hooks DOCKER-USER.
    if [ "$chain" = FORWARD ] && [ "${FAKE_FORWARD_BROKEN:-}" = 1 ]; then exit 1; fi
    grep -Fxq -- "$*" "$chains/$chain"
    ;;
  -D)
    chain="$2"; shift 2
    if [ "$chain" = FORWARD ] && [ "${FAKE_FORWARD_BROKEN:-}" = 1 ]; then exit 1; fi
    nf_delete "$chains/$chain" "$*"
    ;;
  -I)
    chain="$2"; pos="$3"; shift 3
    if [ "$chain" = FORWARD ] && [ "${FAKE_FORWARD_BROKEN:-}" = 1 ]; then exit 0; fi
    nf_insert "$chains/$chain" "$pos" "$*"
    ;;
  -S)
    [ -e "$chains/$2" ] || exit 1
    echo "-N $2"
    while IFS= read -r rule; do echo "-A $2 $rule"; done < "$chains/$2"
    ;;
  *) exit 5 ;;
esac
`

const fakeIP6tablesScript = `#!/usr/bin/env bash
set -euo pipefail
` + fakeNetfilterLib + `
echo "ip6tables $*" >> "$FAKE_LOG"
chains="$FAKE_NF/v6"
mkdir -p "$chains"
case "$1" in
  -S)
    touch "$chains/$2"
    echo "-P $2 DROP"
    while IFS= read -r rule; do echo "-A $2 $rule"; done < "$chains/$2"
    ;;
  -D) chain="$2"; shift 2; nf_delete "$chains/$chain" "$*" ;;
  -I) chain="$2"; pos="$3"; shift 3; nf_insert "$chains/$chain" "$pos" "$*" ;;
  *) exit 5 ;;
esac
`

const fakeIptablesRestoreScript = `#!/usr/bin/env bash
set -euo pipefail
` + fakeNetfilterLib + `
[ "${1:-}" = "--noflush" ] || { echo "fake: iptables-restore must run with --noflush" >&2; exit 6; }
chains="$FAKE_NF/v4"
mkdir -p "$chains" "$FAKE_NF/restores"
payload="$(cat)"
n=$(( $(find "$FAKE_NF/restores" -type f | wc -l) + 1 ))
printf '%s\n' "$payload" > "$FAKE_NF/restores/$n"
echo "iptables-restore #$n" >> "$FAKE_LOG"
while IFS= read -r line; do
  case "$line" in
    "-D FORWARD "*|"-I FORWARD "*)
      # FAKE_FORWARD_BROKEN: nothing can hook DOCKER-USER on this host.
      if [ "${FAKE_FORWARD_BROKEN:-}" = 1 ]; then continue; fi
      ;;
  esac
  case "$line" in
    '*filter') chains="$FAKE_NF/v4"; mkdir -p "$chains" ;;
    '*nat') chains="$FAKE_NF/v4-nat"; mkdir -p "$chains" ;;
    COMMIT|'') ;;
    :*) chain="${line#:}"; chain="${chain%% *}"; : > "$chains/$chain" ;;
    "-A "*) rest="${line#-A }"; chain="${rest%% *}"; echo "${rest#* }" >> "$chains/$chain" ;;
    "-D "*) rest="${line#-D }"; chain="${rest%% *}"; nf_delete "$chains/$chain" "${rest#* }" ;;
    "-I "*) rest="${line#-I }"; chain="${rest%% *}"; rest="${rest#* }"; pos="${rest%% *}"; nf_insert "$chains/$chain" "$pos" "${rest#* }" ;;
    *) echo "fake: unexpected restore line: $line" >&2; exit 8 ;;
  esac
done <<< "$payload"
`

const fakeSysctlScript = `#!/usr/bin/env bash
set -euo pipefail
echo "sysctl $*" >> "$FAKE_LOG"
for arg in "$@"; do
  case "$arg" in
    net.bridge.*=*)
      key="${arg%%=*}"; key="${key#net.bridge.}"
      if [ "${FAKE_SYSCTL_BROKEN:-}" != "1" ]; then
        mkdir -p "$FAKE_BR_DIR"
        echo "${arg#*=}" > "$FAKE_BR_DIR/$key"
      fi
      ;;
  esac
done
`

// fakeSSScript prints listening sockets from FAKE_SS_LISTEN ("addr:port ...",
// or "addr:port=process" for a socket ss -p shows an owner for) in the column
// layout of ss -Hltnp.
const fakeSSScript = `#!/usr/bin/env bash
for a in ${FAKE_SS_LISTEN:-}; do
  addr="${a%%=*}" proc=""
  [ "$addr" = "$a" ] || proc="users:((\"${a#*=}\",pid=1,fd=3))"
  echo "LISTEN 0 4096 $addr 0.0.0.0:* $proc"
done
`

const fakeLogOnlyScript = `#!/usr/bin/env bash
echo "$(basename "$0") $*" >> "$FAKE_LOG"
`

type sandboxNetFixture struct {
	t       *testing.T
	root    string
	bin     string
	env     []string
	logPath string
}

type fakeContainer struct {
	id, name, composeService, sandboxSession, infraSession, infraSandbox string
	// org is the sandbox's or infrastructure's organization label; purpose is
	// the sandbox purpose; previewID is the infrastructure's preview id.
	org, purpose, previewID       string
	sandbox, legacySandbox, infra bool
	// egressHosts is the com.assembledhq.143.egress_hosts label.
	egressHosts string
}

func newSandboxNetFixture(t *testing.T) *sandboxNetFixture {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	require.NoError(t, os.MkdirAll(bin, 0o755), "fixture should create the fake bin dir")
	for name, body := range map[string]string{
		"docker":           fakeDockerScript,
		"iptables":         fakeIptablesScript,
		"ip6tables":        fakeIP6tablesScript,
		"iptables-restore": fakeIptablesRestoreScript,
		"ip6tables-restore": strings.NewReplacer(
			`"$FAKE_NF/v4"`, `"$FAKE_NF/v6"`,
			`$FAKE_NF/restores`, `$FAKE_NF/restores6`,
			`echo "iptables-restore #$n"`, `echo "ip6tables-restore #$n"`,
		).Replace(fakeIptablesRestoreScript),
		"sysctl":               fakeSysctlScript,
		"ss":                   fakeSSScript,
		"modprobe":             fakeLogOnlyScript,
		"netfilter-persistent": fakeLogOnlyScript,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755), "fixture should write fake %s", name)
	}
	f := &sandboxNetFixture{t: t, root: root, bin: bin, logPath: filepath.Join(root, "calls.log")}
	f.env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_LOG="+f.logPath,
		"FAKE_DOCKER="+filepath.Join(root, "docker"),
		"FAKE_NF="+filepath.Join(root, "nf"),
		"FAKE_BR_DIR="+filepath.Join(root, "proc-bridge"),
		"BR_NETFILTER_SYSCTL_DIR="+filepath.Join(root, "proc-bridge"),
		"MODULES_LOAD_FILE="+filepath.Join(root, "etc", "modules-load.d", "143-br-netfilter.conf"),
		"SYSCTL_FILE="+filepath.Join(root, "etc", "sysctl.d", "90-143-bridge-netfilter.conf"),
		"NETPOLICY_STATE_DIR="+filepath.Join(root, "run"),
		"FIREWALL_STATE_DIR="+filepath.Join(root, "etc", "143", "sandbox-firewall"),
		"FIREWALL_LOCK_FILE="+filepath.Join(root, "sandbox-firewall.lock"),
		"NETPOLICY_LOCK_FILE="+filepath.Join(root, "sandbox-netpolicy.lock"),
		"SAVED_RULES_V4="+filepath.Join(root, "etc", "iptables", "rules.v4"),
		"EGRESS_MODE_FILE="+filepath.Join(root, "etc", "143", "sandbox-egress", "mode"),
		"EGRESS_CLIENTS_FILE="+filepath.Join(root, "run", "sandbox-egress", "clients.tsv"),
	)
	return f
}

func (f *sandboxNetFixture) write(rel, content string) {
	f.t.Helper()
	path := filepath.Join(f.root, rel)
	require.NoError(f.t, os.MkdirAll(filepath.Dir(path), 0o755), "fixture should create %s", filepath.Dir(rel))
	require.NoError(f.t, os.WriteFile(path, []byte(content), 0o644), "fixture should write %s", rel)
}

func (f *sandboxNetFixture) addNetwork(name, subnet, id string, members map[string]string) {
	f.t.Helper()
	f.write(filepath.Join("docker", "networks", name, "subnet"), subnet+"\n")
	f.write(filepath.Join("docker", "networks", name, "id"), id+"\n")
	var b strings.Builder
	for cid, ip := range members {
		mac := macFor(ip)
		if strings.HasPrefix(cid, "nomac") {
			mac = "" // endpoint without a MAC address
		}
		b.WriteString(strings.TrimSpace(cid+" "+ip+"/24 "+mac) + "\n")
	}
	f.write(filepath.Join("docker", "networks", name, "members"), b.String())
}

// addContainer writes the line `docker inspect -f "$(inspect_format)"`
// would print, with "<no value>" for unset labels like real Docker.
func (f *sandboxNetFixture) addContainer(c fakeContainer) {
	f.t.Helper()
	label := func(v string) string {
		if v == "" {
			return "<no value>"
		}
		return v
	}
	managed, typ, legacy, infraManaged := "", "", "", ""
	if c.sandbox {
		managed, typ = "true", "sandbox"
	}
	if c.legacySandbox {
		legacy = "true"
	}
	if c.infra {
		infraManaged = "v1"
	}
	fields := []string{
		c.id, "/" + c.name, label(c.composeService), label(managed), label(typ), label(legacy),
		label(c.sandboxSession), label(""), label(infraManaged), label(c.infraSession), label(c.infraSandbox),
	}
	sandboxOrg, sandboxOrgLegacy, infraOrg := "", "", ""
	switch {
	case c.infra:
		infraOrg = c.org
	case c.legacySandbox:
		sandboxOrgLegacy = c.org
	default:
		sandboxOrg = c.org
	}
	fields = append(fields,
		label(sandboxOrg), label(sandboxOrgLegacy), label(c.purpose), label(""), label(infraOrg), label(c.previewID),
	)
	f.write(filepath.Join("docker", "containers", c.id), strings.Join(fields, "|")+"\n")
	// What render_clients' docker inspect format prints.
	f.write(filepath.Join("docker", "containers", c.id+".egress"), strings.Join([]string{c.id, label(sandboxOrg), label(sandboxOrgLegacy), label(c.egressHosts)}, "|")+"\n")
}

func (f *sandboxNetFixture) setChain(family, chain string, rules ...string) {
	f.t.Helper()
	content := strings.Join(rules, "\n")
	if content != "" {
		content += "\n"
	}
	f.write(filepath.Join("nf", family, chain), content)
}

func (f *sandboxNetFixture) chain(family, chain string) []string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, "nf", family, chain))
	require.NoError(f.t, err, "fake netfilter chain %s/%s should exist", family, chain)
	text := strings.TrimSpace(string(data))
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func (f *sandboxNetFixture) run(script string, extraEnv []string, args ...string) (string, error) {
	f.t.Helper()
	bash, err := exec.LookPath("bash")
	require.NoError(f.t, err, "bash should be available to run deploy scripts")
	abs, err := filepath.Abs(filepath.Join("scripts", script))
	require.NoError(f.t, err, "test should resolve %s", script)
	cmd := exec.Command(bash, append([]string{abs}, args...)...)
	cmd.Env = append(append([]string{}, f.env...), extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (f *sandboxNetFixture) calls() []string {
	f.t.Helper()
	data, err := os.ReadFile(f.logPath)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(f.t, err, "test should read the fake call log")
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func indexOfCall(calls []string, prefix string) int {
	for i, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

func sandboxChainBase(t *testing.T, network string) string {
	t.Helper()
	out, err := exec.Command("bash", "-c", `printf '143SBX-%s' "$(printf '%s' "$1" | cksum | awk '{print $1}')"`, "_", network).Output()
	require.NoError(t, err, "test should compute the chain name")
	return string(out)
}

const (
	nilUUID         = "00000000-0000-0000-0000-000000000000"
	sandboxNet      = "143-sandbox"
	staticEgressNet = "143-sandbox-static-egress"
	sandboxNetID    = "aaaaaaaaaaaa1111111111111111111111111111111111111111111111111111"
	staticNetID     = "bbbbbbbbbbbb2222222222222222222222222222222222222222222222222222"
)

func expectedDockerUserRules(network, subnet, bridge, chain string) []string {
	tag := "143-sandbox-egress-" + network
	rules := []string{"-i " + bridge + " -o " + bridge + " -m comment --comment " + tag + " -j " + chain}
	for _, dest := range []string{"169.254.0.0/16", "100.64.0.0/10", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"} {
		rules = append(rules, "-s "+subnet+" -d "+dest+" -m comment --comment "+tag+" -j DROP")
	}
	rules = append(rules, "-s "+subnet+" ! -o "+bridge+" -m comment --comment "+tag+" -j "+chain+"-E")
	return rules
}

// macFor gives each fake endpoint a stable MAC derived from its address, the
// way older Docker releases did.
func macFor(ip string) string {
	addr := netip.MustParseAddr(ip).As4()
	return fmt.Sprintf("02:42:%02x:%02x:%02x:%02x", addr[0], addr[1], addr[2], addr[3])
}

// trustedRules is the allow-list entry for a control-plane source: it may open
// connections to anything, and only replies may come back to it.
func trustedRules(ip string) []string {
	return []string{
		"-s " + ip + "/32 -m mac --mac-source " + macFor(ip) + " -m comment --comment 143-netpolicy-trusted -j ACCEPT",
		"-d " + ip + "/32 -m conntrack --ctstate RELATED,ESTABLISHED --ctdir REPLY -m comment --comment 143-netpolicy-trusted -j ACCEPT",
	}
}

// pairRules is the allow-list entry for sandbox -> its own preview
// infrastructure, plus replies from that infrastructure container.
func pairRules(sandboxIP, infraIP string) []string {
	return []string{
		"-s " + sandboxIP + "/32 -d " + infraIP + "/32 -m mac --mac-source " + macFor(sandboxIP) + " -m comment --comment 143-netpolicy-preview -j ACCEPT",
		"-s " + infraIP + "/32 -d " + sandboxIP + "/32 -m mac --mac-source " + macFor(infraIP) + " -m conntrack --ctstate RELATED,ESTABLISHED --ctdir REPLY -m comment --comment 143-netpolicy-preview -j ACCEPT",
	}
}

func concatRules(groups ...[]string) []string {
	var out []string
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

func expectedIsolationChain(network, dnsIP, allowChain string) []string {
	tag := "143-sandbox-egress-" + network
	return []string{
		"-d " + dnsIP + "/32 -p udp -m udp --dport 53 -m comment --comment " + tag + " -j ACCEPT",
		"-d " + dnsIP + "/32 -p tcp -m tcp --dport 53 -m comment --comment " + tag + " -j ACCEPT",
		"-s " + dnsIP + "/32 -p udp -m udp --sport 53 -m conntrack --ctstate RELATED,ESTABLISHED --ctdir REPLY -m comment --comment " + tag + " -j ACCEPT",
		"-s " + dnsIP + "/32 -p tcp -m tcp --sport 53 -m conntrack --ctstate RELATED,ESTABLISHED --ctdir REPLY -m comment --comment " + tag + " -j ACCEPT",
		"-m comment --comment " + tag + " -j " + allowChain,
		"-m comment --comment " + tag + " -j DROP",
	}
}

// TestSandboxFirewallEnforcesIntraBridgeIsolation runs sandbox-firewall.sh
// the way reconcile-worker-host.sh does (sandbox bridge, then static-egress
// bridge), twice, starting from a host that still has the pre-VIR-260
// blanket same-subnet RETURN rules. It checks the final DOCKER-USER order,
// the isolation chains, the allow-list, the IPv6 drop and br_netfilter.
func TestSandboxFirewallEnforcesIntraBridgeIsolation(t *testing.T) {
	t.Parallel()

	f := newSandboxNetFixture(t)
	f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, map[string]string{
		"worker1": "172.30.0.3", "sbxA": "172.30.0.10", "dbA": "172.30.0.11", "dns": "172.30.0.2",
	})
	f.addNetwork(staticEgressNet, "172.31.0.0/24", staticNetID, map[string]string{
		"worker1": "172.31.0.3", "sbxS": "172.31.0.10",
	})
	f.addContainer(fakeContainer{id: "worker1", name: "143-worker-1", composeService: "worker"})
	f.addContainer(fakeContainer{id: "dns", name: "143-sandbox-dns-1", composeService: "sandbox-dns"})
	f.addContainer(fakeContainer{id: "sbxA", name: "sbx-a", sandbox: true, sandboxSession: "session-a"})
	f.addContainer(fakeContainer{id: "dbA", name: "preview-db-a", infra: true, infraSession: "session-a", infraSandbox: "sbxA"})
	f.addContainer(fakeContainer{id: "sbxS", name: "sbx-s", sandbox: true, sandboxSession: "session-s"})

	sandboxTag := "143-sandbox-egress-" + sandboxNet
	staticTag := "143-sandbox-egress-" + staticEgressNet
	f.setChain("v4", "DOCKER-USER",
		"-s 172.31.0.0/24 -d 172.31.0.0/24 -m comment --comment "+staticTag+" -j RETURN",
		"-s 172.31.0.0/24 -d 10.0.0.0/8 -m comment --comment "+staticTag+" -j DROP",
		"-s 172.30.0.0/24 -d 172.30.0.0/24 -m comment --comment "+sandboxTag+" -j RETURN",
		"-s 172.30.0.0/24 -d 10.0.0.0/8 -m comment --comment "+sandboxTag+" -j DROP",
		"-j RETURN",
	)

	sandboxChain := sandboxChainBase(t, sandboxNet)
	staticChain := sandboxChainBase(t, staticEgressNet)
	require.NotEqual(t, sandboxChain, staticChain, "each bridge needs its own isolation chain")
	require.LessOrEqual(t, len(staticChain+"-A"), 28, "iptables chain names are limited to 28 characters")

	for run := 1; run <= 2; run++ {
		out, err := f.run("sandbox-firewall.sh", nil, sandboxNet)
		require.NoError(t, err, "run %d: firewall should apply to %s: %s", run, sandboxNet, out)
		if run == 1 {
			// Only the sandbox bridge has been converted; its legacy RETURN
			// must be gone while the static-egress bridge's rules (whose tag
			// has the sandbox tag as a prefix) must be untouched.
			userRules := f.chain("v4", "DOCKER-USER")
			require.Contains(t, userRules, "-s 172.31.0.0/24 -d 172.31.0.0/24 -m comment --comment "+staticTag+" -j RETURN", "converting one bridge must not delete another bridge's rules")
			require.NotContains(t, userRules, "-s 172.30.0.0/24 -d 172.30.0.0/24 -m comment --comment "+sandboxTag+" -j RETURN", "the blanket same-subnet RETURN must be removed")
		}
		out, err = f.run("sandbox-firewall.sh", nil, staticEgressNet)
		require.NoError(t, err, "run %d: firewall should apply to %s: %s", run, staticEgressNet, out)

		expected := append(expectedDockerUserRules(staticEgressNet, "172.31.0.0/24", "br-bbbbbbbbbbbb", staticChain),
			expectedDockerUserRules(sandboxNet, "172.30.0.0/24", "br-aaaaaaaaaaaa", sandboxChain)...)
		expected = append(expected, "-j RETURN")
		require.Equal(t, expected, f.chain("v4", "DOCKER-USER"), "run %d: DOCKER-USER should send same-bridge traffic (matched by bridge interface, so broadcast and multicast too) to the isolation chain before the private-range drops, with no legacy RETURN and no duplicates", run)
		require.Equal(t, []string{"-j DOCKER-USER"}, f.chain("v4", "FORWARD"), "run %d: FORWARD should jump to DOCKER-USER exactly once so the isolation chain is reachable", run)

		require.Equal(t, expectedIsolationChain(sandboxNet, "172.30.0.2", sandboxChain+"-A"), f.chain("v4", sandboxChain), "run %d: sandbox bridge isolation chain should allow replies and DNS, consult the allow-list, then drop", run)
		require.Equal(t, expectedIsolationChain(staticEgressNet, "172.31.0.2", staticChain+"-A"), f.chain("v4", staticChain), "run %d: static-egress isolation chain should use that bridge's DNS address", run)

		require.ElementsMatch(t, concatRules(trustedRules("172.30.0.3"), pairRules("172.30.0.10", "172.30.0.11")),
			f.chain("v4", sandboxChain+"-A"), "run %d: allow-list should hold the worker and the sandbox's own preview database only", run)
		require.ElementsMatch(t, trustedRules("172.31.0.3"), f.chain("v4", staticChain+"-A"), "run %d: static-egress allow-list should only trust the worker", run)
		for _, rule := range f.chain("v4", sandboxChain) {
			if strings.Contains(rule, "ESTABLISHED") {
				require.Contains(t, rule, "--sport 53", "run %d: the only reply rule outside the allow-list should be DNS replies, so removing an allow entry cuts off its open connections", run)
			}
		}

		if run == 2 {
			for _, call := range f.calls() {
				require.False(t, strings.HasPrefix(call, "ip6tables -D") || strings.HasPrefix(call, "ip6tables -I"), "the IPv6 drop must be replaced inside one ip6tables-restore, never as separate commands (saw %q)", call)
			}
		}
		require.ElementsMatch(t, []string{
			"-i br-aaaaaaaaaaaa -o br-aaaaaaaaaaaa -m comment --comment " + sandboxTag + " -j DROP",
			"-i br-bbbbbbbbbbbb -o br-bbbbbbbbbbbb -m comment --comment " + staticTag + " -j DROP",
		}, f.chain("v6", "FORWARD"), "run %d: IPv6 between bridge ports should be dropped exactly once per bridge", run)
	}

	for _, key := range []string{"bridge-nf-call-iptables", "bridge-nf-call-ip6tables"} {
		data, err := os.ReadFile(filepath.Join(f.root, "proc-bridge", key))
		require.NoError(t, err, "firewall should set net.bridge.%s", key)
		require.Equal(t, "1", strings.TrimSpace(string(data)), "net.bridge.%s should be enabled", key)
	}
	modules, err := os.ReadFile(filepath.Join(f.root, "etc", "modules-load.d", "143-br-netfilter.conf"))
	require.NoError(t, err, "firewall should persist br_netfilter loading")
	require.Equal(t, "br_netfilter\n", string(modules), "br_netfilter should load at boot")
	sysctlConf, err := os.ReadFile(filepath.Join(f.root, "etc", "sysctl.d", "90-143-bridge-netfilter.conf"))
	require.NoError(t, err, "firewall should persist the bridge netfilter sysctls")
	require.Contains(t, string(sysctlConf), "net.bridge.bridge-nf-call-iptables = 1", "bridge netfilter sysctl should survive reboot")

	// Within one run: allow-list populated, then isolation swapped in, then
	// bridged traffic routed through iptables, then rules saved.
	calls := f.calls()
	first := calls[:indexOfCall(calls, "netfilter-persistent")+1]
	allowRestore := indexOfCall(first, "iptables-restore #1")
	isolationRestore := indexOfCall(first, "iptables-restore #2")
	modprobe := indexOfCall(first, "modprobe br_netfilter")
	require.NotEqual(t, -1, allowRestore, "firewall should populate the allow-list via sandbox-netpolicy.sh")
	require.Less(t, allowRestore, isolationRestore, "allow-list must be populated before default-deny is swapped in")
	require.Less(t, isolationRestore, modprobe, "br_netfilter must be enabled only after the isolation rules exist")
	require.Less(t, modprobe, indexOfCall(first, "netfilter-persistent save"), "rules should be saved after they are complete")
	f.write(filepath.Join("etc", "iptables", "rules.v4"), "*filter\n:"+sandboxChain+"-A - [0:0]\n-A "+sandboxChain+"-A -s 172.30.0.3/32 -j ACCEPT\n-A DOCKER-USER -j "+sandboxChain+"\nCOMMIT\n")
	out, err := f.run("sandbox-firewall.sh", nil, sandboxNet)
	require.NoError(t, err, "re-apply should succeed: %s", out)
	saved, err := os.ReadFile(filepath.Join(f.root, "etc", "iptables", "rules.v4"))
	require.NoError(t, err, "test should read the saved rules")
	require.Equal(t, "*filter\n:"+sandboxChain+"-A - [0:0]\n-A DOCKER-USER -j "+sandboxChain+"\nCOMMIT\n", string(saved), "saved rules should keep the empty allow-list chain but none of its live entries")

	restore, err := os.ReadFile(filepath.Join(f.root, "nf", "restores", "2"))
	require.NoError(t, err, "test should read the isolation restore payload")
	require.Contains(t, string(restore), "-D DOCKER-USER -s 172.30.0.0/24 -d 172.30.0.0/24 -m comment --comment "+sandboxTag+" -j RETURN", "the legacy RETURN should be removed in the same transaction that installs isolation")
}

func TestSandboxFirewallFailsClosed(t *testing.T) {
	t.Parallel()

	t.Run("br_netfilter not effective", func(t *testing.T) {
		t.Parallel()
		f := newSandboxNetFixture(t)
		f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, nil)
		out, err := f.run("sandbox-firewall.sh", []string{"FAKE_SYSCTL_BROKEN=1"}, sandboxNet)
		require.Error(t, err, "firewall must fail when bridged traffic would bypass iptables")
		require.Contains(t, out, "bridge-nf-call-iptables is not 1", "failure should explain that isolation is not enforced")
	})

	t.Run("allow-list reconciler missing", func(t *testing.T) {
		t.Parallel()
		f := newSandboxNetFixture(t)
		f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, nil)
		out, err := f.run("sandbox-firewall.sh", []string{"NETPOLICY_SCRIPT=" + filepath.Join(f.root, "missing.sh")}, sandboxNet)
		require.Error(t, err, "firewall must not enable default-deny without the allow-list reconciler")
		require.Contains(t, out, "is missing or not executable", "failure should name the missing reconciler")
		require.Equal(t, -1, indexOfCall(f.calls(), "iptables-restore"), "no rules should change when the reconciler is missing")
	})

	t.Run("bridge gateway is not the proxy address", func(t *testing.T) {
		t.Parallel()
		f := newSandboxNetFixture(t)
		f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, nil)
		f.write(filepath.Join("docker", "networks", sandboxNet, "gateway"), "172.30.0.254\n")
		out, err := f.run("sandbox-firewall.sh", nil, sandboxNet)
		require.Error(t, err, "firewall must not redirect web traffic to an address the proxy isn't on")
		require.Contains(t, out, "has gateway 172.30.0.254", "failure should name the bridge's gateway")
		require.Equal(t, -1, indexOfCall(f.calls(), "iptables-restore"), "no rules should change on a mismatched gateway")
	})

	t.Run("docker nftables backend", func(t *testing.T) {
		t.Parallel()
		f := newSandboxNetFixture(t)
		f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, nil)
		out, err := f.run("sandbox-firewall.sh", []string{"FAKE_DOCKER_FIREWALL_BACKEND=nftables"}, sandboxNet)
		require.Error(t, err, "firewall must refuse Docker's nftables backend, where DOCKER-USER rules are not verified")
		require.Contains(t, out, "requires Docker's iptables backend", "failure should name the supported backend")
		require.Equal(t, -1, indexOfCall(f.calls(), "iptables-restore"), "no rules should change on an unsupported backend")
	})

	t.Run("forwarding hook missing", func(t *testing.T) {
		t.Parallel()
		f := newSandboxNetFixture(t)
		f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, nil)
		out, err := f.run("sandbox-firewall.sh", []string{"FAKE_FORWARD_BROKEN=1"}, sandboxNet)
		require.Error(t, err, "firewall must fail when FORWARD never reaches the isolation chain")
		require.Contains(t, out, "FORWARD does not reach", "failure should say isolation is not enforced")
		_, statErr := os.Stat(filepath.Join(f.root, "etc", "143", "sandbox-firewall", sandboxNet+".env"))
		require.True(t, os.IsNotExist(statErr), "boot state must only be saved after a verified run")
	})

	t.Run("unknown resolver address", func(t *testing.T) {
		t.Parallel()
		f := newSandboxNetFixture(t)
		f.addNetwork("custom", "10.40.0.0/16", sandboxNetID, nil)
		out, err := f.run("sandbox-firewall.sh", nil, "custom")
		require.Error(t, err, "firewall should refuse to guess the DNS address outside the /24 convention")
		require.Contains(t, out, "set SANDBOX_DNS_IP", "failure should say how to supply the resolver address")
	})
}

// TestSandboxNetpolicyAllowsOnlyOwnSessionPreviewInfra checks the per-session
// rules: a sandbox reaches the infrastructure that names it or shares its
// session, never another session's, and only the worker is trusted.
func TestSandboxNetpolicyAllowsOnlyOwnSessionPreviewInfra(t *testing.T) {
	t.Parallel()

	f := newSandboxNetFixture(t)
	const (
		prepared = "cccccccccccc3333333333333333333333333333333333333333333333333333"
	)
	f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, map[string]string{
		"workerBlue": "172.30.0.3", "workerGreen": "172.30.0.4", "dns": "172.30.0.2",
		"sbxA": "172.30.0.10", "dbA": "172.30.0.11", "redisA": "172.30.0.12",
		"sbxB": "172.30.0.20", "dbB": "172.30.0.21",
		prepared: "172.30.0.30", "dbPrepared": "172.30.0.31",
		"legacySbx": "172.30.0.40", "dbLegacy": "172.30.0.41",
		"unlabelledSbx": "172.30.0.50", "unlabelledInfra": "172.30.0.51",
		"gone":     "172.30.0.60",
		"nomacSbx": "172.30.0.70", "dbNoMac": "172.30.0.71",
		"singleNodeAPI": "172.30.0.5",
		"branchSbx":     "172.30.0.80", "branchDB": "172.30.0.81", "otherBranchDB": "172.30.0.82", "nilSessionSbx": "172.30.0.83",
		"crossOrgSbx": "172.30.0.90", "crossOrgDB": "172.30.0.91", "mislabelledDB": "172.30.0.92",
	})
	f.addContainer(fakeContainer{id: "workerBlue", name: "143-worker-1", composeService: "worker"})
	f.addContainer(fakeContainer{id: "workerGreen", name: "143-green-worker-1", composeService: "worker"})
	f.addContainer(fakeContainer{id: "dns", name: "143-sandbox-dns-1", composeService: "sandbox-dns"})
	f.addContainer(fakeContainer{id: "sbxA", name: "sbx-a", sandbox: true, sandboxSession: "session-a", org: "org-1"})
	f.addContainer(fakeContainer{id: "dbA", name: "preview-db-a", infra: true, infraSession: "session-a", infraSandbox: "sbxA", org: "org-1"})
	f.addContainer(fakeContainer{id: "redisA", name: "preview-redis-a", infra: true, infraSession: "session-a", org: "org-1"})
	f.addContainer(fakeContainer{id: "sbxB", name: "sbx-b", sandbox: true, sandboxSession: "session-b"})
	f.addContainer(fakeContainer{id: "dbB", name: "preview-db-b", infra: true, infraSession: "session-b", infraSandbox: "sbxB"})
	// A prepared sandbox without a session label, referenced by short ID.
	f.addContainer(fakeContainer{id: prepared, name: "sbx-prepared", sandbox: true})
	f.addContainer(fakeContainer{id: "dbPrepared", name: "preview-db-p", infra: true, infraSession: "session-p", infraSandbox: prepared[:12]})
	f.addContainer(fakeContainer{id: "legacySbx", name: "sbx-legacy", legacySandbox: true, sandboxSession: "session-l", org: "org-1"})
	f.addContainer(fakeContainer{id: "dbLegacy", name: "preview-db-l", infra: true, infraSession: "session-l", org: "org-1"})
	// Single-node: the api service (MODE=all) runs the preview provider.
	f.addContainer(fakeContainer{id: "singleNodeAPI", name: "143-api-1", composeService: "api"})
	// Branch preview created before the sandbox-id label: the sandbox's session
	// label is the preview id, and its infrastructure has the nil session.
	f.addContainer(fakeContainer{id: "branchSbx", name: "sbx-branch", sandbox: true, sandboxSession: "preview-1", purpose: "branch_preview", org: "org-1"})
	f.addContainer(fakeContainer{id: "branchDB", name: "preview-db-br", infra: true, infraSession: nilUUID, previewID: "preview-1", org: "org-1"})
	// Another org's branch preview, also with the nil session: must not pair
	// with anything above, nor with a sandbox whose session is the nil UUID.
	f.addContainer(fakeContainer{id: "otherBranchDB", name: "preview-db-ob", infra: true, infraSession: nilUUID, previewID: "preview-2", org: "org-2"})
	f.addContainer(fakeContainer{id: "nilSessionSbx", name: "sbx-nil", sandbox: true, sandboxSession: nilUUID, org: "org-2"})
	// Same session id in a different org (legacy infrastructure): no pair.
	f.addContainer(fakeContainer{id: "crossOrgSbx", name: "sbx-xo", sandbox: true, sandboxSession: "session-x", org: "org-1"})
	f.addContainer(fakeContainer{id: "crossOrgDB", name: "preview-db-xo", infra: true, infraSession: "session-x", org: "org-2"})
	// A sandbox-id label pointing at a sandbox in another org: no pair.
	f.addContainer(fakeContainer{id: "mislabelledDB", name: "preview-db-ml", infra: true, infraSession: "session-m", infraSandbox: "crossOrgSbx", org: "org-2"})
	// Neither side has a session: "<no value>" must not count as a match.
	f.addContainer(fakeContainer{id: "unlabelledSbx", name: "sbx-u", sandbox: true})
	f.addContainer(fakeContainer{id: "unlabelledInfra", name: "preview-db-u", infra: true})
	// "gone" exited between network inspect and docker inspect.
	// An endpoint Docker reports without a MAC can't be bound to an identity,
	// so it gets no access (fail closed).
	f.addContainer(fakeContainer{id: "nomacSbx", name: "sbx-n", sandbox: true, sandboxSession: "session-n"})
	f.addContainer(fakeContainer{id: "dbNoMac", name: "preview-db-n", infra: true, infraSession: "session-n", infraSandbox: "nomacSbx"})

	out, err := f.run("sandbox-netpolicy.sh", nil, "render", sandboxNet)
	require.NoError(t, err, "render should succeed: %s", out)

	chain := sandboxChainBase(t, sandboxNet) + "-A"
	resolverChain := sandboxChainBase(t, sandboxNet) + "-R"
	var rules, resolverRules []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		switch {
		case strings.HasPrefix(line, "-A "+chain+" "):
			rules = append(rules, strings.TrimPrefix(line, "-A "+chain+" "))
		case strings.HasPrefix(line, "-A "+resolverChain+" "):
			resolverRules = append(resolverRules, strings.TrimPrefix(line, "-A "+resolverChain+" "))
		case strings.HasPrefix(line, "-A "):
			t.Fatalf("unexpected rule for another chain: %s", line)
		}
	}
	require.ElementsMatch(t, []string{
		"-s 172.30.0.2/32 -m mac --mac-source " + macFor("172.30.0.2") + " -p udp -m udp --dport 53 -m comment --comment 143-netpolicy-resolver -j ACCEPT",
		"-s 172.30.0.2/32 -m mac --mac-source " + macFor("172.30.0.2") + " -p tcp -m tcp --dport 53 -m comment --comment 143-netpolicy-resolver -j ACCEPT",
	}, resolverRules, "sandbox-dns may send DNS upstream, bound to its current address and MAC")
	require.Contains(t, out, ":"+resolverChain+" - [0:0]\n", "the resolver chain is replaced in the same transaction")
	require.ElementsMatch(t, concatRules(
		trustedRules("172.30.0.3"),
		trustedRules("172.30.0.4"),
		trustedRules("172.30.0.5"),              // single-node api service
		pairRules("172.30.0.80", "172.30.0.81"), // legacy branch preview via preview id
		pairRules("172.30.0.10", "172.30.0.11"), // label names the sandbox
		pairRules("172.30.0.10", "172.30.0.12"), // same session, no sandbox label
		pairRules("172.30.0.20", "172.30.0.21"),
		pairRules("172.30.0.30", "172.30.0.31"), // prepared sandbox, short-ID label
		pairRules("172.30.0.40", "172.30.0.41"), // legacy sandbox labels
	), rules, "allow-list should contain only the worker generations and each sandbox's own preview infrastructure, bound to each sender's MAC")
	require.True(t, strings.HasPrefix(out, "*filter\n:"+chain+" - [0:0]\n"), "render should replace the whole chain atomically")
	require.True(t, strings.HasSuffix(strings.TrimSpace(out), "COMMIT"), "render should end the transaction")
}

func TestSandboxNetpolicyLeavesChainWhenDockerUnreadable(t *testing.T) {
	t.Parallel()

	f := newSandboxNetFixture(t)
	f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, map[string]string{"sbxA": "172.30.0.10"})
	f.addContainer(fakeContainer{id: "sbxA", name: "sbx-a", sandbox: true, sandboxSession: "session-a"})
	chain := sandboxChainBase(t, sandboxNet) + "-A"
	f.setChain("v4", chain, "-s 172.30.0.3/32 -m comment --comment 143-netpolicy-trusted -j ACCEPT")

	out, err := f.run("sandbox-netpolicy.sh", []string{"FAKE_DOCKER_INSPECT_FAIL=1"}, "sync", sandboxNet)
	require.Error(t, err, "sync should report failure when Docker can't be read")
	require.Contains(t, out, "leaving its allow-list unchanged", "failure should say the chain was kept")
	require.Equal(t, -1, indexOfCall(f.calls(), "iptables-restore"), "a failed read must not replace the chain with a partial one")
	require.Equal(t, []string{"-s 172.30.0.3/32 -m comment --comment 143-netpolicy-trusted -j ACCEPT"}, f.chain("v4", chain), "existing allow-list should be preserved")

	out, err = f.run("sandbox-netpolicy.sh", nil, "sync", "does-not-exist")
	require.NoError(t, err, "a missing network should be skipped, not fail the whole sync: %s", out)
}

// TestSandboxFirewallBootModeEnforcesIsolationWithoutDocker simulates a
// reboot where netfilter-persistent restored nothing: boot mode must rebuild
// default-deny for both bridges from saved state, with empty allow-lists,
// before Docker (and so the worker and any sandbox) is running.
func TestSandboxFirewallBootModeEnforcesIsolationWithoutDocker(t *testing.T) {
	t.Parallel()

	f := newSandboxNetFixture(t)
	f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, map[string]string{"worker1": "172.30.0.3"})
	f.addNetwork(staticEgressNet, "172.31.0.0/24", staticNetID, map[string]string{"worker1": "172.31.0.3"})
	f.addContainer(fakeContainer{id: "worker1", name: "143-worker-1", composeService: "worker"})
	for _, network := range []string{sandboxNet, staticEgressNet} {
		out, err := f.run("sandbox-firewall.sh", nil, network)
		require.NoError(t, err, "normal run should save boot state for %s: %s", network, out)
	}
	sandboxChain := sandboxChainBase(t, sandboxNet)
	staticChain := sandboxChainBase(t, staticEgressNet)
	afterDeploy := map[string][]string{}
	for _, chain := range []string{"DOCKER-USER", sandboxChain, staticChain} {
		afterDeploy[chain] = f.chain("v4", chain)
	}
	afterDeployV6 := f.chain("v6", "FORWARD")

	// Reboot: kernel rules and sysctls are gone, Docker is not running, and a
	// stale allow-list was restored from an old save.
	require.NoError(t, os.RemoveAll(filepath.Join(f.root, "nf")), "test should clear fake netfilter state")
	require.NoError(t, os.RemoveAll(filepath.Join(f.root, "proc-bridge")), "test should clear fake bridge sysctls")
	require.NoError(t, os.RemoveAll(filepath.Join(f.root, "docker")), "Docker is not running at boot")
	f.setChain("v4", sandboxChain+"-A", trustedRules("172.30.0.3")...)
	require.NoError(t, os.Remove(f.logPath), "test should reset the call log")

	for _, network := range []string{sandboxNet, staticEgressNet} {
		out, err := f.run("sandbox-firewall.sh", nil, "--boot", network)
		require.NoError(t, err, "boot mode should rebuild %s isolation without Docker: %s", network, out)
	}
	for chain, rules := range afterDeploy {
		require.Equal(t, rules, f.chain("v4", chain), "boot mode should rebuild %s exactly as the last deploy left it", chain)
	}
	require.ElementsMatch(t, afterDeployV6, f.chain("v6", "FORWARD"), "boot mode should restore the IPv6 drops")
	require.Equal(t, []string{"-j DOCKER-USER"}, f.chain("v4", "FORWARD"), "boot mode should hook DOCKER-USER into FORWARD itself, before Docker does")
	require.Empty(t, f.chain("v4", sandboxChain+"-A"), "boot mode should empty allow-lists saved for the previous boot's addresses")
	require.Empty(t, f.chain("v4", staticChain+"-A"), "boot mode should leave the static-egress allow-list empty")
	data, err := os.ReadFile(filepath.Join(f.root, "proc-bridge", "bridge-nf-call-iptables"))
	require.NoError(t, err, "boot mode should enable bridge netfilter")
	require.Equal(t, "1", strings.TrimSpace(string(data)), "bridged traffic must traverse iptables before Docker starts")

	calls := f.calls()
	require.Equal(t, -1, indexOfCall(calls, "docker"), "boot mode must not need Docker")
	require.Equal(t, -1, indexOfCall(calls, "netfilter-persistent"), "boot mode must not save the emptied allow-lists")

	t.Run("no saved state", func(t *testing.T) {
		t.Parallel()
		fresh := newSandboxNetFixture(t)
		out, err := fresh.run("sandbox-firewall.sh", nil, "--boot", sandboxNet)
		require.Error(t, err, "boot mode must fail, keeping Docker from starting, when it can't enforce isolation")
		require.Contains(t, out, "is missing; run sandbox-firewall.sh", "failure should say how to create the boot state")
	})
}

func TestCheckSandboxIsolation(t *testing.T) {
	t.Parallel()

	const fakeSystemctl = `#!/usr/bin/env bash
case "$1 $3" in
  "is-enabled 143-sandbox-isolation-boot.service") [ "${FAKE_BOOT_ENABLED:-1}" = 1 ] ;;
  "is-active 143-sandbox-netpolicy.service") [ "${FAKE_NETPOLICY_ACTIVE:-1}" = 1 ] ;;
  *) exit 3 ;;
esac
`
	firewall, err := filepath.Abs("scripts/sandbox-firewall.sh")
	require.NoError(t, err, "test should resolve the firewall script")
	setup := func(t *testing.T) *sandboxNetFixture {
		f := newSandboxNetFixture(t)
		require.NoError(t, os.WriteFile(filepath.Join(f.bin, "systemctl"), []byte(fakeSystemctl), 0o755), "fixture should write fake systemctl")
		// The gate runs the verifier through sudo; never reach the real one.
		require.NoError(t, os.WriteFile(filepath.Join(f.bin, "sudo"), []byte("#!/usr/bin/env bash\necho \"sudo $*\" >> \"$FAKE_LOG\"\nexec \"$@\"\n"), 0o755), "fixture should write fake sudo")
		f.env = append(f.env, "SANDBOX_FIREWALL="+firewall)
		f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, nil)
		f.addNetwork(staticEgressNet, "172.31.0.0/24", staticNetID, nil)
		for _, network := range []string{sandboxNet, staticEgressNet} {
			out, err := f.run("sandbox-firewall.sh", nil, network)
			require.NoError(t, err, "apply should succeed for %s: %s", network, out)
		}
		f.write(filepath.Join("run", "sandbox-netpolicy.last-sync"), sandboxNet+" br-aaaaaaaaaaaa\n"+staticEgressNet+" br-bbbbbbbbbbbb\n")
		return f
	}

	t.Run("active", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		out, err := f.run("check-sandbox-isolation.sh", nil)
		require.NoError(t, err, "check should pass when both bridges were verified and the watcher is live: %s", out)
		require.NotEqual(t, -1, indexOfCall(f.calls(), "sudo "+firewall+" --verify "+sandboxNet), "the gate should run a current privileged check of the live rules")
	})
	for name, tc := range map[string]struct {
		env    []string
		mutate func(t *testing.T, f *sandboxNetFixture)
		want   string
	}{
		"bridge never isolated": {mutate: func(t *testing.T, f *sandboxNetFixture) {
			require.NoError(t, os.Remove(filepath.Join(f.root, "etc", "143", "sandbox-firewall", staticEgressNet+".env")), "test should drop one bridge's state")
		}, want: "no verified sandbox-firewall.sh run for " + staticEgressNet},
		"live rules changed since the last heartbeat": {mutate: func(t *testing.T, f *sandboxNetFixture) {
			f.setChain("v4", "FORWARD", "-j DOCKER-FORWARD", "-j DOCKER-USER")
		}, want: "live isolation rules for 143-sandbox did not verify"},
		"bridged traffic bypasses iptables": {mutate: func(t *testing.T, f *sandboxNetFixture) {
			f.write(filepath.Join("proc-bridge", "bridge-nf-call-iptables"), "0\n")
		}, want: "net.bridge.bridge-nf-call-iptables is not 1"},
		"verified bridge is not the current one": {mutate: func(t *testing.T, f *sandboxNetFixture) {
			f.write(filepath.Join("run", "sandbox-netpolicy.last-sync"), sandboxNet+" br-aaaaaaaaaaaa\n"+staticEgressNet+" br-000000000000\n")
		}, want: "covered bridge 'br-000000000000', but its current bridge is br-bbbbbbbbbbbb"},
		"bridge never verified by the watcher": {mutate: func(t *testing.T, f *sandboxNetFixture) {
			f.write(filepath.Join("run", "sandbox-netpolicy.last-sync"), sandboxNet+" br-aaaaaaaaaaaa\n")
		}, want: "covered bridge 'none'"},
		"boot unit not enabled": {env: []string{"FAKE_BOOT_ENABLED=0"}, want: "143-sandbox-isolation-boot.service is not enabled"},
		"watcher not running":   {env: []string{"FAKE_NETPOLICY_ACTIVE=0"}, want: "143-sandbox-netpolicy.service is not active"},
		"watcher not syncing": {mutate: func(t *testing.T, f *sandboxNetFixture) {
			old := time.Now().Add(-10 * time.Minute)
			require.NoError(t, os.Chtimes(filepath.Join(f.root, "run", "sandbox-netpolicy.last-sync"), old, old), "test should age the last sync")
		}, want: "has not verified the live isolation rules"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			if tc.mutate != nil {
				tc.mutate(t, f)
			}
			out, err := f.run("check-sandbox-isolation.sh", tc.env)
			require.Error(t, err, "check should fail: %s", name)
			require.Contains(t, out, tc.want, "failure should say what is missing")
			require.Contains(t, out, "make single-node-prepare", "failure should say how to fix it")
		})
	}

	makefile, err := os.ReadFile("../Makefile")
	require.NoError(t, err, "test should read the Makefile")
	upIdx := strings.Index(string(makefile), "single-node-up:")
	require.NotEqual(t, -1, upIdx, "Makefile should define single-node-up")
	target := string(makefile)[upIdx:]
	target = target[:strings.Index(target, "\n\n")]
	checkIdx := strings.Index(target, "./deploy/scripts/check-sandbox-isolation.sh")
	composeIdx := strings.Index(target, "docker compose")
	require.NotEqual(t, -1, checkIdx, "single-node-up should verify sandbox isolation")
	require.Less(t, checkIdx, composeIdx, "single-node-up must verify isolation before starting the MODE=all process")
	info, err := os.Stat("scripts/check-sandbox-isolation.sh")
	require.NoError(t, err, "check-sandbox-isolation.sh should exist")
	require.NotZero(t, info.Mode()&0o111, "check-sandbox-isolation.sh should be executable in git")
}

// TestSandboxFirewallVerifyDetectsDrift checks the read-only --verify mode
// against tampering the watcher must catch, e.g. a stale firewall snapshot
// restored over the rules after host preparation.
func TestSandboxFirewallVerifyDetectsDrift(t *testing.T) {
	t.Parallel()

	apply := func(t *testing.T) *sandboxNetFixture {
		f := newSandboxNetFixture(t)
		f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, nil)
		f.addNetwork(staticEgressNet, "172.31.0.0/24", staticNetID, nil)
		for _, network := range []string{sandboxNet, staticEgressNet} {
			out, err := f.run("sandbox-firewall.sh", nil, network)
			require.NoError(t, err, "apply should succeed for %s: %s", network, out)
		}
		return f
	}
	prepend := func(t *testing.T, f *sandboxNetFixture, family, chain, rule string) {
		f.setChain(family, chain, append([]string{rule}, f.chain(family, chain)...)...)
	}

	t.Run("clean", func(t *testing.T) {
		t.Parallel()
		f := apply(t)
		out, err := f.run("sandbox-firewall.sh", nil, "--verify", sandboxNet)
		require.NoError(t, err, "freshly applied rules should verify: %s", out)
		require.Contains(t, out, "Verified sandbox isolation (143-sandbox, br-aaaaaaaaaaaa).", "verify should name the bridge it checked")
		f.setChain("v4", "FORWARD", "-j ts-forward", "-j DOCKER-USER")
		out, err = f.run("sandbox-firewall.sh", nil, "--verify", sandboxNet)
		require.Error(t, err, "any other chain ahead of DOCKER-USER could accept bridge traffic first, so verify must fail: %s", out)
		require.Contains(t, out, "FORWARD runs a rule before DOCKER-USER that could accept sandbox traffic: -j ts-forward", "verify should name the rule")
		require.NoError(t, os.Remove(f.logPath), "test should reset the call log")
		out, err = f.run("sandbox-firewall.sh", nil, sandboxNet)
		require.NoError(t, err, "re-apply should move DOCKER-USER ahead of other chains: %s", out)
		for _, call := range f.calls() {
			require.False(t, strings.HasPrefix(call, "iptables -D FORWARD") || strings.HasPrefix(call, "iptables -I FORWARD"), "the hook must move inside the atomic restore, never as separate commands (saw %q)", call)
		}
		restores, err := os.ReadDir(filepath.Join(f.root, "nf", "restores"))
		require.NoError(t, err, "test should list restore payloads")
		// The filter transaction is the one before the final nat (proxy
		// redirect) transaction.
		last, err := os.ReadFile(filepath.Join(f.root, "nf", "restores", fmt.Sprint(len(restores)-1)))
		require.NoError(t, err, "test should read the filter restore payload")
		require.True(t, strings.HasPrefix(string(last), "*filter\n"), "payload %d should be the filter transaction", len(restores)-1)
		require.Contains(t, string(last), "-D FORWARD -j DOCKER-USER\n-I FORWARD 1 -j DOCKER-USER\n", "the hook move should be part of the isolation transaction")
		require.Equal(t, []string{"-j DOCKER-USER", "-j ts-forward"}, f.chain("v4", "FORWARD"), "DOCKER-USER should run first; other chains keep their relative order after it")
		out, err = f.run("sandbox-firewall.sh", nil, "--verify", sandboxNet)
		require.NoError(t, err, "repaired order should verify: %s", out)
	})

	sandboxChain := sandboxChainBase(t, sandboxNet)
	for name, tc := range map[string]struct {
		tamper func(t *testing.T, f *sandboxNetFixture)
		want   string
	}{
		"restored blanket RETURN ahead of isolation": {func(t *testing.T, f *sandboxNetFixture) {
			prepend(t, f, "v4", "DOCKER-USER", "-s 172.30.0.0/24 -d 172.30.0.0/24 -j RETURN")
		}, "DOCKER-USER runs a rule before the 143-sandbox isolation rules that could accept its traffic"},
		"Docker forwarding ahead of DOCKER-USER": {func(t *testing.T, f *sandboxNetFixture) {
			prepend(t, f, "v4", "FORWARD", "-j DOCKER-FORWARD")
		}, "FORWARD runs a rule before DOCKER-USER that could accept sandbox traffic"},
		"FORWARD hook removed": {func(t *testing.T, f *sandboxNetFixture) {
			f.setChain("v4", "FORWARD")
		}, "FORWARD does not jump to DOCKER-USER"},
		"isolation chain flushed": {func(t *testing.T, f *sandboxNetFixture) {
			f.setChain("v4", sandboxChain)
		}, "isolation chain " + sandboxChain + " for 143-sandbox differs"},
		"DOCKER-USER jump removed": {func(t *testing.T, f *sandboxNetFixture) {
			f.setChain("v4", "DOCKER-USER", expectedDockerUserRules(staticEgressNet, "172.31.0.0/24", "br-bbbbbbbbbbbb", sandboxChainBase(t, staticEgressNet))...)
		}, "DOCKER-USER rules for 143-sandbox differ"},
		"IPv6 drop removed": {func(t *testing.T, f *sandboxNetFixture) {
			f.setChain("v6", "FORWARD", "-i br-bbbbbbbbbbbb -o br-bbbbbbbbbbbb -m comment --comment 143-sandbox-egress-143-sandbox-static-egress -j DROP")
		}, "IPv6 drop for br-aaaaaaaaaaaa is missing"},
		"user-defined chain ahead of DOCKER-USER": {func(t *testing.T, f *sandboxNetFixture) {
			prepend(t, f, "v4", "FORWARD", "-j LIBVIRT_FWX")
		}, "FORWARD runs a rule before DOCKER-USER that could accept sandbox traffic: -j LIBVIRT_FWX"},
		"Docker's IPv6 hook ahead of the drop": {func(t *testing.T, f *sandboxNetFixture) {
			prepend(t, f, "v6", "FORWARD", "-j DOCKER-USER")
		}, "IPv6 FORWARD runs a rule before the br-aaaaaaaaaaaa drop"},
		"IPv6 accept ahead of the drop": {func(t *testing.T, f *sandboxNetFixture) {
			prepend(t, f, "v6", "FORWARD", "-j ACCEPT")
		}, "IPv6 FORWARD runs a rule before the br-aaaaaaaaaaaa drop that could accept its traffic"},
		"bridge netfilter off": {func(t *testing.T, f *sandboxNetFixture) {
			f.write(filepath.Join("proc-bridge", "bridge-nf-call-iptables"), "0\n")
		}, "net.bridge.bridge-nf-call-iptables is not 1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := apply(t)
			tc.tamper(t, f)
			out, err := f.run("sandbox-firewall.sh", nil, "--verify", sandboxNet)
			require.Error(t, err, "verify must fail: %s", name)
			require.Contains(t, out, tc.want, "verify should explain the drift")
		})
	}
}

// TestSandboxNetpolicyCheckRepairsAndRecordsVerifiedBridges covers the
// watcher cycle: drift is repaired by re-running the firewall, and the
// heartbeat is written only when every bridge verifies.
func TestSandboxNetpolicyCheckRepairsAndRecordsVerifiedBridges(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T) *sandboxNetFixture {
		f := newSandboxNetFixture(t)
		f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, nil)
		f.addNetwork(staticEgressNet, "172.31.0.0/24", staticNetID, nil)
		for _, network := range []string{sandboxNet, staticEgressNet} {
			out, err := f.run("sandbox-firewall.sh", nil, network)
			require.NoError(t, err, "apply should succeed for %s: %s", network, out)
		}
		return f
	}
	heartbeat := func(f *sandboxNetFixture) string {
		data, err := os.ReadFile(filepath.Join(f.root, "run", "sandbox-netpolicy.last-sync"))
		if os.IsNotExist(err) {
			return ""
		}
		require.NoError(t, err, "test should read the heartbeat")
		return string(data)
	}

	t.Run("repairs drift", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		// A stale snapshot restored over the rules: the blanket RETURN is back
		// on top and the isolation chain is empty.
		restored := "-s 172.30.0.0/24 -d 172.30.0.0/24 -j RETURN"
		f.setChain("v4", "DOCKER-USER", append([]string{restored}, f.chain("v4", "DOCKER-USER")...)...)
		f.setChain("v4", sandboxChainBase(t, sandboxNet))
		out, err := f.run("sandbox-netpolicy.sh", nil, "check", sandboxNet, staticEgressNet)
		require.NoError(t, err, "check should repair drift by re-applying the firewall: %s", out)
		require.Contains(t, out, "re-applying sandbox-firewall.sh", "check should say it repaired drift")
		require.Equal(t, sandboxNet+" br-aaaaaaaaaaaa\n"+staticEgressNet+" br-bbbbbbbbbbbb\n", heartbeat(f), "heartbeat should record each verified bridge")
		require.Equal(t, expectedIsolationChain(sandboxNet, "172.30.0.2", sandboxChainBase(t, sandboxNet)+"-A"), f.chain("v4", sandboxChainBase(t, sandboxNet)), "the flushed isolation chain should be rebuilt")
		userRules := f.chain("v4", "DOCKER-USER")
		restoredAt, ourJumpAt := -1, -1
		for i, rule := range userRules {
			switch {
			case rule == restored:
				restoredAt = i
			case strings.HasSuffix(rule, "-j "+sandboxChainBase(t, sandboxNet)):
				ourJumpAt = i
			}
		}
		require.Less(t, ourJumpAt, restoredAt, "after repair the isolation jump must come before the restored RETURN")
		out, err = f.run("sandbox-firewall.sh", nil, "--verify", sandboxNet)
		require.NoError(t, err, "repaired rules should verify: %s", out)
	})

	t.Run("moves the forwarding hook ahead of Docker's chains", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		f.setChain("v4", "FORWARD", "-j DOCKER-FORWARD", "-j DOCKER-USER")
		out, err := f.run("sandbox-netpolicy.sh", nil, "check", sandboxNet, staticEgressNet)
		require.NoError(t, err, "check should repair a hook that Docker's chains bypass: %s", out)
		require.Equal(t, []string{"-j DOCKER-USER", "-j DOCKER-FORWARD"}, f.chain("v4", "FORWARD"), "DOCKER-USER should be first, exactly once")
	})

	t.Run("unrepairable", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		f.write(filepath.Join("run", "sandbox-netpolicy.last-sync"), sandboxNet+" br-aaaaaaaaaaaa\n"+staticEgressNet+" br-bbbbbbbbbbbb\n")
		f.setChain("v4", "FORWARD")
		out, err := f.run("sandbox-netpolicy.sh", []string{"FAKE_FORWARD_BROKEN=1"}, "check", sandboxNet, staticEgressNet)
		require.Error(t, err, "check must fail when isolation can't be enforced: %s", out)
		require.Contains(t, out, "could not be repaired", "check should say isolation is not enforced")
		require.Empty(t, heartbeat(f), "a failed check must remove the earlier heartbeat, not leave it standing")
	})
}

func TestSandboxIsolationChainNamesAgree(t *testing.T) {
	t.Parallel()

	const fn = `sandbox_chain_base() {
  printf '143SBX-%s' "$(printf '%s' "$1" | cksum | awk '{print $1}')"
}`
	for _, script := range []string{"sandbox-firewall.sh", "sandbox-netpolicy.sh"} {
		data, err := os.ReadFile(filepath.Join("scripts", script))
		require.NoError(t, err, "test should read %s", script)
		require.Contains(t, string(data), fn, "%s must derive chain names exactly like the other isolation script", script)
	}
}

func TestSandboxNetpolicyLabelKeysMatchGo(t *testing.T) {
	t.Parallel()

	netpolicy, err := os.ReadFile("scripts/sandbox-netpolicy.sh")
	require.NoError(t, err, "test should read sandbox-netpolicy.sh")
	sandboxProvider, err := os.ReadFile("../internal/services/agent/providers/docker.go")
	require.NoError(t, err, "test should read the Docker sandbox provider")
	previewCleanup, err := os.ReadFile("../internal/services/preview/providers/docker_preview_cleanup.go")
	require.NoError(t, err, "test should read the preview infrastructure labels")

	startRunner, err := os.ReadFile("../internal/services/preview/start_runner.go")
	require.NoError(t, err, "test should read the branch preview start runner")
	require.Contains(t, string(startRunner), `sandboxCfg.Purpose = "branch_preview"`, "sandbox-netpolicy.sh pairs legacy branch-preview infrastructure by this sandbox purpose")
	require.Contains(t, string(netpolicy), `sandbox_purpose[s] == "branch_preview"`, "sandbox-netpolicy.sh should match the branch-preview purpose the start runner sets")

	for _, tc := range []struct {
		shellVar, goSource, goDecl string
		goFile                     []byte
	}{
		{"LABEL_SANDBOX_MANAGED", "docker.go", `SandboxLabelManaged               = "com.assembledhq.143.managed"`, sandboxProvider},
		{"LABEL_SANDBOX_TYPE", "docker.go", `SandboxLabelType                  = "com.assembledhq.143.type"`, sandboxProvider},
		{"LABEL_SANDBOX_SESSION", "docker.go", `SandboxLabelSessionID             = "com.assembledhq.143.session_id"`, sandboxProvider},
		{"LABEL_SANDBOX_LEGACY", "docker.go", `sandboxLabelLegacySandbox   = "143.sandbox"`, sandboxProvider},
		{"LABEL_SANDBOX_SESSION_LEGACY", "docker.go", `sandboxLabelLegacySessionID = "143.session_id"`, sandboxProvider},
		{"LABEL_INFRA_MANAGED", "docker_preview_cleanup.go", `PreviewInfrastructureManagedLabel = "com.143.preview.infrastructure"`, previewCleanup},
		{"LABEL_INFRA_SESSION", "docker_preview_cleanup.go", `infrastructureSessionLabel         = "com.143.preview.session-id"`, previewCleanup},
		{"LABEL_INFRA_SANDBOX", "docker_preview_cleanup.go", `infrastructureSandboxLabel = "com.143.preview.sandbox-id"`, previewCleanup},
		{"LABEL_INFRA_ORG", "docker_preview_cleanup.go", `infrastructureOrgLabel = "com.143.preview.org-id"`, previewCleanup},
		{"LABEL_INFRA_PREVIEW", "docker_preview_cleanup.go", `infrastructurePreviewLabel = "com.143.preview.preview-id"`, previewCleanup},
		{"LABEL_SANDBOX_ORG", "docker.go", `SandboxLabelOrgID = "com.assembledhq.143.org_id"`, sandboxProvider},
		{"LABEL_SANDBOX_ORG_LEGACY", "docker.go", `sandboxLabelLegacyOrgID = "143.org_id"`, sandboxProvider},
		{"LABEL_EGRESS_HOSTS", "docker.go", `SandboxLabelEgressHosts = "com.assembledhq.143.egress_hosts"`, sandboxProvider},
		{"LABEL_SANDBOX_PURPOSE", "docker.go", `SandboxLabelPurpose = "com.assembledhq.143.purpose"`, sandboxProvider},
		{"LABEL_SANDBOX_PURPOSE_LEGACY", "docker.go", `sandboxLabelLegacyPurpose = "143.purpose"`, sandboxProvider},
	} {
		name, value, _ := strings.Cut(tc.goDecl, "=")
		value = strings.TrimSpace(value)
		decl := regexp.MustCompile(`(?m)^\s*(const\s+)?` + regexp.QuoteMeta(strings.TrimSpace(name)) + `\s*=\s*` + regexp.QuoteMeta(value) + `\s*$`)
		require.True(t, decl.MatchString(string(tc.goFile)), "%s should still declare %s = %s; update sandbox-netpolicy.sh with it", tc.goSource, strings.TrimSpace(name), value)
		require.Contains(t, string(netpolicy), tc.shellVar+"="+value, "sandbox-netpolicy.sh %s must match the Go label %s", tc.shellVar, value)
	}
}

// TestSandboxIsolationOnEveryWorkerPath pins the wiring: every path that
// creates or repairs a worker's sandbox bridges goes through
// reconcile-worker-host.sh, which applies isolation to both bridges and runs
// the allow-list service, and the deploy ships the reconciler script.
func TestSandboxIsolationOnEveryWorkerPath(t *testing.T) {
	t.Parallel()

	read := func(path string) string {
		data, err := os.ReadFile(path)
		require.NoError(t, err, "test should read %s", path)
		return string(data)
	}
	reconcile := read("scripts/reconcile-worker-host.sh")
	deploySh := read("scripts/deploy.sh")
	provision := read("scripts/provision.sh")
	cloudInit := read("cloud-init/worker.yml")

	require.Contains(t, cloudInit, "/opt/143/deploy/scripts/reconcile-worker-host.sh 143-sandbox", "cloud-init should create and isolate the bridges through the reconciler")
	require.Contains(t, cloudInit, "cp -r /tmp/143-repo/deploy /opt/143/deploy", "cloud-init should stage every deploy script, including sandbox-netpolicy.sh")
	require.Contains(t, provision, "/opt/143/deploy/scripts/reconcile-worker-host.sh 143-sandbox", "provision should create and isolate the bridges through the reconciler")
	require.Contains(t, provision, `scp "${SCP_OPTS[@]}" -r "$PROJECT_DIR/deploy" root@"$HOST":/opt/143/`, "provision should stage every deploy script")
	require.Contains(t, provision, "/opt/143/deploy/scripts/sandbox-netpolicy.sh", "provision should make the allow-list reconciler executable")
	require.Contains(t, deploySh, "/opt/143/deploy/scripts/reconcile-worker-host.sh 143-sandbox", "deploys should repair isolation through the reconciler")

	ensureIdx := strings.Index(reconcile, `ensure_bridge "$STATIC_EGRESS_NETWORK" "$STATIC_EGRESS_SUBNET"`)
	sandboxFwIdx := strings.Index(reconcile, `"$DEPLOY_SCRIPT_DIR/sandbox-firewall.sh" "$SANDBOX_NETWORK"`)
	staticFwIdx := strings.Index(reconcile, `"$DEPLOY_SCRIPT_DIR/sandbox-firewall.sh" "$STATIC_EGRESS_NETWORK"`)
	serviceIdx := strings.Index(reconcile, "systemctl restart 143-sandbox-netpolicy.service")
	require.NotEqual(t, -1, ensureIdx, "reconciler should create the static-egress bridge")
	require.Less(t, ensureIdx, sandboxFwIdx, "isolation must be applied after the bridges exist")
	require.Less(t, sandboxFwIdx, staticFwIdx, "both bridges must get isolation rules")
	require.Less(t, staticFwIdx, serviceIdx, "the allow-list watcher should start once isolation is in place")
	require.Contains(t, reconcile, "ExecStart=$HOST_SCRIPT_DIR/sandbox-netpolicy.sh watch $SANDBOX_NETWORK $STATIC_EGRESS_NETWORK", "the watcher should cover both bridges")
	require.Contains(t, reconcile, "Restart=always", "the watcher should restart if the Docker event stream drops")
	require.Contains(t, reconcile, "ExecStartPre=$HOST_SCRIPT_DIR/sandbox-firewall.sh $SANDBOX_NETWORK", "the service should rebuild sandbox bridge isolation on every start so a reboot can't leave the bridge open")
	require.Contains(t, reconcile, "ExecStartPre=$HOST_SCRIPT_DIR/sandbox-firewall.sh $STATIC_EGRESS_NETWORK", "the service should rebuild static-egress bridge isolation on every start")
	require.Contains(t, reconcile, "ExecStart=$HOST_SCRIPT_DIR/sandbox-firewall.sh --boot $SANDBOX_NETWORK", "a boot unit should enforce sandbox bridge isolation before Docker starts")
	require.Contains(t, reconcile, "ExecStart=$HOST_SCRIPT_DIR/sandbox-firewall.sh --boot $STATIC_EGRESS_NETWORK", "a boot unit should enforce static-egress bridge isolation before Docker starts")
	require.Contains(t, reconcile, "Before=docker.service network-pre.target", "boot isolation must be in place before Docker starts the worker or any sandbox")
	require.Contains(t, reconcile, `HOST_SCRIPT_DIR="${HOST_SCRIPT_DIR:-/usr/local/libexec/143}"`, "units should run scripts from a stable host directory, not the deploy checkout")
	require.Contains(t, reconcile, `install -o root -g root -m 0755 "$DEPLOY_SCRIPT_DIR/sandbox-firewall.sh" "$HOST_SCRIPT_DIR/sandbox-firewall.sh"`, "the firewall the boot unit runs should be a root-owned copy, so a downgrade or a moved checkout can't stop Docker from starting")
	require.Contains(t, reconcile, `install -o root -g root -m 0755 "$DEPLOY_SCRIPT_DIR/sandbox-netpolicy.sh" "$HOST_SCRIPT_DIR/sandbox-netpolicy.sh"`, "the reconciler copy must sit next to the firewall copy that calls it")
	require.NotContains(t, reconcile, "ExecStart=$DEPLOY_SCRIPT_DIR", "no unit should execute from the deploy-user-writable script directory")
	require.NotContains(t, reconcile, "ExecStartPre=$DEPLOY_SCRIPT_DIR", "no unit should execute from the deploy-user-writable script directory")
	require.Contains(t, reconcile, "RequiredBy=docker.service", "Docker must not start, and the worker must not admit sandbox jobs, if boot isolation fails")
	require.Contains(t, reconcile, "After=local-fs.target systemd-modules-load.service netfilter-persistent.service", "boot isolation must run after any saved rules are restored so it has the final say")
	require.Contains(t, reconcile, "RemainAfterExit=yes", "boot isolation should not re-run and empty allow-lists on later Docker restarts")
	require.Contains(t, reconcile, "systemctl enable 143-sandbox-isolation-boot.service", "boot isolation should be enabled")
	require.NotContains(t, reconcile, "systemctl start 143-sandbox-isolation-boot.service", "deploys must not empty live allow-lists")
	require.NotContains(t, reconcile, "systemctl restart 143-sandbox-isolation-boot.service", "deploys must not empty live allow-lists")
	require.Contains(t, reconcile, `touch "$NETPOLICY_RESTART_MARKER"`, "reconciliation should mark the watcher restart")
	restartIdx := strings.Index(reconcile, "systemctl restart 143-sandbox-netpolicy.service")
	waitIdx := strings.Index(reconcile, `find "$NETPOLICY_HEARTBEAT" -newer "$NETPOLICY_RESTART_MARKER"`)
	require.NotEqual(t, -1, waitIdx, "reconciliation should wait for a heartbeat newer than the restart")
	require.Less(t, restartIdx, waitIdx, "the wait must follow the watcher restart")
	require.Contains(t, reconcile, "did not verify sandbox bridge isolation within", "reconciliation should fail if the first verified check never lands")
	require.Contains(t, reconcile, "StartLimitIntervalSec=0", "a failing firewall rebuild should keep retrying instead of giving up with the bridges open")
	require.Contains(t, reconcile, "systemctl enable 143-sandbox-netpolicy.service", "the watcher should start on boot")
	require.Contains(t, reconcile, `"$DEPLOY_SCRIPT_DIR/sandbox-netpolicy.sh" ]`, "reconciler should fail loudly if the allow-list script is missing")

	require.Contains(t, deploySh, `"$PROJECT_DIR/deploy/scripts/sandbox-netpolicy.sh"`, "deploys should ship the allow-list reconciler")
	require.Contains(t, deploySh, "mv /opt/143/deploy/scripts/sandbox-netpolicy.sh.new /opt/143/deploy/scripts/sandbox-netpolicy.sh", "deploys should promote the staged reconciler with the other host scripts")
	require.Contains(t, deploySh, "chmod +x /opt/143/deploy/scripts/sandbox-netpolicy.sh", "deploys should keep the reconciler executable")
	require.Contains(t, extractFingerprintListVar(t, deploySh, "WORKER_HOST_RUNTIME_FINGERPRINT_FILES"), "sandbox-netpolicy.sh", "changing the reconciler should require a maintenance deploy like the firewall")

	info, err := os.Stat("scripts/sandbox-netpolicy.sh")
	require.NoError(t, err, "sandbox-netpolicy.sh should exist")
	require.NotZero(t, info.Mode()&0o111, "sandbox-netpolicy.sh should be executable in git")
}

// expectedEgressChains returns the egress (-E), host input (-I) and redirect
// (-N) chains sandbox-firewall.sh installs for a /24 bridge in mode, with the
// proxy redirect on or off.
func expectedEgressChains(network, subnetPrefix, mode string, redirect bool) (egress, input, nat []string) {
	tag := "143-sandbox-egress-" + network
	out, err := exec.Command("bash", "-c", `printf '143SBX-%s' "$(printf '%s' "$1" | cksum | awk '{print $1}')"`, "_", network).Output()
	if err != nil {
		panic(err)
	}
	resolverChain := string(out) + "-R"
	dns, gw := subnetPrefix+".2", subnetPrefix+".1"
	logRule := "-m limit --limit 6/min --limit-burst 20 -m comment --comment " + tag + ` -j LOG --log-prefix "143-sandbox-egress: "`
	if mode != "off" {
		egress = []string{
			"-m comment --comment " + tag + " -j " + resolverChain,
			logRule,
		}
		input = []string{
			"-d " + gw + "/32 -p tcp -m tcp --dport 3130 -m comment --comment " + tag + " -j ACCEPT",
			"-d " + gw + "/32 -p tcp -m tcp --dport 3129 -m comment --comment " + tag + " -j ACCEPT",
			"-p icmp -m comment --comment " + tag + " -j ACCEPT",
			"-m conntrack --ctstate RELATED,ESTABLISHED --ctdir REPLY -m comment --comment " + tag + " -j ACCEPT",
			logRule,
		}
		if mode == "enforce" {
			egress = append(egress, "-m comment --comment "+tag+" -j DROP")
			input = append(input, "-m comment --comment "+tag+" -j DROP")
		}
	}
	if redirect {
		nat = []string{"-s " + dns + "/32 -m comment --comment " + tag + " -j RETURN"}
		for _, dest := range []string{"169.254.0.0/16", "100.64.0.0/10", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"} {
			nat = append(nat, "-d "+dest+" -m comment --comment "+tag+" -j RETURN")
		}
		nat = append(nat,
			"-p tcp -m tcp --dport 443 -m comment --comment "+tag+" -j REDIRECT --to-ports 3130",
			"-p tcp -m tcp --dport 80 -m comment --comment "+tag+" -j REDIRECT --to-ports 3129",
		)
	}
	return egress, input, nat
}

// TestSandboxFirewallEgressModes checks the internet egress policy (VIR-259)
// in each host mode: the chains, their hooks, when the proxy redirect is
// installed, and what --verify accepts.
func TestSandboxFirewallEgressModes(t *testing.T) {
	t.Parallel()
	const proxyUp = "172.30.0.1:3130 172.30.0.1:3129"
	for _, tc := range []struct {
		name, mode   string
		modeFile     bool
		listen       string
		wantRedirect bool
	}{
		{name: "missing mode file defaults to log, proxy down", modeFile: false, mode: "log", wantRedirect: false},
		{name: "log with proxy listening", modeFile: true, mode: "log", listen: proxyUp, wantRedirect: true},
		{name: "log: an unrelated wildcard listener isn't the proxy", modeFile: true, mode: "log", listen: "0.0.0.0:3130 *:3129", wantRedirect: false},
		{name: "log: the gateway ports owned by another process aren't the proxy", modeFile: true, mode: "log", listen: "172.30.0.1:3130=nginx 172.30.0.1:3129=nginx", wantRedirect: false},
		{name: "log: the gateway ports owned by the proxy", modeFile: true, mode: "log", listen: "172.30.0.1:3130=sandbox-egress- 172.30.0.1:3129=sandbox-egress-", wantRedirect: true},
		{name: "enforce redirects even with only an unrelated listener", modeFile: true, mode: "enforce", listen: "0.0.0.0:3130 *:3129", wantRedirect: true},
		{name: "enforce redirects even without the proxy", modeFile: true, mode: "enforce", wantRedirect: true},
		{name: "enforce with proxy", modeFile: true, mode: "enforce", listen: proxyUp, wantRedirect: true},
		{name: "off", modeFile: true, mode: "off", listen: proxyUp, wantRedirect: false},
		{name: "unknown value fails closed to enforce", modeFile: true, mode: "enforec", listen: proxyUp, wantRedirect: true},
		{name: "internal whitespace isn't collapsed (fails closed)", modeFile: true, mode: "o f f", listen: proxyUp, wantRedirect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSandboxNetFixture(t)
			f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, map[string]string{"dns": "172.30.0.2"})
			f.addContainer(fakeContainer{id: "dns", name: "143-sandbox-dns-1", composeService: "sandbox-dns"})
			if tc.modeFile {
				f.write(filepath.Join("etc", "143", "sandbox-egress", "mode"), "# managed by hand\n"+tc.mode+"\n")
			}
			env := []string{"FAKE_SS_LISTEN=" + tc.listen}
			out, err := f.run("sandbox-firewall.sh", env, sandboxNet)
			require.NoError(t, err, "firewall should apply: %s", out)
			out, err = f.run("sandbox-firewall.sh", env, sandboxNet)
			require.NoError(t, err, "a rerun should be idempotent: %s", out)

			chain := sandboxChainBase(t, sandboxNet)
			tag := "143-sandbox-egress-" + sandboxNet
			effective := tc.mode
			if effective == "enforec" || effective == "o f f" {
				effective = "enforce"
			}
			egress, input, nat := expectedEgressChains(sandboxNet, "172.30.0", effective, tc.wantRedirect)
			require.Equal(t, egress, f.chain("v4", chain+"-E"), "egress chain")
			require.Equal(t, input, f.chain("v4", chain+"-I"), "host input chain")
			require.Equal(t, nat, f.chain("v4-nat", chain+"-N"), "proxy redirect chain")
			require.Equal(t, []string{"-i br-aaaaaaaaaaaa -m comment --comment " + tag + " -j " + chain + "-I"}, f.chain("v4", "INPUT"), "INPUT hook, once")
			require.Equal(t, []string{"-i br-aaaaaaaaaaaa -m comment --comment " + tag + " -j " + chain + "-N"}, f.chain("v4-nat", "PREROUTING"), "nat PREROUTING hook, once")
			require.Equal(t, expectedDockerUserRules(sandboxNet, "172.30.0.0/24", "br-aaaaaaaaaaaa", chain), f.chain("v4", "DOCKER-USER"), "DOCKER-USER ends with the egress chain jump")

			out, err = f.run("sandbox-firewall.sh", env, "--verify", sandboxNet)
			require.NoError(t, err, "applied rules should verify: %s", out)
			if tc.mode == "enforce" && tc.listen == "" {
				require.Contains(t, out, "WARNING: the sandbox egress proxy is not listening", "a stopped proxy in enforce mode is reported, not a verify failure")
			}
		})
	}
}

// A mode entry that doesn't resolve (a symlink to a missing target) fails
// closed to enforce, as the proxy reads it, instead of counting as missing.
func TestSandboxFirewallEgressModeDanglingSymlinkEnforces(t *testing.T) {
	t.Parallel()
	f := newSandboxNetFixture(t)
	f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, map[string]string{"dns": "172.30.0.2"})
	f.addContainer(fakeContainer{id: "dns", name: "143-sandbox-dns-1", composeService: "sandbox-dns"})
	modeFile := filepath.Join(f.root, "etc", "143", "sandbox-egress", "mode")
	require.NoError(t, os.MkdirAll(filepath.Dir(modeFile), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(f.root, "elsewhere", "mode"), modeFile))
	out, err := f.run("sandbox-firewall.sh", nil, sandboxNet)
	require.NoError(t, err, out)
	chain := sandboxChainBase(t, sandboxNet)
	_, _, nat := expectedEgressChains(sandboxNet, "172.30.0", "enforce", true)
	require.Equal(t, nat, f.chain("v4-nat", chain+"-N"), "enforce redirects even with the proxy down")
}

// TestSandboxFirewallEgressRedirectFollowsProxy covers the first rollout: the
// firewall runs (log mode) before the proxy container exists, so no redirect
// is installed; once the proxy listens, --verify reports the missing redirect
// and a re-apply (what the watcher's repair does) installs it. If the proxy
// goes away again, log mode drops the redirect rather than breaking egress.
func TestSandboxFirewallEgressRedirectFollowsProxy(t *testing.T) {
	t.Parallel()
	f := newSandboxNetFixture(t)
	f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, map[string]string{"dns": "172.30.0.2"})
	f.addContainer(fakeContainer{id: "dns", name: "143-sandbox-dns-1", composeService: "sandbox-dns"})
	chain := sandboxChainBase(t, sandboxNet)
	up := []string{"FAKE_SS_LISTEN=172.30.0.1:3130 172.30.0.1:3129"}

	out, err := f.run("sandbox-firewall.sh", nil, sandboxNet)
	require.NoError(t, err, out)
	require.Empty(t, f.chain("v4-nat", chain+"-N"), "no redirect while the proxy is down")

	out, err = f.run("sandbox-firewall.sh", up, "--verify", sandboxNet)
	require.Error(t, err, "a listening proxy without the redirect must not verify")
	require.Contains(t, out, "proxy redirect chain")

	out, err = f.run("sandbox-firewall.sh", up, sandboxNet)
	require.NoError(t, err, out)
	_, _, nat := expectedEgressChains(sandboxNet, "172.30.0", "log", true)
	require.Equal(t, nat, f.chain("v4-nat", chain+"-N"))
	out, err = f.run("sandbox-firewall.sh", up, "--verify", sandboxNet)
	require.NoError(t, err, out)

	out, err = f.run("sandbox-firewall.sh", nil, "--verify", sandboxNet)
	require.Error(t, err, "a redirect to a stopped proxy must not verify in log mode: %s", out)
	out, err = f.run("sandbox-firewall.sh", nil, sandboxNet)
	require.NoError(t, err, out)
	require.Empty(t, f.chain("v4-nat", chain+"-N"), "log mode removes the redirect when the proxy stops")
}

// TestStaticEgressProbeRequiresSandboxLookup runs the probe container's
// command with fake getent and curl: a failed sandbox DNS lookup must fail
// the probe even though --connect-to lets curl skip resolution.
func TestStaticEgressProbeRequiresSandboxLookup(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("scripts/install-static-egress-worker.sh")
	require.NoError(t, err)
	src := string(data)
	start := strings.Index(src, "/bin/sh -c '")
	require.Positive(t, start)
	start += len("/bin/sh -c '")
	end := strings.Index(src[start:], "' \\\n")
	require.Positive(t, end)
	probe := src[start : start+end]

	run := func(t *testing.T, getentExit int) (string, error) {
		bin := t.TempDir()
		for name, body := range map[string]string{
			"getent": fmt.Sprintf("#!/bin/sh\nexit %d\n", getentExit),
			"curl":   "#!/bin/sh\necho ' 203.0.113.9 '\n",
		} {
			require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755))
		}
		cmd := exec.Command("/bin/sh", "-c", probe, "sh", "5", "https://ip.example.test/")
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "PROBE_CONNECT_TO=172.31.0.1:3130"}
		out, err := cmd.Output()
		return string(out), err
	}

	out, err := run(t, 0)
	require.NoError(t, err)
	require.Equal(t, "203.0.113.9", out)

	out, err = run(t, 2)
	require.Error(t, err, "a failed sandbox lookup must fail the probe")
	require.Empty(t, out)
}

// TestReconcileEnsureBridgePinsGateway: the egress proxy, the redirect, the
// gate and the static-egress probe all assume the subnet's first host address
// is the bridge gateway, so reconciliation creates bridges with it and
// refuses an existing bridge with another gateway.
func TestReconcileEnsureBridgePinsGateway(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("scripts/reconcile-worker-host.sh")
	require.NoError(t, err)
	src := string(data)
	start := strings.Index(src, "ensure_bridge() {")
	require.GreaterOrEqual(t, start, 0, "reconcile should define ensure_bridge")
	end := strings.Index(src[start:], "\n}\n")
	require.Positive(t, end)
	fn := src[start : start+end+3]

	run := func(f *sandboxNetFixture) (string, error) {
		script := filepath.Join(f.root, "ensure-bridge.sh")
		f.write("ensure-bridge.sh", "set -euo pipefail\n"+fn+"ensure_bridge \"$@\"\n")
		bash, err := exec.LookPath("bash")
		require.NoError(t, err)
		cmd := exec.Command(bash, script, sandboxNet, "172.30.0.0/24")
		cmd.Env = f.env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	t.Run("creates the bridge with the pinned gateway", func(t *testing.T) {
		t.Parallel()
		f := newSandboxNetFixture(t)
		_, _ = run(f) // the fake docker can't create networks; the call is what matters
		require.Contains(t, strings.Join(f.calls(), "\n"), "docker network create --driver bridge --subnet 172.30.0.0/24 --gateway 172.30.0.1 ")
	})
	for _, gw := range []string{"", "172.30.0.1"} {
		t.Run("accepts gateway "+gw, func(t *testing.T) {
			t.Parallel()
			f := newSandboxNetFixture(t)
			f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, nil)
			f.write(filepath.Join("docker", "networks", sandboxNet, "gateway"), gw+"\n")
			out, err := run(f)
			require.NoError(t, err, out)
		})
	}
	t.Run("refuses another gateway", func(t *testing.T) {
		t.Parallel()
		f := newSandboxNetFixture(t)
		f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, nil)
		f.write(filepath.Join("docker", "networks", sandboxNet, "gateway"), "172.30.0.254\n")
		out, err := run(f)
		require.Error(t, err)
		require.Contains(t, out, "has gateway '172.30.0.254'; expected 172.30.0.1")
	})
}

// TestSandboxFirewallBootModeKeepsEgressPolicy: at boot, before Docker (and
// so the proxy container) runs, enforce mode still redirects (fail closed)
// and log mode doesn't.
func TestSandboxFirewallBootModeKeepsEgressPolicy(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"log", "enforce"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newSandboxNetFixture(t)
			f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, map[string]string{"dns": "172.30.0.2"})
			f.addContainer(fakeContainer{id: "dns", name: "143-sandbox-dns-1", composeService: "sandbox-dns"})
			f.write(filepath.Join("etc", "143", "sandbox-egress", "mode"), mode+"\n")
			out, err := f.run("sandbox-firewall.sh", nil, sandboxNet)
			require.NoError(t, err, out)
			require.NoError(t, os.RemoveAll(filepath.Join(f.root, "nf")), "simulate a reboot that restored nothing")
			out, err = f.run("sandbox-firewall.sh", []string{"FAKE_DOCKER=/nonexistent"}, "--boot", sandboxNet)
			require.NoError(t, err, "boot mode should apply: %s", out)
			chain := sandboxChainBase(t, sandboxNet)
			egress, input, nat := expectedEgressChains(sandboxNet, "172.30.0", mode, mode == "enforce")
			require.Equal(t, egress, f.chain("v4", chain+"-E"))
			require.Equal(t, input, f.chain("v4", chain+"-I"))
			require.Equal(t, nat, f.chain("v4-nat", chain+"-N"))
			require.Empty(t, f.chain("v4", chain+"-R"), "boot empties the resolver exception: its MAC is from before the reboot")
		})
	}
}

// TestSandboxEgressProxyPortsAgree keeps the firewall's redirect ports and the
// proxy's listen ports the same.
func TestSandboxEgressProxyPortsAgree(t *testing.T) {
	t.Parallel()
	firewall, err := os.ReadFile("scripts/sandbox-firewall.sh")
	require.NoError(t, err)
	proxy, err := os.ReadFile("../cmd/sandbox-egress-proxy/main.go")
	require.NoError(t, err)
	require.Contains(t, string(firewall), "EGRESS_PROXY_TLS_PORT=3130\n")
	require.Contains(t, string(firewall), "EGRESS_PROXY_HTTP_PORT=3129\n")
	require.Contains(t, string(proxy), "defaultTLSPort  = 3130")
	require.Contains(t, string(proxy), "defaultHTTPPort = 3129")
	compose, err := os.ReadFile("../docker-compose.worker.yml")
	require.NoError(t, err)
	require.Contains(t, string(compose), `SANDBOX_EGRESS_BRIDGES: "143-sandbox=172.30.0.0/24,143-sandbox-static-egress=172.31.0.0/24:static"`, "the proxy serves both pinned bridges; the static one dials through the tunnel")
}

// TestSandboxNetpolicyWritesEgressClients checks the proxy's client table:
// every container on the bridges with its MAC, org and extra hosts, written
// on each check.
func TestSandboxNetpolicyWritesEgressClients(t *testing.T) {
	t.Parallel()
	f := newSandboxNetFixture(t)
	f.addNetwork(sandboxNet, "172.30.0.0/24", sandboxNetID, map[string]string{
		"dns": "172.30.0.2", "sbxA": "172.30.0.10", "sbxB": "172.30.0.12",
	})
	f.addNetwork(staticEgressNet, "172.31.0.0/24", staticNetID, map[string]string{"sbxS": "172.31.0.10"})
	f.addContainer(fakeContainer{id: "dns", name: "143-sandbox-dns-1", composeService: "sandbox-dns"})
	f.addContainer(fakeContainer{id: "sbxA", name: "sbx-a", sandbox: true, sandboxSession: "s-a", org: "org-1", egressHosts: "api.stripe.com,*.example.org"})
	f.addContainer(fakeContainer{id: "sbxB", name: "sbx-b", legacySandbox: true, sandboxSession: "s-b", org: "org-2", egressHosts: "bad host;rm -rf"})
	f.addContainer(fakeContainer{id: "sbxS", name: "sbx-s", sandbox: true, sandboxSession: "s-s", org: "org-3"})

	out, err := f.run("sandbox-netpolicy.sh", nil, "clients")
	require.NoError(t, err, out)
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	sort.Strings(lines)
	require.Equal(t, []string{
		"172.30.0.10\t" + macFor("172.30.0.10") + "\torg-1\tsbxA\tapi.stripe.com,*.example.org",
		"172.30.0.12\t" + macFor("172.30.0.12") + "\torg-2\tsbxB\tbadhostrm-rf",
		"172.30.0.2\t" + macFor("172.30.0.2") + "\t\tdns\t",
		"172.31.0.10\t" + macFor("172.31.0.10") + "\torg-3\tsbxS\t",
	}, lines, "one line per container; label text is reduced to hostname characters (the proxy validates each host)")

	for _, n := range []string{sandboxNet, staticEgressNet} {
		out, err = f.run("sandbox-firewall.sh", nil, n)
		require.NoError(t, err, out)
	}
	out, err = f.run("sandbox-netpolicy.sh", []string{"FIREWALL_SCRIPT=" + mustAbs(t, "scripts/sandbox-firewall.sh")}, "check")
	require.NoError(t, err, out)
	written, err := os.ReadFile(filepath.Join(f.root, "run", "sandbox-egress", "clients.tsv"))
	require.NoError(t, err, "check should write the client table")
	require.Contains(t, string(written), "\torg-1\tsbxA\tapi.stripe.com,*.example.org\n")

	// Docker unreadable: keep the previous table.
	// The check itself fails (the allow-list can't be read either); only the
	// table matters here.
	_, _ = f.run("sandbox-netpolicy.sh", []string{"FAKE_DOCKER_INSPECT_FAIL=1", "FIREWALL_SCRIPT=" + mustAbs(t, "scripts/sandbox-firewall.sh")}, "check")
	again, err := os.ReadFile(filepath.Join(f.root, "run", "sandbox-egress", "clients.tsv"))
	require.NoError(t, err)
	require.Equal(t, string(written), string(again), "an unreadable Docker leaves the client table unchanged")

	// Docker Engine before 28 derives MACs from IPs: publish no identities,
	// so no sandbox can inherit another's org grants through a reused address.
	out, err = f.run("sandbox-netpolicy.sh", []string{"FAKE_DOCKER_VERSION=27.5.1", "FIREWALL_SCRIPT=" + mustAbs(t, "scripts/sandbox-firewall.sh")}, "check")
	require.NoError(t, err, out)
	require.Contains(t, out, "publishing no per-org egress grants")
	old, err := os.ReadFile(filepath.Join(f.root, "run", "sandbox-egress", "clients.tsv"))
	require.NoError(t, err)
	require.Empty(t, string(old), "no client identities on Docker Engine < 28")
}

func mustAbs(t *testing.T, rel string) string {
	t.Helper()
	abs, err := filepath.Abs(rel)
	require.NoError(t, err)
	return abs
}

// TestStaticEgressProbeDefersWhileEnforcedProxyIsDown: with egress enforced
// and the proxy not yet listening, the static-egress probe (whose HTTPS goes
// through the proxy) is skipped rather than failing host reconciliation, and
// the capability file is left as it was.
func TestStaticEgressProbeDefersWhileEnforcedProxyIsDown(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("scripts/install-static-egress-worker.sh")
	require.NoError(t, err)
	script := string(data)
	deferIdx := strings.Index(script, "  if ! egress_proxy_listening; then\n    if [ \"$EGRESS_MODE\" = enforce ]; then")
	probeIdx := strings.Index(script, "if ! observed_ip=\"$(docker run --rm --network \"$STATIC_EGRESS_NETWORK\"")
	earlyExit := strings.Index(script, "if [ \"$PROBE_DEFERRED\" = true ]; then")
	capabilityIdx := strings.Index(script, "tmp_capability=\"${CAPABILITY_FILE}.tmp\"")
	require.Positive(t, deferIdx)
	require.Positive(t, probeIdx)
	require.Less(t, deferIdx, probeIdx, "the deferral check runs before the probe")

	// A maintenance deploy's defer request doesn't skip the probe while the
	// current proxy is up: it probes through it (so a deploy the session
	// guard refuses leaves the capability published), defers only on
	// failure, and on success keeps the marker so the gate probes again
	// through the replacement.
	require.Contains(t, script, "  elif defer_requested; then\n    PROBE_MAY_DEFER=true\n  fi")
	// With the proxy down, enforce mode defers (the redirect leaves no route
	// out); log mode verifies the direct route sandboxes use meanwhile, and
	// keeps the marker so the proxied route is verified later.
	require.Contains(t, script, "    if [ \"$EGRESS_MODE\" = enforce ]; then\n      # The firewall redirects web traffic even with the proxy down, so\n      # sandboxes have no route out until it is up.\n      defer_probe ")
	require.Contains(t, script, "      PROBE_VIA_PROXY=false\n      PROBE_MAY_DEFER=true\n    fi")
	require.Equal(t, 2, strings.Count(script, "    if [ \"$PROBE_MAY_DEFER\" = true ]; then\n      defer_probe "), "both probe failures (container and address) defer instead of failing")
	keep := strings.Index(script, "if [ \"$PROBE_MAY_DEFER\" = true ]; then\n  # Verified through the current route; keep the marker")
	require.Positive(t, keep)
	require.Less(t, earlyExit, keep)
	require.Less(t, keep, capabilityIdx, "the capability is still published after a passing probe")
	require.Contains(t, script, "[ \"$PROBE_DEFERRED\" != true ]", "the probe is skipped when deferred")
	require.Positive(t, earlyExit)
	require.Less(t, earlyExit, capabilityIdx, "a deferred probe exits before rewriting the capability file")
	require.Contains(t, script, `EGRESS_MODE_FILE="${EGRESS_MODE_FILE:-/etc/143/sandbox-egress/mode}"`, "same mode file as sandbox-firewall.sh")
	require.Contains(t, script, `[ "$EGRESS_MODE" != off ] && PROBE_VIA_PROXY=true`, "log and enforce both probe through the proxy")
	require.Contains(t, script, `PROBE_DEFER_REQUEST="${STATIC_EGRESS_PROBE_DEFER_REQUEST:-/opt/143/.static-egress-probe-defer}"`, "a maintenance deploy's request defers the proxy-dependent probe")
	require.Contains(t, script, `probe_connect_to="${EGRESS_GATEWAY}:3130"`, "the probe connects to the proxy explicitly, proving the proxied route")
	require.Contains(t, script, `--connect-to "$host:443:$PROBE_CONNECT_TO"`)
	recordIdx := strings.Index(script, "STATIC_EGRESS_WG_INTERFACE=${WG_INTERFACE}")
	require.Positive(t, recordIdx)
	require.Less(t, recordIdx, probeIdx, "the interface and mark the proxy must use are recorded before the probe")
	require.Contains(t, script, "STATIC_EGRESS_FWMARK=${FWMARK}")
	require.Contains(t, script, `PROBE_DEFERRED_MARKER="${STATIC_EGRESS_PROBE_DEFERRED_MARKER:-/run/143/static-egress-probe-deferred}"`)
	require.Less(t, strings.Index(script, `touch "$PROBE_DEFERRED_MARKER"`), probeIdx, "deferring leaves a marker")
	require.Less(t, strings.Index(script, `rm -f "$PROBE_DEFERRED_MARKER"`), capabilityIdx, "a probe that ran clears the marker before publishing the capability")

	// Disabling static egress clears a marker a deferred probe left, along
	// with the capability: otherwise the gate would keep demanding it.
	rec, err := os.ReadFile("scripts/reconcile-worker-host.sh")
	require.NoError(t, err)
	require.Contains(t, string(rec), `STATIC_EGRESS_PROBE_DEFERRED_MARKER="/run/143/static-egress-probe-deferred"`, "same marker as the installer and the gate")
	require.Contains(t, string(rec), "else\n  rm -f \"$STATIC_EGRESS_CAPABILITY_FILE\"\n  # A probe deferred while static egress was still configured is moot now;\n  # left in place, it would make the egress gate demand the capability.\n  rm -f \"$STATIC_EGRESS_PROBE_DEFERRED_MARKER\"\nfi")

	// Maintenance deploys replace the proxy only after the blocking drain
	// (so the restart can't cut proxied streams of running sessions, nor
	// happen at all when the session guard refuses the deploy), then run the
	// gate, and only then start the new worker.
	deploy, err := os.ReadFile("scripts/deploy.sh")
	require.NoError(t, err)
	d := string(deploy)
	require.Contains(t, d, `filtered="$(compose_services_except "$HEALTH_SERVICE sandbox-egress-proxy")"`, "support-service recreation leaves the proxy alone")
	fn := d[strings.Index(d, "  recreate_sandbox_egress_proxy() {"):strings.Index(d, "  deploy_worker_blue_green() {")]
	replaceUp := strings.Index(fn, "up -d --force-recreate --no-deps sandbox-egress-proxy || return 1")
	gate := strings.Index(fn, `DEPLOY_MODE="${DEPLOY_MODE:-maintenance}" /opt/143/deploy/scripts/sandbox-egress-gate.sh`)
	require.Positive(t, replaceUp)
	require.Less(t, replaceUp, gate, "the gate runs once the replacement proxy has been started")
	guard := strings.Index(d, "    run_worker_session_deploy_guardrail\n")
	bg := d[strings.Index(d, "  deploy_worker_blue_green() {"):]
	drain := strings.Index(bg, `drain_worker_containers_blocking "$old_containers"`)
	replace := strings.Index(bg, "      recreate_sandbox_egress_proxy || return 1\n")
	start := strings.Index(bg, `start_worker_generation "$node_id"`)
	require.Positive(t, guard)
	require.Less(t, guard, strings.Index(d, "    deploy_worker_blue_green\n"), "the session guard runs before the rollout")
	require.Positive(t, drain)
	require.Less(t, drain, replace, "the proxy is replaced after the blocking drain")
	require.Less(t, replace, start, "and before the new worker starts")
	// Before draining, a maintenance deploy refuses a release image without
	// the proxy when egress needs it; with egress off it leaves the proxy
	// alone (the release may not ship it).
	imageCheck := strings.Index(bg, "      check_sandbox_egress_proxy_image || return 1\n")
	require.Positive(t, imageCheck)
	require.Less(t, imageCheck, drain, "the image is checked before the drain")
	// The proxy is started whenever the release ships it, even with egress
	// off (so a later switch to enforce has a proxy behind the redirect);
	// only an image without it, with egress off, skips it.
	has := strings.Index(fn, "    if image_has_sandbox_egress_proxy; then\n      echo \"Replacing sandbox-egress-proxy after the drain...\"\n      docker compose -f \"$COMPOSE_FILE\" up -d --force-recreate --no-deps sandbox-egress-proxy || return 1\n    elif [ \"$(/opt/143/deploy/scripts/sandbox-egress-gate.sh --mode)\" = off ]; then")
	require.Positive(t, has)
	probeFn := d[strings.Index(d, "  image_has_sandbox_egress_proxy() {"):strings.Index(d, "  recreate_sandbox_egress_proxy() {")]
	require.Contains(t, probeFn, "--entrypoint /bin/sh \"ghcr.io/assembledhq/143-server:${IMAGE_TAG:-latest}\"")
	require.Contains(t, probeFn, "-c 'test -x /bin/sandbox-egress-proxy'")
	check := d[strings.Index(d, "  check_sandbox_egress_proxy_image() {"):strings.Index(d, "  deploy_worker_blue_green() {")]
	require.Contains(t, check, "    if ! image_has_sandbox_egress_proxy; then")
	require.Contains(t, check, `if ! SANDBOX_EGRESS_PROXY_RUNNING="$proxy_running" /opt/143/deploy/scripts/sandbox-egress-gate.sh --check-ports; then`,
		"before the drain, no other listener may hold the proxy's ports")
	require.Contains(t, check, `docker compose -f "$COMPOSE_FILE" run --rm --no-deps -T sandbox-egress-proxy --check-config < /dev/null`,
		"before the drain, the new proxy checks this host's configuration (e.g. the operator allowlist) with the service's environment and mounts")
	rolling := strings.Index(d, "# Rolling deploy for both api and frontend on the app role.")
	require.Contains(t, d, `scp -p "${SCP_OPTS[@]}" "$PROJECT_DIR/deploy/scripts/sandbox-egress-gate.sh"`, "deploy ships the gate")
	routine := strings.Index(d, "Skipping supporting-service recreation for routine worker deploy")
	routineGate := strings.Index(d, "if ! DEPLOY_MODE=routine /opt/143/deploy/scripts/sandbox-egress-gate.sh; then")
	require.Positive(t, routineGate, "routine deploys run the gate too")
	require.Less(t, routine, routineGate)
	require.Less(t, routineGate, rolling, "before the worker rollout")
	reconcileFn := d[strings.Index(d, "run_worker_host_reconcile() {"):strings.Index(d, "remote_shell_quote() {")]
	require.Contains(t, reconcileFn, "if [ \"$DEPLOY_MODE\" = maintenance ]; then\n  date +%s > /opt/143/.static-egress-probe-defer\nelse\n  rm -f /opt/143/.static-egress-probe-defer\nfi\nsudo -n /opt/143/deploy/scripts/reconcile-worker-host.sh 143-sandbox",
		"maintenance reconciliation defers the proxy-dependent probe (the gate runs it through the replacement); routine reconciliation probes now")
	require.Contains(t, d, "mv /opt/143/deploy/scripts/sandbox-egress-gate.sh.new /opt/143/deploy/scripts/sandbox-egress-gate.sh")

	// Fresh provisioning and cloud-init start the proxy, run the gate, and
	// only then start the worker.
	provision, err := os.ReadFile("scripts/provision.sh")
	require.NoError(t, err)
	p := string(provision)
	proxyUp := strings.Index(p, "up -d --no-deps sandbox-egress-proxy")
	pGate := strings.Index(p, "  /opt/143/deploy/scripts/sandbox-egress-gate.sh\nSTART_PROXY")
	fullUp := strings.Index(p, "docker compose -f $COMPOSE_FILE_REMOTE up -d'\nSTART")
	require.Positive(t, proxyUp)
	require.Positive(t, pGate)
	require.Less(t, proxyUp, pGate)
	require.Less(t, pGate, fullUp, "provisioning gates the worker on the proxy and the static-egress probe")
	cloudInit, err := os.ReadFile("cloud-init/worker.yml")
	require.NoError(t, err)
	ci := string(cloudInit)
	ciGate := strings.Index(ci, "up -d --no-deps sandbox-egress-proxy' && /opt/143/deploy/scripts/sandbox-egress-gate.sh && touch /run/143-egress-ready")
	ciWorker := strings.Index(ci, "test -f /run/143-egress-ready && su - deploy -c 'cd /opt/143 && docker compose -f docker-compose.worker.yml up -d --remove-orphans'")
	require.Positive(t, ciGate)
	require.Positive(t, ciWorker)
	require.Less(t, ciGate, ciWorker)
}

// TestSandboxEgressGate runs sandbox-egress-gate.sh with a fake ss and a fake
// host reconciliation.
func TestSandboxEgressGate(t *testing.T) {
	t.Parallel()
	const all = "172.30.0.1:3130 172.30.0.1:3129 172.31.0.1:3130 172.31.0.1:3129"
	for _, tc := range []struct {
		name, listen, reconcile, mode    string
		marker, capability, noDeployMode bool
		wantErr                          string
		wantReconcile                    bool
	}{
		{name: "nothing deferred", listen: all},
		{name: "probed already (capability, no marker)", listen: all, capability: true},
		{name: "unrelated wildcard listeners aren't the proxy", listen: "0.0.0.0:3130 *:3129", wantErr: "isn't listening on both sandbox bridges"},
		{name: "proxy missing a listener", listen: "172.30.0.1:3130 172.30.0.1:3129 172.31.0.1:3130", wantErr: "isn't listening on both sandbox bridges"},
		{name: "egress off, proxy down, nothing deferred", mode: "off"},
		{name: "egress off but a probe was deferred", mode: "off", listen: all, marker: true, reconcile: `rm -f "$MARKER"; touch "$CAP"`, wantReconcile: true},
		{name: "egress off, proxy absent, probe deferred (direct route)", mode: "off", marker: true, reconcile: `rm -f "$MARKER"; touch "$CAP"`, wantReconcile: true},
		{name: "deferred probe now passes", listen: all, marker: true, reconcile: `rm -f "$MARKER"; touch "$CAP"`, wantReconcile: true},
		{name: "deferred probe passes without DEPLOY_MODE (provisioning)", listen: all, marker: true, noDeployMode: true, reconcile: `rm -f "$MARKER"; touch "$CAP"`, wantReconcile: true},
		{name: "probe deferred again", listen: all, marker: true, reconcile: `:`, wantErr: "didn't run through sandbox-egress-proxy", wantReconcile: true},
		{name: "probe fails", listen: all, marker: true, reconcile: `exit 1`, wantErr: "probe through sandbox-egress-proxy failed", wantReconcile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			require.NoError(t, os.MkdirAll(bin, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "ss"), []byte(fakeSSScript), 0o755))
			marker, capFile, called := filepath.Join(dir, "deferred"), filepath.Join(dir, "capable"), filepath.Join(dir, "reconciled")
			if tc.marker {
				require.NoError(t, os.WriteFile(marker, nil, 0o644))
			}
			if tc.capability {
				require.NoError(t, os.WriteFile(capFile, nil, 0o644))
			}
			reconcile := filepath.Join(dir, "reconcile.sh")
			require.NoError(t, os.WriteFile(reconcile, []byte("#!/usr/bin/env bash\ntouch \""+called+"\"\nMARKER=\""+marker+"\" CAP=\""+capFile+"\"\n"+tc.reconcile+"\n"), 0o755))
			// Run as if root so the fake reconciliation is called without sudo.
			script, err := filepath.Abs("scripts/sandbox-egress-gate.sh")
			require.NoError(t, err)
			cmd := exec.Command("bash", "-c", `id() { echo 0; }; export -f id; exec bash "$0"`, script)
			cmd.Env = append(os.Environ(),
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"FAKE_SS_LISTEN="+tc.listen,
				"SANDBOX_EGRESS_GATE_TIMEOUT_SECONDS=2",
				"STATIC_EGRESS_PROBE_DEFERRED_MARKER="+marker,
				"STATIC_EGRESS_CAPABILITY_FILE="+capFile,
				"RECONCILE_WORKER_HOST="+reconcile,
				"DEPLOY_MODE_FILE="+filepath.Join(dir, "deploy-mode"),
				"STATIC_EGRESS_PROBE_DEFER_REQUEST="+filepath.Join(dir, "defer-request"),
				"EGRESS_MODE_FILE="+filepath.Join(dir, "mode"),
			)
			if tc.mode != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "mode"), []byte(tc.mode+"\n"), 0o644))
			}
			if !tc.noDeployMode {
				cmd.Env = append(cmd.Env, "DEPLOY_MODE=maintenance")
			} else {
				cmd.Env = append(cmd.Env, "DEPLOY_MODE=")
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "defer-request"), []byte("1\n"), 0o644))
			out, err := cmd.CombinedOutput()
			if tc.wantErr != "" {
				require.Error(t, err, string(out))
				require.Contains(t, string(out), tc.wantErr)
			} else {
				require.NoError(t, err, string(out))
			}
			_, statErr := os.Stat(called)
			require.Equal(t, tc.wantReconcile, statErr == nil, "reconciliation called: %s", out)
			_, modeErr := os.Stat(filepath.Join(dir, "deploy-mode"))
			require.True(t, os.IsNotExist(modeErr), "the deploy-mode handoff file is removed")
			_, reqErr := os.Stat(filepath.Join(dir, "defer-request"))
			require.True(t, os.IsNotExist(reqErr), "the gate clears the deploy's defer request")
		})
	}
}

// sandbox-egress-gate.sh --check-ports finds listeners that would keep the
// proxy from binding its gateway addresses, before a deploy drains anything.
func TestSandboxEgressGateCheckPorts(t *testing.T) {
	t.Parallel()
	script, err := filepath.Abs("scripts/sandbox-egress-gate.sh")
	require.NoError(t, err)
	gw := "172.30.0.1:3130 172.30.0.1:3129 172.31.0.1:3130 172.31.0.1:3129"
	for _, tc := range []struct {
		name, listen, running string
		wantErr               bool
	}{
		{name: "nothing listening", running: "0"},
		{name: "unrelated ports", listen: "0.0.0.0:22 *:8080", running: "0"},
		{name: "wildcard IPv4 on a proxy port", listen: "0.0.0.0:3130", running: "1", wantErr: true},
		{name: "wildcard IPv6 on a proxy port", listen: "[::]:3129", running: "1", wantErr: true},
		{name: "the running proxy's own sockets", listen: gw, running: "1"},
		{name: "gateway sockets with no proxy running", listen: "172.30.0.1:3130", running: "0", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bin := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(bin, "ss"), []byte(fakeSSScript), 0o755))
			cmd := exec.Command("bash", script, "--check-ports")
			cmd.Env = append(os.Environ(),
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"FAKE_SS_LISTEN="+tc.listen,
				"SANDBOX_EGRESS_PROXY_RUNNING="+tc.running,
				"STATIC_EGRESS_PROBE_DEFER_REQUEST="+filepath.Join(bin, "defer-request"),
			)
			out, err := cmd.CombinedOutput()
			if tc.wantErr {
				require.Error(t, err, string(out))
				require.Contains(t, string(out), "couldn't bind its sandbox bridge gateways")
			} else {
				require.NoError(t, err, string(out))
			}
		})
	}
}

// sandbox-egress-gate.sh --mode prints the egress mode, read like every
// other reader, without touching the deploy's defer request.
func TestSandboxEgressGatePrintsMode(t *testing.T) {
	t.Parallel()
	script, err := filepath.Abs("scripts/sandbox-egress-gate.sh")
	require.NoError(t, err)
	for _, tc := range []struct{ name, content, want string }{
		{name: "missing", want: "log"},
		{name: "off", content: "off\n", want: "off"},
		{name: "enforce with comment", content: "# by hand\n enforce \n", want: "enforce"},
		{name: "unknown", content: "nope\n", want: "enforce"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			mode, request := filepath.Join(dir, "mode"), filepath.Join(dir, "defer-request")
			if tc.content != "" {
				require.NoError(t, os.WriteFile(mode, []byte(tc.content), 0o644))
			}
			require.NoError(t, os.WriteFile(request, []byte("1\n"), 0o644))
			cmd := exec.Command("bash", script, "--mode")
			cmd.Env = append(os.Environ(), "EGRESS_MODE_FILE="+mode, "STATIC_EGRESS_PROBE_DEFER_REQUEST="+request)
			out, err := cmd.Output()
			require.NoError(t, err)
			require.Equal(t, tc.want+"\n", string(out))
			_, err = os.Stat(request)
			require.NoError(t, err, "--mode leaves the defer request alone")
		})
	}
}

// sudo drops the environment, so the gate hands the variables it is told to
// (file locations) to reconciliation explicitly, and nothing else. Without
// any (fleet workers), sudo runs the reconciler itself: the deploy user's
// sudoers grant covers only that command.
func TestSandboxEgressGateHandsVariablesThroughSudo(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("the gate doesn't use sudo as root")
	}
	for _, tc := range []struct {
		name, envList, wantSeen, wantFirstArg string
	}{
		{name: "single-node", envList: "SINGLE_NODE_COMPOSE_FILE STATIC_EGRESS_ENV_FILE SINGLE_NODE_DATA_DIR", wantSeen: "/srv/143/docker-compose.single-node.yml|/srv/143/static-egress.env|\n", wantFirstArg: "env"},
		{name: "fleet", wantSeen: "||\n", wantFirstArg: "reconcile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			require.NoError(t, os.MkdirAll(bin, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "ss"), []byte(fakeSSScript), 0o755))
			// A sudo that records its command and clears the environment,
			// like the real one.
			sudoArgs := filepath.Join(dir, "sudo-args")
			require.NoError(t, os.WriteFile(filepath.Join(bin, "fakesudo"), []byte("#!/usr/bin/env bash\nprintf '%s\\n' \"$@\" > \""+sudoArgs+"\"\nexec env -i PATH=\"$PATH\" \"$@\"\n"), 0o755))
			marker, capFile, seen := filepath.Join(dir, "deferred"), filepath.Join(dir, "capable"), filepath.Join(dir, "seen")
			require.NoError(t, os.WriteFile(marker, nil, 0o644))
			reconcile := filepath.Join(dir, "reconcile")
			require.NoError(t, os.WriteFile(reconcile, []byte("#!/usr/bin/env bash\n"+
				"printf '%s|%s|%s\\n' \"${SINGLE_NODE_COMPOSE_FILE:-}\" \"${STATIC_EGRESS_ENV_FILE:-}\" \"${UNLISTED:-}\" > \""+seen+"\"\n"+
				"rm -f \""+marker+"\"; touch \""+capFile+"\"\n"), 0o755))
			script, err := filepath.Abs("scripts/sandbox-egress-gate.sh")
			require.NoError(t, err)
			cmd := exec.Command("bash", script)
			cmd.Env = append(os.Environ(),
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"FAKE_SS_LISTEN=172.30.0.1:3130 172.30.0.1:3129 172.31.0.1:3130 172.31.0.1:3129",
				"SANDBOX_EGRESS_GATE_TIMEOUT_SECONDS=2",
				"STATIC_EGRESS_PROBE_DEFERRED_MARKER="+marker,
				"STATIC_EGRESS_CAPABILITY_FILE="+capFile,
				"RECONCILE_WORKER_HOST="+reconcile,
				"STATIC_EGRESS_PROBE_DEFER_REQUEST="+filepath.Join(dir, "defer-request"),
				"EGRESS_MODE_FILE="+filepath.Join(dir, "mode"),
				"SANDBOX_EGRESS_GATE_SUDO=fakesudo",
				"SANDBOX_EGRESS_GATE_RECONCILE_ENV="+tc.envList,
				"SINGLE_NODE_COMPOSE_FILE=/srv/143/docker-compose.single-node.yml",
				"STATIC_EGRESS_ENV_FILE=/srv/143/static-egress.env",
				"UNLISTED=not-passed",
			)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
			got, err := os.ReadFile(seen)
			require.NoError(t, err)
			require.Equal(t, tc.wantSeen, string(got), "listed variables that are set reach reconciliation; others don't")
			args, err := os.ReadFile(sudoArgs)
			require.NoError(t, err)
			first := strings.SplitN(string(args), "\n", 2)[0]
			if tc.wantFirstArg == "reconcile" {
				require.Equal(t, reconcile, first, "sudo runs the reconciler itself")
			} else {
				require.Equal(t, tc.wantFirstArg, first)
			}
		})
	}
}

// make single-node-up starts the egress proxy and runs the egress gate before
// starting the combined API and worker.
func TestSingleNodeUpGatesOnEgressProxy(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../Makefile")
	require.NoError(t, err)
	mk := string(data)
	target := mk[strings.Index(mk, "single-node-up:"):strings.Index(mk, "single-node-down:")]
	proxyUp := strings.Index(target, "up -d --no-deps sandbox-egress-proxy")
	gate := strings.Index(target, "./deploy/scripts/sandbox-egress-gate.sh ||")
	fullUp := strings.LastIndex(target, "docker-compose.single-node.yml up -d")
	require.Positive(t, proxyUp)
	require.Positive(t, gate)
	require.Less(t, proxyUp, gate)
	require.Less(t, gate, fullUp, "the API/worker start only after the gate passes")
	require.Contains(t, target, `RECONCILE_WORKER_HOST="$(CURDIR)/deploy/scripts/prepare-single-node.sh"`, "a deferred probe is retried through this checkout's preparation, not the fleet path")
	require.Contains(t, target, "SANDBOX_EGRESS_GATE_SUDO=sudo", "sudo may prompt in an interactive make")
	require.Contains(t, target, `SANDBOX_EGRESS_GATE_RECONCILE_ENV="SINGLE_NODE_ENV_FILE SINGLE_NODE_DEFAULT_NETWORK SINGLE_NODE_COMPOSE_FILE SINGLE_NODE_DATA_DIR STATIC_EGRESS_ENV_FILE STATIC_EGRESS_SECRETS_FILE"`)

	// Every startup instruction points at the gated target.
	for _, path := range []string{"scripts/prepare-single-node.sh", "../docker-compose.single-node.yml", "../.env.single-node.example"} {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Contains(t, string(data), "make single-node-up", path)
		require.NotContains(t, string(data), "single-node.yml up -d", "%s should not tell operators to skip the egress gate", path)
	}
}
