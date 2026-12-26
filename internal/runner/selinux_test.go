package runner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/more-than-code/bot-agent/internal/agent/edge"
	"github.com/more-than-code/bot-agent/internal/agent/images"
)

// fakeSELinux turns SELinux on for sys and records each label as
// "<directory>/<name>", read from the open file when it is set.
func fakeSELinux(t *testing.T, sys *Sys, fail error) *[]string {
	t.Helper()
	sys.Sysfs = t.TempDir()
	dir := filepath.Join(sys.Sysfs, "fs", "selinux")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "enforce"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := &[]string{}
	sys.setLabel = func(fd int, label string) error {
		if label != "system_u:object_r:container_file_t:s0" {
			t.Errorf("label %q", label)
		}
		p, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
		if err != nil {
			t.Skip("needs /proc")
		}
		*got = append(*got, filepath.Join(filepath.Base(filepath.Dir(p)), filepath.Base(p)))
		return fail
	}
	return got
}

// The edge directory and each config are labelled, the config while it is
// still config.json.new: before Caddy can be pointed at it.
func TestEdgeLabelsForSELinux(t *testing.T) {
	e := newEdgeEnv(t, edgePolicy)
	got := fakeSELinux(t, &e.sys, nil)
	for _, cfg := range []string{edgeConfigA, edgeConfigB} {
		if out := e.call(edge.VerbApply, applyReq(cfg)); strings.Contains(string(out), "error") {
			t.Fatalf("apply %s", out)
		}
	}
	dir := filepath.Join(filepath.Base(filepath.Dir(e.dir)), "edge")
	want := []string{dir, "edge/config.json.new", dir, "edge/config.json.new"}
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("labels %v, want %v", *got, want)
	}
	// Status only reads.
	e.call(edge.VerbStatus, []byte(`{}`))
	if len(*got) != len(want) {
		t.Fatalf("status set a label: %v", *got)
	}
}

// Permissive hosts are labelled too, so turning enforcing on breaks nothing.
func TestMountedFilesLabelledForSELinux(t *testing.T) {
	for _, mode := range []string{"0", "1"} {
		e := newImgEnv(t, imagePolicy)
		e.useStore(t)
		got := fakeSELinux(t, &e.sys, nil)
		if err := os.WriteFile(filepath.Join(e.sys.Sysfs, "fs", "selinux", "enforce"), []byte(mode), 0o600); err != nil {
			t.Fatal(err)
		}
		if c := imgCode(t, e.call(images.VerbDeploy, mustJSON(t, fileDeploy("v1")))); c != "" {
			t.Fatal(c)
		}
		if want := []string{"mohiguide-web.new/app.conf"}; !reflect.DeepEqual(*got, want) {
			t.Fatalf("enforce=%s: labels %v, want %v", mode, *got, want)
		}
	}
}

// A label that cannot be set is one fixed log line per request, not a
// refusal.
func TestLabelFailureDoesNotStopDeploy(t *testing.T) {
	e := newImgEnv(t, imagePolicy)
	e.useStore(t)
	fakeSELinux(t, &e.sys, errors.New("no such label"))
	var lines []string
	e.sys.Logf = func(f string, a ...any) { lines = append(lines, fmt.Sprintf(f, a...)) }
	req := fileDeploy("v1")
	req.Spec.Files = append(req.Spec.Files, images.SpecFile{File: "b.conf", Target: "/etc/b.conf"})
	req.Files = append(req.Files, images.MountFile{Name: "b.conf", Target: "/etc/b.conf", Content: "b"})
	if c := imgCode(t, e.call(images.VerbDeploy, mustJSON(t, req))); c != "" {
		t.Fatal(c)
	}
	n := 0
	for _, l := range lines {
		if strings.Contains(l, "selinux:") {
			n++
			if want := "bot-agent-runner: selinux: could not label a mounted file: no such label"; l != want {
				t.Errorf("line %q, want %q", l, want)
			}
		}
	}
	if n != 1 {
		t.Fatalf("%d label lines in %q", n, lines)
	}
}

func TestNoLabelsWithoutSELinux(t *testing.T) {
	e := newImgEnv(t, imagePolicy)
	e.useStore(t)
	got := fakeSELinux(t, &e.sys, nil)
	e.sys.Sysfs = t.TempDir()
	if c := imgCode(t, e.call(images.VerbDeploy, mustJSON(t, fileDeploy("v1")))); c != "" {
		t.Fatal(c)
	}
	if len(*got) != 0 {
		t.Fatalf("labels %v", *got)
	}
}
