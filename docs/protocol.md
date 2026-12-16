# Backup With Friends: protocol description

Status: first version, written alongside milestones M1 to M7 and checked
for completeness against the code in M8 (every route of the control API,
the device routes and the rendezvous API, and the fields of every sealed
message, are named here). It describes protocol version 1 of every part.
The JSON bodies of the control API answers are summarised, not listed
field by field; the contract has them. The engineering contract with exact Go
APIs is `docs/dev/contracts.md`. Where the two differ, the contract is
authoritative until this document is corrected.

This document is for people who want to check what bwf does on the network
before trusting it with their backups. It covers:

- every message bwf sends;
- every key it derives;
- what each party learns;
- what each party could do if it misbehaved.

**Words.** The program and its documents for people say *server* (a
household's always-on machine), *client* (a computer that backs up to a
server), *friend*, *connection code* and *meeting point*. This document
keeps the protocol's own names, which are also the names in messages,
JSON fields and the state file: a server is a **box**, a client is a
**device** (its role values are `"box"` and `"device"`), a friend's server
is a **partner**, connecting a client is **enrolment** (its code is the
device code, prefix `bwfdev1:`), and the meeting point is the
**rendezvous** (the program `bwf-rendezvous`).

## 1. Parties

- **Box** (a *server* to the user): a user's always-on machine running `bwfd`. Each box has one
  WireGuard (Curve25519) key pair, generated locally on first run. The
  public key is the box's identity. The private key never leaves the box's
  state file (`state.json`, mode 0600).
- **Partner** (a *friend*): another box paired with this one. Two boxes are paired after
  their owners exchange one invite string.
- **Rendezvous** (the *meeting point*): a small public server (by default `rv.backupwithfriends.com`,
  or self-hosted) that stores small encrypted blobs and echoes UDP source
  addresses. It is never on the data path.
- **Chat app:** whatever the two people use to send the invite string. bwf
  does not control it.

## 2. Primitives

bwf uses only standard, maintained implementations. There are no custom
primitives.

| Use | Primitive | Implementation |
|---|---|---|
| Tunnel | WireGuard (Noise IK, Curve25519, ChaCha20-Poly1305, BLAKE2s), with a preshared key | `golang.zx2c4.com/wireguard` (userspace, on an in-process gVisor network stack) |
| Pairing key agreement | X25519 (RFC 7748) with ephemeral keys | Go `crypto/ecdh` |
| Key derivation | HKDF-SHA256 (RFC 5869), empty salt | Go `crypto/hkdf` |
| Message encryption | XChaCha20-Poly1305 with random 24-byte nonces | `golang.org/x/crypto/chacha20poly1305` |
| Randomness | operating system CSPRNG | Go `crypto/rand` |
| Rendezvous transport | HTTPS (TLS 1.2 or later) | Go `net/http`, `crypto/tls` |

## 3. Identity and tunnel addresses

Each box's address inside the tunnel is the IPv6 unique-local address made
of the byte `fd` followed by the first 15 bytes of `SHA-256("bwf-addr-v1"
|| public_key)`.

Each partner is configured as one WireGuard peer. Its only allowed address
is that partner's derived `/128`. Inside the tunnel a box listens on exactly
two TCP ports:

- 8000: storage, the restic REST protocol;
- 8001: control.

The network stack is not connected to the host. A partner can therefore
reach those two ports on this box and nothing else: not the host, not the
LAN, not other partners.

## 4. Invite strings

```
bwf1:<26 base32 characters>@<rendezvous host>[:<port>]
```

Example: `bwf1:aaaqeayeaudaocajbifqydiob4@backupwithfriends.com`

- The 26 characters encode 16 random bytes, the **invite secret**, using
  RFC 4648 base32 without padding, written in lowercase. Parsing ignores
  case, spaces, line breaks and zero-width characters, because chat apps add
  them. It rejects any non-canonical encoding.
- The host is the inviter's rendezvous. Both boxes meet there, even if the
  acceptor normally uses a different one. The port defaults to 443 and the
  connection is HTTPS. An IPv6 host is written in brackets. The unspecified
  and multicast addresses are rejected, and so is a DNS name whose last
  label is all digits (resolvers may read it as an IPv4 address). Plain
  HTTP is used only when the accepting box itself is configured with
  `http://` for exactly the same host and port (self-hosting and tests).
- Only ASCII is accepted after the prefix. An unknown format such as
  `bwf2:` gives "this invite uses invite format 2, but this version of bwf
  understands format 1; update bwf on this server". Errors about an invite
  never repeat its secret part (or its host).
- The invite secret is never sent to the rendezvous. Anyone who holds the
  invite string can take part in the pairing it starts. Send it only to the
  intended partner, over a channel you trust.
- An invite is single-use and expires after 24 hours:
  - **Single use.** The inviter's box accepts exactly one reply and then
    deletes the mailbox. The rendezvous keeps a deletion marker until the
    mailbox's original expiry, so a later attempt gets HTTP 410 and the
    message "this invite has already been used or cancelled, or it has
    expired". If two boxes race, the second reply gets HTTP 409 and "this
    invite has already been used by another server". A box that is already
    paired with the inviter gets `already paired with <name>`, and a box
    cannot accept its own invite.
  - **Expiry.** The inviting box stores the expiry (creation + 24 h),
    stops waiting at that moment, and deletes the mailbox. The rendezvous
    forgets the mailbox 24 hours after its first write in any case. An
    acceptor that finds no mailbox is told "invite not found: it may have
    expired (invites last 24 hours), been cancelled, or the meeting point
    may have restarted; ask for a new invite".
  - **Cancelling** an invite first reads slot `b` once. If a reply is
    already there, the other box has already stored the pairing, so the
    cancel completes the pairing instead and says so. Otherwise it deletes
    the mailbox the same way. A box keeps at most 10 invites pending.
- An invite to replace a lost box (section 11) has the same format.

## 5. Key schedule

Every derivation is `HKDF-SHA256(ikm, salt = empty, info, length = 32)`
unless stated otherwise:

```
invite_secret (16 random bytes)
 ├─ mailbox_id   = HKDF(invite_secret, "bwf-mailbox-id-v1")      sent to the rendezvous (hex)
 └─ pairing_key  = HKDF(invite_secret, "bwf-pairing-key-v1")     encrypts the two pairing messages

secret_share (32 random bytes, an X25519 private key; one per box, kept secret)
key_share    = X25519(secret_share, 9)                          the public half, sent in the pairing message
dh           = X25519(own secret_share, partner key_share)      the same on both boxes
 └─ pair_secret  = HKDF(dh || key_share_a || key_share_b, "bwf-pair-v1")
     ├─ pair_id              = HKDF(pair_secret, "bwf-pair-id-v1")              sent to the rendezvous (hex)
     ├─ endpoint_key_a_to_b  = HKDF(pair_secret, "bwf-endpoint-key-a-to-b-v1")
     ├─ endpoint_key_b_to_a  = HKDF(pair_secret, "bwf-endpoint-key-b-to-a-v1")
     └─ wg_psk               = HKDF(pair_secret, "bwf-wg-psk-v1")               WireGuard preshared key
```

Slot `a` is the inviter and slot `b` the acceptor. `key_share_a` is
always the inviter's key share. A box makes a new `secret_share` for every
invite and every accept. A key share that gives an all-zero `dh` (a
low-order point) is rejected.

The Diffie-Hellman step is what keeps `pair_secret` from someone who
only *reads* the invite string: the pairing messages are encrypted with a
key derived from the invite, so such a reader can open them, but they carry
only the public key shares (section 12.2).

## 6. Pairing exchange

### 6.1 Messages

Each box writes one message into its slot of the mailbox
`/v1/mailbox/<mailbox_id>/<slot>` at the rendezvous. The message is a JSON
object:

| Field | Meaning |
|---|---|
| `kind` | `"pair"` or `"replace"` |
| `wg_public_key` | the sender's box public key (base64) |
| `display_name` | chosen by the user, for example "Alice's NAS"; 1 to 64 characters, no control or bidirectional-override characters |
| `offered_quota` | bytes the sender will store for the other side |
| `proto_versions` | pair protocol versions the sender supports, currently `[1]` |
| `key_share` | the sender's X25519 key share for this exchange (base64 of 32 bytes; section 5) |
| `software` | for example `bwf/0.1.0` |
| `replace_proof_required` | optional, slot `a` of a `replace` message only: `true` when the inviter holds a recovery identity for the pairing (section 11.2) |
| `replace_proof` | optional, slot `b` of a `replace` message only: base64 of a 64-byte Ed25519 signature (section 11.2) |

A `pair` message carrying either of the last two fields, or a proof that
is not 64 bytes, is rejected. Older readers ignore them.

It is sealed as:

```
body = 0x01 || nonce(24) || XChaCha20-Poly1305(pairing_key, nonce, json, ad)
ad   = "bwf-pairing-msg" || 0x00 || 0x01 || slot ('a' or 'b') || mailbox_id (32 bytes)
```

The associated data binds the message to its slot, so it cannot be
reflected back to its sender as if the other side had written it. It also
binds the mailbox and the format version. A sealed message is at most 4096
bytes.

### 6.2 Order

1. The inviter creates the invite, writes slot `a`, shows the invite
   string, and waits for slot `b`. The wait is an HTTP long poll.
2. The acceptor pastes the invite. It reads slot `a` first and checks the
   kind, that it is not already paired with that key, and the protocol
   versions. Only then does it write slot `b`.
3. Both boxes compute `pair_secret` and store the pairing. Each adds the
   other as a WireGuard peer with `wg_psk` as the preshared key.
4. The inviter deletes the mailbox. The rendezvous keeps a marker until
   the mailbox's original 24-hour expiry, so the invite cannot be used
   again; a second use gets "already used".

Writes to a slot are write-once at the rendezvous. Exact repeats are
accepted, so that a box can retry after a crash.

### 6.3 Version negotiation

Each side picks the highest version in both `proto_versions` lists. If there
is none, both boxes stop, store nothing, and show a message naming both
lists, for example "no common pair protocol version: this box supports [1],
the partner's box supports [2]; update the older box".

### 6.4 Verification phrase

Both boxes show six words derived from the two public keys:

```
lo, hi = the two public keys in byte order
bytes  = HKDF-SHA256(lo || hi, salt = empty, info = "bwf-verify-v1", length = 6)
phrase = words[bytes[0]] ... words[bytes[5]]
```

`words` is the fixed list of 256 words in `internal/pairing/wordlist.txt`
(one lowercase word per line, sorted), whose SHA-256 is
`4369eccb0d38a1e4575746f1aed982d7dc999205144a7bfaec3ce13b9eb56670` and is
pinned in the tests. Example: the bytes `232 150 238 228 61 244` give
`tiger noodle tractor tennis cotton violin` (the vector in contracts §16). If the phrases on the two screens
match, no one substituted keys during pairing, unless the attacker spent
a large amount of computing on it (section 12.2). The check is
informational: pairing does not wait for it.

### 6.5 Connectivity check

A pairing counts as connected when a WireGuard handshake has completed and
the control `hello` (section 9) has succeeded. bwf tries for 90 seconds.
After that it reports "not connected" with a plain-language reason and
keeps trying in the background, every 30 seconds. The reason names the
partner, describes this box's network ("restrictive NAT, no IPv6") and,
as far as the partner's published addresses tell, the partner's, and says
what to do, for example:

> Could not connect to Bob. A connection needs at least one of you to have
> a public IPv4 address, or both of you to have IPv6. Your network:
> restrictive NAT, no IPv6. Fix: forward UDP port 41820 on your router to
> this box and enter your public address under Settings (bwf settings
> --manual-endpoint ADDRESS:41820), or ask Bob to do the same. bwf keeps
> trying in the background.

A box adds a partner to WireGuard without any address and stays silent
until it has read the partner's endpoint blob, because a WireGuard handshake
attempt with no address still delays the next attempt by 5 seconds. Each
time a box installs its partner's addresses, the one whose public key is
larger (compared byte by byte) waits one second first, so that the two
handshake attempts do not cross (crossed attempts cost WireGuard 5
seconds).

## 7. Finding each other: endpoint blobs

Each box publishes where it can be reached, encrypted so that only its
partner can read it:

```
PUT /v1/endpoints/<pair_id>/<my slot>
plaintext = {"candidates":[{"addr":"198.51.100.7:41820","source":"observed"}, ...],
             "timestamp":<unix seconds>, "counter":<n>}
body = 0x01 || nonce(24) || XChaCha20-Poly1305(endpoint key for my direction, nonce, plaintext, ad)
ad   = "bwf-endpoint-blob" || 0x00 || 0x01 || writer slot || pair_id (32 bytes)
```

- Candidate sources:
  - `manual`: an address or DNS name the user entered for a port forward;
  - `observed`: the address the rendezvous echo saw (section 8);
  - `local`: an address of one of the writer's own network interfaces on
    its LAN (or its `local_endpoint` setting); only to a partner on the
    same network, below, and to the box's own devices (section 11A.3);
  - `portmap`: from automatic port mapping, a later feature.

  A box publishes its manual endpoint, if any, and then its observed
  addresses, IPv6 first. It does not publish the addresses of its own
  network interfaces or LAN, so a partner learns nothing about the inside
  of the network beyond what the rendezvous saw, with one exception:
  **two boxes on the same network.** When the rendezvous saw both boxes
  at the same IPv4 address (an observed address of this box equals an
  observed address in the partner's latest blob; ports are ignored),
  they are behind the same router. Each then also publishes up to two
  IPv4 `local` addresses (after at most four observed ones), and the
  receiver tries them first. Without that, two such boxes could reach
  each other only if their router sends traffic for its own public
  address back inside (hairpin NAT), which many routers do not.
  Loopback, link-local and other unusable addresses never count as a
  match, and IPv6 is not compared: it has no NAT, so boxes on one IPv6
  network already reach each other at their observed IPv6 addresses.
  The receiver applies the same test, with its own current observed
  addresses and the observed addresses in the same blob, before it uses
  `local` candidates, so once the public addresses differ (either box
  moved) they are ignored even in an old blob. Both boxes first publish
  observed addresses only; each sees the match in the other's blob and
  publishes again with its `local` addresses. The test rests on what the
  partner wrote: a partner that knows this box's public address (it is
  in this box's blob) can claim the same one and so learn this box's
  private IPv4 LAN addresses. Homes behind any shared NAT address
  (carrier-grade NAT, a campus or apartment network) also match; each
  then learns the other's private LAN addresses and sends a few
  handshake packets to them on its own LAN. Observed addresses that
  are loopback, link-local or unspecified are left out; private and
  unique-local ones are kept, because a partner on the same side of the
  rendezvous can use them. Behind a NAT that gives a new port for each
  destination, both echo answers are published, and the partner reads two
  different IPv4 addresses as "this side's NAT is restrictive" for its
  explanations. The blob carries no other description of the network.

  There are at most 8 candidates. A sealed blob is at most 1024 bytes.
  `observed`, `local` and `portmap` addresses must be IP literals; IPv4-mapped IPv6
  addresses (`::ffff:a.b.c.d`) are rejected, so senders unmap them. A
  `manual` DNS name is resolved by the receiver, after lowercasing it.
  `timestamp` is required. A counter of 0 is invalid.
- The receiver does not trust where the candidates point. Before it sends
  handshakes there it drops loopback, link-local, unspecified, multicast
  and broadcast addresses and the reserved ranges `0.0.0.0/8` and
  `240.0.0.0/4` (also among the addresses a `manual` name resolves to),
  takes at most 2 addresses per family from one name, and uses at most 8
  addresses in all. Private and unique-local addresses are allowed: a
  manual endpoint on the same LAN needs them.
- After a restart, until the echo has answered again, a box republishes
  the observed addresses of its own previous blob (it can read its own
  slot) rather than none, so its partner does not lose track of it.
- `counter` increases with every publication. It is `max(previous + 1,
  current Unix time in milliseconds)` and is stored before publishing. A box
  rejects a partner blob whose counter is lower than the last one it
  accepted, so nobody can make it go back to an address list *older than
  the last one it saw*. The rendezvous can still serve a blob that is newer
  than that but older than the partner's latest, just as it can withhold
  blobs. To keep that window short, a box reads its partner's blob every 10
  minutes even while connected. Either way the effect is only a delay in
  connecting: WireGuard authenticates every packet, so a wrong address
  never lets anyone else in.
- Boxes republish every 10 minutes and whenever their addresses change.
  Entries expire at the rendezvous after 30 days.
- **Retired blobs.** The plaintext may carry `"retired": "unpaired"` or
  `"retired": "replaced"`, with an empty candidate list. A box writes one
  as its last blob when it removes a pairing, and a box that replaced
  its partner writes one at the old `pair_id` (section 11). It is sealed
  and countered like any blob, so only the partner can write it and an
  older blob cannot be replayed over it. A box that reads one never
  installs it: the pairing ends (section 11.1). An unknown value is
  rejected. An older reader sees an empty candidate list (the partner
  shows as not connected). No endpoint is ever deleted at the
  rendezvous: after the retired blob nothing more is published, and the
  entry expires after 30 days.

## 8. UDP address echo and hole punching

The rendezvous answers UDP probes on two ports (default 41821 and 41822):

```
request  = "BWF" 0xEC || 0x01 || nonce(16) || zero padding to 40 bytes
response = "BWF" 0xEC || 0x02 || nonce(16) || family (4 or 6) || IP (4 or 16) || port (2, big-endian)
```

- A box sends probes from the same UDP socket it uses for WireGuard (port
  41820 by default). The answer is therefore the public address its
  partner should send to.
- The magic's first byte (`0x42`) can never be a WireGuard message type
  (1 to 4). This lets the box separate the two kinds of packet on one
  socket.
- A request is always at least as long as the largest response, so the
  echo cannot amplify traffic. The echo is also rate-limited per source.
- Comparing the answers from the two ports shows whether the box's NAT
  gives a new mapping for each destination. If it does, hole punching from
  that side will not work, and bwf tells the user to forward a port. If an
  answer equals one of the box's own addresses, there is no NAT at all.
- Each probe carries a fresh random nonce and is sent up to five times
  (at 0, 0.25, 0.75, 1.75 and 3.75 seconds). An answer counts only if its
  nonce is one the box is waiting for *and* it comes from the echo address
  that nonce was sent to; a box never answers echo requests itself, so it
  cannot be used as a reflector.
- The rendezvous therefore answers each request from the address the
  request was sent to, even when its echo socket listens on all addresses
  of a host that has several (common with IPv6). Otherwise the answer
  would leave from whichever address the host's routing prefers, and the
  box's NAT or firewall would drop it.
- A box probes at startup, every 25 seconds while any of its partners is
  not connected (this also keeps its NAT mapping open), every 30 minutes
  otherwise, and at once when a connection drops. When its observed
  addresses change it republishes its endpoint blobs.

While two partners are not connected, each sends WireGuard handshakes to
every candidate address of the other. The outgoing packets open each NAT
for the reply. When an authenticated WireGuard packet arrives from one
address, WireGuard's normal roaming makes that address the one used from
then on. While connected, a keepalive every 25 seconds holds the NAT
mappings open. When both boxes have IPv6, the IPv6 addresses come first in
the candidate list, so they get the first handshake; whichever address
answers first wins. The address last used successfully goes first within
its own address family, so a pair that once connected over IPv4 still
tries IPv6 first when it reconnects.

A connection counts as up while the last WireGuard handshake is less than
3 minutes old (WireGuard renews the session every 2 minutes while packets
flow). The age is measured on the box's monotonic clock, from when the box
noticed the handshake, so setting the system clock does not make a working
connection look down or a dead one look up. While it is up a box changes nothing: if one partner's address
changes and the other side accepts packets from the new address,
WireGuard follows it.

While connected, each box also calls the partner's control API
(`POST /v1/hello`, section 9.1) about every 25 seconds (with ±10 % jitter),
each call bounded by 10 seconds. Any HTTP answer counts as a reply; three
unanswered calls in a row declare the connection down at once, without
waiting for the 3-minute handshake window, which stays as the fallback.
One slow answer never does. A box answers the hello without waiting for
its own state file to be written, so a busy disk on one box does not make
the other declare a working connection down. This ping sends nothing to
the rendezvous and starts no handshake by itself. After it declared the
connection down, a box installs no new partner addresses once a newer
WireGuard handshake shows that the path works again.

When the connection drops (three missed pings, or the 3-minute mark),
both boxes probe, republish their new addresses, read each other's blobs
every 2 seconds for 90 seconds (then every 30 seconds, and every 5 minutes
after an hour), and punch again. Behind ordinary NAT an address change
recovers in about 1.5 minutes this way (about 3.5 minutes before the
ping).

## 9. Services inside the tunnel

### 9.1 Control API (port 8001)

`POST http://[partner tunnel address]:8001/v1/hello`:

```
request:  {"control_versions":[1],"software":"bwf/0.1.0"}
response: {"control_version":1,"control_versions":[1],"software":"bwf/0.1.0"}
```

- If there is no common version, the reply is HTTP 409 with the server's
  list, and both sides show a message naming both lists.
- The caller is identified by its tunnel source address, which WireGuard
  ties to the partner's key. No passwords are used inside the tunnel.
- A version mismatch is also reported when the partner's answer to a
  later call (for example the liveness ping, section 8) has no common
  version: the boxes stay paired and the tunnel stays up, but they are not
  "connected" until one is updated; the check is retried hourly.

`GET http://[partner tunnel address]:8001/v1/status` reports the caller's
own repositories on the answering box (never another partner's): the
`"default"` repository first, then each backup set repository the caller
keeps there, by set id (sections 9.2 and 9.4), with the totals for the
whole pairing:

```
{"total":{"used_bytes":2221056,"quota_bytes":500000000000,"files":468,"max_files":7629394},
 "max_sets":64,
 "repositories":[
  {"id":"default","used_bytes":123904,"quota_bytes":500000000000,
   "files":57,"max_files":7629394,"repo_initialized":true,
   "last_snapshot_at":"2026-12-04T10:00:00Z","append_only":false,
   "prune_window_until":null,"grace_until":null,
   "held_bytes":8192,"held_files":2,"moved_bytes":8192,"moved_snapshots":1,
   "moved_keys":0,"snapshot_files":12},
  {"id":"0d3c5e7a9b1f2d4c6e8a0b2d4f6a8c0e","used_bytes":2097152,"files":411,"...":"as above"}]}
```

- `total` is what the quota limits: everything the caller stores on the
  answering box, summed over all its repositories. In each entry,
  `used_bytes` and `files` are that repository's own, while `quota_bytes`
  and `max_files` are the pairing's (the same in every entry). `max_sets`
  is how many set repositories the answering box stores for the caller:
  the storing owner's setting (64 by default), but at most 15 for a
  caller that does not say it can see more (the query
  `max_repositories=1025`, which a current box sends:
  `GET /v1/status?max_repositories=1025`); a box older than backup sets
  sends neither field, lists only `"default"`, and stores no sets.
- Set repositories are listed by id only: the storing box never learns a
  set's label (section 9.4).
- A current box also sends `removals` (at most 8: what its owner removed
  of the caller's data there, each with an id, the time, the kind
  `held` or `area`, file and byte counts, what it went past and whether
  the pairing ended), and in `hold` the 7-day burst window
  (`week_window_s`, `week_moved_bytes`; each repository entry has its
  own `week_moved_bytes`). An older box sends none of them.
- `POST /v1/removal`: the storing box tells the partner that its owner
  removed some of the partner's data (held files, or everything when
  ending the pairing), with counts and what it went past (a freeze, the
  hold, the grace period). The partner raises a notice. A box that does
  not know the endpoint answers 404, and the storing box then stops
  trying. The same notice is also listed in the status answer, so a
  failed push arrives with the next report; a notice the partner already
  has changes nothing. The storing box keeps a notice that was not
  delivered until it is (it goes only with the pairing), so a partner
  that is offline for weeks is still told when it comes back; it cannot
  be told while the storing box blocks it. Files that the storing
  owner's approval released are reported even when that approval's own
  purge did not finish (the next purge pass reports the rest).
- A reply listing more than the asking box said it can see (16 for
  older boxes, 1025 now), an id outside
  `[a-z0-9_-]{1,64}`, or the same id twice is refused by the asking box.
  The asking box keeps state (alerts, "seen initialised") only for
  repositories it already knows the pairing has: `"default"` and the sets
  it sends there, and, for what it stores itself, the set directories on
  its own disk. So the reply cannot grow what the asking box stores.
- `repo_initialized` is whether the repository's `config` file exists;
  `last_snapshot_at` is the modification time of the newest file in its
  `snapshots/` directory (no restic parsing), `null` if none.
- `scrub` is the answering box's last scrub pass over the repository
  (section 9.5): `{"last_pass_at", "checked_files", "corrupt_files"}`, or
  `null` before the first pass (and from a box older than scrub).
- `503 unavailable` while the caller's repository is not served yet (for
  example during the size walk at start). Readers ignore unknown fields.
- Each box asks every 5 minutes while connected, to show "my data on
  their box" and to raise alerts.
- **The delete hold** (section 9.2). A box that holds deletes adds a
  top-level `hold` object to the answer; its presence tells the caller
  that deletes are possible there (an older box has none, and the
  caller then never sends the calls below). It holds the answering
  box's own hold setting for this pairing (`storer`), the caller's as
  the answering box recorded it (`owner`, with `known`), each with its
  value (`{"days": n}` from 7 to 365, or `{"until_approved": true}`),
  `since` and an optional `pending` shortening (`value`, `recorded_at`,
  `effective_at`, null while it waits for the answering box's
  approval); the `effective` hold (the longer of the two); the two
  freeze flags (`frozen_by_owner`, `frozen_by_storer`, with times);
  `approved_through`; the caller's held files (`held_bytes`,
  `held_files`, `oldest_held_at`, `next_purge_at`); and what moved into
  the hold within the last `window_s` seconds (`moved_bytes`,
  `moved_snapshots`). Each repository entry adds `held_bytes`,
  `held_files` (its files in the hold; `used_bytes` and `files` are its
  served files, while `total` includes held files), `moved_bytes`,
  `moved_snapshots`, `moved_keys` and `snapshot_files`; `scrub` adds
  `corrupt_objects`, up to 16 damaged object names
  (`<type>/<64 hex>`). The `hold` object also says when the caller's
  first data arrived on the answering box (`first_data_at`, a time or
  null) and whether changes still apply there at once
  (`changes_at_once`); the caller only shows them.
- `POST /v1/hold` with `{"setting": {"days": 30}, "freeze": false}`
  (both required) puts the caller's wishes for its own data on the
  answering box: its hold setting and its own freeze flag. It is
  idempotent; it answers the `hold` object. A shorter setting takes
  effect on the answering box only after the old period has passed
  there (or, from "until approved", at that box's next approval); a
  longer one at once. **Until the caller's first data:** while the
  answering box's area for the caller has never held a data, index or
  snapshot file (config, keys and locks do not count), every change of
  either side's setting applies there at once, shorter ones included.
  The answering box records the moment of the first such upload,
  before it answers that upload, and never clears it: deleting
  everything later does not reopen the window. A hold change that
  arrives while that upload is being stored is decided either after
  the data is stored (and then waits) or before the upload is
  answered. When the box cannot tell whether the area is empty (its
  storage has not scanned it), the normal rule applies. The caller can neither clear the answering box's
  own freeze nor approve anything: approvals exist only on the storing
  box, by its owner.
- `POST /v1/hold/put-back` with `{"repositories": ["default", ...]}`
  (empty: all) moves the caller's held files back into its
  repositories, only while its area is frozen (`409 not_frozen`
  otherwise): `{"put_back", "put_back_bytes", "already_there",
  "damaged", "failed", "remaining"}`. Each call works at most 20
  seconds; the caller calls again while `remaining` is above 0.
  `failed` files could not be moved (an error on the answering box)
  and stay held.
- **Lifecycle** (section 11). A box that knows the calls below adds
  `"lifecycle": 1` at the top level of its status answer; a partner
  whose report lacks it is never sent them (an older box answers `501`
  to `POST /v1/unpair` and `404` to the others). The status answer then
  also carries, about the caller's area:
  - `unpair`: `null` while the pairing is active; otherwise `{"at",
    "by", "reason", "delete_at", "deleted", "frozen",
    "waiting_approval"}`: when the answering box recorded the end (its
    own clock), who ended it (`"owner"`: the caller, `"storer"`: the
    answering box), `"unpaired"` or `"replaced"`, when the caller's data
    there will be deleted (`null` while frozen, waiting for approval, or
    deleted), and the three flags. Each repository's `grace_until` is
    `delete_at`. After the deletion the answer lists no repositories and
    a zero total. The caller only shows these: no time sent by a partner
    enters any of its own deletion rules;
  - `recovery_identity`: `{"public_key", "registered_at"}`, what the
    caller registered there, or `null`.
- `POST /v1/unpair` with `{}`: the caller ends the pairing. Answers
  `{"unpair": {...}}` (the object above); idempotent.
- `POST /v1/unpair/cancel` with `{}`: the caller, which ended the
  pairing, asks to resume it. `{"resumed": true}` when the answering box
  is active again (it agrees only if it decided nothing itself: it did
  not end the pairing, its owner did not choose "delete now", and
  nothing was deleted); `409 cannot_resume` otherwise.
- `POST /v1/recovery-identity` with `{"public_key": "<base64 of 32
  bytes>"}`: registers the caller's recovery identity (section 11.2)
  once. The same key again changes nothing; another key is `409
  identity_conflict` and is never stored; `409 unpaired` after the end.
- Through these calls the caller can end the pairing (as it always
  could by going away), ask to resume a pairing it ended, and register
  its own identity once. It cannot delete, approve, shorten anything,
  or change a registered identity.

### 9.2 Storage (port 8000)

`http://[box tunnel address]:8000/` speaks the restic REST backend
protocol (version 1 and 2 listings), implemented by rest-server v0.15.0's
`repo` package. Each partner has an area on the box,
`<data>/repos/<pairing_id>/`, holding:

- its `"default"` repository, at the area's root and served at `/`, as
  before backup sets existed (bring-your-own restic through the
  forwarder uses it);
- up to 15 backup set repositories, each in
  `<data>/repos/<pairing_id>/sets/<set_id>/` and served at
  `/sets/<set_id>/` (section 9.4).

The quota, the file allowance and the connection limit below are the
area's, for all of the partner's repositories together.

- **Who is calling.** The box looks only at the TCP source address. It
  is the partner's derived address, because WireGuard delivers a packet
  only if its source is in the sending peer's allowed addresses, and each
  peer has exactly its own `/128`. A connection from any other address is
  closed before anything is read. The URL path never names a partner,
  so a partner cannot reach another partner's repositories; `/`,
  `/config`, `/data/<id>` and so on always mean the caller's own
  `"default"` repository, and `/sets/<set_id>/...` one of the caller's
  own sets. A set id is exactly 32 lowercase hex characters (anything
  else under `/sets/` is `404` and touches nothing), so it cannot leave
  `sets/`.
- **Deletes are held.** A `DELETE` of a lock file deletes it at once
  (locks are not data). A `DELETE` of a `data`, `index`, `keys` or
  `snapshots` object answers `200` and moves the object, by a rename on
  the same file system, into the area's holding area
  (`<data>/repos/<pairing_id>/.bwf-hold/<repository>/<type>/...`, which
  no URL reaches): restic's next listing no longer shows it, so
  `forget --prune` works, but the file stays on the disk and keeps
  counting against the quota and the file allowance. It is deleted only
  after the delete hold has passed (by default 30 days; the longer of
  the two boxes' settings for the pairing, or "until approved" by the
  storing box's owner), and never while either side has frozen the
  area — except that the storing box's own owner can always remove a
  partner's data from that box, also over a freeze, and the partner's
  box is told (section 11.1). A `DELETE` of something absent or already held answers `200`. A
  `config` is never deleted (`403`). An upload of an object that is
  held is stored and verified as any upload, and then the held copy is
  dropped.
- **Quota.** Every upload must declare its size (`411` otherwise). It is
  accepted only if it fits in the space the box offered the partner;
  otherwise the answer is `507 Insufficient Storage` before anything is
  written, which restic reports as a full repository. Each stored file
  counts as its size rounded up to whole 4 KiB blocks, at least one
  block, because that is what it costs on disk. A partner may also keep
  at most max(100 000, quota / 64 KiB) files, so that it cannot use up
  the box's inodes. The config file is at most 64 KiB (`413`).
- **Uploads that stall.** An upload body that sends nothing for 2 minutes
  is abandoned and its connection closed. Each partner may have at most
  32 connections open.
- **Objects are checked.** Every object is stored under the SHA-256 of
  its contents, and an upload whose body does not match its name is
  refused (`400`). A config is never replaced (`403`).
- **Set repositories are created by their first write.** A set that does
  not exist yet is created only by `POST /sets/<set_id>/?create=true`
  (restic init) or `POST /sets/<set_id>/config`; any other request for it
  is `404` and creates nothing. A creating request that is refused
  (`403` when the partner already has 15 sets, `411`, `413`, `507`, or a
  body cut short) creates nothing either; `create=true` needs at least
  4 KiB of the quota free. A set directory that holds no file is removed
  when the box starts. A set keeps its place among the 15 until every
  object of it was deleted and every held file of it has left the hold
  (and the area is not frozen); then its directory, config included, is
  removed and the place is free.

### 9.3 Local forwarder

Each box runs, per partner, a plain TCP forwarder on
`<forwarder bind>:<port>` (default bind `127.0.0.1`, ports from 8431,
fixed per pairing). Each local connection is relayed to the partner's
storage port through the tunnel, so the restic repository URL is
`rest:http://<bind>:<port>/` (the `"default"` repository) or
`rest:http://<bind>:<port>/sets/<set_id>/` (a backup set). There is no authentication on the forwarder:
whoever can connect to it can write (encrypted) data into this box's quota
on the partner, which is why it binds to loopback by default. When the
tunnel is down the forwarder answers `503` with a sentence saying so, and
when the partner cannot be reached within 10 seconds it answers `503`
too, instead of hanging.

### 9.4 Backup sets on a friend's box

A box can keep several restic repositories, "backup sets", on each
partner's box besides `"default"`. Only the owning box knows a set's
label ("Photos"): it is never sent to a partner, in a URL, a control
answer or a file. A partner sees a set only as its id, 16 random bytes
written as 32 lowercase hex characters, chosen by the owning box and
never reused; the id reveals nothing but how many sets there are. The
contents are restic's, encrypted before they leave the owning box with a
password derived from the owning box's household key, which never leaves
it except on its printed recovery sheet.

### 9.5 Mirroring, scrub and restore

The owning box runs restic only on its own disk. It then copies each
set's repository to every friend the set goes to with plain requests of
the storage protocol (section 9.2) at `/sets/<set_id>/`, through the
tunnel:

- `GET config` (and, for a new set, `POST /?create=true` then
  `POST config`); a friend holding a different config stops the copy and
  nothing is overwritten.
- Version 2 listings of `snapshots`, `index`, `data`, `keys` (in that
  order), then uploads of what the friend lacks in the order config,
  keys, data, index, snapshots, each file hashed first, so the copy is a
  valid restic repository at every moment.
- After a local `forget --prune`, and only then, the owner deletes on
  the friend the objects that this retention (or an earlier one) removed
  from its local repository, once every upload of the round is done and
  no object on the friend is left damaged: snapshots first, then index,
  then data, then keys, never config, at most 50 000 per round. The
  owner keeps a log of what its retention removed and deletes nothing
  else. The copy stays a valid restic repository after every single
  delete. The friend holds what was deleted (section 9.2). No delete is
  sent while either side has frozen the area there.
- Local loss is never copied. An object the friend holds that the
  owner neither has nor removed (a lost or replaced disk, an older local
  copy put back, a server recovered from another friend's older copy)
  stays where it is, and while the friend holds any such object the
  owner sends it no delete at all. The owner fetches those objects from
  the friend into a staging copy of its repository, runs `restic check`
  on it, and only then adds them to its own repository.
- A damaged object on the friend (found by the spot-check below, by a
  size mismatch, or named in the friend's scrub report) is deleted
  there, which moves it into the hold, and uploaded again from the
  local copy, at most 64 per round.
- At the end of each round, `GET` of a few objects the friend lists (its
  newest snapshot, two random small objects, once a day one pack, and
  every object found damaged before), compared with their SHA-256 names.
  A friend that lists files it does not hold, or holds them damaged, is
  found this way; the owner is alerted, and the next round repairs it.
- Every request has a deadline (2 minutes, 15 for a listing, plus the
  size at 16 KiB/s for a transfer), and a round stops when the tunnel
  goes down, so a friend that stops answering does not hold the owner's
  repository.

The storing box re-hashes every object file of its partners' areas in
the background (at most every 30 days per repository, rate-limited) and
reports the result in the control status (`scrub`, section 9.1). It
reports damage only: it never moves or deletes a partner's file. When
the owner repairs a reported object (its delete moves the damaged copy
into the hold), the report drops it.

A restore or snapshot list from a friend runs restic against the
friend's copy through the forwarder (section 9.3) with `--no-lock` and
`--no-cache`: nothing is written on the friend, and nothing is read from
the owner's local cache instead of the copy.

**Bringing a copy home** (after a box was replaced, section 11.2). The
new box first downloads one friend's copy of a set with plain `GET`s of
the storage protocol, into a work directory of its own for that friend:
`config`, then `keys`, `data`, `index`, `snapshots`, each object checked
against its SHA-256 name and listed size. After a damaged or missing
object nothing of a later type is fetched. The result must pass `restic
check` before it becomes the set's repository; a work directory that
fails it is removed (an object can have the right hash name and still
not be restic's). The other friends' copies of the same set, which may
hold newer snapshots, are then **merged**: their objects the local
repository lacks are fetched into a staging copy of it (hard links), the
staging copy must pass `restic check`, and only then are the new
objects moved into the local repository, keys and data before index
before snapshots. A friend whose copy does not pass stays "not merged",
and no delete is propagated to it until it does, so nothing newer than
what the owner has is ever deleted on a friend.

## 10. Rendezvous HTTP API

| Request | Result |
|---|---|
| `PUT /v1/mailbox/{mailbox_id}/{a\|b}` | 201 when stored, 200 for an exact repeat, 409 when the slot holds other content, 410 when deleted; at most 4096 bytes; expires 24 h after the first write |
| `GET /v1/mailbox/{mailbox_id}/{a\|b}?wait=N` | 200 with the body, 410 when deleted, 404 when absent: at once if the mailbox does not exist, otherwise after waiting up to N ≤ 60 seconds for the slot |
| `DELETE /v1/mailbox/{mailbox_id}` | 204 always; if the mailbox existed, leaves a deletion marker until its expiry |
| `PUT /v1/endpoints/{pair_id}/{a\|b}` | 204; at most 1024 bytes; expires after 30 days |
| `GET /v1/endpoints/{pair_id}/{a\|b}` | 200 with the body, or 404 |
| `GET /v1/info` | software, version, `api_versions`, `echo_ports`, limits |

- Errors are JSON `{"error": code, "message": text}`, with the statuses
  400, 404, 405, 409, 410, 413, 429 (with `Retry-After`), 500 and 503.
  Clients never follow redirects, because the URL carries a bearer ID.
- The two IDs are 256-bit bearer tokens. Knowing one is what allows reading
  or writing that entry.
- State is held in memory only, with a memory cap and per-IP rate limits.
  Each client (an IPv4 address or an IPv6 /48) may store at most 4 MiB,
  endpoint entries may fill at most three quarters of the memory cap, and
  long polls are held only on mailboxes that exist. Open connections are
  limited per client (64) and in total (20000), and idle ones close after
  30 seconds. A refused request gets 429 or 503 with `Retry-After`.
- The server logs no request paths, IDs or client IP addresses. It logs
  only hourly aggregate counts.

## 11. Ending a pairing, replacing a lost box

### 11.1 Unpair and the grace period

Either box can end a pairing on its own, also while the partner is
unreachable. From then on each box keeps the other's data **read-only**
(uploads and deletes are refused with `403`; reads, so restores, still
work), sends it nothing more, and tells the partner (`POST /v1/unpair`,
retried; or the partner learns it from the status report or a retired
blob). Each box then deletes the other's data **on its own clock**,
counted from when *it* recorded the end (never earlier than when the
pairing was made or when it last saw the partner): after the longer of
its grace period (30 days by default, 7 to 365) and the delete hold in
force (section 9.2), never while either side has frozen the area unless
its owner overrides the freeze (below), and, with "until approved", only
when its owner chooses "delete now". It also waits while a replacement
(section 11.2) or an undo is in progress. A time sent by the partner
never shortens anything.

The storing box's owner can also delete an ended pairing's data at once,
over a freeze, or end an active pairing and delete its data at once. The
other box is told (`POST /v1/removal`, section 9.1).

The box that ended the pairing can undo it while nothing was deleted:
it asks the partner (`POST /v1/unpair/cancel`), which agrees unless it
decided something itself. Once either side deleted, there is no way back
but a new pairing. When both sides have deleted (or 30 days after a box's
own deletion), the record is removed, the box writes a retired blob
(section 7) as its last blob, and stops publishing.

### 11.2 Replacing a lost box

The surviving partner (Bob) opens Alice's entry and chooses "Replace
Alice's server". This creates an ordinary-looking invite. Its slot `a` message has
`kind: "replace"`, and Bob's box remembers locally which pairing it
replaces. Alice pastes it into her new box and the exchange in section 6
runs. Replacing is also allowed while the pairing is in its grace period
after Alice's old box ended it, until anything was deleted.

**Recovery identity.** Each box with a household key (the key printed on
its recovery sheet) derives, for each friend, an Ed25519 key pair from
that key and the friend's public key (HKDF-SHA-256), and registers the
public key with that friend once (`POST /v1/recovery-identity`). Two
friends get different keys and cannot tell that they store for the
same household. The new box, which imported the sheet, derives the same
key pair and signs, in slot `b`'s `replace_proof`, the transcript

```
"bwf-replace-proof-v1" || 0x00 || mailbox_id || inviter public key
  || key_share_a || acceptor public key || key_share_b        (181 bytes)
```

so the proof is good for one invite only, binds both key shares (a man in
the middle who replaces a key share breaks the signature, so the
verification phrase's limit in section 12.2 does not apply), and binds
the key Bob will install. When Bob's box holds an identity it says so
(`replace_proof_required`) and refuses a reply without a valid proof; it
never lets a registered identity be skipped, also when the identity was
registered after the reply arrived. A pairing with no registered identity
(an older box, or one without a household key) can only be replaced
explicitly "without proof", where Bob's confirmation and the six words
are the only check.

**Confirmation.** A valid reply is stored as a candidate; nothing changes
until Bob confirms it on his box, after comparing the six words with
Alice by phone, within 24 hours. Then Bob's box, in one step:

- puts the new public key and the new `pair_secret` in the existing pairing,
  and keeps Alice's repository, quota and hold settings;
- removes the old key from WireGuard, so the old box can no longer connect;
- writes a retired blob `"replaced"` at the old `pair_id`, so the old box,
  if it comes back, learns that it was replaced;
- forgets what the old box told it about removals of Bob's data there and
  its set limit: the new box numbers its removal notices from 1 again.

Alice's new box adopts the hold setting and freeze her old box had asked
for, brings each backup set's copy home (section 9.5), and only then
resumes backups. Bob's own copies on Alice's lost box are uploaded again
to her new box. Alice's restic repository password is never involved and
never known to bwf.

### 11.3 Block

For a stolen box, Bob can block the pairing at once: the old key is
removed from WireGuard, one blob with no candidates is published, and
nothing more until he unblocks it or confirms a replacement. Alice's data
on his box is kept.

## 11A. Devices (clients)

A box can back up the other computers of its household, its *clients* in
the user's words, called devices here. A device runs the same `bwfd` in
**device mode** (`bwfd --mode client`); it is a WireGuard peer of
its one box, reached through the rendezvous from anywhere, and writes
into one backup set on that box. Friends see nothing new: device sets are
ordinary sets of the box and are mirrored to friends like any other. The
engineering contract is `docs/dev/contracts.md` §24. (This section is
numbered 11A so that the numbers of sections 12 to 14, which other
documents cite, stay as they were.)

### 11A.1 Roles

Each data directory has a role, `box` or `device`, stored in
`state.json` when the file is first written. `--mode` / `BWF_MODE` choose
it for a new data directory: `server` for a box (the default) or
`client` for a device (the older values `box` and `device` are accepted
too); afterwards the stored role decides, and a flag naming the other
role is refused at start. The one exception: `--mode client` on an empty box (no friends, invites, sets,
devices or household key) converts it to a device. Nothing converts a
device back.

A device runs the tunnel and discovery, and nothing else that a box runs:
no storage service, no control service, no mirrors. **Nothing listens in
a device's tunnel network stack**: it only dials its box's ports 8000 and
8001, so neither the box nor anyone else can open a connection into the
device. The local API refuses the other role's routes with
`409 wrong_role`.

### 11A.2 Enrolment

The box's owner adds a device by name (`bwf client add NAME`, or "Add a
client" on the web); the box shows a **device code** (a *connection
code* to the user)
modelled on the box invite: `bwfdev1:` followed by a 256-bit secret in
lowercase base32 (52 characters) and `@host[:port]` of the box's
rendezvous, for example
`bwfdev1:ibaueq2eivdeoscjjjfuytkoj5ifcustkrkvmv2ylfnfwxc5lzpq@rv.backupwithfriends.com`.
The code works once, for 24 hours by default (10 minutes to 24 hours on
request). A box invite given to a device, or a device code given to a
box, is refused with a message that says where it belongs.

HKDF-SHA256 (no salt, info `bwf-enrol-root-v2`) turns the secret into
the **enrolment root**, which never leaves either machine. HKDF-SHA256
derives from it the `mailbox_id` (info `bwf-enrol-mailbox-id-v1`) and
the `enrol_key` (info `bwf-enrol-key-v1`). The rendezvous sees only the
mailbox id, never the secret.

The exchange reuses the pairing mailbox of section 6 with the box in slot
a and the device in slot b. Messages are sealed as in section 6.1 with
`enrol_key` and their own associated data,
`"bwf-enrol-msg" || 0x00 || 0x01 || slot || mailbox_id`, so that a
pairing message never opens as an enrolment message or the reverse. They
carry the role (`box` in slot a, `device` in slot b), the WireGuard
public key, the enrolment protocol versions (`[1]`), an X25519 key share
and the software version; slot a also carries the box's display name and
the name it gave the device, slot b the device's operating system and
architecture. Nothing else: no host name, user name or path.

| Field | Slot | Meaning |
|---|---|---|
| `kind` | both | `"enrol"` |
| `role` | both | `"box"` in slot a, `"device"` in slot b |
| `wg_public_key` | both | the sender's WireGuard public key (base64) |
| `display_name` | a only | the box's display name |
| `device_name` | a only | the name the box's owner gave the device |
| `proto_versions` | both | enrolment protocol versions, currently `[1]` |
| `key_share` | both | the sender's X25519 key share (base64 of 32 bytes) |
| `software` | both | for example `bwf/0.1.0` |
| `os`, `arch` | b only | the device's Go `GOOS` and `GOARCH`, 1 to 16 characters of `a-z`, `0-9` and `_` |

The **device secret** is HKDF-SHA256 (info `bwf-device-v1`) over
`X25519(own share, other share) || key_share_a || key_share_b`. It takes
the place of the pair secret of section 5: `pair_id`, the two endpoint
keys and `wg_psk` derive from it exactly as there. The different info
string keeps device links and pairings apart even with the same shares.
The known-answer vectors are in `docs/dev/contracts.md` §24.19.4 and §29.3.

**No confirmation.** The box enrols the device as soon as the device's
answer arrives, and the device starts connecting as soon as its answer
is posted. Both screens show the six words of section 6.4, computed from
the two WireGuard public keys, for information only. The code is too
strong to guess, so only someone who has it can answer; the box then
tells its owner that a device joined (an event, and a notice for seven
days in `bwf status`, `bwf doctor` and the web pages) with the way to
remove it.

**Except a code that continues a set.** A code made to continue an
earlier device's set would hand over that set's history. The device that
uses it joins, but the box gives it no session, and so not the set's
password, until the box's owner confirms it after comparing the six
words; unconfirmed for seven days, the box removes it (contracts
§29.12).

### 11A.3 The device link

A device link is a pair of endpoint-blob slots at the rendezvous, as in
section 7, under the link's `pair_id` (box slot a, device slot b). Two
things differ from a pairing:

- the candidate source `local` is always published: the box publishes up
  to three LAN addresses (or its `local_endpoint` setting) so that a
  device at home connects without the internet; a device publishes its
  own. (A pairing carries them only between boxes on the same network,
  section 7.) Devices try them first, without the same-network test;
- the retired value `revoked` (device links only): the box's last blob when it removes the
  device, so the device stops trying and tells its user.

The device keeps the box's last candidates in its state, so it can find
the box on the LAN when the rendezvous is unreachable. It watches its
network interfaces and the wall and monotonic clocks every 5 seconds;
an interface change or a wake from sleep makes it re-read its candidates,
fetch the box's blob, install the candidates and send one hello with a
3-second timeout. The watch reinstalls the candidates itself, so that
the event is not delayed by a hello still waiting on the old path. The box never dials a device: it polls the device's
slot (every 30 s while the device's liveness pings do not reach it,
every 60 s after an hour without the device) and, when a newer blob
arrives, installs the device's addresses and turns on the peer's
keepalive for 10 minutes, which punches the box's side of a NAT. It
skips a newer blob only while the device's pings arrive and the device
is still at one of the addresses it publishes.

### 11A.4 Control routes and sessions

On the box's control API (section 9.1) a device's tunnel address gets
only `POST /v1/hello` and the device routes; a partner calling a device
route, or a device calling a partner route, gets `403 unknown_peer`.

| Route | Answer |
|---|---|
| `GET /v1/device/config` | the device's name, the box's name, the set id and label, whether the set is paused, the alert period |
| `GET /v1/device/status` | the box's view of the set: snapshots, size, last arrival, last prune, copies on friends, warnings |
| `POST /v1/device/session` `{"kind": "backup"\|"read"}` | a session: id, lease, renew interval, set id and label, and **the set's restic password** |
| `POST /v1/device/session/{id}/renew` | a new lease (`404` once the session is over or belongs to another device) |
| `POST /v1/device/session/{id}/end` | the run's result, snapshot, counts and sanitized error |

The password travels only inside the tunnel, for one session; the
device never stores it. A session holds a lease of 10 minutes, renewed
every 2. A box answers `409 busy` with a retry time while its retention
or a restore holds the set, and `409 paused` when its owner paused the
device's set. One backup session and two read sessions per device can be
open at once.

### 11A.5 Storage policy for devices

A device's address on the box's storage port (section 9.2) is served its
own set and nothing else, at the root path `/`. The policy is
**append-only**:

- without an open session every request is refused (`403`);
- a read session may read the config, keys, index, snapshots and data,
  and write and delete only lock files;
- a backup session may also add new data, index and snapshot files;
- nobody may delete or overwrite an existing file, write a key or the
  config, or reach another path. `POST /` (repository creation) is
  refused: the box initialises the repository itself.

Uploads count against the device's quota and the box-wide device cap
(both optional; the box may set a default limit that each new device
gets when it is added); a refusal is `507`. `GET /v1/device/status`
then also gives the device's limit (`quota_bytes`), what its set uses
(`used_bytes`) and why the box refused (`store_full`: `quota` or `cap`;
kept for 24 hours, cleared when the next backup session opens, when a
backup succeeds or when the limit changes), so the device can say in
words what is full and who can fix it. restic retries a `507` for many
minutes, so the device asks for this status every 10 seconds while it
backs up and stops restic as soon as the box reports a refusal. Small lock
files are exempt so that restores and listings still work on a full
repository.

On the device, restic reaches the box through a forwarder on
`127.0.0.1` that lives as long as one session and requires a random
32-byte token on the first request of each connection (HTTP Basic,
user `bwf`). restic gets the URL in its environment, never on its
command line.

### 11A.6 Retention of device sets

restic's `forget --keep-*` chooses by each snapshot's own time, which
the writer chooses. A device (or a thief with one) could write snapshots
dated in the future or back-dated, fill every retention bucket with them,
and make the box's own prune delete the genuine history. So the box plans
retention for a device set itself: it takes each snapshot's **arrival
time** (the modification time of its file on the box's disk, which the
device cannot set), keeps every snapshot whose claimed time is more than
24 hours before or 10 minutes after its arrival (and flags them), plans
`--keep-daily/weekly/monthly/yearly` over the others **by their arrival
times** (a snapshot back-dated into yesterday counts as today's), and runs
`restic forget <ids>` and `restic prune` under an exclusive lock with no
session open. The device itself can never delete anything; what the box
prunes stays on friends' mirrors for their delete hold (section 9.5).

## 12. Security properties and limits

### 12.1 What each party learns

| Party | Learns | Cannot |
|---|---|---|
| **Rendezvous operator** | both boxes' IP addresses and timing; that a mailbox's two slots, and a `pair_id`'s two slots, belong together; message and blob sizes | read pairing messages or endpoint blobs, learn any WireGuard key or the pair secret, insert itself into a pairing, read or change backup data. It *can* refuse service, delay or drop messages, serve the latest blob again (ignored, because the counter did not increase), or serve an older blob that the box has not seen yet instead of the latest (section 7); all of these only delay connecting. Its echo can also answer with a false observed address and a false mapping (see "Lying echo" in 12.3) |
| **Network observer** | that a box talks to the rendezvous (TLS) and to its partner (WireGuard); the echo exchange, which is unencrypted (the nonce and the observed address) | read anything inside TLS or WireGuard |
| **On-path attacker near a box** | the above; it can forge echo responses for requests it saw, and so can whoever controls the DNS answer for the rendezvous host (the echo address comes from DNS, which TLS does not protect) | make a box accept a false partner, because WireGuard authenticates every packet. A forged echo answer can publish a wrong address (a denial of service) and misdirect handshakes as under "Lying echo" (12.3) |
| **Partner** | your display name, public key, addresses (from the endpoint blob; your private IPv4 LAN addresses too when it is, or claims to be, behind the same public address, section 7) and repository metadata (size, timestamps; how many backup sets you keep there, by id only) | read your backup contents (restic encrypts them before upload) or learn your backup sets' labels, reach anything but the two in-tunnel ports, reach other partners. A malicious partner *can* make your box send WireGuard handshake packets to addresses it names while your tunnel to it is down (see "Where handshakes go" in 12.3) |
| **Someone who sees the invite string** (before or after it is used) | the display names, public keys, offered quotas and software versions in both pairing messages, while the mailbox exists (at most 24 hours) | learn the pair secret, `wg_psk`, the endpoint keys or the partners' addresses without replacing a key share, which the verification phrase shows (12.2). Before the invite is used, it *can* answer it first and so become the partner, visibly |

### 12.2 The invite string is the root secret

There is no password-authenticated key exchange in v1 (plan §14). The
consequences are:

- **Before use, the invite is a bearer credential.** Whoever pastes it
  first becomes the inviter's partner. The inviter sees that box's display
  name and the verification phrase.
- **Man in the middle.** An attacker who can read *and replace* the invite
  in the chat can pair with both people, each separately. The six-word
  verification phrase detects this. The acceptor reads the inviter's
  message before sending its own, so the attacker must fix the key it shows
  the acceptor before learning the acceptor's key. Matching the two phrases
  then takes a second-preimage search over 48 bits, a large amount of key
  generation, while the invite is still valid. Comparing the phrase over a
  phone call is recommended.
  This does not hold against a well-funded attacker: about 2^48 X25519 key
  generations within the invite's lifetime is a lot of computing, but it
  can be rented, and faster methods (incremental key generation, GPUs)
  exist. The phrase makes the attack large and deliberate, not impossible.
  A future version may add a commit-then-reveal step to close this.
- **Passive attacker holding the invite and the rendezvous traffic.**
  Someone who holds the invite string *and* the stored mailbox contents
  (for example, a rendezvous operator who can also read the chat, or anyone
  who reads the invite and polls the mailbox) can decrypt both pairing
  messages. That gives them the display names, public keys and the two
  public key shares, but **not** `pair_secret`: that needs one of the two
  private key shares, which never leave the boxes (section 5). So they
  cannot derive `wg_psk` or the endpoint keys, cannot read the partners'
  addresses, and cannot forge endpoint blobs. To get the pair secret they
  must replace a key share during pairing, which is the man-in-the-middle
  case above. Even with the pair secret they could not read or join the
  tunnel, because WireGuard's handshake also requires each box's private
  key. The preshared key is also a hedge against a future quantum attack on
  Curve25519 by someone who recorded the traffic; such an attacker, if it
  also recorded the pairing messages, could compute the X25519 step too.

### 12.3 Other properties

- **Single use and expiry.** The inviter accepts exactly one reply and then
  deletes the mailbox; the rendezvous marks it as used. Invites expire
  after 24 hours on both the box and the rendezvous; a reply read after
  that is not used. An acceptor's pairing that the inviter never confirms
  (its partner never publishes an address) is removed after 48 hours.
  Cancelling an invite whose reply has already arrived completes the
  pairing instead, and says so.
- **Crossed invites.** If two people invite each other and each accepts
  the other's invite at the same time, both boxes keep the pairing made
  from the invite of the box whose public key is smaller.
- **Authenticated encryption.** Pairing messages and endpoint blobs are
  authenticated. Changing any byte, or moving a message to the other slot or
  to another mailbox or pairing, is detected and rejected, and so is
  replaying an endpoint blob older than the last one the box accepted
  (section 7).
- **Secrets at rest.** `state.json` holds:
  - the box private key;
  - each pairing's `pair_secret`;
  - for pending invites, the invite secret and this box's secret share
    (the private half of its key share, used once when the reply arrives).

  It is written atomically with mode 0600 in a 0700 directory. Secrets are
  never written to logs. The software's types print a placeholder in place
  of any secret.
- **Where handshakes go.** While a tunnel is down, a box sends each
  WireGuard handshake initiation (148 bytes, one every 5 seconds, for as
  long as the tunnel stays down) to every address in its partner's blob.
  A malicious or compromised partner chooses those addresses. The box
  refuses loopback, link-local, broadcast, multicast and reserved
  addresses, and uses at most 8 addresses (at most 2 per family from a
  DNS name), so the partner can direct at most about 8 initiations every
  5 seconds (under 250 bytes per second) from the victim box's address to
  hosts it chooses, including hosts on the victim's own private LAN. It
  controls neither the content (a WireGuard initiation) nor any reply,
  and by publishing new blobs it can change the targets on every fetch.
  This is a nuisance, not a breach; a later version may slow down
  addresses that never answer.
- **Lying echo.** The observed address a box publishes is whatever the
  echo answered, checked only by the probe nonce and the echo's source
  address. The rendezvous operator, an on-path attacker that sees the
  probes, or whoever controls the DNS answer for the rendezvous host can
  therefore make a box publish a false address and a false NAT mapping.
  The effects: partners whose tunnel is down send handshakes there (as
  above, bounded), and the "not connected" explanations on both sides may
  be wrong. The last address that worked is still tried, and the
  partner's own published addresses are unaffected. The operator can
  refuse service anyway; this adds the ability to misdirect handshakes
  and diagnostics, not to read or join anything.
- **A partner's reach.** Inside the tunnel a partner reaches only ports
  8000 and 8001 of this box. The box's network stack does not forward, so
  packets a modified partner sends to another partner's tunnel address
  through this box go nowhere, and a packet whose source address is not
  the sender's own `/128` is dropped by WireGuard. Tests check both at
  the receiving side, from a partner whose WireGuard routes every address
  to the box.
- **Storage abuse.** A partner can fill the quota it was offered and no
  more, counted in 4 KiB blocks per file and capped in number of files,
  so tiny files cannot use more disk or inodes than the quota allows. It
  cannot overwrite stored objects, and its deletes only move objects
  into the hold, from where they are deleted after the hold period, or
  by the storing box's owner's approval or removal (also over a freeze,
  reported to the partner), and never while frozen otherwise. A partner
  that deletes a large share of its data within 24 hours (more than 20 %
  by default, more than 10 GiB, more than 100 snapshot files of one
  backup, or any key file), or more than 20 % of its data within 7 days,
  raises an alert on both boxes.
  It can
  hold at most 32 connections, and an upload that stalls for 2 minutes is
  dropped. It can read back only its own repository, which restic
  encrypts.
- **Hostile display names.** Display names with control characters or
  bidirectional-override characters are rejected, so a partner cannot
  inject terminal escape sequences or spoof text in the UI.

### 12.4 Devices (section 11A)

- **Someone who sees the device code** can use it before the real
  device does, until it expires. They get a new, empty set of their own
  on the box, up to its storage limit, which they can only add to; none
  of the owner's data. The real device's attempt then fails, and the box
  tells its owner at once, with "Not yours? Remove it: bwf client revoke
  NAME". A code made to continue an earlier device's set is the
  exception: it gives that set's history, so keep such a code private
  and short.
- **A malicious rendezvous** sees the mailbox id, sealed messages and
  blobs, and the addresses that contact it. It cannot guess a 256-bit
  code, so it cannot read or answer an enrolment. It never sees the
  device secret, the set password (which travels only in the tunnel) or
  a WireGuard key.
- **A stolen device, until it is revoked**, can open sessions and so
  read the device's backup history, including files deleted from the
  device before the theft (full-disk encryption on the device prevents
  this). It can append junk up to the device's quota and the box's
  device cap (both off by default). It **cannot** delete or overwrite
  anything in the set, write keys or the config, reach the box's other
  sets, its partners' areas, its web UI or local API, or any friend.
  Forged snapshot times cannot steer the box's retention (section
  11A.6); a misleading index written with the password could in theory
  bait a prune, and what any prune deletes stays on friends' mirrors for
  their hold. After the revoke the device's key cannot complete a
  handshake, its sessions end and its storage connections are closed.
- **Malware on an enrolled device** has the same reach towards the box,
  and can read the device's files directly.
- **Other accounts on the device** cannot read the data directory
  (0700) or the socket. The device's web UI listens on loopback only
  (127.0.0.1 by default; a network address needs `--web-allow-remote`
  and then uses HTTPS) and asks for the admin password, set at the
  first visit with the one-time setup token from the log or the socket,
  as a box's does; another account that reaches the port cannot sign in
  without it. On loopback the pages are **plain HTTP**: the password and
  the session cookie (`bwf_session`, HttpOnly, SameSite=Strict, not
  Secure) cross loopback in clear, readable only with administrator
  rights. Only `localhost` and loopback addresses pass the Host check
  (no DNS rebinding), and forms need the CSRF token and a matching
  Origin. **Residual:** browsers do not isolate cookies by port, so the
  cookie is also sent to any other web server on `localhost` that the
  same browser visits; a local program running such a server could
  replay it to the device's port while the session lives (30 minutes
  idle, 12 hours at most). Signing out, a password change or a restart
  ends the session. A session forwarder needs its per-session token, which is never on
  a command line.
- **A compromised box** can always read its household's backups. It
  cannot choose which files a device sends (folders and schedule are set
  on the device), start a run, or open a connection into the device.
- **A lost box:** the device set's history survives as its copies on
  friends and is recovered with the household sheet, adopted as a device
  set without a device, and continued by enrolling the device again. A
  set is recognised as a device's by any of its snapshots that carries
  the device tag, so a thief's untagged snapshot cannot make it look
  like a box's own set.
- **A revoked device's set** stays on the box as an ordinary set: the
  box keeps applying its retention (by arrival times) and its periodic
  checks, and keeps copying it to friends.
- **A friend** stores a device set as one more set id, with no hint that
  it belongs to a device.

### 12.5 The one-time sign-in link (bwf-tray, `bwf web open`)

"Open bwf" in `bwf-tray` and `bwf web open` open the web UI signed in
without the password, with a link that only the local API socket mints
(`POST /v1/web/signin-link`, contracts §26.8). Whoever can open the
socket can already replace the admin password, so the link gives such a
caller nothing new; the rules below cover the link after it leaves the
socket.

- **The token:** 32 random bytes (256 bits), base64url, in
  `/signin?token=…`. The web server keeps only its SHA-256, the origin
  and the expiry. It works **once**, for **60 seconds**; at most four are
  pending (a fifth drops the oldest); a password change, `bwf web
  logout-all` and a restart of `bwfd` void them all. Before a password
  exists the link is a **setup link** (contracts §28.2): see below.
- **The page to open:** the request may name a page of the web UI
  (`{"next":"/snapshots"}`): a path of at most 128 bytes of `a`–`z`,
  `0`–`9`, `/`, `-` and `_`, without `//`. Anything else is a `400`. The
  page is stored with the token's hash and is never in the URL, so it
  cannot be changed by whoever sees the link, and it cannot lead to
  another site. An older `bwfd` refuses the key; `bwf` and the tray then
  ask again without it.
- **Bound to this computer:** the link's origin is a loopback address
  (`127.0.0.1` or `[::1]` and the UI's port); a UI that listens only on
  a network address gets no link. The request's scheme and `Host`,
  port included (no port means the scheme's default, 80 or 443), must
  equal that origin, and the connection must come from loopback.
- **Bound to this account (Linux and macOS):** process arguments are
  readable by every account on Linux, and on macOS too, so another account could read the link from
  the opener's command line. The web UI therefore looks up the
  browser's connection in the kernel's TCP table (`/proc/net/tcp`,
  `/proc/net/tcp6`; on macOS the sysctl `net.inet.tcp.pcblist64`) and accepts the link only when that socket belongs
  to the account that asked for the link: the user id of the local API
  caller, read from its socket (`SO_PEERCRED`; `LOCAL_PEERCRED` on macOS). That is right also when
  `bwfd` runs as a service account of its own while the person's tray
  and browser run as theirs, and on a box installed from a package,
where every member of the group `bwf` may open the socket
(`/run/bwf/bwfd.sock`, mode 0660): each member's link works only in
that member's own browser. Anything else (another uid, no match, an
  unreadable table) refuses it. Windows hides another account's
  process arguments from a standard account; that is relied on, not
  verified here.
- **Refusals never spend the link:** a wrong origin, a request that is
  not a navigation (`Sec-Fetch-Mode` other than `navigate`, for example
  an image load from a web page), or another account's browser are
  refused and the link still works for the owner's browser. Only the
  successful exchange deletes it.
- **What the link grants:** a new signed-in session, as after the
  password, but without the "password just entered" credit: actions that
  ask for the password still ask. The answer is a page with a meta
  refresh, sent with `Referrer-Policy: no-referrer`, so the spent token
  leaves the address bar and is sent nowhere as a `Referer`.
- **A setup link** (no admin password yet; the answer has
  `"setup": true`): the exchange makes no signed-in session. It gives a
  new anonymous session (a new cookie) a **setup grant** for 10 minutes:
  `/setup` then asks only for the new password, with no setup token and
  no rate-limit charge (no secret is checked; the form needs the
  session's CSRF token). The kind is fixed when the link is made, so a
  link made after a password exists can never set one. The password is
  stored only if none exists yet. Every password set (the setup page,
  `bwf web password`, a change on the web) voids every link and grant.
  The setup token keeps working.
- **Never written down:** the token is not logged, not printed by `bwf`
  or the tray, and not in any error text. `/signin` charges no
  rate-limit bucket (a 256-bit token cannot be guessed; charging would
  let any page delay the owner's password sign-in).

**Residuals:** in a container or another network namespace (a box in
Docker) the browser's connection is not loopback there, so the link is
refused and the password page is shown. On a box with HTTPS, the
browser's warning for its self-signed certificate may take longer than
60 seconds to click through; the link then expires (the next one works
once the browser remembers the exception). An administrator or root on
the computer can read other accounts' process arguments, and the data
directory anyway.

## 13. Versioning

| Part | Version marker | Negotiation |
|---|---|---|
| Invite string | prefix `bwf1:` | `bwf<N>:` gives "this invite uses invite format N, but this version of bwf understands format 1; update bwf on this server" |
| Pairing message and endpoint blob envelope | leading format byte `0x01`, bound in the AD | an unknown byte is rejected with a message naming it |
| Pair protocol (key schedule after pairing, blob format) | `proto_versions` in the pairing message | highest common version; a clear error naming both lists. Additions within version 1 (the replace fields, the retired blob) are optional fields older readers ignore; the `local` source in a pairing's blob (boxes on the same network, section 7) is refused by builds older than it, none of which was released |
| Control API | `control_versions` in `POST /v1/hello` | highest common version; 409 naming both lists. Features within version 1 are announced in the status answer (`hold`, `lifecycle`) |
| Rendezvous API | path prefix `/v1/`; `api_versions` from `/v1/info` (kept at that path forever) | the box checks for 1 and otherwise names both lists |
| Enrolment protocol (devices, section 11A) | `proto_versions` in the enrolment message | highest common version (this version sends `[1]`); the device that finds none still posts its reply, so the box shows the same error |
| State file | `schema_version` | automatic migration forward, with a backup; a newer file is refused |

## 14. Test vectors

Known-answer vectors for every derivation and both envelopes are in
`docs/dev/contracts.md` §16; those for the recovery identity and the
replace proof are in §22.16. They come from the Go standard library HKDF and
X25519 (the key shares are the RFC 7748 §6.1 test keys) and
`x/crypto` XChaCha20-Poly1305, and the unit tests check them. An
independent implementation should reproduce them byte for byte.
