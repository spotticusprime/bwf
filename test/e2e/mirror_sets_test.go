package e2e

// The mirror engine (contracts §19.10): which friends get which set,
// add-only, quota answers and local corruption.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// TestMirrorSetDestinations: A has a set for B only, a set for B and C, an
// all_friends set and a home-only set. C is paired after the first
// rounds. Each friend ends up with exactly the sets that go to it (the
// all_friends set reaches the friend added later without another
// backup), a home-only set never leaves A, and every mirror passes
// `restic check`.
func TestMirrorSetDestinations(t *testing.T) {
	t.Parallel()
	findRestic(t)
	w := newWorld(t)
	rec := &recorder{}
	a := w.startS2Box("alice-nas", 2, rec)
	b := w.startS2Box("bob-pi", 3, nil)
	c := w.startS2Box("carol-srv", 4, nil)
	w.pair(a, b, 500_000_000, 500_000_000)

	srcB, srcAll, srcHome := srcDir(t, 11), srcDir(t, 12), srcDir(t, 13)
	idB := setID(t, a.createSet("OnlyBob", []string{srcB}, b.name))
	idAll := setID(t, a.mustAPI("POST", "/v1/sets", map[string]any{"label": "Everyone", "sources": []string{srcAll}, "all_friends": true}))
	idHome := setID(t, a.createSet("HomeOnly", []string{srcHome}))
	for _, id := range []string{idB, idAll, idHome} {
		a.backupNow(id)
	}
	remB := func(id string) string { return remoteSet(b, a.name, id) }
	a.waitMirrored(idB, remB(idB), 90*time.Second)
	a.waitMirrored(idAll, remB(idAll), 90*time.Second)

	// C joins later.
	w.pair(a, c, 500_000_000, 500_000_000)
	srcBoth := srcDir(t, 14)
	idBoth := setID(t, a.createSet("BobAndCarol", []string{srcBoth}, b.name, c.name))
	a.backupNow(idBoth)
	remC := func(id string) string { return remoteSet(c, a.name, id) }
	// No new backup of the all_friends set: the new friend gets it on
	// connect or in the next round.
	a.waitMirrored(idAll, remC(idAll), 120*time.Second)
	a.waitMirrored(idBoth, remC(idBoth), 90*time.Second)
	a.waitMirrored(idBoth, remB(idBoth), 90*time.Second)

	areaB := filepath.Dir(remB(idB))
	areaC := filepath.Dir(remC(idAll))
	gotB, gotC := listing(areaB), listing(areaC)
	slices.Sort(gotB)
	slices.Sort(gotC)
	wantB := []string{idAll, idB, idBoth}
	wantC := []string{idAll, idBoth}
	slices.Sort(wantB)
	slices.Sort(wantC)
	if strings.Join(gotB, " ") != strings.Join(wantB, " ") {
		t.Errorf("B holds sets %v, want %v", gotB, wantB)
	}
	if strings.Join(gotC, " ") != strings.Join(wantC, " ") {
		t.Errorf("C holds sets %v, want %v", gotC, wantC)
	}
	if dirExists(remB(idHome)) || dirExists(remC(idHome)) {
		t.Errorf("the home-only set left A")
	}
	// A home-only set shows no mirror state and no missing friend entry.
	if d, _ := a.getSet(idHome)["destinations"].([]any); len(d) != 0 {
		t.Errorf("home-only set has destinations %v", d)
	}
	// Each copy is a valid repository that the household key opens.
	for _, j := range []struct {
		to  *box
		id  string
		src string
	}{{b, idB, srcB}, {b, idAll, srcAll}, {c, idAll, srcAll}, {b, idBoth, srcBoth}, {c, idBoth, srcBoth}} {
		r := a.setRestic(t, j.to.name, j.id)
		r.must(3*time.Minute, "check")
		r.restoreAndCompare(j.src)
	}
	// Per-destination state for each friend of the all_friends set.
	for _, f := range []*box{b, c} {
		d := destOf(a.getSet(idAll), a.partner(f.name).ID, f.name)
		if d == nil {
			t.Errorf("all_friends set has no destination entry for %s", f.name)
			continue
		}
		waitFor(t, 30*time.Second, "mirror state for "+f.name, func() string {
			d = destOf(a.getSet(idAll), a.partner(f.name).ID, f.name)
			if mirrorTime(d, "last_complete_at").IsZero() {
				return dump(d)
			}
			return ""
		})
	}
	// The wire carries only ids for the friends, never a label.
	for _, label := range []string{"OnlyBob", "Everyone", "HomeOnly", "BobAndCarol"} {
		if hits := leaks(canaryForms(label), "A's tunnel bytes", rec.bytes()); len(hits) > 0 {
			t.Errorf("%v", hits)
		}
	}
}

// TestMirrorAddOnly: local loss is never propagated (contracts §21.8.1
// P5 and P8, §21.8.5). Objects disappear from A's local repository
// without A's own retention removing them (here a hand-run forget
// --prune, which the prune log does not record). B's mirror keeps every
// old object and stays a valid repository; A says the friend holds
// objects its retention did not remove (mirror_extra_objects, §21.7),
// and brings them home again (the merge of §22.8.2), instead of the S2
// "mirrors grow" note, which is gone for a friend with the hold.
// Propagation after the runner's own prune is TestPropagateDeletesToFriend.
func TestMirrorAddOnly(t *testing.T) {
	t.Parallel()
	findRestic(t)
	w := newWorld(t)
	a := w.startS2Box("alice-nas", 2, nil)
	b := w.startS2Box("bob-pi", 3, nil)
	w.pair(a, b, 500_000_000, 500_000_000)

	src := filepath.Join(t.TempDir(), "src")
	genTree(t, src, 1_500_000, 41)
	id := setID(t, a.mustAPI("POST", "/v1/sets", map[string]any{
		"label": "Churn", "sources": []string{src}, "destinations": []string{b.name},
		"retention": map[string]any{"keep_daily": 1, "keep_weekly": 0, "keep_monthly": 0, "keep_yearly": 0},
	}))
	remote := remoteSet(b, a.name, id)
	a.backupNow(id)
	a.waitMirrored(id, remote, 90*time.Second)
	old := objectNames(remote)

	// Everything changes: the packs of the first snapshot are no longer
	// needed by the second.
	replaceSource(t, src, 1_500_000, 42)
	a.backupNow(id)
	a.waitMirrored(id, remote, 90*time.Second)

	// Not A's retention: restic forget --prune run by hand, with the
	// runner's own flags (§19.9). bwfd did not run it, so its prune log
	// does not name what went.
	local := a.localRestic(t, id)
	before := objectNames(a.localRepo(id))
	snapsBefore := len(snapshotsJSON(t, local))
	local.must(3*time.Minute, "forget", "--prune", "--group-by", "", "--keep-daily", "1")
	after := objectNames(a.localRepo(id))
	gone := missingFrom(before, after)
	if len(gone) == 0 || len(snapshotsJSON(t, local)) >= snapsBefore {
		t.Fatalf("the hand-run prune removed nothing; the test cannot show add-only")
	}

	// A new backup triggers the next mirror round, which finds on B what
	// A lost. A says so (an event, since the warning lasts only until
	// the merge) and brings it home.
	addFile(t, src, "late.bin", 300_000)
	a.backupNow(id)
	waitFor(t, 2*time.Minute, "A to bring home what only B still held", func() string {
		if m := missingFrom(map[string]string(namesOf(gone)), objectNames(a.localRepo(id))); len(m) > 0 {
			return fmt.Sprintf("%d objects are still missing in the local repository\n%s", len(m), a.eventsText())
		}
		return ""
	})
	a.waitMirrored(id, remote, 90*time.Second)
	// Give a round time to (wrongly) delete.
	time.Sleep(3 * time.Second)
	now := objectNames(remote)
	if m := missingFrom(old, now); len(m) > 0 {
		t.Errorf("the mirror lost %d objects it had before the prune: %v", len(m), m)
	}
	if m := missingFrom(map[string]string(namesOf(gone)), now); len(m) > 0 {
		t.Errorf("objects that disappeared locally disappeared from the mirror: %v", m)
	}
	if held := heldNames(areaOf(b, a.name), id); len(held) != 0 {
		t.Errorf("objects of the set went to the friend's hold: %v", held)
	}
	mirror := a.setRestic(t, b.name, id)
	mirror.must(3*time.Minute, "check")
	local.must(3*time.Minute, "check")
	// The snapshot the hand-run prune forgot is back, here and there.
	if nm, nl := len(snapshotsJSON(t, mirror)), len(snapshotsJSON(t, local)); nm != nl || nl <= snapsBefore-1 {
		t.Errorf("mirror has %d snapshots, local %d (before the hand-run prune %d): the forgotten snapshot should be in both", nm, nl, snapsBefore)
	}
	ev := a.eventsText()
	if !strings.Contains(ev, b.name+" holds") || !strings.Contains(ev, "this server does not have and did not remove itself") {
		t.Errorf("no event says that %s held objects A did not remove:\n%s", b.name, ev)
	}
	if strings.Contains(ev, "Deleted") {
		t.Errorf("A deleted on the friend:\n%s", ev)
	}
	// Once merged, nothing is left to warn about; and no mirrors_grow
	// note, since B holds deletes (§21.7 set warnings).
	waitFor(t, 60*time.Second, "the set's warnings to clear", func() string {
		set := a.getSet(id)
		for _, code := range []string{"mirrors_grow", "mirror_extra_objects", "merge_pending", "merge_failed"} {
			if warningOf(set, code) != nil {
				return code + " is shown:\n" + a.apiGetText("/v1/sets/"+id)
			}
		}
		return ""
	})
}

// namesOf makes a name set from names.
func namesOf(l []string) map[string]string {
	m := map[string]string{}
	for _, n := range l {
		m[n] = n
	}
	return m
}

// TestMirrorQuota: when the friend's quota is smaller than the
// repository the round stops with a clear quota answer (507, §19.10),
// the local backup is unaffected, B's disk stays within its offer and the
// my_data quota alert reports it.
func TestMirrorQuota(t *testing.T) {
	t.Parallel()
	findRestic(t)
	w := newWorld(t)
	a := w.startS2Box("alice-nas", 2, nil)
	b := w.startS2Box("bob-pi", 3, nil)
	const quota = 400_000
	w.pair(b, a, quota, 500_000_000) // B offers A only 400 kB
	hook := newS2Webhook(t)
	// snapshot_max_age_s short: the mirror-lag alert (snapshot_old per
	// friend and set, §19.17 item 20) must start for a copy that never
	// gets its snapshot onto the friend.
	a.alertsOn(hook, map[string]any{"snapshot_max_age_s": 6})

	src := filepath.Join(t.TempDir(), "src")
	genTree(t, src, 2_000_000, 51)
	id := setID(t, a.createSet("TooBig", []string{src}, b.name))
	r := a.backupNow(id)
	if r.LastError != "" {
		t.Errorf("the local backup failed because the friend is full: %v", r.Raw)
	}
	waitFor(t, 90*time.Second, "a quota answer in the destination state", func() string {
		d := destOf(a.getSet(id), a.partner(b.name).ID, b.name)
		if d == nil {
			return "no destination"
		}
		// Set.Destinations[].mirror.state "quota_full" (§19.10.1).
		if st, _ := mirrorOf(d)["state"].(string); st != "quota_full" {
			return "mirror = " + dump(mirrorOf(d))
		}
		if e := mirrorErr(d); !anyContains(e, `does not fit|quota|full|507|insufficient`) {
			return "last_error = " + e
		}
		return ""
	})
	if got := b.partner(a.name).StorageUsedBytes; got > quota {
		t.Errorf("B stores %d bytes for A, over its offer of %d", got, quota)
	}
	waitFor(t, 60*time.Second, "quota_my_data alert", func() string {
		if hook.count("quota_my_data", "started", "") == 0 {
			return hook.dump()
		}
		return ""
	})
	// The alert names the set (§19.10.1: one pack that does not fit can
	// leave the usage far below the percentage).
	named := false
	for _, m := range hook.all() {
		if msg, _ := m["message"].(string); m["condition"] == "quota_my_data" && m["state"] == "started" && strings.Contains(msg, "TooBig") {
			named = true
		}
	}
	if !named {
		t.Errorf("the quota_my_data alert does not name the set: %s", hook.dump())
	}
	// Mirror lag: the set's copy on B never gets a snapshot, so
	// snapshot_old starts for (B, set).
	waitFor(t, 90*time.Second, "snapshot_old for the set on B", func() string {
		if hook.count("snapshot_old", "started", id) == 0 {
			return hook.dump()
		}
		return ""
	})
	// The friend frees nothing by itself, so the round keeps failing with
	// the same message and does not loop on uploads: bounded retries.
	// The backup's snapshot never reached B. (last_complete_at alone
	// says nothing here: a round may run between the repository's init
	// and the backup's first pack, copy the config and the key, and be
	// complete; under load that happens.)
	d := destOf(a.getSet(id), a.partner(b.name).ID, b.name)
	if snap, _ := mirrorOf(d)["newest_snapshot_mirrored"].(string); snap != "" || !mirrorTime(d, "newest_snapshot_mirrored_at").IsZero() {
		t.Errorf("a snapshot is shown on B although every round hit the quota: %v", dump(d))
	}
}

// TestMirrorLocalCorruption: a pack that is damaged in A's repository
// before it is mirrored is not sent (the hash is checked against the
// name first), is counted, raises one local_corrupt alert for the set and
// an event, and does not stop the rest of the round.
func TestMirrorLocalCorruption(t *testing.T) {
	t.Parallel()
	findRestic(t)
	w := newWorld(t)
	a := w.startS2Box("alice-nas", 2, nil)
	b := w.startS2Box("bob-pi", 3, nil)
	w.pair(a, b, 500_000_000, 500_000_000)
	hook := newS2Webhook(t)
	a.alertsOn(hook, nil)

	src := srcDir(t, 61)
	id := setID(t, a.createSet("Damaged", []string{src}))
	a.backupNow(id)

	// Damage the biggest data pack, then add B as destination.
	var pack string
	var size int64
	for name, rel := range objectNames(a.localRepo(id)) {
		if strings.HasPrefix(rel, "data") {
			st, _ := os.Stat(filepath.Join(a.localRepo(id), rel))
			if st.Size() > size {
				pack, size = name, st.Size()
			}
		}
	}
	if pack == "" {
		t.Fatal("no data pack")
	}
	path := filepath.Join(a.localRepo(id), objectNames(a.localRepo(id))[pack])
	raw, _ := os.ReadFile(path)
	raw[len(raw)/2] ^= 0xff
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	a.mustAPI("PUT", "/v1/sets/"+id, map[string]any{"destinations": []string{b.name}})
	a.runNow(id)

	remote := remoteSet(b, a.name, id)
	waitFor(t, 90*time.Second, "the rest of the round", func() string {
		for _, rel := range objectNames(remote) {
			if strings.HasPrefix(rel, "snapshots") {
				return ""
			}
		}
		return "no snapshot on B yet"
	})
	if _, ok := objectNames(remote)[pack]; ok {
		t.Errorf("the damaged pack %s was uploaded", pack)
	}
	waitFor(t, 60*time.Second, "local_corrupt alert", func() string {
		if hook.count("local_corrupt", "started", id) != 1 {
			return hook.dump()
		}
		return ""
	})
	if !anyContains(a.eventsText(), "corrupt") {
		t.Errorf("no event about the damaged file:\n%s", a.eventsText())
	}
	// The set shows it with the names of §19.9.1: run.local_corrupt and
	// the local_corrupt warning.
	set := a.getSet(id)
	if n := asUint(runOf(set).Raw["local_corrupt"]); n < 1 {
		t.Errorf("run.local_corrupt = %d, want >= 1: %s", n, dump(set))
	}
	if warningOf(set, "local_corrupt") == nil {
		t.Errorf("the set has no local_corrupt warning: %s", dump(set))
	}
	// Report only: the damaged file is not touched or removed.
	if now, _ := os.ReadFile(path); string(now) != string(raw) {
		t.Errorf("the damaged local pack was changed")
	}
}

// TestMirrorLagAlert: the per-friend lag alert is `snapshot_old` per
// (friend, set) (contracts §19.17 item 20), and it is fed by the mirror:
// it starts once the newest snapshot of the set's copy on B is older than
// snapshot_max_age_s, and clears only when a new backup's snapshot has
// been copied to B (B's report then shows a newer snapshot). Without a
// working mirror it would never clear.
func TestMirrorLagAlert(t *testing.T) {
	t.Parallel()
	findRestic(t)
	w := newWorld(t)
	a := w.startS2Box("alice-nas", 2, nil)
	b := w.startS2Box("bob-pi", 3, nil)
	w.pair(a, b, 500_000_000, 500_000_000)
	hook := newS2Webhook(t)

	src := srcDir(t, 71)
	id := setID(t, a.createSet("Lagging", []string{src}, b.name))
	remote := remoteSet(b, a.name, id)
	a.backupNow(id)
	a.waitMirrored(id, remote, 90*time.Second)

	// The copy on B ages past the threshold: the lag alert starts for
	// (B, set), naming the set.
	a.alertsOn(hook, map[string]any{"snapshot_max_age_s": 10})
	waitFor(t, 90*time.Second, "snapshot_old started for the set's copy on B", func() string {
		if hook.count("snapshot_old", "started", id) == 0 {
			return hook.dump()
		}
		return ""
	})
	for _, m := range hook.all() {
		if m["condition"] == "snapshot_old" && m["repository"] == id {
			if msg, _ := m["message"].(string); !strings.Contains(msg, "Lagging") {
				t.Errorf("the lag alert does not name the set: %v", m["message"])
			}
		}
	}

	// A new backup is mirrored: the copy is fresh again and the alert
	// clears.
	addFile(t, src, "new-after-lag.bin", 50_000)
	a.backupNow(id)
	a.waitMirrored(id, remote, 90*time.Second)
	waitFor(t, 60*time.Second, "snapshot_old cleared after the new snapshot reached B", func() string {
		if hook.count("snapshot_old", "cleared", id) == 0 {
			return hook.dump()
		}
		return ""
	})
	if n := hook.count("snapshot_old", "started", id); n < 1 {
		t.Errorf("snapshot_old started %d times", n)
	}
}
