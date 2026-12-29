package scheduler

import (
	"context"
	"os"
	"strings"
	"testing"
)

// A scheduler running as root with no user for its roles (RunAs nil) would
// start a role directly as root, with no helper, no no_new_privs and no
// limits: StartGeneric refuses that, before any key file is written
// (second-round review S5). cmd/llm-scheduler always sets RunAs as root;
// this guards every other caller.
func TestLocalLaunch_RootWithoutRunAsRefused(t *testing.T) {
	old := localGeteuid
	localGeteuid = func() int { return 0 }
	t.Cleanup(func() { localGeteuid = old })
	st := localStore(t)
	l := newLocalLaunch(t, st)
	l.rootAsRoot = false // as any caller outside this package's tests
	l.RunAs = nil
	_, err := l.StartGeneric(context.Background(), GenericLaunchSpec{IID: 77, Profile: "p", Role: "host", Local: true, Spec: localSpec()})
	if err == nil || !strings.Contains(err.Error(), "would run as root") {
		t.Fatalf("StartGeneric as root without RunAs: %v, want the refusal", err)
	}
	if ents, _ := os.ReadDir(l.KeyDir); len(ents) != 0 {
		t.Fatalf("key folder holds %d files after the refusal", len(ents))
	}
}
