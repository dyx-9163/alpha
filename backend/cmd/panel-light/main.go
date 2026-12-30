// Standalone helper for the offline installer. No server startup or migrations.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"time"

	"aifar-deployment/backend/internal/maintenance"
	"aifar-deployment/backend/internal/store"
)

func run() error {
	if len(os.Args) != 6 || (os.Args[1] != "check" && os.Args[1] != "backup") {
		return fmt.Errorf("usage: panel-light check|backup DB DIR auditDays taskDays")
	}
	a, err := strconv.Atoi(os.Args[4])
	if err != nil {
		return err
	}
	t, err := strconv.Atoi(os.Args[5])
	if err != nil {
		return err
	}
	cfg := maintenance.RetentionConfig{AuditRetentionDays: a, TaskRetentionDays: t}
	db, err := store.OpenReadOnlyWithSecret(os.Args[2], "")
	if err != nil {
		return err
	}
	defer db.Close()
	ctx := context.Background()
	now := time.Now()
	limits := maintenance.NewService(db, cfg).Plan(now)
	tables, err := db.TableUsage(ctx, limits.AuditCutoff, limits.TaskCutoff, time.Time{})
	if err != nil {
		return err
	}
	plan, err := maintenance.EstimateLight(os.Args[3], tables, cfg)
	if err != nil {
		return err
	}
	if os.Args[1] == "check" {
		return json.NewEncoder(os.Stdout).Encode(plan)
	}
	backup, err := maintenance.CreateLight(ctx, db, os.Args[3], plan, now)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(backup)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
