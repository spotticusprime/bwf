package mirror

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/backupwithfriends/bwf/internal/restic"
	"github.com/backupwithfriends/bwf/internal/restic/restictest"
	"github.com/backupwithfriends/bwf/internal/storage"
)

const (
	pairingID = "0123456789abcdef0123456789abcdef"
	setID     = "fedcba98765432100123456789abcdef"
	password  = "C0XzDSZbr5VmwtiC33zHpGp4qjpVihaxVq0WV261_Ew"
)

// friend is a friend's storage service for this box: one area, served by
// bwf's own storage code over HTTP, with every request recorded.
type friend struct {
	t    *testing.T
	area *storage.Repo
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []string
	// hook, if set, sees every request before it is served; returning
	// false answers it with status (no serve).
	hook func(r *http.Request) (serve bool, status int)
	// raw, if set, may answer a request itself (returning true).
	raw func(w http.ResponseWriter, r *http.Request) bool
}

func newFriend(t *testing.T, quota uint64) *friend {
	t.Helper()
	svc, err := storage.New(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	area, err := svc.Add(context.Background(), pairingID, netip.MustParseAddr("fd00::1"), storage.Policy{QuotaBytes: quota}, storage.HoldRule{}, storage.Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	f := &friend{t: t, area: area}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.reqs = append(f.reqs, r.Method+" "+r.URL.Path)
		hook, raw := f.hook, f.raw
		f.mu.Unlock()
		if raw != nil && raw(w, r) {
			return
		}
		if hook != nil {
			if serve, status := hook(r); !serve {
				w.WriteHeader(status)
				return
			}
		}
		area.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// setHook and setRaw replace the hooks under the lock: a request of an
// earlier round can still be in flight and reading them.
func (f *friend) setHook(h func(r *http.Request) (bool, int)) {
	f.mu.Lock()
	f.hook = h
	f.mu.Unlock()
}

func (f *friend) setRaw(h func(w http.ResponseWriter, r *http.Request) bool) {
	f.mu.Lock()
	f.raw = h
	f.mu.Unlock()
}

func (f *friend) url() string { return f.srv.URL + "/sets/" + setID }
func (f *friend) dir() string { return filepath.Join(f.area.Dir(), "sets", setID) }

func (f *friend) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

func (f *friend) resetRequests() {
	f.mu.Lock()
	f.reqs = nil
	f.mu.Unlock()
}

func (f *friend) config(local string) Config {
	return Config{LocalDir: local, RemoteURL: f.url(), Client: f.srv.Client()}
}

// box is this box's side: a local repository made by the real restic.
type box struct {
	t    *testing.T
	r    *restic.Restic
	repo restic.Repo
	src  string
	// pruned is what retention recorded: the daemon's prune log.
	pruned map[string]struct{}
}

// retention runs fn (a forget, a prune, a key removal) and records what
// it removed from the local repository, as the daemon does around its
// retention (contracts §21.8.5).
func (b *box) retention(fn func()) {
	b.t.Helper()
	before, err := LocalObjects(b.repo.URL)
	if err != nil {
		b.t.Fatal(err)
	}
	fn()
	after, err := LocalObjects(b.repo.URL)
	if err != nil {
		b.t.Fatal(err)
	}
	if b.pruned == nil {
		b.pruned = map[string]struct{}{}
	}
	for n := range before {
		if _, ok := after[n]; !ok {
			b.pruned[n] = struct{}{}
		}
	}
}

// wasPruned is Config.Pruned for this box.
func (b *box) wasPruned(typ, name string) bool {
	_, ok := b.pruned[typ+"/"+name]
	return ok
}

func newBox(t *testing.T) *box {
	t.Helper()
	bin := restictest.Find(t)
	dir := t.TempDir()
	r, err := restic.Probe(context.Background(), bin, restic.Env{CacheDir: filepath.Join(dir, "cache"), TempDir: dir, Home: dir})
	if err != nil {
		t.Fatal(err)
	}
	b := &box{t: t, r: r, repo: restic.Repo{URL: filepath.Join(dir, "repo"), Password: password}, src: filepath.Join(dir, "src")}
	if err := r.Init(context.Background(), b.repo); err != nil {
		t.Fatal(err)
	}
	return b
}

func (b *box) addFiles(n, size int) {
	b.t.Helper()
	for range n {
		buf := make([]byte, size)
		rand.Read(buf)
		name := filepath.Join(b.src, hex.EncodeToString(buf[:8]))
		os.MkdirAll(b.src, 0o755)
		if err := os.WriteFile(name, buf, 0o644); err != nil {
			b.t.Fatal(err)
		}
	}
}

func (b *box) backup() {
	b.t.Helper()
	if _, err := b.r.Backup(context.Background(), b.repo, restic.BackupOptions{Host: "bwf", Sources: []string{b.src}}); err != nil {
		b.t.Fatal(err)
	}
}

// check runs restic check on a repository directory with the password.
func (b *box) check(dir string) error {
	return b.r.Check(context.Background(), restic.Repo{URL: dir, Password: password}, "")
}

// objects returns the restic object names under dir (config included).
func objects(dir string) map[string]string {
	out := map[string]string{}
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if rel == "config" {
			out["config"] = rel
		} else if top, _, _ := strings.Cut(rel, "/"); slices.Contains([]string{"data", "index", "keys", "snapshots"}, top) && ValidObjectName(d.Name()) {
			out[d.Name()] = rel
		}
		return nil
	})
	return out
}

func missing(want, have map[string]string) []string {
	var out []string
	for n := range want {
		if _, ok := have[n]; !ok {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

func TestRoundCopiesAndIsIdempotent(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(5, 300_000)
	b.backup()
	var progressCalls atomic.Int32
	cfg := f.config(b.repo.URL)
	cfg.Progress = func(int, int64) { progressCalls.Add(1) }
	res, err := Round(context.Background(), cfg)
	if err != nil || !res.Complete || res.FilesBehind != 0 || res.Uploaded != res.Listed {
		t.Fatalf("first round: %+v %v", res, err)
	}
	if m := missing(objects(b.repo.URL), objects(f.dir())); len(m) > 0 {
		t.Fatalf("missing on the friend: %v", m)
	}
	if res.NewestSnapshot == "" || res.NewestSnapshotAt.IsZero() || progressCalls.Load() == 0 {
		t.Errorf("newest snapshot %q at %v, %d progress calls", res.NewestSnapshot, res.NewestSnapshotAt, progressCalls.Load())
	}
	if err := b.check(f.dir()); err != nil {
		t.Fatalf("restic check on the copy: %v", err)
	}
	// A second round sends nothing: listings only.
	f.resetRequests()
	res2, err := Round(context.Background(), f.config(b.repo.URL))
	if err != nil || !res2.Complete || res2.Uploaded != 0 {
		t.Fatalf("second round: %+v %v", res2, err)
	}
	for _, r := range f.requests() {
		if !strings.HasPrefix(r, "GET ") {
			t.Errorf("an idle round sent %s", r)
		}
	}
}

// TestRoundOrder: config first, then every key, then every pack, then
// every index, then every snapshot; nothing but restic objects; never a
// delete or a lock.
func TestRoundOrder(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(4, 200_000)
	b.backup()
	b.addFiles(3, 200_000)
	b.backup()
	// Stray files restic or rest-server leave around, and junk.
	junk := []string{
		"data/" + strings.Repeat("ab", 1)[:2] + "/" + strings.Repeat("ab", 32) + "-tmp-3",
		"index/" + strings.Repeat("cd", 32) + ".rest-server-temp",
		"snapshots/README",
		"locks/" + strings.Repeat("ef", 32),
	}
	for _, j := range junk {
		p := filepath.Join(b.repo.URL, filepath.FromSlash(j))
		os.MkdirAll(filepath.Dir(p), 0o700)
		os.WriteFile(p, []byte("not an object"), 0o600)
	}
	res, err := Round(context.Background(), f.config(b.repo.URL))
	if err != nil || !res.Complete || len(res.Corrupt) != 0 {
		t.Fatalf("round: %+v %v", res, err)
	}
	stage := map[string]int{"config": 0, "keys": 1, "data": 2, "index": 3, "snapshots": 4}
	last := -1
	for _, r := range f.requests() {
		method, path, _ := strings.Cut(r, " ")
		if method == http.MethodDelete || strings.Contains(path, "/locks/") {
			t.Errorf("forbidden request %s", r)
		}
		if method != http.MethodPost || strings.HasSuffix(path, "/") {
			continue
		}
		rest := strings.TrimPrefix(path, "/sets/"+setID+"/")
		typ, name, _ := strings.Cut(rest, "/")
		if typ != "config" && !ValidObjectName(name) {
			t.Errorf("uploaded a non-object %s", r)
		}
		s, ok := stage[typ]
		if !ok {
			t.Errorf("unexpected upload %s", r)
			continue
		}
		if s < last {
			t.Errorf("upload %s after a later stage", r)
		}
		last = s
	}
	for _, j := range junk {
		if _, err := os.Stat(filepath.Join(f.dir(), filepath.FromSlash(j))); err == nil {
			t.Errorf("junk %s reached the friend", j)
		}
	}
}

// TestRoundAddOnly: after a local forget --prune the copy keeps every old
// object and stays a valid repository that restores the newest snapshot
// (post-prune divergence).
func TestRoundAddOnly(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(3, 300_000)
	b.backup()
	if _, err := Round(context.Background(), f.config(b.repo.URL)); err != nil {
		t.Fatal(err)
	}
	before := objects(f.dir())
	// Replace everything: the old packs become unused.
	os.RemoveAll(b.src)
	b.addFiles(3, 300_000)
	b.backup()
	if err := b.r.ForgetPrune(context.Background(), b.repo, restic.Retention{KeepDaily: 1}); err != nil {
		t.Fatal(err)
	}
	if len(missing(before, objects(b.repo.URL))) == 0 {
		t.Fatal("the prune removed nothing locally")
	}
	f.resetRequests()
	res, err := Round(context.Background(), f.config(b.repo.URL))
	if err != nil || !res.Complete {
		t.Fatalf("round after prune: %+v %v", res, err)
	}
	for _, r := range f.requests() {
		if strings.HasPrefix(r, "DELETE") {
			t.Errorf("the round deleted: %s", r)
		}
	}
	after := objects(f.dir())
	if m := missing(before, after); len(m) > 0 {
		t.Errorf("the copy lost %v", m)
	}
	if m := missing(objects(b.repo.URL), after); len(m) > 0 {
		t.Errorf("the copy lacks %v", m)
	}
	if err := b.check(f.dir()); err != nil {
		t.Fatalf("check after a pruned round: %v", err)
	}
	snaps, err := b.r.Snapshots(context.Background(), restic.Repo{URL: f.dir(), Password: password})
	if err != nil || len(snaps) != 2 {
		t.Fatalf("the copy holds %d snapshots (%v), want 2: the forgotten one stays", len(snaps), err)
	}
	target := t.TempDir()
	if err := b.r.Restore(context.Background(), restic.Repo{URL: f.dir(), Password: password}, "latest", target, nil); err != nil {
		t.Fatalf("restore from the copy: %v", err)
	}
	ents, _ := os.ReadDir(b.src)
	for _, e := range ents {
		want, _ := os.ReadFile(filepath.Join(b.src, e.Name()))
		got, err := os.ReadFile(filepath.Join(restoredAt(target, b.src), e.Name()))
		if err != nil || string(got) != string(want) {
			t.Errorf("restored %s differs: %v", e.Name(), err)
		}
	}
}

// TestRoundDuringBackupStoppedAtRandom: rounds run while a backup adds
// files, and are stopped at random points. After every stop the copy is
// checked with restic: once its config and key are there it must always
// be a valid repository. No round reports corruption (restic's
// in-progress files are not objects).
func TestRoundDuringBackupStoppedAtRandom(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(3, 400_000)
	b.backup()

	done := make(chan error, 1)
	go func() {
		// Keep restic busy: several backups of a growing tree.
		var err error
		for i := 0; i < 4 && err == nil; i++ {
			b.addFiles(6, 1_000_000)
			_, err = b.r.Backup(context.Background(), b.repo, restic.BackupOptions{Host: "bwf", Sources: []string{b.src}})
		}
		done <- err
	}()
	checks := 0
	for running := true; running; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			running = false
		default:
		}
		ctx, cancel := context.WithCancel(context.Background())
		cfg := f.config(b.repo.URL)
		cfg.Uploads = 1 + mrand.IntN(2)
		stopAfter := mrand.IntN(6)
		var n atomic.Int32
		cfg.afterUpload = func(string) {
			if int(n.Add(1)) >= stopAfter {
				cancel()
			}
		}
		res, err := Round(ctx, cfg)
		cancel()
		if len(res.Corrupt) > 0 {
			t.Fatalf("a round during a backup reported corruption: %v", res.Corrupt)
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("round: %v", err)
		}
		if _, err := os.Stat(filepath.Join(f.dir(), "config")); err != nil {
			continue
		}
		if keys, _ := os.ReadDir(filepath.Join(f.dir(), "keys")); len(keys) == 0 {
			continue // the very first round stopped between config and key
		}
		if err := b.check(f.dir()); err != nil {
			t.Fatalf("the copy is not a valid repository after a stopped round (%d uploads): %v", n.Load(), err)
		}
		checks++
	}
	// Finally a full round, and the copy holds everything.
	res, err := Round(context.Background(), f.config(b.repo.URL))
	if err != nil || !res.Complete {
		t.Fatalf("final round: %+v %v", res, err)
	}
	if err := b.check(f.dir()); err != nil {
		t.Fatal(err)
	}
	if checks == 0 {
		t.Error("no intermediate copy was checked")
	}
	t.Logf("%d stopped rounds checked", checks)
}

// TestRoundResumes: a round cut off in the middle of the data uploads
// leaves what it sent; the next round sends only the rest.
func TestRoundResumes(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(30, 200_000) // several packs
	b.backup()
	ctx, cancel := context.WithCancel(context.Background())
	cfg := f.config(b.repo.URL)
	cfg.Uploads = 1
	var sent []string
	cfg.afterUpload = func(rel string) {
		sent = append(sent, rel)
		if strings.HasPrefix(rel, "data/") {
			cancel()
		}
	}
	res, err := Round(ctx, cfg)
	if !errors.Is(err, context.Canceled) || res.Complete || res.FilesBehind == 0 {
		t.Fatalf("cut round: %+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(f.dir(), "snapshots")); err == nil {
		if ents, _ := os.ReadDir(filepath.Join(f.dir(), "snapshots")); len(ents) > 0 {
			t.Error("a snapshot was sent before its packs")
		}
	}
	f.resetRequests()
	res2, err := Round(context.Background(), f.config(b.repo.URL))
	if err != nil || !res2.Complete {
		t.Fatalf("resumed round: %+v %v", res2, err)
	}
	if res2.Uploaded != res.FilesBehind {
		t.Errorf("resumed round uploaded %d, %d were behind", res2.Uploaded, res.FilesBehind)
	}
	for _, r := range f.requests() {
		for _, s := range sent {
			if strings.HasSuffix(r, "/"+s) && strings.HasPrefix(r, "POST") {
				t.Errorf("re-sent %s", s)
			}
		}
	}
	if err := b.check(f.dir()); err != nil {
		t.Fatal(err)
	}
}

// TestRoundQuotaFull: a friend that is full answers 507; the round stops
// with ErrQuotaFull, the friend stays within its quota, and the next
// round fails the same way without sending the data again.
func TestRoundQuotaFull(t *testing.T) {
	b := newBox(t)
	const quota = 400_000
	f := newFriend(t, quota)
	b.addFiles(4, 300_000)
	b.backup()
	res, err := Round(context.Background(), f.config(b.repo.URL))
	if !errors.Is(err, ErrQuotaFull) || res.Complete || res.FilesBehind == 0 {
		t.Fatalf("round on a full friend: %+v %v", res, err)
	}
	if used := f.area.UsedBytes(); used > quota {
		t.Errorf("the friend stores %d bytes, quota %d", used, quota)
	}
	f.resetRequests()
	_, err = Round(context.Background(), f.config(b.repo.URL))
	if !errors.Is(err, ErrQuotaFull) {
		t.Fatalf("second round: %v", err)
	}
	posts := 0
	for _, r := range f.requests() {
		if strings.HasPrefix(r, "POST") {
			posts++
		}
	}
	if posts > DefaultUploads {
		t.Errorf("the second round on a full friend made %d uploads", posts)
	}
	// The copy holds nothing beyond the pack stage: no index or snapshot
	// referring to packs that are not there.
	if ents, _ := os.ReadDir(filepath.Join(f.dir(), "index")); len(ents) > 0 {
		t.Error("an index was sent although packs were refused")
	}
}

// TestRoundLocalCorruption: a flipped byte and a truncated file are not
// sent, are reported, and do not stop the rest of the round (the copy is
// then as damaged as the local repository). Nothing local is touched.
func TestRoundLocalCorruption(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(30, 200_000)
	b.backup()
	var packs []string
	for name, rel := range objects(b.repo.URL) {
		if strings.HasPrefix(rel, "data/") {
			packs = append(packs, name)
		}
	}
	if len(packs) < 2 {
		t.Fatalf("only %d packs", len(packs))
	}
	slices.Sort(packs)
	rels := objects(b.repo.URL)
	flip := filepath.Join(b.repo.URL, rels[packs[0]])
	trunc := filepath.Join(b.repo.URL, rels[packs[1]])
	raw, _ := os.ReadFile(flip)
	raw[len(raw)/2] ^= 0x01
	os.Chmod(flip, 0o600)
	os.WriteFile(flip, raw, 0o600)
	os.Chmod(trunc, 0o600)
	os.Truncate(trunc, 100)
	res, err := Round(context.Background(), f.config(b.repo.URL))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{rels[packs[0]], rels[packs[1]]}
	slices.Sort(want)
	if !slices.Equal(res.Corrupt, want) || res.Complete {
		t.Errorf("corrupt = %v (complete %v), want %v", res.Corrupt, res.Complete, want)
	}
	have := objects(f.dir())
	if _, ok := have[packs[0]]; ok {
		t.Error("the flipped pack was sent")
	}
	if _, ok := have[packs[1]]; ok {
		t.Error("the truncated pack was sent")
	}
	if ents, _ := os.ReadDir(filepath.Join(f.dir(), "snapshots")); len(ents) == 0 {
		t.Error("the rest of the round (the snapshot) did not happen")
	}
	if now, _ := os.ReadFile(flip); string(now) != string(raw) {
		t.Error("the damaged local file was changed")
	}
}

// TestRoundVanishedFile: a file listed but gone when read is skipped, not
// corrupt.
func TestRoundVanishedFile(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(3, 100_000)
	b.backup()
	// Put an extra (valid) object into index/ and remove it before it is
	// read: a file renamed or removed meanwhile.
	extra := []byte("an index that vanishes")
	sum := sha256.Sum256(extra)
	name := hex.EncodeToString(sum[:])
	p := filepath.Join(b.repo.URL, "index", name)
	os.WriteFile(p, extra, 0o600)
	cfg := f.config(b.repo.URL)
	cfg.beforeRead = func(rel string) {
		if rel == "index/"+name {
			os.Remove(p)
		}
	}
	res, err := Round(context.Background(), cfg)
	if err != nil || res.Vanished != 1 || len(res.Corrupt) != 0 || !res.Complete {
		t.Fatalf("round: %+v %v", res, err)
	}
}

// TestRoundAlreadyThere: an upload refused with 403 because the object
// arrived meanwhile is confirmed by HEAD and size and counts as there.
func TestRoundAlreadyThere(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(2, 100_000)
	b.backup()
	// A first round fills the friend; then the friend's listings claim to
	// be empty, so the second round tries every upload again.
	if _, err := Round(context.Background(), f.config(b.repo.URL)); err != nil {
		t.Fatal(err)
	}
	f.setHook(func(r *http.Request) (bool, int) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/") {
			return false, http.StatusNotFound
		}
		return true, 0
	})
	res, err := Round(context.Background(), f.config(b.repo.URL))
	if err != nil || !res.Complete || res.Uploaded != 0 || res.AlreadyThere != res.Listed-1 {
		t.Fatalf("round: %+v %v", res, err)
	}
}

// TestRoundRepaired: an object the friend lost is sent again and counted.
func TestRoundRepaired(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(3, 100_000)
	b.backup()
	res, err := Round(context.Background(), f.config(b.repo.URL))
	if err != nil {
		t.Fatal(err)
	}
	var lost string
	for name, rel := range objects(f.dir()) {
		if strings.HasPrefix(rel, "snapshots/") {
			lost = name
			os.Remove(filepath.Join(f.dir(), rel))
		}
	}
	f.area.Rescan()
	cfg := f.config(b.repo.URL)
	cfg.Known = res.Present
	res2, err := Round(context.Background(), cfg)
	if err != nil || res2.Repaired != 1 || res2.Uploaded != 1 || !res2.Present[lost] {
		t.Fatalf("round: %+v %v", res2, err)
	}
}

// TestRoundSetLimitAndConfig: a friend that refuses a new set gives
// ErrSetLimit; a friend holding another config gives ErrConfigMismatch
// and nothing is overwritten.
func TestRoundSetLimitAndConfig(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(1, 1000)
	b.backup()
	// Fill the friend's set slots with other sets (Policy.MaxSets 0: the
	// legacy 15, contracts §23.5.2).
	client := f.srv.Client()
	for i := range storage.LegacyMaxSets {
		url := fmt.Sprintf("%s/sets/%032x/config", f.srv.URL, i+1)
		resp, err := client.Post(url, "application/octet-stream", strings.NewReader("cfg"))
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("filler set %d: %v %v", i, err, resp)
		}
		resp.Body.Close()
	}
	if _, err := Round(context.Background(), f.config(b.repo.URL)); !errors.Is(err, ErrSetLimit) {
		t.Errorf("16th set: %v, want ErrSetLimit", err)
	}
	other := Config{LocalDir: b.repo.URL, RemoteURL: fmt.Sprintf("%s/sets/%032x", f.srv.URL, 1), Client: client}
	if _, err := Round(context.Background(), other); !errors.Is(err, ErrConfigMismatch) {
		t.Errorf("other config: %v, want ErrConfigMismatch", err)
	}
	if b, _ := os.ReadFile(filepath.Join(f.area.Dir(), "sets", fmt.Sprintf("%032x", 1), "config")); string(b) != "cfg" {
		t.Error("the friend's config was overwritten")
	}
}

// TestRoundErrorStopsBeforeNextStage: a failing upload (500) ends the
// round; nothing of a later stage is sent.
func TestRoundErrorStopsBeforeNextStage(t *testing.T) {
	b := newBox(t)
	f := newFriend(t, 1<<30)
	b.addFiles(10, 200_000)
	b.backup()
	var fails atomic.Int32
	f.setHook(func(r *http.Request) (bool, int) {
		if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/data/") && fails.Add(1) == 1 {
			return false, http.StatusInternalServerError
		}
		return true, 0
	})
	res, err := Round(context.Background(), f.config(b.repo.URL))
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != 500 || res.Complete {
		t.Fatalf("round: %+v %v", res, err)
	}
	for _, r := range f.requests() {
		if strings.HasPrefix(r, "POST") && (strings.Contains(r, "/index/") || strings.Contains(r, "/snapshots/")) {
			t.Errorf("sent %s after a failed pack", r)
		}
	}
	f.setHook(nil)
	if res, err := Round(context.Background(), f.config(b.repo.URL)); err != nil || !res.Complete {
		t.Fatalf("next round: %+v %v", res, err)
	}
	if err := b.check(f.dir()); err != nil {
		t.Fatal(err)
	}
}

func TestNoLocalRepo(t *testing.T) {
	f := newFriend(t, 1<<30)
	if _, err := Round(context.Background(), f.config(t.TempDir())); !errors.Is(err, ErrNoLocalRepo) {
		t.Errorf("err = %v", err)
	}
	_ = time.Second
}

// restoredAt is where a restore into target puts the absolute path src:
// restic keeps the whole path under the target, and on Windows it turns
// the volume "C:" into a directory "C" (target\C\Users\...).
func restoredAt(target, src string) string {
	if vol := filepath.VolumeName(src); vol != "" {
		return filepath.Join(target, strings.TrimSuffix(vol, ":"), src[len(vol):])
	}
	return filepath.Join(target, src)
}
