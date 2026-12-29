package main

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// quick makes the tool's waits short.
func quick(t *testing.T) {
	quickHistory(t)
	p, c := pollEvery, cleanupWait
	pollEvery, cleanupWait = 2*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { pollEvery, cleanupWait = p, c })
}

// nth fails the calls from-to (1-based, counted from the load on) of one
// route.
func nth(call, as string, from, to int) func(f *fakeAPI) {
	return func(f *fakeAPI) {
		n := 0
		f.fault = func(c string) string {
			if f.loads == 0 && c != "POST /api/load" || c != call {
				return ""
			}
			if n++; n >= from && n <= to {
				return as
			}
			return ""
		}
	}
}

const always = 1 << 30

// Whatever happens after the load request was sent, twin test ends with
// the twin neither loaded nor queued, or says so and what to do by hand.
func TestModelTestLeavesNothing(t *testing.T) {
	twinOf := func(f *fakeAPI) map[string]any { return f.insts["alpha--script"] }
	for _, c := range []struct {
		name   string
		setup  func(f *fakeAPI)
		code   int
		says   string
		left   bool // it cannot be cleaned up: it must say what to unload by hand
		forced int
	}{
		{"two status reads fail after the load", nth("GET /api/status", "500", 1, 2), 0, "passed", false, 0},
		{"the status fails before the instance is seen", nth("GET /api/status", "500", 1, statusFails), 1, "the status could not be read", false, 0},
		{"the answer of the load is lost", nth("POST /api/load", "drop", 1, 1), 1, "the load:", false, 0},
		{"the answer of the load is lost, the instance shows late", func(f *fakeAPI) {
			nth("POST /api/load", "drop", 1, 1)(f)
			f.late = unseenReads - 1
		}, 1, "the load:", false, 0},
		{"the load answers an error but went through", func(f *fakeAPI) {
			f.fault = func(call string) string {
				if call == "POST /api/load" {
					f.insts["alpha--script"], f.loads = f.instance("alpha--script", twinCmd), 1
					return "500"
				}
				return ""
			}
		}, 1, "the load:", false, 0},
		{"still queued when the wait ends", func(f *fakeAPI) { f.loadAs = "queued" }, 1, "was not ready within", false, 0},
		{"never ready", func(f *fakeAPI) { f.loadAs = "starting" }, 1, "was not ready within", false, 1},
		{"never ready, other clients wait for it", func(f *fakeAPI) {
			f.loadAs, f.onLoad = "starting", func() { twinOf(f)["waiters"] = 3 }
		}, 1, "loading, with 3 request(s) waiting for it", true, 0},
		{"the request answers an error", nth("POST /v1/chat/completions", "500", 1, always), 1, "the request:", false, 0},
		{"the answer of the request is lost", nth("POST /v1/chat/completions", "drop", 1, always), 1, "the request:", false, 0},
		{"another client's request in flight", func(f *fakeAPI) {
			f.onLoad = func() { twinOf(f)["in_flight"] = 1 }
		}, 1, "1 request(s) in flight", true, 0},
		{"the unload fails twice", nth("POST /api/unload", "500", 1, 2), 0, "passed", false, 0},
		{"the unload always fails", nth("POST /api/unload", "500", 1, always), 1, "its unload failed", true, 0},
		{"the status fails for good", nth("GET /api/status", "500", 2, always), 1, "the status cannot be read", true, 0},
		{"loaded again by someone else", func(f *fakeAPI) {
			f.fault = func(call string) string {
				if call == "POST /v1/chat/completions" {
					twinOf(f)["created"] = "2026-12-28T10:00:00Z"
				}
				return ""
			}
		}, 1, "was loaded again since", true, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			quick(t)
			f, url := family(t)
			c.setup(f)
			file := filepath.Join(t.TempDir(), "tests.jsonl")
			code, _, errs := tool(t, "test", "alpha", "--api", url, "--file", file, "--apply", "--wait", "40ms")
			if code != c.code || !strings.Contains(errs, c.says) || lineCount(t, file) != 1 || f.forced != c.forced {
				t.Fatalf("exit %d, lines %d, forced %d: %s", code, lineCount(t, file), f.forced, errs)
			}
			if gone := len(f.insts) == 0 && len(f.queue) == 0; gone == c.left {
				t.Fatalf("loaded %v, queued %v: %s", f.insts, f.queue, errs)
			}
			if hand := strings.Contains(errs, `by hand: POST /api/unload {"model": "alpha--script"}`); hand != c.left {
				t.Fatalf("says what to unload by hand %v, want %v: %s", hand, c.left, errs)
			}
		})
	}
}

// A load the scheduler refuses loaded nothing: no line, no unload.
func TestModelTestLoadRefused(t *testing.T) {
	quick(t)
	f, url := family(t)
	nth("POST /api/load", "409", 1, 1)(f)
	file := filepath.Join(t.TempDir(), "tests.jsonl")
	code, _, errs := runModelTest(t, url, file, "alpha")
	if code != 1 || !strings.Contains(errs, "nothing was loaded") || lineCount(t, file) != 0 || slices.Contains(f.calls, "POST /api/unload") {
		t.Fatalf("exit %d: %s", code, errs)
	}
}

// An interrupt while it loads, waits in the queue or answers: the twin is
// unloaded or withdrawn all the same, and the test did not pass.
func TestModelTestInterrupted(t *testing.T) {
	for _, c := range []struct{ name, loadAs, at string }{
		{"during the load request", "", "POST /api/load"},
		{"while queued", "queued", "GET /api/status"},
		{"while loading", "starting", "GET /api/status"},
		{"during the answer", "", "POST /v1/chat/completions"},
	} {
		t.Run(c.name, func(t *testing.T) {
			quick(t)
			f, url := family(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.loadAs = c.loadAs
			f.fault = func(call string) string {
				if call == c.at && (f.loads > 0 || c.at == "POST /api/load") {
					cancel()
				}
				return ""
			}
			file := filepath.Join(t.TempDir(), "tests.jsonl")
			code, _, errs := toolCtx(t, ctx, "test", "alpha", "--api", url, "--file", file, "--apply")
			if code != 1 || !strings.Contains(errs, "interrupted: making sure alpha--script is unloaded") || len(f.insts) != 0 || len(f.queue) != 0 || lineCount(t, file) != 1 {
				t.Fatalf("exit %d, loaded %v, queued %v: %s", code, f.insts, f.queue, errs)
			}
		})
	}
}
