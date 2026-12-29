package scheduler

import (
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
)

// A malformed list returns its error and every entry that parses, before
// and after the bad one (release review S1: the pins of a refused list).
func TestParseLocalEngines_MalformedKeepsTheValidEntries(t *testing.T) {
	a, b := "toy/b2@sha256:"+strings.Repeat("a", 64), "toy/b3@sha256:"+strings.Repeat("b", 64)
	m, err := ParseLocalEngines(a + ",toy/b9@sha256:XYZ," + b)
	if err == nil || !strings.Contains(err.Error(), "toy/b9@sha256:XYZ") {
		t.Fatalf("err %v", err)
	}
	if len(m) != 2 || m[enginestore.Ref{Engine: "toy", Build: "b2"}] != "sha256:"+strings.Repeat("a", 64) || m[enginestore.Ref{Engine: "toy", Build: "b3"}] == "" {
		t.Fatalf("entries %v", m)
	}
}
