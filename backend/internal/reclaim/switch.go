package reclaim

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Run requires the Panel process lock and a quiesced Store. No callback may
// touch the drained connection pool. Probe opens a separate connection.
type Request struct {
	Path, BackupDir string
	Operation       Operation
	FreeBefore      uint64
	Archive         bool
	Progress        func(Operation)
	Probe           func(string) error
	CheckSpace      func() error
}

func Run(ctx context.Context, req Request) (record Record, err error) {
	path := req.Path
	prev, err := Read(path)
	if err != nil {
		return prev, err
	}
	if prev.Operation.Status == "running" || prev.Operation.Retained || !taskID.MatchString(req.Operation.ID) || req.Probe == nil {
		return prev, ErrConflict
	}
	history := prev.History
	if prev.Operation.ID != "" {
		history = append([]Operation{prev.Operation}, history...)
	}
	record = Record{Operation: req.Operation, FreeBefore: req.FreeBefore, History: history[:min(len(history), 19)]}
	op := &record.Operation
	op.Status, op.Stage = "running", "drain"
	original, err := regular(path)
	if err != nil {
		return record, err
	}
	op.BeforeBytes = original.Size()
	candidate := record.candidate(path)
	f, err := os.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return record, err
	}
	created, statErr := f.Stat()
	if err = errors.Join(statErr, f.Close()); err != nil {
		return record, err
	}
	if err = record.save(path); err != nil {
		_ = os.Remove(candidate)
		return record, err
	}
	// A crash from now to the durable success record must restore the original.
	// Undo also handles a rename that succeeded but whose directory sync failed.
	linked := false
	defer func() {
		if recover() != nil {
			err = errors.New("maintenance interrupted")
		}
		if err == nil {
			return
		}
		if linked {
			if e := record.undo(path); e != nil {
				op.Status = "recovery_required"
				err = errors.Join(ErrRecovery, e)
				return
			}
			op.Status = "rolled_back"
		} else {
			op.Status = "failed"
		}
		op.Retained = false
		op.FinishedAt = time.Now()
		if file, e := regular(candidate); e == nil && os.SameFile(created, file) {
			_ = os.Remove(candidate)
		}
		if e := record.save(path); e != nil {
			err = errors.Join(err, e)
		}
	}()
	notify := func(stage string) {
		op.Stage = stage
		if req.Progress != nil {
			req.Progress(*op)
		}
	}
	verify, err := Prepare(ctx, path, candidate, notify)
	if err != nil {
		return record, err
	}
	base, err := regular(path)
	if err != nil || !os.SameFile(original, base) {
		return record, ErrConflict
	}
	next, err := regular(candidate)
	if err != nil || !os.SameFile(created, next) {
		return record, ErrConflict
	}
	op.AfterBytes = next.Size()
	record.OriginalSize, record.OriginalTime = base.Size(), base.ModTime().UnixNano()
	if record.OriginalID, err = fileID(path); err != nil {
		return record, err
	}
	if record.CompactID, err = fileID(candidate); err != nil {
		return record, err
	}
	if next.Size() >= base.Size() {
		return record, ErrNotSmaller
	}
	if err = preserve(path, candidate, base); err != nil {
		return record, err
	}
	if err = syncFile(candidate); err != nil {
		return record, err
	}
	if req.CheckSpace != nil {
		if err = req.CheckSpace(); err != nil {
			return record, err
		}
	}
	if req.Archive {
		notify("backup")
		record.ArchiveDigest, err = archiveFile(path, record.archive(req.BackupDir))
		if err != nil {
			return record, err
		}
		copied, e := regular(record.archive(req.BackupDir))
		if e != nil || copied.Size() != record.OriginalSize {
			return record, ErrConflict
		}
		record.ArchiveTime = copied.ModTime().UnixNano()
		if record.ArchiveID, err = fileID(record.archive(req.BackupDir)); err != nil {
			return record, err
		}
		op.Archived = true
		if req.CheckSpace != nil {
			if err = req.CheckSpace(); err != nil {
				return record, err
			}
		}
	}
	if err = ctx.Err(); err != nil {
		return record, err
	}
	if err = req.Probe(candidate); err != nil {
		return record, err
	}
	notify("switch")
	// Keep the original inode without allocating another full-size file.
	// Both link and rename are strictly within the source directory.
	if !cleanSQLiteFiles(path) || !cleanSQLiteFiles(candidate) {
		return record, ErrConflict
	}
	current, e := regular(path)
	if e != nil || !os.SameFile(base, current) || current.Size() != record.OriginalSize || current.ModTime().UnixNano() != record.OriginalTime {
		return record, ErrConflict
	}
	ready, e := regular(candidate)
	if e != nil || !os.SameFile(next, ready) || ready.Size() != next.Size() || !ready.ModTime().Equal(next.ModTime()) {
		return record, ErrConflict
	}
	if err = record.save(path); err != nil {
		return record, err
	}
	if err = os.Link(path, record.original(path)); err != nil {
		return record, err
	}
	linked = true
	old, err := record.checkOld(path)
	if err != nil || !os.SameFile(old, base) {
		return record, ErrConflict
	}
	if err = syncDir(filepath.Dir(path)); err != nil {
		return record, err
	}
	if err = replaceFile(candidate, path); err != nil {
		return record, err
	}
	notify("validate")
	if err = verify(path); err != nil {
		return record, err
	}
	if err = req.Probe(path); err != nil {
		return record, err
	}
	if err = syncFile(path); err != nil {
		return record, err
	}
	op.Status, op.Stage, op.Retained, op.FinishedAt = "success", "complete", true, time.Now()
	err = record.save(path)
	return record, err
}

func (r Record) undo(path string) error {
	current, err := regular(path)
	if err != nil {
		return err
	}
	original, err := r.checkOld(path)
	if err != nil {
		// Crash before link creation, or after the rollback rename.
		if _, e := os.Lstat(r.original(path)); errors.Is(e, os.ErrNotExist) &&
			current.Size() == r.OriginalSize && current.ModTime().UnixNano() == r.OriginalTime && (r.OriginalID == 0 || matchesFile(path, r.OriginalID)) {
			return nil
		}
		return ErrRecovery
	}
	if os.SameFile(original, current) {
		if err = os.Remove(r.original(path)); err != nil {
			return err
		}
		return syncDir(filepath.Dir(path))
	}
	if !matchesFile(path, r.CompactID) || !cleanSQLiteFiles(r.original(path)) {
		return ErrRecovery
	}
	if !cleanSQLiteFiles(path) {
		// A crash while validating a WAL database may leave SQLite sidecars.
		// Let SQLite finish its checkpoint. Never unlink the WAL by hand.
		if err := exclusiveSQLite(context.Background(), path, func(*sql.Conn) error { return nil }); err != nil {
			return ErrRecovery
		}
	}
	return replaceFile(r.original(path), path)
}

// Recover runs before migrations, bootstrapping, task recovery or any other
// writes. Never roll back a committed switch: newer writes may already exist.
func Recover(path string) error {
	if path == ":memory:" {
		return nil
	}
	r, err := Read(path)
	if err != nil || r.Operation.ID == "" {
		return err
	}
	op := &r.Operation
	if _, err = regular(path); err != nil {
		return ErrRecovery
	}
	if op.Status == "success" && op.Retained {
		// Never bootstrap an empty file over a damaged installation. After
		// commit, rolling back blindly could also discard newer transactions.
		if !matchesFile(path, r.CompactID) {
			return ErrRecovery
		}
		f, e := os.Open(path)
		if e != nil {
			return ErrRecovery
		}
		var header [16]byte
		_, e = f.ReadAt(header[:], 0)
		if f.Close() != nil || e != nil || string(header[:]) != "SQLite format 3\x00" {
			return ErrRecovery
		}
		// Release may have unlinked the rollback file just before a crash.
		if _, err = os.Lstat(r.original(path)); errors.Is(err, os.ErrNotExist) {
			op.Retained = false
			return r.save(path)
		}
		return err
	}
	if op.Status != "running" {
		return nil
	}
	switch op.Stage {
	case "switch":
		if err = r.undo(path); err != nil {
			return errors.Join(ErrRecovery, err)
		}
		op.Status = "rolled_back"
	case "drain":
		op.Status = "failed"
	default:
		return ErrRecovery
	}
	op.Retained = false
	op.FinishedAt = time.Now()
	if _, err = regular(r.candidate(path)); err == nil {
		_ = os.Remove(r.candidate(path))
	}
	return r.save(path)
}
