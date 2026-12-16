# User guide

Your clients back up to your server; your server keeps a copy at a
friend's server.

This guide takes a machine with nothing on it to a finished backup on a
friend's computer, and back. It covers a **server** (your home server: the
always-on computer that keeps your backups) with Docker or with a
`.deb`/`.rpm` package, and a **client** (a laptop or desktop that backs up
to your server). For the details of clients, see `clients.md`; for what
bwf does and does not protect against, see `threat-model.md`.

Step-by-step guides, one task per page with pictures of the web pages,
are in [`guides/README.md`](guides/README.md), with the same tasks for AI
agents and scripts. They are in the repository and the source archive;
the packages do not carry them.

Names used here are neutral: "Server A" is yours, "Server B" is your
friend's, "Alex's laptop" is a client of yours.

## Placeholders

The commands below are written to be copied. These words in them are
placeholders; replace them with your own value:

| Placeholder | Replace it with |
|---|---|
| `IMAGE` | the image name that `docker load` printed, for example `localhost/bwf:1.2.3`, or `ghcr.io/backupwithfriends/bwf:1.2.3` |
| `INVITE` | the invite string your friend's server made (the guide shows how to pass it) |
| `FRIEND` | the display name your friend's server has, as `bwf status` shows it |
| `/srv/photos` | the folder you want to back up (the path is the same inside and outside the container) |
| `YOUR-LOGIN` | your own account name on the server |
| `SERVER-ADDRESS` | the name or address of the server on your network |
| `VERSION`, `ARCH` | in a file name: the release version and `amd64` or `arm64` |

Everywhere `docker` appears you can type `podman`: the options are the
same.

## 1. Before you start

You need:

- **A friend** who runs bwf too. Backups go to their server, and theirs to
  yours. Each server offers the other some disk space (a quota).
- **An always-on computer** for your server: a NAS, a Raspberry Pi, a
  small PC. It needs a 64-bit Linux system (amd64 or arm64) and
  Docker, or a Debian, Ubuntu or Fedora-like system for the packages.
  Disk space: whatever you offer your friend, plus room for your own
  backups.
- **Ports.** UDP 41820 for the tunnel to your friend's server (the port can be
  changed). TCP 8420 for the web UI, on your home network only. Behind a
  home router you normally forward nothing: bwf uses the public
  meeting point service to find your friend's server and to punch through both
  routers. A forward of UDP 41820 to your server makes connecting faster and
  more reliable. If both homes are behind carrier-grade NAT with no IPv6,
  bwf cannot connect them and says so (`bwf diagnose`).
- **The meeting point.** By default servers use the public service
  `rv.backupwithfriends.com`. It only helps servers find each other; it
  cannot read your backups or your pairing messages (`threat-model.md`).
  You can run your own: `self-hosting.md`.
- **restic 0.18.0 or newer.** The image and the packages bring their own
  (0.18.1). If you install from a plain archive, you provide restic.

Download the files from the releases page,
<https://github.com/BackupWithFriends/bwf/releases/latest>. Every file is
listed with its SHA-256 in `SHA256SUMS` there; check the ones you
downloaded with `sha256sum -c --ignore-missing SHA256SUMS` before you use
them. The command prints `NAME: OK` for each file it checked: see that
every file you downloaded is among them, since a file it does not find in
the list is passed over without a word. (Release 0.1.0's `SHA256SUMS`
lists the macOS packages and the image archives with a folder in their
names, `macos/` and `images/`, so the command passes them over; for those
compare the output of `sha256sum FILE` with the file's line by eye.) Or
build the files yourself with `scripts/release.sh` (see `building.md`).

## 2. A server with Docker

### 2.1 Get the image

The release makes one image file per architecture. Load the one for your
machine:

```sh
docker load -i bwf-VERSION-linux-ARCH.docker.tar
```

`docker load` prints the image name (`localhost/bwf:VERSION`, with any `+`
in the version written as `-`). That is `IMAGE` in the rest of this guide.
Or let Docker fetch the image itself: `IMAGE` is then
`ghcr.io/backupwithfriends/bwf:VERSION`, for example
`ghcr.io/backupwithfriends/bwf:0.1.0`, and `docker run` downloads it.
The image is small: a minimal Debian-based base without a shell, `bwfd`,
`bwf`, and restic. It runs as user 65532, not as root.

### 2.2 Start the server

The server keeps everything in one volume, mounted at `/data`. Docker
creates the named volume `bwf-data` the first time you use it. Restores
go to a folder of your computer mounted at `/restore`; make it first,
owned by the container's user 65532 (on Docker Desktop for Mac or
Windows a folder of yours is enough, without `sudo`):

```sh
sudo install -d -o 65532 -g 65532 -m 0755 /srv/bwf-restore
```

**On Linux, use host networking.** The server then sees your real network
addresses, so your own clients at home connect to it directly:

```sh
docker run -d --name bwf --network host -e TZ=Europe/Berlin -v bwf-data:/data -v /srv/photos:/srv/photos:ro -v /srv/bwf-restore:/restore --restart unless-stopped IMAGE
```

**Anywhere else (Docker Desktop, or if you prefer), use bridge
networking** and publish the two ports:

```sh
docker run -d --name bwf -e TZ=Europe/Berlin -p 41820:41820/udp -p 8420:8420 -v bwf-data:/data -v /srv/photos:/srv/photos:ro -v /srv/bwf-restore:/restore --restart unless-stopped IMAGE
```

In bridge networking the server only knows the container's own addresses.
Friends elsewhere still find it through the meeting point, but your own
clients on your network need to be told your server's address on that
network. Tell it once your server is running (use your server's LAN address):

```sh
docker exec bwf bwf settings --local-endpoint 192.168.1.20:41820
```

That address is given to your own clients, and to a friend's server only
when it is on the same network as yours (below), never to friends
elsewhere.

**A friend's server on the same network as yours** (the same home, behind
the same router) connects over that network by itself. When the
meeting point sees both servers at the same public address, each server also
tells the other its LAN addresses, and they are tried first. Friends
elsewhere get only the address the meeting point sees (your router's public
address) and a manual endpoint if you set one. With bridge networking,
set `--local-endpoint` as above, or the server can only offer the
container's own address. If the two servers still do not connect (for
example one of them reaches the internet through a VPN, so the
meeting point sees two different addresses), one of the two servers sets its
LAN address as its manual endpoint, for example
`docker exec bwf bwf settings --manual-endpoint 192.168.1.20:41820`
(with the package: `bwf settings --manual-endpoint ...`). A server has one
manual endpoint and gives it to every friend; friends elsewhere cannot use
a LAN address, but they still find the server through the meeting point.

What the options do:

- `-e TZ=Europe/Berlin` sets the time zone for the schedule times. Change
  it to yours (a name from the tz database).
- `-v bwf-data:/data` is the server's state: its keys, the list of friends
  and sets, and the backups your friends send you. **Losing it loses the
  server.** Back up the volume's folder if you can; the recovery sheet
  (section 8) is what lets you rebuild after losing it.
- `-v /srv/photos:/srv/photos:ro` shows a folder of your computer to the
  server, read-only, so that it can back it up. Add one `-v` per folder.
  Mounting it read-only means the server cannot change your files.
- `-v /srv/bwf-restore:/restore` is where restored files appear on your
  computer (section 7). It is the only folder of yours the server may write.
- `--restart unless-stopped` starts the server again after a reboot.

Who reads your folders: the container runs as user 65532. If the files in
`/srv/photos` can be read by anyone (modes like 0644 and 0755), that is
enough. If only their owner may read them, start the container as that
owner, with `--user UID:GID` (the owner's numbers, see `id`), and make
sure the volume is writable by that user, for example with a folder you
own instead of a named volume: `-v /srv/bwf-data:/data` with `/srv/bwf-data`
owned by that user. Make `/srv/bwf-restore` that user's too. On a
system with SELinux (Fedora and relatives) add `,z` to a folder mount
(`-v /srv/photos:/srv/photos:ro,z`, `-v /srv/bwf-restore:/restore:z`) if
the server reports that it cannot read or write the folder.

The ports: UDP 41820 (the tunnel) and TCP 8420 (the web UI, HTTPS). With
bridge networking, `-p 41820:41820/udp -p 8420:8420` publishes them; with
host networking they are open on the host already.

Check that it runs:

```sh
docker exec bwf bwf status
```

### 2.3 Settings through environment variables

Pass these with `-e NAME=value`. A flag given to `bwfd` (the image's
entry point) beats a variable; a variable beats what is stored. They never
change what is stored, so removing the variable restores the stored
setting.

| Variable | Meaning | Default |
|---|---|---|
| `BWF_DATA` | the data directory | `/data` (preset by the image) |
| `TZ` | time zone for schedules and log times | UTC |
| `BWF_UDP_PORT` | UDP port of the tunnel; `0` = random | 41820 |
| `BWF_WEB` | web UI listen address, `host:port`, or `off` | `:8420` |
| `BWF_RENDEZVOUS` | meeting point: `host`, `host:port`, or an `http(s)://` URL | `rv.backupwithfriends.com` |
| `BWF_LOG_LEVEL` | `debug`, `info`, `warn` or `error` | `info` |
| `BWF_RESTIC` | full path of a restic you provide | the bundled restic |
| `BWF_FORWARDER_PORT` | first port for the local connections to friends' servers, 1024 to 65535 | 8431 |
| `BWF_ALERT_UNREACHABLE` | alert when a friend is unreachable this long (`3d`, `36h`; `0` = off) | 3d |
| `BWF_ALERT_SNAPSHOT_AGE` | alert when your last backup at a friend is this old | 7d |
| `BWF_ALERT_GRACE_LEAD` | days before an ended pairing's data is deleted that alerts start | 7 |
| `BWF_WEB_ACME`, `BWF_WEB_ACME_EMAIL`, `BWF_WEB_ACME_CHALLENGE` | a Let's Encrypt certificate for the web UI (a public DNS name for the server; see `bwf help`) | off |

`BWF_MODE`, `BWF_SOCKET` and `BWF_SOCKET_GROUP` exist but are for the
packages and clients; leave them alone in Docker. Alert addresses
(webhook, e-mail) are set with the alert flags of `bwf settings` (see
`bwf help`) or in the web UI, not with variables.

### 2.4 Open the web UI

The web UI is at `https://SERVER-ADDRESS:8420/`, where `SERVER-ADDRESS` is the
address of the computer that runs Docker (with host networking, or with
the published port). It uses HTTPS with a certificate the server made
itself, so your browser warns that it is not trusted. That is expected on
a home network. To be sure you are talking to your own server, compare the
browser's SHA-256 fingerprint for the certificate with the one the server
prints:

```sh
docker exec bwf bwf web
```

The first visit asks for a one-time **setup token** and then for an admin
password (at least 12 characters). The token is printed once in the log:

```sh
docker logs bwf
```

Look for the line "no admin password yet", which carries the token. If
you cannot find it, print the token again:

```sh
docker exec bwf bwf web token
```

The token stops working when the password is set. **A server in Docker never
offers the one-click sign-in link** (`bwf web open`, the tray's "Open
bwf"): the browser's connection does not come from inside the container.
Use the password.

You can do everything below in the web UI (it also has a setup wizard) or
with the commands. This guide uses commands because they are exact.

Working over SSH, with no browser at hand? `bwf setup` is the setup wizard
in the terminal (Docker: `docker exec -it bwf bwf setup`; `-it` gives it a
terminal): it asks for the server's name, the folders (with the presets and
their sizes), the recovery sheet's words, and a friend, one step at a time.
Enter skips a step, and running it again shows what is done. It needs a
terminal and refuses without one; scripts use the commands below.

### 2.5 Name the server

Your friend sees this name. Choose a name your friend will recognise:

```sh
docker exec bwf bwf settings --display-name "Server A"
```

### 2.6 Using `bwf` in the container

Every `bwf` command in this guide is run as `docker exec bwf bwf ...`. To
type less, make an alias in your shell: `alias bwf='docker exec -i bwf bwf'`.
To keep the guide exact, the commands below are written out in full.

### 2.7 Upgrading

Stop the container, load the new image, and start a container with the
same name and the **same volume**:

```sh
docker stop bwf
docker rm bwf
```

Then run the `docker run` command from section 2.2 with the new `IMAGE`.
The volume keeps the server's state. A new version may change the format of
the state file once; it first keeps a copy of the old file next to it
(`state.json.v9.bak` for a change from format 9), so going back is
possible by hand.

## 3. A server with a `.deb` or `.rpm` package

One package, `bwf`, serves both a server and a client. It holds `bwfd`,
`bwf`, `bwf-tray`, restic 0.18.1, the systemd units and the menu entry.
**Nothing is started or enabled when you install it.** It has no
dependency on your distribution's restic (which is older than 0.18.0 on
Debian 12 and Ubuntu 22.04 and 24.04).

### 3.1 Install

Debian, Ubuntu and relatives:

```sh
sudo apt install ./bwf_VERSION_ARCH.deb
```

Fedora, RHEL and relatives (`ARCH` is `x86_64` or `aarch64` here):

```sh
sudo dnf install ./bwf-VERSION-1.ARCH.rpm
```

The package is tested on Debian 13 and Fedora 45. Other releases should
work and have not been tried. The package creates a system account `bwf`
and a group `bwf`.

The package also installs tab completion for bash, zsh and fish: after
you open a new shell, `bwf se<Tab>` completes commands, subcommands and
flags (`bwf set create --<Tab>`). Without the package, or for PowerShell,
print the script yourself with `bwf completion bash|zsh|fish|powershell`:
`source <(bwf completion bash)` for one bash session, `bwf completion zsh >
"${fpath[1]}/_bwf"` for zsh, `bwf completion fish >
~/.config/fish/completions/bwf.fish` for fish, and `bwf completion
powershell | Out-String | Invoke-Expression` in your PowerShell profile.
The archives hold the same scripts in their `completion` folder. Names of
sets and friends are not completed.

### 3.2 Start the server service

```sh
sudo systemctl enable --now bwfd
```

`bwfd` now runs as the account `bwf` under the unit
`/usr/lib/systemd/system/bwfd.service`. It keeps its data in
`/var/lib/bwf` (mode 0700, readable only by `bwf`) and listens for local
commands on the socket `/run/bwf/bwfd.sock`.

### 3.3 Who may manage the server: the group `bwf`

The socket has mode 0660 and group `bwf`. **Members of the group `bwf`
are the server's administrators.** They can run `bwf` and `bwf-tray` without
`sudo`; they can read and change every setting, set the web password,
create backup sets and restore files. This is the same trust as the group
`docker` on a Docker host. Add only people you would give the server's
admin password to:

```sh
sudo usermod -aG bwf YOUR-LOGIN
```

Replace `YOUR-LOGIN` with your account name. Log out and in again
(group changes apply at login). Then, as yourself:

```sh
bwf status
```

`bwf` finds the server's socket on its own when you have no per-user `bwfd`
of your own. An account that is not in the group gets "permission denied
... ask its administrator to add you to the group bwf".

Do not run a per-user `bwfd` (section 4) on the same machine as the server
service: that setup is not supported, and the per-user one would win.

### 3.4 Open the web UI

The web UI listens on every address, TCP 8420, HTTPS with a certificate
the server made itself. On the server's own machine you can open it signed in,
without the password, as yourself (a member of `bwf`):

```sh
bwf web open
```

The link works once, for a minute, and only in a browser of the account
that asked for it. Add a page to open it there, for example
`bwf web open /settings`.

**The first time**, before the server has an admin password, `bwf web open`
(or "Open bwf" in the tray) on the server itself leads to a page where you
only choose the password. Or, from any computer, open
`https://SERVER-ADDRESS:8420/` and set the password with the setup token:

```sh
bwf web token
```

After that, from another computer, sign in with the admin password.

Compare the certificate fingerprint your browser shows with `bwf web`.

### 3.5 Firewall

Open UDP 41820 if you forward it from the router (optional), and TCP 8420
for your home network only. With `firewalld`:
`sudo firewall-cmd --permanent --add-port=41820/udp --add-port=8420/tcp`
and `sudo firewall-cmd --reload`. With `ufw`: `sudo ufw allow 41820/udp`
and `sudo ufw allow from 192.168.1.0/24 to any port 8420 proto tcp`
(your own network). Do not forward TCP 8420 from the internet.

A trusted browser certificate on port 443 (Let's Encrypt) needs your
router to forward public TCP 443 to the server's TCP 8420 and a public DNS
name for your server; see `bwf web acme` in the command help.

### 3.6 Which files the server can back up

The account `bwf` reads only what its permissions allow, like any other
user. **The package does not give it any extra power.** Choose one:

1. **Make the folders readable by `bwf`.** For example, with ACLs:

   ```sh
   sudo setfacl -R -m u:bwf:rX -m d:u:bwf:rX /srv/photos
   ```

   or give a group the folders already use to `bwf`:
   `sudo usermod -aG photos bwf`.

2. **A whole-system backup.** The package ships a systemd drop-in that
   lets `bwfd` and the restic it starts read every file on the machine,
   whatever its permissions:

   ```sh
   sudo systemctl edit bwfd
   ```

   and paste the contents of
   `/usr/share/doc/bwf/examples/bwfd-read-all.conf`
   (`AmbientCapabilities=CAP_DAC_READ_SEARCH` and
   `CapabilityBoundingSet=CAP_DAC_READ_SEARCH`), or copy that file to
   `/etc/systemd/system/bwfd.service.d/`, then
   `sudo systemctl restart bwfd`. **Read the warning:** after this, every
   member of the group `bwf` controls a program that can read every file
   on the machine (through a backup set over `/etc`, and a restore
   somewhere readable). Give the group only to people who may read
   everything.

The service cannot write to `/home`, `/root` or the system directories
(it has read-only access to `/home`), and has a private `/tmp`.

### 3.7 Restoring on a server

A restore writes files as the account `bwf`, so the target must be a
folder `bwf` may write, outside `/home` and outside `/tmp`. Make one for
the purpose, then move the files where you want them:

```sh
sudo install -d -o bwf -g bwf -m 0750 /srv/restore
bwf restore Photos --target /srv/restore/photos --wait
```

A restore target under `/home` fails with a read-only file system error;
one under `/tmp` would be invisible to you (the service has a private
`/tmp`).

### 3.8 Logs, upgrade, removal

- Logs: `sudo journalctl -u bwfd` (add `-f` to follow, `-b` for this boot).
  The log never contains your backup contents, passwords, invites or
  keys. The one exception is the one-time setup token, printed once while
  no admin password exists.
- Upgrade: install the new package the same way. A running `bwfd` service
  is restarted; a per-user `bwfd` keeps running the old program until its
  next start (`systemctl --user restart bwfd` as that user).
- Remove: `sudo apt remove bwf` or `sudo dnf remove bwf` stops and
  disables the service. **It never removes `/var/lib/bwf`** (your
  friends' backups are there), nor the account or the group. Delete the
  directory yourself when you are sure.

## 4. A client

A client backs up its owner's folders to the home server, and does not have
friends of its own. The full story, with the connection steps, the client's
own web page, lost clients and restores, is in `clients.md`. Here is how
to install it and how `bwfd` starts on each system.

On a client `bwfd` runs **as you, only for your files**, in "client
mode", with a socket only you can open. If two people share a computer,
each installs and connects separately, as two clients (see "A shared
computer" below).

### 4.1 Linux

Install the package as in section 3.1. Then, as yourself (not with
`sudo`):

```sh
systemctl --user enable --now bwfd
```

This starts a per-user `bwfd` in client mode now and at every login. It
works with or without a tray. It writes its log to your user journal
(`journalctl --user -u bwfd`). Do not enable the system service
(`systemctl enable bwfd`) on a client.

Start the tray from the menu ("bwf") or with `bwf-tray`. In the tray, tick
"Start at login" if you want the icon at login. The tray needs a desktop
that shows StatusNotifierItem icons (see `clients.md`). It also tells you
when the first backup is done, when backups fail or stop, and when the
server removes this computer; untick "Notifications" to turn that off.
Its "Stop bwf" runs `systemctl --user stop bwfd` for you, and "Start bwf" starts it
again; `bwfd` also starts again at your next login.

If `bwfd` does not start, `journalctl --user -u bwfd` says why; the usual
reason is that the data directory already belongs to a server ("this data
directory belongs to a server, not a client"). `bwfd` never turns a
server's data into a client's. The message says what the folder holds and what to do:
start `bwfd` without `--mode client` if this computer is that server, or stop
bwf, rename the folder (add `-server-old`) and start again for a new, empty
client folder (see Troubleshooting).

### 4.2 Windows

There are two installers. `bwf-VERSION-windows-amd64-user.msi` is the one
for a laptop that one person uses: it is described here. For a server, or
a client that covers every account of a shared computer, use
`bwf-VERSION-windows-amd64-system.msi` (section 4.2.1). Install one or the
other, not both: each refuses while it sees the other.

Run `bwf-VERSION-windows-amd64-user.msi`. It installs for your account only,
without administrator rights, into `%LocalAppData%\Programs\bwf\`
(`bwf.exe`, `bwfd.exe`, `bwf-tray.exe` and restic). The installer is
unsigned, so Windows SmartScreen says it is from an unknown publisher:
choose "More info", then "Run anyway", after you have checked the file's
checksum against `SHA256SUMS`.

The installer shows only a progress bar. When it is done it starts the
tray, and the first time it also opens bwf in your browser, where you
choose a password and then connect this laptop to your server. (Installed
silently, with `msiexec /qn`, it starts nothing.)

The installer ticks "Start at login" for you. At each login the tray
starts, and **the tray starts `bwfd`** (hidden, no window) if none is
running, and starts it again if it stops. Quitting the tray leaves `bwfd`
running until you log out. To stop `bwfd`, choose "Stop bwf" in the
tray's menu: it asks `bwfd` to stop, and ends it if it has not stopped
within 30 seconds. The tray then shows "bwf is stopped" and does not start
it again until you choose "Start bwf" (or log in again). `bwfd`'s log is
`%LocalAppData%\bwf\bwfd.log`. The installer adds its folder to your
`PATH`, so `bwf` works in a terminal opened after the install (in one
opened before, run it by its full path in
`%LocalAppData%\Programs\bwf\`). If you untick "Start at login" in the
tray's menu, `bwfd` runs only after you open the tray yourself ("bwf" in
the Start menu).

The package for Windows on Arm is not built; the amd64 program runs there
under Windows' own emulation.

**Upgrading.** Run the new `.msi`, best at a moment when the tray shows
no backup or restore running. The installer first closes the tray and
stops `bwfd` (as "Stop bwf" does; an older `bwfd` is ended at once), so
that Windows can replace the programs. It replaces the old version and
keeps your data and settings. `bwfd`'s state is always written safely, and
the next backup clears what an interrupted one left. When it is done it
starts the tray again, and the tray starts the new `bwfd`. (If the
installer says files are in use, choose "Stop bwf" and then "Quit tray" in
the tray's menu, and run it again.)
An installer of the same version replaces the installed one too; an
older version is refused ("A newer version of bwf is already
installed"): remove the newer one first.

**Removing.** Remove "bwf" in Settings, Apps, Installed apps. As when
upgrading, it first closes the tray and stops `bwfd`. It removes the
programs, the Start menu entry and the start-at-login entry. Your data
stays in
`%LocalAppData%\bwf`; delete that folder yourself if you want it gone,
after removing the client on your server (`bwf client revoke "Alex's laptop"`,
see `clients.md`).

#### 4.2.1 Windows: a server, or a computer shared by several people

`bwf-VERSION-windows-amd64-system.msi` installs bwf for all users. It
needs an administrator (Windows asks). It installs the programs into
`%ProgramFiles%\bwf\`, adds that folder to the system `PATH`, and runs
`bwfd` as the Windows service **bwfd** ("bwf (Backup With Friends)"),
which starts with the computer and runs when nobody is logged in, as the
LocalSystem account so that it can read the folders you choose. Its data
is `%ProgramData%\bwf` (only administrators and the service can read it)
and its log `%ProgramData%\bwf\logs\bwfd.log`. If `bwfd` stops with an
error, Windows starts it again after 10 seconds (twice), then every
minute. The installer also lets `bwfd.exe` receive UDP through the
Windows firewall (a rule named "bwf (bwfd)"); the web page's TCP port
stays closed to other computers unless you open it.

When the installer is done it starts the tray for you, and the first
time it opens bwf in your browser to choose a password. The tray starts
at login for every account, as a window onto the service. An administrator of the computer uses bwf fully, also without
"Run as administrator": the tray's "Stop bwf" and "Start bwf" stop and
start the service (Windows asks for an administrator's consent when the
tray runs without it), and `bwf` works in any terminal. Every other
account sees the status only: its tray shows how backups go and hides
the rest, and `bwf` answers "Only an administrator of this computer can
do this." to anything but `bwf status`.

**Server or client.** The first time an administrator opens bwf, after
choosing the password, bwf asks what this computer is for. A server
keeps backups: your friends', and those of your other computers. A
client backs up every account's Documents, Desktop and Pictures to a
server you already have: bwf then starts again as a client, whose page
opens on this computer only, so open it again from the tray and connect
it with a code from your server. In a terminal, `bwf setup` asks the same, and `bwf service
role client` makes a new server a client (`bwf service role` says which
it is). Only a new, empty server can become a client, and a client
never becomes a server again: to start over, remove bwf and
`%ProgramData%\bwf`.

Removing "bwf (all users)" in Settings,
Apps, Installed apps stops and removes the service and the firewall rule
and keeps `%ProgramData%\bwf`. To move from the user installer to this
one, remove the user install first, then install this one and restore
your client with the recovery sheet (`bwf recovery import`) or connect
it to your server again.

### 4.3 macOS

The release provides the pieces and scripts to build the installers on a
Mac (`packaging/macos/`, see `building.md`): `bwf-VERSION-macos-user.pkg`,
just for you (this section), and `bwf-VERSION-macos-system.pkg`, for a
server or a Mac shared by several people (4.3.1). bwf needs macOS 13
(Ventura) or later. The installers are
unsigned, so macOS asks you to confirm opening them (System Settings,
Privacy & Security, "Open Anyway"). The user installer installs `bwf.app` in `/Applications` and the commands
`bwf` and `bwfd` in `/usr/local/bin`, and starts the tray for the user who
installed it at each login. Other accounts on the Mac tick "Start at
login" in the tray's menu. As on Windows, **the tray starts `bwfd`**, and
`bwfd`'s log is `~/Library/Application Support/bwf/bwfd.log`. "Stop bwf"
in the tray's menu stops `bwfd` until you choose "Start bwf" (or log in
again), as on Windows.

**Upgrading.** Run the new installer. For the user logged in at the
screen it stops the running tray and `bwfd` and starts the new ones.
Another account that runs bwf at the same time keeps its old `bwfd` until
it logs out and in (or chooses "Stop bwf", then "Start bwf", in its
tray).

**Removing.** In a Terminal, as the user who used bwf:

```
sudo sh /Applications/bwf.app/Contents/Resources/uninstall.sh
```

It stops your tray and `bwfd`, removes `bwf.app`, the commands in
`/usr/local/bin` and the start-at-login entry. Your data stays in
`~/Library/Application Support/bwf`; delete that folder yourself if you
want it gone, after removing the client on your server.

**macOS asks first.** bwf needs your permission for a few things, and
macOS asks for each once, in a small window:

- "Allow "bwf" to find devices on local networks?" the first time bwf
  connects to a server in your home: choose **Allow**, or bwf cannot
  reach it. (Change it later in System Settings, Privacy & Security,
  Local Network.)
- "bwf would like to access files in your Desktop folder", then
  Documents, then your Photo Library (when Pictures is backed up), during
  the first backup: choose **Allow** (for Photos, **Allow Full Access**).
  That backup waits until you answer, so be at the Mac for it. If you
  chose Don't Allow, allow it later in System Settings, Privacy &
  Security, Files & Folders (or Photos).

An update keeps these answers. For other protected places (Mail,
Messages) give `bwf.app` Full Disk Access in System Settings, Privacy &
Security, Full Disk Access; that has not been tried yet.

#### 4.3.1 macOS: a server, or a Mac shared by several people

`bwf-VERSION-macos-system.pkg` installs bwf for all users. It needs an
administrator's password. `bwfd` runs as a LaunchDaemon
(`com.backupwithfriends.bwfd`), which starts with the Mac and runs when
nobody is logged in, as root so that it can read the folders you
choose. Its program is
`/Library/PrivilegedHelperTools/com.backupwithfriends.bwf/bwfd` (with
restic), its data `/Library/Application Support/bwf` (only the service
can read it) and its log `/Library/Logs/bwf/bwfd.log` (administrators
can read it). If `bwfd` stops with an error, macOS starts it again
after 10 seconds. The installer also allows `bwfd` in the application
firewall; the web page's TCP port stays closed to other computers
unless you open it. It refuses to install while bwf is installed just
for you (remove that first), and the user installer refuses while this
one is installed.

The tray starts at login for every account, as a window onto the
service. An administrator of the Mac (a member of the admin group) uses
bwf fully: the tray's "Stop bwf" and "Start bwf" stop and start the
service after asking for an administrator's password, and `bwf` works
in any Terminal. Every other account sees the status only: its tray
shows how backups go and hides the rest, and `bwf` answers "Only an
administrator of this computer can do this." to anything but `bwf
status`. From a Terminal an administrator can also stop it with `sudo
launchctl kill 15 system/com.backupwithfriends.bwfd` and start it with
`sudo launchctl kickstart system/com.backupwithfriends.bwfd`.

**Server or client.** As on Windows (above), the first time an
administrator opens bwf it asks whether this Mac is a server or a
client, and `bwf setup` and `bwf service role client` do the same from
a Terminal. A client backs up every account's Documents,
Desktop and Pictures once `bwfd` has Full Disk Access (below). `bwf
service role client` has been tried on a Mac; the web page's question
only on Windows.

**Full Disk Access.** As a LaunchDaemon, `bwfd` cannot read Documents,
Desktop, Pictures and other protected folders of any account until an
administrator allows it. Until then a backup leaves those folders out
with a warning ("operation not permitted"), and `bwf doctor` says that
`bwfd` does not have Full Disk Access. After that first refused backup
macOS lists `bwfd` in System Settings, Privacy & Security, Full Disk
Access: switch it on (macOS asks for an administrator's password). If it
is not listed: "+", then Shift-Command-G and
`/Library/PrivilegedHelperTools/com.backupwithfriends.bwf/bwfd`. The
next backup reads those folders; `bwfd` need not be restarted, and the
grant covers the restic it starts. No installer can do this for you.

**Another account for bwfd.** `sudo bwf service account NAME` runs
`bwfd` as the existing account NAME instead of root (it gives that
account the data and log folders and restarts `bwfd`); `sudo bwf
service account root` goes back. `bwf service account` prints the
current one. What that account cannot read, bwf cannot back up:
`bwf doctor` and each backup's warnings say so.

On Windows `bwfd` runs as LocalSystem, which can read every account's
folders and tell an administrator's `bwf` from anyone else's. Under any
other account it cannot, so `bwf` could only show the status: `bwf
doctor` warns about that, and `bwf service account LocalSystem`, in a
terminal started with "Run as administrator", moves `bwfd` back.

**Removing.**

```
sudo sh /Library/PrivilegedHelperTools/com.backupwithfriends.bwf/uninstall.sh
```

It stops and removes the LaunchDaemon, the firewall entry, every
account's tray and its start-at-login entry, `bwf.app` and the
programs. The data stays in `/Library/Application Support/bwf` and the
logs in `/Library/Logs/bwf`; delete them yourself if you want them gone.
To move from the user installer to this one, remove the user install
first, then install this one and restore your client with the recovery
sheet (`bwf recovery import`) or connect it to your server again.

### 4.4 Connecting to your server

On Server A: `bwf client add "Alex's laptop"` shows a connection code (`bwfdev1:…`)
and returns. The code works once, for 24 hours (`--expires 1h` for
less). On the client (Alex's laptop): choose "Connect to a server…" in
the tray and paste the code, or run `bwf connect CODE` (`bwf connect -`
reads the code from standard input, so it is not in the process list). The client joins
at once; there is
nothing to confirm. Keep the code private until it is used: whoever has
it can use it. Server A tells you when a client joins (in `bwf status`,
`bwf doctor` and its web pages, for seven days), with "Not yours? Remove
it: bwf client revoke NAME"; a stranger with your code gets only an
empty space of their own on the server, never your data. (A code that
continues an earlier client's backups, `--set`, is the one case to
confirm: see `docs/clients.md`, "A new client, a reinstalled client, a
new server".) Then choose the
client's folders: run `bwf backup` to see the suggested ones and
`bwf backup edit --suggested` to accept them (or choose your own with
`bwf backup edit --source ~/Documents`). Nothing is backed up until you
do. See
`clients.md` for the details.

### 4.5 A shared computer

Each person gets their own `bwfd`, their own data and their own
connection: two clients. A client's `bwfd` chooses its own ports when it
makes its data directory, and keeps them: a random free UDP port, and
the first free web address from `127.0.0.1:8420` on. So two people's
`bwfd`s run side by side with nothing to set up, on every system; `bwf
web` and the tray find each one's address. `clients.md` ("A computer
shared by several people") covers the two cases that need a hand: a web
port that was free when it was chosen but is not now, and clients set up
with an older version, which keep UDP 41820 and `127.0.0.1:8420`.

## 5. Pairing with a friend

Pairing connects Server A and Server B. One of you makes an **invite**, the
other **accepts** it. The invite is a bearer secret: whoever pastes it
first becomes the friend. Send it over a chat you trust, and then
compare the verification phrase (below).

### 5.1 Server A makes an invite

`--quota` is the space you offer your friend on your server:

```sh
docker exec bwf bwf invite --quota 10G
```

On a package install, use `bwf invite --quota 10G`. The command prints
the invite string (it works once, for 24 hours), a link
`https://backupwithfriends.com/i#bwf1:...` and a message ready to send:
one paragraph that says what bwf is, the space you offer, when the invite
expires, the link and the invite. Send your friend the message (or the
invite, or the link). `bwf invite --message` prints only the message. The
link opens a page that explains the invite to a friend who has never heard
of bwf; the invite is after the `#`, which the browser never sends to the
website (`docs/dev/contracts.md` §34). The web page that shows a new invite
has the same message, with a **Copy message** button.
How much to offer? At a terminal, `bwf invite` without `--quota` suggests
an amount and asks: your sets take about some size here, and with room to
grow you should ask your friend for about one and a half times that
(rounded up to 10, 15, 20, 30, 50 or 75 GB and so on, at least 10 GB);
offering each other the same is fair. Press Enter to take it. The web
form (Friends, Invite a friend) is filled with the same amount. Both say
how much is free on this server.
Sizes are decimal: `500G` is 500 gigabytes, `1.5T` is allowed, `200GiB`
is binary. In a script, `--json` prints one JSON object (the invite, its
`id`, `expires_at`, `link` and `message`) and nothing else; `--wait` prints the invite and then
waits for your friend, and `--timeout 10m` ends that wait with exit status
124 (see `docs/guides/agents`).

### 5.2 Server B accepts

Your friend runs, on their server, with their own quota (the space they
offer you):

```sh
docker exec -i bwf bwf accept --quota 10G
```

and pastes the invite, presses Enter, then Ctrl-D. (Got a link
`https://backupwithfriends.com/i#...` instead? The invite is the part after
the `#`; the page the link opens shows it with a Copy button, and its
**Open my server's page** button opens Accept an invite on your server's
web UI with the invite filled in.) (Reading it from
standard input keeps it out of the process list. With a package, `bwf
accept --quota 10G`, same way.) Server B prints "Paired with ..." and
connects. Server A shows the new friend in `bwf status`. At a terminal,
`bwf accept` first prints the free space on this server, and a warning if
your offer is more (it still pairs; add space before your friend needs
it). The web form shows the free space next to the field and asks you to
tick "Offer it anyway" before offering more than is free.

You can do both steps in the web UI too (Friends, then invite or accept).

### 5.3 Compare the verification phrase

Both servers show the same **six words** ("Verification phrase"). **Call
your friend and read them to each other.** If they differ, someone
interfered with the invite on its way: unpair, and start again over a
different channel. The invite is the root secret of the pairing
(`threat-model.md`).

### 5.4 Wait until connected

```sh
docker exec bwf bwf status
```

shows the friend as connected when the tunnel is up. This usually takes
seconds, and up to a minute or two when both sides sit behind home
routers. If it does not connect, section 9.

### 5.5 Call a friend by another name

A friend is first called by the name its server gave itself when you paired.
That name is fixed on your side: if your friend later renames their
server, yours still shows the old name. You can call a friend anything
you like, on your server only:

```sh
bwf friend rename "Box B" "Server B"
```

(`bwf friend rename ID "Server B"` works too.) On the web, open the friend
on **Friends** and use **Call this friend**. The name must be 1 to 64
characters, not the name of another friend, and not four or more of the
letters a to f and digits only (it would look like an id). The friend is
not told, your backups and the friend's page address do not change, and
the friend's own name for itself stays on its page as "Their name for
their server". Alerts and events written before the change keep the old
name. bwf does not notice when a friend renames itself, and it never
renames a friend by itself.

### 5.6 What each of you can see

- **Your friend** sees your display name, your server's public key and
  addresses, and the size and timestamps of the repository you keep with
  them, and how many backup sets you keep there (not their names). They
  cannot read your files, your sets' names or your source paths; what they
  store is encrypted before it leaves your server. They can reach only their
  area on your server, nothing else.
- **You** see the same about them.
- **The meeting point** sees that both servers exist and when they check in,
  not any content.

Everything is detailed in `threat-model.md`.

## 6. Backup sets

A **backup set** is "these folders, to these friends, on this schedule".
It is kept as a restic repository on your server, and copied to your chosen
friends' servers. **You always choose the friends**: a set with no friend
stays on your server only and is lost with it.

Create the set (the label is yours; your friends never see it):

```sh
docker exec bwf bwf set create --label Photos --source /srv/photos --to FRIEND
```

Or let bwf find the folders:

```sh
docker exec -it bwf bwf set create --label Photos --preset photos --to FRIEND
```

`--preset` takes `photos`, `documents`, `home` (the home folders, leaving
out caches, the trash, browser caches and `node_modules`) or `docker`
(Docker volumes; stop a container that runs a database, or use its own
export, for a copy that restores cleanly). It fills the folders of that
kind that exist on this server (Synology's `/volume1/photo`, a `Photos` or
`Pictures` folder in a share or a home folder, and so on) with sensible
exclusions; `--source` and `--exclude` add to them. At a terminal, `bwf
set create` prints the size of the folders before it makes the set
("Folders: about 84 GB in 31,000 files."), and an estimate of the first
backup when this server has run a large backup before.

Useful options of `bwf set create` (`bwf help` lists all):

- `--source PATH` (repeatable) the folders; in Docker, the paths inside
  the container.
- `--exclude PATTERN` (repeatable) restic exclude patterns.
- `--to FRIEND` (repeatable), `--all-friends` (every friend, present and
  future), or `--home-only`. At a terminal, with exactly one friend, the
  question offers that friend as the default answer (Enter accepts it,
  `none` keeps the set on this server only). In a script, name the friend.
- `--every 1d`, `--at 02:30`, `--jitter 30m`: how often, when, with what
  random delay. The default is once a day.
- `--keep standard` (7 daily, 4 weekly, 12 monthly and 3 yearly
  snapshots, the default) or `--keep lean` (7 daily, 4 weekly and 3
  monthly: less space, three months back).
- `--keep-daily N`, `--keep-weekly N`, `--keep-monthly N`,
  `--keep-yearly N`: what is kept, one number at a time (also on top of
  `--keep`).
- `--paused` creates the set stopped.

Change a set later with `bwf set edit Photos ...` (the same options;
`--preset` there replaces the folders and exclusions with the preset's).

In the web UI (Backup sets, New backup set) you do not type paths: press
**Browse the folders…**, open one of the likely places (on a Synology
`/volume1`, on Unraid `/mnt/user`, a TrueNAS pool under `/mnt`, `/srv`,
`/home`, `/data`, and in Docker the folders you mounted into the
container), open folders, and tick the ones to back up. Each folder shows
its size ("about 84 GB in 31,000 files"; "counting…" while it is counted,
"more than ..." for a very large one, counted for at most 30 seconds or a
million files). The buttons Photos, Documents, Home folder and Docker
volumes fill the list as `--preset` does, and **How long to keep** offers
Standard, Lean or Custom (the numbers). The list of paths stays: you can
still type or paste one. bwf's own data folder is never listed and never
backed up.
`bwf set list` and `bwf set show Photos` show sets.

Start the first backup now:

```sh
docker exec bwf bwf set run Photos
```

Then follow it:

```sh
docker exec bwf bwf status
```

The set's line shows the last run, and a "copy on FRIEND" line shows when
the friend's copy is up to date. While the backup runs, a `progress`
line below it says how far it is: "2.1 GB of 8.4 GB (25%), 1,234 of
5,678 files, about 12 minutes left". `bwf set show Photos` and the set's
page in the web UI show the same line (the page with a bar), and the
tray says "Backing up Photos: 2.1 GB of 8.4 GB". In the first seconds
restic is still counting the files, so the total can grow. Your friend's server now holds your backup,
encrypted, and keeps it for the delete-protection period you and they
chose (the default is 30 days, minimum 7): files you delete from the
backup are held on their server before they are removed for good. See
`bwf hold`.

**The server creates the household key the first time you make a set** and
prints the recovery sheet then (section 8). Do that step at once.

Alerts (a friend unreachable, a backup too old, a quota nearly full, a
mass deletion) reach you by webhook or e-mail when you set them up (`bwf
settings --alert-webhook URL`, or the Settings page), and show in `bwf
alerts`.

## 7. Restoring

A restore writes a snapshot into a **new or empty folder**. You choose
whether to read your own copy or a friend's. After a lost disk, or to
check that a friend's copy is good, restore from the friend:

```sh
docker exec bwf bwf restore Photos --from FRIEND --target /restore/photos --wait
```

`--wait` waits until the files are written (`--timeout 2h` stops
waiting after that long, exit status 124; the restore goes on, and `bwf
restore status` shows it). `--snapshot ID` restores an
older backup (see `bwf snapshots Photos --from FRIEND`), `--include PATH`
only part of one. Without `--from`, or with `--from local`, it reads the
copy on your own server. Each backed-up folder lands in the target under
its own name: `/restore` in the container is the folder `/srv/bwf-restore`
of your computer (the `-v /srv/bwf-restore:/restore` of section 2.2), so
here the photos are in `/srv/bwf-restore/photos/photos/...`. `--plan`
shows where each folder would go first; `--to /srv/photos=/restore/other`
sends one folder elsewhere.

The restored files belong to the container's user 65532, and the folder
`photos` that the restore made can be opened by that user only. On Linux,
take them over with `sudo chown -R "$USER" /srv/bwf-restore/photos`
before you use them (Docker Desktop on a Mac or Windows shows them as
yours already). Each restore needs a new or empty folder: the next one
goes to `/restore/photos-2`, for example. Delete restored folders you no
longer need.

The target may not be inside the data directory `/data` (bwf refuses
that, so that a restore can never overwrite the server's own state). If you
started the server without the `/restore` mount, a restore into `/restore`
still works but stays inside Docker, in an unnamed volume of the
container; copy it out with `docker cp bwf:/restore/photos ./restored`,
then start the server again with the mount (section 2.7 shows how to replace
the container; the volume `bwf-data` keeps the server).

On a package install, write straight to a folder the account `bwf` may
write (section 3.7).

**The drill.** Once in a while restore one small file from a friend into a
temporary folder (`--include`), and open it. A backup you have never
restored is a guess.

On a client, restore from the server: `bwf restore --target
~/restored --wait` (see `clients.md`). A client restores only from its
server: `--from` is refused there.

## 8. The recovery sheet

The household key protects every backup set: it is what lets a new server
read your backups if the old one is gone. It exists only on your server
and on **the recovery sheet**: 42 words. **Anyone who has the sheet can
read all your backups; without it and without your server, you cannot.**

Print it, and keep it away from your home and away from the friend who
holds your data:

```sh
docker exec bwf bwf recovery show
```

(The web UI has a printable page too.) Then confirm that you saved it by
typing four words from it when asked (`bwf recovery confirm` reads them
from standard input, the web UI asks on a page). The server warns until you
do. It never stores or sends the sheet anywhere.

### 8.1 If Server A is lost

1. Set up a new server (section 2 or 3) with the same display name. Do not
   pair it with anybody. (The commands below are written as `bwf ...`;
   in Docker run them as `docker exec -i bwf bwf ...`, or use the alias
   of section 2.6: `recovery import` and `accept` read what you type.)
2. Import the sheet: `bwf recovery import`, then type the 42 words.
3. Call your friend. On their server they run `bwf replace "Server A"`, which
   makes a "replace" invite. Their server can check that you hold the sheet.
4. On the new server: `bwf accept --quota 10G` and paste the invite. Both
   servers show six words; **compare them by phone**. Your friend confirms
   with `bwf replace "Server A" --confirm`.
5. Your new server takes over the hold settings your old server had asked for,
   brings each backup set's copy home from the friend, and then resumes
   backups. Your friend's own copies, which were on your lost server, are
   uploaded to it again. If a set is missing, `bwf recovery remote-sets`
   lists the sets your friends hold for you and `bwf recovery adopt SET_ID`
   brings one back.

If you cannot import the sheet, your friend can only replace you
"without proof": possible, and then their confirmation and the six words
are the only protection (`threat-model.md`). A stolen server is different:
your friend blocks it at once (`bwf block "Server A"`), then replaces it.

## 9. Troubleshooting

**First, run `bwf doctor`.** It prints a checklist, one line each, OK or
the problem with what to do about it: is `bwfd` running (and which data
folder and socket it uses), is restic found and does it run, are your
friends (on a client: the server) reachable and how (your local network, or
the internet over a direct connection; bwf has no relay), did the
meeting point answer, do the backup folders exist, how old is the last
backup, do the web pages answer, and is there enough free disk space
(a warning below 5 GB or 5 % of the disk, a failure below 1 GB). The
words are OK, TODO (not set up yet; the next line says the next step),
WARN (works, look at it), FAIL (broken) and SKIP (not checked because
`bwfd` is not running). `bwf doctor` exits with status 1 when a line says
FAIL, otherwise 0; `bwf doctor --json` prints it for a program. The same
list is at the top of the web page **Diagnostics**. In Docker: `docker
exec bwf bwf doctor`.

`bwf doctor --fix` also makes the safe fixes: it starts the first backup of a
set that never ran, and retries a copy to a friend that is stuck (that
finding is a WARN line "The copy of ... is stuck"). At a terminal it asks
about each one; `--yes` makes them without asking; with no terminal and no
`--yes` it only lists them. It never restarts `bwfd`, changes a firewall or
deletes anything, and it does not wait for the backup: run `bwf doctor` again
in a minute.

On Windows, after installing the MSI, `scripts\windows-smoke.ps1` runs the
checks of the install itself (the programs, `restic.exe`, the tray, `bwfd`
answering, `bwf doctor`). Run it with `powershell -ExecutionPolicy Bypass
-File scripts\windows-smoke.ps1`. It changes nothing and prints what to do
after a failure.

Then `bwf status` shows each friend's state and a plain
sentence about what is wrong. `bwf diagnose` checks the meeting point and
your network, explains each friend that is not connected, and lists
recent connection events. In Docker: `docker exec bwf bwf diagnose`.

- **A friend does not connect.** Usually NAT. With both servers behind
  ordinary home routers it works by itself. Forward UDP 41820 (or the port
  in `bwf status`) from the router to your server. If both homes are behind
  carrier-grade NAT with no IPv6 it cannot work (a deliberate limit: there
  is no relay). A friend's server on your own network connects over that
  network by itself: when the meeting point sees both servers at the same
  public address, they tell each other their LAN addresses (in Docker
  with bridge networking, set `--local-endpoint`, section 2.2). If it
  still does not connect, set a manual endpoint with your server's LAN
  address (section 2.2).
- **"permission denied on ... your account may not use this bwfd".** You
  are not in the group `bwf` on a package server: `sudo usermod -aG bwf
  YOUR-LOGIN`, then log out and in. Also check that `ls -l
  /run/bwf/bwfd.sock` shows `srw-rw---- bwf bwf`.
- **"bwfd does not answer", `bwf` finds no socket.** `bwfd` is not
  running: `systemctl status bwfd` (server), `systemctl --user status bwfd`
  (Linux client), or open the tray (Windows, macOS). In Docker the
  commands must be `docker exec bwf bwf ...`. If you run `bwfd` with
  `--data` or `--socket`, give `bwf` the same ones.
- **"This data directory belongs to a server, not a client" (or the other
  way round).** `bwfd` found a folder of the other kind and changed
  nothing; it exits with status 3. The message names the folder, says what
  it holds ("2 friends and 3 backup sets") and gives both ways out: if
  this computer is that server, start `bwfd` without `--mode client` (on a
  package server: `sudo systemctl start bwfd`); if it is a client and you do
  not need that server, stop bwf, rename the folder (for example add
  `-server-old`) and start bwf again. The old folder stays until you delete
  it. A client's folder started as a server is the mirror case: start with
  `--mode client`, or rename it.
- **A client is stuck at "Connecting to SERVER".** `bwf connect --forget`
  cancels a connection in progress (it asks first); on the client's web
  page choose "Cancel and start again". Then enter a new connection code.
  `bwf connect --cancel` does the same.
- **A time shows "never" or "not planned".** Nothing is wrong: the thing
  has not happened yet (a set that has not run), or nothing is scheduled.
- **"restic not found" or "restic is too old".** `bwf status` shows which
  restic is used and where it came from. The packages and the image
  bring 0.18.1. With a plain archive, install restic 0.18.0 or newer and
  put it on `PATH`, or set `BWF_RESTIC` to its full path. A restic newer
  than the one bundled (0.19 and up) has not been tried with bwf.
- **Sign-in link refused ("Open bwf" shows the password page).** In
  Docker this always happens: use the password. On a server, the link works
  only in a browser of the same account that asked for it, on the server's
  own machine, within 60 seconds, once.
- **The browser warns about the certificate.** Expected from another
  computer: the server's certificate is its own. Compare the fingerprint
  with `bwf web`, and accept it once. Or get a trusted certificate (`bwf
  web acme`). On the server itself, "Open bwf" and `bwf web open` use
  plain HTTP on `127.0.0.1` and show no warning.
- **No admin password yet / lost the setup token.** On the server itself,
  run `bwf web open` (or choose "Open bwf" in the tray): you only choose
  the password. Or `bwf web token` prints the token while no password
  exists. Once a password exists, set a new
  one with `bwf web password` (reads it from standard input), which needs
  the socket, so only an administrator can do it.
- **A backup reports a read error.** The server could not read a file:
  permissions. In Docker, see section 2.2 (`--user`). With the package,
  section 3.6.
- **A restore fails with "read-only file system".** The target is under
  `/home` on a package server. Use a folder like `/srv/restore`
  (section 3.7).
- **A friend's data is full.** The friend's server refuses more data when
  your quota there is used up; ask them to raise it, or delete old
  backups.

**Where the logs are**

| Where | Log |
|---|---|
| Docker | `docker logs bwf` |
| Server package (Linux) | `sudo journalctl -u bwfd` |
| Client, Linux | `journalctl --user -u bwfd` |
| Client, Windows | `%LocalAppData%\bwf\bwfd.log` |
| Client, macOS | `~/Library/Application Support/bwf/bwfd.log` |
| `bwf-tray` | standard error, or the file given with `--log-file` |

Logs never carry invite strings, passwords or keys. Raise detail with
`BWF_LOG_LEVEL=debug` (do not post debug logs publicly without reading
them first: they carry your friends' names and addresses).
