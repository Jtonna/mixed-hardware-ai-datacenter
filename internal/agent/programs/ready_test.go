package programs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// A Sync cancelled during its library check marks nothing, whatever the
// check finds: not ready with the older list while the next Sync works, and
// not an error after the next one has made the node ready.
func TestSyncCancelledDuringTheLibraryCheck(t *testing.T) {
	older, newer := []byte("older program"), []byte("newer program")
	newSum := sha256.Sum256(newer)
	for _, c := range []struct {
		name     string
		missing  []string
		nextDone bool // the next Sync ends before the cancelled one
	}{
		{"nothing missing, the next still works", nil, false},
		{"a library missing, the next still works", []string{"libx.so.1"}, false},
		{"nothing missing, the next is done", nil, true},
		{"a library missing, the next is done", []string{"libx.so.1"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, _ := overlapManager(t, map[string][]byte{"/old": older, "/new": newer},
				func(_ string, b io.ReadCloser) io.ReadCloser { return b })
			var checks atomic.Int64
			inCheck, endCheck := make(chan struct{}), make(chan struct{})
			m.cfg.LibChecked = []string{"prog"}
			m.cfg.MissingLibs = func(string) ([]string, error) {
				if checks.Add(1) > 1 {
					return nil, nil
				}
				close(inCheck)
				<-endCheck
				return c.missing, nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			old, next := make(chan error, 1), make(chan error, 1)
			go func() { old <- m.Sync(ctx, progEntry("/old", older), nil) }()
			<-inCheck
			cancel()
			waiting, idle := make(chan struct{}), make(chan struct{})
			go func() {
				next <- m.Sync(context.Background(), progEntry("/new", newer), func(context.Context) bool {
					close(waiting)
					<-idle
					return true
				})
			}()
			<-waiting
			endOld := func() {
				close(endCheck)
				if err := <-old; err != context.Canceled {
					t.Errorf("the cancelled Sync returned %v", err)
				}
			}
			if !c.nextDone {
				endOld()
				if m.Ready() || m.Error() != nil {
					t.Errorf("while the next Sync works: ready %v, error %v", m.Ready(), m.Error())
				}
			}
			close(idle)
			if err := <-next; err != nil {
				t.Fatal(err)
			}
			if c.nextDone {
				endOld()
			}
			if e := m.Error(); !m.Ready() || e != nil {
				t.Errorf("after both: ready %v, error %v", m.Ready(), e)
			}
			if got := m.VerifiedFiles()[filepath.Join(m.Dir(), "prog")]; got != hex.EncodeToString(newSum[:]) {
				t.Errorf("verified %q, want the newer program", got)
			}
		})
	}
}

// A Sync cancelled before it begins, whose replacement is done by then,
// leaves the node ready.
func TestSyncCancelledBeforeItBegins(t *testing.T) {
	body := []byte("program")
	m, _ := overlapManager(t, map[string][]byte{"/p": body}, func(_ string, b io.ReadCloser) io.ReadCloser { return b })
	if err := m.Sync(context.Background(), progEntry("/p", body), nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.Sync(ctx, progEntry("/p", body), nil); err != context.Canceled {
		t.Errorf("the cancelled Sync returned %v", err)
	}
	if e := m.Error(); !m.Ready() || e != nil {
		t.Errorf("ready %v, error %v", m.Ready(), e)
	}
}
