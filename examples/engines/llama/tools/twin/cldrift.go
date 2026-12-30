package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/lib"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/tools/twin/cltable"
)

// A twin's CL table is the settings as they were at make time: the Go
// path follows a setting changed since, the twin does not. twin plan (and
// so swap's recheck) and twin compare fail parity while a twin's table is
// not the settings now, and record refuses (release review, wave 1
// addendum, item 4).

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

// clCheckOf checks profile's CL table against the settings of cfg; nil when
// profile is not kind script.
func clCheckOf(cfg *Config, profile string) *CLCheck {
	body, ok := cfg.Profiles[profile]
	if !ok || kindOf(body) != "script" {
		return nil
	}
	chk := &CLCheck{Revision: cfg.Revision, Drift: []cltable.Diff{}}
	d, err := clDriftOf(body, cfg.Settings, cfg.EngineSettings)
	if err != nil {
		chk.Error = err.Error()
	} else {
		chk.Drift = d
	}
	return chk
}

// clCheckNow is clCheckOf on the configuration now, for a capture. A build
// that carries another library than the tool's cannot be checked: the
// capture says so, and compare and record then refuse it.
func clCheckNow(ctx context.Context, c *Client, profile string) (*CLCheck, error) {
	cfg, err := c.ConfigNow(ctx) // the export and the settings of one revision
	if err != nil {
		return nil, err
	}
	chk := clCheckOf(cfg, profile)
	if chk == nil {
		return nil, nil
	}
	if err := twinLibrary(ctx, c, profile, cfg.Profiles[profile]); err != nil {
		if r := (refusal{}); !errors.As(err, &r) {
			return nil, err
		}
		chk.Drift, chk.Error = []cltable.Diff{}, err.Error()
	}
	return chk, nil
}

// differences says how the check failed, nil when it did not (or there is
// none: a kind: llama profile). when is "" for a capture's own check, "
// now" for one made now.
func (k *CLCheck) differences(when string) []string {
	if k == nil {
		return nil
	}
	var out []string
	if k.Error != "" {
		out = append(out, fmt.Sprintf("CL table%s not readable: %s", when, k.Error))
	}
	for _, d := range k.Drift {
		out = append(out, fmt.Sprintf("CL %s%s: %s (settings %v, twin %v, revision %d)", d.Key, when, d.Why, d.Settings, d.Twin, k.Revision))
	}
	return out
}

const noCLCheck = "the capture carries no check of its CL table against the settings (made by an older twin tool?): capture it again"

// clCompare adds to a comparison the CL table checks of its captures: a
// script profile whose table was not the settings when it was captured,
// could not be read, or was not checked, differs. A node capture names no
// kind, so there a twin is known by its name; clCompareNow knows the kind.
func clCompare(a, b *Capture, diff func(string, ...any)) {
	for _, x := range []*Capture{a, b} {
		if x.CL == nil && (x.Kind == "script" || strings.HasSuffix(x.Profile, TwinSuffix)) {
			diff("%s: %s", x.Profile, noCLCheck)
		}
		for _, d := range x.CL.differences("") {
			diff("%s: %s", x.Profile, d)
		}
	}
}

// clCompareNow adds to a comparison the same check made now: a setting may
// have changed since the captures, and the comparison is of the twin that
// would be swapped in now.
func clCompareNow(ctx context.Context, c *Client, a, b *Capture, out *CompareOut) error {
	cfg, err := c.ConfigNow(ctx)
	if err != nil {
		return err
	}
	for _, x := range []*Capture{a, b} {
		if _, ok := cfg.Profiles[x.Profile]; !ok {
			return fmt.Errorf("no profile %q now: compare checks a twin's CL table against the settings now, so it needs both profiles as captured", x.Profile)
		}
		if err := twinLibrary(ctx, c, x.Profile, cfg.Profiles[x.Profile]); err != nil {
			return err
		}
		chk := clCheckOf(cfg, x.Profile)
		if says := x.Profile + ": " + noCLCheck; chk != nil && x.CL == nil && !slices.Contains(out.Differences, says) {
			out.Differences = append(out.Differences, says)
		}
		for _, d := range chk.differences(" now") {
			out.Differences = append(out.Differences, x.Profile+": "+d)
		}
	}
	out.settle()
	return nil
}
