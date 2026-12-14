# Spec: say why an image task was refused under the host policy (agent-protocol v1.33)

DD 22cv (DEF-20261126-agent-sends-bare-policy-denied-for-five-22cv). Tier 3: agent-protocol change. Pairs a bot-agent PR and a bot-control-plane PR. Status: approved by Joe on 2026-12-14 ("Approve both"); the agent half is built in bot-agent PR 48.

## Problem

`internal/agent/tasks/images.go` refuses an `image_deploy` or `image_rollback` with the same bare `policy_denied` for six different causes:

| Check (images.go) | Cause |
|---|---|
| `policyAndProject`: `images` is off | images are not enabled on the host |
| `policyAndProject`: project not in `projects` | the project is not on the host's allowlist |
| `imagePattern`: no `images` pattern matches the image | the image is not allowed |
| `imagePattern`: the pinned digest does not match | the pinned digest is not allowed |
| `sharedNetworks`: a network is not defined or not open to the project | a shared network is not open to the project |
| `HostNetworkAllowed` | host networking is not allowed for the project |

The API turns every one into "the host refused this under its policy (runner.toml)" (`api/internal/agentws/live.go`), and readiness reports a remembered `policy_denied` as "this host does not allow image <pattern>" with an image snippet fix (`api/internal/api/readiness.go`), whatever the cause. The person or agent is sent to change the wrong setting.

## Change

### Agent (bot-agent)

1. `task_reject` with `error_code` `policy_denied` gains an optional `cause`, one of the fixed values `images_off`, `project`, `image`, `digest`, `shared_network`, `host_network`. It is never a value from the task or the policy (no image name, network or project), like the v1.23 `field` of `bad_spec`.
2. The six checks above return their cause. Every other `policy_denied` (programs, catalog runs, the helper's own refusals) sends no `cause`.
3. `AgentVersion` moves with the release as usual. The protocol copy in `docs/contracts/agent-protocol-v1.md` gets a v1.33 section at release.

### API (bot-control-plane)

1. `agentws` reads `cause` only when it is one of the six values (else ignores it) and keeps it on `CallError` (`Cause`).
2. The deploy and rollback refusal message names the cause, with the step to fix it:
   - `images_off`: "the host's runner.toml does not enable images; an org admin turns them on on the host's Policy tab"
   - `project`: "the host's allowlist does not include this project; an org admin adds it on the host's Policy tab"
   - `image`: "the host does not allow image <pattern>; an org admin allows it on the host's Policy tab" (today's text)
   - `digest`: "the host allows this image only at other digests"
   - `shared_network`: "a network in the spec is not open to this project on the host"
   - `host_network`: "host networking is not allowed for this project on the host"
   No cause (an older agent): today's text.
3. The refusal's audit detail stores `cause`. Readiness uses it: the `host_policy` row says the matching sentence and gives the image snippet fix only for `image` (and for no cause, as today); `project` gives the existing allowlist fix from api-v1 v1.72.
4. No api-v1 version: the row and refusal shapes stay; only message text changes, and a CHANGELOG bullet says so.

## Compatibility

- Old agent, new API: no `cause`; the API answers as today.
- New agent, old API: the API decodes frames without refusing unknown fields (only `hello.programs` is strict, `session.go`), so an old API ignores `cause` and answers as today. No release order is needed; the API PR adds a test that a `task_reject` with `cause` still decodes.

## Tests

- Agent: one table test, each of the six policies refuses with its `cause`; a program refusal and a helper refusal carry none.
- API: each cause gives its message; an unknown cause is ignored; readiness row and fix per cause; no cause keeps today's text.

## Rollback

Revert either PR on its own: the other side treats a missing `cause` as today.

## Recommendation

Approve. It is additive and optional on the wire, follows the v1.23 `field` pattern, and fixes advice that today can point at the wrong setting. The number agent-protocol v1.33 is the next free one (checked against open and merged PRs in both repos on 2026-12-14).
