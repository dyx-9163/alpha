package maintenance

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"aifar-deployment/backend/internal/store"
	"aifar-deployment/backend/internal/worker"
)

func retentionFixture(t *testing.T) (*RetentionController, RetentionPolicy) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "control.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c := NewRetentionController(db, worker.NewManagerWithConcurrency(db, 1), path, func() RetentionConfig { return RetentionConfig{180, 90} })
	p, err := c.Policy()
	if err != nil {
		t.Fatal(err)
	}
	p.IntervalMS = 5
	p.MaxMinutes = 1
	return c, p
}

func retentionView(t *testing.T, c *RetentionController) RetentionView {
	t.Helper()
	v, err := c.View()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func awaitWorker(t *testing.T, c *RetentionController, id, want string) RetentionState {
	t.Helper()
	until := time.Now().Add(10 * time.Second)
	for {
		status, err := c.db.TaskStatus(id)
		if err != nil {
			t.Fatal(err)
		}
		if status == want {
			return retentionView(t, c).State
		}
		if time.Now().After(until) || (status != "pending" && status != "running") {
			t.Fatalf("worker %s: got %s want %s, state %+v", id, status, want, retentionView(t, c).State)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestScheduledCleanupIncludesMetadata(t *testing.T) {
	c, p := retentionFixture(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	lock, err := c.db.AcquireOperationLock(store.OperationLock{Scope: "test", ResourceID: "resource", Operation: "test"})
	check(err)
	_, err = c.db.ReleaseOperationLock(lock.ID)
	check(err)
	_, err = c.db.AcquireAIFAROrchestrationLock(store.AIFAROrchestrationLock{InstanceID: "test", Operation: "scale"})
	check(err)
	_, err = c.db.ReleaseAIFAROrchestrationLock("test", "scale", "")
	check(err)
	a, _, err := c.db.UpsertAlert(store.Alert{Scope: "server", Fingerprint: "test", Title: "test"})
	check(err)
	_, err = c.db.ResolveAlert(a.ID, "test", "")
	check(err)
	now := time.Now().UTC()
	_, err = c.db.SaveDiagnosticExport(store.DiagnosticExport{InstanceID: "test", ServerID: "test", Status: "deleted", CleanupStatus: "complete", SinceAt: now.Add(-time.Hour), UntilAt: now, ExpiresAt: now, DeletedAt: now})
	check(err)
	_, err = c.db.SaveAppBackup(store.AppBackup{App: "mysql", BackupType: "logical", Status: "deleted", CompletedAt: now})
	check(err)
	at := now.AddDate(0, 0, 120)
	c.now = func() time.Time { return at }
	p.Enabled, p.Extended, p.Time = true, true, at.Format("15:04")
	check(c.SavePolicy(p))
	check(c.tick())
	final := awaitWorker(t, c, retentionView(t, c).State.TaskID, "success")
	if final.Trigger != "scheduled" || final.Status != "success" {
		t.Fatalf("scheduler failed: %+v", final)
	}
	for _, table := range []string{"operation_locks", "aifar_orchestration_locks", "alerts", "diagnostic_exports", "app_backups"} {
		if final.Deleted[table] != 1 {
			t.Errorf("%s: %+v", table, final.Deleted)
		}
	}
}

func TestRetentionScheduledWindowResumesNextDayOnce(t *testing.T) {
	c, p := retentionFixture(t)
	at := time.Date(2025, 1, 1, 2, 0, 0, 0, time.FixedZone("operator", 8*3600))
	var seconds atomic.Int64
	c.now = func() time.Time { return at.Add(time.Duration(seconds.Load()) * time.Second) }
	tick := func() {
		t.Helper()
		if err := c.tick(); err != nil {
			t.Fatal(err)
		}
	}
	tick()
	if v := retentionView(t, c); v.Policy.Enabled || v.State.Status != "idle" || !v.NextRunAt.IsZero() || c.db.GetSetting(store.RetentionStateKey, "") != "" {
		t.Fatalf("default schedule changed the database: %+v", v)
	}
	p.Enabled = true
	if err := c.SavePolicy(p); err != nil {
		t.Fatal(err)
	}
	seconds.Store(-15)
	tick()
	if v := retentionView(t, c); v.State.TaskID != "" || !v.NextRunAt.Equal(at) {
		t.Fatalf("early schedule: %+v", v)
	}
	// Advance the server clock while the first batch is in progress.
	c.freeSpace = func() (uint64, error) { seconds.CompareAndSwap(0, 61); return 1 << 30, nil }
	seconds.Store(0)
	tick()
	first := awaitWorker(t, c, retentionView(t, c).State.TaskID, "cancelled")
	if !first.ExtendedAt.Equal(at) || first.Status != "paused" || first.Trigger != "scheduled" || first.Reason != "window" || first.Scanned == 0 || !first.TaskCutoff.Equal(at.AddDate(0, 0, -90)) {
		t.Fatalf("window checkpoint: %+v", first)
	}
	// Do not automatically delete rows the new policy would retain.
	seconds.Store(86400)
	for _, days := range []int{0, 180} {
		p.TaskDays = days
		if err := c.SavePolicy(p); err != nil {
			t.Fatal(err)
		}
		tick()
		if v := retentionView(t, c); v.State.TaskID != first.TaskID || v.State.Reason != "policy" || !v.NextRunAt.IsZero() {
			t.Fatalf("conservative policy auto-resumed old scope: %+v", v)
		}
	}
	// A change to tomorrow's policy must not change this cursor or cutoffs.
	p.TaskDays = 1
	if err := c.SavePolicy(p); err != nil {
		t.Fatal(err)
	}
	seconds.Store(30)
	tick()
	if v := retentionView(t, c); v.State.TaskID != first.TaskID || !v.NextRunAt.Equal(at.AddDate(0, 0, 1)) {
		t.Fatalf("duplicate run: %+v", v)
	}
	seconds.Store(86400)
	tick()
	next := awaitWorker(t, c, retentionView(t, c).State.TaskID, "success")
	if next.Status != "success" || next.TaskID == first.TaskID || next.Table != "done" || next.Scanned <= first.Scanned || !next.TaskCutoff.Equal(first.TaskCutoff) || next.RunPolicy.TaskDays != 90 {
		t.Fatalf("scheduled resume did not preserve the checkpoint: %+v", next)
	}
	// A new scheduler on the same store must also honor the daily marker.
	restarted := NewRetentionController(c.db, c.tasks, "", c.defaults)
	restarted.now = c.now
	if err := restarted.tick(); err != nil {
		t.Fatal(err)
	}
	if v := retentionView(t, restarted); v.State.TaskID != next.TaskID {
		t.Fatalf("restart repeated schedule: %+v", v)
	}
}

func TestRetentionInterruptedRunRequiresExplicitResume(t *testing.T) {
	c, p := retentionFixture(t)
	// An interrupted pre-upgrade policy has no extended scope.
	p.Extended = false
	p.Enabled = true
	if err := c.SavePolicy(p); err != nil {
		t.Fatal(err)
	}
	task, err := c.db.CreateTask(store.Task{Type: "maintenance.retention.run", Status: "running"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err = c.db.AddAudit("owner", "test", "local", "success", "seed"); err != nil {
		t.Fatal(err)
	}
	s := RetentionState{Status: "running", TaskID: task.ID, Trigger: "scheduled", StartedAt: now, RunPolicy: p, TaskCutoff: now.AddDate(0, 0, -90), AuditCutoff: now.AddDate(0, 0, -180)}
	if err = c.batch(t.Context(), &s, &throttle{limit: 1}, now.Add(time.Minute), "en"); err != nil {
		t.Fatal(err)
	}
	if s.Scanned != 1 {
		t.Fatalf("bad initial cursor: %+v", s)
	}
	if _, err = c.tasks.RecoverInterruptedTasks("en"); err != nil {
		t.Fatal(err)
	}
	c.now = func() time.Time { return time.Date(now.Year(), now.Month(), now.Day()+1, 2, 0, 0, 0, now.Location()) }
	if err = c.tick(); err != nil {
		t.Fatal(err)
	}
	paused := retentionView(t, c).State
	if paused.Status != "paused" || paused.Reason != "interrupted" || paused.TaskID != task.ID || paused.Scanned != 1 {
		t.Fatalf("unexpected recovery: %+v", paused)
	}
	resumed, err := c.Start("admin", "en", true)
	if err != nil {
		t.Fatal(err)
	}
	final := awaitWorker(t, c, resumed.ID, "success")
	if !s.TaskCutoff.Equal(final.TaskCutoff) || final.Scanned != s.Scanned+1 || final.Max["tasks"] != s.Max["tasks"] {
		t.Fatalf("lost cursor: %+v", final)
	}
}

func TestRetentionPausesOnLowDiskAndSupportsRetry(t *testing.T) {
	c, p := retentionFixture(t)
	p.Enabled = true
	if err := c.SavePolicy(p); err != nil {
		t.Fatal(err)
	}
	c.freeSpace = func() (uint64, error) { return (256 << 20) - 1, nil }
	task, err := c.Start("owner", "zh", false)
	if err != nil {
		t.Fatal(err)
	}
	s := awaitWorker(t, c, task.ID, "cancelled")
	if s.Reason != "lowDisk" || s.Scanned != 0 || !retentionView(t, c).NextRunAt.IsZero() {
		t.Fatalf("disk guard: %+v", s)
	}
	c.freeSpace = func() (uint64, error) { return 0, errors.New("unavailable") }
	task, err = c.Start("owner", "zh", true)
	if err != nil {
		t.Fatal(err)
	}
	if s = awaitWorker(t, c, task.ID, "failed"); s.Status != "failed" || s.Reason != "error" || s.Scanned != 0 {
		t.Fatalf("probe failure: %+v", s)
	}
	c.freeSpace = func() (uint64, error) { return 1 << 30, nil }
	task, err = c.Start("owner", "zh", true)
	if err != nil {
		t.Fatal(err)
	}
	if s = awaitWorker(t, c, task.ID, "success"); s.Status != "success" {
		t.Fatalf("failed to retry: %+v", s)
	}
}

func TestRetentionBackupConflictAndQueueCancellation(t *testing.T) {
	c, _ := retentionFixture(t)
	backup, err := c.CreateBackupTask(store.Task{Type: "maintenance.database.backup"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Start("owner", "zh", false); !errors.Is(err, ErrRetentionBusy) {
		t.Fatalf("cleanup during backup: %v", err)
	}
	if err = c.db.UpdateTaskStatus(backup.ID, "success", ""); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	block, err := c.tasks.Start("test", "local", "owner", func(ctx context.Context, _ worker.Logger) error { close(entered); <-ctx.Done(); return ctx.Err() })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { c.tasks.Cancel(block.ID); awaitWorker(t, c, block.ID, "cancelled") }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker slot unavailable")
	}
	task, err := c.Start("owner", "zh", false)
	if err != nil {
		t.Fatal(err)
	}
	if !c.tasks.Cancel(task.ID) {
		t.Fatal("queued task was not cancellable")
	}
	paused := awaitWorker(t, c, task.ID, "cancelled")
	if paused.Reason != "manual" || paused.Status != "paused" || paused.Scanned != 0 {
		t.Fatalf("queue cancellation: %+v", paused)
	}
	if _, err = c.Start("owner", "zh", false); !errors.Is(err, ErrRetentionBusy) {
		t.Fatalf("overwrote paused task: %v", err)
	}
}

func TestRetentionBusyCommitRetriesSameWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "retry.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.AddAudit("tester", "probe", "lab", "success", "keep until commit"); err != nil {
		t.Fatal(err)
	}
	reader, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	tx, err := reader.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var n int
	if err = tx.QueryRow("select count(*) from audit_logs").Scan(&n); err != nil || n != 1 {
		t.Fatal(err, n)
	}
	c := NewRetentionController(db, worker.NewManagerWithConcurrency(db, 1), path, func() RetentionConfig { return RetentionConfig{180, 90} })
	p, err := c.Policy()
	if err != nil {
		t.Fatal(err)
	}
	s := RetentionState{Status: "running", RunPolicy: p, AuditCutoff: time.Now().Add(time.Hour)}
	limiter := throttle{limit: 100}
	until := time.Now().Add(time.Minute)
	if err = c.batch(t.Context(), &s, &limiter, until, "en"); err != nil || limiter.busy != 1 || limiter.wait <= 0 || s.Scanned != 0 || len(s.Deleted) != 0 {
		t.Fatalf("unexpected progress on busy commit: %+v %+v %v", s, limiter, err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err = c.batch(t.Context(), &s, &limiter, until, "en"); err != nil || s.Deleted["audit_logs"] != 1 || s.Status != "success" || limiter.busy != 0 {
		t.Fatalf("retry failed: %+v %v", s, err)
	}
}

func TestRetentionThrottleBacksOffAndPauses(t *testing.T) {
	c, p := retentionFixture(t)
	p.Mode, p.BatchSize = "conservative", 200
	limiter := throttle{limit: 100}
	for i := 0; i < 10; i++ {
		limiter.adjust(p, time.Millisecond)
	}
	if limiter.limit != p.BatchSize {
		t.Fatal("limit not capped")
	}
	for i := 0; i < 3; i++ {
		if delay := limiter.adjust(p, 250*time.Millisecond); delay < time.Second {
			t.Fatalf("insufficient backoff: %s", delay)
		}
	}
	s := RetentionState{Status: "running", RunPolicy: p}
	err := c.batch(t.Context(), &s, &limiter, time.Now().Add(time.Minute), "en")
	if err == nil || limiter.limit != 25 || s.Status != "paused" || s.Reason != "busy" || s.Scanned != 0 {
		t.Fatalf("latency guard: %+v, %v", s, err)
	}
}

func TestRetentionRejectsInvalidCheckpoint(t *testing.T) {
	c, p := retentionFixture(t)
	p.Enabled = true
	if err := c.SavePolicy(p); err != nil {
		t.Fatal(err)
	}
	if err := c.db.SetSetting(store.RetentionStateKey, "{}"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Start("admin", "zh", false); err == nil {
		t.Fatal("overwrote a malformed checkpoint")
	}
	now := time.Now()
	s := RetentionState{Status: "paused", TaskID: "old", StartedAt: now, RunPolicy: p, AuditCutoff: now.Add(-time.Hour), TaskCutoff: now.Add(time.Hour)}
	if err := c.save(s); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Start("admin", "zh", true); !errors.Is(err, ErrRetentionPolicy) {
		t.Fatalf("resumed with a future cutoff: %v", err)
	}
	if v := retentionView(t, c); v.State.TaskID != "old" || v.State.Status != "paused" {
		t.Fatalf("checkpoint changed: %+v", v.State)
	}
}
