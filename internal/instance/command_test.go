package instance

import (
	"reflect"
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

func TestExpandCommand(t *testing.T) {
	tests := []struct {
		name, in string
		want     []string
		wantErr  bool
	}{
		{"plain", "a b  c", []string{"a", "b", "c"}, false},
		{"port twice", "x --port ${PORT} --u http://h:${PORT}/", []string{"x", "--port", "7", "--u", "http://h:7/"}, false},
		{"double quotes keep spaces", `a "b c" d`, []string{"a", "b c", "d"}, false},
		{"single quotes literal", `a 'b "c" $d' e`, []string{"a", `b "c" $d`, "e"}, false},
		{"backslash space", `a b\ c`, []string{"a", "b c"}, false},
		{"escaped quote in double quotes", `a "b\"c"`, []string{"a", `b"c`}, false},
		{"backslash literal in double quotes", `a "b\nc"`, []string{"a", `b\nc`}, false},
		{"adjacent quoted pieces join", `a"b c"'d e'f`, []string{"ab cd ef"}, false},
		{"empty quoted arg kept", `a "" b`, []string{"a", "", "b"}, false},
		{"tabs and newlines separate", "a\tb\nc", []string{"a", "b", "c"}, false},
		{"unterminated double", `a "b`, nil, true},
		{"unterminated single", `a 'b`, nil, true},
		{"trailing backslash", `a b\`, nil, true},
		{"empty", "   ", nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ExpandCommand(tc.in, 7)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}
