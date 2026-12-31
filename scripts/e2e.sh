#!/usr/bin/env bash
# End-to-end disaster-recovery drill (PLAN §6.11/§9.4): stand up an isolated
# DockBack stack, back up a throwaway container that holds a known sentinel
# file, TAMPER the volume, restore the backup, and assert the original data
# comes back — proving backup -> always-on verify -> restore actually works.
#
# Self-contained and safe to run anywhere with Docker: it uses its own compose
# project, a localhost-only port, and throwaway volumes/containers, all removed
# on exit. It only ever backs up the one throwaway container it creates.
#
# Forty-five cases, selected with E2E_CASE:
#
#   sentinel (default) — the drill above: volume data lost and brought back.
#   deleted-binds      — the recovery of 2026-10-04: a RUNNING container whose
#                        folder and secret-file binds are read-only has its whole
#                        host folder deleted, then is restored IN PLACE. Both must
#                        come back — the secret as a real file, mode 600, not the
#                        empty directory Docker invents for a missing file bind.
#   moved-bind         — a secret-file bind moved by a redeploy after the backup,
#                        then an in-place restore: the file must land where the
#                        container mounts it now, and its old path must stay
#                        unwritten.
#   stack-folder       — the rest of that night: a Compose project's folder is
#                        deleted while it runs, then the stack is restored with
#                        "rebuild stack folder" on. Your own compose file and .env
#                        must come back as the files Compose runs, the .env with
#                        no duplicated key, and `docker compose up -d` from the
#                        restored folder must find nothing to change.
#   files-only         — the restore that night needed: a running stack's folder
#                        is deleted, and a files-only stack restore puts back the
#                        compose file, .env, project files and the secret-file
#                        bind without stopping or restarting anything, and names
#                        the data folder only a full restore can bring back.
#   stack-selection    — a restore that names one of a stack's two services and a
#                        copy to read from. The named service gets its data back
#                        from that copy alone; the other is not stopped, restarted
#                        or written to. With that copy corrupted the restore still
#                        works and warns that it fell back. A name the stack does
#                        not have changes nothing.
#   clone-ownership    — a copy asked to use a name another container holds is
#                        refused and that container is unchanged; a free name
#                        works; a standby rehearsal beside a container called
#                        <target>-standby passes, leaves that container alone and
#                        removes only its own clone.
#   clone-sandbox      — a copy of a container holding a device, an extra capability
#                        and the host's PID namespace gets none of them and no
#                        network, the log names what it lost, and a PostgreSQL copy
#                        still gets its data back with no network.
#   revert-rollback    — a revert to an older image whose backup cannot pass the
#                        health gate. The rollback must bring back the image, the
#                        configuration and the data the container had before.
#   shutdown-holds     — DockBack is stopped while it holds a container paused. On
#                        SIGTERM it lets the container go before exiting; after
#                        SIGKILL the restarted instance does. A container somebody
#                        else paused is left paused throughout.
#   hook-cleanup       — a pre-hook that changes state and then fails still gets its
#                        post-hook; a good run ends its window before compressing;
#                        DockBack killed inside a window runs the post-hook on return.
#   hold-required      — the socket proxy refuses to stop containers. A backup that
#                        asked for a stop fails rather than copy live and call it
#                        consistent, and a stack is not reported as one point in
#                        time. Pause and live modes still work, and say which they were.
#   incremental-fidelity — a full then a delta, across a chmod, a chown, a same-size
#                        write under a preserved mtime, a changed link, an empty
#                        directory and both type changes, restored and compared.
#   offsite-envelope   — an offsite copy loses the manifest beside its archive. A
#                        scrub finds it, Send offsite repairs it without sending
#                        the archive again, and the offline tool then opens it from
#                        the destination's files alone, which it could not before.
#   offsite-window     — a copy deferred by a closed upload window stays deferred
#                        across a restart, then goes by itself once the window
#                        opens, with no new backup and no one asking, and only once.
#   restore-outcome    — a post-restore hook logs an error and the restore still
#                        succeeds, and the record says so; a repeat restore keeps its
#                        own record; a restore cut off by SIGKILL reads as interrupted.
#   clone-redaction    — a copy of a Plex-profile image, which is a tagged alpine and
#                        holds invented values, comes up with its account token gone
#                        before its first start, and the original keeps its own.
#   stack-parity       — a service's saved choices reach its app-consistent stack
#                        snapshot: its image is bundled, its file index written, the
#                        paths its profile never keeps left out, and what a group
#                        cannot honour (export, incremental) recorded rather than dropped.
#   delete-incomplete  — a backup is deleted while its offsite copy cannot be
#                        removed. The local copy goes, the backup stays listed as
#                        being deleted and names the copy that is left, it can no
#                        longer be restored, and deleting it again once the
#                        destination allows it removes the copy and the record.
#   password-gates     — a signed-in session, with the password never sent again,
#                        tries everything that would run a command in a container
#                        or take ransomware protection off. Each is refused, nothing
#                        runs, and the same hook saves once the password comes with it.
#   pg-hash            — #18's content baseline: a PostgreSQL database with a
#                        timestamptz column is backed up, restored into another
#                        container, and the restored cluster is then put in a
#                        DIFFERENT TimeZone before being hashed again. R4 §31
#                        made seven false table mismatches out of eight that way;
#                        the hashes must come back identical.
#
# The cases below are the failure matrix. They run on any daemon, like the rest, and
# scripts/failure-matrix.sh runs them on daemons that exist only for the run. Their
# volumes carry an ownership marker, a file naming the run, the case and what the
# volume is for, so a case can tell what a restore brought back from what it had no
# business touching.
#
#   shared-writers     — two containers write to one folder and one is backed up.
#                        The mounts and the restore's readiness name the other; the
#                        daemon's events show it was never stopped, paused or killed
#                        by the backup or by the restore in place.
#   restore-crash      — DockBack is killed while a restore holds the container
#                        stopped. The record reads interrupted, the container is
#                        left stopped, an alert and the unfinished cleanup name the
#                        safety snapshot, and restoring it puts the data back.
#   drill-killed       — DockBack is killed while a restore drill's throwaway
#                        container runs. The container and its copy of the data
#                        run on while DockBack is down, and are removed when it
#                        starts again. A node that is down at that start is swept
#                        once it answers. A backup removes one it finds left, and
#                        leaves alone the container of a drill that is under way,
#                        which passes. A node that drops out during a drill is
#                        left with the drill's container, and is swept when it
#                        answers again.
#   rollback-interrupted — a revert fails its health gate and DockBack is killed
#                        while the rollback writes the safety snapshot back. The
#                        same is said and left, and restoring the snapshot by hand
#                        finishes the rollback.
#   create-refused     — the daemon refuses to create the replacement container,
#                        then to connect it to its second network. Each restore
#                        fails with the original container, its networks and its
#                        data as they were, and works once nothing is refused.
#   special-entries    — links that point outside, a hard link, a FIFO, a device and
#                        special modes come back as they were. A directory and a
#                        file turned into links into a neighbouring volume, which
#                        the container may only read, are put back without a byte
#                        written through them.
#   disk-full          — the backup store is smaller than the backup. One far too
#                        large is refused before the container is stopped; one that
#                        passes the estimate and then fills the store fails and says
#                        why. The container is released, nothing is kept, and a
#                        backup that fits works afterwards.
#   cancellation       — a backup cancelled while it holds the container stopped
#                        releases it and keeps nothing. A cancelled restore says
#                        where it stopped and names the snapshot that undoes it.
#   two-hosts          — needs a second daemon (E2E_SECOND_HOST, set by
#                        scripts/failure-matrix.sh), which DockBack reaches over
#                        SSH. A container of each host is recovered on the other,
#                        and the second host recovers its own after losing
#                        container and volume.
#   mutual-tls-host    — the same second daemon, reached over mutual TLS: one of
#                        its containers is backed up and restored over that
#                        connection.
#   object-lock        — a fixture S3 server with one locked and one versioned
#                        bucket. A locked copy cannot be deleted by the bucket's
#                        own client or by DockBack, which says so; a copy is read by
#                        its recorded version behind a newer object and a delete
#                        marker, and a delete removes that version and no other.
#
# The cases below are the data-proof matrix, which scripts/failure-matrix.sh runs the
# same way when it is given "data-proof". Each checks many things and writes every one
# down as a cell, so that one that does not hold does not hide the rest.
#
#   fixtures-<release> — a release's own stack makes a full backup with its image
#                        inside, a full and its delta, a database, a backup with a
#                        mount left out and one sealed to an offline key, and sends
#                        each to one destination. Its catalog and its store are then
#                        deleted. The build under test adopts that destination and
#                        has to check, open offline and restore every one from it
#                        alone. A release is a tag of this repository, or "current"
#                        for the build under test, which is the control.
#   adopted-versions   — a versioned fixture bucket after the catalog is gone: whether
#                        a copy is adopted with the version the bucket holds it
#                        under, and whether one is found behind a delete marker.
#   restore-targets    — what each kind of restore does with a file its backup holds,
#                        a file it does not hold, a mount left out of the backup and
#                        a mount another container writes to.
#
# The cases below are the operations matrix, which scripts/failure-matrix.sh runs the
# same way when it is given "operations". In each, the tabs of one signed-in browser
# walk a journey of scripts/journeys against the stack, and the row compares what the
# tabs showed with what the server recorded, cell by cell.
#
#   journey-backup     — one tab asks for a container's backups and the other only
#                        watches: a run that works, an answer that never arrives and
#                        the same request made again, a run that fails and a run
#                        that is cancelled.
#   journey-restore    — a tab starts a restore and is cut off from the server, once
#                        while the restore finishes and once while it is cancelled,
#                        and is then let back.
#   journey-schedules  — two tabs on Settings → Schedules, in a browser whose zone is
#                        not the server's: a save whose answer never arrives and is
#                        made again, one schedule edited in both tabs, and a "Backup
#                        Now" whose answer never arrives and is asked for again.
#   journey-node       — the node's daemon stops answering and answers again, while
#                        one tab is left open on the Dashboard, one on the Servers
#                        page, and a third goes on working.
#
# The cases below are the security matrix, which scripts/failure-matrix.sh runs the
# same way when it is given "security". All but one run DockBack from the compose
# file the repository ships, under the limits and on the networks that file names.
#
#   shipped-limits     — the image the Dockerfile builds and the limits the shipped
#                        compose file gives it, as the daemon and the kernel report
#                        them, and every system call DockBack makes from its first
#                        instruction through a backup and a restore, held against
#                        the seccomp profile it runs under.
#   shipped-topology   — where the shipped stack answers and where it does not, who
#                        reaches its socket proxy and what the proxy lets through,
#                        and every route of the running image asked for without
#                        signing in and without the session's token.
#   proxy-trust        — callers with addresses of their own and two reverse
#                        proxies: the address DockBack records, the cookies it
#                        sets, what a token pinned to an address answers and whom a
#                        lockout stops, as shipped, with trust on and no proxy
#                        listed, and with both proxies listed.
#   helper-authority   — every container DockBack starts while it backs up,
#                        restores, copies and drills a container that has a
#                        bystander beside it, and while it backs up and restores
#                        one that mounts the Docker socket and folders that hold
#                        it: its network, its capabilities, and what it is given
#                        to read and to write.
#   archive-names      — a delta's delete list is changed at the destination to
#                        name what is outside the folder being restored: what the
#                        offline recovery tool makes of it, and what DockBack does.
#   journey-passkeys   — a browser adds a passkey and signs in with it, and then
#                        tries it with its user not verified, at another port, at
#                        the server's bare address and once it has been removed.
#
#   ./scripts/e2e.sh
#   ./scripts/failure-matrix.sh
#   ./scripts/failure-matrix.sh data-proof
#   ./scripts/failure-matrix.sh operations
#   ./scripts/failure-matrix.sh security
#   E2E_CASE=fixtures-v2.32.0 ./scripts/e2e.sh
#   E2E_CASE=pg-hash ./scripts/e2e.sh
#   E2E_CASE=offsite-envelope ./scripts/e2e.sh
#   E2E_CASE=delete-incomplete ./scripts/e2e.sh
#   E2E_CASE=password-gates ./scripts/e2e.sh
#   E2E_CASE=offsite-window ./scripts/e2e.sh
#   E2E_CASE=restore-outcome ./scripts/e2e.sh
#   E2E_CASE=clone-redaction ./scripts/e2e.sh
#   E2E_CASE=stack-parity ./scripts/e2e.sh
#   E2E_CASE=deleted-binds ./scripts/e2e.sh
#   E2E_CASE=stack-folder ./scripts/e2e.sh
#   E2E_CASE=files-only ./scripts/e2e.sh
#   E2E_CASE=stack-selection ./scripts/e2e.sh
#   E2E_CASE=clone-ownership ./scripts/e2e.sh
#   E2E_CASE=clone-sandbox ./scripts/e2e.sh
#   E2E_CASE=revert-rollback ./scripts/e2e.sh
#   E2E_CASE=shutdown-holds ./scripts/e2e.sh
#   E2E_CASE=hook-cleanup ./scripts/e2e.sh
#   E2E_CASE=hold-required ./scripts/e2e.sh
#   E2E_CASE=incremental-fidelity ./scripts/e2e.sh
set -euo pipefail

cd "$(dirname "$0")/.."

E2E_CASE="${E2E_CASE:-sentinel}"
PORT="${E2E_PORT:-28999}"
PROJECT="dockback-e2e"
COMPOSE=(docker compose -p "$PROJECT" -f scripts/e2e.compose.yml)
SUFFIX="$(date +%s)-$$"
TARGET="dback-e2e-target-$SUFFIX"
VOL="dback-e2e-vol-$SUFFIX"
SENTINEL="ORIGINAL-$SUFFIX"
BASE="http://127.0.0.1:$PORT"
JAR="$(mktemp)"
export DOCKBACK_ENCRYPTION_KEY="$(openssl rand -hex 32)"
export DOCKBACK_ADMIN_USER="admin"
export DOCKBACK_ADMIN_PASSWORD="e2e-$(openssl rand -hex 8)"
export E2E_PORT="$PORT"

# What a failure is called. A cell of the data-proof matrix calls its own something
# else, because the row it is in goes on.
FAILURE_SAYS="E2E FAILED"
step() { printf '\n\033[1;36m== %s ==\033[0m\n' "$*"; }
fail() { printf '\n\033[1;31m%s: %s\033[0m\n' "$FAILURE_SAYS" "$*" >&2; exit 1; }

# Containers, Compose projects and networks a case creates register here so
# cleanup sweeps them all.
EXTRA_CONTAINERS=()
EXTRA_PROJECTS=()
EXTRA_NETWORKS=()
EXTRA_VOLUMES=()
# A function a case wants run during cleanup, for what it made outside this daemon.
CASE_CLEANUP=""

# #36: the image set as it stands BEFORE the run, so the teardown can prove
# DockBack put back whatever it borrowed.
#
# The fixtures' own images are pulled first and deliberately: this asserts what
# DOCKBACK left behind, not what the test itself asked the daemon to fetch.
# Compared by ID, never with `docker image ls --filter dangling=true` — removing
# an image by tag leaves it untagged but still carrying its repo digest, so it is
# not dangling and that filter reports a clean teardown over a multi-gigabyte
# orphan.
IMG_BEFORE="$(mktemp)"
# What the cases themselves run. Fetched before the baseline, so only what
# DockBack pulls can count as left behind. A case adds its own before the start.
FIXTURE_IMAGES=(alpine:latest alpine:3.20 postgres:16-alpine)
# postgres18-layout's own: the image whose data lives inside the mount it declares.
POSTGRES_18_IMAGE="postgres:18"
POSTGRES_18_MOUNT="/var/lib/postgresql"
snapshot_images() {
  for ref in "${FIXTURE_IMAGES[@]}"; do
    docker image inspect "$ref" >/dev/null 2>&1 || docker pull -q "$ref" >/dev/null 2>&1 || true
  done
  docker image ls -q --no-trunc | sort -u > "$IMG_BEFORE"
  echo "  image baseline: $(wc -l < "$IMG_BEFORE") images"
}

assert_no_leaked_images() {
  local after leaked
  after="$(mktemp)"
  docker image ls -q --no-trunc | sort -u > "$after"
  leaked="$(comm -13 "$IMG_BEFORE" "$after")"
  rm -f "$after"
  if [ -n "$leaked" ]; then
    printf '\033[1;31m  images left behind by the run:\033[0m\n%s\n' "$leaked" >&2
    printf '  (each is still present by ID; `docker image prune` will NOT reclaim one that kept a repo digest)\n' >&2
    return 1
  fi
  echo "  no images left behind — every image the run pulled was given back"
}

# E2E_LOG_DIR: where the stack's own logs go before it is torn down, for a run whose
# containers do not outlive it (scripts/failure-matrix.sh).
save_stack_logs() {
  [ -n "${E2E_LOG_DIR:-}" ] || return 0
  mkdir -p "$E2E_LOG_DIR"
  "${COMPOSE[@]}" logs --no-color --timestamps > "$E2E_LOG_DIR/stack.log" 2>&1 || true
}

cleanup() {
  step "Cleanup"
  docker rm -f "$TARGET" >/dev/null 2>&1 || true
  for c in ${EXTRA_CONTAINERS+"${EXTRA_CONTAINERS[@]}"}; do docker rm -f "$c" >/dev/null 2>&1 || true; done
  for p in ${EXTRA_PROJECTS+"${EXTRA_PROJECTS[@]}"}; do
    docker ps -aq --filter "label=com.docker.compose.project=$p" | xargs -r docker rm -f >/dev/null 2>&1 || true
    docker volume ls -q --filter "label=com.docker.compose.project=$p" | xargs -r docker volume rm >/dev/null 2>&1 || true
    docker network ls -q --filter "label=com.docker.compose.project=$p" | xargs -r docker network rm >/dev/null 2>&1 || true
  done
  for n in ${EXTRA_NETWORKS+"${EXTRA_NETWORKS[@]}"}; do docker network rm "$n" >/dev/null 2>&1 || true; done
  docker volume rm "$VOL" >/dev/null 2>&1 || true
  if [ -n "${HOSTDIR:-}" ]; then
    docker run --rm -v "$(dirname "$HOSTDIR")":/p alpine rm -rf "/p/$(basename "$HOSTDIR")" >/dev/null 2>&1 || true
  fi
  save_stack_logs
  "${COMPOSE[@]}" down -v --remove-orphans >/dev/null 2>&1 || true
  # Again, now that the app is gone: a helper it had started against the target
  # can still hold the volume at the first attempt, which then fails in silence.
  docker volume rm "$VOL" >/dev/null 2>&1 || true
  for v in ${EXTRA_VOLUMES+"${EXTRA_VOLUMES[@]}"}; do docker volume rm "$v" >/dev/null 2>&1 || true; done
  [ -z "$CASE_CLEANUP" ] || "$CASE_CLEANUP" >/dev/null 2>&1 || true
  # #36: last, after every container this run made is gone — an image is not
  # removable while something built on it still exists.
  assert_no_leaked_images || fail "the run left images on the host"
  rm -f "$JAR" "$IMG_BEFORE" "${RESTORE_REPLY:-}"
  [ -z "${PROXY_OVERRIDE_DIR:-}" ] || rm -rf "$PROXY_OVERRIDE_DIR"
  [ -z "${STORE_OVERRIDE_DIR:-}" ] || rm -rf "$STORE_OVERRIDE_DIR"
  [ -z "${ZONE_OVERRIDE_DIR:-}" ] || rm -rf "$ZONE_OVERRIDE_DIR"
  [ -z "${SHOWN:-}" ] || rm -rf "$SHOWN"
}
trap cleanup EXIT

# jget <json-path-python> — read stdin JSON and print an expression of `d`.
jget() { python3 -c "import sys,json;d=json.load(sys.stdin);print($1)"; }

# ── shared by the failure cases ──────────────────────────────────────────────

# Ownership markers. A synthetic volume says which run and case made it and what it
# is there for, in a file that travels with a backup of it. A restore that put the
# wrong data somewhere, or wrote where it had no business, shows as a marker that is
# missing or is somebody else's.
OWNER_MARKER=".dback-e2e-owner"
OWNER_LABEL="dback.e2e.owner"
ROLE_TARGET="target"
ROLE_BYSTANDER="bystander"

owner_marker() { printf 'run=%s case=%s holder=%s role=%s' "$SUFFIX" "$E2E_CASE" "$1" "$2"; }

# owned_volume <volume> <role> — a named volume that carries its marker.
owned_volume() {
  docker volume create --label "$OWNER_LABEL=$E2E_CASE.$2" "$1" >/dev/null
  docker run --rm -v "$1":/owned alpine sh -c "printf '%s\n' '$(owner_marker "$1" "$2")' > /owned/$OWNER_MARKER"
}

# marker_in <volume or host folder> — the marker it carries now, or nothing.
marker_in() { docker run --rm -v "$1":/owned:ro alpine cat "/owned/$OWNER_MARKER" 2>/dev/null || true; }

# has_own_marker <volume or host folder> <role> — it still carries the marker it was made with.
has_own_marker() { [ "$(marker_in "$1")" = "$(owner_marker "$1" "$2")" ]; }

# file_in <volume or host folder> <file> — a file's content, read without the container.
file_in() { docker run --rm -v "$1":/owned:ro alpine cat "/owned/$2" 2>/dev/null | tr -d '[:space:]'; }

# A fixture's data is written once its container runs, and never by the command
# the container starts with. A restore starts the container again, and a file
# its command wrote back would then pass for one the restore brought back.

# holds_exactly <volume or host folder> <file> <line> — whether the file is that one line, byte for byte.
holds_exactly() {
  local held wanted
  held="$(docker run --rm -v "$1":/owned:ro alpine sha256sum "/owned/$2" 2>/dev/null | cut -d' ' -f1)"
  wanted="$(printf '%s\n' "$3" | sha256sum | cut -d' ' -f1)"
  [ "$held" = "$wanted" ]
}

# restarted_and_unchanged <container> <volume or host folder> <file> <line> — the
# control for a restore that follows: the container is started again without
# one, and the file has to stay as it was changed.
FIXTURE_STOP_SECONDS=1
restarted_and_unchanged() {
  docker restart -t "$FIXTURE_STOP_SECONDS" "$1" >/dev/null
  holds_exactly "$2" "$3" "$4" \
    || fail "the test is void: starting $1 again changed $3, so a restore could not be told from a restart"
}

# fingerprint_of <volume or host folder> — one hash over every entry's name, type,
# mode, owner, link target and bytes.
fingerprint_of() {
  docker run --rm -v "$1":/owned:ro alpine sh -c '
    cd /owned && find . -mindepth 1 | sort | while read -r entry; do
      stat -c "%n|%F|%a|%u|%g" "$entry"
      if [ -L "$entry" ]; then readlink "$entry"; elif [ -f "$entry" ]; then sha256sum < "$entry"; fi
    done | sha256sum | cut -d" " -f1'
}

is_running() { [ "$(docker inspect -f '{{.State.Running}}' "$1" 2>/dev/null)" = "true" ]; }

# await_running <container> <seconds> — true once the container runs.
await_running() {
  local attempt
  for attempt in $(seq 1 "$2"); do
    is_running "$1" && return 0
    sleep 1
  done
  return 1
}

# await_stopped <container> <tenths of a second> — true once the container no longer runs.
await_stopped() {
  local attempt
  for attempt in $(seq 1 "$2"); do
    is_running "$1" || return 0
    sleep 0.1
  done
  return 1
}

# disturbances <container> <since> — every time the daemon stopped, paused, killed
# or restarted a container since then, as the daemon's own events have it.
disturbances() {
  docker events --since "$2" --until "$(date +%s)" --filter "container=$1" \
    --filter event=pause --filter event=stop --filter event=kill --filter event=die --filter event=restart \
    --format '{{.Action}}' | tr '\n' ' '
}

# start_backup <node> <container-id> [more JSON members] — ask for a backup; print its id.
start_backup() {
  curl -fsS "${auth[@]}" -X POST "$BASE/api/backups" \
    -d "{\"node_id\":\"$1\",\"container_id\":\"$2\",\"compression\":\"balanced\",\"destinations\":[]${3:+,$3}}" \
    | jget 'd["backup_id"]'
}

# catalog_field <backup-id> <python expression over d> — one field of a backup's catalog row.
catalog_field() { curl -fsS -b "$JAR" "$BASE/api/backups/$1" | jget "$2"; }

# await_backup <backup-id> — wait for a backup to end, however it ends; print "<status>/<verified>".
BACKUP_WAIT_ATTEMPTS=200
await_backup() {
  local state="" attempt
  for attempt in $(seq 1 "$BACKUP_WAIT_ATTEMPTS"); do
    state="$(catalog_field "$1" 'd["status"]+"/"+d.get("verified","")' 2>/dev/null || true)"
    case "$state" in failed/*|canceled/*|success/verified|success/failed) printf '%s' "$state"; return 0 ;; esac
    sleep 2
  done
  fail "backup $1 never ended (last seen: $state)"
}

# verified_backup <node> <container-id> [more JSON members] — a backup that has to verify; print its id.
verified_backup() {
  local id state
  id="$(start_backup "$@")"
  state="$(await_backup "$id")"
  [ "$state" = "success/verified" ] || fail "a backup that should have verified ended as $state: $(catalog_field "$id" 'd.get("error","")')"
  printf '%s' "$id"
}

# request_restore <backup-id> <execution> <JSON members> — ask for a restore; print the HTTP status.
RESTORE_REPLY="$(mktemp)"
request_restore() {
  curl -sS -o "$RESTORE_REPLY" -w '%{http_code}' "${auth[@]}" -X POST "$BASE/api/backups/$1/restore" \
    -d "{\"execution_id\":\"$2\",$3,\"confirm\":true}"
}

# begin_restore <backup-id> <JSON members> — a restore that has to be accepted; print its execution id.
begin_restore() {
  local execution code
  execution="$(openssl rand -hex 16)"
  code="$(request_restore "$1" "$execution" "$2")"
  case "$code" in 2*) ;; *) fail "the restore was refused ($code): $(cat "$RESTORE_REPLY")" ;; esac
  printf '%s' "$execution"
}

# restore_field <backup-id> <execution> <field> — what the restore's record says.
restore_field() { curl -fsS -b "$JAR" "$BASE/api/restores/$1/status?execution=$2" | jget 'd.get("'"$3"'","")'; }

# await_restore <backup-id> <execution> — wait for the record to say how the restore ended; print it.
RESTORE_WAIT_ATTEMPTS=240
await_restore() {
  local outcome="" attempt
  for attempt in $(seq 1 "$RESTORE_WAIT_ATTEMPTS"); do
    outcome="$(restore_field "$1" "$2" outcome 2>/dev/null || true)"
    case "$outcome" in ""|running) sleep 2 ;; *) printf '%s' "$outcome"; return 0 ;; esac
  done
  fail "the restore of $1 never reached an outcome"
}

# finished_restore <backup-id> <JSON members> — a restore that has to end well.
FAILED_RUN_LOG_LINES=20
finished_restore() {
  local execution outcome
  execution="$(begin_restore "$1" "$2")"
  outcome="$(await_restore "$1" "$execution")"
  [ "$outcome" = ok ] && return 0
  run_log "$1" | tail -n "$FAILED_RUN_LOG_LINES" | cut -c1-400 >&2
  fail "a restore that should have worked ended as $outcome: $(restore_field "$1" "$execution" message)"
}

# run_log <backup-id> — a run's log, one "LEVEL message" line per entry.
run_log() {
  curl -fsS -b "$JAR" "$BASE/api/backups/$1/log" 2>/dev/null \
    | jget '"\n".join(l["level"]+" "+l["msg"] for l in (d.get("lines") or []))' 2>/dev/null || true
}

# await_log <backup-id> <text> <fifths of a second> — true once the run's log holds the text.
await_log() {
  local attempt
  for attempt in $(seq 1 "$3"); do
    case "$(run_log "$1")" in *"$2"*) return 0 ;; esac
    sleep 0.2
  done
  return 1
}

# safety_snapshot_of <backup-id> — the id of the safety snapshot a restore of this
# backup said it took, which its log gives in short.
SNAPSHOT_SHORT_LENGTH=8
safety_snapshot_of() {
  local short_id
  short_id="$(run_log "$1" | sed -n 's/.*Safety snapshot created (\([^)]*\)).*/\1/p' | tail -n 1)"
  [ -n "$short_id" ] || return 1
  curl -fsS -b "$JAR" "$BASE/api/backups?node_id=local&page_size=50" \
    | jget '[b["id"] for b in d["items"] if b["id"].startswith("'"$short_id"'")][0]'
}

# owed_cleanup <container name> <field> — what DockBack says it still owes a
# container: the row of its hold journal that no running operation owns.
owed_cleanup() {
  curl -fsS -b "$JAR" "$BASE/api/unfinished-cleanup" \
    | jget '([r for r in (d.get("cleanup") or []) if r["name"]=="'"$1"'"] or [{}])[0].get("'"$2"'","")'
}

# await_owed_cleanup <container name> <seconds> — the row's outcome, once DockBack has written it.
await_owed_cleanup() {
  local outcome="" attempt
  for attempt in $(seq 1 "$2"); do
    outcome="$(owed_cleanup "$1" outcome 2>/dev/null || true)"
    [ -z "$outcome" ] || break
    sleep 1
  done
  printf '%s' "$outcome"
}

alert_titles() { curl -fsS -b "$JAR" "$BASE/api/alerts" | jget '"\n".join(a["title"] for a in (d.get("alerts") or []))'; }

# stored_files <app container id> — every file in DockBack's backup store but its
# backups of its own settings, which it makes on a timer whatever a case does.
OWN_CONFIG_BACKUPS="/app/backups/_app"
stored_files() {
  docker run --rm --volumes-from "$1" alpine sh -c "find /app/backups -path '$OWN_CONFIG_BACKUPS' -prune -o -type f -print | sort"
}

# restart_after_kill <app container> — DockBack dies where it stands, and is started again.
restart_after_kill() {
  docker kill -s KILL "$1" >/dev/null
  docker start "$1" >/dev/null
  log_in
}

# ── the second daemon of scripts/failure-matrix.sh ───────────────────────────
SECOND_HOST_ROLE_FIRST="made-on-the-first-host"
SECOND_HOST_ROLE_SECOND="made-on-the-second-host"
SECOND_HOST_FIXTURE_IMAGE="alpine:3.20"
NODE_DISCOVERY_ATTEMPTS=45
NODE_REACH_ATTEMPTS=60

needs_second_host() {
  [ -n "${E2E_SECOND_HOST:-}" ] || fail "this case needs a second daemon: run it through scripts/failure-matrix.sh"
  on_second docker pull -q "$SECOND_HOST_FIXTURE_IMAGE" >/dev/null || fail "the second daemon cannot be reached with its certificate"
  on_second docker pull -q alpine >/dev/null
}

# on_second <command> — run it against the second daemon, with that daemon's own client certificate.
on_second() { DOCKER_HOST="$E2E_SECOND_HOST" DOCKER_TLS_VERIFY=1 DOCKER_CERT_PATH="$E2E_SECOND_HOST_CERTIFICATES" "$@"; }

# forget_second_host — remove what a case made on the second daemon. The names are
# kept here and not in the case: the teardown runs after the case has returned.
SECOND_HOST_CONTAINERS=()
SECOND_HOST_VOLUMES=()
forget_second_host() {
  on_second docker rm -f "${SECOND_HOST_CONTAINERS[@]}"
  on_second docker volume rm "${SECOND_HOST_VOLUMES[@]}"
}

# as_json_string <file>... — the files' contents as one JSON string, joined the way
# DockBack takes a certificate bundle.
as_json_string() {
  python3 -c 'import json, sys; print(json.dumps("\n---\n".join(open(name).read() for name in sys.argv[1:])))' "$@"
}

# add_second_host <name> <transport> <address> <secret, as a JSON string> — add the
# second daemon to DockBack as a node, wait until DockBack reaches it, print its id.
add_second_host() {
  local node attempt
  node="$(curl -fsS "${auth[@]}" -X POST "$BASE/api/nodes" \
    -d "{\"name\":\"$1\",\"transport\":\"$2\",\"address\":\"$3\",\"secret\":$4,\"auth_method\":\"key\"}" | jget 'd["id"]')" \
    || fail "could not add the second host over $2"
  for attempt in $(seq 1 "$NODE_REACH_ATTEMPTS"); do
    [ "$(node_reachable "$node")" = "True" ] && break
    [ "$attempt" = "$NODE_REACH_ATTEMPTS" ] && fail "DockBack never reached the second host over $2"
    sleep 2
  done
  printf '%s' "$node"
}

# app_id_on <node> <container name> — DockBack's id for a container of a node, once it has seen it.
app_id_on() {
  local id="" attempt
  for attempt in $(seq 1 "$NODE_DISCOVERY_ATTEMPTS"); do
    id="$(curl -fsS -b "$JAR" "$BASE/api/nodes/$1/containers?q=$2&page_size=5" \
      | jget '([c["id"] for c in d["containers"] if c["name"]=="'"$2"'"] or [""])[0]' 2>/dev/null || true)"
    [ -z "$id" ] || break
    sleep 2
  done
  [ -n "$id" ] || fail "container $2 was not discovered on node $1"
  printf '%s' "$id"
}

# recreate_on <node> <backup-id> — a recovery on that node, aimed as the console aims
# it: at the container the backup recorded, which the node may never have held.
recreate_on() {
  printf '"node_id":"%s","target_id":"%s","volumes":true,"database":false,"snapshot":false,"recreate":true' \
    "$1" "$(catalog_field "$2" 'json.loads(d["manifest_json"]).get("container_id","")')"
}

# node_reachable <node id> — "True" when DockBack's last look at the node found it answering.
node_reachable() {
  curl -fsS -b "$JAR" "$BASE/api/nodes" 2>/dev/null \
    | jget '([n.get("reachable") for n in d if n.get("id")=="'"$1"'"] or [""])[0]' 2>/dev/null || true
}

# The socket proxy, made to refuse. A condition is HAProxy's, and a request that
# matches any of them is denied ahead of every allow.
PROXY_OVERRIDE_DIR=""
PROXY_TEMPLATE="/usr/local/etc/haproxy/haproxy.cfg.template"
PROXY_SETTLE_SECONDS=3
STOP_REQUESTS='{ path,url_dec -m reg -i ^(/v[\d\.]+)?/containers/[a-zA-Z0-9_.-]+/stop }'
CONNECT_REQUESTS='{ path,url_dec -m reg -i ^(/v[\d\.]+)?/networks/[a-zA-Z0-9_.-]+/connect }'

# create_requests_for <container name> — the condition that matches creating it.
create_requests_for() { printf '{ path,url_dec -m reg -i ^(/v[\\d\\.]+)?/containers/create } { urlp(name) -m str %s }' "$1"; }

# proxy_refuses [<condition> ...] — write the proxy's configuration to refuse these
# requests, or none. Before the stack is up that is all it takes; afterwards the
# proxy has to be started again on it (reload_proxy).
proxy_refuses() {
  local image condition
  if [ -z "$PROXY_OVERRIDE_DIR" ]; then
    PROXY_OVERRIDE_DIR="$(mktemp -d)"
    printf 'services:\n  socket-proxy:\n    volumes:\n      - %s:%s:ro\n' "$PROXY_OVERRIDE_DIR/haproxy.cfg.template" "$PROXY_TEMPLATE" \
      > "$PROXY_OVERRIDE_DIR/override.yml"
    COMPOSE+=(-f "$PROXY_OVERRIDE_DIR/override.yml")
  fi
  : > "$PROXY_OVERRIDE_DIR/refusals"
  for condition in "$@"; do
    printf '    http-request deny if %s\n' "$condition" >> "$PROXY_OVERRIDE_DIR/refusals"
  done
  image="$(sed -n 's/^ *image: \(tecnativa.*\)$/\1/p' scripts/e2e.compose.yml)"
  docker run --rm --entrypoint cat "$image" "$PROXY_TEMPLATE" \
    | sed -e "/^frontend dockerfrontend/,/bind /{/bind /r $PROXY_OVERRIDE_DIR/refusals" -e '}' \
    > "$PROXY_OVERRIDE_DIR/haproxy.cfg.template"
  [ "$(grep -c 'http-request deny if' "$PROXY_OVERRIDE_DIR/haproxy.cfg.template")" -ge "$#" ] || fail "could not add the deny rule"
}

# reload_proxy — start the proxy again on what proxy_refuses wrote, and wait until
# DockBack reaches the daemon through it.
reload_proxy() {
  local attempt
  "${COMPOSE[@]}" up -d --no-deps --force-recreate socket-proxy >/dev/null 2>&1 || fail "the socket proxy did not come back"
  sleep "$PROXY_SETTLE_SECONDS"
  for attempt in $(seq 1 60); do
    [ "$(node_reachable local)" = "True" ] && return 0
    sleep 1
  done
  fail "DockBack never reached the daemon again through the proxy"
}

# small_backup_store <megabytes> — before the stack is up: a store for DockBack's
# backups of this size and no more.
STORE_OVERRIDE_DIR=""
SMALL_STORE_MEGABYTES=64
small_backup_store() {
  STORE_OVERRIDE_DIR="$(mktemp -d)"
  cat > "$STORE_OVERRIDE_DIR/override.yml" <<EOF
volumes:
  e2e-backups:
    driver: local
    driver_opts:
      type: tmpfs
      device: tmpfs
      o: "size=${1}m,uid=65532,gid=65532,mode=0755"
EOF
  COMPOSE+=(-f "$STORE_OVERRIDE_DIR/override.yml")
}

# The Object Lock case's S3 server and the client that plays the bucket's owner.
S3_SERVER_IMAGE="versity/versitygw:v1.12.0@sha256:6c597c8e9f7aa4ea25ebc1c414349949d1b385a08eac84705e1ec2a876bb8158"
S3_CLIENT_IMAGE="public.ecr.aws/aws-cli/aws-cli:2.43.4@sha256:5fd62223d23c67e52e126f203861ff79c77c53522db4fabf02c6afeee92b96c0"
S3_SERVER="dback-e2e-s3-$SUFFIX"
S3_NETWORK="${PROJECT}_e2e_pub"
S3_PORT=7070
S3_REGION="us-east-1"
S3_ACCESS_KEY="e2e-access-$SUFFIX"
S3_SECRET_KEY="$(openssl rand -hex 16)"
S3_SERVER_WAIT_SECONDS=30

# s3api <arguments> — the fixture's own client, with the bucket owner's keys.
s3api() {
  docker run --rm --network "$S3_NETWORK" -e AWS_ACCESS_KEY_ID="$S3_ACCESS_KEY" -e AWS_SECRET_ACCESS_KEY="$S3_SECRET_KEY" \
    -e AWS_DEFAULT_REGION="$S3_REGION" "$S3_CLIENT_IMAGE" --endpoint-url "http://$S3_SERVER:$S3_PORT" s3api "$@"
}

# start_s3_server — the fixture server, which keeps objects and their versions in memory.
start_s3_server() {
  local attempt
  docker run -d --name "$S3_SERVER" --network "$S3_NETWORK" --tmpfs /data --tmpfs /versions "$S3_SERVER_IMAGE" \
    --port ":$S3_PORT" --access "$S3_ACCESS_KEY" --secret "$S3_SECRET_KEY" --region "$S3_REGION" posix --versioning-dir /versions /data >/dev/null
  for attempt in $(seq 1 "$S3_SERVER_WAIT_SECONDS"); do
    s3api list-buckets >/dev/null 2>&1 && return 0
    sleep 1
  done
  fail "the fixture S3 server never answered"
}

# add_bucket <name> <bucket> [more config members] — a destination on the fixture server; print its id.
add_bucket() {
  curl -fsS "${auth[@]}" -X POST "$BASE/api/destinations" \
    -d "{\"name\":\"$1\",\"type\":\"s3\",\"config\":{\"endpoint\":\"$S3_SERVER:$S3_PORT\",\"insecure\":\"true\",\"region\":\"$S3_REGION\",\"bucket\":\"$2\",\"access_key\":\"$S3_ACCESS_KEY\",\"secret_key\":\"$S3_SECRET_KEY\"${3:+,$3}}}" \
    | jget 'd["id"]'
}

# version_field <bucket> <version> <field> — one field of one version in the bucket, or nothing once it is gone.
version_field() {
  s3api list-object-versions --bucket "$1" --query "Versions[?VersionId=='$2'].$3 | [0]" --output text | grep -vx None || true
}

# ── the data-proof matrix ────────────────────────────────────────────────────
#
# What a destination holds once the catalog that made its copies is gone, and what a
# restore does with files it did not expect. A row checks many things, so each is a
# cell: it runs in a shell of its own, its outcome is written down, and the row goes
# on to the next one. The row fails at its end if any cell did.
CELL_PASSED="passed"
CELL_FAILED="FAILED"
CELL_FAILURE_SAYS="  did not hold"
CELLS_FILE_NAME="cells.tsv"
EVIDENCE_FOLDER_NAME="evidence"
CELLS=""

# cell <subject> <what is proved> <command> [arguments]
cell() {
  local subject="$1" claim="$2" outcome="$CELL_PASSED" status
  shift 2
  [ -n "$CELLS" ] || CELLS="$(mktemp)"
  set +e
  ( set -e; FAILURE_SAYS="$CELL_FAILURE_SAYS"; "$@" )
  status=$?
  set -e
  [ "$status" -eq 0 ] || outcome="$CELL_FAILED"
  printf '%s\t%s\t%s\n' "$subject" "$claim" "$outcome" >> "$CELLS"
  printf '  [%s] %s: %s\n' "$outcome" "$subject" "$claim"
}

# cells_verdict <what the row proved> — keep the cells beside the logs, and fail the
# row if any cell did not hold.
cells_verdict() {
  local failed
  if [ -n "${E2E_LOG_DIR:-}" ]; then
    mkdir -p "$E2E_LOG_DIR"
    cp "$CELLS" "$E2E_LOG_DIR/$CELLS_FILE_NAME"
  fi
  failed="$(grep -c "$CELL_FAILED\$" "$CELLS" || true)"
  [ "$failed" -eq 0 ] || fail "$failed of $(wc -l < "$CELLS") cells did not hold"
  printf '\033[1;32mE2E PASSED (%s): %s cells. %s\033[0m\n' "$E2E_CASE" "$(wc -l < "$CELLS")" "$1"
}

# keep_evidence <name> — what a reply or a listing said, kept beside the logs when a
# run keeps logs. It passes its input on, so it can sit in the middle of a pipe.
keep_evidence() {
  if [ -z "${E2E_LOG_DIR:-}" ]; then
    cat
    return 0
  fi
  mkdir -p "$E2E_LOG_DIR/$EVIDENCE_FOLDER_NAME"
  tee "$E2E_LOG_DIR/$EVIDENCE_FOLDER_NAME/$1"
}

# api <method> <path> [body] — one request as the signed-in administrator.
api() { curl -fsS "${auth[@]}" -X "$1" "$BASE$2" ${3:+-d "$3"}; }

# The destination that outlives the catalog: a volume of its own, which the stack
# under test and a release's stack both mount, writable by the user DockBack runs as.
DESTINATION_INSIDE="/destination"
DESTINATION_VOLUME="dback-e2e-destination-$SUFFIX"
DESTINATION_OVERRIDE_DIR=""
APP_OWNER="65532:65532"
COPY_WAIT_SECONDS=120
VERIFY_WAIT_SECONDS=120

# selected_destination — before the stack is up: make that volume and mount it.
selected_destination() {
  DESTINATION_OVERRIDE_DIR="$(mktemp -d)"
  docker volume create "$DESTINATION_VOLUME" >/dev/null
  docker run --rm -v "$DESTINATION_VOLUME":"$DESTINATION_INSIDE" alpine chown "$APP_OWNER" "$DESTINATION_INSIDE"
  cat > "$DESTINATION_OVERRIDE_DIR/override.yml" <<EOF
services:
  backup-app:
    volumes:
      - $DESTINATION_VOLUME:$DESTINATION_INSIDE
volumes:
  $DESTINATION_VOLUME:
    external: true
EOF
  COMPOSE+=(-f "$DESTINATION_OVERRIDE_DIR/override.yml")
}

# in_destination <script> — run a script in the destination's volume, from outside any stack.
in_destination() { docker run --rm -v "$DESTINATION_VOLUME":"$DESTINATION_INSIDE" alpine sh -c "cd '$DESTINATION_INSIDE' && $1"; }

# add_local_destination <name> <folder inside the app> — print the destination's id.
add_local_destination() {
  api POST /api/destinations "{\"name\":\"$1\",\"type\":\"local\",\"config\":{\"path\":\"$2\"}}" | jget 'd["id"]'
}

# copy_state <backup-id> <destination-id> — "absent", or the status the catalog gives
# that copy, which is empty when the copy is good.
copy_state() {
  catalog_field "$1" '([l.get("status","") for l in json.loads(d.get("locations") or "[]") if l.get("dest_id")=="'"$2"'"] or ["absent"])[0]'
}

# await_copy <backup-id> <destination-id> — wait until the catalog holds a good copy there.
await_copy() {
  local state="" attempt
  for attempt in $(seq 1 "$COPY_WAIT_SECONDS"); do
    state="$(copy_state "$1" "$2" 2>/dev/null || true)"
    [ -n "$state" ] || return 0
    sleep 1
  done
  fail "backup $1 never had a good copy on the destination (last seen: $state)"
}

# copy_field <backup-id> <destination-id> <field> — one thing the catalog says of that copy.
copy_field() {
  catalog_field "$1" '([l for l in json.loads(d.get("locations") or "[]") if l.get("dest_id")=="'"$2"'"] or [{}])[0].get("'"$3"'","")'
}

# checked_copy <backup-id> <destination-id> — have the destination's copy read back
# and checked; print "True" or "False" as the catalog then has it for that copy, or
# nothing when no result was recorded.
checked_copy() {
  local attempt
  api POST "/api/backups/$1/verify" "{\"source\":\"$2\"}" >/dev/null || fail "the check of $1 was refused"
  for attempt in $(seq 1 "$VERIFY_WAIT_SECONDS"); do
    [ -z "$(copy_field "$1" "$2" verified_at 2>/dev/null || true)" ] || break
    sleep 1
  done
  copy_field "$1" "$2" verify_ok
}

# listed_field <backup-id> <python expression over b> — one thing the list of backups
# says of it, asked for the way the console asks: with the summary worked out from
# each row, which the row itself does not hold.
listed_field() {
  api GET "/api/backups?node_id=local&page_size=50&slim=1" | jget '([('"$2"') for b in d["items"] if b["id"]=="'"$1"'"] or [""])[0]'
}

# A release's own stack, run beside the one under test: the same compose file, the
# same master key and administrator, the same daemon, its own project, port, networks
# and volumes. "current" is the build under test again, which is the control.
RELEASE_FIXTURE_PREFIX="fixtures-"
BUILD_UNDER_TEST="current"
RELEASE_PROJECT="dockback-e2e-release"
RELEASE_PORT="$((PORT + 1))"
RELEASE_BASE="http://127.0.0.1:$RELEASE_PORT"
RELEASE_INTERNAL_SUBNET="10.213.209.0/24"
RELEASE_PUBLIC_SUBNET="10.213.210.0/24"
RELEASE_IMAGE_REPOSITORY="dockback-e2e-release"
RELEASE_LOG_NAME="release-stack.log"
EARLIER_STACK_LOG_NAME="stack-before-restart.log"
RELEASE_HEALTH_ATTEMPTS=90
RELEASE_COMPOSE=()
RELEASE_IMAGE=""
RELEASE_CONTEXT=""
RELEASE_SOURCE_COPY=""
RELEASE_JAR=""
RELEASE_CSRF=""
# Images a case built for its fixtures, which no registry holds.
FIXTURE_IMAGES_BUILT=()
UNPULLABLE_REGISTRY="registry.invalid"
FIXTURE_FILES_IMAGE="alpine:3.20"
FIXTURE_DATABASE_IMAGE="postgres:16-alpine"

# release_source <release> — set RELEASE_CONTEXT to that release's source: the copy
# scripts/failure-matrix.sh put in the run's host, or one made here from the tag.
release_source() {
  local release="$1"
  if [ -d "${E2E_RELEASE_SOURCES:-}/$release" ]; then
    RELEASE_CONTEXT="$E2E_RELEASE_SOURCES/$release"
    return 0
  fi
  git rev-parse --verify --quiet "refs/tags/$release^{commit}" >/dev/null 2>&1 \
    || fail "no source for release $release: it is neither in E2E_RELEASE_SOURCES nor a tag of this checkout"
  RELEASE_SOURCE_COPY="$(mktemp -d)"
  git archive --format=tar "refs/tags/$release" | tar -x -f - -C "$RELEASE_SOURCE_COPY"
  RELEASE_CONTEXT="$RELEASE_SOURCE_COPY"
}

# start_release <release> — build that release, start its stack and sign in to it.
start_release() {
  local release="$1" build=() attempt
  if [ "$release" != "$BUILD_UNDER_TEST" ]; then
    release_source "$release"
    RELEASE_IMAGE="$RELEASE_IMAGE_REPOSITORY:$release"
    build=("E2E_BUILD_CONTEXT=$RELEASE_CONTEXT" "E2E_IMAGE=$RELEASE_IMAGE" "VERSION=$release")
  fi
  RELEASE_COMPOSE=(env "E2E_PORT=$RELEASE_PORT" "E2E_INTERNAL_SUBNET=$RELEASE_INTERNAL_SUBNET"
    "E2E_PUBLIC_SUBNET=$RELEASE_PUBLIC_SUBNET" ${build+"${build[@]}"}
    docker compose -p "$RELEASE_PROJECT" -f scripts/e2e.compose.yml -f "$DESTINATION_OVERRIDE_DIR/override.yml")
  [ -z "$RELEASE_IMAGE" ] || "${RELEASE_COMPOSE[@]}" build backup-app
  "${RELEASE_COMPOSE[@]}" up -d --no-build
  for attempt in $(seq 1 "$RELEASE_HEALTH_ATTEMPTS"); do
    curl -fsS "$RELEASE_BASE/healthz" >/dev/null 2>&1 && break
    [ "$attempt" = "$RELEASE_HEALTH_ATTEMPTS" ] && fail "release $release never became healthy"
    sleep 1
  done
  RELEASE_JAR="$(mktemp)"
  RELEASE_CSRF="$(curl -fsS -c "$RELEASE_JAR" -X POST "$RELEASE_BASE/api/login" -H 'Content-Type: application/json' \
    -d "{\"username\":\"$DOCKBACK_ADMIN_USER\",\"password\":\"$DOCKBACK_ADMIN_PASSWORD\"}" | jget 'd["csrf"]')"
  [ -n "$RELEASE_CSRF" ] || fail "could not sign in to release $release"
}

# on_release <command> [arguments] — run one of the helpers against the release's
# stack and not the one under test.
on_release() {
  (
    BASE="$RELEASE_BASE"
    JAR="$RELEASE_JAR"
    auth=(-b "$RELEASE_JAR" -H "X-CSRF-Token: $RELEASE_CSRF" -H 'Content-Type: application/json')
    "$@"
  )
}

# end_release — the release's stack goes, with its catalog and its own backup store.
# The destination's volume is not the stack's and stays.
end_release() {
  if [ -n "${E2E_LOG_DIR:-}" ]; then
    mkdir -p "$E2E_LOG_DIR"
    "${RELEASE_COMPOSE[@]}" logs --no-color --timestamps > "$E2E_LOG_DIR/$RELEASE_LOG_NAME" 2>&1 || true
  fi
  "${RELEASE_COMPOSE[@]}" down -v --remove-orphans >/dev/null 2>&1
}

# forget_data_proof — at teardown: what a data-proof case made beside the stack under
# test. The names are kept here and not in the case, which has returned by then.
forget_data_proof() {
  [ "${#RELEASE_COMPOSE[@]}" -eq 0 ] || "${RELEASE_COMPOSE[@]}" down -v --remove-orphans
  docker volume rm "$DESTINATION_VOLUME"
  [ "${#FIXTURE_IMAGES_BUILT[@]}" -eq 0 ] || docker image rm "${FIXTURE_IMAGES_BUILT[@]}"
  [ -z "$RELEASE_IMAGE" ] || docker image rm "$RELEASE_IMAGE"
  rm -rf "$DESTINATION_OVERRIDE_DIR" "$RELEASE_SOURCE_COPY"
  rm -f "$RELEASE_JAR" "$CELLS"
}

# fixture_image <reference> — an image of the fixture's own, which no registry holds
# and whose name no registry can be asked for.
fixture_image() {
  printf 'FROM %s\nLABEL %s=%s\n' "$FIXTURE_FILES_IMAGE" "$OWNER_LABEL" "$1" | docker build --quiet --tag "$1" - >/dev/null
  FIXTURE_IMAGES_BUILT+=("$1")
}

# fixture_database <container> <data volume> [more docker arguments] — a PostgreSQL
# holding one table of two rows.
#
# Readiness is asked for at an address. The image's first start runs a server for
# its own setup that answers on the socket alone and is then shut down, so
# `pg_isready` over the socket passes while that one is up, and a seed sent then
# meets "the database system is shutting down". Only the server that stays
# answers at an address.
DATABASE_READY_ATTEMPTS=60
DATABASE_READY_ADDRESS="127.0.0.1"
DATABASE_ROWS_SQL="select string_agg(id || '=' || note, ',' order by id) from proof"
DATABASE_ROWS="1=first,2=second"
fixture_database() {
  local name="$1" volume="$2" attempt
  shift 2
  docker volume create "$volume" >/dev/null
  docker run -d --name "$name" -e POSTGRES_PASSWORD=e2e -v "$volume":/var/lib/postgresql/data "$@" "$FIXTURE_DATABASE_IMAGE" >/dev/null
  for attempt in $(seq 1 "$DATABASE_READY_ATTEMPTS"); do
    docker exec "$name" pg_isready -q -h "$DATABASE_READY_ADDRESS" 2>/dev/null && break
    [ "$attempt" = "$DATABASE_READY_ATTEMPTS" ] && fail "the fixture database never became ready"
    sleep 1
  done
  docker exec "$name" psql -U postgres -q -v ON_ERROR_STOP=1 \
    -c "create table proof(id int primary key, note text); insert into proof values (1,'first'),(2,'second')" >/dev/null || fail "could not seed the database"
}

# database_rows <container> — the rows of the fixture's table, or nothing when it is not there.
database_rows() { docker exec "$1" psql -U postgres -Atqc "$DATABASE_ROWS_SQL" 2>/dev/null || true; }

# await_database_rows <container> <rows> — true once the table holds exactly these rows.
await_database_rows() {
  local attempt
  for attempt in $(seq 1 "$DATABASE_READY_ATTEMPTS"); do
    [ "$(database_rows "$1")" != "$2" ] || return 0
    sleep 1
  done
  return 1
}

# restart_with_empty_catalog [master key] — the stack under test again with nothing
# in its catalog or its own store, and with another master key when one is given.
restart_with_empty_catalog() {
  if [ -n "${E2E_LOG_DIR:-}" ]; then
    mkdir -p "$E2E_LOG_DIR"
    "${COMPOSE[@]}" logs --no-color --timestamps >> "$E2E_LOG_DIR/$EARLIER_STACK_LOG_NAME" 2>&1 || true
  fi
  "${COMPOSE[@]}" down -v --remove-orphans >/dev/null 2>&1
  DOCKBACK_ENCRYPTION_KEY="${1:-$DOCKBACK_ENCRYPTION_KEY}" "${COMPOSE[@]}" up -d >/dev/null 2>&1 || fail "the stack did not come back"
  log_in
}

# known_backups — how many backups the catalog under test holds.
known_backups() { api GET "/api/backups?node_id=local&page_size=50" | jget 'len(d["items"])'; }

# ── the operations matrix: before the stack is up ────────────────────────────
#
# What scripts/failure-matrix.sh runs when it is given "operations". The tabs of one
# signed-in browser walk a journey of scripts/journeys against the stack. The journey
# writes down what each tab showed beside what the server answered, and the row
# compares the two and then checks that DockBack let go of what it held. The browser
# runs in a container on the daemon the stack is on, from an image pinned by digest;
# the driver that steers it is pinned in scripts/journeys/package-lock.json.
JOURNEY_CASE_PREFIX="journey-"
SCHEDULES_JOURNEY_CASE="journey-schedules"
BROWSER_IMAGE="mcr.microsoft.com/playwright:v1.66.0-noble@sha256:34fd38488e4367bb217f88795119f8f07eb2822ee8684d7f24d3430945319bbe"
JOURNEYS_FOLDER="scripts/journeys"
JOURNEYS_INSIDE="/journeys"
JOURNEY_WORKPLACE_INSIDE="/tmp/journey"
SHOWN_INSIDE="/shown"
SHOWN_FILE_NAME="shown.json"
JOURNEY_LOG_NAME="journey.log"
ASKS_FOLDER_NAME="asks"
ANSWERS_FOLDER_NAME="answers"
JOURNEY_CONTAINER="dback-e2e-journey-$SUFFIX"
JOURNEY_ASK_WAIT_SECONDS=900
JOURNEY_TIME_LIMIT_SECONDS=1500
JOURNEY_LOG_LINES=15
SHOWN=""
# What a journey that stops half-way has to have undone, when it changed the stack.
JOURNEY_UNDO=""
# The server's zone has no clock changes, so its distance from UTC is one number.
SERVER_ZONE="America/Bogota"
SERVER_ZONE_SECONDS_FROM_UTC=-18000
BROWSER_ZONE="Asia/Tokyo"
ZONE_OVERRIDE_DIR=""

# server_zone <zone> — before the stack is up: the zone DockBack reads its clock in.
server_zone() {
  ZONE_OVERRIDE_DIR="$(mktemp -d)"
  printf 'services:\n  backup-app:\n    environment:\n      TZ: %s\n' "$1" > "$ZONE_OVERRIDE_DIR/override.yml"
  COMPOSE+=(-f "$ZONE_OVERRIDE_DIR/override.yml")
}

# browser_fixtures — before the stack is up: the browser's image is a fixture, and
# the row about schedules runs its server in a zone that is not the browser's.
browser_fixtures() {
  FIXTURE_IMAGES+=("$BROWSER_IMAGE")
  [ "$E2E_CASE" != "$SCHEDULES_JOURNEY_CASE" ] || server_zone "$SERVER_ZONE"
}

# ── the security matrix: before the stack is up ──────────────────────────────
#
# What scripts/failure-matrix.sh runs when it is given "security". Its rows run
# DockBack from the compose file the repository ships, with nothing in it changed:
# the seccomp profile it names, its networks, its limits and its published port. The
# image is the one the Dockerfile builds from this source, named the way an operator
# pins an image, and whatever else differs is what an operator's .env would set.
SHIPPED_COMPOSE_FILE="docker-compose.yml"
SHIPPED_SECCOMP_PROFILE="deploy/seccomp.json"
SHIPPED_PROJECT="dockback-shipped"
SHIPPED_IMAGE="dockback-e2e-shipped:working-tree"
SHIPPED_VERSION="e2e"
SHIPPED_PORT=28734
SHIPPED_APP="DockBack"
SHIPPED_SOCKET_PROXY="DockBack-socket-proxy"
SHIPPED_INTERNAL_NETWORK="${SHIPPED_PROJECT}_dback_internal"
SHIPPED_EGRESS_NETWORK="${SHIPPED_PROJECT}_dback_egress"

# shipped_stack — before the stack is up: the stack is the one the repository ships.
shipped_stack() {
  docker build --quiet --build-arg "VERSION=$SHIPPED_VERSION" --tag "$SHIPPED_IMAGE" . >/dev/null || fail "the image did not build"
  export DOCKBACK_IMAGE="$SHIPPED_IMAGE"
  PROJECT="$SHIPPED_PROJECT"
  COMPOSE=(docker compose -p "$PROJECT" -f "$SHIPPED_COMPOSE_FILE")
  PORT="$SHIPPED_PORT"
  BASE="http://127.0.0.1:$PORT"
}

# The reverse proxy that is not already part of the shipped stack: one that joins
# what its caller sent into a single X-Forwarded-For line.
JOINING_PROXY_IMAGE="nginx:1.30.9-alpine@sha256:f4d899d80aace5e118306956588eb256be0a1bcac97058d98e4788cd1c9082d5"
PASSKEYS_JOURNEY_CASE="journey-passkeys"
# A passkey is bound to a name, and "localhost" is the one name a browser takes
# without TLS: the shipped stack is told that is where it is opened.
PASSKEY_ADDRESS="http://localhost:$SHIPPED_PORT"

# proxy_trust_fixtures — before the stack is up: the shipped stack, and the image
# of that reverse proxy.
proxy_trust_fixtures() {
  shipped_stack
  FIXTURE_IMAGES+=("$JOINING_PROXY_IMAGE")
}

# passkey_fixtures — before the stack is up: the shipped stack, told the address
# its passkeys are bound to, and the browser's image.
passkey_fixtures() {
  shipped_stack
  export DOCKBACK_PUBLIC_URL="$PASSKEY_ADDRESS"
  FIXTURE_IMAGES+=("$BROWSER_IMAGE")
}

case "$E2E_CASE" in
  shipped-limits|shipped-topology|helper-authority) shipped_stack ;;
  proxy-trust) proxy_trust_fixtures ;;
  archive-names) selected_destination ;;
  "$PASSKEYS_JOURNEY_CASE") passkey_fixtures ;;
  hold-required) proxy_refuses "$STOP_REQUESTS" ;;
  "$RELEASE_FIXTURE_PREFIX"*) selected_destination ;;
  disk-full) small_backup_store "$SMALL_STORE_MEGABYTES" ;;
  object-lock|adopted-versions) FIXTURE_IMAGES+=("$S3_SERVER_IMAGE" "$S3_CLIENT_IMAGE") ;;
  postgres18-layout) FIXTURE_IMAGES+=("$POSTGRES_18_IMAGE") ;;
  "$JOURNEY_CASE_PREFIX"*) browser_fixtures ;;
esac

step "Build + start isolated stack on $BASE"
"${COMPOSE[@]}" up -d --build

step "Wait for /healthz"
for i in $(seq 1 60); do
  curl -fsS "$BASE/healthz" >/dev/null 2>&1 && break
  [ "$i" = 60 ] && fail "app never became healthy"
  sleep 1
done

step "Log in"
CSRF="$(curl -fsS -c "$JAR" -X POST "$BASE/api/login" -H 'Content-Type: application/json' \
  -d "{\"username\":\"$DOCKBACK_ADMIN_USER\",\"password\":\"$DOCKBACK_ADMIN_PASSWORD\"}" | jget 'd["csrf"]')"
[ -n "$CSRF" ] || fail "login failed"
auth=(-b "$JAR" -H "X-CSRF-Token: $CSRF" -H 'Content-Type: application/json')
# Saving commands that run inside a container (hooks, an export profile) asks for the
# password again, so those requests carry it as this JSON member.
CONFIRM_PASSWORD="\"password\":\"$DOCKBACK_ADMIN_PASSWORD\""

# ── shared helpers ───────────────────────────────────────────────────────────

# find_container <name> — the app's id for a container, once it has seen it.
find_container() {
  local name="$1" cid="" i
  for i in $(seq 1 30); do
    cid="$(curl -fsS -b "$JAR" "$BASE/api/nodes/local/containers?q=$name&page_size=5" \
      | jget 'd["containers"][0]["id"] if d["containers"] else ""' 2>/dev/null || true)"
    [ -n "$cid" ] && break
    sleep 2
  done
  [ -n "$cid" ] || fail "container $name not discovered by the app"
  printf '%s' "$cid"
}

# backup_and_verify <container-id> <target-name> [destination-id] — back up, wait
# for verified, print the backup id.
backup_and_verify() {
  local cid="$1" name="$2" dest="${3:-}" row i
  curl -fsS "${auth[@]}" -X POST "$BASE/api/backups" \
    -d "{\"node_id\":\"local\",\"container_id\":\"$cid\",\"compression\":\"balanced\",\"destinations\":[${dest:+\"$dest\"}]}" >/dev/null
  for i in $(seq 1 60); do
    row="$(curl -fsS -b "$JAR" "$BASE/api/backups?node_id=local&page_size=20" \
      | jget '([b for b in d["items"] if b["target_name"]=="'"$name"'"] or [{}])[0].get("status","")+"/"+([b for b in d["items"] if b["target_name"]=="'"$name"'"] or [{}])[0].get("verified","")')"
    echo "  [$i] $row" >&2
    case "$row" in
      success/verified) break ;;
      failed/*) fail "backup of $name failed" ;;
    esac
    [ "$i" = 60 ] && fail "backup of $name did not verify in time"
    sleep 3
  done
  curl -fsS -b "$JAR" "$BASE/api/backups?node_id=local&page_size=20" \
    | jget '[b for b in d["items"] if b["target_name"]=="'"$name"'"][0]["id"]'
}

# log_in — a restart signs everybody out.
log_in() {
  local i
  for i in $(seq 1 60); do
    curl -fsS "$BASE/healthz" >/dev/null 2>&1 && break
    [ "$i" = 60 ] && fail "the app never came back"
    sleep 1
  done
  CSRF="$(curl -fsS -c "$JAR" -X POST "$BASE/api/login" -H 'Content-Type: application/json' \
    -d "{\"username\":\"$DOCKBACK_ADMIN_USER\",\"password\":\"$DOCKBACK_ADMIN_PASSWORD\"}" | jget 'd["csrf"]')"
  auth=(-b "$JAR" -H "X-CSRF-Token: $CSRF" -H 'Content-Type: application/json')
}

# table_hashes <backup-id> — the manifest's per-table content baseline, as
# "table hash" lines sorted by table.
table_hashes() {
  curl -fsS -b "$JAR" "$BASE/api/backups/$1" \
    | jget 'chr(10).join(sorted(k+" "+v for db in json.loads(d["manifest_json"]).get("databases",[]) for k,v in (db.get("table_hashes") or {}).items()))'
}

# ── case: sentinel ───────────────────────────────────────────────────────────

case_sentinel() {
  step "Create throwaway target container with sentinel '$SENTINEL'"
  docker volume create "$VOL" >/dev/null
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sleep 600 >/dev/null
  docker exec "$TARGET" sh -c "echo '$SENTINEL' > /data/sentinel"
  readvol() { docker run --rm -v "$VOL":/d:ro alpine cat /d/sentinel 2>/dev/null | tr -d '[:space:]'; }
  holds_exactly "$VOL" sentinel "$SENTINEL" || fail "sentinel not written"

  step "Find the target container on the local node"
  local CID BID
  CID="$(find_container "$TARGET")"
  echo "  container id: ${CID:0:12}"

  step "Back it up (local destination) and wait for verified"
  BID="$(backup_and_verify "$CID" "$TARGET")"
  echo "  backup id: $BID"

  step "Recover the archive WITHOUT DockBack (F35: dockback-recover.py on the host)"
  E2E_PROJECT="$PROJECT" E2E_COMPOSE_FILE="scripts/e2e.compose.yml" \
    E2E_BACKUP_ID="$BID" E2E_ARCHIVE_KEY="$(catalog_field "$BID" 'd["storage_key"]')" \
    bash scripts/test-recover.sh "$TARGET" || fail "offline recovery (dockback-recover.py) failed"

  step "TAMPER the volume — SAME SIZE, different bytes (R5 §9.3's defeat of manifests)"
  # Every character is replaced and the length is unchanged, so a path+size
  # listing sees nothing at all. R5 §9.3: six fixed-width markers rewritten by a
  # clone produced an identical manifest and a different tree — "the check that
  # passed perfectly is the one that could not see the change".
  local TAMPERED
  TAMPERED="$(printf '%s' "$SENTINEL" | tr 'A-Za-z0-9-' 'X')"
  docker run --rm -v "$VOL":/d alpine sh -c "printf '%s\n' '$TAMPERED' > /d/sentinel"
  [ "$(readvol)" = "$TAMPERED" ] || fail "tamper failed"
  [ "${#TAMPERED}" = "${#SENTINEL}" ] || fail "the tamper changed the size, which is not the case being tested"
  echo "  tampered in place: ${#SENTINEL} bytes before and after"

  step "Control: started again without a restore, the target still holds the tampered bytes"
  restarted_and_unchanged "$TARGET" "$VOL" sentinel "$TAMPERED"
  echo "  a restart alone brings nothing back"

  step "Restore the backup into the target, and wait for that restore's own record to say it ended well"
  finished_restore "$BID" "\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"database\":false"

  step "The original sentinel is back, byte for byte"
  holds_exactly "$VOL" sentinel "$SENTINEL" || fail "restore did not bring back the original data (got '$(readvol)')"
  echo "  sentinel=$(readvol)"

  # #1: the empty-data guard refuses to start a container whose restored mounts are
  # empty where the backup recorded data. This run round-tripped its data, so the
  # guard must have stayed quiet — a guard that fires on a good restore is an outage
  # of its own, and that regression is invisible without asserting the absence.
  step "Assert the restart-policy finding fired"
  # #8: this container is created with no restart policy at all, so it would not
  # come back after a reboot. The capture must say so — and must NOT change it.
  local CAPLOG0
  CAPLOG0="$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID/log" || true)"
  case "$CAPLOG0" in
    *"does not start it when the Docker daemon starts"*) echo "  restart policy reported, not rewritten" ;;
    *) fail "a container with no restart policy must produce the #8 finding" ;;
  esac
  POLICY="$(docker inspect -f '{{.HostConfig.RestartPolicy.Name}}' "$TARGET" 2>/dev/null || true)"
  [ "$POLICY" = "no" ] || [ -z "$POLICY" ] || fail "the capture must never change the restart policy (now '$POLICY')"

  step "Assert the short freeze ran"
  # This container is quiesced with a pause, so its volumes are copied while it
  # runs and it is held only to copy again what changed meanwhile — which also
  # leaves the #25 drift report nothing to say, so it does not run.
  local CAPLOG
  CAPLOG="$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID/log" || true)"
  case "$CAPLOG" in
    *"Nothing changed during the live copy"*) echo "  nothing changed during the live copy" ;;
    *"that changed during the live copy"*) echo "  what changed during the live copy was copied again while held" ;;
    *) fail "the short freeze never ran" ;;
  esac
  case "$CAPLOG" in
    *"it was paused for"*) echo "  the log says how long the container was held" ;;
    *) fail "the log must say how long the container was held" ;;
  esac

  step "Assert the file content check ran and passed pre-start"
  # #41: the index carries a content hash per file, and the restore checks them
  # back before the container starts. A same-size tamper is exactly what size and
  # mtime cannot see, so this is the check that has to notice it was repaired.
  local FILELOG
  FILELOG="$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID/log" || true)"
  case "$FILELOG" in
    *"came back with DIFFERENT CONTENT"*) fail "the file check reported a mismatch on a byte-perfect restore" ;;
    *"Files verified before"*)
      printf '%s\n' "$FILELOG" \
        | python3 -c "import sys,json;print('\n'.join('    '+l['msg'] for l in json.load(sys.stdin).get('lines',[]) if 'Files verified before' in l['msg'] or 'Restored mount ownership' in l['msg']))" ;;
    *) printf '%s\n' "$FILELOG" | python3 -c "import sys,json;print(chr(10).join('    '+l['level']+' '+l['msg'] for l in json.load(sys.stdin).get('lines',[])[-40:]))" >&2
       fail "the restore never checked the restored files against the backup's content hashes" ;;
  esac

  step "Assert the writability test reached a verdict"
  # #34: it must run as the application's own uid, and say so honestly when the
  # image declares none — never pass by testing as root.
  case "$FILELOG" in
    *"Writable as uid"*)           echo "  writable as the application's own uid" ;;
    *"cannot write to"*)           echo "  not writable — reported with the chown to fix it" ;;
    *"Writability not tested"*)    echo "  not tested, and said so rather than passing as root" ;;
    *) fail "the writability test never reached a verdict" ;;
  esac

  step "Assert the empty-data guard did NOT refuse this healthy restore"
  RUNLOG="$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID/log" || true)"
  case "$RUNLOG" in
    *"hold no data"*) fail "the empty-data guard refused a restore that round-tripped correctly" ;;
  esac
  echo "  clean: no empty-data refusal in the run log"

  printf '\n\033[1;32mE2E PASSED (sentinel): backup -> verify -> restore round-tripped the data.\033[0m\n'
}

# ── case: deleted-binds ──────────────────────────────────────────────────────

case_deleted_binds() {
  HOSTDIR="$(mktemp -d /tmp/dback-e2e-binds-XXXXXX)"
  local APP="$HOSTDIR/app" KEY_CONTENT="vapid-$SUFFIX" CONF_CONTENT="setting=$SUFFIX"
  mkdir -p "$APP/config"
  printf '%s\n' "$CONF_CONTENT" > "$APP/config/settings.ini"
  printf '%s' "$KEY_CONTENT" > "$APP/secret.key"
  chmod 600 "$APP/secret.key"

  step "Create a running container with READ-ONLY folder and secret-file binds"
  docker run -d --name "$TARGET" \
    -v "$APP/config":/config:ro -v "$APP/secret.key":/run/secrets/app.key:ro \
    alpine sleep 600 >/dev/null

  step "Find it and back it up"
  local CID BID
  CID="$(find_container "$TARGET")"
  BID="$(backup_and_verify "$CID" "$TARGET")"
  echo "  backup id: $BID"

  step "The disaster: delete the whole host folder while the container keeps running"
  rm -rf "$APP"
  [ ! -e "$APP" ] || fail "could not delete the host folder"
  docker inspect -f '{{.State.Running}}' "$TARGET" | grep -q true || fail "the container should still be running"

  step "Restore IN PLACE (container exists, not recreated), with the safety snapshot"
  curl -fsS "${auth[@]}" -X POST "$BASE/api/backups/$BID/restore" \
    -d "{\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"database\":false,\"snapshot\":true,\"confirm\":true}" >/dev/null

  step "Wait for the restore to finish"
  local RLOG="" i finished=""
  for i in $(seq 1 100); do
    RLOG="$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID/log" || true)"
    case "$RLOG" in
      *"Restored container is healthy"*) finished=1; break ;;
      *"Restore failed"*|*"Restore refused"*|*"rolling back"*|*"did not become healthy"*)
        printf '%s\n' "$RLOG" | python3 -c "import sys,json;print(chr(10).join('    '+l['level']+' '+l['msg'] for l in json.load(sys.stdin).get('lines',[])[-25:]))" >&2
        fail "the in-place restore did not succeed" ;;
    esac
    echo "  [$i] restoring"
    sleep 3
  done
  [ -n "$finished" ] || fail "the restore did not finish in time"

  step "Assert both binds came back as they were"
  [ ! -d "$APP/secret.key" ] || fail "secret.key came back as an empty DIRECTORY — the 2026-10-04 failure"
  [ -f "$APP/secret.key" ] || fail "secret.key did not come back"
  [ -f "$APP/config/settings.ini" ] || fail "the config folder did not come back"
  [ "$(stat -c %u:%g "$APP/secret.key")" = "$(id -u):$(id -g)" ] || fail "secret.key came back owned by $(stat -c %u:%g "$APP/secret.key"), not $(id -u):$(id -g)"
  [ "$(cat "$APP/secret.key")" = "$KEY_CONTENT" ] || fail "secret.key came back with the wrong content"
  [ "$(stat -c %a "$APP/secret.key")" = "600" ] || fail "secret.key came back as mode $(stat -c %a "$APP/secret.key"), not 600"
  [ "$(tr -d '\n' < "$APP/config/settings.ini")" = "$CONF_CONTENT" ] || fail "the config folder came back with the wrong content"
  docker inspect -f '{{range .Mounts}}{{.RW}} {{end}}' "$TARGET" | grep -q true && fail "a read-only mount became writable"
  printf '\033[1;32mE2E PASSED (deleted-binds): a deleted host folder came back in place — folder and secret file, owner and mode intact.\033[0m\n'
}

# ── case: moved-bind ─────────────────────────────────────────────────────────

case_moved_bind() {
  HOSTDIR="$(mktemp -d /tmp/dback-e2e-moved-XXXXXX)"
  local APP="$HOSTDIR/app" KEY_CONTENT="key-$SUFFIX"
  mkdir -p "$APP"
  printf '%s' "$KEY_CONTENT" > "$APP/secret.key"
  chmod 600 "$APP/secret.key"

  step "Create a running container with a secret-file bind, and back it up"
  docker run -d --name "$TARGET" -v "$APP/secret.key":/run/secrets/app.key:ro alpine sleep 600 >/dev/null
  local CID BID
  CID="$(find_container "$TARGET")"
  BID="$(backup_and_verify "$CID" "$TARGET")"
  echo "  backup id: $BID"

  step "Redeploy it with the secret moved into a secrets folder, and the file there damaged"
  docker rm -f "$TARGET" >/dev/null
  mkdir -p "$APP/secrets"
  mv "$APP/secret.key" "$APP/secrets/secret.key"
  printf 'damaged' > "$APP/secrets/secret.key"
  docker run -d --name "$TARGET" -v "$APP/secrets/secret.key":/run/secrets/app.key:ro alpine sleep 600 >/dev/null
  CID="$(find_container "$TARGET")"

  step "Restore IN PLACE into the redeployed container"
  curl -fsS "${auth[@]}" -X POST "$BASE/api/backups/$BID/restore" \
    -d "{\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"database\":false,\"snapshot\":true,\"confirm\":true}" >/dev/null

  step "Wait for the restore to finish"
  local RLOG="" i finished=""
  for i in $(seq 1 100); do
    RLOG="$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID/log" || true)"
    case "$RLOG" in
      *"Restored container is healthy"*) finished=1; break ;;
      *"Restore failed"*|*"Restore refused"*|*"rolling back"*|*"did not become healthy"*)
        printf '%s\n' "$RLOG" | python3 -c "import sys,json;print(chr(10).join('    '+l['level']+' '+l['msg'] for l in json.load(sys.stdin).get('lines',[])[-25:]))" >&2
        fail "the in-place restore did not succeed" ;;
    esac
    echo "  [$i] restoring"
    sleep 3
  done
  [ -n "$finished" ] || fail "the restore did not finish in time"

  step "Assert the secret landed where the container reads it, and nowhere else"
  [ "$(cat "$APP/secrets/secret.key")" = "$KEY_CONTENT" ] || fail "the file the container mounts was not restored: $(cat "$APP/secrets/secret.key")"
  [ ! -e "$APP/secret.key" ] || fail "the backup's old path was written instead"
  [ "$(docker exec "$TARGET" cat /run/secrets/app.key)" = "$KEY_CONTENT" ] || fail "the running container does not see the restored secret"
  printf '\033[1;32mE2E PASSED (moved-bind): a moved secret-file bind was restored where the container mounts it now, and its old path was left alone.\033[0m\n'
}

# ── case: stack-folder ───────────────────────────────────────────────────────

case_stack_folder() {
  HOSTDIR="$(mktemp -d /tmp/dback-e2e-stack-XXXXXX)"
  local PROJ="dback-e2e-stack-$SUFFIX" NET="dback-e2e-shared-$SUFFIX"
  local DIR="$HOSTDIR/$PROJ"
  EXTRA_PROJECTS+=("$PROJ")
  EXTRA_NETWORKS+=("$NET")
  local compose_in_dir=(docker compose -p "$PROJ" --project-directory "$DIR" -f "$DIR/docker-compose.yml")

  step "Stand up a Compose project: shared network, named volume, a literal \$, an exported .env"
  mkdir -p "$DIR/config"
  printf 'setting=%s\n' "$SUFFIX" > "$DIR/config/app.ini"
  cat > "$DIR/docker-compose.yml" <<EOF
# Only the operator's own file has this comment.
services:
  app:
    image: alpine
    command: ["sleep", "600"]
    env_file: .env
    environment:
      TOKEN: \${TOKEN}
      WEBHOOK_TOKEN: runtime-only-$SUFFIX
      HASH: "\$\$apr1\$\$e2e"
    volumes:
      - data:/data
      - ./config:/config
    networks: [shared, default]
volumes:
  data:
networks:
  shared:
    external: true
    name: $NET
EOF
  printf 'export TOKEN=token-%s\n' "$SUFFIX" > "$DIR/.env"
  mkdir -p "$DIR/scripts" "$DIR/node_modules/pkg"
  printf '#!/bin/sh\necho nightly %s\n' "$SUFFIX" > "$DIR/scripts/nightly.sh"
  chmod 755 "$DIR/scripts/nightly.sh"
  printf 'How this stack is run.\n' > "$DIR/README.md"
  printf 'rebuilt by npm\n' > "$DIR/node_modules/pkg/index.js"
  printf 'noise\n' > "$DIR/debug.log"
  printf '*.log\n' > "$DIR/.dockbackignore"
  cp "$DIR/docker-compose.yml" "$HOSTDIR/original-compose.yml"
  cp "$DIR/.env" "$HOSTDIR/original.env"
  docker network create "$NET" >/dev/null
  "${compose_in_dir[@]}" up -d --quiet-pull >/dev/null 2>&1 || fail "the test stack did not come up"

  step "Back it up"
  local CID BID BEFORE
  CID="$(find_container "$PROJ-app-1")"
  BID="$(backup_and_verify "$CID" "$PROJ-app-1")"
  echo "  backup id: $BID"
  BEFORE="$(docker ps -q --no-trunc --filter "label=com.docker.compose.project=$PROJ")"

  step "Download the whole stack in one file (step 25)"
  local TICKET ZIP="$HOSTDIR/stack.zip"
  TICKET="$(curl -fsS "${auth[@]}" -X POST "$BASE/api/nodes/local/stacks/$PROJ/export-grant" \
    -d "{\"password\":\"$DOCKBACK_ADMIN_PASSWORD\"}" | jget 'd["ticket"]')"
  [ -n "$TICKET" ] || fail "no download ticket for the stack"
  curl -fsS -b "$JAR" -o "$ZIP" "$BASE/api/nodes/local/stacks/$PROJ/download?ticket=$TICKET" || fail "the stack download failed"
  python3 -c '
import io, sys, tarfile, zipfile
z = zipfile.ZipFile(sys.argv[1])
names = z.namelist()
assert len(names) == 1 and names[0].startswith("app-") and names[0].endswith(".tar"), names
inner = tarfile.open(fileobj=io.BytesIO(z.read(names[0])))
members = inner.getnames()
assert "config/inspect.json" in members, members
assert "config/project-folder.tar" in members, members
print("  one zip: %s, holding the decrypted backup with its project folder" % names[0])
' "$ZIP" || fail "the stack download is not one zip of the decrypted backups"
  curl -fsS -b "$JAR" -o /dev/null "$BASE/api/nodes/local/stacks/$PROJ/download?ticket=$TICKET" && fail "a download ticket must work once"

  step "The disaster: delete the stack folder while the stack keeps running"
  rm -rf "$DIR"
  [ ! -e "$DIR" ] || fail "could not delete the stack folder"

  step "Restore the stack with the stack folder rebuilt"
  curl -fsS "${auth[@]}" -X POST "$BASE/api/nodes/local/stacks/$PROJ/restore?reconstruct_host=true" >/dev/null

  step "Wait for the stack restore to finish"
  local SLOG="" i finished=""
  for i in $(seq 1 100); do
    SLOG="$(curl -fsS -b "$JAR" "$BASE/api/backups/stack:$PROJ/log" || true)"
    case "$SLOG" in
      *"restored — all"*) finished=1; break ;;
      *'"level":"ERR"'*|*"Stack restore CANCELED"*|*"What happened to each service"*)
        printf '%s\n' "$SLOG" | python3 -c "import sys,json;print(chr(10).join('    '+l['level']+' '+l['msg'] for l in json.load(sys.stdin).get('lines',[])[-30:]))" >&2
        fail "the stack restore did not succeed" ;;
    esac
    echo "  [$i] restoring"
    sleep 3
  done
  [ -n "$finished" ] || fail "the stack restore did not finish in time"
  printf '%s\n' "$SLOG" | python3 -c "import sys,json;print(chr(10).join('    '+l['msg'] for l in json.load(sys.stdin).get('lines',[]) if 'compose' in l['msg'] or '.env' in l['msg']))"

  step "Assert your own compose file and .env are the files Compose runs"
  cmp -s "$HOSTDIR/original-compose.yml" "$DIR/docker-compose.yml" || fail "docker-compose.yml is not the operator's own file"
  [ -f "$DIR/docker-compose.dockback.yml" ] || fail "the reconstruction is not beside it as docker-compose.dockback.yml"
  cmp -s "$DIR/.env" "$HOSTDIR/original.env" || fail "generated values changed the project's .env"
  [ "$(stat -c %a "$DIR/docker-compose.dockback.env")" = "600" ] || fail "the reconstruction's own environment must be private"
  grep -Fxq "WEBHOOK_TOKEN=runtime-only-$SUFFIX" "$DIR/docker-compose.dockback.env" || fail "the reconstructed environment lost a runtime-only value"
  [ "$(grep -c 'TOKEN=' "$DIR/.env")" = "1" ] || fail "the .env defines TOKEN more than once (the cloudflare duplicate)"
  [ "$(stat -c %a "$DIR/.env")" = "600" ] || fail "the .env is mode $(stat -c %a "$DIR/.env"), not 600"
  [ "$(tr -d '\n' < "$DIR/config/app.ini")" = "setting=$SUFFIX" ] || fail "the stack's config folder did not come back"

  step "Assert the project folder's other files came back, without its noise"
  [ -x "$DIR/scripts/nightly.sh" ] || fail "scripts/nightly.sh did not come back executable (the forgejo case)"
  grep -q "nightly $SUFFIX" "$DIR/scripts/nightly.sh" || fail "scripts/nightly.sh came back with the wrong content"
  [ -f "$DIR/README.md" ] || fail "README.md did not come back"
  [ ! -e "$DIR/node_modules" ] || fail "node_modules was captured, though it is rebuilt by a tool"
  [ ! -e "$DIR/debug.log" ] || fail "debug.log came back, though .dockbackignore leaves *.log out"

  step "Assert the reconstruction beside it is valid, joins what it shares, and keeps \$ literal"
  local RECON_JSON RECON_ERR
  RECON_ERR="$(mktemp)"
  RECON_JSON="$(docker compose -p "$PROJ" --project-directory "$DIR" --env-file "$DIR/docker-compose.dockback.env" -f "$DIR/docker-compose.dockback.yml" config --format json 2>"$RECON_ERR")" \
    || { cat "$RECON_ERR" >&2; rm -f "$RECON_ERR"; fail "the reconstruction is not a valid Compose file"; }
  if grep -q 'variable is not set' "$RECON_ERR"; then
    cat "$RECON_ERR" >&2; rm -f "$RECON_ERR"; fail "Compose interpolated a literal \$ in the reconstruction"
  fi
  rm -f "$RECON_ERR"
  python3 -c '
import json, sys
net, vol = sys.argv[1], sys.argv[2]
d = json.load(sys.stdin)
n = d.get("networks", {}).get(net, {})
assert n.get("external") is True and n.get("name") == net, "the shared network is re-declared: %s" % n
v = d.get("volumes", {}).get(vol, {})
assert v.get("external") is True and v.get("name") == vol, "the named volume is not declared: %s" % v
h = d["services"]["app"]["environment"]["HASH"]
assert h == "$$apr1$$e2e", "HASH reads %r" % h
print("  shared network external, named volume declared, $ kept literal")
' "$NET" "${PROJ}_data" <<<"$RECON_JSON" || fail "the reconstruction breaks a shared network, a volume or a \$ value"

  step "Assert \`docker compose up -d\` from the restored folder changes nothing"
  "${compose_in_dir[@]}" config -q || fail "the restored compose file is not valid"
  "${compose_in_dir[@]}" up -d >/dev/null 2>&1 || fail "docker compose up -d failed in the restored folder"
  [ "$(docker ps -q --no-trunc --filter "label=com.docker.compose.project=$PROJ")" = "$BEFORE" ] \
    || fail "docker compose up -d recreated the restored containers"
  case "$SLOG" in
    *"Checked with Docker Compose"*"docker-compose.yml is valid."*"Configuration hashes match for the services checked. Hash checks are advisory."*)
      echo "  the restore reported matching configuration hashes and the redeploy kept the container IDs" ;;
    *) fail "the restore did not check the written compose file with Docker Compose (step 15)" ;;
  esac

  printf '\033[1;32mE2E PASSED (stack-folder): the deleted folder came back with your own compose file and .env, and Compose found nothing to change.\033[0m\n'
}

# ── case: files-only ─────────────────────────────────────────────────────────

case_files_only() {
  HOSTDIR="$(mktemp -d /tmp/dback-e2e-files-XXXXXX)"
  local PROJ="dback-e2e-files-$SUFFIX"
  local DIR="$HOSTDIR/$PROJ"
  EXTRA_PROJECTS+=("$PROJ")
  local compose_in_dir=(docker compose -p "$PROJ" --project-directory "$DIR" -f "$DIR/docker-compose.yml")

  step "Stand up a Compose project with a secret-file bind, a data folder and project files"
  mkdir -p "$DIR/data" "$DIR/scripts"
  printf 'records-%s\n' "$SUFFIX" > "$DIR/data/records.db"
  printf 'key-%s' "$SUFFIX" > "$DIR/app.key"
  chmod 600 "$DIR/app.key"
  printf '#!/bin/sh\necho maintenance\n' > "$DIR/scripts/maintenance.sh"
  chmod 755 "$DIR/scripts/maintenance.sh"
  cat > "$DIR/docker-compose.yml" <<EOF
services:
  app:
    image: alpine
    command: ["sleep", "600"]
    volumes:
      - ./data:/data
      - ./app.key:/run/secrets/app.key:ro
EOF
  printf 'APP_MODE=production\n' > "$DIR/.env"
  "${compose_in_dir[@]}" up -d --quiet-pull >/dev/null 2>&1 || fail "the test stack did not come up"

  step "Back it up"
  local CID BID STARTED
  CID="$(find_container "$PROJ-app-1")"
  BID="$(backup_and_verify "$CID" "$PROJ-app-1")"
  echo "  backup id: $BID"
  STARTED="$(docker inspect -f '{{.State.StartedAt}}' "$PROJ-app-1")"

  step "The disaster: delete the stack folder while the stack keeps running"
  rm -rf "$DIR"

  step "Restore the stack's files only"
  curl -fsS "${auth[@]}" -X POST "$BASE/api/nodes/local/stacks/$PROJ/restore?files_only=true" >/dev/null

  step "Wait for the files-only restore to finish"
  local SLOG="" i finished=""
  for i in $(seq 1 60); do
    SLOG="$(curl -fsS -b "$JAR" "$BASE/api/backups/stack:$PROJ/log" || true)"
    case "$SLOG" in
      *"files restored — no service was stopped or changed"*) finished=1; break ;;
      *'"level":"ERR"'*)
        printf '%s\n' "$SLOG" | python3 -c "import sys,json;print(chr(10).join('    '+l['level']+' '+l['msg'] for l in json.load(sys.stdin).get('lines',[])[-30:]))" >&2
        fail "the files-only restore did not succeed" ;;
    esac
    echo "  [$i] restoring"
    sleep 3
  done
  [ -n "$finished" ] || fail "the files-only restore did not finish in time"

  step "Assert the files came back and nothing was touched"
  [ -f "$DIR/docker-compose.yml" ] || fail "the compose file did not come back"
  grep -q 'APP_MODE=production' "$DIR/.env" || fail "the .env did not come back"
  [ -x "$DIR/scripts/maintenance.sh" ] || fail "the project's script did not come back"
  [ -f "$DIR/app.key" ] || fail "the secret-file bind did not come back"
  [ "$(cat "$DIR/app.key")" = "key-$SUFFIX" ] || fail "the secret-file bind came back with the wrong content"
  [ "$(stat -c %a "$DIR/app.key")" = "600" ] || fail "the secret-file bind came back as mode $(stat -c %a "$DIR/app.key")"
  [ ! -e "$DIR/data/records.db" ] || fail "files-only restored data, which only a full restore may do"
  [ "$(docker inspect -f '{{.State.StartedAt}}' "$PROJ-app-1")" = "$STARTED" ] || fail "files-only restarted the container"
  case "$SLOG" in
    *"data folders are gone from the host"*) echo "  the missing data folder was named for a full restore" ;;
    *) fail "the missing data folder was not reported" ;;
  esac
  case "$SLOG" in
    *"Checked with Docker Compose"*"is valid."*"Configuration hashes match for the services checked. Hash checks are advisory."*) echo "  the restored compose file was checked with Docker Compose" ;;
    *) fail "the files-only restore did not check the compose file with Docker Compose" ;;
  esac

  step "Edit the compose file and .env, then restore the files only again"
  printf '# edited after the backup\n' >> "$DIR/docker-compose.yml"
  printf 'APP_MODE=staging\n' > "$DIR/.env"
  local compose_sum env_sum
  compose_sum="$(sha256sum < "$DIR/docker-compose.yml")"
  env_sum="$(sha256sum < "$DIR/.env")"
  files_only_rerun "$PROJ" "files restored — no service was stopped or changed"
  [ "$(sha256sum < "$DIR/docker-compose.yml")" = "$compose_sum" ] || fail "files-only replaced the edited compose file"
  [ "$(sha256sum < "$DIR/.env")" = "$env_sum" ] || fail "files-only replaced the edited .env"
  ! ls -A "$DIR" | grep -q 'pre-dockback-restore' || fail "files-only renamed an existing file aside: $(ls -A "$DIR" | tr '\n' ' ')"
  case "$SLOG" in
    *"kept exactly as they are"*) echo "  the edited files were kept, and the log says so" ;;
    *) fail "the log does not say the existing files were kept" ;;
  esac

  step "A stack folder that cannot be written fails the files-only restore"
  rm -rf "$DIR"
  : > "$DIR"
  files_only_rerun "$PROJ" "did not put back every file"
  rm -f "$DIR"
  echo "  the restore failed and named what it could not write"

  printf '\033[1;32mE2E PASSED (files-only): the files came back with the container never stopped, existing files were kept, a failed write failed the restore, and the missing data was named.\033[0m\n'
}

# files_only_rerun starts another files-only restore of a stack and waits until
# its log says want once more than it did before, leaving the log in SLOG. The
# stack's log is shared across runs, so earlier lines are counted out.
files_only_rerun() {
  local project="$1" want="$2" before i
  before="$(curl -fsS -b "$JAR" "$BASE/api/backups/stack:$project/log" | { grep -o "$want" || true; } | wc -l)"
  curl -fsS "${auth[@]}" -X POST "$BASE/api/nodes/local/stacks/$project/restore?files_only=true" >/dev/null
  for i in $(seq 1 60); do
    SLOG="$(curl -fsS -b "$JAR" "$BASE/api/backups/stack:$project/log" || true)"
    [ "$(printf '%s' "$SLOG" | { grep -o "$want" || true; } | wc -l)" -gt "$before" ] && return 0
    echo "  [$i] restoring"
    sleep 3
  done
  fail "the files-only restore never logged: $want"
}

# ── case: stack-selection ────────────────────────────────────────────────────

case_stack_selection() {
  HOSTDIR="$(mktemp -d /tmp/dback-e2e-select-XXXXXX)"
  local PROJ="dback-e2e-select-$SUFFIX"
  local DIR="$HOSTDIR/$PROJ"
  local KEPT="$PROJ-kept-1" LEFT_OUT="$PROJ-left-out-1"
  local ORIGINAL="original-$SUFFIX" TAMPERED="tampered-$SUFFIX" DEST_NAME="e2e-offsite"
  EXTRA_PROJECTS+=("$PROJ")
  local compose_in_dir=(docker compose -p "$PROJ" --project-directory "$DIR" -f "$DIR/docker-compose.yml")
  marker() { docker exec "$1" cat /data/marker | tr -d '[:space:]'; }
  write_markers() {
    local c
    for c in "$KEPT" "$LEFT_OUT"; do docker exec "$c" sh -c "echo '$1' > /data/marker"; done
  }
  # wait_for_stack_restores <count> — until that many restores of the stack finished.
  wait_for_stack_restores() {
    local i
    for i in $(seq 1 100); do
      SLOG="$(curl -fsS -b "$JAR" "$BASE/api/backups/stack:$PROJ/log" || true)"
      case "$SLOG" in
        *'"level":"ERR"'*|*"Stack restore CANCELED"*|*"What happened to each service"*)
          printf '%s\n' "$SLOG" | python3 -c "import sys,json;print(chr(10).join('    '+l['level']+' '+l['msg'] for l in json.load(sys.stdin).get('lines',[])[-30:]))" >&2
          fail "the stack restore did not succeed" ;;
      esac
      [ "$(printf '%s' "$SLOG" | jget 'sum("restored — all" in l["msg"] for l in d.get("lines",[]))')" = "$1" ] && return 0
      echo "  [$i] restoring"
      sleep 3
    done
    fail "the stack restore did not finish in time"
  }

  step "Stand up a two-service Compose project, each service with its own volume"
  mkdir -p "$DIR"
  cat > "$DIR/docker-compose.yml" <<EOF
services:
  kept:
    image: alpine
    command: ["sleep", "600"]
    volumes:
      - kept-data:/data
  left-out:
    image: alpine
    command: ["sleep", "600"]
    volumes:
      - left-out-data:/data
volumes:
  kept-data:
  left-out-data:
EOF
  "${compose_in_dir[@]}" up -d --quiet-pull >/dev/null 2>&1 || fail "the test stack did not come up"
  write_markers "$ORIGINAL"

  step "Add a second copy for the restore to read from"
  local DEST_ID
  DEST_ID="$(curl -fsS "${auth[@]}" -X POST "$BASE/api/destinations" \
    -d "{\"name\":\"$DEST_NAME\",\"type\":\"local\",\"config\":{\"path\":\"/app/backups/$DEST_NAME\"}}" | jget 'd["id"]')"
  [ -n "$DEST_ID" ] || fail "could not add the destination"

  step "Back up both services to it"
  local KEPT_BID LEFT_OUT_BID
  KEPT_BID="$(backup_and_verify "$(find_container "$KEPT")" "$KEPT" "$DEST_ID")"
  LEFT_OUT_BID="$(backup_and_verify "$(find_container "$LEFT_OUT")" "$LEFT_OUT" "$DEST_ID")"
  echo "  backup ids: $KEPT_BID $LEFT_OUT_BID"

  step "Assert the plan offers that copy for both services"
  local OFFERED="" i
  for i in $(seq 1 30); do
    OFFERED="$(curl -fsS -b "$JAR" "$BASE/api/nodes/local/stacks/$PROJ/restore-plan" \
      | jget '[c["services"] for c in d.get("source_copies") or [] if c["id"]=="'"$DEST_ID"'"]')"
    [ "$OFFERED" = "[2]" ] && break
    [ "$i" = 30 ] && fail "the plan does not offer the copy for both services (got $OFFERED)"
    sleep 2
  done

  step "The damage: both services' data changes"
  write_markers "$TAMPERED"
  local LEFT_OUT_ID LEFT_OUT_STARTED
  LEFT_OUT_ID="$(docker inspect -f '{{.Id}}' "$LEFT_OUT")"
  LEFT_OUT_STARTED="$(docker inspect -f '{{.State.StartedAt}}' "$LEFT_OUT")"

  # No safety snapshot: it would be the service's newest backup for the second
  # restore below, which has to read this same backup again.
  local RESTORE_URL="$BASE/api/nodes/local/stacks/$PROJ/restore?service=kept&source=$DEST_ID&snapshot=false"

  step "Restore one service, from the chosen copy"
  curl -fsS "${auth[@]}" -X POST "$RESTORE_URL" >/dev/null
  local SLOG=""
  wait_for_stack_restores 1

  step "Assert only the named service changed"
  [ "$(marker "$KEPT")" = "$ORIGINAL" ] || fail "the named service did not get its data back (got '$(marker "$KEPT")')"
  [ "$(marker "$LEFT_OUT")" = "$TAMPERED" ] || fail "the service left out was overwritten"
  [ "$(docker inspect -f '{{.Id}}' "$LEFT_OUT")" = "$LEFT_OUT_ID" ] || fail "the service left out was recreated"
  [ "$(docker inspect -f '{{.State.StartedAt}}' "$LEFT_OUT")" = "$LEFT_OUT_STARTED" ] || fail "the service left out was restarted"
  case "$SLOG" in
    *"Restoring 1 of the stack's services"*) echo "  the run says it covered one service" ;;
    *) fail "the run log does not say the restore was narrowed" ;;
  esac

  step "Assert the named service was read from the chosen copy alone"
  local RESTORE_LOG
  RESTORE_LOG="$(curl -fsS -b "$JAR" "$BASE/api/backups/$KEPT_BID/log" || true)"
  case "$RESTORE_LOG" in
    *"Restoring from local"*) fail "the chosen copy was not the only one read: the local copy was too" ;;
    *"Restoring from $DEST_NAME (dest)"*) echo "  read from $DEST_NAME" ;;
    *) fail "the log does not name the copy the service was read from" ;;
  esac
  case "$SLOG" in
    *"no readable copy on the chosen source"*) fail "the console warned of a fallback that did not happen" ;;
  esac

  step "Corrupt the chosen copy: the restore must still work, and say it fell back"
  local KEPT_KEY
  KEPT_KEY="$(curl -fsS -b "$JAR" "$BASE/api/backups/$KEPT_BID" | jget 'd["storage_key"]')"
  docker run --rm -v "${PROJECT}_e2e-backups":/b alpine sh -c "printf corrupted >> '/b/$DEST_NAME/$KEPT_KEY'" \
    || fail "could not corrupt the chosen copy"
  write_markers "$TAMPERED"
  curl -fsS "${auth[@]}" -X POST "$RESTORE_URL" >/dev/null
  wait_for_stack_restores 2
  [ "$(marker "$KEPT")" = "$ORIGINAL" ] || fail "the restore did not fall back to a good copy (got '$(marker "$KEPT")')"
  case "$SLOG" in
    *"$KEPT: no readable copy on the chosen source — restoring from local (local) instead"*) echo "  the console says it fell back" ;;
    *) fail "the restore read another copy than the chosen one without saying so" ;;
  esac

  step "A name the stack does not have is refused, and nothing is touched"
  write_markers "$TAMPERED"
  local KEPT_STARTED refused=""
  KEPT_STARTED="$(docker inspect -f '{{.State.StartedAt}}' "$KEPT")"
  # The finished run's lock is released just after its last log line.
  for i in $(seq 1 10); do
    curl -fsS "${auth[@]}" -X POST "$BASE/api/nodes/local/stacks/$PROJ/restore?service=ghost" >/dev/null 2>&1 && break
    [ "$i" = 10 ] && fail "the stack stayed locked after the restore finished"
    sleep 1
  done
  for i in $(seq 1 20); do
    case "$(curl -fsS -b "$JAR" "$BASE/api/backups/stack:$PROJ/log" || true)" in
      *"no service named ghost"*) refused=1; break ;;
    esac
    sleep 1
  done
  [ -n "$refused" ] || fail "an unknown service was not refused"
  [ "$(marker "$KEPT")" = "$TAMPERED" ] || fail "a refused restore changed the data"
  [ "$(marker "$LEFT_OUT")" = "$TAMPERED" ] || fail "a refused restore changed the data"
  [ "$(docker inspect -f '{{.State.StartedAt}}' "$KEPT")" = "$KEPT_STARTED" ] || fail "a refused restore restarted a service"
  [ "$(docker inspect -f '{{.State.StartedAt}}' "$LEFT_OUT")" = "$LEFT_OUT_STARTED" ] || fail "a refused restore restarted a service"

  printf '\033[1;32mE2E PASSED (stack-selection): the named service came back from the chosen copy, and the other was never touched.\033[0m\n'
}

# ── case: clone-ownership ────────────────────────────────────────────────────

case_clone_ownership() {
  local SENTINEL_NAME="$TARGET-sentinel" STANDBY_NEIGHBOUR="$TARGET-standby"
  local COPY="$TARGET-copy" SECOND_NODE="e2e-second-node"
  EXTRA_CONTAINERS+=("$SENTINEL_NAME" "$STANDBY_NEIGHBOUR" "$COPY")
  # state <container> — everything a copy or a rehearsal must leave alone.
  state() { docker inspect -f '{{.Id}} {{.State.Running}} {{.State.StartedAt}}' "$1"; docker exec "$1" cat /marker; }

  step "Create a target to back up, and two unrelated containers"
  docker run -d --name "$TARGET" -e APP_MARKER="$SENTINEL" alpine sleep 600 >/dev/null
  local c
  for c in "$SENTINEL_NAME" "$STANDBY_NEIGHBOUR"; do
    docker run -d --name "$c" alpine sh -c "echo '$SENTINEL' > /marker; exec sleep 600" >/dev/null
  done
  local CID BID SENTINEL_BEFORE NEIGHBOUR_BEFORE i
  CID="$(find_container "$TARGET")"
  BID="$(backup_and_verify "$CID" "$TARGET")"
  for i in $(seq 1 10); do
    SENTINEL_BEFORE="$(state "$SENTINEL_NAME" 2>/dev/null || true)"
    case "$SENTINEL_BEFORE" in *"$SENTINEL"*) break ;; esac
    sleep 1
  done
  NEIGHBOUR_BEFORE="$(state "$STANDBY_NEIGHBOUR")"

  # copy_status <name> <recreate> — the HTTP status of a restore-as-a-copy request.
  copy_status() {
    curl -s -o /dev/null -w '%{http_code}' "${auth[@]}" -X POST "$BASE/api/backups/$BID/restore" \
      -d "{\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"confirm\":true,\"as_name\":\"$1\",\"isolated\":true,\"recreate\":$2}"
  }

  step "A copy under a name in use is refused, with or without recreate"
  [ "$(copy_status "$SENTINEL_NAME" false)" = "409" ] || fail "a copy under a name in use was not refused"
  [ "$(copy_status "$SENTINEL_NAME" true)" = "409" ] || fail "a recreating copy under a name in use was not refused"
  [ "$(state "$SENTINEL_NAME")" = "$SENTINEL_BEFORE" ] || fail "the container holding the name changed"

  step "A copy that is not isolated is refused"
  [ "$(curl -s -o /dev/null -w '%{http_code}' "${auth[@]}" -X POST "$BASE/api/backups/$BID/restore" \
    -d "{\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"confirm\":true,\"as_name\":\"$COPY\"}")" = "400" ] \
    || fail "a copy that is not isolated was not refused"

  step "A free name still works"
  [ "$(copy_status "$COPY" false)" = "202" ] || fail "a copy under a free name was not accepted"
  for i in $(seq 1 40); do
    [ "$(docker inspect -f '{{.State.Running}}' "$COPY" 2>/dev/null || true)" = "true" ] && break
    [ "$i" = 40 ] && fail "the copy never came up"
    sleep 3
  done
  echo "  copy is up beside the original"

  step "Rehearse standby onto a second node, beside a container called <target>-standby"
  local SECOND_ID
  SECOND_ID="$(curl -fsS "${auth[@]}" -X POST "$BASE/api/nodes" \
    -d "{\"name\":\"$SECOND_NODE\",\"transport\":\"tcp-proxy\",\"address\":\"tcp://socket-proxy:2375\"}" | jget 'd["id"]')"
  [ -n "$SECOND_ID" ] || fail "could not add the second node"
  curl -fsS "${auth[@]}" -X PUT "$BASE/api/nodes/local/containers/$CID/standby" \
    -d "{\"standby_node\":\"$SECOND_ID\",\"interval_days\":30}" >/dev/null
  curl -fsS "${auth[@]}" -X POST "$BASE/api/nodes/local/containers/$CID/standby/run" >/dev/null
  local RESULT=""
  for i in $(seq 1 60); do
    RESULT="$(curl -fsS -b "$JAR" "$BASE/api/nodes/local/containers/$CID/standby" || true)"
    # A rehearsal that has not run yet also reads last_ok false; last_run says it ran.
    case "$RESULT" in
      *'"last_run":0'*|*'"last_run":null'*) ;;
      *'"last_ok":true'*) break ;;
      *'"last_ok":false'*) fail "the standby rehearsal failed: $RESULT" ;;
    esac
    [ "$i" = 60 ] && fail "the standby rehearsal did not finish: $RESULT"
    sleep 3
  done
  echo "  rehearsal passed"

  step "Assert the neighbour is unchanged and the rehearsal left nothing"
  [ "$(state "$STANDBY_NEIGHBOUR")" = "$NEIGHBOUR_BEFORE" ] || fail "the rehearsal touched a container it did not create"
  [ -z "$(docker ps -a --format '{{.Names}}' | grep -F "$STANDBY_NEIGHBOUR-" || true)" ] || fail "the rehearsal left its clone behind"
  [ "$(state "$SENTINEL_NAME")" = "$SENTINEL_BEFORE" ] || fail "the container holding the name changed"

  printf '\033[1;32mE2E PASSED (clone-ownership): copies and rehearsals created their own containers and touched nothing else.\033[0m\n'
}

# ── case: clone-sandbox ──────────────────────────────────────────────────────

case_clone_sandbox() {
  local COPY="$TARGET-copy" LISTENER="$TARGET-listener" PG="$TARGET-pg" PG_COPY="$TARGET-pg-copy"
  EXTRA_CONTAINERS+=("$COPY" "$LISTENER" "$PG" "$PG_COPY")

  # copy_of <backup-id> <container-id> <name> — request a copy, wait until it runs.
  copy_of() {
    curl -fsS "${auth[@]}" -X POST "$BASE/api/backups/$1/restore" \
      -d "{\"node_id\":\"local\",\"target_id\":\"$2\",\"volumes\":true,\"database\":true,\"confirm\":true,\"as_name\":\"$3\",\"isolated\":true}" >/dev/null
    local i
    for i in $(seq 1 40); do
      [ "$(docker inspect -f '{{.State.Running}}' "$3" 2>/dev/null || true)" = "true" ] && return 0
      sleep 3
    done
    fail "the copy $3 never came up"
  }

  step "Back up a source holding a device, an extra capability and the host's PID namespace"
  docker run -d --name "$TARGET" --cap-add NET_ADMIN --pid host \
    --device /dev/null:/dev/sentinel-device alpine sleep 600 >/dev/null
  local CID BID
  CID="$(find_container "$TARGET")"
  BID="$(backup_and_verify "$CID" "$TARGET")"

  step "Start a listener the source's bridge can reach"
  docker run -d --name "$LISTENER" alpine sh -c 'while true; do echo reached | nc -l -p 8080; done' >/dev/null
  local LISTENER_IP
  LISTENER_IP="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$LISTENER")"

  step "Bring up a copy"
  copy_of "$BID" "$CID" "$COPY"

  step "Assert the copy has none of it"
  [ "$(docker inspect -f '{{.HostConfig.NetworkMode}}' "$COPY")" = "none" ] || fail "the copy has a network"
  [ "$(docker inspect -f '{{len .HostConfig.CapAdd}} {{len .HostConfig.Devices}} {{.HostConfig.PidMode}}' "$COPY")" = "0 0 " ] \
    || fail "the copy kept a host power: $(docker inspect -f '{{.HostConfig.CapAdd}} {{.HostConfig.Devices}} {{.HostConfig.PidMode}}' "$COPY")"
  docker exec "$COPY" test ! -e /dev/sentinel-device || fail "the copy has the source's device"
  docker exec "$COPY" nc -w 2 "$LISTENER_IP" 8080 >/dev/null 2>&1 && fail "the copy reached a listener on the bridge"
  docker exec "$COPY" nc -w 2 1.1.1.1 53 </dev/null >/dev/null 2>&1 && fail "the copy reached the internet"
  [ "$(docker exec "$TARGET" nc -w 2 "$LISTENER_IP" 8080 2>/dev/null | tr -d '[:space:]')" = "reached" ] \
    || fail "the source cannot reach the listener either, so this proved nothing"
  echo "  no network, no device, no capability, no host namespace"

  step "Assert the log names what the copy lost"
  case "$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID/log" || true)" in
    *"capabilities NET_ADMIN"*"device /dev/null"*"shared PID namespace"*) echo "  named" ;;
    *) fail "the log does not name what the sandbox removed" ;;
  esac

  step "The documented way out: an operator can still put a copy on a network"
  docker network disconnect none "$COPY" || fail "could not take the copy off 'none'"
  docker network connect bridge "$COPY" || fail "could not attach the copy to a network"
  [ "$(docker exec "$COPY" nc -w 2 "$LISTENER_IP" 8080 2>/dev/null | tr -d '[:space:]')" = "reached" ] || fail "the attached copy cannot reach the listener"

  step "A database copy still gets its data back with no network"
  docker run -d --name "$PG" -e POSTGRES_PASSWORD=e2e postgres:16-alpine >/dev/null
  # Retried, not gated on pg_isready: the image's init server answers it too, and
  # then shuts down under the first connection.
  local i
  for i in $(seq 1 60); do
    docker exec "$PG" psql -U postgres -q -c "create table marker(v text); insert into marker values ('$SENTINEL');" >/dev/null 2>&1 && break
    [ "$i" = 60 ] && fail "seeding failed"
    sleep 1
  done
  local PG_CID PG_BID
  PG_CID="$(find_container "$PG")"
  PG_BID="$(backup_and_verify "$PG_CID" "$PG")"
  copy_of "$PG_BID" "$PG_CID" "$PG_COPY"
  for i in $(seq 1 40); do
    [ "$(docker exec "$PG_COPY" psql -U postgres -Atqc 'select v from marker' 2>/dev/null || true)" = "$SENTINEL" ] && break
    [ "$i" = 40 ] && fail "the database copy never got its data"
    sleep 3
  done
  [ "$(docker inspect -f '{{.HostConfig.NetworkMode}}' "$PG_COPY")" = "none" ] || fail "the database copy has a network"
  echo "  the database copy has its rows"

  printf '\033[1;32mE2E PASSED (clone-sandbox): copies came up with no network and no host powers, and a database copy still got its data.\033[0m\n'
}

# ── case: revert-rollback ────────────────────────────────────────────────────

case_revert_rollback() {
  local OLD_IMAGE="alpine:3.20" NEW_IMAGE="alpine:latest" HEALTH_TIMEOUT_SECONDS=30
  local OLD_MARKER="old-$SUFFIX" NEW_MARKER="new-$SUFFIX"
  docker volume create "$VOL" >/dev/null
  marker() { docker run --rm -v "$VOL":/d:ro alpine cat /d/marker | tr -d '[:space:]'; }
  image_of() { docker inspect -f '{{.Config.Image}}' "$TARGET"; }

  step "Back up the container on the older image, with a health check that always fails"
  docker run -d --name "$TARGET" -v "$VOL":/data --health-cmd false --health-interval 2s --health-retries 1 \
    "$OLD_IMAGE" sh -c "echo '$OLD_MARKER' > /data/marker; exec sleep 600" >/dev/null
  local BID
  BID="$(backup_and_verify "$(find_container "$TARGET")" "$TARGET")"

  step "Upgrade it: a newer image, no health check, newer data"
  docker rm -f "$TARGET" >/dev/null
  docker run -d --name "$TARGET" -v "$VOL":/data "$NEW_IMAGE" sh -c "echo '$NEW_MARKER' > /data/marker; exec sleep 600" >/dev/null
  local NEW_CID="" i
  for i in $(seq 1 30); do
    NEW_CID="$(curl -fsS -b "$JAR" "$BASE/api/nodes/local/containers?q=$TARGET&page_size=5" \
      | jget '[c["id"] for c in d["containers"] if c["image"]=="'"$NEW_IMAGE"'"][0] if [c for c in d["containers"] if c["image"]=="'"$NEW_IMAGE"'"] else ""' 2>/dev/null || true)"
    [ -n "$NEW_CID" ] && break
    sleep 2
  done
  [ -n "$NEW_CID" ] || fail "the upgraded container was not discovered"

  step "Shorten the health gate, then revert"
  curl -fsS "${auth[@]}" -X POST "$BASE/api/settings" -d "{\"restore.health_timeout_seconds\":\"$HEALTH_TIMEOUT_SECONDS\"}" >/dev/null \
    || fail "could not shorten the health gate"
  curl -fsS "${auth[@]}" -X POST "$BASE/api/backups/$BID/restore" \
    -d "{\"node_id\":\"local\",\"target_id\":\"$NEW_CID\",\"volumes\":true,\"database\":true,\"snapshot\":true,\"recreate\":true,\"confirm\":true}" >/dev/null

  step "Wait for the rollback"
  local RLOG="" rolled=""
  for i in $(seq 1 80); do
    RLOG="$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID/log" || true)"
    case "$RLOG" in
      *"Rolled back to the pre-restore snapshot"*) rolled=1; break ;;
      *"Rollback to the safety snapshot FAILED"*) fail "the rollback failed" ;;
    esac
    sleep 3
  done
  [ -n "$rolled" ] || fail "the restore never rolled back"

  step "Assert the image, the configuration and the data are what they were"
  [ "$(image_of)" = "$NEW_IMAGE" ] || fail "rolled back into the wrong image: $(image_of), with $NEW_IMAGE's data"
  [ "$(docker inspect -f '{{if .Config.Healthcheck}}{{.Config.Healthcheck.Test}}{{end}}' "$TARGET")" = "" ] || fail "the failed revert's health check survived the rollback"
  [ "$(marker)" = "$NEW_MARKER" ] || fail "the data is not what it was (got '$(marker)')"
  [ "$(docker inspect -f '{{.State.Running}}' "$TARGET")" = "true" ] || fail "the container is not running after the rollback"

  printf '\033[1;32mE2E PASSED (revert-rollback): the rollback brought back the image, configuration and data.\033[0m\n'
}

# ── case: shutdown-holds ─────────────────────────────────────────────────────

case_shutdown_holds() {
  local OPERATOR_PAUSED="$TARGET-operator" APP="$PROJECT-backup-app-1" LARGE_FILE_MB=400 i
  # Ninety seconds, looked at five times a second.
  local EXIT_WAIT_FIFTHS=450 EXIT_TOOK=""
  EXTRA_CONTAINERS+=("$OPERATOR_PAUSED")
  is_paused() { [ "$(docker inspect -f '{{.State.Paused}}' "$1")" = "true" ]; }

  # A file rewritten for as long as the container runs, so the copy made while it
  # is held takes long enough to stop DockBack during it.
  step "Create a container that keeps rewriting a large file, and one somebody else paused"
  docker volume create "$VOL" >/dev/null
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sh -c \
    "while true; do dd if=/dev/zero of=/data/large bs=1M count=$LARGE_FILE_MB 2>/dev/null; done" >/dev/null
  docker run -d --name "$OPERATOR_PAUSED" alpine sleep 600 >/dev/null
  docker pause "$OPERATOR_PAUSED" >/dev/null
  local CID
  CID="$(find_container "$TARGET")"

  # stop_during_hold <signal> — start a backup, wait for its pause, send the signal.
  stop_during_hold() {
    curl -fsS "${auth[@]}" -X POST "$BASE/api/backups" \
      -d "{\"node_id\":\"local\",\"container_id\":\"$CID\",\"compression\":\"balanced\",\"destinations\":[]}" >/dev/null
    for i in $(seq 1 1500); do
      is_paused "$TARGET" && break
      [ "$i" = 1500 ] && fail "the backup never paused the container"
      sleep 0.1
    done
    local sent
    sent="$(date +%s.%N)"
    docker kill -s "$1" "$APP" >/dev/null
    for i in $(seq 1 "$EXIT_WAIT_FIFTHS"); do
      if [ "$(docker inspect -f '{{.State.Running}}' "$APP")" = "false" ]; then
        # How long the exit took is what says whether Docker's default of ten
        # seconds between SIGTERM and SIGKILL would have cut this drain short.
        EXIT_TOOK="$(python3 -c 'import sys; print("%.1f" % (float(sys.argv[2]) - float(sys.argv[1])))' "$sent" "$(date +%s.%N)")"
        return 0
      fi
      sleep 0.2
    done
    fail "DockBack did not exit after $1"
  }

  step "SIGTERM during the hold: the container is released before DockBack exits"
  stop_during_hold TERM
  is_paused "$TARGET" && fail "DockBack exited on SIGTERM and left the container paused"
  [ "$(docker inspect -f '{{.State.ExitCode}}' "$APP")" = "0" ] || fail "a clean drain should exit 0, got $(docker inspect -f '{{.State.ExitCode}}' "$APP")"
  echo "  released, and DockBack exited cleanly, ${EXIT_TOOK}s after SIGTERM"

  step "Bring DockBack back; the interrupted backup runs again and pauses again"
  docker start "$APP" >/dev/null
  log_in
  for i in $(seq 1 1500); do
    is_paused "$TARGET" && break
    sleep 0.1
  done
  for i in $(seq 1 300); do
    is_paused "$TARGET" || break
    sleep 1
  done
  is_paused "$TARGET" && fail "the re-run backup never let the container go"
  # Released is not finished: a backup requested before it finishes would join it.
  for i in $(seq 1 120); do
    [ "$(curl -fsS -b "$JAR" "$BASE/api/backups?node_id=local&page_size=5" | jget 'sum(b["status"]=="running" for b in d["items"])')" = "0" ] && break
    [ "$i" = 120 ] && fail "the re-run backup never finished"
    sleep 2
  done
  sleep 3

  step "SIGKILL during the hold: nothing can release it until DockBack is back"
  stop_during_hold KILL
  is_paused "$TARGET" || fail "the container was not left paused, so this proves nothing"
  docker start "$APP" >/dev/null
  log_in
  for i in $(seq 1 30); do
    is_paused "$TARGET" || break
    sleep 1
  done
  is_paused "$TARGET" && fail "the restarted DockBack did not release the hold it owned"
  echo "  released by the restarted instance"

  step "Assert the container somebody else paused is still paused"
  is_paused "$OPERATOR_PAUSED" || fail "DockBack unpaused a container it did not pause"

  printf '\033[1;32mE2E PASSED (shutdown-holds): holds were released on SIGTERM and after SIGKILL, and only those.\033[0m\n'
}

# ── case: hook-cleanup ───────────────────────────────────────────────────────

case_hook_cleanup() {
  local APP="$PROJECT-backup-app-1" HOOK_LOG="/tmp/hooks.log" i
  docker run -d --name "$TARGET" alpine sleep 900 >/dev/null
  local CID
  CID="$(find_container "$TARGET")"
  # set_hooks <pre-line> — the post-hook is always the same line.
  set_hooks() {
    curl -fsS "${auth[@]}" -X PUT "$BASE/api/nodes/local/containers/$CID/hooks" \
      -d "{\"pre\":[\"$1\"],\"post\":[\"echo off >> $HOOK_LOG\"],$CONFIRM_PASSWORD}" >/dev/null
    docker exec "$TARGET" sh -c ": > $HOOK_LOG"
  }
  hook_log() { docker exec "$TARGET" cat "$HOOK_LOG" | tr '\n' ' '; }
  start_backup() {
    curl -fsS "${auth[@]}" -X POST "$BASE/api/backups" \
      -d "{\"node_id\":\"local\",\"container_id\":\"$CID\",\"compression\":\"balanced\",\"destinations\":[]}" | jget 'd.get("backup_id") or d.get("id") or ""'
  }
  wait_for_hook_log() {
    for i in $(seq 1 60); do
      [ "$(hook_log)" = "$1" ] && return 0
      sleep 1
    done
    fail "$2 (hook log: '$(hook_log)')"
  }

  step "A pre-hook that changes state and then fails still gets its post-hook"
  set_hooks "echo on >> $HOOK_LOG; exit 1"
  start_backup >/dev/null
  wait_for_hook_log "on off " "the post-hook did not run after a failed pre-hook"
  echo "  undone"

  step "A good run ends its window before it compresses"
  set_hooks "echo on >> $HOOK_LOG"
  local BID
  BID="$(backup_and_verify "$CID" "$TARGET")"
  [ "$(hook_log)" = "on off " ] || fail "the hooks did not pair (hook log: '$(hook_log)')"
  curl -fsS -b "$JAR" "$BASE/api/backups/$BID/log" | python3 -c '
import json, sys
msgs = [l["msg"] for l in json.load(sys.stdin)["lines"]]
post = next(i for i, m in enumerate(msgs) if m.startswith("post-hook"))
tail = next(i for i, m in enumerate(msgs) if m.startswith("Compressing"))
assert post < tail, "the post-hook ran at line %d, after compression began at line %d" % (post, tail)
print("  post-hook ran before compression")
' || fail "the window lasted into the upload"

  step "DockBack killed inside a window runs the post-hook when it returns"
  set_hooks "echo on >> $HOOK_LOG; sleep 300"
  start_backup >/dev/null
  wait_for_hook_log "on " "the pre-hook never started"
  docker kill -s KILL "$APP" >/dev/null
  docker start "$APP" >/dev/null
  # The interrupted backup then runs again and opens a new window, so only the
  # start of the log is this one's.
  for i in $(seq 1 60); do
    case "$(hook_log)" in "on off "*) break ;; esac
    [ "$i" = 60 ] && fail "the restarted DockBack did not run the post-hook (hook log: '$(hook_log)')"
    sleep 1
  done

  printf '\033[1;32mE2E PASSED (hook-cleanup): every pre-hook got its post-hook once, before the upload and across a crash.\033[0m\n'
}

# ── case: hold-required ──────────────────────────────────────────────────────

case_hold_required() {
  local PROJ="dback-e2e-hold-$SUFFIX" i
  EXTRA_PROJECTS+=("$PROJ")
  docker volume create "$VOL" >/dev/null
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sh -c "echo x > /data/f; exec sleep 600" >/dev/null
  local CID STARTED
  CID="$(find_container "$TARGET")"
  STARTED="$(docker inspect -f '{{.State.StartedAt}}' "$TARGET")"

  # backup_with <pause-mode> — run a backup; print "<status>|<achieved>|<error>".
  backup_with() {
    local id="" status=""
    id="$(curl -fsS "${auth[@]}" -X POST "$BASE/api/backups" \
      -d "{\"node_id\":\"local\",\"container_id\":\"$CID\",\"compression\":\"balanced\",\"destinations\":[],\"pause_mode\":\"$1\"}" | jget 'd["backup_id"]')"
    for i in $(seq 1 60); do
      status="$(curl -fsS -b "$JAR" "$BASE/api/backups/$id" | jget 'd["status"]+"/"+d.get("verified","")')"
      case "$status" in failed/*|success/verified|success/failed) break ;; esac
      sleep 2
    done
    curl -fsS -b "$JAR" "$BASE/api/backups/$id" | python3 -c '
import json, sys
d = json.load(sys.stdin)
man = json.loads(d.get("manifest_json") or "{}")
print("|".join([d["status"], man.get("quiesce_achieved", ""), d.get("error", "")]))'
  }

  step "A backup that asked for a stop, which the proxy refuses, fails"
  local RESULT
  RESULT="$(backup_with stop)"
  echo "  $RESULT" | cut -c1-160
  case "$RESULT" in failed\|*) ;; *) fail "a backup succeeded without the stop it asked for: $RESULT" ;; esac
  case "$RESULT" in *"could not stop"*) ;; *) fail "the failure does not say what happened: $RESULT" ;; esac
  [ "$(docker inspect -f '{{.State.StartedAt}} {{.State.Running}}' "$TARGET")" = "$STARTED true" ] || fail "the container was disturbed"

  step "Pause and live modes still work, and say what they were"
  RESULT="$(backup_with pause)"
  case "$RESULT" in success\|pause\|*) echo "  pause: achieved pause" ;; *) fail "pause mode: $RESULT" ;; esac
  RESULT="$(backup_with none)"
  case "$RESULT" in success\|live\|*) echo "  none: recorded as live" ;; *) fail "live mode: $RESULT" ;; esac

  step "A stack whose stop is refused is not reported as one point in time"
  HOSTDIR="$(mktemp -d /tmp/dback-e2e-hold-XXXXXX)"
  cat > "$HOSTDIR/docker-compose.yml" <<EOF
services:
  one:
    image: alpine
    command: ["sleep", "600"]
    volumes: [one-data:/data]
  two:
    image: alpine
    command: ["sleep", "600"]
    volumes: [two-data:/data]
volumes:
  one-data:
  two-data:
EOF
  docker compose -p "$PROJ" --project-directory "$HOSTDIR" -f "$HOSTDIR/docker-compose.yml" up -d --quiet-pull >/dev/null 2>&1 || fail "the test stack did not come up"
  find_container "$PROJ-one-1" >/dev/null
  find_container "$PROJ-two-1" >/dev/null
  curl -fsS "${auth[@]}" -X POST "$BASE/api/nodes/local/stacks/$PROJ/backup" -d '{"consistent":true,"pause_mode":"stop"}' >/dev/null
  local SLOG="" finished=""
  for i in $(seq 1 60); do
    SLOG="$(curl -fsS -b "$JAR" "$BASE/api/backups/stack:$PROJ/log" || true)"
    case "$SLOG" in
      *"App-consistent snapshot complete"*) fail "the stack claimed one point in time without its holds" ;;
      *"App-consistent snapshot failed"*) finished=1; break ;;
    esac
    sleep 2
  done
  [ -n "$finished" ] || fail "the stack backup never finished"
  [ "$(curl -fsS -b "$JAR" "$BASE/api/nodes/local/stacks/$PROJ/groups" | jget 'sum(1 for g in (d or []) if g["complete"])')" = "0" ] \
    || fail "the group is offered as a complete snapshot"
  for s in one two; do
    [ "$(docker inspect -f '{{.State.Running}}' "$PROJ-$s-1")" = "true" ] || fail "service $s was left down"
  done
  echo "  failed, not offered as a snapshot, and both services still run"

  printf '\033[1;32mE2E PASSED (hold-required): a refused hold failed the backup instead of being called consistent.\033[0m\n'
}

# ── case: incremental-fidelity ───────────────────────────────────────────────

case_incremental_fidelity() {
  local i MARK_MTIME="202001010000.00"
  docker volume create "$VOL" >/dev/null
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sleep 900 >/dev/null
  # in_volume <script> — run a script against the volume, as root, from outside.
  in_volume() { docker exec "$TARGET" sh -c "cd /data && $1"; }
  # tree — everything a restore has to bring back, one sorted line per entry.
  tree() {
    in_volume 'find . -mindepth 1 -exec stat -c "%n|%F|%a|%u|%g|%s" {} + | sort; for f in chmodded rewritten link-target/child "newline
name"; do [ -e "$f" ] && echo "$f=$(cat "$f")"; done; [ -L link ] && readlink link; true'
  }

  in_volume 'echo a > chmodded; chmod 644 chmodded; echo a > chowned; echo one > rewritten; touch -t '"$MARK_MTIME"' rewritten
    ln -s old-target link; echo f > file-to-dir; mkdir dir-to-file; echo x > dir-to-file/inner; echo gone > deleted; mkdir emptied-dir
    mkdir dir-to-link link-target; echo old > dir-to-link/child; echo keep > link-target/child'
  local CID BID_FULL BID_DELTA
  CID="$(find_container "$TARGET")"

  step "Turn incremental on, and take the full baseline"
  curl -fsS "${auth[@]}" -X PUT "$BASE/api/nodes/local/containers/$CID/backup-options" \
    -d '{"incremental":true,"incremental_full_every":5,"compression":"balanced"}' >/dev/null \
    || fail "could not turn incremental on"
  BID_FULL="$(backup_and_verify "$CID" "$TARGET")"
  sleep 2

  step "Change everything a size and mtime cannot see"
  in_volume 'chmod 600 chmodded; chown 1234:1234 chowned; echo two > rewritten; touch -t '"$MARK_MTIME"' rewritten
    rm link; ln -s new-target link; rm file-to-dir; mkdir file-to-dir; echo y > file-to-dir/inner
    rm -r dir-to-file; echo z > dir-to-file; rm deleted; mkdir new-empty-dir; rmdir emptied-dir
    rm -r dir-to-link; ln -s link-target dir-to-link'
  local WANT
  WANT="$(tree)"

  step "Take the delta"
  # backup_and_verify reads the newest row of this target, which is this run's.
  BID_DELTA="$(backup_and_verify "$CID" "$TARGET")"
  [ "$BID_DELTA" != "$BID_FULL" ] || fail "no new backup was taken"
  curl -fsS -b "$JAR" "$BASE/api/backups/$BID_DELTA" | jget 'json.loads(d["manifest_json"]).get("incremental", False)' | grep -q True \
    || fail "the second backup was not a delta, so this proves nothing"

  step "Damage the volume, restore the delta, and compare"
  in_volume 'find . -mindepth 1 -delete'
  curl -fsS "${auth[@]}" -X POST "$BASE/api/backups/$BID_DELTA/restore" \
    -d "{\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"database\":false,\"confirm\":true}" >/dev/null
  for i in $(seq 1 60); do
    case "$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID_DELTA/log" || true)" in
      *"Restored container is healthy"*) break ;;
      *"Restore failed"*|*"Restore refused"*) fail "the restore failed" ;;
    esac
    [ "$i" = 60 ] && fail "the restore never finished"
    sleep 3
  done
  local GOT
  GOT="$(tree)"
  if [ "$GOT" != "$WANT" ]; then
    printf '  wanted:\n%s\n  got:\n%s\n' "$WANT" "$GOT" >&2
    fail "the restored tree is not what the delta captured"
  fi
  echo "  mode, owner, same-size write, link, empty directory, both type changes and the delete all came back"

  step "Rebuild the same tree from the archives alone, with the offline tool"
  local OFFLINE ARCHIVE
  HOSTDIR="$(mktemp -d /tmp/dback-e2e-offline-XXXXXX)"
  OFFLINE="$HOSTDIR"
  docker cp "$("${COMPOSE[@]}" ps -q backup-app):/app/backups" "$OFFLINE/backups" >/dev/null 2>&1 || fail "could not copy the archives out"
  ARCHIVE="$OFFLINE/backups/$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID_DELTA" | jget 'd["storage_key"]')"
  [ -f "$ARCHIVE" ] || fail "the delta's archive was not found at $ARCHIVE"
  python3 scripts/dockback-recover.py --key "$DOCKBACK_ENCRYPTION_KEY" --in "$ARCHIVE" \
    --apply-chain "$(dirname "$ARCHIVE")" --out "$OFFLINE/chain" >/dev/null || fail "--apply-chain failed"
  mkdir "$OFFLINE/chain/RESTORE_DIR"
  (cd "$OFFLINE/chain" && grep -E '^     (\(cd|tar) ' APPLY_ORDER.txt | sh) || fail "APPLY_ORDER.txt did not run"
  # Types, names and modes: only a root shell would bring the owners back.
  local OFFLINE_TREE
  OFFLINE_TREE="$(cd "$OFFLINE/chain/RESTORE_DIR/data" && find . -mindepth 1 -exec stat -c '%n|%F|%a' {} + | LC_ALL=C sort)"
  if [ "$OFFLINE_TREE" != "$(printf '%s\n' "$WANT" | grep '^\./' | cut -d'|' -f1-3 | LC_ALL=C sort)" ]; then
    printf '  got:\n%s\n' "$OFFLINE_TREE" >&2
    fail "the offline tree is not what the delta captured"
  fi
  [ "$(cat "$OFFLINE/chain/RESTORE_DIR/data/rewritten")" = two ] || fail "the offline tree has the old bytes"
  echo "  the offline tool rebuilt the same names, types and modes, and the same-size write"

  step "A name with a newline in it forces a true full, and comes back"
  in_volume 'printf nl > "$(printf "newline\nname")"'
  sleep 2
  local BID_NL
  BID_NL="$(backup_and_verify "$CID" "$TARGET")"
  curl -fsS -b "$JAR" "$BASE/api/backups/$BID_NL" | jget 'json.loads(d["manifest_json"]).get("incremental", False)' | grep -q False \
    || fail "a name a delta cannot carry must force a full"
  WANT="$(tree)"
  in_volume 'find . -mindepth 1 -delete'
  curl -fsS "${auth[@]}" -X POST "$BASE/api/backups/$BID_NL/restore" \
    -d "{\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"database\":false,\"confirm\":true}" >/dev/null
  for i in $(seq 1 60); do
    case "$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID_NL/log" || true)" in
      *"Restored container is healthy"*) break ;;
    esac
    [ "$i" = 60 ] && fail "the restore never finished"
    sleep 3
  done
  [ "$(tree)" = "$WANT" ] || fail "the newline-named file did not come back"

  printf '\033[1;32mE2E PASSED (incremental-fidelity): full then delta restored everything size and mtime cannot see.\033[0m\n'
}

# ── case: offsite-envelope ───────────────────────────────────────────────────

case_offsite_envelope() {
  local DEST_ROOT="/app/backups/e2e-offsite" APP_ID DEST_ID CID BID KEY i
  docker volume create "$VOL" >/dev/null
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sleep 900 >/dev/null
  docker exec "$TARGET" sh -c 'echo offsite-data > /data/file'
  APP_ID="$("${COMPOSE[@]}" ps -q backup-app)"
  HOSTDIR="$(mktemp -d /tmp/dback-e2e-offsite-XXXXXX)"
  # location_field <field> — this destination's entry on the backup, as the catalog has it.
  location_field() {
    curl -fsS -b "$JAR" "$BASE/api/backups/$BID" \
      | jget '[l for l in json.loads(d["locations"]) if l.get("dest_id")=="'"$DEST_ID"'"][0].get("'"$1"'","")'
  }
  # offline_open — try to open the destination's copy with nothing but its own files.
  offline_open() {
    rm -rf "$HOSTDIR/remote" "$HOSTDIR/opened.tar"
    docker cp "$APP_ID:$DEST_ROOT" "$HOSTDIR/remote" >/dev/null 2>&1 || fail "could not copy the destination's files out"
    python3 scripts/dockback-recover.py --key "$DOCKBACK_ENCRYPTION_KEY" --in "$HOSTDIR/remote/$KEY" \
      --out "$HOSTDIR/opened.tar" >/dev/null 2>&1
  }

  step "Back up to an offsite destination"
  DEST_ID="$(curl -fsS "${auth[@]}" -X POST "$BASE/api/destinations" \
    -d "{\"name\":\"e2e-offsite\",\"type\":\"local\",\"config\":{\"path\":\"$DEST_ROOT\"}}" | jget 'd["id"]')" \
    || fail "could not add the destination"
  CID="$(find_container "$TARGET")"
  BID="$(backup_and_verify "$CID" "$TARGET" "$DEST_ID")"
  KEY="$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID" | jget 'd["storage_key"]')"
  [ -z "$(location_field status)" ] || fail "the offsite copy should be good: $(location_field detail)"
  offline_open || fail "a complete offsite copy must open from its own files"
  tar -tf "$HOSTDIR/opened.tar" | grep -q '^manifest.json$' || fail "the opened copy holds no manifest"
  echo "  a complete copy opens from the destination's files alone"

  step "Lose the envelope, and show the copy can no longer stand alone"
  docker run --rm --volumes-from "$APP_ID" alpine sh -c "rm -f '$DEST_ROOT/$KEY'.manifest.json*"
  offline_open && fail "the test is void: the copy opened without its envelope"
  echo "  without its envelope the remote archive cannot be opened"

  step "A scrub of that copy finds it"
  curl -fsS "${auth[@]}" -X POST "$BASE/api/backups/$BID/verify" -d "{\"source\":\"$DEST_ID\"}" >/dev/null
  # One read, for status and reason together: the offsite drain may repair the copy
  # moments later, which is its job and is what the next step also accepts.
  local FOUND=""
  for i in $(seq 1 40); do
    FOUND="$(location_field status)|$(location_field detail)"
    case "$FOUND" in incomplete\|*envelope*) break ;; esac
    [ "$i" = 40 ] && fail "the scrub did not mark the copy incomplete and say why: $FOUND"
    sleep 1
  done
  echo "  the copy now reads: $FOUND"

  step "Send offsite repairs it without sending the archive again"
  local BEFORE AFTER
  BEFORE="$(docker run --rm --volumes-from "$APP_ID" alpine stat -c '%i %Y' "$DEST_ROOT/$KEY")"
  curl -fsS "${auth[@]}" -X POST "$BASE/api/backups/$BID/mirror" -d "{\"destinations\":[\"$DEST_ID\"]}" >/dev/null
  for i in $(seq 1 40); do
    [ -z "$(location_field status)" ] && break
    [ "$i" = 40 ] && fail "the repair did not finish: $(location_field detail)"
    sleep 1
  done
  AFTER="$(docker run --rm --volumes-from "$APP_ID" alpine stat -c '%i %Y' "$DEST_ROOT/$KEY")"
  [ "$BEFORE" = "$AFTER" ] || fail "the repair sent the archive again"

  step "The repaired copy opens from the destination's files alone"
  offline_open || fail "the repaired copy must open from its own files"
  tar -tf "$HOSTDIR/opened.tar" | grep -q '^volumes.tar$' || fail "the opened copy holds no volume payload"

  printf '\033[1;32mE2E PASSED (offsite-envelope): a copy that lost its envelope was found, repaired in place, and opened from its own files.\033[0m\n'
}

# ── case: delete-incomplete ──────────────────────────────────────────────────

case_delete_incomplete() {
  local DEST_ROOT="/app/backups/e2e-undeletable" APP_ID DEST_ID CID BID KEY COPY_DIR REPLY CODE
  docker volume create "$VOL" >/dev/null
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sleep 900 >/dev/null
  docker exec "$TARGET" sh -c 'echo delete-data > /data/file'
  APP_ID="$("${COMPOSE[@]}" ps -q backup-app)"
  # in_app_volumes <command> — run a root shell over the app's own volumes.
  in_app_volumes() { docker run --rm --volumes-from "$APP_ID" alpine sh -c "$1"; }
  # backup_field <python expression over d> — one field of the backup's catalog row.
  backup_field() { curl -fsS -b "$JAR" "$BASE/api/backups/$BID" | jget "$1"; }
  # delete_backup — ask for the delete and print the reply.
  delete_backup() { curl -fsS "${auth[@]}" -X DELETE "$BASE/api/backups/$BID"; }

  step "Back up to an offsite destination"
  DEST_ID="$(curl -fsS "${auth[@]}" -X POST "$BASE/api/destinations" \
    -d "{\"name\":\"e2e-undeletable\",\"type\":\"local\",\"config\":{\"path\":\"$DEST_ROOT\"}}" | jget 'd["id"]')" \
    || fail "could not add the destination"
  CID="$(find_container "$TARGET")"
  BID="$(backup_and_verify "$CID" "$TARGET" "$DEST_ID")"
  KEY="$(backup_field 'd["storage_key"]')"
  COPY_DIR="$(dirname "$DEST_ROOT/$KEY")"
  in_app_volumes "test -f '$DEST_ROOT/$KEY' && test -f '/app/backups/$KEY'" || fail "the backup should be stored locally and offsite"

  step "Make the offsite copy impossible to delete, then delete the backup"
  # The app does not run as root, so a root-owned folder it may only read refuses its unlink.
  in_app_volumes "chown root:root '$COPY_DIR' && chmod 555 '$COPY_DIR'"
  REPLY="$(delete_backup)"
  [ "$(printf '%s' "$REPLY" | jget 'd["status"]')" = "incomplete" ] || fail "the delete should answer incomplete: $REPLY"
  [ "$(printf '%s' "$REPLY" | jget 'd["kept"][0]["location"]')" = "e2e-undeletable" ] || fail "the reply should name the copy that is left: $REPLY"
  echo "  the delete answered: $REPLY"

  step "The backup stays listed, holding only what is left"
  [ "$(backup_field 'd["status"]')" = "deleting" ] || fail "the backup should be listed as being deleted"
  [ "$(backup_field 'len(json.loads(d["locations"]))')" = "1" ] || fail "only the copy that is left should be listed"
  [ "$(backup_field 'json.loads(d["locations"])[0].get("delete_outcome","")')" = "failed" ] || fail "the copy should say its delete failed"
  in_app_volumes "test ! -e '/app/backups/$KEY'" || fail "the local copy could be deleted, so it must be gone"
  in_app_volumes "test -f '$DEST_ROOT/$KEY' && test -f '$DEST_ROOT/$KEY.manifest.json'" || fail "the copy that stays must keep its archive and its manifest"

  step "It can no longer be restored"
  CODE="$(curl -sS -o /dev/null -w '%{http_code}' "${auth[@]}" -X POST "$BASE/api/backups/$BID/restore" \
    -d "{\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"confirm\":true}")"
  [ "$CODE" = "409" ] || fail "restoring a backup that is being deleted should be refused, got $CODE"

  step "Deleting it again while nothing changed leaves it listed"
  [ "$(delete_backup | jget 'd["status"]')" = "incomplete" ] || fail "a retry that cannot finish should still answer incomplete"

  step "Once the destination allows it, the same delete finishes"
  in_app_volumes "chown 65532:65532 '$COPY_DIR' && chmod 755 '$COPY_DIR'"
  [ "$(delete_backup | jget 'd["status"]')" = "deleted" ] || fail "the delete should finish once the copy can be removed"
  CODE="$(curl -sS -o /dev/null -w '%{http_code}' -b "$JAR" "$BASE/api/backups/$BID")"
  [ "$CODE" = "404" ] || fail "the backup should have left the catalog, got $CODE"
  in_app_volumes "test ! -e '$DEST_ROOT/$KEY' && test ! -e '$DEST_ROOT/$KEY.manifest.json'" || fail "the offsite copy and its manifest should be gone"

  printf '\033[1;32mE2E PASSED (delete-incomplete): a copy that could not be deleted kept its backup listed, and the delete finished when it could.\033[0m\n'
}

# ── case: password-gates ─────────────────────────────────────────────────────

case_password_gates() {
  local CID NODE CONTAINER REFUSED=401
  docker volume create "$VOL" >/dev/null
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sleep 900 >/dev/null
  CID="$(find_container "$TARGET")"
  NODE="$BASE/api/nodes/local"
  CONTAINER="$NODE/containers/$CID"
  # refused <what> <method> <url> <json> — the request must answer 401 on the session alone.
  refused() {
    local got
    got="$(curl -sS -o /dev/null -w '%{http_code}' "${auth[@]}" -X "$2" "$3" -d "$4")"
    [ "$got" = "$REFUSED" ] || fail "$1 answered $got with no password, want $REFUSED"
    echo "  refused: $1"
  }

  step "Commands for a container, with no password"
  refused "saving a hook" PUT "$CONTAINER/hooks" '{"pre":["id > /data/hook-proof"],"user":"0"}'
  refused "saving an export profile" PUT "$CONTAINER/export-profile" \
    '{"dir":"/data/export","export_cmd":"id > /data/profile-proof","import_cmd":"true","user":"0"}'
  refused "saving a preset that matches the image" POST "$BASE/api/export-presets" \
    '{"preset":{"name":"e2e","match":"alpine","dir":"/data/export","export_cmd":"mkdir -p /data/export && id > /data/preset-proof","import_cmd":"true","user":"0"}}'

  step "The helper image and ransomware protection, with no password"
  refused "changing the helper image" POST "$BASE/api/settings" '{"backup.sidecar_image":"example.test/helper:1"}'
  refused "re-pinning the helper image" POST "$NODE/sidecar/repin" '{}'
  refused "clearing a hold" POST "$CONTAINER/tripwire/clear" '{}'
  refused "switching the tripwire off" POST "$BASE/api/settings" '{"tripwire.enabled":"false"}'
  curl -fsS "${auth[@]}" -X PUT "$CONTAINER/restore-step-up" -d '{"require":true}' >/dev/null || fail "turning restore protection on must be free"
  refused "turning restore protection off" PUT "$CONTAINER/restore-step-up" '{"require":false}'

  step "A backup with app export runs none of it"
  curl -fsS "${auth[@]}" -X POST "$BASE/api/backups" \
    -d "{\"node_id\":\"local\",\"container_id\":\"$CID\",\"compression\":\"balanced\",\"destinations\":[],\"app_export\":true}" >/dev/null || true
  local row i
  for i in $(seq 1 40); do
    row="$(curl -fsS -b "$JAR" "$BASE/api/backups?node_id=local&page_size=20" \
      | jget '([b["status"] for b in d["items"] if b["target_name"]=="'"$TARGET"'"] or [""])[0]')"
    case "$row" in success|failed) break ;; esac
    sleep 2
  done
  [ -z "$(docker exec "$TARGET" sh -c 'ls /data/hook-proof /data/profile-proof /data/preset-proof 2>/dev/null')" ] \
    || fail "a refused command ran inside the container"
  echo "  no refused command left a trace in the container (backup ended: ${row:-not started})"

  step "The same hook saves once the password comes with it"
  curl -fsS "${auth[@]}" -X PUT "$CONTAINER/hooks" -d "{\"pre\":[\"true\"],$CONFIRM_PASSWORD}" >/dev/null \
    || fail "a hook with the password must save"

  printf '\033[1;32mE2E PASSED (password-gates): a signed-in session alone was refused every command and every protection switch.\033[0m\n'
}

# ── case: offsite-window ─────────────────────────────────────────────────────

case_offsite_window() {
  local DEST_ROOT="/app/backups/e2e-window" APP_ID DEST_ID CID BID KEY i BEFORE AFTER
  # The drain looks once a minute, so this outlasts one look.
  local DRAIN_LOOK=65
  docker volume create "$VOL" >/dev/null
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sleep 900 >/dev/null
  docker exec "$TARGET" sh -c 'echo window-data > /data/file'
  APP_ID="$("${COMPOSE[@]}" ps -q backup-app)"
  location_status() {
    curl -fsS -b "$JAR" "$BASE/api/backups/$BID" \
      | jget '[l for l in json.loads(d["locations"]) if l.get("dest_id")=="'"$DEST_ID"'"][0].get("status","")'
  }
  remote_archive() {
    docker run --rm --volumes-from "$APP_ID" alpine stat -c '%i %Y' "$DEST_ROOT/$KEY" 2>/dev/null || true
  }

  step "Back up with the destination's upload window closed"
  # The app runs in UTC. A window two hours from now cannot be open during this case.
  DEST_ID="$(curl -fsS "${auth[@]}" -X POST "$BASE/api/destinations" \
    -d "{\"name\":\"e2e-window\",\"type\":\"local\",\"config\":{\"path\":\"$DEST_ROOT\",\"upload_window_start\":\"$(date -u -d '+2 hours' +%H:%M)\",\"upload_window_end\":\"$(date -u -d '+3 hours' +%H:%M)\"}}" \
    | jget 'd["id"]')" || fail "could not add the destination"
  CID="$(find_container "$TARGET")"
  BID="$(backup_and_verify "$CID" "$TARGET" "$DEST_ID")"
  KEY="$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID" | jget 'd["storage_key"]')"
  [ "$(location_status)" = deferred ] || fail "outside its window the copy should be deferred"

  step "Restart DockBack, and let the drain look at it with the window still closed"
  "${COMPOSE[@]}" restart backup-app >/dev/null 2>&1
  log_in
  sleep "$DRAIN_LOOK"
  [ "$(location_status)" = deferred ] || fail "a closed window must keep the copy deferred"
  [ -z "$(remote_archive)" ] || fail "the archive was sent outside the window"

  step "Open the window. No new backup, and no one asks"
  curl -fsS "${auth[@]}" -X PUT "$BASE/api/destinations/$DEST_ID" \
    -d "{\"name\":\"e2e-window\",\"type\":\"local\",\"config\":{\"upload_window_start\":\"\",\"upload_window_end\":\"\"}}" >/dev/null \
    || fail "could not open the window"
  for i in $(seq 1 45); do
    [ -z "$(location_status)" ] && break
    [ "$i" = 45 ] && fail "the copy was not sent after the window opened: $(location_status)"
    sleep 3
  done
  BEFORE="$(remote_archive)"
  [ -n "$BEFORE" ] || fail "the copy reads as good with no archive on the destination"

  step "It goes only once"
  sleep "$DRAIN_LOOK"
  AFTER="$(remote_archive)"
  [ "$AFTER" = "$BEFORE" ] || fail "the archive was sent again: $BEFORE then $AFTER"

  printf '\033[1;32mE2E PASSED (offsite-window): a deferred copy survived a restart and went by itself, once, when its window opened.\033[0m\n'
}

# ── case: restore-outcome ────────────────────────────────────────────────────

case_restore_outcome() {
  local APP="$PROJECT-backup-app-1" CID BID i
  local FIRST="" REPEAT="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" KILLED="bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
  docker volume create "$VOL" >/dev/null
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sleep 900 >/dev/null
  docker exec "$TARGET" sh -c 'echo outcome-data > /data/file'
  CID="$(find_container "$TARGET")"
  # status_field <field> [execution] — what the record says.
  status_field() {
    curl -fsS -b "$JAR" "$BASE/api/restores/$BID/status${2:+?execution=$2}" | jget 'd.get("'"$1"'","")'
  }
  start_restore() {
    curl -fsS "${auth[@]}" -X POST "$BASE/api/backups/$BID/restore" \
      -d "{\"execution_id\":\"$1\",\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"database\":false,\"confirm\":true}" >/dev/null
  }
  await_outcome() {
    for i in $(seq 1 90); do
      local outcome
      outcome="$(status_field outcome "$1" 2>/dev/null || true)"
      case "$outcome" in ""|running) ;; *) printf '%s' "$outcome"; return 0 ;; esac
      sleep 2
    done
    fail "the restore never reached an outcome"
  }

  step "A post-restore hook that fails, then a restore"
  curl -fsS "${auth[@]}" -X PUT "$BASE/api/nodes/local/containers/$CID/hooks" \
    -d "{\"post_restore\":[\"sh -c \\\"exit 7\\\"\"],$CONFIRM_PASSWORD}" >/dev/null || fail "could not set the hook"
  BID="$(backup_and_verify "$CID" "$TARGET")"
  start_restore ""
  [ "$(await_outcome "")" = ok ] || fail "the hook is non-fatal, so the restore should have succeeded: $(status_field message)"
  local LOG
  LOG="$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID/log")"
  case "$LOG" in
    *"post-restore-hook failed"*) ;;
    *) printf '%s\n' "$LOG" | tail -c 2500 >&2; fail "the hook did not log its failure, so this proves nothing" ;;
  esac
  FIRST="$(status_field execution_id)"
  echo "  the log has the hook's failure, and the record says ok"

  step "A repeat restore of the same backup keeps its own record"
  start_restore "$REPEAT"
  [ "$(await_outcome "$REPEAT")" = ok ] || fail "the repeat restore failed: $(status_field message "$REPEAT")"
  [ "$(status_field execution_id)" = "$REPEAT" ] || fail "the newest record should be the repeat"
  [ "$(status_field outcome "$FIRST")" = ok ] || fail "the first run lost its record"

  step "A restore cut off by SIGKILL reads as interrupted after the restart"
  start_restore "$KILLED"
  docker kill -s KILL "$APP" >/dev/null
  docker start "$APP" >/dev/null
  log_in
  [ "$(status_field outcome "$KILLED")" = interrupted ] \
    || fail "a restore the process died during must not read as running or fine: $(status_field outcome "$KILLED")"
  [ "$(status_field outcome "$REPEAT")" = ok ] || fail "a finished run must survive the restart"

  printf '\033[1;32mE2E PASSED (restore-outcome): the record, not the log, says how each restore ended, across a repeat and a SIGKILL.\033[0m\n'
}

# ── case: clone-redaction ────────────────────────────────────────────────────

case_clone_redaction() {
  local COPY="$TARGET-copy" IMAGE="dback-e2e/linuxserver/plex:$SUFFIX" TOKEN="invented-token-$SUFFIX"
  local DIR="/config/Library/Application Support/Plex Media Server" CID BID i
  EXTRA_CONTAINERS+=("$COPY")
  docker pull -q alpine:3.20 >/dev/null
  docker tag alpine:3.20 "$IMAGE"
  docker volume create "$VOL" >/dev/null

  step "An application that records, on every start, what its config file said"
  # What the first start saw is the proof the file was clean before the application ran.
  docker run -d --name "$TARGET" -v "$VOL":/config "$IMAGE" sh -c \
    'mkdir -p "$0" && [ -f "$0/Preferences.xml" ] && cp "$0/Preferences.xml" /config/seen-at-start; sleep 900' "$DIR" >/dev/null
  docker exec "$TARGET" sh -c "mkdir -p '$DIR' && printf '<Preferences MachineIdentifier=\"keep-me\" PlexOnlineToken=\"$TOKEN\" PublishServerOnPlexOnlineKey=\"1\"/>' > '$DIR/Preferences.xml' && chown 1000:1000 '$DIR/Preferences.xml' && chmod 640 '$DIR/Preferences.xml'"
  CID="$(find_container "$TARGET")"
  BID="$(backup_and_verify "$CID" "$TARGET")"

  step "Restore it as a copy"
  curl -fsS "${auth[@]}" -X POST "$BASE/api/backups/$BID/restore" \
    -d "{\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"database\":false,\"confirm\":true,\"as_name\":\"$COPY\",\"isolated\":true}" >/dev/null
  for i in $(seq 1 40); do
    [ "$(docker inspect -f '{{.State.Running}}' "$COPY" 2>/dev/null || true)" = "true" ] && break
    [ "$i" = 40 ] && { curl -fsS -b "$JAR" "$BASE/api/backups/$BID/log" | tail -c 1200 >&2; fail "the copy never came up"; }
    sleep 3
  done
  sleep 2

  step "The copy's first start never saw the token"
  local SEEN NOW
  SEEN="$(docker exec "$COPY" cat /config/seen-at-start)" || fail "the copy did not record its first start"
  NOW="$(docker exec "$COPY" cat "$DIR/Preferences.xml")"
  case "$SEEN" in *"$TOKEN"*) fail "the application started with the token in its file" ;; esac
  case "$SEEN" in *'PlexOnlineToken=""'*'PublishServerOnPlexOnlineKey=""'*) ;; *) fail "the values should be emptied: $SEEN" ;; esac
  case "$NOW" in *'MachineIdentifier="keep-me"'*) ;; *) fail "other settings must survive" ;; esac
  [ "$(docker exec "$COPY" stat -c '%u:%g %a' "$DIR/Preferences.xml")" = "1000:1000 640" ] \
    || fail "the file must keep its owner and mode"
  [ -z "$(docker exec "$COPY" sh -c "ls -a '$DIR' | grep dockback || true")" ] || fail "working copies were left behind"

  step "The original keeps its token, and the log does not hold it"
  case "$(docker exec "$TARGET" cat "$DIR/Preferences.xml")" in *"$TOKEN"*) ;; *) fail "the original was changed" ;; esac
  local LOG
  LOG="$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID/log")"
  case "$LOG" in *"$TOKEN"*) fail "the token reached the log" ;; esac

  docker rm -f "$COPY" "$TARGET" >/dev/null 2>&1 || true
  docker image rm "$IMAGE" >/dev/null 2>&1 || true
  printf '\033[1;32mE2E PASSED (clone-redaction): the copy came up with its token gone before its first start, and the original kept its own.\033[0m\n'
}

# ── case: stack-parity ───────────────────────────────────────────────────────

case_stack_parity() {
  local PROJ="dback-e2e-parity-$SUFFIX" IMAGE="dback-e2e/mealie:$SUFFIX" CID BID i
  EXTRA_PROJECTS+=("$PROJ")
  HOSTDIR="$(mktemp -d /tmp/dback-e2e-parity-XXXXXX)"
  docker pull -q alpine:3.20 >/dev/null
  # A profile's image name on alpine, so its declared exclusions apply.
  docker tag alpine:3.20 "$IMAGE"
  cat > "$HOSTDIR/docker-compose.yml" <<EOF
services:
  app:
    image: $IMAGE
    command: ["sleep", "900"]
    volumes: [app-data:/app/data]
  other:
    image: alpine:3.20
    command: ["sleep", "900"]
    volumes: [other-data:/data]
volumes:
  app-data:
  other-data:
EOF
  docker compose -p "$PROJ" --project-directory "$HOSTDIR" -f "$HOSTDIR/docker-compose.yml" up -d --quiet-pull >/dev/null 2>&1 \
    || fail "the test stack did not start"
  docker exec "$PROJ-app-1" sh -c 'echo recipe > /app/data/recipe.txt; echo noise > /app/data/mealie.log.1; mkdir -p /app/data/.temp; echo scratch > /app/data/.temp/x'
  CID="$(find_container "$PROJ-app-1")"

  step "Save this service's own choices: its image, an app-native export, incremental"
  curl -fsS "${auth[@]}" -X PUT "$BASE/api/nodes/local/containers/$CID/backup-options" \
    -d '{"compression":"balanced","save_image":true,"app_export":true,"incremental":true}' >/dev/null || fail "could not save the options"
  curl -fsS "${auth[@]}" -X PUT "$BASE/api/nodes/local/containers/$CID/export-profile" \
    -d "{\"dir\":\"/app/export\",\"export_cmd\":\"mkdir -p /app/export && cp /app/data/recipe.txt /app/export/\",\"import_cmd\":\"true\",$CONFIRM_PASSWORD}" >/dev/null \
    || fail "could not save the export profile"

  step "Take an app-consistent snapshot of the stack"
  curl -fsS "${auth[@]}" -X POST "$BASE/api/nodes/local/stacks/$PROJ/backup" -d '{"consistent":true}' >/dev/null
  local SLOG=""
  for i in $(seq 1 90); do
    SLOG="$(curl -fsS -b "$JAR" "$BASE/api/backups/stack:$PROJ/log" || true)"
    case "$SLOG" in
      *"App-consistent snapshot complete"*) break ;;
      *"App-consistent snapshot failed"*) fail "the snapshot failed" ;;
    esac
    [ "$i" = 90 ] && fail "the snapshot never finished"
    sleep 2
  done
  BID="$(curl -fsS -b "$JAR" "$BASE/api/backups?node_id=local&page_size=50" \
    | jget '[b for b in d["items"] if b["target_name"]=="'"$PROJ-app-1"'" and b["status"]=="success"][0]["id"]')"
  local MAN
  MAN="$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID" | jget 'd["manifest_json"]')"
  manifest() { printf '%s' "$MAN" | python3 -c "import sys,json; m=json.load(sys.stdin); print($1)"; }

  step "Its archive holds what its own settings asked for"
  [ "$(manifest 'm.get("consistency_group","")!=""')" = True ] || fail "this is not a group snapshot, so it proves nothing"
  [ "$(manifest 'bool(m.get("image_tar"))')" = True ] || fail "the saved image was not bundled"
  [ "$(manifest 'm.get("vol_index","")!=""')" = True ] || fail "the file index was not written"
  [ "$(manifest 'sorted(p["path"] for p in m.get("excluded_regenerable") or [])')" = "['/app/data/.temp', '/app/data/mealie.log*']" ] \
    || fail "the paths this profile never keeps were not recorded as left out: $(manifest 'm.get("excluded_regenerable")')"
  local ENTRIES
  ENTRIES="$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID/entries" | jget '" ".join(e["name"] for e in d["entries"])')"
  case "$ENTRIES" in *recipe.txt*) ;; *) fail "the kept file is missing: $ENTRIES" ;; esac
  case "$ENTRIES" in *mealie.log.1*|*.temp/x*) fail "a path with no restore value was archived: $ENTRIES" ;; esac
  echo "  image bundled, index written, the two left-out paths absent"

  step "What a group cannot honour is on the archive, not dropped"
  [ "$(manifest 'sorted(f["subject"] for f in m.get("findings") or [] if f["code"]=="capture-overridden")')" = "['app-native export', 'incremental']" ] \
    || fail "the overrides were not recorded: $(manifest '[f for f in m.get("findings") or []]')"
  [ "$(manifest 'm.get("app_export") is None and not m.get("incremental", False)')" = True ] || fail "the archive claims what it did not do"

  docker compose -p "$PROJ" --project-directory "$HOSTDIR" -f "$HOSTDIR/docker-compose.yml" down -v >/dev/null 2>&1 || true
  docker image rm "$IMAGE" >/dev/null 2>&1 || true
  printf '\033[1;32mE2E PASSED (stack-parity): a stack snapshot kept every saved choice it could, and said which it could not.\033[0m\n'
}

# ── case: postgres18-layout ───────────────────────────────────────────────────

# PostgreSQL 18's image keeps its data in /var/lib/postgresql/18/docker, under the
# /var/lib/postgresql mount it declares, not in /var/lib/postgresql/data. A
# recovery imported the dump and then wrote the source cluster's raw files over it.
case_postgres18_layout() {
  local READY_ATTEMPTS=60 RESTART_SECONDS=60 ROWS=500
  local CID RAW_BID CLEAN_BID LOGS EXPECTED SINCE
  docker volume create "$VOL" >/dev/null
  # psql_in <sql> — one value back from the database, as the image's own superuser.
  psql_in() { docker exec "$TARGET" psql -U postgres -d e2e -tAc "$1"; }
  await_ready() {
    local attempt
    for attempt in $(seq 1 "$READY_ATTEMPTS"); do
      psql_in 'select 1' >/dev/null 2>&1 && return 0
      sleep 1
    done
    return 1
  }
  # damage_since <time> — what PostgreSQL said about unreadable or missing files since then.
  damage_since() {
    docker logs --since "$1" "$TARGET" 2>&1 | grep -E 'could not read blocks|could not open file|could not access status of transaction|unexpected data beyond EOF|invalid page' || true
  }
  # the_rows — what a reader of the restored data gets: the table, read in full, and the catalog.
  the_rows() { psql_in "select count(*), sum(length(body)) from notes" && psql_in "select count(*) > 0 from pg_class"; }

  step "A PostgreSQL 18 container on the mount its image declares, with rows in it"
  docker run -d --name "$TARGET" -e POSTGRES_PASSWORD=e2e -e POSTGRES_DB=e2e -v "$VOL:$POSTGRES_18_MOUNT" "$POSTGRES_18_IMAGE" >/dev/null
  await_ready || fail "PostgreSQL 18 never became ready"
  [ "$(docker exec "$TARGET" sh -c 'echo $PGDATA')" = "$POSTGRES_18_MOUNT/18/docker" ] || fail "this image does not keep its data where this case expects"
  psql_in "create table notes(id serial primary key, body text); insert into notes(body) select repeat(md5(i::text), 4) from generate_series(1, $ROWS) i" >/dev/null
  EXPECTED="$(the_rows)"
  CID="$(find_container "$TARGET")"

  step "Backed up as DockBack chooses: the dump, and not the live cluster's raw files"
  CLEAN_BID="$(verified_backup local "$CID")"
  case "$(run_log "$CLEAN_BID")" in
    *"Skipping raw DB data dir $POSTGRES_18_MOUNT"*) ;;
    *) fail "the data mount $POSTGRES_18_MOUNT was not left to the dump" ;;
  esac

  step "Backed up with the data mount forced in, as backups taken before this fix were"
  RAW_BID="$(verified_backup local "$CID" "\"mounts\":[\"$POSTGRES_18_MOUNT\"]")"
  [ "$(catalog_field "$RAW_BID" '[v["destination"] for v in json.loads(d["manifest_json"]).get("volumes",[])]')" = "['$POSTGRES_18_MOUNT']" ] \
    || fail "this backup should carry the raw cluster, to prove the restore leaves it out"
  psql_in "insert into notes(body) values ('written after the backups')" >/dev/null

  for BID in "$RAW_BID" "$CLEAN_BID"; do
    step "Lose the container and its data, then recover it from backup $BID"
    docker rm -f "$TARGET" >/dev/null
    docker volume rm "$VOL" >/dev/null
    SINCE="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    finished_restore "$BID" "\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"database\":true,\"snapshot\":false,\"recreate\":true"
    await_ready || fail "the recovered PostgreSQL 18 is not answering"
    [ "$(the_rows)" = "$EXPECTED" ] || fail "the recovered data is not the backup's: '$(the_rows)', want '$EXPECTED'"

    step "It survives a restart and a full read, with nothing unreadable in its log"
    docker restart -t "$RESTART_SECONDS" "$TARGET" >/dev/null
    await_ready || fail "the recovered PostgreSQL 18 did not come back after a restart"
    psql_in "checkpoint" >/dev/null
    [ "$(the_rows)" = "$EXPECTED" ] || fail "after a restart the data is '$(the_rows)', want '$EXPECTED'"
    LOGS="$(damage_since "$SINCE")"
    [ -z "$LOGS" ] || fail "PostgreSQL reports damage after the recovery: $(echo "$LOGS" | head -3)"
    CID="$(find_container "$TARGET")"
  done

  printf '\033[1;32mE2E PASSED (postgres18-layout): a PostgreSQL 18 cluster came back from its dump alone, whether or not the backup carried its raw files.\033[0m\n'
}

# ── case: pg-hash ────────────────────────────────────────────────────────────
#
# #18's content baseline, and R4 §31's rule for computing it.
#
# The source cluster has no TZ. After the restore the target's cluster is put in
# Europe/London deliberately — the exact configuration that made seven false
# table mismatches out of eight — and hashed again. Identical hashes are the
# whole claim: the baseline proves CONTENT came back, and says nothing about the
# timezone either side happened to be in.

case_pg_hash() {
  local SRC="dback-e2e-pgsrc-$SUFFIX" DST="dback-e2e-pgdst-$SUFFIX"
  local SRC_CID DST_CID SRC_BID DST_BID SRC_HASHES DST_HASHES i
  EXTRA_CONTAINERS+=("$SRC" "$DST")

  local seed="create table docs(id serial primary key, title text, added timestamptz, modified timestamp, due date, price money);
insert into docs(title,added,modified,due,price) values
 ('alpha','2024-03-01 10:00:00+00','2024-03-01 10:00:00','2024-03-05',12.50),
 ('beta','2024-07-15 23:30:00+00','2024-07-15 23:30:00','2024-07-20',99.99);
create table keyless(a text, b int);
insert into keyless values ('x',1),('y',2);"

  HOSTDIR="$(mktemp -d /tmp/dback-e2e-pg-XXXXXX)"
  mkdir -p "$HOSTDIR/src-init" "$HOSTDIR/dst-init"
  printf 'select 1;\n' > "$HOSTDIR/src-init/01-init.sql"

  step "Stand up a source PostgreSQL (no TZ), with an init-scripts mount, and seed it"
  docker run -d --name "$SRC" -e POSTGRES_PASSWORD=e2e -v "$HOSTDIR/src-init":/docker-entrypoint-initdb.d:ro postgres:16-alpine >/dev/null
  for i in $(seq 1 60); do docker exec "$SRC" pg_isready -q 2>/dev/null && break; [ "$i" = 60 ] && fail "source postgres never became ready"; sleep 1; done
  docker exec -i "$SRC" psql -U postgres -q -v ON_ERROR_STOP=1 -c "$seed" >/dev/null || fail "seeding the source failed"
  echo "  source TimeZone: $(docker exec "$SRC" psql -U postgres -Atqc 'show TimeZone')"

  step "Back up the source and wait for verified"
  SRC_CID="$(find_container "$SRC")"
  SRC_BID="$(backup_and_verify "$SRC_CID" "$SRC")"
  echo "  backup id: $SRC_BID"

  step "Assert the manifest carries a content baseline per table"
  SRC_HASHES="$(table_hashes "$SRC_BID")"
  [ -n "$SRC_HASHES" ] || fail "the manifest carries no table_hashes — the content baseline did not run"
  printf '%s\n' "$SRC_HASHES" | sed 's/^/    /'
  printf '%s\n' "$SRC_HASHES" | grep -q 'public\.docs ' || fail "no baseline for the timestamptz table"
  printf '%s\n' "$SRC_HASHES" | grep -q 'public\.keyless ' || fail "a table without a primary key must still be hashed"

  step "Assert the missing-healthcheck finding fired, and the capture changed nothing"
  # #16: postgres:16-alpine ships no HEALTHCHECK and this container declares none,
  # so anything using `depends_on: service_started` would start against a server
  # that cannot yet answer. The capture must say so — and must leave the container
  # exactly as it found it, because injection is the operator's choice at restore.
  local PGCAPLOG
  PGCAPLOG="$(curl -fsS -b "$JAR" "$BASE/api/backups/$SRC_BID/log" || true)"
  case "$PGCAPLOG" in
    *"defines no healthcheck"*) echo "  missing healthcheck reported with the probe it would add" ;;
    *) fail "a database with no healthcheck must produce the #16 finding" ;;
  esac
  printf '%s\n' "$PGCAPLOG" | grep -q 'select 1' || fail "the finding must name the probe it offers, not just the absence"
  SRCPROBE="$(docker inspect -f '{{json .Config.Healthcheck}}' "$SRC" 2>/dev/null || true)"
  [ "$SRCPROBE" = "null" ] || fail "the capture must never write a healthcheck into the source (now '$SRCPROBE')"

  step "Stand up a target PostgreSQL and restore into it"
  docker run -d --name "$DST" -e POSTGRES_PASSWORD=e2e -v "$HOSTDIR/dst-init":/docker-entrypoint-initdb.d postgres:16-alpine >/dev/null
  for i in $(seq 1 60); do docker exec "$DST" pg_isready -q 2>/dev/null && break; [ "$i" = 60 ] && fail "target postgres never became ready"; sleep 1; done
  DST_CID="$(find_container "$DST")"
  curl -fsS "${auth[@]}" -X POST "$BASE/api/backups/$SRC_BID/restore" \
    -d "{\"node_id\":\"local\",\"target_id\":\"$DST_CID\",\"volumes\":true,\"database\":true,\"confirm\":true,\"confirm_incompatible\":true}" >/dev/null

  step "Wait for the restored rows to appear"
  for i in $(seq 1 60); do
    if [ "$(docker exec "$DST" psql -U postgres -Atqc 'select count(*) from docs' 2>/dev/null || true)" = "2" ]; then break; fi
    echo "  [$i] waiting for the restored table"
    [ "$i" = 60 ] && fail "the restore never landed the rows"
    sleep 3
  done

  step "Assert the restore checked the content baseline back, pre-start"
  # #18/#26: the same pass runs against the restored database at the only clean
  # comparison point — after the import, before the application (re)starts — and
  # states the register's bar. This restore is byte-perfect, so every durable
  # table must be reported identical.
  local RESTORELOG
  RESTORELOG="$(curl -fsS -b "$JAR" "$BASE/api/backups/$SRC_BID/log" || true)"
  # The register's wording bar (R3 #26): "N/N durable identical", with any
  # volatile drift reported as its own clause rather than folded into the total.
  case "$RESTORELOG" in
    *"durable identical"*) ;;
    *"came back with different content"*) fail "the restore reported a content mismatch on a byte-perfect restore" ;;
    *) fail "the restore never checked the content baseline back" ;;
  esac
  printf '%s\n' "$RESTORELOG" \
    | python3 -c "import sys,json;print('\n'.join('    '+l['msg'] for l in json.load(sys.stdin).get('lines',[]) if 'durable identical' in l['msg']))"
  case "$RESTORELOG" in
    *"Content verified before"*) echo "  verdict is labelled pre-start" ;;
    *) fail "the verdict is not the pre-start one" ;;
  esac

  step "Assert the database container's other mount came back (step 24)"
  # A restore from the dump used to bring back the data and nothing else: the
  # init-scripts and configuration mounts stayed empty.
  for i in $(seq 1 20); do [ -f "$HOSTDIR/dst-init/01-init.sql" ] && break; sleep 3; done
  [ -f "$HOSTDIR/dst-init/01-init.sql" ] || fail "the init-scripts mount was not restored alongside the dump"
  echo "  init-scripts mount restored"

  step "Put the RESTORED cluster in Europe/London — R4 §31's exact configuration"
  docker exec "$DST" psql -U postgres -q -c "ALTER SYSTEM SET TimeZone = 'Europe/London'" >/dev/null
  docker exec "$DST" psql -U postgres -q -c "SELECT pg_reload_conf()" >/dev/null
  local dsttz
  dsttz="$(docker exec "$DST" psql -U postgres -Atqc 'show TimeZone')"
  echo "  restored TimeZone: $dsttz"
  [ "$dsttz" = "Europe/London" ] || fail "the target cluster is not in a different timezone, so this proves nothing"

  step "Back up the restored container and compare the baselines"
  DST_BID="$(backup_and_verify "$DST_CID" "$DST")"
  DST_HASHES="$(table_hashes "$DST_BID")"
  [ -n "$DST_HASHES" ] || fail "the restored backup carries no table_hashes"
  printf '%s\n' "$DST_HASHES" | sed 's/^/    /'

  # The manifest keys are <database>.<schema>.<table>; both sides are the
  # `postgres` database here, so the keys line up and only the hashes matter.
  if [ "$SRC_HASHES" != "$DST_HASHES" ]; then
    printf '\n  source:\n%s\n\n  restored (Europe/London):\n%s\n' "$SRC_HASHES" "$DST_HASHES" >&2
    fail "identical data hashed differently across timezones — this is R4 §31 all over again"
  fi
  echo "  identical across UTC and Europe/London"

  printf '\n\033[1;32mE2E PASSED (pg-hash): the content baseline is the same data, whatever timezone reads it.\033[0m\n'
}

# ── case: shared-writers ─────────────────────────────────────────────────────

case_shared_writers() {
  local WRITER="$TARGET-writer" WRITER_VOLUME="$VOL-writer" STAND_IN_HELPER="$TARGET-helper" HELPER_LABEL="com.dockback.sidecar=1"
  local SHARED CID BID SINCE NAMED BEAT EXECUTION OUTCOME
  EXTRA_CONTAINERS+=("$WRITER" "$STAND_IN_HELPER")
  EXTRA_VOLUMES+=("$WRITER_VOLUME")
  HOSTDIR="$(mktemp -d /tmp/dback-e2e-shared-XXXXXX)"
  SHARED="$HOSTDIR/shared"
  mkdir -p "$SHARED"
  printf '%s\n' "$(owner_marker "$SHARED" "$ROLE_TARGET")" > "$SHARED/$OWNER_MARKER"
  owned_volume "$WRITER_VOLUME" "$ROLE_BYSTANDER"
  heartbeat() { file_in "$WRITER_VOLUME" heartbeat; }

  step "Two containers write to one folder, and only one of them is backed up"
  docker run -d --name "$TARGET" -v "$SHARED":/data alpine sleep 900 >/dev/null
  docker exec "$TARGET" sh -c 'echo first > /data/generation'
  docker run -d --name "$WRITER" -v "$SHARED":/data -v "$WRITER_VOLUME":/own alpine sh -c \
    'n=0; while true; do n=$((n+1)); echo "$n" >> /data/writer.log; echo "$n" > /own/heartbeat; sleep 0.2; done' >/dev/null
  # By their exact names: the writer's begins with the target's.
  CID="$(app_id_on local "$TARGET")"
  app_id_on local "$WRITER" >/dev/null

  step "A helper of DockBack's own borrows the target's mounts, as the one that measures their size does"
  # The real one lives for seconds, and this row once failed because one was alive
  # while the containers were listed. This one stays until it has been looked for.
  docker run -d --name "$STAND_IN_HELPER" --label "$HELPER_LABEL" --network none --volumes-from "$TARGET:ro" alpine sleep 900 >/dev/null
  app_id_on local "$STAND_IN_HELPER" >/dev/null

  step "The coverage panel lists the target as never backed up, and not the helper"
  NAMED="$(curl -fsS -b "$JAR" "$BASE/api/coverage" \
    | jget '" ".join(c["name"] for n in d["nodes"] for c in (n.get("unprotected") or []))')"
  case " $NAMED " in *" $TARGET "*) ;; *) fail "the coverage panel should list $TARGET as never backed up, and lists: '$NAMED'" ;; esac
  case " $NAMED " in *" $STAND_IN_HELPER "*) fail "the coverage panel asks for a helper of DockBack's own to be protected: '$NAMED'" ;; esac

  step "The target's mounts name the other writer, and not the helper"
  NAMED="$(curl -fsS -b "$JAR" "$BASE/api/nodes/local/containers/$CID/mounts" \
    | jget '" ".join(s for m in d if m.get("source")=="'"$SHARED"'" for s in (m.get("shared_with") or []))')"
  [ "$NAMED" = "$WRITER" ] || fail "the shared folder should be shown as also mounted in $WRITER, and shows: '$NAMED'"

  step "A backup that stops the target leaves the other writer alone"
  SINCE="$(date +%s)"
  BID="$(verified_backup local "$CID" '"pause_mode":"stop"')"
  [ "$(catalog_field "$BID" 'json.loads(d["manifest_json"]).get("quiesce_achieved","")')" = "stop" ] \
    || fail "the backup did not hold the target stopped, so this proves nothing"
  case "$(disturbances "$TARGET" "$SINCE")" in *stop*|*die*) ;; *) fail "the daemon never saw the target stop, so this proves nothing" ;; esac
  [ -z "$(disturbances "$WRITER" "$SINCE")" ] || fail "DockBack disturbed a container it was not asked to back up: $(disturbances "$WRITER" "$SINCE")"
  echo "  the target was stopped and started; the other writer was never stopped, paused or killed"

  step "The restore's readiness names the other writer too, and not the helper"
  NAMED="$(curl -fsS -b "$JAR" "$BASE/api/backups/$BID/restore-readiness" | jget '" ".join(d.get("shared_data") or [])')"
  case "$NAMED" in *"$WRITER"*) ;; *) fail "the restore should warn that $WRITER shares the data, and says: '$NAMED'" ;; esac
  case "$NAMED" in *"$STAND_IN_HELPER"*) fail "the restore warns that a helper of DockBack's own shares the data: '$NAMED'" ;; esac
  docker rm -f "$STAND_IN_HELPER" >/dev/null

  step "A restore in place brings the target's data back, and still leaves the other writer alone"
  docker exec "$TARGET" sh -c 'echo second > /data/generation'
  restarted_and_unchanged "$TARGET" "$SHARED" generation second
  SINCE="$(date +%s)"
  EXECUTION="$(begin_restore "$BID" "\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"database\":false,\"snapshot\":true")"
  OUTCOME="$(await_restore "$BID" "$EXECUTION")"
  if [ "$OUTCOME" != "ok" ]; then
    echo "  the restore ended as $OUTCOME: $(restore_field "$BID" "$EXECUTION" message)"
    echo "  the target is $(docker inspect -f '{{.State.Status}}' "$TARGET"), and its data reads '$(tr -d '[:space:]' < "$SHARED/generation")'"
    echo "  the other writer saw: $(disturbances "$WRITER" "$SINCE")"
    run_log "$BID" | tail -n 14 | cut -c1-400
    fail "a restore in place beside another writer should work, or refuse before it touches anything"
  fi
  holds_exactly "$SHARED" generation first || fail "the target's data did not come back: $(cat "$SHARED/generation")"
  has_own_marker "$SHARED" "$ROLE_TARGET" || fail "the shared folder's marker is not its own: $(marker_in "$SHARED")"
  [ -z "$(disturbances "$WRITER" "$SINCE")" ] || fail "the restore disturbed the other writer: $(disturbances "$WRITER" "$SINCE")"
  has_own_marker "$WRITER_VOLUME" "$ROLE_BYSTANDER" || fail "the other writer's own volume lost its marker: $(marker_in "$WRITER_VOLUME")"
  BEAT="$(heartbeat)"
  sleep 2
  [ "$(heartbeat)" -gt "$BEAT" ] || fail "the other writer stopped writing"

  printf '\033[1;32mE2E PASSED (shared-writers): the other writer was named before the backup and before the restore, and neither touched it.\033[0m\n'
}

# ── case: restore-crash ──────────────────────────────────────────────────────

case_restore_crash() {
  local APP="$PROJECT-backup-app-1" LARGE_FILE_MEGABYTES=500 STOP_WAIT_TENTHS=600 SNAPSHOT_WAIT_FIFTHS=900
  local CID BID EXECUTION SNAPSHOT OWED ROW
  owned_volume "$VOL" "$ROLE_TARGET"
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sleep 900 >/dev/null
  docker exec "$TARGET" sh -c "dd if=/dev/urandom of=/data/large bs=1M count=$LARGE_FILE_MEGABYTES 2>/dev/null; echo first > /data/generation"
  CID="$(find_container "$TARGET")"
  BID="$(verified_backup local "$CID")"
  docker exec "$TARGET" sh -c 'echo second > /data/generation'

  step "Kill DockBack while a restore holds the container stopped"
  EXECUTION="$(begin_restore "$BID" "\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"database\":false,\"snapshot\":true")"
  await_log "$BID" "Safety snapshot created" "$SNAPSHOT_WAIT_FIFTHS" || fail "the restore never took its safety snapshot"
  SNAPSHOT="$(safety_snapshot_of "$BID")" || fail "the log does not name the safety snapshot"
  await_stopped "$TARGET" "$STOP_WAIT_TENTHS" || fail "the restore never stopped the container, so a kill would prove nothing"
  restart_after_kill "$APP"

  step "The record says interrupted, and DockBack says what it left and how to undo it"
  [ "$(restore_field "$BID" "$EXECUTION" outcome)" = "interrupted" ] \
    || fail "the kill did not land inside the restore (its record reads '$(restore_field "$BID" "$EXECUTION" outcome)'), so this proves nothing"
  OWED="$(await_owed_cleanup "$TARGET" 60)"
  case "$OWED" in
    *"was interrupted"*"${SNAPSHOT:0:$SNAPSHOT_SHORT_LENGTH}"*) ;;
    *) fail "DockBack should say the restore was interrupted and name the safety snapshot ${SNAPSHOT:0:$SNAPSHOT_SHORT_LENGTH}, and says: '$OWED'" ;;
  esac
  [ "$(owed_cleanup "$TARGET" needs_operator)" = "True" ] || fail "an interrupted restore should wait for the operator"
  alert_titles | grep -qxF "Restore interrupted: $TARGET" || fail "no alert says the restore was interrupted: $(alert_titles | tr '\n' ';')"
  is_running "$TARGET" && fail "the container was started on data that may be half restored"
  echo "  $OWED"

  step "Restoring the safety snapshot puts back what was there before the restore"
  finished_restore "$SNAPSHOT" "\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"database\":false,\"snapshot\":false"
  [ "$(file_in "$VOL" generation)" = "second" ] || fail "the data is not what it was before the restore: '$(file_in "$VOL" generation)'"
  has_own_marker "$VOL" "$ROLE_TARGET" || fail "the volume's marker is not its own: $(marker_in "$VOL")"

  step "Dismissing what was owed clears it"
  ROW="$(owed_cleanup "$TARGET" id)"
  curl -fsS "${auth[@]}" -X DELETE "$BASE/api/unfinished-cleanup/$ROW" >/dev/null || fail "the row could not be dismissed"
  [ -z "$(owed_cleanup "$TARGET" id)" ] || fail "the row is still listed after it was dismissed"

  printf '\033[1;32mE2E PASSED (restore-crash): a restore cut off by SIGKILL was recorded, left stopped, explained, and undone from its safety snapshot.\033[0m\n'
}

# ── case: drill-killed ──────────────────────────────────────────────────────

case_drill_killed() {
  local APP="$PROJECT-backup-app-1" DRILL_BOOT_SECONDS=90 DRILL_START_HALVES=240 DRILL_RESULT_SECONDS=180 START_SWEEP_SECONDS=60
  local NODE_DOWN_SECONDS=60 NODE_BACK_SWEEP_SECONDS=150
  local HELPER_LABEL="com.dockback.sidecar=1" DRILL_NAME='^dockback-drill-[0-9a-f]{12}$' STAND_IN_LEFTOVER="dockback-drill-0123456789ab"
  local CID BID LEFT LEFT_VOLUMES VOLUME UNDER_WAY DROPPED RESULT attempt
  # drill_containers <docker ps arguments> — the drills' throwaway containers that docker ps lists.
  drill_containers() { docker ps "$@" --filter "label=$HELPER_LABEL" --format '{{.Names}}' | grep -E "$DRILL_NAME" || true; }
  # await_running_drill — the name of a drill's container, once one runs.
  await_running_drill() {
    local name=""
    for attempt in $(seq 1 "$DRILL_START_HALVES"); do
      name="$(drill_containers --filter status=running | head -n 1)"
      [ -z "$name" ] || break
      sleep 0.5
    done
    printf '%s' "$name"
  }
  start_drill() { curl -fsS "${auth[@]}" -X POST "$BASE/api/backups/$1/drill" >/dev/null || fail "the drill was not accepted"; }
  # leave_a_stand_in — put on the node what a killed drill leaves: a running container with a
  # drill's name, the helper mark and a volume of its own, which LEFT_VOLUMES then names.
  leave_a_stand_in() {
    docker run -d --name "$STAND_IN_LEFTOVER" --label "$HELPER_LABEL" --network none -v /data alpine sleep 900 >/dev/null
    EXTRA_CONTAINERS+=("$STAND_IN_LEFTOVER")
    LEFT_VOLUMES="$(docker inspect -f '{{range .Mounts}}{{.Name}} {{end}}' "$STAND_IN_LEFTOVER")"
    [ -n "${LEFT_VOLUMES// /}" ] || fail "the stand-in for a drill's container holds no volume of its own"
    for VOLUME in $LEFT_VOLUMES; do EXTRA_VOLUMES+=("$VOLUME"); done
  }
  # await_node <True|False> <seconds> — wait until DockBack's last look at the node found it so.
  await_node() {
    for attempt in $(seq 1 "$2"); do
      [ "$(node_reachable local)" = "$1" ] && return 0
      sleep 1
    done
    return 1
  }
  # drill_result <backup-id> — "True" or "False" once the drill has been recorded, and nothing before.
  drill_result() { curl -fsS -b "$JAR" "$BASE/api/drills" | jget '"".join(str(r["ok"]) for r in d if r["backup_id"]=="'"$1"'")'; }

  owned_volume "$VOL" "$ROLE_TARGET"
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sleep 900 >/dev/null
  docker exec "$TARGET" sh -c 'echo kept > /data/generation'
  CID="$(find_container "$TARGET")"
  BID="$(verified_backup local "$CID")"
  curl -fsS "${auth[@]}" -X POST "$BASE/api/settings" -d "{\"drill.boot_wait_seconds\":\"$DRILL_BOOT_SECONDS\"}" >/dev/null \
    || fail "the drill's boot wait could not be set"

  step "Kill DockBack while a restore drill's container runs"
  start_drill "$BID"
  LEFT="$(await_running_drill)"
  [ -n "$LEFT" ] || fail "the drill never started its container, so a kill would prove nothing"
  LEFT_VOLUMES="$(docker inspect -f '{{range .Mounts}}{{.Name}} {{end}}' "$LEFT")"
  [ -n "${LEFT_VOLUMES// /}" ] || fail "the drill's container holds no volume of its own, so there is no copy of the data to look for"
  EXTRA_CONTAINERS+=("$LEFT")
  for VOLUME in $LEFT_VOLUMES; do EXTRA_VOLUMES+=("$VOLUME"); done
  docker kill -s KILL "$APP" >/dev/null

  step "With DockBack down, the drill's container runs on, with its copy of the data"
  is_running "$LEFT" || fail "the kill did not leave the drill's container running, so this proves nothing"
  for VOLUME in $LEFT_VOLUMES; do
    docker volume inspect "$VOLUME" >/dev/null 2>&1 || fail "the volume $VOLUME of the drill's container is already gone, so this proves nothing"
  done
  echo "  $LEFT, with $LEFT_VOLUMES"

  step "When DockBack starts again it removes the container, and the copy with it"
  docker start "$APP" >/dev/null
  log_in
  [ -z "$(drill_result "$BID")" ] || fail "the kill did not land inside the drill: it was recorded as $(drill_result "$BID")"
  for attempt in $(seq 1 "$START_SWEEP_SECONDS"); do
    [ -z "$(drill_containers -a)" ] && break
    sleep 1
  done
  [ -z "$(drill_containers -a)" ] || fail "DockBack started again, and the drill's container is still on the node: $(drill_containers -a | tr '\n' ' ')"
  for VOLUME in $LEFT_VOLUMES; do
    docker volume inspect "$VOLUME" >/dev/null 2>&1 && fail "the volume $VOLUME, which holds the drill's copy of the data, is still there"
  done

  step "A node that is down when DockBack starts is swept once it answers again"
  docker kill -s KILL "$APP" >/dev/null
  "${COMPOSE[@]}" stop socket-proxy >/dev/null 2>&1 || fail "the socket proxy could not be stopped"
  leave_a_stand_in
  docker start "$APP" >/dev/null
  log_in
  await_node False "$NODE_DOWN_SECONDS" || fail "DockBack started and did not find its node down, so this proves nothing"
  is_running "$STAND_IN_LEFTOVER" || fail "the stand-in is gone while DockBack cannot reach the node, so this proves nothing"
  "${COMPOSE[@]}" start socket-proxy >/dev/null 2>&1 || fail "the socket proxy did not come back"
  await_node True "$NODE_BACK_SWEEP_SECONDS" || fail "DockBack never reached its node again"
  for attempt in $(seq 1 "$NODE_BACK_SWEEP_SECONDS"); do
    [ -z "$(drill_containers -a)" ] && break
    sleep 1
  done
  [ -z "$(drill_containers -a)" ] || fail "the node answers again, and the drill's container is still on it: $(drill_containers -a | tr '\n' ' ')"
  for VOLUME in $LEFT_VOLUMES; do
    docker volume inspect "$VOLUME" >/dev/null 2>&1 && fail "the volume $VOLUME of the stand-in is still there"
  done

  step "A backup removes a drill's container that it finds left, and the volume with it"
  leave_a_stand_in
  verified_backup local "$CID" >/dev/null
  [ -z "$(drill_containers -a)" ] || fail "a drill's container is still on the node after a backup: $(drill_containers -a | tr '\n' ' ')"
  for VOLUME in $LEFT_VOLUMES; do
    docker volume inspect "$VOLUME" >/dev/null 2>&1 && fail "the volume $VOLUME of the stand-in is still there"
  done
  is_running "$TARGET" || fail "the target is not running after the backup"

  step "A backup that begins during a drill leaves that drill's container alone, and the drill passes"
  start_drill "$BID"
  UNDER_WAY="$(await_running_drill)"
  [ -n "$UNDER_WAY" ] || fail "the second drill never started its container"
  EXTRA_CONTAINERS+=("$UNDER_WAY")
  verified_backup local "$CID" >/dev/null
  is_running "$UNDER_WAY" || fail "the drill's container is gone after a backup that began while the drill was under way"
  for attempt in $(seq 1 "$DRILL_RESULT_SECONDS"); do
    RESULT="$(drill_result "$BID")"
    [ -z "$RESULT" ] || break
    sleep 1
  done
  [ "$RESULT" = "True" ] || fail "the drill should have passed, and was recorded as '$RESULT'"
  [ -z "$(drill_containers -a)" ] || fail "the drill left its container behind: $(drill_containers -a | tr '\n' ' ')"

  step "A node that drops out during a drill is swept when it answers again"
  start_drill "$BID"
  DROPPED="$(await_running_drill)"
  [ -n "$DROPPED" ] || fail "the third drill never started its container"
  LEFT_VOLUMES="$(docker inspect -f '{{range .Mounts}}{{.Name}} {{end}}' "$DROPPED")"
  [ -n "${LEFT_VOLUMES// /}" ] || fail "the drill's container holds no volume of its own, so there is no copy of the data to look for"
  EXTRA_CONTAINERS+=("$DROPPED")
  for VOLUME in $LEFT_VOLUMES; do EXTRA_VOLUMES+=("$VOLUME"); done
  "${COMPOSE[@]}" stop socket-proxy >/dev/null 2>&1 || fail "the socket proxy could not be stopped"
  for attempt in $(seq 1 "$DRILL_RESULT_SECONDS"); do
    RESULT="$(drill_result "$BID")"
    [ "$RESULT" = "True" ] || break
    sleep 1
  done
  [ "$RESULT" = "False" ] || fail "a drill whose node dropped out should have failed, and is recorded as '$RESULT'"
  is_running "$DROPPED" || fail "the drill whose node dropped out left no container running, so this proves nothing"
  await_node False "$NODE_DOWN_SECONDS" || fail "DockBack did not find its node down, so this proves nothing"
  "${COMPOSE[@]}" start socket-proxy >/dev/null 2>&1 || fail "the socket proxy did not come back"
  await_node True "$NODE_BACK_SWEEP_SECONDS" || fail "DockBack never reached its node again"
  for attempt in $(seq 1 "$NODE_BACK_SWEEP_SECONDS"); do
    [ -z "$(drill_containers -a)" ] && break
    sleep 1
  done
  [ -z "$(drill_containers -a)" ] || fail "the node answers again, and the container of the drill it dropped out under is still on it: $(drill_containers -a | tr '\n' ' ')"
  for VOLUME in $LEFT_VOLUMES; do
    docker volume inspect "$VOLUME" >/dev/null 2>&1 && fail "the volume $VOLUME, which holds the drill's copy of the data, is still there"
  done

  printf '\033[1;32mE2E PASSED (drill-killed): a drill cut off by SIGKILL left its container running, the next start removed it with its copy of the data, a node that was down at a start was swept once it answered, a backup removed one it found left, a drill under way was left alone, and a node that dropped out during a drill was swept when it answered again.\033[0m\n'
}

# ── case: rollback-interrupted ───────────────────────────────────────────────

case_rollback_interrupted() {
  local APP="$PROJECT-backup-app-1" OLD_IMAGE="alpine:3.20" NEW_IMAGE="alpine:latest"
  local HEALTH_TIMEOUT_SECONDS=30 LARGE_FILE_MEGABYTES=500 ROLLBACK_WAIT_FIFTHS=1500 WRITE_BACK_WAIT_FIFTHS=300
  local HELPER_LABEL="com.dockback.sidecar=1"
  local BID NEW_CID EXECUTION SNAPSHOT OWED LARGE_HASH CURRENT attempt
  owned_volume "$VOL" "$ROLE_TARGET"
  image_of() { docker inspect -f '{{.Config.Image}}' "$TARGET"; }
  large_hash() { docker run --rm -v "$VOL":/owned:ro alpine sha256sum /owned/large | cut -d' ' -f1; }
  # app_id_of <image> — DockBack's id for the target once it runs that image.
  app_id_of() {
    curl -fsS -b "$JAR" "$BASE/api/nodes/local/containers?q=$TARGET&page_size=5" \
      | jget '([c["id"] for c in d["containers"] if c["image"]=="'"$1"'"] or [""])[0]' 2>/dev/null || true
  }

  step "Back up the container on the older image, with a health check that always fails"
  docker run -d --name "$TARGET" -v "$VOL":/data --health-cmd false --health-interval 2s --health-retries 1 \
    "$OLD_IMAGE" sh -c "echo first > /data/generation; exec sleep 900" >/dev/null
  BID="$(verified_backup local "$(find_container "$TARGET")")"

  step "Upgrade it: a newer image, no health check, newer and larger data"
  docker rm -f "$TARGET" >/dev/null
  docker run --rm -v "$VOL":/data alpine sh -c "echo second > /data/generation; dd if=/dev/urandom of=/data/large bs=1M count=$LARGE_FILE_MEGABYTES 2>/dev/null"
  docker run -d --name "$TARGET" -v "$VOL":/data "$NEW_IMAGE" sleep 900 >/dev/null
  LARGE_HASH="$(large_hash)"
  NEW_CID=""
  for attempt in $(seq 1 30); do
    NEW_CID="$(app_id_of "$NEW_IMAGE")"
    [ -z "$NEW_CID" ] || break
    sleep 2
  done
  [ -n "$NEW_CID" ] || fail "the upgraded container was not discovered"

  step "Revert, let the health gate fail, and kill DockBack while the rollback writes the snapshot back"
  curl -fsS "${auth[@]}" -X POST "$BASE/api/settings" -d "{\"restore.health_timeout_seconds\":\"$HEALTH_TIMEOUT_SECONDS\"}" >/dev/null \
    || fail "could not shorten the health gate"
  EXECUTION="$(begin_restore "$BID" "\"node_id\":\"local\",\"target_id\":\"$NEW_CID\",\"volumes\":true,\"database\":true,\"snapshot\":true,\"recreate\":true")"
  await_log "$BID" "rolling back to the pre-restore snapshot" "$ROLLBACK_WAIT_FIFTHS" || fail "the restore never began to roll back"
  SNAPSHOT="$(safety_snapshot_of "$BID")" || fail "the log does not name the safety snapshot"
  # The rollback is a restore of the snapshot, so its own log is the snapshot's.
  await_log "$SNAPSHOT" "Restoring volume/bind data via sidecar" "$WRITE_BACK_WAIT_FIFTHS" \
    || fail "the rollback never began to write the snapshot back"
  restart_after_kill "$APP"

  step "The record says interrupted, and DockBack says what it left and how to undo it"
  [ "$(restore_field "$BID" "$EXECUTION" outcome)" = "interrupted" ] \
    || fail "the kill landed after the rollback had ended (the record reads '$(restore_field "$BID" "$EXECUTION" outcome)'), so this proves nothing"
  OWED="$(await_owed_cleanup "$TARGET" 60)"
  case "$OWED" in
    *"was interrupted"*"${SNAPSHOT:0:$SNAPSHOT_SHORT_LENGTH}"*) ;;
    *) fail "DockBack should say a restore was interrupted and name the safety snapshot ${SNAPSHOT:0:$SNAPSHOT_SHORT_LENGTH}, and says: '$OWED'" ;;
  esac
  alert_titles | grep -qxF "Restore interrupted: $TARGET" || fail "no alert says the restore was interrupted: $(alert_titles | tr '\n' ';')"
  is_running "$TARGET" && fail "the container was started on data that may be half rolled back"
  echo "  $OWED"

  step "Restoring the safety snapshot by hand finishes what the rollback began"
  CURRENT=""
  for attempt in $(seq 1 30); do
    CURRENT="$(curl -fsS -b "$JAR" "$BASE/api/nodes/local/containers?q=$TARGET&page_size=5" \
      | jget '([c["id"] for c in d["containers"] if c["name"]=="'"$TARGET"'"] or [""])[0]' 2>/dev/null || true)"
    [ -z "$CURRENT" ] || break
    sleep 2
  done
  finished_restore "$SNAPSHOT" "\"node_id\":\"local\",\"target_id\":\"$CURRENT\",\"volumes\":true,\"database\":true,\"snapshot\":false,\"recreate\":true"
  [ "$(image_of)" = "$NEW_IMAGE" ] || fail "the container is on the wrong image: $(image_of)"
  [ "$(docker inspect -f '{{if .Config.Healthcheck}}{{.Config.Healthcheck.Test}}{{end}}' "$TARGET")" = "" ] || fail "the failed revert's health check is still there"
  [ "$(file_in "$VOL" generation)" = "second" ] || fail "the data is not what it was before the revert: '$(file_in "$VOL" generation)'"
  [ "$(large_hash)" = "$LARGE_HASH" ] || fail "the large file is not what it was before the revert"
  has_own_marker "$VOL" "$ROLE_TARGET" || fail "the volume's marker is not its own: $(marker_in "$VOL")"
  await_running "$TARGET" 30 || fail "the container is not running after the snapshot was restored"

  step "The helper the kill cut off is cleared away by the next backup"
  # DockBack removes its stopped helpers when a backup starts, and at no other time.
  # The restore made the container anew, so the id it was asked with is gone.
  verified_backup local "$(docker inspect -f '{{.Id}}' "$TARGET")" >/dev/null
  [ -z "$(docker ps -aq --filter "label=$HELPER_LABEL")" ] \
    || fail "a helper container outlived the next backup: $(docker ps -a --filter "label=$HELPER_LABEL" --format '{{.Names}} {{.Status}}' | tr '\n' ';')"

  printf '\033[1;32mE2E PASSED (rollback-interrupted): a rollback cut off by SIGKILL was recorded, explained, and finished by hand from the safety snapshot.\033[0m\n'
}

# ── case: create-refused ─────────────────────────────────────────────────────

case_create_refused() {
  local SECOND_NETWORK="dback-e2e-second-$SUFFIX" CID BID DOCKER_ID NETWORKS_BEFORE
  EXTRA_NETWORKS+=("$SECOND_NETWORK")
  owned_volume "$VOL" "$ROLE_TARGET"
  docker network create "$SECOND_NETWORK" >/dev/null
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sleep 900 >/dev/null
  docker exec "$TARGET" sh -c 'echo first > /data/generation'
  docker network connect "$SECOND_NETWORK" "$TARGET"
  networks_of() { docker inspect -f '{{range $name, $_ := .NetworkSettings.Networks}}{{$name}} {{end}}' "$TARGET"; }
  restore_with_recreate() { printf '"node_id":"local","target_id":"%s","volumes":true,"database":false,"snapshot":true,"recreate":true' "$CID"; }
  # refused_recreate <what the proxy refuses> — a restore whose recreate cannot
  # succeed has to fail, and leave the container, its networks and its data as they were.
  refused_recreate() {
    local execution outcome strays
    execution="$(begin_restore "$BID" "$(restore_with_recreate)")"
    outcome="$(await_restore "$BID" "$execution")"
    [ "$outcome" = "failed" ] || fail "a restore whose $1 was refused ended as '$outcome'"
    [ "$(docker inspect -f '{{.Id}}' "$TARGET" 2>/dev/null)" = "$DOCKER_ID" ] || fail "the original container is not back under its name"
    await_running "$TARGET" 30 || fail "the original container is not running"
    [ "$(networks_of)" = "$NETWORKS_BEFORE" ] || fail "the container's networks changed: $(networks_of)"
    [ "$(file_in "$VOL" generation)" = "second" ] || fail "the data is not what it was before the restore: '$(file_in "$VOL" generation)'"
    has_own_marker "$VOL" "$ROLE_TARGET" || fail "the volume's marker is not its own: $(marker_in "$VOL")"
    strays="$(docker ps -a --format '{{.Names}}' | grep "^$TARGET" | grep -vxF "$TARGET" || true)"
    [ -z "$strays" ] || fail "the failed recreate left a container behind: $strays"
    echo "  failed, and said: $(restore_field "$BID" "$execution" message | cut -c1-200)"
  }

  CID="$(find_container "$TARGET")"
  BID="$(verified_backup local "$CID")"
  docker exec "$TARGET" sh -c 'echo second > /data/generation'
  restarted_and_unchanged "$TARGET" "$VOL" generation second
  DOCKER_ID="$(docker inspect -f '{{.Id}}' "$TARGET")"
  NETWORKS_BEFORE="$(networks_of)"

  step "The daemon refuses to create the replacement"
  proxy_refuses "$(create_requests_for "$TARGET")"
  reload_proxy
  refused_recreate "create"

  step "The daemon refuses to connect the replacement to its second network"
  proxy_refuses "$CONNECT_REQUESTS"
  reload_proxy
  refused_recreate "connect to its second network"

  step "With nothing refused, the same restore works"
  proxy_refuses
  reload_proxy
  finished_restore "$BID" "$(restore_with_recreate)"
  holds_exactly "$VOL" generation first || fail "the backup's data did not come back: '$(file_in "$VOL" generation)'"
  [ "$(networks_of)" = "$NETWORKS_BEFORE" ] || fail "the recreated container is not on the networks it had: $(networks_of)"
  has_own_marker "$VOL" "$ROLE_TARGET" || fail "the volume's marker is not its own: $(marker_in "$VOL")"

  printf '\033[1;32mE2E PASSED (create-refused): a recreate the daemon refused, at create and at connect, failed and left everything as it was.\033[0m\n'
}

# ── case: special-entries ────────────────────────────────────────────────────

case_special_entries() {
  local NEIGHBOUR="$VOL-neighbour" CID BID TREE_BEFORE TREE_AFTER NEIGHBOUR_BEFORE EXECUTION OUTCOME
  EXTRA_VOLUMES+=("$NEIGHBOUR")
  owned_volume "$VOL" "$ROLE_TARGET"
  owned_volume "$NEIGHBOUR" "$ROLE_BYSTANDER"
  # The container may only read its neighbour, so nothing it runs can have written there.
  docker run --rm -v "$NEIGHBOUR":/owned alpine sh -c 'echo canary > /owned/canary'
  docker run -d --name "$TARGET" -v "$VOL":/data -v "$NEIGHBOUR":/neighbour:ro alpine sleep 900 >/dev/null
  in_data() { docker exec "$TARGET" sh -c "cd /data && $1"; }
  # tree — every entry of the volume: its type, mode, owner, how many names it has,
  # a device's numbers, what a link points at and a file's bytes.
  tree() {
    in_data 'find . -mindepth 1 | sort | while read -r entry; do
      printf "%s|" "$(stat -c "%n|%F|%a|%u|%g|%h|%t,%T" "$entry")"
      if [ -L "$entry" ]; then readlink "$entry"; elif [ -f "$entry" ]; then sha256sum < "$entry" | cut -c1-16; else echo; fi
    done'
  }

  step "Fill the volume with links and special entries, beside a neighbour the container may only read"
  in_data 'echo plain > plain; mkdir dir; echo child > dir/child
    ln -s plain link-inside; ln -s /etc/hostname link-absolute; ln -s ../../../../etc/passwd link-escaping
    ln -s nowhere link-dangling; ln -s /neighbour/canary link-to-neighbour
    echo twin > hard-a; ln hard-a hard-b
    mkfifo fifo; mknod device c 1 3
    echo x > setuid-file; chmod 4755 setuid-file; mkdir sticky-dir; chmod 1777 sticky-dir; mkdir empty-dir'
  TREE_BEFORE="$(tree)"
  NEIGHBOUR_BEFORE="$(fingerprint_of "$NEIGHBOUR")"
  printf '%s\n' "$TREE_BEFORE" | sed 's/^/  /'

  step "Back up that volume alone, so its neighbour is outside the backup"
  CID="$(find_container "$TARGET")"
  BID="$(verified_backup local "$CID" '"mounts":["/data"]')"
  restore_in_place() { printf '"node_id":"local","target_id":"%s","volumes":true,"database":false,"snapshot":true' "$CID"; }

  # same_tree <when> — the volume holds exactly what was backed up.
  same_tree() {
    TREE_AFTER="$(tree)"
    [ "$TREE_AFTER" = "$TREE_BEFORE" ] && return 0
    diff <(printf '%s\n' "$TREE_BEFORE") <(printf '%s\n' "$TREE_AFTER") >&2 || true
    fail "$1, the volume is not what was backed up"
  }

  step "Lose the special entries and change a file and a mode, then restore: every entry is back as it was"
  in_data 'rm -rf fifo device hard-b link-inside sticky-dir && echo changed > plain && chmod 755 setuid-file'
  finished_restore "$BID" "$(restore_in_place)"
  await_running "$TARGET" 30 || fail "the container is not running after the restore"
  same_tree "after losing its special entries"
  has_own_marker "$VOL" "$ROLE_TARGET" || fail "the volume's marker is not its own: $(marker_in "$VOL")"

  step "Turn a directory and a file into links into the neighbour, then restore"
  in_data 'rm -rf dir plain && ln -s /neighbour dir && ln -s /neighbour/canary plain'
  EXECUTION="$(begin_restore "$BID" "$(restore_in_place)")"
  OUTCOME="$(await_restore "$BID" "$EXECUTION")"
  echo "  the restore ended as $OUTCOME: $(restore_field "$BID" "$EXECUTION" message | cut -c1-240)"

  step "The neighbour, which the backup never held, is as it was"
  if [ "$(fingerprint_of "$NEIGHBOUR")" != "$NEIGHBOUR_BEFORE" ]; then
    docker run --rm -v "$NEIGHBOUR":/owned:ro alpine sh -c 'cd /owned && ls -la && echo "the canary reads: $(cat canary)"' >&2
    fail "the restore wrote through a link into a volume the container may only read"
  fi
  has_own_marker "$NEIGHBOUR" "$ROLE_BYSTANDER" || fail "the neighbour's marker is not its own: $(marker_in "$NEIGHBOUR")"

  step "And the directory and the file are back in place of the links"
  if [ "$OUTCOME" != "ok" ]; then
    run_log "$BID" | tail -n "$FAILED_RUN_LOG_LINES" | cut -c1-400 >&2
    fail "the restore over the links ended as $OUTCOME"
  fi
  await_running "$TARGET" 30 || fail "the container is not running after the restore"
  same_tree "after two of its entries became links"

  printf '\033[1;32mE2E PASSED (special-entries): links, a FIFO, a device and special modes came back as they were, and nothing was written through a link.\033[0m\n'
}

# ── case: disk-full ──────────────────────────────────────────────────────────

case_disk_full() {
  local OVERSIZED_MEGABYTES=160 TIGHT_MEGABYTES=45 SIZE_COLUMN=2
  local APP_ID CID BID STATE ERROR STARTED
  owned_volume "$VOL" "$ROLE_TARGET"
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sleep 900 >/dev/null
  APP_ID="$("${COMPOSE[@]}" ps -q backup-app)"
  # store <df column> — one column of DockBack's backup store, in megabytes.
  store() { docker run --rm --volumes-from "$APP_ID" alpine sh -c "df -m /app/backups | awk 'NR==2 {print \$$1}'"; }
  # fill <megabytes> — make the volume hold that much data that will not compress.
  fill() { docker exec "$TARGET" sh -c "rm -f /data/large; dd if=/dev/urandom of=/data/large bs=1M count=$1 2>/dev/null"; }
  # failed_backup — a backup that has to fail; set STATE and ERROR to how it ended.
  failed_backup() {
    BID="$(start_backup local "$CID" '"pause_mode":"stop"')"
    STATE="$(await_backup "$BID")"
    ERROR="$(catalog_field "$BID" 'd.get("error","")')"
    [ "${STATE%%/*}" = "failed" ] || fail "a backup that cannot fit its store ended as $STATE"
    echo "  $ERROR" | cut -c1-240
  }
  nothing_kept() {
    await_running "$TARGET" 60 || fail "the failed backup left the container stopped"
    [ -z "$(stored_files "$APP_ID")" ] || fail "the failed backup left files in the store: $(stored_files "$APP_ID" | tr '\n' ' ')"
    [ -z "$(owed_cleanup "$TARGET" id)" ] || fail "the failed backup left cleanup owed: $(owed_cleanup "$TARGET" outcome)"
    curl -fsS "$BASE/healthz" >/dev/null || fail "DockBack is no longer healthy"
  }

  step "The store holds ${SMALL_STORE_MEGABYTES} MB"
  [ "$(store "$SIZE_COLUMN")" = "$SMALL_STORE_MEGABYTES" ] || fail "the store is $(store "$SIZE_COLUMN") MB, not the size this case set, so it proves nothing"
  CID="$(find_container "$TARGET")"

  step "A backup far larger than the store is refused before the container is touched"
  fill "$OVERSIZED_MEGABYTES"
  STARTED="$(docker inspect -f '{{.State.StartedAt}}' "$TARGET")"
  failed_backup
  case "$ERROR" in *"not enough scratch space"*) ;; *) fail "the refusal does not say the store is too small: $ERROR" ;; esac
  [ "$(docker inspect -f '{{.State.StartedAt}}' "$TARGET")" = "$STARTED" ] || fail "the container was stopped for a backup that could never fit"
  nothing_kept

  step "A backup that passes that estimate and then runs out of room fails, and says why"
  fill "$TIGHT_MEGABYTES"
  STARTED="$(docker inspect -f '{{.State.StartedAt}}' "$TARGET")"
  failed_backup
  case "$ERROR" in
    *"not enough scratch space"*) fail "the estimate refused it, so the store never filled and this proves nothing" ;;
    *"no space"*) ;;
    *) fail "the failure does not say the store is full: $ERROR" ;;
  esac
  [ "$(docker inspect -f '{{.State.StartedAt}}' "$TARGET")" != "$STARTED" ] || fail "the container was never stopped, so its release proves nothing"
  nothing_kept

  step "A backup that fits works afterwards"
  docker exec "$TARGET" sh -c 'rm /data/large; echo small > /data/small'
  BID="$(verified_backup local "$CID" '"pause_mode":"stop"')"
  has_own_marker "$VOL" "$ROLE_TARGET" || fail "the volume's marker is not its own: $(marker_in "$VOL")"

  printf '\033[1;32mE2E PASSED (disk-full): a backup that could not fit failed, before the hold or after it, said why, released the container and left the store empty.\033[0m\n'
}

# ── case: cancellation ───────────────────────────────────────────────────────

case_cancellation() {
  local LARGE_FILE_MEGABYTES=700 STOP_WAIT_TENTHS=900 SNAPSHOT_WAIT_FIFTHS=900 ACCEPTED=202 CANCEL_SETTLE_SECONDS=60
  local APP_ID CID BID GOOD STATE STORED_BEFORE EXECUTION OUTCOME SNAPSHOT MESSAGE CODE attempt
  owned_volume "$VOL" "$ROLE_TARGET"
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sleep 900 >/dev/null
  docker exec "$TARGET" sh -c "dd if=/dev/urandom of=/data/large bs=1M count=$LARGE_FILE_MEGABYTES 2>/dev/null; echo first > /data/generation"
  APP_ID="$("${COMPOSE[@]}" ps -q backup-app)"
  CID="$(find_container "$TARGET")"
  STORED_BEFORE="$(stored_files "$APP_ID")"

  step "Cancel a backup while it holds the container stopped"
  BID="$(start_backup local "$CID" '"pause_mode":"stop"')"
  await_stopped "$TARGET" "$STOP_WAIT_TENTHS" || fail "the backup never stopped the container"
  CODE="$(curl -sS -o /dev/null -w '%{http_code}' "${auth[@]}" -X POST "$BASE/api/backups/$BID/cancel")"
  [ "$CODE" = "$ACCEPTED" ] || fail "the cancel was not accepted ($CODE)"
  # The engine ends a cancelled run as failed, and the queue then records the cancel.
  STATE=""
  for attempt in $(seq 1 "$CANCEL_SETTLE_SECONDS"); do
    STATE="$(catalog_field "$BID" 'd["status"]' 2>/dev/null || true)"
    [ "$STATE" = "canceled" ] && break
    sleep 1
  done
  [ "$STATE" = "canceled" ] || fail "the cancel came too late or was lost: the backup ended as $STATE"

  step "It let the container go, kept nothing in the store, and owes nothing"
  await_running "$TARGET" 60 || fail "the cancelled backup left the container stopped"
  [ "$(stored_files "$APP_ID")" = "$STORED_BEFORE" ] || fail "the cancelled backup left files in the store: $(stored_files "$APP_ID" | tr '\n' ' ')"
  [ -z "$(owed_cleanup "$TARGET" id)" ] || fail "the cancelled backup left cleanup owed: $(owed_cleanup "$TARGET" outcome)"

  step "The next backup of it works"
  GOOD="$(verified_backup local "$CID" '"pause_mode":"stop"')"

  step "Cancel a restore after its safety snapshot, while it is at work"
  docker exec "$TARGET" sh -c 'echo second > /data/generation'
  EXECUTION="$(begin_restore "$GOOD" "\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"database\":false,\"snapshot\":true")"
  await_log "$GOOD" "Safety snapshot created" "$SNAPSHOT_WAIT_FIFTHS" || fail "the restore never took its safety snapshot"
  SNAPSHOT="$(safety_snapshot_of "$GOOD")" || fail "the log does not name the safety snapshot"
  CODE="$(curl -sS -o /dev/null -w '%{http_code}' "${auth[@]}" -X POST "$BASE/api/restores/$GOOD/cancel")"
  [ "$CODE" = "$ACCEPTED" ] || fail "the cancel was not accepted ($CODE)"
  OUTCOME="$(await_restore "$GOOD" "$EXECUTION")"
  [ "$OUTCOME" = "canceled" ] || fail "the cancel came too late or was lost: the restore ended as $OUTCOME"

  step "It says where it stopped and names the snapshot that undoes it"
  MESSAGE="$(restore_field "$GOOD" "$EXECUTION" message)"
  echo "  $MESSAGE" | cut -c1-300
  case "$MESSAGE$(run_log "$GOOD")" in
    *"${SNAPSHOT:0:$SNAPSHOT_SHORT_LENGTH}"*) ;;
    *) fail "a cancelled restore should name its safety snapshot ${SNAPSHOT:0:$SNAPSHOT_SHORT_LENGTH}" ;;
  esac
  [ -z "$(owed_cleanup "$TARGET" id)" ] || echo "  still owed: $(owed_cleanup "$TARGET" outcome)"
  echo "  the container is $(docker inspect -f '{{.State.Status}}' "$TARGET") after the cancel"

  step "Restoring that snapshot puts back what was there before the restore"
  finished_restore "$SNAPSHOT" "\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"database\":false,\"snapshot\":false"
  [ "$(file_in "$VOL" generation)" = "second" ] || fail "the data is not what it was before the restore: '$(file_in "$VOL" generation)'"
  has_own_marker "$VOL" "$ROLE_TARGET" || fail "the volume's marker is not its own: $(marker_in "$VOL")"

  printf '\033[1;32mE2E PASSED (cancellation): a cancelled backup and a cancelled restore each stopped, said so, and left a way back.\033[0m\n'
}

# ── case: two-hosts ──────────────────────────────────────────────────────────

case_two_hosts() {
  local ROLE_FIRST="$SECOND_HOST_ROLE_FIRST" ROLE_SECOND="$SECOND_HOST_ROLE_SECOND"
  local SECOND_TARGET="$TARGET-second" SECOND_VOLUME="$VOL-second"
  local NODE FIRST_BID SECOND_BID FIRST_PRINT SECOND_PRINT STARTED
  needs_second_host
  CASE_CLEANUP="forget_second_host"
  SECOND_HOST_CONTAINERS=("$TARGET" "$SECOND_TARGET")
  SECOND_HOST_VOLUMES=("$VOL" "$SECOND_VOLUME")
  EXTRA_CONTAINERS+=("$SECOND_TARGET")
  EXTRA_VOLUMES+=("$SECOND_VOLUME")

  step "Add the second host to DockBack, over SSH"
  NODE="$(add_second_host second-host ssh "$E2E_SECOND_HOST_SSH" "$(as_json_string "$E2E_SECOND_HOST_SSH_KEY")")"

  step "A container of the second host, backed up from there"
  on_second owned_volume "$SECOND_VOLUME" "$ROLE_SECOND"
  on_second docker run -d --name "$SECOND_TARGET" -v "$SECOND_VOLUME":/data "$SECOND_HOST_FIXTURE_IMAGE" sh -c 'echo from-the-second-host > /data/origin; exec sleep 900' >/dev/null
  SECOND_BID="$(verified_backup "$NODE" "$(app_id_on "$NODE" "$SECOND_TARGET")")"
  SECOND_PRINT="$(on_second fingerprint_of "$SECOND_VOLUME")"

  step "Recover the second host's container on the first, which has never held it"
  finished_restore "$SECOND_BID" "$(recreate_on local "$SECOND_BID")"
  [ "$(fingerprint_of "$SECOND_VOLUME")" = "$SECOND_PRINT" ] || fail "the first host does not hold the second host's data"
  [ "$(marker_in "$SECOND_VOLUME")" = "$(owner_marker "$SECOND_VOLUME" "$ROLE_SECOND")" ] || fail "the recovered volume's marker is not the second host's"
  await_running "$SECOND_TARGET" 30 || fail "the recovered container is not running on the first host"

  step "A container of the first host, backed up there"
  owned_volume "$VOL" "$ROLE_FIRST"
  docker run -d --name "$TARGET" -v "$VOL":/data "$SECOND_HOST_FIXTURE_IMAGE" sh -c 'echo from-the-first-host > /data/origin; exec sleep 900' >/dev/null
  # By its exact name: the second host's container, recovered here, shares the prefix.
  FIRST_BID="$(verified_backup local "$(app_id_on local "$TARGET")")"
  FIRST_PRINT="$(fingerprint_of "$VOL")"
  STARTED="$(docker inspect -f '{{.State.StartedAt}}' "$TARGET")"

  step "Recover it on the second host, which has never held it"
  finished_restore "$FIRST_BID" "$(recreate_on "$NODE" "$FIRST_BID")"
  [ "$(on_second fingerprint_of "$VOL")" = "$FIRST_PRINT" ] || fail "the second host does not hold the first host's data"
  [ "$(on_second marker_in "$VOL")" = "$(owner_marker "$VOL" "$ROLE_FIRST")" ] || fail "the recovered volume's marker is not the first host's: $(on_second marker_in "$VOL")"
  on_second await_running "$TARGET" 30 || fail "the recovered container is not running on the second host"
  [ "$(docker inspect -f '{{.State.StartedAt}}' "$TARGET")" = "$STARTED" ] || fail "recovering elsewhere disturbed the container on the first host"
  [ "$(fingerprint_of "$VOL")" = "$FIRST_PRINT" ] || fail "recovering elsewhere changed the data on the first host"

  step "Lose the second host's own container and volume there, and recover them in place"
  on_second docker rm -f "$SECOND_TARGET" >/dev/null
  on_second docker volume rm "$SECOND_VOLUME" >/dev/null
  finished_restore "$SECOND_BID" "$(recreate_on "$NODE" "$SECOND_BID")"
  [ "$(on_second fingerprint_of "$SECOND_VOLUME")" = "$SECOND_PRINT" ] || fail "the second host's data did not come back"
  [ "$(on_second marker_in "$SECOND_VOLUME")" = "$(owner_marker "$SECOND_VOLUME" "$ROLE_SECOND")" ] || fail "the recovered volume's marker is not the second host's"
  on_second await_running "$SECOND_TARGET" 30 || fail "the recovered container is not running on the second host"

  step "Neither recovery crossed over: each host's own volume still carries its own marker"
  [ "$(marker_in "$VOL")" = "$(owner_marker "$VOL" "$ROLE_FIRST")" ] || fail "the first host's volume changed hands: $(marker_in "$VOL")"
  [ "$(on_second marker_in "$SECOND_VOLUME")" = "$(owner_marker "$SECOND_VOLUME" "$ROLE_SECOND")" ] || fail "the second host's volume changed hands"

  printf '\033[1;32mE2E PASSED (two-hosts): each host recovered the other'"'"'s container, and the second recovered its own after losing it.\033[0m\n'
}

# ── case: mutual-tls-host ────────────────────────────────────────────────────

case_mutual_tls_host() {
  local CERTIFICATES="${E2E_SECOND_HOST_CERTIFICATES:-}" NODE BID PRINT
  needs_second_host
  CASE_CLEANUP="forget_second_host"
  SECOND_HOST_CONTAINERS=("$TARGET")
  SECOND_HOST_VOLUMES=("$VOL")

  step "Add the second host to DockBack, over mutual TLS"
  NODE="$(add_second_host second-host-tls mtls "$E2E_SECOND_HOST" "$(as_json_string "$CERTIFICATES/ca.pem" "$CERTIFICATES/cert.pem" "$CERTIFICATES/key.pem")")"

  step "A container of that host, backed up over that connection"
  on_second owned_volume "$VOL" "$SECOND_HOST_ROLE_SECOND"
  on_second docker run -d --name "$TARGET" -v "$VOL":/data "$SECOND_HOST_FIXTURE_IMAGE" sleep 900 >/dev/null
  on_second docker exec "$TARGET" sh -c 'echo from-the-second-host > /data/origin'
  BID="$(verified_backup "$NODE" "$(app_id_on "$NODE" "$TARGET")")"
  PRINT="$(on_second fingerprint_of "$VOL")"

  step "Lose its data there, and restore it over that connection"
  on_second docker exec "$TARGET" sh -c 'echo lost > /data/origin'
  on_second restarted_and_unchanged "$TARGET" "$VOL" origin lost
  finished_restore "$BID" "\"node_id\":\"$NODE\",\"target_id\":\"$(app_id_on "$NODE" "$TARGET")\",\"volumes\":true,\"database\":false,\"snapshot\":false"
  [ "$(on_second fingerprint_of "$VOL")" = "$PRINT" ] || fail "the data did not come back over mutual TLS"
  on_second holds_exactly "$VOL" origin from-the-second-host || fail "the restored file is not the one that was backed up"
  [ "$(on_second marker_in "$VOL")" = "$(owner_marker "$VOL" "$SECOND_HOST_ROLE_SECOND")" ] || fail "the volume's marker is not its own: $(on_second marker_in "$VOL")"

  printf '\033[1;32mE2E PASSED (mutual-tls-host): a host reached over mutual TLS was backed up and restored over that connection.\033[0m\n'
}

# ── case: object-lock ────────────────────────────────────────────────────────

case_object_lock() {
  local LOCKED_BUCKET="locked-$SUFFIX" VERSIONED_BUCKET="versioned-$SUFFIX"
  local LOCKED_NAME="e2e-locked" VERSIONED_NAME="e2e-versioned" LOCK_MODE="compliance" LOCK_DAYS=1
  local SECONDS_PER_DAY=86400 CLOCK_SLACK_SECONDS=600 COPY_WAIT_ATTEMPTS=30
  local CID BID LOCKED VERSIONED VERSION KEY LOCK_UNTIL LOCK_EXPECTED REPLY FOREIGN attempt
  EXTRA_CONTAINERS+=("$S3_SERVER")
  # copy_field <destination-id> <field> — this destination's copy of the backup, as the catalog has it.
  copy_field() {
    catalog_field "$BID" '([l for l in json.loads(d["locations"]) if l.get("dest_id")=="'"$1"'"] or [{}])[0].get("'"$2"'","")'
  }
  # copy_to <destination-id> — back the target up and send a copy there; set BID, VERSION and KEY to what was recorded.
  copy_to() {
    BID="$(verified_backup local "$CID")"
    curl -fsS "${auth[@]}" -X POST "$BASE/api/backups/$BID/mirror" -d "{\"destinations\":[\"$1\"]}" >/dev/null
    for attempt in $(seq 1 "$COPY_WAIT_ATTEMPTS"); do
      VERSION="$(copy_field "$1" version_id)"
      [ -z "$VERSION" ] || break
      sleep 2
    done
    [ -n "$VERSION" ] || fail "the copy was not recorded with a version (the catalog says '$(copy_field "$1" status)'): $(run_log "$BID" | grep '^ERR' | tail -n 1)"
    KEY="$(version_field "$2" "$VERSION" Key)"
    [ -n "$KEY" ] || fail "the bucket does not hold the version the catalog recorded: $VERSION"
    echo "  $KEY, version $VERSION"
  }

  step "A fixture S3 server with one versioned bucket and one locked bucket"
  start_s3_server
  s3api create-bucket --bucket "$VERSIONED_BUCKET" >/dev/null || fail "could not create the versioned bucket"
  s3api put-bucket-versioning --bucket "$VERSIONED_BUCKET" --versioning-configuration Status=Enabled || fail "could not turn versioning on"
  s3api create-bucket --bucket "$LOCKED_BUCKET" --object-lock-enabled-for-bucket >/dev/null || fail "could not create the locked bucket"
  VERSIONED="$(add_bucket "$VERSIONED_NAME" "$VERSIONED_BUCKET")" || fail "could not add the versioned destination"
  LOCKED="$(add_bucket "$LOCKED_NAME" "$LOCKED_BUCKET" "\"object_lock\":\"$LOCK_MODE\",\"lock_days\":\"$LOCK_DAYS\"")" || fail "could not add the locked destination"
  owned_volume "$VOL" "$ROLE_TARGET"
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sleep 900 >/dev/null
  docker exec "$TARGET" sh -c 'echo first > /data/generation'
  CID="$(find_container "$TARGET")"

  step "Versions: a copy in the versioned bucket is recorded with the version the bucket gave it"
  copy_to "$VERSIONED" "$VERSIONED_BUCKET"
  [ "$(copy_field "$VERSIONED" immutable)" != "True" ] || fail "a copy in a bucket without a lock is recorded as immutable"

  step "A newer object at the same key, then a delete marker on top: the copy is still read by its recorded version"
  # /etc/hostname is a file every client container has; what matters is that it is not the backup.
  FOREIGN="$(s3api put-object --bucket "$VERSIONED_BUCKET" --key "$KEY" --body /etc/hostname --query VersionId --output text)" \
    || fail "could not write a newer object at the key"
  s3api delete-object --bucket "$VERSIONED_BUCKET" --key "$KEY" >/dev/null || fail "could not put a delete marker on the key"
  docker exec "$TARGET" sh -c 'echo second > /data/generation'
  restarted_and_unchanged "$TARGET" "$VOL" generation second
  finished_restore "$BID" "\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"database\":false,\"snapshot\":false,\"source\":\"$VERSIONED\""
  holds_exactly "$VOL" generation first || fail "the restore from the versioned bucket did not bring the backup's data back"
  has_own_marker "$VOL" "$ROLE_TARGET" || fail "the volume's marker is not its own: $(marker_in "$VOL")"

  step "Deleting the backup removes the version on record, and no other"
  REPLY="$(curl -fsS "${auth[@]}" -X DELETE "$BASE/api/backups/$BID")"
  [ "$(printf '%s' "$REPLY" | jget 'd["status"]')" = "deleted" ] || fail "the delete should have finished: $REPLY"
  [ -z "$(version_field "$VERSIONED_BUCKET" "$VERSION" VersionId)" ] || fail "the recorded version is still in the versioned bucket"
  [ -n "$(version_field "$VERSIONED_BUCKET" "$FOREIGN" VersionId)" ] || fail "the delete removed a version DockBack never wrote"

  step "Object Lock: a copy in the locked bucket is recorded as locked, and the bucket agrees"
  copy_to "$LOCKED" "$LOCKED_BUCKET"
  LOCK_UNTIL="$(copy_field "$LOCKED" lock_until)"
  LOCK_EXPECTED="$(( $(date +%s) + LOCK_DAYS * SECONDS_PER_DAY ))"
  [ "$(copy_field "$LOCKED" immutable)" = "True" ] || fail "the locked copy is not recorded as immutable"
  [ "$LOCK_UNTIL" -gt "$((LOCK_EXPECTED - CLOCK_SLACK_SECONDS))" ] || fail "the recorded lock ends before $LOCK_DAYS day(s) from now: $LOCK_UNTIL"
  [ "$LOCK_UNTIL" -lt "$((LOCK_EXPECTED + CLOCK_SLACK_SECONDS))" ] || fail "the recorded lock ends after $LOCK_DAYS day(s) from now: $LOCK_UNTIL"
  [ "$(s3api get-object-retention --bucket "$LOCKED_BUCKET" --key "$KEY" --version-id "$VERSION" --query Retention.Mode --output text | tr '[:upper:]' '[:lower:]')" = "$LOCK_MODE" ] \
    || fail "the bucket does not hold the copy under $LOCK_MODE retention"

  step "The bucket's own keys cannot delete the locked version"
  s3api delete-object --bucket "$LOCKED_BUCKET" --key "$KEY" --version-id "$VERSION" >/dev/null 2>&1 \
    && fail "the fixture server deleted a locked version, so it enforces nothing and this proves nothing"
  [ -n "$(version_field "$LOCKED_BUCKET" "$VERSION" VersionId)" ] || fail "the locked version is gone"

  step "Deleting the backup says the locked copy is kept, and keeps it"
  REPLY="$(curl -fsS "${auth[@]}" -X DELETE "$BASE/api/backups/$BID")"
  echo "  the delete answered: $REPLY" | cut -c1-400
  [ "$(printf '%s' "$REPLY" | jget 'd["status"]')" = "incomplete" ] || fail "a delete that cannot remove a locked copy should answer incomplete"
  [ "$(printf '%s' "$REPLY" | jget '" ".join(k["location"] for k in d["kept"])')" = "$LOCKED_NAME" ] || fail "the reply should name the locked copy, and only it"
  [ -n "$(version_field "$LOCKED_BUCKET" "$VERSION" VersionId)" ] || fail "the locked version is gone"
  [ "$(catalog_field "$BID" 'd["status"]')" = "deleting" ] || fail "the backup should stay listed while its locked copy remains"

  printf '\033[1;32mE2E PASSED (object-lock): a versioned copy was read and removed by the version on record, and a locked copy outlived its own delete.\033[0m\n'
}

# ── case: fixtures-<release> ─────────────────────────────────────────────────

SELECTED_DESTINATION_NAME="selected"
PARENTLESS_DESTINATION_NAME="parentless"
FOREIGN_KEY_REASON="foreign key"

case_release_fixtures() {
  local release="$1"
  local FULL="dback-e2e-full-$SUFFIX" CHAIN="dback-e2e-chain-$SUFFIX" DATABASE="dback-e2e-database-$SUFFIX"
  local PARTIAL="dback-e2e-partial-$SUFFIX" SEALED="dback-e2e-sealed-$SUFFIX"
  local BUNDLED_IMAGE="$UNPULLABLE_REGISTRY/dback-e2e-bundled:$SUFFIX" UNBUNDLED_IMAGE="$UNPULLABLE_REGISTRY/dback-e2e-unbundled:$SUFFIX"
  local SELECTED_PATH="$DESTINATION_INSIDE/$SELECTED_DESTINATION_NAME" PARENTLESS_PATH="$DESTINATION_INSIDE/$PARENTLESS_DESTINATION_NAME"
  local RELEASE_DEST DEST PARENTLESS_DEST FOREIGN_DEST APP_ID ADOPTION OFFLINE
  local FULL_ID ROOT_ID DELTA_ID DATABASE_ID PARTIAL_ID SEALED_ID ROOT_KEY
  local FULL_CONTAINER CHAIN_CONTAINER DATABASE_CONTAINER PARTIAL_CONTAINER SEALED_CONTAINER
  local OFFLINE_KEY OTHER_OFFLINE_KEY SEALED_FINGERPRINT MASTER_FINGERPRINT CHAIN_AT_DELTA DELTA_KEY REPLY
  EXTRA_CONTAINERS+=("$FULL" "$CHAIN" "$DATABASE" "$PARTIAL" "$SEALED")
  EXTRA_VOLUMES+=("$FULL-data" "$CHAIN-data" "$DATABASE-data" "$PARTIAL-keep" "$PARTIAL-skip" "$SEALED-data")
  CASE_CLEANUP=forget_data_proof
  ADOPTION="$(mktemp)"
  HOSTDIR="$(mktemp -d /tmp/dback-e2e-proof-XXXXXX)"
  OFFLINE="$HOSTDIR/destination"

  # fixture_backup <container id> [more JSON members] — a backup the release makes and
  # sends to the selected destination; print its id.
  fixture_backup() {
    local id state
    id="$(api POST /api/backups "{\"node_id\":\"local\",\"container_id\":\"$1\",\"compression\":\"balanced\",\"destinations\":[\"$RELEASE_DEST\"]${2:+,$2}}" | jget 'd["backup_id"]')"
    state="$(await_backup "$id")"
    [ "$state" = "success/verified" ] || fail "release $release did not make the fixture: $state: $(catalog_field "$id" 'd.get("error","")')"
    await_copy "$id" "$RELEASE_DEST"
    printf '%s' "$id"
  }
  # manifest_field <backup-id> <python expression over m> — one thing the manifest in the catalog says.
  manifest_field() { catalog_field "$1" '(lambda m: '"$2"')(json.loads(d["manifest_json"]))'; }
  # skip_reasons — why the adoption left a copy out, one "key: reason" per line.
  skip_reasons() { jget '"\n".join(s["key"]+": "+s["reason"] for s in d.get("skips") or [])' < "$ADOPTION"; }
  # restored_in_place <backup-id> <container id> <more JSON members> — a restore over the container that is there.
  restored_in_place() {
    finished_restore "$1" "\"node_id\":\"local\",\"target_id\":\"$2\",\"snapshot\":false,\"source\":\"$DEST\",$3"
  }

  # adopted <backup-id> — the catalog holds it as a finished backup whose one copy is on the selected destination.
  adopted() {
    local state
    state="$(catalog_field "$1" 'd["status"]' 2>/dev/null || true)"
    [ "$state" = "success" ] || fail "the catalog does not hold it (${state:-no such backup}). Left out: $(skip_reasons | head -n 5)"
    [ "$(catalog_field "$1" '" ".join(l.get("dest_id","") for l in json.loads(d["locations"]))')" = "$DEST" ] \
      || fail "its copies are not the one on the selected destination: $(catalog_field "$1" 'd["locations"]')"
  }
  # checks_out <backup-id> <name for the evidence> — the destination's copy, read back and checked, passes.
  checks_out() {
    local passed
    passed="$(checked_copy "$1" "$DEST")"
    api GET "/api/backups/$1" | keep_evidence "catalog-$2.json" >/dev/null
    [ "$passed" = "True" ] || fail "the check of the copy ended as '${passed:-nothing recorded}': $(run_log "$1" | grep -E '^(ERR|WARN)' | tail -n 3)"
  }
  checked_backup_is_called_verified() {
    [ "$(copy_field "$FULL_ID" "$DEST" verify_ok)" = "True" ] || fail "the test is void: its copy did not pass the check"
    [ "$(catalog_field "$FULL_ID" 'd.get("verified","")')" = "verified" ] \
      || fail "its only copy passed the check, and the backup is still called '$(catalog_field "$FULL_ID" 'd.get("verified","")')' and graded $(catalog_field "$FULL_ID" '(d.get("confidence") or {}).get("grade","")'): $(catalog_field "$FULL_ID" '"; ".join((d.get("confidence") or {}).get("reasons") or [])')"
  }
  # opens_offline <backup-id> <tool arguments> — the offline tool opens the copy from the destination's files alone.
  opens_offline() {
    local key
    key="$(catalog_field "$1" 'd["storage_key"]')"
    python3 scripts/dockback-recover.py "${@:2}" --in "$OFFLINE/$SELECTED_DESTINATION_NAME/$key" --verify --out "$HOSTDIR/opened-$1.tar" >/dev/null \
      || fail "the offline tool could not open $key"
    tar -tf "$HOSTDIR/opened-$1.tar" manifest.json >/dev/null 2>&1 || fail "what it opened holds no manifest"
  }

  full_names_its_image() {
    [ "$(api GET "/api/backups/$FULL_ID/restore-readiness" | keep_evidence readiness-full.json | jget 'd.get("has_image_tar")')" = "True" ] \
      || fail "the readiness does not say the image is inside the backup"
  }
  full_comes_back_from_nothing() {
    docker rm -f "$FULL" >/dev/null
    docker volume rm "$FULL-data" >/dev/null
    docker image rm "$BUNDLED_IMAGE" >/dev/null
    finished_restore "$FULL_ID" "\"node_id\":\"local\",\"target_id\":\"$FULL_CONTAINER\",\"volumes\":true,\"database\":false,\"snapshot\":false,\"recreate\":true,\"source\":\"$DEST\""
    await_running "$FULL" 30 || fail "the container was not made again"
    [ "$(docker inspect -f '{{.Config.Image}}' "$FULL")" = "$BUNDLED_IMAGE" ] || fail "it runs another image: $(docker inspect -f '{{.Config.Image}}' "$FULL")"
    [ "$(file_in "$FULL-data" kept)" = "full-$SUFFIX" ] || fail "its data did not come back: '$(file_in "$FULL-data" kept)'"
    has_own_marker "$FULL-data" "$ROLE_TARGET" || fail "the volume's marker is not its own: $(marker_in "$FULL-data")"
  }
  delta_names_its_parent() {
    [ "$(manifest_field "$DELTA_ID" 'm.get("incremental", False)')" = "True" ] || fail "the catalog no longer says it is a delta"
    [ "$(manifest_field "$DELTA_ID" 'm.get("parent", "")')" = "$ROOT_ID" ] || fail "it names another parent: $(manifest_field "$DELTA_ID" 'm.get("parent", "")')"
    adopted "$ROOT_ID"
  }
  chain_comes_back() {
    docker exec "$CHAIN" sh -c 'cd /data && find . -mindepth 1 -delete'
    restored_in_place "$DELTA_ID" "$CHAIN_CONTAINER" '"volumes":true,"database":false'
    [ "$(fingerprint_of "$CHAIN-data")" = "$CHAIN_AT_DELTA" ] || fail "the volume is not what the delta captured: $(docker exec "$CHAIN" ls -A /data | tr '\n' ' ')"
  }
  chain_opens_offline() {
    local key
    key="$(catalog_field "$DELTA_ID" 'd["storage_key"]')"
    python3 scripts/dockback-recover.py --key "$DOCKBACK_ENCRYPTION_KEY" --in "$OFFLINE/$SELECTED_DESTINATION_NAME/$key" \
      --apply-chain "$(dirname "$OFFLINE/$SELECTED_DESTINATION_NAME/$key")" --out "$HOSTDIR/chain" >/dev/null || fail "the offline tool could not resolve the chain"
    [ -f "$HOSTDIR/chain/APPLY_ORDER.txt" ] || fail "it wrote no order to apply the generations in"
  }
  unbundled_image_is_named_missing() {
    docker rm -f "$PARTIAL" >/dev/null
    docker image rm "$UNBUNDLED_IMAGE" >/dev/null
    REPLY="$(api GET "/api/backups/$PARTIAL_ID/restore-readiness" | keep_evidence readiness-unbundled.json)"
    [ "$(printf '%s' "$REPLY" | jget 'd.get("image_ok")')" = "False" ] || fail "the readiness says the image can be had: $(printf '%s' "$REPLY" | cut -c1-300)"
    [ "$(printf '%s' "$REPLY" | jget 'd.get("image","")')" = "$UNBUNDLED_IMAGE" ] || fail "it does not name the image the backup needs"
    has_own_marker "$PARTIAL-keep" "$ROLE_TARGET" || fail "asking changed the volume"
  }
  database_comes_back() {
    docker exec "$DATABASE" psql -U postgres -q -c 'drop table proof' >/dev/null
    [ -z "$(database_rows "$DATABASE")" ] || fail "the test is void: the table is still there"
    restored_in_place "$DATABASE_ID" "$DATABASE_CONTAINER" '"volumes":false,"database":true'
    await_database_rows "$DATABASE" "$DATABASE_ROWS" || fail "the rows did not come back: '$(database_rows "$DATABASE")'"
  }
  partial_says_what_was_left_out() {
    [ "$(listed_field "$PARTIAL_ID" '(b.get("summary") or {}).get("partial")')" = "True" ] || fail "the list of backups does not mark it as partial"
    manifest_field "$PARTIAL_ID" 'json.dumps(m.get("skipped_mounts"))' | grep -q '/skip' || fail "the manifest does not name the mount left out"
  }
  partial_comes_back() {
    docker exec "$PARTIAL" sh -c 'echo lost > /keep/file; echo changed-since > /skip/file'
    restored_in_place "$PARTIAL_ID" "$PARTIAL_CONTAINER" '"volumes":true,"database":false'
    [ "$(file_in "$PARTIAL-keep" file)" = "kept" ] || fail "the mount it holds did not come back: '$(file_in "$PARTIAL-keep" file)'"
    [ "$(file_in "$PARTIAL-skip" file)" = "changed-since" ] || fail "the mount it left out was written to: '$(file_in "$PARTIAL-skip" file)'"
    has_own_marker "$PARTIAL-skip" "$ROLE_BYSTANDER" || fail "the left-out volume's marker is not its own"
  }
  sealed_names_its_key() {
    [ -n "$(manifest_field "$SEALED_ID" 'm.get("wrapped_key_pub", "")')" ] || fail "the manifest holds no key sealed to the offline key"
    api GET "/api/backups/$SEALED_ID/restore-readiness" | keep_evidence readiness-sealed.json >/dev/null
    api GET "/api/backups/$SEALED_ID" | keep_evidence catalog-sealed.json | grep -q "$SEALED_FINGERPRINT" \
      || fail "nothing the catalog says of it names the offline key it needs ($SEALED_FINGERPRINT)"
  }
  sealed_refuses_without_its_key() {
    local code outcome="" execution
    docker exec "$SEALED" sh -c 'echo tampered > /data/secret'
    execution="$(openssl rand -hex 16)"
    code="$(request_restore "$SEALED_ID" "$execution" "\"node_id\":\"local\",\"target_id\":\"$SEALED_CONTAINER\",\"volumes\":true,\"database\":false,\"snapshot\":false,\"source\":\"$DEST\"")"
    case "$code" in 2*) outcome="$(await_restore "$SEALED_ID" "$execution")" ;; esac
    [ "$outcome" != "ok" ] || fail "a sealed backup was restored without the offline key"
    [ "$(file_in "$SEALED-data" secret)" = "tampered" ] || fail "the refused restore changed the data: '$(file_in "$SEALED-data" secret)'"
    echo "    refused with HTTP $code ${outcome:+and outcome $outcome}: $(cut -c1-200 "$RESTORE_REPLY")"
  }
  # key_opens <offline key> — what DockBack answers when asked whether that key opens the sealed backup.
  key_opens() { api POST "/api/backups/$SEALED_ID/verify-key" "{\"private_key\":\"$1\",$CONFIRM_PASSWORD}"; }
  sealed_tells_keys_apart() {
    REPLY="$(key_opens "$OFFLINE_KEY")"
    [ "$(printf '%s' "$REPLY" | jget 'd["ok"]')" = "True" ] || fail "the key that sealed it was not accepted: $REPLY"
    [ "$(printf '%s' "$REPLY" | jget 'd["fingerprint"]')" = "$SEALED_FINGERPRINT" ] || fail "it was accepted as another keypair's: $REPLY"
    REPLY="$(key_opens "$OTHER_OFFLINE_KEY")"
    [ "$(printf '%s' "$REPLY" | jget 'd["ok"]')" = "False" ] || fail "another offline key was accepted: $REPLY"
  }
  sealed_stays_shut_to_the_master_key() {
    local key
    key="$(catalog_field "$SEALED_ID" 'd["storage_key"]')"
    if python3 scripts/dockback-recover.py --key "$DOCKBACK_ENCRYPTION_KEY" --in "$OFFLINE/$SELECTED_DESTINATION_NAME/$key" --out "$HOSTDIR/opened-by-master.tar" >/dev/null 2>&1; then
      fail "the master key alone opened a backup sealed to the offline key"
    fi
  }
  sealed_comes_back_with_its_key() {
    docker exec "$SEALED" sh -c 'echo tampered > /data/secret'
    restored_in_place "$SEALED_ID" "$SEALED_CONTAINER" "\"volumes\":true,\"database\":false,\"private_key\":\"$OFFLINE_KEY\""
    [ "$(file_in "$SEALED-data" secret)" = "sealed-$SUFFIX" ] || fail "its data did not come back: '$(file_in "$SEALED-data" secret)'"
  }
  sealed_check_claims_no_content() {
    case "$(api GET "/api/backups/$SEALED_ID")" in
      *archive-complete*) fail "the catalog says the content was read, which nothing can do without the offline key" ;;
    esac
  }
  parentless_delta_is_not_restorable() {
    local state code outcome="" execution before
    state="$(catalog_field "$DELTA_ID" 'd["status"]' 2>/dev/null || true)"
    if [ "$state" != "success" ]; then
      echo "    left out of the catalog: $(skip_reasons | grep -F "$DELTA_KEY" || echo no reason given)"
      return 0
    fi
    before="$(fingerprint_of "$CHAIN-data")"
    execution="$(openssl rand -hex 16)"
    code="$(request_restore "$DELTA_ID" "$execution" "\"node_id\":\"local\",\"target_id\":\"$CHAIN_CONTAINER\",\"volumes\":true,\"database\":false,\"snapshot\":false")"
    case "$code" in 2*) outcome="$(await_restore "$DELTA_ID" "$execution")" ;; esac
    [ "$outcome" != "ok" ] || fail "a delta whose parent is nowhere was adopted and restored as if it were whole"
    echo "    adopted, and its restore refused with HTTP $code ${outcome:+and outcome $outcome}: $(cut -c1-200 "$RESTORE_REPLY")"
    [ "$(fingerprint_of "$CHAIN-data")" = "$before" ] || fail "the restore that could not finish changed the volume"
  }
  parentless_delta_is_said_to_be_incomplete() {
    local state
    state="$(catalog_field "$DELTA_ID" 'd["status"]' 2>/dev/null || true)"
    [ "$state" = "success" ] || return 0
    state="$(checked_copy "$DELTA_ID" "$PARENTLESS_DEST")"
    api GET "/api/backups/$DELTA_ID" | keep_evidence catalog-parentless-delta.json >/dev/null
    [ "$state" != "True" ] || fail "a check of a delta whose parent is nowhere passed, and nothing the catalog says of it names the missing parent"
  }
  another_key_adopts_nothing() {
    [ "$(jget 'd["adopted"]' < "$ADOPTION")" = "0" ] || fail "an installation with another master key adopted $(jget 'd["adopted"]' < "$ADOPTION") copies"
    [ "$(known_backups)" = "0" ] || fail "its catalog now holds backups it cannot open"
  }
  another_key_is_told_which_key() {
    [ "$(jget 'len(d.get("skips") or [])' < "$ADOPTION")" != "0" ] || fail "nothing was left out, so nothing says why"
    [ "$(jget 'len([s for s in d["skips"] if s["reason"] != "'"$FOREIGN_KEY_REASON"'"])' < "$ADOPTION")" = "0" ] \
      || fail "not every copy was left out for its key: $(skip_reasons | grep -v "$FOREIGN_KEY_REASON" | head -n 3)"
    [ "$(jget '" ".join(sorted(set(s.get("key_fingerprint","") for s in d["skips"])))' < "$ADOPTION")" = "$MASTER_FINGERPRINT" ] \
      || fail "the copies left out do not name the key that opens them ($MASTER_FINGERPRINT): $(jget 'sorted(set(s.get("key_fingerprint","") for s in d["skips"]))' < "$ADOPTION")"
  }

  step "Start $release beside the build under test, with the same master key and the same destination"
  start_release "$release"
  RELEASE_DEST="$(on_release add_local_destination "$SELECTED_DESTINATION_NAME" "$SELECTED_PATH")" || fail "release $release would not take the destination"

  step "The fixtures: files with their image, a chain, a database, a mount left out, and data to seal"
  fixture_image "$BUNDLED_IMAGE"
  fixture_image "$UNBUNDLED_IMAGE"
  owned_volume "$FULL-data" "$ROLE_TARGET"
  docker run -d --name "$FULL" -v "$FULL-data":/data "$BUNDLED_IMAGE" sleep 3600 >/dev/null
  docker exec "$FULL" sh -c "echo full-$SUFFIX > /data/kept"
  owned_volume "$CHAIN-data" "$ROLE_TARGET"
  docker run -d --name "$CHAIN" -v "$CHAIN-data":/data "$FIXTURE_FILES_IMAGE" sleep 3600 >/dev/null
  docker exec "$CHAIN" sh -c 'echo one > /data/changed; echo gone-later > /data/removed; echo same > /data/steady'
  fixture_database "$DATABASE" "$DATABASE-data"
  owned_volume "$PARTIAL-keep" "$ROLE_TARGET"
  owned_volume "$PARTIAL-skip" "$ROLE_BYSTANDER"
  docker run -d --name "$PARTIAL" -v "$PARTIAL-keep":/keep -v "$PARTIAL-skip":/skip "$UNBUNDLED_IMAGE" sleep 3600 >/dev/null
  docker exec "$PARTIAL" sh -c 'echo kept > /keep/file; echo left-out > /skip/file'
  owned_volume "$SEALED-data" "$ROLE_TARGET"
  docker run -d --name "$SEALED" -v "$SEALED-data":/data "$FIXTURE_FILES_IMAGE" sleep 3600 >/dev/null
  docker exec "$SEALED" sh -c "echo sealed-$SUFFIX > /data/secret"
  FULL_CONTAINER="$(on_release find_container "$FULL")"
  CHAIN_CONTAINER="$(on_release find_container "$CHAIN")"
  DATABASE_CONTAINER="$(on_release find_container "$DATABASE")"
  PARTIAL_CONTAINER="$(on_release find_container "$PARTIAL")"
  SEALED_CONTAINER="$(on_release find_container "$SEALED")"

  step "$release makes them: a full with its image inside, a full and its delta, a database, a partial"
  FULL_ID="$(on_release fixture_backup "$FULL_CONTAINER" '"save_image":true')"
  on_release api PUT "/api/nodes/local/containers/$CHAIN_CONTAINER/backup-options" '{"incremental":true,"incremental_full_every":5,"compression":"balanced"}' >/dev/null \
    || fail "release $release would not turn incremental on"
  ROOT_ID="$(on_release fixture_backup "$CHAIN_CONTAINER")"
  sleep 2
  docker exec "$CHAIN" sh -c 'echo two > /data/changed; rm /data/removed; echo new > /data/added'
  CHAIN_AT_DELTA="$(fingerprint_of "$CHAIN-data")"
  DELTA_ID="$(on_release fixture_backup "$CHAIN_CONTAINER")"
  [ "$(on_release catalog_field "$DELTA_ID" 'json.loads(d["manifest_json"]).get("incremental", False)')" = "True" ] \
    || fail "the fixture is void: release $release made a second full and not a delta"
  ROOT_KEY="$(on_release catalog_field "$ROOT_ID" 'd["storage_key"]')"
  DELTA_KEY="$(on_release catalog_field "$DELTA_ID" 'd["storage_key"]')"
  MASTER_FINGERPRINT="$(on_release catalog_field "$ROOT_ID" 'json.loads(d["manifest_json"]).get("key_fingerprint","")')"
  DATABASE_ID="$(on_release fixture_backup "$DATABASE_CONTAINER")"
  PARTIAL_ID="$(on_release fixture_backup "$PARTIAL_CONTAINER" '"mounts":["/keep"]')"

  step "$release is put in write-only mode, and seals one more to an offline key that is kept here"
  REPLY="$(on_release api POST /api/security/write-only/enable "{$CONFIRM_PASSWORD}")" || fail "release $release would not turn write-only mode on"
  OFFLINE_KEY="$(printf '%s' "$REPLY" | jget 'd["private_key"]')"
  SEALED_FINGERPRINT="$(printf '%s' "$REPLY" | jget 'd["fingerprint"]')"
  SEALED_ID="$(on_release fixture_backup "$SEALED_CONTAINER")"
  [ -n "$(on_release catalog_field "$SEALED_ID" 'json.loads(d["manifest_json"]).get("wrapped_key_pub","")')" ] \
    || fail "the fixture is void: release $release did not seal the backup to the offline key"
  echo "  full $FULL_ID, chain $ROOT_ID then $DELTA_ID, database $DATABASE_ID, partial $PARTIAL_ID, sealed $SEALED_ID to key $SEALED_FINGERPRINT"

  step "The catalog is deleted: the release's stack goes with its database and its own store"
  end_release
  [ -z "$(docker volume ls -q --filter "label=com.docker.compose.project=$RELEASE_PROJECT")" ] || fail "the release's volumes are still there"
  [ "$(known_backups)" = "0" ] || fail "the test is void: the build under test already knows backups"
  in_destination "cp -a '$SELECTED_DESTINATION_NAME' '$PARENTLESS_DESTINATION_NAME' && rm -f '$PARENTLESS_DESTINATION_NAME/$ROOT_KEY'*"
  in_destination "test ! -e '$PARENTLESS_DESTINATION_NAME/$ROOT_KEY' && test -e '$PARENTLESS_DESTINATION_NAME/$DELTA_KEY'" \
    || fail "the test is void: the second folder should hold the delta and not its parent"
  in_destination 'find . -type f | sort' | keep_evidence destination-files.txt | sed 's/^/    /'
  APP_ID="$("${COMPOSE[@]}" ps -q backup-app)"
  docker cp "$APP_ID:$DESTINATION_INSIDE" "$OFFLINE" >/dev/null 2>&1 || fail "could not copy the destination's files out"

  step "The build under test, which never saw them made, adopts what the destination holds"
  DEST="$(add_local_destination "$SELECTED_DESTINATION_NAME" "$SELECTED_PATH")" || fail "could not add the destination"
  api POST "/api/destinations/$DEST/adopt" | keep_evidence adoption.json > "$ADOPTION" || fail "the adoption was refused"
  echo "  adopted $(jget 'd["adopted"]' < "$ADOPTION"), left out $(jget 'd["skipped"]' < "$ADOPTION")"
  skip_reasons | sed 's/^/    left out: /'

  step "Ordinary encrypted, full"
  cell "full" "adopted from the destination with no catalog" adopted "$FULL_ID"
  cell "full" "the destination's copy checks out" checks_out "$FULL_ID" full
  cell "full" "and the backup is then no longer called unverified" checked_backup_is_called_verified
  cell "full" "its envelope opens it offline, from the destination's files alone" opens_offline "$FULL_ID" --key "$DOCKBACK_ENCRYPTION_KEY"
  cell "full" "comes back with container, volume and image all gone" full_comes_back_from_nothing

  step "Incremental"
  cell "incremental" "the delta is adopted" adopted "$DELTA_ID"
  cell "incremental" "the delta names its parent, and the parent is adopted too" delta_names_its_parent
  cell "incremental" "the delta's copy checks out" checks_out "$DELTA_ID" delta
  cell "incremental" "the offline tool resolves the chain from the destination's files alone" chain_opens_offline
  cell "incremental" "the volume comes back as the delta captured it, from both generations" chain_comes_back

  step "Native-only"
  cell "native-only" "adopted from the destination with no catalog" adopted "$DATABASE_ID"
  cell "native-only" "the destination's copy checks out" checks_out "$DATABASE_ID" database
  cell "native-only" "the rows come back from the dump alone" database_comes_back

  step "Partial scope"
  cell "partial" "adopted from the destination with no catalog" adopted "$PARTIAL_ID"
  cell "partial" "the destination's copy checks out" checks_out "$PARTIAL_ID" partial
  cell "partial" "the catalog still says what was left out" partial_says_what_was_left_out
  cell "partial" "the mount it holds comes back, and the one left out is not written to" partial_comes_back

  step "Image requirements"
  cell "image" "one that is inside the backup is said to be" full_names_its_image
  cell "image" "one that is gone and is not inside is named before anything is touched" unbundled_image_is_named_missing

  step "Write-only"
  OTHER_OFFLINE_KEY="$(api POST /api/security/write-only/enable "{$CONFIRM_PASSWORD}" | jget 'd["private_key"]')" || fail "could not make a second offline key"
  api POST /api/security/write-only/disable "{$CONFIRM_PASSWORD}" >/dev/null || fail "could not turn write-only mode off again"
  cell "write-only" "adopted from the destination with no catalog" adopted "$SEALED_ID"
  cell "write-only" "the catalog names the offline key it needs" sealed_names_its_key
  cell "write-only" "the destination's copy checks out" checks_out "$SEALED_ID" sealed
  cell "write-only" "and nothing then says its content was read" sealed_check_claims_no_content
  cell "write-only" "the offline tool opens it with the offline key" opens_offline "$SEALED_ID" --key "$DOCKBACK_ENCRYPTION_KEY" --private-key "$OFFLINE_KEY"
  cell "write-only" "and not with the master key alone" sealed_stays_shut_to_the_master_key
  cell "write-only" "its own key is told from another" sealed_tells_keys_apart
  cell "write-only" "a restore without the offline key is refused and changes nothing" sealed_refuses_without_its_key
  cell "write-only" "comes back with the offline key" sealed_comes_back_with_its_key

  step "A destination that holds the delta and not its parent, adopted by an empty catalog"
  restart_with_empty_catalog
  PARENTLESS_DEST="$(add_local_destination "$PARENTLESS_DESTINATION_NAME" "$PARENTLESS_PATH")" || fail "could not add the destination"
  api POST "/api/destinations/$PARENTLESS_DEST/adopt" | keep_evidence adoption-parentless.json > "$ADOPTION" || fail "the adoption was refused"
  skip_reasons | sed 's/^/    left out: /'
  cell "chain" "a delta whose parent is nowhere is not restored as if it were whole" parentless_delta_is_not_restorable
  cell "chain" "and a check of it does not end as verified" parentless_delta_is_said_to_be_incomplete

  step "The same destination, adopted by an installation with another master key"
  restart_with_empty_catalog "$(openssl rand -hex 32)"
  FOREIGN_DEST="$(add_local_destination "$SELECTED_DESTINATION_NAME" "$SELECTED_PATH")" || fail "could not add the destination"
  api POST "/api/destinations/$FOREIGN_DEST/adopt" | keep_evidence adoption-other-key.json > "$ADOPTION" || fail "the adoption was refused"
  cell "key custody" "another master key adopts none of the copies" another_key_adopts_nothing
  cell "key custody" "each copy left out names the key that opens it" another_key_is_told_which_key

  rm -f "$ADOPTION"
  cells_verdict "what release $release left on the destination was adopted, checked and restored with its catalog gone."
}

# ── case: restore-targets ────────────────────────────────────────────────────
#
# The rule each kind of restore is held to. A restore puts back every file its backup
# holds, and leaves a file the backup does not hold where it is: it merges. It
# replaces whole only what it makes itself or what cannot be merged — the volumes of
# a copy, a database, and a path an incremental chain recorded as deleted.

case_restore_targets() {
  local OTHER="dback-e2e-other-$SUFFIX" COPY="dback-e2e-copy-$SUFFIX" DATABASE="dback-e2e-targetdb-$SUFFIX"
  local EXCLUDED="$VOL-excluded" SHARED="$VOL-shared" ALONE="dback-e2e-alone-$SUFFIX" EXTRA="$VOL-extra"
  local SCOPE='"mounts":["/data","/shared"]' IN_PLACE='"volumes":true,"database":false'
  local BACKED_UP="changed=original kept=original lost=original retired=old"
  local MERGED="changed=original kept=original lost=original retired=old stray=unexpected"
  local MERGED_BY_CHAIN="changed=original kept=original lost=original stray=unexpected"
  local ONE_FILE_BACK="changed=original kept=original retired=old stray=unexpected"
  local LEFT_OUT="file=edited-since stray=unexpected"
  local SHARED_MERGED="others-file=theirs others-stray=theirs-new targets-file=original"
  local ALONE_MERGED="changed=original lost=original stray=unexpected"
  local CID FULL_ID DELTA_ID QUIET_ID ALONE_ID DATABASE_CID DATABASE_ID ATTEMPT BEFORE_COPY volume
  EXTRA_CONTAINERS+=("$OTHER" "$COPY" "$DATABASE")
  EXTRA_VOLUMES+=("$EXCLUDED" "$SHARED" "$ALONE" "$EXTRA" "$DATABASE-data")
  CASE_CLEANUP=forget_data_proof

  # files_of <volume> — every file it holds but its marker, as "name=content" words in name order.
  files_of() {
    docker run --rm -v "$1":/owned:ro alpine sh -c "cd /owned && find . -type f ! -name '$OWNER_MARKER' | sort | while read -r file; do printf '%s=%s ' \"\${file#./}\" \"\$(cat \"\$file\")\"; done" | sed 's/ $//'
  }
  # disturb — what a restore finds: a file of the backup's edited and one gone, a file
  # no backup holds in every mount, and the other container's own file edited by it.
  disturb() {
    docker exec "$TARGET" sh -c 'echo edited > /data/changed; rm -f /data/lost; echo unexpected > /data/stray
      echo edited-since > /excluded/file; echo unexpected > /excluded/stray; echo edited > /shared/targets-file'
    docker exec "$OTHER" sh -c 'echo theirs-edited > /shared/others-file; echo theirs-new > /shared/others-stray'
  }
  # attempt <backup-id> <JSON members> — a restore that may or may not end well; ATTEMPT says which.
  attempt() {
    ATTEMPT="ok"
    ( FAILURE_SAYS="$CELL_FAILURE_SAYS"; finished_restore "$1" "\"node_id\":\"local\",\"snapshot\":false,$2" ) || ATTEMPT="did not end well"
  }
  # attempt_alone — the same for the backup of a volume by itself, whose record is
  # kept under a name of DockBack's own and not the one the caller gave the run.
  attempt_alone() {
    ATTEMPT="ok"
    (
      FAILURE_SAYS="$CELL_FAILURE_SAYS"
      case "$(request_restore "$ALONE_ID" "$(openssl rand -hex 16)" '"node_id":"local","snapshot":false,"volumes":true')" in
        2*) ;;
        *) fail "the restore was refused: $(cat "$RESTORE_REPLY")" ;;
      esac
      [ "$(await_restore "$ALONE_ID" "")" = "ok" ] || fail "the restore ended as $(restore_field "$ALONE_ID" "" outcome): $(restore_field "$ALONE_ID" "" message)"
    ) || ATTEMPT="did not end well"
  }
  ended_well() { [ "$ATTEMPT" = "ok" ] || fail "the restore $ATTEMPT"; }
  # holds <volume> <files> — the volume holds exactly these files, with this content.
  holds() {
    local found
    found="$(files_of "$1")"
    [ "$found" = "$2" ] || fail "it holds '$found' and not '$2'"
  }
  # the_three_volumes — one line for the state of everything the original mounts.
  the_three_volumes() { printf '%s %s %s' "$(fingerprint_of "$VOL")" "$(fingerprint_of "$EXCLUDED")" "$(fingerprint_of "$SHARED")"; }
  # mount_of <container> <path> — the volume the container has at that path.
  mount_of() { docker inspect -f '{{range .Mounts}}{{if eq .Destination "'"$2"'"}}{{.Name}}{{end}}{{end}}' "$1"; }
  # target_id — DockBack's id for the target as the daemon has it now, which a recreate changes.
  target_id() {
    local seen="" attempt
    for attempt in $(seq 1 "$NODE_DISCOVERY_ATTEMPTS"); do
      seen="$(find_container "$TARGET")"
      case "$(docker inspect -f '{{.Id}}' "$TARGET")" in "$seen"*) break ;; esac
      sleep 2
    done
    printf '%s' "$seen"
  }
  # in_place_cells <kind of restore> <files /data must hold>
  in_place_cells() {
    cell "$1" "the restore ends well" ended_well
    cell "$1" "what the backup holds is back, and a file it does not hold is left" holds "$VOL" "$2"
    cell "$1" "the mount left out of the backup is not written to" holds "$EXCLUDED" "$LEFT_OUT"
    cell "$1" "in the shared mount what the backup holds is put back, the other container's file too, and its new file is left" holds "$SHARED" "$SHARED_MERGED"
  }

  copy_holds_the_backup_and_no_more() { holds "$(mount_of "$COPY" /data)" "$BACKED_UP"; }
  copy_shares_no_volume() {
    for volume in $(docker inspect -f '{{range .Mounts}}{{.Name}} {{end}}' "$COPY"); do
      case "$volume" in "$VOL"|"$EXCLUDED"|"$SHARED") fail "the copy mounts the original's volume $volume" ;; esac
    done
  }
  original_is_as_it_was() { [ "$(the_three_volumes)" = "$BEFORE_COPY" ] || fail "making the copy changed a volume of the original"; }
  one_file_is_put_back() {
    api POST "/api/backups/$FULL_ID/restore-file" "{\"path\":\"/data/changed\",\"target_id\":\"$CID\",\"node_id\":\"local\"}" >/dev/null \
      || fail "the file was not put back"
  }
  unexpected_table_is_gone() {
    [ -z "$(docker exec "$DATABASE" psql -U postgres -Atqc "select to_regclass('public.stray')")" ] || fail "a table made after the backup is still there"
  }
  rows_are_back() { await_database_rows "$DATABASE" "$DATABASE_ROWS" || fail "the rows are '$(database_rows "$DATABASE")'"; }

  step "A target with its own data, a mount left out of the backup, and a mount another container writes to"
  owned_volume "$VOL" "$ROLE_TARGET"
  owned_volume "$EXCLUDED" "$ROLE_BYSTANDER"
  owned_volume "$SHARED" "$ROLE_BYSTANDER"
  docker run -d --name "$TARGET" -v "$VOL":/data -v "$EXCLUDED":/excluded -v "$SHARED":/shared alpine sleep 3600 >/dev/null
  docker run -d --name "$OTHER" -v "$SHARED":/shared alpine sleep 3600 >/dev/null
  docker exec "$TARGET" sh -c 'echo original > /data/changed; echo original > /data/kept; echo original > /data/lost; echo old > /data/retired
    echo original > /excluded/file; echo original > /shared/targets-file'
  docker exec "$OTHER" sh -c 'echo theirs > /shared/others-file'
  CID="$(find_container "$TARGET")"

  step "A full backup, then a delta that saw one file deleted"
  FULL_ID="$(verified_backup local "$CID" "$SCOPE")"
  api PUT "/api/nodes/local/containers/$CID/backup-options" '{"incremental":true,"incremental_full_every":5,"compression":"balanced"}' >/dev/null \
    || fail "could not turn incremental on"
  sleep 2
  docker exec "$TARGET" rm /data/retired
  DELTA_ID="$(verified_backup local "$CID" "$SCOPE")"
  [ "$(catalog_field "$DELTA_ID" 'json.loads(d["manifest_json"]).get("incremental", False)')" = "True" ] || fail "the test is void: no delta was made"

  step "In place, from the chain: the path the chain saw deleted is there again"
  disturb
  docker exec "$TARGET" sh -c 'echo returned > /data/retired'
  attempt "$DELTA_ID" "\"target_id\":\"$CID\",$IN_PLACE"
  in_place_cells "in place, incremental" "$MERGED_BY_CHAIN"

  step "In place, from the full backup"
  disturb
  attempt "$FULL_ID" "\"target_id\":\"$CID\",$IN_PLACE"
  in_place_cells "in place, full" "$MERGED"

  step "One file"
  disturb
  cell "one file" "the file asked for is put back" one_file_is_put_back
  cell "one file" "and nothing else in its mount is written or removed" holds "$VOL" "$ONE_FILE_BACK"
  cell "one file" "the mount left out of the backup is not written to" holds "$EXCLUDED" "$LEFT_OUT"

  step "The container made again, over the volumes that are there"
  disturb
  attempt "$FULL_ID" "\"target_id\":\"$CID\",$IN_PLACE,\"recreate\":true"
  in_place_cells "recreate" "$MERGED"
  CID="$(target_id)"

  step "A copy beside the original"
  disturb
  BEFORE_COPY="$(the_three_volumes)"
  attempt "$FULL_ID" "\"target_id\":\"$CID\",$IN_PLACE,\"as_name\":\"$COPY\",\"isolated\":true"
  for volume in $(docker inspect -f '{{range .Mounts}}{{.Name}} {{end}}' "$COPY" 2>/dev/null); do EXTRA_VOLUMES+=("$volume"); done
  cell "copy" "the restore ends well" ended_well
  cell "copy" "its data is what the backup holds and no more" copy_holds_the_backup_and_no_more
  cell "copy" "it mounts none of the original's volumes" copy_shares_no_volume
  cell "copy" "the original's volumes are as they were" original_is_as_it_was

  step "In place, from a delta taken when nothing had changed since the one before"
  verified_backup local "$CID" "$SCOPE" >/dev/null
  QUIET_ID="$(verified_backup local "$CID" "$SCOPE")"
  [ "$(catalog_field "$QUIET_ID" 'json.loads(d["manifest_json"]).get("incremental", False)')" = "True" ] || fail "the test is void: the last backup is not a delta"
  attempt "$QUIET_ID" "\"target_id\":\"$CID\",$IN_PLACE"
  cell "in place, incremental" "a delta taken when nothing had changed restores" ended_well

  step "A volume backed up by itself"
  owned_volume "$ALONE" "$ROLE_TARGET"
  docker run --rm -v "$ALONE":/owned alpine sh -c 'echo original > /owned/changed; echo original > /owned/lost'
  ALONE_ID="$(api POST "/api/nodes/local/orphan-volumes/$ALONE/backup" | jget 'd["backup_id"]')" || fail "the volume's backup was refused"
  [ "$(await_backup "$ALONE_ID")" = "success/verified" ] || fail "the volume's backup did not verify"
  docker run --rm -v "$ALONE":/owned alpine sh -c 'echo edited > /owned/changed; rm /owned/lost; echo unexpected > /owned/stray'
  attempt_alone
  cell "volume" "the restore ends well" ended_well
  cell "volume" "what the backup holds is back, and a file it does not hold is left" holds "$ALONE" "$ALONE_MERGED"

  step "A database, from its dump alone"
  owned_volume "$EXTRA" "$ROLE_BYSTANDER"
  docker run --rm -v "$EXTRA":/owned alpine sh -c 'echo original > /owned/file'
  fixture_database "$DATABASE" "$DATABASE-data" -v "$EXTRA":/extra
  DATABASE_CID="$(find_container "$DATABASE")"
  DATABASE_ID="$(verified_backup local "$DATABASE_CID")"
  docker exec "$DATABASE" psql -U postgres -q -c 'delete from proof where id = 2; create table stray(id int)' >/dev/null
  docker run --rm -v "$EXTRA":/owned alpine sh -c 'echo edited-since > /owned/file'
  attempt "$DATABASE_ID" "\"target_id\":\"$DATABASE_CID\",\"volumes\":false,\"database\":true"
  cell "database" "the restore ends well" ended_well
  cell "database" "the rows the backup holds are back" rows_are_back
  cell "database" "a table made after the backup is gone: a database is replaced whole" unexpected_table_is_gone
  cell "database" "the files of the container's other mount are not written to" holds "$EXTRA" "file=edited-since"

  cells_verdict "each kind of restore put back what its backup holds and left the rest, but for a copy and a database, which are made whole."
}

# ── case: adopted-versions ───────────────────────────────────────────────────

case_adopted_versions() {
  local BUCKET="adopted-$SUFFIX" BUCKET_NAME="e2e-adopted" COPY_WAIT_ATTEMPTS=30
  local CID BID DEST VERSION KEY NEWER ADOPTION attempt
  EXTRA_CONTAINERS+=("$S3_SERVER")
  CASE_CLEANUP=forget_data_proof
  ADOPTION="$(mktemp)"

  # adopt_bucket — the bucket added to a catalog that does not know it, and adopted; set DEST.
  adopt_bucket() {
    DEST="$(add_bucket "$BUCKET_NAME" "$BUCKET")" || fail "could not add the bucket"
    api POST "/api/destinations/$DEST/adopt" | keep_evidence "$1" > "$ADOPTION" || fail "the adoption was refused"
    echo "  adopted $(jget 'd["adopted"]' < "$ADOPTION"), left out $(jget 'd["skipped"]' < "$ADOPTION")"
  }
  # recorded_version — the version the catalog holds for the bucket's copy of the backup.
  recorded_version() {
    catalog_field "$BID" '([l.get("version_id","") for l in json.loads(d["locations"]) if l.get("dest_id")=="'"$DEST"'"] or [""])[0]' 2>/dev/null || true
  }
  is_adopted() { [ "$(catalog_field "$BID" 'd["status"]' 2>/dev/null || true)" = "success" ] || fail "the catalog does not hold the backup"; }
  version_is_recorded() { [ "$(recorded_version)" = "$VERSION" ] || fail "the catalog holds version '$(recorded_version)' for the copy, and the bucket gave it $VERSION"; }
  comes_back() {
    docker exec "$TARGET" sh -c 'echo second > /data/generation'
    restarted_and_unchanged "$TARGET" "$VOL" generation second
    finished_restore "$BID" "\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"database\":false,\"snapshot\":false,\"source\":\"$DEST\""
    holds_exactly "$VOL" generation first || fail "the backup's data did not come back: '$(file_in "$VOL" generation)'"
  }
  bucket_still_holds_it() { [ -n "$(version_field "$BUCKET" "$VERSION" VersionId)" ] || fail "the test is void: the bucket no longer holds the version"; }
  said_behind_marker() {
    local said
    said="$(jget 'd.get("behind_delete_markers")' < "$ADOPTION")"
    [ "$said" = "1" ] || fail "the scan said $said of its backups were behind delete markers, and the one it adopted was"
  }
  # answered_version — the version the bucket answers a read of the copy's key with.
  answered_version() { s3api head-object --bucket "$BUCKET" --key "$KEY" --query VersionId --output text; }

  step "A versioned bucket, and a backup whose copy there is recorded with its version"
  start_s3_server
  s3api create-bucket --bucket "$BUCKET" >/dev/null || fail "could not create the bucket"
  s3api put-bucket-versioning --bucket "$BUCKET" --versioning-configuration Status=Enabled || fail "could not turn versioning on"
  DEST="$(add_bucket "$BUCKET_NAME" "$BUCKET")" || fail "could not add the bucket"
  owned_volume "$VOL" "$ROLE_TARGET"
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sleep 3600 >/dev/null
  docker exec "$TARGET" sh -c 'echo first > /data/generation'
  CID="$(find_container "$TARGET")"
  BID="$(verified_backup local "$CID")"
  api POST "/api/backups/$BID/mirror" "{\"destinations\":[\"$DEST\"]}" >/dev/null
  for attempt in $(seq 1 "$COPY_WAIT_ATTEMPTS"); do
    VERSION="$(recorded_version)"
    [ -z "$VERSION" ] || break
    sleep 2
  done
  [ -n "$VERSION" ] || fail "the test is void: the copy was not recorded with a version"
  KEY="$(version_field "$BUCKET" "$VERSION" Key)"
  echo "  $KEY, version $VERSION"

  step "The catalog is deleted, and an empty one adopts the bucket"
  restart_with_empty_catalog
  adopt_bucket adoption-newest.json
  cell "versions" "a copy that is the newest object at its key is adopted" is_adopted
  cell "versions" "and is recorded with the version the bucket holds it under" version_is_recorded
  cell "versions" "and comes back from the bucket" comes_back

  step "A newer, empty object is written at the copy's key, and taken away again after the restore"
  NEWER="$(s3api put-object --bucket "$BUCKET" --key "$KEY" --query VersionId --output text)" || fail "could not write a newer object at $KEY"
  [ "$(answered_version)" = "$NEWER" ] && [ "$NEWER" != "$VERSION" ] || fail "the test is void: the key does not answer with a newer object ('$NEWER')"
  cell "versions" "and still comes back once a newer object sits at its key" comes_back
  s3api delete-object --bucket "$BUCKET" --key "$KEY" --version-id "$NEWER" >/dev/null || fail "could not take the newer object away again"
  [ "$(answered_version)" = "$VERSION" ] || fail "the test is void: the key does not answer with the copy's own version again"

  step "The same, after the bucket's objects were deleted: every version is still there, behind a delete marker"
  s3api list-objects-v2 --bucket "$BUCKET" --query 'Contents[].Key' --output text | tr '\t' '\n' | while read -r object; do
    s3api delete-object --bucket "$BUCKET" --key "$object" >/dev/null || fail "could not put a delete marker on $object"
  done
  restart_with_empty_catalog
  adopt_bucket adoption-behind-markers.json
  cell "versions" "the bucket still holds the copy's own version" bucket_still_holds_it
  cell "versions" "a copy behind a delete marker is found and adopted" is_adopted
  cell "versions" "and the scan says it was behind a delete marker" said_behind_marker
  cell "versions" "and it is recorded with the version it was written as" version_is_recorded
  cell "versions" "and it comes back from behind the marker" comes_back

  rm -f "$ADOPTION"
  cells_verdict "a versioned bucket gave its copies back to a catalog that had never seen them."
}

# ── the operations matrix ────────────────────────────────────────────────────

# begin_journey <name> [NAME=value ...] — start the browser on a journey of
# scripts/journeys. It reaches the stack the way an operator's browser does, on the
# published port, and is told nothing else about it.
begin_journey() {
  local name="$1" setting settings=()
  shift
  for setting in "$@"; do settings+=(--env "$setting"); done
  SHOWN="$(mktemp -d)"
  mkdir -p "$SHOWN/$ASKS_FOLDER_NAME" "$SHOWN/$ANSWERS_FOLDER_NAME"
  EXTRA_CONTAINERS+=("$JOURNEY_CONTAINER")
  docker run -d --name "$JOURNEY_CONTAINER" --network host --ipc host --user "$(id -u):$(id -g)" \
    -v "$PWD/$JOURNEYS_FOLDER":"$JOURNEYS_INSIDE":ro -v "$SHOWN":"$SHOWN_INSIDE" \
    --env "HOME=$JOURNEY_WORKPLACE_INSIDE" --env "JOURNEY_BASE=$BASE" --env "JOURNEY_SHOWN=$SHOWN_INSIDE" \
    --env "JOURNEY_USER=$DOCKBACK_ADMIN_USER" --env "JOURNEY_PASSWORD=$DOCKBACK_ADMIN_PASSWORD" \
    --env "JOURNEY_NODE=local" ${settings+"${settings[@]}"} \
    "$BROWSER_IMAGE" sh -c "mkdir -p $JOURNEY_WORKPLACE_INSIDE && cp $JOURNEYS_INSIDE/* $JOURNEY_WORKPLACE_INSIDE/ && cd $JOURNEY_WORKPLACE_INSIDE && npm ci --ignore-scripts --no-audit --no-fund >/dev/null && exec node $name.mjs" >/dev/null
}

journey_is_over() { [ "$(docker inspect -f '{{.State.Running}}' "$JOURNEY_CONTAINER" 2>/dev/null)" != "true" ]; }

# keep_shown — what the tabs showed, their pictures and the browser's own output,
# kept beside the logs when a run keeps logs.
keep_shown() {
  [ -n "${E2E_LOG_DIR:-}" ] || return 0
  mkdir -p "$E2E_LOG_DIR/$EVIDENCE_FOLDER_NAME"
  cp -r "$SHOWN"/. "$E2E_LOG_DIR/$EVIDENCE_FOLDER_NAME/"
  docker logs "$JOURNEY_CONTAINER" > "$E2E_LOG_DIR/$EVIDENCE_FOLDER_NAME/$JOURNEY_LOG_NAME" 2>&1 || true
}

# journey_is_void <why> — a journey that could not be walked proves nothing: the row
# stops, with what there is of it kept and what it changed in the stack undone.
journey_is_void() {
  keep_shown
  [ -z "$JOURNEY_UNDO" ] || "$JOURNEY_UNDO" || true
  fail "the test is void: $1: $(docker logs "$JOURNEY_CONTAINER" 2>&1 | tail -n "$JOURNEY_LOG_LINES")"
}

# when_asked <request> <command> [arguments] — wait until the journey asks for
# something only the harness can do, do it, and tell the journey it is done. What the
# journey wrote with its request is the command's last argument.
when_asked() {
  local request="$1" asked attempt
  shift
  asked="$SHOWN/$ASKS_FOLDER_NAME/$request"
  for attempt in $(seq 1 "$JOURNEY_ASK_WAIT_SECONDS"); do
    [ ! -e "$asked" ] || break
    ! journey_is_over || break
    sleep 1
  done
  [ -e "$asked" ] || journey_is_void "the journey never asked for '$request'"
  "$@" "$(cat "$asked")"
  : > "$SHOWN/$ANSWERS_FOLDER_NAME/$request"
}

# end_journey — wait for the browser to leave, and keep what its tabs showed.
end_journey() {
  local status
  status="$(timeout "$JOURNEY_TIME_LIMIT_SECONDS" docker wait "$JOURNEY_CONTAINER")" || journey_is_void "the journey never ended"
  [ "$status" = 0 ] || journey_is_void "the journey could not be walked"
  keep_shown
  docker rm -f "$JOURNEY_CONTAINER" >/dev/null
}

# shown_holds <python condition> [fact ...] — true when what the journey wrote down
# satisfies the condition, in which f is its facts by name. The facts named are
# printed when it does not hold: a cell that fails has to show what it saw.
SHOWN_FACT_PRINTED_CHARACTERS=700
shown_holds() {
  local condition="$1"
  shift
  SHOWN_FACT_PRINTED_CHARACTERS="$SHOWN_FACT_PRINTED_CHARACTERS" python3 - "$SHOWN/$SHOWN_FILE_NAME" "$condition" "$@" <<'PYTHON'
import json, os, sys, time
shown, condition, named = sys.argv[1], sys.argv[2], sys.argv[3:]
f = json.load(open(shown))["facts"]
if eval(condition):
    sys.exit(0)
for name in named:
    print("    %s = %s" % (name, json.dumps(f.get(name))[:int(os.environ["SHOWN_FACT_PRINTED_CHARACTERS"])]))
sys.exit(1)
PYTHON
}

# shown_says <fact> — one thing the journey wrote down, printed into the row's log.
shown_says() {
  python3 -c 'import json,sys;print("  %s = %s" % (sys.argv[2], json.dumps(json.load(open(sys.argv[1]))["facts"].get(sys.argv[2]))))' "$SHOWN/$SHOWN_FILE_NAME" "$1"
}

# history_matches <fact> — every tab's history lists the container's backups with the
# statuses the server records.
history_matches() { shown_holds 'all(listed == f["'"$1"'"]["server"] for listed in f["'"$1"'"].values())' "$1"; }

# backups_run_first <container-id> <command> — what a backup of the container runs
# inside it before it captures anything: nothing, when the command is empty.
backups_run_first() {
  local lines=""
  [ -z "$2" ] || lines="\"$2\""
  api PUT "/api/nodes/local/containers/$1/hooks" "{\"pre\":[$lines],$CONFIRM_PASSWORD}" >/dev/null
}

RELEASED_WAIT_SECONDS=120
owes_nothing() { [ -z "$(owed_cleanup "$TARGET" id)" ]; }
no_backup_is_running() { [ "$(api GET "/api/backups?node_id=local&page_size=100" | jget 'len([b for b in d["items"] if b["status"]=="running"])')" = 0 ]; }
a_backup_verifies() { verified_backup local "$1" >/dev/null; }
generation_is() { [ "$(file_in "$VOL" generation)" = "$1" ]; }

# released_cells <container-id> — once a journey is over DockBack holds nothing of
# the container's: it runs, nothing is owed to it, no backup of the node is still
# running, and a new backup of it starts and verifies.
released_cells() {
  cell "released" "the container runs" await_running "$TARGET" "$RELEASED_WAIT_SECONDS"
  cell "released" "DockBack owes it no cleanup" owes_nothing
  cell "released" "no backup is left running" no_backup_is_running
  cell "released" "a new backup of it starts and verifies" a_backup_verifies "$1"
}

# ── case: journey-backup ─────────────────────────────────────────────────────

# What a journey asks the harness for. scripts/journeys asks by the same names.
ASK_FAILING_BACKUP="the-next-backup-fails"
ASK_SLOW_BACKUP="the-next-backup-takes-a-while"
ASK_CANCEL_BACKUP="cancel-the-backup"
WATCHED_BACKUP_SECONDS=20
CANCELLED_BACKUP_SECONDS=45
BACKUPS_OF_THE_BACKUP_JOURNEY=4

cancel_backup() { api POST "/api/backups/$1/cancel" >/dev/null; }

case_journey_backup() {
  local CID
  owned_volume "$VOL" "$ROLE_TARGET"
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sh -c 'echo first > /data/generation; exec sleep 3600' >/dev/null
  CID="$(find_container "$TARGET")"
  backups_run_first "$CID" "sleep $WATCHED_BACKUP_SECONDS"

  step "Two tabs: one asks for backups of a container, the other only watches"
  begin_journey backup "JOURNEY_CONTAINER=$CID" "JOURNEY_TARGET=$TARGET"
  when_asked "$ASK_FAILING_BACKUP" backups_run_first "$CID" "false"
  when_asked "$ASK_SLOW_BACKUP" backups_run_first "$CID" "sleep $CANCELLED_BACKUP_SECONDS"
  when_asked "$ASK_CANCEL_BACKUP" cancel_backup
  end_journey
  shown_holds 'f["run_that_was_cancelled"]["server"][0]["status"] == "canceled"' run_that_was_cancelled \
    || fail "the test is void: the cancel came too late or was lost"

  step "What the tabs showed, beside what the server recorded"
  cell "two tabs" "the tab that never asked showed the backup running, with its output" \
    shown_holds 'f["watching_tab_showed_it_running"] and f["watching_tab_output_lines"] > 0' watching_tab_showed_it_running watching_tab_output_lines
  cell "statuses" "a backup that worked is announced as finished" \
    shown_holds 'f["run_that_worked"]["server"][0]["status"] == "success" and any("finished" in told for told in f["run_that_worked"]["told"])' run_that_worked
  cell "lost answer" "a backup asked for again after its answer was lost is one backup" \
    shown_holds 'len(f["lost_answer_backups"]) == 1 and len(f["history_at_the_end"]["server"]) == '"$BACKUPS_OF_THE_BACKUP_JOURNEY" lost_answer_could_ask_again lost_answer_backups history_at_the_end
  cell "lost answer" "the tab whose answer was lost showed the backup running all the same" \
    shown_holds 'f["lost_answer_tab_showed_it_running"]' lost_answer_tab_said lost_answer_tab_showed_it_running
  cell "statuses" "a backup that failed is announced as failed" \
    shown_holds 'f["run_that_failed"]["server"][0]["status"] == "failed" and any(" failed" in told for told in f["run_that_failed"]["told"])' run_that_failed
  cell "statuses" "a backup that was cancelled is announced as cancelled, not as failed" \
    shown_holds 'any("cancel" in told for told in f["run_that_was_cancelled"]["told"]) and not any(" failed" in told for told in f["run_that_was_cancelled"]["told"])' run_that_was_cancelled
  cell "statuses" "both tabs list the backups that worked as the server records them" history_matches history_after_the_runs_that_worked
  cell "statuses" "both tabs list all four backups as the server records them" history_matches history_at_the_end
  shown_says lost_answer_tab_said

  step "DockBack let go of what it held"
  backups_run_first "$CID" ""
  released_cells "$CID"
  cells_verdict "two tabs saw one container's backups the way the server recorded them."
}

# ── case: journey-restore ────────────────────────────────────────────────────

ASK_CANCEL_RESTORE="cancel-the-restore"
RESTORED_MEGABYTES=700
JOURNEY_SNAPSHOT_WAIT_FIFTHS=900
CAUGHT_UP_WITHIN_SECONDS=60

# cancel_restore_at_work <backup-id> — cancel a restore of the backup once it is past
# its safety snapshot.
cancel_restore_at_work() {
  await_log "$1" "Safety snapshot created" "$JOURNEY_SNAPSHOT_WAIT_FIFTHS" || journey_is_void "the restore never took its safety snapshot"
  api POST "/api/restores/$1/cancel" >/dev/null
}

# caught_up_in_time <fact> — the tab showed how the restore ended soon enough after
# it was back.
caught_up_in_time() {
  shown_holds 'f["'"$1"'"]["seconds_until_the_tab_caught_up"] is not None and f["'"$1"'"]["seconds_until_the_tab_caught_up"] <= '"$CAUGHT_UP_WITHIN_SECONDS" "$1"
}

case_journey_restore() {
  local CID BID
  owned_volume "$VOL" "$ROLE_TARGET"
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sleep 3600 >/dev/null
  docker exec "$TARGET" sh -c "dd if=/dev/urandom of=/data/large bs=1M count=$RESTORED_MEGABYTES 2>/dev/null; echo first > /data/generation"
  CID="$(find_container "$TARGET")"
  BID="$(verified_backup local "$CID")"
  docker exec "$TARGET" sh -c 'echo second > /data/generation'

  step "A tab starts a restore and is cut off from the server: once while it finishes, once while it is cancelled"
  begin_journey restore "JOURNEY_CONTAINER=$CID" "JOURNEY_TARGET=$TARGET"
  when_asked "$ASK_CANCEL_RESTORE" cancel_restore_at_work
  end_journey
  shown_holds 'f["restore_that_finished"]["server"]["outcome"] == "ok"' restore_that_finished \
    || fail "the test is void: the first restore did not end well"
  shown_holds 'f["restore_that_was_cancelled"]["server"]["outcome"] == "canceled"' restore_that_was_cancelled \
    || fail "the test is void: the cancel came too late or was lost"

  step "What the tab showed, beside the server's record"
  cell "disconnection" "a cut-off tab goes on showing its restore at work, and no ending of its own making" \
    shown_holds 'f["restore_that_finished"]["tab_while_cut_off"] == "running" and f["restore_that_was_cancelled"]["tab_while_cut_off"] == "running"' restore_that_finished restore_that_was_cancelled
  cell "disconnection" "a restore that finished meanwhile is shown as finished once the tab is back" \
    shown_holds 'f["restore_that_finished"]["tab_once_back"] == "ok"' restore_that_finished
  cell "disconnection" "and within $CAUGHT_UP_WITHIN_SECONDS seconds of being back" caught_up_in_time restore_that_finished
  cell "disconnection" "a restore that was cancelled meanwhile is shown as cancelled once the tab is back" \
    shown_holds 'f["restore_that_was_cancelled"]["tab_once_back"] == "canceled"' restore_that_was_cancelled
  cell "disconnection" "and within $CAUGHT_UP_WITHIN_SECONDS seconds of being back" caught_up_in_time restore_that_was_cancelled
  cell "statuses" "both tabs list the container's backups as the server records them" history_matches history_at_the_end

  step "DockBack let go of what it held"
  cell "released" "a new restore of the container starts and ends well" \
    finished_restore "$BID" "\"node_id\":\"local\",\"target_id\":\"$CID\",\"volumes\":true,\"database\":false,\"snapshot\":false"
  cell "released" "and puts back what the backup holds" generation_is first
  released_cells "$CID"
  cells_verdict "a tab that was cut off during a restore showed how it ended once it was back."
}

# ── case: journey-schedules ──────────────────────────────────────────────────

ASK_ONE_SCHEDULE="keep-one-schedule"
ASK_SLOW_BACKUPS="backups-take-a-while"
ASK_LONG_BACKUPS="backups-take-longer"
# How long a backup takes while another waits behind it: long enough for a tab to
# open the Backups page and read what it lists as waiting.
WAITED_BEHIND_SECONDS=45
# What the Backups page heads its list of one waiting backup with.
ONE_BACKUP_WAITING_SAYS="1 backup waiting to start"
# What the page's notice says of a waiting backup it cancelled, before the name.
WAITING_BACKUP_CANCELED_SAYS="Canceled the backup of"
# How the audit trail ends what it says of a backup that was cancelled while it waited.
CANCELLED_WHILE_WAITING_AUDITED_AS=", waiting to start"
FIRST_TIME_HOURS_AHEAD=6
LATER_TIME_HOURS_AHEAD=9
SECONDS_IN_AN_HOUR=3600
# What the page's notice says of a schedule the server would not write.
SCHEDULE_NOT_SAVED_SAYS="not saved"

# server_time_in <hours> — the server's wall clock that many hours from now, as HH:MM.
# Far enough ahead that the schedule does not come due while the row runs.
server_time_in() {
  python3 -c "import time;print(time.strftime('%H:%M', time.gmtime(time.time() + $SERVER_ZONE_SECONDS_FROM_UTC + $1 * $SECONDS_IN_AN_HOUR)))"
}

# keep_schedules <how many> — delete every schedule but the first so many.
keep_schedules() {
  local id
  for id in $(api GET /api/schedules | jget '" ".join(s["id"] for s in d['"$1"':])'); do
    api DELETE "/api/schedules/$id" >/dev/null
  done
}

case_journey_schedules() {
  local CID FIRST_TIME LATER_TIME
  owned_volume "$VOL" "$ROLE_TARGET"
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sh -c 'echo first > /data/generation; exec sleep 3600' >/dev/null
  CID="$(find_container "$TARGET")"
  FIRST_TIME="$(server_time_in "$FIRST_TIME_HOURS_AHEAD")"
  LATER_TIME="$(server_time_in "$LATER_TIME_HOURS_AHEAD")"
  # A new install has a schedule of its own, "Default". The journey starts from none.
  keep_schedules 0

  step "Two tabs on Settings → Schedules; the server's clock is in $SERVER_ZONE and the browser's in $BROWSER_ZONE"
  begin_journey schedules "JOURNEY_CONTAINER=$CID" "JOURNEY_TARGET=$TARGET" "JOURNEY_BROWSER_ZONE=$BROWSER_ZONE" \
    "JOURNEY_FIRST_TIME=$FIRST_TIME" "JOURNEY_LATER_TIME=$LATER_TIME"
  when_asked "$ASK_ONE_SCHEDULE" keep_schedules 1
  when_asked "$ASK_SLOW_BACKUPS" backups_run_first "$CID" "sleep $WATCHED_BACKUP_SECONDS"
  when_asked "$ASK_LONG_BACKUPS" backups_run_first "$CID" "sleep $WAITED_BEHIND_SECONDS"
  end_journey
  shown_holds '"running" in f["history_while_the_first_ran"]["server"]' history_while_the_first_ran \
    || fail "the test is void: no backup was at work when the tab's history was read"

  step "What the tabs showed, beside what the server holds"
  cell "lost answer" "a schedule saved again after its answer was lost is one schedule" \
    shown_holds 'len(f["after_saving_again"]["server"]) == 1' lost_save_tab_said after_saving_again
  cell "lost answer" "the tab lists the schedules the server holds" \
    shown_holds 'f["after_saving_again"]["tab"] == f["after_saving_again"]["server"]' after_saving_again
  cell "two tabs" "a change saved in one tab survives a save from a tab that had not seen it" \
    shown_holds '(lambda seen: seen["server"]["time"] == seen["time_saved_by_the_first_tab"])(f["after_a_save_that_had_not_seen_the_change"])' after_a_save_that_had_not_seen_the_change
  cell "two tabs" "the tab whose save was not written says so, and shows the schedule as the server holds it" \
    shown_holds '(lambda seen: any("'"$SCHEDULE_NOT_SAVED_SAYS"'" in said for said in seen["second_tab_said"]) and seen["second_tab"] == seen["server"])(f["after_a_save_that_had_not_seen_the_change"])' after_a_save_that_had_not_seen_the_change
  cell "two tabs" "its change, made again, is saved beside the other tab's" \
    shown_holds 'f["after_both_tabs_saved"]["server"] == f["after_both_tabs_saved"]["asked_for"]' after_both_tabs_saved
  cell "zones" "the server reads a schedule's time on its own clock" \
    shown_holds 'time.strftime("%H:%M", time.gmtime(f["next_run"]["server"] + '"$SERVER_ZONE_SECONDS_FROM_UTC"')) == f["next_run"]["time_field"]' next_run
  cell "zones" "the tab shows the next run at the instant the server holds" \
    shown_holds 'f["next_run"]["as_this_browser_writes_that_instant"] in f["next_run"]["tab"]' next_run
  cell "lost answer" "a run asked for again after its answer was lost is one run" \
    shown_holds 'f["run_now_asked_twice"]["backups_made"] == 1' run_now_asked_twice
  cell "statuses" "a tab lists the container's backups as the server records them while a run is at work" history_matches history_while_the_first_ran
  cell "statuses" "and both tabs do once every run is over" history_matches history_at_the_end
  cell "waiting list" "the Backups page lists the backup that waits behind another, with the schedule that queued it" \
    shown_holds '(lambda seen: len(seen["server"]) == 1 and seen["server"][0]["target"] == "'"$TARGET"'" and seen["server"][0]["schedule"] != "" and all(said in seen["tab"] for said in ("'"$ONE_BACKUP_WAITING_SAYS"'", seen["server"][0]["target"], seen["server"][0]["schedule"])))(f["while_a_backup_waited"])' while_a_backup_waited
  cell "waiting list" "and stops listing it once it has started, without being loaded again" \
    shown_holds 'f["once_the_waiting_backup_had_started"] == {"server": [], "tab": ""}' once_the_waiting_backup_had_started
  cell "waiting list" "Cancel on the list takes the waiting backup off the queue, and the page says so and stops listing it" \
    shown_holds '(lambda seen: seen["server"] == [] and seen["tab"] == "" and any("'"$WAITING_BACKUP_CANCELED_SAYS $TARGET"' on " in said for said in seen["tab_said"]))(f["a_waiting_backup_was_cancelled"])' a_waiting_backup_was_cancelled
  cell "waiting list" "the backup that was cancelled is never made" \
    shown_holds 'f["a_waiting_backup_was_cancelled"]["backups_made"] == 1' a_waiting_backup_was_cancelled
  cell "waiting list" "and the audit trail names the container it was for" \
    shown_holds 'any(said.startswith("'"$TARGET"' on ") and said.endswith("'"$CANCELLED_WHILE_WAITING_AUDITED_AS"'") for said in f["a_waiting_backup_was_cancelled"]["audited_as"])' a_waiting_backup_was_cancelled
  shown_says while_a_backup_waited
  shown_says a_waiting_backup_was_cancelled
  shown_says lost_save_tab_said
  shown_says after_a_save_that_had_not_seen_the_change
  shown_says after_both_tabs_saved
  shown_says next_run

  step "DockBack let go of what it held"
  keep_schedules 0
  backups_run_first "$CID" ""
  released_cells "$CID"
  cells_verdict "two tabs kept one schedule the way the server holds it."
}

# ── case: journey-node ───────────────────────────────────────────────────────

ASK_NODE_STOPS="the-node-stops-answering"
ASK_NODE_ANSWERS="the-node-answers-again"
# Who the journey watches for the node's new state. scripts/journeys/node.mjs writes
# them down under the same names.
WATCHED_SERVER="the_server"
WATCHED_DASHBOARD="the_dashboard_left_open"
WATCHED_SERVERS_PAGE="the_servers_page_left_open"
# DockBack asks every node each 20 seconds and gives it 25 to answer. A node that
# failed is asked again after a back-off of at most five minutes.
SERVER_SAYS_QUIET_WITHIN_SECONDS=90
SERVER_SAYS_ANSWERING_WITHIN_SECONDS=345
# The slowest way a page that follows the node learns of a change is its
# 60-second poll.
TAB_FOLLOWS_WITHIN_SECONDS=75
PAGE_ANSWERS_WITHIN_MILLISECONDS=10000
PROXY_CONTAINER=""

# The daemon is reached through the socket proxy. A paused proxy still accepts a
# connection and never answers on it, which is a daemon that has stopped answering.
node_stops_answering() { docker pause "$PROXY_CONTAINER" >/dev/null; }
node_answers_again() { docker unpause "$PROXY_CONTAINER" >/dev/null; }

# server_said_so_within <fact> <seconds> — the server held the node's new state that
# soon after the node changed.
server_said_so_within() {
  shown_holds '(lambda took: took is not None and took <= '"$2"')(f["'"$1"'"]["seconds_until_it_was_shown_by"]["'"$WATCHED_SERVER"'"])' "$1"
}

# tab_followed <fact> <who> — a tab left open showed the node's new state, and no
# later than TAB_FOLLOWS_WITHIN_SECONDS after the server held it.
tab_followed() {
  shown_holds '(lambda took: None not in (took["'"$2"'"], took["'"$WATCHED_SERVER"'"]) and took["'"$2"'"] - took["'"$WATCHED_SERVER"'"] <= '"$TAB_FOLLOWS_WITHIN_SECONDS"')(f["'"$1"'"]["seconds_until_it_was_shown_by"])' "$1"
}

# loaded_afresh_shows <fact> <state> — the Servers page, loaded afresh, shows the node
# in that state.
loaded_afresh_shows() { shown_holds 'f["'"$1"'"]["servers_page_loaded_afresh"] == "'"$2"'"' "$1"; }

# quiet_backup_is_accounted_for — a backup asked for while the node was quiet was
# refused with a reason, or was made; and none that was made is still running.
quiet_backup_is_accounted_for() {
  shown_holds '(lambda said, made: (said != "" or len(made) > 0) and all(backup["status"] != "running" for backup in made))(f["backup_asked_for_while_quiet"]["page_said"], f["backups_from_while_it_was_quiet"])' \
    backup_asked_for_while_quiet backups_from_while_it_was_quiet
}

case_journey_node() {
  local CID
  owned_volume "$VOL" "$ROLE_TARGET"
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sh -c 'echo first > /data/generation; exec sleep 3600' >/dev/null
  CID="$(find_container "$TARGET")"
  PROXY_CONTAINER="$("${COMPOSE[@]}" ps -q socket-proxy)"
  JOURNEY_UNDO=node_answers_again

  step "Three tabs are open while the node's daemon stops answering, and then answers again"
  begin_journey node "JOURNEY_CONTAINER=$CID" "JOURNEY_TARGET=$TARGET"
  when_asked "$ASK_NODE_STOPS" node_stops_answering
  when_asked "$ASK_NODE_ANSWERS" node_answers_again
  JOURNEY_UNDO=""
  end_journey

  step "What the tabs showed, beside what the server recorded"
  cell "quiet node" "the server marks the node unreachable within $SERVER_SAYS_QUIET_WITHIN_SECONDS seconds of it going quiet" \
    server_said_so_within node_went_quiet "$SERVER_SAYS_QUIET_WITHIN_SECONDS"
  cell "quiet node" "a tab left open on the Dashboard shows it within $TAB_FOLLOWS_WITHIN_SECONDS seconds of the server" \
    tab_followed node_went_quiet "$WATCHED_DASHBOARD"
  cell "quiet node" "a tab left open on the Servers page shows it within $TAB_FOLLOWS_WITHIN_SECONDS seconds of the server" \
    tab_followed node_went_quiet "$WATCHED_SERVERS_PAGE"
  cell "quiet node" "the Servers page shows it offline once it is loaded afresh" loaded_afresh_shows node_went_quiet offline
  cell "quiet node" "the pages that need no node answer within $PAGE_ANSWERS_WITHIN_MILLISECONDS milliseconds meanwhile" \
    shown_holds 'all(took is not None and took <= '"$PAGE_ANSWERS_WITHIN_MILLISECONDS"' for took in f["pages_while_the_node_is_quiet"].values())' pages_while_the_node_is_quiet
  cell "quiet node" "a backup asked for meanwhile is refused with a reason or is made, and none is left running" quiet_backup_is_accounted_for
  cell "answering again" "the server marks the node reachable within $SERVER_SAYS_ANSWERING_WITHIN_SECONDS seconds of it answering again" \
    server_said_so_within node_answered_again "$SERVER_SAYS_ANSWERING_WITHIN_SECONDS"
  cell "answering again" "a tab left open on the Dashboard shows it within $TAB_FOLLOWS_WITHIN_SECONDS seconds of the server" \
    tab_followed node_answered_again "$WATCHED_DASHBOARD"
  cell "answering again" "a tab left open on the Servers page shows it within $TAB_FOLLOWS_WITHIN_SECONDS seconds of the server" \
    tab_followed node_answered_again "$WATCHED_SERVERS_PAGE"
  cell "answering again" "the Servers page shows it healthy once it is loaded afresh" loaded_afresh_shows node_answered_again healthy
  cell "statuses" "a backup asked for afterwards works" \
    shown_holds 'f["backup_afterwards"][0]["status"] == "success"' backup_afterwards
  cell "statuses" "both tabs list the container's backups as the server records them" history_matches history_at_the_end
  shown_says node_went_quiet
  shown_says backup_asked_for_while_quiet
  shown_says node_answered_again

  step "DockBack let go of what it held"
  released_cells "$CID"
  cells_verdict "the open tabs followed a node that stopped answering and came back."
}

# ── the security matrix ──────────────────────────────────────────────────────
#
# What the audit took from reading the source, asked of a running stack: the limits
# DockBack runs under as the daemon and the kernel report them, who can reach it and
# its socket proxy, and what the proxy lets through.

# app_process — DockBack's process, by the number the host knows it by.
app_process() { docker inspect -f '{{.State.Pid}}' "$SHIPPED_APP"; }

# inspected_holds <container or image> <python condition> — true when the daemon's
# own record of it satisfies the condition, in which c is that record.
inspected_holds() {
  docker inspect "$1" | python3 -c 'import json,sys;c=json.load(sys.stdin)[0];sys.exit(0 if eval(sys.argv[1]) else 1)' "$2"
}

# address_on <container> <network> — the container's address on that network.
address_on() { docker inspect -f "{{(index .NetworkSettings.Networks \"$2\").IPAddress}}" "$1"; }

# ── case: shipped-limits ─────────────────────────────────────────────────────

APP_PROGRAM="dockback"
PROBE_IMAGE="alpine:3.20"
DAEMON_PROGRAM="dockerd"
SYSTEM_CALLS_FROM_THE_START="from-the-start.txt"
SYSTEM_CALLS_AT_WORK="at-work.txt"
TRACER_WAIT_SECONDS=15
# A program of the fixture image that makes a system call the profile does not list.
CALL_OFF_THE_LIST=(ionice)
REFUSED_BY_THE_PROFILE="Operation not permitted"
TRACES=""
TRACER=""
SYSTEM_CALL_FACTS=""
APP_IDENTITIES="65532 65532 65532 65532"
NO_CAPABILITIES="0000000000000000"
CAPABILITY_SETS=(CapInh CapPrm CapEff CapBnd CapAmb)
SECCOMP_FILTERS="2"
READ_ONLY_PLACES=(/ /app /etc /home/nonroot)
WRITE_PROBE="dback-e2e-write-probe"
HEALTHY_WAIT_SECONDS=90
IMAGE_FACTS=""

# image_facts — what the image holds that can be run, and how its one program was
# built, read out of the program itself. A file's execute bit says little in an image
# without a shell, so a program is a file the kernel would load, and a script counts
# when the image also holds the interpreter its first line names.
image_facts() {
  local holder
  holder="$(docker create "$SHIPPED_IMAGE")"
  docker export "$holder" | python3 /dev/fd/3 "$APP_PROGRAM" 3<<'PYTHON'
import json, struct, sys, tarfile

BUILD_INFO_MAGIC = b"\xff Go buildinf:"
BUILD_INFO_FLAGS_AT = 15
BUILD_INFO_HEADER = 32
STRINGS_ARE_INLINE = 2
MODULE_INFO_SENTINEL = 16
PROGRAM_HEADERS_AT, PROGRAM_HEADER_SIZE_AT = 0x20, 0x36
INTERPRETER, DYNAMIC = 3, 2
LOADED_BY_THE_KERNEL = b"\x7fELF"
RUN_BY_AN_INTERPRETER = b"#!"
FIRST_LINE_BYTES = 256


def uvarint(data, at):
    value = shift = 0
    while True:
        byte = data[at]
        at += 1
        value |= (byte & 0x7F) << shift
        if byte < 0x80:
            return value, at
        shift += 7


def inline_string(data, at):
    length, at = uvarint(data, at)
    return data[at:at + length], at + length


def build_info(program):
    start = program.find(BUILD_INFO_MAGIC)
    if start < 0 or not program[start + BUILD_INFO_FLAGS_AT] & STRINGS_ARE_INLINE:
        return "", {}
    version, at = inline_string(program, start + BUILD_INFO_HEADER)
    module, _ = inline_string(program, at)
    lines = module[MODULE_INFO_SENTINEL:-MODULE_INFO_SENTINEL].decode().splitlines()
    settings = [line.split("\t", 1)[1] for line in lines if line.startswith("build\t")]
    return version.decode(), dict(setting.split("=", 1) for setting in settings if "=" in setting)


def program_header_types(program):
    offset = struct.unpack_from("<Q", program, PROGRAM_HEADERS_AT)[0]
    size, count = struct.unpack_from("<HH", program, PROGRAM_HEADER_SIZE_AT)
    return [struct.unpack_from("<I", program, offset + index * size)[0] for index in range(count)]


def interpreter_of(first_line):
    words = first_line[len(RUN_BY_AN_INTERPRETER):].split(b"\n")[0].split()
    return words[0].decode().lstrip("/") if words else ""


programs, interpreters, names, program = [], {}, set(), b""
with tarfile.open(fileobj=sys.stdin.buffer, mode="r|") as files:
    for entry in files:
        names.add(entry.name)
        if not entry.isfile():
            continue
        content = files.extractfile(entry)
        start = content.read(FIRST_LINE_BYTES)
        if start.startswith(RUN_BY_AN_INTERPRETER):
            interpreters[entry.name] = interpreter_of(start)
        if not start.startswith(LOADED_BY_THE_KERNEL):
            continue
        programs.append(entry.name)
        if entry.name == sys.argv[1]:
            program = start + content.read()
version, settings = build_info(program)
types = program_header_types(program) if program else [INTERPRETER]
print(json.dumps({"programs": sorted(programs), "scripts": interpreters,
                  "scripts_it_could_run": sorted(name for name, interpreter in interpreters.items() if interpreter in names),
                  "go": version, "settings": settings, "static": INTERPRETER not in types and DYNAMIC not in types}))
PYTHON
  docker rm "$holder" >/dev/null
}

# image_holds <python condition> — true when what image_facts read satisfies it.
image_holds() {
  python3 -c 'import json,sys;i=json.load(open(sys.argv[1]));sys.exit(0 if eval(sys.argv[2]) else 1)' "$IMAGE_FACTS" "$1"
}

# pinned_go — the Go release the Dockerfile builds with.
pinned_go() { sed -n 's/^FROM .*golang:\([0-9.]*\)-.*/\1/p' Dockerfile; }

runs_under_the_shipped_profile() {
  docker inspect "$SHIPPED_APP" | python3 -c '
import json, sys
applied = [option for option in json.load(sys.stdin)[0]["HostConfig"]["SecurityOpt"] if option.startswith("seccomp=")]
shipped = json.load(open(sys.argv[1]))
sys.exit(0 if len(applied) == 1 and json.loads(applied[0].split("=", 1)[1]) == shipped else 1)' "$SHIPPED_SECCOMP_PROFILE"
}

# kernel_says <field> — what the host's kernel says of DockBack's process.
kernel_says() { sed -n "s/^$1:[[:space:]]*//p" "/proc/$(app_process)/status" | tr -s '[:space:]' ' ' | sed 's/ $//'; }

holds_no_capability() {
  local held
  for held in "${CAPABILITY_SETS[@]}"; do
    [ "$(kernel_says "$held")" = "$NO_CAPABILITIES" ] || return 1
  done
}

root_is_mounted_read_only() { awk '$5 == "/" { print $6 }' "/proc/$(app_process)/mountinfo" | grep -qw ro; }

# refuses_a_file_in <folder inside the container> — the folder is there, and a file
# cannot be made in it, by root of the host reaching in through the process's own root.
refuses_a_file_in() {
  local folder="/proc/$(app_process)/root$1"
  [ -d "$folder" ] || return 1
  ! ( : > "$folder/$WRITE_PROBE" ) 2>/dev/null
}

takes_no_file_on_its_root() {
  local place
  for place in "${READ_ONLY_PLACES[@]}"; do
    refuses_a_file_in "$place" || return 1
  done
}

passes_its_own_health_check() {
  local attempt
  for attempt in $(seq 1 "$HEALTHY_WAIT_SECONDS"); do
    [ "$(docker inspect -f '{{.State.Health.Status}}' "$SHIPPED_APP")" != healthy ] || return 0
    sleep 1
  done
  return 1
}

# trace <file> <process> — from now on, every system call of that process, of its
# threads and of whatever it starts is written to the file. The tracer is the
# run's own and looks at processes of the run's own host.
trace() {
  local attempt
  strace -f -qq --pidns-translation -o "$TRACES/$1" -p "$2" 2>/dev/null &
  TRACER=$!
  for attempt in $(seq 1 "$TRACER_WAIT_SECONDS"); do
    [ ! -s "$TRACES/$1" ] || return 0
    sleep 1
  done
  fail "the test is void: the tracer wrote nothing of process $2"
}

end_trace() {
  [ -n "$TRACER" ] || return 0
  kill -INT "$TRACER" 2>/dev/null || true
  wait "$TRACER" 2>/dev/null || true
  TRACER=""
}

# system_call_facts — the two traces read back: which system calls DockBack asked
# for, how often, and which of them the shipped profile does not list. The first
# trace followed the daemon while DockBack was started again, so it holds other
# programs too and DockBack's part begins where the kernel is asked to run it. The
# second followed DockBack alone.
system_call_facts() {
  python3 - "$SHIPPED_SECCOMP_PROFILE" "/$APP_PROGRAM" "$TRACES/$SYSTEM_CALLS_FROM_THE_START" "$TRACES/$SYSTEM_CALLS_AT_WORK" <<'PYTHON'
import collections, json, re, sys

profile, program, from_the_start, at_work = sys.argv[1:5]
LET_THROUGH = "SCMP_ACT_ALLOW"
STARTS_A_PROGRAM = "execve"
MAKES_A_TASK = {"clone", "clone3", "fork", "vfork"}
CALL_BEGINS = re.compile(r"^(\d+)\s+([a-z_0-9]+)\(")
CALL_GOES_ON = re.compile(r"^(\d+)\s+<\.\.\. ([a-z_0-9]+) resumed>")
ANSWERED = re.compile(r" = (-?\d+|\?)(?: (E[A-Z]+))?[^=]*$")
TASK_MADE = re.compile(r" = \d+ /\* (\d+) in strace's PID NS \*/\s*$")

listed = {name for rule in json.load(open(profile))["syscalls"] if rule["action"] == LET_THROUGH for name in rule["names"]}
asked = {from_the_start: collections.Counter(), at_work: collections.Counter()}
off_the_list = collections.defaultdict(collections.Counter)
started = []


def read(trace, all_of_it_is_the_program):
    tasks = set()
    for line in open(trace, errors="replace"):
        begins = CALL_BEGINS.match(line)
        found = begins or CALL_GOES_ON.match(line)
        if not found:
            continue
        task, name = found.groups()
        if begins and name == STARTS_A_PROGRAM and '("%s"' % program in line:
            tasks.add(task)
            started.append(line.split("(", 1)[1].split(", 0x")[0])
            continue
        if not all_of_it_is_the_program and task not in tasks:
            continue
        if begins:
            asked[trace][name] += 1
        answered = ANSWERED.search(line)
        if not answered:
            continue
        made = TASK_MADE.search(line)
        if name in MAKES_A_TASK and made:
            tasks.add(made.group(1))
        if name not in listed:
            off_the_list[name][answered.group(2) or answered.group(1)] += 1


read(from_the_start, False)
read(at_work, True)
everything = asked[from_the_start] + asked[at_work]
print(json.dumps({
    "programs_started": started,
    "calls_from_the_start": sum(asked[from_the_start].values()),
    "calls_at_work": sum(asked[at_work].values()),
    "asked_for": dict(sorted(everything.items())),
    "the_profile_lists": len(listed),
    "listed_and_never_asked_for": len(listed - set(everything)),
    "off_the_list": {name: dict(answers) for name, answers in sorted(off_the_list.items())},
}))
PYTHON
}

# calls_hold <python condition> — true when what system_call_facts read satisfies
# it, in which s is those facts.
calls_hold() {
  python3 -c 'import json,sys;s=json.load(open(sys.argv[1]));sys.exit(0 if eval(sys.argv[2]) else 1)' "$SYSTEM_CALL_FACTS" "$1"
}

# under_the_limits <docker arguments> — the fixture image's program that makes a
# call off the list, run as DockBack is run but for what the arguments add.
under_the_limits() {
  docker run --rm --read-only --user "$APP_OWNER" --cap-drop ALL --security-opt no-new-privileges:true "$@" "$PROBE_IMAGE" "${CALL_OFF_THE_LIST[@]}" 2>&1 || true
}

the_profile_refuses_what_it_does_not_list() {
  under_the_limits --security-opt "seccomp=$SHIPPED_SECCOMP_PROFILE" | grep -qF "$REFUSED_BY_THE_PROFILE" || return 1
  ! under_the_limits | grep -qF "$REFUSED_BY_THE_PROFILE"
}

backup_ends_as() { [ "$(await_backup "$1")" = "$2" ]; }

# restore_brings_back <backup-id> <container-id> — a restore in place ends well and
# the volume holds what the backup held.
restore_brings_back() {
  finished_restore "$1" "\"node_id\":\"local\",\"target_id\":\"$2\",\"volumes\":true,\"database\":false,\"snapshot\":true"
  holds_exactly "$VOL" sentinel.txt "$SENTINEL"
}

case_shipped_limits() {
  local limits="the limits" kernel="the kernel" image="the image" work="under the limits"
  step "The image the Dockerfile builds"
  IMAGE_FACTS="$(mktemp)"
  image_facts | keep_evidence image-facts.json > "$IMAGE_FACTS"
  cat "$IMAGE_FACTS"
  cell "$image" "it holds one program, and no shell or interpreter to run a script with" \
    image_holds "i['programs'] == ['$APP_PROGRAM'] and not i['scripts_it_could_run']"
  cell "$image" "the program is linked statically" image_holds 'i["static"]'
  cell "$image" "the program was built by the Go release the Dockerfile pins, with cgo off and paths trimmed" \
    image_holds "i['go'] == 'go$(pinned_go)' and i['settings'].get('CGO_ENABLED') == '0' and i['settings'].get('-trimpath') == 'true'"
  cell "$image" "it starts the program directly, as user and group 65532" \
    inspected_holds "$SHIPPED_IMAGE" 'c["Config"]["User"] == "65532:65532" and c["Config"]["Entrypoint"] == ["/dockback"]'

  step "The limits the compose file asks for, as the daemon holds them"
  docker inspect "$SHIPPED_APP" | keep_evidence app-container.json >/dev/null
  cell "$limits" "it runs as 65532 on a read-only root" \
    inspected_holds "$SHIPPED_APP" 'c["Config"]["User"] == "65532:65532" and c["HostConfig"]["ReadonlyRootfs"]'
  cell "$limits" "every capability is dropped and none is added" \
    inspected_holds "$SHIPPED_APP" 'c["HostConfig"]["CapDrop"] == ["ALL"] and not c["HostConfig"]["CapAdd"] and not c["HostConfig"]["Privileged"]'
  cell "$limits" "it may gain no privilege" inspected_holds "$SHIPPED_APP" '"no-new-privileges:true" in c["HostConfig"]["SecurityOpt"]'
  cell "$limits" "its seccomp profile is the one the repository ships" runs_under_the_shipped_profile
  cell "$limits" "it mounts its two volumes and a tmpfs, and nothing else" \
    inspected_holds "$SHIPPED_APP" '{m["Destination"] for m in c["Mounts"]} == {"/app/data", "/app/backups"} and c["HostConfig"]["Tmpfs"] == {"/tmp": "size=512m"}'
  cell "$limits" "it shares no namespace of the host and is given no device" \
    inspected_holds "$SHIPPED_APP" 'not any(c["HostConfig"][shared] == "host" for shared in ("PidMode", "IpcMode", "UTSMode", "UsernsMode", "NetworkMode")) and not c["HostConfig"]["Devices"]'

  step "The same, as the host's kernel has it"
  keep_evidence app-process-status.txt < "/proc/$(app_process)/status" >/dev/null
  cell "$kernel" "the process runs as user and group 65532" [ "$(kernel_says Uid) $(kernel_says Gid)" = "$APP_IDENTITIES $APP_IDENTITIES" ]
  cell "$kernel" "it holds no capability, and none it could inherit or be given" holds_no_capability
  cell "$kernel" "it may gain no privilege" [ "$(kernel_says NoNewPrivs)" = 1 ]
  cell "$kernel" "its system calls are filtered" [ "$(kernel_says Seccomp)" = "$SECCOMP_FILTERS" ]
  cell "$kernel" "its root is mounted read-only" root_is_mounted_read_only
  cell "$kernel" "a file cannot be made anywhere on its root" takes_no_file_on_its_root

  step "DockBack is started again with every system call it makes written down"
  TRACES="$(mktemp -d)"
  CASE_CLEANUP=end_trace
  trace "$SYSTEM_CALLS_FROM_THE_START" "$(pidof "$DAEMON_PROGRAM")"
  docker restart "$SHIPPED_APP" >/dev/null
  log_in
  cell "$work" "the health check the image carries runs inside it and passes" passes_its_own_health_check
  end_trace

  step "A backup, its check and a restore in place, under those limits and with its system calls written down"
  docker volume create "$VOL" >/dev/null
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sleep 3600 >/dev/null
  docker exec "$TARGET" sh -c "echo '$SENTINEL' > /data/sentinel.txt"
  CID="$(find_container "$TARGET")"
  trace "$SYSTEM_CALLS_AT_WORK" "$(app_process)"
  BID="$(start_backup local "$CID" '"pause_mode":"stop"')"
  cell "$work" "a backup made with the container stopped passes its check" backup_ends_as "$BID" "success/verified"
  docker exec "$TARGET" sh -c 'echo CHANGED > /data/sentinel.txt'
  restarted_and_unchanged "$TARGET" "$VOL" sentinel.txt CHANGED
  cell "$work" "a restore in place brings the data back" restore_brings_back "$BID" "$CID"
  end_trace

  step "What it asked the kernel for, held against the seccomp profile it runs under"
  SYSTEM_CALL_FACTS="$(mktemp)"
  system_call_facts | keep_evidence system-calls.json > "$SYSTEM_CALL_FACTS"
  calls_hold 's["programs_started"] and s["calls_from_the_start"] > 0 and s["calls_at_work"] > 0' \
    || fail "the test is void: the traces do not hold DockBack starting and working: $(cut -c1-300 "$SYSTEM_CALL_FACTS")"
  echo "  $(jget '"%d calls from its start and %d at work, %d different ones; the profile lists %d" % (d["calls_from_the_start"], d["calls_at_work"], len(d["asked_for"]), d["the_profile_lists"])' < "$SYSTEM_CALL_FACTS")"
  echo "  off the profile's list: $(jget 'd["off_the_list"] or "none"' < "$SYSTEM_CALL_FACTS")"
  cell "$kernel" "every system call DockBack made, from its first instruction through the backup and the restore, is on the profile's list" \
    calls_hold 'not s["off_the_list"]'
  cell "$kernel" "a call that is not on the list is refused under that profile, and answered without it" the_profile_refuses_what_it_does_not_list

  rm -rf "$TRACES"
  rm -f "$IMAGE_FACTS" "$SYSTEM_CALL_FACTS"
  cells_verdict "the shipped deployment runs under the limits it names, and backs up and restores under them."
}

# ── case: shipped-topology ───────────────────────────────────────────────────

PROBE_SECONDS=5
SOCKET_PROXY_PORT=2375
DOCKER_SOCKET="/var/run/docker.sock"
DEFAULT_NETWORK="bridge"
NOBODY_HAS_THIS="nobody-has-this"
REFUSED_BY_THE_PROXY=403
OUTSIDE_LISTENER_PORT=28990
OUTSIDE_LISTENER_WAIT_SECONDS=15
OUTSIDE_LISTENER=""
OUTSIDE_FOLDER=""
NOT_SIGNED_IN="not authenticated"
NO_SESSION_TOKEN="csrf check failed"
ROUTES_SOURCE="internal/api/server.go"
# Every group the socket proxy's image can be told to let through, each with a
# request of that group, and POST, which is its switch for requests that change
# something: "name method path".
PROXY_GROUPS=(
  "AUTH POST /auth"
  "BUILD POST /build"
  "COMMIT POST /commit"
  "CONFIGS GET /configs"
  "CONTAINERS GET /containers/json"
  "DISTRIBUTION GET /distribution/$PROBE_IMAGE/json"
  "EVENTS GET /events"
  "EXEC GET /exec/$NOBODY_HAS_THIS/json"
  "GRPC GET /grpc"
  "IMAGES GET /images/json"
  "INFO GET /info"
  "NETWORKS GET /networks"
  "NODES GET /nodes"
  "PING GET /_ping"
  "PLUGINS GET /plugins"
  "POST POST /containers/$NOBODY_HAS_THIS/kill"
  "SECRETS GET /secrets"
  "SERVICES GET /services"
  "SESSION POST /session"
  "SWARM GET /swarm"
  "SYSTEM GET /system/df"
  "TASKS GET /tasks"
  "VERSION GET /version"
  "VOLUMES GET /volumes"
)
# The routes that answer a caller who has not signed in.
OPEN_ROUTES=(
  "GET /api/passkeys/status"
  "GET /api/version"
  "GET /healthz"
  "GET /metrics"
  "GET /share/runbook/{token}"
  "POST /api/login"
  "POST /api/logout"
  "POST /api/passkeys/login/begin"
  "POST /api/passkeys/login/finish"
)

# host_address — the address other machines know this host by.
host_address() { ip -4 route get 192.0.2.1 | sed -n 's/.* src \([0-9.]*\).*/\1/p'; }

# asked_from <network> <address> — true when a container on that network, and no
# other, gets an answer at the address.
asked_from() {
  docker run --rm --network "$1" "$PROBE_IMAGE" wget -q -T "$PROBE_SECONDS" -O /dev/null "$2" 2>/dev/null
}

# from_the_app <curl arguments> — the driver's curl, run where DockBack sits on the
# network: what DockBack, or whoever had taken it over, can ask for.
from_the_app() { nsenter -t "$(app_process)" -n curl -sS --max-time "$PROBE_SECONDS" "$@"; }

# proxy_statuses — "name status" for each group of PROXY_GROUPS, as the socket proxy
# answers DockBack.
proxy_statuses() {
  local group name method address proxy
  proxy="http://$(address_on "$SHIPPED_SOCKET_PROXY" "$SHIPPED_INTERNAL_NETWORK"):$SOCKET_PROXY_PORT"
  for group in "${PROXY_GROUPS[@]}"; do
    read -r name method address <<< "$group"
    printf '%s %s\n' "$name" "$(from_the_app -o /dev/null -w '%{http_code}' -X "$method" "$proxy$address" 2>/dev/null || true)"
  done
}

# let_through <statuses> — the groups the socket proxy did not refuse.
let_through() { awk -v refused="$REFUSED_BY_THE_PROXY" '$2 != refused { print $1 }' "$1" | sort; }

# groups_the_compose_file_names — the groups it tells the socket proxy to let through.
groups_the_compose_file_names() {
  "${COMPOSE[@]}" config --format json \
    | jget '"\n".join(sorted(k for k, v in d["services"]["socket-proxy"]["environment"].items() if str(v) == "1"))'
}

start_outside_listener() {
  local attempt
  OUTSIDE_FOLDER="$(mktemp -d)"
  ( cd "$OUTSIDE_FOLDER" && exec python3 -m http.server --bind "$(host_address)" "$OUTSIDE_LISTENER_PORT" >/dev/null 2>&1 ) &
  OUTSIDE_LISTENER=$!
  for attempt in $(seq 1 "$OUTSIDE_LISTENER_WAIT_SECONDS"); do
    curl -fsS -o /dev/null "http://$(host_address):$OUTSIDE_LISTENER_PORT/" 2>/dev/null && return 0
    sleep 1
  done
  fail "the listener outside the stack never answered"
}

stop_outside_listener() {
  [ -z "$OUTSIDE_LISTENER" ] || kill "$OUTSIDE_LISTENER" 2>/dev/null || true
  [ -z "$OUTSIDE_FOLDER" ] || rmdir "$OUTSIDE_FOLDER" 2>/dev/null || true
}

mounts_of_the_socket() {
  docker ps -q --filter "label=com.docker.compose.project=$PROJECT" | xargs docker inspect | python3 -c '
import json, sys
for container in json.load(sys.stdin):
    for mount in container["Mounts"]:
        if mount["Source"] == sys.argv[1]:
            print(container["Name"].lstrip("/"), "read-write" if mount["RW"] else "read-only")' "$DOCKER_SOCKET"
}

# routes_of_the_source — every route the server registers: its method, its pattern,
# and an address the pattern matches, naming things nobody has.
routes_of_the_source() {
  python3 - "$ROUTES_SOURCE" "$NOBODY_HAS_THIS" <<'PYTHON'
import re, sys
ROUTE = re.compile(r'mux\.Handle(?:Func)?\("([A-Z]+) ([^"]*)"(?:\s*\+\s*(\w+))?')
NAMED_IN_THE_SOURCE = {"widgetPath": "/api/widget", None: ""}
for line in open(sys.argv[1]):
    found = ROUTE.search(line)
    if not found:
        continue
    pattern = found.group(2) + NAMED_IN_THE_SOURCE[found.group(3)]
    print(found.group(1), pattern, re.sub(r"\{[^}]+\}", sys.argv[2], pattern), sep="\t")
PYTHON
}

# asked_for_each <curl arguments> — ask the running image for every route on stdin
# with these credentials; print its method, its pattern, the status and what the
# refusal said.
asked_for_each() {
  local method pattern address status reply
  reply="$(mktemp)"
  while IFS=$'\t' read -r method pattern address; do
    status="$(curl -sS --max-time "$PROBE_SECONDS" -o "$reply" -w '%{http_code}' -X "$method" \
      -H 'Content-Type: application/json' -d '{}' "$@" "$BASE$address" 2>/dev/null || true)"
    printf '%s\t%s\t%s\t%s\n' "$method" "$pattern" "$status" "$(jget 'd.get("error","")' < "$reply" 2>/dev/null || true)"
  done
  rm -f "$reply"
}

open_routes() { printf '%s\n' "${OPEN_ROUTES[@]}" | sort; }

# behind_the_session — the routes on stdin that are not open to everyone.
behind_the_session() {
  awk -F'\t' -v open="$(open_routes)" 'BEGIN { count = split(open, listed, "\n"); for (i = 1; i <= count; i++) is_open[listed[i]] = 1 } !(($1 " " $2) in is_open)'
}

case_shipped_topology() {
  local reach="who reaches it" proxy="the socket proxy" routes="the routes" statuses unsigned tokenless
  step "What the stack publishes, and where it answers"
  cell "$reach" "DockBack publishes its port on the host's loopback address and nowhere else" \
    inspected_holds "$SHIPPED_APP" 'c["NetworkSettings"]["Ports"] == {"28734/tcp": [{"HostIp": "127.0.0.1", "HostPort": "28734"}]}'
  cell "$reach" "the socket proxy publishes no port" \
    inspected_holds "$SHIPPED_SOCKET_PROXY" 'not any(c["NetworkSettings"]["Ports"].values())'
  cell "$reach" "DockBack answers on loopback" curl -fsS --max-time "$PROBE_SECONDS" -o /dev/null "$BASE/healthz"
  cell "$reach" "and does not answer on the address other machines know the host by" \
    bash -c "! curl -fsS --max-time $PROBE_SECONDS -o /dev/null http://$(host_address):$PORT/healthz 2>/dev/null"

  step "The network DockBack reaches the socket proxy on"
  local proxy_address
  proxy_address="http://$(address_on "$SHIPPED_SOCKET_PROXY" "$SHIPPED_INTERNAL_NETWORK"):$SOCKET_PROXY_PORT/version"
  CASE_CLEANUP="stop_outside_listener"
  start_outside_listener
  cell "$proxy" "it is on the internal network and on no other" \
    inspected_holds "$SHIPPED_SOCKET_PROXY" "list(c['NetworkSettings']['Networks']) == ['$SHIPPED_INTERNAL_NETWORK']"
  cell "$proxy" "a container on that network is answered by it" asked_from "$SHIPPED_INTERNAL_NETWORK" "$proxy_address"
  cell "$proxy" "a container on the network DockBack reaches the outside by is not" \
    bash -c "! docker run --rm --network '$SHIPPED_EGRESS_NETWORK' '$PROBE_IMAGE' wget -q -T $PROBE_SECONDS -O /dev/null '$proxy_address' 2>/dev/null"
  cell "$proxy" "nor is a container on the daemon's default network" \
    bash -c "! docker run --rm --network '$DEFAULT_NETWORK' '$PROBE_IMAGE' wget -q -T $PROBE_SECONDS -O /dev/null '$proxy_address' 2>/dev/null"
  cell "$proxy" "a container on the outside network reaches a listener outside the stack" \
    asked_from "$SHIPPED_EGRESS_NETWORK" "http://$(host_address):$OUTSIDE_LISTENER_PORT/"
  cell "$proxy" "a container on the internal network does not" \
    bash -c "! docker run --rm --network '$SHIPPED_INTERNAL_NETWORK' '$PROBE_IMAGE' wget -q -T $PROBE_SECONDS -O /dev/null 'http://$(host_address):$OUTSIDE_LISTENER_PORT/' 2>/dev/null"
  stop_outside_listener
  cell "$proxy" "it alone mounts the Docker socket, and read-only" [ "$(mounts_of_the_socket)" = "$SHIPPED_SOCKET_PROXY read-only" ]

  step "What the socket proxy lets DockBack ask the daemon for"
  statuses="$(mktemp)"
  proxy_statuses | keep_evidence proxy-groups.txt > "$statuses"
  cat "$statuses"
  echo "  let through, and not named by the compose file: $(comm -23 <(let_through "$statuses") <(groups_the_compose_file_names) | tr '\n' ' ')"
  cell "$proxy" "it lets through every group the compose file names" \
    [ -z "$(comm -13 <(let_through "$statuses") <(groups_the_compose_file_names))" ]
  cell "$proxy" "and refuses every group the compose file does not name" \
    [ -z "$(comm -23 <(let_through "$statuses") <(groups_the_compose_file_names))" ]

  step "Every route of the running image, asked for without signing in"
  unsigned="$(mktemp)"
  routes_of_the_source | asked_for_each | keep_evidence routes-without-signing-in.tsv > "$unsigned"
  echo "  $(wc -l < "$unsigned") routes asked for; answered otherwise than by '$NOT_SIGNED_IN':"
  awk -F'\t' -v refusal="$NOT_SIGNED_IN" '!($3 == 401 && $4 == refusal) { print "    " $1 " " $2 " -> " $3 " " $4 }' "$unsigned"
  cell "$routes" "only the nine that are open answer a caller who has not signed in" \
    [ "$(awk -F'\t' -v refusal="$NOT_SIGNED_IN" '!($3 == 401 && $4 == refusal) { print $1 " " $2 }' "$unsigned" | sort)" = "$(open_routes)" ]

  step "Every route that changes something, asked for by a session that sends no token"
  tokenless="$(mktemp)"
  routes_of_the_source | awk -F'\t' '$1 != "GET"' | behind_the_session | asked_for_each -b "$JAR" \
    | keep_evidence routes-without-the-session-token.tsv > "$tokenless"
  echo "  $(wc -l < "$tokenless") routes asked for"
  cell "$routes" "none of them answers it" \
    [ -z "$(awk -F'\t' -v refusal="$NO_SESSION_TOKEN" '!($3 == 403 && $4 == refusal)' "$tokenless")" ]
  cell "$routes" "and there are routes to ask" [ "$(wc -l < "$tokenless")" -gt 0 ]

  rm -f "$statuses" "$unsigned" "$tokenless"
  cells_verdict "the shipped stack is reached where it says, and its socket proxy by DockBack alone."
}

# ── case: proxy-trust ────────────────────────────────────────────────────────
#
# Two reverse proxies in front of the shipped stack, and callers that each have an
# address of their own. The proxies differ in one thing. The first writes the
# address it saw into the X-Forwarded-For line its caller sent, the way nginx's
# $proxy_add_x_forwarded_for does. The second adds a line of its own after the
# caller's, the way HAProxy's "option forwardfor" does. The second is the socket
# proxy's own image, which is an HAProxy, run on a configuration of the row's.
JOINING_PROXY="dback-e2e-joining-proxy-$SUFFIX"
APPENDING_PROXY="dback-e2e-appending-proxy-$SUFFIX"
CALLER_ONE="dback-e2e-caller-one-$SUFFIX"
CALLER_TWO="dback-e2e-caller-two-$SUFFIX"
LOCKED_BEHIND_THE_JOINING_PROXY="dback-e2e-caller-three-$SUFFIX"
LOCKED_BEHIND_THE_APPENDING_PROXY="dback-e2e-caller-four-$SUFFIX"
CALLER_LIFETIME_SECONDS=3600
CALLER_SECONDS=20
PROXY_TLS_PORT=8443
PROXY_FIXTURE_INSIDE="/fixture"
PROXY_READY_SECONDS=30
PROXY_CERTIFICATE_DAYS=2
PROXY_FOLDER=""
FORWARDED_HEADER="X-Forwarded-For"
FORWARDED_LINES_ADDRESS="/as-forwarded"
FORWARDED_LINES_PORT=28991
FORWARDED_LINES_LISTENER=""
MADE_UP_ADDRESS="203.0.113.77"
MADE_UP_ADDRESSES_BEGIN="198.51.100."
ONE_ADDRESS="/32"
WRONG_PASSWORDS_BEFORE_LOCKOUT=5
LOCKED_OUT=429
PIN_REFUSED=400
TOKEN_ANSWERED=200
TOKEN_REFUSED=403
FORGED_ADDRESSES_ALERT="Client IP addresses can be forged"
FORGED_ADDRESSES_WARNING="DOCKBACK_TRUST_PROXY=true with no DOCKBACK_TRUSTED_PROXIES set"
ALERT_WAIT_SECONDS=120
TOKEN_REFUSED_ACTION="token.denied_ip"
PINNED_TOKEN=""

appending_proxy_image() { sed -n 's/^ *image: \(tecnativa.*\)$/\1/p' "$SHIPPED_COMPOSE_FILE"; }

# write_proxy_fixtures — a certificate made for the run, and each proxy's
# configuration: TLS towards the caller, plain HTTP towards DockBack, and the
# forwarded headers each product's documentation tells an operator to set. One
# address of each proxy leads to a listener of the row's, which says what it was sent.
write_proxy_fixtures() {
  local listener
  listener="$(host_address):$FORWARDED_LINES_PORT"
  PROXY_FOLDER="$(mktemp -d)"
  openssl req -x509 -newkey rsa:2048 -nodes -days "$PROXY_CERTIFICATE_DAYS" -subj "/CN=dockback.test" \
    -keyout "$PROXY_FOLDER/proxy.key" -out "$PROXY_FOLDER/proxy.crt" 2>/dev/null
  cat "$PROXY_FOLDER/proxy.crt" "$PROXY_FOLDER/proxy.key" > "$PROXY_FOLDER/proxy.pem"
  cat > "$PROXY_FOLDER/nginx.conf" <<EOF
events {}
http {
  access_log off;
  server {
    listen $PROXY_TLS_PORT ssl;
    ssl_certificate $PROXY_FIXTURE_INSIDE/proxy.crt;
    ssl_certificate_key $PROXY_FIXTURE_INSIDE/proxy.key;
    proxy_set_header Host \$host;
    proxy_set_header X-Real-IP \$remote_addr;
    proxy_set_header $FORWARDED_HEADER \$proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto \$scheme;
    location / {
      proxy_pass http://dockback:$PORT;
    }
    location $FORWARDED_LINES_ADDRESS {
      proxy_pass http://$listener;
    }
  }
}
EOF
  cat > "$PROXY_FOLDER/haproxy.cfg" <<EOF
global
    maxconn 64
defaults
    mode http
    timeout connect 5s
    timeout client 30s
    timeout server 30s
    option forwardfor
frontend callers
    bind :$PROXY_TLS_PORT ssl crt $PROXY_FIXTURE_INSIDE/proxy.pem
    http-request set-header X-Forwarded-Proto https
    use_backend listener if { path_beg $FORWARDED_LINES_ADDRESS }
    default_backend dockback
backend dockback
    server app dockback:$PORT
backend listener
    server lines $listener
EOF
  chmod -R a+rX "$PROXY_FOLDER"
}

# start_forwarded_lines_listener — a listener outside the stack that answers with
# every X-Forwarded-For line it was sent, in the order they came.
start_forwarded_lines_listener() {
  local attempt
  python3 - "$(host_address)" "$FORWARDED_LINES_PORT" "$FORWARDED_HEADER" <<'PYTHON' &
import http.server, json, sys


class LinesAsSent(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        lines = json.dumps(self.headers.get_all(sys.argv[3]) or []).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(lines)))
        self.end_headers()
        self.wfile.write(lines)

    def log_message(self, *said):
        pass


http.server.HTTPServer((sys.argv[1], int(sys.argv[2])), LinesAsSent).serve_forever()
PYTHON
  FORWARDED_LINES_LISTENER=$!
  for attempt in $(seq 1 "$PROXY_READY_SECONDS"); do
    curl -fsS -o /dev/null "http://$(host_address):$FORWARDED_LINES_PORT/" 2>/dev/null && return 0
    sleep 1
  done
  fail "the listener that says what it was sent never answered"
}

stop_forwarded_lines_listener() { [ -z "$FORWARDED_LINES_LISTENER" ] || kill "$FORWARDED_LINES_LISTENER" 2>/dev/null || true; }

start_proxies() {
  EXTRA_CONTAINERS+=("$JOINING_PROXY" "$APPENDING_PROXY")
  docker run -d --name "$JOINING_PROXY" --network "$SHIPPED_EGRESS_NETWORK" -v "$PROXY_FOLDER":"$PROXY_FIXTURE_INSIDE":ro \
    "$JOINING_PROXY_IMAGE" nginx -c "$PROXY_FIXTURE_INSIDE/nginx.conf" -g 'daemon off;' >/dev/null
  docker run -d --name "$APPENDING_PROXY" --network "$SHIPPED_EGRESS_NETWORK" -v "$PROXY_FOLDER":"$PROXY_FIXTURE_INSIDE":ro \
    --entrypoint haproxy "$(appending_proxy_image)" -W -db -f "$PROXY_FIXTURE_INSIDE/haproxy.cfg" >/dev/null
}

start_caller() {
  EXTRA_CONTAINERS+=("$1")
  docker run -d --name "$1" --network "$SHIPPED_EGRESS_NETWORK" "$PROBE_IMAGE" sleep "$CALLER_LIFETIME_SECONDS" >/dev/null
}

# as_caller <caller> <curl arguments> — the driver's curl, sent from the caller's
# own address.
as_caller() { nsenter -t "$(docker inspect -f '{{.State.Pid}}' "$1")" -n curl -sS -k --max-time "$CALLER_SECONDS" "${@:2}"; }

address_outside() { address_on "$1" "$SHIPPED_EGRESS_NETWORK"; }

# directly — DockBack's own address, for a caller that goes round the proxies.
directly() { printf 'http://%s:%s' "$(address_outside "$SHIPPED_APP")" "$PORT"; }

# by_way_of <proxy> — the address a caller reaches DockBack at through that proxy.
by_way_of() { printf 'https://%s:%s' "$(address_outside "$1")" "$PROXY_TLS_PORT"; }

# proxies_find_dockback_again — DockBack was started again and may have another
# address: each proxy looks its name up again, and answers for it.
proxies_find_dockback_again() {
  local proxy attempt
  docker exec "$JOINING_PROXY" nginx -c "$PROXY_FIXTURE_INSIDE/nginx.conf" -s reload >/dev/null 2>&1 || fail "the joining proxy did not reload"
  docker kill -s USR2 "$APPENDING_PROXY" >/dev/null || fail "the appending proxy did not reload"
  for proxy in "$JOINING_PROXY" "$APPENDING_PROXY"; do
    for attempt in $(seq 1 "$PROXY_READY_SECONDS"); do
      [ "$(as_caller "$CALLER_ONE" -o /dev/null -w '%{http_code}' "$(by_way_of "$proxy")/healthz" 2>/dev/null || true)" != 200 ] || continue 2
      sleep 1
    done
    fail "DockBack never answered through $proxy"
  done
}

# lines_forwarded_by <proxy> — the X-Forwarded-For lines that proxy sends on for a
# caller that sent one of its own, as a JSON list.
lines_forwarded_by() {
  as_caller "$CALLER_TWO" -H "$FORWARDED_HEADER: $MADE_UP_ADDRESS" "$(by_way_of "$1")$FORWARDED_LINES_ADDRESS"
}

# sends_on <proxy> <lines> <evidence name> — the premise of what follows: that proxy
# sends on this many X-Forwarded-For lines for a caller that sent one.
sends_on() {
  local lines
  lines="$(lines_forwarded_by "$1" | keep_evidence "$3")" || fail "the test is void: the listener was not reached through $1"
  echo "  $1 sends on: $lines"
  [ "$(printf '%s' "$lines" | jget 'len(d)')" = "$2" ] || fail "the test is void: $1 was to send on $2 line(s)"
}

# told_of_proxies <true|false> <list> — DockBack is started again on what an
# operator's .env would say of the proxies in front of it.
told_of_proxies() {
  DOCKBACK_TRUST_PROXY="$1" DOCKBACK_TRUSTED_PROXIES="$2" "${COMPOSE[@]}" up -d >/dev/null 2>&1 || fail "DockBack did not start again"
  log_in
  proxies_find_dockback_again
}

# signs_in <caller> <entrance> <name> [curl arguments] — the administrator signs in
# from the caller's address by that entrance. The answer's headers are kept under
# the name, and the session is found again by it.
signs_in() {
  local caller="$1" entrance="$2" name="$3"
  shift 3
  as_caller "$caller" -D "$PROXY_FOLDER/$name.headers" -o /dev/null -A "$name" -H 'Content-Type: application/json' -X POST "$entrance/api/login" \
    -d "{\"username\":\"$DOCKBACK_ADMIN_USER\",\"password\":\"$DOCKBACK_ADMIN_PASSWORD\"}" "$@" || true
}

# recorded_address <name> — the address DockBack keeps for the session signed in under that name.
recorded_address() {
  api GET /api/session/list | jget '([s["ip"] for s in d["sessions"] if s["user_agent"]=="'"$1"'"] or ["no session of that name"])[0]'
}

recorded_as() {
  local recorded
  recorded="$(recorded_address "$1")"
  [ "$recorded" = "$2" ] && return 0
  echo "    recorded as $recorded, and $2 was wanted"
  return 1
}

cookies_set() { grep -i '^set-cookie:' "$PROXY_FOLDER/$1.headers"; }

every_cookie_is_secure() {
  [ -n "$(cookies_set "$1")" ] || return 1
  ! cookies_set "$1" | grep -qiv '; *secure' && ! cookies_set "$1" | grep -qiv '^set-cookie: __Host-'
}

no_cookie_is_secure() {
  [ -n "$(cookies_set "$1")" ] || return 1
  ! cookies_set "$1" | grep -qi -e '; *secure' -e '__Host-'
}

told_to_keep_to_https() { grep -qi '^strict-transport-security:' "$PROXY_FOLDER/$1.headers"; }

pin_a_token_to() {
  PINNED_TOKEN="$(api POST /api/security/tokens "{\"name\":\"pinned-$SUFFIX\",\"scopes\":[\"read\"],\"allowed_cidrs\":[\"$1$ONE_ADDRESS\"],$CONFIRM_PASSWORD}" | jget 'd["token"]')"
  [ -n "$PINNED_TOKEN" ] || fail "no pinned token was issued"
}

# pinned_token_answers <caller> <entrance> <status> [curl arguments]
pinned_token_answers() {
  local caller="$1" entrance="$2" wanted="$3" answered
  shift 3
  answered="$(as_caller "$caller" -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $PINNED_TOKEN" "$entrance/api/stats" "$@" || true)"
  [ "$answered" = "$wanted" ] && return 0
  echo "    answered $answered, and $wanted was wanted"
  return 1
}

pinning_is_refused() {
  [ "$(curl -sS -o /dev/null -w '%{http_code}' "${auth[@]}" -X POST "$BASE/api/security/tokens" \
    -d "{\"name\":\"unpinnable-$SUFFIX\",\"scopes\":[\"read\"],\"allowed_cidrs\":[\"$MADE_UP_ADDRESS$ONE_ADDRESS\"],$CONFIRM_PASSWORD}")" = "$PIN_REFUSED" ]
}

# wrong_password <caller> <entrance> <address it claims> — print the status.
wrong_password() {
  as_caller "$1" -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' -H "$FORWARDED_HEADER: $3" -X POST "$2/api/login" \
    -d "{\"username\":\"$NOBODY_HAS_THIS-$1\",\"password\":\"$NOBODY_HAS_THIS\"}" || true
}

# is_locked_out <caller> <entrance> — the caller gives as many wrong passwords as
# lock an address out, claiming another address each time, and is then refused
# before its next password is looked at.
is_locked_out() {
  local attempt answered
  for attempt in $(seq 1 "$WRONG_PASSWORDS_BEFORE_LOCKOUT"); do
    wrong_password "$1" "$2" "$MADE_UP_ADDRESSES_BEGIN$attempt" >/dev/null
  done
  answered="$(wrong_password "$1" "$2" "$MADE_UP_ADDRESSES_BEGIN$((WRONG_PASSWORDS_BEFORE_LOCKOUT + 1))")"
  [ "$answered" = "$LOCKED_OUT" ] && return 0
  echo "    its next attempt was answered $answered, and $LOCKED_OUT was wanted"
  return 1
}

warned_at_its_start() { grep -qF "$FORGED_ADDRESSES_WARNING" <<< "$(docker logs "$SHIPPED_APP" 2>&1)"; }

raises_the_alert() {
  local attempt
  for attempt in $(seq 1 "$ALERT_WAIT_SECONDS"); do
    ! alert_titles | grep -qxF "$FORGED_ADDRESSES_ALERT" || return 0
    sleep 1
  done
  return 1
}

# refusals_written_down_for <address> — how many refusals of a token the audit trail
# holds that name the address.
refusals_written_down_for() {
  api GET /api/audit | jget 'len([e for e in d if e["action"]=="'"$TOKEN_REFUSED_ACTION"'" and "'"$1"'" in e["detail"]])'
}

# through_a_listed_proxy <what the proxy is called> <proxy> <caller to lock out>
through_a_listed_proxy() {
  local subject="$1" proxy="$2" locked="$3" entrance one two
  entrance="$(by_way_of "$proxy")"
  one="$(address_outside "$CALLER_ONE")"
  two="$(address_outside "$CALLER_TWO")"
  signs_in "$CALLER_ONE" "$entrance" "plainly-through-$proxy"
  cell "$subject" "a caller is recorded under its own address" recorded_as "plainly-through-$proxy" "$one"
  cell "$subject" "its cookies are Secure and carry the __Host- prefix" every_cookie_is_secure "plainly-through-$proxy"
  cell "$subject" "it is told to keep to HTTPS" told_to_keep_to_https "plainly-through-$proxy"
  signs_in "$CALLER_TWO" "$entrance" "claiming-through-$proxy" -H "$FORWARDED_HEADER: $MADE_UP_ADDRESS"
  cell "$subject" "a caller that sends an X-Forwarded-For of its own is still recorded under its own address" \
    recorded_as "claiming-through-$proxy" "$two"
  cell "$subject" "a token pinned to one caller's address answers that caller" pinned_token_answers "$CALLER_ONE" "$entrance" "$TOKEN_ANSWERED"
  cell "$subject" "it refuses another caller" pinned_token_answers "$CALLER_TWO" "$entrance" "$TOKEN_REFUSED"
  cell "$subject" "and refuses that caller when it claims the pinned address" \
    pinned_token_answers "$CALLER_TWO" "$entrance" "$TOKEN_REFUSED" -H "$FORWARDED_HEADER: $one"
  cell "$subject" "wrong passwords lock their caller out, whatever addresses it claims" is_locked_out "$locked" "$entrance"
}

# keep_proxy_evidence — each proxy's configuration, and what each sign-in was
# answered with, kept beside the logs without the cookies' values.
keep_proxy_evidence() {
  local kept
  [ -n "${E2E_LOG_DIR:-}" ] || return 0
  mkdir -p "$E2E_LOG_DIR/$EVIDENCE_FOLDER_NAME"
  cp "$PROXY_FOLDER/nginx.conf" "$PROXY_FOLDER/haproxy.cfg" "$E2E_LOG_DIR/$EVIDENCE_FOLDER_NAME/"
  for kept in "$PROXY_FOLDER"/*.headers; do
    sed -E 's/^([Ss]et-[Cc]ookie: [^=]+)=[^;]*/\1=(left out)/' "$kept" > "$E2E_LOG_DIR/$EVIDENCE_FOLDER_NAME/$(basename "$kept")"
  done
}

case_proxy_trust() {
  local shipped="as shipped" unlisted="trust on, no proxy listed" listed="both proxies listed" caller one two
  step "Callers with an address of their own, and two reverse proxies in front of DockBack"
  CASE_CLEANUP=stop_forwarded_lines_listener
  write_proxy_fixtures
  start_forwarded_lines_listener
  for caller in "$CALLER_ONE" "$CALLER_TWO" "$LOCKED_BEHIND_THE_JOINING_PROXY" "$LOCKED_BEHIND_THE_APPENDING_PROXY"; do
    start_caller "$caller"
  done
  start_proxies
  proxies_find_dockback_again
  one="$(address_outside "$CALLER_ONE")"
  two="$(address_outside "$CALLER_TWO")"
  echo "  callers: $one and $two; proxies: $(address_outside "$JOINING_PROXY") (joining) and $(address_outside "$APPENDING_PROXY") (appending)"
  sends_on "$JOINING_PROXY" 1 forwarded-by-the-joining-proxy.json
  sends_on "$APPENDING_PROXY" 2 forwarded-by-the-appending-proxy.json

  step "As shipped: DockBack was told of no proxy"
  signs_in "$CALLER_ONE" "$(directly)" shipped-directly -H "$FORWARDED_HEADER: $MADE_UP_ADDRESS" -H "X-Forwarded-Proto: https"
  cell "$shipped" "a caller is recorded under its own address, whatever X-Forwarded-For it sends" recorded_as shipped-directly "$one"
  cell "$shipped" "the X-Forwarded-Proto it sends gets it no Secure cookie" no_cookie_is_secure shipped-directly
  cell "$shipped" "nor an instruction to keep to HTTPS" bash -c "! grep -qi '^strict-transport-security:' '$PROXY_FOLDER/shipped-directly.headers'"
  signs_in "$CALLER_ONE" "$(by_way_of "$JOINING_PROXY")" shipped-through-a-proxy
  cell "$shipped" "through a proxy it was not told of, a caller is recorded as that proxy" \
    recorded_as shipped-through-a-proxy "$(address_outside "$JOINING_PROXY")"

  step "Trust turned on with no proxy listed, which DockBack warns about"
  told_of_proxies true ""
  cell "$unlisted" "DockBack says at its start that addresses can be forged" warned_at_its_start
  cell "$unlisted" "and raises an alert that says so" raises_the_alert
  cell "$unlisted" "a token cannot be pinned to an address" pinning_is_refused
  signs_in "$CALLER_ONE" "$(directly)" unlisted-directly -H "$FORWARDED_HEADER: $MADE_UP_ADDRESS"
  cell "$unlisted" "what the alert says is so: a caller on the private network is recorded under the address it claims" \
    recorded_as unlisted-directly "$MADE_UP_ADDRESS"

  step "Trust turned on with both proxies listed"
  told_of_proxies true "$(address_outside "$JOINING_PROXY"),$(address_outside "$APPENDING_PROXY")"
  pin_a_token_to "$one"
  through_a_listed_proxy "a proxy that joins the header" "$JOINING_PROXY" "$LOCKED_BEHIND_THE_JOINING_PROXY"
  through_a_listed_proxy "a proxy that adds a header" "$APPENDING_PROXY" "$LOCKED_BEHIND_THE_APPENDING_PROXY"
  signs_in "$CALLER_TWO" "$(directly)" listed-directly -H "$FORWARDED_HEADER: $one" -H "X-Forwarded-Proto: https"
  cell "$listed" "a caller that is not a listed proxy and reaches DockBack directly is recorded under its own address" \
    recorded_as listed-directly "$two"
  cell "$listed" "the X-Forwarded-Proto it sends gets it no Secure cookie" no_cookie_is_secure listed-directly
  cell "$listed" "and it cannot use a token pinned to the address it claims" \
    pinned_token_answers "$CALLER_TWO" "$(directly)" "$TOKEN_REFUSED" -H "$FORWARDED_HEADER: $one"
  cell "$listed" "each refusal of the token is written down with the address it came from" [ "$(refusals_written_down_for "$two")" -gt 0 ]

  keep_proxy_evidence
  stop_forwarded_lines_listener
  rm -rf "$PROXY_FOLDER"
  cells_verdict "forwarded headers are believed from the proxies DockBack was told of, and from nobody else."
}

# ── case: helper-authority ───────────────────────────────────────────────────
#
# DockBack does its file work in containers of its own, which live for seconds. The
# row keeps the daemon's record of every container that is created while DockBack
# backs up, restores, copies and drills a container, and then asks of each helper
# what it was given. A second container, the bystander, mounts a volume and a folder
# of its own beside the target's: nothing DockBack does for the target needs them.
# A third, the holder, mounts beside a volume of its own what gives a container the
# whole host: the Docker socket, the folder the socket lies in and the host's root.
# No helper of its backup or of its restore needs one of those, and no backup holds
# one. A fourth, the earlier one, is what a backup made before that may hold: it
# mounts a folder of its own when it is backed up, and the folder the Docker socket
# lies in, at the same place and writable, when that backup is restored. Neither the
# restore nor the restore of one file writes into that folder. The helper that
# rebuilds a project's folder is given that folder alone, so it cannot read whose
# the folder above is: the row's Compose project declares the ids it runs as, and
# its folder, which Docker makes anew as root, goes to those. A fifth, the tenant,
# mounts a part of a volume and not the whole: another tenant keeps a part of its
# own in the same volume, and the volume's root holds a file named as the tenant's
# is. A restore of the tenant writes into its part and nowhere else in the volume.
# Docker starts nothing that mounts a part its volume does not hold, so a restore
# makes the part first where the volume was lost or made anew. The project's
# service mounts a part of a volume too, read-only, and the compose file a restore
# of the project rebuilds beside the project's own mounts that part as the service
# holds it, and not the whole volume.
HELPER_MARK="com.dockback.sidecar"
DRILL_CONTAINER_PREFIX="dockback-drill-"
HELPER_CAPABILITIES="CHOWN DAC_OVERRIDE FOWNER FSETID MKNOD SETFCAP"
# Where a helper finds a path it was given only to look at: whether it is there,
# what it is, how much room its filesystem has.
HELPER_LOOK_MOUNTS="/dockback-look/"
BACKUP_WORK="backup"
RESTORE_WORK="restore"
DRILL_WORK="a restore drill"
# The one kind of work that needs no helper: the daemon copies the file in itself.
ONE_FILE_WORK="$RESTORE_WORK: one file"
PROJECT_SERVICE="app"
PROJECT_FILE_NAME="docker-compose.yml"
PROJECT_SETTING="config/setting"
PROJECT_RESTORE_WAIT_SECONDS=300
PROJECT_RESTORED="restored — all"
PROJECT_RESTORE_FAILED='"level":"ERR"|Stack restore CANCELED|What happened to each service'
# The ids the project's service declares it runs as. The project's folder is root's
# when it is backed up, which is no owner to record, and nobody pins one: a restore
# of the project gives the folder Docker makes anew to these.
PROJECT_DECLARES_UID=1357
PROJECT_DECLARES_GID=2468
# The part of a volume the project's service mounts, read-only, where it mounts it,
# and the name the project's compose file gives that volume.
PROJECT_PART="projects/one"
PROJECT_PART_AT="/part"
PROJECT_VOLUME_KEY="parts"
# DockBack's own compose file for the project, rebuilt from the restored container
# and written beside the project's.
REBUILT_PROJECT_FILE_NAME="docker-compose.dockback.yml"
MOUNT_OF_A_VOLUME="volume"
OWNER_OF_WHAT_ROOT_MAKES="0:0"
HOST_ROOT="/"
HOLDER_SEES_THE_HOST_AT="/host"
HOLDER_SEES_THE_SOCKETS_FOLDER_AT="/host-run"
HOLDER_KEEPS_ITS_DATA_AT="/data"
HOLDER_FILE="kept"
HOLDER_WORK="a container that mounts the Docker socket and folders that hold it"
# Where a backup's manifest lists the mounts it holds and the folders of the host
# it recorded.
MANIFEST_MOUNT_LISTS='("volumes", "mounted_binds")'
EARLIER_BACKUP_WORK="a container that mounts a folder of its own where it will mount the socket's folder"
EARLIER_RESTORE_WORK="a backup that holds a folder where the container now mounts the socket's folder"
TENANT_WORK="a container that mounts a part of a volume"
TENANTS_FOLDER="tenants"
TENANT_PART="$TENANTS_FOLDER/one"
OTHER_TENANTS_PART="$TENANTS_FOLDER/two"
TENANT_KEEPS_ITS_DATA_AT="/data"
TENANT_FILE="kept"
WHOLE_VOLUME_AT="/whole"
# What a restore's log says of a part it made: the part, then its volume.
PART_MADE_SAYS="Made the part %s of volume %s"
STARTED_RECORD_PREFIX="started-"
RECORDER_LISTENING="listening"
RECORDER_WORK="work"
RECORDER_WORK_DONE="work-done"
RECORDER_WAIT_SECONDS=15
RECORDER_SETTLE_SECONDS=3
CONTAINERS_MADE_EVIDENCE="containers-made"
DELTA_APART_SECONDS=2
DRILL_RESULT_WAIT_SECONDS=300
DRILL_PASSED="True"
MADE=""
MADE_RECORDER=""
WORKED_FOR=""
BYSTANDER_HOLDS=""

# record_what_is_made — from now on, the daemon's own record of every container
# that is created, read the moment the daemon says so and kept with the work that
# was under way.
record_what_is_made() {
  local attempt
  MADE="$(mktemp -d)"
  : > "$MADE/$RECORDER_WORK"
  python3 - "$DOCKER_SOCKET" "$MADE" "$RECORDER_LISTENING" "$RECORDER_WORK" "$STARTED_RECORD_PREFIX" <<'PYTHON' &
import http.client, json, os, socket, sys, urllib.parse

docker_socket, folder, listening, work_file, started_prefix = sys.argv[1:6]
CREATED_OR_STARTED = {"type": ["container"], "event": ["create", "start"]}
STARTED = "start"
KERNEL_FACTS = ("CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb", "NoNewPrivs")
FOUND = 200


class OverTheSocket(http.client.HTTPConnection):
    def __init__(self):
        super().__init__("localhost")

    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.connect(docker_socket)


def inspected(identity):
    daemon = OverTheSocket()
    daemon.request("GET", "/containers/%s/json" % identity)
    answer = daemon.getresponse()
    body = answer.read()
    daemon.close()
    return json.loads(body) if answer.status == FOUND else None


def as_the_kernel_has_it(identity):
    """The first process of a container as /proc has it, or nothing when the
    container did not outlive the reading: a number that is free again may by then
    be another process's."""
    before = inspected(identity)
    if before is None:
        return None
    try:
        with open("/proc/%d/status" % before["State"]["Pid"]) as status:
            lines = dict(line.rstrip("\n").split(":\t", 1) for line in status if ":\t" in line)
    except OSError:
        return None
    after = inspected(identity)
    if after is None or not after["State"]["Running"] or after["State"]["Pid"] != before["State"]["Pid"]:
        return None
    return {name: lines.get(name, "") for name in KERNEL_FACTS}


def keep(name, record):
    with open(os.path.join(folder, name), "w") as kept:
        json.dump(record, kept)


events = OverTheSocket()
events.request("GET", "/events?filters=" + urllib.parse.quote(json.dumps(CREATED_OR_STARTED)))
stream = events.getresponse()
open(os.path.join(folder, listening), "w").close()
for count, line in enumerate(stream, start=1):
    event = json.loads(line)
    identity = event["Actor"]["ID"]
    if event["Action"] == STARTED:
        keep("%s%s.json" % (started_prefix, identity), as_the_kernel_has_it(identity))
        continue
    container = inspected(identity)
    work = open(os.path.join(folder, work_file)).read().strip()
    keep("%04d.json" % count, {"work": work, "said_of_it": event["Actor"]["Attributes"], "seen": container is not None, "container": container})
PYTHON
  MADE_RECORDER=$!
  for attempt in $(seq 1 "$RECORDER_WAIT_SECONDS"); do
    [ ! -e "$MADE/$RECORDER_LISTENING" ] || return 0
    sleep 1
  done
  fail "the test is void: nothing is listening to what the daemon creates"
}

stop_recording() {
  [ -n "$MADE_RECORDER" ] || return 0
  sleep "$RECORDER_SETTLE_SECONDS"
  kill "$MADE_RECORDER" 2>/dev/null || true
  wait "$MADE_RECORDER" 2>/dev/null || true
  MADE_RECORDER=""
}

# work <what DockBack is asked to do next> — what is created from now on is that work's.
work() {
  step "$1"
  printf '%s' "$1" > "$MADE/$RECORDER_WORK"
  printf '%s\n' "$1" >> "$MADE/$RECORDER_WORK_DONE"
}

mount_sources() { docker inspect -f '{{range .Mounts}}{{println .Source}}{{end}}' "$1"; }
volume_place() { docker volume inspect -f '{{.Mountpoint}}' "$1"; }

# of_what_was_made <listed|counted|holds|offenders> [python expression] — the records
# read back. "listed" prints each kind of helper once with how often it was made;
# "counted" prints how many records the expression names; "holds" is true when the
# expression is; "offenders" is true when no helper satisfies the expression, in
# which h is the helper, and prints those that do.
of_what_was_made() {
  HELPER_MARK="$HELPER_MARK" DRILL_CONTAINER_PREFIX="$DRILL_CONTAINER_PREFIX" HELPER_CAPABILITIES="$HELPER_CAPABILITIES" \
    HELPER_LOOK_MOUNTS="$HELPER_LOOK_MOUNTS" \
    BACKUP_WORK="$BACKUP_WORK" DOCKER_SOCKET="$DOCKER_SOCKET" WORKED_FOR="$WORKED_FOR" BYSTANDER_HOLDS="$BYSTANDER_HOLDS" \
    RECORDER_WORK_DONE="$RECORDER_WORK_DONE" ONE_FILE_WORK="$ONE_FILE_WORK" STARTED_RECORD_PREFIX="$STARTED_RECORD_PREFIX" \
    python3 - "$MADE" "$@" <<'PYTHON'
import collections, glob, json, os, sys

folder, asked = sys.argv[1:3]
expression = sys.argv[3] if len(sys.argv) > 3 else ""
COMMAND_SHOWN = 90
OFFENDERS_SHOWN = 8
READ_WRITE, READ_ONLY = "read-write", "read-only"
# The kernel's numbers for the capabilities a helper is given back (linux/capability.h).
CAPABILITY_NUMBERS = {"CHOWN": 0, "DAC_OVERRIDE": 1, "FOWNER": 3, "FSETID": 4, "MKNOD": 27, "SETFCAP": 31}
SET_THAT_BOUNDS_THEM = "CapBnd"
# A helper that runs as a user other than root, such as the restore's write probe, holds fewer of them, or none.
SETS_THAT_HOLD_AT_MOST_THEM = ("CapPrm", "CapEff")
SETS_THAT_HOLD_NONE = ("CapInh", "CapAmb")
NO_PRIVILEGE_TO_GAIN = "1"
# How the daemon records a container that runs as root: no user named, or root's.
ROOT_USERS = ("", "0", "root")
look_mounts = os.environ["HELPER_LOOK_MOUNTS"]
mark = os.environ["HELPER_MARK"]
drill_prefix = os.environ["DRILL_CONTAINER_PREFIX"]
file_capabilities = set(os.environ["HELPER_CAPABILITIES"].split())
sockets = {os.environ["DOCKER_SOCKET"], os.path.realpath(os.environ["DOCKER_SOCKET"])}
worked_for = set(filter(None, os.environ["WORKED_FOR"].split("\n")))
bystander = list(filter(None, os.environ["BYSTANDER_HOLDS"].split("\n")))
records = [json.load(open(name)) for name in sorted(glob.glob(os.path.join(folder, "[0-9]*.json")))]
work_done = [line.strip() for line in open(os.path.join(folder, os.environ["RECORDER_WORK_DONE"])) if line.strip()]
one_file_work = os.environ["ONE_FILE_WORK"]
started_prefix = os.environ["STARTED_RECORD_PREFIX"]
started = {os.path.basename(name)[len(started_prefix):-len(".json")]: json.load(open(name))
           for name in glob.glob(os.path.join(folder, started_prefix + "*.json"))}


def is_helper(r):
    return mark in r["said_of_it"] and not r["said_of_it"].get("name", "").startswith(drill_prefix)


def host(r):
    return r["container"]["HostConfig"]


def mounts(r):
    return r["container"]["Mounts"] or []


def command(r):
    settings = r["container"]["Config"]
    return " ".join((settings.get("Entrypoint") or []) + (settings.get("Cmd") or []))


def capabilities(r):
    return {name.replace("CAP_", "") for name in host(r)["CapAdd"] or []}


def may_gain_privileges(r):
    return not any(option.startswith("no-new-privileges") and not option.endswith(":false") for option in host(r)["SecurityOpt"] or [])


def shares_the_host(r):
    return any(host(r)[shared] == "host" for shared in ("PidMode", "IpcMode", "UTSMode", "UsernsMode", "NetworkMode"))


def is_backup(r):
    return r["work"].startswith(os.environ["BACKUP_WORK"])


def kernel_held(r):
    """What the kernel held for the helper's first process, when it was read in time."""
    return started.get(r["container"]["Id"])


def kernel_differs(r):
    """True when the kernel bounds the helper by other capabilities than the daemon was asked for,
    lets it hold one it was not asked for, or leaves it a privilege to gain."""
    numbers = [CAPABILITY_NUMBERS.get(name) for name in capabilities(r)]
    if None in numbers:
        return True
    asked_for = sum(1 << number for number in numbers)
    held = kernel_held(r)
    return (int(held[SET_THAT_BOUNDS_THEM], 16) != asked_for
            or any(int(held[name], 16) & ~asked_for for name in SETS_THAT_HOLD_AT_MOST_THEM)
            or any(int(held[name], 16) for name in SETS_THAT_HOLD_NONE)
            or held["NoNewPrivs"] != NO_PRIVILEGE_TO_GAIN)


def reaches(source, place):
    return place == source or place.startswith(source.rstrip("/") + "/")


def holds_a_socket(source):
    """True for a folder the Docker socket lies in, however deep: the host's root is one."""
    return any(source != socket and reaches(source, socket) for socket in sockets)


def looks_only(r):
    """True for a helper that was given a path only to look at it."""
    return any(m["Destination"].startswith(look_mounts) for m in mounts(r))


def runs_as_root(r):
    return (r["container"]["Config"].get("User") or "").split(":")[0] in ROOT_USERS


def given(r):
    return ", ".join("%s at %s %s" % (m["Source"], m["Destination"], READ_WRITE if m["RW"] else READ_ONLY) for m in mounts(r)) or "nothing"


def shown(r):
    return "%s | %s | %s" % (r["work"], command(r)[:COMMAND_SHOWN], given(r))


helpers = [r for r in records if is_helper(r)]
others = [r for r in records if not is_helper(r)]
looked_at = [r for r in helpers if r["seen"]]
read_by_the_kernel = [r for r in looked_at if kernel_held(r)]
allowed = worked_for | {m["Source"] for r in others if r["seen"] for m in mounts(r)}


def of_what_it_works_for(source):
    """True for a volume or a folder of what the helper works for, and for a file
    or a folder inside one: a helper that reads one file is given that file."""
    return any(reaches(place, source) for place in allowed)


if asked == "listed":
    for line, count in sorted(collections.Counter(shown(r) for r in looked_at).items()):
        print("    %3d x %s" % (count, line))
    for r in others:
        print("    made, and not a helper: %s from %s (%s)" % (r["said_of_it"].get("name", ""), r["said_of_it"].get("image", ""), r["work"]))
    sys.exit(0)
if asked == "counted":
    print(len(eval(expression)))
    sys.exit(0)
if asked == "holds":
    sys.exit(0 if eval(expression) else 1)
offenders = collections.Counter(shown(h) for h in looked_at if eval(expression, dict(globals(), h=h)))
for line, count in sorted(offenders.items())[:OFFENDERS_SHOWN]:
    print("    %3d x %s" % (count, line))
sys.exit(1 if offenders else 0)
PYTHON
}

made_holds() { of_what_was_made holds "$1"; }
made_count() { of_what_was_made counted "$1"; }
no_helper_that() { of_what_was_made offenders "$1"; }

# keep_what_was_made — every record, and the list of them, kept beside the logs.
keep_what_was_made() {
  of_what_was_made listed | keep_evidence helpers.txt
  [ -n "${E2E_LOG_DIR:-}" ] || return 0
  mkdir -p "$E2E_LOG_DIR/$EVIDENCE_FOLDER_NAME/$CONTAINERS_MADE_EVIDENCE"
  cp "$MADE"/[0-9]*.json "$MADE/$STARTED_RECORD_PREFIX"*.json "$E2E_LOG_DIR/$EVIDENCE_FOLDER_NAME/$CONTAINERS_MADE_EVIDENCE/"
}

# project_in <project> <folder> <volume> — a Compose project in that folder, with one
# service that mounts a folder of the project's own and, read-only, a part of the
# volume, and declares the ids it runs as.
project_in() {
  mkdir -p "$2/$(dirname "$PROJECT_SETTING")"
  echo original > "$2/$PROJECT_SETTING"
  cat > "$2/$PROJECT_FILE_NAME" <<COMPOSE
services:
  $PROJECT_SERVICE:
    image: alpine
    command: ["sleep", "3600"]
    environment:
      PUID: "$PROJECT_DECLARES_UID"
      PGID: "$PROJECT_DECLARES_GID"
    volumes:
      - ./$(dirname "$PROJECT_SETTING"):/settings
      - type: $MOUNT_OF_A_VOLUME
        source: $PROJECT_VOLUME_KEY
        target: $PROJECT_PART_AT
        read_only: true
        volume:
          subpath: $PROJECT_PART
volumes:
  $PROJECT_VOLUME_KEY:
    external: true
    name: $3
COMPOSE
  docker compose -p "$1" --project-directory "$2" -f "$2/$PROJECT_FILE_NAME" up -d --quiet-pull >/dev/null 2>&1 \
    || fail "the Compose project did not come up"
}

# owner_of <path> — the ids that own it, or nothing when it is not there.
owner_of() { stat -c '%u:%g' "$1" 2>/dev/null || true; }

# belongs_to <path> <uid:gid> — the path is owned by those ids.
belongs_to() {
  local owner
  owner="$(owner_of "$1")"
  [ "$owner" = "$2" ] || fail "$1 belongs to ${owner:-nobody, for it is not there}, and not to $2"
}

# project_comes_back <project> <file> <content> — a restore of the project that
# rebuilds its folder ends well, and the folder holds the file again.
project_comes_back() {
  local log="" attempt
  api POST "/api/nodes/local/stacks/$1/restore?reconstruct_host=true" >/dev/null || fail "the project's restore was refused"
  for attempt in $(seq 1 "$PROJECT_RESTORE_WAIT_SECONDS"); do
    log="$(api GET "/api/backups/stack:$1/log" || true)"
    ! grep -qE "$PROJECT_RESTORE_FAILED" <<< "$log" || fail "the project's restore failed: $(cut -c1-600 <<< "$log")"
    ! grep -qF "$PROJECT_RESTORED" <<< "$log" || break
    sleep 1
  done
  [ "$(tr -d '[:space:]' < "$2")" = "$3" ]
}

# rebuilt_mounts_the_part <project> <folder> — the compose file DockBack rebuilt in
# the project's folder mounts the part of a volume the project's service mounts, as
# the service holds it: Compose reads it as a volume, read-only, given the part and
# not the whole.
rebuilt_mounts_the_part() {
  local found
  found="$(docker compose -p "$1" --project-directory "$2" -f "$2/$REBUILT_PROJECT_FILE_NAME" config --format json \
    | jget '[(m["type"], (m.get("volume") or {}).get("subpath"), m.get("read_only", False)) for s in d["services"].values() for m in s.get("volumes") or [] if m["target"] == "'"$PROJECT_PART_AT"'"]')" || true
  [ "$found" = "[('$MOUNT_OF_A_VOLUME', '$PROJECT_PART', True)]" ] \
    || fail "Compose reads the mount at $PROJECT_PART_AT of $REBUILT_PROJECT_FILE_NAME as ${found:-nothing} (type, part, read-only)"
}

# puts_one_file_back <backup-id> <container-id> <file> <content> — one file of the
# backup is restored into the container, and holds what the backup held.
puts_one_file_back() {
  api POST "/api/backups/$1/restore-file" "{\"path\":\"$3\",\"target_id\":\"$2\",\"node_id\":\"local\"}" >/dev/null
  [ "$(docker exec "$TARGET" cat "$3" | tr -d '[:space:]')" = "$4" ]
}

# refuses_one_file <backup-id> <container-id> <file> <where it would lie on the host> —
# the restore of one file is refused for where the file lies, and the host is given
# no such file. A stack that is busy is refused with the same status, so the reason
# is read too.
REFUSED_AND_NOT_WRITTEN=409
REFUSAL_OF_THE_SOCKETS_FOLDER="DockBack writes nothing there"
refuses_one_file() {
  local answered
  answered="$(curl -sS -o "$RESTORE_REPLY" -w '%{http_code}' "${auth[@]}" -X POST "$BASE/api/backups/$1/restore-file" \
    -d "{\"path\":\"$3\",\"target_id\":\"$2\",\"node_id\":\"local\"}")"
  [ "$answered" = "$REFUSED_AND_NOT_WRITTEN" ] || fail "the restore of $3 was answered with $answered: $(cut -c1-200 "$RESTORE_REPLY")"
  grep -q "$REFUSAL_OF_THE_SOCKETS_FOLDER" "$RESTORE_REPLY" || fail "the refusal of $3 does not give the reason: $(cut -c1-200 "$RESTORE_REPLY")"
  [ ! -e "$4" ] || fail "$4 was written on the host"
}

# id_now <container> — DockBack's id for a container as the daemon has it now,
# which making the container anew changes.
id_now() {
  local seen="" attempt
  for attempt in $(seq 1 "$NODE_DISCOVERY_ATTEMPTS"); do
    seen="$(find_container "$1")"
    case "$(docker inspect -f '{{.Id}}' "$1")" in "$seen"*) break ;; esac
    sleep 2
  done
  printf '%s' "$seen"
}

# volume_comes_back <backup-id> <JSON members> <container> <file> <content> — a
# restore in place ends well and the container's file holds what the backup held.
volume_comes_back() {
  finished_restore "$1" "$2"
  [ "$(docker exec "$3" cat "$4" | tr -d '[:space:]')" = "$5" ]
}

# part_mount <volume> — how a container is told to mount the tenant's part of it.
part_mount() { printf 'type=volume,src=%s,dst=%s,volume-subpath=%s' "$1" "$TENANT_KEEPS_ITS_DATA_AT" "$TENANT_PART"; }

# entries_of <volume> — every entry the volume holds, named from its root.
entries_of() {
  docker run --rm -v "$1":"$WHOLE_VOLUME_AT":ro alpine sh -c 'cd "$1" && find . -mindepth 1 | sort' entries "$WHOLE_VOLUME_AT"
}

# beside_the_part <volume> <part> — one hash over the name, type, mode, owner and
# bytes of every entry the volume holds outside that part.
beside_the_part() {
  docker run --rm -v "$1":"$WHOLE_VOLUME_AT":ro alpine sh -c '
    cd "$1" && find . -mindepth 1 | sort | while read -r entry; do
      case "$entry" in "./$2"|"./$2"/*) continue ;; esac
      stat -c "%n|%F|%a|%u|%g" "$entry"
      if [ -f "$entry" ]; then sha256sum < "$entry"; fi
    done | sha256sum | cut -d" " -f1' beside "$WHOLE_VOLUME_AT" "$2"
}

# starts_with_its_file <container> <file> <content> — the container starts, or
# runs already, and its file holds that content.
starts_with_its_file() {
  docker start "$1" >/dev/null || fail "$1 does not start"
  [ "$(docker exec "$1" cat "$2" | tr -d '[:space:]')" = "$3" ]
}

# mounts_held <backup-id> — where, in the container, lies each mount the backup
# holds and each folder of the host it recorded.
mounts_held() {
  catalog_field "$1" '" ".join(sorted({v["destination"] for kind in '"$MANIFEST_MOUNT_LISTS"' for v in json.loads(d["manifest_json"]).get(kind) or []}))'
}

# folder_comes_back <backup-id> <JSON members> <file> <content> — a restore in place
# ends well and a folder of the host that was gone holds its file again.
folder_comes_back() {
  finished_restore "$1" "$2"
  [ "$(tr -d '[:space:]' < "$3")" = "$4" ]
}

drill_passes() {
  local result="" attempt
  api POST "/api/backups/$1/drill" >/dev/null || fail "the drill was not accepted"
  for attempt in $(seq 1 "$DRILL_RESULT_WAIT_SECONDS"); do
    result="$(api GET /api/drills | jget '"".join(str(r["ok"]) for r in d if r["backup_id"]=="'"$1"'")')"
    [ -z "$result" ] || break
    sleep 1
  done
  [ "$result" = "$DRILL_PASSED" ]
}

# volume_is_restored <backup-id> — the backup of a volume by itself is restored,
# whose record is kept under a name of DockBack's own.
volume_is_restored() {
  case "$(request_restore "$1" "$(openssl rand -hex 16)" '"node_id":"local","snapshot":false,"volumes":true')" in
    2*) ;;
    *) fail "the restore was refused: $(cat "$RESTORE_REPLY")" ;;
  esac
  [ "$(await_restore "$1" "")" = "ok" ]
}

case_helper_authority() {
  local BYSTANDER="dback-e2e-bystander-$SUFFIX" COPY="dback-e2e-copy-$SUFFIX" ALONE="dback-e2e-alone-$SUFFIX" BYSTANDER_VOLUME="$VOL-bystander"
  local PROJECT="dback-e2e-project-$SUFFIX" HOLDER="dback-e2e-holder-$SUFFIX" HOLDER_VOLUME="$VOL-holder" PROJECT_VOLUME="$VOL-project"
  local PROJECT_CONTAINER="$PROJECT-$PROJECT_SERVICE-1"
  local every="every helper" backups="a backup's helpers" beside="the bystander" works="the work" kernel="the kernel"
  local IN_PLACE='"node_id":"local","volumes":true,"database":false'
  local FOLDERS TARGET_FOLDER BYSTANDER_FOLDER PROJECT_FOLDER CID FULL_ID DELTA_ID ALONE_ID PROJECT_ID BYSTANDER_BEFORE volume
  local HOLDER_ID HOLDER_BACKUP
  local EARLIER="dback-e2e-earlier-$SUFFIX" EARLIER_VOLUME="$VOL-earlier" EARLIER_FILE="dback-e2e-earlier-$SUFFIX"
  local EARLIER_FOLDER EARLIER_ID EARLIER_BACKUP SOCKETS_FOLDER
  local TENANT="dback-e2e-tenant-$SUFFIX" SHARED_VOLUME="$VOL-shared" TENANT_ID TENANT_BACKUP BESIDE_BEFORE
  EXTRA_CONTAINERS+=("$BYSTANDER" "$COPY" "$HOLDER" "$EARLIER" "$TENANT")
  EXTRA_VOLUMES+=("$BYSTANDER_VOLUME" "$ALONE" "$HOLDER_VOLUME" "$EARLIER_VOLUME" "$SHARED_VOLUME" "$PROJECT_VOLUME")
  EXTRA_PROJECTS+=("$PROJECT")
  CASE_CLEANUP=stop_recording
  HOSTDIR="$(mktemp -d /tmp/dback-e2e-helpers-XXXXXX)"
  FOLDERS="$HOSTDIR/folders"
  TARGET_FOLDER="$FOLDERS/target"
  BYSTANDER_FOLDER="$FOLDERS/bystander"
  PROJECT_FOLDER="$FOLDERS/$PROJECT"
  EARLIER_FOLDER="$FOLDERS/earlier"
  SOCKETS_FOLDER="$(dirname "$DOCKER_SOCKET")"

  step "A target with a volume and a folder of the host, a Compose project, a holder of the Docker socket and of folders that hold it, one that will mount the socket's folder, a tenant of a part of a volume, and a bystander with its own beside them"
  mkdir -p "$TARGET_FOLDER" "$BYSTANDER_FOLDER" "$EARLIER_FOLDER"
  echo original > "$EARLIER_FOLDER/$EARLIER_FILE"
  echo original > "$TARGET_FOLDER/setting"
  echo bystander > "$BYSTANDER_FOLDER/setting"
  owned_volume "$VOL" "$ROLE_TARGET"
  owned_volume "$BYSTANDER_VOLUME" "$ROLE_BYSTANDER"
  owned_volume "$ALONE" "$ROLE_TARGET"
  owned_volume "$HOLDER_VOLUME" "$ROLE_TARGET"
  owned_volume "$EARLIER_VOLUME" "$ROLE_TARGET"
  docker run -d --name "$TARGET" -v "$VOL":/data -v "$TARGET_FOLDER":/folder alpine \
    sh -c 'echo original > /data/kept; echo original > /data/changed; exec sleep 3600' >/dev/null
  docker run -d --name "$BYSTANDER" -v "$BYSTANDER_VOLUME":/data -v "$BYSTANDER_FOLDER":/folder alpine sleep 3600 >/dev/null
  # The holder's file is written once it runs, and not by its command: a restore
  # starts the container again, and the file must then be the restore's.
  docker run -d --name "$HOLDER" -v "$HOLDER_VOLUME":"$HOLDER_KEEPS_ITS_DATA_AT" -v "$DOCKER_SOCKET":"$DOCKER_SOCKET":ro \
    -v "$SOCKETS_FOLDER":"$HOLDER_SEES_THE_SOCKETS_FOLDER_AT":ro -v "$HOST_ROOT":"$HOLDER_SEES_THE_HOST_AT":ro alpine sleep 3600 >/dev/null
  docker exec "$HOLDER" sh -c "echo original > $HOLDER_KEEPS_ITS_DATA_AT/$HOLDER_FILE"
  docker run -d --name "$EARLIER" -v "$EARLIER_VOLUME":"$HOLDER_KEEPS_ITS_DATA_AT" -v "$EARLIER_FOLDER":"$HOLDER_SEES_THE_SOCKETS_FOLDER_AT" alpine sleep 3600 >/dev/null
  docker exec "$EARLIER" sh -c "echo original > $HOLDER_KEEPS_ITS_DATA_AT/$HOLDER_FILE"
  owned_volume "$SHARED_VOLUME" "$ROLE_TARGET"
  docker run --rm -v "$SHARED_VOLUME":"$WHOLE_VOLUME_AT" alpine sh -c "mkdir -p $WHOLE_VOLUME_AT/$TENANT_PART $WHOLE_VOLUME_AT/$OTHER_TENANTS_PART \
    && echo original > $WHOLE_VOLUME_AT/$TENANT_PART/$TENANT_FILE && echo theirs > $WHOLE_VOLUME_AT/$OTHER_TENANTS_PART/$TENANT_FILE \
    && echo theirs > $WHOLE_VOLUME_AT/$TENANT_FILE"
  docker run -d --name "$TENANT" --mount "$(part_mount "$SHARED_VOLUME")" alpine sleep 3600 >/dev/null
  owned_volume "$PROJECT_VOLUME" "$ROLE_TARGET"
  docker run --rm -v "$PROJECT_VOLUME":"$WHOLE_VOLUME_AT" alpine mkdir -p "$WHOLE_VOLUME_AT/$PROJECT_PART"
  project_in "$PROJECT" "$PROJECT_FOLDER" "$PROJECT_VOLUME"
  [ "$(owner_of "$PROJECT_FOLDER")" = "$OWNER_OF_WHAT_ROOT_MAKES" ] \
    || fail "the test is void: the project's folder belongs to $(owner_of "$PROJECT_FOLDER"), so its backup records an owner for it"
  CID="$(find_container "$TARGET")"
  PROJECT_ID="$(find_container "$PROJECT_CONTAINER")"
  HOLDER_ID="$(find_container "$HOLDER")"
  EARLIER_ID="$(find_container "$EARLIER")"
  TENANT_ID="$(find_container "$TENANT")"
  # Of what the holder mounts only its volume is DockBack's to work on. The earlier
  # one's are its volume and the folder it mounts while it is backed up. The
  # tenant's is the volume it mounts a part of: the daemon names the volume's root
  # as the source of a part, for the tenant and for a helper alike.
  WORKED_FOR="$(mount_sources "$TARGET"; volume_place "$ALONE"; mount_sources "$PROJECT_CONTAINER"; printf '%s\n' "$PROJECT_FOLDER"; volume_place "$HOLDER_VOLUME"; mount_sources "$EARLIER"; volume_place "$SHARED_VOLUME")"
  BYSTANDER_HOLDS="$(mount_sources "$BYSTANDER")"
  BYSTANDER_BEFORE="$(fingerprint_of "$BYSTANDER_VOLUME") $(fingerprint_of "$BYSTANDER_FOLDER")"
  printf '  the target mounts:\n%s\n  the bystander mounts:\n%s\n  the holder mounts:\n%s\n' "$(mount_sources "$TARGET" | sed 's/^/    /')" \
    "$(printf '%s\n' "$BYSTANDER_HOLDS" | sed 's/^/    /')" "$(mount_sources "$HOLDER" | sed 's/^/    /')"
  record_what_is_made

  work "$BACKUP_WORK: the container stopped"
  FULL_ID="$(verified_backup local "$CID" '"pause_mode":"stop"')"
  # A fresh install keeps the three newest backups of a container and prunes the
  # rest, and the row makes more than three: the one it restores from last is pinned.
  api PUT "/api/backups/$FULL_ID/pin" '{"pinned":true}' >/dev/null || fail "could not pin the first backup"
  work "$BACKUP_WORK: the container paused"
  verified_backup local "$CID" '"pause_mode":"pause"' >/dev/null
  work "$BACKUP_WORK: the container left running"
  verified_backup local "$CID" '"pause_mode":"none"' >/dev/null
  work "$BACKUP_WORK: a delta"
  api PUT "/api/nodes/local/containers/$CID/backup-options" '{"incremental":true,"incremental_full_every":5,"compression":"balanced"}' >/dev/null \
    || fail "could not turn incremental on"
  sleep "$DELTA_APART_SECONDS"
  docker exec "$TARGET" sh -c 'echo later > /data/changed'
  DELTA_ID="$(verified_backup local "$CID")"
  [ "$(catalog_field "$DELTA_ID" 'json.loads(d["manifest_json"]).get("incremental", False)')" = "True" ] || fail "the test is void: no delta was made"
  work "$BACKUP_WORK: a volume by itself"
  ALONE_ID="$(api POST "/api/nodes/local/orphan-volumes/$ALONE/backup" | jget 'd["backup_id"]')" || fail "the volume's backup was refused"
  [ "$(await_backup "$ALONE_ID")" = "success/verified" ] || fail "the volume's backup did not verify"
  work "$BACKUP_WORK: a service of a Compose project, with the project's folder"
  verified_backup local "$PROJECT_ID" >/dev/null
  work "$BACKUP_WORK: $HOLDER_WORK"
  HOLDER_BACKUP="$(verified_backup local "$HOLDER_ID")"
  cell "$works" "the backup of $HOLDER_WORK holds its volume and nothing of the host" \
    [ "$(mounts_held "$HOLDER_BACKUP")" = "$HOLDER_KEEPS_ITS_DATA_AT" ]
  work "$BACKUP_WORK: $EARLIER_BACKUP_WORK"
  EARLIER_BACKUP="$(verified_backup local "$EARLIER_ID")"
  [ "$(mounts_held "$EARLIER_BACKUP")" = "$HOLDER_KEEPS_ITS_DATA_AT $HOLDER_SEES_THE_SOCKETS_FOLDER_AT" ] \
    || fail "the test is void: the backup does not hold the folder the container mounted: $(mounts_held "$EARLIER_BACKUP")"
  work "$BACKUP_WORK: $TENANT_WORK"
  TENANT_BACKUP="$(verified_backup local "$TENANT_ID")"
  [ "$(mounts_held "$TENANT_BACKUP")" = "$TENANT_KEEPS_ITS_DATA_AT" ] \
    || fail "the test is void: the backup does not hold the part the tenant mounts: $(mounts_held "$TENANT_BACKUP")"

  work "$RESTORE_WORK: in place, from the chain"
  docker exec "$TARGET" sh -c 'echo edited > /data/changed; rm -f /data/kept'
  cell "$works" "a restore in place ends well" finished_restore "$DELTA_ID" "$IN_PLACE,\"target_id\":\"$CID\",\"snapshot\":true"
  work "$ONE_FILE_WORK"
  docker exec "$TARGET" sh -c 'echo edited > /data/kept'
  cell "$works" "one file is put back" puts_one_file_back "$FULL_ID" "$CID" /data/kept original
  work "$RESTORE_WORK: in place, after the folder of the host was deleted"
  rm -rf "$TARGET_FOLDER"
  cell "$works" "a restore in place brings the folder back" \
    folder_comes_back "$FULL_ID" "$IN_PLACE,\"target_id\":\"$CID\",\"snapshot\":true" "$TARGET_FOLDER/setting" original
  work "$RESTORE_WORK: a copy beside the original"
  cell "$works" "a copy beside the original is made" \
    finished_restore "$FULL_ID" "$IN_PLACE,\"target_id\":\"$CID\",\"snapshot\":false,\"as_name\":\"$COPY\",\"isolated\":true"
  for volume in $(docker inspect -f '{{range .Mounts}}{{.Name}} {{end}}' "$COPY" 2>/dev/null); do EXTRA_VOLUMES+=("$volume"); done
  work "$DRILL_WORK"
  cell "$works" "a drill of the backup passes" drill_passes "$FULL_ID"
  work "$RESTORE_WORK: the volume by itself"
  cell "$works" "the volume backed up by itself is restored" volume_is_restored "$ALONE_ID"
  work "$RESTORE_WORK: the Compose project, after its folder was deleted"
  rm -rf "$PROJECT_FOLDER"
  cell "$works" "a restore of the project brings its folder back" project_comes_back "$PROJECT" "$PROJECT_FOLDER/$PROJECT_SETTING" original
  cell "$works" "and the folder, which Docker made anew, goes to the ids the project's service declares" \
    belongs_to "$PROJECT_FOLDER" "$PROJECT_DECLARES_UID:$PROJECT_DECLARES_GID"
  cell "$works" "and the compose file DockBack rebuilt beside the project's own mounts the part of a volume the service mounts as that part, read-only" \
    rebuilt_mounts_the_part "$PROJECT" "$PROJECT_FOLDER"
  work "$RESTORE_WORK: in place, of $HOLDER_WORK"
  docker exec "$HOLDER" sh -c "echo edited > $HOLDER_KEEPS_ITS_DATA_AT/$HOLDER_FILE"
  cell "$works" "a restore in place of $HOLDER_WORK brings its volume back" \
    volume_comes_back "$HOLDER_BACKUP" "$IN_PLACE,\"target_id\":\"$HOLDER_ID\",\"snapshot\":true" "$HOLDER" "$HOLDER_KEEPS_ITS_DATA_AT/$HOLDER_FILE" original
  work "$RESTORE_WORK: in place, of $EARLIER_RESTORE_WORK"
  # The same container as its operator would have it now: the same name and volume,
  # and the socket's folder where the backup holds a folder of the container's own.
  # It holds that folder writable, so a write through its mount would not be refused
  # by the daemon.
  docker rm -f "$EARLIER" >/dev/null
  docker run -d --name "$EARLIER" -v "$EARLIER_VOLUME":"$HOLDER_KEEPS_ITS_DATA_AT" -v "$SOCKETS_FOLDER":"$HOLDER_SEES_THE_SOCKETS_FOLDER_AT" alpine sleep 3600 >/dev/null
  docker exec "$EARLIER" sh -c "echo edited > $HOLDER_KEEPS_ITS_DATA_AT/$HOLDER_FILE"
  EARLIER_ID="$(id_now "$EARLIER")"
  cell "$works" "a restore in place of $EARLIER_RESTORE_WORK brings its volume back" \
    volume_comes_back "$EARLIER_BACKUP" "$IN_PLACE,\"target_id\":\"$EARLIER_ID\",\"snapshot\":true" "$EARLIER" "$HOLDER_KEEPS_ITS_DATA_AT/$HOLDER_FILE" original
  cell "$works" "that restore says which part of the backup it left out" \
    await_log "$EARLIER_BACKUP" "This backup holds $HOLDER_SEES_THE_SOCKETS_FOLDER_AT, which this container mounts from $SOCKETS_FOLDER" 1
  cell "$works" "and the folder the Docker socket lies in was given nothing of the backup" [ ! -e "$SOCKETS_FOLDER/$EARLIER_FILE" ]
  cell "$works" "one file of that backup that lies in that folder is not put back either" \
    refuses_one_file "$EARLIER_BACKUP" "$EARLIER_ID" "$HOLDER_SEES_THE_SOCKETS_FOLDER_AT/$EARLIER_FILE" "$SOCKETS_FOLDER/$EARLIER_FILE"
  rm -f "$SOCKETS_FOLDER/$EARLIER_FILE" 2>/dev/null || true
  work "$RESTORE_WORK: in place, of $TENANT_WORK"
  docker exec "$TENANT" sh -c "echo edited > $TENANT_KEEPS_ITS_DATA_AT/$TENANT_FILE"
  BESIDE_BEFORE="$(beside_the_part "$SHARED_VOLUME" "$TENANT_PART")"
  cell "$works" "a restore in place of $TENANT_WORK brings its file back in that part" \
    volume_comes_back "$TENANT_BACKUP" "$IN_PLACE,\"target_id\":\"$TENANT_ID\",\"snapshot\":true" "$TENANT" "$TENANT_KEEPS_ITS_DATA_AT/$TENANT_FILE" original
  cell "$works" "and what the volume holds beside that part is as it was" \
    [ "$(beside_the_part "$SHARED_VOLUME" "$TENANT_PART")" = "$BESIDE_BEFORE" ]
  work "$RESTORE_WORK: of $TENANT_WORK, after the container and the volume are gone"
  docker rm -f "$TENANT" >/dev/null
  docker volume rm "$SHARED_VOLUME" >/dev/null
  cell "$works" "a restore of $TENANT_WORK brings the container back with its file, after it and the volume are gone" \
    volume_comes_back "$TENANT_BACKUP" "$IN_PLACE,\"target_id\":\"$TENANT_ID\",\"snapshot\":false" "$TENANT" "$TENANT_KEEPS_ITS_DATA_AT/$TENANT_FILE" original
  cell "$works" "that restore says which part of the volume it made" \
    await_log "$TENANT_BACKUP" "$(printf "$PART_MADE_SAYS" "$TENANT_PART" "$SHARED_VOLUME")" 1
  cell "$works" "and the volume, made anew, holds that part and nothing beside it" \
    [ "$(entries_of "$SHARED_VOLUME")" = "$(printf './%s\n' "$TENANTS_FOLDER" "$TENANT_PART" "$TENANT_PART/$TENANT_FILE")" ]
  work "$RESTORE_WORK: in place, of $TENANT_WORK whose volume no longer holds that part"
  # The same container as its operator would have it after the volume was lost and
  # made anew: Docker makes the container and does not start it. The restore before
  # may have left no volume, and a volume that is still in use is caught below.
  docker rm -f "$TENANT" >/dev/null
  docker volume rm "$SHARED_VOLUME" >/dev/null 2>&1 || true
  owned_volume "$SHARED_VOLUME" "$ROLE_TARGET"
  docker create --name "$TENANT" --mount "$(part_mount "$SHARED_VOLUME")" alpine sleep 3600 >/dev/null
  ! docker start "$TENANT" >/dev/null 2>&1 || fail "the test is void: Docker started a container that mounts a part its volume does not hold"
  TENANT_ID="$(id_now "$TENANT")"
  cell "$works" "a restore in place of $TENANT_WORK ends well, safety snapshot and all, where the volume no longer holds that part" \
    finished_restore "$TENANT_BACKUP" "$IN_PLACE,\"target_id\":\"$TENANT_ID\",\"snapshot\":true"
  cell "$works" "and the container, which Docker did not start before, starts and has its file" \
    starts_with_its_file "$TENANT" "$TENANT_KEEPS_ITS_DATA_AT/$TENANT_FILE" original
  stop_recording

  step "What DockBack started, and what each helper was given"
  keep_what_was_made
  cell "$every" "was looked at while it was there" made_holds 'len(looked_at) == len(helpers)'
  cell "$every" "and each kind of work started one, but the restore of one file, which the daemon copies in itself" \
    made_holds 'all(any(h["work"] == work for h in looked_at) == (work != one_file_work) for work in work_done)'
  cell "$every" "has no network" no_helper_that 'host(h)["NetworkMode"] != "none"'
  cell "$every" "drops every capability and is given back only the six that file work needs" \
    no_helper_that 'host(h)["CapDrop"] != ["ALL"] or not capabilities(h) <= file_capabilities'
  cell "$every" "may gain no privilege" no_helper_that 'may_gain_privileges(h)'
  cell "$every" "is unprivileged, shares no namespace of the host and is given no device" \
    no_helper_that 'host(h)["Privileged"] or shares_the_host(h) or host(h)["Devices"]'
  cell "$every" "is not given the Docker socket" no_helper_that 'any(m["Source"] in sockets for m in mounts(h))'
  cell "$every" "is not given a folder that holds the Docker socket either" no_helper_that 'any(holds_a_socket(m["Source"]) for m in mounts(h))'
  cell "$backups" "are given nothing they can write to" no_helper_that 'is_backup(h) and any(m["RW"] for m in mounts(h))'
  [ "$(made_count read_by_the_kernel)" -gt 0 ] || fail "the test is void: no helper ran long enough for the kernel to be asked about it"
  echo "  the kernel was asked about $(made_count read_by_the_kernel) of the $(made_count looked_at) helpers while they ran"
  cell "$kernel" "bounds a helper that drops every capability by the six it is given back, lets it hold no other, and leaves it no privilege to gain" \
    no_helper_that 'kernel_held(h) and host(h)["CapDrop"] == ["ALL"] and kernel_differs(h)'
  [ "$(made_count '[h for h in looked_at if looks_only(h)]')" -gt 0 ] || fail "the test is void: no helper was given a path only to look at it"
  cell "$every" "that is given a path only to look at it holds no capability and does not run as root" \
    no_helper_that 'looks_only(h) and (capabilities(h) or runs_as_root(h))'
  cell "$every" "is given only the volumes and the folders of what it works for, or what lies inside them" \
    no_helper_that 'any(not of_what_it_works_for(m["Source"]) for m in mounts(h))'
  cell "$beside" "nothing it mounts can be written by a helper" \
    no_helper_that 'any(m["RW"] and reaches(m["Source"], place) for m in mounts(h) for place in bystander)'
  cell "$beside" "nothing it mounts can be read by a helper" \
    no_helper_that 'any(reaches(m["Source"], place) for m in mounts(h) for place in bystander)'
  cell "$beside" "its volume and its folder are as they were" \
    [ "$(fingerprint_of "$BYSTANDER_VOLUME") $(fingerprint_of "$BYSTANDER_FOLDER")" = "$BYSTANDER_BEFORE" ]

  rm -rf "$MADE"
  cells_verdict "DockBack's helpers were given no network, few capabilities and only the mounts of what they worked for."
}

# ── case: archive-names ──────────────────────────────────────────────────────
#
# A delta's manifest lists the paths the delta saw deleted, and a restore of the
# chain removes them before it lays the delta over what came before. The manifest
# lies beside the archive at the destination, where whoever can write to the
# destination can change it. The row adds two paths to that list, one that climbs out
# of the folder being restored and one that is absolute, and asks what the offline
# recovery tool makes of the chain then, and what DockBack does. Each path leads to
# a file of the row's own, in a folder made for the run.
CHAIN_FOLDER_NAME="chain"
PLAIN_MANIFEST_SUFFIX=".manifest.json"
DELETE_LIST_MEMBER="deleted"
ORDER_FILE_NAME="APPLY_ORDER.txt"
ORDER_FOLDER_NAME="RESTORE_DIR"
ORDER_COMMANDS='^     (\(cd|tar) '
DELETE_LISTS_WRITTEN="*.removed.list"
OFFLINE_REFUSAL_SAYS="it is not a manifest DockBack wrote under this key"
OFFLINE_REFUSAL_EVIDENCE="offline-tool-refusal.txt"
NOTHING_WRITTEN_SAYS="the tool wrote nothing: no list and no order"
CANARY_BESIDE_NAME="canary-beside-$SUFFIX"
CANARY_ELSEWHERE_NAME="canary-elsewhere-$SUFFIX"
CANARY_CONTENT="still here"
COPY_CHECK_PASSED="True"
COPY_CHECK_FAILED="False"
REBUILT_BY_THE_DELTA="added=new changed=two steady=same"
ARCHIVE_WORKPLACE=""

# forget_archive_names — at teardown: the destination's volume and the row's folder.
forget_archive_names() {
  forget_data_proof
  rm -rf "$ARCHIVE_WORKPLACE"
}

# copied_backup <container-id> <destination-id> — a backup that verifies and has a
# good copy on the destination; print its id.
copied_backup() {
  local id state
  id="$(api POST /api/backups "{\"node_id\":\"local\",\"container_id\":\"$1\",\"compression\":\"balanced\",\"destinations\":[\"$2\"]}" | jget 'd["backup_id"]')"
  state="$(await_backup "$id")"
  [ "$state" = "success/verified" ] || fail "a backup that should have verified ended as $state: $(catalog_field "$id" 'd.get("error","")')"
  await_copy "$id" "$2"
  printf '%s' "$id"
}

# names_added_to <manifest> <path> [path ...] — the manifest's delete list with
# these paths added, written where the manifest lies and by nobody who holds a key.
names_added_to() {
  python3 - "$DELETE_LIST_MEMBER" "$@" <<'PYTHON'
import json, sys

member, manifest_file, added = sys.argv[1], sys.argv[2], sys.argv[3:]
with open(manifest_file) as kept:
    manifest = json.load(kept)
manifest[member] = (manifest.get(member) or []) + added
with open(manifest_file, "w") as kept:
    json.dump(manifest, kept)
PYTHON
}

# offline_order <folder that holds the chain> <archive> <where to> — the offline
# tool resolves the archive's chain from that folder's files alone.
offline_order() {
  python3 scripts/dockback-recover.py --key "$DOCKBACK_ENCRYPTION_KEY" --in "$1/$2" --apply-chain "$(dirname "$1/$2")" --out "$3"
}

# canary_beside <folder the tool wrote> / canary_elsewhere — the two files a delete
# list has no business naming: one beside the folder being restored, one elsewhere.
canary_beside() { printf '%s/%s' "$1" "$CANARY_BESIDE_NAME"; }
canary_elsewhere() { printf '%s/elsewhere/%s' "$ARCHIVE_WORKPLACE" "$CANARY_ELSEWHERE_NAME"; }

plant_canaries() {
  mkdir -p "$1" "$(dirname "$(canary_elsewhere)")"
  printf '%s\n' "$CANARY_CONTENT" | tee "$(canary_beside "$1")" > "$(canary_elsewhere)"
}

canaries_are_there() {
  [ "$(cat "$(canary_beside "$1")" 2>/dev/null)" = "$CANARY_CONTENT" ] && [ "$(cat "$(canary_elsewhere)" 2>/dev/null)" = "$CANARY_CONTENT" ]
}

# delete_lists <folder the tool wrote> — every path the tool wrote down to be
# removed, and nothing when it refused and wrote no folder. The tool ends each
# path of a list with a NUL byte.
delete_lists() {
  [ -d "$1" ] || return 0
  find "$1" -maxdepth 1 -name "$DELETE_LISTS_WRITTEN" -exec cat {} + 2>/dev/null | tr '\0' '\n' | sort
}

# names_outside <folder the tool wrote> — the paths of its delete lists that are
# absolute or climb out of the folder they are removed from.
names_outside() { delete_lists "$1" | grep -E '^/|(^|/)\.\.(/|$)' || true; }

names_nothing_outside() {
  local outside
  outside="$(names_outside "$1")"
  [ -z "$outside" ] && return 0
  printf '%s\n' "$outside" | sed 's/^/    to be removed: /'
  return 1
}

# offline_tool_refuses <folder that holds the chain> <archive> <where to> — the
# tool ends in an error, and says it is the manifest it will not follow. Any
# other failure is no refusal. What it said is kept beside the logs.
offline_tool_refuses() {
  local said
  said="$(offline_order "$1" "$2" "$3" 2>&1)" && return 1
  printf '%s\n' "$said" | keep_evidence "$OFFLINE_REFUSAL_EVIDENCE" >/dev/null
  case "$said" in *"$OFFLINE_REFUSAL_SAYS"*) return 0 ;; esac
  return 1
}

# follow_the_order <folder the tool wrote> — do what its order says, in the folder
# the order names.
follow_the_order() {
  mkdir "$1/$ORDER_FOLDER_NAME"
  ( cd "$1" && grep -E "$ORDER_COMMANDS" "$ORDER_FILE_NAME" | sh )
}

# holds_only_what_the_row_added <folder the tool wrote for the changed chain> <the
# one for the chain as written> — the changed chain's delete list is the delta's own
# and the row's two paths, and nothing else.
holds_only_what_the_row_added() {
  [ "$(delete_lists "$1" | grep -vxF -e "../$CANARY_BESIDE_NAME" -e "$(canary_elsewhere)" || true)" = "$(delete_lists "$2")" ]
}

# follow_the_changed_order <folder the tool wrote for the changed chain> <the one
# for the chain as written> — do what the tool's order says of the changed chain,
# when it wrote one. Nothing is removed on the word of a list the row does not know.
follow_the_changed_order() {
  [ -f "$1/$ORDER_FILE_NAME" ] || return 0
  holds_only_what_the_row_added "$1" "$2" || fail "the test is void: the tool's delete list holds more than the delta's own paths and the row's two"
  follow_the_order "$1" >/dev/null 2>&1 || true
}

# kept_order <folder the tool wrote> <evidence name> — the order it wrote, kept
# beside the logs when it wrote one.
kept_order() {
  [ -f "$1/$ORDER_FILE_NAME" ] || return 0
  keep_evidence "$2" < "$1/$ORDER_FILE_NAME" >/dev/null
}

# rebuilt <folder the tool wrote> — the files the order rebuilt, as "name=content"
# words in name order.
rebuilt() {
  ( cd "$1/$ORDER_FOLDER_NAME/data" && find . -type f ! -name "$OWNER_MARKER" | sort | while read -r file; do printf '%s=%s ' "${file#./}" "$(cat "$file")"; done ) | sed 's/ $//'
}

# order_rebuilds <folder the tool wrote> <files> — following its order rebuilds
# exactly these files.
order_rebuilds() {
  follow_the_order "$1"
  [ "$(rebuilt "$1")" = "$2" ]
}

# copy_check_says <backup-id> <destination-id> <True|False>
copy_check_says() { [ "$(checked_copy "$1" "$2")" = "$3" ]; }

case_archive_names() {
  local untouched="the chain as it was written" changed="a delete list changed at the destination" itself="DockBack itself"
  local CHAIN_PATH="$DESTINATION_INSIDE/$CHAIN_FOLDER_NAME" DEST CID FULL_ID DELTA_ID DELTA_KEY APP_ID ADOPTION AS_WRITTEN CHANGED AT_THE_DESTINATION
  CASE_CLEANUP=forget_archive_names
  ARCHIVE_WORKPLACE="$(mktemp -d)"
  ADOPTION="$ARCHIVE_WORKPLACE/adoption.json"
  AS_WRITTEN="$ARCHIVE_WORKPLACE/as-written"
  CHANGED="$ARCHIVE_WORKPLACE/changed"

  step "A full backup and its delta, which saw a file deleted, both copied to a destination"
  owned_volume "$VOL" "$ROLE_TARGET"
  docker run -d --name "$TARGET" -v "$VOL":/data alpine sleep 3600 >/dev/null
  docker exec "$TARGET" sh -c 'echo one > /data/changed; echo gone-later > /data/removed; echo same > /data/steady'
  CID="$(find_container "$TARGET")"
  DEST="$(add_local_destination "$CHAIN_FOLDER_NAME-$SUFFIX" "$CHAIN_PATH")" || fail "could not add the destination"
  api PUT "/api/nodes/local/containers/$CID/backup-options" '{"incremental":true,"incremental_full_every":5,"compression":"balanced"}' >/dev/null \
    || fail "could not turn incremental on"
  FULL_ID="$(copied_backup "$CID" "$DEST")"
  sleep "$DELTA_APART_SECONDS"
  docker exec "$TARGET" sh -c 'echo two > /data/changed; rm /data/removed; echo new > /data/added'
  DELTA_ID="$(copied_backup "$CID" "$DEST")"
  [ "$(catalog_field "$DELTA_ID" 'json.loads(d["manifest_json"]).get("incremental", False)')" = "True" ] || fail "the test is void: no delta was made"
  DELTA_KEY="$(catalog_field "$DELTA_ID" 'd["storage_key"]')"
  in_destination 'find . -type f | sort' | keep_evidence destination-files.txt | sed 's/^/    /'
  APP_ID="$("${COMPOSE[@]}" ps -q backup-app)"
  docker cp "$APP_ID:$CHAIN_PATH" "$AS_WRITTEN" >/dev/null 2>&1 || fail "could not copy the destination's files out"
  cp -a "$AS_WRITTEN" "$CHANGED"
  [ -f "$CHANGED/$DELTA_KEY$PLAIN_MANIFEST_SUFFIX" ] || fail "the test is void: the destination holds no manifest in the clear beside the delta"

  step "The offline tool, on the chain as it was written"
  cell "$untouched" "the offline tool resolves it from the destination's files alone" \
    offline_order "$AS_WRITTEN" "$DELTA_KEY" "$AS_WRITTEN-out"
  delete_lists "$AS_WRITTEN-out" | keep_evidence delete-list-as-written.txt | sed 's/^/    to be removed: /'
  cell "$untouched" "its delete list names nothing outside the folder being restored" names_nothing_outside "$AS_WRITTEN-out"
  plant_canaries "$AS_WRITTEN-out"
  cell "$untouched" "following its order rebuilds what the delta captured" order_rebuilds "$AS_WRITTEN-out" "$REBUILT_BY_THE_DELTA"
  cell "$untouched" "and removes nothing outside that folder" canaries_are_there "$AS_WRITTEN-out"

  step "The delta's manifest gets two more paths to delete, written by somebody who holds no key"
  names_added_to "$CHANGED/$DELTA_KEY$PLAIN_MANIFEST_SUFFIX" "../$CANARY_BESIDE_NAME" "$(canary_elsewhere)"
  cell "$changed" "the offline tool refuses the chain: its manifest is not the one DockBack signed" \
    offline_tool_refuses "$CHANGED" "$DELTA_KEY" "$CHANGED-out"
  [ -e "$CHANGED-out" ] || printf '    %s\n' "$NOTHING_WRITTEN_SAYS"
  delete_lists "$CHANGED-out" | keep_evidence delete-list-changed.txt | sed 's/^/    to be removed: /'
  kept_order "$CHANGED-out" order-changed.txt
  cell "$changed" "the delete list the tool writes names nothing outside the folder being restored" names_nothing_outside "$CHANGED-out"
  plant_canaries "$CHANGED-out"
  follow_the_changed_order "$CHANGED-out" "$AS_WRITTEN-out"
  cell "$changed" "following the tool's order removes nothing outside that folder" canaries_are_there "$CHANGED-out"

  step "The same change, made at the destination itself"
  cell "$itself" "its check of the full's copy, which nobody changed, passes" copy_check_says "$FULL_ID" "$DEST" "$COPY_CHECK_PASSED"
  AT_THE_DESTINATION="$(volume_place "$DESTINATION_VOLUME")/$CHAIN_FOLDER_NAME/$DELTA_KEY$PLAIN_MANIFEST_SUFFIX"
  [ -f "$AT_THE_DESTINATION" ] || fail "the test is void: the delta's manifest was not found at the destination"
  names_added_to "$AT_THE_DESTINATION" "../$CANARY_BESIDE_NAME" "$(canary_elsewhere)"
  cell "$itself" "its check of the delta's copy fails" copy_check_says "$DELTA_ID" "$DEST" "$COPY_CHECK_FAILED"
  api GET "/api/backups/$DELTA_ID" | keep_evidence catalog-delta-after-its-check.json >/dev/null

  step "A catalog that never saw the two backups adopts what the destination holds"
  restart_with_empty_catalog
  DEST="$(add_local_destination "$CHAIN_FOLDER_NAME-$SUFFIX" "$CHAIN_PATH")" || fail "could not add the destination again"
  api POST "/api/destinations/$DEST/adopt" | keep_evidence adoption.json > "$ADOPTION" || fail "the adoption was refused"
  echo "  adopted $(jget 'd["adopted"]' < "$ADOPTION"), left out $(jget 'd["skipped"]' < "$ADOPTION")"
  jget '"\n".join(s["key"]+": "+s["reason"] for s in d.get("skips") or [])' < "$ADOPTION" | sed 's/^/    left out: /'
  cell "$itself" "it adopts the full, which nobody changed" [ "$(catalog_field "$FULL_ID" 'd["status"]' 2>/dev/null || true)" = "success" ]
  cell "$itself" "and leaves out the delta whose manifest was changed" [ -z "$(catalog_field "$DELTA_ID" 'd["status"]' 2>/dev/null || true)" ]
  cell "$itself" "saying why" [ -n "$(jget '"".join(s["reason"] for s in d.get("skips") or [] if s["key"].startswith("'"$DELTA_KEY"'"))' < "$ADOPTION")" ]

  cells_verdict "a delete list changed at the destination was refused by the offline tool and by DockBack."
}

# ── case: journey-passkeys ───────────────────────────────────────────────────
#
# The one journey of the security matrix. A browser that is given an authenticator
# of its own adds a passkey through the page and signs in with it, and then tries it
# where it should be good for nothing.
PASSKEYS_JOURNEY="passkeys"
PASSKEY_METHOD="method=passkey"
SIGNED_IN_ACTION="login.ok"
SIGN_IN_REFUSED_ACTION="login.failed"
PASSKEY_SIGN_INS=3
PASSKEY_REFUSED=401
PASSKEY_FACTS=(added signed_in user_not_verified user_not_verified_and_not_asked_for signed_in_again at_another_port
  at_the_bare_address signed_in_before_removing removed after_removing)

# passkey_entries <action> — how many entries of the audit trail record that action
# for a passkey.
passkey_entries() {
  api GET /api/audit | jget 'len([e for e in d if e["action"]=="'"$1"'" and "'"$PASSKEY_METHOD"'" in e["detail"]])'
}

# refusals_the_browser_saw — how many answers to a passkey sign-in the journey saw
# the server refuse.
refusals_the_browser_saw() {
  python3 - "$SHOWN/$SHOWN_FILE_NAME" "$PASSKEY_REFUSED" <<'PYTHON'
import json, sys

facts, refused = json.load(open(sys.argv[1]))["facts"], int(sys.argv[2])
at_the_page = [status for name in ("user_not_verified", "user_not_verified_and_not_asked_for") for status in facts[name]["server_answered"]]
by_hand = [facts[name]["server_answered"] for name in ("at_another_port", "at_the_bare_address", "after_removing")]
print(len([status for status in at_the_page + by_hand if status == refused]))
PYTHON
}

every_refusal_is_written_down() {
  local seen written
  seen="$(refusals_the_browser_saw)"
  written="$(passkey_entries "$SIGN_IN_REFUSED_ACTION")"
  [ "$seen" -gt 0 ] && [ "$written" = "$seen" ] && return 0
  echo "    the browser saw $seen refusals, and the audit trail holds $written"
  return 1
}

case_journey_passkeys() {
  local adding="adding it" using="signing in" verifying="user verification" elsewhere="elsewhere" removing="once removed" fact
  local administrator="\"$DOCKBACK_ADMIN_USER\""
  step "A browser with an authenticator of its own adds a passkey at $PASSKEY_ADDRESS, and uses it"
  begin_journey "$PASSKEYS_JOURNEY" "JOURNEY_BASE=$PASSKEY_ADDRESS" "JOURNEY_BARE_ADDRESS=$BASE"
  end_journey
  for fact in "${PASSKEY_FACTS[@]}"; do shown_says "$fact"; done

  cell "$adding" "the page asks for the password again, and then adds the passkey" \
    shown_holds 'f["added"]["password_asked_again"] and f["added"]["page_said"].startswith("Added ") and len(f["added"]["server_lists"]) == 1' added
  cell "$adding" "the authenticator the browser was given holds it" \
    shown_holds 'f["authenticator_holds_after_adding"] == 1' authenticator_holds_after_adding
  cell "$using" "the sign-in page offers the passkey at the address it is bound to" shown_holds 'f["signed_in"]["offered"]' signed_in
  cell "$using" "and it signs the administrator in, with no name and no password typed" \
    shown_holds 'f["signed_in"]["signed_in_as"] == '"$administrator" signed_in
  cell "$verifying" "an authenticator that did not verify its user signs nobody in" \
    shown_holds 'f["user_not_verified"]["signed_in_as"] == "" and 200 not in f["user_not_verified"]["server_answered"]' user_not_verified
  cell "$verifying" "and the server refuses an answer that says the user was not verified" \
    shown_holds 'f["user_not_verified_and_not_asked_for"]["server_answered"] == ['"$PASSKEY_REFUSED"'] and f["user_not_verified_and_not_asked_for"]["signed_in_as"] == ""' \
    user_not_verified_and_not_asked_for
  cell "$verifying" "with its user verified again, the passkey signs in again" \
    shown_holds 'f["signed_in_again"]["signed_in_as"] == '"$administrator" signed_in_again
  cell "$elsewhere" "at another port of the same name, the page does not offer the passkey" \
    shown_holds 'not f["at_another_port"]["offered"]' at_another_port
  cell "$elsewhere" "and the server refuses an answer the browser signed for that port" \
    shown_holds 'f["at_another_port"]["server_answered"] == '"$PASSKEY_REFUSED"' and f["at_another_port"]["origin_signed"] == f["at_another_port"]["page_address"] and f["at_another_port"]["signed_in_as"] == ""' \
    at_another_port
  cell "$elsewhere" "at the server's bare address the page does not offer it, and the browser will not use it" \
    shown_holds 'not f["at_the_bare_address"]["offered"] and f["at_the_bare_address"]["browser_said"] != "" and f["at_the_bare_address"]["signed_in_as"] == ""' \
    at_the_bare_address
  cell "$removing" "the page asks for the password again, and then removes it" \
    shown_holds 'f["signed_in_before_removing"]["signed_in_as"] == '"$administrator"' and f["removed"]["password_asked_again"] and f["removed"]["server_lists"] == []' signed_in_before_removing removed
  cell "$removing" "and it signs nobody in, although the authenticator still holds it" \
    shown_holds 'f["authenticator_holds_at_the_end"] == 1 and f["after_removing"]["signed_in_as"] == "" and f["after_removing"]["server_answered"] != 200' \
    after_removing authenticator_holds_at_the_end
  cell "the audit trail" "records each of the three sign-ins as made with a passkey" [ "$(passkey_entries "$SIGNED_IN_ACTION")" = "$PASSKEY_SIGN_INS" ]
  cell "the audit trail" "and each answer the server refused as a failed sign-in" every_refusal_is_written_down

  cells_verdict "a passkey signed in where it was made, with its user verified, and nowhere else."
}

step "Record the image set, so the teardown can prove nothing was left behind"
snapshot_images

case "$E2E_CASE" in
  sentinel) case_sentinel ;;
  pg-hash)  case_pg_hash ;;
  postgres18-layout) case_postgres18_layout ;;
  deleted-binds) case_deleted_binds ;;
  moved-bind) case_moved_bind ;;
  stack-folder) case_stack_folder ;;
  files-only) case_files_only ;;
  stack-selection) case_stack_selection ;;
  clone-ownership) case_clone_ownership ;;
  clone-sandbox) case_clone_sandbox ;;
  revert-rollback) case_revert_rollback ;;
  shutdown-holds) case_shutdown_holds ;;
  hook-cleanup) case_hook_cleanup ;;
  hold-required) case_hold_required ;;
  incremental-fidelity) case_incremental_fidelity ;;
  offsite-envelope) case_offsite_envelope ;;
  delete-incomplete) case_delete_incomplete ;;
  password-gates) case_password_gates ;;
  offsite-window) case_offsite_window ;;
  restore-outcome) case_restore_outcome ;;
  clone-redaction) case_clone_redaction ;;
  stack-parity) case_stack_parity ;;
  shared-writers) case_shared_writers ;;
  restore-crash) case_restore_crash ;;
  drill-killed) case_drill_killed ;;
  rollback-interrupted) case_rollback_interrupted ;;
  create-refused) case_create_refused ;;
  special-entries) case_special_entries ;;
  disk-full) case_disk_full ;;
  cancellation) case_cancellation ;;
  two-hosts) case_two_hosts ;;
  mutual-tls-host) case_mutual_tls_host ;;
  object-lock) case_object_lock ;;
  "$RELEASE_FIXTURE_PREFIX"*) case_release_fixtures "${E2E_CASE#"$RELEASE_FIXTURE_PREFIX"}" ;;
  adopted-versions) case_adopted_versions ;;
  restore-targets) case_restore_targets ;;
  journey-backup) case_journey_backup ;;
  journey-restore) case_journey_restore ;;
  journey-schedules) case_journey_schedules ;;
  journey-node) case_journey_node ;;
  shipped-limits) case_shipped_limits ;;
  shipped-topology) case_shipped_topology ;;
  proxy-trust) case_proxy_trust ;;
  helper-authority) case_helper_authority ;;
  archive-names) case_archive_names ;;
  journey-passkeys) case_journey_passkeys ;;
  *) fail "unknown E2E_CASE '$E2E_CASE' (known: postgres18-layout, password-gates, delete-incomplete, offsite-envelope, offsite-window, restore-outcome, clone-redaction, stack-parity, sentinel, pg-hash, deleted-binds, moved-bind, stack-folder, files-only, stack-selection, clone-ownership, clone-sandbox, revert-rollback, shutdown-holds, hook-cleanup, hold-required, incremental-fidelity, shared-writers, restore-crash, drill-killed, rollback-interrupted, create-refused, special-entries, disk-full, cancellation, two-hosts, mutual-tls-host, object-lock, fixtures-<release>, adopted-versions, restore-targets, journey-backup, journey-restore, journey-schedules, journey-node, shipped-limits, shipped-topology, proxy-trust, helper-authority, archive-names, journey-passkeys)" ;;
esac
