package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/backupwithfriends/bwf/internal/tunnel"
)

func mustOpen(t *testing.T, dir string) *Store {
	t.Helper()
	st, err := Open(dir, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return st
}

func pubKey(t *testing.T) tunnel.PublicKey {
	t.Helper()
	k, err := tunnel.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k.PublicKey()
}

// populate adds a pairing (with setup) and pending invites to s.
func populate(t *testing.T, s *State) {
	t.Helper()
	id, _ := NewID()
	id2, _ := NewID()
	var ps PairSecret
	var is InviteSecret
	var sh SecretShare
	for i := range ps {
		ps[i] = byte(i + 1)
		sh[i] = byte(100 + i)
	}
	for i := range is {
		is[i] = byte(50 + i)
	}
	ts := time.Date(2026, 12, 3, 18, 0, 0, 123, time.UTC)
	s.Settings.ManualEndpoint = "nas.example.org:41820"
	s.Pairings = append(s.Pairings, Pairing{
		ID: id, Kind: KindReplace, Slot: SlotB, Rendezvous: "example.org:8080",
		PartnerPublicKey: pubKey(t), PartnerDisplayName: "Bob's Pi",
		PartnerSoftware: "bwf/0.1.0", Alias: "bob", PairSecret: ps,
		ProtoVersion: 1, QuotaOfferedBytes: 5e11, QuotaReceivedBytes: 2.5e11,
		ForwarderPort: s.NextForwarderPort(0, 0), Status: StatusActive,
		CreatedAt: ts, FirstConnectedAt: ts.Add(time.Minute),
		PartnerBlobCounter: 7, OurBlobCounter: 9,
		Hold:  NewHold(ts),
		Setup: &PairingSetup{InviteSecret: is, Rendezvous: "x.example", MessageB: []byte{1, 2, 3}},
		Health: Health{
			LastSeenAt:      ts.Add(2 * time.Minute),
			InitializedSeen: []string{"my_data/default"},
			ActiveAlerts:    []ActiveAlert{{Condition: "quota_my_data", Repository: "default", Since: ts, Message: "full"}},
		},
	})
	s.Settings.Alerts.WebhookURL = "https://hooks.example.com/T000/secret-token-path"
	s.Settings.Alerts.SMTP = SMTPSettings{Host: "smtp.example.com", Port: 465, Username: "u",
		Password: "smtp-pw-secret", From: "a@example.com", To: "b@example.com, c@example.com"}
	nid, _ := NewID()
	s.AlertOutbox = append(s.AlertOutbox, AlertNotice{
		ID: nid, PartnerID: id, Partner: "Bob's Pi", Condition: "unreachable",
		State: AlertStarted, Since: ts, Time: ts.Add(time.Hour), Message: "gone",
		Pending: []string{DestWebhook, DestEmail},
	})
	s.PendingInvites = append(s.PendingInvites, PendingInvite{
		ID: id2, InviteSecret: is, Rendezvous: "backupwithfriends.com", Kind: KindReplace,
		ReplacesPairingID: id, OfferedQuotaBytes: 42, SecretShare: sh,
		MessageA: []byte("sealed"), CreatedAt: ts, ExpiresAt: ts.Add(24 * time.Hour),
	})
	// Schema v3: a household key and one set to that pairing.
	s.Recovery = Recovery{HouseholdKey: testHouseholdKey, CreatedAt: ts, SheetShownAt: ts.Add(time.Second)}
	sid, _ := NewID()
	s.Sets = append(s.Sets, BackupSet{
		ID: sid, Label: "Photos", Source: SetSourceBox, Sources: []string{osAbs("/srv/photos"), osAbs("/mnt/family")}, Excludes: []string{"*.tmp"},
		Destinations: []SetDestination{{PairingID: id, AddedAt: ts}},
		Schedule:     Schedule{Interval: 24 * time.Hour, At: "03:17", Jitter: 30 * time.Minute},
		Retention:    DefaultRetention(), CreatedAt: ts,
	})
}

// testHouseholdKey is a household key in its state form (32 bytes, the
// text "household-key-secret-0123456789!").
const testHouseholdKey SecretString = "aG91c2Vob2xkLWtleS1zZWNyZXQtMDEyMzQ1Njc4OSE="

func TestFirstRun(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	st := mustOpen(t, dir)
	s := st.Get()
	if s.PrivateKey.IsZero() || s.Settings.Rendezvous != DefaultRendezvous ||
		s.Settings.UDPPort != DefaultUDPPort || s.Settings.ForwarderBind != DefaultForwarderBind {
		t.Fatalf("bad defaults: %+v", s.Settings)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
			t.Errorf("dir mode %v", fi.Mode().Perm())
		}
		if fi, _ := os.Stat(st.Path()); fi.Mode().Perm() != 0o600 {
			t.Errorf("file mode %v", fi.Mode().Perm())
		}
	}
	// Reopening keeps the same key.
	if st2 := mustOpen(t, dir); st2.Get().PrivateKey != s.PrivateKey {
		t.Error("key changed on reopen")
	}
}

func TestRoundTripAndSecretsOnDisk(t *testing.T) {
	dir := t.TempDir()
	st := mustOpen(t, dir)
	if err := st.Update(func(s *State) error { populate(t, s); return nil }); err != nil {
		t.Fatal(err)
	}
	want := st.Get()
	got := mustOpen(t, dir).Get()
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("round trip differs:\nwant %#v\n got %#v", want, got)
	}
	raw, _ := os.ReadFile(st.Path())
	text := string(raw)
	for _, bad := range []string{"(private key)", "(pair secret)", "(invite secret)", "(secret share)"} {
		if strings.Contains(text, bad) {
			t.Errorf("state.json contains placeholder %q", bad)
		}
	}
	if !strings.Contains(text, want.PrivateKey.Base64Secret()) ||
		!strings.Contains(text, want.Pairings[0].PairSecret.Base64Secret()) {
		t.Error("secrets missing from state.json")
	}
	// The alert secrets are on disk in full (the file is 0600), but never
	// in a printed or logged State.
	if !strings.Contains(text, "secret-token-path") || !strings.Contains(text, "smtp-pw-secret") {
		t.Error("alert secrets missing from state.json")
	}
	printed := fmt.Sprintf("%v %+v %#v", want, want, want)
	if strings.Contains(printed, "secret-token-path") || strings.Contains(printed, "smtp-pw-secret") {
		t.Error("a printed State shows an alert secret")
	}
	// So is the household key (contracts §19.2.1).
	if !strings.Contains(text, `"household_key": "`+testHouseholdKey.Reveal()+`"`) {
		t.Error("household key missing from state.json")
	}
	if strings.Contains(printed, testHouseholdKey.Reveal()) || strings.Contains(printed, "household-key-secret") {
		t.Error("a printed State shows the household key")
	}
	js, _ := json.Marshal(want)
	if strings.Contains(string(js), testHouseholdKey.Reveal()) {
		t.Error("encoding/json of a State shows the household key")
	}
	if !strings.HasSuffix(text, "}\n") || !strings.Contains(text, "\n  \"schema_version\": 10,") {
		t.Error("not indented with trailing newline")
	}
}

func TestSecretStringRedacted(t *testing.T) {
	s := SecretString("https://hooks.example.com/very-secret")
	var buf strings.Builder
	slog.New(slog.NewTextHandler(&buf, nil)).Info("x", "url", s)
	j, _ := json.Marshal(struct{ U SecretString }{s})
	out := fmt.Sprintf("%v %+v %#v %s %q %x", s, s, s, s, s, s) + buf.String() + string(j)
	if strings.Contains(out, "very-secret") || strings.Contains(out, "hooks.example") {
		t.Errorf("leak: %s", out)
	}
	if s.Reveal() != "https://hooks.example.com/very-secret" || s.IsZero() || !SecretString("").IsZero() {
		t.Error("Reveal or IsZero wrong")
	}
}

func TestSecretsRedacted(t *testing.T) {
	var ps PairSecret
	ps[0] = 1
	var buf strings.Builder
	// No time in the line: its digits could contain "0100" by chance.
	noTime := &slog.HandlerOptions{ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
		if len(groups) == 0 && a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}
	slog.New(slog.NewJSONHandler(&buf, noTime)).Info("x", "s", ps, "i", InviteSecret{1}, "h", SecretShare{1})
	out := fmt.Sprintf("%v %+v %#v %s %x %d", ps, ps, ps, ps, ps, ps) + buf.String()
	j, _ := json.Marshal(struct{ P PairSecret }{ps})
	out += string(j)
	if strings.Contains(out, ps.Base64Secret()) || strings.Contains(out, "0100") {
		t.Errorf("leak: %s", out)
	}
	if !strings.Contains(out, "(pair secret)") {
		t.Error("no placeholder")
	}
	_, err := ParsePairSecret("c2VjcmV0")
	if err == nil || strings.Contains(err.Error(), "c2VjcmV0") {
		t.Errorf("parse error %v", err)
	}
}

func TestAtomicWriteFailure(t *testing.T) {
	dir := t.TempDir()
	st := mustOpen(t, dir)
	before, _ := os.ReadFile(st.Path())
	afterTempWrite = func() error { return errors.New("injected") }
	defer func() { afterTempWrite = nil }()
	err := st.Update(func(s *State) error { s.DisplayName = "changed"; return nil })
	if err == nil {
		t.Fatal("expected error")
	}
	after, _ := os.ReadFile(st.Path())
	if string(before) != string(after) {
		t.Error("file changed")
	}
	if st.Get().DisplayName == "changed" {
		t.Error("memory changed")
	}
	if m, _ := filepath.Glob(filepath.Join(dir, tempPrefix+"*")); len(m) != 0 {
		t.Errorf("temp files left: %v", m)
	}
}

// TestWriteNotDurable: the new file has replaced state.json and then the
// sync of the directory fails. The change is in effect: Update answers
// nil, the current state is the new one (it used to stay the old one
// while the file, and so the next start, had the new one), a later
// Update builds on it, and the failed sync is logged.
func TestWriteNotDurable(t *testing.T) {
	dir := t.TempDir()
	var logs bytes.Buffer
	st, err := Open(dir, Options{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	afterRename = func() error { return errors.New("injected") }
	err = st.Update(func(s *State) error { s.DisplayName = "changed"; return nil })
	afterRename = nil
	if err != nil {
		t.Fatalf("Update after the rename: %v", err)
	}
	if got := st.Get().DisplayName; got != "changed" {
		t.Errorf("the current state has display name %q: memory is behind the file", got)
	}
	if !strings.Contains(logs.String(), "could not be synced") || !strings.Contains(logs.String(), "injected") {
		t.Errorf("the failed sync was not logged:\n%s", logs.String())
	}
	if err := st.Update(func(s *State) error {
		if s.DisplayName != "changed" {
			return errors.New("the next update does not see the change")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	again, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := again.Get().DisplayName; got != "changed" {
		t.Errorf("a new start reads display name %q", got)
	}
	if m, _ := filepath.Glob(filepath.Join(dir, tempPrefix+"*")); len(m) != 0 {
		t.Errorf("temp files left: %v", m)
	}
}

func TestStaleTempIgnoredAndRemoved(t *testing.T) {
	dir := t.TempDir()
	st := mustOpen(t, dir)
	want := st.Get()
	stale := filepath.Join(dir, tempPrefix+"deadbeef")
	if err := os.WriteFile(stale, []byte("garbage{"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := mustOpen(t, dir).Get()
	if !reflect.DeepEqual(want, got) {
		t.Error("state differs")
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Error("stale temp not removed")
	}
}

func TestPermissionsRepaired(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permissions")
	}
	dir := t.TempDir()
	st := mustOpen(t, dir)
	if err := os.Chmod(st.Path(), 0o644); err != nil {
		t.Fatal(err)
	}
	st = mustOpen(t, dir)
	if fi, _ := os.Stat(st.Path()); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode().Perm())
	}
	// A loose directory is left alone.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustOpen(t, dir)
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o755 {
		t.Errorf("dir mode changed to %v", fi.Mode().Perm())
	}
}

func TestUpdateErrorsChangeNothing(t *testing.T) {
	dir := t.TempDir()
	st := mustOpen(t, dir)
	before, _ := os.ReadFile(st.Path())
	orig := st.Get()

	boom := errors.New("boom")
	if err := st.Update(func(s *State) error { s.DisplayName = "x"; return boom }); err != boom {
		t.Fatalf("err %v", err)
	}
	if err := st.Update(func(s *State) error { s.Settings.ForwarderBind = "nope"; return nil }); err == nil {
		t.Fatal("validation should fail")
	}
	after, _ := os.ReadFile(st.Path())
	if string(before) != string(after) || !reflect.DeepEqual(orig, st.Get()) {
		t.Error("state changed")
	}
}

func TestGetIsDeepCopy(t *testing.T) {
	st := mustOpen(t, t.TempDir())
	if err := st.Update(func(s *State) error { populate(t, s); return nil }); err != nil {
		t.Fatal(err)
	}
	g := st.Get()
	g.DisplayName = "mutated"
	g.Pairings[0].Alias = "mutated"
	g.Pairings[0].Setup.MessageB[0] = 99
	g.Pairings[0].Setup.Rendezvous = "mutated"
	g.PendingInvites[0].MessageA[0] = 99
	if !reflect.DeepEqual(st.Get().Pairings[0].Setup.MessageB, []byte{1, 2, 3}) ||
		st.Get().DisplayName == "mutated" || st.Get().Pairings[0].Alias != "bob" ||
		st.Get().Pairings[0].Setup.Rendezvous != "x.example" ||
		st.Get().PendingInvites[0].MessageA[0] == 99 {
		t.Error("Get is not a deep copy")
	}
}

func TestConcurrentUpdate(t *testing.T) {
	dir := t.TempDir()
	st := mustOpen(t, dir)
	const n = 100
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := st.Update(func(s *State) error {
				id, _ := NewID()
				s.Pairings = append(s.Pairings, Pairing{
					ID: id, Kind: KindPair, Slot: SlotA, Rendezvous: "r",
					PartnerPublicKey: pubKey(t), PairSecret: PairSecret{1},
					ForwarderPort: s.NextForwarderPort(0, 0), Status: StatusActive,
					Hold: NewHold(time.Now()),
				})
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := len(st.Get().Pairings); got != n {
		t.Fatalf("%d pairings in memory", got)
	}
	if got := len(mustOpen(t, dir).Get().Pairings); got != n {
		t.Fatalf("%d pairings on disk", got)
	}
}

func TestUnknownFieldsRejected(t *testing.T) {
	dir := t.TempDir()
	st := mustOpen(t, dir)
	raw, _ := os.ReadFile(st.Path())
	bad := strings.Replace(string(raw), `"display_name"`, `"surprise": 1, "display_name"`, 1)
	os.WriteFile(st.Path(), []byte(bad), 0o600)
	if _, err := Open(dir, Options{}); err == nil || !strings.Contains(err.Error(), "surprise") {
		t.Fatalf("err %v", err)
	}
}

func TestDamagedFilesRejected(t *testing.T) {
	for name, content := range map[string]string{
		"not json":       "hello",
		"no version":     `{"private_key":"x"}`,
		"zero version":   `{"schema_version":0}`,
		"string version": `{"schema_version":"1"}`,
	} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, FileName), []byte(content), 0o600)
		if _, err := Open(dir, Options{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, FileName), []byte(`{"private_key":"x"}`), 0o600)
	_, err := Open(dir, Options{})
	if err == nil || err.Error() != "state.json is damaged: no schema_version" {
		t.Errorf("err %v", err)
	}
}

func TestNewerSchemaRefused(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, FileName), []byte(`{"schema_version":11}`), 0o600)
	_, err := Open(dir, Options{})
	want := "state.json was written by a newer bwf (schema 11); this bwf supports up to schema 10"
	if err == nil || err.Error() != want {
		t.Fatalf("err %v", err)
	}
}

// withFakeSchema11 pretends the current schema is 11, with an injected
// v10 -> v11 migration after the real ones that renames old_name to
// display_name in the "old" document, mimicking a real field rename.
func withFakeSchema11(t *testing.T) {
	t.Helper()
	oldM, oldC := migrations, currentSchema
	currentSchema = 11
	migrations = append(slices.Clone(oldM), func(doc map[string]json.RawMessage) error {
		doc["display_name"] = doc["old_name"]
		delete(doc, "old_name")
		return nil
	})
	t.Cleanup(func() { migrations, currentSchema = oldM, oldC })
}

func TestMigration(t *testing.T) {
	// Build a "synthetic old" document: a valid v10 file using an old field name.
	dir := t.TempDir()
	st := mustOpen(t, dir)
	var doc map[string]json.RawMessage
	raw, _ := os.ReadFile(st.Path())
	json.Unmarshal(raw, &doc)
	doc["old_name"] = json.RawMessage(`"Migrated Box"`)
	delete(doc, "display_name")
	old, _ := json.Marshal(doc)
	os.WriteFile(st.Path(), old, 0o600)

	withFakeSchema11(t)
	st = mustOpen(t, dir)
	if st.Get().DisplayName != "Migrated Box" {
		t.Errorf("name %q", st.Get().DisplayName)
	}
	bak, err := os.ReadFile(filepath.Join(dir, "state.json.v10.bak"))
	if err != nil || string(bak) != string(old) {
		t.Errorf("backup missing or wrong: %v", err)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(filepath.Join(dir, "state.json.v10.bak")); fi.Mode().Perm() != 0o600 {
			t.Error("backup mode")
		}
	}
	saved, _ := os.ReadFile(st.Path())
	if !strings.Contains(string(saved), `"schema_version": 11`) {
		t.Error("not saved as v11")
	}
	// Reopening needs no migration and keeps the backup untouched.
	mustOpen(t, dir)
	bak2, _ := os.ReadFile(filepath.Join(dir, "state.json.v10.bak"))
	if string(bak2) != string(old) {
		t.Error("backup overwritten")
	}
}

func TestMigrationFailureLeavesFile(t *testing.T) {
	dir := t.TempDir()
	st := mustOpen(t, dir)
	before, _ := os.ReadFile(st.Path())
	withFakeSchema11(t)
	migrations[len(migrations)-1] = func(map[string]json.RawMessage) error { return errors.New("nope") }
	if _, err := Open(dir, Options{}); err == nil {
		t.Fatal("expected error")
	}
	after, _ := os.ReadFile(st.Path())
	if string(before) != string(after) {
		t.Error("file modified by failed migration")
	}
}

func TestValidateTable(t *testing.T) {
	base := func(t *testing.T) *State {
		s, err := newDefaultState("")
		if err != nil {
			t.Fatal(err)
		}
		populate(t, s)
		return s
	}
	if err := base(t).Validate(); err != nil {
		t.Fatalf("base invalid: %v", err)
	}
	cases := map[string]func(*State){
		"zero key":           func(s *State) { s.PrivateKey = tunnel.PrivateKey{} },
		"empty name":         func(s *State) { s.DisplayName = "" },
		"bad bind":           func(s *State) { s.Settings.ForwarderBind = "localhost" },
		"bad manual":         func(s *State) { s.Settings.ManualEndpoint = "nohostport" },
		"bad id":             func(s *State) { s.Pairings[0].ID = "XYZ" },
		"bad slot":           func(s *State) { s.Pairings[0].Slot = "c" },
		"bad kind":           func(s *State) { s.Pairings[0].Kind = "x" },
		"bad status":         func(s *State) { s.Pairings[0].Status = "unpaired" },
		"zero partner":       func(s *State) { s.Pairings[0].PartnerPublicKey = tunnel.PublicKey{} },
		"own key":            func(s *State) { s.Pairings[0].PartnerPublicKey = s.PrivateKey.PublicKey() },
		"zero pair sec":      func(s *State) { s.Pairings[0].PairSecret = PairSecret{} },
		"zero port":          func(s *State) { s.Pairings[0].ForwarderPort = 0 },
		"zero setup sec":     func(s *State) { s.Pairings[0].Setup.InviteSecret = InviteSecret{} },
		"zero invite sec":    func(s *State) { s.PendingInvites[0].InviteSecret = InviteSecret{} },
		"zero share":         func(s *State) { s.PendingInvites[0].SecretShare = SecretShare{} },
		"negative threshold": func(s *State) { s.Settings.Alerts.UnreachableAfter = -time.Second },
		"fractional seconds": func(s *State) { s.Settings.Alerts.SnapshotMaxAge = 1500 * time.Millisecond },
		"quota over 100":     func(s *State) { s.Settings.Alerts.QuotaPercent = 101 },
		"outbox bad state":   func(s *State) { s.AlertOutbox[0].State = "maybe" },
		"outbox bad id":      func(s *State) { s.AlertOutbox[0].ID = "x" },
		"outbox bad dest":    func(s *State) { s.AlertOutbox[0].Pending = []string{"pager"} },
		"outbox too long": func(s *State) {
			for len(s.AlertOutbox) <= MaxAlertOutbox {
				s.AlertOutbox = append(s.AlertOutbox, s.AlertOutbox[0])
			}
		},
		"dup active alert": func(s *State) {
			h := &s.Pairings[0].Health
			h.ActiveAlerts = append(h.ActiveAlerts, h.ActiveAlerts[0])
		},
		"dangling replace": func(s *State) {
			s.PendingInvites[0].ReplacesPairingID = strings.Repeat("0", 32)
		},
		"dup id": func(s *State) {
			s.Pairings = append(s.Pairings, s.Pairings[0])
		},
		"dup key/port/alias": func(s *State) {
			p := s.Pairings[0]
			p.ID = strings.Repeat("a", 32)
			s.Pairings = append(s.Pairings, p)
		},
		"dup port": func(s *State) {
			p := s.Pairings[0]
			p.ID, p.PartnerPublicKey, p.Alias = strings.Repeat("a", 32), pubKey(t), "other"
			s.Pairings = append(s.Pairings, p)
		},
		"dup alias": func(s *State) {
			p := s.Pairings[0]
			p.ID, p.PartnerPublicKey, p.ForwarderPort = strings.Repeat("a", 32), pubKey(t), 9999
			s.Pairings = append(s.Pairings, p)
		},
	}
	for name, mutate := range cases {
		s := base(t)
		mutate(s)
		if err := s.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestNextForwarderPort(t *testing.T) {
	s := &State{}
	if got := s.NextForwarderPort(0, 0); got != DefaultForwarderFirstPort {
		t.Fatalf("empty: %d", got)
	}
	s.Pairings = []Pairing{{ForwarderPort: 8431}, {ForwarderPort: 8433}}
	if got := s.NextForwarderPort(0, 0); got != 8432 {
		t.Fatalf("gap: %d", got)
	}
	// The base (contracts §23.6.2): the smallest free port at or above it.
	if got := s.NextForwarderPort(8433, 0); got != 8434 {
		t.Fatalf("base 8433: %d", got)
	}
	if got := s.NextForwarderPort(9000, 0); got != 9000 {
		t.Fatalf("base 9000: %d", got)
	}
	// The web UI's port is skipped, whatever its address.
	if got := s.NextForwarderPort(0, 8432); got != 8434 {
		t.Fatalf("skip 8432: %d", got)
	}
	if got := s.NextForwarderPort(8420, 8420); got != 8421 {
		t.Fatalf("skip the base: %d", got)
	}
	// Exhaustion: every port from the base up to 65535 is taken.
	s.Pairings = []Pairing{{ForwarderPort: 65534}, {ForwarderPort: 65535}}
	if got := s.NextForwarderPort(65534, 0); got != 0 {
		t.Fatalf("exhausted: %d", got)
	}
	if got := s.NextForwarderPort(65533, 65533); got != 0 {
		t.Fatalf("exhausted with skip: %d", got)
	}
	if got := s.NextForwarderPort(65533, 0); got != 65533 {
		t.Fatalf("last free: %d", got)
	}
}
