package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/measure"
)

// Review N2 (second round): the rows in memory stay within the store's
// bounds, the oldest going first, never the row just written (even with
// the clock behind).
func TestMeasure_RowsInMemoryAreBounded(t *testing.T) {
	h, _ := scriptHarness(t)
	put := func(key, node string, at time.Time) {
		h.c.now = at
		h.c.putMeasure(measure.Row{ID: measure.ID{Key: key, Node: node, Engine: "fake", Digest: "files:d1"}, Profile: "p"})
	}
	t1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < measure.MaxRowsPerKey+3; i++ {
		put("k", fmt.Sprintf("n%03d", i), t1.Add(time.Duration(i)*time.Minute))
	}
	put("k", "late", t1.Add(-time.Hour))
	n, late := 0, false
	for id := range h.c.meas.rows {
		if id.Key == "k" {
			n++
			late = late || id.Node == "late"
			if id.Node != "late" && id.Node < "n004" {
				t.Errorf("old row %s kept", id)
			}
		}
	}
	if n != measure.MaxRowsPerKey || !late {
		t.Fatalf("%d rows of k (want %d), the row just written kept: %v", n, measure.MaxRowsPerKey, late)
	}
	for i := 0; len(h.c.meas.rows) <= measure.MaxRows; i++ {
		put(fmt.Sprintf("k%05d", i), "a", t1.Add(time.Duration(i)*time.Second))
		if i > measure.MaxRows+10 {
			break
		}
	}
	if len(h.c.meas.rows) != measure.MaxRows {
		t.Fatalf("%d rows in memory, want at most %d", len(h.c.meas.rows), measure.MaxRows)
	}
}
