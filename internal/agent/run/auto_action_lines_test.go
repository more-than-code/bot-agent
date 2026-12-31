package run

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/more-than-code/bot-agent/internal/agent/fakeserver"
	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/policy"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

// Agent-protocol v1.29: an automatic restart, rollback or give-up carries
// the unhealthy container's log tail, read before the action, only while
// config.auto_action_lines is set.

func linesOn(a *agent) {
	a.mu.Lock()
	a.autoLines = true
	a.mu.Unlock()
}

func (s *superSeq) calls() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.verbs, ",")
}

func validFrame(t *testing.T, f protocol.AutoAction) string {
	t.Helper()
	raw, err := protocol.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.ValidateAgent(raw); err != nil {
		t.Fatalf("%v %s", err, raw)
	}
	return string(raw)
}

func TestAutoActionLinesRead(t *testing.T) {
	failed := []string{"Flyway: migration 42 failed", "duplicate column name"}
	restored := []string{"previous version started"}

	t.Run("rollback sends the unhealthy container's lines", func(t *testing.T) {
		a, c, seq := superRun(t, images.ContainerPolicy{OnUnhealthy: "rollback", UnhealthyAfterSec: 15, MaxActionsPerHour: 5})
		linesOn(a)
		seq.set(func(s *superSeq) { s.prev = true; s.logs = failed; s.actedLogs = restored })
		poll(a, c, 0)
		poll(a, c, 15*time.Second)
		if got := seq.calls(); got != images.VerbLogs+","+images.VerbRollback {
			t.Fatalf("calls %s", got)
		}
		q := a.autoq.list()
		if len(q) != 1 || q[0].Action != "rollback" || strings.Join(q[0].Lines, "|") != strings.Join(failed, "|") {
			t.Fatalf("%+v", q)
		}
		validFrame(t, q[0])
	})

	t.Run("restart, a failed restart and gave_up carry lines", func(t *testing.T) {
		a, c, seq := superRun(t, images.ContainerPolicy{OnUnhealthy: "restart", UnhealthyAfterSec: 15, MaxActionsPerHour: 1})
		linesOn(a)
		seq.set(func(s *superSeq) { s.logs = failed; s.failVerb = true })
		for i := 0; i < 6; i++ {
			poll(a, c, 15*time.Second)
		}
		if got := strings.Join(actions(a), ","); got != "restart:error,gave_up:ok" {
			t.Fatalf("%s", got)
		}
		if got := seq.calls(); !strings.HasPrefix(got, images.VerbLogs+","+images.VerbRestart) {
			t.Fatalf("calls %s", got)
		}
		for _, f := range a.autoq.list() {
			if strings.Join(f.Lines, "|") != strings.Join(failed, "|") {
				t.Fatalf("%s: %q", f.Action, f.Lines)
			}
			validFrame(t, f)
		}
	})

	t.Run("gate off reads nothing and sends no lines key", func(t *testing.T) {
		a, c, seq := superRun(t, images.ContainerPolicy{OnUnhealthy: "restart", UnhealthyAfterSec: 15, MaxActionsPerHour: 3})
		seq.set(func(s *superSeq) { s.logs = failed })
		poll(a, c, 0)
		poll(a, c, 15*time.Second)
		if got := seq.calls(); got != images.VerbRestart {
			t.Fatalf("calls %s", got)
		}
		q := a.autoq.list()
		if len(q) != 1 || q[0].Lines != nil {
			t.Fatalf("%+v", q)
		}
		if raw := validFrame(t, q[0]); strings.Contains(raw, `"lines"`) {
			t.Fatalf("%s", raw)
		}
	})

	t.Run("a failed read still acts and sends no lines", func(t *testing.T) {
		a, c, seq := superRun(t, images.ContainerPolicy{OnUnhealthy: "restart", UnhealthyAfterSec: 15, MaxActionsPerHour: 3})
		linesOn(a)
		seq.set(func(s *superSeq) { s.logsFail = true })
		poll(a, c, 0)
		poll(a, c, 15*time.Second)
		if r, _ := seq.counts(); r != 1 {
			t.Fatalf("restarts %d", r)
		}
		q := a.autoq.list()
		if len(q) != 1 || q[0].Result != "ok" || q[0].Lines != nil {
			t.Fatalf("%+v", q)
		}
		if raw := validFrame(t, q[0]); strings.Contains(raw, `"lines"`) {
			t.Fatalf("%s", raw)
		}
	})
}

func TestCapAutoLines(t *testing.T) {
	if got := capAutoLines(nil); got != nil {
		t.Fatalf("%q", got)
	}
	if got := capAutoLines([]string{}); got != nil {
		t.Fatalf("%q", got)
	}
	many := make([]string, 80)
	for i := range many {
		many[i] = "line " + strings.Repeat("x", i)
	}
	got := capAutoLines(many)
	if len(got) != protocol.MaxAutoLines || got[len(got)-1] != many[79] || got[0] != many[30] {
		t.Fatalf("len %d first %q", len(got), got[0])
	}
	// A long line of 3-byte runes is cut on a rune boundary within 2048 bytes.
	long := strings.Repeat("é€", 1000)
	got = capAutoLines([]string{long})
	if len(got) != 1 || len(got[0]) > protocol.MaxAutoLineBytes || !utf8.ValidString(got[0]) || !strings.HasPrefix(long, got[0]) {
		t.Fatalf("len %d", len(got[0]))
	}
	// 16 KiB in all, newest kept.
	big := make([]string, 20)
	for i := range big {
		big[i] = strings.Repeat(string(rune('a'+i)), 2000)
	}
	got = capAutoLines(big)
	total := 0
	for _, s := range got {
		total += len(s)
	}
	if total > protocol.MaxAutoBytes || len(got) != 8 || got[len(got)-1] != big[19] {
		t.Fatalf("total %d len %d", total, len(got))
	}
	f := autoFrame("8d5f2b8e-0d6c-4b8e-9b8a-1f0c2d3e4f60")
	f.Lines = got
	validFrame(t, f)
}

func TestAutoActionLinesValidate(t *testing.T) {
	f := autoFrame("8d5f2b8e-0d6c-4b8e-9b8a-1f0c2d3e4f61")
	for name, lines := range map[string][]string{
		"too many": make([]string, protocol.MaxAutoLines+1),
		"too long": {strings.Repeat("x", protocol.MaxAutoLineBytes+1)},
	} {
		f.Lines = lines
		raw, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := protocol.ValidateAgent(raw); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	f.Lines = []string{strings.Repeat("x", protocol.MaxAutoLineBytes)}
	validFrame(t, f)
}

func TestAutoActionLinesHello(t *testing.T) {
	a := &agent{policy: policy.Policy{Exists: true, Valid: true}}
	p, _ := a.helloPrograms()
	if p == nil || !p.AutoActionLines {
		t.Fatalf("%+v", p)
	}
	var cfg protocol.Config
	if err := json.Unmarshal([]byte(`{"metrics_interval_sec":60,"process_interval_sec":300,"health_checks":[],"docker_health":true,"auto_action_lines":true}`), &cfg); err != nil || !cfg.AutoActionLines {
		t.Fatalf("%v %+v", err, cfg)
	}
}

// The queue keeps the lines with the frame; a connection whose config
// enables lines sends them, one whose config does not leaves them out.
func TestAutoActionLinesSession(t *testing.T) {
	for _, on := range []bool{true, false} {
		srv := fakeserver.Start(t)
		srv.Heartbeat = 120
		srv.Config.MetricsIntervalSec = 60
		srv.Config.ProcessIntervalSec = 300
		srv.Config.AutoActionLines = on
		a := sessionAgent(t, srv)
		id := "8d5f2b8e-0d6c-4b8e-9b8a-1f0c2d3e4f62"
		f := autoFrame(id)
		f.Lines = []string{"duplicate column name"}
		a.autoq.add(f)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			for ctx.Err() == nil {
				_ = a.session(ctx)
			}
		}()
		if !srv.Wait(5*time.Second, func(fr []fakeserver.Frame) bool { return countAuto(fr, id) >= 1 }) {
			cancel()
			<-done
			t.Fatalf("on=%v frames %v", on, frameTypes(srv.Frames()))
		}
		cancel()
		<-done
		var sent string
		for _, fr := range srv.Frames() {
			if fr.Type == "auto_action" {
				sent = string(fr.Raw)
			}
		}
		if strings.Contains(sent, `"lines":["duplicate column name"]`) != on {
			t.Fatalf("on=%v sent %s", on, sent)
		}
		if v := srv.Violations(); len(v) != 0 {
			t.Fatalf("violations %v", v)
		}
	}
}

func TestRemovePrevHello(t *testing.T) {
	a := &agent{policy: policy.Policy{Exists: true, Valid: true}}
	if p, _ := a.helloPrograms(); p == nil || !p.RemovePrev {
		t.Fatalf("%+v", p)
	}
}

// Agent-protocol v1.44: a server with log limits gets the age of the lines, or
// no lines. Another server never gets the new key.
func TestAutoActionLinesSince(t *testing.T) {
	ctx := context.Background()
	a, h := logRun(t)
	h.add("web", "", "running", true, 20)
	want := protocol.FormatTime(h.clock.now().Add(-20 * 24 * time.Hour))
	if lines, since := a.autoTail(ctx, "acme", "web"); len(lines) != 1 || since != want {
		t.Fatalf("%q %q", lines, since)
	}
	h.refuse[images.VerbLogs] = "docker"
	if lines, since := a.autoTail(ctx, "acme", "web"); lines != nil || since != "" {
		t.Fatalf("%q %q", lines, since)
	}
	delete(h.refuse, images.VerbLogs)
	h.refuse[images.VerbLogAge] = "docker"
	if lines, since := a.autoTail(ctx, "acme", "web"); lines != nil || since != "" {
		t.Fatalf("%q %q", lines, since)
	}
	a.setLogLimits(nil)
	if lines, since := a.autoTail(ctx, "acme", "web"); len(lines) != 1 || since != "" {
		t.Fatalf("%q %q", lines, since)
	}
}
