package reclaim

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	switchID      = "tsk_0123456789abcdef01234567"
	otherSwitchID = "tsk_abcdef0123456789abcdef01"
)

func switchRequest(t *testing.T, mode string, archive bool) Request {
	t.Helper()
	path, _ := testSQLiteFiles(t, mode)
	return Request{
		Path: path, BackupDir: filepath.Join(t.TempDir(), "backup"), Archive: archive, FreeBefore: 1000,
		Operation: Operation{ID: switchID, StartedAt: time.Now()},
		Probe: func(name string) error {
			db := testSQLiteOpen(t, name)
			defer db.Close()
			var journal, user string
			if err := db.QueryRow("pragma journal_mode").Scan(&journal); err != nil {
				return err
			}
			if err := db.QueryRow("select name from users where id=1").Scan(&user); err != nil {
				return err
			}
			if journal != mode || user != "kept" {
				return errors.New("unexpected database contents")
			}
			return nil
		},
	}
}

func switchMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func switchDigest(t *testing.T, path string) string {
	t.Helper()
	value, err := digest(path)
	switchMust(t, err)
	return value
}

func switchAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s absent, got %v", path, err)
	}
}

func switchRecord(t *testing.T, path, status string) Record {
	t.Helper()
	r, err := Read(path)
	switchMust(t, err)
	if r.Operation.ID != switchID || r.Operation.Status != status {
		t.Fatalf("unexpected persisted operation %+v, want %s", r.Operation, status)
	}
	return r
}

func TestReclaimRunRecoverRelease(t *testing.T) {
	for _, mode := range []string{"delete", "wal"} {
		t.Run(mode, func(t *testing.T) {
			req := switchRequest(t, mode, mode == "wal")
			path := req.Path
			start := switchDigest(t, path)
			var probes []string
			probe := req.Probe
			req.Probe = func(p string) error {
				probes = append(probes, p)
				return probe(p)
			}
			r, err := Run(t.Context(), req)
			switchMust(t, err)
			op := r.Operation
			if op.Status != "success" || op.Stage != "complete" || !op.Retained || op.Archived != req.Archive || op.AfterBytes <= 0 || op.AfterBytes >= op.BeforeBytes || op.FinishedAt.IsZero() {
				t.Fatalf("unexpected success record %+v", op)
			}
			if len(probes) != 2 || probes[0] != r.candidate(path) || probes[1] != path {
				t.Fatal(probes)
			}
			switchAbsent(t, r.candidate(path))
			old, err := regular(r.original(path))
			switchMust(t, err)
			live, err := regular(path)
			switchMust(t, err)
			if os.SameFile(old, live) || old.Size() != op.BeforeBytes || live.Size() != op.AfterBytes || old.Mode().Perm() != live.Mode().Perm() || switchDigest(t, r.original(path)) != start {
				t.Fatal("original not retained separately or candidate metadata incorrect")
			}
			archive := r.archive(req.BackupDir)
			if req.Archive {
				copyInfo, err := regular(archive)
				switchMust(t, err)
				if os.SameFile(copyInfo, old) || os.SameFile(copyInfo, live) || switchDigest(t, archive) != start || r.ArchiveDigest != start {
					t.Fatal("archive is not an independent verified copy")
				}
			} else {
				switchAbsent(t, archive)
			}
			next := req
			next.Operation.ID = otherSwitchID
			if _, err := Run(t.Context(), next); !errors.Is(err, ErrConflict) {
				t.Fatal("overlapping operation accepted", err)
			}
			// A later committed write must survive both startup recovery and explicit release.
			db := testSQLiteOpen(t, path)
			testSQLiteExec(t, db, "insert into users(name) values ('after-switch')")
			switchMust(t, db.Close())
			changed := switchDigest(t, path)
			switchMust(t, Recover(path))
			if !switchRecord(t, path, "success").Operation.Retained || switchDigest(t, path) != changed {
				t.Fatal("recovery reverted a committed write")
			}
			samples := 0
			available := func() (uint64, error) {
				if switchRecord(t, path, "success").Operation.Retained {
					t.Fatal("sampling before release was durable")
				}
				samples++
				if samples == 1 {
					return req.FreeBefore - 1, nil
				}
				return req.FreeBefore + 4321, nil
			}
			if _, err := Release(path, req.BackupDir, otherSwitchID, available); !errors.Is(err, ErrConflict) {
				t.Fatal("released using another operation ID", err)
			}
			if switchDigest(t, r.original(path)) != start {
				t.Fatal("original changed before release")
			}
			released, err := Release(path, req.BackupDir, switchID, available)
			switchMust(t, err)
			saved := switchRecord(t, path, "success").Operation
			if samples != 2 || released.Operation.Retained || released.Operation.ReleasedBytes != 4321 || saved.Retained || saved.ReleasedBytes != 4321 {
				t.Fatalf("unexpected release %+v", released.Operation)
			}
			switchAbsent(t, r.original(path))
			if req.Archive && switchDigest(t, archive) != start {
				t.Fatal("archive removed by release")
			}
			if _, err := Release(path, req.BackupDir, switchID, available); !errors.Is(err, ErrConflict) {
				t.Fatal("duplicate release accepted", err)
			}
			switchMust(t, Recover(path))
			if switchDigest(t, path) != changed {
				t.Fatal("new data was lost")
			}
			switchMust(t, probe(path))
		})
	}
}

func TestNetFreeGainBounded(t *testing.T) {
	for _, tt := range []struct {
		name string
		free []uint64
		want int64
	}{
		{"transient error and delayed blocks", []uint64{0, 900, 1000, 1050}, 50},
		{"no gain", []uint64{900, 1000, 900, 900}, 0},
		{"unavailable", []uint64{0, 0, 0, 0}, 0},
		{"visible immediately", []uint64{1400}, 400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var slept time.Duration
			i := 0
			got := netFreeGain(1000, func() (uint64, error) {
				free := tt.free[i]
				i++
				if free == 0 {
					return 0, errors.New("statfs unavailable")
				}
				return free, nil
			}, func(delay time.Duration) { slept += delay })
			if got != tt.want || i != len(tt.free) || slept <= 0 || slept > 400*time.Millisecond {
				t.Fatalf("gain=%d samples=%d wait=%v", got, i, slept)
			}
		})
	}
}

func TestReclaimRunRollback(t *testing.T) {
	for _, failure := range []string{"probe", "panic", "validation"} {
		t.Run(failure, func(t *testing.T) {
			req := switchRequest(t, "wal", false)
			path := req.Path
			start := switchDigest(t, path)
			fault := errors.New("probe rejected candidate")
			probe := req.Probe
			switched := false
			req.Probe = func(p string) error {
				if p == path {
					if failure == "panic" {
						panic("post-switch probe")
					}
					return fault
				}
				return probe(p)
			}
			req.Progress = func(op Operation) {
				if op.Stage == "validate" {
					switched = true
					if failure == "validation" {
						db := testSQLiteOpen(t, path)
						testSQLiteExec(t, db, "update settings set value='different' where key='mode'")
						switchMust(t, db.Close())
					}
				}
			}
			r, err := Run(t.Context(), req)
			if !switched || err == nil || r.Operation.Status != "rolled_back" || r.Operation.Retained {
				t.Fatalf("expected rollback, got %+v %v", r.Operation, err)
			}
			if failure == "probe" && !errors.Is(err, fault) || failure == "validation" && !errors.Is(err, errSQLiteDiff) {
				t.Fatal("unexpected failure", err)
			}
			switchMust(t, Recover(path))
			switchRecord(t, path, "rolled_back")
			switchAbsent(t, r.candidate(path))
			switchAbsent(t, r.original(path))
			if switchDigest(t, path) != start {
				t.Fatal("failed to restore exact original")
			}
			switchMust(t, probe(path))
		})
	}
}

func TestReclaimRecoverInterruptedSwitch(t *testing.T) {
	for _, stage := range []string{"drain", "before-link", "after-link", "after-rename", "after-release", "missing-original"} {
		t.Run(stage, func(t *testing.T) {
			req := switchRequest(t, "delete", false)
			path := req.Path
			start := switchDigest(t, path)
			info, err := regular(path)
			switchMust(t, err)
			r := Record{Operation: req.Operation, OriginalSize: info.Size(), OriginalTime: info.ModTime().UnixNano()}
			switch stage {
			case "after-rename", "after-release", "missing-original":
				r, err = Run(t.Context(), req)
				switchMust(t, err)
				if stage != "after-rename" {
					switchMust(t, os.Remove(r.original(path)))
				}
			default:
				switchMust(t, os.WriteFile(r.candidate(path), []byte("partial"), 0600))
				if stage == "after-link" {
					switchMust(t, os.Link(path, r.original(path)))
				}
			}
			if stage != "after-release" {
				r.Operation.Status, r.Operation.Stage = "running", "switch"
				r.Operation.FinishedAt = time.Time{}
				r.Operation.Retained = false
				if stage == "drain" {
					r.Operation.Stage = "drain"
				}
				switchMust(t, r.save(path))
			}
			current := switchDigest(t, path)
			err = Recover(path)
			if stage == "missing-original" {
				if !errors.Is(err, ErrRecovery) || switchDigest(t, path) != current {
					t.Fatal("unsafe recovery", err)
				}
				switchRecord(t, path, "running")
				return
			}
			switchMust(t, err)
			switchMust(t, Recover(path))
			wantStatus, wantDigest := "rolled_back", start
			switch stage {
			case "drain":
				wantStatus = "failed"
			case "after-release":
				wantStatus, wantDigest = "success", current
			}
			if switchRecord(t, path, wantStatus).Operation.Retained || switchDigest(t, path) != wantDigest {
				t.Fatal("wrong recovery result")
			}
			switchAbsent(t, r.candidate(path))
			switchAbsent(t, r.original(path))
			switchMust(t, req.Probe(path))
		})
	}
}

func TestReclaimKeepsOriginalIfLiveDatabaseIsLost(t *testing.T) {
	for _, issue := range []string{"truncated", "replaced"} {
		t.Run(issue, func(t *testing.T) {
			req := switchRequest(t, "delete", false)
			r, err := Run(t.Context(), req)
			switchMust(t, err)
			prev := switchDigest(t, r.original(req.Path))
			if issue == "truncated" {
				switchMust(t, os.Truncate(req.Path, 0))
			} else {
				switchMust(t, os.Rename(req.Path, req.Path+".moved"))
				switchMust(t, os.WriteFile(req.Path, make([]byte, 4096), 0600))
			}
			if !errors.Is(Recover(req.Path), ErrRecovery) {
				t.Fatal("unsafe live database accepted on startup")
			}
			if _, err = Release(req.Path, req.BackupDir, switchID, nil); !errors.Is(err, ErrConflict) {
				t.Fatal("unsafe release", err)
			}
			if switchDigest(t, r.original(req.Path)) != prev {
				t.Fatal("lost original")
			}
		})
	}
}

func TestReclaimRejectChangedBackup(t *testing.T) {
	for _, issue := range []string{"missing", "truncated", "alias", "changed-archive", "changed-original"} {
		t.Run(issue, func(t *testing.T) {
			req := switchRequest(t, "delete", true)
			r, err := Run(t.Context(), req)
			switchMust(t, err)
			old, archive := r.original(req.Path), r.archive(req.BackupDir)
			original, live := switchDigest(t, old), switchDigest(t, req.Path)
			switch issue {
			case "missing":
				switchMust(t, os.Remove(archive))
			case "truncated":
				switchMust(t, os.Truncate(archive, 128))
			case "alias":
				switchMust(t, os.Remove(archive))
				switchMust(t, os.Link(old, archive))
			case "changed-archive":
				// Replace one byte without changing file length. Force a distinct mtime
				// on filesystems whose timestamp precision is coarser than the test.
				f, err := os.OpenFile(archive, os.O_WRONLY, 0)
				switchMust(t, err)
				_, err = f.WriteAt([]byte{'x'}, 0)
				switchMust(t, err)
				switchMust(t, f.Close())
				later := time.Now().Add(time.Hour)
				switchMust(t, os.Chtimes(archive, later, later))
			case "changed-original":
				later := time.Now().Add(time.Hour)
				switchMust(t, os.Chtimes(old, later, later))
			}
			if _, err := Release(req.Path, req.BackupDir, switchID, func() (uint64, error) { return 1000, nil }); !errors.Is(err, ErrConflict) {
				t.Fatal("released despite unsafe backup", err)
			}
			if !switchRecord(t, req.Path, "success").Operation.Retained || switchDigest(t, old) != original || switchDigest(t, req.Path) != live {
				t.Fatal("failed release changed original or live database")
			}
		})
	}
}

func TestReclaimFailBeforeSwitch(t *testing.T) {
	for _, issue := range []string{"space", "probe", "archive-exists", "late-write", "changed-candidate", "no-shrink"} {
		t.Run(issue, func(t *testing.T) {
			req := switchRequest(t, "delete", issue == "archive-exists")
			if issue == "no-shrink" {
				req.Path = filepath.Join(t.TempDir(), "already-compact.db")
				db := testSQLiteOpen(t, req.Path)
				testSQLiteExec(t, db, "create table users(id integer primary key,name text); insert into users values (1,'kept')")
				switchMust(t, db.Close())
			}
			want := switchDigest(t, req.Path)
			var wantErr error
			archive := (Record{Operation: req.Operation}).archive(req.BackupDir)
			switch issue {
			case "space":
				wantErr = ErrSpace
				req.CheckSpace = func() error { return ErrSpace }
			case "probe":
				wantErr = errors.New("candidate unavailable")
				req.Probe = func(string) error { return wantErr }
			case "archive-exists":
				switchMust(t, os.MkdirAll(req.BackupDir, 0700))
				switchMust(t, os.WriteFile(archive, []byte("existing backup"), 0600))
			case "late-write", "changed-candidate":
				wantErr = ErrConflict
				req.Progress = func(op Operation) {
					if op.Stage != "switch" {
						return
					}
					file, stmt := req.Path, "insert into users(name) values ('late write')"
					if issue == "changed-candidate" {
						// A count-only log check would miss an in-place payload change.
						file = (Record{Operation: op}).candidate(req.Path)
						stmt = "update task_logs set payload=x'cdef' where id=19"
					}
					db := testSQLiteOpen(t, file)
					testSQLiteExec(t, db, stmt)
					switchMust(t, db.Close())
					later := time.Now().Add(time.Hour)
					switchMust(t, os.Chtimes(file, later, later))
					want = switchDigest(t, req.Path)
				}
			case "no-shrink":
				wantErr = ErrNotSmaller
			}
			r, err := Run(t.Context(), req)
			if err == nil || wantErr != nil && !errors.Is(err, wantErr) || r.Operation.Status != "failed" {
				t.Fatalf("expected refusal before switch: %+v %v", r.Operation, err)
			}
			switchRecord(t, req.Path, "failed")
			switchAbsent(t, r.candidate(req.Path))
			switchAbsent(t, r.original(req.Path))
			if switchDigest(t, req.Path) != want {
				t.Fatal("pre-switch failure altered source")
			}
			if issue == "archive-exists" {
				b, err := os.ReadFile(archive)
				if err != nil || string(b) != "existing backup" {
					t.Fatal("existing backup overwritten")
				}
			}
		})
	}
}

func TestReclaimRejectInvalidRecordAndID(t *testing.T) {
	req := switchRequest(t, "delete", false)
	start := switchDigest(t, req.Path)
	req.Operation.ID = "../not-a-task"
	if _, err := Run(t.Context(), req); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	switchAbsent(t, req.Path+".reclaim.json")
	req.Operation.ID = switchID
	for _, bad := range []string{
		`{`,
		`{"operation":{"id":"../x","status":"running","stage":"switch"}}`,
		`{"operation":{"id":"` + switchID + `","status":"invalid"}}`,
	} {
		switchMust(t, os.WriteFile(req.Path+".reclaim.json", []byte(bad), 0600))
		if err := Recover(req.Path); !errors.Is(err, ErrRecovery) {
			t.Fatal("unsafe recovery", err)
		}
		if _, err := Run(t.Context(), req); !errors.Is(err, ErrRecovery) {
			t.Fatal("invalid record overwritten", err)
		}
		if switchDigest(t, req.Path) != start {
			t.Fatal("database changed despite invalid record")
		}
	}
}
