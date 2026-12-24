# Spec: removing a container also removes its previous copy (agent-protocol v1.35, api-v1 v1.86)

Rev 1, 2026-12-24. DD 3zvq (DEF-20261224-removing-a-container-leaves-its-previous-3zvq). Tier 3: the root helper, the agent protocol and api-v1. One bot-agent PR and one bot-control-plane PR. No migration, no `runner.toml` change. **Status: approved by Joe on 2026-12-24 (decision card, "Approve as written").**

## 1. Problem

A service deploy keeps the version it replaced as a stopped container, `<project>-<entry>-prev`, for a quick rollback. Removing the entry leaves that copy behind, and nothing in Deploybot can remove it.

Seen on 2026-12-24 on us1-portkey-io: the entry `console` was deleted on 2026-12-05, then `remove_entry` removed `deploybot-console`. The host now lists `deploybot-console-prev` as "Not deployed by Deploybot", and a second `remove_entry` answers `not_found`.

Two causes, and both need a change:

1. The helper's `container_remove` (`internal/runner/imageverb.go`, `doRemove`) loads the current container and `-prev`, and removes only the current one.
2. The API's leftover check (bot-control-plane `api/internal/api/catalog_remove_containers.go`, `leftoverHost`) looks only for a container named `<project>-<entry>`.

All three ways to remove use the same verb, so all three leave the copy: remove on a live entry (console and MCP `remove_entry`), delete with `remove_containers`, and remove of a deleted entry's leftover. On a live entry, discovery then reports the `-prev` container as the entry's service (`internal/agent/discover/containers.go`), so a removed service still shows on the host.

## 2. Goal

After a remove succeeds, the host has no container of that entry. A `-prev` container that an earlier remove left behind can be removed the same way.

## 3. Changes

### bot-agent (agent-protocol v1.35)

1. `container_remove` removes the entry's `-prev` container and its file slot, then the current container and its file slot. Either one may be missing; with neither, the answer is `missing`, as today. The request and the answer keep their shape.
2. `-prev` goes first. If that step fails, the current container has not been touched and the verb returns the error. If the second step fails, a retry finishes the work.
3. Both names are checked before anything is removed, as today: a container on either name without this host's four Deploybot labels for this project and entry is `conflict`, and nothing is touched. Both file slots pass the existing preflight first.
4. `hello.programs` gains `remove_prev: true`, always sent. Servers from v0.2.55 ignore flags they do not know (v1.31), so there is no release order.

Named volumes are kept, as today.

A job deploy also calls `container_remove` before it creates the new container. A job never makes a `-prev`, so this only matters for an entry that used to be a service: its stale copy goes at the first job deploy that replaces a container.

### bot-control-plane (api-v1 v1.86)

5. `POST /v1/projects/{id}/hosts/{host_id}/services/{entry}/remove` also accepts a host that reports only `<project slug>-<entry>-prev`. The plan says "will stop and remove the previous copy of deleted entry …".
6. When only the previous copy is there and the host's agent does not send `remove_prev`, the answer is `409 unsupported_agent`, "this host's agent cannot remove a previous copy; upgrade bot-agent". Without this check an older agent would answer success and remove nothing. It is checked for the plan and again at confirm.
7. The plans for remove and for delete with `remove_containers` say that the previous copy goes too, on hosts whose agent sends `remove_prev`. On older agents these routes work as today.
8. `remove_prev` is not shown on a Host answer, like `image_healthcheck_policy` (v1.63).
9. MCP: no new tool or argument. The `remove_entry` description says that the previous copy goes too, and that a container listed as `<project>-<entry>-prev` is removed by passing the entry's name.
10. Console: the "Remove container" confirmation says the previous copy is removed too, in the three languages. `CHANGELOG.md` gets one bullet.

## 4. Decision

**D1. Should removing a live entry's container also remove its previous copy?** Recommended: yes.

- "Remove" takes the entry off that host. Leaving the copy keeps a container the person asked to be rid of, uses one of the host's `max_containers` places, and makes the service still show.
- What is lost is the quick swap back. `rollback_entry` to an earlier version still works after a remove: the agent finds no kept copy and pulls that version by digest from the registry (`internal/agent/run/image.go`, `rollbackKept` then `deployImage`). It fails only if the registry no longer has that version.
- Stop, restart, deploy and rollback do not change, and still keep the copy.

The alternative is to remove the copy only for a deleted entry. The helper does not know whether an entry still exists, so the request would need a new field, and live entries would keep the problem.

## 5. Contract diff

| Interface | Before | After |
|---|---|---|
| Helper `container_remove` | removes `<project>-<entry>` and its slot | also removes `<project>-<entry>-prev` and its slot |
| `hello.programs` | no flag | `remove_prev: true` |
| Leftover remove route | matches `<slug>-<entry>` | also matches `<slug>-<entry>-prev`; new refusal `unsupported_agent` |
| Task `image_remove` | `{"project","entry"}` | unchanged |

Old agent with new server: as today, plus the clear refusal in item 6. New agent with old server: remove clears both copies; a lone `-prev` still answers `not_found`.

## 6. Root helper checklist

- **New input:** none. The request is still `{"project","entry"}`, validated as today, and the project must be in `runner.toml`.
- **Reach:** the helper builds both names itself, and removes only containers that carry this host's labels for that project and entry. It cannot reach a hand-made container or another project's.
- **Paths:** the `-prev` slot uses the existing store functions (`openat`, no symlink following).
- **More power for a compromised server:** little. It could already remove the current container, and a service deploy already removes `-prev`.
- **Failure and retry:** items 2 and 3.

## 7. Tests

- Helper: both present; only `-prev`; only current; neither; `-prev` running; a foreign container on the `-prev` name is `conflict` with nothing removed; the `-prev` step fails and the current container still runs; the current step fails and a retry succeeds; both file slots gone; a bad `-prev` slot refuses before any removal.
- Agent: the hello flag; a job deploy over an old service's copy; after a remove, discovery reports no service for the entry.
- API, with the test database: leftover route with only `-prev` (plan, confirm, console session); `unsupported_agent` without the flag, and again at confirm; another project's `-prev` stays `not_found`; an existing entry stays `conflict`; plan texts with and without the flag; the flag is not on a Host answer.
- MCP and console: description, plan text and confirmation text.

Gates: the ones the path map selects in each repo, as a non-root user.

## 8. Release and rollback

A server release and a bot-agent release, in either order, then `upgrade_agent` on the hosts. After that, `remove_entry` for `console` on us1-portkey-io clears `deploybot-console-prev`, on Joe's yes to its plan.

Rollback: revert either PR on its own; nothing stored changes. A container already removed stays removed.

## 9. Not in this spec

- A Remove button in the console for a deleted entry's leftover. The row has no project there, so the console cannot tell which project and entry it belongs to. MCP `remove_entry` does it.
- Removing containers Deploybot did not create.
- A clean-up of leftover copies without someone asking for it.
