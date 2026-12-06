# Forks

A fork is an isolated copy of a running Docker Compose project: its code, services, data and config. Use one to give an agent task or an experiment its own stack with real local data, then throw it away. Nothing a fork does reaches the project it came from.

```sh
cd ~/shop                        # a git repository whose compose stack is running
bort fork --name try-checkout    # worktree, captured data, isolated stack
bort forks --json                # URLs and connection details
bort discard try-checkout        # remove it, keeping unpushed work
```

Fork commands run on macOS and Linux with Docker 28 or later. They use your current Docker context, as long as it points at a local `unix://` socket, so OrbStack, Docker Desktop, colima and rootless Docker all qualify; so far only OrbStack is tested.

## What a fork copies

| Part | What the fork gets |
| --- | --- |
| Code | In a git repository, a new worktree on branch `bort/<name>`, checked out from `HEAD` outside the repository. Files git ignores that the stack needs, such as `.env`, are copied in. Uncommitted changes in your checkout are not carried over. |
| Definition | The project's own compose files, rendered from the worktree. Running images are pinned by image ID. |
| Data | Every Postgres and Redis service and every named volume, captured at the same moment. |
| Network | None. The fork runs on an internal network with no route to the host, to ports the host publishes, or to the internet. |

Postgres is dumped from an exported snapshot and Redis is saved with `BGSAVE`. Volumes are copied twice: once while the stack runs, then again while the other services are paused for a moment, so rows never point at files the copy does not have. The pause is reported as `freezeMs` and is limited by `--max-freeze` (10 s by default). If Bort is killed during the pause, a watchdog process resumes the paused containers.

A capture is prepared once and cloned for each fork, so several forks of one project share one capture. Release 1 clones by full copy: each fork takes about as much disk as the captured data, and Bort prints the size before cloning.

Other databases, such as MySQL or MongoDB, are refused for now. So are writable bind mounts outside the repository, the Docker socket, and `network_mode: host`.

## Reaching a fork

Each fork has its own Traefik on loopback ports that Docker picks. A service that published a port gets `http://<service>.<fork>.localhost:<port>`, and each Postgres gets a TCP port. Browsers resolve `*.localhost` to your machine; other clients should use the `connect` details from `bort forks --json`:

```json
{"name": "web", "url": "http://web.try-checkout.localhost:49213",
 "connect": {"host": "127.0.0.1", "port": 49213, "hostHeader": "web.try-checkout.localhost"}}
```

Passwords are never printed. Forks keep the source's credentials.

## Where state comes from

`--state` chooses the data a fork starts with, and the output always says which one it got:

| `--state` | Data |
| --- | --- |
| `auto` (default) | Capture the running project, or reuse a capture younger than `--max-capture-age` (10 minutes for workspaces). With no running project, reuse such a capture or start empty. |
| `live` | Capture the running project; fail with `no_running_stack` if it is not running. |
| `capture:<id>` | Clone that capture. `bort captures` lists them. |
| `empty` | Fresh volumes, initialized by the images. |

When several forks of one project start together, one captures and the others wait and join it. A fork that waits longer than `--wait-timeout` exits with code 75 and the error code `capture_busy`.

## Discarding

`bort discard <name>` removes the fork's containers, volumes and networks by label. It deletes the worktree and branch only when they hold nothing that exists elsewhere: no uncommitted changes besides the copied files, no commits that no other branch or remote has, and no worktree lock. Otherwise it keeps them and says why; `--force-worktree` deletes them anyway. A capture is removed with its last fork, and `bort captures prune` removes any capture no fork uses.

## Output for scripts and agents

`fork`, `forks`, `discard` and `captures` accept `--json` (an alias for `--format json`). Stdout then carries one JSON document; a failure is `{"error": {"code": ..., "message": ...}}`. Progress goes to stderr as one JSON object per line, with `event` set to `phase`, `waiting`, `joined` or `cloning`.

Records live in `$BORT_STATE_DIR`, or by default `~/Library/Application Support/bort` on macOS and `${XDG_STATE_HOME:-~/.local/state}/bort` on Linux, under one directory per Docker engine.
