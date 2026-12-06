package sandboxegress

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// maxClientHelloBytes caps how much a TLS client may send before the proxy
// has a hostname (a ClientHello is a few KiB in practice). maxHTTPHeadBytes
// caps an HTTP request head, the same total nginx accepts by default; it is
// lower because parsing many small header lines costs several times their
// size. Larger ones are refused. See the memory budget in server.go.
const (
	maxClientHelloBytes = 64 << 10
	maxHTTPHeadBytes    = 32 << 10
)

var (
	errSniffLimit   = errors.New("client sent too much data before a hostname")
	errAbsoluteForm = errors.New("HTTP request target names a host")
)

// recordingReader reads from r and keeps a copy of every byte so the bytes
// can be replayed to the upstream server once the hostname is known.
type recordingReader struct {
	r     io.Reader
	limit int
	buf   bytes.Buffer
}

func (rr *recordingReader) Read(p []byte) (int, error) {
	if rr.buf.Len() >= rr.limit {
		return 0, errSniffLimit
	}
	if room := rr.limit - rr.buf.Len(); len(p) > room {
		p = p[:room]
	}
	n, err := rr.r.Read(p)
	rr.buf.Write(p[:n])
	return n, err
}

// readOnlyConn lets crypto/tls parse a ClientHello without writing anything
// back to the client.
type readOnlyConn struct{ r io.Reader }

func (c readOnlyConn) Read(p []byte) (int, error)     { return c.r.Read(p) }
func (readOnlyConn) Write(p []byte) (int, error)      { return 0, io.ErrClosedPipe }
func (readOnlyConn) Close() error                     { return nil }
func (readOnlyConn) LocalAddr() net.Addr              { return nil }
func (readOnlyConn) RemoteAddr() net.Addr             { return nil }
func (readOnlyConn) SetDeadline(time.Time) error      { return nil }
func (readOnlyConn) SetReadDeadline(time.Time) error  { return nil }
func (readOnlyConn) SetWriteDeadline(time.Time) error { return nil }

var errHelloRead = errors.New("client hello read")

// ReadTLSServerName reads a TLS ClientHello from r and returns the SNI
// hostname ("" when the client sent none) and every byte read, which must be
// forwarded to the upstream server unchanged.
func ReadTLSServerName(r io.Reader) (string, []byte, error) {
	rec := &recordingReader{r: r, limit: maxClientHelloBytes}
	var serverName string
	var sawHello bool
	// The handshake never completes: GetConfigForClient aborts it once the
	// ClientHello is parsed, so no TLS session is negotiated here.
	err := tls.Server(readOnlyConn{r: rec}, &tls.Config{ // #nosec G402 -- only parses the ClientHello
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			serverName = hello.ServerName
			sawHello = true
			return nil, errHelloRead
		},
	}).Handshake()
	if sawHello {
		return serverName, rec.buf.Bytes(), nil
	}
	if err == nil {
		err = errors.New("no client hello")
	}
	return "", rec.buf.Bytes(), err
}

// ReadHTTPHost reads an HTTP/1.x request head from r and returns the Host
// (without port) and every byte read. A request whose target names a host
// ("GET http://a/", CONNECT) has none: Go takes the host from the target and
// drops the Host header, but the bytes forwarded upstream keep both, and a
// shared frontend may route by the header instead.
func ReadHTTPHost(r io.Reader) (string, []byte, error) {
	rec := &recordingReader{r: r, limit: maxHTTPHeadBytes}
	br := bufio.NewReaderSize(rec, 4096)
	req, err := http.ReadRequest(br)
	if err != nil {
		return "", rec.buf.Bytes(), err
	}
	if req.URL.Host != "" {
		return "", rec.buf.Bytes(), errAbsoluteForm
	}
	// The head is what the parser consumed: everything read but the
	// read-ahead the bufio.Reader still holds.
	if err := checkRawHead(rec.buf.Bytes()[:rec.buf.Len()-br.Buffered()]); err != nil {
		return "", rec.buf.Bytes(), err
	}
	host := req.Host
	if h, _, splitErr := net.SplitHostPort(host); splitErr == nil {
		host = h
	}
	return strings.Trim(host, "[]"), rec.buf.Bytes(), nil
}
