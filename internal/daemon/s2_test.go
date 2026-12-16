package daemon

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/backupwithfriends/bwf/internal/alert"
	"github.com/backupwithfriends/bwf/internal/household"
	"github.com/backupwithfriends/bwf/internal/localapi"
	"github.com/backupwithfriends/bwf/internal/restic"
	"github.com/backupwithfriends/bwf/internal/restic/restictest"
	"github.com/backupwithfriends/bwf/internal/state"
)

// Tests of M5b slice 2 in the daemon: the runner with a fake and with the
// real restic, the mirror between two boxes, restore, and the recovery
// guards. The engines have their own tests (internal/restic,
// internal/mirror, internal/scrub).

// fakeRestic writes a restic stand-in that records, per call, its argv,
// environment and standard input into dir, and behaves just enough like
// restic for the runner: version, init, unlock and a backup that takes
// a second.
func fakeRestic(t *testing.T, dir string) string {
	t.Helper()
	return restictest.Fake(t, `log=`+dir+`
case "$1" in version) echo "restic 0.18.0 compiled with go1.24.0 on linux/amd64"; exit 0;; esac
printf '%s\n' "$@" > "$log/argv.$$"
env > "$log/env.$$"
cat > "$log/stdin.$$"
repo="$2"
shift 2
[ "$1" = "--no-lock" ] && shift
case "$1" in
init) mkdir -p "$repo/snapshots" "$repo/data" "$repo/index" "$repo/keys"; echo cfg > "$repo/config";;
unlock) ;;
backup)
  case "$*" in *nosuchsource*) echo '{"message_type":"exit_error","code":1,"message":"Fatal: all source directories/files do not exist"}' >&2; exit 1;; esac
  sleep 1; id=$(printf '%064d' $$); echo x > "$repo/snapshots/$id"
  echo '{"message_type":"summary","snapshot_id":"'$id'","files_new":3,"data_added":100}';;
esac
exit 0
`)
}

// waitRun waits until the set has a run newer than prev that is not
// running, and returns the set.
func waitRun(t *testing.T, b *testBox, id string, prev time.Time) localapi.Set {
	t.Helper()
	var s localapi.Set
	pollUntil(t, 2*time.Minute, "the backup of "+id, func() bool {
		var err error
		s, err = b.api.Set(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		return s.Run.State != localapi.RunRunning && s.Run.State != localapi.RunWaiting && s.Run.LastRunAt.After(prev)
	})
	return s
}

// Not parallel: t.Setenv changes the environment of the whole process.
// Serial tests run before the parallel ones start.
func TestRunnerFakeRestic(t *testing.T) {
	logDir := t.TempDir()
	bin := fakeRestic(t, logDir)
	t.Setenv("RESTIC_PASSWORD", "from-the-parent-env")
	w := newTestWorld(t)
	a := w.newBox("Alice", func(c *Config) { c.ResticPath = bin })
	ctx := context.Background()
	src := t.TempDir()
	set, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Docs"), Sources: &[]string{src}, Excludes: &[]string{"*.tmp"}})
	if err != nil {
		t.Fatal(err)
	}
	pollUntil(t, 5*time.Second, "a next run for the new set", func() bool {
		s, _ := a.api.Set(ctx, set.ID)
		return s.Run.State == localapi.RunIdle && s.Run.NextRunAt.After(time.Now())
	})
	start := time.Now()
	if _, err := a.api.RunSet(ctx, set.ID); err != nil {
		t.Fatal(err)
	}
	// A second run while one runs: 409.
	if _, err := a.api.RunSet(ctx, set.ID); !hasCode(err, http.StatusConflict) {
		t.Errorf("second run = %v, want 409", err)
	}
	s := waitRun(t, a, set.ID, start.Add(-time.Second))
	if s.Run.LastSuccessAt.IsZero() || s.Run.LastError != "" || s.Run.Snapshots != 1 || s.Run.SizeBytes == 0 {
		t.Fatalf("run = %+v", s.Run)
	}

	// What restic got: the §19.9 argv, the password on stdin only, an
	// environment built from scratch.
	st := a.d.store.Get()
	key, _ := householdKey(st)
	pw, _ := household.SetPassword(key, set.ID)
	repo := filepath.Join(a.cfg.DataDir, "sets", set.ID, "repo")
	files, _ := filepath.Glob(filepath.Join(logDir, "argv.*"))
	var sawBackup, sawInit bool
	for _, f := range files {
		pid := strings.TrimPrefix(filepath.Ext(f), ".")
		argv, _ := os.ReadFile(f)
		env, _ := os.ReadFile(filepath.Join(logDir, "env."+pid))
		stdin, _ := os.ReadFile(filepath.Join(logDir, "stdin."+pid))
		args := strings.Split(strings.TrimSpace(string(argv)), "\n")
		if strings.Contains(string(argv), pw.Reveal()) || strings.Contains(string(env), pw.Reveal()) {
			t.Errorf("the password is in argv or the environment of %v", args)
		}
		if strings.Contains(string(env), "RESTIC_") && !strings.Contains(string(env), "RESTIC_CACHE_DIR=") || strings.Contains(string(env), "RESTIC_PASSWORD") {
			t.Errorf("restic environment: %s", env)
		}
		if string(stdin) != pw.Reveal()+"\n" {
			t.Errorf("restic %v got %q on stdin", args, stdin)
		}
		if args[0] != "-r" || args[1] != repo {
			t.Errorf("argv %v does not start with -r %s", args, repo)
		}
		switch args[2] {
		case "init":
			sawInit = true
		case "backup":
			sawBackup = true
			want := []string{"-r", repo, "backup", "--json", "--host", "bwf", "--tag", "bwf-set", "--tag", labelTag("Docs"),
				"--exclude-if-present=" + dataMarkerName + ":" + dataMarkerHeader,
				"--exclude=" + restic.EscapePattern(a.cfg.DataDir)}
			// The data directory with links resolved too, where that
			// differs (macOS: /var is /private/var).
			if real, err := filepath.EvalSymlinks(a.cfg.DataDir); err == nil && real != a.cfg.DataDir {
				want = append(want, "--exclude="+restic.EscapePattern(real))
			}
			want = append(want, "--exclude=*.tmp", "--", src)
			if strings.Join(args, " ") != strings.Join(want, " ") {
				t.Errorf("backup argv\n got %v\nwant %v", args, want)
			}
		}
	}
	if !sawInit || !sawBackup {
		t.Errorf("init %v, backup %v", sawInit, sawBackup)
	}
	if fi, err := os.Stat(filepath.Join(a.cfg.DataDir, "sets")); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("sets dir: %v %v", fi, err)
	}
	if raw, _ := os.ReadFile(filepath.Join(a.cfg.DataDir, "state.json")); strings.Contains(string(raw), pw.Reveal()) {
		t.Error("the password is in state.json")
	}

	// A failing run keeps the last success and records restic's message.
	if _, err := a.api.UpdateSet(ctx, set.ID, localapi.SetRequest{Sources: &[]string{src}}); err != nil {
		t.Fatal(err)
	}
	if err := a.d.store.Update(func(s *state.State) error {
		b, _ := s.BackupSet(set.ID)
		b.Sources = []string{"/nosuchsource"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	prev := s.Run.LastRunAt
	if _, err := a.api.RunSet(ctx, set.ID); err != nil {
		t.Fatal(err)
	}
	s = waitRun(t, a, set.ID, prev)
	if !strings.Contains(s.Run.LastError, "do not exist") || s.Run.LastSuccessAt.IsZero() {
		t.Errorf("failed run = %+v", s.Run)
	}
	if !strings.Contains(eventsText(t, a), "failed") {
		t.Errorf("no event for the failed backup")
	}
}

func eventsText(t *testing.T, b *testBox) string {
	t.Helper()
	_, body := b.rawCall("GET", "/v1/events", "")
	return body
}

// TestNextRunBeforeTheFirstPass: a set's live state made by something
// else (a mirror, a restore) before the scheduler's first pass has no
// next run yet; the view still shows the scheduled time, so that a set
// reads the same just after bwfd starts as before it stopped.
func TestNextRunBeforeTheFirstPass(t *testing.T) {
	t.Parallel()
	w := newTestWorld(t)
	a := w.newBox("Alice", func(c *Config) { c.ResticPath = fakeRestic(t, t.TempDir()) })
	ctx := context.Background()
	set, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Docs"), Sources: &[]string{t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	var want time.Time
	pollUntil(t, 5*time.Second, "a next run for the new set", func() bool {
		s, _ := a.api.Set(ctx, set.ID)
		want = s.Run.NextRunAt
		return s.Run.State == localapi.RunIdle && want.After(time.Now())
	})
	a.d.runner.mu.Lock()
	a.d.runner.sets[set.ID] = &setLive{state: localapi.RunIdle, mirrors: map[string]*mirrorLive{}}
	a.d.runner.mu.Unlock()
	b, _ := a.d.store.Get().BackupSet(set.ID)
	if got := a.d.runView(*b); got.State != localapi.RunIdle || !got.NextRunAt.Equal(want) {
		t.Errorf("before the scheduler's pass: state %s, next run %v, want %v", got.State, got.NextRunAt, want)
	}
}

// TestRunnerResticUnavailable: without restic a set says why, POST run is
// 409, the status warns and an event of kind restic is recorded.
func TestRunnerResticUnavailable(t *testing.T) {
	t.Parallel()
	old := restictest.Fake(t, `echo "restic 0.15.2 compiled with go1.20.1 on linux/amd64"`)
	for _, tc := range []struct{ name, bin, want string }{
		{"missing", filepath.Join(t.TempDir(), "no-restic"), "not found"},
		{"too old", old, "too old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTestWorld(t)
			a := w.newBox("Alice", func(c *Config) { c.ResticPath = tc.bin })
			ctx := context.Background()
			set, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Docs"), Sources: &[]string{t.TempDir()}})
			if err != nil {
				t.Fatal(err)
			}
			pollUntil(t, 10*time.Second, "unavailable", func() bool {
				s, _ := a.api.Set(ctx, set.ID)
				return s.Run.State == localapi.RunUnavailable && strings.Contains(s.Run.LastError, tc.want)
			})
			if _, err := a.api.RunSet(ctx, set.ID); !hasCode(err, http.StatusConflict) {
				t.Errorf("run = %v, want 409", err)
			}
			st := a.status()
			if st.Restic.Available || !strings.Contains(st.Restic.Error, tc.want) || len(st.Warnings) == 0 || st.Warnings[0].Code != localapi.WarnResticUnavailable {
				t.Errorf("status restic %+v, warnings %+v", st.Restic, st.Warnings)
			}
			if ev := eventsText(t, a); !strings.Contains(ev, `"kind": "restic"`) {
				t.Errorf("no restic event: %s", ev)
			}
		})
	}
}

// TestNoNewKeyOverRepositories: with no household key but a repository
// under <data>/sets, neither a new set nor recovery init makes a key.
func TestNoNewKeyOverRepositories(t *testing.T) {
	t.Parallel()
	w := newTestWorld(t)
	a := w.newBox("Alice", func(c *Config) { c.ResticPath = filepath.Join(t.TempDir(), "none") })
	repo := filepath.Join(a.cfg.DataDir, "sets", "0123456789abcdef0123456789abcdef", "repo")
	os.MkdirAll(repo, 0o700)
	os.WriteFile(filepath.Join(repo, "config"), []byte("cfg"), 0o600)
	code, body := a.rawCall("POST", "/v1/sets", `{"label":"Fresh","sources":[`+jsonString(t.TempDir())+`]}`)
	if code != http.StatusConflict || !strings.Contains(body, "recovery import") {
		t.Errorf("create = %d %s", code, body)
	}
	if code, body := a.rawCall("POST", "/v1/recovery/init", `{}`); code != http.StatusConflict {
		t.Errorf("init = %d %s", code, body)
	}
	if a.status().Recovery.Initialized {
		t.Error("a key was made")
	}
}

// TestNoNewKeyWhenSetsUnreadable: a new household key could not open
// repositories made with an earlier one, so none is made unless bwfd
// could look at <data>/sets and found no repository. A sets folder that
// cannot be read used to count as "holds none" (here it is a file, which
// fails for every user; the usual case is its permissions).
func TestNoNewKeyWhenSetsUnreadable(t *testing.T) {
	t.Parallel()
	w := newTestWorld(t)
	a := w.newBox("Alice", func(c *Config) { c.ResticPath = filepath.Join(t.TempDir(), "none") })
	sets := filepath.Join(a.cfg.DataDir, "sets")
	if err := os.WriteFile(sets, []byte("not a folder"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.d.setsDirHoldsRepo(); err == nil {
		t.Fatal("a sets path that cannot be listed was read as holding no repository")
	}
	code, body := a.rawCall("POST", "/v1/sets", `{"label":"Fresh","sources":[`+jsonString(t.TempDir())+`]}`)
	if code != http.StatusConflict || !strings.Contains(body, "could not check") || !strings.Contains(body, "recovery import") {
		t.Errorf("create = %d %s", code, body)
	}
	if code, body := a.rawCall("POST", "/v1/recovery/init", `{}`); code != http.StatusConflict || !strings.Contains(body, "could not check") {
		t.Errorf("init = %d %s", code, body)
	}
	if a.status().Recovery.Initialized {
		t.Error("a key was made")
	}

	// A folder that is not there holds none; nor does one with a set's
	// folder without a repository, or with a stray file.
	if err := os.Remove(sets); err != nil {
		t.Fatal(err)
	}
	if holds, err := a.d.setsDirHoldsRepo(); holds || err != nil {
		t.Fatalf("no sets folder: %v %v", holds, err)
	}
	os.MkdirAll(filepath.Join(sets, "0123456789abcdef0123456789abcdef"), 0o700)
	os.WriteFile(filepath.Join(sets, "stray"), []byte("x"), 0o600)
	if holds, err := a.d.setsDirHoldsRepo(); holds || err != nil {
		t.Fatalf("a sets folder without a repository: %v %v", holds, err)
	}
	if code, body := a.rawCall("POST", "/v1/recovery/init", `{}`); code != http.StatusOK {
		t.Errorf("init with a readable sets folder = %d %s", code, body)
	}
	if !a.status().Recovery.Initialized {
		t.Error("no key was made although the sets folder holds no repository")
	}
}

// TestSetAlerts: backup_old and local_corrupt per set, no partner.
func TestSetAlerts(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	cfg := state.DefaultAlertSettings()
	cfg.SnapshotMaxAge = time.Hour
	b := state.BackupSet{ID: "0123456789abcdef0123456789abcdef", Label: "Photos", CreatedAt: now.Add(-3 * time.Hour)}
	r := readings(setObservations(cfg, b, now))
	if o := r[alert.Key{Condition: alert.BackupOld, Repository: b.ID}]; o.Reading != alert.On || !strings.Contains(o.Message, "Photos") {
		t.Errorf("never backed up: %+v", o)
	}
	b.Run.LastSuccessAt = now.Add(-10 * time.Minute)
	r = readings(setObservations(cfg, b, now))
	if o := r[alert.Key{Condition: alert.BackupOld, Repository: b.ID}]; o.Reading != alert.Off {
		t.Errorf("recent success: %+v", o)
	}
	b.Paused, b.Run.LastSuccessAt = true, time.Time{}
	if o := readings(setObservations(cfg, b, now))[alert.Key{Condition: alert.BackupOld, Repository: b.ID}]; o.Reading != alert.Off {
		t.Errorf("paused: %+v", o)
	}
	b.Run.LocalCorrupt = 2
	if o := readings(setObservations(cfg, b, now))[alert.Key{Condition: alert.LocalCorrupt, Repository: b.ID}]; o.Reading != alert.On || !strings.Contains(o.Message, "restic check") {
		t.Errorf("corrupt: %+v", o)
	}
}

func TestNextSlot(t *testing.T) {
	t.Parallel()
	loc := time.Local
	created := time.Date(2026, 12, 1, 9, 0, 0, 0, loc)
	at := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, loc) }
	for _, tc := range []struct {
		iv   time.Duration
		t    time.Time
		want time.Time
	}{
		{24 * time.Hour, at(4, 1, 0), at(4, 2, 30)},
		{24 * time.Hour, at(4, 2, 30), at(5, 2, 30)},
		{6 * time.Hour, at(4, 3, 0), at(4, 8, 30)},
		{6 * time.Hour, at(4, 23, 0), at(5, 2, 30)},
		{6 * time.Hour, at(4, 0, 10), at(4, 2, 30)},
		{3 * 24 * time.Hour, at(1, 10, 0), at(4, 2, 30)},
		{3 * 24 * time.Hour, at(4, 2, 30), at(7, 2, 30)},
	} {
		got := nextSlot(state.Schedule{Interval: tc.iv, At: "02:30"}, created, tc.t)
		if !got.Equal(tc.want) {
			t.Errorf("interval %v after %v: %v, want %v", tc.iv, tc.t, got, tc.want)
		}
	}
}

// TestS2RealResticMirrorRestore: with the real restic, a set backs up to
// its local repository, is mirrored to the friend (a valid repository the
// derived password opens), lists its snapshots and restores from both.
func TestS2RealResticMirrorRestore(t *testing.T) {
	t.Parallel()
	bin := restictest.Find(t)
	cfg := func(c *Config) {
		m5Config(nil)(c)
		c.ResticPath = bin
		c.Timing.MirrorInterval = time.Second
		c.Timing.MirrorRetry = time.Second
		c.Timing.ScrubInterval = 500 * time.Millisecond
	}
	w := newEchoWorld(t)
	a := w.newBox("Alice", cfg)
	b := w.newBox("Bob", cfg)
	inv, err := a.api.CreateInvite(context.Background(), 200_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.api.Accept(context.Background(), inv.Invite, 200_000_000); err != nil {
		t.Fatal(err)
	}
	a.waitConnected(30 * time.Second)
	b.waitConnected(30 * time.Second)
	ctx := context.Background()
	src := t.TempDir()
	for _, n := range []string{"a.bin", "b.bin"} {
		buf := make([]byte, 300_000)
		rand.Read(buf)
		os.WriteFile(filepath.Join(src, n), buf, 0o644)
	}
	set, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Family"), Sources: &[]string{src}, Destinations: &[]string{"Bob"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.api.RunSet(ctx, set.ID); err != nil {
		t.Fatal(err)
	}
	s := waitRun(t, a, set.ID, time.Time{})
	if s.Run.LastError != "" || s.Run.Snapshots != 1 {
		t.Fatalf("run = %+v", s.Run)
	}
	pollUntil(t, 60*time.Second, "the copy on Bob is complete", func() bool {
		s, _ = a.api.Set(ctx, set.ID)
		if len(s.Destinations) != 1 {
			return false
		}
		m := s.Destinations[0].Mirror
		return !m.LastCompleteAt.IsZero() && !m.NewestSnapshotMirroredAt.IsZero() && m.State == localapi.MirrorIdle
	})
	if m := s.Destinations[0].Mirror; m.FilesBehind != 0 || m.State != localapi.MirrorIdle || m.NewestSnapshotMirroredAt.IsZero() {
		t.Errorf("mirror = %+v", m)
	}
	// The copy on Bob's disk is a repository the derived password opens.
	key, _ := householdKey(a.d.store.Get())
	pw, _ := household.SetPassword(key, set.ID)
	bobDir := filepath.Join(b.cfg.DataDir, ReposDir, b.onlyPartner().ID, "sets", set.ID)
	r, err := restic.Probe(ctx, bin, restic.Env{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Check(ctx, restic.Repo{URL: bobDir, Password: pw}, ""); err != nil {
		t.Fatalf("restic check of the copy: %v", err)
	}
	// Snapshots, here and there, with the label from the tag.
	for _, from := range []string{"local", "Bob"} {
		l, err := a.api.Snapshots(ctx, set.ID, from)
		if err != nil || len(l.Snapshots) != 1 || l.Snapshots[0].TagsLabel != "Family" {
			t.Fatalf("snapshots from %s: %+v %v", from, l, err)
		}
	}
	// Restore from both.
	for _, from := range []string{"local", "Bob"} {
		target := filepath.Join(t.TempDir(), "out")
		job, err := a.api.Restore(ctx, set.ID, localapi.RestoreRequest{From: from, Target: target})
		if err != nil {
			t.Fatal(err)
		}
		pollUntil(t, time.Minute, "restore from "+from, func() bool {
			job, _ = a.api.RestoreStatus(ctx, job.ID)
			return job.State != localapi.RestoreRunning
		})
		if job.State != localapi.RestoreDone || job.Files != 2 {
			t.Fatalf("restore from %s: %+v", from, job)
		}
		for _, n := range []string{"a.bin", "b.bin"} {
			want, _ := os.ReadFile(filepath.Join(src, n))
			got, _ := os.ReadFile(filepath.Join(restoredAt(target, src), n))
			if string(got) != string(want) {
				t.Errorf("restored %s from %s differs", n, from)
			}
		}
	}
	// GET /v1/restores lists both jobs, newest first.
	if l, err := a.api.Restores(ctx); err != nil || len(l.Restores) != 2 ||
		l.Restores[0].From != "Bob" || l.Restores[1].From != "local" || l.Restores[0].State != localapi.RestoreDone {
		t.Fatalf("restores: %+v %v", l, err)
	}
	// Refused targets.
	// filepath.Dir(src): the folder would go to src, which is not empty.
	for _, target := range []string{"rel/dir", filepath.Join(a.cfg.DataDir, "x"), filepath.Dir(src)} {
		if _, err := a.api.Restore(ctx, set.ID, localapi.RestoreRequest{Target: target}); !hasCode(err, http.StatusBadRequest) {
			t.Errorf("restore into %s: %v", target, err)
		}
	}
	// Bob's scrub covers the set and reports it to Alice.
	pollUntil(t, 30*time.Second, "Alice sees Bob's scrub of the set", func() bool {
		for _, rr := range a.onlyPartner().MyData.Repositories {
			if rr.ID == set.ID && rr.Scrub != nil && rr.Scrub.CheckedFiles > 0 && rr.Scrub.CorruptFiles == 0 {
				return true
			}
		}
		return false
	})
	// Bob's box holds deletes (contracts §21.7): no "copies only grow"
	// note any more.
	s, _ = a.api.Set(ctx, set.ID)
	for _, w := range s.Warnings {
		if w.Code == localapi.WarnMirrorsGrow {
			t.Errorf("mirrors_grow note with a friend that holds deletes: %+v", w)
		}
	}
}

// TestSetCorruptTwoFriends: a friend that already holds a file that is now
// damaged here never hashes it again and reports 0; one added later meets
// it and reports 1. The set's count stays 1 whatever order their rounds
// end in, so local_corrupt does not start and clear on every round; and
// until every destination has finished a round (after a restart) the
// count may rise but not fall.
func TestSetCorruptTwoFriends(t *testing.T) {
	t.Parallel()
	old := &mirrorLive{corrupt: 0, corruptKnown: true}
	added := &mirrorLive{}
	mirrors := map[string]*mirrorLive{"old": old, "added": added}
	both := []string{"old", "added"}
	if n, all := setCorrupt(mirrors, both); n != 0 || all {
		t.Fatalf("before the new friend's round: %d %v, want 0 false (do not lower yet)", n, all)
	}
	added.corrupt, added.corruptKnown = 1, true
	for range 3 {
		if n, all := setCorrupt(mirrors, both); n != 1 || !all {
			t.Fatalf("got %d %v, want 1 true", n, all)
		}
		old.corrupt = 0 // the old friend's next round: nothing to hash
	}
	// A friend that is no longer a destination does not count.
	if n, all := setCorrupt(mirrors, []string{"old"}); n != 0 || !all {
		t.Errorf("only the old friend: %d %v", n, all)
	}
	if _, all := setCorrupt(mirrors, nil); all {
		t.Error("all known with no destination")
	}
}

// TestScheduledRun: the jitter is the same for the same set and slot (the
// next run does not move across a restart), stays within the jitter, and
// a slot whose jittered time is still ahead is not skipped.
func TestScheduledRun(t *testing.T) {
	t.Parallel()
	loc := time.Local
	b := state.BackupSet{ID: "0123456789abcdef0123456789abcdef", CreatedAt: time.Date(2026, 12, 1, 9, 0, 0, 0, loc),
		Schedule: state.Schedule{Interval: 24 * time.Hour, At: "02:00", Jitter: 30 * time.Minute}}
	now := time.Date(2026, 12, 4, 1, 0, 0, 0, loc)
	got := scheduledRun(b, now)
	slot := time.Date(2026, 12, 4, 2, 0, 0, 0, loc)
	if got.Before(slot) || !got.Before(slot.Add(30*time.Minute)) || !scheduledRun(b, now).Equal(got) {
		t.Fatalf("next run %v for the slot %v", got, slot)
	}
	// Between the slot and its jittered time: still that run.
	if got.After(slot) {
		if again := scheduledRun(b, slot.Add(got.Sub(slot)/2)); !again.Equal(got) {
			t.Errorf("between slot and run: %v, want %v", again, got)
		}
	}
	// After it: the next day's.
	if next := scheduledRun(b, got); !next.After(slot.Add(24 * time.Hour).Add(-time.Second)) {
		t.Errorf("after the run: %v", next)
	}
	other := b
	other.ID = "fedcba9876543210fedcba9876543210"
	var differ bool
	for d := range 10 {
		n := now.Add(time.Duration(d) * 24 * time.Hour)
		differ = differ || !scheduledRun(b, n).Equal(scheduledRun(other, n))
	}
	if !differ {
		t.Error("two sets get the same jitter on 10 days")
	}
}

// resticCalls returns the argv (after "-r REPO") of each restic call the
// fake recorded in dir, with the standard input it got.
func resticCalls(t *testing.T, dir string) (calls [][]string, stdin []string) {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "argv.*"))
	for _, f := range files {
		argv, _ := os.ReadFile(f)
		in, _ := os.ReadFile(filepath.Join(dir, "stdin."+strings.TrimPrefix(filepath.Ext(f), ".")))
		args := strings.Split(strings.TrimRight(string(argv), "\n"), "\n")
		calls = append(calls, args[2:])
		stdin = append(stdin, string(in))
	}
	return calls, stdin
}

// TestRunnerRetentionAndChecks: after a successful backup on a later day
// than the set's creation, the runner runs forget --prune with the set's
// own retention (not the default: zero counts left out), then check and
// the read check when due; with a mirror round holding the set, retention
// is postponed (and recorded) but the checks still run.
//
// Not parallel: it shortens the package variable pruneLockWait, which
// every daemon reads. Serial tests run before the parallel ones start.
func TestRunnerRetentionAndChecks(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(map[bool]string{false: "free", true: "mirror running"}[busy], func(t *testing.T) {
			logDir := t.TempDir()
			bin := fakeRestic(t, logDir)
			w := newTestWorld(t)
			a := w.newBox("Alice", func(c *Config) { c.ResticPath = bin })
			ctx := context.Background()
			set, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Docs"), Sources: &[]string{t.TempDir()},
				Retention: &localapi.SetRetentionRequest{KeepDaily: ptr(3), KeepWeekly: ptr(0), KeepMonthly: ptr(2), KeepYearly: ptr(0)}})
			if err != nil {
				t.Fatal(err)
			}
			if err := a.d.store.Update(func(s *state.State) error {
				b, _ := s.BackupSet(set.ID)
				b.CreatedAt = b.CreatedAt.Add(-31 * 24 * time.Hour)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if busy {
				old := pruneLockWait
				pruneLockWait = 300 * time.Millisecond
				t.Cleanup(func() { pruneLockWait = old })
				l := a.d.live(set.ID)
				l.rw.RLock()
				t.Cleanup(l.rw.RUnlock)
			}
			// The set was made 31 days old above, so it is due at once: the
			// scheduler may start the same run (runSet) just before this
			// request, which then answers 409. Either run is checked below.
			if _, err := a.api.RunSet(ctx, set.ID); err != nil && !isStatus(err, http.StatusConflict) {
				t.Fatal(err)
			}
			s := waitRun(t, a, set.ID, time.Time{})
			if s.Run.State != localapi.RunIdle || s.Run.LastError != "" {
				t.Fatalf("run = %+v", s.Run)
			}
			key, _ := householdKey(a.d.store.Get())
			pw, _ := household.SetPassword(key, set.ID)
			calls, stdin := resticCalls(t, logDir)
			var forget, check, readCheck bool
			for i, c := range calls {
				if stdin[i] != pw.Reveal()+"\n" {
					t.Errorf("%v got %q on stdin", c, stdin[i])
				}
				switch strings.Join(c, " ") {
				case "forget --prune --group-by  --keep-daily 3 --keep-monthly 2":
					forget = true
				case "check":
					check = true
				case "check --read-data-subset=5%":
					readCheck = true
				}
			}
			if forget == busy || !check || !readCheck {
				t.Errorf("forget %v, check %v, read check %v; calls %q", forget, check, readCheck, calls)
			}
			if s.Run.LastPruneAt.IsZero() != busy || s.Run.LastCheckAt.IsZero() || s.Run.LastReadCheckAt.IsZero() {
				t.Errorf("run = %+v", s.Run)
			}
			if s.Run.PrunePostponedAt.IsZero() != !busy {
				t.Errorf("prune_postponed_at = %v with the set busy %v", s.Run.PrunePostponedAt, busy)
			}
		})
	}
}

// restoredAt is where a restore into target puts the absolute path src:
// restic keeps the whole path under the target, and on Windows it turns
// the volume "C:" into a directory "C" (target\C\Users\...).
func restoredAt(target, src string) string {
	return filepath.Join(target, filepath.Base(src))
}

// jsonString is s as a JSON string literal (a Windows path has
// backslashes, which must be escaped).
func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
