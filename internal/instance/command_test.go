package instance

import (
	"testing"
)

func TestRenderCommand(t *testing.T) {
	tests := []struct {
		argv []string
		want string
	}{
		{[]string{"a", "b"}, "a b"},
		{[]string{"a", "b c"}, "a 'b c'"},
		{[]string{"a", ""}, "a ''"},
		{[]string{"a", "it's"}, `a 'it'\''s'`},
		{[]string{"--rpc", "1.2.3.4:5,6.7.8.9:1"}, "--rpc 1.2.3.4:5,6.7.8.9:1"},
	}
	for _, tc := range tests {
		if got := RenderCommand(tc.argv); got != tc.want {
			t.Errorf("RenderCommand(%q) = %q, want %q", tc.argv, got, tc.want)
		}
	}
}
