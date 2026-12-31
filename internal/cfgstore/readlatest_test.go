package cfgstore

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// ReadLatest reads the newest revision of a database that a scheduler has
// open, whose rows may still be in the write-ahead log, and of a closed one.
func TestReadLatestOfAnOpenAndAClosedDatabase(t *testing.T) {
	dir, ctx := t.TempDir(), context.Background()
	path := filepath.Join(dir, bench.DBFile)
	if r, err := ReadLatest(ctx, path); r != nil || err != nil {
		t.Fatalf("no file: %v %v", r, err)
	}
	db, err := bench.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if r, err := ReadLatest(ctx, path); r != nil || err != nil {
		t.Fatalf("no configuration tables: %v %v", r, err)
	}
	s, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	want := func(when string, rev int64) {
		t.Helper()
		if r, err := ReadLatest(ctx, path); err != nil || r == nil || r.Revision != rev {
			t.Fatalf("%s: %+v %v, want revision %d", when, r, err, rev)
		}
	}
	for i := int64(1); i <= 2; i++ {
		if _, _, err := s.Commit(ctx, Change{Doc: config.NewDocument()}); err != nil {
			t.Fatal(err)
		}
		want("open", i)
	}
	db.Close()
	want("closed", 2)
}
