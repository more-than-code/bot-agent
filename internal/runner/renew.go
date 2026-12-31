package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/edge"
	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/policy"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
)

// The age limit of a container's log (agent-protocol v1.44). Docker deletes a
// log only with its container, so container_renew makes a container new from
// its own Docker settings. The agent decides when, and whether the new
// container is healthy; until then the original is parked on <name>-old.

// settings is what renewCreate needs of a container: exactly the fields
// buildCreate can set. env holds secret values, so a settings value is never
// logged and never leaves the helper.
type settings struct {
	image      string
	cmd        []string
	entrypoint []string
	env        []string
	labels     map[string]string
	exposed    map[string]emptyObj
	user       string
	health     json.RawMessage
	host       hostConfigBody
	networks   map[string]endpointBody
}

// renewCreate is createBody with the healthcheck as Docker returned it: an
// image's own check may have keys the catalog's does not.
type renewCreate struct {
	Image            string              `json:"Image"`
	Cmd              []string            `json:"Cmd,omitempty"`
	Entrypoint       []string            `json:"Entrypoint,omitempty"`
	Env              []string            `json:"Env,omitempty"`
	Labels           map[string]string   `json:"Labels"`
	ExposedPorts     map[string]emptyObj `json:"ExposedPorts,omitempty"`
	User             string              `json:"User,omitempty"`
	Healthcheck      json.RawMessage     `json:"Healthcheck,omitempty"`
	HostConfig       hostConfigBody      `json:"HostConfig"`
	NetworkingConfig networkConfigBody   `json:"NetworkingConfig"`
}

// create is the ContainerCreate body of a container with these settings.
// renewOf is the id of a container that waits parked, "" for none.
func (s settings) create(renewOf string) ([]byte, error) {
	labels := make(map[string]string, len(s.labels)+1)
	for k, v := range s.labels {
		labels[k] = v
	}
	delete(labels, images.LabelRenewOf)
	if renewOf != "" {
		labels[images.LabelRenewOf] = renewOf
	}
	return marshalJSON(renewCreate{
		Image: s.image, Cmd: s.cmd, Entrypoint: s.entrypoint, Env: s.env, Labels: labels,
		ExposedPorts: s.exposed, User: s.user, Healthcheck: s.health, HostConfig: s.host,
		NetworkingConfig: networkConfigBody{EndpointsConfig: s.networks},
	})
}

// Settings reads a container's settings from Docker's inspect.
func (e *engineClient) Settings(ctx context.Context, id string) (settings, error) {
	p, err := containerPath(id, "/json")
	if err != nil {
		return settings{}, err
	}
	code, body, err := e.do(ctx, http.MethodGet, p, nil, nil, nil, maxEngineJSON)
	if err != nil {
		return settings{}, errEngine
	}
	if code == http.StatusNotFound {
		return settings{}, errNotFound
	}
	if code != http.StatusOK {
		return settings{}, errEngine
	}
	return parseSettings(body)
}

func parseSettings(body []byte) (settings, error) {
	var raw struct {
		ID     string `json:"Id"`
		Config struct {
			Image        string
			Cmd          []string
			Entrypoint   []string
			Env          []string
			Labels       map[string]string
			ExposedPorts map[string]emptyObj
			User         string
			Healthcheck  json.RawMessage
		}
		HostConfig struct {
			PortBindings  map[string][]portBind
			Mounts        []mountBody
			RestartPolicy restartBody
			NetworkMode   string
			CgroupnsMode  string
			PidsLimit     int64
			Memory        int64
			MemorySwap    int64
			LogConfig     logConfigBody
			CapDrop       []string
			SecurityOpt   []string
		}
		Mounts []struct {
			Type        string
			Name        string
			Destination string
			RW          bool
		}
		NetworkSettings struct {
			Networks map[string]struct{ Aliases []string }
		}
	}
	if json.Unmarshal(body, &raw) != nil || !engineIDRE.MatchString(raw.ID) {
		return settings{}, errEngine
	}
	h := raw.HostConfig
	out := settings{
		image: raw.Config.Image, cmd: raw.Config.Cmd, entrypoint: raw.Config.Entrypoint, env: raw.Config.Env,
		labels: raw.Config.Labels, exposed: raw.Config.ExposedPorts, user: raw.Config.User, health: raw.Config.Healthcheck,
		host: hostConfigBody{
			PortBindings: h.PortBindings, Mounts: h.Mounts, RestartPolicy: h.RestartPolicy,
			NetworkMode: h.NetworkMode, CgroupnsMode: h.CgroupnsMode, PidsLimit: h.PidsLimit,
			Memory: h.Memory, MemorySwap: h.MemorySwap, LogConfig: h.LogConfig,
			CapDrop: h.CapDrop, SecurityOpt: h.SecurityOpt,
		},
		networks: map[string]endpointBody{},
	}
	if string(out.health) == "null" {
		out.health = nil
	}
	// A volume the image declares and the entry does not name is anonymous:
	// Docker made it with the container, and a new container would start with
	// an empty one. It is mounted by its name instead, so the data stays.
	named := map[string]bool{}
	for _, m := range h.Mounts {
		named[m.Target] = true
	}
	for _, m := range raw.Mounts {
		if m.Type == "volume" && !named[m.Destination] {
			out.host.Mounts = append(out.host.Mounts, mountBody{
				Type: "volume", Source: m.Name, Target: m.Destination, ReadOnly: !m.RW,
			})
		}
	}
	// Docker below API 1.45 adds the container's short id to the aliases. In
	// host network mode there is no endpoint to configure.
	if h.NetworkMode != images.NetworkHost {
		for name, n := range raw.NetworkSettings.Networks {
			var aliases []string
			for _, a := range n.Aliases {
				if a != raw.ID[:12] {
					aliases = append(aliases, a)
				}
			}
			out.networks[name] = endpointBody{Aliases: aliases}
		}
	}
	return out, nil
}

// ownSettings refuses settings the helper never gives a container of this
// entry: a host path outside the entry's file slot, or another log driver.
func ownSettings(s settings, project, entry string) bool {
	if s.host.LogConfig.Type != "json-file" {
		return false
	}
	for _, m := range s.host.Mounts {
		switch m.Type {
		case "volume":
		case "bind":
			src, ok := images.MountSource(project, entry, path.Base(m.Source))
			if !ok || src != m.Source || !m.ReadOnly {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// oldestLineBytes holds a log frame's header and Docker's timestamp.
const oldestLineBytes = 64

// OldestLine is the time Docker stored the first line of a container's log, or
// of its last lines when last is above 0. It reads the start of the answer and
// then hangs up.
func (e *engineClient) OldestLine(ctx context.Context, id string, last int) (time.Time, bool, error) {
	p, err := containerPath(id, "/logs")
	if err != nil {
		return time.Time{}, false, err
	}
	q := url.Values{}
	q.Set("stdout", "1")
	q.Set("stderr", "1")
	q.Set("timestamps", "1")
	if last > 0 {
		q.Set("tail", strconv.Itoa(last))
	}
	code, body, _, err := e.exchange(ctx, http.MethodGet, p, q, nil, nil, oldestLineBytes, false)
	if err != nil || code != http.StatusOK {
		return time.Time{}, false, errEngine
	}
	if len(body) == 0 {
		return time.Time{}, false, nil
	}
	if len(body) < 8 {
		return time.Time{}, false, errEngine
	}
	stamp, _, ok := strings.Cut(string(body[8:]), " ")
	at, perr := time.Parse(time.RFC3339Nano, stamp)
	if !ok || perr != nil {
		return time.Time{}, false, errEngine
	}
	return at.UTC(), true, nil
}

// renewSlots are the entry's containers by name. unsettled is a parked
// original the entry still depends on: the current container was made from it,
// or there is no current container.
type renewSlots struct {
	cur, prev, old slot
	unsettled      bool
}

func loadRenew(ctx context.Context, eng engine, req images.EntryRequest, host string) (renewSlots, string) {
	rows, err := eng.List(ctx)
	if err != nil {
		return renewSlots{}, engReason(err)
	}
	var out renewSlots
	var code string
	if _, out.cur, out.prev, code = pairFrom(rows, req.Project, req.Entry, host); code != "" {
		return renewSlots{}, code
	}
	name, _ := images.ParkedName(req.Project, req.Entry)
	if out.old, code = take(rows, name, req.Project, req.Entry, host); code != "" {
		return renewSlots{}, code
	}
	out.unsettled = out.old.found && (!out.cur.found || out.cur.labels[images.LabelRenewOf] == out.old.id)
	return out, ""
}

// doLogAge reads how old each container's log is. Read-only, no lock, no
// line's text.
func doLogAge(ctx context.Context, in []byte, pol policy.Policy, sys Sys) []byte {
	req, code := decodeEntry(in, pol)
	if code != "" {
		return imgErr(sys, code)
	}
	return withRead(ctx, sys, func(eng engine, host string) []byte {
		all, code := loadRenew(ctx, eng, req, host)
		if code != "" {
			return imgErr(sys, code)
		}
		out := images.LogAge{Unsettled: all.unsettled}
		for _, v := range []struct {
			sl   slot
			into **images.LogAgeView
		}{{all.cur, &out.Current}, {all.prev, &out.Prev}, {all.old, &out.Parked}} {
			if !v.sl.found {
				continue
			}
			view, err := logAgeOf(ctx, eng, v.sl.id, v.into == &out.Current)
			if errors.Is(err, errNotFound) {
				continue
			}
			if err != nil {
				return imgErr(sys, engReason(err))
			}
			*v.into = view
		}
		return images.Encode(out)
	})
}

func logAgeOf(ctx context.Context, eng engine, id string, tail bool) (*images.LogAgeView, error) {
	in, err := eng.Inspect(ctx, id)
	if err != nil {
		return nil, err
	}
	at, found, err := eng.OldestLine(ctx, id, 0)
	if err != nil {
		return nil, err
	}
	out := &images.LogAgeView{State: knownState(in.State), Restarts: in.Restarts, OldestLine: lineTime(at, found)}
	if tail && found {
		if at, found, err = eng.OldestLine(ctx, id, images.SavedLines); err != nil {
			return nil, err
		}
		out.SavedLine = lineTime(at, found)
	}
	return out, nil
}

func lineTime(at time.Time, found bool) *string {
	if !found {
		return nil
	}
	s := at.Format(time.RFC3339Nano)
	return &s
}

// doRenew makes the entry's current container new: the same settings, an
// empty log. A running one is started again and its original stays parked on
// <name>-old until container_drop_kept or container_renew_undo. One that does
// not run is replaced without a start, and its original is removed. Any step
// that fails puts the original back. max_containers does not count here: the
// entry ends with as many containers as it had.
func doRenew(ctx context.Context, in []byte, pol policy.Policy, sys Sys) []byte {
	req, code := decodeEntry(in, pol)
	if code != "" {
		return imgErr(sys, code)
	}
	return withEntry(ctx, sys, req.Project, req.Entry, func(eng engine, host string) []byte {
		all, code := loadRenew(ctx, eng, req, host)
		if code != "" {
			return imgErr(sys, code)
		}
		if !all.cur.found || all.unsettled {
			return imgErr(sys, programs.ReasonConflict)
		}
		// The same checks as a start and a rollback: the policy of now.
		if hostNetDenied(pol, req.Project, all.cur.labels) {
			return imgErr(sys, programs.ReasonPolicy)
		}
		if code := allowPinned(all.cur.image, pol.Images); code != "" {
			return imgErr(sys, code)
		}
		set, err := eng.Settings(ctx, all.cur.id)
		if err != nil {
			return imgErr(sys, engReason(err))
		}
		if !ownSettings(set, req.Project, req.Entry) {
			return imgErr(sys, programs.ReasonConflict)
		}
		// A leftover of an earlier rollback; it is not this container's.
		if code := dropParked(ctx, sys, eng, req, all.old); code != "" {
			return imgErr(sys, code)
		}
		running := isRunning(all.cur)
		renewOf := ""
		if running {
			renewOf = all.cur.id
		}
		body, err := set.create(renewOf)
		if err != nil {
			return imgErr(sys, programs.ReasonDocker)
		}
		return swapRenewed(ctx, sys, eng, req, all.cur, body, running)
	})
}

// swapRenewed runs to its end even if the caller has gone.
func swapRenewed(ctx context.Context, sys Sys, eng engine, req images.EntryRequest, cur slot, body []byte, running bool) []byte {
	curName, _ := images.ContainerName(req.Project, req.Entry)
	oldName, _ := images.ParkedName(req.Project, req.Entry)
	fctx, cancel := finishCtx(ctx)
	defer cancel()
	id := ""
	fail := func(err error) []byte {
		// A fresh context: the stop may have used up all of fctx.
		rctx, rcancel := recoverCtx(ctx)
		defer rcancel()
		if !putBack(rctx, sys, eng, curName, id, cur.id, running) {
			logf(sys, "bot-agent-runner: renewal could not bring the original container back")
		}
		return imgErr(sys, engReason(err))
	}
	if err := stopRunning(fctx, eng, cur); err != nil {
		return fail(err)
	}
	if err := eng.Rename(fctx, cur.id, oldName); err != nil {
		return fail(err)
	}
	var err error
	if id, err = eng.Create(fctx, curName, body); err != nil {
		return fail(err)
	}
	if !running {
		// The app was stopped, so there is no health to wait for.
		if err := eng.Remove(fctx, cur.id); err != nil {
			logf(sys, "bot-agent-runner: renewal could not remove the old container")
		}
	} else if err := eng.Start(fctx, id); err != nil {
		return fail(err)
	}
	if ctx.Err() != nil {
		return imgErr(sys, programs.ReasonDocker)
	}
	return images.Encode(images.IDResponse{ContainerID: id})
}

// putBack gives the original its name again and starts it when it ran. newID
// is the container made in its place. A create whose answer was lost has no
// newID; its container is found by the name. It reports success.
func putBack(ctx context.Context, sys Sys, eng engine, curName, newID, oldID string, start bool) bool {
	rows, err := eng.List(ctx)
	if err != nil {
		return false
	}
	if c, found := findExact(rows, curName); found && c.ID != oldID {
		if newID != "" && c.ID != newID {
			return false
		}
		if err := stopRemove(ctx, eng, slot{found: true, id: c.ID, state: c.State}); err != nil {
			return false
		}
	}
	if nameOf(rows, oldID) != curName {
		if err := eng.Rename(ctx, oldID, curName); err != nil {
			return false
		}
	}
	return !start || eng.Start(ctx, oldID) == nil
}

// doRenewUndo removes the container a renewal made and starts its parked
// original, log included.
func doRenewUndo(ctx context.Context, in []byte, pol policy.Policy, sys Sys) []byte {
	req, code := decodeEntry(in, pol)
	if code != "" {
		return imgErr(sys, code)
	}
	return withEntry(ctx, sys, req.Project, req.Entry, func(eng engine, host string) []byte {
		all, code := loadRenew(ctx, eng, req, host)
		if code != "" {
			return imgErr(sys, code)
		}
		if !all.unsettled {
			return imgErr(sys, programs.ReasonConflict)
		}
		if hostNetDenied(pol, req.Project, all.old.labels) {
			return imgErr(sys, programs.ReasonPolicy)
		}
		// A rollback that broke off also leaves a parked original, but with
		// its files in the .new slot. A renewal never moves files, so such an
		// original is left for the next deploy or rollback.
		if held, code := heldSlot(sys, req); code != "" {
			return imgErr(sys, code)
		} else if held {
			return imgErr(sys, programs.ReasonConflict)
		}
		curName, _ := images.ContainerName(req.Project, req.Entry)
		fctx, cancel := finishCtx(ctx)
		defer cancel()
		if !putBack(fctx, sys, eng, curName, all.cur.id, all.old.id, true) {
			return imgErr(sys, programs.ReasonDocker)
		}
		return images.Encode(images.IDResponse{ContainerID: all.old.id})
	})
}

func heldSlot(sys Sys, req images.EntryRequest) (bool, string) {
	st, code := openEntryStore(sys, false)
	if code != "" || st == nil {
		return false, code
	}
	defer closeStore(st)
	name, _ := images.NewSlot(req.Project, req.Entry)
	_, err := fstatAt(st.fd, name)
	if errors.Is(err, syscall.ENOENT) {
		return false, ""
	}
	if err != nil {
		return false, storeCode(err)
	}
	return true, ""
}

// doDropKept removes the containers kept beside the current one, with their
// files and their logs: a renewal's or rollback's parked original, and -prev.
func doDropKept(ctx context.Context, in []byte, pol policy.Policy, sys Sys) []byte {
	req, code := decodeEntry(in, pol)
	if code != "" {
		return imgErr(sys, code)
	}
	return withEntry(ctx, sys, req.Project, req.Entry, func(eng engine, host string) []byte {
		all, code := loadRenew(ctx, eng, req, host)
		if code != "" {
			return imgErr(sys, code)
		}
		if all.old.found && !all.cur.found {
			// The parked original is all the entry has.
			return imgErr(sys, programs.ReasonConflict)
		}
		if code := dropParked(ctx, sys, eng, req, all.old); code != "" {
			return imgErr(sys, code)
		}
		st, code := openEntryStore(sys, false)
		if code != "" {
			return imgErr(sys, code)
		}
		defer closeStore(st)
		prevName, _ := images.PrevName(req.Project, req.Entry)
		if st != nil {
			if err := st.preflight(prevName); err != nil {
				return imgErr(sys, storeCode(err))
			}
		}
		if err := stopRemove(ctx, eng, all.prev); err != nil {
			return imgErr(sys, engReason(err))
		}
		if st != nil {
			if err := st.removeIfSafe(prevName); err != nil {
				return imgErr(sys, storeCode(err))
			}
		}
		if !all.cur.found {
			return encodeAction(missingStatus())
		}
		status, _, code := inspectStatus(ctx, eng, all.cur.id)
		if code != "" {
			return imgErr(sys, code)
		}
		return encodeAction(status)
	})
}

func dropParked(ctx context.Context, sys Sys, eng engine, req images.EntryRequest, old slot) string {
	if !old.found {
		return ""
	}
	if err := stopRemove(ctx, eng, old); err != nil {
		return engReason(err)
	}
	name, _ := images.NewSlot(req.Project, req.Entry)
	return removeSlot(sys, name)
}

// doEdgeLogAge is doLogAge for the edge.
func doEdgeLogAge(ctx context.Context, in []byte, sys Sys) []byte {
	if edge.ParseEmpty(in) != nil {
		return edgeErr(sys, edge.ReasonBadSpec, "")
	}
	host, code := readHost(sys)
	if code != "" {
		return edgeErr(sys, code, "")
	}
	eng := newEngine(dockerSock(sys), sys.Logf)
	rows, err := eng.List(ctx)
	if err != nil {
		return edgeErr(sys, edgeEngReason(err), "")
	}
	cur, code := edgeSlot(rows, host)
	if code != "" {
		return edgeErr(sys, code, "")
	}
	if !cur.found {
		return edgeOK(edge.LogAgeResult{State: edge.StateAbsent})
	}
	at, found, err := eng.OldestLine(ctx, cur.id, 0)
	if err != nil {
		return edgeErr(sys, edgeEngReason(err), "")
	}
	state := edge.StateStopped
	if cur.state == "running" {
		state = edge.StateRunning
	}
	return edgeOK(edge.LogAgeResult{State: state, OldestLine: lineTime(at, found)})
}

// doEdgeRenew makes the running edge new with the config it runs, as an
// edge_apply does that finds an old log (agent-protocol v1.42 item 4).
func doEdgeRenew(ctx context.Context, in []byte, sys Sys) []byte {
	pol := policy.Load(policy.Files{
		Policy: sys.Policy, Passwd: sys.Passwd, Group: sys.Group, UID: sys.UID, SkipEnvFiles: true,
	})
	if !pol.EdgeEnabled() || !edge.ImagePinned() {
		return edgeErr(sys, edge.ReasonDisabled, "")
	}
	if edge.ParseEmpty(in) != nil {
		return edgeErr(sys, edge.ReasonBadSpec, "")
	}
	unlock, code := lockEdge(sys)
	if code != "" {
		return edgeErr(sys, code, "")
	}
	defer unlock()
	host, code := readHost(sys)
	if code != "" {
		return edgeErr(sys, code, "")
	}
	st, code := openEdgeStore(sys, false)
	if code != "" {
		return edgeErr(sys, code, "")
	}
	if st == nil {
		return edgeErr(sys, edge.ReasonConflict, "")
	}
	defer closeStore(st)
	eng := newEngine(dockerSock(sys), sys.Logf)
	rows, err := eng.List(ctx)
	if err != nil {
		return edgeErr(sys, edgeEngReason(err), "")
	}
	cur, code := edgeSlot(rows, host)
	if code != "" {
		return edgeErr(sys, code, "")
	}
	want, code := st.runningConfig()
	if code != "" {
		return edgeErr(sys, code, "")
	}
	if !cur.found || cur.state != "running" || want.file == nil {
		return edgeErr(sys, edge.ReasonConflict, "")
	}
	return startEdge(ctx, sys, eng, st, cur, cur.image == edge.Image, host, pol.CgroupnsMode(), want)
}

// runningConfig is config.json as an apply would write it again; its file is
// nil when there is none.
func (s *store) runningConfig() (edgeConfig, string) {
	b, err := s.readEdge(edge.ConfigFile)
	if err != nil {
		return edgeConfig{}, storeCode(err)
	}
	if b == nil {
		return edgeConfig{}, ""
	}
	if cfg, ok := edge.StripLogParts(b); ok {
		return edgeConfig{file: b, hash: edge.HashConfig(cfg)}, ""
	}
	file, err := edge.AddLogParts(b)
	if err != nil {
		return edgeConfig{}, edge.ReasonBadSpec
	}
	return edgeConfig{file: file, hash: edge.HashConfig(b)}, ""
}
