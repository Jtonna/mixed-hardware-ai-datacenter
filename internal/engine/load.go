package engine

// The memory a model server reported while loading. An engine's LoadLog
// (Engine.NewLoadLog) reads it from the child's output.

// LoadLog reads a child's output, one complete line at a time, and reports
// the memory loaded so far. Implementations are safe for concurrent use.
type LoadLog interface {
	Feed(line string)
	Snapshot() LoadStats
}

// DeviceMem is the memory llama.cpp reported for one buffer name while
// loading, in MiB. Repeated model and KV lines accumulate (sliding-window
// models log two KV buffers per device); compute is counted per scheduler
// reservation, see the reserve-round rule above bufferLineRE in
// internal/engine/llama.
type DeviceMem struct {
	Name       string
	Host       bool // host RAM buffer (CPU*, *_Host), not device memory
	ModelMiB   float64
	KVMiB      float64
	ComputeMiB float64
}

// TotalMiB is the sum of the three buffer kinds.
func (d DeviceMem) TotalMiB() float64 { return d.ModelMiB + d.KVMiB + d.ComputeMiB }

// LoadStats is a snapshot of what the load log has reported so far, in first
// seen order.
type LoadStats struct {
	Devices []DeviceMem
	HostMem HostMem
}

// HostMem is what the model server logged about its host process's own
// memory: the recurrent state (one cell per slot) and the context
// checkpoints, each about one cell of a recurrent model.
type HostMem struct {
	RecurrentMiB       float64 // llama_memory_recurrent size, 0 when not recurrent
	CheckpointMiB      float64 // size of the last checkpoint created
	CheckpointsCreated int
	CheckpointsHeld    int // created less erased, all slots
	// LargestCheckpointMiB is the largest checkpoint created (a window
	// model's grow with the conversation, up to the window).
	LargestCheckpointMiB float64
}

// HeldMiB is what the checkpoints held now take, by the last size logged.
func (h HostMem) HeldMiB() float64 { return float64(h.CheckpointsHeld) * h.CheckpointMiB }

// TotalMiB is the grand sum over device buffers: the figure to use as
// needs_mib (design 7.2). Host buffers are excluded because needs_mib is
// compared against device budgets; see HostMiB.
func (s LoadStats) TotalMiB() float64 {
	var t float64
	for _, d := range s.Devices {
		if !d.Host {
			t += d.TotalMiB()
		}
	}
	return t
}

// DeviceCount is the number of GPU/RPC devices that reported buffers. Host
// rows (CPU, CPU_Mapped, *_Host) are not devices the model was placed on.
func (s LoadStats) DeviceCount() int {
	n := 0
	for _, d := range s.Devices {
		if !d.Host {
			n++
		}
	}
	return n
}

// HostMiB is the sum over host buffers.
func (s LoadStats) HostMiB() float64 {
	var t float64
	for _, d := range s.Devices {
		if d.Host {
			t += d.TotalMiB()
		}
	}
	return t
}

// LoadLog accumulates buffer sizes from a child's log output. Feed it
