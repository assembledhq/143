// Command lint-logs keeps personal data out of new log lines. It scans
// non-test Go files for zerolog fields and messages and fails when a field key,
// or a variable or struct field being logged, names personal data: email
// addresses, people's names, usernames and logins, client IP addresses, user
// agents, phone numbers, postal addresses, or government, financial, and
// birth-date identifiers. Log the stable ID (user_id) instead.
//
// A statement that genuinely needs the value opts out with a comment on the
// line above it (the reason clause is required):
//
//	// lint:allow-log-pii reason="abuse investigation needs the client IP"
//	logger.Warn().Str("ip", ip).Msg("rate limit exceeded")
//
// Findings that predate this lint are listed in cmd/lint-logs/baseline.txt,
// matched by file, function, and subject so line shifts do not churn it. The
// lint fails on findings missing from the baseline and on baseline entries that
// no longer match. -prune-baseline only removes entries, so the list can only
// shrink.
//
// Run via `make lint-logs` or directly: `go run ./cmd/lint-logs`.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	baselinePath   = "cmd/lint-logs/baseline.txt"
	baselineHeader = `# Log statements that wrote personal data before cmd/lint-logs existed.
# Do not add entries: fix the log line, or annotate it with
# // lint:allow-log-pii reason="..." when the value is genuinely required.
# Drop entries for fixed findings with: go run ./cmd/lint-logs -prune-baseline
`
)

var skippedDirs = set(".git", "bin", "frontend", "node_modules", "testdata", "vendor")

func main() {
	prune := flag.Bool("prune-baseline", false, "remove baseline entries that no longer match the code")
	flag.Parse()
	os.Exit(run(".", baselinePath, *prune, os.Stdout, os.Stderr))
}

func run(root, baselineRel string, prune bool, stdout, stderr io.Writer) int {
	findings, markerErrors, scanned, err := scan(root)
	if err != nil {
		fmt.Fprintf(stderr, "lint-logs: %v\n", err)
		return 2
	}
	baselineFile := filepath.Join(root, baselineRel)
	baseline, err := readBaseline(baselineFile)
	if err != nil {
		fmt.Fprintf(stderr, "lint-logs: %v\n", err)
		return 2
	}
	matched, newFindings, stale := compareToBaseline(findings, baseline)

	if prune && len(stale) > 0 {
		if err := os.WriteFile(baselineFile, []byte(formatBaseline(matched)), 0o600); err != nil {
			fmt.Fprintf(stderr, "lint-logs: write baseline: %v\n", err)
			return 2
		}
		fmt.Fprintf(stdout, "lint-logs: removed %d stale baseline entries\n", len(stale))
		stale = nil
	}

	if len(newFindings) == 0 && len(stale) == 0 && len(markerErrors) == 0 {
		fmt.Fprintf(stdout, "lint-logs: OK — scanned %d file(s); %d pre-existing finding(s) remain in %s\n", scanned, len(matched), baselineRel)
		return 0
	}
	if len(newFindings) > 0 {
		fmt.Fprintln(stderr, "lint-logs: log statements that write personal data")
		for _, f := range newFindings {
			fmt.Fprintln(stderr, "  "+f.String())
		}
		fmt.Fprintln(stderr, "Logs are retained, shipped off-host, and searchable. Log the stable ID instead")
		fmt.Fprintln(stderr, "(user_id, slack_user_id), or drop the field. If the value is genuinely required,")
		fmt.Fprintln(stderr, `add a comment above the statement: // lint:allow-log-pii reason="..."`)
	}
	for _, m := range markerErrors {
		fmt.Fprintln(stderr, "lint-logs: "+m)
	}
	if len(stale) > 0 {
		fmt.Fprintf(stderr, "lint-logs: %s lists findings that no longer exist:\n", baselineRel)
		for _, s := range stale {
			fmt.Fprintln(stderr, "  "+s)
		}
		fmt.Fprintln(stderr, "Remove them with: go run ./cmd/lint-logs -prune-baseline")
	}
	return 1
}

func scan(root string) ([]finding, []string, int, error) {
	var findings []finding
	var markerErrors []string
	scanned := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (skippedDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		// #nosec G304 -- path comes from walking the repository tree, not user input.
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		result, err := checkSource(filepath.ToSlash(rel), src)
		if err != nil {
			return err
		}
		scanned++
		findings = append(findings, result.findings...)
		markerErrors = append(markerErrors, result.markerErrors...)
		return nil
	})
	sort.SliceStable(findings, func(i, j int) bool {
		if findings[i].File != findings[j].File {
			return findings[i].File < findings[j].File
		}
		return findings[i].Line < findings[j].Line
	})
	return findings, markerErrors, scanned, err
}

func readBaseline(path string) (map[string]int, error) {
	// #nosec G304 -- path is the repository's baseline file, not user input.
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]int{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open baseline: %w", err)
	}
	defer func() { _ = f.Close() }()

	entries := map[string]int{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if line := scanner.Text(); line != "" && !strings.HasPrefix(line, "#") {
			entries[line]++
		}
	}
	return entries, scanner.Err()
}

// compareToBaseline counts entries, so a function that already logged an email
// once cannot add a second email log.
func compareToBaseline(findings []finding, baseline map[string]int) (matched, newFindings []finding, stale []string) {
	remaining := make(map[string]int, len(baseline))
	for k, v := range baseline {
		remaining[k] = v
	}
	for _, f := range findings {
		if key := f.baselineKey(); remaining[key] > 0 {
			remaining[key]--
			matched = append(matched, f)
			continue
		}
		newFindings = append(newFindings, f)
	}
	for k, v := range remaining {
		for i := 0; i < v; i++ {
			stale = append(stale, strings.ReplaceAll(k, "\t", "  "))
		}
	}
	sort.Strings(stale)
	return matched, newFindings, stale
}

func formatBaseline(findings []finding) string {
	keys := make([]string, 0, len(findings))
	for _, f := range findings {
		keys = append(keys, f.baselineKey())
	}
	sort.Strings(keys)
	return baselineHeader + strings.Join(append(keys, ""), "\n")
}
