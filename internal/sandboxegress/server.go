package sandboxegress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// Protocol is what a listener expects from redirected clients.
type Protocol string

const (
	ProtocolTLS  Protocol = "tls"  // redirected TCP 443; hostname from SNI
	ProtocolHTTP Protocol = "http" // redirected TCP 80; hostname from Host
)

// Listener is one redirect target: a bridge gateway address and port.
type Listener struct {
	Addr     netip.AddrPort // bridge gateway IP and proxy port
	Protocol Protocol
	Bridge   string       // network name, for logs
	Subnet   netip.Prefix // only clients from this subnet are served
	Static   bool         // static-egress bridge: upstream must use the tunnel
}

// Dialer opens upstream connections. static is true for clients on the
// static-egress bridge, whose traffic must leave through the static IP.
type Dialer interface {
	DialUpstream(ctx context.Context, addr netip.AddrPort, static bool) (net.Conn, error)
}

// Resolver resolves upstream hostnames.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Config configures a Server.
type Config struct {
	Listeners   []Listener
	Base        Allowlist
	ModeFile    string
	ClientsFile string
	ARPFile     string // usually /proc/net/arp
	Dialer      Dialer
	Resolver    Resolver
	// OriginalDst returns the pre-redirect destination of conn. Used only in
	// log mode, to pass through connections the proxy can't name.
	OriginalDst func(net.Conn) (netip.AddrPort, error)
	Logger      zerolog.Logger
	Now         func() time.Time
}

// Server is the sandbox egress proxy.
type Server struct {
	cfg     Config
	mode    *fileCache[Mode]
	clients *fileCache[map[netip.Addr]Client]
	arp     *fileCache[map[netip.Addr]string]
}

// NewServer validates cfg and returns a Server.
func NewServer(cfg Config) (*Server, error) {
	if cfg.Dialer == nil || cfg.Resolver == nil {
		return nil, errors.New("sandboxegress: dialer and resolver are required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.ARPFile == "" {
		cfg.ARPFile = "/proc/net/arp"
	}
	return &Server{
		cfg:     cfg,
		mode:    newFileCache(cfg.ModeFile, 2*time.Second, parseModeFile, DefaultMode),
		clients: newFileCache(cfg.ClientsFile, time.Second, ParseClients, map[netip.Addr]Client{}),
		// ARP is checked on every connection: it is the fresh view of which
		// endpoint holds an address right now.
		arp: newFileCache(cfg.ARPFile, 0, ParseARP, map[netip.Addr]string{}),
	}, nil
}

// Serve accepts connections on ln until ctx is done.
func (s *Server) Serve(ctx context.Context, ln net.Listener, l Listener) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		wg.Go(func() { s.handle(ctx, conn, l) })
	}
}

// Decision is the outcome of a policy check.
type Decision struct {
	Allowed bool
	Reason  string
}

// Decide applies the allowlist for one client and hostname.
func (s *Server) Decide(clientIP netip.Addr, host string) (Decision, Client) {
	client, known := s.identify(clientIP)
	if host == "" {
		return Decision{Reason: "no_hostname"}, client
	}
	if _, err := NormalizeHostname(host); err != nil {
		return Decision{Reason: "invalid_hostname"}, client
	}
	if s.cfg.Base.Allows(host) {
		return Decision{Allowed: true, Reason: "base_allowlist"}, client
	}
	if known && len(client.ExtraHosts) > 0 {
		if extra, err := NewAllowlist(client.ExtraHosts); err == nil && extra.Allows(host) {
			return Decision{Allowed: true, Reason: "org_allowlist"}, client
		}
	}
	return Decision{Reason: "not_allowlisted"}, client
}

// identify maps a client address to its container. The mapping counts only
// when the address's current link-layer owner (from the host ARP table)
// matches the recorded MAC, so an address recycled to another container
// before the next sync doesn't inherit the previous container's hosts.
func (s *Server) identify(ip netip.Addr) (Client, bool) {
	now := s.cfg.Now()
	client, ok := s.clients.get(now)[ip]
	if !ok {
		return Client{IP: ip}, false
	}
	mac, ok := s.arp.get(now)[ip]
	if !ok || mac != client.MAC {
		return Client{IP: ip}, false
	}
	return client, true
}

func (s *Server) handle(ctx context.Context, conn net.Conn, l Listener) {
	defer conn.Close()
	remote, err := netip.ParseAddrPort(conn.RemoteAddr().String())
	if err != nil || !l.Subnet.Contains(remote.Addr().Unmap()) {
		// Only sandbox bridge clients are served.
		return
	}
	clientIP := remote.Addr().Unmap()
	mode := s.mode.get(s.cfg.Now())

	_ = conn.SetReadDeadline(s.cfg.Now().Add(10 * time.Second))
	var host string
	var prefix []byte
	var sniffErr error
	switch l.Protocol {
	case ProtocolTLS:
		host, prefix, sniffErr = ReadTLSServerName(conn)
	default:
		host, prefix, sniffErr = ReadHTTPHost(conn)
	}
	_ = conn.SetReadDeadline(time.Time{})

	decision, client := s.Decide(clientIP, host)
	if sniffErr != nil && decision.Reason == "no_hostname" {
		decision.Reason = "unparseable_request"
	}
	ev := s.cfg.Logger.With().
		Str("component", "sandbox-egress-proxy").
		Str("mode", string(mode)).
		Str("bridge", l.Bridge).
		Str("client_ip", clientIP.String()).
		Str("org_id", client.OrgID).
		Str("sandbox_container_id", client.ContainerID).
		Str("protocol", string(l.Protocol)).
		// Not "host": Vector keeps that key for the Docker host name.
		Str("dest_host", host).
		Str("reason", decision.Reason).
		Logger()

	port := uint16(443)
	if l.Protocol == ProtocolHTTP {
		port = 80
	}

	var target netip.AddrPort
	switch {
	case decision.Allowed || (mode != ModeEnforce && host != ""):
		if !decision.Allowed {
			ev.Warn().Str("decision", "would_block").Msg("sandbox egress to a host outside the allowlist")
		}
		addr, err := s.resolvePublic(ctx, host)
		if err != nil {
			ev.Warn().Str("decision", "blocked").Err(err).Msg("sandbox egress blocked: hostname has no public address")
			return
		}
		target = netip.AddrPortFrom(addr, port)
	case mode != ModeEnforce && s.cfg.OriginalDst != nil:
		// Log mode, no usable hostname: pass through to the original
		// destination if it is public.
		dst, err := s.cfg.OriginalDst(conn)
		if err != nil || !IsPublicAddr(dst.Addr()) {
			ev.Warn().Str("decision", "blocked").Msg("sandbox egress blocked: no hostname and no public original destination")
			return
		}
		ev.Warn().Str("decision", "would_block").Str("original_dst", dst.String()).Msg("sandbox egress without a hostname")
		target = dst
	default:
		ev.Warn().Str("decision", "blocked").Msg("sandbox egress blocked")
		return
	}

	upstream, err := s.cfg.Dialer.DialUpstream(ctx, target, l.Static)
	if err != nil {
		ev.Warn().Str("decision", "upstream_error").Str("upstream", target.String()).Err(err).Msg("sandbox egress upstream connect failed")
		return
	}
	defer upstream.Close()
	if decision.Allowed {
		ev.Debug().Str("decision", "allowed").Str("upstream", target.String()).Msg("sandbox egress allowed")
	}
	if _, err := upstream.Write(prefix); err != nil {
		return
	}
	splice(conn, upstream)
}

// resolvePublic resolves host's IPv4 addresses and returns the first public
// one. Any private or otherwise non-public answer is skipped; if none remain
// the connection is refused in every mode. IPv4 only: the worker bridges and
// the static-egress tunnel are IPv4, and asking only for A records keeps the
// proxy independent of how the host resolver handles AAAA queries.
func (s *Server) resolvePublic(ctx context.Context, host string) (netip.Addr, error) {
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := s.cfg.Resolver.LookupNetIP(rctx, "ip4", host)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("resolve %s: %w", host, err)
	}
	for _, a := range addrs {
		if a = a.Unmap(); a.Is4() && IsPublicAddr(a) {
			return a, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("%s has no public IPv4 address", host)
}

func splice(a, b net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if tc, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = tc.CloseWrite()
		} else {
			_ = dst.Close()
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	<-done
}

// ListenerAddrString is a helper for logs.
func ListenerAddrString(l Listener) string {
	return net.JoinHostPort(l.Addr.Addr().String(), strconv.Itoa(int(l.Addr.Port())))
}

// LogKernelDrop logs one firewall drop (or, in log mode, would-be drop) with
// the container it came from.
func (s *Server) LogKernelDrop(d KernelDrop) {
	mode := s.mode.get(s.cfg.Now())
	client, _ := s.identify(d.Src)
	decision := "blocked"
	if mode != ModeEnforce {
		decision = "would_block"
	}
	what := "outbound traffic other than HTTP(S)"
	if d.Out == "" {
		what = "connection to the worker host"
	}
	s.cfg.Logger.Warn().
		Str("component", "sandbox-egress-proxy").
		Str("mode", string(mode)).
		Str("decision", decision).
		Str("reason", "firewall").
		Str("bridge_if", d.In).
		Str("client_ip", d.Src.String()).
		Str("org_id", client.OrgID).
		Str("sandbox_container_id", client.ContainerID).
		Str("dst_ip", d.Dst.String()).
		Str("protocol", strings.ToLower(d.Proto)).
		Str("dst_port", d.DstPort).
		Msg("sandbox egress firewall: " + what)
}
