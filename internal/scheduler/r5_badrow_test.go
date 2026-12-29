package scheduler

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/measure"
)

// Release review S1: a stored row that breaks measure.Check (here a floor
// of 41 names, at most 16) was planned with, but every later write to it
// was refused, so it froze. It is now skipped at start, with one warning
// naming it: plans read nothing for it (the static figures), and the next
// load writes a fresh row in its place.
func TestMeasure_ARowThatBreaksTheBoundsIsSkippedNotFrozen(t *testing.T) {
	db, err := bench.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	st, err := measure.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	h := measureHarness(t)
	h.c.restoreMeasures(st)
	h.release(loadMeasured(h, "x = 4700"))
	h.unloadNow("s")
	applyMeasureOps(st, h.c.takeNeedOps(), h.c.log)

	// the stored doc gains a floor of 41 names
	var doc string
	if err := db.DB().QueryRow(`SELECT doc FROM script_measurements`).Scan(&doc); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(doc), &m); err != nil {
		t.Fatal(err)
	}
	floor := map[string]any{}
	for i := 0; i < 41; i++ {
		floor[fmt.Sprintf("n%02d", i)] = 1
	}
	m["end_floor"] = floor
	b, _ := json.Marshal(m)
	if _, err := db.DB().Exec(`UPDATE script_measurements SET doc = ?`, string(b)); err != nil {
		t.Fatal(err)
	}

	h2 := measureHarness(t)
	h2.c.restoreMeasures(st)
	if _, ok := h2.c.meas.rows[measuredID]; ok {
		t.Fatal("a row that breaks the bounds was restored and planned with")
	}
	h2.mustLog("a stored script measurement was ignored", "row", measuredID.String())
	if n := len(h2.logs.find("a stored script measurement was ignored")); n != 1 {
		t.Fatalf("%d warnings at start, want 1", n)
	}
	// planned with the static figures; the load writes a fresh row
	w := h2.request("s")
	if n := h2.lastGeneric().Spec.ExpectMiB; n == 5100 {
		t.Fatalf("expects %d MiB from the skipped row", n)
	}
	h2.lastGeneric().LogFilter.Feed("x = 4600")
	h2.healthy("s")
	h2.release(h2.granted(w))
	if n := len(h2.logs.find("a script measurement was not kept")); n != 0 {
		t.Fatalf("a write was refused %d times: the row froze", n)
	}
	applyMeasureOps(st, h2.c.takeNeedOps(), h2.c.log)
	rows, skipped, err := st.All()
	if err != nil || len(skipped) != 0 || len(rows) != 1 || rows[0].Loads != 1 || len(rows[0].EndFloor) != 0 {
		t.Fatalf("after the next load: rows %+v skipped %+v err %v", rows, skipped, err)
	}
	// and no plan warns again for it
	if n := len(h2.logs.find("a stored script measurement was ignored")); n != 1 {
		t.Fatalf("%d warnings, want the 1 at start", n)
	}
}
