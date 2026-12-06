// Package sandboxegress implements the egress policy for agent sandboxes:
// a hostname allowlist and the transparent proxy that enforces it.
//
// Sandboxes on the worker bridges can open outbound connections only on TCP
// 80 and 443. The host firewall redirects those to this proxy, which reads
// the hostname from the TLS ClientHello (SNI) or the HTTP Host header, checks
// it against the allowlist and, if allowed, connects to that hostname itself.
// Everything else leaving the bridges is dropped by the firewall
// (deploy/scripts/sandbox-firewall.sh).
package sandboxegress

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"
)

// MaxHostRuleLength bounds a single allowlist entry (a DNS name is at most
// 253 characters; the "*." prefix adds two).
const MaxHostRuleLength = 255

// Allowlist matches hostnames against exact names and "*.suffix" rules.
// A "*.example.com" rule matches any subdomain of example.com but not
// example.com itself. The zero value allows nothing. Values are immutable
// once built.
type Allowlist struct {
	exact    map[string]struct{}
	suffixes []string // each starts with "."
}

// NewAllowlist builds an allowlist from rules. Every rule must be valid
// (see NormalizeHostRule).
func NewAllowlist(rules []string) (Allowlist, error) {
	return Allowlist{}.With(rules)
}

// With returns a copy of the allowlist extended with rules.
func (a Allowlist) With(rules []string) (Allowlist, error) {
	out := Allowlist{exact: make(map[string]struct{}, len(a.exact)+len(rules))}
	for h := range a.exact {
		out.exact[h] = struct{}{}
	}
	out.suffixes = append(out.suffixes, a.suffixes...)
	for _, raw := range rules {
		rule, err := NormalizeHostRule(raw)
		if err != nil {
			return Allowlist{}, err
		}
		if suffix, ok := strings.CutPrefix(rule, "*"); ok {
			out.suffixes = append(out.suffixes, suffix)
		} else {
			out.exact[rule] = struct{}{}
		}
	}
	sort.Strings(out.suffixes)
	return out, nil
}

// Allows reports whether host (already normalized or not) is allowed.
func (a Allowlist) Allows(host string) bool {
	h, err := NormalizeHostname(host)
	if err != nil {
		return false
	}
	if _, ok := a.exact[h]; ok {
		return true
	}
	for _, suffix := range a.suffixes {
		if strings.HasSuffix(h, suffix) && len(h) > len(suffix) {
			return true
		}
	}
	return false
}

// Len returns the number of rules.
func (a Allowlist) Len() int { return len(a.exact) + len(a.suffixes) }

// NormalizeHostRule validates an allowlist entry and returns its canonical
// form: a lower-case DNS name, optionally prefixed with "*." Bare "*", IP
// literals, ports, schemes and paths are rejected, as are wildcards that
// would cover a whole top-level domain ("*.com").
func NormalizeHostRule(rule string) (string, error) {
	r := strings.TrimSpace(rule)
	if len(r) > MaxHostRuleLength {
		return "", fmt.Errorf("allowlist entry is longer than %d characters", MaxHostRuleLength)
	}
	if rest, ok := strings.CutPrefix(r, "*."); ok {
		h, err := NormalizeHostname(rest)
		if err != nil {
			return "", fmt.Errorf("allowlist entry %q: %w", rule, err)
		}
		if !strings.Contains(h, ".") {
			return "", fmt.Errorf("allowlist entry %q: a wildcard must cover a domain below the top level", rule)
		}
		return "*." + h, nil
	}
	h, err := NormalizeHostname(r)
	if err != nil {
		return "", fmt.Errorf("allowlist entry %q: %w", rule, err)
	}
	return h, nil
}

// NormalizeHostname lower-cases a DNS hostname, drops a trailing dot and
// validates it. IP literals are rejected: the policy is defined on names.
func NormalizeHostname(host string) (string, error) {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return "", fmt.Errorf("empty hostname")
	}
	if len(h) > 253 {
		return "", fmt.Errorf("hostname is longer than 253 characters")
	}
	if _, err := netip.ParseAddr(strings.Trim(h, "[]")); err == nil {
		return "", fmt.Errorf("IP addresses are not allowed; use a hostname")
	}
	for label := range strings.SplitSeq(h, ".") {
		if label == "" || len(label) > 63 {
			return "", fmt.Errorf("invalid hostname %q", host)
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return "", fmt.Errorf("invalid hostname %q", host)
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return "", fmt.Errorf("invalid hostname %q", host)
			}
		}
	}
	return h, nil
}
