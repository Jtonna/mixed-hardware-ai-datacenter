package script

import (
	"context"
	"errors"
	"strings"
	"testing"
)

const endReducer = `
def on_end(lines, need, prior, args):
    return {"n": len(lines), "had": prior["reduced_end"].get("n", 0), "ready": prior["reduced"].get("lines", 0), "cell": args.get("cell", 0), "dev": need.device_mib}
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
		[]byte(`{"reduced":{"lines":4},"reduced_end":{"n":7}}`), []byte(p.ReduceArgs))
	if err != nil {
		t.Fatal(err)
	}
	if string(got.JSON) != `{"cell":50,"dev":10,"had":7,"n":2,"ready":4}` {
		t.Fatalf("%s", got.JSON)
	}
	// empty prior and args are {}
	if got, err := ReduceEnd(context.Background(), src, Request{}, newHost(), Limits{}, nil, Need{}, nil, nil); err != nil ||
		string(got.JSON) != `{"cell":0,"dev":0,"had":0,"n":0,"ready":0}` {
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
		{reducerScript + "def on_end(lines, need):\n    return {}\n" + planWith("    dev = 1", `, log_match = ["x"]`), "four parameters"},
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
	src := reducerScript + "def on_end(lines, need, prior, args):\n    n = 0\n    for i in range(100000000):\n        n += i\n    return {}\n" + planWith("    dev = 1", `, log_match = ["x"]`)
	_, err := ReduceEnd(context.Background(), src, Request{}, newHost(), Limits{MaxSteps: 100000}, nil, Need{}, nil, nil)
	var se *Error
	if !errors.As(err, &se) || se.Kind != KindSteps {
		t.Fatalf("%v", err)
	}
}
