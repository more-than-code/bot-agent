// Package runner is the root helper behind the bot-agent socket. The agent does not import it.
// Every verb re-reads the policy and re-runs programs.Check. Side effects go
// through Sys so tests can run as an unprivileged user.
package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/agentupgrade"
	"github.com/more-than-code/bot-agent/internal/agent/dockerusage"
	"github.com/more-than-code/bot-agent/internal/agent/edge"
	"github.com/more-than-code/bot-agent/internal/agent/hostfiles"
	"github.com/more-than-code/bot-agent/internal/agent/hostpolicy"
	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/policy"
	"github.com/more-than-code/bot-agent/internal/agent/privateaddr"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
	"github.com/more-than-code/bot-agent/internal/agent/redact"
	"github.com/more-than-code/bot-agent/internal/agent/unusedimages"
)

const maxJournalRead = 1 << 20

// Sys is the helper's effect surface. Root is the filesystem prefix for
// /etc, /var/lib, and /run; an empty root or "/" is the real host. Unit text
// still cites the production EnvironmentFile path.
type Sys struct {
	Systemctl  func(context.Context, []string) (string, error)
	Journalctl func(context.Context, []string) (string, error)
	Root       string
	Proc       string
	Sysfs      string
	Passwd     string
	Group      string
	Policy     string
	UID        func(os.FileInfo) (uint32, bool)
	Logf       func(string, ...any)
	// logVerb is Handle's verb argument, copied onto this value so a refusal
	// line can name it. It is not read from the request. A package variable
	// would race under go test -race; refuse's callers do not take a verb.
	logVerb string
	// MachineID is the host-id file. Empty means /etc/machine-id.
	// DockerSock is the Engine socket. Empty means /var/run/docker.sock.
	// Neither is taken from a request. Tests set both.
	MachineID  string
	DockerSock string
	// fileStore is the managed-file root for tests. Empty selects
	// /var/lib/bot-agent-runner/files when euid is 0, and skips the store
	// otherwise. Never read from a request or runner.toml.
	fileStore string
	// fileOwner, when set, is the uid/gid the store check expects, and the
	// owner of /etc, a host-file directory and a host file (v1.18).
	// Nil means 0:0. Tests that cannot chown to root set the current ids.
	fileOwner *fileIDs
	// fileCheck, when set, is the uid/gid a file in a slot must have.
	// Nil uses the same ids as the directory. Production leaves it nil.
	// A test sets a pair this process cannot chown to, so the per-file
	// check can fail while the store and the slot still match.
	fileCheck *fileIDs
	// edgeStore is the edge config directory for tests. Empty selects
	// /var/lib/bot-agent-runner/edge when euid is 0; edge.apply and
	// edge.status refuse otherwise. Never read from a request.
	edgeStore string
	// setLabel sets an open file's SELinux label. Nil is the kernel call;
	// only tests set it.
	setLabel func(fd int, label string) error
	// RunUnit runs /usr/bin/systemd-run with args and returns the exit
	// status; err is set when there is none.
	RunUnit func(ctx context.Context, args []string) (int, error)
	// hostFault, when set, fails a named host-file step ("dir_fsync",
	// "rollback_write", "rollback_swap"). Only tests set it.
	hostFault func(step string) error
	// execFS is the filesystem the executable check reads. Nil is the
	// host's. sleep and now replace the settle wait and the clock in tests.
	execFS policy.ExecFS
	sleep  func(context.Context, time.Duration)
	now    func() time.Time
	// envOwner replaces a host env file's uid and gid (v1.21). Nil reads
	// the stat; tests set it because they cannot chown to root.
	envOwner policy.HostEnvOwner
	// interfaces reads one network interface (v1.34). Nil is the kernel;
	// only tests set it.
	interfaces privateaddr.Lookup
}

// Handle runs one verb. in is the raw JSON object from stdin.
// The result is one JSON object and never contains env values.
func Handle(ctx context.Context, verb string, in []byte, sys Sys) []byte {
	sys.logVerb = verb
	// A console policy apply that was killed is finished first (vi4g).
	startPolicyRecovery(ctx, sys)
	// v1.20 item 5: no mutation while an upgrade runs.
	if busy := busyForUpgrade(verb, sys); busy != nil {
		return busy
	}
	if verb == hostfiles.VerbApply || verb == hostfiles.VerbStatus {
		return handleHostFile(ctx, verb, in, sys)
	}
	if verb == agentupgrade.VerbStart || verb == agentupgrade.VerbResult {
		return handleAgentUpgrade(ctx, verb, in, sys)
	}
	if verb == hostpolicy.Verb {
		return handleHostPolicy(ctx, in, sys)
	}
	if edge.IsVerb(verb) {
		return handleEdge(ctx, verb, in, sys)
	}
	if verb == dockerusage.Verb {
		return handleDockerDF(ctx, in, sys)
	}
	if verb == unusedimages.List || verb == unusedimages.Remove {
		return handleUnusedImages(ctx, verb, in, sys)
	}
	if images.IsVerb(verb) {
		return handleImage(ctx, verb, in, sys)
	}
	if verb == programs.VerbDockerCheck {
		if len(in) > programs.MaxFrame {
			return images.Encode(DockerCheck{Reason: dockerCheckBadSpec})
		}
		return doDockerCheck(ctx, in, sys)
	}
	if ctx.Err() != nil {
		return refuse(sys, programs.ReasonIO)
	}
	if !programs.KnownVerb(verb) {
		return refuse(sys, programs.ReasonVerb)
	}
	if len(in) > programs.MaxFrame {
		return refuse(sys, programs.ReasonBadSpec)
	}
	if err := ensureRuntime(sys.Root); err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	// Each connection is its own root process, so serialise the mutating verbs:
	// the max_programs count, the checks and the unit writes happen under one lock.
	// logs takes it too, so the stored spec it redacts with is not being replaced.
	if verb == "start" || verb == "restart" || verb == "stop" || verb == "logs" {
		unlock, err := lockHelper(sys.Root)
		if err != nil {
			return refuse(sys, programs.ReasonIO)
		}
		defer unlock()
	}
	// One policy snapshot, read under the lock, for the request check and the
	// restart re-check.
	pol := policy.Load(policy.Files{
		Policy: sys.Policy, Passwd: sys.Passwd, Group: sys.Group, UID: sys.UID, SkipEnvFiles: true,
	})
	if verb == "list" {
		return doList(ctx, in, pol, sys)
	}
	gate := programs.Gate{Policy: pol, Files: true}
	if verb == "start" || verb == "restart" {
		n, have, ok := countUnits(sys)
		gate.CountKnown = true
		if !ok {
			gate.Running = math.MaxInt
		} else {
			gate.Running = n
			gate.Active = have
		}
	}
	res, code := programs.Check(verbKind(verb), in, gate)
	if code != "" {
		return refuse(sys, code)
	}
	switch verb {
	case "start":
		return doStart(ctx, res, sys)
	case "stop":
		return doStop(ctx, res, sys)
	case "restart":
		return doRestart(ctx, res, pol, sys)
	case "status":
		return doStatus(ctx, res, sys)
	case "logs":
		return doLogs(ctx, res, sys)
	case "sockets":
		return doSockets(res, sys)
	default:
		return refuse(sys, programs.ReasonVerb)
	}
}

func verbKind(verb string) string {
	switch verb {
	case "start":
		return "program_start"
	case "stop":
		return "program_stop"
	case "restart":
		return "program_restart"
	case "status", "sockets":
		return "program_status"
	case "logs":
		return "program_logs"
	default:
		return ""
	}
}

func refuse(sys Sys, reason string) []byte {
	if sys.Logf != nil {
		sys.Logf("bot-agent-runner: refuse %s %s", refusalVerb(sys.logVerb), programs.FixedReason(reason))
	}
	return programs.EncodeRefusal(reason)
}

func doList(ctx context.Context, in []byte, pol policy.Policy, sys Sys) []byte {
	if !pol.Valid || !pol.Enabled {
		return refuse(sys, programs.ReasonPolicy)
	}
	if !emptyObject(in) {
		return refuse(sys, programs.ReasonBadSpec)
	}
	units, err := readOwned(sys.Root)
	if err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	out := make([]programs.UnitInfo, 0, len(units))
	for _, u := range units {
		// systemd loads /etc first. An owned /run unit behind a foreign
		// /etc file still counts for max_programs, but list must not
		// report it, and must not ask systemd about it.
		hide, err := hiddenByForeignEtc(sys.Root, u)
		if err != nil {
			return refuse(sys, programs.ReasonIO)
		}
		if hide {
			continue
		}
		st, err := isActive(ctx, sys, u.Unit)
		if err != nil {
			return refuse(sys, programs.ReasonIO)
		}
		out = append(out, programs.UnitInfo{
			Unit: u.Unit, Project: u.Project, Entry: u.Entry, ActiveState: st,
		})
	}
	return programs.EncodeList(out)
}

func emptyObject(in []byte) bool {
	if len(bytes.TrimSpace(in)) == 0 {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(in))
	dec.DisallowUnknownFields()
	var empty struct{}
	if err := dec.Decode(&empty); err != nil {
		return false
	}
	return !dec.More()
}

// countUnits counts every unit file this helper created, including inactive
// and failed ones. A unit in the set already holds its slot.
func countUnits(sys Sys) (int, map[string]bool, bool) {
	units, err := readOwned(sys.Root)
	if err != nil {
		return 0, nil, false
	}
	have := map[string]bool{}
	for _, u := range units {
		have[u.Unit] = true
	}
	return len(units), have, true
}

func doStart(ctx context.Context, res programs.Resolved, sys Sys) []byte {
	if code := fieldBreaks(res); code != "" {
		return refuse(sys, code)
	}
	loc, err := locateUnit(sys.Root, res)
	if err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	if loc.linkRefused() {
		return refuse(sys, programs.ReasonIO)
	}
	if err := guardMutable(sys.Root, res.Unit, loc); err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	if loc.blocked() {
		return refuse(sys, programs.ReasonNotOwned)
	}
	if present, err := dropInPresent(sys.Root, res.Unit); err != nil || present {
		return refuse(sys, programs.ReasonIO)
	}
	if err := writeProgramFiles(sys.Root, res, loc); err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	before, restartErr, step := reloadEnableRestart(ctx, sys, res.Unit)
	if step != "" {
		if err := discardUnit(sys, res.Unit, loc.runOurs); err != nil {
			return refuse(sys, programs.ReasonIO)
		}
		return programs.EncodeStart(failedStatus(res.Unit), false)
	}
	out, drop := finishActivation(ctx, sys, res.Unit, before, restartErr)
	if drop {
		if err := discardUnit(sys, res.Unit, loc.runOurs); err != nil {
			return refuse(sys, programs.ReasonIO)
		}
		return out
	}
	if loc.runOurs {
		if err := removeLegacy(sys.Root, res.Unit); err != nil {
			return refuse(sys, programs.ReasonIO)
		}
	}
	return out
}

func doStop(ctx context.Context, res programs.Resolved, sys Sys) []byte {
	loc, err := locateUnit(sys.Root, res)
	if err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	// Only the unit file systemd would load blocks disable. An env or spec
	// symlink is not unlinked; stop still removes the other files, reloads,
	// and returns io_error.
	if loc.linkRefused() {
		return refuse(sys, programs.ReasonIO)
	}
	if loc.blocked() {
		return refuse(sys, programs.ReasonNotOwned)
	}
	if !loc.owned() {
		return stopLeftover(res, sys)
	}
	if sys.Systemctl == nil {
		return refuse(sys, programs.ReasonIO)
	}
	if _, err := sys.Systemctl(ctx, []string{"disable", res.Unit}); err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	if _, err := sys.Systemctl(ctx, []string{"stop", res.Unit}); err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	// Keep going after one path fails. A foreign /run file is not in this
	// list. Reload anyway, then io_error if something we tried to remove
	// is still there.
	paths := ownedStopPaths(sys.Root, res.Unit, loc.runOurs)
	_ = removeRegulars(paths)
	if err := daemonReload(ctx, sys); err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	if filesLeft(paths) {
		return refuse(sys, programs.ReasonIO)
	}
	return programs.EncodeStatus(inactive(res.Unit))
}

func doRestart(ctx context.Context, res programs.Resolved, pol policy.Policy, sys Sys) []byte {
	loc, err := locateUnit(sys.Root, res)
	if err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	if loc.linkRefused() {
		return refuse(sys, programs.ReasonIO)
	}
	if err := guardMutable(sys.Root, res.Unit, loc); err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	if !loc.owned() || loc.blocked() {
		return refuse(sys, programs.ReasonNotOwned)
	}
	// The restart request names the unit only. recheckSpec resolves the stored
	// start spec; fieldBreaks runs on that Resolved before any write.
	checked, code, keep := recheckSpec(sys, res.Unit, pol)
	if code != "" {
		// v1.12 item 3: a project refusal leaves the unit installed and running.
		if keep {
			return refuse(sys, programs.ReasonPolicy)
		}
		// Policy denial stays policy_denied even when cleanup itself fails.
		_ = discardUnit(sys, res.Unit, loc.runOurs)
		return refuse(sys, programs.ReasonPolicy)
	}
	if code = fieldBreaks(checked); code != "" {
		return refuse(sys, code)
	}
	if present, err := dropInPresent(sys.Root, res.Unit); err != nil || present {
		return refuse(sys, programs.ReasonIO)
	}
	// An /etc unit stays as it was written. Both branches still reload.
	wrote := false
	if !loc.etcOurs {
		if err := writeProgramFiles(sys.Root, checked, loc); err != nil {
			return refuse(sys, programs.ReasonIO)
		}
		wrote = true
	}
	before, restartErr, step := reloadEnableRestart(ctx, sys, res.Unit)
	if step != "" {
		// Enable has not succeeded, so /run is still the running copy.
		// Reload failure: systemd never loaded the new /etc unit, so removing
		// those files is enough. Enable failure: the reload already did, so
		// reload again after the files are gone. No disable or stop.
		if wrote {
			if err := removePersistent(sys.Root, res.Unit); err != nil {
				return refuse(sys, programs.ReasonIO)
			}
			if step == "enable" {
				if err := daemonReload(ctx, sys); err != nil {
					return refuse(sys, programs.ReasonIO)
				}
			}
		}
		return programs.EncodeStart(failedStatus(res.Unit), false)
	}
	out, _ := finishActivation(ctx, sys, res.Unit, before, restartErr)
	if loc.runOurs {
		if err := removeLegacy(sys.Root, res.Unit); err != nil {
			return refuse(sys, programs.ReasonIO)
		}
	}
	return out
}

func doStatus(ctx context.Context, res programs.Resolved, sys Sys) []byte {
	if raw := ownedOrRefuse(sys, res); raw != nil {
		return raw
	}
	st, err := show(ctx, sys, res.Unit)
	if err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	return programs.EncodeStatus(st)
}

func doLogs(ctx context.Context, res programs.Resolved, sys Sys) []byte {
	if raw := ownedOrRefuse(sys, res); raw != nil {
		return raw
	}
	if sys.Journalctl == nil {
		return refuse(sys, programs.ReasonIO)
	}
	// v1.11 item 4: the stored spec's current and retired secret values, read
	// under the helper lock before journalctl runs, then the regex.
	secrets, err := storedSecrets(sys.Root, res.Unit)
	if err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	ex := redact.NewExactEnv(secrets...)
	defer ex.Clear()
	out, err := sys.Journalctl(ctx, []string{
		"-u", res.Unit, "-n", strconv.Itoa(res.Lines), "-o", "cat", "--no-pager",
	})
	if err != nil && out == "" {
		return refuse(sys, programs.ReasonIO)
	}
	// Cut at a line end so a value split by the cap is not half-printed.
	if len(out) > maxJournalRead {
		out = out[:maxJournalRead]
		if i := strings.LastIndexByte(out, '\n'); i >= 0 {
			out = out[:i+1]
		} else {
			out = ""
		}
	}
	lines, truncated := redact.JournalTask(splitLines(out), ex)
	return programs.EncodeLogs(programs.LogBatch{Lines: lines, Truncated: truncated})
}

func doSockets(res programs.Resolved, sys Sys) []byte {
	if raw := ownedOrRefuse(sys, res); raw != nil {
		return raw
	}
	proc, sysfs := sys.Proc, sys.Sysfs
	if proc == "" {
		proc = "/proc"
	}
	if sysfs == "" {
		sysfs = "/sys"
	}
	ports, user, err := mapSockets(proc, sysfs, sys.Passwd, res.Unit)
	if err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	return programs.EncodeSockets(ports, user)
}

func inactive(unit string) programs.Status {
	return programs.Status{Unit: unit, ActiveState: "inactive", SubState: "dead", Ports: []int{}}
}

func daemonReload(ctx context.Context, sys Sys) error {
	if sys.Systemctl == nil {
		return errors.New("systemctl")
	}
	_, err := sys.Systemctl(ctx, []string{"daemon-reload"})
	return err
}

// reloadEnableRestart is the systemctl order for start and for every restart:
// daemon-reload, enable, then restart. A non-empty step means that call
// failed and restart was not run.
func reloadEnableRestart(ctx context.Context, sys Sys, unit string) (before uint64, restartErr error, step string) {
	if err := daemonReload(ctx, sys); err != nil {
		return 0, nil, "reload"
	}
	if sys.Systemctl == nil {
		return 0, nil, "enable"
	}
	if _, err := sys.Systemctl(ctx, []string{"enable", unit}); err != nil {
		return 0, err, "enable"
	}
	before, _ = readMono(ctx, sys, unit)
	_, restartErr = sys.Systemctl(ctx, []string{"restart", unit})
	return before, restartErr, ""
}

// writeProgramFiles writes env, then spec, then the unit. The unit is last
// so a failure cannot replace an already-enabled unit file. A first start
// (loc.etcOurs false) removes the env and spec this call managed to write.
// An owned /etc unit is left in place, including a new env or spec that
// landed before the failure. The caller replies io_error and does not
// call systemctl.
func writeProgramFiles(root string, res programs.Resolved, loc unitLoc) error {
	preserve := loc.etcOurs
	envPath := envFile(root, res.Unit)
	specPath := specFile(root, res.Unit)
	unitPath := unitFile(root, res.Unit)
	// Read the old spec's secrets before anything is replaced (v1.11 S1).
	retired := nextRetired(root, res)
	if err := atomicWrite(envPath, []byte(renderEnv(res.Env)), 0o600); err != nil {
		return err
	}
	spec, err := recordSpec(res, retired)
	if err != nil {
		if !preserve {
			_ = removeRegular(envPath)
		}
		return err
	}
	if err := atomicWrite(specPath, spec, 0o600); err != nil {
		if !preserve {
			_ = removeRegular(envPath)
		}
		return err
	}
	if err := atomicWrite(unitPath, []byte(renderUnit(res)), 0o644); err != nil {
		if !preserve {
			_ = removeRegular(envPath)
			_ = removeRegular(specPath)
		}
		return err
	}
	return nil
}

func ownedOrRefuse(sys Sys, res programs.Resolved) []byte {
	loc, err := locateUnit(sys.Root, res)
	if err != nil {
		return refuse(sys, programs.ReasonIO)
	}
	if loc.linkRefused() {
		return refuse(sys, programs.ReasonIO)
	}
	if !loc.owned() || loc.blocked() {
		return refuse(sys, programs.ReasonNotOwned)
	}
	return nil
}

func isActive(ctx context.Context, sys Sys, unit string) (string, error) {
	if sys.Systemctl == nil {
		return "", errors.New("systemctl")
	}
	out, err := sys.Systemctl(ctx, []string{"is-active", unit})
	st := firstWord(out)
	if st == "" {
		if err != nil {
			return "", err
		}
		return "", errors.New("is-active")
	}
	return st, nil
}

// finishActivation maps a restart onto start_failed (fresh false) when
// systemctl exits non-zero or the unit did not enter active again.
// The bool tells doStart to stop the unit and remove its files.
// A show failure after a zero exit stays io_error and keeps the files.
func finishActivation(ctx context.Context, sys Sys, unit string, before uint64, restartErr error) ([]byte, bool) {
	if restartErr != nil {
		st, err := show(ctx, sys, unit)
		if err != nil {
			st = failedStatus(unit)
		}
		return programs.EncodeStart(st, false), true
	}
	after, ok := readMono(ctx, sys, unit)
	st, err := show(ctx, sys, unit)
	if err != nil {
		return refuse(sys, programs.ReasonIO), false
	}
	if !ok || after <= before {
		return programs.EncodeStart(st, false), true
	}
	return programs.EncodeStart(st, true), false
}

func failedStatus(unit string) programs.Status {
	return programs.Status{Unit: unit, ActiveState: "failed", SubState: "failed", Ports: []int{}}
}

// fieldBreaks rejects CR, LF, and NUL in the fields a unit file would quote
// as one line. Dir, Exec, and Home also reject `\`, which systemd treats as
// a line continuation. Identity and paths are policy_denied. Args and env
// are bad_spec, and a backslash there is left alone. Restart must call this
// on the re-resolved spec, not on the restart request.
func fieldBreaks(res programs.Resolved) string {
	if !safeToken(res.RunAs) || badGroup(res.Group) || pathBreaks(res.Home) || pathBreaks(res.Dir) || pathBreaks(res.Exec) {
		return programs.ReasonPolicy
	}
	for k, v := range res.Env {
		if !noBreak(k) || !noBreak(v) {
			return programs.ReasonBadSpec
		}
	}
	for _, arg := range res.Args {
		if !noBreak(arg) {
			return programs.ReasonBadSpec
		}
	}
	return ""
}

// recheckSpec runs the stored start request through the current policy.
// A missing or now-disallowed spec is policy_denied. The Resolved is what
// an upgrade restart writes; the restart request itself has no command line.
// pol is Handle's snapshot. The stored secret_keys (v1.11) go through the
// same checks; the helper-only retired_secrets key is dropped first. keep is
// true when the stored project is not allowed (v1.12 item 3): the caller
// refuses without disabling, stopping or removing the unit.
func recheckSpec(sys Sys, unit string, pol policy.Policy) (programs.Resolved, string, bool) {
	raw, err := readSpec(sys.Root, unit)
	if err != nil || len(raw) > programs.MaxFrame {
		return programs.Resolved{}, programs.ReasonPolicy, false
	}
	raw, err = withoutRetired(raw)
	if err != nil {
		return programs.Resolved{}, programs.ReasonPolicy, false
	}
	if project := storedProject(raw); project != "" && !pol.ProjectAllowed(project) {
		return programs.Resolved{}, programs.ReasonPolicy, true
	}
	checked, code := programs.Check("program_start", raw, programs.Gate{Policy: pol, Files: true})
	if code != "" || checked.Unit != unit {
		return programs.Resolved{}, programs.ReasonPolicy, false
	}
	return checked, "", false
}

// storedProject is the project slug of a stored spec, or "" when it has none.
func storedProject(raw []byte) string {
	var spec struct {
		Project string `json:"project"`
	}
	if json.Unmarshal(raw, &spec) != nil {
		return ""
	}
	return spec.Project
}

// discardUnit disables and stops a unit this call is abandoning, removes the
// persistent files and an owned /run copy, then daemon-reload. Reload runs
// after the unit file is gone. A foreign /run file is left in place.
// Disable, stop, removal, and the reload are all attempted. The first error
// comes back so a failed start does not claim start_failed when the unit
// file is still loaded or still on disk. The short context lets a cancelled
// request still reap the unit.
func discardUnit(sys Sys, unit string, runOurs bool) error {
	var first error
	note := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}
	if sys.Systemctl == nil {
		note(errors.New("systemctl"))
	} else {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := sys.Systemctl(stopCtx, []string{"disable", unit})
		note(err)
		_, err = sys.Systemctl(stopCtx, []string{"stop", unit})
		note(err)
		cancel()
	}
	note(removePersistent(sys.Root, unit))
	if runOurs {
		note(removeLegacy(sys.Root, unit))
	}
	if sys.Systemctl != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := sys.Systemctl(stopCtx, []string{"daemon-reload"})
		note(err)
		cancel()
	}
	return first
}

// stopLeftover removes a spec whose stored project and entry match, and the
// regular env next to it, when the unit file is already gone. No systemctl.
// An env with no matching spec is not owned and is left in place.
func stopLeftover(res programs.Resolved, sys Sys) []byte {
	pairs := [][2]string{
		{specFile(sys.Root, res.Unit), envFile(sys.Root, res.Unit)},
		{legacySpecFile(sys.Root, res.Unit), legacyEnvFile(sys.Root, res.Unit)},
	}
	matched := false
	left := false
	for _, pair := range pairs {
		if !specOwned(pair[0], res) {
			continue
		}
		matched = true
		if err := removeRegular(pair[0]); err != nil {
			left = true
		}
		if regularFile(pair[1]) {
			if err := removeRegular(pair[1]); err != nil {
				left = true
			}
		}
		if filesLeft([]string{pair[0]}) {
			left = true
		}
		if regularFile(pair[1]) {
			left = true
		}
	}
	if matched && left {
		return refuse(sys, programs.ReasonIO)
	}
	return programs.EncodeStatus(inactive(res.Unit))
}

// hiddenByForeignEtc is an owned unit systemd will not run because /etc
// holds some other file of the same name.
func hiddenByForeignEtc(root string, u ownedUnit) (bool, error) {
	loc, err := locateUnit(root, programs.Resolved{Unit: u.Unit, Project: u.Project, Entry: u.Entry})
	if err != nil {
		return false, err
	}
	if loc.etcLink || (loc.etcSeen && !loc.etcOurs) {
		return true, nil
	}
	return false, nil
}

func readMono(ctx context.Context, sys Sys, unit string) (uint64, bool) {
	if sys.Systemctl == nil {
		return 0, false
	}
	out, err := sys.Systemctl(ctx, []string{"show", unit, "-p", "ActiveEnterTimestampMonotonic", "--no-pager"})
	if strings.TrimSpace(out) == "" {
		if err != nil {
			return 0, false
		}
		return 0, false
	}
	val := ""
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok && k == "ActiveEnterTimestampMonotonic" {
			val = v
		}
	}
	n, err := strconv.ParseUint(val, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func show(ctx context.Context, sys Sys, unit string) (programs.Status, error) {
	if sys.Systemctl == nil {
		return programs.Status{}, errors.New("systemctl")
	}
	out, err := sys.Systemctl(ctx, []string{
		"show", unit,
		"-p", "ActiveState",
		"-p", "SubState",
		"-p", "MainPID",
		"-p", "ActiveEnterTimestampUSec",
		"--no-pager",
	})
	if strings.TrimSpace(out) == "" {
		if err != nil {
			return programs.Status{}, err
		}
		return programs.Status{}, errors.New("show")
	}
	vals := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			vals[k] = v
		}
	}
	if vals["ActiveState"] == "" {
		return programs.Status{}, errors.New("show")
	}
	st := programs.Status{
		Unit: unit, ActiveState: vals["ActiveState"], SubState: vals["SubState"], Ports: []int{},
	}
	if pid, err := strconv.Atoi(vals["MainPID"]); err == nil && pid > 0 {
		st.MainPID = &pid
	}
	if us, err := strconv.ParseInt(vals["ActiveEnterTimestampUSec"], 10, 64); err == nil && us > 0 {
		s := protocol.FormatTime(time.UnixMicro(us).UTC())
		st.StartedAt = &s
	}
	return st, nil
}

func firstWord(s string) string {
	f := strings.Fields(s)
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

func splitLines(s string) []string {
	if s == "" {
		return []string{}
	}
	parts := strings.Split(s, "\n")
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

func badGroup(s string) bool {
	return s == "root" || s == "0" || !safeToken(s)
}

func safeToken(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
		default:
			return false
		}
	}
	return true
}

func noBreak(s string) bool {
	return !strings.ContainsAny(s, "\n\r\x00")
}

func pathBreaks(s string) bool {
	return !noBreak(s) || strings.Contains(s, `\`)
}
