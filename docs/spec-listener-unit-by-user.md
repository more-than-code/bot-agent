# Spec: name another user's listener by its systemd unit

DD vtvm (`DEF-20261224-host-services-tab-name-found-programs-po-vtvm`). Joe asked on 2026-12-24 by voice why Postgres on `us1-portkey-io` shows no name and no status on the host page, and why Caddy shows three times. Approved by Joe on 2026-12-24 ("Approve as written", decision card).

**Rev 2 (2026-12-24, DD hoju, found in the review of the first code PR):** step 2 of the rule also leaves out a unit that runs processes of more than one user, and says how a container is told from a host unit. Decided in the project under Joe's self-direction rule, not approved by Joe himself.

Tier 3: it changes what the agent reports (agent-protocol v1.36, a rule for filling `Discovered`; no new field, no new frame). No helper change, no `runner.toml` change, no installer change, no server change. Pairs with the console spec bot-control-plane `docs/spec-host-programs-on-processes.md`, which moves such programs to the Processes tab.

## 1. Goal

A daemon that runs under its own user in a systemd unit, such as Postgres or Caddy, is reported once, as that unit, with its process name and all its ports, and not as one `port-<n>` row per port.

## 2. What happens today, and why

Discovery (`internal/agent/discover/discover.go`) reads the listening sockets from `/proc/net/tcp{,6}` and finds the process that holds each one by reading every `/proc/<pid>/fd` (`mapInodes`). The agent runs as the user `bot-agent` with an empty capability set (`packaging/bot-agent.service`), and Linux lets a process read `/proc/<pid>/fd` only for its own user's processes. So a listener of any other user is never matched to a process. It is reported as an unmapped listener: `name` `port-<n>`, `kind` `process`, `user` from the socket's uid (v1.1), and `pid`, `process_name` and `systemd_unit` null. The agent logs the count (`unmapped listeners: N`).

On `us1-portkey-io` (Joe's screenshot, 2026-12-24) that is `port 5432 · postgres`, and Caddy three times: `port 80 · caddy`, `port 443 · caddy`, `port 2019 · caddy`, one row per port because unmapped listeners are grouped by port. The Processes tab shows their processes with no service, and keeps them only while they are among the top 20 by CPU or memory. The same holds for every daemon another user runs (Redis, MySQL, sshd, nginx).

Only Deploybot's own programs and containers escape this, because the root helper reads their sockets (`sockets` by cgroup, v1.2; `container_list`, v1.3).

## 3. The rule (agent-protocol v1.36)

For each unmapped listener whose socket uid is known, after the existing mapping:

1. Take every process whose uid is that uid (the `Uid` of `/proc/<pid>/status`, which the process list already reads and every user may read).
2. Read each one's cgroup (`/proc/<pid>/cgroup`, readable by every user) and keep the ones in a system-scope `.service` unit (`ParseCgroup`, scope `system`). Processes in a login session, a user unit or a container scope are left out: a unit counts only when nothing but slices is above it in the cgroup path, so systemd inside a container (`docker-<id>.scope/…`, `/lxc.payload.<name>/…`, `systemd-nspawn@<name>.service/payload/…`) does not. A unit that also runs processes of another uid is left out too: a user's cron job stays in `cron.service` next to root's daemon, and `cron.service` is not that user's unit.
3. If those processes are all in one unit, the listener belongs to that unit. It joins that unit's row exactly as a mapped listener does: `kind` `systemd`, `systemd_unit`, `systemd_scope` `system`, `name` from the unit name (`postgresql@18-main.service` gives `postgresql-18-main`), `pid` the lowest pid kept in step 2, `process_name` that process's name, `user` unchanged. Several listeners of the same user become one row with several ports.
4. Otherwise (no such process, or more than one unit) the listener stays `port-<n>` as today.

The rule never applies to uid 0: root runs many units, so step 3 could not hold anyway, and the explicit exception keeps a host with very few units from guessing.

`Result.Unmapped` counts only the listeners still unmapped after the rule. `ServiceFor` then links that unit's processes to the row, so the Processes tab shows their service, and `collect.Select` keeps every one of them in the sample.

What it covers: a daemon with its own user and one unit (Postgres, Redis, MySQL, MongoDB, RabbitMQ, Grafana, Prometheus). What it does not: root's listeners (sshd, nginx's master), a user that runs two units (two Postgres clusters stay `port-5432` and `port-5433`), and containers in the host network (on `us1-portkey-io` the api and mcp containers both run as uid 65532, so `port-8190` and `port-8191` stay; DD 9jq4).

It is a deduction, not a read of the socket's owner. A second unit that runs only as that user still counts, so while a systemd timer's one-shot service runs as `postgres`, its listener is `port-5432` until the job ends. The deduction is wrong only when a user's one unit exists and that same user also listens from outside any unit (a hand-started second server in a shell): that port is then shown on the unit's row. The row's `user` and ports stay true.

## 4. Alternative not chosen: ask the root helper

The helper can read every process's `fd` directory, so a new helper verb could name every listener exactly, root's too. It is not proposed: it adds a root code path and, by the helper rules, a new `runner.toml` switch that is off until each host's owner turns it on, for names the rule above already gives for the common case. It stays open as a later step if Joe wants sshd and nginx named too (decision D1 in the console spec), and DD 9jq4 needs the helper for host-network containers in any case.

## 5. Contracts

- agent-protocol v1.36: the section above, added to `docs/contracts/agent-protocol-v1.md` in the code PR. The `Discovered` shape and every frame are unchanged, and no hello flag is added. Any server accepts the report.
- Effect on the server, with no server change: on the first report after the upgrade the row `port-5432` is no longer reported and gets `gone_at`; a new row `postgresql-18-main` appears. A display name or health check someone set on the old `port-<n>` row stays on that old row and is not carried over.
- No rollback step: an older agent reports `port-<n>` again and the rows swap back.

## 6. Security

No new privilege: the agent reads only files every local user can read, and sends fields it already sends for its own user's listeners (unit name, pid, process name). No new input from the server or the helper reaches the agent. Unit names pass `Sanitize` as today.

## 7. Acceptance criteria and tests

Unit tests in `internal/agent/discover` on a fake `/proc`:

1. A listener of uid 113 with three uid-113 processes in `system.slice/postgresql@18-main.service`, none with a readable `fd`: one row `postgresql-18-main`, `kind` `systemd`, unit and scope set, the lowest pid, `process_name` `postgres`, `user` `postgres`, port 5432; `Unmapped` 0.
2. Two listeners of that user: one row with both ports.
3. The user's processes are in two system units: both listeners stay `port-<n>`; `Unmapped` 2.
4. The user has a unit process and a process in a session scope: the unit still gets the listener.
5. The user's only processes are in a user unit or a container scope: stays `port-<n>`.
6. A uid 0 listener stays `port-<n>` even when every root process is in one unit.
7. A listener with no parsable uid stays `port-<n>`.
8. A listener the agent can map by `fd` is unchanged by the rule, and a unit already mapped that way gains the user's unmapped ports instead of a second row.
9. `ServiceFor` returns the row's name for a process in that unit.
10. A cron job of that user runs in `cron.service` with root's daemon: the unit keeps the listener.
11. A user with a cron job and a hand-started server in a session: the server stays `port-<n>`, and root's cron daemon is linked to no row.
12. systemd inside a container with no `.scope` in the path (Docker with the cgroupfs driver, LXC, nspawn): stays `port-<n>`.

Gates: the checks the path map selects (`go`, `race`), run as a non-root user.

## 8. Rollout

One agent release; hosts take it through `upgrade_agent`. No order with the server release.
