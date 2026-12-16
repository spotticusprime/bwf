package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/backupwithfriends/bwf/internal/localapi"
	"github.com/backupwithfriends/bwf/internal/restic"
	"github.com/backupwithfriends/bwf/internal/restoreplan"
)

// A restore is laid out by backed-up folder (contracts §19.12.1,
// restoreplan): each folder goes to its own destination, restic restores
// the folder's parent with an include of the folder into a staging folder
// beside the destination, and the folder is then renamed into place. A
// rename keeps the folder's own restored permissions and times, and no
// folder above it is created (measured on Windows with restic 0.18.1: a
// restored C\Users took C:\Users's permissions, so a normal user could not
// delete the restore).

// pickSnapshot finds ref ("latest" or a snapshot id or its start) among
// snaps.
func pickSnapshot(snaps []restic.Snapshot, ref string) (restic.Snapshot, error) {
	if len(snaps) == 0 {
		return restic.Snapshot{}, conflict("there is no snapshot to restore yet")
	}
	if ref == "latest" {
		return slices.MaxFunc(snaps, func(a, b restic.Snapshot) int { return a.Time.Compare(b.Time) }), nil
	}
	var hit []restic.Snapshot
	for _, s := range snaps {
		if strings.HasPrefix(s.ID, ref) {
			hit = append(hit, s)
		}
	}
	switch len(hit) {
	case 0:
		return restic.Snapshot{}, notFound("no snapshot " + ref)
	case 1:
		return hit[0], nil
	}
	return restic.Snapshot{}, badRequest("snapshot: " + ref + " matches more than one snapshot; give more of its id")
}

// planRestore lays a restore of snap out and checks every destination
// (checkTarget: absolute, outside the data directory, new or empty,
// mounted in a container unless forced; none inside another).
func (d *Daemon) planRestore(snap restic.Snapshot, target string, includes []string, dests map[string]string, force bool) ([]restoreplan.Folder, error) {
	if target != "" {
		if !filepath.IsAbs(target) {
			return nil, badRequest("target: must be an absolute path")
		}
		target = filepath.Clean(target)
	}
	windows := runtime.GOOS == "windows"
	fs, err := restoreplan.Plan(restoreplan.Request{
		Paths: snap.Paths, Includes: includes, Target: target, Destinations: dests,
		FoldCase: windows || runtime.GOOS == "darwin",
		Join:     filepath.Join,
		Escape:   func(p string) string { return includePattern(p, windows) },
	})
	if err != nil {
		return nil, badRequest(err.Error())
	}
	fold := windows || runtime.GOOS == "darwin"
	key := func(p string) string {
		if fold {
			return strings.ToLower(p)
		}
		return p
	}
	for i := range fs {
		if fs[i].To == "" {
			continue // left out
		}
		to, err := d.checkTarget(fs[i].To, force)
		if err != nil {
			var ae *apiError
			if errors.As(err, &ae) {
				ae.msg = strings.Replace(ae.msg, "target: ", "destination of "+fs[i].From+": ", 1)
			}
			return nil, err
		}
		fs[i].To = to
		for _, g := range fs[:i] {
			if g.To == "" {
				continue
			}
			a, b := key(to), key(g.To)
			if a == b || strings.HasPrefix(a, b+string(filepath.Separator)) || strings.HasPrefix(b, a+string(filepath.Separator)) {
				return nil, badRequest(fmt.Sprintf("destinations: %s (for %s) and %s (for %s) overlap; give each folder its own place", g.To, g.From, to, fs[i].From))
			}
		}
	}
	return fs, nil
}

// jobFolders is a plan as the API shows it: a job's folders, or with
// all, a plan's (left-out folders too, and the default destinations).
func jobFolders(fs []restoreplan.Folder, all bool) []localapi.RestoreFolder {
	var out []localapi.RestoreFolder
	for _, f := range fs {
		if all {
			out = append(out, localapi.RestoreFolder{From: f.From, To: f.To, Default: f.Default})
		} else if f.To != "" {
			out = append(out, localapi.RestoreFolder{From: f.From, To: f.To})
		}
	}
	return out
}

// restoreRun runs one restic restore (snapshot may be "id:/sub/path").
type restoreRun func(ctx context.Context, snapshot, target string, includes []string) ([]string, error)

// runPlan restores each folder of a plan from snapshot id, in order. A
// folder that fails does not stop the others (restic itself restores
// what it can of a folder and reports the rest); a cancel does. What was
// restored stays. Warnings and errors name their folder when there is
// more than one.
func runPlan(ctx context.Context, run restoreRun, jobID, id string, fs []restoreplan.Folder, j *stagingJournal) ([]string, error) {
	var warnings, failed []string
	for i, f := range fs {
		if err := ctx.Err(); err != nil {
			return warnings, err
		}
		w, err := restoreFolder(ctx, run, jobID, id, f, i, j)
		for _, x := range w {
			if len(fs) > 1 {
				x = f.From + ": " + x
			}
			warnings = append(warnings, x)
		}
		if err != nil {
			if ctx.Err() != nil {
				return warnings, err
			}
			msg := err.Error()
			if len(fs) > 1 {
				msg = f.From + ": " + msg
			}
			failed = append(failed, msg)
		}
	}
	if len(failed) > 0 {
		return warnings, errors.New(strings.Join(failed, "; "))
	}
	return warnings, nil
}

// restoreFolder restores one folder into f.To. When f.To keeps the
// folder's own name (the usual case), restic restores straight into its
// parent (it leaves the parent's own metadata alone; measured). Otherwise
// it restores into a staging folder beside f.To and the folder is renamed
// into place; after a failure or a cancel what was restored is still
// moved into f.To.
func restoreFolder(ctx context.Context, run restoreRun, jobID, id string, f restoreplan.Folder, i int, j *stagingJournal) ([]string, error) {
	if err := destinationStillFree(f.To); err != nil {
		return nil, err
	}
	if f.Parent == "" { // the snapshot's root itself (a backup of /)
		return run(ctx, id, f.To, f.Includes)
	}
	src := id
	if f.Parent != "/" {
		src = id + ":" + f.Parent
	}
	// An empty destination that exists makes way for the restored folder.
	// One that cannot go (a mount point, such as a container's /restore)
	// gets the folder's contents: restic's <id>:<folder> form, so the
	// mount point keeps its own metadata.
	if fi, err := os.Lstat(f.To); err == nil && fi.IsDir() {
		if rerr := os.Remove(f.To); rerr != nil {
			w, err := run(ctx, id+":"+f.Tree, f.To, f.SubIncludes)
			if ents, _ := os.ReadDir(f.To); len(ents) == 0 && err == nil {
				err = errors.New("nothing in the snapshot matched what was asked for")
			}
			why := rerr.Error()
			if pe, ok := rerr.(*os.PathError); ok {
				why = pe.Err.Error()
			}
			w = append(w, fmt.Sprintf("%s could not be replaced (%s): its contents were restored into it, but not the folder's own permissions and dates", f.To, why))
			return w, err
		}
	}
	dir := filepath.Dir(f.To)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("destination %s: %w", f.To, err)
	}
	if filepath.Base(f.To) == f.Base {
		w, err := run(ctx, src, dir, f.Includes)
		if _, serr := os.Lstat(f.To); serr != nil && err == nil {
			err = errors.New("nothing in the snapshot matched what was asked for")
		}
		return w, err
	}
	stage := filepath.Join(dir, fmt.Sprintf(".bwf-restore-%s-%d", jobID, i))
	got := filepath.Join(stage, f.Base)
	j.add(stagedFolder{Stage: stage, Got: got, To: f.To})
	defer j.done(stage)
	w, err := run(ctx, src, stage, f.Includes)
	// restic names the staging folder; the person knows the destination.
	for j := range w {
		w[j] = strings.ReplaceAll(w[j], got, f.To)
	}
	if err != nil && strings.Contains(err.Error(), got) {
		err = errors.New(strings.ReplaceAll(err.Error(), got, f.To))
	}
	if fi, serr := os.Lstat(got); serr == nil {
		if rerr := moveRestored(got, f.To, fi); rerr != nil {
			return w, fmt.Errorf("moving the restored folder into %s: %v (it is in %s)", f.To, rerr, got)
		}
	} else if err == nil {
		err = errors.New("nothing in the snapshot matched what was asked for")
	}
	os.Remove(stage) // empty now; left when the move failed
	return w, err
}

// destinationStillFree looks at a restore destination again just before
// restic writes into it. It was new or an empty folder when the restore
// was planned (checkTarget), but the job may have waited since: a local
// restore waits for the set's lock, which a backup can hold for hours, and
// the folders of a plan are restored one after another. restic replaces
// files that exist, so a destination that has gained anything meanwhile is
// not restored into.
func destinationStillFree(to string) error {
	fi, err := os.Stat(to)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("destination %s: %w", to, err)
	case !fi.IsDir():
		return fmt.Errorf("destination %s exists now and is not a folder (it was not there when the restore was planned): nothing was restored there", to)
	}
	ents, err := os.ReadDir(to)
	if err != nil {
		return fmt.Errorf("destination %s: %w", to, err)
	}
	if len(ents) > 0 {
		return fmt.Errorf("destination %s is no longer empty (it was when the restore was planned; it now holds %q): "+
			"nothing was restored into it, so that no file there is replaced. Restore into a new or empty folder", to, ents[0].Name())
	}
	return nil
}

// moveRestored renames a restored folder into place. Moving a directory
// to another parent needs write permission on it (to update its ".."), so
// a folder restored read-only gets the owner's write bit for the move and
// its mode back after it.
func moveRestored(from, to string, fi os.FileInfo) error {
	err := os.Rename(from, to)
	if err == nil || !errors.Is(err, os.ErrPermission) || !fi.IsDir() || fi.Mode().Perm()&0o200 != 0 {
		return err
	}
	if cerr := os.Chmod(from, fi.Mode().Perm()|0o200); cerr != nil {
		return err
	}
	if err := os.Rename(from, to); err != nil {
		os.Chmod(from, fi.Mode().Perm())
		return err
	}
	return os.Chmod(to, fi.Mode().Perm())
}

// restoreTotals adds up the files and bytes restored into each folder.
func restoreTotals(fs []restoreplan.Folder) (files, bytes int64) {
	for _, f := range fs {
		n, b := treeSize(f.To)
		files, bytes = files+n, bytes+b
	}
	return files, bytes
}

// restorePlaces lists a plan's destinations for logs and events.
func restorePlaces(fs []restoreplan.Folder) string {
	s := make([]string, len(fs))
	for i, f := range fs {
		s[i] = f.To
	}
	return strings.Join(s, ", ")
}

// stagedFolder is a restore's staging folder, kept in the data directory
// while it exists, so that a bwfd that was killed during a restore moves
// what it restored into place at its next start.
type stagedFolder struct {
	Stage string `json:"stage"`
	Got   string `json:"got"` // the restored folder inside Stage
	To    string `json:"to"`
}

// stagingJournal is the list of staging folders in use
// (restore-staging.json). A nil journal keeps nothing (tests).
type stagingJournal struct {
	mu   sync.Mutex
	path string
	list []stagedFolder
}

func (j *stagingJournal) add(f stagedFolder) {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.list = append(j.list, f)
	j.save()
}

func (j *stagingJournal) done(stage string) {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.list = slices.DeleteFunc(j.list, func(f stagedFolder) bool { return f.Stage == stage })
	j.save()
}

// save writes the list (j.mu held); an empty list removes the file.
func (j *stagingJournal) save() {
	if len(j.list) == 0 {
		os.Remove(j.path)
		return
	}
	b, _ := json.Marshal(j.list)
	tmp := j.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		os.Rename(tmp, j.path)
	}
}

// recoverStaging is run when bwfd starts: each staging folder an
// interrupted restore left is moved into its destination (as a cancelled
// restore's files are) when the destination is still free, and removed
// when empty. It returns what it did, for the log.
func (j *stagingJournal) recoverStaging() []string {
	b, err := os.ReadFile(j.path)
	if err != nil {
		return nil
	}
	var list []stagedFolder
	if json.Unmarshal(b, &list) != nil {
		os.Remove(j.path)
		return nil
	}
	var out []string
	for _, f := range list {
		fi, err := os.Lstat(f.Got)
		switch {
		case err != nil:
		case pathFree(f.To):
			if err := moveRestored(f.Got, f.To, fi); err != nil {
				out = append(out, fmt.Sprintf("an interrupted restore left its files in %s: %v", f.Got, err))
				continue
			}
			out = append(out, "an interrupted restore's files were moved into "+f.To)
		default:
			out = append(out, fmt.Sprintf("an interrupted restore left its files in %s (%s is taken)", f.Got, f.To))
			continue
		}
		os.Remove(f.Stage)
	}
	os.Remove(j.path)
	return out
}

// pathFree: p does not exist, or is an empty directory (removed here).
func pathFree(p string) bool {
	fi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	return err == nil && fi.IsDir() && os.Remove(p) == nil
}
