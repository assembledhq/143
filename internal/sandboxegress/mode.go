package sandboxegress

import (
	"bufio"
	"fmt"
	"io"
	"strings"
)

// Mode is the per-host enforcement mode, read from
// /etc/143/sandbox-egress/mode (the firewall reads the same file).
type Mode string

const (
	// ModeOff: no redirect and no default-deny; sandboxes reach the internet
	// directly, as before this policy existed.
	ModeOff Mode = "off"
	// ModeLog: traffic is redirected through the proxy and checked, but
	// nothing is blocked. Would-be denials are logged.
	ModeLog Mode = "log"
	// ModeEnforce: hosts outside the allowlist and non-HTTP(S) traffic are
	// blocked and logged.
	ModeEnforce Mode = "enforce"
)

// DefaultMode applies when the mode file is missing or has no value. It
// never blocks, so a host that hasn't been switched on explicitly keeps
// working. A mode file that exists but can't be read, or holds an unknown
// value, fails closed to ModeEnforce (sandbox-firewall.sh does the same).
const DefaultMode = ModeLog

// modeSpace is the whitespace trimmed around a mode value: POSIX [[:space:]]
// in the C locale, which is what the shell readers trim, so the proxy and
// sandbox-firewall.sh always agree on the mode.
const modeSpace = " \t\n\v\f\r"

// ParseMode parses a mode name. Only surrounding whitespace is ignored.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(strings.Trim(s, modeSpace)); m {
	case ModeOff, ModeLog, ModeEnforce:
		return m, nil
	default:
		return "", fmt.Errorf("unknown sandbox egress mode %q (want off, log or enforce)", s)
	}
}

func parseModeFile(r io.Reader) Mode {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.Trim(sc.Text(), modeSpace)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if m, err := ParseMode(line); err == nil {
			return m
		}
		return ModeEnforce // unknown value: fail closed
	}
	if sc.Err() != nil {
		return ModeEnforce // read error: fail closed
	}
	return DefaultMode
}

// ParseAllowlistFile reads one rule per line; blank lines and # comments are
// ignored. Invalid rules are returned as errors.
func ParseAllowlistFile(r io.Reader) ([]string, error) {
	var rules []string
	sc := bufio.NewScanner(r)
	line := 0
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if i := strings.Index(text, "#"); i >= 0 {
			text = strings.TrimSpace(text[:i])
		}
		if text == "" {
			continue
		}
		rule, err := NormalizeHostRule(text)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		rules = append(rules, rule)
	}
	return rules, sc.Err()
}
