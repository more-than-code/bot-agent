package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
)

// agent-protocol v1.35 (DD 3zvq): container_remove clears the entry's kept
// -prev container and both file slots, not only the current container.

func removeWeb(t *testing.T, e *imgEnv) []byte {
	t.Helper()
	return e.call(images.VerbRemove, mustJSON(t, entryReq("web")))
}

func wantMissing(t *testing.T, raw []byte) {
	t.Helper()
	var act images.ActionResult
	if imgCode(t, raw) != "" || json.Unmarshal(raw, &act) != nil || act.Status.State != "missing" {
		t.Fatalf("%s", raw)
	}
}

func TestRemoveClearsPrev(t *testing.T) {
	cases := []struct{ name, cur, prev string }{
		{"both", "running", "exited"},
		{"only prev", "", "exited"},
		{"only prev, running", "", "running"},
		{"only current", "exited", ""},
		{"neither", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newImgEnv(t, imagePolicy)
			root := e.useStore(t)
			if tc.cur != "" {
				e.fake.add("mohiguide-web", tc.cur, "alpine:latest", e.labels("web"))
				plantSlot(t, root, "mohiguide-web", map[string]string{"app.conf": "new"})
			}
			if tc.prev != "" {
				e.fake.add("mohiguide-web-prev", tc.prev, pinnedPrev, e.labels("web"))
				plantSlot(t, root, "mohiguide-web-prev", map[string]string{"app.conf": "old"})
			}
			// Another entry of the project keeps its own pair.
			e.fake.add("mohiguide-api", "running", "alpine:latest", e.labels("api"))
			e.fake.add("mohiguide-api-prev", "exited", pinnedPrev, e.labels("api"))
			wantMissing(t, removeWeb(t, e))
			want := map[string]bool{"mohiguide-api": true, "mohiguide-api-prev": true}
			if got := containerNames(e); !sameNames(got, want) {
				t.Fatalf("containers %v", got)
			}
			for _, slot := range []string{"mohiguide-web", "mohiguide-web-prev"} {
				if _, err := os.Lstat(filepath.Join(root, slot)); !os.IsNotExist(err) {
					t.Fatalf("%s slot kept: %v", slot, err)
				}
			}
		})
	}
}

// Every name is checked before the first removal.
func TestRemoveForeignPrevTouchesNothing(t *testing.T) {
	e := newImgEnv(t, imagePolicy)
	e.fake.add("mohiguide-web", "running", "alpine:latest", e.labels("web"))
	e.fake.add("mohiguide-web-prev", "running", "alpine:latest", e.labels("api"))
	names, before := containerNames(e), len(e.fake.Calls())
	if raw := removeWeb(t, e); imgCode(t, raw) != programs.ReasonConflict {
		t.Fatalf("%s", raw)
	}
	if mutatedSince(e, before) || !sameNames(names, containerNames(e)) {
		t.Fatalf("touched: %v", containerNames(e))
	}
}

func TestRemoveBadPrevSlotTouchesNothing(t *testing.T) {
	e := newImgEnv(t, imagePolicy)
	root := e.useStore(t)
	e.fake.add("mohiguide-web", "running", "alpine:latest", e.labels("web"))
	e.fake.add("mohiguide-web-prev", "exited", pinnedPrev, e.labels("web"))
	plantSlot(t, root, "mohiguide-web-prev", map[string]string{"app.conf": "old"})
	if err := os.Chmod(filepath.Join(root, "mohiguide-web-prev"), 0755); err != nil {
		t.Fatal(err)
	}
	names, before := containerNames(e), len(e.fake.Calls())
	if raw := removeWeb(t, e); imgCode(t, raw) != programs.ReasonBadSpec {
		t.Fatalf("%s", raw)
	}
	if mutatedSince(e, before) || !sameNames(names, containerNames(e)) {
		t.Fatalf("touched: %v", containerNames(e))
	}
}

// -prev goes first: when it cannot be removed the current container still
// runs, and when the current one cannot be removed a retry finishes.
func TestRemovePartialFailure(t *testing.T) {
	setup := func(t *testing.T) (*imgEnv, string, string) {
		e := newImgEnv(t, imagePolicy)
		cur := e.fake.add("mohiguide-web", "running", "alpine:latest", e.labels("web"))
		prev := e.fake.add("mohiguide-web-prev", "exited", pinnedPrev, e.labels("web"))
		return e, cur, prev
	}
	t.Run("prev", func(t *testing.T) {
		e, _, prev := setup(t)
		e.fake.removeFailID = prev
		if raw := removeWeb(t, e); imgCode(t, raw) == "" {
			t.Fatalf("%s", raw)
		}
		if _, st := state(e, "mohiguide-web"); st != "running" {
			t.Fatalf("current %s", st)
		}
		e.fake.removeFailID = ""
		wantMissing(t, removeWeb(t, e))
		if n := containerNames(e); len(n) != 0 {
			t.Fatalf("containers %v", n)
		}
	})
	t.Run("current", func(t *testing.T) {
		e, cur, _ := setup(t)
		e.fake.removeFailID = cur
		if raw := removeWeb(t, e); imgCode(t, raw) == "" {
			t.Fatalf("%s", raw)
		}
		if n := containerNames(e); !n["mohiguide-web"] || n["mohiguide-web-prev"] {
			t.Fatalf("containers %v", n)
		}
		e.fake.removeFailID = ""
		wantMissing(t, removeWeb(t, e))
		if n := containerNames(e); len(n) != 0 {
			t.Fatalf("containers %v", n)
		}
	})
}
