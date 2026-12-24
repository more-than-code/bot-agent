package discover

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

// agent-protocol v1.36, docs/spec-listener-unit-by-user.md section 7: a
// listener no readable fd maps belongs to its user's one system unit.

const (
	pgCgroup      = "0::/system.slice/system-postgresql.slice/postgresql@18-main.service\n"
	sessionCgroup = "0::/user.slice/user-113.slice/session-4.scope\n"
)

type fakeSocket struct {
	port int
	uid  string
}

type fakeProc struct {
	pid          int
	uid          string
	comm, cgroup string
	// sockets are indexes into the socket list this process's fd shows. A
	// process without any has no fd directory, as for another user's.
	sockets []int
}

func scanFake(t *testing.T, sockets []fakeSocket, procs []fakeProc) Result {
	t.Helper()
	dir := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var tcp strings.Builder
	tcp.WriteString("  sl  local_address rem_address st tx_queue rx_queue tr tm->when retrnsmt uid timeout inode\n")
	for i, s := range sockets {
		fmt.Fprintf(&tcp, "%4d: 0100007F:%04X 00000000:0000 0A 00000000:00000000 00:00000000 00000000 %s 0 %d 1 0 100 0 0 10 0\n",
			i, s.port, s.uid, 1000+i)
	}
	write("net/tcp", tcp.String())
	write("passwd", "root:x:0:0::/root:/bin/sh\npostgres:x:113:120::/var/lib/postgresql:/bin/bash\n")
	for _, p := range procs {
		pid := fmt.Sprint(p.pid)
		write(pid+"/comm", p.comm+"\n")
		write(pid+"/status", fmt.Sprintf("Name:\t%s\nUid:\t%s\t%s\t%s\t%s\n", p.comm, p.uid, p.uid, p.uid, p.uid))
		write(pid+"/cgroup", p.cgroup)
		for _, i := range p.sockets {
			if err := os.MkdirAll(filepath.Join(dir, pid, "fd"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(fmt.Sprintf("socket:[%d]", 1000+i), filepath.Join(dir, pid, "fd", fmt.Sprint(3+i))); err != nil {
				t.Fatal(err)
			}
		}
	}
	res, err := Scan(dir, filepath.Join(dir, "passwd"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := protocol.Marshal(protocol.Services{V: protocol.Version, Type: "services", Services: res.Services})
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.ValidateAgent(raw); err != nil {
		t.Fatal(err)
	}
	return res
}

// wantUnmapped checks that the ports, and nothing else, are port-<n> rows.
func wantUnmapped(t *testing.T, res Result, ports ...int) {
	t.Helper()
	if res.Unmapped != len(ports) || len(res.Services) != len(ports) {
		t.Fatalf("unmapped %d, services %+v", res.Unmapped, res.Services)
	}
	for _, p := range ports {
		row := mustSvc(t, res, fmt.Sprintf("port-%d", p))
		if row.Kind != "process" || row.PID != nil || row.ProcessName != nil || row.SystemdUnit != nil || !slices.Equal(row.Ports, []int{p}) {
			t.Fatalf("port-%d %+v", p, row)
		}
	}
}

func wantPostgres(t *testing.T, res Result, ports ...int) {
	t.Helper()
	if res.Unmapped != 0 || len(res.Services) != 1 {
		t.Fatalf("unmapped %d, services %+v", res.Unmapped, res.Services)
	}
	row := mustSvc(t, res, "postgresql-18-main")
	if row.Kind != "systemd" || str(row.SystemdUnit) != "postgresql@18-main.service" || str(row.SystemdScope) != "system" {
		t.Fatalf("unit %+v", row)
	}
	if pint(row.PID) != 700 || str(row.ProcessName) != "postgres" || str(row.User) != "postgres" || !slices.Equal(row.Ports, ports) {
		t.Fatalf("identity %+v", row)
	}
}

// The lowest pid is not the first directory entry: "1200" sorts before "700".
func postgresProcs() []fakeProc {
	return []fakeProc{
		{pid: 700, uid: "113", comm: "postgres", cgroup: pgCgroup},
		{pid: 1200, uid: "113", comm: "pg-writer", cgroup: pgCgroup},
		{pid: 1201, uid: "113", comm: "pg-walwriter", cgroup: pgCgroup},
	}
}

func TestByUserOneUnit(t *testing.T) {
	res := scanFake(t, []fakeSocket{{5432, "113"}}, postgresProcs())
	wantPostgres(t, res, 5432)
	if got := res.ServiceFor(1201, pgCgroup); got != "postgresql-18-main" {
		t.Fatalf("ServiceFor %q", got)
	}
}

func TestByUserSeveralPortsOneRow(t *testing.T) {
	wantPostgres(t, scanFake(t, []fakeSocket{{9187, "113"}, {5432, "113"}}, postgresProcs()), 5432, 9187)
}

func TestByUserTwoUnits(t *testing.T) {
	procs := append(postgresProcs(), fakeProc{pid: 800, uid: "113", comm: "postgres", cgroup: "0::/system.slice/system-postgresql.slice/postgresql@17-old.service\n"})
	wantUnmapped(t, scanFake(t, []fakeSocket{{5432, "113"}, {5433, "113"}}, procs), 5432, 5433)
}

func TestByUserIgnoresSession(t *testing.T) {
	procs := append(postgresProcs(), fakeProc{pid: 650, uid: "113", comm: "psql", cgroup: sessionCgroup})
	wantPostgres(t, scanFake(t, []fakeSocket{{5432, "113"}}, procs), 5432)
}

func TestByUserOutsideSystemUnits(t *testing.T) {
	for name, cgroup := range map[string]string{
		"user unit":                  "0::/user.slice/user-113.slice/user@113.service/app.slice/db.service\n",
		"container":                  "0::/system.slice/docker-0123abcd.scope\n",
		"systemd inside a container": "0::/system.slice/docker-0123abcd.scope/system.slice/postgresql.service\n",
		"session":                    sessionCgroup,
	} {
		t.Run(name, func(t *testing.T) {
			res := scanFake(t, []fakeSocket{{5432, "113"}}, []fakeProc{{pid: 700, uid: "113", comm: "postgres", cgroup: cgroup}})
			wantUnmapped(t, res, 5432)
		})
	}
}

func TestByUserNeverRoot(t *testing.T) {
	procs := []fakeProc{{pid: 700, uid: "0", comm: "sshd", cgroup: "0::/system.slice/ssh.service\n"}}
	wantUnmapped(t, scanFake(t, []fakeSocket{{22, "0"}}, procs), 22)
}

func TestByUserNoSocketUID(t *testing.T) {
	wantUnmapped(t, scanFake(t, []fakeSocket{{5432, "?"}}, postgresProcs()), 5432)
}

func TestByUserKeepsMapped(t *testing.T) {
	// 5432 is mapped by fd to a unit and 9187 is not; 3000 is mapped by fd to
	// a session process of the same user and must not move to the unit.
	procs := postgresProcs()
	procs[0].sockets = []int{0}
	procs = append(procs, fakeProc{pid: 650, uid: "113", comm: "devserver", cgroup: sessionCgroup, sockets: []int{2}})
	res := scanFake(t, []fakeSocket{{5432, "113"}, {9187, "113"}, {3000, "113"}}, procs)
	if res.Unmapped != 0 || len(res.Services) != 2 {
		t.Fatalf("unmapped %d, services %+v", res.Unmapped, res.Services)
	}
	if row := mustSvc(t, res, "postgresql-18-main"); pint(row.PID) != 700 || !slices.Equal(row.Ports, []int{5432, 9187}) {
		t.Fatalf("unit %+v", row)
	}
	if row := mustSvc(t, res, "devserver"); row.Kind != "process" || pint(row.PID) != 650 || !slices.Equal(row.Ports, []int{3000}) {
		t.Fatalf("devserver %+v", row)
	}
}

// A Deploybot program's unit is reported with the helper's exact ports, which
// replace the scan's row. Another port of the same user must not vanish with it.
func TestByUserLeavesDeploybotUnits(t *testing.T) {
	const unit = "deploybot-acme-web.service"
	procs := []fakeProc{{pid: 700, uid: "113", comm: "web", cgroup: "0::/system.slice/" + unit + "\n"}}
	res := scanFake(t, []fakeSocket{{8080, "113"}, {3000, "113"}}, procs)
	wantUnmapped(t, res, 3000, 8080)
	res = ApplyOwned(res, []Owned{{Unit: unit, Project: "acme", Entry: "web", Ports: []int{8080}}})
	if row := mustSvc(t, res, "web"); !slices.Equal(row.Ports, []int{8080}) {
		t.Fatalf("web %+v", row)
	}
	if row := mustSvc(t, res, "port-3000"); res.Unmapped != 1 || !slices.Equal(row.Ports, []int{3000}) {
		t.Fatalf("unmapped %d, port-3000 %+v", res.Unmapped, row)
	}
}
