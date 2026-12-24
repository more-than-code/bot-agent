package images

import (
	"encoding/json"
	"testing"
)

func TestPrivatePort(t *testing.T) {
	spec := func(p Port) ImageSpec {
		return ImageSpec{Kind: "service", Image: "ghcr.io/acme/web:1", Ports: []Port{p}}
	}
	private := spec(Port{Host: 8080, Container: 80, Private: true})
	if f := private.Validate(); f != "" || !private.PrivatePorts() {
		t.Fatalf("field %q private %v", f, private.PrivatePorts())
	}
	both := spec(Port{Host: 8080, Container: 80, Private: true, Public: true})
	if f := both.Validate(); f != "ports" {
		t.Fatalf("public and private: %q", f)
	}
	if spec(Port{Host: 8080, Container: 80, Public: true}).PrivatePorts() {
		t.Fatal("a public port is not private")
	}
	host := NetworkHost
	private.Network = &host
	if private.PrivatePorts() {
		t.Fatal("private has no effect with network host")
	}
	// The key is written only when true.
	for want, p := range map[string]Port{
		`{"host":1,"container":2,"public":false}`:                {Host: 1, Container: 2},
		`{"host":1,"container":2,"public":false,"private":true}`: {Host: 1, Container: 2, Private: true},
	} {
		if b, err := json.Marshal(p); err != nil || string(b) != want {
			t.Fatalf("%s %v", b, err)
		}
	}
}
