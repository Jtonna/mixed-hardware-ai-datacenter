package instance

import "github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"

// nopLoadLog reads nothing: the load of a child whose engine gave no reader.
type nopLoadLog struct{}

func (nopLoadLog) Feed(string)                {}
func (nopLoadLog) Snapshot() engine.LoadStats { return engine.LoadStats{} }

// newLoadLog is the reader mk makes, or nopLoadLog when mk is nil.
func newLoadLog(mk func() engine.LoadLog) engine.LoadLog {
	if mk == nil {
		return nopLoadLog{}
	}
	if l := mk(); l != nil {
		return l
	}
	return nopLoadLog{}
}
