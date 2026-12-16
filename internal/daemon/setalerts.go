package daemon

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/backupwithfriends/bwf/internal/alert"
	"github.com/backupwithfriends/bwf/internal/control"
	"github.com/backupwithfriends/bwf/internal/localapi"
	"github.com/backupwithfriends/bwf/internal/state"
)

// Alerts and warnings of M5b slice 2.
//
// A set's own conditions (backup_old, local_corrupt) belong to no
// pairing: they are kept in the set's run record (sets[].run.
// active_alerts) and their notices have no partner; the repository is
// the set id. They follow the same rule as the pairing alerts: the
// active list and the queued notices change in one state write.
//
// Scrub results (scrub_corrupt_their_data on the storing box,
// scrub_corrupt_my_data on the owner's, from the report) are pairing
// conditions per repository, like the others of §19.7. The mirror's lag
// per friend is the existing snapshot_old per (friend, set).

// mirrorsGrowNote is the informational note on every set that goes to a
// friend (§19.10): deletions are not sent until delayed deletion exists.
const mirrorsGrowNote = "The copies on friends' servers whose bwf cannot delete yet only grow: snapshots and data that this server's retention removes stay there, so they need room for that."

// friendLacksHold reports whether pairing pid's last report shows a bwf
// without the delete hold (contracts §21.7: mirrors_grow is "only for
// destinations whose friend has no hold"): copies there only grow.
// Without a report (just started, never reached) it is not known, and
// false, as for the hold_unsupported warning: the note must not claim
// that a friend's bwf "cannot delete yet" before its report says so.
func (d *Daemon) friendLacksHold(pid string) bool {
	m := d.managerFor(pid)
	if m == nil {
		return false
	}
	report, _, _ := m.reportSnapshot()
	return report != nil && report.Hold == nil
}

// setObservations evaluates a set's own conditions.
func setObservations(cfg state.AlertSettings, b state.BackupSet, now time.Time) []alert.Observation {
	old := alert.Observation{Key: alert.Key{Condition: alert.BackupOld, Repository: b.ID}, Reading: alert.Off}
	if cfg.SnapshotMaxAge > 0 && !b.Paused {
		base := b.Run.LastSuccessAt
		if base.IsZero() {
			base = b.CreatedAt
		}
		if age := now.Sub(base); age >= cfg.SnapshotMaxAge {
			old.Reading = alert.On
			if b.Run.LastSuccessAt.IsZero() {
				old.Message = fmt.Sprintf("Your backup set %q has not completed a backup in the %s since it was created.", b.Label, humanDuration(age))
			} else {
				old.Message = fmt.Sprintf("The last successful backup of your backup set %q is %s old (%s).",
					b.Label, humanDuration(age), base.UTC().Format("2006-01-02 15:04 MST"))
			}
			if b.Run.LastError != "" {
				old.Message += " The last run failed: " + b.Run.LastError
			}
		}
	}
	corrupt := alert.Observation{Key: alert.Key{Condition: alert.LocalCorrupt, Repository: b.ID}, Reading: alert.Off}
	if b.Run.LocalCorrupt > 0 {
		corrupt.Reading = alert.On
		corrupt.Message = fmt.Sprintf("%d files in the local repository of your backup set %q are damaged (their content does not match their name). They are not sent to friends. Run restic check on this set.",
			b.Run.LocalCorrupt, b.Label)
	}
	missing := alert.Observation{Key: alert.Key{Condition: alert.SourceMissing, Repository: b.ID}, Reading: alert.Off}
	if len(b.Run.MissingSources) > 0 {
		missing.Reading = alert.On
		missing.Message = fmt.Sprintf("The last backup of your backup set %q left out sources that did not exist: %s. Is a disk unmounted or a folder renamed? Until they are back (or removed from the set), new snapshots do not hold them.",
			b.Label, strings.Join(b.Run.MissingSources, ", "))
	}
	check := alert.Observation{Key: alert.Key{Condition: alert.CheckFailed, Repository: b.ID}, Reading: alert.Off}
	if msg := checkProblem(b.Run); msg != "" {
		check.Reading = alert.On
		check.Message = fmt.Sprintf("restic check of the local repository of your backup set %q found a problem: %s", b.Label, msg)
	}
	return []alert.Observation{old, corrupt, missing, check}
}

// checkProblem is a set's last check failure ("" if none).
func checkProblem(r state.SetRun) string {
	var parts []string
	if r.CheckError != "" {
		parts = append(parts, r.CheckError)
	}
	if r.ReadCheckError != "" {
		parts = append(parts, "reading the data: "+r.ReadCheckError)
	}
	return strings.Join(parts, "; ")
}

// retentionPostponedAfter is how long the retention may stay postponed
// before the set warns about it.
const retentionPostponedAfter = 24 * time.Hour

// applySetAlerts applies a set's observations to its active alerts and
// queues the notices, inside a state update; it returns the edges.
func applySetAlerts(s *state.State, b *state.BackupSet, obs []alert.Observation, now time.Time) ([]alert.Edge, error) {
	next, es := alert.Diff(activeOf(b.Run.ActiveAlerts), obs, now)
	if len(es) == 0 {
		return nil, nil
	}
	b.Run.ActiveAlerts = storedActive(next)
	dests := configuredDests(s.Settings.Alerts)
	for _, e := range es {
		if len(dests) == 0 {
			continue
		}
		id, err := state.NewID()
		if err != nil {
			return nil, err
		}
		s.AlertOutbox = append(s.AlertOutbox, state.AlertNotice{
			ID: id, Condition: e.Key.Condition, Repository: e.Key.Repository,
			State: e.State, Since: e.Since, Time: e.Time, Message: e.Message,
			Pending: slices.Clone(dests),
		})
	}
	return es, nil
}

// clearSetAlerts queues a "cleared" notice for each active alert of a set
// that is being deleted.
func clearSetAlerts(s *state.State, b *state.BackupSet, now time.Time) error {
	var obs []alert.Observation
	for _, a := range b.Run.ActiveAlerts {
		obs = append(obs, alert.Observation{Key: alert.Key{Condition: a.Condition, Repository: a.Repository}, Reading: alert.Off})
	}
	_, err := applySetAlerts(s, b, obs, now)
	return err
}

// scrubObservation: a repository's last scrub pass found damaged files.
// Unknown before a pass (nil).
func scrubObservation(cond, repo string, sc *control.ScrubStatus, msg func(n int) string) alert.Observation {
	o := alert.Observation{Key: alert.Key{Condition: cond, Repository: repo}, Reading: alert.Unknown}
	if sc == nil {
		return o
	}
	o.Reading = alert.Off
	if sc.CorruptFiles > 0 {
		o.Reading, o.Message = alert.On, msg(sc.CorruptFiles)
	}
	return o
}

// theirScrubObservations: the scrub of the partner's repositories here.
func (d *Daemon) theirScrubObservations(p state.Pairing, repos []string) []alert.Observation {
	var out []alert.Observation
	name := p.Name()
	for _, id := range repos {
		what := name + "'s repository"
		if id != defaultRepo {
			what = fmt.Sprintf("%s's backup set %s", name, shortID(id))
		}
		out = append(out, scrubObservation(alert.ScrubCorruptTheirData, id, d.scrubStatus(p.ID, id), func(n int) string {
			return fmt.Sprintf("Scrub found %d damaged files in %s on this server. They are left as they are (report only); %s is told which ones, and replaces those of a backup set with its next copy round unless the data is frozen. %s should also run restic check.",
				n, what, name, name)
		}))
	}
	return out
}

// myScrubObservation: the partner's scrub of one of our repositories, from
// its report.
func myScrubObservation(p state.Pairing, st *state.State, id string, r control.RepoStatus) alert.Observation {
	name := p.Name()
	what := "your repository"
	if b, ok := st.BackupSet(id); ok {
		what = fmt.Sprintf("the copy of your backup set %q", b.Label)
	}
	return scrubObservation(alert.ScrubCorruptMyData, id, r.Scrub, func(n int) string {
		return fmt.Sprintf("%s found %d damaged files in %s there. A backup set's copy is repaired from here by the next copy rounds (unless your data there is frozen, or %s's bwf cannot delete yet); for your own repository, run restic check on it.", name, n, what, name)
	})
}

// quotaFullFromMirror turns the pairing's quota_my_data reading on while a
// set's copy there is stopped by the friend's 507 (§19.10: "the my_data
// quota alert reports it"). The usage alone may not show it: a pack that
// does not fit can leave the usage far below the threshold.
func (d *Daemon) quotaFullFromMirror(cfg state.AlertSettings, st *state.State, p state.Pairing, obs []alert.Observation) {
	if cfg.QuotaPercent <= 0 {
		return
	}
	var full []string
	d.runner.mu.Lock()
	for _, b := range st.Sets {
		if l := d.runner.sets[b.ID]; l != nil && b.GoesTo(&p) {
			if ml := l.mirrors[p.ID]; ml != nil && ml.state == localapi.MirrorQuotaFull {
				full = append(full, fmt.Sprintf("%q", b.Label))
			}
		}
	}
	d.runner.mu.Unlock()
	if len(full) == 0 {
		return
	}
	for i := range obs {
		if obs[i].Key.Condition == alert.QuotaMyData && obs[i].Reading != alert.On {
			obs[i].Reading = alert.On
			obs[i].Message = fmt.Sprintf("Your data does not fit in the space %s offers you: the copy of %s stopped. Choose fewer folders for those sets, or stop sending them to %s. (Changing the space offered is not available yet.)",
				p.Name(), strings.Join(full, ", "), p.Name())
		}
	}
}

// damageFromMirror turns the pairing's scrub_corrupt_my_data reading on for
// each set whose last round found the friend's copy damaged (a file with
// another size, or one the spot-check found altered or missing): the same
// condition as the friend's own scrub finding damage, seen from this side.
func (d *Daemon) damageFromMirror(st *state.State, p state.Pairing, obs []alert.Observation) {
	d.runner.mu.Lock()
	damaged := map[string]int{}
	for _, b := range st.Sets {
		if l := d.runner.sets[b.ID]; l != nil && b.GoesTo(&p) {
			if ml := l.mirrors[p.ID]; ml != nil && ml.remoteDamaged > 0 {
				damaged[b.ID] = ml.remoteDamaged
			}
		}
	}
	d.runner.mu.Unlock()
	for i := range obs {
		o := &obs[i]
		n, ok := damaged[o.Key.Repository]
		if o.Key.Condition != alert.ScrubCorruptMyData || !ok || o.Reading == alert.On {
			continue
		}
		label := o.Key.Repository
		if b, ok := st.BackupSet(o.Key.Repository); ok {
			label = b.Label
		}
		o.Reading = alert.On
		o.Message = fmt.Sprintf("%d files of the copy of your backup set %q on %s are damaged (another size than here, or content that does not match). The next copy rounds repair it unless your data there is frozen or %s's bwf cannot delete yet; %s should check its disk.",
			n, label, p.Name(), p.Name(), p.Name())
	}
}

// setWarnings are a set's own warnings and notes.
func (d *Daemon) setWarnings(st *state.State, b state.BackupSet, v localapi.Set) []localapi.Warning {
	out := []localapi.Warning{}
	if v.Run.State == localapi.RunUnavailable {
		out = append(out, localapi.Warning{Code: localapi.WarnResticUnavailable, Repository: b.ID, Message: v.Run.LastError})
	}
	// LocalCorrupt, SourceMissing and CheckFailed are read from the run
	// record alone (setObservations). Until the next alert evaluation a
	// stored alert can outlive a run that cleared it, so it is shown only
	// while the run record still says so.
	for _, a := range b.Run.ActiveAlerts {
		code := ""
		switch a.Condition {
		case alert.BackupOld:
			code = localapi.WarnBackupOld
		case alert.LocalCorrupt:
			if b.Run.LocalCorrupt > 0 {
				code = localapi.WarnLocalCorrupt
			}
		case alert.SourceMissing:
			if len(b.Run.MissingSources) > 0 {
				code = localapi.WarnSourceMissing
			}
		case alert.CheckFailed:
			if checkProblem(b.Run) != "" {
				code = localapi.WarnCheckFailed
			}
		case alert.DeviceBackupOld:
			code = localapi.WarnDeviceBackupOld
		}
		if code != "" {
			out = append(out, localapi.Warning{Code: code, Repository: b.ID, Message: a.Message})
		}
	}
	if b.Run.LocalCorrupt > 0 && !slices.ContainsFunc(out, func(w localapi.Warning) bool { return w.Code == localapi.WarnLocalCorrupt }) {
		out = append(out, localapi.Warning{Code: localapi.WarnLocalCorrupt, Repository: b.ID,
			Message: fmt.Sprintf("%d files in the local repository are corrupt and are not sent to friends; run restic check.", b.Run.LocalCorrupt)})
	}
	has := func(code string) bool {
		return slices.ContainsFunc(out, func(w localapi.Warning) bool { return w.Code == code })
	}
	// The run record's own readings, also before the alert evaluation has
	// seen them.
	if len(b.Run.MissingSources) > 0 && !has(localapi.WarnSourceMissing) {
		out = append(out, localapi.Warning{Code: localapi.WarnSourceMissing, Repository: b.ID,
			Message: "These sources did not exist at the last backup and are not in its snapshot: " + strings.Join(b.Run.MissingSources, ", ") + "."})
	}
	if b.Run.Warning != "" && len(b.Run.MissingSources) == 0 {
		out = append(out, localapi.Warning{Code: localapi.WarnBackupPartial, Repository: b.ID, Message: "The last backup: " + b.Run.Warning})
	}
	if msg := checkProblem(b.Run); msg != "" && !has(localapi.WarnCheckFailed) {
		out = append(out, localapi.Warning{Code: localapi.WarnCheckFailed, Repository: b.ID, Message: "restic check found a problem: " + msg})
	}
	// Device sets (contracts §24.15).
	if b.Run.TimeMismatch > 0 {
		out = append(out, localapi.Warning{Code: localapi.WarnDeviceSnapshotTime, Repository: b.ID,
			Message: fmt.Sprintf("%d snapshots carry a time that does not match when they reached this server; they are kept and left out of the retention. Check the client's clock. If the client was stolen, revoke it.", b.Run.TimeMismatch)})
	}
	if b.IsDeviceSet() && b.DeviceID == "" && !b.DeviceRevokedAt.IsZero() {
		out = append(out, localapi.Warning{Code: localapi.WarnDeviceRevoked, Repository: b.ID,
			Message: "Its client was removed on " + b.DeviceRevokedAt.UTC().Format("2006-01-02") + "; nothing new is added."})
	}
	if t := b.Run.PrunePostponedAt; !t.IsZero() && d.now().Sub(t) >= retentionPostponedAfter {
		out = append(out, localapi.Warning{Code: localapi.WarnRetentionPostponed, Repository: b.ID,
			Message: fmt.Sprintf("The retention has been postponed since %s because copies to friends were running; the local repository keeps its old snapshots until it runs.", t.UTC().Format("2006-01-02 15:04 MST"))})
	}
	for _, dst := range v.Destinations {
		if dst.Mirror.State == localapi.MirrorSetLimit {
			out = append(out, localapi.Warning{Code: localapi.WarnSetLimitReached, Side: localapi.SideMyData, Repository: b.ID, Message: dst.Mirror.LastError})
		}
		// From the count, not the state: the state is "copying" while a
		// round runs, and the damage stays until a round finds it gone.
		if n := dst.Mirror.RemoteDamaged; n > 0 {
			msg := dst.Mirror.LastError
			if dst.Mirror.State != localapi.MirrorDamaged || msg == "" {
				msg = fmt.Sprintf("%d files of this set on %s are damaged. The next copy rounds repair them unless your data there is frozen or %s's bwf cannot delete yet; %s should check its disk.", n, dst.Partner, dst.Partner, dst.Partner)
			}
			out = append(out, localapi.Warning{Code: localapi.WarnMirrorDamaged, Side: localapi.SideMyData, Repository: b.ID, Message: msg})
		}
	}
	// Copies only grow on friends without the delete hold (§21.7); a
	// friend that holds objects the local retention did not remove is
	// warned about (§21.8.5).
	var grow []string
	for _, dst := range v.Destinations {
		if d.friendLacksHold(dst.PartnerID) {
			grow = append(grow, dst.Partner)
		}
		// Keyed on the last round's own count (a round that just
		// propagated counted the objects it deleted as extra, not as
		// unknown).
		if dst.Mirror.UnknownRemote > 0 {
			out = append(out, localapi.Warning{Code: localapi.WarnMirrorExtraObjects, Side: localapi.SideMyData, Repository: b.ID,
				Message: fmt.Sprintf("%s holds %d objects of this set that this server does not have and that its retention did not remove (files lost here, or backups made before this server was recovered). Nothing is deleted there; they are merged into the local repository first. Run a check of this set.", dst.Partner, dst.Mirror.UnknownRemote)})
		}
	}
	if len(grow) > 0 {
		out = append(out, localapi.Warning{Code: localapi.WarnMirrorsGrow, Repository: b.ID,
			Message: mirrorsGrowNote + " (on " + strings.Join(grow, ", ") + ")"})
	}
	// The lifecycle (contracts §22.3.1, §22.8): a set an unpair left
	// without a friend; fetch and merge.
	if len(v.Destinations) == 0 && !b.AllFriends {
		for _, p := range st.Pairings {
			if p.Unpair != nil && slices.Contains(p.Unpair.DroppedSets, b.ID) {
				out = append(out, localapi.Warning{Code: localapi.WarnNoOffsite, Repository: b.ID,
					Message: fmt.Sprintf("%q no longer goes to any friend: the pairing with %s has ended.", b.Label, p.Name())})
				break
			}
		}
	}
	out = append(out, d.fetchWarnings(st, b)...)
	return out
}

// boxWarnings are the box-wide warnings of GET /v1/status.
func (d *Daemon) boxWarnings(st *state.State, rs localapi.ResticStatus) []localapi.Warning {
	out := []localapi.Warning{}
	if !rs.Available && rs.Error != "" && len(st.Sets) > 0 {
		out = append(out, localapi.Warning{Code: localapi.WarnResticUnavailable, Message: "restic: " + rs.Error})
	}
	grows := false
	for _, b := range st.Sets {
		for _, p := range st.Pairings {
			if b.GoesTo(&p) && d.friendLacksHold(p.ID) {
				grows = true
			}
		}
	}
	if grows {
		out = append(out, localapi.Warning{Code: localapi.WarnMirrorsGrow, Message: mirrorsGrowNote})
	}
	// The web UI's Let's Encrypt certificate (contracts §21.12.4).
	out = append(out, d.webCertificateWarning()...)
	return out
}
