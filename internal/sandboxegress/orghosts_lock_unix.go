//go:build unix

package sandboxegress

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// lockOrgHosts takes an exclusive flock on a lock file next to the org hosts
// file. Every worker generation on the host mounts that directory, so the
// lock is shared between them. It waits until ctx is done.
func lockOrgHosts(ctx context.Context, path string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(filepath.Dir(path), ".org-hosts.lock"), os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- next to the configured org hosts file
	if err != nil {
		return nil, err
	}
	fd := int(f.Fd()) // #nosec G115 -- a file descriptor fits an int
	for {
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() {
				_ = unix.Flock(fd, unix.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
