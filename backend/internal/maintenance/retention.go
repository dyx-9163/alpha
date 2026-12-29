package maintenance

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"path/filepath"
	"sync"
	"time"

	"aifar-deployment/backend/internal/i18n"
	"aifar-deployment/backend/internal/store"
	"aifar-deployment/backend/internal/taskplan"
	"aifar-deployment/backend/internal/worker"
)

const (
	policyKey = "maintenance.retention.policy.v1"
	target    = "control-plane"
)

var (
	ErrRetentionBusy   = errors.New("retention state conflict")
	ErrRetentionPolicy = errors.New("invalid retention policy")
)

type RetentionPolicy struct {
	Extended   bool   `json:"extended,omitempty"`
	Mode       string `json:"mode,omitempty"`
	Enabled    bool   `json:"enabled"`
	Time       string `json:"time"`
	AuditDays  int    `json:"auditDays"`
	TaskDays   int    `json:"taskDays"`
	BatchSize  int    `json:"batchSize"`
	IntervalMS int    `json:"intervalMs"`
	MaxMinutes int    `json:"maxMinutes"`
}

func (p RetentionPolicy) valid() bool {
	_, err := time.Parse("15:04", p.Time)
	switch p.Mode {
	case "", "conservative", "smart":
		if p.IntervalMS < 5 {
			return false
		}
	case "fast":
		if p.IntervalMS < 0 {
			return false
		}
	default:
		return false
	}
	return len(p.Time) == 5 && err == nil &&
		p.AuditDays >= 0 && p.AuditDays <= 3650 && p.TaskDays >= 0 && p.TaskDays <= 3650 && p.AuditDays+p.TaskDays > 0 &&
		p.BatchSize >= 10 && p.BatchSize <= 500 && p.IntervalMS <= 5000 && p.MaxMinutes >= 1 && p.MaxMinutes <= 720
}

type RetentionState struct {
	store.RetentionCursor
	Status           string          `json:"status"`
	TaskID           string          `json:"taskId,omitempty"`
	Trigger          string          `json:"trigger,omitempty"`
	Reason           string          `json:"reason,omitempty"`
	StartedAt        time.Time       `json:"startedAt,omitzero"`
	UpdatedAt        time.Time       `json:"updatedAt,omitzero"`
	AuditCutoff      time.Time       `json:"auditCutoff,omitzero"`
	TaskCutoff       time.Time       `json:"taskCutoff,omitzero"`
	LastScheduledDay string          `json:"lastScheduledDay,omitempty"`
	RunPolicy        RetentionPolicy `json:"runPolicy,omitzero"`
}

func (s RetentionState) active() bool    { return s.Status == "running" || s.Status == "pending" }
func (s RetentionState) resumable() bool { return s.Status == "paused" || s.Status == "failed" }
func (s RetentionState) canSchedule() bool {
	return s.Status == "idle" || s.Status == "success" || (s.Status == "paused" && s.Reason == "window" && s.Trigger == "scheduled")
}

// An operator who extends a retention period or disables a category must
// explicitly confirm any continuation using the old, more destructive cutoffs.
func (s RetentionState) policyHold(p RetentionPolicy) bool {
	protected := func(old, next int) bool { return old > 0 && (next == 0 || next > old) }
	return s.Status == "paused" && s.Reason == "window" && s.Trigger == "scheduled" &&
		(protected(s.RunPolicy.AuditDays, p.AuditDays) || protected(s.RunPolicy.TaskDays, p.TaskDays) || (s.RunPolicy.Extended && !p.Extended))
}

func (s RetentionState) validRun() bool {
	validCutoff := func(days int, cutoff time.Time) bool {
		if days == 0 {
			return cutoff.IsZero()
		}
		return !cutoff.IsZero() && cutoff.Before(s.StartedAt)
	}
	expectedExtended := s.RunPolicy.Extended && s.RunPolicy.TaskDays > 0
	if expectedExtended && !s.StartedAt.Equal(s.ExtendedAt) || !expectedExtended && !s.ExtendedAt.IsZero() {
		return false
	}
	return s.RunPolicy.valid() && !s.StartedAt.IsZero() && s.Table != "done" &&
		validCutoff(s.RunPolicy.AuditDays, s.AuditCutoff) && validCutoff(s.RunPolicy.TaskDays, s.TaskCutoff)
}

type RetentionView struct {
	Live       *RetentionMetrics `json:"live,omitempty"`
	Policy     RetentionPolicy   `json:"policy"`
	State      RetentionState    `json:"state"`
	ServerTime time.Time         `json:"serverTime"`
	NextRunAt  time.Time         `json:"nextRunAt,omitzero"`
}

// One controller per Panel database (protected by the Panel process lock).
// Commands and individual commits serialize here. Never sleep holding mu.
type RetentionController struct {
	traffic   foreground
	live      RetentionMetrics
	mu        sync.Mutex
	db        *store.Store
	tasks     *worker.Manager
	defaults  func() RetentionConfig
	backupID  string
	spaceBusy bool
	freeSpace func() (uint64, error)
	now       func() time.Time
}

func NewRetentionController(db *store.Store, tasks *worker.Manager, path string, defaults func() RetentionConfig) *RetentionController {
	c := &RetentionController{db: db, tasks: tasks, defaults: defaults, now: time.Now}
	if path != "" && path != ":memory:" {
		c.freeSpace = func() (uint64, error) { return diskAvailable(filepath.Dir(path)) }
	}
	return c
}

func (c *RetentionController) Policy() (RetentionPolicy, error) {
	raw, err := c.db.ReadSetting(policyKey)
	if err != nil {
		return RetentionPolicy{}, err
	}
	if raw == "" {
		cfg := c.defaults()
		return RetentionPolicy{Extended: true, Mode: "smart", Time: "02:00", AuditDays: cfg.AuditRetentionDays, TaskDays: cfg.TaskRetentionDays, BatchSize: 500, IntervalMS: 5, MaxMinutes: 30}, nil
	}
	var p RetentionPolicy
	if json.Unmarshal([]byte(raw), &p) != nil || !p.valid() {
		return p, ErrRetentionPolicy
	}
	return p, nil
}

func (c *RetentionController) SavePolicy(p RetentionPolicy) error {
	if !p.valid() {
		return ErrRetentionPolicy
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return c.db.SetSetting(policyKey, string(b))
}

func (c *RetentionController) save(s RetentionState) error {
	s.UpdatedAt = c.now()
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return c.db.SetSetting(store.RetentionStateKey, string(b))
}

func (c *RetentionController) activeTask(id string) (bool, string, error) {
	if id == "" {
		return false, "", nil
	}
	status, err := c.db.TaskStatus(id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", nil
	}
	return status == "running" || status == "pending", status, err
}

// Startup recovery marks interrupted worker tasks failed. Keep the last
// committed cursor, and require an operator to resume after an interruption.
func (c *RetentionController) state() (RetentionState, error) {
	var s RetentionState
	raw, err := c.db.ReadSetting(store.RetentionStateKey)
	if err != nil || raw == "" {
		return RetentionState{Status: "idle", RetentionCursor: store.RetentionCursor{Deleted: map[string]int64{}}}, err
	}
	if err = json.Unmarshal([]byte(raw), &s); err != nil {
		return s, err
	}
	if !s.active() && !s.resumable() && s.Status != "idle" && s.Status != "success" {
		return s, errors.New("invalid retention checkpoint")
	}
	if s.active() {
		active, status, err := c.activeTask(s.TaskID)
		if err != nil {
			return s, err
		}
		if !active {
			s.Status, s.Reason = "paused", "interrupted"
			if status == "cancelled" {
				s.Reason = "manual"
			}
			return s, c.save(s)
		}
	}
	return s, nil
}

func (c *RetentionController) View() (RetentionView, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var v RetentionView
	var err error
	if v.Policy, err = c.Policy(); err != nil {
		return v, err
	}
	if v.State, err = c.state(); err != nil {
		return v, err
	}
	now := c.now()
	v.ServerTime = now
	if v.State.active() {
		live := c.live
		v.Live = &live
	}
	if v.State.policyHold(v.Policy) {
		v.State.Reason = "policy"
	}
	if v.Policy.Enabled && v.State.canSchedule() {
		at, _ := time.Parse("15:04", v.Policy.Time)
		next := time.Date(now.Year(), now.Month(), now.Day(), at.Hour(), at.Minute(), 0, 0, now.Location())
		if now.Truncate(time.Minute).After(next) || v.State.LastScheduledDay >= now.Format(time.DateOnly) {
			next = next.AddDate(0, 0, 1)
		}
		v.NextRunAt = next
	}
	return v, nil
}

func (c *RetentionController) Pause() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, err := c.state()
	if err != nil {
		return err
	}
	if !s.active() {
		return ErrRetentionBusy
	}
	s.Status, s.Reason = "paused", "manual"
	if err = c.save(s); err != nil {
		return err
	}
	c.tasks.Cancel(s.TaskID)
	return nil
}

func (c *RetentionController) Discard() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, err := c.state()
	if err != nil {
		return err
	}
	if !s.resumable() {
		return ErrRetentionBusy
	}
	return c.save(RetentionState{Status: "idle", LastScheduledDay: s.LastScheduledDay, RetentionCursor: store.RetentionCursor{Deleted: map[string]int64{}}})
}

// Reserve the backup from submission through worker completion, including
// time spent waiting in the worker queue.
func (c *RetentionController) CreateBackupTask(task store.Task) (store.Task, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.spaceBusy {
		return task, ErrRetentionBusy
	}
	s, err := c.state()
	if err != nil {
		return task, err
	}
	busy, _, err := c.activeTask(c.backupID)
	if err != nil {
		return task, err
	}
	if busy || s.active() {
		return task, ErrRetentionBusy
	}
	task, err = c.db.CreateTask(task)
	if err == nil {
		c.backupID = task.ID
	}
	return task, err
}

func (c *RetentionController) Start(actor, lang string, resume bool) (store.Task, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.start(actor, lang, resume, false)
}

func (c *RetentionController) start(actor, lang string, resume, scheduled bool) (store.Task, error) {
	var task store.Task
	if c.spaceBusy {
		return task, ErrRetentionBusy
	}
	now := c.now()
	p, err := c.Policy()
	if err != nil {
		return task, err
	}
	if scheduled && (!p.Enabled || now.Format("15:04") != p.Time) {
		return task, nil
	}
	s, err := c.state()
	if err != nil {
		return task, err
	}
	if scheduled {
		if !s.canSchedule() || s.policyHold(p) || s.LastScheduledDay >= now.Format(time.DateOnly) {
			return task, nil
		}
		resume = s.resumable()
	}
	if (resume && !s.resumable()) || (!resume && s.Status != "idle" && s.Status != "success") {
		return task, ErrRetentionBusy
	}
	busy, _, err := c.activeTask(c.backupID)
	if err != nil {
		return task, err
	}
	if busy {
		return task, ErrRetentionBusy
	}
	if !resume {
		if !p.valid() {
			return task, ErrRetentionPolicy
		}
		plan := NewService(c.db, RetentionConfig{AuditRetentionDays: p.AuditDays, TaskRetentionDays: p.TaskDays}).Plan(now)
		s = RetentionState{RunPolicy: p, StartedAt: now, AuditCutoff: plan.AuditCutoff, TaskCutoff: plan.TaskCutoff, LastScheduledDay: s.LastScheduledDay, RetentionCursor: store.RetentionCursor{Deleted: map[string]int64{}}}
		if p.Extended && p.TaskDays > 0 {
			s.ExtendedAt = now
		}
	}
	if !s.validRun() {
		return task, ErrRetentionPolicy
	}
	s.Status, s.Trigger, s.Reason = "pending", "manual", ""
	if scheduled {
		s.Trigger = "scheduled"
		s.LastScheduledDay = now.Format(time.DateOnly)
	}
	task, err = c.db.CreateTask(store.Task{Type: "maintenance.retention.run", Target: target, Status: "pending", CreatedBy: actor})
	if err != nil {
		return task, err
	}
	s.TaskID = task.ID
	steps := cleanupSteps(lang)
	if !s.ExtendedAt.IsZero() {
		steps = append(steps, taskplan.Step{Target: target, Name: "cleanup-metadata", Title: i18n.Text(lang, "retention.metadata"), Order: 5})
	}
	if err = taskplan.StorePlan(c.db, task.ID, steps); err == nil {
		err = c.save(s)
	}
	if err == nil {
		action, key := "maintenance.retention.run", "api.retentionCleanupStarted"
		if resume {
			action, key = "maintenance.retention.resume", "retention.resume"
		}
		err = c.db.AddAudit(actor, action, target, "running", i18n.Text(lang, key))
	}
	if err == nil {
		deadline := now.Add(time.Duration(s.RunPolicy.MaxMinutes) * time.Minute)
		c.live = RetentionMetrics{}
		task, err = c.tasks.StartRetention(task, lang, func(ctx context.Context, logger worker.Logger) error {
			return c.run(ctx, logger, lang, s, steps, deadline)
		})
	}
	if err != nil {
		_ = c.db.UpdateTaskStatus(s.TaskID, "failed", i18n.Text(lang, "retention.failed"))
	}
	return task, err
}

func (c *RetentionController) tick() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.start("scheduler", "zh", false, true)
	return err
}

func (c *RetentionController) Schedule(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := c.tick(); err != nil && !errors.Is(err, ErrRetentionBusy) {
			log.Printf("retention scheduler: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
