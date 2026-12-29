package httpapi

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"aifar-deployment/backend/internal/store"
)

const (
	spaceURL     = "/api/v2/maintenance/space"
	spaceRunBody = `{"confirm":true,"archive":false}`
)

type spaceHTTPRecord struct {
	ID            string          `json:"id"`
	Status        string          `json:"status"`
	Stage         string          `json:"stage"`
	Retained      bool            `json:"retained"`
	Archived      bool            `json:"archived"`
	BeforeBytes   int64           `json:"beforeBytes"`
	AfterBytes    int64           `json:"afterBytes"`
	ReleasedBytes *int64          `json:"releasedBytes"`
	Error         json.RawMessage `json:"error"`
}

type spaceHTTPResponse struct {
	Tables        []store.TableUsage `json:"tables"`
	At            time.Time          `json:"at"`
	PreviousAt    time.Time          `json:"previousAt"`
	PreviousBytes map[string]int64   `json:"previousBytes"`
	Report        *struct {
		FileBytes       int64     `json:"fileBytes"`
		FreeBytes       int64     `json:"freeBytes"`
		ReusableBytes   int64     `json:"reusableBytes"`
		EstimatedBytes  int64     `json:"estimatedBytes"`
		RequiredBytes   int64     `json:"requiredBytes"`
		WALBytes        *int64    `json:"walBytes"`
		BackupBytes     *int64    `json:"backupBytes"`
		BackupFreeBytes *int64    `json:"backupFreeBytes"`
		BackupDir       string    `json:"backupDir"`
		CanArchive      *bool     `json:"canArchive"`
		Recommended     *bool     `json:"recommended"`
		CheckedAt       time.Time `json:"checkedAt"`
		Blocker         string    `json:"blocker"`
	} `json:"report"`
	Operation *spaceHTTPRecord  `json:"operation"`
	History   []spaceHTTPRecord `json:"history"`
	TaskID    string            `json:"taskId"`
	Status    string            `json:"status"`
}

func spaceHTTP(t *testing.T, api *API, token, method, suffix, body string, want int) spaceHTTPResponse {
	t.Helper()
	req := httptest.NewRequest(method, spaceURL+suffix, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	api.Router().ServeHTTP(rec, req)
	if rec.Code != want {
		t.Fatalf("%s %s: got %d, want %d: %s", method, req.URL.Path, rec.Code, want, rec.Body.String())
	}
	var response spaceHTTPResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("%s %s: invalid JSON: %v", method, req.URL.Path, err)
	}
	return response
}

func TestSpaceHTTPRequiresSettingsManage(t *testing.T) {
	api, db, secret := newAuthzTestAPI(t)
	for _, role := range []string{"operator", "viewer"} {
		token := issueTestToken(t, db, secret, role, role)
		spaceHTTP(t, api, token, http.MethodGet, "", "", http.StatusForbidden)
		spaceHTTP(t, api, token, http.MethodGet, "/progress", "", http.StatusForbidden)
		spaceHTTP(t, api, token, http.MethodGet, "/tables", "", http.StatusForbidden)
		spaceHTTP(t, api, token, http.MethodPost, "/run", spaceRunBody, http.StatusForbidden)
		spaceHTTP(t, api, token, http.MethodPost, "/release", `{"confirm":true,"id":"other"}`, http.StatusForbidden)
	}
}

func TestSpaceTableUsageHTTP(t *testing.T) {
	api, db, secret := newAuthzTestAPI(t)
	token := issueTestToken(t, db, secret, "admin", "admin")
	get := func() spaceHTTPResponse {
		return spaceHTTP(t, api, token, http.MethodGet, "/tables", "", http.StatusOK)
	}
	first, second := get(), get()
	if len(first.Tables) < 38 || first.At.IsZero() || !first.PreviousAt.IsZero() || !first.At.Equal(second.PreviousAt) || second.PreviousBytes[first.Tables[0].Name] != first.Tables[0].Bytes {
		t.Fatal("missing table ranking or baseline")
	}
}

// Generate reusable pages in newAuthzTestAPI's own temporary file. Close the
// seeding handle before inspecting or replacing it, including on Windows.
func seedReusableSpace(t *testing.T, api *API, db *store.Store) {
	t.Helper()
	task, err := db.CreateTask(store.Task{Type: "test.logs", Status: "success"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", api.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	_, insertErr := raw.Exec(`with recursive logs(n) as (values(1) union all select n+1 from logs where n<768)
		insert into task_logs(task_id,level,message,created_at)
		select ?,'info',hex(zeroblob(4096)),? from logs`, task.ID, time.Now().UTC())
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if insertErr != nil {
		t.Fatal(insertErr)
	}
	if err := db.ClearTaskLogs(task.ID); err != nil {
		t.Fatal(err)
	}
}

func TestSpaceHTTPConfirmationAndConflicts(t *testing.T) {
	api, db, secret := newAuthzTestAPI(t)
	token := issueTestToken(t, db, secret, "admin", "admin")
	seedReusableSpace(t, api, db)
	for _, invalid := range []struct{ path, body string }{
		{"/run", `{"archive":false}`},
		{"/run", `{"confirm":false,"archive":false}`},
		{"/run", `{"confirm":true,"archive":false,"unexpected":1}`},
		{"/release", `{"id":"other"}`},
		{"/release", `{"confirm":true,"id":"other","unexpected":true}`},
	} {
		spaceHTTP(t, api, token, http.MethodPost, invalid.path, invalid.body, http.StatusBadRequest)
	}
	task, err := db.CreateTask(store.Task{Type: "test.active", Status: "pending"})
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"pending", "running"} {
		if err := db.UpdateTaskStatus(task.ID, status, ""); err != nil {
			t.Fatal(err)
		}
		spaceHTTP(t, api, token, http.MethodPost, "/run", spaceRunBody, http.StatusConflict)
	}
	if err := db.UpdateTaskStatus(task.ID, "success", ""); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"paused", "failed"} {
		checkpoint := fmt.Sprintf(`{"status":%q,"table":"tasks","after":1,"scanned":1,"deleted":{}}`, status)
		if err := db.SetSetting(store.RetentionStateKey, checkpoint); err != nil {
			t.Fatal(err)
		}
		spaceHTTP(t, api, token, http.MethodPost, "/run", spaceRunBody, http.StatusConflict)
		if got := db.GetSetting(store.RetentionStateKey, ""); got != checkpoint {
			t.Fatalf("rejected run changed the %s checkpoint", status)
		}
	}
}

func TestSpaceHTTPCompactAndRelease(t *testing.T) {
	api, db, secret := newAuthzTestAPI(t)
	token := issueTestToken(t, db, secret, "admin", "admin")
	operator := issueTestToken(t, db, secret, "operator", "operator")
	if err := db.SetSetting("language", "en"); err != nil {
		t.Fatal(err)
	}
	original, err := db.UserByUsername("admin")
	if err != nil {
		t.Fatal(err)
	}
	seedReusableSpace(t, api, db)
	before, err := os.Stat(api.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	report := spaceHTTP(t, api, token, http.MethodGet, "", "", http.StatusOK).Report
	if report == nil || report.FileBytes != before.Size() || report.ReusableBytes < 4<<20 || report.EstimatedBytes <= 0 || report.RequiredBytes <= 0 ||
		report.FreeBytes < report.RequiredBytes || report.CheckedAt.IsZero() || report.Blocker != "" ||
		report.WALBytes == nil || report.BackupBytes == nil || report.BackupFreeBytes == nil || report.BackupDir == "" ||
		report.CanArchive == nil || report.Recommended == nil || *report.Recommended {
		t.Fatalf("unexpected space report: %+v", report)
	}
	// Hold an admitted collection so the progress route can be checked
	// deterministically while maintenance is waiting to drain it.
	run := func() spaceHTTPResponse {
		if !db.BeginCollection() {
			t.Fatal("collector was unexpectedly blocked before the run")
		}
		defer db.EndCollection()
		start := spaceHTTP(t, api, token, http.MethodPost, "/run", spaceRunBody, http.StatusAccepted)
		if start.TaskID == "" || (start.Status != "pending" && start.Status != "running") {
			t.Fatalf("invalid task: %+v", start)
		}
		progress := spaceHTTP(t, api, token, http.MethodGet, "/progress", "", http.StatusOK)
		if progress.Operation == nil || progress.Operation.ID != start.TaskID || progress.Operation.Status != "running" {
			t.Fatalf("missing active operation: %+v", progress.Operation)
		}
		spaceHTTP(t, api, operator, http.MethodGet, "/progress", "", http.StatusForbidden)
		spaceHTTP(t, api, token, http.MethodPost, "/run", spaceRunBody, http.StatusServiceUnavailable)
		return start
	}()
	var op *spaceHTTPRecord
	deadline := time.Now().Add(45 * time.Second)
	for {
		op = spaceHTTP(t, api, token, http.MethodGet, "/progress", "", http.StatusOK).Operation
		if op != nil && op.Status == "success" {
			break
		}
		if time.Now().After(deadline) || (op != nil && op.Status != "running") {
			t.Fatalf("unexpected compaction result: %+v", op)
		}
		time.Sleep(15 * time.Millisecond)
	}
	waitForTaskStatus(t, db, run.TaskID, "success")
	after, err := os.Stat(api.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	if op.ID != run.TaskID || op.Stage == "" || !op.Retained || op.Archived || op.BeforeBytes <= op.AfterBytes || op.AfterBytes <= 0 || after.Size() >= before.Size() {
		t.Fatalf("expected smaller active file with retained original, files %d -> %d, operation %+v", before.Size(), after.Size(), op)
	}
	if current, err := db.UserByUsername("admin"); err != nil || current.ID != original.ID || current.Role != original.Role || current.TokenVersion != original.TokenVersion || current.PasswordHash != original.PasswordHash {
		t.Fatalf("admin account was not preserved: %v", err)
	}
	if db.GetSetting("language", "") != "en" {
		t.Fatal("panel setting was not preserved")
	}
	if rec := postLogin(api, "admin", "password"); rec.Code != http.StatusOK {
		t.Fatalf("login after swap returned %d", rec.Code)
	}
	assertAuditExists(t, db, "maintenance.space.run", "running", "admin", "control-plane")
	assertAuditExists(t, db, "maintenance.space.run", "success", "admin", "control-plane")

	release := func(id string, want int) spaceHTTPResponse {
		t.Helper()
		return spaceHTTP(t, api, token, http.MethodPost, "/release", fmt.Sprintf(`{"confirm":true,"id":%q}`, id), want)
	}
	spaceHTTP(t, api, token, http.MethodPost, "/run", spaceRunBody, http.StatusConflict)
	release(store.NewID("tsk"), http.StatusConflict)
	oldPath := api.cfg.DatabasePath + ".reclaim-" + op.ID + ".old"
	if old, err := os.Stat(oldPath); err != nil || old.Size() != op.BeforeBytes {
		t.Fatalf("original file not retained after mismatched release: %v", err)
	}
	// History retention must not strand the old file. The on-disk marker
	// is independent of task history, and a mismatch must block release.
	if err := db.DeleteTask(run.TaskID); err != nil {
		t.Fatal(err)
	}
	if db.GetSetting(store.SpaceOperationKey, "") != op.ID {
		t.Fatal("missing switch identifier")
	}
	if err := db.SetSetting(store.SpaceOperationKey, "invalid"); err != nil {
		t.Fatal(err)
	}
	release(op.ID, http.StatusConflict)
	if err := db.SetSetting(store.SpaceOperationKey, op.ID); err != nil {
		t.Fatal(err)
	}
	released := release(op.ID, http.StatusOK)
	if released.Report == nil || released.Report.ReusableBytes >= report.ReusableBytes {
		t.Fatalf("reusable space did not fall: %+v", released.Report)
	}
	// Free space is volume-wide and can fall during concurrent CI builds.
	// Check the actual retained file instead of requiring a positive delta.
	if _, err := os.Stat(oldPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("original was not released: %v", err)
	}
	if entry := released.Operation; entry == nil || entry.ID != op.ID || entry.Retained || entry.Archived ||
		entry.ReleasedBytes == nil || *entry.ReleasedBytes < 0 || released.History == nil {
		t.Fatalf("release not reflected in the operation: %+v", entry)
	}
	assertAuditExists(t, db, "maintenance.space.release", "success", "admin", "control-plane")
	release(op.ID, http.StatusConflict)
}
