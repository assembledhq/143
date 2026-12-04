//go:build linux

package sandboxegress

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// HostDialer dials upstream servers from the host network namespace.
// Connections for static-egress clients carry the static-egress routing mark
// and are bound to the tunnel interface, so they leave through the static IP
// or not at all: if the tunnel interface is missing the bind fails, and the
// connection is refused instead of falling back to the default route.
type HostDialer struct {
	StaticMark      int    // fwmark that routes through the tunnel table
	StaticInterface string // tunnel interface, e.g. wg-egress
	// StaticConfig, when set, supplies the mark and interface at dial time
	// (the values install-static-egress-worker.sh recorded), overriding the
	// two fields above.
	StaticConfig func() (mark int, iface string)
	Timeout      time.Duration
}

// DialUpstream implements Dialer.
func (d HostDialer) DialUpstream(ctx context.Context, addr netip.AddrPort, static bool) (net.Conn, error) {
	timeout := d.Timeout
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	dialer := net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	if static {
		mark, iface := d.StaticMark, d.StaticInterface
		if d.StaticConfig != nil {
			mark, iface = d.StaticConfig()
		}
		if iface == "" || mark == 0 {
			return nil, fmt.Errorf("static egress is not configured on this host")
		}
		dialer.Control = func(_, _ string, c syscall.RawConn) error {
			var sockErr error
			err := c.Control(func(fd uintptr) {
				if sockErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, mark); sockErr != nil {
					return
				}
				sockErr = unix.BindToDevice(int(fd), iface)
			})
			if err != nil {
				return err
			}
			if sockErr != nil {
				return fmt.Errorf("static egress socket setup: %w", sockErr)
			}
			return nil
		}
	}
	return dialer.DialContext(ctx, "tcp", addr.String())
}

// OriginalDst returns the destination a redirected connection was addressed
// to before the REDIRECT rule rewrote it (SO_ORIGINAL_DST).
func OriginalDst(conn net.Conn) (netip.AddrPort, error) {
	tc, ok := conn.(*net.TCPConn)
	if !ok {
		return netip.AddrPort{}, fmt.Errorf("not a TCP connection")
	}
	raw, err := tc.SyscallConn()
	if err != nil {
		return netip.AddrPort{}, err
	}
	var sa unix.RawSockaddrInet4
	var sockErr error
	err = raw.Control(func(fd uintptr) {
		size := uint32(unsafe.Sizeof(sa))
		// x/sys has no wrapper for SO_ORIGINAL_DST's sockaddr_in result.
		_, _, errno := unix.Syscall6(unix.SYS_GETSOCKOPT, fd, unix.SOL_IP, 80 /* SO_ORIGINAL_DST */, uintptr(unsafe.Pointer(&sa)), uintptr(unsafe.Pointer(&size)), 0) // #nosec G103 -- fixed-size sockaddr_in buffer
		if errno != 0 {
			sockErr = errno
		}
	})
	if err != nil {
		return netip.AddrPort{}, err
	}
	if sockErr != nil {
		return netip.AddrPort{}, sockErr
	}
	port := uint16(sa.Port>>8) | uint16(sa.Port<<8) // network byte order
	return netip.AddrPortFrom(netip.AddrFrom4(sa.Addr), port), nil
}

// ListenFreebind listens on addr even if the address isn't configured yet
// (the bridge may be created after the proxy starts).
func ListenFreebind(ctx context.Context, addr netip.AddrPort) (net.Listener, error) {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var sockErr error
		err := c.Control(func(fd uintptr) {
			sockErr = unix.SetsockoptInt(int(fd), unix.SOL_IP, unix.IP_FREEBIND, 1)
		})
		if err != nil {
			return err
		}
		return sockErr
	}}
	return lc.Listen(ctx, "tcp4", addr.String())
}
