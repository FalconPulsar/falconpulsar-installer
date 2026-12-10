#!/bin/bash
# SPDX-License-Identifier: AGPL-3.0-only
# Host side of the rollback rig. See README.md.
#   rig.sh up       start the docker-in-docker container, load images and binaries
#   rig.sh load     rebuild the fp binaries and copy the rig's scripts in again
#   rig.sh run <move|db|config|operator|installer|second>  a stack with the database (chains-db.sh)
#   rig.sh run <chain1|control|chain2|chain3|chain4|chain5>   two sets from before it (chains.sh);
#                   needs a rig brought up with RIG_ERA=files
#   rig.sh real <folder>   the chain on a copy of a real installation, network cut (chains-real.sh)
#   rig.sh results  print every PASS/FAIL line so far
#   rig.sh down     remove the container and its volumes
#
# RIG_ERA at `up` says which test releases the rig builds. They share names
# (canary-b stands for "the new release" in both), so a rig holds one kind:
#   db (default)  for chains-db.sh and chains-real.sh: the new Gateway changes
#                 its schema in the database.
#   files         for chains.sh: both sets in images.sh are releases from
#                 before the database, and the new Gateway changes its SQLite file.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
NAME=${RIG_NAME:-fp-rb-dind}
WORK=${RIG_WORK:-$(mktemp -d)}
# How to run the inner daemon. "--feature containerd-snapshotter=false" gives the
# classic image store that Docker hosts upgraded from before 29 still use.
DAEMON_ARGS=${RIG_DAEMON_ARGS:-}
ERA=${RIG_ERA:-db}

# need_era <files|db> <chain>: stops a chain the rig holds no releases for. Run
# anyway, it reports dozens of failures that say nothing about fp.
need_era() {
    local have
    have=$(docker exec "$NAME" cat /rig/era 2>/dev/null || true)
    [ "$have" = "$1" ] && return 0
    echo "rig.sh: '$2' needs a rig brought up with RIG_ERA=$1, and this one holds '${have:-none}'." >&2
    echo "        Run rig.sh down, then RIG_ERA=$1 rig.sh up. See README.md." >&2
    exit 2
}

load() {
    local arch; arch=$(docker exec "$NAME" uname -m | sed 's/aarch64/arm64/;s/x86_64/amd64/')
    (cd "$ROOT/console" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -o "$WORK/fp" ./cmd/fp)
    # The control runs fp as it is on main.
    git -C "$ROOT" worktree add -q --detach "$WORK/main" origin/main
    (cd "$WORK/main/console" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -o "$WORK/fp-main" ./cmd/fp)
    git -C "$ROOT" worktree remove --force "$WORK/main"
    # The compose.yml the older chains seed with (chains.sh; needs the tag).
    git -C "$ROOT" show v0.1.4-alpha.109:shared/compose.yml > "$WORK/compose-old.yml" 2>/dev/null \
        || cp "$ROOT/shared/compose.yml" "$WORK/compose-old.yml"
    docker exec "$NAME" sh -c 'mkdir -p /rig; rm -rf /rig/shared'
    docker cp "$WORK/fp" "$NAME:/rig/fp" >/dev/null
    docker cp "$WORK/fp-main" "$NAME:/rig/fp-main" >/dev/null
    docker cp "$WORK/compose-old.yml" "$NAME:/rig/compose-old.yml" >/dev/null
    docker cp "$ROOT/shared" "$NAME:/rig/shared" >/dev/null
    for f in images.sh lib.sh chains.sh dblib.sh chains-db.sh chains-real.sh; do docker cp "$HERE/$f" "$NAME:/rig/$f" >/dev/null; done
}

case "${1:-}" in
    up)
        case "$ERA" in files|db) ;; *) echo "rig.sh: RIG_ERA is 'files' or 'db', not '$ERA'" >&2; exit 2 ;; esac
        docker volume create fp-rb-registry >/dev/null
        docker volume create fp-rb-dind-data >/dev/null
        # shellcheck disable=SC2086  # the arguments are meant to split
        docker run -d --name "$NAME" --privileged --memory=1900m --memory-swap=1900m --cpus=4 \
            -e DOCKER_TLS_CERTDIR= -v fp-rb-dind-data:/var/lib/docker -v fp-rb-registry:/registry \
            docker:29.9.2-dind $DAEMON_ARGS >/dev/null
        for _ in $(seq 1 30); do docker exec "$NAME" docker info >/dev/null 2>&1 && break; sleep 2; done
        docker exec "$NAME" apk add -q bash curl jq sqlite coreutils openssl tar gzip python3 runuser
        load
        docker exec "$NAME" bash /rig/images.sh
        # Every set a chain releases is built here: test_rig_sets.py holds
        # the two lists against the chains.
        if [ "$ERA" = files ]; then
            docker exec "$NAME" bash -c '. /rig/lib.sh; setup_user
                build_set canary-b set-b
                build_set canary-c set-b
                build_set canary-d set-b
                build_set canary-badgw set-b ai-gateway'
        else
            docker exec "$NAME" bash -c '. /rig/lib.sh; . /rig/dblib.sh; setup_user
                build_set_db canary-b set-b
                build_set_db canary-badgw set-b ai-gateway'
        fi
        docker exec "$NAME" sh -c "echo $ERA > /rig/era"
        ;;
    load) load ;;
    run)
        case "${2:-}" in
            move|db|config|operator|installer|second) need_era db "$2"; docker exec "$NAME" bash /rig/chains-db.sh "$2" ;;
            chain1|control|chain2|chain3|chain4|chain5) need_era files "$2"; docker exec "$NAME" bash /rig/chains.sh "$2" ;;
            *) sed -n 3,18p "$0"; exit 2 ;;
        esac ;;
    real)
        # rig.sh real <folder>: the chain on a copy of a real installation's
        # data (its data folders, .env, gateway.yaml and compose.yml). The
        # rig's network is cut first and stays cut until the copy is removed.
        src=${2:?rig.sh real <folder of an installation, from before the database>}
        need_era db real
        docker exec "$NAME" sh -c 'rm -rf /rig/real && mkdir -p /rig/real'
        COPYFILE_DISABLE=1 tar -C "$src" --exclude 'ai-gateway-data/fastembed_cache' -cf - \
            data ai-gateway-data ai-engine-data copilot-data .env gateway.yaml compose.yml \
            | docker exec -i "$NAME" tar -C /rig/real -xf -
        docker network disconnect bridge "$NAME"
        rc=0
        docker exec "$NAME" bash /rig/chains-real.sh real || rc=$?
        docker network connect bridge "$NAME"
        exit "$rc" ;;
    results) docker exec "$NAME" cat /rig/out/results.txt ;;
    down)
        docker rm -f "$NAME" >/dev/null
        docker volume rm fp-rb-dind-data fp-rb-registry >/dev/null
        ;;
    *) sed -n 3,18p "$0"; exit 2 ;;
esac
