package engine

// BuildOptions are the policy values the command builder needs besides the
// profile and placement (design 6 defaults, plus models_dir).
type BuildOptions struct {
	ServerBin   string // defaults.server_bin
	ModelsDir   string // models_dir
	LocalDevice string // defaults.local_device
	CacheRAMMiB int    // defaults.cache_ram_mib (a host on the scheduler's machine)
	// CtxCheckpoints is --ctx-checkpoints (defaults.ctx_checkpoints), always
	// passed: 0 is "keep none", not "unset".
	CtxCheckpoints int
	// Checkpoints are the checkpoint cost flags (CheckpointArgs).
	Checkpoints CheckpointOptions
	// HostDeviceFirst is defaults.host_device_first: name the local device
	// first, the order before release 0.1.13 (HostDeviceLast).
	HostDeviceFirst bool
}

// HostOptions is what a host launch on a node takes from the configuration
// (HostLaunchArgs).
type HostOptions struct {
	NoMmap         bool // defaults.host_no_mmap
	CacheRAMMiB    int  // defaults.node_host_cache_ram_mib
	CtxCheckpoints int  // defaults.ctx_checkpoints, as on the scheduler's launch
	Checkpoints    CheckpointOptions
}

// CheckpointOptions are the fleet-wide checkpoint cost settings, the same
// on both launch paths and for every profile.
type CheckpointOptions struct {
	NearMinStep int // defaults.checkpoint_near_min_step, 0 = flag not passed
	Device      int // defaults.ctx_checkpoints_device, 0 = flag not passed
}
