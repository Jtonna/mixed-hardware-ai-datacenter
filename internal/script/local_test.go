package script

import "testing"

// The scheduler's own machine (NodeFacts.Local) is never listed by
// fleet.nodes(); fleet.local() and its name reach it; None without one.
func TestLocalNode(t *testing.T) {
	h := newHost()
	h.nodes[1].Local = true // mid
	src := `
def ids(ns):
    return ",".join([n.id for n in ns])
def plan(req, fleet):
    l = fleet.local()
    fail("%s|%s|%s|%r %r %r" % (ids(fleet.nodes()), ids(fleet.nodes(fits = mem(ram_mib = 1))), l.id,
        l.local, fleet.node("mid").local, fleet.node("big").local))
`
	_, err := runScript(t, h, src)
	e := wantErr(t, err, KindFail, "")
	if want := "n1,n3,n4|n1,n3,n4|n2|True True False"; e.Msg != want {
		t.Fatalf("\n got %s\nwant %s", e.Msg, want)
	}
	named := `
def plan(req, fleet):
    return plan([role(fleet.local(), engine("llama"), program = "server")], api = "chat")
`
	if p, err := runScript(t, h, named); err != nil || p.Roles[0].Node != "n2" {
		t.Fatalf("the local node as a role's node: %v %+v", err, p)
	}
	h.nodes[1].LaunchesOff = "local launches are off"
	off := `
def plan(req, fleet):
    l = fleet.local()
    if l.launches_off:
        fail("mine: " + l.launches_off)
    fail("on")
`
	_, err = runScript(t, h, off)
	if e := wantErr(t, err, KindFail, ""); e.Msg != "mine: local launches are off" {
		t.Fatalf("launches_off: %s", e.Msg)
	}
	_, err = runScript(t, h, "def plan(req, fleet):\n    fail(repr(fleet.node(\"big\").launches_off))\n")
	if e := wantErr(t, err, KindFail, ""); e.Msg != `""` {
		t.Fatalf("launches_off of a node: %s", e.Msg)
	}
	_, err = runScript(t, newHost(), "def plan(req, fleet):\n    fail(repr(fleet.local()))\n")
	if e := wantErr(t, err, KindFail, ""); e.Msg != "None" {
		t.Fatalf("no local node: %s", e.Msg)
	}
	_, err = runScript(t, newHost(), "def plan(req, fleet):\n    fleet.local(1)\n")
	wantErr(t, err, KindInvalid, "fleet.local")
}
