package mirror

// What the friend holds that the local retention did not remove is never
// deleted (contracts §21.8.1 P8, §21.8.5): the local disk may have lost
// it, or it may be history that only the friend has.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/backupwithfriends/bwf/internal/restic"
)

// copyTree copies a repository directory (restic's files are read-only).
func copyTree(t *testing.T, from, to string) {
	t.Helper()
	if out, err := exec.Command("cp", "-a", from, to).CombinedOutput(); err != nil {
		t.Fatalf("cp -a: %v\n%s", err, out)
	}
}

// liveOnFriend reports whether the friend still serves rel in the set's
// live repository (as opposed to its hold).
func liveOnFriend(f *friend, rel string) bool {
	_, err := os.Stat(filepath.Join(f.dir(), filepath.FromSlash(rel)))
	return err == nil
}

func noDeleteRequests(t *testing.T, f *friend, what string) {
	t.Helper()
	for _, r := range f.requests() {
		if strings.HasPrefix(r, "DELETE") {
			t.Fatalf("%s: deleted %s", what, r)
		}
	}
}

// TestLocalLossIsNotPropagated: a data pack disappears from the local
// repository. A retention that forgets nothing still ends without an
// error (restic runs prune only when it forgot a snapshot), so the daemon
// asks for deletes. The friend's copy of the pack is the only one left
// and must stay, and the friend's copy must still pass restic check.
func TestLocalLossIsNotPropagated(t *testing.T) {
	ctx := context.Background()
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(3, 200_000)
	b.backup()
	if res, err := Round(ctx, f.config(b.repo.URL)); err != nil || !res.Complete {
		t.Fatalf("first round: %+v %v", res, err)
	}
	var lost string
	for _, rel := range objects(b.repo.URL) {
		if strings.HasPrefix(rel, "data/") {
			lost = rel
			break
		}
	}
	if lost == "" {
		t.Fatal("no data pack")
	}
	if err := os.Remove(filepath.Join(b.repo.URL, filepath.FromSlash(lost))); err != nil {
		t.Fatal(err)
	}
	b.retention(func() {
		if err := b.r.ForgetPrune(ctx, b.repo, restic.Retention{KeepDaily: 7, KeepWeekly: 4, KeepMonthly: 12, KeepYearly: 3}); err != nil {
			t.Fatalf("a retention that forgets nothing: %v", err)
		}
	})
	if len(b.pruned) != 0 {
		t.Fatalf("the retention removed %v: the test would prove nothing", b.pruned)
	}
	f.resetRequests()
	cfg := f.config(b.repo.URL)
	cfg.Delete, cfg.Pruned = true, b.wasPruned
	res, err := Round(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 0 || res.Propagated || res.DeleteSkipped != SkipUnknown || res.UnknownRemote != 1 || res.UnknownSnapshots != 0 || res.ExtraRemote != 1 {
		t.Fatalf("round after the loss: %+v", res)
	}
	noDeleteRequests(t, f, "after a local loss")
	if !liveOnFriend(f, lost) {
		t.Fatalf("the friend no longer serves %s", lost)
	}
	if err := b.check(f.dir()); err != nil {
		t.Fatalf("the friend's copy after the round: %v", err)
	}

	// Without a prune record at all (Pruned nil) nothing is deleted either.
	cfg.Pruned = nil
	if res, err := Round(ctx, cfg); err != nil || res.Deleted != 0 || res.DeleteSkipped != SkipUnknown {
		t.Fatalf("without a prune record: %+v %v", res, err)
	}
	noDeleteRequests(t, f, "without a prune record")
}

// TestNewerHistoryOnFriendIsKept: the friend holds a newer snapshot than
// the local repository (a server recovered from another friend's older
// copy). The local retention prunes; none of it is deleted on the friend
// while the friend holds objects the local repository never removed,
// because the pack a local prune repacked may be the one the friend's
// newer snapshot needs. Once the friend's objects are local (the daemon
// merges them), the next round deletes exactly what the retention
// removed.
func TestNewerHistoryOnFriendIsKept(t *testing.T) {
	ctx := context.Background()
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(3, 200_000)
	b.backup()
	os.RemoveAll(b.src)
	b.addFiles(3, 200_000)
	b.backup()
	// The state another friend would hand back: two snapshots.
	older := filepath.Join(t.TempDir(), "older")
	copyTree(t, b.repo.URL, older)
	b.addFiles(2, 200_000)
	b.backup()
	if res, err := Round(ctx, f.config(b.repo.URL)); err != nil || !res.Complete {
		t.Fatalf("round: %+v %v", res, err)
	}
	friendRepo := restic.Repo{URL: f.dir(), Password: password, NoLock: true, NoCache: true}
	if snaps, err := b.r.Snapshots(ctx, friendRepo); err != nil || len(snaps) != 3 {
		t.Fatalf("the friend should hold 3 snapshots: %d %v", len(snaps), err)
	}

	// The recovered server: its repository is the older copy, and its
	// retention forgets the first snapshot and prunes.
	b.repo.URL = older
	b.retention(func() {
		if err := b.r.ForgetPrune(ctx, b.repo, restic.Retention{KeepYearly: 1}); err != nil {
			t.Fatal(err)
		}
	})
	if len(b.pruned) == 0 {
		t.Fatal("the retention removed nothing: the test would prove nothing")
	}
	f.resetRequests()
	cfg := f.config(older)
	cfg.Delete, cfg.Pruned = true, b.wasPruned
	res, err := Round(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 0 || res.Propagated || res.DeleteSkipped != SkipUnknown || res.UnknownSnapshots != 1 || res.UnknownRemote < 3 {
		t.Fatalf("round to the friend with newer history: %+v", res)
	}
	noDeleteRequests(t, f, "newer history on the friend")
	if snaps, err := b.r.Snapshots(ctx, friendRepo); err != nil || len(snaps) != 3 {
		t.Fatalf("the friend's snapshots after the round: %d %v", len(snaps), err)
	}
	if err := b.check(f.dir()); err != nil {
		t.Fatalf("the friend's copy after the round: %v", err)
	}

	// The merge brings the friend's newer history home, and leaves what
	// the retention removed where it is.
	mres, err := Merge(ctx, MergeConfig{
		Dir: older, Stage: filepath.Join(filepath.Dir(older), "older.merge"), RemoteURL: f.url(), Client: f.srv.Client(),
		Skip:   b.wasPruned,
		Verify: func(ctx context.Context, dir string) error { return b.check(dir) },
	})
	if err != nil || mres.Snapshots != 1 {
		t.Fatalf("merge: %+v %v", mres, err)
	}
	local, _ := LocalObjects(older)
	for n := range b.pruned {
		if _, ok := local[n]; ok {
			t.Fatalf("the merge brought back %s, which the retention removed", n)
		}
	}
	if snaps, err := b.r.Snapshots(ctx, b.repo); err != nil || len(snaps) != 2 {
		t.Fatalf("local snapshots after the merge: %d %v", len(snaps), err)
	}
	if err := b.check(older); err != nil {
		t.Fatalf("the local repository after the merge: %v", err)
	}

	// Now only pruned objects are extra on the friend: they go.
	res, err = Round(ctx, cfg)
	if err != nil || !res.Propagated || res.Deleted == 0 || res.UnknownRemote != 0 || res.DeleteSkipped != "" {
		t.Fatalf("round after the merge: %+v %v", res, err)
	}
	if m := missing(objects(f.dir()), objects(older)); len(m) > 0 {
		t.Fatalf("the copy still holds %v", m)
	}
	if err := b.check(f.dir()); err != nil {
		t.Fatalf("the friend's copy after the deletes: %v", err)
	}
	if snaps, err := b.r.Snapshots(ctx, friendRepo); err != nil || len(snaps) != 2 {
		t.Fatalf("the friend's snapshots after the deletes: %d %v", len(snaps), err)
	}
}

// TestMergeSkipAll: a merge whose Skip names everything the friend holds
// beyond the local repository fetches nothing and never runs the check.
func TestMergeSkipAll(t *testing.T) {
	ctx := context.Background()
	b, f := prunedCopy(t)
	before, _ := LocalObjects(b.repo.URL)
	res, err := Merge(ctx, MergeConfig{
		Dir: b.repo.URL, Stage: filepath.Join(filepath.Dir(b.repo.URL), "repo.merge"), RemoteURL: f.url(), Client: f.srv.Client(),
		Skip:   b.wasPruned,
		Verify: func(context.Context, string) error { return errors.New("the check ran") },
	})
	if err != nil || res.Files != 0 {
		t.Fatalf("merge: %+v %v", res, err)
	}
	after, _ := LocalObjects(b.repo.URL)
	if len(after) != len(before) {
		t.Fatalf("the merge changed the local repository: %d objects, then %d", len(before), len(after))
	}
}
