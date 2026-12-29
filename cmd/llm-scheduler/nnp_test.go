package main

import "testing"

// The NoNewPrivs line of /proc/self/status: set, unset, missing (an old
// kernel) or unreadable values. Only a found 0 makes the start warn.
func TestNoNewPrivsFromStatus(t *testing.T) {
	head := "Name:\tllm-scheduler\nUmask:\t0022\nState:\tS (sleeping)\n"
	tail := "Seccomp:\t2\nSeccomp_filters:\t1\n"
	for _, c := range []struct {
		name, status string
		set, found   bool
	}{
		{"set", head + "NoNewPrivs:\t1\n" + tail, true, true},
		{"unset", head + "NoNewPrivs:\t0\n" + tail, false, true},
		{"spaces", head + "NoNewPrivs:   1   \n", true, true},
		{"missing", head + tail, false, false},
		{"odd value", head + "NoNewPrivs:\tx\n", false, false},
		{"last line, no newline", head + "NoNewPrivs:\t0", false, true},
		{"prefix only", head + "NoNewPrivsX:\t0\n", false, false},
		{"empty", "", false, false},
	} {
		set, found := noNewPrivsFromStatus(c.status)
		if set != c.set || found != c.found {
			t.Errorf("%s: set %v found %v, want %v %v", c.name, set, found, c.set, c.found)
		}
	}
}
