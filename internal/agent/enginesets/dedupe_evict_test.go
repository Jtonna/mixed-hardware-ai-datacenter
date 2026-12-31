//go:build linux

package enginesets

import (
	"context"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// N1: to make room, a set whose removal frees no bytes (all its files are
// shared) is not evicted while another set frees some, and nothing is
// evicted when even every idle set would not make room.
func TestDedupeEvictionSkipsSetsThatFreeNothing(t *testing.T) {
	prog := strings.Repeat("p", 600)
	newStoreWith := func(t *testing.T) (*Store, *store) {
		root := filepath.Join(t.TempDir(), "programs")
		rel := newRelease(t, root, map[string]string{"llama-server": prog}, 0o755)
		st := newStore()
		st.add("llama", "b1", map[string]string{"llama-server": prog}, nil) // frees nothing
		st.add("own", "b1", map[string]string{"x": strings.Repeat("o", 450)}, nil)
		st.add("new", "b1", map[string]string{"y": strings.Repeat("n", 600)}, nil)
		srv := httptest.NewServer(st)
		t.Cleanup(srv.Close)
		return dedupeStore(t, srv, root, rel.shared, func(c *Config) { c.BudgetBytes = 1000 }), st
	}
	t.Run("the set that frees bytes goes", func(t *testing.T) {
		s, _ := newStoreWith(t)
		mustAcquire(t, s, "llama", "b1") // least recently used
		mustAcquire(t, s, "own", "b1")
		s.Release("llama", "b1")
		s.Release("own", "b1")
		mustAcquire(t, s, "new", "b1") // 450 + 600 > 1000: own/b1 must go
		if names(s) != "llama/b1,new/b1" {
			t.Fatal(names(s))
		}
	})
	t.Run("no eviction that cannot make room", func(t *testing.T) {
		s, _ := newStoreWith(t)
		mustAcquire(t, s, "llama", "b1")
		s.Release("llama", "b1")
		mustAcquire(t, s, "own", "b1") // in use: 450 + 600 never fits
		if _, _, err := s.Acquire(context.Background(), "new", "b1", 0); !errors.Is(err, ErrNotHeld) {
			t.Fatal(err)
		}
		if names(s) != "llama/b1,own/b1" {
			t.Fatal(names(s))
		}
	})
	t.Run("sets that share a file go together", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "programs")
		st := newStore()
		st.add("pair", "b1", map[string]string{"y": strings.Repeat("q", 300)}, nil)
		st.add("pair", "b2", map[string]string{"y": strings.Repeat("q", 300)}, nil)
		st.add("new", "b1", map[string]string{"z": strings.Repeat("z", 400)}, nil)
		srv := httptest.NewServer(st)
		defer srv.Close()
		s := dedupeStore(t, srv, root, nil, func(c *Config) { c.BudgetBytes = 500 })
		mustAcquire(t, s, "pair", "b1")
		mustAcquire(t, s, "pair", "b2")
		s.Release("pair", "b1")
		s.Release("pair", "b2")
		mustAcquire(t, s, "new", "b1") // 300 + 400 > 500: both pair sets go
		if names(s) != "new/b1" {
			t.Fatal(names(s))
		}
	})
}
