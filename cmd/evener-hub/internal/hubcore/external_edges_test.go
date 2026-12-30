package hubcore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

var errExternalEdge = errors.New("external edge")

type edgeRows struct {
	stage string
	done  bool
}

func (r *edgeRows) Columns() []string {
	if r.stage == "scan" {
		return []string{"id", "extra"}
	}
	return []string{"id"}
}
func (*edgeRows) Close() error { return nil }
func (r *edgeRows) Next(dest []driver.Value) error {
	if r.stage == "rows" {
		return errExternalEdge
	}
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = "missing"
	if r.stage == "scan" {
		dest[1] = "extra"
	}
	return nil
}

func edgeHooks(stage string) testSQLHooks {
	switch stage {
	case "exec":
		return testSQLHooks{exec: func(driver.Conn, context.Context, string, []driver.NamedValue) (driver.Result, error) {
			return nil, errExternalEdge
		}}
	case "tx-exec":
		return testSQLHooks{exec: func(conn driver.Conn, ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
			if query == `DELETE FROM past_sessions_fts` {
				return nil, errExternalEdge
			}
			return testSQLExecContext(ctx, conn, query, args)
		}}
	case "begin":
		return testSQLHooks{beginBefore: func() error { return errExternalEdge }}
	case "prepare":
		return testSQLHooks{prepare: func(string) error { return errExternalEdge }}
	case "stmt-exec":
		return testSQLHooks{stmtExec: func() error { return errExternalEdge }}
	case "last-insert-id":
		return testSQLHooks{lastInsertID: func(driver.Result) (int64, error) { return 0, errExternalEdge }}
	case "commit":
		return testSQLHooks{commitBefore: func() error { return errExternalEdge }}
	case "close":
		return testSQLHooks{closeBefore: func() error { return errExternalEdge }}
	case "query":
		return testSQLHooks{query: func(driver.Conn, context.Context, string, []driver.NamedValue) (driver.Rows, error) {
			return nil, errExternalEdge
		}}
	case "scan", "rows":
		return testSQLHooks{query: func(driver.Conn, context.Context, string, []driver.NamedValue) (driver.Rows, error) {
			return &edgeRows{stage: stage}, nil
		}}
	}
	return testSQLHooks{}
}

// edgeOpen returns an openDB hook for one injected SQL failure stage. The open
// stage fails the store's open hook itself; every other stage wraps the real
// SQLite driver through the shared test driver.
func edgeOpen(stage string) func(string, string) (*sql.DB, error) {
	if stage == "open" {
		return func(string, string) (*sql.DB, error) { return nil, errExternalEdge }
	}
	name := "hubcore-edge-" + stage
	registerTestSQLDriver(name, edgeHooks(stage))
	return func(_, dsn string) (*sql.DB, error) {
		return sql.Open(name, dsn)
	}
}

func TestPersistenceExternalErrors(t *testing.T) {
	if got, err := NewArchiveStore("missing").SetFs(afero.NewMemMapFs()).Decisions(); err != nil || len(got) != 0 {
		t.Fatalf("missing archive: %v, %v", got, err)
	}
	if got, err := NewFavoriteStore("missing").SetFs(afero.NewMemMapFs()).Favorites(); err != nil || len(got) != 0 {
		t.Fatalf("missing favorite: %v, %v", got, err)
	}

	for _, stage := range []string{"open", "exec"} {
		a := closeOnCleanup(t, NewArchiveStore(filepath.Join(t.TempDir(), "index.db")))
		a.openDB = edgeOpen(stage)
		if err := a.openOnly(); !errors.Is(err, errExternalEdge) {
			t.Fatalf("archive %s: %v", stage, err)
		}
		f := closeOnCleanup(t, NewFavoriteStore(filepath.Join(t.TempDir(), "index.db")))
		f.openDB = edgeOpen(stage)
		if err := f.openOnly(); !errors.Is(err, errExternalEdge) {
			t.Fatalf("favorite %s: %v", stage, err)
		}
	}

	for _, stage := range []string{"rows"} {
		dbPath := filepath.Join(t.TempDir(), "index.db")
		if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		a := closeOnCleanup(t, NewArchiveStore(dbPath))
		a.openDB = edgeOpen(stage)
		if _, err := a.Decisions(); !errors.Is(err, errExternalEdge) {
			t.Fatalf("archive rows: %v", err)
		}
		f := closeOnCleanup(t, NewFavoriteStore(dbPath))
		f.openDB = edgeOpen(stage)
		if _, err := f.Favorites(); !errors.Is(err, errExternalEdge) {
			t.Fatalf("favorite rows: %v", err)
		}
	}
}

func (s *ArchiveStore) openOnly() error {
	db, err := s.open()
	if db != nil {
		_ = db.Close()
	}
	return err
}

func (s *FavoriteStore) openOnly() error {
	db, err := s.open()
	if db != nil {
		_ = db.Close()
	}
	return err
}

func TestPastIndexSQLLifecycleErrors(t *testing.T) {
	entry := NewPastEntryFromMeta(schema.SessionMeta{ID: "id"}, "")
	for _, stage := range []string{"open", "exec", "begin", "tx-exec", "prepare", "stmt-exec", "last-insert-id", "commit", "close"} {
		i := closeOnCleanup(t, NewPastIndexWithDB("", filepath.Join(t.TempDir(), "past.db")))
		i.openDB = edgeOpen(stage)
		if err := i.rebuildFTS(context.Background(), []PastEntry{entry}, map[string]string{"id": ""}); !errors.Is(err, errExternalEdge) {
			t.Fatalf("%s: %v", stage, err)
		}
	}

	for _, stage := range []string{"open", "query", "scan", "rows"} {
		i := closeOnCleanup(t, NewPastIndexWithDB("", filepath.Join(t.TempDir(), "past.db")))
		i.openDB = edgeOpen(stage)
		i.fts = true
		if got, ok := i.searchFTS("term"); ok || got != nil {
			t.Fatalf("%s: %#v, %v", stage, got, ok)
		}
	}
}

type edgeWatcher struct {
	addErr error
	events chan fsnotify.Event
	errors chan error
}

func (w *edgeWatcher) Add(string) error              { return w.addErr }
func (*edgeWatcher) Close() error                    { return nil }
func (w *edgeWatcher) Events() <-chan fsnotify.Event { return w.events }
func (w *edgeWatcher) Errors() <-chan error          { return w.errors }

type edgeTicker struct{ c <-chan time.Time }

func (t edgeTicker) C() <-chan time.Time { return t.c }
func (edgeTicker) Stop()                 {}

func TestRosterWatcherExternalEdges(t *testing.T) {
	r := NewRoster("", nil).SetFs(afero.NewMemMapFs())
	r.newWatcher = func() (rosterWatcher, error) { return nil, errExternalEdge }
	if err := r.Watch(context.Background()); !errors.Is(err, errExternalEdge) {
		t.Fatal(err)
	}

	w := &edgeWatcher{addErr: errExternalEdge, events: make(chan fsnotify.Event), errors: make(chan error)}
	r.newWatcher = func() (rosterWatcher, error) { return w, nil }
	if err := r.Watch(context.Background()); !errors.Is(err, errExternalEdge) {
		t.Fatal(err)
	}

	for _, send := range []func(*edgeWatcher){
		func(w *edgeWatcher) { close(w.events) },
		func(w *edgeWatcher) { w.events <- fsnotify.Event{}; close(w.events) },
	} {
		w = &edgeWatcher{events: make(chan fsnotify.Event, 2), errors: make(chan error, 1)}
		r = NewRoster("", nil).SetFs(afero.NewMemMapFs())
		r.newWatcher = func() (rosterWatcher, error) { return w, nil }
		send(w)
		if err := r.Watch(context.Background()); err != nil {
			t.Fatal(err)
		}
	}

	w = &edgeWatcher{events: make(chan fsnotify.Event), errors: make(chan error)}
	r = NewRoster("", nil).SetFs(afero.NewMemMapFs())
	r.newWatcher = func() (rosterWatcher, error) { return w, nil }
	go func() {
		w.errors <- nil
		w.errors <- errExternalEdge
		close(w.events)
	}()
	if err := r.Watch(context.Background()); err != nil {
		t.Fatal(err)
	}

	w = &edgeWatcher{events: make(chan fsnotify.Event), errors: make(chan error)}
	r = NewRoster("", nil).SetFs(afero.NewMemMapFs())
	r.newWatcher = func() (rosterWatcher, error) { return w, nil }
	tick := make(chan time.Time)
	r.newTicker = func(time.Duration) rosterTicker { return edgeTicker{tick} }
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		tick <- time.Now()
		cancel()
	}()
	if err := r.Watch(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestRemainingPureBranches(t *testing.T) {
	NewRoster("", nil).SetFs(afero.NewMemMapFs())
	NewRoster("\x00", nil).Refresh()
	NewPastIndex("").UpdateMeta("missing", schema.SessionMeta{})
	if compareOrderText("b", "B") <= 0 {
		t.Fatal("case-sensitive fallback")
	}

	projectDir := t.TempDir()
	project, err := identifier.ResolveProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	metas := []schema.SessionMeta{
		{ID: "02wMz5Txv1C3Hut0M8GCeB", ParentSessionID: "02wMz5Txv2enqVTitaig6F", EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p"}},
		{ID: "02wMz5Txv2enqVTitaig6F", ForkLabel: "b", EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p"}, UpdatedAt: time.Unix(1, 0)},
		{ID: "02wMz5Txv2enqVTitaig6F", ForkLabel: "a", EnvInfo: schema.EnvironmentInfo{WorkingDir: "/p"}, UpdatedAt: time.Unix(2, 0)},
	}
	buildTreeAtResolved(metas, nil, nil, time.Now())
	if _, ok := BuildProjectTreeAt([]schema.SessionMeta{{ID: "02wMz5Txv1C3Hut0M8GCeB", EnvInfo: schema.EnvironmentInfo{WorkingDir: projectDir}}}, nil, nil, time.Now(), project.ID); !ok {
		t.Fatal("missing project")
	}
}
