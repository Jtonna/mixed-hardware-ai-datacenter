package api

import "testing"

// hasName: whole tokens and whole path segments only.
func TestHasName(t *testing.T) {
	for _, tc := range []struct {
		text       string
		file, last bool // last: wanted when only a path's last segment counts
	}{
		{"w.bin", true, true},
		{"a/w.bin", true, true},
		{`C:\m\w.bin`, true, true},
		{"w.bin/x", true, false},
		{"{file:w.bin}", true, true},
		{"--f=w.bin,3", true, true},
		{"use w.bin.", true, true},
		{"use w.bin. Then", true, true},
		{"w.bin...", true, true},
		{"w.bin..old", false, false},
		{"w.bin.old", false, false},
		{"w.binary", false, false},
		{"xw.bin", false, false},
		{".w.bin", false, false},
		{"my-w.bin", false, false},
		{"my_w.bin", false, false},
		{"w.bin-2", false, false},
		{"w.bin+x", false, false},
		{"\u00e9w.bin", false, false},
		{"w.bin\u00e9", false, false},
		{"xw.bin w.bin", true, true}, // a later one counts
		{"w.binw.bin", false, false},
		{"\xffw.bin", true, true},
		{"W.bin", false, false},
		{"w_bin", false, false},
		{"", false, false},
	} {
		if got := hasName(tc.text, "w.bin", false); got != tc.file {
			t.Errorf("hasName(%q) = %v", tc.text, got)
		}
		if got := hasName(tc.text, "w.bin", true); got != tc.last {
			t.Errorf("hasName(%q, last) = %v", tc.text, got)
		}
	}
	if hasName("x", "", false) {
		t.Error("an empty name")
	}
}
