#!/bin/bash
# SPDX-License-Identifier: AGPL-3.0-only
# The rollback rig's scenarios. Runs INSIDE the docker-in-docker container.
#   bash /rig/chains.sh <chain>
# Each chain starts from a fresh real stack on set-a and appends PASS/FAIL lines
# to /rig/out/results.txt.
. /rig/lib.sh

# Prepares a stack on A with data, then a release of B waiting in the registry.
start_on_a() {
    say "seeding a real stack on set A"
    wipe_stack
    release set-a
    seed "${1:-/rig/compose-old.yml}" || { bad "seed failed"; docker ps -a; exit 1; }
    running_versions
    # Enough data that each phase can be seen, and the backup timed.
    asfp "mkdir -p '$H/ai-engine-data/models' && head -c 100000000 /dev/urandom > '$H/ai-engine-data/models/rig-data.bin'"
    mark 1 before-update
    expect_eq "seed: Core holds the before-update points" "$(core_count 1)" 100
    IMG_A=$(running_images)
    SHA_A=$(stack_shas)
    SCHEMA_GW_A=$(db_schema "$GW_DB")
    SCHEMA_EN_A=$(db_schema "$EN_DB")
    SCHEMA_CP_A=$(db_schema "$CP_DB")
}

# ── Chain 1: the whole way there and back, on the normal `fp update --apply` ──
chain1() {
    say "CHAIN 1: update, way back, forward again"
    start_on_a
    release canary-b

    local out rc used_before used_after t_rollback p
    say "evidence: does the real Command Center stop on SIGTERM? (set A, no canary)"
    local s0 s1; s0=$(date +%s); docker stop -t 15 falconpulsar-copilot >/dev/null; s1=$(date +%s)
    echo "    falconpulsar-copilot $(docker inspect --format '{{index .Config.Labels "org.opencontainers.image.version"}}' falconpulsar-copilot): stopped in $((s1 - s0)) s, exit $(docker inspect --format '{{.State.ExitCode}}' falconpulsar-copilot)"
    asfp "docker compose --profile copilot up -d" >/dev/null 2>&1; wait_healthy 120

    say "fp update (check) sees the release"
    out=$(fp_new update 2>&1); rc=$?
    expect_contains "1.1 fp update reports an update available" "$out" "update available"

    say "fp update --apply"
    used_before=$(docker_used_kb)
    start_recorders
    out=$(fp_new update --apply 2>&1); rc=$?
    stop_recorders
    printf '%s\n' "$out" | sed 's/^/    /' | tail -25
    expect_eq "1.2 fp update --apply exits 0" "$rc" 0
    expect_contains "1.3 it says what it kept" "$out" "fp-before-"
    expect_contains "1.4 it names the way back" "$out" "fp rollback"
    IMG_B=$(running_images)
    expect_ne "1.5 the running images changed" "$IMG_B" "$IMG_A"
    p=$(ls "$H/rollback" | grep -v IN_PROGRESS | head -1)
    expect_eq "1.6 one point exists" "$(ls "$H/rollback" | grep -vc IN_PROGRESS)" 1
    expect_eq "1.7 point state is applied" "$(jq -r .state "$H/rollback/$p/point.json")" applied
    local c img
    for c in core ui ai-gateway ai-engine copilot; do
        img=$(jq -r ".services[]|select(.name==\"$c\")|.image_id" "$H/rollback/$p/point.json")
        expect_eq "1.8 $c's old image is still here under the keep tag" \
            "$(docker image inspect --format '{{.Id}}' "$REG/$c:fp-before-$p" 2>&1)" "$img"
    done
    expect_eq "1.9 the keep tags name exactly the images A ran" \
        "$(for c in $CONTAINERS; do s=${c#falconpulsar-}; printf '%s=%s\n' "$c" "$(jq -r ".services[]|select(.name==\"$s\")|.image_id" "$H/rollback/$p/point.json")"; done)" "$IMG_A"
    expect_eq "1.10 no dangling image" "$(dangling_images)" 0
    expect_eq "1.11 the kept .env copy is private" "$(stat -c %a "$H/rollback/$p/stack/.env")" 600
    expect_eq "1.12 the rollback directory is private" "$(stat -c %a "$H/rollback")" 700
    expect_ne "1.13 the archive exists" "$(stat -c %s "$H/rollback/$p/data.tar.gz" 2>/dev/null || echo 0)" 0
    wait_healthy 240
    used_after=$(docker_used_kb)
    say "disk: docker went from $((used_before / 1024)) MB to $((used_after / 1024)) MB; archive $(du -h "$H/rollback/$p/data.tar.gz" | cut -f1)"
    docker system df -v | grep -E 'REPOSITORY|fp-before-|:latest' | grep -v 'falconpulsar-' | sed 's/^/    /'

    # Docker's filter lists the kept images as dangling (see lib.sh), so does an
    # operator's routine prune take them, and the way back with them?
    say "an operator runs docker image prune"
    docker image prune -f 2>&1 | tail -2 | sed 's/^/    /'
    for c in core ui ai-gateway ai-engine copilot; do
        expect_eq "1.13b $c's kept image survives docker image prune" \
            "$(docker image inspect --format '{{.Id}}' "$REG/$c:fp-before-$p" 2>&1)" \
            "$(jq -r ".services[]|select(.name==\"$c\")|.image_id" "$H/rollback/$p/point.json")"
    done
    expect_ne "1.14 the new software really ran on the data (canary fired)" "$(canary_lines_since 0 | wc -l)" 0
    expect_eq "1.15 the gateway database was migrated by B" "$(db_has_migration "$GW_DB")" 1
    running_versions

    say "writing data on B, which a rollback must take out of the running stack"
    mark 2 after-update
    expect_eq "1.16 Core holds the after-update points on B" "$(core_count 2)" 100
    SCHEMA_GW_B=$(db_schema "$GW_DB")
    expect_ne "1.17 B changed the gateway's schema" "$SCHEMA_GW_B" "$SCHEMA_GW_A"

    say "a no-op fp update --apply keeps the point"
    local before_point; before_point=$(cat "$H/rollback/$p/point.json" | sha256sum)
    out=$(fp_new update --apply 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -6
    expect_eq "1.18 no-op update exits 0" "$rc" 0
    expect_contains "1.19 no-op update says so" "$out" "no new rollback point"
    expect_eq "1.20 the point is still the only one" "$(ls "$H/rollback" | grep -vc IN_PROGRESS)" 1
    expect_eq "1.21 the point is untouched" "$(sha256sum < "$H/rollback/$p/point.json")" "$before_point"
    wait_healthy 240

    say "fp rollback"
    start_recorders
    t_rollback=$(date +%s)
    out=$(fp_new rollback --yes 2>&1); rc=$?
    stop_recorders
    say "fp rollback took $(( $(date +%s) - t_rollback )) s"
    printf '%s\n' "$out" | sed 's/^/    /'
    expect_eq "1.22 fp rollback exits 0" "$rc" 0
    say "phases seen while it ran:"; sed 's/^/    /' "$OUT/phases.log"
    say "container starts during the rollback:"; sed 's/^/    /' "$OUT/events.log"

    expect_eq "1.23 every container runs its A image" "$(running_images)" "$IMG_A"
    expect_eq "1.24 stack files are byte for byte A's" "$(stack_shas)" "$SHA_A"
    wait_healthy 240
    expect_eq "1.25 gateway database: only the before-update mark" "$(db_marks "$GW_DB")" before-update
    expect_eq "1.26 engine database: only the before-update mark" "$(db_marks "$EN_DB")" before-update
    expect_eq "1.27 copilot database: only the before-update mark" "$(db_marks "$CP_DB")" before-update
    expect_eq "1.28 gateway schema is A's, not migrated" "$SCHEMA_GW_A" "$(db_schema "$GW_DB")"
    expect_eq "1.29 engine schema is A's" "$SCHEMA_EN_A" "$(db_schema "$EN_DB")"
    expect_eq "1.30 copilot schema is A's" "$SCHEMA_CP_A" "$(db_schema "$CP_DB")"
    expect_eq "1.31 the gateway database carries no migration by B" "$(db_has_migration "$GW_DB")" 0
    expect_eq "1.32 no new-software canary fired after the rollback began" "$(canary_lines_since "$t_rollback" | wc -l)" 0
    expect_eq "1.33 Core returns the before-update points" "$(core_count 1)" 100
    expect_eq "1.34 Core does not return the after-update points" "$(core_count 2)" 0

    # The phases: compose.yml was absent for the whole of the data placement.
    expect_eq "1.35 compose.yml was absent while data was placed" \
        "$(awk '$2=="data"{print $3}' "$OUT/phases.log" | sort -u)" compose-absent
    # Every container start during the rollback came after the guard was gone and used an A image.
    local guard_gone; guard_gone=$(awk '$2=="none"&&NR>1{print $1}' "$OUT/phases.log" | tail -1)
    expect_eq "1.36 no container started before the data was fully placed" \
        "$(awk -v g="$guard_gone" '$1<g' "$OUT/events.log" | wc -l | tr -d ' ')" 0
    local a_ids; a_ids=$(printf '%s\n' "$IMG_A" | cut -d= -f2 | sort -u | tr '\n' '|')
    expect_eq "1.37 every container started during the rollback ran an A image" \
        "$(awk '{print $3}' "$OUT/events.log" | grep -cvE "^(${a_ids%|})$")" 0
    expect_ne "1.38 the recorder saw the starts" "$(wc -l < "$OUT/events.log" | tr -d ' ')" 0

    # What was replaced is set aside, and holds what B wrote.
    local aside; aside=$(ls -d "$H"/ai-gateway-data/ai_config.db.pre-restore-* 2>/dev/null | head -1)
    expect_ne "1.39 the gateway database B wrote is set aside" "$aside" ""
    if [ -n "$aside" ]; then
        expect_eq "1.40 and it holds the after-update mark" "$(asfp "sqlite3 '$aside' 'select group_concat(stage) from rig_marks;'")" "before-update,after-update"
    fi
    expect_ne "1.41 Core's data B wrote is set aside" "$(ls -d "$H"/data.pre-restore-* 2>/dev/null | head -1)" ""
    expect_eq "1.42 B's stack files are kept" "$(ls "$H/rollback/$p"/replaced-*/compose.yml >/dev/null 2>&1 && echo yes || echo missing)" yes
    expect_ne "1.43 B's container logs are kept" "$(ls "$H/rollback/$p"/replaced-*/logs/*.log 2>/dev/null | wc -l)" 0
    expect_eq "1.44 B's images are gone and nothing dangles" "$(dangling_images)" 0
    expect_eq "1.45 the guard is gone" "$([ -e "$H/rollback/IN_PROGRESS" ] && echo there || echo gone)" gone

    say "does it stay on A?"
    out=$(fp_new stop 2>&1); rc=$?; expect_eq "1.46 fp stop exits 0" "$rc" 0
    out=$(fp_new start 2>&1); rc=$?; expect_eq "1.47 fp start exits 0" "$rc" 0
    wait_healthy 240
    expect_eq "1.48 after fp stop and fp start: still A" "$(running_images)" "$IMG_A"
    expect_eq "1.49 still no canary on the data" "$(canary_lines_since "$t_rollback" | wc -l)" 0
    out=$(fp_new restart 2>&1); wait_healthy 240
    expect_eq "1.50 after fp restart: still A" "$(running_images)" "$IMG_A"

    say "credentials still work on A: the gateway token against the restored Core"
    local api_key; api_key=$(sed -n 's/^FP_API_KEY=//p' "$H/.env" | tail -1)
    expect_eq "1.51 Core accepts the restored .env's gateway token" \
        "$(curl -s -o /dev/null -m 10 -w '%{http_code}' -H "Authorization: Bearer $api_key" http://127.0.0.1:7433/api/v1/series)" 200
    expect_eq "1.52 the gateway answers" "$(curl -s -o /dev/null -m 10 -w '%{http_code}' http://127.0.0.1:7436/health)" 200
    expect_eq "1.53 the UI answers" "$(curl -s -o /dev/null -m 10 -w '%{http_code}' http://127.0.0.1/)" 200

    say "fp update still sees the newer release, and going forward works"
    out=$(fp_new update 2>&1)
    expect_contains "1.54 fp update reports the update again" "$out" "update available"
    expect_contains "1.55 fp update names the way back" "$out" "Way back"
    mark 3 after-rollback
    release canary-c
    out=$(fp_new update --apply 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -12
    expect_eq "1.56 fp update --apply goes forward again" "$rc" 0
    wait_healthy 240
    local p2; p2=$(ls "$H/rollback" | grep -v IN_PROGRESS | sort | tail -1)
    expect_ne "1.57 a new point replaced the old one" "$p2" "$p"
    expect_eq "1.58 exactly one point remains" "$(ls "$H/rollback" | grep -vc IN_PROGRESS)" 1
    expect_eq "1.59 the older point's tags are gone" "$(docker images --format '{{.Tag}}' | grep -c "fp-before-$p")" 0
    expect_eq "1.60 the new tags name A" "$(docker image inspect --format '{{.Id}}' "$REG/core:fp-before-$p2")" "$(printf '%s\n' "$IMG_A" | sed -n 's/^falconpulsar-core=//p')"
    expect_eq "1.61 no dangling image after going forward" "$(dangling_images)" 0
    expect_eq "1.62 data written on A survived going forward" "$(core_count 3)" 100

    say "the next release replaces the point and A's images leave the disk"
    release canary-d
    local a_core; a_core=$(printf '%s\n' "$IMG_A" | sed -n 's/^falconpulsar-core=//p')
    out=$(fp_new update --apply 2>&1); rc=$?
    expect_eq "1.63 a further update exits 0" "$rc" 0
    wait_healthy 240
    expect_eq "1.64 one point remains" "$(ls "$H/rollback" | grep -vc IN_PROGRESS)" 1
    expect_eq "1.65 A's image left the disk" "$(docker image inspect "$a_core" >/dev/null 2>&1 && echo there || echo gone)" gone
    expect_eq "1.66 no dangling image" "$(dangling_images)" 0
    say "disk now: one set kept, one running"
    docker system df -v | grep -E 'REPOSITORY|fp-before-|:latest' | sed 's/^/    /'

    say "fp rollback --list and --forget"
    fp_new rollback --list | sed 's/^/    /'
    used_before=$(docker_used_kb)
    out=$(fp_new rollback --forget 2>&1); rc=$?
    expect_ne "1.67 --forget without --yes in a script refuses" "$rc" 0
    out=$(fp_new rollback --forget --yes 2>&1); rc=$?
    expect_eq "1.68 --forget --yes exits 0" "$rc" 0
    expect_eq "1.69 no point left" "$(ls "$H/rollback" 2>/dev/null | grep -vc IN_PROGRESS)" 0
    expect_eq "1.70 no keep tag left" "$(docker images --format '{{.Tag}}' | grep -c fp-before-)" 0
    expect_eq "1.71 no dangling image" "$(dangling_images)" 0
    say "disk: --forget took docker from $((used_before / 1024)) MB to $(( $(docker_used_kb) / 1024 )) MB"
    wait_healthy 120
    out=$(fp_new rollback --yes 2>&1); rc=$?
    expect_contains "1.72 with no point, fp rollback explains and stops" "$out" "no rollback point"
    expect_ne "1.73 with no point, it exits non-zero" "$rc" 0
}

# ── Control: the old way really does what we say it does ─────────────────────
# fp restore (from main) with the new software running. If the assertions of
# chain 1 could not see the new software touch restored data, they prove nothing.
control() {
    say "CONTROL: fp restore from main, with the new software running"
    start_on_a
    local archive=/home/fp/before.tar.gz out rc t
    out=$(fp_main backup "$archive" 2>&1); rc=$?
    expect_eq "C.1 fp backup (main) on A exits 0" "$rc" 0
    release canary-b
    out=$(fp_new update --apply --no-backup 2>&1); rc=$?
    expect_eq "C.2 update to B exits 0" "$rc" 0
    wait_healthy 240
    IMG_B=$(running_images)
    mark 2 after-update
    start_recorders
    t=$(date +%s)
    out=$(fp_main restore --yes "$archive" 2>&1); rc=$?
    stop_recorders
    printf '%s\n' "$out" | sed 's/^/    /' | tail -12
    expect_eq "C.3 fp restore exits 0" "$rc" 0
    wait_healthy 240
    say "what actually happened (each line below is the old way going wrong):"
    expect_eq "C.4 the containers still run B after 'going back'" "$(running_images)" "$IMG_B"
    expect_ne "C.5 B started on the restored data (canary fired after the restore began)" "$(canary_lines_since "$t" | wc -l | tr -d ' ')" 0
    expect_eq "C.6 B migrated the restored gateway database" "$(db_has_migration "$GW_DB")" 1
    expect_ne "C.7 the restored schema is not A's" "$(db_schema "$GW_DB")" "$SCHEMA_GW_A"
    canary_lines_since "$t" | sed 's/^/    /'
}

# ── Chain 2: a failed update, refusals that touch nothing, a killed rollback ──
chain2() {
    say "CHAIN 2: a release that crashes, refusals, an interrupted rollback"
    start_on_a
    local big="$H/ai-engine-data/models/rig-big.bin" out rc p
    asfp "head -c 700000000 /dev/urandom > '$big'"
    release canary-badgw
    out=$(fp_new update --apply 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -12
    expect_ne "2.1 an update whose gateway crashes exits non-zero" "$rc" 0
    expect_contains "2.2 it points at the way back" "$out" "fp rollback"
    p=$(ls "$H/rollback" | grep -v IN_PROGRESS | head -1)
    expect_eq "2.3 the point says the update failed" "$(jq -r .state "$H/rollback/$p/point.json")" update-failed
    expect_eq "2.4 the old images are still here" "$(docker image inspect --format '{{.Id}}' "$REG/core:fp-before-$p")" "$(printf '%s\n' "$IMG_A" | sed -n 's/^falconpulsar-core=//p')"

    say "refusals: each must leave the stack exactly as it is"
    local started; started=$(docker inspect --format '{{.Id}} {{.State.StartedAt}}' falconpulsar-core)
    local archive="$H/rollback/$p/data.tar.gz" size
    size=$(stat -c %s "$archive")
    asfp "cp '$archive' /home/fp/good.tar.gz; head -c $((size / 2)) /home/fp/good.tar.gz > '$archive'"
    out=$(fp_new rollback --yes 2>&1); rc=$?
    expect_ne "2.5 a truncated archive is refused" "$rc" 0
    expect_contains "2.6 and it says nothing was changed" "$out" "nothing was changed"
    expect_eq "2.7 Core was not touched" "$(docker inspect --format '{{.Id}} {{.State.StartedAt}}' falconpulsar-core)" "$started"
    asfp "cp /home/fp/good.tar.gz '$archive'; rm /home/fp/good.tar.gz"
    docker tag "$REG/ui:fp-before-$p" "$REG/ui:rig-saved" >/dev/null
    docker image rm "$REG/ui:fp-before-$p" >/dev/null
    out=$(fp_new rollback --yes 2>&1); rc=$?
    expect_ne "2.8 a missing kept image is refused" "$rc" 0
    expect_contains "2.9 and it names the image" "$out" "ui:fp-before-$p"
    expect_eq "2.10 Core was not touched" "$(docker inspect --format '{{.Id}} {{.State.StartedAt}}' falconpulsar-core)" "$started"
    docker tag "$REG/ui:rig-saved" "$REG/ui:fp-before-$p" >/dev/null
    docker image rm "$REG/ui:rig-saved" >/dev/null
    out=$(fp_new rollback 2>&1 </dev/null); rc=$?
    expect_contains "2.11 no terminal and no --yes is refused" "$out" "--yes"
    expect_eq "2.12 Core was not touched" "$(docker inspect --format '{{.Id}} {{.State.StartedAt}}' falconpulsar-core)" "$started"

    say "fp rollback, killed with SIGKILL while it places the data"
    asfp "/rig/fp rollback --yes > /tmp/rollback-1.log 2>&1" &
    local pid=$! tries=0
    while [ "$(jq -r .phase "$H/rollback/IN_PROGRESS" 2>/dev/null)" != data ] && [ $tries -lt 2000 ]; do
        sleep 0.05; tries=$((tries + 1))
    done
    pkill -9 -f '/rig/fp rollback' ; wait "$pid" 2>/dev/null
    sed 's/^/    /' /tmp/rollback-1.log | tail -5
    expect_eq "2.13 killed in the data phase" "$(jq -r .phase "$H/rollback/IN_PROGRESS" 2>/dev/null)" data
    expect_eq "2.14 compose.yml is off its path" "$([ -e "$H/compose.yml" ] && echo there || echo absent)" absent
    expect_eq "2.15 no stack container exists" "$(docker ps -a --format '{{.Names}}' | grep -c '^falconpulsar-')" 0
    out=$(fp_new start 2>&1); rc=$?
    expect_ne "2.16 fp start refuses" "$rc" 0
    expect_contains "2.17 and says to finish the rollback" "$out" "fp rollback"
    expect_eq "2.18 fp start started nothing" "$(docker ps -a --format '{{.Names}}' | grep -c '^falconpulsar-')" 0
    out=$(asfp "docker compose --profile copilot up -d" 2>&1); rc=$?
    expect_ne "2.19 a bare docker compose up cannot start anything either" "$rc" 0
    expect_eq "2.20 it started nothing" "$(docker ps -a --format '{{.Names}}' | grep -c '^falconpulsar-')" 0
    out=$(fp_new update --apply 2>&1); rc=$?
    expect_ne "2.21 fp update --apply refuses" "$rc" 0
    expect_contains "2.22 and says to finish the rollback" "$out" "did not finish"
    out=$(fp_new update mode 2>&1)
    out=$(fp_new rollback --list 2>&1)
    expect_contains "2.23 fp rollback --list says it did not finish" "$out" "did not finish"

    say "fp rollback again finishes it"
    out=$(fp_new rollback --yes 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -24
    expect_eq "2.24 the second fp rollback exits 0" "$rc" 0
    expect_contains "2.25 it says it is finishing" "$out" "did not finish"
    wait_healthy 240
    expect_eq "2.26 every container runs its A image" "$(running_images)" "$IMG_A"
    expect_eq "2.27 stack files are byte for byte A's" "$(stack_shas)" "$SHA_A"
    expect_eq "2.28 gateway database: before-update only" "$(db_marks "$GW_DB")" before-update
    expect_eq "2.29 the gateway database carries no migration" "$(db_has_migration "$GW_DB")" 0
    expect_eq "2.30 Core returns the before-update points" "$(core_count 1)" 100
    expect_eq "2.31 the big file arrived whole" "$(stat -c %s "$big")" 700000000
    expect_ne "2.32 the half-placed attempt is set aside, not deleted" "$(ls -d "$H"/data.pre-restore-* | wc -l | tr -d ' ')" 0
    expect_eq "2.33 the guard is gone" "$([ -e "$H/rollback/IN_PROGRESS" ] && echo there || echo gone)" gone
    expect_eq "2.34 nothing dangles" "$(dangling_images)" 0
}

# ── Chain 3: the options, and what stops an update ───────────────────────────
chain3() {
    say "CHAIN 3: no backup, an archive of your own, an update mode of auto, no backup key"
    start_on_a
    local out rc p own=/home/fp/own-before.tar.gz
    out=$(fp_new backup "$own" 2>&1); expect_eq "3.0 an fp backup of A exits 0" "$?" 0

    say "no backup key, no terminal: the update stops before it changes anything"
    local key; key=$(sed -n 's/^FP_BACKUP_KEY=//p' "$H/.env" | tail -1)
    asfp "sed -i '/^FP_BACKUP_KEY=/d' '$H/.env'"
    release canary-b
    out=$(fp_new update --apply 2>&1 </dev/null); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -5
    expect_ne "3.1 it exits non-zero" "$rc" 0
    expect_contains "3.2 it says nothing changed" "$out" "nothing was changed"
    expect_contains "3.3 it offers the ways on" "$out" "--no-backup"
    expect_eq "3.4 the stack still runs A" "$(running_images)" "$IMG_A"
    expect_eq "3.5 no point is left behind" "$(ls "$H/rollback" 2>/dev/null | wc -l | tr -d ' ')" 0
    expect_eq "3.6 no keep tag is left behind" "$(docker images --format '{{.Tag}}' | grep -c fp-before-)" 0
    printf 'FP_BACKUP_KEY=%s\n' "$key" >> "$H/.env"
    SHA_A=$(stack_shas)

    say "--no-backup: the software can come back, the data needs a choice"
    asfp "sed -i 's/^FP_UPDATE_MODE=.*/FP_UPDATE_MODE=auto/' '$H/.env'"
    SHA_AUTO=$(stack_shas)
    out=$(fp_new update --apply --no-backup 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -6
    expect_eq "3.7 fp update --apply --no-backup exits 0" "$rc" 0
    expect_contains "3.8 it says there is no data archive" "$out" "No data"
    wait_healthy 240
    mark 2 after-update
    out=$(fp_new rollback --yes 2>&1); rc=$?
    expect_ne "3.9 fp rollback refuses without a choice" "$rc" 0
    expect_contains "3.10 it offers --data" "$out" "--data"
    expect_contains "3.11 it offers --software-only" "$out" "--software-only"
    expect_ne "3.12 the stack still runs B" "$(running_images)" "$IMG_A"

    say "fp rollback --software-only"
    out=$(fp_new rollback --yes --software-only 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -14
    expect_eq "3.13 --software-only exits 0" "$rc" 0
    wait_healthy 240
    expect_eq "3.14 every container runs its A image" "$(running_images)" "$IMG_A"
    expect_eq "3.15 the data stays: both marks" "$(db_marks "$GW_DB")" "before-update,after-update"
    expect_eq "3.16 Core keeps the after-update points" "$(core_count 2)" 100
    expect_contains "3.17 it warns nothing checked the older software reads it" "$out" "Nothing has checked"
    expect_contains "3.18 auto mode was turned off, and it says so" "$out" "now manual"
    expect_eq "3.19 .env says manual" "$(sed -n 's/^FP_UPDATE_MODE=//p' "$H/.env")" manual

    say "fp rollback --data <own archive>, from the same point"
    out=$(fp_new rollback --yes --data "$own" 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -10
    expect_eq "3.20 --data exits 0" "$rc" 0
    expect_contains "3.21 it warns the point was already used" "$out" "already rolled back"
    wait_healthy 240
    expect_eq "3.22 every container runs its A image" "$(running_images)" "$IMG_A"
    expect_eq "3.23 the data is the archive's: before-update only" "$(db_marks "$GW_DB")" before-update
    expect_eq "3.24 Core returns the before-update points" "$(core_count 1)" 100
    expect_eq "3.25 Core does not return the after-update points" "$(core_count 2)" 0

    say "fp update --apply --backup-dir writes the archive elsewhere; forget removes it"
    asfp "mkdir -p /home/fp/elsewhere"
    out=$(fp_new update --apply --backup-dir /home/fp/elsewhere 2>&1); rc=$?
    expect_eq "3.26 --backup-dir exits 0" "$rc" 0
    expect_eq "3.27 the archive is there" "$(ls /home/fp/elsewhere | wc -l | tr -d ' ')" 1
    wait_healthy 240
    out=$(fp_new rollback --yes 2>&1); rc=$?
    expect_eq "3.28 rollback from it exits 0" "$rc" 0
    wait_healthy 240
    expect_eq "3.29 every container runs its A image" "$(running_images)" "$IMG_A"
    out=$(fp_new rollback --forget --yes 2>&1)
    expect_eq "3.30 --forget removed the archive elsewhere" "$(ls /home/fp/elsewhere | wc -l | tr -d ' ')" 0

    say "FP_UPDATE_ROLLBACK=off: the behaviour from before, on request"
    printf 'FP_UPDATE_ROLLBACK=off\n' >> "$H/.env"
    local a_core; a_core=$(printf '%s\n' "$IMG_A" | sed -n 's/^falconpulsar-core=//p')
    out=$(fp_new update --apply 2>&1); rc=$?
    expect_eq "3.31 the update exits 0" "$rc" 0
    expect_contains "3.32 it says it keeps no way back" "$out" "keeps no way back"
    wait_healthy 240
    expect_eq "3.33 no point" "$(ls "$H/rollback" 2>/dev/null | grep -vc IN_PROGRESS)" 0
    expect_eq "3.34 no keep tag" "$(docker images --format '{{.Tag}}' | grep -c fp-before-)" 0
    expect_eq "3.35 the old image is gone, as it always was" "$(docker image inspect "$a_core" >/dev/null 2>&1 && echo there || echo gone)" gone
    out=$(fp_new rollback --yes 2>&1); rc=$?
    expect_contains "3.36 fp rollback explains there is none" "$out" "no rollback point"
}

# ── Chain 5: the operator is root (sudo fp), the stack belongs to fp ──────────
chain5() {
    say "CHAIN 5: sudo fp"
    start_on_a
    local out rc p
    out=$(FP_HOME=$H /rig/fp-main backup /home/fp/main-as-root.tar.gz 2>&1); rc=$?
    say "evidence: sudo fp backup on main exits $rc: $(printf '%s' "$out" | grep -m1 -E 'unable to open|Done:' | cut -c1-120)"
    rm -f /home/fp/main-as-root.tar.gz
    out=$(FP_HOME=$H /rig/fp backup /home/fp/new-as-root.tar.gz 2>&1); rc=$?
    expect_eq "5.0 sudo fp backup exits 0" "$rc" 0
    rm -f /home/fp/new-as-root.tar.gz
    release canary-b
    out=$(FP_HOME=$H /rig/fp update --apply 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -8
    expect_eq "5.1 fp update --apply as root exits 0" "$rc" 0
    wait_healthy 240
    p=$(ls "$H/rollback" | grep -v IN_PROGRESS | head -1)
    expect_eq "5.2 the point belongs to the stack's owner" "$(stat -c %U "$H/rollback/$p/point.json")" fp
    expect_eq "5.3 so does the archive" "$(stat -c %U "$H/rollback/$p/data.tar.gz")" fp
    expect_contains "5.4 the stack's owner can read the point" "$(fp_new rollback --list 2>&1)" "$p"
    mark 2 after-update
    out=$(FP_HOME=$H /rig/fp rollback --yes 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -14
    expect_eq "5.5 fp rollback as root exits 0" "$rc" 0
    wait_healthy 240
    expect_eq "5.6 every container runs its A image" "$(running_images)" "$IMG_A"
    expect_eq "5.7 stack files are byte for byte A's" "$(stack_shas)" "$SHA_A"
    expect_eq "5.8 .env keeps its owner" "$(stat -c %U "$H/.env")" fp
    expect_eq "5.9 .env keeps its mode" "$(stat -c %a "$H/.env")" 600
    expect_eq "5.10 compose.yml keeps its owner" "$(stat -c %U "$H/compose.yml")" fp
    expect_eq "5.11 restored Core files belong to the service user" "$(find "$H/data" ! -user fp | wc -l | tr -d ' ')" 0
    expect_eq "5.12 restored gateway files belong to the service user" "$(find "$H/ai-gateway-data" -name '*.db' ! -user fp | wc -l | tr -d ' ')" 0
    expect_eq "5.13 gateway database: before-update only" "$(db_marks "$GW_DB")" before-update
    expect_eq "5.14 Core returns the before-update points" "$(core_count 1)" 100
    expect_contains "5.15 the stack's owner can still list the point" "$(fp_new rollback --list 2>&1)" "rolled back"
    out=$(fp_new rollback --forget --yes 2>&1); rc=$?
    expect_eq "5.16 the stack's owner can forget it" "$rc" 0
    expect_eq "5.17 nothing of it remains" "$(ls "$H/rollback" 2>/dev/null | wc -l | tr -d ' ')" 0
}

# ── Chain 4: the bundled path, which refreshes compose.yml ───────────────────
chain4() {
    say "CHAIN 4: fp update --apply through the installer's fast path"
    start_on_a /rig/compose-old.yml
    # What findBundledInstaller finds: <home>/install.sh. It runs the real
    # fp_try_upgrade_fastpath; only the OS bootstrap of linux/install.sh is left
    # out, because this rig is not an Ubuntu host.
    cat > "$H/install.sh" <<'EOF'
#!/bin/bash
export REPO_ROOT=/rig
FP_HOME="${FP_HOME:-/home/fp/falconpulsar}"
. /rig/shared/lib/common.sh
. /rig/shared/lib/bootstrap.sh
. /rig/shared/lib/registry_auth.sh
. /rig/shared/lib/existing.sh
trap - ERR
set +e
fp_registry_ensure_access() { return 0; }
fp_try_upgrade_fastpath "$FP_HOME"; rc=$?
echo "fastpath rc=$rc"
exit "$rc"
EOF
    chown fp:fp "$H/install.sh"; chmod 755 "$H/install.sh"
    SHA_A=$(stack_shas)
    local sha_old; sha_old=$(sha256sum "$H/compose.yml" | cut -c1-16)
    release canary-b
    local out rc p
    out=$(fp_new update --apply 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -16
    expect_eq "4.1 fp update --apply through the fast path exits 0" "$rc" 0
    expect_contains "4.2 the fast path ran" "$out" "fastpath rc=0"
    expect_ne "4.3 the fast path really changed compose.yml" "$(sha256sum "$H/compose.yml" | cut -c1-16)" "$sha_old"
    expect_not_contains "4.4 it removed no previous image" "$out" "removed "
    p=$(ls "$H/rollback" | grep -v IN_PROGRESS | head -1)
    expect_eq "4.5 the point holds the OLD compose.yml" "$(sha256sum "$H/rollback/$p/stack/compose.yml" | cut -c1-16)" "$sha_old"
    expect_eq "4.6 no dangling image" "$(dangling_images)" 0
    wait_healthy 240
    mark 2 after-update
    out=$(fp_new rollback --yes 2>&1); rc=$?
    printf '%s\n' "$out" | sed 's/^/    /' | tail -14
    expect_eq "4.7 fp rollback exits 0" "$rc" 0
    wait_healthy 240
    expect_eq "4.8 every container runs its A image" "$(running_images)" "$IMG_A"
    expect_eq "4.9 compose.yml is the old one again" "$(sha256sum "$H/compose.yml" | cut -c1-16)" "$sha_old"
    expect_eq "4.10 gateway database: before-update only" "$(db_marks "$GW_DB")" before-update
    expect_eq "4.11 Core returns the before-update points" "$(core_count 1)" 100
    expect_eq "4.12 Core does not return the after-update points" "$(core_count 2)" 0
    expect_eq "4.13 the gateway database carries no migration" "$(db_has_migration "$GW_DB")" 0
}

cleanup_all() { wipe_stack; }

"$@"
