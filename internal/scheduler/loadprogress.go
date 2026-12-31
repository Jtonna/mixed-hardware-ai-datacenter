package scheduler

import (
	"math"
	"time"
)

// Load progress: how long a load has run. What a load moves is its engine's
// business; nothing is counted here.

const loadLogEvery = 30 * time.Second // "load progress" log line period

// loadTimers logs the progress line of a loading instance.
func (c *schedCore) loadTimers(in *inst) {
	if in.state != stStarting || in.phase != phLoading || c.now.Before(in.nextLoadLog) {
		return
	}
	in.nextLoadLog = c.now.Add(loadLogEvery)
	c.log.Info("load progress", "profile", in.prof.Name, "instance_key", in.key, "elapsed", c.now.Sub(in.created).Round(time.Second))
}

// loadElapsed is how long a starting instance has been starting, in seconds.
func (c *schedCore) loadElapsed(in *inst) float64 {
	return round(c.now.Sub(in.created).Seconds(), 1)
}

func round(v float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.Round(v*p) / p
}
