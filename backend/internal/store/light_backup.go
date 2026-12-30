package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"modernc.org/sqlite"
)

// A light backup never removes task metadata or changes the live database.
// Unknown, local-only and malformed timestamps are kept, regardless of age.
func init() {
	sqlite.MustRegisterDeterministicScalarFunction("aifar_backup_epoch", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		raw, _ := args[0].(string)
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05 -0700 MST", "2006-01-02 15:04:05 -0700", "2006-01-02 15:04:05Z07:00"} {
			if t, err := time.Parse(layout, raw); err == nil && t.Year() >= 1970 {
				return t.Unix(), nil
			}
		}
		return nil, nil
	})
}

type LightCutoffs struct{ Audit, Tasks time.Time }

func (p LightCutoffs) filter(table string) string {
	cutoff := p.Tasks
	if table == "audit_logs" {
		cutoff = p.Audit
	}
	if cutoff.IsZero() {
		return ""
	}
	when := fmt.Sprint(cutoff.Unix())
	expired := "aifar_backup_epoch(r.created_at) < " + when
	switch table {
	case "audit_logs", "status_snapshot_history":
	case "task_logs":
		expired += ` and exists(select 1 from tasks t where t.id=r.task_id
   and t.status in ('success','failed','cancelled','timeout') and t.interrupted_by_restart=0
   and aifar_backup_epoch(t.finished_at)<` + when + `
   and t.id not in (
    select task_id from mysql_offline_upgrade_checkpoints
    union select task_id from silo_offline_upgrade_checkpoints
    union select owner_task_id from operation_locks where status='active' and owner_task_id is not null
    union select task_id from aifar_orchestration_locks where status='active' and task_id is not null))`
	case "alert_events":
		expired += ` and exists(select 1 from alerts a where a.id=r.alert_id and a.status='resolved'
    and aifar_backup_epoch(a.resolved_at)<` + when + `)`
	default:
		return ""
	}
	return " where not coalesce((" + expired + "),0)"
}

type lightTable struct {
	name, fields, projection string
	count                    int
}
type lightSchema struct {
	DDL    []string
	Tables []lightTable
}

var lightID = regexp.MustCompile("^[A-Za-z_][A-Za-z_0-9]*$")
var lightDDL = regexp.MustCompile(`(?i)^CREATE (TABLE |(UNIQUE )?INDEX )`)

func readLightSchema(ctx context.Context, tx *sql.Tx) (lightSchema, error) {
	var layout lightSchema
	rows, err := tx.QueryContext(ctx, `select type,name,sql from sqlite_schema
 where sql is not null and name not glob 'sqlite_*' order by type desc,name`)
	if err != nil {
		return layout, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var kind, name, ddl string
		if err = rows.Scan(&kind, &name, &ddl); err != nil {
			return layout, err
		}
		if !lightID.MatchString(name) || (kind != "table" && kind != "index") || !lightDDL.MatchString(ddl) || strings.Contains(ddl, ";") {
			return layout, errors.New("unsupported backup schema")
		}
		layout.DDL = append(layout.DDL, ddl)
		if kind == "table" {
			names = append(names, name)
		}
	}
	if err = rows.Err(); err != nil {
		return layout, err
	}
	for _, required := range strings.Fields("users servers settings credentials app_instances tasks task_logs task_targets task_steps audit_logs alerts alert_events status_snapshot_history mysql_offline_upgrade_checkpoints silo_offline_upgrade_checkpoints schema_migrations") {
		if !slices.Contains(names, required) {
			return layout, errors.New("incomplete Panel schema")
		}
	}
	for _, name := range append(names, "sqlite_sequence") {
		columns, e := tx.QueryContext(ctx, `select name,hidden from pragma_table_xinfo(?) order by cid`, name)
		if e != nil {
			return layout, e
		}
		tab := lightTable{name: name, fields: "rowid", projection: "r.rowid", count: 1}
		for columns.Next() {
			var col string
			var hidden int
			if e = columns.Scan(&col, &hidden); e != nil {
				columns.Close()
				return layout, e
			}
			if !lightID.MatchString(col) || hidden != 0 || slices.Contains([]string{"oid", "rowid", "_rowid_"}, strings.ToLower(col)) {
				columns.Close()
				return layout, errors.New("unsupported backup column")
			}
			tab.fields += `,"` + col + `"`
			// Unary + suppresses driver conversion of DATETIME and BOOLEAN values.
			tab.projection += `,+r."` + col + `"`
			tab.count++
		}
		if e = columns.Err(); e != nil {
			return layout, e
		}
		if tab.count == 1 {
			return layout, errors.New("missing sequence or table")
		}
		layout.Tables = append(layout.Tables, tab)
	}
	return layout, nil
}

type lightProof struct {
	rows int64
	hash string
}

func digestValue(h hash.Hash, v any) error {
	var b [9]byte
	var payload []byte
	switch x := v.(type) {
	case nil:
	case int64:
		b[0] = 1
		binary.BigEndian.PutUint64(b[1:], uint64(x))
	case float64:
		b[0] = 2
		binary.BigEndian.PutUint64(b[1:], math.Float64bits(x))
	case string:
		b[0] = 3
		payload = []byte(x)
	case []byte:
		b[0] = 4
		payload = x
	default:
		return fmt.Errorf("unsupported backup value %T", v)
	}
	if b[0] >= 3 {
		binary.BigEndian.PutUint64(b[1:], uint64(len(payload)))
	}
	h.Write(b[:])
	h.Write(payload)
	return nil
}

// Stream one row at a time. Verify the persisted copy with the same typed,
// length-delimited digest including physical rowids and sequence high-water marks.
func (t lightTable) transfer(ctx context.Context, src, dst *sql.Tx, filter string) (proof lightProof, err error) {
	table := `"` + t.name + `"`
	rows, err := src.QueryContext(ctx, "select "+t.projection+" from "+table+" r not indexed"+filter+" order by r.rowid")
	if err != nil {
		return proof, err
	}
	defer rows.Close()
	var stmt *sql.Stmt
	if dst != nil {
		if t.name == "sqlite_sequence" {
			if _, err = dst.ExecContext(ctx, "delete from sqlite_sequence"); err != nil {
				return proof, err
			}
		}
		stmt, err = dst.PrepareContext(ctx, "insert into "+table+"("+t.fields+") values (?"+strings.Repeat(",?", t.count-1)+")")
		if err != nil {
			return proof, err
		}
		defer stmt.Close()
	}
	values := make([]any, t.count)
	scan := make([]any, t.count)
	for i := range values {
		scan[i] = &values[i]
	}
	h := sha256.New()
	for rows.Next() {
		if err = rows.Scan(scan...); err != nil {
			return proof, err
		}
		for _, v := range values {
			if err = digestValue(h, v); err != nil {
				return proof, err
			}
		}
		if stmt != nil {
			if _, err = stmt.ExecContext(ctx, values...); err != nil {
				return proof, err
			}
		}
		proof.rows++
	}
	proof.hash = string(h.Sum(nil))
	return proof, rows.Err()
}

func (s *Store) WriteLightBackup(ctx context.Context, path string, cutoffs LightCutoffs, capBytes int64) error {
	dsn, err := sqliteFileDSN(path, "rw")
	if err != nil {
		return err
	}
	dst, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer dst.Close()
	dst.SetMaxOpenConns(1)
	// All source reads use one snapshot. Release Panel's connection before
	// independently verifying the output. Never attach the source as writable.
	src, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer src.Rollback()
	layout, err := readLightSchema(ctx, src)
	if err != nil {
		return err
	}
	for _, p := range []string{"page_size", "auto_vacuum", "user_version", "application_id"} {
		var v int64
		if err = src.QueryRowContext(ctx, "pragma "+p).Scan(&v); err != nil {
			return err
		}
		if _, err = dst.ExecContext(ctx, fmt.Sprintf("pragma %s=%d", p, v)); err != nil {
			return err
		}
		if p == "page_size" {
			var maxPages int64
			if v <= 0 || capBytes < v {
				return errors.New("insufficient space")
			}
			if err = dst.QueryRowContext(ctx, fmt.Sprintf("pragma max_page_count=%d", capBytes/v)).Scan(&maxPages); err != nil || maxPages > capBytes/v {
				return errors.New("backup size limit")
			}
		}
	}
	if _, err = dst.ExecContext(ctx, "pragma trusted_schema=off;pragma synchronous=FULL;pragma foreign_keys=off"); err != nil {
		return err
	}
	tx, err := dst.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, ddl := range layout.DDL {
		if _, err = tx.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	proofs := make([]lightProof, len(layout.Tables))
	for i, t := range layout.Tables {
		proofs[i], err = t.transfer(ctx, src, tx, cutoffs.filter(t.name))
		if err != nil {
			return fmt.Errorf("copy %s: %w", t.name, err)
		}
	}
	if err = src.Rollback(); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if err = dst.Close(); err != nil {
		return err
	}
	return verifyLightBackup(ctx, path, layout, proofs)
}

func verifyLightBackup(ctx context.Context, path string, layout lightSchema, proofs []lightProof) error {
	copy, err := OpenReadOnlyWithSecret(path, "")
	if err != nil {
		return err
	}
	defer copy.Close()
	tx, err := copy.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var integrity string
	if err = tx.QueryRowContext(ctx, "pragma integrity_check(1)").Scan(&integrity); err != nil || integrity != "ok" {
		return errors.New("backup integrity")
	}
	var broken bool
	if err = tx.QueryRowContext(ctx, "select exists(select 1 from pragma_foreign_key_check)").Scan(&broken); err != nil || broken {
		return errors.New("backup foreign keys")
	}
	actual, err := readLightSchema(ctx, tx)
	if err != nil {
		return err
	}
	if !slices.Equal(actual.DDL, layout.DDL) || !slices.Equal(actual.Tables, layout.Tables) {
		return errors.New("backup schema mismatch")
	}
	for i, t := range actual.Tables {
		got, e := t.transfer(ctx, tx, nil, "")
		if e != nil {
			return e
		}
		if got != proofs[i] {
			return fmt.Errorf("backup verification failed: %s", t.name)
		}
	}
	return nil
}
