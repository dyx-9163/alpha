package store

import (
	"testing"
	"time"
)

func TestExtendedRetentionEligibility(t *testing.T) {
	s := retentionTestStore(t)
	now := time.Now().UTC()
	old := now.AddDate(0, 0, -100)
	retentionExec(t, s, `insert into tasks(id,type,target,status,created_by,created_at) values('busy','test','x','running','u',?)`, old)
	for _, v := range []struct {
		id, status, owner string
		stamp             any
	}{
		{"old", "released", "", now.AddDate(0, 0, -8)}, {"expired", "expired", "", old}, {"active", "active", "", old},
		{"owned", "released", "busy", old}, {"edge", "released", "", now.AddDate(0, 0, -7)}, {"missing", "expired", "", nil},
		{"recovered", "recovered", "", old},
	} {
		retentionExec(t, s, `insert into operation_locks(id,scope,resource_id,operation,status,owner_task_id,expires_at,heartbeat_at,released_at,created_at,updated_at)
    values(?,'test',?,'test',?,?,?,?,?,?,?)`, v.id, v.id, v.status, v.owner, old, old, v.stamp, old, old)
		retentionExec(t, s, `insert into aifar_orchestration_locks(id,instance_id,operation,status,task_id,started_at,expires_at,released_at,created_at,updated_at)
    values(?,?,'test',?,?,?,?,?,?,?)`, v.id, v.id, v.status, v.owner, old, old, v.stamp, old, old)
	}
	for _, v := range []struct {
		id, status, cleanup string
		stamp               time.Time
		reserved            int
	}{
		{"old", "deleted", "complete", old, 0}, {"failed", "deleted", "failed", old, 0}, {"pending", "expired", "pending", old, 0},
		{"kept", "ready", "none", old, 0}, {"new", "deleted", "complete", now.AddDate(0, 0, -30), 0}, {"reserved", "deleted", "complete", old, 2},
	} {
		retentionExec(t, s, `insert into diagnostic_exports(id,instance_id,server_id,status,cleanup_status,since_at,until_at,created_at,expires_at,deleted_at,reserved_bytes)
      values(?,'i','s',?,?,?,?,?,?,?,?)`, v.id, v.status, v.cleanup, old, old, old, old, v.stamp, v.reserved)
	}
	retentionExec(t, s, `insert into app_backups(id,app,backup_type,status,created_at,completed_at) values
 ('gone','mysql','logical','deleted',?,?),('keep','mysql','logical','success',?,?),('edge','mysql','logical','deleted',?,?)`, old, old, old, old, old, now.AddDate(0, 0, -90))
	for _, id := range []string{"old", "recent", "event", "open", "muted", "orphan", "busy"} {
		a := Alert{Fingerprint: id, Scope: "server", Title: id}
		if id == "orphan" || id == "busy" {
			a.Scope = "task"
			a.ResourceID = id
			a.Fingerprint = "task:" + id + ":failed"
		}
		if _, _, err := s.UpsertAlert(a); err != nil {
			t.Fatal(err)
		}
	}
	retentionExec(t, s, `update alerts set status='resolved',resolved_at=? where title in ('old','recent','event','muted')`, old)
	retentionExec(t, s, `update alerts set muted_until=? where title='muted'`, now.Add(time.Hour))
	retentionExec(t, s, `update alerts set resolved_at=? where title='recent'`, now.AddDate(0, 0, -30))
	retentionExec(t, s, `update alert_events set created_at=? where fingerprint<>'event'`, old)
	run := func(c RetentionCursor, task time.Time) RetentionCursor {
		for i := 0; c.Table != "done"; i++ {
			if i > 100 {
				t.Fatal("cursor stalled")
			}
			c = retentionStep(t, s, c, now.AddDate(0, 0, -180), task, 2)
		}
		return c
	}
	task := now.AddDate(0, 0, -90)
	// Resume a real seven-table checkpoint, without expanding it.
	legacy := retentionStep(t, s, RetentionCursor{}, time.Time{}, task, 1)
	for _, name := range retentionTables {
		if extendedTable(name) {
			delete(legacy.Max, name)
		}
	}
	run(legacy, task)
	run(RetentionCursor{ExtendedAt: now}, time.Time{})
	retentionCheck(t, s, "select count(*) from operation_locks", "7")
	retentionCheck(t, s, "select count(*) from alerts", "7")
	retentionCheck(t, s, "select count(*) from app_backups", "3")
	final := run(RetentionCursor{ExtendedAt: now}, task)
	for name, n := range map[string]int64{"alerts": 1, "operation_locks": 2, "aifar_orchestration_locks": 3, "app_backups": 1, "diagnostic_exports": 1} {
		if final.Deleted[name] != n {
			t.Errorf("%s: %+v", name, final)
		}
	}
	retentionCheck(t, s, "select group_concat(id) from (select id from operation_locks order by id)", "active,edge,missing,owned,recovered")
	retentionCheck(t, s, "select count(*) from alerts where title='old'", "0")
	retentionCheck(t, s, "select status from alerts where title='orphan'", "resolved")
	retentionCheck(t, s, "select status from alerts where title='busy'", "open")
	retentionCheck(t, s, "select count(*) from alert_events where fingerprint='task:orphan:failed' and event='resolved'", "1")
	retentionCheck(t, s, "select status from app_backups where id='keep'", "success")
	retentionCheck(t, s, "select count(*) from diagnostic_exports where id='old'", "0")
}

func TestInterruptedTaskRetainedWhileUpgradeLockIsActive(t *testing.T) {
	s := retentionTestStore(t)
	old := time.Now().UTC().AddDate(0, 0, -100)
	for _, app := range []string{"mysql", "minio"} {
		retentionExec(t, s, `insert into tasks(id,type,status,created_at,finished_at,interrupted_by_restart)
            values(?,?,'failed',?,?,1)`, app, "apps."+app+".upgrade", old, old)
		retentionExec(t, s, `insert into task_logs(task_id,level,message,created_at) values(?,'info','keep',?)`, app, old)
		if _, err := s.AcquireOperationLock(OperationLock{Scope: "app-cluster", ResourceID: app, OwnerTaskID: app, Operation: "mutate"}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	c := RetentionCursor{ExtendedAt: now}
	for c.Table != "done" {
		c = retentionStep(t, s, c, time.Time{}, now.AddDate(0, 0, -90), 50)
	}
	retentionCheck(t, s, "select count(*) from tasks", "2")
	retentionCheck(t, s, "select count(*) from task_logs", "2")
	retentionCheck(t, s, "select count(*) from operation_locks where status='active'", "2")
}

func TestTaskAlertRemovalAndRepeatedPoll(t *testing.T) {
	s := retentionTestStore(t)
	old := time.Now().AddDate(0, 0, -180)
	for _, id := range []string{"manual", "scheduled", "resolved"} {
		if _, err := s.CreateTask(Task{ID: id, Type: "apps.mysql.install", Status: "failed", FinishedAt: old}); err != nil {
			t.Fatal(err)
		}
		a := Alert{Scope: "task", ResourceID: id, Fingerprint: "task:" + id + ":failed", Title: "failed"}
		saved, _, err := s.UpsertFailedTaskAlert(a)
		if err != nil {
			t.Fatal(err)
		}
		if id == "resolved" {
			if _, err := s.ResolveAlert(saved.ID, "admin", ""); err != nil {
				t.Fatal(err)
			}
		} else if id == "manual" {
			if err := s.DeleteTask(id); err != nil {
				t.Fatal(err)
			}
		} else {
			c := RetentionCursor{ExtendedAt: time.Now().UTC()}
			for c.Table != "done" {
				c = retentionStep(t, s, c, time.Time{}, time.Now().AddDate(0, 0, -90), 1)
			}
		}
		if got, action, err := s.UpsertFailedTaskAlert(a); err != nil || action != "" || got.Status != "resolved" {
			t.Fatalf("reopened %s: %+v %v", id, got, err)
		}
	}
	retentionCheck(t, s, "select count(*) from alert_events where event='resolved'", "3")
	if _, action, err := s.UpsertFailedTaskAlert(Alert{Scope: "task", ResourceID: "gone", Fingerprint: "task:gone:failed"}); err != nil || action != "" {
		t.Fatal("stale collector created orphan")
	}
	retentionCheck(t, s, "select count(*) from alerts", "3")
}
