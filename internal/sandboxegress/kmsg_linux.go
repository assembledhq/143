//go:build linux

package sandboxegress

import (
	"context"
	"errors"
	"io"
	"os"
	"syscall"
)

// FollowKernelDrops reads /dev/kmsg from its current end and calls fn for
// every egress firewall log line until ctx is done.
func FollowKernelDrops(ctx context.Context, path string, fn func(KernelDrop)) error {
	f, err := os.Open(path) // #nosec G304 -- /dev/kmsg, or a test fixture
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		_ = f.Close()
	}()
	// Skip the existing ring buffer: only new drops are reported.
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		_ = f.Close()
		return err
	}
	buf := make([]byte, 8192) // a /dev/kmsg read returns one record
	for {
		n, err := f.Read(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			// EPIPE: records were overwritten before we read them; carry on.
			if errors.Is(err, syscall.EPIPE) {
				continue
			}
			return err
		}
		if d, ok := ParseKernelDrop(KmsgMessage(string(buf[:n]))); ok {
			fn(d)
		}
	}
}
