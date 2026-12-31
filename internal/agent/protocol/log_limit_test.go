package protocol

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestValidateLogLimit(t *testing.T) {
	cases := []struct {
		name string
		set  map[string]any
		ok   bool
	}{
		{"ok", nil, true},
		{"the edge", map[string]any{"project": ""}, true},
		{"error", map[string]any{"result": "error", "entry": "web", "reason": "unhealthy"}, true},
		{"error without an entry", map[string]any{"result": "error", "reason": "failed"}, true},
		{"edge error", map[string]any{"project": "", "result": "error", "reason": "refused"}, true},
		{"edge error with an entry", map[string]any{"project": "", "result": "error", "entry": "web", "reason": "refused"}, false},
		{"ok with a reason", map[string]any{"reason": "busy"}, false},
		{"error without a reason", map[string]any{"result": "error"}, false},
		{"free text", map[string]any{"result": "error", "reason": "it broke"}, false},
		{"bad result", map[string]any{"result": "maybe"}, false},
		{"bad project", map[string]any{"project": "Acme"}, false},
		{"bad entry", map[string]any{"result": "error", "entry": "web_1", "reason": "down"}, false},
		{"6 days", map[string]any{"days": 6}, false},
		{"366 days", map[string]any{"days": 366}, false},
		{"bad time", map[string]any{"at": "yesterday"}, false},
		{"unknown key", map[string]any{"extra": 1}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := map[string]any{
				"v": 1, "type": "log_limit", "project": "acme", "days": 30, "at": "2027-01-20T14:10:00Z",
				"result": "ok", "entry": "", "reason": "",
			}
			for k, v := range tc.set {
				m[k] = v
			}
			raw, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if err := ValidateAgent(raw); (err == nil) != tc.ok {
				t.Fatalf("err %v, want ok=%v: %s", err, tc.ok, raw)
			}
		})
	}
}

func TestClampLogLimits(t *testing.T) {
	var in Config
	if err := json.Unmarshal([]byte(`{"log_limits":{"projects":[
		{"project":"acme","days":1,"hour":-1,"tz":"UTC"},{"project":"acme","days":30,"hour":3,"tz":"UTC"},
		{"project":"No","days":30,"hour":3,"tz":"UTC"},{"project":"blog","days":900,"hour":24,"tz":""}],
		"edge":{"days":30,"hour":3,"tz":"Pacific/Auckland"}}}`), &in); err != nil {
		t.Fatal(err)
	}
	out, _ := ClampConfig(in)
	want := &LogLimits{
		Projects: []ProjectLogLimit{{"acme", LogLimit{7, 0, "UTC"}}, {"blog", LogLimit{365, 23, ""}}},
		Edge:     &LogLimit{30, 3, "Pacific/Auckland"},
	}
	if !reflect.DeepEqual(out.LogLimits, want) {
		t.Fatalf("%+v", out.LogLimits)
	}
	if out, _ := ClampConfig(Config{}); out.LogLimits != nil {
		t.Fatal("a limit from nothing")
	}
}
