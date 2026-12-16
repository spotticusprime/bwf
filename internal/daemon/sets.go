package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/backupwithfriends/bwf/internal/browse"
	"github.com/backupwithfriends/bwf/internal/household"
	"github.com/backupwithfriends/bwf/internal/localapi"
	"github.com/backupwithfriends/bwf/internal/state"
)

// Backup sets in the local API (contracts §19.4).
//
// A set is defined here and stored in state.json; slice 1 of M5b only
// defines sets (the runner, the mirror and restore come in slice 2). The
// set's label is local: it appears in local answers, logs and events,
// which are the user's own, and never on the wire to a friend
// (contracts §19.8): nothing in this file talks to a partner.

// SetsDir is the directory, inside the data directory, that holds the
// box's own set repositories: <data>/sets/<set_id>/repo (created by the
// runner, M5b slice 2).
const SetsDir = "sets"

// Defaults of a new set (contracts §19.4.1; provisional, §19.17).
const (
	defaultSetInterval = 24 * time.Hour
	defaultSetJitter   = 30 * time.Minute
	// A new set's daily slot is a random minute from 01:00 to 04:59 local
	// time, so that boxes do not all start at once.
	defaultSetFirstHour = 1
	defaultSetHours     = 4
)

// setLocalRepo returns where the box keeps set id's restic repository.
func (d *Daemon) setLocalRepo(id string) string {
	return filepath.Join(d.cfg.DataDir, SetsDir, id, "repo")
}

// setView builds the local API view of a set. Destinations is the
// effective list: with all_friends, every pairing.
func (d *Daemon) setView(st *state.State, b state.BackupSet) localapi.Set {
	v := localapi.Set{
		ID: b.ID, Label: b.Label,
		Sources:      slices.Clone(b.Sources),
		Excludes:     slices.Clone(b.Excludes),
		AllFriends:   b.AllFriends,
		Destinations: []localapi.SetDestination{},
		Schedule: localapi.SetSchedule{
			IntervalS: int64(b.Schedule.Interval / time.Second),
			At:        b.Schedule.At,
			JitterS:   int64(b.Schedule.Jitter / time.Second),
		},
		Retention: localapi.SetRetention{
			KeepDaily: b.Retention.KeepDaily, KeepWeekly: b.Retention.KeepWeekly,
			KeepMonthly: b.Retention.KeepMonthly, KeepYearly: b.Retention.KeepYearly,
		},
		CreatedAt: b.CreatedAt,
		Paused:    b.Paused,
		LocalRepo: d.setLocalRepo(b.ID),
		Run:       d.runView(b),
		// M7 (contracts §22.5.6, §22.8).
		AdoptedAt: b.AdoptedAt, FetchNeeded: b.FetchNeeded, FetchedAt: b.FetchedAt, FetchedFrom: b.FetchedFrom,
		MergePending: slices.Clone(b.MergePending), FetchJob: d.setJob(b.ID),
		// Devices (contracts §24.11.2).
		Source: b.Source, DeviceID: b.DeviceID, DeviceRevokedAt: b.DeviceRevokedAt,
		TimeMismatch: b.Run.TimeMismatch, LastSnapshotArrivedAt: b.Run.LastSnapshotArrivedAt,
	}
	if v.Source == "" {
		v.Source = state.SetSourceBox
	}
	if b.DeviceID != "" {
		if dv, ok := st.DeviceByID(b.DeviceID); ok {
			v.Device = dv.Name
		}
	}
	if v.MergePending == nil {
		v.MergePending = []string{}
	}
	if v.Sources == nil {
		v.Sources = []string{}
	}
	if v.Excludes == nil {
		v.Excludes = []string{}
	}
	for _, p := range st.Pairings {
		if !b.GoesTo(&p) {
			continue
		}
		v.Destinations = append(v.Destinations, localapi.SetDestination{
			PartnerID: p.ID, Partner: partnerName(p), AddedAt: destinationSince(&b, p),
			Mirror: d.mirrorView(b, p.ID),
		})
	}
	v.Warnings = d.setWarnings(st, b, v)
	return v
}

// setsOf returns the local API views of every set; never nil.
func (d *Daemon) setsOf(st *state.State) []localapi.Set {
	out := make([]localapi.Set, 0, len(st.Sets))
	for _, b := range st.Sets {
		out = append(out, d.setView(st, b))
	}
	return out
}

// partnerName is a pairing's name for the user: the alias if set, else
// the display name.
func partnerName(p state.Pairing) string {
	if p.Alias != "" {
		return p.Alias
	}
	return p.Name()
}

// findSet resolves a set reference: its id, a unique id prefix of at least
// 4 hex characters, or its label (case-insensitive, exact).
func findSet(st *state.State, ref string) (*state.BackupSet, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, badRequest("no backup set given")
	}
	if b, ok := st.BackupSet(ref); ok {
		return b, nil
	}
	isHexPrefix := len(ref) >= 4 && len(ref) < 32 && strings.Trim(ref, "0123456789abcdef") == ""
	var matches []*state.BackupSet
	for i := range st.Sets {
		b := &st.Sets[i]
		if (isHexPrefix && strings.HasPrefix(b.ID, ref)) || strings.EqualFold(b.Label, ref) {
			matches = append(matches, b)
		}
	}
	switch len(matches) {
	case 0:
		return nil, notFound("no backup set matches " + strconv.Quote(ref))
	case 1:
		return matches[0], nil
	}
	var list []string
	for _, b := range matches {
		list = append(list, fmt.Sprintf("%s (%s)", b.Label, b.ID))
	}
	sort.Strings(list)
	return nil, conflict(fmt.Sprintf("%q matches more than one backup set: %s; use the ID", ref, strings.Join(list, ", ")))
}

// decodeStrict reads a JSON request body into v, refusing unknown keys:
// in a set request a mistyped "destinations" silently ignored would leave
// the data at home only (contracts §19.4.1).
func decodeStrict(r *http.Request, v any) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	if err != nil {
		return badRequest("could not read the request body")
	}
	if len(b) > maxRequestBody {
		return badRequest("the request body is too large")
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		// encoding/json names an unknown field ("json: unknown field
		// \"x\"") and type errors by field, never by value.
		return badRequest("invalid request: " + strings.TrimPrefix(err.Error(), "json: "))
	}
	if dec.More() {
		return badRequest("invalid request: data after the JSON object")
	}
	return nil
}

// ---- Handlers

func (d *Daemon) handleListSets(_ http.ResponseWriter, _ *http.Request) (any, error) {
	st := d.store.Get()
	return localapi.SetList{Sets: d.setsOf(st), Recovery: recoveryStatus(st)}, nil
}

func (d *Daemon) handleGetSet(_ http.ResponseWriter, r *http.Request) (any, error) {
	st := d.store.Get()
	b, err := findSet(st, r.PathValue("ref"))
	if err != nil {
		return nil, err
	}
	return d.setView(st, *b), nil
}

func (d *Daemon) handleCreateSet(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req localapi.SetRequest
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	if req.Label == nil {
		return nil, badRequest("label: a backup set needs a label")
	}
	if req.Sources == nil {
		return nil, badRequest("sources: a backup set needs at least one source")
	}
	// Checks that read the disk, before the state update.
	sources, err := d.checkSources(*req.Sources)
	if err != nil {
		return nil, err
	}
	req.Sources = &sources
	key, err := household.NewKey() // used only if the box has none yet
	if err != nil {
		return nil, err
	}
	id, err := state.NewID()
	if err != nil {
		return nil, err
	}
	caps := d.friendCaps()
	holdsRepo, repoErr := d.setsDirHoldsRepo()
	now := d.now().UTC()
	m := rand.IntN(defaultSetHours * 60)
	b := state.BackupSet{
		ID:        id,
		Source:    state.SetSourceBox,
		Excludes:  []string{},
		Schedule:  state.Schedule{Interval: defaultSetInterval, At: fmt.Sprintf("%02d:%02d", defaultSetFirstHour+m/60, m%60), Jitter: defaultSetJitter},
		Retention: state.DefaultRetention(),
		CreatedAt: now,
	}
	var created localapi.Set
	keyMade := false
	err = d.store.Update(func(s *state.State) error {
		keyMade = false
		if boxSets, _ := s.CountSets(); boxSets >= state.MaxSets {
			return conflict(fmt.Sprintf("this server already has %d backup sets, the most it allows", state.MaxSets))
		}
		nb := b
		if err := applySetRequest(s, &nb, req, now); err != nil {
			return err
		}
		if err := checkPerFriendCap(s, nil, &nb, caps); err != nil {
			return err
		}
		if s.Recovery.HouseholdKey.IsZero() {
			if err := newKeyAllowed(holdsRepo, repoErr); err != nil {
				return err
			}
			s.Recovery = state.Recovery{HouseholdKey: key.Secret(), CreatedAt: now}
			keyMade = true
		}
		s.Sets = append(s.Sets, nb)
		created = d.setView(s, nb)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if keyMade {
		d.log.Info("household key created with the first backup set")
		d.event(evRecovery, "", "", "A household key was created. Save the recovery sheet: bwf recovery show, then bwf recovery confirm.")
		d.kickLifecycles() // register the recovery identity (§22.4.2)
	}
	d.log.Info("backup set created", "set_id", created.ID, "label", created.Label, "destinations", len(created.Destinations), "all_friends", created.AllFriends)
	d.event(evSets, "", "", "Backup set %q created (%s).", created.Label, goesTo(created))
	d.wakeAlertCheck()
	d.wakeRunner()
	d.wakeMirrors("")
	return created, nil
}

func (d *Daemon) handleUpdateSet(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req localapi.SetRequest
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	ref := r.PathValue("ref")
	var sources []string
	if req.Sources != nil {
		var err error
		if sources, err = d.checkSources(*req.Sources); err != nil {
			return nil, err
		}
		req.Sources = &sources
	}
	caps := d.friendCaps()
	now := d.now().UTC()
	var updated localapi.Set
	err := d.store.Update(func(s *state.State) error {
		cur, err := findSet(s, ref)
		if err != nil {
			return err
		}
		if err := checkDeviceSetRequest(s, cur, req); err != nil {
			return err
		}
		old := *cur
		old.Destinations = slices.Clone(cur.Destinations)
		if err := applySetRequest(s, cur, req, now); err != nil {
			return err
		}
		if err := checkPerFriendCap(s, &old, cur, caps); err != nil {
			return err
		}
		updated = d.setView(s, *cur)
		return nil
	})
	if err != nil {
		return nil, err
	}
	d.log.Info("backup set changed", "set_id", updated.ID, "label", updated.Label)
	d.event(evSets, "", "", "Backup set %q changed (%s).", updated.Label, goesTo(updated))
	d.wakeAlertCheck()
	d.wakeRunner()
	d.wakeMirrors("")
	return updated, nil
}

func (d *Daemon) handleDeleteSet(w http.ResponseWriter, r *http.Request) (any, error) {
	switch r.URL.Query().Get("purge_friends") {
	case "true":
		return d.handleDeleteSetPurging(w, r)
	case "", "false":
		return d.deleteSetDefinition(r.PathValue("ref"))
	default:
		return nil, badRequest("purge_friends must be true or false")
	}
}

// deleteSetDefinition removes a set's definition (no data) and returns it.
func (d *Daemon) deleteSetDefinition(ref string) (localapi.Set, error) {
	var removed localapi.Set
	var dropped int
	err := d.store.Update(func(s *state.State) error {
		b, err := findSet(s, ref)
		if err != nil {
			return err
		}
		if err := deviceSetDeletable(s, b); err != nil {
			return err
		}
		removed = d.setView(s, *b)
		id := b.ID
		if err := clearSetAlerts(s, b, d.now().UTC()); err != nil {
			return err
		}
		s.Sets = slices.DeleteFunc(s.Sets, func(x state.BackupSet) bool { return x.ID == id })
		if len(s.AlertOutbox) > state.MaxAlertOutbox {
			s.AlertOutbox, dropped = trimOutbox(s.AlertOutbox, state.MaxAlertOutbox)
		}
		return nil
	})
	if err != nil {
		return localapi.Set{}, err
	}
	if dropped > 0 {
		d.alerts.dropped.Add(int64(dropped))
		d.log.Warn("the alert outbox is full; dropped the oldest undelivered notifications", "dropped", dropped)
	}
	// Only the definition goes: no file is deleted, here or on a friend's
	// box (contracts §19.4.1).
	d.log.Info("backup set definition deleted; its data is kept", "set_id", removed.ID, "label", removed.Label)
	d.event(evSets, "", "", "Backup set %q deleted. Its data was kept: the local repository and the copies on friends' servers stay, and still count against those friends' quotas.", removed.Label)
	d.wakeAlertCheck()
	d.wakeDelivery() // the "cleared" notices of its alerts, queued above
	return removed, nil
}

// goesTo describes where a set goes, for events.
func goesTo(v localapi.Set) string {
	switch {
	case v.AllFriends:
		return "goes to all friends"
	case len(v.Destinations) == 0:
		return "home only"
	}
	names := make([]string, len(v.Destinations))
	for i, dst := range v.Destinations {
		names[i] = dst.Partner
	}
	return "goes to " + strings.Join(names, ", ")
}

// applySetRequest applies the fields present in req to b, checking each
// (contracts §19.4.1); it is used for create (on a set with the defaults)
// and edit. s is the state being changed, for the label's uniqueness and
// the destinations' partner refs. Sources must already have been checked
// by checkSources.
func applySetRequest(s *state.State, b *state.BackupSet, req localapi.SetRequest, now time.Time) error {
	if req.Label != nil {
		if !state.ValidSetLabel(*req.Label) {
			return badRequest(fmt.Sprintf("label: use 1 to %d characters, without control or text-direction characters", state.MaxSetLabelRunes))
		}
		label := strings.TrimSpace(*req.Label)
		for _, o := range s.Sets {
			if o.ID != b.ID && strings.EqualFold(o.Label, label) {
				return conflict(fmt.Sprintf("label: another backup set is already called %q", o.Label))
			}
		}
		b.Label = label
	}
	if req.Sources != nil {
		b.Sources = slices.Clone(*req.Sources)
	}
	if req.Excludes != nil {
		if len(*req.Excludes) > state.MaxSetExcludes {
			return badRequest(fmt.Sprintf("excludes: at most %d patterns", state.MaxSetExcludes))
		}
		for _, x := range *req.Excludes {
			if err := state.ValidateExclude(x); err != nil {
				return badRequest("excludes: " + err.Error())
			}
		}
		b.Excludes = slices.Clone(*req.Excludes)
		if b.Excludes == nil {
			b.Excludes = []string{}
		}
	}
	if err := applyDestinations(s, b, req, now); err != nil {
		return err
	}
	// A friend removed from the destinations leaves merge_pending
	// (contracts §22.8.2); an ended pairing (no longer a destination
	// anyway) stays until its grace period ends.
	b.MergePending = slices.DeleteFunc(b.MergePending, func(pid string) bool {
		p, ok := s.Pairing(pid)
		return !ok || (p.Unpair == nil && !b.GoesTo(p))
	})
	if sc := req.Schedule; sc != nil {
		if sc.IntervalS != nil {
			if *sc.IntervalS <= 0 || *sc.IntervalS > int64(8*24*time.Hour/time.Second) {
				return badRequest("schedule: interval must be 1, 2, 3, 4, 6, 8, 12 or 24 hours, or 2 to 7 whole days")
			}
			b.Schedule.Interval = time.Duration(*sc.IntervalS) * time.Second
		}
		if sc.At != nil {
			b.Schedule.At = strings.TrimSpace(*sc.At)
		}
		if sc.JitterS != nil {
			if *sc.JitterS < 0 || *sc.JitterS > int64(state.MaxScheduleJitter/time.Second) {
				return badRequest("schedule: jitter must be whole seconds from 0 to 1 hour")
			}
			b.Schedule.Jitter = time.Duration(*sc.JitterS) * time.Second
		}
		if err := b.Schedule.Validate(); err != nil {
			return badRequest("schedule: " + err.Error())
		}
	}
	if rt := req.Retention; rt != nil {
		for _, f := range []struct {
			in  *int
			out *int
		}{{rt.KeepDaily, &b.Retention.KeepDaily}, {rt.KeepWeekly, &b.Retention.KeepWeekly},
			{rt.KeepMonthly, &b.Retention.KeepMonthly}, {rt.KeepYearly, &b.Retention.KeepYearly}} {
			if f.in != nil {
				*f.out = *f.in
			}
		}
		if err := b.Retention.Validate(); err != nil {
			return badRequest("retention: " + err.Error())
		}
	}
	if req.Paused != nil {
		if !*req.Paused && b.FetchNeeded {
			return conflict(fmt.Sprintf("bring the copy home first: bwf set fetch %s --from FRIEND", b.Label))
		}
		b.Paused = *req.Paused
	}
	return nil
}

// applyDestinations applies the destinations and all_friends fields
// (contracts §19.4.1): destinations replaces the list (friends kept keep
// their added_at, new ones get now) and turns all_friends off unless the
// same request sets all_friends: true, which with a non-empty list is an
// error; all_friends: true clears the list and, when it was off, sets
// all_friends_since.
func applyDestinations(s *state.State, b *state.BackupSet, req localapi.SetRequest, now time.Time) error {
	allOn := req.AllFriends != nil && *req.AllFriends
	if req.Destinations != nil {
		if allOn && len(*req.Destinations) > 0 {
			return badRequest("destinations: give either a list of friends or all_friends, not both")
		}
		var next []state.SetDestination
		for _, ref := range *req.Destinations {
			p, err := findPartner(s, ref)
			if err != nil {
				var ae *apiError
				if errors.As(err, &ae) && ae.status == http.StatusNotFound {
					return badRequest("destinations: " + ae.msg)
				}
				return err
			}
			if slices.ContainsFunc(next, func(x state.SetDestination) bool { return x.PairingID == p.ID }) {
				return badRequest(fmt.Sprintf("destinations: %s is listed twice", partnerName(*p)))
			}
			added := now
			for _, old := range b.Destinations {
				if old.PairingID == p.ID {
					added = old.AddedAt // kept: keeps its date
				}
			}
			next = append(next, state.SetDestination{PairingID: p.ID, AddedAt: added})
		}
		b.Destinations = next
		if !allOn {
			b.AllFriends, b.AllFriendsSince = false, time.Time{}
		}
	}
	if req.AllFriends != nil {
		switch {
		case *req.AllFriends && !b.AllFriends:
			b.AllFriends, b.AllFriendsSince, b.Destinations = true, now, nil
		case *req.AllFriends:
			b.Destinations = nil
		default:
			b.AllFriends, b.AllFriendsSince = false, time.Time{}
		}
	}
	return nil
}

// reportedSets returns, per pairing, the set ids in the partner's last
// status report (when one is in memory): what that friend's box holds of
// this box's sets, deleted ones included.
func (d *Daemon) reportedSets() map[string][]string {
	return d.friendCaps().sets
}

// checkSources checks and cleans the sources of a set request: 1 to
// MaxSetSources absolute paths, each existing on this box as a directory
// or a regular file, none a symbolic link itself (restic would save the
// link and none of the files behind it: the message gives the real path),
// none the data directory or inside it (after resolving symbolic links in
// both; a source that contains the data directory is allowed, the runner
// always leaves it out). It returns the cleaned paths.
func (d *Daemon) checkSources(in []string) ([]string, error) {
	if len(in) < 1 || len(in) > state.MaxSetSources {
		return nil, badRequest(fmt.Sprintf("sources: give 1 to %d paths", state.MaxSetSources))
	}
	dataDir, err := filepath.Abs(d.cfg.DataDir)
	if err != nil {
		return nil, err
	}
	if real, err := filepath.EvalSymlinks(dataDir); err == nil {
		dataDir = real
	}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		p := raw
		if filepath.IsAbs(p) {
			p = filepath.Clean(p)
		}
		if err := state.ValidateSource(p); err != nil {
			return nil, badRequest(fmt.Sprintf("sources: %s: %v", strconv.Quote(raw), err))
		}
		if slices.Contains(out, p) {
			return nil, badRequest(fmt.Sprintf("sources: %s is listed twice", p))
		}
		fi, err := os.Stat(p)
		switch {
		case errors.Is(err, os.ErrNotExist):
			where := "server"
			if d.isDevice() {
				where = "computer"
			}
			return nil, badRequest(fmt.Sprintf("sources: %s does not exist on this %s", p, where))
		case err != nil:
			return nil, badRequest(fmt.Sprintf("sources: %s cannot be read: %v", p, err))
		case !fi.IsDir() && !fi.Mode().IsRegular():
			return nil, badRequest(fmt.Sprintf("sources: %s is not a directory or a regular file", p))
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			return nil, badRequest(fmt.Sprintf("sources: %s cannot be resolved: %v", p, err))
		}
		if browse.Inside(real, dataDir) {
			return nil, badRequest(fmt.Sprintf("sources: %s is bwf's data directory or inside it, which holds the keys; it is never backed up", p))
		}
		if li, err := os.Lstat(p); err == nil && li.Mode()&os.ModeSymlink != 0 {
			return nil, badRequest(fmt.Sprintf("sources: %s is a symbolic link; restic would save only the link, not the files. Give the real path: %s", p, real))
		}
		out = append(out, p)
	}
	return out, nil
}

// checkDeviceSetRequest refuses the fields of PUT /v1/sets/{ref} that a
// device set does not take (contracts §24.8.2): its folders and schedule
// are chosen on the device, and its label is the device's name while it
// has one.
func checkDeviceSetRequest(s *state.State, b *state.BackupSet, req localapi.SetRequest) error {
	if !b.IsDeviceSet() {
		return nil
	}
	if req.Sources != nil || req.Excludes != nil || req.Schedule != nil {
		return badRequest("set on the client: its folders and schedule are chosen there")
	}
	if req.Label != nil && b.DeviceID != "" {
		return badRequest("rename the client instead: bwf client rename")
	}
	return nil
}

// deviceSetDeletable refuses to delete a set that still has a device
// (contracts §24.8.2).
func deviceSetDeletable(s *state.State, b *state.BackupSet) error {
	if b.DeviceID == "" {
		return nil
	}
	name := b.Label
	if dv, ok := s.DeviceByID(b.DeviceID); ok {
		name = dv.Name
	}
	return conflict("revoke the client " + name + " first: bwf client revoke " + name)
}
