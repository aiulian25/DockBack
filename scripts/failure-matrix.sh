#!/usr/bin/env bash
# The independent failure matrix: the failure cases of scripts/e2e.sh, run on Docker
# daemons that exist only for the run.
#
# scripts/e2e.sh drives whatever daemon `docker` reaches, which on a working host is
# the one that runs your containers. This script starts daemons of its own — one
# privileged docker-in-docker container per simulated host — copies the source into
# the first, and runs each case there. DockBack, its fixtures and the fixture bucket
# exist only inside those daemons.
#
# On the daemon it is started from, a run creates one network, and one data volume
# and one container per simulated host, and pulls the docker-in-docker image when it
# is not there. Each is written to the run's ledger before it is made, the first
# three are labelled with the run, and each is removed by its exact name when the
# run ends — also when a case fails or the run is interrupted — and then checked to
# be gone. An image that was already there is not in the ledger and is left alone.
# The run publishes no port. The second host is reached on the run's own network
# only: by its daemon's TLS port, with the client certificate that daemon made, and
# by an SSH server that lets in one key made for the run and no password. Both
# credentials stay inside the run's containers. Its logs are written to the run
# directory on this machine, which is kept.
#
# A second set of rows, the data-proof matrix, runs the same way: what a destination
# holds once the catalog that made its copies is gone, with fixtures made by earlier
# releases, and what each kind of restore does with files it did not expect. A row
# that takes its fixtures from a release has that release's source copied in too, as
# git has it under the release's tag, and builds it inside the run's daemon.
#
# A third set of rows, the operations matrix, runs the same way: the tabs of one
# signed-in browser walk a journey against the stack, and the row compares what the
# tabs showed with what the server recorded. The browser is a container inside the
# run's daemon too, from an image that daemon pulls.
#
# A fourth set of rows, the security matrix, runs the same way, and on the compose
# file and the seccomp profile the repository ships in place of the drill's own
# stack: the limits DockBack runs under, who reaches it and its socket proxy, what a
# reverse proxy's headers are believed for, what its helper containers are given,
# what an archive or a delete list that names something outside can do, and a
# passkey made and used in a browser.
#
#   ./scripts/failure-matrix.sh
#   ./scripts/failure-matrix.sh data-proof
#   ./scripts/failure-matrix.sh operations
#   ./scripts/failure-matrix.sh security
#   FAILURE_MATRIX_CASES="disk-full cancellation" ./scripts/failure-matrix.sh
#   FAILURE_MATRIX_CASES="restore-targets" ./scripts/failure-matrix.sh data-proof
#   FAILURE_MATRIX_RUN_DIRECTORY=/var/tmp/matrix ./scripts/failure-matrix.sh
#   FAILURE_MATRIX_KEEP=1 ./scripts/failure-matrix.sh    # leave the daemons up, to run a case again
#   FAILURE_MATRIX_DAEMON_DNS="<server> [<server>…]" ./scripts/failure-matrix.sh
#       on a network that blocks public DNS: the run's daemons are on a network of
#       their own, so the containers they run cannot reach its resolver and fall
#       back to 8.8.8.8. Name a server that answers here; nothing is written down.
#   ./scripts/failure-matrix.sh remove <run directory>   # remove what a kept or killed run left
#
# Needs a Docker daemon that may start privileged containers, and network access for
# the image pulls and the build.
set -euo pipefail

REPOSITORY="$(cd "$(dirname "$0")/.." && pwd)"

# case of scripts/e2e.sh | the row of the matrix it is
MATRIX_ROWS=(
  "shared-writers|shared writers"
  "hold-required|refused stops"
  "shutdown-holds|crash during a hold"
  "hook-cleanup|crash inside a hook window"
  "restore-outcome|crash during a restore: what the record says"
  "restore-crash|crash during a restore: what is left, and the way back"
  "drill-killed|crash during a restore drill"
  "two-hosts|recovery from two independent hosts"
  "mutual-tls-host|a second host reached over mutual TLS"
  "create-refused|failed create and failed connect"
  "rollback-interrupted|interrupted rollback"
  "special-entries|archive links and special entries"
  "disk-full|disk full"
  "cancellation|cancellation"
  "object-lock|Object Lock and versions, on a fixture bucket"
)

# The rows of the data-proof matrix. A row called fixtures-<release> takes its
# fixtures from that release: a tag of this repository, or the build under test.
RELEASE_FIXTURE_PREFIX="fixtures-"
BUILD_UNDER_TEST="current"
DATA_PROOF_ROWS=(
  "${RELEASE_FIXTURE_PREFIX}v2.27.0|fixtures of v2.27.0, the oldest release with source here"
  "${RELEASE_FIXTURE_PREFIX}v2.32.0|fixtures of v2.32.0, the release the audit began from"
  "${RELEASE_FIXTURE_PREFIX}${BUILD_UNDER_TEST}|fixtures of the build under test"
  "adopted-versions|a versioned bucket after the catalog is gone"
  "restore-targets|expected and unexpected files, in each kind of restore"
  "files-only|a stack's files only: what is missing comes back, what is there is kept"
)
DATA_PROOF_ARGUMENT="data-proof"

# The rows of the operations matrix: the browser journeys of scripts/journeys.
OPERATIONS_ROWS=(
  "journey-backup|two tabs and one container's backups"
  "journey-restore|a tab cut off from the server during a restore"
  "journey-schedules|two tabs on one schedule, in a zone that is not the server's"
  "journey-node|a node that stops answering, and answers again"
)
OPERATIONS_ARGUMENT="operations"

# The rows of the security matrix. Each runs DockBack from the compose file the
# repository ships, under its seccomp profile.
SECURITY_ROWS=(
  "shipped-limits|the limits the shipped deployment runs under, and a backup and a restore under them"
  "shipped-topology|who reaches DockBack and its socket proxy, and what the proxy refuses"
  "proxy-trust|forwarded headers, with and without a reverse proxy DockBack was told about"
  "helper-authority|what each helper container is given"
  "archive-names|a delete list changed at a destination to name what is outside, read by the offline tool and by DockBack"
  "journey-passkeys|a passkey made and used in a browser"
)
SECURITY_ARGUMENT="security"
FAILURE_MATRIX_TITLE="FAILURE MATRIX"
DATA_PROOF_MATRIX_TITLE="DATA-PROOF MATRIX"
OPERATIONS_MATRIX_TITLE="OPERATIONS MATRIX"
SECURITY_MATRIX_TITLE="SECURITY MATRIX"

# The cases that need a second daemon, which is started only when one is selected.
SECOND_HOST_CASES=(two-hosts mutual-tls-host)

ISOLATED_DAEMON_IMAGE="${FAILURE_MATRIX_DAEMON_IMAGE:-docker:29.10.1-dind@sha256:788c403e819858c41171119a6fa32ac79431d3ea5b50596a9712a5a7db5a1679}"
SUBNET="${FAILURE_MATRIX_SUBNET:-10.213.220.0/24}"
FIRST_HOST_ADDRESS="${FAILURE_MATRIX_FIRST_ADDRESS:-10.213.220.11}"
SECOND_HOST_ADDRESS="${FAILURE_MATRIX_SECOND_ADDRESS:-10.213.220.12}"
FIRST_HOST_PROCESSORS="${FAILURE_MATRIX_FIRST_PROCESSORS:-4}"
FIRST_HOST_MEMORY="${FAILURE_MATRIX_FIRST_MEMORY:-8g}"
SECOND_HOST_PROCESSORS="${FAILURE_MATRIX_SECOND_PROCESSORS:-2}"
SECOND_HOST_MEMORY="${FAILURE_MATRIX_SECOND_MEMORY:-2g}"
# Resolvers the run's daemons give their containers, each passed as `--dns`.
DAEMON_DNS_SERVERS="${FAILURE_MATRIX_DAEMON_DNS:-}"
CASE_TIME_LIMIT_SECONDS="${FAILURE_MATRIX_CASE_SECONDS:-1800}"
# A data-proof row may build a release as well as the working tree before it starts.
DATA_PROOF_CASE_TIME_LIMIT_SECONDS="${FAILURE_MATRIX_CASE_SECONDS:-3600}"
DAEMON_START_ATTEMPTS=90

NAME_PREFIX="dbfm"
LABEL_KEY="dockback.failure-matrix.run"
DAEMON_TLS_PORT=2376
DAEMON_CLIENT_CERTIFICATES="/certs/client"
DAEMON_DATA_INSIDE="/var/lib/docker"
SECURE_SHELL_PORT=22
SECURE_SHELL_USER="root"
SECURE_SHELL_KEY_NAME="ssh-key"
SECURE_SHELL_LOG_INSIDE="/var/log/failure-matrix-sshd.log"
SECURE_SHELL_PROCESS_FILE="/run/sshd.pid"
# One key and no password, and forwarding to a local socket, which is how DockBack
# reaches a daemon over SSH and which the image's own configuration turns off.
SECURE_SHELL_OPTIONS=(-o PasswordAuthentication=no -o KbdInteractiveAuthentication=no
  -o AllowTcpForwarding=local -o AllowStreamLocalForwarding=local -o LogLevel=VERBOSE)

# What the cases' driver needs inside the first host, which is an Alpine image.
DRIVER_PACKAGES=(bash curl python3 openssl coreutils grep sed tar findutils netcat-openbsd openssh-keygen zstd strace)
DRIVER_COMMANDS=(bash curl python3 openssl ssh-keygen zstd strace)

SOURCE_INSIDE="/src"
RELEASES_INSIDE="/src-releases"
LOGS_INSIDE="/matrix-logs"
SECOND_HOST_CREDENTIALS_INSIDE="/matrix-second-host"
# The image build's own context, the two files that drive the cases, the journeys
# the browser walks, and the deployment the repository ships: its compose file and
# the seccomp profile that file names.
SOURCE_PATHS=(Dockerfile .dockerignore go.mod go.sum main.go embed_recover.go internal frontend
  scripts/dockback-recover.py scripts/e2e.sh scripts/e2e.compose.yml scripts/journeys
  docker-compose.yml deploy/seccomp.json)
SOURCE_EXCLUDES=(--exclude=frontend/node_modules --exclude=internal/web/dist
  --exclude='.env*' --exclude='*.db' --exclude='*.sqlite*')

KIND_IMAGE="image"
KIND_CONTAINER="container"
KIND_VOLUME="volume"
KIND_NETWORK="network"

OUTCOME_PASSED="passed"
OUTCOME_FAILED="FAILED"
OUTCOME_LEFT_RESOURCES="FAILED (left resources behind)"

say()  { printf '\n\033[1;36m== %s ==\033[0m\n' "$*"; }
fail() { printf '\n\033[1;31m%s: %s\033[0m\n' "$MATRIX_TITLE" "$*" >&2; exit 1; }

# ── the ledger ───────────────────────────────────────────────────────────────

record() { printf '%s\t%s\n' "$1" "$2" >> "$LEDGER"; }

was_recorded() { grep -qxF "$(printf '%s\t%s' "$1" "$2")" "$LEDGER" 2>/dev/null; }

recorded() { awk -F'\t' -v kind="$1" '$1 == kind { print $2 }' "$LEDGER"; }

exists() {
  local kind="$1" name="$2"
  case "$kind" in
    "$KIND_IMAGE") docker image inspect "$name" >/dev/null 2>&1 ;;
    "$KIND_CONTAINER") docker container inspect "$name" >/dev/null 2>&1 ;;
    "$KIND_VOLUME") docker volume inspect "$name" >/dev/null 2>&1 ;;
    "$KIND_NETWORK") docker network inspect "$name" >/dev/null 2>&1 ;;
    *) fail "the ledger holds a kind this script does not know: $kind" ;;
  esac
}

# claim <kind> <name> — true when the resource is still to be made. One that exists
# is used again only if this run's ledger made it; any other is not ours to touch.
claim() {
  local kind="$1" name="$2"
  if ! exists "$kind" "$name"; then
    record "$kind" "$name"
    return 0
  fi
  was_recorded "$kind" "$name" || fail "a $kind called $name already exists and this run did not make it"
  return 1
}

# outer_inventory — every container, volume and network of the daemon the run was
# started from, by name.
outer_inventory() {
  {
    docker ps -a --format "$KIND_CONTAINER {{.Names}}"
    docker volume ls --format "$KIND_VOLUME {{.Name}}"
    docker network ls --format "$KIND_NETWORK {{.Name}}"
  } | sort
}

# ── the isolated daemons ─────────────────────────────────────────────────────

ensure_daemon_image() {
  exists "$KIND_IMAGE" "$ISOLATED_DAEMON_IMAGE" && return 0
  record "$KIND_IMAGE" "$ISOLATED_DAEMON_IMAGE"
  docker pull --quiet "$ISOLATED_DAEMON_IMAGE" >/dev/null
}

ensure_network() {
  claim "$KIND_NETWORK" "$NETWORK" || return 0
  docker network create --label "$RUN_LABEL" --subnet "$SUBNET" "$NETWORK" >/dev/null
}

# start_isolated_host <name> <address> <processors> <memory>
start_isolated_host() {
  local host="$1" address="$2" processors="$3" memory="$4"
  local data_volume="$host-data" server
  local daemon_dns_arguments=()
  for server in $DAEMON_DNS_SERVERS; do
    daemon_dns_arguments+=(--dns "$server")
  done
  if claim "$KIND_VOLUME" "$data_volume"; then
    docker volume create --label "$RUN_LABEL" "$data_volume" >/dev/null
  fi
  if claim "$KIND_CONTAINER" "$host"; then
    docker run --detach --privileged \
      --name "$host" --hostname "$host" --label "$RUN_LABEL" \
      --network "$NETWORK" --ip "$address" \
      --cpus "$processors" --memory "$memory" \
      --volume "$data_volume:$DAEMON_DATA_INSIDE" \
      "$ISOLATED_DAEMON_IMAGE" "${daemon_dns_arguments[@]}" >/dev/null
  fi
  wait_for_daemon "$host"
}

wait_for_daemon() {
  local host="$1" attempt
  for attempt in $(seq 1 "$DAEMON_START_ATTEMPTS"); do
    docker exec "$host" docker info >/dev/null 2>&1 && return 0
    sleep 1
  done
  fail "the daemon in $host never answered"
}

install_driver_tools() {
  local command_name missing=""
  for command_name in "${DRIVER_COMMANDS[@]}"; do
    docker exec "$FIRST_HOST" sh -c "command -v $command_name" >/dev/null 2>&1 || missing="yes"
  done
  [ -n "$missing" ] || return 0
  docker exec "$FIRST_HOST" apk add --no-cache "${DRIVER_PACKAGES[@]}" >/dev/null
}

# export_source — the working tree's build context and the two files that drive the
# cases, copied in. Nothing of the checkout is mounted into the privileged container.
export_source() {
  docker exec "$FIRST_HOST" sh -c "rm -rf '$SOURCE_INSIDE' && mkdir -p '$SOURCE_INSIDE' '$LOGS_INSIDE'"
  tar -C "$REPOSITORY" "${SOURCE_EXCLUDES[@]}" -c -f - "${SOURCE_PATHS[@]}" \
    | docker exec -i "$FIRST_HOST" tar -x -f - -C "$SOURCE_INSIDE"
}

# selected_releases — the tags the selected rows take their fixtures from.
selected_releases() {
  selected_rows | sed -n "s/^$RELEASE_FIXTURE_PREFIX\([^|]*\)|.*/\1/p" | grep -vx "$BUILD_UNDER_TEST" || true
}

# missing_release_tags — the releases asked for that this checkout has no tag of.
missing_release_tags() {
  local release
  for release in $(selected_releases); do
    git -C "$REPOSITORY" rev-parse --verify --quiet "refs/tags/$release^{commit}" >/dev/null 2>&1 || printf '%s ' "$release"
  done
}

# export_release_sources — each release's source as its tag has it, copied in beside
# the working tree's. It comes from git, so nothing uncommitted can be in it.
export_release_sources() {
  local release
  for release in $(selected_releases); do
    docker exec "$FIRST_HOST" sh -c "rm -rf '$RELEASES_INSIDE/$release' && mkdir -p '$RELEASES_INSIDE/$release'"
    git -C "$REPOSITORY" archive --format=tar "refs/tags/$release" \
      | docker exec -i "$FIRST_HOST" tar -x -f - -C "$RELEASES_INSIDE/$release"
  done
}

# share_second_host — the second daemon's client certificate, handed to the first
# host through a pipe. It is the throwaway daemon's own and is never written here.
share_second_host() {
  docker exec "$FIRST_HOST" sh -c "rm -rf '$SECOND_HOST_CREDENTIALS_INSIDE' && mkdir -p '$SECOND_HOST_CREDENTIALS_INSIDE'"
  docker exec "$SECOND_HOST" tar -c -f - -C "$DAEMON_CLIENT_CERTIFICATES" ca.pem cert.pem key.pem \
    | docker exec -i "$FIRST_HOST" tar -x -f - -C "$SECOND_HOST_CREDENTIALS_INSIDE"
}

# serve_second_host_over_ssh — an SSH server in the second host that lets in one key
# and no password. The key is made for the run inside the first host and stays there.
serve_second_host_over_ssh() {
  local key="$SECOND_HOST_CREDENTIALS_INSIDE/$SECURE_SHELL_KEY_NAME"
  docker exec "$FIRST_HOST" sh -c "test -f '$key' || ssh-keygen -q -t ed25519 -N '' -C '$RUN_LABEL' -f '$key'"
  docker exec "$SECOND_HOST" sh -c 'command -v sshd >/dev/null 2>&1 || apk add --no-cache openssh-server >/dev/null'
  docker exec "$SECOND_HOST" sh -c 'ssh-keygen -A >/dev/null && mkdir -p ~/.ssh && chmod 700 ~/.ssh'
  docker exec "$FIRST_HOST" cat "$key.pub" \
    | docker exec -i "$SECOND_HOST" sh -c 'cat > ~/.ssh/authorized_keys && chmod 600 ~/.ssh/authorized_keys'
  docker exec "$SECOND_HOST" sh -c \
    "kill -0 \$(cat $SECURE_SHELL_PROCESS_FILE 2>/dev/null) 2>/dev/null || \$(command -v sshd) -p $SECURE_SHELL_PORT -E $SECURE_SHELL_LOG_INSIDE ${SECURE_SHELL_OPTIONS[*]}"
}

# nested_resources <host> — what a daemon of the run holds. A case that cleaned up
# after itself leaves this empty.
nested_resources() {
  docker exec "$1" sh -c "
    docker ps -a --format '$KIND_CONTAINER {{.Names}}'
    docker volume ls --format '$KIND_VOLUME {{.Name}}'
    docker network ls --filter type=custom --format '$KIND_NETWORK {{.Name}}'"
}

# sweep_nested <host> — everything in an isolated daemon is the run's, so what a
# case left there is removed before the next case can trip over it.
sweep_nested() {
  docker exec "$1" sh -c '
    docker ps -aq | xargs -r docker rm --force --volumes
    docker volume ls -q | xargs -r docker volume rm --force
    docker network ls -q --filter type=custom | xargs -r docker network rm' >/dev/null 2>&1 || true
}

# ── the cases ────────────────────────────────────────────────────────────────

selected_rows() {
  local row case_name
  for row in "${MATRIX_ROWS[@]}"; do
    case_name="${row%%|*}"
    if [ -z "$SELECTED_CASES" ] || [[ " $SELECTED_CASES " == *" $case_name "* ]]; then
      printf '%s\n' "$row"
    fi
  done
}

# unknown_cases — the names asked for that no row of the matrix has.
unknown_cases() {
  local wanted row known
  for wanted in $SELECTED_CASES; do
    known=""
    for row in "${MATRIX_ROWS[@]}"; do
      [ "${row%%|*}" != "$wanted" ] || known="yes"
    done
    [ -n "$known" ] || printf '%s ' "$wanted"
  done
}

needs_second_host() {
  local case_name
  for case_name in "${SECOND_HOST_CASES[@]}"; do
    selected_rows | grep -q "^$case_name|" && return 0
  done
  return 1
}

# leftover_containers_of <host> — what each container a case left is, so that it can
# be traced to what made it.
LEFTOVER_CONTAINER_FORMAT='{{.Name}} image={{.Config.Image}} state={{.State.Status}} created={{.Created}} entrypoint={{json .Config.Entrypoint}} command={{json .Config.Cmd}} mounts={{range .Mounts}}{{.Name}}:{{.Destination}} {{end}}labels={{json .Config.Labels}}'
leftover_containers_of() {
  docker exec "$1" sh -c "docker ps -aq | xargs -r docker inspect --format '$LEFTOVER_CONTAINER_FORMAT'" 2>/dev/null || true
}

# leftovers_of_case — what the run's daemons still hold once a case has ended.
leftovers_of_case() {
  local host
  for host in "${RUNNING_HOSTS[@]}"; do
    nested_resources "$host" | sed "s|^|$host: |"
  done
}

# run_case <case> <row>
run_case() {
  local case_name="$1" row="$2" outcome="$OUTCOME_PASSED" started leftovers host
  local case_directory="$RUN_DIRECTORY/cases/$case_name"
  mkdir -p "$case_directory"
  # A run directory can be used again; what an earlier run of the case left is not this run's.
  rm -f "$case_directory/left-behind.txt" "$case_directory/left-behind-containers.txt"
  say "$row ($case_name)"
  started="$(date +%s)"
  docker exec "${CASE_ENVIRONMENT[@]}" \
    --env "E2E_CASE=$case_name" --env "E2E_LOG_DIR=$LOGS_INSIDE/$case_name" "$FIRST_HOST" \
    timeout --signal=TERM "$CASE_TIME_LIMIT_SECONDS" bash "$SOURCE_INSIDE/scripts/e2e.sh" \
    < /dev/null > "$case_directory/driver.log" 2>&1 || outcome="$OUTCOME_FAILED"
  docker cp "$FIRST_HOST:$LOGS_INSIDE/$case_name/." "$case_directory/" >/dev/null 2>&1 || true

  leftovers="$(leftovers_of_case)"
  if [ -n "$leftovers" ]; then
    printf '%s\n' "$leftovers" > "$case_directory/left-behind.txt"
    [ "$outcome" != "$OUTCOME_PASSED" ] || outcome="$OUTCOME_LEFT_RESOURCES"
    for host in "${RUNNING_HOSTS[@]}"; do leftover_containers_of "$host"; done > "$case_directory/left-behind-containers.txt"
    for host in "${RUNNING_HOSTS[@]}"; do sweep_nested "$host"; done
  fi

  printf '%s\t%s\t%s\t%s\n' "$case_name" "$row" "$outcome" "$(( $(date +%s) - started ))" >> "$SUMMARY"
  printf '  %s in %ss — %s\n' "$outcome" "$(( $(date +%s) - started ))" "$case_directory/driver.log"
  [ "$outcome" = "$OUTCOME_PASSED" ] || tail -n 12 "$case_directory/driver.log" | sed 's/^/    | /'
}

# ── the end of a run ─────────────────────────────────────────────────────────

save_daemon_logs() {
  local host
  for host in $(recorded "$KIND_CONTAINER"); do
    exists "$KIND_CONTAINER" "$host" || continue
    docker logs "$host" > "$RUN_DIRECTORY/$host.daemon.log" 2>&1 || true
  done
  exists "$KIND_CONTAINER" "$SECOND_HOST" || return 0
  docker exec "$SECOND_HOST" cat "$SECURE_SHELL_LOG_INSIDE" > "$RUN_DIRECTORY/$SECOND_HOST.sshd.log" 2>/dev/null || true
}

# remove_run — exactly what the ledger names, and nothing found by a search.
remove_run() {
  local name
  for name in $(recorded "$KIND_CONTAINER"); do
    docker rm --force --volumes "$name" >/dev/null 2>&1 || true
  done
  for name in $(recorded "$KIND_VOLUME"); do
    docker volume rm "$name" >/dev/null 2>&1 || true
  done
  for name in $(recorded "$KIND_NETWORK"); do
    docker network rm "$name" >/dev/null 2>&1 || true
  done
  for name in $(recorded "$KIND_IMAGE"); do
    docker image rm "$name" >/dev/null 2>&1 || true
  done
}

# verify_removal — nothing the ledger names is left, nothing carries the run's
# label, and what else changed on the daemon meanwhile is listed, not judged.
verify_removal() {
  local kind name labelled appeared vanished verdict=0
  while IFS=$'\t' read -r kind name; do
    exists "$kind" "$name" || continue
    echo "  STILL THERE: $kind $name"
    verdict=1
  done < "$LEDGER"

  labelled="$(
    docker ps -aq --filter "label=$RUN_LABEL"
    docker volume ls -q --filter "label=$RUN_LABEL"
    docker network ls -q --filter "label=$RUN_LABEL"
  )"
  if [ -n "$labelled" ]; then
    printf '  STILL LABELLED %s:\n%s\n' "$RUN_LABEL" "$labelled"
    verdict=1
  fi

  outer_inventory > "$RUN_DIRECTORY/outer-after.txt"
  appeared="$(comm -13 "$RUN_DIRECTORY/outer-before.txt" "$RUN_DIRECTORY/outer-after.txt")"
  if printf '%s\n' "$appeared" | grep -q " $NAME_PREFIX-$RUN_ID-"; then
    printf '  STILL NAMED AFTER THE RUN:\n%s\n' "$appeared"
    verdict=1
  fi
  [ -z "$appeared" ] || printf '  appeared on the daemon during the run, and not made by it:\n%s\n' "$appeared"
  vanished="$(comm -23 "$RUN_DIRECTORY/outer-before.txt" "$RUN_DIRECTORY/outer-after.txt")"
  [ -z "$vanished" ] || printf '  gone from the daemon during the run, and not removed by it:\n%s\n' "$vanished"

  [ "$verdict" -ne 0 ] || echo "  all $(wc -l < "$LEDGER") recorded resources are gone, and nothing carries the label $RUN_LABEL"
  return "$verdict"
}

end_of_run() {
  local status=$?
  trap - EXIT
  if [ "$KEEP" = "1" ]; then
    printf '\nThe daemons are still up. Remove them with:\n  %s remove %s\n' "$0" "$RUN_DIRECTORY"
    exit "$status"
  fi
  say "Remove what the run made, and check it is gone"
  save_daemon_logs
  remove_run
  verify_removal > "$RUN_DIRECTORY/removal.log" 2>&1 || status=1
  cat "$RUN_DIRECTORY/removal.log"
  printf '\nLogs: %s\n' "$RUN_DIRECTORY"
  exit "$status"
}

report() {
  local failed
  say "Result"
  column -t -s $'\t' "$SUMMARY" 2>/dev/null || cat "$SUMMARY"
  failed="$(grep -c "$OUTCOME_FAILED" "$SUMMARY" || true)"
  [ "$failed" -eq 0 ] || fail "$failed of $(wc -l < "$SUMMARY") rows did not pass"
  printf '\n\033[1;32m%s PASSED: %s rows.\033[0m\n' "$MATRIX_TITLE" "$(wc -l < "$SUMMARY")"
}

# open_run_directory — a new run, or one whose daemons were kept.
open_run_directory() {
  mkdir -p "$RUN_DIRECTORY/cases"
  LEDGER="$RUN_DIRECTORY/ledger.tsv"
  SUMMARY="$RUN_DIRECTORY/summary.tsv"
  if [ ! -f "$RUN_DIRECTORY/run-id" ]; then
    printf '%s\n' "$(date +%m%d%H%M%S)-$$" > "$RUN_DIRECTORY/run-id"
    : > "$LEDGER"
    outer_inventory > "$RUN_DIRECTORY/outer-before.txt"
  fi
  RUN_ID="$(cat "$RUN_DIRECTORY/run-id")"
  RUN_LABEL="$LABEL_KEY=$RUN_ID"
  NETWORK="$NAME_PREFIX-$RUN_ID-net"
  FIRST_HOST="$NAME_PREFIX-$RUN_ID-first"
  SECOND_HOST="$NAME_PREFIX-$RUN_ID-second"
}

# ── main ─────────────────────────────────────────────────────────────────────

KEEP="${FAILURE_MATRIX_KEEP:-0}"
SELECTED_CASES="${FAILURE_MATRIX_CASES:-}"
MATRIX_TITLE="$FAILURE_MATRIX_TITLE"

if [ "${1:-}" = "$DATA_PROOF_ARGUMENT" ]; then
  MATRIX_ROWS=("${DATA_PROOF_ROWS[@]}")
  MATRIX_TITLE="$DATA_PROOF_MATRIX_TITLE"
  CASE_TIME_LIMIT_SECONDS="$DATA_PROOF_CASE_TIME_LIMIT_SECONDS"
fi

if [ "${1:-}" = "$OPERATIONS_ARGUMENT" ]; then
  MATRIX_ROWS=("${OPERATIONS_ROWS[@]}")
  MATRIX_TITLE="$OPERATIONS_MATRIX_TITLE"
fi

if [ "${1:-}" = "$SECURITY_ARGUMENT" ]; then
  MATRIX_ROWS=("${SECURITY_ROWS[@]}")
  MATRIX_TITLE="$SECURITY_MATRIX_TITLE"
fi

if [ "${1:-}" = "remove" ]; then
  [ -f "${2:-}/ledger.tsv" ] || fail "usage: $0 remove <run directory> — no ledger in '${2:-}'"
  RUN_DIRECTORY="$2"
  KEEP=0
  open_run_directory
  trap end_of_run EXIT
  exit 0
fi

RUN_DIRECTORY="${FAILURE_MATRIX_RUN_DIRECTORY:-$(mktemp -d "${TMPDIR:-/tmp}/dockback-failure-matrix.XXXXXX")}"
open_run_directory
[ -z "$(unknown_cases)" ] || fail "no row of the matrix is called: $(unknown_cases)"
[ -z "$(missing_release_tags)" ] || fail "this checkout has no tag for: $(missing_release_tags)— fetch the tags, or leave those rows out"
: > "$SUMMARY"
trap end_of_run EXIT
trap 'exit 130' INT TERM

say "Start the run's own daemons ($RUN_ID)"
ensure_daemon_image
ensure_network
start_isolated_host "$FIRST_HOST" "$FIRST_HOST_ADDRESS" "$FIRST_HOST_PROCESSORS" "$FIRST_HOST_MEMORY"
RUNNING_HOSTS=("$FIRST_HOST")
CASE_ENVIRONMENT=(--env "E2E_MATRIX_RUN=$RUN_ID" --env "E2E_RELEASE_SOURCES=$RELEASES_INSIDE")
install_driver_tools
export_source
export_release_sources

if needs_second_host; then
  start_isolated_host "$SECOND_HOST" "$SECOND_HOST_ADDRESS" "$SECOND_HOST_PROCESSORS" "$SECOND_HOST_MEMORY"
  RUNNING_HOSTS+=("$SECOND_HOST")
  share_second_host
  serve_second_host_over_ssh
  CASE_ENVIRONMENT+=(
    --env "E2E_SECOND_HOST=tcp://$SECOND_HOST_ADDRESS:$DAEMON_TLS_PORT"
    --env "E2E_SECOND_HOST_CERTIFICATES=$SECOND_HOST_CREDENTIALS_INSIDE"
    --env "E2E_SECOND_HOST_SSH=ssh://$SECURE_SHELL_USER@$SECOND_HOST_ADDRESS:$SECURE_SHELL_PORT"
    --env "E2E_SECOND_HOST_SSH_KEY=$SECOND_HOST_CREDENTIALS_INSIDE/$SECURE_SHELL_KEY_NAME"
  )
fi
printf '  ledger: %s\n' "$LEDGER"

while IFS='|' read -r case_name row; do
  run_case "$case_name" "$row"
done < <(selected_rows)

report
