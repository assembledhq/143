package providers

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/assembledhq/143/internal/services/agent"
)

func TestSandboxEgressHosts(t *testing.T) {
	t.Parallel()
	got := SandboxEgressHosts(
		[]string{"api.stripe.com", " *.Example.org ", "10.0.0.1", "not a host", "api.stripe.com"},
		map[string]string{
			"ANTHROPIC_BASE_URL": "https://llm-gateway.example.com/v1",
			"INTERNAL_API_URL":   "https://143.example.com/api/v1/internal",
			"MEZMO_BASE_URL":     "http://10.1.2.3:8080",
			"PAGERDUTY_API_URL":  "",
			"GITHUB_TOKEN":       "https://ignored.example.com",
			"REPO_THING_API_URL": "https://not-on-the-key-list.example.com",
		},
	)
	assert.Equal(t, []string{"*.example.org", "143.example.com", "api.stripe.com"}, got,
		"org hosts plus the platform API host, validated (no IPs), de-duplicated and sorted; provider base URLs (possibly from a personal credential) are not granted")
	assert.Empty(t, SandboxEgressHosts(nil, nil))
}

func TestSandboxContainerLabelsCarryEgressHosts(t *testing.T) {
	t.Parallel()
	labels := sandboxContainerLabels(agent.SandboxConfig{
		OrgID: "org-1",
		Env:   map[string]string{"OPENAI_BASE_URL": "https://proxy.example.net", "INTERNAL_API_URL": "https://143.example.com/api"},
	}, time.Unix(0, 0))
	assert.Equal(t, "143.example.com", labels[SandboxLabelEgressHosts], "only the platform API host; org hosts come from the worker-published file")

	labels = sandboxContainerLabels(agent.SandboxConfig{OrgID: "org-1"}, time.Unix(0, 0))
	_, ok := labels[SandboxLabelEgressHosts]
	assert.False(t, ok, "no label when there are no extra hosts")
}

func TestNPMSetupLabelsCarryPrivateRegistryHosts(t *testing.T) {
	t.Parallel()
	labels := npmSetupLabels(&agent.Sandbox{OrgID: "org-1", SessionID: "s-1"}, []npmSetupCredential{
		{Registry: "https://npm.pkg.example.com/"},
		{Registry: "https://registry.internal.example.org/npm/"},
	})
	assert.Equal(t, "package_setup", labels[SandboxLabelType])
	assert.Equal(t, "npm.pkg.example.com,registry.internal.example.org", labels[SandboxLabelEgressHosts])
}
