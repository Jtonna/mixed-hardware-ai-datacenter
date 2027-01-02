package llama_test

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/libtest"
)

// The library's parts 4 and 5 (the projection's arithmetic, the projection
// as a probe) have exactly these public names: a script can load every
// top-level name without a leading underscore, so each one is an addition
// that has to be kept.
func TestR6LibraryPublicNames(t *testing.T) {
	b, err := os.ReadFile(libtest.Path())
	if err != nil {
		t.Fatal(err)
	}
	_, part, ok := strings.Cut(string(b), "# ---- Part 4: the projection's arithmetic (R6) ----")
	if !ok {
		t.Fatal("no R6 part in the library")
	}
	var got []string
	for _, m := range regexp.MustCompile(`(?m)^(?:def +)?([A-Za-z][A-Za-z0-9_]*) *[(=]`).FindAllStringSubmatch(part, -1) {
		got = append(got, m[1])
	}
	slices.Sort(got)
	if want := []string{"ckpt_shares", "fit_parse", "probe_needs", "projected_shares"}; !slices.Equal(got, want) {
		t.Fatalf("public names of the R6 part: %q, want %q", got, want)
	}
}
