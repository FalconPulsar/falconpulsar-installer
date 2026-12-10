# Rollback rig

Tests `fp update --apply` and `fp rollback` on real images, on a Docker daemon of
their own. `compose.yml` uses fixed container names, so this must never run on
the daemon that holds a real stack. Everything runs inside one privileged
docker-in-docker container, capped at 1.9 GB of memory and 4 CPUs so it cannot
push a host stack out of memory. It publishes no port.

```bash
scripts/rollback-rig/rig.sh up
scripts/rollback-rig/rig.sh run db
scripts/rollback-rig/rig.sh results
scripts/rollback-rig/rig.sh down
```

`up` copies two real image sets from Docker Hub, by immutable version tag, into a
registry inside the rig (edit `SET_A` and `SET_B` in `images.sh` to current
releases; Hub keeps only current and previous). A "release" is that registry's
`:latest` moving, so `fp update` asks a real registry and pulls for real. Budget
about 25 GB of disk and check `df` first.

## Which chains a rig can run

A rig is brought up for one kind of release, because the test releases share
names (`canary-b` is "the new release" in both kinds):

| `up` | Sets in `images.sh` | Chains |
| --- | --- | --- |
| `rig.sh up` (the default, `RIG_ERA=db`) | B keeps its records in the database (these start on B) | `db`, `config`, `operator`, `installer` |
| same | A is the last release with SQLite files, B the first with the database | `move`, `second`, `real <folder>` |
| `RIG_ERA=files rig.sh up` | A and B are both from before the database | `chain1`, `control`, `chain2` to `chain5` |

`rig.sh run` refuses a chain the rig was not brought up for and says which `up`
it needs. To change kind: `rig.sh down`, then `up` again.

Hub no longer carries a release from before the database, so the chains in the
last two rows need those images from somewhere else. `images.sh` copies from Hub
only; with the images already in the rig's registry as `set-a` and `set-b` it
skips the copy.

## Canary releases

`canary-*` are set B with one small layer. At each start a service appends a line
to `.new-software-ran.log` in its data directory, and the Gateway adds a table to
`ai_config.db`, standing in for a migration. That makes "the new software touched
the restored data" something the rig can see, whatever a given release migrates.
`canary-badgw` also crashes the Gateway at start.

## The chains

The rig's `.env` sets `FP_UPDATE_ROLLBACK=full`: most chains check that data
comes back, Core's history included, which is what `full` keeps. The `config`
chain removes that line and runs on the default, which leaves Core's history
out of the point and Core's data directory out of the rollback.

| Chain | What it does |
| --- | --- |
| `config` | The default point: the archive holds the configuration and a copy of Core's catalog, and none of Core's history. Update, rollback with Core's data left alone (the points written after the update are still there), the older Core takes new points and keeps them across a restart, forward again; then `--with-history`, whose rollback returns Core's data |
| `operator` | An account in the stack's group and Docker's that does not own the stack, as a Linux install made with sudo leaves the person who installed. Its update is refused with whose stack it is and the line that runs fp as the stack's account, never as root; that line, typed, updates, and leaves nothing in the stack to root or to the operator. Again with a stack account outside Docker's group (`-g docker`), and fp started as root |
| `chain1` | Update, no-op update, rollback, stays on A through stop/start/restart, forward again, the next update replaces the point, `--list`, `--forget` |
| `control` | `fp restore` from `main` with the new software running. Its checks show the old way going wrong, which proves chain 1's checks can see it |
| `chain2` | A release that crashes; refusals that touch nothing (damaged archive, missing kept image, no `--yes`); `fp rollback` killed with SIGKILL while placing data, then finished |
| `chain3` | No backup key, `--no-backup`, `--software-only`, `--data`, `--backup-dir`, `FP_UPDATE_MODE=auto`, `FP_UPDATE_ROLLBACK=off` |
| `chain4` | `fp update --apply` through the installer's real fast path, which replaces `compose.yml` |
| `chain5` | The operator is root (`sudo fp`) and the stack belongs to another user |
| `move` | Update from SQLite files into the database, `fp rollback` across the move, forward again |
| `db` | Update and rollback with every record already in the database: the database is placed from the point's dump and the one it replaces is set aside |
| `installer` | The installer's Upgrade in place takes the point, settles it, and settles it as failed when the installer stops |
| `second` | An update whose Gateway crashes after the Engine and Command Center copied; the next update is backed up although the Gateway keeps restarting, stops and names both choices; `FP_DATABASE_MOVE=use-files`; then `fp cleanup` (young items stay, files stay while the database is stopped, `--older-than 0` removes all, rollback points untouched) |
| `real <folder>` | `rig.sh real <folder>`: a copy of a real installation from before the database (its data folders, `.env`, `gateway.yaml`, `compose.yml`), with the rig's network cut so the copy cannot read devices, send mail or call a model provider. The installer's upgrade moves it; every table is counted in its file and in the database; `fp rollback` returns across the move; the installer moves it again. Prints table names and counts, never a row, and removes the copy when it ends |

Run the chains again with `RIG_DAEMON_ARGS="--feature containerd-snapshotter=false"`
at `up` for the classic image store.

## What differs from a real install

- The stack's `gateway.yaml` names an embedding model that does not exist, so the
  Gateway runs without RAG instead of needing about 2 GB. Its health, its SQLite
  stores and `VACUUM INTO` are unaffected.
- `FP_GATEWAY_WORKERS=1`, and the operator is an ordinary user in the `docker`
  group unless a chain says otherwise.

## What it does not cover

- The platform installers' own "Upgrade in place", which call the fast path
  without going through `fp update --apply`. `chain4` uses a small driver in place
  of `linux/install.sh`, because the rig is Alpine, not an Ubuntu host.
- Docker Desktop's file sharing, including its stale view of renamed directories.
  That check is `fp restore`'s, reused unchanged, and was proven there.
- A Core data directory of real size, or a restore on a separate data volume.
