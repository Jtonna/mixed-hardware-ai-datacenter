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
#                    copy the Go plan's figure for this placement
#   ram_mib          host RAM the role needs, in MiB. Leave it out unless
#                    the Go plan counts host RAM for this placement: the
#                    twin must count exactly what Go counts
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
load("@llama//llama.star", "REQUEST_DEFAULTS", "USAGE", "atoi", "cluster_settings", "hosted_roles", "load_timeout_s", "model_bytes", "remote_shares")

# The cluster settings the llama path reads for a host on a node, as
# Potluck's defaults. engine_settings("llama") overrides them key by key
# (cluster_settings): put the values of the settings of the same name
# (GET /api/config/settings) there rather than editing this table, so every
# twin and every build of the script gets them.
CL = {
    "node_host_cache_ram_mib": 0,
    "ctx_checkpoints": 32,
    "checkpoint_near_min_step": 2048,
    "ctx_checkpoints_device": 2,
    "host_no_mmap": False,
    "worker_model_dir": False,
    "host_device_first": False,
}

KNOWN = ["model", "ctx", "parallel", "kv_quant", "flash_attn", "build", "node",
         "device_mib", "ram_mib", "ready_timeout_s"]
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
    need = mem(device_mib = _int(opts, "device_mib"), ram_mib = _int(opts, "ram_mib", 0))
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

    # Room now, with nothing evicted: the rule of fleet.nodes(fits = need,
    # evict = False). On shared memory device and host RAM are one pool.
    if n.shared_memory:
        room = need.device_mib + need.ram_mib <= n.free_device_mib
    else:
        room = need.device_mib <= n.free_device_mib and (n.free_ram_mib < 0 or need.ram_mib <= n.free_ram_mib)
    if not room:
        fail("node %s has no room now: needs device %d MiB and RAM %d MiB, has device %d MiB and RAM %d MiB free; not evicting anything" %
             (n.name, need.device_mib, need.ram_mib, n.free_device_mib, n.free_ram_mib))

    pl = {"nodes": [{"id": n.id, "budget_mib": n.free_device_mib}], "host": n.id}
    model = files.path(prof["model"])
    if timeout < 0:
        shares, links = remote_shares(prof, pl, {n.id: n.link_mbs})
        timeout = load_timeout_s(model_bytes(model), shares, links)
    roles = hosted_roles(e, fleet, prof, cl, pl, model, n_layer = 0, needs = {n.id: need})
    # The proxy treats the twin's requests as it treats the llama
    # profile's with requests_live_timings off: sent as they came
    # (REQUEST_DEFAULTS is empty), the same figures read. For timings on
    # every event, pass request_defaults = LIVE_TIMINGS instead.
    return plan(roles, api = "chat", ready_timeout_s = timeout,
                request_defaults = REQUEST_DEFAULTS, usage = USAGE)
