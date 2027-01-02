package fleet

import "testing"

func TestParseTotalUsed(t *testing.T) {
	ok := []struct {
		in          string
		total, used int
	}{
		{"8151, 2100\n", 8151, 2100},
		{"8151,2100", 8151, 2100},
		{"\r\n8151, 2100\r\n8192, 5\r\n", 8151, 2100}, // first GPU only
	}
	for _, c := range ok {
		tot, used, err := ParseTotalUsed([]byte(c.in))
		if err != nil || tot != c.total || used != c.used {
			t.Errorf("%q: %d %d %v", c.in, tot, used, err)
		}
	}
	for _, bad := range []string{"", "\n", "garbage", "8151", "8151, x", "a, 5", "8151, 2100, 3", "-1, 5"} {
		if _, _, err := ParseTotalUsed([]byte(bad)); err == nil {
			t.Errorf("%q: expected error", bad)
		}
	}
}
