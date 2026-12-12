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
	closeStores, err := r.openStores()
	if err != nil {
		t.Fatalf("openStores: %v", err)
	}
	t.Cleanup(closeStores)

	if sqliteHasTable(t, durable, "past_sessions_fts") {
		t.Fatalf("durable index %q contains a session-search FTS table", durable)
	}
	if !sqliteHasTable(t, r.pastSearchDB, "past_sessions_fts") {
		t.Fatalf("session-search mirror %q has no FTS table", r.pastSearchDB)
	}
	if r.pastSearchDB != mirror {
		t.Fatalf("resolved session-search path = %q, want %q", r.pastSearchDB, mirror)
	}

	holder, err := sql.Open("sqlite", "file:"+r.pastSearchDB+"?_pragma=busy_timeout(0)&_txlock=immediate")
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
		t.Fatalf("archive Set while session search held %q: %v", r.pastSearchDB, err)
	}
	overview := settingsHubOverview(hubcore.WebConfig{PastIndexPath: r.pastSearchDB, Past: r.past})
	if overview == nil || overview.PastIndex == nil ||
		overview.PastIndex.Path != tildeHome(mirror) || overview.PastIndex.Size == "" {
		t.Fatalf("settings past index = %+v, want path %q with a size", overview, tildeHome(mirror))
	}
	decisions, err := r.archive.Decisions()
	if err != nil {
		t.Fatalf("archive Decisions while session search held %q: %v", r.pastSearchDB, err)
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
