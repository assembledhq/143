package sandboxegress

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/rs/zerolog"
)

// Org hosts file: one line per org with extra egress hosts,
// "org_id TAB host,host". The worker writes it from the orgs' current
// sandbox_network.egress_allowed_hosts settings; the proxy reads it for each
// connection by the container's org. Because it is re-published from the
// database, removing a host from an org's settings takes effect for running
// containers too (labels on a container can't change after it is created).

// PlatformHostsKey is the org-hosts file entry that applies to every
// sandbox on the host: the 143 API, which every sandbox's 143-tools calls
// whatever configuration its container was created with.
const PlatformHostsKey = "*"

// ParseOrgHosts parses the org hosts file. Invalid lines and rules are
// skipped: an org without a valid entry gets the base allowlist only.
func ParseOrgHosts(r io.Reader) map[string][]string {
	out := map[string][]string{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		org, hosts, ok := strings.Cut(sc.Text(), "\t")
		if !ok || strings.TrimSpace(org) == "" {
			continue
		}
		var rules []string
		for h := range strings.SplitSeq(hosts, ",") {
			if rule, err := NormalizeHostRule(h); err == nil {
				rules = append(rules, rule)
			}
		}
		if len(rules) > 0 {
			out[strings.TrimSpace(org)] = rules
		}
	}
	_ = sc.Err() // a partial file fails closed: missing orgs get the base list
	return out
}

// RenderOrgHosts renders org hosts in the file format, sorted for stable
// output. Hosts are validated; orgs left with none are omitted.
func RenderOrgHosts(orgHosts map[string][]string) string {
	orgs := make([]string, 0, len(orgHosts))
	for org := range orgHosts {
		orgs = append(orgs, org)
	}
	sort.Strings(orgs)
	var b strings.Builder
	for _, org := range orgs {
		if strings.ContainsAny(org, "\t\n") {
			continue
		}
		var rules []string
		for _, h := range orgHosts[org] {
			if rule, err := NormalizeHostRule(h); err == nil {
				rules = append(rules, rule)
			}
		}
		if len(rules) == 0 {
			continue
		}
		sort.Strings(rules)
		fmt.Fprintf(&b, "%s\t%s\n", org, strings.Join(rules, ","))
	}
	return b.String()
}

// WriteOrgHostsFile atomically replaces path with orgHosts.
func WriteOrgHostsFile(path string, orgHosts map[string][]string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".org-hosts-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(RenderOrgHosts(orgHosts)); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// publishOrgHostsOnce loads the org hosts and replaces the file, holding a
// host-wide lock from before the database read until the file is replaced.
// During a blue/green deploy two worker generations publish the same file;
// without the lock, a publish that read before an admin removed a host
// could replace the newer list afterwards, and the proxy would accept that
// stale list as freshly published.
func publishOrgHostsOnce(ctx context.Context, path string, load func(context.Context) (map[string][]string, error), logger zerolog.Logger) {
	lctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	unlock, err := lockOrgHosts(lctx, path)
	if err != nil {
		logger.Warn().Err(err).Str("path", path).Msg("sandbox egress: could not lock the org egress hosts file; keeping the previous list")
		return
	}
	defer unlock()
	hosts, err := load(lctx)
	if err != nil {
		logger.Warn().Err(err).Msg("sandbox egress: could not load org egress hosts; keeping the previous list")
		return
	}
	if err := WriteOrgHostsFile(path, hosts); err != nil {
		logger.Warn().Err(err).Str("path", path).Msg("sandbox egress: could not write org egress hosts")
	}
}

// PublishOrgHosts writes the org hosts file now and then every interval
// until ctx is done. If loading fails the previous file stays in place.
func PublishOrgHosts(ctx context.Context, path string, interval time.Duration, load func(context.Context) (map[string][]string, error), logger zerolog.Logger) {
	publish := func() { publishOrgHostsOnce(ctx, path, load, logger) }
	publish()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			publish()
		}
	}
}
