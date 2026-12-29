package scheduler

import (
	"fmt"
	"os"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamacases"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamalib"
)

// The llama library's planner (Part 5) against the Go projection pass:
// every hosted run of the tool projectionInput builds in this package's
// tests is run through projection_input after them (TestMain).
var (
	libInputs   llamalib.Calls[inputCall]
	libReserved llamalib.Calls[reservedCall]
)

const (
	leastLibInputs   = 1000
	leastLibReserved = 1500
)

type reservedCall struct {
	shares            []projShare
	host, extra, fill int
	peaks             []int // nil: no stored peak
	shared            []bool
	margin            int
	out               []reservedShare
}

type inputCall struct {
	p                      core.Profile
	pl                     core.Placement
	host                   int
	last, noMmap, modelDir bool
	o                      engine.BuildOptions
	argv, env, devices     []string
	order                  []int
	err                    error
}

func init() {
	projInputSeen = func(p core.Profile, pl core.Placement, host int, last, noMmap, modelDir bool, o engine.BuildOptions, argv, env, devices []string, order []int, err error) {
		c := inputCall{p: p, pl: pl, host: host, last: last, noMmap: noMmap, modelDir: modelDir, o: o, argv: argv, env: env, devices: devices, order: order, err: err}
		libInputs.Add(fmt.Sprintf("%#v|%#v|%d|%v|%v|%v|%#v", p, pl, host, last, noMmap, modelDir, o), c)
	}
	reservedSeen = func(c *schedCore, pl core.Placement, proj []projShare, hostAt, hostExtra, fill int, peaks []int, havePeak bool, out []reservedShare) {
		r := reservedCall{shares: proj, host: hostAt, extra: hostExtra, fill: fill, margin: c.cfg.Defaults.MarginMeasuredMiB, out: out}
		if havePeak {
			r.peaks = peaks
		}
		for _, pn := range pl.Nodes {
			n, ok := c.node(pn.ID)
			r.shared = append(r.shared, ok && n.SharedMemory)
		}
		libReserved.Add(fmt.Sprintf("%+v|%d|%d|%d|%v|%v|%d", proj, hostAt, hostExtra, fill, r.peaks, r.shared, r.margin), r)
	}
}

func (c reservedCall) check(l *llamalib.Lib) string {
	shares := make([]any, len(c.shares))
	for i, s := range c.shares {
		shares[i] = shareM(s)
	}
	var peaks any
	if c.peaks != nil {
		peaks = c.peaks
	}
	shared := make([]any, len(c.shared))
	for i, b := range c.shared {
		shared[i] = b
	}
	got, err := l.Call("reserved_needs", shares, c.host, c.extra, c.fill, peaks, shared, c.margin)
	if err != nil {
		return "reserved_needs: " + err.Error()
	}
	want := make([]any, len(c.out))
	for i, r := range c.out {
		want[i] = llamalib.M{"basis": r.Basis, "weights_mib": int64(r.Weights), "context_mib": int64(r.Context), "host_mib": int64(r.Host),
			"fill_mib": int64(r.Fill), "total_mib": int64(r.Total), "margin_mib": int64(r.Margin), "margin_rule": r.MarginRule}
	}
	return llamalib.Diff(want, got)
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func profM(p core.Profile) llamalib.M {
	return llamalib.M{"kind": string(p.Kind), "model": p.Model, "ctx": p.Ctx, "parallel": p.Parallel, "kv_quant": p.KVQuant,
		"flash_attn": p.FlashAttn, "extra_args": nonNil(p.ExtraArgs), "tensor_split": nonNil(p.TensorSplit), "host_device_first": p.HostDeviceFirst}
}

func clM(o engine.BuildOptions, noMmap, modelDir bool) llamalib.M {
	return llamalib.M{"server_bin": o.ServerBin, "models_dir": o.ModelsDir, "local_device": o.LocalDevice, "cache_ram_mib": o.CacheRAMMiB,
		"ctx_checkpoints": o.CtxCheckpoints, "checkpoint_near_min_step": o.Checkpoints.NearMinStep, "ctx_checkpoints_device": o.Checkpoints.Device,
		"host_device_first": o.HostDeviceFirst, "host_no_mmap": noMmap, "worker_model_dir": modelDir}
}

func placementM(pl core.Placement) llamalib.M {
	nodes := make([]any, len(pl.Nodes))
	for i, n := range pl.Nodes {
		nodes[i] = llamalib.M{"id": string(n.ID), "addr": n.Addr, "local": n.Local, "budget_mib": n.BudgetMiB, "split_mib": n.SplitMiB}
	}
	return llamalib.M{"nodes": nodes, "tensor_split": nonNil(pl.TensorSplit), "host": string(pl.Host),
		"host_device_first": pl.HostDeviceFirst, "host_reserve_mib": pl.HostReserveMiB}
}

func anyS(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

func anyI(s []int) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = int64(v)
	}
	return out
}

func (c inputCall) check(l *llamalib.Lib) string {
	addrs := make([]string, len(c.pl.Nodes))
	for i, n := range c.pl.Nodes {
		addrs[i] = n.Addr
	}
	got, err := l.Call("projection_input", profM(c.p), clM(c.o, c.noMmap, c.modelDir), placementM(c.pl), c.host, c.last, addrs, c.p.Model)
	if err != nil {
		return "projection_input: " + err.Error()
	}
	r, ok := got.([]any)
	if !ok || len(r) != 2 {
		return fmt.Sprintf("projection_input gave %#v", got)
	}
	if c.err != nil {
		return llamalib.Diff(llamacases.ErrText(c.err), r[1])
	}
	args := append([]string{}, c.argv[1:]...)
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--model" {
			args[i+1] = c.p.Model
		}
	}
	want := llamalib.M{"args": anyS(args), "env": anyS(nonNil(c.env)), "devices": anyS(c.devices), "order": anyI(c.order),
		"hosted_at": int64(indexOf(c.order, c.host))}
	return llamalib.Diff([]any{want, ""}, r)
}

func indexOf(s []int, v int) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
}

// plannerMatches is the planner's check TestMain runs: 0 on no difference.
func plannerMatches() int {
	l, err := llamalib.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "llama library:", err)
		return 1
	}
	var bad []string
	calls := libInputs.Snapshot()
	for _, c := range calls {
		if d := c.check(l); d != "" {
			bad = append(bad, fmt.Sprintf("%s on %d nodes, host %d: %s", c.p.Name, len(c.pl.Nodes), c.host, d))
		}
	}
	reserved := libReserved.Snapshot()
	for _, c := range reserved {
		if d := c.check(l); d != "" {
			bad = append(bad, fmt.Sprintf("reserved on %d nodes, host %d: %s", len(c.shares), c.host, d))
		}
	}
	fmt.Fprintf(os.Stderr, "projection_input against projectionInput: %d distinct calls (%d in all); reserved_needs against reservedShares: %d distinct calls (%d in all); %d differences\n",
		len(calls), libInputs.Total, len(reserved), libReserved.Total, len(bad))
	if len(bad) > 0 {
		if len(bad) > 40 {
			bad = append(bad[:40], fmt.Sprintf("... and %d more", len(bad)-40))
		}
		fmt.Fprintln(os.Stderr, strings.Join(bad, "\n"))
		return 1
	}
	for _, f := range []string{llamalib.Floor("projection_input", len(calls), leastLibInputs), llamalib.Floor("reserved_needs", len(reserved), leastLibReserved)} {
		if f != "" {
			fmt.Fprintln(os.Stderr, f)
			return 1
		}
	}
	return 0
}
