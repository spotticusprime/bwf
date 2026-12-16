package mirror

import (
	"context"
	"errors"
	mrand "math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/backupwithfriends/bwf/internal/restic"
	"github.com/backupwithfriends/bwf/internal/restic/restictest"
	"github.com/backupwithfriends/bwf/internal/storage"
)

// resticCmd runs the restic binary directly on a repository directory
// (for commands the restic package does not wrap: key add and remove).
func resticCmd(t *testing.T, repo string, args ...string) {
	t.Helper()
	pw := filepath.Join(t.TempDir(), "pw")
	os.WriteFile(pw, []byte("second password"), 0o600)
	cmd := exec.Command(restictest.Find(t), append([]string{"-r", repo, "--no-cache"}, args...)...)
	if args[0] == "key" && args[1] == "add" {
		args = append(args, "--new-password-file", pw)
		cmd = exec.Command(restictest.Find(t), append([]string{"-r", repo, "--no-cache"}, args...)...)
	}
	cmd.Env = append(os.Environ(), "RESTIC_PASSWORD="+password)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("restic %v: %v\n%s", args, err, out)
	}
}

// overwrite replaces a file's content (restic's files are read-only).
func overwrite(t *testing.T, path string, b []byte) {
	t.Helper()
	os.Remove(path)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// objectsByType returns the restic object names under dir per type.
func objectsByType(dir string) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for name, rel := range objects(dir) {
		if name == "config" {
			continue
		}
		typ, _, _ := strings.Cut(rel, "/")
		if out[typ] == nil {
			out[typ] = map[string]bool{}
		}
		out[typ][name] = true
	}
	return out
}

// prunedCopy makes a local repository whose copy on the friend holds
// objects of every type that a local prune (and a key removal) deleted
// here, and returns it with the friend.
func prunedCopy(t *testing.T) (*box, *friend) {
	t.Helper()
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(3, 200_000)
	b.backup()
	keysBefore := objectsByType(b.repo.URL)["keys"]
	resticCmd(t, b.repo.URL, "key", "add")
	var added string
	for k := range objectsByType(b.repo.URL)["keys"] {
		if !keysBefore[k] {
			added = k
		}
	}
	os.RemoveAll(b.src)
	b.addFiles(3, 200_000)
	b.backup()
	if res, err := Round(context.Background(), f.config(b.repo.URL)); err != nil || !res.Complete {
		t.Fatalf("first round: %+v %v", res, err)
	}
	// Locally: the older snapshot forgotten and pruned (snapshots, index
	// and data go), and the added key removed.
	b.retention(func() {
		if err := b.r.ForgetPrune(context.Background(), b.repo, restic.Retention{KeepDaily: 1}); err != nil {
			t.Fatal(err)
		}
		resticCmd(t, b.repo.URL, "key", "remove", added)
	})
	local, remote := objectsByType(b.repo.URL), objectsByType(f.dir())
	for _, typ := range deleteOrder {
		n := 0
		for name := range remote[typ] {
			if !local[typ][name] {
				n++
			}
		}
		if n == 0 {
			t.Fatalf("nothing of %s/ to delete: the test would prove nothing", typ)
		}
	}
	return b, f
}

// TestPropagationOrderRandomStops: delete propagation stopped at random
// points inside every delete stage (and with a small delete bound) leaves
// the friend's copy a valid restic repository after every stop (restic
// check), and the stages run in the order snapshots, index, data, keys
// (contracts §21.8.2, §21.14).
func TestPropagationOrderRandomStops(t *testing.T) {
	b, f := prunedCopy(t)
	f.resetRequests()
	checks := 0
	for round := 0; ; round++ {
		if round > 200 {
			t.Fatal("propagation did not finish")
		}
		ctx, cancel := context.WithCancel(context.Background())
		cfg := f.config(b.repo.URL)
		cfg.Delete, cfg.Pruned = true, b.wasPruned
		cfg.Uploads = 1 + mrand.IntN(2)
		if mrand.IntN(3) == 0 {
			cfg.MaxDeletes = 3
		}
		stopAfter := 1 + mrand.IntN(4)
		var n atomic.Int32
		cfg.afterDelete = func(string) {
			if int(n.Add(1)) >= stopAfter {
				cancel()
			}
		}
		res, err := Round(ctx, cfg)
		cancel()
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("round %d: %v", round, err)
		}
		if err := b.check(f.dir()); err != nil {
			t.Fatalf("the copy is not a valid repository after %d deletes of round %d: %v", n.Load(), round, err)
		}
		checks++
		if res.Propagated {
			break
		}
	}
	// The order: no delete of a type after one of a later type.
	rank := map[string]int{}
	for i, typ := range deleteOrder {
		rank[typ] = i
	}
	last := -1
	for _, r := range f.requests() {
		if !strings.HasPrefix(r, "DELETE ") {
			continue
		}
		typ := strings.Split(strings.TrimPrefix(r, "DELETE /sets/"+setID+"/"), "/")[0]
		if rank[typ] < last {
			t.Fatalf("a delete of %s/ after a later stage: %s", typ, r)
		}
		last = rank[typ]
		if typ == "config" || typ == "locks" {
			t.Fatalf("deleted %s", r)
		}
	}
	if last != rank["keys"] {
		t.Fatal("no key was deleted")
	}
	// The copy now equals the local repository; what left it is held.
	local, remote := objects(b.repo.URL), objects(f.dir())
	if m := missing(local, remote); len(m) > 0 {
		t.Errorf("the copy lacks %v", m)
	}
	if m := missing(remote, local); len(m) > 0 {
		t.Errorf("the copy still holds %v", m)
	}
	held := objects(filepath.Join(f.area.Dir(), storage.HoldDir, setID))
	if len(held) == 0 {
		t.Error("nothing went to the friend's hold")
	}
	// A further round deletes nothing and is propagated at once.
	f.resetRequests()
	cfg := f.config(b.repo.URL)
	cfg.Delete, cfg.Pruned = true, b.wasPruned
	res, err := Round(context.Background(), cfg)
	if err != nil || !res.Propagated || res.Deleted != 0 || res.ExtraRemote != 0 {
		t.Fatalf("round after propagation: %+v %v", res, err)
	}
	t.Logf("%d stopped rounds checked", checks)
}

// TestPropagationPreconditions: without Delete nothing is deleted but the
// extra objects are counted; with a local corrupt file (P3) or without a
// local snapshot (P4) no delete is sent.
func TestPropagationPreconditions(t *testing.T) {
	b, f := prunedCopy(t)
	noDeletes := func() {
		t.Helper()
		for _, r := range f.requests() {
			if strings.HasPrefix(r, "DELETE") {
				t.Fatalf("deleted: %s", r)
			}
		}
	}
	f.resetRequests()
	res, err := Round(context.Background(), f.config(b.repo.URL))
	if err != nil || res.ExtraRemote == 0 || res.Deleted != 0 || res.Propagated {
		t.Fatalf("without Delete: %+v %v", res, err)
	}
	noDeletes()

	// P3: a local file is corrupt.
	local := objects(b.repo.URL)
	var idx string
	for name, rel := range local {
		if strings.HasPrefix(rel, "index/") {
			idx = rel
			_ = name
		}
	}
	orig, _ := os.ReadFile(filepath.Join(b.repo.URL, idx))
	overwrite(t, filepath.Join(b.repo.URL, idx), []byte("damaged"))
	// Remove it on the friend too so that the round tries to read it.
	os.Remove(filepath.Join(f.dir(), idx))
	cfg := f.config(b.repo.URL)
	cfg.Delete, cfg.Pruned = true, b.wasPruned
	res, err = Round(context.Background(), cfg)
	if err != nil || res.DeleteSkipped != "not complete" || len(res.Corrupt) != 1 {
		t.Fatalf("with a corrupt local file: %+v %v", res, err)
	}
	noDeletes()
	overwrite(t, filepath.Join(b.repo.URL, idx), orig)

	// P4: no local snapshot.
	snaps, _ := os.ReadDir(filepath.Join(b.repo.URL, "snapshots"))
	aside := t.TempDir()
	for _, s := range snaps {
		os.Rename(filepath.Join(b.repo.URL, "snapshots", s.Name()), filepath.Join(aside, s.Name()))
	}
	res, err = Round(context.Background(), cfg)
	if err != nil || res.DeleteSkipped != "no local snapshot" {
		t.Fatalf("without a local snapshot: %+v %v", res, err)
	}
	noDeletes()
}

// TestRepair: a pack the friend holds damaged (same size) and a snapshot
// of another size are deleted there and uploaded again; a name the
// friend's scrub reported but that is intact is not touched; without
// AllowRepair the damage is only reported (contracts §21.8.4).
func TestRepair(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(3, 200_000)
	b.backup()
	if res, err := Round(context.Background(), f.config(b.repo.URL)); err != nil || !res.Complete {
		t.Fatalf("%+v %v", res, err)
	}
	remote := objects(f.dir())
	var pack, snap, idx string
	for _, rel := range remote {
		switch {
		case strings.HasPrefix(rel, "data/") && pack == "":
			pack = rel
		case strings.HasPrefix(rel, "snapshots/"):
			snap = rel
		case strings.HasPrefix(rel, "index/"):
			idx = rel
		}
	}
	// Damage the pack (same size) and the snapshot (other size) there.
	p := filepath.Join(f.dir(), pack)
	fi, _ := os.Stat(p)
	os.WriteFile(p, make([]byte, fi.Size()), 0o600)
	os.WriteFile(filepath.Join(f.dir(), snap), []byte("short"), 0o600)
	name := func(rel string) string {
		parts := strings.Split(rel, "/")
		return parts[0] + "/" + parts[len(parts)-1]
	}

	// Without AllowRepair: reported only.
	cfg := f.config(b.repo.URL)
	cfg.Repair = []string{name(pack)}
	res, err := Round(context.Background(), cfg)
	if err != nil || res.Repaired != 0 || !slices.Contains(res.RemoteDamaged, snap) {
		t.Fatalf("without repair: %+v %v", res, err)
	}
	f.resetRequests()
	cfg.AllowRepair = true
	cfg.Repair = []string{name(pack), name(idx)} // the index is intact
	res, err = Round(context.Background(), cfg)
	if err != nil || res.Repaired != 2 || !res.Complete {
		t.Fatalf("repair: %+v %v\n%v", res, err, f.requests())
	}
	if err := b.check(f.dir()); err != nil {
		t.Fatalf("check after the repair: %v", err)
	}
	deletes := 0
	for _, r := range f.requests() {
		if strings.HasPrefix(r, "DELETE") {
			deletes++
			if strings.Contains(r, "/index/") {
				t.Errorf("an intact reported object was repaired: %s", r)
			}
		}
	}
	if deletes != 2 {
		t.Errorf("%d deletes, want 2", deletes)
	}
	// The damaged copies went through the friend's hold and were dropped
	// there by the verified re-upload (contracts §21.4.6).
	if held := objects(filepath.Join(f.area.Dir(), storage.HoldDir, setID)); len(held) != 0 {
		t.Errorf("held %v", held)
	}
	// A locally damaged object is never repaired (nor deleted there).
	overwrite(t, filepath.Join(b.repo.URL, idx), []byte("bad"))
	overwrite(t, filepath.Join(f.dir(), idx), []byte("bad there"))
	f.resetRequests()
	res, err = Round(context.Background(), cfg)
	if err != nil || len(res.Corrupt) != 1 || res.Repaired != 0 {
		t.Fatalf("local damage: %+v %v", res, err)
	}
	for _, r := range f.requests() {
		if strings.HasPrefix(r, "DELETE") {
			t.Errorf("deleted with the local copy damaged: %s", r)
		}
	}
}

// TestPurgeRoundRandomStops: a set purge stopped at random points leaves
// a valid repository after every stop until it is empty; config and locks
// stay (contracts §21.6.2).
func TestPurgeRoundRandomStops(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(3, 200_000)
	b.backup()
	os.RemoveAll(b.src)
	b.addFiles(2, 100_000)
	b.backup()
	if res, err := Round(context.Background(), f.config(b.repo.URL)); err != nil || !res.Complete {
		t.Fatalf("%+v %v", res, err)
	}
	for round := 0; ; round++ {
		if round > 100 {
			t.Fatal("purge did not finish")
		}
		ctx, cancel := context.WithCancel(context.Background())
		stopAfter := 1 + mrand.IntN(3)
		var n atomic.Int32
		cfg := PurgeConfig{RemoteURL: f.url(), Client: f.srv.Client(), MaxDeletes: 1 + mrand.IntN(5),
			afterDelete: func(string) {
				if int(n.Add(1)) >= stopAfter {
					cancel()
				}
			}}
		res, err := PurgeRound(ctx, cfg)
		cancel()
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("purge round %d: %v", round, err)
		}
		if res.Gone {
			break
		}
		// While keys remain, the copy is a valid repository (once the
		// keys go, restic cannot open it at all, which is the end).
		if len(objectsByType(f.dir())["keys"]) > 0 {
			if err := b.check(f.dir()); err != nil {
				t.Fatalf("not a valid repository after purge round %d: %v", round, err)
			}
		}
	}
	left := objects(f.dir())
	if len(left) != 1 || left["config"] == "" {
		t.Fatalf("left on the friend: %v", left)
	}
	// A set that does not exist there is gone at once.
	res, err := PurgeRound(context.Background(), PurgeConfig{RemoteURL: f.srv.URL + "/sets/" + strings.Repeat("ab", 16), Client: f.srv.Client()})
	if err != nil || !res.Gone || !res.Missing {
		t.Fatalf("missing set: %+v %v", res, err)
	}
}

// TestPropagationWaitsForRemoteDamage: deletes wait while the friend
// holds a damaged copy of a kept local object that this round did not
// repair: one of another size (RemoteDamaged), and one of the right size
// that the friend's scrub reported (not listed in RemoteDamaged). With
// repair on, both are repaired and the deletes run (contracts §21.8.2 P3;
// review finding: the delete stage ignored remote damage).
func TestPropagationWaitsForRemoteDamage(t *testing.T) {
	b, f := prunedCopy(t)
	local := objectsByType(b.repo.URL)
	var idx, pack string
	for _, rel := range objects(b.repo.URL) {
		typ, _, _ := strings.Cut(rel, "/")
		switch {
		case typ == "index" && idx == "":
			idx = rel
		case typ == "data" && pack == "":
			pack = rel
		}
	}
	if idx == "" || pack == "" || len(local["snapshots"]) == 0 {
		t.Fatal("no kept index or pack")
	}
	name := func(rel string) string {
		parts := strings.Split(rel, "/")
		return parts[0] + "/" + parts[len(parts)-1]
	}
	noDeletes := func(what string) {
		t.Helper()
		for _, r := range f.requests() {
			if strings.HasPrefix(r, "DELETE") {
				t.Fatalf("%s: deleted %s", what, r)
			}
		}
	}
	cfg := f.config(b.repo.URL)
	cfg.Delete, cfg.Pruned = true, b.wasPruned

	// Another size there, repair off.
	orig, err := os.ReadFile(filepath.Join(b.repo.URL, idx))
	if err != nil {
		t.Fatal(err)
	}
	overwrite(t, filepath.Join(f.dir(), idx), []byte("shorter"))
	f.resetRequests()
	res, err := Round(context.Background(), cfg)
	if err != nil || res.DeleteSkipped != "not complete" || res.Propagated || !slices.Contains(res.RemoteDamaged, idx) {
		t.Fatalf("other size there: %+v %v", res, err)
	}
	noDeletes("other size there")
	overwrite(t, filepath.Join(f.dir(), idx), orig)

	// The right size, found damaged by an earlier round (KnownDamaged),
	// repair off: the default branch, not listed in RemoteDamaged before
	// the spot-check. (Through the daemon, repair is always on; this is
	// the path of damage beyond the repair budget.)
	p := filepath.Join(f.dir(), pack)
	fi, _ := os.Stat(p)
	overwrite(t, p, make([]byte, fi.Size()))
	cfg.KnownDamaged = []string{pack}
	f.resetRequests()
	res, err = Round(context.Background(), cfg)
	if err != nil || res.DeleteSkipped != "not complete" || res.Propagated {
		t.Fatalf("same size, known damaged, not repaired: %+v %v", res, err)

	}
	noDeletes("same size, known damaged, not repaired")

	// Repair on: repaired, then the deletes run and the copy stays valid.
	cfg.Repair = []string{name(pack)}
	cfg.AllowRepair = true
	res, err = Round(context.Background(), cfg)
	if err != nil || res.Repaired == 0 || !res.Propagated || res.Deleted == 0 || res.DeleteSkipped != "" {
		t.Fatalf("with repair: %+v %v", res, err)
	}
	if err := b.check(f.dir()); err != nil {
		t.Fatalf("check after repair and deletes: %v", err)
	}
}
