package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Models slice 3, Ruling 1: a delete with interrupt: true force unloads the
// file's instances, cancels its queued requests, says what it interrupted,
// then deletes. The default (no interrupt) is the 409 in_use refusal; a
// benchmark run still refuses; an unload that does not complete within the
// bound moves nothing.

type answerOf struct {
	status int
	reason string
}

// chatAsync sends a chat request for model in the background.
func (te *trashEnv) chatAsync(model string) <-chan answerOf {
	ch := make(chan answerOf, 1)
	go func() {
		resp, err := http.Post(te.front.URL+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			ch <- answerOf{status: -1, reason: err.Error()}
			return
		}
		b := body(te.t, resp)
		var m map[string]any
		json.Unmarshal([]byte(b), &m)
		r, _ := errOf(m)["reason"].(string)
		ch <- answerOf{status: resp.StatusCode, reason: r}
	}()
	return ch
}

// wait is the answer of a background request, or a failure after 10 s.
func (te *trashEnv) wait(ch <-chan answerOf) answerOf {
	te.t.Helper()
	select {
	case a := <-ch:
		return a
	case <-time.After(10 * time.Second):
		te.t.Fatal("the request got no answer in 10 s")
		return answerOf{}
	}
}

func (te *trashEnv) instState(profile string) string {
	st, _ := te.sched.Status(context.Background())
	for _, i := range st.Instances {
		if i.Profile == profile {
			return i.State
		}
	}
	return ""
}

func (te *trashEnv) noRecords() bool {
	l, _ := te.cs.TrashList(context.Background())
	return len(l) == 0
}

func interruptedOf(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	in, ok := m["interrupted"].(map[string]any)
	if !ok {
		t.Fatalf("no interrupted in %v", m)
	}
	return in
}

// The same rules for a file that only the plan of a script names (its
// instance and its queued requests: TestModelDelete_RecordedFiles*).

// scriptOnW is an env with w.gguf and the script profiles ids, whose plans
// name it.
func scriptOnW(t *testing.T, ids ...string) *scriptDelEnv {
	t.Helper()
	se := newScriptDelEnv(t)
	se.file("w.gguf", "GGUF-weights")
	for _, id := range ids {
		se.profile(id, map[string]any{"kind": "script", "script": computedName, "options": map[string]any{"base": "w"}})
	}
	return se
}

func TestModelDeleteInterrupt_LoadingScript(t *testing.T) {
	se := scriptOnW(t, "c")
	hold := make(chan struct{})
	defer close(hold)
	se.gl.kids.setHold(hold)
	ans := se.chatAsync("c")
	eventually(t, "c loading", func() bool { return se.instState("c") == "starting" })
	st, m := se.del(interruptDelete)
	if st != 200 {
		t.Fatalf("interrupt: %d %v", st, m)
	}
	in := interruptedOf(t, m)
	if in["requests_cut"].(float64) < 1 || in["instances"].([]any)[0].(map[string]any)["state"] != "starting" {
		t.Fatalf("interrupted: %v", in)
	}
	if a := se.wait(ans); a.status != 503 || a.reason != "unloaded" {
		t.Fatalf("the waiting request got %+v", a)
	}
	if se.has("w.gguf") {
		t.Fatal("not moved")
	}
}

func TestModelDeleteInterrupt_ScriptUnloadDoesNotComplete(t *testing.T) {
	se := scriptOnW(t, "c")
	se.load("c")
	rev := se.svc.Revision()
	se.gl.kids.setNoExit(true)
	t.Cleanup(func() { // whatever happens, the stuck child may exit before the env closes
		se.gl.kids.setNoExit(false)
		se.sched.Unload(context.Background(), "c", true)
	})
	st, m := se.del(interruptDelete)
	if st != 409 || errOf(m)["reason"] != "interrupt_incomplete" || errOf(m)["still"] == nil || !strings.Contains(errOf(m)["message"].(string), "Nothing was moved") {
		t.Fatalf("stuck unload: %d %v", st, m)
	}
	if !se.has("w.gguf") || len(se.profileIDs()) != 1 || se.svc.Revision() != rev || !se.noRecords() {
		t.Fatal("something moved")
	}
	if ents, _ := os.ReadDir(filepath.Join(se.dir, ".trash")); len(ents) != 0 {
		t.Fatalf("trash folders left: %v", ents)
	}
}

func TestModelDeleteInterrupt_ScriptLoadedAgainMeanwhile(t *testing.T) {
	se := scriptOnW(t, "c", "d")
	se.load("c")
	hold := make(chan struct{})
	defer close(hold)
	se.gl.kids.setHold(hold)
	se.api.opts.trashStop = func(step string) bool {
		if step == "delete:after-interrupt" {
			se.chatAsync("d")
			eventually(t, "d loading", func() bool { return se.instState("d") == "starting" })
		}
		return false
	}
	st, m := se.del(interruptDelete)
	if st != 409 || errOf(m)["reason"] != "loaded_again" || !strings.Contains(errOf(m)["message"].(string), "loaded again meanwhile") {
		t.Fatalf("loaded again: %d %v", st, m)
	}
	if !se.has("w.gguf") || strings.Join(se.profileIDs(), ",") != "c,d" || !se.noRecords() {
		t.Fatalf("after: file %v profiles %v", se.has("w.gguf"), se.profileIDs())
	}
}

func TestModelDeleteInterrupt_ScriptZoneNames(t *testing.T) {
	se := scriptOnW(t, "c")
	se.load("c")
	var want any
	for _, x := range catalogKeys(t, se.env) {
		insts, _ := x["instances"].([]any)
		for _, i := range insts {
			if i.(map[string]any)["profile"] == "c" {
				want = i.(map[string]any)["nodes"]
			}
		}
	}
	if w, _ := want.([]any); len(w) == 0 {
		t.Fatalf("the catalog instance of c names no zone: %v", want)
	}
	nodesOf := func(what string, insts any) {
		t.Helper()
		l, _ := insts.([]any)
		if len(l) != 1 {
			t.Fatalf("%s: instances %v", what, insts)
		}
		if got := l[0].(map[string]any)["nodes"]; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("%s: nodes %v; the catalog says %v", what, got, want)
		}
	}
	st, m := se.del(interruptDry)
	if st != 200 {
		t.Fatalf("dry run: %d %v", st, m)
	}
	nodesOf("would_interrupt", m["would_interrupt"].(map[string]any)["instances"])
	if st, m = se.del(plainDelete); st != 409 {
		t.Fatalf("default: %d %v", st, m)
	}
	nodesOf("the in_use refusal", errOf(m)["instances"])
	if st, m = se.del(interruptDelete); st != 200 {
		t.Fatalf("interrupt: %d %v", st, m)
	}
	nodesOf("interrupted", interruptedOf(t, m)["instances"])
}
