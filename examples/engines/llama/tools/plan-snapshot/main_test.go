package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const status = `{"instances": [], "queue": [], "view": {"nodes": [
 {"id": "garage-box", "hostname": "garage-box", "addr": "192.0.2.7:50052", "online": true, "priority": 1, "total_mib": 8000, "free_mib": 7000, "live_budget_mib": 6800}]}}`

const export = `{"format": "llm-scheduler-config/1", "revision": 3, "settings": {}, "profiles": {"m": {"model": "m.gguf", "ctx": 4096}}}`

func fake(calls *[]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls = append(*calls, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/api/status":
			io.WriteString(w, status)
		case "/api/config/export":
			io.WriteString(w, export)
		case "/api/plan":
			io.WriteString(w, `{"model": "m", "action": "start", "placement": [{"id": "garage-box", "addr": "192.0.2.7:50052", "budget_mib": 6800}]}`)
		default:
			http.NotFound(w, r)
		}
	})
}

func TestRecordThenCheck(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(fake(&calls))
	defer srv.Close()
	dir := t.TempDir()
	out, mp := filepath.Join(dir, "s.json"), filepath.Join(dir, "private", "m.json")
	_ = os.MkdirAll(filepath.Dir(mp), 0o700)
	var so, se bytes.Buffer
	if code := run([]string{"--api", srv.URL, "--out", out, "--mapping", mp}, &so, &se); code != 0 {
		t.Fatalf("record: %d %s", code, se.String())
	}
	if len(calls) != 4 { // the last, plan-inputs, is answered 404: an older scheduler
		t.Fatalf("calls %v", calls)
	}
	b, _ := os.ReadFile(out)
	if strings.Contains(string(b), "garage") || strings.Contains(string(b), "192.0.2.7") {
		t.Fatalf("not anonymized: %s", b)
	}
	so.Reset()
	if code := run([]string{"--check", out, "--mapping", mp}, &so, &se); code != 0 || !strings.Contains(so.String(), "clean") {
		t.Fatalf("check: %d %s %s", code, so.String(), se.String())
	}
	// a snapshot with an address in it fails the check
	bad := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(bad, []byte(strings.Replace(string(b), "node-a:50052", "192.0.2.7:50052", 1)), 0o644)
	so.Reset()
	if code := run([]string{"--check", bad}, &so, &se); code != 1 || !strings.Contains(so.String(), "an address") {
		t.Fatalf("bad check: %d %s", code, so.String())
	}
	// with the mapping, the real name is found too
	_ = os.WriteFile(bad, []byte(strings.Replace(string(b), `"m.gguf"`, `"garage-box.gguf"`, 1)), 0o644)
	so.Reset()
	if code := run([]string{"--check", bad, "--mapping", mp}, &so, &se); code != 1 || !strings.Contains(so.String(), "garage-box") {
		t.Fatalf("mapping check: %d %s", code, so.String())
	}
}

func TestUsageSaysWhatItCalls(t *testing.T) {
	var so, se bytes.Buffer
	if code := run(nil, &so, &se); code != 2 {
		t.Fatalf("no args: %d", code)
	}
	for _, s := range []string{"GET /api/config/export", "GET /api/status", "POST /api/plan", "refuses every other call", "private"} {
		if !strings.Contains(se.String(), s) {
			t.Errorf("help lacks %q", s)
		}
	}
	if code := run([]string{"--api", "http://127.0.0.1:1", "--out", "x"}, &so, &se); code != 2 {
		t.Fatalf("no mapping: %d", code)
	}
}
