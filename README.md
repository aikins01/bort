# bort

<p align="center">
  <strong>move self-hosted apps between platforms without gambling on traffic, secrets, or data.</strong>
  <br />
  Coolify → Dokploy, plus stateless Dokploy → Coolify on the same VPS.
  <br />
  <a href="#supported-path">Supported path</a>
  ·
  <a href="#quick-start">Quick start</a>
  ·
  <a href="#safety-model">Safety</a>
  ·
  <a href="#documentation">Documentation</a>
  ·
  <a href="#roadmap">Roadmap</a>
</p>

## About

Bort is a guided migration tool for people running their own app platform on a
VPS. It checks what is actually running, explains what needs attention, prepares
Dokploy, moves named volumes and Postgres dumps into Bort-owned volumes before
the target deploys, switches web traffic, and requires an explicit command
before each destructive step.

Bort organizes the migration by app rather than exposing a wall of Docker
details. It shows what is ready, provides copy-paste fixes, saves your answers,
and tells you what to do next. Discovery and planning only preview app changes.
If Dokploy is not prepared, the `migrate --live` preflight can offer to install
it before application migration begins. Bort explains the server changes and
asks first. Creating target apps, transferring persistent state, and moving
traffic begin only when you explicitly run the live command.

## Supported path

The current product path is **Coolify → Dokploy on the same Linux VPS**.
Stateless apps can also move from Dokploy to Coolify on the same VPS; see
[Preview a Dokploy → Coolify migration](#preview-a-dokploy--coolify-migration) below.

| Capability | Status |
| --- | --- |
| Guided Coolify → Dokploy planning | Implemented |
| Explicit live apply and resume | Implemented |
| Accepting Dokploy and stopping source containers (sources without an orchestrator) | Implemented |
| Accepting Dokploy for a Coolify source | Manual source retirement, then recorded with the exact `bort recover-authority --run <run> --authority target --source-retired --confirm '...'` command Bort prints |
| Safe Dokploy database cleanup and separately confirmed source removal | Implemented |
| Stateless traffic rollback | Implemented (`bort rollback --live`) |
| Stateful live apply (named volumes and Postgres dump/restore) | Implemented; state is staged into Bort-owned volumes before the target deploys |
| Bind-mount transfer for stateful apps | Not implemented; same-host bind mounts that keep their paths need no transfer |
| Automatic stateful rollback | Not available; manual authority recovery is required |
| Dokploy → Coolify discovery and dry-run planning | Implemented |
| Stateless Dokploy → Coolify maintenance-mode migration | Explicit live apply, resume, acceptance and rollback on the same host |
| Stateful Dokploy → Coolify or cross-server migration | Not implemented |

Bort publishes macOS, Linux, and Windows binaries, but a complete same-VPS move
depends on Linux, Docker, and access to protected host files. Use the non-Linux
builds to inspect migration files and help develop Bort, not to run a production
migration.

Today Bort can:

- discover local Coolify Docker state, local Docker, the Coolify API, or an
  existing manifest;
- export private application bundles containing Compose/image details,
  environment values, routes, storage, Docker networks, and source-control
  details;
- record missing environment values and how each database or storage service
  should be moved;
- prepare Dokploy projects and compose applications before explicit live apply;
- copy named volumes and Postgres dumps into Bort-owned staging volumes during
  live apply, before the target deploys, and identify the state that must be
  migrated outside Bort, such as bind-mount copies;
- switch web traffic during explicit live apply, save progress for retries, and
  store rollback instructions;
- execute a reviewed stateless rollback (`bort rollback --live`) to return web
  traffic to the source;
- accept the target only after successful live apply;
- list leftovers, remove only eligible unused records from Dokploy, and
  separately remove eligible source containers and networks after confirmation.

See the [migration guide](docs/migration-guide.md#current-workload-coverage) for
the workload-level coverage and limitations.

### Preview a Dokploy → Coolify migration

Run discovery on the Dokploy host with local Docker access. Provide
`BORT_DOKPLOY_URL` and `BORT_DOKPLOY_TOKEN` through your environment; the URL must
use HTTPS or loopback HTTP. The scanner reads the API-visible organization and
correlates ordinary Compose resources with local container labels. It does not
change either platform or verify that the token can see every resource on the host.

```sh
bort scan --source dokploy --output dokploy-manifest.json
bort plan --manifest dokploy-manifest.json --target coolify
```

For a saved import preview, capture private Compose and environment values:

```sh
bort migrate --source dokploy --target coolify --run reverse-preview
bort status --run reverse-preview
```

To migrate one stateless app without including stateful neighbors, add
`--app <app-name-or-source-id>` to `bort migrate --source dokploy --target coolify`.
A name that matches more than one resource is refused; use its source ID. The
saved run keeps that selection when refreshing discovery. Switching routes stops
`dokploy-traefik` for the whole host, so an app with domains can move alone only
when no other local Dokploy app is routed, by Dokploy domains or by `traefik`
labels in its Compose. A Compose that Bort cannot read, such as one stored in a
Git repository, counts as routed. Native Dokploy applications always count, because
discovery does not read their domains. Remove or relocate routed resources that a
stateless import cannot carry, such as native or stateful ones, before moving
routes.

This command writes a private local inventory and bundle under `.bort`; it does
not create Coolify resources. To inspect an exported bundle separately, use
`bort prepare --bundle <bundle-directory> --target coolify --format json`.
Manual scan/export workflows need `--include-env-values` on both commands to
retain raw Compose and dotenv contents. These files can contain secrets; do not
publish them. Redacted exports omit raw Dokploy Compose rather than attempting
to find every possible inline secret.

Live reverse migration supports ordinary, local, raw Compose applications with
prebuilt images and no mounted storage or databases. Swarm stacks, native Dokploy
resources, remote servers, incomplete runtime evidence, external networks,
environment values that start with `$` or name `$SERVICE_` variables and labels
containing `$` (Coolify rewrites them), Compose that routes itself with `traefik`
labels, and unsupported Compose or routing transformations remain blocked. No volumes are
copied. Saved forward-migration environment and data decisions are not applied
to reverse runs. The no-argument wizard still starts Coolify → Dokploy.

The dry run of `bort migrate --source dokploy --target coolify` compares each running source container's environment
with resolved target Compose, without the invoking shell's variables. Differences
in values or variable presence refuse the run before source pause. Errors identify
the service and variable, never their values. After deployment, Bort checks the
real target containers again; an environment mismatch fails verification and
automatically rolls back. An interrupted rollback remains resumable with
`bort rollback --live`.

The plan lists environment exclusions by service and exact variable name:
- Image defaults are excluded only when the value matches the inspected image's
  default and Compose does not explicitly set or unset that variable. An authored
  `HOME` or `PATH` is checked, not excluded by name.
- Coolify additions are excluded only when absent from both source and authored
  Compose: `COOLIFY_RESOURCE_UUID`, `COOLIFY_CONTAINER_NAME`, `COOLIFY_FQDN`,
  `COOLIFY_URL`, `COOLIFY_APP_NAME`, `COOLIFY_PROJECT_NAME`,
  `COOLIFY_ENVIRONMENT_NAME`, and `COOLIFY_SERVER_IP`.
- The same rule applies to exact `SERVICE_NAME_<NAME>` keys generated from the
  reviewed Compose service names, uppercased with dots and hyphens replaced by
  underscores. Other `COOLIFY_` or `SERVICE_NAME_` variables are not excluded.

For a reviewed stateless run, install Coolify on the same Docker host and select
its destination using `BORT_COOLIFY_URL`, `BORT_COOLIFY_TOKEN`,
`BORT_COOLIFY_PROJECT_UUID`, `BORT_COOLIFY_ENVIRONMENT`,
`BORT_COOLIFY_SERVER_UUID`, and `BORT_COOLIFY_DESTINATION_UUID`. The token needs
read, write, deploy and `read:sensitive` access. When the selected server is
Coolify's own host, `BORT_COOLIFY_URL` must reach the local instance through the
port its `coolify` container publishes (default `http://localhost:8000`); a
tunnel to Coolify on another host is refused. Both platforms' standard proxies
must already exist when migrating routes; Bort switches their traffic ownership.

Before live apply, stop external deployment automation and wait for Dokploy
deployments and scheduled commands to finish. Record its desired replica count,
then run `docker service scale dokploy=0`. Bort verifies zero replicas and drained
controller tasks before mutating workloads. Stopping one controller container is
insufficient: Swarm replaces it. This path currently requires Dokploy v0.30.10
with image index digest
`sha256:417cb052bed87c95ab43276888329da261f360c043bb81cd4afd7a2df66c4be7`.
Pausing the controller affects deployment control for every app on the host.

Run `bort migrate --live --run reverse-preview` after resolving the reported
review requirements. Bort creates an undeployed Coolify service, records and
pauses the selected source containers, deploys the target, verifies its local
runtime, and switches and probes reviewed routes. Repeating the command resumes
recorded work without creating a second target. Unknown API mutation outcomes
require manual inspection rather than automatic replay.

Use `bort commit --apply --run reverse-preview` to accept the verified target and
leave source containers stopped with `restart=no`. Keep Dokploy stopped until
the migrated definitions are removed before re-enabling its controller.
Alternatively, `bort rollback --live --run reverse-preview` stops the target,
resumes only source containers Bort recorded as stopped, and restores source
traffic. Rollback first checks which proxy holds the routes and refuses if it
cannot tell. If a source container cannot resume or fails its health check
while `coolify-proxy` holds the routes, Bort pauses the source again and starts
the target, so the app keeps serving from Coolify; rerun rollback after fixing
the source, or accept with `commit --apply` once live apply has succeeded. If
the routes had not moved yet, the resumed sources keep running and the target
stays stopped. If a target fails to stop, its stop may still be queued in
Coolify, so Bort stops there for you to check which side serves. Controller restoration remains the operator's
responsibility.

This is trusted-operator maintenance, not a complete fence against host jobs,
remote Docker clients, or previously accepted operations. Keep other deployment
and proxy automation idle throughout.

If resources share a display name, discovery keeps their distinct source IDs,
but combined run planning refuses the ambiguous names. Select one resource with
`bort migrate --source dokploy --target coolify --app <source-id> --run reverse-preview`.
Imported bundles remain preview-only; live apply requires a run created by local
source discovery.

## Before you begin

Use a fresh VM or restorable snapshot while evaluating Bort. Do not test source
purge on a host containing data you intend to keep.

Follow two state-management rules during the migration:

1. Run every command from the **same working directory**. Bort stores its
   workspace under `.bort` relative to that directory.
2. Use the **same OS user** throughout the migration. If the first command
   uses `sudo`, keep using `sudo`; if the first command does not, do not add it
   later. Bort also stores its host-wide operation lock and durable Dokploy
   traffic owner under `/var/lib/bort`.

Bort keeps these directories and files private. `.bort` contains target
credentials and application configuration; `/var/lib/bort` binds shared
Dokploy traffic to one migration run. Preserve both, including the original
Dokploy credential, through any `cleanup --apply` you intend to run. Do not
commit or publish either directory.

Read the [prerequisites and recovery guidance](docs/migration-guide.md) before a
live migration. In particular, review how `bort rollback --live` works before you
need it.

For a Dokploy install, prepare an absolute authentication-secret escrow path on
encrypted or off-host storage, inside a mode-0700 directory owned by root or
the invoking sudo user. No directory in the path may be a symbolic link. Every
parent must be owned by root or that user; a parent writable by group or others
must have the sticky bit set. Pass the path as `--auth-secret-backup` or as
`sudo BORT_DOKPLOY_AUTH_SECRET_BACKUP=/path bort ...` (sudo drops exported
variables by default), and retain it with the private provenance marker under
`/var/lib/bort`. Interrupted creation is retried only when the
retained escrow, private creation intent, and Docker secret label still match.

## Install

Install from Homebrew:

```sh
brew install --cask aikins01/tap/bort
```

Official archives and Linux packages are available from
[GitHub Releases](https://github.com/aikins01/bort/releases).

Build the current checkout from source with:

```sh
make build
```

The examples below use an installed `bort`; substitute `./bin/bort` for a local
build.

## Quick start

On the source VPS, create a dedicated workspace and start Bort:

```sh
mkdir -p ~/bort-migration
cd ~/bort-migration
sudo bort
```

The guided screen starts setup when needed and otherwise resumes the current
run. Review each application, follow its generated `fix:` and `next:` guidance,
and rerun `sudo bort` until the run shows `READY` or reports `MANUAL STATE`.
`READY` means blocking inputs are resolved; review any remaining non-blocking
notes before live apply. `MANUAL STATE` means a historical stateful run was
applied with an older plan version that copied state into an already deployed
target. Bort cannot continue that run; follow the displayed manual recovery
guidance or create a new run. `PLAN BLOCKED` means live apply would refuse the
planned state transfer (for example a bind mount or a named volume shared by
two apps); choose `bort data <app> <store> --recreate` or `--managed` for a data
store volume and re-plan, or change the source compose and scan a new run.
`NEW RUN REQUIRED` means live apply refused this run at `pause_source` and the
run cannot be re-planned; follow the recovery `bort status` shows, then create
a new run.

To start discovery directly without the setup questions:

```sh
sudo bort migrate --source coolify-local
sudo bort
```

The migration uses separate commands for each important step:

```text
sudo bort                 # start or resume, then review and fix
sudo bort migrate --live  # apply only the selected planned run
sudo bort rollback        # inspect the stored rollback plan
sudo bort rollback --live # return stateless traffic when safe
sudo bort commit --apply  # accept the target when no source orchestrator can recreate it
sudo bort cleanup         # audit leftovers without deleting source resources
```

For a Coolify source, keep the Coolify control plane stopped, remove the
reviewed source app and proxy containers with Docker, and record permanent
target authority with the exact
`recover-authority --authority target --source-retired` command Bort prints.
Stopping Coolify pauses it for every app on the host. Leave it stopped
afterwards when nothing else needs it, because starting it again can recreate
its proxy and redeploy the removed apps; otherwise restore its recorded restart
policy, start it, and immediately delete the migrated apps in Coolify.
`commit --apply` refuses because stopping containers cannot fence Coolify
itself.

For owner-bound current runs, `cleanup --apply` can remove only eligible unused
records from the bound local Dokploy database, and only after making a database
backup. Pre-upgrade runs without that durable binding are audit-only. Removing
source resources remains a separate command that previews its work first:

```sh
sudo bort cleanup purge --all-apps
```

Review its output and use the exact apply command and confirmation phrase
Bort generates. Named volumes and host source paths are never deleted
automatically. Read the [cleanup and purge guide](docs/cleanup-and-purge.md)
before applying cleanup or purge.

## Safety model

Bort's safety model defaults to “look first.”

- **Preview first:** discovery, planning, validation, rollback inspection,
  acceptance planning, cleanup, and purge planning do not change the server.
- **Confirmed Dokploy installation:** the `migrate --live` preflight may offer to
  install Dokploy in Bort's side-by-side same-VPS layout. It warns that this
  writes system configuration, creates Docker resources, initializes Swarm when
  needed, and may disable Docker live-restore and reload Docker before asking
  for confirmation. Application migration begins only after confirmation.
- **Explicit live apply:** creating target apps and moving traffic only happen
  through `bort migrate --live` for an existing planned run. Each routed
  source app stops before its domains switch and stays stopped until
  retirement, so only the target can answer a migrated domain (stateful apps
  stop when state staging begins; stateless apps stop at the switch itself).
  `bort rollback --live` restarts the paused sources first when it returns
  traffic.
- **State moves before the target exists:** for apps with named volumes or a
  Postgres database, Bort stops the source app, copies each volume and restores
  each dump into volumes it owns and labels with the run name, verifies the
  source stayed stopped, and keeps one read-only `bort-pin-*` container attached
  to those volumes until the Dokploy target mounts them exactly. Bort does not
  deploy the compose until state is staged and refuses unexpected attachments;
  do not deploy the app manually in Dokploy during live apply. If handoff is
  unsafe, Bort keeps the source stopped, reports whether it reverified the pin,
  and directs recovery through `bort status`. A retryable failure before
  handoff can restart the source, but keeps the pin for the next attempt. Do not
  remove a `bort-pin-*` container manually. Source recovery checks that no
  target container is attached, even if a pin is already absent. Final target
  acceptance requires a durable record that each transfer into staging
  completed and removes a remaining pin only when the target holds exactly the
  recorded attachments.
  The source stays stopped while the target becomes the writer, including for
  unrouted apps.
- **Coolify stays fenced during stateful moves:** before a stateful live apply
  from Coolify, let in-progress Coolify deployments finish, record the
  `coolify` container's restart policy with
  `sudo docker --host unix:///var/run/docker.sock inspect --format '{{.HostConfig.RestartPolicy.Name}}' coolify`,
  then run
  `sudo docker --host unix:///var/run/docker.sock update --restart=no coolify && sudo docker --host unix:///var/run/docker.sock stop coolify` so
  Coolify cannot redeploy a paused source app. A stateful live apply refuses
  to start while the `coolify` container is running or would restart, or
  while a Coolify deployment helper is still running deployment commands, and
  Bort checks the fence again before pausing each source app, deploying each
  target, and moving routes. Stopping it pauses Coolify for every app on the
  host. Restart Coolify only after source authority is finalized; after target
  acceptance, follow the restart guidance in the
  [migration guide](docs/migration-guide.md#apply-the-selected-run).
- **Known current run:** `.bort/state.json` identifies the current run. Commands
  that make changes do not guess based on which file was modified most recently.
- **Plans are locked during live work:** once live execution begins, changing
  the selected plan requires a new run.
- **Attested source host:** local discovery records the Docker Engine ID and
  exact source container identities. Automated source mutation during live
  apply, recovery, rollback, and commit refuses a different daemon, replaced
  containers, imported manifests or bundles, and legacy runs without that
  attestation. Those runs remain inspectable but require manual source handling
  or a new local scan for live work. Runtime checks catch a replaced daemon or
  container, not every stale detail in a reviewed configuration.
- **One change at a time:** Bort prevents two commands from changing the same run
  at once, saves live progress for retries, and keeps `status` available.
- **Private files:** bundles, environment values, live progress, and target
  credentials stay in the local workspace. The host-wide operation lock and
  durable Dokploy traffic owner stay under `/var/lib/bort`. Both locations use
  private permissions.
- **Separate acceptance:** `commit --apply` retires source application containers
  only when no external orchestrator can recreate them. It refuses Coolify
  sources. With the Coolify control plane stopped, remove the reviewed source
  app and proxy containers, verify they stay removed, then use confirmed
  target-authority recovery with `--source-retired` to record acceptance.
  Afterwards, restart Coolify with its recorded restart policy only if other
  apps need it, and then delete the migrated apps in Coolify immediately.
  Destructive source purge requires either accepted state.
- **Separate destructive purge:** purge requires selected apps or projects, a
  successful live apply or completed manual target-authority
  recovery, an accepted target, the exact confirmation phrase, a recheck of
  Docker IDs, and a private backup.
- **Fail-closed rollback:** `bort rollback --live` can swap traffic back only
  when the run transferred no database or volume state and paused no
  writable bind-mount app. Dokploy v0.30.7 cannot durably block queued or
  future deployments, so Bort refuses automatic stateful rollback before
  changing either side. Preserve both sides and
  establish writer and traffic authority manually if a stateful target fails
  validation. When the durable host owner still belongs to the run,
  `bort recover-authority` records the verified source or target decision and
  finishes that run without abandoning its ownership record.
  Rollback inspection reports `automaticAvailable` and `automaticBlocker` in
  JSON and the equivalent reason in text before any mutation.

## Documentation

- [Migration guide](docs/migration-guide.md): requirements, workspace and user
  rules, review, live apply, validation, acceptance, and recovery.
- [Cleanup and purge](docs/cleanup-and-purge.md): safe Dokploy cleanup, source
  removal, manual steps, completion, and recovery from a partial failure.
- [Forks](docs/forks.md): isolated copies of a running compose project for
  agent tasks and experiments.
- `bort help`: main migration commands.
- `bort help --advanced`: setup, automation, and migration-file commands.

## Current limitations

- Stateful live apply transfers named volumes and Postgres dumps only. A
  stateful app whose plan needs a bind-mount copy is refused; same-host bind
  mounts that stay at their existing paths do not require a transfer.
  An app whose only writable state is such a same-host bind mount is treated
  as stateful: its source pauses before the target deploys, stays stopped if
  that deployment fails, and cannot use automatic rollback. Read-only bind
  mounts leave the app stateless.
- A named volume shared by services within one app stages once and is handed
  to Dokploy as one external volume. Every service that mounts it must
  transfer it, so a recreated or managed data store cannot share it, and a
  data store restore cannot share it either, because the restore replaces the
  whole staged volume. Choose `bort data <app> <store> --migrate` for a store
  that is not Postgres and re-plan, or change the source compose and scan a
  new run. A named volume mounted by more than one app cannot be staged per
  app; choose `bort data <app> <store> --recreate` or `--managed` for a data
  store volume and re-plan with `bort migrate --run <run>`, or change the
  source compose and scan a new run. Live apply refuses each of these before
  changing Dokploy.
- A migrated Postgres store must keep its data directory (`PGDATA`) on a named
  volume the service mounts, with no writable bind mount inside it and no named
  volume outside it. A logical dump cannot restore an auxiliary volume such as
  `/backups`.
  Live apply refuses other layouts before the source pauses (a run already
  past that app's `pause_source` when this check was added refuses at the
  restore step and restarts the source during cleanup). When the service
  mounts no named volume, sets `PGDATA` in its compose `environment` to a
  literal path that breaks this rule, interpolates a mount target, or declares
  Compose `secrets` or `configs`, Bort refuses before live apply starts (`PLAN
  BLOCKED`): choose `bort data <app> <store> --recreate` or `--managed` and
  re-plan with `bort migrate --run <run>`, or change the source compose and
  scan a new run. When the image or interpolation decides `PGDATA`, only the
  created staged container reveals the directory, so the refusal comes at
  `pause_source` (`NEW RUN REQUIRED`) with that app's source still running and
  none of its state transferred, and the run cannot be re-planned: follow the
  recovery `bort status` shows (releasing the run when no other app's source
  was paused or handed off), then choose a strategy or change the source
  compose and create a new run.
- Runs created by older Bort versions whose plan copied state into an already
  deployed target remain refused (`MANUAL STATE`). Dokploy v0.30.7 cannot
  durably prevent queued or future deployments from restarting a target writer
  during such a copy. Create a new run instead.
- Automatic rollback is limited to stateless traffic handoff. Stateful rollback
  requires manual writer and traffic authority recovery.
- The temporary compose project Bort uses to restore a database writes its
  `.env` in the format the running Dokploy release uses, read from
  `settings.getDokployVersion` before the source is paused. Live apply refuses
  staged restores when that version is not a `vMAJOR.MINOR.PATCH` release.
- GitHub Apps, deploy keys, webhooks, and equivalent source connections are
  recorded as details but are not copied, recreated, or revoked.
- Bort does not automatically delete source Docker images because the target may
  share their layers and tags.

## Roadmap

Near-term work remains focused on making the same-VPS Coolify → Dokploy path
boring and safe before adding more platforms:

1. add state and volume transfer to the stateless Dokploy → Coolify path;
2. add cross-server transfers after the same-VPS steps are proven.

Other Docker-, Compose-, and Swarm-based platforms remain possible future
targets. Bort should only support one when it can clearly say which resources
are safe to move, which are blocked, and which need manual work.

## Development

Run the repository checks with:

```sh
make test
make vet
make build
```

## Name

`bort` is named after Bortianor, a coastal town in Accra. The project is about
safe passage: moving applications from one harbor to another without dropping
traffic into the sea.
