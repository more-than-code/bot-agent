package run

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/more-than-code/bot-agent/internal/agent/edge"
	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

// The age limit of container logs (agent-protocol v1.44). Docker deletes a
// log only with its container, so once a day, in the project's hour, the
// agent makes a container new when its oldest line is about to pass the limit.

const (
	logAgeEvery = time.Minute
	// logMargin is how long before the limit a line counts as due: two daily
	// checks, so a failed one leaves room for another try.
	logMargin = 48 * time.Hour
	// renewHealthWait is how long a new container may take to become healthy.
	renewHealthWait = 10 * time.Minute
	// renewStable is how long a container without any health check must run.
	renewStable = 30 * time.Second
	// settleRetry is the pause before another try to end a renewal.
	settleRetry = 10 * time.Minute
	// renewCallTimeout outlasts the helper's stop grace. It is under
	// swapWaitMax, so a stopping agent waits for the call.
	renewCallTimeout = 70 * time.Second
	logLimitsFile    = "log-limits.json"
	maxLogLimitsFile = 1 << 20
	edgeLogKey       = ""
)

// logCheck is one project's daily check, or the edge's.
type logCheck struct {
	Date string `json:"date"`
	// Done is the entries that need no other look on Date.
	Done map[string]bool `json:"done"`
	// Waiting is an entry that a task held at the last look.
	Waiting string `json:"waiting"`
	// Closed is set once the check is reported.
	Closed bool   `json:"closed"`
	Entry  string `json:"entry"`
	Reason string `json:"reason"`
}

func (c *logCheck) fail(entry, reason string) {
	if c.Reason == "" {
		c.Entry, c.Reason = entry, reason
	}
}

// logState is what logLimitsFile holds. Checks and Reports are by project,
// edgeLogKey for the edge.
type logState struct {
	Limits  protocol.LogLimits                 `json:"limits"`
	Checks  map[string]*logCheck               `json:"checks"`
	Reports map[string]protocol.LogLimitReport `json:"reports"`
}

type logLimits struct {
	mu    sync.Mutex
	path  string
	state logState
	// known is set while the connected server's config has log_limits.
	known bool
	wake  wakeSignal
	// stuck is when to look again at a renewal that could not be ended. Only
	// the check's goroutine touches it.
	stuck map[string]time.Time
}

func (s *logState) limit(key string) (protocol.LogLimit, bool) {
	if key == edgeLogKey {
		if s.Limits.Edge == nil {
			return protocol.LogLimit{}, false
		}
		return *s.Limits.Edge, true
	}
	for _, p := range s.Limits.Projects {
		if p.Project == key {
			return p.LogLimit, true
		}
	}
	return protocol.LogLimit{}, false
}

// prune forgets the checks of projects without a limit.
func (s *logState) prune() {
	if s.Checks == nil {
		s.Checks = map[string]*logCheck{}
	}
	if s.Reports == nil {
		s.Reports = map[string]protocol.LogLimitReport{}
	}
	for key := range s.Checks {
		if _, ok := s.limit(key); !ok || s.Checks[key] == nil {
			delete(s.Checks, key)
		}
	}
	for key := range s.Reports {
		if _, ok := s.limit(key); !ok {
			delete(s.Reports, key)
		}
	}
}

func (a *agent) loadLogLimits() {
	a.logs.mu.Lock()
	defer a.logs.mu.Unlock()
	a.logs.path = filepath.Join(a.cfg.StateDir, logLimitsFile)
	a.logs.state = logState{}
	if b, err := os.ReadFile(a.logs.path); err == nil && len(b) <= maxLogLimitsFile {
		if json.Unmarshal(b, &a.logs.state) != nil {
			a.logs.state = logState{}
		}
	}
	a.logs.state.prune()
}

// saveLocked writes the state. Without the file the limits still hold until
// the agent restarts.
func (l *logLimits) saveLocked(logf func(string, ...any)) {
	if l.path == "" {
		return
	}
	b, err := json.Marshal(l.state)
	if err == nil {
		err = writeFileAtomic(l.path, append(b, '\n'), 0o600)
	}
	if err != nil {
		logf("bot-agent: could not save the log limits")
	}
}

// setLogLimits takes config.log_limits. A server that sends none, or no
// longer knows them, turns every limit off.
func (a *agent) setLogLimits(in *protocol.LogLimits) {
	next := protocol.LogLimits{}
	if in != nil {
		next = *in
	}
	a.logs.mu.Lock()
	defer a.logs.mu.Unlock()
	a.logs.known = in != nil
	was, _ := json.Marshal(a.logs.state.Limits)
	is, _ := json.Marshal(next)
	if bytes.Equal(was, is) {
		return
	}
	a.logs.state.Limits = next
	a.logs.state.prune()
	a.logs.saveLocked(a.opt.Log.Printf)
}

// sendLogReports sends the latest report of every limit.
func (a *agent) sendLogReports(ctx context.Context, w *writer) error {
	a.logs.mu.Lock()
	var out []protocol.LogLimitReport
	for _, r := range a.logs.state.Reports {
		out = append(out, r)
	}
	a.logs.mu.Unlock()
	slices.SortFunc(out, func(x, y protocol.LogLimitReport) int { return strings.Compare(x.Project, y.Project) })
	for _, r := range out {
		if err := w.Send(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

func (a *agent) logLimitsKnown() bool {
	a.logs.mu.Lock()
	defer a.logs.mu.Unlock()
	return a.logs.known
}

func (a *agent) keepLogLimits(ctx context.Context) {
	t := time.NewTicker(a.opt.withDefaults().LogAgeEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.logAgeOnce(ctx)
		}
	}
}

// logEntry is an entry with containers on this host. parked says that a
// renewal's or rollback's original is one of them.
type logEntry struct {
	project, entry string
	parked         bool
}

// logAgeOnce settles renewals that were cut off, then runs the daily checks
// whose hour it is. Containers are made new one after the other.
func (a *agent) logAgeOnce(ctx context.Context) {
	if a.policy.ImagesEnabled() {
		a.projectLogs(ctx)
	}
	if edgeOn(a.policy) {
		a.edgeLogs(ctx)
	}
}

func (a *agent) projectLogs(ctx context.Context) {
	// As for the supervisor: without a host label the agent cannot tell its
	// own containers from another host's.
	host := a.machineHost()
	if host == "" {
		return
	}
	items, truncated, err := a.listContainers(ctx)
	if err != nil {
		return
	}
	entries := a.logEntries(items, host)
	for _, e := range entries {
		if e.parked {
			a.settleRenewal(ctx, e)
		}
	}
	a.logs.mu.Lock()
	limits := slices.Clone(a.logs.state.Limits.Projects)
	a.logs.mu.Unlock()
	for _, l := range limits {
		check, due := a.dueCheck(l.Project, l.LogLimit)
		if !due {
			if check.Waiting != "" {
				// Its hour is over.
				check.fail(check.Waiting, protocol.LogLimitBusy)
				a.closeCheck(l.Project, l.Days, check)
			}
			continue
		}
		check.Waiting = ""
		for _, e := range entries {
			if e.project != l.Project || check.Done[e.entry] {
				continue
			}
			if ctx.Err() != nil {
				return
			}
			reason := a.checkEntryLog(ctx, e, l.Days)
			if ctx.Err() != nil {
				return
			}
			if reason == protocol.LogLimitBusy {
				check.Waiting = e.entry
				continue
			}
			check.Done[e.entry] = true
			if reason != "" {
				check.fail(e.entry, reason)
			}
			a.saveCheck(l.Project, check)
		}
		if check.Waiting != "" {
			// Another look within the hour.
			a.saveCheck(l.Project, check)
			continue
		}
		if truncated {
			check.fail("", protocol.LogLimitFailed)
		}
		a.closeCheck(l.Project, l.Days, check)
	}
}

func (a *agent) edgeLogs(ctx context.Context) {
	a.logs.mu.Lock()
	limit, ok := a.logs.state.limit(edgeLogKey)
	a.logs.mu.Unlock()
	if !ok {
		return
	}
	check, due := a.dueCheck(edgeLogKey, limit)
	if !due {
		return
	}
	reason := a.checkEdgeLog(ctx, limit.Days)
	if ctx.Err() != nil {
		return
	}
	if reason != "" {
		check.fail("", reason)
	}
	a.closeCheck(edgeLogKey, limit.Days, check)
}

// logEntries is the owned entries on this host, sorted.
func (a *agent) logEntries(items []images.ContainerInfo, host string) []logEntry {
	byKey := map[string]*logEntry{}
	for _, it := range items {
		project, entry := it.Labels[images.LabelProject], it.Labels[images.LabelEntry]
		if !images.ValidProject(project) || !images.ValidEntry(entry) || !images.OwnsLabels(it.Labels, project, entry, host) {
			continue
		}
		cur, _ := images.ContainerName(project, entry)
		prev, _ := images.PrevName(project, entry)
		parked, _ := images.ParkedName(project, entry)
		name := strings.TrimPrefix(it.Name, "/")
		if name != cur && name != prev && name != parked {
			continue
		}
		key := project + "/" + entry
		e := byKey[key]
		if e == nil {
			e = &logEntry{project: project, entry: entry}
			byKey[key] = e
		}
		e.parked = e.parked || name == parked
	}
	out := make([]logEntry, 0, len(byKey))
	for _, e := range byKey {
		out = append(out, *e)
	}
	slices.SortFunc(out, func(x, y logEntry) int {
		return strings.Compare(x.project+"/"+x.entry, y.project+"/"+y.entry)
	})
	return out
}

// dueCheck is today's check of key, and whether it is to run now: in its
// hour, in the limit's time zone, and only until it is closed. A new day
// starts a new check.
func (a *agent) dueCheck(key string, l protocol.LogLimit) (logCheck, bool) {
	zone, err := time.LoadLocation(l.TZ)
	if err != nil || l.TZ == "Local" {
		zone = time.UTC
	}
	now := a.now().In(zone)
	today := now.Format(time.DateOnly)
	out := logCheck{Date: today, Done: map[string]bool{}}
	a.logs.mu.Lock()
	defer a.logs.mu.Unlock()
	if c := a.logs.state.Checks[key]; c != nil {
		if c.Date != today {
			// Yesterday's, from the hour before midnight, is not reported yet.
			if c.Closed || c.Waiting == "" {
				return out, now.Hour() == l.Hour
			}
			return *c, false
		}
		if c.Closed {
			return logCheck{}, false
		}
		out = *c
		out.Done = make(map[string]bool, len(c.Done))
		for e := range c.Done {
			out.Done[e] = true
		}
	}
	return out, now.Hour() == l.Hour
}

// saveCheck keeps a check so far, unless the limit was turned off meanwhile.
func (a *agent) saveCheck(key string, c logCheck) {
	a.logs.mu.Lock()
	defer a.logs.mu.Unlock()
	a.storeCheckLocked(key, c)
	a.logs.saveLocked(a.opt.Log.Printf)
}

func (a *agent) storeCheckLocked(key string, c logCheck) bool {
	if _, ok := a.logs.state.limit(key); !ok {
		return false
	}
	done := make(map[string]bool, len(c.Done))
	for e := range c.Done {
		done[e] = true
	}
	c.Done = done
	a.logs.state.prune()
	a.logs.state.Checks[key] = &c
	return true
}

func (a *agent) closeCheck(key string, days int, c logCheck) {
	c.Closed = true
	r := protocol.LogLimitReport{
		V: protocol.Version, Type: "log_limit", Project: key, Days: days,
		At: protocol.FormatTime(a.now()), Result: "ok",
	}
	if c.Reason != "" {
		r.Result, r.Entry, r.Reason = "error", c.Entry, c.Reason
	}
	a.logs.mu.Lock()
	ok := a.storeCheckLocked(key, c)
	if ok {
		a.logs.state.Reports[key] = r
		a.logs.saveLocked(a.opt.Log.Printf)
	}
	a.logs.mu.Unlock()
	if ok {
		a.logs.wake.signal()
	}
	a.opt.Log.Printf("bot-agent: log limit project=%s result=%s entry=%s reason=%s", quoteLog(key), r.Result, quoteLog(r.Entry), quoteLog(r.Reason))
}

// logDue reports a log whose oldest line passes the limit within logMargin.
func (a *agent) logDue(oldest *string, days int) bool {
	if oldest == nil {
		return false
	}
	at, err := time.Parse(time.RFC3339Nano, *oldest)
	if err != nil {
		return false
	}
	return a.now().Sub(at) >= time.Duration(days)*24*time.Hour-logMargin
}

// checkEntryLog keeps the limit for one entry's containers. It returns "" when
// it holds, LogLimitBusy when a task holds the entry or its job still runs, or
// the reason it failed.
func (a *agent) checkEntryLog(ctx context.Context, e logEntry, days int) string {
	lk := a.entries.get(e.project, e.entry)
	if !lk.tryLock() {
		return protocol.LogLimitBusy
	}
	defer lk.unlock()
	age, reason := a.logAge(ctx, e)
	if reason != "" {
		return reason
	}
	if age.Unsettled {
		// settleRenewal could not end it.
		return protocol.LogLimitFailed
	}
	if (age.Parked != nil && a.logDue(age.Parked.OldestLine, days)) || (age.Prev != nil && a.logDue(age.Prev.OldestLine, days)) {
		if reason := a.entryVerb(ctx, images.VerbDropKept, e); reason != "" {
			return reason
		}
	}
	cur := age.Current
	if cur == nil || !a.logDue(cur.OldestLine, days) {
		return ""
	}
	stopped := cur.State == "exited" || cur.State == "dead" || cur.State == "created"
	if !stopped && !cur.Restarts {
		// A job that still runs: a new container would start it again.
		return protocol.LogLimitBusy
	}
	// The last lines, read before their log goes.
	lines, since := a.autoTail(ctx, e.project, e.entry)
	did := "made new"
	switch {
	case !stopped:
		reason = a.renewRunning(ctx, e)
		if ctx.Err() != nil {
			// The next start settles it.
			return ""
		}
	case cur.Restarts:
		// Stopped on purpose: it stays stopped.
		reason = a.entryVerb(ctx, images.VerbRenew, e)
	default:
		// A finished job.
		did = "removed"
		reason = a.entryVerb(ctx, images.VerbRemove, e)
	}
	a.noteLogLimit(e, days, did, reason, a.runningDigest(ctx, e), lines, since)
	return reason
}

// noteLogLimit puts the change with its last lines in the deploy history.
func (a *agent) noteLogLimit(e logEntry, days int, did, reason string, digest *string, lines []string, since string) {
	name, _ := images.ContainerName(e.project, e.entry)
	text, result := fmt.Sprintf("log limit of %d days: %s", days, did), "ok"
	if reason != "" {
		text, result = fmt.Sprintf("log limit of %d days: %s", days, logLimitText(reason)), "error"
	}
	if dropped := a.autoq.add(protocol.AutoAction{
		V: protocol.Version, Type: "auto_action", ID: uuid.NewString(),
		T: protocol.FormatTime(a.now()), Project: e.project, Entry: e.entry, Container: name,
		Action: protocol.ActionLogLimit, Reason: text, Result: result, Digest: digest, Lines: lines, Since: since,
	}); dropped != "" {
		a.opt.Log.Printf("bot-agent: drop unacked auto_action id=%s", quoteLog(dropped))
	}
}

// runningDigest is the image the entry runs now, nil when it does not run.
func (a *agent) runningDigest(ctx context.Context, e logEntry) *string {
	cctx, cancel := context.WithTimeout(ctx, actionStatusTimeout)
	defer cancel()
	resp, code, err := a.imageStatus(cctx, e.project, e.entry)
	if err != nil || code != "" || resp.Status.State != "running" {
		return nil
	}
	return validDigest(resp.Status.Digest)
}

func logLimitText(reason string) string {
	switch reason {
	case protocol.LogLimitUnhealthy:
		return "the new container did not become healthy, the old one runs again"
	case protocol.LogLimitDown:
		return "the old container could not be started again"
	case protocol.LogLimitRefused:
		return "refused on the host"
	default:
		return "Docker did not answer as expected"
	}
}

// logAge reads the ages of an entry's logs; the reason is "" on success.
func (a *agent) logAge(ctx context.Context, e logEntry) (images.LogAge, string) {
	cctx, cancel := context.WithTimeout(ctx, actionCallTimeout)
	defer cancel()
	var age images.LogAge
	code, err := a.callImage(cctx, images.VerbLogAge, entryBody(e), &age)
	return age, logLimitReason(code, err)
}

func entryBody(e logEntry) []byte {
	return images.Encode(images.EntryRequest{Project: e.project, Entry: e.entry})
}

// logLimitReason is the report's reason for a helper answer.
func logLimitReason(code string, err error) string {
	switch {
	case err != nil:
		return protocol.LogLimitFailed
	case code == "":
		return ""
	case code == programs.ReasonPolicy, code == programs.ReasonConflict, code == programs.ReasonBadSpec:
		return protocol.LogLimitRefused
	default:
		return protocol.LogLimitFailed
	}
}

// entryVerb runs one helper verb that may stop or replace a container. It
// ends on its own time, and waitSwaps waits for it.
func (a *agent) entryVerb(ctx context.Context, verb string, e logEntry) string {
	a.swaps.RLock()
	defer a.swaps.RUnlock()
	if ctx.Err() != nil {
		return protocol.LogLimitFailed
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), renewCallTimeout)
	defer cancel()
	code, err := a.callImage(cctx, verb, entryBody(e), nil)
	return logLimitReason(code, err)
}

// renewRunning makes the entry's running container new and waits until it is
// healthy. When it is not, the original runs again.
func (a *agent) renewRunning(ctx context.Context, e logEntry) string {
	if reason := a.entryVerb(ctx, images.VerbRenew, e); reason != "" {
		if !a.bringBack(ctx, e) {
			return protocol.LogLimitDown
		}
		return reason
	}
	return a.endRenewal(ctx, e)
}

// endRenewal judges a renewed container and removes one of the two. It
// changes nothing when ctx ends first.
func (a *agent) endRenewal(ctx context.Context, e logEntry) string {
	if why := a.waitRenewed(ctx, e); why != "" {
		if ctx.Err() != nil {
			return protocol.LogLimitFailed
		}
		a.opt.Log.Printf("bot-agent: renewed container not healthy project=%s entry=%s", quoteLog(e.project), quoteLog(e.entry))
		if !a.bringBack(ctx, e) {
			return protocol.LogLimitDown
		}
		return protocol.LogLimitUnhealthy
	}
	return a.entryVerb(ctx, images.VerbDropKept, e)
}

// waitRenewed waits for the new container as after a deploy: Docker's health
// and the entry's checks, or a stable run when it has neither. It returns ""
// when the container is healthy.
func (a *agent) waitRenewed(ctx context.Context, e logEntry) string {
	name, _ := images.ContainerName(e.project, e.entry)
	deadline := a.now().Add(renewHealthWait)
	var since time.Time
	for {
		if a.expired(ctx, deadline) {
			return whyNotHealthyInTime
		}
		items, _, lerr := a.listContainers(ctx)
		resp, code, serr := a.imageStatus(ctx, e.project, e.entry)
		// A read that fails is not an unhealthy app: read again.
		if lerr == nil && serr == nil && code == "" {
			st := resp.Status
			if terminalState(st.State) || st.State == "created" || restartLoop(st) {
				return stateWhy(st)
			}
			if it, found := findListed(items, name); found && st.State == "running" {
				health := healthOf(it)
				if health == "unhealthy" {
					return whyDockerUnhealthy
				}
				if since.IsZero() {
					since = a.now()
				}
				checks := a.checksForEntry(e.entry, statusFromList(it).Ports)
				ok, _ := a.probesOK(ctx, checks)
				if ok && (health == "healthy" || (health == "" && (len(checks) > 0 || a.now().Sub(since) >= renewStable))) {
					return ""
				}
			}
		}
		if a.sleep(ctx, imagePoll) != nil {
			return whyNotHealthyInTime
		}
	}
}

// bringBack makes the original run again after a renewal that failed,
// whichever step it reached. It re-reads the state before every step, so
// repeating is safe.
func (a *agent) bringBack(ctx context.Context, e logEntry) bool {
	a.swaps.RLock()
	defer a.swaps.RUnlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), renewCallTimeout)
	defer cancel()
	deadline := a.now().Add(renewCallTimeout)
	for tries := 0; tries <= restoreTries; {
		if age, reason := a.logAge(ctx, e); reason == "" {
			verb := ""
			switch {
			case age.Unsettled:
				verb = images.VerbRenewUndo
			case age.Current == nil:
				return false
			case age.Current.State != "running":
				verb = images.VerbStart
			default:
				return true
			}
			tries++
			if tries <= restoreTries {
				if code, err := a.callImage(ctx, verb, entryBody(e), nil); err == nil && code == "" {
					continue
				}
			}
		}
		if a.expired(ctx, deadline) || a.sleep(ctx, imagePoll) != nil {
			return false
		}
	}
	return false
}

// settleRenewal ends a renewal that was cut off, for example by a restart of
// the agent. Any other parked container is left to the daily check.
func (a *agent) settleRenewal(ctx context.Context, e logEntry) {
	key := e.project + "/" + e.entry
	if a.now().Before(a.logs.stuck[key]) {
		return
	}
	lk := a.entries.get(e.project, e.entry)
	if !lk.tryLock() {
		return
	}
	defer lk.unlock()
	age, reason := a.logAge(ctx, e)
	if reason != "" || !age.Unsettled {
		return
	}
	if age.Current == nil {
		if !a.bringBack(ctx, e) {
			reason = protocol.LogLimitDown
		}
	} else {
		reason = a.endRenewal(ctx, e)
	}
	if ctx.Err() != nil {
		return
	}
	if reason == protocol.LogLimitDown {
		if a.logs.stuck == nil {
			a.logs.stuck = map[string]time.Time{}
		}
		a.logs.stuck[key] = a.now().Add(settleRetry)
	}
	a.opt.Log.Printf("bot-agent: settled a renewed container project=%s entry=%s reason=%s", quoteLog(e.project), quoteLog(e.entry), quoteLog(reason))
}

// checkEdgeLog keeps the edge's limit. The edge has no deploy history, so no
// lines are saved.
func (a *agent) checkEdgeLog(ctx context.Context, days int) string {
	var age edge.LogAgeResult
	if reason := a.edgeVerb(ctx, edge.VerbLogAge, &age); reason != "" {
		return reason
	}
	if !a.logDue(age.OldestLine, days) {
		return ""
	}
	a.swaps.RLock()
	defer a.swaps.RUnlock()
	if ctx.Err() != nil {
		return protocol.LogLimitFailed
	}
	var done edge.ApplyResult
	return a.edgeVerb(context.WithoutCancel(ctx), edge.VerbRenew, &done)
}

func (a *agent) edgeVerb(ctx context.Context, verb string, dest any) string {
	cctx, cancel := context.WithTimeout(ctx, renewCallTimeout)
	defer cancel()
	raw, err := a.call(cctx, verb, []byte("{}"))
	if err != nil {
		return protocol.LogLimitFailed
	}
	if code, _, refused := edgeRefusal(raw); refused {
		a.logHelper(verb, code)
		if code == edge.ReasonDisabled || code == edge.ReasonConflict {
			return protocol.LogLimitRefused
		}
		return protocol.LogLimitFailed
	}
	if images.Decode(raw, dest) != nil {
		a.logHelper(verb, "decode")
		return protocol.LogLimitFailed
	}
	return ""
}
