package daemon

import (
	"crypto/rand"
	"crypto/subtle"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/backupwithfriends/bwf/internal/household"
	"github.com/backupwithfriends/bwf/internal/localapi"
	"github.com/backupwithfriends/bwf/internal/state"
)

// The household key and the recovery sheet in the local API (contracts
// §19.2.4, §19.4).
//
// The key is made once, by the first backup set or by an explicit
// "bwf recovery init", and kept in state.json. It leaves the box only on
// the recovery sheet: POST /v1/recovery/sheet is the only local API answer
// that contains it (as words), and it is a POST so that no status poll,
// prefetch or cache can fetch it by accident. Nothing here logs the key,
// the words or anything derived from them.

// Recovery challenge limits (contracts §19.14): a challenge asks for 4
// key words, is valid for 30 minutes, and is void after 5 failed attempts.
const (
	challengeWords    = 4
	challengeLifetime = 30 * time.Minute
	challengeAttempts = 5
)

// recoveryWarning is shown while any backup set exists and the sheet is
// not confirmed (contracts §19.2.4).
const recoveryWarning = "Your recovery sheet is not confirmed. Without it, nobody can read your backups if this server is lost. Run: bwf recovery show, then bwf recovery confirm."

// recoveryChallenge is the one confirmation challenge in progress. It
// lives in memory only: a restart forgets it.
type recoveryChallenge struct {
	mu        sync.Mutex
	id        string
	positions []int
	expires   time.Time
	failures  int
}

// recoveryStatus returns the local API view of the household key's state.
func recoveryStatus(st *state.State) localapi.RecoveryStatus {
	r := st.Recovery
	rs := localapi.RecoveryStatus{
		Initialized:  !r.HouseholdKey.IsZero(),
		CreatedAt:    r.CreatedAt,
		SheetShownAt: r.SheetShownAt,
		Confirmed:    !r.SheetConfirmedAt.IsZero(),
		ConfirmedAt:  r.SheetConfirmedAt,
	}
	if len(st.Sets) > 0 && !rs.Confirmed {
		rs.Warning = recoveryWarning
	}
	return rs
}

// householdKey returns the box's household key.
func householdKey(st *state.State) (household.Key, error) {
	if st.Recovery.HouseholdKey.IsZero() {
		return household.Key{}, conflict("this server has no household key yet; create one with: bwf recovery init")
	}
	return household.ParseKey(st.Recovery.HouseholdKey)
}

func (d *Daemon) handleRecovery(_ http.ResponseWriter, _ *http.Request) (any, error) {
	return recoveryStatus(d.store.Get()), nil
}

// handleRecoveryInit is POST /v1/recovery/init: it creates the household
// key; 409 if there is one.
func (d *Daemon) handleRecoveryInit(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req struct{}
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	key, err := household.NewKey()
	if err != nil {
		return nil, err
	}
	holdsRepo, repoErr := d.setsDirHoldsRepo()
	now := d.now().UTC()
	err = d.store.Update(func(s *state.State) error {
		if !s.Recovery.HouseholdKey.IsZero() {
			return conflict("this server already has a household key; it is never replaced (that would orphan every backup set)")
		}
		if err := newKeyAllowed(holdsRepo, repoErr); err != nil {
			return err
		}
		s.Recovery = state.Recovery{HouseholdKey: key.Secret(), CreatedAt: now}
		return nil
	})
	if err != nil {
		return nil, err
	}
	d.log.Info("household key created")
	d.event(evRecovery, "", "", "A household key was created. Save the recovery sheet: bwf recovery show, then bwf recovery confirm.")
	d.kickLifecycles() // register the recovery identity (§22.4.2)
	return recoveryStatus(d.store.Get()), nil
}

// handleRecoverySheet is POST /v1/recovery/sheet: the recovery sheet, the
// only answer that contains the key. Every call records an event and
// sheet_shown_at.
func (d *Daemon) handleRecoverySheet(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req struct{}
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	now := d.now().UTC()
	err := d.store.Update(func(s *state.State) error {
		if s.Recovery.HouseholdKey.IsZero() {
			return conflict("this server has no household key yet; create one with: bwf recovery init")
		}
		s.Recovery.SheetShownAt = now
		return nil
	})
	if err != nil {
		return nil, err
	}
	st := d.store.Get()
	key, err := householdKey(st)
	if err != nil {
		return nil, err
	}
	rv := st.Settings.Rendezvous
	if addr, _, err := d.rendezvous(); err == nil {
		rv = addr.String()
	}
	sheet := d.buildSheet(st, key, rv)
	d.log.Info("the recovery sheet was shown")
	d.event(evRecovery, "", "", "The recovery sheet was shown.")
	return sheet, nil
}

// buildSheet returns the recovery sheet of key (contracts §19.2.4).
func (d *Daemon) buildSheet(st *state.State, key household.Key, rv string) localapi.RecoverySheet {
	rows, final := household.Sheet(key)
	sh := localapi.RecoverySheet{
		Format:     household.SheetFormat,
		Final:      final[:],
		Box:        st.DisplayName,
		Rendezvous: rv,
		Partners:   []string{},
		CreatedAt:  st.Recovery.CreatedAt,
	}
	for _, row := range rows {
		sh.Rows = append(sh.Rows, slices.Clone(row[:]))
	}
	for _, p := range st.Pairings {
		sh.Partners = append(sh.Partners, p.Name())
	}
	var b strings.Builder
	fmt.Fprintf(&b, "bwf household recovery sheet (format %d)\n\n", household.SheetFormat)
	fmt.Fprintf(&b, "Server:        %s\n", sh.Box)
	fmt.Fprintf(&b, "Printed:       %s\n", d.now().Format("2006-01-02"))
	if !sh.CreatedAt.IsZero() {
		fmt.Fprintf(&b, "Key made:      %s\n", sh.CreatedAt.Local().Format("2006-01-02"))
	}
	fmt.Fprintf(&b, "Meeting point: %s\n", sh.Rendezvous)
	partners := "(none yet)"
	if len(sh.Partners) > 0 {
		partners = strings.Join(sh.Partners, ", ")
	}
	fmt.Fprintf(&b, "Friends:       %s\n\n", partners)
	for i, row := range sh.Rows {
		fmt.Fprintf(&b, "%d  %s | %s\n", i+1, strings.Join(row[:household.WordsPerRow], " "), row[household.WordsPerRow])
	}
	fmt.Fprintf(&b, "Check:  %s %s\n\n", sh.Final[0], sh.Final[1])
	b.WriteString("Each row is four words of your household key and a check word.\n")
	b.WriteString("Keep this sheet outside your home, and NOT with a friend who stores\n")
	b.WriteString("your data: whoever holds it and a copy of your data can read all\n")
	b.WriteString("your backups. To recover on a new server: bwf recovery import, then ask\n")
	b.WriteString("each friend to replace your server (bwf accept their invite).\n")
	sh.Text = b.String()
	return sh
}

// handleRecoveryChallenge is POST /v1/recovery/challenge: four random
// key-word positions to type from the sheet. A new challenge replaces the
// one in progress.
func (d *Daemon) handleRecoveryChallenge(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req struct{}
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	if _, err := householdKey(d.store.Get()); err != nil {
		return nil, err
	}
	id, err := state.NewID()
	if err != nil {
		return nil, err
	}
	var positions []int
	for len(positions) < challengeWords {
		n, err := rand.Int(rand.Reader, big.NewInt(household.KeySize))
		if err != nil {
			return nil, err
		}
		if p := int(n.Int64()) + 1; !slices.Contains(positions, p) {
			positions = append(positions, p)
		}
	}
	slices.Sort(positions)
	expires := d.now().Add(challengeLifetime).UTC()
	c := &d.recovery
	c.mu.Lock()
	c.id, c.positions, c.expires, c.failures = id, positions, expires, 0
	c.mu.Unlock()
	return localapi.RecoveryChallenge{ID: id, Positions: slices.Clone(positions), ExpiresAt: expires}, nil
}

// handleRecoveryConfirm is POST /v1/recovery/confirm: the four typed words
// of the current challenge. All right: the sheet is confirmed and the
// challenge used up. Otherwise the answer lists the wrong positions (never
// the words) and the challenge stays valid, until its fifth failure.
func (d *Daemon) handleRecoveryConfirm(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req localapi.RecoveryConfirmRequest
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	if len(req.Words) != challengeWords {
		return nil, badRequest(fmt.Sprintf("words: give exactly %d words, in the order of the challenge's positions", challengeWords))
	}
	st := d.store.Get()
	key, err := householdKey(st)
	if err != nil {
		return nil, err
	}
	now := d.now()
	c := &d.recovery
	c.mu.Lock()
	valid := c.id != "" && subtle.ConstantTimeCompare([]byte(c.id), []byte(req.ChallengeID)) == 1 && now.Before(c.expires)
	if !valid {
		c.mu.Unlock()
		return nil, conflict("there is no valid confirmation challenge (it expired, was used, was replaced, or failed too often); ask for a new one: bwf recovery confirm")
	}
	wrong := household.CheckKeyWords(key, c.positions, req.Words)
	if len(wrong) > 0 {
		c.failures++
		if c.failures >= challengeAttempts {
			c.id = "" // void
		}
		c.mu.Unlock()
		d.event(evRecovery, "", "", "A recovery sheet confirmation failed (%d of %d words wrong).", len(wrong), challengeWords)
		return localapi.RecoveryConfirmResult{Confirmed: false, Wrong: wrong, Recovery: recoveryStatus(st)}, nil
	}
	c.id = "" // used up
	c.mu.Unlock()

	err = d.store.Update(func(s *state.State) error {
		s.Recovery.SheetConfirmedAt = now.UTC()
		return nil
	})
	if err != nil {
		return nil, err
	}
	d.log.Info("the recovery sheet was confirmed")
	d.event(evRecovery, "", "", "The recovery sheet was confirmed.")
	return localapi.RecoveryConfirmResult{Confirmed: true, Wrong: []int{}, Recovery: recoveryStatus(d.store.Get())}, nil
}
