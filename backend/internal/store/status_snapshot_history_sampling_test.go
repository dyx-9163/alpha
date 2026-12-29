package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAppSnapshotHistorySamplesOnlyHistory(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "snapshots.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// A non-integral offset distinguishes an absolute UTC hour from local :00.
	start := time.Date(2026, 12, 1, 7, 29, 50, 0, time.FixedZone("IST", 5*3600+1800))
	snapshot := StatusSnapshot{Scope: "app.instance", ResourceID: "db-1", ServerID: "srv-1", Status: "running"}
	previousCount := 0
	for _, step := range []struct {
		after, payloadAfter time.Duration
		version             int64
		changed             bool
		history             int
	}{
		{0, 0, 1, true, 1},
		{5 * time.Second, 5 * time.Second, 2, true, 1},
		{7 * time.Second, 5 * time.Second, 2, false, 1},
		{10 * time.Second, 10 * time.Second, 3, true, 2},
		{20 * time.Second, 20 * time.Second, 4, true, 2},
		{time.Hour + 10*time.Second, 20 * time.Second, 4, false, 3},
	} {
		snapshot.CollectedAt = start.Add(step.after)
		updated := start.Add(step.payloadAfter).UTC()
		snapshot.Payload = fmt.Sprintf(`{"app":"mysql","instanceId":"db-1","serverId":"srv-1","status":"running","details":{"checkedAt":%q,"currentPrimaryEndpoint":"node-1:3306"},"updatedAt":%q}`,
			updated.Add(-time.Second).Format(time.RFC3339), updated.Format(time.RFC3339))
		saved, changed, err := db.UpsertStatusSnapshot(snapshot)
		if err != nil || changed != step.changed || saved.Version != step.version {
			t.Fatalf("after %v: changed=%v version=%d err=%v", step.after, changed, saved.Version, err)
		}
		live, err := db.GetStatusSnapshot(snapshot.Scope, snapshot.ResourceID)
		if err != nil || live.Payload != snapshot.Payload || live.Version != saved.Version || !live.CollectedAt.Equal(snapshot.CollectedAt) {
			t.Fatalf("after %v: live snapshot=%+v err=%v", step.after, live, err)
		}
		history, err := db.ListStatusSnapshotHistory(snapshot.Scope, snapshot.ResourceID, 10)
		if err != nil || len(history) != step.history {
			t.Fatalf("after %v: history length=%d want %d err=%v", step.after, len(history), step.history, err)
		}
		if len(history) > previousCount {
			if history[0].Payload != snapshot.Payload || history[0].Version != saved.Version || !history[0].CollectedAt.Equal(snapshot.CollectedAt) {
				t.Fatalf("after %v: history lost original observation: %+v", step.after, history[0])
			}
			previousCount = len(history)
		}
	}
}

func TestAppSnapshotHistoryKeepsMeaningfulChanges(t *testing.T) {
	base := StatusSnapshot{
		Scope: "app.instance", ResourceID: "db-1", ServerID: "srv-1", Status: "running", CollectedAt: time.Unix(0, 0),
		Payload: `{"app":"mysql","version":"8.4.13","topology":"innodb-cluster","message":"ok","updatedAt":"2026-01-02T03:04:05Z",
			"details":{"checkedAt":"2026-01-02T03:04:04Z","role":"PRIMARY","currentPrimaryEndpoint":"node-1:3306","timeout":"5s",
			"error":"","bytes":9007199254740992,"metadata":{"updatedAt":"2026-01-01T01:00:00Z","checkedAt":"2026-01-01T00:00:00Z"}}}`,
	}
	next := base
	next.CollectedAt = base.CollectedAt.Add(time.Second)
	next.Payload = strings.ReplaceAll(base.Payload, "T03:04:", "T03:05:")
	if recordSnapshotHistory(base, next, true) {
		t.Fatal("collector clocks alone created history")
	}
	for _, change := range []struct{ from, to string }{
		{"PRIMARY", "SECONDARY"}, {"node-1", "node-2"}, {"8.4.13", "8.4.14"}, {"innodb-cluster", "standalone"},
		{"ok", "degraded"}, {`"error":""`, `"error":"timeout"`}, {"5s", "6s"}, {"9007199254740992", "9007199254740993"},
		{"T01:00:00Z", "T01:01:00Z"}, {"T00:00:00Z", "T00:00:01Z"},
	} {
		modified := next
		modified.Payload = strings.Replace(next.Payload, change.from, change.to, 1)
		if modified.Payload == next.Payload || !recordSnapshotHistory(base, modified, true) {
			t.Errorf("lost %q -> %q", change.from, change.to)
		}
	}
	owner, status, failure := next, next, next
	owner.ServerID, status.Status, failure.LastError = "srv-2", "failed", "timeout"
	for _, modified := range []StatusSnapshot{owner, status, failure} {
		if !recordSnapshotHistory(base, modified, true) {
			t.Errorf("lost change to snapshot fields: %+v", modified)
		}
	}
}

func TestAppSnapshotHistoryLeavesOtherScopesAndLegacyPayloadsAlone(t *testing.T) {
	previous := StatusSnapshot{ResourceID: "instance", CollectedAt: time.Unix(0, 0), Payload: `{"updatedAt":"2026-01-02T03:04:05Z"}`}
	next := previous
	next.Payload = `{"updatedAt":"2026-01-02T03:05:05Z"}`
	for _, scope := range []string{"aifar.runtime", "server", "docker.summary", "other"} {
		previous.Scope, next.Scope = scope, scope
		if !recordSnapshotHistory(previous, next, true) {
			t.Errorf("sampled unexpected scope %q", scope)
		}
		unchanged := previous
		unchanged.CollectedAt = previous.CollectedAt.Add(time.Hour)
		if recordSnapshotHistory(previous, unchanged, false) {
			t.Errorf("added heartbeat for %q", scope)
		}
	}
	previous.Scope, next.Scope = "app.instance", "app.instance"
	for _, raw := range []string{"", "old status", "null", "[]", "{}", `{"updatedAt":123}`, `{"updatedAt":"old"}`, previous.Payload + " trailing"} {
		legacy := previous
		legacy.Payload = raw
		if !recordSnapshotHistory(legacy, next, true) || !recordSnapshotHistory(next, legacy, true) {
			t.Errorf("lost transition involving %q", raw)
		}
	}
}
