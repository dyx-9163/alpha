package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func quiesceStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "panel #1.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.SetSetting("generation", "original"); err != nil {
		t.Fatal(err)
	}
	return s, path
}

func waitPoolStats(t *testing.T, db *sql.DB, ready func(sql.DBStats) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ready(db.Stats()) {
		if time.Now().After(deadline) {
			t.Fatalf("unexpected pool state: %+v", db.Stats())
		}
		time.Sleep(time.Millisecond)
	}
}

func waitPoolResult(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("SQLite caller did not return")
		return nil
	}
}

func TestQuiesceReplacesFileAndQueuesOrdinaryCallers(t *testing.T) {
	s, path := quiesceStore(t)
	db := s.db
	stmt, err := db.Prepare("select value from settings where key='generation'")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	// Deliberately omit the rest of the schema to detect accidental migration.
	next, err := sql.Open("sqlite", path+".next")
	if err != nil {
		t.Fatal(err)
	}
	_, err = next.Exec(`create table settings(key text primary key, value text, updated_at datetime);
		insert into settings(key,value) values ('generation','replacement')`)
	if err = errors.Join(err, next.Close()); err != nil {
		t.Fatal(err)
	}
	writes := make(chan error, 1)
	reads := make(chan error, 1)
	err = s.Quiesce(t.Context(), func() error {
		if stats := db.Stats(); stats.OpenConnections != 0 {
			t.Fatalf("old handle still in pool: %+v", stats)
		}
		if err := os.Rename(path, path+".old"); err != nil {
			return err
		}
		// First Connect waits on the gate. The second caller queues in database/sql.
		go func() { writes <- s.SetSetting("write", "after") }()
		waitPoolStats(t, db, func(st sql.DBStats) bool { return st.OpenConnections == 1 })
		waits := db.Stats().WaitCount
		go func() {
			value, err := s.ReadSetting("generation")
			if err == nil && value != "replacement" {
				err = errors.New("queued reader observed old data")
			}
			reads <- err
		}()
		waitPoolStats(t, db, func(st sql.DBStats) bool { return st.WaitCount > waits })
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		if err := db.PingContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("queued ping: %v", err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("database was recreated during swap: %v", err)
		}
		return os.Rename(path+".next", path)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := waitPoolResult(t, writes); err != nil {
		t.Fatal(err)
	}
	if err := waitPoolResult(t, reads); err != nil {
		t.Fatal(err)
	}
	var generation string
	if err := stmt.QueryRow().Scan(&generation); err != nil || generation != "replacement" || db != s.db {
		t.Fatalf("existing handle or statement not rebound: %q, %v", generation, err)
	}
	var tables int
	if err := db.QueryRow("select count(*) from sqlite_schema where type='table'").Scan(&tables); err != nil || tables != 1 {
		t.Fatalf("replacement was migrated: %d tables, %v", tables, err)
	}
	old, err := OpenReadOnlyWithSecret(path+".old", "")
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if old.GetSetting("generation", "") != "original" || old.GetSetting("write", "") != "" || s.GetSetting("write", "") != "after" {
		t.Fatal("queued write did not target only the new file")
	}
}

func TestQuiesceDrainCancellationAndCallbackFailure(t *testing.T) {
	s, _ := quiesceStore(t)
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	never := func() error { t.Fatal("unexpected offline callback"); return nil }
	if err = s.Quiesce(ctx, never); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("active transaction did not prevent entry: %v", err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	failed := errors.New("offline failed")
	err = s.Quiesce(t.Context(), func() error {
		if err := s.Quiesce(t.Context(), never); err == nil {
			t.Fatal("overlapping maintenance was accepted")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		if err := s.db.PingContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("direct Connect ignored deadline: %v", err)
		}
		return failed
	})
	if !errors.Is(err, failed) || s.GetSetting("generation", "") != "original" {
		t.Fatalf("failed maintenance did not resume: %v", err)
	}
	func() {
		defer func() {
			if recover() != failed {
				t.Fatal("callback panic was swallowed")
			}
		}()
		_ = s.Quiesce(t.Context(), func() error { panic(failed) })
	}()
	if err := s.SetSetting("generation", "after panic"); err != nil {
		t.Fatal(err)
	}
}

func TestQuiesceBlockReopenFailsWaitingAndFutureCallers(t *testing.T) {
	s, path := quiesceStore(t)
	failed := errors.New("recovery required")
	direct, queued := make(chan error, 1), make(chan error, 1)
	err := s.Quiesce(t.Context(), func() error {
		if err := os.Rename(path, path+".old"); err != nil {
			return err
		}
		go func() { direct <- s.Ping() }()
		waitPoolStats(t, s.db, func(st sql.DBStats) bool { return st.OpenConnections == 1 })
		waits := s.db.Stats().WaitCount
		go func() { queued <- s.SetSetting("write", "not allowed") }()
		waitPoolStats(t, s.db, func(st sql.DBStats) bool { return st.WaitCount > waits })
		s.BlockReopen()
		return failed
	})
	if !errors.Is(err, failed) || waitPoolResult(t, direct) == nil || waitPoolResult(t, queued) == nil {
		t.Fatalf("blocked callers should fail: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file was recreated: %v", err)
	}
	if err := os.Rename(path+".old", path); err != nil {
		t.Fatal(err)
	}
	if s.Ping() == nil || s.SetSetting("write", "forbidden") == nil {
		t.Fatal("retired pool reopened the database")
	}
}

func TestQuiesceMissingFileNeverCreatesEmptyDatabase(t *testing.T) {
	s, path := quiesceStore(t)
	if err := s.Quiesce(t.Context(), func() error { return os.Rename(path, path+".old") }); err != nil {
		t.Fatal(err)
	}
	if err := s.Ping(); err == nil {
		t.Fatal("opened missing file")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("database unexpectedly recreated: %v", err)
	}
	if err := os.Rename(path+".old", path); err != nil {
		t.Fatal(err)
	}
	if s.GetSetting("generation", "") != "original" {
		t.Fatal("restored database unavailable")
	}
}

type failQuiesceClose struct {
	sqliteConnection
	err error
}

func (c failQuiesceClose) Close() error { return errors.Join(c.sqliteConnection.Close(), c.err) }

func TestQuiesceRefusesUnsafeEntry(t *testing.T) {
	s, path := quiesceStore(t)
	memory, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer memory.Close()
	ro, err := OpenReadOnlyWithSecret(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	never := func() error { t.Fatal("unexpected offline callback"); return nil }
	for _, db := range []*Store{memory, ro} {
		if err := db.Quiesce(t.Context(), never); err == nil || db.Ping() != nil {
			t.Fatalf("unsupported store was altered: %v", err)
		}
	}
	conn, err := s.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	failed := errors.New("physical close failed")
	err = conn.Raw(func(raw any) error {
		dc := raw.(*storeConnection)
		dc.sqliteConnection = failQuiesceClose{dc.sqliteConnection, failed}
		return nil
	})
	if err = errors.Join(err, conn.Close()); err != nil {
		t.Fatal(err)
	}
	if err := s.Quiesce(t.Context(), never); !errors.Is(err, failed) {
		t.Fatalf("failed close did not prevent entry: %v", err)
	}
}
