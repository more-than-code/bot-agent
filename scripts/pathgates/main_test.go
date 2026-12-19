package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const module = "github.com/more-than-code/bot-agent"

func repoRoot(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatalf("git rev-parse: %v", err)
	}
	return strings.TrimSpace(string(out))
}

func loadRepoMap(t *testing.T) (Map, string) {
	t.Helper()
	root := repoRoot(t)
	m, err := LoadMap(filepath.Join(root, MapFile))
	if err != nil {
		t.Fatal(err)
	}
	return m, root
}

func trackedFiles(t *testing.T, root string) []string {
	t.Helper()
	cmd := exec.Command("git", "ls-files")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	files := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(files) < 100 {
		t.Fatalf("git ls-files listed %d files; want the whole repository", len(files))
	}
	return files
}

// Every tracked file belongs to a group, so a new folder must be placed in
// the map (a file in no group would run every check).
func TestEveryTrackedFileInAGroup(t *testing.T) {
	m, root := loadRepoMap(t)
	for _, f := range trackedFiles(t, root) {
		if len(m.GroupsOf(f)) == 0 {
			t.Errorf("%s is in no group of %s: add it to the group whose checks read it, or to all", f, MapFile)
		}
	}
}

// A glob that matches no tracked file has gone stale.
func TestEveryGlobMatchesATrackedFile(t *testing.T) {
	m, root := loadRepoMap(t)
	files := trackedFiles(t, root)
	for _, g := range m.Groups {
		for _, glob := range slices.Concat(g.Paths, g.Except) {
			if !slices.ContainsFunc(files, func(f string) bool { return Match(glob, f) }) {
				t.Errorf("group %s: %q matches no tracked file", g.Name, glob)
			}
		}
	}
}

// goListFiles returns, relative to root, the Go and embedded files of this
// module's packages that the go list arguments name.
func goListFiles(t *testing.T, root string, args ...string) []string {
	t.Helper()
	cmd := exec.Command("go", append([]string{"list", "-json"}, args...)...)
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list %v: %v", args, err)
	}
	dec := json.NewDecoder(strings.NewReader(string(out)))
	var files []string
	for {
		var p struct {
			Dir, ImportPath                                string
			Module                                         *struct{ Path string }
			GoFiles, TestGoFiles, XTestGoFiles, EmbedFiles []string
		}
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if p.Module == nil || p.Module.Path != module || strings.HasSuffix(p.ImportPath, ".test") {
			continue
		}
		rel, err := filepath.Rel(root, p.Dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range slices.Concat(p.GoFiles, p.TestGoFiles, p.XTestGoFiles, p.EmbedFiles) {
			files = append(files, filepath.ToSlash(filepath.Join(rel, f)))
		}
	}
	if len(files) == 0 {
		t.Fatalf("go list %v found no files", args)
	}
	return files
}

// The cross builds are the gate for the root helper: no file the helper
// binary is built from may sit in a group that skips cross.
func TestHelperFilesRunCross(t *testing.T) {
	m, root := loadRepoMap(t)
	for _, f := range goListFiles(t, root, "-deps", "-test", "./cmd/bot-agent-runner/") {
		if !slices.Contains(m.Decide([]string{f}), "cross") {
			t.Errorf("%s is built into bot-agent-runner but its group skips cross: move its package to helper", f)
		}
	}
}

func TestDecide(t *testing.T) {
	m, _ := loadRepoMap(t)
	all := []string{"go", "race", "cross"}
	cases := []struct {
		name  string
		files []string
		want  []string
	}{
		{"empty diff", nil, all},
		{"docs only", []string{"docs/install.md", "AGENTS.md", "release-notes/v0.2.24.md", ".agents/skills/bot-agent-root-helper/SKILL.md"}, nil},
		{"agent only", []string{"internal/agent/run/run.go", "cmd/bot-agent/main.go"}, []string{"go", "race"}},
		{"helper", []string{"internal/runner/imageverb.go"}, all},
		{"helper-imported agent package", []string{"internal/agent/policy/policy.go"}, all},
		{"agent and docs", []string{"internal/agent/tasks/tasks.go", "docs/design.md"}, []string{"go", "race"}},
		{"legacy", []string{"services/caddy.json", "telegraf/pi4.conf"}, []string{"go", "race"}},
		{"packaging", []string{"packaging/install.sh"}, all},
		{"license", []string{"LICENSE"}, all},
		{"workflow", []string{".github/workflows/release.yml"}, all},
		{"the map", []string{MapFile}, all},
		{"no group", []string{"newdir/file.txt"}, all},
		{"no group with docs", []string{"README.md", "newdir/file.txt"}, all},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := m.Decide(c.files); !slices.Equal(got, c.want) {
				t.Errorf("Decide(%v) = %v, want %v", c.files, got, c.want)
			}
		})
	}
}

func TestMatch(t *testing.T) {
	cases := []struct {
		glob, path string
		want       bool
	}{
		{"*.md", "README.md", true},
		{"*.md", "docs/a.md", false},
		{"docs/**", "docs/a.md", true},
		{"docs/**", "docs/images/a.png", true},
		{"docs/**", "docsx/a.md", false},
		{"**/*.md", "AGENTS.md", true},
		{"**/*.md", "release-notes/v0.2.24.md", true},
		{"cmd/*.go", "cmd/bot-agent/main.go", false},
	}
	for _, c := range cases {
		if got := Match(c.glob, c.path); got != c.want {
			t.Errorf("Match(%q, %q) = %v, want %v", c.glob, c.path, got, c.want)
		}
	}
}

func TestLoadMapRefusesUnknownCheck(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "m.json")
	if err := os.WriteFile(file, []byte(`{"checks":["go"],"groups":[{"name":"x","paths":["a"],"skip":["lint"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMap(file); err == nil {
		t.Fatal("LoadMap accepted a skip of an unknown check")
	}
}
