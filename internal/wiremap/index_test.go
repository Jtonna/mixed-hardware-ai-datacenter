package wiremap

import (
	"strings"
	"testing"
)

// An array index segment: a canonical one reads the element; one past the
// end, on an object (where it is a key), or on a string gives nothing; a
// negative, signed, "-" or leading-zero one is refused when the plan is
// made.
func TestUsageArrayIndex(t *testing.T) {
	for _, p := range []string{"/usage/arr/-1", "/usage/arr/-0", "/usage/arr/-", "/usage/arr/01", "/usage/arr/00", "/usage/-/x", "/usage/-12/x"} {
		if _, err := ParseUsage(map[string][]string{TokensIn: {p}}); err == nil || !strings.Contains(err.Error(), "not an array index") {
			t.Errorf("%s: %v, want refused", p, err)
		}
	}
	for _, p := range []string{"/usage/arr/0", "/usage/arr/10", "/usage/a-b", "/usage/-x", "/usage/x-1"} {
		if _, err := ParseUsage(map[string][]string{TokensIn: {p}}); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}

	read := func(p, doc string) int {
		u, err := ParseUsage(map[string][]string{TokensIn: {p}})
		if err != nil {
			t.Fatal(err)
		}
		return u.Read([]byte(doc)).TokensIn
	}
	doc := `{"usage":{"arr":[5,6,7,8,9,10,11,12,13,14,15],"obj":{"0":3,"10":4},"str":"abc","nested":[[1,2],[3,4]]}}`
	for _, c := range []struct {
		p    string
		want int
	}{
		{"/usage/arr/0", 5},
		{"/usage/arr/10", 15},
		{"/usage/arr/11", -1},                      // one past the end
		{"/usage/arr/99999999999999999999999", -1}, // too large for an int
		{"/usage/obj/0", 3},                        // on an object it is a key
		{"/usage/obj/10", 4},
		{"/usage/str/0", -1}, // on a string: nothing
		{"/usage/nested/1/0", 3},
		{"/usage/nested/2/0", -1},
	} {
		if got := read(c.p, doc); got != c.want {
			t.Errorf("%s: %d, want %d", c.p, got, c.want)
		}
	}

	// The read itself never indexes out of range, even for a pointer the
	// plan check would refuse (it is the last line of defence).
	for _, seg := range []string{"-1", "-0", "-", "01", "+1", " 1", "", "-9223372036854775808"} {
		u := &Usage{alts: map[string][][]pointer{TokensIn: {{{raw: "/usage/arr/" + seg, segs: []string{"usage", "arr", seg}}}}}}
		if got := u.Read([]byte(doc)).TokensIn; got != -1 {
			t.Errorf("segment %q: %d, want -1", seg, got)
		}
	}
}

// No pointer the plan check accepts, on any document, panics the read;
// nor does any raw pointer that skips the check.
func FuzzUsageRead(f *testing.F) {
	f.Add("/usage/arr/-1", `{"usage":{"arr":[1,2]}}`)
	f.Add("/usage/arr/0", `{"usage":{"arr":[1,2]}}`)
	f.Add("/usage/prompt_tokens + /timings/cache_n", `data: {"usage":{"prompt_tokens":3},"timings":{"cache_n":2}}`)
	f.Add("/a/0/1/2", `{"a":[[0,[0,0,7]]]}`)
	f.Add("/a/b", `{"a":{"b":"x"}} {"a":`)
	f.Fuzz(func(t *testing.T, ptr, doc string) {
		if u, err := ParseUsage(map[string][]string{TokensIn: {ptr}}); err == nil {
			u.Read([]byte(doc))
		}
		if !strings.HasPrefix(ptr, "/") || strings.Contains(ptr, "+") {
			return
		}
		segs := strings.Split(ptr[1:], "/")
		if len(segs) < 2 {
			return
		}
		u := &Usage{alts: map[string][][]pointer{TokensIn: {{{raw: ptr, segs: segs}}}, DecodeTPS: {{{raw: ptr, segs: segs}}}}}
		u.Read([]byte(doc))
	})
}
