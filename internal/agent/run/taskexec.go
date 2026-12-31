package run

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/agentupgrade"
	"github.com/more-than-code/bot-agent/internal/agent/dockerusage"
	"github.com/more-than-code/bot-agent/internal/agent/edge"
	"github.com/more-than-code/bot-agent/internal/agent/hostfiles"
	"github.com/more-than-code/bot-agent/internal/agent/hostpolicy"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
	"github.com/more-than-code/bot-agent/internal/agent/tasks"
	"github.com/more-than-code/bot-agent/internal/agent/unusedimages"
)

const (
	maxRunningTasks   = 4
	maxWaitingTasks   = 16
	maxPendingResults = 100
)

func (a *agent) handleTask(ctx context.Context, w *writer, raw []byte) {
	var task protocol.Task
	if err := json.Unmarshal(raw, &task); err != nil || task.V != protocol.Version || task.TaskID == "" {
		a.opt.Log.Printf("bot-agent: ignored invalid frame")
		return
	}
	if res, ok := a.pending.get(task.TaskID); ok {
		_ = w.Send(ctx, res)
		return
	}
	if res, ok := a.storedResult(task.TaskID); ok {
		_ = w.Send(ctx, res)
		return
	}
	// Cheap checks run here, before any goroutine. A task already running or
	// waiting is left to that goroutine so a second frame cannot reject it.
	if code, _ := a.classify(task); code != "" {
		if a.inflight.has(task.TaskID) {
			return
		}
		_ = w.Send(ctx, a.refusal(task, code))
		return
	}
	a.taskMu.Lock()
	if a.taskRunning+a.taskWaiting >= maxRunningTasks+maxWaitingTasks {
		a.taskMu.Unlock()
		if a.inflight.has(task.TaskID) {
			return
		}
		a.sendReject(ctx, w, task.TaskID, "busy")
		return
	}
	if !a.inflight.start(task.TaskID) {
		a.taskMu.Unlock()
		return
	}
	a.taskWaiting++
	a.taskMu.Unlock()
	if detachedKind(task.Kind) {
		a.noteStarted(task.TaskID, a.currentConn())
	}
	go a.runAdmitted(a.taskBase(ctx, task.Kind), w, task)
}

// runAdmitted runs one admitted task on ctx: the session's, or Run's for a
// detached kind (v1.21 item 5), whose result is stored before it is sent on
// whichever connection is current then.
func (a *agent) runAdmitted(ctx context.Context, w *writer, task protocol.Task) {
	defer a.inflight.done(task.TaskID)
	select {
	case <-ctx.Done():
		a.taskMu.Lock()
		a.taskWaiting--
		a.taskMu.Unlock()
		return
	case a.taskSlots <- struct{}{}:
	}
	a.taskMu.Lock()
	a.taskWaiting--
	a.taskRunning++
	a.taskMu.Unlock()
	defer func() {
		<-a.taskSlots
		a.taskMu.Lock()
		a.taskRunning--
		a.taskMu.Unlock()
	}()
	if a.opt.OnTaskStart != nil {
		a.opt.OnTaskStart()
	}
	rej, res, ok := a.execute(ctx, task)
	detached := detachedKind(task.Kind)
	switch {
	case detached && a.stopping():
		// v1.21 item 7: the agent is stopping and the result says only
		// that the work was cut off. Nothing is stored or sent; the API's
		// sweep settles the task.
		a.forgetStarted(task.TaskID)
		a.opt.Log.Printf("bot-agent: agent stopping; no result for task id=%s", quoteLog(task.TaskID))
	case !ok && detached:
		// The reject goes to the connection that is current now.
		a.forgetStarted(task.TaskID)
		a.sendCurrent(rej)
	case !ok:
		_ = w.Send(ctx, rej)
	case detached:
		a.sendDetachedResult(res)
	default:
		a.storeResult(res)
		_ = w.Send(ctx, res)
	}
}

func (a *agent) sendReject(ctx context.Context, w *writer, id, code string) {
	a.opt.Log.Printf("bot-agent: task_reject code=%s", quoteLog(code))
	_ = w.Send(ctx, protocol.TaskReject{
		V: protocol.Version, Type: "task_reject", TaskID: id, ErrorCode: code,
	})
}

func (a *agent) classify(task protocol.Task) (string, tasks.ProbeSpec) {
	a.mu.Lock()
	services := append([]protocol.Discovered(nil), a.services...)
	offset := a.offset
	a.mu.Unlock()
	now := a.now().Add(offset)
	gate := tasks.Gate{Policy: a.policy}
	if task.Kind == "program_start" || task.Kind == "program_restart" {
		// Reject a bad task before asking the helper how many units are running.
		if code, _ := tasks.Decide(task, a.cfg.HostID, now, services, gate); code != "" {
			return code, tasks.ProbeSpec{}
		}
		gate.Running, gate.Active = a.runningCount()
		gate.Known = true
	}
	return tasks.Decide(task, a.cfg.HostID, now, services, gate)
}

// runningCount asks the helper how many deploybot unit files exist.
// Inactive files count. A unit already in the set does not take a new slot.
// A failure fails closed: the count is larger than any policy max.
// A disabled policy does not call the helper.
func (a *agent) runningCount() (int, map[string]bool) {
	if !a.policy.Valid || !a.policy.Enabled {
		return 0, nil
	}
	if a.opt.Helper == nil {
		return math.MaxInt, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), discoverHelperTimeout)
	defer cancel()
	units, err := a.listUnits(ctx)
	if err != nil {
		return math.MaxInt, nil
	}
	have := map[string]bool{}
	for _, u := range units {
		have[u.Unit] = true
	}
	return len(units), have
}

// refusal is the task_reject for a task that classify refused with code, with
// the reason an image task may name, and logs it.
func (a *agent) refusal(task protocol.Task, code string) protocol.TaskReject {
	rej := protocol.TaskReject{
		V: protocol.Version, Type: "task_reject", TaskID: task.TaskID, ErrorCode: code,
	}
	// agent-protocol v1.23: an image bad_spec names the key that
	// failed, never its value. Every API ignores an unknown key.
	if code == "bad_spec" && tasks.ImageKind(task.Kind) {
		rej.Field = tasks.BadSpecField(task, a.policy)
	}
	// agent-protocol v1.33: an image policy_denied names which host
	// check refused it, from a fixed set.
	if code == "policy_denied" && tasks.ImageKind(task.Kind) {
		rej.Cause = tasks.PolicyCause(task, a.policy)
	}
	if code == "policy_denied" && task.Kind == unusedimages.Remove {
		rej.Cause = protocol.CauseImageCleanupOff
	}
	switch {
	case rej.Field != "":
		a.opt.Log.Printf("bot-agent: task_reject code=%s field=%s", quoteLog(code), quoteLog(rej.Field))
	case rej.Cause != "":
		a.opt.Log.Printf("bot-agent: task_reject code=%s cause=%s", quoteLog(code), rej.Cause)
	default:
		a.opt.Log.Printf("bot-agent: task_reject code=%s", quoteLog(code))
	}
	return rej
}

func (a *agent) execute(ctx context.Context, task protocol.Task) (protocol.TaskReject, protocol.TaskResult, bool) {
	code, spec := a.classify(task)
	if code != "" {
		return a.refusal(task, code), protocol.TaskResult{}, false
	}
	if tasks.ImageKind(task.Kind) {
		return protocol.TaskReject{}, a.runImage(ctx, task), true
	}
	if edge.IsKind(task.Kind) {
		return protocol.TaskReject{}, a.runEdge(ctx, task), true
	}
	if task.Kind == hostfiles.Kind {
		return protocol.TaskReject{}, a.runHostFile(ctx, task), true
	}
	if task.Kind == agentupgrade.Kind {
		return protocol.TaskReject{}, a.runAgentUpgrade(ctx, task), true
	}
	if task.Kind == hostpolicy.Kind {
		return protocol.TaskReject{}, a.runHostPolicy(ctx, task), true
	}
	if task.Kind == dockerusage.Kind {
		return protocol.TaskReject{}, a.runDockerUsage(ctx, task), true
	}
	if task.Kind == unusedimages.List || task.Kind == unusedimages.Remove {
		return protocol.TaskReject{}, a.runUnusedImages(ctx, task), true
	}
	if _, ok := programs.Verb(task.Kind); ok {
		return protocol.TaskReject{}, a.runProgram(ctx, task), true
	}
	tmo := time.Duration(task.TimeoutSec) * time.Second
	if tmo <= 0 {
		tmo = 15 * time.Second
	}
	if tmo > 60*time.Second {
		tmo = 60 * time.Second
	}
	tctx, cancel := context.WithTimeout(ctx, tmo)
	defer cancel()
	now := a.now()
	_, view, _ := a.col.SampleHost(now)
	_, procs, _ := a.col.SampleProcs(now, a.serviceFor)
	res := tasks.Run(tctx, task, spec, tasks.Env{Now: now, Host: view, Procs: procs, Timeout: tmo})
	if tctx.Err() != nil && res.State == "succeeded" && task.Kind == "host_snapshot" {
		res = protocol.TaskResult{
			V: protocol.Version, Type: "task_result", TaskID: task.TaskID,
			State: "timed_out", ErrorCode: protocol.Str("timed_out"), Payload: map[string]any{},
		}
	}
	return protocol.TaskReject{}, res, true
}

func (a *agent) storeResult(res protocol.TaskResult) {
	if dropped := a.pending.put(res); dropped != "" {
		a.opt.Log.Printf("bot-agent: drop unacked task_result id=%s", quoteLog(dropped))
	}
}

type pendingTasks struct {
	mu    sync.Mutex
	m     map[string]protocol.TaskResult
	order []string
}

// put stores a result. A repeat of the same task id replaces the body and
// does not count as a new result. Past 100 new results, the oldest is dropped.
func (p *pendingTasks) put(r protocol.TaskResult) (dropped string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[string]protocol.TaskResult{}
	}
	if _, ok := p.m[r.TaskID]; ok {
		p.m[r.TaskID] = r
		return ""
	}
	if len(p.order) >= maxPendingResults {
		dropped = p.order[0]
		p.order = append([]string(nil), p.order[1:]...)
		delete(p.m, dropped)
	}
	p.order = append(p.order, r.TaskID)
	p.m[r.TaskID] = r
	return dropped
}

func (p *pendingTasks) get(id string) (protocol.TaskResult, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.m[id]
	return r, ok
}

func (p *pendingTasks) ack(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.m[id]; !ok {
		return
	}
	delete(p.m, id)
	for i, cur := range p.order {
		if cur == id {
			p.order = append(p.order[:i], p.order[i+1:]...)
			break
		}
	}
}

func (p *pendingTasks) list() []protocol.TaskResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]protocol.TaskResult, 0, len(p.m))
	for _, r := range p.m {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TaskID < out[j].TaskID })
	return out
}

type inflight struct {
	mu sync.Mutex
	m  map[string]bool
}

func (f *inflight) has(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.m[id]
}

func (f *inflight) start(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.m[id] {
		return false
	}
	if f.m == nil {
		f.m = map[string]bool{}
	}
	f.m[id] = true
	return true
}

func (f *inflight) done(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.m, id)
}
