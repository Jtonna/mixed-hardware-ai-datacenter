package figures

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/profiles"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/testsettings"
)

const answer = `figures: {"schema":"potluck-figures/1","build":"b2","figures_for":"00112233aabbccdd","host_process_mib":900,` +
	`"checkpoint":{"family":"windowed","cell_bytes":52690944,"unknown":false},` +
	`"parts":[{"total_mib":5000,"model_mib":4000,"context_mib":500,"compute_mib":100,"output_mib":0,"self_mib":4600,"ckpt_mib":272,"runtime_mib":128}]}`

func failed(msg string) map[string]any {
	return map[string]any{"action": "reject", "reason": "script", "script": map[string]any{"error": map[string]any{"kind": "fail", "message": msg}}}
}

func waits(reason string) map[string]any { return map[string]any{"action": "queue", "reason": reason} }

// fakeAPI is a scheduler in memory: plans are the answers to one plan check
// after another (the last one stays).
type fakeAPI struct {
	rev      int64
	profiles map[string]map[string]any
	engine   map[string]any
	nodes    []Node
	status   map[string]any
	plans    []map[string]any
	loads    []string
	taken    []string // withdrawn
	bodies   []map[string]map[string]any
	refuse   bool
	onImport func(n int) error // before the n-th import (1..) is served
	onPlan   func(n int)
	nImport  int
	nPlan    int
}

func (f *fakeAPI) Config(ctx context.Context) (*Config, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return &Config{Revision: f.rev, Profiles: maps.Clone(f.profiles), Settings: testsettings.Defaults(), EngineSettings: f.engine}, nil
}

func (f *fakeAPI) Import(ctx context.Context, c *Config, p map[string]map[string]any, _ string) (int64, error) {
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	f.nImport++
	if f.onImport != nil {
		if err := f.onImport(f.nImport); err != nil {
			return 0, err
		}
	}
	if c.Revision != f.rev {
		return 0, ErrConflict
	}
	f.rev++
	f.profiles = maps.Clone(p)
	f.bodies = append(f.bodies, f.profiles)
	return f.rev, nil
}
func (f *fakeAPI) Nodes(context.Context) ([]Node, error) { return f.nodes, nil }
func (f *fakeAPI) Plan(ctx context.Context, name string) (map[string]any, error) {
	f.nPlan++
	if f.onPlan != nil {
		f.onPlan(f.nPlan)
	}
	if f.profiles[name] == nil {
		return nil, errors.New("no profile " + name)
	}
	p := f.plans[0]
	if len(f.plans) > 1 {
		f.plans = f.plans[1:]
	}
	return p, ctx.Err()
}
func (f *fakeAPI) Status(context.Context) (map[string]any, error) { return f.status, nil }
func (f *fakeAPI) Load(_ context.Context, name string) (bool, error) {
	if f.refuse {
		return true, errors.New("not now")
	}
	f.loads = append(f.loads, name)
	return false, nil
}
func (f *fakeAPI) Withdraw(ctx context.Context, name string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.taken = append(f.taken, name)
	return nil
}

func oneProfile() map[string]any {
	return map[string]any{"kind": "script", "script": profiles.Single, "engines": map[string]any{"llama": "b1"}, "aliases": []any{"a"},
		"description": "Script twin of x (llama build b1).",
		"options": map[string]any{"node": "node-1", "model": "m.gguf", "ctx": "4096", "device_mib": "4900", "ram_mib": "1000", "build": "b1",
			"figures_build": "b1", "buffers_mib": "4500"}}
}

func newFake(plans ...map[string]any) *fakeAPI {
	return &fakeAPI{rev: 7, profiles: map[string]map[string]any{"p": oneProfile(), "q": {"kind": "llama", "model": "q.gguf"}},
		status: map[string]any{}, plans: plans}
}

func in(apply bool) In {
	return In{Profile: "p", Build: "b2", Digests: "d2", Apply: apply, Wait: 5 * time.Second, Poll: time.Millisecond}
}

// none: P--figures is gone, and the profiles are those of was but for p.
func (f *fakeAPI) none(t *testing.T, p map[string]any) {
	t.Helper()
	if _, ok := f.profiles["p"+Suffix]; ok {
		t.Error("the temporary profile is left")
	}
	if !same(f.profiles["p"], p) {
		t.Errorf("p is %v, want %v", f.profiles["p"], p)
	}
}

func TestRunShowsAndApplies(t *testing.T) {
	for _, apply := range []bool{false, true} {
		f := newFake(waits("its helpers run now"), failed(answer))
		out, err := Run(t.Context(), f, in(apply))
		if err != nil {
			t.Fatal(err)
		}
		temp := f.bodies[0]["p"+Suffix]
		o := obj(temp["options"])
		if !IsRun("p--figures", temp) || o["figures_node_1"] != "node-1" || o["build"] != nil || o["ctx"] != "4096" || obj(temp["engines"])["llama"] != "b2" || temp["aliases"] != nil {
			t.Errorf("the temporary profile: %v", temp)
		}
		if !slices.Equal(f.loads, []string{"p--figures"}) || !slices.Equal(f.taken, f.loads) || f.nImport != 2 || out.Revision != 9 {
			t.Errorf("loads %v, withdrawn %v, %d imports, revision %d", f.loads, f.taken, f.nImport, out.Revision)
		}
		if out.Applied != apply || out.Made != "b1" || out.HostProcessMiB != 900 || out.HostRAMMiB != 1000 {
			t.Errorf("%+v", out)
		}
		i := slices.IndexFunc(out.Options, func(c Change) bool { return c.Option == "device_mib" })
		if c := out.Options[i]; text(c.Old) != "4900" || text(c.New) != "5000" {
			t.Errorf("device_mib %v", c)
		}
		if !apply {
			f.none(t, oneProfile())
			continue
		}
		p := f.profiles["p"]
		o = obj(p["options"])
		for k, want := range map[string]string{"device_mib": "5000", "buffers_mib": "4600", "ckpt_cell_mib": "50.25", "figures_build": "b2",
			"figures_digests": "d2", "figures_for": "00112233aabbccdd", "ram_mib": "1000", "node": "node-1", "build": ""} {
			if text(o[k]) != want {
				t.Errorf("%s = %q, want %q", k, text(o[k]), want)
			}
		}
		if obj(p["engines"])["llama"] != "b2" || p["description"] != "Script twin of x (llama build b2)." || p["script"] != profiles.Single {
			t.Errorf("p: %v %v", p["engines"], p["description"])
		}
		f.none(t, p)
	}
}

// A script from before figures_for refuses unknown options: it is left out.
func TestRunOldScript(t *testing.T) {
	f := newFake(failed(answer))
	f.profiles["p"]["script"] = strings.ReplaceAll(profiles.Single, `"figures_for"`, `"figures_4"`)
	out, err := Run(t.Context(), f, in(true))
	if err != nil {
		t.Fatal(err)
	}
	if o := obj(f.profiles["p"]["options"]); o["figures_for"] != nil || text(o["device_mib"]) != "5000" || !strings.Contains(fmt.Sprint(out.Notes), "from before figures_for") {
		t.Errorf("%v %v", o, out.Notes)
	}
}

// Whatever goes wrong: p is as it was and P--figures is gone.
func TestRunFailures(t *testing.T) {
	for name, c := range map[string]struct {
		plans []map[string]any
		set   func(f *fakeAPI, in *In)
		want  string
	}{
		"the tool failed":  {[]map[string]any{waits("x"), failed("probe llama llama-fit-params: exit status 1")}, nil, "exit status 1"},
		"unreadable":       {[]map[string]any{failed("figures: {")}, nil, "cannot be read"},
		"another build":    {[]map[string]any{failed(strings.Replace(answer, `"b2"`, `"b9"`, 1))}, nil, "of build b9, not b2"},
		"never":            {[]map[string]any{waits("node-1 is held by q")}, func(_ *fakeAPI, in *In) { in.Wait = 20 * time.Millisecond }, "the last reason: node-1 is held by q"},
		"load refused":     {[]map[string]any{waits("x")}, func(f *fakeAPI, _ *In) { f.refuse = true }, "does not take the request"},
		"import lost":      {nil, func(f *fakeAPI, _ *In) { f.onImport = lostAnswer(f) }, "connection reset"},
		"a load plan":      {[]map[string]any{{"action": "start"}}, nil, "the measurement failed (start)"},
		"two parts of one": {[]map[string]any{failed(strings.Replace(answer, `"parts":[`, `"parts":[{"total_mib":1},`, 1))}, nil, "2 part(s)"},
	} {
		t.Run(name, func(t *testing.T) {
			f, in := newFake(c.plans...), in(true)
			if c.set != nil {
				c.set(f, &in)
			}
			_, err := Run(t.Context(), f, in)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%v, want %q", err, c.want)
			}
			f.none(t, oneProfile())
		})
	}
}

// lostAnswer: the first import is written and its answer lost.
func lostAnswer(f *fakeAPI) func(int) error {
	return func(n int) error {
		if n > 1 {
			return nil
		}
		f.rev++
		f.profiles = maps.Clone(f.profiles)
		f.profiles["p"+Suffix] = map[string]any{"kind": "script", "stage": "test", "script": profiles.Figures}
		return errors.New("connection reset")
	}
}

func TestRunRefusals(t *testing.T) {
	run := map[string]any{"kind": "script", "stage": "test", "script": profiles.Figures}
	for name, c := range map[string]struct {
		set  func(f *fakeAPI, in *In)
		want string
	}{
		"no profile":     {func(_ *fakeAPI, in *In) { in.Profile = "z" }, "no profile z"},
		"kind llama":     {func(_ *fakeAPI, in *In) { in.Profile = "q" }, "not kind script"},
		"a run itself":   {func(f *fakeAPI, in *In) { f.profiles["p--figures"] = run; in.Profile = "p--figures" }, "named as a figures run"},
		"no nodes":       {func(f *fakeAPI, _ *In) { delete(obj(f.profiles["p"]["options"]), "node") }, "name no node"},
		"in progress":    {func(f *fakeAPI, _ *In) { f.profiles["p--figures"] = run; f.status = queueOf("p--figures") }, "When that request has ended (at the latest after queue_timeout), run this again: it removes p--figures"},
		"not the tool's": {func(f *fakeAPI, _ *In) { f.profiles["p--figures"] = oneProfile() }, "not this tool's to replace"},
		"conflict":       {func(f *fakeAPI, _ *In) { f.onImport = func(int) error { f.rev++; return nil } }, "configuration changed"},
	} {
		t.Run(name, func(t *testing.T) {
			f, in := newFake(failed(answer)), in(true)
			c.set(f, &in)
			was := maps.Clone(f.profiles)
			if _, err := Run(t.Context(), f, in); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%v, want %q", err, c.want)
			}
			if len(f.bodies) != 0 || len(f.loads) != 0 || !maps.EqualFunc(was, f.profiles, same) {
				t.Errorf("a refusal wrote: %v", f.profiles)
			}
		})
	}
}

func queueOf(names ...string) map[string]any {
	var q []any
	for _, n := range names {
		q = append(q, map[string]any{"profile": n})
	}
	return map[string]any{"queue": q}
}

// Leftovers go in the run's first import; a run in progress and a profile
// that only has the name stay.
func TestRunRemovesLeftovers(t *testing.T) {
	left := func() map[string]any {
		return map[string]any{"kind": "script", "stage": "test", "script": profiles.Figures}
	}
	f := newFake(failed(answer))
	f.profiles["p--figures"], f.profiles["a--figures"], f.profiles["b--figures"], f.profiles["c--figures"] = left(), left(), left(), oneProfile()
	f.status = queueOf("b--figures")
	out, err := Run(t.Context(), f, in(false))
	if err != nil {
		t.Fatal(err)
	}
	if obj(f.bodies[0]["p--figures"]["options"])["figures_node_1"] != "node-1" || f.bodies[0]["a--figures"] != nil {
		t.Errorf("after the first import: %v", f.bodies[0])
	}
	if f.profiles["b--figures"] == nil || f.profiles["c--figures"] == nil || len(out.Notes) != 4 || !strings.Contains(fmt.Sprint(out.Notes), "a request for b--figures is still queued") {
		t.Errorf("notes %q", out.Notes)
	}
	f.none(t, oneProfile())
}

// A leftover of another version of the tool has another script text: its
// name, stage and marker line tell it. Without one of them it is somebody's.
func TestRunRemovesAnotherVersionsLeftover(t *testing.T) {
	other := func() map[string]any {
		return map[string]any{"kind": "script", "stage": "test", "script": Marker + "\n# another version\ndef plan(req, fleet):\n    fail(\"measuring\")\n"}
	}
	for _, name := range []string{"p--figures", "a--figures"} {
		f := newFake(failed(answer))
		f.profiles[name] = other()
		out, err := Run(t.Context(), f, in(false))
		if err != nil || f.profiles[name] != nil || !strings.Contains(fmt.Sprint(out.Notes), "removed "+name) {
			t.Errorf("%s: %v, left %v", name, err, f.profiles[name] != nil)
		}
	}
	for what, change := range map[string]func(map[string]any){
		"stage":  func(p map[string]any) { p["stage"] = "production" },
		"kind":   func(p map[string]any) { p["kind"] = "llama" },
		"marker": func(p map[string]any) { p["script"] = strings.Replace(str(p["script"]), "twin-figures-run", "mine", 1) },
	} {
		p := other()
		change(p)
		if IsRun("p--figures", p) || !IsRun("p--figures", other()) || IsRun("p", other()) {
			t.Errorf("a profile with another %s counts as a run's", what)
		}
	}
	if !strings.HasPrefix(profiles.Figures, Marker+"\n") {
		t.Error("figures.star does not begin with the marker line")
	}
}

// A queued leftover stops the run; once its request has ended, the next run
// removes it and measures.
func TestRunQueuedLeftoverThenEnded(t *testing.T) {
	f := newFake(failed(answer))
	f.profiles["p--figures"] = map[string]any{"kind": "script", "stage": "test", "script": profiles.Figures}
	f.status = queueOf("p--figures")
	if _, err := Run(t.Context(), f, in(true)); err == nil || f.nImport != 0 || f.profiles["p--figures"] == nil {
		t.Fatalf("%v after %d imports", err, f.nImport)
	}
	f.status = map[string]any{}
	if _, err := Run(t.Context(), f, in(false)); err != nil {
		t.Fatal(err)
	}
	f.none(t, oneProfile())
}

// A measured need below the one the profile has: the higher one stays,
// unless that was for other programs or other inputs. Both are said.
func TestRunLowerFigure(t *testing.T) {
	for name, c := range map[string]struct {
		set  map[string]any // the profile's options
		want string         // device_mib written
		bufs string
		note string
	}{
		"same build, copied from a plan": {map[string]any{"figures_digests": "plat=d2"}, "5120", "4500", "device_mib stays 5120 MiB: 5000 were measured, 120 less"},
		"nothing recorded":               {nil, "5120", "4500", "device_mib stays 5120 MiB"},
		"a platform the build lacks":     {map[string]any{"figures_digests": "plat=d2,old=d0"}, "5120", "4500", "stays"},
		"the same inputs":                {map[string]any{"figures_digests": "plat=d2", "figures_for": "00112233aabbccdd"}, "5120", "4500", "stays"},
		"other programs":                 {map[string]any{"figures_digests": "plat=d1"}, "5000", "4600", "device_mib goes DOWN by 120 MiB, 5120 -> 5000: the old figure was for a build with other programs"},
		"other inputs":                   {map[string]any{"figures_digests": "plat=d2", "figures_for": "ffffffffffffffff"}, "5000", "4600", "other inputs"},
	} {
		for _, apply := range []bool{false, true} {
			f, x := newFake(failed(answer)), in(apply)
			x.Digests = "plat=d2"
			o := obj(f.profiles["p"]["options"])
			o["device_mib"] = "5120"
			maps.Copy(o, c.set)
			out, err := Run(t.Context(), f, x)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, ch := range out.Options {
				got[ch.Option] = text(ch.New)
			}
			if got["device_mib"] != c.want || got["buffers_mib"] != c.bufs || !strings.Contains(fmt.Sprint(out.Notes), c.note) {
				t.Errorf("%s: device_mib %s, buffers %s, notes %q", name, got["device_mib"], got["buffers_mib"], out.Notes)
			}
			if w := obj(f.profiles["p"]["options"]); apply && text(w["device_mib"]) != c.want || !apply && text(w["device_mib"]) != "5120" {
				t.Errorf("%s: apply %v wrote %v", name, apply, w["device_mib"])
			}
		}
	}
	// per part of a split
	now := map[string]any{"device_mib_1": int64(10), "device_mib_2": int64(30)}
	notes := keepHigher(map[string]any{"device_mib_1": "12", "device_mib_2": "20"}, now, "")
	if text(now["device_mib_1"]) != "12" || text(now["device_mib_2"]) != "30" || len(notes) != 1 || !strings.HasPrefix(notes[0], "device_mib_1 stays 12 MiB") {
		t.Errorf("%v %q", now, notes)
	}
}

// p changed while it was measured: the edit stays, the figures are not
// written. Another profile's edit is no obstacle.
func TestRunProfileChangedMeanwhile(t *testing.T) {
	for _, which := range []string{"p", "q"} {
		f := newFake(waits("x"), failed(answer))
		f.onPlan = func(n int) {
			if n == 1 {
				f.profiles[which] = maps.Clone(f.profiles[which])
				f.profiles[which]["stage"] = "production"
				f.rev++
			}
		}
		_, err := Run(t.Context(), f, in(true))
		if which == "p" && (err == nil || !strings.Contains(err.Error(), "p was changed while its figures were measured")) || which == "q" && err != nil {
			t.Errorf("%s changed: %v", which, err)
		}
		if f.profiles["p--figures"] != nil || f.profiles[which]["stage"] != "production" || (obj(f.profiles["p"]["engines"])["llama"] == "b2") != (which == "q") {
			t.Errorf("%s changed: %v", which, f.profiles)
		}
	}
}

// Another writer between the last read and the last import: read again.
func TestRunFinishRetries(t *testing.T) {
	f := newFake(failed(answer))
	f.onImport = func(n int) error {
		if n == 2 {
			f.rev++
		}
		return nil
	}
	if out, err := Run(t.Context(), f, in(true)); err != nil || !out.Applied || f.nImport != 3 {
		t.Fatalf("%+v %v after %d imports", out, err, f.nImport)
	}
}

// An interrupt still takes the request back and removes the profile; when
// that fails, the error says so and that the leftover never loads.
func TestRunInterrupted(t *testing.T) {
	for _, stuck := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		f := newFake(waits("x"))
		f.onPlan = func(n int) {
			if n == 3 {
				cancel()
			}
		}
		if stuck {
			defer func(w time.Duration) { finishWait = w }(finishWait)
			finishWait = 20 * time.Millisecond
			f.onImport = func(n int) error {
				if n > 1 {
					return errors.New("no route")
				}
				return nil
			}
		}
		_, err := Run(ctx, f, in(true))
		if !errors.Is(err, context.Canceled) || !slices.Equal(f.taken, []string{"p--figures"}) {
			t.Errorf("%v, withdrawn %v", err, f.taken)
		}
		if stuck {
			if !strings.Contains(err.Error(), "p--figures COULD NOT BE REMOVED (no route)") || !strings.Contains(err.Error(), "never loads a model") {
				t.Errorf("%v", err)
			}
			continue
		}
		f.none(t, oneProfile())
	}
}

// The request is asked again only when it is gone, and not at every look.
func TestRunAsksAgain(t *testing.T) {
	defer func(w time.Duration) { askEvery = w }(askEvery)
	f := newFake(waits("a"), waits("b"), waits("a"), waits("b"), failed(answer))
	if _, err := Run(t.Context(), f, in(false)); err != nil || len(f.loads) != 1 {
		t.Errorf("%v, %d loads within askEvery", err, len(f.loads))
	}
	askEvery = 0
	f = newFake(waits("a"), waits("a"), waits("b"), waits("a"), failed(answer))
	f.onPlan = func(n int) { // queued from the second look on, gone at the fourth
		f.status = map[string]any{}
		if n == 2 || n == 3 {
			f.status = queueOf("p--figures")
		}
	}
	var said []string
	x := in(false)
	x.Say = func(s string) { said = append(said, s) }
	if _, err := Run(t.Context(), f, x); err != nil || len(f.loads) != 2 {
		t.Errorf("%v, %d loads, want the first and one more", err, len(f.loads))
	}
	if len(said) != 2 { // a and b, each once
		t.Errorf("said %q", said)
	}
}

// The run's CL table: the profile's own, engine_settings.llama over it when
// its script lays them over, the settings in force for the rest.
func TestRunSettings(t *testing.T) {
	c, _ := newFake().Config(t.Context())
	c.Settings["ctx_checkpoints"], c.Settings["host_overhead_mib"] = 7, 2000
	c.EngineSettings = map[string]any{"cache_ram_mib": 512}
	p := oneProfile()
	p["script"] = strings.Replace(profiles.Single, `"ctx_checkpoints": 32`, `"ctx_checkpoints": 11`, 1)
	if p["script"] == profiles.Single {
		t.Fatal("no ctx_checkpoints in single.star's table")
	}
	p["script"] = strings.Replace(str(p["script"]), "    \"host_overhead_mib\": 1024,\n", "", 1) // one its table does not have
	src, err := script(p, c)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"ctx_checkpoints": 11,`, `"cache_ram_mib": 512,`, `"host_overhead_mib": 2000,`} {
		if !strings.Contains(src, want) {
			t.Errorf("no %s in the run's script", want)
		}
	}
	if !IsRun("p--figures", map[string]any{"kind": "script", "stage": "test", "script": src}) {
		t.Error("the run's script is not known as one")
	}
}

// The same from a scheduler whose cluster settings no longer have the llama
// values, for a script that reads engine_settings.llama and for one from
// before it did, which is measured on its own table or not at all.
func TestRunSettingsWithoutClusterSettings(t *testing.T) {
	c := &Config{Settings: map[string]any{"margin_measured_mib": 64.0, "max_pool": 4.0},
		EngineSettings: map[string]any{"ctx_checkpoints": 7, "host_lazy_resident_mib": 900}}
	p := oneProfile()
	p["script"] = profiles.Split
	src, err := script(p, c)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"ctx_checkpoints": 7,`, `"margin_measured_mib": 64,`, `"host_lazy_resident_mib": 900,`, `"device_overhead_mib": 128,`} {
		if !strings.Contains(src, want) {
			t.Errorf("no %s in the run's script", want)
		}
	}
	old := strings.Replace(profiles.Split, "cl = cluster_settings(CL)", "cl = CL", 1)
	p["script"] = old
	if _, err := script(p, c); err == nil || !strings.Contains(err.Error(), "does not read engine_settings.llama, and the two differ (ctx_checkpoints is 7 there and 32 in the table)") {
		t.Errorf("an old split.star with another value: %v", err)
	}
	p["script"] = strings.Replace(old, `"ctx_checkpoints": 32`, `"ctx_checkpoints": 7`, 1)
	if src, err := script(p, c); err != nil || !strings.Contains(src, `"ctx_checkpoints": 7,`) {
		t.Errorf("an old split.star with the same value: %v", err)
	}
}

func groupNode(id string, set func(*Node)) Node {
	n := Node{ID: id, Name: "name-" + id, Platform: "plat", Device: "Vulkan0", Backend: "vulkan", DeviceMiB: 14000, Shared: true, Hosts: true, HostLast: true, Takes: true}
	if set != nil {
		set(&n)
	}
	return n
}

func TestPick(t *testing.T) {
	anyHost := map[string]any{"group_platform": "plat", "workers": "1", "host_from_group": "true"}
	named := map[string]any{"group_platform": "plat", "workers": "2", "host": "name-a"}
	abc := []Node{groupNode("c", nil), groupNode("a", nil), groupNode("b", nil), groupNode("x", func(n *Node) { n.Platform = "other" })}
	with := func(set func(*Node)) []Node {
		return []Node{groupNode("a", nil), groupNode("b", set), groupNode("c", nil)}
	}
	for name, c := range map[string]struct {
		opts  map[string]any
		nodes []Node
		busy  map[string]bool
		want  string // the nodes, or a part of the refusal
	}{
		"one":                 {map[string]any{"node": "n"}, nil, nil, "n"},
		"split":               {map[string]any{"node_1": "m", "node_2": "n"}, nil, nil, "m,n"},
		"none":                {map[string]any{"node_1": "m"}, nil, nil, "name no node"},
		"any host":            {anyHost, abc, nil, "a,b"},
		"free ones first":     {anyHost, abc, map[string]bool{"a": true}, "b,c"},
		"busy when needed":    {named, abc, map[string]bool{"b": true}, "name-a,c,b"},
		"one does not take":   {anyHost, with(func(n *Node) { n.Takes = false }), nil, "a,c"},
		"too few":             {named, with(func(n *Node) { n.Takes = false }), nil, "needs 2 more node(s) of platform plat, and 1 take"},
		"cannot name last":    {anyHost, []Node{groupNode("a", func(n *Node) { n.HostLast = false }), groupNode("b", nil)}, nil, "b,a"},
		"no host":             {anyHost, []Node{groupNode("a", func(n *Node) { n.Hosts = false })}, nil, "can host"},
		"another device":      {anyHost, with(func(n *Node) { n.Device = "Vulkan1" }), nil, "different kinds"},
		"its own memory":      {anyHost, with(func(n *Node) { n.Shared = false }), nil, "different kinds"},
		"another size":        {anyHost, with(func(n *Node) { n.DeviceMiB = 12000 }), nil, "different sizes"},
		"nearly the same":     {anyHost, with(func(n *Node) { n.DeviceMiB = 13900 }), nil, "a,b"},
		"the host may differ": {named, []Node{groupNode("a", func(n *Node) { n.DeviceMiB = 64000 }), groupNode("b", nil), groupNode("c", nil)}, nil, "name-a,b,c"},
		"workers":             {map[string]any{"group_platform": "plat", "workers": "x"}, abc, nil, "not a whole number"},
		"host missing":        {map[string]any{"group_platform": "plat", "workers": "1"}, abc, nil, "neither host nor"},
	} {
		got, err := Pick(c.opts, c.nodes, c.busy)
		if err != nil && !strings.Contains(err.Error(), c.want) || err == nil && strings.Join(got, ",") != c.want {
			t.Errorf("%s: %v %v, want %s", name, got, err, c.want)
		}
	}
}
