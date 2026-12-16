package localapi

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

// M5b slice 2 (contracts §19.9 to §19.12): the restic runner, the mirror,
// scrub, restore and household recovery.

// Run states of a set (SetRun.State).
const (
	RunIdle        = "idle"        // nothing running; the next run is scheduled
	RunWaiting     = "waiting"     // asked to run, waiting for another backup of the box to end
	RunRunning     = "running"     // restic is running for this set
	RunPaused      = "paused"      // the set is paused: no scheduled runs
	RunUnavailable = "unavailable" // restic is missing or too old (LastError says why)
)

// SetRun is a set's backup state (contracts §19.9), in Set.Run.
type SetRun struct {
	State         string    `json:"state"`
	NextRunAt     time.Time `json:"next_run_at,omitzero"`
	LastRunAt     time.Time `json:"last_run_at,omitzero"`
	LastSuccessAt time.Time `json:"last_success_at,omitzero"`
	// LastError is restic's own message for the last failed run, or why
	// restic cannot run at all; never a password.
	LastError string `json:"last_error,omitempty"`
	// Warning is set after a backup that succeeded but left something
	// out: restic exit code 3 (some source files could not be read) or a
	// source that does not exist (restic skips it and exits 0). Kept
	// until the next successful backup without one.
	Warning   string `json:"warning,omitempty"`
	Snapshots int    `json:"snapshots"`
	SizeBytes uint64 `json:"size_bytes"` // the local repository on disk
	// Operation is what restic does now ("backup", "forget", "check",
	// "restore", ...) while State is running.
	Operation       string    `json:"operation,omitempty"`
	LastPruneAt     time.Time `json:"last_prune_at,omitzero"`
	LastCheckAt     time.Time `json:"last_check_at,omitzero"`
	LastReadCheckAt time.Time `json:"last_read_check_at,omitzero"`
	// LocalCorrupt is how many local files the last mirror round found
	// damaged (not sent to friends; run restic check).
	LocalCorrupt int `json:"local_corrupt,omitempty"`
	// CheckError and ReadCheckError are restic's message from the last
	// failed restic check and check --read-data-subset; cleared by the
	// next clean run of the same check.
	CheckError     string `json:"check_error,omitempty"`
	ReadCheckError string `json:"read_check_error,omitempty"`
	// PrunePostponedAt is when the retention was first postponed because
	// a copy to a friend held the set (zero once it ran).
	PrunePostponedAt time.Time `json:"prune_postponed_at,omitzero"`
	// Progress is a backup's progress while it runs and restic has
	// reported (contracts §28.5); forget, prune, check and restore report
	// none.
	Progress *RunProgress `json:"progress,omitempty"`
}

// Mirror states of one destination (MirrorState.State).
const (
	MirrorIdle        = "idle"        // nothing to do now; LastCompleteAt says when the copy was last complete
	MirrorCopying     = "copying"     // a round is running
	MirrorWaiting     = "waiting"     // the friend is not connected, or this box has not backed the set up yet
	MirrorError       = "error"       // the last round failed; it is retried with back-off
	MirrorQuotaFull   = "quota_full"  // the friend's box is full (507)
	MirrorSetLimit    = "set_limit"   // the friend refuses more sets from this box (403)
	MirrorUnsupported = "unsupported" // the friend's bwf cannot store backup sets
	// MirrorDamaged: the round ended, but the friend holds files of this
	// set that are damaged (another size than here, or content that does
	// not match the name when spot-checked); they cannot be replaced until
	// deletion is supported.
	MirrorDamaged = "damaged"
)

// MirrorState is a set's copy on one friend (contracts §19.10), in
// SetDestination.Mirror.
type MirrorState struct {
	State          string    `json:"state"`
	LastRoundAt    time.Time `json:"last_round_at,omitzero"`
	LastCompleteAt time.Time `json:"last_complete_at,omitzero"`
	// NewestSnapshotMirroredAt is the local time of the newest snapshot
	// the friend holds, and NewestSnapshotMirrored its id.
	NewestSnapshotMirroredAt time.Time `json:"newest_snapshot_mirrored_at,omitzero"`
	NewestSnapshotMirrored   string    `json:"newest_snapshot_mirrored,omitempty"`
	// FilesBehind and BytesBehind are the local objects not yet on the
	// friend (as of the last or the running round).
	FilesBehind int   `json:"files_behind"`
	BytesBehind int64 `json:"bytes_behind"`
	// RepairedFiles counts files the friend had lost and a round sent
	// again, since bwfd started.
	RepairedFiles int `json:"repaired_files"`
	// RemoteDamaged counts files of the set the friend holds damaged, as
	// the last round found (state "damaged").
	RemoteDamaged int `json:"remote_damaged,omitempty"`
	// RemoteUsedBytes is what the copy uses on the friend's box, from its
	// last status report (0 before one).
	RemoteUsedBytes uint64    `json:"remote_used_bytes"`
	LastError       string    `json:"last_error,omitempty"`
	NextRoundAt     time.Time `json:"next_round_at,omitzero"`
	// Delete propagation (contracts §21.8.3): objects deleted there by the
	// last round, objects there that are not local, why the last round
	// sent no delete, and when a round last finished every delete.
	DeletedFiles     int       `json:"deleted_files"`
	ExtraRemote      int       `json:"extra_remote"`
	DeleteSkipped    string    `json:"delete_skipped,omitempty"`
	LastPropagatedAt time.Time `json:"last_propagated_at,omitzero"`
	// UnknownRemote counts the objects of ExtraRemote that this server's
	// retention did not remove (contracts §21.8.5): lost here, or never
	// here. They are never deleted there; the copy is merged first.
	UnknownRemote int `json:"unknown_remote,omitempty"`
}

// Warning codes of slice 2. Set and box warnings use Side "".
const (
	// WarnResticUnavailable: restic is missing or too old; box-run sets
	// cannot run (box warning and on every set).
	WarnResticUnavailable = "restic_unavailable"
	// WarnBackupOld: the set's last successful backup is older than the
	// snapshot_max_age_s threshold.
	WarnBackupOld = "backup_old"
	// Devices (contracts §24.15): on a device, on a device set.
	WarnDeviceNeverConnected = "device_never_connected"
	WarnDeviceStoreFull      = "device_store_full"
	WarnDeviceBackupOld      = "device_backup_old"
	WarnDeviceSnapshotTime   = "device_snapshot_time"
	WarnDeviceRevoked        = "device_revoked"
	// WarnLocalCorrupt: a mirror round found damaged files in the set's
	// local repository.
	WarnLocalCorrupt = "local_corrupt"
	// WarnMirrorsGrow (informational): deletions are not sent to friends
	// whose bwf cannot delete yet (no delete hold), so those copies only
	// grow (contracts §21.7).
	WarnMirrorsGrow = "mirrors_grow"
	// WarnSetLimitReached: a friend refuses a set because it already
	// stores the most sets it allows for this box (my_data side).
	WarnSetLimitReached = "set_limit_reached"
	// WarnScrubCorrupt: scrub found damaged files in a repository (my_data:
	// the friend reports it; their_data: this box found it).
	WarnScrubCorrupt = "scrub_corrupt"
	// WarnBackupPartial: the last successful backup left source files
	// out (restic could not read them).
	WarnBackupPartial = "backup_partial"
	// WarnSourceMissing: a source of the set did not exist at the last
	// backup; restic skipped it.
	WarnSourceMissing = "source_missing"
	// WarnCheckFailed: the last restic check (or read check) of the
	// set's local repository found a problem.
	WarnCheckFailed = "check_failed"
	// WarnRetentionPostponed: the retention has been postponed for more
	// than a day because copies to friends held the set.
	WarnRetentionPostponed = "retention_postponed"
	// WarnMirrorDamaged: a friend holds damaged files of the set's copy.
	WarnMirrorDamaged = "mirror_damaged"
)

// ResticStatus says whether this box can run restic (Status.Restic).
type ResticStatus struct {
	Available bool   `json:"available"`
	Path      string `json:"path,omitempty"`
	Version   string `json:"version,omitempty"`
	Source    string `json:"source,omitempty"` // "flag", "env", "bundled" or "path"
	Error     string `json:"error,omitempty"`  // why it is not available
}

// ScrubStatus is the last scrub pass over one repository (contracts
// §19.11), as the storing box reports it.
type ScrubStatus struct {
	LastPassAt   time.Time `json:"last_pass_at"`
	CheckedFiles int       `json:"checked_files"`
	CorruptFiles int       `json:"corrupt_files"`
}

// SnapshotList is the answer to GET /v1/sets/{ref}/snapshots.
type SnapshotList struct {
	From      string         `json:"from"` // "local" or the partner's name
	Snapshots []SnapshotInfo `json:"snapshots"`
	// Warnings: snapshot files restic could not load and left out, and,
	// for a friend's copy, the newest snapshot this box sent there when
	// it is missing from the list. Never null.
	Warnings []string `json:"warnings"`
}

// SnapshotInfo is one snapshot of a set (from restic snapshots --json).
type SnapshotInfo struct {
	ID    string    `json:"id"`
	Time  time.Time `json:"time"`
	Paths []string  `json:"paths"`
	// TagsLabel is the set's label as the snapshot's bwf-label tag holds
	// it (the label when the snapshot was made).
	TagsLabel string `json:"tags_label,omitempty"`
	// A device set's snapshots on the box (contracts §24.11.2): when the
	// snapshot reached the box, and whether its own time fits (§24.10).
	ArrivedAt  time.Time `json:"arrived_at,omitzero"`
	Consistent *bool     `json:"consistent,omitempty"`
}

// RestoreRequest is the body of POST /v1/sets/{ref}/restore.
type RestoreRequest struct {
	From     string   `json:"from,omitempty"`     // "local" (default) or a partner reference
	Snapshot string   `json:"snapshot,omitempty"` // "latest" (default) or a snapshot id
	Target   string   `json:"target"`             // an absolute directory that does not exist or is empty
	Include  []string `json:"include,omitempty"`  // restore only these paths
	// Force accepts a target inside a container that is not on a mounted
	// folder (the files vanish when the container is recreated).
	Force bool `json:"force,omitempty"`
	// Destinations give a backed-up folder (as the snapshot lists it) a
	// destination of its own instead of Target\<name>; "" leaves the
	// folder out (contracts §19.12.1).
	Destinations map[string]string `json:"destinations,omitempty"`
	// Plan only lays the restore out and checks it: the answer is a job in
	// state "planned" with its Folders, and nothing is restored.
	Plan bool `json:"plan,omitempty"`
}

// RestoreFolder is one backed-up folder of a restore and where it goes.
type RestoreFolder struct {
	From string `json:"from"` // as the snapshot lists it
	// To is where it goes; in a plan, "" for a folder left out.
	To string `json:"to"`
	// Default is where it goes without a destination of its own
	// (target/<its name>); "" without a target.
	Default string `json:"default,omitempty"`
}

// Restore job states.
const (
	RestoreRunning = "running"
	RestoreDone    = "done"
	RestoreFailed  = "failed"
	// RestorePlanned is the answer to a request with Plan: nothing ran.
	RestorePlanned = "planned"
)

// RestoreJob is a restore in progress or finished (POST /v1/sets/{ref}/restore,
// GET /v1/restores/{id}). Jobs live in memory only.
type RestoreJob struct {
	ID       string `json:"id"`
	SetID    string `json:"set_id"`
	From     string `json:"from"`
	Snapshot string `json:"snapshot"`
	Target   string `json:"target"`
	// Folders are the backed-up folders restored, each into its own
	// destination, in the snapshot's order.
	Folders   []RestoreFolder `json:"folders,omitempty"`
	State     string          `json:"state"`
	StartedAt time.Time       `json:"started_at"`
	EndedAt   time.Time       `json:"ended_at,omitzero"`
	Error     string          `json:"error,omitempty"`
	Files     int64           `json:"files"`
	Bytes     int64           `json:"bytes"`
	// Warnings of a restore that succeeded: what restic left out or could
	// not write, and, from a friend, a newest snapshot there that is older
	// than the one this box sent.
	Warnings []string `json:"warnings,omitempty"`
}

// RestoreList is the answer to GET /v1/restores: the restore jobs bwfd
// keeps in memory, newest first (never null).
type RestoreList struct {
	Restores []RestoreJob `json:"restores"`
}

// RecoveryImportRequest is the body of POST /v1/recovery/import.
type RecoveryImportRequest struct {
	Words []string `json:"words"` // the 42 words of the sheet, in order
}

// RemoteSets is the answer to GET /v1/recovery/remote-sets.
type RemoteSets struct {
	Partners []RemotePartnerSets `json:"partners"`
}

// RemotePartnerSets are the sets a partner stores for this box that this
// box has no definition for.
type RemotePartnerSets struct {
	PartnerID string      `json:"partner_id"`
	Partner   string      `json:"partner"`
	Error     string      `json:"error,omitempty"` // the partner could not be asked
	Sets      []RemoteSet `json:"sets"`
}

// RemoteSet is one set found on a partner's box.
type RemoteSet struct {
	ID string `json:"id"`
	// Label and NewestSnapshotAt come from the newest snapshot's
	// bwf-label tag, read with the password derived from this box's
	// household key.
	Label            string    `json:"label,omitempty"`
	NewestSnapshotAt time.Time `json:"newest_snapshot_at,omitzero"`
	Snapshots        int       `json:"snapshots"`
	Error            string    `json:"error,omitempty"` // e.g. "cannot be opened with this household key"
	// Source is "device" when the newest snapshot carries the tag
	// bwf-device (a laptop's set, contracts §24.8.6), else "box".
	Source string `json:"source,omitempty"`
}

// AdoptRequest is the body of POST /v1/recovery/adopt.
type AdoptRequest struct {
	Partner string `json:"partner"` // partner reference
	SetID   string `json:"set_id"`
	// Partners (M7, optional) are the friends the adopted set goes to;
	// default: every active friend whose last report lists the set
	// (contracts §22.5.6).
	Partners []string `json:"partners,omitempty"`
}

// RunSet starts a backup of the set now (POST /v1/sets/{ref}/run).
func (c *Client) RunSet(ctx context.Context, ref string) (Set, error) {
	var out Set
	err := c.do(ctx, http.MethodPost, "/v1/sets/"+url.PathEscape(ref)+"/run", struct{}{}, &out)
	return out, err
}

// RetryCopy asks for a round of the set's copy to each friend now (POST
// /v1/sets/{ref}/copy/retry, contracts §28.12). It starts no backup.
func (c *Client) RetryCopy(ctx context.Context, ref string) (Set, error) {
	var out Set
	err := c.do(ctx, http.MethodPost, "/v1/sets/"+url.PathEscape(ref)+"/copy/retry", struct{}{}, &out)
	return out, err
}

// Snapshots lists a set's snapshots; from is "local" or a partner ref.
func (c *Client) Snapshots(ctx context.Context, ref, from string) (SnapshotList, error) {
	var out SnapshotList
	p := "/v1/sets/" + url.PathEscape(ref) + "/snapshots"
	if from != "" {
		p += "?from=" + url.QueryEscape(from)
	}
	err := c.do(ctx, http.MethodGet, p, nil, &out)
	return out, err
}

// Restore starts a restore job.
func (c *Client) Restore(ctx context.Context, ref string, req RestoreRequest) (RestoreJob, error) {
	var out RestoreJob
	err := c.do(ctx, http.MethodPost, "/v1/sets/"+url.PathEscape(ref)+"/restore", req, &out)
	return out, err
}

// RestoreStatus returns a restore job.
func (c *Client) RestoreStatus(ctx context.Context, id string) (RestoreJob, error) {
	var out RestoreJob
	err := c.do(ctx, http.MethodGet, "/v1/restores/"+url.PathEscape(id), nil, &out)
	return out, err
}

// Restores lists the restore jobs bwfd remembers, newest first (GET
// /v1/restores).
func (c *Client) Restores(ctx context.Context) (RestoreList, error) {
	var out RestoreList
	err := c.do(ctx, http.MethodGet, "/v1/restores", nil, &out)
	return out, err
}

// CancelRestore stops a running restore job (POST
// /v1/restores/{id}/cancel); the files restored so far stay in the target.
func (c *Client) CancelRestore(ctx context.Context, id string) (RestoreJob, error) {
	var out RestoreJob
	err := c.do(ctx, http.MethodPost, "/v1/restores/"+url.PathEscape(id)+"/cancel", struct{}{}, &out)
	return out, err
}

// RecoveryImport imports the household key from the sheet's 42 words.
func (c *Client) RecoveryImport(ctx context.Context, words []string) (RecoveryStatus, error) {
	var out RecoveryStatus
	err := c.do(ctx, http.MethodPost, "/v1/recovery/import", RecoveryImportRequest{Words: words}, &out)
	return out, err
}

// RecoveryRemoteSets lists the sets partners store for this box that it
// has no definition for.
func (c *Client) RecoveryRemoteSets(ctx context.Context) (RemoteSets, error) {
	var out RemoteSets
	err := c.do(ctx, http.MethodGet, "/v1/recovery/remote-sets", nil, &out)
	return out, err
}

// RecoveryAdopt brings back a set's definition from a partner's copy.
func (c *Client) RecoveryAdopt(ctx context.Context, partner, setID string) (Set, error) {
	var out Set
	err := c.do(ctx, http.MethodPost, "/v1/recovery/adopt", AdoptRequest{Partner: partner, SetID: setID}, &out)
	return out, err
}

// RecoveryAdoptWith is RecoveryAdopt with every field of the request (M7:
// the friends the set goes to).
func (c *Client) RecoveryAdoptWith(ctx context.Context, req AdoptRequest) (Set, error) {
	var out Set
	err := c.do(ctx, http.MethodPost, "/v1/recovery/adopt", req, &out)
	return out, err
}
