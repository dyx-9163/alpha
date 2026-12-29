package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestUpdateAppInstanceStatusLegacyClusterTimestamp(t *testing.T) {
	db := openReplacementTestStore(t)
	v, err := db.SaveAppInstance(AppInstance{App: "mysql", ServerID: "target", Status: "installed", Metadata: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	for _, stamp := range []any{time.Now(), "2026-12-28 22:56:09.458760023 +0800 CST m=+146.535040764"} {
		if _, err := db.db.Exec("update app_instances set updated_at=? where id=?", stamp, v.ID); err != nil {
			t.Fatal(err)
		}
		loaded, err := db.GetAppInstance(v.ID)
		if err != nil {
			t.Fatal(err)
		}
		loaded.Status = "running"
		if err := db.UpdateAppInstanceStatus(loaded); err != nil {
			t.Fatal(err)
		}
		if got, err := db.GetAppInstance(v.ID); err != nil || got.Status != "running" || got.UpdatedAt.Equal(loaded.UpdatedAt) {
			t.Errorf("fresh check discarded for %v (loaded %v): %v", stamp, loaded.UpdatedAt, err)
		}
	}
}

func TestUpdateAppInstanceStatusFencesLateChecks(t *testing.T) {
	db := openReplacementTestStore(t)
	v, err := db.SaveAppInstance(AppInstance{App: "redis", ServerID: "target", Status: "installed", Metadata: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	v.Status, v.Metadata = "running", `{"endpoint":"new"}`
	if err := db.UpdateAppInstanceStatus(v); err != nil {
		t.Fatal(err)
	}
	current, err := db.GetAppInstance(v.ID)
	if err != nil || current.Status != v.Status || current.Metadata != v.Metadata || !current.UpdatedAt.After(v.UpdatedAt) {
		t.Fatalf("current check was not persisted: %+v %v", current, err)
	}
	wrongOwner := current
	wrongOwner.ServerID = "source"
	for _, late := range []AppInstance{v, wrongOwner} {
		late.Status, late.Metadata = "failed", "{}"
		if err := db.UpdateAppInstanceStatus(late); err != nil {
			t.Fatal(err)
		}
		if got, err := db.GetAppInstance(v.ID); err != nil || got != current {
			t.Fatalf("late check changed current instance: %+v %v", got, err)
		}
	}
	snapshot := StatusSnapshot{Scope: "app.instance", ResourceID: v.ID, ServerID: current.ServerID, Status: "running"}
	if _, _, err := db.UpsertStatusSnapshot(snapshot); err != nil {
		t.Fatal(err)
	}
	snapshot.ServerID, snapshot.Status = "source", "failed"
	if _, _, err := db.UpsertStatusSnapshot(snapshot); !errors.Is(err, ErrAppInstanceConflict) {
		t.Fatalf("stale snapshot: %v", err)
	}
	if got, err := db.GetStatusSnapshot(snapshot.Scope, v.ID); err != nil || got.ServerID != current.ServerID || got.Status != "running" {
		t.Fatalf("stale snapshot replaced current health: %+v %v", got, err)
	}
	if err := db.DeleteAppInstance(v.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateAppInstanceStatus(current); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetAppInstance(v.ID); !IsNotFound(err) {
		t.Fatalf("late check recreated a deleted instance: %v", err)
	}
}

func openReplacementTestStore(t *testing.T) *Store {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "observations.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}
