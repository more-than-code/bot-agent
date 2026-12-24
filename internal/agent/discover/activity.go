package discover

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

// maxActivity caps listener_activity (agent-protocol v1.37).
const maxActivity = 500

// PublishedPorts are the host ports container_list says Docker publishes.
func PublishedPorts(items []images.ContainerInfo) map[int]bool {
	out := map[int]bool{}
	for _, it := range items {
		for _, p := range it.Ports {
			out[p.HostPort] = true
		}
	}
	return out
}

// Activity says, for each listening port res reports, whether an established
// connection to it is open now and where the other end is (agent-protocol
// v1.37). It never returns an address, a remote port or a count.
//
// published is container_list's ports; listed is false when there was no
// whole list. Docker forwards a published port's traffic in the kernel, so its
// listener on the host says nothing about it and the port is not measured.
func Activity(procRoot string, res Result, published map[int]bool, listed bool) ([]protocol.ListenerActivity, error) {
	ports := map[int]*portLook{}
	rootRow := map[int]bool{}
	for _, s := range res.Services {
		for _, p := range s.Ports {
			ports[p] = &portLook{}
			rootRow[p] = s.Kind == "process" && s.PID == nil && res.rootPorts[p]
		}
	}
	if len(ports) == 0 {
		return nil, nil
	}
	for _, name := range []string{"tcp", "tcp6"} {
		f, err := os.Open(filepath.Join(procRoot, "net", name))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		err = readLooks(f, ports)
		f.Close()
		if err != nil {
			return nil, err
		}
	}
	doubt := false
	if !listed {
		var proxied map[int]bool
		proxied, doubt = proxyPorts(procRoot)
		for p := range published {
			proxied[p] = true
		}
		published = proxied
	}
	out := make([]protocol.ListenerActivity, 0, len(ports))
	for port, look := range ports {
		row := protocol.ListenerActivity{Port: port, Measured: !published[port] && !(doubt && rootRow[port])}
		switch {
		case look.wide:
			row.ListensOn = "all"
		case look.loopback:
			row.ListensOn = "loopback"
		case row.Measured:
			// Not a listener discovery reads, such as one on a single address.
			continue
		}
		if row.Measured {
			row.Local, row.Private, row.Public = &look.local, &look.private, &look.public
		} else {
			row.Reason = protocol.ReasonContainerNetwork
		}
		out = append(out, row)
	}
	slices.SortFunc(out, func(a, b protocol.ListenerActivity) int { return a.Port - b.Port })
	return out[:min(len(out), maxActivity)], nil
}

// portLook is what one pass over the socket tables saw of a port.
type portLook struct {
	loopback, wide         bool
	local, private, public bool
}

// readLooks reads one /proc/net/tcp or tcp6 table as a stream and notes the
// listeners and established connections of ports. A line it cannot read is
// skipped.
func readLooks(r io.Reader, ports map[int]*portLook) error {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := bytes.Fields(sc.Bytes())
		if len(f) < 10 {
			continue
		}
		state := string(f[3])
		if state != "01" && state != "0A" {
			continue
		}
		hexIP, hexPort, ok := strings.Cut(string(f[1]), ":")
		if !ok {
			continue
		}
		port, err := strconv.ParseUint(hexPort, 16, 16)
		if err != nil {
			continue
		}
		look := ports[int(port)]
		if look == nil {
			continue
		}
		local, err := parseProcIP(hexIP)
		if err != nil {
			continue
		}
		if state == "0A" {
			if wanted(local) {
				look.loopback = look.loopback || local.IsLoopback()
				look.wide = look.wide || !local.IsLoopback()
			}
			continue
		}
		hexIP, _, _ = strings.Cut(string(f[2]), ":")
		remote, err := parseProcIP(hexIP)
		if err != nil {
			continue
		}
		look.note(local, remote)
	}
	return sc.Err()
}

// privateNets are the private ranges of the v1.37 class "private".
var privateNets = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
}

func (l *portLook) note(local, remote net.IP) {
	if remote.IsLoopback() || remote.Equal(local) {
		l.local = true
		return
	}
	addr, _ := netip.AddrFromSlice(remote)
	addr = addr.Unmap()
	if slices.ContainsFunc(privateNets, func(p netip.Prefix) bool { return p.Contains(addr) }) {
		l.private = true
		return
	}
	l.public = true
}

// proxyPorts finds published ports without container_list: from the command
// lines of Docker's userland proxies. doubt is true when that may miss one: a
// proxy it cannot read, Docker running with no proxy (it may be turned off,
// and dockerd then holds the listeners itself), or other users' processes
// hidden from the agent.
func proxyPorts(procRoot string) (ports map[int]bool, doubt bool) {
	ports = map[int]bool{}
	if readComm(procRoot, 1) == "" {
		return ports, true
	}
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return ports, true
	}
	docker, proxies := false, false
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		switch readComm(procRoot, pid) {
		case "dockerd":
			docker = true
		case "docker-proxy":
			proxies = true
			port, tcp, ok := proxyPort(readFile(filepath.Join(procRoot, e.Name(), "cmdline")))
			if !ok {
				doubt = true
			} else if tcp {
				ports[port] = true
			}
		}
	}
	return ports, doubt || (docker && !proxies)
}

// proxyPort reads -proto and -host-port from a docker-proxy command line.
func proxyPort(cmdline string) (port int, tcp, ok bool) {
	args := strings.Split(cmdline, "\x00")
	proto := ""
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "-proto":
			proto = args[i+1]
		case "-host-port":
			port, _ = strconv.Atoi(args[i+1])
		}
	}
	return port, proto == "tcp", proto != "" && port >= 1 && port <= 65535
}
