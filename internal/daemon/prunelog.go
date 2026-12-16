package daemon

// The prune log (contracts §21.8.5): what each retention removed from a
// set's local repository. A mirror round deletes on a friend only what
// the log names; everything else the friend holds beyond the local
// repository is merged home instead (§22.8.2).

import (
	"path/filepath"
	"slices"
	"time"

	"github.com/backupwithfriends/bwf/internal/mirror"
	"github.com/backupwithfriends/bwf/internal/prunelog"
)

// prunedLog is the prune log of set id: <data>/sets/<id>/pruned.log.
func (d *Daemon) prunedLog(id string) *prunelog.Log {
	return prunelog.Open(filepath.Join(d.cfg.DataDir, SetsDir, id))
}

// listForRetention lists set id's local repository just before a
// retention, under the set's exclusive lock.
func (d *Daemon) listForRetention(id string) (map[string]struct{}, error) {
	return mirror.LocalObjects(d.setLocalRepo(id))
}

// recordPruned writes what a retention removed from set id's local
// repository to its prune log: the objects of before (listForRetention)
// that are gone now. The caller still holds the set's exclusive lock, so
// only the retention's restic can have removed them. It runs whatever
// restic answered and also while bwfd stops: what a forget or a prune
// removed before it failed is removed all the same, and a friend may
// delete it only if the log says so.
//
// If the log cannot be written the removed objects stay on the friends as
// objects this server did not remove: nothing is lost, the next round
// merges them back and a later retention removes them again.
func (d *Daemon) recordPruned(id, label string, before map[string]struct{}) {
	after, err := mirror.LocalObjects(d.setLocalRepo(id))
	if err != nil {
		d.log.Warn("the retention's removals were not recorded: listing the local repository failed", "set_id", id, "label", label, "err", err)
		return
	}
	var removed []string
	for n := range before {
		if _, ok := after[n]; !ok {
			removed = append(removed, n)
		}
	}
	slices.Sort(removed)
	log := d.prunedLog(id)
	// Real time, like a round's last_propagated_at, which the compaction
	// below compares it with.
	at := time.Now().UTC()
	if err := log.Append(at, removed); err != nil {
		d.log.Warn("the retention's removals were not recorded", "set_id", id, "label", label, "objects", len(removed), "err", err)
		return
	}
	// Forget what every friend this set goes to has finished deleting: a
	// round that finished its delete stages (last_propagated_at) held the
	// set's shared lock and read the log, so it saw every batch written
	// before it.
	st := d.store.Get()
	b, ok := st.BackupSet(id)
	if !ok {
		return
	}
	oldest, any := at, false
	for _, p := range st.Pairings {
		if !b.GoesTo(&p) {
			continue
		}
		rec, _ := b.Run.FindMirror(p.ID)
		if !any || rec.LastPropagatedAt.Before(oldest) {
			oldest, any = rec.LastPropagatedAt, true
		}
	}
	if oldest.IsZero() {
		return // a friend that has never finished a propagation
	}
	if n, err := log.Compact(oldest); err != nil {
		d.log.Warn("compacting the prune log failed", "set_id", id, "label", label, "err", err)
	} else if n > 0 {
		d.log.Debug("prune log compacted", "set_id", id, "label", label, "dropped", n)
	}
}
