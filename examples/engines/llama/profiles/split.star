# A kind: script profile that splits one llama.cpp model over a FIXED, named
# set of nodes: llama-server hosting on the first, rpc-server on the others,
# the split weights given. It is the script twin of a kind: llama profile
# with force_nodes and tensor_split that a node hosts, in the order Go
# launches it (the host first, its weight moved with it). One copy serves
# many twins: everything about the profile comes from its options.
#
# What it does NOT do: choose the host. A llama profile with an empty host
# word has its host chosen at load time among its forced nodes (Go
# hostauto.go chooseHostAs); that rule needs figures a script cannot see
# yet, so the twin tool refuses such a profile rather than fixing one
# choice. This script runs exactly the order its options name.
#
# The options (all values are strings in req.options):
#
#   model, ctx, parallel, kv_quant, flash_attn, extra_arg_1 ...
#                    as in single.star: the llama profile's settings, the
#                    extra_args one option per argument, numbered from 1
#   build            OLD WAY, as in single.star; pin the build in the
#                    profile instead (engines: {llama: <build>})
#   node_1 ... node_N
#                    the nodes, names or ids, in launch order: node_1 hosts
#                    (llama-server), node_2 ... run rpc-server in that order
#                    (N at least 2; one node is single.star's case)
#   weight_1 ... weight_N
#                    the tensor_split weight of each node, same order (whole
#                    numbers, at least one above 0; only their ratio counts)
#   device_mib_1 ... device_mib_N
#                    each node's device need in MiB (required): copy the Go
#                    plan's will_take_mib for that node
#   ram_mib_1 ... ram_mib_N
#                    host RAM per node in MiB, only where the Go plan counts
#                    it (default 0)
#   n_layer          the model's layer count as Go reads it (the GGUF
#                    block_count), for the device order: llama.cpp puts the
#                    output layer on the host's device only when its share
#                    is above 1/(n_layer+1). 0: no check (the same order as
#                    Go whenever the host's share is above one half)
#   ready_timeout_s  how long the load may take (required): copy the Go load
#                    timeout for this placement
#   figures_build, figures_digests
#                    the build the device needs were copied on, as in
#                    single.star: a load of other programs is refused
#                    ("make the twin again"), and so is a twin without them
#   figures_for      what the device needs were measured for besides the
#                    build, the split included, as in single.star
#
# The host's device is named last (release 0.1.13) only when the host's
# agent advertises host_device_last, as Go's gate does (deviceorder.go
# outputHostOf); the script reads that from the node's capabilities.
#
# The script never evicts. It refuses the load, with the reason, when a
# node is unknown or named twice, cannot run the build, holds another of
# Potluck's instances, has no room for its need now, or (the host) does not
# take host launches; and when the options do not describe a split.
load("@llama//llama.star", "atoi", "check_figures", "figures_for", "hosted_roles", "model_bytes")

# The cluster settings the llama path reads for a host on a node, as
# literals (a script cannot read the scheduler's settings until engine
# settings, step R3, land). The twin tool fills them from GET
# /api/config/settings; the values below are Potluck's defaults.
CL = {
    "node_host_cache_ram_mib": 0,
    "ctx_checkpoints": 32,
    "checkpoint_near_min_step": 2048,
    "ctx_checkpoints_device": 2,
    "host_no_mmap": False,
    "worker_model_dir": False,
    "host_device_first": False,
    # read by figures_for alone, what measured figures hold for
    "count_host_memory": False,
    "fill_reserve_kib_per_token": 0,
    "device_overhead_mib": 128,
    "host_overhead_mib": 1024,
}

KNOWN = ["model", "ctx", "parallel", "kv_quant", "flash_attn", "build", "n_layer", "ready_timeout_s", "figures_build", "figures_digests", "figures_for"]
NUMBERED = ["extra_arg_", "node_", "weight_", "device_mib_", "ram_mib_"]

# agent capabilities (agentproto CapHostLaunch, CapHostDeviceLast)
HOST_LAUNCH = "host_launch"
HOST_DEVICE_LAST = "host_device_last"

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

def numbered(opts, prefix):
    """prefix1, prefix2, ... as a list in number order; a gap is refused."""
    n = 0
    for k in opts:
        if k.startswith(prefix):
            n += 1
    out = []
    for i in range(1, n + 1):
        k = prefix + str(i)
        if k not in opts:
            fail("options %s1 to %s%d must all be set (%s is missing)" % (prefix, prefix, n, k))
        out.append(opts[k])
    return out

def check_options(opts):
    for k in opts:
        if k in KNOWN:
            continue
        ok = False
        for p in NUMBERED:
            if k.startswith(p):
                _, ok = atoi(k[len(p):])
                break
        if not ok:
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
        "extra_args": numbered(opts, "extra_arg_"),
    }
    if "llama" not in req.engines and not opts.get("build"):
        fail("pin the llama build: engines: {llama: <build>} in the profile (or the old build option)")
    e = engine("llama", build = opts.get("build"))
    timeout = _int(opts, "ready_timeout_s")
    n_layer = _int(opts, "n_layer")

    names = numbered(opts, "node_")
    n = len(names)
    if n < 2:
        fail("a split needs node_1 and node_2 at least (one node: use single.star)")
    for key in ["weight_", "device_mib_"]:
        if len(numbered(opts, key)) != n:
            fail("options %s1 to %s%d: one per node, %d nodes are named" % (key, key, n, n))
    ram = numbered(opts, "ram_mib_")
    if len(ram) not in (0, n):
        fail("options ram_mib_1 to ram_mib_%d: one per node or none" % n)
    weights = [_int(opts, "weight_%d" % (i + 1)) for i in range(n)]
    total = 0
    for w in weights:
        total += w
    if total <= 0:
        fail("the weights add up to 0: at least one node must take a share")

    nodes = []
    ids = []
    needs = {}
    for i in range(n):
        nd = fleet.node(names[i])
        if nd.id in ids:
            fail("node %s is named twice (node_%d)" % (nd.name, i + 1))
        if nd.platform not in e.platforms:
            fail("node %s (platform %s) has no programs in llama build %s" % (nd.name, nd.platform or "unknown", e.build))
        if nd.held_by != "":
            fail("node %s holds %s; not evicting anything" % (nd.name, nd.held_by))
        need = mem(device_mib = _int(opts, "device_mib_%d" % (i + 1)), ram_mib = _int(opts, "ram_mib_%d" % (i + 1), 0))
        if nd.shared_memory:
            room = need.device_mib + need.ram_mib <= nd.free_device_mib
        else:
            room = need.device_mib <= nd.free_device_mib and (nd.free_ram_mib < 0 or need.ram_mib <= nd.free_ram_mib)
        if not room:
            fail("node %s has no room now: needs device %d MiB and RAM %d MiB, has device %d MiB and RAM %d MiB free; not evicting anything" %
                 (nd.name, need.device_mib, need.ram_mib, nd.free_device_mib, nd.free_ram_mib))
        ids.append(nd.id)
        needs[nd.id] = need
        nodes.append({"id": nd.id, "budget_mib": nd.free_device_mib})

    platforms = [fleet.node(x).platform for x in names]
    check_figures(opts, e, platforms)
    model = files.path(prof["model"])

    host = fleet.node(names[0])
    if HOST_LAUNCH not in host.capabilities:
        fail("node %s cannot host: its agent does not advertise %s" % (host.name, HOST_LAUNCH))
    # Go names the host's device last only through an agent that can
    # (deviceorder.go:89); without it the old order, the host's device first
    if HOST_DEVICE_LAST not in host.capabilities:
        prof["host_device_first"] = True
    figures_for(opts, prof, CL, model_bytes(model), platforms, [host.shared_memory], weights, n_layer)

    pl = {"nodes": nodes, "tensor_split": weights, "host": ids[0]}
    roles = hosted_roles(e, fleet, prof, CL, pl, model, n_layer = n_layer, needs = needs)
    return plan(roles, api = "chat", ready_timeout_s = timeout)
