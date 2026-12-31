package run

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/edge"
	"github.com/more-than-code/bot-agent/internal/agent/fakeserver"
	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

// logCtr is one container of logHost.
type logCtr struct {
	id, entry, state, health, renewOf string
	restarts                          bool
	oldest                            time.Time
	loops                             int
}

// logHost answers the helper verbs the daily check uses, as the helper does:
// a renewal parks the original, and so on.
type logHost struct {
	mu    sync.Mutex
	host  string
	clock *testClock
	ctrs  map[string]*logCtr // by container name
	verbs []string
	next  int
	// newState and newHealth are what a renewed container ends up as.
	newState, newHealth string
	refuse              map[string]string // verb to code
	lose                map[string]int    // verb to calls that act but lose their answer
	hook                func(verb string)
	edgeOldest          *string
	port                int // published by every container, 0 for none
}

func (h *logHost) add(entry, suffix, state string, restarts bool, days int) *logCtr {
	h.next++
	c := &logCtr{id: fmt.Sprintf("id%d", h.next), entry: entry, state: state, restarts: restarts, oldest: h.clock.now().Add(-time.Duration(days) * 24 * time.Hour)}
	h.ctrs["acme-"+entry+suffix] = c
	return c
}

func (h *logHost) view(name string) *images.LogAgeView {
	c := h.ctrs[name]
	if c == nil {
		return nil
	}
	v := &images.LogAgeView{State: c.state, Restarts: c.restarts}
	if !c.oldest.IsZero() {
		s := c.oldest.Format(time.RFC3339Nano)
		v.OldestLine, v.SavedLine = &s, &s
	}
	return v
}

func (h *logHost) call(verb string, body []byte) ([]byte, error) {
	h.mu.Lock()
	hook := h.hook
	h.mu.Unlock()
	if hook != nil {
		hook(verb)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if verb != images.VerbList && verb != images.VerbStatus && verb != images.VerbLogAge && verb != edge.VerbLogAge {
		h.verbs = append(h.verbs, verb)
	}
	if code := h.refuse[verb]; code != "" {
		return []byte(`{"error":"` + code + `"}`), nil
	}
	out, err := h.act(verb, body)
	if h.lose[verb] > 0 {
		h.lose[verb]--
		return nil, errHelper
	}
	return out, err
}

func (h *logHost) act(verb string, body []byte) ([]byte, error) {
	conflict := []byte(`{"error":"conflict"}`)
	switch verb {
	case images.VerbList:
		out := images.ListResponse{Items: []images.ContainerInfo{}}
		for name, c := range h.ctrs {
			it := images.ContainerInfo{ID: c.id, Name: "/" + name, State: c.state, Labels: ownedTestLabels(h.host, "acme", c.entry)}
			if c.health != "" {
				it.Health = protocol.Str(c.health)
			}
			if h.port != 0 {
				it.Ports = []images.PublishedPort{{HostPort: h.port}}
			}
			out.Items = append(out.Items, it)
		}
		return images.Encode(out), nil
	case edge.VerbLogAge:
		return images.Encode(edge.LogAgeResult{State: edge.StateRunning, OldestLine: h.edgeOldest}), nil
	case edge.VerbRenew:
		h.edgeOldest = nil
		return images.Encode(edge.ApplyResult{Outcome: edge.OutcomeStarted, ConfigHash: imgHash, Image: edge.Image}), nil
	}
	var req struct{ Project, Entry string }
	if err := json.Unmarshal(body, &req); err != nil || req.Project != "acme" {
		return nil, errors.New(verb)
	}
	name := "acme-" + req.Entry
	cur, old := h.ctrs[name], h.ctrs[name+"-old"]
	unsettled := old != nil && (cur == nil || cur.renewOf == old.id)
	switch verb {
	case images.VerbStatus:
		st := missingStatus()
		if cur != nil {
			st = runningStatus(cur.loops)
			st.State = cur.state
		}
		return images.Encode(images.StatusResult{Status: st, SpecHash: imgHash}), nil
	case images.VerbLogs:
		return images.Encode(images.LogsResponse{Container: name, Lines: []string{"line of " + cur.id}}), nil
	case images.VerbLogAge:
		return images.Encode(images.LogAge{Current: h.view(name), Prev: h.view(name + "-prev"), Parked: h.view(name + "-old"), Unsettled: unsettled}), nil
	case images.VerbRenew:
		if cur == nil || unsettled {
			return conflict, nil
		}
		h.next++
		n := &logCtr{id: fmt.Sprintf("id%d", h.next), entry: req.Entry, state: "created", restarts: cur.restarts}
		h.ctrs[name] = n
		if cur.state == "running" {
			n.state, n.health, n.renewOf, n.oldest = h.newState, h.newHealth, cur.id, h.clock.now()
			cur.state = "exited"
			h.ctrs[name+"-old"] = cur
		}
		return images.Encode(images.IDResponse{ContainerID: n.id}), nil
	case images.VerbRenewUndo:
		if !unsettled {
			return conflict, nil
		}
		old.state = "running"
		h.ctrs[name] = old
		delete(h.ctrs, name+"-old")
		return images.Encode(images.IDResponse{ContainerID: old.id}), nil
	case images.VerbDropKept:
		if cur == nil && old != nil {
			return conflict, nil
		}
		delete(h.ctrs, name+"-old")
		delete(h.ctrs, name+"-prev")
		return images.Encode(images.ActionResult{Status: runningStatus(0)}), nil
	case images.VerbRemove:
		delete(h.ctrs, name)
		delete(h.ctrs, name+"-prev")
		return images.Encode(images.ActionResult{Status: missingStatus()}), nil
	case images.VerbStart:
		cur.state = "running"
		return images.Encode(images.ActionResult{Status: runningStatus(0)}), nil
	}
	return nil, errors.New(verb)
}

// have is the containers as "name id state", sorted.
func (h *logHost) have() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for name, c := range h.ctrs {
		out = append(out, name+" "+c.id+" "+c.state)
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

func (h *logHost) did() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.verbs, ",")
}

// logRun is an agent at 03:10 in Auckland with a limit of 30 days for acme
// in that hour.
func logRun(t *testing.T) (*agent, *logHost) {
	t.Helper()
	a, fh, clock, _ := imageRun(t)
	zone, err := time.LoadLocation("Pacific/Auckland")
	if err != nil {
		t.Fatal(err)
	}
	clock.t = time.Date(2027, 1, 20, 3, 10, 0, 0, zone).UTC()
	idPath, host := writeMachineID(t)
	a.opt.MachineID = idPath
	a.cfg.StateDir = t.TempDir()
	a.loadLogLimits()
	linesOn(a)
	h := &logHost{host: host, clock: clock, ctrs: map[string]*logCtr{}, newState: "running", refuse: map[string]string{}, lose: map[string]int{}}
	fh.fn = h.call
	a.setLogLimits(acmeLimit(30))
	return a, h
}

func acmeLimit(days int) *protocol.LogLimits {
	return &protocol.LogLimits{Projects: []protocol.ProjectLogLimit{
		{Project: "acme", LogLimit: protocol.LogLimit{Days: days, Hour: 3, TZ: "Pacific/Auckland"}},
	}}
}

func (h *logHost) at(d time.Duration) {
	h.clock.mu.Lock()
	h.clock.t = h.clock.t.Add(d)
	h.clock.mu.Unlock()
}

// report is project's latest report as "result entry reason", "" for none.
func report(t *testing.T, a *agent, project string) string {
	t.Helper()
	a.logs.mu.Lock()
	r, ok := a.logs.state.Reports[project]
	a.logs.mu.Unlock()
	if !ok {
		return ""
	}
	raw, err := protocol.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.ValidateAgent(raw); err != nil {
		t.Fatalf("%v %s", err, raw)
	}
	return strings.TrimSpace(r.Result + " " + r.Entry + " " + r.Reason)
}

func TestLogLimitRenewsRunning(t *testing.T) {
	a, h := logRun(t)
	oldest := h.add("web", "", "running", true, 28).oldest
	h.add("web", "-prev", "exited", true, 40)
	h.add("young", "", "running", true, 27)
	h.add("young", "-prev", "exited", true, 1)
	a.logAgeOnce(context.Background())
	if got := h.have(); got != "acme-web id5 running, acme-young id3 running, acme-young-prev id4 exited" {
		t.Fatalf("%s", got)
	}
	if got := report(t, a, "acme"); got != "ok" {
		t.Fatalf("report %q", got)
	}
	q := a.autoq.list()
	if len(q) != 1 || q[0].Action != "log_limit" || q[0].Result != "ok" || q[0].Entry != "web" || q[0].Digest == nil ||
		q[0].Reason != "log limit of 30 days: made new" || !reflect.DeepEqual(q[0].Lines, []string{"line of id1"}) ||
		q[0].Since != protocol.FormatTime(oldest) {
		t.Fatalf("%+v", q)
	}
	validFrame(t, q[0])
	// Once a day.
	before := h.did()
	h.ctrs["acme-young"].oldest = time.Time{}.Add(time.Hour)
	h.at(time.Minute)
	a.logAgeOnce(context.Background())
	if h.did() != before {
		t.Fatalf("%s", h.did())
	}
	// And again the next day, in the hour only.
	h.at(4 * time.Hour)
	a.logAgeOnce(context.Background())
	if h.did() != before {
		t.Fatalf("%s", h.did())
	}
	h.at(20 * time.Hour)
	a.logAgeOnce(context.Background())
	if h.ctrs["acme-young"].id == "id3" {
		t.Fatal("not made new the next day")
	}
}

func TestLogLimitNotRunning(t *testing.T) {
	a, h := logRun(t)
	h.add("job", "", "exited", false, 29)
	h.add("job", "-prev", "exited", false, 35)
	h.add("stopped", "", "exited", true, 29)
	h.add("kept", "", "running", true, 2)
	h.add("kept", "-prev", "exited", true, 29)
	a.logAgeOnce(context.Background())
	if got := h.have(); got != "acme-kept id4 running, acme-stopped id6 created" {
		t.Fatalf("%s", got)
	}
	if strings.Contains(h.did(), images.VerbStart) || report(t, a, "acme") != "ok" {
		t.Fatalf("%s %s", h.did(), report(t, a, "acme"))
	}
	q := a.autoq.list()
	if len(q) != 2 || q[0].Reason != "log limit of 30 days: removed" || q[0].Digest != nil || q[1].Digest != nil || len(q[0].Lines) != 1 {
		t.Fatalf("%+v", q)
	}
}

// A job that still runs is not started again from the beginning: its container
// goes at the first check after its end.
func TestLogLimitRunningJob(t *testing.T) {
	a, h := logRun(t)
	job := h.add("job", "", "running", false, 29)
	a.logAgeOnce(context.Background())
	h.at(40 * time.Minute)
	a.logAgeOnce(context.Background())
	h.at(time.Hour)
	a.logAgeOnce(context.Background())
	if got := h.have(); got != "acme-job id1 running" || report(t, a, "acme") != "error job busy" || len(a.autoq.list()) != 0 {
		t.Fatalf("%s %s %+v", got, report(t, a, "acme"), a.autoq.list())
	}
	job.state = "exited"
	h.at(22*time.Hour + 20*time.Minute)
	a.logAgeOnce(context.Background())
	if got := h.have(); got != "" || report(t, a, "acme") != "ok" {
		t.Fatalf("%s %s", got, report(t, a, "acme"))
	}
}

// A new container that is not healthy is replaced by the original, log
// included, and the next day tries again.
func TestLogLimitUnhealthy(t *testing.T) {
	for name, set := range map[string]func(*logHost){
		"unhealthy":       func(h *logHost) { h.newHealth = "unhealthy" },
		"never healthy":   func(h *logHost) { h.newHealth = "starting" },
		"exits":           func(h *logHost) { h.newState = "exited" },
		"does not start":  func(h *logHost) { h.newState = "created" },
		"restarts itself": func(h *logHost) { h.newState = "restarting" },
	} {
		t.Run(name, func(t *testing.T) {
			a, h := logRun(t)
			h.add("web", "", "running", true, 29)
			set(h)
			a.logAgeOnce(context.Background())
			if got := h.have(); got != "acme-web id1 running" {
				t.Fatalf("%s", got)
			}
			if got := report(t, a, "acme"); got != "error web unhealthy" {
				t.Fatalf("report %q", got)
			}
			q := a.autoq.list()
			if len(q) != 1 || q[0].Result != "error" || !strings.Contains(q[0].Reason, "the old one runs again") {
				t.Fatalf("%+v", q)
			}
			validFrame(t, q[0])
			h.newState, h.newHealth = "running", "healthy"
			h.at(24 * time.Hour)
			a.logAgeOnce(context.Background())
			if got := h.have(); got != "acme-web id3 running" || report(t, a, "acme") != "ok" {
				t.Fatalf("%s %s", got, report(t, a, "acme"))
			}
		})
	}
}

// A configured check decides when Docker has no health of its own.
func TestLogLimitProbes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	run := func() (string, int) {
		a, h := logRun(t)
		h.add("web", "", "running", true, 29)
		h.port = port
		a.configured = []protocol.HealthCheck{{ID: "c1", Service: "web", Protocol: "tcp", Port: port, IntervalSec: 30}}
		a.logAgeOnce(context.Background())
		return report(t, a, "acme"), h.clock.sleeps()
	}
	if got, sleeps := run(); got != "ok" || sleeps != 0 {
		t.Fatalf("listening: %q after %d waits", got, sleeps)
	}
	ln.Close()
	if got, _ := run(); got != "error web unhealthy" {
		t.Fatalf("closed: %q", got)
	}
}

func TestLogLimitHelperTrouble(t *testing.T) {
	t.Run("answer of the renewal lost", func(t *testing.T) {
		a, h := logRun(t)
		h.add("web", "", "running", true, 29)
		h.lose[images.VerbRenew] = 1
		a.logAgeOnce(context.Background())
		if got := h.have(); got != "acme-web id1 running" || report(t, a, "acme") != "error web failed" {
			t.Fatalf("%s %s", got, report(t, a, "acme"))
		}
	})
	t.Run("renewal refused", func(t *testing.T) {
		a, h := logRun(t)
		h.add("api", "", "running", true, 29)
		h.add("web", "", "running", true, 29)
		h.refuse[images.VerbRenew] = "policy_denied"
		a.logAgeOnce(context.Background())
		if got := h.have(); got != "acme-api id1 running, acme-web id2 running" || report(t, a, "acme") != "error api refused" {
			t.Fatalf("%s %s", got, report(t, a, "acme"))
		}
	})
	t.Run("original lost", func(t *testing.T) {
		a, h := logRun(t)
		h.add("web", "", "running", true, 29)
		h.newHealth = "unhealthy"
		h.refuse[images.VerbRenewUndo] = "docker_unavailable"
		a.logAgeOnce(context.Background())
		if got := report(t, a, "acme"); got != "error web down" {
			t.Fatalf("%s", got)
		}
		// It is tried again, not only the next day.
		delete(h.refuse, images.VerbRenewUndo)
		h.at(time.Minute)
		a.logAgeOnce(context.Background())
		if got := h.have(); got != "acme-web id1 running" {
			t.Fatalf("%s", got)
		}
	})
}

// A deploy at the same moment: the check waits its turn, within the hour.
func TestLogLimitBusy(t *testing.T) {
	a, h := logRun(t)
	h.add("api", "", "running", true, 29)
	h.add("web", "", "running", true, 29)
	lk := a.entries.get("acme", "web")
	if err := lk.rLock(context.Background()); err != nil {
		t.Fatal(err)
	}
	a.logAgeOnce(context.Background())
	if got := h.have(); got != "acme-api id3 running, acme-web id2 running" || report(t, a, "acme") != "" {
		t.Fatalf("%s %s", got, report(t, a, "acme"))
	}
	h.at(10 * time.Minute)
	lk.rUnlock()
	a.logAgeOnce(context.Background())
	if got := h.have(); got != "acme-api id3 running, acme-web id4 running" || report(t, a, "acme") != "ok" {
		t.Fatalf("%s %s", got, report(t, a, "acme"))
	}

	// Held for the whole hour.
	h.at(24 * time.Hour)
	if err := lk.rLock(context.Background()); err != nil {
		t.Fatal(err)
	}
	a.logAgeOnce(context.Background())
	h.at(40 * time.Minute)
	a.logAgeOnce(context.Background())
	if got := report(t, a, "acme"); got != "error web busy" {
		t.Fatalf("%s", got)
	}

	// In the last hour of the day, the report comes after midnight.
	late := acmeLimit(30)
	late.Projects[0].Hour = 23
	a.setLogLimits(late)
	h.at(43*time.Hour + 30*time.Minute)
	a.logAgeOnce(context.Background())
	before := len(a.logs.state.Reports)
	delete(a.logs.state.Reports, "acme")
	h.at(time.Hour)
	a.logAgeOnce(context.Background())
	if got := report(t, a, "acme"); got != "error web busy" || before != 1 {
		t.Fatalf("%q", got)
	}
	a.setLogLimits(acmeLimit(30))

	// And a deploy waits for a renewal.
	h.at(3 * time.Hour)
	lk.rUnlock()
	h.ctrs["acme-web"].oldest = oldTime(h, 29)
	waited := false
	h.hook = func(verb string) {
		if verb == images.VerbRenew {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
			defer cancel()
			waited = lk.rLock(ctx) != nil
		}
	}
	a.logAgeOnce(context.Background())
	if !waited || report(t, a, "acme") != "ok" {
		t.Fatalf("waited %v %s", waited, report(t, a, "acme"))
	}
}

func oldTime(h *logHost, days int) time.Time {
	return h.clock.now().Add(-time.Duration(days) * 24 * time.Hour)
}

// The agent stops while it waits for the new container's health. Its next
// start ends the renewal, with the limits it kept on disk and no server.
func TestLogLimitAgentRestart(t *testing.T) {
	for name, tc := range map[string]struct{ health, want string }{
		"healthy": {"healthy", "acme-web id2 running"},
		"not":     {"unhealthy", "acme-web id1 running"},
	} {
		t.Run(name, func(t *testing.T) {
			a, h := logRun(t)
			h.add("web", "", "running", true, 29)
			h.newHealth = "starting"
			ctx, cancel := context.WithCancel(context.Background())
			h.hook = func(verb string) {
				if verb == images.VerbStatus {
					cancel()
				}
			}
			a.logAgeOnce(ctx)
			if got := h.have(); got != "acme-web id2 running, acme-web-old id1 exited" || report(t, a, "acme") != "" {
				t.Fatalf("%s %s", got, report(t, a, "acme"))
			}
			h.hook = nil
			b := &agent{opt: a.opt, cfg: a.cfg, policy: a.policy}
			b.loadLogLimits()
			h.ctrs["acme-web"].health = tc.health
			h.at(5 * time.Hour)
			b.logAgeOnce(context.Background())
			if got := h.have(); got != tc.want {
				t.Fatalf("%s", got)
			}
			// The limit still holds.
			h.ctrs["acme-web"].oldest = oldTime(h, 60)
			h.newHealth = "healthy"
			h.at(19 * time.Hour)
			b.logAgeOnce(context.Background())
			if report(t, b, "acme") != "ok" || h.ctrs["acme-web"].id != "id3" {
				t.Fatalf("%s %s", h.have(), report(t, b, "acme"))
			}
		})
	}
}

// Only the original is left: it runs again at once, whatever the hour.
func TestLogLimitSettlesWithoutCurrent(t *testing.T) {
	a, h := logRun(t)
	h.at(6 * time.Hour)
	h.add("web", "-old", "exited", true, 29)
	a.setLogLimits(nil)
	a.logAgeOnce(context.Background())
	if got := h.have(); got != "acme-web id1 running" {
		t.Fatalf("%s", got)
	}
}

func TestLogLimitOffAndForeign(t *testing.T) {
	a, h := logRun(t)
	h.add("web", "", "running", true, 300)
	a.setLogLimits(nil)
	a.logAgeOnce(context.Background())
	if h.did() != "" || report(t, a, "acme") != "" {
		t.Fatalf("%s", h.did())
	}
	// Another host's container, on a shared Docker.
	a.setLogLimits(acmeLimit(30))
	h.host = "0123456789abcdef"
	a.logAgeOnce(context.Background())
	if h.did() != "" || report(t, a, "acme") != "ok" {
		t.Fatalf("%s %s", h.did(), report(t, a, "acme"))
	}
}

func TestLogLimitZones(t *testing.T) {
	for tz, hour := range map[string]int{"Pacific/Auckland": 3, "Europe/Berlin": 15, "UTC": 14, "": 14, "Local": 14, "Mars/Base": 14, "../../etc/passwd": 14} {
		a, h := logRun(t)
		h.add("web", "", "running", true, 29)
		in := acmeLimit(30)
		in.Projects[0].TZ, in.Projects[0].Hour = tz, hour
		a.setLogLimits(in)
		a.logAgeOnce(context.Background())
		if got := report(t, a, "acme"); got != "ok" {
			t.Errorf("%q: %q", tz, got)
		}
	}
}

func TestEdgeLogLimit(t *testing.T) {
	a, h := logRun(t)
	a.policy.Edge = true
	old := oldTime(h, 13).Format(time.RFC3339Nano)
	h.edgeOldest = &old
	a.setLogLimits(&protocol.LogLimits{Edge: &protocol.LogLimit{Days: 14, Hour: 3, TZ: "Pacific/Auckland"}})
	h.refuse[edge.VerbRenew] = edge.ReasonDisabled
	a.logAgeOnce(context.Background())
	if got := report(t, a, ""); got != "error  refused" {
		t.Fatalf("%q", got)
	}
	delete(h.refuse, edge.VerbRenew)
	h.at(24 * time.Hour)
	a.logAgeOnce(context.Background())
	if got := report(t, a, ""); got != "ok" || h.edgeOldest != nil || h.did() != edge.VerbRenew+","+edge.VerbRenew {
		t.Fatalf("%q %s", got, h.did())
	}
}

func TestLogLimitsFile(t *testing.T) {
	a, h := logRun(t)
	h.add("web", "", "running", true, 1)
	a.logAgeOnce(context.Background())
	path := filepath.Join(a.cfg.StateDir, logLimitsFile)
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	for _, bad := range []string{"", "{", `{"limits":{"projects":null},"checks":{"acme":null},"reports":null}`} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		a.loadLogLimits()
		if len(a.logs.state.Limits.Projects) != 0 || len(a.logs.state.Checks) != 0 {
			t.Fatalf("%q: %+v", bad, a.logs.state)
		}
		a.setLogLimits(acmeLimit(30))
	}
}

// The limits come with the config, the report goes to the server at once and
// again on every connection, and only while the server knows log limits.
func TestLogLimitFrames(t *testing.T) {
	srv := fakeserver.Start(t)
	srv.Heartbeat = 120
	srv.Config.MetricsIntervalSec = 60
	srv.Config.ProcessIntervalSec = 300
	srv.Config.LogLimits = &protocol.LogLimits{Projects: []protocol.ProjectLogLimit{
		{Project: "acme", LogLimit: protocol.LogLimit{Days: 3, Hour: 99, TZ: "UTC"}}, {Project: "Not/valid"},
	}}
	a := sessionAgent(t, srv)
	a.loadLogLimits()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			_ = a.session(ctx)
		}
	}()
	defer func() { cancel(); <-done }()
	if !srv.Wait(5*time.Second, func(fr []fakeserver.Frame) bool { return slices.Contains(frameTypes(fr), "ping") }) {
		t.Fatal("no session")
	}
	a.logs.mu.Lock()
	got := a.logs.state.Limits
	a.logs.mu.Unlock()
	if len(got.Projects) != 1 || got.Projects[0].Days != 7 || got.Projects[0].Hour != 23 {
		t.Fatalf("%+v", got)
	}
	a.closeCheck("acme", 7, logCheck{Date: "2027-01-01"})
	count := func(n int) func([]fakeserver.Frame) bool {
		return func(fr []fakeserver.Frame) bool {
			seen := 0
			for _, f := range fr {
				if f.Type == "log_limit" && bytes.Contains(f.Raw, []byte(`"project":"acme"`)) {
					seen++
				}
			}
			return seen >= n
		}
	}
	if !srv.Wait(5*time.Second, count(1)) {
		t.Fatalf("%v", frameTypes(srv.Frames()))
	}
	f := autoFrame("8d5f2b8e-0d6c-4b8e-9b8a-1f0c2d3e4f52")
	f.Action = protocol.ActionLogLimit
	a.autoq.add(f)
	if !srv.Wait(5*time.Second, func(fr []fakeserver.Frame) bool { return countAuto(fr, f.ID) == 1 }) {
		t.Fatal("action not sent")
	}
	srv.CloseConn()
	if !srv.Wait(8*time.Second, count(2)) {
		t.Fatalf("%v", frameTypes(srv.Frames()))
	}
	if v := srv.Violations(); len(v) != 0 {
		t.Fatalf("violations %v", v)
	}
	// A server without the key turns the limits off.
	if err := srv.SendConfig(protocol.Config{MetricsIntervalSec: 60, ProcessIntervalSec: 300}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		a.logs.mu.Lock()
		n := len(a.logs.state.Limits.Projects) + len(a.logs.state.Reports)
		a.logs.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("limits kept")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Nor does it get the action it would refuse.
	f.ID = "8d5f2b8e-0d6c-4b8e-9b8a-1f0c2d3e4f53"
	a.autoq.add(f)
	last := autoFrame("8d5f2b8e-0d6c-4b8e-9b8a-1f0c2d3e4f54")
	a.autoq.add(last)
	if !srv.Wait(5*time.Second, func(fr []fakeserver.Frame) bool { return countAuto(fr, last.ID) == 1 }) || countAuto(srv.Frames(), f.ID) != 0 {
		t.Fatal("action sent to a server without log limits")
	}
}
