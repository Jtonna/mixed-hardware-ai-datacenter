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

// The model test: one live test per model file and llama build. `twin test
// P` loads P, sends one message, checks the answer, unloads, and checks the
// scheduler's event history for a clean load on the planned node and a clean
// unload. What needs no load is checked first (testTarget).

const modelTestFormat = "twin-model-test/1"

// ModelTest is one line of the model test file.
type ModelTest struct {
	Format string `json:"format"`
	Twin   string `json:"twin"` // the profile loaded; the name is from the first version of the file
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

// testTarget refuses the script profile name unless it can be tested: pinned to
// a build whose library is this tool's, with figures that hold for it. It
// returns its model file.
func testTarget(ctx context.Context, c *Client, cfg *Config, eng Engines, name string) (model string, err error) {
	body := cfg.Profiles[name]
	switch {
	case body == nil:
		return "", refuse("no profile %s", name)
	case kindOf(body) != "script":
		return "", refuse("%s is kind %s: twin test loads a kind: script profile", name, kindOf(body))
	}
	build, opts := str(obj(body["engines"])["llama"]), obj(body["options"])
	if build == "" {
		return "", refuse("%s pins no llama build", name)
	}
	made, recorded := str(opts["figures_build"]), str(opts["figures_digests"])
	if made == "" || recorded == "" {
		return "", refuse("%s has no figures yet: run twin figures %s --apply", name, name)
	}
	programs, ok := eng.Builds[build]
	if !ok {
		return "", refuse("llama build %s is not in the engine store", build)
	}
	if ok, why := figuresHold(recorded, programs, made, build); !ok {
		return "", refuse("%s: run twin figures %s --apply", why, name)
	}
	if err := sameLibrary(ctx, c, build); err != nil {
		return "", err
	}
	return str(opts["model"]), nil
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
			out = append(out, fmt.Sprintf("the plan puts it on %v, the history names %v", nodes, load.Nodes))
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

// RunModelTest loads the script profile name (testTarget), sends the one
// message, unloads it and judges the run. An error means the test did not run,
// or could not be judged: nothing is recorded. The tool never evicts: a busy
// node or a queue stops it before the load.
//
// From the load request on, every way out goes through leaveNothing
// (cleanup.go), with a context an interrupt (ctx ending) does not end.
func RunModelTest(ctx context.Context, c *Client, ld Loader, name string, now func() time.Time) (*ModelTest, error) {
	cfg, err := c.ConfigNow(ctx)
	if err != nil {
		return nil, err
	}
	eng, err := c.Engines(ctx, "llama")
	if err != nil {
		return nil, err
	}
	model, err := testTarget(ctx, c, cfg, eng, name)
	if err != nil {
		return nil, err
	}
	body := cfg.Profiles[name]
	build := launchBuild(body)
	mf, err := c.ModelFile(ctx, model)
	if err != nil {
		return nil, err
	}
	if _, err := loadGuard(ctx, c, name); err != nil {
		return nil, err
	}
	tp, err := c.Plan(ctx, name)
	if err != nil {
		return nil, err
	}
	// a scheduler that keeps no history cannot be judged: say so before the load
	if _, err := c.events(ctx, name, now().UnixMilli()); err != nil {
		return nil, err
	}
	var ids, names []string
	for _, r := range list(obj(tp["script"])["roles"]) {
		ids, names = append(ids, str(obj(r)["node"])), append(names, str(obj(r)["node_name"]))
	}
	if len(ids) == 0 {
		return nil, refuse("the plan of %s places nothing now", name)
	}

	platforms, err := c.Platforms(ctx)
	if err != nil {
		return nil, err
	}
	platform := platforms[ids[0]]
	if platform == "" {
		return nil, refuse("the platform of node %s is not known (GET /api/nodes): a model test counts for one platform", ids[0])
	}
	if _, err := loadGuard(ctx, c, name); err != nil {
		return nil, err
	}
	after := context.WithoutCancel(ctx) // an interrupt ends the test, not its clean-up
	refused, loadErr := ld.send(ctx, name)
	if refused {
		return nil, fmt.Errorf("the scheduler refused the load of %s, nothing was loaded: %w", name, loadErr)
	}
	mt := &ModelTest{Format: modelTestFormat, Twin: name, At: now().UTC().Format(time.RFC3339), Model: mf, Build: build, Programs: eng.Builds[build],
		Platform: platform, LibrarySHA256: toolLibrary(), Revision: cfg.Revision, TwinSHA256: bodyHash(body), Nodes: ids}
	why := func(f string, a ...any) { mt.Why = append(mt.Why, fmt.Sprintf(f, a...)) }
	var in map[string]any
	id := ""
	if loadErr == nil {
		in, id, loadErr = ld.waitReady(ctx, name)
	}
	if loadErr != nil {
		why("the load: %v", loadErr)
	} else {
		if on := instanceNodes(in); !sameSet(on, ids) {
			why("the plan puts it on %v, it runs on %v", ids, on)
		}
		if a, err := askModelTest(ctx, c, name); err != nil {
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
			ld.Say("interrupted: making sure " + name + " is unloaded, which waits for a load to finish. A second interrupt stops the tool at once and may leave it loaded")
		}
	}
	id, err = ld.leaveNothing(after, name, id)
	mt.Instance = id
	if err != nil {
		why("%v", err)
		return mt, nil
	}
	if id == "" || interrupted {
		return mt, nil // no instance and so no events, or nobody to wait for them
	}
	created, err := time.Parse(time.RFC3339, strings.TrimPrefix(id, name+"@"))
	if err != nil {
		why("the instance's created time: %v", err)
		return mt, nil
	}
	faults, learned, err := loadFaults(ctx, c, name, created, names, ld.Poll, func(e historyEvent) *Learned {
		if len(ids) != 1 {
			return nil
		}
		return learnedFrom(e, name, ids[0], body)
	})
	if err != nil {
		why("the event history: %v", err)
	}
	mt.Why, mt.Learned = append(mt.Why, faults...), learned

	// what the test is good for must have held to its end
	if after, err := c.ConfigNow(ctx); err != nil {
		why("the configuration after the test: %v", err)
	} else if bodyHash(after.Profiles[name]) != mt.TwinSHA256 {
		why("%s changed during the test", name)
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
