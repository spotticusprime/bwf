package mirror

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Tests added after the slice 2 review: damage on the friend, the
// spot-check, deadlines, listing memory, hashing of every object type and
// the local listing order.

// flipByte changes one byte of a file in place (same size).
func flipByte(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)/2] ^= 0x01
	os.Chmod(path, 0o600)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// relsOf returns the relative paths of the objects of one type under dir.
func relsOf(dir, typ string) []string {
	var out []string
	for _, rel := range objects(dir) {
		if strings.HasPrefix(rel, typ+"/") {
			out = append(out, rel)
		}
	}
	slices.Sort(out)
	return out
}

// TestRoundRemoteDamagedIsNotComplete: a pack the friend holds with
// another size (truncated there) is reported and the round is not
// complete; a damaged snapshot there is never named as the newest
// snapshot mirrored.
func TestRoundRemoteDamagedIsNotComplete(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(5, 200_000)
	b.backup()
	res, err := Round(context.Background(), f.config(b.repo.URL))
	if err != nil || !res.Complete || res.NewestSnapshot == "" {
		t.Fatalf("first round: %+v %v", res, err)
	}
	pack := relsOf(f.dir(), "data")[0]
	os.Chmod(filepath.Join(f.dir(), pack), 0o600)
	if err := os.Truncate(filepath.Join(f.dir(), pack), 100); err != nil {
		t.Fatal(err)
	}
	res, err = Round(context.Background(), f.config(b.repo.URL))
	if err != nil || res.Complete || !slices.Contains(res.RemoteDamaged, pack) {
		t.Fatalf("truncated pack there: complete %v damaged %v err %v", res.Complete, res.RemoteDamaged, err)
	}
	if res.NewestSnapshot == "" {
		t.Error("an intact snapshot there is no longer named")
	}
	// The snapshot truncated there: no newest snapshot mirrored.
	snap := relsOf(f.dir(), "snapshots")[0]
	os.Chmod(filepath.Join(f.dir(), snap), 0o600)
	os.Truncate(filepath.Join(f.dir(), snap), 10)
	res, err = Round(context.Background(), f.config(b.repo.URL))
	if err != nil || res.Complete || res.NewestSnapshot != "" || !slices.Contains(res.RemoteDamaged, snap) {
		t.Fatalf("truncated snapshot there: %+v %v", res, err)
	}
}

// TestRoundSpotCheck: content the friend holds with the right size but
// wrong bytes, or lists but does not serve, is found by the spot-check;
// an intact copy passes it.
func TestRoundSpotCheck(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(5, 200_000)
	b.backup()
	if _, err := Round(context.Background(), f.config(b.repo.URL)); err != nil {
		t.Fatal(err)
	}
	// Intact: the newest snapshot and two small objects are checked.
	cfg := f.config(b.repo.URL)
	cfg.SpotCheckData = true
	res, err := Round(context.Background(), cfg)
	if err != nil || !res.Complete || len(res.SpotChecked) < 3 {
		t.Fatalf("intact copy: %+v %v", res, err)
	}
	var sawSnap, sawPack bool
	for _, rel := range res.SpotChecked {
		sawSnap = sawSnap || strings.HasPrefix(rel, "snapshots/")
		sawPack = sawPack || strings.HasPrefix(rel, "data/")
	}
	if !sawSnap || !sawPack {
		t.Errorf("spot-checked %v: want the newest snapshot and a pack", res.SpotChecked)
	}
	// Same size, other bytes: the newest snapshot is always checked.
	snap := relsOf(f.dir(), "snapshots")[0]
	flipByte(t, filepath.Join(f.dir(), snap))
	res, err = Round(context.Background(), f.config(b.repo.URL))
	if err != nil || res.Complete || !slices.Contains(res.RemoteDamaged, snap) {
		t.Fatalf("altered snapshot there: %+v %v", res, err)
	}
	// Every index altered there: found when the spot-check reaches them.
	for _, rel := range relsOf(f.dir(), "index") {
		flipByte(t, filepath.Join(f.dir(), rel))
	}
	cfg = f.config(b.repo.URL)
	cfg.SpotChecks = 1000
	res, err = Round(context.Background(), cfg)
	for _, rel := range relsOf(f.dir(), "index") {
		if !slices.Contains(res.RemoteDamaged, rel) {
			t.Errorf("altered %s there not found: %+v %v", rel, res.RemoteDamaged, err)
		}
	}
	// Damage found once stays found: with no random picks at all, the
	// objects found damaged before are checked again (a review found that
	// the next round, picking other files, called the copy intact).
	cfg = f.config(b.repo.URL)
	cfg.SpotChecks = -1
	cfg.KnownDamaged = res.RemoteDamaged
	again, err := Round(context.Background(), cfg)
	if err != nil || again.Complete || !slices.Equal(again.RemoteDamaged, res.RemoteDamaged) || again.NewestSnapshot == filepath.Base(snap) {
		t.Errorf("known damage: %+v %v, want %v", again, err, res.RemoteDamaged)
	}
	// Listed but not served (404).
	f2 := newFriend(t, 1<<30)
	if _, err := Round(context.Background(), f2.config(b.repo.URL)); err != nil {
		t.Fatal(err)
	}
	snap2 := relsOf(f2.dir(), "snapshots")[0]
	f2.setHook(func(r *http.Request) (bool, int) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+filepath.Base(snap2)) {
			return false, http.StatusNotFound
		}
		return true, 0
	})
	res, err = Round(context.Background(), f2.config(b.repo.URL))
	if err != nil || res.Complete || !slices.Contains(res.RemoteDamaged, snap2) {
		t.Fatalf("listed but not served: %+v %v", res, err)
	}
}

// TestRoundDeadlines: a friend that answers a listing or the config a
// byte at a time (or not at all after the headers) ends the round with an
// error once the deadline passes, instead of holding it for ever.
func TestRoundDeadlines(t *testing.T) {
	b := newBox(t)
	b.addFiles(2, 10_000)
	b.backup()
	trickle := func(w http.ResponseWriter, r *http.Request, first string) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(first))
		w.(http.Flusher).Flush()
		for range 60 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Second):
			}
			w.Write([]byte(" "))
			w.(http.Flusher).Flush()
		}
	}
	// stall answers nothing until the request is abandoned.
	stall := func(w http.ResponseWriter, r *http.Request, _ string) {
		io.Copy(io.Discard, r.Body) // then the server notices a closed connection
		select {
		case <-r.Context().Done():
		case <-time.After(60 * time.Second):
		}
	}
	isObject := func(typ string) func(string) bool {
		return func(p string) bool {
			i := strings.LastIndex(p, "/"+typ+"/")
			return i >= 0 && len(p)-i-len(typ)-2 == 64
		}
	}
	for _, tc := range []struct {
		name   string
		method string
		match  func(path string) bool
		answer func(w http.ResponseWriter, r *http.Request, first string)
		body   string
		fresh  bool // the friend holds nothing yet
	}{
		{"listing", http.MethodGet, func(p string) bool { return strings.HasSuffix(p, "/keys/") }, trickle, "[", false},
		{"config", http.MethodGet, func(p string) bool { return strings.HasSuffix(p, "/config") }, trickle, "", false},
		// The newest snapshot is always spot-checked.
		{"spot-check read", http.MethodGet, isObject("snapshots"), trickle, "{", false},
		{"upload", http.MethodPost, isObject("keys"), stall, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFriend(t, 1<<30)
			if !tc.fresh {
				if _, err := Round(context.Background(), f.config(b.repo.URL)); err != nil {
					t.Fatal(err)
				}
			}
			f.setRaw(func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == tc.method && tc.match(r.URL.Path) {
					tc.answer(w, r, tc.body)
					return true
				}
				return false
			})
			cfg := f.config(b.repo.URL)
			// A transfer may take Request plus its size at MinRate: about
			// 2 s here.
			cfg.Timeouts = Timeouts{Request: 2 * time.Second, List: 2 * time.Second, MinRate: 1 << 30}
			start := time.Now()
			_, err := Round(context.Background(), cfg)
			if err == nil || time.Since(start) > 20*time.Second {
				t.Fatalf("round with a trickling friend: %v after %s", err, time.Since(start))
			}
			if !strings.Contains(err.Error(), "did not") {
				t.Errorf("error does not say the friend was too slow: %v", err)
			}
		})
	}
}

// TestRoundListingKeepsOnlyLocalNames: of the names the friend lists that
// do not exist here at most MaxDeletes are kept (memory follows the local
// repository and the delete bound, not the friend), all are counted, and
// an absurdly long listing entry is refused.
func TestRoundListingKeepsOnlyLocalNames(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(2, 10_000)
	b.backup()
	extra := 50_000
	f.setRaw(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/data/") {
			return false
		}
		w.Header().Set("Content-Type", mimeV2)
		w.Write([]byte("["))
		for i := range extra {
			fmt.Fprintf(w, `{"name":"%064x","size":1},`, i)
		}
		w.Write([]byte(`{"name":"` + strings.Repeat("0", 64) + `","size":1}]`))
		return true
	})
	m := &round{cfg: f.config(b.repo.URL), res: Result{Present: map[string]bool{}}}
	m.cfg.Timeouts = m.cfg.Timeouts.withDefaults()
	if err := m.listLocal(); err != nil {
		t.Fatal(err)
	}
	local := map[string]bool{}
	for _, o := range m.local["data"] {
		local[o.name] = true
	}
	got, err := listRemote(context.Background(), m.cfg.Client, m.cfg.RemoteURL, m.cfg.Timeouts.List, "data", local, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.kept) != 0 || len(got.extra) != 100 || got.extraTotal != extra { // the last entry repeats the first name
		t.Errorf("kept %d local names, %d others (counted %d), want 0, 100, %d", len(got.kept), len(got.extra), got.extraTotal, extra)
	}
	f.setRaw(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/data/") {
			return false
		}
		w.Write([]byte(`[{"name":"` + strings.Repeat("}", 1<<20) + `","size":1}]`))
		return true
	})
	if _, err := listRemote(context.Background(), m.cfg.Client, m.cfg.RemoteURL, m.cfg.Timeouts.List, "data", local, nil, 100); !errors.Is(err, errListingEntry) {
		t.Errorf("a 1 MiB entry: %v, want %v", err, errListingEntry)
	}
}

// TestRoundHashesEveryType: a damaged local index or snapshot file (same
// size, so only the hash can tell) is never sent, like a damaged pack.
func TestRoundHashesEveryType(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(3, 100_000)
	b.backup()
	b.addFiles(1, 100_000)
	b.backup()
	idx := relsOf(b.repo.URL, "index")[0]
	snap := relsOf(b.repo.URL, "snapshots")[0]
	flipByte(t, filepath.Join(b.repo.URL, idx))
	flipByte(t, filepath.Join(b.repo.URL, snap))
	res, err := Round(context.Background(), f.config(b.repo.URL))
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{idx, snap} {
		if !slices.Contains(res.Corrupt, rel) {
			t.Errorf("%s not reported corrupt: %v", rel, res.Corrupt)
		}
		if _, err := os.Stat(filepath.Join(f.dir(), rel)); err == nil {
			t.Errorf("the damaged %s was sent", rel)
		}
	}
}

// TestRoundListOrderDuringBackup: a backup that runs right after data/ was
// listed adds packs, an index and a snapshot. Because snapshots/ and
// index/ are listed before data/, the round sends none of the new index
// or snapshot, so the copy stays a valid repository (restic check). With
// the listing order reversed, the new index would be sent without its
// packs.
func TestRoundListOrderDuringBackup(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(3, 100_000)
	b.backup()
	cfg := f.config(b.repo.URL)
	ran := false
	cfg.afterList = func(typ string) {
		if typ == "data" && !ran {
			ran = true
			b.addFiles(3, 100_000)
			b.backup()
		}
	}
	if _, err := Round(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Fatal("the backup did not run during the round")
	}
	if err := b.check(f.dir()); err != nil {
		t.Fatalf("the copy right after the round: %v", err)
	}
}

// TestRoundKnownDamagedNewestSnapshot: when the newest snapshot on the
// friend is known to be damaged, the newest intact one is the one checked
// and reported as mirrored.
func TestRoundKnownDamagedNewestSnapshot(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(2, 20_000)
	b.backup()
	if _, err := Round(context.Background(), f.config(b.repo.URL)); err != nil {
		t.Fatal(err)
	}
	older := relsOf(f.dir(), "snapshots")[0]
	b.addFiles(2, 20_000)
	b.backup()
	if _, err := Round(context.Background(), f.config(b.repo.URL)); err != nil {
		t.Fatal(err)
	}
	var newest string
	for _, rel := range relsOf(f.dir(), "snapshots") {
		if rel != older {
			newest = rel
		}
	}
	flipByte(t, filepath.Join(f.dir(), newest))
	cfg := f.config(b.repo.URL)
	cfg.SpotChecks = -1
	cfg.KnownDamaged = []string{newest}
	res, err := Round(context.Background(), cfg)
	if err != nil || !slices.Equal(res.RemoteDamaged, []string{newest}) || !slices.Contains(res.SpotChecked, older) || res.NewestSnapshot != filepath.Base(older) {
		t.Errorf("newest known damaged: %+v %v", res, err)
	}
}
