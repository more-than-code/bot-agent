// Package privateaddr finds the host's private network address: the one
// private IPv4 address of the interface that private_interface in
// runner.toml names (agent-protocol v1.34). The agent and the root helper
// both read it from the kernel with this package, never from each other.
package privateaddr

import (
	"net/netip"
	"regexp"
	"strings"
)

// interfaceRE is a Linux interface name (at most 15 bytes) without the
// characters that would need care in a config line.
var interfaceRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)

// ranges are the RFC 1918 blocks and 100.64.0.0/10, which Tailscale and
// NetBird use.
var ranges = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"),
}

// ValidInterface reports a name private_interface may have. Loopback and
// Docker's own interfaces are never the host's private network.
func ValidInterface(name string) bool {
	if !interfaceRE.MatchString(name) || name == "lo" {
		return false
	}
	for _, prefix := range []string{"docker", "br-", "veth"} {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	return true
}

// ValidAddress reports a canonical IPv4 address inside the private ranges.
func ValidAddress(s string) bool {
	a, err := netip.ParseAddr(s)
	return err == nil && a.String() == s && inRanges(a)
}

func inRanges(a netip.Addr) bool {
	for _, r := range ranges {
		if r.Contains(a) {
			return true
		}
	}
	return false
}

// Lookup returns the IPv4 addresses of one interface and whether it is up.
// An interface that does not exist is not up.
type Lookup func(name string) (addrs []netip.Addr, up bool)

// Resolve is the private address of the named interface, or "" when the
// interface is missing or down, or does not have exactly one address in the
// private ranges. A nil lookup reads the kernel.
func Resolve(name string, lookup Lookup) string {
	if !ValidInterface(name) {
		return ""
	}
	if lookup == nil {
		lookup = kernelLookup
	}
	addrs, up := lookup(name)
	if !up {
		return ""
	}
	found := ""
	for _, a := range addrs {
		if !inRanges(a) {
			continue
		}
		if found != "" {
			return ""
		}
		found = a.String()
	}
	return found
}
