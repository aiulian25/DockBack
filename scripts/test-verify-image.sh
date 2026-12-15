#!/usr/bin/env sh
# Contract test for scripts/verify-image.sh and the `verify-image` and `sign`
# targets that lead to cosign (DBC-014). It uses a stand-in for cosign, so it needs
# no network, no registry and no signer.
#
# The stand-in holds one signed image and the certificate it was signed with. It
# answers as cosign documents its flags: --certificate-identity,
# --certificate-oidc-issuer and --certificate-github-workflow-repository each match
# a whole value, and --certificate-identity-regexp searches for a pattern. It is a
# model of those rules and not cosign. The release workflow runs the real one
# against the real signature before it lets a release out.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
repository_root=$(dirname "$here")
# Nothing of the caller's is to reach the checks: not a release it has in its
# environment, and not what the `make test` that runs this was itself given.
unset RELEASE_IMAGE RELEASE_REPOSITORY RELEASE_WORKFLOW RELEASE_TAG IMAGE_DIGEST IMAGE_REF COSIGN COSIGN_ISSUER
unset MAKEFLAGS MAKEOVERRIDES

VERIFIED=0
REFUSED=1
NOT_CHECKED=2

sixty_four() { printf '%064d' 0 | tr 0 "$1"; }

IMAGE="ghcr.io/aiulian25/dockback"
TAG="v1.2.3"
DIGEST="sha256:$(sixty_four a)"
UNSIGNED_DIGEST="sha256:$(sixty_four b)"
ISSUER="https://token.actions.githubusercontent.com"
REPOSITORY="aiulian25/DockBack"
WORKFLOWS="https://github.com/$REPOSITORY/.github/workflows"
SIGNER="$WORKFLOWS/release.yml@refs/tags/$TAG"
OTHER_REPOSITORY="someone-else/DockBack"
OTHER_REPOSITORY_SIGNER="https://github.com/$OTHER_REPOSITORY/.github/workflows/release.yml@refs/tags/$TAG"
# What `verify-image` gave cosign before DBC-014, kept to show that it let through
# a certificate the check now refuses.
RETIRED_PATTERN='https://github.com/.*/.github/workflows/release.yml@refs/tags/.*'

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"

cat > "$work/bin/cosign" <<'STANDIN'
#!/usr/bin/env sh
printf '%s\n' "$@" > "$FAKE_ARGUMENTS"
[ -z "${FAKE_BREAKS:-}" ] || { echo "Error: could not reach the registry" >&2; exit "$FAKE_BREAKS"; }
[ "$1" != sign ] || exit 0

refuse() { echo "Error: $1" >&2; exit 1; }
image=$2
shift 2
[ "$image" = "$FAKE_SIGNED_IMAGE" ] || refuse "no signatures found"
identity_checked=""
issuer_checked=""
while [ "$#" -gt 0 ]; do
	case "$1" in
	--certificate-identity)
		[ "$2" = "$FAKE_SIGNER" ] || refuse "none of the expected identities matched what was in the certificate"
		identity_checked=yes ;;
	--certificate-identity-regexp)
		printf '%s\n' "$FAKE_SIGNER" | grep -Eq -- "$2" || refuse "none of the expected identities matched what was in the certificate"
		identity_checked=yes ;;
	--certificate-oidc-issuer)
		[ "$2" = "$FAKE_ISSUER" ] || refuse "expected oidc issuer not found in certificate"
		issuer_checked=yes ;;
	--certificate-github-workflow-repository)
		[ "$2" = "$FAKE_REPOSITORY" ] || refuse "expected GitHub Workflow Repository not found in certificate" ;;
	*) refuse "unknown flag: $1" ;;
	esac
	shift 2
done
[ -n "$identity_checked" ] || refuse "--certificate-identity or --certificate-identity-regexp is required"
[ -n "$issuer_checked" ] || refuse "--certificate-oidc-issuer is required"
echo "Verification for $image --"
STANDIN
chmod +x "$work/bin/cosign"

failures=0
passed() { echo "ok   - $1"; }
failed() {
	echo "FAIL - $1"
	sed 's/^/       /' "$work/log"
	failures=$((failures + 1))
}

# under_standin runs a command with the stand-in as cosign, holding an image that
# DockBack's release workflow signed for $TAG, unless a NAME=value says otherwise.
# It leaves the exit status in $got.
under_standin() {
	rm -f "$work/arguments"
	got=0
	env PATH="$work/bin:$PATH" FAKE_ARGUMENTS="$work/arguments" \
		FAKE_SIGNED_IMAGE="$IMAGE@$DIGEST" FAKE_SIGNER="$SIGNER" FAKE_ISSUER="$ISSUER" FAKE_REPOSITORY="$REPOSITORY" \
		"$@" >"$work/log" 2>&1 || got=$?
}

# check <name> <wanted exit> [NAME=value ...] asks verify-image.sh for $TAG at
# $DIGEST, unless a NAME=value says otherwise.
check() {
	name=$1
	wanted=$2
	shift 2
	under_standin RELEASE_TAG="$TAG" IMAGE_DIGEST="$DIGEST" "$@" sh "$here/verify-image.sh"
	if [ "$got" -ne "$wanted" ]; then
		failed "$name: exit $got, wanted $wanted"
		return
	fi
	if [ "$wanted" -ne "$VERIFIED" ] && grep -q '✓' "$work/log"; then
		failed "$name: said the image is verified"
		return
	fi
	if [ "$wanted" -eq "$NOT_CHECKED" ] && [ -e "$work/arguments" ]; then
		failed "$name: cosign was run on input that should not reach it"
		return
	fi
	passed "$name"
}

# cosign_was_given <name> <argument ...> compares what the stand-in was last run with.
cosign_was_given() {
	name=$1
	shift
	printf '%s\n' "$@" > "$work/wanted"
	if [ -e "$work/arguments" ] && cmp -s "$work/wanted" "$work/arguments"; then
		passed "$name"
		return
	fi
	cat "$work/arguments" > "$work/log" 2>/dev/null || echo "(cosign was not run)" > "$work/log"
	failed "$name"
}

check "the release workflow's signature for this tag verifies" "$VERIFIED"
cosign_was_given "cosign is asked for one whole signer, issuer and repository, by digest" \
	verify "$IMAGE@$DIGEST" \
	--certificate-identity "$SIGNER" \
	--certificate-oidc-issuer "$ISSUER" \
	--certificate-github-workflow-repository "$REPOSITORY"

check "another repository's release workflow is refused" "$REFUSED" \
	FAKE_SIGNER="$OTHER_REPOSITORY_SIGNER" FAKE_REPOSITORY="$OTHER_REPOSITORY"
check "a repository whose name only starts the same is refused" "$REFUSED" \
	FAKE_SIGNER="https://github.com/$REPOSITORY-mirror/.github/workflows/release.yml@refs/tags/$TAG" FAKE_REPOSITORY="$REPOSITORY-mirror"
check "another workflow in this repository is refused" "$REFUSED" FAKE_SIGNER="$WORKFLOWS/ci.yml@refs/tags/$TAG"
check "the release workflow run for a branch is refused" "$REFUSED" FAKE_SIGNER="$WORKFLOWS/release.yml@refs/heads/main"
check "another release's signature is refused" "$REFUSED" FAKE_SIGNER="$WORKFLOWS/release.yml@refs/tags/v1.2.4"
check "a tag that only starts with this release's is refused" "$REFUSED" FAKE_SIGNER="${SIGNER}0"
check "a signer that only contains the expected one is refused" "$REFUSED" FAKE_SIGNER="https://example.invalid/?$SIGNER"
check "the same signer from another issuer is refused" "$REFUSED" FAKE_ISSUER="https://accounts.google.com"
check "this workflow run on behalf of another repository is refused" "$REFUSED" FAKE_REPOSITORY="$OTHER_REPOSITORY"
check "an image nobody signed is refused" "$REFUSED" IMAGE_DIGEST="$UNSIGNED_DIGEST"
check "a cosign that fails for any other reason is not a pass" "$REFUSED" FAKE_BREAKS=7

under_standin FAKE_SIGNER="$OTHER_REPOSITORY_SIGNER" "$work/bin/cosign" verify "$IMAGE@$DIGEST" \
	--certificate-identity-regexp "$RETIRED_PATTERN" --certificate-oidc-issuer "$ISSUER"
if [ "$got" -eq "$VERIFIED" ]; then
	passed "the pattern this replaced let another repository's release workflow through"
else
	failed "the stand-in no longer shows what the retired pattern accepted: exit $got"
fi

check "no release tag is not a check" "$NOT_CHECKED" RELEASE_TAG=
check "a pattern for a tag is not a check" "$NOT_CHECKED" RELEASE_TAG='v.*'
check "'latest' for a tag is not a check" "$NOT_CHECKED" RELEASE_TAG=latest
check "half a version for a tag is not a check" "$NOT_CHECKED" RELEASE_TAG=v1.2
check "a pre-release for a tag is not a check" "$NOT_CHECKED" RELEASE_TAG="$TAG-rc1"
check "a tag followed by a flag is not a check" "$NOT_CHECKED" RELEASE_TAG="$TAG --certificate-identity-regexp=.*"
check "two tags on two lines are not a check" "$NOT_CHECKED" RELEASE_TAG="$(printf '%s\nv1.2.4' "$TAG")"
check "no digest is not a check" "$NOT_CHECKED" IMAGE_DIGEST=
check "a tag for a digest is not a check" "$NOT_CHECKED" IMAGE_DIGEST=latest
check "a version for a digest is not a check" "$NOT_CHECKED" IMAGE_DIGEST="$TAG"
check "a short digest is not a check" "$NOT_CHECKED" IMAGE_DIGEST="sha256:abc123"
check "an upper-case digest is not a check" "$NOT_CHECKED" IMAGE_DIGEST="sha256:$(sixty_four A)"
check "another digest algorithm is not a check" "$NOT_CHECKED" IMAGE_DIGEST="sha512:$(sixty_four a)"
check "a missing cosign is not a pass" "$NOT_CHECKED" COSIGN="$work/bin/no-such-cosign"

under_standin RELEASE_TAG="$TAG" IMAGE_DIGEST="$DIGEST" sh "$here/verify-image.sh" --certificate-identity-regexp '.*'
if [ "$got" -eq "$NOT_CHECKED" ] && [ ! -e "$work/arguments" ]; then
	passed "a flag handed to the script is not passed on to cosign"
else
	failed "a flag handed to the script: exit $got, wanted $NOT_CHECKED and no cosign run"
fi

under_standin RELEASE_TAG="$TAG" sh "$here/verify-image.sh" --print-identity
if [ "$got" -eq 0 ] && [ "$(cat "$work/log")" = "$SIGNER" ] && [ ! -e "$work/arguments" ]; then
	passed "the signer a release is held to can be printed without checking anything"
else
	failed "--print-identity: exit $got, wanted the signer alone and no cosign run"
fi

run_make() {
	target=$1
	shift
	under_standin "$@" make --no-print-directory -s -C "$repository_root" "$target"
}

run_make verify-image RELEASE_TAG="$TAG" IMAGE_DIGEST="$DIGEST"
if [ "$got" -eq "$VERIFIED" ]; then
	cosign_was_given "make verify-image asks cosign the same thing" \
		verify "$IMAGE@$DIGEST" \
		--certificate-identity "$SIGNER" \
		--certificate-oidc-issuer "$ISSUER" \
		--certificate-github-workflow-repository "$REPOSITORY"
else
	failed "make verify-image: exit $got, wanted $VERIFIED"
fi

run_make verify-image RELEASE_TAG="$TAG" IMAGE_DIGEST="$DIGEST" FAKE_SIGNER="$OTHER_REPOSITORY_SIGNER" FAKE_REPOSITORY="$OTHER_REPOSITORY"
if [ "$got" -ne "$VERIFIED" ] && ! grep -q '✓' "$work/log"; then
	passed "make verify-image fails for another repository's release workflow"
else
	failed "make verify-image accepted another repository's release workflow"
fi

run_make verify-image IMAGE_REF="$IMAGE:latest"
if [ "$got" -ne "$VERIFIED" ] && [ ! -e "$work/arguments" ]; then
	passed "make verify-image no longer takes a tag in IMAGE_REF"
else
	failed "make verify-image with only a tag in IMAGE_REF: exit $got, and cosign must not run"
fi

run_make sign IMAGE_REF="$IMAGE:$TAG"
if [ "$got" -ne 0 ] && [ ! -e "$work/arguments" ]; then
	passed "make sign does not sign a tag"
else
	failed "make sign with a tag: exit $got, and cosign must not run"
fi

run_make sign
if [ "$got" -ne 0 ] && [ ! -e "$work/arguments" ]; then
	passed "make sign does not sign nothing"
else
	failed "make sign with no image: exit $got, and cosign must not run"
fi

run_make sign IMAGE_REF="$IMAGE@$DIGEST"
if [ "$got" -eq 0 ]; then
	cosign_was_given "make sign signs the digest" sign --yes "$IMAGE@$DIGEST"
else
	failed "make sign with a digest: exit $got"
fi

if [ "$failures" -ne 0 ]; then
	echo "✗ $failures image verification check(s) failed"
	exit 1
fi
echo "✓ image verification contract holds"
