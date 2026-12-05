package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadRefusesModeAndSymlink(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "env")
	body := "BOT_AGENT_SERVER_URL=wss://example.invalid/agent/v1/ws\nBOT_AGENT_JOIN_TOKEN=join-token-test-value\nBOT_AGENT_STATE_DIR=/var/lib/bot-agent\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("mode: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(link); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink: %v", err)
	}
}

func TestCompleteServerURL(t *testing.T) {
	cases := []struct {
		in, out string
	}{
		{"ws://h:p", "ws://h:p/agent/v1/ws"},
		{"ws://h:p/", "ws://h:p/agent/v1/ws"},
		{"wss://h", "wss://h/agent/v1/ws"},
		{"wss://example.invalid/custom", "wss://example.invalid/custom"},
		{"ws://h:p/custom", "ws://h:p/custom"},
		{"wss://example.invalid/agent/v1/ws", "wss://example.invalid/agent/v1/ws"},
	}
	for _, c := range cases {
		if got := completeServerURL(c.in); got != c.out {
			t.Fatalf("%s -> %s, want %s", c.in, got, c.out)
		}
	}

	clearEnv(t)
	token := "join-token-test-value"
	path := filepath.Join(t.TempDir(), "env")
	if err := initFrom([]string{"--server", "wss://h", "--join-token-stdin", "--env-file", path}, strings.NewReader(token+"\n")); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServerURL != "wss://h/agent/v1/ws" {
		t.Fatalf("stored %s", cfg.ServerURL)
	}

	explicit := "wss://example.invalid/custom"
	path = filepath.Join(t.TempDir(), "env")
	if err := initFrom([]string{"--server", explicit, "--join-token-stdin", "--env-file", path}, strings.NewReader(token+"\n")); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServerURL != explicit {
		t.Fatalf("stored %s", cfg.ServerURL)
	}

	t.Setenv("BOT_AGENT_INSECURE_DEV", "1")
	path = filepath.Join(t.TempDir(), "env")
	if err := initFrom([]string{"--server", "ws://127.0.0.1:9", "--join-token-stdin", "--env-file", path}, strings.NewReader(token+"\n")); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServerURL != "ws://127.0.0.1:9/agent/v1/ws" {
		t.Fatalf("stored %s", cfg.ServerURL)
	}
}

func TestServerURL(t *testing.T) {
	if err := ValidateServerURL("ws://127.0.0.1:1/agent/v1/ws", false); err == nil {
		t.Fatal("ws without the dev flag")
	}
	if err := ValidateServerURL("ws://127.0.0.1:1/agent/v1/ws", true); err != nil {
		t.Fatal(err)
	}
	if err := ValidateServerURL("ws://localhost:1/agent/v1/ws", true); err != nil {
		t.Fatal(err)
	}
	if err := ValidateServerURL("ws://example.invalid/ws", true); err == nil {
		t.Fatal("public ws")
	}
	if err := ValidateServerURL("wss://example.invalid/agent/v1/ws", false); err != nil {
		t.Fatal(err)
	}
	err := ValidateServerURL("wss://user:s3cret@example.invalid/ws", false)
	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("%v", err)
	}
}

func TestInitAndPersist(t *testing.T) {
	clearEnv(t)
	path := filepath.Join(t.TempDir(), "nested", "env")
	token := "join-token-test-value"
	args := []string{"--server", "wss://example.invalid/agent/v1/ws", "--join-token-stdin", "--env-file", path}
	err := Init([]string{"--server", "http://evil.example/ws", "--join-token", token, "--env-file", path})
	if err == nil || !strings.Contains(err.Error(), "--join-token-stdin") || strings.Contains(err.Error(), token) {
		t.Fatalf("init error leaked or missing: %v", err)
	}
	if _, statErr := os.Stat(path); statErr == nil {
		t.Fatal("failed init wrote a file")
	}
	if err := initFrom([]string{"--server=wss://example.invalid/agent/v1/ws", "--join-token-stdin", "--env-file", path}, strings.NewReader("  "+token+"\n")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o", fi.Mode().Perm())
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JoinToken != token || cfg.HasCredential() {
		t.Fatalf("%+v", cfg)
	}
	host := "11111111-1111-4111-8111-111111111111"
	credID := "22222222-2222-4222-8222-222222222222"
	cred := strings.Repeat("c", 43)
	if err := cfg.PersistEnrolled(host, credID, cred); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if strings.Contains(text, "JOIN_TOKEN") || strings.Contains(text, token) {
		t.Fatal("join token still on disk")
	}
	if !strings.Contains(text, "BOT_AGENT_HOST_ID="+host) || !strings.Contains(text, "BOT_AGENT_CREDENTIAL="+cred) {
		t.Fatal("credential missing")
	}
	again, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if again.DiskHasJoin() || !again.HasCredential() || again.Credential != cred {
		t.Fatal("reload")
	}
	if err := initFrom(args, strings.NewReader(token+"\n")); err == nil || strings.Contains(err.Error(), token) || strings.Contains(err.Error(), cred) {
		t.Fatalf("second init: %v", err)
	}
	fresh := filepath.Join(t.TempDir(), "env")
	badArgs := []string{"--server", "wss://example.invalid/agent/v1/ws", "--join-token-stdin", "--env-file", fresh}
	for _, bad := range []string{"", "short", "has space pad!!", strings.Repeat("a", 129), "slash/not-allowed"} {
		err := initFrom(badArgs, strings.NewReader(bad+"\n"))
		if err == nil || (bad != "" && strings.Contains(err.Error(), bad)) {
			t.Fatalf("bad token %q: %v", bad, err)
		}
		if _, statErr := os.Stat(fresh); statErr == nil {
			t.Fatalf("bad token %q wrote a file", bad)
		}
	}
	err = Init([]string{"--server", "wss://example.invalid/agent/v1/ws", "--join-token=" + token})
	if err == nil || !strings.Contains(err.Error(), "--join-token-stdin") || strings.Contains(err.Error(), token) {
		t.Fatalf("equals form: %v", err)
	}
}

func TestOverlayAndHostname(t *testing.T) {
	clearEnv(t)
	path := filepath.Join(t.TempDir(), "env")
	body := "BOT_AGENT_SERVER_URL=wss://example.invalid/agent/v1/ws\nBOT_AGENT_JOIN_TOKEN=join-token-test-value\nBOT_AGENT_HOSTNAME=Pi One\nBOT_AGENT_STATE_DIR=/var/lib/bot-agent\nBOT_AGENT_ALWAYS_ON=false\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BOT_AGENT_JOIN_TOKEN", "override-token-value")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JoinToken != "override-token-value" || !cfg.DiskHasJoin() || cfg.AlwaysOn {
		t.Fatalf("%+v", cfg)
	}
	host, err := SanitizeHostname(cfg.Hostname)
	if err != nil || host != "pi-one" {
		t.Fatalf("%s %v", host, err)
	}
	if _, err := SanitizeHostname("..."); err != nil {
		t.Fatal(err)
	}
	if _, err := SanitizeHostname(""); err == nil {
		t.Fatal("empty")
	}
	t.Setenv("BOT_AGENT_HOST_ID", "not-a-uuid")
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err == nil || strings.Contains(err.Error(), "override-token-value") {
		t.Fatalf("%v", err)
	}
}

func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"BOT_AGENT_SERVER_URL", "BOT_AGENT_JOIN_TOKEN", "BOT_AGENT_HOST_ID",
		"BOT_AGENT_CREDENTIAL_ID", "BOT_AGENT_CREDENTIAL", "BOT_AGENT_HOSTNAME",
		"BOT_AGENT_ALWAYS_ON", "BOT_AGENT_INSECURE_DEV", "BOT_AGENT_STATE_DIR",
		"BOT_AGENT_ENV_FILE", "BOT_AGENT_ENROLL_REQUEST",
	} {
		t.Setenv(k, "")
	}
}

// TestInitApprove: init --approve writes a fresh 43-character request
// secret and no token, reads no stdin, refuses --join-token-stdin with it
// and an env file with a credential; enrolment removes the secret (v1.30).
func TestInitApprove(t *testing.T) {
	clearEnv(t)
	path := filepath.Join(t.TempDir(), "env")
	args := []string{"--server", "wss://example.invalid", "--approve", "--env-file", path}
	if err := initFrom(args, nil); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !enrollRequestRE.MatchString(cfg.EnrollRequest) || cfg.JoinToken != "" || cfg.ServerURL != "wss://example.invalid/agent/v1/ws" {
		t.Fatalf("%+v", cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	first := cfg.EnrollRequest
	if err := initFrom(args, nil); err != nil {
		t.Fatal(err)
	}
	if again, _ := Load(path); again.EnrollRequest == first {
		t.Fatal("request secret reused")
	}
	for _, bad := range [][]string{
		{"--server", "wss://h", "--approve", "--join-token-stdin", "--env-file", path},
		{"--server", "wss://h", "--approve=1", "--env-file", path},
		{"--approve", "--env-file", path},
	} {
		if err := initFrom(bad, strings.NewReader("join-token-test-value\n")); err == nil {
			t.Fatalf("%v accepted", bad)
		}
	}
	cfg, _ = Load(path)
	sec := cfg.EnrollRequest
	if err := cfg.PersistEnrolled("11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", strings.Repeat("c", 43)); err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(path)
	if strings.Contains(string(body), "ENROLL_REQUEST") || strings.Contains(string(body), sec) {
		t.Fatal("request secret still on disk")
	}
	if err := initFrom(args, nil); err == nil || !strings.Contains(err.Error(), "credential") {
		t.Fatalf("init over a credential: %v", err)
	}
	// Validate: both first secrets, or a malformed request, are refused.
	both := Config{ServerURL: "wss://h/agent/v1/ws", StateDir: "/var/lib/bot-agent", JoinToken: "join-token-test-value", EnrollRequest: sec}
	if err := both.Validate(); err == nil {
		t.Fatal("both accepted")
	}
	short := Config{ServerURL: "wss://h/agent/v1/ws", StateDir: "/var/lib/bot-agent", EnrollRequest: "short"}
	if err := short.Validate(); err == nil || strings.Contains(err.Error(), "short") {
		t.Fatalf("short: %v", err)
	}
}
