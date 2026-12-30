package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"aifar-deployment/backend/internal/i18n"
	"aifar-deployment/backend/internal/store"
)

const (
	operationLockMutation = "mutate"
	operationLockTTL      = time.Hour
)

type operationLockSpec struct {
	Scope      string
	ResourceID string
	Operation  string
	Metadata   string
}

var errMySQLClusterLockIdentity = errors.New("MySQL cluster mutation requires a raw clusterId")

func (a *API) acquireTaskOperationLocks(w http.ResponseWriter, lang string, task store.Task, specs []operationLockSpec) ([]store.OperationLock, bool) {
	locks, err := a.lockTaskOperations(task, specs)
	if err != nil {
		writeOperationLockError(w, lang, err)
		return nil, false
	}
	return locks, true
}

func (a *API) lockTaskOperations(task store.Task, specs []operationLockSpec) ([]store.OperationLock, error) {
	locks := make([]store.OperationLock, 0, len(specs))
	seen := map[string]bool{}
	for _, spec := range specs {
		spec.Scope = strings.TrimSpace(spec.Scope)
		spec.ResourceID = strings.TrimSpace(spec.ResourceID)
		spec.Operation = strings.TrimSpace(spec.Operation)
		if spec.Operation == "" {
			spec.Operation = operationLockMutation
		}
		if spec.Scope == "" || spec.ResourceID == "" {
			continue
		}
		key := spec.Scope + "\x00" + spec.ResourceID + "\x00" + spec.Operation
		if seen[key] {
			continue
		}
		seen[key] = true
		lock, err := a.store.AcquireOperationLock(store.OperationLock{
			Scope:       spec.Scope,
			ResourceID:  spec.ResourceID,
			Operation:   spec.Operation,
			OwnerTaskID: task.ID,
			Owner:       task.CreatedBy,
			ExpiresAt:   time.Now().UTC().Add(operationLockTTL),
			Metadata:    spec.Metadata,
		})
		if err != nil {
			a.releaseOperationLocks(locks)
			_ = a.store.DeleteTask(task.ID)
			return nil, err
		}
		locks = append(locks, lock)
	}
	return locks, nil
}

func writeOperationLockError(w http.ResponseWriter, lang string, err error) {
	var conflict store.OperationLockConflict
	if errors.As(err, &conflict) {
		writeError(w, http.StatusConflict, "OPERATION_LOCKED", i18n.Text(lang, "api.operationLocked", conflict.Lock.ResourceID), map[string]any{
			"scope":       conflict.Lock.Scope,
			"resourceId":  conflict.Lock.ResourceID,
			"operation":   conflict.Lock.Operation,
			"ownerTaskId": conflict.Lock.OwnerTaskID,
			"expiresAt":   conflict.Lock.ExpiresAt,
		})
		return
	}
	writeError(w, http.StatusInternalServerError, "OPERATION_LOCK_FAILED", err.Error(), nil)
}

func (a *API) releaseOperationLocks(locks []store.OperationLock) {
	for _, lock := range locks {
		_, _ = a.store.ReleaseOperationLock(lock.ID)
	}
}

func serverConfigOperationLockSpec(action, serverID string) operationLockSpec {
	return operationLockSpec{
		Scope: "server-config", ResourceID: serverID, Operation: operationLockMutation,
		Metadata: operationLockMetadata(map[string]any{"action": action, "serverId": serverID}),
	}
}

func appInstallOperationLockSpecs(app string, serverIDs []string) []operationLockSpec {
	family := lifecycleAppFamily(app)
	specs := make([]operationLockSpec, 0, len(serverIDs))
	for _, serverID := range serverIDs {
		serverID = strings.TrimSpace(serverID)
		if serverID == "" {
			continue
		}
		specs = append(specs, operationLockSpec{
			Scope:      "app-target",
			ResourceID: family + ":" + serverID,
			Operation:  operationLockMutation,
			Metadata: operationLockMetadata(map[string]any{
				"action":   "install",
				"app":      app,
				"serverId": serverID,
			}),
		})
	}
	return specs
}

func credentialOperationLockSpecs(action, credentialID string) []operationLockSpec {
	credentialID = strings.TrimSpace(credentialID)
	if credentialID == "" {
		return nil
	}
	return []operationLockSpec{{
		Scope: "credential", ResourceID: credentialID, Operation: operationLockMutation,
		Metadata: operationLockMetadata(map[string]any{"action": action, "credentialId": credentialID}),
	}}
}

func appInstanceOperationLockSpecs(action string, instances []store.AppInstance) []operationLockSpec {
	specs := make([]operationLockSpec, 0, len(instances))
	for _, instance := range instances {
		if strings.TrimSpace(instance.ID) == "" {
			continue
		}
		specs = append(specs, operationLockSpec{
			Scope:      "app-instance",
			ResourceID: instance.ID,
			Operation:  operationLockMutation,
			Metadata: operationLockMetadata(map[string]any{
				"action":     action,
				"app":        instance.App,
				"instanceId": instance.ID,
				"serverId":   instance.ServerID,
			}),
		})
	}
	return specs
}

func aifarRuntimeMutationLockSpec(action string, instance store.AppInstance) operationLockSpec {
	return operationLockSpec{
		Scope:      "aifar-runtime",
		ResourceID: instance.ID,
		Operation:  operationLockMutation,
		Metadata: operationLockMetadata(map[string]any{
			"action":     strings.TrimSpace(action),
			"instanceId": instance.ID,
			"serverId":   instance.ServerID,
		}),
	}
}

func mysqlBackupOperationLockSpecs(instance store.AppInstance) []operationLockSpec {
	if clusterID := mysqlClusterID(instance); clusterID != "" && strings.EqualFold(strings.TrimSpace(instance.Topology), "innodb-cluster") {
		return []operationLockSpec{{
			Scope: "app-cluster", ResourceID: clusterID, Operation: operationLockMutation,
			Metadata: operationLockMetadata(map[string]any{"action": "mysql-backup", "app": "mysql", "clusterId": clusterID}),
		}}
	}
	return appInstanceOperationLockSpecs("mysql-backup", []store.AppInstance{instance})
}

func mysqlClusterOperationLockSpecs(action string, instance store.AppInstance) []operationLockSpec {
	if clusterID := mysqlClusterID(instance); clusterID != "" && strings.EqualFold(strings.TrimSpace(instance.Topology), "innodb-cluster") {
		return []operationLockSpec{{
			Scope: "app-cluster", ResourceID: clusterID, Operation: operationLockMutation,
			Metadata: operationLockMetadata(map[string]any{"action": action, "app": "mysql", "clusterId": clusterID}),
		}}
	}
	return appInstanceOperationLockSpecs(action, []store.AppInstance{instance})
}

// appMutationOperationLockSpecs keeps every mutation for a MySQL cluster on
// its one authoritative raw-cluster lock. Other applications and standalone
// MySQL retain their existing per-instance serialization.
func appMutationOperationLockSpecs(action string, instances []store.AppInstance) []operationLockSpec {
	specs := make([]operationLockSpec, 0, len(instances))
	seenClusters := map[string]bool{}
	for _, instance := range instances {
		if strings.EqualFold(strings.TrimSpace(instance.App), "mysql") && strings.EqualFold(strings.TrimSpace(instance.Topology), "innodb-cluster") {
			clusterID := mysqlClusterID(instance)
			if clusterID != "" && !seenClusters[clusterID] {
				seenClusters[clusterID] = true
				specs = append(specs, mysqlClusterOperationLockSpecs(action, instance)...)
			}
			continue
		}
		specs = append(specs, appInstanceOperationLockSpecs(action, []store.AppInstance{instance})...)
	}
	return specs
}

// validatedAppMutationOperationLockSpecs refuses an InnoDB Cluster mutation
// when the persisted instance metadata does not contain one raw string
// clusterId. Falling back to an instance lock would break cross-member lock
// closure for destructive operations.
func validatedAppMutationOperationLockSpecs(action string, instances []store.AppInstance) ([]operationLockSpec, error) {
	for _, instance := range instances {
		if strings.EqualFold(strings.TrimSpace(instance.App), "mysql") && strings.EqualFold(strings.TrimSpace(instance.Topology), "innodb-cluster") && mysqlClusterID(instance) == "" {
			return nil, errMySQLClusterLockIdentity
		}
	}
	return appMutationOperationLockSpecs(action, instances), nil
}

func operationLockMetadata(fields map[string]any) string {
	data, err := json.Marshal(fields)
	if err != nil {
		return "{}"
	}
	return string(data)
}
