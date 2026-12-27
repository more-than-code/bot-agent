# Spec: the edge and mounted files work on SELinux hosts

Rev 1, 2026-12-26. DD 1o0t (DEF-20261226-edge-never-starts-on-selinux-hosts-suse-1o0t). Tier 3: the root helper sets an SELinux label on files it owns. One bot-agent PR. No agent-protocol, api-v1, `runner.toml`, installer, unit file or SELinux rule change. **Status: approved by Joe on 2026-12-26 (decision card, "Approve, and unblock the demo now").**

## 1. Problem

On a host with SELinux enforcing, and Docker's SELinux support on, a container may not read what the root helper mounts into it. Two things break:

- **The edge never starts,** so no web address on that host works: `invalid_config`, `reading config from file: open /run/edge/config.json: permission denied`. Seen on the demo host (SUSE Linux Enterprise 16.0, bot-agent 0.2.26).
- **A file mounted into a catalog container cannot be read** (`spec.files`, secret files included). The deploy succeeds; the program gets `Permission denied` when it opens the file.

Both were reproduced with the released 0.2.26 helper on an AlmaLinux 10.3 virtual machine, SELinux enforcing, Docker 29.10.2 with `selinux-enabled`:

```
denied { read } comm="caddy" name="config.json" scontext=system_u:system_r:container_t:s0:c439,c775 tcontext=system_u:object_r:var_lib_t:s0 tclass=file
denied { read } comm="cat"   name="app.conf"    scontext=system_u:system_r:container_t:s0:c25,c765  tcontext=system_u:object_r:var_lib_t:s0 tclass=file
```

The helper's files get the label of `/var/lib` (`var_lib_t`), which containers may not read. Docker labels its own volumes, so those work. The file permissions are right.

## 2. Goal

With SELinux enforcing, the edge starts, reloads and restarts, and a container reads the files mounted into it. Containers stay confined by SELinux. Hosts without SELinux see no change.

## 3. Changes (`internal/runner`)

1. **The label.** On a host with SELinux on (`/sys/fs/selinux/enforce` exists), the helper sets `system_u:object_r:container_file_t:s0`, the standard label for content containers may use, on:
   - the edge directory `/var/lib/bot-agent-runner/edge`, each time an apply opens it, so that Caddy can make its admin socket there. This also repairs a directory an older version made;
   - each file the helper writes for a mount: the edge's `config.json` and every `files/<slot>/<name>`.

   It uses the open file descriptor, never a path, and before the file is moved into place.
2. **When the label can't be set.** The helper logs one line per request and carries on. On a host whose policy has no such label, containers are not confined, and the mount works without it. Where it is needed, Caddy or the program reports the error it reports today.
3. **Nothing else changes:** the create body Docker gets, the paths, owners, modes, and the checks before each use.

## 4. Decision

**D1. How should containers be allowed to read these files?** Recommended: A.

| | What changes | Cost |
|---|---|---|
| **A. The helper labels its own files** | one extra call where the helper writes them | if someone resets the labels under `/var/lib` by hand or with a full relabel, the edge fails at its next restart until the next apply, and a container with files until its next deploy |
| B. Let Docker label them (`:z`) | the mounts move to Docker's older `Binds` form, on every host | Docker then creates a missing source as an empty directory instead of refusing; a target with `:` in it could be read as an option; the protocol contract's mount rule changes |
| C. Turn SELinux off for the edge (`label=disable`) | one option for the edge | the container that faces the internet loses that protection, and mounted files stay broken |

## 5. Security

- **No new input.** The label is fixed in the binary. Nothing from the agent, the server or `runner.toml` reaches it.
- **Who else can read the files.** The label lets any container process read them as far as SELinux is concerned. A container still sees only what is mounted into it, and the directories stay root `0700`. Docker's shared volumes have the same label.
- **Only the helper's own files.** They are opened without following links and have just been checked or created by the helper. No path outside `edge/` and `files/` is labelled.
- **No SELinux rule is added,** and no container loses its confinement.

## 6. Contract diff

| Interface | Before | After |
|---|---|---|
| Edge and mounted files on SELinux hosts | refused by SELinux | work |
| Label of `edge/`, its files and `files/<slot>/<name>` on SELinux hosts | `var_lib_t` | `container_file_t` |
| Docker create body, agent protocol, api-v1, `runner.toml` | | no change |
| Hosts without SELinux | | no change |

## 7. Tests

- Unit: labels are asked for on the edge directory, `config.json` and each mounted file, before the rename; not on a host without SELinux; a failed label logs one line and does not stop the apply. The create bodies stay as they are.
- On real SELinux machines, before the PR merges: edge apply, reload, `unchanged`, status, container restart, apply after the labels were reset; a job that reads a mounted file; no new denial. AlmaLinux 10.3, with Docker's SELinux support on and off.
- SUSE Linux Enterprise 16.0: the demo host itself, after the release. It uses the same container policy package, and openSUSE's images are not reachable from a cloud session.

**Results, 2026-12-26,** on an AlmaLinux 10.3 virtual machine (x86_64, Docker 29.10.2), calling the root helper as the agent does:

| Machine | Released 0.2.26 | This change |
|---|---|---|
| SELinux enforcing, Docker's SELinux support on | edge refused, mounted file unreadable | edge starts, a web address answers, reload, `unchanged`, status, container restart, apply after a label reset, mounted file read; no new denial |
| SELinux enforcing, Docker's SELinux support off | not run | edge starts and reloads, mounted file read; no new denial |
| SELinux off in the kernel | works | works the same, with the same Docker settings; no label is set |

On SUSE Linux Enterprise 16.0 (the demo host, 0.2.26) the same label, set by hand on the edge directory, made the edge start and its web address answer. The change itself has not run there yet. A label the kernel refuses is covered by a unit test only.

Gates: the ones the path map selects (`internal/runner` selects every check), as a non-root user.

## 8. Release and rollback

A normal bot-agent release, no order with the server. After the upgrade the next edge apply (an agent reconnect is enough) repairs the host. A container with mounted files needs one new deploy. Rollback is the previous version: labels already set stay, and new files are unreadable again.

`docs/install.md` ("SELinux hosts") and `docs/tested-systems.md` get a line each in the code PR.

## 9. Not in this spec

- A private label per container, so that SELinux also separates one container's mounted files from another's.
- A rule in the installer that makes the labels survive a full relabel (`semanage fcontext`). It needs a package that is not on every host; add it if this happens in practice.
