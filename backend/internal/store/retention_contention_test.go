package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Reproduce a second process holding a read lock across COMMIT. A later
// successful write must be visible from another connection, even after close.
func TestBusyCommitDoesNotPoisonPanel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "locked.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	retentionExec(t, s, "insert into audit_logs(action,status,created_at) values('old','success',?)", time.Now().Add(-48*time.Hour))
	reader, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	read, err := reader.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Rollback()
	var n int
	if err = read.QueryRow("select count(*) from audit_logs").Scan(&n); err != nil || n != 1 {
		t.Fatal(err, n)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = s.RetentionBatch(ctx, RetentionCursor{}, time.Now(), time.Time{}, 10, retentionJSON)
	if !IsSQLiteBusy(err) {
		t.Fatalf("expected a busy commit, got %v", err)
	}
	if err = read.Rollback(); err != nil {
		t.Fatal(err)
	}
	retentionCheck(t, s, "select count(*) from audit_logs", "1")
	retentionCheck(t, s, "select count(*) from settings where key='maintenance.retention.state.v1'", "0")
	if err = s.SetSetting("verified", "saved"); err != nil {
		t.Fatal(err)
	}
	next := retentionStep(t, s, RetentionCursor{}, time.Now(), time.Time{}, 10)
	if next.Deleted["audit_logs"] != 1 {
		t.Fatal(next)
	}
	var value string
	if err = reader.QueryRow("select value from settings where key='verified'").Scan(&value); err != nil || value != "saved" {
		t.Fatal(value, err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if err = reader.QueryRow("select count(*) from audit_logs").Scan(&n); err != nil || n != 0 {
		t.Fatal(err, n)
	}
}

type brokenCommit struct{}

func (brokenCommit) Commit() error   { return errors.New("commit failed") }
func (brokenCommit) Rollback() error { return errors.New("rollback failed") }

func TestFailedRollbackDiscardsConnection(t *testing.T) {
	c := &storeConnection{}
	tx := storeTx{Tx: brokenCommit{}, conn: c}
	if err := tx.Commit(); err == nil || c.IsValid() || !errors.Is(c.ResetSession(t.Context()), driver.ErrBadConn) {
		t.Fatal("unusable connection returned to pool")
	}
}

func TestTaskLogIndexOnExistingPanel(t *testing.T) {
	s, path := quiesceStore(t)
	retentionExec(t, s, "drop index task_logs_by_task")
	retentionExec(t, s, "insert into task_logs(task_id,level,message,created_at) values('x','info','keep',?)", time.Now())
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var a, b, c int
	var plan string
	if err = reopened.db.QueryRow("explain query plan select id,message from task_logs where task_id=? order by id", "x").Scan(&a, &b, &c, &plan); err != nil || !strings.Contains(plan, "SEARCH task_logs USING INDEX task_logs_by_task") {
		t.Fatal(plan, err)
	}
	logs, err := reopened.TaskLogs("x")
	if err != nil || len(logs) != 1 || logs[0].Message != "keep" {
		t.Fatal(logs, err)
	}
}
