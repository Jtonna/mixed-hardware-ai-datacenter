package script

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

// placeHost is the fake host with a placer that records what it was asked
// and answers with a fixed result.
type placeHost struct {
	*fakeHost
	got []PlaceRequest
	res PlaceResult
	err error
}

func (h *placeHost) Place(_ context.Context, req PlaceRequest) (PlaceResult, error) {
	h.got = append(h.got, req)
	return h.res, h.err
}

func newPlaceHost() *placeHost {
	return &placeHost{fakeHost: newHost(), res: PlaceResult{OK: true,
		Nodes:   []PlacedNode{{ID: "n1", BudgetMiB: 23000, SplitMiB: 22000}, {ID: "n3", BudgetMiB: 7000, SplitMiB: 7000}},
		Victims: []string{"old"}, Missing: []string{}, NeedMiB: 20000, RequiredMiB: 20000}}
}

// reportPlace is a script that places and fails with the answer as JSON.
func reportPlace(call string) string {
	return `
def plan(req, fleet):
    p = ` + call + `
    fail(str({"ok": p.ok, "ids": [n.id for n in p.nodes], "budgets": [n.budget_mib for n in p.nodes],
        "splits": [n.split_mib for n in p.nodes], "names": [n.node.name for n in p.nodes if n.node != None],
        "victims": p.victims, "reason": p.reason, "message": p.message,
        "need": p.need_mib, "required": p.required_mib, "capacity": p.capacity_mib, "missing": p.missing}))
`
}

func TestPlaceArguments(t *testing.T) {
	cases := []struct {
		call string
		want PlaceRequest
	}{
		{`fleet.place(20000)`, PlaceRequest{NeedMiB: 20000, Evict: true}},
		{`fleet.place(need_mib = 1000, margin_permille = 50, per_node_mib = 300, reserve_mib = 64, min_share_mib = 1024, evict = False)`,
			PlaceRequest{NeedMiB: 1000, MarginPermille: ptr64(50), PerNodeMiB: 300, ReserveMiB: 64, MinShareMiB: 1024}},
		{`fleet.place(1000, nodes = ["console", fleet.node("big"), "gone"])`,
			PlaceRequest{NeedMiB: 1000, Nodes: []string{"console", "n1", "gone"}, Evict: true}},
		{`fleet.place({1: 900, 3: 1200})`, PlaceRequest{NeedMiB: 1200, ByCount: []int64{0, 900, 900, 1200}, Evict: true}},
		{`fleet.place({2: 700, 4: 800})`, PlaceRequest{NeedMiB: 800, ByCount: []int64{0, 700, 700, 700, 800}, Evict: true}},
		{`fleet.place(1000, count = 2)`, PlaceRequest{NeedMiB: 1000, MinNodes: 2, MaxNodes: 2, Evict: true}},
		{`fleet.place(1000, min_nodes = 2, max_nodes = 3, tiers = ["shared", "gpu"])`,
			PlaceRequest{NeedMiB: 1000, MinNodes: 2, MaxNodes: 3, Tiers: []string{"gpu", "shared"}, Evict: true}},
		{`fleet.place(1000, tiers = "gpu", exclude = ["big", fleet.node("mid")], prefer = ["n3"])`,
			PlaceRequest{NeedMiB: 1000, Tiers: []string{"gpu"}, Exclude: []string{"n1", "n2"}, Prefer: []string{"n3"}, Evict: true}},
		{`fleet.place(1000, prefer_last_loaded = files.path("models/qwen.gguf"))`, PlaceRequest{NeedMiB: 1000, PreferLastLoaded: "models/qwen.gguf", Evict: true}},
		{`fleet.place(1000, prefer_last_loaded = "models/qwen.gguf")`, PlaceRequest{NeedMiB: 1000, PreferLastLoaded: "models/qwen.gguf", Evict: true}},
	}
	for _, c := range cases {
		h := newPlaceHost()
		_, err := runScript(t, h, reportPlace(c.call))
		wantErr(t, err, KindFail, `"ok": True`)
		if len(h.got) != 1 || !reflect.DeepEqual(h.got[0], c.want) {
			t.Fatalf("%s: asked %+v, want %+v", c.call, h.got, c.want)
		}
	}
}

func ptr64(v int64) *int64 { return &v }

func TestPlaceResultValue(t *testing.T) {
	h := newPlaceHost()
	_, err := runScript(t, h, reportPlace(`fleet.place(20000)`))
	e := wantErr(t, err, KindFail, "")
	want := `{"ok": True, "ids": ["n1", "n3"], "budgets": [23000, 7000], "splits": [22000, 7000], "names": ["big", "console"], ` +
		`"victims": ["old"], "reason": "", "message": "", "need": 20000, "required": 20000, "capacity": 0, "missing": []}`
	if e.Msg != want {
		t.Fatalf("got  %s\nwant %s", e.Msg, want)
	}
	// a node the script does not see (forced, offline) has node None
	h.res = PlaceResult{OK: false, Reason: PlaceForcedUnavailable, Message: "placer: forced nodes unavailable: gone", Missing: []string{"gone"},
		Nodes: []PlacedNode{{ID: "unseen"}}}
	_, err = runScript(t, h, reportPlace(`fleet.place(1, nodes = ["gone"])`))
	wantErr(t, err, KindFail, `"missing": ["gone"]`)
	wantErr(t, err, KindFail, `"names": []`)
	wantErr(t, err, KindFail, `"reason": "forced_unavailable"`)
}

func TestPlaceResultFrozen(t *testing.T) {
	h := newPlaceHost()
	for _, src := range []string{
		"def plan(req, fleet):\n    fleet.place(1).nodes.append(1)\n",
		"def plan(req, fleet):\n    fleet.place(1).victims.append(\"x\")\n",
		"def plan(req, fleet):\n    fleet.place(1).missing.append(\"x\")\n",
	} {
		_, err := runScript(t, h, src)
		wantErr(t, err, KindScript, "frozen")
	}
}

func TestPlaceRefusedArguments(t *testing.T) {
	cases := map[string]string{
		`fleet.place()`:                                     "missing argument for need_mib",
		`fleet.place(-1)`:                                   "need_mib must not be negative",
		`fleet.place("1")`:                                  "need_mib",
		`fleet.place(1, margin_permille = -5)`:              "margin_permille must not be negative",
		`fleet.place(1, nodes = [])`:                        "nodes is empty",
		`fleet.place(1, nodes = "big")`:                     "nodes must be a list",
		`fleet.place(1, nodes = [1])`:                       "nodes[0] must be a node or a node name",
		`fleet.place({})`:                                   "need_mib is an empty table",
		`fleet.place({0: 5})`:                               "need_mib keys are node counts 1 to 64",
		`fleet.place({"2": 5})`:                             "need_mib keys are node counts",
		`fleet.place({2: -5})`:                              "need_mib[2] must not be negative",
		`fleet.place(1, split = [1])`:                       "unexpected keyword argument",
		`fleet.place(1, nodes = ["big"], count = 1)`:        "nodes= forces the placement",
		`fleet.place(1, nodes = ["big"], exclude = ["n2"])`: "nodes= forces the placement",
		`fleet.place(1, count = 2, max_nodes = 3)`:          "count sets both bounds",
		`fleet.place(1, min_nodes = 3, max_nodes = 2)`:      "min_nodes 3 is above max_nodes 2",
		`fleet.place(1, tiers = [1])`:                       "tiers must be a string or a list of strings",
		`fleet.place(1, exclude = ["nope"])`:                `no node "nope"`,
		`fleet.place(1, exclude = ["console"])`:             "ambiguous",
		`fleet.place(1, prefer_last_loaded = 3)`:            "prefer_last_loaded must be a file",
		`fleet.place(1, prefer = ["nope"])`:                 `no node "nope"`,
		`fleet.place(1, frobnicate = 1)`:                    "unexpected keyword argument",
		// M6: nothing passed is silently ignored
		`fleet.place(12000, per_node_mib = 5000)`:                                "per_node_mib is for an estimate",
		`fleet.place(1, nodes = ["big"], reserve_mib = 5)`:                       "reserve_mib is for an automatic one",
		`fleet.place(1, nodes = ["big"], per_node_mib = 5, margin_permille = 0)`: "per_node_mib is for an automatic one",
		`fleet.place(1, nodes = ["big"], prefer = ["big"])`:                      "prefer is for an automatic one",
		`fleet.place(1, nodes = ["big"], prefer_last_loaded = "m.bin")`:          "prefer_last_loaded is for an automatic one",
		// M1: figures are bounded, so nothing the placer forms can wrap
		`fleet.place(4 * 1024 * 1024 * 1024 * 1024 * 1024 * 1024, margin_permille = 1000)`: "need_mib must be 0 to 4294967296 MiB",
		`fleet.place(10000000000000000, margin_permille = 50)`:                             "need_mib must be 0 to 4294967296 MiB",
		`fleet.place(1, margin_permille = 100001)`:                                         "margin_permille must be 0 to 100000",
		`fleet.place({1: 4294967297, 2: 5})`:                                               "need_mib[1] must be 0 to",
		`fleet.place(1, per_node_mib = 4294967297)`:                                        "per_node_mib must be 0 to",
		`fleet.place(1, reserve_mib = 4294967297)`:                                         "reserve_mib must be 0 to",
		`fleet.place(1, min_share_mib = 4294967297)`:                                       "min_share_mib must be 0 to",
		`fleet.place(1, count = 9)`:                                                        "count, min_nodes and max_nodes must be 0 to 8",
		`fleet.place(1, max_nodes = 1000000)`:                                              "count, min_nodes and max_nodes must be 0 to 8",
	}
	for call, sub := range cases {
		h := newPlaceHost()
		_, err := runScript(t, h, reportPlace(call))
		wantErr(t, err, KindInvalid, sub)
		if len(h.got) != 0 {
			t.Fatalf("%s: the placer was asked: %+v", call, h.got)
		}
	}
}

// A host without a placer refuses fleet.place; a placer error is the
// script's invalid error.
func TestPlaceUnavailable(t *testing.T) {
	_, err := runScript(t, newHost(), reportPlace(`fleet.place(1)`))
	wantErr(t, err, KindInvalid, "fleet.place is not available here")
	h := newPlaceHost()
	h.err = errNoFacts
	_, err = runScript(t, h, reportPlace(`fleet.place(1)`))
	wantErr(t, err, KindInvalid, "fleet.place: no facts")
}

var errNoFacts = &invalidError{msg: "no facts"}

// The same run asks the same question twice and gets the same answer; the
// script runtime adds nothing of its own.
func TestPlaceDeterministic(t *testing.T) {
	var first string
	for i := 0; i < 5; i++ {
		h := newPlaceHost()
		_, err := Run(context.Background(), reportPlace(`fleet.place(20000, count = 2)`), Request{Profile: "p", Model: "m"}, h, Limits{})
		e := wantErr(t, err, KindFail, "")
		if i == 0 {
			first = e.Msg
		} else if e.Msg != first {
			t.Fatalf("run %d: %s, first %s", i, e.Msg, first)
		}
	}
	if !strings.Contains(first, `"ids": ["n1", "n3"]`) {
		t.Fatalf("answer %s", first)
	}
}
