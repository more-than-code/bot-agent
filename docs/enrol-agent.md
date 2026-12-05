# Enrol a host with an AI agent

This is the short runbook for an AI agent (Claude Code, Codex CLI, or another) that adds a Linux host to Deploybot for a user. The full reference, with every `runner.toml` setting, is the [install guide](https://github.com/more-than-code/bot-agent/blob/main/docs/install.md); read a section of it only when a step below names it.

The agent does every step except one: approving the host. With bot-agent v0.2.22 or later and a server that has approval enrol, the agent runs the enrol command itself and the user approves the host from a link, on their phone or computer (step 6). Otherwise the user creates a join token in the console and types it at a hidden prompt; the token never passes through the agent.

## Before you start

- The user needs an organization and a project in the Deploybot console. Creating a project, creating a join token and granting host access are done in the console only; there is no MCP tool for them.
- The host: Linux with systemd, `x86_64` or `aarch64`, Debian family, and root (sudo). Docker Engine 20.10 or later if it will run catalog images.
- Reaching the host is the user's job. Deploybot has no access to a host before it is enrolled. The user gives you one of:
  1. their own SSH (`ssh -t`) and keys, from the computer you run on (the usual case);
  2. a shell on the host itself (no SSH; sudo needed);
  3. their cloud provider's remote tools, for example AWS SSM;
  4. no access: you prepare each command and the user pastes it on the host.

The steps use option 1, `ssh <host> '<command>'`. With option 2, drop the `ssh <host>` part. With options 3 and 4, run or hand over the same command on the host.

## Rules

- Never ask for, read, or handle the join token. Never put it in a command, URL or file.
- Never print or copy `/etc/bot-agent/env`; it holds the host credential.
- Never ask for or handle the user's password. If sudo needs one, ask the user to run the sudo steps.
- Never choose or guess the server URL. Use only the URL from Deploybot MCP `list_orgs` (`enrol_server_url`), from the user's console instructions, or, on the hosted service, `wss://api.deploybot.dev` (step 6).
- Stop where a step says stop. If a step fails, read [If something goes wrong](https://github.com/more-than-code/bot-agent/blob/main/docs/install.md#if-something-goes-wrong) and tell the user what you saw.

## Steps

1. **Check access:** `ssh <host> 'uname -m; systemctl --version | head -1; sudo -n true && echo sudo-ok'`. `uname -m` must print `x86_64` or `aarch64`.
2. **Find the latest version:**
   ```bash
   V=$(curl -fsSL https://api.github.com/repos/more-than-code/bot-agent/releases/latest | sed -n 's/.*"tag_name": *"v\([^"]*\)".*/\1/p')
   ```
   The GitHub API allows 60 unauthenticated requests an hour per IP address. If `V` is empty, read the tag from the redirect instead:
   ```bash
   V=$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/more-than-code/bot-agent/releases/latest | sed -n 's#.*/tag/v\([0-9.]*\)$#\1#p')
   ```
   Or ask the user for the version. Stop if `V` is empty or is not digits and dots, such as `0.2.7`. The steps need v0.2.7 or later.
3. **Download and verify** on the host, in a plain path (letters, digits, `. _ / + -`):
   ```bash
   ssh <host> "set -e; mkdir -p ~/bot-agent-install && cd ~/bot-agent-install && \
     curl -fsSLO https://github.com/more-than-code/bot-agent/releases/download/v$V/bot-agent-v$V.tar.gz && \
     curl -fsSLO https://github.com/more-than-code/bot-agent/releases/download/v$V/SHA256SUMS && \
     tar -xzf bot-agent-v$V.tar.gz && cd bot-agent-v$V && sha256sum -c SHA256SUMS && cmp SHA256SUMS ../SHA256SUMS"
   ```
   Every checked line must end in `OK`. Stop if any does not. The tarball holds both architectures; `install.sh` picks the right one.

   If the host cannot download from github.com (for example `curl: (18)` or `curl: (28)` on the tarball), download both files where you run, copy them to the host and check them there. The `scp` below works with option 1 only. With option 3, use the provider's own file transfer if it has one; otherwise, and with options 2 and 4, ask the user to copy the two files into `~/bot-agent-install/` on the host, then run the last command.
   ```bash
   mkdir -p bot-agent-dl && cd bot-agent-dl && \
     curl -fsSLO https://github.com/more-than-code/bot-agent/releases/download/v$V/bot-agent-v$V.tar.gz && \
     curl -fsSLO https://github.com/more-than-code/bot-agent/releases/download/v$V/SHA256SUMS
   ssh <host> 'mkdir -p ~/bot-agent-install'
   scp bot-agent-v$V.tar.gz SHA256SUMS <host>:bot-agent-install/
   ssh <host> "set -e; cd ~/bot-agent-install && \
     tar -xzf bot-agent-v$V.tar.gz && cd bot-agent-v$V && sha256sum -c SHA256SUMS && cmp SHA256SUMS ../SHA256SUMS"
   ```
   The check on the host is the same, so the same rule applies: every line `OK`, or stop.
4. **Choose the install command** with the user.
   - **Catalog images only.** Ask the user for the project slug and the image patterns, for example `docker.io/library/*` or `ghcr.io/<owner>/*`. Use one `--project`, and `--image '<pattern>'` for each pattern the user named, each in single quotes, exactly as given. Slugs are lowercase letters, digits and dashes; patterns are lowercase letters, digits and `. _ / * : -`, and a `*` is one whole path component. The installer refuses anything else and writes `/etc/bot-agent/runner.toml` itself; do not write that file.
     ```bash
     sudo ~/bot-agent-install/bot-agent-v$V/install.sh install --runner --project <slug> --image '<pattern>' --enable
     ```
   - **Programs** (with or without images). Install with `--runner` and no policy flags. After step 5, the policy is a hand-written file:
     1. Ask the user for the project slug, the accounts (`run_as`), the directories (`dirs`), the commands (`exec_allow`, absolute paths) and `max_programs`, and the image patterns if the host also runs images.
     2. Draft the whole file from the programs example in [Review the host policy](https://github.com/more-than-code/bot-agent/blob/main/docs/install.md#review-the-host-policy). Never add `allow_shell = true`, or a `run_as` account, directory or command the user did not name.
     3. Show the user the exact text. Write it only after the user approves that text unchanged: put it in a file on the host, then `sudo install -m 0644 -o root -g root <file> /etc/bot-agent/runner.toml`. If they do not approve, or you cannot run sudo, give them the text and that command.
     4. Run `sudo ~/bot-agent-install/bot-agent-v$V/install.sh check --runner`. It must print `valid`, `programs=true`, a `projects=` count of at least 1, and `projects_overlap=false`. Show the user the output.
   - **No catalog workloads** (metrics only). Leave out `--runner` and the policy flags.

   **Stop and show the user the command before you run it.** `--enable` lets this host run those images as root through Docker, so only the user decides the patterns.
5. **Check, dry run, install** with the flags the user agreed to. For an images-only host:
   ```bash
   ssh <host> "sudo ~/bot-agent-install/bot-agent-v$V/install.sh check --runner --project <slug> --image '<pattern>' --enable"
   ssh <host> "sudo ~/bot-agent-install/bot-agent-v$V/install.sh install --runner --project <slug> --image '<pattern>' --enable --dry-run"
   ssh <host> "sudo ~/bot-agent-install/bot-agent-v$V/install.sh install --runner --project <slug> --image '<pattern>' --enable"
   ```
   For other hosts, drop the policy flags (and `--runner` when step 4 left it out).
   - Stop if `check` does not end with `summary: check ok`. Images-only also prints `valid` and `images=true`; a programs host prints `valid` and `images=false` (the disabled template); without `--runner` it prints `policy: not checked`.
   - `runner.toml exists and differs; remove it or edit it by hand` (exit 1) means the host already has a different policy. Nothing changed. Ask the user to move that file aside, or to keep it and rerun without the policy flags. Do not move or edit it yourself.
   - `install.sh` exits 2 and its usage text has no `--project`: the bundle is older than v0.2.7. Stop and tell the user. Do not hand-write `runner.toml`.
   - The install must end with a line starting `next:`, then `summary: installed <version>`.
6. **Enrol.** For `<server URL>`, use exactly the enrol server URL from Deploybot MCP `list_orgs` (`enrol_server_url`) when you are connected to Deploybot over MCP, or else the server URL from the user's instructions from the Deploybot console (the Hosts → Add a host card shows it). If you have neither and the user is on the hosted service (console.deploybot.dev), use `wss://api.deploybot.dev`. For a self-hosted server without console instructions, ask the user. With bot-agent v0.2.22 or later, enrol by approval first:
   ```bash
   ssh <host> "sudo ~/bot-agent-install/bot-agent-v$V/install.sh enroll --server '<server URL>' --runner --approve"
   ```
   (no `--runner` when step 4 left it out). It ends with an `approve:` line and `summary: waiting for approval …`. Give the user the `approve:` link exactly as printed and tell them: open it signed in to the Deploybot console, check the host name and address are this host, choose the organization and the project access, and tap **Approve host**. Never approve it yourself. Then run `ssh <host> "sudo ~/bot-agent-install/bot-agent-v$V/install.sh check"` every 30 seconds or so, at most for 15 minutes: `enroll pending …` means not yet; no `enroll` line means enrolled, so go to step 7; `enroll denied` or `enroll expired` means stop and ask the user whether to run the enrol command again. If the command fails with `this server does not support approval enrol; use a join token`, or the bundle is older than v0.2.22 (its usage has no `--approve`), use the token hand-over below.

   **Token hand-over: stop and hand over to the user for the token.** Give them the command from the `next:` line, for example `sudo /home/<user>/bot-agent-install/bot-agent-v<version>/install.sh enroll --server '<server URL>' --runner`, with the same server URL as above (left as is for a self-hosted server without console instructions). Tell the user:
   - In the console, open the organization (or project), then Hosts → Add a host, and create a join token. The join token card shows the server URL. Check that the `--server` value matches it before typing the token. A loopback dev server (`ws://127.0.0.1:<port>`) also needs `--insecure-dev`.
   - Run the command in a terminal you, the agent, cannot read or type into: with option 1, their own terminal and `ssh -t <host> "<command>"`; with option 2, a separate login session on the host; with option 3, the provider's interactive console, never a run-command API; with option 4, paste it themselves.
   - Type the token at the `join token (not echoed):` prompt.
   - Keep the bundle folder until enrol finishes; the command runs from it.
   - If the agent offers to run the enrol command for them, refuse.
7. **Verify and finish** when the user says enrol finished:
   1. `ssh <host> 'sudo systemctl is-active bot-agent bot-agent-runner.socket'` prints `active` once per unit (only `bot-agent` without `--runner`). With the Deploybot MCP server, `list_hosts` for the project shows the host online; otherwise ask the user to check the Hosts tab.
   2. Offer to remove the download: `ssh <host> 'rm -rf ~/bot-agent-install'`. Run it only when the user agrees; it is not needed after enrol. If step 3 used the fallback, also remove your local `bot-agent-dl` folder.
   3. Upgrades from Deploybot are off on a new host: the installer never turns them on. If the user wants org admins to upgrade this agent from the console or MCP (as on their other hosts), they need one root-owned line in `runner.toml`, which needs `--runner`. Show the user these commands and run them only when they agree (or give them to the user to run):
      ```bash
      ssh <host> "sudo grep -E '^[[:space:]]*agent_upgrade[[:space:]]*=' /etc/bot-agent/runner.toml"
      ```
      If that prints a line, the file already sets it: show the line to the user and change nothing. Otherwise:
      ```bash
      ssh <host> "printf '\nagent_upgrade = true\n' | sudo tee -a /etc/bot-agent/runner.toml >/dev/null && sudo bot-agent policy check /etc/bot-agent/runner.toml && sudo systemctl restart bot-agent"
      ```
      `policy check` must print `valid` and `agent_upgrade=true`. Details, including the outbound HTTPS the host needs: [Upgrades from Deploybot](https://github.com/more-than-code/bot-agent/blob/main/docs/install.md#upgrades-from-deploybot).
