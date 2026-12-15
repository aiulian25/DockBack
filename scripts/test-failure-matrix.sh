#!/usr/bin/env sh
# Contract test for scripts/failure-matrix.sh: what it may create on the daemon it
# is started from, and that it removes exactly that. It uses a stand-in for
# `docker`, so it starts nothing and needs no daemon.
#
# The stand-in is a daemon reduced to four folders of names: images, networks,
# volumes and containers. It keeps the label a resource was created with, answers
# the listings and filters the script uses, writes every call down, and notes any
# resource it was asked to make before the run's record named it. A case
# "runs" by exiting with the status the test sets. It is a model of the commands
# this script sends and not Docker; the matrix itself is what runs against Docker.
set -eu

here=$(cd "$(dirname "$0")" && pwd)

PASSING_CASE="hold-required"
TWO_HOST_CASE="two-hosts"
MUTUAL_TLS_CASE="mutual-tls-host"
DATA_PROOF="data-proof"
DATA_PROOF_CASE="restore-targets"
OPERATIONS="operations"
OPERATIONS_CASE="journey-node"
JOURNEYS_FOLDER="scripts/journeys"
SECURITY="security"
SECURITY_CASE="shipped-limits"
SHIPPED_COMPOSE_FILE="docker-compose.yml"
SHIPPED_PROFILE_FOLDER="deploy"
SHIPPED_PROFILE="$SHIPPED_PROFILE_FOLDER/seccomp.json"
TAGGED_RELEASE="v2.27.0"
UNTAGGED_RELEASE="v2.32.0"
RELEASE_CASE_PREFIX="fixtures-"
BUILD_UNDER_TEST="current"
RELEASES_INSIDE="/src-releases"
LABEL_KEY="dockback.failure-matrix.run"
FIXED_RUN="0101000000-1"
SOMEONE_ELSES="someone-elses-container"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/bin" "$work/repository/scripts" "$work/repository/$SHIPPED_PROFILE_FOLDER"
cp "$here/failure-matrix.sh" "$work/repository/scripts/failure-matrix.sh"
# The script copies these in; here they only have to exist.
for path in Dockerfile .dockerignore go.mod go.sum main.go embed_recover.go scripts/dockback-recover.py scripts/e2e.sh scripts/e2e.compose.yml \
	"$SHIPPED_COMPOSE_FILE" "$SHIPPED_PROFILE"; do
	: > "$work/repository/$path"
done
mkdir "$work/repository/internal" "$work/repository/frontend" "$work/repository/$JOURNEYS_FOLDER"
# A checkout that has one of the two releases the data-proof rows name, and not the other.
git -C "$work/repository" init --quiet
git -C "$work/repository" -c user.name=contract -c user.email=contract@example.invalid -c commit.gpgsign=false \
	commit --quiet --allow-empty --message "a release"
git -C "$work/repository" -c tag.gpgsign=false tag "$TAGGED_RELEASE"

cat > "$work/bin/docker" <<'STANDIN'
#!/usr/bin/env sh
printf '%s\n' "$*" >> "$FAKE_CALLS"

file_of() { printf '%s/%s/%s' "$FAKE_DAEMON" "$1" "$(printf '%s' "$2" | tr '/:@' '___')"; }
has() { [ -e "$(file_of "$1" "$2")" ]; }
# add <kind> <name> <label> — make it, and note a name the run's record did not hold yet.
add() {
	grep -qxF "$1	$2" "$FAKE_LEDGER" 2>/dev/null || printf '%s %s\n' "$1" "$2" >> "$FAKE_DAEMON/made-before-recorded"
	printf '%s\n%s\n' "$2" "$3" > "$(file_of "$1" "$2")"
}
drop() {
	[ "${FAKE_REFUSES_REMOVAL:-}" != "$1" ] || { echo "Error response from daemon: in use" >&2; exit 1; }
	rm -f "$(file_of "$1" "$2")"
}
# listing <kind> <label or nothing> <prefix> — every name, or those created with the label.
listing() {
	for entry in "$FAKE_DAEMON/$1"/*; do
		[ -e "$entry" ] || continue
		[ -z "$2" ] || [ "$(sed -n 2p "$entry")" = "$2" ] || continue
		printf '%s%s\n' "$3" "$(sed -n 1p "$entry")"
	done
}
# From the arguments: the value after --name and after --label, the label a filter
# names, whether a listing asked for a prefix, and the last word.
name=""; label=""; filter=""; prefix=""; last=""; previous=""
for word in "$@"; do
	case "$previous" in
	--name) name=$word ;;
	--label) label=$word ;;
	--filter) case "$word" in label=*) filter=${word#label=} ;; esac ;;
	--format) prefix=${word%%\{\{*} ;;
	esac
	previous=$word
	last=$word
done

case "$1 ${2:-}" in
"image inspect") has image "$3" ;;
"image rm") drop image "$3" ;;
"pull "*) add image "$last" "" ;;
"network inspect") has network "$3" ;;
"network create") add network "$last" "$label" ;;
"network rm") drop network "$3" ;;
"network ls") listing network "$filter" "$prefix" ;;
"volume inspect") has volume "$3" ;;
"volume create") add volume "$last" "$label" ;;
"volume rm") drop volume "$3" ;;
"volume ls") listing volume "$filter" "$prefix" ;;
"container inspect") has container "$3" ;;
"run "*) add container "$name" "$label" ;;
"rm "*) drop container "$last" ;;
"ps "*) listing container "$filter" "$prefix" ;;
"logs "*) echo "the daemon's log" ;;
"cp "*) exit 1 ;;
"exec "*)
	case "$*" in
	*" -i "*) cat > /dev/null ;;
	*scripts/e2e.sh*) echo "a case ran"; exit "${FAKE_CASE_STATUS:-0}" ;;
	*"docker ps -a --format"*) [ -z "${FAKE_NESTED_LEFTOVERS:-}" ] || printf '%s\n' "$FAKE_NESTED_LEFTOVERS" ;;
	esac
	;;
*) echo "the stand-in was sent a command it does not know: $*" >&2; exit 64 ;;
esac
STANDIN
chmod +x "$work/bin/docker"

failures=0
checks=0
check() {
	checks=$((checks + 1))
	[ "$2" = "$3" ] && return 0
	failures=$((failures + 1))
	printf 'FAIL: %s\n  expected: %s\n  got:      %s\n' "$1" "$3" "$2" >&2
}
passed_or_not() { [ "$1" -eq 0 ] && echo "exit 0" || echo "exit non-zero"; }

# new_daemon — an empty daemon, an empty record of calls and a new run directory.
new_daemon() {
	FAKE_DAEMON=$(mktemp -d "$work/daemon.XXXXXX")
	FAKE_CALLS="$FAKE_DAEMON/calls"
	RUN_DIRECTORY=$(mktemp -d "$work/run.XXXXXX")
	mkdir "$FAKE_DAEMON/image" "$FAKE_DAEMON/network" "$FAKE_DAEMON/volume" "$FAKE_DAEMON/container"
	: > "$FAKE_CALLS"
	FAKE_LEDGER="$RUN_DIRECTORY/ledger.tsv"
	export FAKE_DAEMON FAKE_CALLS FAKE_LEDGER
	unset FAKE_CASE_STATUS FAKE_NESTED_LEFTOVERS FAKE_REFUSES_REMOVAL FAILURE_MATRIX_KEEP
}

# matrix <cases> [arguments] — run the script on the stand-in; set STATUS and OUTPUT.
matrix() {
	cases=$1
	shift
	STATUS=0
	OUTPUT=$(PATH="$work/bin:$PATH" FAILURE_MATRIX_CASES="$cases" FAILURE_MATRIX_RUN_DIRECTORY="$RUN_DIRECTORY" \
		bash "$work/repository/scripts/failure-matrix.sh" "$@" 2>&1) || STATUS=$?
}

held() { find "$FAKE_DAEMON/image" "$FAKE_DAEMON/network" "$FAKE_DAEMON/volume" "$FAKE_DAEMON/container" -type f | wc -l | tr -d ' '; }
ledger_lines() { grep -c "^$1	" "$RUN_DIRECTORY/ledger.tsv" || true; }
ledger_name() { sed -n "s/^$1	//p" "$RUN_DIRECTORY/ledger.tsv" | head -n 1; }
# removals_outside_the_ledger — every name a removal was sent for that the ledger does not hold.
removals_outside_the_ledger() {
	grep -E '^(rm|volume rm|network rm|image rm) ' "$FAKE_CALLS" | awk '{ print $NF }' | while read -r removed; do
		cut -f2 "$RUN_DIRECTORY/ledger.tsv" | grep -qxF "$removed" || printf '%s ' "$removed"
	done
}

# ── a run whose case passes ──────────────────────────────────────────────────
new_daemon
matrix "$PASSING_CASE"
check "a run whose case passes succeeds" "$(passed_or_not "$STATUS")" "exit 0"
check "it records the image it pulled, one network, one volume and one container" \
	"$(ledger_lines image) $(ledger_lines network) $(ledger_lines volume) $(ledger_lines container)" "1 1 1 1"
check "nothing it made is left on the daemon" "$(held)" "0"
check "it removed nothing the ledger does not name" "$(removals_outside_the_ledger)" ""
check "it says the recorded resources are gone" "$(grep -c 'recorded resources are gone' "$RUN_DIRECTORY/removal.log")" "1"
check "the row is recorded as passed" "$(cut -f3 "$RUN_DIRECTORY/summary.tsv")" "passed"
check "the daemon's log is kept outside the container" "$(cat "$RUN_DIRECTORY/$(ledger_name container).daemon.log")" "the daemon's log"
check "the case's output is kept outside the container" "$(cat "$RUN_DIRECTORY/cases/$PASSING_CASE/driver.log")" "a case ran"
RUN_CALL=$(grep '^run ' "$FAKE_CALLS")
check "the host container carries the run's label" "$(printf '%s' "$RUN_CALL" | grep -c -- "--label $LABEL_KEY=")" "1"
check "the host container publishes no port" "$(printf '%s' "$RUN_CALL" | grep -c -e ' -p ' -e '--publish' || true)" "0"
check "the checkout is not mounted into the host container" "$(printf '%s' "$RUN_CALL" | grep -c "$work/repository" || true)" "0"
check "each of the four was recorded before it was made" "$(cat "$FAKE_DAEMON/made-before-recorded" 2>/dev/null)" ""

# ── a run whose case fails ───────────────────────────────────────────────────
new_daemon
FAKE_CASE_STATUS=1
export FAKE_CASE_STATUS
matrix "$PASSING_CASE"
check "a run whose case fails does not succeed" "$(passed_or_not "$STATUS")" "exit non-zero"
check "the row is recorded as failed" "$(cut -f3 "$RUN_DIRECTORY/summary.tsv")" "FAILED"
check "what the failed run made is removed all the same" "$(held)" "0"

# ── a case that leaves something in the run's daemon ─────────────────────────
new_daemon
FAKE_NESTED_LEFTOVERS="container left-by-the-case"
export FAKE_NESTED_LEFTOVERS
matrix "$PASSING_CASE"
check "a case that leaves a container behind does not pass" "$(cut -f3 "$RUN_DIRECTORY/summary.tsv")" "FAILED (left resources behind)"
check "what it left is written down" "$(grep -c 'left-by-the-case' "$RUN_DIRECTORY/cases/$PASSING_CASE/left-behind.txt")" "1"

# ── a name that is already taken ─────────────────────────────────────────────
new_daemon
printf '%s\n' "$FIXED_RUN" > "$RUN_DIRECTORY/run-id"
: > "$RUN_DIRECTORY/ledger.tsv"
: > "$RUN_DIRECTORY/outer-before.txt"
TAKEN="dbfm-$FIXED_RUN-net"
printf '%s\n\n' "$TAKEN" > "$FAKE_DAEMON/network/$TAKEN"
matrix "$PASSING_CASE"
check "a network of that name the run did not make stops the run" "$(passed_or_not "$STATUS")" "exit non-zero"
check "the run says why" "$(printf '%s' "$OUTPUT" | grep -c 'already exists and this run did not make it')" "1"
check "what was already there is still there" "$(ls "$FAKE_DAEMON/network")" "$TAKEN"
check "no host container was started beside it" "$(grep -c '^run ' "$FAKE_CALLS" || true)" "0"

# ── a removal the daemon refuses ─────────────────────────────────────────────
new_daemon
FAKE_REFUSES_REMOVAL="volume"
export FAKE_REFUSES_REMOVAL
matrix "$PASSING_CASE"
check "a run that could not remove its volume does not succeed" "$(passed_or_not "$STATUS")" "exit non-zero"
check "the check names what is still there" "$(grep -c "STILL THERE: volume $(ledger_name volume)" "$RUN_DIRECTORY/removal.log")" "1"

# ── daemons kept, then removed from the ledger ───────────────────────────────
new_daemon
FAILURE_MATRIX_KEEP=1
export FAILURE_MATRIX_KEEP
matrix "$PASSING_CASE"
check "a kept run leaves its network, volume and container up" "$(held)" "4"
printf '%s\n\n' "$SOMEONE_ELSES" > "$FAKE_DAEMON/container/$SOMEONE_ELSES"
unset FAILURE_MATRIX_KEEP
matrix "" remove "$RUN_DIRECTORY"
check "removing a kept run succeeds" "$(passed_or_not "$STATUS")" "exit 0"
check "it leaves a container the ledger does not name" "$(ls "$FAKE_DAEMON/container")" "$SOMEONE_ELSES"
check "and nothing else" "$(held)" "1"
check "it removed nothing the ledger does not name" "$(removals_outside_the_ledger)" ""

# ── an image that was already there ──────────────────────────────────────────
new_daemon
matrix "$PASSING_CASE"
IMAGE=$(ledger_name image)
new_daemon
printf '%s\n\n' "$IMAGE" > "$FAKE_DAEMON/image/$(printf '%s' "$IMAGE" | tr '/:@' '___')"
matrix "$PASSING_CASE"
check "an image that was already there is not recorded" "$(ledger_lines image)" "0"
check "and is not removed" "$(ls "$FAKE_DAEMON/image" | wc -l | tr -d ' ')" "1"

# ── the second host ──────────────────────────────────────────────────────────
new_daemon
FAILURE_MATRIX_KEEP=1
export FAILURE_MATRIX_KEEP
matrix "$TWO_HOST_CASE"
check "the two-host case gets a second volume and a second container" "$(ledger_lines volume) $(ledger_lines container)" "2 2"
check "and still one network" "$(ledger_lines network)" "1"
check "the case is told where the second daemon is" "$(grep -c 'E2E_SECOND_HOST=tcp://' "$FAKE_CALLS")" "1"
check "and how to reach it over SSH" "$(grep -c 'E2E_SECOND_HOST_SSH=ssh://' "$FAKE_CALLS")" "1"
check "the second host's SSH server lets in no password" "$(grep -c 'PasswordAuthentication=no' "$FAKE_CALLS")" "1"

new_daemon
FAILURE_MATRIX_KEEP=1
export FAILURE_MATRIX_KEEP
matrix "$MUTUAL_TLS_CASE"
check "the mutual TLS case gets the second host too" "$(ledger_lines container)" "2"

# ── a case the matrix does not have ──────────────────────────────────────────
new_daemon
matrix "no-such-case"
check "a case the matrix does not have stops the run" "$(passed_or_not "$STATUS")" "exit non-zero"
check "before anything is made" "$(grep -c -e '^run ' -e ' create ' "$FAKE_CALLS" || true)" "0"

# ── the data-proof rows ──────────────────────────────────────────────────────
new_daemon
matrix "$DATA_PROOF_CASE" "$DATA_PROOF"
check "a row of the data-proof matrix runs when that matrix is asked for" "$(cut -f1,3 "$RUN_DIRECTORY/summary.tsv")" "$DATA_PROOF_CASE	passed"
check "it says which matrix passed" "$(printf '%s' "$OUTPUT" | grep -c 'DATA-PROOF MATRIX PASSED: 1 rows')" "1"
check "what it made is removed the same way" "$(held)" "0"
check "a row that takes no release's fixtures has no release copied in" "$(grep -c -- "-C $RELEASES_INSIDE/" "$FAKE_CALLS" || true)" "0"

new_daemon
matrix "$DATA_PROOF_CASE"
check "a row of the data-proof matrix is not a row of the failure matrix" "$(passed_or_not "$STATUS")" "exit non-zero"
check "and nothing is made for it" "$(grep -c -e '^run ' -e ' create ' "$FAKE_CALLS" || true)" "0"

new_daemon
matrix "$PASSING_CASE" "$DATA_PROOF"
check "a row of the failure matrix is not a row of the data-proof matrix" "$(passed_or_not "$STATUS")" "exit non-zero"

new_daemon
matrix "$RELEASE_CASE_PREFIX$TAGGED_RELEASE" "$DATA_PROOF"
check "a row that takes a release's fixtures passes" "$(cut -f3 "$RUN_DIRECTORY/summary.tsv")" "passed"
check "that release's source is copied in, under its own name" "$(grep -c -- "tar -x -f - -C $RELEASES_INSIDE/$TAGGED_RELEASE\$" "$FAKE_CALLS")" "1"
check "the case is told where the releases are" "$(grep -c "E2E_RELEASE_SOURCES=$RELEASES_INSIDE " "$FAKE_CALLS")" "1"

new_daemon
matrix "$RELEASE_CASE_PREFIX$BUILD_UNDER_TEST" "$DATA_PROOF"
check "the build under test needs no tag" "$(cut -f3 "$RUN_DIRECTORY/summary.tsv")" "passed"
check "and has no release copied in" "$(grep -c -- "-C $RELEASES_INSIDE/" "$FAKE_CALLS" || true)" "0"

new_daemon
matrix "$RELEASE_CASE_PREFIX$UNTAGGED_RELEASE" "$DATA_PROOF"
check "a release this checkout has no tag of stops the run" "$(passed_or_not "$STATUS")" "exit non-zero"
check "and says which" "$(printf '%s' "$OUTPUT" | grep -c "no tag for: $UNTAGGED_RELEASE")" "1"
check "before anything is made" "$(grep -c -e '^run ' -e ' create ' "$FAKE_CALLS" || true)" "0"

# ── the operations rows ──────────────────────────────────────────────────────
new_daemon
matrix "$OPERATIONS_CASE" "$OPERATIONS"
check "a row of the operations matrix runs when that matrix is asked for" "$(cut -f1,3 "$RUN_DIRECTORY/summary.tsv")" "$OPERATIONS_CASE	passed"
check "it says which matrix passed" "$(printf '%s' "$OUTPUT" | grep -c 'OPERATIONS MATRIX PASSED: 1 rows')" "1"
check "what it made is removed the same way" "$(held)" "0"

new_daemon
rmdir "$work/repository/$JOURNEYS_FOLDER"
matrix "$OPERATIONS_CASE" "$OPERATIONS"
check "the journeys the browser walks are part of the source that is copied in" "$(passed_or_not "$STATUS")" "exit non-zero"
mkdir "$work/repository/$JOURNEYS_FOLDER"

new_daemon
matrix "$OPERATIONS_CASE"
check "a row of the operations matrix is not a row of the failure matrix" "$(passed_or_not "$STATUS")" "exit non-zero"
check "and nothing is made for it" "$(grep -c -e '^run ' -e ' create ' "$FAKE_CALLS" || true)" "0"

new_daemon
matrix "$PASSING_CASE" "$OPERATIONS"
check "a row of the failure matrix is not a row of the operations matrix" "$(passed_or_not "$STATUS")" "exit non-zero"

# ── the security rows ────────────────────────────────────────────────────────
new_daemon
matrix "$SECURITY_CASE" "$SECURITY"
check "a row of the security matrix runs when that matrix is asked for" "$(cut -f1,3 "$RUN_DIRECTORY/summary.tsv")" "$SECURITY_CASE	passed"
check "it says which matrix passed" "$(printf '%s' "$OUTPUT" | grep -c 'SECURITY MATRIX PASSED: 1 rows')" "1"
check "what it made is removed the same way" "$(held)" "0"

for shipped in "$SHIPPED_COMPOSE_FILE" "$SHIPPED_PROFILE"; do
	new_daemon
	mv "$work/repository/$shipped" "$work/set-aside"
	matrix "$SECURITY_CASE" "$SECURITY"
	check "$shipped, which the shipped deployment runs on, is part of the source that is copied in" "$(passed_or_not "$STATUS")" "exit non-zero"
	mv "$work/set-aside" "$work/repository/$shipped"
done

new_daemon
matrix "$SECURITY_CASE"
check "a row of the security matrix is not a row of the failure matrix" "$(passed_or_not "$STATUS")" "exit non-zero"
check "and nothing is made for it" "$(grep -c -e '^run ' -e ' create ' "$FAKE_CALLS" || true)" "0"

new_daemon
matrix "$PASSING_CASE" "$SECURITY"
check "a row of the failure matrix is not a row of the security matrix" "$(passed_or_not "$STATUS")" "exit non-zero"

if [ "$failures" -ne 0 ]; then
	echo "test-failure-matrix: $failures of $checks checks failed" >&2
	exit 1
fi
echo "test-failure-matrix: $checks checks passed"
