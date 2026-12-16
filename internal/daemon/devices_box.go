package daemon

// The box side of devices (contracts §24.3.5, §24.5.1, §24.6 to §24.8):
// enrolments, the enrolled devices' links, their sessions and the device
// routes of the local and control APIs.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/backupwithfriends/bwf/internal/control"
	"github.com/backupwithfriends/bwf/internal/household"
	"github.com/backupwithfriends/bwf/internal/localapi"
	"github.com/backupwithfriends/bwf/internal/pairing"
	"github.com/backupwithfriends/bwf/internal/rendezvous"
	"github.com/backupwithfriends/bwf/internal/restic"
	"github.com/backupwithfriends/bwf/internal/state"
	"github.com/backupwithfriends/bwf/internal/storage"
	"github.com/backupwithfriends/bwf/internal/tunnel"
)

// Event kinds of devices (contracts §24.15).
const (
	evDevices = "devices" // box: enrolments, devices, their runs
	evDevice  = "device"  // device: its link and runs
)

// Session limits per device (contracts §24.7.4).
const (
	maxBackupSessions = 1
	maxReadSessions   = 2
	// deviceRecentControl: a device whose last control request is younger
	// than this counts as connected (§24.5.1).
	deviceRecentControl = 60 * time.Second
	// deviceSeenPersist: last_seen_at is written at most this often.
	deviceSeenPersist = 10 * time.Minute
	// enrolOutcomeTTL: finished enrolments are remembered this long.
	enrolOutcomeTTL = 24 * time.Hour
	// deviceKeepalive is the keepalive while a device is connected or in
	// a window after a newer blob.
	deviceKeepalive = 25 * time.Second
)

// boxDevState is the box's in-memory device state.
type boxDevState struct {
	mu       sync.Mutex
	workers  map[string]context.CancelFunc // enrolment workers by enrolment id
	outcomes map[string]enrolOutcome       // finished enrolments by id
	links    map[string]*devLink           // device link managers by device id
	sessions map[string]*devSession        // by session id
	// lastControl is when each device last called the control API
	// (monotonic), and fullAt when its quota or the cap last refused an
	// upload.
	lastControl map[string]time.Time
	fullAt      map[string]time.Time
	fullByCap   map[string]bool   // the last refusal was the box-wide cap, not the quota
	software    map[string]string // the software each device's hello reported
	// rvPace paces every device link's rendezvous requests together
	// (contracts §25.4; rvpace.go).
	rvPace *tokenBucket
}

type enrolOutcome struct {
	e  localapi.Enrolment
	at time.Time
}

// devSession is one live session (contracts §24.7.4). Sessions live in
// memory only.
type devSession struct {
	id       string
	deviceID string
	setID    string
	kind     string
	started  time.Time // box clock
	expires  time.Time
	release  func() // releases the set's shared operation; called once
}

func (bd *boxDevState) init() {
	bd.workers = map[string]context.CancelFunc{}
	bd.outcomes = map[string]enrolOutcome{}
	bd.links = map[string]*devLink{}
	bd.sessions = map[string]*devSession{}
	bd.lastControl = map[string]time.Time{}
	bd.fullAt = map[string]time.Time{}
	bd.fullByCap = map[string]bool{}
	bd.software = map[string]string{}
	bd.rvPace = newTokenBucket(deviceRVRate, deviceRVBurst)
}

// ---- Names and references

// deviceNameTaken reports whether name (trimmed, case-insensitive) is the
// name of an enrolled device, a pending enrolment or a set label, except
// the set exceptSet (a reattach keeps its set's label).
func deviceNameTaken(s *state.State, name, exceptSet, exceptDevice string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	for _, dv := range s.Devices {
		if dv.ID != exceptDevice && strings.ToLower(dv.Name) == n {
			return true
		}
	}
	for _, pe := range s.PendingEnrolments {
		if strings.ToLower(pe.Name) == n {
			return true
		}
	}
	for _, b := range s.Sets {
		if b.ID == exceptSet {
			continue
		}
		if dv, ok := s.DeviceForSet(b.ID); ok && dv.ID == exceptDevice {
			continue
		}
		if strings.ToLower(b.Label) == n {
			return true
		}
	}
	return false
}

// checkDeviceName applies the label rule (§19.3.2) and the display name
// rule (the name travels in slot a).
func checkDeviceName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if !state.ValidSetLabel(name) || !pairing.ValidDisplayName(name) {
		return "", badRequest("name: 1 to 64 printable characters, no control characters")
	}
	return name, nil
}

// findDevice resolves a device reference: its id, a unique id prefix of
// at least 4 hex characters, or its name (case-insensitive).
func findDevice(s *state.State, ref string) (*state.Device, error) {
	ref = strings.TrimSpace(ref)
	if dv, ok := s.DeviceByID(ref); ok {
		return dv, nil
	}
	var hits []*state.Device
	if len(ref) >= 4 && isHex(ref) {
		for i := range s.Devices {
			if strings.HasPrefix(s.Devices[i].ID, ref) {
				hits = append(hits, &s.Devices[i])
			}
		}
	}
	if len(hits) == 0 {
		for i := range s.Devices {
			if strings.EqualFold(s.Devices[i].Name, ref) {
				hits = append(hits, &s.Devices[i])
			}
		}
	}
	switch len(hits) {
	case 0:
		return nil, notFound("no client " + ref + " (see bwf client list)")
	case 1:
		return hits[0], nil
	}
	return nil, conflict("the reference " + ref + " matches several clients; use more of the id")
}

func isHex(s string) bool {
	_, err := hex.DecodeString(s + strings.Repeat("0", len(s)%2))
	return err == nil && strings.ToLower(s) == s
}

// ---- Enrolment (contracts §24.3.5)

// handleAddDevice is POST /v1/devices.
func (d *Daemon) handleAddDevice(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req localapi.DeviceAddRequest
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	ctx := r.Context()
	d.expireEnrolments(ctx)
	name, err := checkDeviceName(req.Name)
	if err != nil {
		return nil, err
	}
	// The code's life (contracts §29): the request's, else the default.
	life := d.timing.EnrolCode
	if req.ExpiresSeconds != 0 {
		life = time.Duration(req.ExpiresSeconds) * time.Second
		if req.ExpiresSeconds < 0 || localapi.CheckCodeLife(life) != nil {
			return nil, badRequest("expires_seconds: a connection code lasts from 600 seconds (10 minutes) to 86400 seconds (24 hours)")
		}
	}
	st := d.store.Get()
	if !pairing.ValidDisplayName(st.DisplayName) {
		return nil, badRequest("this server's display name is not valid; set one with: bwf settings --display-name NAME")
	}
	// Steps 1 to 4, checked again in the write.
	var reattach string
	if req.Set != "" {
		if req.AllFriends != nil || req.Destinations != nil || req.HomeOnly {
			return nil, badRequest("set: a reattached client keeps its set's destinations; give no all_friends, destinations or home_only")
		}
		b, err := findSet(st, req.Set)
		if err != nil {
			return nil, err
		}
		if !b.IsDeviceSet() {
			return nil, badRequest("set: " + b.Label + " is not a client's set")
		}
		if b.DeviceID != "" {
			return nil, conflict("the set " + b.Label + " already has a client")
		}
		if b.FetchNeeded {
			return nil, conflict("bring this set's copy home first: bwf set fetch " + b.Label + " --from FRIEND")
		}
		reattach = b.ID
	}
	n := 0
	if req.AllFriends != nil {
		n++
	}
	if req.Destinations != nil {
		n++
	}
	if req.HomeOnly {
		n++
	}
	if n > 1 {
		return nil, badRequest("give one of all_friends, destinations and home_only")
	}
	// A new set is home only unless the request names friends or every
	// friend (contracts §25.3): there is no default of every friend.
	allFriends := reattach == "" && req.AllFriends != nil && *req.AllFriends
	// The new device's storage limit, resolved now (§25.2): the request's,
	// else the box's default for new devices.
	quota := st.Settings.DeviceDefaultQuotaBytes
	if req.QuotaBytes != nil {
		if *req.QuotaBytes > localapi.MaxQuota {
			return nil, badRequest(fmt.Sprintf("quota_bytes: at most %d bytes", uint64(localapi.MaxQuota)))
		}
		quota = *req.QuotaBytes
	}
	var dests []string
	if req.Destinations != nil {
		for _, ref := range *req.Destinations {
			p, err := findPartner(st, ref)
			if err != nil {
				return nil, badRequest("destinations: " + err.Error())
			}
			if slices.Contains(dests, p.ID) {
				return nil, badRequest("destinations: " + partnerName(*p) + " is listed twice")
			}
			dests = append(dests, p.ID)
		}
	}
	check := func(s *state.State) error {
		if deviceNameTaken(s, name, reattach, "") {
			return conflict("the name " + name + " is already used by a client, a connection or a backup set")
		}
		if len(s.PendingEnrolments) >= state.MaxPendingEnrolments {
			return conflict(fmt.Sprintf("%d connection codes are already waiting; cancel one first: bwf client cancel NAME (see bwf client list), or Clients in the web UI", state.MaxPendingEnrolments))
		}
		if _, deviceSets := s.CountSets(); reattach == "" && deviceSets+countNewSets(s) >= state.MaxDeviceSets {
			return conflict(deviceCeilingMessage)
		}
		return nil
	}
	if err := check(st); err != nil {
		return nil, err
	}
	// Step 6: the rendezvous.
	addr, _, err := d.rendezvous()
	if err != nil {
		return nil, err
	}
	rv := d.client(addr)
	if err := d.checkRendezvous(ctx, rv, addr); err != nil {
		return nil, err
	}
	// Step 7: the code and its keys (contracts §29).
	code, err := pairing.NewDeviceCode(addr.Host, addr.Port)
	if err != nil {
		return nil, err
	}
	root := pairing.DeriveEnrolRoot(code.Secret)
	mailbox, key := pairing.DeriveEnrolKeys(root)
	share, err := pairing.NewSecretShare()
	if err != nil {
		return nil, err
	}
	msgA, err := pairing.SealEnrolMessage(key, mailbox, pairing.SlotA, pairing.EnrolMessage{
		Role:          pairing.EnrolRoleBox,
		PublicKey:     d.ownPub,
		DisplayName:   st.DisplayName,
		DeviceName:    name,
		ProtoVersions: pairing.EnrolProtoVersions,
		KeyShare:      share.KeyShare(),
		Software:      d.software,
	})
	if err != nil {
		return nil, err
	}
	id, err := state.NewID()
	if err != nil {
		return nil, err
	}
	now := d.now().UTC()
	pe := state.PendingEnrolment{
		ID: id, Name: name, SetID: reattach, AllFriends: allFriends, Destinations: dests, QuotaBytes: quota,
		EnrolRoot: state.EnrolRoot(root), ShareA: state.SecretShare(share), MessageA: msgA,
		Rendezvous: addr.String(), CreatedAt: now, ExpiresAt: now.Add(life),
	}
	// Step 8.
	if err := d.store.Update(func(s *state.State) error {
		if err := check(s); err != nil {
			return err
		}
		s.PendingEnrolments = append(s.PendingEnrolments, pe)
		return nil
	}); err != nil {
		return nil, err
	}
	// Step 9.
	if err := rv.PutMailbox(ctx, mailbox, rendezvous.SlotA, msgA); err != nil {
		_ = d.store.Update(func(s *state.State) error { removeEnrolment(s, id); return nil })
		return nil, rendezvousError(err)
	}
	// Step 10.
	d.startEnrolWorker(pe)
	d.log.Info("connection code made", "enrolment", id, "name", name, "expires_at", pe.ExpiresAt)
	d.event(evDevices, "", "", "A connection code for %s was made; it is valid until %s.", name, pe.ExpiresAt.Local().Format("2006-01-02 15:04"))
	out := enrolmentView(d.store.Get(), pe)
	out.Code = code.SecretString()
	return out, nil
}

// deviceCeilingMessage refuses a device beyond state.MaxDeviceSets
// (contracts §25.4): a technical ceiling, not a product limit.
var deviceCeilingMessage = fmt.Sprintf("This server already keeps %d clients' backup sets, the most it handles. Delete the set of a client you removed first.", state.MaxDeviceSets)

// countNewSets is the sets pending enrolments will create.
func countNewSets(s *state.State) int {
	n := 0
	for _, pe := range s.PendingEnrolments {
		if pe.SetID == "" {
			n++
		}
	}
	return n
}

func removeEnrolment(s *state.State, id string) bool {
	for i := range s.PendingEnrolments {
		if s.PendingEnrolments[i].ID == id {
			s.PendingEnrolments = slices.Delete(s.PendingEnrolments, i, i+1)
			return true
		}
	}
	return false
}

// enrolmentView describes a pending enrolment (no code).
func enrolmentView(st *state.State, pe state.PendingEnrolment) localapi.Enrolment {
	e := localapi.Enrolment{ID: pe.ID, Name: pe.Name, SetID: pe.SetID, State: localapi.EnrolWaiting,
		ExpiresAt: pe.ExpiresAt, CreatedAt: pe.CreatedAt, QuotaBytes: pe.QuotaBytes}
	// Where a new set will go (contracts §25.3); a reattach keeps its
	// set's destinations.
	if pe.SetID == "" {
		e.AllFriends = pe.AllFriends
		for _, pid := range pe.Destinations {
			if p, ok := st.Pairing(pid); ok {
				e.Destinations = append(e.Destinations, partnerName(*p))
			}
		}
		e.HomeOnly = !e.AllFriends && len(e.Destinations) == 0
	}
	if c := pe.Candidate; c != nil {
		e.State = localapi.EnrolConfirmNeeded
		e.PublicKey = c.PublicKey.String()
		e.OS, e.Arch, e.Software, e.ReceivedAt = c.OS, c.Arch, c.Software, c.ReceivedAt
	}
	return e
}

// enrolmentWords adds the six words to a candidate's view.
func (d *Daemon) enrolmentWords(e *localapi.Enrolment, pe state.PendingEnrolment) {
	if pe.Candidate != nil {
		if w, err := pairing.VerificationPhrase(d.ownPub, pe.Candidate.PublicKey); err == nil {
			e.Words = w
		}
	}
}

func (d *Daemon) startEnrolWorker(pe state.PendingEnrolment) {
	ctx, cancel := context.WithCancel(d.runCtx)
	d.devs.mu.Lock()
	if old := d.devs.workers[pe.ID]; old != nil {
		old()
	}
	d.devs.workers[pe.ID] = cancel
	d.devs.mu.Unlock()
	if !d.spawn(func() { d.runEnrolWorker(ctx, pe) }) {
		cancel()
	}
}

func (d *Daemon) stopEnrolWorker(id string) {
	d.devs.mu.Lock()
	cancel := d.devs.workers[id]
	delete(d.devs.workers, id)
	d.devs.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// runEnrolWorker re-puts slot a and long-polls slot b until a reply, the
// expiry or a cancel (§12.2's inviter worker).
func (d *Daemon) runEnrolWorker(ctx context.Context, pe state.PendingEnrolment) {
	rv, err := d.clientFor(pe.Rendezvous)
	if err != nil {
		d.endEnrolment(pe.ID, localapi.EnrolFailed, "the connection's meeting point address is invalid", "")
		return
	}
	mailbox, key := pairing.DeriveEnrolKeys(pairing.EnrolRoot(pe.EnrolRoot))
	backoff := inviteBackoffMin
	retry := func(err error) bool {
		wait := backoff
		if ra, ok := rendezvous.RetryAfter(err); ok && ra > wait {
			wait = ra
		}
		backoff = min(backoff*2, inviteBackoffMax)
		return sleep(ctx, wait)
	}
	for ctx.Err() == nil {
		left := pe.ExpiresAt.Sub(d.now())
		if left <= 0 {
			d.deleteMailbox(pe.Rendezvous, mailbox)
			d.endEnrolment(pe.ID, localapi.EnrolExpired, "", "")
			return
		}
		err := rv.PutMailbox(ctx, mailbox, rendezvous.SlotA, pe.MessageA)
		switch {
		case errors.Is(err, rendezvous.ErrConflict), errors.Is(err, rendezvous.ErrGone):
			d.endEnrolment(pe.ID, localapi.EnrolFailed, "the connection code was cancelled or tampered with at the meeting point", "")
			return
		case err != nil:
			if !retry(err) {
				return
			}
			continue
		}
		body, err := rv.GetMailbox(ctx, mailbox, rendezvous.SlotB, min(rendezvous.MaxWait, left))
		switch {
		case err == nil:
			d.completeEnrolment(pe, mailbox, key, body)
			return
		case errors.Is(err, rendezvous.ErrNotFound):
			backoff = inviteBackoffMin
		case errors.Is(err, rendezvous.ErrGone):
			d.endEnrolment(pe.ID, localapi.EnrolFailed, "the connection code was cancelled at the meeting point", "")
			return
		default:
			if !retry(err) {
				return
			}
		}
	}
}

// completeEnrolment handles slot b (contracts §29): check it and enrol
// the device at once, in one write: there is no confirmation. Whatever
// refuses the device ends the enrolment as failed, with an event that
// says what to do.
func (d *Daemon) completeEnrolment(pe state.PendingEnrolment, mailbox pairing.MailboxID, key pairing.PairingKey, body []byte) {
	fail := func(msg string) {
		d.log.Warn("client connection failed", "enrolment", pe.ID, "name", pe.Name, "reason", msg)
		d.deleteMailbox(pe.Rendezvous, mailbox)
		d.endEnrolment(pe.ID, localapi.EnrolFailed, msg, "")
	}
	msg, err := pairing.OpenEnrolMessage(key, mailbox, pairing.SlotB, body)
	if err != nil {
		fail("the reply to this connection code could not be read")
		return
	}
	if msg.PublicKey == d.ownPub {
		fail("the reply carries this server's own key")
		return
	}
	st := d.store.Get()
	if reason := d.keyInUse(st, msg.PublicKey, pe.ID); reason != "" {
		fail(reason)
		return
	}
	v, err := pairing.NegotiateVersion(pairing.EnrolProtoVersions, msg.ProtoVersions)
	if err != nil {
		fail("the client speaks no common connection protocol version; update the older side")
		return
	}
	ds, err := pairing.DeriveDeviceSecret(pairing.SecretShare(pe.ShareA), pairing.SlotA, msg.KeyShare)
	if err != nil {
		fail("the client's reply is invalid")
		return
	}
	c := state.EnrolCandidate{
		PublicKey: msg.PublicKey, DeviceSecret: state.PairSecret(ds), ProtoVersion: v,
		Software: msg.Software, OS: msg.OS, Arch: msg.Arch, ReceivedAt: d.now().UTC(),
	}
	dev, set, err := d.enrolCandidate(pe.ID, c)
	if errors.Is(err, errNoChange) {
		return // cancelled meanwhile
	}
	if err != nil {
		fail(enrolFailText(err))
		return
	}
	d.deleteMailbox(pe.Rendezvous, mailbox)
	d.stopEnrolWorkerEntry(pe.ID)
	d.enrolled(pe, dev, set)
}

// enrolFailText is what an event says when a device's answer cannot be
// enrolled: the reason and the next step.
func enrolFailText(err error) string {
	if errors.Is(err, errSetsNeedImport) {
		return err.Error()
	}
	return err.Error() + "; make a new code"
}

// enrolCandidate turns the pending enrolment id into a device with the
// answer c, in one store.Update (contracts §24.3.5's single write, done
// when slot b arrives, §29). errNoChange: the enrolment is gone.
func (d *Daemon) enrolCandidate(id string, c state.EnrolCandidate) (state.Device, state.BackupSet, error) {
	devID, err := state.NewID()
	if err != nil {
		return state.Device{}, state.BackupSet{}, err
	}
	key, err := household.NewKey() // used only if the box has none yet
	if err != nil {
		return state.Device{}, state.BackupSet{}, err
	}
	holdsRepo, repoErr := d.setsDirHoldsRepo()
	caps := d.friendCaps()
	now := c.ReceivedAt
	var dev state.Device
	var set state.BackupSet
	keyMade := false
	err = d.store.Update(func(s *state.State) error {
		keyMade = false
		p, ok := s.PendingEnrolmentByID(id)
		if !ok {
			return errNoChange
		}
		pe := *p
		if !now.Before(p.ExpiresAt) {
			return errors.New("the connection code expired before the client's answer was read")
		}
		if reason := d.keyInUse(s, c.PublicKey, id); reason != "" {
			return errors.New(reason)
		}
		// The name is checked against everything but this enrolment.
		removeEnrolment(s, id)
		if deviceNameTaken(s, pe.Name, pe.SetID, "") {
			return errors.New("the name " + pe.Name + " is now used by another client or set")
		}
		dev = state.Device{
			ID: devID, Name: pe.Name, PublicKey: c.PublicKey, DeviceSecret: c.DeviceSecret,
			Rendezvous: pe.Rendezvous, ProtoVersion: c.ProtoVersion, Software: c.Software, OS: c.OS, Arch: c.Arch,
			CreatedAt: pe.CreatedAt, EnrolledAt: now, QuotaBytes: pe.QuotaBytes,
		}
		if pe.SetID != "" {
			b, ok := s.BackupSet(pe.SetID)
			if !ok || !b.IsDeviceSet() || b.DeviceID != "" {
				return errors.New("the set to continue is gone or has a client now")
			}
			b.DeviceID, b.DeviceRevokedAt = devID, time.Time{}
			dev.SetID = b.ID
			// It reads the set's history only once the owner confirms
			// it (contracts §29.12).
			dev.ConfirmNeeded = true
			set = *b
		} else {
			if _, deviceSets := s.CountSets(); deviceSets >= state.MaxDeviceSets {
				return errors.New(deviceCeilingMessage)
			}
			sid, err := state.NewID()
			if err != nil {
				return err
			}
			b := state.BackupSet{
				ID: sid, Label: pe.Name, Sources: []string{}, Excludes: []string{},
				Schedule:  state.Schedule{Interval: defaultSetInterval, At: "12:00", Jitter: defaultSetJitter},
				Retention: state.DefaultRetention(), CreatedAt: now,
				Source: state.SetSourceDevice, DeviceID: devID,
			}
			all := pe.AllFriends
			dests := slices.Clone(pe.Destinations)
			sreq := localapi.SetRequest{AllFriends: &all}
			if !all {
				sreq.Destinations = &dests
			}
			if err := applyDestinations(s, &b, sreq, now); err != nil {
				return err
			}
			if err := checkPerFriendCap(s, nil, &b, caps); err != nil {
				return err
			}
			dev.SetID = sid
			s.Sets = append(s.Sets, b)
			set = b
		}
		if s.Recovery.HouseholdKey.IsZero() {
			if err := newKeyAllowed(holdsRepo, repoErr); err != nil {
				return err
			}
			s.Recovery = state.Recovery{HouseholdKey: key.Secret(), CreatedAt: now}
			keyMade = true
		}
		s.Devices = append(s.Devices, dev)
		return nil
	})
	if err != nil {
		return state.Device{}, state.BackupSet{}, err
	}
	if keyMade {
		d.log.Info("household key created with the first client")
		d.event(evRecovery, "", "", "A household key was created. Save the recovery sheet: bwf recovery show, then bwf recovery confirm.")
		d.kickLifecycles()
	}
	return dev, set, nil
}

// enrolled starts serving a device that has just joined and tells the
// owner (contracts §29): an event, and the join notice in status.
func (d *Daemon) enrolled(pe state.PendingEnrolment, dev state.Device, set state.BackupSet) {
	outcome := enrolmentView(d.store.Get(), pe)
	outcome.State, outcome.DeviceID = localapi.EnrolDone, dev.ID
	outcome.PublicKey, outcome.OS, outcome.Arch, outcome.Software, outcome.ReceivedAt = dev.PublicKey.String(), dev.OS, dev.Arch, dev.Software, dev.EnrolledAt
	if w, err := pairing.VerificationPhrase(d.ownPub, dev.PublicKey); err == nil {
		outcome.Words = w
	}
	d.devs.mu.Lock()
	d.devs.outcomes[pe.ID] = enrolOutcome{e: outcome, at: d.now()}
	d.devs.mu.Unlock()
	if err := d.startDevice(dev); err != nil {
		d.log.Warn("could not start serving a new client", "device", dev.Name, "err", err)
	}
	d.spawn(func() { d.initDeviceRepo(d.runCtx, set.ID) })
	st := d.store.Get()
	where := goesTo(d.setView(st, set))
	d.log.Info("client added", "device", dev.Name, "device_id", dev.ID, "device_key", dev.PublicKey, "set_id", dev.SetID,
		"os", dev.OS, "arch", dev.Arch, "software", dev.Software)
	what := fmt.Sprintf("Its backups go to the set %s (%s).", set.Label, where)
	if pe.SetID != "" {
		d.event(evDevices, dev.ID, dev.Name, "%s (%s/%s) joined this server with its connection code to continue the set %s (%s). It gets nothing from that set until you confirm it: bwf client confirm %q if it is yours, else bwf client revoke %q. Unconfirmed, it is removed on %s.",
			dev.Name, dev.OS, dev.Arch, set.Label, where, dev.Name, dev.Name, fmtDate(dev.ConfirmBy()))
		what = ""
	} else if where == "home only" && len(st.Pairings) > 0 {
		// A new set is home only until the owner picks friends
		// (contracts §25.3).
		what += fmt.Sprintf(" To copy them to friends: bwf set edit %q --to FRIEND.", set.Label)
	}
	if what != "" {
		d.event(evDevices, dev.ID, dev.Name, "%s (%s/%s) joined this server with its connection code. %s Not yours? Remove it: bwf client revoke %q",
			dev.Name, dev.OS, dev.Arch, what, dev.Name)
	}
	d.wakeRunner()
	d.wakeMirrors("")
	d.wakeAlertCheck()
}

// stopEnrolWorkerEntry forgets a worker that ends by itself.
func (d *Daemon) stopEnrolWorkerEntry(id string) {
	d.devs.mu.Lock()
	delete(d.devs.workers, id)
	d.devs.mu.Unlock()
}

// keyInUse says why a device key cannot be enrolled: it is a partner's,
// an enrolled device's or another candidate's ("" if free).
func (d *Daemon) keyInUse(s *state.State, pub tunnel.PublicKey, exceptEnrolment string) string {
	if pub == d.ownPub {
		return "the key is this server's own"
	}
	for _, p := range s.Pairings {
		if p.PartnerPublicKey == pub {
			return "the key is a friend's server key"
		}
	}
	for _, dv := range s.Devices {
		if dv.PublicKey == pub {
			return "this client is already connected as " + dv.Name
		}
	}
	for _, pe := range s.PendingEnrolments {
		if pe.ID != exceptEnrolment && pe.Candidate != nil && pe.Candidate.PublicKey == pub {
			return "this client already answered another connection code"
		}
	}
	return ""
}

// endEnrolment removes a pending enrolment and records its outcome.
func (d *Daemon) endEnrolment(id, outcome, msg, deviceID string) {
	var pe state.PendingEnrolment
	found := false
	_ = d.store.Update(func(s *state.State) error {
		if p, ok := s.PendingEnrolmentByID(id); ok {
			pe, found = *p, true
			removeEnrolment(s, id)
			return nil
		}
		return errNoChange
	})
	d.stopEnrolWorker(id)
	if !found {
		return
	}
	e := enrolmentView(d.store.Get(), pe)
	e.State, e.Error, e.DeviceID = outcome, msg, deviceID
	e.PublicKey, e.Words = "", ""
	d.devs.mu.Lock()
	d.devs.outcomes[id] = enrolOutcome{e: e, at: d.now()}
	d.devs.mu.Unlock()
	switch outcome {
	case localapi.EnrolExpired:
		d.event(evDevices, "", "", "The connection code for %s expired.", pe.Name)
	case localapi.EnrolFailed:
		d.event(evDevices, "", "", "The connection of %s failed: %s", pe.Name, msg)
	}
}

// expireEnrolments ends enrolments past their expiry and forgets old
// outcomes.
func (d *Daemon) expireEnrolments(_ context.Context) {
	now := d.now()
	for _, pe := range d.store.Get().PendingEnrolments {
		if !now.Before(pe.ExpiresAt) {
			if pe.Candidate == nil {
				mailbox, _ := pairing.DeriveEnrolKeys(pairing.EnrolRoot(pe.EnrolRoot))
				d.spawn(func() { d.deleteMailbox(pe.Rendezvous, mailbox) })
			}
			d.endEnrolment(pe.ID, localapi.EnrolExpired, "", "")
		}
	}
	d.devs.mu.Lock()
	for id, o := range d.devs.outcomes {
		if now.Sub(o.at) > enrolOutcomeTTL {
			delete(d.devs.outcomes, id)
		}
	}
	d.devs.mu.Unlock()
}

// handleGetEnrolment is GET /v1/devices/enrolments/{id}.
func (d *Daemon) handleGetEnrolment(_ http.ResponseWriter, r *http.Request) (any, error) {
	d.expireEnrolments(r.Context())
	id := r.PathValue("id")
	st := d.store.Get()
	if p, ok := st.PendingEnrolmentByID(id); ok {
		e := enrolmentView(st, *p)
		d.enrolmentWords(&e, *p)
		return e, nil
	}
	d.devs.mu.Lock()
	o, ok := d.devs.outcomes[id]
	d.devs.mu.Unlock()
	if ok {
		return o.e, nil
	}
	return nil, notFound("no such connection (finished connections are kept for 24 hours)")
}

// handleConfirmEnrolment is POST /v1/devices/enrolments/{id}/confirm, a
// route of earlier builds (contracts §29): a device now joins when it
// answers its code.
func (d *Daemon) handleConfirmEnrolment(_ http.ResponseWriter, _ *http.Request) (any, error) {
	return nil, gone(confirmGone)
}

// confirmGone answers the confirmation routes of earlier builds.
const confirmGone = "confirmation is no longer needed: a client joins its server as soon as it uses its code"

// handleCancelEnrolment is DELETE /v1/devices/enrolments/{id}.
func (d *Daemon) handleCancelEnrolment(_ http.ResponseWriter, r *http.Request) (any, error) {
	id := r.PathValue("id")
	p, ok := d.store.Get().PendingEnrolmentByID(id)
	if !ok {
		return nil, notFound("no such pending connection")
	}
	pe := *p
	outcome := localapi.EnrolDeclined
	if pe.Candidate == nil {
		outcome = localapi.EnrolCancelled
		d.stopEnrolWorker(id)
		mailbox, _ := pairing.DeriveEnrolKeys(pairing.EnrolRoot(pe.EnrolRoot))
		d.deleteMailbox(pe.Rendezvous, mailbox)
	}
	d.endEnrolment(id, outcome, "", "")
	d.event(evDevices, "", "", "The connection of %s was %s.", pe.Name, outcome)
	d.devs.mu.Lock()
	o := d.devs.outcomes[id]
	d.devs.mu.Unlock()
	return o.e, nil
}

// ---- Starting and stopping devices

// deviceKeys are a device link's keys.
func deviceKeys(dv state.Device) pairing.PairKeys {
	return pairing.DerivePairKeys(pairing.PairSecret(dv.DeviceSecret))
}

// startDevice adds the device's peer (no address, keepalive off), serves
// its repository and starts its link manager.
func (d *Daemon) startDevice(dv state.Device) error {
	keys := deviceKeys(dv)
	if err := d.tun.AddPeer(tunnel.PeerConfig{PublicKey: dv.PublicKey, PresharedKey: keys.WireGuardPSK, PersistentKeepalive: -1}); err != nil {
		return fmt.Errorf("configure WireGuard peer for the client %s: %w", dv.Name, err)
	}
	if err := d.serveDevice(dv); err != nil {
		d.log.Warn("cannot serve a client's repository", "device", dv.Name, "err", err)
	}
	d.startDevLink(dv)
	return nil
}

// serveDevice registers the device's repository with the storage service.
func (d *Daemon) serveDevice(dv state.Device) error {
	id, setID, quota := dv.ID, dv.SetID, dv.QuotaBytes
	repoDir := d.setLocalRepo(setID)
	if err := os.MkdirAll(filepath.Dir(repoDir), 0o700); err != nil {
		return err
	}
	cap := func() uint64 {
		c := d.store.Get().Settings.DeviceStoreCapBytes
		if c == 0 {
			return ^uint64(0)
		}
		used := d.storage.DeviceUsage()
		if used >= c {
			return 0
		}
		return c - used
	}
	repo, err := d.storage.AddDevice(d.runCtx, id, tunnel.DeriveAddress(dv.PublicKey), repoDir,
		storage.DevicePolicy{QuotaBytes: quota}, func() storage.DeviceAccess { return d.deviceAccess(id) }, cap)
	if err != nil {
		return err
	}
	repo.SetOnFull(func(byCap bool) {
		d.devs.mu.Lock()
		d.devs.fullAt[id] = time.Now()
		d.devs.fullByCap[id] = byCap
		d.devs.mu.Unlock()
	})
	return nil
}

// startDevices starts every enrolled device (Run, box role).
func (d *Daemon) startDevices(st *state.State) error {
	for _, dv := range st.Devices {
		if err := d.startDevice(dv); err != nil {
			return err
		}
	}
	for _, pe := range st.PendingEnrolments {
		if pe.Candidate == nil {
			d.startEnrolWorker(pe)
		}
	}
	return nil
}

// stopDevice ends a device's sessions, removes its peer, stops serving it
// and stops its manager.
func (d *Daemon) stopDevice(dv state.Device, reason string) {
	d.endDeviceSessions(dv.ID, state.RunResultFailed, reason)
	_ = d.tun.RemovePeer(dv.PublicKey)
	d.storage.RemoveDevice(dv.ID)
	d.stopDevLink(dv.ID)
}

// initDeviceRepo initialises a device set's repository in the background
// after a confirmation (§24.8.2), if restic is usable.
func (d *Daemon) initDeviceRepo(ctx context.Context, setID string) {
	if _, err := os.Stat(filepath.Join(d.setLocalRepo(setID), "config")); err == nil {
		return
	}
	r, err := d.resticFor(ctx)
	if err != nil {
		return // the first session does it, or answers 503
	}
	l := d.live(setID)
	if !l.op.TryLock() {
		return
	}
	defer l.op.Unlock()
	if err := d.initDeviceRepoLocked(ctx, r, setID); err != nil {
		d.log.Warn("could not initialise a client's repository", "set_id", setID, "err", err)
	}
}

// ---- Revoke, rename, edit

// handleRevokeDevice is POST /v1/devices/{ref}/revoke (§24.8.4).
func (d *Daemon) handleRevokeDevice(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req localapi.RevokeRequest
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	st := d.store.Get()
	dv, err := findDevice(st, r.PathValue("ref"))
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(strings.TrimSpace(req.ConfirmName), dv.Name) {
		return nil, badRequest("confirm_name: type the client's name, " + dv.Name + ", to remove it")
	}
	return d.revokeDevice(*dv, "")
}

// revokeDevice removes a device (§24.8.4). why, when given, is the
// event's text; else the event says it was removed.
func (d *Daemon) revokeDevice(dev state.Device, why string) (localapi.RevokeResult, error) {
	st := d.store.Get()
	was := d.deviceView(st, dev)
	keys := deviceKeys(dev)
	now := d.now().UTC()
	err := d.store.Update(func(s *state.State) error {
		cur, ok := s.DeviceByID(dev.ID)
		if !ok {
			return notFound("the client was removed meanwhile")
		}
		counter := pairing.NextCounter(cur.OurBlobCounter, now)
		body, err := pairing.SealEndpointBlob(keys.SealKey(pairing.SlotA), keys.PairID, pairing.SlotA, pairing.EndpointBlob{
			Candidates: []pairing.Candidate{}, Timestamp: now, Counter: counter, Retired: pairing.RetiredRevoked,
		}, pairing.BlobOptions{DeviceLink: true})
		if err != nil {
			return err
		}
		s.RetiredBlobs = append(s.RetiredBlobs, state.RetiredBlob{
			Rendezvous: dev.Rendezvous, PairID: keys.PairID, Slot: string(pairing.SlotA), Blob: body, Since: now,
		})
		s.RemoveDevice(dev.ID, now)
		clearDeviceAlert(s, dev.SetID, dev.Name, now)
		return nil
	})
	if err != nil {
		return localapi.RevokeResult{}, err
	}
	d.stopDevice(dev, "revoked")
	d.kickRetired()
	st = d.store.Get()
	b, _ := st.BackupSet(dev.SetID)
	var setView localapi.Set
	if b != nil {
		setView = d.setView(st, *b)
	}
	d.log.Info("client revoked", "device", dev.Name, "device_id", dev.ID)
	if why != "" {
		d.event(evDevices, dev.ID, dev.Name, "%s", why)
	} else {
		d.event(evDevices, dev.ID, dev.Name, "%s was removed. Its backups stay on this server as the set %s (%s); delete the set if you no longer need them.",
			dev.Name, setView.Label, goesTo(setView))
	}
	d.wakeAlertCheck()
	return localapi.RevokeResult{Device: was, Set: setView}, nil
}

// handleConfirmDevice is POST /v1/devices/{ref}/confirm (contracts
// §29.12): the owner confirms a device that continues an earlier set; it
// may then open sessions and so read the set's history.
func (d *Daemon) handleConfirmDevice(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req localapi.ConfirmDeviceRequest
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	if !req.WordsMatch {
		return nil, badRequest("words_match: confirm only a client you are adding yourself, whose six words match these")
	}
	ref := r.PathValue("ref")
	var after state.Device
	err := d.store.Update(func(s *state.State) error {
		dv, err := findDevice(s, ref)
		if err != nil {
			return err
		}
		if !dv.ConfirmNeeded {
			return conflict(dv.Name + " needs no confirmation: a client joins its server as soon as it uses its code")
		}
		dv.ConfirmNeeded = false
		dv.JoinNoticeDismissedAt = d.now().UTC()
		after = *dv
		return nil
	})
	if err != nil {
		return nil, err
	}
	st := d.store.Get()
	label := after.Name
	if b, ok := st.BackupSet(after.SetID); ok {
		label = b.Label
	}
	d.event(evDevices, after.ID, after.Name, "%s was confirmed. It continues the set %s.", after.Name, label)
	d.wakeAlertCheck()
	return d.deviceView(st, after), nil
}

// expireUnconfirmed revokes a device that was not confirmed within
// state.ConfirmDays (contracts §29.12). The set is untouched.
func (d *Daemon) expireUnconfirmed() {
	st := d.store.Get()
	now := d.now()
	for _, dv := range st.Devices {
		if !dv.ConfirmNeeded || now.Before(dv.ConfirmBy()) {
			continue
		}
		label := dv.Name
		if b, ok := st.BackupSet(dv.SetID); ok {
			label = b.Label
		}
		why := fmt.Sprintf("%s was not confirmed within %d days and was removed. The set %s is unchanged; to continue it, make a new code: bwf client add %q --set %q",
			dv.Name, state.ConfirmDays, label, dv.Name, label)
		if _, err := d.revokeDevice(dv, why); err != nil {
			d.log.Warn("could not remove an unconfirmed client", "device", dv.Name, "err", err)
		}
	}
}

// handleUpdateDevice is PUT /v1/devices/{ref} (§24.8.5).
func (d *Daemon) handleUpdateDevice(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req localapi.DeviceUpdate
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	var name string
	if req.Name != nil {
		n, err := checkDeviceName(*req.Name)
		if err != nil {
			return nil, err
		}
		name = n
	}
	if req.BackupOldDays != nil && (*req.BackupOldDays < -1 || *req.BackupOldDays > state.MaxDeviceBackupOldDays) {
		return nil, badRequest("backup_old_days: -1 (off), 0 (the server setting) or 1 to 365")
	}
	ref := r.PathValue("ref")
	var after state.Device
	var renamed string
	err := d.store.Update(func(s *state.State) error {
		dv, err := findDevice(s, ref)
		if err != nil {
			return err
		}
		if req.Name != nil && name != dv.Name {
			if deviceNameTaken(s, name, dv.SetID, dv.ID) {
				return conflict("the name " + name + " is already used by a client, a connection or a backup set")
			}
			renamed = dv.Name
			dv.Name = name
			if b, ok := s.BackupSet(dv.SetID); ok {
				b.Label = name
			}
		}
		if req.BackupOldDays != nil {
			dv.BackupOldDays = *req.BackupOldDays
		}
		if req.QuotaBytes != nil {
			dv.QuotaBytes = *req.QuotaBytes
		}
		if req.DismissJoinNotice && dv.ConfirmNeeded {
			return conflict(dv.Name + " waits for your confirmation: confirm it (bwf client confirm) or remove it (bwf client revoke)")
		}
		if req.DismissJoinNotice && dv.JoinNoticeDismissedAt.IsZero() {
			dv.JoinNoticeDismissedAt = d.now().UTC()
		}
		after = *dv
		return nil
	})
	if err != nil {
		return nil, err
	}
	if repo := d.storage.Device(after.ID); repo != nil {
		repo.SetPolicy(storage.DevicePolicy{QuotaBytes: after.QuotaBytes})
	}
	if req.QuotaBytes != nil {
		// A new limit: the device stops saying "full" (contracts §25.2).
		d.clearStoreFull(after.ID)
	}
	if renamed != "" {
		d.event(evDevices, after.ID, after.Name, "The client %s was renamed to %s.", renamed, after.Name)
	} else if req.DismissJoinNotice && req.Name == nil && req.BackupOldDays == nil && req.QuotaBytes == nil {
		d.event(evDevices, after.ID, after.Name, "The notice that %s joined this server was dismissed.", after.Name)
	} else {
		d.event(evDevices, after.ID, after.Name, "The settings of the client %s were changed.", after.Name)
	}
	d.wakeAlertCheck()
	st := d.store.Get()
	dv, _ := st.DeviceByID(after.ID)
	if dv == nil {
		return nil, notFound("the client was removed meanwhile")
	}
	return d.deviceView(st, *dv), nil
}

// ---- Views

// handleDevices is GET /v1/devices.
func (d *Daemon) handleDevices(_ http.ResponseWriter, r *http.Request) (any, error) {
	d.expireEnrolments(r.Context())
	return d.deviceList(d.store.Get()), nil
}

func (d *Daemon) deviceList(st *state.State) localapi.DeviceList {
	out := localapi.DeviceList{Devices: []localapi.Device{}, PendingEnrolments: []localapi.Enrolment{}}
	for _, dv := range st.Devices {
		out.Devices = append(out.Devices, d.deviceView(st, dv))
	}
	for _, pe := range st.PendingEnrolments {
		e := enrolmentView(st, pe)
		d.enrolmentWords(&e, pe)
		out.PendingEnrolments = append(out.PendingEnrolments, e)
	}
	return out
}

// handleGetDevice is GET /v1/devices/{ref}.
func (d *Daemon) handleGetDevice(_ http.ResponseWriter, r *http.Request) (any, error) {
	st := d.store.Get()
	dv, err := findDevice(st, r.PathValue("ref"))
	if err != nil {
		return nil, err
	}
	return d.deviceView(st, *dv), nil
}

// deviceView is a device's local API view.
func (d *Daemon) deviceView(st *state.State, dv state.Device) localapi.Device {
	v := localapi.Device{
		ID: dv.ID, Name: dv.Name, PublicKey: dv.PublicKey.String(),
		TunnelAddress: tunnel.DeriveAddress(dv.PublicKey).String(), SetID: dv.SetID,
		OS: dv.OS, Arch: dv.Arch, Software: dv.Software, EnrolledAt: dv.EnrolledAt,
		Connection: localapi.DeviceNeverConnected, LastSeenAt: dv.LastSeenAt,
		QuotaBytes: dv.QuotaBytes, BackupOldDays: dv.BackupOldDays,
		BackupOldDaysInForce: st.DeviceBackupOldDaysInForce(&dv),
		Runs:                 []localapi.DeviceRun{}, Warnings: []localapi.Warning{},
		Destinations: []string{},
	}
	if w, err := pairing.VerificationPhrase(d.ownPub, dv.PublicKey); err == nil {
		v.Words = w
	}
	if dv.ConfirmNeeded {
		v.ConfirmNeeded, v.ConfirmBy = true, dv.ConfirmBy()
		label := dv.Name
		if b, ok := st.BackupSet(dv.SetID); ok {
			label = b.Label
		}
		v.ContinuesSet = label
		v.JoinNotice = localapi.ConfirmNoticeText(dv.Name, dv.OS, dv.Arch, fmtDate(dv.EnrolledAt), label, v.Words, fmtDate(dv.ConfirmBy()))
	} else if dv.JoinNotice(d.now()) {
		v.JoinNotice = localapi.JoinNoticeText(dv.Name, dv.OS, dv.Arch, fmtDate(dv.EnrolledAt))
	}
	// Where the set's backups are copied (contracts §25.3).
	if b, ok := st.BackupSet(dv.SetID); ok {
		v.AllFriends = b.AllFriends
		for _, dst := range b.Destinations {
			if p, ok := st.Pairing(dst.PairingID); ok {
				v.Destinations = append(v.Destinations, partnerName(*p))
			}
		}
	}
	v.HomeOnly = !v.AllFriends && len(v.Destinations) == 0
	if l := d.devLinkFor(dv.ID); l != nil {
		up, ep, seen := l.status()
		if up {
			v.Connection = localapi.DeviceConnected
		} else if !dv.FirstConnectedAt.IsZero() || !seen.IsZero() {
			v.Connection = localapi.DeviceOffline
		}
		if ep.IsValid() {
			v.Endpoint = ep.String()
		}
		if seen.After(v.LastSeenAt) {
			v.LastSeenAt = seen
		}
	} else if !dv.FirstConnectedAt.IsZero() {
		v.Connection = localapi.DeviceOffline
	}
	if sw := d.deviceSoftware(dv.ID); sw != "" {
		v.Software = sw
	}
	if b, ok := st.BackupSet(dv.SetID); ok {
		v.LastBackupAt = b.Run.LastSuccessAt
		v.LastSnapshotArrivedAt = b.Run.LastSnapshotArrivedAt
		v.LastError = b.Run.LastError
	}
	if repo := d.storage.Device(dv.ID); repo != nil {
		v.SizeBytes, _ = repo.Usage()
	}
	d.devs.mu.Lock()
	for _, s := range d.devs.sessions {
		if s.deviceID == dv.ID && s.kind == control.DeviceSessionBackup {
			v.Running = true
		}
	}
	full := d.devs.fullAt[dv.ID]
	d.devs.mu.Unlock()
	for _, r := range dv.Runs {
		v.Runs = append(v.Runs, localapi.DeviceRun{StartedAt: r.StartedAt, EndedAt: r.EndedAt, Kind: r.Kind,
			Result: r.Result, Snapshot: r.Snapshot, FilesNew: r.FilesNew, FilesChanged: r.FilesChanged,
			BytesAdded: r.BytesAdded, Error: r.Error, Warning: r.Warning})
	}
	if v.Connection == localapi.DeviceNeverConnected && d.now().Sub(dv.EnrolledAt) > time.Hour {
		v.Warnings = append(v.Warnings, localapi.Warning{Code: localapi.WarnDeviceNeverConnected, Repository: dv.SetID,
			Message: dv.Name + " has not connected since it joined; check that bwf runs on " + dv.Name + "."})
	}
	if !full.IsZero() && time.Since(full) < 24*time.Hour {
		v.Warnings = append(v.Warnings, localapi.Warning{Code: localapi.WarnDeviceStoreFull, Repository: dv.SetID,
			Message: "The space for " + dv.Name + " on this server is full: its last backup could not be stored."})
	}
	return v
}

func (d *Daemon) deviceSoftware(id string) string {
	d.devs.mu.Lock()
	defer d.devs.mu.Unlock()
	return d.devs.software[id]
}

// ---- The control API for devices (contracts §24.6)

// identifyDevice maps a tunnel address to an enrolled device's id.
func (d *Daemon) identifyDevice(remote netip.Addr) (string, bool) {
	d.devs.mu.Lock()
	defer d.devs.mu.Unlock()
	for id, l := range d.devs.links {
		if l.addr == remote {
			d.devs.lastControl[id] = time.Now()
			return id, true
		}
	}
	return "", false
}

func (d *Daemon) onDeviceHello(id string, req control.HelloRequest, _ int) {
	d.devs.mu.Lock()
	changed := d.devs.software[id] != req.Software
	d.devs.software[id] = req.Software
	d.devs.mu.Unlock()
	if l := d.devLinkFor(id); l != nil {
		l.sawControl()
	}
	if changed {
		sw := req.Software
		d.spawn(func() {
			_ = d.store.Update(func(s *state.State) error {
				dv, ok := s.DeviceByID(id)
				if !ok || dv.Software == sw {
					return errNoChange
				}
				dv.Software = sw
				return nil
			})
		})
	}
}

func (d *Daemon) controlDeviceConfig(id string) (control.DeviceConfig, error) {
	st := d.store.Get()
	dv, ok := st.DeviceByID(id)
	if !ok {
		return control.DeviceConfig{}, control.ErrSessionNotFound
	}
	c := control.DeviceConfig{DeviceID: dv.ID, Name: dv.Name, BoxName: st.DisplayName, SetID: dv.SetID,
		BackupOldDays: st.DeviceBackupOldDaysInForce(dv), AwaitingConfirm: dv.ConfirmNeeded}
	if b, ok := st.BackupSet(dv.SetID); ok {
		c.Paused = b.Paused
	}
	if l := d.devLinkFor(id); l != nil {
		l.sawControl()
	}
	return c, nil
}

func (d *Daemon) controlDeviceStatus(id string) (control.DeviceStatus, error) {
	st := d.store.Get()
	dv, ok := st.DeviceByID(id)
	if !ok {
		return control.DeviceStatus{}, control.ErrSessionNotFound
	}
	if dv.ConfirmNeeded {
		// Nothing about the set's history before the owner confirms
		// (contracts §29.12).
		return control.DeviceStatus{SetID: dv.SetID, Copies: []control.DeviceCopy{}, Warnings: []string{}, QuotaBytes: dv.QuotaBytes}, nil
	}
	b, ok := st.BackupSet(dv.SetID)
	if !ok {
		return control.DeviceStatus{}, errors.New("the client's set is gone")
	}
	v := d.setView(st, *b)
	out := control.DeviceStatus{SetID: b.ID, Snapshots: b.Run.Snapshots, SizeBytes: b.Run.SizeBytes,
		LastSnapshotArrivedAt: b.Run.LastSnapshotArrivedAt, LastPruneAt: b.Run.LastPruneAt,
		Copies: []control.DeviceCopy{}, Warnings: []string{}, QuotaBytes: dv.QuotaBytes}
	if repo := d.storage.Device(dv.ID); repo != nil {
		out.UsedBytes, _ = repo.Usage()
	}
	// Why an upload was refused lately, so the device can say it clearly
	// (contracts §25.2).
	d.devs.mu.Lock()
	full, byCap := d.devs.fullAt[id], d.devs.fullByCap[id]
	d.devs.mu.Unlock()
	if !full.IsZero() && time.Since(full) < 24*time.Hour {
		out.StoreFull = control.StoreFullQuota
		if byCap {
			out.StoreFull = control.StoreFullCap
		}
	}
	for _, dst := range v.Destinations {
		out.Copies = append(out.Copies, control.DeviceCopy{Friend: dst.Partner, State: dst.Mirror.State,
			NewestSnapshotMirroredAt: dst.Mirror.NewestSnapshotMirroredAt, LastCompleteAt: dst.Mirror.LastCompleteAt})
	}
	for _, w := range v.Warnings {
		if !slices.Contains(out.Warnings, w.Code) {
			out.Warnings = append(out.Warnings, w.Code)
		}
	}
	return out, nil
}

// clearStoreFull forgets that the box refused an upload of device id for
// lack of space ("" clears every device's), after a successful backup or
// a change of the limit, so that the device's box_full warning and the
// box's device_store_full end at once instead of after 24 hours.
func (d *Daemon) clearStoreFull(id string) {
	d.devs.mu.Lock()
	defer d.devs.mu.Unlock()
	if id == "" {
		clear(d.devs.fullAt)
		clear(d.devs.fullByCap)
		return
	}
	delete(d.devs.fullAt, id)
	delete(d.devs.fullByCap, id)
}

// ---- Sessions (contracts §24.7.4)

// deviceAccess is the storage gate: the highest kind of the device's live
// sessions. It reads only the in-memory session table.
func (d *Daemon) deviceAccess(id string) storage.DeviceAccess {
	now := time.Now()
	acc := storage.DeviceNone
	d.devs.mu.Lock()
	defer d.devs.mu.Unlock()
	for _, s := range d.devs.sessions {
		if s.deviceID != id || !now.Before(s.expires) {
			continue
		}
		if s.kind == control.DeviceSessionBackup {
			return storage.DeviceBackup
		}
		acc = storage.DeviceRead
	}
	return acc
}

func newSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// controlDeviceSession starts a session.
func (d *Daemon) controlDeviceSession(id string, req control.DeviceSessionRequest) (control.DeviceSession, error) {
	ctx := d.runCtx
	st := d.store.Get()
	dv, ok := st.DeviceByID(id)
	if !ok {
		return control.DeviceSession{}, control.ErrSessionNotFound
	}
	if dv.ConfirmNeeded {
		// No session, so not the set's password, before the owner
		// confirms (contracts §29.12).
		return control.DeviceSession{}, control.ErrDeviceAwaitingConfirm
	}
	b, ok := st.BackupSet(dv.SetID)
	if !ok {
		return control.DeviceSession{}, control.ErrDeviceUnavailable
	}
	if b.Paused {
		return control.DeviceSession{}, control.ErrDevicePaused
	}
	if b.FetchNeeded {
		return control.DeviceSession{}, &control.BusyError{RetryAfter: 5 * time.Minute, Reason: "the server is bringing this computer's backups home"}
	}
	limit := maxReadSessions
	if req.Kind == control.DeviceSessionBackup {
		limit = maxBackupSessions
	}
	d.devs.mu.Lock()
	n := 0
	for _, s := range d.devs.sessions {
		if s.deviceID == id && s.kind == req.Kind {
			n++
		}
	}
	d.devs.mu.Unlock()
	if n >= limit {
		reason := "a backup is already running"
		if req.Kind == control.DeviceSessionRead {
			reason = "two listings or restores are already running"
		}
		return control.DeviceSession{}, &control.BusyError{RetryAfter: time.Minute, Reason: reason}
	}
	repo, err := d.setRepo(st, b.ID)
	if err != nil {
		return control.DeviceSession{}, control.ErrDeviceUnavailable
	}
	l := d.live(b.ID)
	if _, err := os.Stat(filepath.Join(repo.URL, "config")); err != nil {
		r, rerr := d.resticFor(ctx)
		if rerr != nil {
			return control.DeviceSession{}, control.ErrDeviceUnavailable
		}
		if !l.op.TryLock() {
			return control.DeviceSession{}, &control.BusyError{RetryAfter: time.Minute, Reason: "the server is preparing this computer's repository"}
		}
		ierr := d.initDeviceRepoLocked(ctx, r, b.ID)
		l.op.Unlock()
		if ierr != nil {
			d.log.Warn("could not initialise a client's repository", "set_id", b.ID, "err", ierr)
			return control.DeviceSession{}, control.ErrDeviceUnavailable
		}
	}
	// The shared operation: retention and checks hold it exclusively.
	if !l.rw.TryRLock() {
		return control.DeviceSession{}, &control.BusyError{RetryAfter: 2 * time.Minute, Reason: "the server is tidying this computer's backups (retention)"}
	}
	sid, err := newSessionID()
	if err != nil {
		l.rw.RUnlock()
		return control.DeviceSession{}, err
	}
	var once sync.Once
	now := d.now().UTC()
	s := &devSession{id: sid, deviceID: id, setID: b.ID, kind: req.Kind, started: now,
		expires: time.Now().Add(d.timing.SessionLease),
		release: func() { once.Do(l.rw.RUnlock) }}
	d.devs.mu.Lock()
	d.devs.sessions[sid] = s
	d.devs.mu.Unlock()
	if req.Kind == control.DeviceSessionBackup {
		d.setLiveState(l, localapi.RunRunning, "device_backup")
		// A new backup starts with a clean "full" mark: the device stops
		// restic when this backup's own uploads are refused (§25.2).
		d.clearStoreFull(id)
	}
	d.log.Info("client session started", "device", dv.Name, "kind", req.Kind)
	return control.DeviceSession{ID: sid, Kind: req.Kind, Password: control.SecretString(repo.Password.Reveal()),
		Label: b.Label, SetID: b.ID, ExpiresAt: now.Add(d.timing.SessionLease),
		RenewS: int64(d.timing.SessionRenew / time.Second)}, nil
}

// initDeviceRepoLocked runs restic init on a device set (box-side, the
// derived password on stdin; the caller holds the set's op lock) and
// remeasures the device's ledger.
func (d *Daemon) initDeviceRepoLocked(ctx context.Context, r *restic.Restic, setID string) error {
	repo, err := d.setRepo(d.store.Get(), setID)
	if err != nil {
		return err
	}
	if err := d.ensureRepo(ctx, r, repo); err != nil {
		return err
	}
	d.rescanDeviceOfSet(setID)
	return nil
}

// rescanDeviceOfSet remeasures the device repository of a set after a
// box-side write (§24.7.5).
func (d *Daemon) rescanDeviceOfSet(setID string) {
	if dv, ok := d.store.Get().DeviceForSet(setID); ok {
		if repo := d.storage.Device(dv.ID); repo != nil {
			_ = repo.Rescan()
		}
	}
}

// sessionFor returns a device's live session.
func (d *Daemon) sessionFor(deviceID, sid string) *devSession {
	d.devs.mu.Lock()
	defer d.devs.mu.Unlock()
	s := d.devs.sessions[sid]
	if s == nil || s.deviceID != deviceID || !time.Now().Before(s.expires) {
		return nil
	}
	return s
}

func (d *Daemon) controlDeviceRenew(id, sid string) (control.DeviceRenewal, error) {
	d.devs.mu.Lock()
	s := d.devs.sessions[sid]
	ok := s != nil && s.deviceID == id && time.Now().Before(s.expires)
	if ok {
		s.expires = time.Now().Add(d.timing.SessionLease)
	}
	d.devs.mu.Unlock()
	if !ok {
		return control.DeviceRenewal{}, control.ErrSessionNotFound
	}
	return control.DeviceRenewal{ExpiresAt: d.now().UTC().Add(d.timing.SessionLease)}, nil
}

func (d *Daemon) controlDeviceEnd(id, sid string, end control.DeviceSessionEnd) error {
	d.devs.mu.Lock()
	s := d.devs.sessions[sid]
	if s == nil || s.deviceID != id {
		d.devs.mu.Unlock()
		return control.ErrSessionNotFound
	}
	delete(d.devs.sessions, sid)
	d.devs.mu.Unlock()
	d.finishSession(s, end)
	return nil
}

// endDeviceSessions ends every session of a device (revoke, stop).
func (d *Daemon) endDeviceSessions(deviceID, result, msg string) {
	var ended []*devSession
	d.devs.mu.Lock()
	for id, s := range d.devs.sessions {
		if deviceID == "" || s.deviceID == deviceID {
			ended = append(ended, s)
			delete(d.devs.sessions, id)
		}
	}
	d.devs.mu.Unlock()
	for _, s := range ended {
		d.finishSession(s, control.DeviceSessionEnd{Result: result, Error: msg})
	}
}

// expireSessions ends sessions past their lease as failed.
func (d *Daemon) expireSessions() {
	now := time.Now()
	var ended []*devSession
	d.devs.mu.Lock()
	for id, s := range d.devs.sessions {
		if !now.Before(s.expires) {
			ended = append(ended, s)
			delete(d.devs.sessions, id)
		}
	}
	d.devs.mu.Unlock()
	for _, s := range ended {
		d.finishSession(s, control.DeviceSessionEnd{Result: state.RunResultFailed,
			Error: "the client stopped renewing its session; it may have gone to sleep or lost its connection"})
	}
}

// finishSession releases a session's shared operation, closes the
// device's connections when it has no session left, and records the run
// (§24.8.3). The session is already out of the table.
func (d *Daemon) finishSession(s *devSession, end control.DeviceSessionEnd) {
	s.release()
	left := false
	backupLeft := false
	d.devs.mu.Lock()
	for _, o := range d.devs.sessions {
		if o.deviceID == s.deviceID {
			left = true
			if o.kind == control.DeviceSessionBackup {
				backupLeft = true
			}
		}
	}
	d.devs.mu.Unlock()
	if !left {
		if repo := d.storage.Device(s.deviceID); repo != nil {
			repo.CloseConns()
		}
	}
	l := d.live(s.setID)
	if s.kind == control.DeviceSessionBackup && !backupLeft {
		d.setLiveState(l, localapi.RunIdle, "")
	}
	d.recordSession(s, end)
}

// recordSession writes what the box records from a session.
func (d *Daemon) recordSession(s *devSession, end control.DeviceSessionEnd) {
	repoDir := d.setLocalRepo(s.setID)
	if repo := d.storage.Device(s.deviceID); repo != nil {
		_ = repo.Rescan()
	}
	snaps, _ := repoStats(repoDir)
	var size uint64
	if repo := d.storage.Device(s.deviceID); repo != nil {
		size, _ = repo.Usage()
	}
	now := d.now().UTC()
	success := false
	gotSnapshot := false
	var name string
	var failedBefore, grew bool
	if end.Snapshot != "" {
		if _, err := os.Stat(filepath.Join(repoDir, "snapshots", end.Snapshot)); err == nil {
			gotSnapshot = true
		}
	}
	_ = d.store.Update(func(st *state.State) error {
		dv, ok := st.DeviceByID(s.deviceID)
		if ok {
			name = dv.Name
			if now.Sub(dv.LastSeenAt) > time.Minute {
				dv.LastSeenAt = now
			}
			dv.AddDeviceRun(state.DeviceRun{StartedAt: s.started, EndedAt: now, Kind: s.kind, Result: end.Result,
				Snapshot: end.Snapshot, FilesNew: end.FilesNew, FilesChanged: end.FilesChanged, BytesAdded: end.BytesAdded,
				Error: end.Error, Warning: end.Warning})
		}
		b, ok := st.BackupSet(s.setID)
		if !ok || s.kind != control.DeviceSessionBackup {
			return nil
		}
		failedBefore = b.Run.LastError != ""
		// The box goes by its own disk, not by the device's report: a
		// session that left new snapshot files gets the arrival pass and
		// the mirror round even when the device claims nothing (§24.10).
		grew = snaps > b.Run.Snapshots
		b.Run.LastRunAt = s.started
		b.Run.Snapshots, b.Run.SizeBytes = snaps, size
		switch {
		case (end.Result == state.RunResultOK || end.Result == state.RunResultWarning) && gotSnapshot:
			b.Run.LastSuccessAt, b.Run.LastError, b.Run.Warning = now, "", truncRunError(end.Warning)
			success = true
		case end.Snapshot != "" && !gotSnapshot && end.Result != state.RunResultFailed && end.Result != state.RunResultCancelled:
			b.Run.LastError = "the client reported snapshot " + shortID(end.Snapshot) + ", which the server does not have"
		case end.Result == state.RunResultCancelled:
		default:
			msg := end.Error
			if msg == "" {
				msg = "the client's backup failed"
			}
			b.Run.LastError = truncRunError(msg)
		}
		return nil
	})
	if s.kind != control.DeviceSessionBackup {
		return
	}
	if success {
		// The box took a whole backup: no longer "full" (contracts §25.2).
		d.clearStoreFull(s.deviceID)
	}
	switch {
	case success && failedBefore:
		d.event(evDevices, s.deviceID, name, "%s backed up again.", name)
	case !success && end.Result != state.RunResultCancelled:
		d.event(evDevices, s.deviceID, name, "A backup of %s failed: %s", name, end.Error)
	}
	if success {
		// The arrival times before the device gets its answer, so that the
		// box's views agree with the device's "backed up" at once (one
		// unlocked restic listing, bounded well inside the device's 10 s
		// call). Only for a reported success: a revoke, an expiry or a
		// stop must not wait on restic. afterDeviceBackup repeats it, so
		// a timeout here loses nothing.
		if b, ok := d.store.Get().BackupSet(s.setID); ok {
			ctx, cancel := context.WithTimeout(d.runCtx, 5*time.Second)
			if r, err := d.resticFor(ctx); err == nil {
				d.updateArrivals(ctx, r, *b)
			}
			cancel()
		}
	}
	if success || grew {
		d.spawn(func() { d.afterDeviceBackup(d.runCtx, s.setID) })
	}
	d.wakeAlertCheck()
}

// sessionSweepLoop expires sessions and enrolments.
func (d *Daemon) sessionSweepLoop(ctx context.Context) {
	tick := min(d.timing.SessionLease/10, 5*time.Second)
	for {
		if !sleep(ctx, tick) {
			d.endDeviceSessions("", state.RunResultCancelled, "the server stopped")
			return
		}
		d.expireSessions()
		d.expireEnrolments(ctx)
		d.expireUnconfirmed()
	}
}

// deviceRoutes registers the box's device routes of the local API.
func (d *Daemon) deviceBoxRoutes(handle func(string, func(http.ResponseWriter, *http.Request) (any, error))) {
	handle("GET /v1/devices", d.handleDevices)
	handle("POST /v1/devices", d.handleAddDevice)
	handle("GET /v1/devices/enrolments/{id}", d.handleGetEnrolment)
	handle("POST /v1/devices/enrolments/{id}/confirm", d.handleConfirmEnrolment)
	handle("DELETE /v1/devices/enrolments/{id}", d.handleCancelEnrolment)
	handle("GET /v1/devices/{ref}", d.handleGetDevice)
	handle("PUT /v1/devices/{ref}", d.handleUpdateDevice)
	handle("POST /v1/devices/{ref}/revoke", d.handleRevokeDevice)
	handle("POST /v1/devices/{ref}/confirm", d.handleConfirmDevice)
}

// deviceKeyUse reports whether pub is an enrolled device's key or the key
// of a device that answered a code ("" if neither): such a key is never
// paired as a friend (contracts §24.5.1).
func deviceKeyUse(s *state.State, pub tunnel.PublicKey) string {
	for _, dv := range s.Devices {
		if dv.PublicKey == pub {
			return "that key belongs to this server's client " + dv.Name + "; a client cannot be a friend"
		}
	}
	for _, pe := range s.PendingEnrolments {
		if pe.Candidate != nil && pe.Candidate.PublicKey == pub {
			return "that key belongs to a client being connected on this server; a client cannot be a friend"
		}
	}
	return ""
}
