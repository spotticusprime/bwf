package daemon

import (
	"context"
	"crypto/rand"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/backupwithfriends/bwf/internal/alert"
	"github.com/backupwithfriends/bwf/internal/household"
	"github.com/backupwithfriends/bwf/internal/localapi"
	"github.com/backupwithfriends/bwf/internal/pairing"
	"github.com/backupwithfriends/bwf/internal/restic/restictest"
	"github.com/backupwithfriends/bwf/internal/state"
	"github.com/backupwithfriends/bwf/internal/storage"
)

// Tests added after the slice 2 review (see DECISIONS.md, "M5b slice 2").

// controlledRestic is a fake restic whose behaviour files in dir switch:
// "partial" (backup: one unreadable file, exit 3), "checkfail" (check
// fails), "slowrestore" (restore sleeps until killed). It records argv like
// fakeRestic. It does not report missing sources (restic 0.18.0 does, on
// stderr; internal/restic tests that parsing), so the daemon tests see
// bwfd's own check of the sources.
func controlledRestic(t *testing.T, dir string) string {
	t.Helper()
	return restictest.Fake(t, `log=`+dir+`
case "$1" in version) echo "restic 0.18.0 compiled with go1.24.0 on linux/amd64"; exit 0;; esac
printf '%s\n' "$@" > "$log/argv.$$"
cat > "$log/stdin.$$"
repo="$2"
shift 2
while [ "$1" = "--no-lock" ] || [ "$1" = "--no-cache" ]; do shift; done
[ "$1" = "--key-hint" ] && shift 2
case "$1" in
init) mkdir -p "$repo/snapshots" "$repo/data" "$repo/index" "$repo/keys"; echo cfg > "$repo/config";;
backup)
  id=$(printf '%064d' $$); echo x > "$repo/snapshots/$id"
  if [ -f "$log/partial" ]; then
    echo '{"message_type":"error","error":{"message":"/srv/locked: open /srv/locked: permission denied"},"during":"archival","item":"/srv/locked"}' >&2
    echo '{"message_type":"exit_error","code":3,"message":"Warning: at least one source file could not be read"}' >&2
    echo '{"message_type":"summary","snapshot_id":"'$id'","files_new":1,"data_added":10}'
    exit 3
  fi
  echo '{"message_type":"summary","snapshot_id":"'$id'","files_new":3,"data_added":100}';;
check)
  if [ -f "$log/checkfail" ]; then echo '{"message_type":"exit_error","code":1,"message":"Fatal: repository contains errors"}' >&2; exit 1; fi;;
restore)
  [ -f "$log/slowrestore" ] && { trap 'kill $! 2>/dev/null; exit 130' INT; sleep 60 & wait; }
  # Restore the include (the folder, under the target) with one file.
  tgt= inc=
  while [ $# -gt 0 ]; do case "$1" in --target) tgt=$2; shift;; --include) inc=$2; shift;; esac; shift; done
  mkdir -p "$tgt$inc" && echo x > "$tgt$inc/f";;
snapshots)
  # Each snapshot file, as a snapshot of /data.
  sep= ; printf '['
  for f in "$repo"/snapshots/*; do [ -f "$f" ] || continue
    printf '%s{"id":"%s","time":"2026-01-01T00:00:00Z","paths":["/data"]}' "$sep" "$(basename "$f")"; sep=,
  done; echo ']';;
esac
exit 0
`)
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func activeAlert(t *testing.T, b *testBox, condition, repo string) bool {
	t.Helper()
	l, err := b.api.Alerts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range l.Active {
		if a.Condition == condition && a.Repository == repo {
			return true
		}
	}
	return false
}

func hasWarning(s localapi.Set, code string) bool {
	return slices.ContainsFunc(s.Warnings, func(w localapi.Warning) bool { return w.Code == code })
}

// TestBackupWarningsPersist: a backup that skipped a missing source, or
// could not read a file, succeeds with a warning that names them; the
// warning (and the source_missing alert) survives a restart and clears
// after a backup without them. A review found the warning said "0 files"
// and lived in memory only, and a missing source left no trace at all.
func TestBackupWarningsPersist(t *testing.T) {
	t.Parallel()
	ctl := t.TempDir()
	bin := controlledRestic(t, ctl)
	w := newTestWorld(t)
	a := w.newBox("Alice", func(c *Config) { fastConfig(c); c.ResticPath = bin; c.Timing.AlertCheck = 200 * time.Millisecond })
	ctx := context.Background()
	src1, src2 := t.TempDir(), filepath.Join(t.TempDir(), "disk")
	os.Mkdir(src2, 0o755)
	set, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Docs"), Sources: &[]string{src1, src2}})
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(src2) // the disk is not mounted
	touch(t, filepath.Join(ctl, "partial"))
	if _, err := a.api.RunSet(ctx, set.ID); err != nil {
		t.Fatal(err)
	}
	s := waitRun(t, a, set.ID, time.Time{})
	if s.Run.LastError != "" || s.Run.LastSuccessAt.IsZero() {
		t.Fatalf("run = %+v", s.Run)
	}
	for _, want := range []string{src2, "did not exist", "could not read 1 source file", "/srv/locked"} {
		if !strings.Contains(s.Run.Warning, want) {
			t.Errorf("warning %q lacks %q", s.Run.Warning, want)
		}
	}
	if !hasWarning(s, localapi.WarnSourceMissing) {
		t.Errorf("no source_missing warning: %+v", s.Warnings)
	}
	pollUntil(t, 10*time.Second, "the source_missing alert", func() bool { return activeAlert(t, a, alert.SourceMissing, set.ID) })
	if !strings.Contains(eventsText(t, a), "with warnings") {
		t.Error("no event for the backup with warnings")
	}

	a.stop()
	a.start()
	s, _ = a.api.Set(ctx, set.ID)
	if !strings.Contains(s.Run.Warning, src2) || !hasWarning(s, localapi.WarnSourceMissing) {
		t.Errorf("after a restart: warning %q, warnings %+v", s.Run.Warning, s.Warnings)
	}

	// Only the unreadable file: backup_partial, no source_missing.
	os.Mkdir(src2, 0o755)
	prev := s.Run.LastRunAt
	if _, err := a.api.RunSet(ctx, set.ID); err != nil {
		t.Fatal(err)
	}
	s = waitRun(t, a, set.ID, prev)
	if strings.Contains(s.Run.Warning, src2) || !hasWarning(s, localapi.WarnBackupPartial) || hasWarning(s, localapi.WarnSourceMissing) {
		t.Errorf("partial only: warning %q, warnings %+v", s.Run.Warning, s.Warnings)
	}
	pollUntil(t, 10*time.Second, "the source_missing alert clears", func() bool { return !activeAlert(t, a, alert.SourceMissing, set.ID) })

	// A clean backup clears the warning.
	os.Remove(filepath.Join(ctl, "partial"))
	prev = s.Run.LastRunAt
	if _, err := a.api.RunSet(ctx, set.ID); err != nil {
		t.Fatal(err)
	}
	s = waitRun(t, a, set.ID, prev)
	if s.Run.Warning != "" || hasWarning(s, localapi.WarnBackupPartial) {
		t.Errorf("clean run: warning %q, warnings %+v", s.Run.Warning, s.Warnings)
	}
}

// TestCheckFailureRecorded: a failed restic check (and read check) is kept
// in the set's run, shown as a warning and raised as the check_failed
// alert, and cleared by the next clean checks. A review found it was only
// logged.
func TestCheckFailureRecorded(t *testing.T) {
	t.Parallel()
	ctl := t.TempDir()
	bin := controlledRestic(t, ctl)
	w := newTestWorld(t)
	a := w.newBox("Alice", func(c *Config) { fastConfig(c); c.ResticPath = bin; c.Timing.AlertCheck = 200 * time.Millisecond })
	ctx := context.Background()
	set, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Docs"), Sources: &[]string{t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.d.store.Update(func(s *state.State) error {
		b, _ := s.BackupSet(set.ID)
		b.CreatedAt = b.CreatedAt.Add(-31 * 24 * time.Hour) // both checks due
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	touch(t, filepath.Join(ctl, "checkfail"))
	if _, err := a.api.RunSet(ctx, set.ID); err != nil {
		t.Fatal(err)
	}
	s := waitRun(t, a, set.ID, time.Time{})
	if !strings.Contains(s.Run.CheckError, "repository contains errors") || !strings.Contains(s.Run.ReadCheckError, "repository contains errors") {
		t.Fatalf("run = %+v", s.Run)
	}
	if !s.Run.LastCheckAt.IsZero() || !hasWarning(s, localapi.WarnCheckFailed) {
		t.Errorf("after a failed check: last_check_at %v, warnings %+v", s.Run.LastCheckAt, s.Warnings)
	}
	pollUntil(t, 10*time.Second, "the check_failed alert", func() bool { return activeAlert(t, a, alert.CheckFailed, set.ID) })

	os.Remove(filepath.Join(ctl, "checkfail"))
	prev := s.Run.LastRunAt
	if _, err := a.api.RunSet(ctx, set.ID); err != nil {
		t.Fatal(err)
	}
	s = waitRun(t, a, set.ID, prev)
	if s.Run.CheckError != "" || s.Run.ReadCheckError != "" || s.Run.LastCheckAt.IsZero() || hasWarning(s, localapi.WarnCheckFailed) {
		t.Errorf("after clean checks: %+v %+v", s.Run, s.Warnings)
	}
	pollUntil(t, 10*time.Second, "the check_failed alert clears", func() bool { return !activeAlert(t, a, alert.CheckFailed, set.ID) })
}

// TestBackupNotBlockedByLocalRestore: while one set is held (a local
// restore holds its lock for as long as it runs), the other sets' backups
// still run. A review found the held set's backup took the box's backup
// slot first and then waited, stopping every backup of the box.
func TestBackupNotBlockedByLocalRestore(t *testing.T) {
	t.Parallel()
	bin := controlledRestic(t, t.TempDir())
	w := newTestWorld(t)
	a := w.newBox("Alice", func(c *Config) { c.ResticPath = bin })
	ctx := context.Background()
	held, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Held"), Sources: &[]string{t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	other, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Other"), Sources: &[]string{t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	l := a.d.live(held.ID)
	l.op.Lock() // as a local restore of Held does
	locked := true
	defer func() {
		if locked {
			l.op.Unlock()
		}
	}()
	if _, err := a.api.RunSet(ctx, held.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // Held's run is waiting now
	if _, err := a.api.RunSet(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	pollUntil(t, 20*time.Second, "Other's backup while Held is held", func() bool {
		s, _ := a.api.Set(ctx, other.ID)
		return !s.Run.LastSuccessAt.IsZero()
	})
	if s, _ := a.api.Set(ctx, held.ID); s.Run.State != localapi.RunWaiting {
		t.Errorf("Held is %q, want waiting", s.Run.State)
	}
	l.op.Unlock()
	locked = false
	pollUntil(t, 20*time.Second, "Held's backup once released", func() bool {
		s, _ := a.api.Set(ctx, held.ID)
		return !s.Run.LastSuccessAt.IsZero()
	})
}

// TestSymlinkSources: a source that is a symbolic link is refused (restic
// would save the link, not the files; the message gives the real path),
// and one replaced by a link later fails the backup loudly. A review found
// such a set reported successful backups without the files.
func TestSymlinkSources(t *testing.T) {
	t.Parallel()
	bin := controlledRestic(t, t.TempDir())
	w := newTestWorld(t)
	a := w.newBox("Alice", func(c *Config) { c.ResticPath = bin })
	ctx := context.Background()
	top := t.TempDir()
	docs := filepath.Join(top, "docs")
	os.Mkdir(docs, 0o755)
	link := filepath.Join(top, "docs-link")
	if err := os.Symlink(docs, link); err != nil {
		t.Fatal(err)
	}
	_, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Linked"), Sources: &[]string{link}})
	if !hasCode(err, http.StatusBadRequest) || !strings.Contains(err.Error(), "symbolic link") || !strings.Contains(err.Error(), docs) {
		t.Fatalf("a symlink source: %v", err)
	}
	set, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Docs"), Sources: &[]string{docs}})
	if err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(top, "docs-moved")
	os.Rename(docs, moved)
	os.Symlink(moved, docs)
	if _, err := a.api.RunSet(ctx, set.ID); err != nil {
		t.Fatal(err)
	}
	s := waitRun(t, a, set.ID, time.Time{})
	if !strings.Contains(s.Run.LastError, "symbolic link") || !s.Run.LastSuccessAt.IsZero() {
		t.Errorf("a source replaced by a link: %+v", s.Run)
	}
}

// TestRestoreCancel: a running restore can be cancelled; the job says so.
func TestRestoreCancel(t *testing.T) {
	t.Parallel()
	ctl := t.TempDir()
	bin := controlledRestic(t, ctl)
	w := newTestWorld(t)
	a := w.newBox("Alice", func(c *Config) { c.ResticPath = bin })
	ctx := context.Background()
	set, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Docs"), Sources: &[]string{t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.api.RunSet(ctx, set.ID); err != nil {
		t.Fatal(err)
	}
	waitRun(t, a, set.ID, time.Time{})
	touch(t, filepath.Join(ctl, "slowrestore"))
	job, err := a.api.Restore(ctx, set.ID, localapi.RestoreRequest{Target: filepath.Join(t.TempDir(), "out")})
	if err != nil {
		t.Fatal(err)
	}
	// One at a time from the same source.
	if _, err := a.api.Restore(ctx, set.ID, localapi.RestoreRequest{Target: filepath.Join(t.TempDir(), "out")}); !hasCode(err, http.StatusConflict) {
		t.Errorf("a second local restore: %v, want 409", err)
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := a.api.CancelRestore(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	pollUntil(t, 20*time.Second, "the cancelled restore ends", func() bool {
		job, _ = a.api.RestoreStatus(ctx, job.ID)
		return job.State != localapi.RestoreRunning
	})
	if job.State != localapi.RestoreFailed || !strings.Contains(job.Error, "cancelled") {
		t.Errorf("cancelled job = %+v", job)
	}
	if _, err := a.api.CancelRestore(ctx, "nosuchjob"); !hasCode(err, http.StatusNotFound) {
		t.Errorf("cancel of an unknown job: %v", err)
	}
}

// TestRetentionPostponedWarning: a retention postponed for more than a day
// shows as a warning on the set.
func TestRetentionPostponedWarning(t *testing.T) {
	t.Parallel()
	w := newTestWorld(t)
	a := w.newBox("Alice", nil)
	ctx := context.Background()
	set, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Docs"), Sources: &[]string{t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ago  time.Duration
		want bool
	}{{time.Hour, false}, {25 * time.Hour, true}} {
		a.d.store.Update(func(s *state.State) error {
			b, _ := s.BackupSet(set.ID)
			b.Run.PrunePostponedAt = time.Now().Add(-tc.ago).UTC()
			return nil
		})
		s, _ := a.api.Set(ctx, set.ID)
		if hasWarning(s, localapi.WarnRetentionPostponed) != tc.want {
			t.Errorf("postponed %v ago: warnings %+v", tc.ago, s.Warnings)
		}
	}
}

// TestNewMakesDataDirAbsolute: a relative data directory becomes absolute
// (a relative restic exclude would match any directory of that name).
//
// Not parallel: t.Chdir changes the working directory of the whole
// process. Serial tests run before the parallel ones start.
func TestNewMakesDataDirAbsolute(t *testing.T) {
	t.Chdir(t.TempDir())
	d, err := New(Config{DataDir: "data", SocketPath: filepath.Join(shortSocketDir(t), "s.sock")})
	if err != nil {
		t.Fatal(err)
	}
	// New takes the data directory's lock and Run releases it; this
	// daemon never runs, and Windows cannot remove a locked file.
	t.Cleanup(func() { d.lock.Unlock() })
	if !filepath.IsAbs(d.cfg.DataDir) || filepath.Base(d.cfg.DataDir) != "data" {
		t.Errorf("data dir = %q", d.cfg.DataDir)
	}
}

// TestDataDirNeverBackedUp: with the real restic, a source that contains
// the data directory under another spelling (the data directory reached
// through a symbolic link, or the source reached through one) never puts
// the data directory (state.json: the household key) into a snapshot. A
// review found the exclude matched only the configured spelling.
func TestDataDirNeverBackedUp(t *testing.T) {
	t.Parallel()
	bin := restictest.Find(t)
	for _, tc := range []struct {
		name string
		// layout makes the directories under top and returns the data
		// directory and the source.
		layout func(top string) (dataDir, source string)
	}{
		{"data dir behind a link", func(top string) (string, string) {
			os.MkdirAll(filepath.Join(top, "disk"), 0o755)
			os.Symlink(filepath.Join(top, "disk"), filepath.Join(top, "varlib"))
			return filepath.Join(top, "varlib", "bwf"), filepath.Join(top, "disk")
		}},
		{"source through a link", func(top string) (string, string) {
			os.MkdirAll(filepath.Join(top, "var", "home", "u", ".local", "share"), 0o755)
			os.Symlink(filepath.Join(top, "var", "home"), filepath.Join(top, "home"))
			return filepath.Join(top, "var", "home", "u", ".local", "share", "bwf"), filepath.Join(top, "home", "u")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			top := t.TempDir()
			dataDir, source := tc.layout(top)
			os.MkdirAll(dataDir, 0o700)
			if err := os.WriteFile(filepath.Join(source, "user.txt"), []byte("mine"), 0o644); err != nil {
				t.Fatal(err)
			}
			w := newTestWorld(t)
			a := w.newBox("Alice", func(c *Config) { c.ResticPath = bin; c.DataDir = dataDir })
			ctx := context.Background()
			set, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Home"), Sources: &[]string{source}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.api.RunSet(ctx, set.ID); err != nil {
				t.Fatal(err)
			}
			s := waitRun(t, a, set.ID, time.Time{})
			if s.Run.LastError != "" {
				t.Fatalf("run = %+v", s.Run)
			}
			// Windows has no Unix permission bits: only check that it exists.
			if fi, err := os.Stat(filepath.Join(dataDir, dataMarkerName)); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
				t.Errorf("marker: %v %v", fi, err)
			}
			target := filepath.Join(t.TempDir(), "out")
			job, err := a.api.Restore(ctx, set.ID, localapi.RestoreRequest{Target: target})
			if err != nil {
				t.Fatal(err)
			}
			pollUntil(t, time.Minute, "the restore", func() bool {
				job, _ = a.api.RestoreStatus(ctx, job.ID)
				return job.State != localapi.RestoreRunning
			})
			if job.State != localapi.RestoreDone {
				t.Fatalf("restore: %+v", job)
			}
			var leaked []string
			var sawUser bool
			filepath.WalkDir(target, func(p string, e fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				switch {
				case e.Name() == "user.txt":
					sawUser = true
				case e.Name() == "state.json" || e.Name() == "sets" || e.Name() == "cache":
					leaked = append(leaked, p)
				}
				return nil
			})
			if len(leaked) > 0 {
				t.Errorf("the data directory is in the snapshot: %v", leaked)
			}
			if !sawUser {
				t.Error("the user's own file is not in the snapshot")
			}
		})
	}
}

// TestS2RealResticReview: with the real restic and two boxes, the review's
// cases that need a friend: restoring the right set (two sets), reading a
// snapshot only the friend still has, a friend repository read without
// lock or cache, damage on the friend found by the spot-check (state,
// warning, alert; a friend restore then fails instead of being answered
// from the local cache), and recovery import with word 42 miscopied.
func TestS2RealResticReview(t *testing.T) {
	t.Parallel()
	bin := restictest.Find(t)
	cfg := func(c *Config) {
		m5Config(nil)(c)
		c.ResticPath = bin
		c.Timing.MirrorInterval = time.Second
		c.Timing.MirrorRetry = time.Second
		c.Timing.ScrubInterval = time.Hour // Bob's scrub stays out of it
		c.Timing.AlertCheck = 500 * time.Millisecond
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

	write := func(dir, name string, n int) {
		buf := make([]byte, n)
		rand.Read(buf)
		if err := os.WriteFile(filepath.Join(dir, name), buf, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	srcF, srcO := t.TempDir(), t.TempDir()
	write(srcF, "family.bin", 200_000)
	write(srcO, "other.bin", 150_000)
	family, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Family"), Sources: &[]string{srcF}, Destinations: &[]string{"Bob"}})
	if err != nil {
		t.Fatal(err)
	}
	other, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Other"), Sources: &[]string{srcO}, Destinations: &[]string{"Bob"}})
	if err != nil {
		t.Fatal(err)
	}
	backup := func(id string) {
		t.Helper()
		prev, _ := a.api.Set(ctx, id)
		if _, err := a.api.RunSet(ctx, id); err != nil {
			t.Fatal(err)
		}
		if s := waitRun(t, a, id, prev.Run.LastRunAt); s.Run.LastError != "" {
			t.Fatalf("run = %+v", s.Run)
		}
	}
	mirrored := func(id string, snaps int) {
		t.Helper()
		pollUntil(t, 60*time.Second, "the copy on Bob has the snapshots", func() bool {
			l, err := a.api.Snapshots(ctx, id, "Bob")
			s, _ := a.api.Set(ctx, id)
			return err == nil && len(l.Snapshots) == snaps && len(s.Destinations) == 1 && s.Destinations[0].Mirror.FilesBehind == 0
		})
	}
	restoreFrom := func(id, from, snapshot string) (localapi.RestoreJob, string) {
		t.Helper()
		target := filepath.Join(t.TempDir(), "out")
		job, err := a.api.Restore(ctx, id, localapi.RestoreRequest{From: from, Snapshot: snapshot, Target: target})
		if err != nil {
			t.Fatal(err)
		}
		pollUntil(t, time.Minute, "restore from "+from, func() bool {
			job, _ = a.api.RestoreStatus(ctx, job.ID)
			return job.State != localapi.RestoreRunning
		})
		return job, target
	}
	same := func(t *testing.T, want, got string) bool {
		a, _ := os.ReadFile(want)
		b, err := os.ReadFile(got)
		return err == nil && string(a) == string(b)
	}

	backup(family.ID)
	backup(other.ID)
	mirrored(family.ID, 1)
	mirrored(other.ID, 1)

	// Each set restores its own data, from here and from Bob.
	for _, from := range []string{"local", "Bob"} {
		for _, c := range []struct{ id, src, name string }{{family.ID, srcF, "family.bin"}, {other.ID, srcO, "other.bin"}} {
			job, target := restoreFrom(c.id, from, "latest")
			if job.State != localapi.RestoreDone || !same(t, filepath.Join(c.src, c.name), filepath.Join(restoredAt(target, c.src), c.name)) {
				t.Errorf("restore of %s from %s: %+v", c.name, from, job)
			}
		}
	}

	// A friend's repository is read without a lock or the local cache,
	// with the local key as the hint.
	st := a.d.store.Get()
	p, _ := st.Pairing(a.onlyPartner().ID)
	repo, err := a.d.friendRepo(st, p, family.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !repo.NoLock || !repo.NoCache || repo.KeyHint == "" || repo.KeyHint != a.d.localKeyID(family.ID) {
		t.Errorf("friend repo: no-lock %v no-cache %v key hint %q", repo.NoLock, repo.NoCache, repo.KeyHint)
	}

	// A snapshot only Bob still has (forgotten here) restores from Bob.
	firstSnap := mustSnapshots(t, a, family.ID, "local")[0].ID
	v1, _ := os.ReadFile(filepath.Join(srcF, "family.bin"))
	write(srcF, "family.bin", 200_000)
	backup(family.ID)
	mirrored(family.ID, 2)
	key, _ := householdKey(a.d.store.Get())
	pw, _ := household.SetPassword(key, family.ID)
	// The forget stands in for the retention, so it is recorded as the
	// retention records what it removes (contracts §21.8.5): Bob's copy
	// then holds a snapshot that this server removed, and is not merged
	// back as one it lost. (run.last_prune_at is not set, so no round
	// deletes it on Bob either.)
	l := a.d.live(family.ID)
	l.op.Lock()
	l.rw.Lock()
	listed, lerr := a.d.listForRetention(family.ID)
	ferr := forgetOne(bin, a.d.setLocalRepo(family.ID), pw, firstSnap, t.TempDir())
	if lerr == nil {
		a.d.recordPruned(family.ID, "Family", listed)
	}
	l.rw.Unlock()
	l.op.Unlock()
	if ferr != nil || lerr != nil {
		t.Fatal(ferr, lerr)
	}
	// Nothing is written on the friend, not even a lock: with the copy's
	// locks/ not writable, the restore still works.
	bobLocks := filepath.Join(b.cfg.DataDir, ReposDir, b.onlyPartner().ID, "sets", family.ID, "locks")
	os.MkdirAll(bobLocks, 0o700)
	os.Chmod(bobLocks, 0o500)
	job, target := restoreFrom(family.ID, "Bob", firstSnap)
	os.Chmod(bobLocks, 0o700)
	if job.State != localapi.RestoreDone {
		t.Errorf("restoring the forgotten snapshot from Bob: %+v", job)
	} else if got, _ := os.ReadFile(filepath.Join(restoredAt(target, srcF), "family.bin")); string(got) != string(v1) {
		t.Error("the snapshot restored from Bob is not the first one")
	}

	bobDir := filepath.Join(b.cfg.DataDir, ReposDir, b.onlyPartner().ID, "sets", family.ID)
	// flip alters files on Bob in place (same size) and returns a function
	// that puts them back.
	flip := func(pattern string) func() {
		t.Helper()
		files, _ := filepath.Glob(filepath.Join(bobDir, pattern))
		if len(files) == 0 {
			t.Fatalf("no %s on Bob", pattern)
		}
		orig := map[string][]byte{}
		for _, f := range files {
			raw, _ := os.ReadFile(f)
			orig[f] = slices.Clone(raw)
			raw[len(raw)/2] ^= 1
			os.Chmod(f, 0o600)
			os.WriteFile(f, raw, 0o600)
		}
		return func() {
			for f, raw := range orig {
				os.WriteFile(f, raw, 0o600)
			}
		}
	}

	// Bob's indexes damaged: a restore from Bob reads them, not the local
	// cache (which holds the same, intact, indexes), and fails.
	unflip := flip("index/*")
	if job, _ := restoreFrom(family.ID, "Bob", "latest"); job.State != localapi.RestoreFailed {
		t.Errorf("a restore from a damaged copy: %+v", job)
	}
	unflip()

	// Alice freezes her data on Bob's box first: a repair (contracts
	// §21.8.4) needs the area there not to be frozen, so the damage below
	// stays reported until she unfreezes it.
	if _, err := a.api.FreezeHold(ctx, p.ID, localapi.WhereThere); err != nil {
		t.Fatal(err)
	}
	pollUntil(t, 30*time.Second, "Bob's report says frozen by Alice", func() bool {
		pp, _ := a.api.Partner(ctx, p.ID)
		return pp.Hold.There.FrozenByOwner
	})

	// Bob's packs damaged. A round's spot-check reads one pack a day; let
	// the next round be due for it. It finds the damage: the copy is not
	// complete, the set warns, the my-data damage alert starts.
	flip("data/*/*")
	ml := a.d.mirrorOf(family.ID, p.ID)
	a.d.runner.mu.Lock()
	ml.lastPackCheck = time.Time{}
	a.d.runner.mu.Unlock()
	var s localapi.Set
	pollUntil(t, 60*time.Second, "the mirror finds the damage on Bob", func() bool {
		s, _ = a.api.Set(ctx, family.ID)
		return len(s.Destinations) == 1 && s.Destinations[0].Mirror.State == localapi.MirrorDamaged && strings.Contains(s.Destinations[0].Mirror.LastError, "first: data/")
	})
	if m := s.Destinations[0].Mirror; m.RemoteDamaged == 0 || !hasWarning(s, localapi.WarnMirrorDamaged) {
		t.Errorf("damaged copy: %+v, warnings %+v", m, s.Warnings)
	}
	complete := s.Destinations[0].Mirror.LastCompleteAt
	pollUntil(t, 20*time.Second, "the damage alert", func() bool { return activeAlert(t, a, alert.ScrubCorruptMyData, family.ID) })
	// Later rounds (every second) check no pack for a day, except those
	// found damaged: the damage stays reported. (A review found that a
	// round that does not pick the damaged file calls the copy intact.)
	for end := time.Now().Add(4 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		s, _ = a.api.Set(ctx, family.ID)
		// The state is "copying" while a round runs; the count, the
		// warning and the last complete round must hold throughout.
		m := s.Destinations[0].Mirror
		if (m.State != localapi.MirrorDamaged && m.State != localapi.MirrorCopying) || m.RemoteDamaged == 0 || !m.LastCompleteAt.Equal(complete) || !hasWarning(s, localapi.WarnMirrorDamaged) {
			t.Fatalf("a later round forgot the damage: %+v %+v", m, s.Warnings)
		}
	}
	// Bob loses the newest snapshot: the list from Bob says so.
	snaps, _ := filepath.Glob(filepath.Join(bobDir, "snapshots", "*"))
	newest := a.d.store.Get()
	nb, _ := newest.BackupSet(family.ID)
	rec, _ := nb.Run.FindMirror(p.ID)
	for _, f := range snaps {
		if filepath.Base(f) == rec.NewestSnapshot {
			raw, _ := os.ReadFile(f)
			raw[len(raw)/2] ^= 1
			os.Chmod(f, 0o600)
			os.WriteFile(f, raw, 0o600)
		}
	}
	list, err := a.api.Snapshots(ctx, family.ID, "Bob")
	if err != nil {
		t.Fatal(err)
	}
	// restic's own warning (it skips the damaged file and exits 0), and
	// bwf's: the newest snapshot it copied there is not in the list (the
	// only sign when the friend lost the file: restic then says nothing).
	var ignoring, newestGone bool
	for _, w := range list.Warnings {
		ignoring = ignoring || strings.Contains(w, "Ignoring")
		newestGone = newestGone || (strings.Contains(w, "is not in its copy") && strings.Contains(w, shortID(rec.NewestSnapshot)))
	}
	if len(list.Snapshots) != 1 || !ignoring || !newestGone {
		t.Errorf("snapshots from Bob without the newest: %+v", list)
	}
	// A restore of "latest" from Bob says so too (restic would restore
	// the older snapshot without a word; here it fails on the damaged
	// packs, and the warning is kept with the error).
	job, _ = restoreFrom(family.ID, "Bob", "latest")
	if !slices.ContainsFunc(job.Warnings, func(w string) bool { return strings.Contains(w, "is not in its copy") }) {
		t.Errorf("restore of latest from Bob without the newest: %+v", job)
	}
	// Unfrozen, the next rounds repair the damaged files there (delete
	// into Bob's hold, upload again) and the damage is gone.
	if _, err := a.api.UnfreezeHold(ctx, p.ID, localapi.WhereThere); err != nil {
		t.Fatal(err)
	}
	pollUntil(t, 60*time.Second, "the copy on Bob repaired", func() bool {
		s, _ = a.api.Set(ctx, family.ID)
		m := s.Destinations[0].Mirror
		return m.RemoteDamaged == 0 && m.RepairedFiles > 0 && m.State == localapi.MirrorIdle && !hasWarning(s, localapi.WarnMirrorDamaged)
	})

	// Household recovery with word 42 miscopied: the key is tried on Bob's
	// copy of Other (intact) and accepted with a notice. A review found it
	// was always refused, because the key was looked for in the state
	// before the sheet's key was used.
	words := sheetWordsOf(key)
	wl := pairing.WordList()
	words[41] = wl[(slices.Index(wl, words[41])+1)%len(wl)]
	if err := a.d.store.Update(func(s *state.State) error {
		s.Recovery = state.Recovery{}
		s.Sets = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var rs localapi.RecoveryStatus
	pollUntil(t, 60*time.Second, "import with word 42 miscopied", func() bool {
		rs, err = a.api.RecoveryImport(ctx, words)
		return err == nil
	})
	if !strings.Contains(rs.Notice, "41 or 42") {
		t.Errorf("notice = %q", rs.Notice)
	}
	if got, _ := householdKey(a.d.store.Get()); got != key {
		t.Error("the imported key differs")
	}
	_ = other
}

// mustSnapshots lists a set's snapshots, oldest first.
func mustSnapshots(t *testing.T, b *testBox, id, from string) []localapi.SnapshotInfo {
	t.Helper()
	l, err := b.api.Snapshots(context.Background(), id, from)
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(l.Snapshots, func(x, y localapi.SnapshotInfo) int { return x.Time.Compare(y.Time) })
	return l.Snapshots
}

// forgetOne removes one snapshot from a repository and prunes it, with
// the password on standard input.
func forgetOne(bin, repo string, pw state.SecretString, id, cache string) error {
	cmd := exec.Command(bin, "-r", repo, "forget", "--prune", id)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + cache, "RESTIC_CACHE_DIR=" + cache}
	cmd.Stdin = strings.NewReader(pw.Reveal() + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, out)
	}
	return nil
}

// sheetWordsOf is the 42 words of a key's recovery sheet, in order.
func sheetWordsOf(k household.Key) []string {
	rows, final := household.Sheet(k)
	var out []string
	for _, r := range rows {
		out = append(out, r[:]...)
	}
	return append(out, final[:]...)
}

// TestScrubOrder: the pairing whose area was scrubbed longest ago (never
// first) is scrubbed first, so one large area cannot keep the others
// behind it pass after pass.
func TestScrubOrder(t *testing.T) {
	t.Parallel()
	d := &Daemon{}
	now := time.Now()
	d.scrub.recs = map[string]map[string]state.ScrubRecord{
		"recent": {"default": {Repository: "default", LastPassAt: now}},
		"old":    {"default": {Repository: "default", LastPassAt: now.Add(-48 * time.Hour)}, "s": {Repository: "s", LastPassAt: now}},
	}
	got := d.scrubOrder([]state.Pairing{{ID: "recent"}, {ID: "old"}, {ID: "never"}})
	var ids []string
	for _, p := range got {
		ids = append(ids, p.ID)
	}
	if want := []string{"never", "old", "recent"}; !slices.Equal(ids, want) {
		t.Errorf("order %v, want %v", ids, want)
	}
}

// stallConn holds every read and write while stall is set, until the
// connection is closed: a friend's storage that has stopped answering
// (and, once the friend is gone, a connection that never says so).
type stallConn struct {
	net.Conn
	stall  *atomic.Bool
	closed chan struct{}
	once   sync.Once
}

func (c *stallConn) Write(p []byte) (int, error) {
	if c.stall.Load() {
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

func (c *stallConn) Read(p []byte) (int, error) {
	if c.stall.Load() {
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Read(p)
}

func (c *stallConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func (c *stallConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// TestMirrorRoundStopsWhenTunnelDrops: a round stuck on a friend that
// stopped answering ends a few seconds after the friend's tunnel goes
// down, not when the request deadline (minutes) passes, so it does not
// hold the set's shared lock (which retention needs). A review found
// nothing bounded a round.
func TestMirrorRoundStopsWhenTunnelDrops(t *testing.T) {
	t.Parallel()
	bin := restictest.Find(t)
	var stall atomic.Bool
	t.Cleanup(func() { stall.Store(false) })
	cfg := func(c *Config) {
		m5Config(nil)(c)
		c.ResticPath = bin
		c.Timing.MirrorInterval = time.Hour
		c.Timing.MirrorRetry = time.Hour
	}
	w := newEchoWorld(t)
	a := w.newBox("Alice", func(c *Config) {
		cfg(c)
		c.TunnelConnHook = func(partner netip.AddrPort, c net.Conn, dialed bool) net.Conn {
			if dialed && partner.Port() == storage.Port {
				return &stallConn{Conn: c, stall: &stall, closed: make(chan struct{})}
			}
			return c
		}
	})
	b := w.newBox("Bob", cfg)
	ctx := context.Background()
	inv, err := a.api.CreateInvite(ctx, 200_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.api.Accept(ctx, inv.Invite, 200_000_000); err != nil {
		t.Fatal(err)
	}
	a.waitConnected(30 * time.Second)
	b.waitConnected(30 * time.Second)
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "f"), []byte("some data"), 0o644)
	set, err := a.api.CreateSet(ctx, localapi.SetRequest{Label: ptr("Docs"), Sources: &[]string{src}, Destinations: &[]string{"Bob"}})
	if err != nil {
		t.Fatal(err)
	}
	stall.Store(true)
	if _, err := a.api.RunSet(ctx, set.ID); err != nil {
		t.Fatal(err)
	}
	copying := func() bool {
		s, _ := a.api.Set(ctx, set.ID)
		return len(s.Destinations) == 1 && s.Destinations[0].Mirror.State == localapi.MirrorCopying
	}
	pollUntil(t, 60*time.Second, "a round to Bob starts", copying)
	time.Sleep(3 * time.Second)
	if !copying() {
		t.Fatal("the round did not stall")
	}
	b.stop()
	start := time.Now()
	pollUntil(t, 30*time.Second, "the stuck round ends once Bob is gone", func() bool { return !copying() })
	s, _ := a.api.Set(ctx, set.ID)
	if m := s.Destinations[0].Mirror; !strings.Contains(m.LastError, "connection went down") && m.State != localapi.MirrorWaiting {
		t.Errorf("after %v: %+v", time.Since(start), m)
	}
}

// TestMirrorDamagedWarningWhileCopying: the mirror_damaged warning comes
// from the damage count, so it stays while a round runs (state
// "copying"); a run under -race showed it flicker off.
func TestMirrorDamagedWarningWhileCopying(t *testing.T) {
	t.Parallel()
	d := &Daemon{now: time.Now}
	b := state.BackupSet{ID: "0123456789abcdef0123456789abcdef"}
	for _, tc := range []struct {
		m    localapi.MirrorState
		want bool
	}{
		{localapi.MirrorState{State: localapi.MirrorDamaged, RemoteDamaged: 2, LastError: "2 files are damaged"}, true},
		{localapi.MirrorState{State: localapi.MirrorCopying, RemoteDamaged: 2}, true},
		{localapi.MirrorState{State: localapi.MirrorIdle}, false},
	} {
		v := localapi.Set{Destinations: []localapi.SetDestination{{Partner: "Bob", Mirror: tc.m}}}
		ws := d.setWarnings(&state.State{}, b, v)
		i := slices.IndexFunc(ws, func(w localapi.Warning) bool { return w.Code == localapi.WarnMirrorDamaged })
		if (i >= 0) != tc.want || (i >= 0 && !strings.Contains(ws[i].Message, "damaged")) {
			t.Errorf("%+v: warnings %+v", tc.m, ws)
		}
	}
}
