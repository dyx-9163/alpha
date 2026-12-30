package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Keep the same *sql.DB for all callers. With MaxOpenConns(1), reserving
// the sole connection drains in-flight work, and Connect is the only way
// back into SQLite after that connection is discarded.
type storeConnector struct {
	driver      driver.Driver
	reopenDSN   string
	maintenance sync.Mutex

	mu     sync.Mutex
	dsn    string
	wait   chan struct{}
	closed bool
}

func openWritablePool(path string) (*sql.DB, *storeConnector, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return db, nil, err
	}
	// Use the registered driver (including its hooks), without opening a
	// physical connection on this temporary handle.
	d := db.Driver()
	if err := db.Close(); err != nil {
		return nil, nil, err
	}
	if path == "" || path == ":memory:" || strings.HasPrefix(path, "file:") || strings.Contains(path, "?") {
		// Still protect transactions, but never offer an offline file swap.
		return sql.OpenDB(&storeConnector{driver: d, dsn: path}), nil, nil
	}
	dsn, err := sqliteFileDSN(path, "rw")
	if err != nil {
		return nil, nil, err
	}
	c := &storeConnector{driver: d, dsn: path, reopenDSN: dsn}
	return sql.OpenDB(c), c, nil
}

func (c *storeConnector) Driver() driver.Driver { return c.driver }

func (c *storeConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.wait != nil {
		wait := c.wait
		c.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-wait:
		}
		c.mu.Lock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if c.closed {
		return nil, sql.ErrConnDone
	}
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	sqlite, ok := conn.(sqliteConnection)
	if !ok {
		_ = conn.Close()
		return nil, errors.New("SQLite connection lacks required session controls")
	}
	// Retry short external read locks in SQLite, without replaying writes.
	if _, err := sqlite.ExecContext(ctx, "pragma busy_timeout=100", nil); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &storeConnection{sqliteConnection: sqlite}, nil
}

// Close is called by sql.DB.Close. A caller could be waiting directly
// inside Connect with a background context, outside the pool's queue.
func (c *storeConnector) Close() error {
	c.mu.Lock()
	c.closed = true
	c.resumeLocked()
	c.mu.Unlock()
	return nil
}

func (c *storeConnector) resumeLocked() {
	if c.wait != nil {
		close(c.wait)
		c.wait = nil
	}
}

// Preserve the SQLite driver's database/sql interfaces, including session
// validation and cancellation. The pool otherwise drops driver.Close errors.
type sqliteConnection interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

type storeConnection struct {
	sqliteConnection
	notify  chan error
	discard bool
}

// SQLite can leave a transaction open after COMMIT returns SQLITE_BUSY.
// database/sql finalizes its Tx even on error, so a deferred sql.Tx.Rollback
// cannot clean up the underlying connection. End it before pool reuse.
type storeTx struct {
	driver.Tx
	conn *storeConnection
}

func (c *storeConnection) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *storeConnection) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.sqliteConnection.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &storeTx{Tx: tx, conn: c}, nil
}

func (t *storeTx) Commit() error {
	if err := t.Tx.Commit(); err != nil {
		return errors.Join(err, t.Rollback())
	}
	return nil
}

func (t *storeTx) Rollback() error {
	err := t.Tx.Rollback()
	if err != nil {
		t.conn.discard = true
	}
	return err
}

func (c *storeConnection) IsValid() bool {
	return !c.discard && c.sqliteConnection.IsValid()
}

func (c *storeConnection) ResetSession(ctx context.Context) error {
	if c.discard {
		return driver.ErrBadConn
	}
	return c.sqliteConnection.ResetSession(ctx)
}

// Match extended busy codes too, without relying on driver message text.
func IsSQLiteBusy(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && e.Code()&0xff == sqlite3.SQLITE_BUSY
}

func (c *storeConnection) Close() error {
	err := c.sqliteConnection.Close()
	if c.notify != nil {
		c.notify <- err
	}
	return err
}

// Quiesce closes the only SQLite handle and holds new connections until
// offline returns or panics. The callback must not use this Store. Once
// offline starts, cancellation and rollback are the callback's responsibility.
func (s *Store) Quiesce(ctx context.Context, offline func() error) error {
	c := s.connector
	if c == nil || offline == nil || s.db.Stats().MaxOpenConnections != 1 {
		return errors.New("quiesce requires a writable single-connection SQLite file and a callback")
	}
	if !c.maintenance.TryLock() {
		return errors.New("store maintenance already in progress")
	}
	defer c.maintenance.Unlock()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return sql.ErrConnDone
	}
	// Even after a failed swap, never create an empty replacement database.
	c.dsn = c.reopenDSN
	c.wait = make(chan struct{})
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.resumeLocked()
		c.mu.Unlock()
	}()

	closed := make(chan error, 1)
	err = conn.Raw(func(raw any) error {
		dc, ok := raw.(*storeConnection)
		if !ok {
			return errors.New("cannot verify SQLite connection closure")
		}
		dc.notify = closed
		return driver.ErrBadConn
	})
	if !errors.Is(err, driver.ErrBadConn) {
		return err
	}
	select {
	case err = <-closed:
		if err != nil {
			return fmt.Errorf("close SQLite for maintenance: %w", err)
		}
	default:
		return errors.New("SQLite connection did not close")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return offline()
}

// BlockReopen permanently retires the pool when the offline callback cannot
// restore a safe database. Pending and future callers must fail closed.
func (s *Store) BlockReopen() {
	_ = s.db.Close()
}
