package scheduler

import (
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
)

// projInputSeen, when set (tests: the llama library's planner differential),
// is called with each hosted run of the tool projectionInput builds: its
// inputs and the argv (with the program), env, devices and order it gives,
// or the error.
var projInputSeen func(p core.Profile, pl core.Placement, host int, last, noMmap, workerModelDir bool, o engine.BuildOptions, argv, env, devices []string, order []int, err error)

// reservedSeen, when set (tests: the planner differential), is called with
// each llama profile's reservedShares: the projected shares in placement
// order, the host's index (-1 for none) and what is added beside its
// device, the fill reserve, the stored peaks, and the result.
var reservedSeen func(c *schedCore, pl core.Placement, proj []projShare, hostAt, hostExtra, fill int, peaks []int, havePeak bool, out []reservedShare)
