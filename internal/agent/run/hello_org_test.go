package run

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/fakeserver"
)

// helloOrgRun connects once to a server whose hello_ok carries org and
// returns the hello marker's content and the agent log (v1.32, DD cfv3).
func helloOrgRun(t *testing.T, org string) (marker string, mode os.FileMode, logs string) {
	t.Helper()
	clearAgentEnv(t)
	srv := fakeserver.Start(t)
	srv.Heartbeat = 120
	srv.Org = org
	proc, sys, passwd := fixtureProc(t, 9)
	state := t.TempDir()
	var logBuf bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, Options{
			EnvFile: writeCredEnv(t, srv, state), ProcRoot: proc, SysRoot: sys, Passwd: passwd,
			StatFS: statFS(1000, 1000), EUID: func() int { return 1000 },
			DiscoverEvery: time.Hour, Sleep: func(context.Context, time.Duration) error { return nil },
			Log: stdLog(&logBuf),
		})
	}()
	if !srv.Wait(8*time.Second, func(fr []fakeserver.Frame) bool { return countType(fr, "ping") >= 1 }) {
		stopRun(t, cancel, errCh)
		t.Fatal(frameTypes(srv.Frames()))
	}
	stopRun(t, cancel, errCh)
	path := filepath.Join(state, "last_hello")
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("marker %v %v", fi, err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b), fi.Mode().Perm(), logBuf.String()
}

func TestHelloOrgNamed(t *testing.T) {
	marker, mode, logs := helloOrgRun(t, "acme-1")
	if marker != "org=acme-1\n" || mode != 0o600 {
		t.Fatalf("marker %q mode %o", marker, mode)
	}
	if strings.Count(logs, " in org acme-1") != 1 {
		t.Fatalf("org line %q", logs)
	}
}

// A slug outside the grammar is neither logged nor written.
func TestHelloOrgInvalid(t *testing.T) {
	for _, org := range []string{"../x", "Acme", "a\x1b[2J", strings.Repeat("a", 65)} {
		marker, mode, logs := helloOrgRun(t, org)
		if marker != "" || mode != 0o600 || strings.Contains(logs, " in org ") {
			t.Fatalf("%q: marker %q mode %o logs %q", org, marker, mode, logs)
		}
	}
}

// An older server sends no org: an empty marker, no org line.
func TestHelloOrgAbsent(t *testing.T) {
	marker, _, logs := helloOrgRun(t, "")
	if marker != "" || strings.Contains(logs, " in org ") {
		t.Fatalf("marker %q logs %q", marker, logs)
	}
}
