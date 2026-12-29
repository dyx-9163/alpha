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
