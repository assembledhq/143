//go:build !linux

package worker

// Only Linux worker hosts run the Docker data root this sample describes.
func statfsDiskSample(string) (dockerRootDiskSample, error) {
	return dockerRootDiskSample{}, errDockerRootDiskUnsupported
}
