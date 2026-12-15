# Spec: the host names the org it joined (agent-protocol v1.32, DD cfv3)

Status: rev 1, approved by Joe 2026-12-06 ("Approve as written"). Tier 3 (agent-protocol contract, installer output).

## Why

With enrol by approval (v1.30), anyone signed in to Deploybot can create an org and become its owner. Whoever learns a host's pending code (shell output, chat, journal) can approve the host into their own org before the real admin does. The real admin then sees "already approved by someone else" in the console (bot-control-plane, same defect), but on the host nothing says where it went: `install.sh check` prints no enrol line once the credential is in place, and the agent logs nothing about the org. The host then takes work from the other org, within what its `runner.toml` allows.

The person setting up the host must be able to see, on the host, which org it joined.

## Changes

### Contract diff (agent-protocol v1.32)

| | Before (v1.31) | After (v1.32) |
|---|---|---|
| `hello_ok` | `{"v","type","host_id","heartbeat_sec","server_time","config"}` | adds `"org"`: the slug of the org that owns the host, `^[a-z0-9][a-z0-9-]{0,63}$` (the api-v1 org slug grammar). A v1.32 server always sends it. |
| Agent | ignores unknown `hello_ok` fields (plain `json.Unmarshal`) | reads `org`; absent (older server) or not matching the grammar means "unknown" and is never printed |
| `last_hello` marker | empty file, `0600`, touched after each acknowledged hello | same file, mode and timing; its content is `org=<slug>\n`, or empty when the org is unknown |

The slug, not the display name: slugs are unique and limited to `[a-z0-9-]`, so another org cannot copy the real org's slug, and the shell can print it without escaping. The agent still sees no org id, no member and no project beyond what it already sees.

### bot-control-plane

- The agent gateway puts the host's org slug in `hello_ok.org` (one read of the host's org, which it already loads for the host). An org rename changes the slug the host sees on its next connection.
- `docs/contract-status.md` sentence for v1.32; frozen contract copies at release.
- Test: `hello_ok` carries the host's org slug.

### bot-agent

- Agent: after `hello_ok`, when the slug differs from the last one it logged in this process, log once `bot-agent: connected as host <host_id> in org <slug>`. Write `org=<slug>\n` to `last_hello` (still `O_NOFOLLOW`, `0600`, atomic through a temporary file so the helper's mtime check keeps working).
- `install.sh check`: when the credential is in place and the marker has a valid `org=` line, print `enrolled: org <slug>`; with no or an invalid line, print `enrolled: org unknown (no hello yet, or agent or server older than v1.32)`. A new enrol (`enroll`, with a join token or `--approve`) deletes the marker once `init` has written the new credential, so check never names the org of an earlier credential (DD zu3x). The value is checked against the slug grammar before printing, like the enrol state file.
- The helper (`bot-agent-runner`) only reads the marker's mtime; it does not read the content. No root-helper change.

## Not in scope, proposed only (needs Joe's yes)

**Same-network approval.** Accept an approval only when the approver's browser address matches the address the host's request came from (or the same /24 or /64), with a per-org setting to turn it off. It stops a remote stranger who saw the code, but breaks the common case of approving from a phone on mobile data while the host sits in a data centre, so it would need an "I am not on the host's network" escape that brings the risk back. Recommendation: not now; revisit if codes are ever shared more widely (for example in a hosted multi-tenant setup).

## Contracts preserved

- Older agents ignore `org` (unknown fields are ignored in `hello_ok`). Older servers omit it and v1.32 agents print "org unknown". No release order is needed.
- `last_hello` keeps its path, owner, mode and the meaning of its mtime for the helper and `install.sh`.
- api-v1 unchanged.

## Acceptance criteria

1. Against a v1.32 server, the agent's first connection logs the org slug once, and `last_hello` holds `org=<slug>`.
2. `sudo install.sh check` on an enrolled host prints `enrolled: org <slug>`.
3. A marker with a bad value (`org=../x`, control characters, too long) prints `org unknown`, never the raw value.
4. A v1.31 server: the agent connects as today and check prints `org unknown …`.
5. The helper's policy apply still sees the hello (mtime) after the marker gains content.

## Tests

- bot-agent: `run` tests for the log line (once per slug), the marker content and mode; packaging tests for the check line, a bad value and a missing marker; `go test -race ./internal/agent/run/...`.
- bot-control-plane: agent gateway test for `hello_ok.org`.

## Rollback

Revert both PRs. An agent that wrote `org=` content keeps working with an older server (it then writes an empty marker); `install.sh` from an older bundle ignores the content.

## Release

Ships with the next server release and bot-agent v0.2.23. The CHANGELOG bullet goes in the release commit.
