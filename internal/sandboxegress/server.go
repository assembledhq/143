package sandboxegress

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	// OrgHostsFile holds each org's current egress_allowed_hosts, written by
	// the worker (see PublishOrgHosts).
	OrgHostsFile string
	ARPFile      string // usually /proc/net/arp
	Dialer       Dialer
	Resolver     Resolver
	// OriginalDst returns the pre-redirect destination of conn. Used only in
	// log mode, to pass through connections the proxy can't name.
	OriginalDst func(net.Conn) (netip.AddrPort, error)
	Logger      zerolog.Logger
	Now         func() time.Time
	// MaxConns caps concurrent connections across all clients and
	// MaxConnsPerClient per sandbox address, so one sandbox can't exhaust
	// the proxy for everyone else. Zero means the defaults.
	MaxConns          int
	MaxConnsPerClient int
	// PolicyRecheck is how often a stream admitted only because the host was
	// in log mode re-checks the mode, so switching to enforce cuts it off.
	PolicyRecheck time.Duration
	// ModeReload is how often the mode file may be re-read (default 2s).
	ModeReload time.Duration
	// StreamIdle closes a proxied stream after this long with no bytes in
	// either direction (default 10m); HalfCloseIdle once one side has
	// finished (default 60s). Together with the connection limits they keep
	// idle or abandoned streams from holding slots other sandboxes need.
	StreamIdle    time.Duration
	HalfCloseIdle time.Duration
	// MaxOrgHostsAge: org grants count only while the worker has
	// re-published the org hosts file within this long (default 3m; it
	// publishes every 30s). If the worker can't read the settings, a removed
	// host can't stay allowed indefinitely.
	MaxOrgHostsAge time.Duration
}

// Memory budget. The compose files give the proxy 1 GiB with GOMEMLIMIT at
// 768 MiB. Measured worst cases per connection, including goroutine stacks
// and the upstream socket:
//   - about 200 KiB for a client that stalls partway through an HTTP request
//     head of many small headers (maxHTTPHeadBytes plus read-ahead), which
//     only the stream idle timeout ends;
//   - about 180 KiB for a client that stalls partway through a 64 KiB
//     ClientHello (the sniff has a 10s deadline);
//   - about 40 KiB for an HTTP connection between requests. A spliced TLS
//     stream holds two 16 KiB copy buffers.
//
// 3072 connections at 200 KiB is 600 MiB, under the soft limit with room
// for the runtime. 3072 is 64 for each of the 48 sandboxes on the largest
// provisioned worker, so each can use its full share at once; on a denser
// custom worker they share the total.
const (
	defaultMaxConns          = 3072
	defaultMaxConnsPerClient = 64
	defaultPolicyRecheck     = 2 * time.Second
)

// Server is the sandbox egress proxy.
type Server struct {
	cfg     Config
	mode    *fileCache[Mode]
	clients *fileCache[map[netip.Addr]Client]
	arp     *fileCache[map[netip.Addr]string]
	orgs    *fileCache[map[string][]string]

	limitMu      sync.Mutex
	active       int
	activeClient map[netip.Addr]int
	lastRefusal  map[netip.Addr]time.Time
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
	if cfg.MaxConns <= 0 {
		cfg.MaxConns = defaultMaxConns
	}
	if cfg.MaxConnsPerClient <= 0 {
		cfg.MaxConnsPerClient = defaultMaxConnsPerClient
	}
	if cfg.PolicyRecheck <= 0 {
		cfg.PolicyRecheck = defaultPolicyRecheck
	}
	if cfg.ModeReload <= 0 {
		cfg.ModeReload = 2 * time.Second
	}
	if cfg.StreamIdle <= 0 {
		cfg.StreamIdle = 10 * time.Minute
	}
	if cfg.HalfCloseIdle <= 0 {
		cfg.HalfCloseIdle = 60 * time.Second
	}
	if cfg.MaxOrgHostsAge <= 0 {
		cfg.MaxOrgHostsAge = 3 * time.Minute
	}
	modeCache := newFileCache(cfg.ModeFile, cfg.ModeReload, parseModeFile, DefaultMode)
	modeCache.unreadable = ModeEnforce // can't read the mode file: fail closed
	return &Server{
		activeClient: map[netip.Addr]int{},
		lastRefusal:  map[netip.Addr]time.Time{},
		cfg:          cfg,
		mode:         modeCache,
		clients:      newFileCache(cfg.ClientsFile, time.Second, ParseClients, map[netip.Addr]Client{}),
		orgs:         newFileCache(cfg.OrgHostsFile, time.Second, ParseOrgHosts, map[string][]string{}),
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
		// Admission happens before anything is read from the client, so a
		// flood of idle connections can't pile up handlers.
		clientIP, ok := s.admit(conn, l)
		if !ok {
			_ = conn.Close()
			continue
		}
		wg.Go(func() {
			defer s.release(clientIP)
			s.handle(ctx, conn, l)
		})
	}
}

// admit applies the connection limits. It refuses clients outside the
// listener's subnet outright.
func (s *Server) admit(conn net.Conn, l Listener) (netip.Addr, bool) {
	remote, err := netip.ParseAddrPort(conn.RemoteAddr().String())
	if err != nil || !l.Subnet.Contains(remote.Addr().Unmap()) {
		return netip.Addr{}, false
	}
	ip := remote.Addr().Unmap()
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	reason := ""
	switch {
	case s.active >= s.cfg.MaxConns:
		reason = "proxy_connection_limit"
	case s.activeClient[ip] >= s.cfg.MaxConnsPerClient:
		reason = "client_connection_limit"
	}
	if reason != "" {
		now := s.cfg.Now()
		if now.Sub(s.lastRefusal[ip]) >= 10*time.Second {
			s.lastRefusal[ip] = now
			s.cfg.Logger.Warn().
				Str("component", "sandbox-egress-proxy").
				Str("bridge", l.Bridge).
				Str("client_ip", ip.String()).
				Str("decision", "refused").
				Str("reason", reason).
				Int("client_connections", s.activeClient[ip]).
				Int("proxy_connections", s.active).
				Msg("sandbox egress connection refused: too many concurrent connections")
		}
		return ip, false
	}
	s.active++
	s.activeClient[ip]++
	return ip, true
}

func (s *Server) release(ip netip.Addr) {
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	s.active--
	if s.activeClient[ip]--; s.activeClient[ip] <= 0 {
		delete(s.activeClient, ip)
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
	// The platform API host published by the worker applies to every
	// sandbox. It isn't revocable, so it doesn't expire with the org list.
	if platform := s.orgs.get(s.cfg.Now())[PlatformHostsKey]; len(platform) > 0 {
		if pl, err := NewAllowlist(platform); err == nil && pl.Allows(host) {
			return Decision{Allowed: true, Reason: "platform_allowlist"}, client
		}
	}
	if known && client.OrgID != "" {
		// The org's current list, re-published by the worker, so a host
		// removed from the settings stops working for running containers.
		now := s.cfg.Now()
		orgs, published := s.orgs.getWithModTime(now)
		if rules := orgs[client.OrgID]; len(rules) > 0 {
			if org, err := NewAllowlist(rules); err == nil && org.Allows(host) {
				if now.Sub(published) > s.cfg.MaxOrgHostsAge {
					// Fail closed: the worker hasn't refreshed the list.
					return Decision{Reason: "org_allowlist_stale"}, client
				}
				return Decision{Allowed: true, Reason: "org_allowlist"}, client
			}
		}
	}
	if known && len(client.ExtraHosts) > 0 {
		// Platform-set per-container hosts: the 143 API, a package-setup
		// helper's credential registries.
		if extra, err := NewAllowlist(client.ExtraHosts); err == nil && extra.Allows(host) {
			return Decision{Allowed: true, Reason: "container_allowlist"}, client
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

	// Read the mode only now: the client may take seconds to send its
	// hostname, and a switch to enforce in between must apply.
	mode := s.mode.get(s.cfg.Now())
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
	// passthrough: a log-mode connection sent where the sandbox addressed
	// it. Log mode must not change behaviour, so the proxy doesn't re-resolve
	// the name there (the sandbox may use an address the proxy's resolver
	// wouldn't return). Such streams are closed when the host switches to
	// enforce, so clients reconnect under the enforced policy.
	passthrough := false
	if mode != ModeEnforce {
		if !decision.Allowed {
			ev.Warn().Str("decision", "would_block").Msg("sandbox egress to a host outside the allowlist")
		}
		if s.cfg.OriginalDst != nil {
			if dst, err := s.cfg.OriginalDst(conn); err == nil && IsPublicAddr(dst.Addr()) {
				target, passthrough = dst, true
			}
		}
	}
	if !passthrough {
		if !decision.Allowed && (mode == ModeEnforce || host == "") {
			ev.Warn().Str("decision", "blocked").Msg("sandbox egress blocked")
			return
		}
		addr, err := s.resolvePublic(ctx, host)
		if err != nil {
			ev.Warn().Str("decision", "blocked").Err(err).Msg("sandbox egress blocked: hostname has no public address")
			return
		}
		target = netip.AddrPortFrom(addr, port)
	}

	upstream, err := s.cfg.Dialer.DialUpstream(ctx, target, l.Static)
	if err != nil {
		ev.Warn().Str("decision", "upstream_error").Str("upstream", target.String()).Err(err).Msg("sandbox egress upstream connect failed")
		return
	}
	defer upstream.Close()
	// The dial can take seconds. Before sending anything, apply the policy as
	// it is now: a log-mode pass-through is dropped if the host has switched
	// to enforce meanwhile, and any other stream needs its grant still.
	if s.mode.fresh(s.cfg.Now()) == ModeEnforce {
		if passthrough {
			ev.Warn().Str("decision", "blocked").Msg("sandbox egress stream closed: the host switched to enforce mode")
			return
		}
		if d, _ := s.Decide(clientIP, host); !d.Allowed {
			ev.Warn().Str("decision", "blocked").Str("reason", d.Reason).Msg("sandbox egress blocked")
			return
		}
	}
	if decision.Allowed {
		ev.Debug().Str("decision", "allowed").Str("upstream", target.String()).Msg("sandbox egress allowed")
	}
	if passthrough || decision.Reason != "base_allowlist" {
		// Re-check streams whose grant can change, from before the first
		// byte is sent: log-mode pass-throughs (closed at the switch to
		// enforce) and org or container grants (closed when the host is no
		// longer allowed). The platform list only changes with a proxy
		// restart, which ends every stream anyway.
		stop := make(chan struct{})
		defer close(stop)
		go s.recheck(stop, ev, clientIP, host, passthrough, conn, upstream)
	}
	if l.Protocol == ProtocolHTTP && !passthrough {
		// Plain HTTP can carry more requests on the same connection. Check
		// each one (not only the first) before forwarding it.
		s.spliceWith(conn, upstream, func(clientReader io.Reader, upstreamWriter io.Writer) error {
			// Don't keep the sniffed bytes for the connection's lifetime:
			// the reader drops them once they're forwarded.
			first := bytes.NewReader(prefix)
			prefix = nil
			return forwardHTTPRequests(upstreamWriter, io.MultiReader(first, clientReader), func(reqHost string) string {
				if h, err := NormalizeHostname(reqHost); err != nil || h != strings.ToLower(strings.TrimSuffix(host, ".")) {
					return "host_changed"
				}
				if d, _ := s.Decide(clientIP, reqHost); !d.Allowed && s.mode.get(s.cfg.Now()) == ModeEnforce {
					return d.Reason
				}
				return ""
			}, ev)
		})
		return
	}
	// The bytes read while sniffing go first; bound the write like the rest
	// of the stream so an upstream that never reads can't hold the slot.
	_ = upstream.SetWriteDeadline(s.cfg.Now().Add(s.cfg.StreamIdle))
	if _, err := upstream.Write(prefix); err != nil {
		return
	}
	_ = upstream.SetWriteDeadline(time.Time{})
	s.splice(conn, upstream)
}

func (s *Server) recheck(stop <-chan struct{}, ev zerolog.Logger, clientIP netip.Addr, host string, passthrough bool, conns ...net.Conn) {
	t := time.NewTicker(s.cfg.PolicyRecheck)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if s.mode.get(s.cfg.Now()) != ModeEnforce {
				continue
			}
			reason := "the host switched to enforce mode"
			if !passthrough {
				if d, _ := s.Decide(clientIP, host); d.Allowed {
					continue
				}
				reason = "the host is no longer allowed"
			}
			ev.Warn().Str("decision", "blocked").Msg("sandbox egress stream closed: " + reason)
			for _, c := range conns {
				_ = c.Close()
			}
			return
		}
	}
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

// spliceWith copies upstream to client raw and runs c2u for the client to
// upstream direction.
func (s *Server) spliceWith(client, upstream net.Conn, c2u func(clientReader io.Reader, upstreamWriter io.Writer) error) {
	st := newStreamState(s.cfg.StreamIdle, s.cfg.HalfCloseIdle)
	done := make(chan struct{}, 2)
	go func() {
		buf := copyBuffers.Get().(*[]byte)
		_, err := io.CopyBuffer(idleWriter{conn: client, st: st}, idleReader{conn: upstream, st: st}, *buf)
		copyBuffers.Put(buf)
		if err != nil {
			// Timed out or failed: close both sides so the other direction
			// (possibly blocked in a write) ends and its slot is released.
			_ = client.Close()
			_ = upstream.Close()
		}
		closeWrite(client)
		st.halfClose(client, upstream)
		done <- struct{}{}
	}()
	go func() {
		// On a refused request nothing more is forwarded: half-close the
		// upstream so responses to requests already sent still reach the
		// client, then the connection ends.
		err := c2u(idleReader{conn: client, st: st}, idleWriter{conn: upstream, st: st})
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			_ = client.Close()
			_ = upstream.Close()
		}
		closeWrite(upstream)
		st.halfClose(client, upstream)
		done <- struct{}{}
	}()
	<-done
	<-done
}

func closeWrite(c net.Conn) {
	if tc, ok := c.(interface{ CloseWrite() error }); ok {
		_ = tc.CloseWrite()
	} else {
		_ = c.Close()
	}
}

// copyBuffers bounds per-connection memory: two 16 KiB buffers per stream.
var copyBuffers = sync.Pool{New: func() any { b := make([]byte, 16<<10); return &b }}

func (s *Server) splice(a, b net.Conn) {
	st := newStreamState(s.cfg.StreamIdle, s.cfg.HalfCloseIdle)
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		buf := copyBuffers.Get().(*[]byte)
		_, err := io.CopyBuffer(idleWriter{conn: dst, st: st}, idleReader{conn: src, st: st}, *buf)
		copyBuffers.Put(buf)
		if err != nil {
			// Timed out (a stalled read or a write the peer stopped
			// draining) or failed: close both sides, so the other direction
			// can't stay blocked in a write and hold the slot.
			_ = a.Close()
			_ = b.Close()
		}
		closeWrite(dst)
		st.halfClose(a, b)
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	<-done
}

// streamState bounds how long a proxied stream may sit idle: StreamIdle with
// no bytes in either direction, or HalfCloseIdle once one side has finished
// (a client that half-closes and then never reads would otherwise hold its
// connection slot indefinitely).
type streamState struct {
	idleFor, halfIdleFor time.Duration
	last                 atomic.Int64 // unix nanoseconds of the last byte in either direction
	half                 atomic.Bool
}

func newStreamState(idle, halfIdle time.Duration) *streamState {
	st := &streamState{idleFor: idle, halfIdleFor: halfIdle}
	st.touch()
	return st
}

func (st *streamState) touch() { st.last.Store(time.Now().UnixNano()) }

func (st *streamState) idle() time.Duration {
	if st.half.Load() {
		return st.halfIdleFor
	}
	return st.idleFor
}

// halfClose records that one direction finished and pulls the other
// direction's read deadline in to the half-close limit.
func (st *streamState) halfClose(conns ...net.Conn) {
	if st.half.Swap(true) {
		return
	}
	for _, c := range conns {
		_ = c.SetReadDeadline(time.Now().Add(st.halfIdleFor))
	}
}

// idleWriter writes to conn with the stream's idle limit as a deadline, so a
// write the peer never drains (backpressure after the other side has gone)
// times out instead of blocking forever.
type idleWriter struct {
	conn net.Conn
	st   *streamState
}

func (w idleWriter) Write(p []byte) (int, error) {
	_ = w.conn.SetWriteDeadline(time.Now().Add(w.st.idle()))
	n, err := w.conn.Write(p)
	if n > 0 {
		w.st.touch()
	}
	return n, err
}

// idleReader reads from conn with a deadline that moves with activity in
// either direction of the stream.
type idleReader struct {
	conn net.Conn
	st   *streamState
}

func (r idleReader) Read(p []byte) (int, error) {
	for {
		_ = r.conn.SetReadDeadline(time.Now().Add(r.st.idle()))
		n, err := r.conn.Read(p)
		if n > 0 {
			r.st.touch()
			return n, err
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() &&
			time.Since(time.Unix(0, r.st.last.Load())) < r.st.idle() {
			continue // the other direction is still active
		}
		return n, err
	}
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
