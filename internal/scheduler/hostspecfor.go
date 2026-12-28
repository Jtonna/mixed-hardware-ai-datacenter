package scheduler

import (
	"io"
	"log/slog"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/fleet"
)

// HostSpecFacts are what a host launch reads beyond the profile, the
// placement and the configuration.
type HostSpecFacts struct {
	// CanHostDeviceLast reports whether a node's agent advertises
	// host_device_last (HostDeviceLastGate); nil: no agent does.
	CanHostDeviceLast func(core.NodeID) bool
	// OutputLayer reads the model's output layer (OutputLayerSizer); nil:
	// the core has no sizer.
	OutputLayer func(*core.Profile) (OutputLayer, error)
}

// HostSpecFor is the host launch the scheduler builds for a load of p on
// pl hosted on a node: the device order (deviceOrderOf) and hostSpec, the
// code a load runs. It is for differential tests outside this package,
// which must compare against what the scheduler does, not a copy of it.
// The launch's API key is a fresh one, as at every load.
func HostSpecFor(cfg *config.Config, p core.Profile, pl core.Placement, f HostSpecFacts) HostLaunchSpec {
	c := &schedCore{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if f.CanHostDeviceLast != nil {
		c.view = hostSpecView{can: f.CanHostDeviceLast}
	}
	if f.OutputLayer != nil {
		c.needs = hostSpecNeeds{out: f.OutputLayer}
	}
	in := &inst{prof: &p, placement: pl}
	in.deviceOrder = c.deviceOrderOf(in.prof, pl)
	return c.hostSpec(in)
}

// hostSpecView answers only the host_device_last gate: hostSpec and the
// device order read nothing else of the view. The embedded View is nil: if
// hostSpec ever reads another view method, the differentials that call
// HostSpecFor panic there, which is the signal to answer it here too.
type hostSpecView struct {
	fleet.View
	can func(core.NodeID) bool
}

func (v hostSpecView) CanHostDeviceLast(id core.NodeID) bool { return v.can(id) }

// hostSpecNeeds answers only the output layer.
type hostSpecNeeds struct {
	NeedProvider
	out func(*core.Profile) (OutputLayer, error)
}

func (n hostSpecNeeds) OutputLayer(p *core.Profile) (OutputLayer, error) { return n.out(p) }
