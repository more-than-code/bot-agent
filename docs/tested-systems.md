# Tested systems

Where Deploybot's host install was tested, with the exact versions, and what was not tested. Every result here was seen on a running virtual machine, not in a container. "Pass" means it worked as the [install guide](install.md) says, with no workaround.

**Last tested on 31 December 2026 (UTC)**, with the published bot-agent v0.2.32 and server v0.2.78. SUSE, AlmaLinux and Ubuntu ran on six new Azure virtual machines (2 cores, 4 GB), made from the publisher's own images, one x86_64 and one arm64 (`aarch64`) for each system. Debian 13 on x86_64 is two AWS virtual machines that run real services; nothing was installed on them for this test, so its results come from what Deploybot recorded there. Debian on arm64 was last tested on 26 December 2026 with v0.2.26.

## Summary

| System | Architecture | bot-agent | Result | How this version got there |
|---|---|---|---|---|
| SUSE Linux Enterprise Server 16.0 | x86_64 | v0.2.32 | Pass | Installed with `install.sh`; also upgraded from v0.2.31 in Deploybot |
| SUSE Linux Enterprise Server 16.0 | arm64 | v0.2.32 | Pass | The same |
| AlmaLinux 10.3 | x86_64 | v0.2.32 | Pass | The same |
| AlmaLinux 10.3 | arm64 | v0.2.32 | Pass | The same |
| Ubuntu 26.04.1 LTS | x86_64 | v0.2.32 | Pass | The same |
| Ubuntu 26.04.1 LTS | arm64 | v0.2.32 | Pass | The same |
| Debian 13 (trixie) | x86_64 | v0.2.32 | Pass, fewer steps | Upgraded from v0.2.30 and v0.2.31 in Deploybot |
| Debian 13.8 (trixie) | arm64 | v0.2.26 | Pass, fewer steps | Installed with `install.sh` |

On SUSE and AlmaLinux use v0.2.27 or later. With SELinux on and Docker installed, v0.2.25 does not start there, and with v0.2.26 the edge and mounted files do not work when Docker's SELinux support is on.

## The machines

Apart from the kernel, the x86_64 and arm64 machines had the same versions.

| | SUSE Linux Enterprise Server 16.0 | AlmaLinux 10.3 | Ubuntu 26.04.1 LTS | Debian 13 (note) |
|---|---|---|---|---|
| Kernel, x86_64 | 6.12.0-160000.42-azure | 6.12.0-264.24.1.el10_3 | 7.0.0-1024-azure | 6.12.122+deb13-cloud-amd64 |
| Kernel, arm64 | 6.12.0-160000.42-default | 6.12.0-264.24.1.el10_3 | 7.0.0-1024-azure | 6.12.122+deb13-cloud-arm64 |
| systemd | 257 | 257 | 259 | 257 |
| SELinux | Enforcing | Enforcing | Not used | Not used |
| Docker's SELinux support | On (SUSE's default) | Off (Docker's default), then on | Not used | Not used |
| cgroup | v2 | v2 | v2 | v2 |
| Main disk | btrfs | xfs | ext4 | ext4 |
| Docker Engine | 29.7.2-ce (API 1.55) | 29.10.2 (API 1.57) | 29.1.3 (API 1.52) | 26.1.5 (API 1.45) |
| Docker came from | SUSE's packages | Docker's CentOS repository | Ubuntu's `docker.io` package | Debian's `docker.io` package |

Note: except for the x86_64 kernel, which is also the one on the AWS machines, the Debian column describes the test machines of December 26.

## SUSE, AlmaLinux and Ubuntu with v0.2.32

Every step passed on all three systems, on x86_64 and on arm64.

| Step | What was seen |
|---|---|
| Bundle checksums, `install.sh check --runner` | Both ok |
| `install.sh install --runner`, dry run and real | Installed on a machine that never had Deploybot; on SUSE and AlmaLinux it loaded the SELinux rule |
| `install.sh enroll --approve`, then approve in the console | The agent starts and the host shows online |
| Deploy a container with a port, a volume, a health check and a mounted file (nginx) | Succeeded; the file has the right content in the container and over HTTP |
| Turn on the edge | Started on the first try |
| One web address for the container | Answers over HTTPS with a Let's Encrypt certificate; HTTP redirects to HTTPS |
| Change a route | The changed option (`no_store_paths`) shows in the answer |
| Live host snapshot | Lists the right disks, and no kernel mounts |
| Upgrade from v0.2.31 to v0.2.32 started from Deploybot | Succeeded on all six, each in under 15 seconds; the container and the edge were not restarted |
| A program: start, status, port, logs, stop (note 1) | All right |
| Changes to a managed host config file, 7 cases (note 1) | All as expected: applied, refused by its check, rolled back, unchanged |

1. Tested by calling the root helper on the host, not from the console.

On AlmaLinux the container and the edge were tested twice: with Docker as its packages set it up, and again after `"selinux-enabled": true` in `/etc/docker/daemon.json`, with both containers created anew. No SELinux denial was logged on SUSE or AlmaLinux.

For the upgrade step, v0.2.31 was put on the machines with its own `install.sh upgrade --force` first.

## Debian 13

| Step | x86_64, on AWS | arm64, on Azure |
|---|---|---|
| Install from nothing, enrol, approve | v0.2.25 (December 25, on Azure) | v0.2.26 |
| Deploy a container with a port and a health check | v0.2.32 | v0.2.26 |
| The edge: on, with web addresses live | v0.2.32 | Not tested |
| Change a route | Not tested with v0.2.32 | Not tested |
| Deploy a container with a mounted file | Not tested | Not tested |
| Upgrade started from Deploybot | To v0.2.32, from v0.2.30 and from v0.2.31 | Not tested |
| Live host snapshot lists the right disks | v0.2.32 | v0.2.26 |
| A program: start, status, port, logs, stop (note 1 above) | v0.2.26 | v0.2.26 |
| Changes to a managed host config file (note 1 above) | A test build only | v0.2.26 |

## Not tested

- **Amazon Linux:** not tested yet.
- **Red Hat Enterprise Linux, CentOS Stream, Rocky Linux and Fedora:** not tested. AlmaLinux is close to some of them, but its result is not a result for them.
- **Other versions** of the four systems above.
- **A mounted file on Debian 13**, and the edge on Debian 13 on arm64.
- **A new install of v0.2.32 on Debian 13:** the x86_64 machines were upgraded to it.

A system that is not listed may work if it meets [what the install guide needs](install.md#what-you-need), but we have not checked it.

## Updating this page

Add only what was run on a full machine or virtual machine, with the date, the exact system version and the bot-agent version. A new release does not change the versions here until the steps are run again with it.
