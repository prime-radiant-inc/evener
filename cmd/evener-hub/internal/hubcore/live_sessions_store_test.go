package hubcore

import (
	"os"
	"reflect"
	"sort"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
)

func TestLiveSessionsStoreRoundtripsThroughReopen(t *testing.T) {
	fs := afero.NewMemMapFs()
	first, second := hubtest.SessionID(t), hubtest.SessionID(t)
	store := newLiveSessionsStoreFS(fs, "/state")
	rows := []LiveSessionRow{{SessionID: second, PID: 42}, {SessionID: first, PID: 7}}
	if err := store.Replace(rows); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	reopened := newLiveSessionsStoreFS(fs, "/state")
	got, err := reopened.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot after reopen: %v", err)
	}
	want := []LiveSessionRow{{SessionID: first, PID: 7}, {SessionID: second, PID: 42}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Snapshot rows = %+v, want %+v", got, want)
	}
}

func TestLiveSessionsStoreSnapshotWithoutStateFileIsEmpty(t *testing.T) {
	store := newLiveSessionsStoreFS(afero.NewMemMapFs(), "/state")
	rows, err := store.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot with no state file: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("Snapshot with no state file = %+v, want none", rows)
	}
}

// A reopened store starts with no recorded baseline of its own, so its first
// Replace — even of an empty roster — must persist: skipping it as a no-op
// would leave the previous hub instance's rows on disk, and a later boot
// would resume sessions the intervening hub watched stay dead.
func TestLiveSessionsStoreReopenPersistsAnEmptyRoster(t *testing.T) {
	fs := afero.NewMemMapFs()
	session := hubtest.SessionID(t)
	first := newLiveSessionsStoreFS(fs, "/state")
	if err := first.Replace([]LiveSessionRow{{SessionID: session, PID: 42}}); err != nil {
		t.Fatalf("seed the store: %v", err)
	}

	reopened := newLiveSessionsStoreFS(fs, "/state")
	if err := reopened.Replace(nil); err != nil {
		t.Fatalf("Replace an empty roster: %v", err)
	}
	rows, err := reopened.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot after the empty replace: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("rows after persisting an empty roster = %+v, want the stale snapshot gone", rows)
	}
}

func TestLiveSessionsStoreSnapshotRefusesUnreadableState(t *testing.T) {
	fs := afero.NewMemMapFs()
	store := newLiveSessionsStoreFS(fs, "/state")
	cases := []struct {
		name string
		body string
	}{
		{"corrupt json", "{not json"},
		{"unsupported version", `{"version":2,"rows":[]}`},
	}
	for _, tc := range cases {
		if err := fs.MkdirAll("/state/live-sessions", 0o700); err != nil {
			t.Fatal(err)
		}
		if err := afero.WriteFile(fs, liveSessionsStatePath("/state"), []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		rows, err := store.Snapshot()
		if err == nil {
			t.Errorf("%s: Snapshot error = nil, want a refusal", tc.name)
		}
		if len(rows) != 0 {
			t.Errorf("%s: Snapshot rows = %+v alongside an error, want none", tc.name, rows)
		}
	}
}

func TestLiveSessionsStoreEmptyStateRootWritesNothing(t *testing.T) {
	fs := afero.NewMemMapFs()
	store := newLiveSessionsStoreFS(fs, "")
	if rows, err := store.Snapshot(); err != nil || len(rows) != 0 {
		t.Fatalf("Snapshot on an empty state root = (%+v, %v), want none and no error", rows, err)
	}
	if err := store.Replace([]LiveSessionRow{{SessionID: hubtest.SessionID(t), PID: 5}}); err != nil {
		t.Fatalf("Replace on an empty state root: %v", err)
	}
	if _, err := fs.Stat("live-sessions/state.json"); !os.IsNotExist(err) {
		t.Fatalf("Replace on an empty state root wrote live-sessions/state.json (stat err %v)", err)
	}
}

func TestLiveSessionsStoreReplaceRejectsInvalidRows(t *testing.T) {
	fs := afero.NewMemMapFs()
	store := newLiveSessionsStoreFS(fs, "/state")
	valid := hubtest.SessionID(t)
	if err := store.Replace([]LiveSessionRow{{SessionID: valid, PID: 1}}); err != nil {
		t.Fatalf("seed Replace: %v", err)
	}
	cases := []struct {
		name string
		rows []LiveSessionRow
	}{
		{"empty session ID", []LiveSessionRow{{SessionID: "", PID: 2}}},
		{"invalid session ID", []LiveSessionRow{{SessionID: "not an id", PID: 2}}},
		{"zero PID", []LiveSessionRow{{SessionID: valid, PID: 0}}},
		{"duplicate session", []LiveSessionRow{{SessionID: valid, PID: 2}, {SessionID: valid, PID: 3}}},
	}
	for _, tc := range cases {
		if err := store.Replace(tc.rows); err == nil {
			t.Errorf("%s: Replace accepted %+v", tc.name, tc.rows)
		}
	}
	got, err := store.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot after refusals: %v", err)
	}
	want := []LiveSessionRow{{SessionID: valid, PID: 1}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Snapshot after refusals = %+v, want the seeded rows %+v", got, want)
	}
}

func TestLiveSessionsStoreDiscardRemovesTheRecordedSet(t *testing.T) {
	fs := afero.NewMemMapFs()
	store := newLiveSessionsStoreFS(fs, "/state")
	if err := store.Replace([]LiveSessionRow{{SessionID: hubtest.SessionID(t), PID: 7}}); err != nil {
		t.Fatalf("seed Replace: %v", err)
	}
	if err := store.Discard(); err != nil {
		t.Fatalf("Discard: %v", err)
	}
	if rows, err := newLiveSessionsStoreFS(fs, "/state").Snapshot(); err != nil || len(rows) != 0 {
		t.Fatalf("Snapshot after Discard = (%+v, %v), want none and no error", rows, err)
	}
	if err := store.Discard(); err != nil {
		t.Fatalf("Discard with no state file: %v", err)
	}
}

// countCreateFs counts file-creating operations, so a test can prove a write
// was skipped without touching wall-clock time.
type countCreateFs struct {
	afero.Fs
	created int
}

func (c *countCreateFs) Create(name string) (afero.File, error) {
	c.created++
	return c.Fs.Create(name)
}

func (c *countCreateFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if flag&os.O_CREATE != 0 {
		c.created++
	}
	return c.Fs.OpenFile(name, flag, perm)
}

func TestLiveSessionsStoreReplaceSkipsIdenticalWrites(t *testing.T) {
	fs := &countCreateFs{Fs: afero.NewMemMapFs()}
	store := newLiveSessionsStoreFS(fs, "/state")
	rows := []LiveSessionRow{{SessionID: hubtest.SessionID(t), PID: 7}}
	if err := store.Replace(rows); err != nil {
		t.Fatalf("first Replace: %v", err)
	}
	if fs.created == 0 {
		t.Fatal("the first Replace wrote nothing")
	}
	first := fs.created
	if err := store.Replace(rows); err != nil {
		t.Fatalf("identical Replace: %v", err)
	}
	if fs.created != first {
		t.Fatalf("an identical Replace wrote again: %d -> %d create operations", first, fs.created)
	}
	if err := store.Replace([]LiveSessionRow{{SessionID: rows[0].SessionID, PID: 8}}); err != nil {
		t.Fatalf("changed Replace: %v", err)
	}
	if fs.created == first {
		t.Fatal("a changed Replace wrote nothing")
	}
}

func TestLiveSessionRowsDerivesLiveRowsFromListing(t *testing.T) {
	crashed, liveA, liveB := hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t)
	// One row per session, as the roster publishes: a live daemon for liveA,
	// one for liveB, a crashed row, and rows no live daemon stands behind.
	got := LiveSessionRows([]LiveEntry{
		{PID: 3, SessionID: crashed, Crashed: true},
		{PID: 4, SessionID: ""},
		{PID: 0, SessionID: hubtest.SessionID(t)},
		{PID: 2, SessionID: liveB},
		{PID: 1, SessionID: liveA},
	})
	want := []LiveSessionRow{{SessionID: liveA, PID: 1}, {SessionID: liveB, PID: 2}}
	sort.Slice(want, func(i, j int) bool { return want[i].SessionID < want[j].SessionID })
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LiveSessionRows = %+v, want %+v", got, want)
	}
}
