package runner

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/edge"
	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
)

var oldLine = time.Date(2026, 12, 1, 3, 4, 5, 678, time.UTC)

// anonVolume is a volume Docker made for a VOLUME of the image.
const anonVolume = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

// stampedLog is a log of two lines, the first at at, in Docker's frames.
func stampedLog(at time.Time) []byte {
	if at.IsZero() {
		return nil
	}
	var out []byte
	for _, line := range []string{
		at.Format(time.RFC3339Nano) + " first " + secret + "\n",
		at.Add(time.Hour).Format(time.RFC3339Nano) + " second\n",
	} {
		head := []byte{1, 0, 0, 0, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(head[4:], uint32(len(line)))
		out = append(append(out, head...), line...)
	}
	return out
}

// writeCreated is Docker's inspect of a container made with c.body: the same
// Config and HostConfig, plus what Docker adds by itself.
func (f *fakeDocker) writeCreated(w http.ResponseWriter, c *fakeCtr) {
	var cfg, host, netcfg map[string]any
	_ = json.Unmarshal(c.body, &cfg)
	host, _ = cfg["HostConfig"].(map[string]any)
	netcfg, _ = cfg["NetworkingConfig"].(map[string]any)
	delete(cfg, "HostConfig")
	delete(cfg, "NetworkingConfig")
	cfg["Labels"] = c.labels
	cfg["Hostname"] = c.id[:12]
	networks := map[string]any{}
	ends, _ := netcfg["EndpointsConfig"].(map[string]any)
	for name, e := range ends {
		aliases, _ := e.(map[string]any)["Aliases"].([]any)
		networks[name] = map[string]any{"Aliases": append(aliases, c.id[:12]), "IPAddress": "172.18.0.2"}
	}
	mounts := []any{}
	named, _ := host["Mounts"].([]any)
	hasData := false
	for _, m := range named {
		m := m.(map[string]any)
		mounts = append(mounts, map[string]any{"Type": m["Type"], "Name": m["Source"], "Destination": m["Target"], "RW": m["ReadOnly"] != true})
		hasData = hasData || m["Target"] == "/image-data"
	}
	if !hasData {
		mounts = append(mounts, map[string]any{"Type": "volume", "Name": anonVolume, "Destination": "/image-data", "RW": true})
	}
	json.NewEncoder(w).Encode(map[string]any{
		"Id": c.id, "Name": "/" + c.name, "Config": cfg, "HostConfig": host, "Mounts": mounts,
		"State":           map[string]any{"Status": c.state, "ExitCode": c.exit, "StartedAt": c.started, "FinishedAt": c.finished},
		"RestartCount":    c.restarts,
		"NetworkSettings": map[string]any{"Ports": map[string]any{}, "Networks": networks},
	})
}

// renewBase is a container's settings as container_deploy writes them.
func (e *imgEnv) renewBase(entry string) map[string]any {
	src, _ := images.MountSource("mohiguide", entry, "app.conf")
	return map[string]any{
		"Image": pinnedPrev, "Cmd": []any{"serve", "--fast"}, "Entrypoint": []any{"/bin/app"},
		"Env": []any{"PASSWORD=" + secret, "PATH=/usr/bin"}, "User": "1000",
		"ExposedPorts": map[string]any{"80/tcp": map[string]any{}},
		"Healthcheck":  map[string]any{"Test": []any{"CMD", "true"}, "Interval": 5e9, "StartInterval": 1e9},
		"HostConfig": map[string]any{
			"PortBindings": map[string]any{"80/tcp": []any{map[string]any{"HostIp": "127.0.0.1", "HostPort": "8080"}}},
			"Mounts": []any{
				map[string]any{"Type": "volume", "Source": "mohiguide-data", "Target": "/data", "ReadOnly": false},
				map[string]any{"Type": "bind", "Source": src, "Target": "/etc/app.conf", "ReadOnly": true},
			},
			"RestartPolicy": map[string]any{"Name": "unless-stopped"}, "NetworkMode": "deploybot-mohiguide",
			"CgroupnsMode": "private", "PidsLimit": 1024.0, "Memory": 268435456.0, "MemorySwap": 268435456.0,
			"LogConfig": map[string]any{"Type": "json-file", "Config": map[string]any{"max-size": "10m", "max-file": "3"}},
			"CapDrop":   []any{"NET_RAW"}, "SecurityOpt": []any{"no-new-privileges"},
		},
		"NetworkingConfig": map[string]any{"EndpointsConfig": map[string]any{
			"deploybot-mohiguide": map[string]any{"Aliases": []any{entry}}, "deploybot-shared-db": map[string]any{},
		}},
	}
}

// seed adds an owned container with real settings and an old log line.
func (e *imgEnv) seed(name, state string, body map[string]any) string {
	id := e.fake.add(name, state, pinnedPrev, e.labels("web"))
	e.fake.byID[id].body = mustJSON(e.t, body)
	e.fake.byID[id].oldest = oldLine
	return id
}

func (e *imgEnv) web(verb string) []byte { return e.call(verb, mustJSON(e.t, entryReq("web"))) }

func (e *imgEnv) wantIDs(want map[string]string) {
	e.t.Helper()
	got := map[string]string{}
	e.fake.mu.Lock()
	for name, c := range e.fake.ctrs {
		got[name] = c.id + " " + c.state
	}
	e.fake.mu.Unlock()
	if !reflect.DeepEqual(got, want) {
		e.t.Fatalf("containers %v, want %v", got, want)
	}
}

func TestRenewKeepsSettings(t *testing.T) {
	e := newImgEnv(t, imagePolicy)
	root := e.useStore(t)
	plantSlot(t, root, "mohiguide-web", map[string]string{"app.conf": "x"})
	old := e.seed("mohiguide-web", "running", e.renewBase("web"))
	raw := e.web(images.VerbRenew)
	var id images.IDResponse
	if imgCode(t, raw) != "" || json.Unmarshal(raw, &id) != nil {
		t.Fatalf("%s", raw)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatal("answer holds a secret")
	}
	e.wantIDs(map[string]string{"mohiguide-web": id.ContainerID + " running", "mohiguide-web-old": old + " exited"})
	var got map[string]any
	if err := json.Unmarshal(e.fake.byID[id.ContainerID].body, &got); err != nil {
		t.Fatal(err)
	}
	labels := got["Labels"].(map[string]any)
	if labels[images.LabelRenewOf] != old {
		t.Fatalf("labels %v", labels)
	}
	delete(labels, images.LabelRenewOf)
	want := e.renewBase("web")
	want["Labels"] = map[string]any{}
	for k, v := range e.labels("web") {
		want["Labels"].(map[string]any)[k] = v
	}
	// The image's own volume keeps its data under its name.
	h := want["HostConfig"].(map[string]any)
	h["Mounts"] = append(h["Mounts"].([]any), map[string]any{"Type": "volume", "Source": anonVolume, "Target": "/image-data", "ReadOnly": false})
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %s\nwant %s", mustJSON(t, got), mustJSON(t, want))
	}
	if _, err := os.Stat(filepath.Join(root, "mohiguide-web", "app.conf")); err != nil {
		t.Fatal(err)
	}

	// A renewal that is not settled is not renewed again.
	if raw := e.web(images.VerbRenew); imgCode(t, raw) != programs.ReasonConflict {
		t.Fatalf("%s", raw)
	}
	// Healthy: the original and -prev go, with their logs.
	e.fake.add("mohiguide-web-prev", "exited", pinnedPrev, e.labels("web"))
	plantSlot(t, root, "mohiguide-web-prev", map[string]string{"app.conf": "old"})
	if raw := e.web(images.VerbDropKept); imgCode(t, raw) != "" {
		t.Fatalf("%s", raw)
	}
	e.wantIDs(map[string]string{"mohiguide-web": id.ContainerID + " running"})
	if _, err := os.Stat(filepath.Join(root, "mohiguide-web-prev")); !os.IsNotExist(err) {
		t.Fatalf("prev files kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "mohiguide-web", "app.conf")); err != nil {
		t.Fatal(err)
	}
	// The next renewal names the new original, once.
	raw = e.web(images.VerbRenew)
	if imgCode(t, raw) != "" || json.Unmarshal(raw, &id) != nil {
		t.Fatalf("%s", raw)
	}
	if n := strings.Count(string(e.fake.byID[id.ContainerID].body), anonVolume); n != 1 {
		t.Fatalf("image volume mounted %d times", n)
	}
}

func TestRenewUndo(t *testing.T) {
	e := newImgEnv(t, imagePolicy)
	old := e.seed("mohiguide-web", "running", e.renewBase("web"))
	if raw := e.web(images.VerbRenew); imgCode(t, raw) != "" {
		t.Fatalf("%s", raw)
	}
	if raw := e.web(images.VerbRenewUndo); imgCode(t, raw) != "" {
		t.Fatalf("%s", raw)
	}
	e.wantIDs(map[string]string{"mohiguide-web": old + " running"})
	if !e.fake.byID[old].oldest.Equal(oldLine) {
		t.Fatal("the original lost its log")
	}
	// Nothing left to undo.
	if raw := e.web(images.VerbRenewUndo); imgCode(t, raw) != programs.ReasonConflict {
		t.Fatalf("%s", raw)
	}
	e.wantIDs(map[string]string{"mohiguide-web": old + " running"})
}

// The helper stopped between parking the original and making the new one.
func TestRenewUndoWithoutCurrent(t *testing.T) {
	e := newImgEnv(t, imagePolicy)
	root := e.useStore(t)
	old := e.seed("mohiguide-web-old", "exited", e.renewBase("web"))
	// It is all the entry has, so it is not a kept container.
	if raw := e.web(images.VerbDropKept); imgCode(t, raw) != programs.ReasonConflict {
		t.Fatalf("%s", raw)
	}
	// Files in the .new slot belong to a rollback that broke off.
	plantSlot(t, root, "mohiguide-web.new", map[string]string{"app.conf": "x"})
	if raw := e.web(images.VerbRenewUndo); imgCode(t, raw) != programs.ReasonConflict {
		t.Fatalf("%s", raw)
	}
	e.wantIDs(map[string]string{"mohiguide-web-old": old + " exited"})
	if err := os.RemoveAll(filepath.Join(root, "mohiguide-web.new")); err != nil {
		t.Fatal(err)
	}
	if raw := e.web(images.VerbRenewUndo); imgCode(t, raw) != "" {
		t.Fatalf("%s", raw)
	}
	e.wantIDs(map[string]string{"mohiguide-web": old + " running"})
}

func TestRenewStoppedStaysStopped(t *testing.T) {
	e := newImgEnv(t, imagePolicy)
	old := e.seed("mohiguide-web", "exited", e.renewBase("web"))
	raw := e.web(images.VerbRenew)
	var id images.IDResponse
	if imgCode(t, raw) != "" || json.Unmarshal(raw, &id) != nil || id.ContainerID == old {
		t.Fatalf("%s", raw)
	}
	e.wantIDs(map[string]string{"mohiguide-web": id.ContainerID + " created"})
	if _, ok := e.fake.byID[id.ContainerID].labels[images.LabelRenewOf]; ok {
		t.Fatal("a finished renewal is marked unfinished")
	}
}

// A step that fails puts the original back, running, with its log.
func TestRenewStepFails(t *testing.T) {
	for name, brk := range map[string]func(*fakeDocker, string){
		"stop":   func(f *fakeDocker, _ string) { f.stopFail = true },
		"rename": func(f *fakeDocker, _ string) { f.renameLand = 1 },
		"create": func(f *fakeDocker, _ string) { f.createFailMsg = "no such image " + secret },
		"start": func(f *fakeDocker, old string) {
			f.startHook = func(id string) {
				if id != old {
					f.startFailID = id
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newImgEnv(t, imagePolicy)
			var logged strings.Builder
			e.sys.Logf = func(f string, a ...any) { logged.WriteString(strings.TrimSpace(fmt.Sprintf(f, a...)) + "\n") }
			old := e.seed("mohiguide-web", "running", e.renewBase("web"))
			brk(e.fake, old)
			if raw := e.web(images.VerbRenew); imgCode(t, raw) == "" {
				t.Fatalf("%s", raw)
			}
			e.wantIDs(map[string]string{"mohiguide-web": old + " running"})
			if strings.Contains(logged.String(), secret) {
				t.Fatalf("a secret was logged: %s", logged.String())
			}
		})
	}
}

// The caller goes away while the original stops: the steps still end with a
// running container.
func TestRenewCallerGone(t *testing.T) {
	e := newImgEnv(t, imagePolicy)
	old := e.seed("mohiguide-web", "running", e.renewBase("web"))
	e.fake.stopDelay = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	raw := Handle(ctx, images.VerbRenew, mustJSON(t, entryReq("web")), e.sys)
	if imgCode(t, raw) == "" {
		t.Fatalf("%s", raw)
	}
	c := e.fake.ctrs["mohiguide-web"]
	if c == nil || c.state != "running" || (c.id != old && e.fake.ctrs["mohiguide-web-old"] == nil) {
		t.Fatalf("%+v", c)
	}
}

func TestRenewRefusals(t *testing.T) {
	bind := func(src string, ro bool) func(map[string]any) {
		return func(b map[string]any) {
			h := b["HostConfig"].(map[string]any)
			h["Mounts"] = []any{map[string]any{"Type": "bind", "Source": src, "Target": "/x", "ReadOnly": ro}}
		}
	}
	src, _ := images.MountSource("mohiguide", "web", "app.conf")
	for name, tc := range map[string]struct {
		policy string
		label  map[string]string
		image  string
		body   func(map[string]any)
		req    string
		want   string
	}{
		"foreign container":      {label: map[string]string{images.LabelEntry: "api"}, want: programs.ReasonConflict},
		"other host":             {label: map[string]string{images.LabelHost: "0123456789abcdef"}, want: programs.ReasonConflict},
		"image not allowed":      {image: "docker.io/library/caddy@" + digestA, want: programs.ReasonPolicy},
		"image not pinned":       {image: "ghcr.io/joe-and-his-friends/app:latest", want: programs.ReasonPolicy},
		"host network withdrawn": {label: map[string]string{images.LabelHostNetwork: "true"}, want: programs.ReasonPolicy},
		"host path":              {body: bind("/etc/shadow", true), want: programs.ReasonConflict},
		"writable file slot":     {body: bind(src, false), want: programs.ReasonConflict},
		"path out of the slot":   {body: bind(src+"/../../mohiguide-api/app.conf", true), want: programs.ReasonConflict},
		"other log driver": {body: func(b map[string]any) {
			b["HostConfig"].(map[string]any)["LogConfig"] = map[string]any{"Type": "journald"}
		}, want: programs.ReasonConflict},
		"images off":        {policy: "enabled = false\n", want: programs.ReasonPolicy},
		"project withdrawn": {req: `{"project":"other","entry":"web"}`, want: programs.ReasonPolicy},
		"more than a name":  {req: `{"project":"mohiguide","entry":"web","image":"x"}`, want: programs.ReasonBadSpec},
		"bad entry":         {req: `{"project":"mohiguide","entry":"../web"}`, want: programs.ReasonBadSpec},
	} {
		t.Run(name, func(t *testing.T) {
			e := newImgEnv(t, imagePolicy)
			body := e.renewBase("web")
			if tc.body != nil {
				tc.body(body)
			}
			id := e.seed("mohiguide-web", "running", body)
			c := e.fake.byID[id]
			for k, v := range tc.label {
				c.labels[k] = v
			}
			if tc.image != "" {
				c.image = tc.image
			}
			if tc.policy != "" {
				e.setPolicy(tc.policy)
			}
			req := mustJSON(t, entryReq("web"))
			if tc.req != "" {
				req = []byte(tc.req)
			}
			before := len(e.fake.Calls())
			if raw := e.call(images.VerbRenew, req); imgCode(t, raw) != tc.want {
				t.Fatalf("%s, want %s", raw, tc.want)
			}
			if mutatedSince(e, before) {
				t.Fatal("a refused renewal changed something")
			}
		})
	}
	t.Run("no container", func(t *testing.T) {
		e := newImgEnv(t, imagePolicy)
		if raw := e.web(images.VerbRenew); imgCode(t, raw) != programs.ReasonConflict {
			t.Fatalf("%s", raw)
		}
	})
}

func TestDropKeptForeign(t *testing.T) {
	for _, name := range []string{"mohiguide-web-prev", "mohiguide-web-old"} {
		e := newImgEnv(t, imagePolicy)
		e.seed("mohiguide-web", "running", e.renewBase("web"))
		e.fake.add(name, "exited", pinnedPrev, e.labels("api"))
		before := len(e.fake.Calls())
		if raw := e.web(images.VerbDropKept); imgCode(t, raw) != programs.ReasonConflict || mutatedSince(e, before) {
			t.Fatalf("%s: %s", name, raw)
		}
	}
}

func TestLogAge(t *testing.T) {
	e := newImgEnv(t, imagePolicy)
	e.seed("mohiguide-web", "running", e.renewBase("web"))
	job := e.renewBase("web")
	job["HostConfig"].(map[string]any)["RestartPolicy"] = map[string]any{"Name": "no"}
	prev := e.seed("mohiguide-web-prev", "exited", job)
	e.fake.byID[prev].oldest = time.Time{}
	saved := oldLine.Add(48 * time.Hour)
	e.fake.ctrs["mohiguide-web"].tail = saved
	before := len(e.fake.Calls())
	raw := e.web(images.VerbLogAge)
	var got images.LogAge
	if imgCode(t, raw) != "" || images.Decode(raw, &got) != nil {
		t.Fatalf("%s", raw)
	}
	line, tail := oldLine.Format(time.RFC3339Nano), saved.Format(time.RFC3339Nano)
	want := images.LogAge{
		Current: &images.LogAgeView{State: "running", Restarts: true, OldestLine: &line, SavedLine: &tail},
		Prev:    &images.LogAgeView{State: "exited"},
	}
	if !reflect.DeepEqual(got, want) || strings.Contains(string(raw), secret) || mutatedSince(e, before) {
		t.Fatalf("%s", raw)
	}
	// Unknown project or a wrong shape reads nothing.
	for _, req := range []string{`{"project":"other","entry":"web"}`, `{"project":"mohiguide","entry":"web","lines":1}`} {
		before := len(e.fake.Calls())
		if raw := e.call(images.VerbLogAge, []byte(req)); imgCode(t, raw) == "" || len(e.fake.Calls()) != before {
			t.Fatalf("%s", raw)
		}
	}
	// A parked original: unsettled only while it is the current one's.
	old := e.seed("mohiguide-web-old", "exited", e.renewBase("web"))
	for label, want := range map[string]bool{"": false, old: true} {
		e.fake.ctrs["mohiguide-web"].labels[images.LabelRenewOf] = label
		got = images.LogAge{}
		if raw := e.web(images.VerbLogAge); images.Decode(raw, &got) != nil || got.Parked == nil || got.Unsettled != want {
			t.Fatalf("label %q: %s", label, raw)
		}
	}
}

func TestEdgeRenew(t *testing.T) {
	e := newEdgeEnv(t, edgePolicy)
	hash := edge.HashConfig([]byte(edgeConfigA))
	old := e.fake.add(edge.ContainerName, "running", edge.Image, e.edgeLabels(hash))
	e.fake.byID[old].oldest = oldLine
	e.writeConfig(withParts(edgeConfigA))
	var age edge.LogAgeResult
	raw := e.call(edge.VerbLogAge, []byte("{}"))
	if json.Unmarshal(raw, &age) != nil || age.State != edge.StateRunning || age.OldestLine == nil || *age.OldestLine != oldLine.Format(time.RFC3339Nano) {
		t.Fatalf("%s", raw)
	}
	r := edgeDecode(t, e.call(edge.VerbRenew, []byte("{}")))
	if r.Outcome != edge.OutcomeStarted || r.ConfigHash != hash {
		t.Fatalf("%+v", r)
	}
	c := e.fake.ctrs[edge.ContainerName]
	if c == nil || c.id == old || c.state != "running" || !reflect.DeepEqual(c.labels, e.edgeLabels(hash)) || e.config() != withParts(edgeConfigA) {
		t.Fatalf("%+v config %q", c, e.config())
	}
}

func TestEdgeRenewRefusals(t *testing.T) {
	hash := edge.HashConfig([]byte(edgeConfigA))
	for name, tc := range map[string]struct {
		state, policy, req string
		config             bool
		want               string
	}{
		"off":       {"running", "enabled = false\n", "{}", true, edge.ReasonDisabled},
		"stopped":   {"exited", edgePolicy, "{}", true, edge.ReasonConflict},
		"absent":    {"", edgePolicy, "{}", true, edge.ReasonConflict},
		"no config": {"running", edgePolicy, "{}", false, edge.ReasonConflict},
		"a config":  {"running", edgePolicy, `{"config":{}}`, true, edge.ReasonBadSpec},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEdgeEnv(t, tc.policy)
			if tc.state != "" {
				e.fake.add(edge.ContainerName, tc.state, edge.Image, e.edgeLabels(hash))
			}
			if tc.config {
				e.writeConfig(withParts(edgeConfigA))
			}
			before := len(e.fake.Calls())
			if r := edgeDecode(t, e.call(edge.VerbRenew, []byte(tc.req))); r.Error != tc.want {
				t.Fatalf("%+v", r)
			}
			if mutatedSince(e.imgEnv, before) {
				t.Fatal("a refused renewal changed something")
			}
		})
	}
}

// The v1.44 verbs that change something wait for an upgrade; reading does not.
func TestRenewVerbsMutate(t *testing.T) {
	for verb, want := range map[string]bool{
		images.VerbRenew: true, images.VerbRenewUndo: true, images.VerbDropKept: true, edge.VerbRenew: true,
		images.VerbLogAge: false, edge.VerbLogAge: false,
	} {
		if !programs.KnownVerb(verb) || mutatingVerb(verb) != want {
			t.Errorf("%s", verb)
		}
	}
}
