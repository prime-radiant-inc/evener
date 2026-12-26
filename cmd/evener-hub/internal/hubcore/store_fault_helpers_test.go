package hubcore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"
)

// Fault-injection seams shared by the store tests: a filesystem whose
// directory, stat and chmod calls fail on demand, and two wrappers around the
// real SQLite driver that fail chosen operations inside a transaction.

// failingFs fails Mkdir, MkdirAll and Chmod with the configured errors, and
// reports every Stat as missing unless statErr is set. The Mkdir seam is what
// the durable per-level directory creation drives; MkdirAll stays covered for
// callers that still create their own directory tree.
type failingFs struct {
	afero.Fs
	mkdirErr error
	statErr  error
}

func (f failingFs) Mkdir(string, os.FileMode) error    { return f.mkdirErr }
func (f failingFs) MkdirAll(string, os.FileMode) error { return f.mkdirErr }
func (f failingFs) Stat(string) (os.FileInfo, error) {
	if f.statErr != nil {
		return nil, f.statErr
	}
	return nil, os.ErrNotExist
}

// errInjectedFault is the non-retryable failure errorDriver injects.
var errInjectedFault = errors.New("injected non-retryable fault")

// lockedDriver wraps the real "sqlite" driver and injects a real SQLITE_BUSY
// error into specific operations inside transactions for a configurable
// number of calls, then delegates to the real driver. This exercises the
// retryable-error continue branches in every PinSectionStore method's retry
// loop.
//
// Failures are only injected AFTER a transaction begins, so the PRAGMA setup
// in openWithImmediateTransaction is not affected.

var (
	lockedDriverName    = "sqlite-locked-test"
	lockedBeginFailures atomic.Int64 // number of Begin calls to fail
	lockedTxExecFails   atomic.Int64 // number of Exec calls INSIDE a tx to fail
	lockedTxQueryFails  atomic.Int64 // number of Query calls INSIDE a tx to fail
	lockedTxCommitFails atomic.Int64 // number of Commit calls to fail
	lockedTxActive      atomic.Bool  // true while a tx is active on the conn
	lockedTxRollback    func()       // runs before a tx's rollback when set
	errInjectedLock     error        // the real driver error injected as the lock failure
)

func initLockedDriver() {
	registerTestSQLDriver(lockedDriverName, testSQLHooks{
		beginBefore: func() error {
			if n := lockedBeginFailures.Add(-1); n >= 0 {
				return errInjectedLock
			}
			lockedBeginFailures.Add(1)
			return nil
		},
		afterBegin: func() { lockedTxActive.Store(true) },
		exec: func(conn driver.Conn, ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
			if lockedTxActive.Load() {
				if n := lockedTxExecFails.Add(-1); n >= 0 {
					return nil, errInjectedLock
				}
				lockedTxExecFails.Add(1)
			}
			return testSQLExecContext(ctx, conn, query, args)
		},
		query: func(conn driver.Conn, ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
			if lockedTxActive.Load() {
				if n := lockedTxQueryFails.Add(-1); n >= 0 {
					return nil, errInjectedLock
				}
				lockedTxQueryFails.Add(1)
			}
			return testSQLQueryContext(ctx, conn, query, args)
		},
		commitBefore: func() error {
			lockedTxActive.Store(false)
			if n := lockedTxCommitFails.Add(-1); n >= 0 {
				return errInjectedLock
			}
			lockedTxCommitFails.Add(1)
			return nil
		},
		rollbackBefore: func() {
			lockedTxActive.Store(false)
			if lockedTxRollback != nil {
				lockedTxRollback()
			}
		},
	})
}

// setupLockedStore creates a PinSectionStore whose openDB uses the locked driver.
// The real SQLite DB is created first (with proper schema) so the locked driver
// can delegate to it after injecting failures.
func setupLockedStore(t *testing.T) *PinSectionStore {
	t.Helper()
	resetLockedCounters()
	t.Cleanup(resetLockedCounters)
	initLockedDriver()
	errInjectedLock = realBusyError(t)
	dbPath := filepath.Join(t.TempDir(), "index.db")
	seed := closeOnCleanup(t, NewPinSectionStore(dbPath))
	if _, _, err := seed.CreateOrReuseAndAssign("Seed", "", "seed-session", time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	store := closeOnCleanup(t, NewPinSectionStore(dbPath))
	store.openDB = func(_, dataSourceName string) (*sql.DB, error) {
		return sql.Open(lockedDriverName, dataSourceName)
	}
	return store
}

func resetLockedCounters() {
	lockedBeginFailures.Store(0)
	lockedTxExecFails.Store(0)
	lockedTxQueryFails.Store(0)
	lockedTxCommitFails.Store(0)
	lockedTxActive.Store(false)
}

// errorDriver wraps the real "sqlite" driver and injects non-retryable errors
// into specific operations inside transactions. Unlike the lockedDriver which
// injects "database is locked" (retryable), this driver injects "non-retryable
// test error" so the retry loop's isSQLiteRetryable check returns false and
// the error is returned directly.
//
// Failures are only injected AFTER a transaction begins, so the PRAGMA setup
// in openWithImmediateTransaction is not affected.

var (
	errorDriverName   = "sqlite-error-test"
	errorQueryTarget  atomic.Int64 // fail the Nth query inside a tx (1-indexed, 0 = never)
	errorQueryCount   atomic.Int64 // count of queries inside current tx
	errorExecTarget   atomic.Int64 // fail the Nth exec inside a tx (1-indexed, 0 = never)
	errorExecCount    atomic.Int64 // count of execs inside current tx
	errorResultTarget atomic.Int64 // fail the Nth RowsAffected call (1-indexed, 0 = never)
	errorResultCount  atomic.Int64 // count of RowsAffected calls
	errorTxActive     atomic.Bool  // true while a tx is active on the conn
)

func initErrorDriver() {
	registerTestSQLDriver(errorDriverName, testSQLHooks{
		afterBegin: func() {
			errorTxActive.Store(true)
			errorQueryCount.Store(0)
			errorExecCount.Store(0)
			errorResultCount.Store(0)
		},
		exec: func(conn driver.Conn, ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
			if errorTxActive.Load() {
				n := errorExecCount.Add(1)
				if target := errorExecTarget.Load(); n == target {
					return nil, errInjectedFault
				}
			}
			return testSQLExecContext(ctx, conn, query, args)
		},
		query: func(conn driver.Conn, ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
			if errorTxActive.Load() {
				n := errorQueryCount.Add(1)
				if target := errorQueryTarget.Load(); n == target {
					return nil, errInjectedFault
				}
			}
			return testSQLQueryContext(ctx, conn, query, args)
		},
		commitBefore: func() error {
			errorTxActive.Store(false)
			return nil
		},
		rollbackBefore: func() { errorTxActive.Store(false) },
		rowsAffected: func(result driver.Result) (int64, error) {
			n := errorResultCount.Add(1)
			if target := errorResultTarget.Load(); n == target {
				return 0, errInjectedFault
			}
			return result.RowsAffected()
		},
	})
}

// setupErrorStore creates a PinSectionStore whose openDB uses the error driver.
// The real SQLite DB is created first (with proper schema) so the error driver
// can delegate to it after injecting failures.
func setupErrorStore(t *testing.T) *PinSectionStore {
	t.Helper()
	initErrorDriver()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	seed := closeOnCleanup(t, NewPinSectionStore(dbPath))
	if _, _, err := seed.CreateOrReuseAndAssign("Seed", "", "seed-session", time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	store := closeOnCleanup(t, NewPinSectionStore(dbPath))
	store.openDB = func(_, dataSourceName string) (*sql.DB, error) {
		return sql.Open(errorDriverName, dataSourceName)
	}
	return store
}

func resetErrorCounters() {
	errorQueryTarget.Store(0)
	errorQueryCount.Store(0)
	errorExecTarget.Store(0)
	errorExecCount.Store(0)
	errorResultTarget.Store(0)
	errorResultCount.Store(0)
	errorTxActive.Store(false)
}
