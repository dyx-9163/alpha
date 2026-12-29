package httpapi

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPanelSettingsSaveResponseAndAudit(t *testing.T) {
	api, db, secret := newAuthzTestAPI(t)
	token := issueTestToken(t, db, secret, "owner", "owner")
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/api/v2/settings", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-AIFAR-Language", "en")
		rec := httptest.NewRecorder()
		api.Router().ServeHTTP(rec, req)
		return rec
	}
	rec := put(`{"language":"en","deploymentConcurrency":99,"maintenance.retention.state.v1":"invalid"}`)
	var result struct {
		Language    string `json:"language"`
		Concurrency string `json:"deploymentConcurrency"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Language != "en" || result.Concurrency != "20" {
		t.Fatalf("update: %d %s", rec.Code, rec.Body)
	}
	if db.GetSetting("maintenance.retention.state.v1", "") != "" {
		t.Fatal("accepted protected key")
	}
	assertAuditExists(t, db, "settings.update", "success", "owner", "panel")

	raw, err := sql.Open("sqlite", api.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err = raw.Exec(`create trigger fail_panel_audit before insert on audit_logs when new.action='settings.update'
 begin select raise(abort,'internal detail'); end`); err != nil {
		t.Fatal(err)
	}
	rec = put(`{"language":"zh","deploymentConcurrency":3}`)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "SETTINGS_SAVE_FAILED") || strings.Contains(rec.Body.String(), "internal detail") {
		t.Fatalf("error response: %d %s", rec.Code, rec.Body)
	}
	if db.GetSetting("language", "") != "en" || db.DeploymentConcurrency(1) != 20 {
		t.Fatal("failed request persisted settings")
	}
}
