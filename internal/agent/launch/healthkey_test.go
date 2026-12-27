package launch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// keyedEngine answers its health path 200 only with "Authorization: Bearer
// <key>", 401 without, as sd-server does once started with --api-key-file.
func keyedEngine(t *testing.T, key string) (*httptest.Server, *[]string) {
	t.Helper()
	var seen []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(s.Close)
	return s, &seen
}

func TestHTTPHealthySendsTheKey(t *testing.T) {
	s, seen := keyedEngine(t, genKey)
	if HTTPHealthy(context.Background(), s.URL+"/health", "") {
		t.Fatal("ready without the key")
	}
	if !HTTPHealthy(context.Background(), s.URL+"/health", genKey) {
		t.Fatal("not ready with the key")
	}
	if (*seen)[0] != "" || (*seen)[1] != "Bearer "+genKey {
		t.Fatalf("headers %q", *seen)
	}
}

// A redirect is not followed: the key never goes to another address.
func TestHTTPHealthyFollowsNoRedirect(t *testing.T) {
	other, seen := keyedEngine(t, genKey)
	s := httptest.NewServer(http.RedirectHandler(other.URL+"/health", http.StatusFound))
	defer s.Close()
	if HTTPHealthy(context.Background(), s.URL+"/health", genKey) {
		t.Fatal("a redirect counted as ready")
	}
	if len(*seen) != 0 {
		t.Fatalf("the redirect target was asked: %q", *seen)
	}
}

// engineReady reads the key from the launch's key file (so an adopted launch
// has it too) and sends it; no key file, no header.
func TestEngineReadyReadsTheKeyFile(t *testing.T) {
	s, _ := keyedEngine(t, genKey)
	m := &Manager{}
	addr := s.Listener.Addr().String()
	kp := filepath.Join(t.TempDir(), "ln.key")
	if m.engineReady(context.Background(), addr, "/health", kp) {
		t.Fatal("ready with no key file")
	}
	if err := writeKey(kp, genKey); err != nil {
		t.Fatal(err)
	}
	if !m.engineReady(context.Background(), addr, "/health", kp) {
		t.Fatal("not ready with the key file")
	}
	os.Remove(kp)
	if m.engineReady(context.Background(), addr, "/health", "") {
		t.Fatal("ready without a key path")
	}
}
