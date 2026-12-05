//go:build !linux

package sandboxegress

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"
)

var errLinuxOnly = errors.New("sandbox egress proxy requires Linux")

// HostDialer is Linux-only; see net_linux.go.
type HostDialer struct {
	StaticMark      int
	StaticInterface string
	StaticConfig    func() (mark int, iface string)
	Timeout         time.Duration
}

// DialUpstream implements Dialer.
func (HostDialer) DialUpstream(context.Context, netip.AddrPort, bool) (net.Conn, error) {
	return nil, errLinuxOnly
}

// OriginalDst is Linux-only.
func OriginalDst(net.Conn) (netip.AddrPort, error) { return netip.AddrPort{}, errLinuxOnly }

// ListenFreebind is Linux-only.
func ListenFreebind(context.Context, netip.AddrPort) (net.Listener, error) { return nil, errLinuxOnly }

// FollowKernelDrops is Linux-only.
func FollowKernelDrops(context.Context, string, func(KernelDrop)) error { return errLinuxOnly }
