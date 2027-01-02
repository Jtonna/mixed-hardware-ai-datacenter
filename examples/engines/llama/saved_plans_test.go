package llama_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/libtest"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// Saved plans: the plans whose launches the tests of this package compared
// with the scheduler's own (TestHostedPlanMatchesGo, TestSingleMatchesGo,
// TestSplitMatchesGo, TestGroupSplitMatchesGo, TestGroupHostMatchesGo), so
// that they stay checked where the scheduler no longer builds such launches.
// Written with the library's saved answers (-update-library-answers,
// examples/engines/llama/libtest), after those tests passed.

const savedPlansFile = "testdata/saved_plans.json.gz"

// savedEvery: one compared plan in so many is saved, per script. It has no
// factor in common with the loops of those tests, so the saved ones go
// through every profile, shape and host kind.
const savedEvery = 7

// savedPlan is one script run and its outcome.
type savedPlan struct {
	Script string // the profile script's file, or "" with Src
	CL     string // the settings table put in it
	Src    string // the whole script, when it is a test's own
	Req    script.Request
	Nodes  []script.NodeFacts
	Plan   json.RawMessage `json:",omitempty"`
	Error  string          `json:",omitempty"`
}

var planRec struct {
	sync.Mutex
	seen map[string]int
	list []savedPlan
}

const clStart, clEnd = "\nCL = {", "\n}\n"

// cutCL is a script around its settings table.
func cutCL(src string) (head, cl, tail string, ok bool) {
	i := strings.Index(src, clStart)
	if i < 0 {
		return "", "", "", false
	}
	// a table written by literal() is one line, the scripts' own end in clEnd
	rest := src[i+1:]
	j := strings.Index(rest, "\n")
	if !strings.HasSuffix(rest[:j], "}") {
		j = strings.Index(rest, clEnd) + len(clEnd) - 1
	}
	return src[:i+1], rest[:j], rest[j:], true
}

func planOutcome(p *savedPlan, plan script.Plan, err error) error {
	if err != nil {
		p.Plan, p.Error = nil, err.Error()
		return nil
	}
	b, err := json.Marshal(plan)
	p.Plan, p.Error = b, ""
	return err
}

// savePlan keeps a compared run (scriptRequests calls it).
func savePlan(src string, req script.Request, h *scriptHost, plan script.Plan, err error) {
	if !libtest.Updating() || h.files != nil {
		return
	}
	p := savedPlan{Src: src, Req: req, Nodes: h.nodes}
	for _, f := range []string{singlePath, splitPath, groupPath} {
		b, rerr := os.ReadFile(f)
		if rerr != nil {
			panic(rerr)
		}
		h1, _, t1, ok1 := cutCL(string(b))
		h2, cl, t2, ok2 := cutCL(src)
		if ok1 && ok2 && h1 == h2 && t1 == t2 {
			p.Script, p.CL, p.Src = f, cl, ""
			break
		}
	}
	if oerr := planOutcome(&p, plan, err); oerr != nil {
		panic(oerr)
	}
	planRec.Lock()
	defer planRec.Unlock()
	if planRec.seen == nil {
		planRec.seen = map[string]int{}
	}
	if planRec.seen[p.Script]++; planRec.seen[p.Script]%savedEvery == 1 {
		planRec.list = append(planRec.list, p)
	}
}

// writeSavedPlans is the last step of TestMain.
func writeSavedPlans(code int) int {
	if !libtest.Updating() || code != 0 {
		return code
	}
	planRec.Lock()
	defer planRec.Unlock()
	b, err := json.MarshalIndent(planRec.list, "", " ")
	if err == nil {
		err = libtest.WriteGz(savedPlansFile, []byte(libtest.Neutral(string(b))))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "saved plans:", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "saved plans: %d of %v compared\n", len(planRec.list), planRec.seen)
	return 0
}

// Every saved plan again, from the scripts and the library as they are.
func TestSavedPlans(t *testing.T) {
	if libtest.Updating() {
		t.Skip("being rewritten")
	}
	b, err := libtest.ReadGz(savedPlansFile)
	if err != nil {
		t.Fatal(err)
	}
	var list []savedPlan
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber() // a whole number stays an int in the engine settings
	if err := dec.Decode(&list); err != nil {
		t.Fatal(err)
	}
	for _, p := range list {
		for _, set := range p.Req.EngineSettings {
			for k, v := range set {
				if n, ok := v.(json.Number); ok {
					if i, err := n.Int64(); err == nil {
						set[k] = int(i)
					} else if set[k], err = n.Float64(); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
	}
	by, bad := map[string]int{}, 0
	eng := llamaEngine(t)
	for i, want := range list {
		src := want.Src
		if want.Script != "" {
			f, err := os.ReadFile(want.Script)
			if err != nil {
				t.Fatal(err)
			}
			head, _, tail, ok := cutCL(string(f))
			if !ok {
				t.Fatalf("%s: no CL table to replace", want.Script)
			}
			src = head + want.CL + tail
		}
		got := want
		plan, err := script.Run(context.Background(), src, want.Req, &scriptHost{nodes: want.Nodes, eng: eng}, script.Limits{})
		if err := planOutcome(&got, plan, err); err != nil {
			t.Fatal(err)
		}
		by[want.Script]++
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(want)
		if string(g) != string(w) {
			if bad++; bad <= 10 {
				t.Errorf("plan %d (%s, %v): differs\n got: %s %s\nwant: %s %s", i, want.Script, want.Req.Options, got.Plan, got.Error, want.Plan, want.Error)
			}
		}
	}
	t.Logf("%d plans %v, %d differ", len(list), by, bad)
	for _, c := range []struct {
		script string
		least  int // what the committed file holds
	}{{"", 240}, {singlePath, 34}, {splitPath, 566}, {groupPath, 409}} {
		if by[c.script] < c.least {
			t.Errorf("%d saved plans of %q, want at least %d", by[c.script], c.script, c.least)
		}
	}
}
