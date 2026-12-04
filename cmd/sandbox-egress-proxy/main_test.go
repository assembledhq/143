package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStaticEgressConfigUsesInstallerValues(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "static-egress.env")
	require.NoError(t, os.WriteFile(path, []byte("STATIC_EGRESS_WG_INTERFACE=wg-custom\nSTATIC_EGRESS_FWMARK=0x2a\n"), 0o644))

	env := map[string]string{"SANDBOX_EGRESS_STATIC_FILE": path}
	mark, iface := staticEgressConfig(func(k string) string { return env[k] }, 0x143, "wg-egress", zerolog.Nop())()
	assert.Equal(t, 0x2a, mark, "the installer's mark")
	assert.Equal(t, "wg-custom", iface, "the installer's interface")

	env["STATIC_EGRESS_WG_INTERFACE"] = "wg-explicit"
	mark, iface = staticEgressConfig(func(k string) string { return env[k] }, 0x143, "wg-explicit", zerolog.Nop())()
	assert.Equal(t, "wg-explicit", iface, "an explicit proxy env value wins")
	assert.Equal(t, 0x2a, mark)

	missing := map[string]string{"SANDBOX_EGRESS_STATIC_FILE": filepath.Join(dir, "absent")}
	mark, iface = staticEgressConfig(func(k string) string { return missing[k] }, 0x143, "wg-egress", zerolog.Nop())()
	assert.Equal(t, 0x143, mark, "defaults without a recorded file")
	assert.Equal(t, "wg-egress", iface)
}

func TestParseFWMarkUnsigned32(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]int{"0x143": 0x143, "323": 323, "0x80000000": 0x80000000, "0xffffffff": 0xffffffff, " 0x2a ": 0x2a} {
		got, err := parseFWMark(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, bad := range []string{"0", "-1", "0x100000000", "mark", ""} {
		_, err := parseFWMark(bad)
		assert.Error(t, err, bad)
	}
}

func TestStaticEgressConfigHighBitMark(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "static-egress.env")
	require.NoError(t, os.WriteFile(path, []byte("STATIC_EGRESS_FWMARK=0x80000143\n"), 0o644))
	mark, _ := staticEgressConfig(func(k string) string {
		if k == "SANDBOX_EGRESS_STATIC_FILE" {
			return path
		}
		return ""
	}, 0x143, "wg-egress", zerolog.Nop())()
	assert.Equal(t, 0x80000143, mark, "a valid high-bit mark is used, not dropped")
}

// --check-config catches what would stop the proxy at startup, such as a
// malformed operator allowlist, without listening.
func TestCheckConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	allowlist := filepath.Join(dir, "allowlist")
	env := map[string]string{
		"SANDBOX_EGRESS_BRIDGES":        "143-sandbox=172.30.0.0/24,143-sandbox-static-egress=172.31.0.0/24:static",
		"SANDBOX_EGRESS_ALLOWLIST_FILE": allowlist,
	}
	getenv := func(k string) string { return env[k] }

	require.NoError(t, checkConfig(getenv), "no operator allowlist")
	require.NoError(t, os.WriteFile(allowlist, []byte("# extra\npkgs.example.com\n*.cdn.example.org\n"), 0o644))
	require.NoError(t, checkConfig(getenv), "a valid operator allowlist")
	require.NoError(t, os.WriteFile(allowlist, []byte("not a host!\n"), 0o644))
	require.Error(t, checkConfig(getenv), "a malformed operator allowlist")

	env["SANDBOX_EGRESS_BRIDGES"] = ""
	require.Error(t, checkConfig(getenv), "missing bridges")
}
