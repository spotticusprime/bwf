package state

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/backupwithfriends/bwf/internal/tunnel"
)

const tempPrefix = ".state.json.tmp-"

// currentSchema is SchemaVersion; it is a variable only so that tests can
// exercise the migration chain with a fake newer schema.
var currentSchema = SchemaVersion

// migrations[i] upgrades a document from schema i+1 to schema i+2.
var migrations = []func(doc map[string]json.RawMessage) error{
	migrateV1toV2,
	migrateV2toV3,
	migrateV3toV4,
	migrateV4toV5,
	migrateV5toV6,
	migrateV6toV7,
	migrateV7toV8,
	migrateV8toV9,
	migrateV9toV10,
}

// afterTempWrite is a test hook, called after the temp file is written and
// closed but before it is renamed. A non-nil error aborts the write.
var afterTempWrite func() error

// afterRename is a test hook, called after the temp file has replaced
// state.json. A non-nil error stands for a failed sync of the directory.
var afterRename func() error

// notDurableError is write's error once the new file has replaced
// state.json: the change is in effect (this process and every later
// start read the new file), only the sync of the directory failed, so a
// power cut could still bring the old file back.
type notDurableError struct{ err error }

func (e *notDurableError) Error() string { return e.err.Error() }
func (e *notDurableError) Unwrap() error { return e.err }

// Options configure Open.
type Options struct {
	Logger *slog.Logger
	Now    func() time.Time // used for first-run timestamps; default time.Now
	// Role is the role of a new state file (contracts §24.2.1): RoleBox
	// ("" too) or RoleDevice. An existing file keeps its own role.
	Role string
}

// Store holds the current state and persists every change.
type Store struct {
	mu   sync.Mutex
	cur  *State
	path string
	dir  string
	log  *slog.Logger
}

// Open creates the data directory if needed, removes stale temp files, and
// loads state.json, migrating it if it is older. If there is no state file
// it generates a private key and default settings and writes the file.
func Open(dataDir string, opts Options) (*Store, error) {
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	_ = now // reserved: the v1 first-run state has no timestamps

	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("state: create data directory: %w", err)
	}
	st := &Store{
		dir:  dataDir,
		path: filepath.Join(dataDir, FileName),
		log:  log,
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(dataDir); err == nil && fi.Mode().Perm()&0o077 != 0 {
			log.Warn("state: data directory is accessible by other users; leaving it alone",
				"mode", fi.Mode().Perm().String())
		}
	}
	st.removeStaleTemps()

	data, err := os.ReadFile(st.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		s, err := newDefaultState(opts.Role)
		if err != nil {
			return nil, err
		}
		if err := st.commit(s); err != nil {
			return nil, err
		}
		st.cur = s
		return st, nil
	case err != nil:
		return nil, fmt.Errorf("state: read %s: %w", FileName, err)
	}
	if err := st.checkPermissions(); err != nil {
		return nil, err
	}
	s, err := st.load(data)
	if err != nil {
		return nil, err
	}
	st.cur = s
	return st, nil
}

func newDefaultState(role string) (*State, error) {
	key, err := tunnel.GeneratePrivateKey()
	if err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	name := "bwf server"
	if h, err := os.Hostname(); err == nil && h != "" {
		name = truncateRunes("bwf on "+h, 64)
	}
	if role == "" {
		role = RoleBox
	}
	web := WebSettings{}
	if role == RoleDevice {
		web.Listen = DefaultDeviceWebListen // loopback only (contracts §24.13.1)
	}
	return &State{
		Role:        role,
		PrivateKey:  key,
		DisplayName: name,
		Settings: Settings{
			Rendezvous:         DefaultRendezvous,
			UDPPort:            DefaultUDPPort,
			ForwarderBind:      DefaultForwarderBind,
			Alerts:             DefaultAlertSettings(),
			UnpairGraceDays:    DefaultUnpairGraceDays,
			MaxSetsPerFriend:   DefaultMaxSetsPerFriend,
			ForwarderFirstPort: DefaultForwarderFirstPort,
			Web:                web,
		},
	}, nil
}

// truncateRunes cuts s to at most n code points.
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// checkPermissions repairs a state file with group/other bits (Unix only).
func (st *Store) checkPermissions() error {
	if runtime.GOOS == "windows" {
		return nil
	}
	fi, err := os.Stat(st.path)
	if err != nil {
		return fmt.Errorf("state: stat %s: %w", FileName, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("state: %s is not a regular file", FileName)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		st.log.Warn("state: state file was accessible by other users; changing mode to 0600",
			"mode", fi.Mode().Perm().String())
		if err := os.Chmod(st.path, 0o600); err != nil {
			return fmt.Errorf("state: fix permissions on %s: %w", FileName, err)
		}
	}
	return nil
}

// removeStaleTemps deletes temp files left behind by a crash.
func (st *Store) removeStaleTemps() {
	entries, err := os.ReadDir(st.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tempPrefix) {
			if err := os.Remove(filepath.Join(st.dir, e.Name())); err != nil {
				st.log.Warn("state: could not remove stale temp file", "err", err)
			}
		}
	}
}

// load parses, migrates if needed, and validates a state document.
func (st *Store) load(data []byte) (*State, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, errors.New("state.json is damaged: not a JSON object")
	}
	var ver int
	if raw, ok := doc["schema_version"]; !ok || json.Unmarshal(raw, &ver) != nil || ver < 1 {
		return nil, errors.New("state.json is damaged: no schema_version")
	}
	if ver > currentSchema {
		return nil, fmt.Errorf("state.json was written by a newer bwf (schema %d); this bwf supports up to schema %d",
			ver, currentSchema)
	}
	migrated := false
	if ver < currentSchema {
		if err := st.backup(data, ver); err != nil {
			return nil, err
		}
		for v := ver; v < currentSchema; v++ {
			if err := migrations[v-1](doc); err != nil {
				return nil, fmt.Errorf("state: migrating schema %d to %d: %w", v, v+1, err)
			}
			doc["schema_version"] = json.RawMessage(fmt.Sprint(v + 1))
		}
		var err error
		if data, err = json.Marshal(doc); err != nil {
			return nil, fmt.Errorf("state: migration produced invalid JSON: %w", err)
		}
		migrated = true
	}
	s, err := decode(data)
	if err != nil {
		return nil, err
	}
	if err := s.Validate(); err != nil {
		return nil, fmt.Errorf("state.json is invalid: %w", err)
	}
	if migrated {
		if err := st.commit(s); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// maxBackups bounds the numbered backups of one schema version
// (state.json.v<old>.bak.1 ... .bak.<maxBackups>).
const maxBackups = 99

// backup keeps a copy of the file being migrated as
// state.json.v<old>.bak, mode 0600 (contracts §9.4, §19.3.3), so that it
// can be put back for the bwf that wrote it.
//
// It is written to a temporary file (tempPrefix: deleted at the next Open
// if a crash leaves it), synced, and renamed into place, then the
// directory is synced: a crash leaves no backup or a whole one, never a
// truncated file under the backup's name. The caller holds the data
// directory lock (state.LockDir; the daemon takes it before Open), so the
// check that the name is free cannot race.
//
// An existing backup is never replaced. One that holds exactly these
// bytes is kept and nothing is written; otherwise (a damaged backup, or
// one of a different file) this one is written as .bak.1, .bak.2, ...
// Either way this version was migrated before, which is what a rollback
// looks like (state.json restored from the backup to run an older bwf,
// and now migrated again): a warning says what that loses.
func (st *Store) backup(data []byte, ver int) error {
	base := filepath.Join(st.dir, fmt.Sprintf("%s.v%d.bak", FileName, ver))
	name := base
	for i := 1; ; i++ {
		old, err := os.ReadFile(name)
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err != nil {
			return fmt.Errorf("state: read the existing backup %s: %w", filepath.Base(name), err)
		}
		if bytes.Equal(old, data) {
			st.warnMigratedAgain(ver, name)
			return nil
		}
		if i > maxBackups {
			return fmt.Errorf("state: %s and %d numbered backups exist; move some away", filepath.Base(base), maxBackups)
		}
		name = fmt.Sprintf("%s.%d", base, i)
	}
	if name != base {
		st.warnMigratedAgain(ver, name)
	}

	var rnd [4]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("state: random: %w", err)
	}
	tmp := filepath.Join(st.dir, tempPrefix+hex.EncodeToString(rnd[:]))
	if err := writeSynced(tmp, data); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("state: write backup: %w", err)
	}
	if err := os.Rename(tmp, name); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("state: write backup: %w", err)
	}
	if err := syncDir(st.dir); err != nil {
		return fmt.Errorf("state: write backup: %w", err)
	}
	return nil
}

// warnMigratedAgain logs that schema ver is being migrated although a
// backup of it already exists (backup).
func (st *Store) warnMigratedAgain(ver int, backup string) {
	st.log.Warn(fmt.Sprintf("state: %s is migrated from schema %d again: it was migrated before. "+
		"If it was restored from a backup to run an older bwf, everything the newer bwf added since is not in it: "+
		"for schema 2 to 3, the household key and the backup sets (a new key will not open their repositories; "+
		"keep the recovery sheet of the old key)", FileName, ver),
		"backup", filepath.Base(backup))
}

// writeSynced creates path (mode 0600; it must not exist) with data and
// syncs it.
func writeSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// syncDir makes a rename in dir durable (not on Windows, where a
// directory cannot be opened for syncing).
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// write validates and atomically replaces state.json with s.
func (st *Store) write(s *State) (err error) {
	if err := s.Validate(); err != nil {
		return err
	}
	data, err := encode(s, currentSchema)
	if err != nil {
		return err
	}
	var rnd [4]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("state: random: %w", err)
	}
	tmp := filepath.Join(st.dir, tempPrefix+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("state: create temp file: %w", err)
	}
	defer func() {
		if err != nil {
			os.Remove(tmp)
		}
	}()
	if _, err = f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("state: write temp file: %w", err)
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("state: sync temp file: %w", err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("state: close temp file: %w", err)
	}
	if afterTempWrite != nil {
		if err = afterTempWrite(); err != nil {
			return err
		}
	}
	if err = os.Rename(tmp, st.path); err != nil {
		return fmt.Errorf("state: rename temp file: %w", err)
	}
	// The rename is done; a failure below cannot undo it, so do not remove
	// anything. Sync the directory so the rename survives a crash. A
	// failure here is a notDurableError: the caller must not treat the
	// state as unchanged (commit).
	if afterRename != nil {
		if herr := afterRename(); herr != nil {
			return &notDurableError{fmt.Errorf("state: sync data directory: %w", herr)}
		}
	}
	if runtime.GOOS != "windows" {
		d, derr := os.Open(st.dir)
		if derr != nil {
			return &notDurableError{fmt.Errorf("state: open data directory: %w", derr)}
		}
		defer d.Close()
		if derr := d.Sync(); derr != nil {
			return &notDurableError{fmt.Errorf("state: sync data directory: %w", derr)}
		}
	}
	return nil
}

// commit writes s (write). An error means nothing changed: state.json is
// the file it was. Once the new file has replaced state.json the change
// is in effect, and commit returns nil even if the directory could then
// not be synced: that is logged, since a power cut could undo the change,
// but answering "failed" would leave this process on the old state while
// the disk, and so the next start, has the new one.
func (st *Store) commit(s *State) error {
	err := st.write(s)
	var nd *notDurableError
	if errors.As(err, &nd) {
		st.log.Warn("state: the new "+FileName+" is in place, but the data directory could not be synced: "+
			"the change is in effect and might not survive a power cut", "err", nd.err)
		return nil
	}
	return err
}

// Get returns a deep copy of the current state.
func (st *Store) Get() *State {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.cur.Clone()
}

// Update calls fn with a deep copy, under the store mutex. If fn returns an
// error, nothing changes. Otherwise the copy is validated and written
// atomically, and only then does it become the current state. An error
// always means that neither the file nor the current state changed
// (commit). fn must not block on the network: do I/O before or after
// Update, not inside it.
func (st *Store) Update(fn func(*State) error) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	next := st.cur.Clone()
	if err := fn(next); err != nil {
		return err
	}
	if err := st.commit(next); err != nil { // validates first
		return err
	}
	st.cur = next
	return nil
}

// Path returns the path of state.json.
func (st *Store) Path() string { return st.path }
