package script

import (
	"context"
	"errors"
	"strings"
	"testing"
)

const endReducer = `
def on_end(lines, need, info):
    prior, args = info["prior"], info["args"]
    return {"dropped": info["lines_dropped"], "n": len(lines), "had": prior["reduced_end"].get("n", 0), "ready": prior["reduced"].get("lines", 0), "cell": args.get("cell", 0), "dev": need.device_mib}
`

// on_end is optional: a plan with it says so (OnEnd) and carries its
// reduce_args; ReduceEnd hands it the lines, the need, prior and args, all
// frozen.
func TestOnEnd_PlanAndReduce(t *testing.T) {
	src := reducerScript + endReducer + planWith("    dev = 10", `, log_match = ["x"], reduce_args = {"cell": 50}`)
	p, err := Run(context.Background(), src, Request{}, newHost(), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if !p.OnEnd || p.ReduceArgs != `{"cell":50}` {
		t.Fatalf("%+v", p)
	}
	got, err := ReduceEnd(context.Background(), src, Request{}, newHost(), Limits{}, []string{"x1", "x2"}, Need{DeviceMiB: 10},
		ReduceInfo{LinesDropped: 3, Prior: []byte(`{"reduced":{"lines":4},"reduced_end":{"n":7}}`), Args: []byte(p.ReduceArgs)})
	if err != nil {
		t.Fatal(err)
	}
	if string(got.JSON) != `{"cell":50,"dev":10,"dropped":3,"had":7,"n":2,"ready":4}` {
		t.Fatalf("%s", got.JSON)
	}
	// empty prior and args are {}
	if got, err := ReduceEnd(context.Background(), src, Request{}, newHost(), Limits{}, nil, Need{}, ReduceInfo{}); err != nil ||
		string(got.JSON) != `{"cell":0,"dev":0,"dropped":0,"had":0,"n":0,"ready":0}` {
		t.Fatalf("%s %v", got.JSON, err)
	}
	// a script without on_end plans as before
	p, err = Run(context.Background(), reducerScript+planWith("    dev = 10", `, log_match = ["x"]`), Request{}, newHost(), Limits{})
	if err != nil || p.OnEnd || p.ReduceArgs != "" {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestOnEnd_Refusals(t *testing.T) {
	for _, c := range []struct{ src, want string }{
		{reducerScript + endReducer + planWith("    dev = 1", ""), "give the plan a log_match"},
		{reducerScript + "def on_end(lines, need):\n    return {}\n" + planWith("    dev = 1", `, log_match = ["x"]`), "three parameters (lines, need, info)"},
		{reducerScript + "on_end = 3\n" + planWith("    dev = 1", `, log_match = ["x"]`), "must be a function"},
		{reducerScript + planWith("    dev = 1", `, log_match = ["x"], reduce_args = [1]`), "reduce_args must be a dict"},
		{reducerScript + planWith("    dev = 1", `, log_match = ["x"], reduce_args = {"x": "y" * 5000}`), "more than 4096"},
	} {
		_, err := Run(context.Background(), c.src, Request{}, newHost(), Limits{})
		var se *Error
		if !errors.As(err, &se) || se.Kind != KindInvalid || !strings.Contains(se.Msg, c.want) {
			t.Errorf("%v, want invalid %q", err, c.want)
		}
	}
	// the step limit holds for on_end as for on_ready
	src := reducerScript + "def on_end(lines, need, info):\n    n = 0\n    for i in range(100000000):\n        n += i\n    return {}\n" + planWith("    dev = 1", `, log_match = ["x"]`)
	_, err := ReduceEnd(context.Background(), src, Request{}, newHost(), Limits{MaxSteps: 100000}, nil, Need{}, ReduceInfo{})
	var se *Error
	if !errors.As(err, &se) || se.Kind != KindSteps {
		t.Fatalf("%v", err)
	}
}

// on_ready may take info as a third parameter: the lines dropped, the
// plan's reduce_args and the row as it was; with two it works as before.
func TestOnReady_Info(t *testing.T) {
	src := `
def on_ready(lines, need, info):
    return {"dropped": info["lines_dropped"], "cell": info["args"]["cell"], "had": info["prior"]["reduced"].get("total", 0), "roles": info["roles"]}
` + planWith("    dev = 1", `, log_match = ["x"], reduce_args = {"cell": 5}`)
	if _, err := Run(context.Background(), src, Request{}, newHost(), Limits{}); err != nil {
		t.Fatal(err)
	}
	got, err := Reduce(context.Background(), src, Request{}, newHost(), Limits{}, []string{"x"}, Need{},
		ReduceInfo{LinesDropped: 2, Args: []byte(`{"cell":5}`), Prior: []byte(`{"reduced":{"total":9},"reduced_end":{}}`),
			Roles: []ReduceRole{{Name: "w", Node: "b", Addr: "192.0.2.4:50052", Need: Need{DeviceMiB: 3000, RAMMiB: 10}}, {Name: "host", Node: "a"}}})
	if err != nil || string(got.JSON) != `{"cell":5,"dropped":2,"had":9,"roles":[{"addr":"192.0.2.4:50052","device_mib":3000,"name":"w","node":"b","ram_mib":10},{"addr":"","device_mib":0,"name":"host","node":"a","ram_mib":0}]}` {
		t.Fatalf("%s %v", got.JSON, err)
	}
	// the info is frozen
	frozen := strings.Replace(src, `    return {"dropped"`, "    info[\"x\"] = 1\n    return {\"dropped\"", 1)
	if _, err := Reduce(context.Background(), frozen, Request{}, newHost(), Limits{}, nil, Need{}, ReduceInfo{}); err == nil || !strings.Contains(err.Error(), "frozen") {
		t.Fatalf("%v", err)
	}
}

// An on_end called while the instance serves is told so (info's serving)
// and may give needs by role; a needs value of another shape fails the
// call.
func TestOnEnd_ServingNeeds(t *testing.T) {
	end := func(body string) string {
		return reducerScript + "def on_end(lines, need, info):\n" + body + planWith("    dev = 1", `, log_match = ["x"]`)
	}
	src := end("    if not info[\"serving\"]:\n        return {}\n    return {\"needs\": {\"host\": {\"device_mib\": 5000}, \"w1\": {\"ram_mib\": 20, \"device_mib\": 0}}}\n")
	got, err := ReduceEnd(context.Background(), src, Request{}, newHost(), Limits{}, nil, Need{}, ReduceInfo{Serving: true})
	if err != nil || got.Needs["host"] != (Need{DeviceMiB: 5000}) || got.Needs["w1"] != (Need{RAMMiB: 20}) || len(got.Needs) != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	if got, err := ReduceEnd(context.Background(), src, Request{}, newHost(), Limits{}, nil, Need{}, ReduceInfo{}); err != nil || got.Needs != nil {
		t.Fatalf("at the end: %+v %v", got, err)
	}
	for _, bad := range []string{`"x"`, `{"host": 5}`, `{"host": {"device_mib": -1}}`, `{"host": {"device_mib": 1.5}}`,
		`{"host": {"vram": 1}}`, `{"bad name!": {}}`, `{"host": {"device_mib": 1 << 30}}`} {
		_, err := ReduceEnd(context.Background(), end("    return {\"needs\": "+bad+"}\n"), Request{}, newHost(), Limits{}, nil, Need{}, ReduceInfo{Serving: true})
		if err == nil || !strings.Contains(err.Error(), "needs") {
			t.Errorf("needs %s: %v", bad, err)
		}
	}
}
