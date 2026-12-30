package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aifar-deployment/backend/internal/store"
)

func TestTaskProgressOmitsLogsAndKeepsDetail(t *testing.T) {
	api, db, secret := newAuthzTestAPI(t)
	token := issueTestToken(t, db, secret, "admin", "admin")
	task, err := db.CreateTask(store.Task{Type: "maintenance.retention.run", Status: "running", CreatedBy: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.AddTaskLog(task.ID, "info", "detail-only"); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"/progress", ""} {
		req := httptest.NewRequest(http.MethodGet, "/api/v2/tasks/"+task.ID+suffix, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		api.Router().ServeHTTP(rec, req)
		var v map[string]json.RawMessage
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &v) != nil || !strings.Contains(string(v["task"]), task.ID) || v["steps"] == nil {
			t.Fatal(rec.Code, rec.Body.String())
		}
		if suffix == "" && !strings.Contains(string(v["logs"]), "detail-only") {
			t.Fatal("detail lost logs")
		}
		if suffix != "" && (v["logs"] != nil || v["targets"] != nil) {
			t.Fatal("progress loaded detail")
		}
	}
}
