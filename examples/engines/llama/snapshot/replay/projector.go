package replay

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/fitparams"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// replayBuild is the llama build of the replay's host program and of its
// stand-in llama-fit-params: they agree, so projections are used.
const replayBuild = "0e1a2b3c4"

// SplitProjector stands in for llama-fit-params with the fixtures' rule:
// a model's buffers are the needs_mib of the profile that uses that model
// at that context, split over the --device list by --tensor-split (equal
// parts without one), no context or compute buffers. A live snapshot's
// projections are llama.cpp's own and are an input it does not carry yet
// (R6, R7.0).
func SplitProjector(cfg *config.Config) scheduler.Projector {
	m := map[string]int{}
	for _, p := range cfg.Profiles {
		if p.NeedsMiB > 0 {
			m[filepath.Base(p.Model)+"@"+strconv.Itoa(p.Ctx)] = p.NeedsMiB
		}
	}
	return splitProjector(m)
}

type splitProjector map[string]int

func (sp splitProjector) Project(_ context.Context, argv, _ []string) (fitparams.Result, error) {
	var model, devices, split, ctx string
	for i := 0; i+1 < len(argv); i++ {
		switch argv[i] {
		case "--ctx-size", "-c":
			ctx = argv[i+1]
		case "--model", "-m":
			model = argv[i+1]
		case "--device", "-dev":
			devices = argv[i+1]
		case "--tensor-split", "-ts":
			split = argv[i+1]
		}
	}
	total, ok := sp[filepath.Base(model)+"@"+ctx]
	if devices == "" || !ok {
		return fitparams.Result{}, fmt.Errorf("replay projector: no figure for %s at ctx %s (devices %q)", model, ctx, devices)
	}
	names := strings.Split(devices, ",")
	weights := make([]float64, len(names))
	sum := 0.0
	parts := strings.Split(split, ",")
	for i := range weights {
		weights[i] = 1
		if split != "" && i < len(parts) {
			if w, err := strconv.ParseFloat(parts[i], 64); err == nil {
				weights[i] = w
			}
		}
		sum += weights[i]
	}
	var out strings.Builder
	left := total
	for i, n := range names {
		mib := int(float64(total) * weights[i] / sum)
		if i == len(names)-1 {
			mib = left
		}
		left -= mib
		fmt.Fprintf(&out, "%s %d 0 0\n", n, mib)
	}
	out.WriteString("Host 0 0 0\n")
	return fitparams.Result{Stdout: out.String(), Took: time.Millisecond}, nil
}
