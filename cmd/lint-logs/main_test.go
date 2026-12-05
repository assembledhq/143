package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClassifyName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		expected category
	}{
		{name: "email", expected: categoryEmail},
		{name: "creatorEmail", expected: categoryEmail},
		{name: "emails", expected: categoryEmail},
		{name: "phone_number", expected: categoryPhone},
		{name: "display_name", expected: categoryPersonName},
		{name: "inviterName", expected: categoryPersonName},
		{name: "github_login", expected: categoryAccountHandle},
		{name: "GitHubUsername", expected: categoryAccountHandle},
		{name: "slack_handle", expected: categoryAccountHandle},
		{name: "ip", expected: categoryIPAddress},
		{name: "client_ip", expected: categoryIPAddress},
		{name: "RemoteAddr", expected: categoryIPAddress},
		{name: "user_agent", expected: categoryUserAgent},
		{name: "billing_address", expected: categoryPostalAddress},
		{name: "date_of_birth", expected: categorySensitiveID},

		{name: "email_domain"},
		{name: "user_id"},
		{name: "slack_user_id"},
		{name: "login_method"},
		{name: "name"},
		{name: "container_name"},
		{name: "repo_full_name"},
		{name: "handle"},
		{name: "container_ip"},
		{name: "addr"},
		{name: "agent"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := classifyName(tt.name)
			require.Equal(t, tt.expected, got, "classifyName(%q) should return the expected category", tt.name)
			require.Equal(t, tt.expected != "", ok, "classifyName(%q) should report whether it matched", tt.name)
		})
	}
}

func TestCheckSource(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                 string
		body                 string
		expected             []finding
		expectedMarkerErrors []string
	}{
		{
			name:     "flags a personal-data field key",
			body:     `logger.Info().Str("email", v).Msg("invited")`,
			expected: []finding{testFinding(4, categoryEmail, `field "email"`)},
		},
		{
			name:     "flags a personal-data struct field under an innocuous key",
			body:     `logger.Info().Str("to", user.Email).Msg("sent")`,
			expected: []finding{testFinding(4, categoryEmail, "value user.Email")},
		},
		{
			name:     "flags a person's Name field by its receiver",
			body:     `logger.Info().Str("inviter", currentUser.Name).Msg("sent")`,
			expected: []finding{testFinding(4, categoryPersonName, "value currentUser.Name")},
		},
		{
			name:     "flags Msgf arguments and Msg concatenation",
			body:     `logger.Info().Msgf("sent to %s", email); logger.Info().Msg("failed for " + login)`,
			expected: []finding{testFinding(4, categoryEmail, "value email"), testFinding(4, categoryAccountHandle, "value login")},
		},
		{
			name: "reports each field of a multi-line chain at its own line",
			body: `logger.Info().
		Str("email", body.Email).
		Str("role", body.Role).
		Str("github_username", body.GitHubUsername).
		Msg("invitation created")`,
			expected: []finding{testFinding(7, categoryAccountHandle, `field "github_username"`), testFinding(5, categoryEmail, `field "email"`)},
		},
		{
			name: "ignores metadata, IDs, derived values, and non-person names",
			body: `logger.Info().Str("email_domain", d).Bool("email_verified", ok).Str("user_id", user.ID.String()).
		Str("hash", hashEmail(email)).Str("repo", repo.FullName).Str("service", svc.Name).Str("container_ip", containerIP).
		Msg("failed to send verification email")`,
		},
		{
			name: "allows every field of an annotated statement",
			body: `// lint:allow-log-pii reason="abuse investigation needs the client IP"
	logger.Warn().
		Str("ip", ip).
		Str("email", e).
		Msg("rate limited")`,
		},
		{
			name: "allows only the field an inline annotation precedes",
			body: `logger.Warn().
		// lint:allow-log-pii reason="abuse investigation needs the client IP"
		Str("ip", ip).
		Str("email", e).
		Msg("rate limited")`,
			expected: []finding{testFinding(7, categoryEmail, `field "email"`)},
		},
		{
			name: "rejects an annotation without a reason",
			body: `// lint:allow-log-pii
	logger.Warn().Str("ip", ip).Msg("rate limited")`,
			expected:             []finding{testFinding(5, categoryIPAddress, `field "ip"`)},
			expectedMarkerErrors: []string{`x.go:4: lint:allow-log-pii needs a reason="..." clause`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result, err := checkSource("x.go", []byte("package x\n\nfunc f() {\n\t"+tt.body+"\n}\n"))
			require.NoError(t, err, "checkSource should parse the fixture")
			require.Equal(t, tt.expected, result.findings, "checkSource should report exactly the expected findings")
			require.Equal(t, tt.expectedMarkerErrors, result.markerErrors, "checkSource should report malformed opt-outs")
		})
	}
}

func TestCheckSourceNamesMethods(t *testing.T) {
	t.Parallel()

	result, err := checkSource("x.go", []byte("package x\n\nfunc (h *TeamHandler) Invite() { logger.Info().Str(\"email\", e).Send() }\n"))
	require.NoError(t, err, "checkSource should parse the fixture")
	require.Equal(t, []finding{{File: "x.go", Line: 3, Func: "(*TeamHandler).Invite", Category: categoryEmail, Subject: `field "email"`}},
		result.findings, "finding should name the enclosing method with its receiver")
}

func TestRun(t *testing.T) {
	t.Parallel()

	const emailLog = "package x\n\nfunc Invite() {\n\tlogger.Info().Str(\"email\", e).Msg(\"invited\")\n}\n"
	emailEntry := "internal/x/x.go\tInvite\tfield \"email\"\n"
	staleEntry := "internal/x/gone.go\tOld\tfield \"ip\"\n"

	tests := []struct {
		name             string
		baseline         string
		prune            bool
		expectedCode     int
		expectedStderr   string
		expectedBaseline string
	}{
		{
			name:             "passes a baselined finding",
			baseline:         baselineHeader + emailEntry,
			expectedCode:     0,
			expectedBaseline: baselineHeader + emailEntry,
		},
		{
			name:             "fails a new finding",
			baseline:         baselineHeader,
			expectedCode:     1,
			expectedStderr:   "internal/x/x.go:4: Invite logs an email address (field \"email\")",
			expectedBaseline: baselineHeader,
		},
		{
			name:             "fails a stale baseline entry",
			baseline:         baselineHeader + emailEntry + staleEntry,
			expectedCode:     1,
			expectedStderr:   "internal/x/gone.go  Old  field \"ip\"",
			expectedBaseline: baselineHeader + emailEntry + staleEntry,
		},
		{
			name:             "prunes stale entries and keeps matched ones",
			baseline:         baselineHeader + emailEntry + staleEntry,
			prune:            true,
			expectedCode:     0,
			expectedBaseline: baselineHeader + emailEntry,
		},
		{
			name:             "pruning never adds new findings",
			baseline:         baselineHeader + staleEntry,
			prune:            true,
			expectedCode:     1,
			expectedStderr:   "internal/x/x.go:4: Invite logs an email address (field \"email\")",
			expectedBaseline: baselineHeader,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "internal", "x", "x.go"), emailLog)
			writeFile(t, filepath.Join(root, "internal", "x", "x_test.go"), emailLog)
			writeFile(t, filepath.Join(root, "frontend", "x.go"), emailLog)
			writeFile(t, filepath.Join(root, "baseline.txt"), tt.baseline)

			var stdout, stderr bytes.Buffer
			code := run(root, "baseline.txt", tt.prune, &stdout, &stderr)

			require.Equal(t, tt.expectedCode, code, "run should return the expected exit code; stderr: %s", stderr.String())
			require.Contains(t, stderr.String(), tt.expectedStderr, "run should explain the failure")
			got, err := os.ReadFile(filepath.Join(root, "baseline.txt"))
			require.NoError(t, err, "baseline should remain readable")
			require.Equal(t, tt.expectedBaseline, string(got), "baseline should change only when pruning stale entries")
		})
	}
}

func testFinding(line int, cat category, subject string) finding {
	return finding{File: "x.go", Line: line, Func: "f", Category: cat, Subject: subject}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750), "fixture directory should be created")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600), "fixture file should be written")
}
