package usage

import (
	"testing"
	"time"
)

// The derived marks are stored in usage.db in their own column,
// rates_derived ("decode", "prefill", "first_data", comma-separated; NULL
// on any other row), not only as message text: a row whose message is
// rewritten keeps them. The column is added outside both migration
// ledgers, idempotently, so the ledgers stay where an older scheduler
// expects them (its store stays on; TestOlderStoreOpensTheFile in the
// gate record runs a befa50b build on such a file).
func TestDerivedMarksHaveTheirOwnColumn(t *testing.T) {
	dir := t.TempDir()
	c := &clock{t: time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)}
	r, st := recorderT(t, dir, c)
	db := st.DB()
	var col string
	if err := db.QueryRow(`SELECT name FROM pragma_table_info('client_requests') WHERE name = 'rates_derived'`).Scan(&col); err != nil {
		t.Fatalf("no rates_derived column: %v", err)
	}
	var mig, ext int
	db.QueryRow(`SELECT COALESCE(MAX(version),0) FROM usage_migrations`).Scan(&mig)
	db.QueryRow(`SELECT COALESCE(MAX(version),0) FROM usage_ext_migrations`).Scan(&ext)
	if mig != SchemaVersion() || ext != ExtVersion() || ext != 2 {
		t.Fatalf("ledgers at %d and %d: the column must not move them (an older build knows 2 ext migrations)", mig, ext)
	}

	tr := r.Queued(begin("vllm-model"))
	tr.Started(Placement{}, &fakeLive{})
	e := done(900, 100, 300)
	e.DerivedDecode, e.DerivedPrefill, e.FirstTokenFromData = true, true, true
	tr.Ended(e)
	plain := r.Queued(begin("llama-model"))
	plain.Started(Placement{}, &fakeLive{})
	plain.Ended(done(900, 100, 300))
	if err := r.Flush(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	var stored, other *string
	db.QueryRow(`SELECT rates_derived FROM client_requests WHERE id = ?`, tr.ID()).Scan(&stored)
	db.QueryRow(`SELECT rates_derived FROM client_requests WHERE id = ?`, plain.ID()).Scan(&other)
	if stored == nil || *stored != "prefill,decode,first_data" || other != nil {
		t.Fatalf("rates_derived %v and %v", stored, other)
	}
	// the column, not the message, is what the flags come from
	if _, err := db.Exec(`UPDATE client_requests SET message = NULL WHERE id = ?`, tr.ID()); err != nil {
		t.Fatal(err)
	}
	g, err := r.Get(tr.ID())
	if err != nil {
		t.Fatal(err)
	}
	if !g.DecodeDerived || !g.PrefillDerived || !g.FirstTokenFromData {
		t.Errorf("flags lost with the message: %+v", g)
	}
	page, err := r.List(Filter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range page.Requests {
		if (row.ID == tr.ID()) != row.DecodeDerived {
			t.Errorf("listed row %d: decode_tps_derived %v", row.ID, row.DecodeDerived)
		}
	}

	// opening the file again changes nothing
	st.Close()
	st2 := openT(t, Options{Dir: dir, Now: c.now})
	var n int
	st2.DB().QueryRow(`SELECT COUNT(*) FROM pragma_table_info('client_requests') WHERE name = 'rates_derived'`).Scan(&n)
	st2.DB().QueryRow(`SELECT COALESCE(MAX(version),0) FROM usage_ext_migrations`).Scan(&ext)
	if n != 1 || ext != 2 {
		t.Fatalf("after a second open: %d columns, ext ledger %d", n, ext)
	}
}
