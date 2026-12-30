# A kind: script profile that runs one llama.cpp model on ONE named node,
# with llama-server hosting itself there: one role, no RPC workers, no
# split. It is the script twin of a kind: llama profile placed on one node
# (host: node). One copy of this script serves many twins: everything about
# the profile comes from the profile's options (req.options).
#
# The options (all values are strings in req.options; write numbers and
# booleans as the profile's options do):
#
#   model            the model file, as in the llama profile (required)
#   ctx              context per slot, as in the llama profile (required)
#   parallel         slots (default 1)
#   kv_quant         KV cache type, e.g. q8_0 or q4_0 (default: none)
#   flash_attn       true or false (default false)
#   extra_arg_1, extra_arg_2, ...
#                    the llama profile's extra_args, one option per
#                    argument, numbered from 1 without gaps. They reach the
#                    command byte for byte and in this order, after the
#                    managed flags, exactly as the llama profile's do (a
#                    profile option cannot hold a list, so each argument has
#                    its own key).
#   build            OLD WAY, kept for twins made before profile pins:
#                    the build for engine("llama", build=...). Pin the
#                    build in the profile instead (engines: {llama: <build>},
#                    the package's full name: for a package from the
#                    release programs, the 40-character commit of
#                    builds.llama). The pin decides the library this
#                    script loads AND the programs; with this option alone
#                    the library is the active build's. Given with a pin,
#                    it must equal the pin. One of the pin or this
#                    option is required: a twin never follows the active
#                    build silently.
#   node             the node's name or id (required)
#   device_mib       the device memory the role needs, in MiB (required):
#                    copy the Go plan's reserved figure for this placement
#                    as it is with nothing measured (projection, host
#                    buffers, fill reserve). What is measured changes it
#                    as Go's reservation changes (llama.star
#                    learned_needs): see "switch day" in the package README
#   buffers_mib      the projection's model + context + compute buffers on
#                    the node, from the Go plan check (what the
#                    scheduler's self-check compares the load log with).
#                    Without it the twin never plans with the logged
#                    buffers, where Go does once a load disagrees
#   buffers_device_mib
#                    what a logged figure replaces in device_mib: the
#                    projection's device figure less its output buffer;
#                    buffers_mib when left out (they differ only with a
#                    draft model or a JSON-form "self" figure)
#   ram_mib          host RAM the role needs, in MiB. Leave it out unless
#                    the Go plan counts host RAM for this placement: the
#                    twin must count exactly what Go counts
#   ckpt_family, ckpt_cell_mib, ckpt_unknown
#                    the model's context checkpoint as the Go plan check
#                    shows it under host_memory (family, cell_mib,
#                    size_unknown), always written by the twin tool.
#                    Leave them out for a model without checkpoints.
#                    When host memory is counted (CL count_host_memory,
#                    read when the twin plans, or the model's own
#                    --ctx-checkpoints / --cache-ram) the host-memory
#                    term is added to device_mib, which holds none of it,
#                    as Go adds it; with ckpt_unknown true its
#                    checkpoints are the largest the twin's own loads
#                    logged
#   figures_build, figures_digests
#                    the llama build the figures above were copied on and
#                    the digest of its programs per platform
#                    ("<platform>=<digest>,..."), written by twin make
#                    with the pin. A load whose build runs other programs
#                    on the node is refused ("make the twin again"), and
#                    so is a twin without them; a build that differs only
#                    in its library loads
#   figures_for      what the figures were measured for besides the build
#                    (the model file and its size, ctx, parallel, kv_quant,
#                    flash_attn, extra arguments, platform, the node's kind
#                    of memory, the settings in the figures; llama.star
#                    figures_for), written by twin figures. A load with
#                    another of them is refused ("run twin figures").
#                    Left out: not checked
#   ready_timeout_s  how long the load may take before it fails, in
#                    seconds. Leave it out to get the Go path's timeout
#                    (load_timeout_s: 120 s plus twice the model's transfer
#                    time over the node's link_mbs, rounded up to a whole
#                    second; the model's size is every shard's, in bytes,
#                    as Go counts it: model_bytes); set it only to keep a
#                    figure copied before.
#
# Any other option is refused, so a misspelt name never passes unnoticed.
#
# The script never evicts. It refuses the load, with the reason, when the
# node is unknown, cannot run the build, holds another of Potluck's
# instances, or has no room for the need now.
#
# To change a twin, change its options. To change the cluster settings,
# set them in the configuration's engine_settings.llama (one key per name in
# CL below, same type); a key that is not there takes its value from CL.
load("@llama//llama.star", "LOG_MATCH", "REQUEST_DEFAULTS", "USAGE", "atoi", "check_figures", "cluster_settings", "figures_for", "host_memory_raise_mib", "host_memory_term",
     "hosted_args", "hosted_roles", "learned_need", "live_args", "load_log_on_end", "load_log_on_ready", "load_timeout_s",
     "log_placement", "measure_key", "model_bytes", "peaks_in_use", "remote_shares")

# The load log is read at ready (llama.star Part 3). Its figures and the
# node's peaks are kept under measure_key, which a twin and the profile it
# replaces share, and the need follows them as Go's reservation does.
on_ready = load_log_on_ready

# The checkpoint lines logged after ready are read when the instance ends;
# for a checkpoint size the Go code did not know when device_mib was
# copied, the largest one logged is added to the host's need, as the Go
# path adds it to the host node's reservation.
on_end = load_log_on_end

# The cluster settings the llama path reads for a host on a node, as
# Potluck's defaults. engine_settings("llama") overrides them key by key
# (cluster_settings): put the values of the settings of the same name
# (GET /api/config/settings) there rather than editing this table, so every
# twin and every build of the script gets them. cache_ram_mib is the
# prompt cache of a host on the scheduler's machine: the host-memory term
# reads it and, for this host on a node, takes node_host_cache_ram_mib
# instead; it is here because the library reads it (the twin tool copies
# every cluster setting the library reads, tools/twin/cltable).
CL = {
    "cache_ram_mib": 0,
    "node_host_cache_ram_mib": 0,
    "ctx_checkpoints": 32,
    "checkpoint_near_min_step": 2048,
    "ctx_checkpoints_device": 2,
    "host_no_mmap": False,
    "worker_model_dir": False,
    "host_device_first": False,
    "count_host_memory": False,
    "fill_reserve_kib_per_token": 0,
    "device_overhead_mib": 128,
    "host_overhead_mib": 1024,
}

KNOWN = ["model", "ctx", "parallel", "kv_quant", "flash_attn", "build", "node", "ckpt_family", "ckpt_cell_mib", "ckpt_unknown",
         "device_mib", "buffers_mib", "buffers_device_mib", "ram_mib", "ready_timeout_s", "figures_build", "figures_digests", "figures_for"]
EXTRA_ARG = "extra_arg_"

def _int(opts, key, default = None):
    raw = opts.get(key)
    if raw == None:
        if default == None:
            fail("option %s is required" % key)
        return default
    v, ok = atoi(raw)
    if not ok or v < 0:
        fail("option %s must be a whole number of 0 or more, got %r" % (key, raw))
    return v

def _bool(opts, key):
    raw = opts.get(key, "false")
    if raw not in ("true", "false"):
        fail("option %s must be true or false, got %r" % (key, raw))
    return raw == "true"

def _str(opts, key, default = None):
    v = opts.get(key)
    if v == None or v == "":
        if default == None:
            fail("option %s is required" % key)
        return default
    return v

def extra_args(opts):
    """extra_arg_1, extra_arg_2, ... as a list, in their number order."""
    n = 0
    for k in opts:
        if k.startswith(EXTRA_ARG):
            n += 1
    out = []
    for i in range(1, n + 1):
        k = EXTRA_ARG + str(i)
        if k not in opts:
            fail("options extra_arg_1 to extra_arg_%d must all be set (%s is missing)" % (n, k))
        out.append(opts[k])
    return out

def checkpoint_of(opts):
    """The model's checkpoint as the Go plan check shows it (host_memory:
    family, cell_mib, size_unknown); none when ckpt_family is not set."""
    fam = opts.get("ckpt_family", "")
    if fam not in ("", "plain", "recurrent", "windowed"):
        fail("option ckpt_family must be plain, recurrent or windowed, got %r" % fam)
    raw = opts.get("ckpt_cell_mib", "0")
    parts = raw.split(".")
    ok = len(parts) <= 2 and all([p != "" and atoi(p)[1] and atoi(p)[0] >= 0 and p[0] not in "+-" for p in parts])
    if not ok:
        fail("option ckpt_cell_mib must be a number of MiB like 50.25, got %r" % raw)
    return {"family": fam, "cell_mib": float(raw), "unknown": _bool(opts, "ckpt_unknown")}

def check_options(opts):
    for k in opts:
        if k in KNOWN:
            continue
        if k.startswith(EXTRA_ARG):
            _, ok = atoi(k[len(EXTRA_ARG):])
            if ok:
                continue
        fail("unknown option %s" % k)

def plan(req, fleet):
    opts = req.options
    check_options(opts)
    prof = {
        "model": _str(opts, "model"),
        "ctx": _int(opts, "ctx"),
        "parallel": _int(opts, "parallel", 1),
        "kv_quant": _str(opts, "kv_quant", ""),
        "flash_attn": _bool(opts, "flash_attn"),
        "extra_args": extra_args(opts),
    }
    # the profile's engines pin, else the build option; never the active
    # build by accident: a twin must name the build it is compared with
    if "llama" not in req.engines and not opts.get("build"):
        fail("pin the llama build: engines: {llama: <build>} in the profile (or the old build option)")
    e = engine("llama", build = opts.get("build"))
    stated = _int(opts, "device_mib")
    ram = _int(opts, "ram_mib", 0)
    timeout = _int(opts, "ready_timeout_s", -1)  # -1: the Go formula, below
    cl = cluster_settings(CL)

    # The node is named, as a llama profile's force_nodes names it, so it may
    # be a no_auto node; fleet.node reaches those and fleet.nodes() does not.
    # An unknown name stops here with "fleet.node: no node ...".
    n = fleet.node(_str(opts, "node"))
    if n.platform not in e.platforms:
        fail("node %s (platform %s) has no programs in llama build %s" % (n.name, n.platform or "unknown", e.build))
    if n.held_by != "":
        fail("node %s holds %s; not evicting anything" % (n.name, n.held_by))
    check_figures(opts, e, [n.platform])
    pl = {"nodes": [{"id": n.id, "budget_mib": n.free_device_mib}], "host": n.id}
    model = files.path(prof["model"])
    figures_for(opts, prof, cl, model_bytes(model), [n.platform], [n.shared_memory])
    key = measure_key(prof, pl, cl, model_bytes(model), hosted_args(fleet, prof, cl, pl, model)[0])

    # device_mib with nothing measured; what was measured changes it as
    # the Go reservation changes. A scheduler before measurements (R5) has
    # no fleet.measured: there the twin plans from its options alone and
    # passes none of the plan's measurement keywords, so going back to it
    # needs no change of the twin's source.
    measures = hasattr(fleet, "measured")
    m = {}
    if measures:
        m = fleet.measured(key, n, e)
    ck = checkpoint_of(opts)
    buffers = _int(opts, "buffers_mib", 0)
    placement = log_placement([{"node": n.id, "endpoint": "", "buffers_mib": buffers,
                                "device_mib": _int(opts, "buffers_device_mib", buffers)}], n.id)
    # device_mib holds no host-memory term (the tool copies it only while
    # Go counts none): the term counted now, read from cl at plan time, is
    # added here, so turning count_host_memory on later needs no new twin
    counted = stated + host_memory_term(prof, cl, ck, {}, True)["counted_mib"]
    args = {"ckpt": ck, "parallel": prof["parallel"], "placement": placement,
            "live": live_args("host", counted, prof, cl, peaks_in_use(cl))}
    need = mem(device_mib = learned_need(counted + host_memory_raise_mib(prof, cl, ck, m), m, args, peaks_in_use(cl), req.profile), ram_mib = ram)

    # Room now, with nothing evicted: the rule of fleet.nodes(fits = need,
    # evict = False). On shared memory device and host RAM are one pool.
    if n.shared_memory:
        room = need.device_mib + need.ram_mib <= n.free_device_mib
    else:
        room = need.device_mib <= n.free_device_mib and (n.free_ram_mib < 0 or need.ram_mib <= n.free_ram_mib)
    if not room:
        fail("node %s has no room now: needs device %d MiB and RAM %d MiB, has device %d MiB and RAM %d MiB free; not evicting anything" %
             (n.name, need.device_mib, need.ram_mib, n.free_device_mib, n.free_ram_mib))

    if timeout < 0:
        shares, links = remote_shares(prof, pl, {n.id: n.link_mbs})
        timeout = load_timeout_s(model_bytes(model), shares, links)
    roles = hosted_roles(e, fleet, prof, cl, pl, model, n_layer = 0, needs = {n.id: need})
    # The proxy treats the twin's requests as it treats the llama
    # profile's with requests_live_timings off: sent as they came
    # (REQUEST_DEFAULTS is empty), the same figures read. For timings on
    # every event, pass request_defaults = LIVE_TIMINGS instead.
    kw = {}
    if measures:
        kw = {"log_match": LOG_MATCH, "measure_key": key, "reduce_args": args}
    return plan(roles, api = "chat", ready_timeout_s = timeout,
                request_defaults = REQUEST_DEFAULTS, usage = USAGE, **kw)
