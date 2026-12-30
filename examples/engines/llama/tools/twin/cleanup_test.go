package main

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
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
		name  string
		setup func(f *fakeAPI)
		code  int
		says  string
		left  bool // it cannot be cleaned up: it must say what to unload by hand
	}{
		{"two status reads fail after the load", nth("GET /api/status", "500", 1, 2), 0, "passed", false},
		{"the status fails before the instance is seen", nth("GET /api/status", "500", 1, statusFails), 1, "the status could not be read", false},
		{"the answer of the load is lost", nth("POST /api/load", "drop", 1, 1), 1, "the load:", false},
		{"the answer of the load is lost, the instance shows late", func(f *fakeAPI) {
			nth("POST /api/load", "drop", 1, 1)(f)
			f.late = unseenReads - 1
		}, 1, "the load:", false},
		{"the load answers an error but went through", func(f *fakeAPI) {
			f.fault = func(call string) string {
				if call == "POST /api/load" {
					f.insts["alpha--script"], f.loads = f.instance("alpha--script", twinCmd), 1
					return "500"
				}
				return ""
			}
		}, 1, "the load:", false},
		{"still queued when the wait ends", func(f *fakeAPI) { f.loadAs = "queued" }, 1, "was not ready within", false},
		{"never ready", func(f *fakeAPI) { f.loadAs = "starting" }, 1, "still loading", true},
		{"ready only after the wait ended", func(f *fakeAPI) { f.loadAs, f.readyAfter = "starting", 60 }, 1, "was not ready within", false},
		{"the load fails after the wait ended", func(f *fakeAPI) {
			f.loadAs = "starting"
			f.fault = func(string) string {
				if f.reads > 60 {
					delete(f.insts, "alpha--script")
				}
				return ""
			}
		}, 1, "was not ready within", false},
		{"never ready, other clients wait for it", func(f *fakeAPI) {
			f.loadAs, f.onLoad = "starting", func() { twinOf(f)["waiters"] = 3 }
		}, 1, "still loading, with 3 request(s) waiting for it", true},
		{"the request answers an error", nth("POST /v1/chat/completions", "500", 1, always), 1, "the request:", false},
		{"the answer of the request is lost", nth("POST /v1/chat/completions", "drop", 1, always), 1, "the request:", false},
		{"another client's request in flight", func(f *fakeAPI) {
			f.onLoad = func() { twinOf(f)["in_flight"] = 1 }
		}, 1, "1 request(s) in flight", true},
		{"it takes a while to stop", func(f *fakeAPI) { f.stopReads = 5 }, 0, "passed", false},
		{"a client uses it for a while after the late load", func(f *fakeAPI) {
			f.loadAs, f.readyAfter = "starting", 60
			f.fault = func(string) string {
				if in := twinOf(f); in != nil && in["state"] == "ready" {
					in["in_flight"] = 0
					if f.reads < 70 {
						in["in_flight"] = 1
					}
				}
				return ""
			}
		}, 1, "was not ready within", false},
		{"the unload fails twice", nth("POST /api/unload", "500", 1, 2), 0, "passed", false},
		{"the unload always fails", nth("POST /api/unload", "500", 1, always), 1, "its unload failed", true},
		{"the status fails for good", nth("GET /api/status", "500", 2, always), 1, "the status cannot be read", true},
		{"loaded again by someone else", func(f *fakeAPI) {
			f.fault = func(call string) string {
				if call == "POST /v1/chat/completions" {
					twinOf(f)["created"] = "2026-12-28T10:00:00Z"
				}
				return ""
			}
		}, 1, "was loaded again since", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			quick(t)
			f, url := family(t)
			c.setup(f)
			file := filepath.Join(t.TempDir(), "tests.jsonl")
			code, _, errs := tool(t, "test", "alpha", "--api", url, "--file", file, "--apply", "--wait", "40ms")
			if code != c.code || !strings.Contains(errs, c.says) || lineCount(t, file) != 1 {
				t.Fatalf("exit %d, lines %d: %s", code, lineCount(t, file), errs)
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
			f.loadAs, f.readyAfter = c.loadAs, 20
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

// A load that goes on after an interrupt gets as long as the test would
// have waited for it, not only cleanupWait.
func TestModelTestWaitsForAnInterruptedLoad(t *testing.T) {
	quick(t)
	cleanupWait = 10 * time.Millisecond
	f, url := family(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.loadAs, f.readyAfter, f.onLoad = "starting", 60, cancel
	code, _, errs := toolCtx(t, ctx, "test", "alpha", "--api", url, "--file", filepath.Join(t.TempDir(), "tests.jsonl"), "--apply", "--wait", "30s")
	if code != 1 || len(f.insts) != 0 || strings.Contains(errs, "by hand") {
		t.Fatalf("exit %d, loaded %v: %s", code, f.insts, errs)
	}
}

// The twin is a profile any client may ask for. Whatever the test does to
// clean up, another client's load or request of the same twin goes on.
func TestModelTestNeverCutsAnotherClient(t *testing.T) {
	const twin = "alpha--script"
	// client is another client's instance of the twin: loading for its one
	// request, then serving it
	client := func(f *fakeAPI) map[string]any {
		in := f.instance(twin, twinCmd)
		in["state"], in["waiters"], in["created"] = "starting", 1, "2026-12-28T10:00:00Z"
		f.insts[twin] = in
		return in
	}
	serving := func(in map[string]any) { in["state"], in["waiters"], in["in_flight"] = "ready", 0, 1 }
	run := func(t *testing.T, ctx context.Context, f *fakeAPI, url string) (int, string) {
		code, _, errs := toolCtx(t, ctx, "test", "alpha", "--api", url, "--file", filepath.Join(t.TempDir(), "tests.jsonl"), "--apply", "--wait", "40ms")
		return code, errs
	}
	unloads := func(f *fakeAPI) (n int) {
		for _, c := range f.calls {
			if c == "POST /api/unload" {
				n++
			}
		}
		return n
	}
	const byHandText = `by hand: POST /api/unload {"model": "alpha--script"}`

	// 1: the test's load is queued, a client's request joins it, the test
	// withdraws its load, and the client's request loads the twin
	for _, how := range []string{"the wait ends", "interrupt"} {
		t.Run("a request joined the queued load, "+how, func(t *testing.T) {
			quick(t)
			f, url := family(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.loadAs = "queued"
			var theirs map[string]any
			reads := 0
			f.fault = func(call string) string {
				if call != "GET /api/status" || f.loads == 0 {
					return ""
				}
				switch reads++; {
				case reads == 1:
					f.queue = append(f.queue, map[string]any{"profile": twin, "waiters": 1, "client": true})
				case reads == 3 && how == "interrupt":
					cancel()
				case theirs == nil && unloads(f) > 0:
					f.queue, theirs = nil, client(f)
				case theirs != nil:
					theirs["in_flight"], theirs["state"], theirs["waiters"] = 0, "ready", 0 // served, idle: still not the test's
				}
				return ""
			}
			code, errs := run(t, ctx, f, url)
			if code != 1 || theirs == nil || f.insts[twin] == nil || unloads(f) != 1 || !strings.Contains(errs, "another client") || !strings.Contains(errs, byHandText) {
				t.Fatalf("exit %d, unloads %d, loaded %v: %s", code, unloads(f), f.insts, errs)
			}
		})
	}
	// 2: the test's load never went in, and the instance that shows up is a
	// client's
	for _, as := range []string{"500", "lost"} {
		t.Run("the load never went in, "+as, func(t *testing.T) {
			quick(t)
			f, url := family(t)
			var theirs map[string]any
			reads := 0
			f.fault = func(call string) string {
				switch {
				case call == "POST /api/load":
					theirs = client(f)
					if as == "lost" {
						panic(http.ErrAbortHandler)
					}
					return "500"
				case call == "GET /api/status" && theirs != nil:
					if reads++; reads == 5 {
						serving(theirs)
					}
				}
				return ""
			}
			code, errs := run(t, context.Background(), f, url)
			if code != 1 || f.insts[twin] == nil || unloads(f) != 0 || !strings.Contains(errs, "in use") || !strings.Contains(errs, byHandText) {
				t.Fatalf("exit %d, unloads %d, loaded %v: %s", code, unloads(f), f.insts, errs)
			}
		})
	}
	t.Run("the load never went in, a client's request is queued", func(t *testing.T) {
		quick(t)
		f, url := family(t)
		f.fault = func(call string) string {
			if call == "POST /api/load" {
				f.queue = append(f.queue, map[string]any{"profile": twin, "waiters": 1, "client": true})
				return "500"
			}
			return ""
		}
		code, errs := run(t, context.Background(), f, url)
		if code != 1 || len(f.queue) != 1 || unloads(f) != 1 || !strings.Contains(errs, "another client") || !strings.Contains(errs, byHandText) {
			t.Fatalf("exit %d, unloads %d, queued %v: %s", code, unloads(f), f.queue, errs)
		}
	})
	// 3: a client's request joins between the status read and the unload:
	// the scheduler refuses the unload, and the test waits for the request
	t.Run("a request joins just before the unload", func(t *testing.T) {
		quick(t)
		f, url := family(t)
		reads := 0
		f.fault = func(call string) string {
			in := f.insts[twin]
			switch {
			case call == "POST /api/unload" && unloads(f) == 1:
				in["in_flight"] = 1
			case call == "GET /api/status" && unloads(f) == 1:
				if reads++; reads == 5 {
					in["in_flight"] = 0
				}
			}
			return ""
		}
		code, errs := run(t, context.Background(), f, url)
		if code != 0 || reads < 5 || unloads(f) != 2 || len(f.insts) != 0 {
			t.Fatalf("exit %d, unloads %d, reads %d, loaded %v: %s", code, unloads(f), reads, f.insts, errs)
		}
	})
}

// The refusals of a plain unload, in the body the scheduler writes: only
// "queued" says that nothing of this tool is left.
func TestUnloadRefusals(t *testing.T) {
	for body, withdrawn := range map[string]bool{
		`{"error":{"code":409,"message":"alpha--script is not loaded; 1 waiting in the queue for it","param":null,"reason":"queued","type":"invalid_request_error"}}`: true,
		`{"error":{"code":409,"message":"alpha--script is loading","param":null,"reason":"busy","type":"invalid_request_error"}}`:                                     false,
		`{"error":{"code":409,"message":"a refusal without a reason","param":null,"type":"invalid_request_error"}}`:                                                   false,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(body))
		}))
		got, err := Loader{C: &Client{Base: srv.URL}}.unloadOnce(context.Background(), "alpha--script")
		srv.Close()
		if got != withdrawn || (err == nil) != withdrawn {
			t.Errorf("%s: withdrawn %v, %v", body, got, err)
		}
	}
}

// No request of the tool carries force: the word is in no string of its
// code, and the fake fails any test whose request has it.
func TestTheToolNeverSendsForce(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) < 10 {
		t.Fatalf("%d files, %v", len(files), err)
	}
	word := regexp.MustCompile(`(?i)\bforce\b`)
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if l, ok := n.(*ast.BasicLit); ok && l.Kind == token.STRING && word.MatchString(strings.ReplaceAll(l.Value, "in force", "")) {
				t.Errorf("%s: %s", name, l.Value)
			}
			return true
		})
	}
}
