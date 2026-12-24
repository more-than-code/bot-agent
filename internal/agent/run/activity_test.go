package run

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/policy"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

// TestDiscoverActivityUsesTheContainerList checks that a whole container_list
// decides which ports are published, and that a cut one falls back to doubt.
func TestDiscoverActivityUsesTheContainerList(t *testing.T) {
	proc, _, passwd := fixtureProc(t, 9)
	// Docker runs with no userland proxy, and holds 8080 itself as root.
	if err := os.MkdirAll(filepath.Join(proc, "50"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proc, "50", "comm"), []byte("dockerd\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(proc, "net", "tcp"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("   8: 00000000:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 7001 1 0 100 0 0 10 0\n" +
		"   9: 00000000:0016 00000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 7002 1 0 100 0 0 10 0\n")
	if err != nil || f.Close() != nil {
		t.Fatal(err)
	}
	truncated := false
	h := &fakeHelper{fn: func(verb string, _ []byte) ([]byte, error) {
		switch verb {
		case "list":
			return programs.EncodeList(nil), nil
		case images.VerbList:
			return images.Encode(images.ListResponse{Truncated: truncated, Items: []images.ContainerInfo{{
				ID: "c1", Name: "shop", State: "running",
				Ports: []images.PublishedPort{{HostIP: "0.0.0.0", HostPort: 8080, ContainerPort: 80}},
			}}}), nil
		}
		return nil, errHelper
	}}
	a := &agent{
		opt:    Options{ProcRoot: proc, Passwd: passwd, Helper: h, Log: stdLog(&bytes.Buffer{})},
		policy: policy.Policy{Exists: true, Valid: true, Enabled: true, Images: []string{"ghcr.io/acme/*"}, Projects: []string{"acme"}},
	}
	look := func() map[int]protocol.ListenerActivity {
		t.Helper()
		res, complete := a.discover(context.Background())
		if !complete {
			t.Fatal("incomplete")
		}
		out := map[int]protocol.ListenerActivity{}
		for _, row := range res.Activity {
			out[row.Port] = row
		}
		return out
	}
	if got := look(); got[8080].Measured || got[8080].Reason != protocol.ReasonContainerNetwork || !got[22].Measured {
		t.Fatalf("whole list: %+v", got)
	}
	truncated = true
	if got := look(); got[8080].Measured || got[22].Measured || got[22].Port != 22 {
		t.Fatalf("cut list: %+v", got)
	}
}
