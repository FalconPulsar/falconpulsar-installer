#!/bin/bash
# SPDX-License-Identifier: AGPL-3.0-only
# The rollback rig for a stack with the database (falconpulsar-postgres).
# Sourced after lib.sh, whose helpers it keeps and whose stack it replaces:
# seven services, the current compose.yml, and marks that go where each
# service keeps its record at that moment, a SQLite file or the database.
# Runs INSIDE the rig's docker-in-docker container.

SERVICES="core ui ai-gateway ai-engine copilot mcp postgres"
CONTAINERS="falconpulsar-core falconpulsar-ui falconpulsar-ai-gateway falconpulsar-ai-engine falconpulsar-copilot falconpulsar-mcp falconpulsar-postgres"
PROFILES="--profile copilot --profile mcp"

pg() { docker exec -i falconpulsar-postgres psql -U postgres -d falconpulsar -Atq -v ON_ERROR_STOP=1 -c "$1" 2>&1; }
pg_in() { docker exec -i falconpulsar-postgres psql -U postgres -d "$1" -Atq -v ON_ERROR_STOP=1 -c "$2" 2>&1; }

# Where a service keeps its record now: "file" while its SQLite file is there
# under its own name, else "db".
record_of() { # record_of gateway|engine|copilot
    case "$1" in
        gateway) [ -f "$GW_DB" ] && echo file || echo db ;;
        engine)  [ -f "$EN_DB" ] && echo file || echo db ;;
        copilot) [ -f "$CP_DB" ] && echo file || echo db ;;
    esac
}
file_of() { case "$1" in gateway) echo "$GW_DB" ;; engine) echo "$EN_DB" ;; copilot) echo "$CP_DB" ;; esac; }

# seed_db: a real stack on the set :latest names, with the current compose.yml
# and the database's logins, as the installer makes it.
seed_db() {
    local pass
    pass=$(openssl rand -hex 16)
    printf '%s' "$pass" > /rig/admin-pass; chmod 600 /rig/admin-pass
    mkdir -p "$H/bin" "$H/data" "$H/ai-gateway-data" "$H/ai-engine-data" "$H/copilot-data"
    cp /rig/shared/compose.yml "$H/compose.yml"
    cp /rig/shared/nginx.conf /rig/shared/gateway.yaml /rig/shared/engine-seccomp.json \
       /rig/shared/engine-seccomp.LICENSE /rig/shared/engine-seccomp.source "$H/"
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
FP_MCP_ENABLED=true
COMPOSE_PROFILES=copilot,mcp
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
FP_MCP_TOKEN=$(openssl rand -hex 32)
FP_CONFIRM_SECRET=$(openssl rand -hex 32)
FP_CC_MACHINE_KEY=$(openssl rand -hex 32)
FP_GATEWAY_SECRET=$(openssl rand -hex 32)
FP_PG_ADMIN_PASSWORD=$(openssl rand -hex 24)
FP_PG_GATEWAY_PASSWORD=$(openssl rand -hex 24)
FP_PG_ENGINE_PASSWORD=$(openssl rand -hex 24)
FP_PG_COPILOT_PASSWORD=$(openssl rand -hex 24)
FP_PG_VIEWER_PASSWORD=$(openssl rand -hex 24)
FP_COOKIE_SECURE=false
FP_GATEWAY_WORKERS=1
FP_UPDATE_MODE=manual
FP_UPDATE_ROLLBACK=full
EOF
    chmod 600 "$H/.env"
    chown -R fp:fp "$H"
    asfp "FP_ADMIN_PASS=$pass docker compose $PROFILES pull -q" || return 1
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
    asfp "docker compose $PROFILES up -d" || return 1
    wait_healthy 420
}

wipe_stack() {
    (cd "$H" 2>/dev/null && docker compose $PROFILES down -t 30 >/dev/null 2>&1)
    for c in $CONTAINERS; do docker rm -f "$c" >/dev/null 2>&1; done
    docker volume rm falconpulsar-postgres-data >/dev/null 2>&1
    rm -rf "$H"
    docker images --format '{{.Repository}}:{{.Tag}}' | grep "^$REG/" | while read -r i; do docker image rm "$i" >/dev/null 2>&1; done
    docker system prune -af >/dev/null 2>&1
}

# mark_db <stage number> <stage name>: 100 points in Core, and one row with
# each service's record, wherever that is now.
mark_db() {
    local n="$1" name="$2" jwt pts code svc
    jwt=$(core_jwt)
    curl -sS -m 15 -o /dev/null -X POST -H "Authorization: Bearer $jwt" -H 'Content-Type: application/json' \
        -d '{"path":"rig/probe"}' http://127.0.0.1:7433/api/v1/assets
    curl -sS -m 15 -o /dev/null -X POST -H "Authorization: Bearer $jwt" -H 'Content-Type: application/json' \
        -d '{"asset":"rig/probe","name":"pv","data_type":"float64","deadband_type":"none"}' http://127.0.0.1:7433/api/v1/series
    pts=$(jq -nc --argjson n "$n" '{points:[range(0;100)|{timestamp:(1700000000000000000+($n*100000000000000)+(.*1000000000)),value:($n*1000+.)}]}')
    code=$(curl -sS -m 30 -o /tmp/mark.out -w '%{http_code}' -X POST -H "Authorization: Bearer $jwt" -H 'Content-Type: application/json' \
        -d "$pts" http://127.0.0.1:7433/api/v1/series/pv@rig/probe)
    [ "$code" = 201 ] || echo "mark: Core answered $code: $(cat /tmp/mark.out)"
    for svc in gateway engine copilot; do
        if [ "$(record_of "$svc")" = file ]; then
            asfp "sqlite3 '$(file_of "$svc")' \"create table if not exists rig_marks(stage text); insert into rig_marks values('$name');\"" \
                || echo "mark failed on $svc's file"
        else
            pg "create table if not exists $svc.rig_marks(stage text); insert into $svc.rig_marks values('$name');" >/dev/null \
                || echo "mark failed in schema $svc"
        fi
    done
}

# marks_of <service>: the stages marked in that service's record, in order.
marks_of() {
    if [ "$(record_of "$1")" = file ]; then
        asfp "sqlite3 '$(file_of "$1")' 'select group_concat(stage) from rig_marks;'" 2>&1
    else
        pg "select coalesce(string_agg(stage, ',' order by ctid), 'no-marks') from $1.rig_marks" | tail -1
    fi
}
# The database's own answer, whatever files exist.
db_marks_of() { pg "select coalesce(string_agg(stage, ',' order by ctid), 'no-marks') from $1.rig_marks" | tail -1; }
db_has_table() { pg "select count(*) from pg_tables where schemaname='$1' and tablename='$2'"; }
db_asides() { pg_in postgres "select coalesce(string_agg(datname, ' '), '') from pg_database where datname like 'falconpulsar_pre_restore_%'"; }

# build_set_db <name> <base set> [fail-service]: the base set with one small
# layer. Each service with a data folder writes a line there at every start;
# the Gateway also adds a table to its schema in the database, standing in for
# a migration. fail-service crashes that service at start.
build_set_db() {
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
        # A service that writes nothing and is not the one to crash keeps
        # the base image under the new name: some of them (the outside
        # assistant service) have no shell for a wrapper to run in.
        if [ -z "$dir" ] && [ "$s" != "$fail" ]; then
            docker pull -q "$REG/$s:$base" >/dev/null
            docker tag "$REG/$s:$base" "$REG/$s:$name"
            docker push -q "$REG/$s:$name" >/dev/null || { echo "push $s failed"; return 1; }
            docker image rm "$REG/$s:$name" "$REG/$s:$base" >/dev/null 2>&1
            rm -rf "$ctx"
            continue
        fi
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
        if [ "$s" = ai-gateway ]; then
            script="$script
python - <<'PY' 2>/dev/null || true
import os, psycopg
c = psycopg.connect(host=os.environ.get('FP_PG_HOST', 'postgres'), dbname='falconpulsar', user='gateway',
                    password=os.environ['FP_PG_GATEWAY_PASSWORD'], connect_timeout=20)
c.execute('create table if not exists gateway.rig_migrated_by_new(by text)')
c.execute(\"insert into gateway.rig_migrated_by_new values('$name')\")
c.commit()
PY
"
        fi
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
