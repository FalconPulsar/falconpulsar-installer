# Rollback rig

Tests `fp update --apply` and `fp rollback` on real images, on a Docker daemon of
their own. `compose.yml` uses fixed container names, so this must never run on
the daemon that holds a real stack. Everything runs inside one privileged
docker-in-docker container, capped at 1.9 GB of memory and 4 CPUs so it cannot
push a host stack out of memory. It publishes no port.

```bash
scripts/rollback-rig/rig.sh up
scripts/rollback-rig/rig.sh run chain1
scripts/rollback-rig/rig.sh results
scripts/rollback-rig/rig.sh down
```

`up` copies two real image sets from Docker Hub, by immutable version tag, into a
registry inside the rig (edit `SET_A` and `SET_B` in `images.sh` to current
releases; Hub keeps only current and previous). A "release" is that registry's
`:latest` moving, so `fp update` asks a real registry and pulls for real. Budget
about 25 GB of disk and check `df` first.

## Canary releases

`canary-*` are set B with one small layer. At each start a service appends a line
to `.new-software-ran.log` in its data directory, and the Gateway adds a table to
`ai_config.db`, standing in for a migration. That makes "the new software touched
the restored data" something the rig can see, whatever a given release migrates.
`canary-badgw` also crashes the Gateway at start.

## The chains

| Chain | What it does |
| --- | --- |
| `chain1` | Update, no-op update, rollback, stays on A through stop/start/restart, forward again, the next update replaces the point, `--list`, `--forget` |
| `control` | `fp restore` from `main` with the new software running. Its checks show the old way going wrong, which proves chain 1's checks can see it |
| `chain2` | A release that crashes; refusals that touch nothing (damaged archive, missing kept image, no `--yes`); `fp rollback` killed with SIGKILL while placing data, then finished |
| `chain3` | No backup key, `--no-backup`, `--software-only`, `--data`, `--backup-dir`, `FP_UPDATE_MODE=auto`, `FP_UPDATE_ROLLBACK=off` |
| `chain4` | `fp update --apply` through the installer's real fast path, which replaces `compose.yml` |
| `chain5` | The operator is root (`sudo fp`) and the stack belongs to another user |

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
