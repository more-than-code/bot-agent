package run

import (
	"bytes"
	"encoding/json"
	"net/netip"
	"strings"
	"testing"

	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/policy"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

// v1.34: hello.programs.private_ports in its three states, read again for
// every hello, and absent when the policy is invalid.
func TestHelloPrivatePorts(t *testing.T) {
	addr := "100.101.102.103"
	up := true
	a := &agent{opt: Options{Log: stdLog(&bytes.Buffer{}), Interfaces: func(name string) ([]netip.Addr, bool) {
		if name != "tailscale0" {
			t.Fatalf("looked up %q", name)
		}
		return []netip.Addr{netip.MustParseAddr(addr)}, up
	}}}
	hello := func() string {
		p, _ := a.helloPrograms()
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		frame, err := json.Marshal(protocol.Hello{
			V: protocol.Version, Type: "hello", HostID: "h", CredentialID: "c", AgentVersion: protocol.AgentVersion,
			OS: "linux", Arch: "arm64", Capabilities: []string{"metrics", "probe"},
			Programs: p, Services: []protocol.Discovered{}, ServicesComplete: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := protocol.ValidateAgent(frame); err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	a.policy = policy.Policy{Exists: true, Valid: true}
	if got := hello(); !strings.HasSuffix(got, `"private_ports":{"interface":"","address":""}}`) {
		t.Fatalf("off: %s", got)
	}
	a.policy.PrivateInterface = "tailscale0"
	if got := hello(); !strings.HasSuffix(got, `"private_ports":{"interface":"tailscale0","address":"100.101.102.103"}}`) {
		t.Fatalf("on: %s", got)
	}
	addr = "100.64.0.9"
	if got := hello(); !strings.Contains(got, `"address":"100.64.0.9"`) {
		t.Fatalf("changed: %s", got)
	}
	up = false
	if got := hello(); !strings.HasSuffix(got, `"private_ports":{"interface":"tailscale0","address":""}}`) {
		t.Fatalf("down: %s", got)
	}
	a.policy = policy.Policy{Exists: true}
	if got := hello(); strings.Contains(got, "private_ports") {
		t.Fatalf("invalid policy: %s", got)
	}
}

func privateSpec(spec []byte) []byte {
	s := string(spec)
	if strings.Contains(s, `"public":false`) {
		return []byte(strings.Replace(s, `"public":false`, `"public":false,"private":true`, 1))
	}
	return []byte(strings.Replace(s, `"timeout_sec"`, `"ports":[{"host":8080,"container":80,"public":false,"private":true}],"timeout_sec"`, 1))
}

// v1.34: the helper's private address refusal is outcome failed with a line
// and a reason that say why, for a service and for a job. The agent leaves
// the previous job container alone, because the helper may still refuse.
func TestDeployPrivateAddressRefusal(t *testing.T) {
	for name, spec := range map[string][]byte{"service": serviceSpec(false, 5, 8080), "job": jobSpec(30)} {
		a, h, _, seq := imageRun(t)
		a.policy.PrivateInterface = "tailscale0"
		seq.logs = []string{"old log"}
		seq.pre = exitedStatus(0)
		h.fn = func(verb string, body []byte) ([]byte, error) {
			if verb == images.VerbDeploy {
				return refuse("error", programs.ReasonPrivateAddress), nil
			}
			return seq.call(verb, body)
		}
		res := mustImage(t, a, "image_deploy", privateSpec(spec), 60)
		if res.State != "failed" || res.Payload["outcome"] != "failed" {
			t.Fatalf("%s: %+v", name, res)
		}
		lines, _ := res.Payload["lines"].([]any)
		if len(lines) != 2 || lines[0] != "the host's private interface has no usable address" || lines[1] != "old log" {
			t.Fatalf("%s: lines %#v", name, res.Payload["lines"])
		}
		if why, _ := res.Payload["reason"].(string); why != "the host's private interface has no usable address: check the private network on the host" {
			t.Fatalf("%s: reason %q", name, why)
		}
		for _, c := range h.Calls() {
			if c == images.VerbRemove || c == images.VerbStop {
				t.Fatalf("%s: touched the previous container: %v", name, h.Calls())
			}
		}
	}
}
