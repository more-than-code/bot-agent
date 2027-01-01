# Spec: delete logs after a set number of days (api-v1 v1.153, agent-protocol v1.44)

**Status:** Rev 1, approved by Joe on 2026-12-31 ("Yes, per project, off by default"). Built; "As built" below has the details the plan left open.
**Item:** Defect Drainer DEF-20261231-delete-logs-after-a-set-number-of-days-o-waq5 (requirement, P2).
**Tier:** 3 (root helper, API, migration 0092, agent protocol). Two pull requests: bot-agent and bot-control-plane.

## Goal

A product can truthfully say "our logs are deleted after 30 days". Today no log has an age limit:

| Where | Limit today |
|---|---|
| Container logs on a server | Size only: 3 files of 10 MB by default. A quiet app may keep lines for many months. |
| Lines saved at each deploy, rollback and automatic restart (at most 50, in Deploybot's database) | None. They go with the entry or the server. |

## Proposal

**One setting per project: "Delete logs after … days".** The promise belongs to a product, and several products share a server.

| | Value |
|---|---|
| Default | Off: logs are limited by size only, as today |
| Allowed | 7 to 365 days |
| Second field | The hour for the pause below. Default 3 AM in the time zone of the person who sets it. |
| Who | Project owners and admins, in the project's settings. An AI agent may propose it as a plan that the person confirms. A protected project needs its unlock. |

It is off by default because it can pause an app (below), and nobody should get that without asking. After the release we propose 30 days for Briefed, Tutored, Ops Console and Shared Database.

**The lines saved at deploys: 30 days for every project**, or fewer when the project's own setting is lower. This pauses nothing. It is a server setting ("Saved deploy lines are kept", 7 to 365 days) on the Server settings page. The deploy itself, its result and its reason stay in the history.

## How the logs on a server are deleted

Docker can't delete log lines by age, and its documentation says that other programs should leave its log files alone. Docker does delete a log with its container. So once a day, at the project's hour, the agent looks at the oldest line of each container of the project. If that line would pass the limit within two days:

| Container | What happens |
|---|---|
| Running app or database | Made new with the same image, settings, files and volumes, and an empty log |
| Old container kept for a rollback | Deleted. A rollback still works: it downloads the image again. |
| Finished job | Deleted. Its result stays in the deploy history. |

**The cost: a short pause.** The app stops and starts, as in a restart: usually a few seconds, up to 30 more if it is slow to stop. This happens about once in 28 days, and only to an app that was not deployed in that time and still has an old line. A busy app's lines go by size first. When Shared Database is made new, every app that uses it pauses with it.

All lines of that container go at once, the newest ones too. The last 50 are saved in the deploy history first, as at an automatic restart, and follow the limit there.

**The web server** is shared by all sites on a server, so it follows the shortest limit among the projects with a live address there. Its pause touches every site on that server.

**If it fails:** the new container must become healthy, as after a deploy. If not, the old one comes back with its log, the agent tries again the next day, and the problem appears in the console's bell. Two days of margin leave room for one more try.

## Changes

- **bot-agent:** a helper verb `container_renew` that makes an owned container new from its own Docker settings, under the entry's lock, with the same steps back as a rollback. Secret values stay inside the helper. The request names only the project and the entry; the helper checks the policy again as at a restart. The daily check runs in the agent, so it works while the API is away. The same exists for the edge. No `runner.toml` key and no installer change.
- **Agent protocol v1.44:** `config` gains the limit and hour per project and the edge's limit. An older agent ignores them; the console then says that the server needs an upgrade before the limit counts.
- **API v1.153, migration 0092:** the two fields on the project; the server setting in `api/internal/limits`; an hourly job that empties saved lines past their limit.
- **Console and MCP:** the setting with one sentence on the pause, in all three languages; the project's page says from when the limit holds on each server.
- **Docs:** what is deleted, what is not, and a sentence a product can use in its privacy policy.

## Not included

- Logs outside Docker: programs run by systemd, the server's own journal, and a Caddy set up by hand.
- What an app or a database writes into its own files or tables, and backups.
- Logs of services in front of the server, such as Cloudflare.

## Alternatives

- **A setting per server:** simpler, but one product's promise would then pause the others' apps, and a move to another server would lose it silently.
- **Cut Docker's log files in place:** no pause, but against Docker's documentation, and it can damage the log.
- **Send container logs to the server's journal, which has an age limit:** one limit and one size for everything on the server, a noisy app would push out the others' lines, and some systems copy the journal into further files.
- **On for everybody, 30 days:** a stronger default, but it would pause apps whose owners never asked.

## Done when

- Tests: a container is made new with equal settings, files, volumes, networks and secrets; a failed start brings the old one back; kept and finished containers go at the limit; a container with only young lines is left alone; the API away, a restart of the agent, and a deploy at the same moment.
- On a real Docker: a container with an old line is made new, and the old line is gone from the disk.
- Saved deploy lines past their limit are gone, and the history row stays.
- On apps-syd1 with a limit of 30 days, no container log holds a line older than 30 days, checked once after the first renewal.

## Rollback

Turning the setting off stops it at once. An older agent or API ignores the new fields. The migration only adds columns. Deleted lines can't be brought back.

## As built

- **Stopped apps.** A container that was stopped on purpose is made new without a start. A container that does not run and has no restart policy counts as a finished job, also when its entry is a service set to never restart; the next deploy brings it back.
- **A job that still runs** is left alone, because a new container would start it again from the beginning. The check looks again within the hour, then reports the job as busy; the container goes at the first check after the job ends. A running service set to never restart looks the same to the agent and is left alone too: its log goes with the next deploy.
- **The last lines in the deploy history** go by their own age, not by the day they were saved: the agent tells the server how old the oldest of them is.
- **Health.** The new container has 10 minutes to become healthy. Without a health check of any kind it must run steadily for 30 seconds.
- **A deploy at the same moment** goes first, or waits for the renewal. An entry that is busy is looked at again within the hour.
- **`max_containers`** does not count during a renewal: the entry ends with as many containers as it had.
- **Volumes that an image declares itself** (Docker gives them a random name) are kept with their data. From then on such a volume has a name for Docker, so it stays on the disk when a later deploy replaces the container.
- **Values from the host's own environment file** stay as they were when the container was made; a deploy reads the file again.
- **The edge** has no deploy history, so its last lines are not saved.
- **The hour** that a clock change skips is a day without a check. The two days of margin cover it.
