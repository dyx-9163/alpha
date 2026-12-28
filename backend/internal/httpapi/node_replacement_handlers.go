package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"aifar-deployment/backend/internal/i18n"
	"aifar-deployment/backend/internal/servers/nodereplace"
	"aifar-deployment/backend/internal/store"
	"aifar-deployment/backend/internal/worker"

	"github.com/go-chi/chi/v5"
)

func (a *API) replaceServerNode(w http.ResponseWriter, r *http.Request) {
	lang := languageFromRequest(r)
	sourceID := chi.URLParam(r, "id")
	var request struct {
		TargetServerID string `json:"targetServerId"`
		ConsumersReady bool   `json:"consumersReady"`
	}
	if !decode(w, r, &request) {
		return
	}
	if !request.ConsumersReady {
		writeError(w, http.StatusBadRequest, "NODE_REPLACEMENT_CONFIRMATION_REQUIRED", i18n.Text(lang, "servers.replace.confirmation"), nil)
		return
	}
	targetID := strings.TrimSpace(request.TargetServerID)
	plan, err := a.nodeReplacement.Plan(sourceID, targetID)
	if err != nil {
		switch {
		case errors.Is(err, nodereplace.ErrTarget), errors.Is(err, nodereplace.ErrScope):
			writeError(w, http.StatusUnprocessableEntity, "NODE_REPLACEMENT_INVALID", i18n.Text(lang, err.Error()), nil)
		case errors.Is(err, store.ErrNodeReplacementConflict):
			writeError(w, http.StatusConflict, "NODE_REPLACEMENT_CONFLICT", i18n.Text(lang, "servers.replace.conflict"), nil)
		default:
			writeError(w, http.StatusInternalServerError, "NODE_REPLACEMENT_PLAN_FAILED", i18n.Text(lang, "servers.replace.failed"), nil)
		}
		return
	}
	specs, err := validatedAppMutationOperationLockSpecs(nodereplace.TaskType, plan.Instances())
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "NODE_REPLACEMENT_INVALID", i18n.Text(lang, "servers.replace.unsupportedScope"), nil)
		return
	}
	for _, app := range []string{"mysql", "nacos", "redis"} {
		specs = append(specs, appInstallOperationLockSpecs(app, plan.ServerIDs())...)
	}
	for _, serverID := range plan.ServerIDs() {
		specs = append(specs, operationLockSpec{Scope: nodereplace.ServerLockScope, ResourceID: serverID})
	}
	steps := make([]simpleTaskStep, 0, len(nodereplace.StepNames))
	for _, step := range nodereplace.StepNames {
		steps = append(steps, simpleTaskStep{name: step, title: i18n.Text(lang, nodereplace.TaskType+"."+step)})
	}
	actor := currentUser(r).Username
	task, startErr, started := a.startSimplePlannedTaskWithLocks(w, nodereplace.TaskType, sourceID, actor, lang, targetID, steps, specs,
		func(ctx context.Context, log worker.Logger) error {
			err := a.nodeReplacement.Run(ctx, plan, lang, log)
			status, key := "success", "servers.replace.completed"
			if err != nil {
				status, key = "failed", "servers.replace.failed"
				if errors.Is(err, context.Canceled) {
					status, key = "cancelled", "servers.replace.cancelled"
				}
			}
			_ = a.store.AddAudit(actor, nodereplace.TaskType, sourceID+" -> "+targetID, status, i18n.Text(lang, key))
			return err
		})
	if !started {
		return
	}
	if startErr == nil {
		a.audit(r, nodereplace.TaskType, sourceID+" -> "+targetID, "accepted", i18n.Text(lang, "servers.replace.queued"))
	}
	respondTask(w, task, startErr)
}

func (a *API) lockServerRecord(w http.ResponseWriter, r *http.Request, id string) (func(), bool) {
	if id == "" {
		return func() {}, true
	}
	lang := languageFromRequest(r)
	lock, err := a.store.AcquireOperationLock(store.OperationLock{
		Scope: nodereplace.ServerLockScope, ResourceID: id, Operation: operationLockMutation,
		Owner: currentUser(r).Username, ExpiresAt: time.Now().Add(time.Minute),
	})
	if err != nil {
		var conflict store.OperationLockConflict
		if errors.As(err, &conflict) {
			writeError(w, http.StatusConflict, "OPERATION_LOCKED", i18n.Text(lang, "api.operationLocked", id), nil)
		} else {
			writeError(w, http.StatusInternalServerError, "OPERATION_LOCK_FAILED", i18n.Text(lang, "servers.replace.failed"), nil)
		}
		return nil, false
	}
	return func() { _, _ = a.store.ReleaseOperationLock(lock.ID) }, true
}
