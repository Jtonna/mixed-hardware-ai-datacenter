package estimate

import "testing"

func TestKVBytesPerElement(t *testing.T) {
	for _, c := range []struct {
		q       string
		want    float64
		wantErr bool
	}{
		{"f16", 2, false}, {"q8_0", 1.0625, false}, {"q4_0", 0.5625, false},
		{"", 0, true}, {"F16", 0, true}, {"q5_0", 0, true},
	} {
		got, err := KVBytesPerElement(c.q)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("%q: got %v, %v", c.q, got, err)
		}
	}
}

func TestFitsMeasuredBoundary(t *testing.T) {
	for _, c := range []struct {
		budgets []int
		need    int
		want    bool
	}{
		{[]int{7800}, 7800, true},
		{[]int{7799}, 7800, false},
		{[]int{4000, 3800}, 7800, true},
		{[]int{4000, 3799}, 7800, false},
		{nil, 1, false},
		{nil, 0, true},
	} {
		if got := FitsMeasured(c.budgets, c.need); got != c.want {
			t.Errorf("%v need %d: got %v", c.budgets, c.need, got)
		}
	}
}

// Worked checks from design section 7.2.
func TestWorkedChecks(t *testing.T) {
	hostNode, laptop := 7895, 7629 // 8151-256, 7885-256
	t.Run("gemma host machine alone fits", func(t *testing.T) {
		if !FitsMeasured([]int{hostNode}, 7800) {
			t.Fatal("want fit")
		}
	})
	t.Run("gemma Nvidia laptop alone does not fit", func(t *testing.T) {
		if FitsMeasured([]int{laptop}, 7800) {
			t.Fatal("want no fit")
		}
	})
}
