package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Routes is every route the tool may call. Any other is refused before a
// request is made, whatever the code asks for.
var Routes = []Route{
	{"GET", "/api/config/export", "config read: profiles and revision"},
	{"GET", "/api/config/settings", "config read: the cluster settings"},
	{"POST", "/api/config/import", "config import (one revision; If-Match; dry_run without --apply)"},
	{"POST", "/api/config/profiles", "create one profile (profile new; If-Match; dry_run without --apply)"},
	{"POST", "/api/plan", "plan check"},
	{"GET", "/api/engines", "engine builds: the active one and each build's digests (the build a twin's figures are recorded on)"},
	{"GET", "/api/engines/llama/{build}", "one llama build: the sha256 of its lib/llama.star, held against the tool's own copy"},
	{"GET", "/api/models/{file}", "one model file: its size and time, which a model test is good for"},
	{"GET", "/api/history", "the event history of a model test's load and unload"},
	{"GET", "/api/needs", "the memory projections: the split of an automatic placement over several nodes (group twins)"},
	{"GET", "/api/nodes", "each node's platform (test, swap --model-test)"},
	{"GET", "/api/status", "status: instances (with their command line) and queue"},
	{"POST", "/api/load", "load (load, test, and capture/ask --load; --apply only)"},
	{"POST", "/api/unload", "unload (only what the tool loaded)"},
	{"POST", "/v1/chat/completions", "chat completions (ask, test)"},
}

// Route is one allowed method and path; {build} in a path stands for one
// build name, {file} for one .gguf model file with its folders.
type Route struct{ Method, Path, Why string }

// Client talks to one scheduler API.
type Client struct {
	Base string
	Key  string
	HTTP *http.Client
}

// APIError is a non-2xx answer.
type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.Status, strings.TrimSpace(e.Body))
}

// Type is the answer's error type ("stale_revision", ...), "" when none.
func (e *APIError) Type() string {
	var b struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(e.Body), &b)
	return b.Error.Type
}

// Reason is the answer's error reason ("queued", "busy", ...), "" when none.
// The error's code is the HTTP status, a number (proxy.WriteError).
func (e *APIError) Reason() string {
	var b struct {
		Error struct {
			Reason string `json:"reason"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(e.Body), &b)
	return b.Error.Reason
}

func allowed(method, path string) bool {
	for _, r := range Routes {
		if r.Method == method && pathIs(r.Path, path) {
			return true
		}
	}
	return false
}

// pathIs: path is the route pattern's, a {build} at its end being one path
// segment of name characters (percent-escapes included), not "." or "..",
// and a {file} one or more such segments, the last ending in .gguf (so no
// other route under the same path).
func pathIs(pattern, path string) bool {
	if base, ok := strings.CutSuffix(pattern, "{file}"); ok {
		rest, ok := strings.CutPrefix(path, base)
		if !ok || !strings.HasSuffix(strings.ToLower(rest), ".gguf") {
			return false
		}
		for _, seg := range strings.Split(rest, "/") {
			if !pathIs("{build}", seg) {
				return false
			}
		}
		return true
	}
	base, ok := strings.CutSuffix(pattern, "{build}")
	if !ok {
		return pattern == path
	}
	name, ok := strings.CutPrefix(path, base)
	return ok && name != "" && name != "." && name != ".." &&
		strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-+~%") == ""
}

// Do sends body (nil: none) as JSON to method path with query q and the
// extra headers, and decodes a 2xx answer into out (nil: dropped).
func (c *Client) Do(ctx context.Context, method, path string, q url.Values, hdr map[string]string, body, out any) error {
	if !allowed(method, path) {
		return fmt.Errorf("refused: %s %s is not one of the tool's routes (see twin help)", method, path)
	}
	u := strings.TrimRight(c.Base, "/") + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Key != "" {
		req.Header.Set("Authorization", "Bearer "+c.Key)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Minute}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &APIError{Status: resp.StatusCode, Body: string(b)}
	}
	if out == nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	return dec.Decode(out)
}

// ---- the documents the tool reads ----

// Export is GET /api/config/export: the whole configuration. Profiles are
// kept as raw JSON so an import writes back every field unchanged.
type Export struct {
	Revision int64
	Doc      map[string]json.RawMessage
	Profiles map[string]map[string]any
}

func (c *Client) Export(ctx context.Context) (*Export, error) {
	var doc map[string]json.RawMessage
	if err := c.Do(ctx, "GET", "/api/config/export", nil, nil, nil, &doc); err != nil {
		return nil, err
	}
	e := &Export{Doc: doc, Profiles: map[string]map[string]any{}}
	if r, ok := doc["revision"]; ok {
		n, err := strconv.ParseInt(strings.TrimSpace(string(r)), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("export: revision %s is not a number", r)
		}
		e.Revision = n
	}
	if p, ok := doc["profiles"]; ok {
		dec := json.NewDecoder(bytes.NewReader(p))
		dec.UseNumber()
		if err := dec.Decode(&e.Profiles); err != nil {
			return nil, fmt.Errorf("export: profiles: %v", err)
		}
	}
	return e, nil
}

// Body is the import document: the export with profiles replaced.
func (e *Export) Body(profiles map[string]map[string]any, comment string) map[string]any {
	out := map[string]any{}
	for k, v := range e.Doc {
		out[k] = v
	}
	out["profiles"] = profiles
	out["comment"] = comment
	return out
}

// ImportResult is the answer of POST /api/config/import.
type ImportResult struct {
	Revision int64             `json:"revision"`
	Changed  bool              `json:"changed"`
	DryRun   bool              `json:"dry_run"`
	Diff     []json.RawMessage `json:"diff"`
	Warnings []string          `json:"warnings"`
}

// Import replaces the configuration in one revision, If-Match ifMatch.
func (c *Client) Import(ctx context.Context, body map[string]any, ifMatch int64, dryRun bool) (*ImportResult, error) {
	q := url.Values{"replace": {"1"}}
	if dryRun {
		q.Set("dry_run", "1")
	}
	var r ImportResult
	err := c.Do(ctx, "POST", "/api/config/import", q, map[string]string{"If-Match": strconv.FormatInt(ifMatch, 10)}, body, &r)
	if ae, ok := err.(*APIError); ok && ae.Type() == "stale_revision" {
		return nil, staleRevision(ifMatch)
	}
	return &r, err
}

// staleRevision is an import refused because the configuration is no longer
// at this revision.
type staleRevision int64

func (r staleRevision) Error() string {
	return fmt.Sprintf("refused: the configuration changed since revision %d was read (revision conflict); nothing was written: re-run", int64(r))
}

// settingsAt is GET /api/config/settings: every setting's value in force,
// and the configuration revision they are of.
func (c *Client) settingsAt(ctx context.Context) (map[string]any, int64, error) {
	var v struct {
		Revision int64          `json:"revision"`
		Settings map[string]any `json:"settings"`
	}
	if err := c.Do(ctx, "GET", "/api/config/settings", nil, nil, nil, &v); err != nil {
		return nil, 0, err
	}
	return v.Settings, v.Revision, nil
}

// Config is one configuration revision as the tool reads it: the export,
// the cluster settings in force and the llama engine settings, all of the
// export's revision.
type Config struct {
	*Export
	Settings map[string]any
	// EngineSettings is the export's engine_settings.llama ({} when none):
	// what single.star's cluster_settings lays over its CL table.
	EngineSettings map[string]any
}

// configReads is how often ConfigNow reads the export and the settings
// again when the configuration moved between the two reads.
const configReads = 3

// ConfigNow reads the export and the settings of one revision: when the
// settings' revision is not the export's (an edit in between), both are
// read again, and after configReads tries the read fails.
func (c *Client) ConfigNow(ctx context.Context) (*Config, error) {
	var revs []string
	for i := 0; i < configReads; i++ {
		ex, err := c.Export(ctx)
		if err != nil {
			return nil, err
		}
		settings, rev, err := c.settingsAt(ctx)
		if err != nil {
			return nil, err
		}
		if rev == ex.Revision {
			es, err := ex.engineSettings("llama")
			if err != nil {
				return nil, err
			}
			return &Config{Export: ex, Settings: settings, EngineSettings: es}, nil
		}
		revs = append(revs, fmt.Sprintf("export %d, settings %d", ex.Revision, rev))
	}
	return nil, fmt.Errorf("the configuration moved while it was read (%s): run again at a quiet moment", strings.Join(revs, "; "))
}

// engineSettings is the export's engine_settings for engine ({} when the
// export has none).
func (e *Export) engineSettings(engine string) (map[string]any, error) {
	out := map[string]any{}
	raw, ok := e.Doc["engine_settings"]
	if !ok {
		return out, nil
	}
	var all map[string]map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&all); err != nil {
		return nil, fmt.Errorf("export: engine_settings: %v", err)
	}
	for k, v := range all[engine] {
		out[k] = v
	}
	return out, nil
}

// Plan is POST /api/plan for a profile.
func (c *Client) Plan(ctx context.Context, profile string) (map[string]any, error) {
	var v map[string]any
	err := c.Do(ctx, "POST", "/api/plan", nil, nil, map[string]any{"model": profile}, &v)
	return v, err
}

// Platforms is each node's platform by node id (GET /api/nodes): the key of
// the programs an engine build runs there.
func (c *Client) Platforms(ctx context.Context) (map[string]string, error) {
	var v struct {
		Nodes []struct {
			ID       string `json:"id"`
			Platform string `json:"platform"`
		} `json:"nodes"`
	}
	if err := c.Do(ctx, "GET", "/api/nodes", nil, nil, nil, &v); err != nil {
		return nil, fmt.Errorf("the nodes' platforms: %w", err)
	}
	out := map[string]string{}
	for _, n := range v.Nodes {
		out[n.ID] = n.Platform
	}
	return out, nil
}

// Status is GET /api/status.
func (c *Client) Status(ctx context.Context) (map[string]any, error) {
	var v map[string]any
	err := c.Do(ctx, "GET", "/api/status", nil, nil, nil, &v)
	return v, err
}

// ---- reading untyped JSON ----

func str(v any) string {
	s, _ := v.(string)
	return s
}

func num(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, err := x.Float64(); err == nil {
			return int64(f), f == float64(int64(f))
		}
	case float64:
		return int64(x), x == float64(int64(x))
	case int64:
		return x, true
	case int:
		return int64(x), true
	}
	return 0, false
}

func fnum(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case float64:
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	}
	return 0, false
}

func list(v any) []any {
	l, _ := v.([]any)
	return l
}

func obj(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}
