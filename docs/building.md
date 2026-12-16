# Building and releasing

This page is for people who build bwf from source: the release script,
what it makes, how builds are kept reproducible, how to build on a Mac,
and the signing steps for the owner. **Nothing here publishes anything**:
the release script writes local files under `dist/` and never uploads,
pushes or signs. If this page and `scripts/release.sh --help` differ, the
script is right; please fix the page.

## 1. What you need

- `git`, and **podman** (or Docker; set `BWF_CONTAINER_ENGINE=docker`).
  Every tool that is not in a standard Linux install (Go of the right
  version, `dpkg-deb`, `rpmbuild`, `lintian`, `rpmlint`, `wixl`) runs
  inside a container image pinned by digest, so the host's own versions do
  not matter.
- Network access to pull those images, Go modules (checked against
  `go.sum`), the restic release files, and distribution packages inside
  the lint and package containers.
- Enough disk space: a full release with both architectures takes a few
  gigabytes of images and caches. Caches live in `.cache/release/` and in
  the engine's own storage.
- A Mac for the macOS package and for the macOS tray (section 8).

For ordinary development you only need Go (the version in `go.mod`) and
`scripts/test.sh` (see `docs/dev/testing.md`).

## 2. Running a release build

```
scripts/release.sh [--only STEP[,STEP...]] [--arch amd64|arm64|all]
                   [--allow-dirty] [--skip-lint] [--keep-images]
                   [--restic-dir DIR] [--verify-reproducible] [--out DIR]
```

The steps are `source`, `binaries`, `archives`, `images`, `deb`, `rpm`,
`msi`, `macos` and `checksums`, run in that order unless `--only` names
some. The output goes to `dist/VERSION/` (`--out` replaces `dist`);
`dist/` is ignored by git. An existing `dist/VERSION/` is removed first.
The script prints each step with its time and a summary, and exits
non-zero if a step failed.

- `--arch` limits images and packages to one architecture. Binaries and
  archives are always built for the whole matrix unless `--only` says
  otherwise.
- `--restic-dir DIR` takes the restic release files from a directory
  instead of downloading them (offline builds). The same checksums apply.
- `--skip-lint` skips `lintian` and `rpmlint`.
- `--keep-images` keeps the built images in the local engine storage
  after exporting them (default: removed).
- `--verify-reproducible` builds `source`, `binaries` and `archives`
  a second time (plus `images`, `deb`, `rpm` and `msi` when this run
  made them), with an empty Go build cache, and compares the files. It
  fails if the source archive or a program archive differs; differences
  in the images, the packages and the MSI are reported, not failed
  (section 6).
- `--allow-dirty` builds from the tracked files of a working tree with
  uncommitted changes (section 3). Untracked files are never included.

The script never uses `sudo`, never writes outside `dist/`,
`.cache/release/` and the engine's storage, and only exports images to
local files. It does not touch `deploy/`.

## 3. VERSION

There is no VERSION file; the script computes it from git:

- HEAD carries a tag `vX.Y.Z` and the tree is clean: `X.Y.Z`.
- Otherwise `B+dev.N.gH`: `B` is the newest such tag reachable from HEAD
  (`0.0.0` if none), `N` the commits since it, `H` the first 12 hex digits
  of HEAD. With `--allow-dirty`, `.dirty` is appended. A tagged release is
  never built dirty.
- A VERSION must be 1 to 60 characters from `[0-9A-Za-z.+-]`, because
  it appears in the software string that servers send each other.

Package versions are derived: the Debian version keeps `+dev`; the RPM
version writes `+` as `^`; image tags write `+` as `-`. The Windows
installer's version (Windows compares only three numbers, at most
255.255.65535) is `MAJOR.MINOR.PATCH` of the base, except for a build
with no tag in its history, which gets `0.0.N` (`N` commits); an
installer of the same version replaces the installed one, so development
builds of one base upgrade each other, in any order.

**The first release tag is `v0.1.0`** (owner decision). Development
installers made before it are `0.0.N`, with `N` in the hundreds already,
so a release `0.0.X` would count as older than them and Windows would
refuse it ("A newer version of bwf is already installed"). `v0.1.0` is
newer than every `0.0.N`. The script refuses a `v0.0.X` tag for that
reason. Development builds after the tag are `0.1.0+dev.N.gH`, and their
installers have the version `0.1.0`, the same as the release, so they
replace each other in any order. Tagging is the owner's step:
`git tag -a v0.1.0 -m "bwf 0.1.0"` on the commit to release, then
`scripts/release.sh --arch all` on a clean tree.

The commit (full 40 hex
digits) is stamped into every program and shown in `--version` (first 12
digits). `SOURCE_DATE_EPOCH` is HEAD's commit time.

## 4. What it makes

All files below are in `dist/VERSION/`, with `OS-ARCH` in Go's names.

| File | What |
|---|---|
| `bwf-VERSION-src.tar.gz` | `git archive` of the commit: the exact input of every other file |
| `bwf-VERSION-OS-ARCH.tar.gz` (`.zip` for Windows) | `bwfd`, `bwf`, `bwf-tray` (Linux and Windows only), `LICENSE`, `README.md`, `THIRD_PARTY_LICENSES.txt`. No restic: bring 0.18.0 or newer |
| `bwf-rendezvous-VERSION-linux-ARCH.tar.gz` | the meeting point binary and its notices |
| `images/bwf-VERSION-linux-ARCH.docker.tar`, `images/bwf-VERSION.oci.tar` | the server image, per architecture and as one multi-architecture index |
| `images/bwf-rendezvous-...` | the same for the meeting point image |
| `bwf_DEBVERSION_ARCH.deb`, `bwf-RPMVERSION-1.ARCH.rpm` | one package per format and architecture, holding the server's system service, the client's user unit, the CLI, the tray and restic |
| `bwf-VERSION-windows-amd64-user.msi` | the Windows user installer: per-user, no administrator rights, the tray starts `bwfd` (unsigned; `packaging/windows/bwf-user.wxs`) |
| `bwf-VERSION-windows-amd64-system.msi` | the Windows system installer: for all users, needs an administrator, runs `bwfd` as the Windows service `bwfd` and opens its UDP port in the firewall (unsigned; `packaging/windows/bwf-system.wxs`, contracts §35) |
| `macos/bwf-VERSION-macos-inputs.tar.gz` | everything a Mac needs to build the macOS package, except the tray |
| `SHA256SUMS` | `sha256sum` format, over every file above |
| `BUILDINFO.txt` | VERSION, commit, `SOURCE_DATE_EPOCH`, each base image with its digest, each tool's version as reported inside its container, the restic version and checksums, and the result of the reproducibility check |

Verify a copy of the directory with `sha256sum -c SHA256SUMS` in it. The
names in the list are paths inside the directory (`images/...`,
`macos/...`). A GitHub Release holds every file under its base name, so
`scripts/publish-release.sh` publishes the list with base names
(`scripts/flat-sums.sh`): beside files downloaded from a release, use
`sha256sum -c --ignore-missing SHA256SUMS`.

### Why the Go build runs in a container

The host's own Go may be a distribution variant that stamps a different
toolchain string into the binaries. The release builds in a pinned
`golang` image with `GOTOOLCHAIN=local`, so the toolchain is the same
for everyone. The build command per program is:

```
CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags "-s -w -buildid= -X github.com/backupwithfriends/bwf/internal/version.Version=VERSION -X github.com/backupwithfriends/bwf/internal/version.Commit=COMMIT" ./cmd/NAME
```

(`bwf-tray` for Windows adds `-H=windowsgui` so that it opens no console
window.) The input is the `git archive` of HEAD, never the working
tree.

### restic

Every package, the image and the installers bundle restic **0.18.1**
from the official release files. The expected SHA-256 of each file is in
`packaging/restic/restic-0.18.1.sha256`; the script checks the download
against it and stops on a mismatch. It never trusts a downloaded checksum
list. To update restic: change the version and the checksum file (take
them from the release's signed `SHA256SUMS`, verified with the project's
release key), run the restic tests of the gate with the new version, and
record the decision in `DECISIONS.md`. Versions after 0.18 change exit
codes that bwf reads and have not been verified. restic publishes no
Windows arm64 binary, so there is no Windows arm64 installer.

### Host names and paths in the output

The script searches every produced file for your home directory, user
name (`$USER` and `id -un`), the repository's path, the full host name,
each domain suffix of it (for `pc.lan.example.org`: `lan.example.org`
and `example.org`), each domain label of five or more characters that
is not a generic one such as `lan` or `local`, and the short host name
when it has eight or more characters (a shorter one is too often an
ordinary word that every program contains), without regard to case, and
fails on a match. It looks inside what it can unpack: the archives, the
`.deb` and `.rpm` contents, the MSI's cabinet (with `msiextract` in the
pinned Fedora container), and every layer of the `docker.tar` and
`.oci.tar` images. Each unpacked artifact must contain the build's
commit, which every program carries, so a scan that saw no program
fails too. If it fails on yours, a build input contains the value; do
not "fix" it by shortening the search.

## 5. Pinned images and tools

Each base image is named with its multi-architecture index digest in
`scripts/release.sh`, and each is recorded in `DECISIONS.md` with its
licence:

| Use | Image | Tools used inside |
|---|---|---|
| Go builds, notices, archives | `golang:1.27.4-trixie` | Go 1.27.4 |
| the shipped image's base | `gcr.io/distroless/static-debian13:nonroot` | none (no shell) |
| `.deb` build and lint | `debian:trixie-slim` | `dpkg-deb`, `lintian` |
| `.rpm` build and lint, MSI | `fedora:45` | `rpmbuild`, `rpmlint`, `wixl` (msitools) |

The digest pins the image, not the package repository inside it. The
script checks each tool's version after installing it and stops with
"TOOL is X, pinned Y" when a repository moved on.

**To update a pin:** read the new digest (`skopeo inspect --raw
docker://IMAGE:TAG | sha256sum`, or the registry's page), change it and the
tool versions in `scripts/release.sh`, run the full release with lint,
read every new lint message, and update the `DECISIONS.md` line.

The `tools/` directory is a separate Go module that uses only the standard
library. It holds the archive writer and the third-party licence
collector, so that archives are the same bytes on Linux and macOS. It is
never imported by the product. The licence collector holds a table of
every module that is linked into a program with its licence; a module
that is not in the table fails the release with its name, so that a new
dependency is reviewed before it ships.

## 6. Reproducibility

`scripts/release.sh --verify-reproducible` runs a second build of
`source`, `binaries` and `archives`, plus `images`, `deb`, `rpm` and
`msi` when the first build made them, into a temporary directory, and
compares every file byte for byte. The second build compiles every
program again with an empty Go build cache of its own (a directory
under the work directory, removed afterwards), not the kept
`bwf-rel-gocache` volume; the module cache is shared, since `go.sum`
checks it. A difference in the source archive or
the program archives fails the release and names the file. This holds
with the same pinned toolchain, the same commit and the same `VERSION`
(it is in the file `BUILDINFO.txt`); a different Go version gives
different binaries.

To compare two builds yourself: build twice (or on two machines), then
`cd dist/VERSION && sha256sum -c SHA256SUMS` against the other
`SHA256SUMS`, or `diff` the two files. Differences in `.deb`, `.rpm`, the
images and the MSI are reported in `BUILDINFO.txt` and the summary but do
not fail the release: they are built best-effort reproducible (the
packages and images use `SOURCE_DATE_EPOCH`). When M8 was built, the
`.deb`, the `.rpm` and the per-architecture `docker.tar` images came out
bit-identical too; the MSI (wixl writes the build time into it) and the
two multi-architecture `.oci.tar` files did not. `BUILDINFO.txt` records
the outcome of each build.

## 7. Packages: lint, tests, and what they contain

- `.deb`: built with `dpkg-deb` in the Debian container, linted with
  `lintian --fail-on error,warning`. `.rpm`: built with `rpmbuild` in
  the Fedora container (no compiling inside it: the spec copies the
  already built programs), linted with `rpmlint --strict`. A release
  has zero lint errors and zero warnings: every remaining finding is
  listed with its reason in `packaging/deb/lintian-overrides` and
  `packaging/rpm/rpmlint.toml`. They are: statically linked programs
  (and, for rpmlint, programs that are not PIE: a static Go program and
  the upstream restic binary); no manual pages; the Debian maintainer
  scripts calling `systemctl` directly (guarded, never enabling the
  unit); and, for rpmlint, the command names `sudo` and `systemctl` in
  the package description, which its spelling dictionary lacks. The
  lint output of a build is kept in `BUILDINFO.txt`.
- The maintainer scripts are plain POSIX `sh`, a few lines each. They
  never enable or start a service at install; they stop it on removal and
  never delete `/var/lib/bwf`, the account or the group.
- **The container tests.** `scripts/test.sh container` builds the server and
  meeting point images, installs the `.deb` and the `.rpm` in systemd
  containers, and runs the plan's acceptance test: two servers and a
  meeting point on a podman network follow the user guide's own commands,
  back up, check that the other server holds only ciphertext, and restore
  byte for byte. It needs podman and network access and is not part of
  `scripts/test.sh full`. See `docs/dev/testing.md`.
- The hardening score of the server unit (`systemd-analyze security
  bwfd.service`), logged by the package test, was 1.9 ("OK") on
  Debian 13 and Fedora 45 when M8 was built.

## 8. macOS

macOS programs need a Mac for two reasons: the tray uses system libraries
(cgo) and the installer tools (`pkgbuild`, `productbuild`, `lipo`,
`iconutil`, `codesign`, `notarytool`) exist only there. `bwfd` and `bwf`
are cross-built here as everywhere.

1. On a Linux machine: `scripts/release.sh --only source,binaries,macos`.
   It writes `macos/bwf-VERSION-macos-inputs.tar.gz`: `bwfd`, `bwf` for
   both architectures, the verified restic binaries and the scripts of
   `packaging/macos`.
2. On the Mac, with the Xcode command line tools (`xcode-select
   --install`) and **Go 1.27.4** (the script refuses another version),
   unpack that tarball and run `packaging/macos/build-pkg.sh`. It builds
   `bwf-tray` for arm64 and amd64 with cgo and joins them (`lipo`),
   makes `bwf.app` (a menu bar app with no Dock icon), signs it (below),
   and writes two packages (contracts §35.1):
   - `bwf-VERSION-macos-user.pkg`, the per-user install (formerly
     `bwf-VERSION-macos.pkg`): `bwf.app` holds the tray, `bwfd`, `bwf`
     and restic; the tray starts the user's own `bwfd`.
   - `bwf-VERSION-macos-system.pkg`, the system install for a server or
     a Mac shared by several people: `bwfd` runs as a LaunchDaemon
     (`/Library/LaunchDaemons/com.backupwithfriends.bwfd.plist`, as root
     by default) from
     `/Library/PrivilegedHelperTools/com.backupwithfriends.bwf/`, where
     restic and the uninstaller are too; `bwf.app` holds the tray and
     `bwf`, and the tray starts at every account's login
     (`/Library/LaunchAgents`).
3. The user package's postinstall step writes the tray's LaunchAgent for
   the user who installs, so the tray (and with it `bwfd`) starts at
   login. On an upgrade it first stops the old tray and the `bwfd` that
   tray started. `packaging/macos/uninstall.sh` (also in the app, under
   `Contents/Resources`) stops the user's tray and `bwfd`, removes the
   app, the symlinks and the agent, and keeps the data in
   `~/Library/Application Support/bwf`.
4. The system package's preinstall refuses to install over a user
   install (and the user package's over a system install) and stops an
   old `bwfd`; postinstall makes the data and log directories, writes
   and loads the LaunchDaemon (keeping the account `bwf service account`
   chose), allows `bwfd` in the application firewall and starts the tray
   for the user at the console. `sudo sh
   /Library/PrivilegedHelperTools/com.backupwithfriends.bwf/uninstall.sh`
   removes it all and keeps `/Library/Application Support/bwf` and the
   logs in `/Library/Logs/bwf`.

Release builds of the macOS packages need a Mac: `scripts/release.sh`
does not build them; `scripts/release-macos.sh` does it on one, below. CI's `macos-service` job builds both on a GitHub
macOS runner from the checkout (`test/macsvc/inputs.sh` lays it out as
the inputs tarball) and installs and checks the system package there
(`test/macsvc/macos-service.sh`). Both were also built, installed and
used on macOS 26 on an Intel Mac (a virtual machine; DECISIONS.md,
2026-12-12). Every step in the scripts is commented.

**The Mac step of a release.** From the Linux machine, after
`scripts/release.sh`:

```
scripts/release-macos.sh [--port N] BUILD-ACCOUNT@MAC dist/VERSION
```

It copies the inputs tarball to the Mac's build account over ssh, runs
`build-pkg.sh` there with the project's signing keychain unlocked (and
locks it again), checks that both apps are signed by the certificate in
`packaging/macos/bwf-code-signing.pem` and that the packages hold none
of the Mac's names, copies the packages into `dist/VERSION/macos/`, and
rewrites `SHA256SUMS` and the end of `BUILDINFO.txt`. Nothing is
uploaded. The build account is a standard (not administrator) account
that holds the signing keychain (section 9); nobody has to be logged in
at the Mac's screen. `--cert PEM` tries the step with another
certificate and leaves `dist/` alone.

**Signing `bwf.app`.** `build-pkg.sh` signs the app with the identity
named in `BWF_MACOS_SIGN_IDENTITY` (a name or a SHA-1 fingerprint);
`release-macos.sh` passes the project's certificate by fingerprint.
Named by fingerprint, `codesign` needs the certificate in a keychain it
may use, not trusted. (In an ordinary login keychain it asks once to use
the key, and over ssh it failed with `errSecInternalComponent`; the
keychain `make-signing-cert.sh` makes avoids both.) Without the
variable the app is signed ad-hoc, which needs no key: it works, but
macOS forgets the user's answers about folders at each update. A fully
unsigned app cannot reach a server on the local network at all (macOS
refuses it even after the user allows it). The packages themselves are
not signed, and the system package's `bwfd` and restic are left as
built (the Go linker's own ad-hoc signature on Apple silicon, none on
Intel).

## 9. Signing and notarisation (for the owner)

The release is **not signed by Apple or Microsoft**. Everything below
needs accounts and keys that do not exist yet, except the project's own
macOS certificate, and is done by hand, once, on the owner's machine.

**Where keys must never be:** not in the repository, not in a
Containerfile or build argument, not in an image layer, not in a log or a
CI variable that is printed, not on the machine that runs the release
script unless you are signing (one exception for now: the backup of the
macOS key below, until it is moved somewhere safe). Use a hardware token or the operating
system's key store where you can. Sign the *finished* files from
`dist/VERSION/`, then regenerate `SHA256SUMS` over the signed files
(a signature changes a file's checksum) and sign `SHA256SUMS` itself.

### macOS: the project's own certificate (now)

Made once (2026-12-12), in the build account of the Mac that builds the
packages, with `sh packaging/macos/make-signing-cert.sh`: "Backup With
Friends code signing", self-signed, RSA 3072, valid for 20 years, SHA-1
`82B394CC273D8802262E057143FB8BA8E9BE88E5`. The certificate is
`packaging/macos/bwf-code-signing.pem`. The script needs no dialog and
no typed password: it writes `~/.bwf-signing/` (the `.p12`, its random
passphrase, the certificate, and the random password of the keychain)
and a keychain of its own, `bwf-signing.keychain-db`, that `codesign`
may use without asking. Nothing trusts the certificate, and users never
install it.

Where the key is, and nowhere else:

- that keychain and `~/.bwf-signing/` in the build account on the Mac;
- a copy of the `.p12` and its passphrase on the owner's Linux machine,
  outside the repository, to be kept somewhere safe off both machines
  as well (a backup);
- the repository's Actions secrets `BWF_MACOS_SIGN_P12` (the `.p12`,
  base64) and `BWF_MACOS_SIGN_P12_PASSPHRASE`, for a future release job
  on a macOS runner. A secret cannot be read back, so it is not a
  backup. They are repository secrets because environments need a paid
  plan while the repository is private; once it is public, move them to
  an environment that only release tags can use, with the owner as
  reviewer.

Whoever has the key can make an app that macOS treats as bwf, with the
permissions users gave bwf. Keep using the same one: a new certificate
makes every user answer macOS's questions again. A `.p12` from macOS's
LibreSSL needs `-legacy` to be read by OpenSSL 3. The script's comments
say how to put it on another Mac.

Gatekeeper does not trust it (only Apple's certificates count), so users
still confirm opening the installer. A Developer ID signature (below)
replaces it.

### macOS (Apple Developer ID, a Mac)

`packaging/macos/sign-and-notarize.sh` holds the commands, each commented,
with placeholders `DEVELOPER_ID_APP`, `DEVELOPER_ID_INSTALLER` and
`NOTARY_PROFILE`. In order: `codesign --force --options runtime
--timestamp --sign "$DEVELOPER_ID_APP"` on restic, `bwfd`, `bwf`,
`bwf-tray` and then the app, inside out and without `--deep` (for the
system package `bwfd` and restic in the helper directory);
`codesign --verify --strict`; `productsign --sign "$DEVELOPER_ID_INSTALLER"`
on each package; `xcrun notarytool submit --keychain-profile
"$NOTARY_PROFILE" --wait`; `xcrun stapler staple`; and
`spctl -a -vv -t install` to check. The hardened runtime needs no
entitlements for bwf. Re-signing the bundled restic is allowed by its
licence. Create the `notarytool` profile once with `xcrun notarytool
store-credentials`.

### Windows (Authenticode)

Sign the programs and then the installer. Programs inside an MSI keep
their own signature status, so sign them first and build the MSI from the
signed files:

1. Build the programs (`--only binaries`), sign `bwfd.exe`, `bwf.exe`
   and `bwf-tray.exe`, build the MSI from them, then sign the MSI. The
   bundled `restic.exe` carries the restic project's checksum; leave it as
   it is unless you decide to sign it too, in which case the pinned
   checksum no longer matches that file and the script's check must be
   adapted.
2. With `signtool` on Windows, or `osslsigncode` on Linux (for example in
   a container; the key stays outside the image and is mounted only while
   signing):

   ```
   osslsigncode sign -certs CERT.pem -key KEY.pem -n "Backup With Friends" -t TIMESTAMP_URL -h sha256 -in bwf.msi -out bwf-signed.msi
   osslsigncode verify bwf-signed.msi
   ```

   A code-signing certificate from a recognised authority is required;
   SmartScreen builds its reputation per certificate over time. Always
   give a timestamp server (`TIMESTAMP_URL`, from your certificate
   authority) so the signature outlives the certificate.

### Linux packages

- `.rpm`: `rpm --addsign bwf-*.rpm` with a key in your GPG keyring
  (`%_gpg_name` set), and publish the public key; `rpm -K` verifies.
- `.deb`: `debsigs --sign=origin -k KEYID bwf_*.deb`, or sign a package
  repository's `Release` file when one exists. A signed repository, not
  signed files, is how people normally verify Debian packages; there is
  none yet.
- Always publish a signed `SHA256SUMS` too: `gpg --detach-sign --armor
  SHA256SUMS`.

### Images

When images are published to a registry, sign them there (for example
with `cosign sign --key KEY IMAGE@DIGEST`, or the registry's own
signing), by digest, not by tag. The files `images/*.tar` are
for local loading and carry no signature.

### Checks after signing

Install each signed file on a clean machine (macOS: with Gatekeeper on;
Windows: with SmartScreen on), run `bwfd --version`, and compare the
printed commit with `BUILDINFO.txt`.
