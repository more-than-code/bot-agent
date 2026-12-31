package edge

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The parts are valid JSON in the right places, and taking them out gives the
// server's bytes back, for every config the API's generator makes.
func TestLogPartsRoundTrip(t *testing.T) {
	files, _ := filepath.Glob("testdata/*.json")
	if len(files) < 4 {
		t.Fatal(files)
	}
	cfgs := map[string][]byte{
		"good":        []byte(goodConfig),
		"no servers":  []byte(`{"admin":{"listen":"unix//run/edge/admin.sock"},"apps":{}}`),
		"two servers": []byte(strings.Replace(goodConfig, `"s":{`, `"r":{"routes":[],"listen":[":443"]},"s":{`, 1)),
	}
	for _, f := range files {
		cfgs[f] = compactFile(t, f)
	}
	for name, cfg := range cfgs {
		if _, err := ParseApply(applyFor(cfg)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		before := bytes.Clone(cfg)
		out, err := AddLogParts(cfg)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !bytes.Equal(cfg, before) {
			t.Fatalf("%s: input changed", name)
		}
		if back, ok := StripLogParts(out); !ok || !bytes.Equal(back, cfg) {
			t.Fatalf("%s: strip %v\n%s", name, ok, back)
		}
		var got map[string]any
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got["logging"] == nil {
			t.Fatalf("%s: no logging", name)
		}
		apps := got["apps"].(map[string]any)
		if http, ok := apps["http"].(map[string]any); ok {
			for server, s := range http["servers"].(map[string]any) {
				if s.(map[string]any)["errors"] == nil {
					t.Fatalf("%s: server %s has no errors", name, server)
				}
			}
		}
		// The allowlist did not grow: the result is not a config a server may send.
		if _, err := ParseApply(applyFor(out)); err == nil {
			t.Fatalf("%s: config with the parts accepted", name)
		}
	}
}

func TestAddLogPartsRefuses(t *testing.T) {
	for name, cfg := range map[string]string{
		"escaped value": strings.Replace(goodConfig, `":443"`, `"\u003a443"`, 1),
		"escaped key":   strings.Replace(goodConfig, `"listen":[`, `"\u006cisten":[`, 1),
		"one of two":    strings.Replace(goodConfig, `"s":{`, `"r":{"listen":["\u003a443"],"routes":[]},"s":{`, 1),
	} {
		// The schema reads these as :443, so only AddLogParts can refuse them.
		if _, err := ParseApply(applyFor([]byte(cfg))); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := AddLogParts([]byte(cfg)); SpecPath(err) != "apps.http.servers" {
			t.Fatalf("%s: %v", name, err)
		}
	}
	var many strings.Builder
	for i := 0; many.Len() < MaxConfig-1000; i++ {
		many.WriteString(`"` + strconv.Itoa(i) + `":{"listen":[":443"],"routes":[]},`)
	}
	big := strings.Replace(goodConfig, `"s":{`, many.String()+`"s":{`, 1)
	if _, err := AddLogParts([]byte(big)); len(big) > MaxConfig || SpecPath(err) != "config" {
		t.Fatalf("over MaxApplied: %d bytes, %v", len(big), err)
	}
}

func TestStripLogPartsRefuses(t *testing.T) {
	out, err := AddLogParts([]byte(goodConfig))
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string]string{
		"empty":           "",
		"server's config": goodConfig,
		"only logging":    strings.Replace(string(out), errorsPart, "", 1),
		"only errors":     strings.Replace(string(out), loggingPart, "", 1),
		"other filter":    strings.Replace(string(out), `"uri":{"filter":"delete"},`, "", 1),
	} {
		if _, ok := StripLogParts([]byte(b)); ok {
			t.Fatalf("%s accepted", name)
		}
	}
}

// scripts/edgelog tests the parts on a Caddy version of its own. It has to
// be the version of the pinned image.
func TestEdgeLogTestUsesPinnedCaddy(t *testing.T) {
	mod, err := os.ReadFile("../../../scripts/edgelog/go.mod")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s*(?:require )?github\.com/caddyserver/caddy/v2 (\S+)`).FindSubmatch(mod)
	if m == nil || string(m[1]) != PinnedCaddy {
		t.Fatalf("scripts/edgelog tests Caddy %s, the pinned image is %s", m, PinnedCaddy)
	}
}
