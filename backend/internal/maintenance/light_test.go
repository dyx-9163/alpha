package maintenance

import (
	"aifar-deployment/backend/internal/store"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLightBackupDiskBudgetAndPublication(t *testing.T) {
	dir := t.TempDir()
	removed := int64(10000)
	plan, err := EstimateLight(dir, []store.TableUsage{{Name: "tasks", Bytes: 10000, EligibleBytes: &removed}, {Name: "audit_logs", Bytes: 10000, EligibleBytes: &removed}}, RetentionConfig{180, 90})
	if err != nil || plan.EstimatedBytes != 10000 || plan.RequiredBytes != reserve+12500 {
		t.Fatal(plan, err)
	}
	db, err := store.Open(filepath.Join(dir, "main.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.BootstrapUser("admin", "test"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	low := plan
	low.RequiredBytes = 1 << 60
	if _, err = CreateLight(context.Background(), db, dir, low, now); !errors.Is(err, ErrLightSpace) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = CreateLight(ctx, db, dir, plan, now); err == nil {
		t.Fatal("cancelled backup published")
	}
	first, err := CreateLight(context.Background(), db, dir, plan, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = CreateLight(context.Background(), db, dir, plan, now); err == nil {
		t.Fatal("overwritten backup")
	}
	if sha, err := fileSHA256(first.Path); err != nil || sha != first.SHA256 {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 2 {
		t.Fatal(files, err)
	}
}
