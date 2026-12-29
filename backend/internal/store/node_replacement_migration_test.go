package store

import (
	"path/filepath"
	"testing"
)

func TestReplacementMigrationPreservesCustomerUpgradeState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "customer.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// Recreate the state after the three customer upgrade migrations.
	for _, stmt := range []string{
		"drop table node_replacements",
		"delete from schema_migrations where version=2026122901",
		"insert into mysql_offline_upgrade_checkpoints values ('mysql','mysql-task','original-digest','[]')",
		"insert into silo_offline_upgrade_checkpoints values ('silo','silo-task','[]')",
	} {
		if _, err := db.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	legacy, err := db.SaveAppInstance(AppInstance{
		App: "aifar", Version: "runtime-v2", ServerID: "host", Status: "running",
		Metadata: `{"orchestrationModel":"agent-runtime-v2"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.ReserveNodeReplacement("third", "fourth"); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetAppInstance(legacy.ID)
		if err != nil || got.Metadata != legacy.Metadata || got.ServerID != legacy.ServerID || got.Version != legacy.Version {
			t.Fatalf("changed runtime instance: %+v, %v", got, err)
		}
		for _, query := range []string{
			"select count(*)=1 from mysql_offline_upgrade_checkpoints where cluster_id='mysql' and task_id='mysql-task' and bundle_sha256='original-digest' and nodes='[]'",
			"select count(*)=1 from silo_offline_upgrade_checkpoints where group_id='silo' and task_id='silo-task' and nodes='[]'",
			"select count(*)=4 from schema_migrations where version in (2026112501,2026112502,2026112503,2026122901)",
			"select count(*)=0 from sqlite_master where name='aifar_runtime_observation_sequence'",
		} {
			var ok bool
			if err := db.db.QueryRow(query).Scan(&ok); err != nil || !ok {
				t.Fatalf("customer migration check failed: %s (%v)", query, err)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
