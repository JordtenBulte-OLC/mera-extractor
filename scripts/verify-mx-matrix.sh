#!/usr/bin/env bash
#
# verify-mx-matrix.sh — assert the extractor actually has the versions
# mx-versions.txt declares.
#
# Correction, logged 2026-12-06 (stage 9 Phase 5): mx-versions.txt used to be
# the build input of the image's mx-fetch stage. It is now the SEED LIST: the
# extractor installs those versions onto its /opt/mx volume at startup when the
# volume is empty, one admin job at a time. So this script first waits for
# seeding to finish (polling GET /admin/jobs with the admin key), then checks
# that every seed version is installed. A version installed beyond the seed
# list (POST /admin/versions) is reported, no longer a failure.
#
# Starting its own container from the default image means seeding from nothing:
# several GB of downloads. Point it at the running service (MERA_HEALTH_URL)
# or at an offline image (MERA_IMAGE=mera-extractor:bundled, built with
# `docker build --target bundled`) instead.
#
# Why this exists: mx-versions.txt is a BUILD INPUT, not a description of the
# result. The two can drift, and when they do nothing notices until /extract
# returns unsupportedMendixVersion for a version the manifest promised. 
#
# The oracle is /health, not `ls /opt/mx`, deliberately. /health reports
# mx.ListVersions, which is the same code path Resolve and Highest use, so a
# pass here means the service will genuinely accept those versions. A bare
# directory listing would happily count a version directory whose modeler/mx
# never got extracted.
#
# Usage:
#   scripts/verify-mx-matrix.sh                     # start MERA_IMAGE, probe, stop
#   MERA_HEALTH_URL=http://localhost:8081/health \
#     scripts/verify-mx-matrix.sh                   # probe something already running
#
# Environment:
#   MERA_IMAGE           image to run          (default: mera-extractor:local)
#   MERA_VERSIONS_FILE   manifest path         (default: mx-versions.txt)
#   MERA_HEALTH_URL      skip starting a container and probe this URL instead
#   MERA_HEALTH_TIMEOUT  seconds to wait for readiness (default: 60)
#   MERA_API_KEY         service key for MERA_HEALTH_URL mode (default: the
#                        contents of secrets/mera_api_key, if present)
#   MERA_ADMIN_KEY       admin key, to wait for seeding (default: the contents
#                        of secrets/mera_admin_key, if present; without one the
#                        check runs at once, mid-seed or not)
#   MERA_SEED_TIMEOUT    seconds to wait for seeding (default: 3600)
#
# Since stage 9 Phase 2, /health without a key returns only {"status":…}, so
# this script must send a key to see mxVersions. When it starts its own
# container it makes a pair of throwaway keys for that run; the container
# would refuse to start without keys anyway.
#
# Exit codes: 0 match · 1 mismatch · 2 could not run the check at all.

set -euo pipefail

IMAGE="${MERA_IMAGE:-mera-extractor:local}"
VERSIONS_FILE="${MERA_VERSIONS_FILE:-mx-versions.txt}"
HEALTH_URL="${MERA_HEALTH_URL:-}"
HEALTH_TIMEOUT="${MERA_HEALTH_TIMEOUT:-60}"
API_KEY="${MERA_API_KEY:-}"
ADMIN_KEY="${MERA_ADMIN_KEY:-}"
SEED_TIMEOUT="${MERA_SEED_TIMEOUT:-3600}"

CONTAINER=""
cleanup() {
    if [ -n "$CONTAINER" ]; then
        docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
    fi
}
trap cleanup EXIT

die() { printf 'verify-mx-matrix: %s\n' "$*" >&2; exit 2; }

# --------------------------------------------------------------------------
# Declared: parse mx-versions.txt
# --------------------------------------------------------------------------

# The `|| [ -n "$line" ]` guard is the entire reason this script exists.
# `read` returns non-zero at EOF without a delimiter — it still fills the
# variable, but the loop condition is already false, so a final line with no
# trailing newline is silently dropped. That is the bug being guarded against;
# this script must not contain it.
read_declared() {
    [ -f "$VERSIONS_FILE" ] || die "no manifest at $VERSIONS_FILE (run from the repo root?)"
    local line
    while IFS= read -r line || [ -n "$line" ]; do
        line="${line%$'\r'}"                                   # CRLF from a Windows editor
        line="$(printf '%s' "$line" | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')"
        case "$line" in ''|\#*) continue ;; esac
        printf '%s\n' "$line"
    done < "$VERSIONS_FILE"
}

# --------------------------------------------------------------------------
# Actual: ask the running service
# --------------------------------------------------------------------------

start_container() {
    command -v docker >/dev/null 2>&1 || die "docker not found and MERA_HEALTH_URL not set"
    docker image inspect "$IMAGE" >/dev/null 2>&1 \
        || die "image $IMAGE not found — build it first (docker compose build)"

    # Throwaway keys for this run only. Passed with -e, so they show in
    # `docker inspect` while the container lives; it is bound to loopback
    # and removed on exit, and the keys are never used again.
    API_KEY="$(head -c 48 /dev/urandom | base64 | tr -d '\n')"
    ADMIN_KEY="$(head -c 48 /dev/urandom | base64 | tr -d '\n')"

    # Port 0 lets the kernel pick, so this never collides with a running
    # compose stack, Mendix Studio Pro's 8080/8090, or a parallel CI job.
    CONTAINER="$(docker run -d --rm -p 127.0.0.1:0:8080 \
        -e MERA_API_KEY="$API_KEY" -e MERA_ADMIN_KEY="$ADMIN_KEY" "$IMAGE")" \
        || die "could not start $IMAGE"

    local hostport
    hostport="$(docker port "$CONTAINER" 8080/tcp | head -n1)" \
        || die "container started but published no port"
    HEALTH_URL="http://${hostport}/health"
    printf 'probing %s (container %s)\n' "$HEALTH_URL" "${CONTAINER:0:12}"
}

fetch_health() {
    local waited=0 body
    while :; do
        # The key goes in through a here-string config (-K -), not argv, so
        # it does not show up in `ps` while curl runs.
        # Not -f: a 401 must be told apart from "not up yet". The status code
        # comes last, on its own line.
        local out code
        out="$(curl -sS --max-time 10 -w '\n%{http_code}' -K - "$HEALTH_URL" 2>/dev/null \
                <<<"header = \"Authorization: Bearer $API_KEY\"")" || out=""
        code="${out##*$'\n'}"
        body="${out%$'\n'*}"
        case "$code" in
            200) printf '%s' "$body"; return 0 ;;
            401|403) die "/health answered $code: the service key was rejected" ;;
        esac
        waited=$((waited + 1))
        [ "$waited" -lt "$HEALTH_TIMEOUT" ] || {
            if [ -n "$CONTAINER" ]; then
                printf -- '--- container logs ---\n' >&2
                docker logs "$CONTAINER" 2>&1 | tail -n 30 >&2
            fi
            die "no answer from $HEALTH_URL after ${HEALTH_TIMEOUT}s"
        }
        sleep 1
    done
}

# wait_for_seed polls GET /admin/jobs until no job is queued or running.
wait_for_seed() {
    local jobs_url="${HEALTH_URL%/health}/admin/jobs" waited=0 body
    while :; do
        body="$(curl -sS --max-time 10 -K - "$jobs_url" 2>/dev/null \
                <<<"header = \"Authorization: Bearer $ADMIN_KEY\"")" || body=""
        case "$body" in
            '['*) ;;
            *) die "GET /admin/jobs did not answer with a job list: ${body:0:200}" ;;
        esac
        case "$body" in
            *'"state":"queued"'*|*'"state":"running"'*) ;;
            *) return 0 ;;
        esac
        [ $((waited % 60)) -eq 0 ] && printf 'seeding: %s job(s) still queued or running (%ss)\n' \
            "$(printf '%s' "$body" | grep -o '"state":"\(queued\|running\)"' | wc -l)" "$waited"
        waited=$((waited + 5))
        [ "$waited" -lt "$SEED_TIMEOUT" ] || die "seeding still running after ${SEED_TIMEOUT}s"
        sleep 5
    done
}

# Tied to the known /health shape rather than requiring jq, which is not
# installed on every runner. If healthResponse ever changes, this is the line
# that breaks — loudly, because the comparison then finds nothing installed.
extract_versions() {
    sed -n 's/.*"mxVersions":\[\([^]]*\)\].*/\1/p' | tr -d '" ' | tr ',' '\n' | sed '/^$/d'
}

extract_field() {
    sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p"
}

# --------------------------------------------------------------------------

main() {
    if [ -z "$HEALTH_URL" ]; then
        start_container
    elif [ -z "$API_KEY" ] && [ -s secrets/mera_api_key ]; then
        API_KEY="$(cat secrets/mera_api_key)"
    fi
    [ -n "$API_KEY" ] || die "no service key: set MERA_API_KEY (keyless /health has no mxVersions)"
    if [ -z "$ADMIN_KEY" ] && [ -s secrets/mera_admin_key ]; then
        ADMIN_KEY="$(cat secrets/mera_admin_key)"
    fi

    local body declared installed status
    fetch_health >/dev/null
    if [ -n "$ADMIN_KEY" ]; then
        wait_for_seed
    else
        printf 'no admin key: not waiting for seeding to finish\n' >&2
    fi
    body="$(fetch_health)"

    status="$(printf '%s' "$body" | extract_field status)"
    case "$body" in
        *'"mxVersions"'*) ;;
        *) die "/health returned no mxVersions; is the key right? body: $body" ;;
    esac
    printf 'status: %s\n' "${status:-<unparsed>}"

    declared="$(read_declared | sort -u)"
    installed="$(printf '%s' "$body" | extract_versions | sort -u)"

    printf 'declared in %s: %s\n' "$VERSIONS_FILE" "$(printf '%s' "$declared" | tr '\n' ' ')"
    printf 'installed:           %s\n' "$(printf '%s' "$installed" | tr '\n' ' ')"

    if [ -z "$declared" ]; then
        die "manifest lists no versions — that is almost certainly a parse failure, not intent"
    fi

    local missing extra
    missing="$(comm -23 <(printf '%s\n' "$declared") <(printf '%s\n' "$installed"))"
    extra="$(comm -13 <(printf '%s\n' "$declared") <(printf '%s\n' "$installed"))"

    local failed=0
    if [ -n "$missing" ]; then
        failed=1
        printf '\nDECLARED BUT NOT INSTALLED:\n' >&2
        printf '%s\n' "$missing" | sed 's/^/  /' >&2
        printf '  → seeding did not install these. GET /admin/jobs shows each\n' >&2
        printf '    install job and its log tail. Seeding only runs when /opt/mx is\n' >&2
        printf '    empty: install a missing one with POST /admin/versions.\n' >&2
    fi
    if [ -n "$extra" ]; then
        printf '\ninstalled beyond the seed list (fine, e.g. via POST /admin/versions):\n'
        printf '%s\n' "$extra" | sed 's/^/  /'
    fi

    if [ "$failed" -ne 0 ]; then
        printf '\nverify-mx-matrix: FAIL — seed versions missing\n' >&2
        exit 1
    fi

    # Reported after the set comparison: a degraded status with the right
    # versions is a different (and lesser) problem than a version mismatch.
    if [ "$status" != "ok" ]; then
        printf '\nverify-mx-matrix: versions match, but /health reports %s\n' "$status" >&2
        printf '%s\n' "$body" >&2
        exit 1
    fi

    printf '\nverify-mx-matrix: OK — %s version(s) declared and installed\n' \
        "$(printf '%s\n' "$declared" | wc -l | tr -d ' ')"
}

main "$@"