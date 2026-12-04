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

// maxSniffBytes caps how much a client may send before the proxy has a
// hostname. A ClientHello or an HTTP request head larger than this is
// refused.
const maxSniffBytes = 64 << 10

var errSniffLimit = errors.New("client sent too much data before a hostname")

// recordingReader reads from r and keeps a copy of every byte so the bytes
// can be replayed to the upstream server once the hostname is known.
type recordingReader struct {
	r   io.Reader
	buf bytes.Buffer
}

func (rr *recordingReader) Read(p []byte) (int, error) {
	if rr.buf.Len() >= maxSniffBytes {
		return 0, errSniffLimit
	}
	if room := maxSniffBytes - rr.buf.Len(); len(p) > room {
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
	rec := &recordingReader{r: r}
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
// (without port) and every byte read.
func ReadHTTPHost(r io.Reader) (string, []byte, error) {
	rec := &recordingReader{r: r}
	req, err := http.ReadRequest(bufio.NewReaderSize(rec, 4096))
	if err != nil {
		return "", rec.buf.Bytes(), err
	}
	host := req.Host
	if h, _, splitErr := net.SplitHostPort(host); splitErr == nil {
		host = h
	}
	return strings.Trim(host, "[]"), rec.buf.Bytes(), nil
}
