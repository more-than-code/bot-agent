# Enrol a host with an AI agent

This is the short runbook for an AI agent (Claude Code, Codex CLI, or another) that adds a Linux host to Deploybot for a user. The full reference, with every `runner.toml` setting, is the [install guide](https://github.com/more-than-code/bot-agent/blob/main/docs/install.md); read a section of it only when a step below names it.

By default the agent prepares each command and the user runs it on the host. The agent needs no SSH, key or shell. The enrol command prints a link, and the user approves the host from it, on their phone or computer (step 6). This needs bot-agent v0.2.22 or later.

## Before you start

- The user needs an organization and a project in the Deploybot console. If the user is an org owner or admin, you can propose a new project with the MCP tool `propose_setup`, and they approve it in the console. Do not propose access for a host that is not enrolled yet: an org owner or admin chooses its project access when they approve the host in the console (step 6).
- The host: Linux with systemd, `x86_64` or `aarch64`, and root (sudo). The exact systems and versions tested are in [Tested systems](https://github.com/more-than-code/bot-agent/blob/main/docs/tested-systems.md); if the host is not one of them, tell the user it has not been tested before you start. Docker Engine 20.10 or later if it will run catalog images.
- A terminal on the host for the user: their own SSH session (`ssh -t <host>`), the host's console, or their cloud provider's browser terminal. Deploybot has no access to a host before it is enrolled.

## Who runs the commands

- **The user runs them (the default).** Give the user one command at a time, with every value filled in, and say in a line what it does. They run it on the host and paste the output back; read it before you give the next one. Do not ask for SSH, a key or a shell.
- **You run them, only if the user offers their own access to the host** (their SSH, a shell on the host, or their cloud provider's remote tools, for example AWS SSM). Use it for this setup only. Run the same commands on the host and keep every stop below. Over SSH, send each command on standard input (`ssh <host> bash -s <<'EOF'`, the command, `EOF`), so that its quotes and `~` reach the host unchanged. Do not copy or keep the user's keys. When the host is online, tell the user they can take the access back.

Deploybot never gets that access: from then on, deploys go through Deploybot, which never holds SSH keys.

## Rules

- Never approve the host yourself. Only the user opens the `approve:` link or the link from `request_host_approval`.
- Never print or copy `/etc/bot-agent/env`; it holds the host credential.
- Never ask for or handle the user's password. If sudo needs one, only the user runs the sudo steps, in their own terminal.
- Never choose or guess the server URL. Use only the URL from Deploybot MCP `list_orgs` (`enrol_server_url`), from the user's console instructions, or, on the hosted service, `wss://api.deploybot.dev` (step 6).
- Stop where a step says stop. If a step fails, read [If something goes wrong](https://github.com/more-than-code/bot-agent/blob/main/docs/install.md#if-something-goes-wrong) and tell the user what you saw.

## Steps

Every command runs on the host unless the step says otherwise. In them, replace `<version>` with the version from step 2, such as `0.2.22`.

1. **Check the host:** `uname -m; systemctl --version | head -1; sudo true && echo sudo-ok`. `uname -m` must print `x86_64` or `aarch64`, and the last line must be `sudo-ok`. sudo may ask the user for their password. If you run the commands yourself, use `sudo -n true` instead, which fails rather than asks.
2. **Find the latest version**, where you run (or let the user run it):
   ```bash
   curl -fsSL https://api.github.com/repos/more-than-code/bot-agent/releases/latest | sed -n 's/.*"tag_name": *"v\([^"]*\)".*/\1/p'
   ```
   The command prints the version, such as `0.2.24`. The GitHub API allows 60 unauthenticated requests an hour per IP address; if nothing is printed, read the tag from the redirect instead:
   ```bash
   curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/more-than-code/bot-agent/releases/latest | sed -n 's#.*/tag/v\([0-9.]*\)$#\1#p'; echo
   ```
   Or ask the user for the version. This is the `<version>` in the steps below. Stop if you have none, or if it is not digits and dots. The steps need v0.2.22 or later.
3. **Download and verify** on the host, in a plain path (letters, digits, `. _ / + -`):
   ```bash
   mkdir -p ~/bot-agent-install && cd ~/bot-agent-install && \
     curl -fsSLO https://github.com/more-than-code/bot-agent/releases/download/v<version>/bot-agent-v<version>.tar.gz && \
     curl -fsSLO https://github.com/more-than-code/bot-agent/releases/download/v<version>/SHA256SUMS && \
     tar -xzf bot-agent-v<version>.tar.gz && cd bot-agent-v<version> && sha256sum -c SHA256SUMS && cmp SHA256SUMS ../SHA256SUMS && echo verified
   ```
   Every checked line must end in `OK` and the last line must be `verified`. Stop if not. The tarball holds both architectures; `install.sh` picks the right one.

   If the host cannot download from github.com (for example `curl: (18)` or `curl: (28)` on the tarball), the user downloads both files on their own computer and copies them to the host, with `scp` as below or their cloud provider's file transfer:
   ```bash
   mkdir -p bot-agent-dl && cd bot-agent-dl && \
     curl -fsSLO https://github.com/more-than-code/bot-agent/releases/download/v<version>/bot-agent-v<version>.tar.gz && \
     curl -fsSLO https://github.com/more-than-code/bot-agent/releases/download/v<version>/SHA256SUMS && \
     ssh <host> 'mkdir -p ~/bot-agent-install' && \
     scp bot-agent-v<version>.tar.gz SHA256SUMS <host>:bot-agent-install/
   ```
   Then, on the host:
   ```bash
   cd ~/bot-agent-install && \
     tar -xzf bot-agent-v<version>.tar.gz && cd bot-agent-v<version> && sha256sum -c SHA256SUMS && cmp SHA256SUMS ../SHA256SUMS && echo verified
   ```
   The check on the host is the same, so the same rule applies: every line `OK` and `verified` last, or stop.
4. **Choose the install command** with the user.
   - **Catalog images only.** Ask the user for the project slug and the image patterns, for example `docker.io/library/*` or `ghcr.io/<owner>/*`. Use one `--project`, and `--image '<pattern>'` for each pattern the user named, each in single quotes, exactly as given. Slugs are lowercase letters, digits and dashes; patterns are lowercase letters, digits and `. _ / * : -`, and a `*` is one whole path component. The installer refuses anything else and writes `/etc/bot-agent/runner.toml` itself; do not write that file.
     ```bash
     sudo ~/bot-agent-install/bot-agent-v<version>/install.sh install --runner --project <slug> --image '<pattern>' --enable
     ```
   - **Programs** (with or without images). Install with `--runner` and no policy flags. After step 5, the policy is a hand-written file:
     1. Ask the user for the project slug, the accounts (`run_as`), the directories (`dirs`), the commands (`exec_allow`, absolute paths) and `max_programs`, and the image patterns if the host also runs images.
     2. Draft the whole file from the programs example in [Review the host policy](https://github.com/more-than-code/bot-agent/blob/main/docs/install.md#review-the-host-policy). Never add `allow_shell = true`, or a `run_as` account, directory or command the user did not name.
     3. Show the user the exact text. Once they approve that text unchanged, they put it in a file on the host and run `sudo install -m 0644 -o root -g root <file> /etc/bot-agent/runner.toml`. If you run the commands, write it only after that approval. If they do not approve, nothing is written.
     4. Run `sudo ~/bot-agent-install/bot-agent-v<version>/install.sh check --runner`. It must print `valid`, `programs=true`, a `projects=` count of at least 1, and `projects_overlap=false`. Tell the user what the output says.
   - **No catalog workloads** (metrics only). Leave out `--runner` and the policy flags.

   **Stop and agree the install command with the user before anyone runs it.** `--enable` lets this host run those images as root through Docker, so only the user decides the patterns.
5. **Check, dry run, install** with the flags the user agreed to, one command at a time. For an images-only host:
   ```bash
   sudo ~/bot-agent-install/bot-agent-v<version>/install.sh check --runner --project <slug> --image '<pattern>' --enable
   sudo ~/bot-agent-install/bot-agent-v<version>/install.sh install --runner --project <slug> --image '<pattern>' --enable --dry-run
   sudo ~/bot-agent-install/bot-agent-v<version>/install.sh install --runner --project <slug> --image '<pattern>' --enable
   ```
   For other hosts, drop the policy flags (and `--runner` when step 4 left it out).
   - Stop if `check` does not end with `summary: check ok`. Images-only also prints `valid` and `images=true`; a programs host prints `valid` and `images=false` (the disabled template); without `--runner` it prints `policy: not checked`.
   - `runner.toml exists and differs; remove it or edit it by hand` (exit 1) means the host already has a different policy. Nothing changed. Ask the user to move that file aside, or to keep it and rerun without the policy flags. Do not move or edit it yourself.
   - `install.sh` exits 2 and its usage text has no `--project` or no `--approve`: the bundle is older than v0.2.22. Download the latest release again (step 2). Do not hand-write `runner.toml`.
   - The install must end with a line starting `next:`, then `summary: installed <version>`.
6. **Enrol.** For `<server URL>`, use exactly the enrol server URL from Deploybot MCP `list_orgs` (`enrol_server_url`) when you are connected to Deploybot over MCP, or else the server URL from the user's instructions from the Deploybot console (the Hosts → Add a host card shows it). If you have neither and the user is on the hosted service (console.deploybot.dev), use `wss://api.deploybot.dev`. For a self-hosted server without console instructions, ask the user. Then:
   ```bash
   sudo ~/bot-agent-install/bot-agent-v<version>/install.sh enroll --server '<server URL>' --runner --approve
   ```
   (no `--runner` when step 4 left it out). It ends with an `approve:` line and `summary: waiting for approval …`. Tell the user to open the `approve:` link exactly as printed (if you ran the command, give them the link): open it signed in to the Deploybot console, check the host name and address are this host, choose the organization and the project access, and tap **Approve host**. Never approve it yourself. When they have approved it, they run `sudo ~/bot-agent-install/bot-agent-v<version>/install.sh check` (if you run the commands, run it every 30 seconds or so, at most for 15 minutes): `enroll pending …` means not yet; `enrolled: org <slug>` means enrolled: tell the user the organization it names and ask them to confirm it is theirs (if not, stop: someone else approved it, and the fix is `install.sh remove` and enrolling again), then go to step 7; `enroll denied` or `enroll expired` means stop and ask the user whether to run the enrol command again. If the command fails with `this server does not support approval enrol; use a join token`, the server is older than approval enrol: stop and tell the user. A loopback dev server (`ws://127.0.0.1:<port>`) also needs `--insecure-dev`.

   **One link instead of the `approve:` line,** also for several hosts at once: if you are connected to Deploybot over MCP, it has the tool `request_host_approval`, and the user is an owner or admin of the organization, run the enrol command on every host first. Then call `request_host_approval` once with the organization, the codes (the `XXXX-XXXX` at the end of each `approve:` line), and the project and access level the user wants, and give the user that link in place of the `approve:` lines, with each host's name and code under it. Pass only codes from enrol commands you ran here or that the user pasted to you. The user checks the hosts on one page and approves them together; the tool approves nothing. The hosts then wait up to 60 minutes from when each first asked, although `check` goes on printing the first, earlier time. `get_host_approval_request` shows which are approved and enrolled; still run `check` on each host as above. Without the tool, or if it is refused, use the `approve:` links.

7. **Verify and finish** once `check` shows the host enrolled:
   1. `sudo systemctl is-active bot-agent bot-agent-runner.socket` prints `active` once per unit (only `bot-agent` without `--runner`). With the Deploybot MCP server, `list_hosts` for the project shows the host online; otherwise ask the user to check the Hosts tab.
   2. Offer to remove the download: `rm -rf ~/bot-agent-install`. It is not needed after enrol, and it goes only when the user agrees. If step 3 used the fallback, the `bot-agent-dl` folder on the computer that downloaded it can go too.
   3. Upgrades from Deploybot are off on a new host: the installer never turns them on. If the user wants org admins to upgrade this agent from the console or MCP (as on their other hosts), they need one root-owned line in `runner.toml`, which needs `--runner`. Give the user these commands only if they want that:
      ```bash
      sudo grep -E '^[[:space:]]*agent_upgrade[[:space:]]*=' /etc/bot-agent/runner.toml
      ```
      If that prints a line, the file already sets it: change nothing. Otherwise:
      ```bash
      printf '\nagent_upgrade = true\n' | sudo tee -a /etc/bot-agent/runner.toml >/dev/null && sudo bot-agent policy check /etc/bot-agent/runner.toml && sudo systemctl restart bot-agent
      ```
      `policy check` must print `valid` and `agent_upgrade=true`. Details, including the outbound HTTPS the host needs: [Upgrades from Deploybot](https://github.com/more-than-code/bot-agent/blob/main/docs/install.md#upgrades-from-deploybot).
