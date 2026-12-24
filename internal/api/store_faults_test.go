package api_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
)

// faultyDriver is SQLite with one chosen statement failing: armed with n, the nth statement
// (query, exec, prepare, begin or commit) from then on fails with errInjected, whatever it is.
// It finds any lookup on a path that turns a failed read into an answer.
const faultyDriver = "sqlite-faults"

var errInjected = errors.New("injected store failure")

type statementFaults struct {
	mu            sync.Mutex
	armed         bool
	count, failAt int
	inCommit      bool // the statement that failed was a commit
}

var faults = &statementFaults{}

// arm counts statements from now on, failing the nth (0: none).
func (f *statementFaults) arm(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.armed, f.count, f.failAt, f.inCommit = true, 0, n, false
}

// disarm stops counting and returns how many statements ran since arm.
func (f *statementFaults) disarm() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.armed = false
	return f.count
}

func (f *statementFaults) hit() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.armed {
		return nil
	}
	f.count++
	if f.count == f.failAt {
		return errInjected
	}
	return nil
}

var registerFaults sync.Once

func registerFaultyDriver() {
	registerFaults.Do(func() {
		db, _ := sql.Open("sqlite", "")
		base := db.Driver()
		_ = db.Close()
		sql.Register(faultyDriver, faultDriver{base: base})
	})
}

type faultDriver struct{ base driver.Driver }

func (d faultDriver) Open(name string) (driver.Conn, error) {
	c, err := d.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &faultConn{Conn: c}, nil
}

type faultConn struct{ driver.Conn }

func (c *faultConn) Prepare(query string) (driver.Stmt, error) {
	if err := faults.hit(); err != nil {
		return nil, err
	}
	st, err := c.Conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	return faultStmt{st}, nil
}

func (c *faultConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := faults.hit(); err != nil {
		return nil, err
	}
	var st driver.Stmt
	var err error
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		st, err = p.PrepareContext(ctx, query)
	} else {
		st, err = c.Conn.Prepare(query)
	}
	if err != nil {
		return nil, err
	}
	return faultStmt{st}, nil
}

func (c *faultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	if err := faults.hit(); err != nil {
		return nil, err
	}
	return e.ExecContext(ctx, query, args)
}

func (c *faultConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	if err := faults.hit(); err != nil {
		return nil, err
	}
	return q.QueryContext(ctx, query, args)
}

func (c *faultConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := faults.hit(); err != nil {
		return nil, err
	}
	var tx driver.Tx
	var err error
	if b, ok := c.Conn.(driver.ConnBeginTx); ok {
		tx, err = b.BeginTx(ctx, opts)
	} else {
		tx, err = c.Conn.Begin() //nolint:staticcheck // the base driver's fallback
	}
	if err != nil {
		return nil, err
	}
	return faultTx{tx}, nil
}

func (c *faultConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *faultConn) ResetSession(ctx context.Context) error {
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *faultConn) IsValid() bool {
	if v, ok := c.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c *faultConn) CheckNamedValue(nv *driver.NamedValue) error {
	if n, ok := c.Conn.(driver.NamedValueChecker); ok {
		return n.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

type faultTx struct{ driver.Tx }

func (t faultTx) Commit() error {
	if err := faults.hit(); err != nil {
		faults.mu.Lock()
		faults.inCommit = true
		faults.mu.Unlock()
		_ = t.Tx.Rollback()
		return err
	}
	return t.Tx.Commit()
}

type faultStmt struct{ driver.Stmt }

func (s faultStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := faults.hit(); err != nil {
		return nil, err
	}
	if e, ok := s.Stmt.(driver.StmtExecContext); ok {
		return e.ExecContext(ctx, args)
	}
	return nil, driver.ErrSkip
}

func (s faultStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if err := faults.hit(); err != nil {
		return nil, err
	}
	if q, ok := s.Stmt.(driver.StmtQueryContext); ok {
		return q.QueryContext(ctx, args)
	}
	return nil, driver.ErrSkip
}

func (s faultStmt) CheckNamedValue(nv *driver.NamedValue) error {
	if n, ok := s.Stmt.(driver.NamedValueChecker); ok {
		return n.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}
