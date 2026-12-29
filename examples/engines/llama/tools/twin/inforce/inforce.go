// Package inforce turns the figures a Go plan check shows for a llama
// profile into the options of its single.star twin that the llama
// library learns from: the buffers its load log is checked against
// (buffers_mib, buffers_device_mib) and the model's context checkpoint
// (ckpt_family, ckpt_cell_mib, ckpt_unknown). The twin tool writes them
// from the plan check's JSON; the scheduler's tests call the same
// functions on the plan the core computes, so the twin made by the tool is
// the one proven against Go.
package inforce

import "strconv"

// Row is a node's memory row of the plan check (PlanMemoryNode): the
// projected_* figures, which are the logged ones once a load's log
// disagreed with the projection. Projected is false on a row with no
// projected figures.
type Row struct {
	ModelMiB, ContextMiB, ComputeMiB, OutputMiB, SelfMiB int64
	Projected                                            bool
}

// Buffers are single.star's buffers_mib and buffers_device_mib for the
// row: the figures in force, so the twin's first load checks its log
// against what Go plans with now, and a figure Go already lowered (or
// raised) to the logged ones is not changed a second time.
//
//   - buffers is model + context + compute, what the self-check compares a
//     log with (selfcheck.go chargedOn);
//   - device is what a logged figure replaces in the reserved total: the
//     projected device figure less its output buffer (projshares.go: a
//     marked row counts logged + output in place of the device figure);
//     once the row is marked (failed), the logged buffers themselves.
//
// ok is false when the row is not projected: the twin then has nothing to
// check its log against.
func Buffers(r Row, failed bool) (buffers, device int64, ok bool) {
	buffers = r.ModelMiB + r.ContextMiB + r.ComputeMiB
	if !r.Projected || buffers <= 0 {
		return 0, 0, false
	}
	if failed {
		return buffers, buffers, true
	}
	device = buffers
	if r.SelfMiB > 0 {
		device = r.SelfMiB
	}
	return buffers, device - r.OutputMiB, true
}

// Checkpoint is the plan check's host_memory section (HostMemory).
type Checkpoint struct {
	Family               string
	CellMiB              float64
	SizeUnknown, FromLog bool
}

// Options are single.star's ckpt_* options for c, written whatever
// count_host_memory says now: the twin reads that setting when it plans
// (cluster_settings), so turning it on later needs no new twin. A size the
// scheduler read from a log this run (FromLog) is kept as unknown: Go
// forgets it at a restart, and the twin reads its own loads' log. ok is
// false for a model without checkpoints.
func Options(c Checkpoint) (family, cellMiB string, unknown, ok bool) {
	if c.Family == "" {
		return "", "", false, false
	}
	unknown = c.SizeUnknown || c.FromLog
	cell := c.CellMiB
	if unknown {
		cell = 0
	}
	return c.Family, strconv.FormatFloat(cell, 'f', -1, 64), unknown, true
}
