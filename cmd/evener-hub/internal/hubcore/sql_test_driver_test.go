package hubcore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync"
)

// testSQLHooks customizes the shared wrapping driver. Every hook is optional;
// nil delegates straight to the wrapped SQLite driver.
type testSQLHooks struct {
	openBefore     func(name string) error
	beginBefore    func() error
	afterBegin     func()
	exec           func(conn driver.Conn, ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error)
	query          func(conn driver.Conn, ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error)
	commitBefore   func() error
	rollbackBefore func()
	rowsAffected   func(result driver.Result) (int64, error)
	prepare        func(query string) error
	stmtExec       func() error
	lastInsertID   func(result driver.Result) (int64, error)
	closeBefore    func() error
}

// testSQLDriver wraps the real sqlite driver with testSQLHooks.
type testSQLDriver struct {
	real  driver.Driver
	hooks testSQLHooks
}

type testSQLConn struct {
	real  driver.Conn
	hooks testSQLHooks
}

type testSQLTx struct {
	real  driver.Tx
	hooks testSQLHooks
}

type testSQLResult struct {
	real  driver.Result
	hooks testSQLHooks
}

type testSQLStmt struct {
	real  driver.Stmt
	hooks testSQLHooks
}

var (
	testSQLDriversMu       sync.Mutex
	testSQLDrivers         = map[string]bool{}
	testSQLRealDriverOnce  sync.Once
	testSQLRealDriverValue driver.Driver
)

func testSQLRealDriver() driver.Driver {
	testSQLRealDriverOnce.Do(func() {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			panic("test SQL driver: cannot open sqlite: " + err.Error())
		}
		testSQLRealDriverValue = db.Driver()
		_ = db.Close()
	})
	return testSQLRealDriverValue
}

// registerTestSQLDriver registers the wrapping driver once per process-global
// name. Repeated calls (from any test order) are a no-op.
func registerTestSQLDriver(name string, hooks testSQLHooks) {
	testSQLDriversMu.Lock()
	defer testSQLDriversMu.Unlock()
	if testSQLDrivers[name] {
		return
	}
	sql.Register(name, &testSQLDriver{real: testSQLRealDriver(), hooks: hooks})
	testSQLDrivers[name] = true
}

func (d *testSQLDriver) Open(name string) (driver.Conn, error) {
	if d.hooks.openBefore != nil {
		if err := d.hooks.openBefore(name); err != nil {
			return nil, err
		}
	}
	conn, err := d.real.Open(name)
	if err != nil {
		return nil, err
	}
	return &testSQLConn{real: conn, hooks: d.hooks}, nil
}

func (c *testSQLConn) Prepare(query string) (driver.Stmt, error) {
	if c.hooks.prepare != nil {
		if err := c.hooks.prepare(query); err != nil {
			return nil, err
		}
	}
	stmt, err := c.real.Prepare(query)
	if err != nil {
		return nil, err
	}
	if c.hooks.stmtExec != nil || c.hooks.lastInsertID != nil {
		return &testSQLStmt{real: stmt, hooks: c.hooks}, nil
	}
	return stmt, nil
}

func (c *testSQLConn) Close() error {
	if c.hooks.closeBefore != nil {
		if err := c.hooks.closeBefore(); err != nil {
			_ = c.real.Close()
			return err
		}
	}
	return c.real.Close()
}

func (c *testSQLConn) Begin() (driver.Tx, error) {
	if c.hooks.beginBefore != nil {
		if err := c.hooks.beginBefore(); err != nil {
			return nil, err
		}
	}
	tx, err := c.real.Begin() //nolint:staticcheck // deprecated driver.Conn.Begin used for test coverage
	if err != nil {
		return nil, err
	}
	if c.hooks.afterBegin != nil {
		c.hooks.afterBegin()
	}
	return &testSQLTx{real: tx, hooks: c.hooks}, nil
}

func (c *testSQLConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if c.hooks.beginBefore != nil {
		if err := c.hooks.beginBefore(); err != nil {
			return nil, err
		}
	}
	var tx driver.Tx
	var err error
	if beginTx, ok := c.real.(driver.ConnBeginTx); ok {
		tx, err = beginTx.BeginTx(ctx, opts)
	} else {
		tx, err = c.real.Begin() //nolint:staticcheck // deprecated driver.Conn.Begin used for test coverage
	}
	if err != nil {
		return nil, err
	}
	if c.hooks.afterBegin != nil {
		c.hooks.afterBegin()
	}
	return &testSQLTx{real: tx, hooks: c.hooks}, nil
}

func (c *testSQLConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	var (
		result driver.Result
		err    error
	)
	if c.hooks.exec != nil {
		result, err = c.hooks.exec(c.real, ctx, query, args)
	} else {
		result, err = testSQLExecContext(ctx, c.real, query, args)
	}
	if err != nil || result == nil {
		return result, err
	}
	if c.hooks.rowsAffected != nil {
		return &testSQLResult{real: result, hooks: c.hooks}, nil
	}
	return result, nil
}

func (c *testSQLConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.hooks.query != nil {
		return c.hooks.query(c.real, ctx, query, args)
	}
	return testSQLQueryContext(ctx, c.real, query, args)
}

func (t *testSQLTx) Commit() error {
	if t.hooks.commitBefore != nil {
		if err := t.hooks.commitBefore(); err != nil {
			return err
		}
	}
	return t.real.Commit()
}

func (t *testSQLTx) Rollback() error {
	if t.hooks.rollbackBefore != nil {
		t.hooks.rollbackBefore()
	}
	return t.real.Rollback()
}

func (r *testSQLResult) LastInsertId() (int64, error) {
	if r.hooks.lastInsertID != nil {
		return r.hooks.lastInsertID(r.real)
	}
	return r.real.LastInsertId()
}

func (r *testSQLResult) RowsAffected() (int64, error) {
	if r.hooks.rowsAffected != nil {
		return r.hooks.rowsAffected(r.real)
	}
	return r.real.RowsAffected()
}

func (s *testSQLStmt) Close() error  { return s.real.Close() }
func (s *testSQLStmt) NumInput() int { return s.real.NumInput() }

func (s *testSQLStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.real.Exec(args) //nolint:staticcheck // deprecated driver.Stmt.Exec used for test coverage
}

func (s *testSQLStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if s.hooks.stmtExec != nil {
		if err := s.hooks.stmtExec(); err != nil {
			return nil, err
		}
	}
	execer, ok := s.real.(driver.StmtExecContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	result, err := execer.ExecContext(ctx, args)
	if err != nil || result == nil || s.hooks.lastInsertID == nil {
		return result, err
	}
	return &testSQLResult{real: result, hooks: s.hooks}, nil
}

func (s *testSQLStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.real.Query(args) //nolint:staticcheck // deprecated driver.Stmt.Query used for test coverage
}

func testSQLExecContext(ctx context.Context, conn driver.Conn, query string, args []driver.NamedValue) (driver.Result, error) {
	if execerCtx, ok := conn.(driver.ExecerContext); ok {
		return execerCtx.ExecContext(ctx, query, args)
	}
	if execer, ok := conn.(driver.Execer); ok { //nolint:staticcheck // deprecated driver.Execer used for test coverage
		dargs := make([]driver.Value, len(args))
		for i, a := range args {
			dargs[i] = a.Value
		}
		return execer.Exec(query, dargs)
	}
	return nil, driver.ErrSkip
}

func testSQLQueryContext(ctx context.Context, conn driver.Conn, query string, args []driver.NamedValue) (driver.Rows, error) {
	if queryerCtx, ok := conn.(driver.QueryerContext); ok {
		return queryerCtx.QueryContext(ctx, query, args)
	}
	if queryer, ok := conn.(driver.Queryer); ok { //nolint:staticcheck // deprecated driver.Queryer used for test coverage
		dargs := make([]driver.Value, len(args))
		for i, a := range args {
			dargs[i] = a.Value
		}
		return queryer.Query(query, dargs)
	}
	return nil, driver.ErrSkip
}
