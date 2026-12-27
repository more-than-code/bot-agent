package run

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/more-than-code/bot-agent/internal/agent/fakeserver"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

// A server before v1.40 refuses the whole batch over a ploopN name, so
// neither a new batch nor a stored one may carry it there (DD 4ggu).
func TestPloopDisksSession(t *testing.T) {
	for _, on := range []bool{true, false} {
		srv := fakeserver.Start(t)
		srv.Heartbeat = 120
		srv.Config.MetricsIntervalSec = 60
		srv.Config.ProcessIntervalSec = 300
		srv.PloopDisks = on
		a := sessionAgent(t, srv)
		stats := filepath.Join(a.opt.ProcRoot, "diskstats")
		old, err := os.ReadFile(stats)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stats, append(old, " 182 1 ploop7 1 0 10 0 1 0 20 0 0 0 0\n"...), 0o644); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		stored := uuid.NewString()
		raw, err := protocol.Marshal(protocol.Metrics{V: protocol.Version, Type: "metrics", BatchID: stored, Samples: []protocol.Sample{
			protocol.NewSample("diskio", now, map[string]string{"name": "ploop7"}, map[string]any{"read_bytes": uint64(1), "write_bytes": uint64(1)}),
			protocol.NewSample("diskio", now, map[string]string{"name": "sda"}, map[string]any{"read_bytes": uint64(9007199254740993), "write_bytes": uint64(1)}),
		}})
		if err != nil {
			t.Fatal(err)
		}
		if err := a.spool.Put(stored, raw, now); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = a.session(ctx)
		}()
		metrics := func(fr []fakeserver.Frame) (out []string) {
			for _, f := range fr {
				if f.Type == "metrics" {
					out = append(out, string(f.Raw))
				}
			}
			return out
		}
		ok := srv.Wait(5*time.Second, func(fr []fakeserver.Frame) bool { return len(metrics(fr)) >= 2 })
		cancel()
		<-done
		got := metrics(srv.Frames())
		if !ok {
			t.Fatalf("on=%v: %d metrics frames", on, len(got))
		}
		if !strings.Contains(got[0], stored) || !strings.Contains(got[0], `"read_bytes":9007199254740993`) {
			t.Errorf("on=%v: stored batch lost a sample: %s", on, got[0])
		}
		if !strings.Contains(got[1], `"name":"sda"`) || !strings.Contains(got[1], `"m":"mem"`) {
			t.Errorf("on=%v: new batch lost a sample: %s", on, got[1])
		}
		for i, raw := range got[:2] {
			if strings.Contains(raw, "ploop7") != on {
				t.Errorf("on=%v: batch %d: %s", on, i, raw)
			}
		}
		if v := srv.Violations(); len(v) != 0 {
			t.Errorf("violations %v", v)
		}
	}
}
