package script

import (
	"context"
	"sync"
)

// CacheProbes wraps h so that Probe results are kept by (engine, build,
// tool, args) for the life of the returned Host. A failed probe is not
// kept. Safe for concurrent use. Within one Run, repeated probes are
// answered from the run's own memo whether or not the host is wrapped.
func CacheProbes(h Host) Host {
	return &cachingHost{Host: h, m: map[string][]byte{}}
}

type cachingHost struct {
	Host
	mu sync.Mutex
	m  map[string][]byte
}

func (c *cachingHost) Probe(ctx context.Context, engine, build, tool string, args []string) ([]byte, error) {
	key := probeKey(engine, build, tool, args)
	if out, ok := c.get(key); ok {
		return out, nil
	}
	out, err := c.Host.Probe(ctx, engine, build, tool, args)
	if err != nil {
		return nil, err
	}
	c.put(key, out)
	return out, nil
}

// StoredProber is a host that can answer a probe from what it kept, without
// running anything (the host CacheProbes returns).
type StoredProber interface {
	StoredProbe(engine, build, tool string, args []string) ([]byte, bool)
}

// StoredProbe is the kept answer of a probe; false when there is none.
func (c *cachingHost) StoredProbe(engine, build, tool string, args []string) ([]byte, bool) {
	return c.get(probeKey(engine, build, tool, args))
}

func (c *cachingHost) get(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out, ok := c.m[key]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), out...), true
}

func (c *cachingHost) put(key string, out []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[key] = append([]byte(nil), out...)
}
