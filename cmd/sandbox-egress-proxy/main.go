// Command sandbox-egress-proxy enforces the hostname allowlist for agent
// sandbox egress (VIR-259). It runs on each worker in the host network
// namespace; sandbox-firewall.sh redirects sandbox TCP 443 and 80 to it.
// See internal/sandboxegress for the policy.
package main

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/assembledhq/143/internal/sandboxegress"
	"github.com/rs/zerolog"
)

// Ports the firewall redirects to. Keep in sync with
// deploy/scripts/sandbox-firewall.sh (EGRESS_PROXY_TLS_PORT /
// EGRESS_PROXY_HTTP_PORT); TestSandboxEgressProxyPortsAgree enforces it.
const (
	defaultTLSPort  = 3130
	defaultHTTPPort = 3129
)

func main() {
	logger := zerolog.New(os.Stdout).With().Timestamp().Logger()
	if lvl, err := zerolog.ParseLevel(envOr("SANDBOX_EGRESS_LOG_LEVEL", "info")); err == nil {
		logger = logger.Level(lvl)
	}
	// --check-config loads and validates the configuration (bridges, ports,
	// the operator allowlist) and exits, so a deploy can find a startup
	// failure before it drains the worker the proxy serves.
	if len(os.Args) > 1 && os.Args[1] == "--check-config" {
		if err := checkConfig(os.Getenv); err != nil {
			logger.Error().Err(err).Msg("sandbox egress proxy configuration is invalid")
			os.Exit(1)
		}
		logger.Info().Msg("sandbox egress proxy configuration is valid")
		return
	}
	if err := run(logger); err != nil {
		logger.Error().Err(err).Msg("sandbox egress proxy stopped")
		os.Exit(1)
	}
}

// checkConfig does everything startup does short of listening.
func checkConfig(getenv func(string) string) error {
	cfg, err := configFromEnv(getenv)
	if err != nil {
		return err
	}
	cfg.Dialer = sandboxegress.HostDialer{}
	cfg.Resolver = net.DefaultResolver
	_, err = sandboxegress.NewServer(cfg.Config)
	return err
}

func run(logger zerolog.Logger) error {
	cfg, err := configFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	cfg.Logger = logger
	cfg.Dialer = sandboxegress.HostDialer{
		StaticMark:      cfg.staticMark,
		StaticInterface: cfg.staticInterface,
		StaticConfig:    staticEgressConfig(os.Getenv, cfg.staticMark, cfg.staticInterface, logger),
	}
	cfg.Resolver = net.DefaultResolver
	cfg.OriginalDst = sandboxegress.OriginalDst
	srv, err := sandboxegress.NewServer(cfg.Config)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var wg sync.WaitGroup
	errs := make(chan error, len(cfg.Listeners))
	for _, l := range cfg.Listeners {
		ln, err := sandboxegress.ListenFreebind(ctx, l.Addr)
		if err != nil {
			return fmt.Errorf("listen %s: %w", l.Addr, err)
		}
		logger.Info().Str("addr", l.Addr.String()).Str("bridge", l.Bridge).Str("protocol", string(l.Protocol)).Bool("static", l.Static).Msg("sandbox egress proxy listening")
		wg.Go(func() {
			if err := srv.Serve(ctx, ln, l); err != nil {
				errs <- fmt.Errorf("serve %s: %w", l.Addr, err)
				stop()
			}
		})
	}
	// Firewall drops of non-HTTP(S) traffic are only in the kernel log, which
	// Vector doesn't ship; re-log them here with the sandbox's identity. If
	// the kernel log isn't readable (no CAP_SYSLOG or /dev/kmsg), the proxy
	// keeps running and says so.
	kmsg := envOr("SANDBOX_EGRESS_KMSG", "/dev/kmsg")
	wg.Go(func() {
		if err := sandboxegress.FollowKernelDrops(ctx, kmsg, srv.LogKernelDrop); err != nil {
			logger.Warn().Err(err).Str("path", kmsg).Msg("sandbox egress proxy can't read firewall drops from the kernel log; they won't be logged")
		}
	})
	logger.Info().Int("base_rules", cfg.Base.Len()).Msg("sandbox egress proxy started")
	wg.Wait()
	select {
	case err := <-errs:
		return err
	default:
		return nil
	}
}

type proxyConfig struct {
	sandboxegress.Config
	staticMark      int
	staticInterface string
}

// configFromEnv builds the proxy configuration.
//
//	SANDBOX_EGRESS_BRIDGES      name=subnet[:static],... (required), e.g.
//	                            143-sandbox=172.30.0.0/24,143-sandbox-static-egress=172.31.0.0/24:static
//	SANDBOX_EGRESS_MODE_FILE    default /etc/143/sandbox-egress/mode
//	SANDBOX_EGRESS_ALLOWLIST_FILE  operator additions, default /etc/143/sandbox-egress/allowlist
//	SANDBOX_EGRESS_CLIENTS_FILE default /run/143/sandbox-egress/clients.tsv
//	SANDBOX_EGRESS_ORG_HOSTS_FILE default /run/143/sandbox-egress/orgs/org-hosts.tsv (written by the worker)
//	SANDBOX_EGRESS_EXTRA_URLS   space/comma separated URLs whose hosts every
//	                            sandbox may reach (e.g. the 143 API BASE_URL)
//	STATIC_EGRESS_FWMARK        default 0x143
//	STATIC_EGRESS_WG_INTERFACE  default wg-egress
func configFromEnv(getenv func(string) string) (proxyConfig, error) {
	var cfg proxyConfig
	bridges := strings.TrimSpace(getenv("SANDBOX_EGRESS_BRIDGES"))
	if bridges == "" {
		return cfg, fmt.Errorf("SANDBOX_EGRESS_BRIDGES is required")
	}
	tlsPort, err := portEnv(getenv, "SANDBOX_EGRESS_TLS_PORT", defaultTLSPort)
	if err != nil {
		return cfg, err
	}
	httpPort, err := portEnv(getenv, "SANDBOX_EGRESS_HTTP_PORT", defaultHTTPPort)
	if err != nil {
		return cfg, err
	}
	for entry := range strings.SplitSeq(bridges, ",") {
		name, spec, ok := strings.Cut(strings.TrimSpace(entry), "=")
		if !ok || name == "" {
			return cfg, fmt.Errorf("SANDBOX_EGRESS_BRIDGES entry %q: want name=subnet[:static]", entry)
		}
		subnetText, flag, _ := strings.Cut(spec, ":")
		subnet, err := netip.ParsePrefix(subnetText)
		if err != nil || !subnet.Addr().Is4() || subnet.Bits() > 30 {
			return cfg, fmt.Errorf("SANDBOX_EGRESS_BRIDGES entry %q: invalid IPv4 subnet", entry)
		}
		subnet = subnet.Masked()
		if flag != "" && flag != "static" {
			return cfg, fmt.Errorf("SANDBOX_EGRESS_BRIDGES entry %q: unknown flag %q", entry, flag)
		}
		gateway := subnet.Addr().Next() // reconcile-worker-host.sh pins the bridge gateway here
		for _, p := range []struct {
			port  uint16
			proto sandboxegress.Protocol
		}{{tlsPort, sandboxegress.ProtocolTLS}, {httpPort, sandboxegress.ProtocolHTTP}} {
			cfg.Listeners = append(cfg.Listeners, sandboxegress.Listener{
				Addr:     netip.AddrPortFrom(gateway, p.port),
				Protocol: p.proto,
				Bridge:   name,
				Subnet:   subnet,
				Static:   flag == "static",
			})
		}
	}

	rules := sandboxegress.BaseRules()
	allowlistFile := envOr2(getenv, "SANDBOX_EGRESS_ALLOWLIST_FILE", "/etc/143/sandbox-egress/allowlist")
	f, err := os.Open(allowlistFile) // #nosec G304 -- operator-configured path on the host
	if err == nil {
		extra, parseErr := sandboxegress.ParseAllowlistFile(f)
		_ = f.Close()
		if parseErr != nil {
			return cfg, fmt.Errorf("%s: %w", allowlistFile, parseErr)
		}
		rules = append(rules, extra...)
	} else if !os.IsNotExist(err) {
		return cfg, fmt.Errorf("%s: %w", allowlistFile, err)
	}
	for _, u := range strings.FieldsFunc(getenv("SANDBOX_EGRESS_EXTRA_URLS"), func(r rune) bool { return r == ',' || r == ' ' }) {
		if h := sandboxegress.HostFromURL(u); h != "" {
			rules = append(rules, h)
		}
	}
	cfg.Base, err = sandboxegress.NewAllowlist(rules)
	if err != nil {
		return cfg, err
	}
	cfg.ModeFile = envOr2(getenv, "SANDBOX_EGRESS_MODE_FILE", "/etc/143/sandbox-egress/mode")
	cfg.ClientsFile = envOr2(getenv, "SANDBOX_EGRESS_CLIENTS_FILE", "/run/143/sandbox-egress/clients.tsv")
	cfg.OrgHostsFile = envOr2(getenv, "SANDBOX_EGRESS_ORG_HOSTS_FILE", "/run/143/sandbox-egress/orgs/org-hosts.tsv")

	mark, err := parseFWMark(envOr2(getenv, "STATIC_EGRESS_FWMARK", "0x143"))
	if err != nil {
		return cfg, fmt.Errorf("STATIC_EGRESS_FWMARK: %w", err)
	}
	cfg.staticMark = mark
	cfg.staticInterface = envOr2(getenv, "STATIC_EGRESS_WG_INTERFACE", "wg-egress")
	return cfg, nil
}

func portEnv(getenv func(string) string, key string, def uint16) (uint16, error) {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def, nil
	}
	p, err := strconv.ParseUint(v, 10, 16)
	if err != nil || p == 0 {
		return 0, fmt.Errorf("%s: invalid port %q", key, v)
	}
	return uint16(p), nil
}

func envOr(key, def string) string { return envOr2(os.Getenv, key, def) }

func envOr2(getenv func(string) string, key, def string) string {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return def
}

// staticEgressConfig returns the static-egress mark and tunnel interface to
// dial with. An explicit STATIC_EGRESS_FWMARK / STATIC_EGRESS_WG_INTERFACE in
// the proxy's environment wins; otherwise the values
// install-static-egress-worker.sh recorded in SANDBOX_EGRESS_STATIC_FILE
// (re-read at most every 5s, so a re-install needs no proxy restart); otherwise
// the defaults.
// parseFWMark parses a netfilter mark: an unsigned 32-bit value, decimal or
// 0x-prefixed hex (iptables and `ip rule` accept the full range), not zero.
func parseFWMark(s string) (int, error) {
	v, err := strconv.ParseUint(strings.TrimSpace(s), 0, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid fwmark %q: %w", s, err)
	}
	if v == 0 {
		return 0, fmt.Errorf("invalid fwmark %q: must not be zero", s)
	}
	return int(v), nil // SO_MARK takes the same 32 bits
}

func staticEgressConfig(getenv func(string) string, defMark int, defIface string, log zerolog.Logger) func() (int, string) {
	path := envOr2(getenv, "SANDBOX_EGRESS_STATIC_FILE", "/etc/143/sandbox-egress/static-egress.env")
	envMark := strings.TrimSpace(getenv("STATIC_EGRESS_FWMARK"))
	envIface := strings.TrimSpace(getenv("STATIC_EGRESS_WG_INTERFACE"))
	var mu sync.Mutex
	var checked time.Time
	warned := false
	mark, iface := defMark, defIface
	return func() (int, string) {
		mu.Lock()
		defer mu.Unlock()
		if time.Since(checked) < 5*time.Second {
			return mark, iface
		}
		checked = time.Now()
		mark, iface = defMark, defIface
		data, err := os.ReadFile(path) // #nosec G304 -- operator-configured path on the host
		if err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
				if !ok {
					continue
				}
				switch key {
				case "STATIC_EGRESS_FWMARK":
					if v, err := parseFWMark(value); err == nil {
						mark = v
					} else if !warned {
						warned = true
						log.Warn().Err(err).Str("path", path).Msg("sandbox egress: ignoring the invalid recorded static-egress mark; using the default")
					}
				case "STATIC_EGRESS_WG_INTERFACE":
					if v := strings.TrimSpace(value); v != "" {
						iface = v
					}
				}
			}
		}
		if envMark != "" {
			mark = defMark
		}
		if envIface != "" {
			iface = defIface
		}
		return mark, iface
	}
}
