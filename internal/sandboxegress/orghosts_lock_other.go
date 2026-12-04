//go:build !unix

package sandboxegress

import "context"

// lockOrgHosts is a no-op where flock isn't available; workers run on Linux.
func lockOrgHosts(context.Context, string) (func(), error) { return func() {}, nil }
