#!/usr/bin/env bash
# publish-release.sh: puts a built release on GitHub (docs/dev/releasing.md
# section 5; owner decision 2026-12-12: the downloads are on GitHub).
#
#   scripts/publish-release.sh [--images] DIST_DIR
#
# DIST_DIR is dist/VERSION after scripts/release.sh and
# scripts/release-macos.sh. It checks the directory (BUILDINFO.txt says
# result: ok, the version is a release one, SHA256SUMS matches every file
# and covers both macOS packages, the tag vVERSION exists on GitHub and is
# HEAD's), then makes a DRAFT GitHub Release vVERSION with every file of
# the directory (images/ too) and the CHANGELOG section of the version as
# its text. The release's SHA256SUMS names each file as the release does,
# without its folder (scripts/flat-sums.sh). A draft is seen by the
# repository's writers only: read it on GitHub, then publish it there or
# with
#
#   gh release edit vVERSION --draft=false
#
# --images, run after the release is published, does only the second
# part: it copies the two multi-architecture images to the GitHub
# container registry, ghcr.io/backupwithfriends/bwf and
# ghcr.io/backupwithfriends/bwf-rendezvous, as VERSION and latest. It
# needs skopeo and a token with write:packages (gh auth refresh -s
# write:packages).
#
# Nothing is ever deleted or replaced: an existing release or image tag
# VERSION stops it.

set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
REPO=BackupWithFriends/bwf
REGISTRY=ghcr.io/backupwithfriends
IMAGES=0
while [ $# -gt 0 ]; do
	case $1 in
	--images) IMAGES=1; shift ;;
	-h|--help) sed -n '2,28p' "$0"; exit 0 ;;
	--*) echo "unknown option $1" >&2; exit 2 ;;
	*) break ;;
	esac
done
[ $# -eq 1 ] || { echo "usage: scripts/publish-release.sh [--images] DIST_DIR" >&2; exit 2; }
DIST=$(cd "$1" && pwd)
VERSION=$(basename "$DIST")
TAG="v$VERSION"
fail() { echo "publish-release: $*" >&2; exit 1; }

# 1. The directory.
[[ $VERSION =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]] ||
	fail "$VERSION is not a release version (a development or .dirty build is never published)"
grep -qx 'result: ok' "$DIST/BUILDINFO.txt" || fail "BUILDINFO.txt does not say result: ok"
grep -qx "VERSION=$VERSION" "$DIST/BUILDINFO.txt" || fail "BUILDINFO.txt is not for $VERSION"
(cd "$DIST" && sha256sum --quiet -c SHA256SUMS) || fail "SHA256SUMS does not match the files"
for k in user system; do
	grep -q " macos/bwf-$VERSION-macos-$k.pkg\$" "$DIST/SHA256SUMS" ||
		fail "no macOS $k package in SHA256SUMS: run scripts/release-macos.sh first"
done
listed=$(grep -c . "$DIST/SHA256SUMS")
present=$(cd "$DIST" && find . -type f ! -name SHA256SUMS ! -name BUILDINFO.txt | grep -c .)
[ "$listed" -eq "$present" ] || fail "SHA256SUMS lists $listed files, the directory holds $present"

# 2. The tag: on GitHub, and the commit the files were built from.
commit=$(sed -n 's/^COMMIT=//p' "$DIST/BUILDINFO.txt")
remote=$(git -C "$ROOT" ls-remote --tags origin "refs/tags/$TAG^{}" | cut -f1)
[ -n "$remote" ] || fail "the tag $TAG is not on GitHub: push it first (git push origin $TAG)"
[ "$remote" = "$commit" ] || fail "the tag $TAG is $remote on GitHub; the files were built from $commit"

# 3. The release notes: the CHANGELOG section of this version.
NOTES=$(mktemp)
trap 'rm -f "$NOTES"' EXIT
awk -v v="$VERSION" '
	$0 ~ "^## \\[" v "\\]" { on = 1; next }
	on && /^## \[/ { exit }
	on { print }' "$ROOT/CHANGELOG.md" >"$NOTES"
grep -q . "$NOTES" || fail "CHANGELOG.md has no section [$VERSION]"
{
	echo
	echo "Check the files you downloaded with \`sha256sum -c --ignore-missing SHA256SUMS\` in the folder that holds them and SHA256SUMS: it prints a line for each file it checked. The Windows and macOS installers are not Apple- or Microsoft-signed: see the user guide for opening them."
} >>"$NOTES"

# 4. The draft release, or with --images the images of the published one.
if [ "$IMAGES" -eq 1 ]; then
	draft=$(gh release view "$TAG" --repo "$REPO" --json isDraft --jq .isDraft 2>/dev/null) ||
		fail "no release $TAG: make and publish it first (without --images)"
	[ "$draft" = false ] || fail "the release $TAG is still a draft: publish it first"
else
	if gh release view "$TAG" --repo "$REPO" >/dev/null 2>&1; then
		fail "a release $TAG exists already; nothing changed"
	fi
	# A release asset has a flat name, so the SHA256SUMS that goes with
	# the assets names each file without its folder. The directory's own
	# SHA256SUMS (checked above) has images/ and macos/ in its names: beside
	# downloaded files, sha256sum -c --ignore-missing would skip those
	# files without a word. flat-sums.sh also stops on two equal names.
	FLAT=$(mktemp -d)
	trap 'rm -rf "$NOTES" "$FLAT"' EXIT
	bash "$ROOT/scripts/flat-sums.sh" "$DIST/SHA256SUMS" >"$FLAT/SHA256SUMS" || fail "SHA256SUMS could not be written with flat names"
	[ "$(grep -c . "$FLAT/SHA256SUMS")" -eq "$listed" ] || fail "the flat SHA256SUMS does not list $listed files"
	mapfile -t files < <(cd "$DIST" && find . -type f ! -path ./SHA256SUMS | sed 's|^\./||' | LC_ALL=C sort)
	args=("$FLAT/SHA256SUMS")
	for f in "${files[@]}"; do args+=("$DIST/$f"); done
	gh release create "$TAG" --repo "$REPO" --verify-tag --draft --title "bwf $VERSION" --notes-file "$NOTES" "${args[@]}"
	echo "draft release $TAG made with ${#args[@]} files: gh release view $TAG --repo $REPO --web"
	exit 0
fi

# 5. The images.
command -v skopeo >/dev/null || fail "--images needs skopeo"
user=$(gh api user --jq .login)
gh auth token | skopeo login --username "$user" --password-stdin ghcr.io >/dev/null
for name in bwf bwf-rendezvous; do
	src="oci-archive:$DIST/images/$name-$VERSION.oci.tar"
	[ -f "$DIST/images/$name-$VERSION.oci.tar" ] || fail "no images/$name-$VERSION.oci.tar"
	if skopeo inspect --raw "docker://$REGISTRY/$name:$VERSION" >/dev/null 2>&1; then
		fail "$REGISTRY/$name:$VERSION exists already; nothing changed"
	fi
	skopeo copy --all --quiet "$src" "docker://$REGISTRY/$name:$VERSION"
	skopeo copy --all --quiet "docker://$REGISTRY/$name:$VERSION" "docker://$REGISTRY/$name:latest"
	echo "pushed $REGISTRY/$name:$VERSION and :latest ($(skopeo inspect --format '{{.Digest}}' "docker://$REGISTRY/$name:$VERSION"))"
done
