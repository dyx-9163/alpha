package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestSQLiteSpaceAlertRequiresBothThresholds(t *testing.T) {
	const gibPages = 1 << 18
	for _, tc := range []struct {
		pages, free int64
		want        bool
	}{
		{10 * gibPages, 5 * gibPages, false},
		{10 * gibPages, 5*gibPages + 1, true},
		{20 * gibPages, 6 * gibPages, false},
		{20 * gibPages, 6*gibPages + 1, true},
		{72 * gibPages, 64 * gibPages, true},
	} {
		u := SQLiteUsage{4096, tc.pages, tc.free}
		if u.Recommended() != tc.want {
			t.Fatalf("bad threshold for %+v", u)
		}
	}
}

func TestSQLiteSpaceMetadataAndCollectionDrain(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "control-plane.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	before, err := db.SQLiteUsage(t.Context())
	if err != nil || before.Pages <= 0 {
		t.Fatal(before, err)
	}
	if !db.BeginCollection() {
		t.Fatal("unexpected blocked collection")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = db.DrainCollections(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("drained while busy: %v", err)
	}
	db.EndCollection()
	resume, err := db.DrainCollections(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if db.BeginCollection() {
		t.Fatal("collector admitted during maintenance")
	}
	resume()
	if !db.BeginCollection() {
		t.Fatal("collector not restarted")
	}
	db.EndCollection()
	if after, e := db.SQLiteUsage(t.Context()); e != nil || before != after {
		t.Fatal("read-only check changed page usage", e)
	}
}
