package discover

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

const (
	any4 = "00000000"
	lo4  = "0100007F"
	any6 = "00000000000000000000000000000000"
	// host4 is 192.168.1.10, the host's own address.
	host4 = "0A01A8C0"
	// v4in6 is the ::ffff: prefix of an IPv4-mapped address.
	v4in6 = "0000000000000000FFFF0000"
)

func tcpRow(local string, port int, remote string, remotePort int, state, uid string) string {
	return fmt.Sprintf("   0: %s:%04X %s:%04X %s 00000000:00000000 00:00000000 00000000 %s 0 0 1 0 100 0 0 10 0\n",
		local, port, remote, remotePort, state, uid)
}

func listen(addr string, port int, uid string) string {
	return tcpRow(addr, port, any4, 0, "0A", uid)
}

func open(local string, port int, remote string) string {
	return tcpRow(local, port, remote, 51234, "01", "0")
}

// activityOf scans a fake /proc and returns the encoded activity, one
// "port listens_on local/private/public" or "port listens_on reason" each.
// procs maps "<pid>/<file>" to its content; pid 1 is always there.
func activityOf(t *testing.T, tcp, tcp6 string, procs map[string]string, items []images.ContainerInfo, listed bool) ([]string, []byte) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{"net/tcp": "  sl  local_address\n" + tcp, "net/tcp6": "  sl  local_address\n" + tcp6, "1/comm": "systemd\n", "passwd": ""}
	for name, body := range procs {
		files[name] = body
	}
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	res, err := Scan(dir, filepath.Join(dir, "passwd"))
	if err != nil {
		t.Fatal(err)
	}
	res = ApplyContainers(res, items, "", nil)
	list, err := Activity(dir, res, PublishedPorts(items), listed)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := protocol.Marshal(protocol.Services{V: protocol.Version, Type: "services", Services: res.Services, ListenerActivity: list})
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.ValidateAgent(raw); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	var out []string
	for _, a := range list {
		if !a.Measured {
			out = append(out, fmt.Sprintf("%d %s %s", a.Port, a.ListensOn, a.Reason))
			continue
		}
		out = append(out, fmt.Sprintf("%d %s %v/%v/%v", a.Port, a.ListensOn, *a.Local, *a.Private, *a.Public))
	}
	return out, raw
}

func wantRows(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "; ") != strings.Join(want, "; ") {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestActivityClasses(t *testing.T) {
	for _, tc := range []struct {
		name, row string
		v6        bool
		want      string
	}{
		{"none", "", false, "false/false/false"},
		{"loopback", open(lo4, 5432, lo4), false, "true/false/false"},
		{"the host's own address", open(host4, 5432, host4), false, "true/false/false"},
		{"10/8", open(host4, 5432, "0500000A"), false, "false/true/false"},
		{"172.16/12", open(host4, 5432, "020011AC"), false, "false/true/false"},
		{"172.32 is public", open(host4, 5432, "020020AC"), false, "false/false/true"},
		{"192.168/16", open(host4, 5432, "0B01A8C0"), false, "false/true/false"},
		{"100.64/10", open(host4, 5432, "01004064"), false, "false/true/false"},
		{"169.254/16", open(host4, 5432, "0100FEA9"), false, "false/true/false"},
		{"internet", open(host4, 5432, "08080808"), false, "false/false/true"},
		{"mapped internet", open(v4in6+host4, 5432, v4in6+"08080808"), true, "false/false/true"},
		{"mapped 10/8", open(v4in6+host4, 5432, v4in6+"0500000A"), true, "false/true/false"},
		{"mapped loopback", open(v4in6+lo4, 5432, v4in6+lo4), true, "true/false/false"},
		{"::1", open("00000000000000000000000001000000", 5432, "00000000000000000000000001000000"), true, "true/false/false"},
		{"fe80::/10", open("000080FE000000000000000001000000", 5432, "000080FE000000000000000002000000"), true, "false/true/false"},
		{"fd00::/8", open("000000FD000000000000000001000000", 5432, "000000FD000000000000000002000000"), true, "false/true/false"},
		{"2001:db8::", open("B80D0120000000000000000001000000", 5432, "B80D0120000000000000000002000000"), true, "false/false/true"},
		{"another port", open(host4, 5433, "08080808"), false, "false/false/false"},
		{"time wait", tcpRow(host4, 5432, "08080808", 51234, "06", "0"), false, "false/false/false"},
		{"malformed", "x y z\n  0: zz:1538 08080808:C822 01 a b c 0 0 0\n  0: 0A01A8C0:1538 zz:C822 01 a b c 0 0 0\n", false, "false/false/false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tcp, tcp6 := listen(any4, 5432, "113"), ""
			if tc.v6 {
				tcp6 = tc.row
			} else {
				tcp += tc.row
			}
			got, _ := activityOf(t, tcp, tcp6, nil, nil, false)
			wantRows(t, got, "5432 all "+tc.want)
		})
	}
}

func TestActivityListensOn(t *testing.T) {
	got, _ := activityOf(t,
		listen(lo4, 80, "5")+listen(lo4, 443, "5")+listen(any4, 22, "5"),
		listen(any6, 443, "5")+listen(any6, 9000, "5"), nil, nil, false)
	wantRows(t, got, "22 all false/false/false", "80 loopback false/false/false",
		"443 all false/false/false", "9000 all false/false/false")
}

// TestActivityPublishedPorts covers how a published container port is found
// (spec section 1): the list first, then docker-proxy, then any doubt.
func TestActivityPublishedPorts(t *testing.T) {
	tcp := listen(any4, 22, "0") + listen(any4, 5432, "113") + listen(any4, 8080, "0") + open(lo4, 8080, lo4)
	items := []images.ContainerInfo{{ID: "c1", Name: "web", State: "running", Ports: []images.PublishedPort{{HostIP: "0.0.0.0", HostPort: 8080, ContainerPort: 80}}}}
	proxy := func(proto, port string) string {
		return "/usr/bin/docker-proxy\x00-proto\x00" + proto + "\x00-host-ip\x000.0.0.0\x00-host-port\x00" + port + "\x00-container-ip\x00172.17.0.2\x00-container-port\x0080\x00"
	}
	const (
		pg     = "5432 all false/false/false"
		ssh    = "22 all false/false/false"
		sshNo  = "22 all container_network"
		web    = "8080 all true/false/false"
		webNo  = "8080 all container_network"
		dComm  = "50/comm"
		pComm  = "60/comm"
		pCmd   = "60/cmdline"
		docker = "dockerd\n"
		dproxy = "docker-proxy\n"
	)
	for _, tc := range []struct {
		name   string
		procs  map[string]string
		items  []images.ContainerInfo
		listed bool
		want   []string
	}{
		{"no docker", nil, nil, false, []string{ssh, pg, web}},
		{"list, no proxy", map[string]string{dComm: docker}, items, true, []string{ssh, pg, webNo}},
		{"empty whole list", map[string]string{dComm: docker}, nil, true, []string{ssh, pg, web}},
		{"cut list", map[string]string{dComm: docker}, items, false, []string{sshNo, pg, webNo}},
		{"proxy", map[string]string{dComm: docker, pComm: dproxy, pCmd: proxy("tcp", "8080")}, nil, false, []string{ssh, pg, webNo}},
		{"udp proxy", map[string]string{dComm: docker, pComm: dproxy, pCmd: proxy("udp", "5432")}, nil, false, []string{ssh, pg, web}},
		{"unreadable proxy", map[string]string{dComm: docker, pComm: dproxy}, nil, false, []string{sshNo, pg, webNo}},
		{"proxy with no port", map[string]string{pComm: dproxy, pCmd: proxy("tcp", "x")}, nil, false, []string{sshNo, pg, webNo}},
		{"dockerd, no proxy", map[string]string{dComm: docker}, nil, false, []string{sshNo, pg, webNo}},
		{"hidden processes", map[string]string{"1/comm": ""}, nil, false, []string{sshNo, pg, webNo}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := activityOf(t, tcp, "", tc.procs, tc.items, tc.listed)
			wantRows(t, got, tc.want...)
		})
	}
	t.Run("published with no listener", func(t *testing.T) {
		got, _ := activityOf(t, listen(any4, 22, "0"), "", nil, items, true)
		wantRows(t, got, ssh, "8080  container_network")
	})
}

func TestActivityLeavesNoAddress(t *testing.T) {
	_, raw := activityOf(t, listen(any4, 5432, "113")+open(host4, 5432, "08080808")+open(host4, 5432, "0500000A"), "", nil, nil, false)
	want := `"listener_activity":[{"port":5432,"listens_on":"all","measured":true,"local":false,"private":true,"public":true}]}`
	if !strings.HasSuffix(string(raw), want) {
		t.Fatalf("%s", raw)
	}
	for _, s := range []string{"8.8.8.8", "08080808", "10.0.0.5", "0500000A", "192.168.1.10", "51234", "C822"} {
		if strings.Contains(string(raw), s) {
			t.Fatalf("%q left the host: %s", s, raw)
		}
	}
}

func TestActivityCap(t *testing.T) {
	res := Result{}
	var tcp strings.Builder
	for p := 1; p <= maxActivity+1; p++ {
		res.Services = append(res.Services, protocol.Discovered{Name: fmt.Sprintf("port-%d", p), Kind: "process", Ports: []int{p}})
		tcp.WriteString(listen(any4, p, "5"))
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "net"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "net/tcp"), []byte(tcp.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Activity(dir, res, nil, true)
	if err != nil || len(got) != maxActivity || got[0].Port != 1 || got[maxActivity-1].Port != maxActivity {
		t.Fatalf("%d %v", len(got), err)
	}
}

func BenchmarkReadLooks50000(b *testing.B) {
	var tcp strings.Builder
	tcp.WriteString(listen(any4, 443, "0"))
	for i := range 50000 {
		tcp.WriteString(tcpRow(host4, 443, fmt.Sprintf("%08X", i), 1024+i%60000, "01", "0"))
	}
	table := tcp.String()
	b.SetBytes(int64(len(table)))
	b.ResetTimer()
	for range b.N {
		if err := readLooks(strings.NewReader(table), map[int]*portLook{443: {}}); err != nil {
			b.Fatal(err)
		}
	}
}
