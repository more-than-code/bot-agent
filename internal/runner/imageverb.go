package runner

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/edge"
	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/policy"
	"github.com/more-than-code/bot-agent/internal/agent/privateaddr"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
	"github.com/more-than-code/bot-agent/internal/agent/redact"
)

// handleImage runs one v1.4 verb. Refusals are {"error": code}. Program
// verbs keep the v1.3 ok/reason object. Nothing in in is sent to the Engine
// as a path, query, header, or body.
func handleImage(ctx context.Context, verb string, in []byte, sys Sys) []byte {
	if ctx.Err() != nil {
		return imgErr(sys, programs.ReasonDocker)
	}
	if len(in) > images.MaxFrame {
		return imgErr(sys, programs.ReasonBadSpec)
	}
	pol := policy.Load(policy.Files{
		Policy: sys.Policy, Passwd: sys.Passwd, Group: sys.Group, UID: sys.UID, SkipEnvFiles: true,
	})
	// container_list also serves edge discovery (agent-protocol v1.15
	// item 5), so a host with only the edge on may list.
	if !pol.ImagesEnabled() && !(verb == images.VerbList && pol.EdgeEnabled()) {
		return imgErr(sys, programs.ReasonPolicy)
	}
	switch verb {
	case images.VerbList:
		return doImageList(ctx, in, sys)
	case images.VerbPull:
		return doPull(ctx, in, pol, sys)
	case images.VerbDeploy:
		return doDeploy(ctx, in, pol, sys)
	case images.VerbRollback:
		return doRollback(ctx, in, pol, sys)
	case images.VerbRemove:
		return doRemove(ctx, in, pol, sys)
	case images.VerbStart:
		return doStartCtr(ctx, in, pol, sys)
	case images.VerbStop:
		return doStopCtr(ctx, in, pol, sys)
	case images.VerbRestart:
		return doRestartCtr(ctx, in, pol, sys)
	case images.VerbStatus:
		return doStatusCtr(ctx, in, pol, sys)
	case images.VerbLogs:
		return doLogsCtr(ctx, in, pol, sys)
	case images.VerbLogAge:
		return doLogAge(ctx, in, pol, sys)
	case images.VerbRenew:
		return doRenew(ctx, in, pol, sys)
	case images.VerbRenewUndo:
		return doRenewUndo(ctx, in, pol, sys)
	case images.VerbDropKept:
		return doDropKept(ctx, in, pol, sys)
	default:
		return imgErr(sys, programs.ReasonVerb)
	}
}

func imgErr(sys Sys, reason string) []byte {
	reason = programs.FixedReason(reason)
	if sys.Logf != nil {
		sys.Logf("bot-agent-runner: refuse %s %s", refusalVerb(sys.logVerb), reason)
	}
	return images.EncodeError(reason)
}

// refusalVerb is the verb field of a refusal line. Anything that is not a
// helper verb is "-", so the line cannot carry a path or a newline.
func refusalVerb(verb string) string {
	if programs.KnownVerb(verb) {
		return verb
	}
	return "-"
}

func engReason(err error) string {
	switch {
	case errors.Is(err, errImage):
		return programs.ReasonImage
	case errors.Is(err, errBadSpec):
		return programs.ReasonBadSpec
	case errors.Is(err, errStart):
		return programs.ReasonStartFailed
	default:
		return programs.ReasonDocker
	}
}

func checkProject(pol policy.Policy, project string) string {
	if !images.ValidProject(project) {
		return programs.ReasonBadSpec
	}
	for _, p := range pol.Projects {
		if p == project {
			return ""
		}
	}
	return programs.ReasonPolicy
}

func dockerSock(sys Sys) string {
	if sys.DockerSock != "" {
		return sys.DockerSock
	}
	return "/var/run/docker.sock"
}

func machineIDPath(sys Sys) string {
	if sys.MachineID != "" {
		return sys.MachineID
	}
	return "/etc/machine-id"
}

// readHost hashes the machine-id file. It never opens the agent credential.
func readHost(sys Sys) (string, string) {
	f, err := os.Open(machineIDPath(sys))
	if err != nil {
		return "", programs.ReasonDocker
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 257))
	if err != nil || len(b) > 256 {
		return "", programs.ReasonDocker
	}
	id, ok := images.HostID(string(b))
	if !ok {
		return "", programs.ReasonDocker
	}
	return id, ""
}

// entryLockCap bounds root-owned per-entry flock files on the /run tmpfs.
// Status and logs do not create one. Mutations do. The contract path stays
// one file per name. 512 is above max_containers (200) and still a fixed
// set. A further new name is policy_denied.
const entryLockCap = 512

var errLockCap = errors.New("entry lock cap")

// lockEntry holds the per-entry flock for the rest of the verb. The path is
// built only from a project and entry that already passed validation.
// A name that would create a file past entryLockCap returns errLockCap.
// Unlock does not remove the file: another process may still have it open.
func lockEntry(root, project, entry string) (func(), error) {
	rel, ok := images.LockPath(project, entry)
	if !ok {
		return nil, errors.New("lock")
	}
	path := joinRoot(root, strings.TrimPrefix(rel, "/"))
	unlockGate, err := lockFile(joinRoot(root, filepath.Join("run", "bot-agent", "image-lock-gate.lock")))
	if err != nil {
		return nil, err
	}
	f, err := openEntryLock(path)
	unlockGate()
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// openEntryLock runs while the gate lock is held. An existing file is reused
// and does not count against the cap.
func openEntryLock(path string) (*os.File, error) {
	if _, err := os.Stat(path); err == nil {
		return os.OpenFile(path, os.O_RDWR, 0o600)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	n, err := entryLockCount(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	if n >= entryLockCap {
		return nil, errLockCap
	}
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
}

func entryLockCount(dir string) (int, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, ent := range ents {
		name := ent.Name()
		if name == "image-count.lock" || name == "image-lock-gate.lock" {
			continue
		}
		if strings.HasPrefix(name, "image-") && strings.HasSuffix(name, ".lock") {
			n++
		}
	}
	return n, nil
}

// lockCount serialises deploys that consume max_containers. It is acquired
// before the per-entry lock and held until create returns.
func lockCount(root string) (func(), error) {
	return lockFile(joinRoot(root, filepath.Join("run", "bot-agent", "image-count.lock")))
}

func lockFile(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

func withEntry(ctx context.Context, sys Sys, project, entry string, fn func(engine, string) []byte) []byte {
	if err := ensureRuntime(sys.Root); err != nil {
		return imgErr(sys, programs.ReasonDocker)
	}
	unlock, err := lockEntry(sys.Root, project, entry)
	if errors.Is(err, errLockCap) {
		return imgErr(sys, programs.ReasonPolicy)
	}
	if err != nil {
		return imgErr(sys, programs.ReasonDocker)
	}
	defer unlock()
	if ctx.Err() != nil {
		return imgErr(sys, programs.ReasonDocker)
	}
	host, code := readHost(sys)
	if code != "" {
		return imgErr(sys, code)
	}
	return fn(newEngine(dockerSock(sys), sys.Logf), host)
}

// withRead is status and logs. Those verbs do not create the per-entry lock.
func withRead(ctx context.Context, sys Sys, fn func(engine, string) []byte) []byte {
	if err := ensureRuntime(sys.Root); err != nil {
		return imgErr(sys, programs.ReasonDocker)
	}
	if ctx.Err() != nil {
		return imgErr(sys, programs.ReasonDocker)
	}
	host, code := readHost(sys)
	if code != "" {
		return imgErr(sys, code)
	}
	return fn(newEngine(dockerSock(sys), sys.Logf), host)
}

type slot struct {
	found  bool
	id     string
	state  string
	image  string
	labels map[string]string
}

func doImageList(ctx context.Context, in []byte, sys Sys) []byte {
	if images.Decode(in, &images.ListRequest{}) != nil {
		return imgErr(sys, programs.ReasonBadSpec)
	}
	rows, err := newEngine(dockerSock(sys), sys.Logf).List(ctx)
	if err != nil {
		return imgErr(sys, engReason(err))
	}
	return images.Encode(projectRows(rows))
}

func doPull(ctx context.Context, in []byte, pol policy.Policy, sys Sys) []byte {
	var req images.PullRequest
	if images.Decode(in, &req) != nil {
		return imgErr(sys, programs.ReasonBadSpec)
	}
	if code := checkProject(pol, req.Project); code != "" {
		return imgErr(sys, code)
	}
	ref, err := images.Parse(req.Ref)
	if err != nil {
		return imgErr(sys, programs.ReasonBadSpec)
	}
	if !images.Match(ref, pol.Images) {
		return imgErr(sys, programs.ReasonPolicy)
	}
	if req.RegistryAuth != nil && badCredential(req.RegistryAuth) {
		return imgErr(sys, programs.ReasonBadSpec)
	}
	digest, id, err := newEngine(dockerSock(sys), sys.Logf).Pull(ctx, ref, req.RegistryAuth)
	if err != nil {
		return imgErr(sys, engReason(err))
	}
	return images.Encode(images.PullResponse{Digest: digest, ImageID: id})
}

func doDeploy(ctx context.Context, in []byte, pol policy.Policy, sys Sys) []byte {
	var req images.DeployRequest
	if images.Decode(in, &req) != nil {
		return imgErr(sys, programs.ReasonBadSpec)
	}
	if code := checkProject(pol, req.Project); code != "" {
		return imgErr(sys, code)
	}
	if !images.ValidEntry(req.Entry) || !images.ValidDigest(req.Digest) || !images.ValidSpecHash(req.SpecHash) {
		return imgErr(sys, programs.ReasonBadSpec)
	}
	if !envHashOK(in) {
		return imgErr(sys, programs.ReasonBadSpec)
	}
	if req.Spec.Validate() != "" || images.ResolvedEnv(req.Env) != "" || images.CheckResolved(req.Spec.Files, req.Files) != "" {
		return imgErr(sys, programs.ReasonBadSpec)
	}
	shared, code := precheckDeploy(req, pol)
	if code != "" {
		return imgErr(sys, code)
	}
	// v1.21 item 4: the host env file is read and checked again now, and
	// merged into a copy of the request env. Its values go only into the
	// create body, whose env values the engine scrubs from its log lines.
	env, hostEnvSum, refusal := hostEnvMerge(req, pol, sys)
	if refusal != nil {
		return refusal
	}
	if hostEnvSum != "" {
		defer clearMap(env)
	}
	if err := ensureRuntime(sys.Root); err != nil {
		return imgErr(sys, programs.ReasonDocker)
	}
	unlock, err := lockCount(sys.Root)
	if err != nil {
		return imgErr(sys, programs.ReasonDocker)
	}
	defer unlock()
	return withEntry(ctx, sys, req.Project, req.Entry, func(eng engine, host string) []byte {
		// v1.34: read now, before any container is stopped, parked or
		// replaced, so a refusal leaves the entry as it was.
		privateAddr := ""
		if req.Spec.PrivatePorts() {
			privateAddr = privateaddr.Resolve(pol.PrivateInterface, sys.interfaces)
			if privateAddr == "" {
				if sys.Logf != nil {
					sys.Logf("bot-agent-runner: private_interface %s is down, missing, or does not have exactly one private IPv4 address", pol.PrivateInterface)
				}
				return imgErr(sys, programs.ReasonPrivateAddress)
			}
		}
		body, code := buildCreate(req.Project, req.Entry, req.Digest, req.SpecHash, req.EnvHash, host, req.Spec, env, req.Files, pol.Images, pol.AllowPublicPorts, privateAddr, hostEnvSum, pol.CgroupnsMode())
		if code != "" {
			return imgErr(sys, code)
		}
		// v1.17: shared networks need API 1.44. Refuse before any change.
		if len(shared) > 0 {
			if code := needNetworks(ctx, sys, eng); code != "" {
				return imgErr(sys, code)
			}
		}
		// The leftover -old goes before the count, so fits no longer sees it.
		n, cur, prev, code := loadPairClearing(ctx, sys, eng, req.Project, req.Entry, host)
		if code != "" {
			return imgErr(sys, code)
		}
		// A service replaces -prev. A job does not remove -prev, so its
		// own slot is the one it replaces. A foreign -prev was already a
		// conflict.
		job := req.Spec.Kind == "job"
		replaced := prev.found
		if job {
			replaced = cur.found
		}
		if !fits(n, replaced, pol.MaxContainers) {
			return imgErr(sys, programs.ReasonPolicy)
		}
		// Shared networks go before any container is stopped, parked or
		// replaced, so a refusal leaves the entry as it was.
		if code := ensureShared(ctx, sys, eng, host, shared); code != "" {
			return imgErr(sys, code)
		}
		if job {
			return deployJob(ctx, sys, eng, req, host, body, cur)
		}
		return deployService(ctx, sys, eng, req, host, body, cur, prev)
	})
}

// precheckDeploy is the part of create that does not need the host id:
// allowlist, digest pin, public and private ports, and shared networks. It runs before
// the flock and before any Engine call. It returns the policy definitions of
// the spec's shared networks, in spec order.
func precheckDeploy(req images.DeployRequest, pol policy.Policy) ([]policy.SharedNetwork, string) {
	ref, err := images.Parse(req.Spec.Image)
	if err != nil {
		return nil, programs.ReasonBadSpec
	}
	pinned, err := images.Parse(ref.Name + "@" + req.Digest)
	if err != nil || !images.Match(ref, pol.Images) || !images.Match(pinned, pol.Images) {
		return nil, programs.ReasonPolicy
	}
	for _, p := range req.Spec.Ports {
		if p.Public && !pol.AllowPublicPorts {
			return nil, programs.ReasonPolicy
		}
	}
	// v1.34 re-check: a private port only when root named the interface.
	if req.Spec.PrivatePorts() && pol.PrivateInterface == "" {
		return nil, programs.ReasonPolicy
	}
	// v1.21 item 3 re-check: network "host" only for a listed project.
	if req.Spec.HostNetwork() && !pol.HostNetworkAllowed(req.Project) {
		return nil, programs.ReasonPolicy
	}
	// v1.13 re-check: each shared network is defined and lists the project.
	var shared []policy.SharedNetwork
	for _, name := range req.Spec.Networks {
		def, ok := pol.Network(name)
		if !ok || !pol.NetworkAllowed(name, req.Project) {
			return nil, programs.ReasonPolicy
		}
		shared = append(shared, def)
	}
	return shared, ""
}

func deployService(ctx context.Context, sys Sys, eng engine, req images.DeployRequest, host string, body []byte, cur, prev slot) []byte {
	curName, prevName, newName, ok := slotNames(req.Project, req.Entry)
	if !ok {
		return imgErr(sys, programs.ReasonBadSpec)
	}
	st, code := openEntryStore(sys, len(req.Files) > 0)
	if code != "" {
		return imgErr(sys, code)
	}
	defer closeStore(st)
	// Label check already ran. loadPairClearing has already removed an
	// owned leftover -old and its .new slot. Otherwise a bad slot stops
	// here, before any other delete and before any container is stopped.
	// Leftover cleanup is only of slots that passed that check.
	if st != nil {
		if err := st.preflight(curName, prevName, newName); err != nil {
			return imgErr(sys, storeCode(err))
		}
		if err := st.removeIfSafe(newName); err != nil {
			return imgErr(sys, storeCode(err))
		}
		if !cur.found {
			if err := st.removeIfSafe(curName); err != nil {
				return imgErr(sys, storeCode(err))
			}
		}
		if !prev.found {
			if err := st.removeIfSafe(prevName); err != nil {
				return imgErr(sys, storeCode(err))
			}
		}
		if len(req.Files) > 0 {
			if err := st.writeSlot(newName, req.Files); err != nil {
				return imgErr(sys, storeCode(err))
			}
		}
	}
	// The project network also goes before any container is stopped. A
	// name held by another network (shared network dd under project slug
	// shared-dd) is a conflict with the current container still running.
	if code := ensureNet(ctx, eng, req.Project, host); code != "" {
		return imgErr(sys, code)
	}
	if err := stopRemove(ctx, eng, prev); err != nil {
		return imgErr(sys, engReason(err))
	}
	if st != nil {
		if err := st.removeIfSafe(prevName); err != nil {
			return imgErr(sys, storeCode(err))
		}
	}
	if err := park(ctx, eng, cur, prevName); err != nil {
		// Stop or rename failed. A rename may already have moved the
		// container onto -prev; the slot is still on the current name.
		if code := matchSlot(st, eng, req.Project, req.Entry, host); code != "" {
			return imgErr(sys, code)
		}
		return imgErr(sys, engReason(err))
	}
	if st != nil {
		if err := st.rename(curName, prevName); err != nil {
			return imgErr(sys, storeCode(err))
		}
		if len(req.Files) > 0 {
			if err := st.rename(newName, curName); err != nil {
				return imgErr(sys, storeCode(err))
			}
		}
	}
	if code := ensureVols(ctx, eng, req.Project, host, req.Spec.Volumes); code != "" {
		return imgErr(sys, code)
	}
	out, code := createStart(ctx, sys, eng, req.Project, req.Entry, body)
	if code != "" {
		return imgErr(sys, code)
	}
	return out
}

func deployJob(ctx context.Context, sys Sys, eng engine, req images.DeployRequest, host string, body []byte, cur slot) []byte {
	curName, _, newName, ok := slotNames(req.Project, req.Entry)
	if !ok {
		return imgErr(sys, programs.ReasonBadSpec)
	}
	st, code := openEntryStore(sys, len(req.Files) > 0)
	if code != "" {
		return imgErr(sys, code)
	}
	defer closeStore(st)
	if st != nil {
		if err := st.preflight(curName, newName); err != nil {
			return imgErr(sys, storeCode(err))
		}
		if err := st.removeIfSafe(newName); err != nil {
			return imgErr(sys, storeCode(err))
		}
		if !cur.found {
			if err := st.removeIfSafe(curName); err != nil {
				return imgErr(sys, storeCode(err))
			}
		}
	}
	// The project network goes before the current container is stopped.
	if code := ensureNet(ctx, eng, req.Project, host); code != "" {
		return imgErr(sys, code)
	}
	if err := stopRemove(ctx, eng, cur); err != nil {
		return imgErr(sys, engReason(err))
	}
	if st != nil {
		if err := st.removeIfSafe(curName); err != nil {
			return imgErr(sys, storeCode(err))
		}
		if len(req.Files) > 0 {
			if err := st.writeSlot(curName, req.Files); err != nil {
				return imgErr(sys, storeCode(err))
			}
		}
	}
	if code := ensureVols(ctx, eng, req.Project, host, req.Spec.Volumes); code != "" {
		return imgErr(sys, code)
	}
	out, code := createStart(ctx, sys, eng, req.Project, req.Entry, body)
	if code != "" {
		return imgErr(sys, code)
	}
	return out
}

func slotNames(project, entry string) (cur, prev, fresh string, ok bool) {
	cur, ok1 := images.ContainerName(project, entry)
	prev, ok2 := images.PrevName(project, entry)
	fresh, ok3 := images.NewSlot(project, entry)
	return cur, prev, fresh, ok1 && ok2 && ok3
}

func doRollback(ctx context.Context, in []byte, pol policy.Policy, sys Sys) []byte {
	req, code := decodeEntry(in, pol)
	if code != "" {
		return imgErr(sys, code)
	}
	return withEntry(ctx, sys, req.Project, req.Entry, func(eng engine, host string) []byte {
		_, cur, prev, code := loadPairClearing(ctx, sys, eng, req.Project, req.Entry, host)
		if code != "" {
			return imgErr(sys, code)
		}
		if !prev.found {
			return imgErr(sys, programs.ReasonConflict)
		}
		if hostNetDenied(pol, req.Project, prev.labels) {
			return imgErr(sys, programs.ReasonPolicy)
		}
		if code := allowPinned(prev.image, pol.Images); code != "" {
			return imgErr(sys, code)
		}
		curName, prevName, _, ok := slotNames(req.Project, req.Entry)
		if !ok {
			return imgErr(sys, programs.ReasonBadSpec)
		}
		st, code := openEntryStore(sys, false)
		if code != "" {
			return imgErr(sys, code)
		}
		defer closeStore(st)
		// loadPairClearing has already removed an owned leftover -old and its
		// .new slot. Otherwise a bad slot refuses the rollback before the
		// current container is stopped or removed.
		if st != nil {
			if err := st.preflight(curName, prevName); err != nil {
				return imgErr(sys, storeCode(err))
			}
		}
		if isRunning(cur) {
			return rollbackRunning(ctx, sys, eng, st, req, host, cur, prev)
		}
		// Remove the current container before its slot. A failed remove
		// leaves that container on the slot it was started with.
		if err := stopRemove(ctx, eng, cur); err != nil {
			return imgErr(sys, engReason(err))
		}
		// The current slot is removed only once this call has removed the
		// container, or when there was no container and the slot is an
		// orphan. stopRemove has done one of those two.
		var moved bool
		if st != nil {
			if err := st.removeIfSafe(curName); err != nil {
				return imgErr(sys, storeCode(err))
			}
			var err error
			moved, err = st.renameMoved(prevName, curName)
			if err != nil {
				if moved {
					_ = st.rename(curName, prevName)
				}
				return imgErr(sys, storeCode(err))
			}
		}
		if err := eng.Rename(ctx, prev.id, curName); err != nil {
			// The rename may have landed before the error. The slot was
			// already moved to the current name; put it back only when
			// the container is still -prev.
			if code := matchSlot(st, eng, req.Project, req.Entry, host); code != "" {
				return imgErr(sys, code)
			}
			return imgErr(sys, engReason(err))
		}
		if err := eng.Start(ctx, prev.id); err != nil {
			// The container is on the current name and did not start.
			// Rename it back to -prev before the slot, so a failed start
			// does not leave the container on the slot's old name.
			if rerr := eng.Rename(ctx, prev.id, prevName); rerr != nil {
				if code := matchSlot(st, eng, req.Project, req.Entry, host); code != "" {
					return imgErr(sys, code)
				}
				return imgErr(sys, engReason(rerr))
			}
			if moved {
				if rerr := st.rename(curName, prevName); rerr != nil {
					return imgErr(sys, storeCode(rerr))
				}
			}
			return imgErr(sys, engReason(err))
		}
		return images.Encode(images.IDResponse{ContainerID: prev.id})
	})
}

// rollbackRunning is container_rollback when the current container is
// running (agent-protocol v1.9 rev 3). The original is parked on
// <name>-old with its files on the .new slot, not removed, until -prev has
// started. From the stop on, the steps run on finishCtx. If any step fails,
// restoreOriginal puts both containers and slots back and starts the
// original, so the rollback never leaves the entry with nothing running.
// The result is still an error when a step failed or the caller has gone.
func rollbackRunning(ctx context.Context, sys Sys, eng engine, st *store, req images.EntryRequest, host string, cur, prev slot) []byte {
	curName, prevName, newName, _ := slotNames(req.Project, req.Entry)
	oldName := curName + "-old" // loadPairClearing has removed a leftover
	if st != nil {
		if err := st.preflight(newName); err != nil {
			return imgErr(sys, storeCode(err))
		}
		if err := st.removeIfSafe(newName); err != nil {
			return imgErr(sys, storeCode(err))
		}
	}
	fctx, cancel := finishCtx(ctx)
	defer cancel()
	// Which slot moves happened, so a restore undoes exactly those.
	var curParked, prevMoved bool
	fail := func(reason string) []byte {
		// A fresh context: the stop may have used up all of fctx.
		rctx, rcancel := recoverCtx(ctx)
		defer rcancel()
		restoreOriginal(rctx, sys, eng, st, req, cur.id, prev.id, curParked, prevMoved)
		return imgErr(sys, reason)
	}
	if err := eng.Stop(fctx, cur.id); err != nil {
		return fail(engReason(err))
	}
	if err := eng.Rename(fctx, cur.id, oldName); err != nil {
		return fail(engReason(err))
	}
	if st != nil {
		var err error
		if curParked, err = st.renameMoved(curName, newName); err != nil {
			return fail(storeCode(err))
		}
		if prevMoved, err = st.renameMoved(prevName, curName); err != nil {
			return fail(storeCode(err))
		}
	}
	if err := eng.Rename(fctx, prev.id, curName); err != nil {
		return fail(engReason(err))
	}
	if err := eng.Start(fctx, prev.id); err != nil {
		return fail(engReason(err))
	}
	// -prev is up. The original and its files are no longer needed. A
	// failed remove leaves <name>-old, which the next rollback removes.
	if err := eng.Remove(fctx, cur.id); err != nil {
		logf(sys, "bot-agent-runner: rollback could not remove the old container")
	} else if st != nil {
		if err := st.removeIfSafe(newName); err != nil {
			logf(sys, "bot-agent-runner: rollback could not remove the old file slot")
		}
	}
	if ctx.Err() != nil {
		return imgErr(sys, programs.ReasonDocker)
	}
	return images.Encode(images.IDResponse{ContainerID: prev.id})
}

// restoreOriginal undoes rollbackRunning from wherever it stopped. A
// failed rename may have landed, so names come from a fresh list: -prev
// goes back to <name>-prev and the original to <name>. The original's
// files come back from the .new slot, and the original is started by id.
// The start is attempted whatever else failed.
func restoreOriginal(ctx context.Context, sys Sys, eng engine, st *store, req images.EntryRequest, curID, prevID string, curParked, prevMoved bool) {
	curName, prevName, newName, _ := slotNames(req.Project, req.Entry)
	// Without a list, both renames are tried; one that changes nothing
	// only returns an error.
	rows, err := eng.List(ctx)
	if err != nil || nameOf(rows, prevID) == curName {
		if rerr := eng.Rename(ctx, prevID, prevName); rerr != nil && err == nil {
			logf(sys, "bot-agent-runner: rollback could not rename the prev container back")
		}
	}
	if err != nil || nameOf(rows, curID) != curName {
		if rerr := eng.Rename(ctx, curID, curName); rerr != nil && err == nil {
			logf(sys, "bot-agent-runner: rollback could not rename the original container back")
		}
	}
	if st != nil {
		if prevMoved {
			if err := st.rename(curName, prevName); err != nil {
				logf(sys, "bot-agent-runner: rollback could not restore the prev file slot")
			}
		}
		if curParked {
			if err := st.rename(newName, curName); err != nil {
				logf(sys, "bot-agent-runner: rollback could not restore the current file slot")
			}
		}
	}
	if err := eng.Start(ctx, curID); err != nil {
		logf(sys, "bot-agent-runner: rollback could not restart the original container")
	}
}

func logf(sys Sys, msg string) {
	if sys.Logf != nil {
		sys.Logf("%s", msg)
	}
}

func nameOf(rows []listed, id string) string {
	for _, c := range rows {
		if c.ID == id && len(c.Names) > 0 {
			return c.Names[0]
		}
	}
	return ""
}

// doRemove clears the entry off the host: the kept -prev container, then the
// current one, each with its file slot (agent-protocol v1.35). -prev goes
// first, so a failure there leaves the current container as it was, and a
// retry finishes a removal that stopped half way.
func doRemove(ctx context.Context, in []byte, pol policy.Policy, sys Sys) []byte {
	req, code := decodeEntry(in, pol)
	if code != "" {
		return imgErr(sys, code)
	}
	return withEntry(ctx, sys, req.Project, req.Entry, func(eng engine, host string) []byte {
		_, cur, prev, code := loadPairClearing(ctx, sys, eng, req.Project, req.Entry, host)
		if code != "" {
			return imgErr(sys, code)
		}
		curName, prevName, _, ok := slotNames(req.Project, req.Entry)
		if !ok {
			return imgErr(sys, programs.ReasonBadSpec)
		}
		st, code := openEntryStore(sys, false)
		if code != "" {
			return imgErr(sys, code)
		}
		defer closeStore(st)
		if st != nil {
			if err := st.preflight(curName, prevName); err != nil {
				return imgErr(sys, storeCode(err))
			}
		}
		for _, c := range []struct {
			sl   slot
			name string
		}{{prev, prevName}, {cur, curName}} {
			if err := stopRemove(ctx, eng, c.sl); err != nil {
				return imgErr(sys, engReason(err))
			}
			if st != nil {
				if err := st.removeIfSafe(c.name); err != nil {
					return imgErr(sys, storeCode(err))
				}
			}
		}
		return encodeAction(missingStatus())
	})
}

func doStartCtr(ctx context.Context, in []byte, pol policy.Policy, sys Sys) []byte {
	return mutateOne(ctx, in, pol, sys, func(ctx context.Context, eng engine, cur slot) ([]byte, string) {
		if !cur.found {
			return encodeAction(missingStatus()), ""
		}
		// v1.21 item 7: a host-network container runs again only while
		// its project is still allowed. The label check made the project
		// label the request's.
		if hostNetDenied(pol, cur.labels[images.LabelProject], cur.labels) {
			return nil, programs.ReasonPolicy
		}
		if err := eng.Start(ctx, cur.id); err != nil {
			return nil, engReason(err)
		}
		return nil, ""
	})
}

func doStopCtr(ctx context.Context, in []byte, pol policy.Policy, sys Sys) []byte {
	return mutateOne(ctx, in, pol, sys, func(ctx context.Context, eng engine, cur slot) ([]byte, string) {
		if !cur.found {
			return encodeAction(missingStatus()), ""
		}
		if err := stopRunning(ctx, eng, cur); err != nil {
			return nil, engReason(err)
		}
		return nil, ""
	})
}

func doRestartCtr(ctx context.Context, in []byte, pol policy.Policy, sys Sys) []byte {
	return mutateOne(ctx, in, pol, sys, func(ctx context.Context, eng engine, cur slot) ([]byte, string) {
		if !cur.found {
			return encodeAction(missingStatus()), ""
		}
		// v1.21 item 7: a host-network container runs again only while
		// its project is still allowed. The label check made the project
		// label the request's.
		if hostNetDenied(pol, cur.labels[images.LabelProject], cur.labels) {
			return nil, programs.ReasonPolicy
		}
		// v1.9 rev 3: once the stop is issued, the start follows on its own
		// bounded context even if the caller has gone. Starting a container
		// that is still running is a no-op, so a failed stop starts it too.
		fctx, cancel := finishCtx(ctx)
		defer cancel()
		stopErr := stopRunning(fctx, eng, cur)
		// A fresh context: the stop may have used up all of fctx.
		rctx, rcancel := recoverCtx(ctx)
		defer rcancel()
		if err := eng.Start(rctx, cur.id); err != nil {
			return nil, engReason(err)
		}
		if stopErr != nil {
			return nil, engReason(stopErr)
		}
		if ctx.Err() != nil {
			return nil, programs.ReasonDocker
		}
		return nil, ""
	})
}

func doStatusCtr(ctx context.Context, in []byte, pol policy.Policy, sys Sys) []byte {
	req, code := decodeEntry(in, pol)
	if code != "" {
		return imgErr(sys, code)
	}
	return withRead(ctx, sys, func(eng engine, host string) []byte {
		_, cur, prev, code := loadPair(ctx, eng, req.Project, req.Entry, host)
		if code != "" {
			return imgErr(sys, code)
		}
		// v1.21 item 4: env_hash holds only while the host env file the
		// container was created with is the entry's file now.
		hostSum, hostOK := hostEnvCurrent(pol, sys, req.Project, req.Entry)
		// List row only. Inspect of -prev would also return env and mounts.
		view := prevView(prev)
		if view != nil {
			view.EnvHash = envHashFor(prev.labels, hostSum, hostOK)
		}
		if !cur.found {
			return images.Encode(images.StatusResult{Status: missingStatus(), Prev: view})
		}
		st, labels, code := inspectStatus(ctx, eng, cur.id)
		if code != "" {
			return imgErr(sys, code)
		}
		return images.Encode(images.StatusResult{Status: st, SpecHash: specHashOf(labels), FilesHash: filesHashOf(labels), EnvHash: envHashFor(labels, hostSum, hostOK), Prev: view})
	})
}

// prevView is the labels of the -prev container. A missing container is a
// JSON null, not an empty object.
func prevView(s slot) *images.PrevView {
	if !s.found {
		return nil
	}
	return &images.PrevView{
		Digest:    repoDigest(s.image),
		SpecHash:  specHashOf(s.labels),
		FilesHash: filesHashOf(s.labels),
		EnvHash:   envHashOf(s.labels),
	}
}

func doLogsCtr(ctx context.Context, in []byte, pol policy.Policy, sys Sys) []byte {
	var req images.LogsRequest
	if images.Decode(in, &req) != nil || !images.ValidEntry(req.Entry) || req.Lines < 1 || req.Lines > 2000 || !images.ValidRedact(req.Redact) || !images.ValidRedact(req.RedactEnv) {
		return imgErr(sys, programs.ReasonBadSpec)
	}
	if code := checkProject(pol, req.Project); code != "" {
		return imgErr(sys, code)
	}
	name, ok := images.ContainerName(req.Project, req.Entry)
	if !ok {
		return imgErr(sys, programs.ReasonBadSpec)
	}
	return withRead(ctx, sys, func(eng engine, host string) []byte {
		_, cur, _, code := loadPair(ctx, eng, req.Project, req.Entry, host)
		if code != "" {
			return imgErr(sys, code)
		}
		if !cur.found {
			return images.Encode(images.LogsResponse{Container: name, Lines: []string{}, Truncated: false})
		}
		raw, cutRead, err := eng.Logs(ctx, cur.id, req.Lines)
		if err != nil {
			return imgErr(sys, engReason(err))
		}
		text, cutDemux := demux(raw)
		// v1.21 items 4 and 7: the entry's host env values are redacted
		// too (the agent never has them), and the lines are withheld when
		// the file no longer matches the container's.
		hostVals, withhold := hostEnvLogs(pol, sys, req.Project, req.Entry, cur.labels)
		if withhold {
			return images.Encode(images.LogsResponse{Container: name, Lines: []string{withheldLine}, Truncated: false})
		}
		ex := redact.Merge(redact.NewExact(append(hostVals, req.Redact...)...), redact.NewExactEnv(req.RedactEnv...))
		for i := range hostVals {
			hostVals[i] = ""
		}
		lines, cutJournal := redact.JournalTask(splitLines(text), ex)
		ex.Clear()
		if lines == nil {
			lines = []string{}
		}
		return images.Encode(images.LogsResponse{Container: name, Lines: lines, Truncated: cutRead || cutDemux || cutJournal})
	})
}

// mutateOne is start, stop, and restart: label-check both names, run op,
// then project the container. A missing name is state "missing", not conflict.
type slotOp func(context.Context, engine, slot) ([]byte, string)

func mutateOne(ctx context.Context, in []byte, pol policy.Policy, sys Sys, op slotOp) []byte {
	req, code := decodeEntry(in, pol)
	if code != "" {
		return imgErr(sys, code)
	}
	return withEntry(ctx, sys, req.Project, req.Entry, func(eng engine, host string) []byte {
		_, cur, _, code := loadPair(ctx, eng, req.Project, req.Entry, host)
		if code != "" {
			return imgErr(sys, code)
		}
		if out, code := op(ctx, eng, cur); code != "" {
			return imgErr(sys, code)
		} else if out != nil {
			return out
		}
		if !cur.found {
			return encodeAction(missingStatus())
		}
		st, _, code := inspectStatus(ctx, eng, cur.id)
		if code != "" {
			return imgErr(sys, code)
		}
		return encodeAction(st)
	})
}

func decodeEntry(in []byte, pol policy.Policy) (images.EntryRequest, string) {
	var req images.EntryRequest
	if images.Decode(in, &req) != nil || !images.ValidEntry(req.Entry) {
		return req, programs.ReasonBadSpec
	}
	if code := checkProject(pol, req.Project); code != "" {
		return req, code
	}
	return req, ""
}

// fits reports whether creating one container stays within max. removeOne
// is the owned container this verb deletes before that create.
func fits(n int, removeOne bool, max int) bool {
	if removeOne {
		n--
	}
	return n+1 <= max
}

func loadPair(ctx context.Context, eng engine, project, entry, host string) (int, slot, slot, string) {
	rows, err := eng.List(ctx)
	if err != nil {
		return 0, slot{}, slot{}, engReason(err)
	}
	return pairFrom(rows, project, entry, host)
}

// loadPairClearing is loadPair for deploy, rollback and remove. From the
// same list it first removes a leftover <name>-old that this host's helper
// owns for the entry, with its .new file slot (agent-protocol v1.9 rev 3b),
// and leaves it out of the count, so it frees its max_containers slot. A
// container on that name with other labels is a conflict and is not touched.
func loadPairClearing(ctx context.Context, sys Sys, eng engine, project, entry, host string) (int, slot, slot, string) {
	rows, err := eng.List(ctx)
	if err != nil {
		return 0, slot{}, slot{}, engReason(err)
	}
	curName, _, newName, ok := slotNames(project, entry)
	if !ok {
		return 0, slot{}, slot{}, programs.ReasonBadSpec
	}
	old, code := take(rows, curName+"-old", project, entry, host)
	if code != "" {
		return 0, slot{}, slot{}, code
	}
	if old.found {
		if err := stopRemove(ctx, eng, old); err != nil {
			return 0, slot{}, slot{}, engReason(err)
		}
		if code := removeSlot(sys, newName); code != "" {
			return 0, slot{}, slot{}, code
		}
		kept := rows[:0:0]
		for _, c := range rows {
			if c.ID != old.id {
				kept = append(kept, c)
			}
		}
		rows = kept
	}
	return pairFrom(rows, project, entry, host)
}

func removeSlot(sys Sys, name string) string {
	st, code := openEntryStore(sys, false)
	if code != "" || st == nil {
		return code
	}
	defer closeStore(st)
	if err := st.removeIfSafe(name); err != nil {
		return storeCode(err)
	}
	return ""
}

func pairFrom(rows []listed, project, entry, host string) (int, slot, slot, string) {
	curName, ok1 := images.ContainerName(project, entry)
	prevName, ok2 := images.PrevName(project, entry)
	if !ok1 || !ok2 {
		return 0, slot{}, slot{}, programs.ReasonBadSpec
	}
	cur, code := take(rows, curName, project, entry, host)
	if code != "" {
		return 0, slot{}, slot{}, code
	}
	prev, code := take(rows, prevName, project, entry, host)
	if code != "" {
		return 0, slot{}, slot{}, code
	}
	return countOwned(rows), cur, prev, ""
}

func take(rows []listed, name, project, entry, host string) (slot, string) {
	c, ok := findExact(rows, name)
	if !ok {
		return slot{}, ""
	}
	if !images.OwnsLabels(c.Labels, project, entry, host) {
		return slot{}, programs.ReasonConflict
	}
	return slot{found: true, id: c.ID, state: c.State, image: c.Image, labels: c.Labels}, ""
}

func findExact(rows []listed, name string) (listed, bool) {
	for _, c := range rows {
		for _, n := range c.Names {
			if n == name {
				return c, true
			}
		}
	}
	return listed{}, false
}

// countOwned is the max_containers count. The edge container is not a
// catalog entry and does not count (agent-protocol v1.15).
func countOwned(rows []listed) int {
	n := 0
	for _, c := range rows {
		if c.Labels[images.LabelOwner] == images.OwnerValue && c.Labels[images.LabelKind] != edge.KindValue {
			n++
		}
	}
	return n
}

// isRunning is a container that a stop would act on.
func isRunning(sl slot) bool {
	return sl.found && (sl.state == "running" || sl.state == "restarting" || sl.state == "paused")
}

func stopRunning(ctx context.Context, eng engine, sl slot) error {
	if !isRunning(sl) {
		return nil
	}
	return eng.Stop(ctx, sl.id)
}

// finishBudget bounds the stop and the steps after it. recoverBudget is the
// fresh context for the start after a restart's stop and for a rollback's
// restore; it is not derived from the finish context, so a stop that used
// it all up still starts the original (agent-protocol v1.9 rev 3b). They
// are variables only so tests can shrink them.
var (
	finishBudget  = 60 * time.Second
	recoverBudget = 20 * time.Second
)

// finishCtx is detached from the caller's cancellation (the socket-close
// watcher cancels the verb context when the agent gives up) and bounded by
// finishBudget, so a stopped container is always started again
// (agent-protocol v1.9 rev 3).
func finishCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), finishBudget)
}

func recoverCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), recoverBudget)
}

func stopRemove(ctx context.Context, eng engine, sl slot) error {
	if !sl.found {
		return nil
	}
	if err := stopRunning(ctx, eng, sl); err != nil {
		return err
	}
	return eng.Remove(ctx, sl.id)
}

// renameSettle bounds the list that runs after a container rename
// returns an error. The verb context is not used: the socket-close
// watcher cancels it, and that list is what places the file slot.
const renameSettle = 5 * time.Second

// matchSlot moves the file slot onto the name the entry's container
// actually has. The caller has just seen a rename error and must not
// assume the name did not change. Labels are checked the same way as
// loadPair. Anything other than exactly one of the two names leaves
// the slot where it is and reports docker_unavailable.
func matchSlot(st *store, eng engine, project, entry, host string) string {
	if st == nil {
		return ""
	}
	curName, prevName, _, ok := slotNames(project, entry)
	if !ok {
		return programs.ReasonDocker
	}
	ctx, cancel := context.WithTimeout(context.Background(), renameSettle)
	defer cancel()
	_, cur, prev, code := loadPair(ctx, eng, project, entry, host)
	if code != "" || cur.found == prev.found {
		return programs.ReasonDocker
	}
	from, to := curName, prevName
	if cur.found {
		from, to = prevName, curName
	}
	if err := st.rename(from, to); err != nil {
		return storeCode(err)
	}
	return ""
}

func park(ctx context.Context, eng engine, sl slot, name string) error {
	if !sl.found {
		return nil
	}
	if err := stopRunning(ctx, eng, sl); err != nil {
		return err
	}
	return eng.Rename(ctx, sl.id, name)
}

func ensureNet(ctx context.Context, eng engine, project, host string) string {
	name, ok := images.NetworkName(project)
	if !ok {
		return programs.ReasonBadSpec
	}
	info, err := eng.NetworkInspect(ctx, name)
	if errors.Is(err, errNotFound) {
		if err := eng.NetworkCreate(ctx, name, host, project); err != nil {
			return engReason(err)
		}
		info, err = eng.NetworkInspect(ctx, name)
	}
	if err != nil {
		return engReason(err)
	}
	if info.Driver != "bridge" || !scopeMatch(info.Labels, host, project) {
		return programs.ReasonConflict
	}
	return ""
}

// ensureShared ensures each spec network's deploybot-shared-<name> network
// (agent-protocol v1.13 item 4). defs come from precheckDeploy, which has
// already checked that each is defined and lists the project. Every create,
// including a 409 lost race, is followed by an inspect and the same adoption
// check, so a network someone else made is never adopted blindly. Nothing is
// removed. The conflict diagnostics hold only policy names, a policy subnet
// and a fixed sentence; the refusal body stays {"error":"conflict"}.
func ensureShared(ctx context.Context, sys Sys, eng engine, host string, defs []policy.SharedNetwork) string {
	for _, def := range defs {
		name, ok := images.SharedNetworkName(def.Name)
		if !ok {
			return programs.ReasonBadSpec
		}
		info, err := eng.NetworkInspect(ctx, name)
		if errors.Is(err, errNotFound) {
			if err := eng.SharedNetworkCreate(ctx, name, host, def.Name, def.Subnet); err != nil {
				if errors.Is(err, errOverlap) {
					logf(sys, "bot-agent-runner: subnet "+def.Subnet+" overlaps an existing Docker network")
					return programs.ReasonConflict
				}
				return engReason(err)
			}
			info, err = eng.NetworkInspect(ctx, name)
		}
		if err != nil {
			return engReason(err)
		}
		if !sharedMatch(info, host, def.Name, def.Subnet) {
			logf(sys, "bot-agent-runner: shared network "+name+" exists with a different subnet or labels; remove it by hand (docker network rm) after stopping its containers")
			return programs.ReasonConflict
		}
	}
	return ""
}

// sharedMatch is the v1.13 adoption rule: bridge, the four labels, and
// exactly one IPAM subnet equal to the policy's.
func sharedMatch(info networkInfo, host, network, subnet string) bool {
	return info.Driver == "bridge" &&
		info.Labels[images.LabelOwner] == images.OwnerValue &&
		info.Labels[images.LabelHost] == host &&
		info.Labels[images.LabelKind] == images.KindShared &&
		info.Labels[images.LabelNetwork] == network &&
		len(info.Subnets) == 1 && info.Subnets[0] == subnet
}

func ensureVols(ctx context.Context, eng engine, project, host string, vols []images.Volume) string {
	for _, v := range vols {
		name, ok := images.VolumeName(project, v.Name)
		if !ok {
			return programs.ReasonBadSpec
		}
		info, err := eng.VolumeInspect(ctx, name)
		if errors.Is(err, errNotFound) {
			if err := eng.VolumeCreate(ctx, name, host, project); err != nil {
				return engReason(err)
			}
			info, err = eng.VolumeInspect(ctx, name)
		}
		if err != nil {
			return engReason(err)
		}
		if info.Driver != "local" || len(info.Options) > 0 || info.Labels[images.LabelProject] != project {
			return programs.ReasonConflict
		}
	}
	return ""
}

func scopeMatch(labels map[string]string, host, project string) bool {
	return labels[images.LabelOwner] == images.OwnerValue &&
		labels[images.LabelHost] == host &&
		labels[images.LabelProject] == project
}

func createStart(ctx context.Context, sys Sys, eng engine, project, entry string, body []byte) ([]byte, string) {
	name, ok := images.ContainerName(project, entry)
	if !ok {
		return nil, programs.ReasonBadSpec
	}
	id, err := eng.Create(ctx, name, body)
	if err != nil {
		return nil, engReason(err)
	}
	if err := eng.Start(ctx, id); err != nil {
		// v1.24: do not leave the created, never-started container behind.
		rctx, cancel := recoverCtx(ctx)
		rerr := eng.Remove(rctx, id)
		cancel()
		if rerr != nil {
			logf(sys, "bot-agent-runner: could not remove a container that failed to start")
		}
		return nil, engReason(err)
	}
	return images.Encode(images.IDResponse{ContainerID: id}), ""
}

// inspectStatus returns the projection and the container's labels. A
// missing container has no labels.
func inspectStatus(ctx context.Context, eng engine, id string) (images.ImageStatus, map[string]string, string) {
	in, err := eng.Inspect(ctx, id)
	if errors.Is(err, errNotFound) {
		return missingStatus(), nil, ""
	}
	if err != nil {
		return images.ImageStatus{}, nil, engReason(err)
	}
	return projectInspect(in), in.Labels, ""
}

func encodeAction(st images.ImageStatus) []byte {
	if st.Ports == nil {
		st.Ports = []int{}
	}
	return images.Encode(images.ActionResult{Status: st})
}

func missingStatus() images.ImageStatus {
	return images.ImageStatus{State: "missing", Ports: []int{}}
}

func projectInspect(in inspected) images.ImageStatus {
	st := images.ImageStatus{
		State:        knownState(in.State),
		RestartCount: in.RestartCount,
		Digest:       repoDigest(in.Image),
		Ports:        hostPortList(in.Ports),
	}
	if in.Name != "" && !strings.ContainsAny(in.Name, "\r\n\x00/") {
		name := in.Name
		st.Container = &name
	}
	if st.State == "exited" || st.State == "dead" {
		code := in.ExitCode
		st.ExitCode = &code
	}
	st.StartedAt = dockerTime(in.StartedAt)
	st.FinishedAt = dockerTime(in.FinishedAt)
	return st
}

// maxListItems is the container_list cap. Deploybot-labelled rows are
// sorted first so an owned container is not dropped to make room for
// an unlabelled one. max_containers is 200, so the labelled set fits.
const maxListItems = 200

func projectRows(rows []listed) images.ListResponse {
	items := make([]images.ContainerInfo, 0, len(rows))
	for _, c := range rows {
		if len(c.Names) == 0 {
			continue
		}
		items = append(items, images.ContainerInfo{
			ID:     c.ID,
			Name:   c.Names[0],
			State:  knownState(c.State),
			Ports:  published(c.Ports),
			Digest: repoDigest(c.Image),
			Labels: keepLabels(c.Labels),
			Health: c.Health,
			Policy: listPolicy(c.Labels),
		})
	}
	sort.Slice(items, func(i, j int) bool {
		li := len(items[i].Labels) > 0
		lj := len(items[j].Labels) > 0
		if li != lj {
			return li
		}
		if items[i].Name != items[j].Name {
			return items[i].Name < items[j].Name
		}
		return items[i].ID < items[j].ID
	})
	truncated := false
	if len(items) > maxListItems {
		items = items[:maxListItems]
		truncated = true
	}
	return images.ListResponse{Items: items, Truncated: truncated}
}

// listPolicy is the v1.9 policy object. Only a container with the owner
// label gets one; an invalid label value makes it null.
func listPolicy(labels map[string]string) *images.ContainerPolicy {
	if labels[images.LabelOwner] != images.OwnerValue {
		return nil
	}
	return images.PolicyFromLabels(labels)
}

func knownState(s string) string {
	switch s {
	case "running", "exited", "created", "paused", "restarting", "dead", "missing":
		return s
	default:
		return "dead"
	}
}

func repoDigest(image string) *string {
	i := strings.LastIndex(image, "@")
	if i < 0 {
		return nil
	}
	d := image[i+1:]
	if !images.ValidDigest(d) {
		return nil
	}
	return &d
}

func dockerTime(s string) *string {
	if s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.Year() <= 1 {
		return nil
	}
	out := s
	return &out
}

func specHashOf(labels map[string]string) string {
	h := labels[images.LabelSpecHash]
	if !images.ValidSpecHash(h) {
		return ""
	}
	return h
}

func filesHashOf(labels map[string]string) string {
	h := labels[images.LabelFilesHash]
	if !images.ValidSpecHash(h) {
		return ""
	}
	return h
}

// envHashOK is the v1.14 container_deploy check. The typed request cannot
// tell an absent env_hash from "", so presence is read from the frame:
// absent or null is v1.9, anything present must be 64 lowercase hex.
// The frame already passed the strict decode.
func envHashOK(in []byte) bool {
	var probe struct {
		EnvHash *string `json:"env_hash"`
	}
	if json.Unmarshal(in, &probe) != nil {
		return false
	}
	return probe.EnvHash == nil || images.ValidSpecHash(*probe.EnvHash)
}

// envHashOf is the v1.14 env_hash label, or "" when absent or malformed.
func envHashOf(labels map[string]string) string {
	h := labels[images.LabelEnvHash]
	if !images.ValidSpecHash(h) {
		return ""
	}
	return h
}

// keepLabels is the container_list label allowlist. LabelKind is there so
// the agent can tell the edge container (kind=edge, agent-protocol v1.15).
func keepLabels(in map[string]string) map[string]string {
	out := map[string]string{}
	for _, k := range []string{images.LabelOwner, images.LabelHost, images.LabelProject, images.LabelEntry, images.LabelSpecHash, images.LabelFilesHash, images.LabelKind} {
		v, ok := in[k]
		if !ok || strings.ContainsAny(v, "\r\n\x00") {
			continue
		}
		out[k] = v
	}
	return out
}

// allowPinned is the §12.2 re-check. image must be repo@sha256:<64 hex> and
// the repo must match the policy. Anything else is policy_denied.
func allowPinned(image string, patterns []string) string {
	ref, err := images.Parse(image)
	if err != nil || ref.Digest == "" || ref.Tag != "" || !images.Match(ref, patterns) {
		return programs.ReasonPolicy
	}
	return ""
}

func published(ports []portView) []images.PublishedPort {
	out := make([]images.PublishedPort, 0, len(ports))
	for _, p := range ports {
		out = append(out, images.PublishedPort{
			HostIP: p.HostIP, HostPort: p.HostPort, ContainerPort: p.ContainerPort,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].HostPort != out[j].HostPort {
			return out[i].HostPort < out[j].HostPort
		}
		return out[i].ContainerPort < out[j].ContainerPort
	})
	return out
}

func hostPortList(ports []portView) []int {
	seen := map[int]bool{}
	var out []int
	for _, p := range ports {
		if p.HostPort < 1 || p.HostPort > 65535 || seen[p.HostPort] {
			continue
		}
		seen[p.HostPort] = true
		out = append(out, p.HostPort)
	}
	sort.Ints(out)
	if out == nil {
		return []int{}
	}
	return out
}

// demux splits a Docker multiplexed log stream. A buffer that does not start
// with an 8-byte frame is returned as text. Leftover bytes after a good frame
// set truncated.
func demux(b []byte) (string, bool) {
	if !frameHeader(b) {
		return string(b), false
	}
	var out []byte
	for frameHeader(b) {
		n := int(binary.BigEndian.Uint32(b[4:8]))
		out = append(out, b[8:8+n]...)
		b = b[8+n:]
	}
	return string(out), len(b) > 0
}

func frameHeader(b []byte) bool {
	if len(b) < 8 || b[0] > 2 || b[1] != 0 || b[2] != 0 || b[3] != 0 {
		return false
	}
	n := int(binary.BigEndian.Uint32(b[4:8]))
	return n <= len(b)-8
}
