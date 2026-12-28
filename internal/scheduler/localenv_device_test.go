package scheduler

import (
	"strings"
	"testing"
)

// A role on the scheduler's machine has no device memory (needs.device_mib
// must be 0 there, localRoleRefusal), so it may not unhide a GPU: a
// device-visibility variable with a value is refused, at plan and start
// (localSpecRefusal). The empty value, which hides every device as the base
// env does, stays allowed (second-round review S4).
func TestLocalEnv_DeviceVisibilityRefused(t *testing.T) {
	for _, k := range []string{"CUDA_VISIBLE_DEVICES", "HIP_VISIBLE_DEVICES", "ROCR_VISIBLE_DEVICES", "GPU_DEVICE_ORDINAL",
		"NVIDIA_VISIBLE_DEVICES", "ZE_AFFINITY_MASK", "ONEAPI_DEVICE_SELECTOR", "SYCL_DEVICE_FILTER",
		"cuda_visible_devices", "ANYRUNTIME_VISIBLE_DEVICES"} {
		for _, v := range []string{"0", "all", "GPU-0f00", "-1,0"} {
			why := localSpecRefusal(nil, map[string]string{k: v}, "/store")
			if !strings.Contains(why, "device") || !strings.Contains(why, "device_mib") {
				t.Errorf("env %s=%q: refusal %q, want the device-memory reason", k, v, why)
			}
		}
		if why := localSpecRefusal(nil, map[string]string{k: ""}, "/store"); why != "" {
			t.Errorf("env %s empty (hides every device): refused %q", k, why)
		}
	}
}
