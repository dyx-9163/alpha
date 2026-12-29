package reclaim

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func testSQLiteOpen(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	return db
}

func testSQLiteExec(t *testing.T, db *sql.DB, stmt string) {
	t.Helper()
	if _, err := db.Exec(stmt); err != nil {
		t.Fatal(err)
	}
}

func testSQLiteFiles(t *testing.T, mode string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "source # 中文 %.db")
	out := filepath.Join(dir, "output ' 中文 %.db")
	db := testSQLiteOpen(t, src)
	defer db.Close()
	testSQLiteExec(t, db, "pragma journal_mode="+mode)
	testSQLiteExec(t, db, `pragma user_version=57;
		pragma application_id=114515;
		create table users(id integer primary key autoincrement, name text not null unique);
		create table credentials(user_id integer references users(id), value blob);
		create table task_logs(id integer primary key, payload blob);
		create table settings(key text primary key, value text) without rowid;
		create table "table""quoted"(v real, d datetime);
		create index credential_user on credentials(user_id);
		create view user_view as select name from users;
		insert into users(name) values ('kept'),('removed');
		delete from users where name='removed';
		insert into credentials values (1,x'007fff'), (null,null);
		insert into task_logs values (7,zeroblob(1048576)),(19,x'abcd');
		delete from task_logs where id=7;
		insert into settings values ('mode','primary'), ('empty',null);
		insert into "table""quoted" values (0.25,'2026-01-02T18:00:00+08:00')`)
	if err := os.WriteFile(out, nil, 0600); err != nil {
		t.Fatal(err)
	}
	return src, out
}

func TestPrepareSQLiteRoundTrip(t *testing.T) {
	for _, mode := range []string{"delete", "wal"} {
		t.Run(mode, func(t *testing.T) {
			src, out := testSQLiteFiles(t, mode)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var stages []string
			verify, err := Prepare(ctx, src, out, func(stage string) { stages = append(stages, stage) })
			if err != nil {
				t.Fatal(err, stages)
			}
			cancel()
			if !slices.Equal(stages, []string{"checkpoint", "compact", "verify"}) {
				t.Fatal(stages)
			}
			before, err := os.Stat(src)
			if err != nil {
				t.Fatal(err)
			}
			after, err := os.Stat(out)
			if err != nil || after.Size() >= before.Size() || !cleanSQLiteFiles(src) || !cleanSQLiteFiles(out) {
				t.Fatal("expected compact clean files")
			}
			live := filepath.Join(filepath.Dir(out), "live.db")
			if err := os.Rename(out, live); err != nil {
				t.Fatal(err)
			}
			if err := verify(live); err != nil {
				t.Fatal(err)
			}
			db := testSQLiteOpen(t, live)
			defer db.Close()
			for query, want := range map[string]string{
				"pragma journal_mode": mode, "pragma user_version": "57", "pragma application_id": "114515",
				"select name from user_view":                         "kept",
				"select hex(value) from credentials where user_id=1": "007FFF",
				"select seq from sqlite_sequence where name='users'": "2",
				"select value from settings where key='mode'":        "primary",
				"select id from task_logs":                           "19",
			} {
				var got string
				if err := db.QueryRow(query).Scan(&got); err != nil || got != want {
					t.Fatalf("%s: %q, %v", query, got, err)
				}
			}
			testSQLiteExec(t, db, "insert into users(name) values ('next')")
		})
	}
}

func TestPrepareSQLitePendingWAL(t *testing.T) {
	src, out := testSQLiteFiles(t, "wal")
	db := testSQLiteOpen(t, src)
	defer db.Close()
	testSQLiteExec(t, db, `pragma wal_autocheckpoint=0; insert into users(name) values ('committed-in-wal')`)
	// Copy a quiet, committed WAL snapshot into a separate temporary directory.
	// The originals remain open so the last close cannot checkpoint them yet.
	restored := filepath.Join(t.TempDir(), "pending.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		b, err := os.ReadFile(src + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(restored+suffix, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	verify, err := Prepare(t.Context(), restored, out, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := verify(out); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{restored, out} {
		if !cleanSQLiteFiles(path) {
			t.Fatal("sidecars remain")
		}
		copyDB := testSQLiteOpen(t, path)
		var count int
		err := copyDB.QueryRow("select count(*) from users where name='committed-in-wal'").Scan(&count)
		copyDB.Close()
		if err != nil || count != 1 {
			t.Fatal("committed WAL data missing", err)
		}
	}
}

func TestPrepareSQLiteLocked(t *testing.T) {
	for _, mode := range []string{"delete", "wal"} {
		t.Run(mode, func(t *testing.T) {
			src, out := testSQLiteFiles(t, mode)
			db := testSQLiteOpen(t, src)
			defer db.Close()
			testSQLiteExec(t, db, "begin immediate; update users set name='pending'")
			if verify, err := Prepare(t.Context(), src, out, nil); err == nil || verify != nil {
				t.Fatal("accepted a writer")
			}
			testSQLiteExec(t, db, "rollback")
			db.Close()
			if _, err := Prepare(t.Context(), src, out, func(stage string) {
				if stage != "compact" && stage != "verify" {
					return
				}
				rival := testSQLiteOpen(t, src)
				defer rival.Close()
				if _, err := rival.Exec("update users set name='unexpected'"); err == nil {
					t.Fatal("unexpected writer acquired SQLite lock")
				}
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPrepareSQLiteRejectUnsafeFiles(t *testing.T) {
	for _, issue := range []string{"missing source", "missing output", "nonempty output", "journal", "stale output WAL", "corrupt", "foreign key"} {
		t.Run(issue, func(t *testing.T) {
			src, out := testSQLiteFiles(t, "delete")
			const marker = "synthetic-private"
			write := func(name string) {
				t.Helper()
				if err := os.WriteFile(name, []byte(marker), 0600); err != nil {
					t.Fatal(err)
				}
			}
			switch issue {
			case "missing source":
				src += ".missing"
			case "missing output":
				out += ".missing"
			case "nonempty output":
				write(out)
			case "journal":
				write(src + "-journal")
			case "stale output WAL":
				write(out + "-wal")
			case "corrupt":
				write(src)
			case "foreign key":
				db := testSQLiteOpen(t, src)
				testSQLiteExec(t, db, "pragma foreign_keys=off; insert into credentials values (999,null)")
				db.Close()
			}
			verify, err := Prepare(t.Context(), src, out, nil)
			if err == nil || verify != nil || strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), src) {
				t.Fatal("expected sanitized rejection")
			}
			if issue == "missing source" {
				if _, err := os.Stat(src); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("missing source recreated")
				}
			}
			data, err := os.ReadFile(out)
			switch issue {
			case "missing output":
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("missing output recreated")
				}
			case "nonempty output":
				if err != nil || string(data) != marker {
					t.Fatal("existing output overwritten")
				}
			default:
				if err != nil || len(data) != 0 {
					t.Fatal("unexpected output")
				}
			}
		})
	}
}

func TestPrepareSQLiteVerifyBeforeSwap(t *testing.T) {
	src, out := testSQLiteFiles(t, "delete")
	verify, err := Prepare(t.Context(), src, out, func(stage string) {
		if stage == "verify" {
			db := testSQLiteOpen(t, out)
			defer db.Close()
			testSQLiteExec(t, db, "update users set name='different'")
		}
	})
	if !errors.Is(err, errSQLiteDiff) || verify != nil {
		t.Fatal("modified candidate accepted")
	}
	db := testSQLiteOpen(t, src)
	defer db.Close()
	var name string
	if err := db.QueryRow("select name from users").Scan(&name); err != nil || name != "kept" {
		t.Fatal("source changed")
	}
}

func TestPrepareSQLiteRejectChanges(t *testing.T) {
	for _, stmt := range []string{
		"update credentials set value=x'01' where user_id=1",
		"update settings set value='synthetic-private' where key='mode'",
		"delete from task_logs",
		"drop view user_view",
		"pragma user_version=9",
		"pragma journal_mode=wal",
	} {
		t.Run(stmt, func(t *testing.T) {
			src, out := testSQLiteFiles(t, "delete")
			verify, err := Prepare(t.Context(), src, out, nil)
			if err != nil {
				t.Fatal(err)
			}
			db := testSQLiteOpen(t, out)
			testSQLiteExec(t, db, stmt)
			db.Close()
			if err := verify(out); err == nil || strings.Contains(err.Error(), "synthetic-private") {
				t.Fatal("expected sanitized verification failure")
			}
		})
	}
}

func TestPrepareSQLiteCancel(t *testing.T) {
	for _, stage := range []string{"checkpoint", "compact", "verify"} {
		t.Run(stage, func(t *testing.T) {
			src, out := testSQLiteFiles(t, "delete")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			verify, err := Prepare(ctx, src, out, func(code string) {
				if code == stage {
					cancel()
				}
			})
			if verify != nil || !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			db := testSQLiteOpen(t, src)
			defer db.Close()
			testSQLiteExec(t, db, "begin exclusive; rollback")
		})
	}
}
