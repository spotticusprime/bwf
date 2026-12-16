package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/backupwithfriends/bwf/internal/restic"
	"github.com/backupwithfriends/bwf/internal/restoreplan"
)

func TestPickSnapshot(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	snaps := []restic.Snapshot{{ID: "aaaa1111", Time: t0.Add(time.Hour)}, {ID: "aaaa2222", Time: t0}, {ID: "bbbb3333", Time: t0.Add(-time.Hour)}}
	if s, err := pickSnapshot(snaps, "latest"); err != nil || s.ID != "aaaa1111" {
		t.Errorf("latest: %v %v", s.ID, err)
	}
	if s, err := pickSnapshot(snaps, "bbbb"); err != nil || s.ID != "bbbb3333" {
		t.Errorf("prefix: %v %v", s.ID, err)
	}
	if _, err := pickSnapshot(snaps, "aaaa"); !hasStatus(err, 400) {
		t.Errorf("ambiguous: %v", err)
	}
	if _, err := pickSnapshot(snaps, "cccc"); !hasStatus(err, 404) {
		t.Errorf("unknown: %v", err)
	}
	if _, err := pickSnapshot(nil, "latest"); !hasStatus(err, 409) {
		t.Errorf("none: %v", err)
	}
}

func hasStatus(err error, status int) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.status == status
}

// fakeRun restores each include (relative to the snapshot path's folder)
// as a folder with one file, as restic does.
type fakeRun struct {
	calls []string
	fail  error
}

func (f *fakeRun) run(_ context.Context, snapshot, target string, includes []string) ([]string, error) {
	f.calls = append(f.calls, snapshot+" -> "+target+" "+strings.Join(includes, ","))
	for _, inc := range includes {
		dir := filepath.Join(target, filepath.FromSlash(inc))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o600)
	}
	return []string{"a warning"}, f.fail
}

// TestRunPlan: a folder that keeps its name is restored straight into
// its destination's parent; one with another name goes through a staging
// folder beside it and is renamed into place; an empty destination that
// exists makes way; nothing is left behind.
func TestRunPlan(t *testing.T) {
	top := t.TempDir()
	plan, err := restoreplan.Plan(restoreplan.Request{
		Paths: []string{"/home/me/Documents", "/srv/data"}, Target: filepath.Join(top, "out"),
		Destinations: map[string]string{"/srv/data": filepath.Join(top, "elsewhere", "data-back")},
		Join:         filepath.Join, Escape: func(s string) string { return s },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(plan[0].To, 0o700); err != nil { // empty, exists
		t.Fatal(err)
	}
	f := &fakeRun{}
	w, err := runPlan(context.Background(), f.run, "job1", "snap1", plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"snap1:/home/me -> " + filepath.Join(top, "out") + " /Documents",
		"snap1:/srv -> " + filepath.Join(top, "elsewhere", ".bwf-restore-job1-1") + " /data",
	}
	if strings.Join(f.calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("runs:\n%s\nwant:\n%s", strings.Join(f.calls, "\n"), strings.Join(want, "\n"))
	}
	for _, p := range []string{filepath.Join(top, "out", "Documents", "f"), filepath.Join(top, "elsewhere", "data-back", "f")} {
		if _, err := os.Stat(p); err != nil {
			t.Error(err)
		}
	}
	if ents, _ := os.ReadDir(filepath.Join(top, "elsewhere")); len(ents) != 1 {
		t.Errorf("left beside the destination: %v", ents)
	}
	if len(w) != 2 || w[0] != "/home/me/Documents: a warning" {
		t.Errorf("warnings %q", w)
	}
	if n, _ := restoreTotals(plan); n != 2 {
		t.Errorf("files %d", n)
	}
}

// TestRunPlanReadOnlyFolder: a folder restored read-only (mode 0555) can
// still be moved to a destination with another name (Linux refuses to
// move a directory one cannot write to another parent), and keeps its
// mode.
func TestRunPlanReadOnlyFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}
	top := t.TempDir()
	plan, _ := restoreplan.Plan(restoreplan.Request{Paths: []string{"/srv/ro"}, Target: top,
		Destinations: map[string]string{"/srv/ro": filepath.Join(top, "other")},
		Join:         filepath.Join, Escape: func(s string) string { return s }})
	run := func(_ context.Context, _, target string, includes []string) ([]string, error) {
		dir := filepath.Join(target, filepath.FromSlash(includes[0]))
		os.MkdirAll(dir, 0o700)
		return nil, os.Chmod(dir, 0o555)
	}
	if _, err := runPlan(context.Background(), run, "j", "s", plan, nil); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(top, "other"))
	if err != nil || fi.Mode().Perm() != 0o555 {
		t.Fatalf("moved folder: %v %v", fi, err)
	}
	os.Chmod(filepath.Join(top, "other"), 0o700)
}

// TestRunPlanFailure: a folder that fails does not stop the others; what
// it restored is still moved into place, and messages name the
// destination, not the staging folder; a run that restores nothing is an
// error. (Measured on Windows: a symbolic link on the Desktop, which a
// normal user may not create, failed the Desktop folder.)
func TestRunPlanFailure(t *testing.T) {
	top := t.TempDir()
	plan, _ := restoreplan.Plan(restoreplan.Request{
		Paths: []string{"/a/one", "/a/two"}, Target: top,
		Destinations: map[string]string{"/a/one": filepath.Join(top, "first")},
		Join:         filepath.Join, Escape: func(s string) string { return s },
	})
	stage := filepath.Join(top, ".bwf-restore-j-0", "one")
	f := &fakeRun{fail: errors.New("boom at " + filepath.Join(stage, "link"))}
	_, err := runPlan(context.Background(), f.run, "j", "s", plan, nil)
	want := "/a/one: boom at " + filepath.Join(top, "first", "link") + "; /a/two: boom at " + filepath.Join(top, ".bwf-restore-j-0", "one", "link")
	if err == nil || err.Error() != want || len(f.calls) != 2 {
		t.Fatalf("err %v\nwant %s\ncalls %v", err, want, f.calls)
	}
	for _, p := range []string{filepath.Join(top, "first", "f"), filepath.Join(top, "two", "f")} {
		if _, err := os.Stat(p); err != nil {
			t.Error("a restore was not moved into place:", err)
		}
	}
	empty := func(context.Context, string, string, []string) ([]string, error) { return nil, nil }
	for _, dest := range []map[string]string{nil, {"/a/two": filepath.Join(t.TempDir(), "renamed")}} {
		fresh, _ := restoreplan.Plan(restoreplan.Request{Paths: []string{"/a/two"}, Target: t.TempDir(), Destinations: dest,
			Join: filepath.Join, Escape: func(s string) string { return s }})
		if _, err := runPlan(context.Background(), empty, "k", "s", fresh, nil); err == nil || !strings.Contains(err.Error(), "nothing in the snapshot matched") {
			t.Fatalf("nothing restored (%v): %v", dest, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := runPlan(ctx, (&fakeRun{}).run, "c", "s", plan, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

// TestPlanRestoreDestinations: every destination is checked as a target
// was, and none may hold another.
func TestPlanRestoreDestinations(t *testing.T) {
	w := newTestWorld(t)
	a := w.newBox("Alice", nil)
	top := t.TempDir()
	snap := restic.Snapshot{ID: "s", Paths: []string{"/a/one", "/b/two"}}
	if _, err := a.d.planRestore(snap, top, nil, map[string]string{"/b/two": filepath.Join(top, "one", "x")}, false); err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Errorf("nested destinations: %v", err)
	}
	full := filepath.Join(top, "one")
	os.MkdirAll(full, 0o700)
	os.WriteFile(filepath.Join(full, "z"), nil, 0o600)
	if _, err := a.d.planRestore(snap, top, nil, nil, false); err == nil || !strings.Contains(err.Error(), "destination of /a/one: the directory is not empty") {
		t.Errorf("a destination that is not empty: %v", err)
	}
	if _, err := a.d.planRestore(snap, "", nil, map[string]string{"/a/one": filepath.Join(a.cfg.DataDir, "x"), "/b/two": ""}, false); err == nil || !strings.Contains(err.Error(), "data directory") {
		t.Errorf("a destination in the data directory: %v", err)
	}
	fs, err := a.d.planRestore(snap, filepath.Join(top, "new"), nil, nil, false)
	if err != nil || len(fs) != 2 || fs[1].To != filepath.Join(top, "new", "two") {
		t.Errorf("plan: %+v %v", fs, err)
	}
}

// TestStagingJournal: while a folder is staged, the journal names it; a
// bwfd killed then moves the restored files into place at its next start
// (or says where they are when the destination is taken).
func TestStagingJournal(t *testing.T) {
	top := t.TempDir()
	j := &stagingJournal{path: filepath.Join(top, "restore-staging.json")}
	plan, _ := restoreplan.Plan(restoreplan.Request{Paths: []string{"/a/one"}, Target: top,
		Destinations: map[string]string{"/a/one": filepath.Join(top, "renamed")},
		Join:         filepath.Join, Escape: func(s string) string { return s }})
	var during []byte
	run := func(_ context.Context, _, target string, includes []string) ([]string, error) {
		during, _ = os.ReadFile(j.path)
		return (&fakeRun{}).run(context.Background(), "", target, includes)
	}
	if _, err := runPlan(context.Background(), run, "j", "s", plan, j); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(during), ".bwf-restore-j-0") {
		t.Errorf("the journal during the restore: %s", during)
	}
	if _, err := os.Stat(j.path); !os.IsNotExist(err) {
		t.Errorf("the journal stays after the restore: %v", err)
	}

	// As a killed bwfd leaves it.
	stage := filepath.Join(top, ".bwf-restore-k-0")
	os.MkdirAll(filepath.Join(stage, "two"), 0o700)
	os.WriteFile(filepath.Join(stage, "two", "f"), []byte("x"), 0o600)
	stage2 := filepath.Join(top, ".bwf-restore-k-1")
	os.MkdirAll(filepath.Join(stage2, "three"), 0o700)
	os.MkdirAll(filepath.Join(top, "taken", "x"), 0o700)
	j.list = []stagedFolder{
		{Stage: stage, Got: filepath.Join(stage, "two"), To: filepath.Join(top, "two")},
		{Stage: stage2, Got: filepath.Join(stage2, "three"), To: filepath.Join(top, "taken")},
	}
	j.save()
	j2 := &stagingJournal{path: j.path}
	msgs := j2.recoverStaging()
	if len(msgs) != 2 || !strings.Contains(msgs[0], "moved into") || !strings.Contains(msgs[1], "is taken") {
		t.Errorf("messages %q", msgs)
	}
	if _, err := os.Stat(filepath.Join(top, "two", "f")); err != nil {
		t.Error("not moved into place:", err)
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Error("the staging folder stays")
	}
	if _, err := os.Stat(j.path); !os.IsNotExist(err) {
		t.Error("the journal stays")
	}
}

// TestRunPlanUnremovableDestination: an empty destination that cannot be
// removed (a mount point; here, in a folder one cannot write) gets the
// folder's contents, from restic's <id>:<folder> form.
func TestRunPlanUnremovableDestination(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}
	top := t.TempDir()
	mnt := filepath.Join(top, "locked", "mnt")
	os.MkdirAll(mnt, 0o700)
	os.Chmod(filepath.Join(top, "locked"), 0o555)
	defer os.Chmod(filepath.Join(top, "locked"), 0o700)
	plan, _ := restoreplan.Plan(restoreplan.Request{Paths: []string{"/srv/photos"}, Target: top,
		Destinations: map[string]string{"/srv/photos": mnt}, Includes: []string{"/srv/photos/2025/a.jpg"},
		Join: filepath.Join, Escape: func(s string) string { return s }})
	f := &fakeRun{}
	w, err := runPlan(context.Background(), f.run, "j", "s", plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(w, "\n"), "could not be replaced") {
		t.Errorf("no warning that the folder's own metadata was not restored: %q", w)
	}
	if len(f.calls) != 1 || f.calls[0] != "s:/srv/photos -> "+mnt+" /2025/a.jpg" {
		t.Errorf("calls %v", f.calls)
	}
	if _, err := os.Stat(filepath.Join(mnt, "2025", "a.jpg", "f")); err != nil {
		t.Error(err)
	}
}

// TestRunPlanDestinationGainedFiles: a destination is new or empty when
// a restore is planned (checkTarget), but a local restore then waits for
// the set's lock, which a backup can hold for hours. A destination that
// holds a file by the time the restore runs is not restored into: restic
// would replace the file. (It used to fall into the branch for a folder
// that cannot be removed, and restic wrote into it.) The other folders
// of the plan are still restored.
func TestRunPlanDestinationGainedFiles(t *testing.T) {
	top := t.TempDir()
	plan, err := restoreplan.Plan(restoreplan.Request{Paths: []string{"/home/a/Documents", "/home/a/Pictures", "/home/a/Music"}, Target: top,
		Destinations: map[string]string{"/home/a/Music": filepath.Join(top, "elsewhere")},
		Join:         filepath.Join, Escape: func(s string) string { return s }})
	if err != nil {
		t.Fatal(err)
	}
	plan = restoreplan.Restored(plan)
	var docs, pics, music string
	for _, f := range plan {
		switch f.From {
		case "/home/a/Documents":
			docs = f.To
		case "/home/a/Pictures":
			pics = f.To
		case "/home/a/Music":
			music = f.To
		}
	}
	// While the job waits: Documents gains a file, Music (which goes
	// through a staging folder) a folder, Pictures stays free.
	late := filepath.Join(docs, "report.txt")
	os.MkdirAll(docs, 0o700)
	os.WriteFile(late, []byte("written after the plan was checked"), 0o600)
	os.MkdirAll(filepath.Join(music, "new album"), 0o700)

	f := &fakeRun{}
	j := &stagingJournal{path: filepath.Join(t.TempDir(), "journal.json")}
	_, err = runPlan(context.Background(), f.run, "j", "s", plan, j)
	if err == nil {
		t.Fatal("the restore into destinations that gained files did not fail")
	}
	for _, want := range []string{docs + " is no longer empty", `"report.txt"`, music + " is no longer empty", "nothing was restored into it"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not say %q: %v", want, err)
		}
	}
	if got, _ := os.ReadFile(late); string(got) != "written after the plan was checked" {
		t.Errorf("the late file now holds %q", got)
	}
	if ents, _ := os.ReadDir(docs); len(ents) != 1 {
		t.Errorf("something was restored into %s: %v", docs, ents)
	}
	if ents, _ := os.ReadDir(music); len(ents) != 1 {
		t.Errorf("something was restored into %s: %v", music, ents)
	}
	if len(f.calls) != 1 || !strings.Contains(f.calls[0], "Pictures") {
		t.Errorf("restic ran for %v, want only the free destination", f.calls)
	}
	if _, err := os.Stat(filepath.Join(pics, "f")); err != nil {
		t.Errorf("the free destination was not restored: %v", err)
	}
	if m, _ := filepath.Glob(filepath.Join(top, ".bwf-restore-*")); len(m) != 0 {
		t.Errorf("staging folders left: %v", m)
	}

	// A destination that became a file.
	file := filepath.Join(t.TempDir(), "Documents")
	os.WriteFile(file, []byte("x"), 0o600)
	one := []restoreplan.Folder{{From: "/home/a/Documents", To: file, Parent: "/home/a", Base: "Documents", Tree: "/home/a/Documents", Includes: []string{"/Documents"}}}
	if _, err := runPlan(context.Background(), (&fakeRun{}).run, "j", "s", one, j); err == nil || !strings.Contains(err.Error(), "is not a folder") {
		t.Errorf("a destination that became a file: %v", err)
	}
	if got, _ := os.ReadFile(file); string(got) != "x" {
		t.Errorf("the file now holds %q", got)
	}
}

// TestRunPlanSameNames: two folders with the same last part go to
// target/<account>/<name>, each restored straight into the folder made
// for it.
func TestRunPlanSameNames(t *testing.T) {
	top := t.TempDir()
	out := filepath.Join(top, "out")
	plan, err := restoreplan.Plan(restoreplan.Request{
		Paths: []string{"/home/alex/Documents", "/home/sam/Documents"}, Target: out,
		Join: filepath.Join, Escape: func(s string) string { return s },
	})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeRun{}
	if _, err := runPlan(context.Background(), f.run, "job1", "snap1", plan, nil); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"snap1:/home/alex -> " + filepath.Join(out, "alex") + " /Documents",
		"snap1:/home/sam -> " + filepath.Join(out, "sam") + " /Documents",
	}
	if strings.Join(f.calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("runs:\n%s\nwant:\n%s", strings.Join(f.calls, "\n"), strings.Join(want, "\n"))
	}
	for _, p := range []string{filepath.Join(out, "alex", "Documents", "f"), filepath.Join(out, "sam", "Documents", "f")} {
		if _, err := os.Stat(p); err != nil {
			t.Error(err)
		}
	}
}
