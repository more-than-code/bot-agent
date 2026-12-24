package runner

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/agentupgrade"
	"github.com/more-than-code/bot-agent/internal/agent/dockerusage"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
	"github.com/more-than-code/bot-agent/internal/agent/unusedimages"
)

const cleanupPolicy = imagePolicy + "image_cleanup = true\n"

func imageID(n int) string { return fmt.Sprintf("sha256:%064x", n) }

// fakeImages is a small Engine image store.
type fakeImages struct {
	images []map[string]any
	// used is the ImageID of each container; usedAfterDelete joins it once
	// a delete was asked, like a container that appeared in between.
	used, usedAfterDelete []string
	// pulled is Identity.Pull, served only at API 1.57.
	pulled map[string]bool
	// deleteCode is the answer to a delete, by id. Zero deletes.
	deleteCode map[string]int
	listCode   int
	delay      time.Duration
	deletes    []string
}

func (s *fakeImages) serve(w http.ResponseWriter, r *http.Request) bool {
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/v"), "/", 2)
	if len(parts) != 2 {
		return false
	}
	version, path := parts[0], "/"+parts[1]
	if version != "1.47" && !strings.HasPrefix(path, "/images/sha256:") {
		return false
	}
	switch {
	case path == "/images/json":
		time.Sleep(s.delay)
		json.NewEncoder(w).Encode(s.images)
	case path == "/containers/json":
		if s.listCode != 0 {
			w.WriteHeader(s.listCode)
			return true
		}
		rows := []map[string]any{}
		for i, id := range s.used {
			rows = append(rows, map[string]any{"Id": fmt.Sprintf("%064x", i), "Names": []string{"/c"}, "ImageID": id, "State": "exited"})
		}
		json.NewEncoder(w).Encode(rows)
	case strings.HasPrefix(path, "/images/") && r.Method == http.MethodDelete:
		time.Sleep(s.delay)
		id := strings.TrimPrefix(path, "/images/")
		s.deletes = append(s.deletes, r.URL.RawQuery+" "+id)
		s.used = append(s.used, s.usedAfterDelete...)
		if c := s.deleteCode[id]; c != 0 {
			w.WriteHeader(c)
			fmt.Fprint(w, `{"message":"conflict"}`)
			return true
		}
		fmt.Fprint(w, `[{"Deleted":"`+id+`"}]`)
	case strings.HasPrefix(path, "/images/") && strings.HasSuffix(path, "/json"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/json")
		body := map[string]any{"Id": id}
		if version == "1.57" && s.pulled[id] {
			body["Identity"] = map[string]any{"Pull": []any{map[string]any{"Repository": "ghcr.io/a/b"}}}
		}
		json.NewEncoder(w).Encode(body)
	default:
		return false
	}
	return true
}

func imagesEnv(t *testing.T, policy string, store *fakeImages) *imgEnv {
	t.Helper()
	e := newImgEnv(t, policy)
	e.fake.set(func(f *fakeDocker) { f.images, f.api = store.serve, "1.57" })
	return e
}

func (e *imgEnv) unused(t *testing.T) unusedimages.ListReply {
	t.Helper()
	raw := e.call(unusedimages.List, []byte(`{}`))
	r, ok := unusedimages.DecodeList(raw)
	if !ok {
		t.Fatalf("agent would refuse: %s", raw)
	}
	return r
}

func removeBody(ids ...string) []byte {
	b, _ := json.Marshal(unusedimages.RemoveRequest{IDs: ids})
	return b
}

func (e *imgEnv) results(t *testing.T, ids ...string) string {
	t.Helper()
	raw := e.call(unusedimages.Remove, removeBody(ids...))
	r, ok := unusedimages.DecodeRemove(raw, ids)
	if !ok {
		t.Fatalf("agent would refuse: %s", raw)
	}
	out := []string{}
	for _, x := range r.Results {
		out = append(out, x.Result)
	}
	return strings.Join(out, " ")
}

// The list leaves out every image behind a container, running or stopped,
// and marks an image as pullable only when Docker shows it came from a
// registry. The rows are what Docker 29.10.2 answers for both image stores.
func TestUnusedImageList(t *testing.T) {
	digest := func(repo string, n int) []string { return []string{repo + "@" + imageID(n)} }
	store := &fakeImages{
		images: []map[string]any{
			{"Id": imageID(1), "RepoTags": []string{"ghcr.io/a/used:1"}, "RepoDigests": digest("ghcr.io/a/used", 91), "Size": 900, "Created": 5},
			// The older store: a pulled image has a digest, a built one none.
			{"Id": imageID(2), "RepoTags": []string{"ghcr.io/a/old:1"}, "RepoDigests": digest("ghcr.io/a/old", 92), "Size": 10, "Created": 1629304568, "Labels": map[string]string{"k": "SECRETLABEL"}},
			{"Id": imageID(3), "RepoTags": []string{"built:latest"}, "RepoDigests": []string{}, "Size": 30, "Created": 0},
			// The containerd store: every image has a digest equal to its id.
			{"Id": imageID(4), "RepoTags": []string{"ghcr.io/a/new:1"}, "RepoDigests": digest("ghcr.io/a/new", 4), "Size": 20, "Created": 1},
			{"Id": imageID(5), "RepoTags": []string{"built-new:latest"}, "RepoDigests": digest("built-new", 5), "Size": 40, "Created": 1},
			// Names Docker no longer has, and one only known by digest.
			{"Id": imageID(6), "RepoTags": []string{"<none>:<none>"}, "RepoDigests": []string{"<none>@<none>"}, "Size": -1, "Created": 1},
			{"Id": imageID(7), "RepoTags": nil, "RepoDigests": digest("ghcr.io/a/bydigest", 97), "Size": 5, "Created": 1},
			{"Id": "sha256:short", "Size": 1},
		},
		used:   []string{imageID(1)},
		pulled: map[string]bool{imageID(4): true},
	}
	e := imagesEnv(t, imagePolicy, store)
	raw := e.call(unusedimages.List, []byte(`{}`))
	if strings.Contains(string(raw), "SECRETLABEL") || strings.Contains(string(raw), "@") {
		t.Fatalf("leak: %s", raw)
	}
	r := e.unused(t)
	var got []string
	for _, im := range r.Images {
		size := "null"
		if im.Size != nil {
			size = fmt.Sprint(*im.Size)
		}
		got = append(got, fmt.Sprintf("%s %v %s %t", im.ID[70:], im.Refs, size, im.Pullable))
	}
	want := "5 [built-new:latest] 40 false|3 [built:latest] 30 false|4 [ghcr.io/a/new:1] 20 true|2 [ghcr.io/a/old:1] 10 true|7 [ghcr.io/a/bydigest] 5 true|6 [] null false"
	if strings.Join(got, "|") != want || r.More {
		t.Fatalf("got %s", strings.Join(got, "|"))
	}
	if r.Images[1].Created != nil || r.Images[3].Created == nil || *r.Images[3].Created != "2021-08-18T16:36:08Z" {
		t.Fatalf("created %v %v", r.Images[1].Created, r.Images[3].Created)
	}
	if len(store.deletes) != 0 {
		t.Fatal("the list deleted")
	}
}

// A daemon that keeps no pull record cannot show where a containerd-store
// image came from, so the doubt reads as not pullable.
func TestUnusedImageListOldDaemonIsADoubt(t *testing.T) {
	store := &fakeImages{
		images: []map[string]any{{"Id": imageID(4), "RepoTags": []string{"ghcr.io/a/new:1"}, "RepoDigests": []string{"ghcr.io/a/new@" + imageID(4)}, "Size": 20}},
		pulled: map[string]bool{imageID(4): true},
	}
	e := imagesEnv(t, imagePolicy, store)
	e.fake.set(func(f *fakeDocker) { f.api = "1.47" })
	if r := e.unused(t); len(r.Images) != 1 || r.Images[0].Pullable {
		t.Fatalf("%+v", r)
	}
}

func TestUnusedImageListCap(t *testing.T) {
	store := &fakeImages{}
	for i := 1; i <= 201; i++ {
		refs := []string{}
		for j := 0; j < 7; j++ {
			refs = append(refs, fmt.Sprintf("r%d/%s:%d", j, strings.Repeat("x", 190), i))
		}
		store.images = append(store.images, map[string]any{"Id": imageID(i), "RepoTags": refs, "Size": i})
	}
	e := imagesEnv(t, imagePolicy, store)
	r := e.unused(t)
	if len(r.Images) != 200 || !r.More || *r.Images[0].Size != 201 || len(r.Images[0].Refs) != 5 {
		t.Fatalf("%d %t", len(r.Images), r.More)
	}
	if raw := e.call(unusedimages.List, []byte(`{}`)); len(raw) > programs.MaxListOut {
		t.Fatalf("%d bytes do not fit the agent's limit", len(raw))
	}
}

func TestUnusedImageListRefusals(t *testing.T) {
	e := imagesEnv(t, "enabled = true\nimages = []\nprojects = []\n", &fakeImages{})
	if c := imgCode(t, e.call(unusedimages.List, []byte(`{}`))); c != dockerusage.ReasonDisabled {
		t.Fatal(c)
	}
	e.setPolicy("edge = true\n")
	e.unused(t)
	if c := imgCode(t, e.call(unusedimages.List, []byte(`{"all":true}`))); c != programs.ReasonBadSpec {
		t.Fatal(c)
	}
	// Not knowing what is in use, or a row that does not say, lists nothing.
	for _, s := range []*fakeImages{{listCode: 500}, {used: []string{""}}} {
		e = imagesEnv(t, imagePolicy, s)
		if c := imgCode(t, e.call(unusedimages.List, []byte(`{}`))); c != programs.ReasonDocker {
			t.Fatal(c)
		}
	}
	old := imageListLimit
	imageListLimit = 20 * time.Millisecond
	defer func() { imageListLimit = old }()
	e = imagesEnv(t, imagePolicy, &fakeImages{delay: 100 * time.Millisecond})
	if c := imgCode(t, e.call(unusedimages.List, []byte(`{}`))); c != dockerusage.ReasonTimeout {
		t.Fatal(c)
	}
}

// Without the switch, or with images off, the Engine gets no request.
func TestUnusedImageRemoveNeedsTheSwitch(t *testing.T) {
	for _, pol := range []string{
		imagePolicy,
		imagePolicy + "image_cleanup = false\n",
		"enabled = true\nimages = []\nprojects = []\nimage_cleanup = true\n",
		"edge = true\nimage_cleanup = true\n",
		cleanupPolicy + "no_such_key = 1\n",
	} {
		e := imagesEnv(t, pol, &fakeImages{})
		if c := imgCode(t, e.call(unusedimages.Remove, removeBody(imageID(1)))); c != programs.ReasonPolicy {
			t.Fatalf("%s: %s", pol, c)
		}
		if n := len(e.fake.Calls()); n != 0 {
			t.Fatalf("%d engine calls", n)
		}
	}
}

func TestUnusedImageRemoveBadSpec(t *testing.T) {
	var many []string
	for i := 0; i < 51; i++ {
		many = append(many, imageID(i))
	}
	hex := strings.Repeat("a", 63)
	bad := [][]byte{
		removeBody(), removeBody(many...), removeBody(imageID(1), imageID(1)),
		removeBody("sha256:" + hex), removeBody("sha256:" + hex + "aa"), removeBody("sha256:" + hex + "A"),
		removeBody("sha256:" + hex + "a\n"), removeBody(hex + "a"), removeBody("nginx:latest"),
		removeBody("sha256:" + hex + "/"), removeBody(imageID(1), "../containers/x"),
		[]byte(`{"ids":["` + imageID(1) + `"],"force":true}`), []byte(`{}`), []byte(`[]`), []byte(`{"ids":null}`),
	}
	e := imagesEnv(t, cleanupPolicy, &fakeImages{})
	for _, b := range bad {
		if c := imgCode(t, e.call(unusedimages.Remove, b)); c != programs.ReasonBadSpec {
			t.Fatalf("%s: %s", b, c)
		}
	}
	if n := len(e.fake.Calls()); n != 0 {
		t.Fatalf("%d engine calls", n)
	}
}

// One of each result: only the images asked for are deleted, never forced,
// and an image a container was created from is not even tried.
func TestUnusedImageRemoveResults(t *testing.T) {
	store := &fakeImages{
		used:       []string{imageID(2)},
		deleteCode: map[string]int{imageID(3): 409, imageID(4): 404, imageID(5): 500},
	}
	e := imagesEnv(t, cleanupPolicy, store)
	var logs []string
	e.sys.Logf = func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	if got := e.results(t, imageID(1), imageID(2), imageID(3), imageID(4), imageID(5)); got != "removed in_use refused missing failed" {
		t.Fatal(got)
	}
	want := []string{}
	for _, n := range []int{1, 3, 4, 5} {
		want = append(want, "force=false "+imageID(n))
	}
	if strings.Join(store.deletes, "|") != strings.Join(want, "|") {
		t.Fatalf("deletes %v", store.deletes)
	}
	if last := logs[len(logs)-1]; last != "bot-agent-runner: unused_image_remove: asked 5, removed 1" {
		t.Fatal(last)
	}
}

// Docker refuses because a container appeared after the check.
func TestUnusedImageRemoveContainerInBetween(t *testing.T) {
	store := &fakeImages{usedAfterDelete: []string{imageID(1)}, deleteCode: map[string]int{imageID(1): 409}}
	if got := imagesEnv(t, cleanupPolicy, store).results(t, imageID(1)); got != "in_use" {
		t.Fatal(got)
	}
}

// Not knowing what is in use deletes nothing.
func TestUnusedImageRemoveUnknownUse(t *testing.T) {
	store := &fakeImages{listCode: 500}
	if got := imagesEnv(t, cleanupPolicy, store).results(t, imageID(1)); got != "failed" || len(store.deletes) != 0 {
		t.Fatal(got, store.deletes)
	}
}

// Past the budget the rest is left alone and says so.
func TestUnusedImageRemoveBudget(t *testing.T) {
	old := imageRemoveBudget
	imageRemoveBudget = 30 * time.Millisecond
	defer func() { imageRemoveBudget = old }()
	store := &fakeImages{delay: 60 * time.Millisecond}
	if got := imagesEnv(t, cleanupPolicy, store).results(t, imageID(1), imageID(2)); got != "removed failed" || len(store.deletes) != 1 {
		t.Fatal(got, store.deletes)
	}
}

// A remove waits for a deploy that is creating its container.
func TestUnusedImageRemoveWaitsForACreate(t *testing.T) {
	store := &fakeImages{}
	e := imagesEnv(t, cleanupPolicy, store)
	if err := ensureRuntime(e.sys.Root); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockCount(e.sys.Root)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() { done <- string(e.call(unusedimages.Remove, removeBody(imageID(1)))) }()
	select {
	case got := <-done:
		t.Fatalf("did not wait: %s", got)
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	if got := <-done; !strings.Contains(got, `"removed"`) {
		t.Fatal(got)
	}
}

// During an agent upgrade the remove answers busy and the list still runs.
func TestUnusedImagesDuringUpgrade(t *testing.T) {
	store := &fakeImages{}
	e := imagesEnv(t, cleanupPolicy, store)
	path := UpgradeLockPath(e.sys.Root)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if c := imgCode(t, e.call(unusedimages.Remove, removeBody(imageID(1)))); c != agentupgrade.ReasonBusy || len(store.deletes) != 0 {
		t.Fatal(c)
	}
	e.unused(t)
}
