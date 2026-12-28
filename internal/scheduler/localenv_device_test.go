package scheduler

import (
	"sort"
	"strings"
	"testing"
)

// A role on the scheduler's machine has no device memory (needs.device_mib
// must be 0 there, localRoleRefusal), so it may not unhide a GPU: a
// device-visibility variable is refused at plan and start
// (localSpecRefusal). The empty value is allowed only for a name whose
// vendor documents that empty hides every device (CUDA_VISIBLE_DEVICES);
// for every other name, and for any *_VISIBLE_DEVICES not in the table, it
// is refused at any value, the empty one included (second-round review S4).
func TestLocalEnv_DeviceVisibilityRefused(t *testing.T) {
	refused := func(k, v string) bool {
		why := localSpecRefusal(nil, map[string]string{k: v}, "/store")
		return strings.Contains(why, "device") && strings.Contains(why, "device_mib")
	}
	// every row of the table, plus names only the suffix rule catches
	names := []string{"ANYRUNTIME_VISIBLE_DEVICES", "cuda_visible_devices"}
	for k := range localEnvDevice {
		names = append(names, k)
	}
	sort.Strings(names)
	wantEmptyOK := map[string]bool{"CUDA_VISIBLE_DEVICES": true, "cuda_visible_devices": true}
	for _, k := range names {
		for _, v := range []string{"0", "all", "GPU-0f00", "-1,0", " "} {
			if !refused(k, v) {
				t.Errorf("env %s=%q: not refused with the device-memory reason", k, v)
			}
		}
		if got := !refused(k, ""); got != wantEmptyOK[k] {
			t.Errorf("env %s empty: allowed %v, want %v (empty is allowed only where the vendor documents it hides every device)", k, got, wantEmptyOK[k])
		}
	}
	// the table: each row names its source, and only sourced rows allow empty
	for k, d := range localEnvDevice {
		if d.emptyHidesAll != wantEmptyOK[k] || d.source == "" {
			t.Errorf("table row %s: emptyHidesAll %v source %q", k, d.emptyHidesAll, d.source)
		}
	}
	for _, k := range []string{"HIP_VISIBLE_DEVICES", "ROCR_VISIBLE_DEVICES", "GPU_DEVICE_ORDINAL", "NVIDIA_VISIBLE_DEVICES",
		"ZE_AFFINITY_MASK", "ONEAPI_DEVICE_SELECTOR", "SYCL_DEVICE_FILTER"} {
		if _, ok := localEnvDevice[k]; !ok {
			t.Errorf("%s is not in the table", k)
		}
	}
}
