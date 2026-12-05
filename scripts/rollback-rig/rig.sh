#!/bin/bash
# SPDX-License-Identifier: AGPL-3.0-only
# Host side of the rollback rig. See README.md.
#   rig.sh up       start the docker-in-docker container, load images and binaries
#   rig.sh load     rebuild the fp binaries and copy the rig's scripts in again
#   rig.sh run <move|db|installer|second>  a stack with the database (chains-db.sh)
#   rig.sh run <chain1|control|chain2|chain3|chain4|chain5>   two sets from before it (chains.sh)
#   rig.sh real <folder>   the chain on a copy of a real installation, network cut (chains-real.sh)
#   rig.sh results  print every PASS/FAIL line so far
#   rig.sh down     remove the container and its volumes
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
NAME=${RIG_NAME:-fp-rb-dind}
WORK=${RIG_WORK:-$(mktemp -d)}
# How to run the inner daemon. "--feature containerd-snapshotter=false" gives the
# classic image store that Docker hosts upgraded from before 29 still use.
DAEMON_ARGS=${RIG_DAEMON_ARGS:-}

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
        docker exec "$NAME" bash -c '. /rig/lib.sh; . /rig/dblib.sh; setup_user
            build_set_db canary-b set-b
            build_set_db canary-badgw set-b ai-gateway'
        ;;
    load) load ;;
    run)
        case "$2" in
            move|db|installer|second) docker exec "$NAME" bash /rig/chains-db.sh "$2" ;;
            *) docker exec "$NAME" bash /rig/chains.sh "$2" ;;
        esac ;;
    real)
        # rig.sh real <folder>: the chain on a copy of a real installation's
        # data (its data folders, .env, gateway.yaml and compose.yml). The
        # rig's network is cut first and stays cut until the copy is removed.
        src=${2:?rig.sh real <folder of an installation, from before the database>}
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
    *) sed -n 3,10p "$0"; exit 2 ;;
esac
