//go:build linux

package worker

import (
	"fmt"
	"syscall"
)

func statfsDiskSample(path string) (dockerRootDiskSample, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return dockerRootDiskSample{}, fmt.Errorf("statfs %s: %w", path, err)
	}
	// df counts blocks in f_frsize units; fall back to f_bsize where unset.
	blockSize := st.Frsize
	if blockSize <= 0 {
		blockSize = st.Bsize
	}
	if blockSize <= 0 {
		return dockerRootDiskSample{}, fmt.Errorf("statfs %s: invalid block size %d", path, blockSize)
	}
	size := uint64(blockSize) // #nosec G115 -- checked positive above
	return dockerRootDiskSample{
		availableBytes: st.Bavail * size,
		totalBytes:     st.Blocks * size,
		freeInodes:     st.Ffree,
	}, nil
}
