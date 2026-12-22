package protocol

import (
	"strings"
	"testing"
)

func TestClampAndFilter(t *testing.T) {
	in := Config{
		MetricsIntervalSec: 1,
		ProcessIntervalSec: 1000,
		HealthChecks:       make([]HealthCheck, 51),
	}
	in.HealthChecks[0] = HealthCheck{ID: "ok", Service: "nginx", Protocol: "http", Port: 80, IntervalSec: 10, ExpectStatusMin: 200, ExpectStatusMax: 299}
	in.HealthChecks[1] = HealthCheck{ID: "udp", Service: "nginx", Protocol: "udp", Port: 80, IntervalSec: 0}
	in.HealthChecks[2] = HealthCheck{ID: "missing", Service: "gone", Protocol: "tcp", Port: 80}
	in.HealthChecks[3] = HealthCheck{ID: "port", Service: "nginx", Protocol: "tcp", Port: 22}
	in.HealthChecks[50] = HealthCheck{ID: "extra"}
	out, dropped := ClampConfig(in)
	if out.MetricsIntervalSec != 5 || out.ProcessIntervalSec != 300 {
		t.Fatalf("intervals %d %d", out.MetricsIntervalSec, out.ProcessIntervalSec)
	}
	if len(out.HealthChecks) != 50 || len(dropped) != 1 || dropped[0] != "extra" {
		t.Fatalf("cap %d %v", len(out.HealthChecks), dropped)
	}
	if out.HealthChecks[0].IntervalSec != 30 || out.HealthChecks[1].IntervalSec != 60 {
		t.Fatalf("health intervals %+v", out.HealthChecks[:2])
	}
	def, _ := ClampConfig(Config{})
	if def.MetricsIntervalSec != 10 || def.ProcessIntervalSec != 60 {
		t.Fatalf("defaults %+v", def)
	}
	keep, drop := FilterHealthChecks(out.HealthChecks, []Discovered{{Name: "nginx", Ports: []int{80}}})
	if len(keep) != 1 || keep[0].ID != "ok" {
		t.Fatalf("keep %+v", keep)
	}
	gotDrop := map[string]bool{}
	for _, id := range drop {
		gotDrop[id] = true
	}
	for _, id := range []string{"udp", "missing", "port"} {
		if !gotDrop[id] {
			t.Fatalf("missing drop %s in %v", id, drop)
		}
	}
	if Heartbeat(0) != 20 || Heartbeat(20) != 20 || Heartbeat(120) != 120 || Heartbeat(121) != 20 {
		t.Fatal("heartbeat")
	}
}

func TestValidateMetrics(t *testing.T) {
	ts := "2026-10-13T12:00:00Z"
	good := `{"v":1,"type":"metrics","batch_id":"11111111-1111-4111-8111-111111111111","samples":[` +
		`{"m":"cpu","t":"` + ts + `","tags":{"cpu":"cpu-total"},"f":{"usage_user":10,"usage_system":5,"usage_idle":80,"usage_iowait":5}},` +
		`{"m":"net","t":"` + ts + `","tags":{"interface":"eth0"},"f":{"bytes_recv":1,"bytes_sent":2}},` +
		`{"m":"process","t":"` + ts + `","tags":{"pid":"1","process_name":"init","user":"root","cmdline":"init"},"f":{"memory_rss":1,"memory_usage":0,"num_threads":1,"started_at":"` + ts + `"}}` +
		`]}`
	if err := ValidateAgent([]byte(good)); err != nil {
		t.Fatal(err)
	}
	bad := []string{
		strings.Replace(good, `"interface":"eth0"`, `"interface":"lo"`, 1),
		strings.Replace(good, `"usage_iowait":5`, `"usage_iowait":5,"usage_guest":1`, 1),
		strings.Replace(good, `"m":"cpu"`, `"m":"foo"`, 1),
		`{"v":1,"type":"metrics","batch_id":"not-a-uuid","samples":[]}`,
	}
	for _, raw := range bad {
		if err := ValidateAgent([]byte(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	long := strings.Repeat("a", CmdlineMax+1)
	proc := `{"v":1,"type":"metrics","batch_id":"11111111-1111-4111-8111-111111111111","samples":[{"m":"process","t":"` + ts + `","tags":{"pid":"1","process_name":"init","user":"root","cmdline":"` + long + `"},"f":{"memory_rss":1,"memory_usage":0,"num_threads":1,"started_at":"` + ts + `"}}]}`
	if err := ValidateAgent([]byte(proc)); err == nil {
		t.Fatal("accepted long cmdline")
	}
	health := `{"v":1,"type":"metrics","batch_id":"11111111-1111-4111-8111-111111111111","samples":[{"m":"health","t":"` + ts + `","tags":{"service":"nginx","check_id":"live","protocol":"http","port":"8080"},"f":{"result":"success","http_status":200,"latency_ms":1.5}}]}`
	if err := ValidateAgent([]byte(health)); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAgent([]byte(strings.Replace(health, `"port":"8080"`, `"port":8080`, 1))); err == nil {
		t.Fatal("accepted numeric port tag")
	}
	docker := `{"v":1,"type":"metrics","batch_id":"11111111-1111-4111-8111-111111111111","samples":[{"m":"health","t":"` + ts + `","tags":{"service":"web","protocol":"docker"},"f":{"result":"success","http_status":null,"latency_ms":null}}]}`
	if err := ValidateAgent([]byte(docker)); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAgent([]byte(strings.Replace(docker, `"result":"success"`, `"result":"unhealthy"`, 1))); err != nil {
		t.Fatal(err)
	}
	rejected := []string{
		strings.Replace(docker, `"protocol":"docker"`, `"protocol":"docker","check_id":"live"`, 1),
		strings.Replace(docker, `"protocol":"docker"`, `"protocol":"docker","port":"80"`, 1),
		strings.Replace(docker, `"http_status":null`, `"http_status":200`, 1),
		strings.Replace(docker, `"latency_ms":null`, `"latency_ms":1.5`, 1),
		strings.Replace(docker, `"result":"success"`, `"result":"timeout"`, 1),
		strings.Replace(health, `"latency_ms":1.5`, `"latency_ms":null`, 1),
		strings.Replace(health, `"result":"success"`, `"result":"unhealthy"`, 1),
		strings.Replace(health, `"port":"8080"`, `"port":"0"`, 1),
		strings.Replace(health, `"check_id":"live",`, ``, 1),
		strings.Replace(health, `"protocol":"http"`, `"protocol":"udp"`, 1),
	}
	for _, raw := range rejected {
		if err := ValidateAgent([]byte(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

func TestValidateHelloAndReject(t *testing.T) {
	hello := `{"v":1,"type":"hello","host_id":"11111111-1111-4111-8111-111111111111","credential_id":"22222222-2222-4222-8222-222222222222","agent_version":"0.1.0","os":"linux","arch":"arm64","capabilities":["metrics","probe"],"services":[{"name":"nginx","kind":"systemd","ports":[80],"systemd_unit":"nginx.service","systemd_scope":"system","container_name":null,"process_name":"nginx","pid":1}]}`
	if err := ValidateAgent([]byte(hello)); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAgent([]byte(strings.Replace(hello, `"pid":1}`, `"pid":1,"user":"joe"}`, 1))); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAgent([]byte(strings.Replace(hello, `"pid":1}`, `"pid":1,"user":null}`, 1))); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAgent([]byte(strings.Replace(hello, `"pid":1}`, `"pid":1,"user":1}`, 1))); err == nil {
		t.Fatal("user must be a string or null")
	}
	svc := `{"v":1,"type":"services","services":[{"name":"port-9","kind":"process","ports":[9],"systemd_unit":null,"systemd_scope":null,"container_name":null,"process_name":null,"pid":null,"user":"1234"}]}`
	if err := ValidateAgent([]byte(svc)); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAgent([]byte(strings.Replace(hello, `["metrics","probe"]`, `["probe","metrics"]`, 1))); err == nil {
		t.Fatal("capability order")
	}
	rej := `{"v":1,"type":"task_reject","task_id":"t1","error_code":"wrong_host"}`
	if err := ValidateAgent([]byte(rej)); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAgent([]byte(strings.Replace(rej, "wrong_host", "busy", 1))); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAgent([]byte(strings.Replace(rej, "wrong_host", "nope", 1))); err == nil {
		t.Fatal("bad code")
	}
	if err := ValidateAgent([]byte(strings.Replace(rej, "wrong_host", "policy_denied", 1))); err != nil {
		t.Fatal(err)
	}
	// v1.23: field only with bad_spec, and only a key-name shape.
	withField := `{"v":1,"type":"task_reject","task_id":"t1","error_code":"bad_spec","field":"spec.secret_env"}`
	if err := ValidateAgent([]byte(withField)); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAgent([]byte(strings.Replace(withField, "bad_spec", "forbidden", 1))); err == nil {
		t.Fatal("field with another code")
	}
	if err := ValidateAgent([]byte(strings.Replace(withField, "spec.secret_env", "spec.DB_URL", 1))); err == nil {
		t.Fatal("field shape")
	}
	// v1.33: cause only with policy_denied, and only a fixed value.
	withCause := `{"v":1,"type":"task_reject","task_id":"t1","error_code":"policy_denied","cause":"shared_network"}`
	if err := ValidateAgent([]byte(withCause)); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAgent([]byte(strings.Replace(withCause, "policy_denied", "bad_spec", 1))); err == nil {
		t.Fatal("cause with another code")
	}
	if err := ValidateAgent([]byte(strings.Replace(withCause, "shared_network", "dd", 1))); err == nil {
		t.Fatal("cause value")
	}
	withPrograms := strings.Replace(hello, `"capabilities":["metrics","probe"]`, `"capabilities":["metrics","probe","programs"],"programs":{"enabled":true,"run_as":["joe"],"allow_shell":false,"policy_hash":"`+strings.Repeat("ab", 32)+`"}`, 1)
	if err := ValidateAgent([]byte(withPrograms)); err != nil {
		t.Fatal(err)
	}
	// v1.34: private_ports carries an address only with an interface.
	for pp, ok := range map[string]bool{
		`{"interface":"","address":""}`:                  true,
		`{"interface":"wt0","address":""}`:               true,
		`{"interface":"wt0","address":"100.64.0.1"}`:     true,
		`{"interface":"","address":"100.64.0.1"}`:        false,
		`{"interface":"docker0","address":"172.17.0.1"}`: false,
		`{"interface":"eth0","address":"203.0.113.5"}`:   false,
	} {
		frame := strings.Replace(withPrograms, `"allow_shell":false`, `"allow_shell":false,"private_ports":`+pp, 1)
		if err := ValidateAgent([]byte(frame)); (err == nil) != ok {
			t.Errorf("%s: %v", pp, err)
		}
	}
	disabled := strings.Replace(hello, `"capabilities":["metrics","probe"]`, `"capabilities":["metrics","probe"],"programs":{"enabled":false,"run_as":[],"allow_shell":false,"policy_hash":"`+strings.Repeat("ab", 32)+`"}`, 1)
	if err := ValidateAgent([]byte(disabled)); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAgent([]byte(strings.Replace(hello, `"capabilities":["metrics","probe"]`, `"capabilities":["metrics","probe","programs"]`, 1))); err == nil {
		t.Fatal("programs capability without the object")
	}
	owned := strings.Replace(hello, `"services":[`, `"services":[{"name":"web","kind":"systemd","ports":[3031],"systemd_unit":"deploybot-tour-agent-web.service","systemd_scope":"system","container_name":null,"process_name":null,"pid":null,"user":"joe","owner":{"kind":"program","project":"tour-agent","entry":"web"}},`, 1)
	if err := ValidateAgent([]byte(owned)); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"true", "false"} {
		withFlag := strings.Replace(hello, `"services":[`, `"services_complete":`+flag+`,"services":[`, 1)
		if err := ValidateAgent([]byte(withFlag)); err != nil {
			t.Fatalf("services_complete %s: %v", flag, err)
		}
	}
	encoded, err := Marshal(Hello{
		V: 1, Type: "hello",
		HostID: "11111111-1111-4111-8111-111111111111", CredentialID: "22222222-2222-4222-8222-222222222222",
		AgentVersion: "0.1.0", OS: "linux", Arch: "arm64",
		Capabilities: []string{"metrics", "probe"}, Services: []Discovered{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"services_complete":false`) {
		t.Fatalf("false omitted: %s", encoded)
	}
	if err := ValidateAgent(encoded); err != nil {
		t.Fatal(err)
	}
	snap := []byte(`{"sampled_at":"2026-10-13T12:00:00Z","cpu_percent":0,"mem":{"total":1,"used":1,"available":0,"used_percent":100},"disks":[],"load":[0,0,0],"temp_celsius":null,"uptime_sec":1,"top":[{"pid":1,"process_name":"init","user":"root","cmdline":"init","cpu_usage":0,"memory_rss":1}]}`)
	if err := ValidateSnapshot(snap); err != nil {
		t.Fatal(err)
	}
	probe := []byte(`{"service":"nginx","protocol":"http","port":80,"path":"/","result":"success","http_status":200,"latency_ms":1,"checked_at":"2026-10-13T12:00:00Z"}`)
	if err := ValidateProbeResult(probe); err != nil {
		t.Fatal(err)
	}
}

// TestEnrollRequestFrames: the v1.30 enroll_request and enroll_pending checks.
func TestEnrollRequestFrames(t *testing.T) {
	good := `{"v":1,"type":"enroll_request","request_secret":"abcdefghijklmnopqrstuvwxyzABCDEFGHIJ0123456","hostname":"pi0","agent_version":"0.2.22","os":"linux","arch":"arm64","always_on":true}`
	if err := ValidateAgent([]byte(good)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		strings.Replace(good, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJ0123456", "short", 1),
		strings.Replace(good, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJ0123456", "abcdefghijklmnopqrstuvwxyzABCDEFGHIJ012345/", 1),
		strings.Replace(good, `"pi0"`, `"Pi 0"`, 1),
		strings.Replace(good, `"always_on":true`, `"always_on":true,"join_token":"x"`, 1),
	} {
		if ValidateAgent([]byte(bad)) == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	p := EnrollPending{UserCode: "BCDF-GHJK", VerificationURI: "https://c.example/enroll", VerificationURIComplete: "https://c.example/enroll?code=BCDF-GHJK", ExpiresAt: "2026-12-05T10:15:00Z", Interval: 5}
	if err := CheckEnrollPending(p); err != nil {
		t.Fatal(err)
	}
	for _, mut := range []func(*EnrollPending){
		func(e *EnrollPending) { e.UserCode = "bcdf-ghjk" },
		func(e *EnrollPending) { e.UserCode = "BCDFGHJK" },
		func(e *EnrollPending) { e.VerificationURIComplete = "javascript:alert(1)" },
		func(e *EnrollPending) { e.VerificationURIComplete = "https://c.example/enroll?code=X Y" },
		func(e *EnrollPending) { e.VerificationURI = "https://c.example/\x1b[2J" },
		func(e *EnrollPending) { e.ExpiresAt = "soon" },
		func(e *EnrollPending) { e.Interval = 0 },
	} {
		q := p
		mut(&q)
		if CheckEnrollPending(q) == nil {
			t.Fatalf("accepted %+v", q)
		}
	}
}
