#!/usr/bin/env bash
# flat-sums.sh: the SHA256SUMS that goes with a GitHub Release.
#
#   scripts/flat-sums.sh DIST_DIR/SHA256SUMS > SHA256SUMS
#
# scripts/release.sh writes SHA256SUMS with each file's path inside
# dist/VERSION/ (images/NAME.oci.tar, macos/NAME.pkg), which is what
# "sha256sum -c SHA256SUMS" needs in that folder. A release asset has no
# folder: every file is downloaded under its base name. With the paths
# left in, "sha256sum -c --ignore-missing SHA256SUMS" beside downloaded
# files skips every file that was in a folder without a word (it cannot
# find images/NAME.oci.tar, and a missing file is ignored), and plain
# "sha256sum -c" fails on them.
#
# This prints the same list with base names, sorted by name. It fails,
# printing nothing useful, when a line is not "<64 hex>  <path>", when two
# files have the same base name (one asset would replace the other and one
# sum would be wrong), or when the list is empty.

set -euo pipefail

[ $# -eq 1 ] || { echo "usage: scripts/flat-sums.sh DIST_DIR/SHA256SUMS" >&2; exit 2; }
in=$1
[ -f "$in" ] || { echo "flat-sums: no file $in" >&2; exit 1; }

bad=$(grep -vE '^[0-9a-f]{64}  [^ ].*$' "$in" || true)
[ -z "$bad" ] || { echo "flat-sums: not a sha256sum line (\"<64 hex>  <path>\"): $bad" >&2; exit 1; }
out=$(sed -E 's|^([0-9a-f]{64})  (.*/)?([^/]+)$|\1  \3|' "$in" | LC_ALL=C sort -k2)
[ -n "$out" ] || { echo "flat-sums: $in lists no file" >&2; exit 1; }
dups=$(printf '%s\n' "$out" | cut -c67- | LC_ALL=C sort | uniq -d)
[ -z "$dups" ] || { echo "flat-sums: two files of the release have the same name: $dups" >&2; exit 1; }
printf '%s\n' "$out"
