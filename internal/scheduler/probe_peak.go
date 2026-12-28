package scheduler

import "context"

// A probe's measured peak: the largest resident set of the tool's process
// (with the sandbox, of the helper that became the tool by exec), read from
// its rusage when it ends. A helper job logs it and puts it in its history
// record (probehelpers.go), so the memory_mib ceiling can be set from what
// tools really use.

type peakSinkKey struct{}

// withPeakSink makes runTool write the tool's peak (KiB) to *p.
func withPeakSink(ctx context.Context, p *int64) context.Context {
	return context.WithValue(ctx, peakSinkKey{}, p)
}

func notePeak(ctx context.Context, kib int64) {
	if p, _ := ctx.Value(peakSinkKey{}).(*int64); p != nil {
		*p = kib
	}
}
