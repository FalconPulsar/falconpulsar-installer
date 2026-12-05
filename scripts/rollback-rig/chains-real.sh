#!/bin/bash
# SPDX-License-Identifier: AGPL-3.0-only
# The rollback rig on a COPY of a real installation's data (rig.sh real <dir>).
# Runs INSIDE the rig's docker-in-docker container, with the container's
# network cut: a copy of real data must not read real devices, send mail or
# call a model provider. The chain refuses to start while the outside answers.
#
#   real   the copy runs on the last release that kept records in SQLite
#          files, with its own compose.yml and .env; the installer's Upgrade
#          in place moves it into the database; every table is counted on both
#          sides; fp rollback returns across the move; the installer moves it
#          again; fp cleanup lists what was kept.
#
# It prints table names and row counts, never a row. The copy, and the .env
# that came with it, are removed from the rig when the chain ends.
. /rig/lib.sh
. /rig/dblib.sh
REAL=/rig/real
COUNTS=/rig/out/real

cut_off() { ! timeout 6 curl -fsS -m 5 -o /dev/null https://registry-1.docker.io/v2/ 2>/dev/null && ! timeout 4 ping -c 1 -W 2 1.1.1.1 >/dev/null 2>&1; }

# count_files <label> [migrated]: table|rows for every SQLite file of the three
# services; with "migrated", only the files a service renamed after copying
# them (the file exactly as it was copied).
count_files() {
    python3 - "$H" "${2:-all}" > "$COUNTS/$1.txt" <<'PY'
import glob, os, re, sqlite3, sys
home, which = sys.argv[1], sys.argv[2]
stores = {"gateway": "ai-gateway-data/*.db*", "engine": "ai-engine-data/db/*.db*", "copilot": "copilot-data/*.db*"}
for service, pattern in stores.items():
    paths = sorted(glob.glob(os.path.join(home, pattern)))
    if which == "migrated":
        # A second move renames the file again: only the newest of each is the one last copied.
        newest = {}
        for path in paths:
            if ".migrated-" in os.path.basename(path) and not re.search(r"-(wal|shm|journal)$", path):
                newest[re.sub(r"\.migrated-\d{8}T\d{6}Z$", "", path)] = path
        paths = sorted(newest.values())
    for path in paths:
        name = os.path.basename(path)
        if re.search(r"-(wal|shm|journal)$", name) or ".pre-restore-" in name or "fpconfig-snapshot" in name:
            continue
        base = re.sub(r"\.migrated-\d{8}T\d{6}Z$", "", name)
        if which == "migrated" and base == name:
            continue
        try:
            con = sqlite3.connect(f"file:{path}?mode=ro", uri=True, timeout=30)
            tables = [r[0] for r in con.execute("select name from sqlite_master where type='table' and name not like 'sqlite_%'")]
            for t in tables:
                try:
                    n = con.execute(f'select count(*) from "{t}"').fetchone()[0]
                except sqlite3.Error as e:      # a virtual table whose module is not here
                    n = f"unreadable ({type(e).__name__})"
                print(f"{service}|{base}|{t}|{n}")
            con.close()
        except sqlite3.Error as e:
            print(f"{service}|{base}|<file>|unreadable ({e})")
PY
}

# count_db <label>: service|table|rows for the services' schemas.
count_db() {
    pg "select case when table_schema like 'gateway%' then 'gateway' else table_schema end || '|' || table_name || '|' ||
               (xpath('/row/c/text()', query_to_xml(format('select count(*) as c from %I.%I', table_schema, table_name), false, true, '')))[1]::text
          from information_schema.tables
         where table_schema in ('gateway', 'gateway_history', 'engine', 'copilot') and table_type = 'BASE TABLE'
         order by 1" > "$COUNTS/$1.txt"
}

# compare <files label> <db label>: every table of a file against the database.
compare() {
    python3 - "$COUNTS/$1.txt" "$COUNTS/$2.txt" <<'PY'
import collections, sys
files, db = collections.defaultdict(int), {}
odd = []
for line in open(sys.argv[1]):
    service, base, table, n = line.rstrip("\n").split("|")
    if not n.isdigit():
        odd.append(f"{service} {base} {table}: {n}"); continue
    # Two of the Gateway's files had a table of this name; this one's rows
    # went to another name in the shared schema.
    if (service, base, table) == ("gateway", "user_memory.db", "saved_queries"):
        table = "user_saved_queries"
    files[(service, table)] += int(n)
for line in open(sys.argv[2]):
    service, table, n = line.rstrip("\n").split("|")
    db[(service, table)] = db.get((service, table), 0) + int(n)
# Left behind on purpose: the Engine's `profiles`, which nothing has read since v1.
dropped = {("engine", "profiles")}
# Gateway 0.1.4-alpha.184 cuts a score's key to 1,500 bytes, and of two keys
# that are then alike keeps the first. Later Gateways keep both.
known = {("gateway", "entity_scores")}
fewer, absent, rows_f, rows_d, same, more, notes = [], [], 0, 0, 0, 0, []
for (service, table), n in sorted(files.items()):
    there = db.get((service, table))
    rows_f += n
    if there is None:
        if (service, table) in dropped: notes.append(f"{service}.{table}: {n} rows, not carried on purpose")
        else: absent.append(f"{service}.{table} ({n} rows in the file)")
        continue
    rows_d += there
    if there < n and (service, table) in known: notes.append(f"{service}.{table}: file {n}, database {there} (known limit of the released Gateway)")
    elif there < n: fewer.append(f"{service}.{table}: file {n}, database {there}")
    elif there == n: same += 1
    else: more += 1
print(f"tables in the files {len(files)}; rows in the files {rows_f}; the same tables in the database hold {rows_d} rows")
print(f"tables with the same count {same}; with more in the database {more}; with fewer {len(fewer)}; not in the database {len(absent)}")
for line in fewer: print("  FEWER  " + line)
for line in absent: print("  ABSENT " + line)
for line in odd: print("  ODD    " + line)
for line in notes: print("  NOTE   " + line)
print(f"RESULT fewer={len(fewer)} absent_with_rows={sum(1 for a in absent if '(0 rows' not in a)}")
PY
}

timed() { # timed <what> <command…>: runs it, says how long it took
    local what="$1" t0; shift; t0=$(date +%s)
    "$@"; local rc=$?
    say "$what took $(( $(date +%s) - t0 )) s"
    return $rc
}

real() {
    say "CHAIN real: a copy of a real installation, across the move and back"
    [ -d "$REAL/data" ] || { bad "r.0 no copy at $REAL (rig.sh real <dir> puts it there)"; exit 1; }
    if ! cut_off; then bad "r.0 the outside answers: the network must be cut before real data runs"; exit 1; fi
    ok "r.0 the outside does not answer"
    mkdir -p "$COUNTS"
    wipe_stack
    release set-a
    local out rc svc p

    say "placing the copy as a Linux site has it: owned by the stack's user"
    mkdir -p "$H"
    # Its own compose.yml, from before the database: the upgrade replaces it.
    cp "$REAL/compose.yml" "$H/compose.yml"
    cp /rig/shared/nginx.conf /rig/shared/engine-seccomp.json /rig/shared/engine-seccomp.LICENSE /rig/shared/engine-seccomp.source "$H/"
    for d in data ai-gateway-data ai-engine-data copilot-data; do mv "$REAL/$d" "$H/$d"; done
    cp "$REAL/gateway.yaml" "$H/gateway.yaml"
    # The fp a site has before the upgrade: the released one.
    mkdir -p "$H/bin"; cp /rig/fp-main "$H/bin/fp"; chmod 755 "$H/bin/fp"
    [ -f "$REAL/auth-policy.json" ] && cp "$REAL/auth-policy.json" "$H/auth-policy.json"
    # The embedding model needs about 2 GB the rig does not have; the stores are unaffected.
    sed -i 's#^\( *embedding_model:\).*#\1 "rig/no-model"#' "$H/gateway.yaml"
    # The installation's own .env, with the places and the registry of the rig.
    python3 - "$REAL/.env" "$H/.env" "$H" "$REG" <<'PY'
import sys
src, dst, home, reg = sys.argv[1:5]
over = {
    "FP_DATA_DIR": f"{home}/data", "FP_GATEWAY_DATA_DIR": f"{home}/ai-gateway-data", "FP_ENGINE_DATA_DIR": f"{home}/ai-engine-data",
    "FP_COPILOT_DATA_DIR": f"{home}/copilot-data", "FP_GATEWAY_CONFIG": f"{home}/gateway.yaml", "FP_HOME": home,
    "FP_UID": "1000", "FP_GID": "1000", "FP_REGISTRY": reg, "FP_VERSION": "latest", "FP_COPILOT_IMAGE_TAG": "latest",
    "FP_PUBLIC_HOST": "localhost", "FP_GATEWAY_WORKERS": "1", "FP_UPDATE_MODE": "manual", "FP_COOKIE_SECURE": "false",
    "COMPOSE_PROFILES": "copilot,mcp", "FP_COPILOT_ENABLED": "true", "FP_MCP_ENABLED": "true", "FP_AI_ENGINE_ENABLED": "true",
    "FP_AI_GATEWAY_ENABLED": "true",
}
keep = []
for line in open(src):
    key = line.split("=", 1)[0].strip()
    if key in over or key.endswith("_PORT"):
        continue
    keep.append(line if line.endswith("\n") else line + "\n")
with open(dst, "w") as f:
    f.writelines(keep)
    for k, v in over.items():
        f.write(f"{k}={v}\n")
PY
    chmod 600 "$H/.env"
    chown -R fp:fp "$H"
    say "the copy: $(du -sh "$H/data" | cut -f1) Core, $(du -sh "$H/ai-gateway-data" | cut -f1) Gateway, $(du -sh "$H/ai-engine-data" | cut -f1) Engine, $(du -sh "$H/copilot-data" | cut -f1) Command Center; $(find "$H/data" -type f | wc -l | tr -d ' ') Core files"

    local named="core ui ai-gateway ai-engine copilot mcp"
    asfp "docker compose $PROFILES pull -q $named" || { bad "r.1 pull failed"; return 1; }
    timed "starting the last release that keeps records in files" asfp "docker compose $PROFILES up -d $named >/dev/null 2>&1"
    CONTAINERS="falconpulsar-core falconpulsar-ui falconpulsar-ai-gateway falconpulsar-ai-engine falconpulsar-copilot falconpulsar-mcp"
    wait_healthy 900; rc=$?
    expect_eq "r.1 the copy runs on the earlier release" "$rc" 0
    [ "$rc" = 0 ] || { docker ps -a --format '{{.Names}} {{.Status}}'; for c in $CONTAINERS; do echo "--- $c"; docker logs --tail 15 "$c" 2>&1 | cut -c1-300; done; return 1; }
    count_files before
    say "before: $(wc -l < "$COUNTS/before.txt" | tr -d ' ') tables in $(cut -d'|' -f1,2 "$COUNTS/before.txt" | sort -u | wc -l | tr -d ' ') files"
    cut -d'|' -f1,2 "$COUNTS/before.txt" | sort | uniq -c | sed 's/^/    /'

    say "the installer's Upgrade in place: the move, with the data backed up first"
    cat > /rig/upgrade.sh <<'UP'
#!/bin/bash
export REPO_ROOT=/rig
FP_HOME=/home/fp/falconpulsar
. /rig/shared/lib/common.sh
. /rig/shared/lib/bootstrap.sh
. /rig/shared/lib/registry_auth.sh
. /rig/shared/lib/existing.sh
trap - ERR
set +e
fp_registry_ensure_access() { return 0; }
FP_INSTALL_ACTION=upgrade
fp_try_upgrade_fastpath "$FP_HOME"; rc=$?
echo "fastpath rc=$rc"
exit "$rc"
UP
    chmod 755 /rig/upgrade.sh
    release set-b
    out=$(timed "the installer's upgrade" env FP_LOCAL_FP_BINARY=/rig/fp FP_ASSUME_YES=1 bash /rig/upgrade.sh 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/\x1b\[[0-9;]*m//g; s/^/    /' | tail -45
    expect_eq "r.2 the upgrade exits 0" "$rc" 0
    [ "$rc" = 0 ] || return 1
    CONTAINERS="falconpulsar-core falconpulsar-ui falconpulsar-ai-gateway falconpulsar-ai-engine falconpulsar-copilot falconpulsar-mcp falconpulsar-postgres"
    wait_healthy 900
    expect_eq "r.3 every service is healthy on the new release" "$?" 0
    p=$(ls "$H/rollback" | grep -v IN_PROGRESS | head -1)
    expect_eq "r.4 one point exists, applied" "$(jq -r .state "$H/rollback/$p/point.json")" applied
    say "the point: $(du -sh "$H/rollback/$p" | cut -f1); the backup before the move: $(du -sh "$H"/backups/before-database-* 2>/dev/null | cut -f1 | tr '\n' ' ')"
    for svc in engine copilot; do
        expect_eq "r.5 $svc keeps its record in the database" "$(record_of "$svc")" db
    done
    out=""
    for f in ai_config confirm_ids conversations knowledge outside proposals ssr user_memory watches; do
        [ -f "$H/ai-gateway-data/$f.db" ] && out="$out $f.db"
    done
    expect_eq "r.5 no store of the Gateway is left under its own name" "$out" ""
    count_files moved migrated; count_db after-move
    out=$(compare moved after-move); printf '%s\n' "$out" | sed 's/^/    /'
    expect_contains "r.6 no table has fewer rows in the database than in its file" "$out" "RESULT fewer=0 absent_with_rows=0"
    say "the database: $(pg "select pg_size_pretty(pg_database_size('falconpulsar'))")"

    say "fp rollback, across the move"
    out=$(timed "fp rollback" fp_new rollback --yes 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -30
    if [ "$rc" != 0 ] && [ "$(jq -r '.data.archive // ""' "$H/rollback/$p/point.json")" = "" ]; then
        # A site with no backup key: the installer's point holds the software
        # only, and the data comes from the backup made before the move.
        say "the point holds no data (this installation has no backup key): fp rollback --data <the backup made before the move>"
        ok "r.7a fp rollback without the data asks for a choice instead of guessing"
        out=$(timed "fp rollback --data" fp_new rollback --yes --data "$(ls "$H"/backups/before-database-*.tar.gz | head -1)" 2>&1); rc=$?
        printf '%s\n' "$out" | sed 's/^/    /' | tail -30
    fi
    expect_eq "r.7 fp rollback exits 0" "$rc" 0
    CONTAINERS="falconpulsar-core falconpulsar-ui falconpulsar-ai-gateway falconpulsar-ai-engine falconpulsar-copilot falconpulsar-mcp"
    wait_healthy 900
    expect_eq "r.8 every service is healthy on the earlier release" "$?" 0
    count_files after-rollback
    out=$(python3 - "$COUNTS/before.txt" "$COUNTS/after-rollback.txt" <<'PY'
import sys
def read(p):
    d = {}
    for line in open(p):
        s, b, t, n = line.rstrip("\n").split("|")
        if n.isdigit(): d[(s, b, t)] = int(n)
    return d
a, b = read(sys.argv[1]), read(sys.argv[2])
# The Engine deletes its oldest runs as it works (its retention sweep), so
# that table may be shorter by the time it is counted again.
swept = {("engine", "fp-agentics.db", "runs")}
lost = [f"{k}: before {v}, now {b.get(k)}" for k, v in sorted(a.items()) if b.get(k, -1) < v and k not in swept]
print(f"tables before {len(a)}, now {len(b)}; rows before {sum(a.values())}, now {sum(b.values())}")
for l in lost: print("  LOST " + l)
for k in sorted(swept):
    if b.get(k, -1) < a.get(k, 0): print(f"  NOTE {k}: before {a[k]}, now {b.get(k)} (the Engine's own retention sweep)")
print(f"RESULT lost={len(lost)}")
PY
)
    printf '%s\n' "$out" | sed 's/^/    /'
    expect_contains "r.9 every file is back with at least the rows it had" "$out" "RESULT lost=0"
    expect_eq "r.10 Core answers" "$(curl -s -m 10 -o /dev/null -w '%{http_code}' http://127.0.0.1:7433/health)" 200

    say "forward again"
    # The way back returned the stack files from before the database, so the
    # way forward is the installer again, as it was the first time.
    out=$(timed "the installer's second upgrade" env FP_LOCAL_FP_BINARY=/rig/fp FP_ASSUME_YES=1 bash /rig/upgrade.sh 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/\x1b\[[0-9;]*m//g; s/^/    /' | tail -25
    case "$out" in *FP_DATABASE_MOVE=use-files*)
        # The archive from before the move holds no database, so the database
        # kept the copy of the first move while the files came back: the
        # upgrade stops and asks. After a rollback the files are the record.
        ok "r.11a the second upgrade stops: the files are back and the database still holds the first copy"
        out=$(timed "the second upgrade, FP_DATABASE_MOVE=use-files" env FP_DATABASE_MOVE=use-files FP_LOCAL_FP_BINARY=/rig/fp FP_ASSUME_YES=1 bash /rig/upgrade.sh 2>&1); rc=$?
        printf '%s\n' "$out" | sed 's/\x1b\[[0-9;]*m//g; s/^/    /' | grep -v 'Container \|starting' | tail -25 ;;
    esac
    expect_eq "r.11 the update applies again" "$rc" 0
    CONTAINERS="falconpulsar-core falconpulsar-ui falconpulsar-ai-gateway falconpulsar-ai-engine falconpulsar-copilot falconpulsar-mcp falconpulsar-postgres"
    wait_healthy 900
    expect_eq "r.12 every service is healthy" "$?" 0
    count_files moved-again migrated; count_db after-second-move
    out=$(compare moved-again after-second-move); printf '%s\n' "$out" | sed 's/^/    /'
    expect_contains "r.13 again no table has fewer rows in the database" "$out" "RESULT fewer=0 absent_with_rows=0"

    say "fp cleanup"
    out=$(fp_new cleanup 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | grep -vE '^ +/' | tail -12
    expect_eq "r.14 fp cleanup lists what was kept" "$rc" 0
    say "disk: $(du -sh "$H" | cut -f1) under the stack's folder"
}

case "${1:-}" in
    real) real; rc=$? ;;
    *) sed -n 3,14p "$0"; exit 2 ;;
esac
# The copy and its .env do not stay in the rig.
wipe_stack >/dev/null 2>&1
rm -rf "$H" "$REAL"
say "DONE real: $(grep -c '^PASS' "$RESULTS") pass, $(grep -c '^FAIL' "$RESULTS") fail so far; the copy is removed"
