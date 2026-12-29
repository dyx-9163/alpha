package reclaim

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Use a subprocess so neither Run's deferred rollback nor SQLite's normal
// shutdown can mask bugs in restart recovery.
func TestReclaimProcessInterruption(t *testing.T) {
	const env = "AIFAR_RECLAIM_TEST_CHILD"
	if stage := os.Getenv(env); stage != "" {
		const path = "crash-fixture.db"
		if _, err := os.Stat("crash-fixture.marker"); err != nil {
			t.Fatal(err)
		}
		req := Request{Path: path, Operation: Operation{ID: switchID}, Probe: func(string) error { return nil }}
		req.Progress = func(op Operation) {
			if op.Stage != stage {
				return
			}
			if stage == "validate" {
				// Leave a WAL-mode reader and its sidecars open.
				db := testSQLiteOpen(t, path)
				testSQLiteExec(t, db, "begin; select name from users")
			}
			os.Exit(73)
		}
		_, err := Run(t.Context(), req)
		t.Fatal("failed to interrupt at requested stage", stage, err)
	}
	exe, err := os.Executable()
	switchMust(t, err)
	for _, stage := range []string{"compact", "validate"} {
		t.Run(stage, func(t *testing.T) {
			req := switchRequest(t, "wal", false)
			dir := filepath.Dir(req.Path)
			path := filepath.Join(dir, "crash-fixture.db")
			switchMust(t, os.Rename(req.Path, path))
			switchMust(t, os.WriteFile(filepath.Join(dir, "crash-fixture.marker"), nil, 0600))
			initial := switchDigest(t, path)
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestReclaimProcessInterruption$")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), env+"="+stage)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 73 {
				t.Fatalf("unexpected child exit: %v %s", err, out)
			}
			switchMust(t, Recover(path))
			switchMust(t, Recover(path))
			if switchDigest(t, path) != initial {
				t.Fatal("original not restored on restart")
			}
			want := "failed"
			if stage == "validate" {
				want = "rolled_back"
			}
			r := switchRecord(t, path, want)
			switchAbsent(t, r.candidate(path))
			switchAbsent(t, r.original(path))
			switchMust(t, req.Probe(path))
		})
	}
}
