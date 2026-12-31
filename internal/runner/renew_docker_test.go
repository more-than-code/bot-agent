//go:build dockertest

package runner

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/images"
)

// TestRenewOnDocker renews a container on this machine's Docker and looks at
// the disk. No gate runs it, because it needs root, a Docker daemon and an
// image. Run it by hand before a change to renew.go:
//
//	docker pull postgres:18-alpine
//	go test -count=1 -tags dockertest -run OnDocker ./internal/runner
//
// DOCKERTEST_IMAGE names another image; it must declare a VOLUME. The test
// removes only what it made.
func TestRenewOnDocker(t *testing.T) {
	image := os.Getenv("DOCKERTEST_IMAGE")
	if image == "" {
		image = "postgres:18-alpine"
	}
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v\n%s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	pinned := docker("image", "inspect", "-f", "{{index .RepoDigests 0}}", image)
	pinned = "docker.io/library/" + pinned[strings.LastIndex(pinned, "/")+1:]
	dir := t.TempDir()
	mid, pol := filepath.Join(dir, "machine-id"), filepath.Join(dir, "runner.toml")
	for path, text := range map[string]string{
		mid: "renew-test\n",
		pol: "enabled = true\nimages = [\"docker.io/library/*\"]\nprojects = [\"renewtest\"]\nmax_containers = 1\n",
	} {
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sys := Sys{Root: filepath.Join(dir, "root"), Policy: pol, MachineID: mid, Logf: t.Logf,
		UID: func(os.FileInfo) (uint32, bool) { return 0, true }}
	host, _ := images.HostID("renew-test\n")
	eng := newEngine(dockerSock(sys), t.Logf)
	ctx := context.Background()
	remove := func() {
		for _, n := range []string{"renewtest-web", "renewtest-web-old"} {
			_ = exec.Command("docker", "rm", "-fv", n).Run()
		}
		for _, args := range [][]string{{"network", "rm", "deploybot-renewtest", "deploybot-shared-renewtest"}, {"volume", "rm", "renewtest-data"}} {
			_ = exec.Command("docker", args...).Run()
		}
	}
	remove()
	t.Cleanup(remove)
	for _, n := range []string{"deploybot-renewtest", "deploybot-shared-renewtest"} {
		docker("network", "create", n)
	}

	ref, digest, _ := strings.Cut(pinned, "@")
	mem := 256
	spec := images.ImageSpec{
		Kind: "service", Image: ref + ":latest", Restart: "unless-stopped", MemoryMB: &mem,
		Entrypoint:  []string{"/bin/sh", "-c"},
		Command:     []string{"trap 'exit 0' TERM; echo run $(date +%s) $PASSWORD; sleep 1; for i in $(seq 50); do echo $i; done; sleep 1000 & wait"},
		Ports:       []images.Port{{Host: 18080, Container: 80}},
		Volumes:     []images.Volume{{Name: "data", Target: "/data"}},
		Networks:    []string{"renewtest"},
		Healthcheck: &images.Healthcheck{Test: []string{"true"}, IntervalSec: 5, TimeoutSec: 2, Retries: 1, StartPeriodSec: 1},
	}
	body, code := buildCreate("renewtest", "web", digest, hashC, "", host, spec, map[string]string{"PASSWORD": secret}, nil, []string{"docker.io/library/*"}, false, "", "", "private")
	if code != "" {
		t.Fatal(code)
	}
	id, err := eng.Create(ctx, "renewtest-web", body)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	type facts struct {
		Config, HostConfig, Networks map[string]any
		Mounts                       []map[string]any
	}
	inspect := func(id string) facts {
		t.Helper()
		var raw []struct {
			Config, HostConfig map[string]any
			Mounts             []map[string]any
			NetworkSettings    struct{ Networks map[string]map[string]any }
		}
		if err := json.Unmarshal([]byte(docker("inspect", id)), &raw); err != nil {
			t.Fatal(err)
		}
		f := facts{Config: raw[0].Config, HostConfig: raw[0].HostConfig, Networks: map[string]any{}}
		delete(f.Config, "Hostname") // the container's own short id
		delete(f.Config["Labels"].(map[string]any), images.LabelRenewOf)
		// The same volumes, whether Docker or the helper named them.
		delete(f.HostConfig, "Mounts")
		byTarget := map[string]map[string]any{}
		for _, m := range raw[0].Mounts {
			byTarget[m["Destination"].(string)] = map[string]any{"Name": m["Name"], "RW": m["RW"], "Type": m["Type"], "Source": m["Source"]}
		}
		f.Mounts = []map[string]any{byTarget["/data"], byTarget["/var/lib/postgresql"]}
		if len(byTarget) != 2 {
			t.Fatalf("mounts %v", byTarget)
		}
		for name, n := range raw[0].NetworkSettings.Networks {
			f.Networks[name] = n["Aliases"]
		}
		return f
	}
	before := inspect(id)
	docker("exec", "renewtest-web", "sh", "-c", "echo kept > /data/f; echo kept > /var/lib/postgresql/f")
	time.Sleep(2 * time.Second)

	web := []byte(`{"project":"renewtest","entry":"web"}`)
	call := func(verb string) []byte { return Handle(ctx, verb, web, sys) }
	age := func() images.LogAge {
		t.Helper()
		var a images.LogAge
		raw := call(images.VerbLogAge)
		if images.Decode(raw, &a) != nil || a.Current == nil || a.Current.OldestLine == nil {
			t.Fatalf("%s", raw)
		}
		return a
	}
	line := *age().Current.OldestLine
	// The last 50 lines came a second after the first one.
	if saved := *age().Current.SavedLine; saved <= line {
		t.Fatalf("saved line %s, oldest %s", saved, line)
	}
	oldLog := docker("inspect", "-f", "{{.LogPath}}", id)
	if b, err := os.ReadFile(oldLog); err != nil || !strings.Contains(string(b), secret) {
		t.Fatalf("no old line on disk: %v", err)
	}

	// Undo: the original runs again with its log.
	if raw := call(images.VerbRenew); imgCode(t, raw) != "" {
		t.Fatalf("%s", raw)
	}
	if raw := call(images.VerbRenewUndo); imgCode(t, raw) != "" {
		t.Fatalf("%s", raw)
	}
	if got := *age().Current.OldestLine; got != line {
		t.Fatalf("oldest line %s, want %s", got, line)
	}

	// Renew: everything equal, the old log gone from the disk.
	if raw := call(images.VerbRenew); imgCode(t, raw) != "" {
		t.Fatalf("%s", raw)
	}
	time.Sleep(time.Second)
	if a := age(); !a.Unsettled || *a.Current.OldestLine <= line {
		t.Fatalf("%+v", a)
	}
	if raw := call(images.VerbDropKept); imgCode(t, raw) != "" {
		t.Fatalf("%s", raw)
	}
	after := inspect("renewtest-web")
	if !reflect.DeepEqual(before, after) {
		b, _ := json.MarshalIndent(before, "", " ")
		a, _ := json.MarshalIndent(after, "", " ")
		t.Fatalf("settings differ\nbefore %s\nafter %s", b, a)
	}
	for _, f := range []string{"/data/f", "/var/lib/postgresql/f"} {
		if got := docker("exec", "renewtest-web", "cat", f); got != "kept" {
			t.Fatalf("%s: %q", f, got)
		}
	}
	if _, err := os.Stat(oldLog); !os.IsNotExist(err) {
		t.Fatalf("the old log is still on disk: %v", err)
	}
}
