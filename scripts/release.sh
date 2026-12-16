#!/usr/bin/env bash
# scripts/release.sh: builds every bwf release artifact into dist/VERSION/
# (contracts §27.14, docs/building.md).
#
#   scripts/release.sh [--only STEP[,STEP...]] [--arch amd64|arm64|all]
#                      [--allow-dirty] [--skip-lint] [--keep-images]
#                      [--restic-dir DIR] [--verify-reproducible] [--out DIR]
#   STEP: source binaries archives images deb rpm msi macos checksums
#         (default: all of them, in this order; "binaries" and "source"
#         are added when a later step needs them)
#
# What it needs: git, bash, sha256sum, curl (for the restic release files,
# unless --restic-dir), and a container engine (BWF_CONTAINER_ENGINE:
# podman, the default, or docker; the images step needs podman). Every
# build tool runs inside a container started from an image pinned by
# digest below; Go builds use the pinned Go image, not the host's Go.
#
# What it never does: sudo; a registry push or any upload (images are only
# written to local archive files, through the docker-archive: and
# oci-archive: transports); writing outside dist/ (or --out), .cache/release/
# and the container engine's own storage; touching deploy/. Network: pulls
# of the pinned images, Go modules, the five restic release files, and
# distribution packages inside the lint and package build containers.
#
# Input: the git tree of HEAD (git archive), never the working tree, so an
# untracked file can never enter an artifact. With --allow-dirty, the
# tracked files of the working tree (including files added with
# "git add -N"), still never untracked ones; VERSION then ends in .dirty.
#
# Containers are named PREFIX-STEP-RANDOM (PREFIX: BWF_REL_PREFIX, default
# bwf-rel), run with --rm, and removed on exit or interrupt. Kept between
# runs on purpose: the named volumes bwf-rel-gomod (Go module cache) and
# bwf-rel-gocache (Go build cache; --verify-reproducible's second build
# uses an empty one of its own instead), the tool images
# localhost/bwf-rel-tools-deb:HASH and localhost/bwf-rel-tools-rpm:HASH,
# the pulled base images, and .cache/release/restic/.

set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"

# ---- pins (each has a line in DECISIONS.md; update both together) ----

GO_VERSION=go1.27.5
GO_IMAGE=docker.io/library/golang:1.27.5-trixie@sha256:0927a69e8e51ee2a7c8a9eebd81faf0dc9b363f3192a7e84f8c9b41635565f3c
BASE_IMAGE=gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
DEB_IMAGE=docker.io/library/debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0
RPM_IMAGE=registry.fedoraproject.org/fedora:45@sha256:e47224dc2e5474e008d24ee460bd85cc94ff0c1d746504b9e55fa5de5c34767b
# Distribution tools installed into the deb and rpm tool images, by exact
# version; the script stops when a repository no longer has them.
DPKG_VERSION=1.22.22
LINTIAN_VERSION=2.122.0+deb13u1
RPMBUILD_VERSION=6.1.0-1.fc45
RPMLINT_VERSION=2.9.0-3.fc45
RPM_MACROS_VERSION=262.2-1.fc45
MSITOOLS_VERSION=0.106.73-1.fc45
# restic, bundled (contracts §27.12). Checksums: packaging/restic/.
RESTIC_VERSION=0.18.1
RESTIC_SUMS=packaging/restic/restic-$RESTIC_VERSION.sha256
RESTIC_URL=https://github.com/restic/restic/releases/download/v$RESTIC_VERSION

# The release matrix (contracts §27.13.2).
ALL_TARGETS="linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64"
TRAY_TARGETS="linux/amd64 linux/arm64 windows/amd64 windows/arm64"
RV_TARGETS="linux/amd64 linux/arm64"
ALL_STEPS="source binaries archives images deb rpm msi macos checksums"

# ---- options ----

usage() {
	sed -n '2,8p' "$0" | sed 's/^# \{0,1\}//'
	exit 2
}

ONLY=""
ARCH=all
ALLOW_DIRTY=0
SKIP_LINT=0
KEEP_IMAGES=0
RESTIC_DIR=""
VERIFY=0
OUTBASE="$ROOT/dist"
while [ $# -gt 0 ]; do
	case "$1" in
	--only) ONLY=${2:?}; shift 2 ;;
	--arch) ARCH=${2:?}; shift 2 ;;
	--allow-dirty) ALLOW_DIRTY=1; shift ;;
	--skip-lint) SKIP_LINT=1; shift ;;
	--keep-images) KEEP_IMAGES=1; shift ;;
	--restic-dir) RESTIC_DIR=$(cd "${2:?}" && pwd); shift 2 ;;
	--verify-reproducible) VERIFY=1; shift ;;
	--out) mkdir -p "${2:?}"; OUTBASE=$(cd "$2" && pwd); shift 2 ;;
	-h | --help) usage ;;
	*) echo "release.sh: unknown option $1" >&2; usage ;;
	esac
done
case "$ARCH" in
amd64 | arm64) ARCHES=$ARCH ;;
all) ARCHES="amd64 arm64" ;;
*) echo "release.sh: --arch must be amd64, arm64 or all" >&2; exit 2 ;;
esac

# Steps to run: --only's, plus the steps they need.
declare -A RUN=()
for s in ${ONLY//,/ }; do
	case " $ALL_STEPS " in *" $s "*) RUN[$s]=1 ;; *) echo "release.sh: unknown step $s" >&2; exit 2 ;; esac
done
if [ -z "$ONLY" ]; then
	for s in $ALL_STEPS; do RUN[$s]=1; done
fi
for s in archives images deb rpm msi macos; do
	if [ -n "${RUN[$s]:-}" ]; then RUN[binaries]=1; fi
done
if [ -n "${RUN[binaries]:-}" ]; then RUN[source]=1; fi

ENGINE=${BWF_CONTAINER_ENGINE:-podman}
command -v "$ENGINE" >/dev/null || { echo "release.sh: $ENGINE not found (set BWF_CONTAINER_ENGINE)" >&2; exit 2; }
PREFIX=${BWF_REL_PREFIX:-bwf-rel}
case "$PREFIX" in *[!a-z0-9-]* | "") echo "release.sh: BWF_REL_PREFIX must be lower-case letters, digits and -" >&2; exit 2 ;; esac
# Mount options: RO for read-only bind mounts, RW for writable ones. SELinux
# hosts need the mounts relabelled (private to the container).
RO=":ro"
RW=""
if command -v selinuxenabled >/dev/null && selinuxenabled; then RO=":ro,Z"; RW=":Z"; fi
# The Go build cache: the named volume, or (BWF_REL_GOCACHE_DIR, used by
# --verify-reproducible's second build) an empty directory of the caller's.
GOCACHE_MOUNT="bwf-rel-gocache:/root/.cache/go-build"
if [ -n "${BWF_REL_GOCACHE_DIR:-}" ]; then
	[ -d "$BWF_REL_GOCACHE_DIR" ] || { echo "release.sh: BWF_REL_GOCACHE_DIR $BWF_REL_GOCACHE_DIR is not a directory" >&2; exit 2; }
	GOCACHE_MOUNT="$BWF_REL_GOCACHE_DIR:/root/.cache/go-build$RW"
fi

# ---- VERSION (contracts §27.13.1) ----

COMMIT=$(git rev-parse HEAD)
SOURCE_DATE_EPOCH=$(git log -1 --format=%ct HEAD)
export SOURCE_DATE_EPOCH
DIRTY=0
NOTAG=0
if [ -n "$(git status --porcelain --untracked-files=no)" ]; then DIRTY=1; fi
# The first release tag is v0.1.0 (owner decision, DECISIONS.md "Owner
# decisions after M8"): development MSIs made before any tag have the
# ProductVersion 0.0.N (N commits, below), so a release 0.0.X would be
# older than the development installers already out there, and Windows
# would refuse it as a downgrade. A v0.0.X tag is refused for that reason.
if TAG=$(git describe --tags --exact-match --match 'v[0-9]*.[0-9]*.[0-9]*' HEAD 2>/dev/null) && [ $DIRTY -eq 0 ]; then
	if [[ $TAG == v0.0.* ]]; then
		echo "release.sh: tag $TAG: the first release tag is v0.1.0 (development MSIs are 0.0.N, and a 0.0.X release would not replace them)" >&2
		exit 2
	fi
	VERSION=${TAG#v}
else
	BASE_TAG=$(git describe --tags --abbrev=0 --match 'v[0-9]*.[0-9]*.[0-9]*' HEAD 2>/dev/null || true)
	if [ -n "$BASE_TAG" ]; then
		B=${BASE_TAG#v}
		N=$(git rev-list --count "$BASE_TAG..HEAD")
	else
		B=0.0.0
		N=$(git rev-list --count HEAD)
		NOTAG=1
	fi
	VERSION="$B+dev.$N.g${COMMIT:0:12}"
	if [ $DIRTY -eq 1 ]; then
		[ $ALLOW_DIRTY -eq 1 ] || { echo "release.sh: the working tree has changes to tracked files; commit them, or use --allow-dirty" >&2; exit 2; }
		VERSION="$VERSION.dirty"
	fi
fi
# bwf's software string must stay within 64 printable bytes (§27.4.6).
if ! [[ $VERSION =~ ^[0-9A-Za-z.+-]{1,60}$ ]]; then
	echo "release.sh: VERSION $VERSION is not 1 to 60 bytes of [0-9A-Za-z.+-]" >&2
	exit 2
fi
BASEVER=${VERSION%%+*}          # MAJOR.MINOR.PATCH
# The MSI's ProductVersion (Windows Installer compares MAJOR.MINOR.BUILD,
# at most 255.255.65535): BASEVER, except for a build with no tag in its
# history, which gets 0.0.N (N commits, at most 65535) so that newer
# development installers upgrade older ones. Equal versions replace each
# other too (AllowSameVersionUpgrades in packaging/windows/bwf-user.wxs
# and bwf-system.wxs).
MSIVERSION=$BASEVER
if [ $NOTAG -eq 1 ]; then
	MSIVERSION="0.0.$(( N > 65535 ? 65535 : N ))"
fi
DEBVERSION=$VERSION             # Debian sorts "+" after the end
RPMVERSION=${VERSION//+/^}      # rpm's post-release separator
TAGNAME=${VERSION//+/-}         # image tag
OUT="$OUTBASE/$VERSION"

# ---- work directory, cleanup ----

mkdir -p "$ROOT/.cache/release"
WORK=$(mktemp -d "$ROOT/.cache/release/work.XXXXXX")
# Steps run in subshells (so that one failing step does not stop the
# others); what they leave for later is written to files in $WORK:
# containers started, temporary images and manifests, build record lines.
: >"$WORK/containers"
: >"$WORK/images"
: >"$WORK/manifests"
: >"$WORK/buildinfo"
cleanup() {
	local c
	while read -r c; do "$ENGINE" rm -f "$c" >/dev/null 2>&1 || true; done <"$WORK/containers"
	while read -r c; do "$ENGINE" manifest rm "$c" >/dev/null 2>&1 || true; done <"$WORK/manifests"
	while read -r c; do "$ENGINE" rmi "$c" >/dev/null 2>&1 || true; done <"$WORK/images"
	# Containers ran as root in a user namespace: files they wrote are
	# the caller's on the host, so a plain rm works.
	rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

rm -rf "$OUT"
mkdir -p "$OUT"

SUMMARY=()
FAILED=0
REPRO="not checked (no --verify-reproducible)"

now() { date +%s; }

# note LINE: a line for BUILDINFO.txt.
note() { printf '%s\n' "$*" >>"$WORK/buildinfo"; }

# step NAME FUNCTION: runs one step and records its time and result.
step() {
	local name=$1 t0 rc
	[ -n "${RUN[$name]:-}" ] || return 0
	t0=$(now)
	printf '\n=== %s\n' "$name"
	set +e
	(set -e; "step_$name")
	rc=$?
	set -e
	if [ $rc -eq 0 ]; then
		SUMMARY+=("ok    $(($(now) - t0))s  $name")
	else
		SUMMARY+=("FAIL  $(($(now) - t0))s  $name (exit $rc)")
		FAILED=1
	fi
}

# ctr NAME ARGS...: runs a container named PREFIX-NAME-RANDOM with --rm.
ctr() {
	local name
	name="$PREFIX-$1-$(head -c 4 /dev/urandom | od -An -tx1 | tr -d ' \n')"
	shift
	echo "$name" >>"$WORK/containers"
	"$ENGINE" run --rm --name "$name" "$@"
}

# need_docs FILE...: the documents an artifact ships must exist in the
# source tree.
need_docs() {
	local f
	for f in "$@"; do
		[ -f "$WORK/src/$f" ] || { echo "release.sh: $f is missing from the source tree; it is shipped in this artifact" >&2; return 1; }
	done
}

# ---- step: source ----

step_source() {
	local tree=HEAD
	if [ $DIRTY -eq 1 ]; then
		# A tree of the tracked files as they are in the working tree,
		# made in a temporary index (the real index is not changed).
		local idx="$WORK/index"
		cp "$(git rev-parse --git-path index)" "$idx"
		GIT_INDEX_FILE="$idx" git add -u
		tree=$(GIT_INDEX_FILE="$idx" git write-tree)
	fi
	git archive --format=tar --prefix="bwf-$VERSION/" --mtime="@$SOURCE_DATE_EPOCH" "$tree" |
		gzip -n -9 >"$OUT/bwf-$VERSION-src.tar.gz"
	mkdir -p "$WORK/src"
	tar -xzf "$OUT/bwf-$VERSION-src.tar.gz" -C "$WORK/src" --strip-components=1
	# The netstack report and other local notes are untracked: never here.
	[ ! -e "$WORK/src/docs/dev/wireguard-netstack-close-race.md" ] || { echo "release.sh: an untracked local note entered the source" >&2; return 1; }
	echo "source: bwf-$VERSION-src.tar.gz (tree $tree)"
}

# ---- step: binaries (and the tools, the licence files) ----

step_binaries() {
	mkdir -p "$WORK/bin"
	ctr binaries --network=host \
		-v "$WORK/src:/src$RO" -v "$WORK/bin:/out$RW" \
		-v bwf-rel-gomod:/go/pkg/mod -v "$GOCACHE_MOUNT" \
		-w /src \
		-e VERSION="$VERSION" -e COMMIT="$COMMIT" -e GO_VERSION="$GO_VERSION" \
		-e ALL_TARGETS="$ALL_TARGETS" -e TRAY_TARGETS="$TRAY_TARGETS" -e RV_TARGETS="$RV_TARGETS" \
		-e CGO_ENABLED=0 -e GOTOOLCHAIN=local -e GOFLAGS=-mod=readonly \
		-e GOPROXY=https://proxy.golang.org,direct -e GOSUMDB=sum.golang.org \
		"$GO_IMAGE" bash /src/packaging/build/go-build.sh
	# The licence files, one set per artifact kind (contracts §27.13.3).
	ctr licenses --network=host \
		-v "$WORK/src:/src$RO" -v "$WORK/bin:/out$RW" \
		-v bwf-rel-gomod:/go/pkg/mod -v "$GOCACHE_MOUNT" \
		-w /src -e GOTOOLCHAIN=local -e GOFLAGS=-mod=readonly \
		-e RESTIC_VERSION="$RESTIC_VERSION" \
		-e ALL_TARGETS="$ALL_TARGETS" -e RV_TARGETS="$RV_TARGETS" \
		"$GO_IMAGE" bash /src/packaging/build/licenses.sh
	note "$(cat "$WORK/bin/go-version.txt")"
	note "go image: $GO_IMAGE"
}

# ---- restic (contracts §27.12) ----

# restic_file OS ARCH: the release file's name.
restic_file() {
	if [ "$1" = windows ]; then echo "restic_${RESTIC_VERSION}_$1_$2.zip"; else echo "restic_${RESTIC_VERSION}_$1_$2.bz2"; fi
}

# fetch_restic OS/ARCH...: downloads (or takes from --restic-dir) and
# checks each release file against the pinned checksums, then unpacks it
# in the Go container into $WORK/restic/OS-ARCH/restic[.exe].
fetch_restic() {
	local cache="$ROOT/.cache/release/restic" t f src
	mkdir -p "$cache" "$WORK/restic-dl"
	for t in "$@"; do
		[ -e "$WORK/restic/${t/\//-}" ] && continue
		f=$(restic_file "${t%/*}" "${t#*/}")
		grep -q "  $f\$" "$RESTIC_SUMS" || { echo "release.sh: no pinned checksum for $f" >&2; return 1; }
		if [ -n "$RESTIC_DIR" ]; then
			src="$RESTIC_DIR/$f"
		else
			src="$cache/$f"
			if [ ! -f "$src" ]; then
				echo "download $f"
				curl -fsSL --proto '=https' -o "$src.part" "$RESTIC_URL/$f"
				mv "$src.part" "$src"
			fi
		fi
		cp "$src" "$WORK/restic-dl/$f"
		# Never a downloaded SHA256SUMS: the committed one.
		(cd "$WORK/restic-dl" && grep "  $f\$" "$ROOT/$RESTIC_SUMS" | sha256sum -c --quiet) ||
			{
				echo "release.sh: $f does not match the pinned checksum" >&2
				# A bad download is not kept; a file from --restic-dir is
				# the user's and stays.
				[ -n "$RESTIC_DIR" ] || rm -f "$src"
				return 1
			}
		mkdir -p "$WORK/restic/${t/\//-}"
	done
	# Nothing new to unpack.
	[ -n "$(ls -A "$WORK/restic-dl")" ] || return 0
	ctr restic --network=none -v "$WORK/restic-dl:/dl$RO" -v "$WORK/restic:/out$RW" \
		-v "$WORK/src/packaging/build:/build$RO" -v "$WORK/bin/tools:/tools$RO" \
		-e RESTIC_VERSION="$RESTIC_VERSION" "$GO_IMAGE" bash /build/restic-unpack.sh
	rm -rf "$WORK/restic-dl"
}

# ---- step: archives (contracts §27.9) ----

# archive FORMAT OUTFILE TOPDIR SRCDIR: bwf-archive in the Go container.
archive() {
	local fmt=$1 out=$2 top=$3 src=$4
	ctr archive --network=none -v "$src:/in$RO" -v "$(dirname "$out"):/o$RW" \
		-v "$WORK/bin/tools:/tools$RO" "$GO_IMAGE" \
		/tools/bwf-archive -format "$fmt" -o "/o/$(basename "$out")" -prefix "$top" -mtime "$SOURCE_DATE_EPOCH" /in
}

step_archives() {
	need_docs README.md
	local t os arch ext name dir
	for t in $ALL_TARGETS; do
		os=${t%/*}
		arch=${t#*/}
		ext=""
		[ "$os" = windows ] && ext=.exe
		name="bwf-$VERSION-$os-$arch"
		dir="$WORK/stage/$name"
		mkdir -p "$dir"
		cp "$WORK/bin/$os-$arch/bwfd$ext" "$WORK/bin/$os-$arch/bwf$ext" "$dir/"
		if [ -f "$WORK/bin/$os-$arch/bwf-tray$ext" ]; then cp "$WORK/bin/$os-$arch/bwf-tray$ext" "$dir/"; fi
		cp "$WORK/src/LICENSE" "$WORK/src/README.md" "$dir/"
		# The completion scripts for the shells of this system.
		mkdir -p "$dir/completion"
		if [ "$os" = windows ]; then
			cp "$WORK/src/packaging/completion/bwf.ps1" "$dir/completion/"
		else
			cp "$WORK/src/packaging/completion/bwf.bash" "$WORK/src/packaging/completion/_bwf" "$WORK/src/packaging/completion/bwf.fish" "$dir/completion/"
		fi
		cp "$WORK/bin/licenses/$os-$arch/archive.txt" "$dir/THIRD_PARTY_LICENSES.txt"
		if [ "$os" = windows ]; then
			archive zip "$OUT/$name.zip" "$name" "$dir"
		else
			archive tar.gz "$OUT/$name.tar.gz" "$name" "$dir"
		fi
	done
	for t in $RV_TARGETS; do
		os=${t%/*}
		arch=${t#*/}
		name="bwf-rendezvous-$VERSION-$os-$arch"
		dir="$WORK/stage/$name"
		mkdir -p "$dir"
		cp "$WORK/bin/$os-$arch/bwf-rendezvous" "$WORK/src/LICENSE" "$dir/"
		cp "$WORK/bin/licenses/$os-$arch/rendezvous.txt" "$dir/THIRD_PARTY_LICENSES.txt"
		cat >"$dir/README.md" <<EOF
# bwf-rendezvous $VERSION

The meeting point server of Backup With Friends. How to run it on your own
server: docs/self-hosting.md in the bwf source (bwf-$VERSION-src.tar.gz).
EOF
		archive tar.gz "$OUT/$name.tar.gz" "$name" "$dir"
	done
	find "$OUT" -maxdepth 1 \( -name '*.tar.gz' -o -name '*.zip' \) -printf '%s %f\n' | LC_ALL=C sort -k2
}

# ---- step: images (contracts §27.8) ----

step_images() {
	[ "$ENGINE" = podman ] || { echo "release.sh: the images step needs podman (docker: see docs/building.md, docker buildx)" >&2; return 1; }
	local -a tlist=()
	local a
	for a in $ARCHES; do tlist+=("linux/$a"); done
	fetch_restic "${tlist[@]}"
	mkdir -p "$OUT/images"
	image_one bwf packaging/docker/bwf.Containerfile
	image_one bwf-rendezvous packaging/docker/bwf-rendezvous.Containerfile
}

# image_one NAME CONTAINERFILE: builds NAME for every --arch, smoke tests
# it, and writes images/NAME-VERSION-linux-ARCH.docker.tar per
# architecture and images/NAME-VERSION.oci.tar (one index).
image_one() {
	local name=$1 file=$2 ctx="$WORK/ctx-$1" a ref index host size
	mkdir -p "$ctx/rootfs/data" "$ctx/licenses"
	chmod 0700 "$ctx/rootfs/data"
	if [ "$name" = bwf ]; then
		# The box image's restore folder (owner decision after M8): the
		# guide mounts a host folder there.
		mkdir -p "$ctx/rootfs/restore"
		chmod 0700 "$ctx/rootfs/restore"
	fi
	cp "$WORK/src/LICENSE" "$ctx/licenses/"
	for a in $ARCHES; do
		mkdir -p "$ctx/linux-$a"
		if [ "$name" = bwf ]; then
			cp "$WORK/bin/linux-$a/bwfd" "$WORK/bin/linux-$a/bwf" "$ctx/linux-$a/"
			mkdir -p "$ctx/restic/linux-$a"
			cp "$WORK/restic/linux-$a/restic" "$ctx/restic/linux-$a/"
			# One licence file for the image: the same modules link on
			# both architectures (checked: the files are equal).
			cp "$WORK/bin/licenses/linux-$a/image.txt" "$ctx/licenses/THIRD_PARTY_LICENSES.txt"
		else
			cp "$WORK/bin/linux-$a/bwf-rendezvous" "$ctx/linux-$a/"
			cp "$WORK/bin/licenses/linux-$a/rendezvous.txt" "$ctx/licenses/THIRD_PARTY_LICENSES.txt"
		fi
	done
	index="localhost/$PREFIX-index-$name:$TAGNAME"
	podman manifest rm "$index" >/dev/null 2>&1 || true
	podman manifest create "$index" >/dev/null
	echo "$index" >>"$WORK/manifests"
	host=$(podman info --format '{{.Host.Arch}}')
	for a in $ARCHES; do
		ref="localhost/$name:$TAGNAME-$a"
		# --timestamp fixes the image's creation time and every file time
		# in its layers; podman refuses it together with the variable.
		env -u SOURCE_DATE_EPOCH podman build --quiet --platform "linux/$a" --timestamp "$SOURCE_DATE_EPOCH" --pull=missing \
			--network=none --build-arg BASE="$BASE_IMAGE" --build-arg VERSION="$VERSION" \
			--build-arg COMMIT="$COMMIT" -t "$ref" -f "$file" "$ctx" >/dev/null
		echo "$ref" >>"$WORK/images"
		# Smoke test: the host's architecture, or another one when a
		# binfmt handler for it is registered (qemu-user, flag F).
		if [ "$a" = "$host" ] || binfmt_ok "$a"; then
			note "image $name linux/$a runs: $(ctr smoke --network=none --platform "linux/$a" "$ref" --version)"
		else
			note "image $name linux/$a not run (no binfmt handler)"
		fi
		# The per-architecture docker archive, tagged NAME:TAG inside so
		# that "docker load" gives the user guide's name.
		podman tag "$ref" "localhost/$name:$TAGNAME"
		podman save --quiet --format docker-archive -o "$OUT/images/$name-$VERSION-linux-$a.docker.tar" "localhost/$name:$TAGNAME"
		podman untag "$(podman image inspect --format '{{.Id}}' "$ref")" "localhost/$name:$TAGNAME"
		podman manifest add "$index" "containers-storage:$ref" >/dev/null
		size=$(podman image inspect --format '{{.Size}}' "$ref")
		note "image $name linux/$a: $(podman image inspect --format '{{.Digest}}' "$ref"), $((size / 1000000)) MB"
	done
	# Both architectures in one OCI archive: a local file, never a registry.
	podman manifest push --quiet --all "$index" "oci-archive:$OUT/images/$name-$VERSION.oci.tar:localhost/$name:$TAGNAME" >/dev/null
	if [ $KEEP_IMAGES -eq 1 ]; then
		# Keep the host architecture's image as NAME:TAG for local use.
		for a in $ARCHES; do
			if [ "$a" = "$host" ]; then podman tag "localhost/$name:$TAGNAME-$a" "localhost/$name:$TAGNAME"; fi
		done
	fi
	note "image base: $BASE_IMAGE"
}

# binfmt_ok ARCH: a qemu binfmt handler with the F flag is registered for
# ARCH on this host.
binfmt_ok() {
	local f
	case "$1" in arm64) f=/proc/sys/fs/binfmt_misc/qemu-aarch64 ;; amd64) f=/proc/sys/fs/binfmt_misc/qemu-x86_64 ;; *) return 1 ;; esac
	[ -r "$f" ] && grep -q '^enabled' "$f" && grep -q '^flags:.*F' "$f"
}

# ---- tool images for packaging (cached by a hash of their pins) ----

# tools_image deb|rpm: builds (once) and prints the local tool image.
tools_image() {
	local kind=$1 hash ref
	if [ "$kind" = deb ]; then
		hash=$(printf '%s\n' "$DEB_IMAGE" "$DPKG_VERSION" "$LINTIAN_VERSION" | sha256sum | cut -c1-16)
	else
		hash=$(printf '%s\n' "$RPM_IMAGE" "$RPMBUILD_VERSION" "$RPMLINT_VERSION" "$RPM_MACROS_VERSION" "$MSITOOLS_VERSION" | sha256sum | cut -c1-16)
	fi
	ref="localhost/bwf-rel-tools-$kind:$hash"
	if ! "$ENGINE" image exists "$ref" 2>/dev/null; then
		local dir="$WORK/tools-$kind"
		mkdir -p "$dir"
		if [ "$kind" = deb ]; then
			cat >"$dir/Containerfile" <<EOF
FROM $DEB_IMAGE
RUN apt-get update && apt-get install -y --no-install-recommends lintian=$LINTIAN_VERSION && rm -rf /var/lib/apt/lists/*
EOF
		else
			cat >"$dir/Containerfile" <<EOF
FROM $RPM_IMAGE
RUN dnf install -y --setopt=install_weak_deps=False rpm-build-$RPMBUILD_VERSION rpmlint-$RPMLINT_VERSION systemd-rpm-macros-$RPM_MACROS_VERSION msitools-$MSITOOLS_VERSION && dnf clean all
EOF
		fi
		"$ENGINE" build --quiet -t "$ref" -f "$dir/Containerfile" "$dir" >/dev/null ||
			{ echo "release.sh: cannot build the $kind tool image; a pinned package version may be gone: update the pin in scripts/release.sh and DECISIONS.md after a lint run" >&2; return 1; }
	fi
	echo "$ref"
}

# check_tool IMAGE NAME FOUND PINNED: stop when a tool is not the pinned
# version (the digest pins the image, not the repository).
check_tool() {
	if [ "$2" != "$3" ]; then
		echo "release.sh: $1 is $2, pinned $3: update the pin in scripts/release.sh and DECISIONS.md after a lint run" >&2
		return 1
	fi
}

# ---- the Linux package tree (contracts §27.7.2) ----

# stage_linux_root ARCH DIR deb|rpm: the installed files.
stage_linux_root() {
	local a=$1 r=$2 kind=$3 size
	install -d -m 0755 "$r/usr/bin" "$r/usr/libexec/bwf" "$r/usr/lib/systemd/system" "$r/usr/lib/systemd/user" \
		"$r/usr/lib/sysusers.d" "$r/usr/share/applications" "$r/usr/share/doc/bwf/examples" \
		"$r/usr/share/bash-completion/completions" "$r/usr/share/fish/vendor_completions.d"
	install -m 0755 "$WORK/bin/linux-$a/bwfd" "$WORK/bin/linux-$a/bwf" "$WORK/bin/linux-$a/bwf-tray" "$r/usr/bin/"
	install -m 0755 "$WORK/restic/linux-$a/restic" "$r/usr/libexec/bwf/restic"
	install -m 0644 "$WORK/src/packaging/linux/bwfd.service" "$r/usr/lib/systemd/system/bwfd.service"
	install -m 0644 "$WORK/src/packaging/linux/bwfd.user.service" "$r/usr/lib/systemd/user/bwfd.service"
	install -m 0644 "$WORK/src/packaging/linux/bwf.sysusers" "$r/usr/lib/sysusers.d/bwf.conf"
	install -m 0644 "$WORK/src/packaging/linux/bwf-tray.desktop" "$r/usr/share/applications/bwf-tray.desktop"
	# Tab completion (bwf completion SHELL; the files are kept current by a
	# test). Debian's zsh reads vendor-completions, Fedora's site-functions.
	install -m 0644 "$WORK/src/packaging/completion/bwf.bash" "$r/usr/share/bash-completion/completions/bwf"
	install -m 0644 "$WORK/src/packaging/completion/bwf.fish" "$r/usr/share/fish/vendor_completions.d/bwf.fish"
	if [ "$kind" = deb ]; then
		install -d -m 0755 "$r/usr/share/zsh/vendor-completions"
		install -m 0644 "$WORK/src/packaging/completion/_bwf" "$r/usr/share/zsh/vendor-completions/_bwf"
	else
		install -d -m 0755 "$r/usr/share/zsh/site-functions"
		install -m 0644 "$WORK/src/packaging/completion/_bwf" "$r/usr/share/zsh/site-functions/_bwf"
	fi
	size=$(icon_size)
	install -d -m 0755 "$r/usr/share/icons/hicolor/$size/apps"
	install -m 0644 "$WORK/src/internal/tray/icons/ok.png" "$r/usr/share/icons/hicolor/$size/apps/bwf-tray.png"
	install -m 0644 "$WORK/src/README.md" "$WORK/src/docs/user-guide.md" "$WORK/src/docs/clients.md" "$r/usr/share/doc/bwf/"
	install -m 0644 "$WORK/src/packaging/linux/bwfd-read-all.conf" "$r/usr/share/doc/bwf/examples/"
	if [ "$kind" = deb ]; then
		install -m 0644 "$WORK/bin/licenses/linux-$a/package.txt" "$r/usr/share/doc/bwf/THIRD_PARTY_LICENSES.txt"
		install -m 0644 "$WORK/bin/licenses/linux-$a/copyright" "$r/usr/share/doc/bwf/copyright"
		install -d -m 0755 "$r/usr/share/lintian/overrides"
		install -m 0644 "$WORK/src/packaging/deb/lintian-overrides" "$r/usr/share/lintian/overrides/bwf"
	else
		install -d -m 0755 "$r/usr/share/licenses/bwf"
		install -m 0644 "$WORK/src/LICENSE" "$r/usr/share/licenses/bwf/LICENSE"
		install -m 0644 "$WORK/bin/licenses/linux-$a/package.txt" "$r/usr/share/licenses/bwf/THIRD_PARTY_LICENSES.txt"
	fi
	# Every file's time is SOURCE_DATE_EPOCH.
	find "$r" -exec touch -h -d "@$SOURCE_DATE_EPOCH" {} +
}

# icon_size: "WxH" of the tray's ok icon, read from its PNG header.
icon_size() {
	local w h
	w=$(od -An -tu1 -j16 -N4 "$WORK/src/internal/tray/icons/ok.png" | awk '{print $1*16777216+$2*65536+$3*256+$4}')
	h=$(od -An -tu1 -j20 -N4 "$WORK/src/internal/tray/icons/ok.png" | awk '{print $1*16777216+$2*65536+$3*256+$4}')
	echo "${w}x$h"
}

# ---- step: deb ----

step_deb() {
	need_docs README.md docs/user-guide.md docs/clients.md
	local -a tlist=()
	local a img
	for a in $ARCHES; do tlist+=("linux/$a"); done
	fetch_restic "${tlist[@]}"
	img=$(tools_image deb)
	for a in $ARCHES; do
		local d="$WORK/deb-$a" r
		r="$d/root"
		stage_linux_root "$a" "$r" deb
		# The changelog Debian requires: one entry, dated SOURCE_DATE_EPOCH.
		printf 'bwf (%s) unstable; urgency=medium\n\n  * Release %s.\n\n -- Backup With Friends <packages@backupwithfriends.com>  %s\n' \
			"$DEBVERSION" "$DEBVERSION" "$(LC_ALL=C date -u -R -d "@$SOURCE_DATE_EPOCH")" | gzip -n -9 >"$r/usr/share/doc/bwf/changelog.gz"
		touch -h -d "@$SOURCE_DATE_EPOCH" "$r/usr/share/doc/bwf/changelog.gz"
		install -d -m 0755 "$r/DEBIAN"
		# Installed-Size as dpkg-gencontrol counts it: each file's size in
		# KiB, rounded up, and 1 for anything else. Not du, whose blocks
		# depend on the filesystem the build runs on (0.1.0's two builds
		# differed in this field alone).
		local size
		size=$(find "$r" -mindepth 1 -path "$r/DEBIAN" -prune -o -printf '%y %s\n' |
			awk '$1 == "f" { s += int(($2 + 1023) / 1024); next } { s += 1 } END { print s + 0 }')
		sed -e "s/@DEBVERSION@/$DEBVERSION/" -e "s/@ARCH@/$a/" \
			-e "s/@SIZE@/$size/" "$WORK/src/packaging/deb/control.in" >"$r/DEBIAN/control"
		install -m 0755 "$WORK/src/packaging/deb/postinst" "$WORK/src/packaging/deb/prerm" "$WORK/src/packaging/deb/postrm" "$r/DEBIAN/"
		find "$r/DEBIAN" -exec touch -h -d "@$SOURCE_DATE_EPOCH" {} +
		ctr deb --network=none -v "$d:/w$RW" -e SOURCE_DATE_EPOCH -e SKIP_LINT="$SKIP_LINT" \
			-e DPKG_VERSION="$DPKG_VERSION" -e LINTIAN_VERSION="$LINTIAN_VERSION" -e OUTNAME="bwf_${DEBVERSION}_$a.deb" \
			-v "$WORK/src/packaging/build:/build$RO" "$img" bash /build/deb-build.sh
		cp "$d/bwf_${DEBVERSION}_$a.deb" "$OUT/"
		if [ -f "$d/lintian.txt" ]; then
			note "lintian $a (no error):"
			sed 's/^/  /' "$d/lintian.txt" >>"$WORK/buildinfo"
		fi
	done
	note "deb: $DEB_IMAGE, dpkg $DPKG_VERSION, lintian $LINTIAN_VERSION"
}

# ---- step: rpm ----

step_rpm() {
	need_docs README.md docs/user-guide.md docs/clients.md
	local -a tlist=()
	local a img rarch
	for a in $ARCHES; do tlist+=("linux/$a"); done
	fetch_restic "${tlist[@]}"
	img=$(tools_image rpm)
	for a in $ARCHES; do
		case "$a" in amd64) rarch=x86_64 ;; arm64) rarch=aarch64 ;; esac
		local d="$WORK/rpm-$a"
		stage_linux_root "$a" "$d/src/root" rpm
		sed -e "s/@RPMVERSION@/$RPMVERSION/g" -e "s/@ICONSIZE@/$(icon_size)/" \
			-e "s/@CHANGELOGDATE@/$(LC_ALL=C date -u -d "@$SOURCE_DATE_EPOCH" '+%a %b %d %Y')/" \
			"$WORK/src/packaging/rpm/bwf.spec.in" >"$d/bwf.spec"
		cp "$WORK/src/packaging/rpm/rpmlint.toml" "$d/"
		ctr rpm --network=none -v "$d:/w$RW" -e SOURCE_DATE_EPOCH -e SKIP_LINT="$SKIP_LINT" -e RARCH="$rarch" \
			-e RPMBUILD_VERSION="$RPMBUILD_VERSION" -e RPMLINT_VERSION="$RPMLINT_VERSION" -e RPM_MACROS_VERSION="$RPM_MACROS_VERSION" \
			-v "$WORK/src/packaging/build:/build$RO" "$img" bash /build/rpm-build.sh
		cp "$d"/out/*.rpm "$OUT/"
		if [ -f "$d/rpmlint.txt" ]; then
			note "rpmlint $a:"
			sed 's/^/  /' "$d/rpmlint.txt" >>"$WORK/buildinfo"
		fi
	done
	note "rpm: $RPM_IMAGE, rpm-build $RPMBUILD_VERSION, rpmlint $RPMLINT_VERSION, systemd-rpm-macros $RPM_MACROS_VERSION"
}

# ---- step: msi (contracts §27.10) ----

step_msi() {
	need_docs README.md
	local d="$WORK/msi" img
	fetch_restic windows/amd64
	img=$(tools_image rpm)
	mkdir -p "$d/files"
	cp "$WORK/bin/windows-amd64/bwfd.exe" "$WORK/bin/windows-amd64/bwf.exe" "$WORK/bin/windows-amd64/bwf-tray.exe" "$d/files/"
	cp "$WORK/restic/windows-amd64/restic.exe" "$d/files/"
	# Text files with Windows line ends, named .txt so that they open.
	sed 's/$/\r/' "$WORK/src/LICENSE" >"$d/files/LICENSE.txt"
	sed 's/$/\r/' "$WORK/bin/licenses/windows-amd64/package.txt" >"$d/files/THIRD_PARTY_LICENSES.txt"
	sed 's/$/\r/' "$WORK/src/README.md" >"$d/files/README.txt"
	cp "$WORK/src/packaging/windows/bwf-user.wxs" "$WORK/src/packaging/windows/bwf-system.wxs" "$d/"
	# The user MSI (per-user, contracts §27.10) and the system MSI (the
	# bwfd service, §35.1), from the same files.
	local kind
	for kind in user system; do
		ctr "msi-$kind" --network=none -v "$d:/w$RW" -e MSITOOLS_VERSION="$MSITOOLS_VERSION" -e MSIVERSION="$MSIVERSION" \
			-e KIND="$kind" -e OUTNAME="bwf-$VERSION-windows-amd64-$kind.msi" -e SOURCE_DATE_EPOCH \
			-v "$WORK/src/packaging/build:/build$RO" "$img" bash /build/msi-build.sh
		cp "$d/bwf-$VERSION-windows-amd64-$kind.msi" "$OUT/"
		note "msi ($kind): wixl (msitools $MSITOOLS_VERSION), ProductVersion $MSIVERSION, word count $(cat "$d/$kind/wordcount.txt") (8: no elevation)"
	done
}

# ---- step: macos (contracts §27.11): the inputs a Mac needs ----

step_macos() {
	need_docs README.md
	local name="bwf-$VERSION-macos-inputs" dir a
	dir="$WORK/stage/$name"
	fetch_restic darwin/amd64 darwin/arm64
	for a in amd64 arm64; do
		mkdir -p "$dir/darwin-$a"
		cp "$WORK/bin/darwin-$a/bwfd" "$WORK/bin/darwin-$a/bwf" "$WORK/restic/darwin-$a/restic" "$dir/darwin-$a/"
	done
	mkdir -p "$dir/packaging"
	cp -R "$WORK/src/packaging/macos" "$dir/packaging/"
	cp "$WORK/src/LICENSE" "$WORK/src/README.md" "$dir/"
	cp "$WORK/bin/licenses/darwin-arm64/package.txt" "$dir/THIRD_PARTY_LICENSES.txt"
	# The source, from which build-pkg.sh builds bwf-tray (cgo) on the Mac.
	cp "$OUT/bwf-$VERSION-src.tar.gz" "$dir/"
	printf 'VERSION=%s\nCOMMIT=%s\nSOURCE_DATE_EPOCH=%s\nGO_VERSION=%s\n' "$VERSION" "$COMMIT" "$SOURCE_DATE_EPOCH" "$GO_VERSION" >"$dir/BUILD.env"
	mkdir -p "$OUT/macos"
	archive tar.gz "$OUT/macos/$name.tar.gz" "$name" "$dir"
}

# ---- host paths and names (contracts §27.13.2) ----

# host_values: one per line, what no artifact may contain: the home
# directory, the user name, the repository's path, the full host name,
# every domain suffix of it with at least one dot (for a.b.example.org:
# b.example.org and example.org), each domain label of 5 or more
# characters that is not a generic one (lan, local, home, ...), and the
# short host name when it has 8 or more characters (a shorter one is too
# often an ordinary word, which every program contains). Matched without
# regard to case.
host_values() {
	local h short dom rest l
	{
		printf '%s\n' "$HOME" "$ROOT" "${USER:-}" "$(id -un 2>/dev/null || true)"
		h=$(hostname -f 2>/dev/null || hostname 2>/dev/null || true)
		for h in "$h" "$(hostname 2>/dev/null || true)"; do
			[ -n "$h" ] || continue
			echo "$h"
			short=${h%%.*}
			[ ${#short} -ge 8 ] && echo "$short"
			[ "$short" != "$h" ] || continue
			dom=${h#*.}
			rest=$dom
			while [[ $rest == *.* ]]; do
				echo "$rest"
				rest=${rest#*.}
			done
			for l in ${dom//./ }; do
				case "$l" in local | localdomain | localhost | internal | intranet | home | lan | corp | example | invalid | private) continue ;; esac
				[ ${#l} -ge 5 ] && echo "$l"
			done
		done
	} | awk 'length($0) >= 4' | LC_ALL=C sort -u
}

# unpack_layers DIR DEST: unpacks every image layer found under DIR (a
# docker or OCI archive, unpacked) into DEST, and prints how many. A
# layer is a file that is a tar archive, compressed with gzip or not;
# a layer that does not unpack is an error.
unpack_layers() {
	local dir=$1 dest=$2 l n=0 magic
	mkdir -p "$dest"
	while IFS= read -r -d '' l; do
		magic=$(head -c 2 "$l" | od -An -tx1 | tr -d ' \n')
		if [ "$magic" = 1f8b ] || [ "$(dd if="$l" bs=1 skip=257 count=5 2>/dev/null)" = ustar ]; then
			tar -xf "$l" -C "$dest" --no-same-owner --no-same-permissions --exclude='dev/*' ||
				{ echo "release.sh: cannot unpack the image layer ${l#"$dir/"}" >&2; return 1; }
			n=$((n + 1))
		fi
	done < <(find "$dir" -path "$dest" -prune -o -type f -print0)
	echo "$n"
}

# scan_host_values: no produced file may contain a value of this machine
# (host_values). Archives, packages, the MSI's cabinet and the image
# layers are unpacked first; each unpacked artifact must show the commit
# (stamped into every program), so that a scan that saw no program
# cannot pass.
scan_host_values() {
	local scan="$WORK/scan" f v d n hits=0 img
	local -a values=() dirs=()
	mapfile -t values < <(host_values)
	mkdir -p "$scan"
	[ -d "$WORK/bin" ] && cp -R "$WORK/bin" "$scan/bin" && dirs+=("$scan/bin")
	for f in "$OUT"/*.tar.gz "$OUT"/macos/*.tar.gz; do
		[ -f "$f" ] || continue
		d="$scan/$(basename "$f")"
		mkdir -p "$d" && tar -xzf "$f" -C "$d"
		case "$f" in *-src.tar.gz) ;; *) dirs+=("$d") ;; esac
	done
	for f in "$OUT"/*.zip; do
		[ -f "$f" ] || continue
		d="$scan/$(basename "$f")"
		unzip -q "$f" -d "$d"
		dirs+=("$d")
	done
	for f in "$OUT"/*.deb; do
		[ -f "$f" ] || continue
		d="$scan/$(basename "$f")"
		mkdir -p "$d"
		(cd "$d" && ar x "$f" && for t in *.tar.*; do tar -xf "$t"; done)
		dirs+=("$d")
	done
	for f in "$OUT"/*.rpm; do
		[ -f "$f" ] || continue
		d="$scan/$(basename "$f")"
		mkdir -p "$d"
		(cd "$d" && rpm2cpio "$f" | cpio -idm --quiet)
		dirs+=("$d")
	done
	for f in "$OUT"/*.msi; do
		[ -f "$f" ] || continue
		# The cabinet inside, with msiextract (msitools) in the rpm tool
		# image, which builds the MSI.
		d="$scan/$(basename "$f")"
		mkdir -p "$d"
		img=$(tools_image rpm)
		ctr scan-msi --network=none -v "$OUT:/in$RO" -v "$d:/x$RW" -w /x "$img" msiextract "/in/$(basename "$f")" >/dev/null
		dirs+=("$d")
	done
	for f in "$OUT"/images/*.docker.tar "$OUT"/images/*.oci.tar; do
		[ -f "$f" ] || continue
		d="$scan/$(basename "$f")"
		mkdir -p "$d"
		tar -xf "$f" -C "$d"
		n=$(unpack_layers "$d" "$d/layers")
		[ "$n" -ge 1 ] || { echo "release.sh: no image layer found in $(basename "$f")" >&2; return 1; }
		dirs+=("$d")
	done
	for d in "${dirs[@]}"; do
		grep -rqaF -- "$COMMIT" "$d" || { echo "release.sh: the host value scan found no program in ${d#"$scan/"} (no commit $COMMIT)" >&2; hits=1; }
	done
	echo "host values checked: ${#values[@]} (home, user, repository path, host name and its domain); artifacts unpacked: ${#dirs[@]}"
	for v in "${values[@]}"; do
		if grep -rlaiF -- "$v" "$scan" "$OUT" >"$WORK/scan-hits" 2>/dev/null; then
			echo "release.sh: an artifact contains a value of this machine (home, user, host or domain name, or repository path):" >&2
			sed "s|$scan/||" "$WORK/scan-hits" >&2
			hits=1
		fi
	done
	return $hits
}

# ---- step: checksums, BUILDINFO.txt ----

step_checksums() {
	local list
	list=$(cd "$OUT" && find . -type f ! -name SHA256SUMS ! -name BUILDINFO.txt | sed 's|^\./||' | LC_ALL=C sort)
	(cd "$OUT" && printf '%s\n' "$list" | xargs -r sha256sum) >"$WORK/sums"
	mv "$WORK/sums" "$OUT/SHA256SUMS"
	echo "SHA256SUMS: $(grep -c . "$OUT/SHA256SUMS") files"
}

write_buildinfo() {
	{
		echo "bwf release build record (scripts/release.sh)"
		echo "VERSION=$VERSION"
		echo "COMMIT=$COMMIT"
		echo "SOURCE_DATE_EPOCH=$SOURCE_DATE_EPOCH"
		echo "steps: $(for s in $ALL_STEPS; do [ -n "${RUN[$s]:-}" ] && printf '%s ' "$s"; done)"
		echo "restic $RESTIC_VERSION, pinned checksums ($RESTIC_SUMS):"
		sed 's/^/  /' "$RESTIC_SUMS"
		cat "$WORK/buildinfo"
		echo "reproducibility: $REPRO"
		echo "result: $([ $FAILED -eq 0 ] && echo ok || echo FAILED)"
		printf '%s\n' "${SUMMARY[@]}"
	} >"$OUT/BUILDINFO.txt"
}

# ---- --verify-reproducible (contracts §27.14.3) ----

verify_reproducible() {
	local second="$WORK/second" f rel bad=0 soft=""
	local steps="source,binaries,archives"
	for s in images deb rpm msi; do [ -n "${RUN[$s]:-}" ] && steps="$steps,$s"; done
	echo "second build: $steps"
	local -a opts=(--only "$steps" --arch "$ARCH" --out "$second")
	[ $ALLOW_DIRTY -eq 1 ] && opts+=(--allow-dirty)
	[ $SKIP_LINT -eq 1 ] && opts+=(--skip-lint)
	[ -n "$RESTIC_DIR" ] && opts+=(--restic-dir "$RESTIC_DIR")
	# A fresh, empty Go build cache for the second build, so that its
	# programs are compiled again rather than taken from the first build's
	# cache (the module cache stays: go.sum checks it). Under $WORK, so
	# it is removed with it.
	mkdir -p "$WORK/second-gocache"
	BWF_REL_PREFIX="$PREFIX" BWF_REL_GOCACHE_DIR="$WORK/second-gocache" "$0" "${opts[@]}" >"$WORK/second.log" 2>&1 || { echo "the second build failed; its log:"; cat "$WORK/second.log"; return 1; }
	# The second build compiled into the fresh cache (it was used).
	[ -n "$(ls -A "$WORK/second-gocache")" ] || { echo "the second build did not use its fresh Go build cache"; return 1; }
	while IFS= read -r f; do
		rel=${f#"$second/$VERSION/"}
		case "$rel" in BUILDINFO.txt | SHA256SUMS) continue ;; esac
		if cmp -s "$f" "$OUT/$rel"; then continue; fi
		case "$rel" in
		*-src.tar.gz | bwf-*.tar.gz | bwf-*.zip)
			echo "not reproducible: $rel"
			bad=1
			;;
		*) soft="$soft $rel" ;;
		esac
	done < <(find "$second/$VERSION" -type f | LC_ALL=C sort)
	if [ $bad -eq 1 ]; then REPRO="FAILED (source or archives differ)"; return 1; fi
	REPRO="source and archives bit-identical"
	if [ -n "$soft" ]; then REPRO="$REPRO; differ (reported, not failed):$soft"; else REPRO="$REPRO; images, packages and MSI identical too"; fi
	echo "$REPRO"
}

# ---- run ----

echo "bwf release $VERSION (commit $COMMIT, SOURCE_DATE_EPOCH $SOURCE_DATE_EPOCH) into $OUT"
T0=$(now)
for s in $ALL_STEPS; do
	[ "$s" = checksums ] && continue
	step "$s"
done
if [ $FAILED -eq 0 ]; then
	t0=$(now)
	printf '\n=== host values\n'
	if scan_host_values; then SUMMARY+=("ok    $(($(now) - t0))s  no host paths or names in the artifacts"); else
		SUMMARY+=("FAIL  $(($(now) - t0))s  host paths or names found"); FAILED=1; fi
fi
if [ $VERIFY -eq 1 ] && [ $FAILED -eq 0 ]; then
	t0=$(now)
	printf '\n=== verify reproducible\n'
	if verify_reproducible; then SUMMARY+=("ok    $(($(now) - t0))s  reproducible: $REPRO"); else
		SUMMARY+=("FAIL  $(($(now) - t0))s  reproducibility"); FAILED=1; fi
fi
# The checksums and the record are written even after a failure.
RUN[checksums]=1
step checksums
write_buildinfo
printf '\n=== summary (%ss)\n' "$(($(now) - T0))"
printf '%s\n' "${SUMMARY[@]}"
if [ $FAILED -ne 0 ]; then echo FAIL; exit 1; fi
echo "PASS: $OUT"
