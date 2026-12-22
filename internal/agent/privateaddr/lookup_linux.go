//go:build linux

package privateaddr

import (
	"encoding/binary"
	"net/netip"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

const (
	ifreqSize = 40 // struct ifreq on 64-bit Linux
	nameSize  = 16 // IFNAMSIZ
	maxIfreqs = 4096
)

// ifconf is struct ifconf on 64-bit Linux.
type ifconf struct {
	len int32
	_   [4]byte
	buf unsafe.Pointer
}

// kernelLookup reads the interface over ioctls on an AF_UNIX socket. The
// helper's unit has RestrictAddressFamilies=AF_UNIX, so the netlink socket
// that net.InterfaceByName opens fails there. The kernel answers
// SIOCGIFCONF and SIOCGIFFLAGS on a socket of any family.
func kernelLookup(name string) ([]netip.Addr, bool) {
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, false
	}
	defer syscall.Close(fd)
	if !isUp(fd, name) {
		return nil, false
	}
	rows, ok := interfaceRows(fd)
	if !ok {
		return nil, false
	}
	return addrsOf(rows, name), true
}

func isUp(fd int, name string) bool {
	var req [ifreqSize]byte
	if len(name) >= nameSize {
		return false
	}
	copy(req[:nameSize], name)
	if ioctl(fd, syscall.SIOCGIFFLAGS, unsafe.Pointer(&req[0])) != nil {
		return false
	}
	return binary.NativeEndian.Uint16(req[nameSize:])&syscall.IFF_UP != 0
}

// interfaceRows is the SIOCGIFCONF table: one struct ifreq per IPv4
// address. The kernel fills what fits, so a full buffer is read again larger.
func interfaceRows(fd int) ([]byte, bool) {
	for n := 64; n <= maxIfreqs; n *= 4 {
		buf := make([]byte, n*ifreqSize)
		conf := ifconf{len: int32(len(buf)), buf: unsafe.Pointer(&buf[0])}
		err := ioctl(fd, syscall.SIOCGIFCONF, unsafe.Pointer(&conf))
		runtime.KeepAlive(buf)
		if err != nil || conf.len < 0 || int(conf.len) > len(buf) {
			return nil, false
		}
		if int(conf.len) < len(buf) {
			return buf[:conf.len], true
		}
	}
	return nil, false
}

// addrsOf picks one interface's addresses. A row carries the address label,
// which is the interface name or "<name>:<suffix>" for an alias.
func addrsOf(rows []byte, name string) []netip.Addr {
	var out []netip.Addr
	for ; len(rows) >= ifreqSize; rows = rows[ifreqSize:] {
		label, _, _ := strings.Cut(string(rows[:nameSize]), "\x00")
		label, _, _ = strings.Cut(label, ":")
		// struct sockaddr_in: family, port, address.
		if label != name || binary.NativeEndian.Uint16(rows[nameSize:]) != syscall.AF_INET {
			continue
		}
		out = append(out, netip.AddrFrom4([4]byte(rows[nameSize+4:nameSize+8])))
	}
	return out
}

func ioctl(fd int, req uintptr, arg unsafe.Pointer) error {
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(arg)); errno != 0 {
		return errno
	}
	return nil
}
