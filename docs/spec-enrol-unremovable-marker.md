# Spec: an agent state file that can't be removed doesn't stop the enrol

DD g13w (DEF-20261214-install-sh-enrol-an-unremovable-marker-o-g13w). Tier 3: installer (`packaging/install.sh`). Builds on bot-agent PR 46 (DD zu3x), which adds `forget_hello_marker`. The branch starts from PR 46's, and the code waits for PR 46 to merge. Status: approved by Joe on 2026-12-14 (decision card, "Approve both"), built in the same PR.

## Problem

`install.sh` runs under `set -eu`. After `bot-agent init` writes the new credential, enrol runs `rm -f` on two files in the agent's state directory, which the bot-agent user owns: the enrol request state (`enroll-pending.json`, approval enrol) and, with PR 46, the hello marker `last_hello` (both enrol paths). If either name is a directory, `rm -f` fails and the script exits at that point. The credential is written, but daemon-reload, the agent start and the runner socket never run, and the person sees only `rm: cannot remove …: Is a directory`.

Only the bot-agent user or root can make that state, so this is about robustness, not privilege. Root only unlinks a fixed name and never follows a link.

## Change

1. A helper, `drop_agent_file PATH LABEL`, runs `rm -f -- PATH`. On failure it prints `note: could not remove <LABEL> (<host path>); remove it by hand` and returns 0. The host path is the installer's own value, built from a validated state directory. Nothing from the file is printed.
2. The three unchecked removals after init use it:
   - the enrol request state before the wait (`do_enroll_approve`);
   - `forget_hello_marker` (both paths);
   - the state file on the `unsupported` / `rejected` path, which then fails as today with its own message.
3. Going on is safe. A directory at the state path can't be read as a pending state, so the wait times out with the usual "no answer from the server yet" message. A directory at the marker path is already ignored by `check` (it reads only a regular file) and by the helper (it only `Lstat`s a regular file).

No other removal changes: the installer's own files keep failing hard.

## Tests (packaging, as a non-root user with the installer test mode)

- A directory at `last_hello`: join-token enrol and approval enrol both finish with the note printed (`summary: enrolled`, or the approval link).
- A directory at the enrol request state: approval enrol prints the note and goes on to the wait.
- The existing enrol tests pass unchanged.
- `go test -count=1 ./packaging/`, and the linux amd64 and arm64 builds.

## Rollback

Revert the PR: enrol goes back to stopping at the failed `rm`.

## Recommendation

Approve. It is a few lines, follows what `check` already does with a marker that isn't a regular file, and turns a silent half-enrol into a finished enrol with one line saying what to clean up.
