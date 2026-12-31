// Package needstore keeps, in the scheduler database, what the scheduler
// remembers of nodes across a restart: each node's last ready model file
// (lastfile.go).
//
// The database also holds the tables of the memory needs an older version
// learned from the loads of its built-in engine. This version neither reads
// nor writes their rows. It still creates the tables and keeps their
// ledgers, so that an older version opens the same database and finds its
// rows as it left them.
package needstore

import (
	"database/sql"
	"fmt"
	"time"
)

// DB is what the store needs from the scheduler database (bench.Store): the
// shared connection and its single writer. These tables are versioned on
// their own, as the start-up tables are.
type DB interface {
	DB() *sql.DB
	Write(fn func(*sql.Tx) error) error
}

// Store is the open store.
type Store struct {
	db DB
}

// ledgers are the tables' migrations, each list with the table that holds
// its version, in the order they are applied.
var ledgers = []struct {
	table string
	list  []func(*sql.Tx) error
}{
	{"needs_migrations", migrations},
	{"needs_shape_migrations", shapeMigrations},
	{"needs_host_migrations", hostMigrations},
	{"needs_host_count_migrations", hostCountMigrations},
	{"needs_device_migrations", deviceMigrations},
	{"needs_projection_migrations", projectionMigrations},
	{"needs_lastfile_migrations", lastFileMigrations}, // lastfile.go
}

// Open applies the migrations.
func Open(db DB) (*Store, error) {
	err := db.Write(func(tx *sql.Tx) error {
		for _, l := range ledgers {
			if err := migrate(tx, l.table, l.list); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &Store{db: db}, nil
}

// migrate applies list on the version table named table. A development
// build left learned_needs at version 2 (an older version undoes it), so it
// is allowed here.
func migrate(tx *sql.Tx, table string, list []func(*sql.Tx) error) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS ` + table + ` (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return err
	}
	var have int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(version),0) FROM ` + table).Scan(&have); err != nil {
		return err
	}
	if table == "needs_migrations" && have == 2 {
		have = 1
	}
	if have > len(list) {
		return fmt.Errorf("the learned-need tables (%s) are at version %d but this build knows %d", table, have, len(list))
	}
	for i := have; i < len(list); i++ {
		if err := list[i](tx); err != nil {
			return fmt.Errorf("learned-need migration %s %d: %w", table, i+1, err)
		}
		if _, err := tx.Exec(`INSERT INTO `+table+` (version, applied_at) VALUES (?,?)`, i+1, time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	return nil
}

func execMigration(q string) func(*sql.Tx) error {
	return func(tx *sql.Tx) error { _, err := tx.Exec(q); return err }
}

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromMS(v int64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(v).UTC()
}
