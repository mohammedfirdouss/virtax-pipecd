#!/usr/bin/env bash
# Records what runs where on a virtax cluster, as evidence for the two-worker
# run. Every 0.5 s it reads the machine, point, disk, port and node lists, and
# when one of them changed it appends an entry to OUT: the UTC time the read
# started, `vx machine list` (its WORKER column is the machine's worker), and
# the lists that changed. `vx node exclude` and `include` show up as changes of
# the node list's PLACEMENT column. The five lists are read at the same time but
# not as one snapshot, so they can differ by a moment. It only reads from the
# cluster.
#
#   VIRTAX_API=10.33.1.2 scripts/two-workers/record.sh docs/evidence/vx-machine-lists-3.txt
#
# Stop it with Ctrl-C, or with kill when it runs in the background. Needs vx on
# PATH. The API key comes from VIRTAX_API_KEY, or from the file api-key in
# VIRTAX_STATE. It is passed to vx in the environment and never written.
set -euo pipefail
OUT=${1:?usage: record.sh OUT}
LISTS=(machine point disk port node)

if [ -z "${VIRTAX_API_KEY:-}" ] && [ -n "${VIRTAX_STATE:-}" ]; then
  VIRTAX_API_KEY=$(cat "$VIRTAX_STATE/api-key")
fi
[ -z "${VIRTAX_API_KEY:-}" ] || export VIRTAX_API_KEY

# A vx call that hangs must not stop the recording. macOS has no timeout.
LIMIT=()
if command -v timeout >/dev/null; then LIMIT=(timeout 5); fi

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

now() { local t; t=$(date -u '+%F %T.%N'); echo "${t:0:23} UTC"; }

# append TEXT: adds TEXT to OUT, with the API key blanked should vx print it.
append() {
  local text=$1
  [ -z "${VIRTAX_API_KEY:-}" ] || text=${text//"$VIRTAX_API_KEY"/[api key]}
  printf '%s\n' "$text" >>"$OUT"
}

# read_list KIND: puts the list, or why it could not be read, in TMP/KIND.
read_list() {
  local status=0
  ${LIMIT[@]+"${LIMIT[@]}"} vx "$1" list >"$TMP/$1.out" 2>"$TMP/$1.err" </dev/null || status=$?
  [ "$status" -eq 0 ] || printf 'FAILED (exit %s): %s\n' "$status" "$(cat "$TMP/$1.err")" >"$TMP/$1.out"
  mv "$TMP/$1.out" "$TMP/$1"
}

vx node list >/dev/null # stop here if vx is missing or cannot sign in

polls=0
finish() {
  wait
  append "--- $(now)  recording stopped after $polls polls"
  exit 0
}
trap finish INT TERM

append "--- $(now)  recording started: a poll every 0.5 s, an entry on every change. $(vx version)"
last=$SECONDS
while :; do
  sleep 0.5 &
  at=$(now)
  for kind in "${LISTS[@]}"; do read_list "$kind" & done
  wait

  # Without this line, a gap in the polling would look like nothing changed.
  if [ $((SECONDS - last)) -ge 3 ]; then append "--- $at  this poll ended $((SECONDS - last)) s after the one before"; fi
  last=$SECONDS

  entry='' changed=''
  for kind in "${LISTS[@]}"; do
    if ! cmp -s "$TMP/$kind" "$TMP/$kind.last"; then
      cp "$TMP/$kind" "$TMP/$kind.last"
      [ "$kind" = machine ] || entry+=$'\n'"\$ vx $kind list"$'\n'$(cat "$TMP/$kind")
      changed=1
    fi
  done
  if [ -n "$changed" ]; then
    append "--- $at"$'\n'"\$ vx machine list"$'\n'"$(cat "$TMP/machine")$entry"
  fi
  polls=$((polls + 1))
done
