package api

import (
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// POST /api/cache/evict: no profile that runs names a model file, so every
// answer is a refusal, with the status it always had.
func TestCacheEvictRefusals(t *testing.T) {
	e := newEnv(t, chatOK)
	e.setConf(func(c *config.Config) {
		c.Unsupported = map[string]*config.KeptProfile{"old": {Model: "old.gguf"}}
	})
	for _, c := range []struct {
		body, text string
		status     int
	}{
		{`{"model":"alpha","local":true}`, "profile alpha has no model file", 400},
		{`{"model":"nobody"}`, "unknown model nobody", 404},
		{`{"model":"old"}`, "unknown model old", 404},
		{`{}`, "body must be JSON", 400},
	} {
		st, b, _ := e.do("POST", "/api/cache/evict", c.body)
		if st != c.status || !strings.Contains(string(b), c.text) {
			t.Errorf("%s: %d %s", c.body, st, b)
		}
	}
}
