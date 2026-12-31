package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/lib"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/tools/twin/cltable"
)

// A profile's CL table is the settings as they were when it was made, or
// figures were last written. A capture records how the table the profile runs
// on differs from the settings now.

// clDriftOf is how the table the script profile body runs on (its CL
// table with engine_settings.llama, engine, laid over it) differs from the
// settings; nil for a body that is not kind script.
func clDriftOf(body map[string]any, settings, engine map[string]any) ([]cltable.Diff, error) {
	if kindOf(body) != "script" {
		return nil, nil
	}
	return cltable.Drift(str(body["script"]), lib.Llama, settings, engine)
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
// capture says so.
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

// differences says, a line each, how the check failed; nil when it did not (or
// there is none).
func (k *CLCheck) differences() []string {
	if k == nil {
		return nil
	}
	var out []string
	if k.Error != "" {
		out = append(out, "CL table not checked: "+k.Error)
	}
	for _, d := range k.Drift {
		out = append(out, fmt.Sprintf("CL %s: %s (settings %v, twin %v, revision %d)", d.Key, d.Why, d.Settings, d.Twin, k.Revision))
	}
	return out
}
