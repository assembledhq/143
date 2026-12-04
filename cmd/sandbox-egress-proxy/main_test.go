package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStaticEgressConfigUsesInstallerValues(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "static-egress.env")
	require.NoError(t, os.WriteFile(path, []byte("STATIC_EGRESS_WG_INTERFACE=wg-custom\nSTATIC_EGRESS_FWMARK=0x2a\n"), 0o644))

	env := map[string]string{"SANDBOX_EGRESS_STATIC_FILE": path}
	mark, iface := staticEgressConfig(func(k string) string { return env[k] }, 0x143, "wg-egress")()
	assert.Equal(t, 0x2a, mark, "the installer's mark")
	assert.Equal(t, "wg-custom", iface, "the installer's interface")

	env["STATIC_EGRESS_WG_INTERFACE"] = "wg-explicit"
	mark, iface = staticEgressConfig(func(k string) string { return env[k] }, 0x143, "wg-explicit")()
	assert.Equal(t, "wg-explicit", iface, "an explicit proxy env value wins")
	assert.Equal(t, 0x2a, mark)

	missing := map[string]string{"SANDBOX_EGRESS_STATIC_FILE": filepath.Join(dir, "absent")}
	mark, iface = staticEgressConfig(func(k string) string { return missing[k] }, 0x143, "wg-egress")()
	assert.Equal(t, 0x143, mark, "defaults without a recorded file")
	assert.Equal(t, "wg-egress", iface)
}
