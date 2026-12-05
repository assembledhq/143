package sandboxegress

import (
	_ "embed"
	"fmt"
	"net/url"
	"strings"
)

//go:embed base_allowlist.txt
var baseAllowlistText string

// BaseRules returns the built-in allowlist rules.
func BaseRules() []string {
	rules, err := ParseAllowlistFile(strings.NewReader(baseAllowlistText))
	if err != nil {
		// The file is embedded and covered by TestBaseAllowlistParses.
		panic(fmt.Sprintf("sandboxegress: invalid base allowlist: %v", err))
	}
	return rules
}

// HostFromURL returns the allowlist rule for a URL's host, or "" when the
// URL is empty, unparseable or points at an IP address.
func HostFromURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	rule, err := NormalizeHostRule(u.Hostname())
	if err != nil {
		return ""
	}
	return rule
}
