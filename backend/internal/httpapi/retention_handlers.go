package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"aifar-deployment/backend/internal/i18n"
	"aifar-deployment/backend/internal/maintenance"
)

func (a *API) StartRetentionScheduler(ctx context.Context) { go a.retention.Schedule(ctx) }

// Stream lifetimes do not represent foreground SQLite demand.
func (a *API) retentionTraffic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if !strings.HasSuffix(path, "/events") && !strings.HasSuffix(path, "/ws") && !strings.HasPrefix(path, "/api/v2/health") {
			defer a.retention.Foreground(r.Method != http.MethodGet && r.Method != http.MethodHead)()
		}
		next.ServeHTTP(w, r)
	})
}

func writeRetentionError(w http.ResponseWriter, r *http.Request, err error) {
	lang := languageFromRequest(r)
	switch {
	case errors.Is(err, maintenance.ErrRetentionBusy):
		writeError(w, http.StatusConflict, "RETENTION_BUSY", i18n.Text(lang, "retention.conflict"), nil)
	case errors.Is(err, maintenance.ErrRetentionPolicy):
		writeError(w, http.StatusBadRequest, "INVALID_RETENTION_POLICY", i18n.Text(lang, "retention.invalid"), nil)
	default:
		writeError(w, http.StatusInternalServerError, "RETENTION_FAILED", i18n.Text(lang, "retention.failed"), nil)
	}
}

func (a *API) getRetention(w http.ResponseWriter, r *http.Request) {
	v, err := a.retention.View()
	if err != nil {
		writeRetentionError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (a *API) putRetention(w http.ResponseWriter, r *http.Request) {
	// False and zero are meaningful. Do not silently disable a category when
	// a client omits the corresponding field or sends null.
	var req struct {
		Extended   bool   `json:"extended"`
		Mode       string `json:"mode"`
		Enabled    *bool  `json:"enabled"`
		AuditDays  *int   `json:"auditDays"`
		TaskDays   *int   `json:"taskDays"`
		Time       string `json:"time"`
		BatchSize  int    `json:"batchSize"`
		IntervalMS *int   `json:"intervalMs"`
		MaxMinutes int    `json:"maxMinutes"`
	}
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF || req.Enabled == nil || req.AuditDays == nil || req.TaskDays == nil || req.IntervalMS == nil {
		writeRetentionError(w, r, maintenance.ErrRetentionPolicy)
		return
	}
	p := maintenance.RetentionPolicy{Extended: req.Extended, Mode: req.Mode, Enabled: *req.Enabled, Time: req.Time, AuditDays: *req.AuditDays, TaskDays: *req.TaskDays, BatchSize: req.BatchSize, IntervalMS: *req.IntervalMS, MaxMinutes: req.MaxMinutes}
	if err := a.retention.SavePolicy(p); err != nil {
		writeRetentionError(w, r, err)
		return
	}
	mode := p.Mode
	if mode == "" {
		mode = "conservative"
	}
	a.audit(r, "maintenance.retention.policy", "control-plane", "success", i18n.Text(languageFromRequest(r), "retention.policy", p.Enabled, p.Time, p.AuditDays, p.TaskDays, p.BatchSize, p.IntervalMS, p.MaxMinutes, mode, p.Extended))
	a.getRetention(w, r)
}

func (a *API) pauseRetention(w http.ResponseWriter, r *http.Request) {
	if err := a.retention.Pause(); err != nil {
		writeRetentionError(w, r, err)
		return
	}
	a.audit(r, "maintenance.retention.pause", "control-plane", "success", i18n.Text(languageFromRequest(r), "retention.manual"))
	a.getRetention(w, r)
}

func (a *API) discardRetention(w http.ResponseWriter, r *http.Request) {
	if err := a.retention.Discard(); err != nil {
		writeRetentionError(w, r, err)
		return
	}
	a.audit(r, "maintenance.retention.discard", "control-plane", "success", i18n.Text(languageFromRequest(r), "retention.discard"))
	a.getRetention(w, r)
}

func (a *API) runRetentionCleanup(w http.ResponseWriter, r *http.Request) {
	a.startRetention(w, r, false)
}

func (a *API) resumeRetention(w http.ResponseWriter, r *http.Request) {
	a.startRetention(w, r, true)
}

func (a *API) startRetention(w http.ResponseWriter, r *http.Request, resume bool) {
	task, err := a.retention.Start(currentUser(r).Username, languageFromRequest(r), resume)
	if err != nil {
		writeRetentionError(w, r, err)
		return
	}
	respondTask(w, task, nil)
}
