#!/usr/bin/env sh
# Checks that an image is a DockBack release (DBC-014): that the image at this
# digest was signed by DockBack's release workflow, in DockBack's repository, run
# for this release's tag.
#
#   RELEASE_TAG=v1.2.3 IMAGE_DIGEST=sha256:… sh scripts/verify-image.sh
#   RELEASE_TAG=v1.2.3 sh scripts/verify-image.sh --print-identity
#
# Nothing in the check is a pattern. The signer is compared whole, so a release
# workflow in another repository, another workflow in this one, a build of a
# branch and the signature of another tag are all refused. The image is named by
# its digest, because a tag can be moved after it was checked.
#
# The second form checks nothing. It prints the one signer the first form accepts,
# which the release workflow compares with the identity it is about to sign as,
# before it publishes anything.
set -eu

# What a DockBack release is. A fork that publishes its own images sets these to
# its own, and each is still compared whole.
RELEASE_IMAGE="${RELEASE_IMAGE:-ghcr.io/aiulian25/dockback}"
RELEASE_REPOSITORY="${RELEASE_REPOSITORY:-aiulian25/DockBack}"
RELEASE_WORKFLOW="${RELEASE_WORKFLOW:-.github/workflows/release.yml}"
COSIGN_ISSUER="${COSIGN_ISSUER:-https://token.actions.githubusercontent.com}"
COSIGN="${COSIGN:-cosign}"

# Exit status: 0 the image is that release; 1 cosign looked and did not accept it;
# 2 nothing was checked, which says nothing either way.
EXIT_REFUSED=1
EXIT_NOT_CHECKED=2

SIGNER_HOST="https://github.com"
TAG_REF="refs/tags/"
RELEASE_TAG_SHAPE='v[0-9]+\.[0-9]+\.[0-9]+'
DIGEST_ALGORITHM="sha256:"
DIGEST_HEX_LENGTH=64
PRINT_IDENTITY="--print-identity"
COSIGN_INSTALL_HELP="https://docs.sigstore.dev/cosign/system_config/installation/"

not_checked() {
	echo "✗ nothing was verified: $1" >&2
	exit "$EXIT_NOT_CHECKED"
}

# The tag becomes part of the signer the image is held to, so it has to be one
# release's tag and nothing else: no pattern, no second word, no second line.
require_release_tag() {
	tag="${RELEASE_TAG:-}"
	[ -n "$tag" ] || not_checked "RELEASE_TAG is required: the release the image should be, like v1.2.3"
	not_one_tag="RELEASE_TAG must be one release tag like v1.2.3, not '$tag'"
	case "$tag" in
	*[!0-9v.]*) not_checked "$not_one_tag" ;;
	esac
	printf '%s\n' "$tag" | grep -Eqx "$RELEASE_TAG_SHAPE" || not_checked "$not_one_tag"
}

require_image_digest() {
	digest="${IMAGE_DIGEST:-}"
	[ -n "$digest" ] || not_checked "IMAGE_DIGEST is required: the image's sha256 digest, from 'docker inspect' after a pull"
	hex="${digest#"$DIGEST_ALGORITHM"}"
	[ "$hex" != "$digest" ] ||
		not_checked "IMAGE_DIGEST must be a sha256 digest, not '$digest': a tag can be moved after it was checked"
	case "$hex" in
	*[!0-9a-f]*) not_checked "IMAGE_DIGEST is not a sha256 digest: '$digest'" ;;
	esac
	[ "${#hex}" -eq "$DIGEST_HEX_LENGTH" ] || not_checked "IMAGE_DIGEST is not a whole sha256 digest: '$digest'"
}

require_release_tag
identity="${SIGNER_HOST}/${RELEASE_REPOSITORY}/${RELEASE_WORKFLOW}@${TAG_REF}${RELEASE_TAG}"

if [ "${1:-}" = "$PRINT_IDENTITY" ]; then
	printf '%s\n' "$identity"
	exit 0
fi
[ "$#" -eq 0 ] || not_checked "'$1' is not something this script takes"

require_image_digest
image="${RELEASE_IMAGE}@${IMAGE_DIGEST}"
command -v "$COSIGN" >/dev/null 2>&1 || not_checked "cosign is not installed ($COSIGN_INSTALL_HELP)"

echo "▶ cosign verify $image"
echo "  the signer has to be exactly $identity"
cosign_status=0
"$COSIGN" verify "$image" \
	--certificate-identity "$identity" \
	--certificate-oidc-issuer "$COSIGN_ISSUER" \
	--certificate-github-workflow-repository "$RELEASE_REPOSITORY" || cosign_status=$?
if [ "$cosign_status" -ne 0 ]; then
	echo "✗ $image is NOT verified as DockBack $RELEASE_TAG (cosign exit $cosign_status)" >&2
	exit "$EXIT_REFUSED"
fi
echo "✓ $image was signed by the release workflow of $RELEASE_REPOSITORY for $RELEASE_TAG"
