package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/wiremap"
)

// A usage pointer with an array index reads through Forward (the R8 review
// found "/usage/arr/-1" panicking here; wiremap now refuses it and its
// read is bounded, TestUsageArrayIndex). And a panic while reading the
// figures, outside a test binary, leaves the answer as it was sent, the
// request not failed and the figures unread.
func TestFiguresNeverEndTheRequest(t *testing.T) {
	answer := `{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":3,"completion_tokens":1,"arr":[1,2]}}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, answer)
	}))
	defer up.Close()
	forward := func(u *wiremap.Usage) (Result, string) {
		res := make(chan Result, 1)
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			res <- Forward(w, r, Options{Addr: strings.TrimPrefix(up.URL, "http://"), Usage: u})
		}))
		defer front.Close()
		resp, err := http.Post(front.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m"}`))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return <-res, string(b)
	}

	u, err := wiremap.ParseUsage(map[string][]string{wiremap.TokensReused: {"/usage/arr/1"}})
	if err != nil {
		t.Fatal(err)
	}
	if r, body := forward(u); body != answer || r.Status != 200 || r.InputTokens != 3 || r.OutputTokens != 1 || r.CachedTokens != 2 {
		t.Fatalf("%+v %q", r, body)
	}

	// A panic in the readers, as on a live server (not a test binary).
	was := inTestBinary
	inTestBinary = func() bool { return false }
	figuresPanicHook = func() { panic("a bug in a reader") }
	defer func() { inTestBinary, figuresPanicHook = was, nil }()
	for _, u := range []*wiremap.Usage{u, nil} {
		r, body := forward(u)
		if body != answer || r.Status != 200 || r.Reason() != "" || r.Err != nil ||
			r.InputTokens != -1 || r.OutputTokens != -1 || r.TokensPerSecond != -1 || r.CachedTokens != -1 ||
			r.PromptMS != -1 || r.PredictedMS != -1 || r.PromptPerSecond != -1 {
			t.Fatalf("usage %v: %+v %q", u != nil, r, body)
		}
	}
}

// Under go test the guard is on: a panic in the readers is not hidden.
func TestFiguresGuardKnowsATestBinary(t *testing.T) {
	if !inTestBinary() {
		t.Fatal("a test binary not recognised: a reader's panic would be hidden in tests")
	}
}
