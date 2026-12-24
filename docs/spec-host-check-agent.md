# Spec: host check, the agent and helper side (agent-protocol v1.37 and v1.38)

Rev 4, 2026-12-24 (section 2: which images are named as final, freed bytes, images with several names, after the measurement in 2a; approved by Joe on 2026-12-24, "Warn whenever Docker isn't sure", decision card. Rev 3, section 1: how a published container port is recognised, after the measurement in 1a; approved by Joe on 2026-12-24, "Approve the correction", decision card). DD owbr (`DEF-20261224-host-check-report-what-looks-unused-or-o-owbr`). Tier 3: the agent protocol, the root helper and `runner.toml`. **Status: approved by Joe on 2026-12-24 ("Approve as written", decision card), with the recommendations of the console spec, section 8.** Each step is built in its own pull requests.

Pairs with bot-control-plane `docs/spec-host-check.md`, which holds the goal, the console, the API and the decisions. That spec's step 1 needs nothing from the agent. This spec is its step 2 (v1.37) and step 3 (v1.38), each its own pull request and agent release.

## 1. Step 2: listener activity (agent-protocol v1.37)

Agent only. No helper change, no `runner.toml` change, no installer change.

### What the agent does

At each discovery pass (once a minute), after it has read the listening sockets from `/proc/net/tcp` and `/proc/net/tcp6` (readable by every user), the agent reads the same two tables once more for established connections (state `01`) and, for each one whose local port is a listener it reports, classifies the remote address:

| Class | Remote address |
|---|---|
| `local` | loopback, or the same address as the connection's own local end (the host calling itself) |
| `private` | 10/8, 172.16/12, 192.168/16, 100.64/10, 169.254/16, fc00::/7, fe80::/10 |
| `public` | everything else |

An IPv4-mapped IPv6 address is classified as its IPv4 address. A line the parser cannot read is skipped, as for listeners.

### What it sends

The `services` frame gains one optional field, sent on every pass by an agent that has this step:

```json
"listener_activity": [{"port": 5432, "listens_on": "all", "measured": true, "local": true, "private": false, "public": false},
                      {"port": 8080, "listens_on": "all", "measured": false, "reason": "container_network"}]
```

- One element per listening port the frame reports, at most 500, ordered by port. `listens_on` is `loopback` when every listener on that port is on `127.0.0.1`, else `all` (discovery reads only `0.0.0.0`, `127.0.0.1` and `::`, unchanged).
- The three booleans say whether at least one established connection of that class was in the table at this pass. They are left out when `measured` is false.
- **A published container port is not measured.** Its traffic is forwarded by the kernel and never reaches the host's listener (measured, section 1a). The agent finds such ports in this order:
  1. With the helper's `container_list` (images or edge on), every published host port in it is reported `measured: false`, `reason: "container_network"`. This holds with Docker's userland proxy on or off. A list that failed or was cut short counts as no list for the rules below, and the ports it does hold are still not measured.
  2. Without that list, the agent finds every process named `docker-proxy` and reads its command line (`/proc/<pid>/cmdline`, readable by every user) for `-host-port <n>`.
  3. Without that list, when a `docker-proxy` command line cannot be read or parsed, or when a process named `dockerd` runs and there is no `docker-proxy` at all (the proxy may be off), every root-owned listener that has no mapped process is reported as not measured with the same reason. The same holds when the agent cannot see other users' processes at all (`/proc` mounted with `hidepid`). So a doubt never becomes a "none seen"; the cost is that on such a host a real root program, such as sshd, reads "not measured" too.
- Nothing else leaves the host: no remote address, no remote port, no count, no byte figure. A test on the encoded frame holds this.
- `hello.programs` gains `listener_activity: true`, always sent. Servers from v0.2.55 ignore a flag they do not know (v1.31) and an older server ignores the unknown frame field, so there is no release order.

### Limits, which the console spec repeats to the person

- Only sockets in the host's network namespace. Traffic to a container on a Docker network is not in these tables: the agent marks published ports as above, and the server marks containers that are not on the host network as not measured. Section 1a has the measurement.
- The server counts looks per port: each frame says which ports were measured listeners at that pass.
- A look once a minute sees only connections open at that moment. A program that serves a few short calls a day will usually show none.
- TCP only. No UDP, no Unix sockets.

### Cost

Two more reads of files the agent already reads each minute, parsed in one pass with a map from local port to listener. On a host with 50,000 open connections the tables are a few megabytes; the parser reads them as a stream and keeps three booleans per port.

## 1a. Measured before the build (2026-12-24)

Docker Engine 29.10.2 with iptables, on a cloud machine, not on a real host. One container with a published port, one on the host network and one plain program; a second network namespace as "another machine". The table says whether `/proc/net/tcp` of the host held an established connection on the listening port while a client was connected.

| Client | Published port, userland proxy on | Published port, userland proxy off | Host-network container | Program on the host |
|---|---|---|---|---|
| the host, by 127.0.0.1 | yes | **no** | yes | yes |
| the host, by its own address | no | no | yes | yes |
| another machine | **no** | **no** | yes | yes |
| another container, by the host's address | yes | no | yes | yes |
| Who holds the listener | `docker-proxy`, root | **`dockerd`, root** | the program | the program |

So a published port cannot be measured in the host's table, as the spec said. Rev 2 also said that with the proxy off the host has no listener for the port. That is wrong for this version: `dockerd` itself holds one, and no connection ever shows on it, so an agent that looks only for `docker-proxy` would report "none seen" for a port that serves the internet. Rule 1 and the `dockerd` part of rule 3 above close that.

## 2. Step 3: unused images (agent-protocol v1.38)

The helper gains two verbs and `runner.toml` one switch. Containers get no new verb: a leftover previous copy is removed by `container_remove` as extended by `docs/spec-remove-previous-container.md` (v1.35).

### `runner.toml`

```toml
# Image cleanup (agent 0.2.26 and later; an older agent rejects this key and
# turns programs and images off, so upgrade the agent first). Lets the host's
# org owners and admins delete, from the console's Check tab, images that no
# container uses. Docker refuses an image a container still points at.
# image_cleanup = true
```

Off when left out. Needs `images` on. The installer never writes it. The console's Policy tab cannot change it (it joins `run_as`, `dirs`, `agent_upgrade` and the other keys that stay root's). `hello.programs` gains `image_cleanup` (true only when the key is true and images are on; always sent, so `false` means the switch is off and no key means an older agent).

### Task `unused_image_list` (helper verb of the same name)

Read-only, so it runs during an agent upgrade, like `docker_df`. Spec exactly `{}`. Gate: `images` or `edge` on, as for `docker_df`; else `docker_usage_disabled`. The helper asks the Engine for all images and all containers and answers the images that no container, running or stopped, was created from:

```json
{"images": [{"id": "sha256:…64 hex…", "refs": ["nginx:alpine"], "size": 63006419, "created": "…", "pullable": true}], "more": false}
```

At most 200, largest first; `more` is true when there were more. `refs` holds at most 5 names of at most 200 characters; an image with no name has an empty list. `size` and `created` are null when the Engine does not know them. `pullable` is true only when the Engine shows that the image came from a registry, and any doubt is false (section 2a):

- **Older image store:** the image has a registry digest. An image that was built or loaded on the host has none.
- **Containerd image store**, recognised by a digest equal to the image's id: every image has a digest there, so it proves nothing. The image is `pullable` only when the daemon itself recorded a pull (`Identity.Pull` of `GET /images/<id>/json`, read in the daemon's own API version). A daemon without that record gives `false`.

The digest itself is not returned. Labels, layers, digests of other kinds and paths are never decoded.

### Task `unused_image_remove` (helper verb of the same name)

A mutating verb: it holds the lock a deploy holds while it creates its container, for each image, and is refused during an agent upgrade.

- Request: `{"ids": ["sha256:<64 hex>", …]}`, 1 to 50 ids, no other key. Any other shape, a duplicate id or an id that does not match `^sha256:[a-f0-9]{64}$` is `bad_spec` and nothing is removed.
- Gate, re-read from `runner.toml` per call: `image_cleanup` true and `images` on; else `policy_denied` with the cause `image_cleanup_off` (v1.33).
- For each id, in order: the helper lists the containers created from that image id; if there is any, the result is `in_use` and no delete is sent. Otherwise it sends the Engine `DELETE /images/<id>` with `force=false`. If the Engine refuses because a container appeared in between, the result is `in_use`; any other refusal by the Engine (such as an image with two or more names, in one repository or several, which needs force) is `refused`; not found is `missing`; any other error is `failed`. A removed image answers `removed`. The Engine does not report the bytes a delete freed, so neither does the answer. Images not reached within 40 s answer `failed` and are left alone.
- Answer: `{"results": [{"id": "…", "result": "removed|in_use|refused|missing|failed"}]}`. The Engine's text goes no further than the helper journal.
- The helper logs one line per call: the count asked and the count removed. No image name is treated as a secret, and none is needed in the log.

### Helper checklist (skill `bot-agent-root-helper`)

1. **New input.** `unused_image_remove`: a list of image ids, chosen by the server and passed by the agent; both are untrusted. `unused_image_list`: none. `runner.toml`: one boolean, root's.
2. **Validation.** Each id is matched against `^sha256:[a-f0-9]{64}$` before use and is the only request text that reaches the Engine, as one path segment of an HTTP request on the Docker socket. It cannot carry a slash, an option or a name, so it cannot address a tag, a container or another endpoint. Nothing reaches a command line, a unit file or a file path.
3. **Paths.** None read or written.
4. **What can it reach.** Any image on the host that no container was created from, including images Deploybot did not pull (the helper cannot know who pulled an image). It cannot remove an image behind a running or stopped container, so it cannot break a running service or take away a kept previous copy. It cannot touch containers, volumes, networks or build cache. What a compromised server gains with the switch on: it can make the host pull images again, and an image that exists nowhere else (built on the host, or gone from its registry) is lost. That is why the switch is off by default and its comment says so, and why the list marks the images that are not `pullable` so the person's confirmation names them.
5. **Default off.** Yes: `image_cleanup` is opt-in, and the installer never turns it on.
6. **Secrets.** None involved. Image names are returned to org owners and admins only, as `docker_usage` already does.
7. **Failure.** Each image is its own step. A call that stops half way leaves some images removed and the rest untouched; a retry with the same ids answers `missing` for the removed ones.
8. **Protocol.** v1.37 and v1.38, the next free numbers after v1.35 (bot-agent PR 70) and v1.36 (PR 71) on 2026-12-24.

## 2a. Measured before the build (2026-12-24)

Docker Engine 29.10.2 (API 1.57) on a cloud machine, not on a real host, once with each image store.

| | Older store (`overlay2`) | Containerd store (`overlayfs`) |
|---|---|---|
| A pulled image | registry digest, not equal to its id | digest equal to its id; `Identity.Pull` at API 1.57, nothing at 1.47 |
| An image built or loaded on the host | no digest | **a digest too**, equal to its id; no `Identity.Pull` |
| `ImageID` in the container list | the image's id | the image's id |
| Delete by id: a stopped container uses it | 409, also after its name moved to another image | the same |
| Delete by id: two names, one repository or two | 409 | 409 |
| Delete by id: a second time | 404 | 404 |
| What a delete answers | what was untagged and deleted, no sizes | the same |

Rev 3 took any registry digest as proof. In the containerd store that would have shown an image built on the host as one that can be pulled again, so the confirmation would not have named it as final. The finished helper was then run against both stores with the images above and gave the results this section describes.

## 3. Decision

The decisions are in the console spec (section 8). One is the helper's: **D6, what step 3 may delete.** Recommended: images no container uses, and nothing else new. Removing a container Deploybot did not create would let the server name any container on the host, which the ownership check exists to prevent.

## 4. Contract diff

| Interface | Before | After |
|---|---|---|
| `services` frame (v1.37) | `services` | also `listener_activity` |
| `hello.programs` | no flags for this | `listener_activity` (v1.37), `image_cleanup` (v1.38) |
| Task kinds and helper verbs (v1.38) | no task lists or deletes an image; the task `image_remove` (removes an entry's container) is unchanged | `unused_image_list`, `unused_image_remove`, both new names |
| `runner.toml` (v1.38) | no key | `image_cleanup`, default off |

All additive. Rollback: an older agent stops sending the field and rejects the two task kinds as unknown; remove `image_cleanup` from `runner.toml` before downgrading an agent past v1.38, as for every key an older agent does not know.

## 5. Acceptance and tests

Step 2:
1. A connection from `127.0.0.1` to a listener sets `local` for that port and nothing else; one from `10.0.0.5` sets `private`; one from `8.8.8.8` sets `public`; an IPv4-mapped one is classified as IPv4.
2. A connection whose local port is not a reported listener is ignored. A malformed line is skipped. A port published in `container_list` is reported `measured: false` with no `docker-proxy` running. Without the list, a port named by a `docker-proxy` command line is, and with an unreadable `docker-proxy`, or `dockerd` and no `docker-proxy`, every unmapped root listener is.
3. The encoded frame contains no remote address or port (asserted on fixtures that hold some).
4. A table with 50,000 connections is parsed within the discovery pass's time budget (a benchmark, not a gate).

Step 3:
5. `image_cleanup` absent or false: `unused_image_remove` answers `policy_denied` with the cause, and the Engine receives no request.
6. An id with an upper-case letter, a tag, a slash, 63 or 65 hex digits, a duplicate, 0 or 51 ids, or an extra key: `bad_spec`, no Engine request.
7. An image a stopped container was created from: `in_use`, no delete request.
8. An unused image: one `DELETE` with `force=false`, result `removed`. The Engine's several-names refusal answers `refused`.
9. `unused_image_list` leaves out every image behind a container and caps at 200 with `more`. `pullable` is false for an image with no registry digest, and for one in the containerd store without the daemon's pull record.
10. `unused_image_remove` is refused during an agent upgrade; `unused_image_list` is not.

Gates: `gofmt`, `go build ./...`, `go vet ./...`, `go test -count=1 ./...` as a non-root user, `go test -race` on the changed packages and `./internal/agent/run/...`, and for step 3 the linux amd64 and arm64 builds of `./cmd/...`. Each pull request adds its contract section to `docs/contracts/agent-protocol-v1.md` and the design note to `docs/design.md`; step 3 also updates `packaging/runner.toml.example` and `docs/install.md`.
