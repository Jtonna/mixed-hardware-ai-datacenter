package wiremap

import (
	"strings"
	"testing"
)

// An alternative is bounded before it is split (PR #42 review): a run of
// spaces around "+" is refused, not stored; the longest real sum (three
// pointers at their longest) is still accepted.
func TestUsageAlternativeBounded(t *testing.T) {
	long := "/" + strings.Repeat("a", MaxPointerBytes-len("/b/")) + "/b"
	if len(long) != MaxPointerBytes {
		t.Fatalf("pointer of %d bytes", len(long))
	}
	sum := long + " + " + long + " + " + long
	if _, err := ParseUsage(map[string][]string{TokensIn: {sum}}); err != nil {
		t.Fatalf("the longest sum refused: %v", err)
	}
	for _, alt := range []string{
		"/usage/a" + strings.Repeat(" ", 1<<20) + "+ /usage/b",
		sum + " ",
	} {
		if _, err := ParseUsage(map[string][]string{TokensIn: {alt}}); err == nil || !strings.Contains(err.Error(), "at most") {
			t.Errorf("an alternative of %d bytes: %v", len(alt), err)
		}
	}
}

// A count too large to be one reads as unknown, never as a wrapped
// negative number (PR #42 review); a term too large is not added.
func TestUsageCountClamped(t *testing.T) {
	u, err := ParseUsage(map[string][]string{TokensIn: {"/usage/a + /usage/b"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		tail string
		want int
	}{
		{`{"usage":{"a":1e30,"prompt_tokens":5}}`, -1},
		{`{"usage":{"a":9e18,"b":9e18}}`, -1},
		{`{"usage":{"a":10,"b":1e30}}`, 10},
		{`{"usage":{"a":10,"b":5}}`, 15},
	} {
		if got := u.Read([]byte(c.tail)).TokensIn; got != c.want {
			t.Errorf("%s: tokens_in %d, want %d", c.tail, got, c.want)
		}
	}
	o, _ := ParseUsage(nil)
	if got := o.Read([]byte(`{"usage":{"prompt_tokens":1e30,"completion_tokens":7}}`)); got.TokensIn != -1 || got.TokensOut != 7 {
		t.Errorf("OpenAI places: %+v", got)
	}
}
