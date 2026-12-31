# Spec: the edge's log keeps the fault, not the visitor (agent-protocol v1.42)

**Status:** Rev 2, approved by Joe on 2026-12-31 ("Approve, no page address"). Implemented in the same pull request. Agent-protocol v1.42.
**Item:** Defect Drainer DEF-20261230-web-server-on-hosts-keep-visitors-addres-30kv (requirement, P2).
**Tier:** 3 (root helper). bot-agent only: no change to bot-control-plane, api-v1, a migration, `runner.toml` or the installer.
**Needed by:** live on apps-syd1 before 1 February 2027.

## Goal

The edge (Caddy, container `deploybot-edge`) writes no request log. It writes a line when a request fails. From this version that line says what failed and leaves out who asked, so nobody's privacy promise depends on how long the log is kept.

| Stays in the line | Left out |
|---|---|
| time, level | visitor's IP address and port |
| app: hostname, and the local port in the reason | every request header |
| method | the page address: path and query |
| status, duration, error ID | |
| reason, such as `dial tcp 127.0.0.1:3000: connect: connection refused` | |

A reason that names the far end of a visitor's connection says `visitor` in its place.

The path is left out because an app decides what its paths hold, and Deploybot can't tell a harmless one from a private one. The app, the time and the reason are enough to find an app that is down. For a fault on one page, look in the app's own log at that time.

## Change

The helper adds two fixed parts to the config it gets from the server, just before Caddy sees it. Both are constants in the binary. Nothing from the server, the agent or `runner.toml` goes into them, and none of those can turn them off.

1. **`logging`**, on Caddy's default log:
   - a `filter` encoder around `json` deletes `remote`, `remote_addr`, `remote_ip`, `remote_port`, `user_agent`, `request>remote_ip`, `request>remote_port`, `request>client_ip`, `request>headers`, `uri` and `request>uri`;
   - in `error` and `msg` it replaces `(:(?:80|443)->)\S+` with `${1}visitor:`;
   - the logger `http.stdlib` is left out. At the default level it only writes crash traces of Caddy itself, as free text.
2. **`errors`**, on each server: for a status of 500 to 599, one route with the handler `error`. Caddy can't filter a line's own message. With this route the message is a fixed text, and the reason moves into the field `first_error.msg`, where part 1 applies. The visitor's answer doesn't change.

A line then reads (shortened):

```json
{"level":"error","ts":1798674658.2,"logger":"http.log.error","msg":"error handling handler error",
 "request":{"proto":"HTTP/1.1","method":"GET","host":"app.example.com"},
 "duration":0.0004,
 "first_error":{"msg":"dial tcp 127.0.0.1:3000: connect: connection refused","status":502,"err_id":"z4uikzxn5"}}
```

The fixed `msg` is Caddy's wording. The cause is in `first_error`.

### How the helper adds them

- The request is checked first, exactly as today: hash, compact form and the v1.15 allowlist. The allowlist does not grow, so a config that brings its own `logging` or `errors` is still refused.
- The parts go in as fixed bytes: `logging` after the opening brace, `errors` before each `"listen":[":443"]`. If that text does not occur exactly once per server, the helper refuses with `bad_spec`.
- `config.json` holds the result, so Caddy starts with the same config after a reboot.
- Taking the same fixed bytes out gives back what the server sent. `config_hash` in the apply result, in `edge_status` and on the container label stays the hash of the server's config, as now. The size limit still applies to the server's config.

### Existing containers

A container made by this version carries the label `dev.deploybot.edge_log=1`. When `edge.apply` finds a running edge without that label, or a `config.json` without the two parts, it makes the container new instead of loading the config into it. Docker deletes a container's log with the container, so lines written before go too. The certificate volume stays.

This uses the path an image change already takes, including the way back: if the new container doesn't start, the previous one is made again from its own image with its own config and without the label, and the next apply tries again.

## How servers that already run get it

1. bot-agent release, signed with Joe's approval as usual.
2. `upgrade_agent` on each host with the edge on: apps-syd1, ops-vm-aue, ip-10-0-30-14 and deploybot-suse (read 2026-12-30). The others get it with their next upgrade.
3. The upgraded agent reconnects, and the server sends the full edge config on every connect, as it does today. The helper then makes the container new. Nobody has to do anything on the host, and no server release is needed.

**Short pause, once per host.** All sites on the host refuse new connections while the container is replaced: a few seconds, and up to 30 when a long request is still running, because Docker waits that long for Caddy to finish. Open WebSockets close and have to reconnect. Upgrade apps-syd1 first, before its first visitors if the release is ready by then, otherwise soon after: the upgrade removes the lines written until then.

**Check on the host's side:** the edge shows `applied` after the upgrade. Then a request to a test hostname whose app is stopped, and a look at the new line through a host session or by the host's root.

## Contract, before and after

| Place | Before | After |
|---|---|---|
| Frames, tasks, hello, results, error codes | | no change |
| Config allowlist (v1.15 item 7) | | no change |
| What Caddy runs (v1.15 items 3 and 9) | the server's config | the server's config plus the two fixed parts |
| `config_hash` | hash of the server's config | the same |
| Edge container labels | | also `dev.deploybot.edge_log=1` |

| Agent | Server | Result |
|---|---|---|
| old | any | as today |
| new | any | new log lines; no release order |

**Rollback:** an older agent finds a `config.json` with a different hash and loads the server's config as it is. It works, with the log lines of before. The next upgrade makes the container new again.

## Root helper checklist

1. New input: none.
2. Nothing from a request reaches the two parts, a command line or a path.
3. Files: `config.json` as today, same directory, mode and atomic rename.
4. Containers: only `deploybot-edge`, after the same ownership check.
5. Not an option in `runner.toml`: there is no reason to want the visitor's data back, and a switch would make the promise depend on it.
6. No secret is involved. The helper logs nothing new.
7. A failure restores the previous container; a stop halfway is repaired by the next apply, because the label is missing or the hash differs.

## Tried on Caddy 2.11.9

Built from the same version's source, with a config of the server's shape, on 2026-12-30: app down, app closing early, broken answer, upload and download cut off by the visitor (HTTP/1.1), bad chunk, a certificate-check address on port 80, HTTP/2 and HTTP/3, and loading the new config into a running Caddy. No line had the test visitor's address, header values, path or query. The 502 answer was the same as before over HTTP/2. A request the visitor gave up on still writes no line. Stopping took 4 ms with an open WebSocket and as long as the request ran (12 s in the test) with a request in progress. Not tried: the container itself, since this environment has no Docker.

## Done when

- Unit tests: parts added and taken out give the same bytes; hash in result, status and label is the server's; a config with its own `logging` or `errors` is refused; an unexpected `listen` text is refused.
- Helper tests: a running edge without the label is made new once; the next apply with the same config is `unchanged`; a raw `config.json` under a labelled container is made new; a failed start brings the previous container back; a new config on a labelled container is loaded, not restarted.
- A test runs the pinned Caddy version with the real parts and repeats the cases above, HTTP/1.1, 2 and 3. It fails when a Caddy update changes these lines. It is a required step before the image pin moves (`scripts/edgelog`).
- `docs/design.md` and the v1.42 text in `docs/contracts/agent-protocol-v1.md` are updated, and the release's notes tell what changes; the gates the path map selects pass, the race and cross builds included.
- After the upgrade, apps-syd1's new line is read once and has none of the left-out fields.

## Not included

- Caddy set up by hand, outside the edge, such as in front of Deploybot's own API: its log settings are its own.
- The apps' own logs, and logs of a service in front of the host, such as Cloudflare.
- A time limit for container logs.

## Alternatives

- **The server sends the parts.** Needs a wider allowlist in the helper, a new hello flag, changes in both repos and two releases. The result would also depend on the server's version.
- **Only part 1.** Smaller, but it can't reach the text of a line's own message, so the reason would not be covered in every case.
- **Limit the log by time.** Docker's log files are limited by size only, and a file in Caddy is turned over only when something is written, so a quiet host keeps old lines.
- **Switch the error lines off.** Then nobody can see why a site failed.
