package needstore

import (
	"database/sql"
	"slices"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
)

func openDB(t *testing.T) *bench.Store {
	t.Helper()
	db, err := bench.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func ledger(t *testing.T, db *bench.Store, table string) []int {
	t.Helper()
	rows, err := db.DB().Query(`SELECT version FROM ` + table + ` ORDER BY version`)
	if err != nil {
		t.Fatalf("%s: %v", table, err)
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

// olderLedgers opens the file as the release before the last-file table did.
func olderLedgers(db DB) error {
	return db.Write(func(tx *sql.Tx) error {
		for _, l := range ledgers {
			if l.table == "needs_lastfile_migrations" {
				continue
			}
			if err := migrate(tx, l.table, l.list); err != nil {
				return err
			}
		}
		return nil
	})
}

// needsTables are the database's needs tables.
func needsTables(t *testing.T, db *bench.Store) []string {
	t.Helper()
	rows, err := db.DB().Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND (name LIKE 'needs%' OR name LIKE '%learned%') ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

// dump is every row of table, each as one text.
func dump(t *testing.T, db *bench.Store, table string) []string {
	t.Helper()
	rows, err := db.DB().Query(`SELECT * FROM ` + table + ` ORDER BY rowid`)
	if err != nil {
		t.Fatalf("%s: %v", table, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		vals, ptrs := make([]sql.NullString, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		line := ""
		for _, v := range vals {
			line += v.String + "|"
		}
		out = append(out, line)
	}
	return out
}

// The tables of the needs an older version learned stay, with their ledgers
// and their rows as that version left them, however often this one opens the
// database: that version opens it again and finds them.
func TestOpenLeavesTheOldTablesAlone(t *testing.T) {
	db := openDB(t)
	if err := olderLedgers(db); err != nil {
		t.Fatal(err)
	}
	if err := db.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO learned_needs (profile, updated_at, record) VALUES ('m', 7, '{"schema":1,"profile":"m","total_mib":11800}')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	tables := needsTables(t, db)
	if len(tables) < 6 || !slices.Contains(tables, "learned_needs") {
		t.Fatalf("tables %v", tables)
	}
	before := map[string][]string{}
	for _, n := range tables {
		before[n] = dump(t, db, n)
	}
	for range 2 {
		if _, err := Open(db); err != nil {
			t.Fatal(err)
		}
		for _, n := range tables {
			if got := dump(t, db, n); !slices.Equal(got, before[n]) {
				t.Fatalf("%s changed:\n%q\n%q", n, got, before[n])
			}
		}
	}
	if err := olderLedgers(db); err != nil {
		t.Fatalf("the older version cannot open it: %v", err)
	}
}

// A database a development build left at learned-need version 2 opens, its
// ledger as it was.
func TestOpenADevelopmentVersion2Database(t *testing.T) {
	db := openDB(t)
	if err := olderLedgers(db); err != nil {
		t.Fatal(err)
	}
	if err := db.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO needs_migrations (version, applied_at) VALUES (2, 0)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(db); err != nil {
		t.Fatal(err)
	}
	if v := ledger(t, db, "needs_migrations"); !slices.Equal(v, []int{1, 2}) {
		t.Fatalf("ledger %v", v)
	}
}
