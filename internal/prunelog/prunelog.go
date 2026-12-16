// Package prunelog records which objects a backup set's retention removed
// from the local repository (contracts §21.8.5).
//
// A mirror round deletes on a friend only what this log names. An object
// the friend holds and the local repository lacks is otherwise not known
// to be garbage: the local disk may have lost it, an older local copy may
// have been restored, or the friend may hold backups made before this
// server was recovered. The log is what tells "the retention removed it"
// apart from all of those.
//
// The file is <data>/sets/<set id>/pruned.log, mode 0600, beside the
// repository. It is text, one line each:
//
//	bwf-pruned 1
//	@2026-12-15T03:00:07.123456789Z
//	snapshots/<64 hex>
//	index/<64 hex>
//	data/<64 hex>
//
// "@" starts a batch: the objects one retention removed, with the time it
// ended. A line that is not one of these (the end of a file cut by a
// crash) is skipped: every complete line is true by itself. The caller
// serialises writers (Append and Compact run under the set's exclusive
// lock); Load may run beside other Loads.
package prunelog

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// FileName is the log's name in the set's directory.
const FileName = "pruned.log"

const header = "bwf-pruned 1"

// types are the object types a round can delete on a friend.
var types = []string{"snapshots", "index", "data", "keys"}

// Log is one set's log.
type Log struct {
	path string
}

// Open returns the log of the set whose directory (the parent of its
// repository) is setDir. Nothing is read or created.
func Open(setDir string) *Log {
	return &Log{path: filepath.Join(setDir, FileName)}
}

// Name is an object's name in the log: "<type>/<64 hex>".
func Name(typ, name string) string { return typ + "/" + name }

// Set is the content of a log: the objects the retention removed.
type Set struct {
	names map[string]struct{}
}

// Has reports whether the retention removed object name of type typ.
func (s Set) Has(typ, name string) bool {
	_, ok := s.names[Name(typ, name)]
	return ok
}

// Len is the number of objects.
func (s Set) Len() int { return len(s.names) }

// valid reports whether line is "<type>/<64 lowercase hex>".
func valid(line string) bool {
	typ, name, ok := strings.Cut(line, "/")
	if !ok || !slices.Contains(types, typ) || len(name) != 64 {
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

// batch is one retention's removals.
type batch struct {
	at    time.Time
	names []string
}

// read parses the file. A missing file is an empty log.
func (l *Log) read() ([]batch, error) {
	data, err := os.ReadFile(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", l.path, err)
	}
	var out []batch
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 256), 4096)
	first := true
	for sc.Scan() {
		line := sc.Text()
		if first {
			first = false
			if line != header {
				return nil, fmt.Errorf("%s is not a bwf prune log (first line %q)", l.path, line)
			}
			continue
		}
		if rest, ok := strings.CutPrefix(line, "@"); ok {
			at, err := time.Parse(time.RFC3339Nano, rest)
			if err != nil {
				continue // a cut line
			}
			out = append(out, batch{at: at})
			continue
		}
		if !valid(line) || len(out) == 0 {
			continue
		}
		out[len(out)-1].names = append(out[len(out)-1].names, line)
	}
	// A line longer than the buffer is not ours: what was read so far
	// stands, the rest is skipped like any other cut line.
	if err := sc.Err(); err != nil && !errors.Is(err, bufio.ErrTooLong) {
		return nil, fmt.Errorf("read %s: %w", l.path, err)
	}
	return out, nil
}

// Load returns the objects the log names. A missing file is an empty set.
func (l *Log) Load() (Set, error) {
	batches, err := l.read()
	if err != nil {
		return Set{}, err
	}
	s := Set{names: map[string]struct{}{}}
	for _, b := range batches {
		for _, n := range b.names {
			s.names[n] = struct{}{}
		}
	}
	return s, nil
}

// Append records one retention's removals (names as Name builds them;
// others are refused) with the time it ended, and syncs the file. Nothing
// is written for an empty list.
func (l *Log) Append(at time.Time, removed []string) error {
	if len(removed) == 0 {
		return nil
	}
	for _, n := range removed {
		if !valid(n) {
			return fmt.Errorf("prunelog: %q is not an object name", n)
		}
	}
	var buf bytes.Buffer
	st, err := os.Stat(l.path)
	created := errors.Is(err, fs.ErrNotExist)
	switch {
	case created:
		buf.WriteString(header + "\n")
	case err != nil:
		return err
	case st.Size() > 0:
		// A file cut inside its last line: start on a new one.
		if tail, err := lastByte(l.path, st.Size()); err != nil {
			return err
		} else if tail != '\n' {
			buf.WriteByte('\n')
		}
	default:
		buf.WriteString(header + "\n")
	}
	buf.WriteString("@" + at.UTC().Format(time.RFC3339Nano) + "\n")
	for _, n := range removed {
		buf.WriteString(n + "\n")
	}
	f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		f.Close()
		return fmt.Errorf("write %s: %w", l.path, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("sync %s: %w", l.path, err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	if created {
		syncDir(filepath.Dir(l.path))
	}
	return nil
}

func lastByte(path string, size int64) (byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var b [1]byte
	if _, err := f.ReadAt(b[:], size-1); err != nil {
		return 0, err
	}
	return b[0], nil
}

// Compact drops the batches that ended before t and returns how many
// objects it dropped. The file is replaced atomically; a log left empty
// is removed.
func (l *Log) Compact(t time.Time) (dropped int, err error) {
	batches, err := l.read()
	if err != nil || len(batches) == 0 {
		return 0, err
	}
	var buf bytes.Buffer
	buf.WriteString(header + "\n")
	kept := 0
	for _, b := range batches {
		if b.at.Before(t) {
			dropped += len(b.names)
			continue
		}
		kept++
		buf.WriteString("@" + b.at.UTC().Format(time.RFC3339Nano) + "\n")
		for _, n := range b.names {
			buf.WriteString(n + "\n")
		}
	}
	if dropped == 0 {
		return 0, nil
	}
	if kept == 0 {
		if err := os.Remove(l.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return 0, err
		}
		syncDir(filepath.Dir(l.path))
		return dropped, nil
	}
	tmp := l.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	if _, err := f.Write(buf.Bytes()); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, l.path)
	}
	if err != nil {
		os.Remove(tmp)
		return 0, fmt.Errorf("rewrite %s: %w", l.path, err)
	}
	syncDir(filepath.Dir(l.path))
	return dropped, nil
}

// Remove deletes the log: the repository beside it was replaced (a first
// fetch brought a friend's copy home), so what an earlier repository's
// retention removed no longer says anything about it.
func (l *Log) Remove() error {
	if err := os.Remove(l.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	syncDir(filepath.Dir(l.path))
	return nil
}

// syncDir makes a create, rename or remove in dir durable where the
// system supports it (best effort).
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}
