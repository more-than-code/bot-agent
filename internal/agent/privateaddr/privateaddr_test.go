package privateaddr

import (
	"net/netip"
	"testing"
)

func TestValidInterface(t *testing.T) {
	for _, ok := range []string{"tailscale0", "wt0", "eth1", "ens18.100", "nb-net_1", "abcdefghijklmno", "bridge0", "brx"} {
		if !ValidInterface(ok) {
			t.Errorf("refused %q", ok)
		}
	}
	for _, bad := range []string{"", "lo", "docker0", "docker_gwbridge", "br-0123456789ab", "veth12ab", "abcdefghijklmnop", "-x", ".x", "eth0:1", "eth0/x", "a b", "eth0\n", "é0"} {
		if ValidInterface(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestValidAddress(t *testing.T) {
	for _, ok := range []string{"10.0.0.1", "172.16.0.1", "172.31.255.254", "192.168.1.2", "100.64.0.1", "100.127.255.254"} {
		if !ValidAddress(ok) {
			t.Errorf("refused %q", ok)
		}
	}
	for _, bad := range []string{"", "0.0.0.0", "127.0.0.1", "8.8.8.8", "172.32.0.1", "100.63.0.1", "100.128.0.1", "10.0.0.01", "10.0.0", "fd00::1", "::ffff:10.0.0.1", "10.0.0.1/8"} {
		if ValidAddress(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestResolve(t *testing.T) {
	addrs := func(ss ...string) []netip.Addr {
		var out []netip.Addr
		for _, s := range ss {
			out = append(out, netip.MustParseAddr(s))
		}
		return out
	}
	cases := []struct {
		name  string
		iface string
		addrs []netip.Addr
		up    bool
		want  string
	}{
		{"one in range", "tailscale0", addrs("100.101.102.103"), true, "100.101.102.103"},
		{"others ignored", "eth1", addrs("203.0.113.5", "10.0.0.5", "169.254.1.1"), true, "10.0.0.5"},
		{"none", "eth1", nil, true, ""},
		{"out of range", "eth0", addrs("203.0.113.5"), true, ""},
		{"two in range", "eth1", addrs("10.0.0.5", "192.168.1.5"), true, ""},
		{"down", "tailscale0", addrs("100.101.102.103"), false, ""},
		{"refused name", "docker0", addrs("172.17.0.1"), true, ""},
		{"no name", "", addrs("10.0.0.5"), true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Resolve(tc.iface, func(name string) ([]netip.Addr, bool) {
				if name != tc.iface {
					t.Fatalf("looked up %q", name)
				}
				return tc.addrs, tc.up
			})
			if got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}
