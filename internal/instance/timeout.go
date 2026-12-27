package instance

import (
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// BaseLoadTimeout is the fixed part of the load allowance (design 7.6).
const BaseLoadTimeout = 120 * time.Second

// NodeShare is one remote node's part of a load: the fraction of the model
// file it receives and the speed of its link.
type NodeShare struct {
	Fraction float64 // 0..1, the node's fraction of the tensor split
	LinkMBs  float64 // megabytes (10^6 bytes) per second; 0 or less means unknown
}

// LoadTimeoutFor computes the design 7.6 allowance for a llama load:
// 120 s + 2 x sum over remote nodes of (file bytes x fraction / link bytes
// per second). fileBytes is in bytes and link speeds are in MB/s with
// MB = 10^6 bytes, so "10 GB to a PS5 at 11 MB/s" is 1938 s (about 32
// minutes). A node with an unknown link speed contributes nothing.
func LoadTimeoutFor(fileBytes int64, shares []NodeShare) time.Duration {
	var secs float64
	for _, s := range shares {
		if s.LinkMBs <= 0 || s.Fraction <= 0 {
			continue
		}
		secs += float64(fileBytes) * s.Fraction / (s.LinkMBs * 1e6)
	}
	return BaseLoadTimeout + time.Duration(2*secs*float64(time.Second))
}

// EffectiveLoadTimeout resolves the timeout for one instance: the profile's
// load_timeout when set; else commandDefault (defaults.command_load_timeout)
// for kind: command; else the design 7.6 formula.
func EffectiveLoadTimeout(p core.Profile, commandDefault time.Duration, fileBytes int64, shares []NodeShare) time.Duration {
	switch {
	case p.LoadTimeout > 0:
		return p.LoadTimeout
	case p.Kind == core.KindCommand:
		return commandDefault
	default:
		return LoadTimeoutFor(fileBytes, shares)
	}
}

// RemoteShares returns one NodeShare per remote node in pl, in placement
// order. fr is every placement node's fraction of the model
// (engine.SplitFractions: for llama the same weights as the command's
// --tensor-split, placement split, else profile split, else budgets, and
// an even spread when they are unusable). linkMBs looks up a node's tier
// link speed.
func RemoteShares(fr []float64, pl core.Placement, linkMBs func(core.NodeID) float64) []NodeShare {
	var out []NodeShare
	for i, node := range pl.Nodes {
		if node.Local {
			continue
		}
		out = append(out, NodeShare{Fraction: fr[i], LinkMBs: linkMBs(node.ID)})
	}
	return out
}
