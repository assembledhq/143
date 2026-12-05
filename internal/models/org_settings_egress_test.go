package models

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSandboxNetworkSettingsValidate(t *testing.T) {
	t.Parallel()
	require.NoError(t, SandboxNetworkSettings{EgressAllowedHosts: []string{"api.stripe.com", "*.example.org"}}.Validate())
	require.NoError(t, SandboxNetworkSettings{}.Validate())

	for _, bad := range []string{"10.0.0.1", "*", "*.com", "https://api.stripe.com", "api.stripe.com:443"} {
		err := SandboxNetworkSettings{EgressAllowedHosts: []string{bad}}.Validate()
		assert.Error(t, err, bad)
	}
	many := make([]string, MaxSandboxEgressAllowedHosts+1)
	for i := range many {
		many[i] = "h" + strings.Repeat("a", i%5) + ".example.com"
	}
	assert.ErrorContains(t, SandboxNetworkSettings{EgressAllowedHosts: many}.Validate(), "at most")

	err := ValidateSettingsModels(OrgSettings{SandboxNetwork: SandboxNetworkSettings{EgressAllowedHosts: []string{"10.0.0.1"}}})
	assert.ErrorContains(t, err, "sandbox_network.egress_allowed_hosts")
}
