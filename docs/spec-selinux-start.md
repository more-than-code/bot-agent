# Spec: the agent starts on SELinux hosts with Docker

Rev 2, 2026-12-25 (section 3 item 6, after review). DD gx0b (DEF-20261225-agent-does-not-start-on-selinux-hosts-wi-gx0b). Tier 3: the installer adds a rule to the host's SELinux policy. One bot-agent PR. No agent-protocol, api-v1, `runner.toml` or unit file change. **Status: approved by Joe on 2026-12-25 (decision card, "Approve the rule as written").**

## 1. Problem

On a host with SELinux enforcing and Docker running, `bot-agent.service` never starts. `install.sh` passes, then `enroll` fails with "no answer from the server yet", which blames the server.

Seen on SUSE Linux Enterprise 16.0 (systemd 257, container-selinux 2.239.0, bot-agent v0.2.25) and AlmaLinux 10, on 2026-12-25.

The unit has `InaccessiblePaths=-/run/docker.sock -/var/run/docker.sock`. To hide the socket, systemd mounts an empty one over it. SELinux refuses that mount, so systemd stops the service with `226/NAMESPACE`:

```
denied { mounton } scontext=system_u:system_r:init_t:s0 tcontext=system_u:object_r:container_var_run_t:s0 tclass=sock_file
```

The leading `-` in the unit covers only a missing path, not a refused mount.

Fedora's policy had the same problem with the D-Bus socket, and the change proposed there is also a `mounton` rule for `init_t` ([selinux-policy PR 3394](https://github.com/fedora-selinux/selinux-policy/pull/3394)).

**The agent is not the only one.** Three other sandboxes mount over the same socket:

| Sandbox | Line |
|---|---|
| Root helper, `bot-agent-runner@.service` | `ReadWritePaths=... -/var/run/docker.sock` (systemd bind-mounts the path onto itself) |
| Catalog programs, `internal/runner/files.go` | `InaccessiblePaths=` for the Docker, containerd and Podman sockets |
| Host file commands, `internal/runner/hostfile.go` | the same `InaccessiblePaths=` |

Checked on AlmaLinux 10.3 after the approval, without any workaround (systemd 257, container-selinux 2.250.0): the agent, the helper and a unit with the programs' `InaccessiblePaths=` all fail with 226 and the same denial. The Docker and containerd sockets both have the type `container_var_run_t`; there was no Podman socket. With the one rule below loaded, the agent, the helper, a program and a container deploy all work.

## 2. Goal

On an SELinux host, a clean install starts the agent, the helper and catalog programs with SELinux enforcing, and Docker's socket stays hidden from the agent and from programs exactly as on other hosts. When the agent does not start, enrol says so.

## 3. Changes (`packaging/install.sh`)

1. **The rule.** The installer holds one small SELinux module, `deploybot_agent`:

   ```
   (optional deploybot_agent_container_sock
       (allow init_t container_var_run_t (sock_file (mounton))))
   ```

   `optional` makes it do nothing while the host's policy has no `container_var_run_t` (no container-selinux yet). The policy is rebuilt when Docker's SELinux package is added later, and the rule then takes effect. Both cases were checked by compiling the module with and without the type.
2. **When it is loaded.** `install` and `upgrade` load it with `semodule -i` on a host where SELinux is on (enforcing or permissive), before any file is replaced and before the agent restarts. `upgrade` from Deploybot runs the same script, so it needs nothing extra. A run that finds this version already installed loads the rule only when it is missing.
3. **When it can't be loaded.** With SELinux enforcing, a missing `semodule` or a failed load stops `install` and `upgrade` with a message that names the cause, before any file changes. With SELinux permissive it is a warning, because the agent starts anyway.
4. **SELinux off or absent** (Debian and Ubuntu as shipped): nothing runs and nothing is printed. After turning SELinux on later, run `install.sh install` or `upgrade` again.
5. **`check`** changes nothing and prints one line on an SELinux host: `selinux: enforcing; rule deploybot_agent: loaded`, or `missing (install adds it)`. It fails when SELinux is enforcing and `semodule` is missing.
6. **`remove`** deletes the module, unless it leaves deployed programs on the host (`remove` without `--remove-workloads`). Those programs hide the socket too and would fail at their next start, so the module stays and `remove` prints how to delete it. Rev 1 deleted it always. **`rollback`** leaves it: the older version needs it too.
7. **Enrol's message.** When the wait ends and `bot-agent.service` is not running, both enrol paths say `enroll failed: bot-agent.service did not start (226/NAMESPACE); see: journalctl -u bot-agent.service`, with the status systemd reports. The server message stays for an agent that is running.
8. **Docs:** `docs/install.md` (what the rule is, how to see and remove it), `docs/design.md`, and the release notes.

## 4. Decision

**D1. How should the agent start on SELinux hosts?** Recommended: A.

| | What changes | Docker's socket | Cost |
|---|---|---|---|
| **A. The installer adds the rule** | one permission in the host's SELinux policy | stays hidden | the installer now touches the SELinux policy |
| B. Leave the line out on SELinux hosts | the unit differs per host | protected only by its file permissions: one `usermod -aG docker bot-agent`, or a socket opened to everyone, gives the agent root | a weaker sandbox on the hosts that chose a stricter system; the helper and programs need the same exception |
| C. Stop with instructions | `check` prints the module and the command | stays hidden | every owner of an SELinux host does a manual step before the first start |

Two other ideas do not work. Hiding all of `/run` from the agent also hides the helper's socket and the DNS files it needs. A `-` prefix, or any other way to hide one file, still needs the same mount.

## 5. What the rule allows

- **Who:** `init_t`, which is systemd itself. Not the agent, the helper, programs or containers.
- **What:** mounting something over a socket file of the container type. It does not allow opening, reading or connecting to the socket.
- **Who can use it:** someone who can already write system units, which is root.
- **No new input:** the text is fixed in the signed bundle. Nothing from the server, the agent or `runner.toml` reaches it.
- It is host-wide: other services that hide the Docker socket the same way will start too.

## 6. Contract diff

| Interface | Before | After |
|---|---|---|
| Host SELinux policy | untouched | module `deploybot_agent` on hosts with SELinux on |
| `install.sh check` | no SELinux line | one line on SELinux hosts; exit 1 when enforcing without `semodule` |
| `install.sh install`, `upgrade` | pass, then the agent fails to start | load the rule, or stop before changing files |
| `install.sh enroll` | "no answer from the server yet" | names the service when it is not running |
| `install.sh remove` | | also removes the module, unless programs stay on the host |
| Hosts without SELinux | | no change |

## 7. Tests

- Installer tests with stub `semodule`: SELinux absent, permissive and enforcing; `semodule` missing; load fails (no file changed); already installed with the rule present and missing; upgrade, rollback, remove and dry-run; the exact module text.
- Enrol, both paths: service not running gives the new message with its status; service running gives the old one.
- The module compiles with `secilc`, with and without `container_var_run_t`.
- `packaging_test.go` keeps asserting the unit's `InaccessiblePaths` line, so the protection cannot be dropped by accident.
- **On the SUSE 16 and AlmaLinux 10 VMs**, clean, with the workaround removed and SELinux enforcing, before the PR merges:
  1. `install`, `enroll --approve`, a catalog program and a container all work, with no new SELinux denial.
  2. The socket is hidden: from inside the agent's mount namespace (`nsenter -t <pid> -m`), `/run/docker.sock` is systemd's empty node, not Docker's socket.
  3. Installing the agent first and Docker second works.
  4. An upgrade started from the helper's own unit can load the module. SELinux may treat it differently there than in a root shell.
  5. The containerd and Podman sockets: if one has another SELinux type and fails, its type is added to the rule here, as a revision of this spec.

A Deploybot upgrade downloads a signed release, so item 4 is checked with a unit started the same way, then again on the first release.

Gates: the ones the path map selects (`packaging/` selects every check), as a non-root user.

## 8. Release and rollback

A normal bot-agent release. None of today's production hosts is known to run SELinux, so nothing changes for them. Test VMs drop their hand-made module `botagent_dockersock` first.

Rollback: `semodule -r deploybot_agent` on the host, or `install.sh remove`. Without the rule the agent does not start on an SELinux host with Docker, as today.

## 9. Not in this spec

- Running the agent in an SELinux domain of its own. That would be stronger, and much larger.
- Asking container-selinux to add this rule for everyone. Worth doing later; installed systems would still need ours.
