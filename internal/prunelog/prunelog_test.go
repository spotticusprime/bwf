package prunelog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func hexName(c byte) string { return strings.Repeat(string(c), 64) }

func TestAppendLoadCompact(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)
	s, err := l.Load()
	if err != nil || s.Len() != 0 {
		t.Fatalf("a missing log: %d objects, %v", s.Len(), err)
	}
	if err := l.Append(time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, FileName)); err == nil {
		t.Fatal("an empty batch created the file")
	}
	t1 := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	t2 := t1.Add(24 * time.Hour)
	if err := l.Append(t1, []string{Name("snapshots", hexName('a')), Name("data", hexName('b'))}); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(t2, []string{Name("index", hexName('c'))}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the log's mode: %v %v", fi, err)
	}
	s, err = Open(dir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if s.Len() != 3 || !s.Has("snapshots", hexName('a')) || !s.Has("data", hexName('b')) || !s.Has("index", hexName('c')) {
		t.Fatalf("loaded %d objects", s.Len())
	}
	if s.Has("data", hexName('a')) || s.Has("keys", hexName('c')) {
		t.Fatal("an object is in the set under another type")
	}

	// A batch that ended exactly at t stays: only earlier ones go.
	if n, err := l.Compact(t1); err != nil || n != 0 {
		t.Fatalf("Compact(t1) dropped %d, %v", n, err)
	}
	if n, err := l.Compact(t2); err != nil || n != 2 {
		t.Fatalf("Compact(t2) dropped %d, %v", n, err)
	}
	s, _ = l.Load()
	if s.Len() != 1 || !s.Has("index", hexName('c')) {
		t.Fatalf("after the compaction: %d objects", s.Len())
	}
	if n, err := l.Compact(t2.Add(time.Second)); err != nil || n != 1 {
		t.Fatalf("the last compaction dropped %d, %v", n, err)
	}
	if _, err := os.Stat(filepath.Join(dir, FileName)); err == nil {
		t.Fatal("an empty log was not removed")
	}
	if err := l.Append(t2, []string{Name("keys", hexName('d'))}); err != nil {
		t.Fatal(err)
	}
	if s, _ = l.Load(); s.Len() != 1 || !s.Has("keys", hexName('d')) {
		t.Fatalf("a log started again: %d objects", s.Len())
	}
	if err := l.Remove(); err != nil {
		t.Fatal(err)
	}
	if err := l.Remove(); err != nil {
		t.Fatalf("removing a missing log: %v", err)
	}
	if s, err := l.Load(); err != nil || s.Len() != 0 {
		t.Fatalf("a removed log: %d objects, %v", s.Len(), err)
	}
}

// TestCutFile: a crash can cut the file anywhere. Every complete name
// still counts (a name has a fixed length, so one that only lost its line
// end is complete), a cut one does not, and the next batch starts on a new
// line.
func TestCutFile(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	if err := l.Append(at, []string{Name("data", hexName('a')), Name("data", hexName('b'))}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, FileName)
	full, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for cut := len(full) - 2; cut > len(header); cut-- {
		if err := os.WriteFile(path, full[:cut], 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := l.Load()
		if err != nil {
			t.Fatalf("cut at %d: %v", cut, err)
		}
		if s.Has("data", hexName('b')) {
			t.Fatalf("cut at %d: the cut line counts", cut)
		}
		if err := l.Append(at.Add(time.Hour), []string{Name("index", hexName('c'))}); err != nil {
			t.Fatalf("cut at %d: %v", cut, err)
		}
		s, err = l.Load()
		if err != nil || !s.Has("index", hexName('c')) || s.Has("data", hexName('b')) {
			t.Fatalf("cut at %d: after the next batch: %d objects, %v", cut, s.Len(), err)
		}
	}
}

func TestRefusals(t *testing.T) {
	dir := t.TempDir()
	l := Open(dir)
	for _, bad := range []string{"", "data/abc", "locks/" + hexName('a'), "config", "data/" + strings.Repeat("A", 64),
		"data/" + hexName('a') + "\nsnapshots/" + hexName('b')} {
		if err := l.Append(time.Now(), []string{bad}); err == nil {
			t.Errorf("Append accepted %q", bad)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte("something else\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Load(); err == nil {
		t.Fatal("Load accepted a file that is not a prune log")
	}
}
