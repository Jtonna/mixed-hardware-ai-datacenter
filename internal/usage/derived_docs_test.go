package usage

import (
	"os"
	"strings"
	"testing"
)

// The derived-rate marks are documented word for word, with the names
// /api/requests reads them back as (docs/script-profiles.md, "Derived
// rates"), and the release notes name the change.
func TestDerivedRatesDocumented(t *testing.T) {
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	doc := read("../../docs/script-profiles.md")
	i := strings.Index(doc, "### Derived rates")
	if i < 0 {
		t.Fatal(`docs/script-profiles.md has no "### Derived rates" section`)
	}
	sec := doc[i:]
	if j := strings.Index(sec[1:], "\n## "); j >= 0 {
		sec = sec[:j+1]
	}
	for _, want := range []string{MessageDecodeDerived, MessagePrefillDerived, MessageFirstTokenFromData,
		"`decode_tps_derived`", "`prefill_tps_derived`", "`first_token_from_data`", "**Accuracy.**", "lower bound", "kind: llama",
		"`rates_derived`", "(completion_tokens - 1) / (last_token_at - first_token_at)", "(prompt_tokens - cached_tokens) / (first_token_at - sent_at)",
		"never overwritten", "nothing is stored", "Expected error of a short answer", "Older schedulers"} {
		if !strings.Contains(sec, want) {
			t.Errorf("the Derived rates section lacks %q", want)
		}
	}
	if rel := read("../../docs/releases.md"); !strings.Contains(rel, "**Rates for engines that report only counts**") ||
		!strings.Contains(rel, "script-profiles.md#derived-rates") {
		t.Error("docs/releases.md does not name the derived rates")
	}
}
