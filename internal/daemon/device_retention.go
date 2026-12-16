package daemon

// Device sets on the box: retention over arrival times (contracts §24.10)
// and the device_backup_old alert (§24.15).

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/backupwithfriends/bwf/internal/alert"
	"github.com/backupwithfriends/bwf/internal/localapi"
	"github.com/backupwithfriends/bwf/internal/restic"
	"github.com/backupwithfriends/bwf/internal/retention"
	"github.com/backupwithfriends/bwf/internal/state"
)

// deviceExclusiveWait is how long retention waits for sessions to end
// before it is postponed to the next session end (§24.7.4).
var deviceExclusiveWait = 2 * time.Minute

// afterDeviceBackup runs after a session that ended with a new snapshot:
// arrival times and, when due, the planned retention (once per local day)
// and the periodic checks; then the mirror rounds and the alert
// evaluation (§24.8.3).
func (d *Daemon) afterDeviceBackup(ctx context.Context, setID string) {
	defer d.wakeAlertCheck()
	defer d.wakeMirrors(setID)
	st := d.store.Get()
	b, ok := st.BackupSet(setID)
	if !ok {
		return
	}
	set := *b
	r, err := d.resticFor(ctx)
	if err != nil {
		return
	}
	// The arrival times first, on every path: they need no lock, and
	// device_backup_old reads them (§24.15).
	d.updateArrivals(ctx, r, set)
	now := d.now()
	prune, checks := pruneDue(set, now), checksDue(set, now)
	if !prune && !checks {
		return
	}
	l := d.live(setID)
	if !l.op.TryLock() {
		return // a restore or an init holds the set: next session
	}
	defer l.op.Unlock()
	d.deviceMaintain(ctx, r, l, set, prune)
}

// maintainDeviceSet is the runner's scheduled maintenance of a device set
// without a device (revoked, or adopted and not reattached; contracts
// §24.8.4): its retention once per local day and its periodic checks,
// as afterDeviceBackup runs them for a set whose device backs it up. The
// runner has set the live state to waiting.
func (d *Daemon) maintainDeviceSet(ctx context.Context, id string) {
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
	b, ok := d.store.Get().BackupSet(id)
	if !ok || !b.IsDeviceSet() || b.DeviceID != "" || b.FetchNeeded {
		return
	}
	set := *b
	// A set whose device never made a first backup has no repository yet.
	if _, err := os.Stat(filepath.Join(d.setLocalRepo(id), "config")); err != nil {
		return
	}
	now := d.now()
	prune, checks := pruneDue(set, now), checksDue(set, now)
	if !prune && !checks {
		return
	}
	r, err := d.resticFor(ctx)
	if err != nil {
		return
	}
	if !l.op.TryLock() {
		return // a restore or a fetch holds the set: the next slot
	}
	defer l.op.Unlock()
	d.deviceMaintain(ctx, r, l, set, prune)
	if prune {
		d.wakeMirrors(id) // the retention's deletes reach friends under their holds
	}
	d.wakeAlertCheck()
}

// deviceSnap is a device snapshot with its claimed and arrival times.
type deviceSnap struct {
	id         string
	claimed    time.Time
	arrived    time.Time
	consistent bool
}

// deviceSnapshots lists a device set's snapshots with their arrival times
// (step 3) and marks the consistent ones (step 4).
func (d *Daemon) deviceSnapshots(ctx context.Context, r *restic.Restic, set state.BackupSet) ([]deviceSnap, error) {
	repo, err := d.setRepo(d.store.Get(), set.ID)
	if err != nil {
		return nil, err
	}
	repo.NoLock = true
	snaps, err := r.Snapshots(ctx, repo)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(d.setLocalRepo(set.ID), "snapshots")
	out := make([]deviceSnap, 0, len(snaps))
	for _, s := range snaps {
		fi, err := os.Stat(filepath.Join(dir, s.ID))
		if err != nil {
			continue
		}
		a := fi.ModTime()
		out = append(out, deviceSnap{id: s.ID, claimed: s.Time, arrived: a, consistent: d.consistentArrival(s.Time, a)})
	}
	return out, nil
}

// updateArrivals stores the newest consistent arrival and the count of
// excluded snapshots, and records an event when that count grows.
func (d *Daemon) updateArrivals(ctx context.Context, r *restic.Restic, set state.BackupSet) []deviceSnap {
	var snaps []deviceSnap
	if r != nil {
		var err error
		if snaps, err = d.deviceSnapshots(ctx, r, set); err != nil {
			d.log.Warn("could not list a client set's snapshots", "set_id", set.ID, "err", err)
			return nil
		}
	}
	var newest time.Time
	excluded := 0
	for _, s := range snaps {
		if s.consistent {
			if s.arrived.After(newest) {
				newest = s.arrived
			}
		} else {
			excluded++
		}
	}
	grew := false
	d.updateRun(set.ID, func(run *state.SetRun) error {
		if !newest.IsZero() {
			run.LastSnapshotArrivedAt = newest.UTC()
		}
		grew = excluded > run.TimeMismatch
		run.TimeMismatch = excluded
		return nil
	})
	if grew {
		d.event(evDevices, "", set.Label, "%d snapshots of %s carry a time that does not match when they reached the server; they are kept. Check the client's clock. If the client was stolen, revoke it.", excluded, set.Label)
	}
	return snaps
}

// deviceMaintain is §24.10 steps 1 to 7 (prune: the retention is due)
// and the periodic checks, under the exclusive operation. The caller
// holds l.op.
func (d *Daemon) deviceMaintain(ctx context.Context, r *restic.Restic, l *setLive, set state.BackupSet, prune bool) {
	// Step 1: the exclusive operation, with no session active.
	if !tryLockFor(ctx, &l.rw, deviceExclusiveWait) {
		if ctx.Err() != nil || !prune {
			return
		}
		at := d.now().UTC()
		first := false
		d.updateRun(set.ID, func(run *state.SetRun) error {
			if !run.PrunePostponedAt.IsZero() {
				return errNoChange
			}
			run.PrunePostponedAt, first = at, true
			return nil
		})
		if first {
			d.event(evDevices, "", set.Label, "The retention of %s was postponed: the client was using its backups. It runs after a later backup.", set.Label)
		}
		return
	}
	defer l.rw.Unlock()
	defer d.setLiveState(l, localapi.RunIdle, "")
	repo, err := d.setRepo(d.store.Get(), set.ID)
	if err != nil {
		return
	}
	if prune {
		d.setLiveState(l, localapi.RunRunning, "forget")
		d.deviceRetention(ctx, r, set, repo)
	}
	if ctx.Err() == nil {
		d.runChecks(ctx, r, l, set, repo)
	}
}

// deviceRetention is §24.10 steps 2 to 7. The caller holds l.op and l.rw.
func (d *Daemon) deviceRetention(ctx context.Context, r *restic.Restic, set state.BackupSet, repo restic.Repo) {
	// Step 2.
	if err := r.UnlockAll(ctx, repo); err != nil {
		d.log.Warn("restic unlock --remove-all failed on a client set", "set_id", set.ID, "err", err)
	}
	// Steps 3 and 4.
	snaps := d.updateArrivals(ctx, r, set)
	if snaps == nil {
		return
	}
	// Step 5: the buckets go by arrival time, never by the time the
	// device wrote. A claimed time is only checked for consistency: a
	// thief's snapshot back-dated within DeviceSnapshotLag is consistent,
	// and bucketed by its claimed time it would take yesterday's place
	// and push the genuine one out. By arrival it lands in today's bucket.
	// Snapshots this box wrote itself (a fetch or a merge) arrive at their
	// claimed time (backdateDeviceSnapshots), so they keep their history.
	var in []retention.Snapshot
	for _, s := range snaps {
		if s.consistent {
			in = append(in, retention.Snapshot{ID: s.id, Time: s.arrived})
		}
	}
	_, forget := retention.Plan(in, retention.Policy{Daily: set.Retention.KeepDaily, Weekly: set.Retention.KeepWeekly,
		Monthly: set.Retention.KeepMonthly, Yearly: set.Retention.KeepYearly}, time.Local)
	// Step 6. What it removes is recorded (contracts §21.8.5): a friend's
	// copy loses only that.
	if len(forget) > 0 {
		before, err := d.listForRetention(set.ID)
		if err != nil {
			d.log.Warn("client set retention skipped: listing the local repository failed", "set_id", set.ID, "err", err)
			d.event(evDevices, "", set.Label, "Applying the retention of %s failed: %s", set.Label, err)
			return
		}
		err = r.Forget(ctx, repo, forget)
		if err != nil {
			d.recordPruned(set.ID, set.Label, before)
			d.log.Warn("restic forget failed on a client set", "set_id", set.ID, "err", err)
			d.event(evDevices, "", set.Label, "Applying the retention of %s failed: %s", set.Label, err)
			return
		}
		err = r.Prune(ctx, repo)
		d.recordPruned(set.ID, set.Label, before)
		if err != nil {
			d.log.Warn("restic prune failed on a client set", "set_id", set.ID, "err", err)
			d.event(evDevices, "", set.Label, "Applying the retention of %s failed: %s", set.Label, err)
			return
		}
	}
	// Step 7.
	d.rescanDeviceOfSet(set.ID)
	snapsN, size := repoStats(d.setLocalRepo(set.ID))
	at := d.now().UTC()
	d.updateRun(set.ID, func(run *state.SetRun) error {
		run.LastPruneAt, run.Snapshots, run.SizeBytes, run.PrunePostponedAt = at, snapsN, size, time.Time{}
		return nil
	})
	d.log.Info("client set retention applied", "set_id", set.ID, "label", set.Label, "forgotten", len(forget), "snapshots", snapsN)
	if len(forget) > 0 {
		// Only when it removed something: a set without a device runs
		// its retention every day and mostly forgets nothing.
		d.event(evDevices, "", set.Label, "The retention of %s removed %d snapshots.", set.Label, len(forget))
	}
}

// deviceSetObservations replaces a device set's backup_old (and
// source_missing) by device_backup_old.
func (d *Daemon) deviceSetObservations(st *state.State, b state.BackupSet, obs []alert.Observation, now time.Time) []alert.Observation {
	out := obs[:0:0]
	for _, o := range obs {
		if o.Key.Condition == alert.BackupOld || o.Key.Condition == alert.SourceMissing {
			o.Reading, o.Message = alert.Off, ""
		}
		out = append(out, o)
	}
	o := alert.Observation{Key: alert.Key{Condition: alert.DeviceBackupOld, Repository: b.ID}, Reading: alert.Off}
	dv, ok := st.DeviceForSet(b.ID)
	if ok {
		days := st.DeviceBackupOldDaysInForce(dv)
		base := b.Run.LastSnapshotArrivedAt
		if base.IsZero() {
			base = dv.EnrolledAt
		}
		period := time.Duration(days) * d.timing.HoldDay
		if days > 0 && now.Sub(base) >= period {
			o.Reading = alert.On
			if b.Run.LastSnapshotArrivedAt.IsZero() {
				o.Message = fmt.Sprintf("%s has not made its first backup yet (added %s).", dv.Name, dv.EnrolledAt.Format("2006-01-02"))
			} else {
				seen := "never"
				if !dv.LastSeenAt.IsZero() {
					seen = dv.LastSeenAt.Format("2006-01-02")
				}
				o.Message = fmt.Sprintf("%s has not backed up to this server for %d days (last backup %s; last seen %s). %s",
					dv.Name, int(now.Sub(base)/d.timing.HoldDay), base.Format("2006-01-02"), seen, b.Run.LastError)
			}
		}
	}
	return append(out, o)
}

// clearDeviceAlert clears a set's device_backup_old in a state write (a
// revoke).
func clearDeviceAlert(s *state.State, setID, name string, now time.Time) {
	b, ok := s.BackupSet(setID)
	if !ok {
		return
	}
	_, _ = applySetAlerts(s, b, []alert.Observation{{Key: alert.Key{Condition: alert.DeviceBackupOld, Repository: setID},
		Reading: alert.Off, Message: "Resolved: " + name + " was removed from this server"}}, now)
}

// deviceTag marks a device's snapshots (§24.9.2).
const deviceTag = "bwf-device"

// snapshotNames lists the snapshot files of a repository directory.
func snapshotNames(repoDir string) map[string]bool {
	out := map[string]bool{}
	ents, _ := os.ReadDir(filepath.Join(repoDir, "snapshots"))
	for _, e := range ents {
		if e.Type().IsRegular() {
			out[e.Name()] = true
		}
	}
	return out
}

// backdateDeviceSnapshots sets the modification time of snapshot files
// this box wrote itself into a device set (a fetch or a merge; only: nil
// means all) to the snapshot's claimed time when that is earlier than now
// (§24.8.6): they did not arrive from the device here, and would
// otherwise all look new to the retention (§24.10).
func (d *Daemon) backdateDeviceSnapshots(ctx context.Context, setID string, only map[string]bool) {
	r, err := d.resticFor(ctx)
	if err != nil {
		return
	}
	repo, err := d.setRepo(d.store.Get(), setID)
	if err != nil {
		return
	}
	repo.NoLock = true
	snaps, err := r.Snapshots(ctx, repo)
	if err != nil {
		d.log.Warn("could not list a client set's snapshots to set their times", "set_id", setID, "err", err)
		return
	}
	now := d.now()
	dir := filepath.Join(d.setLocalRepo(setID), "snapshots")
	n := 0
	for _, s := range snaps {
		if (only != nil && !only[s.ID]) || !s.Time.Before(now) {
			continue
		}
		if err := os.Chtimes(filepath.Join(dir, s.ID), s.Time, s.Time); err == nil {
			n++
		}
	}
	d.log.Info("set the arrival times of fetched client snapshots", "set_id", setID, "snapshots", n)
}

// consistentArrival is §24.10 step 4: A − DeviceSnapshotLag ≤ C ≤ A +
// DeviceClockSkew for a claimed time C and an arrival time A.
func (d *Daemon) consistentArrival(claimed, arrived time.Time) bool {
	return !claimed.Before(arrived.Add(-d.timing.DeviceSnapshotLag)) && !claimed.After(arrived.Add(d.timing.DeviceClockSkew))
}
