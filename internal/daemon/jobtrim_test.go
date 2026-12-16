package daemon

import (
	"fmt"
	"testing"

	"github.com/backupwithfriends/bwf/internal/localapi"
)

// TestTrimFinishedKeepsRunningJobs: the job lists keep the last 20
// finished jobs, and every running one. A running job used to be dropped
// once 20 newer jobs had started: its status and its cancel answered "no
// such job", and a second restore from the same source (or a second merge
// of the same set) could start beside it.
func TestTrimFinishedKeepsRunningJobs(t *testing.T) {
	var rs restoreState
	long := &localapi.RestoreJob{ID: "long", From: "Bob", State: localapi.RestoreRunning}
	rs.jobs = trimFinished(append(rs.jobs, long), maxRestoreJobs, restoreRunning)
	for i := range 3 * maxRestoreJobs {
		j := &localapi.RestoreJob{ID: fmt.Sprintf("short-%02d", i), From: "local", State: localapi.RestoreRunning}
		rs.jobs = trimFinished(append(rs.jobs, j), maxRestoreJobs, restoreRunning)
		j.State = localapi.RestoreDone
	}
	if got := rs.running("Bob"); got != long {
		t.Fatalf("the running restore from Bob is no longer known: %v", got)
	}
	// The bound holds: the running job, and the newest others.
	if len(rs.jobs) != maxRestoreJobs || rs.jobs[0] != long {
		t.Fatalf("%d jobs kept, the first is %q", len(rs.jobs), rs.jobs[0].ID)
	}
	for i, j := range rs.jobs[1:] {
		if want := fmt.Sprintf("short-%02d", 3*maxRestoreJobs-(maxRestoreJobs-1)+i); j.ID != want {
			t.Fatalf("job %d kept is %s, want %s (the newest, oldest first)", i+1, j.ID, want)
		}
	}

	// The same for fetch and merge jobs.
	var fs fetchState
	running := func(j *localapi.FetchJob) bool { return j.State == localapi.FetchRunning }
	merge := &localapi.FetchJob{ID: "merge", SetID: "set", From: "Carol", State: localapi.FetchRunning}
	fs.jobs = trimFinished(append(fs.jobs, merge), maxFetchJobs, running)
	for i := range 2 * maxFetchJobs {
		j := &localapi.FetchJob{ID: fmt.Sprintf("f%02d", i), SetID: "other", From: "Bob", State: localapi.FetchFailed}
		fs.jobs = trimFinished(append(fs.jobs, j), maxFetchJobs, running)
	}
	if got := fs.runningFor("set", "nobody"); got != merge {
		t.Fatalf("the running merge is no longer known: %v", got)
	}
	if len(fs.jobs) != maxFetchJobs {
		t.Fatalf("%d fetch jobs kept, want %d", len(fs.jobs), maxFetchJobs)
	}

	// Nothing but running jobs: none is dropped, whatever the bound.
	var all []*localapi.RestoreJob
	for i := range maxRestoreJobs + 5 {
		all = trimFinished(append(all, &localapi.RestoreJob{ID: fmt.Sprint(i), State: localapi.RestoreRunning}), maxRestoreJobs, restoreRunning)
	}
	if len(all) != maxRestoreJobs+5 {
		t.Fatalf("%d running jobs kept of %d", len(all), maxRestoreJobs+5)
	}
}
