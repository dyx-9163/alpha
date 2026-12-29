// Package reclaim switches a quiesced, locked Panel database between two
// complete files. The recovery record is independent of either database.
package reclaim

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

var (
	ErrRecovery   = errors.New("offline database recovery required")
	ErrConflict   = errors.New("database maintenance conflict")
	ErrSpace      = errors.New("insufficient database space")
	ErrNotSmaller = errors.New("compacted database did not shrink")
	taskID        = regexp.MustCompile(`^tsk_[0-9a-f]{24}$`)
)

type Operation struct {
	ID            string    `json:"id"`
	Status        string    `json:"status"`
	Stage         string    `json:"stage"`
	StartedAt     time.Time `json:"startedAt"`
	FinishedAt    time.Time `json:"finishedAt,omitzero"`
	BeforeBytes   int64     `json:"beforeBytes"`
	AfterBytes    int64     `json:"afterBytes"`
	ReleasedBytes int64     `json:"releasedBytes"`
	Retained      bool      `json:"retained"`
	Archived      bool      `json:"archived"`
	Error         string    `json:"error,omitempty"`
}

type Record struct {
	Operation     Operation   `json:"operation"`
	History       []Operation `json:"history"`
	FreeBefore    uint64      `json:"freeBefore"`
	OriginalSize  int64       `json:"originalSize"`
	OriginalTime  int64       `json:"originalTime"`
	OriginalID    uint64      `json:"originalID"`
	CompactID     uint64      `json:"compactID"`
	ArchiveID     uint64      `json:"archiveID,omitempty"`
	ArchiveDigest string      `json:"archiveDigest,omitempty"`
	ArchiveTime   int64       `json:"archiveTime,omitempty"`
}

func (r Record) original(path string) string  { return path + ".reclaim-" + r.Operation.ID + ".old" }
func (r Record) candidate(path string) string { return path + ".reclaim-" + r.Operation.ID + ".new" }
func (r Record) archive(dir string) string {
	return filepath.Join(dir, "aifar-control-plane-reclaim-"+r.Operation.ID+".db")
}

// Keep a selected backup available until the administrator has validated
// the switch and explicitly released the local original.
func (r Record) Protects(name string) bool {
	return r.Operation.Retained && r.Operation.Archived && filepath.Base(r.archive("")) == name
}

func matchesFile(path string, expected uint64) bool {
	id, err := fileID(path)
	return err == nil && id == expected
}

func regular(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrConflict
	}
	return info, nil
}

func Read(path string) (Record, error) {
	var r Record
	name := path + ".reclaim.json"
	st, err := regular(name)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil || st.Size() > 128<<10 {
		return r, ErrRecovery
	}
	data, err := os.ReadFile(name)
	if err != nil || json.Unmarshal(data, &r) != nil || !taskID.MatchString(r.Operation.ID) {
		return Record{}, ErrRecovery
	}
	switch r.Operation.Status {
	case "running", "success", "rolled_back", "failed":
		return r, nil
	default:
		return Record{}, ErrRecovery
	}
}

// Publish a whole journal record and sync the directory before proceeding.
// There are no caller-controlled filenames in this journal.
func (r Record) save(path string) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".panel-space-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(r)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	return replaceFile(f.Name(), path+".reclaim.json")
}

func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func digest(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	h := sha256.New()
	if _, err = io.Copy(h, file); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// Publish a separate backup only after a complete copy, fsync and readback.
// Use a hard link within the backup directory to avoid replacing any file.
func archiveFile(source, dest string) (string, error) {
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	src, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer src.Close()
	f, err := os.CreateTemp(dir, ".panel-archive-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), src)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return "", err
	}
	sum, err := digest(f.Name())
	if err != nil || sum != fmt.Sprintf("%x", h.Sum(nil)) {
		return "", errors.New("archive verification failed")
	}
	if err = os.Link(f.Name(), dest); err != nil {
		return "", err
	}
	return sum, syncDir(dir)
}

func (r Record) checkOld(path string) (os.FileInfo, error) {
	st, err := regular(r.original(path))
	if err != nil || st.Size() != r.OriginalSize || st.ModTime().UnixNano() != r.OriginalTime || (r.OriginalID != 0 && !matchesFile(r.original(path), r.OriginalID)) {
		return nil, ErrConflict
	}
	return st, nil
}

// Release removes only the original retained by the last successful switch,
// never the active file. An archive selected by the operator must still exist.
func Release(path, backupDir, id string, available func() (uint64, error)) (Record, error) {
	r, err := Read(path)
	if err != nil {
		return r, err
	}
	op := &r.Operation
	if id != op.ID || op.Status != "success" || !op.Retained {
		return r, ErrConflict
	}
	old, err := r.checkOld(path)
	if err != nil {
		return r, err
	}
	live, err := regular(path)
	if err != nil || live.Size() < 512 || os.SameFile(old, live) || !matchesFile(path, r.CompactID) || !cleanSQLiteFiles(r.original(path)) {
		return r, ErrConflict
	}
	if op.Archived {
		info, err := regular(r.archive(backupDir))
		if err != nil || info.Size() != r.OriginalSize || info.ModTime().UnixNano() != r.ArchiveTime || os.SameFile(info, live) || os.SameFile(info, old) || !matchesFile(r.archive(backupDir), r.ArchiveID) {
			return r, ErrConflict
		}
	}
	if err = os.Remove(r.original(path)); err != nil {
		return r, err
	}
	op.Retained = false
	if b, e := available(); e == nil && b > r.FreeBefore {
		op.ReleasedBytes = int64(b - r.FreeBefore)
	}
	return r, r.save(path)
}
