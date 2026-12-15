package hubcore

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestCleanupLegacySessionSearchPreservesIndex(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "index.db")
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	// The first mirror had neither an explicit tokenizer nor a baseline table.
	fixture := strings.Join([]string{createArchiveTable, createFavoriteTable, createPinSectionTable,
		createSessionPinTable, createSessionSeenTable, createSessionSeenEpochTable, `
CREATE VIRTUAL TABLE IF NOT EXISTS past_sessions_fts USING fts5(
id,
name,
original_prompt,
working_dir,
state_dir UNINDEXED,
sort_rank UNINDEXED
);
INSERT INTO archive VALUES ('host', 'session', 's', 0, 1);
INSERT INTO favorite VALUES ('host', 'session', 's', 1, 2);
INSERT INTO pin_section VALUES ('p', 'Pinned', 'pinned', 3, 4);
INSERT INTO session_pin VALUES ('host', 's', 'p', 5);
INSERT INTO session_seen VALUES ('host', 's', 6, 1, 7);
INSERT INTO session_seen_epoch VALUES (1, 8);
CREATE TABLE unrelated(value TEXT);
INSERT INTO unrelated VALUES ('preserved');
PRAGMA user_version = 17`}, ";\n")
	if _, err := db.ExecContext(t.Context(), fixture); err != nil {
		t.Fatal(err)
	}
	if err := CleanupLegacySessionSearch(path); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`SELECT NOT EXISTS (SELECT 1 FROM sqlite_schema WHERE name GLOB 'past_sessions_fts*')`,
		`SELECT archived = 0 AND decided_at = 1 FROM archive WHERE source = 'host' AND id = 's'`,
		`SELECT favorited AND decided_at = 2 FROM favorite WHERE source = 'host' AND id = 's'`,
		`SELECT name = 'Pinned' AND assigned_at = 5 FROM session_pin JOIN pin_section ON section_id = id WHERE source = 'host' AND session_id = 's'`,
		`SELECT unread AND seen_through = 6 AND updated_at = 7 FROM session_seen WHERE source = 'host' AND session_id = 's'`,
		`SELECT epoch = 8 FROM session_seen_epoch`,
		`SELECT value = 'preserved' FROM unrelated`,
		`SELECT user_version = 17 FROM pragma_user_version`,
	} {
		var ok bool
		if err := db.QueryRowContext(t.Context(), query).Scan(&ok); err != nil || !ok {
			t.Errorf("%s: result = %t, err = %v", query, ok, err)
		}
	}
}

func TestCleanupLegacySessionSearchSkipsLookalikes(t *testing.T) {
	t.Parallel()
	for name, ddl := range map[string]string{
		"ordinary table":        `CREATE TABLE past_sessions_fts(original_prompt TEXT);` + createPastSessionsFTSState,
		"view over state":       createPastSessionsFTSState + `; CREATE VIEW PAST_SESSIONS_FTS AS SELECT * FROM past_sessions_fts_state`,
		"other FTS5":            `CREATE VIRTUAL TABLE past_sessions_fts USING fts5(original_prompt);` + createPastSessionsFTSState,
		"other state":           createPastSessionsFTS + `; CREATE TABLE past_sessions_fts_state(owner TEXT, seq INTEGER)`,
		"unrelated state alone": `CREATE TABLE past_sessions_fts_state(owner INTEGER NOT NULL, seq INTEGER NOT NULL, extra TEXT)`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "index.db")
			db, err := sql.Open("sqlite", sqliteDSN(path))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			if _, err := db.ExecContext(t.Context(), ddl); err != nil {
				t.Fatal(err)
			}
			var before, after int
			if err := db.QueryRowContext(t.Context(), `PRAGMA data_version`).Scan(&before); err != nil {
				t.Fatal(err)
			}
			if err := CleanupLegacySessionSearch(path); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRowContext(t.Context(), `PRAGMA data_version`).Scan(&after); err != nil || before != after {
				t.Fatalf("data_version %d -> %d, err = %v", before, after, err)
			}
		})
	}
}
