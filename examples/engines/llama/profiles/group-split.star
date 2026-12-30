# A kind: script profile that splits one llama.cpp model over any free nodes
# of a group: rpc-server on K nodes of one platform, whichever can take a
# part when the model loads, and llama-server on the node the profile names
# or on one more node of the group. The shares and the memory needs belong to slots, not
# to nodes, so the plan is the same whichever nodes are picked. One copy
# serves many profiles: everything about the profile comes from its options,
# and no node is named here.
#
# The options (all values are strings in req.options):
#
#   model, ctx, parallel, kv_quant, flash_attn, extra_arg_1 ...
#                    as in single.star: the llama settings, the extra
#                    arguments one option each, numbered from 1
#   host             the node that runs llama-server (name or id): slot 1
#   host_from_group  true instead of host: slot 1 is any node of the group
#                    too, one whose agent can host
#   group_platform   the platform of the workers' nodes, as their agents
#                    report it (linux-amd64-vulkan, linux-amd64-cuda)
#   group_shared_memory
#                    optional, true or false: only nodes whose device memory
#                    is, or is not, system RAM
#   workers          K, how many workers: slots 2 ... K+1. 0 only with
#                    host_from_group: the whole model on any one node
#   weight_1 ... weight_<K+1>
#                    each slot's share of the layers (whole numbers, at least
#                    one above 0; only their ratio counts)
#   device_mib_1 ... device_mib_<K+1>
#                    each slot's device need in MiB (required). It must hold
#                    everything the part takes there, with the room it needs
#                    to grow: nothing is added to it but observed peaks
#   ram_mib_1 ... ram_mib_<K+1>
#                    host RAM per slot in MiB (default 0)
#   n_layer          the model's layer count (the GGUF block_count), for the
#                    device order, as in split.star
#   ready_timeout_s  optional: how long the load may take; left out, the Go
#                    formula from the model's size, the shares and the links
#   figures_build, figures_digests
#                    the build the device needs hold for, as in single.star:
#                    a load of other programs is refused
#   figures_for      what the device needs were measured for besides the
#                    build, the split included, as in single.star
#
# The llama build is pinned in the profile, engines: {llama: <build>}.
#
# Needs follow observed peaks, always (fill reserve on or off): the peak a
# worker left on ANY listed node of the group raises every slot whose share
# is at least that worker's, so a node that never ran the part is reserved
# what the others needed. The host's slot follows the peaks of hosts: the
# named node's own, or those on any listed node of the group.
# A peak only raises a need, never lowers it. The load log is not read, so
# nothing else is learned.
#
# Which nodes: pick_nodes in the library. A held node is named only when too
# few are free: the scheduler evicts an idle model and waits for a busy one,
# as for an automatic placement. A node without room is never used.
# A node still settling after a stop counts as free: fleet.nodes() does not
# say that it settles. When one is picked, the load waits for it, and the
# scheduler checks the plan on its settled figures before it starts. A node
# settling after a projection pass is not listed, so it is never picked.
load("@llama//llama.star", "REQUEST_DEFAULTS", "USAGE", "atoi", "check_figures", "cluster_settings", "figures_for", "fleet_wait", "hosted_args", "hosted_roles", "learned_need",
     "load_timeout_s", "measure_key", "model_bytes", "pick_nodes", "remote_shares")

# The cluster settings the llama path reads for a host on a node: Potluck's
# defaults, each replaced by the key of the same name in
# engine_settings.llama when it is there (cluster_settings).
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

KNOWN = ["model", "ctx", "parallel", "kv_quant", "flash_attn", "host", "host_from_group", "group_platform", "group_shared_memory", "workers", "n_layer",
         "ready_timeout_s", "figures_build", "figures_digests", "figures_for"]
NUMBERED = ["extra_arg_", "weight_", "device_mib_", "ram_mib_"]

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

def group_hosts(group):
    """The nodes of the group that can host. All of them get the same launch
    line, that of the first by id: a node whose agent names its device
    otherwise, or cannot name it last, is left out while others can."""
    able = [n for n in group if HOST_LAUNCH in n.capabilities and len(n.devices) > 0]
    able = sorted(able, key = lambda n: (HOST_DEVICE_LAST not in n.capabilities, n.id))
    return [
        n
        for n in able
        if n.devices[0].name == able[0].devices[0].name and
           (HOST_DEVICE_LAST in n.capabilities) == (HOST_DEVICE_LAST in able[0].capabilities)
    ]

def slot_needs(fleet, e, key, hosts, group, weights, stated, profile):
    """Each slot's device need: the stated one, raised to the observed peaks
    of that slot's role under key. The host's is read on every node that may
    host; a worker's on every node of the group, from the rows of workers
    whose share was not larger."""
    out = list(stated)
    for n in hosts:
        row = fleet.measured(key, n, e)
        if row.get("role") == "host":
            out[0] = learned_need(out[0], row, peaks = True, reader = profile)
    names = {"w%d" % i: weights[i] for i in range(1, len(weights))}
    for n in group:
        row = fleet.measured(key, n, e)
        ran = names.get(row.get("role"))
        if ran == None:
            continue  # nothing measured there, or a role of another plan
        for i in range(1, len(out)):
            if weights[i] >= ran:
                out[i] = learned_need(out[i], row, peaks = True, reader = profile)
    return out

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
    if "llama" not in req.engines:
        fail("pin the llama build: engines: {llama: <build>} in the profile")
    e = engine("llama")
    cl = cluster_settings(CL)
    n_layer = _int(opts, "n_layer")
    timeout = _int(opts, "ready_timeout_s", -1)  # -1: the Go formula, below
    platform = _str(opts, "group_platform")
    shared = None
    if "group_shared_memory" in opts:
        shared = _bool(opts, "group_shared_memory")

    # the slots: 1 the host, 2 ... K+1 the workers
    k = _int(opts, "workers")
    any_host = _bool(opts, "host_from_group")
    if any_host and "host" in opts:
        fail("give host or host_from_group: true, not both")
    if k < 1 and not any_host:
        fail("option workers must be 1 or more (one named node: use single.star)")
    slots = k + 1
    for key in ["weight_", "device_mib_"]:
        if len(numbered(opts, key)) != slots:
            fail("options %s1 to %s%d: one per slot, the host and %d workers" % (key, key, slots, k))
    if len(numbered(opts, "ram_mib_")) not in (0, slots):
        fail("options ram_mib_1 to ram_mib_%d: one per slot or none" % slots)
    weights = [_int(opts, "weight_%d" % (i + 1)) for i in range(slots)]
    if max(weights) == 0:
        fail("the weights add up to 0: at least one slot must take a share")
    stated = [_int(opts, "device_mib_%d" % (i + 1)) for i in range(slots)]
    ram = [_int(opts, "ram_mib_%d" % (i + 1), 0) for i in range(slots)]

    if platform not in e.platforms:
        fail("group_platform %s has no programs in llama build %s" % (platform, e.build))
    group = [n for n in fleet.nodes(platform = platform) if shared == None or n.shared_memory == shared]
    if any_host:
        hosts = group_hosts(group)
        if len(hosts) == 0:
            fleet_wait(fleet, "no node on platform %s that takes new load now can host" % platform)
        host = hosts[0]  # for the launch line only: any of hosts may be picked
    else:
        # the host is named, so it may be a no_auto node; while it takes no
        # new load the request waits or is refused as for any named node
        host = fleet.node(_str(opts, "host"))
        hosts = [host]
        group = [n for n in group if n.id != host.id]
    if host.platform not in e.platforms:
        fail("node %s (platform %s) has no programs in llama build %s" % (host.name, host.platform or "unknown", e.build))
    if HOST_LAUNCH not in host.capabilities:
        fail("node %s cannot host: its agent does not advertise %s" % (host.name, HOST_LAUNCH))
    check_figures(opts, e, [host.platform, platform])
    # as in split.star: the host's device is named last only through an
    # agent that can
    if HOST_DEVICE_LAST not in host.capabilities:
        prof["host_device_first"] = True

    # The launch does not depend on which nodes are picked, so neither
    # does the key: it is made with the slots' names in place of node ids.
    model = files.path(prof["model"])
    figures_for(opts, prof, cl, model_bytes(model), [host.platform, platform], [n.shared_memory for n in hosts], weights, n_layer)
    pl = {
        "nodes": [{"id": host.id}] + [{"id": "w%d" % i} for i in range(1, slots)],
        "tensor_split": weights if slots > 1 else [],
        "host": host.id,
    }
    key = measure_key(prof, pl, cl, model_bytes(model), hosted_args(fleet, prof, cl, pl, model, n_layer)[0])

    device = slot_needs(fleet, e, key, hosts, group, weights, stated, req.profile)
    needs = [mem(device_mib = device[i], ram_mib = ram[i]) for i in range(slots)]
    if any_host:
        nodes = pick_nodes(fleet, e, needs, platform, shared_memory = shared, first = hosts)
    else:
        nodes = [host] + pick_nodes(fleet, e, needs[1:], platform, shared_memory = shared, exclude = [host])

    pl["nodes"], pl["host"] = [{"id": n.id} for n in nodes], nodes[0].id
    if timeout < 0:
        shares, links = remote_shares(prof, pl, {n.id: n.link_mbs for n in nodes})
        timeout = load_timeout_s(model_bytes(model), shares, links)
    roles = hosted_roles(e, fleet, prof, cl, pl, model, n_layer = n_layer, needs = {nodes[i].id: needs[i] for i in range(slots)})
    return plan(roles, api = "chat", ready_timeout_s = timeout, request_defaults = REQUEST_DEFAULTS, usage = USAGE, measure_key = key)
