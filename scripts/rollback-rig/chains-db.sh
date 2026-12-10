#!/bin/bash
# SPDX-License-Identifier: AGPL-3.0-only
# The rollback rig's scenarios for a stack with the database. Runs INSIDE the
# docker-in-docker container.
#   bash /rig/chains-db.sh <move|db|config|installer|second>
# Each chain starts from a fresh real stack and appends PASS/FAIL lines to
# /rig/out/results.txt.
#
#   move       set A keeps its records in SQLite files, set B in the database.
#              Update (the move), roll back across it, go forward again.
#   db         both sides keep their records in the database. Update, roll
#              back with fp rollback killed while it places the data, finish.
#   operator   an account in the stack's group and Docker's that does not own
#              the stack: fp says whose stack it is and gives the line that
#              runs it as the stack's account, never as root
#   config     the default point: the configuration and none of Core's
#              history. Update, roll back with Core's data left alone, go
#              forward, then the same with --with-history.
#   installer  the installer's Upgrade in place takes the point itself
#              (fp rollback --take / --settle), then fp rollback returns.
#   second     the move fails half way, the files change, and the second
#              attempt copies them in again (FP_DATABASE_MOVE=use-files);
#              then fp cleanup lists and removes what all of it kept.
. /rig/lib.sh
. /rig/dblib.sh

start_on() { # start_on <set>
    say "seeding a real stack on $1"
    wipe_stack
    release "$1"
    seed_db || { bad "seed failed"; docker ps -a; exit 1; }
    running_versions
    asfp "mkdir -p '$H/ai-engine-data/models' && head -c 50000000 /dev/urandom > '$H/ai-engine-data/models/rig-data.bin'"
    mark_db 1 before-update
    expect_eq "seed: Core holds the before-update points" "$(core_count 1)" 100
    IMG_0=$(running_images)
    SHA_0=$(stack_shas)
}

# ── Across the move ────────────────────────────────────────────────────────
move() {
    say "CHAIN move: update into the database, way back across it, forward again"
    start_on set-a
    local svc out rc p t_rollback
    for svc in gateway engine copilot; do
        expect_eq "m.1 before the update $svc keeps its record in a file" "$(record_of "$svc")" file
        expect_eq "m.2 $svc's file holds the before-update mark" "$(marks_of "$svc")" before-update
    done
    release set-b

    say "fp update --apply: the move"
    out=$(fp_new update --apply 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -30
    expect_eq "m.3 fp update --apply exits 0" "$rc" 0
    expect_contains "m.4 it names the way back" "$out" "fp rollback"
    wait_healthy 420
    expect_ne "m.5 the running images changed" "$(running_images)" "$IMG_0"
    p=$(ls "$H/rollback" | grep -v IN_PROGRESS | head -1)
    expect_eq "m.6 one point exists, applied" "$(jq -r .state "$H/rollback/$p/point.json")" applied
    expect_contains "m.7 the point's archive holds the database" "$(jq -r '.data.services|join(",")' "$H/rollback/$p/point.json")" postgres
    for svc in gateway engine copilot; do
        expect_eq "m.8 after the update $svc keeps its record in the database" "$(record_of "$svc")" db
    done
    expect_eq "m.9 the Gateway's mark came over with its file" "$(db_marks_of gateway)" before-update
    expect_ne "m.10 the files were renamed, not deleted" "$(ls "$H"/ai-gateway-data/*.migrated-* "$H"/ai-engine-data/db/*.migrated-* "$H"/copilot-data/*.migrated-* 2>/dev/null | wc -l | tr -d ' ')" 0

    say "writing on B, which a rollback must take out of the running stack"
    mark_db 2 after-update
    expect_eq "m.11 Core holds the after-update points on B" "$(core_count 2)" 100
    expect_eq "m.12 the Gateway's record holds both marks" "$(db_marks_of gateway)" "before-update,after-update"

    say "fp rollback, across the move"
    start_recorders
    t_rollback=$(date +%s)
    out=$(fp_new rollback --yes 2>&1); rc=$?
    stop_recorders
    say "fp rollback took $(( $(date +%s) - t_rollback )) s"
    printf '%s\n' "$out" | sed 's/^/    /'
    expect_eq "m.13 fp rollback exits 0" "$rc" 0
    wait_healthy 420
    expect_eq "m.14 every container runs the image it ran before" "$(running_images)" "$IMG_0"
    expect_eq "m.15 the stack files are byte for byte the earlier ones" "$(stack_shas)" "$SHA_0"
    for svc in gateway engine copilot; do
        expect_eq "m.16 $svc reads its file again" "$(record_of "$svc")" file
        expect_eq "m.17 $svc's file holds only the before-update mark" "$(marks_of "$svc")" before-update
    done
    expect_eq "m.18 Core returns the before-update points" "$(core_count 1)" 100
    expect_eq "m.19 Core does not return the after-update points" "$(core_count 2)" 0
    expect_eq "m.20 the database is the one from before the move: no Gateway marks table" "$(db_has_table gateway rig_marks)" 0
    expect_ne "m.21 the database B wrote is set aside, not dropped" "$(db_asides)" ""
    expect_eq "m.22 compose.yml was absent while data was placed" \
        "$(awk '$2=="data"{print $3}' "$OUT/phases.log" | sort -u)" compose-absent
    local guard_gone early
    guard_gone=$(awk '$2=="none"&&NR>1{print $1}' "$OUT/phases.log" | tail -1)
    early=$(awk -v g="$guard_gone" '$1<g{print $2}' "$OUT/events.log" | sort -u | tr '\n' ' ')
    expect_eq "m.23 only the database started before the data was fully placed" "$early" "/falconpulsar-postgres "
    expect_eq "m.24 the guard is gone" "$([ -e "$H/rollback/IN_PROGRESS" ] && echo there || echo gone)" gone

    say "work done on A after the rollback, then forward again"
    mark_db 3 after-rollback
    out=$(fp_new update --apply 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -14
    expect_eq "m.25 fp update --apply goes forward again" "$rc" 0
    wait_healthy 420
    expect_ne "m.26 the newer images run again" "$(running_images)" "$IMG_0"
    for svc in gateway engine copilot; do
        expect_eq "m.27 $svc keeps its record in the database again" "$(record_of "$svc")" db
    done
    expect_eq "m.28 the Gateway's record holds what A wrote after the rollback" "$(db_marks_of gateway)" "before-update,after-rollback"
    out=$(fp_new rollback --list 2>&1)
    expect_contains "m.29 a new point was taken" "$out" "applied"
}

# ── Database to database ───────────────────────────────────────────────────
db() {
    say "CHAIN db: both sides keep their records in the database"
    start_on set-b
    local svc out rc p t_rollback pid tries
    for svc in gateway engine copilot; do
        expect_eq "d.1 $svc keeps its record in the database" "$(record_of "$svc")" db
        expect_eq "d.2 $svc's record holds the before-update mark" "$(db_marks_of "$svc")" before-update
    done
    release canary-b

    say "fp update --apply"
    out=$(fp_new update --apply 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -20
    expect_eq "d.3 fp update --apply exits 0" "$rc" 0
    wait_healthy 420
    p=$(ls "$H/rollback" | grep -v IN_PROGRESS | head -1)
    expect_eq "d.4 one point exists, applied" "$(jq -r .state "$H/rollback/$p/point.json")" applied
    expect_contains "d.5 the point keeps the database's image" "$(jq -r '[.services[].name]|join(",")' "$H/rollback/$p/point.json")" postgres
    expect_ne "d.6 the new software ran on the data (canary fired)" "$(canary_lines_since 0 | wc -l | tr -d ' ')" 0
    expect_eq "d.7 the new Gateway changed its schema in the database" "$(db_has_table gateway rig_migrated_by_new)" 1
    mark_db 2 after-update
    for svc in gateway engine copilot; do
        expect_eq "d.8 $svc's record holds both marks" "$(db_marks_of "$svc")" "before-update,after-update"
    done

    say "fp rollback, killed with SIGKILL while it places the data"
    asfp "/rig/fp rollback --yes > /tmp/rollback-1.log 2>&1" &
    pid=$!; tries=0
    while [ "$(jq -r .phase "$H/rollback/IN_PROGRESS" 2>/dev/null)" != data ] && [ $tries -lt 4000 ]; do
        sleep 0.05; tries=$((tries + 1))
    done
    pkill -9 -f '/rig/fp rollback'; wait "$pid" 2>/dev/null
    sed 's/^/    /' /tmp/rollback-1.log | tail -5
    expect_eq "d.9 killed in the data phase" "$(jq -r .phase "$H/rollback/IN_PROGRESS" 2>/dev/null)" data
    expect_eq "d.10 compose.yml is off its path" "$([ -e "$H/compose.yml" ] && echo there || echo absent)" absent
    expect_eq "d.11 no service container exists (the database alone may)" \
        "$(docker ps -a --format '{{.Names}}' | grep '^falconpulsar-' | grep -vc '^falconpulsar-postgres$')" 0
    out=$(fp_new start 2>&1); rc=$?
    expect_ne "d.12 fp start refuses" "$rc" 0
    expect_contains "d.13 and says to finish the rollback" "$out" "fp rollback"
    out=$(asfp "docker compose $PROFILES up -d" 2>&1); rc=$?
    expect_ne "d.14 a bare docker compose up cannot start anything" "$rc" 0
    out=$(fp_new update --apply 2>&1); rc=$?
    expect_ne "d.15 fp update --apply refuses" "$rc" 0

    say "fp rollback again finishes it"
    start_recorders
    t_rollback=$(date +%s)
    out=$(fp_new rollback --yes 2>&1); rc=$?
    stop_recorders
    printf '%s\n' "$out" | sed 's/^/    /' | tail -30
    expect_eq "d.16 the second fp rollback exits 0" "$rc" 0
    wait_healthy 420
    expect_eq "d.17 every container runs the image it ran before" "$(running_images)" "$IMG_0"
    expect_eq "d.18 the stack files are the earlier ones" "$(stack_shas)" "$SHA_0"
    for svc in gateway engine copilot; do
        expect_eq "d.19 $svc's record holds only the before-update mark" "$(db_marks_of "$svc")" before-update
    done
    expect_eq "d.20 the Gateway's schema carries no change by the newer software" "$(db_has_table gateway rig_migrated_by_new)" 0
    expect_eq "d.21 Core returns the before-update points" "$(core_count 1)" 100
    expect_eq "d.22 Core does not return the after-update points" "$(core_count 2)" 0
    expect_eq "d.23 no new-software canary fired after the rollback began" "$(canary_lines_since "$t_rollback" | wc -l | tr -d ' ')" 0
    local aside
    aside=$(db_asides | awk '{print $NF}')
    expect_ne "d.24 the database the newer software wrote is set aside" "$aside" ""
    if [ -n "$aside" ]; then
        pg_in postgres "alter database $aside allow_connections true" >/dev/null
        expect_eq "d.25 and it holds the after-update mark" \
            "$(pg_in "$aside" "select string_agg(stage, ',' order by ctid) from gateway.rig_marks")" "before-update,after-update"
        pg_in postgres "alter database $aside allow_connections false" >/dev/null
    fi
    local guard_gone early
    guard_gone=$(awk '$2=="none"&&NR>1{print $1}' "$OUT/phases.log" | tail -1)
    early=$(awk -v g="$guard_gone" '$1<g{print $2}' "$OUT/events.log" | sort -u | tr '\n' ' ')
    expect_eq "d.26 only the database started before the data was fully placed" "$early" "/falconpulsar-postgres "
    expect_eq "d.27 the guard is gone" "$([ -e "$H/rollback/IN_PROGRESS" ] && echo there || echo gone)" gone

    say "a release that crashes: the point is the way back"
    release canary-badgw
    out=$(fp_new update --apply 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -8
    expect_ne "d.28 an update whose Gateway crashes fails" "$rc" 0
    expect_contains "d.29 and names the way back" "$out" "fp rollback"
    out=$(fp_new rollback --yes 2>&1); rc=$?
    expect_eq "d.30 fp rollback returns from the failed update" "$rc" 0
    wait_healthy 420
    expect_eq "d.31 every container runs the image it ran before" "$(running_images)" "$IMG_0"
    for svc in gateway engine copilot; do
        expect_eq "d.32 $svc's record holds only the before-update mark" "$(db_marks_of "$svc")" before-update
    done
}

# ── The default point: the configuration, and none of Core's history ───────
# archive_names <point>: the entries of the point's archive, one per line.
archive_names() { tar -tzf "$H/rollback/$1/data.tar.gz" 2>/dev/null; }

config() {
    say "CHAIN config: the default point keeps the configuration, and a rollback leaves Core's data alone"
    start_on set-b
    # The rig's .env asks for the full point, which the other chains check.
    # This chain runs on the default.
    asfp "sed -i '/^FP_UPDATE_ROLLBACK=/d' '$H/.env'"
    SHA_0=$(stack_shas)
    local svc out rc p names t_rollback
    release canary-b

    say "fp update --apply, on the default"
    out=$(fp_new update --apply 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -20
    expect_eq "c.1 fp update --apply exits 0" "$rc" 0
    expect_contains "c.2 it says the history stays where it is" "$out" "history stays where it is"
    expect_contains "c.3 it says the update replaces Core, and names the way to keep the history" "$out" "--with-history"
    wait_healthy 420
    p=$(ls "$H/rollback" | grep -v IN_PROGRESS | head -1)
    expect_eq "c.4 one point exists, applied" "$(jq -r .state "$H/rollback/$p/point.json")" applied
    expect_eq "c.5 the point says its archive is configuration only" "$(jq -r .data.scope "$H/rollback/$p/point.json")" config
    names=$(archive_names "$p")
    expect_eq "c.6 the archive holds nothing under core/" "$(printf '%s\n' "$names" | grep -c '^core/')" 0
    expect_eq "c.7 the archive holds none of Core's history" "$(printf '%s\n' "$names" | grep -cE '/(fractal|wal|blobs)/')" 0
    expect_eq "c.8 the archive holds a copy of Core's catalog" "$(printf '%s\n' "$names" | grep -c '^core-config/meta/catalog.fpm$')" 1
    expect_eq "c.9 the archive holds the database" "$(printf '%s\n' "$names" | grep -c '^postgres/')" 1
    expect_eq "c.10 the point does not list core among what it restores" "$(jq -r '.data.services|index("core")' "$H/rollback/$p/point.json")" null
    say "the archive: $(du -h "$H/rollback/$p/data.tar.gz" | cut -f1); Core's data directory: $(du -sh "$H/data" | cut -f1)"
    expect_ne "c.11 the new software ran on the data (canary fired)" "$(canary_lines_since 0 | wc -l | tr -d ' ')" 0

    mark_db 2 after-update
    expect_eq "c.12 Core holds the after-update points" "$(core_count 2)" 100
    for svc in gateway engine copilot; do
        expect_eq "c.13 $svc's record holds both marks" "$(db_marks_of "$svc")" "before-update,after-update"
    done

    say "fp rollback"
    t_rollback=$(date +%s)
    out=$(fp_new rollback --yes 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -30
    expect_eq "c.14 fp rollback exits 0" "$rc" 0
    expect_contains "c.15 the plan says Core's data directory is not touched" "$out" "Core's data directory is not touched"
    expect_contains "c.16 the end says it was left as it is" "$out" "Core's data directory was left as it is"
    wait_healthy 420
    expect_eq "c.17 every container runs the image it ran before" "$(running_images)" "$IMG_0"
    expect_eq "c.18 the stack files are the earlier ones" "$(stack_shas)" "$SHA_0"
    for svc in gateway engine copilot; do
        expect_eq "c.19 $svc's record holds only the before-update mark" "$(db_marks_of "$svc")" before-update
    done
    expect_eq "c.20 the Gateway's schema carries no change by the newer software" "$(db_has_table gateway rig_migrated_by_new)" 0
    # Core's data was not put back: what was written after the update is still there.
    expect_eq "c.21 Core still returns the before-update points" "$(core_count 1)" 100
    expect_eq "c.22 Core still returns the after-update points" "$(core_count 2)" 100
    expect_eq "c.23 Core's data directory was not set aside" "$(ls -d "$H"/data.pre-restore-* "$H"/data/.pre-restore-* 2>/dev/null | wc -l | tr -d ' ')" 0
    expect_eq "c.24 no new-software canary fired after the rollback began" "$(canary_lines_since "$t_rollback" | wc -l | tr -d ' ')" 0
    expect_eq "c.25 the guard is gone" "$([ -e "$H/rollback/IN_PROGRESS" ] && echo there || echo gone)" gone

    say "the older Core takes new points, keeps them across a restart, and fp update goes forward again"
    mark_db 3 after-rollback
    expect_eq "c.26 the older Core takes points written after the rollback" "$(core_count 3)" 100
    asfp "docker compose $PROFILES restart core" >/dev/null 2>&1
    wait_healthy 240
    expect_eq "c.27 and holds them after a restart" "$(core_count 3)" 100
    expect_eq "c.28 with everything written before" "$(core_count 1),$(core_count 2)" "100,100"
    out=$(fp_new update --apply 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -6
    expect_eq "c.29 fp update --apply goes forward again" "$rc" 0
    wait_healthy 420
    expect_eq "c.30 the newer Core holds every point" "$(core_count 1),$(core_count 2),$(core_count 3)" "100,100,100"

    say "--with-history: Core's whole data directory, and a rollback that puts it back"
    out=$(fp_new rollback --yes 2>&1); rc=$?
    expect_eq "c.31 fp rollback returns again" "$rc" 0
    wait_healthy 420
    out=$(fp_new update --apply --with-history 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -8
    expect_eq "c.32 fp update --apply --with-history exits 0" "$rc" 0
    wait_healthy 420
    p=$(ls "$H/rollback" | grep -v IN_PROGRESS | tail -1)
    expect_eq "c.33 its point says full" "$(jq -r .data.scope "$H/rollback/$p/point.json")" full
    expect_ne "c.34 its archive holds Core's history" "$(archive_names "$p" | grep -c '^core/fractal/')" 0
    mark_db 4 after-full-update
    expect_eq "c.35 Core holds the points written after it" "$(core_count 4)" 100
    out=$(fp_new rollback --yes 2>&1); rc=$?
    expect_eq "c.36 fp rollback exits 0" "$rc" 0
    wait_healthy 420
    expect_eq "c.37 a full point takes those points out of the running stack" "$(core_count 4)" 0
    expect_eq "c.38 and keeps what the point held" "$(core_count 1),$(core_count 2),$(core_count 3)" "100,100,100"
}

# ── The installer's Upgrade in place ───────────────────────────────────────
installer() {
    say "CHAIN installer: Upgrade in place takes the point, fp rollback returns"
    start_on set-b
    # The real fp_try_upgrade_fastpath; only the OS bootstrap of
    # linux/install.sh is left out, because the rig is not an Ubuntu host.
    cat > /rig/upgrade.sh <<'EOF'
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
EOF
    chmod 755 /rig/upgrade.sh
    local out rc p svc
    release canary-b

    say "the installer's upgrade, as root, with the installer's own fp"
    out=$(FP_LOCAL_FP_BINARY=/rig/fp FP_ASSUME_YES=1 bash /rig/upgrade.sh 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/\x1b\[[0-9;]*m//g; s/^/    /' | tail -30
    expect_eq "i.1 the upgrade exits 0" "$rc" 0
    expect_contains "i.2 it took a rollback point first" "$out" "Rollback point"
    wait_healthy 420
    p=$(ls "$H/rollback" | grep -v IN_PROGRESS | head -1)
    expect_eq "i.3 one point exists, applied" "$(jq -r .state "$H/rollback/$p/point.json" 2>/dev/null)" applied
    expect_eq "i.4 the point belongs to the stack's owner" "$(stat -c %U "$H/rollback/$p/point.json" 2>/dev/null)" fp
    expect_ne "i.5 the point has the data" "$(jq -r '.data.archive // ""' "$H/rollback/$p/point.json" 2>/dev/null)" ""
    expect_ne "i.6 the running images changed" "$(running_images)" "$IMG_0"
    mark_db 2 after-update

    say "fp rollback"
    out=$(fp_new rollback --yes 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -16
    expect_eq "i.7 fp rollback exits 0" "$rc" 0
    wait_healthy 420
    expect_eq "i.8 every container runs the image it ran before" "$(running_images)" "$IMG_0"
    for svc in gateway engine copilot; do
        expect_eq "i.9 $svc's record holds only the before-update mark" "$(db_marks_of "$svc")" before-update
    done
    expect_eq "i.10 Core does not return the after-update points" "$(core_count 2)" 0

    say "an upgrade that fails: the point learns it, and is the way back"
    release canary-badgw
    out=$(FP_LOCAL_FP_BINARY=/rig/fp FP_ASSUME_YES=1 bash /rig/upgrade.sh 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/\x1b\[[0-9;]*m//g; s/^/    /' | tail -10
    expect_ne "i.11 an upgrade whose Gateway crashes fails" "$rc" 0
    out=$(fp_new rollback --list 2>&1)
    expect_contains "i.12 the point is recorded as a failed update" "$out" "failed"
    out=$(fp_new rollback --yes 2>&1); rc=$?
    expect_eq "i.13 fp rollback returns from it" "$rc" 0
    wait_healthy 420
    expect_eq "i.14 every container runs the image it ran before" "$(running_images)" "$IMG_0"
}

# The Engine and Command Center copy only the tables they know into the
# database, so a mark that must survive that copy goes into one of those:
# the Engine's engine_settings, Command Center's meta, as rows "rig:<n>:<name>".
real_mark() { # real_mark engine|copilot <name>   (into the service's file)
    case "$1" in
        engine)  asfp "sqlite3 '$EN_DB' \"insert into engine_settings(key, value, updated_at) values('rig:' || (select count(*) from engine_settings where key like 'rig:%') || ':$2', 'x', '2026-01-01T00:00:00Z');\"" ;;
        copilot) asfp "sqlite3 '$CP_DB' \"insert into meta(key, value) values('rig:' || (select count(*) from meta where key like 'rig:%') || ':$2', 'x');\"" ;;
    esac || echo "mark failed on $1's file"
}
db_real_marks() { # db_real_marks engine|copilot   (the database's answer)
    local t=engine_settings; [ "$1" = copilot ] && t=meta
    pg "select coalesce(string_agg(substr(key, 7), ',' order by key), 'no-marks') from $1.$t where key like 'rig:%'" | tail -1
}

# ── A second attempt at the move, and what is kept afterwards ───────────────
second() {
    say "CHAIN second: a move that fails, a second attempt from the files, and fp cleanup"
    start_on set-a
    local svc out rc kept
    real_mark engine before-update
    real_mark copilot before-update

    say "an update whose Gateway crashes: the Engine and Command Center copy, then it fails"
    release canary-badgw
    out=$(fp_new update --apply 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -14
    expect_ne "s.1 the update fails" "$rc" 0
    for svc in engine copilot; do
        expect_eq "s.2 $svc's file is back under its own name" "$(record_of "$svc")" file
        expect_eq "s.3 and the database kept the copy $svc made" "$(db_real_marks "$svc")" before-update
    done

    say "the release is fixed; work was done in the Engine's file meanwhile"
    real_mark engine file-only
    release canary-b
    out=$(fp_new update --apply 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -12
    expect_ne "s.4 the second attempt stops" "$rc" 0
    expect_contains "s.5 it names the Engine's file" "$out" "$EN_DB"
    expect_contains "s.6 it offers the copy in the database" "$out" "FP_DATABASE_MOVE=use-database"
    expect_contains "s.7 it offers the files" "$out" "FP_DATABASE_MOVE=use-files"
    expect_eq "s.8 the Engine's file is untouched" "$(record_of engine)" file

    say "FP_DATABASE_MOVE=use-files"
    out=$(asfp "FP_DATABASE_MOVE=use-files /rig/fp update --apply" 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -24
    expect_eq "s.9 the update exits 0" "$rc" 0
    wait_healthy 420
    for svc in gateway engine copilot; do
        expect_eq "s.10 $svc keeps its record in the database" "$(record_of "$svc")" db
    done
    expect_eq "s.11 the Engine's record is the file's, with the later work" "$(db_real_marks engine)" "before-update,file-only"
    expect_eq "s.12 Command Center's record is the file's" "$(db_real_marks copilot)" before-update
    expect_eq "s.13 the Gateway's record came from its files" "$(db_marks_of gateway)" before-update
    kept=$(pg "select coalesce(string_agg(nspname, ' ' order by nspname), '') from pg_namespace where nspname like '%\_pre\_restore\_%'")
    expect_contains "s.14 the Engine's earlier copy is set aside" "$kept" "engine_pre_restore_"
    expect_contains "s.15 Command Center's earlier copy is set aside" "$kept" "copilot_pre_restore_"

    say "fp cleanup"
    out=$(fp_new cleanup 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /'
    expect_eq "s.16 fp cleanup exits 0" "$rc" 0
    expect_contains "s.17 it lists a renamed file" "$out" ".migrated-"
    expect_contains "s.18 it lists the backup made before the move" "$out" "before-database-"
    expect_contains "s.19 it lists what is set aside in the database" "$out" "schema engine_pre_restore_"
    expect_contains "s.20 it removed nothing" "$out" "0 can be removed"
    out=$(fp_new cleanup --apply --yes 2>&1); rc=$?
    expect_eq "s.21 fp cleanup --apply exits 0" "$rc" 0
    expect_ne "s.22 and nothing this young went" "$(ls "$H"/ai-engine-data/db/*.migrated-* 2>/dev/null | wc -l | tr -d ' ')" 0

    # The database stopped: no file whose record moved may go.
    docker stop -t 30 falconpulsar-ai-gateway falconpulsar-ai-engine falconpulsar-copilot falconpulsar-mcp >/dev/null 2>&1
    docker stop -t 30 falconpulsar-postgres >/dev/null 2>&1
    out=$(fp_new cleanup --apply --yes --older-than 0 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -8
    expect_contains "s.23 with the database stopped the renamed files stay" "$out" "could not be asked"
    expect_ne "s.24 and they are still there" "$(ls "$H"/ai-engine-data/db/*.migrated-* 2>/dev/null | wc -l | tr -d ' ')" 0
    asfp "docker compose $PROFILES up -d" >/dev/null 2>&1
    wait_healthy 420

    out=$(fp_new cleanup --apply --yes --older-than 0 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -6
    expect_eq "s.25 fp cleanup --apply --older-than 0 exits 0" "$rc" 0
    expect_eq "s.26 the renamed files are gone" \
        "$(ls "$H"/ai-gateway-data/*.migrated-* "$H"/ai-engine-data/db/*.migrated-* "$H"/copilot-data/*.migrated-* 2>/dev/null | wc -l | tr -d ' ')" 0
    expect_eq "s.27 the backup made before the move is gone" "$(ls "$H"/backups/before-database-* 2>/dev/null | wc -l | tr -d ' ')" 0
    expect_eq "s.28 nothing is set aside in the database" \
        "$(pg "select count(*) from pg_namespace where nspname like '%\_pre\_restore\_%'")" 0
    expect_ne "s.29 the rollback points are untouched" "$(ls "$H/rollback" | wc -l | tr -d ' ')" 0
    expect_eq "s.30 the Engine's record is whole" "$(db_real_marks engine)" "before-update,file-only"
    expect_eq "s.31 Core still holds its points" "$(core_count 1)" 100
    out=$(fp_new cleanup 2>&1)
    expect_contains "s.32 a second run finds nothing" "$out" "Nothing was kept"
    wait_healthy 120
}

# ── An operator who does not own the stack ─────────────────────────────────
#
# A Linux install is made with sudo and gives the stack to an account of its
# own. The person who installed works from another login, in that account's
# group and in Docker's: the stack's folder is 0750, so that login reads it
# and writes nothing in it. fp says so, and gives the line that runs it as the
# stack's account, never as root.
asop() { su op -s /bin/bash -c "cd /tmp; FP_HOME='$H' $*"; }
perm() { stat -c '%a %U %G' "$1" 2>/dev/null; }
the_line() { printf '%s\n' "$1" | grep -o 'sudo -u .* update --apply' | head -1; }

operator() {
    say "CHAIN operator: an account in the stack's group and Docker's, which does not own the stack"
    start_on set-b
    asfp "sed -i '/^FP_UPDATE_ROLLBACK=/d' '$H/.env'"
    command -v sudo >/dev/null 2>&1 || apk add -q sudo
    id op >/dev/null 2>&1 || adduser -D -s /bin/bash op
    addgroup op fp 2>/dev/null || true
    addgroup op docker 2>/dev/null || true
    printf 'op ALL=(ALL:ALL) NOPASSWD: ALL\n' > /etc/sudoers.d/op; chmod 440 /etc/sudoers.d/op
    chmod 750 "$H" "$H/data"
    chmod 640 "$H/.env"
    local out rc p before line
    release canary-b

    say "the operator updates from their own login"
    before=$(docker ps -q | sort | tr '\n' ' ')
    out=$(asop "/rig/fp update --apply" 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -16
    expect_ne "o.1 the update is refused" "$rc" 0
    expect_contains "o.2 fp says first whose stack this is" "$out" "This stack belongs to fp"
    expect_contains "o.3 and who is at the keyboard" "$out" "you are op"
    line=$(the_line "$out")
    expect_eq "o.4 the line to type runs fp as the stack's account" "$line" "sudo -u fp -H env FP_HOME=$H /rig/fp update --apply"
    expect_not_contains "o.5 no line runs fp as root" "$out" "sudo FP_HOME"
    expect_not_contains "o.6 no warning about a folder that was never made" "$out" "could not remove"
    expect_contains "o.7 it says nothing was changed" "$out" "nothing was changed"
    expect_eq "o.8 no container was replaced" "$(docker ps -q | sort | tr '\n' ' ')" "$before"

    say "the operator types the line"
    out=$(su op -s /bin/bash -c "cd /tmp; $line" 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | grep -v Container | tail -8
    expect_eq "o.9 it exits 0" "$rc" 0
    expect_not_contains "o.10 and says nothing about another account" "$out" "This stack belongs to"
    wait_healthy 420
    p=$(ls "$H/rollback" | grep -v IN_PROGRESS | head -1)
    expect_eq "o.11 the point is the stack's account's alone" "$(perm "$H/rollback/$p")" "700 fp fp"
    expect_eq "o.12 it is applied" "$(jq -r .state "$H/rollback/$p/point.json")" applied
    expect_eq "o.13 its archive holds a copy of Core's catalog" "$(archive_names "$p" | grep -c '^core-config/meta/catalog.fpm$')" 1
    expect_eq "o.14 nothing in the stack belongs to root" "$(find "$H" -user root 2>/dev/null | wc -l | tr -d ' ')" 0
    expect_eq "o.15 nothing in the stack belongs to the operator" "$(find "$H" -user op 2>/dev/null | wc -l | tr -d ' ')" 0

    say "a stack account that is not in Docker's group, as the Linux installer leaves it"
    delgroup fp docker
    release set-b
    out=$(asop "/rig/fp update --apply" 2>&1); rc=$?
    expect_ne "o.16 the update is refused" "$rc" 0
    line=$(the_line "$out")
    expect_eq "o.17 the line names Docker's group" "$line" "sudo -u fp -g docker -H env FP_HOME=$H /rig/fp update --apply"
    out=$(su op -s /bin/bash -c "cd /tmp; $line" 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | grep -v Container | tail -8
    expect_eq "o.18 the line exits 0" "$rc" 0
    wait_healthy 420
    expect_eq "o.19 one point is kept" "$(ls "$H/rollback" | grep -vc IN_PROGRESS)" 1
    expect_eq "o.20 nothing in the stack belongs to root" "$(find "$H" -user root 2>/dev/null | wc -l | tr -d ' ')" 0
    addgroup fp docker

    say "fp started as root"
    out=$(cd /tmp && FP_HOME="$H" /rig/fp rollback --list 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | head -8
    expect_contains "o.21 it says it is running as root" "$out" "fp is running as root"
    expect_contains "o.22 and gives the line for the stack's account" "$out" "sudo -u fp -H env FP_HOME=$H /rig/fp"
}

case "${1:-}" in
    move|db|config|operator|installer|second) "$1" ;;
    *) sed -n 4,19p "$0"; exit 2 ;;
esac
say "DONE $1: $(grep -c '^PASS' "$RESULTS") pass, $(grep -c '^FAIL' "$RESULTS") fail so far"
