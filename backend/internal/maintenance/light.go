package maintenance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"aifar-deployment/backend/internal/store"
)

var ErrLightSpace = errors.New("light backup space insufficient")

type LightEstimate struct {
	AuditDays      int    `json:"auditDays"`
	TaskDays       int    `json:"taskDays"`
	EstimatedBytes int64  `json:"estimatedBytes"`
	RequiredBytes  int64  `json:"requiredBytes"`
	FreeBytes      uint64 `json:"freeBytes"`
}

func (c *SpaceController) LightPreview(ctx context.Context) (LightEstimate, error) {
	if !c.analysis.TryLock() {
		return LightEstimate{}, ErrRetentionBusy
	}
	defer c.analysis.Unlock()
	if !c.Admit(true) {
		return LightEstimate{}, ErrRetentionBusy
	}
	defer c.Done()
	p, err := c.retention.Policy()
	if err != nil {
		return LightEstimate{}, err
	}
	cfg := RetentionConfig{AuditRetentionDays: p.AuditDays, TaskRetentionDays: p.TaskDays}
	cut := NewService(c.retention.db, cfg).Plan(c.retention.now())
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	tables, err := c.retention.db.TableUsage(ctx, cut.AuditCutoff, cut.TaskCutoff, time.Time{})
	if err != nil {
		return LightEstimate{}, err
	}
	return EstimateLight(c.backups, tables, cfg)
}

// Only the four history tables are candidates. TableUsage samples bounded
// windows; the estimate is advisory, never a list of rows to discard.
func EstimateLight(dir string, tables []store.TableUsage, cfg RetentionConfig) (LightEstimate, error) {
	r := LightEstimate{AuditDays: cfg.AuditRetentionDays, TaskDays: cfg.TaskRetentionDays}
	if dir == "" || len(tables) == 0 || r.TaskDays < 0 || r.TaskDays > 3650 || r.AuditDays < 0 || r.AuditDays > 3650 || r.AuditDays+r.TaskDays == 0 {
		return r, ErrRetentionPolicy
	}
	for _, t := range tables {
		n := t.Bytes
		switch t.Name {
		case "audit_logs", "task_logs", "status_snapshot_history", "alert_events":
			if t.EligibleBytes != nil {
				n -= min(n, *t.EligibleBytes)
			}
		}
		r.EstimatedBytes += n
	}
	r.RequiredBytes = r.EstimatedBytes + r.EstimatedBytes/4 + reserve
	location := filepath.Clean(dir)
	for {
		_, err := os.Stat(location)
		if err == nil {
			break
		}
		if !os.IsNotExist(err) || location == filepath.Dir(location) {
			return r, err
		}
		location = filepath.Dir(location)
	}
	free, err := diskAvailable(location)
	r.FreeBytes = free
	return r, err
}

func CreateLight(ctx context.Context, db *store.Store, dir string, plan LightEstimate, now time.Time) (DatabaseBackup, error) {
	var empty DatabaseBackup
	if plan.RequiredBytes < reserve || plan.TaskDays < 0 || plan.AuditDays < 0 || plan.TaskDays > 3650 || plan.AuditDays > 3650 || plan.TaskDays+plan.AuditDays == 0 {
		return empty, ErrRetentionPolicy
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return empty, err
	}
	free, err := diskAvailable(dir)
	if err != nil {
		return empty, err
	}
	if free < uint64(plan.RequiredBytes) {
		return empty, ErrLightSpace
	}
	temp, err := os.MkdirTemp(dir, ".panel-light-")
	if err != nil {
		return empty, err
	}
	defer os.RemoveAll(temp)
	path := filepath.Join(temp, "copy.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return empty, err
	}
	if err = file.Close(); err != nil {
		return empty, err
	}
	limits := NewService(db, RetentionConfig{AuditRetentionDays: plan.AuditDays, TaskRetentionDays: plan.TaskDays}).Plan(now)
	if err = db.WriteLightBackup(ctx, path, store.LightCutoffs{Audit: limits.AuditCutoff, Tasks: limits.TaskCutoff}, int64(free)-reserve); err != nil {
		return empty, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return empty, err
	}
	digest, err := fileSHA256(path)
	if err != nil {
		return empty, err
	}
	if err = ctx.Err(); err != nil {
		return empty, err
	}
	name := fmt.Sprintf("aifar-control-plane-light-%s-%d.db", now.Format("20060102-150405"), now.UnixNano())
	final := filepath.Join(dir, name)
	// Publish only the validated file and never replace a previous backup.
	if err = os.Link(path, final); err != nil {
		return empty, err
	}
	return DatabaseBackup{Name: name, Path: final, Size: info.Size(), SHA256: digest, CreatedAt: now}, nil
}
