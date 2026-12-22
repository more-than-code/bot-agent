package tasks

import (
	"strings"
	"testing"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/policy"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

// agent-protocol v1.33: a policy_denied image task names which host check
// refused it, from a fixed set of causes.
func TestPolicyCause(t *testing.T) {
	host := "11111111-1111-4111-8111-111111111111"
	now := time.Now()
	live := protocol.FormatTime(now.Add(time.Minute))
	on := policy.Policy{
		Valid: true, Enabled: true,
		Images: []string{"ghcr.io/acme/*"}, Projects: []string{"acme"},
		SharedNetworks: []policy.SharedNetwork{
			{Name: "ee", Subnet: "10.200.11.0/24", Projects: []string{"other"}},
		},
	}
	off := on
	off.Enabled = false
	off.Images = []string{}
	private := on
	private.PrivateInterface = "tailscale0"
	hostNet := on
	hostNet.HostNetworkProjects = []string{"acme"}
	good := deploySpec(false, "")
	cases := []struct {
		name, kind string
		pol        policy.Policy
		spec       []byte
		code, want string
	}{
		{"images off", "image_deploy", off, good, "policy_denied", protocol.CauseImagesOff},
		{"images off stop", "image_stop", off, []byte(`{"project":"acme","entry":"web"}`), "policy_denied", protocol.CauseImagesOff},
		{"project", "image_deploy", on, []byte(`{"project":"other","entry":"web","spec":{"kind":"service","image":"ghcr.io/acme/web:1","healthy_after_sec":5},"env":{},"registry_auth":null,"force":false,"spec_hash":"` + imgHash + `"}`), "policy_denied", protocol.CauseProject},
		{"project logs", "image_logs", on, []byte(`{"project":"other","entry":"web","lines":5}`), "policy_denied", protocol.CauseProject},
		{"image", "image_deploy", on, deployImage("service", "ghcr.io/kea/web:1"), "policy_denied", protocol.CauseImage},
		{"rollback image", "image_rollback", on, []byte(string(deployImage("service", "docker.io/library/nginx:1"))[:len(deployImage("service", "docker.io/library/nginx:1"))-1] + `,"digest":"` + imgDigest + `"}`), "policy_denied", protocol.CauseImage},
		{"shared network", "image_deploy", on, withNetworks(good, `["ee"]`), "policy_denied", protocol.CauseSharedNetwork},
		{"undefined network", "image_deploy", on, withNetworks(good, `["zz"]`), "policy_denied", protocol.CauseSharedNetwork},
		{"host network", "image_deploy", on, withNetwork(good, `"host"`), "policy_denied", protocol.CauseHostNetwork},
		{"private port", "image_deploy", on, withPrivatePort(good), "policy_denied", protocol.CausePrivatePort},
		{"private port rollback", "image_rollback", on, asRollback(withPrivatePort(good)), "policy_denied", protocol.CausePrivatePort},
		{"private port allowed", "image_deploy", private, withPrivatePort(good), "", ""},
		{"private port on the host network", "image_deploy", hostNet, withNetwork(withPrivatePort(good), `"host"`), "", ""},
		{"private and public", "image_deploy", private, []byte(strings.Replace(string(withPrivatePort(good)), `"public":false`, `"public":true`, 1)), "bad_spec", ""},
		{"accepted", "image_deploy", on, good, "", ""},
		{"bad spec", "image_deploy", on, []byte(`{`), "bad_spec", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := task(host, tc.kind, nil, live, tc.spec)
			code, _ := Decide(task, host, now, nil, Gate{Policy: tc.pol})
			if code != tc.code {
				t.Fatalf("code %q want %q", code, tc.code)
			}
			if got := PolicyCause(task, tc.pol); got != tc.want {
				t.Fatalf("cause %q want %q", got, tc.want)
			}
		})
	}
	// A service set wins before the image checks: no cause.
	if got := PolicyCause(task(host, "image_deploy", protocol.Str("web"), live, good), off); got != "" {
		t.Fatalf("service: cause %q", got)
	}
}

func withPrivatePort(spec []byte) []byte {
	return []byte(strings.Replace(string(spec), `"public":false`, `"public":false,"private":true`, 1))
}

func asRollback(spec []byte) []byte {
	return []byte(strings.TrimSuffix(string(spec), "}") + `,"digest":"` + imgDigest + `"}`)
}

func TestValidRejectCause(t *testing.T) {
	for _, ok := range []string{"images_off", "project", "image", "digest", "shared_network", "host_network", "private_port"} {
		if !protocol.ValidRejectCause(ok) {
			t.Fatalf("refused %q", ok)
		}
	}
	for _, bad := range []string{"", "Image", "images", "acme", "ghcr.io/acme/web"} {
		if protocol.ValidRejectCause(bad) {
			t.Fatalf("accepted %q", bad)
		}
	}
}
