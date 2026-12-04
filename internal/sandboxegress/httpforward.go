package sandboxegress

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/rs/zerolog"
)

var errRequestDenied = errors.New("request denied by sandbox egress policy")

// meterReader keeps every byte read so the raw bytes of each request can be
// forwarded unchanged once the request has been checked.
type meterReader struct {
	r   io.Reader
	buf []byte
}

func (m *meterReader) Read(p []byte) (int, error) {
	n, err := m.r.Read(p)
	m.buf = append(m.buf, p[:n]...)
	return n, err
}

// forwardHTTPRequests reads HTTP/1.x requests from src and forwards each to
// dst byte for byte, but only after check(host) returns "" for its Host.
// A denied request, or an upgrade to anything but WebSocket (h2c would
// multiplex requests the proxy can no longer see), ends the connection.
// After a WebSocket upgrade the rest of the stream is copied as is.
func forwardHTTPRequests(dst io.Writer, src io.Reader, check func(host string) string, ev zerolog.Logger) error {
	m := &meterReader{r: src}
	br := bufio.NewReaderSize(m, 32<<10)
	sent := 0
	flush := func() error {
		consumed := len(m.buf) - br.Buffered()
		if consumed > sent {
			if _, err := dst.Write(m.buf[sent:consumed]); err != nil {
				return err
			}
			sent = consumed
		}
		if sent >= 64<<10 {
			m.buf = append(m.buf[:0], m.buf[sent:]...)
			sent = 0
		}
		return nil
	}
	scratch := make([]byte, 32<<10)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		host := req.Host
		if h, _, splitErr := net.SplitHostPort(host); splitErr == nil {
			host = h
		}
		if reason := check(host); reason != "" {
			ev.Warn().Str("decision", "blocked").Str("request_host", host).Str("reason", reason).Msg("sandbox egress HTTP request blocked")
			return errRequestDenied
		}
		upgrade := req.Header.Get("Upgrade")
		if upgrade != "" && !strings.EqualFold(upgrade, "websocket") {
			ev.Warn().Str("decision", "blocked").Str("upgrade", upgrade).Msg("sandbox egress HTTP upgrade blocked")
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
		if upgrade != "" {
			// WebSocket: no more HTTP requests on this connection.
			if n := br.Buffered(); n > 0 {
				if _, err := io.CopyN(io.Discard, br, int64(n)); err != nil {
					return err
				}
			}
			if err := flush(); err != nil {
				return err
			}
			_, err := io.Copy(dst, m.r)
			return err
		}
	}
}
