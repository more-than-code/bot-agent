# Spec: harden the console host-policy apply in the root helper

DD vi4g (DEF-20261123-host-policy-apply-runner-toml-forced-to-vi4g). Tier 3: it changes what `bot-agent-runner policy-run` does as root (`internal/runner/hostpolicy.go`). No protocol change (agent-protocol v1.22 shapes and result values stay). Status: approved by Joe on 2026-12-14 ("Approve both"); built in the same PR. Item 1 was amended after review (keep the group); Joe approved the amendment on 2026-12-14 ("yes" in the project chat).

Found in the 2026-11-23 security review; none of the four gives privilege. Checked against dev on 2026-12-14: all four are still as described.

## 1. runner.toml mode is forced to 0644

`policyRun` writes the new file and the rollback with `atomicWrite(path, …, 0o644)`. The loader accepts `0600` and `0640`, so an owner who kept runner.toml private finds it world-readable after the first console apply.

Change: `Lstat` the current file before the write (it is already read with `readSmallNoFollow`) and write with its permission bits minus group and world write (`mode &^ 0o022`); if the stat fails, keep `0o644`. The owner stays root. **Amended 2026-12-14 after review:** the old file's group is kept too (`root:<group>`), on apply, rollback and recovery. Writing it as `root:root` would make a `0640 root:bot-agent` file, the only private mode an apply can reach (the agent must read the file to report `console_policy`), unreadable to the agent: programs and images would turn off while the apply still recorded `succeeded`. `0644` and `root:root` remain the fallback when the stat fails.

## 2. The helper waits on a fixed hello marker path

`waitHello` watches `/var/lib/bot-agent/last_hello`. The agent writes it under its state directory, and `install.sh` honours `BOT_AGENT_STATE_DIR` in `/etc/bot-agent/env`. On a host with another state directory every console apply rolls back as `not_reconnected`.

Change: resolve the marker as `install.sh` `hello_marker_path` does: read `BOT_AGENT_STATE_DIR` from `/etc/bot-agent/env` (no-follow open, size-capped), accept only an absolute path of `[A-Za-z0-9._/+-]` with no `..` segment, else the default. Trust note: the env file is the agent's; a compromised agent could already touch the default marker to fake a hello, so reading the path from it gives it nothing new. The helper only `Lstat`s the marker and never follows a link (unchanged).

## 3. No recovery when policy-run is killed

If `policy-run` dies between writing the new runner.toml and the hello (reboot, `RuntimeMaxSec`), the new file stays and `.prev` is never restored. The rollback restart also reuses a context that SIGTERM has already cancelled.

Change:
- Before writing runner.toml, `policy-run` writes `journal.json` (`base_hash`, `new_hash`, start time) in the policy state directory (`/var/lib/bot-agent-runner/policy`, root `0700`); it removes it after writing `result.json`.
- The helper's sandbox cannot write `/etc/bot-agent`, so recovery runs in the transient `policy-run` unit, which can: at each helper activation (the agent talks to the helper right after it starts, so a reboot is covered), a journal left behind with no `policy-run` unit active makes the helper start that unit with `--recover`, the same way it starts an apply (`PolicyUnitArgs`). Under the existing `policy.lock`, recover mode does: if runner.toml's hash is the journal's `new_hash`, put `.prev` back, restart `bot-agent.service`, and write `result.json` as `rolled_back` / `not_reconnected` (an existing value: the agent never reconnected under the new file before the run ended); otherwise (the owner edited the file since) leave the file and record `failed` / `changed`. Then remove the journal. An apply that finds a journal runs the same recovery first.
- The rollback write and restart use a fresh `context.WithTimeout(context.Background(), 60*time.Second)`, so a SIGTERM during the wait still rolls back.

## 4. runner.toml.prev lives in a directory the agent can write

`.prev` is `/etc/bot-agent/runner.toml.prev`, and `/etc/bot-agent` is `1770 root:bot-agent`. A compromised agent can pre-create that name (a link or a directory) so every apply fails `write_failed` (denial only; the write never follows a link).

Change: keep `.prev` as `/var/lib/bot-agent-runner/policy/runner.toml.prev` (root `0700`). An old `/etc/bot-agent/runner.toml.prev` that is a regular root-owned file is left alone (the owner's copy); docs/design.md and docs/install.md name the new path.

## Tests (internal/runner, as a non-root user with the test Sys)

1. A `0600` and a `0640` runner.toml keep their mode after apply and after rollback; a `0664` one becomes `0644`; as root, a `0640 root:<gid>` file keeps its group after both.
2. A custom `BOT_AGENT_STATE_DIR` marker counts as the hello; a bad value (relative, `..`, odd characters) falls back to the default.
3. A journal with runner.toml at `new_hash` is rolled back on the next run with `not_reconnected`; with another hash it records `changed` and leaves the file; a cancelled context still rolls back.
4. A link or directory at the old `/etc/bot-agent/runner.toml.prev` no longer makes the apply fail; `.prev` is written under the policy state directory.
5. `go test -race ./internal/runner/... ./internal/agent/run/...`, and the linux amd64 and arm64 builds.

## Rollback

Revert the PR. A journal or `.prev` left under the policy state directory by the new code is ignored by the old code (it only reads `/etc/bot-agent/runner.toml.prev`, which it rewrites before use).

## Recommendation

Approve all four as one PR. Item 1 is a privacy fix the owner would expect; items 2 and 3 stop a console apply from failing or leaving a host on an unconfirmed policy; item 4 removes a denial an agent can cause. No new input from the server, no protocol change, and the result values stay the v1.22 ones.
