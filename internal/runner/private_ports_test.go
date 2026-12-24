package runner

import (
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/policy"
	"github.com/more-than-code/bot-agent/internal/agent/privateaddr"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
)

const privatePolicy = imagePolicy + "private_interface = \"tailscale0\"\n"

// oneAddr is a host whose interface name has one address.
func oneAddr(name, addr string) privateaddr.Lookup {
	return func(n string) ([]netip.Addr, bool) {
		if n != name {
			return nil, false
		}
		return []netip.Addr{netip.MustParseAddr(addr)}, true
	}
}

func privateDeploy() images.DeployRequest {
	req := serviceDeploy(hashC)
	req.Spec.Ports = []images.Port{{Host: 8080, Container: 80, Private: true}, {Host: 9090, Container: 90}}
	return req
}

// v1.34: a private port is published on loopback and on the address the
// helper read from the policy's interface; another port is unchanged.
func TestPrivatePortBindings(t *testing.T) {
	e := newImgEnv(t, privatePolicy)
	e.sys.interfaces = oneAddr("tailscale0", "100.101.102.103")
	if code := imgCode(t, e.call(images.VerbDeploy, mustJSON(t, privateDeploy()))); code != "" {
		t.Fatal(code)
	}
	got := string(e.fake.body(http.MethodPost, "/containers/create"))
	want := `"PortBindings":{"80/tcp":[{"HostIp":"127.0.0.1","HostPort":"8080"},{"HostIp":"100.101.102.103","HostPort":"8080"}],"90/tcp":[{"HostIp":"127.0.0.1","HostPort":"9090"}]}`
	if !strings.Contains(got, want) {
		t.Fatalf("create body: %s", got)
	}
}

// Without private_interface the deploy is policy_denied before any Engine
// call, and public with private is bad_spec.
func TestPrivatePortRefused(t *testing.T) {
	e := newImgEnv(t, imagePolicy)
	e.sys.interfaces = oneAddr("tailscale0", "100.101.102.103")
	if code := imgCode(t, e.call(images.VerbDeploy, mustJSON(t, privateDeploy()))); code != programs.ReasonPolicy {
		t.Fatalf("no key: %q", code)
	}
	e.setPolicy(strings.Replace(privatePolicy, "allow_public_ports = false", "allow_public_ports = true", 1))
	both := privateDeploy()
	both.Spec.Ports[0].Public = true
	if code := imgCode(t, e.call(images.VerbDeploy, mustJSON(t, both))); code != programs.ReasonBadSpec {
		t.Fatalf("public and private: %q", code)
	}
	if len(e.fake.Calls()) != 0 {
		t.Fatal("docker was called")
	}
}

// No usable address: the fixed reason, no Engine call, and the running
// container is untouched. The same deploy works once the address is there.
func TestPrivateAddressUnavailable(t *testing.T) {
	for name, lookup := range map[string]privateaddr.Lookup{
		"missing": oneAddr("wt0", "100.101.102.103"),
		"public":  oneAddr("tailscale0", "203.0.113.5"),
	} {
		e := newImgEnv(t, privatePolicy)
		sink := &logSink{}
		e.sys.Logf = sink.logf
		e.sys.interfaces = lookup
		cur := e.fake.add("mohiguide-web", "running", "alpine:latest", e.labels("web"))
		raw := e.call(images.VerbDeploy, mustJSON(t, privateDeploy()))
		if string(raw) != `{"error":"private_address_unavailable"}` {
			t.Fatalf("%s: %s", name, raw)
		}
		if calls := e.fake.Calls(); len(calls) != 0 {
			t.Fatalf("%s: %v", name, calls)
		}
		if currentByID(e, cur) == nil || e.fake.ctrs["mohiguide-web"].state != "running" {
			t.Fatalf("%s: current container touched", name)
		}
		if !sink.has("bot-agent-runner: private_interface tailscale0 is down, missing, or does not have exactly one private IPv4 address") {
			t.Fatalf("%s: log %v", name, sink.lines)
		}
		e.sys.interfaces = oneAddr("tailscale0", "100.101.102.103")
		if code := imgCode(t, e.call(images.VerbDeploy, mustJSON(t, privateDeploy()))); code != "" {
			t.Fatalf("%s: retry %s", name, code)
		}
	}
}

// With network "host" private has no effect: no key and no address needed.
func TestPrivatePortHostNetwork(t *testing.T) {
	e := newImgEnv(t, imagePolicy+hostNetLine)
	e.sys.interfaces = func(string) ([]netip.Addr, bool) {
		t.Fatal("interface read")
		return nil, false
	}
	req := serviceDeploy(hashC)
	req.Spec = hostNetSpec()
	req.Spec.Ports = []images.Port{{Host: 8080, Container: 8080, Private: true}}
	if code := imgCode(t, e.call(images.VerbDeploy, mustJSON(t, req))); code != "" {
		t.Fatal(code)
	}
	if got := string(e.fake.body(http.MethodPost, "/containers/create")); strings.Contains(got, "PortBindings") {
		t.Fatalf("create body: %s", got)
	}
}

// buildCreate itself never publishes a private port without an address.
func TestBuildCreatePrivateNeedsAddress(t *testing.T) {
	spec := literalSpec()
	spec.Ports[0].Private = true
	if _, code := literalCreate("mohiguide", spec); code != programs.ReasonBadSpec {
		t.Fatalf("code %q", code)
	}
}

// The console's policy rewrite keeps root's private_interface line.
func TestRewriteKeepsPrivateInterface(t *testing.T) {
	out := string(policy.Rewrite([]byte("private_interface = \"wt0\"\nedge = false\n"), policy.Managed{Edge: true}))
	if !strings.HasPrefix(out, "private_interface = \"wt0\"\nedge = true\n") {
		t.Fatalf("%q", out)
	}
}
