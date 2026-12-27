# Spec: disk reads and writes from OpenVZ hosts (agent-protocol v1.40)

**Status:** Rev 1, approved by Joe 2026-12-27 ("Approve the plan"). Claims agent-protocol v1.40.
**Item:** Defect Drainer DEF-20261227-disk-io-chart-stays-empty-on-openvz-host-4ggu.
**Tier:** 3 (agent-protocol change; both repos). No api-v1 change, no migration, no helper, installer or `runner.toml` change.

## Problem

The Disk IO chart of an OpenVZ host is always empty. The agent reads `/proc/diskstats` and keeps only the names `mmcblkN`, `nvmeXnY`, `sdX` and `vdX`. An OpenVZ container's disk is named `ploopN`, so its line is dropped.

Read on us1 on 2026-12-27 (sectors of 512 bytes, since boot):

| Line | Reads | Sectors read | Writes | Sectors written |
|---|---|---|---|---|
| `ploop28171` | 15,568,679 | 628,179,175 | 319,927,361 | 5,228,439,024 |
| `ploop28171p1` | 13,187,840 | 533,475,243 | 81,568,464 | 1,308,509,313 |

`/` is mounted from `/dev/ploop28171p1`, the disk's only partition listed. The counters move, so the chart can be filled.

## Change

1. **Name.** `diskio.name` also allows `ploopN` (`^ploop\d+$`), in the agent (`protocol.WholeDisk`), the API (`ingest`, `diskName`) and the protocol text. A partition name is still refused.
2. **Which numbers.** For a `ploopN` that has partition lines (`ploopNpM`), the agent sends the sum of its partitions, under the name `ploopN`. With no partition line it sends the disk's own line. Other disks are unchanged.
   Why: on us1 the disk's own line counts four times the bytes written by its only partition. The cause is not known; work on the disk image outside the container is a guess. The partition is what the server's own files caused, which is what the chart is read for.
3. **Switch.** `hello_ok` gains a top-level `"ploop_disks": true`, always sent by a v1.40 server. The agent sends `ploopN` samples only on a connection whose `hello_ok` had it.
   Why: a server refuses a whole metrics batch over one unknown disk name. Without the switch, a new agent on an older server would lose all of that host's charts, not only this one. People run their own servers, so release order alone does not protect them.

The console needs no change: once samples arrive the chart draws them, and until then it says "This host doesn't report disk reads and writes" (bot-control-plane PR 323).

## Contract, before and after

| Place | Before | After |
|---|---|---|
| `diskio` tag `name` | `mmcblkN`, `nvmeXnY`, `sdX`, `vdX` | the same, and `ploopN` |
| `hello_ok` | no key | `"ploop_disks": true` |

| Agent | Server | Result |
|---|---|---|
| old | new | as today; the agent ignores the new key |
| new | old | as today; no `ploopN` sample is sent |
| new | new | the chart fills |

**Release:** either order works. The chart fills once both are live.
**Rollback:** either side can go back alone. After a server rollback the agent reconnects, gets no key and stops sending `ploopN`; it also takes them out of batches it had kept to send again, so the rest of those batches is accepted. Stored samples stay valid.

## Not included

- Other skipped names, such as `xvdX` (Xen) and `dm-N`: no host of ours is known to need them.
- OpenVZ kernels that show no `/proc/diskstats` in the container: nothing to read, so the console's sentence stays.

## Done when

- Parser test with us1's two lines gives one sample, `ploop28171`, with the partition's bytes; a `ploopN` without partitions gives its own; `sda` with `sda1` still gives `sda`'s own line.
- Agent test: with the key, `ploopN` is sent; without it, the batch has no `ploopN` and every other sample.
- API tests: `ploop28171` accepted, `ploop28171p1` refused with `bad_disk`, `hello_ok` carries the key.
- Contract text, both `docs/design.md` files and the changelog updated; path-selected gates pass in both repos.
- After both releases, us1's Disk IO chart shows reads and writes.

## Alternatives

- **Send the disk's own line:** same rule as other disks, but on us1 it would show about four times the writes of the server's own files.
- **No switch, server release first:** less code, but a self-hosted older server would lose all metrics from an upgraded OpenVZ host.
- **Leave it:** the chart keeps saying that the host does not report it, which is not true for us1.
