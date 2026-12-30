package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// A version check that times out or cannot start does not count as a try:
// the next Update fetches the same binary again. A wrong release still does.
func TestFailedVersionCheckIsNotRecordedAsTried(t *testing.T) {
	body := []byte("not a program")
	says := func(release string) func(context.Context, string) (string, error) {
		return func(context.Context, string) (string, error) { return release, nil }
	}
	for _, c := range []struct {
		name  string
		first func(context.Context, string) (string, error)
	}{
		{"timeout", func(context.Context, string) (string, error) { return "", context.DeadlineExceeded }},
		{"failed start", ExecVersion},
	} {
		for _, second := range []string{"0.2.0", "0.1.0"} {
			t.Run(c.name+", then "+second, func(t *testing.T) {
				downloads := 0
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/api/pool/release" {
						fmt.Fprintf(w, `{"release":"0.2.0","agents":{"%s":{"path":"/bin/agent","sha256":"%s"}}}`, goosArch(), shaOf(body))
						return
					}
					downloads++
					w.Write(body)
				}))
				defer srv.Close()
				dir := t.TempDir()
				exe := filepath.Join(dir, "potluck-agent")
				os.WriteFile(exe, []byte("OLD"), 0o755)
				restarts := 0
				u := SelfUpdater{Base: srv.URL, HTTP: srv.Client(), Exe: exe, AttemptPath: filepath.Join(dir, "attempt"),
					Restart: func(string) error { restarts++; return nil }, Version: c.first}
				if err := u.Update(context.Background(), "0.2.0"); err == nil || errors.Is(err, ErrUpdateNotRepeated) {
					t.Fatalf("the failed check: %v", err)
				}
				for _, p := range []string{u.AttemptPath, exe + ".part"} {
					if _, err := os.Stat(p); !os.IsNotExist(err) {
						t.Errorf("%s is left: %v", filepath.Base(p), err)
					}
				}
				if b, _ := os.ReadFile(exe); string(b) != "OLD" || restarts != 0 {
					t.Fatalf("installed after a failed check: %q, restarts %d", b, restarts)
				}

				u.Version = says(second)
				err := u.Update(context.Background(), "0.2.0")
				if errors.Is(err, ErrUpdateNotRepeated) || downloads != 2 {
					t.Fatalf("not tried again: %v, downloads %d", err, downloads)
				}
				if good := second == "0.2.0"; good != (err == nil) || good != (restarts == 1) {
					t.Fatalf("the second try: %v, restarts %d", err, restarts)
				}
				// Installed, or a wrong release: from here it is recorded.
				if err := u.Update(context.Background(), "0.2.0"); !errors.Is(err, ErrUpdateNotRepeated) || downloads != 2 {
					t.Fatalf("a third try: %v, downloads %d", err, downloads)
				}
			})
		}
	}
}
