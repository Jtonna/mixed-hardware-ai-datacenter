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
	"time"
)

// A version check that times out or cannot start does not count as a try:
// once its back-off has passed, Update fetches the same binary again. A wrong
// release still counts.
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
				restarts, now := 0, time.Now()
				u := SelfUpdater{Base: srv.URL, HTTP: srv.Client(), Exe: exe, AttemptPath: filepath.Join(dir, "attempt"),
					Restart: func(string) error { restarts++; return nil }, Version: c.first,
					Failed: &CheckBackoff{Now: func() time.Time { return now }}}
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

				if err := u.Update(context.Background(), "0.2.0"); err == nil || errors.Is(err, ErrUpdateNotRepeated) || downloads != 1 {
					t.Fatalf("inside the back-off: %v, downloads %d", err, downloads)
				}

				now = now.Add(time.Minute)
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

// The back-off after a failed version check doubles from 1 minute to 1 hour.
// Another release, another build of it and a check that worked start afresh.
func TestFailedVersionCheckBacksOff(t *testing.T) {
	release, body, downloads := "0.2.0", []byte("build 1"), 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/pool/release" {
			fmt.Fprintf(w, `{"release":"%s","agents":{"%s":{"path":"/bin/agent","sha256":"%s"}}}`, release, goosArch(), shaOf(body))
			return
		}
		downloads++
		w.Write(body)
	}))
	defer srv.Close()
	dir := t.TempDir()
	exe := filepath.Join(dir, "potluck-agent")
	os.WriteFile(exe, []byte("OLD"), 0o755)
	now := time.Now()
	fail := func(context.Context, string) (string, error) { return "", errors.New("no start") }
	u := SelfUpdater{Base: srv.URL, HTTP: srv.Client(), Exe: exe, AttemptPath: filepath.Join(dir, "attempt"),
		Version: fail, Failed: &CheckBackoff{Now: func() time.Time { return now }}}
	update := func(want int, when string) {
		t.Helper()
		before := downloads
		if err := u.Update(context.Background(), release); err == nil {
			t.Fatalf("%s: no error", when)
		}
		if got := downloads - before; got != want {
			t.Fatalf("%s: %d downloads, want %d", when, got, want)
		}
	}
	update(1, "first try")
	for _, m := range []int{1, 2, 4, 8, 16, 32, 60, 60} {
		wait := time.Duration(m) * time.Minute
		now = now.Add(wait - time.Second)
		update(0, fmt.Sprint("just before ", wait))
		now = now.Add(time.Second)
		update(1, fmt.Sprint("after ", wait))
	}
	fresh := func(what string) {
		t.Helper()
		update(1, what)
		now = now.Add(time.Minute - time.Second)
		update(0, what+", inside the first minute")
		now = now.Add(time.Second)
		update(1, what+", after the first minute")
	}
	release = "0.3.0"
	fresh("another release")
	body = []byte("build 2")
	fresh("another build of the release")

	// A check that worked. Here the binary then reports a wrong release, which
	// is recorded as before; without that record the build starts afresh.
	now = now.Add(time.Hour)
	u.Version = func(context.Context, string) (string, error) { return "0.1.0", nil }
	update(1, "a wrong release")
	now = now.Add(24 * time.Hour)
	update(0, "a wrong release, a day later")
	os.Remove(u.AttemptPath)
	u.Version = fail
	fresh("after a check that worked")
}
