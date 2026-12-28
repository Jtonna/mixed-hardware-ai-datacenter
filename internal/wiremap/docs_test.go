package wiremap

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every key a profile may insert is in the docs' "What the client sees",
// which says what each one changes in what a client receives.
func TestInsertableKeysDocumented(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "script-profiles.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	i := strings.Index(doc, "**What the client sees.**")
	if i < 0 {
		t.Fatal(`docs/script-profiles.md has no "What the client sees"`)
	}
	section := doc[i:]
	if j := strings.Index(section, "\n- **"); j > 0 {
		section = section[:j]
	}
	for k := range Insertable {
		if !strings.Contains(section, "`"+k+"`") {
			t.Errorf("%s is not in the docs' \"What the client sees\"", k)
		}
	}
}
