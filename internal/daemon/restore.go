package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/backupwithfriends/bwf/internal/browse"
	"github.com/backupwithfriends/bwf/internal/household"
	"github.com/backupwithfriends/bwf/internal/localapi"
	"github.com/backupwithfriends/bwf/internal/restic"
	"github.com/backupwithfriends/bwf/internal/restoreplan"
	"github.com/backupwithfriends/bwf/internal/state"
)

// Restore and household recovery (contracts §19.12).
//
// Reads from a friend go through the pairing's forwarder
// (rest:http://<forwarder>/sets/<id>/) with restic's --no-lock: they
// write nothing on the friend's box, not even a lock file, so they also
// work on a friend whose quota is full, and the copy stays exactly as it
// was. They also use --no-cache: the copy has the local repository's id
// (its config is copied byte for byte), so with the shared cache restic
// would answer from the local cache, and a restore test from a friend
// would not test the friend's copy. Reads from the local repository hold
// the set's op lock (one restic per repository).

// maxRestoreJobs bounds the finished restore jobs kept in memory.
const maxRestoreJobs = 20

// trimFinished drops the oldest finished jobs of jobs (oldest first) until
// at most max are left. A running job is never dropped, however many
// newer ones there are: its status and its cancel are looked up by id in
// this list, and so is the rule that one job at a time reads from a
// source (a long restore from a slow friend outlasts many short ones).
func trimFinished[T any](jobs []*T, max int, running func(*T) bool) []*T {
	over := len(jobs) - max
	if over <= 0 {
		return jobs
	}
	return slices.DeleteFunc(jobs, func(j *T) bool {
		if over > 0 && !running(j) {
			over--
			return true
		}
		return false
	})
}

func restoreRunning(j *localapi.RestoreJob) bool { return j.State == localapi.RestoreRunning }

// restoreState holds the restore jobs (in memory only).
type restoreState struct {
	mu   sync.Mutex
	jobs []*localapi.RestoreJob // oldest first
	// cancel stops a running job, by job id.
	cancel map[string]context.CancelFunc
	// staged lists the staging folders in use (restore_layout.go); its
	// path is set when bwfd starts.
	staged stagingJournal
}

// running returns the running job reading from the same place (the local
// repository, or one friend), if any: one restore at a time per source,
// so that a slow friend never holds up a local restore.
func (r *restoreState) running(from string) *localapi.RestoreJob {
	for _, j := range r.jobs {
		if j.State == localapi.RestoreRunning && j.From == from {
			return j
		}
	}
	return nil
}

// friendRepo returns the restic repository of set id on pairing p's box,
// through the forwarder, read-only, with the derived password. It fails
// when the friend is not connected.
func (d *Daemon) friendRepo(st *state.State, p *state.Pairing, id string) (restic.Repo, error) {
	key, err := householdKey(st)
	if err != nil {
		return restic.Repo{}, conflict("this server has no household key: " + err.Error())
	}
	return d.friendRepoWith(p, id, key)
}

// friendRepoWith is friendRepo with a given household key (recovery
// import tries the key the sheet spells before it is stored): read-only
// (--no-lock), uncached (--no-cache), with the local key's id as a hint
// when this box has the set's local repository.
func (d *Daemon) friendRepoWith(p *state.Pairing, id string, key household.Key) (restic.Repo, error) {
	m := d.managerFor(p.ID)
	if m == nil || !m.storageReady() {
		return restic.Repo{}, conflict(fmt.Sprintf("%s is not connected now; try again when it is", partnerName(*p)))
	}
	ap, ferr := m.forwarderState()
	if !ap.IsValid() {
		if ferr == "" {
			ferr = "the forwarder is not listening"
		}
		return restic.Repo{}, conflict(fmt.Sprintf("cannot reach %s: %s", partnerName(*p), ferr))
	}
	pw, err := household.SetPassword(key, id)
	if err != nil {
		return restic.Repo{}, err
	}
	// In a system install the forwarder needs its token: in the URL,
	// which then goes to restic in its environment, never in argv, where
	// another account could read it (contracts §35.4).
	return restic.Repo{
		URL: setRepoURL(repoURLToken(ap, m.fwdToken), id), Password: pw,
		NoLock: true, NoCache: true, KeyHint: d.localKeyID(id),
		URLInEnv: m.fwdToken != "",
	}, nil
}

// localKeyID is the id of the key file of set id's local repository, if
// it has exactly one (bwf makes one). The mirror copies it to friends, so
// restic opens the copy with that key first instead of trying whatever
// key files the friend serves.
func (d *Daemon) localKeyID(id string) string {
	ents, err := os.ReadDir(filepath.Join(d.setLocalRepo(id), "keys"))
	if err != nil {
		return ""
	}
	var keys []string
	for _, e := range ents {
		if e.Type().IsRegular() && validObjectName(e.Name()) {
			keys = append(keys, e.Name())
		}
	}
	if len(keys) != 1 {
		return ""
	}
	return keys[0]
}

// friendSnapshotWarning compares a friend's snapshot list with the newest
// snapshot this box last copied there: missing from the list means the
// friend lost it, withholds it, or serves it damaged (restic ignores a
// snapshot file it cannot load and still succeeds). "" when all is well
// or nothing is known.
func friendSnapshotWarning(b *state.BackupSet, p *state.Pairing, snaps []restic.Snapshot) string {
	rec, ok := b.Run.FindMirror(p.ID)
	if !ok || rec.NewestSnapshot == "" {
		return ""
	}
	for _, s := range snaps {
		if s.ID == rec.NewestSnapshot {
			return ""
		}
	}
	return fmt.Sprintf("The newest snapshot this server copied to %s (%s, %s) is not in its copy: that copy lost it, or holds it damaged. Older snapshots there may be all it has.",
		partnerName(*p), shortID(rec.NewestSnapshot), rec.NewestSnapshotAt.UTC().Format("2006-01-02 15:04 MST"))
}

// fromRef resolves the "from" of a snapshot list or restore: "" or
// "local", or a partner reference that is one of the set's destinations
// (or that reports holding the set).
func fromRef(st *state.State, b *state.BackupSet, from string) (*state.Pairing, error) {
	if from == "" || strings.EqualFold(from, "local") {
		return nil, nil
	}
	p, err := findPartner(st, from)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.status == http.StatusNotFound {
			return nil, badRequest("from: " + ae.msg + ` (use "local" or a friend)`)
		}
		return nil, err
	}
	return p, nil
}

// handleSnapshots is GET /v1/sets/{ref}/snapshots?from=local|<partner>.
func (d *Daemon) handleSnapshots(_ http.ResponseWriter, r *http.Request) (any, error) {
	st := d.store.Get()
	b, err := findSet(st, r.PathValue("ref"))
	if err != nil {
		return nil, err
	}
	p, err := fromRef(st, b, r.URL.Query().Get("from"))
	if err != nil {
		return nil, err
	}
	rr, err := d.resticFor(r.Context())
	if err != nil {
		return nil, conflict("restic is not available: " + err.Error())
	}
	ctx, cancel := context.WithTimeout(r.Context(), resticTimeout)
	defer cancel()
	out := localapi.SnapshotList{From: "local", Snapshots: []localapi.SnapshotInfo{}, Warnings: []string{}}
	var snaps []restic.Snapshot
	var warnings []string
	if p == nil {
		repo, err := d.setRepo(st, b.ID)
		if err != nil {
			return nil, conflict("this server has no household key: " + err.Error())
		}
		if _, err := os.Stat(filepath.Join(repo.URL, "config")); err != nil {
			return out, nil // no backup yet
		}
		repo.NoLock = true
		l := d.live(b.ID)
		if !l.op.TryLock() {
			return nil, conflict("the set is busy (a backup, retention or check is running); try again when it has ended")
		}
		snaps, warnings, err = rr.SnapshotsWithWarnings(ctx, repo)
		l.op.Unlock()
		if err != nil {
			return nil, conflict(err.Error())
		}
	} else {
		out.From = partnerName(*p)
		repo, err := d.friendRepo(st, p, b.ID)
		if err != nil {
			return nil, err
		}
		if snaps, warnings, err = rr.SnapshotsWithWarnings(ctx, repo); err != nil {
			return nil, conflict(fmt.Sprintf("reading the copy on %s: %v", out.From, err))
		}
		if w := friendSnapshotWarning(b, p, snaps); w != "" {
			warnings = append(warnings, w)
		}
	}
	out.Warnings = append(out.Warnings, warnings...)
	device := p == nil && b.IsDeviceSet()
	dir := filepath.Join(d.setLocalRepo(b.ID), "snapshots")
	for _, s := range snaps {
		info := localapi.SnapshotInfo{
			ID: s.ID, Time: s.Time, Paths: nonNilStrings(s.Paths), TagsLabel: labelFromTags(s.Tags),
		}
		if device {
			// The arrival time and whether retention counts it (§24.10).
			if fi, err := os.Stat(filepath.Join(dir, s.ID)); err == nil {
				ok := d.consistentArrival(s.Time, fi.ModTime())
				info.ArrivedAt, info.Consistent = fi.ModTime().UTC(), &ok
			}
		}
		out.Snapshots = append(out.Snapshots, info)
	}
	return out, nil
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// checkTarget checks a restore target (§19.12): absolute, not existing
// or an empty directory, and not inside the data directory.
func (d *Daemon) checkTarget(target string, force bool) (string, error) {
	if target == "" {
		return "", badRequest("target: give the directory to restore into")
	}
	if !filepath.IsAbs(target) {
		return "", badRequest("target: must be an absolute path")
	}
	target = filepath.Clean(target)
	data, err := filepath.Abs(d.cfg.DataDir)
	if err != nil {
		return "", err
	}
	datas := []string{data}
	if real, err := filepath.EvalSymlinks(data); err == nil && real != data {
		datas = append(datas, real)
	}
	// Resolve the longest existing ancestor, so a symlink cannot lead
	// into the data directory.
	resolved := target
	for dir, rest := target, ""; ; {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			resolved = filepath.Join(real, rest)
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
	for _, t := range []string{target, resolved} {
		for _, data := range datas {
			if t == data || strings.HasPrefix(t, data+string(filepath.Separator)) {
				return "", badRequest("target: must not be inside bwf's data directory")
			}
		}
	}
	if !force {
		if err := d.checkMounted(resolved); err != nil {
			return "", err
		}
	}
	fi, err := os.Stat(target)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return target, nil
	case err != nil:
		return "", badRequest("target: " + err.Error())
	case !fi.IsDir():
		return "", badRequest("target: exists and is not a directory")
	}
	ents, err := os.ReadDir(target)
	if err != nil {
		return "", badRequest("target: " + err.Error())
	}
	if len(ents) > 0 {
		return "", badRequest("target: the directory is not empty; restore into a new or empty directory")
	}
	return target, nil
}

// checkMounted refuses, in a container, a restore target that is not on a
// bind mount or a volume: the files would land in the container's own
// layer and vanish when it is recreated (contracts §32.8).
func (d *Daemon) checkMounted(resolved string) error {
	not, mounted := browse.NotMounted(d.placeEnv(), resolved)
	if !not {
		return nil
	}
	msg := "target: " + resolved + " is inside this container but not on a folder mounted into it, so the restored files would be lost when the container is recreated."
	if len(mounted) > 0 {
		msg += " Restore into one of the mounted folders: " + strings.Join(mounted, ", ") + "."
	} else {
		msg += " No writable folder is mounted into it; add one when you start the container (for example -v /path/on/the/host:/restore) and restore into that."
	}
	msg += " To restore here anyway, confirm it (bwf restore --force, or tick \"I understand\" in the web page)."
	return &apiError{http.StatusConflict, localapi.CodeNotMounted, msg}
}

// validSnapshotRef: "latest" or a (short or full) snapshot id.
func validSnapshotRef(s string) bool {
	if s == "latest" {
		return true
	}
	return len(s) >= 8 && len(s) <= 64 && strings.Trim(s, "0123456789abcdef") == ""
}

// handleRestore is POST /v1/sets/{ref}/restore: it starts a restore job
// (one at a time per box).
func (d *Daemon) handleRestore(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req localapi.RestoreRequest
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	st := d.store.Get()
	b, err := findSet(st, r.PathValue("ref"))
	if err != nil {
		return nil, err
	}
	p, err := fromRef(st, b, req.From)
	if err != nil {
		return nil, err
	}
	if req.Snapshot == "" {
		req.Snapshot = "latest"
	}
	if !validSnapshotRef(req.Snapshot) {
		return nil, badRequest(`snapshot: give "latest" or a snapshot id`)
	}
	if req.Target != "" && !filepath.IsAbs(req.Target) {
		return nil, badRequest("target: must be an absolute path")
	}
	target := req.Target
	if target != "" {
		target = filepath.Clean(target)
	}
	rr, err := d.resticFor(r.Context())
	if err != nil {
		return nil, conflict("restic is not available: " + err.Error())
	}
	var repo restic.Repo
	from := "local"
	if p == nil {
		if repo, err = d.setRepo(st, b.ID); err != nil {
			return nil, conflict("this server has no household key: " + err.Error())
		}
		if _, err := os.Stat(filepath.Join(repo.URL, "config")); err != nil {
			return nil, conflict(fmt.Sprintf("%q has no local backup yet", b.Label))
		}
	} else {
		from = partnerName(*p)
		if repo, err = d.friendRepo(st, p, b.ID); err != nil {
			return nil, err
		}
	}
	// Pin the snapshot (a backup may finish while the folders restore)
	// and lay the restore out from the folders it holds.
	// A local listing reads without a lock (as GET .../snapshots does), so
	// that a running backup or retention does not refuse it; the restore
	// itself still waits for the set.
	lr := repo
	if p == nil {
		lr.NoLock = true
	}
	c, cc := context.WithTimeout(r.Context(), resticTimeout)
	snaps, err := rr.Snapshots(c, lr)
	cc()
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
	if !req.Plan {
		plan = restoreplan.Restored(plan)
	}
	if req.Plan {
		return localapi.RestoreJob{SetID: b.ID, From: from, Snapshot: snap.ID, Target: target,
			Folders: jobFolders(plan, true), State: localapi.RestorePlanned}, nil
	}
	id, err := state.NewID()
	if err != nil {
		return nil, err
	}
	job := &localapi.RestoreJob{
		ID: id, SetID: b.ID, From: from, Snapshot: req.Snapshot, Target: target, Folders: jobFolders(plan, false),
		State: localapi.RestoreRunning, StartedAt: d.now().UTC(),
	}
	ctx, cancel := context.WithCancel(d.runCtx)
	d.restores.mu.Lock()
	if j := d.restores.running(from); j != nil {
		d.restores.mu.Unlock()
		cancel()
		return nil, conflict("a restore from " + from + " is already running (" + j.ID + "); one at a time from each source (bwf restore --cancel " + j.ID + " stops it)")
	}
	if d.restores.cancel == nil {
		d.restores.cancel = map[string]context.CancelFunc{}
	}
	d.restores.cancel[id] = cancel
	d.restores.jobs = trimFinished(append(d.restores.jobs, job), maxRestoreJobs, restoreRunning)
	out := *job
	d.restores.mu.Unlock()

	run := func(ctx context.Context, snapshot, target string, includes []string) ([]string, error) {
		return rr.RestoreWithWarnings(ctx, repo, snapshot, target, includes)
	}
	label, setID, local := b.Label, b.ID, p == nil
	bset, pair := *b, p
	d.log.Info("restore started", "set_id", setID, "label", label, "from", from, "snapshot", snap.ID, "into", restorePlaces(plan))
	d.event(evRestore, "", "", "Restoring %q (snapshot %s) from %s into %s.", label, snap.ShortID, from, restorePlaces(plan))
	started := d.spawn(func() {
		defer cancel()
		var err error
		var warnings []string
		if local {
			l := d.live(setID)
			l.op.Lock()
			warnings, err = runPlan(ctx, run, id, snap.ID, plan, &d.restores.staged)
			l.op.Unlock()
		} else {
			// "latest" on a friend is the newest snapshot it serves: say
			// so when that is not the newest this box copied there.
			if req.Snapshot == "latest" {
				c, cc := context.WithTimeout(ctx, resticTimeout)
				if snaps, err := rr.Snapshots(c, repo); err == nil {
					if w := friendSnapshotWarning(&bset, pair, snaps); w != "" {
						warnings = append(warnings, w)
					}
				}
				cc()
			}
			var rw []string
			rw, err = runPlan(ctx, run, id, snap.ID, plan, &d.restores.staged)
			warnings = append(warnings, rw...)
		}
		files, bytes := restoreTotals(plan)
		d.restores.mu.Lock()
		delete(d.restores.cancel, id)
		job.EndedAt, job.Files, job.Bytes, job.Warnings = d.now().UTC(), files, bytes, warnings
		if err != nil {
			job.State, job.Error = localapi.RestoreFailed, err.Error()
			if d.runCtx.Err() != nil {
				job.Error = "interrupted: bwfd stopped"
			} else if ctx.Err() != nil {
				job.Error = "cancelled; the files restored so far stay in the target"
			}
		} else {
			job.State = localapi.RestoreDone
		}
		d.restores.mu.Unlock()
		for _, w := range warnings {
			d.log.Warn("restore warning", "set_id", setID, "from", from, "warning", w)
		}
		if err != nil {
			d.log.Warn("restore failed", "set_id", setID, "label", label, "from", from, "err", err)
			d.event(evRestore, "", "", "Restoring %q from %s failed: %v", label, from, err)
			return
		}
		d.log.Info("restore done", "set_id", setID, "label", label, "from", from, "files", files, "bytes", bytes)
		d.event(evRestore, "", "", "Restored %q from %s into %s (%d files).", label, from, restorePlaces(plan), files)
	})
	if !started {
		d.restores.mu.Lock()
		delete(d.restores.cancel, id)
		job.State, job.Error, job.EndedAt = localapi.RestoreFailed, "bwfd is stopping", d.now().UTC()
		d.restores.mu.Unlock()
		cancel()
		return nil, conflict("bwfd is stopping")
	}
	return out, nil
}

// handleCancelRestore is POST /v1/restores/{id}/cancel: it stops a running
// restore (restic gets SIGINT); the files restored so far stay. A job that
// has ended is returned as it is.
func (d *Daemon) handleCancelRestore(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req struct{}
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	d.restores.mu.Lock()
	var job *localapi.RestoreJob
	for _, j := range d.restores.jobs {
		if j.ID == id {
			job = j
		}
	}
	if job == nil {
		d.restores.mu.Unlock()
		return nil, notFound("no restore job " + id)
	}
	cancel := d.restores.cancel[id]
	out := *job
	d.restores.mu.Unlock()
	if cancel != nil {
		cancel()
		d.log.Info("restore cancelled", "job", id, "set_id", out.SetID)
	}
	return out, nil
}

// treeSize counts the regular files under dir and their bytes.
func treeSize(dir string) (files, bytes int64) {
	filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if fi, err := e.Info(); err == nil {
				files++
				bytes += fi.Size()
			}
		}
		return nil
	})
	return files, bytes
}

// handleListRestores is GET /v1/restores: the restore jobs bwfd keeps in
// memory (at most maxRestoreJobs), newest first.
func (d *Daemon) handleListRestores(_ http.ResponseWriter, _ *http.Request) (any, error) {
	d.restores.mu.Lock()
	defer d.restores.mu.Unlock()
	out := localapi.RestoreList{Restores: make([]localapi.RestoreJob, 0, len(d.restores.jobs))}
	for i := len(d.restores.jobs) - 1; i >= 0; i-- {
		out.Restores = append(out.Restores, *d.restores.jobs[i])
	}
	return out, nil
}

// handleRestoreStatus is GET /v1/restores/{id}.
func (d *Daemon) handleRestoreStatus(_ http.ResponseWriter, r *http.Request) (any, error) {
	id := r.PathValue("id")
	d.restores.mu.Lock()
	defer d.restores.mu.Unlock()
	for _, j := range d.restores.jobs {
		if j.ID == id {
			return *j, nil
		}
	}
	return nil, notFound("no restore job " + id)
}

// ---- Household recovery

// handleRecoveryImport is POST /v1/recovery/import: the household key
// from the 42 words of the recovery sheet. 409 if the box has a key or a
// set; 400 with the positions and rows of a wrong sheet (never words).
func (d *Daemon) handleRecoveryImport(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req localapi.RecoveryImportRequest
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	st := d.store.Get()
	if !st.Recovery.HouseholdKey.IsZero() {
		return nil, conflict("this server already has a household key; it is never replaced")
	}
	if len(st.Sets) > 0 {
		return nil, conflict("this server already has backup sets; a household key can only be imported before any set exists")
	}
	key, miscopied, err := household.ParseSheet(req.Words)
	var notice string
	if err != nil {
		var se *household.SheetError
		if !errors.As(err, &se) || !se.FinalMismatch || len(se.Unknown) > 0 || len(se.BadRows) > 0 || key.IsZero() {
			return nil, badRequest(err.Error())
		}
		// Every row checks but the final words do not: most likely word
		// 41 or 42 was copied wrong. Try the key on a friend's copy.
		ok, terr := d.tryKey(r.Context(), st, key)
		if !ok {
			msg := err.Error()
			if terr != nil {
				msg += " (" + terr.Error() + ")"
			}
			return nil, badRequest(msg)
		}
		notice = fmt.Sprintf("The key opens your backups on a friend's server, so it is right: word %d or %d of your sheet was copied wrong. Print a new sheet with bwf recovery show.",
			household.SheetWords-1, household.SheetWords)
	} else if len(miscopied) > 0 {
		pos := make([]string, len(miscopied))
		for i, p := range miscopied {
			pos[i] = fmt.Sprint(p)
		}
		notice = fmt.Sprintf("The key is right, but the check word at position %s of your sheet was copied wrong. Print a new sheet with bwf recovery show.", strings.Join(pos, ", "))
	}
	now := d.now().UTC()
	err = d.store.Update(func(s *state.State) error {
		if !s.Recovery.HouseholdKey.IsZero() || len(s.Sets) > 0 {
			return conflict("this server got a household key or a backup set meanwhile")
		}
		s.Recovery = state.Recovery{HouseholdKey: key.Secret(), CreatedAt: now, SheetConfirmedAt: now}
		return nil
	})
	if err != nil {
		return nil, err
	}
	d.log.Info("household key imported from the recovery sheet")
	d.event(evRecovery, "", "", "The household key was imported from the recovery sheet.")
	d.kickLifecycles() // register the recovery identity (§22.4.2)
	out := recoveryStatus(d.store.Get())
	out.Miscopied, out.Notice = miscopied, notice
	return out, nil
}

// tryKey tests a key against the set repositories partners report for
// this box: true if restic opens one of them with the derived password.
func (d *Daemon) tryKey(ctx context.Context, st *state.State, key household.Key) (bool, error) {
	rr, err := d.resticFor(ctx)
	if err != nil {
		return false, errors.New("restic is not available to test the key")
	}
	var lastErr error
	for i := range st.Pairings {
		p := &st.Pairings[i]
		for _, id := range d.reportedSets()[p.ID] {
			// The candidate key, not the stored one: the box has none yet.
			repo, err := d.friendRepoWith(p, id, key)
			if err != nil {
				lastErr = err
				continue
			}
			c, cancel := context.WithTimeout(ctx, resticTimeout)
			_, err = rr.Snapshots(c, repo)
			cancel()
			if err == nil {
				return true, nil
			}
			lastErr = err
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no friend holds a backup set of this server to test the key on")
	}
	return false, lastErr
}

// remoteSet reads a set on a friend: its snapshots' count and the newest
// snapshot (label from its bwf-label tag, time, paths).
func (d *Daemon) remoteSet(ctx context.Context, rr *restic.Restic, st *state.State, p *state.Pairing, id string) (localapi.RemoteSet, []string, error) {
	rs := localapi.RemoteSet{ID: id}
	repo, err := d.friendRepo(st, p, id)
	if err != nil {
		return rs, nil, err
	}
	c, cancel := context.WithTimeout(ctx, resticTimeout)
	defer cancel()
	snaps, err := rr.Snapshots(c, repo)
	if err != nil {
		if restic.IsBadPassword(err) {
			return rs, nil, errors.New("cannot be opened with this household key")
		}
		return rs, nil, err
	}
	rs.Snapshots = len(snaps)
	sort.SliceStable(snaps, func(i, j int) bool { return snaps[i].Time.Before(snaps[j].Time) })
	if len(snaps) == 0 {
		return rs, nil, nil
	}
	newest := snaps[len(snaps)-1]
	rs.NewestSnapshotAt = newest.Time.UTC()
	// A device set is one with any snapshot tagged bwf-device: only a
	// device's restic writes that tag, and a device writes only into its
	// own set. The newest snapshot alone must not decide: a stolen laptop
	// can write one without the tag, dated in the future, and the set
	// would be adopted as a box set, with the thief's paths as its
	// sources and restic's claimed-time retention (contracts §24.8.6).
	// The label comes from the newest tagged snapshot; a device set has
	// no sources.
	for i := len(snaps) - 1; i >= 0; i-- {
		if slices.Contains(snaps[i].Tags, deviceTag) {
			rs.Source, rs.Label = state.SetSourceDevice, labelFromTags(snaps[i].Tags)
			return rs, nil, nil
		}
	}
	rs.Source, rs.Label = state.SetSourceBox, labelFromTags(newest.Tags)
	return rs, newest.Paths, nil
}

// handleRemoteSets is GET /v1/recovery/remote-sets.
func (d *Daemon) handleRemoteSets(_ http.ResponseWriter, r *http.Request) (any, error) {
	st := d.store.Get()
	if st.Recovery.HouseholdKey.IsZero() {
		return nil, conflict("this server has no household key: import it first with bwf recovery import")
	}
	rr, err := d.resticFor(r.Context())
	if err != nil {
		return nil, conflict("restic is not available: " + err.Error())
	}
	reported := d.reportedSets()
	out := localapi.RemoteSets{Partners: []localapi.RemotePartnerSets{}}
	for i := range st.Pairings {
		p := &st.Pairings[i]
		ps := localapi.RemotePartnerSets{PartnerID: p.ID, Partner: partnerName(*p), Sets: []localapi.RemoteSet{}}
		ids, ok := reported[p.ID]
		if !ok {
			ps.Error = "no status report from " + ps.Partner + " yet (is it connected?)"
		}
		for _, id := range ids {
			if _, mine := st.BackupSet(id); mine {
				continue
			}
			rs, _, err := d.remoteSet(r.Context(), rr, st, p, id)
			if err != nil {
				rs.Error = err.Error()
			}
			ps.Sets = append(ps.Sets, rs)
		}
		out.Partners = append(out.Partners, ps)
	}
	return out, nil
}

// handleAdopt is POST /v1/recovery/adopt: a set definition rebuilt from
// a friend's copy (label and sources from its newest snapshot), paused,
// going to that friend.
func (d *Daemon) handleAdopt(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req localapi.AdoptRequest
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	if !household.ValidSetID(req.SetID) {
		return nil, badRequest("set_id: must be 32 lowercase hex characters")
	}
	st := d.store.Get()
	if st.Recovery.HouseholdKey.IsZero() {
		return nil, conflict("this server has no household key: import it first with bwf recovery import")
	}
	if _, ok := st.BackupSet(req.SetID); ok {
		return nil, conflict("this server already has a backup set with that id")
	}
	if slices.ContainsFunc(st.SetPurges, func(sp state.SetPurge) bool { return sp.SetID == req.SetID }) {
		return nil, conflict("this set is being deleted from friends' servers: cancel the deletion from friends first (bwf set purge " + req.SetID + " --cancel)")
	}
	p, err := findPartner(st, req.Partner)
	if err != nil {
		return nil, err
	}
	rr, err := d.resticFor(r.Context())
	if err != nil {
		return nil, conflict("restic is not available: " + err.Error())
	}
	rs, paths, err := d.remoteSet(r.Context(), rr, st, p, req.SetID)
	device := rs.Source == state.SetSourceDevice
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) {
			return nil, err
		}
		return nil, conflict(fmt.Sprintf("cannot read the set on %s: %v", partnerName(*p), err))
	}
	if rs.Snapshots == 0 {
		return nil, conflict(fmt.Sprintf("the set on %s has no snapshot to adopt", partnerName(*p)))
	}
	label := rs.Label
	if label == "" {
		label = "Recovered " + shortID(req.SetID)
	}
	sources := slices.Clone(paths)
	if device {
		// A laptop's set (contracts §24.8.6): no sources; a device is
		// enrolled for it later (bwf device add NAME --set REF).
		sources = []string{}
	} else if len(sources) == 0 {
		return nil, conflict("the newest snapshot names no paths")
	}
	now := d.now().UTC()
	caps := d.friendCaps()
	reported := caps.sets
	// The destinations (contracts §22.5.6): the partners named, default
	// every active friend whose last report lists the set (the source
	// friend always among them while it is active).
	var dests []string
	if len(req.Partners) > 0 {
		for _, ref := range req.Partners {
			q, err := findPartner(st, ref)
			if err != nil {
				return nil, err
			}
			if !q.Active() {
				return nil, conflict(fmt.Sprintf("the pairing with %s has ended; it cannot receive the set", partnerName(*q)))
			}
			if !slices.Contains(dests, q.ID) {
				dests = append(dests, q.ID)
			}
		}
	} else {
		for _, q := range st.Pairings {
			if q.Active() && (q.ID == p.ID || slices.Contains(reported[q.ID], req.SetID)) {
				dests = append(dests, q.ID)
			}
		}
	}
	// No local repository for the set: it must be brought home first.
	_, cerr := os.Stat(filepath.Join(d.setLocalRepo(req.SetID), "config"))
	fetchNeeded := cerr != nil
	var adopted localapi.Set
	err = d.store.Update(func(s *state.State) error {
		if _, ok := s.BackupSet(req.SetID); ok {
			return conflict("this server already has a backup set with that id")
		}
		// Box sets and device sets have their own bounds (contracts
		// §25.4); device is decided above from the friend's listing.
		if boxSets, deviceSets := s.CountSets(); !device && boxSets >= state.MaxSets {
			return conflict(fmt.Sprintf("this server already has %d backup sets, the most it allows", state.MaxSets))
		} else if device && deviceSets >= state.MaxDeviceSets {
			return conflict(deviceCeilingMessage)
		}
		lbl := label
		for n := 2; slices.ContainsFunc(s.Sets, func(o state.BackupSet) bool { return strings.EqualFold(o.Label, lbl) }); n++ {
			lbl = fmt.Sprintf("%s (%d)", label, n)
		}
		b := state.BackupSet{
			ID: req.SetID, Label: lbl, Sources: sources, Excludes: []string{},
			Destinations: []state.SetDestination{},
			Schedule:     state.Schedule{Interval: defaultSetInterval, At: "02:00", Jitter: defaultSetJitter},
			Retention:    state.DefaultRetention(),
			CreatedAt:    now,
			Paused:       true,
			AdoptedAt:    now,
			FetchNeeded:  fetchNeeded,
			Source:       state.SetSourceBox,
		}
		if device {
			// Not paused: the box never backs it up, and a device enrolled
			// for it must not find it paused.
			b.Source, b.DeviceRevokedAt, b.Paused = state.SetSourceDevice, now, false
		}
		for _, pid := range dests {
			b.Destinations = append(b.Destinations, state.SetDestination{PairingID: pid, AddedAt: now})
		}
		if err := checkPerFriendCap(s, nil, &b, caps); err != nil {
			return err
		}
		s.Sets = append(s.Sets, b)
		adopted = d.setView(s, b)
		return nil
	})
	if err != nil {
		return nil, err
	}
	d.log.Info("backup set adopted from a friend's copy", "set_id", adopted.ID, "label", adopted.Label, "partner", partnerName(*p))
	if fetchNeeded {
		d.event(evSets, "", "", "Backup set %q adopted from the copy on %s; bring the copy home (bwf set fetch), then resume it.", adopted.Label, partnerName(*p))
	} else {
		d.event(evSets, "", "", "Backup set %q adopted from the copy on %s; it is paused until you resume it.", adopted.Label, partnerName(*p))
	}
	d.wakeRunner()
	return adopted, nil
}
