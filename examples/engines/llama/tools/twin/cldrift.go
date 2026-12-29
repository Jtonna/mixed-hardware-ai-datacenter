package main

import (
	"context"
	"fmt"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/lib"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/tools/twin/cltable"
)

// A twin's CL table is the settings as they were at make time: the Go
// path follows a setting changed since, the twin does not. twin plan (and
// so swap's recheck) and twin compare fail parity while a twin's table is
// not the settings now (release review, wave 1 addendum, item 4).

// clDriftOf is how the table the script profile body runs on (its CL
// table with engine_settings.llama, engine, laid over it) differs from the
// settings; nil for a body that is not kind script.
func clDriftOf(body map[string]any, settings, engine map[string]any) ([]cltable.Diff, error) {
	if kindOf(body) != "script" {
		return nil, nil
	}
	return cltable.Drift(str(body["script"]), lib.Llama, settings, engine)
}

// clPlanDiffs are the plan differences of a twin body's CL table against
// the settings now: one per key that differs, or one saying it could not
// be read.
func clPlanDiffs(body map[string]any, settings, engine map[string]any) []PlanDiff {
	d, err := clDriftOf(body, settings, engine)
	if err != nil {
		return []PlanDiff{{"script CL table (against GET /api/config/settings now)", "readable", err.Error()}}
	}
	var out []PlanDiff
	for _, x := range d {
		out = append(out, PlanDiff{fmt.Sprintf("script CL %s (%s; the settings now against the twin's table)", x.Key, x.Why), x.Settings, x.Twin})
	}
	return out
}

// CLCheck is a capture's check of the captured script profile's CL table
// against the settings when the capture was made.
type CLCheck struct {
	Revision int64          `json:"revision"`
	Drift    []cltable.Diff `json:"drift"`
	Error    string         `json:"error,omitempty"`
}

// clCheckNow checks profile's CL table against the settings now; nil when
// profile is not kind script.
func clCheckNow(ctx context.Context, c *Client, profile string) (*CLCheck, error) {
	cfg, err := c.ConfigNow(ctx) // the export and the settings of one revision
	if err != nil {
		return nil, err
	}
	ex, settings := cfg.Export, cfg.Settings
	body, ok := ex.Profiles[profile]
	if !ok || kindOf(body) != "script" {
		return nil, nil
	}
	chk := &CLCheck{Revision: ex.Revision, Drift: []cltable.Diff{}}
	d, err := clDriftOf(body, settings, cfg.EngineSettings)
	if err != nil {
		chk.Error = err.Error()
	} else {
		chk.Drift = d
	}
	return chk, nil
}

// clCompare adds to a comparison the CL table checks of its captures: a
// script profile whose table was not the settings when it was captured,
// or could not be read, differs. (record also refuses a twin capture that
// carries no check: compareOfTwin.)
func clCompare(a, b *Capture, diff func(string, ...any)) {
	for _, x := range []*Capture{a, b} {
		if x.CL == nil {
			continue
		}
		if x.CL.Error != "" {
			diff("%s: CL table not readable: %s", x.Profile, x.CL.Error)
		}
		for _, d := range x.CL.Drift {
			diff("%s: CL %s: %s (settings %v, twin %v, revision %d)", x.Profile, d.Key, d.Why, d.Settings, d.Twin, x.CL.Revision)
		}
	}
}
