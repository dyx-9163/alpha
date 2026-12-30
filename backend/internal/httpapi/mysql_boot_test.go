package httpapi

import (
	"context"
	"errors"
	"testing"

	"aifar-deployment/backend/internal/apps/registry"
	"aifar-deployment/backend/internal/store"
)

func TestMySQLBootOnlyDispatchesConfiguredCompleteCluster(t *testing.T) {
	a, db, _ := newAuthzTestAPI(t)
	m := &fakePlannedLifecycleModule{name: "mysql"}
	a.apps = registry.New(m)
	const cluster = "cluster_1234567890abcdef12345678"
	_, instances := saveHTTPTestMySQLCluster(t, db, cluster, "")
	ctx := context.Background()
	unexpected := func(context.Context, string) bool { t.Fatal("unexpected probe"); return false }
	if id, err := a.startMySQLOnBoot(ctx, " ", unexpected); id != "" || err != nil {
		t.Fatalf("default must be disabled: %q, %v", id, err)
	}
	if _, err := a.startMySQLOnBoot(ctx, "unselected", unexpected); err == nil {
		t.Fatal("unknown cluster accepted")
	}
	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	if id, err := a.startMySQLOnBoot(wait, cluster, func(context.Context, string) bool { cancel(); return false }); id != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("dispatched before ready: %q %v", id, err)
	}
	seen := map[string]bool{}
	id, err := a.startMySQLOnBoot(ctx, cluster, func(_ context.Context, addr string) bool { seen[addr] = true; return true })
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, db, id, "success")
	if len(seen) != 3 || !seen["10.0.0.1:3306"] || !seen["10.0.0.2:3306"] || !seen["10.0.0.3:3306"] {
		t.Fatalf("unexpected peers %v", seen)
	}
	steps, err := db.ListTaskSteps(id)
	if err != nil || len(steps) != 3 {
		t.Fatalf("expected planned task: %v %v", steps, err)
	}
	if err := db.DeleteAppInstance(instances[1].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.startMySQLOnBoot(ctx, cluster, unexpected); err == nil {
		t.Fatal("partial membership accepted")
	}
}

func TestMySQLBootPreservesOfflineUpgrade(t *testing.T) {
	a, db, _ := newAuthzTestAPI(t)
	a.apps = registry.New(&fakePlannedLifecycleModule{name: "mysql"})
	const cluster = "cluster_1234567890abcdef12345678"
	saveHTTPTestMySQLCluster(t, db, cluster, "")
	if err := db.CreateMySQLOfflineUpgradeCheckpoint(cluster, store.MySQLOfflineUpgradeCheckpoint{TaskID: "original"}); err != nil {
		t.Fatal(err)
	}
	_, err := a.startMySQLOnBoot(context.Background(), cluster, func(context.Context, string) bool {
		t.Fatal("boot must not contact a cluster under upgrade")
		return false
	})
	if err == nil {
		t.Fatal("unfinished upgrade accepted")
	}
	if state, err := db.GetMySQLOfflineUpgradeCheckpoint(cluster); err != nil || state.TaskID != "original" {
		t.Fatalf("changed checkpoint: %v %v", state, err)
	}
}
