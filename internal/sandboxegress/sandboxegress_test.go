package sandboxegress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBaseAllowlistParses(t *testing.T) {
	t.Parallel()
	rules := BaseRules()
	require.NotEmpty(t, rules)
	a, err := NewAllowlist(rules)
	require.NoError(t, err)
	for _, host := range []string{"api.anthropic.com", "github.com", "registry.npmjs.org", "o123.ingest.sentry.io"} {
		assert.True(t, a.Allows(host), host)
	}
	for _, host := range []string{"example.com", "evil.github.com.attacker.net", "pastebin.com"} {
		assert.False(t, a.Allows(host), host)
	}
}

func TestAllowlistMatching(t *testing.T) {
	t.Parallel()
	a, err := NewAllowlist([]string{"API.Example.com.", "*.cdn.example.net"})
	require.NoError(t, err)
	assert.True(t, a.Allows("api.example.com"))
	assert.True(t, a.Allows("API.EXAMPLE.COM."))
	assert.False(t, a.Allows("example.com"))
	assert.False(t, a.Allows("xapi.example.com"))
	assert.True(t, a.Allows("a.cdn.example.net"))
	assert.True(t, a.Allows("a.b.cdn.example.net"))
	assert.False(t, a.Allows("cdn.example.net"), "a wildcard doesn't match the apex")
	assert.False(t, a.Allows("xcdn.example.net"))
	assert.False(t, a.Allows(""))

	b, err := a.With([]string{"other.org"})
	require.NoError(t, err)
	assert.True(t, b.Allows("other.org"))
	assert.False(t, a.Allows("other.org"), "With must not change the receiver")
}

func TestNormalizeHostRuleRejects(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{
		"", "*", "*.com", "10.0.0.1", "[::1]", "https://example.com", "example.com:443",
		"example.com/path", "-bad.example.com", "a..b", "exa mple.com", strings.Repeat("a", 64) + ".com",
	} {
		_, err := NormalizeHostRule(bad)
		assert.Error(t, err, bad)
	}
	got, err := NormalizeHostRule(" *.Example.COM ")
	require.NoError(t, err)
	assert.Equal(t, "*.example.com", got)
}

func TestIsPublicAddr(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"1.1.1.1", "140.82.112.3", "2606:4700::1111", "::ffff:8.8.8.8"} {
		assert.True(t, IsPublicAddr(netip.MustParseAddr(s)), s)
	}
	for _, s := range []string{
		"10.1.2.3", "172.30.0.5", "192.168.1.1", "169.254.169.254", "100.100.1.1", "127.0.0.1",
		"0.0.0.0", "224.0.0.1", "255.255.255.255", "::1", "fe80::1", "fd00::1", "::ffff:10.0.0.1",
		"64:ff9b::a00:1", "2002:a00:1::1", "198.18.0.1",
	} {
		assert.False(t, IsPublicAddr(netip.MustParseAddr(s)), s)
	}
	assert.False(t, IsPublicAddr(netip.Addr{}))
}

func TestReadTLSServerName(t *testing.T) {
	t.Parallel()
	client, server := net.Pipe()
	defer server.Close()
	go func() {
		c := tls.Client(client, &tls.Config{ServerName: "api.github.com", InsecureSkipVerify: true}) //nolint:gosec // test client never completes a handshake
		_ = c.Handshake()
		_ = client.Close()
	}()
	name, prefix, err := ReadTLSServerName(server)
	require.NoError(t, err)
	assert.Equal(t, "api.github.com", name)
	require.Greater(t, len(prefix), 5)
	assert.Equal(t, byte(0x16), prefix[0], "the recorded bytes start with the TLS handshake record")
}

func TestReadTLSServerNameRejectsGarbage(t *testing.T) {
	t.Parallel()
	_, _, err := ReadTLSServerName(strings.NewReader("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))
	assert.Error(t, err)
}

func TestReadHTTPHost(t *testing.T) {
	t.Parallel()
	raw := "GET /simple/ HTTP/1.1\r\nHost: pypi.org:80\r\nUser-Agent: t\r\n\r\nBODY"
	host, prefix, err := ReadHTTPHost(strings.NewReader(raw))
	require.NoError(t, err)
	assert.Equal(t, "pypi.org", host)
	assert.True(t, strings.HasPrefix(raw, string(prefix)), "recorded bytes are a prefix of the stream")
	assert.Contains(t, string(prefix), "User-Agent: t\r\n\r\n")
}

// A request target that names a host gives no hostname: Go would report the
// target's host while the forwarded Host header could name another.
func TestReadHTTPHostRefusesAbsoluteForm(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"GET http://allowed.example.com/ HTTP/1.1\r\nHost: denied.example.com\r\n\r\n",
		"GET http://allowed.example.com/ HTTP/1.1\r\nHost: allowed.example.com\r\n\r\n",
		"CONNECT denied.example.com:443 HTTP/1.1\r\nHost: allowed.example.com\r\n\r\n",
	} {
		host, _, err := ReadHTTPHost(strings.NewReader(raw))
		require.ErrorIs(t, err, errAbsoluteForm, raw)
		assert.Empty(t, host, raw)
	}
}

// Heads Go reads one way and a lenient upstream might read another are
// refused, by the sniffer (first request) and the forwarder (later ones):
// the proxy forwards raw bytes, so an upstream must see the request it
// checked.
func TestAmbiguousRequestHeadsAreRefused(t *testing.T) {
	t.Parallel()
	hidden := "0\r\n\r\nGET / HTTP/1.1\r\nHost: denied.example.com\r\n\r\n"
	refused := map[string]string{
		"TE on HTTP/1.0, framed by CL":  "POST / HTTP/1.0\r\nHost: a.example.com\r\nTransfer-Encoding: chunked\r\nContent-Length: " + fmt.Sprint(len(hidden)) + "\r\n\r\n" + hidden,
		"TE and CL together":            "POST / HTTP/1.1\r\nHost: a.example.com\r\nContent-Length: 5\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n",
		"TE on HTTP/1.0":                "POST / HTTP/1.0\r\nHost: a.example.com\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n",
		"space before the colon":        "GET / HTTP/1.1\r\nHost: a.example.com\r\nHost : denied.example.com\r\n\r\n",
		"folded line":                   "GET / HTTP/1.1\r\nHost: a.example.com\r\nX-A: b\r\n Host: denied.example.com\r\n\r\n",
		"bare LF line ending":           "GET / HTTP/1.1\nHost: a.example.com\r\n\r\n",
		"bare CR inside a header value": "GET / HTTP/1.1\r\nHost: a.example.com\r\nX-A: b\rHost: denied.example.com\r\n\r\n",
	}
	for name, raw := range refused {
		host, _, err := ReadHTTPHost(strings.NewReader(raw))
		assert.Empty(t, host, name)
		assert.Error(t, err, name)

		var dst strings.Builder
		first := "GET / HTTP/1.1\r\nHost: a.example.com\r\n\r\n"
		err = forwardHTTPRequests(&dst, strings.NewReader(first+raw), func(string) string { return "" }, zerolog.Nop())
		assert.Error(t, err, name)
		assert.Equal(t, first, dst.String(), "%s: only the unambiguous first request is forwarded", name)
	}

	allowed := []string{
		"GET / HTTP/1.0\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: a.example.com\r\nX-Empty:\r\n\r\n",
		"POST / HTTP/1.1\r\nHost: a.example.com\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n",
		"POST / HTTP/1.0\r\nHost: a.example.com\r\nContent-Length: 5\r\n\r\nhello",
	}
	for _, raw := range allowed {
		_, _, err := ReadHTTPHost(strings.NewReader(raw))
		require.NoError(t, err, raw)
		var dst strings.Builder
		require.NoError(t, forwardHTTPRequests(&dst, strings.NewReader(raw+raw), func(string) string { return "" }, zerolog.Nop()), raw)
		assert.Equal(t, raw+raw, dst.String(), "forwarded byte for byte")
	}
}

// Request heads up to maxHTTPHeadBytes are read; larger ones are refused.
func TestReadHTTPHostHeadLimit(t *testing.T) {
	t.Parallel()
	head := func(pad int) string {
		return "GET / HTTP/1.1\r\nHost: pypi.org\r\nX-Pad: " + strings.Repeat("p", pad) + "\r\n\r\n"
	}
	host, _, err := ReadHTTPHost(strings.NewReader(head(maxHTTPHeadBytes - 100)))
	require.NoError(t, err)
	assert.Equal(t, "pypi.org", host)
	_, _, err = ReadHTTPHost(strings.NewReader(head(maxHTTPHeadBytes)))
	require.ErrorIs(t, err, errSniffLimit)
}

func TestParseClientsAndARP(t *testing.T) {
	t.Parallel()
	clients := ParseClients(strings.NewReader(strings.Join([]string{
		"172.30.0.10\tAA:BB:CC:DD:EE:01\torg-1\tabc123\tapi.stripe.com,*.example.org,not a host",
		"bad line",
		"172.30.0.11\taa:bb:cc:dd:ee:02\torg-2\tdef456\t",
	}, "\n")))
	require.Len(t, clients, 2)
	c := clients[netip.MustParseAddr("172.30.0.10")]
	assert.Equal(t, "aa:bb:cc:dd:ee:01", c.MAC)
	assert.Equal(t, []string{"api.stripe.com", "*.example.org"}, c.ExtraHosts)
	assert.Empty(t, clients[netip.MustParseAddr("172.30.0.11")].ExtraHosts)

	arp := ParseARP(strings.NewReader(`IP address       HW type     Flags       HW address            Mask     Device
172.30.0.10      0x1         0x2         aa:bb:cc:dd:ee:01     *        br-1
172.30.0.12      0x1         0x0         00:00:00:00:00:00     *        br-1
`))
	assert.Equal(t, map[netip.Addr]string{netip.MustParseAddr("172.30.0.10"): "aa:bb:cc:dd:ee:01"}, arp)
}

func TestParseModeAndAllowlistFile(t *testing.T) {
	t.Parallel()
	assert.Equal(t, ModeEnforce, parseModeFile(strings.NewReader("# comment\n enforce \n")))
	assert.Equal(t, ModeEnforce, parseModeFile(strings.NewReader("bogus\n")), "an unknown value fails closed")
	assert.Equal(t, ModeEnforce, parseModeFile(strings.NewReader("o f f\n")), "internal whitespace isn't collapsed")
	assert.Equal(t, ModeEnforce, parseModeFile(strings.NewReader("off\u00a0\n")), "only ASCII whitespace is trimmed, like the shell readers")
	assert.Equal(t, ModeOff, parseModeFile(strings.NewReader("\t off \r\n")))
	assert.Equal(t, DefaultMode, parseModeFile(strings.NewReader("")))
	_, err := ParseMode("block")
	assert.Error(t, err)

	rules, err := ParseAllowlistFile(strings.NewReader("a.example.com # why\n\n# c\n*.b.example.com\n"))
	require.NoError(t, err)
	assert.Equal(t, []string{"a.example.com", "*.b.example.com"}, rules)
	_, err = ParseAllowlistFile(strings.NewReader("10.0.0.1\n"))
	assert.ErrorContains(t, err, "line 1")
}

func TestHostFromURL(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "api.example.com", HostFromURL("https://api.example.com:8443/v1"))
	assert.Equal(t, "143.example.com", HostFromURL("143.example.com"))
	assert.Equal(t, "", HostFromURL("http://10.0.0.1/"))
	assert.Equal(t, "", HostFromURL(""))
}

// --- end-to-end through Server.handle ---

type fakeResolver map[string][]netip.Addr

func (f fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if a, ok := f[host]; ok {
		return a, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// fakeDialer records the requested address and connects to a local echo
// upstream instead.
type fakeDialer struct {
	upstream string
	dialed   chan netip.AddrPort
	static   chan bool
}

func (d fakeDialer) DialUpstream(ctx context.Context, addr netip.AddrPort, static bool) (net.Conn, error) {
	d.dialed <- addr
	d.static <- static
	var nd net.Dialer
	return nd.DialContext(ctx, "tcp", d.upstream)
}

type testEnv struct {
	srv      *Server
	ln       net.Listener
	listener Listener
	dialer   fakeDialer
	dir      string
}

func newTestEnv(t *testing.T, mode Mode, static bool, opts ...func(*Config)) *testEnv {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "mode"), []byte(string(mode)+"\n"), 0o644))

	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = upstream.Close() })
	go func() {
		for {
			c, err := upstream.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				// Echo each line back with a marker until the client is done.
				br := bufio.NewReader(c)
				for {
					line, err := br.ReadString('\n')
					if line != "" {
						_, _ = io.WriteString(c, "upstream:"+line)
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()

	base, err := NewAllowlist([]string{"allowed.example.com"})
	require.NoError(t, err)
	d := fakeDialer{upstream: upstream.Addr().String(), dialed: make(chan netip.AddrPort, 4), static: make(chan bool, 4)}
	cfg := Config{
		Base:         base,
		ModeFile:     filepath.Join(dir, "mode"),
		ClientsFile:  filepath.Join(dir, "clients.tsv"),
		OrgHostsFile: filepath.Join(dir, "org-hosts.tsv"),
		ARPFile:      filepath.Join(dir, "arp"),
		Dialer:       d,
		Resolver: fakeResolver{
			"allowed.example.com":  {netip.MustParseAddr("93.184.215.14")},
			"org.example.com":      {netip.MustParseAddr("93.184.215.15")},
			"other.example.com":    {netip.MustParseAddr("93.184.215.16")},
			"internal.example.com": {netip.MustParseAddr("10.0.0.5")},
		},
		Logger: zerolog.Nop(),
	}
	for _, o := range opts {
		o(&cfg)
	}
	srv, err := NewServer(cfg)
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	l := Listener{
		Addr:     netip.MustParseAddrPort(ln.Addr().String()),
		Protocol: ProtocolHTTP,
		Bridge:   "test",
		Subnet:   netip.MustParsePrefix("127.0.0.0/8"),
		Static:   static,
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = srv.Serve(ctx, ln, l) }()
	return &testEnv{srv: srv, ln: ln, listener: l, dialer: d, dir: dir}
}

// request sends an HTTP request for host and returns what came back.
func (e *testEnv) request(t *testing.T, host string) string {
	t.Helper()
	c, err := net.Dial("tcp", e.ln.Addr().String())
	require.NoError(t, err)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, err = io.WriteString(c, "GET / HTTP/1.1\r\nHost: "+host+"\r\n\r\n")
	require.NoError(t, err)
	_ = c.(*net.TCPConn).CloseWrite()
	out, _ := io.ReadAll(c)
	return string(out)
}

func TestServerEnforceAllowsOnlyAllowlistedHosts(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, ModeEnforce, false)

	assert.True(t, strings.HasPrefix(e.request(t, "allowed.example.com"), "upstream:GET / HTTP/1.1\r\n"))
	assert.Equal(t, netip.MustParseAddrPort("93.184.215.14:80"), <-e.dialer.dialed, "dials the resolved public address on the HTTP port")
	assert.False(t, <-e.dialer.static)

	assert.Empty(t, e.request(t, "other.example.com"), "enforce mode closes disallowed connections")
	assert.Empty(t, e.request(t, "internal.example.com"), "never dials non-public addresses")
	assert.Len(t, e.dialer.dialed, 0)
}

func TestServerLogModePassesButStillRefusesPrivate(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, ModeLog, true)
	assert.NotEmpty(t, e.request(t, "other.example.com"), "log mode lets disallowed hosts through")
	assert.Equal(t, netip.MustParseAddrPort("93.184.215.16:80"), <-e.dialer.dialed)
	assert.True(t, <-e.dialer.static, "static-bridge clients dial through the tunnel")
	assert.Empty(t, e.request(t, "internal.example.com"), "private destinations are refused in every mode")
}

func TestServerOrgHostsNeedMatchingMAC(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, ModeEnforce, false)
	write := func(name, body string) {
		require.NoError(t, os.WriteFile(filepath.Join(e.dir, name), []byte(body), 0o644))
	}
	write("clients.tsv", "127.0.0.1\taa:aa:aa:aa:aa:01\torg-1\tc1\t\n")
	write("org-hosts.tsv", "org-1\torg.example.com\norg-2\tother.example.com\n")
	arpHeader := "IP address HW type Flags HW address Mask Device\n"

	// ARP says another endpoint holds the address now: base list only.
	write("arp", arpHeader+"127.0.0.1 0x1 0x2 aa:aa:aa:aa:aa:99 * br\n")
	decision, _ := e.srv.Decide(netip.MustParseAddr("127.0.0.1"), "org.example.com")
	assert.False(t, decision.Allowed)

	write("arp", arpHeader+"127.0.0.1 0x1 0x2 aa:aa:aa:aa:aa:01 * br\n")
	// The clients cache re-reads at most once a second.
	assert.Eventually(t, func() bool {
		d, _ := e.srv.Decide(netip.MustParseAddr("127.0.0.1"), "org.example.com")
		return d.Allowed && d.Reason == "org_allowlist"
	}, 3*time.Second, 100*time.Millisecond)
	assert.True(t, strings.HasPrefix(e.request(t, "org.example.com"), "upstream:GET / HTTP/1.1\r\n"))
}

func TestServerIgnoresClientsOutsideSubnet(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, ModeLog, false)
	e.listener.Subnet = netip.MustParsePrefix("172.30.0.0/24")
	srv := e.srv
	server, client := net.Pipe()
	defer client.Close()
	done := make(chan struct{})
	go func() {
		srv.handle(context.Background(), &addrConn{Conn: server, remote: "203.0.113.9:5555"}, e.listener)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("connection from outside the bridge subnet was not closed")
	}
}

type addrConn struct {
	net.Conn
	remote string
}

func (a *addrConn) RemoteAddr() net.Addr {
	ap := netip.MustParseAddrPort(a.remote)
	return net.TCPAddrFromAddrPort(ap)
}

func TestParseKernelDrop(t *testing.T) {
	t.Parallel()
	rec := "4,1234,5678,-;143-sandbox-egress: IN=br-0f342824354d OUT=eth0 MAC=aa SRC=172.30.0.10 DST=8.8.4.4 LEN=60 TOS=0x00 PROTO=TCP SPT=40000 DPT=22 WINDOW=64240 SYN \n"
	d, ok := ParseKernelDrop(KmsgMessage(rec))
	require.True(t, ok)
	assert.Equal(t, KernelDrop{In: "br-0f342824354d", Out: "eth0", Src: netip.MustParseAddr("172.30.0.10"), Dst: netip.MustParseAddr("8.8.4.4"), Proto: "TCP", DstPort: "22"}, d)

	_, ok = ParseKernelDrop("6,1,2,-;some other kernel message SRC=1.2.3.4")
	assert.False(t, ok)
}

func TestKernelLogPrefixMatchesFirewall(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../deploy/scripts/sandbox-firewall.sh")
	require.NoError(t, err)
	assert.Contains(t, string(data), `EGRESS_LOG_PREFIX="`+KernelLogPrefix+`"`)
}

func TestServerLimitsConnectionsPerClient(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, ModeEnforce, false, func(c *Config) { c.MaxConnsPerClient = 3 })
	var held []net.Conn
	for range 3 {
		c, err := net.Dial("tcp", e.ln.Addr().String())
		require.NoError(t, err)
		held = append(held, c) // idle: never sends a hostname
	}
	defer func() {
		for _, c := range held {
			_ = c.Close()
		}
	}()
	require.Eventually(t, func() bool {
		e.srv.limitMu.Lock()
		defer e.srv.limitMu.Unlock()
		return e.srv.active == 3
	}, 2*time.Second, 20*time.Millisecond)

	extra, err := net.Dial("tcp", e.ln.Addr().String())
	require.NoError(t, err)
	defer extra.Close()
	_ = extra.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = extra.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF, "a connection over the per-client limit is closed before anything is read")

	_ = held[0].Close()
	require.Eventually(t, func() bool {
		e.srv.limitMu.Lock()
		defer e.srv.limitMu.Unlock()
		return e.srv.active == 2
	}, 2*time.Second, 20*time.Millisecond, "closing a connection releases its slot")
}

func TestServerClosesLogModeStreamsAtEnforceCutover(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, ModeLog, false, func(c *Config) {
		c.PolicyRecheck = 50 * time.Millisecond
		c.ModeReload = time.Millisecond
	})
	c, err := net.Dial("tcp", e.ln.Addr().String())
	require.NoError(t, err)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, err = io.WriteString(c, "GET / HTTP/1.1\r\nHost: other.example.com\r\n\r\n")
	require.NoError(t, err)
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "upstream:GET / HTTP/1.1\r\n", line, "log mode lets the stream through")

	require.NoError(t, os.WriteFile(filepath.Join(e.dir, "mode"), []byte("enforce\n"), 0o644))
	_, err = io.ReadAll(br)
	require.NoError(t, err, "the stream ends (EOF) instead of hanging")
	_, werr := io.WriteString(c, "more\n")
	_, rerr := br.ReadString('\n')
	assert.True(t, werr != nil || rerr != nil, "the stream is closed after the switch to enforce")
}

func writeIdentity(t *testing.T, dir, orgHosts string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "clients.tsv"), []byte("127.0.0.1\taa:aa:aa:aa:aa:01\torg-1\tc1\tapi.143.example.com\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "arp"), []byte("IP address HW type Flags HW address Mask Device\n127.0.0.1 0x1 0x2 aa:aa:aa:aa:aa:01 * br\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "org-hosts.tsv"), []byte(orgHosts), 0o644))
}

func TestServerContainerHostsFromLabel(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, ModeEnforce, false)
	writeIdentity(t, e.dir, "")
	assert.Eventually(t, func() bool {
		d, _ := e.srv.Decide(netip.MustParseAddr("127.0.0.1"), "api.143.example.com")
		return d.Allowed && d.Reason == "container_allowlist"
	}, 3*time.Second, 50*time.Millisecond)
}

// Removing a host from the org's settings (the worker re-publishes the
// file) closes open streams to it, not only new connections.
func TestServerClosesStreamsWhenOrgHostRevoked(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, ModeEnforce, false, func(c *Config) { c.PolicyRecheck = 50 * time.Millisecond })
	writeIdentity(t, e.dir, "org-1\torg.example.com\n")
	require.Eventually(t, func() bool {
		d, _ := e.srv.Decide(netip.MustParseAddr("127.0.0.1"), "org.example.com")
		return d.Allowed
	}, 3*time.Second, 50*time.Millisecond)

	c, err := net.Dial("tcp", e.ln.Addr().String())
	require.NoError(t, err)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(6 * time.Second))
	_, err = io.WriteString(c, "GET / HTTP/1.1\r\nHost: org.example.com\r\n\r\n")
	require.NoError(t, err)
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "upstream:GET / HTTP/1.1\r\n", line)

	require.NoError(t, os.WriteFile(filepath.Join(e.dir, "org-hosts.tsv"), []byte(""), 0o644))
	_, err = io.ReadAll(br)
	require.NoError(t, err, "the stream ends once the org no longer allows the host")
}

type fixedOrigDst struct{ dst netip.AddrPort }

func (f fixedOrigDst) get(net.Conn) (netip.AddrPort, error) { return f.dst, nil }

// Log mode forwards to where the sandbox addressed the connection instead
// of re-resolving the name.
func TestServerLogModeUsesOriginalDestination(t *testing.T) {
	t.Parallel()
	orig := netip.MustParseAddrPort("93.184.215.99:443")
	e := newTestEnv(t, ModeLog, false, func(c *Config) { c.OriginalDst = fixedOrigDst{orig}.get })
	assert.NotEmpty(t, e.request(t, "allowed.example.com"))
	assert.Equal(t, orig, <-e.dialer.dialed, "log mode dials the original destination, not the proxy's resolution")
}

func TestOrgHostsFileRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "org-hosts.tsv")
	require.NoError(t, WriteOrgHostsFile(path, map[string][]string{
		"org-b": {"b.example.com", "10.0.0.1", "*.B.example.org"},
		"org-a": {"a.example.com"},
		"org-c": {"not a host"},
	}))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "org-a\ta.example.com\norg-b\t*.b.example.org,b.example.com\n", string(data), "sorted, validated; orgs with no valid hosts omitted")
	assert.Equal(t, map[string][]string{"org-a": {"a.example.com"}, "org-b": {"*.b.example.org", "b.example.com"}}, ParseOrgHosts(strings.NewReader(string(data))))
}

func TestPublishOrgHostsKeepsFileOnLoadError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "org-hosts.tsv")
	require.NoError(t, os.WriteFile(path, []byte("org-a\ta.example.com\n"), 0o644))
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // publish once, then stop
	PublishOrgHosts(ctx, path, time.Hour, func(context.Context) (map[string][]string, error) {
		return nil, assert.AnError
	}, zerolog.Nop())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "org-a\ta.example.com\n", string(data), "a failed load leaves the previous list")
}

// Two worker generations publishing the same file are serialized from the
// database read to the file replacement, so a publish that read before a
// host was removed can't replace the newer list afterwards.
func TestPublishOrgHostsSerializesReadAndWrite(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "org-hosts.tsv")
	oldReadStarted, releaseOld := make(chan struct{}), make(chan struct{})
	oldDone := make(chan struct{})
	go func() {
		defer close(oldDone)
		publishOrgHostsOnce(context.Background(), path, func(context.Context) (map[string][]string, error) {
			close(oldReadStarted)
			<-releaseOld // read before the removal, then stall
			return map[string][]string{"org-a": {"a.example.com", "revoked.example.com"}}, nil
		}, zerolog.Nop())
	}()
	<-oldReadStarted

	newRead := make(chan struct{})
	newDone := make(chan struct{})
	go func() {
		defer close(newDone)
		publishOrgHostsOnce(context.Background(), path, func(context.Context) (map[string][]string, error) {
			close(newRead)
			return map[string][]string{"org-a": {"a.example.com"}}, nil
		}, zerolog.Nop())
	}()
	select {
	case <-newRead:
		t.Fatal("the second publish read the database while the first held the lock")
	case <-time.After(300 * time.Millisecond):
	}
	close(releaseOld)
	<-oldDone
	<-newDone
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "org-a\ta.example.com\n", string(data), "the later read wins")
}

// Enforce mode checks every HTTP request on a connection, not only the first.
func TestServerChecksEveryHTTPRequest(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, ModeEnforce, false)
	send := func(t *testing.T, payload string) (string, error) {
		t.Helper()
		c, err := net.Dial("tcp", e.ln.Addr().String())
		require.NoError(t, err)
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_, err = io.WriteString(c, payload)
		require.NoError(t, err)
		_ = c.(*net.TCPConn).CloseWrite()
		out, err := io.ReadAll(c)
		return string(out), err
	}

	out, _ := send(t, "GET /a HTTP/1.1\r\nHost: allowed.example.com\r\n\r\nGET /b HTTP/1.1\r\nHost: allowed.example.com\r\n\r\n")
	assert.Contains(t, out, "upstream:GET /a HTTP/1.1\r\n")
	assert.Contains(t, out, "upstream:GET /b HTTP/1.1\r\n", "same-host keep-alive requests are forwarded")

	out, _ = send(t, "POST /a HTTP/1.1\r\nHost: allowed.example.com\r\nContent-Length: 6\r\n\r\nbody\r\nGET /b HTTP/1.1\r\nHost: other.example.com\r\n\r\n")
	assert.Contains(t, out, "upstream:POST /a HTTP/1.1\r\n", "the allowed first request goes through")
	assert.NotContains(t, out, "GET /b", "a second request for a denied host never reaches the upstream")

	out, _ = send(t, "GET / HTTP/1.1\r\nHost: allowed.example.com\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n")
	assert.Empty(t, out, "h2c upgrades are refused: the proxy couldn't see the multiplexed requests")

	out, _ = send(t, "GET http://allowed.example.com/ HTTP/1.1\r\nHost: other.example.com\r\n\r\n")
	assert.Empty(t, out, "a request target naming an allowed host can't carry a Host header for a denied one")
}

func TestForwardHTTPRequestsRefusesUpgradesAndHugeHeads(t *testing.T) {
	t.Parallel()
	var dst strings.Builder
	in := "GET /ws HTTP/1.1\r\nHost: a.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n\x81\x05hello"
	err := forwardHTTPRequests(&dst, strings.NewReader(in), func(string) string { return "" }, zerolog.Nop())
	require.ErrorIs(t, err, errRequestDenied, "upgrades end request-level checks, so they are refused")
	assert.Empty(t, dst.String(), "nothing of the upgrade request is forwarded")

	dst.Reset()
	fronted := "GET / HTTP/1.1\r\nHost: a.example.com\r\n\r\nGET http://a.example.com/ HTTP/1.1\r\nHost: denied.example.com\r\n\r\n"
	err = forwardHTTPRequests(&dst, strings.NewReader(fronted), func(string) string { return "" }, zerolog.Nop())
	require.ErrorIs(t, err, errRequestDenied, "a later request whose target names a host is refused")
	assert.Equal(t, "GET / HTTP/1.1\r\nHost: a.example.com\r\n\r\n", dst.String(), "only the first request was forwarded")

	dst.Reset()
	huge := "GET / HTTP/1.1\r\nHost: a.example.com\r\n\r\nGET / HTTP/1.1\r\nHost: a.example.com\r\nX-Pad: " + strings.Repeat("a", 512<<10) + "\r\n\r\n"
	err = forwardHTTPRequests(&dst, strings.NewReader(huge), func(string) string { return "" }, zerolog.Nop())
	require.Error(t, err, "an oversized request head ends the connection")
	assert.Equal(t, "GET / HTTP/1.1\r\nHost: a.example.com\r\n\r\n", dst.String(), "only the first, complete request was forwarded")

	dst.Reset()
	body := strings.Repeat("b", 1<<20)
	post := "POST /up HTTP/1.1\r\nHost: a.example.com\r\nContent-Length: " + fmt.Sprint(len(body)) + "\r\n\r\n" + body
	require.NoError(t, forwardHTTPRequests(&dst, strings.NewReader(post), func(string) string { return "" }, zerolog.Nop()))
	assert.Equal(t, post, dst.String(), "large bodies stream through (they aren't held as one block)")

	// A large (but allowed) head grows the unforwarded buffer; later
	// requests on the connection still go through byte for byte after the
	// forwarder gives that buffer back.
	dst.Reset()
	big := "GET /big HTTP/1.1\r\nHost: a.example.com\r\nX-Pad: " + strings.Repeat("p", 30<<10) + "\r\n\r\n"
	small := "POST /s HTTP/1.1\r\nHost: a.example.com\r\nContent-Length: 5\r\n\r\nhello"
	stream := big + small + big + small
	require.NoError(t, forwardHTTPRequests(&dst, strings.NewReader(stream), func(string) string { return "" }, zerolog.Nop()))
	assert.Equal(t, stream, dst.String())

	// A later head that doesn't fit the unforwarded-bytes limit is refused.
	dst.Reset()
	over := "GET /a HTTP/1.1\r\nHost: a.example.com\r\n\r\nGET /b HTTP/1.1\r\nHost: a.example.com\r\nX-Pad: " + strings.Repeat("p", maxUnforwardedBytes) + "\r\n\r\n"
	require.ErrorIs(t, forwardHTTPRequests(&dst, strings.NewReader(over), func(string) string { return "" }, zerolog.Nop()), errRequestHeadSize)
}

// After forwarding a large request head, the forwarder keeps only the
// read-ahead, not a buffer the size of the head (idle connections must stay
// small: see the memory budget in server.go).
func TestMeterReaderForwardGivesBackLargeBuffer(t *testing.T) {
	t.Parallel()
	head := make([]byte, 30<<10)
	for i := range head {
		head[i] = byte(i)
	}
	m := &meterReader{buf: append([]byte(nil), head...)}
	var dst bytes.Buffer
	require.NoError(t, m.forward(&dst, 100))
	assert.Equal(t, head[:len(head)-100], dst.Bytes(), "everything but the read-ahead is forwarded")
	assert.Equal(t, head[len(head)-100:], m.buf, "the read-ahead is kept for the next request")
	assert.LessOrEqual(t, cap(m.buf), 2*httpReadBuffer, "the large buffer is given back")
	assert.Zero(t, m.sent)

	require.NoError(t, m.forward(&dst, 0))
	assert.Equal(t, head, dst.Bytes())
	assert.Empty(t, m.buf)
}

func TestServerOrgGrantsExpireWhenNotRepublished(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, ModeEnforce, false)
	writeIdentity(t, e.dir, "org-1\torg.example.com\n")
	require.Eventually(t, func() bool {
		d, _ := e.srv.Decide(netip.MustParseAddr("127.0.0.1"), "org.example.com")
		return d.Allowed
	}, 3*time.Second, 50*time.Millisecond)

	old := time.Now().Add(-10 * time.Minute)
	require.NoError(t, os.Chtimes(filepath.Join(e.dir, "org-hosts.tsv"), old, old))
	require.Eventually(t, func() bool {
		d, _ := e.srv.Decide(netip.MustParseAddr("127.0.0.1"), "org.example.com")
		return !d.Allowed && d.Reason == "org_allowlist_stale"
	}, 3*time.Second, 50*time.Millisecond, "a list the worker stopped refreshing no longer grants anything")
}

// The platform API host published by the worker reaches every sandbox, even
// one the proxy can't identify and even when the org list is stale.
func TestServerPlatformHostForEverySandbox(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, ModeEnforce, false)
	require.NoError(t, os.WriteFile(filepath.Join(e.dir, "org-hosts.tsv"), []byte("*\tapi.143.example.com\n"), 0o644))
	old := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(e.dir, "org-hosts.tsv"), old, old))
	assert.Eventually(t, func() bool {
		d, _ := e.srv.Decide(netip.MustParseAddr("127.0.0.9"), "api.143.example.com")
		return d.Allowed && d.Reason == "platform_allowlist"
	}, 3*time.Second, 50*time.Millisecond)
	d, _ := e.srv.Decide(netip.MustParseAddr("127.0.0.9"), "other.example.com")
	assert.False(t, d.Allowed)
}

// An idle stream is closed after StreamIdle; one whose client has half-closed
// is closed after HalfCloseIdle even if the upstream keeps it open.
func TestServerClosesIdleAndHalfClosedStreams(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, ModeEnforce, false, func(c *Config) {
		c.StreamIdle = 300 * time.Millisecond
		c.HalfCloseIdle = 300 * time.Millisecond
	})
	c, err := net.Dial("tcp", e.ln.Addr().String())
	require.NoError(t, err)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, err = io.WriteString(c, "GET / HTTP/1.1\r\nHost: allowed.example.com\r\n\r\n")
	require.NoError(t, err)
	br := bufio.NewReader(c)
	_, err = br.ReadString('\n')
	require.NoError(t, err)
	start := time.Now()
	_, err = io.ReadAll(br) // the test upstream keeps the connection open
	require.NoError(t, err, "the idle stream ends with EOF")
	assert.Less(t, time.Since(start), 3*time.Second, "closed by the idle limit, not the test deadline")
	require.Eventually(t, func() bool {
		e.srv.limitMu.Lock()
		defer e.srv.limitMu.Unlock()
		return e.srv.active == 0
	}, 3*time.Second, 20*time.Millisecond, "the connection slot is released")
}

type slowDialer struct {
	inner Dialer
	delay time.Duration
}

func (d slowDialer) DialUpstream(ctx context.Context, addr netip.AddrPort, static bool) (net.Conn, error) {
	time.Sleep(d.delay)
	return d.inner.DialUpstream(ctx, addr, static)
}

// A log-mode pass-through whose dial finishes after the host switched to
// enforce sends nothing to the old target.
func TestServerDropsPassthroughWhenEnforcedDuringDial(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, ModeLog, false, func(c *Config) {
		c.OriginalDst = fixedOrigDst{netip.MustParseAddrPort("93.184.215.99:80")}.get
		c.Dialer = slowDialer{inner: c.Dialer, delay: 500 * time.Millisecond}
	})
	c, err := net.Dial("tcp", env.ln.Addr().String())
	require.NoError(t, err)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, err = io.WriteString(c, "GET / HTTP/1.1\r\nHost: other.example.com\r\n\r\n")
	require.NoError(t, err)
	time.Sleep(150 * time.Millisecond) // the proxy is now dialing
	require.NoError(t, os.WriteFile(filepath.Join(env.dir, "mode"), []byte("enforce\n"), 0o644))
	out, _ := io.ReadAll(c)
	assert.Empty(t, string(out), "nothing reached the upstream: the stream was dropped after the dial")
}

// Only a missing mode file means log mode; one that can't be read fails
// closed to enforce (the firewall, run as root, may read it differently).
func TestServerModeFileUnreadableFailsClosed(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads files regardless of permissions")
	}
	e := newTestEnv(t, ModeLog, false)
	modeFile := filepath.Join(e.dir, "mode")
	assert.Equal(t, ModeLog, e.srv.mode.fresh(time.Now()))
	require.NoError(t, os.Chmod(modeFile, 0))
	t.Cleanup(func() { _ = os.Chmod(modeFile, 0o644) })
	assert.Equal(t, ModeEnforce, e.srv.mode.fresh(time.Now()), "unreadable means enforce")
	require.NoError(t, os.Remove(modeFile))
	assert.Equal(t, ModeLog, e.srv.mode.fresh(time.Now()), "missing means log")
}

// A mode entry the proxy can't resolve (a symlink to a path outside its
// mount, which the host firewall may still follow) fails closed, like an
// unreadable file; a symlink that resolves is followed.
func TestServerModeFileDanglingSymlinkFailsClosed(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t, ModeLog, false)
	modeFile := filepath.Join(e.dir, "mode")
	require.NoError(t, os.Remove(modeFile))
	require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "not-mounted", "mode"), modeFile))
	assert.Equal(t, ModeEnforce, e.srv.mode.fresh(time.Now()), "an unresolved entry means enforce, not a missing file")

	target := filepath.Join(t.TempDir(), "mode")
	require.NoError(t, os.WriteFile(target, []byte("off\n"), 0o644))
	require.NoError(t, os.Remove(modeFile))
	require.NoError(t, os.Symlink(target, modeFile))
	assert.Equal(t, ModeOff, e.srv.mode.fresh(time.Now()), "a symlink that resolves is followed")
}

// pipeDialer hands the proxy an upstream that never reads, so the proxy's
// writes block (sustained backpressure).
type pipeDialer struct{ held chan net.Conn }

func (d pipeDialer) DialUpstream(context.Context, netip.AddrPort, bool) (net.Conn, error) {
	proxySide, upstreamSide := net.Pipe()
	d.held <- upstreamSide // keep it open, never read
	return proxySide, nil
}

// A write blocked on an upstream that never drains times out, and the
// connection slot is released, even after the sandbox has gone away.
func TestServerReleasesSlotWhenUpstreamWriteBlocks(t *testing.T) {
	t.Parallel()
	held := make(chan net.Conn, 4)
	t.Cleanup(func() {
		close(held)
		for c := range held {
			_ = c.Close()
		}
	})
	for _, proto := range []Protocol{ProtocolHTTP, ProtocolTLS} {
		t.Run(string(proto), func(t *testing.T) {
			t.Parallel()
			e := newTestEnv(t, ModeEnforce, false, func(c *Config) {
				c.Dialer = pipeDialer{held: held}
				c.StreamIdle = 300 * time.Millisecond
				c.HalfCloseIdle = 300 * time.Millisecond
			})
			l := e.listener
			if proto == ProtocolTLS {
				// Re-serve the same listener address as TLS by handling one
				// connection directly.
				l.Protocol = ProtocolTLS
			}
			client, server := net.Pipe()
			done := make(chan struct{})
			go func() {
				e.srv.handle(context.Background(), &addrConn{Conn: server, remote: "127.0.0.1:40000"}, l)
				close(done)
			}()
			if proto == ProtocolTLS {
				go func() {
					c := tls.Client(client, &tls.Config{ServerName: "allowed.example.com", InsecureSkipVerify: true}) //nolint:gosec // never completes
					_ = c.Handshake()
				}()
			} else {
				go func() {
					_, _ = io.WriteString(client, "POST / HTTP/1.1\r\nHost: allowed.example.com\r\nContent-Length: 5\r\n\r\nhello")
				}()
			}
			time.Sleep(100 * time.Millisecond)
			_ = client.Close() // the sandbox goes away while the proxy's write is stuck
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("handler still blocked in a write after the idle limit")
			}
		})
	}
}
