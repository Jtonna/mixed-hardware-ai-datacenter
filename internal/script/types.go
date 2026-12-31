package script

import (
	"context"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/wiremap"
)

// Need is the memory one role asks for on its node, in MiB. The runtime
// records it; the scheduler decides whether it fits.
type Need struct {
	DeviceMiB int64 `json:"device_mib"`
	RAMMiB    int64 `json:"ram_mib"`
}

// Role is one process on one node.
//
// Args and Env values may hold placeholders: {port} {key} {keyfile}
// {models} {bind} {engine_dir} {file:<rel>} (expanded by the agent) and
// {addr:<role>} and {key:<role>} (role_key; only in the serving role's env)
// (both expanded by the scheduler before it sends the launch).
type Role struct {
	Name    string `json:"name"`
	Node    string `json:"node"` // node id
	Engine  string `json:"engine"`
	Build   string `json:"build"`
	Runtime string `json:"runtime"`           // "program" | "container"
	Program string `json:"program,omitempty"` // runtime program: a file of the engine set for the node's platform
	Image   string `json:"image,omitempty"`   // runtime container: the engine's digest ref
	// Digest is what the role runs (Engine.DigestFor of its node's
	// platform): the key of its measurements, so a build that differs
	// only in its name or library keeps what was learned.
	Digest string            `json:"digest,omitempty"`
	Args   []string          `json:"args"`
	Env    map[string]string `json:"env"`
	Needs  Need              `json:"needs"`
	// ShmMiB sizes /dev/shm of a container role (runtime container only);
	// 0: the container runtime's default.
	ShmMiB int64 `json:"shm_mib,omitempty"`
	// Health is the role's own health path: the role is ready when it
	// answers 2xx there. "": the plan's health for the serving role; for
	// another role, ready when its port accepts a connection.
	Health string `json:"health,omitempty"`
	Serves bool   `json:"serves"`
	// Files, when not nil, are the model files this role's launch gets in
	// place of the plan's files (role(files=[...])); an empty list: none.
	// nil: the plan's files, as before. (JSON shows only a non-empty list:
	// plans are not read back from JSON.)
	Files []string `json:"files,omitempty"`
	// ReadyTimeoutS, when not 0, is this role's own ready timeout
	// (role(ready_timeout_s=N)) in place of the plan's.
	ReadyTimeoutS int `json:"ready_timeout_s,omitempty"`
}

// FilesOf is the model files role r's launch gets: its own list when the
// script gave one, else the plan's files.
func (p Plan) FilesOf(r Role) []string {
	if r.Files != nil {
		return r.Files
	}
	return p.Files
}

// ReadyTimeoutOf is role r's ready timeout in seconds: its own when the
// script gave one, else the plan's.
func (p Plan) ReadyTimeoutOf(r Role) int {
	if r.ReadyTimeoutS > 0 {
		return r.ReadyTimeoutS
	}
	return p.ReadyTimeoutS
}

// Plan is the answer of a profile script.
type Plan struct {
	Roles         []Role   `json:"roles"`
	API           string   `json:"api"` // "chat" | "images" | "audio"
	Health        string   `json:"health"`
	Keep          string   `json:"keep"` // "on_demand" | "always"
	ReadyTimeoutS int      `json:"ready_timeout_s"`
	Files         []string `json:"files"` // catalog files the script named via files.path, sorted
	// MainFile is the first of Files by modelpath.MainFirst (the largest),
	// written as a profile's model is: relative to the models folder,
	// forward slashes, no "." part. "" when the plan names no file.
	MainFile string `json:"-"`
	// LogMatch are the RE2 patterns of the serving role's log lines the
	// scheduler keeps for on_ready (measure.go); MeasureKey keys what is
	// measured ("": the profile's own key, DefaultKeyPrefix + profile).
	LogMatch   []string `json:"log_match,omitempty"`
	MeasureKey string   `json:"measure_key,omitempty"`
	// OnEnd: the script defines on_end, run when an instance ends over the
	// lines logged after ready; ReduceArgs is plan(reduce_args=) as JSON,
	// handed to on_end ("" when none).
	OnEnd      bool   `json:"on_end,omitempty"`
	ReduceArgs string `json:"reduce_args,omitempty"`
	// SettingsRead are the engines whose engine_settings() the run read,
	// sorted: a change of their settings makes a cached plan stale.
	SettingsRead []string `json:"-"`
	// LinkRead: the run read a node's link_mbs, so a change of the tiers'
	// link speeds makes a cached plan stale.
	LinkRead bool `json:"-"`
	// Pending are the asynchronous probes of the run that had no answer yet
	// (probeasync.go): a plan with any is never launched; it is run again.
	Pending []string `json:"pending,omitempty"`
	// RequestDefaults and Usage are the plan's request_defaults and usage
	// (wire.go): reporting keys the proxy inserts into the requests the
	// instance serves, and where its responses keep the request log's
	// figures. nil: none inserted, and the built-in reader.
	RequestDefaults *wiremap.Defaults `json:"request_defaults,omitempty"`
	Usage           *wiremap.Usage    `json:"usage,omitempty"`
}

// Request is what the load is for, as the script sees it in req.
type Request struct {
	Profile string            // req.profile
	Model   string            // req.model: the model name the client asked for
	Options map[string]string // req.options: profile settings, presented as a dict in key order
	// Engines are the profile's engine pins, engine name to build (req.engines,
	// presented as a dict in key order). A pinned
	// engine's build is the one load("@<engine>//...") reads and the one
	// engine(<engine>) returns; engine(<engine>, build=<another>) is an
	// error. An engine without a pin is the store's active build, as before.
	Engines map[string]string
	// EngineSettings are the configuration's engine_settings, engine to
	// key to scalar (string, bool, int64, float64): what
	// engine_settings(name) returns. nil: none.
	EngineSettings map[string]map[string]any
}

// Device is one compute device of a node.
type Device struct {
	Kind     string // backend kind, e.g. "cuda", "vulkan", "cpu"
	Name     string
	TotalMiB int64
	FreeMiB  int64
}

// EngineRef names one engine build.
type EngineRef struct{ Engine, Build string }

// NodeFacts is one node as the script sees it. The scheduler fills it
// from its node view; the runtime never changes it.
type NodeFacts struct {
	ID       string // fleet id (role.Node is set to this)
	Name     string // host name; may be shared by two nodes, then fleet.node(name) is ambiguous
	Platform string // platform key, the same keys as engine package platform folders
	Tier     string // tier name ("" when none)

	// FreeDeviceMiB and FreeRAMMiB are free now: what the node has after
	// everything on it, Potluck's own loaded models and reservations
	// included (FreeRAMMiB -1 when not known).
	FreeDeviceMiB int64
	FreeRAMMiB    int64
	// HeldBy is the profile of Potluck's instance on the node ("" when none
	// of ours is on it; a node runs one script instance at a time). The
	// IfEvicted figures are what the node has with that instance unloaded,
	// which a load may evict (under the hold rules, so it may wait for it);
	// on a node HeldBy "" they equal the free figures (left 0, newNode
	// fills them).
	// NoAuto: the node is in no_auto_nodes. fleet.nodes() never lists it;
	// a script reaches it only by naming it (fleet.node(name) or the name
	// or id as a role's node), as a profile names one in force_nodes.
	NoAuto bool
	// Local: the scheduler's own machine. fleet.nodes() never lists it; a
	// script reaches it with fleet.local() or by naming it. Only roles
	// without device memory run there (FreeDeviceMiB is 0), as programs of
	// engine builds the scheduler's operator allowed (docs/script-profiles.md
	// "Roles on the scheduler's machine"); its FreeRAMMiB is the scheduler
	// machine's budget for them.
	Local bool
	// LaunchesOff, on the scheduler's own machine only: why no role may run
	// there ("" when some engine build may), for example that its
	// operator's allowlist is empty (the default). The node is reported
	// either way, so a script can fail with its own words.
	LaunchesOff string

	HeldBy                 string
	FreeDeviceMiBIfEvicted int64
	FreeRAMMiBIfEvicted    int64
	TotalDeviceMiB         int64
	// SharedMemory: device memory is system RAM. FreeDeviceMiB is then the
	// one pool both kinds of need draw on (fits= adds them up).
	SharedMemory bool
	// LinkMBs is the node's link speed in MB/s (10^6 bytes per second), the
	// link_mb_s of its tier, which the Go path sizes load timeouts with;
	// 0 when the tier gives none (unknown).
	LinkMBs float64

	Devices      []Device
	Capabilities []string    // agent capabilities, e.g. "generic_launch", "container_launch"
	EngineSets   []EngineRef // engine sets the node holds now (heartbeat engine_sets)

	// NotNow, when not "", is why a node the scheduler knows takes no new
	// load now (settling after a projection pass, its agent not registered
	// again since the scheduler started, paused, offline, ...); its other
	// facts are not filled in. fleet.nodes() never lists it. Naming it
	// (fleet.node(name), a role's node by name or id) ends the run with a
	// KindNotNow error naming the node: the scheduler makes the request
	// wait and runs the script again when the node's state changes, or
	// refuses it when the state does not pass by itself (paused, excluded).
	// A name no node of the scheduler has is "no node", as before.
	NotNow string
	// Away, with NotNow: the node is offline or not in the scheduler's view
	// (a machine of the previous run). Among same-named nodes that take no
	// new load, one that is there wins a name over one that is away (a
	// reinstalled machine beside its old entry).
	Away bool
}

// Engine is one engine build as the script sees it.
type Engine struct {
	Name    string
	Build   string
	Runtime string // "program" | "container"
	Image   string // runtime container: digest ref
	// Platforms maps a platform key to the files of the set for it (paths
	// relative to the platform folder). A role's program must be one of them.
	Platforms map[string][]string
	// Lib holds the package's script library. Keys are the file name under
	// lib/ ("split.star"); a "lib/split.star" key is accepted too.
	Lib map[string][]byte
	// Digests maps a platform key to the digest of the build's files for
	// it (enginestore.PlatformDigest): what a role of this build runs on
	// a node of that platform. Not the name and not the library.
	Digests map[string]string
}

// DigestFor is what a role of e runs on a node of platform: the digest of
// the platform's files, or for a container engine its image digest. An
// engine that gives neither (a test's) is known by its build name.
func (e Engine) DigestFor(platform string) string {
	if d := e.Digests[platform]; d != "" {
		return "files:" + d
	}
	if e.Runtime == "container" && e.Image != "" {
		_, d, ok := strings.Cut(e.Image, "@")
		if !ok {
			d = e.Image
		}
		return "image:" + d
	}
	return "build:" + e.Build
}

// Engines looks engine builds up. build "" means the engine's active build.
type Engines interface {
	Engine(name, build string) (Engine, bool)
}

// Host is what the scheduler gives the runtime for one run.
type Host interface {
	// Nodes returns the nodes the script may use, in the placer's
	// preference order. fleet.nodes keeps this order.
	Nodes() []NodeFacts
	Engines() Engines
	// FileSize reports a catalog model file's size in bytes; false if the
	// catalog has no such file (files.path refuses it, files.stat returns
	// None).
	FileSize(rel string) (int64, bool)
	// Probe runs a package tool on the scheduler machine and returns its
	// stdout. Wrap the host with CacheProbes to keep results across runs.
	Probe(ctx context.Context, engine, build, tool string, args []string) ([]byte, error)
}

// Limits bound one run. Zero fields take the defaults.
type Limits struct {
	MaxSteps uint64        // Starlark execution steps; 0: DefaultMaxSteps
	Timeout  time.Duration // wall clock for the whole run, probes included; 0: DefaultTimeout
}

const (
	DefaultMaxSteps = 10_000_000
	DefaultTimeout  = 10 * time.Second
	// MaxProbeOutput is the most stdout a probe may return.
	MaxProbeOutput = 1 << 20
	// MaxFileStats is the most files.stat calls one run may make: enough
	// for a model stored as 999 files (the most a GGUF shard name counts),
	// each one a stat on the scheduler machine.
	MaxFileStats = 1024
)

// ErrorKind says what went wrong.
type ErrorKind string

const (
	KindSyntax   ErrorKind = "syntax"   // parse or resolve error, or no usable def plan
	KindScript   ErrorKind = "script"   // a run-time error in the script
	KindFail     ErrorKind = "fail"     // the script called fail(msg): the load is refused
	KindInvalid  ErrorKind = "invalid"  // a built-in refused its arguments, or the plan is invalid
	KindTimeout  ErrorKind = "timeout"  // the wall-clock limit or the caller's context ended the run
	KindSteps    ErrorKind = "steps"    // the step limit was hit
	KindProbe    ErrorKind = "probe"    // a probe failed or printed something that is not JSON
	KindNotNow   ErrorKind = "not_now"  // the script named a node that takes no new load now (Error.Node), or called fleet.wait(msg) (Node "")
	KindInternal ErrorKind = "internal" // a bug in the runtime (a recovered panic)
)

// Error is every error Run and Check return.
type Error struct {
	Kind ErrorKind
	Msg  string
	// Pos is "file:line:col" of the innermost script frame, "" when none.
	// The main script is "profile.star"; a library is "@<engine>//<file>".
	Pos       string
	Backtrace string // Starlark backtrace, "" when none
	// Node is the id of the node a KindNotNow error names; "" otherwise
	// (and for fleet.wait(msg), which names none).
	Node string
	// Missing is the name or id a KindInvalid "no node" error looked up
	// (fleet.node, a role's node): the scheduler tells a node that left
	// the fleet while a request waited from a name it never had.
	Missing string
}

func (e *Error) Error() string {
	if e.Pos != "" {
		return e.Pos + ": " + e.Msg
	}
	return e.Msg
}
