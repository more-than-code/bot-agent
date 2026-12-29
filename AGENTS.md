# bot-agent

The Deploybot host agent (`cmd/bot-agent`, `internal/agent/`) and its socket-activated root helper `bot-agent-runner`, with the installer and units in `packaging/`. It runs on each host as the unprivileged `bot-agent` user, dials out to the API (`wss://<api-host>/agent/v1/ws`), sends metrics, processes and discovered services, and runs catalog programs and container images only as the host's root-owned `/etc/bot-agent/runner.toml` allows. Design: `docs/design.md`. Contracts: `docs/contracts/agent-protocol-v1.md` (this repo's own copy) and `docs/contracts/api-v1.md`. Install guide: `docs/install.md`. Cross-repo design and the contract source live in the umbrella workspace (Joe's machine, not part of this repository): `docs/design-bot-agent-deploy.md`. Server side: `more-than-code/bot-control-plane`.

## Rules

- Do not print, log or commit secrets: join tokens, `/etc/bot-agent/env` values, registry logins or env values. Log only a short redacted error line.
- Commit and push only on your own branch and open pull requests into `dev`; never push to, merge into or rewrite `main`. Do not add a remote.
- Do not install, upgrade or restart the agent, the runner or Telegraf on any host, and do not change pi4, Postgres or systemd from an agent session. Host steps are done by the ops session with Joe.
- Never hard-code a limit or a business value (Joe, 2026-12-29): a quota, how often something may happen, or how long something is kept. It is a named setting with a safe default, checked when it is read, and docs and messages do not repeat its number. What the host's owner decides goes in `/etc/bot-agent/runner.toml` (Tier 3, below), what the server decides comes in `hello_ok.config` (the agent protocol) and is clamped here, and the agent's own settings are in `/etc/bot-agent/env`; `docs/design.md` describes them. Only values fixed by the protocol or a format, and technical guards of memory or security, stay in code, each with a name and a comment that says why. A limit found in code that does not follow this is filed in Defect Drainer; a new one is a review finding to fix before the merge.
- A change to what the helper may do as root (`runner.toml` parsing, the socket peer check, the systemd and Docker calls) is Tier 3: its blast radius is root on every enrolled host.
- Trust boundary: the helper trusts neither the agent nor the server. It acts only on what the root-owned `runner.toml` allows, for a socket peer that is the `bot-agent` user, and for an upgrade the server names only a version (signature, address and command are fixed on the host; `docs/design.md`). Checklist: skill `bot-agent-root-helper` in `.agents/skills/`.

## Gates (bot-agent)

Change gates: `scripts/gates.sh` from the repo root, as a non-root user (as root, the permission and file-mode tests fail or test the wrong thing; cloud sessions run as root, so use `runuser` to a test user). "Merging into dev" below runs the checks the path map selects for the branch; `bash scripts/gates.sh go race` runs the checks named; with no argument it runs every check. Each check runs these commands, in order, and stops at the first failure:

- `go`: `gofmt -l .` prints nothing; `go build ./... && go vet ./...`; `go test -count=1 ./...` (this includes the installer and packaging tests in `packaging/`); `go test -count=1 -tags release ./internal/release` (the release keys are real); `node --test scripts/path-map.test.mjs`.
- `race`: `go test -race -count=1 ./...`.
- `cross`: `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath ./cmd/...` and the same with `GOARCH=arm64`. Hosts run both.

Paste the command and its result into the pull request.

Release gates, run by Main Dev on `git archive` of the version commit: `go test -count=1 ./...` (with the packaging and installer suite), `go test -race ./internal/agent/run/...`, and the four linux binaries (`bot-agent` and `bot-agent-runner`, amd64 and arm64) built twice with `CGO_ENABLED=0 -trimpath -ldflags "-s -w"` and `cmp`-equal. A change gate failure blocks the commit; a release gate failure blocks the tag.

Releases (`docs/spec-release-workflow.md`): a release thread's version commit sets `internal/agent/protocol.AgentVersion` and adds `release-notes/vX.Y.Z.md` (the release text). When it merges into `main`, `.github/workflows/release.yml` runs the release gates, builds the bundle twice with `scripts/release-bundle.sh`, waits for Joe's approval in the `release` environment, signs `SHA256SUMS` with the CI release key in AWS KMS (GitHub OIDC; no signing secret in GitHub), tags the commit and publishes the release. The keys hosts trust are `internal/release.PublicKeys` (Joe's offline recovery key and the CI key); changing that list is Tier 3.

- Upgrading the agent on hosts after a release: a host that runs a protected project (api-v1 v1.103) refuses `upgrade_agent` until its owner unlocks that project. The session asks with `request_unlock` (reason "Release vX.Y.Z") and posts the link and the code; the owner approves with a passkey, for 30 minutes.
- Sessions never read the signing keys, never approve a pending deployment, never use AWS credentials for the signing account, and never change environments, environment secrets or variables, rulesets, repository settings, or the KMS key and IAM role. A change to `.github/workflows/`, `scripts/release-bundle.sh`, `cmd/release-sign` or `internal/release` is Tier 3 and goes through a reviewed PR.

A change to `runner.toml` is Tier 3, like the agent protocol, the installer and the root helper.

## Merging into dev

CI does not run on pull requests into `dev`, and no check is required on `dev` (no ruleset or branch protection on `dev` names one); the gates run on people's and threads' machines instead (Joe, 2026-12-21). Every run uses the same path map as release CI.

1. The author merges the latest `origin/dev` into the branch and runs the gates its changed paths select (below) before opening the pull request, and pastes the output: the changed files, their groups and the result table.
2. An independent review thread, never the author, merges each pull request into `dev`. On its own machine it merges the latest `origin/dev` into the PR branch, runs the same gates, and merges only if every selected check passes. If `dev` moves before the merge, it merges the new `dev` in and runs the gates again. It never rebases a pushed branch.
3. The release pull request (`dev` into `main`) runs `.github/workflows/checks.yml` once on the combined diff: product-kit's `actions/path-gates` picks the checks with the path map on `main` and the job runs `scripts/gates.sh` with them. A manual run (`workflow_dispatch`) runs every check. Nothing repeats them after the merge: `release.yml` runs the release gates on that commit (Joe, 2026-12-22). A red release run means a dev merge skipped step 2: fix it on `dev` first.
4. `checks.yml` runs only on `pull_request` into `main` and `workflow_dispatch`, on GitHub-hosted runners (a public repo never uses the shared self-hosted runner). Keep its triggers and `scripts/gates.sh` in line with this section.

Run the gates as a non-root user, with Node on `PATH`:

```bash
git fetch origin dev && git merge origin/dev
pin=$(grep -rhoE 'actions/path-gates@[0-9a-f]{40}' .github/workflows | head -n1 | cut -d@ -f2)
gates=$(cd "$(mktemp -d)" && pwd -P)/path-gates.mjs
curl -fsSL "https://raw.githubusercontent.com/more-than-code/product-kit/$pin/actions/path-gates/index.mjs" -o "$gates"
node "$gates" run
```

This takes the kit's file at the commit `checks.yml` pins. `run` refuses a branch without the latest `origin/dev`, checks the map's coverage, picks the checks with the map on `origin/dev`, runs each one's `commands` and stops at the first failure. When the branch changes a command, it prints both versions and runs nothing: read the difference, then add `--accept-commands`. A run that ends without the result table did not pass, whatever its exit code: releases before v0.3.1 did nothing and exited 0 when the file's path went through a symlink, hence `pwd -P`.

Path map (`.github/path-gates.json`), checks: `go` (gofmt, build, vet, test), `race` (the `-race` runs), `cross` (the linux amd64 and arm64 builds). Group `docs` (`docs/`, every `.md`, skills) skips all three; `agent` (`cmd/bot-agent/` and the agent packages the helper does not import) and `legacy` (the Telegraf renderer and its files) skip `cross`; `helper` (every other `cmd/`, `internal/runner`, `internal/upgrade`, `internal/release`, `packaging/` and the agent packages `bot-agent-runner` imports) and `all` (workflows, scripts, `go.mod`, `LICENSE`, Skill Forge files) skip nothing. A check is skipped only when every changed file is in a group that may skip it; a file in no group, or an empty diff, runs every check. Every tracked file must be in a group (the coverage check), and a package the helper imports must not skip `cross` (`scripts/path-map.test.mjs`, run by `go`). Release gates always run everything.

## Legacy Telegraf renderer

Kept until Telegraf is retired on every host (`cmd/render-telegraf`, `internal/render`, `services/`, `telegraf/`, `sql/`).

Telegraf snippets and Services SQL for Deploybot. Spec: umbrella `docs/spec-v1.md` (Services).

Do not apply SQL. Do not install, edit, or restart Telegraf on any machine. Do not change pi4, Postgres, or systemd from an agent session. Do not print secrets. Leave `sql/010_procstat_and_services.sql` for Joe to run.

```
services/*.json          one manifest per service; stem matches name
nodes.json               cluster members; grok-bot-box has systemd false
cmd/render-telegraf/     writes telegraf/<host>.conf; --check compares disk
internal/render/         manifest checks and snippet rendering
telegraf/<host>.conf     generated; not installed
sql/010_procstat_and_services.sql
                         aligns the existing procstat hypertable; creates
                         systemd_units and http_response; seeds metrics.services.
                         Not applied.
internal/render/*_test.go
                         go test ./...
```

A new service is a new manifest, then `go run ./cmd/render-telegraf`. Health URLs stay on `127.0.0.1` or `localhost` with an explicit port. The scan filter name `user` is reserved. The generated banner still says `render_telegraf.py`. Leave that text; `--check` compares the snippets byte for byte.

User-scope units are not `inputs.systemd_units`. Telegraf runs as user `telegraf`, so `scope = "user"` is telegraf's bus, and procstat `systemd_units` uses the system bus only. Those services use an absolute cgroup under `/sys/fs/cgroup/user.slice/user-1000.slice/user@1000.service/app.slice/<unit>`. A relative cgroup path does not match on Telegraf 1.40.1. Service filters set `recursion_depth = -1`. The scan filter does not. Processor `order` is rename (1), topk (2), rename (3).

A template instance (`@` in the unit name) is not a procstat `systemd_units` filter. Telegraf 1.40.1 lists unit files, so `postgresql@18-main.service` matches nothing. Use the cmdline pattern and do not set `recursion_depth` (it would emit each backend twice). Do not use the cgroup: a PID that vanishes while `cgroup.procs` is read drops the whole filter. The field list is `fieldinclude`, not `fieldpass`.

`metrics.procstat` already exists on pi4. The SQL file adds columns and a 7-day retention policy. It also creates `metrics.systemd_units` and `metrics.http_response`. Telegraf does not already have those tables, and the writers cannot create them. Do not grant `metrics_grokbox` separately; it inherits `INSERT` from `metrics_writer`.

On grok-bot-box, `grokbox-metrics-start` runs `telegraf --config /etc/telegraf/telegraf.conf` with no `--config-directory` and skips when Telegraf is already running. Do not edit that script. The exact argv change is in `README.md` and waits for Joe.
