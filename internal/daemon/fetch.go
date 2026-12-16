package daemon

// Fetch and merge (contracts §22.8): an adopted set's copy on a friend is
// brought home as its local repository (fetch), then the objects every
// other friend holds and the local repository lacks are added (merge).
// Only GET requests reach the friend. Jobs live in memory (the last
// maxFetchJobs), like restore jobs.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/backupwithfriends/bwf/internal/control"
	"github.com/backupwithfriends/bwf/internal/localapi"
	"github.com/backupwithfriends/bwf/internal/mirror"
	"github.com/backupwithfriends/bwf/internal/state"
)

// maxFetchJobs bounds the jobs kept in memory.
const maxFetchJobs = 20

// fetchWorkPrefix names the work directory of a first fetch, beside the
// set's repository: repo.fetch-<pairing id>, one per friend, so that
// what one friend served never counts as present for a fetch from
// another (contracts §22.8.1).
const fetchWorkPrefix = "repo.fetch-"

// mergeStageDir is the staging clone of a merge, beside the set's
// repository (contracts §22.8.2); it exists only while a merge runs.
const mergeStageDir = "repo.merge"

// fetchState holds the fetch and merge jobs (in memory only).
type fetchState struct {
	mu     sync.Mutex
	jobs   []*localapi.FetchJob // oldest first
	cancel map[string]context.CancelFunc
	// mergeIssue is the last merge problem per set and friend: the set
	// warnings merge_config_differs (the friend left merge_pending) and
	// merge_failed (it stays there). Kept in memory: a restart retries
	// the merge, which finds the issue again.
	mergeIssue map[string]map[string]mergeIssue
	// mergeTried is when a merge from a friend was last started per set
	// and friend, so that a failing one is not retried at once.
	mergeTried map[string]map[string]time.Time
	// mergeFails counts the merges from a friend that failed in a row per
	// set and friend: each one doubles the wait before the next automatic
	// try (mergeWait), since a merge downloads before it can fail.
	mergeFails map[string]map[string]int
}

// mergeIssue is one friend's merge problem for a set.
type mergeIssue struct {
	code string // localapi.WarnMergeConfigDiffers or WarnMergeFailed
	msg  string
}

// runningFor returns the running job of set id or from friend pid.
func (f *fetchState) runningFor(id, pid string) *localapi.FetchJob {
	for _, j := range f.jobs {
		if j.State == localapi.FetchRunning && (j.SetID == id || j.From == pid) {
			return j
		}
	}
	return nil
}

// setJob returns the id of the running job of set id, if any.
func (d *Daemon) setJob(id string) string {
	d.fetches.mu.Lock()
	defer d.fetches.mu.Unlock()
	for _, j := range d.fetches.jobs {
		if j.State == localapi.FetchRunning && j.SetID == id {
			return j.ID
		}
	}
	return ""
}

// setIssue records (or with code "" clears) a merge issue.
func (d *Daemon) setIssue(id, pid, code, msg string) {
	d.fetches.mu.Lock()
	defer d.fetches.mu.Unlock()
	if d.fetches.mergeIssue == nil {
		d.fetches.mergeIssue = map[string]map[string]mergeIssue{}
	}
	if code == "" {
		delete(d.fetches.mergeIssue[id], pid)
		return
	}
	if d.fetches.mergeIssue[id] == nil {
		d.fetches.mergeIssue[id] = map[string]mergeIssue{}
	}
	d.fetches.mergeIssue[id][pid] = mergeIssue{code: code, msg: msg}
}

// handleFetch is POST /v1/sets/{ref}/fetch.
func (d *Daemon) handleFetch(_ http.ResponseWriter, r *http.Request) (any, error) {
	var req localapi.FetchRequest
	if err := decodeStrict(r, &req); err != nil {
		return nil, err
	}
	if req.From == "" {
		return nil, badRequest("from is required: the friend whose copy is brought home")
	}
	st := d.store.Get()
	b, err := findSet(st, r.PathValue("ref"))
	if err != nil {
		return nil, err
	}
	p, err := findPartner(st, req.From)
	if err != nil {
		return nil, err
	}
	kind := localapi.FetchKindFetch
	if !b.FetchNeeded {
		if !slices.Contains(b.MergePending, p.ID) {
			return nil, conflict("this set already has a local repository; bwf never overwrites one")
		}
		kind = localapi.FetchKindMerge
	}
	return d.startFetch(b.ID, p.ID, kind)
}

// startFetch checks the preconditions and starts a job.
func (d *Daemon) startFetch(id, pid, kind string) (localapi.FetchJob, error) {
	st := d.store.Get()
	b, ok := st.BackupSet(id)
	if !ok {
		return localapi.FetchJob{}, notFound("no such backup set")
	}
	p, ok := st.Pairing(pid)
	if !ok {
		return localapi.FetchJob{}, notFound("no such friend")
	}
	name, label := p.Name(), b.Label
	m := d.managerFor(pid)
	if m == nil || !m.storageReady() {
		return localapi.FetchJob{}, conflict(name + " is not connected; try again when it is")
	}
	if !slices.Contains(d.reportedSets()[pid], id) {
		return localapi.FetchJob{}, conflict(fmt.Sprintf("%s does not report a copy of %q", name, label))
	}
	if _, err := d.resticFor(d.runCtx); err != nil {
		return localapi.FetchJob{}, conflict("restic is not available: " + err.Error())
	}
	jid, err := state.NewID()
	if err != nil {
		return localapi.FetchJob{}, err
	}
	job := &localapi.FetchJob{ID: jid, SetID: id, From: pid, Kind: kind, State: localapi.FetchRunning, StartedAt: d.now().UTC()}
	ctx, cancel := context.WithCancel(d.runCtx)
	d.fetches.mu.Lock()
	if j := d.fetches.runningFor(id, pid); j != nil {
		d.fetches.mu.Unlock()
		cancel()
		return localapi.FetchJob{}, conflict("a fetch or merge of this set, or from " + name + ", is already running (" + j.ID + ")")
	}
	if d.fetches.cancel == nil {
		d.fetches.cancel = map[string]context.CancelFunc{}
	}
	if d.fetches.mergeTried == nil {
		d.fetches.mergeTried = map[string]map[string]time.Time{}
	}
	if d.fetches.mergeTried[id] == nil {
		d.fetches.mergeTried[id] = map[string]time.Time{}
	}
	d.fetches.mergeTried[id][pid] = time.Now()
	d.fetches.cancel[jid] = cancel
	d.fetches.jobs = append(d.fetches.jobs, job)
	if n := len(d.fetches.jobs) - maxFetchJobs; n > 0 {
		d.fetches.jobs = slices.Delete(d.fetches.jobs, 0, n)
	}
	out := *job
	d.fetches.mu.Unlock()
	d.log.Info("fetch started", "set_id", id, "label", label, "from", name, "kind", kind)
	if kind == localapi.FetchKindFetch {
		d.event(evFetch, pid, name, "Bringing backup set %q home from %s.", label, name)
	} else {
		d.event(evFetch, pid, name, "Merging %s's copy of %q into the local repository.", name, label)
	}
	started := d.spawn(func() {
		defer cancel()
		var err error
		if kind == localapi.FetchKindFetch {
			err = d.runFetch(ctx, m, job)
		} else {
			err = d.runMerge(ctx, m, job)
		}
		d.fetches.mu.Lock()
		delete(d.fetches.cancel, jid)
		job.EndedAt = d.now().UTC()
		if err != nil {
			job.State, job.Error = localapi.FetchFailed, err.Error()
			switch {
			case d.runCtx.Err() != nil:
				job.Error = "interrupted: bwfd stopped; a later fetch resumes"
			case ctx.Err() != nil:
				job.Error = "cancelled; what was downloaded so far stays and a later fetch resumes"
			}
		} else {
			job.State = localapi.FetchDone
		}
		if kind == localapi.FetchKindMerge {
			if d.fetches.mergeFails == nil {
				d.fetches.mergeFails = map[string]map[string]int{}
			}
			switch {
			case err == nil:
				delete(d.fetches.mergeFails[id], pid)
			case ctx.Err() == nil:
				// Not a cancel or a stop: the friend's copy, or reaching it.
				if d.fetches.mergeFails[id] == nil {
					d.fetches.mergeFails[id] = map[string]int{}
				}
				d.fetches.mergeFails[id][pid]++
			}
		}
		msg := job.Error
		d.fetches.mu.Unlock()
		if err != nil {
			d.log.Warn("fetch failed", "set_id", id, "label", label, "from", name, "kind", kind, "err", err)
			d.event(evFetch, pid, name, "Bringing %q from %s failed: %s", label, name, msg)
		}
		d.wakeMirrors(id)
	})
	if !started {
		d.fetches.mu.Lock()
		delete(d.fetches.cancel, jid)
		job.State, job.Error, job.EndedAt = localapi.FetchFailed, "bwfd is stopping", d.now().UTC()
		d.fetches.mu.Unlock()
		cancel()
		return localapi.FetchJob{}, conflict("bwfd is stopping")
	}
	return out, nil
}

// progress records a job's counters.
func (d *Daemon) fetchProgress(job *localapi.FetchJob, res mirror.FetchResult) {
	d.fetches.mu.Lock()
	job.Files, job.Bytes, job.Damaged = res.Files, res.Bytes, res.Damaged
	d.fetches.mu.Unlock()
}

// fetchConfig is the mirror.FetchConfig of a job from manager m.
func (d *Daemon) fetchConfig(m *manager, job *localapi.FetchJob, dir string, client *http.Client) mirror.FetchConfig {
	return mirror.FetchConfig{
		Dir: dir, RemoteURL: m.mirrorBase(job.SetID), Client: client,
		Progress: func(files, bytes int64) {
			d.fetches.mu.Lock()
			job.Files, job.Bytes = files, bytes
			d.fetches.mu.Unlock()
		},
	}
}

// damagedError is the message of a copy with damaged objects.
func damagedError(name string, n int64) error {
	return fmt.Errorf("the copy on %s has %d damaged objects; bring it home from another friend, or ask %s to scrub it", name, n, name)
}

// runFetch is a first fetch (contracts §22.8.1).
func (d *Daemon) runFetch(ctx context.Context, m *manager, job *localapi.FetchJob) error {
	id := job.SetID
	l := d.live(id)
	l.op.Lock()
	defer l.op.Unlock()
	st := d.store.Get()
	b, ok := st.BackupSet(id)
	if !ok || !b.FetchNeeded {
		return errors.New("the set no longer needs a fetch")
	}
	p, ok := st.Pairing(job.From)
	if !ok {
		return errors.New("the friend was removed")
	}
	name, label := p.Name(), b.Label
	repoDir := d.setLocalRepo(id)
	work := filepath.Join(filepath.Dir(repoDir), fetchWorkPrefix+job.From)
	rr, err := d.resticFor(ctx)
	if err != nil {
		return fmt.Errorf("restic is not available: %w", err)
	}
	repo, err := d.setRepo(st, id)
	if err != nil {
		return err
	}
	// The repository directory must hold nothing: bwf never overwrites a
	// repository. An empty one is removed (rename needs the name free).
	if ents, err := os.ReadDir(repoDir); err == nil {
		if len(ents) > 0 {
			if _, cerr := os.Stat(filepath.Join(repoDir, "config")); cerr == nil {
				// An earlier fetch renamed its work directory into place
				// and stopped before it recorded that (a crash): the
				// repository is finished if it passes restic check.
				if err := rr.Check(ctx, repo, ""); err != nil {
					return fmt.Errorf("%s holds a repository that does not pass restic check; bwf never overwrites a repository: %w", repoDir, err)
				}
				return d.fetchDone(job, repoDir, name, label)
			}
			return fmt.Errorf("%s is not empty; bwf never overwrites a repository", repoDir)
		}
		if err := os.Remove(repoDir); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(work), 0o700); err != nil {
		return err
	}
	client, tr := m.mirrorClient()
	defer tr.CloseIdleConnections()
	cfg := d.fetchConfig(m, job, work, client)
	res, err := mirror.Fetch(ctx, cfg)
	d.fetchProgress(job, res)
	switch {
	case errors.Is(err, mirror.ErrDamaged):
		return damagedError(name, res.Damaged)
	case errors.Is(err, mirror.ErrConfigDiffers):
		// The friend's copy was started again since the work directory
		// was made: start over.
		os.RemoveAll(work)
		return fmt.Errorf("%s's copy changed since the fetch started; start the fetch again", name)
	case err != nil:
		return err
	}
	// restic check (no --read-data) with the set's password, on the work
	// directory, before it becomes the repository.
	wr := repo
	wr.URL = work
	if err := rr.Check(ctx, wr, ""); err != nil {
		// Hash-named objects that are not restic's pass the hash check;
		// what is there cannot be trusted for a resume: start over.
		os.RemoveAll(work)
		return fmt.Errorf("restic check of the copy fetched from %s failed (what was downloaded is removed; a fetch from "+
			"another friend, or a scrub on %s, may help): %w", name, name, err)
	}
	l.rw.Lock()
	// A prune log left by an earlier repository of this set says nothing
	// about the copy that now becomes the repository (§21.8.5).
	if rerr := d.prunedLog(id).Remove(); rerr != nil {
		l.rw.Unlock()
		return fmt.Errorf("remove the old prune log: %w", rerr)
	}
	err = os.Rename(work, repoDir)
	l.rw.Unlock()
	if err != nil {
		return err
	}
	return d.fetchDone(job, repoDir, name, label)
}

// fetchDone records a finished first fetch of job's set, whose repository
// is now repoDir, and removes the other friends' work directories.
func (d *Daemon) fetchDone(job *localapi.FetchJob, repoDir, name, label string) error {
	id := job.SetID
	if others, err := filepath.Glob(filepath.Join(filepath.Dir(repoDir), fetchWorkPrefix+"*")); err == nil {
		for _, o := range others {
			os.RemoveAll(o)
		}
	}
	files, bytes := treeSize(repoDir)
	if b, ok := d.store.Get().BackupSet(id); ok && b.IsDeviceSet() {
		// Every snapshot came from the friend's copy (§24.8.6).
		d.backdateDeviceSnapshots(d.runCtx, id, nil)
	}
	now := d.now().UTC()
	err := d.store.Update(func(s *state.State) error {
		sb, ok := s.BackupSet(id)
		if !ok {
			return errNoChange
		}
		sb.FetchNeeded, sb.FetchedAt, sb.FetchedFrom = false, now, job.From
		sb.MergePending = nil
		for _, q := range s.Pairings {
			if q.ID != job.From && sb.GoesTo(&q) {
				sb.MergePending = append(sb.MergePending, q.ID)
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, errNoChange) {
		return err
	}
	d.log.Info("fetch done", "set_id", id, "label", label, "from", name, "files", files, "bytes", bytes)
	d.event(evFetch, job.From, name, "Backup set %q was brought home from %s (%s, %d objects). Resume it to continue its backups.",
		label, name, localapi.FormatQuota(uint64(bytes)), files)
	d.wakeRunner()
	return nil
}

// runMerge merges a friend's copy into the local repository (contracts
// §22.8.2), under the set's exclusive lock.
func (d *Daemon) runMerge(ctx context.Context, m *manager, job *localapi.FetchJob) error {
	id, pid := job.SetID, job.From
	l := d.live(id)
	l.op.Lock()
	defer l.op.Unlock()
	l.rw.Lock()
	defer l.rw.Unlock()
	st := d.store.Get()
	b, ok := st.BackupSet(id)
	if !ok || !slices.Contains(b.MergePending, pid) {
		return errors.New("the copy no longer needs a merge")
	}
	p, ok := st.Pairing(pid)
	if !ok {
		return errors.New("the friend was removed")
	}
	name, label := p.Name(), b.Label
	rr, err := d.resticFor(ctx)
	if err != nil {
		return fmt.Errorf("restic is not available: %w", err)
	}
	repo, err := d.setRepo(st, id)
	if err != nil {
		return err
	}
	client, tr := m.mirrorClient()
	defer tr.CloseIdleConnections()
	local := d.setLocalRepo(id)
	fc := d.fetchConfig(m, job, local, client)
	before := snapshotNames(local)
	// What the local retention removed stays on the friend until a round
	// deletes it there (§21.8.5): merging it back would undo the retention.
	pruned, err := d.prunedLog(id).Load()
	if err != nil {
		err = fmt.Errorf("the set's prune log could not be read: %w", err)
		d.setIssue(id, pid, localapi.WarnMergeFailed, fmt.Sprintf("Merging %s's copy of %q failed: %v.", name, label, err))
		return err
	}
	// The friend's objects go into a hard-linked clone of the local
	// repository first; restic check runs on the clone; only then do the
	// new objects move into the local repository (contracts §22.8.2).
	res, err := mirror.Merge(ctx, mirror.MergeConfig{
		Dir: local, Stage: filepath.Join(filepath.Dir(local), mergeStageDir),
		RemoteURL: fc.RemoteURL, Client: client, Progress: fc.Progress,
		Skip: pruned.Has,
		Verify: func(ctx context.Context, dir string) error {
			r := repo
			r.URL = dir
			return rr.Check(ctx, r, "")
		},
	})
	d.fetchProgress(job, res)
	leave := false
	switch {
	case errors.Is(err, mirror.ErrConfigDiffers):
		leave = true
		msg := fmt.Sprintf("%s's copy of %q has a different repository config (it was started again), so it was not merged; "+
			"bwf does not delete anything there.", name, label)
		d.setIssue(id, pid, localapi.WarnMergeConfigDiffers, msg)
		d.event(evFetch, pid, name, "%s", msg)
	case errors.Is(err, mirror.ErrDamaged):
		err = damagedError(name, res.Damaged)
		d.setIssue(id, pid, localapi.WarnMergeFailed, fmt.Sprintf("Merging %s's copy of %q failed: %v.", name, label, err))
		return err
	case errors.Is(err, mirror.ErrVerify):
		err = fmt.Errorf("the copy on %s did not pass restic check together with the local repository (a pack it names is missing, "+
			"or an object is not restic's), so nothing of it was added: %w", name, err)
		d.setIssue(id, pid, localapi.WarnMergeFailed, fmt.Sprintf("Merging %s's copy of %q failed: %v.", name, label, err))
		return err
	case err != nil:
		d.setIssue(id, pid, localapi.WarnMergeFailed, fmt.Sprintf("Merging %s's copy of %q failed: %v.", name, label, err))
		return err
	default:
		leave = true
		d.setIssue(id, pid, "", "")
	}
	if leave {
		uerr := d.store.Update(func(s *state.State) error {
			sb, ok := s.BackupSet(id)
			if !ok || !slices.Contains(sb.MergePending, pid) {
				return errNoChange
			}
			sb.MergePending = slices.DeleteFunc(sb.MergePending, func(x string) bool { return x == pid })
			return nil
		})
		if uerr != nil && !errors.Is(uerr, errNoChange) {
			return uerr
		}
	}
	if err != nil {
		return err
	}
	if b.IsDeviceSet() {
		// Only the snapshots the merge added (§24.8.6).
		added := map[string]bool{}
		for n := range snapshotNames(local) {
			if !before[n] {
				added[n] = true
			}
		}
		d.backdateDeviceSnapshots(ctx, id, added)
	}
	d.log.Info("merge done", "set_id", id, "label", label, "from", name, "files", res.Files, "snapshots", res.Snapshots)
	d.event(evFetch, pid, name, "Merged %d newer snapshots from %s's copy of %q.", res.Snapshots, name, label)
	return nil
}

// mergeRetry is how long a failed automatic merge waits before it is
// tried again the first time.
func (d *Daemon) mergeRetry() time.Duration { return max(d.timing.MirrorInterval, time.Minute) }

// mergeRetryMax bounds the wait between automatic tries of a merge that
// keeps failing.
const mergeRetryMax = 6 * time.Hour

// mergeWait is how long an automatic merge waits after its last try: the
// retry time, doubled for every failure in a row after the first, at most
// mergeRetryMax (a merge that fails on the friend's copy downloads that
// copy's new objects again on every try).
func mergeWait(retry time.Duration, fails int) time.Duration {
	w := retry
	for i := 1; i < fails && w < mergeRetryMax; i++ {
		w *= 2
	}
	return min(w, max(retry, mergeRetryMax))
}

// autoMerge starts the merges waiting for the friend of manager m
// (contracts §22.8.2: as soon as it is connected and its report lists
// the set; no click).
func (d *Daemon) autoMerge(m *manager) {
	st := d.store.Get()
	report, _, _ := m.reportSnapshot()
	if report == nil || !m.storageReady() {
		return
	}
	for _, b := range st.Sets {
		if b.FetchNeeded || !slices.Contains(b.MergePending, m.id) {
			continue
		}
		if !slices.ContainsFunc(report.Repositories, func(r control.RepoStatus) bool { return r.ID == b.ID }) {
			continue
		}
		d.fetches.mu.Lock()
		tried := d.fetches.mergeTried[b.ID][m.id]
		fails := d.fetches.mergeFails[b.ID][m.id]
		busy := d.fetches.runningFor(b.ID, m.id) != nil
		d.fetches.mu.Unlock()
		if busy || (!tried.IsZero() && time.Since(tried) < mergeWait(d.mergeRetry(), fails)) {
			continue
		}
		if _, err := d.startFetch(b.ID, m.id, localapi.FetchKindMerge); err != nil {
			d.log.Debug("automatic merge not started", "set_id", b.ID, "partner", m.partnerName(), "err", err)
		}
	}
}

// handleFetchStatus is GET /v1/fetches/{id}.
func (d *Daemon) handleFetchStatus(_ http.ResponseWriter, r *http.Request) (any, error) {
	id := r.PathValue("id")
	d.fetches.mu.Lock()
	defer d.fetches.mu.Unlock()
	for _, j := range d.fetches.jobs {
		if j.ID == id {
			return *j, nil
		}
	}
	return nil, notFound("no fetch job " + id)
}

// handleCancelFetch is POST /v1/fetches/{id}/cancel: a running job stops;
// what it downloaded stays (a later fetch resumes). An ended job is
// returned as it is.
func (d *Daemon) handleCancelFetch(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := emptyBody(r); err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	d.fetches.mu.Lock()
	var job *localapi.FetchJob
	for _, j := range d.fetches.jobs {
		if j.ID == id {
			job = j
		}
	}
	if job == nil {
		d.fetches.mu.Unlock()
		return nil, notFound("no fetch job " + id)
	}
	cancel := d.fetches.cancel[id]
	out := *job
	d.fetches.mu.Unlock()
	if cancel != nil {
		cancel()
		d.log.Info("fetch cancelled", "job", id, "set_id", out.SetID)
	}
	return out, nil
}

// fetchWarnings are a set's §22.8 warnings.
func (d *Daemon) fetchWarnings(st *state.State, b state.BackupSet) []localapi.Warning {
	var out []localapi.Warning
	name := func(pid string) string {
		if p, ok := st.Pairing(pid); ok {
			return p.Name()
		}
		return pid
	}
	if b.FetchNeeded {
		var from string
		for _, pid := range d.reportedSetHolders(st, b.ID) {
			from = name(pid)
			break
		}
		msg := fmt.Sprintf("%q has no local repository on this server yet: bring the copy home first", b.Label)
		if from != "" {
			msg += fmt.Sprintf(" (bwf set fetch %s --from %s)", b.Label, from)
		}
		out = append(out, localapi.Warning{Code: localapi.WarnFetchNeeded, Repository: b.ID, Message: msg + "."})
	}
	for _, pid := range b.MergePending {
		out = append(out, localapi.Warning{Code: localapi.WarnMergePending, Side: localapi.SideMyData, Repository: b.ID,
			Message: fmt.Sprintf("%q still has to merge the copy on %s before it deletes anything there.", b.Label, name(pid))})
	}
	d.fetches.mu.Lock()
	issues := d.fetches.mergeIssue[b.ID]
	pids := make([]string, 0, len(issues))
	for pid := range issues {
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	for _, pid := range pids {
		is := issues[pid]
		if is.code == localapi.WarnMergeFailed && !slices.Contains(b.MergePending, pid) {
			continue
		}
		out = append(out, localapi.Warning{Code: is.code, Side: localapi.SideMyData, Repository: b.ID, Message: is.msg})
	}
	d.fetches.mu.Unlock()
	return out
}

// reportedSetHolders are the pairings whose last report lists set id, in
// pairing order.
func (d *Daemon) reportedSetHolders(st *state.State, id string) []string {
	var out []string
	reported := d.reportedSets()
	for _, p := range st.Pairings {
		if slices.Contains(reported[p.ID], id) {
			out = append(out, p.ID)
		}
	}
	return out
}
