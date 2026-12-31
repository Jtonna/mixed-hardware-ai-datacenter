package hw

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// Where a SystemDevice's memory figures come from.
const (
	FigureDRM    = "drm"        // the kernel's amdgpu files
	FigureNvidia = "nvidia_smi" // the agent's own Nvidia statistics
	FigureNone   = "none"       // nothing on this system gives them
)

// Unknown is a memory figure (MiB) the system does not give.
const Unknown int64 = -1

// SystemDevice is one device as read from the system itself, with no engine
// program. TotalMiB and FreeMiB are Unknown when nothing gives them.
// SharesSystemMemory is the GPU's "integrated".
type SystemDevice struct {
	agentproto.Device
	Vendor, Model string
	PCI           string
	Figure        string
}

// DeviceList lists the GPUs that programs of a backend ("cuda" or "vulkan")
// can use, named and ordered as those programs do:
//
//   - cuda: the Nvidia GPUs by PCI address (launches run with
//     CUDA_DEVICE_ORDER=PCI_BUS_ID), CUDA0, CUDA1, ...
//   - vulkan: every GPU with a Vulkan driver, in the order of the Vulkan
//     loader on Linux: discrete before integrated, then by PCI address;
//     Vulkan0, Vulkan1, ...
//
// A GPU whose device node is missing (a container that was not given it) is
// left out; for Nvidia only the driver's control node is looked at, so a
// container given one of two cards lists both. Memory: an AMD GPU's comes from the kernel (an integrated one's is
// VRAM plus GTT, a discrete one's VRAM). The Nvidia driver has no file for it,
// so stats, the agent's GPU statistics, gives total less what the driver
// reserves. For any other GPU it is Unknown.
func (m Machine) DeviceList(backend string, stats []agentproto.GPUStat) []SystemDevice {
	type gpu struct {
		GPUInfo
		nth int // position among the Nvidia GPUs
	}
	var gpus []gpu
	nvidia := 0
	for _, g := range m.GPUs() { // in PCI order
		c := gpu{GPUInfo: g, nth: nvidia}
		isNvidia := g.Vendor == agentproto.VendorNvidia
		if isNvidia {
			nvidia++
		}
		if backend == agentproto.BackendCUDA && isNvidia && m.nvidiaNode() ||
			backend == agentproto.BackendVulkan && m.vulkanDriver(g.Vendor) && m.deviceNode(g) {
			gpus = append(gpus, c)
		}
	}
	prefix := "CUDA"
	if backend == agentproto.BackendVulkan {
		prefix = "Vulkan"
		sort.SliceStable(gpus, func(i, j int) bool { return !gpus[i].Integrated && gpus[j].Integrated })
	}
	out := make([]SystemDevice, len(gpus))
	for i, g := range gpus {
		d := SystemDevice{Vendor: g.Vendor, Model: g.Model, PCI: g.PCI, Figure: FigureNone, Device: agentproto.Device{Name: prefix + strconv.Itoa(i),
			Backend: backend, TotalMiB: Unknown, FreeMiB: Unknown, SharesSystemMemory: g.Integrated}}
		switch g.Vendor {
		case agentproto.VendorAMD:
			d.amdMemory(m.p("sys", "class", "drm", g.Card, "device"))
		case agentproto.VendorNvidia:
			d.nvidiaMemory(stats, g.nth)
		}
		out[i] = d
	}
	return out
}

func (d *SystemDevice) amdMemory(dev string) {
	pools := []string{"vram"}
	if d.SharesSystemMemory {
		pools = append(pools, "gtt")
	}
	var total, used int64
	for _, p := range pools {
		t, err := strconv.ParseInt(readTrim(filepath.Join(dev, "mem_info_"+p+"_total")), 10, 64)
		if err != nil {
			return
		}
		u, err := strconv.ParseInt(readTrim(filepath.Join(dev, "mem_info_"+p+"_used")), 10, 64)
		if err != nil {
			return
		}
		total, used = total+t, used+u
	}
	d.Figure, d.TotalMiB, d.FreeMiB = FigureDRM, total>>20, max(total-used, 0)>>20
}

// nvidiaMemory takes the figures of the GPU with d's PCI address or, when one
// of the two has no address (GPU-PV), of the one with index n.
func (d *SystemDevice) nvidiaMemory(stats []agentproto.GPUStat, n int) {
	for _, s := range stats {
		if s.MemSource != agentproto.MemSourceNvidiaSMI || s.MemTotalBytes <= 0 {
			continue
		}
		if d.PCI != "" && s.PCIAddress != "" {
			if !strings.EqualFold(d.PCI, s.PCIAddress) {
				continue
			}
		} else if s.Index == nil || *s.Index != n {
			continue
		}
		total := s.MemTotalBytes
		if s.MemReservedBytes != nil {
			total -= *s.MemReservedBytes
		}
		d.Figure, d.TotalMiB, d.FreeMiB = FigureNvidia, total>>20, max(total-s.MemUsedBytes, 0)>>20
		return
	}
}

func (m Machine) exists(parts ...string) bool {
	_, err := os.Stat(m.p(parts...))
	return err == nil
}

func (m Machine) nvidiaNode() bool { return m.exists("dev", "nvidiactl") || m.exists("dev", "dxg") }

// deviceNode reports whether the node a Vulkan driver opens for g is there.
func (m Machine) deviceNode(g GPUInfo) bool {
	if g.Vendor == agentproto.VendorNvidia {
		return m.nvidiaNode()
	}
	ents, _ := os.ReadDir(m.p("sys", "class", "drm", g.Card, "device", "drm"))
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "renderD") && m.exists("dev", "dri", e.Name()) {
			return true
		}
	}
	return false
}

// vulkanDriver reports whether a Vulkan driver manifest for the vendor is
// installed. A vendor whose drivers are not known here counts as having none.
func (m Machine) vulkanDriver(vendor string) bool {
	words := map[string][]string{
		agentproto.VendorAMD:    {"radeon", "amdvlk"},
		agentproto.VendorNvidia: {"nvidia", "nouveau"},
		agentproto.VendorIntel:  {"intel"},
	}[vendor]
	for _, dir := range vulkanICDDirs {
		ents, _ := os.ReadDir(m.p(dir))
		for _, e := range ents {
			if !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			var f struct {
				ICD struct {
					Library string `json:"library_path"`
				}
			}
			b, _ := os.ReadFile(m.p(dir, e.Name()))
			_ = json.Unmarshal(b, &f) // the file name still counts
			s := strings.ToLower(e.Name() + " " + f.ICD.Library)
			for _, w := range words {
				if strings.Contains(s, w) {
					return true
				}
			}
		}
	}
	return false
}
