package run

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/fakeserver"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

// fakeClock is the session loop's Now and After. Advance it only while the
// loop is armed; delivery is buffered so a fire that lands before select
// still wakes that wait.
type fakeClock struct {
	mu    sync.Mutex
	start time.Time
	now   time.Time
	waits []clockWait
}

type clockWait struct {
	at time.Time
	ch chan time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{start: start, now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// After registers a wait; its stop removes it. The loop stops a wait it no
// longer selects on, so armed sees only the loop's live wait and a test
// cannot advance between the loop's Now and its next After (DD p4dj).
func (c *fakeClock) After(d time.Duration) (<-chan time.Time, func()) {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	now := c.now
	if d <= 0 {
		c.mu.Unlock()
		ch <- now
		return ch, func() {}
	}
	c.waits = append(c.waits, clockWait{at: now.Add(d), ch: ch})
	c.mu.Unlock()
	return ch, func() { c.stop(ch) }
}

func (c *fakeClock) stop(ch chan time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, w := range c.waits {
		if w.ch == ch {
			c.waits = append(c.waits[:i], c.waits[i+1:]...)
			return
		}
	}
}

func (c *fakeClock) advanceBy(d time.Duration) {
	c.mu.Lock()
	at := c.now.Add(d)
	c.mu.Unlock()
	c.advanceTo(at)
}

func (c *fakeClock) advanceTo(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if at.Before(c.now) {
		return
	}
	c.now = at
	keep := make([]clockWait, 0, len(c.waits))
	for _, w := range c.waits {
		if c.now.Before(w.at) {
			keep = append(keep, w)
			continue
		}
		select {
		case w.ch <- c.now:
		default:
		}
	}
	c.waits = keep
}

func (c *fakeClock) armed(at time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, w := range c.waits {
		if w.at.Equal(at) {
			return true
		}
	}
	return false
}

func (c *fakeClock) waitOffsets() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]time.Duration, len(c.waits))
	for i, w := range c.waits {
		out[i] = w.at.Sub(c.start)
	}
	return out
}

func (c *fakeClock) nowOffset() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now.Sub(c.start)
}

// waitBound is how long a refreshRun helper waits on the real clock for the
// agent to reach a state. It is a failure bound only: a passing wait returns
// as soon as the state holds. The race build on a loaded machine can take
// more than 5 seconds to reach the next arm (DD 4yb5).
const waitBound = 30 * time.Second

// refreshRun is one enrolled session on a fake clock. Metrics and process
// paces are a day, and the server heartbeat is 120s, so a 60s discovery
// interval is always the next arm.
type refreshRun struct {
	srv      *fakeserver.Server
	clk      *fakeClock
	log      bytes.Buffer
	proc     string
	token    string
	discover time.Duration
	cancel   context.CancelFunc
	errCh    <-chan error
}

// startRefresh enrolls one session. beat <= 0 keeps the 120s heartbeat.
// hook, when set, runs at the start of each client Send.
func startRefresh(t *testing.T, discover time.Duration, beat int, hook func(*fakeClock, any) error) *refreshRun {
	t.Helper()
	clearAgentEnv(t)
	srv := fakeserver.Start(t)
	srv.Heartbeat = 120
	if beat > 0 {
		srv.Heartbeat = beat
	}
	srv.Config.MetricsIntervalSec = 60
	srv.Config.ProcessIntervalSec = 300
	srv.Config.HealthChecks = []protocol.HealthCheck{{
		ID: "absent", Service: "no-such-service", Protocol: "tcp", Port: 1, IntervalSec: 60,
	}}
	proc, sys, passwd := fixtureProc(t, 9)
	envPath, token := writeEnv(t, srv.URL, t.TempDir())
	pace := &Pace{}
	pace.Metrics.Store(int64(24 * time.Hour))
	pace.Process.Store(int64(24 * time.Hour))
	r := &refreshRun{
		srv:      srv,
		clk:      newFakeClock(time.Date(2026, 10, 14, 0, 0, 0, 0, time.UTC)),
		proc:     proc,
		token:    token,
		discover: discover,
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	r.cancel = cancel
	r.errCh = errCh
	var onSend func(any) error
	if hook != nil {
		onSend = func(v any) error { return hook(r.clk, v) }
	}
	go func() {
		errCh <- Run(ctx, Options{
			EnvFile: envPath, ProcRoot: proc, SysRoot: sys, Passwd: passwd,
			StatFS:        statFS(1000, 1000),
			EUID:          func() int { return 1000 },
			Now:           r.clk.Now,
			After:         r.clk.After,
			OnSend:        onSend,
			DiscoverEvery: discover,
			Pace:          pace,
			Sleep:         func(context.Context, time.Duration) error { return nil },
			Log:           stdLog(&r.log),
		})
	}()
	return r
}

func (r *refreshRun) at(d time.Duration) time.Time {
	return r.clk.start.Add(d)
}

func (r *refreshRun) until(t *testing.T, at time.Duration) {
	t.Helper()
	r.untilAt(t, r.at(at))
}

func (r *refreshRun) untilAt(t *testing.T, deadline time.Time) {
	t.Helper()
	limit := time.Now().Add(waitBound)
	for time.Now().Before(limit) {
		if r.clk.armed(deadline) {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("not armed at %s (now %s waits %v) frames %v log %s",
		deadline.Sub(r.clk.start), r.clk.nowOffset(), r.clk.waitOffsets(),
		frameTypes(r.srv.Frames()), redactLog(&r.log, r.token, r.srv.Credential))
}

// awaitArm waits until the loop is armed, and returns the deadline of its
// wait. The loop stops a wait it leaves, so only its live one is listed.
func (r *refreshRun) awaitArm(t *testing.T) time.Time {
	t.Helper()
	limit := time.Now().Add(waitBound)
	for time.Now().Before(limit) {
		r.clk.mu.Lock()
		var at time.Time
		agree := len(r.clk.waits) > 0
		if agree {
			at = r.clk.waits[0].at
			for _, w := range r.clk.waits[1:] {
				if !w.at.Equal(at) {
					agree = false
					break
				}
			}
		}
		r.clk.mu.Unlock()
		if agree {
			return at
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("not armed (now %s waits %v) frames %v log %s",
		r.clk.nowOffset(), r.clk.waitOffsets(),
		frameTypes(r.srv.Frames()), redactLog(&r.log, r.token, r.srv.Credential))
	return time.Time{}
}

// fire runs the discovery tick at logical time at. The next arm is one
// discovery interval later, which holds for a 60s interval against a 120s
// heartbeat and day-long metric paces.
func (r *refreshRun) fire(t *testing.T, at time.Duration) {
	t.Helper()
	r.until(t, at)
	r.clk.advanceTo(r.at(at))
	r.until(t, at+r.discover)
}

func (r *refreshRun) services() int {
	return countType(r.srv.Frames(), "services")
}

func (r *refreshRun) drops() int {
	return strings.Count(r.log.String(), `drop health check id="absent"`)
}

// wantServices asserts the server has read exactly n services frames.
// Callers reach it only after the agent has armed its next wait, so a count
// that is already n means this tick did not send. A short count waits until
// the server's read path has recorded the frame. The deadline is the failure
// bound, not proof that a frame was absent.
// wantLog waits until the session loop has written line. fire returns when
// the next timer is armed, which can happen before this tick's log write
// is visible to the test.
func (r *refreshRun) wantLog(t *testing.T, line string) {
	t.Helper()
	limit := time.Now().Add(waitBound)
	for time.Now().Before(limit) {
		if strings.Contains(r.log.String(), line) {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("no log line %q (now %s waits %v) frames %v log %s", line,
		r.clk.nowOffset(), r.clk.waitOffsets(),
		frameTypes(r.srv.Frames()), redactLog(&r.log, r.token, r.srv.Credential))
}

func (r *refreshRun) wantServices(t *testing.T, n int) {
	t.Helper()
	got := r.services()
	if got == n {
		return
	}
	if got > n || !r.srv.WaitType("services", n, waitBound) || r.services() != n {
		t.Fatalf("services=%d want %d; %v log %s", r.services(), n, frameTypes(r.srv.Frames()), redactLog(&r.log, r.token, r.srv.Credential))
	}
}

func (r *refreshRun) serviceSets(t *testing.T) [][]protocol.Discovered {
	t.Helper()
	var out [][]protocol.Discovered
	for _, f := range r.srv.Frames() {
		switch f.Type {
		case "hello":
			continue
		case "services":
			var msg protocol.Services
			if err := json.Unmarshal(f.Raw, &msg); err != nil {
				t.Fatal(err)
			}
			out = append(out, msg.Services)
		}
	}
	return out
}

func (r *refreshRun) helloServices(t *testing.T) []protocol.Discovered {
	t.Helper()
	for _, f := range r.srv.Frames() {
		if f.Type != "hello" {
			continue
		}
		var hello protocol.Hello
		if err := json.Unmarshal(f.Raw, &hello); err != nil {
			t.Fatal(err)
		}
		return hello.Services
	}
	t.Fatal("no hello")
	return nil
}

func (r *refreshRun) done(t *testing.T) {
	t.Helper()
	if v := r.srv.Violations(); len(v) != 0 {
		t.Fatalf("violations %v", v)
	}
	if n := countType(r.srv.Frames(), "hello"); n != 1 {
		t.Fatalf("hello count %d frames %v", n, frameTypes(r.srv.Frames()))
	}
}

// TestServicesSentEveryPass checks that each discovery pass sends a frame with
// its listener activity (v1.37), and that only a changed set applies the
// health checks again.
func TestServicesSentEveryPass(t *testing.T) {
	r := startRefresh(t, 60*time.Second, 0, nil)
	defer stopRun(t, r.cancel, r.errCh)

	// Hello carried the services; the first frame is the first tick's.
	r.until(t, 60*time.Second)
	r.wantServices(t, 0)
	if r.drops() != 1 {
		t.Fatalf("hello filter logs=%d log %s", r.drops(), redactLog(&r.log, r.token, r.srv.Credential))
	}
	before := r.log.String()
	for i := 1; i <= 3; i++ {
		r.fire(t, time.Duration(i)*60*time.Second)
		r.wantServices(t, i)
	}
	if r.log.String() != before {
		t.Fatalf("an unchanged pass logged %s", redactLog(&r.log, r.token, r.srv.Credential))
	}
	for _, set := range r.serviceSets(t) {
		if canonical(set) != canonical(r.helloServices(t)) {
			t.Fatal("unchanged set differs from hello")
		}
	}

	addExtraListener(t, r.proc)
	r.fire(t, 240*time.Second)
	r.wantServices(t, 4)
	if r.drops() != 2 {
		t.Fatalf("drops %d after the change; refilter did not run", r.drops())
	}
	if !servicesContain(r, "extra") {
		t.Fatal("change frame has no extra")
	}
	r.fire(t, 300*time.Second)
	r.wantServices(t, 5)
	if r.drops() != 2 {
		t.Fatal("refilter ran on an unchanged pass")
	}
	for _, f := range r.srv.Frames() {
		if f.Type == "services" && !strings.Contains(string(f.Raw), `"listener_activity":[{"port":`) {
			t.Fatalf("no activity in %s", f.Raw)
		}
	}
	r.done(t)
}

func servicesContain(r *refreshRun, name string) bool {
	for _, f := range r.srv.Frames() {
		if f.Type == "services" && strings.Contains(string(f.Raw), `"name":"`+name+`"`) {
			return true
		}
	}
	return false
}

// TestServicesStayOnTickGrid advances the fake clock a few milliseconds inside
// every Send. The frames stay on the discovery grid measured from the loop's
// start time.
func TestServicesStayOnTickGrid(t *testing.T) {
	const skew = 5 * time.Millisecond
	r := startRefresh(t, 60*time.Second, 80, func(clk *fakeClock, _ any) error {
		clk.advanceBy(skew)
		return nil
	})
	defer stopRun(t, r.cancel, r.errCh)

	tick := r.awaitArm(t)
	origin := tick.Add(-r.discover)
	if !origin.Equal(r.clk.start.Add(2 * skew)) {
		t.Fatalf("loop start %s, want 10ms after epoch", origin.Sub(r.clk.start))
	}

	want := 0
	for step := 0; step < 40 && want < 10; step++ {
		if tick.Sub(origin)%time.Second != 0 {
			t.Fatalf("deadline %s is off the loop grid", tick.Sub(origin))
		}
		r.clk.advanceTo(tick)
		elapsed := tick.Sub(origin)
		following := r.awaitArm(t)
		if following.Sub(origin)%time.Second != 0 {
			t.Fatalf("next deadline %s drifted", following.Sub(origin))
		}
		if elapsed%r.discover == 0 {
			want++
			r.wantServices(t, want)
		} else if got := r.services(); got != want {
			t.Fatalf("services=%d at %s, off the discovery tick", got, elapsed)
		}
		tick = following
	}
	if want != 10 {
		t.Fatalf("passes %d", want)
	}
	if r.drops() != 1 {
		t.Fatalf("drops %d; an unchanged pass refiltered", r.drops())
	}
	r.done(t)
}

// TestFailedServicesSendPreservesState checks a writer whose Send fails once.
// The error is returned, the stamps stay put, and the reconnect hello carries
// the set that did not go out.
func TestFailedServicesSendPreservesState(t *testing.T) {
	t.Run("fields", func(t *testing.T) {
		proc, _, passwd := fixtureProc(t, 9)
		var buf bytes.Buffer
		start := time.Date(2026, 10, 14, 0, 0, 0, 0, time.UTC)
		a := &agent{
			opt: Options{
				ProcRoot:      proc,
				Passwd:        passwd,
				Log:           stdLog(&buf),
				Now:           func() time.Time { return start },
				DiscoverEvery: 60 * time.Second,
			},
		}
		disc, complete := a.discover(context.Background())
		if !complete {
			t.Fatal("discovery")
		}
		before := canonical(disc.Services)
		a.lastCanon = before
		addExtraListener(t, proc)
		sendErr := errors.New("send failed")
		w := &writer{onSend: func(any) error { return sendErr }}
		err := a.sendServices(context.Background(), w)
		if !errors.Is(err, sendErr) {
			t.Fatalf("err %v", err)
		}
		if a.lastCanon != before {
			t.Fatal("lastCanon changed on a failed send")
		}
		if a.healthCancel != nil {
			t.Fatal("refilter ran on a failed send")
		}
		disc, complete = a.discover(context.Background())
		if !complete || canonical(disc.Services) == before {
			t.Fatal("discovered set did not change")
		}
	})

	t.Run("reconnect", func(t *testing.T) {
		var once atomic.Bool
		r := startRefresh(t, 60*time.Second, 0, func(_ *fakeClock, v any) error {
			if _, ok := v.(protocol.Services); ok && once.CompareAndSwap(false, true) {
				return errors.New("send failed")
			}
			return nil
		})
		defer stopRun(t, r.cancel, r.errCh)
		r.until(t, 60*time.Second)
		addExtraListener(t, r.proc)
		r.clk.advanceTo(r.at(60 * time.Second))
		if !r.srv.WaitType("hello", 2, 3*time.Second) {
			t.Fatalf("hellos %d frames %v log %s", countType(r.srv.Frames(), "hello"), frameTypes(r.srv.Frames()), redactLog(&r.log, r.token, r.srv.Credential))
		}
		hellos := r.hellos(t)
		if len(hellos) != 2 {
			t.Fatalf("hellos %d", len(hellos))
		}
		if serviceName(hellos[0], "extra") {
			t.Fatal("first hello already had the new set")
		}
		if !serviceName(hellos[1], "extra") {
			t.Fatal("reconnect hello is missing the current set")
		}
		if n := r.services(); n != 0 {
			t.Fatalf("services frames %d; the failed send was written", n)
		}
	})
}

func (r *refreshRun) hellos(t *testing.T) [][]protocol.Discovered {
	t.Helper()
	var out [][]protocol.Discovered
	for _, f := range r.srv.Frames() {
		if f.Type != "hello" {
			continue
		}
		var hello protocol.Hello
		if err := json.Unmarshal(f.Raw, &hello); err != nil {
			t.Fatal(err)
		}
		out = append(out, hello.Services)
	}
	return out
}

func serviceName(services []protocol.Discovered, name string) bool {
	for _, s := range services {
		if s.Name == name {
			return true
		}
	}
	return false
}
