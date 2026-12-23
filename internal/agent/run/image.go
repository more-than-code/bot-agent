package run

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/probe"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
	"github.com/more-than-code/bot-agent/internal/agent/redact"
	"github.com/more-than-code/bot-agent/internal/agent/tasks"
)

const (
	imagePoll = 2 * time.Second
	// maxImageTimeoutSec is the largest image-task budget: 300s of pull,
	// a 3600s job, and 60s on each side of the wait.
	maxImageTimeoutSec = 300 + 3600 + 60 + 60
	// failReserve is the end of a service task's budget that the health
	// wait leaves for the failure path (v1.16): rollback, stop, log tail
	// and status run on a context that has not expired.
	failReserve = 60 * time.Second
	// machineIDPath is the systemd machine id. ProtectSystem=strict still
	// allows this file to be read.
	machineIDPath = "/etc/machine-id"
)

func (a *agent) runImage(ctx context.Context, task protocol.Task) protocol.TaskResult {
	a.setHelperKind(task.Kind)
	defer a.setHelperKind("")
	req, code := tasks.ParseImage(task, a.policy)
	if code != "" {
		return a.imageRejected(task)
	}
	envVals, fileVals := req.SecretValues()
	ex := redact.Merge(redact.NewExact(fileVals...), redact.NewExactEnv(envVals...))
	secrets := logSecrets{env: clipRedact(envVals), file: clipRedact(fileVals)}
	defer func() {
		scrubTask(task.Spec, &req)
		ex.Clear()
		for i := range secrets.env {
			secrets.env[i] = ""
		}
		for i := range secrets.file {
			secrets.file[i] = ""
		}
		for i := range envVals {
			envVals[i] = ""
		}
		for i := range fileVals {
			fileVals[i] = ""
		}
	}()
	tmo := imageBudget(task, req.Spec)
	start := a.now()
	deadline := start.Add(tmo)
	tctx, cancel := context.WithTimeout(ctx, tmo)
	defer cancel()
	// v1.16: the health wait ends failReserve before the task deadline.
	// Its context is a child of tctx, so the failure path keeps tctx.
	wtmo := waitBudget(tmo)
	wctx, wcancel := context.WithTimeout(tctx, wtmo)
	defer wcancel()
	wait := healthWindow{ctx: wctx, by: start.Add(wtmo)}
	// The supervisor skips an entry while any image task holds this lock.
	// A task that finds a supervisor action running waits for it within
	// its own timeout. A deploy or rollback clears that entry's supervisor
	// counters when it finishes, before the lock is released.
	lk := a.entries.get(req.Project, req.Entry)
	if err := lk.rLock(tctx); err != nil {
		return a.lockTimeout(task, ex)
	}
	defer lk.rUnlock()
	if task.Kind == "image_deploy" || task.Kind == "image_rollback" {
		project, entry := req.Project, req.Entry
		defer a.super.reset(project, entry)
	}
	switch task.Kind {
	case "image_deploy", "image_rollback":
		return a.deployImage(tctx, task, req, deadline, wait, ex, secrets)
	case "image_logs":
		return a.logsImage(tctx, task, req, ex)
	default:
		return a.actionImage(tctx, task, req, ex)
	}
}

func imageTimeout(sec int) time.Duration {
	if sec <= 0 {
		return 15 * time.Second
	}
	if sec > maxImageTimeoutSec {
		sec = maxImageTimeoutSec
	}
	return time.Duration(sec) * time.Second
}

// imageBudget is the deadline for one image task, measured from the start.
// A service deploy or rollback whose spec has healthcheck waits at least
// start_period_sec + interval_sec*(retries+1), and at least the frame
// timeout from imageTimeout. The service spec's own timeout_sec stays 0.
func imageBudget(task protocol.Task, spec *images.ImageSpec) time.Duration {
	tmo := imageTimeout(task.TimeoutSec)
	if task.Kind != "image_deploy" && task.Kind != "image_rollback" {
		return tmo
	}
	if spec == nil || spec.Kind != "service" || spec.Healthcheck == nil {
		return tmo
	}
	hc := spec.Healthcheck
	floor := time.Duration(hc.StartPeriodSec+hc.IntervalSec*(hc.Retries+1)) * time.Second
	if floor > tmo {
		return floor
	}
	return tmo
}

// waitBudget is the share of a task budget the health wait may use: all of
// it up to failReserve, otherwise everything but the last failReserve.
func waitBudget(tmo time.Duration) time.Duration {
	if tmo > failReserve {
		return tmo - failReserve
	}
	return tmo
}

// healthWindow is the health wait's context and deadline. Both end at
// the same point, failReserve before the task deadline when the budget
// is larger than that. Only waitHealthy uses it.
type healthWindow struct {
	ctx context.Context
	by  time.Time
}

// logSecrets is the clipped container_logs lists for one task.
// env is previewed. file is the registry token and secret-file pieces.
// Each list has the v1.5 caps on its own.
type logSecrets struct {
	env  []string
	file []string
}

func clipRedact(in []string) []string {
	var out []string
	total := 0
	for _, v := range in {
		n := len(v)
		if n < images.MinRedactBytes || n > images.MaxRedactBytes || strings.IndexByte(v, 0) >= 0 {
			continue
		}
		// Stop at the helper's cap. The local exact set still covers the rest.
		if len(out) >= images.MaxRedactCount || total+n > images.MaxRedactTotal {
			break
		}
		out = append(out, v)
		total += n
	}
	return out
}

func (a *agent) deployImage(ctx context.Context, task protocol.Task, req tasks.ImageReq, deadline time.Time, wait healthWindow, ex redact.Exact, secrets logSecrets) protocol.TaskResult {
	ref, err := images.Parse(req.Spec.Image)
	if err != nil {
		return a.deployResult(task, "forbidden_spec", "", nil, missingStatus(), nil, ex)
	}
	// Service rollback to the kept container's digest must swap before the
	// unchanged check. A content-only change has the same digest, so a pull
	// and deploy would report unchanged and leave the old files parked.
	// Jobs have no -prev generation.
	if task.Kind == "image_rollback" && req.Spec.Kind == "service" {
		if res, done := a.rollbackKept(ctx, task, req, wait, ex, secrets); done {
			return res
		}
	}
	pullRef := req.Spec.Image
	if task.Kind == "image_rollback" {
		pullRef = ref.Name + "@" + req.Digest
	}
	digest, code, err := a.pullImage(ctx, req, pullRef)
	if err != nil {
		return a.deployResultWhy(task, "failed", "", nil, missingStatus(), a.tailImage(ctx, req.Project, req.Entry, ex, secrets), whyHelper, ex)
	}
	if code != "" {
		return a.deployResultWhy(task, outcomeFor(code), "", nil, missingStatus(), a.tailImage(ctx, req.Project, req.Entry, ex, secrets), codeWhy(code), ex)
	}
	if task.Kind == "image_rollback" || req.Spec.Kind == "service" {
		return a.deployService(ctx, task, req, wait, digest, ex, secrets)
	}
	return a.deployJob(ctx, task, req, deadline, digest, ex, secrets)
}

// rollbackKept swaps -prev back when its digest equals the task digest
// and, when the task has env_hash, its env_hash label equals the task's.
// done is false when this rollback must pull and deploy. A status failure
// does not fall through: the kept digest is unknown, and deploying would
// hide that. force does not matter; the swap is not the unchanged short-circuit.
func (a *agent) rollbackKept(ctx context.Context, task protocol.Task, req tasks.ImageReq, wait healthWindow, ex redact.Exact, secrets logSecrets) (protocol.TaskResult, bool) {
	tail := func() []string {
		return a.tailImage(ctx, req.Project, req.Entry, ex, secrets)
	}
	resp, code, err := a.imageStatus(ctx, req.Project, req.Entry)
	if err != nil {
		return a.deployResult(task, "failed", "", nil, missingStatus(), tail(), ex), true
	}
	if code != "" {
		return a.deployResultWhy(task, outcomeFor(code), "", nil, missingStatus(), tail(), codeWhy(code), ex), true
	}
	if resp.Prev == nil || resp.Prev.Digest == nil || *resp.Prev.Digest != req.Digest {
		return protocol.TaskResult{}, false
	}
	// v1.14: with env_hash, the kept container comes back only when its
	// env matches. Otherwise pull by digest and create with the task's env.
	if req.EnvHash != "" && resp.Prev.EnvHash != req.EnvHash {
		return protocol.TaskResult{}, false
	}
	digest := *resp.Prev.Digest
	rcode, rerr := a.rollbackContainer(ctx, req.Project, req.Entry)
	if rerr != nil {
		return a.deployResult(task, "failed", digest, nil, missingStatus(), tail(), ex), true
	}
	if rcode != "" {
		return a.deployResultWhy(task, outcomeFor(rcode), digest, nil, missingStatus(), tail(), codeWhy(rcode), ex), true
	}
	w := a.waitHealthy(wait.ctx, wait.by, req, healthyNeed(task.Kind, req.Spec.HealthyAfterSec))
	if w.err != nil || w.code != "" {
		outcome := "failed"
		if w.code != "" {
			outcome = outcomeFor(w.code)
		}
		return a.deployResultWhy(task, outcome, digest, nil, w.last, tail(), codeWhy(w.code), ex), true
	}
	if !w.healthy {
		// The swapped container is the previous generation. There is no
		// older one to return to.
		return a.deployResultWhy(task, "failed", digest, nil, w.last, tail(), w.why, ex), true
	}
	return a.deployResult(task, "succeeded", digest, nil, w.last, tail(), ex), true
}

func (a *agent) deployService(ctx context.Context, task protocol.Task, req tasks.ImageReq, wait healthWindow, digest string, ex redact.Exact, secrets logSecrets) protocol.TaskResult {
	resp, code, err := a.imageStatus(ctx, req.Project, req.Entry)
	if err != nil {
		return a.deployResult(task, "failed", digest, nil, missingStatus(), a.tailImage(ctx, req.Project, req.Entry, ex, secrets), ex)
	}
	if code != "" {
		return a.deployResultWhy(task, outcomeFor(code), digest, nil, missingStatus(), a.tailImage(ctx, req.Project, req.Entry, ex, secrets), codeWhy(code), ex)
	}
	st, hash, filesHash := resp.Status, resp.SpecHash, resp.FilesHash
	same := !req.Force && st.State == "running" && st.Digest != nil && *st.Digest == digest && hash == req.SpecHash && filesHash == images.FilesHash(images.AsMount(req.Files))
	// v1.14: with env_hash, the label must match too. A container without
	// the label reads "" and counts as changed.
	if req.EnvHash != "" && resp.EnvHash != req.EnvHash {
		same = false
	}
	if same {
		ok, herr := a.unchangedHealthy(ctx, task.Kind, req)
		if herr != nil {
			return a.deployResult(task, "failed", digest, nil, st, a.tailImage(ctx, req.Project, req.Entry, ex, secrets), ex)
		}
		if ok {
			return a.deployResult(task, "unchanged", digest, nil, st, a.tailImage(ctx, req.Project, req.Entry, ex, secrets), ex)
		}
	}
	// v1.9: on_deploy_failure picks the branch for image_deploy. rollback
	// (the default) is the v1.6.1 rule below. image_rollback is unchanged.
	onFail := images.DeployFailRollback
	if task.Kind == "image_deploy" {
		onFail = req.Spec.Health().OnDeployFailure
	}
	if res, failed := a.swapContainer(ctx, task, req, resp, digest, onFail, ex, secrets); failed {
		return res
	}
	w, done := a.noDockerHealth(wait.ctx, wait.by, req)
	if !done {
		w = a.waitHealthy(wait.ctx, wait.by, req, healthyNeed(task.Kind, req.Spec.HealthyAfterSec))
	}
	if w.err != nil || w.code != "" {
		outcome := "failed"
		if w.code != "" {
			outcome = outcomeFor(w.code)
		}
		return a.deployResultWhy(task, outcome, digest, nil, w.last, a.tailImage(ctx, req.Project, req.Entry, ex, secrets), codeWhy(w.code), ex)
	}
	if w.healthy {
		return a.deployResult(task, "succeeded", digest, nil, w.last, a.tailImage(ctx, req.Project, req.Entry, ex, secrets), ex)
	}
	if onFail == images.DeployFailKeep {
		// The new container stays running; -prev stays parked.
		return a.failedAfterWait(ctx, task, req, digest, w.last, w.why, ex, secrets)
	}
	// st is the status from before container_deploy. Roll back only when
	// that container was running. Rollback Starts whatever deploy parked,
	// so an exited or other non-running container would come back up.
	// Stop the new container and leave the parked one on -prev.
	// image_rollback still rolls back. on_deploy_failure stop always stops.
	if onFail == images.DeployFailStop || (task.Kind != "image_rollback" && st.State != "running") {
		a.stopContainer(ctx, req.Project, req.Entry)
		return a.failedAfterWait(ctx, task, req, digest, w.last, w.why, ex, secrets)
	}
	// Read the failed container's log before the rollback: the rollback
	// puts the previous container on the entry's name and removes the
	// failed one, so a tail read after it shows the old version's log.
	lines := a.tailImage(ctx, req.Project, req.Entry, ex, secrets)
	rcode, rerr := a.rollbackContainer(ctx, req.Project, req.Entry)
	last := w.last
	if rerr != nil || rcode != "" {
		return a.deployResultWhy(task, "rollback_failed", digest, nil, last, lines, w.why, ex)
	}
	if again, code, err := a.imageStatus(ctx, req.Project, req.Entry); err == nil && code == "" {
		last = again.Status
	}
	return a.deployResultWhy(task, "rolled_back", digest, nil, last, lines, w.why, ex)
}

// swapContainer is container_deploy for a service. failed is true when the
// helper refused it or did not answer; res is then the task's result. pre is
// the status from before it. The helper may have stopped and parked the
// running container by then, so with on_deploy_failure rollback the previous
// container is brought back, on the same condition as after a failed health
// wait: it was running.
func (a *agent) swapContainer(ctx context.Context, task protocol.Task, req tasks.ImageReq, pre images.StatusResult, digest, onFail string, ex redact.Exact, secrets logSecrets) (res protocol.TaskResult, failed bool) {
	name, _ := images.ContainerName(req.Project, req.Entry)
	oldID := ""
	if pre.Status.State == "running" && onFail == images.DeployFailRollback {
		// Without its id the running container could not be brought back,
		// so nothing is touched when Docker does not list it.
		var ok bool
		if oldID, ok = a.runningID(ctx, name); !ok {
			return a.deployResultWhy(task, "failed", digest, nil, pre.Status, a.tailImage(ctx, req.Project, req.Entry, ex, secrets), whyHelper, ex), true
		}
	}
	a.swaps.RLock()
	defer a.swaps.RUnlock()
	if ctx.Err() != nil {
		// The agent is stopping or the time is up: do not begin a swap.
		return a.deployResultWhy(task, "failed", digest, nil, pre.Status, nil, whyHelper, ex), true
	}
	code, detail, err := a.deployContainer(ctx, req, digest)
	if err == nil && code == "" {
		return protocol.TaskResult{}, false
	}
	outcome, why := "failed", whyHelper
	if err == nil {
		outcome, why = outcomeFor(code), refusalWhy(code, detail)
	}
	// Read before a restore: after it the entry's name has the old log.
	lines := refusalLines(code, a.tailImage(ctx, req.Project, req.Entry, ex, secrets))
	st := pre.Status
	if st.State != "running" {
		return a.deployResultWhy(task, outcome, digest, nil, st, lines, why, ex), true
	}
	if oldID != "" {
		switch a.restorePrevious(ctx, req, name, oldID, code, err) {
		case swapRestored:
			outcome = "rolled_back"
		case swapLost:
			outcome = "rollback_failed"
		}
	}
	// The task's own time may be used up by now.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discoverHelperTimeout)
	defer cancel()
	if again, code, err := a.imageStatus(sctx, req.Project, req.Entry); err == nil && code == "" {
		st = again.Status
	}
	return a.deployResultWhy(task, outcome, digest, nil, st, lines, why, ex), true
}

// failedAfterWait reports outcome failed with the container's status now
// and its last log lines. It does not roll back.
func (a *agent) failedAfterWait(ctx context.Context, task protocol.Task, req tasks.ImageReq, digest string, last images.ImageStatus, why string, ex redact.Exact, secrets logSecrets) protocol.TaskResult {
	lines := a.tailImage(ctx, req.Project, req.Entry, ex, secrets)
	if again, code, err := a.imageStatus(ctx, req.Project, req.Entry); err == nil && code == "" {
		last = again.Status
	}
	return a.deployResultWhy(task, "failed", digest, nil, last, lines, why, ex)
}

func (a *agent) deployJob(ctx context.Context, task protocol.Task, req tasks.ImageReq, deadline time.Time, digest string, ex redact.Exact, secrets logSecrets) protocol.TaskResult {
	tail := func() []string {
		return a.tailImage(ctx, req.Project, req.Entry, ex, secrets)
	}
	resp, code, err := a.imageStatus(ctx, req.Project, req.Entry)
	if err != nil {
		return a.deployResult(task, "failed", digest, nil, missingStatus(), tail(), ex)
	}
	if code != "" {
		return a.deployResultWhy(task, outcomeFor(code), digest, nil, missingStatus(), tail(), codeWhy(code), ex)
	}
	st := resp.Status
	// With shared networks (v1.17 item 2) or a private port (v1.34) the
	// helper may refuse and must find the previous container still there;
	// it removes it itself after its checks.
	if st.State != "missing" && len(req.Spec.Networks) == 0 && !req.Spec.PrivatePorts() {
		code, err = a.removeContainer(ctx, req.Project, req.Entry)
		if err != nil {
			return a.deployResult(task, "failed", digest, nil, st, tail(), ex)
		}
		if code != "" {
			return a.deployResultWhy(task, outcomeFor(code), digest, nil, st, tail(), codeWhy(code), ex)
		}
	}
	var detail string
	if code, detail, err = a.deployContainer(ctx, req, digest); err != nil {
		return a.deployResult(task, "failed", digest, nil, st, tail(), ex)
	}
	if code != "" {
		return a.deployResultWhy(task, outcomeFor(code), digest, nil, st, refusalLines(code, tail()), refusalWhy(code, detail), ex)
	}
	jobDeadline := a.now().Add(time.Duration(req.Spec.TimeoutSec) * time.Second)
	if deadline.Before(jobDeadline) {
		jobDeadline = deadline
	}
	for {
		resp, code, err = a.imageStatus(ctx, req.Project, req.Entry)
		st = resp.Status
		if err != nil {
			return a.deployResult(task, "failed", digest, nil, missingStatus(), tail(), ex)
		}
		if code != "" {
			return a.deployResultWhy(task, outcomeFor(code), digest, nil, st, tail(), codeWhy(code), ex)
		}
		if st.State == "exited" {
			outcome := "failed"
			if st.ExitCode != nil && *st.ExitCode == 0 {
				outcome = "succeeded"
			}
			return a.deployResult(task, outcome, digest, st.ExitCode, st, tail(), ex)
		}
		if !a.now().Before(jobDeadline) {
			a.stopContainer(ctx, req.Project, req.Entry)
			return a.deployResult(task, "timeout", digest, nil, st, tail(), ex)
		}
		if err := a.sleep(ctx, imagePoll); err != nil {
			if !a.now().Before(jobDeadline) {
				a.stopContainer(ctx, req.Project, req.Entry)
				return a.deployResult(task, "timeout", digest, nil, st, tail(), ex)
			}
			return a.deployResult(task, "failed", digest, nil, st, tail(), ex)
		}
	}
}

// healthStop is the health wait. healthy is a container that passed.
// err or code is a status failure: the caller must not roll back.
type healthStop struct {
	healthy bool
	code    string
	err     error
	last    images.ImageStatus
	// why says why the wait was not healthy (agent-protocol v1.19); "" when
	// healthy or on err.
	why string
}

func (a *agent) waitHealthy(ctx context.Context, deadline time.Time, req tasks.ImageReq, need time.Duration) healthStop {
	if req.Spec != nil && req.Spec.Kind == "service" && req.Spec.Healthcheck != nil {
		return a.waitDocker(ctx, deadline, req)
	}
	checks := a.checksForEntry(req.Entry, hostPortsOf(req.Spec))
	if len(checks) == 0 {
		return a.waitStable(ctx, deadline, req.Project, req.Entry, need)
	}
	return a.waitProbes(ctx, deadline, req.Project, req.Entry, checks)
}

// noDockerHealth is the agent-protocol v1.28 item 2 check, run after
// container_deploy in image_deploy and in image_rollback by pull. A service
// whose on_unhealthy acts but has no healthcheck of its own relies on the
// image's HEALTHCHECK. Docker sets a health status at start whenever any
// check is configured, so a listed container with a null health has none,
// and on_unhealthy could never act: the wait fails with whyNoDockerHealth
// and on_deploy_failure applies. It polls container_list until the new
// container is listed; a list error is handled like waitDocker's. done is
// false when the check does not apply, the container has a health status,
// or the deadline passed before it was listed; the normal wait then runs.
func (a *agent) noDockerHealth(ctx context.Context, deadline time.Time, req tasks.ImageReq) (healthStop, bool) {
	spec := req.Spec
	if spec == nil || spec.Kind != "service" || spec.Healthcheck != nil || spec.Health().OnUnhealthy == images.UnhealthyNone {
		return healthStop{}, false
	}
	name, ok := images.ContainerName(req.Project, req.Entry)
	if !ok {
		return healthStop{err: errHelper}, true
	}
	for {
		if a.expired(ctx, deadline) {
			return healthStop{}, false
		}
		items, _, err := a.listContainers(ctx)
		if err != nil {
			return a.waitFail(ctx, deadline, err, missingStatus()), true
		}
		if it, found := findListed(items, name); found {
			// Docker reports health only for a running container (the
			// Status suffix), so a crashed or restarting one is left to
			// the normal wait, which names its state.
			if it.Health != nil || it.State != "running" {
				return healthStop{}, false
			}
			return healthStop{last: statusFromList(it), why: whyNoDockerHealth}, true
		}
		if err := a.sleep(ctx, imagePoll); err != nil {
			return a.waitFail(ctx, deadline, err, missingStatus()), true
		}
	}
}

// waitDocker polls container_list and container_status for the new
// container. healthy with the configured checks passing is success.
// starting and a null health keep waiting. unhealthy, a restart loop
// (restartLoop), a terminal container_status state (exited, dead, missing),
// or the deadline, is not healthy. The caller rolls
// back only when the pre-deploy container was running, and stops the new
// container for every other state. A list, status or sleep error takes
// that path only when the wait deadline passed inside that call. Any other
// error, including a parent cancel, is returned and the caller does neither.
// A status refusal code is returned like waitStable's.
func (a *agent) waitDocker(ctx context.Context, deadline time.Time, req tasks.ImageReq) healthStop {
	name, ok := images.ContainerName(req.Project, req.Entry)
	if !ok {
		return healthStop{err: errHelper}
	}
	checks := a.checksForEntry(req.Entry, hostPortsOf(req.Spec))
	last := missingStatus()
	why := whyNotHealthyInTime
	for {
		if a.expired(ctx, deadline) {
			return healthStop{last: last, why: why}
		}
		items, _, err := a.listContainers(ctx)
		if err != nil {
			return a.waitFail(ctx, deadline, err, last)
		}
		it, found := findListed(items, name)
		if found {
			last = statusFromList(it)
			if healthOf(it) == "unhealthy" {
				return healthStop{last: last, why: whyDockerUnhealthy}
			}
			if healthOf(it) == "starting" {
				why = whyDockerStarting
			}
		}
		// v1.16: container_list has no restart count, so each poll also
		// reads container_status. A restart loop or a container that has
		// stopped (restart "no" after a crash) is not healthy, whatever
		// Docker health says, as in waitStable and waitProbes.
		resp, code, err := a.imageStatus(ctx, req.Project, req.Entry)
		if err != nil {
			return a.waitFail(ctx, deadline, err, last)
		}
		if code != "" {
			return healthStop{code: code, last: last}
		}
		if terminalState(resp.Status.State) || restartLoop(resp.Status) {
			return healthStop{last: resp.Status, why: stateWhy(resp.Status)}
		}
		if found && healthOf(it) == "healthy" {
			ok, probeWhy := a.probesOK(ctx, checks)
			if ok {
				return healthStop{healthy: true, last: last}
			}
			why = probeWhy
		}
		if err := a.sleep(ctx, imagePoll); err != nil {
			return a.waitFail(ctx, deadline, err, last)
		}
	}
}

func healthOf(it images.ContainerInfo) string {
	if it.Health == nil {
		return ""
	}
	return *it.Health
}

// unchangedHealthy is the extra conjunct for a service deploy that already
// matches digest, spec_hash, and files_hash. image_rollback keeps today's
// rule. A healthcheck needs container_list health "healthy". That is one
// list call, and only from this function. A miss or a null health is not
// unchanged. A list error is returned so the caller does not deploy.
func (a *agent) unchangedHealthy(ctx context.Context, kind string, req tasks.ImageReq) (bool, error) {
	if kind == "image_rollback" || req.Spec == nil || req.Spec.Healthcheck == nil {
		return true, nil
	}
	name, ok := images.ContainerName(req.Project, req.Entry)
	if !ok {
		return false, nil
	}
	items, _, err := a.listContainers(ctx)
	if err != nil {
		return false, err
	}
	it, found := findListed(items, name)
	return found && healthOf(it) == "healthy", nil
}

func findListed(items []images.ContainerInfo, name string) (images.ContainerInfo, bool) {
	for _, it := range items {
		n := it.Name
		if strings.HasPrefix(n, "/") {
			n = n[1:]
		}
		if n == name {
			return it, true
		}
	}
	return images.ContainerInfo{}, false
}

func statusFromList(it images.ContainerInfo) images.ImageStatus {
	st := missingStatus()
	if knownState(it.State) {
		st.State = it.State
	}
	name := it.Name
	if strings.HasPrefix(name, "/") {
		name = name[1:]
	}
	if name != "" && !strings.ContainsAny(name, "\r\n\x00/") {
		st.Container = &name
	}
	if it.Digest != nil && images.ValidDigest(*it.Digest) {
		d := *it.Digest
		st.Digest = &d
	}
	seen := map[int]bool{}
	for _, p := range it.Ports {
		if p.HostPort < 1 || p.HostPort > 65535 || seen[p.HostPort] {
			continue
		}
		seen[p.HostPort] = true
		st.Ports = append(st.Ports, p.HostPort)
	}
	return st
}

func (a *agent) waitStable(ctx context.Context, deadline time.Time, project, entry string, need time.Duration) healthStop {
	var since time.Time
	watching := false
	last := missingStatus()
	for {
		if a.expired(ctx, deadline) {
			return healthStop{last: last, why: stableWhy(last, need)}
		}
		resp, code, err := a.imageStatus(ctx, project, entry)
		if err != nil {
			return a.waitFail(ctx, deadline, err, last)
		}
		if code != "" {
			return healthStop{code: code, last: last}
		}
		last = resp.Status
		if terminalState(last.State) || restartLoop(last) {
			return healthStop{last: last, why: stateWhy(last)}
		}
		if last.State == "running" {
			now := a.now()
			if !watching {
				since = now
				watching = true
			}
			if now.Sub(since) >= need {
				return healthStop{healthy: true, last: last}
			}
		} else {
			watching = false
		}
		if err := a.sleep(ctx, imagePoll); err != nil {
			return a.waitFail(ctx, deadline, err, last)
		}
	}
}

func (a *agent) waitProbes(ctx context.Context, deadline time.Time, project, entry string, checks []protocol.HealthCheck) healthStop {
	last := missingStatus()
	why := whyNotHealthyInTime
	for {
		if a.expired(ctx, deadline) {
			return healthStop{last: last, why: why}
		}
		resp, code, err := a.imageStatus(ctx, project, entry)
		if err != nil {
			return a.waitFail(ctx, deadline, err, last)
		}
		if code != "" {
			return healthStop{code: code, last: last}
		}
		last = resp.Status
		if terminalState(last.State) || restartLoop(last) {
			return healthStop{last: last, why: stateWhy(last)}
		}
		if last.State == "running" {
			ok, probeWhy := a.probesOK(ctx, checks)
			if ok {
				return healthStop{healthy: true, last: last}
			}
			why = probeWhy
		} else {
			why = whyNotRunning
		}
		if err := a.sleep(ctx, imagePoll); err != nil {
			return a.waitFail(ctx, deadline, err, last)
		}
	}
}

// probesOK runs the checks in order. The first that fails ends the round
// and names itself in why (agent-protocol v1.19).
func (a *agent) probesOK(ctx context.Context, checks []protocol.HealthCheck) (bool, string) {
	for _, c := range checks {
		res := probe.Do(ctx, probe.Spec{
			Protocol: c.Protocol, Port: c.Port, Path: c.Path,
			ExpectMin: c.ExpectStatusMin, ExpectMax: c.ExpectStatusMax,
			Timeout: 10 * time.Second,
		})
		if res.Result != "success" {
			return false, probeWhy(c, res)
		}
	}
	return true, ""
}

func (a *agent) checksForEntry(entry string, ports []int) []protocol.HealthCheck {
	a.mu.Lock()
	all := append([]protocol.HealthCheck(nil), a.configured...)
	a.mu.Unlock()
	var out []protocol.HealthCheck
	for _, c := range all {
		if c.Service != entry || (c.Protocol != "http" && c.Protocol != "tcp") || !probe.ValidPath(c.Path) {
			continue
		}
		if !portListed(ports, c.Port) {
			continue
		}
		out = append(out, c)
	}
	return out
}

func (a *agent) actionImage(ctx context.Context, task protocol.Task, req tasks.ImageReq, ex redact.Exact) protocol.TaskResult {
	verb := ""
	switch task.Kind {
	case "image_remove":
		verb = images.VerbRemove
	case "image_start":
		verb = images.VerbStart
	case "image_stop":
		verb = images.VerbStop
	case "image_restart":
		verb = images.VerbRestart
	case "image_status":
		verb = images.VerbStatus
	default:
		return a.imageRejected(task)
	}
	body := images.Encode(images.EntryRequest{Project: req.Project, Entry: req.Entry})
	if task.Kind == "image_status" {
		var resp images.StatusResult
		code, err := a.callImage(ctx, verb, body, &resp)
		if err != nil {
			return a.statusResult(task, "failed", missingStatus(), ex)
		}
		if code != "" {
			return a.statusResult(task, outcomeFor(code), missingStatus(), ex)
		}
		if !knownState(resp.Status.State) {
			return a.statusResult(task, "failed", missingStatus(), ex)
		}
		return a.statusResult(task, "succeeded", resp.Status, ex)
	}
	var resp images.ActionResult
	code, err := a.callImage(ctx, verb, body, &resp)
	if err != nil {
		return a.statusResult(task, "failed", missingStatus(), ex)
	}
	if code != "" {
		return a.statusResult(task, outcomeFor(code), missingStatus(), ex)
	}
	if !knownState(resp.Status.State) {
		return a.statusResult(task, "failed", missingStatus(), ex)
	}
	return a.statusResult(task, "succeeded", resp.Status, ex)
}

func (a *agent) logsImage(ctx context.Context, task protocol.Task, req tasks.ImageReq, ex redact.Exact) protocol.TaskResult {
	body := images.Encode(images.LogsRequest{Project: req.Project, Entry: req.Entry, Lines: req.Lines})
	var resp images.LogsResponse
	code, err := a.callImage(ctx, images.VerbLogs, body, &resp)
	name, _ := images.ContainerName(req.Project, req.Entry)
	if err != nil {
		return a.logsResult(task, "failed", name, nil, false, ex)
	}
	if code != "" {
		return a.logsResult(task, outcomeFor(code), name, nil, false, ex)
	}
	if resp.Container != "" {
		name = resp.Container
	}
	return a.logsResult(task, "succeeded", name, resp.Lines, resp.Truncated, ex)
}

func (a *agent) pullImage(ctx context.Context, req tasks.ImageReq, ref string) (string, string, error) {
	body := images.Encode(images.PullRequest{Project: req.Project, Ref: ref, RegistryAuth: req.Auth})
	var resp images.PullResponse
	code, err := a.callImage(ctx, images.VerbPull, body, &resp)
	if err != nil || code != "" {
		return "", code, err
	}
	if !images.ValidDigest(resp.Digest) {
		return "", "", errHelper
	}
	return resp.Digest, "", nil
}

// deployContainer is container_deploy. detail is the v1.21 refusal
// reason (env_conflict with its key, or host_env_file) as a fixed sentence,
// "" when the refusal had none.
func (a *agent) deployContainer(ctx context.Context, req tasks.ImageReq, digest string) (code, detail string, err error) {
	env := req.Env
	if env == nil {
		env = map[string]string{}
	}
	body := images.Encode(images.DeployRequest{
		Project: req.Project, Entry: req.Entry, Spec: *req.Spec,
		Env: env, Digest: digest, SpecHash: req.SpecHash,
		Files: images.AsMount(req.Files), EnvHash: req.EnvHash,
	})
	if len(body) > programs.FrameLimit(images.VerbDeploy) {
		zeroBytes(body)
		return "", "", errHelper
	}
	raw, err := a.call(ctx, images.VerbDeploy, body)
	zeroBytes(body)
	if err != nil {
		return "", "", err
	}
	if r := parseRefusal(raw); r.code != "" {
		a.logHelper(images.VerbDeploy, r.code)
		return r.code, detailWhy(r), nil
	}
	var id images.IDResponse
	if err := images.Decode(raw, &id); err != nil {
		a.logHelper(images.VerbDeploy, "decode")
		return "", "", err
	}
	return "", "", nil
}

func (a *agent) imageStatus(ctx context.Context, project, entry string) (images.StatusResult, string, error) {
	body := images.Encode(images.EntryRequest{Project: project, Entry: entry})
	var resp images.StatusResult
	code, err := a.callImage(ctx, images.VerbStatus, body, &resp)
	if err != nil || code != "" {
		return images.StatusResult{}, code, err
	}
	if !knownState(resp.Status.State) {
		return resp, "", errHelper
	}
	return resp, "", nil
}

// healthyNeed is the stable-running wait. A rollback whose spec has no
// healthy_after_sec (a job, or a service still at zero) waits 30s. A
// service spec of 5s stays 5s, on the pull path and on the kept-container swap.
func healthyNeed(kind string, sec int) time.Duration {
	need := time.Duration(sec) * time.Second
	if kind == "image_rollback" && need <= 0 {
		need = 30 * time.Second
	}
	return need
}

func (a *agent) removeContainer(ctx context.Context, project, entry string) (string, error) {
	body := images.Encode(images.EntryRequest{Project: project, Entry: entry})
	var resp images.ActionResult
	return a.callImage(ctx, images.VerbRemove, body, &resp)
}

func (a *agent) rollbackContainer(ctx context.Context, project, entry string) (string, error) {
	body := images.Encode(images.EntryRequest{Project: project, Entry: entry})
	var id images.IDResponse
	return a.callImage(ctx, images.VerbRollback, body, &id)
}

func (a *agent) stopContainer(ctx context.Context, project, entry string) {
	body := images.Encode(images.EntryRequest{Project: project, Entry: entry})
	var resp images.ActionResult
	_, _ = a.callImage(ctx, images.VerbStop, body, &resp)
}

func (a *agent) tailImage(ctx context.Context, project, entry string, ex redact.Exact, secrets logSecrets) []string {
	if ctx.Err() != nil {
		return []string{}
	}
	body := images.Encode(images.LogsRequest{
		Project: project, Entry: entry, Lines: tailLines,
		Redact: secrets.file, RedactEnv: secrets.env,
	})
	var resp images.LogsResponse
	code, err := a.callImage(ctx, images.VerbLogs, body, &resp)
	if err != nil || code != "" || resp.Lines == nil {
		return []string{}
	}
	lines, _ := redact.JournalTask(resp.Lines, ex)
	if len(lines) > tailLines {
		lines = append([]string(nil), lines[len(lines)-tailLines:]...)
	}
	if lines == nil {
		return []string{}
	}
	return lines
}

func (a *agent) callImage(ctx context.Context, verb string, body []byte, dest any) (string, error) {
	if len(body) > programs.FrameLimit(verb) {
		zeroBytes(body)
		return "", errHelper
	}
	raw, err := a.call(ctx, verb, body)
	zeroBytes(body)
	if err != nil {
		return "", err
	}
	if code := imageRefusal(raw); code != "" {
		a.logHelper(verb, code)
		return code, nil
	}
	if dest == nil {
		return "", nil
	}
	if err := images.Decode(raw, dest); err != nil {
		a.logHelper(verb, "decode")
		return "", err
	}
	return "", nil
}

func (a *agent) setHelperKind(kind string) {
	a.mu.Lock()
	a.helperKind = kind
	a.mu.Unlock()
}

// logHelper writes one line for a failed helper call: task kind, verb, and
// an allowlisted reason or the words transport or decode. No body.
func (a *agent) logHelper(verb, reason string) {
	a.mu.Lock()
	kind := a.helperKind
	a.mu.Unlock()
	if kind == "" || a.opt.Log == nil {
		return
	}
	a.opt.Log.Printf("bot-agent: helper kind=%s verb=%s reason=%s", quoteLog(kind), quoteLog(verb), quoteLog(reason))
}

func imageRefusal(raw []byte) string {
	return parseRefusal(raw).code
}

// imageRefusalBody is a helper refusal: a fixed code and, from v1.21
// container_deploy, a detail and an env key name.
type imageRefusalBody struct {
	code, detail, key string
}

func parseRefusal(raw []byte) imageRefusalBody {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return imageRefusalBody{}
	}
	if _, ok := m["error"]; ok && refusalKeysOnly(m) {
		var body images.ErrorBody
		if err := json.Unmarshal(raw, &body); err != nil || body.Error == "" {
			return imageRefusalBody{}
		}
		return imageRefusalBody{code: programs.FixedReason(body.Error), detail: body.Detail, key: body.Key}
	}
	rawOK, ok := m["ok"]
	if !ok {
		return imageRefusalBody{}
	}
	var passed bool
	if err := json.Unmarshal(rawOK, &passed); err != nil || passed {
		return imageRefusalBody{}
	}
	reason := ""
	if rawReason, ok := m["reason"]; ok {
		_ = json.Unmarshal(rawReason, &reason)
	}
	return imageRefusalBody{code: programs.FixedReason(reason)}
}

// refusalKeysOnly is an {"error"} object, optionally with the v1.21
// detail and key. Any other key is not a refusal.
func refusalKeysOnly(m map[string]json.RawMessage) bool {
	for k := range m {
		if k != "error" && k != "detail" && k != "key" {
			return false
		}
	}
	return true
}

func (a *agent) listContainers(ctx context.Context) ([]images.ContainerInfo, bool, error) {
	if a.opt.Helper == nil {
		return nil, false, errHelper
	}
	hctx, cancel := context.WithTimeout(ctx, discoverHelperTimeout)
	defer cancel()
	return a.listWithin(hctx)
}

// listAll is container_list on the caller's own time: a swap is rarer than
// a health poll and must not fail because a busy host lists slowly.
func (a *agent) listAll(ctx context.Context) ([]images.ContainerInfo, error) {
	items, _, err := a.listWithin(ctx)
	return items, err
}

func (a *agent) listWithin(ctx context.Context) ([]images.ContainerInfo, bool, error) {
	raw, err := a.call(ctx, images.VerbList, []byte("{}"))
	if err != nil {
		return nil, false, err
	}
	if code := imageRefusal(raw); code != "" {
		return nil, false, errHelper
	}
	var resp images.ListResponse
	if err := images.Decode(raw, &resp); err != nil {
		return nil, false, err
	}
	if resp.Items == nil {
		return []images.ContainerInfo{}, resp.Truncated, nil
	}
	return resp.Items, resp.Truncated, nil
}

func (a *agent) machineHost() string {
	a.idOnce.Do(func() {
		path := a.opt.MachineID
		if path == "" {
			path = machineIDPath
		}
		b, err := os.ReadFile(path)
		if err != nil {
			a.idMiss = true
			return
		}
		id, ok := images.HostID(string(b))
		if !ok {
			a.idMiss = true
			return
		}
		a.idLabel = id
	})
	if a.idMiss && a.policy.ImagesEnabled() && a.idLogOnce.CompareAndSwap(false, true) {
		a.opt.Log.Printf("bot-agent: machine-id unreadable; container ownership uses labels only")
	}
	return a.idLabel
}

func (a *agent) expired(ctx context.Context, deadline time.Time) bool {
	if ctx.Err() != nil {
		return true
	}
	return !a.now().Before(deadline)
}

// waitFail turns a helper or sleep error into a health stop. The task
// deadline, including one that fires inside the call, rolls back. A parent
// cancel and any other error stay on the stop so the caller does not.
func (a *agent) waitFail(ctx context.Context, deadline time.Time, err error, last images.ImageStatus) healthStop {
	if a.deadlineMiss(ctx, deadline) {
		return healthStop{last: last, why: whyNotHealthyInTime}
	}
	return healthStop{err: err, last: last}
}

// deadlineMiss is true when the task deadline has passed. DeadlineExceeded
// is that deadline even if the fake clock has not reached it. context.Canceled
// is a parent cancel and is not a deadline.
func (a *agent) deadlineMiss(ctx context.Context, deadline time.Time) bool {
	if errors.Is(ctx.Err(), context.Canceled) {
		return false
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	return !a.now().Before(deadline)
}

func outcomeFor(code string) string {
	switch code {
	case programs.ReasonImage:
		return "image_unavailable"
	case programs.ReasonConflict:
		return "conflict"
	case programs.ReasonPolicy, programs.ReasonBadSpec:
		return "forbidden_spec"
	default:
		return "failed"
	}
}

func (a *agent) deployResult(task protocol.Task, outcome, digest string, exit *int, st images.ImageStatus, lines []string, ex redact.Exact) protocol.TaskResult {
	return a.deployResultWhy(task, outcome, digest, exit, st, lines, "", ex)
}

// deployResultWhy adds reason (agent-protocol v1.19) when why is set and
// the outcome is not a success.
func (a *agent) deployResultWhy(task protocol.Task, outcome, digest string, exit *int, st images.ImageStatus, lines []string, why string, ex redact.Exact) protocol.TaskResult {
	var dig any
	if digest != "" {
		dig = digest
	}
	var code any
	if exit != nil {
		code = *exit
	}
	if lines == nil {
		lines = []string{}
	}
	fields := map[string]any{
		"outcome": outcome, "digest": dig, "exit_code": code,
		"status": normalizeStatus(st), "lines": lines,
	}
	if why != "" && outcome != "succeeded" && outcome != "unchanged" {
		fields["reason"] = why
	}
	payload := ex.Payload(fields)
	return imageTaskResult(task, outcome, payload)
}

func (a *agent) statusResult(task protocol.Task, outcome string, st images.ImageStatus, ex redact.Exact) protocol.TaskResult {
	payload := ex.Payload(map[string]any{"status": normalizeStatus(st)})
	return imageTaskResult(task, outcome, payload)
}

func (a *agent) logsResult(task protocol.Task, outcome, container string, lines []string, truncated bool, ex redact.Exact) protocol.TaskResult {
	redacted, cut := redact.JournalTask(lines, ex)
	if redacted == nil {
		redacted = []string{}
	}
	payload := ex.Payload(map[string]any{
		"container": container, "lines": redacted, "truncated": truncated || cut,
	})
	return imageTaskResult(task, outcome, payload)
}

// lockTimeout is outcome failed for a task whose timeout ended while a
// supervisor action held its entry. Nothing was sent to the helper.
func (a *agent) lockTimeout(task protocol.Task, ex redact.Exact) protocol.TaskResult {
	switch task.Kind {
	case "image_deploy", "image_rollback":
		return a.deployResult(task, "failed", "", nil, missingStatus(), nil, ex)
	case "image_logs":
		return a.logsResult(task, "failed", "", nil, false, ex)
	default:
		return a.statusResult(task, "failed", missingStatus(), ex)
	}
}

func (a *agent) imageRejected(task protocol.Task) protocol.TaskResult {
	switch task.Kind {
	case "image_logs":
		return imageTaskResult(task, "forbidden_spec", map[string]any{
			"container": "", "lines": []string{}, "truncated": false,
		})
	case "image_deploy", "image_rollback":
		return imageTaskResult(task, "forbidden_spec", map[string]any{
			"outcome": "forbidden_spec", "digest": nil, "exit_code": nil,
			"status": normalizeStatus(missingStatus()), "lines": []string{},
		})
	default:
		return imageTaskResult(task, "forbidden_spec", map[string]any{
			"status": normalizeStatus(missingStatus()),
		})
	}
}

func imageTaskResult(task protocol.Task, outcome string, payload map[string]any) protocol.TaskResult {
	res := protocol.TaskResult{
		V: protocol.Version, Type: "task_result", TaskID: task.TaskID,
		State: "failed", Payload: payload,
	}
	if outcome == "succeeded" || outcome == "unchanged" {
		res.State = "succeeded"
		return res
	}
	res.ErrorCode = protocol.Str(outcome)
	return res
}

func normalizeStatus(st images.ImageStatus) images.ImageStatus {
	if !knownState(st.State) {
		st.State = "missing"
	}
	if st.Ports == nil {
		st.Ports = []int{}
	}
	return st
}

func missingStatus() images.ImageStatus {
	return images.ImageStatus{State: "missing", Ports: []int{}}
}

func knownState(s string) bool {
	switch s {
	case "running", "exited", "created", "paused", "restarting", "dead", "missing":
		return true
	default:
		return false
	}
}

func terminalState(s string) bool {
	switch s {
	case "exited", "dead", "missing":
		return true
	default:
		return false
	}
}

// restartLoop is a container Docker has restarted in its current run, or
// is restarting now. Every health wait treats it as not healthy (v1.16).
// RestartCount is Docker's count for the current run, not for the
// container's life. A kept container that image_rollback swaps back is
// started through the API, which resets RestartCount, so restarts from
// before it was parked do not count (to be confirmed in the pi3 live check).
func restartLoop(st images.ImageStatus) bool {
	return st.RestartCount > 0 || st.State == "restarting"
}

func hostPortsOf(spec *images.ImageSpec) []int {
	if spec == nil {
		return nil
	}
	out := make([]int, 0, len(spec.Ports))
	for _, p := range spec.Ports {
		out = append(out, p.Host)
	}
	return out
}

func portListed(ports []int, port int) bool {
	for _, p := range ports {
		if p == port {
			return true
		}
	}
	return false
}

func scrubTask(spec []byte, req *tasks.ImageReq) {
	if req != nil && req.Env != nil {
		for k := range req.Env {
			req.Env[k] = ""
		}
		req.Env = nil
	}
	if req != nil && req.Auth != nil {
		req.Auth.Token = ""
		req.Auth = nil
	}
	if req != nil {
		for i := range req.Files {
			req.Files[i].Content = ""
		}
		req.Files = nil
	}
	zeroBytes(spec)
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
