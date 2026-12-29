package reclaim

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	_ "modernc.org/sqlite"
)

var (
	errSQLiteFiles   = errors.New("unsafe SQLite file or pending journal")
	errSQLiteLocked  = errors.New("cannot exclusively open SQLite database")
	errSQLiteWAL     = errors.New("SQLite checkpoint failed")
	errSQLiteCompact = errors.New("SQLite compact failed")
	errSQLiteCheck   = errors.New("SQLite validation failed")
	errSQLiteDiff    = errors.New("SQLite contents do not match")
)

// Prepare requires the Panel process lock, a drained pool, and a private empty
// destination. It leaves file replacement and durability barriers to the caller.
func Prepare(ctx context.Context, source, output string, progress func(string)) (func(livePath string) error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	source, original, err := sqlitePath(source, false)
	if err != nil {
		return nil, err
	}
	output, destination, err := sqlitePath(output, true)
	if err != nil || os.SameFile(original, destination) || !cleanSQLiteFiles(output) {
		return nil, errSQLiteFiles
	}
	notify := func(stage string) {
		if progress != nil {
			progress(stage)
		}
	}
	notify("checkpoint")
	var want sqliteManifest
	err = exclusiveSQLite(ctx, source, func(conn *sql.Conn) error {
		var before, after int64
		if conn.QueryRowContext(ctx, "pragma data_version").Scan(&before) != nil {
			return errSQLiteCheck
		}
		var err error
		want, err = inspectSQLite(ctx, conn)
		if err != nil {
			return err
		}
		notify("compact")
		if !sameSQLiteFile(output, destination, true) || !cleanSQLiteFiles(output) {
			return errSQLiteFiles
		}
		if _, err := conn.ExecContext(ctx, "vacuum main into ?", output); err != nil {
			return errSQLiteCompact
		}
		notify("verify")
		if !sameSQLiteFile(output, destination, false) || !cleanSQLiteFiles(output) {
			return errSQLiteFiles
		}
		// VACUUM increments the internal schema cookie. The application version
		// and the schema definitions must be preserved exactly.
		want.SchemaCookie = int32(want.SchemaCookie + 1)
		if err := verifySQLite(ctx, output, want, true); err != nil {
			return err
		}
		if conn.QueryRowContext(ctx, "pragma data_version").Scan(&after) != nil || after != before {
			return errSQLiteDiff
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !sameSQLiteFile(source, original, false) || !sameSQLiteFile(output, destination, false) {
		return nil, errSQLiteFiles
	}
	// Once the caller starts the swap, cancellation must not bypass validation.
	return func(livePath string) error {
		path, _, err := sqlitePath(livePath, false)
		if err != nil || !cleanSQLiteFiles(path) {
			return errSQLiteFiles
		}
		return verifySQLite(context.Background(), path, want, false)
	}, nil
}

func sqlitePath(path string, empty bool) (string, os.FileInfo, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", nil, errSQLiteFiles
	}
	info, err := os.Lstat(abs)
	if err != nil || !info.Mode().IsRegular() || (info.Size() == 0) != empty {
		return "", nil, errSQLiteFiles
	}
	return abs, info, nil
}

func sameSQLiteFile(path string, expected os.FileInfo, empty bool) bool {
	_, current, err := sqlitePath(path, empty)
	return err == nil && os.SameFile(expected, current)
}

func cleanSQLiteFiles(path string) bool {
	for _, suffix := range []string{"-journal", "-wal", "-shm"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

// Use a single physical connection. EXCLUSIVE locking mode retains SQLite's
// file lock across COMMIT, so VACUUM can run outside an explicit transaction.
func exclusiveSQLite(ctx context.Context, path string, run func(*sql.Conn) error) (err error) {
	defer func() {
		if ctx.Err() != nil {
			err = ctx.Err()
		} else if err == nil && !cleanSQLiteFiles(path) {
			err = errSQLiteFiles
		}
	}()
	for _, suffix := range []string{"-journal", "-wal", "-shm"} {
		info, statErr := os.Lstat(path + suffix)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil || !info.Mode().IsRegular() || suffix == "-journal" {
			return errSQLiteFiles
		}
	}
	slash := filepath.ToSlash(path)
	if filepath.VolumeName(path) != "" && !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	uri := url.URL{Scheme: "file", Path: slash, RawQuery: "mode=rw&_pragma=busy_timeout(0)"}
	db, openErr := sql.Open("sqlite", uri.String())
	if openErr != nil {
		return errSQLiteLocked
	}
	defer func() {
		if db.Close() != nil && err == nil {
			err = errSQLiteLocked
		}
	}()
	db.SetMaxOpenConns(1)
	conn, connErr := db.Conn(ctx)
	if connErr != nil {
		return errSQLiteLocked
	}
	defer conn.Close()
	var mode string
	// Open WAL in normal mode first. Starting in exclusive mode would bypass
	// an existing -shm index, leaving it behind after the checkpoint.
	if conn.QueryRowContext(ctx, "pragma journal_mode").Scan(&mode) != nil {
		return errSQLiteLocked
	}
	if conn.QueryRowContext(ctx, "pragma locking_mode=exclusive").Scan(&mode) != nil || mode != "exclusive" {
		return errSQLiteLocked
	}
	if _, err := conn.ExecContext(ctx, "begin exclusive"); err != nil {
		return errSQLiteLocked
	}
	if _, err := conn.ExecContext(ctx, "commit"); err != nil {
		return errSQLiteLocked
	}
	var busy, frames, checkpointed int
	if conn.QueryRowContext(ctx, "pragma wal_checkpoint(truncate)").Scan(&busy, &frames, &checkpointed) != nil ||
		busy != 0 || frames != checkpointed || frames > 0 {
		return errSQLiteWAL
	}
	return run(conn)
}

func verifySQLite(ctx context.Context, path string, want sqliteManifest, prepare bool) error {
	return exclusiveSQLite(ctx, path, func(conn *sql.Conn) error {
		// VACUUM INTO normally creates a DELETE-mode file even for WAL inputs.
		if prepare && want.Journal == "wal" {
			var mode string
			if conn.QueryRowContext(ctx, "pragma journal_mode=wal").Scan(&mode) != nil || mode != "wal" {
				return errSQLiteWAL
			}
		}
		got, err := inspectSQLite(ctx, conn)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(got, want) {
			return errSQLiteDiff
		}
		return nil
	})
}

type sqliteManifest struct {
	SchemaCookie                                     int32
	UserVersion, ApplicationID, PageSize, AutoVacuum int64
	Journal, Encoding                                string
	Schema                                           [sha256.Size]byte
	Tables                                           map[string]sqliteTable
}

type sqliteTable struct {
	Rows   int64
	Digest [sha256.Size]byte
}

func inspectSQLite(ctx context.Context, conn *sql.Conn) (sqliteManifest, error) {
	var m sqliteManifest
	var result string
	if conn.QueryRowContext(ctx, "pragma integrity_check").Scan(&result) != nil || result != "ok" {
		return m, errSQLiteCheck
	}
	if err := conn.QueryRowContext(ctx, "pragma foreign_key_check").Scan(); !errors.Is(err, sql.ErrNoRows) {
		return m, errSQLiteCheck
	}
	for pragma, value := range map[string]any{
		"schema_version": &m.SchemaCookie, "user_version": &m.UserVersion,
		"application_id": &m.ApplicationID, "page_size": &m.PageSize,
		"auto_vacuum": &m.AutoVacuum, "journal_mode": &m.Journal, "encoding": &m.Encoding,
	} {
		if conn.QueryRowContext(ctx, "pragma "+pragma).Scan(value) != nil {
			return m, errSQLiteCheck
		}
	}
	if m.Journal != "wal" && m.Journal != "delete" {
		return m, errSQLiteCheck
	}
	// Physical root page numbers change during compaction.
	schema, err := sqliteDigest(ctx, conn, `select type,name,tbl_name,sql from sqlite_schema order by type,name`)
	if err != nil {
		return m, err
	}
	m.Schema = schema.Digest
	names, err := conn.QueryContext(ctx, `select name from sqlite_schema where type='table'`)
	if err != nil {
		return m, errSQLiteCheck
	}
	defer names.Close()
	m.Tables = make(map[string]sqliteTable)
	for names.Next() {
		var name string
		if names.Scan(&name) != nil {
			return m, errSQLiteCheck
		}
		m.Tables[name] = sqliteTable{}
	}
	if names.Err() != nil || len(m.Tables) == 0 {
		return m, errSQLiteCheck
	}
	for name := range m.Tables {
		id := `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
		var table sqliteTable
		switch name {
		case "task_logs", "audit_logs", "status_snapshot_history", "alert_events":
			// Avoid sorting or pulling multi-gigabyte history payloads into Go.
			if conn.QueryRowContext(ctx, "select count(*) from "+id).Scan(&table.Rows) != nil {
				return m, errSQLiteCheck
			}
		default:
			// A table scan follows the B-tree in key order. Implicit rowids may
			// change during VACUUM and are deliberately excluded.
			table, err = sqliteDigest(ctx, conn, "select * from "+id+" not indexed")
			if err != nil {
				return m, err
			}
		}
		m.Tables[name] = table
	}
	return m, nil
}

// Hash a typed, length-delimited stream without retaining any credentials,
// configuration values or other application data in the returned verifier.
func sqliteDigest(ctx context.Context, conn *sql.Conn, query string) (sqliteTable, error) {
	var table sqliteTable
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return table, errSQLiteCheck
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return table, errSQLiteCheck
	}
	values := make([]any, len(columns))
	args := make([]any, len(columns))
	for i := range args {
		args[i] = &values[i]
	}
	h := sha256.New()
	for rows.Next() {
		if rows.Scan(args...) != nil {
			return table, errSQLiteCheck
		}
		for _, v := range values {
			switch item := v.(type) {
			case string:
				fmt.Fprintf(h, "s%d:", len(item))
				h.Write([]byte(item))
			case []byte:
				fmt.Fprintf(h, "b%d:", len(item))
				h.Write(item)
			default:
				fmt.Fprintf(h, "%T:%v;", item, item)
			}
		}
		table.Rows++
	}
	if rows.Err() != nil {
		return table, errSQLiteCheck
	}
	copy(table.Digest[:], h.Sum(nil))
	return table, nil
}
