package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/audit"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/proxy"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/usage"
)

// API families of kind: script profiles (the plan's api field). A script
// instance serves only the routes of its family; any other /v1 route is
// refused with 400 before it reaches the engine. Other kinds serve every
// /v1 route as before.
//
//	chat    every /v1 route but /v1/images/* and /v1/audio/* (OpenAI
//	        chat, completions, embeddings, responses ...); usage from the
//	        answer's OpenAI usage object
//	images  /v1/images/generations and /v1/images/edits; one request at a
//	        time per instance, no stall rule, defaults.images_request_timeout
//	audio   /v1/audio/* only

// imagesRoutes are the routes of the images family.
var imagesRoutes = map[string]bool{"/v1/images/generations": true, "/v1/images/edits": true}

// familyRoute says why path is not a route of family ("" when it is, or
// when the family is not known yet: the check after the lease decides).
func familyRoute(family, path string) string {
	switch family {
	case "":
		return ""
	case scheduler.FamilyChat:
		if strings.HasPrefix(path, "/v1/images/") || strings.HasPrefix(path, "/v1/audio/") {
			return fmt.Sprintf("%s is not a route of this model: it serves the chat family (OpenAI chat, completions and embeddings routes)", path)
		}
		return ""
	case scheduler.FamilyImages:
		if !imagesRoutes[path] {
			return fmt.Sprintf("%s is not a route of this model: it serves the images family (/v1/images/generations and /v1/images/edits)", path)
		}
		return ""
	case scheduler.FamilyAudio:
		if !strings.HasPrefix(path, "/v1/audio/") {
			return fmt.Sprintf("%s is not a route of this model: it serves the audio family (/v1/audio/...)", path)
		}
		return ""
	}
	return fmt.Sprintf("this model's plan names API family %q, which this release does not serve", family)
}

// imageCounter passes an images answer through and counts the images in it
// (the "b64_json" and "url" keys of its data entries), for the request log.
type imageCounter struct {
	http.ResponseWriter
	n    int
	tail []byte // the last bytes of the previous write: a key split across two writes
}

var imageKeys = [][]byte{[]byte(`"b64_json"`), []byte(`"url"`)}

func (c *imageCounter) Write(p []byte) (int, error) {
	buf := append(c.tail, p...)
	for _, k := range imageKeys {
		c.n += bytes.Count(buf, k)
		// a key wholly inside the kept tail was counted with the last write
		c.n -= bytes.Count(c.tail, k)
	}
	keep := 16
	if len(buf) < keep {
		keep = len(buf)
	}
	c.tail = append(c.tail[:0], buf[len(buf)-keep:]...)
	return c.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the connection (flush, deadlines).
func (c *imageCounter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// Flush passes a flush on.
func (c *imageCounter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// statusClientClosed is the status the proxy reports when nothing was sent.
const statusClientClosed = 499

// wrongFamilyEnd is the request log's end of a request refused because its
// route is outside the model's family.
func wrongFamilyEnd(why string) usage.End {
	return usage.End{Status: usage.StatusRefused, Reason: "wrong_family", Message: why, HTTPStatus: http.StatusBadRequest,
		TokensIn: -1, Reused: -1, TokensOut: -1, PrefillTPS: -1, DecodeTPS: -1}
}

// imagesTimedOut reports whether an images request ran out of
// images_request_timeout (the deadline on ictx) while its client was still
// there: the request's own context is not cancelled, or cancelled only by
// our own read cut of a multipart upload still arriving (readCut; Go's
// server cancels it on that read timeout), which is not the client leaving.
// The answer is then the 504 timeout, and the row says timeout.
func imagesTimedOut(ictx, req context.Context, readCut bool) bool {
	return ictx.Err() == context.DeadlineExceeded && (req.Err() == nil || readCut)
}

// imagesEnd is the request log's end of an images request: the number of
// images in the answer as tokens_out (KindImages), no token rates, and a
// timeout said as such.
func imagesEnd(e usage.End, res proxy.Result, c *imageCounter, timedOut bool, took time.Duration) usage.End {
	e.TokensIn, e.Reused, e.PrefillTPS, e.DecodeTPS = -1, -1, -1, -1
	e.TokensOut = -1
	if res.Status == http.StatusOK && c != nil {
		e.TokensOut = c.n
	}
	e.DecodeMS = float64(took.Milliseconds()) // the seconds the images took
	if timedOut {
		e.Status, e.Reason, e.Message = usage.StatusFailed, "timeout", "it ran longer than images_request_timeout"
		if res.Status == statusClientClosed { // nothing was sent: handleV1 answers the 504, and the row says so
			e.HTTPStatus = http.StatusGatewayTimeout
		}
	}
	return e
}

// auditScriptRefusal records a refused load of a script profile in the
// audit log (runtime), with the script's own message and position.
func (s *Server) auditScriptRefusal(r *http.Request, profile string, err error) {
	var se *scheduler.Error
	if !errors.As(err, &se) || (se.Reason != scheduler.ReasonScriptRefused && se.Reason != scheduler.ReasonNotCapable && se.Reason != scheduler.ReasonDoesNotFit) {
		return
	}
	s.auditRuntime(r, audit.ActionLoadRefused, profile, map[string]any{"reason": string(se.Reason), "message": se.Message})
}
