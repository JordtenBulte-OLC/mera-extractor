#!/usr/bin/env bash
# Stand-in for scripts/fetch-mx.sh in the versions tests. Same interface:
#   fake-fetch-mx.sh add-trimmed-version <v>   writes $MX_BINARIES_DIR/<v>/
#   fake-fetch-mx.sh clean <v>                 removes $MX_FETCH_SCRATCH/mxbuild-<v>*
# FAKE_FETCH_MODE picks how add-trimmed-version behaves:
#   ok       a tree whose modeler/mx prints a command list and exits 1 (as real mx does)
#   fail     exits 1 after some output
#   nomx     exits 0 without producing modeler/mx
#   crash    modeler/mx prints the ICU crash
#   hang     a child sleeps far past any timeout
set -euo pipefail
verb="$1" v="$2"
case "$verb" in
  clean) rm -rf "$MX_FETCH_SCRATCH"/mxbuild-"$v"*; echo "removed scratch data for $v"; exit 0 ;;
  add-trimmed-version) ;;
  *) echo "unknown verb $verb" >&2; exit 2 ;;
esac
echo "== downloading mxbuild-$v.tar.gz"
printf '#=#=#\r##O#-#\r####                 12.5%%\r########             40.0%%\r######################################## 100.0%%\n' >&2
touch "$MX_FETCH_SCRATCH/mxbuild-$v.tar.gz"
mx="$MX_BINARIES_DIR/$v/modeler/mx"
case "${FAKE_FETCH_MODE:-ok}" in
  ok|crash)
    mkdir -p "$(dirname "$mx")"
    head -c 4096 /dev/zero > "$MX_BINARIES_DIR/$v/modeler/mxbuild.dll"
    if [ "${FAKE_FETCH_MODE:-ok}" = ok ]; then
      printf '#!/bin/sh\necho "List of available commands: "\necho\necho "  check    Check the app"\necho "  diff     Compare two models"\nexit 1\n' > "$mx"
    else
      printf '#!/bin/sh\necho "Process terminated. Couldn'"'"'t find a valid ICU package installed on the system."\nexit 134\n' > "$mx"
    fi
    chmod +x "$mx"
    echo "== finalized" ;;
  fail) echo "curl: (22) The requested URL returned error: 404" >&2; exit 1 ;;
  nomx) mkdir -p "$MX_BINARIES_DIR/$v/runtime"; echo "== finalized (but no mx)" ;;
  hang) echo "== extracting"; sleep 600 & echo $! > "$MX_FETCH_SCRATCH/hang.pid"; wait ;;
esac
