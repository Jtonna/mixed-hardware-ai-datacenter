package scheduler

import (
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
)

// AllowlistEntry names the entry that pins a build with the digest the
// store has for it now (release review M2: such a build is not removed);
// none for a build the allowlist does not name, for an entry that pins
// other content, for a build not in the store, or with no allowlist.
func TestLocalLaunch_AllowlistEntry(t *testing.T) {
	l := locAllowed()
	d := enginestore.BuildDigest(locPkg)
	if e, ok := l.AllowlistEntry(locPkg.Ref); !ok || e != "loc/b1@sha256:"+d {
		t.Fatalf("the allowed build: %q %v", e, ok)
	}
	if _, ok := l.AllowlistEntry(enginestore.Ref{Engine: "loc", Build: "b2"}); ok {
		t.Fatal("a build the allowlist does not name")
	}
	other := locAllowed()
	other.Allowed[locPkg.Ref] = "sha256:" + strings.Repeat("0", 64)
	if _, ok := other.AllowlistEntry(locPkg.Ref); ok {
		t.Fatal("an entry that pins other content")
	}
	gone := locAllowed()
	gone.Allowed[enginestore.Ref{Engine: "gone", Build: "g1"}] = "sha256:" + d
	if _, ok := gone.AllowlistEntry(enginestore.Ref{Engine: "gone", Build: "g1"}); ok {
		t.Fatal("a build not in the store")
	}
	var none *LocalLaunch
	if _, ok := none.AllowlistEntry(locPkg.Ref); ok {
		t.Fatal("no allowlist")
	}
}
