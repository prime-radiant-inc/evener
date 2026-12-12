package hub

import (
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// The session-search writer must not share a database with the archive store:
// a full FTS rebuild holds an immediate write transaction for longer than the
// archive's busy timeout.
func TestOpenStoresIsolatesSessionSearchMirror(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// The durable file sits at the name a path-derived directory would reserve.
	durable := filepath.Join(root, "session-search")
	if err := os.WriteFile(durable, nil, 0o600); err != nil {
		t.Fatalf("create durable index: %v", err)
	}
	if err := os.Chmod(durable, 0o644); err != nil {
		t.Fatal(err)
	}
	mirror := durable + ".session-search.db"
	r := &hubRuntime{
		cfg: Config{
			RunDir:      filepath.Join(root, "run"),
			StateGlob:   filepath.Join(root, "states", "*"),
			PastIndexDB: durable,
		},
		hubStateRoot: filepath.Join(root, "hub"),
		stderr:       io.Discard,
		deps: mainDeps{
			newToken:      func() (string, error) { return "hub-token", nil },
			loadAuthToken: func(string) (string, error) { return "auth-token", nil },
		},
	}
	r.cfg.HubStateRoot = r.hubStateRoot
	closeStores, err := r.openStores()
	if err != nil {
		t.Fatalf("openStores: %v", err)
	}
	t.Cleanup(closeStores)

	info, err := os.Stat(durable)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("existing durable index mode = %#o, want 0600", mode)
	}
	if sqliteHasTable(t, durable, "past_sessions_fts") {
		t.Fatalf("durable index %q contains a session-search FTS table", durable)
	}
	searchDB := sessionSearchDBPath(r.pastIndexDB)
	if !sqliteHasTable(t, searchDB, "past_sessions_fts") {
		t.Fatalf("session-search mirror %q has no FTS table", searchDB)
	}
	if searchDB != mirror {
		t.Fatalf("resolved session-search path = %q, want %q", searchDB, mirror)
	}

	holder, err := sql.Open("sqlite", "file:"+searchDB+"?_pragma=busy_timeout(0)&_txlock=immediate")
	if err != nil {
		t.Fatalf("open session-search lock holder: %v", err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	tx, err := holder.Begin()
	if err != nil {
		t.Fatalf("begin session-search writer transaction: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if _, err := tx.Exec(`UPDATE past_sessions_fts_state SET seq = seq + 1`); err != nil {
		t.Fatalf("hold session-search write lock: %v", err)
	}

	key := hubcore.ArchiveKey{Kind: "session", ID: "during-rebuild"}
	if err := r.archive.Set("", key.Kind, key.ID, true, time.Unix(1, 0)); err != nil {
		t.Fatalf("archive Set while session search held %q: %v", searchDB, err)
	}
	web, closeWeb := r.buildWeb(nil, "test-host")
	t.Cleanup(closeWeb)
	overview := settingsHubOverview(web.cfg)
	if overview == nil || overview.PastIndex == nil ||
		overview.PastIndex.Path != tildeHome(mirror) || overview.PastIndex.Size == "" {
		t.Fatalf("settings past index = %+v, want path %q with a size", overview, tildeHome(mirror))
	}
	decisions, err := r.archive.Decisions()
	if err != nil {
		t.Fatalf("archive Decisions while session search held %q: %v", searchDB, err)
	}
	if !decisions[key] {
		t.Fatalf("archive decision %+v = false, want true", key)
	}
}

func sqliteHasTable(t *testing.T, dbPath, table string) bool {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open %s: %v", dbPath, err)
	}
	defer func() { _ = db.Close() }()
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&count); err != nil {
		t.Fatalf("read tables from %s: %v", dbPath, err)
	}
	return count > 0
}
