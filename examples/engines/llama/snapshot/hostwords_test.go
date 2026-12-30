package snapshot

import (
	"strings"
	"testing"
)

func TestHostWords(t *testing.T) {
	for in, want := range map[string]string{
		"ps9-ab12cd34": "ps9 ab12cd34", "Tower-LLM": "tower", "labbox2.lan": "labbox2 labbox", "my-gaming-pc": "gaming",
		"node-1": "", "gpu1": "", "02:00:00:00:00:01": "", "192.0.2.7": "", "den": "den", "desktop": "",
	} {
		if got := strings.Join(hostWords(in), " "); got != want {
			t.Errorf("hostWords(%q) = %q, want %q", in, got, want)
		}
	}
	x := func() string { return "X" }
	for _, c := range []struct{ word, in, want string }{
		{"mesa", "mesa", "X"}, {"mesa", "s1-mesa_gpu", "s1-X_gpu"}, {"mesa", "mesage", "mesage"}, {"mesa", "amesa", "amesa"},
		{"mesa", "Mesa2", "X2"}, {"mesa", "theMesaGPU", "theXGPU"},
		{"tower", "towergpu", "Xgpu"}, {"a10", "a100 a10", "a100 X"},
	} {
		if got := newWord(c.word).replace(c.in, x); got != c.want {
			t.Errorf("%s in %q: %q, want %q", c.word, c.in, got, c.want)
		}
	}
}

// Two nodes that share a word: the word gets a name of its own, not one of
// theirs. A pattern's word that is one node's is that node's.
func TestSharedHostWordNamesNoNode(t *testing.T) {
	a := newAnonymizer([]rawNode{{ID: "attic-tower"}, {ID: "cellar-tower"}, {ID: "kitchen-box"}}, "", []string{"kitchen-*", "garden*"})
	for in, want := range map[string]string{
		"s1-tower-alone": "s1-name-2-alone", "s1-attic-alone": "s1-node-a-alone", "cellar-tower": "node-b",
		"kitchen-*": "node-c-*", "garden*": "name-1*",
	} {
		if got := a.str(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
