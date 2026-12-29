package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
)

const RetentionStateKey = "maintenance.retention.state.v1"

// Children must be visited before their parent task disappears.
var retentionTables = []string{
	"audit_logs", "task_logs", "task_steps", "task_targets", "tasks",
	"status_snapshot_history", "alert_events",
}

type RetentionCursor struct {
	Table   string           `json:"table"`
	After   int64            `json:"after"`
	Max     map[string]int64 `json:"max"`
	Scanned int64            `json:"scanned"`
	Deleted map[string]int64 `json:"deleted"`
}

// RemainingSpan estimates work without a COUNT across the history tables.
// Deleted rowids can leave gaps, so this is not an exact record count.
func (c RetentionCursor) RemainingSpan(audit, tasks bool) int64 {
	index := slices.Index(retentionTables, c.Table)
	if index < 0 {
		return 0
	}
	var total int64
	for _, name := range retentionTables[index:] {
		if name == "audit_logs" && !audit || name != "audit_logs" && !tasks {
			continue
		}
		n := c.Max[name]
		if name == c.Table {
			n -= c.After
		}
		total += max(0, n)
	}
	return total
}

func (s *Store) RetentionBusy() bool { return s.db.Stats().InUse > 0 }

type RetentionTiming struct {
	Queue, Transaction time.Duration
	Contended          bool
}

// RetentionBatch commits at most one bounded rowid window and its checkpoint
// together. The caller supplies the same cutoffs for the lifetime of a cursor.
// checkpoint must only serialize state: the transaction holds the DB connection.
func (s *Store) RetentionBatch(ctx context.Context, cursor RetentionCursor, auditCutoff, taskCutoff time.Time, limit int, checkpoint func(RetentionCursor) (string, error)) (RetentionCursor, error) {
	return s.MeasureRetentionBatch(ctx, cursor, auditCutoff, taskCutoff, limit, checkpoint, &RetentionTiming{})
}

func (s *Store) MeasureRetentionBatch(ctx context.Context, cursor RetentionCursor, auditCutoff, taskCutoff time.Time, limit int, checkpoint func(RetentionCursor) (string, error), timing *RetentionTiming) (RetentionCursor, error) {
	if cursor.Table == "done" {
		return cursor, nil
	}
	if limit <= 0 || checkpoint == nil {
		return cursor, errors.New("invalid retention batch parameters")
	}
	started := time.Now()
	conn, err := s.db.Conn(ctx)
	timing.Queue = time.Since(started)
	if err != nil {
		return cursor, err
	}
	defer conn.Close()
	waits := s.db.Stats().WaitCount
	started = time.Now()
	defer func() {
		timing.Transaction = time.Since(started)
		timing.Contended = s.db.Stats().WaitCount > waits
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return cursor, err
	}
	defer tx.Rollback()

	next := cursor
	next.Max = maps.Clone(cursor.Max)
	next.Deleted = maps.Clone(cursor.Deleted)
	if next.Deleted == nil {
		next.Deleted = make(map[string]int64)
	}
	if next.Table == "" && len(next.Max) == 0 && next.After == 0 {
		next.Max = make(map[string]int64)
		for _, table := range retentionTables {
			var high int64
			if err := tx.QueryRowContext(ctx, `select coalesce(max(rowid),0) from `+table).Scan(&high); err != nil {
				return cursor, err
			}
			next.Max[table] = high
		}
		next.Table = retentionTables[0]
	}
	index := slices.Index(retentionTables, next.Table)
	if index < 0 || next.After < 0 || next.After > next.Max[next.Table] {
		return cursor, errors.New("invalid retention cursor")
	}
	for _, table := range retentionTables {
		if _, ok := next.Max[table]; !ok {
			return cursor, errors.New("incomplete retention cursor")
		}
	}

	// Advance over empty or disabled tables without scheduling empty batches.
	scanned := false
	for ; index < len(retentionTables); index++ {
		table := retentionTables[index]
		next.Table = table
		cutoff := taskCutoff
		if table == "audit_logs" {
			cutoff = auditCutoff
		}
		if !cutoff.IsZero() && next.After < next.Max[table] {
			if scanned {
				break
			}
			err := next.cleanRetentionWindow(ctx, tx, table, cutoff, min(limit, historyRetentionBatchSize))
			if err != nil {
				return cursor, err
			}
			scanned = true
			if next.After < next.Max[table] {
				break
			}
		}
		next.After = 0
	}
	if index == len(retentionTables) {
		next.Table = "done"
	}
	payload, err := checkpoint(next)
	if err != nil {
		return cursor, err
	}
	if _, err := tx.ExecContext(ctx, `insert into settings(key,value,updated_at) values(?,?,?)
		on conflict(key) do update set value=excluded.value, updated_at=excluded.updated_at`,
		RetentionStateKey, payload, time.Now()); err != nil {
		return cursor, err
	}
	if err := tx.Commit(); err != nil {
		return cursor, err
	}
	return next, nil
}

func (c *RetentionCursor) retentionWindowQuery(table string, limit int) (string, []any) {
	// Keep eligibility OUT of WHERE so even a table with no expired rows is
	// read in bounded windows. LEFT JOIN does a primary-key lookup per child.
	const terminal = ` in ('success','failed','cancelled','timeout')`
	query := `select r.rowid, r.created_at, 1 from ` + table + ` r`
	args := []any{}
	switch table {
	case "task_logs", "task_steps", "task_targets":
		query = `select r.rowid, t.finished_at, coalesce(t.status` + terminal + `,0)
			from ` + table + ` r left join tasks t on t.id=r.task_id and t.rowid<=?`
		args = append(args, c.Max["tasks"])
	case "tasks":
		query = `select r.rowid, r.finished_at, r.status` + terminal + ` from tasks r`
	}
	query += ` where r.rowid>? and r.rowid<=? order by r.rowid limit ?`
	return query, append(args, c.After, c.Max[table], limit)
}

func (c *RetentionCursor) cleanRetentionWindow(ctx context.Context, tx *sql.Tx, table string, cutoff time.Time, limit int) error {
	query, args := c.retentionWindowQuery(table, limit)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	ids := make([]any, 0, limit)
	n := 0
	for rows.Next() {
		var stamp any
		var eligible bool
		if err := rows.Scan(&c.After, &stamp, &eligible); err != nil {
			return err
		}
		n++
		if eligible && retentionExpired(stamp, cutoff) {
			ids = append(ids, c.After)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	c.Scanned += int64(n)
	if n < limit {
		// The last row may have been removed since the high-water mark was read.
		c.After = c.Max[table]
	}
	if len(ids) == 0 {
		return nil
	}
	res, err := tx.ExecContext(ctx, `delete from `+table+` where rowid in (?`+strings.Repeat(",?", len(ids)-1)+")", ids...)
	if err != nil {
		return err
	}
	deleted, err := res.RowsAffected()
	if err != nil {
		return err
	}
	c.Deleted[table] += deleted
	return nil
}

// Compare instants, not SQLite text, since offsets and fractional precision
// vary. modernc decodes DATETIME columns except for some Go zone names.
func retentionExpired(stamp any, cutoff time.Time) bool {
	t, ok := stamp.(time.Time)
	if !ok {
		raw, _ := stamp.(string)
		parts := strings.Fields(raw)
		if len(parts) < 3 {
			return false
		}
		var err error
		t, err = time.Parse("2006-01-02 15:04:05 -0700", strings.Join(parts[:3], " "))
		if err != nil {
			return false
		}
	}
	return !t.IsZero() && t.Before(cutoff)
}
