package store

import (
	"database/sql"
	"encoding/json"
	"reflect"
	"strings"
	"time"

	"aifar-deployment/backend/internal/logmask"
)

func (s *Store) UpsertCollectorRun(run CollectorRun) error {
	run.Name = strings.TrimSpace(run.Name)
	if run.Name == "" {
		return sql.ErrNoRows
	}
	if run.Status == "" {
		run.Status = "unknown"
	}
	if run.UpdatedAt.IsZero() {
		run.UpdatedAt = time.Now()
	}
	run.LastError = logmask.Mask(run.LastError)
	_, err := s.db.Exec(`insert into collector_runs(name,target,status,last_error,started_at,finished_at,duration_ms,updated_at)
		values(?,?,?,?,?,?,?,?)
		on conflict(name) do update set
		target=excluded.target,status=excluded.status,last_error=excluded.last_error,
		started_at=excluded.started_at,finished_at=excluded.finished_at,
		duration_ms=excluded.duration_ms,updated_at=excluded.updated_at`,
		run.Name, run.Target, run.Status, run.LastError, nullableTime(run.StartedAt), nullableTime(run.FinishedAt), run.DurationMS, run.UpdatedAt)
	return err
}

func (s *Store) ListCollectorRuns() ([]CollectorRun, error) {
	rows, err := s.db.Query(`select name,coalesce(target,''),status,coalesce(last_error,''),started_at,finished_at,duration_ms,updated_at from collector_runs order by name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CollectorRun{}
	for rows.Next() {
		var run CollectorRun
		var startedAt, finishedAt sql.NullTime
		if err := rows.Scan(&run.Name, &run.Target, &run.Status, &run.LastError, &startedAt, &finishedAt, &run.DurationMS, &run.UpdatedAt); err != nil {
			return nil, err
		}
		run.StartedAt = nullTime(startedAt)
		run.FinishedAt = nullTime(finishedAt)
		out = append(out, run)
	}
	return out, rows.Err()
}

func (s *Store) UpsertStatusSnapshot(snapshot StatusSnapshot) (StatusSnapshot, bool, error) {
	snapshot.Scope = strings.TrimSpace(snapshot.Scope)
	snapshot.ResourceID = strings.TrimSpace(snapshot.ResourceID)
	if snapshot.Scope == "" || snapshot.ResourceID == "" {
		return snapshot, false, sql.ErrNoRows
	}
	if snapshot.Status == "" {
		snapshot.Status = "unknown"
	}
	if snapshot.CollectedAt.IsZero() {
		snapshot.CollectedAt = time.Now()
	}
	snapshot.UpdatedAt = time.Now()
	snapshot.LastError = logmask.Mask(snapshot.LastError)
	current, err := s.GetStatusSnapshot(snapshot.Scope, snapshot.ResourceID)
	if err != nil && !IsNotFound(err) {
		return snapshot, false, err
	}
	changed := IsNotFound(err) ||
		current.Status != snapshot.Status ||
		current.Payload != snapshot.Payload ||
		current.LastError != snapshot.LastError ||
		current.ServerID != snapshot.ServerID
	if changed {
		snapshot.Version = current.Version + 1
		if snapshot.Version < 1 {
			snapshot.Version = 1
		}
	} else {
		snapshot.Version = current.Version
	}
	// Check ownership in the write itself: replacement can commit after the
	// read above, including while a timed-out probe is finishing.
	result, err := s.db.Exec(`insert into status_snapshots(scope,resource_id,server_id,status,payload,last_error,version,collected_at,updated_at)
		select ?,?,?,?,?,?,?,?,?
		where ? <> 'app.instance' or not exists (
			select 1 from app_instances where id=? and server_id<>?
		)
		on conflict(scope,resource_id) do update set
		server_id=excluded.server_id,status=excluded.status,payload=excluded.payload,last_error=excluded.last_error,
		version=excluded.version,collected_at=excluded.collected_at,updated_at=excluded.updated_at`,
		snapshot.Scope, snapshot.ResourceID, snapshot.ServerID, snapshot.Status, snapshot.Payload, snapshot.LastError, snapshot.Version, snapshot.CollectedAt, snapshot.UpdatedAt,
		snapshot.Scope, snapshot.ResourceID, snapshot.ServerID)
	if err != nil {
		return snapshot, false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return snapshot, false, err
	}
	if rows == 0 {
		return snapshot, false, ErrAppInstanceConflict
	}
	if recordSnapshotHistory(current, snapshot, changed) {
		_, err = s.db.Exec(`insert into status_snapshot_history(scope,resource_id,server_id,status,payload,last_error,version,collected_at,created_at)
			values(?,?,?,?,?,?,?,?,?)`,
			snapshot.Scope, snapshot.ResourceID, snapshot.ServerID, snapshot.Status, snapshot.Payload, snapshot.LastError, snapshot.Version, snapshot.CollectedAt, time.Now())
	}
	return snapshot, changed, err
}

// Sample history only. The live payload, version and realtime changed flag
// still reflect every observation. Use the preceding snapshot, never a scan
// of the (potentially large) history table, to detect the first poll each UTC hour.
func recordSnapshotHistory(previous, next StatusSnapshot, changed bool) bool {
	if next.Scope != "app.instance" || previous.ResourceID == "" ||
		previous.ServerID != next.ServerID || previous.Status != next.Status || previous.LastError != next.LastError {
		return changed
	}
	newHour := next.CollectedAt.Truncate(time.Hour).After(previous.CollectedAt.Truncate(time.Hour))
	if !changed && !newHour {
		return false
	}
	before := appSnapshotHistoryState(previous.Payload)
	if before == nil {
		return changed
	}
	return newHour || !reflect.DeepEqual(before, appSnapshotHistoryState(next.Payload))
}

func appSnapshotHistoryState(payload string) map[string]any {
	decoder := json.NewDecoder(strings.NewReader(payload))
	decoder.UseNumber() // Keep exact counters, including values above 2^53.
	var state map[string]any
	if decoder.Decode(&state) != nil || strings.TrimSpace(payload[decoder.InputOffset():]) != "" {
		return nil
	}
	// Only these paths are poll timestamps in collectAppInstances. Preserve
	// business timestamps, timeouts, readings and any unrecognized legacy data.
	if !removePollTimestamp(state, "updatedAt") {
		return nil
	}
	details, _ := state["details"].(map[string]any)
	removePollTimestamp(details, "checkedAt")
	return state
}

func removePollTimestamp(fields map[string]any, key string) bool {
	value, ok := fields[key].(string)
	if !ok {
		return false
	}
	if _, err := time.Parse(time.RFC3339, value); err != nil {
		return false
	}
	delete(fields, key)
	return true
}

func (s *Store) GetStatusSnapshot(scope, resourceID string) (StatusSnapshot, error) {
	var snapshot StatusSnapshot
	err := s.db.QueryRow(`select scope,resource_id,coalesce(server_id,''),status,payload,coalesce(last_error,''),version,collected_at,updated_at
		from status_snapshots where scope=? and resource_id=?`, strings.TrimSpace(scope), strings.TrimSpace(resourceID)).
		Scan(&snapshot.Scope, &snapshot.ResourceID, &snapshot.ServerID, &snapshot.Status, &snapshot.Payload, &snapshot.LastError, &snapshot.Version, &snapshot.CollectedAt, &snapshot.UpdatedAt)
	return snapshot, err
}

func (s *Store) ListStatusSnapshots(scope, serverID string) ([]StatusSnapshot, error) {
	scope = strings.TrimSpace(scope)
	serverID = strings.TrimSpace(serverID)
	query := `select scope,resource_id,coalesce(server_id,''),status,payload,coalesce(last_error,''),version,collected_at,updated_at from status_snapshots`
	args := []any{}
	where := []string{}
	if scope != "" {
		where = append(where, "scope=?")
		args = append(args, scope)
	}
	if serverID != "" {
		where = append(where, "server_id=?")
		args = append(args, serverID)
	}
	if len(where) > 0 {
		query += " where " + strings.Join(where, " and ")
	}
	query += " order by scope, resource_id"
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StatusSnapshot{}
	for rows.Next() {
		var snapshot StatusSnapshot
		if err := rows.Scan(&snapshot.Scope, &snapshot.ResourceID, &snapshot.ServerID, &snapshot.Status, &snapshot.Payload, &snapshot.LastError, &snapshot.Version, &snapshot.CollectedAt, &snapshot.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, snapshot)
	}
	return out, rows.Err()
}

func (s *Store) ListStatusSnapshotHistory(scope, resourceID string, limit int) ([]StatusSnapshotHistory, error) {
	scope = strings.TrimSpace(scope)
	resourceID = strings.TrimSpace(resourceID)
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	args := []any{}
	query := `select id,scope,resource_id,coalesce(server_id,''),status,payload,coalesce(last_error,''),version,collected_at,created_at from status_snapshot_history`
	where := []string{}
	if scope != "" {
		where = append(where, "scope=?")
		args = append(args, scope)
	}
	if resourceID != "" {
		where = append(where, "resource_id=?")
		args = append(args, resourceID)
	}
	if len(where) > 0 {
		query += " where " + strings.Join(where, " and ")
	}
	query += " order by created_at desc, id desc limit ?"
	args = append(args, limit)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StatusSnapshotHistory{}
	for rows.Next() {
		var item StatusSnapshotHistory
		if err := rows.Scan(&item.ID, &item.Scope, &item.ResourceID, &item.ServerID, &item.Status, &item.Payload, &item.LastError, &item.Version, &item.CollectedAt, &item.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
