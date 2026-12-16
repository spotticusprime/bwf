// Package mirror copies a restic repository from a local directory to a
// friend's box over the restic REST protocol (contracts §19.10). It is
// how a box-run backup set reaches its friends: the local repository
// <data>/sets/<set_id>/repo is copied, file for file, to
// /sets/<set_id>/ on the friend's storage service.
//
// No password is involved: restic's files are encrypted, and a copy
// needs only their names (the SHA-256 of their content) and bytes. The
// friend never learns more than the set id, object names and ciphertext.
//
// A round:
//
//  1. lists the local repository in the order snapshots/, index/, data/,
//     keys/, config. restic writes packs, then indexes, then the
//     snapshot, so everything a listed snapshot needs is on disk when the
//     later listings run, even while a backup adds files. Only restic
//     object names count (64 lowercase hex characters, and "config");
//     restic's own in-progress files ("<64 hex>-tmp-<n>") and anything
//     else are ignored without being read;
//  2. reads the friend's config: it must be byte-identical to the local
//     one (it is never overwritten). A friend without the set gets
//     POST /?create=true and the config;
//  3. lists the friend's keys/, data/, index/ and snapshots/ (names and
//     sizes, filtered as above);
//  4. copies what the friend lacks in the order keys/, data/, index/,
//     snapshots/, at most Uploads at a time. Each file is hashed before
//     it is sent: a file whose SHA-256 does not match its name is local
//     corruption and is skipped (reported, never sent); a file that has
//     vanished since the listing is skipped silently;
//  5. spot-checks the friend's copy: it downloads the newest snapshot
//     there and a few other small objects (and, when asked, one data
//     pack) chosen at random among those the friend claims to hold, and
//     checks each one's SHA-256 against its name. The listing is the
//     friend's word; this is how the owner notices a friend that lists
//     files it does not hold, or holds damaged. Objects found damaged by
//     an earlier round (Config.KnownDamaged) are checked again every
//     round, so damage found once by a random pick stays reported.
//
// A friend whose copy holds a file with another size than here, or one
// that fails the spot-check, is reported in Result.RemoteDamaged; such a
// round is not complete. With Config.AllowRepair such a file is repaired
// inside the copy stage of its type: deleted on the friend (where it goes
// into the hold) and uploaded again from the local copy, once that copy
// hashes to its name (contracts §21.8.4).
//
// Every request has a deadline (Config.Timeouts): a friend that stops
// answering, or answers a byte at a time, ends the round with an error
// instead of holding it (and the set's shared lock) for ever.
//
// Stage barrier: a stage starts only when every file of the earlier
// stages is on the friend, or was skipped as local damage or as vanished.
// Any failed upload ends the round before the next stage. So the copy is
// a valid restic repository at every moment once its config and a key are
// there: an index is sent only after the packs it names, a snapshot only
// after the indexes of its trees. Extra packs that no index names yet
// (a round stopped in data/) are harmless to restic ("additional files",
// not an error). A pack skipped as locally damaged leaves the copy as
// damaged as the local repository, which restic check reports on both.
//
// Deletes (contracts §21.8). With Config.Delete (the daemon checked that
// the friend holds deletes, that nothing is frozen and that a local prune
// ran since the last propagation) and a complete copy stage (nothing
// behind, nothing corrupt or vanished here, at least one local snapshot),
// the round then deletes on the friend what it holds and the local
// retention removed (Config.Pruned): snapshots/, then index/, then data/,
// then keys/. An object the friend holds that is neither local nor pruned
// is never deleted: the local repository lost it, or never had it, and
// the friend's copy may be the only one. While the friend holds any such
// object the round deletes nothing at all (P8), because a pack the local
// prune removed may still be needed by a snapshot only the friend has. A
// stage starts only when every delete of the earlier one answered 200 and
// that type has nothing left, so the friend's copy is a valid restic
// repository after every single delete. config and locks/ are never
// deleted. The friend moves every deleted object into its holding area,
// where it stays for the agreed hold. PurgeRound deletes a whole set the
// same way (§21.6.2).
package mirror

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Object types, in the local listing order and in the copy order.
var (
	listOrder = []string{"snapshots", "index", "data", "keys"}
	copyOrder = []string{"keys", "data", "index", "snapshots"}
)

// MaxDeletesPerRound bounds the deletes of one round, and the names of
// one type a remote listing keeps beyond the local ones (contracts
// §21.8.2).
const MaxDeletesPerRound = 50000

// MaxRepairsPerRound bounds the repairs of one round (§21.8.4).
const MaxRepairsPerRound = 64

// deleteOrder is the order of the delete stages: what refers to other
// objects goes first.
var deleteOrder = []string{"snapshots", "index", "data", "keys"}

// DefaultUploads is how many uploads run at once per destination. The
// friend allows 32 connections per partner, shared with bring-your-own
// restic (contracts §19.10).
const DefaultUploads = 2

// maxConfigSize matches the storing box's limit (storage.MaxConfigSize).
const maxConfigSize = 64 << 10

// maxListing bounds one remote listing's body: about 100 bytes per
// object, so this allows millions of objects. The listing is read as a
// stream and only names that exist locally are kept, so memory does not
// grow with it; Timeouts.List bounds the time.
const maxListing = 512 << 20

// maxListingEntry bounds one entry of a listing ({"name":..., "size":...}
// is about 100 bytes): a longer one ends the listing with an error, so a
// friend cannot make the JSON decoder buffer one huge value.
const maxListingEntry = 4 << 10

// Timeouts bound each request of a round (contracts §19.10.1).
type Timeouts struct {
	// Request bounds a small request: the config, creating the set, HEAD,
	// and the answer to an upload. Default 2 minutes.
	Request time.Duration
	// List bounds one listing, body included. Default 15 minutes.
	List time.Duration
	// MinRate is the slowest transfer accepted for an upload or a
	// spot-check download, in bytes per second: such a request may take
	// Request plus size/MinRate. Default 16 KiB/s.
	MinRate int64
}

// Default timeouts.
const (
	DefaultRequestTimeout = 2 * time.Minute
	DefaultListTimeout    = 15 * time.Minute
	DefaultMinRate        = 16 << 10
)

func (t Timeouts) withDefaults() Timeouts {
	if t.Request <= 0 {
		t.Request = DefaultRequestTimeout
	}
	if t.List <= 0 {
		t.List = DefaultListTimeout
	}
	if t.MinRate <= 0 {
		t.MinRate = DefaultMinRate
	}
	return t
}

// transfer is the deadline of a request that moves size bytes.
func (t Timeouts) transfer(size int64) time.Duration {
	return t.Request + time.Duration(float64(size)/float64(t.MinRate)*float64(time.Second))
}

// DefaultSpotChecks is how many small objects (index, keys, snapshots)
// besides the newest snapshot a round downloads and checks.
const DefaultSpotChecks = 2

// mimeV2 is the REST protocol's version 2 listing (names and sizes).
const mimeV2 = "application/vnd.x.restic.rest.v2"

// ValidObjectName reports whether name is a restic object name: exactly
// 64 lowercase hex characters.
func ValidObjectName(name string) bool {
	if len(name) != 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

// Errors that end a round with a state the caller shows on the
// destination.
var (
	// ErrQuotaFull: the friend answered 507 (its quota for this box, or its
	// disk, is full).
	ErrQuotaFull = errors.New("the friend's server is full (507)")
	// ErrSetLimit: the friend refused to create the set (403): it already
	// stores the most sets it allows for this box.
	ErrSetLimit = errors.New("the friend's server refused a new backup set (403): it already holds the most sets it stores for this server")
	// ErrConfigMismatch: the friend holds a different config for this set
	// id; it is never overwritten.
	ErrConfigMismatch = errors.New("the friend holds a different repository config for this set")
	// ErrNoLocalRepo: the local repository has no config yet.
	ErrNoLocalRepo = errors.New("the local repository is not initialised yet")
)

// HTTPError is an unexpected answer from the friend.
type HTTPError struct {
	Op     string // "list data", "upload data/ab12...", ...
	Status int
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("%s: HTTP %d %s", e.Op, e.Status, http.StatusText(e.Status))
}

// Config is one round's setup.
type Config struct {
	// LocalDir is the local repository directory.
	LocalDir string
	// RemoteURL is the set's URL on the friend's storage service, without
	// a trailing slash: "http://[fd..]:8000/sets/<set_id>".
	RemoteURL string
	// Client makes the requests (dialled through the tunnel).
	Client *http.Client
	// Uploads is how many uploads run at once; 0 means DefaultUploads.
	Uploads int
	// Known are the object names confirmed on the friend by earlier rounds
	// (Result.Present). One of them that is missing now and gets uploaded
	// again counts as repaired (the friend had lost it).
	Known map[string]bool
	// Progress, if set, is called with the objects still to upload after
	// the listings and after each upload.
	Progress func(filesBehind int, bytesBehind int64)
	// Timeouts bound each request; zero fields take the defaults.
	Timeouts Timeouts
	// KnownDamaged are objects ("index/ab12...") that earlier rounds
	// found damaged on the friend (Result.RemoteDamaged). Each is checked
	// again in this round, besides the random picks, so damage found once
	// stays reported until the friend serves the object intact (or it is
	// uploaded again because the friend no longer lists it).
	KnownDamaged []string
	// SpotChecks is how many small objects the friend claims to hold are
	// downloaded and checked besides the newest snapshot; 0 means
	// DefaultSpotChecks, a negative number none (the newest snapshot is
	// always checked).
	SpotChecks int
	// SpotCheckData adds one data pack, chosen at random, to the
	// spot-check (packs are large: the caller asks for it now and then).
	SpotCheckData bool
	// Delete: propagate local deletes to the friend after the copy stages
	// (contracts §21.8). The caller checked P1, P2, P5 and P6; the round
	// checks P3, P4 and P8 itself.
	Delete bool
	// Pruned reports whether the local repository's own retention removed
	// an object (the daemon's prune log, §21.8.5). Only such objects are
	// ever deleted on the friend: one the friend holds that is neither
	// local nor pruned is unknown (Result.UnknownRemote) and stops the
	// round's deletes (P8). nil: nothing was pruned, so nothing is deleted.
	Pruned func(typ, name string) bool
	// AllowRepair: objects the friend holds damaged are deleted there and
	// uploaded again (§21.8.4); the caller checked P1 and P2. Without it
	// they are only reported.
	AllowRepair bool
	// Repair names objects ("data/<64 hex>") the friend's scrub reported
	// corrupt. Each is read back from the friend first and repaired only
	// if it is damaged there (and AllowRepair is set).
	Repair []string
	// MaxDeletes bounds the deletes of this round; 0 means
	// MaxDeletesPerRound.
	MaxDeletes int
	// afterDelete, if set (tests), is called after each successful delete.
	afterDelete func(rel string)
	// afterList, if set (tests), is called after each local directory
	// type is listed, with its name.
	afterList func(typ string)
	// beforeRead, if set (tests), is called before a listed file is read.
	beforeRead func(rel string)
	// afterUpload, if set (tests), is called after each successful upload.
	afterUpload func(rel string)
}

// Result is what a round found and did.
type Result struct {
	// Listed and ListedBytes are the local objects (config included).
	Listed      int
	ListedBytes int64
	// Uploaded objects (and bytes); AlreadyThere counts uploads answered
	// 403 whose object the friend turned out to hold already.
	Uploaded      int
	UploadedBytes int64
	AlreadyThere  int
	// Repaired counts uploads of objects in Config.Known (the friend had
	// lost them) and the repairs of objects it held damaged (§21.8.4).
	Repaired int
	// Corrupt lists local files (relative paths) whose content does not
	// match their name, or that could not be read: not sent.
	Corrupt []string
	// Vanished counts listed files gone when they were read.
	Vanished int
	// RemoteDamaged lists objects the friend holds damaged: with a size
	// other than the local one, or (spot-check) with content that does
	// not match the name, or not at all although it lists them. Its copy
	// cannot be replaced (an upload over an existing object is refused)
	// until deletion exists.
	RemoteDamaged []string
	// SpotChecked lists the objects the spot-check downloaded and found
	// intact.
	SpotChecked []string
	// FilesBehind and BytesBehind are the local objects still not on the
	// friend at the end (corrupt ones excluded: they are never sent).
	FilesBehind int
	BytesBehind int64
	// NewestSnapshot is the newest local snapshot (by file time) on the
	// friend, and NewestSnapshotAt its local file time; "" and zero if
	// none.
	NewestSnapshot   string
	NewestSnapshotAt time.Time
	// Complete: the round ended without an error and the friend holds
	// every local object intact (nothing behind, nothing corrupt here,
	// nothing damaged there).
	Complete bool
	// Present are the object names confirmed on the friend: pass them as
	// Config.Known to the next round.
	Present map[string]bool
	// Deleted and DeletedBytes: the deletes the friend answered 200.
	Deleted      int
	DeletedBytes int64
	// ExtraRemote counts the objects the friend holds and the local
	// repository does not (counted in every round, deletes or not).
	ExtraRemote int
	// UnknownRemote counts those of them that the local retention did
	// not remove (Config.Pruned), and UnknownSnapshots the snapshots
	// among them: lost here, or never here. They are never deleted
	// (§21.8.1 P8); the daemon merges them into the local repository.
	UnknownRemote    int
	UnknownSnapshots int
	// DeleteSkipped says why no delete was sent although Config.Delete
	// was set ("not complete", "no local snapshot", SkipUnknown); ""
	// otherwise.
	DeleteSkipped string
	// Propagated: the four delete stages finished with nothing left.
	Propagated bool
}

// object is one listed local file.
type object struct {
	typ    string // "data", "index", ...; "" for config
	name   string
	rel    string // path relative to the repository
	size   int64
	mtime  time.Time
	repair bool // held damaged by the friend: delete there, then upload
}

// Round runs one mirror round (see the package comment). The caller holds
// the set's shared lock, so that no local prune deletes a listed file.
// It returns the result so far together with any error.
func Round(ctx context.Context, cfg Config) (Result, error) {
	m := &round{cfg: cfg, res: Result{Present: map[string]bool{}}}
	if m.cfg.Uploads <= 0 {
		m.cfg.Uploads = DefaultUploads
	}
	m.cfg.Timeouts = m.cfg.Timeouts.withDefaults()
	if m.cfg.SpotChecks == 0 {
		m.cfg.SpotChecks = DefaultSpotChecks
	}
	if m.cfg.MaxDeletes <= 0 {
		m.cfg.MaxDeletes = MaxDeletesPerRound
	}
	err := m.run(ctx)
	m.finish(err)
	return m.res, err
}

type round struct {
	cfg    Config
	res    Result
	local  map[string][]object // by type
	config []byte
	remote map[string]map[string]int64 // type -> name -> size (local names only)
	// extra are the friend's objects that are not local and that the
	// local retention removed (Config.Pruned), by type (at most MaxDeletes
	// per type); extraMore marks a type that had more.
	extra     map[string]map[string]int64
	extraMore map[string]bool
	repairs   int // repairs started in this round
	// unrepaired: an object found or suspected damaged on the friend was
	// left as it is (the repair budget was spent, or repair is off), even
	// one of the right size, which Result.RemoteDamaged does not list.
	// Deletes then wait (§21.8.2 P3).
	unrepaired bool

	mu       sync.Mutex
	pending  map[string]object // still to upload, by name
	uploaded map[string]bool   // uploaded in this round
}

func (m *round) run(ctx context.Context) error {
	if err := m.listLocal(); err != nil {
		return err
	}
	if err := m.ensureRemote(ctx); err != nil {
		return err
	}
	m.remote = map[string]map[string]int64{}
	m.extra, m.extraMore = map[string]map[string]int64{}, map[string]bool{}
	for _, typ := range copyOrder {
		local := make(map[string]bool, len(m.local[typ]))
		for _, o := range m.local[typ] {
			local[o.name] = true
		}
		pruned := func(name string) bool { return m.cfg.Pruned != nil && m.cfg.Pruned(typ, name) }
		l, err := listRemote(ctx, m.cfg.Client, m.cfg.RemoteURL, m.cfg.Timeouts.List, typ, local, pruned, m.cfg.MaxDeletes)
		if err != nil {
			return err
		}
		m.remote[typ], m.extra[typ], m.extraMore[typ] = l.kept, l.extra, l.wantedTotal > len(l.extra)
		m.res.ExtraRemote += l.extraTotal
		m.res.UnknownRemote += l.extraTotal - l.wantedTotal
		if typ == "snapshots" {
			m.res.UnknownSnapshots += l.extraTotal - l.wantedTotal
		}
	}
	// Objects the friend's scrub reported corrupt: read back first.
	reported, err := m.checkReported(ctx)
	if err != nil {
		return err
	}
	// What the friend lacks, and what it holds with the wrong size or
	// damaged.
	m.pending, m.uploaded = map[string]object{}, map[string]bool{}
	for _, typ := range copyOrder {
		for _, o := range m.local[typ] {
			size, ok := m.remote[typ][o.name]
			damaged := ok && (size != o.size || reported[o.rel] || slices.Contains(m.cfg.KnownDamaged, o.rel))
			switch {
			case !ok:
				m.pending[o.name] = o
			case damaged && m.cfg.AllowRepair && m.repairs < MaxRepairsPerRound:
				m.repairs++
				o.repair = true
				m.pending[o.name] = o
			case size != o.size:
				m.unrepaired = true
				m.res.RemoteDamaged = append(m.res.RemoteDamaged, o.rel)
				m.res.Present[o.name] = true
			default:
				m.unrepaired = m.unrepaired || damaged
				m.res.Present[o.name] = true
			}
		}
	}
	m.progress()
	for _, typ := range copyOrder {
		if err := m.copyStage(ctx, typ); err != nil {
			return err
		}
	}
	if m.cfg.Delete {
		if err := m.deleteStages(ctx); err != nil {
			return err
		}
	}
	return m.spotCheck(ctx)
}

// checkReported reads back the objects of Config.Repair that are local
// and listed by the friend with the local size, and returns those whose
// content there does not match their name (by local relative path). An
// intact one is not repaired; one that is not local is left to the
// propagation.
func (m *round) checkReported(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	if !m.cfg.AllowRepair {
		return out, nil
	}
	for _, name := range m.cfg.Repair {
		typ, id, ok := strings.Cut(name, "/")
		if !ok || !ValidObjectName(id) {
			continue
		}
		for _, o := range m.local[typ] {
			if o.name != id {
				continue
			}
			if size, ok := m.remote[typ][id]; !ok || size != o.size {
				break // missing: uploaded anyway; other size: repaired anyway
			}
			intact, err := m.fetchMatches(ctx, o)
			if err != nil {
				return nil, err
			}
			if !intact {
				out[o.rel] = true
			}
			break
		}
	}
	return out, nil
}

// listLocal lists the local repository in the contract's order.
func (m *round) listLocal() error {
	m.local = map[string][]object{}
	for _, typ := range listOrder {
		dir := filepath.Join(m.cfg.LocalDir, typ)
		var objs []object
		if typ == "data" {
			subs, err := os.ReadDir(dir)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("list the local %s/: %w", typ, err)
			}
			for _, sub := range subs {
				if !sub.IsDir() || len(sub.Name()) != 2 {
					continue
				}
				l, err := listDir(filepath.Join(dir, sub.Name()), typ, "data/"+sub.Name()+"/")
				if err != nil {
					return err
				}
				// A pack lives in the directory of its first two hex
				// digits; one elsewhere is not restic's.
				for _, o := range l {
					if strings.HasPrefix(o.name, sub.Name()) {
						objs = append(objs, o)
					}
				}
			}
		} else {
			l, err := listDir(dir, typ, typ+"/")
			if err != nil {
				return err
			}
			objs = l
		}
		m.local[typ] = objs
		for _, o := range objs {
			m.res.Listed++
			m.res.ListedBytes += o.size
		}
		if m.cfg.afterList != nil {
			m.cfg.afterList(typ)
		}
	}
	cfg, err := os.ReadFile(filepath.Join(m.cfg.LocalDir, "config"))
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNoLocalRepo
	}
	if err != nil {
		return fmt.Errorf("read the local config: %w", err)
	}
	if len(cfg) == 0 || len(cfg) > maxConfigSize {
		return fmt.Errorf("the local config has an unexpected size (%d bytes)", len(cfg))
	}
	m.config = cfg
	m.res.Listed++
	m.res.ListedBytes += int64(len(cfg))
	return nil
}

// LocalObjects lists the objects of the local repository dir as a round
// lists them (snapshots, index, data and keys; never config or locks):
// "<type>/<64 hex>" for each. The daemon compares two such listings, one
// before and one after a retention, to record what the retention removed
// (contracts §21.8.5).
func LocalObjects(dir string) (map[string]struct{}, error) {
	m := &round{cfg: Config{LocalDir: dir}}
	if err := m.listLocal(); err != nil {
		return nil, err
	}
	out := map[string]struct{}{}
	for typ, objs := range m.local {
		for _, o := range objs {
			out[typ+"/"+o.name] = struct{}{}
		}
	}
	return out, nil
}

// listDir lists the restic objects in one directory (not recursively).
// A missing directory is empty; entries that vanish meanwhile are
// skipped.
func listDir(dir, typ, prefix string) ([]object, error) {
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the local %s: %w", strings.TrimSuffix(prefix, "/"), err)
	}
	var out []object
	for _, e := range ents {
		if !e.Type().IsRegular() || !ValidObjectName(e.Name()) {
			continue // restic's in-progress files and anything else
		}
		fi, err := e.Info()
		if err != nil {
			continue // vanished
		}
		out = append(out, object{typ: typ, name: e.Name(), rel: prefix + e.Name(), size: fi.Size(), mtime: fi.ModTime()})
	}
	return out, nil
}

// ensureRemote makes sure the friend holds the set with the local config.
func (m *round) ensureRemote(ctx context.Context) error {
	remote, status, err := m.getConfig(ctx)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK:
		if string(remote) != string(m.config) {
			return ErrConfigMismatch
		}
		m.res.Present["config"] = true
		return nil
	case http.StatusNotFound:
	default:
		return &HTTPError{Op: "read the config", Status: status}
	}
	// The set (or its config) is not there yet: create it, then send the
	// config.
	resp, err := m.do(ctx, http.MethodPost, m.cfg.RemoteURL+"/?create=true", nil, 0, nil)
	if err != nil {
		return err
	}
	switch resp {
	case http.StatusOK:
	case http.StatusForbidden:
		return ErrSetLimit
	case http.StatusInsufficientStorage:
		return ErrQuotaFull
	default:
		return &HTTPError{Op: "create the set", Status: resp}
	}
	resp, err = m.do(ctx, http.MethodPost, m.cfg.RemoteURL+"/config", strings.NewReader(string(m.config)), int64(len(m.config)), nil)
	if err != nil {
		return err
	}
	switch resp {
	case http.StatusOK:
		m.res.Uploaded++
		m.res.UploadedBytes += int64(len(m.config))
		m.res.Present["config"] = true
		return nil
	case http.StatusForbidden:
		// A config appeared meanwhile (another round, or a set limit):
		// compare it.
		remote, status, err := m.getConfig(ctx)
		if err != nil {
			return err
		}
		if status == http.StatusNotFound {
			return ErrSetLimit
		}
		if status != http.StatusOK {
			return &HTTPError{Op: "read the config", Status: status}
		}
		if string(remote) != string(m.config) {
			return ErrConfigMismatch
		}
		m.res.Present["config"] = true
		return nil
	case http.StatusInsufficientStorage:
		return ErrQuotaFull
	}
	return &HTTPError{Op: "upload the config", Status: resp}
}

// getConfig reads the friend's config: its bytes and the HTTP status.
func (m *round) getConfig(ctx context.Context) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, m.cfg.Timeouts.Request)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.cfg.RemoteURL+"/config", nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := m.cfg.Client.Do(req)
	if err != nil {
		return nil, 0, transportError("read the config", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, resp.StatusCode, nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxConfigSize+1))
	if err != nil {
		return nil, 0, transportError("read the config", err)
	}
	return b, http.StatusOK, nil
}

// listRemote lists one object type on the friend: names and sizes of the
// restic objects it holds that also exist locally (only those matter: a
// round uploads what the friend lacks and checks what it holds). The
// listing is decoded as a stream, so memory does not grow with what the
// friend sends; the add-only copy can hold many more objects than the
// pruned local repository. A missing directory is an empty list.
// remoteListing is a friend's listing of one type: the local names it
// holds (kept, with sizes), up to maxExtra of the wanted restic object
// names that are not local (extra), how many names were not local in all
// (extraTotal) and how many of those were wanted (wantedTotal). Anything
// that is not a restic object name is ignored. missing: the friend
// answered 404 (no such repository).
type remoteListing struct {
	kept, extra map[string]int64
	extraTotal  int
	wantedTotal int
	missing     bool
}

// listRemote lists one type on the friend (rest-server v2 listing). Only
// bounded memory is used whatever the friend sends: local names are kept
// (there are at most as many as local files), others at most maxExtra.
// want chooses which of the names that are not local are kept (a round
// keeps those its own retention removed, a merge those it has to fetch);
// nil keeps every one.
func listRemote(ctx context.Context, client *http.Client, remoteURL string, timeout time.Duration, typ string, local map[string]bool, want func(name string) bool, maxExtra int) (remoteListing, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out := remoteListing{kept: map[string]int64{}, extra: map[string]int64{}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, remoteURL+"/"+typ+"/", nil)
	if err != nil {
		return out, err
	}
	req.Header.Set("Accept", mimeV2)
	resp, err := client.Do(req)
	if err != nil {
		return out, transportError("list "+typ, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		out.missing = true
		return out, nil
	default:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return out, &HTTPError{Op: "list " + typ, Status: resp.StatusCode}
	}
	bad := func(err error) error {
		if ctx.Err() != nil {
			err = fmt.Errorf("the friend did not send it within %s", timeout)
		}
		return fmt.Errorf("list %s: unexpected answer from the friend: %w", typ, err)
	}
	dec := json.NewDecoder(&entryGuard{r: io.LimitReader(resp.Body, maxListing)})
	if tok, err := dec.Token(); err != nil {
		return out, bad(err)
	} else if d, ok := tok.(json.Delim); !ok || d != '[' {
		return out, bad(errors.New("not a list"))
	}
	for dec.More() {
		var e struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		}
		if err := dec.Decode(&e); err != nil {
			return out, bad(err)
		}
		switch {
		case local[e.Name]:
			out.kept[e.Name] = e.Size
		case ValidObjectName(e.Name) && e.Name != "config" && e.Size >= 0:
			if _, dup := out.extra[e.Name]; dup {
				continue
			}
			out.extraTotal++
			if want != nil && !want(e.Name) {
				continue
			}
			out.wantedTotal++
			if len(out.extra) < maxExtra {
				out.extra[e.Name] = e.Size
			}
		}
	}
	if _, err := dec.Token(); err != nil {
		return out, bad(err)
	}
	return out, nil
}

// errListingEntry: an entry of a listing is longer than maxListingEntry.
var errListingEntry = errors.New("a listing entry is too long")

// entryGuard passes a listing through and fails once more than
// maxListingEntry bytes follow the last '{', '}' or '[' outside a JSON
// string: a real entry is about 100 bytes, and the guard keeps the JSON
// decoder from buffering a huge value (a string of gigabytes).
type entryGuard struct {
	r        io.Reader
	since    int
	inString bool
	escaped  bool
	err      error // sticky: once tripped, every later read fails
}

func (g *entryGuard) Read(p []byte) (int, error) {
	if g.err != nil {
		return 0, g.err
	}
	n, err := g.r.Read(p)
	for i, c := range p[:n] {
		g.since++
		switch {
		case g.escaped:
			g.escaped = false
		case g.inString && c == '\\':
			g.escaped = true
		case c == '"':
			g.inString = !g.inString
		case !g.inString && (c == '{' || c == '}' || c == '['):
			g.since = 0
		}
		if g.since > maxListingEntry {
			g.err = errListingEntry
			return i, g.err
		}
	}
	return n, err
}

// copyStage uploads the missing objects of one type, at most Uploads at
// a time. Any upload error stops the stage (and so the round): the next
// stage must not start while an earlier object is missing.
func (m *round) copyStage(ctx context.Context, typ string) error {
	var todo []object
	for _, o := range m.local[typ] {
		if p, ok := m.pending[o.name]; ok {
			todo = append(todo, p) // the pending entry carries the repair flag
		}
	}
	if len(todo) == 0 {
		return nil
	}
	// Small objects first is not needed; keep the listing order (stable)
	// but sorted by name so that runs are reproducible.
	slices.SortFunc(todo, func(a, b object) int { return strings.Compare(a.name, b.name) })
	sctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	work := make(chan object)
	var wg sync.WaitGroup
	for range min(m.cfg.Uploads, len(todo)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for o := range work {
				if err := m.copyOne(sctx, o); err != nil {
					cancel(err)
					return
				}
			}
		}()
	}
feed:
	for _, o := range todo {
		select {
		case work <- o:
		case <-sctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait() // the barrier: every upload of this stage has ended
	if err := context.Cause(sctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return ctx.Err()
}

// copyOne hashes one local object and uploads it.
func (m *round) copyOne(ctx context.Context, o object) error {
	if ctx.Err() != nil {
		return nil // the stage is stopping
	}
	if m.cfg.beforeRead != nil {
		m.cfg.beforeRead(o.rel)
	}
	path := filepath.Join(m.cfg.LocalDir, filepath.FromSlash(o.rel))
	ok, size, err := hashMatches(path, o.name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		m.done(o, func(r *Result) { r.Vanished++ })
		return nil
	case err != nil || !ok:
		m.done(o, func(r *Result) { r.Corrupt = append(r.Corrupt, o.rel) })
		return nil
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		m.done(o, func(r *Result) { r.Vanished++ })
		return nil
	}
	if err != nil {
		m.done(o, func(r *Result) { r.Corrupt = append(r.Corrupt, o.rel) })
		return nil
	}
	defer f.Close()
	url := m.cfg.RemoteURL + "/" + o.typ + "/" + o.name
	if o.repair {
		// The local copy is intact (hashed above): delete the damaged
		// one there (it goes into the friend's hold), then upload at
		// once (contracts §21.8.4).
		if err := m.deleteRemote(ctx, o.typ, o.name); err != nil {
			return err
		}
	}
	status, err := m.do(ctx, http.MethodPost, url, f, size, nil)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK:
		m.done(o, func(r *Result) {
			m.uploaded[o.name] = true
			r.Uploaded++
			r.UploadedBytes += size
			if m.cfg.Known[o.name] || o.repair {
				r.Repaired++
			}
			r.Present[o.name] = true
		})
		if m.cfg.afterUpload != nil {
			m.cfg.afterUpload(o.rel)
		}
		return nil
	case http.StatusForbidden:
		// An upload over an existing object is refused: confirm that the
		// friend has this one, with this size.
		var length int64 = -1
		st, err := m.do(ctx, http.MethodHead, url, nil, 0, &length)
		if err != nil {
			return err
		}
		if st == http.StatusOK && length == size {
			m.done(o, func(r *Result) { r.AlreadyThere++; r.Present[o.name] = true })
			return nil
		}
		if st == http.StatusOK && !o.repair && m.takeRepair() {
			// Another size there: repair it the same way (§21.8.4).
			o.repair = true
			f.Close()
			return m.copyOne(ctx, o)
		}
		if st == http.StatusOK {
			m.done(o, func(r *Result) {
				r.RemoteDamaged = append(r.RemoteDamaged, o.rel)
				r.Present[o.name] = true
			})
			return nil
		}
		return &HTTPError{Op: "upload " + o.rel, Status: status}
	case http.StatusInsufficientStorage:
		return ErrQuotaFull
	}
	return &HTTPError{Op: "upload " + o.rel, Status: status}
}

// done removes o from the objects to upload and records the outcome.
func (m *round) done(o object, record func(*Result)) {
	m.mu.Lock()
	delete(m.pending, o.name)
	record(&m.res)
	m.mu.Unlock()
	m.progress()
}

// progress reports what is still to upload.
func (m *round) progress() {
	if m.cfg.Progress == nil {
		return
	}
	m.mu.Lock()
	n, b := len(m.pending), int64(0)
	for _, o := range m.pending {
		b += o.size
	}
	m.mu.Unlock()
	m.cfg.Progress(n, b)
}

// finish fills in the summary fields.
func (m *round) finish(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := &m.res
	slices.Sort(r.Corrupt)
	slices.Sort(r.RemoteDamaged)
	if m.local == nil {
		return
	}
	r.FilesBehind, r.BytesBehind = 0, 0
	if m.pending == nil {
		// The round stopped before the friend was listed: everything
		// local but what is confirmed counts as behind.
		for _, typ := range copyOrder {
			for _, o := range m.local[typ] {
				if !r.Present[o.name] {
					r.FilesBehind++
					r.BytesBehind += o.size
				}
			}
		}
		if !r.Present["config"] && m.config != nil {
			r.FilesBehind++
			r.BytesBehind += int64(len(m.config))
		}
	} else {
		for _, o := range m.pending {
			r.FilesBehind++
			r.BytesBehind += o.size
		}
	}
	r.NewestSnapshot, r.NewestSnapshotAt = "", time.Time{}
	if o, ok := m.newestThere(); ok {
		r.NewestSnapshot, r.NewestSnapshotAt = o.name, o.mtime
	}
	r.Complete = err == nil && r.FilesBehind == 0 && len(r.Corrupt) == 0 && len(r.RemoteDamaged) == 0
}

// newestThere is the newest local snapshot (by file time) that the friend
// holds and that was not found damaged there (in this round or, until a
// check in this round finds it intact, an earlier one).
func (m *round) newestThere() (object, bool) {
	var best object
	found := false
	for _, o := range m.local["snapshots"] {
		damaged := slices.Contains(m.res.RemoteDamaged, o.rel) ||
			(slices.Contains(m.cfg.KnownDamaged, o.rel) && !slices.Contains(m.res.SpotChecked, o.rel) && !m.uploaded[o.name])
		if m.res.Present[o.name] && !damaged && (!found || o.mtime.After(best.mtime)) {
			best, found = o, true
		}
	}
	return best, found
}

// spotCheck downloads the newest snapshot on the friend and a few other
// objects it claims to hold, chosen at random among those not uploaded in
// this round, and checks their content against their names (see the
// package comment). A mismatch, or a listed object the friend does not
// serve (404), is damage there; any other failure ends the round.
func (m *round) spotCheck(ctx context.Context) error {
	var picks []object
	newest, ok := m.newestThere()
	if ok {
		picks = append(picks, newest)
	}
	var small, packs []object
	for _, typ := range copyOrder {
		for _, o := range m.local[typ] {
			if !m.res.Present[o.name] || m.uploaded[o.name] || slices.Contains(m.res.RemoteDamaged, o.rel) || (ok && o.name == newest.name) {
				continue
			}
			if slices.Contains(m.cfg.KnownDamaged, o.rel) {
				picks = append(picks, o) // found damaged before: check again
				continue
			}
			if typ == "data" {
				packs = append(packs, o)
			} else {
				small = append(small, o)
			}
		}
	}
	rand.Shuffle(len(small), func(i, j int) { small[i], small[j] = small[j], small[i] })
	picks = append(picks, small[:max(0, min(m.cfg.SpotChecks, len(small)))]...)
	if m.cfg.SpotCheckData && len(packs) > 0 {
		picks = append(picks, packs[rand.IntN(len(packs))])
	}
	for _, o := range picks {
		intact, err := m.fetchMatches(ctx, o)
		if err != nil {
			return err
		}
		m.mu.Lock()
		if intact {
			m.res.SpotChecked = append(m.res.SpotChecked, o.rel)
		} else {
			m.res.RemoteDamaged = append(m.res.RemoteDamaged, o.rel)
		}
		m.mu.Unlock()
	}
	return nil
}

// fetchMatches downloads object o from the friend and reports whether its
// SHA-256 is its name; a 404 (listed, but not served) is false.
func (m *round) fetchMatches(ctx context.Context, o object) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, m.cfg.Timeouts.transfer(o.size))
	defer cancel()
	op := "spot-check " + o.rel
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.cfg.RemoteURL+"/"+o.typ+"/"+o.name, nil)
	if err != nil {
		return false, err
	}
	resp, err := m.cfg.Client.Do(req)
	if err != nil {
		return false, transportError(op, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return false, nil
	default:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return false, &HTTPError{Op: op, Status: resp.StatusCode}
	}
	h := sha256.New()
	// One byte more than the local size: a longer body is damage too.
	if _, err := io.Copy(h, io.LimitReader(resp.Body, o.size+1)); err != nil {
		return false, transportError(op, err)
	}
	return hex.EncodeToString(h.Sum(nil)) == o.name, nil
}

// do sends one request with an optional body of the given length, reads
// and discards the answer, and returns its status. For HEAD, length (if
// not nil) receives the Content-Length.
func (m *round) do(ctx context.Context, method, url string, body io.Reader, size int64, length *int64) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, m.cfg.Timeouts.transfer(size))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.ContentLength = size
		req.Header.Set("Content-Type", "application/octet-stream")
		if size == 0 {
			req.Body = http.NoBody
		}
	}
	op := strings.ToLower(method) + " " + strings.TrimPrefix(url, m.cfg.RemoteURL)
	resp, err := m.cfg.Client.Do(req)
	if err != nil {
		return 0, transportError(op, err)
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)); err != nil {
		return 0, transportError(op, err)
	}
	if length != nil {
		*length = resp.ContentLength
	}
	return resp.StatusCode, nil
}

// transportError wraps a failed request (no answer from the friend).
func transportError(op string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: the friend did not answer in time: %w", op, err)
	}
	return fmt.Errorf("%s: %w", op, err)
}

// hashMatches reports whether the file's SHA-256 is name, and its size.
func hashMatches(path, name string) (bool, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return false, n, err
	}
	return hex.EncodeToString(h.Sum(nil)) == name, n, nil
}
