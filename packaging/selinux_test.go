package packaging

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const selinuxModule = `(optional deploybot_agent_container_sock
    (allow init_t container_var_run_t (sock_file (mounton))))
`

// setSELinux makes the fake host enforcing ("1") or permissive ("0"), with a
// stub semodule that keeps its loaded modules as files in modules/.
func setSELinux(t *testing.T, rg *rig, enforce string) (modules string) {
	t.Helper()
	dir := filepath.Join(rg.root, "sys/fs/selinux")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "enforce"), []byte(enforce), 0o644); err != nil {
		t.Fatal(err)
	}
	modules = filepath.Join(rg.stubs, "modules")
	if err := os.MkdirAll(modules, 0o755); err != nil {
		t.Fatal(err)
	}
	writeExe(t, filepath.Join(rg.stubs, "semodule"), `#!/bin/sh
set -eu
case "$1" in
  -l) printf '%s\n' abrt deploybot_agent_other; ls "$BOT_AGENT_STUB_DIR/modules"; exit 0 ;;
esac
_n=$(basename "$2")
printf '%s\n' "semodule $1 $_n" >> "$BOT_AGENT_STUB_LOG"
if [ -f "$BOT_AGENT_STUB_DIR/fail-semodule" ]; then
  exit 1
fi
case "$1" in
  -i) cp "$2" "$BOT_AGENT_STUB_DIR/modules/${_n%.cil}" ;;
  -r) rm "$BOT_AGENT_STUB_DIR/modules/$_n" ;;
  *) exit 2 ;;
esac
`)
	return modules
}

func touchStub(t *testing.T, rg *rig, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(rg.stubs, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

const semoduleLoad = "semodule -i deploybot_agent.cil"

// The rule is loaded at install, kept by a rerun, loaded again when it is
// gone, and removed by remove.
func TestInstallerSELinuxLifecycle(t *testing.T) {
	t.Parallel()
	rg := newRig(t)
	bundle := makeBundle(t, "0.2.0")
	cfg := writeOKConfig(t)
	module := filepath.Join(setSELinux(t, rg, "1"), "deploybot_agent")

	res := runBundle(t, bundle, rg, "", "check", "--runner")
	if res.code != 0 || !strings.Contains(res.stdout, "selinux: enforcing; rule deploybot_agent: missing (install adds it)\n") {
		res.fail(t, "", "check before install")
	}
	assertGone(t, module)
	before := treeSig(t, rg.root)
	res = runBundle(t, bundle, rg, "", "install", "--runner", "--runner-config", cfg, "--dry-run")
	if res.code != 0 || !strings.Contains(res.stdout, "dry-run: "+semoduleLoad+"\n") || strings.Contains(res.log, "semodule") || treeSig(t, rg.root) != before {
		res.fail(t, "", "install --dry-run")
	}

	res = mustInstall(t, bundle, rg, cfg)
	if body, err := os.ReadFile(module); err != nil || string(body) != selinuxModule {
		res.fail(t, "", "module text")
	}
	res = runBundle(t, bundle, rg, "", "check")
	if res.code != 0 || !strings.Contains(res.stdout, "selinux: enforcing; rule deploybot_agent: loaded\n") {
		res.fail(t, "", "check after install")
	}

	for _, cmd := range []string{"install", "upgrade"} {
		rg.truncateLog(t)
		if res = runBundle(t, bundle, rg, "", cmd, "--runner"); res.code != 0 || strings.Contains(res.log, "semodule") {
			res.fail(t, "", cmd+" rerun loaded the rule again")
		}
		if err := os.Remove(module); err != nil {
			t.Fatal(err)
		}
		if res = runBundle(t, bundle, rg, "", cmd, "--runner"); res.code != 0 || strings.Contains(res.stdout, "nothing changed") || !strings.Contains(res.stdout, ", SELinux rule added\n") {
			res.fail(t, "", cmd+" rerun without the rule")
		}
		assertExists(t, module)
	}

	rg.truncateLog(t)
	if res = runBundle(t, bundle, rg, "", "remove", "--dry-run"); !strings.Contains(res.stdout, "dry-run: semodule -r deploybot_agent\n") || strings.Contains(res.log, "semodule") {
		res.fail(t, "", "remove --dry-run")
	}
	touchStub(t, rg, "fail-semodule", "")
	if res = runBundle(t, bundle, rg, "", "remove"); res.code != 1 || !strings.Contains(res.stdout, "summary: remove incomplete\n") {
		res.fail(t, "", "remove with a failing semodule")
	}
	if err := os.Remove(filepath.Join(rg.stubs, "fail-semodule")); err != nil {
		t.Fatal(err)
	}
	if res = runBundle(t, bundle, rg, "", "remove"); res.code != 0 {
		res.fail(t, "", "remove")
	}
	assertGone(t, module)
}

// An upgrade loads the rule before the agent restarts, and a rollback
// leaves it: the older version needs it too.
func TestInstallerSELinuxUpgradeRollback(t *testing.T) {
	t.Parallel()
	rg := newRig(t)
	mustInstall(t, makeBundle(t, "0.2.0"), rg, writeOKConfig(t))
	plantEnv(t, rg)
	module := filepath.Join(setSELinux(t, rg, "1"), "deploybot_agent")
	next := makeBundle(t, "0.2.1")

	touchStub(t, rg, "fail-semodule", "")
	before := treeSig(t, rg.root)
	res := runBundle(t, next, rg, "", "upgrade", "--runner")
	if res.code != 1 || !strings.Contains(res.stderr, "SELinux is enforcing: could not load the rule deploybot_agent") ||
		!strings.Contains(res.stdout, "nothing changed\n") || treeSig(t, rg.root) != before {
		res.fail(t, "", "upgrade with a failing semodule")
	}
	if err := os.Remove(filepath.Join(rg.stubs, "fail-semodule")); err != nil {
		t.Fatal(err)
	}

	rg.truncateLog(t)
	if res = runBundle(t, next, rg, "", "upgrade", "--runner"); res.code != 0 {
		res.fail(t, "", "upgrade")
	}
	assertLogOrder(t, res, "upgrade", semoduleLoad, "systemctl daemon-reload", "systemctl restart bot-agent.service")
	if res = runBundle(t, next, rg, "", "rollback"); res.code != 0 {
		res.fail(t, "", "rollback")
	}
	assertExists(t, module)
}

// Programs that remove leaves on the host hide the Docker socket too, so
// they need the rule at their next start.
func TestInstallerSELinuxRemoveKeepsRuleForPrograms(t *testing.T) {
	t.Parallel()
	rg := newRig(t)
	bundle := makeBundle(t, "0.2.0")
	module := filepath.Join(setSELinux(t, rg, "1"), "deploybot_agent")
	mustInstall(t, bundle, rg, writeOKConfig(t))
	plantWorkloads(t, rg)
	const left = "left in place: SELinux rule deploybot_agent (the programs left on this host need it; to delete it: semodule -r deploybot_agent)\n"
	res := runBundle(t, bundle, rg, "", "remove")
	if res.code != 0 || !strings.Contains(res.stdout, "left in place: deploybot-demo-web.service\n") || !strings.Contains(res.stdout, left) {
		res.fail(t, "", "remove")
	}
	assertExists(t, module)
	res = runBundle(t, bundle, rg, "", "remove", "--remove-workloads")
	if res.code != 0 || strings.Contains(res.stdout, left) {
		res.fail(t, "", "remove --remove-workloads")
	}
	assertGone(t, module)
}

// Without a usable semodule an enforcing host is refused before any write;
// a permissive one is only warned. A host without SELinux never runs it.
func TestInstallerSELinuxUnavailable(t *testing.T) {
	t.Parallel()
	bundle := makeBundle(t, "0.2.0")
	cfg := writeOKConfig(t)
	install := []string{"install", "--runner", "--runner-config", cfg}

	t.Run("load fails", func(t *testing.T) {
		rg := newRig(t)
		setSELinux(t, rg, "1")
		touchStub(t, rg, "fail-semodule", "")
		before := treeSig(t, rg.root)
		res := runBundle(t, bundle, rg, "", install...)
		if res.code != 1 || !strings.Contains(res.stdout, "nothing changed\n") || treeSig(t, rg.root) != before {
			res.fail(t, "", "enforcing")
		}
		setSELinux(t, rg, "0")
		res = runBundle(t, bundle, rg, "", install...)
		if res.code != 0 || !strings.Contains(res.stdout, "warning: SELinux is permissive: could not load the rule deploybot_agent\n") {
			res.fail(t, "", "permissive")
		}
	})
	t.Run("semodule missing", func(t *testing.T) {
		rg := newRig(t)
		setSELinux(t, rg, "1")
		rg.noSemodule = true
		before := treeSig(t, rg.root)
		res := runBundle(t, bundle, rg, "", install...)
		if res.code != 1 || !strings.Contains(res.stderr, "SELinux is enforcing: semodule is missing; install policycoreutils") || treeSig(t, rg.root) != before {
			res.fail(t, "", "install")
		}
		res = runBundle(t, bundle, rg, "", "check", "--runner")
		if res.code != 1 || !strings.Contains(res.stdout, "summary: check failed: SELinux is enforcing and semodule is missing\n") {
			res.fail(t, "", "check")
		}
	})
	t.Run("SELinux off", func(t *testing.T) {
		rg := newRig(t)
		setSELinux(t, rg, "1")
		if err := os.RemoveAll(filepath.Join(rg.root, "sys")); err != nil {
			t.Fatal(err)
		}
		mustInstall(t, bundle, rg, cfg)
		res := runBundle(t, bundle, rg, "", "check")
		if res.code != 0 || strings.Contains(res.log, "semodule") || strings.Contains(strings.ToLower(res.stdout), "selinux") {
			res.fail(t, "", "check")
		}
	})
}

// A service that is not running is named, with its status, in both enrol
// paths. DD gx0b: it was reported as a server that did not answer.
func TestInstallerEnrollNamesFailedService(t *testing.T) {
	t.Parallel()
	bundle := makeBundle(t, "0.2.0")
	for _, tc := range []struct{ status, want string }{
		{"226\n", "bot-agent.service did not start (226/NAMESPACE); see: journalctl -u bot-agent.service"},
		{"1\n", "bot-agent.service did not start (status 1); see: journalctl -u bot-agent.service"},
		{"0\n", "bot-agent.service did not start; see: journalctl -u bot-agent.service"},
	} {
		for _, args := range [][]string{{"enroll", "--approve"}, {"enroll"}} {
			rg := newRig(t)
			mustInstall(t, bundle, rg, writeOKConfig(t))
			touchStub(t, rg, "agent-down", "")
			touchStub(t, rg, "main-status", tc.status)
			res := runBundle(t, bundle, rg, "join-token-test-value\n", append(args, "--server", "wss://example.invalid")...)
			if res.code != 1 || !strings.Contains(res.stderr, "enroll failed: "+tc.want+"\n") || strings.Contains(res.stderr, "no answer from the server") {
				res.fail(t, "join-token-test-value", strings.Join(args, " "))
			}
		}
	}
}

// The module compiles both where container-selinux defines the socket's type
// and where it does not.
func TestSELinuxModuleCompiles(t *testing.T) {
	secilc, err := exec.LookPath("secilc")
	if err != nil {
		t.Skip("secilc is not installed")
	}
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	base := write("base.cil", selinuxTestBase)
	typ := write("type.cil", "(type container_var_run_t)(roletype object_r container_var_run_t)\n")
	mod := write("deploybot_agent.cil", selinuxModule)
	compile := func(files ...string) string {
		out := filepath.Join(dir, "policy")
		args := append([]string{"-o", out, "-f", os.DevNull}, files...)
		if b, err := exec.Command(secilc, args...).CombinedOutput(); err != nil {
			t.Fatalf("secilc: %v\n%s", err, b)
		}
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if compile(base) != compile(base, mod) {
		t.Fatal("the module changes a policy without container_var_run_t")
	}
	if compile(base, typ) == compile(base, typ, mod) {
		t.Fatal("the module adds nothing where container_var_run_t exists")
	}
}

const selinuxTestBase = `(class process (transition))(class sock_file (read mounton))(classorder (process sock_file))
(sid kernel)(sidorder (kernel))(user system_u)(role object_r)(role r)(type init_t)(type kernel_t)
(sensitivity s0)(sensitivityorder (s0))(category c0)(categoryorder (c0))(sensitivitycategory s0 (c0))
(level low (s0))(levelrange lr (low low))(userrole system_u r)(userrole system_u object_r)
(roletype r kernel_t)(roletype r init_t)(userlevel system_u low)(userrange system_u lr)
(sidcontext kernel (system_u r kernel_t lr))
(allow init_t self (process (transition)))
`
