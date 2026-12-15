package run

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/fakeserver"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

const testRequestSecret = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJ0123456"

func writeApproveEnv(t *testing.T, server, state string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "env")
	body := fmt.Sprintf("BOT_AGENT_SERVER_URL=%s\nBOT_AGENT_ENROLL_REQUEST=%s\nBOT_AGENT_INSECURE_DEV=1\nBOT_AGENT_STATE_DIR=%s\nBOT_AGENT_HOSTNAME=pi1\n", server, testRequestSecret, state)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func readEnrollState(t *testing.T, state string) (enrollState, os.FileMode, bool) {
	t.Helper()
	path := filepath.Join(state, EnrollStateFile)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return enrollState{}, 0, false
	}
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	var st enrollState
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	return st, fi.Mode().Perm(), true
}

// TestEnrollRequestApproved: pending twice (the state file holds the link,
// the agent waits the server's interval with no backoff growth and logs the
// link once), then enrolled: the credential replaces the request secret, the
// state file goes, and the agent says hello with Bearer (agent-protocol v1.30).
func TestEnrollRequestApproved(t *testing.T) {
	clearAgentEnv(t)
	srv := fakeserver.Start(t)
	srv.EnrollPending = 2
	state := t.TempDir()
	envPath := writeApproveEnv(t, srv.URL, state)
	proc, sys, passwd := fixtureProc(t, 1)
	var logBuf bytes.Buffer
	var mu sync.Mutex
	var waits []time.Duration
	var seen []enrollState
	var modes []os.FileMode
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, Options{
			EnvFile: envPath, ProcRoot: proc, SysRoot: sys, Passwd: passwd,
			StatFS: statFS(10000, 5000), EUID: func() int { return 1000 },
			DiscoverEvery: time.Hour,
			Sleep: func(_ context.Context, d time.Duration) error {
				st, mode, _ := readEnrollState(t, state)
				mu.Lock()
				waits = append(waits, d)
				seen = append(seen, st)
				modes = append(modes, mode)
				mu.Unlock()
				return nil
			},
			Log: stdLog(&logBuf),
		})
	}()
	ok := waitFrames(t, srv, nil, 8*time.Second, func(fr []fakeserver.Frame) bool { return countType(fr, "hello") >= 1 })
	stopRun(t, cancel, errCh)
	if !ok {
		t.Fatalf("frames %v log %s", frameTypes(srv.Frames()), logBuf.String())
	}
	if got := frameTypes(srv.Frames()); len(got) < 4 || got[0] != "enroll_request" || got[1] != "enroll_request" || got[2] != "enroll_request" || got[3] != "hello" {
		t.Fatalf("frames %v", got)
	}
	var first protocol.EnrollRequest
	if err := json.Unmarshal(srv.Frames()[0].Raw, &first); err != nil || first.RequestSecret != testRequestSecret || first.Hostname != "pi1" {
		t.Fatalf("enroll_request %+v %v", first, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(waits) != 2 || waits[0] != 5*time.Second || waits[1] != 5*time.Second {
		t.Fatalf("waits %v", waits)
	}
	for i, st := range seen {
		if st.Status != "pending" || st.UserCode != "BCDF-GHJK" || st.VerificationURIComplete != "https://console.example.test/enroll?code=BCDF-GHJK" || st.ExpiresAt == "" || modes[i] != 0o600 {
			t.Fatalf("state %d %+v %o", i, st, modes[i])
		}
	}
	if _, _, exists := readEnrollState(t, state); exists {
		t.Fatal("state file kept after enrolment")
	}
	env, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(env), "BOT_AGENT_ENROLL_REQUEST") || !strings.Contains(string(env), "BOT_AGENT_CREDENTIAL="+srv.Credential) {
		t.Fatal("env file not rewritten")
	}
	logs := logBuf.String()
	if strings.Count(logs, "waiting for approval (expires ") != 1 || strings.Contains(logs, "BCDF") || strings.Contains(logs, "/enroll?") {
		t.Fatalf("pending line, or the code in the log: %q", logs)
	}
	if strings.Contains(logs, testRequestSecret) || strings.Contains(logs, srv.Credential) {
		t.Fatal("secret in log")
	}
	if v := srv.Violations(); len(v) != 0 {
		t.Fatalf("violations %v", v)
	}
}

// TestEnrollRequestLost: unauthenticated after the request was pending (an
// approval whose enrolled frame never arrived) records lost, not rejected
// (DD q0qn).
func TestEnrollRequestLost(t *testing.T) {
	clearAgentEnv(t)
	srv := fakeserver.Start(t)
	srv.EnrollRequestError = "unauthenticated"
	state := t.TempDir()
	envPath := writeApproveEnv(t, srv.URL, state)
	if err := os.WriteFile(filepath.Join(state, EnrollStateFile), []byte(`{"status":"pending","user_code":"BCDF-GHJK"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, Options{
			EnvFile: envPath, EUID: func() int { return 1000 },
			Sleep: func(context.Context, time.Duration) error { return errors.New("stop") },
			Log:   stdLog(&logBuf),
		})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if st, _, ok := readEnrollState(t, state); ok && st.Status == "lost" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no lost state")
		}
		time.Sleep(15 * time.Millisecond)
	}
	stopRun(t, cancel, errCh)
}

// TestEnrollRequestEnds: a denied, expired, unsupported or refused request
// records its status, keeps the env file and does not retry.
func TestEnrollRequestEnds(t *testing.T) {
	for code, want := range map[string]string{
		"access_denied": "denied", "expired_token": "expired", "unsupported": "unsupported", "unauthenticated": "rejected",
	} {
		t.Run(code, func(t *testing.T) {
			clearAgentEnv(t)
			srv := fakeserver.Start(t)
			srv.EnrollRequestError = code
			state := t.TempDir()
			envPath := writeApproveEnv(t, srv.URL, state)
			var slept atomic.Bool
			var logBuf bytes.Buffer
			ctx, cancel := context.WithCancel(context.Background())
			errCh := make(chan error, 1)
			go func() {
				errCh <- Run(ctx, Options{
					EnvFile: envPath, EUID: func() int { return 1000 },
					Sleep: func(context.Context, time.Duration) error {
						slept.Store(true)
						return errors.New("stop")
					},
					Log: stdLog(&logBuf),
				})
			}()
			deadline := time.Now().Add(3 * time.Second)
			for {
				if st, _, ok := readEnrollState(t, state); ok && st.Status == want {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("no state")
				}
				time.Sleep(15 * time.Millisecond)
			}
			time.Sleep(200 * time.Millisecond)
			stopRun(t, cancel, errCh)
			if slept.Load() || srv.Conns() != 1 {
				t.Fatalf("retried: conns %d", srv.Conns())
			}
			if !strings.Contains(logBuf.String(), "enrol request "+want+"; run install.sh enroll again") {
				t.Fatalf("log %q", logBuf.String())
			}
			env, _ := os.ReadFile(envPath)
			if !strings.Contains(string(env), "BOT_AGENT_ENROLL_REQUEST="+testRequestSecret) {
				t.Fatal("env file changed")
			}
		})
	}
}

// TestEnrollRequestRateLimited: rate_limited waits 60 s and asks again.
func TestEnrollRequestRateLimited(t *testing.T) {
	clearAgentEnv(t)
	srv := fakeserver.Start(t)
	srv.EnrollRequestError = "rate_limited"
	envPath := writeApproveEnv(t, srv.URL, t.TempDir())
	got := make(chan time.Duration, 1)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, Options{
			EnvFile: envPath, EUID: func() int { return 1000 },
			Sleep: func(_ context.Context, d time.Duration) error {
				got <- d
				return errors.New("stop")
			},
			Log: stdLog(&bytes.Buffer{}),
		})
	}()
	select {
	case d := <-got:
		if d != 60*time.Second {
			t.Fatalf("wait %s", d)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no wait")
	}
	stopRun(t, cancel, errCh)
}
