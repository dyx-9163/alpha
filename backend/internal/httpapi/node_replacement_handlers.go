package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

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
		specs = append(specs, serverConfigOperationLockSpec(nodereplace.TaskType, serverID))
	}
	names := plan.StepNames()
	steps := make([]simpleTaskStep, 0, len(names))
	for _, step := range names {
		steps = append(steps, simpleTaskStep{name: step, title: i18n.Text(lang, nodereplace.TaskType+"."+step)})
	}
	actor := currentUser(r).Username
	task, startErr, started := a.startSimplePlannedTaskWithLocks(w, nodereplace.TaskType, sourceID, actor, lang, targetID, steps, specs,
		func(ctx context.Context, log worker.Logger) error {
			err := a.nodeReplacement.Run(ctx, plan, lang, log)
			status, key := "success", "servers.replace.completed"
			if plan.MovesRouter() {
				key = "servers.replace.completedWithRouter"
			}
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
