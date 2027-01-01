package config

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// Scopes of a Field: where its value lives in the configuration document.
const (
	ScopeSettings = "settings"
	ScopeRecovery = "recovery"
	ScopeFleet    = "fleet"
	ScopeProfile  = "profile"
	ScopeTier     = "tier"
)

// Field describes one configurable value, for validation and for generic forms.
type Field struct {
	Key             string   `json:"key"`
	Scope           string   `json:"scope"`
	Section         string   `json:"section"`
	Type            string   `json:"type"` // duration, int, float, bool, enum, string, list
	Enum            []string `json:"enum,omitempty"`
	Default         any      `json:"default"`
	Min             *float64 `json:"min,omitempty"`
	Max             *float64 `json:"max,omitempty"`
	Unit            string   `json:"unit,omitempty"`
	Description     string   `json:"description"`
	RestartRequired bool     `json:"restart_required"`
	Required        bool     `json:"required,omitempty"`
	AppliesTo       string   `json:"applies_to,omitempty"` // profile fields: script or command
	Nullable        bool     `json:"nullable,omitempty"`   // null or absent means "use the default"

	ptr func(c *Config) any
}

func num(v float64) *float64 { return &v }

func mk(scope, section, key, typ, unit, desc string, ptr func(c *Config) any, min, max *float64) Field {
	return Field{Key: key, Scope: scope, Section: section, Type: typ, Unit: unit, Description: desc, ptr: ptr, Min: min, Max: max}
}

// notWithAgents ends the description of a recovery or fleet key that
// membership agents ignores.
const notWithAgents = " Not used with membership agents."

// settingFields is every key of the settings, recovery and fleet scopes.
var settingFields = buildSettingFields()

func buildSettingFields() []Field {
	S, R, F := ScopeSettings, ScopeRecovery, ScopeFleet
	d := func(key, sec, desc string, p func(c *Config) *time.Duration, min *float64) Field {
		return mk(S, sec, key, "duration", "seconds", desc, func(c *Config) any { return p(c) }, min, nil)
	}
	i := func(key, sec, desc, unit string, p func(c *Config) *int, min, max *float64) Field {
		return mk(S, sec, key, "int", unit, desc, func(c *Config) any { return p(c) }, min, max)
	}
	f := func(key, sec, desc string, p func(c *Config) *float64, min, max *float64) Field {
		return mk(S, sec, key, "float", "", desc, func(c *Config) any { return p(c) }, min, max)
	}
	b := func(key, sec, desc string, p func(c *Config) *bool) Field {
		return mk(S, sec, key, "bool", "", desc, func(c *Config) any { return p(c) }, nil, nil)
	}
	s := func(key, sec, desc string, p func(c *Config) *string) Field {
		return mk(S, sec, key, "string", "", desc, func(c *Config) any { return p(c) }, nil, nil)
	}
	fs := []Field{
		d("ttl", "timing", "How long a model may sit idle before it is unloaded; 0 means never unload.", func(c *Config) *time.Duration { return &c.Defaults.TTL }, num(0)),
		d("min_hold", "timing", "Least time an instance is protected from being displaced by other requests.", func(c *Config) *time.Duration { return &c.Defaults.MinHold }, num(1)),
		d("max_hold", "timing", "Longest time an instance is protected from being displaced; must be at least min_hold.", func(c *Config) *time.Duration { return &c.Defaults.MaxHold }, num(1)),
		d("drain_after", "timing", "How long a busy model is left alone before a waiting request asks it to drain.", func(c *Config) *time.Duration { return &c.Defaults.DrainAfter }, num(1)),
		d("queue_timeout", "timing", "Longest a request may wait in the queue without being given a model.", func(c *Config) *time.Duration { return &c.Defaults.QueueTimeout }, num(1)),
		d("images_request_timeout", "timing", "Longest time one request to an images instance (a kind: script profile whose plan serves images) may run; its answer is not streamed, so stall_timeout does not apply. 0 uses the built-in 30 minutes.", func(c *Config) *time.Duration { return &c.Defaults.ImagesRequestTimeout }, num(0)),
		d("stall_timeout", "timing", "Longest gap between streamed chunks once a response has begun; 0 disables the check.", func(c *Config) *time.Duration { return &c.Defaults.StallTimeout }, num(0)),
		d("command_load_timeout", "timing", "Load timeout for profiles of kind command.", func(c *Config) *time.Duration { return &c.Defaults.CommandLoadTimeout }, num(1)),
		d("shutdown_grace", "timing", "How long a clean shutdown waits for in-flight requests before killing children.", func(c *Config) *time.Duration { return &c.Defaults.ShutdownGrace }, num(1)),
		d("forced_node_grace", "timing", "How long a node a profile script names may be absent or offline before requests for the profile fail at once.", func(c *Config) *time.Duration { return &c.Defaults.ForcedNodeGrace }, num(1)),
		i("max_pool", "capacity", "Most nodes one placement of the scheduler itself may be spread across. No profile this version runs uses it: a command profile has one node, a script states its own limit.", "nodes", func(c *Config) *int { return &c.Defaults.MaxPool }, num(1), nil),
		i("placement_tolerance_mib", "capacity", "Nodes whose usable memory differs by less than this are equal for automatic placement: taken warm first (the last load there was the same), then by name, and split evenly, so an idle plan does not follow a few MiB of free-memory noise. Fit is still checked on the exact figures. 0: the smallest budget that fits, split by exact budget.", "MiB", func(c *Config) *int { return &c.Defaults.PlacementToleranceMiB }, num(0), nil),
		i("min_share_mib", "capacity", "Least memory a node must be able to hold to take part in a placement of the scheduler itself; a profile script states its own.", "MiB", func(c *Config) *int { return &c.Defaults.MinShareMiB }, num(0), nil),
		s("server_bin", "runtime", "The host program whose build is compared with the release at start (the same-build rule). Read-only: it can only be set in the start configuration of the scheduler, and this version has no option for it: the built-in value is used.", func(c *Config) *string { return &c.Defaults.ServerBin }),
		s("local_probe_cmd", "runtime", "Command that reports the local GPU's total and used memory. Read-only: it can only be set in the start configuration of the scheduler (LLM_SCHEDULER_LOCAL_PROBE_CMD or --local-probe-cmd).", func(c *Config) *string { return &c.LocalProbeCmd }),
		s("local_node", "runtime", "The node name of the machine the scheduler runs on (no_auto_nodes and exclude_nodes can name it). Used with membership agents; while it is empty, fleet.local_node is used instead. With membership fleet, fleet.local_node is used.", func(c *Config) *string { return &c.LocalNode }),
		i("load_memory_floor_mib", "safety", "Cancel a load when a shared-memory node's available memory falls below this; 0 turns the watch off.", "MiB", func(c *Config) *int { return &c.Defaults.LoadMemoryFloorMiB }, num(0), nil),
		b("placement_uses_reserved", "safety", "Place on the smaller of the latest and the average free memory, and count what is placed or loading on a node at the larger of its reserved figure and what the node measures as used. Off places on the measured free figure.", func(c *Config) *bool { return &c.Defaults.PlacementUsesReserved }),
		i("reserved_drift_warn_mib", "safety", "Flag a node in the node view when its measured use exceeds what is reserved on it by more than this (something else uses memory, or a need is wrong). Never an error.", "MiB", func(c *Config) *int { return &c.Defaults.ReservedDriftWarnMiB }, num(0), nil),
		i("margin_measured_mib", "safety", "Margin kept on each shared-memory node, on top of the watchdog floor, for a command profile and for a script whose placement asks for the measured margin. 0: none. A script may hold a copy of its own as an engine setting; the scheduler uses this one.", "MiB", func(c *Config) *int { return &c.Defaults.MarginMeasuredMiB }, num(0), nil),
		b("margin_refuses", "safety", "Refuse a placement that does not keep the per-node margin. Off, such a placement starts as a tight fit when the need fits with the headroom kept; the margin then only makes Potluck prefer placements that meet it.", func(c *Config) *bool { return &c.Defaults.MarginRefuses }),
		d("free_average_window", "safety", "Window of a node's average free memory, from its heartbeats; placement_uses_reserved places on the smaller of the latest figure and this average.", func(c *Config) *time.Duration { return &c.Defaults.FreeAverageWindow }, num(0)),
		d("worker_silence", "workers", "How long a worker's connect probe or heartbeat may stay quiet before it counts as silent.", func(c *Config) *time.Duration { return &c.Defaults.WorkerSilence }, num(1)),
		d("worker_probe_interval", "workers", "How often a TCP connect probe checks workers; 0 turns it off (leave it off for workers that serve one connection at a time).", func(c *Config) *time.Duration { return &c.Defaults.WorkerProbeInterval }, num(0)),
		b("worker_probe_during_inference", "workers", "Let the connect probe run while the instance has a request in flight.", func(c *Config) *bool { return &c.Defaults.WorkerProbeDuringInference }),
		{Key: "membership", Scope: S, Section: "agents", Type: "enum", Enum: []string{MembershipFleet, MembershipAgents},
			Description: "Where the pool's nodes come from: agents (registrations of potluck-agent) or fleet (the legacy fleet feed). Read once at start.",
			ptr:         func(c *Config) any { return &c.Defaults.Membership }},
		b("worker_model_dir", "agents", "Let worker launches read model files themselves (model_dir in the worker launch); off, the weights are sent over the worker connection. A script may hold a copy of its own as an engine setting; the scheduler uses this one for its own worker launches and for load_mode.", func(c *Config) *bool { return &c.Defaults.WorkerModelDir }),
		s("default_model_source", "agents", "The model source a machine made with Create new zone is given when the dialog names none: share:<host>:/<path> (an NFS export the machine mounts), dir:/<path> (a folder on the machine) or push (the weights are sent over the worker connection). Empty (the default): there is none, and creating a zone without a model source is refused. Write it as the new machines reach it.", func(c *Config) *string { return &c.DefaultModelSource }),
		i("watchdog_floor_mib", "agents", "The agents' memory watchdog floor; a device that shares system memory counts at most the node's available memory minus this.", "MiB", func(c *Config) *int { return &c.Defaults.WatchdogFloorMiB }, num(0), nil),
		d("worker_start_timeout", "agents", "How long the worker launches of a load may stay starting before the load fails with worker_start_timeout.", func(c *Config) *time.Duration { return &c.Defaults.WorkerStartTimeout }, num(1)),
		i("child_log_keep", "retention", "Most child log files kept in the child log directory; the oldest are deleted.", "files", func(c *Config) *int { return &c.ChildLogKeep }, num(1), nil),
		i("history_max_file_mib", "retention", "Size at which an event history file is rotated.", "MiB", func(c *Config) *int { return &c.HistoryMaxFileMiB }, num(1), nil),
		i("history_keep_files", "retention", "Most event history files kept; the oldest are deleted.", "files", func(c *Config) *int { return &c.HistoryKeepFiles }, num(1), nil),
		i("history_memory_events", "retention", "Newest events held in memory for history queries.", "events", func(c *Config) *int { return &c.HistoryMemoryEvents }, num(1), num(MaxHistoryMemoryEvents)),
		i("usage_request_days", "retention", "Days the request log (usage.db in the data directory) keeps each request.", "days", func(c *Config) *int { return &c.UsageRequestDays }, num(1), num(MaxUsageDays)),
		i("usage_hourly_days", "retention", "Days the request log keeps its hourly totals; daily totals are kept for ever.", "days", func(c *Config) *int { return &c.UsageHourlyDays }, num(1), num(MaxUsageDays)),
		i("audit_retention_days", "retention", "Audit entries older than this many days may be pruned by an operator; the application itself never deletes entries (0 keeps everything and is the default).", "days", func(c *Config) *int { return &c.AuditRetentionDays }, num(0), nil),
		b("logs_enabled", "logs", "Central logging (CR-10). Off: no logs object is handed out and the log routes answer 404. It is also off while Potluck has no log store address (LLM_SCHEDULER_LOGS_STORE_URL) and logs_push_url is empty.", func(c *Config) *bool { return &c.Logs.Enabled }),
		i("logs_retention_days", "logs", "How long the log store keeps lines. Passed to the store when it starts.", "days", func(c *Config) *int { return &c.Logs.RetentionDays }, num(1), num(MaxLogsRetentionDays)),
		i("logs_max_disk_gib", "logs", "Most disk space the log store uses; the oldest lines go first. Passed to the store when it starts.", "GiB", func(c *Config) *int { return &c.Logs.MaxDiskGiB }, num(1), num(MaxLogsMaxDiskGiB)),
		s("logs_push_url", "logs", "Empty: senders push logs to Potluck's own route. Set (http:// or https://): senders are told this address instead.", func(c *Config) *string { return &c.Logs.PushURL }),
		b("logs_client_intake", "logs", "Let clients push log lines to POST /api/logs. Off: that route and GET /api/logs/config answer 404.", func(c *Config) *bool { return &c.Logs.ClientIntake }),
		i("ws_max_clients", "api", "Most concurrent live (WebSocket) clients.", "clients", func(c *Config) *int { return &c.WSMaxClients }, num(1), num(MaxWSMaxClients)),
		b("requests_live_timings", "api", "Ask the server of a kind: command profile for timings on every streamed event (\"timings_per_token\": true) for /v1 chat and completion streams that do not set it themselves, so a running request shows tokens in and the prefill rate live. Benchmark requests are left as sent. Adds a \"timings\" key to each event the client receives. A kind: script profile is not affected: its plan's request_defaults apply whatever this setting says, benchmark requests included (reporting keys only, never a key the client sent).", func(c *Config) *bool { return &c.RequestsLiveTimings }),
		i("loop_step_warn_ms", "health", "A step of the scheduler's core loop that takes longer than this is recorded (loopSlowStep, at most once a minute) and turns the Scheduler row of the health summary amber. Requests and status reads wait while a step runs.", "ms", func(c *Config) *int { return &c.LoopStepWarnMs }, num(10), num(MaxLoopStepWarnMs)),
		s("default_user_name", "api", "The default user: the name that signs, in the audit log and the request log, what is done without an access key and without a name of the client's own (the web UI, curl, scripts). There is no login; everyone using the site is this user. 1 to 40 characters, no control characters.", func(c *Config) *string { return &c.DefaultUserName }),
		i("models_disk_budget_gb", "health", "What the models folder may hold. 0 (the default): the health summary judges the real free space of the disks only. Set: it also judges the model files against this budget (amber at 90 %, red when over).", "GB", func(c *Config) *int { return &c.ModelsDiskBudgetGB }, num(0), nil),
		i("model_trash_days", "retention", "How long a deleted model file is kept in the trash (inside the models folder, restorable) before it may be removed for good. A file is cleared at the later of two dates: the one it was given when it was deleted, and its deletion time plus this many days. Raising it keeps every file in the trash longer, those already there too; lowering it applies only to files deleted from then on, so no file is cleared sooner than the date it was given. Files are cleared only while model_trash_purge is on.", "days", func(c *Config) *int { return &c.ModelTrashDays }, num(1), num(MaxModelTrashDays)),
		b("model_trash_purge", "retention", "Clear the models trash on its own: at start and once an hour, a file whose clearing date (model_trash_days) has passed is erased for good, a few at a time, each with a history event and an audit entry signed potluck. It cannot be undone. Off (the default): only \"Remove for good\" erases a file, and the trash only grows. Nothing is cleared while the models folder is read-only.", func(c *Config) *bool { return &c.ModelTrashPurge }),
		b("bench_enabled", "bench", "Turn the benchmark feature on or off.", func(c *Config) *bool { return &c.Bench.EnabledSetting }),
		f("bench_regress_load_pct", "bench", "A load this much slower than the baseline run's is flagged as a regression.", func(c *Config) *float64 { return &c.Bench.RegressLoadPct }, num(0.001), num(1000)),
		f("bench_regress_decode_pct", "bench", "Decode tokens per second this much lower than the baseline's is flagged as a regression.", func(c *Config) *float64 { return &c.Bench.RegressDecodePct }, num(0.001), num(100)),
		i("bench_max_run_minutes", "bench", "A benchmark run that takes longer than this is stopped and marked failed. Default 720 (12 hours): a Full pass takes 6 to 7 hours. A stored value is kept.", "minutes", func(c *Config) *int { return &c.Bench.MaxRunMinutes }, num(1), num(10080)),
		i("bench_retention_days", "bench", "Off by default (0): nothing is removed. When set, a finished, unpinned benchmark run older than this many days is trimmed: its requests and transcripts are removed, the run, its steps and its measurements stay, and the trim is logged. Checked every hour. Preview with GET /api/bench/removals/preview?days=N.", "days", func(c *Config) *int { return &c.Bench.RetentionDays }, num(0), num(MaxBenchRetentionDays)),
		{Key: "bench_not_startable", Scope: S, Section: "bench", Type: "list", Description: "Benchmark and group ids that may not be started (from the page, the API or a schedule). A run of one, or of a group that holds one at any depth, is refused whole before anything starts, and the Benchmarks pages show \"Not startable here\" instead of Run. Empty by default.", ptr: func(c *Config) any { return &c.Bench.NotStartable }},

		{Key: "enabled", Scope: R, Section: "recovery", Type: "bool", Description: "Send recovery requests for hung workers; off means nothing is ever sent." + notWithAgents, ptr: func(c *Config) any { return &c.Recovery.Enabled }},
		{Key: "actions", Scope: R, Section: "recovery", Type: "list", Enum: RecoveryActions, Description: "Recovery actions in escalation order; each may appear once, in the order restart_rpc_server, restart_docker, reboot." + notWithAgents, ptr: func(c *Config) any { return &c.Recovery.Actions }},
		{Key: "min_interval", Scope: R, Section: "recovery", Type: "duration", Unit: "seconds", Min: num(60), Description: "Least time between two recovery requests for one node." + notWithAgents, ptr: func(c *Config) any { return &c.Recovery.MinInterval }},
		{Key: "step_wait", Scope: R, Section: "recovery", Type: "duration", Unit: "seconds", Min: num(1), Description: "How long a recovery step gets to take effect before the next one is sent." + notWithAgents, ptr: func(c *Config) any { return &c.Recovery.StepWait }},
		{Key: "request_ttl", Scope: R, Section: "recovery", Type: "duration", Unit: "seconds", Min: num(1), Max: num(60), Description: "How long a recovery request stays valid at the node." + notWithAgents, ptr: func(c *Config) any { return &c.Recovery.RequestTTL }},
		{Key: "http_timeout", Scope: R, Section: "recovery", Type: "duration", Unit: "seconds", Min: num(1), Description: "Timeout of the request that hands a recovery request to the fleet manager." + notWithAgents, ptr: func(c *Config) any { return &c.Recovery.HTTPTimeout }},

		{Key: "url", Scope: F, Section: "fleet", Type: "string", Description: "Base URL of the legacy fleet feed; empty means only the local node is used. Read once when the fleet client starts." + notWithAgents, ptr: func(c *Config) any { return &c.Fleet.URL }},
		{Key: "local_node", Scope: F, Section: "fleet", Type: "string", Description: "The fleet name of the host the scheduler runs on. Read once when the fleet client starts. With membership agents it is used only while the local_node setting is empty.", ptr: func(c *Config) any { return &c.Fleet.LocalNode }},
		{Key: "stale_after", Scope: F, Section: "fleet", Type: "duration", Unit: "seconds", Min: num(1), Description: "Age of the fleet view beyond which remote nodes are not used." + notWithAgents, ptr: func(c *Config) any { return &c.Fleet.StaleAfter }},
	}
	// Restart-required: read once at startup by long-lived components.
	restart := map[string]string{"server_bin": S, "local_probe_cmd": S, "child_log_keep": S, "history_max_file_mib": S, "history_keep_files": S,
		"history_memory_events": S, "usage_request_days": S, "usage_hourly_days": S, "ws_max_clients": S, "bench_enabled": S, "bench_regress_load_pct": S, "bench_regress_decode_pct": S,
		"url": F, "local_node": F, "membership": S}
	base := newBase(Bootstrap{})
	for n := range fs {
		if sc, ok := restart[fs[n].Key]; ok && sc == fs[n].Scope {
			fs[n].RestartRequired = true
		}
		fs[n].Default = normalizeValue(derefPtr(fs[n].ptr(base)))
	}
	return fs
}

func derefPtr(p any) any {
	switch v := p.(type) {
	case *time.Duration:
		return *v
	case *int:
		return *v
	case *float64:
		return *v
	case *bool:
		return *v
	case *string:
		return *v
	case *[]string:
		out := make([]any, len(*v))
		for i, s := range *v {
			out[i] = s
		}
		return out
	}
	return nil
}

// normalizeValue gives the JSON form of a typed value (durations become strings).
func normalizeValue(v any) any {
	switch x := v.(type) {
	case time.Duration:
		return x.String()
	case int:
		return float64(x)
	}
	return v
}

// SettingFields returns the fields of a scope (settings, recovery or fleet).
func SettingFields(scope string) []Field {
	var out []Field
	for _, f := range settingFields {
		if f.Scope == scope {
			out = append(out, f)
		}
	}
	return out
}

func findField(scope, key string) (*Field, bool) {
	for i := range settingFields {
		if settingFields[i].Scope == scope && settingFields[i].Key == key {
			return &settingFields[i], true
		}
	}
	return nil, false
}

// SettingValue is the current value of a field of c in JSON form.
func SettingValue(c *Config, scope, key string) any {
	f, ok := findField(scope, key)
	if !ok {
		return nil
	}
	return normalizeValue(derefPtr(f.ptr(c)))
}

// CoerceSetting checks that v (a decoded JSON value) fits the field's type and returns its stored JSON form.
func CoerceSetting(scope, key string, v any) (any, error) {
	f, ok := findField(scope, key)
	if !ok {
		return nil, fmt.Errorf("unknown %s setting %q", scope, key)
	}
	switch f.Type {
	case "duration":
		d, err := ParseDurationValue(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", key, err)
		}
		return d.String(), nil
	case "int":
		x, ok := v.(float64)
		if !ok || x != math.Trunc(x) || math.Abs(x) > 1e12 {
			return nil, fmt.Errorf("%s: must be a whole number", key)
		}
		return x, nil
	case "float":
		x, ok := v.(float64)
		if !ok {
			return nil, fmt.Errorf("%s: must be a number", key)
		}
		return x, nil
	case "bool":
		x, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("%s: must be true or false", key)
		}
		return x, nil
	case "string", "enum":
		x, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%s: must be a string", key)
		}
		return strings.TrimSpace(x), nil
	case "list":
		raw, ok := v.([]any)
		if !ok {
			return nil, fmt.Errorf("%s: must be a list of strings", key)
		}
		out := make([]any, len(raw))
		for i, e := range raw {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("%s: entry %d must be a string", key, i)
			}
			out[i] = strings.TrimSpace(s)
		}
		return out, nil
	}
	return nil, fmt.Errorf("%s: unsupported type %s", key, f.Type)
}

func applyValue(f *Field, c *Config, v any) {
	switch p := f.ptr(c).(type) {
	case *time.Duration:
		d, _ := ParseDurationValue(v)
		*p = d
	case *int:
		*p = int(v.(float64))
	case *float64:
		*p = v.(float64)
	case *bool:
		*p = v.(bool)
	case *string:
		*p = v.(string)
	case *[]string:
		out := []string{}
		for _, e := range v.([]any) {
			out = append(out, e.(string))
		}
		*p = out
	}
}

// profileFields and tierFields describe the profile and tier documents.
var profileFields = []Field{
	{Key: "kind", Section: "identity", Type: "enum", Enum: []string{"script", "command"}, Required: true, Description: "How the profile is started: script (a profile script decides which engine builds run where; the scheduler checks its memory needs and launches it through the agents) or command (a fixed command on the local node). It must be written: there is no default."},
	{Key: "engine", Section: "identity", Type: "enum", AppliesTo: "command", Enum: []string{"generic"}, Nullable: true, Description: "The engine that runs a profile of kind command: generic, the only one. Empty is the same."},
	{Key: "needs_mib", Section: "memory", Type: "int", Default: 0.0, Min: num(0), Unit: "MiB", Description: "Memory the program needs, as measured. Kind command only, and required for it: a script states the needs of its own roles."},
	{Key: "cmd", Section: "command", Type: "string", AppliesTo: "command", Required: true, Description: "Command line containing ${PORT}."},
	{Key: "check_endpoint", Section: "command", Type: "string", AppliesTo: "command", Description: "Readiness path polled on the command's port."},
	{Key: "script", Section: "script", Type: "text", AppliesTo: "script", Required: true, Description: "The profile script (Starlark, def plan(req, fleet)): it returns the plan of the load, which engine build runs on which node with what arguments and memory needs. Checked on every write. Written with the settings permission like any profile field; the script runtime bounds steps and time but not memory, so only trusted people may write scripts."},
	{Key: "options", Section: "script", Type: "map", AppliesTo: "script", Description: "Profile settings the script reads as req.options: names to strings, numbers or booleans (presented to the script as strings)."},
	{Key: "engines", Section: "script", Type: "map", AppliesTo: "script", Description: "Engine builds this profile pins, engine name to build (for example llama: <build>). For a pinned engine the script's load(\"@<engine>//...\") reads that build's library and engine(\"<engine>\") returns that build, whichever build is active; engine(\"<engine>\", build=...) naming another build is an error. Engines left out get the active build. Only the names are checked on a write; a build missing from the store fails the plan. A pinned build counts as in use: the store refuses to remove it."},
	{Key: "aliases", Section: "identity", Type: "list", Description: "Other names that resolve to this profile."},
	{Key: "description", Section: "identity", Type: "string", Description: "Free text for people: what this profile is for. One line, at most 500 characters; it changes nothing in scheduling."},
	{Key: "generated", Section: "identity", Type: "bool", Nullable: true, Description: "Marks a profile that a tool generated (a benchmark matrix, a sweep) rather than a person wrote. Lists of models keep such profiles out of the way. Empty means not said: the id decides (bench-*, b-* and m-* count as generated)."},
	{Key: "stage", Section: "identity", Type: "enum", Enum: []string{"test", "production"}, Nullable: true, Description: "Whether the profile is a test or a production profile. Empty means not said: a generated profile counts as test, any other as production. It changes nothing in scheduling."},
	{Key: "display_name", Section: "identity", Type: "string", Description: "A name for people, shown in place of the id (a test profile is shown as \"TEST - \" and the name). One line, at most 80 characters; not another profile's id, alias or display name; it changes nothing in scheduling."},
	{Key: "ttl", Section: "timing", Type: "duration", Unit: "seconds", Nullable: true, Min: num(0), Description: "Idle unload time for this profile; empty uses the default, 0 never unloads."},
	{Key: "load_timeout", Section: "timing", Type: "duration", Unit: "seconds", Default: "0s", Min: num(0), Description: "Load timeout for this profile (kind command); 0 uses the command_load_timeout setting."},
	{Key: "stall_timeout", Section: "timing", Type: "duration", Unit: "seconds", Nullable: true, Min: num(0), Description: "Longest gap between streamed chunks; empty uses the default, 0 disables the check."},
}

var tierFields = []Field{
	{Key: "match.hostname", Section: "match", Type: "string", Description: "Case-insensitive hostname glob a node must match."},
	{Key: "match.role", Section: "match", Type: "string", Description: "Fleet role a node must have."},
	{Key: "match.source", Section: "match", Type: "string", Description: "Fleet source a node must have."},
	{Key: "match.local", Section: "match", Type: "bool", Nullable: true, Description: "True matches only the local host, false only remote nodes."},
	{Key: "match.platform", Section: "match", Type: "string", Description: "Platform an agent node must have been given at registration, exact (for example linux-amd64-vulkan). Never matches a node from the fleet feed."},
	{Key: "match.device", Section: "match", Type: "string", Description: "Case-insensitive glob one of the device names an agent node reports must match: a GPU model of its registration or a device of its heartbeat. Never matches a node from the fleet feed."},
	{Key: "priority", Section: "tier", Type: "int", Required: true, Min: num(1), Description: "Tier priority; lower is preferred."},
	{Key: "headroom_mib", Section: "tier", Type: "int", Default: 0.0, Min: num(0), Unit: "MiB", Description: "Memory kept free on a node of this tier."},
	{Key: "shared_memory", Section: "tier", Type: "bool", Default: false, Description: "The node's GPU memory is system RAM."},
	{Key: "link_mb_s", Section: "tier", Type: "float", Default: 0.0, Min: num(0), Unit: "MB/s", Description: "Link speed used to size load timeouts."},
	{Key: "settle", Section: "tier", Type: "duration", Unit: "seconds", Default: "0s", Min: num(0), Description: "How long a node is unusable after an instance releases it."},
}

// Schema returns every field: settings, recovery, fleet, profile and tier.
func Schema() []Field {
	out := append([]Field(nil), settingFields...)
	for _, f := range profileFields {
		f.Scope = ScopeProfile
		out = append(out, f)
	}
	for _, f := range tierFields {
		f.Scope = ScopeTier
		out = append(out, f)
	}
	return out
}

// SettingFieldByKey looks up a field of the settings, recovery or fleet scope.
func SettingFieldByKey(scope, key string) (Field, bool) {
	f, ok := findField(scope, key)
	if !ok {
		return Field{}, false
	}
	return *f, true
}
