package store

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func retentionTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "retention.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func retentionExec(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func retentionCheck(t *testing.T, s *Store, query, want string) {
	t.Helper()
	var got string
	if err := s.db.QueryRow(query).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("%s: got %q, want %q", query, got, want)
	}
}

func retentionJSON(c RetentionCursor) (string, error) {
	b, err := json.Marshal(c)
	return string(b), err
}

func retentionStep(t *testing.T, s *Store, c RetentionCursor, audit, tasks time.Time, limit int) RetentionCursor {
	t.Helper()
	next, err := s.RetentionBatch(t.Context(), c, audit, tasks, limit, retentionJSON)
	if err != nil {
		t.Fatal(err)
	}
	if n := next.Scanned - c.Scanned; n < 0 || n > int64(limit) {
		t.Fatalf("scanned %d rows with limit %d", n, limit)
	}
	var saved RetentionCursor
	if err := json.Unmarshal([]byte(s.GetSetting(RetentionStateKey, "")), &saved); err != nil || !reflect.DeepEqual(next, saved) {
		t.Fatalf("checkpoint mismatch: %+v, %+v, %v", next, saved, err)
	}
	return saved
}

func TestRetentionMeasureAndEstimate(t *testing.T) {
	s := retentionTestStore(t)
	conn, err := s.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	busy := s.RetentionBusy()
	if err = conn.Close(); err != nil || !busy || s.RetentionBusy() {
		t.Fatalf("connection availability: %v, %v", busy, err)
	}
	var timing RetentionTiming
	if _, err = s.MeasureRetentionBatch(t.Context(), RetentionCursor{}, time.Now(), time.Now(), 10, retentionJSON, &timing); err != nil || timing.Transaction <= 0 || timing.Contended || s.RetentionBusy() {
		t.Fatalf("timing: %+v, %v", timing, err)
	}
	c := RetentionCursor{Table: "audit_logs", After: 10, Max: map[string]int64{"audit_logs": 20, "task_logs": 40, "alert_events": 30}}
	if c.RemainingSpan(true, false) != 10 || c.RemainingSpan(false, true) != 70 || c.RemainingSpan(true, true) != 80 {
		t.Fatal("disabled categories included")
	}
	c.Table = "task_logs"
	if c.RemainingSpan(true, true) != 60 {
		t.Fatal("counted completed table")
	}
	c.Table = "done"
	if c.RemainingSpan(true, true) != 0 {
		t.Fatal("counted remaining rows after completion")
	}
}

func TestRetentionBatchBoundedChildrenAndResume(t *testing.T) {
	s := retentionTestStore(t)
	cutoff := time.Now().UTC()
	old := cutoff.Add(-time.Hour)
	for id, status := range map[string]string{
		"old": "success", "failed": "failed", "cancel": "cancelled", "timeout": "timeout",
		"active": "running", "pending": "pending", "null": "failed", "equal": "success", "new": "success",
	} {
		var finished any = old
		switch id {
		case "null":
			finished = nil
		case "equal":
			finished = cutoff
		case "new":
			finished = cutoff.Add(time.Second)
		}
		retentionExec(t, s, `insert into tasks(id,type,status,created_at,finished_at) values(?,'test',?,?,?)`, id, status, old, finished)
	}
	retentionExec(t, s, `with recursive n(i) as (values(1) union all select i+1 from n where i<1234)
		insert into task_logs(task_id,level,message,created_at) select 'old','info','log',? from n`, old)
	retentionExec(t, s, `insert into task_logs(task_id,level,message,created_at) select id,'info','log',? from tasks`, old)
	retentionExec(t, s, `insert into task_logs(task_id,level,message,created_at) values('orphan','info','log',?)`, old)
	retentionExec(t, s, `insert into task_steps(task_id,target,name,title,step_order,status,created_at)
		select id,'node','step','test',1,'success',? from tasks`, old)
	retentionExec(t, s, `insert into task_targets(task_id,target,status,created_at)
		select id,'node','success',? from tasks`, old)

	c := retentionStep(t, s, RetentionCursor{}, time.Time{}, cutoff, 200)
	if c.Table != "task_logs" || c.After != 200 || c.Scanned != 200 || c.Deleted["task_logs"] != 200 {
		t.Fatalf("single large task was not bounded: %+v", c)
	}
	retentionCheck(t, s, `select status from tasks where id='old'`, "success")
	// Other operations get the connection between windows. Backdate new rows
	// deliberately so only the initial high-water marks protect them.
	retentionExec(t, s, `insert into tasks(id,type,status,created_at,finished_at) values('later','test','success',?,?)`, old, old)
	retentionExec(t, s, `insert into task_logs(task_id,level,message,created_at) values('later','info','log',?)`, old)
	retentionExec(t, s, `insert into task_steps(task_id,target,name,title,step_order,status,created_at)
		values('later','node','step','test',1,'success',?)`, old)
	for i := 0; i < 15 && c.Table != "done"; i++ {
		c = retentionStep(t, s, c, time.Time{}, cutoff, 200)
	}
	if c.Table != "done" || c.Scanned != 1244+9*3 || !maps.Equal(c.Deleted, map[string]int64{
		"tasks": 4, "task_logs": 1238, "task_steps": 4, "task_targets": 4,
	}) {
		t.Fatalf("unexpected final cursor: %+v", c)
	}
	const kept = "active,equal,later,new,null,pending"
	retentionCheck(t, s, `select group_concat(id) from (select id from tasks order by id)`, kept)
	retentionCheck(t, s, `select group_concat(task_id) from (select task_id from task_steps order by task_id)`, kept)
	retentionCheck(t, s, `select group_concat(task_id) from (select task_id from task_targets order by task_id)`, "active,equal,new,null,pending")
	retentionCheck(t, s, `select group_concat(task_id) from (select task_id from task_logs order by task_id)`, "active,equal,later,new,null,orphan,pending")
}

func TestRetentionBatchSparseIDsAndTimeZones(t *testing.T) {
	s := retentionTestStore(t)
	cutoff := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	retentionExec(t, s, `insert into audit_logs(id,action,status,created_at) values
		(1,'x','ok','2026-03-09T16:00:00-08:00'),
		(2000000000,'x','ok','2026-03-09T16:00:00.000000001-08:00'),
		(3000000000,'x','ok','2026-03-10T07:59:59.999999999+08:00'),
		(4000000000,'x','ok',?),
		(5000000000,'x','ok','not a date')`,
		cutoff.Add(-time.Nanosecond).In(time.FixedZone("UTC+8", 8*3600)))
	c := retentionStep(t, s, RetentionCursor{}, cutoff, time.Time{}, 2)
	if c.Table != "audit_logs" || c.After != 2000000000 || c.Scanned != 2 || c.Deleted["audit_logs"] != 0 {
		t.Fatalf("must bound scanned rows even without matches: %+v", c)
	}
	retentionExec(t, s, `insert into audit_logs(action,status,created_at) values('late','ok','2000-01-01')`)
	c = retentionStep(t, s, c, cutoff, time.Time{}, 2)
	if c.After != 4000000000 || c.Deleted["audit_logs"] != 2 {
		t.Fatalf("did not compare instants correctly: %+v", c)
	}
	c = retentionStep(t, s, c, cutoff, time.Time{}, 2)
	if c.Table != "done" || c.Scanned != 5 || c.Deleted["audit_logs"] != 2 {
		t.Fatalf("unexpected final cursor: %+v", c)
	}
	retentionCheck(t, s, `select group_concat(id) from (select id from audit_logs order by id)`, "1,2000000000,5000000000,5000000001")
}

func TestRetentionBatchIndependentCutoffs(t *testing.T) {
	s := retentionTestStore(t)
	cutoff := time.Now().UTC()
	old := cutoff.Add(-time.Hour)
	retentionExec(t, s, `insert into audit_logs(action,status,created_at) values('x','ok',?)`, old)
	retentionExec(t, s, `insert into status_snapshot_history(scope,resource_id,status,payload,version,collected_at,created_at)
		values('s','r','ok','{}',1,?,?),('s','r','ok','{}',2,?,?)`, cutoff, old, old, cutoff)
	retentionExec(t, s, `insert into alert_events(alert_id,fingerprint,event,created_at)
		values('a','x','raised',?),('a','x','resolved',?)`, old, cutoff)
	c := retentionStep(t, s, RetentionCursor{}, cutoff, time.Time{}, 10)
	if c.Table != "done" || c.Scanned != 1 || c.Deleted["audit_logs"] != 1 {
		t.Fatalf("task cutoff disabled: %+v", c)
	}
	retentionExec(t, s, `insert into audit_logs(action,status,created_at) values('x','ok',?)`, old)
	c = retentionStep(t, s, RetentionCursor{}, time.Time{}, cutoff, 10)
	if c.Table != "alert_events" || c.Scanned != 2 || c.Deleted["status_snapshot_history"] != 1 {
		t.Fatalf("expected one history window: %+v", c)
	}
	c = retentionStep(t, s, c, time.Time{}, cutoff, 10)
	if c.Table != "done" || c.Scanned != 4 || c.Deleted["alert_events"] != 1 {
		t.Fatalf("expected one alert window: %+v", c)
	}
	retentionCheck(t, s, `select action from audit_logs`, "x")
	retentionCheck(t, s, `select group_concat(version) from status_snapshot_history`, "2")
	retentionCheck(t, s, `select group_concat(event) from alert_events`, "resolved")
}

func TestRetentionBatchRollback(t *testing.T) {
	s := retentionTestStore(t)
	cutoff := time.Now().UTC()
	retentionExec(t, s, `insert into audit_logs(action,status,created_at) values('x','ok','2000-01-01'),('y','ok','2000-01-02')`)
	c := retentionStep(t, s, RetentionCursor{}, cutoff, cutoff, 1)
	before := s.GetSetting(RetentionStateKey, "")
	failure := errors.New("checkpoint failure")
	check := func(next RetentionCursor, err error) {
		t.Helper()
		if err == nil || !reflect.DeepEqual(c, next) {
			t.Fatalf("expected unchanged cursor on failure: %+v %v", next, err)
		}
		if got, _ := retentionJSON(c); got != before || s.GetSetting(RetentionStateKey, "") != before {
			t.Fatalf("input cursor or checkpoint changed on failure: %s", got)
		}
		retentionCheck(t, s, `select group_concat(action) from audit_logs`, "y")
	}
	check(s.RetentionBatch(t.Context(), c, cutoff, cutoff, 1, func(next RetentionCursor) (string, error) {
		next.Max["audit_logs"] = 0
		return "", failure
	}))
	retentionExec(t, s, `create trigger reject_checkpoint before update on settings begin select raise(abort,'test'); end`)
	check(s.RetentionBatch(t.Context(), c, cutoff, cutoff, 1, retentionJSON))
	retentionExec(t, s, `drop trigger reject_checkpoint`)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	check(s.RetentionBatch(ctx, c, cutoff, cutoff, 1, retentionJSON))
	c = retentionStep(t, s, c, cutoff, cutoff, 1)
	if c.Table != "done" || c.Deleted["audit_logs"] != 2 {
		t.Fatalf("resume after rollback: %+v", c)
	}
}

func TestRetentionBatchQueryPlans(t *testing.T) {
	s := retentionTestStore(t)
	assertSearch := func(query string, args ...any) {
		t.Helper()
		rows, err := s.db.Query("explain query plan "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			t.Log(detail)
			if strings.Contains(detail, "SCAN ") || strings.Contains(detail, "TEMP B-TREE") {
				t.Fatalf("unexpected full scan or sort in %s: %s", query, detail)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	c := RetentionCursor{After: 10, Max: make(map[string]int64)}
	for _, table := range retentionTables {
		c.Max[table] = 10000000
	}
	for _, table := range retentionTables {
		assertSearch("select coalesce(max(rowid),0) from " + table)
		query, args := c.retentionWindowQuery(table, 500)
		assertSearch(query, args...)
		assertSearch("delete from "+table+" where rowid in (?,?)", 11, 12)
	}
}
