# Forks

A fork is an isolated copy of a running Docker Compose project: its code, services, data and config. Use one to give an agent task or an experiment its own stack with real local data, then throw it away. Nothing a fork does reaches the project it came from.

```sh
cd ~/shop                        # a git repository whose compose stack is running
bort fork --name try-checkout    # worktree, captured data, isolated stack
bort forks --json                # URLs and connection details
bort rebuild try-checkout web    # run new code in the fork on the same data
bort discard try-checkout        # remove it, keeping unpushed work
```

Fork commands run on macOS and Linux with Docker 28 or later. They use your current Docker context, as long as it points at a local `unix://` socket, so OrbStack, Docker Desktop, colima and rootless Docker all qualify; so far only OrbStack is tested.

## What a fork copies

| Part | What the fork gets |
| --- | --- |
| Code | From the main checkout, Bort creates a worktree on branch `bort/<name>` from `HEAD` outside the repository. From a linked Git worktree, Bort uses that worktree as it is, including uncommitted edits. |
| Definition | The project's own compose files, rendered from the worktree. Services with a `build` section are built from the worktree; other images are pinned to the ones running. |
| Data | Every Postgres and Redis service and every named volume, captured at the same moment. A Postgres service is copied as a whole server: every database, role, owner and grant. |
| Network | None. The fork runs on an internal network with no route to the host, to ports the host publishes, or to the internet. |

Bort builds every service that has a `build` section, because Compose does not record which code an image came from. Docker's build cache keeps unchanged ones quick. It also builds any service whose image another build starts or copies from, even one the fork does not run, so the fork does not mix new code with an old base. A warning names a build where that is not possible: one with a stage named like that image, one whose Dockerfile Bort cannot read or follow, and two images built from each other. Building on another service's image needs Docker Compose 2.34 or later and BuildKit, Docker's default builder. A `build.ssh` entry that names a key file needs Compose 5.8. The images are named `bort-fork-<name>:<service>`, so the source's tags never move, and `bort discard` removes them. Builds run before the capture, so a broken build fails with `build_failed` and never pauses the project. If containers of the project start, stop or are replaced while Bort builds or waits for another capture, the fork fails with `source_changed`; run it again. Unlike the running fork, a build has network access.

If you already have a linked worktree, run `bort fork --name try-checkout` there. Bort looks for the running stack in the main checkout and builds from your worktree. It fills in missing untracked or ignored files such as `.env` and a service's `env_file` without replacing local files. Tracked files must exist in the worktree. If a required env file is missing, the error names it. Bort skips `node_modules` and refuses to borrow a worktree managed by another fork.

Writable bind mounts such as `.:/app` let containers edit files in that worktree directly. Forks sharing the worktree see those edits. Use trusted projects and keep bind paths stable while Docker starts the containers. Discard leaves both the edits and the files Bort copied in place.

In a linked worktree, `--state empty` refuses writable binds on Postgres and Redis services. Use a named volume so the store starts fresh. When recent captures use different Compose files or env files, select one with `--state capture:<id>`. Bort refuses a capture missing a required store or named volume. Take a new capture if an older one lacks Redis settings. Automatic selection skips older captures without a source directory.

A new worktree holds only committed files, plus the ones Bort copies: the project's `.env`, files the project was started with through `--env-file`, bind mounts, build secrets and SSH keys for builds. A bind-mounted directory is copied only if git tracks nothing in it. Other uncommitted or ignored files, such as a prebuilt `dist` or a `.env` in a subdirectory, are missing from the build. A Dockerfile that copies one by name (`COPY dist /app`) fails. One that copies the whole directory (`COPY . .`) builds an image without it, and Bort does not warn. While the project runs, `--no-build` runs its images instead. A build context outside the repository is read where it is; if it contains the repository, the build uses your checkout and a warning says so. A warning names each service that `compose` builds but the fork runs from an older image: with `--no-build`, outside a git repository, and for a Postgres or Redis with its own Dockerfile, whose data needs the source's image.

Postgres is dumped from an exported snapshot and Redis is saved with `BGSAVE`. Volumes are copied twice: once while the stack runs, then again while the other services are paused for a moment, so rows never point at files the copy does not have. The second copy finds changed files by size and modification time, so it can miss a same-size change that left the time as it was, such as a recent write through a memory-mapped file or one on a file system that stores whole seconds. The pause is reported as `freezeMs` and is limited by `--max-freeze` (10 s by default). If Bort is killed during the pause, a watchdog process resumes the paused containers. If the watchdog is killed too, the next fork command resumes them.

Bort compares the roles, databases, settings, and the owners and grants of schemas, tables and routines with the original, and fails with `copy_incomplete`, naming what differs. It does not compare grants on the functions that a range type creates. It refuses a server before pausing anything when:

- `POSTGRES_USER` is not a superuser, because it cannot read every role and database;
- it is older than Postgres 11, or runs 16 or later and was first set up with a user other than `POSTGRES_USER`;
- a database accepts no connections, the server has tablespaces of its own, or the built-in ones have grants or settings;
- `ALTER SYSTEM` or `ALTER ROLE ALL` changed a setting; move it to the service's `command` in the compose file and reset it;
- an extension belongs to another role, or is not at the version the image installs, because Postgres's dumps record neither;
- fewer connections are free, besides those Postgres reserves, than twice the number of databases plus two, because the capture holds one per database;
- the databases together have more tables than half the server's lock table holds (`max_locks_per_transaction` × `max_connections`), because the capture locks them all.

While a capture reads Postgres, a statement that locks a whole table, such as `ALTER TABLE` or `TRUNCATE`, waits for it, and other queries on that table wait behind that statement. After about three seconds the capture stops with `capture_lock_timeout` and lets it through; fork again once it is done. `CREATE DATABASE` and `DROP DATABASE` can fail with "is being accessed by other users" while a capture runs.

Bort does not copy or detect replication slots, or edits to `postgresql.conf` and `pg_hba.conf` inside the data volume. A fork starts with the image's own files plus the options in your compose file.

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
| `auto` (default) | Capture the running project, or reuse a capture younger than `--max-capture-age` (10 minutes for workspaces) if it has the data of every running service and Postgres and Redis still run the same images. With no running project or recent capture, Bort starts empty from the main checkout and fails with `no_running_stack` in a linked worktree. Pass `--state empty` to start there without data. An incomplete Postgres capture can stop either fork with `capture_incomplete`. |
| `live` | Capture the running project; fail with `no_running_stack` if it is not running. |
| `capture:<id>` | Clone that capture. `bort captures` lists them. |
| `empty` | Fresh volumes, initialized by the images. |

When several forks of one project start together, one captures and the others wait and join it. A fork that waits longer than `--wait-timeout` exits with code 75 and the error code `capture_busy`. `bort fork`, `bort rebuild` and `bort discard` also exit with 75, and the error code `fork_busy`, while another command is creating, rebuilding or discarding a fork of that name.

## Trying another image

Use `--image service=image` to replace a service in the fork without editing Compose. For example, to try Postgres 18 on a copy of a running `db` service:

```sh
docker pull postgres:18-alpine
bort fork --name try-pg18 --state live --image db=postgres:18-alpine
```

Repeat `--image` for other services. Bort looks up each image locally and pins its ID before capture. The replacement takes precedence over the service's build and `--no-build`. Other services still build as usual, and `bort rebuild` keeps the replacement in place. Bort refuses a different Redis image when copying Redis data.

When the Postgres image ID or data directory changes, Bort restores the saved roles and database dumps into a fresh fork volume, then checks the copy against the capture. This also applies to `--state capture:<id>` if the running stack has changed since capture. The restore takes longer than copying the prepared volume. If an older capture lacks the data directory or inventory, take a new one with `--state live --max-capture-age 0`.

Bort refuses a restore if the capture includes logins with MD5 passwords and the new server has SCRAM host rules. Those logins may no longer work. Migrate their passwords to SCRAM before taking a new capture. If an interrupted fork shows `unverified`, discard it and retry.

## Rebuilding

`bort rebuild <name> <service>` builds a service again from the fork's worktree, including uncommitted changes there, and restarts it on the data the fork already has. It also builds the services that service's build starts from or copies, and every service built from those. Bort restarts each service whose images differ from the ones it last started on, together with any service that shares its network, IPC or PID namespace or takes its volumes. Volumes and the other containers stay as they are. A failed build ends with `build_failed`, and the fork keeps running its current images. A failed restart ends with `restart_failed`; the new images are built, and running the same command again restarts those services, even if you changed the code back in the meantime. Bort removes the replaced images once no tag or container uses them, or else when you discard the fork.

A rebuild uses the build definitions the fork was made with. It reads Dockerfiles and build contexts again, but not the compose files, so a change to a `build` section or an inline Dockerfile needs a new fork. So does a Dockerfile that starts building from another service's image only after the fork was made: the rebuild would use the source's image, not the fork's. A build context outside the worktree, which `bort fork` warns about, is read as it is when you rebuild. Only services the fork built can be rebuilt: not a stack fork, a fork made with `--no-build`, or a Postgres or Redis that runs the source's image. A fork made by an earlier version of Bort fails with `fork_too_old`.

A rebuild restarts only the services that use new images. If the fork's other containers stopped, for example after Docker restarted, they stay stopped.

## Discarding

`bort discard <name>` removes the fork's containers, volumes and networks by label, the images built for it by name, and the older images a rebuild replaced. It always keeps a pre-existing worktree and its branch, even with `--force-worktree`.

For a worktree Bort created, discard deletes the worktree and branch only when they hold no unique work: no uncommitted changes besides the copied files, no commits that no other branch or remote has, and no worktree lock. Otherwise it keeps them and says why; `--force-worktree` deletes them anyway. A capture is removed with its last fork, and `bort captures prune` removes any other capture no fork uses. It only removes captures recorded in its own state directory, because another one on the same Docker engine may still be using the rest.

A state directory that was deleted leaves its captures behind. `bort captures prune --orphans` lists the captures that neither your state directory nor the one that made them records, and removes nothing. The list can include captures that are still in use, because a state directory may have moved, be on a disk that is not mounted, or be inside another container that shares the Docker engine. An `unknown` maker means that an older Bort made the capture, so Bort could not look for its record.

Remove the ones you know are unused by naming them: `bort captures prune --orphans <id>...`. Bort keeps a capture that a fork uses until you discard the fork. It also keeps one whose record it is not allowed to read; prune that one as the user who made it, or, once you know nothing uses it, remove any containers with the label `bort.capture=<id>` and run `docker volume rm $(docker volume ls -q --filter label=bort.capture=<id>)`.

## Output for scripts and agents

`fork`, `forks`, `rebuild`, `discard` and `captures` accept `--json` (an alias for `--format json`). Stdout then carries one JSON document; a failure is `{"error": {"code": ..., "message": ...}}`. `captures prune` returns `removed`, a list of capture IDs. If it failed to remove some, or kept one you named with `--orphans`, the document has `removed` next to `error`, whose code is then `prune_incomplete`. A plain prune skips captures that are in use without reporting them. A prune that could not start has another code. `captures prune --orphans` without IDs returns `orphans`, each with its `id`, its `owner` if known, and `blocked` if Bort would refuse to remove it. `rebuild` returns `built` and `restarted`, the services it built and the ones it gave new containers; with `restart_failed`, the document also has `built`. `discard` sets `captureError` when it could not check or remove the fork's capture. Progress goes to stderr as one JSON object per line, with `event` set to `phase`, `waiting`, `joined` or `cloning`.

Records live in `$BORT_STATE_DIR`, or by default `~/Library/Application Support/bort` on macOS and `${XDG_STATE_HOME:-~/.local/state}/bort` on Linux, under one directory per Docker engine.
