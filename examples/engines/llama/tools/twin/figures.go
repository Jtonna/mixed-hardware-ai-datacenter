package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/figures"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/tools/twin/cltable"
)

// A profile's memory figures (device_mib, buffers_mib, device_mib_N) hold for
// the programs of the llama build they were measured on. twin figures records
// that build and the digest of its programs per platform in the options, with
// the pin; the scripts refuse a load of other programs (llama.star
// check_figures). twin plan --figures is the same comparison before a build is
// pinned or made active, for a release script.

// Engines is GET /api/engines for one engine: its active build and each
// build's digest per platform (enginestore.PlatformDigest).
type Engines struct {
	Active string
	Builds map[string]map[string]string
}

// Engines reads the engine store's builds of engine.
func (c *Client) Engines(ctx context.Context, engine string) (Engines, error) {
	var v struct {
		Engines []struct {
			Engine string `json:"engine"`
			Active string `json:"active"`
			Builds []struct {
				Build           string            `json:"build"`
				PlatformDigests map[string]string `json:"platform_digests"`
			} `json:"builds"`
		} `json:"engines"`
	}
	if err := c.Do(ctx, "GET", "/api/engines", nil, nil, nil, &v); err != nil {
		return Engines{}, err
	}
	out := Engines{Builds: map[string]map[string]string{}}
	for _, e := range v.Engines {
		if e.Engine != engine {
			continue
		}
		out.Active = e.Active
		for _, b := range e.Builds {
			out.Builds[b.Build] = b.PlatformDigests
		}
	}
	return out, nil
}

// figuresDigests is the figures_digests option for a build's platform
// digests: "<platform>=files:<digest>,..." in platform order, the form a
// role's digest takes (script Engine.DigestFor).
func figuresDigests(platforms map[string]string) string {
	keys := make([]string, 0, len(platforms))
	for p := range platforms {
		keys = append(keys, p)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, p := range keys {
		parts = append(parts, p+"=files:"+platforms[p])
	}
	return strings.Join(parts, ",")
}

// FiguresCheck is one profile's recorded build against the build it would
// launch.
type FiguresCheck struct {
	Profile string `json:"profile"`
	// Made is the build the figures are of (figures_build), Launch the build a
	// load would run: the pin, else --build, else the active build.
	Made   string `json:"made"`
	Launch string `json:"launch"`
	OK     bool   `json:"ok"`
	Why    string `json:"why,omitempty"`
	// Settings are the values of engine_settings.llama that are not those of
	// the profile's own CL table, SettingsWhy what that means for it. Only for
	// a profile without figures_for: the library checks one that has it at
	// every load. They never make OK false.
	Settings    []cltable.Diff `json:"changed_settings,omitempty"`
	SettingsWhy string         `json:"changed_settings_why,omitempty"`
}

// changedSettings fills Settings for the profile body p. otherLibrary says why
// the build fc.Launch does not have this tool's library ("": it has), or fails
// when that could not be read.
func (fc *FiguresCheck) changedSettings(p, engine map[string]any, otherLibrary func(build string) (string, error)) {
	if kindOf(p) != "script" || str(obj(p["options"])["figures_for"]) != "" || len(engine) == 0 {
		return
	}
	src := str(p["script"])
	d, err := cltable.Changed(src, engine)
	next := ""
	if len(d) > 0 {
		if other, err := otherLibrary(fc.Launch); err != nil {
			next = fmt.Sprintf("could not check which library this build (%s) carries: run this again (%v)", fc.Launch, err)
		} else {
			next = fc.next(figures.RecordsInputs(src), launchBuild(p) != "", other)
		}
	}
	switch {
	case err != nil:
		fc.SettingsWhy = fmt.Sprintf("its settings could not be compared with engine_settings.llama: %v", err)
	case len(d) == 0:
	case !cltable.LaysEngineOver(src):
		fc.Settings, fc.SettingsWhy = d, "its script does not read engine_settings.llama: it stays on the values of its own CL table. For the new ones: "+next
	case slices.ContainsFunc(d, func(x cltable.Diff) bool { return x.Why != cltable.OtherValue }):
		fc.Settings, fc.SettingsWhy = d, "the library REFUSES every load of it: engine_settings.llama has a value of the wrong type. Correct it there"
	default:
		fc.Settings, fc.SettingsWhy = d, "it loads with the values of engine_settings.llama, and its figures do not say which values they were measured with: "+next
	}
}

// next is what to do so that the profile's figures record their inputs.
// records: its script knows figures_for; pinned: it names its build, without
// which twin figures needs --build and the committed scripts refuse; other: why
// the build it loads does not have this tool's library, which both need ("":
// it has).
func (fc *FiguresCheck) next(records, pinned bool, other string) string {
	run := "run twin figures " + fc.Profile
	switch {
	case records && other == "" && pinned:
		return run + " --apply"
	case records && other == "":
		return run + " --build " + fc.Launch + " --apply (it pins no build; this writes the pin too)"
	case records:
		return run + " --build <a build with this tool's library> --apply (" + other + ")"
	}
	out := "its script is from before figures_for, and twin figures alone neither protects its loads nor ends this warning. " +
		"First check that every value of its CL table is in engine_settings.llama (the committed script's table holds Potluck's defaults). "
	if other == "" && pinned {
		return out + "Then replace the script with the committed one, then " + run + " --apply"
	}
	if other == "" {
		other = "it pins no build, and the committed script refuses that (" + fc.Launch + ", which it loads now, has the library)"
	}
	return out + "Then, in ONE save, put in the committed script AND pin a build with this tool's library, then " + run + " --apply. " +
		"The script alone is not enough, every load could fail: " + other
}

// FiguresOut is twin plan --figures.
type FiguresOut struct {
	Profiles []FiguresCheck `json:"profiles"`
	OK       bool           `json:"ok"`
}

// hasFigures: a kind: script profile that records figures, or that this tool
// made (its description says so).
func hasFigures(p map[string]any) bool {
	if kindOf(p) != "script" {
		return false
	}
	_, rec := obj(p["options"])["figures_build"]
	return rec || strings.Contains(str(p["description"]), "Made by the twin tool.")
}

// Figures checks every profile with figures (or the profiles named) the way
// check_figures does at load: the digests recorded for each platform must be
// the launch build's. One with nothing recorded fails. next is the build that
// is about to become active ("" for the active one now): an unpinned profile
// is checked against it.
func Figures(ctx context.Context, c *Client, names []string, next string) (*FiguresOut, error) {
	ex, err := c.Export(ctx)
	if err != nil {
		return nil, err
	}
	engine, err := ex.engineSettings("llama")
	if err != nil {
		return nil, err
	}
	eng, err := c.Engines(ctx, "llama")
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		for n, p := range ex.Profiles {
			if hasFigures(p) {
				names = append(names, n)
			}
		}
		sort.Strings(names)
	}
	asked := map[string]error{} // build -> sameLibrary's answer
	otherLibrary := func(build string) (string, error) {
		if build == "" {
			return "it pins no build and none is active", nil
		}
		err, ok := asked[build]
		if !ok {
			err = sameLibrary(ctx, c, build)
			asked[build] = err
		}
		if r := (refusal{}); errors.As(err, &r) {
			return fmt.Sprintf("the build it loads now, %s, does not have it: %v", build, err), nil
		}
		return "", err
	}
	out := &FiguresOut{Profiles: []FiguresCheck{}, OK: true}
	for _, n := range names {
		p, ok := ex.Profiles[n]
		if !ok {
			return nil, fmt.Errorf("no profile %s", n)
		}
		opts := obj(p["options"])
		fc := FiguresCheck{Profile: n, Made: str(opts["figures_build"])}
		fc.Launch = launchBuild(p)
		if fc.Launch == "" {
			fc.Launch = next
		}
		if fc.Launch == "" {
			fc.Launch = eng.Active
		}
		recorded := str(opts["figures_digests"])
		want, known := eng.Builds[fc.Launch]
		switch {
		case kindOf(p) != "script":
			fc.Why = fmt.Sprintf("kind %s, not script: it has no figures", kindOf(p))
		case fc.Made == "" || recorded == "":
			fc.Why = "no figures recorded with their build: measure them"
		case !known:
			fc.Why = fmt.Sprintf("build %s is not in the engine store", fc.Launch)
		default:
			fc.OK, fc.Why = figuresHold(recorded, want, fc.Made, fc.Launch)
		}
		fc.changedSettings(p, engine, otherLibrary)
		out.OK = out.OK && fc.OK
		out.Profiles = append(out.Profiles, fc)
	}
	return out, nil
}

// figuresHold compares the recorded digests with the launch build's, platform
// by platform, as check_figures does for a node's platform. Every recorded
// platform must match; a platform the launch build adds is not a node the
// figures were measured for.
func figuresHold(recorded string, launch map[string]string, made, build string) (bool, string) {
	for _, part := range strings.Split(recorded, ",") {
		plat, d, _ := strings.Cut(strings.TrimSpace(part), "=")
		if plat == "" {
			continue
		}
		if got := launch[plat]; d != "files:"+got || got == "" {
			return false, fmt.Sprintf("the figures were made for build %s (%s on %s), a load would use build %s (files:%s)", made, d, plat, build, got)
		}
	}
	return true, ""
}
