package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestTableUsageBoundedAndReadOnly(t *testing.T) {
	s := retentionTestStore(t)
	now := time.Now()
	retentionExec(t, s, `with recursive seq(n) as (values(1) union all select n+1 from seq where n<1200)
 insert into status_snapshot_history(scope,resource_id,status,payload,version,collected_at,created_at)
 select 'server','test','running',zeroblob(4096),n,?,? from seq`, now, now.AddDate(0, 0, -100))
	retentionExec(t, s, `insert into settings(key,value,updated_at) values('control','sensitive',?)`, now)
	var exact int64
	if err := s.db.QueryRow(`select sum(pgsize) from dbstat where name in (select name from sqlite_schema where tbl_name='settings')`).Scan(&exact); err != nil {
		t.Fatal(err)
	}
	report, err := s.TableUsage(t.Context(), now.AddDate(0, 0, -180), now.AddDate(0, 0, -90), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(report) < 38 || report[0].Name != "status_snapshot_history" || report[0].Rows != 1200 || !report[0].Estimated || report[0].Bytes < 4096*1200 || report[0].EligibleBytes == nil || *report[0].EligibleBytes != report[0].Bytes {
		t.Fatalf("unexpected ranking %+v", report)
	}
	found := false
	for i, r := range report {
		if i > 0 && report[i-1].Bytes < r.Bytes {
			t.Fatal("not sorted")
		}
		if r.Name == "settings" {
			found = true
			if r.Estimated || r.Bytes != exact || r.Rows != 1 || r.EligibleBytes != nil {
				t.Fatalf("settings %+v expected %d", r, exact)
			}
		}
	}
	if !found {
		t.Fatal("missing table")
	}
	retentionCheck(t, s, "select value from settings where key='control'", "sensitive")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.TableUsage(ctx, now, now, now); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestUsageWeightsBoundariesAndPayloadBytes(t *testing.T) {
	s := retentionTestStore(t)
	now := time.Now().UTC()
	old := now.AddDate(-1, 0, 0)
	// Tiny, recent rows on both edges used to represent two entire windows.
	retentionExec(t, s, `with recursive seq(n) as (values(1) union all select n+1 from seq where n<8192)
		insert into audit_logs(action,status,message,created_at)
		select 'test','success',case when n<=40 or n>8152 then 'recent' else zeroblob(2048) end,
		case when n<=40 or n>8152 then ? else ? end from seq`, now, old)
	cutoff := now.AddDate(0, 0, -180)
	check := func(lo, hi float64) {
		t.Helper()
		u, err := s.TableUsage(t.Context(), cutoff, cutoff, now)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range u {
			if v.Name != "audit_logs" {
				continue
			}
			if !v.Estimated || v.EligibleBytes == nil || v.Rows != 8192 {
				t.Fatal(v)
			}
			fraction := float64(*v.EligibleBytes) / float64(v.Bytes)
			if fraction < lo || fraction > hi {
				t.Fatalf("unexpected eligible fraction %.5f", fraction)
			}
			return
		}
		t.Fatal("missing audit_logs")
	}
	check(.99, 1)
	// Equal numbers of recent large and expired small messages must not
	// produce a 50% byte estimate.
	retentionExec(t, s, `update audit_logs set created_at=case when id%2=0 then ? else ? end,
		message=case when id%2=0 then zeroblob(2048) else 'old' end`, now, old)
	check(.01, .08)
}
