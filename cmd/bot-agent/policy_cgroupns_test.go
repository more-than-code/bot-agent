package main

import (
	"strings"
	"testing"
)

// v1.24: policy check prints container_cgroupns, host when root set it,
// and refuses a value other than "private" or "host".
func TestPolicyCheckContainerCgroupns(t *testing.T) {
	out, err := runPolicyCheck(t, writePolicy(t, "container_cgroupns = \"host\"\n"))
	if err != nil || !strings.HasSuffix(out, "console_policy=false\ncontainer_cgroupns=host\nprivate_interface=\nimage_cleanup=false\n") {
		t.Fatalf("%v %q", err, out)
	}
	out, err = runPolicyCheck(t, writePolicy(t, "container_cgroupns = \"Host\"\n"))
	if err == nil || out != "invalid: parse\n" {
		t.Fatalf("%v %q", err, out)
	}
}

// v1.34: policy check prints private_interface last, empty when it is off.
func TestPolicyCheckPrivateInterface(t *testing.T) {
	out, err := runPolicyCheck(t, writePolicy(t, "private_interface = \"tailscale0\"\n"))
	if err != nil || !strings.HasSuffix(out, "container_cgroupns=private\nprivate_interface=tailscale0\nimage_cleanup=false\n") {
		t.Fatalf("%v %q", err, out)
	}
	out, err = runPolicyCheck(t, writePolicy(t, "private_interface = \"docker0\"\n"))
	if err == nil || out != "invalid: parse\n" {
		t.Fatalf("%v %q", err, out)
	}
}
