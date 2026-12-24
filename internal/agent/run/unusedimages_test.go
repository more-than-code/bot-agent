package run

import (
	"context"
	"strings"
	"testing"

	"github.com/more-than-code/bot-agent/internal/agent/policy"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
	"github.com/more-than-code/bot-agent/internal/agent/unusedimages"
)

func TestUnusedImageTasks(t *testing.T) {
	id := "sha256:" + strings.Repeat("a", 64)
	other := "sha256:" + strings.Repeat("b", 64)
	cleanup := dfImagesOn
	cleanup.ImageCleanup = true
	list := `"images":[{"id":"` + id + `","refs":["app:1"],"size":5,"created":null,"pullable":false}],"more":false`
	remove := `{"ids":["` + id + `"]}`
	failed := func(code string) string { return `{"outcome":"failed","reason":"` + code + `"}` }
	for _, tc := range []struct {
		name, kind, spec string
		pol              policy.Policy
		reply            string
		err              error
		payload          string
	}{
		{"list", unusedimages.List, `{}`, dfImagesOn, `{` + list + `}`, nil, `{"outcome":"ok",` + list + `}`},
		{"list, edge only", unusedimages.List, `{}`, policy.Policy{Exists: true, Valid: true, Edge: true}, `{"images":[],"more":false}`, nil, `{"outcome":"ok","images":[],"more":false}`},
		{"list, disabled", unusedimages.List, `{}`, policy.Policy{Exists: true, Valid: true}, ``, nil, failed("docker_usage_disabled")},
		{"list, bad id", unusedimages.List, `{}`, dfImagesOn, strings.Replace(`{`+list+`}`, id, "x", 1), nil, failed("docker_unavailable")},
		{"list, timeout", unusedimages.List, `{}`, dfImagesOn, `{"error":"timeout"}`, nil, failed("timeout")},
		{"remove", unusedimages.Remove, remove, cleanup, `{"results":[{"id":"` + id + `","result":"removed"}]}`, nil, `{"outcome":"ok","results":[{"id":"` + id + `","result":"removed"}]}`},
		{"remove, another id", unusedimages.Remove, remove, cleanup, `{"results":[{"id":"` + other + `","result":"removed"}]}`, nil, failed("docker_unavailable")},
		{"remove, unknown result", unusedimages.Remove, remove, cleanup, `{"results":[{"id":"` + id + `","result":"gone"}]}`, nil, failed("docker_unavailable")},
		{"remove, switched off since", unusedimages.Remove, remove, cleanup, `{"error":"policy_denied"}`, nil, failed("policy_denied")},
		{"remove, upgrade", unusedimages.Remove, remove, cleanup, `{"error":"busy"}`, nil, failed("busy")},
		{"remove, free text", unusedimages.Remove, remove, cleanup, `{"error":"/etc/shadow"}`, nil, failed("docker_unavailable")},
		{"remove, transport", unusedimages.Remove, remove, cleanup, ``, errHelper, failed("docker_unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, h := dfAgent(t, tc.pol, func(v string, b []byte) ([]byte, error) {
				if v != tc.kind || string(b) != tc.spec {
					t.Errorf("helper %q %s", v, b)
				}
				return []byte(tc.reply), tc.err
			})
			res := edgeResult(t, a, tc.kind, []byte(tc.spec))
			if !sameJSON(t, payloadJSON(t, res), tc.payload) {
				t.Fatalf("%s", payloadJSON(t, res))
			}
			if ok := strings.Contains(tc.payload, `"ok"`); (res.State == "succeeded") != ok || (res.ErrorCode == nil) != ok {
				t.Fatalf("%s %v", res.State, res.ErrorCode)
			}
			if tc.name == "list, disabled" && len(h.Calls()) != 0 {
				t.Fatal("asked the helper")
			}
		})
	}
}

// Refused before the helper: the switch is off (with its cause), or a spec
// that is not 1 to 50 full image ids.
func TestUnusedImageRejects(t *testing.T) {
	cleanup := dfImagesOn
	cleanup.ImageCleanup = true
	good := `{"ids":["sha256:` + strings.Repeat("a", 64) + `"]}`
	for _, tc := range []struct {
		kind, spec  string
		pol         policy.Policy
		code, cause string
	}{
		{unusedimages.Remove, good, dfImagesOn, "policy_denied", protocol.CauseImageCleanupOff},
		{unusedimages.Remove, good, policy.Policy{Exists: true, Valid: true, ImageCleanup: true}, "policy_denied", protocol.CauseImageCleanupOff},
		{unusedimages.Remove, `{"ids":["nginx"]}`, cleanup, "bad_spec", ""},
		{unusedimages.Remove, `{"ids":[]}`, cleanup, "bad_spec", ""},
		{unusedimages.List, `{"all":true}`, cleanup, "bad_spec", ""},
	} {
		a, h := dfAgent(t, tc.pol, nil)
		rej, _, ok := a.execute(context.Background(), imageTask(tc.kind, []byte(tc.spec), 45))
		if ok || rej.ErrorCode != tc.code || rej.Cause != tc.cause || len(h.Calls()) != 0 {
			t.Fatalf("%s %s: %v %+v", tc.kind, tc.spec, ok, rej)
		}
	}
}

// The flag is always sent, so false means the switch is off, not an old agent.
func TestImageCleanupHello(t *testing.T) {
	cleanup := dfImagesOn
	cleanup.ImageCleanup = true
	for _, tc := range []struct {
		pol  policy.Policy
		want string
	}{{cleanup, `"image_cleanup":true`}, {dfImagesOn, `"image_cleanup":false`}} {
		a, _ := dfAgent(t, tc.pol, nil)
		p, _ := a.helloPrograms()
		if raw := string(mustMarshal(t, p)); !strings.Contains(raw, tc.want) {
			t.Fatal(raw)
		}
	}
}
