package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/proxy"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/usage"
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

// An images timeout is the timeout (504, row "timeout") when the client is
// still there, also when our own read cut of an upload still arriving
// cancelled the request's context (issue #65).
func TestImagesTimedOut(t *testing.T) {
	expired, c1 := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer c1()
	running, c2 := context.WithTimeout(context.Background(), time.Hour)
	defer c2()
	live := context.Background()
	gone, c3 := context.WithCancel(context.Background())
	c3()
	for _, c := range []struct {
		name          string
		ictx, req     context.Context
		readCut, want bool
	}{
		{"deadline out, client there", expired, live, false, true},
		{"deadline out, request context cancelled by our own read cut", expired, gone, true, true},
		{"deadline out, the client left", expired, gone, false, false},
		{"deadline not out", running, live, false, false},
		{"deadline not out, our own read cut", running, gone, true, false},
	} {
		if got := imagesTimedOut(c.ictx, c.req, c.readCut); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A timed-out images request whose answer had not started gets the 504
// from handleV1: its row records that 504, not the proxy's 499; one whose
// answer had started keeps the status sent.
func TestImagesEndTimeoutRecordsWhatTheClientGot(t *testing.T) {
	for _, c := range []struct {
		name         string
		status, want int
	}{
		{"nothing sent: the 504", statusClientClosed, http.StatusGatewayTimeout},
		{"the answer had started", http.StatusOK, http.StatusOK},
	} {
		e := imagesEnd(resultEnd(proxy.Result{Status: c.status}), proxy.Result{Status: c.status}, nil, true, time.Second)
		if e.HTTPStatus != c.want || e.Status != usage.StatusFailed || e.Reason != "timeout" {
			t.Errorf("%s: http_status %d, %s/%s; want %d, failed/timeout", c.name, e.HTTPStatus, e.Status, e.Reason, c.want)
		}
	}
}
