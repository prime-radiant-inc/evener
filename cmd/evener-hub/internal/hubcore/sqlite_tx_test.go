package hubcore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/internal/testwait"
)

// sqliteConn is what database/sql uses of a real SQLite connection.
type sqliteConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.SessionResetter
	driver.Validator
}

// rollbackGate opens databases on the real SQLite driver and holds the one
// rollback a test causes until the test lets it go.
type rollbackGate struct {
	began chan struct{}
	letGo chan struct{}
	// conns counts the connections now open.
	conns atomic.Int64
}

func newRollbackGate() *rollbackGate {
	return &rollbackGate{began: make(chan struct{}), letGo: make(chan struct{})}
}

func (g *rollbackGate) openDB(driverName, dsn string) (*sql.DB, error) {
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(gatedConnector{gate: g, real: db.Driver(), dsn: dsn}), db.Close()
}

type gatedConnector struct {
	gate *rollbackGate
	real driver.Driver
	dsn  string
}

func (c gatedConnector) Driver() driver.Driver { return c.real }

func (c gatedConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.real.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	c.gate.conns.Add(1)
	return gatedConn{sqliteConn: conn.(sqliteConn), gate: c.gate}, nil
}

type gatedConn struct {
	sqliteConn
	gate *rollbackGate
}

func (c gatedConn) Close() error {
	defer c.gate.conns.Add(-1)
	return c.sqliteConn.Close()
}

func (c gatedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.sqliteConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return gatedTx{Tx: tx, gate: c.gate}, nil
}

type gatedTx struct {
	driver.Tx
	gate *rollbackGate
}

func (tx gatedTx) Rollback() error {
	close(tx.gate.began)
	<-tx.gate.letGo
	return tx.Tx.Rollback()
}

// endsDuringRollback runs end, which must cause the gate's rollback, and lets
// the rollback go once end has either returned or stopped to wait for it. It
// reports whether end returned first.
func endsDuringRollback(t *testing.T, gate *rollbackGate, end func()) bool {
	t.Helper()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		endStoreTx(end)
	}()
	early := false
	testwait.Until(t, "the transaction's owner to return or to wait for the rollback", func() bool {
		select {
		case <-returned:
			early = true
			return true
		case <-gate.began:
			return endStoreTxWaitsForALock()
		default:
			return false
		}
	})
	close(gate.letGo)
	<-returned
	return early
}

// endStoreTx calls end. Its name is what endStoreTxWaitsForALock looks for.
//
//go:noinline
func endStoreTx(end func()) { end() }

// endStoreTxWaitsForALock reports whether endStoreTx is waiting for a lock,
// which is how database/sql waits for a connection another goroutine uses.
func endStoreTxWaitsForALock() bool {
	// Stack cuts off what does not fit, and the goroutine sought may come last.
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	for ; n == len(buf); n = runtime.Stack(buf, true) {
		buf = make([]byte, 2*len(buf))
	}
	for block := range strings.SplitSeq(string(buf[:n]), "\n\n") {
		state, _, _ := strings.Cut(block, "\n")
		if strings.Contains(state, "[sync.") && strings.Contains(block, "endStoreTx(") {
			return true
		}
	}
	return false
}

// TestMirrorWriteWaitsForItsRollback pins what a hub's shutdown relies on: a
// mirror write whose lifetime ends returns with its connection closed, so the
// database has no connection and no write-ahead log left behind it.
//
// Not parallel: endsDuringRollback finds its goroutine by function name.
func TestMirrorWriteWaitsForItsRollback(t *testing.T) {
	idx, dbPath := oneSearchableSession(t)
	gate := newRollbackGate()
	idx.openDB = gate.openDB
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var err error
	early := endsDuringRollback(t, gate, func() {
		err = idx.writeFTSTx(ctx, func(*sql.Tx) error {
			cancel()
			// From here the rollback belongs to database/sql, not to the write.
			<-gate.began
			return ctx.Err()
		})
	})
	if early {
		t.Fatal("the write returned while its rollback still held the connection")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("writeFTSTx = %v, want the canceled lifetime", err)
	}
	if n := gate.conns.Load(); n != 0 {
		t.Fatalf("%d connections open after the write returned, want none", n)
	}
	if _, err := os.Stat(dbPath + "-wal"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stat write-ahead log after the write returned: %v, want no such file", err)
	}
}

// TestStoreTxWaitsForItsRollback covers the two ways a transaction ends once
// its context has: either returns only when closing the database closes the
// last connection.
//
// Not parallel: endsDuringRollback finds its goroutine by function name.
func TestStoreTxWaitsForItsRollback(t *testing.T) {
	for name, end := range map[string]func(*storeTx) error{
		"rollback": (*storeTx).Rollback,
		"commit":   (*storeTx).Commit,
	} {
		t.Run(name, func(t *testing.T) {
			gate := newRollbackGate()
			db, err := gate.openDB("sqlite", sqliteDSN(filepath.Join(t.TempDir(), "store.db")))
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			t.Cleanup(func() { _ = db.Close() })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tx, err := beginTx(ctx, db)
			if err != nil {
				t.Fatalf("beginTx: %v", err)
			}
			if _, err := tx.ExecContext(ctx, `CREATE TABLE kept (id INTEGER)`); err != nil {
				t.Fatalf("write in the transaction: %v", err)
			}
			cancel()
			<-gate.began

			var endErr error
			if endsDuringRollback(t, gate, func() { endErr = end(tx) }) {
				t.Fatal("the transaction ended while its rollback still held the connection")
			}
			if endErr == nil {
				t.Fatal("a transaction whose context ended reported success")
			}
			if err := db.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}
			if n := gate.conns.Load(); n != 0 {
				t.Fatalf("%d connections open after the database closed, want none", n)
			}
		})
	}
}
