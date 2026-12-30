package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aifar-deployment/backend/internal/maintenance"
)

func TestLightBackupHTTP(t *testing.T) {
	const path = "/api/v2/maintenance/database-backup/light"
	api, db, secret := newAuthzTestAPI(t)
	admin := issueTestToken(t, db, secret, "admin", "admin")
	viewer := issueTestToken(t, db, secret, "guest", "viewer")
	retentionHTTP(t, api, viewer, "GET", path, "", 403)
	retentionHTTP(t, api, viewer, "POST", path, "", 403)
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+admin)
	rec := httptest.NewRecorder()
	api.Router().ServeHTTP(rec, req)
	var preview maintenance.LightEstimate
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &preview) != nil || preview.EstimatedBytes == 0 || preview.AuditDays != 180 || preview.TaskDays != 90 {
		t.Fatal(rec.Body.String())
	}
	retentionHTTP(t, api, admin, "POST", path, "", 409)
	retentionHTTP(t, api, admin, "POST", path+"?confirm=true&auditDays=20&taskDays=90", "", 409)
	res := retentionHTTP(t, api, admin, "POST", path+"?confirm=true&auditDays=180&taskDays=90", "", 202)
	waitForMaintenanceSuccess(t, api, res.TaskID)
	files, err := api.maintenanceService().ListDatabaseBackups(api.cfg.DatabaseBackupDir)
	if err != nil || len(files) != 1 || !strings.HasPrefix(files[0].Name, "aifar-control-plane-light-") {
		t.Fatal(files, err)
	}
	v, err := api.maintenanceService().VerifyDatabaseBackup(api.cfg.DatabaseBackupDir, files[0].Name)
	if err != nil || !v.OK {
		t.Fatal(v, err)
	}
	assertAuditExists(t, db, "maintenance.database.backup.light", "running", "admin", "control-plane")
}
