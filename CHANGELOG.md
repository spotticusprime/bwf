# Changelog

All notable changes to Backup With Friends (bwf) are listed here. The format
follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the
project uses [Semantic Versioning](https://semver.org/) (before 1.0, a
minor version may change things that a patch version would not).

## [Unreleased]

### Changed
- The Docker images carry `org.opencontainers.image.source`, the
  repository's address, so the GitHub container registry links them to it.

### Fixed
- **A file lost on your server is no longer deleted on your friends'
  servers.** After each daily retention, a server deleted on its friends
  every file they held that it no longer had, also when the retention
  had removed nothing: a file that a disk fault had taken from the local
  repository left the friend's copy as well (into the friend's delete
  hold, 30 days by default), and so did backups that only one friend
  still held after the server was recovered from another friend's older
  copy. A server now records what its own retention removes and deletes
  only that. Whatever else a friend holds is brought home instead, and
  until it is, nothing is deleted on that friend. (A `restic forget` or
  `prune` run by hand on a server's repository is not its retention:
  what it removed comes back from the friends.)
- The `.deb` packages are reproducible again: their `Installed-Size` came
  from the build machine's filesystem blocks, so a rebuild elsewhere
  differed in that field (the files inside were always identical).

## [0.1.0] - 2026-12-12

The first release. Downloads, with their checksums, are on the
[releases page](https://github.com/BackupWithFriends/bwf/releases); the
Docker image is `ghcr.io/backupwithfriends/bwf`. The installers are not
signed by Microsoft or Apple (see Known limits).

### Added

**Pairing and the connection between servers**
- A **server** makes an invite, a friend's server accepts it, and the two
  people compare six words by phone to be sure nobody got in between.
- An encrypted tunnel (userspace WireGuard) between the two servers.
  A small public **meeting point**
  (`bwf-rendezvous`) only helps two servers find each other; it sees no
  backups and no keys, and you can run your own.
- Two servers on the same network connect over that network.
- `bwf diagnose` and `bwf doctor`: checks of the meeting point, the network,
  restic, folders, the last backup and disk space, with what to do about each
  problem (`bwf doctor --fix` makes the safe fixes).

**Backups**
- Backup sets: what to back up, to which friends, when, and how long to keep
  it. Presets for photos, documents, the home folder and Docker volumes, and a
  standard or lean keep rule.
- Backups run with [restic](https://restic.net/), which is bundled. Everything
  is encrypted on your server before it leaves, so a friend stores ciphertext
  only. Your server keeps the copy and passes it to the friends you choose.
- Restore a file, a folder or a whole snapshot, from your own server or from a
  friend's copy.
- Quotas: each friend offers the other a share of disk space, with the free
  space and a suggested size shown when you offer.

**Safety**
- The **recovery sheet**: 42 words that rebuild a lost server from a friend's
  copy, with a check that you saved it. A new server can take over a friend
  relationship with a proof from the sheet.
- **Delete hold**: what you delete on a friend's server is held for a time
  (7 to 365 days, 30 by default), a freeze stops every deletion, and large
  deletions raise an alert. Ransomware cannot wipe the copy.
- Ending a friendship has a grace period with an undo; a lost or stolen
  server can be blocked; a friend's server can be replaced.
- Alerts by webhook or email: a friend that is unreachable, an old backup, a
  quota nearly full, a burst of deletions, a failed check.

**Clients (laptops and desktops)**
- A client backs up to your server, as the logged-in person, and the server
  passes the copy on to your friends. Connect it with a connection code from
  the server (valid 24 hours); the server tells you when a client joins.
- Folders are suggested for each computer; a client can be limited by a quota
  and a cap, and edited or removed from the server.
- The **tray icon** (`bwf-tray`): status, "Back up now", "Open bwf", the
  progress of a running backup, notifications when backups fail or stop, and
  "Restore files". On first run the tray's link lets you choose the password.

**The web page and the command line**
- A web page on every server (HTTPS, a password with Argon2id, rate limits,
  a setup wizard for the first run, a one-click sign-in link from the tray or
  `bwf web open`). On Linux and macOS the sign-in link works only in a
  browser of the account that asked for it. Let's Encrypt certificates are
  an option.
- `bwf setup`: the first-run wizard as an interview in the terminal, for
  people who work over SSH. Each step can be skipped, and a second run shows
  what is done.
- The `bwf` command line covers everything the web page does, with `--json`
  for scripts.
- Guides for people and for AI agents and scripts in `docs/guides`.

**Installing**
- Docker image (amd64, arm64), `.deb` and `.rpm` packages with a systemd
  service and a `bwf` group, and static archives for Linux, macOS and
  Windows.
- Windows: two installers. `bwf-VERSION-windows-amd64-user.msi` installs bwf
  for one person. `bwf-VERSION-windows-amd64-system.msi`, for a server or a
  computer shared by several people, runs `bwfd` as the Windows service
  `bwfd`, opens bwf's UDP port in the Windows firewall and starts the tray
  for every account; administrators use bwf fully, other accounts see the
  status only.
- macOS (13 Ventura or later): two packages. `bwf-VERSION-macos-user.pkg`
  installs bwf for one person. `bwf-VERSION-macos-system.pkg`, for a server
  or a shared Mac, runs `bwfd` as the LaunchDaemon
  `com.backupwithfriends.bwfd`, allows it in the application firewall and
  starts the tray for every account; administrators use bwf fully, other
  accounts see the status only. `bwf service account [NAME]` chooses the
  account `bwfd` runs as (root by default). `bwf.app` is signed with the
  project's own certificate, so macOS keeps the permissions you gave bwf
  (local network, Desktop, Documents, Photos) across updates.
- Each pair of installers refuses to install while it sees the other.
- Builds are reproducible: a pinned toolchain, checksums in `SHA256SUMS`, and
  a record in `BUILDINFO.txt`.

### Known limits
- The Windows installers are **not signed**, and the macOS packages are
  signed with the project's own certificate, not an Apple one: Windows
  SmartScreen and macOS Gatekeeper will warn. See `docs/building.md`,
  section 9.
- macOS 13 (Ventura) or later is needed.
- bwf has not run on an Apple silicon Mac yet (only on Intel).
- On Windows, the one-time sign-in link is not yet tied to the account
  that asked for it (it is on Linux and macOS).
- The checksums file is not signed yet.
- The sign-in link does not work for a server in Docker (the browser's
  connection does not come from inside the container); use the password.
