package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// SQLiteUsage reads page metadata only. In particular no history table is
// traversed by an automatic check.
type SQLiteUsage struct {
	PageSize, Pages, FreePages int64
}

func (u SQLiteUsage) Reusable() int64 { return u.PageSize * u.FreePages }
func (u SQLiteUsage) Recommended() bool {
	return u.Reusable() > 5<<30 && u.FreePages*10 > u.Pages*3
}

func (s *Store) SQLiteUsage(ctx context.Context) (SQLiteUsage, error) {
	var u SQLiteUsage
	err := s.db.QueryRowContext(ctx, `select page_size,page_count,freelist_count from pragma_page_size,pragma_page_count,pragma_freelist_count`).Scan(&u.PageSize, &u.Pages, &u.FreePages)
	if err == nil && (u.PageSize <= 0 || u.Pages <= 0 || u.FreePages < 0 || u.FreePages >= u.Pages) {
		err = errors.New("invalid SQLite page metadata")
	}
	return u, err
}

func (s *Store) HasOtherWork(ctx context.Context, except string) (bool, error) {
	var busy bool
	err := s.db.QueryRowContext(ctx, `select exists(select 1 from tasks where status in ('pending','running') and id<>?)`, except).Scan(&busy)
	return busy, err
}

// ProbeSpaceFile uses a fresh handle and the current in-memory keys. It never
// migrates, bootstraps, rotates keys or changes existing Panel records.
func (s *Store) ProbeSpaceFile(path, userID, taskID string) (err error) {
	dsn, err := sqliteFileDSN(path, "rw")
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	current, previous := s.secretKeys()
	probe := &Store{db: db, secretKey: current, previousSecretKey: previous}
	defer func() { err = errors.Join(err, probe.Close()) }()
	// Verify write admission without changing application data.
	if _, err = db.Exec("begin immediate"); err != nil {
		return err
	}
	if _, err = db.Exec("rollback"); err != nil {
		return err
	}
	if _, err = db.Exec("pragma query_only=ON"); err != nil {
		return err
	}
	user, err := probe.UserByID(userID)
	if err != nil || user.PasswordHash == "" {
		return errors.New("account check failed")
	}
	if status, e := probe.TaskStatus(taskID); e != nil || status != "running" {
		return errors.New("maintenance task check failed")
	}
	if busy, e := probe.HasOtherWork(context.Background(), taskID); e != nil || busy {
		return errors.New("concurrent task detected")
	}
	return probe.ValidateCredentialSecrets()
}

// The job history may have been cleared by the time the administrator
// releases the original. This marker binds the database to the switch journal.
const SpaceOperationKey = "maintenance.space.operation.v1"

// VerifySpaceRelease checks the on-disk database through an independent,
// read-only connection. A ping on a cached handle cannot establish that the
// file still contains a working Panel installation.
func VerifySpaceRelease(path, actor, id string) (err error) {
	dsn, err := sqliteReadOnlyDSN(path)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	var valid bool
	err = db.QueryRow(`select
		(select count(*) from sqlite_schema where type='table' and name in
		 ('users','settings','servers','tasks','credentials','app_instances','audit_logs','task_logs'))=8
		and exists(select 1 from users where username=? and length(password_hash)>0)
		and exists(select 1 from settings where key=? and value=?)`, actor, SpaceOperationKey, id).Scan(&valid)
	if err != nil || !valid {
		return errors.New("live Panel database validation failed")
	}
	return nil
}

// A collection in progress can finish before the database is disconnected.
// While maintenance owns the lock, skip ticks rather than queue stale samples.
func (s *Store) BeginCollection() bool { return s.collection.TryRLock() }
func (s *Store) EndCollection()        { s.collection.RUnlock() }
func (s *Store) DrainCollections(ctx context.Context) (func(), error) {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for !s.collection.TryLock() {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
	return s.collection.Unlock, nil
}
