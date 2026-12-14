package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/hostpolicy"
	"github.com/more-than-code/bot-agent/internal/agent/policy"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
)

// Paths of the v1.22 console host policy, relative to Sys.Root.
const (
	policyStateRel = "var/lib/bot-agent-runner/policy"
	helloStateRel  = "var/lib/bot-agent"
	agentEnvRel    = "etc/bot-agent/env"
	policyLockName = "policy.lock"
	agentUnit      = "bot-agent.service"
	// RecoverFlag is `policy-run --recover`: finish a run that was killed.
	RecoverFlag = "--recover"
	// rollbackWait bounds the rollback write and restart, which run on a
	// fresh context so a SIGTERM during the hello wait still rolls back.
	rollbackWait = 60 * time.Second
)

// PolicyStateDir holds staged.toml and result.json.
func PolicyStateDir(root string) string { return joinRoot(root, policyStateRel) }

func policyStagedPath(root string) string {
	return filepath.Join(PolicyStateDir(root), "staged.toml")
}

// PolicyResultPath is result.json under root.
func PolicyResultPath(root string) string {
	return filepath.Join(PolicyStateDir(root), "result.json")
}

// policyPrevPath keeps the previous runner.toml, root only (/etc/bot-agent
// is writable by the agent's group, so it is not kept there).
func policyPrevPath(root string) string {
	return filepath.Join(PolicyStateDir(root), "runner.toml.prev")
}

// policyJournalPath exists while policy-run may have runner.toml at the
// new hash without a result: from just before the write until result.json.
func policyJournalPath(root string) string {
	return filepath.Join(PolicyStateDir(root), "journal.json")
}

// policyJournal is journal.json.
type policyJournal struct {
	BaseHash string `json:"base_hash"`
	NewHash  string `json:"new_hash"`
	Started  string `json:"started"`
}

func policyLockPath(root string) string {
	return joinRoot(root, filepath.Join("run", "bot-agent", policyLockName))
}

// policyFilePath is the runner.toml path policy-run writes: Sys.Policy, or
// the production path under root.
func (sys Sys) policyFilePath() string {
	if sys.Policy != "" {
		return sys.Policy
	}
	return joinRoot(sys.Root, "etc/bot-agent/runner.toml")
}

// handleHostPolicy serves host_policy_apply (agent-protocol v1.22 item 3).
// The checks run in the contract's order; on success the new file is
// staged under the state directory and the transient unit starts. The
// helper itself never writes /etc/bot-agent: its sandbox cannot.
func handleHostPolicy(ctx context.Context, in []byte, sys Sys) []byte {
	if len(in) > programs.MaxFrame {
		return refuse(sys, programs.ReasonBadSpec)
	}
	if ctx.Err() != nil {
		return refuse(sys, programs.ReasonIO)
	}
	pol := sys.loadHostPolicy()
	if !pol.ConsoleManaged() {
		return refuse(sys, programs.ReasonPolicy)
	}
	req, ok := hostpolicy.ParseRequest(in)
	if !ok {
		return refuse(sys, programs.ReasonBadSpec)
	}
	data, err := readSmallNoFollow(sys.policyFilePath())
	if err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	if sha256Hex(data) != req.BaseHash {
		return refuse(sys, hostpolicy.ReasonConflict)
	}
	next := policy.Rewrite(data, policy.Managed{Edge: req.Edge, Images: req.Images, Projects: req.Projects})
	if string(next) == string(data) {
		return refuse(sys, programs.ReasonBadSpec)
	}
	np := policy.FromBytes(next, sys.Passwd, sys.Group, sys.execFS)
	if !np.ConsoleManaged() {
		return refuse(sys, programs.ReasonBadSpec)
	}
	if err := ensureRuntime(sys.Root); err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	unlock, held := tryLockHelper(sys.Root)
	if !held {
		return refuse(sys, hostpolicy.ReasonBusy)
	}
	defer unlock()
	if otherLocksHeld(sys.Root) || UpgradeRunning(sys.Root) {
		return refuse(sys, hostpolicy.ReasonBusy)
	}
	active, err := unitActive(ctx, sys, hostpolicy.Unit)
	if err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	if active {
		return refuse(sys, hostpolicy.ReasonBusy)
	}
	if err := ensurePrivateDir(PolicyStateDir(sys.Root)); err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	if err := atomicWrite(policyStagedPath(sys.Root), next, 0o600); err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	if sys.RunUnit == nil {
		return refuse(sys, programs.ReasonIO)
	}
	newHash := sha256Hex(next)
	code, _, err := sys.RunUnit(ctx, PolicyUnitArgs(req.BaseHash, newHash), nil)
	if err != nil || code != 0 {
		sys.logf("bot-agent-runner: host_policy_apply systemd-run failed")
		return refuse(sys, programs.ReasonIO)
	}
	sys.logf("bot-agent-runner: host_policy_apply started")
	return hostpolicy.Encode(hostpolicy.StartReply{OK: true, State: hostpolicy.StateAccepted, NewHash: newHash})
}

// PolicyUnitArgs is the systemd-run argument vector. Both hashes are
// 64 hex characters; nothing else from the request reaches the command.
func PolicyUnitArgs(baseHash, newHash string) []string {
	return []string{
		"--unit=" + hostpolicy.Unit,
		"--collect",
		"--property=RuntimeMaxSec=" + strconv.Itoa(hostpolicy.RuntimeMax),
		"/usr/local/libexec/bot-agent-runner",
		hostpolicy.RunSubcommand,
		baseHash,
		newHash,
	}
}

// PolicyRecoverArgs starts the same unit as `policy-run --recover`.
func PolicyRecoverArgs() []string {
	return []string{
		"--unit=" + hostpolicy.Unit,
		"--collect",
		"--property=RuntimeMaxSec=" + strconv.Itoa(hostpolicy.RuntimeMax),
		"/usr/local/libexec/bot-agent-runner",
		hostpolicy.RunSubcommand,
		RecoverFlag,
	}
}

// startPolicyRecovery runs at each helper activation. A journal left by a
// policy-run that was killed (a reboot, RuntimeMaxSec), with no policy unit
// running, starts the unit in recover mode. The helper's own sandbox
// cannot write /etc/bot-agent, so the unit does the work.
func startPolicyRecovery(ctx context.Context, sys Sys) {
	if sys.RunUnit == nil || sys.Systemctl == nil {
		return
	}
	if fi, err := os.Lstat(policyJournalPath(sys.Root)); err != nil || !fi.Mode().IsRegular() {
		return
	}
	// Like host_policy_apply: no restart of bot-agent while an upgrade, a
	// deploy, an edge or a host-file change runs. The journal stays, so the
	// next activation tries again.
	if UpgradeRunning(sys.Root) || otherLocksHeld(sys.Root) {
		return
	}
	active, err := unitActive(ctx, sys, hostpolicy.Unit)
	if err != nil || active {
		return
	}
	code, _, err := sys.RunUnit(ctx, PolicyRecoverArgs(), nil)
	if err != nil || code != 0 {
		sys.logf("bot-agent-runner: policy-run recover systemd-run failed")
		return
	}
	sys.logf("bot-agent-runner: policy-run recover started")
}

// unitActive reports whether unit.service is running or changing state.
func unitActive(ctx context.Context, sys Sys, unit string) (bool, error) {
	if sys.Systemctl == nil {
		return false, errors.New("systemctl")
	}
	out, err := sys.Systemctl(ctx, []string{"is-active", unit + ".service"})
	switch firstWord(out) {
	case "inactive", "failed":
		return false, nil
	case "active", "activating", "deactivating", "reloading", "refreshing":
		return true, nil
	case "":
		if err != nil {
			return false, err
		}
		return false, errors.New("is-active")
	default:
		return true, nil
	}
}

// PolicyRun is `bot-agent-runner policy-run <base_hash> <new_hash>`
// (agent-protocol v1.22 item 4), run as root in the transient unit:
//  1. wait RestartDelay so the agent can send the accepted task result;
//  2. runner.toml must still hash to base_hash and the staged file to
//     new_hash, and the staged file must still be a valid opted-in policy,
//     else failed with changed;
//  3. keep the previous file as runner.toml.prev in the policy state
//     directory (0600), write journal.json, write the staged file as
//     runner.toml with the old file's mode less group and world write,
//     restart bot-agent;
//  4. wait up to HelloWait for the hello marker to be newer than the
//     restart; without it put the previous file back, restart again and
//     record rolled_back not_reconnected.
//
// A journal left by an earlier run is recovered first. It writes
// result.json, removes the journal and returns the result.
func PolicyRun(ctx context.Context, baseHash, newHash string, sys Sys) (hostpolicy.Result, error) {
	defer lockPolicy(sys)()
	if _, err := os.Lstat(policyJournalPath(sys.Root)); err == nil {
		_, _ = policyRecover(sys)
		if err := os.Remove(policyJournalPath(sys.Root)); err != nil {
			return failedResult(sys, hostpolicy.ReasonWrite, baseHash)
		}
	}
	res, keep := policyRun(ctx, baseHash, newHash, sys)
	return finishPolicyRun(res, keep, sys)
}

// PolicyRecover is `bot-agent-runner policy-run --recover`: if runner.toml
// is at the journal's new hash, the previous file goes back and bot-agent
// restarts (rolled_back not_reconnected); otherwise the file stays (failed
// changed). Without a journal it does nothing.
func PolicyRecover(sys Sys) (hostpolicy.Result, error) {
	defer lockPolicy(sys)()
	if _, err := os.Lstat(policyJournalPath(sys.Root)); err != nil {
		return hostpolicy.Result{}, nil
	}
	res, keep := policyRecover(sys)
	return finishPolicyRun(res, keep, sys)
}

// failedResult records failed without running the apply.
func failedResult(sys Sys, reason, hash string) (hostpolicy.Result, error) {
	sys.logf("bot-agent-runner: policy-run %s %s", hostpolicy.OutcomeFailed, reason)
	return finishPolicyRun(hostpolicy.Result{Outcome: hostpolicy.OutcomeFailed, Reason: reason, Hash: hash}, false, sys)
}

func lockPolicy(sys Sys) func() {
	lock, err := os.OpenFile(policyLockPath(sys.Root), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return func() {}
	}
	_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
	return func() { lock.Close() }
}

// finishPolicyRun writes result.json, then removes the staged file and,
// unless keepJournal (a rollback that could not write the previous file
// back, so the next activation retries it), the journal.
func finishPolicyRun(res hostpolicy.Result, keepJournal bool, sys Sys) (hostpolicy.Result, error) {
	res.At = sys.clock().UTC().Format(time.RFC3339)
	_ = os.Remove(policyStagedPath(sys.Root))
	b, _ := json.Marshal(res)
	if err := ensurePrivateDir(PolicyStateDir(sys.Root)); err != nil {
		return res, err
	}
	if err := atomicWrite(PolicyResultPath(sys.Root), b, 0o600); err != nil {
		return res, err
	}
	if keepJournal {
		return res, nil
	}
	if err := os.Remove(policyJournalPath(sys.Root)); err != nil && !os.IsNotExist(err) {
		return res, err
	}
	return res, nil
}

// policyRun reports the result and whether the journal must stay.
func policyRun(ctx context.Context, baseHash, newHash string, sys Sys) (hostpolicy.Result, bool) {
	failed := func(reason, hash string) (hostpolicy.Result, bool) {
		sys.logf("bot-agent-runner: policy-run %s %s", hostpolicy.OutcomeFailed, reason)
		return hostpolicy.Result{Outcome: hostpolicy.OutcomeFailed, Reason: reason, Hash: hash}, false
	}
	sys.pause(ctx, hostpolicy.RestartDelay)
	path := sys.policyFilePath()
	old, err := readSmallNoFollow(path)
	if err != nil || sha256Hex(old) != baseHash {
		return failed(hostpolicy.ReasonChanged, baseHash)
	}
	next, err := readSmallNoFollow(policyStagedPath(sys.Root))
	if err != nil || sha256Hex(next) != newHash {
		return failed(hostpolicy.ReasonChanged, baseHash)
	}
	if !policy.FromBytes(next, sys.Passwd, sys.Group, sys.execFS).ConsoleManaged() {
		return failed(hostpolicy.ReasonChanged, baseHash)
	}
	mode, gid := policyFileOwner(path)
	if err := ensurePrivateDir(PolicyStateDir(sys.Root)); err != nil {
		return failed(hostpolicy.ReasonWrite, baseHash)
	}
	if err := atomicWrite(policyPrevPath(sys.Root), old, 0o600); err != nil {
		return failed(hostpolicy.ReasonWrite, baseHash)
	}
	j, _ := json.Marshal(policyJournal{BaseHash: baseHash, NewHash: newHash, Started: sys.clock().UTC().Format(time.RFC3339)})
	if err := atomicWrite(policyJournalPath(sys.Root), j, 0o600); err != nil {
		return failed(hostpolicy.ReasonWrite, baseHash)
	}
	if err := atomicWriteGroup(path, next, mode, gid); err != nil {
		return failed(hostpolicy.ReasonWrite, baseHash)
	}
	started := sys.clock()
	reason := ""
	if _, err := sys.Systemctl(ctx, []string{"restart", agentUnit}); err != nil {
		reason = hostpolicy.ReasonRestart
	} else if !waitHello(ctx, sys, started) {
		reason = hostpolicy.ReasonNotReconnected
	}
	if reason == "" {
		sys.logf("bot-agent-runner: policy-run %s", hostpolicy.OutcomeSucceeded)
		return hostpolicy.Result{Outcome: hostpolicy.OutcomeSucceeded, Hash: newHash}, false
	}
	return policyRollback(sys, path, old, mode, gid, reason)
}

// policyRollback puts the previous file back and restarts, on a fresh
// context: the run's own context may already be cancelled by SIGTERM. It
// does not wait for a hello: with the server down no agent can say one.
// When the previous file cannot be written back, the result names the hash
// of the file on disk and the journal stays, so recovery retries (DD izgz).
func policyRollback(sys Sys, path string, old []byte, mode os.FileMode, gid int, reason string) (hostpolicy.Result, bool) {
	if err := atomicWriteGroup(path, old, mode, gid); err != nil {
		sys.logf("bot-agent-runner: policy-run %s %s", hostpolicy.OutcomeFailed, hostpolicy.ReasonWrite)
		hash := ""
		if cur, err := readSmallNoFollow(path); err == nil {
			hash = sha256Hex(cur)
		}
		return hostpolicy.Result{Outcome: hostpolicy.OutcomeFailed, Reason: hostpolicy.ReasonWrite, Hash: hash}, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), rollbackWait)
	defer cancel()
	base := sha256Hex(old)
	if _, err := sys.Systemctl(ctx, []string{"restart", agentUnit}); err != nil {
		sys.logf("bot-agent-runner: policy-run %s %s", hostpolicy.OutcomeFailed, hostpolicy.ReasonRestart)
		return hostpolicy.Result{Outcome: hostpolicy.OutcomeFailed, Reason: hostpolicy.ReasonRestart, Hash: base}, false
	}
	sys.logf("bot-agent-runner: policy-run %s %s", hostpolicy.OutcomeRolledBack, reason)
	return hostpolicy.Result{Outcome: hostpolicy.OutcomeRolledBack, Reason: reason, Hash: base}, false
}

// policyRecover finishes a run that left journal.json behind. It reports
// the result and whether the journal must stay.
func policyRecover(sys Sys) (hostpolicy.Result, bool) {
	changed := func(hash string) (hostpolicy.Result, bool) {
		sys.logf("bot-agent-runner: policy-run recover %s %s", hostpolicy.OutcomeFailed, hostpolicy.ReasonChanged)
		return hostpolicy.Result{Outcome: hostpolicy.OutcomeFailed, Reason: hostpolicy.ReasonChanged, Hash: hash}, false
	}
	path := sys.policyFilePath()
	cur, err := readSmallNoFollow(path)
	if err != nil {
		return changed("")
	}
	var j policyJournal
	b, err := readSmallNoFollow(policyJournalPath(sys.Root))
	if err != nil || json.Unmarshal(b, &j) != nil || !isHex64(j.BaseHash) || !isHex64(j.NewHash) {
		return changed(sha256Hex(cur))
	}
	// Already at the base hash: the previous file is back (a recover whose
	// result.json was lost, a run killed before its write, or one killed
	// between the rollback write and its restart). There is no restart here
	// (spec DD izgz item 2): in the last case bot-agent keeps the new file
	// loaded until its next restart, which the next apply or upgrade does.
	if sha256Hex(cur) == j.BaseHash {
		sys.logf("bot-agent-runner: policy-run recover %s %s", hostpolicy.OutcomeRolledBack, hostpolicy.ReasonNotReconnected)
		return hostpolicy.Result{Outcome: hostpolicy.OutcomeRolledBack, Reason: hostpolicy.ReasonNotReconnected, Hash: j.BaseHash}, false
	}
	if sha256Hex(cur) != j.NewHash {
		return changed(sha256Hex(cur))
	}
	old, err := readSmallNoFollow(policyPrevPath(sys.Root))
	if err != nil || sha256Hex(old) != j.BaseHash {
		return changed(j.NewHash)
	}
	mode, gid := policyFileOwner(path)
	return policyRollback(sys, path, old, mode, gid, hostpolicy.ReasonNotReconnected)
}

// policyFileOwner is runner.toml's permission bits less group and world
// write, and its group, so an owner's 0640 root:bot-agent stays readable to
// the agent and 0600 stays private. The owner is always root. 0644 root:root
// when it cannot be read.
func policyFileOwner(path string) (os.FileMode, int) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return 0o644, 0
	}
	gid := 0
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		gid = int(st.Gid)
	}
	return fi.Mode().Perm() &^ 0o022, gid
}

// waitHello waits up to HelloWait for the agent's hello marker to have an
// mtime after started.
func waitHello(ctx context.Context, sys Sys, started time.Time) bool {
	marker := helloMarkerPath(sys.Root)
	deadline := started.Add(hostpolicy.HelloWait)
	for {
		if fi, err := os.Lstat(marker); err == nil && fi.Mode().IsRegular() && fi.ModTime().After(started) {
			return true
		}
		if ctx.Err() != nil || !sys.clock().Before(deadline) {
			return false
		}
		sys.pause(ctx, 2*time.Second)
	}
}

// helloMarkerPath is <state dir>/last_hello, as install.sh
// hello_marker_path finds it: BOT_AGENT_STATE_DIR from /etc/bot-agent/env
// (the last assignment wins, and an empty one means the default, as with
// systemd EnvironmentFile), else /var/lib/bot-agent. A value that is
// not a plain absolute path falls back to the default. The env file is the
// agent's; a compromised agent could already touch the default marker, so
// the path it names gives it nothing new, and the marker is only Lstat'ed.
func helloMarkerPath(root string) string {
	dir := "/" + helloStateRel
	if b, err := readSmallNoFollow(joinRoot(root, agentEnvRel)); err == nil {
		if v, ok := envStateDir(b); ok {
			dir = v
		}
	}
	return joinRoot(root, filepath.Join(strings.TrimPrefix(dir, "/"), "last_hello"))
}

// envStateDir reads BOT_AGENT_STATE_DIR with install.sh's rules (the last
// assignment wins; empty is the default, as systemd gives the agent): trim
// spaces and tabs, skip blanks and comments, drop one "export ", trim the
// key, strip one pair of double quotes. A value with a backslash or a quote
// left in it, a relative path, a character outside [A-Za-z0-9._/+-] or a
// ".." segment is refused.
func envStateDir(body []byte) (string, bool) {
	val := ""
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.Trim(line, " \t\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.Trim(k, " \t") != "BOT_AGENT_STATE_DIR" {
			continue
		}
		v = strings.Trim(v, " \t")
		if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
			v = v[1 : len(v)-1]
		}
		val = v
	}
	if !stateDirOK(val) {
		return "", false
	}
	return strings.TrimSuffix(val, "/"), true
}

func stateDirOK(v string) bool {
	if !strings.HasPrefix(v, "/") || len(v) > 4096 {
		return false
	}
	for _, c := range v {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._/+-", c)) {
			return false
		}
	}
	for _, seg := range strings.Split(v, "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}
