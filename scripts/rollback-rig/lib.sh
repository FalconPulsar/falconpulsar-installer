#!/bin/bash
# SPDX-License-Identifier: AGPL-3.0-only
# Helpers for the rollback rig. Everything here runs INSIDE a docker-in-docker
# container (see README.md), so `docker` is the rig's own daemon, never the host's.
set -uo pipefail

H=/home/fp/falconpulsar
REG_HOST=localhost:5000
REG=$REG_HOST/falconpulsar
SERVICES="core ui ai-gateway ai-engine copilot"
CONTAINERS="falconpulsar-core falconpulsar-ui falconpulsar-ai-gateway falconpulsar-ai-engine falconpulsar-copilot"
OUT=/rig/out
RESULTS=$OUT/results.txt
GW_DB=$H/ai-gateway-data/ai_config.db
EN_DB=$H/ai-engine-data/db/fp-agentics.db
CP_DB=$H/copilot-data/command-center.db
CANARY_LOG=.new-software-ran.log
mkdir -p "$OUT"

say() { printf '\n=== %s  %s\n' "$(date +%T)" "$*"; }

ok() { printf 'PASS  %s\n' "$*" | tee -a "$RESULTS"; }
bad() { printf 'FAIL  %s\n' "$*" | tee -a "$RESULTS"; }
expect_eq() { # expect_eq <description> <actual> <expected>
    if [ "$2" = "$3" ]; then ok "$1"; else bad "$1 (got '$2', expected '$3')"; fi
}
expect_ne() {
    if [ "$2" != "$3" ]; then ok "$1"; else bad "$1 (both '$2')"; fi
}
expect_contains() {
    case "$2" in *"$3"*) ok "$1" ;; *) bad "$1 (no '$3' in: $(printf '%s' "$2" | tail -c 300))" ;; esac
}
expect_not_contains() {
    case "$2" in *"$3"*) bad "$1 (found '$3')" ;; *) ok "$1" ;; esac
}

# Everything operator-facing runs as an unprivileged user in the docker group,
# as on a Mac or a falconpulsar user on Linux.
asfp() { su fp -s /bin/bash -c "cd '$H' 2>/dev/null; $*"; }
fp_new() { asfp "/rig/fp $*"; }
fp_main() { asfp "/rig/fp-main $*"; }

setup_user() {
    getent group fp >/dev/null || addgroup -g 1000 fp
    id fp >/dev/null 2>&1 || adduser -D -u 1000 -G fp -s /bin/bash fp
    getent group docker >/dev/null || addgroup docker
    addgroup fp docker 2>/dev/null || true
    chgrp docker /var/run/docker.sock
    chmod 660 /var/run/docker.sock
    chmod 755 /rig /rig/fp /rig/fp-main
}

# release <set>: "a new release": the registry's :latest moves to that set.
release() {
    local set_name="$1" s ctype accept
    accept='application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json, application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json'
    for s in $SERVICES; do
        ctype=$(curl -fsS -D - -o /tmp/manifest.json -H "Accept: $accept" \
            "http://$REG_HOST/v2/falconpulsar/$s/manifests/$set_name" | awk 'tolower($1)=="content-type:"{print $2}' | tr -d '\r')
        curl -fsS -X PUT -H "Content-Type: $ctype" --data-binary @/tmp/manifest.json \
            "http://$REG_HOST/v2/falconpulsar/$s/manifests/latest" >/dev/null || { echo "release $set_name failed for $s"; return 1; }
    done
    echo "released $set_name as :latest"
}

# build_set <name> <base set> [fail-service]: the base set with a small layer
# that records, in each service's data directory, that this software ran there,
# and for the databases "migrates" them by adding a table. This is what lets the
# rig see the new software touch restored data, whatever a real release migrates.
# fail-service crashes that service at start.
build_set() {
    local name="$1" base="$2" fail="${3:-}" s dir script ep ctx
    for s in $SERVICES; do
        ctx=$(mktemp -d)
        case "$s" in
            core)       dir=/data ;;
            ai-gateway) dir=/app/data ;;
            ai-engine)  dir=/data ;;
            copilot)    dir=/data ;;
            *)          dir= ;;
        esac
        script="#!/bin/sh
"
        if [ "$s" = "$fail" ]; then
            script="$script
echo 'rig: this release crashes at start' >&2
exit 1
"
        fi
        if [ -n "$dir" ]; then
            script="$script
echo \"\$(date +%s) $name\" >> $dir/$CANARY_LOG 2>/dev/null || true
"
        fi
        case "$s" in
            ai-gateway)
                script="$script
python -c \"import sqlite3,os;p='/app/data/ai_config.db';
os.path.exists(p) and (lambda c:(c.execute('create table if not exists rig_migrated_by_new(by text)'),c.execute(\\\"insert into rig_migrated_by_new values('$name')\\\"),c.commit()))(sqlite3.connect(p))\" 2>/dev/null || true
" ;;
        esac
        script="$script
exec \"\$@\"
"
        printf '%s' "$script" > "$ctx/canary.sh"
        docker pull -q "$REG/$s:$base" >/dev/null
        ep=$(docker image inspect --format '{{json .Config.Entrypoint}}|{{json .Config.Cmd}}' "$REG/$s:$base" |
            jq -Rc 'split("|") | (.[0]|fromjson // []) + (.[1]|fromjson // [])')
        cat > "$ctx/Dockerfile" <<EOF
FROM $REG/$s:$base
COPY --chmod=755 canary.sh /fp-rig-canary.sh
ENTRYPOINT ["/fp-rig-canary.sh"]
CMD $ep
EOF
        docker build -q -t "$REG/$s:$name" "$ctx" >/dev/null || { echo "build $s failed"; return 1; }
        docker push -q "$REG/$s:$name" >/dev/null || { echo "push $s failed"; return 1; }
        docker image rm "$REG/$s:$name" "$REG/$s:$base" >/dev/null 2>&1
        rm -rf "$ctx"
    done
    docker builder prune -af >/dev/null 2>&1
    echo "built $name on $base"
}

wipe_stack() {
    (cd "$H" 2>/dev/null && docker compose --profile ai --profile engine --profile copilot down -t 30 >/dev/null 2>&1)
    for c in $CONTAINERS; do docker rm -f "$c" >/dev/null 2>&1; done
    rm -rf "$H"
    docker images --format '{{.Repository}}:{{.Tag}}' | grep "^$REG/" | while read -r i; do docker image rm "$i" >/dev/null 2>&1; done
    # The rig's daemon only. The registry's image stays, because it is in use.
    docker system prune -af >/dev/null 2>&1
}

# seed [compose file]: a real stack on the set :latest names: real first-run
# init, the real token and backup-key mints from the installer's own bootstrap.
seed() {
    local compose="${1:-/rig/compose-old.yml}" pass
    pass=$(openssl rand -hex 16)
    printf '%s' "$pass" > /rig/admin-pass; chmod 600 /rig/admin-pass
    mkdir -p "$H/bin" "$H/data" "$H/ai-gateway-data" "$H/ai-engine-data" "$H/copilot-data"
    cp "$compose" "$H/compose.yml"
    cp /rig/shared/nginx.conf /rig/shared/gateway.yaml /rig/shared/engine-seccomp.json \
       /rig/shared/engine-seccomp.LICENSE /rig/shared/engine-seccomp.source "$H/"
    # The rig is capped at 1.9 GB and a Gateway that loads its embedding model
    # needs about 2 GB. A model that does not exist makes it run without RAG, as
    # it is built to; health, its SQLite stores and VACUUM INTO are unaffected.
    sed -i 's#^\( *embedding_model:\).*#\1 "rig/no-model"#' "$H/gateway.yaml"
    printf '{"version":1,"authMode":"local","ssoProvider":"none","ssoIssuer":"","ssoClientId":"","breakGlassLocalAdmin":true,"notes":"rig"}\n' > "$H/auth-policy.json"
    cat > "$H/.env" <<EOF
FP_ADMIN_USER=rigadmin
FP_DATA_DIR=$H/data
FP_GATEWAY_DATA_DIR=$H/ai-gateway-data
FP_ENGINE_DATA_DIR=$H/ai-engine-data
FP_AI_ENGINE_ENABLED=true
FP_COPILOT_ENABLED=true
FP_COPILOT_DATA_DIR=$H/copilot-data
FP_COPILOT_IMAGE_TAG=latest
COMPOSE_PROFILES=copilot
FP_AUTH_MODE=local
FP_SSO_PROVIDER=none
FP_GATEWAY_CONFIG=$H/gateway.yaml
FP_HOME=$H
FP_UID=1000
FP_GID=1000
FP_REGISTRY=$REG
FP_VERSION=latest
FP_PUBLIC_HOST=localhost
FP_LOG_LEVEL=info
FP_AI_GATEWAY_ENABLED=true
FP_BRIDGE_TOKEN=$(openssl rand -hex 32)
FP_CONFIRM_SECRET=$(openssl rand -hex 32)
FP_CC_MACHINE_KEY=$(openssl rand -hex 32)
FP_GATEWAY_SECRET=$(openssl rand -hex 32)
FP_COOKIE_SECURE=false
FP_GATEWAY_WORKERS=1
FP_UPDATE_MODE=manual
FP_UPDATE_ROLLBACK=full
EOF
    chmod 600 "$H/.env"
    chown -R fp:fp "$H"
    asfp "FP_ADMIN_PASS=$pass docker compose --profile copilot pull -q" || return 1
    asfp "FP_ADMIN_PASS=$pass docker compose up -d core" || return 1
    cat > /tmp/bootstrap-rig.sh <<EOF
set +e
REPO_ROOT=/rig
. /rig/shared/lib/common.sh
. /rig/shared/lib/bootstrap.sh
set +e
trap - ERR EXIT
export FP_ADMIN_USER=rigadmin FP_ADMIN_PASS=$pass
fp_bootstrap_gateway_token $H/.env
fp_bootstrap_backup_key $H/.env 7433
EOF
    chmod 644 /tmp/bootstrap-rig.sh
    asfp "bash /tmp/bootstrap-rig.sh" 2>&1 | grep -E 'token created|backup key|error' | sed 's/\x1b\[[0-9;]*m//g'
    rm -f /tmp/bootstrap-rig.sh
    asfp "docker compose --profile copilot up -d" || return 1
    wait_healthy
}

wait_healthy() { # wait_healthy [seconds]
    local until=$(( $(date +%s) + ${1:-300} )) c state notyet
    while :; do
        notyet=
        for c in $CONTAINERS; do
            state=$(docker inspect --format '{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' "$c" 2>/dev/null || echo missing)
            [ "$state" = "running healthy" ] || notyet="$notyet $c:${state// /-}"
        done
        [ -z "$notyet" ] && { echo "all healthy"; return 0; }
        [ "$(date +%s)" -ge "$until" ] && { echo "NOT healthy:$notyet"; return 1; }
        sleep 3
    done
}

# ── Probes ─────────────────────────────────────────────────────────────────

core_jwt() {
    printf '{"username":"rigadmin","password":"%s"}' "$(cat /rig/admin-pass)" |
        curl -fsS -m 15 -X POST -H 'Content-Type: application/json' --data-binary @- \
            http://127.0.0.1:7433/api/v1/auth/login | jq -r .token
}

# mark <stage number> <stage name>: one row in each database, 100 points in Core.
mark() {
    local n="$1" name="$2" jwt pts db
    jwt=$(core_jwt)
    curl -sS -m 15 -o /dev/null -X POST -H "Authorization: Bearer $jwt" -H 'Content-Type: application/json' \
        -d '{"path":"rig/probe"}' http://127.0.0.1:7433/api/v1/assets
    curl -sS -m 15 -o /dev/null -X POST -H "Authorization: Bearer $jwt" -H 'Content-Type: application/json' \
        -d '{"asset":"rig/probe","name":"pv","data_type":"float64","deadband_type":"none"}' http://127.0.0.1:7433/api/v1/series
    pts=$(jq -nc --argjson n "$n" '{points:[range(0;100)|{timestamp:(1700000000000000000+($n*100000000000000)+(.*1000000000)),value:($n*1000+.)}]}')
    local code
    code=$(curl -sS -m 30 -o /tmp/mark.out -w '%{http_code}' -X POST -H "Authorization: Bearer $jwt" -H 'Content-Type: application/json' \
        -d "$pts" http://127.0.0.1:7433/api/v1/series/pv@rig/probe)
    [ "$code" = 201 ] || echo "mark: Core answered $code: $(cat /tmp/mark.out)"
    for db in "$GW_DB" "$EN_DB" "$CP_DB"; do
        asfp "sqlite3 '$db' \"create table if not exists rig_marks(stage text); insert into rig_marks values('$name');\"" || echo "mark failed on $db"
    done
}

core_count() { # core_count <stage number>: points of that stage Core returns
    local n="$1" jwt start end
    jwt=$(core_jwt) || { echo "no-login"; return; }
    start=$((1700000000000000000 + n * 100000000000000))
    end=$((start + 200000000000))
    curl -sS -m 30 -H "Authorization: Bearer $jwt" \
        "http://127.0.0.1:7433/api/v1/series/pv@rig/probe/history?start=$start&end=$end&limit=10000" |
        jq -r '(.points // .data // .values // []) | length'
}

db_marks() { asfp "sqlite3 '$1' 'select group_concat(stage) from rig_marks;'" 2>&1; }
db_schema() { asfp "sqlite3 '$1' \"select group_concat(name) from (select name from sqlite_master where name not like 'rig_marks' order by name);\"" 2>&1 | sha256sum | cut -c1-16; }
db_has_migration() { asfp "sqlite3 '$1' \"select count(*) from sqlite_master where name='rig_migrated_by_new';\"" 2>&1; }

running_images() { # name=imageID, one per line, sorted
    local c
    for c in $CONTAINERS; do printf '%s=%s\n' "$c" "$(docker inspect --format '{{.Image}}' "$c" 2>/dev/null)"; done
}
running_versions() {
    local c
    for c in $CONTAINERS; do printf '  %-26s %s\n' "$c" "$(docker inspect --format '{{index .Config.Labels "org.opencontainers.image.version"}}' "$c" 2>/dev/null)"; done
}
stack_shas() {
    local f
    for f in compose.yml nginx.conf gateway.yaml auth-policy.json engine-seccomp.json .env; do
        printf '%s=%s\n' "$f" "$(sha256sum "$H/$f" 2>/dev/null | cut -c1-16)"
    done
}
canary_lines_since() { # canary_lines_since <epoch>: canary starts at or after it, on any live data dir
    local since="$1" f
    for f in "$H/data/$CANARY_LOG" "$H/ai-gateway-data/$CANARY_LOG" "$H/ai-engine-data/$CANARY_LOG" "$H/copilot-data/$CANARY_LOG"; do
        [ -f "$f" ] && awk -v s="$since" -v f="$f" '$1>=s{print f": "$0}' "$f"
    done
}
# By inspection, not --filter dangling=true: on the containerd image store that
# filter also lists an image that lost one tag and still has another.
dangling_images() {
    local i n=0
    for i in $(docker images -a -q --no-trunc | sort -u); do
        [ "$(docker image inspect --format '{{len .RepoTags}}' "$i" 2>/dev/null)" = 0 ] && n=$((n + 1))
    done
    echo "$n"
}
# du on the rig's own store: df there would show the whole VM's disk.
docker_used_kb() { du -sxk /var/lib/docker | cut -f1; }

# Recording what started when, and the rollback's phases.
start_recorders() {
    : > "$OUT/events.log"; : > "$OUT/phases.log"
    docker events --filter type=container --filter event=start --format '{{.Actor.ID}} {{.TimeNano}}' |
        while read -r id t; do
            printf '%s %s %s\n' "$t" "$(docker inspect --format '{{.Name}} {{.Image}}' "$id" 2>/dev/null)" "$id"
        done >> "$OUT/events.log" &
    EVENTS_PID=$!
    ( last=
      while :; do
          p=$(jq -r .phase "$H/rollback/IN_PROGRESS" 2>/dev/null) || p=
          [ -f "$H/rollback/IN_PROGRESS" ] || p=none
          if [ "$p" != "$last" ]; then printf '%s %s %s\n' "$(date +%s%N)" "$p" "$([ -f "$H/compose.yml" ] && echo compose-present || echo compose-absent)" >> "$OUT/phases.log"; last=$p; fi
          sleep 0.02
      done ) &
    PHASES_PID=$!
}
stop_recorders() {
    sleep 1
    pkill -P "$EVENTS_PID" 2>/dev/null; kill "$EVENTS_PID" "$PHASES_PID" 2>/dev/null; pkill -f 'docker events' 2>/dev/null
    wait "$EVENTS_PID" "$PHASES_PID" 2>/dev/null
}
