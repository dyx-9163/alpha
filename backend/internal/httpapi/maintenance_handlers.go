package httpapi

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"aifar-deployment/backend/internal/i18n"
	"aifar-deployment/backend/internal/maintenance"
	"aifar-deployment/backend/internal/reclaim"
	"aifar-deployment/backend/internal/store"
	"aifar-deployment/backend/internal/worker"

	"github.com/go-chi/chi/v5"
)

func (a *API) maintenanceService() maintenance.Service {
	return maintenance.NewService(a.store, maintenance.RetentionConfig{
		AuditRetentionDays: a.cfg.AuditRetentionDays,
		TaskRetentionDays:  a.cfg.TaskRetentionDays,
	})
}

func (a *API) listDatabaseBackups(w http.ResponseWriter, r *http.Request) {
	backups, err := a.maintenanceService().ListDatabaseBackups(a.cfg.DatabaseBackupDir)
	respond(w, map[string]any{"items": backups, "backupDir": a.cfg.DatabaseBackupDir}, err)
}

func (a *API) downloadDatabaseBackup(w http.ResponseWriter, r *http.Request) {
	lang := languageFromRequest(r)
	backup, err := a.maintenanceService().GetDatabaseBackup(a.cfg.DatabaseBackupDir, chi.URLParam(r, "name"))
	if err != nil && isInvalidBackupNameError(err) {
		writeError(w, http.StatusBadRequest, "INVALID_BACKUP_NAME", i18n.Text(lang, "api.invalidDatabaseBackupName"), map[string]any{"error": err.Error()})
		return
	}
	if err != nil {
		if os.IsNotExist(err) {
			writeError(w, http.StatusNotFound, "BACKUP_NOT_FOUND", i18n.Text(lang, "api.databaseBackupNotFound"), nil)
			return
		}
		respond(w, nil, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": backup.Name}))
	w.Header().Set("X-AIFAR-Backup-SHA256", backup.SHA256)
	w.Header().Set("X-AIFAR-Backup-Size", strconv.FormatInt(backup.Size, 10))
	http.ServeFile(w, r, backup.Path)
}

func (a *API) verifyDatabaseBackup(w http.ResponseWriter, r *http.Request) {
	lang := languageFromRequest(r)
	name := chi.URLParam(r, "name")
	service := a.maintenanceService()
	if _, err := service.GetDatabaseBackup(a.cfg.DatabaseBackupDir, name); err != nil {
		if isInvalidBackupNameError(err) {
			writeError(w, http.StatusBadRequest, "INVALID_BACKUP_NAME", i18n.Text(lang, "api.invalidDatabaseBackupName"), map[string]any{"error": err.Error()})
			return
		}
		if os.IsNotExist(err) {
			writeError(w, http.StatusNotFound, "BACKUP_NOT_FOUND", i18n.Text(lang, "api.databaseBackupNotFound"), nil)
			return
		}
		respond(w, nil, err)
		return
	}
	actor := currentUser(r).Username
	taskType := "maintenance.database.backup.verify"
	task, err := a.store.CreateTask(store.Task{Type: taskType, Target: name, Status: "pending", CreatedBy: actor})
	if err != nil {
		respondTask(w, task, err)
		return
	}
	if err := a.storeTaskPlanOrDelete(task.ID, simpleTaskPlan(name, databaseBackupVerifySteps(lang))); err != nil {
		writeError(w, http.StatusInternalServerError, "MAINTENANCE_PLAN_STORE_FAILED", err.Error(), map[string]any{"target": name})
		return
	}
	task, err = a.tasks.StartExistingWithLanguage(task, lang, func(ctx context.Context, log worker.Logger) error {
		log.StartTarget(name)

		log.StartStep(name, "locate-backup", i18n.Text(lang, "maintenance.locateBackupStep"), 1)
		backup, err := service.GetDatabaseBackup(a.cfg.DatabaseBackupDir, name)
		if err != nil {
			log.FinishStep(name, "locate-backup", "failed", err.Error())
			log.FinishTarget(name, "failed", err.Error())
			return err
		}
		log.Info(i18n.Text(lang, "maintenance.backupLocated"), backup.Name, backup.Size, backup.SHA256)
		log.FinishStep(name, "locate-backup", "success", "")

		log.StartStep(name, "integrity-check", i18n.Text(lang, "maintenance.integrityCheckStep"), 2)
		if err := ctx.Err(); err != nil {
			log.FinishStep(name, "integrity-check", "cancelled", err.Error())
			log.FinishTarget(name, "cancelled", err.Error())
			return err
		}
		verification, err := service.VerifyDatabaseBackup(a.cfg.DatabaseBackupDir, name)
		if err != nil {
			log.FinishStep(name, "integrity-check", "failed", err.Error())
			log.FinishTarget(name, "failed", err.Error())
			return err
		}
		log.Info(i18n.Text(lang, "maintenance.integrityCheckResult"), verification.IntegrityCheck)
		if verification.IntegrityCheck != "ok" {
			err := fmt.Errorf("%s", i18n.Text(lang, "maintenance.backupVerificationFailed"))
			log.FinishStep(name, "integrity-check", "failed", verification.IntegrityCheck)
			log.FinishTarget(name, "failed", verification.IntegrityCheck)
			return err
		}
		log.FinishStep(name, "integrity-check", "success", "")

		log.StartStep(name, "schema-check", i18n.Text(lang, "maintenance.schemaCheckStep"), 3)
		if len(verification.MissingTables) > 0 {
			message := i18n.Text(lang, "maintenance.schemaCheckMissing", strings.Join(verification.MissingTables, ", "))
			log.Error("%s", message)
			log.FinishStep(name, "schema-check", "failed", message)
			log.FinishTarget(name, "failed", message)
			return fmt.Errorf("%s", message)
		}
		log.Info(i18n.Text(lang, "maintenance.schemaCheckOK"), len(verification.RequiredTables))
		log.FinishStep(name, "schema-check", "success", "")
		log.Info(i18n.Text(lang, "maintenance.backupVerificationCompleted"), verification.Backup.Name)
		log.FinishTarget(name, "success", "")
		return nil
	})
	if err == nil {
		a.audit(r, taskType, name, "running", i18n.Text(lang, "api.databaseBackupVerifyStarted"))
	}
	respondTask(w, task, err)
}

func (a *API) deleteDatabaseBackups(w http.ResponseWriter, r *http.Request) {
	lang := languageFromRequest(r)
	var req deleteDatabaseBackupsRequest
	if !decode(w, r, &req) {
		return
	}
	names := cleanStringIDs(req.Names)
	if len(names) == 0 {
		writeError(w, http.StatusBadRequest, "NAMES_REQUIRED", i18n.Text(lang, "api.databaseBackupNamesRequired"), nil)
		return
	}
	record, err := reclaim.Read(a.cfg.DatabasePath)
	if err != nil {
		writeSpaceError(w, r, err)
		return
	}
	for _, name := range names {
		if record.Protects(name) {
			writeError(w, http.StatusConflict, "SPACE_BACKUP_RETAINED", i18n.Text(lang, "space.retained"), nil)
			return
		}
	}
	deleted, deletedNames, err := a.maintenanceService().DeleteDatabaseBackups(a.cfg.DatabaseBackupDir, names)
	if err != nil && isInvalidBackupNameError(err) {
		writeError(w, http.StatusBadRequest, "INVALID_BACKUP_NAME", i18n.Text(lang, "api.invalidDatabaseBackupName"), map[string]any{"error": err.Error()})
		return
	}
	if err == nil {
		a.audit(r, "maintenance.database.backup.delete", strings.Join(deletedNames, ","), "success", i18n.Text(lang, "api.databaseBackupsDeleted", deleted))
	}
	respond(w, map[string]any{"deleted": deleted, "names": deletedNames}, err)
}

func (a *API) previewLightBackup(w http.ResponseWriter, r *http.Request) {
	plan, err := a.space.LightPreview(r.Context())
	if err != nil {
		writeError(w, 409, "LIGHT_PREVIEW_FAILED", i18n.Text(languageFromRequest(r), "maintenance.lightPreviewFailed"), nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, plan)
}

func (a *API) runLightBackup(w http.ResponseWriter, r *http.Request) {
	p, err := a.retention.Policy()
	q := r.URL.Query()
	if err != nil || q.Get("auditDays") != strconv.Itoa(p.AuditDays) || q.Get("taskDays") != strconv.Itoa(p.TaskDays) || q.Get("confirm") != "true" {
		writeError(w, 409, "LIGHT_POLICY_CHANGED", i18n.Text(languageFromRequest(r), "maintenance.lightPreviewFailed"), nil)
		return
	}
	a.submitDatabaseBackup(w, r, &p)
}

func (a *API) runDatabaseBackup(w http.ResponseWriter, r *http.Request) {
	a.submitDatabaseBackup(w, r, nil)
}

func (a *API) submitDatabaseBackup(w http.ResponseWriter, r *http.Request, light *maintenance.RetentionPolicy) {
	lang := languageFromRequest(r)
	target := "control-plane"
	service := a.maintenanceService()
	actor := currentUser(r).Username
	taskType := "maintenance.database.backup"
	if light != nil {
		taskType += ".light"
	}
	task, err := a.retention.CreateBackupTask(store.Task{Type: taskType, Target: target, Status: "pending", CreatedBy: actor})
	if err != nil {
		writeRetentionError(w, r, err)
		return
	}
	if err := a.storeTaskPlanOrDelete(task.ID, simpleTaskPlan(target, databaseBackupSteps(lang))); err != nil {
		writeError(w, http.StatusInternalServerError, "MAINTENANCE_PLAN_STORE_FAILED", err.Error(), map[string]any{"target": target})
		return
	}
	task, err = a.tasks.StartExistingWithLanguage(task, lang, func(ctx context.Context, log worker.Logger) error {
		log.StartTarget(target)

		log.StartStep(target, "prepare-backup", i18n.Text(lang, "maintenance.prepareBackupStep"), 1)
		if err := ctx.Err(); err != nil {
			log.FinishStep(target, "prepare-backup", "cancelled", err.Error())
			log.FinishTarget(target, "cancelled", err.Error())
			return err
		}
		log.Info(i18n.Text(lang, "maintenance.backupDir"), a.cfg.DatabaseBackupDir)
		log.FinishStep(target, "prepare-backup", "success", "")

		log.StartStep(target, "backup-database", i18n.Text(lang, "maintenance.backupDatabaseStep"), 2)
		var backup maintenance.DatabaseBackup
		var err error
		if light == nil {
			backup, err = service.BackupDatabase(a.cfg.DatabaseBackupDir, time.Now())
		} else {
			log.Info(i18n.Text(lang, "maintenance.lightScope"), light.AuditDays, light.TaskDays)
			var estimate maintenance.LightEstimate
			estimate, err = a.space.LightPreview(ctx)
			if err == nil && (estimate.AuditDays != light.AuditDays || estimate.TaskDays != light.TaskDays) {
				err = maintenance.ErrRetentionPolicy
			}
			if err == nil {
				backup, err = maintenance.CreateLight(ctx, a.store, a.cfg.DatabaseBackupDir, estimate, time.Now())
			}
			switch {
			case errors.Is(err, maintenance.ErrLightSpace):
				err = errors.New(i18n.Text(lang, "maintenance.lightSpace"))
			case errors.Is(err, maintenance.ErrRetentionPolicy):
				err = errors.New(i18n.Text(lang, "maintenance.lightPreviewFailed"))
			case err != nil && ctx.Err() == nil:
				err = errors.New(i18n.Text(lang, "maintenance.lightFailed"))
			}
		}
		if err != nil {
			log.FinishStep(target, "backup-database", "failed", err.Error())
			log.FinishTarget(target, "failed", err.Error())
			return err
		}
		log.Info(i18n.Text(lang, "maintenance.backupCreated"), backup.Path)
		log.FinishStep(target, "backup-database", "success", "")

		log.StartStep(target, "verify-backup", i18n.Text(lang, "maintenance.verifyBackupStep"), 3)
		log.Info(i18n.Text(lang, "maintenance.backupVerified"), backup.Size, backup.SHA256)
		log.FinishStep(target, "verify-backup", "success", "")
		log.FinishTarget(target, "success", "")
		return nil
	})
	if err == nil {
		if light != nil {
			a.audit(r, taskType, target, "running", fmt.Sprintf(i18n.Text(lang, "maintenance.lightScope"), light.AuditDays, light.TaskDays))
		} else {
			a.audit(r, taskType, target, "running", i18n.Text(lang, "api.databaseBackupStarted"))
		}
	} else {
		_ = a.store.UpdateTaskStatus(task.ID, "failed", err.Error())
	}
	respondTask(w, task, err)
}

func databaseBackupVerifySteps(lang string) []simpleTaskStep {
	return []simpleTaskStep{
		{"locate-backup", i18n.Text(lang, "maintenance.locateBackupStep")},
		{"integrity-check", i18n.Text(lang, "maintenance.integrityCheckStep")},
		{"schema-check", i18n.Text(lang, "maintenance.schemaCheckStep")},
	}
}

func databaseBackupSteps(lang string) []simpleTaskStep {
	return []simpleTaskStep{
		{"prepare-backup", i18n.Text(lang, "maintenance.prepareBackupStep")},
		{"backup-database", i18n.Text(lang, "maintenance.backupDatabaseStep")},
		{"verify-backup", i18n.Text(lang, "maintenance.verifyBackupStep")},
	}
}

func isInvalidBackupNameError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "backup name is required") ||
		strings.Contains(msg, "invalid backup name") ||
		strings.Contains(msg, "escapes backup directory")
}
