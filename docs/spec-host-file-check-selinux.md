# Spec: host config files can be edited on SELinux hosts

Rev 1, 2026-12-26. DD q1t9 (DEF-20261225-editing-a-host-config-file-always-fails-q1t9). Tier 3: it changes how the root helper starts a command. One bot-agent PR. No agent-protocol, api-v1, `runner.toml`, installer, unit file or SELinux rule change. **Status: waits for Joe's approval.**

## 1. Problem

On a host with SELinux enforcing, every change to a host config file is refused with `check_failed`, stage `check`, reason `check_error`. The file's own check command never runs, so a valid file is refused too. Seen on AlmaLinux 10.3 (systemd 257, bot-agent v0.2.25 with the installer of PR 80).

The helper runs the check, idle and health commands with `systemd-run --pipe`. That option hands the helper's own input and output pipes to systemd in a D-Bus message. SELinux does not let the message bus carry the helper's pipes, so the bus drops the connection:

```
Failed to start transient service unit: Connection reset by peer
denied { write } comm="dbus-broker" path="pipe:[66501]" scontext=system_u:system_r:system_dbusd_t:s0-s0:c0.c1023 tcontext=system_u:system_r:unconfined_service_t:s0 tclass=fifo_file
```

The input file goes the same way. SELinux checks that one by the file's label, so some directories in `/etc` with their own label may be refused too, even if the pipes were allowed.

## 2. Goal

A host config file can be applied with SELinux enforcing, with the same results, limits and sandbox as on other hosts. Nothing changes for hosts without SELinux.

## 3. Changes (`internal/runner`)

1. **No `--pipe`.** The command line gets three properties instead, and systemd opens the files itself. No file or pipe travels over the message bus.

   | Stream | Today | New |
   |---|---|---|
   | input of the check | the open candidate file | `StandardInput=file:/etc/<dir>/.<file>.deploybot-new` |
   | input of idle and health | `/dev/null` | `StandardInput=null` |
   | output | read and thrown away | `StandardOutput=null` |
   | error line | the helper's pipe | `StandardError=file:/run/bot-agent/hostfile-err-<name>-<16 hex>.fifo` |

2. **The error line.** The helper makes a named pipe (FIFO) for each command, root `0600`, in `/run/bot-agent` (root `0700`, where its locks already are). It opens the reading end before the command starts, keeps the first 513 bytes as today, throws the rest away, and removes the pipe when the command ends. A pipe, not a file, so a command that prints without end cannot fill the disk.
3. **After the command ends** the helper waits at most 2 s for the pipe to close, the same limit as today.
4. **What `systemd-run` itself prints** no longer mixes with the command's error line. It is thrown away.

Everything else stays: the 18 sandbox properties, `run_as`, the time limits, the exit codes, the reason token rule, one log line per apply.

## 4. Decision

**D1. How should the check command run on SELinux hosts?** Recommended: A.

| | What changes | Cost |
|---|---|---|
| **A. systemd opens the files itself** | about 60 lines in the root helper, on every host | the way the command gets its input changes for hosts that work today, so it is checked there too |
| B. Add an SELinux rule to PR 80's module | the message bus may write to pipes of any service of the type `unconfined_service_t` | a wider host-wide permission than PR 80's, and a second one for each `/etc` directory with its own label |

A needs no new permission on the host and does not touch PR 80.

## 5. Security

- **No new input.** The names in the three properties come from `runner.toml` (`<dir>`, `<file>`, `<name>`, letters, digits, `.`, `_` and `-` only, first character never `.` or `-`) and 8 random bytes. The agent and the server still choose only which listed file to change.
- **Opening the candidate by path.** Today the helper passes a file it already has open. Now systemd opens it by name, as root. That is safe because the helper has just checked that `/etc` and `/etc/<dir>` are owned by root and not writable by anyone else, and created the candidate itself. Only root could swap it.
- **The error pipe's path.** systemd opens it for writing as root, so nobody else may be able to replace it. `/run/bot-agent` is root `0700`; the agent cannot enter it.
- **The content stays private.** It is not put in the unit's properties, which any user can read. Only the path is.
- **Failure is closed.** If systemd cannot open a file, the command does not run and the exit code is not 0: `check_error`, and the host's file stays as it was.

If the helper is killed during a command, an empty pipe can stay in `/run/bot-agent` until the next reboot. It holds no data.

## 6. Contract diff

| Interface | Before | After |
|---|---|---|
| `host_file_apply` request, result, reasons | | no change |
| Check, idle and health commands | input is a regular file, error output is a pipe | the same |
| Hosts without SELinux | | same results |

## 7. Tests

- The exact argument list for a check, an idle and a health command.
- The real run function against a stub `systemd-run` that opens the paths like systemd does: exit codes 0 and 2 to 5, one line, 2 KiB of errors, more than the pipe holds, input byte for byte, timeout, killed command, a child that keeps the pipe open, a command that never opens the pipe. The pipe is gone after each.
- A pipe that cannot be made refuses the apply and leaves the file unchanged.
- The existing host file tests keep passing.
- **On real machines, before the PR merges:** `host_file_apply` with a valid file, a file the check refuses with `bad_…`, and a health command, on AlmaLinux 10.3 and SLES 16.0 (SELinux enforcing, no new denial) and on Debian 13.

## 8. Evidence so far

`/mnt/project-files/selinux-hostfile/try.sh` in the project's files runs both ways next to each other with the helper's sandbox.

| System | `--pipe` | This spec |
|---|---|---|
| AlmaLinux 10 container, systemd 257, no SELinux | works | works: the same input and error line, 300,000 bytes of errors read without blocking |
| AlmaLinux 10.3 and SLES 16.0, SELinux enforcing | see section 1 | being checked |

`StandardInput=file:` and `StandardError=file:` need systemd 236, the version that also brought `--collect`, which the helper already uses.

## 9. Release and rollback

A normal bot-agent release, no order with the server. On an SELinux host it also needs PR 80, without which the helper does not start. Rollback is the previous agent version: editing host files fails on SELinux hosts again, and nothing else changes.

Docs in the same PR: `docs/design.md` ("Running as run_as") and the release notes.
