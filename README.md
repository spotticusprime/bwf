# Backup With Friends (bwf)

Your clients back up to your server; your server keeps a copy at a
friend's server.

Two people who know each other each run an always-on computer, their
home **server** (a NAS, a Raspberry Pi, a small PC). bwf connects the two
servers with an encrypted tunnel and makes each server keep the other's
backups: the two people are **friends**. Your files are encrypted on your
own server before they leave it, so your friend stores ciphertext only.
Your laptops and desktops are **clients**: they back up to your server,
and your server copies those backups to your friends too.

bwf runs the backups for you (with [restic](https://restic.net/), which is
bundled), keeps them on your server, copies them to the friends you
choose, holds what you delete for a while on their side, and prints a
recovery sheet so that a lost server can be rebuilt from a friend's copy.
It has no accounts and no service that sees your data: a small public
**meeting point** only helps two servers find each other, and you can run
your own.

It is free software, MIT-licensed. **Download** the installers, packages
and archives from the [releases page](https://github.com/BackupWithFriends/bwf/releases/latest);
the server image is `ghcr.io/backupwithfriends/bwf`. Check the files you
downloaded with `sha256sum -c --ignore-missing SHA256SUMS`: it prints a
line for each file it checked. You can also build every file yourself (see
[docs/building.md](docs/building.md)).

## The parts

| Program | What it is |
|---|---|
| `bwfd` | the daemon: the tunnel, storage for friends, backups, the web UI. A **server** runs it as a service; a **client** runs it for one person |
| `bwf` | the command line, and the way to manage `bwfd` |
| `bwf-tray` | the system tray icon: status, "Back up now", "Open bwf" |
| `bwf-rendezvous` | the meeting point, for people who run their own |

`bwfd` and `bwf` are plain Go programs with no C code (`CGO_ENABLED=0`).

## Three ways to run a server

1. **Docker** (amd64 or arm64): one image, one volume at `/data`, restic
   inside, runs as a non-root user. Recommended with `--network host` on
   Linux. See [the user guide, section 2](docs/user-guide.md#2-a-server-with-docker).
   On a NAS (Unraid, TrueNAS SCALE, Synology, or any Docker Compose host):
   [docs/nas.md](docs/nas.md), with a Compose file and an Unraid template
   in `deploy/`.
2. **A `.deb` or `.rpm` package** (Debian, Ubuntu, Fedora and relatives):
   a systemd service under its own account `bwf`, data in `/var/lib/bwf`,
   and a group `bwf` whose members manage the server without `sudo`. See
   [the user guide, section 3](docs/user-guide.md#3-a-server-with-a-deb-or-rpm-package).
3. **By hand** from the static archive: unpack `bwfd` and `bwf`, install
   restic 0.18.0 or newer, and start `bwfd --mode server`. `bwfd --help` lists
   the settings.

## A client

A client (a laptop or desktop) runs `bwfd` in client mode, as the
logged-in person, and backs up that person's folders to the home server.
Linux packages start it with a systemd user service; on Windows and macOS
the tray starts it. To add one, run `bwf client add "Alex's laptop"` on
the server and paste the connection code it shows into the client's tray
("Connect to a server…") within 24 hours; the client joins at once, and
the server tells you that it did. See [the user guide, section
4](docs/user-guide.md#4-a-client) and
[docs/clients.md](docs/clients.md).

## The first backup in short

```
docker load -i bwf-VERSION-linux-ARCH.docker.tar
docker run -d --name bwf --network host -v bwf-data:/data -v /srv/photos:/srv/photos:ro IMAGE
docker exec bwf bwf invite --quota 10G
```

then your friend runs `docker exec -i bwf bwf accept --quota 10G` and
pastes the invite; you compare six words by phone; and

```
docker exec bwf bwf set create --label Photos --source /srv/photos --to FRIEND
docker exec bwf bwf set run Photos
```

The [user guide](docs/user-guide.md) has every step, including the
recovery sheet and restoring, and what to do when something does not
connect.

## Documentation

- [docs/user-guide.md](docs/user-guide.md): install, pair, back up,
  restore, recover, troubleshoot.
- [docs/guides/README.md](docs/guides/README.md): one task per page, step
  by step with pictures of the web pages and real terminal examples; and
  the same tasks written for AI agents and scripts.
- [docs/clients.md](docs/clients.md): clients, the tray, lost clients.
- [docs/self-hosting.md](docs/self-hosting.md): run your own meeting point
  (binary or Docker).
- [docs/threat-model.md](docs/threat-model.md): who can do what, and what
  is not protected.
- [docs/protocol.md](docs/protocol.md): the pairing, tunnel and storage
  protocol, for audit or a compatible implementation.
- [docs/building.md](docs/building.md): reproducible builds, packages,
  signing.

The `.deb` and `.rpm` packages carry this file, the user guide and
`clients.md` in `/usr/share/doc/bwf/`, and the archives carry this file;
the other documents above are in the source archive
(`bwf-VERSION-src.tar.gz`) and the repository.

Developer documents are in `docs/dev/` (`contracts.md` holds the design
decisions section by section; `testing.md` the test routine).

## Licence

MIT, see [LICENSE](LICENSE). Release files carry the licences of the
libraries inside them in `THIRD_PARTY_LICENSES.txt`, and restic's own
(BSD-2-Clause) where restic is bundled.
