package scheduler

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/measure"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// What an operator sees of the script measurements (measure.go): GET
// /api/measurements lists the rows, and a script profile's plan check and
// status show each role's row beside its stated need, so a wrong figure is
// found without opening the database. Read-only.

// MeasurementView is one row as shown. Reduced is the reducer's result as
// JSON text ("" when there is none); LastKill the newest kill in words.
type MeasurementView struct {
	Key           string
	Node          string
	NodeName      string
	Engine        string
	Digest        string // what the role runs: the row's key (measure.ID)
	Build         string // the build that wrote it last
	Profile       string
	Role          string
	Loads         int
	NeedDeviceMiB int64
	NeedRAMMiB    int64
	ReadyAt       time.Time
	PeakMiB       int
	LastPeakMiB   int
	PeakAt        time.Time
	Reduced       string
	ReducedAt     time.Time
	ReduceError   string
	Lines         int
	LinesDropped  int
	Kills         int
	LastKill      string
	UpdatedAt     time.Time
	// ReducedBy and ReducedEndBy name the profiles whose on_ready and
	// on_end wrote Reduced and ReducedEnd (the on_end result, as JSON text)
	ReducedBy    string `view:"omitempty"`
	ReducedEnd   string `view:"omitempty"`
	ReducedEndBy string `view:"omitempty"`
	// EndFloor is the row's floor (measure.Row.EndFloor) as JSON text:
	// each name's largest on_end "floor" figure, which only a cleared
	// record resets (docs/script-profiles.md, "Measurements")
	EndFloor string `view:"omitempty"`
}

func (c *schedCore) measurementView(r measure.Row) MeasurementView {
	v := MeasurementView{Key: r.Key, Node: r.Node, NodeName: c.nodeName(core.NodeID(r.Node)), Engine: r.Engine, Digest: r.Digest, Build: r.Build,
		Profile: r.Profile, Role: r.Role, Loads: r.Loads, NeedDeviceMiB: r.Need.DeviceMiB, NeedRAMMiB: r.Need.RAMMiB, ReadyAt: r.ReadyAt,
		PeakMiB: r.PeakMiB, LastPeakMiB: r.LastPeakMiB, PeakAt: r.PeakAt, Reduced: string(r.Reduced), ReducedAt: r.ReducedAt,
		ReduceError: r.ReduceError, Lines: r.Lines, LinesDropped: r.LinesDropped, Kills: len(r.Kills), UpdatedAt: r.UpdatedAt,
		ReducedBy: r.ReducedBy, ReducedEnd: string(r.ReducedEnd), ReducedEndBy: r.ReducedEndBy}
	if len(r.EndFloor) > 0 {
		f, _ := json.Marshal(r.EndFloor) // keys sorted
		v.EndFloor = string(f)
	}
	if n := len(r.Kills); n > 0 {
		k := r.Kills[n-1]
		v.LastKill = fmt.Sprintf("%s at %s, stated device %d MiB, RAM %d MiB", k.Reason, k.At.UTC().Format(time.RFC3339), k.Need.DeviceMiB, k.Need.RAMMiB)
	}
	return v
}

// MeasurementsDoc is GET /api/measurements: the rows of a key (every key
// when Key is ""), at most Limit of them by key, node, engine and build;
// Total counts them all.
type MeasurementsDoc struct {
	Key   string
	Limit int
	Total int
	Rows  []MeasurementView
}

// Measurements lists the measurement rows of key ("" for all), at most
// limit (clamped to 1..measure.MaxRows).
func (s *Scheduler) Measurements(ctx context.Context, key string, limit int) (MeasurementsDoc, error) {
	limit = min(max(limit, 1), measure.MaxRows)
	return askRead(s, ctx, "measurements", func(c *schedCore) MeasurementsDoc { return c.measurements(key, limit) })
}

func (c *schedCore) measurements(key string, limit int) MeasurementsDoc {
	doc := MeasurementsDoc{Key: key, Limit: limit, Rows: []MeasurementView{}}
	var ids []measure.ID
	for id := range c.meas.rows {
		if key == "" || id.Key == key {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b measure.ID) int {
		return cmp.Or(cmp.Compare(a.Key, b.Key), cmp.Compare(a.Node, b.Node), cmp.Compare(a.Engine, b.Engine), cmp.Compare(a.Digest, b.Digest))
	})
	doc.Total = len(ids)
	for _, id := range ids[:min(len(ids), limit)] {
		doc.Rows = append(doc.Rows, c.measurementView(c.meas.rows[id].row))
	}
	return doc
}

// viewMeasurements puts each role's row into v, a view of plan of p (plan
// check and status), and the key the rows are under.
func (c *schedCore) viewMeasurements(v *ScriptView, p *core.Profile, plan script.Plan) {
	v.MeasureKey = measureKey(p, plan)
	for i, r := range plan.Roles {
		if i >= len(v.Roles) {
			return
		}
		id := measure.ID{Key: v.MeasureKey, Node: r.Node, Engine: r.Engine, Digest: r.Digest}
		if e, ok := c.meas.rows[id]; ok {
			mv := c.measurementView(e.row)
			v.Roles[i].Measurement = &mv
		}
	}
}
