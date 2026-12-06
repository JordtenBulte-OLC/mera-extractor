#!/usr/bin/env bash
#
# new-api-keys.sh — create the extractor's two bearer keys as Docker secret
# files (MERA-stage9.md Phase 2).
#
#   secrets/mera_api_key     service key → POST /extract, full GET /health
#   secrets/mera_admin_key   admin key   → /admin/*, full GET /health
#
# docker-compose.yml mounts both into the container and points
# MERA_API_KEY_FILE / MERA_ADMIN_KEY_FILE at them. secrets/ is git-ignored
# and docker-ignored.
#
# Usage:
#   scripts/new-api-keys.sh            # create whichever key file is missing
#   scripts/new-api-keys.sh --rotate   # replace both (MERA must get the new
#                                      # service key, admins the new admin key)
#
# Run from the repo root. Prints no key: read them from the files when you
# configure MERA.

set -euo pipefail

DIR="secrets"
ROTATE=0
case "${1:-}" in
    "") ;;
    --rotate) ROTATE=1 ;;
    *) printf 'usage: %s [--rotate]\n' "$0" >&2; exit 2 ;;
esac

[ -f docker-compose.yml ] || { echo "run from the repo root" >&2; exit 2; }
command -v openssl >/dev/null || { echo "openssl not found" >&2; exit 2; }

umask 077
mkdir -p "$DIR"
chmod 700 "$DIR"

for name in mera_api_key mera_admin_key; do
    f="$DIR/$name"
    if [ -s "$f" ] && [ "$ROTATE" -eq 0 ]; then
        printf 'kept     %s\n' "$f"
        continue
    fi
    # 48 random bytes → 64 base64 characters; the extractor needs ≥ 32.
    openssl rand -base64 48 | tr -d '\n' > "$f.new"
    mv "$f.new" "$f"
    printf 'created  %s\n' "$f"
done

# The container runs as uid 10001, and compose (without swarm) bind-mounts a
# file secret with its host owner and mode, so 0600 owned by you would be
# unreadable inside. 0644 inside a 0700 directory: other users on this host
# cannot reach the files, and the container can read its mounted copy.
chmod 644 "$DIR"/mera_api_key "$DIR"/mera_admin_key
