# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (c) 2026 FalconPulsar Contributors

# shellcheck shell=bash
# =============================================================================
#  Existing-installation detection + Upgrade/Reinstall/Fresh prompt.
#
#  Same UX as the macOS SwiftUI installer. Sources the normal log_* / confirm
#  helpers from common.sh.
#
#  Exposes:
#    fp_detect_existing_install <home>     # populates FP_EXISTING_* vars
#    fp_prompt_existing_action <home>      # sets FP_INSTALL_ACTION = upgrade|reinstall|fresh|cancel
#    fp_apply_existing_action <home>       # performs the chosen pre-install steps
# =============================================================================

FP_EXISTING_STACK_DIR=0
FP_EXISTING_DATA_DIR=0
FP_EXISTING_COMPOSE=0
FP_EXISTING_ENV=0
FP_EXISTING_CONTAINERS=0
FP_EXISTING_IMAGES=0
FP_EXISTING_MENUBAR=0
FP_EXISTING_STACK_SIZE=""
FP_EXISTING_DATA_SIZE=""

fp_detect_existing_install() {
    local home="$1"

    [ -d "$home" ]                && FP_EXISTING_STACK_DIR=1
    [ -d "${home}/data" ]         && FP_EXISTING_DATA_DIR=1
    [ -f "${home}/compose.yml" ]  && FP_EXISTING_COMPOSE=1
    [ -f "${home}/.env" ]         && FP_EXISTING_ENV=1

    if [ -d "$home" ]; then
        FP_EXISTING_STACK_SIZE="$(du -sh "$home" 2>/dev/null | awk '{print $1}' || true)"
    fi
    if [ -d "${home}/data" ]; then
        FP_EXISTING_DATA_SIZE="$(du -sh "${home}/data" 2>/dev/null | awk '{print $1}' || true)"
    fi

    # Probe docker FUNCTIONALLY (docker info), not just `command -v docker`.
    # On WSL with Docker Desktop but its WSL-integration DISABLED, a docker
    # SHIM sits on PATH: `command -v docker` finds it, but every invocation
    # prints "could not be found in this WSL 2 distro" and exits non-zero.
    # Under `set -o pipefail`+`errexit` that made `count="$(docker ps ...|wc)"`
    # abort the whole installer here ("checking for existing installation").
    # The `|| true` also keeps a transient docker hiccup from aborting.
    if docker info >/dev/null 2>&1; then
        local count
        count="$( { docker ps -a --filter name=falconpulsar- --format '{{.Names}}' 2>/dev/null || true; } | wc -l | tr -d ' ')"
        FP_EXISTING_CONTAINERS="${count:-0}"
        count="$( { docker images --filter reference='*falconpulsar*' --format '{{.Repository}}:{{.Tag}}' 2>/dev/null || true; } | wc -l | tr -d ' ')"
        FP_EXISTING_IMAGES="${count:-0}"
    fi

    if [ -d "/Applications/FalconPulsar Menu Bar.app" ]; then
        FP_EXISTING_MENUBAR=1
    fi
}

# ── Phantom-container detection ─────────────────────────────────────────────
#
# A "phantom" is a docker container the install would collide with:
#
#   (a) ORPHAN — name starts with `falconpulsar-`, carries the compose
#       project label `com.docker.compose.project=falconpulsar`, but its
#       working_dir no longer holds a compose.yml (the user removed the
#       stack dir while the container kept running).
#
#   (b) NAME CONFLICT — a container holding one of the stack's RESERVED
#       container names (the container_name values in shared/compose.yml)
#       that our compose project does NOT own: e.g. started with a plain
#       `docker run --name falconpulsar-core ...` (dev setups, pre-compose
#       install methods). `docker compose up` cannot start while the name
#       is taken, and these containers typically publish our standard
#       ports too — so the install is doomed either way.
#
# Why detect them: they hold our reserved names/ports, but
# fp_detect_existing_install misses both cases because there's no
# compose.yml to find (a) or no compose labels at all (b). Without this
# check the user hits "port 7433 in use" with no obvious way out.
#
# Containers merely PREFIXED `falconpulsar-` that carry neither our
# project label nor a reserved name (e.g. a user's own falconpulsar-doc)
# are deliberately left alone — they don't block the stack.
#
# Populates the FP_PHANTOM_CONTAINERS array as "name|origin" entries.
# Returns 0 if any phantom was found, 1 otherwise.

# Container names the stack claims — keep in sync with the
# `container_name:` fields in shared/compose.yml.
# falconpulsar-ai-engine belongs here too: it is an opt-in module with a fixed
# container_name, so a label-less copy (e.g. one started via `docker run`, or a
# previous non-compose launch) holds the name and makes `compose up` abort with
# "container name is already in use" — while a project-scoped `compose down`
# cannot see it. Its omission is exactly what let that orphan slip past phantom
# detection and break the upgrade.
FP_RESERVED_CONTAINER_NAMES="falconpulsar-core falconpulsar-ui falconpulsar-ai-gateway falconpulsar-ai-engine falconpulsar-copilot falconpulsar-mcp falconpulsar-postgres"

FP_PHANTOM_CONTAINERS=()
fp_detect_phantom_containers() {
    FP_PHANTOM_CONTAINERS=()
    # Functional check (see fp_detect_existing_install): a WSL docker shim
    # passes `command -v` but fails on use, and phantom detection runs docker.
    # fp_docker: root may not reach the daemon (see common.sh). A bare
    # `docker info` here reported "no orphaned containers" on a machine
    # that had them.
    fp_docker info >/dev/null 2>&1 || return 1

    local target_home="$1"
    local name project workdir reserved is_reserved
    while IFS=$'\t' read -r name project workdir; do
        [ -z "$name" ] && continue

        is_reserved=0
        for reserved in $FP_RESERVED_CONTAINER_NAMES; do
            [ "$name" = "$reserved" ] && is_reserved=1 && break
        done

        if [ "$project" = "falconpulsar" ]; then
            # Ours by label. If it belongs to the install we're targeting
            # it's not a phantom — fp_apply_existing_action handles it via
            # the normal upgrade/reinstall/fresh path.
            if [ -n "$target_home" ] && [ "$workdir" = "$target_home" ]; then
                continue
            fi
            # Orphan = working_dir is gone or has no compose.yml.
            if [ -z "$workdir" ] || [ ! -d "$workdir" ] || [ ! -f "${workdir}/compose.yml" ]; then
                FP_PHANTOM_CONTAINERS+=("${name}|orphaned from: ${workdir:-(no working_dir label)}")
            fi
        elif [ "$is_reserved" = "1" ]; then
            # Reserved name held by something our compose project doesn't
            # own — `compose up` would fail on the name even if the ports
            # were somehow free.
            FP_PHANTOM_CONTAINERS+=("${name}|name conflict — not created by this installer${project:+ (compose project: ${project})}")
        fi
    done < <(
        fp_docker ps -a \
            --filter "name=falconpulsar-" \
            --format '{{.Names}}'$'\t''{{.Label "com.docker.compose.project"}}'$'\t''{{.Label "com.docker.compose.project.working_dir"}}' \
            2>/dev/null
    )

    [ "${#FP_PHANTOM_CONTAINERS[@]}" -gt 0 ]
}

# fp_handle_phantom_containers
#
# If FP_PHANTOM_CONTAINERS has entries (i.e. fp_detect_phantom_containers
# returned 0), prompt the user. On "stop", remove each phantom with
# `docker rm -f`. Honoured env: FP_ASSUME_YES=1 → auto-remove (the
# alternative is dying on the port check that immediately follows, so
# silent cleanup is the only sensible non-interactive behaviour).
fp_handle_phantom_containers() {
    [ "${#FP_PHANTOM_CONTAINERS[@]}" -gt 0 ] || return 0

    log_warn ""
    log_warn "Found docker containers that hold FalconPulsar's reserved container"
    log_warn "names and/or ports but do not belong to this install. They will"
    log_warn "break the install if left in place:"
    local entry
    for entry in "${FP_PHANTOM_CONTAINERS[@]}"; do
        printf '    %s   (%s)\n' "${entry%%|*}" "${entry##*|}" >&2
    done
    printf '\n' >&2
    log_warn "Removing a container does not delete its data volumes."

    local do_remove=0
    if [ "${FP_ASSUME_YES:-0}" = "1" ]; then
        do_remove=1
        log_info "FP_ASSUME_YES=1 — removing conflicting containers"
    elif confirm "Stop and remove these containers?" default-yes; then
        do_remove=1
    fi

    if [ "$do_remove" = "1" ]; then
        for entry in "${FP_PHANTOM_CONTAINERS[@]}"; do
            local cname="${entry%%|*}"
            if docker rm -f "$cname" >/dev/null 2>&1; then
                log_success "removed conflicting container ${cname}"
            else
                log_warn "could not remove ${cname} — it may need manual cleanup"
            fi
        done
        FP_PHANTOM_CONTAINERS=()
    else
        log_warn "keeping them — the port-conflict prompt below will surface them again"
    fi
}

# Detect a real prior install. An empty stack dir alone does NOT count —
# `useradd --create-home falconpulsar` creates `/home/falconpulsar` on Linux,
# which is not an install artifact. We require at least one of:
#   - compose.yml or .env (the install actually wrote files)
#   - a falconpulsar container or image present in Docker
#   - the menu bar app on macOS
fp_has_existing_install() {
    [ "${FP_EXISTING_COMPOSE}" = "1" ] || \
    [ "${FP_EXISTING_ENV}" = "1" ] || \
    [ "${FP_EXISTING_CONTAINERS:-0}" -gt 0 ] || \
    [ "${FP_EXISTING_IMAGES:-0}" -gt 0 ] || \
    [ "${FP_EXISTING_MENUBAR}" = "1" ]
}

fp_print_existing_inventory() {
    printf '\n%sWe detected an existing FalconPulsar installation:%s\n' \
        "${FP_C_BOLD}" "${FP_C_RESET}" >&2
    if [ "${FP_EXISTING_STACK_DIR}" = "1" ]; then
        printf '  ● Stack directory: %s' "$1" >&2
        [ -n "$FP_EXISTING_STACK_SIZE" ] && printf ' (%s)' "$FP_EXISTING_STACK_SIZE" >&2
        printf '\n' >&2
    fi
    if [ "${FP_EXISTING_DATA_DIR}" = "1" ]; then
        printf '  ● %sDatabase:%s %s/data' "${FP_C_YELLOW}" "${FP_C_RESET}" "$1" >&2
        [ -n "$FP_EXISTING_DATA_SIZE" ] && printf ' (%s — preserved unless you choose Fresh)' "$FP_EXISTING_DATA_SIZE" >&2
        printf '\n' >&2
    fi
    if [ "${FP_EXISTING_CONTAINERS:-0}" -gt 0 ]; then
        printf '  ● Containers: %s\n' "$FP_EXISTING_CONTAINERS" >&2
    fi
    if [ "${FP_EXISTING_IMAGES:-0}" -gt 0 ]; then
        printf '  ● Cached images: %s\n' "$FP_EXISTING_IMAGES" >&2
    fi
    if [ "${FP_EXISTING_MENUBAR}" = "1" ]; then
        printf '  ● Menu bar app: installed\n' >&2
    fi
    printf '\n' >&2
}

fp_prompt_existing_action() {
    local home="$1"
    FP_INSTALL_ACTION="${FP_INSTALL_ACTION:-}"

    # If caller explicitly set the action via env, honor it.
    if [ -n "$FP_INSTALL_ACTION" ]; then
        log_info "using FP_INSTALL_ACTION=$FP_INSTALL_ACTION"
        return 0
    fi

    fp_print_existing_inventory "$home"

    if [ "${FP_ASSUME_YES:-0}" = "1" ]; then
        FP_INSTALL_ACTION="upgrade"
        log_info "FP_ASSUME_YES=1 — defaulting to Upgrade in place"
        export FP_INSTALL_ACTION
        return 0
    fi

    printf '%sWhat would you like to do?%s\n' "${FP_C_BOLD}" "${FP_C_RESET}" >&2
    printf '  %s1%s) %sUpgrade in place%s — pull latest images, restart. Keeps data + settings.\n' \
        "${FP_C_CYAN}" "${FP_C_RESET}" "${FP_C_BOLD}" "${FP_C_RESET}" >&2
    printf '  %s2%s) %sReinstall (keep data)%s — recreate stack files. Database preserved.\n' \
        "${FP_C_CYAN}" "${FP_C_RESET}" "${FP_C_BOLD}" "${FP_C_RESET}" >&2
    printf '  %s3%s) %sFresh install%s — %sDELETES ALL DATA%s. Irreversible.\n' \
        "${FP_C_CYAN}" "${FP_C_RESET}" "${FP_C_BOLD}" "${FP_C_RESET}" "${FP_C_RED}" "${FP_C_RESET}" >&2
    printf '  %s4%s) Cancel\n\n' "${FP_C_CYAN}" "${FP_C_RESET}" >&2

    local answer
    while :; do
        printf 'Choose [1-4, default 1]: ' >&2
        read -r answer || answer=''   # EOF (piped/closed stdin) -> '' -> default 1, not an errexit abort
        case "${answer:-1}" in
            1) FP_INSTALL_ACTION="upgrade";   break ;;
            2) FP_INSTALL_ACTION="reinstall"; break ;;
            3) FP_INSTALL_ACTION="fresh";     break ;;
            4) FP_INSTALL_ACTION="cancel";    break ;;
            *) printf '%sPlease enter 1, 2, 3, or 4.%s\n' "${FP_C_YELLOW}" "${FP_C_RESET}" >&2 ;;
        esac
    done

    if [ "$FP_INSTALL_ACTION" = "cancel" ]; then
        log_info "cancelled by user"
        exit 0
    fi

    # Fresh install requires a type-to-confirm — same UX as the macOS installer
    if [ "$FP_INSTALL_ACTION" = "fresh" ]; then
        printf '\n%sYou chose Fresh install. This will PERMANENTLY DELETE%s %s/data %sand all images/volumes.%s\n' \
            "${FP_C_RED}" "${FP_C_RESET}" "$home" "${FP_C_RED}" "${FP_C_RESET}" >&2
        printf 'Type %sDELETE%s (uppercase) to confirm: ' "${FP_C_BOLD}" "${FP_C_RESET}" >&2
        local confirm_text
        read -r confirm_text || confirm_text=''   # EOF -> '' != DELETE -> safe abort, not an errexit crash
        if [ "$confirm_text" != "DELETE" ]; then
            log_error "confirmation did not match — aborting"
            exit 1
        fi

        # Parity with the Mac SwiftUI / Windows Inno-Setup "Remove cached
        # images" toggle. Defaults to true (matches prior Linux behaviour),
        # but the user can opt to keep the images so a re-install pulls
        # from the local layer cache rather than the network.
        # Honours --keep-cached-images / --remove-cached-images flags and
        # FP_REMOVE_CACHED_IMAGES env (true|false) for unattended runs.
        if [ -z "${FP_REMOVE_CACHED_IMAGES:-}" ]; then
            if [ "${FP_ASSUME_YES:-0}" = "1" ]; then
                FP_REMOVE_CACHED_IMAGES=true
            elif confirm "Also remove cached FalconPulsar Docker images? (saves space, slower next install)" default-yes; then
                FP_REMOVE_CACHED_IMAGES=true
            else
                FP_REMOVE_CACHED_IMAGES=false
            fi
        fi
        export FP_REMOVE_CACHED_IMAGES
    fi

    export FP_INSTALL_ACTION
}

fp_apply_existing_action() {
    local home="$1"
    case "${FP_INSTALL_ACTION:-}" in
        upgrade)
            log_info "Upgrade in place — keeping existing data and settings"
            ;;
        reinstall)
            log_info "Reinstall — stopping containers, rewriting stack files, preserving data"
            if [ -f "${home}/compose.yml" ]; then
                # --profile ai --profile engine: a --profile flag REPLACES the
                # .env COMPOSE_PROFILES, so both must be named to pull every
                # gated service into the `down` model — "ai" for legacy
                # pre-mandatory-gateway stacks, "engine" for the optional
                # ai-engine (without it the engine is left Up, stranding the
                # network and blocking the recreate below).
                ( cd "$home" && docker compose --profile ai --profile engine --profile copilot --profile mcp --profile postgres down 2>/dev/null ) || true
            fi
            ;;
        fresh)
            log_info "Fresh install — removing everything"
            if [ -f "${home}/compose.yml" ]; then
                # --profile ai --profile engine: see the reinstall note above —
                # both profiles so the ai-engine is torn down too.
                ( cd "$home" && docker compose --profile ai --profile engine --profile copilot --profile mcp --profile postgres down --remove-orphans --volumes 2>/dev/null ) || true
            fi
            # Best-effort image + orphan volume cleanup.
            # Image removal is gated by FP_REMOVE_CACHED_IMAGES so the user
            # can keep them cached locally for a faster re-install.
            # Volumes are always purged — keeping them with FP_INSTALL_ACTION=fresh
            # would leave stale data behind that contradicts the "fresh" choice.
            if docker info >/dev/null 2>&1; then   # functional, not a broken shim
                if [ "${FP_REMOVE_CACHED_IMAGES:-true}" != "false" ]; then
                    docker images --filter reference='*falconpulsar*' --format '{{.Repository}}:{{.Tag}}' 2>/dev/null | \
                        while IFS= read -r img; do
                        if [ -n "$img" ]; then
                            docker rmi -f "$img" >/dev/null 2>&1 || true
                        fi
                    done
                else
                    log_info "keeping cached FalconPulsar images (FP_REMOVE_CACHED_IMAGES=false)"
                fi
                # `|| true`: grep exits 1 when no name matches (the standard
                # product has NO named falconpulsar volumes -- only bind mounts
                # -- so this is the common case). Under errexit+pipefail an
                # unguarded no-match would ABORT the teardown here, AFTER the
                # compose-down + image removal above but BEFORE the rm -rf below
                # -- destroying data and then dying half-done.
                { docker volume ls --format '{{.Name}}' 2>/dev/null | grep -E '^falconpulsar' || true; } | \
                    while IFS= read -r vol; do
                    if [ -n "$vol" ]; then
                        docker volume rm -f "$vol" >/dev/null 2>&1 || true
                    fi
                done
            fi
            if [ -n "$home" ] && [ "$home" != "/" ]; then
                rm -rf "${home:?}"
            fi
            ;;
        *)
            # No existing install detected — no action needed.
            ;;
    esac
}

# fp_migrate_ui_port_80 <home> <operator_explicit>
#
#   home              stack dir holding the install's .env
#   operator_explicit "1" when the operator pinned FP_UI_PORT via flag/env
#                     — then the migration is skipped and their choice wins.
#
# One-time move of an existing install off the historical :8080 Web-UI
# default onto the clean port 80, so the shell — and the Command Center /
# AI Engine surfaces folded onto it — live at a bare http://<host>/ with
# no :8080 in the URL. This edits the .env in place, so it must run BEFORE
# both the upgrade fast-path and the full reinstall flow read the file
# (call site: right after fp_apply_existing_action in both installers).
#
# Scope is deliberately narrow:
#   • Only the historical default (8080) migrates. Any other remap is a
#     considered operator choice and is left untouched.
#   • An operator who pins FP_UI_PORT via --ui-port / the environment opts
#     out entirely (operator_explicit=1) — even to re-pin 8080.
#   • It moves only when port 80 is actually bindable. If a FOREIGN process
#     holds 80 (a system web server, another container), the install stays
#     on :8080 rather than breaking the recreate that follows.
#
# It also writes FP_UI_PORT explicitly (never leaves it to the compose
# default), so an older fp console / tray binary — whose own built-in
# default may still be 8080 — reads the right port straight from .env.
fp_migrate_ui_port_80() {
    local home="$1" explicit="${2:-}"
    [ -f "${home}/.env" ] || return 0
    [ "$explicit" = "1" ] && return 0

    local cur
    cur="$(sed -n 's/^FP_UI_PORT=//p' "${home}/.env" | tail -n1 | tr -d '\r')"
    # Only 8080 (or an absent line, which inherits the refreshed compose
    # default — now 80 — and so is also about to move) is in scope.
    case "$cur" in
        8080|"") ;;
        *) return 0 ;;
    esac

    # Port-80 safety gate. A listener that is one of OUR OWN containers is
    # not a conflict — `compose up -d` replaces it — so only a foreign
    # holder blocks the move. (During an upgrade our ui still holds :8080,
    # not :80, so the common case is simply "80 is free".)
    if port_in_use 80 && ! fp_port_held_by_our_stack 80; then
        log_warn "Port 80 is held by another process — keeping the Web UI on :8080."
        port_holder 80 >&2 2>/dev/null || true
        # Pin 8080 so the refreshed compose default (80) does not silently
        # move a no-FP_UI_PORT install onto the occupied port.
        if [ -z "$cur" ] && ! grep -q '^FP_UI_PORT=' "${home}/.env"; then
            printf 'FP_UI_PORT=8080\n' >> "${home}/.env"
        fi
        return 0
    fi

    if [ "$cur" = "8080" ]; then
        # cur is exactly 8080 (verified above) — replace the whole value so
        # a trailing CR from a Windows/hand-edited .env is dropped too.
        local migrated
        migrated="$(sed 's/^FP_UI_PORT=.*/FP_UI_PORT=80/' "${home}/.env")"
        printf '%s\n' "$migrated" > "${home}/.env"
    elif ! grep -q '^FP_UI_PORT=' "${home}/.env"; then
        printf 'FP_UI_PORT=80\n' >> "${home}/.env"
    fi
    log_info "Web UI moved to port 80 — now reachable at a clean http://<host>/ (was :8080)."
    return 0
}

# Wait on Docker's application healthcheck, including restart-loop detection.
# The old image is retained until every enabled service passes this gate.
fp_wait_upgrade_container() {
    local container="$1" attempts="${2:-90}" state
    while [ "$attempts" -gt 0 ]; do
        state=$(docker inspect --format '{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{else}}missing{{end}}' "$container" 2>/dev/null) || state='missing'
        case "$state" in
            'running healthy') return 0 ;;
            restarting*|exited*|dead*|'running unhealthy'|'running missing'|missing)
                log_error "Upgrade health check failed for ${container}: ${state}. Previous images are retained."
                return 1 ;;
        esac
        attempts=$((attempts - 1))
        sleep 2
    done
    log_error "Timed out waiting for ${container} to become healthy. Previous images are retained."
    return 1
}

# fp_wait_database_move <home> <compose profile flags> [seconds]
# The first start with the database: each service copies its files into it
# before it answers, which takes minutes on a site with years of history, and
# Docker calls it unhealthy meanwhile. That is not a failure. A service that
# stops, or that Docker keeps starting again, is. Returns 0 when all of them
# are healthy; a service this stack does not run is passed over.
fp_wait_database_move() {
    local home="$1" profiles="$2" limit="${3:-3600}" began now beat=0 name state count waiting first=" " base here
    # shellcheck disable=SC2086  # word-splitting of the flag list is intended
    here=" $( cd "$home" && docker compose $profiles config --services 2>/dev/null | tr '\n' ' ' ) "
    began="$(date +%s)"
    log_info "the services copy their records into the database; on a large site this takes a while..."
    while :; do
        waiting=""
        for name in $_FP_RECORD_SERVICES; do
            # A container left from a service that was switched off is not waited for.
            # (No list at all: every service counts.)
            case "$here" in *[a-z]*) case "$here" in *" ${name#falconpulsar-} "*) ;; *) continue ;; esac ;; esac
            state="$(docker inspect --format '{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}} {{.RestartCount}}' "$name" 2>/dev/null)" || continue
            # Counted from now on: an earlier life of the container may have failed.
            count="${state##* }"
            case "$first" in *" ${name}="*) ;; *) first="${first}${name}=${count} " ;; esac
            base="${first#* "${name}"=}"; base="${base%% *}"
            case "$state" in
                "running healthy "*|"running none "*) continue ;;
                exited*|dead*) log_error "${name} stopped: ${state}"; return 1 ;;
            esac
            if [ $(( ${count:-0} - ${base:-0} )) -ge 4 ]; then
                log_error "${name} keeps failing at start; its reason: docker logs --tail 20 ${name}"
                return 1
            fi
            waiting="${waiting} ${name#falconpulsar-}"
        done
        [ -n "$waiting" ] || return 0
        now=$(( $(date +%s) - began ))
        if [ "$now" -ge "$limit" ]; then
            log_error "still not ready after ${now}s:${waiting}"
            return 1
        fi
        if [ $(( now - beat )) -ge 30 ]; then
            log_info "  still working (${now}s):${waiting}"
            beat="$now"
        fi
        sleep 2
    done
}

fp_core_upgrade_preflight() {
    local stack_home="$1" image runtime_user script
    script="${REPO_ROOT}/shared/core-upgrade-preflight.sh"
    [ -f "$script" ] || { log_error "Core upgrade compatibility checker is missing from this installer bundle."; return 1; }
    image=$(cd "$stack_home" && docker compose config --images core) || return 1
    local data_dir uid gid
    if runtime_user=$(docker inspect --format '{{.Config.User}}' falconpulsar-core 2>/dev/null); then
        # Use the existing container mounts and UID, with read-only access and no
        # network. Starting the server here would mutate the database during a check.
        docker run --rm -i --pull never --network none --read-only \
            --cap-drop ALL --security-opt no-new-privileges \
            --volumes-from falconpulsar-core:ro --user "${runtime_user:-0}" \
            --entrypoint sh "$image" -s -- /data < "$script"
        return
    fi
    # No container: the stack was stopped with `fp stop`, which removes them.
    # The folder .env names is what Core will be given, so that one is read.
    data_dir="$(_fp_env_value "${stack_home}/.env" FP_DATA_DIR)"
    uid="$(_fp_env_value "${stack_home}/.env" FP_UID)"
    gid="$(_fp_env_value "${stack_home}/.env" FP_GID)"
    if [ -z "$data_dir" ] || [ ! -d "$data_dir" ] || [ -z "$uid" ]; then
        log_error "Cannot inspect the existing Core container, and .env does not name its data folder; upgrade compatibility could not be checked."
        return 1
    fi
    docker run --rm -i --pull never --network none --read-only \
        --cap-drop ALL --security-opt no-new-privileges \
        --mount "type=bind,source=${data_dir},target=/data,readonly" --user "${uid}:${gid:-$uid}" \
        --entrypoint sh "$image" -s -- /data < "$script"
}

# ── The move of the services' records into the database ────────────────────
# The AI Gateway, the AI Engine and Command Center kept their records in
# SQLite files. On their first start with the database each one copies its
# files into it and renames them <name>.migrated-<UTC time>. The two functions
# below are the installer's part: a backup before that first start, and the
# files put back under their own names if the upgrade then fails.

# _fp_env_value <env-file> <key>: the last value of a key as compose reads it
# (a CR from Windows and one pair of quotes left out), or nothing.
_fp_env_value() {
    [ -f "$1" ] || return 0
    sed -n "s/^$2=//p" "$1" | tail -n1 | tr -d '\r' | sed -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'$/\1/"
}

# _fp_legacy_store_paths <home>: the path of every file a service copies into
# the database, one a line, whether it exists or not.
_fp_legacy_store_paths() {
    local home="$1" env_file="$1/.env" data_dir gw_dir eng_dir cop_dir name
    data_dir="$(_fp_env_value "$env_file" FP_DATA_DIR)"
    gw_dir="$(_fp_env_value "$env_file" FP_GATEWAY_DATA_DIR)"
    eng_dir="$(_fp_env_value "$env_file" FP_ENGINE_DATA_DIR)"
    cop_dir="$(_fp_env_value "$env_file" FP_COPILOT_DATA_DIR)"
    # Beside the data folder by name, as Docker and fp read ".." in a path: a
    # data folder that is a link to another disk does not take these with it.
    if [ -z "$gw_dir" ] && [ -n "$data_dir" ]; then gw_dir="$(dirname "$data_dir")/ai-gateway-data"; fi
    if [ -z "$eng_dir" ] && [ -n "$data_dir" ]; then eng_dir="$(dirname "$data_dir")/ai-engine-data"; fi
    [ -n "$cop_dir" ] || cop_dir="${home}/copilot-data"
    # Compose reads a relative folder from the stack's own.
    case "$gw_dir" in ""|/*) ;; *) gw_dir="${home}/${gw_dir}" ;; esac
    case "$eng_dir" in ""|/*) ;; *) eng_dir="${home}/${eng_dir}" ;; esac
    case "$cop_dir" in /*) ;; *) cop_dir="${home}/${cop_dir}" ;; esac
    # Shown to the operator: /stack/data/../ai-gateway-data reads better whole.
    if [ -d "$gw_dir" ]; then gw_dir="$(cd "$gw_dir" && pwd)"; fi
    if [ -d "$eng_dir" ]; then eng_dir="$(cd "$eng_dir" && pwd)"; fi
    if [ -d "$cop_dir" ]; then cop_dir="$(cd "$cop_dir" && pwd)"; fi
    if [ -n "$gw_dir" ]; then
        for name in ai_config confirm_ids conversations knowledge outside proposals ssr user_memory watches; do
            printf '%s\n' "${gw_dir}/${name}.db"
        done
    fi
    if [ -n "$eng_dir" ]; then printf '%s\n' "${eng_dir}/db/fp-agentics.db"; fi
    printf '%s\n' "${cop_dir}/command-center.db"
}

# _fp_database_move_pending <home>: 0 when at least one of those files is
# still there under its own name, so a service has a copy to make.
_fp_database_move_pending() {
    local path
    while IFS= read -r path; do
        if [ -f "$path" ]; then return 0; fi
    done <<EOF_PATHS
$(_fp_legacy_store_paths "$1")
EOF_PATHS
    return 1
}

# _fp_root_owned <path…>: every path belongs to root and nobody else may
# write it (Linux and macOS stat).
_fp_root_owned() {
    local path info
    for path in "$@"; do
        info=$(stat -c '%u %a' "$path" 2>/dev/null || stat -f '%u %Lp' "$path" 2>/dev/null || echo "")
        case "$info" in
            "0 "*) ;;
            *) return 1 ;;
        esac
        # Group or others may write: the last two octal digits carry a 2.
        case "${info#0 }" in
            *[2367][0-7]|*[0-7][2367]) return 1 ;;
        esac
    done
    return 0
}

# _fp_run_fp <home> <fp binary> <arguments…>
#   Runs an fp for the stack at <home>, with FP_HOME set. An elevated upgrade
#   must not run, as root, a program an unprivileged account can replace:
#     - the fp this installer brought (FP_LOCAL_FP_BINARY) is the installer's
#       own. It runs as the stack's owner when there is one to switch to (the
#       files it makes must be the owner's), else as the caller.
#     - any other fp, such as <home>/bin/fp, runs as the account that owns
#       the stack's folder. With no such account to switch to, it runs as
#       root only when it, its folder and the stack's folder all belong to
#       root and nobody else may write them. Otherwise it is not run (126).
#   The owner is read from the folder itself, not from a file inside it.
#   Sets _FP_STACK_OWNER to the account, or "" when it ran as the caller.
_fp_run_fp() {
    local home="$1" bin="$2" owner="" ohome="" own=0
    shift 2
    _FP_STACK_OWNER=""
    if [ "$(id -u)" != "0" ]; then
        env FP_HOME="$home" "$bin" "$@"; return
    fi
    if [ -n "${FP_LOCAL_FP_BINARY:-}" ] && [ "$bin" = "$FP_LOCAL_FP_BINARY" ]; then own=1; fi
    owner=$(stat -c '%U' "$home" 2>/dev/null || stat -f '%Su' "$home" 2>/dev/null || echo "")
    case "$owner" in
        ""|root|UNKNOWN) owner="" ;;
    esac
    if [ -n "$owner" ]; then
        ohome=$(getent passwd "$owner" 2>/dev/null | cut -d: -f6 || true)
        if command -v runuser >/dev/null 2>&1; then
            _FP_STACK_OWNER="$owner"
            runuser -u "$owner" -- env HOME="${ohome:-$home}" FP_HOME="$home" "$bin" "$@"; return
        elif command -v sudo >/dev/null 2>&1; then
            _FP_STACK_OWNER="$owner"
            sudo -n -H -u "$owner" -- env FP_HOME="$home" "$bin" "$@"; return
        fi
    fi
    if [ "$own" = 1 ] || _fp_root_owned "$bin" "$(dirname "$bin")" "$home"; then
        env FP_HOME="$home" "$bin" "$@"; return
    fi
    log_warn "${bin} can be replaced by an account that is not root, so it is not run as root"
    return 126
}

# _fp_root_may_run <home> <fp binary>: whether the caller itself may run it
# after the stack's owner could not (the owner has no access to Docker).
_fp_root_may_run() {
    [ "$(id -u)" != "0" ] && return 0
    [ -n "${FP_LOCAL_FP_BINARY:-}" ] && [ "$2" = "$FP_LOCAL_FP_BINARY" ] && return 0
    _fp_root_owned "$2" "$(dirname "$2")" "$1"
}

# The three services that keep their records in the database, and the ones this
# upgrade stopped to copy those records (fp_restart_stopped_services).
_FP_RECORD_SERVICES="falconpulsar-ai-gateway falconpulsar-ai-engine falconpulsar-copilot"
_FP_STOPPED_SERVICES=""

# _fp_stop_record_services <failing|all>
# Stops the services whose records are about to be copied: "failing" the ones
# that do not answer (a service that keeps crashing cannot be asked for a
# snapshot, and no copy may be made under one that is starting again), "all"
# every one that runs. Returns 1 when one could not be stopped.
_fp_stop_record_services() {
    local which="$1" name state
    for name in $_FP_RECORD_SERVICES; do
        state="$(docker inspect --format '{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' "$name" 2>/dev/null)" || continue
        case "$state" in
            created*|exited*|dead*|"") continue ;;
            "running healthy"|"running none") [ "$which" = "all" ] || continue ;;
        esac
        [ "$which" = "all" ] || log_info "${name} is not working (${state}); stopping it so its records can be copied"
        # Remembered first: one that Docker stopped but failed to report is
        # started again too.
        _FP_STOPPED_SERVICES="${_FP_STOPPED_SERVICES} ${name}"
        docker stop -t 60 "$name" >/dev/null 2>&1 || { log_error "${name} could not be stopped"; return 1; }
    done
    return 0
}

# fp_restart_stopped_services: the upgrade stops before it replaced anything,
# so what it stopped for the copy runs again as before.
fp_restart_stopped_services() {
    local name list="$_FP_STOPPED_SERVICES"
    _FP_STOPPED_SERVICES=""
    for name in $list; do docker start "$name" >/dev/null 2>&1 || true; done
}

# _fp_archive_has_records <home> <archive>: whether the archive holds a file of
# the same name for every record that is about to move. An fp from before some
# of them existed makes a good archive without them, and does not say so.
_fp_archive_has_records() {
    local path listed
    listed="$(tar -tzf "$2" 2>/dev/null)" || return 1
    while IFS= read -r path; do
        [ -f "$path" ] || continue
        case "
${listed}
" in *"/${path##*/}
"*) ;; *) return 1 ;; esac
    done <<EOF_PATHS
$(_fp_legacy_store_paths "$1")
EOF_PATHS
    return 0
}

# _fp_copy_record_files <home> <archive>
# A copy of the records without fp: the services' SQLite files with their
# journals, and the stack's settings, in one archive. For a stack whose fp is
# missing, or too old to back it up. The services are stopped first: the copy
# could be torn otherwise, and a journal comes and goes with its service, so
# the files are listed after that. The archive is made as the stack's owner
# (_fp_run_fp); when that account cannot read or write one of the files, as
# root, and then it stays root's. It takes its name only once it was read back
# whole.
_fp_copy_record_files() {
    local home="$1" out="$2" path extra tmp
    local -a files
    _fp_stop_record_services all || return 1
    files=()
    while IFS= read -r path; do
        [ -f "$path" ] || continue
        files+=("${path#/}")
        for extra in -wal -shm -journal; do
            if [ -f "${path}${extra}" ]; then files+=("${path#/}${extra}"); fi
        done
    done <<EOF_PATHS
$(_fp_legacy_store_paths "$home")
EOF_PATHS
    [ "${#files[@]}" -gt 0 ] || return 1
    for path in .env compose.yml gateway.yaml auth-policy.json; do
        if [ -f "${home}/${path}" ]; then files+=("${home#/}/${path}"); fi
    done
    # The system's own sh and tar, so they may run as the caller where the
    # stack belongs to root.
    # shellcheck disable=SC2016  # expanded by the inner shell
    if FP_LOCAL_FP_BINARY=/bin/sh _fp_run_fp "$home" /bin/sh -c 'umask 077; COPYFILE_DISABLE=1; export COPYFILE_DISABLE; out="$1"; shift; exec tar -C / -czf "$out" "$@"' sh "${out}.partial" "${files[@]}" </dev/null \
        && _fp_archive_is_whole "${out}.partial" "${#files[@]}" && mv "${out}.partial" "$out"; then
        return 0
    fi
    rm -f "${out}.partial" 2>/dev/null || true
    [ "$(id -u)" = "0" ] && [ -n "$_FP_STACK_OWNER" ] || return 1
    log_warn "the copy could not be made as ${_FP_STACK_OWNER}; trying as $(id -un)"
    # Not written inside a folder another account can change meanwhile.
    tmp="$(mktemp /var/tmp/falconpulsar-records-XXXXXXXX)" || return 1
    if tar -C / -czf "$tmp" "${files[@]}" </dev/null && _fp_archive_is_whole "$tmp" "${#files[@]}" && mv "$tmp" "$out"; then
        return 0
    fi
    rm -f "$tmp" 2>/dev/null || true
    return 1
}

# _fp_archive_is_whole <archive> <files>: it reads to its end and holds that
# many. Counted, not compared by name: tar prints a name its own way.
_fp_archive_is_whole() {
    local listed
    listed="$(tar -tzf "$1" 2>/dev/null)" || return 1
    [ "$(printf '%s\n' "$listed" | wc -l | tr -d ' ')" = "$2" ]
}

# fp_backup_before_database_move <home>
# Before the services' first start with the database: one archive of their
# records and the stack's settings. Core's data is left out: this upgrade does
# not touch it. The installed fp makes it when it can, while the stack runs. A
# service that keeps failing is stopped first, because no fp from before the
# database can copy one: that is the state of a site that got the new images
# without the database, and this upgrade is what repairs it. When fp cannot
# make the archive, the installer copies the files itself
# (_fp_copy_record_files). Returns 1, and the upgrade stops with nothing
# changed, when neither worked. An installation with no file left to copy is
# passed over. FP_SKIP_DATABASE_MOVE_BACKUP=1 is for an operator who already
# holds a copy of the stack folder.
_FP_DB_MOVE_BACKUP=""
fp_backup_before_database_move() {
    local home="$1" fp_bin="$1/bin/fp" out owner stamp
    _FP_DB_MOVE_BACKUP=""
    _fp_database_move_pending "$home" || return 0
    if [ "${FP_SKIP_DATABASE_MOVE_BACKUP:-}" = "1" ]; then
        log_warn "FP_SKIP_DATABASE_MOVE_BACKUP=1: no backup is made before the services' records move into the database"
        return 0
    fi
    log_step "Upgrade in place: backing up the services' records before they move into the database"
    mkdir -p "${home}/backups" || { log_error "could not create ${home}/backups. Nothing was changed."; return 1; }
    # An elevated upgrade must not write, or change an owner, through a link.
    if [ -L "${home}/backups" ] || [ ! -d "${home}/backups" ]; then
        log_error "${home}/backups is not a folder. Nothing was changed."
        return 1
    fi
    # The stack's owner, read from the folder as _fp_run_fp does, writes the
    # backup, so the folder is theirs first.
    owner=$(stat -c '%U:%G' "$home" 2>/dev/null || stat -f '%Su:%Sg' "$home" 2>/dev/null || echo "")
    if [ -n "$owner" ]; then chown -h "$owner" "${home}/backups" 2>/dev/null || true; fi
    stamp="$(date -u +%Y%m%dT%H%M%SZ)"
    out="${home}/backups/before-database-${stamp}.tar.gz"
    local made=0
    if ! _fp_stop_record_services failing; then
        log_error "Nothing was changed."
        return 1
    fi
    local failing="$_FP_STOPPED_SERVICES" name
    # fp opens the files, which may change them. Those a failed upgrade put back
    # stay as they are, or the next attempt could not tell they are the same.
    if [ -x "$fp_bin" ] && [ "${#_FP_PUT_BACK_SAME}" -le 1 ]; then
        if _fp_run_fp "$home" "$fp_bin" backup --skip-core "$out" </dev/null && [ -s "$out" ]; then
            made=1
        elif [ -n "${_FP_STACK_OWNER:-}" ] && _fp_root_may_run "$home" "$fp_bin"; then
            # The owner may have no access to Docker (a stack run by root alone).
            log_warn "the backup could not be made as ${_FP_STACK_OWNER}; trying as $(id -un)"
            rm -f "$out" 2>/dev/null || true
            if FP_HOME="$home" "$fp_bin" backup --skip-core "$out" </dev/null && [ -s "$out" ]; then made=1; fi
        fi
    fi
    if [ "$made" = "1" ] && ! _fp_archive_has_records "$home" "$out"; then
        log_warn "the installed fp is older than some of these records and left them out"
        made=0
    fi
    if [ "$made" != "1" ]; then
        rm -f "$out" 2>/dev/null || true
        # Another name: this one is a plain copy, which fp restore cannot read.
        out="${home}/backups/files-before-database-${stamp}.tar.gz"
        log_info "copying the records' files without fp"
        if _fp_copy_record_files "$home" "$out"; then made=2; fi
    fi
    if [ "$made" = "0" ]; then
        rm -f "$out" 2>/dev/null || true
        log_error "The backup before the move into the database failed (see above). Nothing was changed."
        log_error "Check the free disk space and that ${home}/backups can be written, then run the upgrade again."
        log_error "If you already hold a copy of ${home}, run the upgrade again with FP_SKIP_DATABASE_MOVE_BACKUP=1."
        return 1
    fi
    # The services that worked go on while the images are pulled.
    for name in $_FP_STOPPED_SERVICES; do
        case " $failing " in *" $name "*) ;; *) docker start "$name" >/dev/null 2>&1 || true ;; esac
    done
    _FP_STOPPED_SERVICES="$failing"
    # The archive holds .env: readable by the stack's owner only.
    chmod 0600 "$out" 2>/dev/null || true
    # A copy root had to make stays root's: it may hold what its owner cannot read.
    if [ -n "$owner" ] && [ "$made" = "1" ]; then chown -h "$owner" "$out" 2>/dev/null || true; fi
    _FP_DB_MOVE_BACKUP="$out"
    log_success "backup written: ${out}"
    return 0
}

# _fp_database_copies: asks the running database which services already have
# a record in it. Prints "engine|<tables with rows>", "copilot|<tables with
# rows>" and one "gateway|<file name>" for each file the AI Gateway copied.
# The rule is each service's own: the Engine and Command Center copy only
# into a record with no row in it, and the Gateway keeps the names of the
# files it copied. Fails when the database cannot be asked.
_fp_database_copies() {
    docker exec -i falconpulsar-postgres psql -U postgres -d falconpulsar -At -v ON_ERROR_STOP=1 <<'EOF_SQL'
select 'engine|'||count(*) from pg_tables t where schemaname='engine' and (xpath('//c/text()', query_to_xml(format('select 1 as c from %I.%I limit 1', schemaname, tablename), false, false, '')))[1] is not null;
select 'copilot|'||count(*) from pg_tables t where schemaname='copilot' and (xpath('//c/text()', query_to_xml(format('select 1 as c from %I.%I limit 1', schemaname, tablename), false, false, '')))[1] is not null;
select 'gateway|'||x::text from pg_tables t, unnest(xpath('//name/text()', query_to_xml(format('select name from %I.%I', schemaname, tablename), false, false, ''))) x where tablename='fp_imported_files' and schemaname in ('gateway','gateway_history');
EOF_SQL
}

# fp_check_second_database_move <home> <compose profile flags>
# A second attempt: a service's file is there under its own name AND the
# database already holds that service's record, from an upgrade that failed or
# was undone. The service would use the record in the database and leave the
# file alone, so whatever was done with the previous version since then would
# stay behind without a word. The upgrade stops here, before a service is
# changed, and names the files. FP_DATABASE_MOVE=use-database goes on with the
# record in the database; use-files sets that record aside so the files are
# copied again (_fp_use_files_again).
# Returns 0 to go on, 1 to stop. Does nothing when the database has no volume
# yet: nothing can have been copied into it.
fp_check_second_database_move() {
    local home="$1" profiles="${2:-}" path copies line found="" copied
    _fp_database_move_pending "$home" || return 0
    docker volume inspect falconpulsar-postgres-data >/dev/null 2>&1 || return 0
    # The database alone is started, to be asked. The services are untouched.
    # shellcheck disable=SC2086  # word-splitting of the flag list is intended
    if ! ( cd "$home" && docker compose $profiles up -d postgres ) >/dev/null 2>&1 \
       || ! fp_wait_upgrade_container falconpulsar-postgres; then
        log_error "The database did not start, so the upgrade cannot tell whether it already holds the services' records. No service was changed."
        return 1
    fi
    if ! copies="$(_fp_database_copies 2>/dev/null)"; then
        log_error "The database could not be asked whether it already holds the services' records. No service was changed."
        return 1
    fi
    while IFS= read -r path; do
        [ -f "$path" ] || continue
        case "$path" in
            */db/fp-agentics.db) line="$(printf '%s\n' "$copies" | sed -n 's/^engine|//p' | head -n1)"
                if [ "${line:-0}" -gt 0 ] 2>/dev/null; then found="${found}${path}"$'\n'; fi ;;
            */command-center.db) line="$(printf '%s\n' "$copies" | sed -n 's/^copilot|//p' | head -n1)"
                if [ "${line:-0}" -gt 0 ] 2>/dev/null; then found="${found}${path}"$'\n'; fi ;;
            *)  if printf '%s\n' "$copies" | grep -qxF "gateway|${path##*/}"; then found="${found}${path}"$'\n'; fi ;;
        esac
    done <<EOF_PATHS
$(_fp_legacy_store_paths "$home")
EOF_PATHS
    if [ -n "$found" ] && [ -z "${FP_DATABASE_MOVE:-}" ]; then
        copied="$found"; found=""
        while IFS= read -r path; do
            [ -n "$path" ] || continue
            if _fp_was_put_back "$path"; then log_info "${path}: put back by an upgrade that failed and not changed since; the database holds it"
            else found="${found}${path}"$'\n'; fi
        done <<EOF_FOUND
${copied}
EOF_FOUND
    fi
    [ -n "$found" ] || return 0
    if [ "${FP_DATABASE_MOVE:-}" = "use-database" ]; then
        log_warn "FP_DATABASE_MOVE=use-database: the record in the database is used. These files stay where they are and are not read:"
        printf '%s' "$found" | while IFS= read -r path; do log_warn "  ${path}"; done
        return 0
    fi
    if [ "${FP_DATABASE_MOVE:-}" = "use-files" ]; then
        _fp_use_files_again "$home" "$profiles" "$found" "$copies"
        return $?
    fi
    log_error "The database already holds a copy of these records, from an earlier upgrade, and the files are here too:"
    printf '%s' "$found" | while IFS= read -r path; do log_error "  ${path}"; done
    log_error "The services would use the copy in the database and leave these files alone: anything done with the previous version since that upgrade would stay behind."
    log_error "No service was changed. Run the upgrade again with one of:"
    log_error "  FP_DATABASE_MOVE=use-database   go on with the copy in the database; the files stay and are not read"
    log_error "  FP_DATABASE_MOVE=use-files      copy the files in again; the copy in the database is set aside, not dropped"
    return 1
}

# _fp_psql_admin <statement>: one statement list, one transaction, as the
# database's administrator on the socket inside the container.
_fp_psql_admin() {
    docker exec -i falconpulsar-postgres psql -X -q -At -v ON_ERROR_STOP=1 -U postgres -d falconpulsar -c "$1"
}

# _fp_set_schema_aside <schema> <owner> <stamp>
# Renames a service's schema to <schema>_pre_restore_<stamp> and puts an empty
# one, owned by the same login, in its place: one transaction, so the name is
# never without a schema. A schema with no table is left as it is. Prints the
# new name of what was set aside. Nothing is dropped.
_fp_set_schema_aside() {
    local schema="$1" owner="$2" stamp="$3" n aside taken i=1
    n="$(_fp_psql_admin "select count(*) from pg_tables where schemaname='${schema}'")" || return 1
    [ "${n:-0}" -gt 0 ] 2>/dev/null || return 0
    aside="${schema}_pre_restore_${stamp}"
    while :; do
        taken="$(_fp_psql_admin "select 1 from pg_namespace where nspname='${aside}'")" || return 1
        [ "$taken" = "1" ] || break
        i=$((i + 1))
        [ "$i" -le 100 ] || return 1
        aside="${schema}_pre_restore_${stamp}_${i}"
    done
    _fp_psql_admin "alter schema ${schema} rename to ${aside}; create schema ${schema} authorization ${owner}" >/dev/null || return 1
    printf '%s\n' "$aside"
}

# _fp_use_files_again <home> <compose profile flags> <files found> <database copies>
# FP_DATABASE_MOVE=use-files: the services that own the files found are
# stopped, and each one's record in the database is set aside, so the service
# copies its file in again at its next start. The AI Gateway keeps nine files
# in two schemas, set aside together; that is refused unless every file the
# database says it copied is there under its own name, because one that is not
# would be left out of the new record. Returns 0 to go on, 1 to stop.
_fp_use_files_again() {
    local home="$1" profiles="${2:-}" found="$3" copies="$4"
    local path name gwdir="" services="" pairs="" missing="" stamp pair aside asides=""
    while IFS= read -r path; do
        [ -n "$path" ] || continue
        case "$path" in
            */db/fp-agentics.db) case " $services " in *" ai-engine "*) ;; *) services="$services ai-engine"; pairs="$pairs engine:engine" ;; esac ;;
            */command-center.db) case " $services " in *" copilot "*) ;; *) services="$services copilot"; pairs="$pairs copilot:copilot" ;; esac ;;
            *)  gwdir="${path%/*}"
                case " $services " in *" ai-gateway "*) ;; *) services="$services ai-gateway"; pairs="$pairs gateway:gateway gateway_history:gateway" ;; esac ;;
        esac
    done <<EOF_FOUND
$found
EOF_FOUND
    if [ -n "$gwdir" ]; then
        while IFS= read -r name; do
            [ -n "$name" ] || continue
            [ -f "${gwdir}/${name}" ] || missing="${missing} ${name}"
        done <<EOF_NAMES
$(printf '%s\n' "$copies" | sed -n 's/^gateway|//p')
EOF_NAMES
        if [ -n "$missing" ]; then
            log_error "The database holds the AI Gateway's copy of:${missing}"
            log_error "and no file of that name is in ${gwdir}. Replacing the copy in the database would leave it out. No service was changed."
            return 1
        fi
    fi
    # A record is never renamed under a service that may be writing to it.
    # shellcheck disable=SC2086  # word-splitting of both lists is intended
    if ! ( cd "$home" && docker compose $profiles stop $services ) >/dev/null 2>&1; then
        log_error "These could not be stopped, so the copy in the database was left as it is:${services}"
        return 1
    fi
    stamp="$(date -u +%Y%m%d_%H%M%S)"
    for pair in $pairs; do
        if ! aside="$(_fp_set_schema_aside "${pair%%:*}" "${pair##*:}" "$stamp")"; then
            log_error "The copy in the database could not be set aside (schema ${pair%%:*})."
            [ -z "$asides" ] || log_error "Set aside before that, and still in the database:${asides}"
            log_error "These stopped and were not started again:${services}. No file was changed."
            return 1
        fi
        [ -z "$aside" ] || asides="${asides} ${aside}"
    done
    log_warn "FP_DATABASE_MOVE=use-files: the files are copied into the database again. These are read:"
    printf '%s' "$found" | while IFS= read -r path; do log_warn "  ${path}"; done
    [ -z "$asides" ] || log_warn "The copy the database held was set aside, not dropped:${asides}. fp cleanup lists it."
    return 0
}

# The files a failed upgrade put back, as they were then: one "<sum> <path>" a
# line. The database holds the copy made from exactly these, and the upgrade
# left the new services running on it. So a file that is still the same has
# nothing the database lacks, and the next run needs no answer about it.
_fp_put_back_list() { printf '%s/backups/.put-back-after-failed-move\n' "$1"; }
_fp_store_sum() {
    local part
    for part in "$1" "$1-wal" "$1-journal"; do
        if [ -f "$part" ]; then cksum < "$part" 2>/dev/null || return 1; else echo none; fi
    done | tr ' \n' '__'
}
# Asked at the start of an upgrade: the backup may open a file and tidy its
# journal into it, which changes the bytes and not the record.
_FP_PUT_BACK_SAME=""
_fp_remember_put_back() { # <home>
    local list path; list="$(_fp_put_back_list "$1")"
    _FP_PUT_BACK_SAME=$'\n'
    [ -f "$list" ] || return 0
    while IFS= read -r path; do
        [ -f "$path" ] || continue
        if grep -qxF -- "$(_fp_store_sum "$path") $path" "$list" 2>/dev/null; then _FP_PUT_BACK_SAME="${_FP_PUT_BACK_SAME}${path}"$'\n'; fi
    done <<EOF_PATHS
$(_fp_legacy_store_paths "$1")
EOF_PATHS
}
_fp_was_put_back() { case "$_FP_PUT_BACK_SAME" in *$'\n'"$1"$'\n'*) return 0 ;; esac; return 1; }

# fp_restore_legacy_store_files <home> <since>
# Puts back, under its own name, each file a service renamed at or after
# <since> (a UTC time written like the one in the name: 20261204T124033Z), with
# the journal that was renamed beside it. A file that is there under its own
# name is never replaced. Prints how many files it put back.
fp_restore_legacy_store_files() {
    local home="$1" since="$2" path kept stamp rest count=0 back="" list kept_list
    while IFS= read -r path; do
        [ -n "$path" ] || continue
        [ -e "$path" ] && continue
        for kept in "${path}".migrated-*; do
            [ -f "$kept" ] || continue
            rest="${kept#"${path}.migrated-"}"
            stamp="${rest%%-*}"
            # Same length and letters: comparing the text compares the times.
            if [ "${#stamp}" -ne "${#since}" ] || [[ "$stamp" < "$since" ]]; then continue; fi
            rest="${rest#"$stamp"}"
            if [ -e "${path}${rest}" ]; then continue; fi
            if mv "$kept" "${path}${rest}"; then count=$((count + 1)); fi
        done
        if [ -f "$path" ]; then back="${back}$(_fp_store_sum "$path") ${path}"$'\n'; fi
    done <<EOF_PATHS
$(_fp_legacy_store_paths "$home")
EOF_PATHS
    if [ -n "$back" ]; then
        # Made new, never written through a link.
        list="$(_fp_put_back_list "$home")"
        mkdir -p "${list%/*}" 2>/dev/null || true
        if kept_list="$(cat "$list" 2>/dev/null)" && [ -n "$kept_list" ]; then back="${back}${kept_list}"$'\n'; fi
        rm -f "$list" 2>/dev/null || true
        ( set -C; umask 077; printf '%s' "$back" > "$list" ) 2>/dev/null || true
    fi
    printf '%s\n' "$count"
}

# fp_database_move_failed <home>
# Called when the upgrade fails after the services were started with the
# database for the first time. Does nothing on any other upgrade.
_FP_DB_MOVE_SINCE=""
fp_database_move_failed() {
    local home="$1" since="$_FP_DB_MOVE_SINCE" count
    [ -n "$since" ] || return 0
    _FP_DB_MOVE_SINCE=""
    count="$(fp_restore_legacy_store_files "$home" "$since")"
    if [ "${count:-0}" -gt 0 ]; then
        log_warn "The upgrade failed after the services' records were copied into the database."
        log_warn "${count} file(s) are back under their own names, as the previous version reads them."
        log_warn "The copy in the database is kept. A service that finds its record there uses it and leaves its file alone."
    fi
    if [ -n "$_FP_DB_MOVE_BACKUP" ]; then
        case "${_FP_DB_MOVE_BACKUP##*/}" in
            files-*) log_warn "The copy of the files made before the move: ${_FP_DB_MOVE_BACKUP} (a tar archive; its paths start at /)" ;;
            *) log_warn "The backup made before the move: ${_FP_DB_MOVE_BACKUP} (restore with: fp restore <file>)" ;;
        esac
    fi
}

# Upgrade fast-path: migrate the stack configuration, check compatibility,
# then pull/recreate and verify. Returns 0 on success, 1 if not applicable,
# and 2 on failure. A failure must never fall through into reinstall.
#
# Besides pulling images, the fast-path migrates legacy installs to the
# mandatory AI Gateway: it refreshes the product-managed stack files
# (compose.yml, nginx.conf), provisions gateway.yaml and the gateway
# secrets when missing (existing secrets are always carried forward,
# never regenerated), and hard-gates on the gateway's health endpoint.
#
# Re-verifies registry access before pulling so expired credentials surface
# as a clean re-auth prompt rather than as a generic pull failure several
# retries later. Without this step, an upgrade against a private registry
# whose token rotated since the original install would fail with a noisy
# "manifest unknown" / "unauthorized" error from `docker compose pull`,
# and the operator would have no obvious path to fix it. By calling
# `fp_registry_ensure_access` first the operator gets the same auth UX
# they had at install time.
fp_try_upgrade_fastpath() {
    local rc=0
    _FP_DB_MOVE_SINCE=""
    _FP_ROLLBACK_FP=""
    _FP_STOPPED_SERVICES=""
    _fp_remember_put_back "$1"
    # Ctrl-C, or a session that drops: what was stopped runs again.
    trap 'trap - INT TERM HUP; fp_on_fatal "the installer was interrupted"; exit 130' INT TERM HUP
    _fp_upgrade_fastpath_run "$@" || rc=$?
    trap - INT TERM HUP
    # Stopped for the backup, and no container was replaced after it.
    if [ "$rc" -ne 0 ]; then fp_restart_stopped_services; fi
    # A failure after the services' first start with the database: their
    # files go back under their own names (nothing happens otherwise).
    if [ "$rc" -eq 2 ]; then fp_database_move_failed "$1"; fi
    # The rollback point taken before the first change learns how it went.
    if [ "$rc" -eq 0 ]; then fp_settle_rollback_point "$1" ""; fi
    if [ "$rc" -eq 2 ]; then fp_settle_rollback_point "$1" "the installer's upgrade in place did not finish"; fi
    return "$rc"
}

# ── The way back from an upgrade in place ───────────────────────────────
# Before the upgrade changes anything, fp takes a rollback point: the running
# images under a local tag, the stack files, and a backup of the configuration
# (the database, the services' own data, a copy of Core's catalog). Core's
# history stays where it is, and a rollback leaves Core's data directory alone.
# `fp rollback` returns to it. The same point `fp update --apply` takes.
#
# It needs an fp that can take one: the one this installer brought
# (FP_LOCAL_FP_BINARY), else the one already installed. With neither, the
# upgrade goes on and says there is no way back: an fp too old to take a
# point is exactly what this upgrade replaces.
#
# FP_SKIP_ROLLBACK_POINT=1 passes the step over. FP_UPDATE_ROLLBACK in .env
# (config, full, images, off) is fp's own switch and is honoured by fp.
_fp_rollback_capable_fp() {
    local home="$1" candidate
    # The installer may run as root, and the fp in the stack's folder belongs
    # to the stack's owner, who can replace it: that one is only ever run as
    # its owner, never as root. The fp this installer brought is the
    # installer's own and may run as the caller.
    candidate="${FP_LOCAL_FP_BINARY:-}"
    if [ -n "$candidate" ] && [ -x "$candidate" ] \
        && "$candidate" rollback --help 2>/dev/null | grep -q -- '--take'; then
        printf '%s\n' "$candidate"
        return 0
    fi
    candidate="${home}/bin/fp"
    if [ -x "$candidate" ] \
        && _fp_run_fp "$home" "$candidate" rollback --help 2>/dev/null | grep -q -- '--take'; then
        printf '%s\n' "$candidate"
        return 0
    fi
    return 1
}

fp_take_rollback_point() {
    local home="$1" fp_bin
    _FP_ROLLBACK_FP=""
    _FP_ROLLBACK_HOME="$home"
    if [ "${FP_SKIP_ROLLBACK_POINT:-}" = "1" ]; then
        log_warn "FP_SKIP_ROLLBACK_POINT=1: this upgrade keeps no way back"
        return 0
    fi
    if ! fp_bin="$(_fp_rollback_capable_fp "$home")"; then
        log_warn "the fp on this machine cannot take a rollback point, so this upgrade keeps no way back (the next one will)"
        return 0
    fi
    log_step "Taking a rollback point, so this upgrade can be undone with fp rollback"
    # As the stack's owner: the point's files must be the owner's, and the
    # backup's snapshots are written by the services' own user.
    if ! _fp_run_fp "$home" "$fp_bin" rollback --take --best-effort; then
        # The owner may not be allowed to use Docker; the caller is. Only an
        # fp nobody but root can replace runs as the caller (_fp_root_may_run).
        if [ -n "$_FP_STACK_OWNER" ] && _fp_root_may_run "$home" "$fp_bin" \
            && env FP_HOME="$home" "$fp_bin" rollback --take --best-effort; then
            log_warn "the rollback point was taken as $(id -un), not as ${_FP_STACK_OWNER}"
            _FP_ROLLBACK_FP="$fp_bin"
            return 0
        fi
        log_error "the rollback point could not be taken, and nothing was changed"
        log_error "to upgrade with no way back: FP_SKIP_ROLLBACK_POINT=1"
        return 1
    fi
    _FP_ROLLBACK_FP="$fp_bin"
    return 0
}

# fp_settle_rollback_point <home> <failure, empty when the upgrade finished>
fp_settle_rollback_point() {
    local home="$1" failure="$2"
    [ -n "${_FP_ROLLBACK_FP:-}" ] || return 0
    if [ -n "$failure" ]; then
        _fp_run_fp "$home" "$_FP_ROLLBACK_FP" rollback --settle-failed "$failure" || true
    else
        _fp_run_fp "$home" "$_FP_ROLLBACK_FP" rollback --settle \
            || log_warn "the rollback point could not be recorded as finished; fp rollback --list shows it"
    fi
    _FP_ROLLBACK_FP=""
}

# fp_on_fatal <reason>: the installer is about to stop on an error (die, or
# the ERR trap). If this upgrade took a rollback point, the point learns the
# upgrade failed; fp rollback --list then says so. Settling clears
# _FP_ROLLBACK_FP, so it happens once.
fp_on_fatal() {
    fp_restart_stopped_services
    [ -n "${_FP_ROLLBACK_FP:-}" ] && [ -n "${_FP_ROLLBACK_HOME:-}" ] || return 0
    fp_settle_rollback_point "$_FP_ROLLBACK_HOME" "${1:-the installer stopped on an error}"
}

_fp_upgrade_fastpath_run() {
    local home="$1"
    if [ "${FP_INSTALL_ACTION:-}" != "upgrade" ]; then return 1; fi
    # An unfinished fp rollback keeps compose.yml off its path on purpose. The
    # check below would read that as "no stack here" and fall through to the
    # full installer, on data that may be half placed.
    if [ -f "${home}/rollback/IN_PROGRESS" ]; then
        log_error "an fp rollback did not finish: run fp rollback to finish it, then upgrade"
        return 2
    fi
    if [ ! -f "${home}/compose.yml" ]; then return 1; fi

    # Re-probe the registry. The function is sourced from registry_auth.sh
    # by the install.sh entry points (linux/install.sh + macos/install.sh).
    # In the rare case it isn't available (caller invoked us directly with
    # a stripped environment), fall through to the pull and let it surface
    # whatever the underlying docker error is.
    if declare -f fp_registry_ensure_access >/dev/null 2>&1; then
        if ! fp_registry_ensure_access; then
            log_error "registry access could not be established; aborting upgrade"
            return 2
        fi
    fi

    # Before anything is changed: the way back.
    fp_take_rollback_point "$home" || return 2

    # Before anything is changed: when the services still keep their records
    # in files, this upgrade moves them into the database, and a backup is
    # taken first, with the stack as it runs now. No backup, no upgrade.
    local db_move_pending=0
    if _fp_database_move_pending "$home"; then db_move_pending=1; fi
    fp_backup_before_database_move "$home" || return 2

    # ── Stack-file migration ────────────────────────────────────────────
    # compose.yml and nginx.conf are product-managed: re-copy the bundled
    # versions so the upgraded stack matches the images being pulled (in
    # particular, legacy compose.yml files gated ai-gateway behind the
    # retired "ai" compose profile). gateway.yaml is user-editable, so it
    # is only provisioned when missing. REPO_ROOT is set by the
    # install.sh entry points that source this file.
    log_step "Upgrade in place: refreshing stack files"
    local shared_dir="${REPO_ROOT:-}/shared"
    if [ -f "${shared_dir}/compose.yml" ]; then
        # Preserve the stack files' ownership across the copy — on Linux
        # the installer runs as root but the stack dir belongs to the
        # falconpulsar user. stat flags differ between GNU and BSD.
        local stack_owner
        stack_owner=$(stat -c '%U:%G' "${home}/compose.yml" 2>/dev/null || stat -f '%Su:%Sg' "${home}/compose.yml" 2>/dev/null || echo "")
        for policy_file in engine-seccomp.json engine-seccomp.LICENSE engine-seccomp.source; do
            cp "${shared_dir}/${policy_file}" "${home}/${policy_file}" \
                || die "could not refresh ${home}/${policy_file}"
            chmod 0644 "${home}/${policy_file}"
            if [ -n "$stack_owner" ]; then chown "$stack_owner" "${home}/${policy_file}" 2>/dev/null || true; fi
        done
        cp "${shared_dir}/compose.yml" "${home}/compose.yml" \
            || die "could not refresh ${home}/compose.yml"
        if [ -f "${shared_dir}/nginx.conf" ]; then
            cp "${shared_dir}/nginx.conf" "${home}/nginx.conf" \
                || die "could not refresh ${home}/nginx.conf"
        fi
        # A broken earlier install can leave gateway.yaml as a DIRECTORY:
        # docker auto-creates missing bind-mount sources as directories, so
        # a compose up that ran before the config existed plants one. The
        # [ ! -f ] below is false for a directory, so the default config
        # would never land and the gateway would crash-loop on the
        # directory mount forever. Clear it so the refresh can write the
        # real file (same repair as the full-install paths).
        if [ -d "${home}/gateway.yaml" ]; then
            log_warn "${home}/gateway.yaml is a directory (docker auto-created it on a broken install) — removing it"
            rm -rf "${home}/gateway.yaml"
        fi
        if [ ! -f "${home}/gateway.yaml" ] && [ -f "${shared_dir}/gateway.yaml" ]; then
            # tr instead of cp: strip Windows CRLF on the way in — the
            # gateway's YAML loader crash-loops on \r bytes (see the same
            # defensive scrub in linux/install.sh).
            tr -d '\r' < "${shared_dir}/gateway.yaml" > "${home}/gateway.yaml" \
                || die "could not write ${home}/gateway.yaml"
            log_info "copied default gateway.yaml"
        fi
        # Defensive: also strip CRLF from a pre-existing gateway.yaml —
        # pre-fix Windows/WSL installs shipped one with \r line endings,
        # which crash-loop the gateway's YAML loader (same repair as the
        # full-install path). tr through a temp file rather than `sed -i`:
        # this file also runs on macOS/BSD. The chmod/chown below restore
        # mode and ownership after the rewrite.
        if [ -f "${home}/gateway.yaml" ] \
           && grep -q "$(printf '\r')" "${home}/gateway.yaml" 2>/dev/null; then
            if ! tr -d '\r' < "${home}/gateway.yaml" > "${home}/gateway.yaml.tmp" \
               || ! mv "${home}/gateway.yaml.tmp" "${home}/gateway.yaml"; then
                die "could not scrub CRLF from ${home}/gateway.yaml"
            fi
            log_info "stripped CRLF line endings from existing gateway.yaml"
        fi
        chmod 0644 "${home}/compose.yml" "${home}/nginx.conf" "${home}/gateway.yaml" 2>/dev/null || true
        if [ -n "$stack_owner" ]; then
            chown "$stack_owner" "${home}/compose.yml" "${home}/nginx.conf" "${home}/gateway.yaml" 2>/dev/null || true
        fi
    else
        log_warn "bundled stack files not found under ${shared_dir} — keeping the existing compose.yml"
    fi

    # ── .env migration ──────────────────────────────────────────────────
    # The existing .env is edited in place, never rewritten, so secrets
    # (FP_API_KEY / FP_GATEWAY_SECRET / FP_BRIDGE_TOKEN / FP_MCP_TOKEN) always carry
    # forward. Only missing pieces are provisioned.
    if [ -f "${home}/.env" ]; then
        # Legacy .env compat: scrub FP_AI_GATEWAY_ENABLED=false left by
        # the retired opt-out prompt. Current code never reads the key,
        # but older fp / tray binaries still do — force it true so they
        # treat the now-mandatory gateway as part of the stack.
        if grep -q '^FP_AI_GATEWAY_ENABLED=' "${home}/.env" \
           && ! grep -q '^FP_AI_GATEWAY_ENABLED=true$' "${home}/.env"; then
            local env_content
            env_content=$(sed 's/^FP_AI_GATEWAY_ENABLED=.*/FP_AI_GATEWAY_ENABLED=true/' "${home}/.env")
            printf '%s\n' "$env_content" > "${home}/.env"
            log_info "set FP_AI_GATEWAY_ENABLED=true in .env (AI Capabilities are a mandatory component)"
        fi
        # Legacy .env compat: the AI Engine used to be an opt-in module
        # behind compose profile "engine". It is now a STANDARD service
        # (no profile), so compose starts it regardless — but every
        # consumer that still gates on the flag (fp console, both trays,
        # and the copilot service's FP_ENGINE_REQUIRED) would hide it
        # while it runs. Force the recorded value true on upgrade.
        if grep -q '^FP_AI_ENGINE_ENABLED=' "${home}/.env" \
           && ! grep -q '^FP_AI_ENGINE_ENABLED=true$' "${home}/.env"; then
            local eng_env_content
            eng_env_content=$(sed 's/^FP_AI_ENGINE_ENABLED=.*/FP_AI_ENGINE_ENABLED=true/' "${home}/.env")
            printf '%s\n' "$eng_env_content" > "${home}/.env"
            log_info "set FP_AI_ENGINE_ENABLED=true in .env (the AI Engine is now a standard component)"
        elif ! grep -q '^FP_AI_ENGINE_ENABLED=' "${home}/.env"; then
            printf 'FP_AI_ENGINE_ENABLED=true\n' >> "${home}/.env"
            log_info "added FP_AI_ENGINE_ENABLED=true to .env (the AI Engine is now a standard component)"
        fi
        # SEC-001: legacy installs that skipped the gateway have no bridge
        # secret. Generate one only when absent — both core and ai-gateway
        # read it, and they pick it up on the recreate below.
        if ! grep -q '^FP_BRIDGE_TOKEN=.' "${home}/.env"; then
            local bridge_token
            if command -v openssl >/dev/null 2>&1; then
                bridge_token="$(openssl rand -hex 32)"
            else
                bridge_token="$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')"
            fi
            printf 'FP_BRIDGE_TOKEN=%s\n' "$bridge_token" >> "${home}/.env"
            log_info "generated FP_BRIDGE_TOKEN (32 random bytes, hex)"
        fi
        # The gateway does not start without its encryption secret. Generated
        # only when absent (a new one would orphan the provider keys it
        # encrypted), and before the start, which waits for the gateway.
        if ! grep -q '^FP_GATEWAY_SECRET=.' "${home}/.env"; then
            local gateway_secret
            gateway_secret="$(fp_random_secret)" || die "cannot generate FP_GATEWAY_SECRET: neither openssl nor /dev/urandom available"
            printf 'FP_GATEWAY_SECRET=%s\n' "$gateway_secret" >> "${home}/.env"
            log_info "generated FP_GATEWAY_SECRET (32 random bytes, hex)"
        fi
        # C7.2: the outside assistant service's secret with the gateway.
        # Minted only when absent, like the bridge token, and before the
        # service is switched on below; kept even when FP_MCP_ENABLED=false.
        if ! grep -q '^FP_MCP_TOKEN=.' "${home}/.env"; then
            local mcp_token
            if command -v openssl >/dev/null 2>&1; then
                mcp_token="$(openssl rand -hex 32)"
            else
                mcp_token="$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')"
            fi
            printf 'FP_MCP_TOKEN=%s\n' "$mcp_token" >> "${home}/.env"
            log_info "generated FP_MCP_TOKEN (32 random bytes, hex)"
        fi
        # The outside assistant service is on by default: an .env without
        # FP_MCP_ENABLED gets it set true, and "mcp" in COMPOSE_PROFILES is
        # made to follow it (added when on, removed when
        # FP_MCP_ENABLED=false). The profile list built below then starts or
        # leaves out the container to match.
        fp_migrate_mcp_setting "${home}/.env"
        # The database's passwords: minted when absent, so an install made
        # before the database was a standard service has them before the
        # stack is brought up. Never replaced (see common.sh).
        fp_ensure_pg_passwords "${home}/.env"
        if ! grep -q '^FP_CONFIRM_SECRET=.' "${home}/.env"; then
            local confirm_secret
            if command -v openssl >/dev/null 2>&1; then
                confirm_secret="$(openssl rand -hex 32)"
            else
                confirm_secret="$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')"
            fi
            printf 'FP_CONFIRM_SECRET=%s\n' "$confirm_secret" >> "${home}/.env"
            log_info "generated FP_CONFIRM_SECRET (32 random bytes, hex)"
        fi
        # The Engine→Command-Center machine door. Fresh installs mint this
        # since alpha.83, but the fleet's upgrade norm is pull-:latest, which
        # never rewrites .env — so every install from before alpha.83 runs
        # with the door silently closed: the Engine posts runbook reports to
        # the incident rooms and each post no-ops for want of the key. Same
        # carry-forward rule as the secrets above: only minted when absent;
        # compose feeds it to BOTH engine and copilot, and the recreate below
        # picks it up.
        if ! grep -q '^FP_CC_MACHINE_KEY=.' "${home}/.env"; then
            local cc_machine_key
            if command -v openssl >/dev/null 2>&1; then
                cc_machine_key="$(openssl rand -hex 32)"
            else
                cc_machine_key="$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')"
            fi
            printf 'FP_CC_MACHINE_KEY=%s\n' "$cc_machine_key" >> "${home}/.env"
            log_info "generated FP_CC_MACHINE_KEY (Engine→Command Center room posts now enabled)"
        fi
        # Anchor the gateway.yaml mount to the stack dir — compose's
        # default resolves relative to FP_DATA_DIR, which breaks for
        # legacy installs created with a custom --data-dir (Docker would
        # bind-mount an auto-created directory over the config file).
        # Same pin the fresh installers write; only added when absent so
        # an operator-set custom path carries forward.
        if ! grep -q '^FP_GATEWAY_CONFIG=' "${home}/.env"; then
            printf 'FP_GATEWAY_CONFIG=%s/gateway.yaml\n' "$home" >> "${home}/.env"
            log_info "anchored FP_GATEWAY_CONFIG to ${home}/gateway.yaml"
        fi
        # The gateway's bind-mounted data dir must exist before `up -d`,
        # otherwise the Docker engine auto-creates it root-owned and the
        # gateway process (running as FP_UID:FP_GID) cannot write its
        # databases. Mirror compose.yml's default when .env has no
        # explicit FP_GATEWAY_DATA_DIR.
        local gw_data_dir
        gw_data_dir="$(_fp_env_value "${home}/.env" FP_GATEWAY_DATA_DIR)"
        if [ -z "$gw_data_dir" ]; then
            local data_dir
            data_dir="$(_fp_env_value "${home}/.env" FP_DATA_DIR)"
            [ -n "$data_dir" ] && gw_data_dir="$(dirname "$data_dir")/ai-gateway-data"
        fi
        if [ -n "$gw_data_dir" ] && [ ! -d "$gw_data_dir" ]; then
            mkdir -p "$gw_data_dir" || die "could not create ${gw_data_dir}"
            local env_uid env_gid
            env_uid="$(_fp_env_value "${home}/.env" FP_UID)"
            env_gid="$(_fp_env_value "${home}/.env" FP_GID)"
            if [ -n "$env_uid" ] && [ -n "$env_gid" ]; then
                chown "${env_uid}:${env_gid}" "$gw_data_dir" 2>/dev/null || true
            fi
            log_info "created AI Gateway data directory: ${gw_data_dir}"
        fi
        # Same treatment for the AI Engine's bind mount: the engine is now
        # a standard service, so a legacy install that had declined it has
        # no ai-engine-data dir — Docker would auto-create it root-owned
        # and the container (running as FP_UID:FP_GID) could not write.
        local eng_data_dir
        eng_data_dir="$(_fp_env_value "${home}/.env" FP_ENGINE_DATA_DIR)"
        if [ -z "$eng_data_dir" ]; then
            local eng_base_dir
            eng_base_dir="$(_fp_env_value "${home}/.env" FP_DATA_DIR)"
            [ -n "$eng_base_dir" ] && eng_data_dir="$(dirname "$eng_base_dir")/ai-engine-data"
        fi
        if [ -n "$eng_data_dir" ] && [ ! -d "$eng_data_dir" ]; then
            mkdir -p "$eng_data_dir" || die "could not create ${eng_data_dir}"
            local eng_uid eng_gid
            eng_uid="$(_fp_env_value "${home}/.env" FP_UID)"
            eng_gid="$(_fp_env_value "${home}/.env" FP_GID)"
            if [ -n "$eng_uid" ] && [ -n "$eng_gid" ]; then
                chown "${eng_uid}:${eng_gid}" "$eng_data_dir" 2>/dev/null || true
            fi
            log_info "created AI Engine data directory: ${eng_data_dir}"
        fi
        # Command Center's data dir + the auth-policy.json the refreshed
        # compose.yml bind-mounts read-only into it. Only when opted in:
        # without the file Docker auto-creates a DIRECTORY at that path and
        # copilot crash-loops (same failure mode as gateway.yaml above).
        if grep -q '^FP_COPILOT_ENABLED=true' "${home}/.env" 2>/dev/null; then
            local cop_data_dir
            cop_data_dir="$(_fp_env_value "${home}/.env" FP_COPILOT_DATA_DIR)"
            [ -z "$cop_data_dir" ] && cop_data_dir="${home}/copilot-data"
            if [ ! -d "$cop_data_dir" ]; then
                mkdir -p "$cop_data_dir" || die "could not create ${cop_data_dir}"
                local cop_uid cop_gid
                cop_uid="$(_fp_env_value "${home}/.env" FP_UID)"
                cop_gid="$(_fp_env_value "${home}/.env" FP_GID)"
                if [ -n "$cop_uid" ] && [ -n "$cop_gid" ]; then
                    chown "${cop_uid}:${cop_gid}" "$cop_data_dir" 2>/dev/null || true
                fi
                log_info "created Command Center data directory: ${cop_data_dir}"
            fi
            if [ -d "${home}/auth-policy.json" ]; then
                log_warn "${home}/auth-policy.json is a directory (docker auto-created it) — removing it"
                rm -rf "${home}/auth-policy.json"
            fi
            if [ ! -f "${home}/auth-policy.json" ]; then
                if declare -f fp_write_auth_policy >/dev/null 2>&1; then
                    fp_write_auth_policy "${home}/auth-policy.json"
                else
                    printf '{\n  "version": 1,\n  "authMode": "local",\n  "ssoProvider": "none",\n  "ssoIssuer": "",\n  "ssoClientId": "",\n  "breakGlassLocalAdmin": true,\n  "notes": "Local break-glass admin always exists. Finish SSO mapping in Web UI Config Hub when ready."\n}\n' \
                        > "${home}/auth-policy.json"
                fi
                chmod 0644 "${home}/auth-policy.json" 2>/dev/null || true
                log_info "provisioned ${home}/auth-policy.json for Command Center"
            fi
        fi
    fi

    # Snapshot the image IDs each compose service currently resolves to,
    # BEFORE the pull. We use these IDs as the cleanup whitelist after the
    # upgrade succeeds — only images that were "ours" prior to the upgrade
    # are candidates for removal, and only if they are now untagged
    # (i.e. the pull brought a newer version that displaced them).
    #
    # This is registry-agnostic: it doesn't care whether the images came
    # from Docker Hub, a private registry, GHCR, a mirror, or an air-gapped
    # tarball — only "was this image ID ours immediately before the pull?"
    # matters. It also can't accidentally touch unrelated images on the
    # operator's machine (which a label-based `docker image prune` could
    # if the label is missing or stripped by a registry).
    local prev_image_ids=""
    local svc current_image
    # --profile ai on every compose invocation below: legacy compose
    # compat (pre-mandatory-gateway installs gated ai-gateway behind the
    # profile, and the stack-file refresh above can be skipped when the
    # bundle is incomplete); a no-op on current compose.yml files.
    #
    # --profile copilot is added when the surviving .env opted into Command
    # Center. A --profile flag on the CLI *REPLACES* COMPOSE_PROFILES from
    # .env (see the note in fp_apply_existing_action), so without naming it
    # here the upgrade would pull+recreate every service EXCEPT copilot,
    # leaving Command Center running the pre-upgrade image. AI Engine needs
    # no profile — it is a standard service.
    local _fp_profiles="--profile ai"
    if grep -q '^FP_COPILOT_ENABLED=true' "${home}/.env" 2>/dev/null; then
        _fp_profiles="${_fp_profiles} --profile copilot"
    fi
    # The outside assistant service is on when "mcp" is in the .env's
    # COMPOSE_PROFILES, which the migration above keeps in step with
    # FP_MCP_ENABLED. Same reason as copilot above.
    # The database has no profile: it is a standard service.
    if fp_env_has_profile "${home}/.env" mcp; then
        _fp_profiles="${_fp_profiles} --profile mcp"
    elif cd "$home" 2>/dev/null; then
        # Turned off (FP_MCP_ENABLED=false): an `up -d` without the profile
        # leaves a running container alone, so stop and remove it here.
        if [ -n "$(docker ps -aq --filter 'name=^falconpulsar-mcp$' 2>/dev/null)" ]; then
            if docker compose --profile mcp rm -sf mcp >/dev/null 2>&1; then
                log_info "stopped and removed falconpulsar-mcp (FP_MCP_ENABLED=false)"
            else
                log_warn "could not remove falconpulsar-mcp — remove it with: docker rm -f falconpulsar-mcp"
            fi
        fi
        cd - >/dev/null 2>&1 || true
    fi
    if cd "$home" 2>/dev/null; then
        # shellcheck disable=SC2086  # word-splitting of the flag list is intended
        for svc in $(docker compose $_fp_profiles config --services 2>/dev/null); do
            # shellcheck disable=SC2086
            current_image=$(docker compose $_fp_profiles images -q "$svc" 2>/dev/null | head -1 || true)
            if [ -n "$current_image" ]; then
                prev_image_ids="${prev_image_ids} ${current_image}"
            fi
        done
        cd - >/dev/null 2>&1 || true
    fi

    log_step "Upgrade in place: pulling latest images"
    if declare -f fp_compose_pull_with_retry >/dev/null 2>&1; then
        fp_compose_pull_with_retry "$home" || return 2
    else
        # shellcheck disable=SC2086
        ( cd "$home" && docker compose $_fp_profiles pull ) || return 2
    fi
    log_step "Upgrade in place: checking Core storage compatibility"
    fp_core_upgrade_preflight "$home" || return 2
    # A second attempt is stopped here: the stack files and images are
    # refreshed, no service is changed yet.
    # shellcheck disable=SC2086
    if [ "$db_move_pending" = "1" ]; then
        fp_check_second_database_move "$home" "$_fp_profiles" || return 2
    fi
    log_step "Upgrade in place: recreating containers"
    # From here Compose starts every service itself.
    _FP_STOPPED_SERVICES=""
    # From here a service may copy its files into the database and rename
    # them: remember the time, to put back the ones renamed after it.
    if [ "$db_move_pending" = "1" ]; then _FP_DB_MOVE_SINCE="$(date -u +%Y%m%dT%H%M%SZ)"; fi
    # shellcheck disable=SC2086
    ( cd "$home" && docker compose $_fp_profiles up -d ) || return 2

    fp_wait_upgrade_container falconpulsar-core || return 2
    if [ "$db_move_pending" = "1" ]; then fp_wait_database_move "$home" "$_fp_profiles" || return 2; fi

    # ── Gateway bootstrap for migrated installs ─────────────────────────
    # Legacy installs that declined the (formerly optional) AI Gateway
    # have no FP_API_KEY — the service token the gateway authenticates
    # against core with. Minting one requires an admin login, so prompt
    # for credentials when they weren't supplied via the environment.
    # Existing tokens are never touched.
    local bootstrapped_gateway=0 ai_setup_incomplete=0 gw_key_state='absent' gw_db_preexists=0
    # Validate a carried-forward key instead of presence-checking it: the
    # .env can hold a well-formed FP_API_KEY that this core has no record
    # of (data volume replaced/restored after the mint, token revoked) —
    # field incident 2026-08. 'invalid' re-enters the mint path below;
    # 'unknown' (core unreachable) carries forward — never force a re-mint
    # on a transient.
    if [ -f "${home}/.env" ] && grep -q '^FP_API_KEY=.' "${home}/.env"; then
        gw_key_state='unknown'
        if declare -f fp_gateway_token_state >/dev/null 2>&1; then
            local vrest_port
            vrest_port="$(sed -n 's/^FP_REST_PORT=//p' "${home}/.env" | tail -n1)"
            # The `up -d` above may have just RECREATED core (image-updating
            # upgrade) — probing a booting core reads connection-refused as
            # 'unknown' and the dead-key case slips through on the exact
            # path this validation exists for. Bounded, non-fatal wait;
            # 'unknown' → keep-key remains the final fallback.
            if declare -f _fp_wait_http >/dev/null 2>&1; then
                _fp_wait_http "http://127.0.0.1:${vrest_port:-${FP_REST_PORT:-7433}}/api/v1/health" 120 "waiting for core before token check" || true
            fi
            gw_key_state="$(fp_gateway_token_state "${home}/.env" "${vrest_port:-${FP_REST_PORT:-7433}}")"
        fi
        case "$gw_key_state" in
            valid)
                log_success "gateway service token verified against core" ;;
            invalid)
                log_warn "the FP_API_KEY in .env is NOT valid on this core (data volume replaced/restored, or the token was revoked)"
                log_warn "re-minting the gateway service token" ;;
            unknown)
                log_warn "could not verify the gateway service token (core not reachable) — keeping it" ;;
        esac
    fi
    if [ -f "${home}/.env" ] \
       && { [ "$gw_key_state" = 'absent' ] || [ "$gw_key_state" = 'invalid' ]; } \
       && declare -f fp_bootstrap_gateway_token >/dev/null 2>&1; then
        if { [ -z "${FP_ADMIN_USER:-}" ] || [ -z "${FP_ADMIN_PASS:-}" ]; } \
           && [ "${FP_ASSUME_YES:-0}" != "1" ] && [ -r /dev/tty ]; then
            printf '\nThe AI Gateway needs a one-time service token, which requires an admin login.\n' >&2
            printf 'Admin username [admin]: ' >&2
            read -r FP_ADMIN_USER </dev/tty || FP_ADMIN_USER=''
            [ -z "$FP_ADMIN_USER" ] && FP_ADMIN_USER='admin'
            printf 'Admin password: ' >&2
            stty -echo </dev/tty 2>/dev/null || true
            read -r FP_ADMIN_PASS </dev/tty || FP_ADMIN_PASS=''
            stty echo </dev/tty 2>/dev/null || true
            printf '\n' >&2
            export FP_ADMIN_USER FP_ADMIN_PASS
        fi
        if [ -n "${FP_ADMIN_USER:-}" ] && [ -n "${FP_ADMIN_PASS:-}" ]; then
            # Record whether the gateway database predates this run BEFORE
            # the recreate below can create one — it gates the seed wipe
            # after the health gate, same as the fresh installers'
            # GATEWAY_DB_PREEXISTS. When the data dir is remapped and we
            # can't see the file, err on PREEXISTS (skip the wipe): stale
            # seed rows are cosmetic, deleting a customer's configured
            # providers is not.
            if [ -f "${home}/ai-gateway-data/ai_config.db" ] || [ ! -d "${home}/ai-gateway-data" ]; then
                gw_db_preexists=1
            fi
            # Mint against the port the stack actually publishes: the
            # .env remap wins over FP_REST_PORT pre-defaulted (unexported)
            # by the installer shell — same precedence as gw_port below.
            # tail -n1: compose's dotenv is last-occurrence-wins.
            local rest_port
            rest_port="$(sed -n 's/^FP_REST_PORT=//p' "${home}/.env" | tail -n1)"
            FP_REST_PORT="${rest_port:-${FP_REST_PORT:-7433}}" \
                fp_bootstrap_gateway_token "${home}/.env"
            bootstrapped_gateway=1
            # Recreate so the gateway container picks up the fresh key.
            # shellcheck disable=SC2086
            ( cd "$home" && docker compose $_fp_profiles up -d ) || return 2
        else
            ai_setup_incomplete=1
            log_warn "cannot mint the AI Gateway service token without admin credentials"
            log_warn "re-run this installer with FP_ADMIN_USER and FP_ADMIN_PASS set to finish AI setup"
            # Persist the incomplete state so fp status / the tray apps
            # can surface it until a token exists.
            # fp_bootstrap_gateway_token drops the marker when the mint
            # eventually succeeds.
            if ! grep -q '^FP_AI_SETUP_INCOMPLETE=' "${home}/.env"; then
                printf 'FP_AI_SETUP_INCOMPLETE=1\n' >> "${home}/.env"
            fi
        fi
    fi

    # Engine token convergence — mirror of the gateway validation above; a
    # stale explicit FP_CORE_TOKEN is deleted so the compose fallback hands
    # the Engine the key that was just verified or re-minted.
    if declare -f fp_reconcile_engine_token >/dev/null 2>&1; then
        fp_reconcile_engine_token "${home}/.env" "${vrest_port:-${FP_REST_PORT:-7433}}"
    fi

    # End-to-end credential gate — same reason as the fresh path: the probe
    # above ran BEFORE `up -d`, and the up can recreate core. Verify what
    # the stack is actually carrying now; re-mint once; fail loudly.
    # With no key and no admin login there is nothing to verify: that is the
    # "AI setup is incomplete" ending below, not a failed upgrade.
    if [ "$ai_setup_incomplete" = "0" ] && declare -f fp_verify_service_credentials >/dev/null 2>&1; then
        fp_verify_service_credentials "${home}/.env" "$home" "${FP_USER:-falconpulsar}" "${vrest_port:-${FP_REST_PORT:-7433}}"
    fi

    # The backup key (FP_BACKUP_KEY) for fp backup's live copy of Core, minted
    # when this upgrade holds an admin login and Core offers the backup lease.
    # Without a login it is left to the first interactive fp backup. Never fatal.
    if declare -f fp_bootstrap_backup_key >/dev/null 2>&1; then
        local bk_port
        bk_port="$(sed -n 's/^FP_REST_PORT=//p' "${home}/.env" 2>/dev/null | tail -n1)"
        fp_bootstrap_backup_key "${home}/.env" "${bk_port:-${FP_REST_PORT:-7433}}"
    fi

    # Hard gate: the AI Gateway must come up healthy, same bar as the
    # fresh-install paths. Honour a port remap from the existing .env:
    # it wins over FP_GATEWAY_PORT pre-defaulted by the installer shell,
    # because that variable is unexported — compose interpolates the
    # published port from .env, so the .env value is what actually binds.
    local gw_port=""
    if [ -f "${home}/.env" ]; then
        gw_port="$(sed -n 's/^FP_GATEWAY_PORT=//p' "${home}/.env" | tail -n1)"
    fi
    gw_port="${gw_port:-${FP_GATEWAY_PORT:-7436}}"
    if declare -f fp_wait_for_gateway_ready >/dev/null 2>&1; then
        if ! fp_wait_for_gateway_ready "${gw_port}"; then
            fp_database_move_failed "$home"
            die "the AI Gateway did not become healthy — inspect: docker logs falconpulsar-ai-gateway"
        fi
    fi
    # Wipe the image's self-seeded provider/model catalog ONLY when this
    # run's mint created a brand-new gateway database. A re-mint over an
    # INVALID key on an established install (revoked token, restored core
    # volume) must NEVER touch ai_config.db — it holds the customer's real
    # providers and their encrypted API keys.
    if [ "$bootstrapped_gateway" = "1" ] && [ "${gw_db_preexists:-0}" = "0" ] \
       && declare -f fp_wipe_gateway_seed_defaults >/dev/null 2>&1; then
        fp_wipe_gateway_seed_defaults falconpulsar-ai-gateway "${gw_port}"
    fi

    # Check the full enabled stack after credential bootstrap. A failed Core,
    # UI, Engine or Command Center must not be reported as a successful update.
    local upgraded_services upgraded_container upgraded_wait
    # shellcheck disable=SC2086
    upgraded_services=$(cd "$home" && docker compose $_fp_profiles config --services) || return 2
    for svc in $upgraded_services; do
        # shellcheck disable=SC2086
        upgraded_container=$(cd "$home" && docker compose $_fp_profiles ps -a -q "$svc") || return 2
        [ -n "$upgraded_container" ] || { log_error "No upgraded container for ${svc}"; return 2; }
        # The services that keep their record in the database copy their
        # earlier SQLite files into it on the first start after the move,
        # before they answer: minutes on a site with years of history. The
        # wait still ends at once on healthy, unhealthy or a restart loop.
        case "$svc" in
            ai-gateway|ai-engine|copilot) upgraded_wait=450 ;;  # 15 minutes
            *) upgraded_wait=90 ;;
        esac
        fp_wait_upgrade_container "$upgraded_container" "$upgraded_wait" || return 2
    done

    # Post-upgrade cleanup: remove each snapshotted previous image ID that
    # is now fully untagged (no RepoTags pointing to it = displaced by the
    # pull). Images that still have any tag are left alone — that covers
    # both "pull was a no-op so the ID is still current" and "operator
    # has a manual backup tag pointing at the same ID". Errors are
    # swallowed: cleanup is best-effort, never fatal to the upgrade.
    local id tag_count removed_count=0
    for id in $prev_image_ids; do
        tag_count=$(docker image inspect "$id" --format '{{len .RepoTags}}' 2>/dev/null || echo "")
        if [ "$tag_count" = "0" ]; then
            if docker image rm "$id" >/dev/null 2>&1; then
                removed_count=$((removed_count + 1))
            fi
        fi
    done
    if [ "$removed_count" -gt 0 ]; then
        log_step "Upgrade in place: removed ${removed_count} previous image(s)"
    fi

    # Distinct final status when the token mint was skipped: the stack
    # upgrade itself succeeded (exit 0 stands), but AI features stay
    # offline until a service token exists — make sure the caller's
    # "Upgrade complete." cannot read as unqualified success.
    if [ "$ai_setup_incomplete" = "1" ]; then
        log_warn "──────────────────────────────────────────────────────────────"
        log_warn "Upgrade finished, but AI SETUP IS INCOMPLETE."
        log_warn "The AI Gateway is running without a service token, so AI"
        log_warn "features (assistant, chat, watches) remain offline."
        log_warn "Finish setup by re-running this installer with FP_ADMIN_USER"
        log_warn "and FP_ADMIN_PASS set. (.env carries FP_AI_SETUP_INCOMPLETE=1"
        log_warn "until the token is minted.)"
        log_warn "──────────────────────────────────────────────────────────────"
    fi
    return 0
}
