// Package testsettings holds the llama values of a cluster for the tests of
// this engine package. No program uses it.
package testsettings

// Defaults are the settings the llama library reads, at the defaults of the
// last version whose GET /api/config/settings listed them all (commit
// b1f3d32a). Later versions list only those the scheduler itself uses; the
// others are in engine_settings.llama or in a script's own table. Numbers are
// float64, as JSON decodes them.
func Defaults() map[string]any {
	return map[string]any{
		"cache_ram_mib":              2048.0,
		"node_host_cache_ram_mib":    0.0,
		"ctx_checkpoints":            32.0,
		"checkpoint_near_min_step":   2048.0,
		"ctx_checkpoints_device":     2.0,
		"count_host_memory":          false,
		"fill_reserve_kib_per_token": 0.0,
		"device_overhead_mib":        128.0,
		"host_overhead_mib":          1024.0,
		"host_lazy_resident_mib":     1280.0,
		"host_device_first":          false,
		"host_no_mmap":               false,
		"local_device":               "CUDA0",
		"margin_measured_mib":        0.0,
		"placement_tolerance_mib":    128.0,
		"worker_model_dir":           false,
	}
}
