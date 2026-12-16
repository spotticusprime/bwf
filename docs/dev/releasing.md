# Releasing bwf

The steps from a finished tree to files people can download. The owner does
them; nothing here is run by the build or by CI. `docs/building.md` explains
what `scripts/release.sh` makes and why (sections 2 to 9, which this page
does not repeat); this page is the order of work and what is still open.

Decided: the first release tag is `v0.1.0` (DECISIONS.md, "Owner decisions
after M8"); signing waits until the owner has the accounts; M8 itself
publishes nothing.

## 1. Before the tag

1. On the commit to release, the full gate passes: `scripts/test.sh full`
   (gofmt, vet for Linux, Windows and macOS, `go mod tidy -diff`, shellcheck,
   the release builds, `-race` on every package, then netsim). The container
   tests (`scripts/test.sh container`) pass: they build the packages with
   `scripts/release.sh` and run the user guide's commands on two servers and
   a meeting point.
2. `CHANGELOG.md`: change `[0.1.0] - not yet released` to the date, and add a
   fresh `[Unreleased]` section above it.
3. Merge the branch `release-0.1.0` (`git merge release-0.1.0`): it holds
   the release text, ready since 2026-12-12: the README and the user guide
   point at the GitHub releases page and the image
   `ghcr.io/backupwithfriends/bwf`, and the site gets its download section
   (section 6, with the GitHub address) and a "Where it stands" list that
   says 0.1.0 is out. Check the site's file names against `ls dist/0.1.0`.
4. The working tree is clean (`git status`): the script builds from the git
   tree of HEAD and says `.dirty` otherwise.
5. Check whether upstream wireguard-go has fixed the netstack shutdown race
   yet. If it has, go back to upstream before tagging: see "Patched
   dependencies" below.
6. Windows and macOS CI pass on the commit to release. A change to shared
   code does not start them (DECISIONS.md, "Owner decision: CI only for
   the work being tested (2026-12-10)"), so start both by hand on the
   branch that holds the commit, and wait for both to be green, the
   `windows-service` and `macos-service` jobs included (informational on
   a branch, required on a tag):

   ```sh
   gh workflow run windows.yml --ref main
   gh workflow run macos.yml --ref main
   gh run list --workflow windows.yml --limit 1
   gh run list --workflow macos.yml --limit 1
   gh run view RUN_ID
   ```

   Read each job's result with `gh run view`, not the run's: the service
   jobs have `continue-on-error`, so a run whose service job failed still
   ends "success". Check that the runs' commit is the one to release. The tag starts all
   three workflows again when it is pushed (path filters do not apply to
   tags); those runs must pass too, and on a tag the service jobs are
   required: a failed one fails its run (owner decision 2026-12-11).

## 2. Tag

```sh
git tag -a v0.1.0 -m "bwf 0.1.0"
```

Tag the commit to release, and no other. The script refuses a `v0.0.X` tag
(development MSIs are `0.0.N`; a `0.0.X` release would not replace them) and
refuses to build a tagged release from a dirty tree. Do not push the tag until
the files are built and checked (section 3): a tag that was pushed is hard to
take back.

## 3. Build

On a Linux machine with podman (the images step needs podman), network
access and a few gigabytes of disk:

```sh
scripts/release.sh --arch all --verify-reproducible
```

It builds into `dist/0.1.0/`: the source archive, the program archives for
six targets, the meeting point archives, the Docker and OCI images, the
`.deb` and `.rpm` packages (lintian and rpmlint run unless `--skip-lint`),
the MSI, the macOS inputs, `SHA256SUMS` and `BUILDINFO.txt`.
`--verify-reproducible` builds the source, binaries and archives (and the
images, packages and MSI that were asked for) a second time with empty
caches and compares them; `BUILDINFO.txt` records the result. The file list
is in `docs/building.md` section 4.

Check: `BUILDINFO.txt` says `result: ok`, the version is `0.1.0` and the
commit is the tag's; `cd dist/0.1.0 && sha256sum -c SHA256SUMS` passes.
Load one image and run `bwfd --version` and `bwf version`; install the
`.deb` or `.rpm` in a clean container or machine.

### The macOS packages (on the Mac VM)

From the same Linux machine, after `release.sh`:

```sh
scripts/release-macos.sh --port PORT bwfbuild@MAC dist/0.1.0
```

It builds `bwf-0.1.0-macos-user.pkg` and `bwf-0.1.0-macos-system.pkg`
over ssh in the build account of the owner's macOS VM, signs `bwf.app`
with the project's certificate (it refuses any other), checks the
packages for the Mac's names, copies them into `dist/0.1.0/macos/` and
rewrites `SHA256SUMS` (docs/building.md section 8). The packages
themselves are not Apple-signed (open item 3). Then install the user
package on the VM, and on an Apple silicon Mac if one is at hand (none
has run bwf yet).

### Windows

The two MSIs (the user installer and the system installer, contracts
§35.1) are built on Linux and are unsigned. Test them on a real Windows
computer (the site says testing on more Windows computers is part of 0.1.0);
the CI job windows-service (`windows.yml`) installs both MSIs on a
runner.

## 4. Checksums

`SHA256SUMS` made by the script covers every file in `dist/0.1.0/` at that
time. `release-macos.sh` remakes it after adding the macOS packages. Files replaced afterwards (any
signed file: a signature changes a file's checksum) need the file made
again, in the same format, with the same sort order:

```sh
cd dist/0.1.0
find . -type f ! -name SHA256SUMS ! -name BUILDINFO.txt | sed 's|^\./||' | LC_ALL=C sort | xargs sha256sum > SHA256SUMS
sha256sum -c SHA256SUMS
```

The names in it are paths inside `dist/0.1.0/` (`images/...`,
`macos/...`), which the check above needs. A GitHub Release holds every
file under its base name, so `publish-release.sh` (section 5) does not
upload this file as it is: it uploads the same list with base names,
made by `scripts/flat-sums.sh`, which stops if two files have the same
name. (0.1.0 was published with the paths in it: beside downloaded
files, `sha256sum -c --ignore-missing SHA256SUMS` passes over its nine
files from `images/` and `macos/`, the macOS packages among them.)

`SHA256SUMS` is the only integrity check there is today: see the
open items for signing it.

## 5. What to upload, and where

On GitHub (owner decision 2026-12-12): the files as a GitHub Release of the
tag, the two images also in the GitHub container registry. After the tag
is pushed (section 2), from the Linux machine:

```sh
scripts/publish-release.sh dist/0.1.0
```

It checks the directory (`BUILDINFO.txt` says `result: ok`, `SHA256SUMS`
matches and covers both macOS packages, the tag on GitHub is the commit
the files were built from) and makes a **draft** release `v0.1.0` with
every file and the `CHANGELOG.md` section as its text. Read the draft on
GitHub; publish it there or with `gh release edit v0.1.0 --draft=false`.
Then the images, which are public at once:

```sh
gh auth refresh -s write:packages   # once
scripts/publish-release.sh --images dist/0.1.0
```

With `--images` it does only that part, and only for a published release.
It copies `images/bwf-0.1.0.oci.tar` and `images/bwf-rendezvous-0.1.0.oci.tar`
(both architectures) to `ghcr.io/backupwithfriends/bwf` and
`ghcr.io/backupwithfriends/bwf-rendezvous` as `0.1.0` and `latest`. Make
both packages public in the organization's package settings the first
time (a new package starts private). The files:

| What | Files |
|---|---|
| Docker image | `images/bwf-0.1.0-linux-amd64.docker.tar`, `images/bwf-0.1.0-linux-arm64.docker.tar`, `images/bwf-0.1.0.oci.tar`; the same three for `bwf-rendezvous` |
| Debian, Ubuntu | `bwf_0.1.0_amd64.deb`, `bwf_0.1.0_arm64.deb` |
| Fedora | the two `.rpm` files |
| Windows | `bwf-0.1.0-windows-amd64-user.msi` (a laptop, one person), `bwf-0.1.0-windows-amd64-system.msi` (a server, or a computer shared by several people); an ARM64 archive exists as `.zip` |
| macOS | `bwf-0.1.0-macos-user.pkg` (a laptop, one person), `bwf-0.1.0-macos-system.pkg` (a server, or a Mac shared by several people); both built on a Mac |
| Program archives | `bwf-0.1.0-OS-ARCH.tar.gz` and `.zip` |
| Meeting point | `bwf-rendezvous-0.1.0-linux-ARCH.tar.gz`, the images |
| Source | `bwf-0.1.0-src.tar.gz` |
| Checks | `SHA256SUMS` (and its signature, if any), `BUILDINFO.txt` |

(Take the exact names from `ls dist/0.1.0`; the table is from
docs/building.md.) A release's files have flat names: `images/` and
`macos/` are not kept, and every name is unique already.

## 6. The site: download links

`deploy/site/index.html` has no downloads section yet: its navigation is
"How it works, Clients, Safety, Questions, Status", and it names the install
ways only in the "Run a server" step. A section to paste in after
`#status` (and a nav link `<a href="#download">Download</a>`), with
`BASE` replaced by `https://github.com/BackupWithFriends/bwf/releases/download/v0.1.0`, and the file names checked
against the release directory:

```html
<section id="download" class="wrap">
  <h2>Download</h2>
  <p>Version 0.1.0. Check each file against <a href="BASE/SHA256SUMS">SHA256SUMS</a>
  (<code>sha256sum -c --ignore-missing SHA256SUMS</code>).</p>
  <div class="grid">
    <div>
      <h3>A server</h3>
      <ul>
        <li>Docker (amd64, arm64): <a href="BASE/bwf-0.1.0.oci.tar">bwf-0.1.0.oci.tar</a></li>
        <li>Debian and Ubuntu: <a href="BASE/bwf_0.1.0_amd64.deb">amd64</a>, <a href="BASE/bwf_0.1.0_arm64.deb">arm64</a></li>
        <li>Fedora: the <code>.rpm</code> for <a href="BASE/RPM-AMD64">amd64</a>, <a href="BASE/RPM-ARM64">arm64</a></li>
        <li>Windows: <a href="BASE/bwf-0.1.0-windows-amd64-system.msi">bwf-0.1.0-windows-amd64-system.msi</a> (a Windows service)</li>
        <li>A single program: <a href="BASE/bwf-0.1.0-linux-amd64.tar.gz">Linux amd64</a>, <a href="BASE/bwf-0.1.0-linux-arm64.tar.gz">Linux arm64</a></li>
      </ul>
    </div>
    <div>
      <h3>A client</h3>
      <ul>
        <li>Windows: <a href="BASE/bwf-0.1.0-windows-amd64-user.msi">bwf-0.1.0-windows-amd64-user.msi</a> (just for you), or <a href="BASE/bwf-0.1.0-windows-amd64-system.msi">bwf-0.1.0-windows-amd64-system.msi</a> (for all users, a shared computer)</li>
        <li>macOS: <a href="BASE/bwf-0.1.0-macos-user.pkg">bwf-0.1.0-macos-user.pkg</a> (just for you), or <a href="BASE/bwf-0.1.0-macos-system.pkg">bwf-0.1.0-macos-system.pkg</a> (for all users, a shared Mac)</li>
        <li>Linux: the packages on the left; they start the client as a user service.</li>
      </ul>
    </div>
  </div>
  <p>The installers for Windows and macOS are not signed yet, so Windows and macOS will warn you before running them. <a href="BASE/bwf-0.1.0-src.tar.gz">Source code</a> and <a href="BASE/BUILDINFO.txt">build record</a>.</p>
</section>
```

Delete the sentence about the warnings once the files are signed, and update
the `#status` list. Another change set may be editing `deploy/site`; merge
this by hand.

## Patched dependencies

### wireguard-go `tun/netstack` (since 2026-12-10)

`internal/netstack` is a patched copy of wireguard-go's `tun/netstack`
package. It is a stopgap. Remove it and go back to the upstream package as
soon as upstream fixes the bug.

**The bug.** Upstream's `netTun.Close` closes the channel that `WriteNotify`
sends on. A packet sent while a tunnel closes can crash bwfd with "send on
closed channel". The race detector also reports it. The copy's only change
is that `Close` signals shutdown on a separate channel. `doc.go` in the
package explains this, and DECISIONS.md has the entry "WireGuard netstack
shutdown race is patched in-tree".

**Watch upstream.** Check before every release, and whenever the wireguard-go
pin is bumped:

- https://github.com/WireGuard/wireguard-go/pull/134 and
  https://github.com/WireGuard/wireguard-go/pull/85 (both open, and
  upstream's newest commit still the pinned one, as of 2026-12-12);
- the history of `tun/netstack/tun.go`:
  https://git.zx2c4.com/wireguard-go/log/tun/netstack/tun.go

Upstream is fixed when a commit after `b3bc704ef0ee` changes `Close` so that
it no longer closes a channel that `WriteNotify` (or whatever replaces it)
can still send on.

**Going back to upstream:**

1. Bump the pin to the fixed commit:
   `go get golang.zx2c4.com/wireguard@<commit>`, then `go mod tidy`. Keep
   `gvisor.dev/gvisor` at the version that commit's `go.mod` requires.
2. Check that the fix works: point `internal/netstack/close_test.go` at the
   upstream package and run it about 20 times, with and without `-race`.
   Without the fix it fails in about 8 of 10 runs. Every run must pass.
3. Change the imports of `github.com/backupwithfriends/bwf/internal/netstack`
   back to `golang.zx2c4.com/wireguard/tun/netstack`. Today these are
   `internal/tunnel/tunnel.go`, `internal/tunnel/source_test.go` and
   `test/e2e/hostile_peer_test.go`; grep for any others. Move
   `close_test.go` to `internal/tunnel` if you want to keep it, then delete
   `internal/netstack`.
4. `go mod tidy`. gVisor may go back to being an indirect requirement.
5. Run `scripts/test.sh full`, and the e2e suite under `-race` a few times.
   Grep the logs for `WriteNotify` and `send on closed channel`.
6. Add a DECISIONS.md entry saying the in-tree copy is gone, with the
   upstream commit. Remove this section and step 5 of "Before the tag".

## Open items for the owner

These are decisions, not instructions. Costs and rules are what was known
when this page was written; check each before deciding.

1. **Where the files are published.** *Decided (owner, 2026-12-12): on
   GitHub (section 5).*
2. **Windows code signing (Authenticode).** *Backlog (owner, 2026-12-11): releases ship unsigned until a certificate or signing service is arranged.* Unsigned MSIs show a SmartScreen
   warning ("Windows protected your PC") and, for a new file, may need "More
   info, Run anyway". Facts: a certificate from a recognised authority is
   needed; since 2023 the certificate authorities must keep the private key
   of a code signing certificate on hardware (a token or an HSM, or a cloud
   key service), so a plain `.pfx` file is no longer issued; an organisation
   validation certificate costs roughly a few hundred US dollars a year, an
   extended validation one more; SmartScreen's reputation builds slowly per
   certificate (an EV certificate no longer gives instant reputation).
   Cloud signing services exist (Microsoft's Azure Artifact Signing, once
   called Trusted Signing, at a monthly fee for eligible organisations and
   individuals in some countries; SignPath has a free programme for open
   source projects, with conditions). The steps are in `docs/building.md`
   section 9 (`signtool`, or `osslsigncode` on Linux).
3. **macOS Developer ID and notarisation.** *Backlog (owner, 2026-12-11): as item 2.* Unsigned packages are blocked by
   Gatekeeper ("cannot be opened because the developer cannot be verified");
   a user can open one through System Settings, Privacy and Security. Facts:
   a Developer ID certificate and notarisation need the Apple Developer
   Program, US$99 a year, as an individual or an organisation (an
   organisation needs a D-U-N-S number); notarisation is done with
   `xcrun notarytool` on a Mac. The commands are in
   `packaging/macos/sign-and-notarize.sh`.
4. **A signature on `SHA256SUMS`.** Today `scripts/release.sh` writes
   `SHA256SUMS` and does not sign it, and DECISIONS.md records no choice of
   tool. docs/building.md section 9 mentions `gpg --detach-sign --armor
   SHA256SUMS` and `cosign` for registry images. The options, none added to
   the project:
   - **minisign:** one small program, one public key line to publish
     (on the site and in the README), `minisign -Sm SHA256SUMS` makes
     `SHA256SUMS.minisig`, `minisign -Vm SHA256SUMS -P PUBLICKEY` checks it.
     Simple for users, no key servers.
   - **GPG:** `gpg --detach-sign --armor SHA256SUMS` makes `SHA256SUMS.asc`;
     users need gpg and the key's fingerprint from a source they trust;
     also the usual choice for signing `.rpm` and `.deb`.
   - **cosign:** `cosign sign-blob` with a key, or keyless through a CI
     identity (needs an identity provider and the public transparency log);
     the same tool signs registry images.

   In every case the key must stay off the machine that builds, the public
   key or fingerprint must be published somewhere the download place cannot
   change on its own (the README in the repository, the site), and the
   signature is made after the last change to `SHA256SUMS` (section 4).
5. **Signing the Linux packages and a package repository.** `rpm --addsign`
   and `debsigs` sign single files (docs/building.md section 9); a signed
   repository is how people normally install and update. None exists. The
   first release is files to download.
6. **Docker registry.** *Decided with item 1: the GitHub container
   registry, `VERSION` and `latest` (section 5).* Signing the images by
   digest stays open with item 4.
7. **Before the repository goes public:** move the repository secrets
   `BWF_MACOS_SIGN_P12` and `BWF_MACOS_SIGN_P12_PASSPHRASE` into an
   environment that only release tags can use, with the owner as reviewer
   (environments need a paid plan while the repository is private), and
   check that no workflow uses `pull_request_target`. Move the backup of
   the macOS signing key off the machine that builds (docs/building.md
   section 9).
