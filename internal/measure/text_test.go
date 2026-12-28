package measure

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// Every text of a row is bounded: error texts and reasons are cut, a row
// with a longer text is refused.
func TestTextsAreBounded(t *testing.T) {
	long := strings.Repeat("é", MaxTextBytes) // 2 bytes each
	c := Cut(long)
	if len(c) > MaxTextBytes || !utf8.ValidString(c) || !strings.HasSuffix(c, " ...") {
		t.Fatalf("cut %d bytes, valid %v", len(c), utf8.ValidString(c))
	}
	if Cut("short") != "short" {
		t.Fatal("cut a short text")
	}
	ok := Row{ID: ID{Key: "k", Node: "n", Engine: "e", Digest: "b"}}
	for name, mod := range map[string]func(*Row){
		"reduce_error":     func(r *Row) { r.ReduceError = long },
		"reduce_end_error": func(r *Row) { r.ReduceEndError = long },
		"kill reason":      func(r *Row) { r.Kills = []Kill{{Reason: long}} },
		"profile":          func(r *Row) { r.Profile = long },
		"role":             func(r *Row) { r.Role = long },
		"node_kind":        func(r *Row) { r.NodeKind = long },
		"key":              func(r *Row) { r.Key = long },
		"node":             func(r *Row) { r.Node = long },
		"engine":           func(r *Row) { r.Engine = long },
		"build":            func(r *Row) { r.Build = long },
		"digest":           func(r *Row) { r.Digest = long },
	} {
		r := ok
		mod(&r)
		if err := Check(r); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := Check(ok); err != nil {
		t.Fatal(err)
	}
}
