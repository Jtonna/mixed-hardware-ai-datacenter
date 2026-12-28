package scheduler

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/fitparams"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/needstore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamalib"
)

// Every fitparams.Parse and shareArith call of this package's tests is
// recorded and, after them, run through the llama library's fit_parse and
// projected_shares (TestMain): the ports must give the same results on
// each.
var (
	libParses llamalib.Calls[llamalib.ParseCall]
	libShares llamalib.Calls[shareCall]
)

// The floors: what the committed tests give.
const (
	leastLibParses = 10
	leastLibShares = 700
)

type shareCall struct {
	doc   needstore.ProjectionDoc
	terms []shareTerms
	ckpt  float64
	cell  int
	out   []projShare
}

func init() {
	fitparams.Recorder = func(stdout string, devices []string, modelBytes int64, p fitparams.Projection, err error) {
		libParses.Add(llamalib.ParseKey(stdout, devices, modelBytes), llamalib.ParseCall{Stdout: stdout, Devices: devices, Bytes: modelBytes, P: p, Err: err})
	}
	sharesSeen = func(doc needstore.ProjectionDoc, terms []shareTerms, ckpt float64, cell int, out []projShare) {
		c := shareCall{doc: doc, terms: terms, ckpt: ckpt, cell: cell, out: out}
		libShares.Add(shareKey(doc, terms, ckpt, cell), c)
	}
}

// shareKey is a shareArith call's input, cheaply: the figures the
// arithmetic reads.
func shareKey(doc needstore.ProjectionDoc, terms []shareTerms, ckpt float64, cell int) string {
	b := make([]byte, 0, 256)
	n := func(v int) { b = strconv.AppendInt(b, int64(v), 10); b = append(b, ',') }
	f := func(v bool) {
		if v {
			b = append(b, 'T')
		} else {
			b = append(b, 'F')
		}
	}
	f(doc.ScratchKnown)
	f(doc.LazySplit)
	f(doc.FlashAttn)
	f(doc.KVQuant)
	n(doc.NCtx)
	b = strconv.AppendFloat(b, ckpt, 'g', -1, 64)
	b = append(b, ';')
	n(cell)
	for i, d := range doc.Devices {
		b = append(b, d.Backend...)
		b = append(b, ':')
		n(d.ModelMiB)
		n(d.ContextMiB)
		n(d.ComputeMiB)
		n(d.OutputMiB)
		n(d.SelfMiB)
		n(d.ScratchMiB)
		if d.Draft != nil {
			b = append(b, 'D')
			n(d.Draft.ScratchMiB)
		}
		t := terms[i]
		n(t.runtime)
		b = append(b, t.runtimeSrc...)
		b = append(b, ':')
		n(t.host)
		if l := t.logged; l != nil {
			b = append(b, 'L')
			n(l.ModelMiB)
			n(l.ContextMiB)
			n(l.ComputeMiB)
		}
		b = append(b, '|')
	}
	return string(b)
}

func shareM(s projShare) llamalib.M {
	return llamalib.M{"model_mib": int64(s.model), "context_mib": int64(s.context), "compute_mib": int64(s.compute),
		"output_mib": int64(s.output), "self_mib": int64(s.self), "device_mib": int64(s.device), "scratch_mib": int64(s.scratch),
		"dequant_mib": int64(s.dequant), "ckpt_mib": int64(s.ckpt), "runtime_mib": int64(s.runtime), "runtime_src": s.runtimeSrc,
		"host_mib": int64(s.host), "share_mib": int64(s.share)}
}

func (c shareCall) check(l *llamalib.Lib) string {
	proj, err := llamalib.ProjectionM(c.doc)
	if err != nil {
		return err.Error()
	}
	terms := make([]any, len(c.terms))
	for i, t := range c.terms {
		m := llamalib.M{"runtime_mib": t.runtime, "runtime_src": t.runtimeSrc, "host_mib": t.host, "logged": nil}
		if t.logged != nil {
			m["logged"] = llamalib.M{"model_mib": t.logged.ModelMiB, "context_mib": t.logged.ContextMiB, "compute_mib": t.logged.ComputeMiB}
		}
		terms[i] = m
	}
	got, err := l.Call("projected_shares", proj, terms, c.ckpt, c.cell)
	if err != nil {
		return "projected_shares: " + err.Error()
	}
	want := make([]any, len(c.out))
	for i, s := range c.out {
		want[i] = shareM(s)
	}
	return llamalib.Diff(want, got)
}

// libraryMatches is the check TestMain runs after the tests: 0 on no
// difference.
func libraryMatches() int {
	l, err := llamalib.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "llama library:", err)
		return 1
	}
	var bad []string
	parses := libParses.Snapshot()
	for _, c := range parses {
		if d := l.CheckParse(c); d != "" {
			bad = append(bad, fmt.Sprintf("Parse(%.80q, %q, %d): %s", c.Stdout, c.Devices, c.Bytes, d))
		}
	}
	shares := libShares.Snapshot()
	for _, c := range shares {
		if d := c.check(l); d != "" {
			bad = append(bad, fmt.Sprintf("shares of %d lines: %s", len(c.doc.Devices), d))
		}
	}
	fmt.Fprintf(os.Stderr, "fit_parse against Parse: %d distinct calls (%d in all); projected_shares against shareArith: %d distinct calls (%d in all); %d differences\n",
		len(parses), libParses.Total, len(shares), libShares.Total, len(bad))
	if len(bad) > 0 {
		if len(bad) > 40 {
			bad = append(bad[:40], fmt.Sprintf("... and %d more", len(bad)-40))
		}
		fmt.Fprintln(os.Stderr, strings.Join(bad, "\n"))
		return 1
	}
	for _, f := range []string{llamalib.Floor("fit_parse", len(parses), leastLibParses), llamalib.Floor("projected_shares", len(shares), leastLibShares)} {
		if f != "" {
			fmt.Fprintln(os.Stderr, f)
			return 1
		}
	}
	return 0
}

// shareArith over a grid of the terms each rule reads (and so checked
// against the library's projected_shares after the tests).
func TestShareArithGrid(t *testing.T) {
	n := 0
	draft := &needstore.ProjectionDraft{ModelMiB: 60, ContextMiB: 20, ComputeMiB: 20, SelfMiB: 100, ScratchMiB: 9}
	for _, known := range []bool{false, true} {
		for _, lazy := range []bool{false, true} {
			for _, fakv := range [][3]int{{1, 1, 8192}, {1, 0, 8192}, {0, 1, 8192}, {1, 1, 0}, {1, 1, 131072}} {
				for _, ckpt := range []float64{0, 100, 333.3} {
					for _, src := range []string{RuntimeFromSetting, RuntimeMeasured, RuntimeSameKind} {
						for _, withDraft := range []bool{false, true} {
							doc := needstore.ProjectionDoc{ScratchKnown: known, LazySplit: lazy, FlashAttn: fakv[0] == 1, KVQuant: fakv[1] == 1, NCtx: fakv[2]}
							for i, b := range []string{"RPC", "CUDA", "Vulkan", ""} {
								d := needstore.ProjectionDevice{Name: fmt.Sprintf("D%d", i), Backend: b}
								d.ModelMiB, d.ContextMiB, d.ComputeMiB, d.OutputMiB, d.ScratchMiB = 1000*(i+1), 100, 50+i, i%2, 30*i
								if i != 3 {
									d.SelfMiB = d.ModelMiB + d.ContextMiB + d.ComputeMiB + d.OutputMiB + i
								}
								if withDraft && i%2 == 1 {
									d.Draft = draft
								}
								doc.Devices = append(doc.Devices, d)
							}
							terms := make([]shareTerms, len(doc.Devices))
							for i := range terms {
								terms[i] = shareTerms{runtime: 200 + i, runtimeSrc: src}
							}
							terms[1].host = 700
							terms[1].logged = &needstore.ProjectionFigures{ModelMiB: 1900, ContextMiB: 90, ComputeMiB: 55}
							terms[2].logged = &needstore.ProjectionFigures{ModelMiB: 2900, ContextMiB: 120, ComputeMiB: 77}
							cell := 0
							shareArith(doc, terms, ckpt, func() int { cell++; return 4096 + 1024*(cell%2) })
							n++
						}
					}
				}
			}
		}
	}
	if n < 300 {
		t.Fatalf("%d calls", n)
	}
}
