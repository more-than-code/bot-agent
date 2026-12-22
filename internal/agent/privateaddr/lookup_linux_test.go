package privateaddr

import (
	"encoding/binary"
	"net"
	"net/netip"
	"slices"
	"syscall"
	"testing"
)

// The ioctl lookup agrees with the net package (which uses netlink) on
// every interface of the machine that runs the test.
func TestKernelLookupMatchesNet(t *testing.T) {
	ifs, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, i := range ifs {
		all, err := i.Addrs()
		if err != nil {
			t.Fatal(err)
		}
		var want []netip.Addr
		for _, a := range all {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
				want = append(want, netip.AddrFrom4([4]byte(n.IP.To4())))
			}
		}
		up := i.Flags&net.FlagUp != 0
		if !up {
			want = nil
		}
		got, gotUp := kernelLookup(i.Name)
		if gotUp != up || !slices.Equal(got, want) {
			t.Errorf("%s: got %v %v want %v %v", i.Name, got, gotUp, want, up)
		}
		seen += len(got)
	}
	if seen == 0 {
		t.Fatal("no IPv4 address on this machine, not even loopback")
	}
	if got, up := kernelLookup("no-such-if0"); up || got != nil {
		t.Fatalf("missing interface: %v %v", got, up)
	}
	if _, up := kernelLookup("a-name-over-15-bytes"); up {
		t.Fatal("long name")
	}
}

func TestAddrsOf(t *testing.T) {
	row := func(label string, family uint16, addr [4]byte) []byte {
		b := make([]byte, ifreqSize)
		copy(b[:nameSize-1], label)
		binary.NativeEndian.PutUint16(b[nameSize:], family)
		copy(b[nameSize+4:], addr[:])
		return b
	}
	rows := slices.Concat(
		row("lo", syscall.AF_INET, [4]byte{127, 0, 0, 1}),
		row("eth1", syscall.AF_INET, [4]byte{10, 0, 0, 5}),
		row("eth1:web", syscall.AF_INET, [4]byte{10, 0, 0, 6}),
		row("eth10", syscall.AF_INET, [4]byte{10, 0, 0, 7}),
		row("eth1", syscall.AF_INET6, [4]byte{10, 0, 0, 8}),
		make([]byte, ifreqSize-1),
	)
	want := []netip.Addr{netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("10.0.0.6")}
	if got := addrsOf(rows, "eth1"); !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
}
