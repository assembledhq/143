package sandboxegress

import (
	"bufio"
	"errors"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"
)

// Client is one container on a sandbox bridge, as recorded by
// sandbox-netpolicy.sh from Docker's network and label state.
type Client struct {
	IP          netip.Addr
	MAC         string // lower case
	OrgID       string
	ContainerID string
	ExtraHosts  []string // validated allowlist rules from the container's label
}

// ParseClients parses the clients file written by sandbox-netpolicy.sh.
// Each line is: ip TAB mac TAB org_id TAB container_id TAB comma-separated
// hosts. Malformed lines and invalid host rules are skipped: a container
// whose entry can't be read gets the base allowlist only.
func ParseClients(r io.Reader) map[netip.Addr]Client {
	out := map[netip.Addr]Client{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		fields := strings.Split(sc.Text(), "\t")
		if len(fields) != 5 {
			continue
		}
		ip, err := netip.ParseAddr(fields[0])
		if err != nil {
			continue
		}
		var hosts []string
		for h := range strings.SplitSeq(fields[4], ",") {
			if rule, err := NormalizeHostRule(h); err == nil {
				hosts = append(hosts, rule)
			}
		}
		out[ip] = Client{
			IP:          ip,
			MAC:         strings.ToLower(fields[1]),
			OrgID:       fields[2],
			ContainerID: fields[3],
			ExtraHosts:  hosts,
		}
	}
	// A read error leaves the entries parsed so far; containers after it get
	// the base allowlist only, which fails closed.
	_ = sc.Err()
	return out
}

// ParseARP parses /proc/net/arp into IP -> lower-case MAC for complete
// entries.
func ParseARP(r io.Reader) map[netip.Addr]string {
	out := map[netip.Addr]string{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		// IP address, HW type, Flags, HW address, Mask, Device
		if len(f) < 6 || f[2] == "0x0" {
			continue
		}
		ip, err := netip.ParseAddr(f[0])
		if err != nil {
			continue
		}
		out[ip] = strings.ToLower(f[3])
	}
	// A partial table fails closed: missing entries get the base allowlist.
	_ = sc.Err()
	return out
}

// fileCache re-reads a small file at most once per interval and when its
// modification time changes.
type fileCache[T any] struct {
	path     string
	interval time.Duration
	parse    func(io.Reader) T
	missing  T // value when the file doesn't exist
	// unreadable is the value when the file exists but can't be read. It
	// defaults to missing; the mode file sets it to fail closed.
	unreadable T

	mu      sync.Mutex
	checked time.Time
	modTime time.Time
	value   T
	loaded  bool
}

func newFileCache[T any](path string, interval time.Duration, parse func(io.Reader) T, missing T) *fileCache[T] {
	return &fileCache[T]{path: path, interval: interval, parse: parse, missing: missing, unreadable: missing}
}

// fresh re-reads the file now, ignoring the reload interval.
func (c *fileCache[T]) fresh(now time.Time) T {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checked = time.Time{}
	c.modTime = time.Time{} // force a re-parse even if the mtime is unchanged
	return c.refresh(now)
}

func (c *fileCache[T]) get(now time.Time) T {
	v, _ := c.getWithModTime(now)
	return v
}

// getWithModTime also returns the file's modification time (zero when the
// file is missing).
func (c *fileCache[T]) getWithModTime(now time.Time) (T, time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refresh(now), c.modTime
}

// absent reports whether err means there is no entry at the path at all. A
// symlink whose target doesn't resolve here (for example one pointing
// outside the directory mounted into the proxy, which the host can still
// follow) is an entry that can't be read, not a missing one.
func (c *fileCache[T]) absent(err error) bool {
	if !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	_, lerr := os.Lstat(c.path)
	return errors.Is(lerr, fs.ErrNotExist)
}

func (c *fileCache[T]) refresh(now time.Time) T {
	if c.loaded && now.Sub(c.checked) < c.interval {
		return c.value
	}
	c.checked = now
	st, err := os.Stat(c.path)
	if err != nil {
		c.value, c.loaded, c.modTime = c.unreadable, true, time.Time{}
		if c.absent(err) {
			c.value = c.missing
		}
		return c.value
	}
	// interval 0 means "re-read every time": procfs files such as
	// /proc/net/arp don't update their modification time.
	if c.interval > 0 && c.loaded && st.ModTime().Equal(c.modTime) {
		return c.value
	}
	f, err := os.Open(c.path)
	if err != nil {
		c.value, c.loaded, c.modTime = c.unreadable, true, time.Time{}
		if c.absent(err) {
			c.value = c.missing
		}
		return c.value
	}
	defer f.Close()
	c.value, c.loaded, c.modTime = c.parse(f), true, st.ModTime()
	return c.value
}
