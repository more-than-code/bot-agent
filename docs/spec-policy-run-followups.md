# Spec: close the gaps left after the policy-run hardening

DD izgz (DEF-20261214-policy-run-rollback-and-recover-leave-sm-izgz) and DD ytns (DEF-20261214-agent-protocol-v1-22-item-5-names-the-ol-ytns). Tier 3: root helper (`internal/runner/hostpolicy.go`) and contract text. Builds on bot-agent PR 49 (DD vi4g, `docs/spec-host-policy-apply-hardening.md`). This branch starts from PR 49's branch, and its code waits for PR 49 to merge. No wire change, no new agent-protocol version. Status: approved by Joe on 2026-12-14 (decision card, "Approve both"); built on this branch.

Found in the review of PR 49. None of the five gives privilege.

## 1. A failed rollback write reports the wrong hash and drops the retry

Today, when `policyRollback` cannot write the previous file back, `result.json` says `failed` `write_failed` with the previous file's hash. But runner.toml is still the new file. The journal is then removed, so nothing retries.

Change: report the hash of the file actually on disk (the new hash), and keep `journal.json`. The next helper activation then starts `policy-run --recover`, which tries the rollback again. `result.json` still says `failed` `write_failed` until a retry succeeds.

## 2. Recover after a lost result.json says changed

Today, if recover puts `.prev` back but cannot write `result.json`, the journal stays. The next recover then finds runner.toml at the base hash and records `failed` `changed`.

Change: in recover, runner.toml at the journal's `base_hash` means the rollback already happened. It records `rolled_back` `not_reconnected` and does not restart bot-agent again.

## 3. Recovery can restart bot-agent during a deploy

Today `startPolicyRecovery` checks only the upgrade lock and the policy unit.

Change: also skip while `otherLocksHeld` (image, edge and host-file locks), the same check `host_policy_apply` makes. The journal stays, so the next activation tries again.

## 4. The hello marker directory is read differently from systemd

The agent gets `BOT_AGENT_STATE_DIR` from systemd's `EnvironmentFile`, where the last assignment wins and an empty value means unset. The helper keeps the last *non-empty* value (install.sh's rule).

Change: the last assignment wins, and an empty last assignment means the default (`/var/lib/bot-agent`), as systemd and the agent do. The character allowlist stays: a path outside `[A-Za-z0-9._/+-]` (for example one with a space) falls back to the default. `docs/install.md` says so under "State directory". install.sh `hello_marker_path` gets the same last-assignment rule, so the installer and the helper agree.

## 5. Contract text (ytns)

The bot-agent copy of `docs/contracts/agent-protocol-v1.md`, v1.22 item 5, gets an amendment note dated when PR 49 merges. The note says:
- `.prev` lives at `/var/lib/bot-agent-runner/policy/runner.toml.prev`;
- the mode and group are kept;
- the hello marker is `last_hello` in `BOT_AGENT_STATE_DIR` from `/etc/bot-agent/env`;
- `journal.json` and `policy-run --recover` finish a killed run;
- the rollback uses a fresh context.

`packaging/runner.toml.example` names the new `.prev` path. The bot-control-plane copy is frozen and changes at the next release, like every contract copy.

## Tests

- Rollback write failure (fault hook): `result.json` has the new hash, the journal is kept, and the next recover rolls back.
- Recover with runner.toml at the base hash: `rolled_back` with no restart.
- Recovery is not started while an image lock is held, and is started once it is released.
- Env file: `BOT_AGENT_STATE_DIR=/srv/a` then `BOT_AGENT_STATE_DIR=` gives the default. The installer test gets the same case.
- `go test -race ./internal/runner/... ./internal/agent/run/...`, the packaging suite, and the linux amd64 and arm64 builds.

## Rollback

Revert the PR. Item 1's kept journal is finished by the PR 49 code too (it recovers any journal).

## Recommendation

Approve all five. Items 1 to 3 make the recovery do what PR 49 meant it to do. For item 4, matching systemd is safer than documenting the gap: a mismatch can only end in a rollback. Item 5 is the text. Decisions taken here, for Joe to overrule: keep the journal after a failed rollback write, and match systemd for the empty value but keep the character allowlist.
