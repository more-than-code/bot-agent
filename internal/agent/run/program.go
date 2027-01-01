package run

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/discover"
	"github.com/more-than-code/bot-agent/internal/agent/edge"
	"github.com/more-than-code/bot-agent/internal/agent/privateaddr"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
	"github.com/more-than-code/bot-agent/internal/agent/redact"
)

const (
	// startWait is the contract's start/restart observation window.
	startWait = 10 * time.Second
	startPoll = 200 * time.Millisecond
	tailLines = 50
)

func (a *agent) now() time.Time {
	if a.opt.Now != nil {
		return a.opt.Now()
	}
	return time.Now()
}

func (a *agent) sleep(ctx context.Context, d time.Duration) error {
	fn := a.opt.Sleep
	if fn == nil {
		fn = sleepCtx
	}
	return fn(ctx, d)
}

func (a *agent) helloPrograms() (*protocol.Programs, []string) {
	caps := protocol.Capabilities()
	if !a.policy.Exists {
		return nil, caps
	}
	p := &protocol.Programs{
		RunAs:      []string{},
		PolicyHash: a.policy.Hash,
	}
	if a.policy.Valid {
		p.AllowShell = a.policy.AllowShell
		if len(a.policy.RunAs) > 0 {
			p.RunAs = append([]string{}, a.policy.RunAs...)
		}
		p.Enabled = a.policy.Enabled
	}
	p.Images = a.policy.ImagesEnabled()
	p.Docker = a.dockerUp()
	p.Files = true
	p.DockerHealth = true
	p.Healthcheck = true
	p.Logging = true
	p.HealthPolicy = true
	p.ImageHealthcheckPolicy = true
	p.AutoActionLines = true
	p.RemovePrev = true
	p.ListenerActivity = true
	p.EdgeLogs = true
	p.LogLimits = true
	p.ImageCleanup = a.policy.ImageCleanupEnabled()
	p.Secrets = true
	p.Projects = []string{}
	p.SharedNetworks = []protocol.SharedNetwork{}
	if a.policy.Valid {
		p.Projects = append(p.Projects, a.policy.Projects...)
		for _, n := range a.policy.SharedNetworks {
			p.SharedNetworks = append(p.SharedNetworks, protocol.SharedNetwork{
				Name: n.Name, Subnet: n.Subnet, Projects: append([]string{}, n.Projects...),
			})
		}
	}
	p.EnvHash = true
	p.Edge = &protocol.EdgeHello{Enabled: edgeOn(a.policy), Image: edge.Image}
	p.HostFiles = []protocol.HostFileHello{}
	if a.policy.Valid {
		for _, f := range a.policy.HostFiles {
			p.HostFiles = append(p.HostFiles, protocol.HostFileHello{
				Name: f.Name, Path: f.Path, Secret: f.Secret, Unit: f.Unit, Health: len(f.Health) > 0,
			})
		}
	}
	p.AgentUpgrade = a.policy.AgentUpgradeEnabled()
	p.HostNetwork = a.policy.HostNetworkEnabled()
	p.ConsolePolicy = a.policy.ConsoleManaged()
	if p.ConsolePolicy {
		p.ImagePatterns = append([]string{}, a.policy.Images...)
	}
	if a.policy.Valid {
		// v1.34: read at every connect; a later change shows after the next.
		p.PrivatePorts = &protocol.PrivatePorts{
			Interface: a.policy.PrivateInterface,
			Address:   privateaddr.Resolve(a.policy.PrivateInterface, a.opt.Interfaces),
		}
	}
	if p.Enabled {
		caps = append(caps, "programs")
	}
	return p, caps
}

func (a *agent) runProgram(ctx context.Context, task protocol.Task) protocol.TaskResult {
	// A program_start spec can hold secret values (v1.11). Zero it when the
	// task is done, as scrubTask does for images.
	defer clear(task.Spec)
	a.setHelperKind(task.Kind)
	defer a.setHelperKind("")
	tmo := time.Duration(task.TimeoutSec) * time.Second
	if tmo <= 0 {
		tmo = 15 * time.Second
	}
	if tmo > 60*time.Second {
		tmo = 60 * time.Second
	}
	tctx, cancel := context.WithTimeout(ctx, tmo)
	defer cancel()
	verb, ok := programs.Verb(task.Kind)
	if !ok {
		return a.helperFail(task, programs.ReasonHelper)
	}
	raw, err := a.call(tctx, verb, task.Spec)
	if err != nil {
		if tctx.Err() != nil {
			return timedOut(task)
		}
		return a.helperFail(task, programs.ReasonHelper)
	}
	reason, passed, err := peekOK(raw)
	if err != nil {
		a.logHelper(verb, "decode")
		return a.helperFail(task, programs.ReasonHelper)
	}
	if !passed {
		a.logHelper(verb, programs.FixedReason(reason))
		return a.helperFail(task, reason)
	}
	switch task.Kind {
	case "program_logs":
		return a.finishLogs(task, raw)
	case "program_start", "program_restart":
		st, reason, err := programs.DecodeStatus(raw)
		if err != nil {
			a.logHelper(verb, "decode")
			return a.helperFail(task, programs.ReasonHelper)
		}
		if reason != "" {
			a.logHelper(verb, programs.FixedReason(reason))
			return a.helperFail(task, reason)
		}
		// fresh is false when this call did not move ActiveEnterTimestampMonotonic
		// or systemctl exited non-zero. A unit that was already active is not success.
		if !programs.StatusFresh(raw) {
			return a.startFailed(tctx, task, st)
		}
		return a.waitActive(tctx, task)
	default:
		return a.finishStatus(tctx, task, raw)
	}
}

func (a *agent) waitActive(ctx context.Context, task protocol.Task) protocol.TaskResult {
	project, entry, ok := identity(task.Spec)
	if !ok {
		return a.helperFail(task, programs.ReasonHelper)
	}
	start := a.now()
	for {
		if ctx.Err() != nil {
			return timedOut(task)
		}
		st, reason, err := a.fetchStatus(ctx, project, entry)
		if err != nil {
			if ctx.Err() != nil {
				return timedOut(task)
			}
			return a.helperFail(task, programs.ReasonHelper)
		}
		if reason != "" {
			return a.helperFail(task, reason)
		}
		elapsed := a.now().Sub(start)
		switch st.ActiveState {
		case "active":
			return a.successStatus(ctx, task, st)
		case "failed":
			return a.startFailed(ctx, task, st)
		case "activating":
			if elapsed >= startWait {
				return a.successStatus(ctx, task, st)
			}
		default:
			if elapsed >= startWait {
				return a.startFailed(ctx, task, st)
			}
		}
		if err := a.sleep(ctx, startPoll); err != nil {
			return timedOut(task)
		}
	}
}

func (a *agent) finishStatus(ctx context.Context, task protocol.Task, raw []byte) protocol.TaskResult {
	verb, _ := programs.Verb(task.Kind)
	st, reason, err := programs.DecodeStatus(raw)
	if err != nil {
		a.logHelper(verb, "decode")
		return a.helperFail(task, programs.ReasonHelper)
	}
	if reason != "" {
		a.logHelper(verb, programs.FixedReason(reason))
		return a.helperFail(task, reason)
	}
	return a.successStatus(ctx, task, st)
}

func (a *agent) successStatus(ctx context.Context, task protocol.Task, st programs.Status) protocol.TaskResult {
	project, entry, ok := identity(task.Spec)
	ports := []int{}
	if ok {
		if st.Unit == "" {
			if name, good := programs.UnitName(project, entry); good {
				st.Unit = name
			}
		}
		if p, _, err := a.sockets(ctx, project, entry); err == nil {
			ports = p
		}
	}
	return protocol.TaskResult{
		V: protocol.Version, Type: "task_result", TaskID: task.TaskID,
		State: "succeeded", Payload: statusPayload(st, ports),
	}
}

func (a *agent) startFailed(ctx context.Context, task protocol.Task, st programs.Status) protocol.TaskResult {
	project, entry, ok := identity(task.Spec)
	ports := []int{}
	lines := []string{}
	if ok {
		if st.Unit == "" {
			if name, good := programs.UnitName(project, entry); good {
				st.Unit = name
			}
		}
		if p, _, err := a.sockets(ctx, project, entry); err == nil {
			ports = p
		}
		lines = a.tail(ctx, project, entry, programs.StartSecrets(task.Kind, task.Spec))
	}
	payload := statusPayload(st, ports)
	payload["lines"] = lines
	return protocol.TaskResult{
		V: protocol.Version, Type: "task_result", TaskID: task.TaskID,
		State: "failed", ErrorCode: protocol.Str("start_failed"), Payload: payload,
	}
}

func (a *agent) finishLogs(task protocol.Task, raw []byte) protocol.TaskResult {
	batch, reason, err := programs.DecodeLogs(raw)
	if err != nil {
		a.logHelper("logs", "decode")
		return a.helperFail(task, programs.ReasonHelper)
	}
	if reason != "" {
		a.logHelper("logs", programs.FixedReason(reason))
		return a.helperFail(task, reason)
	}
	lines, cut := redact.Journal(batch.Lines)
	if lines == nil {
		lines = []string{}
	}
	project, entry, _ := identity(task.Spec)
	unit, _ := programs.UnitName(project, entry)
	return protocol.TaskResult{
		V: protocol.Version, Type: "task_result", TaskID: task.TaskID,
		State: "succeeded",
		Payload: map[string]any{
			"unit": unit, "lines": lines, "truncated": cut || batch.Truncated,
		},
	}
}

// tail fetches the last lines for a start_failed result. secrets are the
// start frame's secret values (v1.11); the helper has already redacted the
// stored spec's values, and this applies the task's own set again.
func (a *agent) tail(ctx context.Context, project, entry string, secrets []string) []string {
	body, err := json.Marshal(struct {
		Project string `json:"project"`
		Entry   string `json:"entry"`
		Lines   int    `json:"lines"`
	}{project, entry, tailLines})
	if err != nil {
		return []string{}
	}
	raw, err := a.call(ctx, "logs", body)
	if err != nil {
		return []string{}
	}
	batch, reason, err := programs.DecodeLogs(raw)
	if err != nil {
		a.logHelper("logs", "decode")
		return []string{}
	}
	if reason != "" {
		a.logHelper("logs", programs.FixedReason(reason))
		return []string{}
	}
	ex := redact.NewExactEnv(secrets...)
	defer ex.Clear()
	lines, _ := redact.JournalTask(batch.Lines, ex)
	if lines == nil {
		return []string{}
	}
	return lines
}

// noteUnlistedUnits is v1.12 item 4: at start, one log line per owned unit
// whose project is not in projects. Nothing is stopped. A unit whose name
// does not match its project and entry is skipped rather than logged.
func (a *agent) noteUnlistedUnits(ctx context.Context) {
	if a.opt.Helper == nil || !a.policy.Valid || !a.policy.Enabled {
		return
	}
	// Capped so a hung helper does not hold up the first connect.
	lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	units, err := a.listUnits(lctx)
	if err != nil {
		return
	}
	for _, u := range units {
		if name, ok := programs.UnitName(u.Project, u.Entry); !ok || name != u.Unit {
			continue
		}
		if slices.Contains(a.policy.Projects, u.Project) {
			continue
		}
		a.opt.Log.Printf("bot-agent: program unit %s is for project %s, which is not in projects", u.Unit, u.Project)
	}
}

func (a *agent) fetchStatus(ctx context.Context, project, entry string) (programs.Status, string, error) {
	raw, err := a.call(ctx, "status", refBody(project, entry))
	if err != nil {
		return programs.Status{}, "", err
	}
	st, reason, err := programs.DecodeStatus(raw)
	if err != nil {
		a.logHelper("status", "decode")
		return st, reason, err
	}
	if reason != "" {
		a.logHelper("status", programs.FixedReason(reason))
	}
	return st, reason, nil
}

func (a *agent) sockets(ctx context.Context, project, entry string) ([]int, *string, error) {
	raw, err := a.call(ctx, "sockets", refBody(project, entry))
	if err != nil {
		return nil, nil, err
	}
	ports, user, reason, err := programs.DecodeSockets(raw)
	if err != nil {
		a.logHelper("sockets", "decode")
		return nil, nil, errors.New("sockets")
	}
	if reason != "" {
		a.logHelper("sockets", programs.FixedReason(reason))
		return nil, nil, errors.New("sockets")
	}
	if ports == nil {
		ports = []int{}
	}
	return ports, user, nil
}

func (a *agent) listUnits(ctx context.Context) ([]programs.UnitInfo, error) {
	raw, err := a.call(ctx, "list", []byte("{}"))
	if err != nil {
		return nil, err
	}
	units, reason, err := programs.DecodeList(raw)
	if err != nil {
		a.logHelper("list", "decode")
		return nil, errors.New("list")
	}
	if reason != "" {
		a.logHelper("list", programs.FixedReason(reason))
		return nil, errors.New("list")
	}
	return units, nil
}

func (a *agent) ownedPrograms(ctx context.Context) ([]discover.Owned, error) {
	units, err := a.listUnits(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]discover.Owned, 0, len(units))
	for _, u := range units {
		if u.ActiveState != "active" && u.ActiveState != "activating" {
			continue
		}
		o := discover.Owned{
			Unit: u.Unit, Project: u.Project, Entry: u.Entry, Ports: []int{},
		}
		if ports, user, err := a.sockets(ctx, u.Project, u.Entry); err == nil {
			o.Ports = ports
			o.User = user
		}
		out = append(out, o)
	}
	return out, nil
}

func (a *agent) call(ctx context.Context, verb string, body []byte) ([]byte, error) {
	if a.opt.Helper == nil || !programs.KnownVerb(verb) || len(body) > programs.FrameLimit(verb) {
		return nil, errHelper
	}
	raw, err := a.opt.Helper.Call(ctx, verb, body)
	if err != nil && ctx.Err() == nil {
		a.logHelper(verb, "transport")
	}
	return raw, err
}

func (a *agent) helperFail(task protocol.Task, reason string) protocol.TaskResult {
	payloadReason := programs.ReasonHelper
	if reason != programs.ReasonHelper {
		payloadReason = programs.FixedReason(reason)
	}
	return protocol.TaskResult{
		V: protocol.Version, Type: "task_result", TaskID: task.TaskID,
		State: "failed", ErrorCode: protocol.Str(programs.ReasonPolicy),
		Payload: map[string]any{"reason": payloadReason},
	}
}

func timedOut(task protocol.Task) protocol.TaskResult {
	return protocol.TaskResult{
		V: protocol.Version, Type: "task_result", TaskID: task.TaskID,
		State: "timed_out", ErrorCode: protocol.Str("timed_out"), Payload: map[string]any{},
	}
}

func statusPayload(st programs.Status, ports []int) map[string]any {
	if ports == nil {
		ports = []int{}
	}
	var pid any
	if st.MainPID != nil {
		pid = *st.MainPID
	}
	var started any
	if st.StartedAt != nil {
		started = *st.StartedAt
	}
	return map[string]any{
		"unit": st.Unit, "active_state": st.ActiveState, "sub_state": st.SubState,
		"main_pid": pid, "started_at": started, "ports": ports,
	}
}

func identity(spec json.RawMessage) (string, string, bool) {
	var m struct {
		Project string `json:"project"`
		Entry   string `json:"entry"`
	}
	if json.Unmarshal(spec, &m) != nil || m.Project == "" || m.Entry == "" {
		return "", "", false
	}
	return m.Project, m.Entry, true
}

func refBody(project, entry string) []byte {
	b, err := json.Marshal(struct {
		Project string `json:"project"`
		Entry   string `json:"entry"`
	}{project, entry})
	if err != nil {
		return []byte("{}")
	}
	return b
}

func peekOK(raw []byte) (string, bool, error) {
	var wrap struct {
		OK     bool   `json:"ok"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return "", false, err
	}
	if !wrap.OK {
		if wrap.Reason == "" {
			return "", false, errors.New("helper")
		}
		return wrap.Reason, false, nil
	}
	return "", true, nil
}
