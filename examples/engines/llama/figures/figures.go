// Package figures measures the memory figures of a llama script profile
// (profiles/single.star, group-split.star, split.star) and writes them into
// its options. The llama build's own tools measure, through probe() of a profile script
// (profiles/figures.star).
//
// A run (Run) makes a short-lived profile P--figures, asks for one load of
// it, reads the figures from the plan check and removes the profile. The
// load never happens: figures.star has no plan() call and ends in fail()
// whatever it finds. That holds for a profile left behind by a run that
// died, too; the next run removes it, once a request for it that is still
// queued has ended.
//
// The package talks to a scheduler only through API, so the program that
// uses it (tools/twin) keeps its own rules about routes and keys.
package figures

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/lib"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/profiles"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/tools/twin/cltable"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/tools/twin/inforce"
)

// Suffix names a profile's figures run.
const Suffix = "--figures"

// ErrConflict is an Import refused because the configuration changed since
// it was read; nothing was written.
var ErrConflict = errors.New("the configuration changed since it was read")

// API is what a run asks of the scheduler.
type API interface {
	// Config is the configuration of one revision.
	Config(ctx context.Context) (*Config, error)
	// Import replaces the profiles of the configuration c with profiles, in
	// one revision, only while c is current (ErrConflict).
	Import(ctx context.Context, c *Config, profiles map[string]map[string]any, comment string) (revision int64, err error)
	Nodes(ctx context.Context) ([]Node, error)
	Plan(ctx context.Context, profile string) (map[string]any, error)
	Status(ctx context.Context) (map[string]any, error)
	// Load asks for a load. refused: the scheduler answered that it does
	// not take the request; another error leaves that open.
	Load(ctx context.Context, profile string) (refused bool, err error)
	// Withdraw takes back a queued load.
	Withdraw(ctx context.Context, profile string) error
}

// Config is one configuration revision.
type Config struct {
	Revision int64
	Profiles map[string]map[string]any
	// Settings are the cluster settings in force, EngineSettings
	// engine_settings.llama.
	Settings, EngineSettings map[string]any
	// Doc is the API's own, handed back to Import.
	Doc any
}

// In is what a run is asked for.
type In struct {
	Profile string
	// Build is the llama build to measure with, Digests its programs per
	// platform as the option figures_digests holds them.
	Build, Digests string
	Apply          bool
	Wait, Poll     time.Duration
	Say            func(string) // what the run waits for (nil: nobody)
}

// Change is one option of the profile, as it is and as measured (nil: not
// there).
type Change struct {
	Option string `json:"option"`
	Old    any    `json:"old"`
	New    any    `json:"new"`
}

// Out is a run's answer.
type Out struct {
	Profile string `json:"profile"`
	// Made is the build the profile's figures are of now, Build the one
	// measured with.
	Made  string `json:"figures_build_now"`
	Build string `json:"build"`
	// Nodes are the nodes measured on, the host first.
	Nodes []string `json:"nodes"`
	// Options are the figure options, old and new (what --apply writes);
	// Changed how many differ. Notes names each part whose measured need is
	// lower than the one it has.
	Options []Change `json:"options"`
	Changed int      `json:"changed"`
	// Parts is what each part's figure is made of.
	Parts []Part `json:"parts"`
	// HostProcessMiB is what the llama-server process takes of its machine's
	// memory beside the device, projected. HostRAMMiB is what the profile
	// states now (ram_mib, ram_mib_1); a run never changes it.
	HostProcessMiB int64 `json:"host_process_mib"`
	HostRAMMiB     int64 `json:"host_ram_mib_stated"`
	Applied        bool  `json:"applied"`
	// Revision is the configuration's after the run.
	Revision int64    `json:"revision"`
	Notes    []string `json:"notes,omitempty"`
}

// Result is the answer of figures.star.
type Result struct {
	Schema         string `json:"schema"`
	Build          string `json:"build"`
	FiguresFor     string `json:"figures_for"`
	HostProcessMiB int64  `json:"host_process_mib"`
	Checkpoint     struct {
		Family    string `json:"family"`
		CellBytes int64  `json:"cell_bytes"`
		Unknown   bool   `json:"unknown"`
	} `json:"checkpoint"`
	Parts []Part `json:"parts"`
}

// Part is one part's figures in MiB: TotalMiB is what the profile reserves
// there, the rest what it is made of.
type Part struct {
	TotalMiB   int64 `json:"total_mib"`
	ModelMiB   int64 `json:"model_mib"`
	ContextMiB int64 `json:"context_mib"`
	ComputeMiB int64 `json:"compute_mib"`
	OutputMiB  int64 `json:"output_mib"`
	SelfMiB    int64 `json:"self_mib"`
	ScratchMiB int64 `json:"scratch_mib"`
	DequantMiB int64 `json:"dequant_mib"`
	CkptMiB    int64 `json:"ckpt_mib"`
	RuntimeMiB int64 `json:"runtime_mib"`
	HostMiB    int64 `json:"host_mib"`
	FillMiB    int64 `json:"fill_mib"`
}

const (
	schema = "potluck-figures/1"
	prefix = "figures: "
)

// ParseResult reads the message figures.star ends with; ok is false for
// any other message.
func ParseResult(message string) (r Result, ok bool, err error) {
	doc, ok := strings.CutPrefix(message, prefix)
	if !ok {
		return r, false, nil
	}
	if err := json.Unmarshal([]byte(doc), &r); err != nil {
		return r, true, fmt.Errorf("the figures cannot be read: %v", err)
	}
	if r.Schema != schema || len(r.Parts) == 0 {
		return r, true, fmt.Errorf("the figures cannot be read: schema %q with %d part(s), want %s", r.Schema, len(r.Parts), schema)
	}
	return r, true, nil
}

// figureOption are the options a run writes. ram_mib is not one: it is
// Go's rule, or the operator's word, not a measured figure.
var figureOption = regexp.MustCompile(`^(device_mib(_[0-9]+)?|buffers_mib|buffers_device_mib|ckpt_family|ckpt_cell_mib|ckpt_unknown|figures_build|figures_digests|figures_for)$`)

// Options are the profile's options opts with r's figures in place of its
// own. digests is r's build as figures_digests holds it; record says
// whether the profile's script knows figures_for.
func (r Result) Options(opts map[string]any, digests string, record bool) (map[string]any, error) {
	out := map[string]any{}
	for k, v := range opts {
		// the old build option would contradict the pin
		if !figureOption.MatchString(k) && k != "build" {
			out[k] = v
		}
	}
	if split := opts["group_platform"] != nil || opts["node_1"] != nil; split {
		for i, p := range r.Parts {
			out[fmt.Sprintf("device_mib_%d", i+1)] = p.TotalMiB
		}
	} else {
		p := r.Parts[0]
		buffers, device, ok := inforce.Buffers(inforce.Row{ModelMiB: p.ModelMiB, ContextMiB: p.ContextMiB, ComputeMiB: p.ComputeMiB,
			OutputMiB: p.OutputMiB, SelfMiB: p.SelfMiB, Projected: true}, false)
		if !ok || len(r.Parts) != 1 {
			return nil, fmt.Errorf("the answer has no buffers for the one node (%d part(s))", len(r.Parts))
		}
		out["device_mib"], out["buffers_mib"], out["buffers_device_mib"] = p.TotalMiB, buffers, device
		c := r.Checkpoint
		if family, cell, unknown, ok := inforce.Options(inforce.Checkpoint{Family: c.Family, CellMiB: float64(c.CellBytes) / (1 << 20), SizeUnknown: c.Unknown}); ok {
			out["ckpt_family"], out["ckpt_cell_mib"], out["ckpt_unknown"] = family, cell, unknown
		}
	}
	out["figures_build"], out["figures_digests"] = r.Build, digests
	if record {
		out["figures_for"] = r.FiguresFor
	}
	return out, nil
}

// deviceMiB names the options a part's need is in.
var deviceMiB = regexp.MustCompile(`^device_mib(_[0-9]+)?$`)

// keepHigher puts a part's old need back into now where the measured one is
// lower and the old one is of the same load: the same programs on every
// platform it records, and the same inputs as far as it records them. Such a
// need holds something the measurement does not (the driver's own memory as
// measured, where a run counts device_overhead_mib), and split.star learns
// nothing that would raise it again. The notes name each part that is kept,
// and each that goes down because the old need was for another load.
func keepHigher(was, now map[string]any, digests string) (notes []string) {
	same, why := sameLoad(was, now, digests)
	for _, k := range slices.Sorted(maps.Keys(now)) {
		if !deviceMiB.MatchString(k) {
			continue
		}
		a, ok := whole(was[k])
		b, _ := whole(now[k])
		if !ok || b >= a {
			continue
		}
		if !same {
			notes = append(notes, fmt.Sprintf("%s goes DOWN by %d MiB, %d -> %d: %s", k, a-b, a, b, why))
			continue
		}
		notes = append(notes, fmt.Sprintf("%s stays %d MiB: %d were measured, %d less, for the same programs and inputs, and the higher of the two is kept", k, a, b, a-b))
		now[k] = was[k]
		if k == "device_mib" { // the buffers it was made of go with it
			for _, x := range []string{"buffers_mib", "buffers_device_mib"} {
				if v, ok := was[x]; ok {
					now[x] = v
				}
			}
		}
	}
	return notes
}

// sameLoad says whether the figures of was are for the programs in digests
// and the inputs of now, or why they are not. What was does not record
// counts as the same.
func sameLoad(was, now map[string]any, digests string) (bool, string) {
	have := byPlatform(digests)
	for p, d := range byPlatform(text(was["figures_digests"])) {
		if now, ok := have[p]; ok && now != d {
			return false, "the old figure was for a build with other programs"
		}
	}
	if a, b := text(was["figures_for"]), text(now["figures_for"]); a != "" && b != "" && a != b {
		return false, "the old figure was for other inputs (figures_for)"
	}
	return true, ""
}

// byPlatform reads "<platform>=<digest>,...".
func byPlatform(digests string) map[string]string {
	out := map[string]string{}
	for _, x := range strings.Split(digests, ",") {
		if p, d, ok := strings.Cut(strings.TrimSpace(x), "="); ok {
			out[p] = d
		}
	}
	return out
}

// changes are the figure options of a and b, side by side.
func changes(a, b map[string]any) (out []Change, differ int) {
	keys := map[string]bool{}
	for _, m := range []map[string]any{a, b} {
		for k := range m {
			if figureOption.MatchString(k) {
				keys[k] = true
			}
		}
	}
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		out = append(out, Change{k, a[k], b[k]})
		if text(a[k]) != text(b[k]) {
			differ++
		}
	}
	return out, differ
}

// Marker is the first line of figures.star, in every version of it.
const Marker = `# twin-figures-run: a temporary profile of "twin figures"`

// IsRun: profile name is one that some version of this package made: by its
// name, its stage and the script's marker line, not the script's text, so a
// leftover of another version of the tool is known too.
func IsRun(name string, p map[string]any) bool {
	return strings.HasSuffix(name, Suffix) && str(p["kind"]) == "script" && str(p["stage"]) == "test" &&
		slices.Contains(strings.Split(str(p["script"]), "\n"), Marker)
}

// OwnMachineSettings are the settings llama.star reads for a part on the
// scheduler's own machine: local_device names its device, models_dir its
// model folder. A figures run has no part there, and its tools get the model
// as a file of the probe (probe_needs).
var OwnMachineSettings = []string{"local_device", "models_dir"}

// RecordsInputs: the profile script src knows the option figures_for, so a run
// writes it and later loads are checked against it. A run never replaces the
// script: one from before the option gets its figures without it.
func RecordsInputs(src string) bool { return strings.Contains(src, `"figures_for"`) }

// script is figures.star with the settings the profile p runs on: its own
// CL table, with engine_settings.llama laid over it when its script does
// that, and the settings in force for the keys it does not have. figures.star
// always lays engine_settings.llama over its table, so a p that does not and
// has another value there cannot be measured.
func script(p map[string]any, c *Config) (string, error) {
	src := str(p["script"])
	table, err := cltable.Parse(src)
	if err != nil {
		return "", err
	}
	settings := cltable.InForce(c.Settings, c.EngineSettings)
	over := cltable.LaysEngineOver(src)
	for _, e := range table {
		if _, ok := c.EngineSettings[e.Key]; !ok || !over {
			settings[e.Key] = e.Value
		}
	}
	out, err := cltable.ForTwin(profiles.Figures, lib.Llama, settings, nil, OwnMachineSettings...)
	if err != nil {
		return "", err
	}
	d, err := cltable.Changed(out, c.EngineSettings)
	if err != nil {
		return "", err
	}
	if len(d) > 0 {
		var s []string
		for _, x := range d {
			s = append(s, fmt.Sprintf("%s is %v there and %v in the table", x.Key, x.Settings, x.Twin))
		}
		return "", fmt.Errorf("the profile's script runs on its own CL table and does not read engine_settings.llama, and the two differ (%s), so a run would measure with values the profile does not load with: put the value you want in the profile's CL table too, or replace the script with the committed one and pin the build of this run in the same save, after checking that every value of the old CL table is in engine_settings.llama (the committed table holds Potluck's defaults)", strings.Join(s, "; "))
	}
	return out, nil
}

// profile is P--figures for the profile p.
func profile(name string, p map[string]any, c *Config, nodes []string, build string) (map[string]any, error) {
	src, err := script(p, c)
	if err != nil {
		return nil, err
	}
	opts := maps.Clone(obj(p["options"]))
	delete(opts, "build")
	for i, n := range nodes {
		opts[fmt.Sprintf("figures_node_%d", i+1)] = n
	}
	return map[string]any{"kind": "script", "stage": "test", "script": src, "options": opts, "engines": map[string]any{"llama": build},
		"description": "Temporary: twin figures measures the memory figures of " + name + " with it and then removes it. It never loads a model; delete it if it is left."}, nil
}

// Run measures the figures of in.Profile and, with in.Apply, writes them
// with the pin. P--figures is gone when it returns, or the error says that
// it is not.
func Run(ctx context.Context, api API, in In) (*Out, error) {
	r := &run{api: api, in: in, temp: in.Profile + Suffix}
	if r.in.Say == nil {
		r.in.Say = func(string) {}
	}
	c, err := api.Config(ctx)
	if err != nil {
		return nil, err
	}
	p, ok := c.Profiles[in.Profile]
	switch {
	case !ok:
		return nil, fmt.Errorf("refused: no profile %s", in.Profile)
	case strings.HasSuffix(in.Profile, Suffix):
		return nil, fmt.Errorf("refused: %s is named as a figures run itself", in.Profile)
	case str(p["kind"]) != "script":
		return nil, fmt.Errorf("refused: %s is not kind script", in.Profile)
	}
	opts := obj(p["options"])
	st, err := api.Status(ctx)
	if err != nil {
		return nil, err
	}
	all, err := api.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	nodes, err := Pick(opts, all, busyNodes(st))
	if err != nil {
		return nil, fmt.Errorf("refused: %s: %w", in.Profile, err)
	}
	body, err := profile(in.Profile, p, c, nodes, in.Build)
	if err != nil {
		return nil, fmt.Errorf("refused: %s: %w", in.Profile, err)
	}

	out := &Out{Profile: in.Profile, Made: str(opts["figures_build"]), Build: in.Build, Nodes: nodes}
	next := maps.Clone(c.Profiles)
	for _, n := range slices.Sorted(maps.Keys(c.Profiles)) {
		switch {
		case !strings.HasSuffix(n, Suffix):
		case !IsRun(n, c.Profiles[n]):
			if n == r.temp {
				return nil, fmt.Errorf("refused: profile %s is there and no figures run made it (stage test and the marker line of its script are missing): it is not this tool's to replace; rename or remove it", n)
			}
			out.Notes = append(out.Notes, fmt.Sprintf("profile %s has a figures run's name, and no figures run made it: left as it is", n))
		case inUse(st, n):
			if n == r.temp {
				return nil, fmt.Errorf("refused: a request for %s is still queued: another figures run of %s is in progress, or one that died left it. Nothing was changed. When that request has ended (at the latest after queue_timeout), run this again: it removes %s and measures", n, in.Profile, n)
			}
			out.Notes = append(out.Notes, fmt.Sprintf("a request for %s is still queued (a run in progress, or one that died): left as it is; the next figures run after that request has ended removes it", n))
		default:
			delete(next, n)
			out.Notes = append(out.Notes, fmt.Sprintf("removed %s, left behind by an earlier run", n))
		}
	}
	next[r.temp] = body

	if _, err = api.Import(ctx, c, next, "twin figures: measure "+in.Profile+" (temporary profile "+r.temp+")"); err != nil {
		if errors.Is(err, ErrConflict) {
			return nil, err // nothing was written
		}
		// the answer may have been lost: look, and take it away
		return nil, r.finish(ctx, p, nil, nil, err)
	}
	res, err := r.measure(ctx)
	if err != nil {
		return nil, r.finish(ctx, p, nil, nil, err)
	}
	record := RecordsInputs(str(p["script"]))
	now, err := res.Options(opts, in.Digests, record)
	if err != nil {
		return nil, r.finish(ctx, p, nil, nil, err)
	}
	out.Notes = append(out.Notes, keepHigher(opts, now, in.Digests)...)
	out.Options, out.Changed = changes(opts, now)
	out.Parts, out.HostProcessMiB = res.Parts, res.HostProcessMiB
	for _, k := range []string{"ram_mib", "ram_mib_1"} {
		if v, ok := whole(opts[k]); ok {
			out.HostRAMMiB = v
		}
	}
	if !record {
		out.Notes = append(out.Notes, "the profile's script is from before figures_for: it cannot tell when the model file, the context or another input changes after this")
	}
	var write map[string]any
	if in.Apply {
		write = withFigures(p, now, in.Build)
	}
	if err := r.finish(ctx, p, write, out, nil); err != nil {
		return nil, err
	}
	return out, nil
}

// withFigures is p with the options opts and the pin on build.
func withFigures(p, opts map[string]any, build string) map[string]any {
	now := maps.Clone(p)
	now["options"] = opts
	engines := maps.Clone(obj(p["engines"]))
	if engines == nil {
		engines = map[string]any{}
	}
	old := str(engines["llama"])
	engines["llama"] = build
	now["engines"] = engines
	// a description the twin tool wrote names the build
	if d := str(p["description"]); old != "" && strings.HasPrefix(d, "Script twin of ") {
		now["description"] = strings.Replace(d, "llama build "+short(old)+")", "llama build "+short(build)+")", 1)
	}
	return now
}

func short(build string) string { return build[:min(12, len(build))] }

type run struct {
	api  API
	in   In
	temp string
}

var (
	// askEvery is the least time between two load requests of one run: the
	// first is refused with the figures, another is needed only when the
	// scheduler lost them (a restart) or the request (its queue time ran out).
	askEvery = 15 * time.Second
	// finishWait bounds the last step, which also runs after an interrupt.
	finishWait = 2 * time.Minute
)

// measure asks for the load and reads the plan check until it holds the
// figures or says that there will be none.
func (r *run) measure(ctx context.Context) (Result, error) {
	limit := time.Now().Add(r.in.Wait)
	var asked time.Time
	last, said := "", map[string]bool{} // each reason is said once: two may take turns
	for {
		why := ""
		plan, err := r.api.Plan(ctx, r.temp)
		if err != nil {
			why = "the plan check failed: " + err.Error()
		} else {
			var res Result
			var done bool
			if res, done, why, err = read(plan); err != nil {
				return res, err
			} else if done {
				if res.Build != r.in.Build {
					return res, fmt.Errorf("the figures are of build %s, not %s", res.Build, r.in.Build)
				}
				return res, nil
			}
			if st, err := r.api.Status(ctx); err == nil && !inUse(st, r.temp) && time.Since(asked) >= askEvery {
				refused, err := r.api.Load(ctx, r.temp)
				if refused {
					return Result{}, fmt.Errorf("the scheduler does not take the request that starts the measurement: %w", err)
				}
				asked = time.Now()
			}
		}
		if last = why; !said[why] {
			r.in.Say("waiting: " + why)
			said[why] = true
		}
		if time.Now().After(limit) {
			return Result{}, fmt.Errorf("nothing measured within %s; the last reason: %s", r.in.Wait, last)
		}
		t := time.NewTimer(r.in.Poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return Result{}, ctx.Err()
		case <-t.C:
		}
	}
}

// read is what a plan check of P--figures says: the figures (done), why
// there are none yet, or an error when there will be none.
func read(plan map[string]any) (res Result, done bool, why string, err error) {
	se := obj(obj(plan["script"])["error"])
	msg := str(se["message"])
	if str(se["kind"]) == "fail" {
		if res, ok, err := ParseResult(msg); ok {
			return res, err == nil, "", err
		}
	}
	reason := str(plan["reason"])
	switch a := str(plan["action"]); a {
	case "queue", "wait", "backoff":
		return res, false, reason, nil
	default:
		if msg == "" {
			msg = reason
		}
		return res, false, "", fmt.Errorf("the measurement failed (%s): %s", a, msg)
	}
}

// finish takes back the request and removes P--figures, and writes the
// profile's new body in the same revision when write is not nil. was is
// the body the figures were measured for: another one now is not written
// over. It returns cause, or what went wrong here.
func (r *run) finish(ctx context.Context, was, write map[string]any, out *Out, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishWait)
	defer cancel()
	werr := r.api.Withdraw(ctx, r.temp) // refused or failed: the profile goes all the same
	var why error                       // the last failure that is not this step's own time limit
	for {
		c, err := r.api.Config(ctx)
		if err == nil {
			next := maps.Clone(c.Profiles)
			if IsRun(r.temp, next[r.temp]) {
				delete(next, r.temp)
			}
			comment := "twin figures: remove the temporary profile " + r.temp
			applied := false
			if write != nil && cause == nil {
				if !same(c.Profiles[r.in.Profile], was) {
					cause = fmt.Errorf("%s was changed while its figures were measured: they are not written; run it again", r.in.Profile)
				} else if !same(was, write) {
					next[r.in.Profile], applied = write, true
					comment = fmt.Sprintf("twin figures: the memory figures of %s measured on llama build %s", r.in.Profile, r.in.Build)
				}
			}
			rev := c.Revision
			if len(next) != len(c.Profiles) || applied {
				rev, err = r.api.Import(ctx, c, next, comment)
			}
			if err == nil {
				if out != nil {
					out.Revision, out.Applied = rev, applied
				}
				return cause
			}
		}
		if ctx.Err() == nil || why == nil {
			why = err
		}
		t := time.NewTimer(min(r.in.Poll, time.Second))
		select {
		case <-ctx.Done():
			t.Stop()
			left := fmt.Errorf("the temporary profile %s COULD NOT BE REMOVED (%w). It never loads a model; the next figures run after its request has ended removes it, or delete it by hand", r.temp, why)
			return errors.Join(cause, left, werr)
		case <-t.C:
		}
	}
}

// ---- reading untyped JSON ----

func str(v any) string { s, _ := v.(string); return s }

func obj(v any) map[string]any { m, _ := v.(map[string]any); return m }

func list(v any) []any { l, _ := v.([]any); return l }

// text is an option's value as the script reads it.
func text(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

func whole(v any) (n int64, ok bool) {
	if v == nil {
		return 0, false
	}
	_, err := fmt.Sscanf(text(v), "%d", &n)
	return n, err == nil && fmt.Sprint(n) == text(v)
}

func same(a, b map[string]any) bool { return reflect.DeepEqual(canon(a), canon(b)) }

func canon(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// inUse: a status shows profile loaded or queued.
func inUse(st map[string]any, profile string) bool {
	for _, k := range []string{"instances", "queue"} {
		for _, x := range list(st[k]) {
			if str(obj(x)["profile"]) == profile {
				return true
			}
		}
	}
	return false
}

// busyNodes are the ids of the nodes a status shows an instance on.
func busyNodes(st map[string]any) map[string]bool {
	out := map[string]bool{}
	for _, in := range list(st["instances"]) {
		for _, n := range list(obj(in)["nodes"]) {
			out[str(obj(n)["id"])] = true
		}
	}
	return out
}

func sortedBy[T any](xs []T, less func(a, b T) bool) []T {
	out := slices.Clone(xs)
	sort.SliceStable(out, func(i, j int) bool { return less(out[i], out[j]) })
	return out
}
