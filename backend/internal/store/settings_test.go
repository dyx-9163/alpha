package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestPanelSettingsAtomicSave(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(stmt string) {
		t.Helper()
		if _, err := db.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	assertState := func(language, concurrency string, audited int) {
		t.Helper()
		if got := db.GetSetting("language", ""); got != language {
			t.Fatalf("language=%q, want %q", got, language)
		}
		if got := db.GetSetting("deploymentConcurrency", ""); got != concurrency {
			t.Fatalf("concurrency=%q, want %q", got, concurrency)
		}
		var count int
		if err := db.db.QueryRow(`select count(*) from audit_logs where actor='alice' and action='settings.update' and target='panel' and status='success' and message='saved'`).Scan(&count); err != nil || count != audited {
			t.Fatalf("audits=%d want %d, err=%v", count, audited, err)
		}
	}
	lang, n := "zh", 2
	p := PanelSettingsPatch{Language: &lang, DeploymentConcurrency: &n}
	save := func() error { return db.SavePanelSettings(t.Context(), p, "alice", "saved") }
	if err := save(); err != nil {
		t.Fatal(err)
	}
	assertState("zh", "2", 1)

	// Trigger after the first write. The audit and both preferences must
	// always agree, even when the last statement is the one that fails.
	lang, n = "en", 6
	exec(`create trigger stop_second before update on settings when new.key='deploymentConcurrency'
 begin select raise(abort,'second setting failed'); end`)
	if err := save(); err == nil {
		t.Fatal("failed second write reported success")
	}
	assertState("zh", "2", 1)
	exec("drop trigger stop_second")
	exec(`create trigger stop_audit before insert on audit_logs begin select raise(abort,'audit failed'); end`)
	if err := save(); err == nil {
		t.Fatal("failed audit reported success")
	}
	assertState("zh", "2", 1)
	exec("drop trigger stop_audit")
	if err := save(); err != nil {
		t.Fatal(err)
	}
	assertState("en", "6", 2)

	// Saving the same pair must record another audit without dirtying preferences.
	exec(`create trigger no_rewrite before update on settings begin select raise(abort,'redundant update'); end`)
	if err := save(); err != nil {
		t.Fatal(err)
	}
	assertState("en", "6", 3)
	exec("drop trigger no_rewrite")
	p.DeploymentConcurrency = nil
	lang = "zh"
	if err := save(); err != nil {
		t.Fatal(err)
	}
	assertState("zh", "6", 4)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	lang = "en"
	if err := db.SavePanelSettings(ctx, p, "alice", "saved"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled save: %v", err)
	}
	assertState("zh", "6", 4)
}
