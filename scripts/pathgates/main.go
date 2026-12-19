// Command pathgates prints which change-gate checks a diff needs, from the
// path map in .github/path-gates.json (Skill Forge ci-gates skill).
//
//	go run ./scripts/pathgates [base]
//
// It lists the files changed since the merge base with base (default
// origin/dev), the working tree and untracked files included, each file's
// groups, and the checks to run and to skip. A check is skipped only when
// every changed file is in a group that may skip it; a file in no group, an
// empty diff or a map that does not load runs every check.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
)

// MapFile is the path map, relative to the repository root.
const MapFile = ".github/path-gates.json"

// Group is a set of paths and the checks a change confined to it may skip.
type Group struct {
	Name   string   `json:"name"`
	Paths  []string `json:"paths"`
	Except []string `json:"except,omitempty"`
	Skip   []string `json:"skip"`
}

// Map lists every check by name and the groups.
type Map struct {
	Checks []string `json:"checks"`
	Groups []Group  `json:"groups"`
}

// LoadMap reads and checks the path map.
func LoadMap(file string) (Map, error) {
	var m Map
	b, err := os.ReadFile(file)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("%s: %w", file, err)
	}
	if len(m.Checks) == 0 || len(m.Groups) == 0 {
		return m, fmt.Errorf("%s: no checks or no groups", file)
	}
	for _, g := range m.Groups {
		for _, s := range g.Skip {
			if !slices.Contains(m.Checks, s) {
				return m, fmt.Errorf("%s: group %s skips unknown check %q", file, g.Name, s)
			}
		}
	}
	return m, nil
}

// Match reports whether the slash-separated path p matches glob: * and the
// other path.Match patterns stay within one path segment, ** matches zero or
// more segments.
func Match(glob, p string) bool {
	return matchSegs(strings.Split(glob, "/"), strings.Split(p, "/"))
}

func matchSegs(glob, p []string) bool {
	if len(glob) == 0 {
		return len(p) == 0
	}
	if glob[0] == "**" {
		for i := 0; i <= len(p); i++ {
			if matchSegs(glob[1:], p[i:]) {
				return true
			}
		}
		return false
	}
	if len(p) == 0 {
		return false
	}
	ok, err := path.Match(glob[0], p[0])
	return err == nil && ok && matchSegs(glob[1:], p[1:])
}

func anyMatch(globs []string, p string) bool {
	for _, g := range globs {
		if Match(g, p) {
			return true
		}
	}
	return false
}

// GroupsOf returns the names of the groups file belongs to.
func (m Map) GroupsOf(file string) []string {
	var out []string
	for _, g := range m.Groups {
		if anyMatch(g.Paths, file) && !anyMatch(g.Except, file) {
			out = append(out, g.Name)
		}
	}
	return out
}

// Decide returns the checks to run for the changed files, in map order.
func (m Map) Decide(files []string) []string {
	if len(files) == 0 {
		return slices.Clone(m.Checks)
	}
	var run []string
	for _, c := range m.Checks {
		if !m.skips(c, files) {
			run = append(run, c)
		}
	}
	return run
}

// skips reports whether every file is in a group that may skip check.
func (m Map) skips(check string, files []string) bool {
	for _, f := range files {
		ok := false
		for _, g := range m.Groups {
			if slices.Contains(g.Skip, check) && anyMatch(g.Paths, f) && !anyMatch(g.Except, f) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

func changedFiles(base string) ([]string, error) {
	diff, err := exec.Command("git", "diff", "--name-only", "--no-renames", "--merge-base", base).Output()
	if err != nil {
		return nil, fmt.Errorf("git diff against %s: %w", base, err)
	}
	untracked, err := exec.Command("git", "ls-files", "--others", "--exclude-standard").Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}
	var files []string
	for _, f := range strings.Split(string(diff)+string(untracked), "\n") {
		if f != "" && !slices.Contains(files, f) {
			files = append(files, f)
		}
	}
	return files, nil
}

func main() {
	base := "origin/dev"
	if len(os.Args) > 1 {
		base = os.Args[1]
	}
	m, err := LoadMap(MapFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "pathgates: map does not load, run every check:", err)
		os.Exit(1)
	}
	files, err := changedFiles(base)
	if err != nil {
		fmt.Fprintln(os.Stderr, "pathgates: run every check:", err)
		os.Exit(1)
	}
	if len(files) == 0 {
		fmt.Println("no changed files: run every check")
	}
	for _, f := range files {
		groups := m.GroupsOf(f)
		if len(groups) == 0 {
			groups = []string{"(no group: runs every check)"}
		}
		fmt.Printf("%s: %s\n", f, strings.Join(groups, ", "))
	}
	run := m.Decide(files)
	var skip []string
	for _, c := range m.Checks {
		if !slices.Contains(run, c) {
			skip = append(skip, c)
		}
	}
	fmt.Printf("run: %s\nskip: %s\n", strings.Join(run, " "), strings.Join(skip, " "))
}
