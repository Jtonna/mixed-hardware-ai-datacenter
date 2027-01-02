package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// The --ui-dir front serves the files the way the real server does.
func TestUIDiskServesLikeServer(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"next/index.html":    "NEXT-PAGE",
		"next/app.js":        "NEXT-APP",
		"next/both.js":       "NEXT-BOTH",
		"both.js":            "OLD-BOTH",
		"only-old.css":       "OLD-CSS",
		"classic/index.html": "CLASSIC",
	}
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h := uiDiskHandler(dir)
	get := func(target string) (int, string) {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodGet, target, nil))
		b, _ := io.ReadAll(rec.Body)
		return rec.Code, string(b)
	}
	cases := []struct {
		target string
		code   int
		body   string
	}{
		{"/ui/", 200, "NEXT-PAGE"},
		{"/ui/app.js", 200, "NEXT-APP"},
		{"/ui/both.js", 200, "NEXT-BOTH"},
		{"/ui/only-old.css", 200, "OLD-CSS"},
		{"/ui/next/index.html", 404, ""},
		{"/ui/next/app.js", 404, ""},
		{"/ui/classic/index.html", 404, ""},
		{"/ui/classic", 404, ""},
		{"/ui/missing.js", 404, ""},
		{"/ui/../secret.js", 400, ""},
	}
	for _, c := range cases {
		code, body := get(c.target)
		if code != c.code || (c.code == 200 && body != c.body) {
			t.Errorf("%s: got %d %q, want %d %q", c.target, code, body, c.code, c.body)
		}
	}
}
