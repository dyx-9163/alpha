package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"aifar-deployment/backend/internal/i18n"
	"aifar-deployment/backend/internal/reclaim"
	"aifar-deployment/backend/internal/store"
	"aifar-deployment/backend/internal/taskplan"
	"aifar-deployment/backend/internal/worker"
)

const spaceTask = "maintenance.space.run"

func cursorIdle(raw string) bool {
	if raw == "" {
		return true
	}
	var state RetentionState
	return json.Unmarshal([]byte(raw), &state) == nil && (state.Status == "idle" || state.Status == "success")
}

func (c *SpaceController) reserve(ctx context.Context, archive bool, lang string) (SpaceReport, error) {
	r := c.retention
	r.mu.Lock()
	defer r.mu.Unlock()
	var report SpaceReport
	if r.spaceBusy {
		return report, reclaim.ErrConflict
	}
	v, err := c.View(ctx, lang)
	if err != nil {
		return report, err
	}
	report = v.Report
	if report.Blocker != "" || (archive && !report.CanArchive) {
		return report, reclaim.ErrConflict
	}
	busy, err := r.db.HasOtherWork(ctx, "")
	if err != nil {
		return report, err
	}
	if busy {
		return report, reclaim.ErrConflict
	}
	r.spaceBusy = true
	return report, nil
}

func (c *SpaceController) finish(op reclaim.Operation) {
	c.end(op)
	if op.Status != "recovery_required" {
		c.retention.mu.Lock()
		c.retention.spaceBusy = false
		c.retention.mu.Unlock()
	}
}

func (c *SpaceController) Start(ctx context.Context, userID, actor, lang string, archive bool) (store.Task, error) {
	var task store.Task
	report, err := c.reserve(ctx, archive, lang)
	if err != nil {
		return task, err
	}
	db := c.retention.db
	op := reclaim.Operation{ID: store.NewID("tsk"), StartedAt: time.Now(), Status: "running", Stage: "drain", BeforeBytes: report.FileBytes}
	if err = c.begin(op); err != nil {
		c.retention.mu.Lock()
		c.retention.spaceBusy = false
		c.retention.mu.Unlock()
		return task, err
	}
	task, err = db.CreateTask(store.Task{ID: op.ID, Type: spaceTask, Target: target, CreatedBy: actor, Status: "pending"})
	steps := []taskplan.Step{
		{Target: target, Name: "drain", Title: i18n.Text(lang, "space.drain"), Order: 1},
		{Target: target, Name: "reclaim", Title: i18n.Text(lang, "space.reclaim"), Order: 2},
	}
	if err == nil {
		err = taskplan.StorePlan(db, task.ID, steps)
	}
	if err == nil {
		err = db.AddAudit(actor, spaceTask, target, "running", i18n.Text(lang, "space.started", task.ID, archive))
	}
	if err == nil {
		task, err = c.retention.tasks.StartExistingWithLanguage(task, lang, func(ctx context.Context, l worker.Logger) error {
			return c.execute(ctx, l, op, actor, userID, lang, archive, steps)
		})
	}
	if err != nil {
		op.Status, op.Error, op.FinishedAt = "failed", i18n.Text(lang, "space.failed"), time.Now()
		c.finish(op)
		_ = db.UpdateTaskStatus(op.ID, "failed", op.Error)
	}
	return task, err
}

func (c *SpaceController) execute(ctx context.Context, l worker.Logger, op reclaim.Operation, actor, userID, lang string, archive bool, steps []taskplan.Step) (err error) {
	db := c.retention.db
	step := steps[0]
	l.StartTarget(target)
	l.StartStep(target, step.Name, step.Title, step.Order)
	defer func() {
		if recover() != nil {
			err = errors.New("maintenance worker interrupted")
		}
		status, msg := "success", ""
		if err != nil {
			status = "failed"
			key := "space.failed"
			switch {
			case errors.Is(err, reclaim.ErrRecovery):
				op.Status = "recovery_required"
				key = "space.recovery"
			case op.Status == "rolled_back":
				key = "space.rolledBack"
			case errors.Is(err, reclaim.ErrSpace):
				key = "space.insufficient"
			case errors.Is(err, reclaim.ErrNotSmaller):
				key = "space.notSmaller"
			}
			if op.Status == "running" {
				op.Status = "failed"
			}
			msg = i18n.Text(lang, key)
			op.Error = msg
			err = errors.New(msg)
		}
		if op.FinishedAt.IsZero() {
			op.FinishedAt = time.Now()
		}
		defer c.finish(op)
		l.FinishStep(target, step.Name, status, msg)
		l.FinishTarget(target, status, msg)
		if msg == "" {
			msg = i18n.Text(lang, "space.success", op.ID, op.BeforeBytes, op.AfterBytes)
		}
		_ = db.AddAudit(actor, spaceTask, target, status, msg)
	}()
	drain, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	resume, err := db.DrainCollections(drain)
	if err != nil {
		return err
	}
	defer resume()
	report, err := c.inspect(drain)
	if err != nil {
		return err
	}
	if report.ReusableBytes == 0 || uint64(report.RequiredBytes) > report.FreeBytes || (archive && !report.CanArchive) {
		return reclaim.ErrSpace
	}
	raw, err := db.ReadSetting(store.RetentionStateKey)
	if err != nil || !cursorIdle(raw) {
		return reclaim.ErrConflict
	}
	busy, err := db.HasOtherWork(drain, op.ID)
	if err != nil || busy || !l.TryEnterCommit() {
		return reclaim.ErrConflict
	}
	l.FinishStep(target, step.Name, "success", "")
	step = steps[1]
	l.StartStep(target, step.Name, step.Title, step.Order)
	// Copy the operation identifier with the data. Release also requires the
	// durable success record and the matching file identity after the switch.
	if err := db.SetSetting(store.SpaceOperationKey, op.ID); err != nil {
		return err
	}
	// No worker logs, task steps, audits or other pooled SQL inside this block.
	return db.Quiesce(drain, func() error {
		probe := func(path string) error { return db.ProbeSpaceFile(path, userID, op.ID) }
		if e := probe(c.path); e != nil {
			return e
		}
		rec, e := reclaim.Run(ctx, reclaim.Request{
			Path: c.path, BackupDir: c.backups, Operation: op, FreeBefore: report.FreeBytes, Archive: archive, Progress: c.progress, Probe: probe,
			CheckSpace: func() error {
				free, err := c.available()
				if err != nil || free < reserve {
					return reclaim.ErrSpace
				}
				if archive {
					check := SpaceReport{FileBytes: report.FileBytes, WALBytes: report.WALBytes}
					c.archiveInfo(&check)
					if check.BackupFreeBytes < reserve {
						return reclaim.ErrSpace
					}
				}
				return nil
			},
		})
		if rec.Operation.ID == op.ID {
			op = rec.Operation
		}
		if errors.Is(e, reclaim.ErrRecovery) {
			db.BlockReopen()
		}
		return e
	})
}
