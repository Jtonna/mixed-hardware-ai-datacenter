package proxy

import "testing"

// The scanner's work is linear in the stream: the bytes it hands to the
// JSON check, counted (deterministic, whatever the machine's load), are a
// small multiple of the stream's size at every size, up to the line cap.
// Before the fix the joined data was checked again after every data line:
// the count grew with the square of the event (n lines: about 4.5 n^2
// bytes).
func TestTokenScanLinearWork(t *testing.T) {
	was := jsonValid
	defer func() { jsonValid = was }()
	var checked int
	jsonValid = func(b []byte) bool { checked += len(b); return was(b) }
	for _, n := range []int{1000, 10000, 100000} {
		stream := multiLineEvent(n)
		checked = 0
		if !scanIn4K(stream) {
			t.Fatalf("%d lines: the token after the event was not found", n)
		}
		if checked > 2*len(stream) {
			t.Errorf("%d lines (%d bytes): %d bytes checked, more than twice the stream", n, len(stream), checked)
		}
	}
}
