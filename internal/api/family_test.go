package api

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

func TestFamilyRouteAllowLists(t *testing.T) {
	tests := []struct {
		family, path string
		ok           bool
	}{
		{"", "/v1/images/generations", true}, // not known yet: decided after the lease
		{scheduler.FamilyChat, "/v1/chat/completions", true},
		{scheduler.FamilyChat, "/v1/completions", true},
		{scheduler.FamilyChat, "/v1/embeddings", true},
		{scheduler.FamilyChat, "/v1/images/generations", false},
		{scheduler.FamilyChat, "/v1/audio/speech", false},
		{scheduler.FamilyImages, "/v1/images/generations", true},
		{scheduler.FamilyImages, "/v1/images/edits", true},
		{scheduler.FamilyImages, "/v1/images/variations", false},
		{scheduler.FamilyImages, "/v1/chat/completions", false},
		{scheduler.FamilyAudio, "/v1/audio/transcriptions", true},
		{scheduler.FamilyAudio, "/v1/audio/speech", true},
		{scheduler.FamilyAudio, "/v1/chat/completions", false},
		{"video", "/v1/chat/completions", false},
	}
	for _, tc := range tests {
		why := familyRoute(tc.family, tc.path)
		if (why == "") != tc.ok {
			t.Errorf("%s %s: got %q, want ok=%v", tc.family, tc.path, why, tc.ok)
		}
		if why != "" && tc.family != "video" && !strings.Contains(why, tc.path) {
			t.Errorf("%s %s: the reason names the route: %q", tc.family, tc.path, why)
		}
	}
}

func TestImageCounterCountsAcrossWrites(t *testing.T) {
	rec := httptest.NewRecorder()
	c := &imageCounter{ResponseWriter: rec}
	body := `{"created":1,"data":[{"b64_json":"AAAA"},{"b64_json":"BBBB"},{"url":"http://x/y.png"}]}`
	// split the body in small pieces so keys straddle writes
	for i := 0; i < len(body); i += 5 {
		end := min(i+5, len(body))
		c.Write([]byte(body[i:end]))
	}
	if c.n != 3 {
		t.Fatalf("counted %d images, want 3", c.n)
	}
	if rec.Body.String() != body {
		t.Fatal("the answer passes through unchanged")
	}
}
