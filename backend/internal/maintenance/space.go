package maintenance

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"aifar-deployment/backend/internal/i18n"
	"aifar-deployment/backend/internal/rbac"
	"aifar-deployment/backend/internal/reclaim"
	"aifar-deployment/backend/internal/store"
)

const reserve = 256 << 20

type SpaceReport struct {
	FileBytes       int64     `json:"fileBytes"`
	FreeBytes       uint64    `json:"freeBytes"`
	ReusableBytes   int64     `json:"reusableBytes"`
	EstimatedBytes  int64     `json:"estimatedBytes"`
	RequiredBytes   int64     `json:"requiredBytes"`
	WALBytes        int64     `json:"walBytes"`
	BackupBytes     int64     `json:"backupBytes"`
	BackupFreeBytes uint64    `json:"backupFreeBytes"`
	BackupDir       string    `json:"backupDir"`
	CanArchive      bool      `json:"canArchive"`
	Recommended     bool      `json:"recommended"`
	CheckedAt       time.Time `json:"checkedAt"`
	Blocker         string    `json:"blocker,omitempty"`
}

type SpaceView struct {
	Report    SpaceReport         `json:"report"`
	Operation *reclaim.Operation  `json:"operation,omitempty"`
	History   []reclaim.Operation `json:"history"`
}

type TableReport struct {
	At            time.Time          `json:"at"`
	Tables        []store.TableUsage `json:"tables"`
	PreviousAt    time.Time          `json:"previousAt,omitzero"`
	PreviousBytes map[string]int64   `json:"previousBytes,omitempty"`
}

type SpaceController struct {
	analysis      sync.Mutex
	lastAt        time.Time
	lastBytes     map[string]int64
	retention     *RetentionController
	path, backups string
	mu            sync.Mutex
	writers       int
	active        bool
	releasing     bool
	admins        map[string]int
	op            reclaim.Operation
}

func NewSpaceController(retention *RetentionController, path, backups string) *SpaceController {
	return &SpaceController{retention: retention, path: path, backups: backups}
}

// Writes admitted before the maintenance gate closes must finish first.
func (c *SpaceController) Admit(write bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active {
		return false
	}
	if write {
		c.writers++
	}
	return true
}

func (c *SpaceController) Done() {
	c.mu.Lock()
	c.writers--
	c.mu.Unlock()
}

func (c *SpaceController) Progress() (reclaim.Operation, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.op, c.active
}

func (c *SpaceController) AllowedDuringMaintenance(userID string, version int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.admins[userID]
	return ok && v == version
}

func (c *SpaceController) progress(op reclaim.Operation) {
	c.mu.Lock()
	c.op = op
	c.mu.Unlock()
}

// Analyze only on explicit request. Participate in the maintenance gate
// across all read slices so a file swap cannot split a sample.
func (c *SpaceController) Tables(ctx context.Context) (TableReport, error) {
	var report TableReport
	if !c.analysis.TryLock() {
		return report, reclaim.ErrConflict
	}
	defer c.analysis.Unlock()
	if !c.Admit(true) {
		return report, reclaim.ErrConflict
	}
	defer c.Done()
	p, err := c.retention.Policy()
	if err != nil {
		return report, err
	}
	now := c.retention.now()
	plan := NewService(c.retention.db, RetentionConfig{AuditRetentionDays: p.AuditDays, TaskRetentionDays: p.TaskDays}).Plan(now)
	var extendedAt time.Time
	if p.Extended {
		extendedAt = now
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	tables, err := c.retention.db.TableUsage(ctx, plan.AuditCutoff, plan.TaskCutoff, extendedAt)
	if err != nil {
		return report, err
	}
	report = TableReport{At: now, Tables: tables, PreviousAt: c.lastAt, PreviousBytes: c.lastBytes}
	c.lastAt = now
	c.lastBytes = make(map[string]int64, len(tables))
	for _, table := range tables {
		c.lastBytes[table.Name] = table.Bytes
	}
	return report, nil
}

func (c *SpaceController) available() (uint64, error) { return diskAvailable(filepath.Dir(c.path)) }

func (c *SpaceController) archiveInfo(report *SpaceReport) {
	if c.backups == "" {
		return
	}
	location := filepath.Clean(c.backups)
	for {
		st, err := os.Stat(location)
		if err == nil && st.IsDir() {
			break
		}
		if !errors.Is(err, os.ErrNotExist) || location == filepath.Dir(location) {
			return
		}
		location = filepath.Dir(location)
	}
	files, err := filepath.Glob(filepath.Join(c.backups, "aifar-control-plane-*.db"))
	if err != nil {
		return
	}
	for _, name := range files {
		if info, e := os.Lstat(name); e == nil && info.Mode().IsRegular() {
			report.BackupBytes += info.Size()
		}
	}
	free, err := diskAvailable(location)
	if err != nil {
		return
	}
	report.BackupFreeBytes = free
	required := report.FileBytes + report.WALBytes + reserve
	if sameVolume(filepath.Dir(c.path), location) {
		required += report.RequiredBytes
	}
	report.CanArchive = free >= uint64(required)
}

func (c *SpaceController) inspect(ctx context.Context) (SpaceReport, error) {
	var r SpaceReport
	st, err := os.Lstat(c.path)
	if err != nil || !st.Mode().IsRegular() {
		return r, reclaim.ErrConflict
	}
	usage, err := c.retention.db.SQLiteUsage(ctx)
	if err != nil {
		return r, err
	}
	r.FileBytes = st.Size()
	if wal, e := os.Lstat(c.path + "-wal"); e == nil {
		if !wal.Mode().IsRegular() {
			return r, reclaim.ErrConflict
		}
		r.WALBytes = wal.Size()
	} else if !errors.Is(e, os.ErrNotExist) {
		return r, e
	}
	r.ReusableBytes = usage.Reusable()
	r.EstimatedBytes = usage.Pages*usage.PageSize - r.ReusableBytes
	r.RequiredBytes = r.EstimatedBytes + max(reserve, r.EstimatedBytes/4) + r.WALBytes
	r.FreeBytes, err = c.available()
	if err != nil {
		return r, err
	}
	r.CheckedAt = time.Now()
	r.Recommended = usage.Recommended()
	r.BackupDir = c.backups
	c.archiveInfo(&r)
	return r, nil
}

// Periodic detection uses page metadata only. Full integrity and data checks
// run in the maintenance worker, never when opening the settings page.
func (c *SpaceController) View(ctx context.Context, lang string) (SpaceView, error) {
	var v SpaceView
	report, err := c.inspect(ctx)
	if err != nil {
		return v, err
	}
	rec, err := reclaim.Read(c.path)
	if err != nil {
		return v, err
	}
	v.History = append([]reclaim.Operation{}, rec.History...)
	op := rec.Operation
	if current, _ := c.Progress(); current.ID != "" {
		op = current
	}
	if op.ID != "" {
		v.Operation = &op
	}
	raw, err := c.retention.db.ReadSetting(store.RetentionStateKey)
	if err != nil {
		return v, err
	}
	switch {
	case !cursorIdle(raw):
		report.Blocker = i18n.Text(lang, "space.retention")
	case op.Retained:
		report.Blocker = i18n.Text(lang, "space.retained")
	case op.Status == "running" || op.Status == "recovery_required":
		report.Blocker = i18n.Text(lang, "space.busy")
	case report.ReusableBytes <= 0:
		report.Blocker = i18n.Text(lang, "space.empty")
	case report.FreeBytes < uint64(report.RequiredBytes):
		report.Blocker = i18n.Text(lang, "space.insufficient")
	}
	v.Report = report
	return v, nil
}

func (c *SpaceController) begin(op reclaim.Operation) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active || c.releasing || c.writers > 0 {
		return reclaim.ErrConflict
	}
	users, err := c.retention.db.ListUsers()
	if err != nil {
		return err
	}
	c.admins = map[string]int{}
	for _, u := range users {
		if rbac.Allows(u.Role, rbac.SettingsManage) {
			c.admins[u.ID] = u.TokenVersion
		}
	}
	c.active = true
	c.op = op
	return nil
}

func (c *SpaceController) end(op reclaim.Operation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.op = op
	if op.Status != "recovery_required" {
		c.active = false
		c.admins = nil
	}
}

func (c *SpaceController) Release(id, actor, lang string) error {
	c.mu.Lock()
	if c.active || c.releasing {
		c.mu.Unlock()
		return reclaim.ErrConflict
	}
	// Unlinking a very large file can take time. Do not keep the request
	// admission mutex locked while the filesystem reclaims its blocks.
	c.releasing = true
	c.mu.Unlock()
	defer func() { c.mu.Lock(); c.releasing = false; c.mu.Unlock() }()
	db := c.retention.db
	if err := store.VerifySpaceRelease(c.path, actor, id); err != nil {
		return reclaim.ErrConflict
	}
	r, err := reclaim.Release(c.path, c.backups, id, c.available)
	if err != nil {
		return err
	}
	c.progress(r.Operation)
	return db.AddAudit(actor, "maintenance.space.release", target, "success", i18n.Text(lang, "space.released", id))
}
