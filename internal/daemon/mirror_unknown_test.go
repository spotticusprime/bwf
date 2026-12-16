package daemon

// A friend that holds objects of a set which this server neither has nor
// removed is never told to delete them: its copy is merged into the local
// repository first (contracts §21.8.1 P8, §21.8.5, §22.8.2).

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/backupwithfriends/bwf/internal/localapi"
	"github.com/backupwithfriends/bwf/internal/restic/restictest"
)

// offsetClock is the real clock moved ahead by Advance.
type offsetClock struct {
	mu  sync.Mutex
	off time.Duration
}

func (c *offsetClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.off)
}

func (c *offsetClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.off += d
	c.mu.Unlock()
}

// TestLateFriendNewerHistoryIsMerged is TestAdoptFetchMerge with one
// change of order: the second friend is paired again and added to the set
// after the fetch, so the fetch could not put it in merge_pending. Carol
// holds a newer snapshot than the copy the server was recovered from.
// The first round to Carol finds it, nothing is deleted on Carol, the
// copy is merged, and after the next day's backup and retention the
// snapshot is local, on Carol and on Bob.
func TestLateFriendNewerHistoryIsMerged(t *testing.T) {
	bin := restictest.Find(t)
	names := []string{"Alice", "Bob", "Carol", "Alice2"}
	logs := map[string]*syncBuffer{}
	for _, n := range names {
		logs[n] = &syncBuffer{}
	}
	t.Cleanup(func() {
		if t.Failed() {
			for _, n := range names {
				t.Logf("%s's log:\n%s", n, logs[n].String())
			}
		}
	})
	clock := &offsetClock{}
	cfg := func(name string) func(*Config) {
		return func(c *Config) {
			m5Config(logs[name])(c)
			c.ResticPath = bin
			c.Timing.MirrorInterval = time.Second
			c.Timing.MirrorRetry = time.Second
			c.Timing.StatusPoll = 2 * time.Second
			if name == "Alice2" {
				c.Now = clock.Now
			}
		}
	}
	ctx := context.Background()
	w := newEchoWorld(t)
	a := w.newBox("Alice", cfg("Alice"))
	b := w.newBox("Bob", cfg("Bob"))
	c := w.newBox("Carol", cfg("Carol"))
	a2 := w.newBox("Alice2", cfg("Alice2"))
	for _, f := range []*testBox{b, c} {
		inv, err := a.api.CreateInvite(ctx, 200_000_000)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.api.Accept(ctx, inv.Invite, 200_000_000); err != nil {
			t.Fatal(err)
		}
	}
	waitPartnersConnected(t, a, 2, 60*time.Second)
	src := t.TempDir()
	write := func(n string) {
		buf := make([]byte, 200_000)
		rand.Read(buf)
		os.WriteFile(filepath.Join(src, n), buf, 0o644)
	}
	write("a.bin")
	set, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Family"), Sources: &[]string{src}, Destinations: &[]string{"Bob", "Carol"}})
	if err != nil {
		t.Fatal(err)
	}
	mirrored := func(friend string, snaps int) func() bool {
		return func() bool {
			l, err := a.api.Snapshots(ctx, set.ID, "local")
			if err != nil || len(l.Snapshots) != snaps {
				return false
			}
			newest := slices.MaxFunc(l.Snapshots, func(x, y localapi.SnapshotInfo) int { return x.Time.Compare(y.Time) })
			s, _ := a.api.Set(ctx, set.ID)
			for _, d := range s.Destinations {
				if d.Partner == friend && d.Mirror.State == localapi.MirrorIdle && d.Mirror.FilesBehind == 0 &&
					d.Mirror.NewestSnapshotMirrored == newest.ID {
					return true
				}
			}
			return false
		}
	}
	if _, err := a.api.RunSet(ctx, set.ID); err != nil {
		t.Fatal(err)
	}
	s := waitRun(t, a, set.ID, time.Time{})
	pollUntil(t, 60*time.Second, "copies on Bob and Carol", func() bool { return mirrored("Bob", 1)() && mirrored("Carol", 1)() })
	// The recovery identity, while both friends still reach Alice.
	sheet, err := a.api.RecoverySheet(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var words []string
	for _, r := range sheet.Rows {
		words = append(words, r...)
	}
	if _, err := a2.api.RecoveryImport(ctx, append(words, sheet.Final...)); err != nil {
		t.Fatal(err)
	}
	for _, f := range []*testBox{b, c} {
		pollUntil(t, 30*time.Second, "Alice's identity registered", func() bool {
			p, _ := f.api.Partner(ctx, "Alice")
			return p.RecoveryIdentity.Here
		})
	}
	// Bob is away for the second backup and comes back only after Alice
	// is lost: only Carol holds the newest snapshot.
	b.stop()
	write("b.bin")
	if _, err := a.api.RunSet(ctx, set.ID); err != nil {
		t.Fatal(err)
	}
	waitRun(t, a, set.ID, s.Run.LastRunAt)
	pollUntil(t, 60*time.Second, "the newer copy on Carol", mirrored("Carol", 2))
	orig, err := a.api.Snapshots(ctx, set.ID, "local")
	if err != nil || len(orig.Snapshots) != 2 {
		t.Fatalf("Alice's snapshots: %+v %v", orig, err)
	}
	newest := slices.MaxFunc(orig.Snapshots, func(x, y localapi.SnapshotInfo) int { return x.Time.Compare(y.Time) })
	a.stop() // lost
	b.start()
	replace := func(f *testBox) {
		t.Helper()
		inv, err := f.api.Replace(ctx, "Alice", localapi.ReplaceRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a2.api.Accept(ctx, inv.Invite, 0); err != nil {
			t.Fatal(err)
		}
		var key string
		pollUntil(t, 30*time.Second, "the candidate", func() bool {
			p, _ := f.api.Partner(ctx, "Alice")
			if p.Replace != nil && p.Replace.Candidate != nil {
				key = p.Replace.Candidate.PublicKey
			}
			return key != ""
		})
		if _, err := f.api.ConfirmReplace(ctx, "Alice", localapi.ReplaceConfirmRequest{PublicKey: key, WordsMatch: true}); err != nil {
			t.Fatal(err)
		}
	}

	// Step 1 of the recovery: Bob only (the user guide's section 8.1 names
	// one friend). Adopt, fetch, resume.
	replace(b)
	waitPartnersConnected(t, a2, 1, 60*time.Second)
	pollUntil(t, 30*time.Second, "Bob reports the set", func() bool {
		rs, err := a2.api.RecoveryRemoteSets(ctx)
		if err != nil {
			return false
		}
		for _, p := range rs.Partners {
			for _, x := range p.Sets {
				if x.ID == set.ID {
					return true
				}
			}
		}
		return false
	})
	ad, err := a2.api.RecoveryAdopt(ctx, "Bob", set.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ad.Destinations) != 1 {
		t.Fatalf("adopted with %d destinations, want Bob only", len(ad.Destinations))
	}
	job, err := a2.api.FetchSet(ctx, set.ID, "Bob")
	if err != nil {
		t.Fatal(err)
	}
	pollUntil(t, 2*time.Minute, "the fetch", func() bool {
		job, _ = a2.api.FetchJob(ctx, job.ID)
		return job.State != localapi.FetchRunning
	})
	if job.State != localapi.FetchDone {
		t.Fatalf("fetch: %+v", job)
	}
	if _, err := a2.api.UpdateSet(ctx, set.ID, localapi.SetRequest{Paused: ptr(false)}); err != nil {
		t.Fatalf("resume: %v", err)
	}

	// Step 2, later: Carol is paired again and added to the set.
	replace(c)
	waitPartnersConnected(t, a2, 2, 60*time.Second)
	pollUntil(t, 60*time.Second, "Carol's copy to be readable", func() bool {
		l, err := a2.api.Snapshots(ctx, set.ID, "Carol")
		return err == nil && len(l.Snapshots) > 0
	})
	has := func(l localapi.SnapshotList, id string) bool {
		return slices.ContainsFunc(l.Snapshots, func(x localapi.SnapshotInfo) bool { return x.ID == id })
	}
	carolBefore, err := a2.api.Snapshots(ctx, set.ID, "Carol")
	if err != nil || !has(carolBefore, newest.ID) {
		t.Fatalf("Carol does not hold the newest snapshot: %+v %v", carolBefore, err)
	}
	if l, err := a2.api.Snapshots(ctx, set.ID, "local"); err != nil || has(l, newest.ID) {
		t.Fatalf("the recovered server already has the newest snapshot: %+v %v", l, err)
	}
	if _, err := a2.api.UpdateSet(ctx, set.ID, localapi.SetRequest{Destinations: &[]string{"Bob", "Carol"}}); err != nil {
		t.Fatalf("adding Carol as a destination: %v", err)
	}
	// The first round to Carol finds what only Carol holds; the merge
	// brings it home without a click.
	pollUntil(t, 2*time.Minute, "the newest snapshot to be merged from Carol", func() bool {
		l, err := a2.api.Snapshots(ctx, set.ID, "local")
		return err == nil && has(l, newest.ID)
	})
	pollUntil(t, 60*time.Second, "Carol to leave merge_pending", func() bool {
		s, err := a2.api.Set(ctx, set.ID)
		return err == nil && len(s.MergePending) == 0
	})
	// It then goes to Bob as well: three places hold what one held.
	pollUntil(t, 2*time.Minute, "the newest snapshot to reach Bob", func() bool {
		l, err := a2.api.Snapshots(ctx, set.ID, "Bob")
		return err == nil && has(l, newest.ID)
	})
	if l, err := a2.api.Snapshots(ctx, set.ID, "Carol"); err != nil || !has(l, newest.ID) || len(l.Snapshots) != 2 {
		t.Fatalf("Carol's copy after the merge: %+v %v", l, err)
	}
	ev := eventsText(t, a2)
	if strings.Contains(ev, "Deleted") {
		t.Fatalf("the recovered server deleted on a friend:\n%s", ev)
	}
	if !strings.Contains(ev, "this server does not have and did not remove itself") || !strings.Contains(ev, "Merged 1 newer snapshots from Carol's copy") {
		t.Fatalf("no event names what Carol held and the merge:\n%s", ev)
	}

	// The next local day: a backup, the daily retention, the mirror
	// rounds. Deletes still reach both friends, and only what the
	// retention removed here: every copy ends with the local snapshots.
	// (restic keeps the oldest and the newest of three snapshots made on
	// one calendar day, so the retention forgets the middle one.)
	clock.Advance(25 * time.Hour)
	write("c.bin")
	before, _ := a2.api.Set(ctx, set.ID)
	if _, err := a2.api.RunSet(ctx, set.ID); err != nil {
		t.Fatal(err)
	}
	waitRun(t, a2, set.ID, before.Run.LastRunAt)
	pollUntil(t, 2*time.Minute, "the retention to be recorded", func() bool {
		s, _ := a2.api.Set(ctx, set.ID)
		return !s.Run.LastPruneAt.IsZero()
	})
	pollUntil(t, 2*time.Minute, "both copies to be complete and propagated after the retention", func() bool {
		s, err := a2.api.Set(ctx, set.ID)
		if err != nil || len(s.Destinations) != 2 {
			return false
		}
		for _, d := range s.Destinations {
			if d.Mirror.State != localapi.MirrorIdle || d.Mirror.FilesBehind != 0 || d.Mirror.UnknownRemote != 0 ||
				d.Mirror.ExtraRemote != 0 || d.Mirror.LastPropagatedAt.IsZero() {
				return false
			}
		}
		return true
	})
	ids := func(where string) []string {
		l, err := a2.api.Snapshots(ctx, set.ID, where)
		if err != nil {
			t.Fatalf("%s: %v", where, err)
		}
		var out []string
		for _, x := range l.Snapshots {
			out = append(out, x.ID)
		}
		slices.Sort(out)
		return out
	}
	local := ids("local")
	if len(local) != 2 {
		t.Errorf("local snapshots after the retention: %v, want 2", local)
	}
	for _, where := range []string{"Carol", "Bob"} {
		if got := ids(where); !slices.Equal(got, local) {
			t.Errorf("%s's copy holds %v, the local repository %v", where, got, local)
		}
	}
	if s, _ := a2.api.Set(ctx, set.ID); len(s.MergePending) != 0 {
		t.Errorf("merge_pending after the retention: %v", s.MergePending)
	}
}
