package hubcore

import (
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/afero"
)

// sqliteBusyTimeoutMS bounds both a writer's wait for a lock and the entire
// lock retry budget in HubIdentityStore.connect.
const sqliteBusyTimeoutMS = 5000

// SQLite gives new WAL and shared-memory files the database's mode, so making
// the database owner-only before the first connection keeps every file of it
// owner-only from the first byte written. An existing database is tightened
// too: a configured index can live outside the private state root. A mode that
// cannot be changed leaves the database usable as it is.
func prepareSQLiteIndex(path string) error {
	return prepareSQLiteIndexFS(afero.NewOsFs(), path)
}

func prepareSQLiteIndexFS(fs afero.Fs, path string) error {
	if err := fs.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := fs.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	_ = fs.Chmod(path, 0o600)
	return nil
}

// openSQLiteDB opens the database at path with dsn after preparing it
// owner-only.
func openSQLiteDB(path, dsn string) (*sql.DB, error) {
	if err := prepareSQLiteIndex(path); err != nil {
		return nil, err
	}
	return sql.Open("sqlite", dsn)
}

// sqliteURIPathEscaper escapes the characters SQLite's URI parser would
// otherwise treat as query/fragment delimiters (or as the start of a %XX
// escape). SQLite percent-decodes the path portion of a file: URI, so this
// round-trips exactly; without it a path containing "#" or "?" — which Go's
// t.TempDir() produces for fuzz seeds — silently opens a truncated path.
var sqliteURIPathEscaper = strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23")

// sqliteDSN sets the same connection policy for the durable index and both
// search databases. WAL persists in the file and lets readers coexist with a
// writer. The lock timeout and synchronous level apply per connection.
//
// synchronous=NORMAL is what keeps a store write from fsyncing the write-ahead
// log: SQLite's default is FULL, and entering WAL does not change it. Under WAL,
// NORMAL still fsyncs at checkpoints and cannot corrupt the database, but a
// power cut or OS crash may lose the last few seconds of commits. That is the
// deliberate trade for this database — it holds navigation state (archives,
// favorites, pins, seen markers), not anything a user was told was durably
// acknowledged. An application crash loses nothing: bytes already handed to the
// kernel survive the process dying.
func sqliteDSN(dbPath string) string {
	return sqliteDSNWithSynchronous(dbPath, "NORMAL")
}

// sqliteDSNWithSynchronous builds the shared DSN at the given synchronous
// level. Callers that must keep FULL (durable custody that has to survive a
// power cut) pass it here rather than appending a second synchronous pragma to
// sqliteDSN: the driver reorders _pragma entries itself — busy_timeout first,
// then lexicographically — so two synchronous entries resolve to whichever
// sorts last ("full" before "normal"), not to whichever the DSN lists last.
func sqliteDSNWithSynchronous(dbPath, level string) string {
	return "file:" + sqliteURIPathEscaper.Replace(dbPath) +
		"?_pragma=busy_timeout(" + strconv.Itoa(sqliteBusyTimeoutMS) + ")&_pragma=journal_mode(WAL)&_pragma=synchronous(" + level + ")"
}

// sqliteDSNImmediate is sqliteDSN with an IMMEDIATE transaction lock. The FTS
// writer reads (row count, baseline token) before its first write; under the
// default deferred begin a concurrent FTS commit in that window invalidates
// the read snapshot and the write upgrade fails with SQLITE_BUSY_SNAPSHOT,
// which busy_timeout does not cover. Taking the write lock up front avoids it.
func sqliteDSNImmediate(dbPath string) string {
	return sqliteDSN(dbPath) + "&_txlock=immediate"
}

// sqliteDSNFullImmediate is sqliteDSNImmediate at synchronous=FULL. The voice
// journal persists custody of spoken input, so its commits keep the per-commit
// fsync the index.db stores gave up.
func sqliteDSNFullImmediate(dbPath string) string {
	return sqliteDSNWithSynchronous(dbPath, "FULL") + "&_txlock=immediate"
}
