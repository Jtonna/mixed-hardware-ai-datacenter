package script

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// measuringHost is the fake host with stored rows (MeasureReader).
type measuringHost struct {
	*fakeHost
	rows  map[string]string // key|node|engine|build -> JSON
	reads []string
}

func (h *measuringHost) Measured(key, node, engine, digest string) []byte {
	id := key + "|" + node + "|" + engine + "|" + digest
	h.reads = append(h.reads, id)
	if doc, ok := h.rows[id]; ok {
		return []byte(doc)
	}
	return nil
}

// planWith is a one-role plan on n1 whose need comes from fn(m), m being
// measured("k", "n1", llama); extra goes into plan(...).
func planWith(body, extra string) string {
	return `
def plan(req, fleet):
    e = engine("llama")
    m = fleet.measured("k", fleet.node("big"), e)
` + body + `
    r = role("n1", e, program = "server", args = ["--port", PORT], needs = mem(device_mib = dev))
    return plan([r], api = "chat"` + extra + `)
`
}

func TestMeasured_RowAndNoRow(t *testing.T) {
	h := &measuringHost{fakeHost: newHost(), rows: map[string]string{
		"k|n1|llama|build:b100": `{"peak_mib": 7000, "kills": [{"reason": "oom_kill", "device_mib": 6500}]}`}}
	src := planWith(`    dev = max(5000, m.get("peak_mib", 0))
    for k in m.get("kills", []):
        dev = max(dev, k["device_mib"] + max(k["device_mib"] // 10, 256))`, "")
	p, err := Run(context.Background(), src, Request{Profile: "p"}, h, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Roles[0].Needs.DeviceMiB != 7150 || len(h.reads) != 1 || h.reads[0] != "k|n1|llama|build:b100" {
		t.Fatalf("need %d reads %v", p.Roles[0].Needs.DeviceMiB, h.reads)
	}
	// no row: an empty dict
	h.rows = nil
	if p, err = Run(context.Background(), src, Request{Profile: "p"}, h, Limits{}); err != nil || p.Roles[0].Needs.DeviceMiB != 5000 {
		t.Fatalf("%+v %v", p, err)
	}
	// a host without measurements answers every call with an empty dict
	if p, err = Run(context.Background(), src, Request{Profile: "p"}, newHost(), Limits{}); err != nil || p.Roles[0].Needs.DeviceMiB != 5000 {
		t.Fatalf("%+v %v", p, err)
	}
}

// The result is frozen and read once per run.
func TestMeasured_FrozenAndMemoized(t *testing.T) {
	h := &measuringHost{fakeHost: newHost(), rows: map[string]string{"k|n1|llama|build:b100": `{"peak_mib": 1}`}}
	_, err := Run(context.Background(), planWith(`    m2 = fleet.measured("k", "n1", e)
    dev = 1
    m2["peak_mib"] = 2`, ""), Request{}, h, Limits{})
	var se *Error
	if !errors.As(err, &se) || !strings.Contains(se.Msg, "frozen") || len(h.reads) != 1 {
		t.Fatalf("%v reads %v", err, h.reads)
	}
}

func TestMeasured_BadArguments(t *testing.T) {
	for _, c := range []struct{ call, want string }{
		{`fleet.measured("", "n1", e)`, "bad key"},
		{`fleet.measured("a b", "n1", e)`, "bad key"},
		{`fleet.measured("k", "nope", e)`, `no node "nope"`},
		{`fleet.measured("k", 3, e)`, "node must be"},
		{`fleet.measured("k", "n1")`, "missing argument for engine"},
	} {
		src := `
def plan(req, fleet):
    e = engine("llama")
    m = ` + c.call + `
    return plan([role("n1", e, program = "server")], api = "chat")
`
		_, err := Run(context.Background(), src, Request{}, &measuringHost{fakeHost: newHost()}, Limits{})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.call, err, c.want)
		}
	}
}

const reducerScript = `
def on_ready(lines, need):
    total = 0
    for l in lines:
        total += int(l.split("=")[1])
    out = {"total_mib": total, "lines": len(lines)}
    if total > need.device_mib:
        out["warnings"] = ["logged %d MiB, stated %d" % (total, need.device_mib)]
    return out
`

func TestPlan_LogMatchAndMeasureKey(t *testing.T) {
	src := reducerScript + planWith("    dev = 10", `, log_match = ["buffer size", "^took"], measure_key = "llama/qwen:ctx=8192"`)
	p, err := Run(context.Background(), src, Request{}, newHost(), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(p.LogMatch, ",") != "buffer size,^took" || p.MeasureKey != "llama/qwen:ctx=8192" {
		t.Fatalf("%+v", p)
	}
	res, err := CompileLogMatch(p.LogMatch)
	if err != nil || len(res) != 2 {
		t.Fatal(err)
	}
}

func TestPlan_LogMatchRefusals(t *testing.T) {
	many := `[` + strings.Repeat(`"a", `, MaxLogPatterns+1) + `]`
	for _, c := range []struct{ src, want string }{
		{reducerScript + planWith("    dev = 1", `, log_match = "x"`), "must be a list"},
		{reducerScript + planWith("    dev = 1", `, log_match = [1]`), "not a string"},
		{reducerScript + planWith("    dev = 1", `, log_match = [""]`), "1 to 256 bytes"},
		{reducerScript + planWith("    dev = 1", `, log_match = ["`+strings.Repeat("a", MaxLogPatternBytes+1)+`"]`), "1 to 256 bytes"},
		{reducerScript + planWith("    dev = 1", `, log_match = ["(?=x)"]`), "not an RE2 pattern"},
		{reducerScript + planWith("    dev = 1", `, log_match = `+many), "more than 16 patterns"},
		{reducerScript + planWith("    dev = 1", `, measure_key = "profile:x"`), "names a profile's own"},
		{reducerScript + planWith("    dev = 1", `, measure_key = "-x"`), "bad measure_key"},
		{planWith("    dev = 1", `, log_match = ["x"]`), "needs a top-level on_ready"},
		{"def on_ready(lines):\n    return {}\n" + planWith("    dev = 1", `, log_match = ["x"]`), "must take two or three parameters"},
	} {
		_, err := Run(context.Background(), c.src, Request{}, newHost(), Limits{})
		var se *Error
		if !errors.As(err, &se) || se.Kind != KindInvalid || !strings.Contains(se.Msg, c.want) {
			t.Errorf("%v, want invalid %q", err, c.want)
		}
	}
}

// on_ready may come from a library: loaded, then bound at the top level.
func TestReduce_FromLibrary(t *testing.T) {
	h := newHost()
	e := h.engines["llama/b100"]
	e.Lib = map[string][]byte{"red.star": []byte(strings.Replace(reducerScript, "def on_ready", "def reduce_log", 1))}
	h.engines["llama/b100"] = e
	h.engines["llama/"] = e
	src := `load("@llama//red.star", "reduce_log")
on_ready = reduce_log
` + planWith("    dev = 10", `, log_match = ["="]`)
	if _, err := Run(context.Background(), src, Request{}, h, Limits{}); err != nil {
		t.Fatal(err)
	}
	got, err := Reduce(context.Background(), src, Request{}, h, Limits{}, []string{"a=3", "b=4"}, Need{DeviceMiB: 5}, ReduceInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if string(got.JSON) != `{"lines":2,"total_mib":7,"warnings":["logged 7 MiB, stated 5"]}` || len(got.Warnings) != 1 {
		t.Fatalf("%s %q", got.JSON, got.Warnings)
	}
}

func TestReduce_Failures(t *testing.T) {
	h := newHost()
	for _, c := range []struct {
		name, src string
		kind      ErrorKind
		want      string
	}{
		{"none", planWith("    dev = 1", ""), KindInvalid, "no top-level on_ready"},
		{"fails", "def on_ready(lines, need):\n    fail(\"nope\")\n" + planWith("    dev = 1", ""), KindFail, "nope"},
		{"not a dict", "def on_ready(lines, need):\n    return [1]\n" + planWith("    dev = 1", ""), KindInvalid, "must return a dict"},
		{"not json", "def on_ready(lines, need):\n    return {\"f\": on_ready}\n" + planWith("    dev = 1", ""), KindInvalid, "json.encode refuses"},
		{"too big", "def on_ready(lines, need):\n    return {\"x\": \"y\" * 20000}\n" + planWith("    dev = 1", ""), KindInvalid, "more than 16384"},
		{"bad warnings", "def on_ready(lines, need):\n    return {\"warnings\": \"x\"}\n" + planWith("    dev = 1", ""), KindInvalid, "warnings must be a list"},
		{"steps", "def on_ready(lines, need):\n    n = 0\n    for i in range(100000000):\n        n += i\n    return {}\n" + planWith("    dev = 1", ""), KindSteps, "step limit"},
		{"lines frozen", "def on_ready(lines, need):\n    lines.append(\"x\")\n    return {}\n" + planWith("    dev = 1", ""), KindScript, "frozen"},
	} {
		_, err := Reduce(context.Background(), c.src, Request{}, h, Limits{MaxSteps: 100000}, []string{"a"}, Need{}, ReduceInfo{})
		var se *Error
		if !errors.As(err, &se) || se.Kind != c.kind || !strings.Contains(se.Msg, c.want) {
			t.Errorf("%s: %v, want %s %q", c.name, err, c.kind, c.want)
		}
	}
}
