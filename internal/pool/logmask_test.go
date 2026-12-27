package pool

import (
	"strings"
	"testing"
)

// A key split between two log fetches is masked whole: the unterminated
// line is held until its newline, or the end.
func TestMaskLogSplitKey(t *testing.T) {
	key := "Fi7Y3HQmjvYAPiZHr2hH987XfRWwcneM"
	l := &launch{mask: map[string]string{"w1": key}}
	var got strings.Builder
	got.Write(l.maskLog([]byte("start --setenv=K="+key[:10]), false))
	if got.Len() != 0 {
		t.Fatalf("an unterminated line was passed on: %q", got.String())
	}
	got.Write(l.maskLog([]byte(key[10:]+" end\nnext "+key[:5]), false))
	got.Write(l.maskLog([]byte(key[5:]), true))
	if want := "start --setenv=K={key:w1} end\nnext {key:w1}"; got.String() != want {
		t.Fatalf("got %q, want %q", got.String(), want)
	}
	// An overlong line is passed on in parts, never cut inside a key.
	long := strings.Repeat("x", maskHoldMax) + key + strings.Repeat("y", 3)
	for cut := maskHoldMax; cut <= len(long); cut++ {
		l := &launch{mask: map[string]string{"w1": key}}
		out := string(l.maskLog([]byte(long[:cut]), false)) + string(l.maskLog([]byte(long[cut:]), true))
		if strings.Contains(out, key[:8]) || out != strings.Repeat("x", maskHoldMax)+"{key:w1}yyy" {
			t.Fatalf("cut %d: %q", cut, out[maskHoldMax-4:])
		}
	}
}
