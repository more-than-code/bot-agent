# Tested systems

Where Deploybot's host install was tested, with the exact versions, and what was not tested. Every result here was seen on a running virtual machine, not in a container. "Pass" means it worked as the [install guide](install.md) says, with no workaround.

**Tested on 25 and 26 December 2026 (UTC)**, with the published bot-agent releases v0.2.25 and v0.2.26. Each one was an Azure virtual machine (2 cores, 4 GB) made from the publisher's own image, x86_64 or arm64 (`aarch64`). The server was v0.2.62 for the upgrades on x86_64 and v0.2.63 for everything on arm64.

## Summary

| System | Architecture | bot-agent v0.2.26 | How v0.2.26 got there |
|---|---|---|---|
| SUSE Linux Enterprise Server 16.0 | x86_64 | Pass | Installed with `install.sh` |
| AlmaLinux 10.3 | x86_64 | Pass | Installed with `install.sh`; also upgraded from v0.2.25 in Deploybot |
| Ubuntu 26.04.1 LTS | x86_64 | Pass | Upgraded from v0.2.25 in Deploybot |
| Debian 13 (trixie) | x86_64 | Pass | Upgraded from v0.2.25 in Deploybot |
| SUSE Linux Enterprise Server 16.0 | arm64 | Pass | Installed with `install.sh` |
| AlmaLinux 10.3 | arm64 | Pass | Installed with `install.sh` |
| Ubuntu 26.04.1 LTS | arm64 | Pass | Installed with `install.sh` |
| Debian 13.8 (trixie) | arm64 | Pass | Installed with `install.sh` |

On SUSE and AlmaLinux use v0.2.26 or later: with SELinux on and Docker installed, v0.2.25 does not start there.

## The machines

Apart from the kernel, the x86_64 and arm64 machines had the same versions. The Debian point release was read only on arm64 (13.8).

| | SUSE Linux Enterprise Server 16.0 | AlmaLinux 10.3 | Ubuntu 26.04.1 LTS | Debian 13 |
|---|---|---|---|---|
| Kernel, x86_64 | 6.12.0-160000.42-azure | 6.12.0-264.24.1.el10_3 | 7.0.0-1024-azure | 6.12.122+deb13-cloud-amd64 |
| Kernel, arm64 | 6.12.0-160000.42-default | 6.12.0-264.24.1.el10_3 | 7.0.0-1024-azure | 6.12.122+deb13-cloud-arm64 |
| systemd | 257 | 257 | 259 | 257 |
| SELinux | Enforcing | Enforcing | Not used | Not used |
| cgroup | v2 | v2 | v2 | v2 |
| Main disk | btrfs | xfs | ext4 | ext4 |
| Docker Engine | 29.7.2-ce (API 1.55) | 29.10.2 (API 1.57) | 29.1.3 (API 1.52) | 26.1.5 (API 1.45) |
| Docker came from | SUSE's packages | Docker's CentOS repository | Ubuntu's `docker.io` package | Debian's `docker.io` package |

## What was tested on x86_64

Each cell names the bot-agent version that passed. "Not tested" means nobody tried it.

| Step | SUSE 16.0 | AlmaLinux 10.3 | Ubuntu 26.04.1 | Debian 13 |
|---|---|---|---|---|
| Bundle checksums, `install.sh check --runner` | v0.2.26 | v0.2.26 | v0.2.25 | v0.2.25 |
| `install.sh install --runner`, dry run and real | v0.2.26 | v0.2.26 | v0.2.25 | v0.2.25 |
| `install.sh enroll --approve`, the agent starts | v0.2.26 | v0.2.26 | v0.2.25 | v0.2.25 |
| Approve in the console, the host shows online | v0.2.26 | v0.2.26 | v0.2.25 | v0.2.25 |
| Deploy a container from Deploybot (nginx, with a port, a volume and a health check) | v0.2.26 | v0.2.26 | v0.2.25 | v0.2.25 |
| The edge: turn it on, one web address answers, change a route | Not covered (note 4) | Not covered (note 4) | Not covered | Not covered |
| Deploy a container with a mounted file, and read the file in it | Not covered (note 4) | Not covered (note 4) | Not covered | Not covered |
| Upgrade from v0.2.25 to v0.2.26 started from Deploybot; the running container is not restarted | Not tested | v0.2.26 (note 1) | v0.2.26 | v0.2.26 |
| Live host snapshot lists the right disks | v0.2.26 | v0.2.26 | v0.2.26 | v0.2.26 |
| A program: start, status, port, logs, stop (note 2) | v0.2.26 | v0.2.26 | v0.2.26 | v0.2.26 |
| Changes to a managed host config file (note 2) | v0.2.26 | v0.2.26 | Not tested | Test build only (note 3) |

1. v0.2.25 as released does not start on AlmaLinux. Before this upgrade it had been installed there with a test build of the installer that adds the SELinux rule.
2. Tested by calling the root helper on the host, not from the console.
3. Passed with the build of the change before its release, not with v0.2.26 itself. v0.2.25 also passed on Debian.
4. Does not work with v0.2.26 when Docker's SELinux support is on: SELinux stops the container from reading the files. Seen for the edge on SUSE 16.0, and for both on an AlmaLinux 10.3 test machine ([spec](spec-selinux-mounts.md)).

SUSE and AlmaLinux had an earlier version on them. It was removed with `install.sh remove --purge --remove-workloads` before v0.2.26 was installed; Docker stayed. With v0.2.26, neither system logged an SELinux denial.

## What was tested on arm64

bot-agent v0.2.26, installed from nothing on four new machines.

| Step | SUSE 16.0 | AlmaLinux 10.3 | Ubuntu 26.04.1 | Debian 13.8 |
|---|---|---|---|---|
| Bundle checksums, `install.sh check --runner` | Pass | Pass | Pass | Pass |
| `install.sh install --runner`, dry run and real | Pass | Pass | Pass | Pass |
| `install.sh enroll --approve`, the agent starts | Pass | Pass | Pass | Pass |
| Approve in the console, the host shows online | Pass | Pass | Pass | Pass |
| Deploy a container from Deploybot (nginx, with a port, a volume and a health check) | Pass | Pass | Pass | Pass |
| The edge: turn it on, one web address answers, change a route | Not covered (note 4 above) | Not covered (note 4 above) | Not covered | Not covered |
| Deploy a container with a mounted file, and read the file in it | Not covered (note 4 above) | Not covered (note 4 above) | Not covered | Not covered |
| Upgrade from an older release started from Deploybot | Not tested | Not tested | Not tested | Not tested |
| Live host snapshot lists the right disks | Pass | Pass | Pass | Pass |
| A program: start, status, port, logs, stop (note 2 above) | Pass | Pass | Pass | Pass |
| Changes to a managed host config file (note 2 above) | Pass | Pass | Pass | Pass |

SUSE and AlmaLinux logged no SELinux denial.

## Not tested

- **Amazon Linux:** not tested yet.
- **An upgrade started from Deploybot** on any arm64 system, and on SUSE on x86_64.
- **Red Hat Enterprise Linux, CentOS Stream, Rocky Linux and Fedora:** not tested. AlmaLinux is close to some of them, but its result is not a result for them.
- **Other versions** of the four systems above.
- **Installing v0.2.26 from nothing on Ubuntu and Debian on x86_64:** both were installed with v0.2.25 and then upgraded.
- **Deploying a new container with v0.2.26 on Ubuntu and Debian on x86_64:** the container deployed with v0.2.25 kept running through the upgrade.
- **Changes to a managed host config file with v0.2.26 on Ubuntu and Debian on x86_64:** not run on Ubuntu; on Debian only a test build was used.
- **The edge, and files mounted into a container:** not covered on any system above. Run both steps with the next release, on every system.

A system that is not listed may work if it meets [what the install guide needs](install.md#what-you-need), but we have not checked it.

## Updating this page

Add only what was run on a full machine or virtual machine, with the date, the exact system version and the bot-agent version. A new release does not change the versions here until the steps are run again with it.
