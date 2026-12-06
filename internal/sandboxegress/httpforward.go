package sandboxegress

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/rs/zerolog"
	"golang.org/x/net/http/httpguts"
)

var (
	errRequestDenied   = errors.New("request denied by sandbox egress policy")
	errRequestHeadSize = errors.New("HTTP request head too large")
	errAmbiguousHead   = errors.New("HTTP request head could be read differently upstream")
)

// checkRawHead refuses request heads that Go parses one way and a more
// lenient upstream frontend might parse another. The proxy checks Go's parse
// but forwards the raw bytes, so such a head could carry a Host (or a second,
// hidden request) the proxy never checked. head is the request line and
// header lines, through the blank line that ends them. Refused: lines not
// ended by CRLF, folded (continuation) lines, header names that aren't
// tokens ("Host : x"), and Transfer-Encoding together with Content-Length or
// on HTTP/1.0 (Go frames those by Content-Length; others may not).
func checkRawHead(head []byte) error {
	lines := bytes.Split(head, []byte("\n"))
	// What follows the final LF must be empty, and the line before it blank.
	if len(lines) < 3 || len(lines[len(lines)-1]) != 0 || string(lines[len(lines)-2]) != "\r" {
		return errAmbiguousHead
	}
	var http11, te, cl bool
	for i, line := range lines[:len(lines)-2] {
		line, ok := bytes.CutSuffix(line, []byte("\r"))
		if !ok || len(line) == 0 || bytes.IndexByte(line, '\r') >= 0 {
			return errAmbiguousHead
		}
		if i == 0 {
			http11 = bytes.HasSuffix(line, []byte(" HTTP/1.1"))
			continue
		}
		name, _, found := bytes.Cut(line, []byte(":"))
		if !found || !httpguts.ValidHeaderFieldName(string(name)) {
			return errAmbiguousHead
		}
		switch strings.ToLower(string(name)) {
		case "transfer-encoding":
			te = true
		case "content-length":
			cl = true
		}
	}
	if te && (cl || !http11) {
		return errAmbiguousHead
	}
	return nil
}

// httpReadBuffer is the forwarder's read-ahead and body scratch size: small,
// because plain HTTP connections can sit idle for a long time and each one
// keeps them. http.ReadRequest handles header lines longer than this.
const httpReadBuffer = 4 << 10

// maxUnforwardedBytes bounds what the HTTP forwarder holds that it hasn't
// sent upstream yet: one request head (the same cap as the initial sniff)
// plus the read-ahead buffer. Bodies are forwarded as they are read.
const maxUnforwardedBytes = maxHTTPHeadBytes + httpReadBuffer

// meterReader keeps the bytes read but not yet forwarded, so each request's
// raw bytes can be sent unchanged once it has been checked.
type meterReader struct {
	r    io.Reader
	buf  []byte
	sent int
}

func (m *meterReader) Read(p []byte) (int, error) {
	room := maxUnforwardedBytes - (len(m.buf) - m.sent)
	if room <= 0 {
		return 0, errRequestHeadSize
	}
	if len(p) > room {
		p = p[:room]
	}
	n, err := m.r.Read(p)
	m.buf = append(m.buf, p[:n]...)
	return n, err
}

// forward writes the bytes the parser has consumed (all but the last
// buffered, which the read-ahead still holds) to dst. It keeps only the
// read-ahead and gives back a buffer a large request head grew, so an idle
// connection holds a few KiB rather than the largest head it ever sent.
func (m *meterReader) forward(dst io.Writer, buffered int) error {
	consumed := len(m.buf) - buffered
	if consumed > m.sent {
		if _, err := dst.Write(m.buf[m.sent:consumed]); err != nil {
			return err
		}
		m.sent = consumed
	}
	rest := m.buf[m.sent:]
	switch {
	case cap(m.buf) > 2*httpReadBuffer:
		m.buf = append(make([]byte, 0, max(len(rest), httpReadBuffer)), rest...)
	case m.sent > 0:
		m.buf = append(m.buf[:0], rest...)
	}
	m.sent = 0
	return nil
}

// forwardHTTPRequests reads HTTP/1.x requests from src and forwards each to
// dst byte for byte, but only after check(host) returns "" for its Host.
// A denied request, a request target that names a host, an oversized
// request head, or any protocol upgrade ends
// the connection: after an upgrade (WebSocket, h2c) the proxy could no
// longer see which host later traffic is for, and the upstream might even
// decline it and keep serving HTTP requests the proxy hasn't checked.
func forwardHTTPRequests(dst io.Writer, src io.Reader, check func(host string) string, ev zerolog.Logger) error {
	m := &meterReader{r: src}
	br := bufio.NewReaderSize(m, httpReadBuffer)
	flush := func() error { return m.forward(dst, br.Buffered()) }
	scratch := make([]byte, httpReadBuffer)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			if errors.Is(err, errRequestHeadSize) {
				ev.Warn().Str("decision", "blocked").Str("reason", "request_head_too_large").Msg("sandbox egress HTTP request blocked")
			}
			return err
		}
		// Not yet forwarded: exactly this request's head (the body is unread).
		if err := checkRawHead(m.buf[m.sent : len(m.buf)-br.Buffered()]); err != nil {
			ev.Warn().Str("decision", "blocked").Str("reason", "ambiguous_request").Msg("sandbox egress HTTP request blocked")
			return errRequestDenied
		}
		if req.URL.Host != "" {
			// See ReadHTTPHost: the Host header forwarded upstream could
			// name a different host than the one checked.
			ev.Warn().Str("decision", "blocked").Str("reason", "absolute_form").Msg("sandbox egress HTTP request blocked")
			return errRequestDenied
		}
		host := req.Host
		if h, _, splitErr := net.SplitHostPort(host); splitErr == nil {
			host = h
		}
		if reason := check(host); reason != "" {
			ev.Warn().Str("decision", "blocked").Str("request_host", host).Str("reason", reason).Msg("sandbox egress HTTP request blocked")
			return errRequestDenied
		}
		if upgrade := req.Header.Get("Upgrade"); upgrade != "" {
			ev.Warn().Str("decision", "blocked").Str("upgrade", upgrade).Str("reason", "http_upgrade").Msg("sandbox egress HTTP upgrade blocked (use TLS)")
			return errRequestDenied
		}
		if err := flush(); err != nil {
			return err
		}
		for {
			_, rerr := req.Body.Read(scratch)
			if err := flush(); err != nil {
				return err
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				return rerr
			}
		}
	}
}
