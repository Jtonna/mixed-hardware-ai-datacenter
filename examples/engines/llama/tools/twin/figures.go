package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// A twin's copied figures (device_mib, buffers_mib, device_mib_N) hold for
// the programs of the llama build they were copied on. make records that
// build and the digest of its programs per platform in the twin's options,
// with the pin; single.star and split.star refuse a load of other programs
// (llama.star check_figures). twin plan --figures is the same comparison
// before a build is pinned or made active, for a release script.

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

// FiguresCheck is one twin's recorded build against the build it would
// launch.
type FiguresCheck struct {
	Profile string `json:"profile"`
	// Made is the build the figures were copied on (figures_build), Launch
	// the build a load would run: the pin, else --build, else the active
	// build.
	Made   string `json:"made"`
	Launch string `json:"launch"`
	OK     bool   `json:"ok"`
	Why    string `json:"why,omitempty"`
}

// FiguresOut is twin plan --figures.
type FiguresOut struct {
	Profiles []FiguresCheck `json:"profiles"`
	OK       bool           `json:"ok"`
}

// isTwin: a kind: script profile this tool made (its description says so,
// or it records figures).
func isTwin(p map[string]any) bool {
	if kindOf(p) != "script" {
		return false
	}
	_, rec := obj(p["options"])["figures_build"]
	return rec || strings.Contains(str(p["description"]), "Made by the twin tool.")
}

// Figures checks every twin (or the profiles named) the way check_figures
// does at load: the digests recorded for each platform must be the launch
// build's. A twin with nothing recorded fails. next is the build that is
// about to become active ("" for the active one now): an unpinned twin is
// checked against it.
func Figures(ctx context.Context, c *Client, names []string, next string) (*FiguresOut, error) {
	ex, err := c.Export(ctx)
	if err != nil {
		return nil, err
	}
	eng, err := c.Engines(ctx, "llama")
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		for n, p := range ex.Profiles {
			_, swapped := ex.Profiles[n+LlamaSuffix]
			if isTwin(p) || (swapped && kindOf(p) == "script") { // a swapped twin keeps its original's description
				names = append(names, n)
			}
		}
		sort.Strings(names)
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
		case kindOf(p) == "llama" && ex.Profiles[n+TwinSuffix] != nil:
			fc.Why = fmt.Sprintf("%s is not swapped yet, so it is no twin: ask for %s%s", n, n, TwinSuffix)
		case kindOf(p) == "llama":
			fc.Why = fmt.Sprintf("%s is kind: llama and has no twin", n)
		case fc.Made == "" || recorded == "":
			fc.Why = "no build recorded (a twin made by an older twin tool): make the twin again"
		case !known:
			fc.Why = fmt.Sprintf("build %s is not in the engine store", fc.Launch)
		default:
			fc.OK, fc.Why = figuresHold(recorded, want, fc.Made, fc.Launch)
		}
		out.OK = out.OK && fc.OK
		out.Profiles = append(out.Profiles, fc)
	}
	return out, nil
}

// figuresHold compares the recorded digests with the launch build's, platform
// by platform, as check_figures does for a node's platform. Every recorded
// platform must match; a platform the launch build adds is not a node the
// figures were copied for.
func figuresHold(recorded string, launch map[string]string, made, build string) (bool, string) {
	for _, part := range strings.Split(recorded, ",") {
		plat, d, _ := strings.Cut(strings.TrimSpace(part), "=")
		if plat == "" {
			continue
		}
		if got := launch[plat]; d != "files:"+got || got == "" {
			return false, fmt.Sprintf("the figures were made for build %s (%s on %s), a load would use build %s (files:%s): make the twin again", made, d, plat, build, got)
		}
	}
	return true, ""
}

// projectedOn refuses figures copied from a Go plan that did not project
// with build's llama. Go projects with the scheduler's own llama programs
// (the plan check's memory.projection.llama_build, a llama commit), not
// with the engine package build a twin pins, so after a new package is
// imported and before the scheduler's programs move to its llama, the
// plan's figures are still the old llama's: recording them as build's
// would let check_figures pass with figures too small. The plan names no
// digest of the programs it projected with, so the comparison is by name:
// the llama commit a package build is named after (builds.llama, with a
// library release's "-lib<commit>" suffix cut off, as the package script
// names them and checks every program against), against the projection's
// commit: equal, or one a prefix of the other of at least 7 characters (a
// short commit).
func projectedOn(profile string, plan map[string]any, build string) error {
	pr := obj(obj(plan["memory"])["projection"])
	got := strings.ToLower(strings.TrimSpace(str(pr["llama_build"])))
	want := strings.ToLower(llamaCommitOf(build))
	if got == "" {
		why := str(pr["reason"])
		if why == "" {
			why = "no projection in the plan"
		}
		return refuse("the Go plan names no llama build it projected with (%s): figures for build %s cannot be bound to a build: run POST /api/projection for %s (body {\"model\": %q}; it loads nothing), then this again", why, build, profile, profile)
	}
	if !sameLlama(got, want) {
		return refuse("the scheduler projects with llama build %s; figures for build %s (llama %s) cannot be made yet: move the scheduler's llama programs to it first (compared by name: the plan names no digest of the programs it projected with)",
			got, build, want)
	}
	return nil
}

// llamaCommitOf is the llama commit a llama package build is named after:
// the name, less a library release's trailing "-lib<commit>" suffix (hex
// digits only after the last "-lib"; a "-lib" elsewhere is part of the name).
func llamaCommitOf(build string) string {
	b := strings.TrimSpace(build)
	i := strings.LastIndex(b, "-lib")
	if i <= 0 {
		return b
	}
	tail := b[i+len("-lib"):]
	if tail == "" || strings.Trim(tail, "0123456789abcdef") != "" {
		return b
	}
	return b[:i]
}

// sameLlama: two llama commits are the same: equal, or the shorter (at
// least 7 characters) a prefix of the longer.
func sameLlama(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	return a == b || (len(a) >= 7 && strings.HasPrefix(b, a))
}
