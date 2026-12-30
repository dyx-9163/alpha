package httpapi

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	retentionURL        = "/api/v2/maintenance/retention"
	retentionPolicyJSON = `{"enabled":true,"time":"03:15","auditDays":45,"taskDays":7,"batchSize":10,"intervalMs":25,"maxMinutes":20}`
)

type retentionHTTPResponse struct {
	Policy     map[string]any `json:"policy"`
	ServerTime time.Time      `json:"serverTime"`
	NextRunAt  time.Time      `json:"nextRunAt"`
	State      struct {
		Status  string           `json:"status"`
		TaskID  string           `json:"taskId"`
		Trigger string           `json:"trigger"`
		Reason  string           `json:"reason"`
		Scanned int64            `json:"scanned"`
		Deleted map[string]int64 `json:"deleted"`
	} `json:"state"`
	TaskID string `json:"taskId"`
	Status string `json:"status"`
}

func retentionHTTP(t *testing.T, api *API, token, method, path, body string, want int) retentionHTTPResponse {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	api.Router().ServeHTTP(rec, req)
	if rec.Code != want {
		t.Fatalf("%s %s: got %d, want %d: %s", method, path, rec.Code, want, rec.Body.String())
	}
	var result retentionHTTPResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("%s %s: invalid JSON: %v", method, path, err)
	}
	switch want {
	case http.StatusOK:
		if result.Policy == nil || result.ServerTime.IsZero() || result.State.Status == "" {
			t.Fatalf("%s %s: incomplete response: %s", method, path, rec.Body.String())
		}
	case http.StatusAccepted:
		if result.TaskID == "" || (result.Status != "pending" && result.Status != "running") {
			t.Fatalf("%s %s: invalid task response: %s", method, path, rec.Body.String())
		}
	}
	return result
}

// Maintenance can include multiple throttled commits. Poll only the status
// column instead of repeatedly reconstructing the task and its logs.
func waitForMaintenanceSuccess(t *testing.T, api *API, id string) {
	t.Helper()
	until := time.Now().Add(25 * time.Second)
	for {
		status, err := api.store.TaskStatus(id)
		if err != nil {
			t.Fatal(err)
		}
		if status == "success" {
			return
		}
		if (status != "pending" && status != "running") || time.Now().After(until) {
			api.tasks.Cancel(id)
			t.Fatalf("maintenance task %s ended unexpectedly or timed out: %s", id, status)
		}
		time.Sleep(40 * time.Millisecond)
	}
}

func TestRetentionHTTPRequiresSettingsManage(t *testing.T) {
	api, db, secret := newAuthzTestAPI(t)
	for _, role := range []string{"operator", "viewer"} {
		token := issueTestToken(t, db, secret, role, role)
		retentionHTTP(t, api, token, http.MethodGet, retentionURL, "", http.StatusForbidden)
		retentionHTTP(t, api, token, http.MethodPut, retentionURL, retentionPolicyJSON, http.StatusForbidden)
		for _, action := range []string{"run", "pause", "resume", "discard"} {
			retentionHTTP(t, api, token, http.MethodPost, retentionURL+"/"+action, "", http.StatusForbidden)
		}
		assertAuditExists(t, db, "auth.permission.denied", "failed", role, "settings.manage")
	}
}

func TestRetentionHTTPSpeedMode(t *testing.T) {
	api, db, secret := newAuthzTestAPI(t)
	token := issueTestToken(t, db, secret, "admin", "admin")
	fast := strings.Replace(retentionPolicyJSON, `"intervalMs":25`, `"mode":"fast","intervalMs":0`, 1)
	for _, invalid := range []string{
		strings.Replace(fast, "fast", "other", 1),
		strings.Replace(fast, "fast", "smart", 1),
		strings.Replace(fast, `"intervalMs":0,`, "", 1),
		strings.Replace(fast, `"intervalMs":0`, `"intervalMs":null`, 1),
	} {
		retentionHTTP(t, api, token, http.MethodPut, retentionURL, invalid, http.StatusBadRequest)
	}
	saved := retentionHTTP(t, api, token, http.MethodPut, retentionURL, fast, http.StatusOK)
	if saved.Policy["mode"] != "fast" || saved.Policy["intervalMs"] != float64(0) {
		t.Fatalf("unexpected fast settings %+v", saved)
	}
}

func TestRetentionHTTPAdminPolicy(t *testing.T) {
	api, db, secret := newAuthzTestAPI(t)
	token := issueTestToken(t, db, secret, "admin", "admin")
	get := func() retentionHTTPResponse {
		return retentionHTTP(t, api, token, http.MethodGet, retentionURL, "", http.StatusOK)
	}
	initial := get()
	defaults := map[string]any{"extended": true, "enabled": false, "time": "02:00", "auditDays": 180.0, "taskDays": 90.0, "mode": "smart", "batchSize": 500.0, "intervalMs": 5.0, "maxMinutes": 30.0}
	if !reflect.DeepEqual(initial.Policy, defaults) || initial.State.Status != "idle" || !initial.NextRunAt.IsZero() {
		t.Fatalf("unexpected defaults: %+v", initial)
	}
	api.cfg.AuditRetentionDays, api.cfg.TaskRetentionDays = 12, 9
	defaults["auditDays"], defaults["taskDays"] = 12.0, 9.0
	if current := get(); !reflect.DeepEqual(current.Policy, defaults) {
		t.Fatalf("policy ignored configured retention periods: %+v", current.Policy)
	}
	var want map[string]any
	if err := json.Unmarshal([]byte(retentionPolicyJSON), &want); err != nil {
		t.Fatal(err)
	}
	saved := retentionHTTP(t, api, token, http.MethodPut, retentionURL, retentionPolicyJSON, http.StatusOK)
	if !reflect.DeepEqual(saved.Policy, want) || saved.NextRunAt.IsZero() || saved.NextRunAt.Format("15:04") != "03:15" {
		t.Fatalf("unexpected saved policy or next scheduled run: %+v", saved)
	}
	assertAuditExists(t, db, "maintenance.retention.policy", "success", "admin", "control-plane")
	for _, invalid := range []struct{ from, to string }{
		{`"enabled":true,`, ""}, {`"auditDays":45,`, ""}, {`"taskDays":7,`, ""},
		{`"enabled":true`, `"enabled":null`}, {`"time":"03:15"`, `"time":"24:01"`},
		{`"auditDays":45`, `"auditDays":-1`}, {`"taskDays":7`, `"taskDays":3651`},
		{`"auditDays":45,"taskDays":7`, `"auditDays":0,"taskDays":0`},
		{`"batchSize":10`, `"batchSize":501`}, {`"intervalMs":25`, `"intervalMs":0`},
		{`"maxMinutes":20`, `"maxMinutes":721`}, {`}`, `,"unexpected":true}`}, {`}`, `} {}`},
	} {
		rejected := strings.Replace(retentionPolicyJSON, invalid.from, invalid.to, 1)
		retentionHTTP(t, api, token, http.MethodPut, retentionURL, rejected, http.StatusBadRequest)
	}
	if current := get(); !reflect.DeepEqual(current.Policy, want) || current.State.Status != "idle" {
		t.Fatalf("rejected update modified policy or started cleanup: %+v", current)
	}
}

func TestRetentionHTTPManualPauseResume(t *testing.T) {
	api, db, secret := newAuthzTestAPI(t)
	token := issueTestToken(t, db, secret, "admin", "admin")
	operator := issueTestToken(t, db, secret, "operator", "operator")
	raw, err := sql.Open("sqlite", api.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// Many small batches let us pause after a committed deletion, without
	// assuming when the worker acquired its slot or how fast SQLite is.
	const expired = 500
	old := time.Now().UTC().AddDate(0, 0, -10)
	seed := func(n int, stamp time.Time) {
		t.Helper()
		if _, err := raw.Exec(`with recursive rows(n) as (values(1) union all select n+1 from rows where n<?)
			insert into status_snapshot_history(scope,resource_id,status,payload,version,collected_at,created_at)
			select 'server','test','running','{}',n,?,? from rows`, n, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	seed(expired, old)
	seed(1, time.Now().UTC())
	retentionHTTP(t, api, token, http.MethodPut, retentionURL, retentionPolicyJSON, http.StatusOK)
	post := func(action string, want int) retentionHTTPResponse {
		t.Helper()
		return retentionHTTP(t, api, token, http.MethodPost, retentionURL+"/"+action, "", want)
	}
	waitState := func(status string) retentionHTTPResponse {
		t.Helper()
		deadline := time.Now().Add(25 * time.Second)
		for {
			view := retentionHTTP(t, api, token, http.MethodGet, retentionURL, "", http.StatusOK)
			s := view.State
			if s.Status == status && s.Deleted["status_snapshot_history"] > 0 {
				return view
			}
			if (s.Status != "pending" && s.Status != "running") || time.Now().After(deadline) {
				t.Fatalf("expected %s with committed deletions, got %+v", status, s)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}
	run := post("run", http.StatusAccepted)
	t.Cleanup(func() { api.tasks.Cancel(run.TaskID) })
	retentionHTTP(t, api, operator, http.MethodPost, "/api/v2/tasks/"+run.TaskID+"/cancel", "", http.StatusForbidden)
	active := waitState("running").State
	if active.TaskID != run.TaskID || active.Trigger != "manual" || active.Scanned == 0 {
		t.Fatalf("unexpected active cleanup: %+v", active)
	}
	post("run", http.StatusConflict)
	post("resume", http.StatusConflict)
	post("discard", http.StatusConflict)
	retentionHTTP(t, api, token, http.MethodPost, "/api/v2/maintenance/database-backup/run", "", http.StatusConflict)
	retentionHTTP(t, api, token, http.MethodPost, "/api/v2/maintenance/database-backup/light?confirm=true&auditDays=45&taskDays=7", "", http.StatusConflict)
	paused := post("pause", http.StatusOK).State
	if paused.TaskID != run.TaskID || paused.Status != "paused" || paused.Reason != "manual" || paused.Deleted["status_snapshot_history"] <= 0 || paused.Deleted["status_snapshot_history"] >= expired {
		t.Fatalf("unexpected checkpoint: %+v", paused)
	}
	waitForTaskStatus(t, db, run.TaskID, "cancelled")
	assertAuditExists(t, db, "maintenance.retention.pause", "success", "admin", "control-plane")
	post("run", http.StatusConflict)
	// This row is old enough for cleanup but outside the original high-water mark.
	seed(1, old)
	resumed := post("resume", http.StatusAccepted)
	t.Cleanup(func() { api.tasks.Cancel(resumed.TaskID) })
	if resumed.TaskID == run.TaskID {
		t.Fatal("resume reused the cancelled worker task")
	}
	done := waitState("success").State
	if done.TaskID != resumed.TaskID || done.Scanned <= paused.Scanned || done.Deleted["status_snapshot_history"] != expired {
		t.Fatalf("resume lost the original checkpoint: %+v", done)
	}
	waitForTaskStatus(t, db, resumed.TaskID, "success")
	var total, late int
	if err := raw.QueryRow(`select count(*), count(case when created_at=? then 1 end) from status_snapshot_history`, old).Scan(&total, &late); err != nil {
		t.Fatal(err)
	}
	if total != 2 || late != 1 {
		t.Fatalf("expected one recent and one late row, got %d total, %d late", total, late)
	}
	assertAuditExists(t, db, "maintenance.retention.run", "running", "admin", "control-plane")
	assertAuditExists(t, db, "maintenance.retention.resume", "running", "admin", "control-plane")

	// Leave time between batches while exercising the separate discard operation.
	slow := strings.Replace(retentionPolicyJSON, `"intervalMs":25`, `"intervalMs":5000`, 1)
	retentionHTTP(t, api, token, http.MethodPut, retentionURL, slow, http.StatusOK)
	again := post("run", http.StatusAccepted)
	t.Cleanup(func() { api.tasks.Cancel(again.TaskID) })
	post("pause", http.StatusOK)
	waitForTaskStatus(t, db, again.TaskID, "cancelled")
	discarded := post("discard", http.StatusOK).State
	if discarded.Status != "idle" || discarded.TaskID != "" || discarded.Scanned != 0 || len(discarded.Deleted) != 0 {
		t.Fatalf("discard did not clear the checkpoint: %+v", discarded)
	}
	post("resume", http.StatusConflict)
	assertAuditExists(t, db, "maintenance.retention.discard", "success", "admin", "control-plane")
}
