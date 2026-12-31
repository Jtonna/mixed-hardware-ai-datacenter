//go:build linux

package enginesets

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// S1: what the link step made is checked after linking: a regular file
// with the manifest's mode. Anything else is removed and the file fetched.
func TestDedupeLinkResultCheckedAfterLink(t *testing.T) {
	for _, c := range []struct {
		name string
		link func(oldname, newname string) error
	}{
		{"symlink", os.Symlink},
		{"other mode", func(oldname, newname string) error {
			b, err := os.ReadFile(oldname)
			if err != nil {
				return err
			}
			if err := os.WriteFile(newname, b, 0o600); err != nil {
				return err
			}
			return os.Chmod(newname, 0o600)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "programs")
			rel := newRelease(t, root, map[string]string{"rpc-server": "the rpc-server bytes"}, 0o755)
			st := newStore()
			st.add("llama", "b1", map[string]string{"rpc-server": "the rpc-server bytes"}, nil)
			srv := httptest.NewServer(st)
			defer srv.Close()
			s := dedupeStore(t, srv, root, rel.shared, nil)
			s.link = c.link
			set := mustAcquire(t, s, "llama", "b1")
			p, _ := set.Program("rpc-server")
			fi, err := os.Lstat(p)
			if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o755 || stat(t, p).Nlink != 1 {
				t.Fatalf("kept what the link step made: %v %v", fi.Mode(), err)
			}
			if len(fileRequests(st)) != 1 {
				t.Fatal("not fetched")
			}
		})
	}
}

// N3: when a link that does not verify cannot be removed, no other source
// is tried; the fetch then refuses to write over it (O_EXCL) and the source
// stays as it was.
func TestDedupeRemoveFailureStops(t *testing.T) {
	root := filepath.Join(t.TempDir(), "programs")
	rel := newRelease(t, root, map[string]string{"a": "the rpc-server bytes", "b": "the rpc-server bytes"}, 0o755)
	for p := range rel.sums {
		os.WriteFile(p, []byte("THE RPC-SERVER BYTES"), 0o755) // changed since verified
	}
	st := newStore()
	st.add("llama", "b1", map[string]string{"rpc-server": "the rpc-server bytes"}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()
	s := dedupeStore(t, srv, root, rel.shared, nil)
	links := 0
	s.link = func(oldname, newname string) error { links++; return os.Link(oldname, newname) }
	s.unlink = func(string) error { return errors.New("injected: cannot remove") }
	if _, _, err := s.Acquire(context.Background(), "llama", "b1", 0); !errors.Is(err, ErrNotHeld) {
		t.Fatalf("err %v", err)
	}
	if links != 1 {
		t.Fatalf("%d link attempts after a failed removal, want 1", links)
	}
	for p := range rel.sums {
		if b, _ := os.ReadFile(p); string(b) != "THE RPC-SERVER BYTES" {
			t.Fatalf("%s changed: %q", p, b)
		}
	}
}

// N4: one debug line per file that falls back, naming how many sources
// were tried.
func TestDedupeOneDebugLinePerFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "programs")
	rel := newRelease(t, root, map[string]string{"a": "the rpc-server bytes", "b": "the rpc-server bytes"}, 0o755)
	st := newStore()
	st.add("llama", "b1", map[string]string{"rpc-server": "the rpc-server bytes"}, nil)
	srv := httptest.NewServer(st)
	defer srv.Close()
	var logs bytes.Buffer
	s := dedupeStore(t, srv, root, rel.shared, func(c *Config) {
		c.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	s.link = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EXDEV}
	}
	mustAcquire(t, s, "llama", "b1")
	if n := strings.Count(logs.String(), "engine set file not linked"); n != 1 || !strings.Contains(logs.String(), "tried=2") {
		t.Fatalf("%d lines:\n%s", n, logs.String())
	}
}
