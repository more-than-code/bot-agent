package packaging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const pendingState = `{"status":"pending","user_code":"BCDF-GHJK","verification_uri_complete":"https://console.example.test/enroll?code=BCDF-GHJK","expires_at":"2026-12-05T10:15:00Z"}` + "\n"

func setEnrollState(t *testing.T, rg *rig, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(rg.stubs, "enroll-state"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestInstallerEnrollApprove: enroll --approve reads no stdin, writes a
// request secret (never printed), starts the agent, prints the approval
// link and returns; check then shows the pending request (agent-protocol v1.30).
func TestInstallerEnrollApprove(t *testing.T) {
	t.Parallel()
	rg := newRig(t)
	bundle := makeBundle(t, "0.2.0")
	mustInstall(t, bundle, rg, writeOKConfig(t))
	setEnrollState(t, rg, pendingState)
	rg.truncateLog(t)
	res := runBundle(t, bundle, rg, "", "enroll", "--approve", "--server", "wss://example.invalid")
	if res.code != 0 {
		res.fail(t, "", "enroll --approve")
	}
	lines := strings.Split(strings.TrimRight(res.stdout, "\n"), "\n")
	if len(lines) < 2 || lines[len(lines)-2] != "approve: https://console.example.test/enroll?code=BCDF-GHJK" ||
		lines[len(lines)-1] != "summary: waiting for approval (expires 2026-12-05T10:15:00Z); check with: sudo install.sh check" {
		res.fail(t, "", "approve lines")
	}
	envPath := filepath.Join(rg.root, "etc/bot-agent/env")
	assertPerm(t, envPath, 0o600)
	body, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	var secret string
	for _, line := range strings.Split(string(body), "\n") {
		if v, ok := strings.CutPrefix(line, "BOT_AGENT_ENROLL_REQUEST="); ok {
			secret = v
		}
	}
	if len(secret) != 43 || strings.Contains(string(body), "JOIN_TOKEN") || !strings.Contains(string(body), "BOT_AGENT_SERVER_URL=wss://example.invalid/agent/v1/ws\n") {
		t.Fatal("env file")
	}
	if strings.Contains(res.stdout+res.stderr+res.log, secret) {
		res.fail(t, secret, "request secret printed")
	}
	if !strings.Contains(res.log, "systemctl restart bot-agent.service") || !strings.Contains(res.log, "chown -h bot-agent:bot-agent ") {
		res.fail(t, secret, "agent not restarted or env not handed over")
	}

	check := runBundle(t, bundle, rg, "", "check")
	if !strings.Contains(check.stdout, "enroll pending https://console.example.test/enroll?code=BCDF-GHJK expires 2026-12-05T10:15:00Z\n") {
		check.fail(t, secret, "check pending")
	}
	setEnrollState(t, rg, `{"status":"denied"}`)
	if err := os.WriteFile(filepath.Join(rg.root, "var/lib/bot-agent/enroll-pending.json"), []byte(`{"status":"denied"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	check = runBundle(t, bundle, rg, "", "check")
	if !strings.Contains(check.stdout, "enroll denied: run install.sh enroll --server URL --approve again\n") {
		check.fail(t, secret, "check denied")
	}
	// A state file with terminal escapes in the link is not printed.
	if err := os.WriteFile(filepath.Join(rg.root, "var/lib/bot-agent/enroll-pending.json"), []byte("{\"status\":\"pending\",\"verification_uri_complete\":\"https://x/\x1b[2J\"}"), 0o644); err != nil {
		t.Fatal(err)
	}
	check = runBundle(t, bundle, rg, "", "check")
	if !strings.Contains(check.stdout, "enroll state unreadable\n") || strings.Contains(check.stdout, "\x1b") {
		check.fail(t, secret, "check escape")
	}
}

// TestInstallerEnrollApproveUnsupported: a server without approval enrol
// stops the agent and leaves the env file as it was.
func TestInstallerEnrollApproveUnsupported(t *testing.T) {
	t.Parallel()
	rg := newRig(t)
	bundle := makeBundle(t, "0.2.0")
	mustInstall(t, bundle, rg, writeOKConfig(t))
	envPath := filepath.Join(rg.root, "etc/bot-agent/env")
	before := "BOT_AGENT_SERVER_URL=wss://old.example/agent/v1/ws\nBOT_AGENT_JOIN_TOKEN=join-token-test-value\n"
	if err := os.WriteFile(envPath, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"unsupported", "rejected"} {
		setEnrollState(t, rg, `{"status":"`+status+`"}`)
		res := runBundle(t, bundle, rg, "", "enroll", "--approve", "--server", "wss://example.invalid")
		if res.code == 0 || !strings.Contains(res.stderr, "this server does not support approval enrol; use a join token") {
			res.fail(t, "", status)
		}
		if !strings.Contains(res.log, "systemctl stop bot-agent.service") {
			res.fail(t, "", "agent not stopped")
		}
		body, err := os.ReadFile(envPath)
		if err != nil || string(body) != before {
			t.Fatalf("%s: env file not restored: %v", status, err)
		}
		matches, _ := filepath.Glob(envPath + ".pre-approve.*")
		if len(matches) != 0 {
			t.Fatalf("backup left: %v", matches)
		}
	}
	// No env file before: none after.
	if err := os.Remove(envPath); err != nil {
		t.Fatal(err)
	}
	res := runBundle(t, bundle, rg, "", "enroll", "--approve", "--server", "wss://example.invalid")
	if res.code == 0 {
		res.fail(t, "", "no env")
	}
	if _, err := os.Lstat(envPath); !os.IsNotExist(err) {
		t.Fatal("env file left")
	}
}

// TestInstallerEnrollApproveRefusals: --approve is for enroll only, an env
// file with a credential is refused, and no answer fails with the check hint.
func TestInstallerEnrollApproveRefusals(t *testing.T) {
	t.Parallel()
	rg := newRig(t)
	bundle := makeBundle(t, "0.2.0")
	for _, args := range [][]string{{"check", "--approve"}, {"install", "--approve"}, {"upgrade", "--approve"}} {
		if res := runBundle(t, bundle, rg, "", args...); res.code != 2 {
			res.fail(t, "", strings.Join(args, " "))
		}
	}
	mustInstall(t, bundle, rg, writeOKConfig(t))
	res := runBundle(t, bundle, rg, "", "enroll", "--approve", "--server", "wss://example.invalid")
	if res.code == 0 || !strings.Contains(res.stderr, "no answer from the server yet; check with: sudo install.sh check") {
		res.fail(t, "", "no answer")
	}
	envPath := filepath.Join(rg.root, "etc/bot-agent/env")
	cred := "BOT_AGENT_SERVER_URL=wss://example.invalid/agent/v1/ws\nBOT_AGENT_HOST_ID=11111111-1111-4111-8111-111111111111\nBOT_AGENT_CREDENTIAL_ID=22222222-2222-4222-8222-222222222222\nBOT_AGENT_CREDENTIAL=ccccccccccccccccccccccccccccccccccccccccccc\n"
	if err := os.WriteFile(envPath, []byte(cred), 0o600); err != nil {
		t.Fatal(err)
	}
	res = runBundle(t, bundle, rg, "", "enroll", "--approve", "--server", "wss://example.invalid")
	if res.code == 0 || !strings.Contains(res.stdout, "nothing changed") {
		res.fail(t, "", "enrolled host")
	}
	if body, _ := os.ReadFile(envPath); string(body) != cred {
		t.Fatal("credential env changed")
	}
	dry := runBundle(t, bundle, rg, "", "enroll", "--approve", "--dry-run", "--server", "wss://example.invalid")
	if dry.code != 0 || !strings.Contains(dry.stdout, "dry-run: exec bot-agent init --server <url> --approve --env-file /etc/bot-agent/env") {
		dry.fail(t, "", "dry-run")
	}
}

// TestInstallerCheckEnrolledOrg: check on an enrolled host names the org
// from the hello marker (agent-protocol v1.32, DD cfv3), and prints only a
// slug in the org slug grammar.
func TestInstallerCheckEnrolledOrg(t *testing.T) {
	t.Parallel()
	rg := newRig(t)
	bundle := makeBundle(t, "0.2.0")
	mustInstall(t, bundle, rg, writeOKConfig(t))
	env := "BOT_AGENT_SERVER_URL=wss://example.invalid/agent/v1/ws\nBOT_AGENT_HOST_ID=h1\nBOT_AGENT_CREDENTIAL_ID=c1\nBOT_AGENT_CREDENTIAL=cred-test-value\n"
	if err := os.WriteFile(filepath.Join(rg.root, "etc/bot-agent/env"), []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(rg.root, "var/lib/bot-agent/last_hello")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	const unknown = "enrolled: org unknown (no hello yet, or agent or server older than v1.32)\n"
	check := runBundle(t, bundle, rg, "", "check")
	if !strings.Contains(check.stdout, unknown) {
		check.fail(t, "cred-test-value", "no marker")
	}
	for body, want := range map[string]string{
		"org=acme-1\n":                          "enrolled: org acme-1\n",
		"":                                      unknown,
		"org=../x\n":                            unknown,
		"org=acme\x1b[2J\n":                     unknown,
		"org=" + strings.Repeat("a", 65) + "\n": unknown,
	} {
		if err := os.WriteFile(marker, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		check = runBundle(t, bundle, rg, "", "check")
		if !strings.Contains(check.stdout, want) || strings.Contains(check.stdout, "\x1b") || strings.Contains(check.stdout, "../x") {
			check.fail(t, "cred-test-value", "marker "+body)
		}
	}
}

// TestInstallerEnrollApproveSkipsStaleLink: an agent still pending on an
// earlier request may write that request's state again before the restart;
// enroll --approve must not print that link as the new one (DD q0qn). Here
// the restarted stub writes only the old state, so the wait times out.
func TestInstallerEnrollApproveSkipsStaleLink(t *testing.T) {
	t.Parallel()
	rg := newRig(t)
	bundle := makeBundle(t, "0.2.0")
	mustInstall(t, bundle, rg, writeOKConfig(t))
	statePath := filepath.Join(rg.root, "var/lib/bot-agent/enroll-pending.json")
	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte(pendingState), 0o600); err != nil {
		t.Fatal(err)
	}
	setEnrollState(t, rg, pendingState)
	res := runBundle(t, bundle, rg, "", "enroll", "--approve", "--server", "wss://example.invalid")
	if res.code == 0 || strings.Contains(res.stdout, "approve: https://console.example.test/enroll?code=BCDF-GHJK") {
		res.fail(t, "", "stale link printed as the new request's")
	}
	if !strings.Contains(res.stderr, "no answer from the server yet") {
		res.fail(t, "", "want the no-answer failure")
	}
}

// TestInstallerCheckEnrollLost: check names the lost-credential case.
func TestInstallerCheckEnrollLost(t *testing.T) {
	t.Parallel()
	rg := newRig(t)
	bundle := makeBundle(t, "0.2.0")
	mustInstall(t, bundle, rg, writeOKConfig(t))
	statePath := filepath.Join(rg.root, "var/lib/bot-agent/enroll-pending.json")
	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte(`{"status":"lost"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check := runBundle(t, bundle, rg, "", "check")
	if !strings.Contains(check.stdout, "enroll approved, but the agent never got its credential: delete the host in the console") {
		check.fail(t, "", "lost line")
	}
}

// TestInstallerEnrollForgetsOldOrg: a new enrol deletes the hello marker, so
// check does not name the org of the previous credential before the
// agent's first hello (DD zu3x). Both enrol paths.
func TestInstallerEnrollForgetsOldOrg(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"approve":    {"enroll", "--approve", "--server", "wss://example.invalid"},
		"join token": {"enroll", "--server", "wss://example.invalid/agent/v1/ws"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rg := newRig(t)
			bundle := makeBundle(t, "0.2.0")
			mustInstall(t, bundle, rg, writeOKConfig(t))
			setEnrollState(t, rg, pendingState)
			markPersist(t, rg)
			marker := filepath.Join(rg.root, "var/lib/bot-agent/last_hello")
			if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(marker, []byte("org=old-org\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			const token = "EnrollTokenValue1234"
			res := runBundle(t, bundle, rg, token+"\n", args...)
			if res.code != 0 {
				res.fail(t, token, "enroll")
			}
			// The stub agent's restart touches a fresh, empty marker.
			if body, err := os.ReadFile(marker); err == nil && strings.Contains(string(body), "old-org") {
				t.Fatal("hello marker kept after enrol")
			}
			if check := runBundle(t, bundle, rg, "", "check"); strings.Contains(check.stdout, "old-org") {
				check.fail(t, token, "check names the old org")
			}
		})
	}
}

// DD g13w: a hello marker or enrol request state that cannot be removed (a
// directory) no longer stops the enrol after init; a note names it.
func TestInstallerEnrollUnremovableMarker(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"approve":    {"enroll", "--approve", "--server", "wss://example.invalid"},
		"join token": {"enroll", "--server", "wss://example.invalid/agent/v1/ws"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rg := newRig(t)
			bundle := makeBundle(t, "0.2.0")
			mustInstall(t, bundle, rg, writeOKConfig(t))
			setEnrollState(t, rg, pendingState)
			markPersist(t, rg)
			marker := filepath.Join(rg.root, "var/lib/bot-agent/last_hello")
			if err := os.MkdirAll(filepath.Join(marker, "x"), 0o755); err != nil {
				t.Fatal(err)
			}
			const token = "EnrollTokenValue1234"
			res := runBundle(t, bundle, rg, token+"\n", args...)
			if res.code != 0 {
				res.fail(t, token, "enroll")
			}
			if !strings.Contains(res.stdout, "note: could not remove the hello marker (/var/lib/bot-agent/last_hello); remove it by hand") {
				res.fail(t, token, "no note")
			}
			if !strings.Contains(res.stdout, "summary: ") {
				res.fail(t, token, "no summary")
			}
		})
	}
	t.Run("enrol request state", func(t *testing.T) {
		t.Parallel()
		rg := newRig(t)
		bundle := makeBundle(t, "0.2.0")
		mustInstall(t, bundle, rg, writeOKConfig(t))
		setEnrollState(t, rg, pendingState)
		state := filepath.Join(rg.root, "var/lib/bot-agent/enroll-pending.json")
		if err := os.MkdirAll(filepath.Join(state, "x"), 0o755); err != nil {
			t.Fatal(err)
		}
		res := runBundle(t, bundle, rg, "", "enroll", "--approve", "--server", "wss://example.invalid")
		if !strings.Contains(res.stdout, "note: could not remove the enrol request state (/var/lib/bot-agent/enroll-pending.json); remove it by hand") {
			res.fail(t, "", "no note")
		}
		// The enrol went past the failed removal: the agent and the runner
		// socket started, and the wait ends with its usual message, since a
		// directory is never read as a pending state.
		if !strings.Contains(res.stdout, "systemctl restart bot-agent.service") || !strings.Contains(res.stdout, "systemctl enable --now bot-agent-runner.socket") ||
			res.code == 0 || !strings.Contains(res.stderr, "no answer from the server yet") {
			res.fail(t, "", "stopped at the removal")
		}
	})
}
