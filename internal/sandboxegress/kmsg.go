package sandboxegress

import (
	"net/netip"
	"strings"
)

// KernelLogPrefix is the --log-prefix sandbox-firewall.sh puts on egress
// LOG rules. Keep in sync with EGRESS_LOG_PREFIX there.
const KernelLogPrefix = "143-sandbox-egress: "

// KernelDrop is one firewall log line for sandbox traffic the proxy didn't
// carry (anything other than TCP 443/80, or traffic to the host itself).
type KernelDrop struct {
	In, Out  string
	Src, Dst netip.Addr
	Proto    string
	DstPort  string
}

// ParseKernelDrop parses a kernel log message produced by the egress LOG
// rules. It returns false for any other message.
func ParseKernelDrop(msg string) (KernelDrop, bool) {
	_, rest, ok := strings.Cut(msg, KernelLogPrefix)
	if !ok {
		return KernelDrop{}, false
	}
	var d KernelDrop
	for field := range strings.FieldsSeq(rest) {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		switch key {
		case "IN":
			d.In = value
		case "OUT":
			d.Out = value
		case "SRC":
			d.Src, _ = netip.ParseAddr(value)
		case "DST":
			d.Dst, _ = netip.ParseAddr(value)
		case "PROTO":
			d.Proto = value
		case "DPT":
			d.DstPort = value
		}
	}
	return d, d.Src.IsValid()
}

// KmsgMessage extracts the message from a /dev/kmsg record
// ("prio,seq,usec,flags;message").
func KmsgMessage(record string) string {
	if _, msg, ok := strings.Cut(record, ";"); ok {
		return strings.TrimRight(msg, "\n")
	}
	return strings.TrimRight(record, "\n")
}
