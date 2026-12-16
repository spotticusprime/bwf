package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/backupwithfriends/bwf/internal/daemon"
)

// TestLocalLossIsNotPropagated: local loss is never propagated, also
// after a retention (contracts §21.8.1 P5 and P8, §21.8.5). Two real
// bwfd, a set with the default retention going to one friend. One data
// pack disappears from the owner's local repository. The next day's
// backup succeeds and the daily retention forgets nothing, which restic
// reports as a success. The friend's copy of the pack is now the only
// one: it stays in the friend's served repository (not even in its hold),
// the friend's copy still passes restic check, and the owner brings the
// pack home from the friend, so its own repository passes the check too.
func TestLocalLossIsNotPropagated(t *testing.T) {
	t.Parallel()
	findRestic(t)
	w := newWorld(t)
	clockA := &fakeClock{}
	a := w.startHoldBox("alice-nas", 2, func(c *daemon.Config) { c.Now = clockA.Now })
	b := w.startHoldBox("bob-pi", 3, nil)
	w.pair(a, b, 500_000_000, 500_000_000)

	src := filepath.Join(t.TempDir(), "src")
	genTree(t, src, 1_500_000, 41)
	// No retention given: the default (7 daily, 4 weekly, 12 monthly, 3 yearly).
	id := setID(t, a.mustAPI("POST", "/v1/sets", map[string]any{
		"label": "Photos", "sources": []string{src}, "destinations": []string{b.name},
	}))
	remote := remoteSet(b, a.name, id)
	area := areaOf(b, a.name)

	a.backupNow(id)
	a.waitMirrored(id, remote, 90*time.Second)
	mirror := a.setRestic(t, b.name, id)
	mirror.must(3*time.Minute, "check", "--read-data")

	// The local loss.
	var lostName, lostRel string
	for n, rel := range objectNames(a.localRepo(id)) {
		if strings.HasPrefix(rel, "data/") {
			lostName, lostRel = n, rel
			break
		}
	}
	if lostName == "" {
		t.Fatal("no data pack in the local repository")
	}
	if _, ok := objectNames(remote)[lostName]; !ok {
		t.Fatal("the friend does not hold the pack before the loss")
	}
	lostPath := filepath.Join(a.localRepo(id), filepath.FromSlash(lostRel))
	if err := os.Remove(lostPath); err != nil {
		t.Fatal(err)
	}

	// The next local day: a backup, then the daily retention.
	clockA.Advance(25 * time.Hour)
	addFile(t, src, "late.bin", 300_000)
	a.backupNow(id)
	waitFor(t, 3*time.Minute, "A's retention to be recorded (run.last_prune_at)", func() string {
		if asTime(runOf(a.getSet(id)).Raw["last_prune_at"]).IsZero() {
			return dump(runOf(a.getSet(id)).Raw)
		}
		return ""
	})

	// The owner brings the pack home from the friend.
	waitFor(t, 3*time.Minute, "the lost pack to be back in A's local repository", func() string {
		if _, err := os.Stat(lostPath); err != nil {
			return err.Error() + "\n" + a.eventsText()
		}
		return ""
	})
	a.waitMirrored(id, remote, 90*time.Second)
	// Time for a round to (wrongly) delete.
	time.Sleep(3 * time.Second)
	if _, ok := objectNames(remote)[lostName]; !ok {
		t.Errorf("the friend no longer serves %s", lostRel)
	}
	if held := heldNames(area, id); len(held) != 0 {
		t.Errorf("objects of the set went to the friend's hold: %v", held)
	}
	mirror.must(3*time.Minute, "check", "--read-data")
	a.localRestic(t, id).must(3*time.Minute, "check", "--read-data")
	ev := a.eventsText()
	if strings.Contains(ev, "Deleted") {
		t.Errorf("A deleted on the friend:\n%s", ev)
	}
	if !strings.Contains(ev, "this server does not have and did not remove itself") {
		t.Errorf("no event says what the friend held:\n%s", ev)
	}
}
