package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLightBackupProtectsSourceAndCheckpoints(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "main.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.BootstrapUser("admin", "test"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	old := now.AddDate(-1, 0, 0)
	for _, id := range []string{"old", "mysql", "silo", "recent", "interrupted"} {
		retentionExec(t, s, `insert into tasks(id,type,status,created_at,finished_at,interrupted_by_restart) values(?,'lab','success',?,?,?)`, id, old, old, id == "interrupted")
		stamp := old
		if id == "recent" {
			stamp = now
		}
		retentionExec(t, s, `insert into task_logs(task_id,level,message,created_at) values(?,'info','x',?)`, id, stamp)
	}
	retentionExec(t, s, `insert into mysql_offline_upgrade_checkpoints values ('lab','mysql','sha','[]')`)
	retentionExec(t, s, `insert into silo_offline_upgrade_checkpoints values ('lab','silo','[]')`)
	for _, stamp := range []any{old, old.Format(time.RFC3339), "unknown", now} {
		retentionExec(t, s, `insert into audit_logs(actor,action,status,message,created_at) values('abc','test','ok','log',?)`, stamp)
	}
	retentionExec(t, s, `create table extra(id integer primary key autoincrement,v blob,at datetime)`)
	retentionExec(t, s, `insert into extra(v,at) values(x'0001ff','2022-03-16T05:10:00.000Z')`)
	retentionExec(t, s, `insert into extra(v,at) values(null,'not-a-time')`)
	retentionExec(t, s, `delete from extra where id=2`)
	for _, state := range []string{"resolved", "active"} {
		a, _, e := s.UpsertAlert(Alert{Fingerprint: state, Scope: "server", Title: state})
		if e != nil {
			t.Fatal(e)
		}
		retentionExec(t, s, `update alerts set status=?,resolved_at=? where id=?`, state, old, a.ID)
		retentionExec(t, s, `update alert_events set created_at=? where alert_id=?`, old, a.ID)
	}
	for _, stamp := range []any{old, now} {
		retentionExec(t, s, `insert into status_snapshot_history(scope,resource_id,status,payload,version,collected_at,created_at) values ('lab','test','ok','{}',1,?,?)`, stamp, stamp)
	}
	path := filepath.Join(dir, "light.db")
	if err = os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.WriteLightBackup(context.Background(), path, LightCutoffs{now.AddDate(0, 0, -180), now.AddDate(0, 0, -90)}, 100<<20); err != nil {
		t.Fatal(err)
	}
	backup, err := OpenReadOnlyWithSecret(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	for q, want := range map[string]int{
		"select count(*) from audit_logs":                                                2,
		"select count(*) from task_logs":                                                 4,
		"select count(*) from tasks":                                                     5,
		"select count(*) from task_logs where task_id='old'":                             0,
		"select count(*) from users":                                                     1,
		"select count(*) from mysql_offline_upgrade_checkpoints":                         1,
		"select count(*) from silo_offline_upgrade_checkpoints":                          1,
		"select count(*) from status_snapshot_history":                                   1,
		"select count(*) from alert_events where fingerprint='active'":                   1,
		"select count(*) from alert_events where fingerprint='resolved'":                 0,
		"select seq from sqlite_sequence where name='extra'":                             2,
		"select count(*) from extra where v=x'0001ff' and at='2022-03-16T05:10:00.000Z'": 1,
	} {
		var got int
		if err = backup.db.QueryRow(q).Scan(&got); err != nil || got != want {
			t.Fatalf("%s got %d want %d %v", q, got, want, err)
		}
	}
	var n int
	if err = s.db.QueryRow("select count(*) from task_logs").Scan(&n); err != nil || n != 5 {
		t.Fatal(n, err)
	}
	if err = s.WriteLightBackup(context.Background(), filepath.Join(dir, "missing.db"), LightCutoffs{}, 100<<20); err == nil {
		t.Fatal("requires reserved output file")
	}
}
