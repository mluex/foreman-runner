# foreman-runner

Agent runner for [foreman](https://github.com/mluex/foreman). Single Go binary,
standard library only.

It enrolls a machine with a foreman server, then runs a daemon that reports
health, polls for tasks, verifies each task's signature, launches the coding
agent (Claude Code) inside a `tmux` session, and streams the live output back to
the server.

## Build

```sh
go build -o foreman-runner .
```

Requires Go 1.22+. `tmux` and `claude` must be on `PATH` at run time; the binary
fails loudly if either is missing.

## Quickstart

Enroll the machine with a code from the foreman web UI, then install it as a
background service (or run it in the foreground):

```sh
./foreman-runner enroll --code=ABCD-EFGH-IJ --server=https://foreman.example.com
./foreman-runner install        # background service, starts on boot
# or, in the foreground:
./foreman-runner run
```

`enroll` generates an Ed25519 keypair, exchanges the code for an API token, and
writes `~/.config/foreman/runner.json` (mode 0600). `install` copies the binary
to `~/.local/bin` and writes the service file, then prints the command to enable
it. `run` heartbeats and polls for work.

## Commands

### `enroll`

Registers the machine. Detects OS/arch, generates the keypair, and persists the
config.

| Flag         | Default              | Notes                                        |
| ------------ | -------------------- | -------------------------------------------- |
| `--code`     | –                    | Enrollment code from the web UI (required)   |
| `--server`   | –                    | foreman base URL (required)                  |
| `--name`     | hostname             | Runner name hint                             |
| `--config`   | XDG config path      | Config file location                         |
| `--insecure` | `false`              | Skip TLS verification (self-signed dev only) |
| `--force`    | `false`              | Overwrite an existing config                 |

### `run`

The daemon. Sends a signed heartbeat every `--interval` and polls
`--poll-interval` for tasks, running up to `max_tasks` of them at the same time.

Every task is a live interactive session that ends only when someone exits it,
so a serial runner would stall its queue on the first one. Tasks are supervised
in parallel instead: the runner keeps claiming while it has a free slot, and the
heartbeat keeps going while tasks run. The server enforces its own per-runner
limit as well (`max parallel tasks` on the runner card), so the effective limit
is whichever of the two is lower.

| Flag                     | Default   | Notes                                          |
| ------------------------ | --------- | ---------------------------------------------- |
| `--dir`                  | cwd       | Working directory agents run in                |
| `--interval`             | `30s`     | Heartbeat interval                             |
| `--poll-interval`        | `5s`      | Task poll interval                             |
| `--cancel-poll-interval` | `3s`      | How often the runner checks its running tasks for a web-requested cancellation (one request for all of them) |
| `--claude-bin`           | `claude`  | Agent binary name or path                      |
| `--max-tasks`            | `max_tasks` from the config, else `20` | Tasks to run at the same time |
| `--once`                 | `false`   | Send a single heartbeat and exit               |
| `--insecure`             | `false`   | Skip TLS verification (self-signed dev only)   |
| `--config`               | XDG path  | Config file location                           |

Set the limit permanently in `~/.config/foreman/runner.json`:

```json
{ "max_tasks": 5 }
```

The service runs `foreman-runner run` without flags, so the config value is what
a background service picks up; `--max-tasks` overrides it for one foreground run.

#### Sessions survive a restart

Task sessions are detached, so they outlive the runner process. On start the
runner adopts its own live `foreman-task-*` sessions again: it resumes log
streaming where it left off, keeps watching for a cancellation, and reports the
exit code when the session ends. Sessions that ended while the runner was down
are closed out from their recorded exit code on the next start.

#### Recovering from a reboot

A reboot takes the tmux sessions down with it, before the agents can write an
exit code. On the next start the runner tells that apart from a real failure:
a task it has state for whose session is gone and that left no exit code is
reported as **interrupted** (a `finish` with exit code 1 and
`"interrupted": true`, plus the Claude session id). The web UI lists
interrupted tasks per runner with "resume all" and a resume button on each
task. A server from before interrupted tasks ignores the flag and records a
failure, as it always did. If tmux cannot be asked which sessions are alive
(anything but "no server running"), nothing is reported interrupted on that
start; the tasks keep their state for the next one.

To have a trusted machine resume its interrupted tasks by itself after a
reboot, set in `~/.config/foreman/runner.json`:

```json
{ "auto_resume_interrupted": true }
```

When a start finds tasks interrupted, the runner reports them and then asks
the server to resume its interrupted tasks (`POST /api/runners/<id>/resume-interrupted`, the same action
as "resume all"); they come back as ordinary resumed claims. It is off by
default, so a reboot never starts sessions without the operator's say.

Bookkeeping lives in `task-<uuid>.state` next to each task log (default
`~/.local/state/foreman`) and is removed when the task is reported finished. A
task whose state file is gone resumes its log numbering above the last sequence
the server has, which means the output produced while the runner was down is not
backfilled.

#### Resuming an ended task

The runner picks the Claude session id itself: every fresh task starts as
`claude --session-id <uuid>` with a random v4 UUID, recorded in
`task-<uuid>.sessions` next to the task log. The runner reports the id to the
server as soon as the task runs (`POST /api/tasks/<id>/session`; a server
without that endpoint answers 404, which the runner ignores) and again with the
exit code. If Claude Code prints `Resume this session with: claude --resume
<id>` on exit, that id wins, since a resume may move to a new session. So a task
stays resumable however it ended: a crash, a kill or a reboot included.

A resumed task arrives as an ordinary claim carrying that id: the runner
verifies the original signed payload, starts `claude --resume <id>` in a new
`foreman-task-<uuid>` session (same permission mode, model and Remote Control
name, no prompt), and appends its output to the task's log.

The runner only resumes a session it recorded for that task, or that the task's
own log names, so the server cannot point a task at some other conversation on
the machine. That also means a task can only be resumed on the runner it ran
on, from the directory it ran in, and only while its files in
`~/.local/state/foreman` still exist.

### `install`

Installs the runner as a background service that starts on boot: a systemd user
unit (`~/.config/systemd/user/foreman-runner.service`) on Linux, a LaunchAgent
(`~/Library/LaunchAgents/net.mluex.foreman-runner.plist`) on macOS. It copies the
binary to `~/.local/bin/foreman-runner`, writes the service file, and prints the
command to enable it — it does not enable it for you.

The service file bakes in a `PATH` that leads with your user bin directories
(`~/.local/bin`, `~/bin`) followed by your current `PATH`. Managed services
otherwise start with a bare `PATH` and cannot find agent binaries such as
`claude`, which makes tasks fail to launch. Rerun `install` if you move an agent
binary to a directory that is not yet covered.

### `update`

Updates the runner in place. It asks the server for the latest released version
(`GET /api/runners/latest-version`), and if it differs from the running binary,
downloads the matching binary and `SHA256SUMS` through the server's `/dl` proxy,
verifies the SHA-256, atomically replaces the running binary, and restarts the
background service. The runner only ever talks to its own server.

```sh
foreman-runner update
```

| Flag           | Default   | Notes                                          |
| -------------- | --------- | ---------------------------------------------- |
| `--force`      | `false`   | Reinstall even if already on the latest version |
| `--no-restart` | `false`   | Replace the binary but do not restart the service |
| `--server`     | config    | Override the server URL from the config        |
| `--insecure`   | `false`   | Skip TLS verification (self-signed dev only)   |
| `--config`     | XDG path  | Config file location                           |

It updates the binary it runs as (`os.Executable()`), so invoke the installed
`foreman-runner` on your `PATH` — the same binary the service runs.

### `spawn`

A standalone launcher for the tmux/agent mechanism, useful for testing a machine
before enrolling it. It takes a directory and a prompt and starts an interactive
Claude Code session with log capture. Run `foreman-runner spawn -h` for flags.

### `templates`

Pulls your task templates into a directory of Markdown files and pushes edits
back, through the server's REST API (`/api/v1`) with a personal API token. It
does not need an enrolled runner. Under end-to-end encryption, titles and
prompts are opened and sealed here with your own X25519 key, so the server
never sees template plaintext and an agent can edit plain files.

```sh
foreman-runner templates pull ./templates          # one file per template
# edit, add or remove files ...
foreman-runner templates push ./templates          # dry run: prints the plan
foreman-runner templates push ./templates --apply  # makes the changes
```

One file per template: the fields as YAML front matter, the prompt as the body.

```markdown
---
id: "0193d6c2-..."
name: "Review PR"
title: "Review: the PR"
agent: "claude-code"
model: "opus"
mode: "plan"
default_runner_id: "0193..."
---
Review the open PR and be strict.
```

- `pull` names new files after the template name (`review-pr.md`) and keeps
  the file name of a template it already has a file for (matched by `id`).
- `push` matches files to templates by `id`: a file without an id is created
  (and gets its new id written back), a changed one is updated. A template
  with no file is only deleted with `--delete`. **Push is a dry run unless
  you pass `--apply`**, so nothing changes by surprise; an agent should show
  the plan before applying it.
- Only `name` is required in the front matter. Unknown keys are an error.

| Flag           | Default | Notes |
| -------------- | ------- | ----- |
| `--server`     | `$FOREMAN_SERVER`, else `server_url` from the runner config | foreman base URL |
| `--token-file` | `$FOREMAN_TOKEN`, `$FOREMAN_TOKEN_FILE`, else `~/.config/foreman/api-token` | personal API token (account -> api tokens) |
| `--key-file`   | `$FOREMAN_KEY`, `$FOREMAN_KEY_FILE`, else `~/.config/foreman/user-key.json` | your X25519 key (account -> export encryption key); only needed for sealed templates |
| `--apply`      | `false` | push only: make the changes instead of printing them |
| `--delete`     | `false` | push only: delete templates that have no file |
| `--insecure`   | `false` | skip TLS verification (self-signed dev only) |

The token and the key are never printed. Keep both files at mode `0600`, and
do not hand the key to an agent's prompt or transcript: let the agent run the
CLI, not read the key.

## How a task runs

1. `run` polls `GET /api/runners/{id}/next-task` (bearer auth) and claims
   pending tasks while it has a free slot, several per poll if the queue holds
   several.
2. It verifies the task's Ed25519 signature against the owner's public key over
   the exact stored payload bytes. On failure it posts `reject` and keeps
   polling.
3. It starts a detached `tmux` session `foreman-task-<uuid>`, arms
   `pipe-pane` log capture, then launches the agent. The prompt is not typed
   into the pane (tmux refuses input over ~16 KB): it is staged in a 0600
   `task-<uuid>.prompt` file next to the task log, which the pane shell reads
   and deletes in the same command. A prompt is passed to the agent as one
   argument, so Linux caps it at 128 KiB; a longer one is rejected with that
   reason. If the launch fails, the runner posts
   `reject` with the reason, which the task page shows.
4. A background tailer batches new log bytes every ~2s and posts them to
   `/api/tasks/{id}/logs` with a per-task monotonic `seq` (the server dedups on
   `(task, seq)`).
5. When the agent exits, the runner flushes the remaining log output, then posts
   `/api/tasks/{id}/finish` with the exit code.

Steps 3-5 run per task in their own goroutine, so several tasks progress at once
and neither the poll loop nor the heartbeat waits on any of them.

While tasks run, one shared poll asks `POST /api/runners/{id}/task-states`
every `--cancel-poll-interval` for the status and cancel flag of all of them at
once (past 100 tasks it asks for all of the runner's tasks in flight instead of
listing them), and shuts down the session of any task cancelled from the web UI. Against
a server without that endpoint (404/405) it falls back to one
`GET /api/tasks/{id}/status` per running task.

When the server throttles (429) or fails (5xx), the heartbeat, the task poll
and the cancel poll each back off exponentially with jitter, honouring
`Retry-After`, and go back to their normal pace on the first success. Each
backoff window is logged once, with the status line only (not the HTML error
page shared hosting sends).

Heartbeat, task-states, reject, finish, and log requests are signed with the runner's Ed25519
key and carry a timestamp; the server enforces a 60s freshness window.

## Interactive launch gates (verified end-to-end)

An interactive Claude Code launch has gates that each wait for keyboard input
and would stall an unattended runner. What actually happens, tested against
`claude` v2.1.216:

1. **Workspace trust dialog** — "Is this a project you trust?", shown the first
   time claude opens a directory. Stored per directory in `~/.claude.json` under
   `projects.<dir>.hasTrustDialogAccepted`. The runner pre-accepts it for the
   working directory before launch.
2. **`--dangerously-skip-permissions` is a trap here.** It does **not** skip the
   trust dialog, and it adds its *own* one-time "Bypass Permissions mode"
   acceptance dialog that also waits for input. So it makes unattended launches
   worse, not better.
3. **`--permission-mode` is the answer.** With trust pre-seeded and a
   non-interactive permission mode, claude boots straight into a live session
   with no gate. `/remote-control` then activates and prints a
   `claude.ai/code/session_...` link — the run is controllable from Claude Web
   and mobile.

The launch is interactive on purpose (not `claude -p`): `/remote-control` needs
a live, running session, whereas `-p` prints and exits. This matches the foreman
trust model: runners execute with the trust of the operator who deployed them.

## Config file

`~/.config/foreman/runner.json` (honoring `XDG_CONFIG_HOME`), mode 0600:

```json
{
  "runner_id": "...",
  "runner_privkey": "base64 Ed25519 private key",
  "api_token": "...",
  "user_pubkey": "base64 Ed25519 public key",
  "server_url": "https://foreman.example.com",
  "os": "linux",
  "arch": "amd64"
}
```

The owner public key is refreshed from each heartbeat response, so operator key
rotations are picked up automatically.
