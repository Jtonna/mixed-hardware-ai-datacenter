// Package script runs profile scripts: small Starlark programs that turn a
// load request and the fleet's current facts into a launch plan. Potluck
// checks the plan's memory needs and launches it; the script never decides
// fit and never touches a node.
//
// This comment is the reference for script authors.
//
// # The entry point
//
// A profile script defines exactly one top-level function:
//
//	def plan(req, fleet):
//	    ...
//	    return plan(roles, api = "chat")
//
// Inside the script the name plan always means the built-in below (the
// runtime takes the def aside as the entry point), so the def can return
// plan(...) directly. No other binding of the name plan is allowed.
//
// req is the request:
//
//	req.profile   the profile name
//	req.model     the model name the client asked for
//	req.options   dict of the profile's string settings, in key order
//	req.engines   dict of the profile's engine pins (engine to build), in key order
//
// fleet is the fleet view, passed in (not a global): pass it on to library
// functions that need it.
//
// # Built-ins
//
//	fleet.nodes(can_run=None, tier=None, platform=None, fits=None, evict=True)
//	    The usable nodes, in the placer's preference order, filtered. A node
//	    in no_auto_nodes is never listed: like a profile's force_nodes, a
//	    script uses one only by naming it (fleet.node(name), or its name or
//	    id as a role's node). The scheduler's own machine is never listed
//	    either (fleet.local()):
//	    can_run  an engine value: program engines need files for the node's
//	             platform, container engines need the node's
//	             container_launch capability
//	    tier     a tier name or a list of names
//	    platform a platform key or a list of keys
//	    fits     mem(...): the node's memory covers it. On a
//	             shared-memory node device_mib + ram_mib is compared with
//	             the device figure (one pool). This is a hint for choosing;
//	             Potluck makes the real fit check from the plan's needs.
//	    evict    True: fits counts a node held by Potluck's own instance
//	             with that instance unloaded (the *_if_evicted figures), as
//	             the load may evict it; False: only memory free now
//	             (free_device_mib, free_ram_mib), so no eviction is needed.
//	             A node runs one script instance at a time: a node that
//	             holds one of Potluck's instances (held_by != "") is
//	             evicted when a script role lands on it, even when the
//	             memory beside that instance would fit. A script that must
//	             never evict anything also requires held_by == "" (the
//	             example "never evict" below).
//
//	fleet.node(name)
//	    One node by id, else by name. An unknown name, or a name two nodes
//	    share, is an error (use the id then). A node the scheduler knows
//	    that takes no new load now (Host NodeFacts.NotNow; not listed by
//	    fleet.nodes()) is not returned: the run ends with a not_now error
//	    naming it, and the scheduler makes the request wait or refuses it
//	    (docs/script-profiles.md). A role's node given by name or id does
//	    the same.
//
//	fleet.place(need_mib, margin_permille=None, per_node_mib=0, reserve_mib=0,
//	            min_share_mib=0, nodes=None, count=None, min_nodes=None,
//	            max_nodes=None, tiers=None, exclude=None, evict=True,
//	            prefer_last_loaded=None, prefer=None)
//	    The scheduler's own placer (place.go): which nodes hold need_mib
//	    together, in device order, as Potluck places its own profiles.
//	    The candidates, their budgets, what may be evicted and the fleet's
//	    rules (placement_tolerance_mib, the shared-memory node margins,
//	    not counted with tight fits on) are the scheduler's; the gate and
//	    the margin-first tries of a kind llama placement (neverfits.go,
//	    tight.go) are not applied. The script says what it needs, and any
//	    figure tuned for its engine is a parameter:
//	    need_mib           the total over the placement; or a dict of node
//	                       count to total, when the need depends on how
//	                       many nodes share it (a count between entries
//	                       takes the entry below it)
//	    margin_permille    None: the need is measured (the budgets' sum
//	                       must reach it). A number: the need is an
//	                       estimate, raised by this margin, and the
//	                       fleet's estimate margins apply
//	    per_node_mib       what running on a node costs besides its share
//	                       of an estimated need, taken off every chosen
//	                       node's budget; refused on a measured need,
//	                       which contains it
//	    reserve_mib        kept free on every chosen node besides its share
//	                       (growth while the load runs)
//	    min_share_mib      a node whose share would be smaller is not used
//	    nodes              forced: exactly these nodes (nodes, names or
//	                       ids) in this order, no fit check; tiers and
//	                       min_share_mib still apply (a node outside them
//	                       is missing); per_node_mib, reserve_mib and the
//	                       prefer arguments are refused with it
//	    count, min_nodes, max_nodes, tiers, exclude
//	                       bounds of an automatic placement (no bound when
//	                       left out; tiers are names as node.tier gives
//	                       them; exclude lists nodes)
//	    evict              True: nodes Potluck's instances hold may be used
//	                       when the hold rules allow; their profiles are
//	                       the victims. False: free nodes only
//	    prefer_last_loaded, prefer
//	                       first among nodes the scheduler counts as equal:
//	                       those whose last ready load read this catalog
//	                       file (likely still cached), then these nodes
//	    Every figure is 0 to 2**32 MiB, margin_permille 0 to 100000, an
//	    automatic placement at most 8 nodes (count, min_nodes, max_nodes;
//	    8 when max_nodes is left out) and a need table 1 to 64 nodes; a
//	    call outside is refused (invalid). A run makes at most 64 calls,
//	    and the search ends at the script's deadline (a timeout).
//	    The answer is a frozen struct: ok; nodes (each: node, id,
//	    budget_mib, split_mib: the node's share in the steady split, or 0
//	    when there is none and the shares are the budgets); victims; and
//	    when not ok: reason (no_fit, exceeds_capacity, forced_unavailable,
//	    invalid), message, need_mib, required_mib, capacity_mib,
//	    max_nodes, missing. How the shares become an engine's own split
//	    argument is the engine library's (the llama library's
//	    tensor_split_arg). The scheduler's machine is never one of the
//	    nodes, nor a node the script does not see. The facts are the ones
//	    the node facts were read with: one run, one answer. When the plan
//	    starts, every automatic placement it uses is held again to its
//	    request on the live figures; if it no longer holds, the plan does
//	    not launch and the script runs again.
//
//	fleet.local()
//	    The scheduler's own machine (local True), None when there is none.
//	    It takes only the serving role of a plan that also has a role on a
//	    node, runtime program, with needs.device_mib 0, of an engine build
//	    the operator allowed there; any number of instances may have their
//	    serving role there at once, each counted against its free_ram_mib
//	    (the machine's memory budget, as for kind llama loads hosted
//	    there). Its platform is the scheduler's own key (not any node's).
//	    Launches there are off by default: launches_off then says why
//	    (the operator's allowlist is empty) and every plan with a role
//	    there is refused; the node is reported all the same.
//
//	node fields
//	    name, id, platform, tier, total_device_mib, shared_memory (bool),
//	    link_mbs: the link speed of the node's tier in MB/s (10^6 bytes
//	        per second), a float; 0.0 when the tier gives none; a tier
//	        edit makes a waiting plan that read it run again
//	        (Plan.LinkRead),
//	    free_device_mib, free_ram_mib: free now, after everything on the
//	        node, Potluck's own loaded models and reservations included
//	        (free_ram_mib -1 when not known),
//	    no_auto: the node is in no_auto_nodes (only reachable by name),
//	    local: the scheduler's own machine (fleet.local()),
//	    launches_off: on that machine, why no role may run there; ""
//	        when some may, and on every other node,
//	    held_by: the profile of Potluck's instance on the node, "" when
//	        none (a node runs one script instance at a time),
//	    free_device_mib_if_evicted, free_ram_mib_if_evicted: with that
//	        instance unloaded, which a load may evict under the hold rules
//	        (it may wait for it); equal to the free figures when held_by
//	        is "",
//	    devices (list of: kind, name, total_mib, free_mib),
//	    capabilities (list of strings),
//	    holds(engine_value) -> bool: the node already holds that engine build.
//
//	engine(name, build=None)
//	    An engine build from Potluck's engine store. build None is the
//	    build the profile pins for that engine (its engines field), else
//	    the engine's active build. A build other than the profile's pin is
//	    an error: a profile runs one build of each engine. Fields: name, build, runtime ("program" or
//	    "container"), image (container digest ref, "" for programs),
//	    platforms (sorted list of platform keys with files), and
//	    digest(platform): what a role of the build runs on a node of that
//	    platform, the digest its measurements are kept under ("files:<sha256
//	    of the platform's files>", "image:<digest>" for a container, else
//	    "build:<name>"). Test for it with hasattr(e, "digest"): a scheduler
//	    before it has no such field.
//
//	files.path(rel)
//	    A model file of the catalog, by its relative path. Returns a file
//	    token: put it in args or env (alone or joined with + to a string) and
//	    the agent replaces it with the file's path on the node. .size_bytes
//	    is the file's size in bytes, .size_mib the same rounded up to a MiB,
//	    .rel its path. Every file named this way is listed in the plan's
//	    files. An unknown file is an error.
//
//	files.stat(rel)
//	    The facts of a catalog file without naming it: a frozen struct with
//	    .size_bytes, or None when the catalog has no such file. Same name and
//	    path rules as files.path, but the file does NOT join the plan's
//	    files. At most 1024 calls per run (MaxFileStats). Read when the
//	    script runs, like files.path: a file change on disk does not make a
//	    plan stale; a waiting plan runs again every few seconds anyway.
//
//	mem(device_mib=0, ram_mib=0)
//	    A memory need, in MiB, integers, never negative. mem() + mem() adds.
//
//	probe(engine_value, tool, args=[])
//	    Runs a tool of the engine package on the scheduler machine and
//	    returns its stdout parsed as JSON (dicts keep the document's key
//	    order). Results are cached by (build, tool, args), so probe a model
//	    file's facts freely. Results are frozen.
//
//	role(node, engine, program=None, args=[], env={}, needs=mem(), name="main", serves=False, shm_mib=None, health=None, files=None, ready_timeout_s=None)
//	    One process on one node. node is a node value or a node id/name.
//	    Program engines: program is a file of the engine set for the node's
//	    platform (an error if the set has no files for that platform).
//	    Container engines: leave program out; the node needs the
//	    container_launch capability. args elements and env values are
//	    strings, ints or file tokens. Role names are unique within a plan.
//	    KEY is refused in args (a command line is readable by every user
//	    of the node): pass the key in an env value or as KEYFILE.
//	    shm_mib (container engines only) sizes the container's /dev/shm;
//	    it is carved out of the container's memory limit.
//	    health is the role's own health path (the role is ready when it
//	    answers 2xx there); without it the serving role uses the plan's
//	    health and any other role is ready when its port takes a
//	    connection.
//	    files, when given, is the list of model files this role's launch
//	    gets (files.path values or catalog paths) in place of the plan's
//	    files; files = [] gives the role none, so a node without the model
//	    source can run it. A {file:<rel>} or MODELS in its own args still
//	    needs the model source. None (the default): the plan's files.
//	    ready_timeout_s, when given (1 to 9223372036, the longest wait
//	    the scheduler holds), is this role's own ready
//	    timeout in place of the plan's: the role wins.
//
//	engine_settings(engine_name)
//	    The configuration's settings for that engine (engine_settings:
//	    {<engine>: {<key>: <value>}}) as a frozen dict in key order, empty
//	    when there are none. Values are strings, bools, ints (a whole
//	    number, however it was written) and floats. The core never
//	    interprets them. They change by configuration import only.
//	    Staleness: a change of an engine's settings makes a waiting
//	    request's plan run again when the script read them (and any run
//	    still under way), but it does NOT mark a loaded instance stale and
//	    does NOT reload it; the instance keeps the plan it was launched
//	    with, the same as a kind llama instance after a change of the
//	    defaults settings (scheduler reconfig.go staleProfile compares the
//	    profile only). To apply new settings to a loaded model, unload it
//	    and load it again.
//
//	addr(role_name)
//	    The host:port of another role of the same plan, filled in at launch.
//	    This is how a host finds its workers. The scheduler starts every
//	    role that does not serve first (together, each on its own node),
//	    waits until each is ready, then fills in their addresses and starts
//	    the serving role; so only the serving role may use addr().
//
//	role_key(role_name)
//	    The per-launch key of another role of the same plan ({key:<role>}),
//	    filled in by the scheduler when it sends the serving role's launch.
//	    Only the serving role may use it, and only in an env value (never
//	    in args: a command line is readable by every user of the node), so
//	    a host can call workers that want their own KEY. In a container the
//	    env is visible in docker inspect, as for KEY; on a bare node
//	    (systemd runner) env is visible to systemctl show on the unit and,
//	    briefly, on the systemd-run command line (--setenv).
//
//	PORT KEY KEYFILE MODELS BIND ENGINE_DIR
//	    Placeholders the agent fills in for the role it launches: its port,
//	    the per-launch API key, a file holding that key, the node's models
//	    folder, the address to listen on, and the engine set's folder.
//	    Written by hand they are {port} {key} {keyfile} {models} {bind}
//	    {engine_dir}, {file:<rel>} and {addr:<role>}; any other {word}
//	    placeholder is refused when the role is made.
//
//	plan(roles, api, health="/health", keep="on_demand", ready_timeout_s=600, log_match=[], measure_key=None)
//	    The answer. roles is a list of roles; exactly one has serves=True
//	    (a single role serves by default). api is "chat", "images" or
//	    "audio"; health is the serving role's health path; keep is
//	    "on_demand" or "always"; ready_timeout_s is 1 to 9223372036 (the longest
//	    wait the scheduler holds; the Go load timeout has no bound).
//	    request_defaults and usage (wire.go, package wiremap) are optional:
//	    request_defaults = {"/stream_options/include_usage": True} inserts
//	    reporting keys, from a fixed allowlist and only with True, into
//	    streamed chat requests that lack them (api "chat" only; never a key
//	    the client sent); usage = {"decode_tps": "/timings/predicted_per_second"}
//	    says where a response keeps the request log's figures, as JSON
//	    pointers (a list: the first that gives a number; "a + b": a sum of
//	    token counts), the OpenAI usage object for the fields not named.
//	    log_match and measure_key: see Measurements.
//
//	fail(msg)
//	    Refuse the load with msg as the reason.
//
//	fleet.wait(msg)
//	    Not now, with no node to name: the run ends as naming a node that
//	    takes no new load now does (KindNotNow, Node ""), the request
//	    waits in its queue with msg as the reason, and the script runs
//	    again on newer facts until queue_timeout answers it. Say it for
//	    fleet.place's no_fit and forced_unavailable, as Go queues then;
//	    exceeds_capacity is a fail (no wait helps). Like fleet.place it is
//	    on fleet, not a global: a scheduler without them still loads a
//	    stored script that names them, and hasattr(fleet, "place") tells
//	    a script which one it runs on.
//
//	fleet.measured(key, node, engine_value) -> dict
//	    What the scheduler measured for key on node (a node value, id or
//	    name) with that engine build; {} when nothing was. See
//	    Measurements. A frozen dict; one run sees one snapshot. It is on
//	    fleet, not a global: a scheduler before R5 refuses a configuration
//	    whose script names an unknown global (and a stored one makes it
//	    serve nothing), while hasattr(fleet, "measured") is False there,
//	    so a script that tests it runs on both.
//
// # Measurements
//
// The scheduler keeps one record per (key, node, engine, build) and hands
// it back through fleet.measured(). The key is plan(measure_key=) or, without
// one, "profile:<profile name>"; a script may not choose a key that starts
// with "profile:". The default follows the profile's name: a profile that
// will be renamed (a twin that swaps names with the profile it replaces),
// or two profiles that run the same load, key by what decides the memory. A record is changed when an instance of the plan is
// ready (loads, need, ready_at, one record per role), when the serving
// role's log has been reduced (reduced, reduced_at, reduce_error, lines,
// lines_dropped), when a role is killed for memory (kills: the newest 8,
// each with reason, at and the role's stated need then) and when the
// instance ends (last_peak_mib and peak_mib, the most the node gave up
// during the load and the highest such figure; peak_at). Records survive
// restarts and are dropped after 180 days without a change. Every field is
// always present: numbers 0, times "" (RFC 3339 when set), reduced and
// reduced_end {}.
//
// plan(log_match=[...]) names RE2 patterns (at most 16, 256 bytes each);
// the serving role's log lines that match any of them (at most 4096
// lines, each cut to 1024 bytes) are kept. A plan with log_match must
// define a top-level
//
//	def on_ready(lines, need): ...
//
// (a library's function bound at the top level, on_ready = lib_fn, will
// do). It runs once, when the instance is ready, in its own run of the
// script under the same pins and limits, with the kept lines and the
// serving role's needs. It returns a dict, at most 16 KiB as JSON, which
// becomes reduced; its optional "warnings" (a list of strings, at most 8)
// go to the log and the event history. A failing on_ready keeps the
// previous result and records reduce_error; the instance is ready all the
// same.
//
// A reducer may take a third parameter, info, a frozen dict:
//
//	{"lines_dropped": n, "args": {...}, "prior": {"reduced": {...}, "reduced_end": {...}}}
//
// lines_dropped counts the matching lines it is not given, args is the
// plan's reduce_args (a dict, at most 4 KiB as JSON; {} when none) and
// prior the record as it was. on_ready(lines, need) without it works as
// before.
//
// A plan with log_match may also define a top-level
//
//	def on_end(lines, need, info): ...
//
// for the lines logged after ready (the newest 4096 that match). It runs
// once, when the instance ends (an unload, an exit, a memory kill), under
// the same pins and limits as on_ready, off the path that frees the
// nodes; info's lines_dropped counts the older lines that gave way. Its
// dict becomes reduced_end; on_ready never
// writes it, so a script can keep figures across loads (for example the
// largest of prior and the new lines, so that none goes down by
// itself). Its warnings go where on_ready's go; a failing on_end keeps
// the previous reduced_end and records reduce_end_error. A "floor" object
// of numbers in the dict ({"floor": {"name": n}}) raises the record's
// reduced_end_floor: each name keeps the largest figure any profile ever
// stored there, which nothing lowers. Scripts without
// on_end keep nothing after ready and work as before.
//
// Measurements never change a plan by themselves: the core does not raise
// a stated need. A script reads them and decides (for example the larger
// of its own figure and the measured peak). A waiting request whose plan
// read a record that has changed since is planned again.
//
// # Libraries
//
// An engine package may ship script files under lib/. Load them with
//
//	load("@<engine>//<file>.star", "name", ...)
//
// which reads the file from the build the profile pins for that engine (its
// engines field), else from the engine's active build. Pin the build when
// the script must not change with the active build: the pin decides both
// the library and what engine(<engine>) returns, so the two always come
// from one package. Nothing else can be
// loaded: there is no file, network, clock or randomness access. Libraries
// see the same built-ins (but not fleet or req: pass them in).
//
// # Dialect and limits
//
// Starlark with sets (they keep insertion order), top-level if/for, no
// while loops, no recursion, and no reassignment of top-level names. print
// does nothing. A run is bounded by a step limit and a wall-clock limit
// that includes probes. Every error comes back to Potluck as an *Error with
// the message and the file:line:col where it happened; fail() is kind
// "fail". The same inputs always give the same plan.
//
// # Example: one node, program engine
//
//	def plan(req, fleet):
//	    sd = engine("sdcpp")
//	    model = files.path("models/sdxl.safetensors")
//	    need = mem(device_mib = model.size_mib + 2048, ram_mib = 1024)
//	    nodes = fleet.nodes(can_run = sd, fits = need)
//	    if not nodes:
//	        fail("no node has room for %d MiB" % need.device_mib)
//	    r = role(nodes[0], sd, program = "sd-server",
//	        args = ["--model", model, "--listen-ip", BIND, "--listen-port", PORT],
//	        env = {"API_KEY_FILE": KEYFILE},
//	        needs = need)
//	    return plan([r], api = "images", ready_timeout_s = 300)
//
// # Example: never evict
//
// evict = False keeps nodes where the need fits beside what is loaded, but
// a node that holds one of Potluck's instances is still evicted when the
// role lands on it (one script instance per node); held_by == "" keeps
// only nodes with nothing of ours on them.
//
//	def plan(req, fleet):
//	    sd = engine("sdcpp")
//	    need = mem(device_mib = 6144, ram_mib = 1024)
//	    nodes = [n for n in fleet.nodes(can_run = sd, fits = need, evict = False) if n.held_by == ""]
//	    if not nodes:
//	        fail("no free node has room; not evicting anything")
//	    r = role(nodes[0], sd, program = "sd-server",
//	        args = ["--listen-ip", BIND, "--listen-port", PORT], needs = need)
//	    return plan([r], api = "images")
//
// # Example: one node, container engine
//
//	def plan(req, fleet):
//	    v = engine("vllm")
//	    nodes = fleet.nodes(can_run = v)
//	    if not nodes:
//	        fail("no node can launch containers")
//	    r = role(nodes[0], v,
//	        args = ["--model", MODELS + "/" + req.model, "--host", BIND, "--port", PORT,
//	                "--max-model-len", req.options["ctx"]],
//	        env = {"VLLM_API_KEY": KEY},
//	        needs = mem(device_mib = 20000, ram_mib = 8000), shm_mib = 2048)
//	    return plan([r], api = "chat", keep = "always")
//
// # Example: a host and workers
//
// The host is pinned to one node; every other node that can run the engine
// gets an RPC worker, and the host reaches them through addr().
//
//	def plan(req, fleet):
//	    l = engine("llama")
//	    model = files.path("models/qwen.gguf")
//	    host_node = fleet.node("big")
//	    workers = [n for n in fleet.nodes(can_run = l) if n.id != host_node.id]
//	    roles = []
//	    for i, w in enumerate(workers):
//	        roles.append(role(w, l, program = "rpc-server", name = "w%d" % i,
//	            args = ["--host", BIND, "--port", PORT], needs = mem(device_mib = 4000)))
//	    host = role(host_node, l, program = "server", name = "host", serves = True,
//	        args = ["-m", model, "--host", BIND, "--port", PORT,
//	                "--rpc", ",".join([addr(r.name) for r in roles])],
//	        needs = mem(device_mib = 12000))
//	    return plan([host] + roles, api = "chat")
//
// A library can do the sharing arithmetic, e.g. layers in proportion to each
// node's free memory with integer division and the remainder on the host;
// see split.star in this package's tests.
//
// # For Go callers
//
// Run executes a script against a Host and returns the validated Plan;
// Check parses and resolves one for the profile editor. Wrap the Host with
// CacheProbes once and reuse it so probe results survive across runs.
package script
