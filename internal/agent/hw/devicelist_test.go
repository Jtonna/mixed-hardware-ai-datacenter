package hw

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// card writes one GPU's system files. PCI addresses have no ":" here, so that
// the tree can be written on any OS.
func card(t *testing.T, root string, n int, vendor, pci string, files map[string]string) {
	t.Helper()
	dir := fmt.Sprintf("sys/class/drm/card%d/device/", n)
	write(t, root, dir+"vendor", vendor)
	write(t, root, dir+"pci_address", pci)
	render := fmt.Sprintf("renderD%d", 128+n)
	write(t, root, dir+"drm/"+render+"/dev", "")
	write(t, root, "dev/dri/"+render, "")
	for k, v := range files {
		write(t, root, dir+k, v)
	}
}

func amd(vram, vramUsed, gtt, gttUsed int64) map[string]string {
	return map[string]string{"mem_info_vram_total": fmt.Sprint(vram), "mem_info_vram_used": fmt.Sprint(vramUsed),
		"mem_info_gtt_total": fmt.Sprint(gtt), "mem_info_gtt_used": fmt.Sprint(gttUsed)}
}

func smi(index int, pci string, total, reserved, used int64) agentproto.GPUStat {
	return agentproto.GPUStat{Vendor: "nvidia", Index: &index, PCIAddress: pci, MemTotalBytes: total,
		MemReservedBytes: &reserved, MemUsedBytes: used, MemSource: agentproto.MemSourceNvidiaSMI}
}

func icd(t *testing.T, root string, names ...string) {
	for _, n := range names {
		write(t, root, "usr/share/vulkan/icd.d/"+n, "{}")
	}
}

func show(ds []SystemDevice) string {
	var s []string
	for _, d := range ds {
		s = append(s, fmt.Sprintf("%s %s %d/%d %v %s", d.Name, d.PCI, d.FreeMiB, d.TotalMiB, d.SharesSystemMemory, d.Figure))
	}
	return strings.Join(s, "; ")
}

func TestDeviceList(t *testing.T) {
	const gib = int64(1) << 30
	// Figures as recorded on real machines (internal/agent/stats/testdata). The
	// engine's program printed 14947 MiB, 14900 free for the first and 7707 MiB
	// for the second (internal/agent/devices).
	shared := amd(536870912, 12120064, 15137001472, 37711872)
	nvidia := smi(0, "0000_01_00.0", 8546942976, 465567744, 2097152)
	for _, tc := range []struct {
		name    string
		backend string
		stats   []agentproto.GPUStat
		tree    func(root string)
		want    string
	}{
		{"one GPU that shares system memory", "vulkan", nil, func(r string) {
			card(t, r, 0, "0x1002", "0000_20_00.0", shared)
			icd(t, r, "radeon_icd.x86_64.json")
		}, "Vulkan0 0000_20_00.0 14900/14947 true drm"},
		{"one Nvidia GPU", "cuda", []agentproto.GPUStat{nvidia}, func(r string) {
			card(t, r, 0, "0x10de", "0000_01_00.0", nil)
			write(t, r, "dev/nvidiactl", "")
		}, "CUDA0 0000_01_00.0 7705/7707 false nvidia_smi"},
		{"cuda leaves out the other vendor's GPU", "cuda", []agentproto.GPUStat{nvidia}, func(r string) {
			card(t, r, 0, "0x1002", "0000_00_02.0", shared)
			card(t, r, 1, "0x10de", "0000_01_00.0", nil)
			write(t, r, "dev/nvidiactl", "")
		}, "CUDA0 0000_01_00.0 7705/7707 false nvidia_smi"},
		{"two Nvidia GPUs: PCI order, not card or statistics order", "cuda",
			[]agentproto.GPUStat{smi(1, "0000_41_00.0", 24*gib, 0, 0), smi(0, "0000_01_00.0", 8*gib, 0, gib)}, func(r string) {
				card(t, r, 0, "0x10de", "0000_41_00.0", nil)
				card(t, r, 1, "0x10de", "0000_01_00.0", nil)
				write(t, r, "dev/nvidiactl", "")
			}, "CUDA0 0000_01_00.0 7168/8192 false nvidia_smi; CUDA1 0000_41_00.0 24576/24576 false nvidia_smi"},
		{"two GPUs of one vendor on Vulkan: the discrete one first, whatever its address", "vulkan", nil, func(r string) {
			card(t, r, 0, "0x1002", "0000_00_02.0", shared)
			card(t, r, 1, "0x1002", "0000_03_00.0", amd(16*gib, gib, 32*gib, gib))
			icd(t, r, "radeon_icd.x86_64.json")
		}, "Vulkan0 0000_03_00.0 15360/16384 false drm; Vulkan1 0000_00_02.0 14900/14947 true drm"},
		{"two vendors on Vulkan", "vulkan", []agentproto.GPUStat{nvidia}, func(r string) {
			card(t, r, 0, "0x1002", "0000_00_02.0", shared)
			card(t, r, 1, "0x10de", "0000_01_00.0", nil)
			write(t, r, "dev/nvidiactl", "")
			icd(t, r, "radeon_icd.x86_64.json", "nvidia_icd.json")
		}, "Vulkan0 0000_01_00.0 7705/7707 false nvidia_smi; Vulkan1 0000_00_02.0 14900/14947 true drm"},
		{"two vendors, one Vulkan driver, known by its library", "vulkan", nil, func(r string) {
			card(t, r, 0, "0x1002", "0000_00_02.0", shared)
			card(t, r, 1, "0x10de", "0000_01_00.0", nil)
			write(t, r, "dev/nvidiactl", "")
			write(t, r, "etc/vulkan/icd.d/gpu.json", `{"ICD":{"library_path":"libvulkan_radeon.so"}}`)
		}, "Vulkan0 0000_00_02.0 14900/14947 true drm"},
		{"GPU-PV: no address, matched by index", "cuda", []agentproto.GPUStat{smi(0, "0000_01_00.0", 8*gib, 0, gib)}, func(r string) {
			write(t, r, "dev/dxg", "")
			write(t, r, "usr/lib/wsl/lib/libcuda.so.1", "")
		}, "CUDA0  7168/8192 false nvidia_smi"},
		{"no statistics: the GPU is listed, its memory is not known", "cuda", nil, func(r string) {
			card(t, r, 0, "0x10de", "0000_01_00.0", nil)
			write(t, r, "dev/nvidiactl", "")
		}, "CUDA0 0000_01_00.0 -1/-1 false none"},
		{"a vendor with no memory figure", "vulkan", nil, func(r string) {
			card(t, r, 0, "0x8086", "0000_00_02.0", nil)
			icd(t, r, "intel_icd.x86_64.json")
		}, "Vulkan0 0000_00_02.0 -1/-1 true none"},
		{"a GPU without its device node", "vulkan", nil, func(r string) {
			write(t, r, "sys/class/drm/card0/device/vendor", "0x1002")
			write(t, r, "sys/class/drm/card0/device/drm/renderD128/dev", "")
			icd(t, r, "radeon_icd.x86_64.json")
		}, ""},
		{"no GPU", "vulkan", nil, func(string) {}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tc.tree(root)
			if got := show(Machine{Root: root}.DeviceList(tc.backend, tc.stats)); got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}
