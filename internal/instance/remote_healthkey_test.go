package instance

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// keyedServer answers 200 only with "Authorization: Bearer <key>" and 401
// without, as an engine started with a key may (sd-server --api-key-file).
// It records the Authorization header of every request.
func keyedServer(t *testing.T, key string) (addr string, seen func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Get("Authorization"))
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(s.Close)
	return strings.TrimPrefix(s.URL, "http://"), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

const testKey = "k3y-0123456789abcdef"

// A generic launch (HealthWithKey) sends its own key on the health GET.
func TestRemoteChildHealthWithKey(t *testing.T) {
	addr, seen := keyedServer(t, testKey)
	c := NewRemoteChild(addr, nil, testKey, func(StopMode) {}, nil, nil)
	c.HealthPath, c.HealthWithKey, c.HealthTries, c.HealthEvery = "/", true, 2, 10*time.Millisecond
	c.SetReady()
	if err := c.WaitHealthy(context.Background()); err != nil {
		t.Fatalf("WaitHealthy: %v", err)
	}
	if s := seen(); len(s) != 1 || s[0] != "Bearer "+testKey {
		t.Fatalf("headers %q", s)
	}
}

// A host launch (llama, HealthWithKey false) sends no key, as before: an
// engine that wants one is not healthy.
func TestRemoteChildHealthWithoutKeyAsBefore(t *testing.T) {
	addr, seen := keyedServer(t, testKey)
	c := NewRemoteChild(addr, nil, testKey, func(StopMode) {}, nil, nil)
	c.HealthTries, c.HealthEvery = 2, 10*time.Millisecond
	c.SetReady()
	if err := c.WaitHealthy(context.Background()); err == nil {
		t.Fatal("healthy without the key")
	}
	for _, h := range seen() {
		if h != "" {
			t.Fatalf("a host launch's health GET sent %q", h)
		}
	}
}

// The key never follows a redirect.
func TestGetHealthFollowsNoRedirect(t *testing.T) {
	addr, seen := keyedServer(t, testKey)
	r := httptest.NewServer(http.RedirectHandler("http://"+addr+"/", http.StatusFound))
	defer r.Close()
	if err := getHealth(context.Background(), r.URL+"/", testKey); err == nil {
		t.Fatal("a redirect counted as healthy")
	}
	if len(seen()) != 0 {
		t.Fatalf("the redirect target was asked: %q", seen())
	}
}
