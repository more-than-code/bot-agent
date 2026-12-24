# Spec: publish a port on the host's private address (agent-protocol v1.34, api-v1 v1.83)

Rev 1, 2026-12-22. DD yo0o (DEF-20261222-let-an-entry-publish-a-port-on-the-host-yo0o, requirement). Tier 3: `runner.toml`, the root helper, the agent protocol and api-v1. Pairs a bot-agent PR and a bot-control-plane PR. **Status: approved by Joe on 2026-12-22 ("both", to the approval question that listed the recommended choices D2 and D3).** The two-host test (D4) is not approved yet: Joe is asked after the release. No migration.

Background: the research "Private network tool for Deploybot" (2026-12-22, linked from the DD item) recommends that Deploybot stays tool-neutral: it uses whatever private network a host already has (Tailscale, NetBird, Headscale, EasyTier, a cloud VPC) and installs none itself.

## 1. Problem

A container port is published on `127.0.0.1`, or on `0.0.0.0` when `runner.toml` has `allow_public_ports` and the port is `public` (`internal/runner/create.go`, `buildCreate`). Shared networks (v1.13) join containers on one host only. So an API on host A reaches Postgres on host B only if the database port is open on every interface of B, the internet included.

## 2. Goal

An entry can publish a port on the host's private network address, when the host's root allows it. A service on another host of the same private network reaches it at `<private address>:<host port>`. The console and MCP show each host's private address.

Not in this change:

- Installing, configuring or checking a mesh tool. The person does that on the host.
- Names or service discovery. The other entry is given the address as an ordinary env value.
- IPv6.
- Access rules between hosts. The mesh tool's own rules (for example Tailscale ACLs) decide who may connect.

## 3. Design

### 3.1 `runner.toml` (root decides)

One new optional key:

```toml
private_interface = "tailscale0"
```

- Absent or empty: private ports are off. This is the default, and the installer never writes the key.
- The value must match `^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$` (a Linux interface name is at most 15 bytes). `lo`, and names that start with `docker`, `br-` or `veth`, are refused. A bad value makes the policy invalid (`parse`), like every other key.
- It is not console-editable (v1.22 keeps that list to `edge`, `images` and `projects`).
- It is host-wide: any project in `projects` may use it, like `allow_public_ports`. See decision D2.
- `bot-agent policy check` prints `private_interface=<name>` (empty when off).

### 3.2 The private address

The helper and the agent each resolve it with the same function, from the kernel, never from each other:

1. The interface named by the policy exists and is up.
2. It has exactly one IPv4 address inside `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16` or `100.64.0.0/10` (the range Tailscale and NetBird use). Other addresses on the interface are ignored.

Zero or several matches means there is no private address. The range check stops a mistake such as naming an interface with a public address. It does not prove the address is private: on a cloud VM whose internal address is mapped one to one to a public address, a port on it can be reached from the internet unless the cloud firewall closes it. `docs/install.md` says so, and names the mesh tool's interface as the normal choice.

### 3.3 ImageSpec

`ports[]` items gain an optional `private` boolean, default `false`.

| `public` | `private` | Published on |
|---|---|---|
| false | false | `127.0.0.1` (today) |
| true | false | `0.0.0.0`, needs `allow_public_ports` (today) |
| false | true | `127.0.0.1` **and** the private address, needs `private_interface` |
| true | true | refused: `bad_spec`, field `ports` |

A private port keeps its loopback binding because the agent's health probe (`internal/agent/probe`) and the edge's upstreams dial `127.0.0.1` only. Health checks and routes work unchanged.

With `network: "host"`, `private` is accepted and has no effect, like `public` (v1.21).

### 3.4 Helper (`container_deploy`)

1. `precheckDeploy` (before the flock and any Engine call): a spec with a private port on a policy without `private_interface` is `policy_denied`.
2. Before any container is stopped, parked or replaced, the helper resolves the private address (3.2). No address: the new helper-to-agent reason `private_address_unavailable`, and the entry stays as it was. The agent reports outcome `failed` with the fixed line `the host's private interface has no usable address` in front of the log tail, as it does for `shared_networks_need_docker25`.
3. `buildCreate` adds, for each private port, two `PortBindings` for the container port: `{HostIp "127.0.0.1", HostPort}` and `{HostIp <private address>, HostPort}`. A spec without a private port gives the same bytes as today.
4. `container_rollback` creates nothing; the kept container keeps the bindings it was created with.

### 3.5 Agent

1. Pre-check: a private port on a policy without `private_interface` is `task_reject` `policy_denied` with the new v1.33 `cause` value `private_port`.
2. `hello.programs.private_ports: {"interface": "<name>", "address": "<IPv4>"}`. The agent sends it whenever the policy is valid: `interface` is `""` when the key is off, and `address` is `""` when there is no private address. The agent reads the address at connect; a later change shows after the next reconnect (D3).

### 3.6 API (api-v1 v1.83)

1. ImageSpec `ports[].private`: optional boolean. `public` and `private` both true is `400 invalid ports`. The canonical JSON writes `"private":true` only when it is true, so the spec hash of every existing entry is unchanged; reads omit the key when false.
2. `HostPrograms.private_ports: {"interface","address"}`, stored in `hosts.programs` (jsonb, no migration) and returned where `HostPrograms` is returned. The session accepts it only when `interface` matches the 3.1 pattern or is empty and `address` is empty or an IPv4 address in the 3.2 ranges; otherwise the key is dropped.
3. Deploy and rollback gates for a spec with a private port, checked where the shared-network gates are:
   - the host sent no `private_ports`: `409 unsupported_agent`, "this host's agent does not support private ports; upgrade bot-agent";
   - `interface` is empty: `400 bad_request`, "this host does not allow private ports; its root adds private_interface to runner.toml";
   - `address` is empty: `400 bad_request`, "this host's private interface <name> has no address; check the private network on the host".
4. The refusal sentence for cause `private_port` is the second one above. Readiness gets the same three states on its `host_policy` row, with no console fix (the key is root's).
5. The delegated policy does not change: the spec is written through the existing catalog routes.

### 3.7 Console and MCP

- Catalog image form: each port row's Public checkbox becomes a three-way choice: This host only, Private network, Public. The catalog and deploy labels show a private port as `private:8080:80`.
- Host page: the Overview shows "Private address: 100.101.102.103 (tailscale0)" with a copy button, or nothing when the key is off.
- MCP: `list_hosts` returns `private_address`; the `ports` schema and `portsShape` text gain `private`; `host_policy_snippet` can print the `private_interface` line for the person to add.
- `CHANGELOG.md` gets one bullet. `docs/install.md` gets a short section with the mesh-tool notes from section 6.

## 4. Contract diff

| Surface | Before | After |
|---|---|---|
| `runner.toml` | no key | optional `private_interface = "<name>"` |
| `bot-agent policy check` output | no line | `private_interface=<name>` |
| ImageSpec `ports[]` (api-v1, agent-protocol) | `{host, container, public}` | plus optional `private` (written only when true) |
| Create body `HostConfig.PortBindings` | one binding per port | two bindings for a private port |
| Helper refusal reasons | existing set | plus `private_address_unavailable` |
| `task_reject.cause` (v1.33) | six values | plus `private_port` |
| `hello.programs` | no key | `private_ports: {interface, address}` |
| api-v1 `HostPrograms` | no key | `private_ports: {interface, address}` |
| MCP `list_hosts` row | no field | `private_address` |

All changes are additive. Nothing is removed or renamed, so there is no deprecation step.

## 5. Root-helper checklist

1. **New input.** From the server through the agent: one boolean per port. From `runner.toml`: one interface name. The helper takes no address from the agent or the server.
2. **Validation.** The boolean is a closed key in the strict ImageSpec decoder. The interface name is matched against a fixed pattern and is used only for a kernel interface lookup, never in a command line, a path or a unit file. The address that reaches Docker comes from that lookup and passes the range check.
3. **Paths.** None.
4. **Docker.** Only `PortBindings` of the container the helper already creates for the entry. The ownership check is unchanged.
5. **Default off.** No key, no private ports. The installer does not set it.
6. **Secrets.** None. The private address is not a secret; it is shown to people who can see the host.
7. **Failure.** Both refusals happen before any container is touched. A retry is safe.
8. **Protocol number.** agent-protocol v1.34, api-v1 v1.83: the next free ones, checked against open and merged PRs in both repos on 2026-12-22. Another thread started the same day (sign-in without Google) may also want an api-v1 number; whichever merges second renumbers.

## 6. Limits to document

- **Start order after a reboot.** Docker binds the address when it starts a container. If Docker starts before the mesh tool has brought its interface up, the container fails to start. The install guide gives the fix (start `docker.service` after the mesh tool's unit); test T5 measures whether it is needed.
- **Address change.** A container keeps the address it was created with. After the private address changes, the entry is redeployed.
- **Reach.** Every peer the mesh tool lets through can reach a private port. Access rules belong to the mesh tool.

## 7. Compatibility and release order

- Old agent, new API: no `private_ports` in hello, so the API refuses a private-port deploy with `unsupported_agent`. Specs without a private port are byte-identical on the wire.
- New agent, old API: the API ignores unknown hello keys from v0.2.55 (v1.31) and never sends `private`. No order is needed.
- An old API cannot read back an entry saved with `private: true` after a server rollback. Rolling the server back needs those ports changed first; the release note says so.

## 8. Tests

Agent and helper (unit, as a non-root user; `-race` on the changed packages):

- Policy: valid name, each refused name, bad pattern, absent key; `policy check` output.
- Address resolution with a fake interface list: none, one in range, two in range, one out of range, interface down.
- `precheckDeploy` and the agent pre-check refuse without the key; the cause is `private_port`.
- `buildCreate`: two bindings for a private port; `public` and `private` together is `bad_spec`; a spec with no private port matches today's golden bytes.
- `private_address_unavailable` leaves the current container untouched (fake Engine sees no stop or remove).
- Hello carries `private_ports` in its three states.

API and MCP:

- Spec decode, canonical JSON and hash: unchanged for existing specs; round trip with `private: true`.
- The three gates on deploy and rollback; the readiness rows; the hello validation drops a bad value.
- MCP `list_hosts` and the ports schema.

Console: `pnpm check`, `pnpm test`, and phone and wide screenshots of the port row and the host page.

## 9. Test on two real hosts (waits for Joe's yes)

Two of Joe's hosts on the same tailnet, after a release carries this change. Root on a host is needed once for `runner.toml`; Joe or the Ops session does that step.

| | Step | Pass when |
|---|---|---|
| T1 | Host B: add `private_interface = "tailscale0"`; the agent reconnects | The console shows B's private address |
| T2 | Deploy a test entry on B (a small HTTP image) with a private port | `docker port` shows both bindings; the health check is green |
| T3 | From host A's shell, then from a container on A's project network, fetch `http://<B address>:<port>` | Both answer |
| T4 | From a machine outside the tailnet, fetch B's public address on that port | Refused or timed out |
| T5 | Reboot B | The entry is running again without help; if not, apply the start-order fix and repeat |
| T6 | Remove the key, redeploy | The deploy is refused with the private-port sentence; the old container keeps running |
| T7 | Remove the test entry and the key | B is as before |

T3 from a container is the uncertain one: Docker's and the mesh tool's firewall rules both sit on that path. If it fails, the spec comes back with the finding before any wider use.

## 10. Alternatives

| Option | Why not |
|---|---|
| Name an address or a range in `runner.toml` instead of an interface | An address goes stale when the mesh tool changes it; a range is harder for a person to get right. The interface is what people already know (`tailscale0`, `wt0`, `eth1`) |
| Bind the private address only, without loopback | Breaks the health probe and edge routes, which dial `127.0.0.1` |
| A `bind` enum replacing `public` | Changes an existing field; two ways to say the same thing during the move |
| Deploybot enrols hosts into a mesh itself | Holds the user's mesh credentials and gives the helper a new root action. Worth it only once people use this |
| Use `allow_public_ports` and a firewall | Open by default when the firewall is wrong |

## 11. Rollback

Revert either PR. Without the agent half the API refuses private ports as `unsupported_agent`; without the API half the agent never receives `private`. A host turns the feature off by removing the key; running containers keep their bindings until redeployed or removed.

## 12. Decisions for Joe

- **D1. Approve the design** as written. **Approved, 2026-12-22.**
- **D2. Host-wide or per project.** Recommended: host-wide, like `allow_public_ports`. A per-project list (as shared networks have) can be added later without breaking the key. **Joe: host-wide.**
- **D3. Address refresh.** Recommended: read at connect only. A periodic re-check that reconnects on change can follow if stale addresses show up in practice. **Joe: at connect only.**
- **D4. The two-host test** in section 9, and which hosts. It is run only on Joe's yes. **Open: asked after the release.**

## 13. Recommendation

Approve. The change is additive, off by default, and gives the helper no new kind of power: it publishes the same port on one more address that root named.
