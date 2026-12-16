package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/backupwithfriends/bwf/internal/localapi"
	"github.com/backupwithfriends/bwf/internal/mirror"
	"github.com/backupwithfriends/bwf/internal/prunelog"
	"github.com/backupwithfriends/bwf/internal/state"
	"github.com/backupwithfriends/bwf/internal/storage"
)

// The mirror (contracts §19.10): each pairing's manager runs one worker
// that copies, set by set, the local repository of every set going to
// that friend into /sets/<id>/ of the friend's storage service, through
// the tunnel. internal/mirror does one round; this file decides when,
// keeps the per-destination state and reports.
//
// Rounds run after each successful local backup or prune, on connect,
// and every Timing.MirrorInterval; a failed round is retried after
// MirrorRetry, doubling up to MirrorRetryMax. Only while the tunnel is up
// and the friend's last status report says it stores sets (max_sets > 0).
//
// Deletes are propagated after a local prune, and damaged copies
// repaired, only to a friend that holds deletes (contracts §21.8).

// mirrorLive is one (set, friend) copy's live state; guarded by
// runner.mu, except known, which only the friend's worker touches.
type mirrorLive struct {
	state          string
	lastErr        string
	lastRoundAt    time.Time
	lastCompleteAt time.Time
	nextAt         time.Time
	backoff        time.Duration
	dirty          bool // a round is wanted now
	filesBehind    int
	bytesBehind    int64
	repaired       int
	newest         string
	newestAt       time.Time
	remoteUsed     uint64 // the copy's size on the friend, from its last report
	// remoteDamaged is how many files of the copy the last round that
	// reached the end found damaged on the friend; damagedNames are they,
	// checked again by every round (mirror.Config.KnownDamaged).
	remoteDamaged int
	damagedNames  []string
	// lastPackCheck is when a round last spot-checked a data pack.
	lastPackCheck time.Time
	// corrupt is the number of damaged local files the last round that
	// reached the end (or found damage) met, when corruptKnown. Each
	// destination hashes only what it still lacks, so one that already
	// holds a file never sees it damaged; the set's count is the
	// largest over its destinations.
	corrupt      int
	corruptKnown bool
	// known are the object names confirmed on the friend (worker only).
	known map[string]bool
	// Delete propagation (contracts §21.8.3): deletes of the last round,
	// objects there that are not local, and why the last round sent no
	// delete ("" when it could).
	deleted       int
	extraRemote   int
	deleteSkipped string
	// unknownRemote: objects there that are neither local nor removed by
	// the local retention, as the last round counted (§21.8.5).
	unknownRemote int
}

// mirrorOf returns the live state of set id's copy on pairing pid,
// creating it (a new one wants a round).
func (d *Daemon) mirrorOf(id, pid string) *mirrorLive {
	l := d.live(id)
	d.runner.mu.Lock()
	defer d.runner.mu.Unlock()
	ml := l.mirrors[pid]
	if ml == nil {
		ml = &mirrorLive{state: localapi.MirrorWaiting, dirty: true}
		l.mirrors[pid] = ml
	}
	return ml
}

// wakeMirrors asks for a round of set id on each of its friends (all
// friends when id is "").
func (d *Daemon) wakeMirrors(id string) {
	st := d.store.Get()
	d.runner.mu.Lock()
	for sid, l := range d.runner.sets {
		if id != "" && sid != id {
			continue
		}
		for _, ml := range l.mirrors {
			ml.dirty = true
		}
	}
	d.runner.mu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	for pid, m := range d.managers {
		if id != "" {
			b, ok := st.BackupSet(id)
			if !ok || !st.GoesTo(b, pid) {
				continue
			}
		}
		select {
		case m.mirrorWake <- struct{}{}:
		default:
		}
	}
}

// mirrorClient is the HTTP client of a friend's mirror rounds: every
// connection is dialled through the tunnel to the friend's storage
// service.
func (m *manager) mirrorClient() (*http.Client, *http.Transport) {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return m.dialStorage(ctx)
		},
		Proxy:                 nil,
		MaxConnsPerHost:       mirror.DefaultUploads + 1,
		MaxIdleConnsPerHost:   mirror.DefaultUploads + 1,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: 5 * time.Minute,
		DisableCompression:    true,
	}
	return &http.Client{Transport: tr}, tr
}

// mirrorBase is the friend's storage URL for set id.
func (m *manager) mirrorBase(id string) string {
	return "http://" + netip.AddrPortFrom(m.addr, storage.Port).String() + "/" + storage.SetsDir + "/" + id
}

// mirrorLoop is the friend's mirror worker.
func (m *manager) mirrorLoop(ctx context.Context) {
	d := m.d
	client, tr := m.mirrorClient()
	defer tr.CloseIdleConnections()
	ready := false
	for {
		wait := min(5*time.Second, d.timing.MirrorInterval)
		d.autoMerge(m)
		st := d.store.Get()
		var ids []string
		for _, b := range st.Sets {
			if st.GoesTo(&b, m.id) {
				ids = append(ids, b.ID)
			}
		}
		report, _, _ := m.reportSnapshot()
		up := m.storageReady()
		if report != nil {
			for _, rr := range report.Repositories {
				if slices.Contains(ids, rr.ID) {
					ml := d.mirrorOf(rr.ID, m.id)
					d.runner.mu.Lock()
					ml.remoteUsed = rr.UsedBytes
					d.runner.mu.Unlock()
				}
			}
		}
		switch {
		case report != nil && report.MaxSets == 0:
			for _, id := range ids {
				d.setMirrorState(id, m.id, localapi.MirrorUnsupported,
					fmt.Sprintf("%s runs an older bwf that cannot store backup sets: the set is not copied there.", m.partnerName()))
			}
			ready = false
		case !up || report == nil:
			for _, id := range ids {
				d.setMirrorWaiting(id, m.id)
			}
			ready = false
		default:
			if !ready {
				// Just connected: a round for every set.
				for _, id := range ids {
					ml := d.mirrorOf(id, m.id)
					d.runner.mu.Lock()
					ml.dirty = true
					d.runner.mu.Unlock()
				}
				ready = true
			}
			wait = d.timing.MirrorInterval
			for _, id := range ids {
				if ctx.Err() != nil {
					return
				}
				ml := d.mirrorOf(id, m.id)
				now := time.Now()
				d.runner.mu.Lock()
				due := ml.dirty || !now.Before(ml.nextAt)
				if due {
					ml.dirty = false
				}
				d.runner.mu.Unlock()
				if due {
					if !m.storageReady() {
						break
					}
					// A round of its own context, so that an unpair can
					// cancel it (contracts §22.3.1, stopMirrors).
					rctx, cancel := context.WithCancel(ctx)
					m.setMirrorCancel(cancel)
					d.mirrorRound(rctx, m, client, id, ml)
					m.setMirrorCancel(nil)
					cancel()
				}
				d.runner.mu.Lock()
				if ml.dirty {
					wait = 0
				} else {
					wait = min(wait, time.Until(ml.nextAt))
				}
				d.runner.mu.Unlock()
			}
		}
		// Set purges after the rounds of defined sets (contracts §21.6.2).
		if up && report != nil && report.MaxSets > 0 && ctx.Err() == nil {
			wait = min(wait, d.purgeRounds(ctx, m, client))
		}
		if wait <= 0 {
			wait = 10 * time.Millisecond
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case <-m.mirrorWake:
			t.Stop()
		}
	}
}

// setMirrorWaiting shows a copy as waiting (the friend is not
// connected), keeping the last round's error if there was one.
func (d *Daemon) setMirrorWaiting(id, pid string) {
	ml := d.mirrorOf(id, pid)
	d.runner.mu.Lock()
	if ml.state != localapi.MirrorQuotaFull && ml.state != localapi.MirrorSetLimit && ml.state != localapi.MirrorError && ml.state != localapi.MirrorDamaged {
		ml.state, ml.lastErr = localapi.MirrorWaiting, ""
	}
	d.runner.mu.Unlock()
}

// setMirrorState sets a copy's state and message.
func (d *Daemon) setMirrorState(id, pid, st, msg string) {
	ml := d.mirrorOf(id, pid)
	d.runner.mu.Lock()
	ml.state, ml.lastErr = st, msg
	d.runner.mu.Unlock()
}

// Mirror round knobs.
const (
	// mirrorReadyPoll is how often a running round checks that the
	// friend is still connected.
	mirrorReadyPoll = 2 * time.Second
	// mirrorPackCheckEvery is how often a round also spot-checks a data
	// pack on the friend.
	mirrorPackCheckEvery = 24 * time.Hour
)

// skipNoPrune is the delete_skipped reason of a round that did not
// propagate because no local prune ran since the last propagation (P5,
// contracts §21.8.1).
const skipNoPrune = "no prune since the last propagation"

// skipPruneLog is the delete_skipped reason of a round that could not
// read the set's prune log: it copied, and deleted nothing.
const skipPruneLog = "the prune log could not be read"

// mirrorRound runs one round of set id to the friend and records it.
func (d *Daemon) mirrorRound(ctx context.Context, m *manager, client *http.Client, id string, ml *mirrorLive) {
	l := d.live(id)
	dir := d.setLocalRepo(id)
	if _, err := os.Stat(filepath.Join(dir, "config")); err != nil {
		d.runner.mu.Lock()
		ml.state, ml.lastErr = localapi.MirrorWaiting, ""
		ml.nextAt = time.Now().Add(d.timing.MirrorInterval)
		d.runner.mu.Unlock()
		return
	}
	st := d.store.Get()
	b, ok := st.BackupSet(id)
	if !ok {
		return
	}
	if b.FetchNeeded {
		// An adopted set whose copy is not home yet (contracts §22.5.6):
		// no round, so nothing is propagated from a repository that
		// does not exist.
		d.runner.mu.Lock()
		ml.state, ml.lastErr = localapi.MirrorWaiting, ""
		ml.nextAt = time.Now().Add(d.timing.MirrorInterval)
		d.runner.mu.Unlock()
		return
	}
	label, name := b.Label, m.partnerName()

	// The round ends when the friend's connection goes down (each request
	// also has its own deadline, mirror.Timeouts), so that it never holds
	// the set's shared lock, which the retention needs, for longer than
	// the friend answers.
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		t := time.NewTicker(mirrorReadyPoll)
		defer t.Stop()
		for {
			select {
			case <-rctx.Done():
				return
			case <-t.C:
				if !m.storageReady() {
					cancel()
					return
				}
			}
		}
	}()

	// Delete propagation and repair (contracts §21.8.1): P1 the friend
	// holds deletes, P2 nothing is frozen there, P5 a local prune ran
	// since the last propagation; P3, P4 and P8 are checked by the round,
	// P6 holds here (the set is defined and goes to this friend).
	report, _, _ := m.reportSnapshot()
	rec, _ := b.Run.FindMirror(m.id)
	p1 := report != nil && report.Hold != nil
	p2 := p1 && !report.Hold.Frozen() && !d.freezeThereWanted(m.id)
	p5 := b.Run.LastPruneAt.After(rec.LastPropagatedAt)
	// P7 (contracts §22.8.2): no delete to a friend whose copy of an
	// adopted set is not merged yet.
	p7 := !slices.Contains(b.MergePending, m.id)
	skipped := ""
	switch {
	case !p1:
		skipped = "the friend's bwf cannot delete yet"
	case !p2:
		skipped = "frozen"
	case !p7:
		skipped = "its copy is not merged yet"
	case !p5:
		skipped = skipNoPrune
	}
	var repair []string
	if report != nil {
		for _, rr := range report.Repositories {
			if rr.ID == id && rr.Scrub != nil {
				repair = slices.Clone(rr.Scrub.CorruptObjects)
			}
		}
	}

	l.rw.RLock()
	// The prune log is read under the shared lock (no retention adds to
	// it during the round), and only when the friend lists an object that
	// is not local: most rounds never need it. If it cannot be read,
	// every such object counts as unknown, so the round copies and
	// deletes nothing (P8); it then ends with an error, and what the
	// friend holds is not judged (nobody is enrolled for a merge).
	var (
		prunedOnce sync.Once
		pruned     prunelog.Set
		perr       error
	)
	wasPruned := func(typ, name string) bool {
		prunedOnce.Do(func() { pruned, perr = d.prunedLog(id).Load() })
		return perr == nil && pruned.Has(typ, name)
	}
	d.runner.mu.Lock()
	ml.state, ml.lastRoundAt = localapi.MirrorCopying, time.Now().UTC()
	known, knownDamaged := ml.known, slices.Clone(ml.damagedNames)
	// A data pack is spot-checked at most once a day per copy (packs are
	// large); the small objects every round.
	packCheck := time.Since(ml.lastPackCheck) >= mirrorPackCheckEvery
	d.runner.mu.Unlock()
	res, err := mirror.Round(rctx, mirror.Config{
		LocalDir:      dir,
		RemoteURL:     m.mirrorBase(id),
		Client:        client,
		Known:         known,
		KnownDamaged:  knownDamaged,
		SpotCheckData: packCheck,
		Delete:        p1 && p2 && p5 && p7,
		Pruned:        wasPruned,
		AllowRepair:   p1 && p2 && p7,
		Repair:        repair,
		Progress: func(files int, bytes int64) {
			d.runner.mu.Lock()
			ml.filesBehind, ml.bytesBehind = files, bytes
			d.runner.mu.Unlock()
		},
	})
	// Taken before the lock is released: a retention that starts after
	// this round stamps its batch of the prune log later than this.
	propagatedAt := time.Now().UTC()
	l.rw.RUnlock()
	if perr != nil {
		if skipped == "" {
			skipped = skipPruneLog
		}
		if err == nil {
			err = fmt.Errorf("the set's prune log could not be read, so nothing was deleted on the friend: %w", perr)
		}
	}
	if ctx.Err() != nil {
		d.runner.mu.Lock()
		ml.state = localapi.MirrorWaiting
		d.runner.mu.Unlock()
		return
	}
	now := time.Now().UTC()

	// Objects confirmed on the friend, for the next round's "repaired".
	if ml.known == nil {
		ml.known = map[string]bool{}
	}
	for n := range res.Present {
		ml.known[n] = true
	}

	if err == nil && rctx.Err() != nil {
		err = errors.New("the friend's connection went down during the round")
	} else if err != nil && rctx.Err() != nil {
		err = fmt.Errorf("the friend's connection went down during the round (%v)", err)
	}
	// The friend's set limit, for a refusal's message (contracts §23.12).
	limit := state.LegacySetsPerFriend
	if p, ok := d.store.Get().Pairing(m.id); ok {
		limit = d.friendLimitNow(*p)
	}
	d.runner.mu.Lock()
	ml.filesBehind, ml.bytesBehind = res.FilesBehind, res.BytesBehind
	ml.repaired += res.Repaired
	ml.deleted, ml.extraRemote = res.Deleted, res.ExtraRemote
	if perr == nil {
		ml.unknownRemote = res.UnknownRemote
	}
	ml.deleteSkipped = skipped
	if skipped == "" {
		ml.deleteSkipped = res.DeleteSkipped
	}
	if packCheck && err == nil {
		ml.lastPackCheck = now
	}
	prevDamaged := ml.remoteDamaged
	if err == nil || len(res.RemoteDamaged) > 0 {
		ml.remoteDamaged = len(res.RemoteDamaged)
		ml.damagedNames = slices.Clone(res.RemoteDamaged)
	}
	if res.NewestSnapshot != "" {
		ml.newest, ml.newestAt = res.NewestSnapshot, res.NewestSnapshotAt.UTC()
	}
	switch {
	case err == nil:
		ml.state, ml.lastErr, ml.backoff = localapi.MirrorIdle, "", 0
		ml.nextAt = now.Add(d.timing.MirrorInterval)
		if res.Complete {
			ml.lastCompleteAt = now
		}
		if len(res.RemoteDamaged) > 0 {
			ml.state = localapi.MirrorDamaged
			fix := "It is repaired from here once the hold there is not frozen."
			if !p1 {
				fix = name + "'s bwf cannot delete yet, so that copy cannot be repaired."
			}
			ml.lastErr = fmt.Sprintf("%d files of this set on %s are damaged (first: %s): another size than here, or content that does not match its name. %s %s should check its disk.",
				len(res.RemoteDamaged), name, res.RemoteDamaged[0], fix, name)
		}
	default:
		ml.state = localapi.MirrorError
		switch {
		case errors.Is(err, mirror.ErrQuotaFull):
			ml.state = localapi.MirrorQuotaFull
			ml.lastErr = fmt.Sprintf("This set does not fit in the space %s offers you: %d files (%s) are not copied there yet. Choose fewer folders for the set, or stop sending it to %s. (Changing the space offered is not available yet.)",
				name, res.FilesBehind, localapi.FormatQuota(uint64(max(res.BytesBehind, 0))), name)
		case errors.Is(err, mirror.ErrSetLimit):
			ml.state = localapi.MirrorSetLimit
			ml.lastErr = fmt.Sprintf("%s refused this set: it accepts at most %d of your backup sets and already holds that many (403). A deleted set counts until its copy there is purged (bwf set purge); %s can also raise the limit.", name, limit, name)
		default:
			ml.lastErr = err.Error()
		}
		if ml.backoff <= 0 {
			ml.backoff = d.timing.MirrorRetry
		} else {
			ml.backoff = min(2*ml.backoff, d.timing.MirrorRetryMax)
		}
		ml.nextAt = now.Add(jitter(ml.backoff))
	}
	msg, quotaFull := ml.lastErr, ml.state == localapi.MirrorQuotaFull
	newest, newestAt := ml.newest, ml.newestAt
	damaged := ml.remoteDamaged
	d.runner.mu.Unlock()
	if quotaFull || damaged != prevDamaged {
		d.wakeAlertCheck()
	}

	if err != nil {
		d.log.Info("mirror round failed", "set_id", id, "partner", name, "err", msg)
	} else if res.Uploaded > 0 {
		d.log.Info("mirror round done", "set_id", id, "partner", name, "uploaded", res.Uploaded, "bytes", res.UploadedBytes, "complete", res.Complete)
	}
	if res.Repaired > 0 {
		d.event(evMirror, m.id, name, "%d files of %q that %s had lost or held damaged were sent again.", res.Repaired, label, name)
	}
	if res.Deleted > 0 {
		d.log.Info("mirror round deleted on the friend after a local prune", "set_id", id, "partner", name, "deleted", res.Deleted, "bytes", res.DeletedBytes)
		holdFor := "for the agreed time"
		if report != nil && report.Hold != nil {
			holdFor = "for " + describeAPIHold(apiFromCtlValue(report.Hold.Effective))
		}
		d.event(evMirror, m.id, name, "Deleted %d objects (%s) from the copy of %q on %s after the local prune; %s holds them %s.",
			res.Deleted, localapi.FormatQuota(uint64(res.DeletedBytes)), label, name, name, holdFor)
	}
	// What the friend holds and this server neither has nor removed is
	// never deleted there (§21.8.1 P8): the copy is merged into the local
	// repository first (§22.8.2), which P7 then waits for.
	if perr == nil && res.UnknownRemote > 0 && d.enrolMerge(id, m.id) {
		d.log.Warn("the friend holds objects this server did not remove; its copy is merged first",
			"set_id", id, "partner", name, "objects", res.UnknownRemote, "snapshots", res.UnknownSnapshots)
		d.event(evMirror, m.id, name, "%s holds %d objects of %q (%d snapshots) that this server does not have and did not remove itself: files lost here, or backups made before this server was recovered. Nothing is deleted there; they are merged into the local repository first.",
			name, res.UnknownRemote, label, res.UnknownSnapshots)
		d.wakeAlertCheck()
	}
	if damaged > prevDamaged {
		d.log.Warn("the friend holds damaged files of a set's copy", "set_id", id, "partner", name, "files", damaged, "first", res.RemoteDamaged[0])
		d.event(evMirror, m.id, name, "%d files of the copy of %q on %s are damaged (first: %s). The next rounds repair them unless the data there is frozen or %s's bwf cannot delete yet.",
			damaged, label, name, res.RemoteDamaged[0], name)
	}

	// Persist what must survive a restart, and the local damage count:
	// the largest count of the set's current destinations.
	reached := err == nil || len(res.Corrupt) > 0
	d.runner.mu.Lock()
	if reached {
		ml.corrupt, ml.corruptKnown = len(res.Corrupt), true
	}
	var dests []string
	for _, p := range st.Pairings {
		if b.GoesTo(&p) {
			dests = append(dests, p.ID)
		}
	}
	corrupt, allKnown := setCorrupt(l.mirrors, dests)
	d.runner.mu.Unlock()
	var corruptChanged bool
	d.updateRun(id, func(r *state.SetRun) error {
		changed := false
		if reached && (corrupt > r.LocalCorrupt || allKnown && corrupt != r.LocalCorrupt) {
			corruptChanged = corrupt > r.LocalCorrupt
			r.LocalCorrupt, r.LocalCorruptAt = corrupt, now
			changed = true
		}
		if _, ok := st.Pairing(m.id); !ok {
			return errNoChange
		}
		rec, had := r.FindMirror(m.id)
		next := rec
		next.PairingID = m.id
		if err == nil && res.Complete {
			next.LastMirroredAt = now
		}
		if err == nil && res.Propagated {
			// Every delete stage finished with nothing left (§21.8.3).
			next.LastPropagatedAt = propagatedAt
		}
		if newest != "" {
			next.NewestSnapshot, next.NewestSnapshotAt = newest, newestAt
		}
		// A complete round is recorded at most every 10 minutes unless
		// something else changed (rounds can be frequent).
		if !had || next.NewestSnapshot != rec.NewestSnapshot || !next.LastPropagatedAt.Equal(rec.LastPropagatedAt) ||
			(next.LastMirroredAt.Sub(rec.LastMirroredAt) >= 10*time.Minute) {
			*r.Mirror(m.id) = next
			changed = true
		}
		if !changed {
			return errNoChange
		}
		return nil
	})
	if corruptChanged {
		first := ""
		if len(res.Corrupt) > 0 {
			first = res.Corrupt[0]
		}
		d.log.Warn("damaged files in a backup set's local repository", "set_id", id, "label", label, "files", corrupt, "first", first)
		d.event(evMirror, "", "", "%d files in the local repository of %q are corrupt (their content does not match their name, first: %s). They are not sent to friends. Run restic check on this set.",
			corrupt, label, first)
		d.wakeAlertCheck()
	} else if allKnown && corrupt == 0 {
		d.wakeAlertCheck()
	}
}

// setCorrupt is a set's count of damaged local files: the largest that a
// destination's last finished round met. all says whether every one of
// dests has finished a round in this process: the counts live in memory,
// so after a restart a friend that already holds a damaged file reports 0
// before the one that meets it; the stored count is raised at once but
// lowered only when all is true. Called with runner.mu held.
func setCorrupt(mirrors map[string]*mirrorLive, dests []string) (n int, all bool) {
	all = len(dests) > 0
	for _, pid := range dests {
		ml := mirrors[pid]
		if ml == nil || !ml.corruptKnown {
			all = false
			continue
		}
		n = max(n, ml.corrupt)
	}
	return n, all
}

// mirrorView is a set's copy on pairing pid, for the local API.
func (d *Daemon) mirrorView(b state.BackupSet, pid string) localapi.MirrorState {
	v := localapi.MirrorState{State: localapi.MirrorWaiting}
	if rec, ok := b.Run.FindMirror(pid); ok {
		v.LastCompleteAt, v.NewestSnapshotMirroredAt, v.NewestSnapshotMirrored = rec.LastMirroredAt, rec.NewestSnapshotAt, rec.NewestSnapshot
		v.LastPropagatedAt = rec.LastPropagatedAt
	}
	if d.runner != nil {
		d.runner.mu.Lock()
		if l := d.runner.sets[b.ID]; l != nil {
			if ml := l.mirrors[pid]; ml != nil {
				v.State, v.LastError = ml.state, ml.lastErr
				v.LastRoundAt = ml.lastRoundAt
				v.LastCompleteAt = latest(v.LastCompleteAt, ml.lastCompleteAt)
				if ml.newest != "" && ml.newestAt.After(v.NewestSnapshotMirroredAt) {
					v.NewestSnapshotMirrored, v.NewestSnapshotMirroredAt = ml.newest, ml.newestAt
				}
				v.FilesBehind, v.BytesBehind, v.RepairedFiles = ml.filesBehind, ml.bytesBehind, ml.repaired
				v.RemoteDamaged = ml.remoteDamaged
				if ml.state != localapi.MirrorCopying && !ml.nextAt.IsZero() {
					v.NextRoundAt = ml.nextAt
				}
				v.RemoteUsedBytes = ml.remoteUsed
				v.DeletedFiles, v.ExtraRemote, v.DeleteSkipped = ml.deleted, ml.extraRemote, ml.deleteSkipped
				v.UnknownRemote = ml.unknownRemote
			}
		}
		d.runner.mu.Unlock()
	}
	return v
}

// enrolMerge adds pairing pid to set id's merge_pending (contracts
// §22.8.2) and reports whether it did: the friend holds objects of the
// set that this server neither has nor removed.
func (d *Daemon) enrolMerge(id, pid string) bool {
	added := false
	err := d.store.Update(func(s *state.State) error {
		sb, ok := s.BackupSet(id)
		if !ok || sb.FetchNeeded || slices.Contains(sb.MergePending, pid) || !s.GoesTo(sb, pid) {
			return errNoChange
		}
		sb.MergePending = append(sb.MergePending, pid)
		added = true
		return nil
	})
	if err != nil && !errors.Is(err, errNoChange) {
		d.log.Warn("enrolling a friend's copy for a merge failed", "set_id", id, "err", err)
		return false
	}
	return added
}
