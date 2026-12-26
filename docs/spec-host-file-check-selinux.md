# Spec: host config files can be edited on SELinux hosts

Rev 2, 2026-12-26 (a size-limited file for the error line; the named pipe of rev 1 failed on real SELinux hosts). DD q1t9 (DEF-20261225-editing-a-host-config-file-always-fails-q1t9). Tier 3: it changes how the root helper starts a command. One bot-agent PR. No agent-protocol, api-v1, `runner.toml`, installer, unit file or SELinux rule change. **Status: approved by Joe on 2026-12-26 (decision card, "Approve the spec as written").**

## 1. Problem

On a host with SELinux enforcing, every change to a host config file is refused with `check_failed`, stage `check`, reason `check_error`. The file's own check command never runs, so a valid file is refused too. Seen on AlmaLinux 10.3 (systemd 257, bot-agent v0.2.25 with the installer of PR 80).

The helper runs the check, idle and health commands with `systemd-run --pipe`. That option hands the helper's own input and output pipes to systemd in a D-Bus message. SELinux does not let the message bus carry the helper's pipes, so the bus drops the connection:

```
Failed to start transient service unit: Connection reset by peer
denied { write } comm="dbus-broker" path="pipe:[66501]" scontext=system_u:system_r:system_dbusd_t:s0-s0:c0.c1023 tcontext=system_u:system_r:unconfined_service_t:s0 tclass=fifo_file
```

The input file goes the same way. SELinux checks that one by the file's label, so some directories in `/etc` with their own label may be refused too, even if the pipes were allowed.

## 2. Goal

A host config file can be applied with SELinux enforcing, with the same results, limits and sandbox as on other hosts. Hosts without SELinux run the commands the new way too, with the same results; the one difference is the 16 MB limit in section 3.

## 3. Changes (`internal/runner`)

1. **No `--pipe`.** The command line gets three properties instead, and systemd opens the files itself. No file or pipe travels over the message bus.

   | Stream | Today | New |
   |---|---|---|
   | input of the check | the open candidate file | `StandardInput=file:/etc/<dir>/.<file>.deploybot-new` |
   | input of idle and health | `/dev/null` | `StandardInput=null` |
   | output | read and thrown away | `StandardOutput=null` |
   | error line | the helper's pipe | `StandardError=file:/run/bot-agent/hostfile-err-<name>-<16 hex>` |

2. **The error line.** The helper makes an empty file for each command, root `0600`, in `/run/bot-agent` (root `0700`, in memory, where its locks already are). When the command ends, it reads the first 513 bytes, as today, and removes the file.
3. **A size limit.** The unit gets one more property, `LimitFSIZE=16M`, so a command that prints errors without end cannot fill the host's memory. A command that writes a file larger than 16 MB is stopped, also in its private `/tmp`. Today it is not.
4. **What `systemd-run` itself prints** no longer mixes with the command's error line. It is thrown away.

Everything else stays: today's 18 sandbox properties, `run_as`, the time limits, the exit codes, the reason token rule, one log line per apply.

## 4. Decision

**D1. How should the check command run on SELinux hosts?** Recommended: A.

| | What changes | Cost |
|---|---|---|
| **A. systemd opens the files itself** | about 40 lines in the root helper, on every host | the way the command gets its input changes for hosts that work today, so it is checked there too |
| B. Add an SELinux rule to PR 80's module | the message bus may write to pipes of any service of the type `unconfined_service_t` | a wider host-wide permission than PR 80's, and a second one for each `/etc` directory with its own label |

A needs no new permission on the host and does not touch PR 80.

## 5. Security

- **No new input.** The names in the three properties come from `runner.toml` (`<dir>`, `<file>`, `<name>`, letters, digits, `.`, `_` and `-` only, first character never `.` or `-`) and 8 random bytes. The agent and the server still choose only which listed file to change.
- **Opening the candidate by path.** Today the helper passes a file it already has open. Now systemd opens it by name, as root. That is safe because the helper has just checked that `/etc` and `/etc/<dir>` are owned by root and not writable by anyone else, and created the candidate itself. Only root could swap it.
- **The error file's path.** systemd opens it for writing as root, so nobody else may be able to replace it. `/run/bot-agent` is root `0700`; the agent cannot enter it.
- **The content stays private.** It is not put in the unit's properties, which any user can read. Only the path is.
- **Failure is closed.** If systemd cannot open a file, the command does not run and the exit code is not 0: `check_error`, and the host's file stays as it was.

If the helper is killed during a command, the error file (at most 16 MB, usually one line) can stay in `/run/bot-agent`. The next command for the same host file removes it, and so does a reboot. It is root only.

## 6. Contract diff

| Interface | Before | After |
|---|---|---|
| `host_file_apply` request, result, reasons | | no change |
| Check, idle and health commands | error output is a pipe; no file size limit | error output is a regular file; no file over 16 MB |
| Hosts without SELinux | | same results, plus the 16 MB limit |

## 7. Tests

- The exact argument list for a check, an idle and a health command.
- The real run function against a stub `systemd-run` that opens the paths like systemd does: exit codes 0 and 2 to 5, one line, 2 KiB of errors, input byte for byte, timeout, killed command, a command that never starts. The error file is gone after each, and a leftover one is removed.
- An error file that cannot be made refuses the apply and leaves the file unchanged.
- The existing host file tests keep passing.
- **On real machines, before the PR merges:** `host_file_apply` with a valid file, a file the check refuses with `bad_…`, and a health command, on AlmaLinux 10.3 and SLES 16.0 (SELinux enforcing, no new denial) and on Debian 13.

## 8. Evidence so far

The scripts `try.sh` (rev 1) and `try2.sh` (rev 2), in the project's files under `selinux-hostfile/`, run the commands with the helper's sandbox.

| System | `--pipe` | Named pipe (rev 1) | File (rev 2) |
|---|---|---|---|
| AlmaLinux 10 container, no SELinux | works | works | works |
| Debian 13 | works | works | works |
| AlmaLinux 10.3, SELinux enforcing | fails | fails: systemd may not write to a pipe in `/run` | works |
| SLES 16.0, SELinux enforcing | fails | fails the same way | works |

"Works" means: the same input byte for byte (also from a file labelled `httpd_config_t`), the error line, exit codes 0, 2 and 4, the time limit, and an endless error output cut at 16 MB. The exit code after that cut differs by system (2 or 255). The helper does not rely on it: an error output over 512 bytes is `check_error` for any exit code but 0, as today. The trial used the commands alone, not a Deploybot build; section 7 lists what is checked with the build.

Fedora's policy allows systemd (`init_t`) to write regular files there: `files_rw_generic_pids(init_t)` in `policy/modules/system/init.te`.

`StandardInput=file:` and `StandardError=file:` need systemd 236, the version that also brought `--collect`, which the helper already uses.

## 9. Release and rollback

A normal bot-agent release, no order with the server. On an SELinux host it also needs PR 80, without which the helper does not start. Rollback is the previous agent version: editing host files fails on SELinux hosts again, and nothing else changes.

Docs in the same PR: `docs/design.md` ("Running as run_as") and the release notes.
