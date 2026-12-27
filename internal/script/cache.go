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
	c.mu.Lock()
	out, ok := c.m[key]
	c.mu.Unlock()
	if ok {
		return append([]byte(nil), out...), nil
	}
	out, err := c.Host.Probe(ctx, engine, build, tool, args)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.m[key] = append([]byte(nil), out...)
	c.mu.Unlock()
	return out, nil
}
