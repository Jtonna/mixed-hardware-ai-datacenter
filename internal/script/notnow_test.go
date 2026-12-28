package script

import (
	"errors"
	"testing"
)

// A node the scheduler knows but that takes no new load now (NotNow) is
// not in fleet.nodes(); naming it, by name or id, in fleet.node or as a
// role's node ends the run with KindNotNow naming the node. A name no node
// has is still "no node" (invalid). A usable node wins a name it shares
// with a not-now one.
func TestNodeNotNow(t *testing.T) {
	h := newHost()
	h.nodes = append(h.nodes, NodeFacts{ID: "n9", Name: "busy", NotNow: "settling after a projection pass"},
		NodeFacts{ID: "n8", Name: "big", NotNow: "paused by an operator"})
	src := func(body string) string {
		return "def plan(req, fleet):\n    " + body + "\n    return plan([role(\"n1\", engine(\"llama\"), program = \"server\", serves = True, args = [\"--port\", PORT])], api = \"chat\")\n"
	}
	for _, c := range []struct{ name, body string }{
		{"fleet.node by name", `fleet.node("busy")`},
		{"fleet.node by id", `fleet.node("n9")`},
		{"a role's node by name", `role("busy", engine("llama"), program = "server")`},
	} {
		_, err := runScript(t, h, src(c.body))
		var se *Error
		if !errors.As(err, &se) || se.Kind != KindNotNow || se.Node != "n9" {
			t.Fatalf("%s: %v (%+v)", c.name, err, se)
		}
		wantErr(t, err, KindNotNow, `node "`)
		wantErr(t, err, KindNotNow, "takes no new load now: settling after a projection pass")
	}
	_, err := runScript(t, h, src(`
    for n in fleet.nodes():
        if n.id in ("n8", "n9"):
            fail("fleet.nodes lists %s" % n.id)
    if fleet.node("big").id != "n1":
        fail("the usable node does not win its name")`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = runScript(t, h, src(`fleet.node("nowhere")`))
	wantErr(t, err, KindInvalid, `fleet.node: no node "nowhere"`)
	var se *Error
	if !errors.As(err, &se) || se.Missing != "nowhere" {
		t.Fatalf("Missing of %v: %+v", err, se)
	}
}
