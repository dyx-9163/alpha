package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"aifar-deployment/backend/internal/i18n"
	"aifar-deployment/backend/internal/store"
	"aifar-deployment/backend/internal/taskplan"
	"aifar-deployment/backend/internal/worker"
)

func cleanupSteps(lang string) []taskplan.Step {
	return []taskplan.Step{
		{Target: target, Name: "cleanup-audit", Title: i18n.Text(lang, "maintenance.cleanupAuditStep"), Order: 1},
		{Target: target, Name: "cleanup-tasks", Title: i18n.Text(lang, "maintenance.cleanupTasksStep"), Order: 2},
		{Target: target, Name: "cleanup-status-history", Title: i18n.Text(lang, "maintenance.cleanupStatusHistoryStep"), Order: 3},
		{Target: target, Name: "cleanup-alert-events", Title: i18n.Text(lang, "maintenance.cleanupAlertEventsStep"), Order: 4},
	}
}

func (s RetentionState) step() int {
	switch s.Table {
	case "audit_logs":
		return 1
	case "task_logs", "task_steps", "task_targets", "tasks":
		return 2
	case "status_snapshot_history":
		return 3
	case "alert_events":
		return 4
	case "alerts", "operation_locks", "aifar_orchestration_locks", "diagnostic_exports", "app_backups":
		return 5
	case "done":
		return 6
	default:
		if s.AuditCutoff.IsZero() {
			return 2
		}
		return 1
	}
}

type throttle struct {
	limit, slow, busy int
	nextDiskCheck     time.Time
	cost, wait        time.Duration
	reason            string
	slowAPI           bool
	interactive       bool
	recoverUntil      time.Time
	sample            store.RetentionTiming
	since             time.Time
	removed, scanned  int64
}

// Measure the entire batch including any wait for Panel's single connection.
func (t *throttle) adjust(p RetentionPolicy, elapsed time.Duration) time.Duration {
	if elapsed > 25*time.Millisecond {
		t.limit = max(1, t.limit/2)
	} else if elapsed < 10*time.Millisecond {
		t.limit = min(p.BatchSize, t.limit+25)
	}
	if elapsed >= 250*time.Millisecond {
		t.slow++
	} else {
		t.slow = 0
	}
	return max(time.Duration(p.IntervalMS)*time.Millisecond, min(2*time.Second, 4*elapsed))
}

func (c *RetentionController) run(ctx context.Context, logger worker.Logger, lang string, s RetentionState, steps []taskplan.Step, deadline time.Time) error {
	t := throttle{limit: min(100, s.RunPolicy.BatchSize), since: time.Now(), removed: deletedRows(s), scanned: s.Scanned}
	logger.StartTarget(target)
	for _, step := range steps {
		logger.StartStep(target, step.Name, step.Title, step.Order)
		for s.step() == step.Order {
			started, table := time.Now(), s.Table
			err := c.batch(ctx, &s, &t, deadline, lang)
			if err != nil {
				status := "failed"
				if ctx.Err() != nil {
					status = "cancelled"
				}
				logger.FinishStep(target, step.Name, status, err.Error())
				logger.FinishTarget(target, status, err.Error())
				return err
			}
			if s.Table == "done" {
				break
			}
			delay := t.wait
			if delay == 0 {
				delay = t.tune(s.RunPolicy, time.Since(started), table != s.Table)
			}
			c.publish(&t, s, delay, t.reason)
			select {
			case <-ctx.Done():
			case <-time.After(min(delay, deadline.Sub(c.now()))):
			}
		}
		logger.FinishStep(target, step.Name, "success", "")
	}
	logger.Info(i18n.Text(lang, "retention.summary"), s.Scanned, deletedRows(s))
	logger.FinishTarget(target, "success", "")
	return nil
}

// Under mu a manual pause both checkpoints and cancels. An older worker must
// never overwrite a resumed or discarded cursor, even when still unwinding.
func (c *RetentionController) batch(ctx context.Context, s *RetentionState, t *throttle, deadline time.Time, lang string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil {
		return errors.New(i18n.Text(lang, "retention.manual"))
	}
	now := c.now()
	var err error
	switch {
	case !now.Before(deadline):
		s.Reason = "window"
	case t.slow >= 3:
		s.Reason = "busy"
	default:
		t.wait, t.reason = c.yield(t, s)
		if t.wait > 0 {
			return nil
		}
	}
	if s.Reason == "" && c.freeSpace != nil && !now.Before(t.nextDiskCheck) {
		var free uint64
		free, err = c.freeSpace()
		if err == nil && free < 256<<20 {
			s.Reason = "lowDisk"
		}
		t.nextDiskCheck = now.Add(5 * time.Second)
	}
	if err == nil && s.Reason == "" {
		// Interrupt a stalled batch rather than monopolizing the connection.
		batchCtx, cancel := context.WithTimeout(ctx, min(2*time.Second, deadline.Sub(now)))
		defer cancel()
		next := *s
		_, err = c.db.MeasureRetentionBatch(batchCtx, s.RetentionCursor, s.AuditCutoff, s.TaskCutoff, t.limit, func(cursor store.RetentionCursor) (string, error) {
			next.RetentionCursor = cursor
			next.Status, next.UpdatedAt = "running", c.now()
			if cursor.Table == "done" {
				next.Status = "success"
			}
			b, e := json.Marshal(next)
			return string(b), e
		}, &t.sample)
		if err == nil {
			t.busy = 0
			*s = next
			return nil
		}
		if ctx.Err() != nil {
			return errors.New(i18n.Text(lang, "retention.manual"))
		}
		if store.IsSQLiteBusy(err) {
			// A rejected batch committed neither its rows nor its checkpoint.
			// Yield the controller and connection between bounded retries.
			t.busy++
			if t.busy < 3 && batchCtx.Err() == nil {
				t.limit = max(1, t.limit/2)
				t.wait = time.Duration(t.busy) * 100 * time.Millisecond
				t.reason = "database"
				return nil
			}
			s.Reason = "busy"
		} else if batchCtx.Err() == context.DeadlineExceeded {
			s.Reason = "busy"
			if !c.now().Before(deadline) {
				s.Reason = "window"
			}
		}
	}
	if s.Reason != "" {
		s.Status = "paused"
		if c.save(*s) == nil {
			c.tasks.Cancel(s.TaskID)
			return errors.New(i18n.Text(lang, "retention."+s.Reason))
		}
	}
	s.Status, s.Reason = "failed", "error"
	_ = c.save(*s)
	return errors.New(i18n.Text(lang, "retention.failed"))
}
