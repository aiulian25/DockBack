#!/usr/bin/env bash
# Proves the "restore without DockBack" promise (F35) end to end: it pulls a real
# .dback archive + manifest out of a running DockBack instance's backups volume,
# then recovers it on the HOST with nothing but python3 + scripts/dockback-recover.py
# — no DockBack process, no Docker daemon involvement in the decrypt — and asserts
# the plaintext tar comes back intact.
#
# Designed to be called from scripts/e2e.sh once a backup has verified (it reuses
# that drill's compose project + DOCKBACK_ENCRYPTION_KEY), but it also runs stand-
# alone against any compose-managed instance:
#
#   DOCKBACK_ENCRYPTION_KEY=<64hex> ./scripts/test-recover.sh [target-name-filter]
#
# Which archive is recovered is never guessed. A caller that knows names it:
#   E2E_ARCHIVE_KEY  the archive's key in the destination, as the catalog records it
#                    (storage_key), relative to the backups folder
#   E2E_BACKUP_ID    the backup's id; the recovered manifest must carry it
# Without a key the filter has to match exactly one archive. Paths sort by name,
# not by age, so "the last one" of several was whichever target or folder came
# last in the alphabet.
#   E2E_BACKUPS_DIR  a folder that already holds a copy of the backups, used in
#                    place of copying them out of a running instance
set -euo pipefail

cd "$(dirname "$0")/.."

PROJECT="${E2E_PROJECT:-dockback-e2e}"
COMPOSE_FILE="${E2E_COMPOSE_FILE:-scripts/e2e.compose.yml}"
SERVICE="${E2E_APP_SERVICE:-backup-app}"
FILTER="${1:-}"
: "${DOCKBACK_ENCRYPTION_KEY:?set DOCKBACK_ENCRYPTION_KEY to the 64-hex master key}"

rstep() { printf '\n\033[1;35m-- recover: %s --\033[0m\n' "$*"; }
rfail() { printf '\n\033[1;31mRECOVER TEST FAILED: %s\033[0m\n' "$*" >&2; exit 1; }

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

ARCHIVE_KEY="${E2E_ARCHIVE_KEY:-}"
WANTED_ID="${E2E_BACKUP_ID:-}"
BACKUPS_FROM="${E2E_BACKUPS_DIR:-}"

if [ -n "$BACKUPS_FROM" ]; then
  rstep "Copy the backups from $BACKUPS_FROM"
  [ -d "$BACKUPS_FROM" ] || rfail "E2E_BACKUPS_DIR is not a folder: $BACKUPS_FROM"
  cp -a "$BACKUPS_FROM" "$WORK/backups"
else
  rstep "Locate the DockBack app container"
  CID="$(docker compose -p "$PROJECT" -f "$COMPOSE_FILE" ps -q "$SERVICE" 2>/dev/null || true)"
  [ -n "$CID" ] || rfail "could not find the '$SERVICE' container in project '$PROJECT'"

  rstep "Copy the backups out of the instance (docker cp — no shell needed in the image)"
  docker cp "$CID:/app/backups" "$WORK/backups" >/dev/null 2>&1 || rfail "docker cp of /app/backups failed"
fi

rstep "Choose the archive to recover"
if [ -n "$ARCHIVE_KEY" ]; then
  ARCHIVE="$WORK/backups/$ARCHIVE_KEY"
  [ -f "$ARCHIVE" ] || rfail "the backups hold no archive at the key that was named: $ARCHIVE_KEY"
else
  mapfile -t ARCHIVES < <(find "$WORK/backups" -name '*.dback' -type f | { [ -n "$FILTER" ] && grep -- "$FILTER" || cat; } | sort)
  [ "${#ARCHIVES[@]}" -gt 0 ] || rfail "no .dback archive found in the backups volume"
  if [ "${#ARCHIVES[@]}" -gt 1 ]; then
    printf '  %s\n' "${ARCHIVES[@]#$WORK/backups/}" >&2
    rfail "${#ARCHIVES[@]} archives match, and their paths do not say which is the one meant: name it with E2E_ARCHIVE_KEY"
  fi
  ARCHIVE="${ARCHIVES[0]}"
fi
echo "  archive: ${ARCHIVE#$WORK/}"

# Find its manifest sidecar (plain or sealed).
MANIFEST=""
for suf in .manifest.json .manifest.json.enc; do
  [ -f "${ARCHIVE}${suf}" ] && MANIFEST="${ARCHIVE}${suf}" && break
done
[ -n "$MANIFEST" ] || rfail "no manifest sidecar next to the archive"
echo "  manifest: ${MANIFEST#$WORK/}"

rstep "Recover on the host with python3 + dockback-recover.py (no DockBack, no Docker)"
OUT="$WORK/recovered.tar"
python3 scripts/dockback-recover.py \
  --key "$DOCKBACK_ENCRYPTION_KEY" \
  --in "$ARCHIVE" \
  --manifest "$MANIFEST" \
  --verify \
  --out "$OUT" || rfail "recovery script exited non-zero"

rstep "Assert the plaintext archive is intact"
[ -f "$OUT" ] || rfail "no output tar was produced"
LISTING="$(tar -tf "$OUT")"
echo "$LISTING" | sed 's/^/    /'
echo "$LISTING" | grep -q '^manifest.json$'  || rfail "recovered tar is missing manifest.json"
# A full backup carries volumes.tar; an incremental delta carries volumes-delta.tar (F61).
echo "$LISTING" | grep -Eq '^volumes(-delta)?\.tar$' || rfail "recovered tar is missing the volume payload"

# manifest_field <manifest JSON file> <field> — one field of a readable manifest.
manifest_field() { python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get(sys.argv[2], ""))' "$1" "$2"; }

rstep "Assert the recovered archive is the backup that was meant"
tar -xOf "$OUT" manifest.json > "$WORK/recovered-manifest.json" || rfail "could not read manifest.json out of the recovered tar"
RECOVERED_ID="$(manifest_field "$WORK/recovered-manifest.json" backup_id)"
[ -n "$RECOVERED_ID" ] || rfail "the recovered manifest names no backup"
if [ -n "$WANTED_ID" ] && [ "$RECOVERED_ID" != "$WANTED_ID" ]; then
  rfail "recovered backup $RECOVERED_ID, and the one meant is $WANTED_ID"
fi
echo "  backup id: $RECOVERED_ID"

# Incremental chain (F61): when the archive that was recovered is a delta, its
# whole chain is put together with --apply-chain. Whether it is one is read from
# the manifest that came out of the archive itself, which is readable whether
# the sidecar beside it is sealed or not: searching the sidecars for the word
# could not see into a sealed one, and took "not found" for "not a delta".
rstep "Incremental chain: put the chain of this archive together with --apply-chain (when it is a delta)"
IS_DELTA="$(manifest_field "$WORK/recovered-manifest.json" incremental)"
if [ "$IS_DELTA" != "True" ]; then
  echo "  (this backup is not an incremental delta — chain case skipped)"
else
  PARENT_ID="$(manifest_field "$WORK/recovered-manifest.json" parent)"
  echo "  delta archive: ${ARCHIVE#$WORK/}, on parent $PARENT_ID"
  CHAINOUT="$WORK/chain"
  # The folder that holds the chain: the tool reads the archives of one folder,
  # and a destination keeps a target's generations together in theirs.
  python3 scripts/dockback-recover.py \
    --key "$DOCKBACK_ENCRYPTION_KEY" \
    --in "$ARCHIVE" --manifest "$MANIFEST" \
    --apply-chain "$(dirname "$ARCHIVE")" --out "$CHAINOUT" || rfail "--apply-chain exited non-zero"
  [ -f "$CHAINOUT/APPLY_ORDER.txt" ] || rfail "--apply-chain produced no APPLY_ORDER.txt"
  ls "$CHAINOUT"/00_*.tar >/dev/null 2>&1 || rfail "--apply-chain produced no full-baseline tar (00_*.tar)"
  NTARS="$(find "$CHAINOUT" -maxdepth 1 -name '*.tar' -type f | wc -l)"
  [ "$NTARS" -ge 2 ] || rfail "expected a chain of >=2 tars, got $NTARS"
  # The tool names each tar by its place in the chain and the start of its id.
  NEWEST_TAR="$(find "$CHAINOUT" -maxdepth 1 -name '*.tar' -type f | sort | tail -n 1)"
  case "$(basename "$NEWEST_TAR")" in
    *"_${RECOVERED_ID:0:12}.tar") ;;
    *) rfail "the newest generation written is $(basename "$NEWEST_TAR"), and the delta meant is $RECOVERED_ID" ;;
  esac
  OLDEST_HOLDS="$(tar -tf "$CHAINOUT"/00_*.tar)"
  NEWEST_HOLDS="$(tar -tf "$NEWEST_TAR")"
  echo "$OLDEST_HOLDS" | grep -qx 'volumes.tar' || rfail "the chain's first generation is not a full baseline"
  echo "$NEWEST_HOLDS" | grep -qx 'volumes-delta.tar' || rfail "the chain's newest generation is not the delta"
  echo "  reconstructed $NTARS generation(s), ending in ${RECOVERED_ID:0:12}; APPLY_ORDER.txt written"
fi

# A wrong key must be rejected cleanly (no partial/garbage output).
rstep "Negative check: a wrong key must fail with no output"
WRONGKEY="$(printf '0%.0s' {1..64})"
if python3 scripts/dockback-recover.py --key "$WRONGKEY" --in "$ARCHIVE" --out "$WORK/wrong.tar" >/dev/null 2>&1; then
  rfail "a wrong key was accepted (must never happen)"
fi
[ -f "$WORK/wrong.tar" ] && rfail "a wrong key produced output (must never happen)"

printf '\n\033[1;32mRECOVER TEST PASSED: a .dback was decrypted + unpacked on the host without DockBack.\033[0m\n'
