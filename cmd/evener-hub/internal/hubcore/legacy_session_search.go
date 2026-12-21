package hubcore

import (
	"context"
	"database/sql"
	"strings"
)

// Match only the two shipped FTS5 schemas and their baseline table. SQLite
// omits IF NOT EXISTS in sqlite_schema. Keep these independent of the live mirror.
const (
	legacySearchFTS = "CREATE VIRTUAL TABLE past_sessions_fts USING fts5(" +
		"id, name, original_prompt, working_dir, state_dir UNINDEXED, sort_rank UNINDEXED"
	legacySearchState = "CREATE TABLE past_sessions_fts_state(owner INTEGER NOT NULL, seq INTEGER NOT NULL)"
)

// CleanupLegacySessionSearch runs after the identity store opens the durable
// index. A deferred transaction keeps the ordinary startup check read-only and
// makes the schema check and DROP atomic with respect to other writers.
func CleanupLegacySessionSearch(dbPath string) error {
	db, err := sql.Open("sqlite", sqliteDSN(dbPath))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, "PRAGMA busy_timeout = 0"); err != nil {
		return err
	}
	compact, err := runTx(db, func(tx *sql.Tx) (bool, error) {
		fts, state, err := legacySearchSchema(ctx, tx)
		if err != nil || state != "" && state != legacySearchState {
			return false, err
		}
		switch fts {
		case "":
			return state != "", nil
		case legacySearchFTS + ")", legacySearchFTS + ", tokenize='trigram remove_diacritics 1')":
		default:
			return false, nil
		}
		// Early mirrors had no baseline table. Keep one until VACUUM succeeds
		// so a crash or a full disk cannot strand the freed pages.
		if state == "" {
			if _, err := tx.ExecContext(ctx, legacySearchState); err != nil {
				return false, err
			}
		}
		_, err = tx.ExecContext(ctx, "DROP TABLE past_sessions_fts")
		return true, err
	})
	if err != nil || !compact {
		return err
	}
	if _, err := db.ExecContext(ctx, "VACUUM"); err != nil {
		return err
	}
	// VACUUM runs outside a transaction. Recheck ownership before dropping
	// the retry signal in case another writer replaced either table.
	_, err = runTx(db, func(tx *sql.Tx) (bool, error) {
		fts, state, err := legacySearchSchema(ctx, tx)
		if err != nil || fts != "" || state != legacySearchState {
			return false, err
		}
		_, err = tx.ExecContext(ctx, "DROP TABLE past_sessions_fts_state")
		return true, err
	})
	return err
}

func legacySearchSchema(ctx context.Context, tx *sql.Tx) (string, string, error) {
	var fts, state string
	err := tx.QueryRowContext(ctx, `SELECT
		coalesce((SELECT sql FROM sqlite_schema WHERE name='past_sessions_fts' COLLATE NOCASE), ''),
		coalesce((SELECT sql FROM sqlite_schema WHERE name='past_sessions_fts_state' COLLATE NOCASE), '')`).Scan(&fts, &state)
	if err != nil || fts == "" && state == "" {
		return "", "", err
	}
	spacing := strings.NewReplacer("( ", "(", " )", ")")
	normalize := func(ddl string) string {
		return spacing.Replace(strings.Join(strings.Fields(ddl), " "))
	}
	return normalize(fts), normalize(state), nil
}
