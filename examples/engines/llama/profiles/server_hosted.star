# A kind: script profile that runs one llama.cpp model with llama-server on
# the scheduler's machine (fleet.local()) and rpc-server on a FIXED, named
# list of nodes. It is the script twin of a kind: llama profile with
# host: server and force_nodes (with a tensor_split when it has two nodes or
# more), in the order Go launches it. One copy serves many twins:
# everything about the profile comes from its options.
#
# The order is the profile's own, so there is no host choice to make. The
# scheduler's machine holds no layers: the host role needs RAM only, and
# the core judges it by the same budget rule as a kind: llama load hosted
# there (hostbudget.go: what the models hosted there may still take, plus
# this one's maximum, within MemAvailable minus the floor and headroom).
# That rule may unload idle models there first; the script itself never
# evicts on a node.
#
# The options (all values are strings in req.options):
#
#   model, ctx, parallel, kv_quant, flash_attn, extra_arg_1 ...
#                    as in single.star: the llama profile's settings, the
#                    extra_args one option per argument, numbered from 1
#   build            OLD WAY, as in single.star; pin the build in the
#                    profile instead (engines: {llama: <build>})
#   node_1 ... node_N
#                    the rpc-server nodes, names or ids, in launch order
#                    (the profile's force_nodes; N at least 1)
#   weight_1 ... weight_N
#                    the tensor_split weight of each node, same order
#                    (whole numbers, at least one above 0); required with
#                    two nodes or more, refused with one
#   device_mib_1 ... device_mib_N
#                    each node's device need in MiB (required): copy the Go
#                    plan's will_take_mib for that node
#   ram_mib_1 ... ram_mib_N
#                    host RAM per node in MiB, only where the Go plan counts
#                    it (default 0)
#   host_ram_mib     llama-server's RAM on the scheduler's machine in MiB:
#                    copy the Go plan's host_room.this_mib, or 0 when the Go
#                    plan counts none (count_host_memory off and no flags)
#   ready_timeout_s  how long the load may take, in seconds. Leave it out to
#                    get the Go path's timeout (load_timeout_s: 120 s plus
#                    twice the model's transfer time to the nodes over their
#                    link_mbs); set it to keep the profile's load_timeout.
#
# The script refuses the load, with the reason, when the scheduler's
# machine is missing or takes no launches, when a node is unknown or named
# twice, cannot run the build, holds another of Potluck's instances or has
# no room for its need now, and when the options do not describe the
# placement.
load("@llama//llama.star", "atoi", "cluster_settings", "load_timeout_s", "remote_shares", "server_args", "worker_args", "worker_files")

# The cluster settings the llama path reads for a host on the scheduler's
# machine and its workers, as Potluck's defaults. engine_settings("llama")
# overrides them key by key (cluster_settings); the twin tool also fills
# them from GET /api/config/settings. models_dir is the scheduler's models
# folder, which the local launcher expands ({models}).
CL = {
    "models_dir": MODELS,
    "cache_ram_mib": 0,
    "ctx_checkpoints": 32,
    "checkpoint_near_min_step": 2048,
    "ctx_checkpoints_device": 2,
    "host_no_mmap": False,
    "worker_model_dir": False,
    "host_device_first": False,
}

KNOWN = ["model", "ctx", "parallel", "kv_quant", "flash_attn", "build", "host_ram_mib", "ready_timeout_s"]
NUMBERED = ["extra_arg_", "node_", "weight_", "device_mib_", "ram_mib_"]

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
    cl = cluster_settings(CL)
    timeout = _int(opts, "ready_timeout_s", -1)  # -1: the Go formula, below
    host_ram = _int(opts, "host_ram_mib")

    local = fleet.local()
    if local == None:
        fail("this profile hosts on the scheduler's machine, and there is none")
    if local.launches_off:
        fail("this profile hosts on the scheduler's machine: " + local.launches_off)

    names = numbered(opts, "node_")
    n = len(names)
    if n < 1:
        fail("option node_1 is required: the rpc-server nodes, in order")
    if len(numbered(opts, "device_mib_")) != n:
        fail("options device_mib_1 to device_mib_%d: one per node, %d nodes are named" % (n, n))
    ram = numbered(opts, "ram_mib_")
    if len(ram) not in (0, n):
        fail("options ram_mib_1 to ram_mib_%d: one per node or none" % n)
    weights = []
    if n == 1:
        if len(numbered(opts, "weight_")) > 0:
            fail("one node takes the whole model: leave the weights out")
    else:
        if len(numbered(opts, "weight_")) != n:
            fail("options weight_1 to weight_%d: one per node, %d nodes are named" % (n, n))
        weights = [_int(opts, "weight_%d" % (i + 1)) for i in range(n)]
        total = 0
        for w in weights:
            total += w
        if total <= 0:
            fail("the weights add up to 0: at least one node must take a share")

    nodes = []
    workers = []
    links = {}
    for i in range(n):
        nd = fleet.node(names[i])
        if nd.local:
            fail("node_%d is the scheduler's machine, which takes no layers here" % (i + 1))
        for m in nodes:
            if m["id"] == nd.id:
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
        name = "w%d" % (i + 1)
        workers.append(role(nd, e, program = "rpc-server", name = name, args = worker_args(cl), needs = need, files = worker_files(cl)))
        nodes.append({"id": nd.id, "addr": addr(name), "budget_mib": nd.free_device_mib})
        links[nd.id] = nd.link_mbs

    # the model file, named so the plan lists it (as hosted_roles does);
    # the argv names it under MODELS, the scheduler's models folder
    model = files.path(prof["model"])
    pl = {"nodes": nodes, "tensor_split": weights}
    args, env, err = server_args(prof, pl, cl)
    if err:
        fail(err)
    host = role(local, e, program = "llama-server", name = "host", serves = True, args = args, env = env,
                needs = mem(ram_mib = host_ram))
    if timeout < 0:
        shares, speeds = remote_shares(prof, pl, links)
        timeout = load_timeout_s(model.size_mib, shares, speeds)
    return plan([host] + workers, api = "chat", ready_timeout_s = timeout)
