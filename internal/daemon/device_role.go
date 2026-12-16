package daemon

// The device role (contracts §24.3.6, §24.5.2, §24.5.4, §24.5.5, §24.9):
// enrolment, the link to the box, the net watch, the runner and the
// device's own local API routes. A device listens on nothing inside the
// tunnel: it only dials [box]:8000 and [box]:8001.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/backupwithfriends/bwf/internal/control"
	"github.com/backupwithfriends/bwf/internal/folders"
	"github.com/backupwithfriends/bwf/internal/forwarder"
	"github.com/backupwithfriends/bwf/internal/localapi"
	"github.com/backupwithfriends/bwf/internal/pairing"
	"github.com/backupwithfriends/bwf/internal/rendezvous"
	"github.com/backupwithfriends/bwf/internal/restic"
	"github.com/backupwithfriends/bwf/internal/restoreplan"
	"github.com/backupwithfriends/bwf/internal/state"
	"github.com/backupwithfriends/bwf/internal/tunnel"
)

// Device constants (contracts §24.18).
const (
	maxLsEntries       = 5000
	deviceBusyRetryFor = 30 * time.Minute
	deviceBusyRetryMax = 5 * time.Minute
	maxRetriesPerSlot  = 3
	boxViewEvery       = 15 * time.Minute
	devicePublishMin   = 30 * time.Second
	deviceProbeMin     = 10 * time.Second
)

// deviceFullPoll is how often a running backup asks the box whether it
// refused an upload for lack of space (contracts §25.2). restic retries
// a 507 with back-off for many minutes; the device stops it instead and
// says why. A variable for tests.
var deviceFullPoll = 10 * time.Second

// deviceSide is the device's in-memory state.
type deviceSide struct {
	mu       sync.Mutex
	linkStop context.CancelFunc
	linkDone chan struct{}
	// A network event nudges the fetch loop and the hello loop, each
	// through its own channel (capacity 1), so that one loop can never
	// take the other's token (contracts §24.5.5).
	fetchEvent chan struct{}
	helloEvent chan struct{}
	downKick   chan struct{} // capacity 1: the tunnel went down: fetch fast now
	runKick    chan string
	hs         *handshakeClock
	helloAt    time.Time // monotonic: the last answered hello
	misses     int
	connected  bool
	lastErr    string
	boxSW      string
	seenAt     time.Time // wall clock of the last answered hello (the view's last_seen_at)
	fastUntil  time.Time // monotonic: fast fetches after an event
	published  []pairing.Candidate
	pubAt      time.Time

	boxView     *localapi.DeviceBoxView
	unsupported bool
	boxPaused   bool
	oldDays     int
	// awaiting: the box's owner has not confirmed this device yet
	// (contracts §29.12), as the box last said; confirmPollAt is when
	// the device last asked again.
	awaiting      atomic.Bool
	confirmPollAt time.Time

	run     localapi.DeviceRunInfo
	running bool
	runStop context.CancelFunc
	waiting string // the kind of a run waiting for the box
	retries int
	retryAt time.Time
	next    time.Time // the next scheduled run (with its jitter)
	nextKey string    // the schedule next was computed for
}

// awaitingText says that the box's owner has not confirmed this device
// (contracts §29.12).
func awaitingText(box string) string { return "Waiting for " + box + " to confirm this computer" }

// pollConfirm asks the box again, at most every DeviceConfirmPoll,
// whether its owner confirmed this device.
func (d *Daemon) pollConfirm(ctx context.Context) {
	d.dev.mu.Lock()
	due := d.now().Sub(d.dev.confirmPollAt) >= d.timing.DeviceConfirmPoll
	if due {
		d.dev.confirmPollAt = d.now()
	}
	d.dev.mu.Unlock()
	l := d.store.Get().DeviceLink
	if !due || l == nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if cfg, err := d.control.DeviceConfig(cctx, tunnel.DeriveAddress(l.BoxPublicKey)); err == nil {
		d.dev.awaiting.Store(cfg.AwaitingConfirm)
		if !cfg.AwaitingConfirm {
			d.event(evDevice, "", l.BoxName, "%s confirmed this computer. Backups continue its set.", l.BoxName)
		}
	}
}

// ---- Enrolment (§24.3.6)

func (d *Daemon) linkView(l *state.DeviceLink) localapi.DeviceEnrolment {
	if l == nil {
		return localapi.DeviceEnrolment{State: localapi.LinkNone}
	}
	e := localapi.DeviceEnrolment{State: l.State, BoxName: l.BoxName, DeviceName: l.DeviceName,
		BoxPublicKey: l.BoxPublicKey.String(), Rendezvous: l.Rendezvous, CreatedAt: l.CreatedAt}
	// The six words, for information (contracts §29): the box shows the
	// same on the device's page.
	if w, err := pairing.VerificationPhrase(l.BoxPublicKey, d.ownPub); err == nil {
		e.Words = w
	}
	switch l.State {
	case state.LinkConfirmNeeded:
		e.ExpiresAt = l.ExpiresAt
	case state.LinkWaitingBox:
		e.ExpiresAt = d.pendingLinkEnd(l)
	case state.LinkActive:
		e.AwaitingConfirm = d.dev.awaiting.Load()
	}
	return e
}

// pendingLinkEnd is when the device gives up a waiting_box link, one that
// has posted its answer and waits to connect: EnrolWait after the answer,
// longer than any code lives, since a box that was offline reads the
// answer when it is back, until the code expires (contracts §29).
func (d *Daemon) pendingLinkEnd(l *state.DeviceLink) time.Time {
	return l.CreatedAt.Add(d.timing.EnrolWait)
}

func (d *Daemon) handleEnrolStatus(_ http.ResponseWriter, _ *http.Request) (any, error) {
	l := d.store.Get().DeviceLink
	if l == nil {
		return nil, notFound("this computer is not connected with a server (bwf connect CODE)")
	}
	return d.linkView(l), nil
}

// handleEnrol is POST /v1/enrol.
func (d *Daemon) handleEnrol(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req localapi.EnrolRequest
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	ctx := r.Context()
	// 1.
	code, err := pairing.ParseDeviceCode(req.Code)
	if err != nil {
		return nil, pairingFailed(err.Error())
	}
	if l := d.store.Get().DeviceLink; l != nil && l.State != state.LinkRevoked {
		if !req.ReplacePending || !pendingLink(l) {
			return nil, enrolConflict(l)
		}
		// One call ends the pending enrolment and starts the new one
		// (contracts §28.1.3).
		if _, err := d.endPending(); err != nil && !errors.Is(err, errNoChange) {
			return nil, err
		}
	}
	// 2. The rendezvous from the code.
	addr, err := rendezvous.ParseAddress(code.HostPort())
	if err != nil {
		return nil, pairingFailed("the code's meeting point address is invalid: " + err.Error())
	}
	if ours, _, err := d.ownRendezvous(); err == nil && ours.Host == addr.Host && ours.Port == addr.Port {
		addr = ours // the device's own setting decides http (tests, a private rendezvous)
	}
	rv := d.client(addr)
	if err := d.checkRendezvous(ctx, rv, addr); err != nil {
		return nil, err
	}
	// 3.
	root := pairing.DeriveEnrolRoot(code.Secret)
	mailbox, key := pairing.DeriveEnrolKeys(root)
	body, err := rv.GetMailbox(ctx, mailbox, rendezvous.SlotA, 0)
	switch {
	case errors.Is(err, rendezvous.ErrNotFound):
		return nil, pairingFailed("connection code not found: it may have been used already, cancelled or expired, or a character is wrong; make a new one on the server")
	case errors.Is(err, rendezvous.ErrGone):
		return nil, pairingFailed("this connection code has already been used, cancelled or has expired")
	case err != nil:
		return nil, rendezvousError(err)
	}
	// 4.
	msg, err := pairing.OpenEnrolMessage(key, mailbox, pairing.SlotA, body)
	if err != nil {
		return nil, pairingFailed("could not read the server's message; check the code")
	}
	if msg.PublicKey == d.ownPub {
		return nil, pairingFailed("the server's message carries this computer's own key")
	}
	share, err := pairing.NewSecretShare()
	if err != nil {
		return nil, err
	}
	// 5.
	v, verr := pairing.NegotiateVersion(pairing.EnrolProtoVersions, msg.ProtoVersions)
	msgB, err := pairing.SealEnrolMessage(key, mailbox, pairing.SlotB, pairing.EnrolMessage{
		Role: pairing.EnrolRoleDevice, PublicKey: d.ownPub, ProtoVersions: pairing.EnrolProtoVersions,
		KeyShare: share.KeyShare(), Software: d.software, OS: runtime.GOOS, Arch: runtime.GOARCH,
	})
	if err != nil {
		return nil, err
	}
	if verr != nil {
		_ = rv.PutMailbox(ctx, mailbox, rendezvous.SlotB, msgB)
		return nil, pairingFailed("the server speaks no common connection protocol version; update the older side")
	}
	// 6.
	ds, err := pairing.DeriveDeviceSecret(share, pairing.SlotB, msg.KeyShare)
	if err != nil {
		return nil, pairingFailed("the server's message is invalid")
	}
	// 7.
	now := d.now().UTC()
	link := &state.DeviceLink{
		State: state.LinkConfirmNeeded, BoxPublicKey: msg.PublicKey, BoxName: msg.DisplayName, DeviceName: msg.DeviceName,
		DeviceSecret: state.PairSecret(ds), Rendezvous: addr.String(), ProtoVersion: v, CreatedAt: now,
		ExpiresAt: now.Add(d.timing.EnrolPost), Setup: &state.DeviceSetup{MessageB: msgB},
	}
	if err := d.store.Update(func(s *state.State) error {
		if s.DeviceLink != nil && s.DeviceLink.State != state.LinkRevoked {
			return enrolConflict(s.DeviceLink)
		}
		s.DeviceLink = link
		if s.Device == nil {
			s.Device = &state.DeviceConfig{Sources: []string{}, Excludes: []string{}, Schedule: defaultDeviceSchedule()}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	// 8.
	err = rv.PutMailbox(ctx, mailbox, rendezvous.SlotB, msgB)
	switch {
	case err == nil:
		d.answerPosted()
	case errors.Is(err, rendezvous.ErrConflict), errors.Is(err, rendezvous.ErrGone):
		_ = d.store.Update(func(s *state.State) error { s.DeviceLink = nil; return nil })
		return nil, pairingFailed("this connection code has already been used")
	default:
		d.spawn(func() { d.retrySlotB(d.runCtx, rv, mailbox, msgB) })
		return nil, rendezvousError(errors.New("saved; bwfd keeps trying to reach the meeting point"))
	}
	// 9.
	return d.linkView(d.store.Get().DeviceLink), nil
}

// ownRendezvous is the device's own rendezvous setting (not the link's).
func (d *Daemon) ownRendezvous() (rendezvous.Address, string, error) {
	s := d.cfg.Rendezvous
	if s == "" {
		s = d.store.Get().Settings.Rendezvous
	}
	a, err := rendezvous.ParseAddress(s)
	return a, s, err
}

// answerPosted moves the link on once slot b is stored (contracts §29):
// there is no confirmation, so the device starts connecting at once.
func (d *Daemon) answerPosted() {
	var box string
	err := d.store.Update(func(s *state.State) error {
		l := s.DeviceLink
		if l == nil || l.State != state.LinkConfirmNeeded {
			return errNoChange
		}
		l.State, l.Setup, l.ConfirmedAt, l.ExpiresAt = state.LinkWaitingBox, nil, d.now().UTC(), time.Time{}
		box = l.BoxName
		return nil
	})
	if err != nil {
		return
	}
	d.event(evDevice, "", box, "Connecting to %s: this computer answered its code.", box)
	d.startBoxLink()
}

// retrySlotB posts slot b again until it is stored or the link expires.
func (d *Daemon) retrySlotB(ctx context.Context, rv *rendezvous.Client, mailbox pairing.MailboxID, msgB []byte) {
	wait := 30 * time.Second
	for {
		l := d.store.Get().DeviceLink
		if l == nil || l.Setup == nil || !d.now().Before(l.ExpiresAt) {
			return
		}
		if !sleep(ctx, wait) {
			return
		}
		err := rv.PutMailbox(ctx, mailbox, rendezvous.SlotB, msgB)
		switch {
		case err == nil:
			d.answerPosted()
			return
		case errors.Is(err, rendezvous.ErrConflict), errors.Is(err, rendezvous.ErrGone):
			// An earlier try may have been stored, and the box may have
			// enrolled this device and removed the mailbox: try to
			// connect; the link ends at its time if the box never answers.
			d.answerPosted()
			return
		}
		wait = max(min(wait*2, 5*time.Minute), rendezvousBackoff(err))
	}
}

// handleEnrolConfirm is POST /v1/enrol/confirm, a route of earlier
// builds (contracts §29): the device goes on once its answer is posted.
func (d *Daemon) handleEnrolConfirm(_ http.ResponseWriter, _ *http.Request) (any, error) {
	return nil, gone(confirmGone)
}

// pendingLink reports an enrolment in progress (not finished on both
// sides).
func pendingLink(l *state.DeviceLink) bool {
	return l != nil && (l.State == state.LinkConfirmNeeded || l.State == state.LinkWaitingBox)
}

// enrolConflict is the 409 of POST /v1/enrol with a link (contracts
// §28.1.3). A revoked link does not conflict: enrolling replaces it.
func enrolConflict(l *state.DeviceLink) error {
	box := l.BoxName
	if box == "" {
		box = "its server"
	}
	if pendingLink(l) {
		return conflict("this computer is still connecting to " + box + " (since " + l.CreatedAt.UTC().Format("2006-01-02 15:04 MST") +
			"): to use a new code, cancel that first: bwf connect --cancel, or Cancel and start again in bwf")
	}
	return conflict("this computer is already connected to " + box + "; to connect it to another server, run bwf connect --forget first")
}

// endPending removes an enrolment in progress, as cancel does, and
// returns the link it removed. It returns errNoChange when there is none.
func (d *Daemon) endPending() (state.DeviceLink, error) {
	var link state.DeviceLink
	err := d.store.Update(func(s *state.State) error {
		l := s.DeviceLink
		if !pendingLink(l) {
			return errNoChange
		}
		link = *l
		s.DeviceLink = nil
		return nil
	})
	if err != nil {
		return link, err
	}
	d.stopBoxLink()
	_ = d.tun.RemovePeer(link.BoxPublicKey)
	d.event(evDevice, "", link.BoxName, "The connection with %s was cancelled.", link.BoxName)
	return link, nil
}

// handleEnrolCancel is POST /v1/enrol/cancel.
func (d *Daemon) handleEnrolCancel(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req struct{}
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	l := d.store.Get().DeviceLink
	if l == nil {
		return nil, notFound("there is no connection")
	}
	if !pendingLink(l) {
		return nil, conflict("the connection is finished; to disconnect from " + l.BoxName + ", use bwf connect --forget (or Forget this server in bwf's Settings)")
	}
	if _, err := d.endPending(); err != nil && !errors.Is(err, errNoChange) {
		return nil, err
	}
	return nil, nil
}

// handleEnrolForget is POST /v1/enrol/forget: it ends a finished link
// (its folders and schedule stay) and also an enrolment in progress
// (contracts §28.1.3).
func (d *Daemon) handleEnrolForget(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req struct{}
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	l := d.store.Get().DeviceLink
	if l == nil {
		return nil, conflict("this computer is not connected to a server; there is nothing to forget")
	}
	if pendingLink(l) {
		if _, err := d.endPending(); err != nil && !errors.Is(err, errNoChange) {
			return nil, err
		}
		return nil, nil
	}
	var link state.DeviceLink
	err := d.store.Update(func(s *state.State) error {
		l := s.DeviceLink
		if l == nil {
			return conflict("this computer is not connected to a server; there is nothing to forget")
		}
		link = *l
		s.DeviceLink = nil
		return nil
	})
	if err != nil {
		return nil, err
	}
	d.stopBoxLink()
	_ = d.tun.RemovePeer(link.BoxPublicKey)
	d.event(evDevice, "", link.BoxName, "This computer forgot %s. Its folders and schedule are kept for a new connection.", link.BoxName)
	return nil, nil
}

// ---- The link to the box (§24.5.2, §24.5.4, §24.5.5)

func (d *Daemon) boxKeys(l *state.DeviceLink) pairing.PairKeys {
	return pairing.DerivePairKeys(pairing.PairSecret(l.DeviceSecret))
}

// startBoxLink adds the box's peer, installs the persisted candidates and
// starts the link's loops (a waiting_box or active link).
func (d *Daemon) startBoxLink() {
	d.stopBoxLink()
	st := d.store.Get()
	l := st.DeviceLink
	if l == nil || (l.State != state.LinkWaitingBox && l.State != state.LinkActive) {
		return
	}
	keys := d.boxKeys(l)
	if err := d.tun.AddPeer(tunnel.PeerConfig{PublicKey: l.BoxPublicKey, PresharedKey: keys.WireGuardPSK, PersistentKeepalive: -1}); err != nil {
		d.log.Warn("could not add the server's peer", "err", err)
		return
	}
	rv, err := d.clientFor(l.Rendezvous)
	if err != nil {
		return
	}
	ctx, cancel := context.WithCancel(d.runCtx)
	done := make(chan struct{})
	d.dev.mu.Lock()
	d.dev.linkStop, d.dev.linkDone = cancel, done
	d.dev.hs = newHandshakeClock(time.Now())
	d.dev.connected, d.dev.misses = false, 0
	d.dev.fastUntil = time.Now().Add(d.timing.EventFastWindow)
	d.dev.mu.Unlock()
	d.installBoxCandidates(ctx, l)
	bl := &boxLink{d: d, pub: l.BoxPublicKey, addr: tunnel.DeriveAddress(l.BoxPublicKey), keys: keys, rv: rv}
	if !d.spawn(func() {
		defer close(done)
		var wg sync.WaitGroup
		for _, fn := range []func(context.Context){bl.publishLoop, bl.fetchLoop, bl.helloLoop} {
			wg.Add(1)
			go func() { defer wg.Done(); fn(ctx) }()
		}
		wg.Wait()
	}) {
		cancel()
		close(done)
	}
	d.kickDiscovery()
}

func (d *Daemon) stopBoxLink() {
	d.dev.mu.Lock()
	stop, done := d.dev.linkStop, d.dev.linkDone
	d.dev.linkStop, d.dev.linkDone = nil, nil
	d.dev.connected = false
	d.dev.mu.Unlock()
	if stop != nil {
		stop()
		<-done
	}
}

// boxConnected reports whether the box answered a hello recently and the
// tunnel has not been declared down.
func (d *Daemon) boxConnected() bool {
	d.dev.mu.Lock()
	defer d.dev.mu.Unlock()
	return d.dev.connected
}

// installBoxCandidates installs the persisted candidate set (at start and
// at every network event, also while up).
func (d *Daemon) installBoxCandidates(ctx context.Context, l *state.DeviceLink) {
	var cands []pairing.Candidate
	for _, c := range l.BoxCandidates {
		cands = append(cands, pairing.Candidate{Addr: c.Addr, Source: pairing.CandidateSource(c.Source)})
	}
	var confirmed netip.AddrPort
	if l.ConfirmedEndpoint != "" {
		confirmed, _ = netip.ParseAddrPort(l.ConfirmedEndpoint)
	}
	set := deviceCandidateSet(ctx, confirmed, cands, d.cfg.AcceptLoopbackPeers)
	if len(set) == 0 {
		return
	}
	if err := d.tun.SetPeerCandidates(l.BoxPublicKey, set); err != nil {
		return
	}
	// Turning the keepalive on from off kicks a handshake (§24.5.6).
	_ = d.tun.SetPeerKeepalive(l.BoxPublicKey, 0)
	_ = d.tun.SetPeerKeepalive(l.BoxPublicKey, deviceKeepalive)
	d.log.Debug("trying the server at its addresses", "addresses", set)
}

type boxLink struct {
	d    *Daemon
	pub  tunnel.PublicKey
	addr netip.Addr
	keys pairing.PairKeys
	rv   *rendezvous.Client
}

func (b *boxLink) publishLoop(ctx context.Context) {
	d := b.d
	d.waitFirstDiscovery(ctx, d.timing.FirstPublishWait)
	for {
		wait := jitter(d.timing.Publish)
		if err := b.publish(ctx, false); err != nil {
			if ctx.Err() != nil {
				return
			}
			wait = max(jitter(d.timing.PublishRetry), rendezvousBackoff(err))
		}
		if !sleep(ctx, wait) {
			return
		}
	}
}

// deviceCandidates: observed addresses, then local candidates (at most 3).
func (d *Daemon) deviceCandidates() []pairing.Candidate {
	var out []pairing.Candidate
	_, _, observed := d.netSnapshot()
	for _, ap := range observed {
		if len(out) == pairing.MaxCandidates-3 {
			break
		}
		out = append(out, pairing.Candidate{Addr: ap.String(), Source: pairing.SourceObserved})
	}
	for i, ap := range d.localAddrs() {
		if i == 3 {
			break
		}
		out = append(out, pairing.Candidate{Addr: ap.String(), Source: pairing.SourceLocal})
	}
	return out
}

func (b *boxLink) publish(ctx context.Context, onlyIfChanged bool) error {
	d := b.d
	cands := d.deviceCandidates()
	d.dev.mu.Lock()
	same := slices.Equal(cands, d.dev.published)
	recent := time.Since(d.dev.pubAt) < devicePublishMin
	d.dev.mu.Unlock()
	if onlyIfChanged && (same || recent) {
		return nil
	}
	now := d.now()
	var counter uint64
	if err := d.store.Update(func(s *state.State) error {
		if s.DeviceLink == nil {
			return errPairingGone
		}
		counter = pairing.NextCounter(s.DeviceLink.OurBlobCounter, now)
		s.DeviceLink.OurBlobCounter = counter
		return nil
	}); err != nil {
		return err
	}
	body, err := pairing.SealEndpointBlob(b.keys.SealKey(pairing.SlotB), b.keys.PairID, pairing.SlotB,
		pairing.EndpointBlob{Candidates: cands, Timestamp: now, Counter: counter}, deviceBlobOpts)
	if err != nil {
		return err
	}
	if err := b.rv.PutEndpoint(ctx, b.keys.PairID, rendezvous.SlotB, body); err != nil {
		return err
	}
	d.dev.mu.Lock()
	d.dev.published, d.dev.pubAt = cands, time.Now()
	d.dev.mu.Unlock()
	return nil
}

func (b *boxLink) fetchLoop(ctx context.Context) {
	d := b.d
	var downSince time.Time
	for {
		up := d.boxConnected()
		d.dev.mu.Lock()
		fast := time.Now().Before(d.dev.fastUntil)
		d.dev.mu.Unlock()
		var wait time.Duration
		switch {
		case up:
			downSince = time.Time{}
			wait = d.timing.FetchUp
		case fast:
			wait = d.timing.FetchChecking
		default:
			if downSince.IsZero() {
				downSince = time.Now()
			}
			wait = jitter(d.timing.fetchInterval(false, time.Since(downSince)))
		}
		if bo := b.fetch(ctx); bo > 0 {
			wait = max(wait, bo)
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case <-d.dev.fetchEvent:
			t.Stop()
			// The net watch's event: also republish, at most every 30 s.
			_ = b.publish(ctx, true)
		case <-d.dev.downKick:
			t.Stop()
		}
	}
}

// fetch reads the box's slot a; a newer blob is persisted (its candidates
// for the next start) and installed while the box is not connected. A
// retired blob ("revoked") ends the link.
func (b *boxLink) fetch(ctx context.Context) time.Duration {
	d := b.d
	body, err := b.rv.GetEndpoint(ctx, b.keys.PairID, rendezvous.SlotA)
	if errors.Is(err, rendezvous.ErrNotFound) {
		return 0
	}
	if err != nil {
		return rendezvousBackoff(err)
	}
	blob, err := pairing.OpenEndpointBlob(b.keys.SealKey(pairing.SlotA), b.keys.PairID, pairing.SlotA, body, deviceBlobOpts)
	if err != nil {
		d.log.Debug("ignoring the server's endpoint blob", "err", err)
		return 0
	}
	l := d.store.Get().DeviceLink
	if l == nil {
		return 0
	}
	if pairing.CheckCounter(l.PartnerBlobCounter, blob.Counter) != nil {
		return 0
	}
	if blob.Retired == pairing.RetiredRevoked {
		d.onRevoked(blob.Counter)
		return 0
	}
	var cands []state.BoxCandidate
	for _, c := range blob.Candidates {
		cands = append(cands, state.BoxCandidate{Addr: c.Addr, Source: string(c.Source)})
	}
	_ = d.store.Update(func(s *state.State) error {
		if s.DeviceLink == nil || blob.Counter <= s.DeviceLink.PartnerBlobCounter {
			return errNoChange
		}
		s.DeviceLink.PartnerBlobCounter = blob.Counter
		s.DeviceLink.BoxCandidates = cands
		return nil
	})
	if !d.boxConnected() {
		if nl := d.store.Get().DeviceLink; nl != nil {
			d.installBoxCandidates(ctx, nl)
		}
	}
	return 0
}

// onRevoked applies the box's retired blob (§24.5.3).
func (d *Daemon) onRevoked(counter uint64) {
	var link state.DeviceLink
	err := d.store.Update(func(s *state.State) error {
		l := s.DeviceLink
		if l == nil || l.State == state.LinkRevoked {
			return errNoChange
		}
		l.State, l.RevokedAt, l.PartnerBlobCounter = state.LinkRevoked, d.now().UTC(), counter
		link = *l
		return nil
	})
	if err != nil {
		return
	}
	d.dev.mu.Lock()
	stop := d.dev.runStop
	d.dev.connected = false
	d.dev.mu.Unlock()
	if stop != nil {
		stop()
	}
	_ = d.tun.RemovePeer(link.BoxPublicKey)
	d.dev.mu.Lock()
	if d.dev.linkStop != nil {
		d.dev.linkStop() // the loops end; stopBoxLink is not called from inside them
	}
	d.dev.mu.Unlock()
	d.log.Warn("the server removed this computer", "box", link.BoxName)
	d.event(evDevice, "", link.BoxName, "%s", revokedMessage(link.BoxName))
}

func revokedMessage(box string) string {
	return box + " removed this computer. Its backups stay on " + box + ". To back up again, ask for a new connection code and run bwf connect --forget, then bwf connect CODE."
}

// helloLoop pings the box (liveness, §18.2) and completes the link at its
// first answer.
func (b *boxLink) helloLoop(ctx context.Context) {
	d := b.d
	for {
		up := d.boxConnected()
		timeout := d.timing.HelloAttemptTimeout
		wait := d.timing.HelloInterval
		if up {
			timeout, wait = d.timing.LivenessTimeout, d.timing.LivenessInterval
		}
		event := false
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-d.dev.helloEvent:
			// The net watch already ran onNetEvent: the box's candidates
			// are installed; one short hello now tells whether the tunnel
			// survived the change.
			t.Stop()
			timeout, event = d.timing.EventHelloTimeout, true
		case <-t.C:
		}
		b.hello(ctx, timeout, event)
	}
}

// hello sends one POST /v1/hello. After a network event (event) one
// unanswered hello marks the tunnel down at once (§24.5.5 step 4);
// otherwise LivenessMisses do (§18.2).
func (b *boxLink) hello(ctx context.Context, timeout time.Duration, event bool) {
	d := b.d
	cctx, cancel := context.WithTimeout(ctx, timeout)
	hr, err := d.control.Hello(cctx, b.addr)
	cancel()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		d.dev.mu.Lock()
		d.dev.misses++
		wasUp := d.dev.connected
		if event || d.dev.misses >= d.timing.LivenessMisses || !wasUp {
			d.dev.connected = false
		}
		down := wasUp && !d.dev.connected
		d.dev.lastErr = "no answer from the server: " + err.Error()
		d.dev.mu.Unlock()
		if down {
			d.dev.mu.Lock()
			d.dev.fastUntil = time.Now().Add(d.timing.EventFastWindow)
			d.dev.mu.Unlock()
			select {
			case d.dev.downKick <- struct{}{}:
			default:
			}
			name := ""
			if l := d.store.Get().DeviceLink; l != nil {
				name = l.BoxName
			}
			d.event(evDevice, "", name, "The connection to %s was lost.", name)
		}
		return
	}
	d.dev.mu.Lock()
	wasUp := d.dev.connected
	d.dev.connected, d.dev.misses, d.dev.lastErr, d.dev.boxSW = true, 0, "", hr.Software
	d.dev.helloAt = time.Now()
	now := d.now().UTC()
	d.dev.seenAt = now
	d.dev.mu.Unlock()
	if !wasUp {
		d.onBoxConnected(ctx, b)
		return
	}
	// While connected, last_seen_at is persisted at most every
	// deviceSeenPersist (onBoxConnected writes it at each connection).
	if l := d.store.Get().DeviceLink; l != nil && now.Sub(l.LastSeenAt) >= deviceSeenPersist {
		_ = d.store.Update(func(s *state.State) error {
			if s.DeviceLink == nil || s.DeviceLink.State != state.LinkActive {
				return errNoChange
			}
			s.DeviceLink.LastSeenAt = now
			return nil
		})
	}
}

// onBoxConnected runs at each (re)connection: the config, and for a
// waiting_box link the step to active.
func (d *Daemon) onBoxConnected(ctx context.Context, b *boxLink) {
	cfg, err := d.control.DeviceConfig(ctx, b.addr)
	if err != nil {
		if control.DeviceUnsupported(err) {
			d.dev.mu.Lock()
			d.dev.unsupported = true
			d.dev.mu.Unlock()
		}
		return
	}
	d.dev.mu.Lock()
	d.dev.unsupported, d.dev.boxPaused, d.dev.oldDays = false, cfg.Paused, cfg.BackupOldDays
	d.dev.mu.Unlock()
	d.dev.awaiting.Store(cfg.AwaitingConfirm)
	now := d.now().UTC()
	first := false
	var ep string
	if st, err := d.tun.PeerStats(b.pub); err == nil && st.Endpoint.IsValid() {
		ep = st.Endpoint.String()
	}
	var boxName string
	_ = d.store.Update(func(s *state.State) error {
		l := s.DeviceLink
		if l == nil || l.State == state.LinkRevoked {
			return errNoChange
		}
		if l.State == state.LinkWaitingBox {
			l.State, first = state.LinkActive, true
			l.FirstConnectedAt = now
		}
		l.SetID, l.DeviceName, l.BoxName, l.LastSeenAt = cfg.SetID, cfg.Name, cfg.BoxName, now
		if ep != "" {
			l.ConfirmedEndpoint = ep
		}
		boxName = l.BoxName
		return nil
	})
	if first {
		d.event(evDevice, "", boxName, "This computer is now backed up by %s.", boxName)
	} else {
		d.event(evDevice, "", boxName, "Connected to %s.", boxName)
	}
	d.kickRun("catch_up")
	d.spawn(func() { d.fetchBoxView(d.runCtx) })
}

// fetchBoxView keeps the box's view of the device set (box_view).
func (d *Daemon) fetchBoxView(ctx context.Context) {
	l := d.store.Get().DeviceLink
	if l == nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	st, err := d.control.DeviceStatus(cctx, tunnel.DeriveAddress(l.BoxPublicKey))
	if err != nil {
		return
	}
	v := &localapi.DeviceBoxView{FetchedAt: d.now().UTC(), SetID: st.SetID, Snapshots: st.Snapshots, SizeBytes: st.SizeBytes,
		LastSnapshotArrivedAt: st.LastSnapshotArrivedAt, LastPruneAt: st.LastPruneAt, Copies: []localapi.DeviceCopy{}, Warnings: st.Warnings,
		QuotaBytes: st.QuotaBytes, UsedBytes: st.UsedBytes, StoreFull: st.StoreFull}
	for _, c := range st.Copies {
		v.Copies = append(v.Copies, localapi.DeviceCopy{Friend: c.Friend, State: c.State,
			NewestSnapshotMirroredAt: c.NewestSnapshotMirroredAt, LastCompleteAt: c.LastCompleteAt})
	}
	d.dev.mu.Lock()
	d.dev.boxView = v
	d.dev.mu.Unlock()
}

// ---- The net watch (§24.5.5)

type netSig string

func (d *Daemon) interfaceSignature() netSig {
	ifs, addrs, err := d.interfaces()
	if err != nil {
		return ""
	}
	var parts []string
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 {
			continue
		}
		var as []string
		for _, p := range addrs[ifc.Name] {
			if a := p.Addr(); a.IsGlobalUnicast() || a.IsPrivate() {
				as = append(as, a.String())
			}
		}
		slices.Sort(as)
		parts = append(parts, ifc.Name+"="+strings.Join(as, ","))
	}
	slices.Sort(parts)
	return netSig(strings.Join(parts, ";"))
}

// netWatchLoop is the device's net watch (§24.5.5): every NetWatch it
// compares the wall clock with the monotonic clock (a wake from sleep, or
// a stepped wall clock) and the interfaces' addresses (a Wi-Fi change). At
// an event it runs onNetEvent itself, so that the box's candidates are
// reinstalled at once even while the hello loop waits on a hello to a dead
// path, and then nudges the fetch loop and the hello loop, one token each.
func (d *Daemon) netWatchLoop(ctx context.Context) {
	c := d.clock()
	sig := d.interfaceSignature()
	w0, m0 := c.Wall(), c.Mono()
	for sleep(ctx, d.timing.NetWatch) {
		w1, m1 := c.Wall(), c.Mono()
		wake := isWake(w1.Sub(w0), m1-m0, d.timing)
		now := d.interfaceSignature()
		changed := now != sig
		sig = now
		if wake || changed {
			d.log.Info("network event", "wake", wake, "interfaces_changed", changed)
			d.onNetEvent(ctx, wake)
			nudge(d.dev.fetchEvent)
			nudge(d.dev.helloEvent)
			// onNetEvent may resolve host names: the time it took is no
			// sleep. Both readings move on by it (measured on the
			// monotonic clock), so that a wall-clock step meanwhile still
			// shows at the next tick. Without an event the readings are
			// kept as taken, and no step between two ticks is lost.
			m2 := c.Mono()
			w1, m1 = w1.Add(m2-m1), m2
		}
		w0, m0 = w1, m1
	}
}

// isWake is the wake rule (§24.5.5): over one net watch tick the wall
// clock advanced WakeGap more than the monotonic clock (which stops while
// the computer sleeps on some systems, and the wall clock may be stepped),
// or the monotonic clock itself advanced WakeGap more than the tick (it
// counts sleep on others).
func isWake(wall, mono time.Duration, t Timing) bool {
	return wall-mono > t.WakeGap || mono > t.NetWatch+t.WakeGap
}

// nudge sends one token without blocking: a token already waiting
// stands for this one too.
func nudge(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// onNetEvent: re-read candidates (discovery), install the persisted set,
// fast fetches, and after a wake the catch-up rule.
func (d *Daemon) onNetEvent(ctx context.Context, wake bool) {
	d.kickDiscovery()
	d.dev.mu.Lock()
	d.dev.fastUntil = time.Now().Add(d.timing.EventFastWindow)
	d.dev.mu.Unlock()
	if l := d.store.Get().DeviceLink; l != nil {
		d.installBoxCandidates(ctx, l)
	}
	if wake {
		d.kickRun("catch_up")
	}
}

// ---- Settings and views (§24.9.3, §24.11.3)

func defaultDeviceSchedule() state.Schedule {
	n, _ := rand.Int(rand.Reader, big.NewInt(6*60))
	m := int(n.Int64())
	return state.Schedule{Interval: 24 * time.Hour, At: fmt.Sprintf("%02d:%02d", 10+m/60, m%60), Jitter: time.Hour}
}

func (d *Daemon) handleDeviceSelf(_ http.ResponseWriter, _ *http.Request) (any, error) {
	return d.deviceSelf(), nil
}

func (d *Daemon) deviceSelf() localapi.DeviceSelf {
	st := d.store.Get()
	l := st.DeviceLink
	cfg := st.Device
	if cfg == nil {
		cfg = &state.DeviceConfig{Schedule: defaultDeviceSchedule()}
	}
	out := localapi.DeviceSelf{Link: d.linkView(l), Sources: nonNilStrings(cfg.Sources), Excludes: nonNilStrings(cfg.Excludes),
		Schedule: localapi.SetSchedule{IntervalS: int64(cfg.Schedule.Interval / time.Second), At: cfg.Schedule.At,
			JitterS: int64(cfg.Schedule.Jitter / time.Second)},
		Paused: cfg.Paused, Warnings: []localapi.Warning{}}
	rs, _ := d.resticStatus()
	out.Restic = rs
	d.dev.mu.Lock()
	run := d.dev.run
	// The runner recomputes the next run on its own schedule; a view taken
	// right after a change of folders or schedule computes it here, so
	// that the answer to the change shows the new time (§24.9.4).
	if l != nil && l.State == state.LinkActive && len(cfg.Sources) > 0 {
		sched := deviceSchedule(d.ownPub.String(), cfg, l)
		if run.NextRunAt.IsZero() || d.dev.nextKey != schedKey(sched) {
			run.NextRunAt = scheduledRun(sched, d.now())
			if !d.dev.retryAt.IsZero() && d.dev.retryAt.Before(run.NextRunAt) {
				run.NextRunAt = d.dev.retryAt
			}
		}
	} else {
		run.NextRunAt = time.Time{}
	}
	view := d.dev.boxView
	conn, lastErr, sw, seen := d.dev.connected, d.dev.lastErr, d.dev.boxSW, d.dev.seenAt
	unsupported, paused := d.dev.unsupported, d.dev.boxPaused
	d.dev.mu.Unlock()
	run.LastRunAt, run.LastSuccessAt = cfg.Run.LastRunAt, cfg.Run.LastSuccessAt
	run.LastError, run.Warning, run.MissingSources = cfg.Run.LastError, cfg.Run.Warning, cfg.Run.MissingSources
	if run.State == "" {
		run.State = localapi.DeviceRunIdle
	}
	if cfg.Paused && run.State == localapi.DeviceRunIdle {
		run.State = localapi.DeviceRunPaused
	}
	out.Run = run
	out.BoxView = view
	warn := func(code, msg string) {
		out.Warnings = append(out.Warnings, localapi.Warning{Code: code, Message: msg})
	}
	if l == nil {
		warn("not_enrolled", "This computer is not connected to a server yet. Ask your server for a connection code.")
		return out
	}
	out.SetID = l.SetID
	out.Box = localapi.DeviceBox{Name: l.BoxName, PublicKey: l.BoxPublicKey.String(),
		TunnelAddress: tunnel.DeriveAddress(l.BoxPublicKey).String(), LastSeenAt: latest(l.LastSeenAt, seen), Software: sw,
		Connection: localapi.BoxDisconnected}
	if conn {
		out.Box.Connection = localapi.BoxConnected
		if ps, err := d.tun.PeerStats(l.BoxPublicKey); err == nil && ps.Endpoint.IsValid() {
			out.Box.Endpoint = ps.Endpoint.String()
		}
	} else if l.State == state.LinkWaitingBox || l.State == state.LinkActive {
		out.Box.Connection = localapi.BoxConnecting
		out.Box.LastError = lastErr
	}
	switch l.State {
	case state.LinkConfirmNeeded:
		warn("enrol_pending", "Connecting to "+l.BoxName+": sending this computer's answer to its code.")
	case state.LinkWaitingBox:
		warn("enrol_pending", "Connecting to "+l.BoxName+". If it does not connect, ask the server for a new code and start again: bwf connect --cancel, or Cancel and start again in bwf.")
	case state.LinkRevoked:
		warn("revoked", revokedMessage(l.BoxName))
	case state.LinkActive:
		if len(cfg.Sources) == 0 {
			warn("no_sources", "Choose the folders to back up: open bwf, or run bwf backup to see the suggested folders.")
		}
		if !conn && !l.LastSeenAt.IsZero() && d.now().Sub(l.LastSeenAt) > 24*time.Hour {
			warn("box_unreachable", l.BoxName+" has not been reachable for more than a day.")
		}
	}
	if unsupported {
		warn("box_unsupported", l.BoxName+" runs a bwf that does not support clients yet; update it.")
	}
	if paused {
		warn("box_paused", l.BoxName+"'s owner paused this computer's backups.")
	}
	if l.State == state.LinkActive && d.dev.awaiting.Load() {
		warn("box_confirm", awaitingText(l.BoxName)+". Its owner confirms it on the server: bwf client confirm "+strconv.Quote(l.DeviceName)+", or Clients in the server's web page.")
	}
	if view != nil && view.StoreFull != "" {
		// The box refused an upload for lack of space (contracts §25.2).
		warn("box_full", boxFullText(l.BoxName, view.StoreFull, view.QuotaBytes, view.UsedBytes))
	}
	if view != nil && slices.Contains(view.Warnings, "device_snapshot_time") {
		warn("time_mismatch", "This computer's clock seems wrong; check its date and time.")
	}
	days := 7
	d.dev.mu.Lock()
	if d.dev.oldDays > 0 {
		days = d.dev.oldDays
	}
	d.dev.mu.Unlock()
	if l.State == state.LinkActive && len(cfg.Sources) > 0 {
		base := cfg.Run.LastSuccessAt
		if base.IsZero() {
			base = l.FirstConnectedAt
		}
		if !base.IsZero() && d.now().Sub(base) > time.Duration(days)*24*time.Hour {
			warn("backup_old", fmt.Sprintf("This computer has not backed up to %s for more than %d days.", l.BoxName, days))
		}
	}
	if !rs.Available {
		warn("restic_unavailable", "restic is not available: "+rs.Error)
	}
	if len(cfg.Run.MissingSources) > 0 {
		warn("source_missing", "Some folders did not exist at the last backup: "+strings.Join(cfg.Run.MissingSources, ", "))
	}
	if cfg.Run.Warning != "" {
		warn("backup_partial", cfg.Run.Warning)
	}
	return out
}

// handleDeviceSettings is PUT /v1/device.
func (d *Daemon) handleDeviceSettings(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req localapi.DeviceSettingsRequest
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	var sources []string
	if req.Sources != nil {
		var err error
		if sources, err = d.checkSources(*req.Sources); err != nil {
			return nil, err
		}
	}
	err := d.store.Update(func(s *state.State) error {
		if s.Device == nil {
			s.Device = &state.DeviceConfig{Sources: []string{}, Excludes: []string{}, Schedule: defaultDeviceSchedule()}
		}
		c := s.Device
		tmp := state.BackupSet{Excludes: c.Excludes, Schedule: c.Schedule}
		if err := applySetRequest(s, &tmp, localapi.SetRequest{Excludes: req.Excludes}, d.now()); err != nil {
			return err
		}
		sched, err := applyDeviceSchedule(c.Schedule, req.Schedule)
		if err != nil {
			return err
		}
		c.Excludes, c.Schedule = tmp.Excludes, sched
		if req.Sources != nil {
			c.Sources = sources
		}
		if req.Paused != nil {
			c.Paused = *req.Paused
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	d.kickRun("")
	return d.deviceSelf(), nil
}

func (d *Daemon) handleDeviceHistory(_ http.ResponseWriter, _ *http.Request) (any, error) {
	out := localapi.DeviceHistory{Runs: []localapi.DeviceRun{}}
	if c := d.store.Get().Device; c != nil {
		for _, h := range c.History {
			out.Runs = append(out.Runs, localapi.DeviceRun{ID: h.ID, Kind: h.Kind, StartedAt: h.StartedAt, EndedAt: h.EndedAt,
				Result: h.Result, Snapshot: h.Snapshot, FilesNew: h.FilesNew, FilesChanged: h.FilesChanged,
				BytesAdded: h.BytesAdded, Error: h.Error, Warning: h.Warning})
		}
	}
	return out, nil
}

// handleDeviceSuggestions is GET /v1/device/suggestions (contracts
// §28.3.2): computed on each call, as the user whose files this device
// backs up, and never stored (a stored source starts a backup when the box
// connects).
func (d *Daemon) handleDeviceSuggestions(_ http.ResponseWriter, _ *http.Request) (any, error) {
	suggest := d.suggestFolders
	if suggest == nil {
		suggest = folders.Suggest
		if d.cfg.SystemInstall {
			suggest = folders.SuggestSystem // every account's folders (contracts §35.7)
		}
	}
	s := suggest()
	return localapi.FolderSuggestion{Sources: nonNilStrings(s.Sources), Excludes: nonNilStrings(s.Excludes)}, nil
}

// ---- Runs (§24.9.2, §24.9.4)

func (d *Daemon) kickRun(kind string) {
	select {
	case d.dev.runKick <- kind:
	default:
	}
}

// handleDeviceRun is POST /v1/device/run: 200 started, 202 waiting, 409
// running.
func (d *Daemon) handleDeviceRun(w http.ResponseWriter, r *http.Request) (any, error) {
	var req struct{}
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	l := d.store.Get().DeviceLink
	if l == nil || l.State != state.LinkActive {
		return nil, conflict("this computer is not connected with a server yet")
	}
	d.dev.mu.Lock()
	if d.dev.running {
		d.dev.mu.Unlock()
		return nil, conflict("a backup is already running")
	}
	d.dev.waiting = state.HistoryNow
	d.dev.retries = 0
	d.dev.mu.Unlock()
	d.kickRun(state.HistoryNow)
	if !d.boxConnected() {
		d.dev.mu.Lock()
		d.setDevRunStateLocked(localapi.DeviceRunWaiting)
		info := d.dev.run
		d.dev.mu.Unlock()
		writeJSON(w, http.StatusAccepted, info)
		return nil, errWritten
	}
	// Give the runner a moment to take it.
	for range 20 {
		d.dev.mu.Lock()
		running := d.dev.running
		info := d.dev.run
		d.dev.mu.Unlock()
		if running {
			return info, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	d.dev.mu.Lock()
	defer d.dev.mu.Unlock()
	return d.dev.run, nil
}

// errWritten: the handler wrote its answer itself.
var errWritten = errors.New("answer written")

// deviceRunnerLoop decides when a backup runs.
func (d *Daemon) deviceRunnerLoop(ctx context.Context) {
	d.probeRestic(ctx)
	d.kickRun(state.HistoryCatchUp) // catch-up at start
	pending := ""
	for {
		st := d.store.Get()
		l, cfg := st.DeviceLink, st.Device
		now := d.now()
		wait := time.Minute
		if l != nil && l.State == state.LinkActive && d.dev.awaiting.Load() {
			// Ask the box again whether its owner confirmed this device
			// (contracts §29.12).
			if d.boxConnected() {
				d.pollConfirm(ctx)
			}
			wait = min(wait, d.timing.DeviceConfirmPoll)
		}
		active := l != nil && l.State == state.LinkActive && cfg != nil && len(cfg.Sources) > 0
		if active {
			// The next scheduled run, as a box set's (§24.9.4).
			sched := deviceSchedule(d.ownPub.String(), cfg, l)
			d.dev.mu.Lock()
			if k := schedKey(sched); d.dev.next.IsZero() || d.dev.nextKey != k {
				d.dev.next, d.dev.nextKey = scheduledRun(sched, now), k
			}
			if !now.Before(d.dev.next) {
				d.dev.next = scheduledRun(sched, now)
				if !cfg.Paused && pending == "" {
					d.dev.retries = 0
					pending = state.HistoryScheduled
				}
			}
			wait = min(wait, max(d.dev.next.Sub(now), time.Second))
			if d.dev.retryAt.After(time.Time{}) && !now.Before(d.dev.retryAt) && pending == "" {
				d.dev.retryAt = time.Time{}
				pending = state.HistoryRetry
			}
			if w := d.dev.waiting; w != "" && pending == "" {
				pending = w
			}
			d.dev.run.NextRunAt = d.dev.next
			if !d.dev.retryAt.IsZero() && d.dev.retryAt.Before(d.dev.run.NextRunAt) {
				d.dev.run.NextRunAt = d.dev.retryAt
			}
			if !d.dev.retryAt.IsZero() {
				wait = min(wait, max(d.dev.retryAt.Sub(now), time.Second))
			}
			d.dev.mu.Unlock()
			if pending != "" && d.boxConnected() && !d.dev.awaiting.Load() {
				kind := pending
				pending = ""
				d.dev.mu.Lock()
				d.dev.waiting = ""
				d.dev.mu.Unlock()
				d.runDeviceBackup(ctx, kind)
				continue
			}
			d.dev.mu.Lock()
			if pending != "" {
				d.setDevRunStateLocked(localapi.DeviceRunWaiting)
				d.dev.waiting = pending
			} else if !d.dev.running {
				d.setDevRunStateLocked(localapi.DeviceRunIdle)
			}
			d.dev.mu.Unlock()
			if pending != "" {
				wait = time.Second
			}
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case k := <-d.dev.runKick:
			t.Stop()
			if k == state.HistoryCatchUp && active && pending == "" && !cfg.Paused {
				iv := cfg.Schedule.Interval
				if iv <= 0 {
					iv = 24 * time.Hour
				}
				if cfg.Run.LastSuccessAt.IsZero() || now.Sub(cfg.Run.LastSuccessAt) > iv {
					pending = state.HistoryCatchUp
				}
			} else if k == state.HistoryNow {
				pending = state.HistoryNow
			}
		}
	}
}

// runDeviceBackup runs one backup (§24.9.2) and records it.
func (d *Daemon) runDeviceBackup(ctx context.Context, kind string) {
	id, _ := state.NewID()
	started := d.now().UTC()
	rctx, cancel := context.WithCancel(ctx)
	d.dev.mu.Lock()
	d.dev.running, d.dev.runStop = true, cancel
	d.setDevRunStateLocked(localapi.DeviceRunRunning)
	d.dev.run.Operation, d.dev.run.Progress = "backup", nil
	d.dev.mu.Unlock()
	defer func() {
		cancel()
		d.dev.mu.Lock()
		d.dev.running, d.dev.runStop = false, nil
		d.setDevRunStateLocked(localapi.DeviceRunIdle) // also clears the progress
		d.dev.run.Operation = ""
		d.dev.mu.Unlock()
	}()
	d.event(evDevice, "", "", "Backup started (%s).", localapi.HistoryKindWord(kind))
	res, err := d.deviceBackupOnce(rctx, kind)
	if errors.Is(err, errAwaitingConfirm) {
		// It runs once the owner confirms this device.
		d.dev.mu.Lock()
		d.dev.waiting = kind
		d.dev.mu.Unlock()
		d.event(evDevice, "", "", "Backup waits: %s.", strings.TrimPrefix(err.Error(), errAwaitingConfirm.Error()+": "))
		return
	}
	ended := d.now().UTC()
	h := state.DeviceHistoryEntry{ID: id, Kind: kind, StartedAt: started, EndedAt: ended, Result: res.result,
		Snapshot: res.snapshot, FilesNew: res.filesNew, FilesChanged: res.filesChanged, BytesAdded: res.bytesAdded,
		Error: control.SanitizeDeviceText(res.err), Warning: control.SanitizeDeviceText(res.warning)}
	_ = d.store.Update(func(s *state.State) error {
		if s.Device == nil {
			return errNoChange
		}
		c := s.Device
		c.AddHistory(h)
		c.Run.LastRunAt = started
		switch h.Result {
		case state.RunResultOK, state.RunResultWarning:
			c.Run.LastSuccessAt, c.Run.LastError, c.Run.Warning = ended, "", h.Warning
			c.Run.MissingSources = slices.Clone(res.missing)
		case state.RunResultFailed:
			c.Run.LastError = h.Error
		}
		return nil
	})
	d.dev.mu.Lock()
	if h.Result == state.RunResultFailed && err != errBusyGaveUp {
		if d.dev.retries < maxRetriesPerSlot {
			d.dev.retries++
			d.dev.retryAt = d.now().Add(d.timing.DeviceRunRetry)
		}
	}
	d.dev.mu.Unlock()
	d.event(evDevice, "", "", "Backup ended: %s.", h.Result)
	d.spawn(func() { d.fetchBoxView(d.runCtx) })
}

var errBusyGaveUp = errors.New("the server stayed busy")

// errAwaitingConfirm: the box's owner has not confirmed this device yet
// (contracts §29.12). A run that meets it is not a failure: it waits.
var errAwaitingConfirm = errors.New("not confirmed yet")

// deviceProgress is the Progress callback of a device backup: it stores
// the progress in the run state while the backup runs (contracts §28.5.4).
func (d *Daemon) deviceProgress() func(restic.BackupProgress) {
	return progressRecorder(d.now, func(p localapi.RunProgress) {
		d.dev.mu.Lock()
		if d.dev.running {
			d.dev.run.Progress = &p
		}
		d.dev.mu.Unlock()
	})
}

type deviceRunResult struct {
	result, snapshot, err, warning     string
	filesNew, filesChanged, bytesAdded int64
	missing                            []string
}

// session is a device session with its forwarder.
type session struct {
	s     control.DeviceSession
	fwd   *forwarder.Forwarder
	token string
	repo  restic.Repo
	stop  func()
}

// openSession starts a session of the given kind, its renewals and its
// forwarder. busy answers are retried (§24.7.6) for up to 30 minutes.
func (d *Daemon) openSession(ctx context.Context, kind string, retryBusy bool) (*session, error) {
	l := d.store.Get().DeviceLink
	if l == nil || l.State != state.LinkActive {
		return nil, errors.New("this computer is not connected with a server")
	}
	box := tunnel.DeriveAddress(l.BoxPublicKey)
	deadline := time.Now().Add(deviceBusyRetryFor)
	var s control.DeviceSession
	for {
		var err error
		s, err = d.control.DeviceSession(ctx, box, control.DeviceSessionRequest{Kind: kind})
		if err == nil {
			break
		}
		if control.DeviceUnsupported(err) {
			d.dev.mu.Lock()
			d.dev.unsupported = true
			d.dev.mu.Unlock()
			return nil, errors.New(l.BoxName + " runs a bwf without client support; update it")
		}
		var re *control.ResponseError
		if errors.As(err, &re) && re.Status == http.StatusConflict && re.Code == "awaiting_confirm" {
			d.dev.awaiting.Store(true)
			return nil, fmt.Errorf("%w: %s", errAwaitingConfirm, awaitingText(l.BoxName))
		}
		if errors.As(err, &re) && re.Status == http.StatusConflict && re.Code == "paused" {
			d.dev.mu.Lock()
			d.dev.boxPaused = true
			d.dev.mu.Unlock()
			return nil, errors.New(l.BoxName + "'s owner paused this computer's backups")
		}
		ra := control.DeviceRetryAfter(err)
		if ra == 0 || !retryBusy || time.Now().Add(ra).After(deadline) {
			if ra > 0 {
				return nil, errBusyGaveUp
			}
			return nil, err
		}
		if !sleep(ctx, min(ra, deviceBusyRetryMax)) {
			return nil, ctx.Err()
		}
	}
	d.dev.mu.Lock()
	d.dev.boxPaused = false
	d.dev.mu.Unlock()
	d.dev.awaiting.Store(false)
	var tok [32]byte
	if _, err := rand.Read(tok[:]); err != nil {
		return nil, err
	}
	token := base64.RawURLEncoding.EncodeToString(tok[:])
	fwd, err := forwarder.Listen(forwarder.Config{
		Listen: netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), 0),
		Dial: func(ctx context.Context) (net.Conn, error) {
			c, err := d.tun.Net().DialContextTCPAddrPort(ctx, netip.AddrPortFrom(box, 8000))
			if err != nil {
				return nil, err
			}
			return d.hookConn(c, true), nil
		},
		Ready:      d.boxConnected,
		Token:      token,
		DownReason: "bwf tunnel to the server is down",
		Logger:     d.log,
	})
	if err != nil {
		_ = d.control.DeviceEnd(context.Background(), box, s.ID, control.DeviceSessionEnd{Result: state.RunResultFailed, Error: "the client could not open its forwarder"})
		return nil, err
	}
	rctx, cancel := context.WithCancel(ctx)
	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		every := time.Duration(s.RenewS) * time.Second
		for sleep(rctx, every) {
			cctx, cc := context.WithTimeout(rctx, 10*time.Second)
			_, err := d.control.DeviceRenew(cctx, box, s.ID)
			cc()
			var re *control.ResponseError
			if errors.As(err, &re) && re.Status == http.StatusNotFound {
				return // over: restic's requests are refused from now on
			}
		}
	}()
	url := "rest:http://bwf:" + token + "@" + fwd.Addr().String() + "/"
	return &session{s: s, fwd: fwd, token: token,
		repo: restic.Repo{URL: url, Password: state.SecretString(s.Password.Reveal()), URLInEnv: true},
		stop: func() { cancel(); <-renewDone; fwd.Close() }}, nil
}

// end ends a session at the box.
func (d *Daemon) endSession(se *session, end control.DeviceSessionEnd) {
	se.stop()
	l := d.store.Get().DeviceLink
	if l == nil {
		return
	}
	end.Error = control.SanitizeDeviceText(strings.ReplaceAll(end.Error, se.token, "***"))
	end.Warning = control.SanitizeDeviceText(strings.ReplaceAll(end.Warning, se.token, "***"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = d.control.DeviceEnd(ctx, tunnel.DeriveAddress(l.BoxPublicKey), se.s.ID, end)
}

// redact removes a session's token from a restic message.
func (se *session) redact(s string) string { return strings.ReplaceAll(s, se.token, "***") }

func (d *Daemon) deviceBackupOnce(ctx context.Context, kind string) (deviceRunResult, error) {
	fail := func(err error) (deviceRunResult, error) {
		return deviceRunResult{result: state.RunResultFailed, err: err.Error()}, err
	}
	st := d.store.Get()
	cfg := st.Device
	if cfg == nil || len(cfg.Sources) == 0 {
		return fail(errors.New("no folders are chosen"))
	}
	r, err := d.resticFor(ctx)
	if err != nil {
		return fail(fmt.Errorf("restic is not available: %w", err))
	}
	// As a server's own backup does (backupSet): a folder that became a
	// symbolic link fails the run (restic would save the link and none of
	// the files behind it, and the run would count as a success); one
	// that is gone is reported with the run.
	missing, err := checkSourcesNow(cfg.Sources)
	if err != nil {
		return fail(err)
	}
	if err := d.writeDataMarker(); err != nil {
		return fail(err)
	}
	se, err := d.openSession(ctx, control.DeviceSessionBackup, true)
	if err != nil {
		return fail(err)
	}
	started := d.now().UTC()
	_ = r.Unlock(ctx, se.repo)
	// The box clears its "full" mark when a backup session opens, so a
	// mark seen while this backup runs is about this backup's uploads.
	bctx, bcancel := context.WithCancel(ctx)
	full := d.watchBoxFull(bctx, bcancel)
	res, berr := r.Backup(bctx, se.repo, restic.BackupOptions{
		Host:             "bwf-device", // fixed: the laptop's host name never enters the repository
		Tags:             []string{"bwf-set", deviceTag, labelTag(se.s.Label)},
		ExcludeIfPresent: []string{dataMarkerName + ":bwf data directory: never backed up"},
		Excludes:         append(d.dataExcludes(), cfg.Excludes...),
		Sources:          cfg.Sources,
		Progress:         d.deviceProgress(),
	})
	bcancel()
	fullStatus := <-full
	res.Missing = mergeMissing(cfg.Sources, missing, res.Missing)
	out := deviceRunResult{snapshot: res.SnapshotID, filesNew: res.FilesNew, filesChanged: res.FilesChanged,
		bytesAdded: res.DataAdded, missing: res.Missing}
	switch {
	case ctx.Err() != nil:
		out.result, out.err = state.RunResultCancelled, "the backup was stopped"
	case fullStatus != nil && berr != nil:
		l := d.store.Get().DeviceLink
		name := ""
		if l != nil {
			name = l.BoxName
		}
		out.result = state.RunResultFailed
		out.err = boxFullText(name, fullStatus.StoreFull, fullStatus.QuotaBytes, fullStatus.UsedBytes) +
			" (the backup was stopped when the server refused an upload: 507 Insufficient Storage)"
	case berr != nil:
		out.result, out.err = state.RunResultFailed, se.redact(berr.Error())
		if strings.Contains(out.err, "507") {
			out.err = d.boxFullMessage(ctx, out.err)
		}
	default:
		out.result = state.RunResultOK
		if w := backupWarning(res); w != "" {
			out.result, out.warning = state.RunResultWarning, se.redact(w)
		}
	}
	d.endSession(se, control.DeviceSessionEnd{Result: out.result, Snapshot: out.snapshot, StartedAt: started,
		Error: out.err, Warning: out.warning, FilesNew: out.filesNew, FilesChanged: out.filesChanged, BytesAdded: out.bytesAdded})
	if out.result == state.RunResultFailed {
		return out, errors.New(out.err)
	}
	return out, nil
}

// watchBoxFull asks the box every deviceFullPoll, while ctx lives,
// whether it refused an upload of this device for lack of space. When it
// did, it calls stop (which ends restic) and sends the box's answer on
// the channel; otherwise it sends nil when ctx ends. The channel always
// receives exactly one value.
func (d *Daemon) watchBoxFull(ctx context.Context, stop context.CancelFunc) <-chan *control.DeviceStatus {
	out := make(chan *control.DeviceStatus, 1)
	l := d.store.Get().DeviceLink
	if l == nil {
		out <- nil
		return out
	}
	box := tunnel.DeriveAddress(l.BoxPublicKey)
	go func() {
		for sleep(ctx, deviceFullPoll) {
			cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			st, err := d.control.DeviceStatus(cctx, box)
			cancel()
			if err == nil && st.StoreFull != "" {
				stop()
				out <- &st
				return
			}
		}
		out <- nil
	}()
	return out
}

// boxFullMessage words a backup the box refused for lack of space
// (contracts §25.2): it asks the box why (the device's storage limit or
// the box's space for laptops) while the session is still open; restic's
// own text follows after "restic:".
func (d *Daemon) boxFullMessage(ctx context.Context, resticErr string) string {
	l := d.store.Get().DeviceLink
	if l == nil {
		return "the server has no more space for this computer. restic: " + resticErr
	}
	var st control.DeviceStatus
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if s, err := d.control.DeviceStatus(cctx, tunnel.DeriveAddress(l.BoxPublicKey)); err == nil {
		st = s
	}
	return boxFullText(l.BoxName, st.StoreFull, st.QuotaBytes, st.UsedBytes) + " restic: " + resticErr
}

// boxFullText is the sentence for a box that refused this laptop's
// uploads (contracts §25.2): for its storage limit, for the box's space
// for laptops ("cap"), or, when the box did not say, plainly.
func boxFullText(box, why string, quota, used uint64) string {
	if box == "" {
		box = "the server"
	}
	switch {
	case why == control.StoreFullQuota && quota > 0:
		return fmt.Sprintf("%s has no more space for this computer: its storage limit there is %s and %s is used. Ask %s's owner to raise it.",
			box, localapi.FormatQuota(quota), localapi.FormatQuota(used), box)
	case why == control.StoreFullCap:
		return fmt.Sprintf("%s's space for clients is full. Ask %s's owner to make room or raise the limit.", box, box)
	}
	return fmt.Sprintf("%s has no more space for this computer. Ask %s's owner to make room.", box, box)
}

// ---- Snapshots, browsing, restore (§24.9.6)

func (d *Daemon) withReadSession(ctx context.Context, fn func(r *restic.Restic, se *session) error) error {
	if !d.boxConnected() {
		return conflict("the server is not connected; try again when it is")
	}
	r, err := d.resticFor(ctx)
	if err != nil {
		return conflict("restic is not available: " + err.Error())
	}
	se, err := d.openSession(ctx, control.DeviceSessionRead, false)
	if err != nil {
		return conflict(err.Error())
	}
	se.repo.NoLock = true
	ferr := fn(r, se)
	res := state.RunResultOK
	msg := ""
	if ferr != nil {
		res, msg = state.RunResultFailed, se.redact(ferr.Error())
	}
	d.endSession(se, control.DeviceSessionEnd{Result: res, Error: msg})
	if ferr != nil {
		return errors.New(se.redact(ferr.Error()))
	}
	return nil
}

func (d *Daemon) handleDeviceSnapshots(_ http.ResponseWriter, r *http.Request) (any, error) {
	out := localapi.SnapshotList{From: "box", Snapshots: []localapi.SnapshotInfo{}, Warnings: []string{}}
	err := d.withReadSession(r.Context(), func(rr *restic.Restic, se *session) error {
		snaps, warns, err := rr.SnapshotsWithWarnings(r.Context(), se.repo)
		if err != nil {
			return err
		}
		slices.SortStableFunc(snaps, func(a, b restic.Snapshot) int { return b.Time.Compare(a.Time) })
		for _, s := range snaps {
			out.Snapshots = append(out.Snapshots, localapi.SnapshotInfo{ID: s.ID, Time: s.Time, Paths: nonNilStrings(s.Paths), TagsLabel: labelFromTags(s.Tags)})
		}
		for _, w := range warns {
			out.Warnings = append(out.Warnings, se.redact(w))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func validSnapshotID(s string) bool {
	if len(s) < 8 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

// snapshotPath turns a path inside a snapshot, as the web UI or a user
// names it, into restic's snapshot form: rooted at "/" with forward
// slashes on every OS. restic writes a Windows drive as the first element
// ("/C/Users/x"), and the web UI builds paths from restic's listings, so
// that form is accepted everywhere; on Windows a native path
// ("C:\Users\x") is accepted too and converted. ok is false for a
// relative path, a path of more than 4096 bytes or a control character.
// windows is the device's OS (a parameter, so both are tested anywhere).
func snapshotPath(p string, windows bool) (string, bool) {
	if p == "" || len(p) > 4096 || strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", false
	}
	if windows {
		p = strings.ReplaceAll(p, `\`, "/")
		if len(p) >= 2 && p[1] == ':' && ('a' <= p[0] && p[0] <= 'z' || 'A' <= p[0] && p[0] <= 'Z') && (len(p) == 2 || p[2] == '/') {
			p = "/" + strings.ToUpper(p[:1]) + p[2:]
		}
	}
	if !strings.HasPrefix(p, "/") {
		return "", false
	}
	return path.Clean(p), true
}

// includePattern escapes a snapshot path for restic's restore --include,
// whose patterns follow filepath.Match on the device's OS. Elsewhere a
// backslash escapes '*', '?', '[', ']' and itself (restic.EscapePattern).
// On Windows a backslash is a separator, not an escape: '*' and '?'
// cannot occur in a Windows file name, and '[' is written as the class
// "[[]" (a ']' outside a class is literal).
func includePattern(p string, windows bool) string {
	if !windows {
		return restic.EscapePattern(p)
	}
	return strings.ReplaceAll(p, "[", "[[]")
}

// restoreIncludes checks a restore's include paths and turns them into
// restic --include patterns (snapshotPath, then includePattern).
func restoreIncludes(in []string, windows bool) ([]string, error) {
	out := make([]string, 0, len(in))
	for _, inc := range in {
		p, ok := snapshotPath(inc, windows)
		if !ok {
			return nil, badRequest("include: absolute paths inside the snapshot")
		}
		out = append(out, includePattern(p, windows))
	}
	return out, nil
}

func (d *Daemon) handleDeviceLs(_ http.ResponseWriter, r *http.Request) (any, error) {
	id := r.PathValue("id")
	if !validSnapshotID(id) && id != "latest" {
		return nil, badRequest("snapshot: 8 to 64 hex characters, or latest")
	}
	p := r.URL.Query().Get("path")
	if p == "" {
		p = "/"
	}
	p, ok := snapshotPath(p, runtime.GOOS == "windows")
	if !ok {
		return nil, badRequest("path: an absolute path")
	}
	out := localapi.LsResult{Path: p, Entries: []localapi.LsEntry{}}
	err := d.withReadSession(r.Context(), func(rr *restic.Restic, se *session) error {
		es, trunc, err := rr.Ls(r.Context(), se.repo, id, p, maxLsEntries)
		if err != nil {
			return err
		}
		for _, e := range es {
			out.Entries = append(out.Entries, localapi.LsEntry{Name: e.Name, Type: e.Type, Size: e.Size, MTime: e.MTime})
		}
		out.Truncated = trunc
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (d *Daemon) handleDeviceRestore(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req localapi.DeviceRestoreRequest
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	if req.Snapshot == "" {
		req.Snapshot = "latest"
	}
	if req.Snapshot != "latest" && !validSnapshotID(req.Snapshot) {
		return nil, badRequest("snapshot: latest or a snapshot id")
	}
	if req.Target != "" && !filepath.IsAbs(req.Target) {
		return nil, badRequest("target: must be an absolute path")
	}
	target := req.Target
	if target != "" {
		target = filepath.Clean(target)
	}
	if _, err := restoreIncludes(req.Include, runtime.GOOS == "windows"); err != nil {
		return nil, err
	}
	if !d.boxConnected() {
		return nil, conflict("the server is not connected; try again when it is")
	}
	l := d.store.Get().DeviceLink
	if l == nil || l.State != state.LinkActive {
		return nil, conflict("this computer is not connected with a server")
	}
	// Pin the snapshot and lay the restore out from its folders.
	var snaps []restic.Snapshot
	err := d.withReadSession(r.Context(), func(rr *restic.Restic, se *session) error {
		var err error
		snaps, err = rr.Snapshots(r.Context(), se.repo)
		return err
	})
	if err != nil {
		return nil, conflict("listing the snapshots: " + err.Error())
	}
	snap, err := pickSnapshot(snaps, req.Snapshot)
	if err != nil {
		return nil, err
	}
	plan, err := d.planRestore(snap, target, req.Include, req.Destinations, req.Force)
	if err != nil {
		return nil, err
	}
	from := "box"
	if !req.Plan {
		plan = restoreplan.Restored(plan)
	}
	if req.Plan {
		return localapi.RestoreJob{SetID: l.SetID, From: from, Snapshot: snap.ID, Target: target,
			Folders: jobFolders(plan, true), State: localapi.RestorePlanned}, nil
	}
	id, err := state.NewID()
	if err != nil {
		return nil, err
	}
	job := &localapi.RestoreJob{ID: id, SetID: l.SetID, From: from, Snapshot: req.Snapshot, Target: target,
		Folders: jobFolders(plan, false), State: localapi.RestoreRunning, StartedAt: d.now().UTC()}
	ctx, cancel := context.WithCancel(d.runCtx)
	d.restores.mu.Lock()
	if j := d.restores.running(from); j != nil {
		d.restores.mu.Unlock()
		cancel()
		return nil, conflict("a restore is already running (" + j.ID + "); one at a time")
	}
	if d.restores.cancel == nil {
		d.restores.cancel = map[string]context.CancelFunc{}
	}
	d.restores.cancel[id] = cancel
	d.restores.jobs = append(d.restores.jobs, job)
	if n := len(d.restores.jobs) - maxRestoreJobs; n > 0 {
		d.restores.jobs = slices.Delete(d.restores.jobs, 0, n)
	}
	out := *job
	d.restores.mu.Unlock()
	d.event(evDevice, "", "", "Restoring snapshot %s into %s.", snap.ShortID, restorePlaces(plan))
	if !d.spawn(func() {
		defer cancel()
		var warnings []string
		err := d.withReadSession(ctx, func(rr *restic.Restic, se *session) error {
			run := func(ctx context.Context, snapshot, target string, includes []string) ([]string, error) {
				return rr.RestoreWithWarnings(ctx, se.repo, snapshot, target, includes)
			}
			w, err := runPlan(ctx, run, id, snap.ID, plan, &d.restores.staged)
			for _, x := range w {
				warnings = append(warnings, se.redact(x))
			}
			return err
		})
		files, bytes := restoreTotals(plan)
		d.restores.mu.Lock()
		delete(d.restores.cancel, id)
		job.EndedAt, job.Files, job.Bytes, job.Warnings = d.now().UTC(), files, bytes, warnings
		if err != nil {
			job.State, job.Error = localapi.RestoreFailed, err.Error()
			if ctx.Err() != nil {
				job.Error = "cancelled; the files restored so far stay in the target"
			}
		} else {
			job.State = localapi.RestoreDone
		}
		d.restores.mu.Unlock()
		// The log has what the restore page shows (redacted by the read
		// session), so a failure can be looked into afterwards.
		for _, w := range warnings {
			d.log.Warn("restore warning", "snapshot", snap.ShortID, "warning", w)
		}
		if err != nil {
			d.log.Warn("restore failed", "snapshot", snap.ShortID, "into", restorePlaces(plan), "err", job.Error)
			d.event(evDevice, "", "", "Restoring snapshot %s into %s failed: %s", snap.ShortID, restorePlaces(plan), job.Error)
			return
		}
		d.log.Info("restore done", "snapshot", snap.ShortID, "into", restorePlaces(plan), "files", files, "bytes", bytes, "warnings", len(warnings))
		d.event(evDevice, "", "", "Restored snapshot %s into %s (%d files).", snap.ShortID, restorePlaces(plan), files)
	}) {
		cancel()
		return nil, conflict("bwfd is stopping")
	}
	return out, nil
}

// deviceRoutes registers the device's own local API routes.
func (d *Daemon) deviceRoutes(handle func(string, func(http.ResponseWriter, *http.Request) (any, error))) {
	handle("POST /v1/enrol", d.handleEnrol)
	handle("GET /v1/enrol", d.handleEnrolStatus)
	handle("POST /v1/enrol/confirm", d.handleEnrolConfirm)
	handle("POST /v1/enrol/cancel", d.handleEnrolCancel)
	handle("POST /v1/enrol/forget", d.handleEnrolForget)
	handle("GET /v1/device", d.handleDeviceSelf)
	handle("PUT /v1/device", d.handleDeviceSettings)
	handle("POST /v1/device/run", d.handleDeviceRun)
	handle("GET /v1/device/history", d.handleDeviceHistory)
	handle("GET /v1/device/suggestions", d.handleDeviceSuggestions)
	handle("GET /v1/device/snapshots", d.handleDeviceSnapshots)
	handle("GET /v1/device/snapshots/{id}/ls", d.handleDeviceLs)
	handle("POST /v1/device/restore", d.handleDeviceRestore)
}

// startDeviceRole starts the device's loops (Run, device role).
func (d *Daemon) startDeviceRole(ctx context.Context) {
	if d.convertedToDevice {
		d.event(evDevice, "", "", "This data directory was an empty server; it is now a client.")
	}
	d.endUnpostedLink()
	// Expire links whose answer was never posted or that never connected.
	d.spawn(func() { d.linkSweepLoop(ctx) })
	d.spawn(func() { d.netWatchLoop(ctx) })
	d.spawn(func() { d.deviceRunnerLoop(ctx) })
	d.startBoxLink()
	_ = os.MkdirAll(filepath.Join(d.cfg.DataDir, "cache"), 0o700)
}

// endUnpostedLink, at start, ends a link whose answer was not posted
// before bwfd stopped (contracts §29): the mailbox it was for is not kept,
// so the code must be entered again. A link of an earlier build that
// waited for this device's confirmation ends the same way.
func (d *Daemon) endUnpostedLink() {
	var box string
	err := d.store.Update(func(s *state.State) error {
		l := s.DeviceLink
		if l == nil || l.State != state.LinkConfirmNeeded {
			return errNoChange
		}
		box = l.BoxName
		s.DeviceLink = nil
		return nil
	})
	if err == nil {
		d.event(evDevice, "", box, "The connection to %s was interrupted before this computer answered its code; enter the code again, or ask the server for a new one.", box)
	}
}

// linkSweepLoop removes a confirm_needed link at its expiry and a
// waiting_box link EnrolWait after it was made (§24.3.6, §29).
func (d *Daemon) linkSweepLoop(ctx context.Context) {
	for sleep(ctx, time.Second) {
		l := d.store.Get().DeviceLink
		if l == nil {
			continue
		}
		now := d.now()
		var msg string
		switch {
		case l.State == state.LinkConfirmNeeded && !now.Before(l.ExpiresAt):
			msg = "This computer could not send its answer to " + l.BoxName + " in time; enter the code again, or ask the server for a new one."
		case l.State == state.LinkWaitingBox && !now.Before(d.pendingLinkEnd(l)):
			msg = "This computer could not connect to " + l.BoxName + "; ask the server for a new code and enter it here."
		default:
			continue
		}
		pub := l.BoxPublicKey
		if err := d.store.Update(func(s *state.State) error { s.DeviceLink = nil; return nil }); err == nil {
			d.stopBoxLink()
			_ = d.tun.RemovePeer(pub)
			d.event(evDevice, "", "", "%s", msg)
		}
	}
}

// applyDeviceSchedule applies a schedule request to a device's schedule
// (contracts §25.5): as a set's, except that the jitter, the device's
// backup window, may be up to 12 hours (state.MaxDeviceWindow) and must
// be less than the interval.
func applyDeviceSchedule(cur state.Schedule, sc *localapi.SetScheduleRequest) (state.Schedule, error) {
	if sc == nil {
		return cur, nil
	}
	out := cur
	if sc.IntervalS != nil {
		if *sc.IntervalS <= 0 || *sc.IntervalS > int64(8*24*time.Hour/time.Second) {
			return cur, badRequest("schedule: interval must be 1, 2, 3, 4, 6, 8, 12 or 24 hours, or 2 to 7 whole days")
		}
		out.Interval = time.Duration(*sc.IntervalS) * time.Second
	}
	if sc.At != nil {
		out.At = strings.TrimSpace(*sc.At)
	}
	if sc.JitterS != nil {
		if *sc.JitterS < 0 || *sc.JitterS > int64(state.MaxDeviceWindow/time.Second) {
			return cur, badRequest("schedule: the backup window must be from 0 to 12 hours")
		}
		out.Jitter = time.Duration(*sc.JitterS) * time.Second
	}
	if err := out.ValidateDevice(); err != nil {
		return cur, badRequest("schedule: " + err.Error())
	}
	return out, nil
}

// deviceSchedule is the device's schedule as a set's, for the box's
// schedule functions: the jitter is drawn from the device's key, and the
// interval's days count from the first connection.
func deviceSchedule(id string, cfg *state.DeviceConfig, l *state.DeviceLink) state.BackupSet {
	return state.BackupSet{ID: id, Schedule: cfg.Schedule, CreatedAt: l.FirstConnectedAt}
}
