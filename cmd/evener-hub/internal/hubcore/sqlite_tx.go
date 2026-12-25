package hubcore

import (
	"context"
	"database/sql"
)

// storeTx is a transaction whose Commit and Rollback return only once its
// connection is back in the pool. When a transaction's context ends,
// database/sql rolls it back on a goroutine of its own: Rollback then returns
// at once, and DB.Close passes over the connection still in use, so the
// connection and its -wal file outlive the closed database.
type storeTx struct {
	*sql.Tx
	conn *sql.Conn
}

// beginTx starts a storeTx on db. Every transaction whose context can end
// starts here.
func beginTx(ctx context.Context, db *sql.DB) (*storeTx, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &storeTx{Tx: tx, conn: conn}, nil
}

// Commit commits the transaction and waits for its connection.
func (t *storeTx) Commit() error {
	defer func() { _ = t.conn.Close() }()
	return t.Tx.Commit()
}

// Rollback rolls the transaction back, if it is still open, and waits for its
// connection.
func (t *storeTx) Rollback() error {
	defer func() { _ = t.conn.Close() }()
	return t.Tx.Rollback()
}
