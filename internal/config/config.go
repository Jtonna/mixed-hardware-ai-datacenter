package config

import (
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/benchspec"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// Config is the parsed, validated configuration file.
type Config struct {
	Listen    string
	Fleet     Fleet
	ModelsDir string
	// ChildLogDir, when set, receives one file per child start holding its
	// complete stdout and stderr; ChildLogKeep is how many such files to keep.
	ChildLogDir  string
	ChildLogKeep int
	// ProgramsDir holds the program sets handed out to agents (agent contract
	// 5.2): <dir>/<release>/release.json and its folders. Empty: no release
	// is served and every agent is refused.
	ProgramsDir string
	// HistoryDir, when set, holds the event history (JSON Lines, rotated by
	// size); empty turns history off. HistoryMaxFileMiB is the size at which a
	// file is rotated, HistoryKeepFiles how many files are kept and
	// HistoryMemoryEvents how many recent events are held in memory for queries.
	HistoryDir          string
	HistoryMaxFileMiB   int
	HistoryKeepFiles    int
	HistoryMemoryEvents int
	// UsageRequestDays is how long the request log (usage.db in DataDir)
	// keeps request rows, UsageHourlyDays its hourly totals; daily totals
	// are kept for ever.
	UsageRequestDays int
	UsageHourlyDays  int
	// RequestsLiveTimings adds "timings_per_token": true to streamed /v1
	// chat and completion requests that do not set it (benchmark requests
	// excepted), so a running request shows its prompt figures live. For a
	// script profile it inserts its plan's request_defaults instead (the
	// same requests; package wiremap).
	RequestsLiveTimings bool
	LocalProbeCmd       string
	// LocalNode is the name of the scheduler's own machine as a node (the
	// local_node setting). See LocalNodeName for when it is used.
	LocalNode string
	// DefaultModelSource is the model source a machine made with Create new
	// zone is given when the request names none: share:<host>:/<path>,
	// dir:/<path> or push (ModelSourceRE); empty: none, the create is
	// refused. Never guessed from the registered machines.
	DefaultModelSource string
	// DataDir holds the scheduler database (benchmarks, runs, results) as
	// scheduler.db; empty turns the benchmark feature off. WSMaxClients is the
	// most concurrent /ws clients.
	DataDir         string
	WSMaxClients    int
	Bench           Bench
	benchEnabledSet *bool // bench.enabled as written, to reject true without data_dir
	Defaults        Defaults
	Tiers           []TierRule
	NodeOverrides   map[string]NodeOverride
	// ExcludeNodes lists nodes that are never used: each entry is a node id or a
	// hostname glob (case-insensitive). See Excluded.
	ExcludeNodes []string
	// NoAutoNodes lists nodes that automatic placement never picks (CR-9
	// review): same entries and matching as ExcludeNodes. A profile that names
	// such a node in force_nodes may still use it. ExcludeNodes wins over
	// both. See NoAuto.
	NoAutoNodes []string
	// Recovery is the optional recovery-request feature (design 8.4b).
	Recovery Recovery
	Profiles map[string]*core.Profile
	// Unsupported are the stored profiles of a kind this version does not
	// run (unsupported.go): listed, exported and deletable, never used.
	Unsupported map[string]*KeptProfile
	// EngineSettings are engine_settings: per engine, keys to scalars
	// (string, bool, int64 or float64) that its profile scripts read with
	// engine_settings(name). The core never interprets them
	// (enginesettings.go).
	EngineSettings map[string]map[string]any
	// engineSettingsProblems are what Build found wrong with the section,
	// reported by validate.
	engineSettingsProblems []string

	// Logs are the central logging settings (CR-10).
	Logs Logs

	// AuditRetentionDays is informational (the application never deletes audit entries); 0 keeps everything.
	AuditRetentionDays int
	// Revision is the configuration revision this snapshot was built from and
	// Configured is false for the built-in defaults of an empty database.
	Revision   int64
	Configured bool

	// LoopStepWarnMs: a core-loop step longer than this is a loopSlowStep
	// history event and turns the health summary's Scheduler row amber.
	LoopStepWarnMs int
	// ModelsDiskBudgetGB, when set, is what the models folder may hold: the
	// health summary's Storage row then also judges the model files against
	// it. 0 (the default) judges the real free space only.
	ModelsDiskBudgetGB int
	// ModelTrashDays is how long a deleted model file is kept in the trash
	// before the clearing may remove it. A file's clearing date is the later
	// of the date set when it was deleted and its deletion time plus this
	// many days: raising it keeps every file longer, lowering it applies to
	// files deleted from then on only. 1 to MaxModelTrashDays, default 30.
	ModelTrashDays int
	// ModelTrashPurge turns the timed clearing of the models trash on
	// (models slice 4). Off (the default): nothing but "Remove for good"
	// removes files from the trash.
	ModelTrashPurge bool
	// DefaultUserName is the default user: the name that signs what is done
	// without an access key and without a name of the client's own (the web
	// UI, curl, scripts) in the audit log and the request log. There is no
	// login; everyone using the site is this user.
	DefaultUserName string
}

// Logs are the central logging settings (docs/architecture.md section 6). The
// address of the log store is not here: it is a deployment fact
// (LLM_SCHEDULER_LOGS_STORE_URL).
type Logs struct {
	// Enabled false: no logs object is handed out and the log routes answer 404.
	Enabled bool
	// RetentionDays and MaxDiskGiB are passed to the log store when it starts.
	RetentionDays int
	MaxDiskGiB    int
	// PushURL, when set, is the address senders are told to push to instead
	// of Potluck's own route.
	PushURL string
	// ClientIntake false: POST /api/logs and GET /api/logs/config answer 404.
	ClientIntake bool
}

// DefaultLogs returns the built-in logging settings.
func DefaultLogs() Logs {
	return Logs{Enabled: true, RetentionDays: 14, MaxDiskGiB: 20, ClientIntake: true}
}

// Recovery actions, in the only order they may be configured.
const (
	RecoveryRestartRPC    = "restart_rpc_server"
	RecoveryRestartDocker = "restart_docker"
	RecoveryReboot        = "reboot"
)

// RecoveryActions lists the allowed actions from least to most disruptive.
var RecoveryActions = []string{RecoveryRestartRPC, RecoveryRestartDocker, RecoveryReboot}

// Recovery configures recovery requests for hung workers (design 8.4b).
type Recovery struct {
	Enabled bool // false: nothing is ever sent
	// Actions is the escalation order; each is allowed once.
	Actions []string
	// MinInterval is the least time between two requests for one node.
	MinInterval time.Duration
	// StepWait is how long a step gets to take effect before the next one.
	StepWait time.Duration
	// RequestTTL is how long a request stays valid (expires_at - issued_at).
	RequestTTL time.Duration
	// HTTPTimeout bounds the POST to the fleet manager.
	HTTPTimeout time.Duration
}

// DefaultRecovery returns the built-in recovery settings (disabled).
func DefaultRecovery() Recovery {
	return Recovery{Actions: []string{RecoveryRestartRPC}, MinInterval: 120 * time.Second,
		StepWait: 90 * time.Second, RequestTTL: 45 * time.Second, HTTPTimeout: 3 * time.Second}
}

// Fleet is the connection to the legacy fleet feed (membership fleet).
//
// LEGACY: used by the fleet membership mode only, kept until phase 7. The
// fleet.* keys stay in the configuration document until then.
type Fleet struct {
	URL        string
	LocalNode  string
	StaleAfter time.Duration
}

// Defaults are the policy values used when a profile does not override them.
type Defaults struct {
	TTL                time.Duration
	MinHold            time.Duration
	MaxHold            time.Duration
	DrainAfter         time.Duration
	QueueTimeout       time.Duration
	StallTimeout       time.Duration
	CommandLoadTimeout time.Duration
	ShutdownGrace      time.Duration
	MaxPool            int
	MinShareMiB        int
	ServerBin          string
	// ForcedNodeGrace is how long a node a profile script names may be absent
	// or offline in a live view before requests for the profile fail fast.
	ForcedNodeGrace time.Duration
	// WorkerProbeInterval is how often a remote worker that backs an instance
	// gets a plain TCP connect probe (design 8.4a). 0 (the default) means the
	// probe never runs; the rest of worker health detection is always on. The
	// probe is harmful for rpc-server workers (one client, extra connections
	// fill the listen backlog): enable it only for workers that accept
	// parallel connections.
	WorkerProbeInterval time.Duration
	// WorkerSilence is how long a worker's connect probe or heartbeat may stay
	// quiet before that channel counts as silent.
	WorkerSilence time.Duration
	// WorkerProbeDuringInference lets the connect probe run while the instance
	// has a request in flight. Off by default: a worker serves one client at a
	// time, and an extra connection might disturb a live session.
	WorkerProbeDuringInference bool

	// LoadMemoryFloorMiB cancels a load when a shared-memory node's
	// fleet-reported available memory falls below it during the load (a live
	// fleet view only). 0 disables. Default 768.
	LoadMemoryFloorMiB int

	// Membership is where the pool's nodes come from: MembershipAgents
	// (registrations and heartbeats of potluck-agent, agent contract 2.7; the
	// default since build-92) or MembershipFleet (the legacy fleet feed).
	// Read at start.
	Membership string
	// WorkerModelDir is the worker launch's model_dir (agent contract 6.2):
	// true lets a worker read model files itself. Off by default. A script may
	// hold a copy as an engine setting (engine_settings); this one is what the
	// scheduler's own worker launches and load_mode use.
	WorkerModelDir bool
	// WatchdogFloorMiB is the agents' memory watchdog floor (agent contract
	// 6.7); for a device that shares system memory the usable figure is
	// min(device free, mem_available_mib - this). Default 1000.
	WatchdogFloorMiB int
	// WorkerStartTimeout is how long the worker launches of a load may stay
	// starting before the load fails with worker_start_timeout. Default 15 s.
	WorkerStartTimeout time.Duration

	// PlacementUsesReserved places on min(latest free, average free) and
	// counts what is placed or loading on a node at the larger of its reserved
	// figure and what the node measures as used. Off by default: the measured
	// free figure, as before.
	PlacementUsesReserved bool
	// ReservedDriftWarnMiB: a node whose measured use exceeds its reserved sum
	// by more than this is flagged in the node view (never an error).
	ReservedDriftWarnMiB int
	// MarginMeasuredMiB is the per-node margin on a shared-memory node, on top
	// of the watchdog floor. 0 (unset) keeps none. A script may hold a copy as
	// an engine setting (engine_settings); this one is what the scheduler uses.
	MarginMeasuredMiB int
	// MarginRefuses turns the per-node margin back into a reason to refuse
	// a placement. Off (the default), a placement that holds the need with
	// the headroom kept but not the margin
	// starts as a tight fit; the margin then only orders automatic
	// placements (one that meets it everywhere is preferred).
	MarginRefuses bool
	// FreeAverageWindow is the window of the average free memory of a node
	// (from its heartbeats). Default 30 s.
	FreeAverageWindow time.Duration

	// PlacementToleranceMiB: nodes whose usable memory differs by less than
	// this are equal for automatic placement. Equal nodes are taken warm
	// first (the last load that became ready there was the same), then by name, and a model split over them splits by one steady
	// figure, so an idle plan does not follow a few MiB of free-memory noise
	// (idle readings move by 2 to 25 MiB between reads). The figure a node is
	// ordered by moves only when its usable memory moves by more than twice
	// this. Fit is still checked on the exact figures. 0 turns it off (the
	// smallest budget that fits, then the id; the split by exact budget).
	// Default 128.
	PlacementToleranceMiB int

	// ImagesRequestTimeout bounds one request to an images instance of a
	// kind: script profile (its answer is not streamed, so no stall rule
	// applies); 0 is DefaultImagesRequestTimeout (EffectiveImagesRequestTimeout).
	ImagesRequestTimeout time.Duration
}

// DefaultImagesRequestTimeout is the images request timeout when
// defaults.images_request_timeout is 0 (unset).
const DefaultImagesRequestTimeout = 30 * time.Minute

// EffectiveImagesRequestTimeout is the longest one images request may run.
func (c *Config) EffectiveImagesRequestTimeout() time.Duration {
	if c.Defaults.ImagesRequestTimeout > 0 {
		return c.Defaults.ImagesRequestTimeout
	}
	return DefaultImagesRequestTimeout
}

// Values of defaults.membership. MembershipAgents is the built-in default
// (since build-92); MembershipFleet is the legacy mode, kept until phase 7.
const (
	MembershipFleet  = "fleet"
	MembershipAgents = "agents"
)

// AgentsMode reports whether the pool comes from agents.
func (c *Config) AgentsMode() bool { return c.Defaults.Membership == MembershipAgents }

// LocalNodeName is the node name of the machine the scheduler runs on. With
// membership agents it is the local_node setting, or fleet.local_node while
// local_node is empty, so a database written before local_node existed keeps
// its node name (no_auto_nodes and similar settings match on it). With
// membership fleet it is fleet.local_node, as before.
func (c *Config) LocalNodeName() string {
	if c.AgentsMode() && c.LocalNode != "" {
		return c.LocalNode
	}
	return c.Fleet.LocalNode
}

// Match is a tier's match clause. Empty fields are not checked.
type Match struct {
	Hostname string
	Role     string
	Source   string
	Local    *bool
	// Platform and Device match what an agent node reports (agent contract
	// 11): its platform (exact) and a device name (glob, as Hostname). A node
	// from the fleet feed reports neither, so a tier that sets one never
	// matches it.
	Platform string
	Device   string
}

// TierRule is one tiers[] entry: a match clause and the settings it grants.
type TierRule struct {
	Match Match
	core.Tier
}

// NodeOverride replaces the fleet's ip/rpc_port for a node.
type NodeOverride struct {
	RPC string
}

// Options tune parsing.
type Options struct {
	// KeepUnsupported reports whether the write being checked may keep the
	// profile although this version does not run its kind: true for one that
	// is stored just so. Nil: none may.
	KeepUnsupported func(id string, p *ProfileSpec) bool
}

// Bench is the benchmark feature's settings (design 9.3).
type Bench struct {
	// Enabled is true when data_dir is set and bench.enabled is not false.
	Enabled bool
	// EnabledSetting is the bench_enabled setting (Enabled also needs data_dir).
	EnabledSetting bool
	// RegressLoadPct: a load this much slower than the baseline's is a regression (default 15).
	RegressLoadPct float64
	// RegressDecodePct: decode tokens per second this much lower is a regression (default 7).
	RegressDecodePct float64
	// MaxRunMinutes stops a run that takes longer (default 720: a Full pass takes 6 to 7 hours).
	MaxRunMinutes int
	// RetentionDays: a finished, unpinned run older than this many days is
	// trimmed (its requests and transcripts removed; the run, its steps and its
	// measurements kept). 0, the default, is off: nothing is ever trimmed.
	RetentionDays int
	// NotStartable (bench_not_startable) lists benchmark and group ids that
	// may not be started: a run of one, or of a group that holds one at any
	// depth, is refused whole before anything starts. Empty by default.
	NotStartable []string
	// Benchmarks and Suites are seeded into the database at start (source "config").
	Benchmarks []*benchspec.Benchmark
	Suites     []*benchspec.Suite
}

// Defaults of the websocket and benchmark settings.
const (
	DefaultWSMaxClients     = 32
	MaxWSMaxClients         = 1000
	DefaultRegressLoadPct   = 15
	DefaultRegressDecodePct = 7
	DefaultMaxRunMinutes    = 720
	// DefaultBenchRetentionDays and MaxBenchRetentionDays bound bench_retention_days.
	DefaultBenchRetentionDays = 0 // off: nothing is trimmed until the owner sets it
	MaxBenchRetentionDays     = 36500
)
