package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/hostpolicy"
)

// DD vi4g item 1: the owner's mode survives an apply and a rollback, less
// group and world write.
func TestPolicyRunKeepsMode(t *testing.T) {
	for _, tc := range []struct {
		have, want os.FileMode
		hello      bool
	}{
		{0o600, 0o600, true}, {0o640, 0o640, true}, {0o664, 0o644, true},
		{0o600, 0o600, false}, {0o640, 0o640, false},
	} {
		e, base, next, _ := policyRunEnv(t, tc.hello)
		if err := os.Chmod(e.sys.Policy, tc.have); err != nil {
			t.Fatal(err)
		}
		res, err := PolicyRun(context.Background(), base, next, e.sys)
		if err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(e.sys.Policy)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != tc.want {
			t.Fatalf("%v hello=%v (%s): mode %v, want %v", tc.have, tc.hello, res.Outcome, fi.Mode().Perm(), tc.want)
		}
	}
}

// DD vi4g item 2: the marker follows BOT_AGENT_STATE_DIR in the env file.
func TestHelloMarkerPath(t *testing.T) {
	root := t.TempDir()
	def := filepath.Join(root, "var/lib/bot-agent/last_hello")
	if got := helloMarkerPath(root); got != def {
		t.Fatalf("no env file: %s", got)
	}
	env := filepath.Join(root, agentEnvRel)
	if err := os.MkdirAll(filepath.Dir(env), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ body, want string }{
		{"BOT_AGENT_STATE_DIR=/srv/agent\n", "srv/agent/last_hello"},
		{"# c\nexport BOT_AGENT_STATE_DIR = \"/srv/a+b_c.d/\"\n", "srv/a+b_c.d/last_hello"},
		{"BOT_AGENT_STATE_DIR=/one\nBOT_AGENT_STATE_DIR=\nBOT_AGENT_STATE_DIR=/two\n", "two/last_hello"},
		// DD izgz: an empty last assignment is the default, as systemd gives
		// the agent.
		{"BOT_AGENT_STATE_DIR=/srv/a\nBOT_AGENT_STATE_DIR=\n", "var/lib/bot-agent/last_hello"},
		{"BOT_AGENT_STATE_DIR=relative\n", "var/lib/bot-agent/last_hello"},
		{"BOT_AGENT_STATE_DIR=/srv/../etc\n", "var/lib/bot-agent/last_hello"},
		{"BOT_AGENT_STATE_DIR=/srv/..\n", "var/lib/bot-agent/last_hello"},
		{"BOT_AGENT_STATE_DIR=/srv/a b\n", "var/lib/bot-agent/last_hello"},
		{"BOT_AGENT_STATE_DIR=\"/srv/\\x\"\n", "var/lib/bot-agent/last_hello"},
		{"BOT_AGENT_STATE_DIR=/srv/$(id)\n", "var/lib/bot-agent/last_hello"},
	} {
		if err := os.WriteFile(env, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := helloMarkerPath(root); got != filepath.Join(root, tc.want) {
			t.Fatalf("%q: %s", tc.body, got)
		}
	}
	// A link at the env file is not read.
	os.Remove(env)
	other := filepath.Join(root, "other")
	if err := os.WriteFile(other, []byte("BOT_AGENT_STATE_DIR=/srv/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, env); err != nil {
		t.Fatal(err)
	}
	if got := helloMarkerPath(root); got != def {
		t.Fatalf("link followed: %s", got)
	}
}

func TestPolicyRunCustomStateDir(t *testing.T) {
	e, base, next, _ := policyRunEnv(t, false)
	env := filepath.Join(e.root, agentEnvRel)
	if err := os.MkdirAll(filepath.Dir(env), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env, []byte("BOT_AGENT_STATE_DIR=/srv/agent\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(e.root, "srv/agent/last_hello")
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		t.Fatal(err)
	}
	inner := e.sys.Systemctl
	e.sys.Systemctl = func(ctx context.Context, args []string) (string, error) {
		out, err := inner(ctx, args)
		at := e.sys.clock().Add(time.Second)
		_ = os.WriteFile(marker, nil, 0o600)
		_ = os.Chtimes(marker, at, at)
		return out, err
	}
	res, err := PolicyRun(context.Background(), base, next, e.sys)
	if err != nil || res.Outcome != hostpolicy.OutcomeSucceeded {
		t.Fatalf("%+v %v", res, err)
	}
}

// DD vi4g item 3: a SIGTERM during the hello wait still rolls back, on a
// context that is not cancelled.
func TestPolicyRunRollbackFreshContext(t *testing.T) {
	e, base, next, _ := policyRunEnv(t, false)
	var live []bool
	e.sys.Systemctl = func(ctx context.Context, args []string) (string, error) {
		live = append(live, ctx.Err() == nil)
		return "", nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := PolicyRun(ctx, base, next, e.sys)
	if err != nil || res.Outcome != hostpolicy.OutcomeRolledBack || res.Reason != hostpolicy.ReasonNotReconnected {
		t.Fatalf("%+v %v", res, err)
	}
	if e.policyHash() != base {
		t.Fatal("previous file not put back")
	}
	if !reflect.DeepEqual(live, []bool{false, true}) {
		t.Fatalf("restart contexts live=%v", live)
	}
	if _, err := os.Lstat(policyJournalPath(e.root)); !os.IsNotExist(err) {
		t.Fatal("journal left")
	}
}

// killedRun leaves the host as a policy-run killed after the write: the new
// file in place, .prev and the journal kept, no result.
func killedRun(t *testing.T) (*upEnv, string, string, *[]string) {
	e, base, next, restarts := policyRunEnv(t, true)
	staged, err := os.ReadFile(policyStagedPath(e.root))
	if err != nil {
		t.Fatal(err)
	}
	old, _ := os.ReadFile(e.sys.Policy)
	if err := atomicWrite(policyPrevPath(e.root), old, 0o600); err != nil {
		t.Fatal(err)
	}
	j, _ := json.Marshal(policyJournal{BaseHash: base, NewHash: next})
	if err := atomicWrite(policyJournalPath(e.root), j, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.sys.Policy, staged, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(e.sys.Policy, 0o640); err != nil {
		t.Fatal(err)
	}
	return e, base, next, restarts
}

func TestPolicyRecoverRollsBack(t *testing.T) {
	e, base, _, restarts := killedRun(t)
	res, err := PolicyRecover(e.sys)
	if err != nil || res.Outcome != hostpolicy.OutcomeRolledBack || res.Reason != hostpolicy.ReasonNotReconnected || res.Hash != base {
		t.Fatalf("%+v %v", res, err)
	}
	if e.policyHash() != base {
		t.Fatal("previous file not put back")
	}
	if fi, _ := os.Stat(e.sys.Policy); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if len(*restarts) != 2 || (*restarts)[0] != "restart bot-agent.service" {
		t.Fatalf("%q", *restarts)
	}
	if _, err := os.Lstat(policyJournalPath(e.root)); !os.IsNotExist(err) {
		t.Fatal("journal left")
	}
	b, _ := os.ReadFile(PolicyResultPath(e.root))
	if !strings.Contains(string(b), `"outcome":"rolled_back","reason":"not_reconnected"`) {
		t.Fatalf("result %s", b)
	}
}

// The owner edited runner.toml after the kill: it stays, and the result
// says changed.
func TestPolicyRecoverChangedFile(t *testing.T) {
	e, _, _, restarts := killedRun(t)
	edited := managedOn + "# edited\n"
	if err := os.WriteFile(e.sys.Policy, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := PolicyRecover(e.sys)
	if err != nil || res.Outcome != hostpolicy.OutcomeFailed || res.Reason != hostpolicy.ReasonChanged {
		t.Fatalf("%+v %v", res, err)
	}
	if b, _ := os.ReadFile(e.sys.Policy); string(b) != edited {
		t.Fatal("edited file replaced")
	}
	if len(*restarts) != 0 {
		t.Fatalf("%q", *restarts)
	}
	if _, err := os.Lstat(policyJournalPath(e.root)); !os.IsNotExist(err) {
		t.Fatal("journal left")
	}
}

func TestPolicyRecoverNoJournal(t *testing.T) {
	e, _, _, restarts := policyRunEnv(t, true)
	if res, err := PolicyRecover(e.sys); err != nil || res.Outcome != "" || len(*restarts) != 0 {
		t.Fatalf("%+v %v %q", res, err, *restarts)
	}
	if _, err := os.Lstat(PolicyResultPath(e.root)); !os.IsNotExist(err) {
		t.Fatal("result written")
	}
}

// Each helper activation starts the recover unit for a leftover journal,
// unless the policy unit is still running.
func TestHandleStartsPolicyRecovery(t *testing.T) {
	e, _, _, _ := killedRun(t)
	e.units = nil
	inner := e.sys.Systemctl
	active := "inactive"
	e.sys.Systemctl = func(ctx context.Context, args []string) (string, error) {
		if args[0] == "is-active" {
			return active + "\n", nil
		}
		return inner(ctx, args)
	}
	active = "active"
	Handle(context.Background(), "status", []byte(`{}`), e.sys)
	if len(e.units) != 0 {
		t.Fatalf("started while the unit runs: %q", e.units)
	}
	active = "inactive"
	Handle(context.Background(), "status", []byte(`{}`), e.sys)
	want := [][]string{PolicyRecoverArgs()}
	if !reflect.DeepEqual(e.units, want) {
		t.Fatalf("systemd-run %q", e.units)
	}
	if want[0][len(want[0])-1] != "--recover" || want[0][len(want[0])-2] != "policy-run" {
		t.Fatalf("args %q", want[0])
	}
}

// An apply that finds a journal recovers it first, then applies.
func TestPolicyRunRecoversJournalFirst(t *testing.T) {
	e, base, next, restarts := killedRun(t)
	inner := e.sys.Systemctl
	marker := helloMarkerPath(e.root)
	e.sys.Systemctl = func(ctx context.Context, args []string) (string, error) {
		out, err := inner(ctx, args)
		at := e.sys.clock().Add(time.Second)
		_ = os.WriteFile(marker, nil, 0o600)
		_ = os.Chtimes(marker, at, at)
		return out, err
	}
	res, err := PolicyRun(context.Background(), base, next, e.sys)
	if err != nil || res.Outcome != hostpolicy.OutcomeSucceeded {
		t.Fatalf("%+v %v", res, err)
	}
	if e.policyHash() != next || len(*restarts) != 4 {
		t.Fatalf("hash or restarts %q", *restarts)
	}
}

// DD vi4g item 4: a link or directory at the old /etc path no longer fails
// the apply; .prev lives in the policy state directory.
func TestPolicyRunPrevNotInEtc(t *testing.T) {
	for _, kind := range []string{"link", "dir"} {
		e, base, next, _ := policyRunEnv(t, true)
		old := e.sys.Policy + ".prev"
		if kind == "link" {
			if err := os.Symlink("/nonexistent", old); err != nil {
				t.Fatal(err)
			}
		} else if err := os.Mkdir(old, 0o700); err != nil {
			t.Fatal(err)
		}
		res, err := PolicyRun(context.Background(), base, next, e.sys)
		if err != nil || res.Outcome != hostpolicy.OutcomeSucceeded {
			t.Fatalf("%s: %+v %v", kind, res, err)
		}
		prev, err := os.ReadFile(policyPrevPath(e.root))
		if err != nil || sha256Hex(prev) != base {
			t.Fatalf("%s: .prev not kept", kind)
		}
		if fi, _ := os.Stat(policyPrevPath(e.root)); fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: .prev mode %v", kind, fi.Mode())
		}
	}
}

// The group is kept as well as the mode: a 0640 root:bot-agent runner.toml
// must stay readable to the agent after an apply.
func TestPolicyFileOwner(t *testing.T) {
	e := newUpEnv(t, managedOn)
	if err := os.Chmod(e.sys.Policy, 0o660); err != nil {
		t.Fatal(err)
	}
	mode, gid := policyFileOwner(e.sys.Policy)
	fi, _ := os.Stat(e.sys.Policy)
	if mode != 0o640 || gid != int(fi.Sys().(*syscall.Stat_t).Gid) {
		t.Fatalf("mode %v gid %d", mode, gid)
	}
	if mode, gid := policyFileOwner(filepath.Join(e.root, "missing")); mode != 0o644 || gid != 0 {
		t.Fatalf("missing: %v %d", mode, gid)
	}
}

// As root, apply and rollback keep runner.toml's group (owner root). The
// change gates run as a non-root user, where chown to another group is not
// possible; the release check and the reviewer run this as root.
func TestPolicyRunKeepsGroupAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to chown")
	}
	const agentGID = 4242
	for _, hello := range []bool{true, false} {
		e, base, next, _ := policyRunEnv(t, hello)
		if err := os.Chown(e.sys.Policy, 0, agentGID); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(e.sys.Policy, 0o640); err != nil {
			t.Fatal(err)
		}
		res, err := PolicyRun(context.Background(), base, next, e.sys)
		if err != nil {
			t.Fatal(err)
		}
		fi, _ := os.Stat(e.sys.Policy)
		st := fi.Sys().(*syscall.Stat_t)
		if st.Uid != 0 || st.Gid != agentGID || fi.Mode().Perm() != 0o640 {
			t.Fatalf("hello=%v %s: %d:%d %v", hello, res.Outcome, st.Uid, st.Gid, fi.Mode().Perm())
		}
	}
}

// Recover leaves runner.toml alone and records changed when the journal or
// .prev cannot be trusted.
func TestPolicyRecoverRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(e *upEnv, base string)
	}{
		{"unparsable journal", func(e *upEnv, _ string) {
			if err := os.WriteFile(policyJournalPath(e.root), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"journal bad hash", func(e *upEnv, _ string) {
			if err := os.WriteFile(policyJournalPath(e.root), []byte(`{"base_hash":"x","new_hash":"y"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"missing prev", func(e *upEnv, _ string) {
			if err := os.Remove(policyPrevPath(e.root)); err != nil {
				t.Fatal(err)
			}
		}},
		{"prev not the base", func(e *upEnv, _ string) {
			if err := os.WriteFile(policyPrevPath(e.root), []byte(managedOn+"# other\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"prev is a link", func(e *upEnv, _ string) {
			if err := os.Remove(policyPrevPath(e.root)); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(e.sys.Policy, policyPrevPath(e.root)); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, base, _, restarts := killedRun(t)
			tc.setup(e, base)
			before, _ := os.ReadFile(e.sys.Policy)
			res, err := PolicyRecover(e.sys)
			if err != nil || res.Outcome != hostpolicy.OutcomeFailed || res.Reason != hostpolicy.ReasonChanged {
				t.Fatalf("%+v %v", res, err)
			}
			if after, _ := os.ReadFile(e.sys.Policy); string(after) != string(before) {
				t.Fatal("runner.toml changed")
			}
			if len(*restarts) != 0 {
				t.Fatalf("restarted %q", *restarts)
			}
			if _, err := os.Lstat(policyJournalPath(e.root)); !os.IsNotExist(err) {
				t.Fatal("journal left")
			}
		})
	}
}

// DD izgz item 1: a rollback that cannot write the previous file back
// reports the hash on disk and keeps the journal; the next recover retries.
func TestPolicyRollbackWriteFailureKeepsJournal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only directory this test relies on")
	}
	e, base, next, _ := policyRunEnv(t, false)
	dir := filepath.Dir(e.sys.Policy)
	inner := e.sys.Systemctl
	calls := 0
	e.sys.Systemctl = func(ctx context.Context, args []string) (string, error) {
		calls++
		if calls == 1 {
			// After the new file is in place, the directory turns read-only.
			if err := os.Chmod(dir, 0o555); err != nil {
				t.Fatal(err)
			}
		}
		return inner(ctx, args)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	res, err := PolicyRun(context.Background(), base, next, e.sys)
	if err != nil || res.Outcome != hostpolicy.OutcomeFailed || res.Reason != hostpolicy.ReasonWrite || res.Hash != next {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := os.Lstat(policyJournalPath(e.root)); err != nil {
		t.Fatal("journal removed")
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	res, err = PolicyRecover(e.sys)
	if err != nil || res.Outcome != hostpolicy.OutcomeRolledBack || res.Hash != base || e.policyHash() != base {
		t.Fatalf("retry %+v %v", res, err)
	}
	if _, err := os.Lstat(policyJournalPath(e.root)); !os.IsNotExist(err) {
		t.Fatal("journal left after the retry")
	}
}

// DD izgz item 2: runner.toml already back at the base hash (a recover
// whose result.json was lost) is rolled_back, with no second restart.
func TestPolicyRecoverAlreadyAtBase(t *testing.T) {
	e, base, _, restarts := killedRun(t)
	prev, err := os.ReadFile(policyPrevPath(e.root))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.sys.Policy, prev, 0o640); err != nil {
		t.Fatal(err)
	}
	res, err := PolicyRecover(e.sys)
	if err != nil || res.Outcome != hostpolicy.OutcomeRolledBack || res.Reason != hostpolicy.ReasonNotReconnected || res.Hash != base {
		t.Fatalf("%+v %v", res, err)
	}
	if len(*restarts) != 0 {
		t.Fatalf("restarted %q", *restarts)
	}
	if _, err := os.Lstat(policyJournalPath(e.root)); !os.IsNotExist(err) {
		t.Fatal("journal left")
	}
}

// DD izgz item 3: no recovery while another helper lock is held.
func TestPolicyRecoveryWaitsForOtherLocks(t *testing.T) {
	e, _, _, _ := killedRun(t)
	e.units = nil
	if err := ensureRuntime(e.root); err != nil {
		t.Fatal(err)
	}
	inner := e.sys.Systemctl
	e.sys.Systemctl = func(ctx context.Context, args []string) (string, error) {
		if args[0] == "is-active" {
			return "inactive\n", nil
		}
		return inner(ctx, args)
	}
	release := holdLock(t, joinRoot(e.root, "run/bot-agent/image.lock"))
	Handle(context.Background(), "status", []byte(`{}`), e.sys)
	if len(e.units) != 0 {
		t.Fatalf("started during a deploy: %q", e.units)
	}
	release()
	Handle(context.Background(), "status", []byte(`{}`), e.sys)
	if !reflect.DeepEqual(e.units, [][]string{PolicyRecoverArgs()}) {
		t.Fatalf("systemd-run %q", e.units)
	}
}
