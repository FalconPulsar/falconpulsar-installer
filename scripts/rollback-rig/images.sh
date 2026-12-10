#!/bin/bash
# SPDX-License-Identifier: AGPL-3.0-only
# Runs INSIDE the rig's docker-in-docker container. Copies the two real image
# sets from Docker Hub, by immutable version tag, into a registry that lives in
# the rig, as localhost:5000/falconpulsar/<service>:set-a and :set-b.
#
# `fp update --apply` then does what it does on a customer's machine: it asks a
# registry whether :latest moved, pulls, and recreates. "A new release" is the
# rig pointing :latest at another set (see lib.sh, release_set).
set -euo pipefail

# Hub keeps only the current and the previous release of each image. Set A is
# the last release that kept the services' records in SQLite files, set B the
# first that keeps them in the database. The database image has no version
# tags; both sets carry :latest.
SET_A="core=0.1.4-alpha.160 ui=0.1.4-alpha.330 ai-gateway=0.1.4-alpha.189 ai-engine=0.1.4-alpha.193 copilot=0.1.83 mcp=0.1.2 postgres=latest"
SET_B="core=0.1.4-alpha.161 ui=0.1.4-alpha.331 ai-gateway=0.1.4-alpha.190 ai-engine=0.1.4-alpha.194 copilot=0.1.4-alpha.84 mcp=0.1.4-alpha.3 postgres=latest"

if ! docker inspect rig-registry >/dev/null 2>&1; then
    docker run -d --name rig-registry --restart=always \
        -p 127.0.0.1:5000:5000 -v /registry:/var/lib/registry registry:2.8.3 >/dev/null
fi
for _ in $(seq 1 30); do curl -fs http://localhost:5000/v2/ >/dev/null && break; sleep 1; done

copy() { # copy <set name> <service=version ...>
    local set_name="$1"; shift
    local pair service version src dst
    for pair in "$@"; do
        service="${pair%%=*}"; version="${pair#*=}"
        src="falconpulsar/${service}:${version}"
        dst="localhost:5000/falconpulsar/${service}:${set_name}"
        if curl -fs "http://localhost:5000/v2/falconpulsar/${service}/manifests/${set_name}" \
              -H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json, application/vnd.docker.distribution.manifest.list.v2+json' \
              >/dev/null 2>&1; then
            echo "have ${dst}"
            continue
        fi
        echo "=== ${src} -> ${dst}  ($(date +%T))"
        docker pull -q "$src"
        docker tag "$src" "$dst"
        docker push -q --platform "linux/$(uname -m | sed 's/aarch64/arm64/;s/x86_64/amd64/')" "$dst"
        # The rig's daemon must pull these for real later, so it keeps no copy.
        docker image rm "$src" "$dst" >/dev/null
        df -h /var/lib/docker | tail -1
    done
}

copy set-a $SET_A
copy set-b $SET_B
echo "IMAGES DONE $(date +%T)"
