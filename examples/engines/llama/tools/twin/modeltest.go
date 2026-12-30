package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// The model test: one live test per model file and llama build, in place of
// the six proofs per profile. `twin test P` loads P--script, sends one
// message, checks the answer, unloads, and checks the scheduler's event
// history for a clean load on the planned node and a clean unload. `twin
// swap --model-test` then takes every profile of that model file and build.
// What needs no load is still checked for every profile, at the test and
// again at the swap (staticChecks, launchDiffs).

const modelTestFormat = "twin-model-test/1"

// ModelTest is one line of the model test file.
type ModelTest struct {
	Format string `json:"format"`
	Twin   string `json:"twin"` // the profile loaded, P--script
	At     string `json:"at"`
	// What the test is good for: this model file, this llama build with
	// these programs and this library (the tool's own).
	Model         ModelFile         `json:"model"`
	Build         string            `json:"build"`
	Programs      map[string]string `json:"programs"` // the build's platform digests
	Platform      string            `json:"platform"` // of the node it ran on: only that platform's programs ran
	LibrarySHA256 string            `json:"library_sha256"`
	// What was run.
	Revision   int64           `json:"revision"`
	TwinSHA256 string          `json:"twin_sha256"`
	Nodes      []string        `json:"nodes"`    // where the plan puts the twin
	Instance   string          `json:"instance"` // instanceID
	Answer     ModelTestAnswer `json:"answer"`   // the one request
	// Learned is what the load's log taught the twin, more than was
	// projected: a note, not a fault (learned.go).
	Learned *Learned `json:"learned,omitempty"`
	Pass    bool     `json:"pass"`
	Why     []string `json:"why,omitempty"` // why it did not pass
}

// ModelTestAnswer is the answer to modelTestMessage.
type ModelTestAnswer struct {
	Content          string   `json:"content"`
	FinishReason     string   `json:"finish_reason"`
	CompletionTokens int64    `json:"completion_tokens"`
	DecodeTokPerS    *float64 `json:"decode_tok_per_s"`
}

// ModelFile is a model file as the scheduler's catalog knows it. No route
// gives a hash of its content, so its size and modification time stand for
// it.
type ModelFile struct {
	File       string `json:"file"`
	SizeBytes  int64  `json:"size_bytes"`
	ModifiedMS int64  `json:"modified_ms"`
}

// ModelFile is GET /api/models/{file}.
func (c *Client) ModelFile(ctx context.Context, file string) (ModelFile, error) {
	var v struct {
		File      string `json:"file"`
		Exists    bool   `json:"exists"`
		SizeBytes int64  `json:"size_bytes"`
		AddedAt   int64  `json:"added_at"`
	}
	var parts []string
	for _, s := range strings.Split(file, "/") {
		parts = append(parts, url.PathEscape(s))
	}
	err := c.Do(ctx, "GET", "/api/models/"+strings.Join(parts, "/"), nil, nil, nil, &v)
	var ae *APIError
	switch {
	case errors.As(err, &ae) && ae.Status == http.StatusNotFound:
		return ModelFile{}, refuse("the scheduler knows no model file %s", file)
	case err != nil:
		return ModelFile{}, fmt.Errorf("the model file %s: %w", file, err)
	case v.File != file:
		return ModelFile{}, refuse("asked for the model file %s, the scheduler answered for %q", file, v.File)
	case !v.Exists || v.SizeBytes <= 0 || v.AddedAt <= 0:
		return ModelFile{}, refuse("the model file %s does not exist, or its size or time is not known", file)
	}
	return ModelFile{File: file, SizeBytes: v.SizeBytes, ModifiedMS: v.AddedAt}, nil
}

// staticChecks refuses n's twin unless it is, but for its description and
// stage, exactly what make would write now on the build it pins: the script
// with the settings now in its table, every option, and Go's figures now.
// The split of a group twin of an automatic placement is its own, whatever
// Go would split now (shareNote).
// The pinned build must carry the tool's library.
func staticChecks(ctx context.Context, c *Client, cfg *Config, eng Engines, n string) error {
	if _, swapped := cfg.Profiles[n+LlamaSuffix]; swapped || kindOf(cfg.Profiles[n]) == "script" {
		return refuse("%s is already swapped", n)
	}
	_, res, err := refreshOne(ctx, c, cfg.Export, cfg.Settings, eng, n, MakeIn{NLayer: -1, KeepSplit: true, EngineSettings: cfg.EngineSettings})
	if err != nil {
		return err
	}
	if res.action != "unchanged" {
		return refuse("the figures of %s%s are not Go's now: run twin make --refresh for it", n, TwinSuffix)
	}
	return nil
}

// modelTestMessage is the one message of a model test, and modelTestWord
// what a sensible answer to it holds. modelTestTokens caps the answer,
// thinking included: a model still going there does not pass.
const (
	modelTestMessage = "What is the capital of France, and which river runs through it? Answer in two sentences."
	modelTestWord    = "Paris"
	modelTestTokens  = 4096
)

// answerFaults says what is wrong with an answer, nil when it is sensible.
func answerFaults(a ModelTestAnswer) []string {
	var out []string
	if a.FinishReason != "stop" {
		out = append(out, fmt.Sprintf("the answer ended with finish_reason %q, not stop", a.FinishReason))
	}
	words := strings.FieldsFunc(strings.ToLower(a.Content), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	if len(words) == 0 {
		return append(out, "the answer is empty")
	}
	if !slices.Contains(words, strings.ToLower(modelTestWord)) {
		out = append(out, "the answer does not name "+modelTestWord)
	}
	if len(words) < 3 {
		out = append(out, fmt.Sprintf("the answer has %d word(s)", len(words)))
	}
	count := map[string]int{}
	for _, w := range words {
		if count[w]++; len(words) >= 10 && count[w]*2 > len(words) {
			return append(out, fmt.Sprintf("the answer says %q over and over", w))
		}
	}
	return out
}

// historyEvent is an event of GET /api/history.
type historyEvent struct {
	Ts          int64          `json:"ts"`
	Type        string         `json:"type"`
	Severity    string         `json:"severity"`
	Nodes       []string       `json:"nodes"`
	InstanceKey string         `json:"instance_key"`
	Summary     string         `json:"summary"`
	Data        map[string]any `json:"data"`
}

// events are profile's history events from since (unix ms) on, oldest first.
func (c *Client) events(ctx context.Context, profile string, since int64) ([]historyEvent, error) {
	var v struct {
		Events  []historyEvent `json:"events"`
		History string         `json:"history"`
	}
	q := url.Values{"profile": {profile}, "since": {strconv.FormatInt(since, 10)}, "order": {"asc"}, "limit": {"2000"}}
	if err := c.Do(ctx, "GET", "/api/history", q, nil, nil, &v); err != nil {
		return nil, err
	}
	if v.History != "on" {
		return nil, fmt.Errorf("the scheduler keeps no event history: a load cannot be checked")
	}
	return v.Events, nil
}

// historyWait is how long the unload's event may take to appear.
var historyWait = 30 * time.Second

// loadFaults reads the events of the twin's instance created at created: it
// loaded cleanly on nodes (their names) and was unloaded cleanly, and no
// event of it is a warning or an error. nil when all holds. One warning is
// no fault: learns reads it, and what it taught is returned.
func loadFaults(ctx context.Context, c *Client, twin string, created time.Time, nodes []string, poll time.Duration, learns func(historyEvent) *Learned) ([]string, *Learned, error) {
	deadline := time.Now().Add(historyWait)
	for {
		evs, err := c.events(ctx, twin, created.UnixMilli())
		if err != nil {
			return nil, nil, err
		}
		var load, unload *historyEvent
		for i := range evs {
			switch e := &evs[i]; {
			case e.Type == "loadFinished" && load == nil:
				load = e
			case e.Type == "instanceUnloaded" && load != nil && e.InstanceKey == load.InstanceKey && unload == nil:
				unload = e
			}
		}
		if (load == nil || unload == nil) && time.Now().Before(deadline) {
			if err := sleep(ctx, poll); err != nil {
				return nil, nil, err
			}
			continue
		}
		if load == nil {
			return []string{"the history has no loadFinished event of the load"}, nil, nil
		}
		var learned *Learned
		var out []string
		if o := str(load.Data["outcome"]); o != "ready" {
			out = append(out, fmt.Sprintf("the load finished with outcome %q (%s)", o, load.Summary))
		}
		if !sameSet(load.Nodes, nodes) {
			out = append(out, fmt.Sprintf("the plan puts the twin on %v, the history names %v", nodes, load.Nodes))
		}
		switch {
		case unload == nil:
			out = append(out, "the history has no instanceUnloaded event of the load")
		default:
			if r := str(unload.Data["reason"]); r != "api" {
				out = append(out, fmt.Sprintf("it was unloaded with reason %q, not by this test (api)", r))
			}
			if unload.Data["ended_normally"] != true {
				out = append(out, "it did not end normally: "+unload.Summary)
			}
		}
		for _, e := range evs {
			if e.Severity != "info" && (e.InstanceKey == "" || e.InstanceKey == load.InstanceKey) {
				if l := learns(e); l != nil && learned == nil && unload != nil && e.Ts <= unload.Ts {
					learned = l
					continue
				}
				out = append(out, fmt.Sprintf("%s event %s: %s", e.Severity, e.Type, e.Summary))
			}
		}
		return out, learned, nil
	}
}

func sameSet(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(slices.Compact(x), slices.Compact(y))
}

// RunModelTest loads name's twin, sends the one message, unloads it and
// judges the run. An error means the test did not run, or could not be
// judged: nothing is recorded. The tool never evicts: a busy node or a
// queue stops it before the load.
//
// From the load request on, every way out goes through leaveNothing
// (cleanup.go), with a context an interrupt (ctx ending) does not end.
//
// earlier are the model tests made before: what one of them taught this twin
// is accepted in the plan comparison.
func RunModelTest(ctx context.Context, c *Client, ld Loader, name string, now func() time.Time, earlier []ModelTest) (*ModelTest, error) {
	cfg, err := c.ConfigNow(ctx)
	if err != nil {
		return nil, err
	}
	eng, err := c.Engines(ctx, "llama")
	if err != nil {
		return nil, err
	}
	if err := staticChecks(ctx, c, cfg, eng, name); err != nil {
		return nil, err
	}
	twin := name + TwinSuffix
	body := cfg.Profiles[twin]
	build := launchBuild(body)
	mf, err := c.ModelFile(ctx, str(cfg.Profiles[name]["model"]))
	if err != nil {
		return nil, err
	}
	if _, err := loadGuard(ctx, c, twin); err != nil {
		return nil, err
	}
	po, err := comparedPlans(ctx, c, []string{name}, true, earlier)
	if err != nil {
		return nil, err
	}
	if !po.Equal {
		return nil, refuse("the plans of %s and %s differ: %s", name, twin, planFields(po.Profiles[0]))
	}
	tp, err := c.Plan(ctx, twin)
	if err != nil {
		return nil, err
	}
	// a scheduler that keeps no history cannot be judged: say so before the load
	if _, err := c.events(ctx, twin, now().UnixMilli()); err != nil {
		return nil, err
	}
	var ids, names []string
	for _, r := range list(obj(tp["script"])["roles"]) {
		ids, names = append(ids, str(obj(r)["node"])), append(names, str(obj(r)["node_name"]))
	}

	platforms, err := c.Platforms(ctx)
	if err != nil {
		return nil, err
	}
	platform := platforms[ids[0]]
	if platform == "" {
		return nil, refuse("the platform of node %s is not known (GET /api/nodes): a model test counts for one platform", ids[0])
	}
	if _, err := loadGuard(ctx, c, twin); err != nil {
		return nil, err
	}
	after := context.WithoutCancel(ctx) // an interrupt ends the test, not its clean-up
	refused, loadErr := ld.send(ctx, twin)
	if refused {
		return nil, fmt.Errorf("the scheduler refused the load of %s, nothing was loaded: %w", twin, loadErr)
	}
	mt := &ModelTest{Format: modelTestFormat, Twin: twin, At: now().UTC().Format(time.RFC3339), Model: mf, Build: build, Programs: eng.Builds[build],
		Platform: platform, LibrarySHA256: toolLibrary(), Revision: cfg.Revision, TwinSHA256: bodyHash(body), Nodes: ids}
	why := func(f string, a ...any) { mt.Why = append(mt.Why, fmt.Sprintf(f, a...)) }
	var in map[string]any
	id := ""
	if loadErr == nil {
		in, id, loadErr = ld.waitReady(ctx, twin)
	}
	if loadErr != nil {
		why("the load: %v", loadErr)
	} else {
		if on := instanceNodes(in); !sameSet(on, ids) {
			why("the plan puts the twin on %v, it runs on %v", ids, on)
		}
		if a, err := askModelTest(ctx, c, twin); err != nil {
			why("the request: %v", err)
		} else {
			mt.Answer = *a
			mt.Why = append(mt.Why, answerFaults(*a)...)
		}
	}
	interrupted := ctx.Err() != nil
	if interrupted {
		why("interrupted")
		if ld.Say != nil {
			ld.Say("interrupted: making sure " + twin + " is unloaded, which waits for a load to finish. A second interrupt stops the tool at once and may leave it loaded")
		}
	}
	id, err = ld.leaveNothing(after, twin, id)
	mt.Instance = id
	if err != nil {
		why("%v", err)
		return mt, nil
	}
	if id == "" || interrupted {
		return mt, nil // no instance and so no events, or nobody to wait for them
	}
	created, err := time.Parse(time.RFC3339, strings.TrimPrefix(id, twin+"@"))
	if err != nil {
		why("the instance's created time: %v", err)
		return mt, nil
	}
	faults, learned, err := loadFaults(ctx, c, twin, created, names, ld.Poll, func(e historyEvent) *Learned {
		if len(ids) != 1 {
			return nil
		}
		return learnedFrom(e, twin, ids[0], body)
	})
	if err != nil {
		why("the event history: %v", err)
	}
	mt.Why, mt.Learned = append(mt.Why, faults...), learned

	// what the test is good for must have held to its end
	if after, err := c.ConfigNow(ctx); err != nil {
		why("the configuration after the test: %v", err)
	} else if bodyHash(after.Profiles[twin]) != mt.TwinSHA256 {
		why("%s changed during the test", twin)
	}
	if after, err := c.Engines(ctx, "llama"); err != nil {
		why("the engine store after the test: %v", err)
	} else if !maps.Equal(after.Builds[build], mt.Programs) {
		why("the programs of llama build %s changed during the test", build)
	}
	if err := sameLibrary(ctx, c, build); err != nil {
		why("%v", err)
	}
	if m, err := c.ModelFile(ctx, mf.File); err != nil {
		why("the model file after the test: %v", err)
	} else if m != mf {
		why("the model file %s changed during the test", mf.File)
	}
	mt.Pass = len(mt.Why) == 0
	return mt, nil
}

// askModelTest sends the one message: no sampling field and no seed, the
// profile answers as it answers its clients.
func askModelTest(ctx context.Context, c *Client, twin string) (*ModelTestAnswer, error) {
	var v map[string]any
	req := map[string]any{"model": twin, "stream": false, "max_tokens": modelTestTokens,
		"messages": []any{map[string]any{"role": "user", "content": modelTestMessage}}}
	if err := c.Do(ctx, "POST", "/v1/chat/completions", nil, nil, req, &v); err != nil {
		return nil, err
	}
	ch := list(v["choices"])
	if len(ch) == 0 {
		return nil, errors.New("the answer has no choices")
	}
	a := &ModelTestAnswer{Content: str(obj(obj(ch[0])["message"])["content"]), FinishReason: str(obj(ch[0])["finish_reason"])}
	a.CompletionTokens, _ = num(obj(v["usage"])["completion_tokens"])
	if f, ok := fnum(obj(v["timings"])["predicted_per_second"]); ok {
		a.DecodeTokPerS = &f
	}
	return a, nil
}

// readModelTests reads a model test file, oldest line first.
func readModelTests(file string) ([]ModelTest, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []ModelTest
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for line := 1; sc.Scan(); line++ {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var m ModelTest
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil || m.Format != modelTestFormat {
			return nil, fmt.Errorf("%s:%d: not a model test line", file, line)
		}
		out = append(out, m)
	}
	return out, sc.Err()
}

// modelTests are the model tests a swap may take its profiles on.
type modelTests struct {
	file      string
	tests     []ModelTest
	eng       Engines
	platforms map[string]string // by node id
}

// covers refuses n unless the newest model test of its model file, its build
// and the platform it is planned on passed and still counts, and every check of n that needs no load holds
// (the plans and the launch are compared by the swap's recheck, on the
// revision it imports over). It returns the test and the node n is planned
// on. A test on another platform does not count: it ran other programs of
// the build.
func (m *modelTests) covers(ctx context.Context, c *Client, cfg *Config, n string) (*ModelTest, string, error) {
	twin, ok := cfg.Profiles[n+TwinSuffix]
	if !ok {
		return nil, "", refuse("no kind: script twin %s%s", n, TwinSuffix)
	}
	file, build := str(cfg.Profiles[n]["model"]), launchBuild(twin)
	var mine []*ModelTest // of the file and build, on any platform
	for i := range m.tests {
		if x := &m.tests[i]; x.Model.File == file && x.Build == build {
			mine = append(mine, x)
		}
	}
	if len(mine) == 0 {
		return nil, "", refuse("%s has no model test of %s on llama build %s: run twin test for one profile of that model", m.file, file, build)
	}
	if err := m.stopped(mine[len(mine)-1]); err != nil { // before the plan, whose own refusal says less
		return nil, "", err
	}
	tp, err := c.Plan(ctx, n+TwinSuffix)
	if err != nil {
		return nil, "", fmt.Errorf("plan of %s%s: %w", n, TwinSuffix, err)
	}
	roles := list(obj(tp["script"])["roles"])
	if len(roles) == 0 {
		return nil, "", refuse("the plan of %s%s places nothing now: cannot tell the platform it runs on", n, TwinSuffix)
	}
	node := str(obj(roles[0])["node"])
	platform := m.platforms[node]
	if platform == "" {
		return nil, "", refuse("the platform of node %s, where %s%s is planned, is not known (GET /api/nodes)", node, n, TwinSuffix)
	}
	var t *ModelTest
	var others []string
	for _, x := range mine {
		if x.Platform == platform {
			t = x // the newest line counts
		} else {
			others = append(others, fmt.Sprintf("%s on %v (%s)", x.Twin, x.Nodes, x.Platform))
		}
	}
	if t == nil {
		return nil, "", refuse("%s is planned on %s, platform %s, and %s was tested on another platform only: %s. The programs of %s have not run it: run twin test for a profile of that model on that platform too",
			n, node, platform, file, strings.Join(others, ", "), platform)
	}
	if !t.Pass {
		return nil, "", refuse("the newest model test of %s on llama build %s, platform %s (%s, %s) did not pass: %s", file, build, platform, t.Twin, t.At, strings.Join(t.Why, "; "))
	}
	if err := m.stopped(t); err != nil {
		return nil, "", err
	}
	now, err := c.ModelFile(ctx, file)
	if err != nil {
		return nil, "", err
	}
	if now != t.Model {
		return nil, "", refuse("the model file %s changed since its model test (%s): test it again", file, t.At)
	}
	return t, node, staticChecks(ctx, c, cfg, m.eng, n)
}

// stopped refuses a model test made with another library, or with other
// programs of its build, than there are now.
func (m *modelTests) stopped(t *ModelTest) error {
	if t.LibrarySHA256 != toolLibrary() {
		return refuse("the library changed since the model test of %s (%s): test it again", t.Model.File, t.At)
	}
	if !maps.Equal(t.Programs, m.eng.Builds[t.Build]) {
		return refuse("the programs of llama build %s changed since the model test of %s (%s): test it again", t.Build, t.Model.File, t.At)
	}
	return nil
}
