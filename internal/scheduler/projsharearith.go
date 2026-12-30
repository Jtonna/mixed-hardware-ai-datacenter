package scheduler

import (
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/needstore"
)

// shareTerms is what the core gives the share arithmetic for one device
// line of a projection: the node's device runtime and where it comes from
// (runtimeOn), the line as a load logged it when a self-check marked the
// row (selfChecked), and the host process's buffers when the line's node
// hosts the load on shared memory (projectedHostMiBOn), else 0.
type shareTerms struct {
	runtime    int
	runtimeSrc string
	logged     *needstore.ProjectionFigures
	host       int
}

// sharesSeen, when set (tests only), sees every shareArith call: the
// llama library's projected_shares is checked against it.
var sharesSeen func(doc needstore.ProjectionDoc, terms []shareTerms, ckptTotal float64, cellBytes int, out []projShare)

// shareArith is the arithmetic of projectedShares: each device line's
// share, in --device order, from the projection doc and the core's terms.
// ckptTotal is devCkptCellMiB; cellBytes gives the bytes per KV cell of a
// worker's dequant buffer, asked for only when a line needs it.
func shareArith(doc needstore.ProjectionDoc, terms []shareTerms, ckptTotal float64, cellBytes func() int) []projShare {
	out := make([]projShare, len(doc.Devices))
	models := make([]int, len(doc.Devices))
	for i, d := range doc.Devices {
		models[i] = d.ModelMiB
	}
	ckpts := devCkptShares(ckptTotal, models)
	cell := 0
	for i, d := range doc.Devices {
		t := terms[i]
		s := projShare{model: d.ModelMiB, context: d.ContextMiB, compute: d.ComputeMiB, output: d.OutputMiB,
			device: d.DeviceMiB(), runtime: t.runtime, runtimeSrc: t.runtimeSrc}
		if doc.ScratchKnown {
			s.scratch = d.ScratchMiB + draftScratch(d.Draft)
			if d.Backend == "RPC" {
				if doc.FlashAttn && doc.KVQuant && doc.NCtx > 0 {
					if cell == 0 {
						cell = cellBytes()
					}
					s.dequant = dequantMiB(doc.NCtx, cell)
				}
			} else if t.runtimeSrc == RuntimeFromSetting {
				// a device in the host process: its scratch is reported, so
				// the setting (sized for what a worker's process leaves out)
				// gives way to what the scratch leaves out
				s.runtime, s.runtimeSrc = 0, RuntimeLocalDefault
				if d.Backend == "CUDA" {
					s.runtime = cudaContextMiB
					if d.Draft != nil {
						s.runtime += cudaContextMiB
					}
				}
			}
		}
		if doc.LazySplit { // the JSON form: self is the tool's own sum (in the text form it is the parts')
			s.self = d.SelfMiB
		}
		if l := t.logged; l != nil {
			// a load's log disagreed with the projection (selfcheck.go):
			// the logged buffers, plus the output buffer the log leaves out
			s.model, s.context, s.compute, s.self = l.ModelMiB, l.ContextMiB, l.ComputeMiB, 0
			s.device = l.ModelMiB + l.ContextMiB + l.ComputeMiB + d.OutputMiB
		}
		s.host = t.host
		s.ckpt = ckpts[i]
		s.device += s.scratch + s.dequant + s.ckpt
		s.share = s.device + s.runtime + s.host
		out[i] = s
	}
	if sharesSeen != nil {
		sharesSeen(doc, terms, ckptTotal, cell, out)
	}
	return out
}

// dequantMiB is a worker's dequant buffer over nCtx cells of per bytes.
func dequantMiB(nCtx, per int) int {
	return int((int64(nCtx)*int64(per)+(1<<20-1))>>20) + workerDequantSplitMiB
}

// dequantCellBytes is the bytes per KV cell of p's worker dequant buffer:
// the model's (DequantSizer), else workerDequantBytesPerCell.
func (c *schedCore) dequantCellBytes(p *core.Profile) int {
	if s, ok := c.needs.(DequantSizer); ok {
		if b, err := s.DequantCellBytes(p); err == nil && b > 0 {
			return b
		}
	}
	return workerDequantBytesPerCell
}
