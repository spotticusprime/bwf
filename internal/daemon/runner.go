package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/backupwithfriends/bwf/internal/household"
	"github.com/backupwithfriends/bwf/internal/localapi"
	"github.com/backupwithfriends/bwf/internal/restic"
	"github.com/backupwithfriends/bwf/internal/state"
)

// The restic runner (contracts §19.9): it backs up each box-run set into
// its local repository <data>/sets/<id>/repo on the set's schedule,
// applies the set's retention and checks the repository now and then.
//
// restic is an external program (BSD-2-Clause), run as a child process;
// bwf never links it. The set's password is derived from the household
// key (household.SetPassword) for every run and written to restic's
// standard input; it is never in argv, the environment, a file, a log,
// an event or an API answer (restic.Restic builds every command).
//
// Locks. Per set, op admits one restic process on the local repository
// at a time (backup, forget --prune, check, a local restore or snapshot
// list), and rw keeps mirror rounds (shared) and forget --prune
// (exclusive) apart, so that a prune never deletes a file a round has
// listed (§19.10). Box-wide, backupSem admits one backup at a time.
// Lock order: op, then rw; the runner's mu is never held while waiting
// for any of them or while writing the state.

// resticTimeout bounds the restic calls made for an API request (snapshot
// lists through a friend, the recovery listings).
const resticTimeout = 2 * time.Minute

// Labels travel in the snapshot's tags (§19.9, §19.10).
const (
	tagSet       = "bwf-set"
	tagLabel     = "bwf-label:"
	snapshotHost = "bwf"
)

// labelTag is the bwf-label tag for a set label.
func labelTag(label string) string {
	return tagLabel + base64.RawURLEncoding.EncodeToString([]byte(label))
}

// labelFromTags reads the label from a snapshot's tags ("" if none).
func labelFromTags(tags []string) string {
	for _, t := range tags {
		if s, ok := strings.CutPrefix(t, tagLabel); ok {
			if b, err := base64.RawURLEncoding.DecodeString(s); err == nil && state.ValidSetLabel(string(b)) {
				return string(b)
			}
		}
	}
	return ""
}

// runner is the daemon's live set state (in memory only).
type runner struct {
	backupSem chan struct{} // capacity 1: one backup at a time per box
	wake      chan struct{} // capacity 1: "the sets or their schedules changed"

	mu   sync.Mutex
	sets map[string]*setLive // by set id
	// purges is the progress of the set purges (setpurge.go), by
	// "<set id>/<pairing id>".
	purges map[string]*purgeLive

	// restic: the binary found at the last probe.
	resticMu  sync.Mutex
	restic    *restic.Restic
	resticSt  localapi.ResticStatus
	probedAt  time.Time
	probeOnce bool
}

func newRunner() *runner {
	return &runner{
		backupSem: make(chan struct{}, 1),
		wake:      make(chan struct{}, 1),
		sets:      map[string]*setLive{},
	}
}

// setLive is one set's live state. Fields below mu are guarded by
// runner.mu.
type setLive struct {
	op sync.Mutex
	rw sync.RWMutex

	state     string // localapi.RunIdle, RunWaiting or RunRunning
	operation string // what restic does now
	next      time.Time
	schedKey  string // the schedule next was computed for
	mirrors   map[string]*mirrorLive
	// progress is a running backup's progress (contracts §28.5); every
	// change of state or operation clears it.
	progress *localapi.RunProgress
}

// live returns the live state of set id, creating it.
func (d *Daemon) live(id string) *setLive {
	d.runner.mu.Lock()
	defer d.runner.mu.Unlock()
	l := d.runner.sets[id]
	if l == nil {
		l = &setLive{state: localapi.RunIdle, mirrors: map[string]*mirrorLive{}}
		d.runner.sets[id] = l
	}
	return l
}

// setLiveState sets a set's state and operation.
func (d *Daemon) setLiveState(l *setLive, st, op string) {
	d.runner.mu.Lock()
	l.state, l.operation, l.progress = st, op, nil
	d.runner.mu.Unlock()
}

// ---- Finding restic

// resticEnv is the environment of every restic child (§19.9).
func (d *Daemon) resticEnv() restic.Env {
	return restic.Env{
		CacheDir: filepath.Join(d.cfg.DataDir, "cache", "restic"),
		Path:     os.Getenv("PATH"),
	}
}

// probeRestic finds restic (Config.ResticPath, then BWF_RESTIC, then
// PATH) and checks its version. A change of the outcome is logged and
// recorded as an event of kind "restic"; the first probe of a run always
// is.
func (d *Daemon) probeRestic(ctx context.Context) {
	rs := localapi.ResticStatus{}
	var found *restic.Restic
	path, source, err := restic.Locate(d.cfg.ResticPath, os.Getenv)
	if err == nil {
		rs.Path, rs.Source = path, source
		found, err = restic.Probe(ctx, path, d.resticEnv())
	}
	if err != nil {
		rs.Error = strings.TrimSuffix(err.Error(), ".") + ". Backup sets cannot run until this is fixed."
	} else {
		rs.Available, rs.Version = true, found.Version.String()
	}
	r := d.runner
	r.resticMu.Lock()
	prev, first := r.resticSt, !r.probeOnce
	r.restic, r.resticSt, r.probedAt, r.probeOnce = found, rs, time.Now(), true
	r.resticMu.Unlock()
	if !first && prev.Available == rs.Available && prev.Error == rs.Error && prev.Path == rs.Path {
		return
	}
	if rs.Available {
		d.log.Info("restic found", "path", rs.Path, "version", rs.Version, "source", rs.Source)
		if !first {
			d.event(evRestic, "", "", "restic %s found at %s: backup sets can run.", rs.Version, rs.Path)
		}
		return
	}
	d.log.Warn("restic is not available; backup sets cannot run", "reason", rs.Error)
	d.event(evRestic, "", "", "%s", rs.Error)
}

// resticFor returns the restic to run, probing again if it was not
// available (it may have been installed since; at most every 10 s).
func (d *Daemon) resticFor(ctx context.Context) (*restic.Restic, error) {
	r := d.runner
	r.resticMu.Lock()
	rr, st, at := r.restic, r.resticSt, r.probedAt
	r.resticMu.Unlock()
	if rr != nil {
		return rr, nil
	}
	if time.Since(at) > 10*time.Second {
		d.probeRestic(ctx)
		r.resticMu.Lock()
		rr, st = r.restic, r.resticSt
		r.resticMu.Unlock()
		if rr != nil {
			return rr, nil
		}
	}
	return nil, errors.New(st.Error)
}

// resticStatus is Status.Restic, and whether restic was looked for yet.
func (d *Daemon) resticStatus() (localapi.ResticStatus, bool) {
	d.runner.resticMu.Lock()
	defer d.runner.resticMu.Unlock()
	return d.runner.resticSt, d.runner.probeOnce
}

// ---- Repositories

// setRepo returns the restic repository of set id on this box, with its
// derived password.
func (d *Daemon) setRepo(st *state.State, id string) (restic.Repo, error) {
	key, err := householdKey(st)
	if err != nil {
		return restic.Repo{}, err
	}
	pw, err := household.SetPassword(key, id)
	if err != nil {
		return restic.Repo{}, err
	}
	return restic.Repo{URL: d.setLocalRepo(id), Password: pw}, nil
}

// ensureRepo creates <data>/sets (0700) and the set's repository if it has
// no config yet.
func (d *Daemon) ensureRepo(ctx context.Context, r *restic.Restic, repo restic.Repo) error {
	setsDir := filepath.Join(d.cfg.DataDir, SetsDir)
	if err := os.MkdirAll(setsDir, 0o700); err != nil {
		return fmt.Errorf("cannot create %s: %w", setsDir, err)
	}
	if err := os.Chmod(setsDir, 0o700); err != nil {
		return fmt.Errorf("cannot restrict %s to mode 0700: %w", setsDir, err)
	}
	if _, err := os.Stat(filepath.Join(repo.URL, "config")); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(repo.URL), 0o700); err != nil {
		return err
	}
	return r.Init(ctx, repo)
}

// setsDirHoldsRepo reports whether <data>/sets holds a restic repository
// (a sets/<id>/repo/config file): then a new household key must not be
// made, since it could not open those repositories (§19.3.3). It answers
// "no" only when it could look: a folder that is not there holds none,
// but one that cannot be read (its permissions, a disk error, sets being
// a file) is an error, and so is a set's folder or config that cannot be
// examined. The callers then make no key either (newKeyAllowed).
func (d *Daemon) setsDirHoldsRepo() (bool, error) {
	dir := filepath.Join(d.cfg.DataDir, SetsDir)
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, e := range ents {
		_, err := os.Stat(filepath.Join(dir, e.Name(), "repo", "config"))
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
			// No repository there (or e is a file, not a set's folder).
		default:
			return false, err
		}
	}
	return false, nil
}

// errSetsNeedImport refuses to make a new household key over existing
// repositories.
var errSetsNeedImport = conflict("this server has no household key, but " + SetsDir +
	"/ in its data directory holds backup repositories made with one. A new key could not open them: " +
	"bring the old key back with `bwf recovery import` (the 42 words of the recovery sheet) instead.")

// newKeyAllowed is the check before a new household key is made, with
// setsDirHoldsRepo's answer: nil only when the sets folder was looked at
// and holds no repository.
func newKeyAllowed(holdsRepo bool, err error) error {
	switch {
	case err != nil:
		return conflict("this server has no household key, and it could not check whether " + SetsDir +
			"/ in its data directory holds backup repositories made with one (" + err.Error() + "). " +
			"A new key could not open such repositories, so none is made: make the folder readable for bwfd, " +
			"or bring the old key back with `bwf recovery import` (the 42 words of the recovery sheet).")
	case holdsRepo:
		return errSetsNeedImport
	}
	return nil
}

// repoStats counts the snapshots of a local repository and its size on
// disk, without restic.
func repoStats(dir string) (snapshots int, size uint64) {
	if ents, err := os.ReadDir(filepath.Join(dir, "snapshots")); err == nil {
		for _, e := range ents {
			if e.Type().IsRegular() && validObjectName(e.Name()) {
				snapshots++
			}
		}
	}
	filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if fi, err := e.Info(); err == nil {
				size += uint64(fi.Size())
			}
		}
		return nil
	})
	return snapshots, size
}

func validObjectName(n string) bool {
	if len(n) != 64 {
		return false
	}
	return strings.Trim(n, "0123456789abcdef") == ""
}

// updateRun changes a set's run record in the state; errNoChange from f
// writes nothing. A set deleted meanwhile is not an error.
func (d *Daemon) updateRun(id string, f func(r *state.SetRun) error) {
	err := d.store.Update(func(s *state.State) error {
		b, ok := s.BackupSet(id)
		if !ok {
			return errNoChange
		}
		return f(&b.Run)
	})
	if err != nil && !errors.Is(err, errNoChange) {
		d.log.Warn("could not store a backup set's run state", "set_id", id, "err", err)
	}
}

// truncRunError bounds a stored message.
func truncRunError(s string) string {
	if len(s) <= state.MaxRunError {
		return s
	}
	s = s[:state.MaxRunError-3]
	for len(s) > 0 && s[len(s)-1]&0xC0 == 0x80 {
		s = s[:len(s)-1]
	}
	if len(s) > 0 && s[len(s)-1] >= 0x80 {
		s = s[:len(s)-1]
	}
	return s + "..."
}

// ---- Schedule

// nextSlot returns the first slot of schedule sc strictly after t
// (§19.9): at sc.At local time plus whole multiples of the interval for
// intervals that divide a day, or every interval/24h-th day counted from
// created's local date.
func nextSlot(sc state.Schedule, created, t time.Time) time.Time {
	loc := time.Local
	var hh, mm int
	fmt.Sscanf(sc.At, "%d:%d", &hh, &mm)
	lt := t.In(loc)
	if sc.Interval <= 24*time.Hour {
		base := time.Date(lt.Year(), lt.Month(), lt.Day(), hh, mm, 0, 0, loc)
		iv := sc.Interval
		if iv <= 0 {
			iv = 24 * time.Hour
		}
		// Step back a day so that slots before base today are found too.
		s := base.Add(-24 * time.Hour)
		for !s.After(t) {
			s = s.Add(iv)
		}
		return s
	}
	days := int(sc.Interval / (24 * time.Hour))
	cl := created.In(loc)
	day0 := time.Date(cl.Year(), cl.Month(), cl.Day(), hh, mm, 0, 0, loc)
	elapsed := int(lt.Sub(day0).Hours() / 24)
	k := 0
	if elapsed > 0 {
		k = elapsed / days
	}
	for {
		s := time.Date(cl.Year(), cl.Month(), cl.Day()+k*days, hh, mm, 0, 0, loc)
		if s.After(t) {
			return s
		}
		k++
	}
}

// withJitter adds a delay in [0, jitter) to a slot. The delay is drawn
// from the set id and the slot, not at random: spread over sets and days
// alike, but the same across restarts, so the next run that the local API
// shows does not move when bwfd restarts.
func withJitter(id string, slot time.Time, jitter time.Duration) time.Time {
	if jitter <= 0 {
		return slot
	}
	h := sha256.Sum256(fmt.Appendf(nil, "%s/%d", id, slot.Unix()))
	return slot.Add(time.Duration(binary.BigEndian.Uint64(h[:8]) % uint64(jitter)))
}

// scheduledRun is a set's next scheduled run after now (with its jitter).
// A slot that has passed but whose jittered time has not still counts.
func scheduledRun(b state.BackupSet, now time.Time) time.Time {
	j := b.Schedule.Jitter
	if j > 0 {
		if t := withJitter(b.ID, nextSlot(b.Schedule, b.CreatedAt, now.Add(-j)), j); t.After(now) {
			return t.UTC()
		}
	}
	return withJitter(b.ID, nextSlot(b.Schedule, b.CreatedAt, now), j).UTC()
}

// firstRun is when a set runs first in this process: at once if its last
// success (or, without one, its creation) is older than its interval (a
// box that was off catches up once, not once per missed slot), else at
// its next slot.
func firstRun(b state.BackupSet, now time.Time) time.Time {
	base := latest(b.Run.LastSuccessAt, b.CreatedAt)
	if now.Sub(base) >= b.Schedule.Interval {
		return now
	}
	return scheduledRun(b, now)
}

func schedKey(b state.BackupSet) string {
	return fmt.Sprintf("%d/%s/%d", b.Schedule.Interval, b.Schedule.At, b.Schedule.Jitter)
}

// wakeRunner makes the scheduler look at the sets again.
func (d *Daemon) wakeRunner() {
	select {
	case d.runner.wake <- struct{}{}:
	default:
	}
}

// runnerLoop starts each set's scheduled runs, and forgets the live state
// of deleted sets.
func (d *Daemon) runnerLoop(ctx context.Context) {
	d.probeRestic(ctx)
	for {
		now := d.now()
		wait := time.Minute
		st := d.store.Get()
		var due, deviceDue []string
		r := d.runner
		r.mu.Lock()
		keep := map[string]bool{}
		for _, b := range st.Sets {
			keep[b.ID] = true
			l := r.sets[b.ID]
			if l == nil {
				l = &setLive{state: localapi.RunIdle, mirrors: map[string]*mirrorLive{}}
				r.sets[b.ID] = l
			}
			if k := schedKey(b); l.next.IsZero() || l.schedKey != k {
				l.next, l.schedKey = firstRun(b, now), k
			}
			if b.Paused || b.FetchNeeded || l.state != localapi.RunIdle {
				continue
			}
			// A device set is backed up by its device (contracts §24.8.2),
			// which triggers its retention and checks at the end of a
			// session. One without a device (revoked, or adopted and not
			// reattached) keeps them on the set's schedule (§24.8.4).
			if b.IsDeviceSet() && b.DeviceID != "" {
				continue
			}
			if !now.Before(l.next) {
				l.state = localapi.RunWaiting
				if b.IsDeviceSet() {
					deviceDue = append(deviceDue, b.ID)
				} else {
					due = append(due, b.ID)
				}
				continue
			}
			wait = min(wait, l.next.Sub(now))
		}
		for id, l := range r.sets {
			if !keep[id] && l.state == localapi.RunIdle {
				delete(r.sets, id)
			}
		}
		r.mu.Unlock()
		for _, id := range due {
			if !d.spawn(func() { d.runSet(ctx, id) }) {
				return
			}
		}
		for _, id := range deviceDue {
			if !d.spawn(func() { d.maintainDeviceSet(ctx, id) }) {
				return
			}
		}
		t := time.NewTimer(max(wait, time.Second))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case <-r.wake:
			t.Stop()
		}
	}
}

// handleRunSet is POST /v1/sets/{ref}/run: a backup of the set now (also
// of a paused set: the user asks for it). 409 while one runs or waits, or
// when restic is not available (the set's run state says why).
func (d *Daemon) handleRunSet(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req struct{}
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	st := d.store.Get()
	b, err := findSet(st, r.PathValue("ref"))
	if err != nil {
		return nil, err
	}
	id, label := b.ID, b.Label
	if b.IsDeviceSet() {
		name := label
		if dv, ok := st.DeviceByID(b.DeviceID); ok {
			name = dv.Name
		}
		return nil, conflict("this set is backed up by " + name + "; start a backup on that client")
	}
	if b.FetchNeeded {
		return nil, conflict(fmt.Sprintf("bring the copy home first: bwf set fetch %s --from FRIEND", label))
	}
	if _, err := d.resticFor(r.Context()); err != nil {
		return nil, conflict("restic is not available: " + err.Error())
	}
	l := d.live(id)
	d.runner.mu.Lock()
	if l.state != localapi.RunIdle {
		d.runner.mu.Unlock()
		return nil, conflict(fmt.Sprintf("a backup of %q is already running or waiting to run", label))
	}
	l.state = localapi.RunWaiting
	d.runner.mu.Unlock()
	if !d.spawn(func() { d.runSet(d.runCtx, id) }) {
		d.setLiveState(l, localapi.RunIdle, "")
		return nil, conflict("bwfd is stopping")
	}
	st = d.store.Get()
	nb, ok := st.BackupSet(id)
	if !ok {
		return nil, notFound("the backup set was deleted")
	}
	return d.setView(st, *nb), nil
}

// setBusyRetry is how often a backup waiting for its set (held by a
// restore) tries again.
const setBusyRetry = time.Second

// runSet runs one backup of a set and, after a success, its maintenance
// (retention, checks) and the mirror rounds. The caller has set the live
// state to waiting.
func (d *Daemon) runSet(ctx context.Context, id string) {
	l := d.live(id)
	defer func() {
		st := d.store.Get()
		d.runner.mu.Lock()
		l.state, l.operation = localapi.RunIdle, ""
		if b, ok := st.BackupSet(id); ok {
			l.next = scheduledRun(*b, d.now())
			l.schedKey = schedKey(*b)
		}
		d.runner.mu.Unlock()
		d.wakeRunner()
	}()
	r, err := d.resticFor(ctx)
	if err != nil {
		return // the set's view shows "unavailable" and why
	}
	// One backup at a time per box, and one restic per repository. The
	// box's backup slot is never held while waiting for the set: a local
	// restore holds the set for as long as it runs (hours, maybe), and the
	// other sets' backups must not wait behind it. So: take the slot, try
	// the set, else give the slot back and try again a little later.
	for {
		select {
		case d.runner.backupSem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		if l.op.TryLock() {
			break
		}
		<-d.runner.backupSem
		select {
		case <-ctx.Done():
			return
		case <-time.After(setBusyRetry):
		}
	}
	backupDone := false
	releaseBackup := func() {
		if !backupDone {
			backupDone = true
			<-d.runner.backupSem
		}
	}
	defer releaseBackup()
	defer l.op.Unlock()

	st := d.store.Get()
	b, ok := st.BackupSet(id)
	if !ok || b.FetchNeeded {
		return // fetch_needed: no backup before the copy is home (§22.5.6)
	}
	set := *b
	d.setLiveState(l, localapi.RunRunning, "backup")
	started := d.now().UTC()
	d.updateRun(id, func(r *state.SetRun) error { r.LastRunAt = started; return nil })

	res, err := d.backupSet(ctx, r, st, set)
	if err != nil {
		msg := err.Error()
		if ctx.Err() != nil {
			msg = "the backup was interrupted: bwfd stopped while it ran"
		}
		d.updateRun(id, func(r *state.SetRun) error { r.LastError = truncRunError(msg); return nil })
		d.log.Warn("backup failed", "set_id", id, "label", set.Label, "err", msg)
		d.event(evBackup, "", "", "Backup of %q failed: %s", set.Label, msg)
		d.wakeAlertCheck()
		return
	}
	snaps, size := repoStats(d.setLocalRepo(id))
	ended := d.now().UTC()
	d.noteBackupSpeed(res.DataAdded, ended.Sub(started))
	warning := backupWarning(res)
	d.updateRun(id, func(r *state.SetRun) error {
		r.LastSuccessAt, r.LastError, r.Snapshots, r.SizeBytes = ended, "", snaps, size
		r.Warning, r.MissingSources = truncRunError(warning), slices.Clone(res.Missing)
		return nil
	})
	d.log.Info("backup done", "set_id", id, "label", set.Label, "snapshot", shortID(res.SnapshotID),
		"files_new", res.FilesNew, "bytes_added", res.DataAdded, "partial", res.Partial, "missing_sources", len(res.Missing))
	if warning != "" {
		d.event(evBackup, "", "", "Backup of %q done with warnings (snapshot %s): %s", set.Label, shortID(res.SnapshotID), warning)
	} else {
		d.event(evBackup, "", "", "Backup of %q done (snapshot %s, %d new files).", set.Label, shortID(res.SnapshotID), res.FilesNew)
	}
	d.wakeAlertCheck()
	if !pruneDue(set, d.now()) {
		d.wakeMirrors(id) // else maintain wakes them after the retention
	}
	releaseBackup()

	d.maintain(ctx, r, l, id)
}

// backupWarning is the warning a successful backup leaves (contracts
// §19.9.1): files restic could not read (exit 3), sources that did not
// exist (restic skips them and exits 0). "" if neither.
func backupWarning(res restic.BackupResult) string {
	var parts []string
	if len(res.Missing) > 0 {
		parts = append(parts, fmt.Sprintf("these sources did not exist and are not in the snapshot: %s.", strings.Join(res.Missing, ", ")))
	}
	if res.Partial || res.Warnings > 0 {
		w := fmt.Sprintf("restic could not read %d source files; they are not in the snapshot", res.Warnings)
		if res.FirstWarning != "" {
			w += " (first: " + res.FirstWarning + ")"
		}
		parts = append(parts, w+".")
	}
	return strings.Join(parts, " ")
}

// The data directory marker (contracts §19.9.1). bwfd keeps this file in
// its data directory and every backup passes --exclude-if-present for it,
// so restic leaves the directory out however a source reaches it: through
// a symbolic link, or by another spelling of the path, which the
// --exclude of the data directory's path would not match. The directory
// holds the household key and every partner's data, and must never be in
// a snapshot.
const (
	dataMarkerName   = ".bwf-data-directory"
	dataMarkerHeader = "bwf data directory: never backed up"
)

// writeDataMarker writes the marker file if it is not there as it should
// be.
func (d *Daemon) writeDataMarker() error {
	p := filepath.Join(d.cfg.DataDir, dataMarkerName)
	want := dataMarkerHeader + "\nbwfd keeps this file so that backups leave this directory out. Do not remove it.\n"
	if b, err := os.ReadFile(p); err == nil && string(b) == want {
		return nil
	}
	if err := os.WriteFile(p, []byte(want), 0o600); err != nil {
		return fmt.Errorf("cannot write %s, which keeps the data directory out of backups: %w", p, err)
	}
	return nil
}

// dataExcludes are the --exclude patterns of the data directory: its path
// as configured (absolute) and, if different, with symbolic links
// resolved, each with restic's pattern characters escaped.
func (d *Daemon) dataExcludes() []string {
	out := []string{restic.EscapePattern(d.cfg.DataDir)}
	if real, err := filepath.EvalSymlinks(d.cfg.DataDir); err == nil && real != d.cfg.DataDir {
		out = append(out, restic.EscapePattern(real))
	}
	return out
}

// checkSourcesNow looks at a set's sources just before a backup: one that
// does not exist is returned (restic would skip it and say so only on its
// standard error); one that is now a symbolic link fails the run, since
// restic would save the link and none of the files behind it.
func checkSourcesNow(sources []string) (missing []string, err error) {
	for _, p := range sources {
		fi, err := os.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			missing = append(missing, p)
		case err != nil:
			// restic will report it.
		case fi.Mode()&fs.ModeSymlink != 0:
			real, _ := filepath.EvalSymlinks(p)
			return nil, fmt.Errorf("the source %s is now a symbolic link (to %s): restic would save only the link, not the files; change the set's sources to the real path", p, real)
		}
	}
	return missing, nil
}

// backupSet runs restic backup for set b (after creating the repository
// if needed, and removing stale locks a killed restic left).
func (d *Daemon) backupSet(ctx context.Context, r *restic.Restic, st *state.State, b state.BackupSet) (restic.BackupResult, error) {
	repo, err := d.setRepo(st, b.ID)
	if err != nil {
		return restic.BackupResult{}, err
	}
	missing, err := checkSourcesNow(b.Sources)
	if err != nil {
		return restic.BackupResult{}, err
	}
	if err := d.writeDataMarker(); err != nil {
		return restic.BackupResult{}, err
	}
	if err := d.ensureRepo(ctx, r, repo); err != nil {
		return restic.BackupResult{}, err
	}
	// A restic killed in the middle of an operation (a crash, a power
	// cut) leaves its lock; plain unlock removes only stale locks.
	if err := r.Unlock(ctx, repo); err != nil && ctx.Err() == nil {
		d.log.Debug("restic unlock failed", "set_id", b.ID, "err", err)
	}
	excludes := append(d.dataExcludes(), b.Excludes...)
	res, err := r.Backup(ctx, repo, restic.BackupOptions{
		Host:             snapshotHost,
		Tags:             []string{tagSet, labelTag(b.Label)},
		ExcludeIfPresent: []string{dataMarkerName + ":" + dataMarkerHeader},
		Excludes:         excludes,
		Sources:          b.Sources,
		Progress:         d.setProgress(b.ID),
	})
	// restic's own "does not exist, skipping" lines and the check above
	// name the same paths; keep each once, in the sources' order.
	res.Missing = mergeMissing(b.Sources, missing, res.Missing)
	return res, err
}

// setProgress is the Progress callback of set id's backup: it stores the
// progress in the set's live view while the backup runs (contracts
// §28.5.4).
func (d *Daemon) setProgress(id string) func(restic.BackupProgress) {
	l := d.live(id)
	return progressRecorder(d.now, func(p localapi.RunProgress) {
		d.runner.mu.Lock()
		if l.state == localapi.RunRunning && l.operation == "backup" {
			l.progress = &p
		}
		d.runner.mu.Unlock()
	})
}

// mergeMissing returns the sources found missing by either list, once
// each, in the sources' order.
func mergeMissing(sources, a, b []string) []string {
	var out []string
	for _, p := range sources {
		if slices.Contains(a, p) || slices.Contains(b, p) {
			out = append(out, p)
		}
	}
	return out
}

// Maintenance intervals (§19.9, provisional).
const (
	checkEvery     = 7 * 24 * time.Hour
	readCheckEvery = 30 * 24 * time.Hour
	readCheckShare = "5%"
)

// pruneLockWait is how long retention waits for running mirror rounds of
// the set to end (a variable for tests).
var pruneLockWait = 2 * time.Minute

// tryLockFor takes rw's write lock, trying for at most wait. Unlike Lock it
// never blocks new readers while it waits.
func tryLockFor(ctx context.Context, rw *sync.RWMutex, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		if rw.TryLock() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// pruneDue: the retention runs after the first success of a local day
// other than the set's creation day.
func pruneDue(set state.BackupSet, now time.Time) bool {
	y1, m1, d1 := latest(set.Run.LastPruneAt, set.CreatedAt).In(time.Local).Date()
	y2, m2, d2 := now.In(time.Local).Date()
	return time.Date(y1, m1, d1, 0, 0, 0, 0, time.UTC).Before(time.Date(y2, m2, d2, 0, 0, 0, 0, time.UTC))
}

// prune applies the set's retention (restic forget --prune).
func (d *Daemon) prune(ctx context.Context, r *restic.Restic, l *setLive, set state.BackupSet, repo restic.Repo) {
	id := set.ID
	if set.IsDeviceSet() {
		// Never restic's own policy on a device set: it goes by the times
		// the device wrote (deviceRetention plans over arrival times).
		return
	}
	d.setLiveState(l, localapi.RunRunning, "forget")
	// No mirror round may list files while prune deletes them. A round
	// can last days (a first copy over a home uplink), so this waits a
	// little and otherwise leaves the retention to the next backup,
	// rather than holding the set (and, through a pending writer, the
	// other friends' rounds) behind it.
	if !tryLockFor(ctx, &l.rw, pruneLockWait) {
		if ctx.Err() != nil {
			return
		}
		d.log.Info("retention postponed: a copy to a friend is running", "set_id", id, "label", set.Label)
		first := false
		at := d.now().UTC()
		d.updateRun(id, func(r *state.SetRun) error {
			if !r.PrunePostponedAt.IsZero() {
				return errNoChange
			}
			r.PrunePostponedAt, first = at, true
			return nil
		})
		if first {
			d.event(evBackup, "", "", "The retention of %q was postponed: a copy to a friend is running. It runs after a later backup; until then the local repository keeps its old snapshots.", set.Label)
		}
		return
	}
	err := r.ForgetPrune(ctx, repo, restic.Retention{
		KeepDaily: set.Retention.KeepDaily, KeepWeekly: set.Retention.KeepWeekly,
		KeepMonthly: set.Retention.KeepMonthly, KeepYearly: set.Retention.KeepYearly,
	})
	l.rw.Unlock()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		d.log.Warn("restic forget --prune failed", "set_id", id, "label", set.Label, "err", err)
		d.event(evBackup, "", "", "Applying the retention of %q failed: %s", set.Label, err)
		return
	}
	snaps, size := repoStats(d.setLocalRepo(id))
	at := d.now().UTC()
	d.updateRun(id, func(r *state.SetRun) error {
		r.LastPruneAt, r.Snapshots, r.SizeBytes, r.PrunePostponedAt = at, snaps, size, time.Time{}
		return nil
	})
	d.log.Info("retention applied", "set_id", id, "label", set.Label, "snapshots", snaps)
}

// maintain runs, after a successful backup, the retention (the first
// success of each local day; a set's first day counts from its creation)
// and the periodic checks. The caller holds l.op.
func (d *Daemon) maintain(ctx context.Context, r *restic.Restic, l *setLive, id string) {
	st := d.store.Get()
	b, ok := st.BackupSet(id)
	if !ok {
		return
	}
	set := *b
	repo, err := d.setRepo(st, id)
	if err != nil {
		return
	}
	now := d.now()
	if pruneDue(set, now) {
		d.prune(ctx, r, l, set, repo)
		if ctx.Err() != nil {
			return
		}
		// runSet left the post-backup mirror rounds to now, so that they
		// do not hold the lock prune needs (§19.9.1).
		d.wakeMirrors(id)
	}
	d.runChecks(ctx, r, l, set, repo)
}

// checksDue reports whether a set's periodic check or read check is due.
func checksDue(set state.BackupSet, now time.Time) bool {
	return now.Sub(latest(set.Run.LastCheckAt, set.CreatedAt)) >= checkEvery ||
		now.Sub(latest(set.Run.LastReadCheckAt, set.CreatedAt)) >= readCheckEvery
}

// runChecks runs the periodic checks that are due. The caller holds l.op.
func (d *Daemon) runChecks(ctx context.Context, r *restic.Restic, l *setLive, set state.BackupSet, repo restic.Repo) {
	id := set.ID
	now := d.now()
	for _, c := range []struct {
		subset string
		last   time.Time
		every  time.Duration
	}{{"", set.Run.LastCheckAt, checkEvery}, {readCheckShare, set.Run.LastReadCheckAt, readCheckEvery}} {
		if now.Sub(latest(c.last, set.CreatedAt)) < c.every {
			continue
		}
		d.setLiveState(l, localapi.RunRunning, "check")
		err := r.Check(ctx, repo, c.subset)
		if ctx.Err() != nil {
			return
		}
		what := "restic check"
		if c.subset != "" {
			what += " --read-data-subset=" + c.subset
		}
		read := c.subset != ""
		if err != nil {
			// Kept in the run record (check_failed: a warning on the set
			// and an alert) until the same check runs clean; LastCheckAt
			// does not move, so the check runs again after the next
			// backup.
			msg := truncRunError(err.Error())
			d.log.Warn(what+" failed", "set_id", id, "label", set.Label, "err", err)
			d.event(evBackup, "", "", "%s of %q found a problem: %s", what, set.Label, err)
			d.updateRun(id, func(r *state.SetRun) error {
				if read {
					r.ReadCheckError = msg
				} else {
					r.CheckError = msg
				}
				return nil
			})
			d.wakeAlertCheck()
			continue
		}
		at := d.now().UTC()
		cleared := false
		d.updateRun(id, func(r *state.SetRun) error {
			if read {
				r.LastReadCheckAt, cleared, r.ReadCheckError = at, r.ReadCheckError != "", ""
			} else {
				r.LastCheckAt, cleared, r.CheckError = at, r.CheckError != "", ""
			}
			return nil
		})
		if cleared {
			d.event(evBackup, "", "", "%s of %q found no problem this time.", what, set.Label)
			d.wakeAlertCheck()
		}
	}
}

// runView is the run part of a set's local API view.
func (d *Daemon) runView(b state.BackupSet) localapi.SetRun {
	v := localapi.SetRun{
		State:     localapi.RunIdle,
		LastRunAt: b.Run.LastRunAt, LastSuccessAt: b.Run.LastSuccessAt, LastError: b.Run.LastError,
		Snapshots: b.Run.Snapshots, SizeBytes: b.Run.SizeBytes,
		LastPruneAt: b.Run.LastPruneAt, LastCheckAt: b.Run.LastCheckAt, LastReadCheckAt: b.Run.LastReadCheckAt,
		LocalCorrupt: b.Run.LocalCorrupt, Warning: b.Run.Warning,
		CheckError: b.Run.CheckError, ReadCheckError: b.Run.ReadCheckError, PrunePostponedAt: b.Run.PrunePostponedAt,
	}
	if d.runner == nil {
		return v
	}
	d.runner.mu.Lock()
	if l := d.runner.sets[b.ID]; l != nil {
		v.State, v.Operation = l.state, l.operation
		if l.state == localapi.RunRunning && l.operation == "backup" && l.progress != nil {
			p := *l.progress
			v.Progress = &p
		}
		if l.state == localapi.RunIdle && !b.Paused {
			v.NextRunAt = l.next
		}
	}
	// Not scheduled yet (just created, or bwfd just started; a mirror or
	// a restore may have made the live state first): the scheduler will
	// pick the same time.
	if v.State == localapi.RunIdle && v.NextRunAt.IsZero() && !b.Paused &&
		d.now().Sub(latest(b.Run.LastSuccessAt, b.CreatedAt)) < b.Schedule.Interval {
		v.NextRunAt = scheduledRun(b, d.now())
	}
	d.runner.mu.Unlock()
	if v.State == localapi.RunIdle && b.Paused {
		v.State = localapi.RunPaused
	}
	if rs, probed := d.resticStatus(); probed && !rs.Available && v.State != localapi.RunRunning {
		v.State, v.LastError, v.NextRunAt = localapi.RunUnavailable, rs.Error, time.Time{}
	}
	return v
}
