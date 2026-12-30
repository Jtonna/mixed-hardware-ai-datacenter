# twin-figures-run: a temporary profile of "twin figures"
#
# (The line above marks the profile as the tool's to remove, whatever version
# of it wrote this script: figures.IsRun. Never change it.)
#
# The script of a short-lived P--figures profile: it measures the memory
# figures of the llama profile P, which runs single.star, group-split.star
# or split.star, and NEVER loads a model. It has no plan(...) call: every
# path ends in fail(), also the good one, whose message is
#
#   figures: {"schema":"potluck-figures/1", ...}
#
# "twin figures P" (package figures) makes the profile from P's options,
# asks for one load, reads that message from the plan check
# (script.error.message) and removes the profile.
#
# The options are P's own, its figures among them (they are not read), and
#
#   figures_node_1 ... figures_node_N
#                    the nodes to measure on, the host first: a node per
#                    part. twin figures names them, so that every run of
#                    this script asks for the same measurement
#
# Two tools of the llama build run on the scheduler's machine: gguf-facts
# reads the model's header, and llama-fit-params projects the load against
# one rpc-server per part (llama.star probe_needs). The rpc-servers run on
# free nodes only and evict nothing; while a node is taken the request waits.
load("@llama//llama.star", "atoi", "cluster_settings", "dev_ckpt_copies", "figures_for", "host_memory_term", "model_bytes", "probe_needs")

# The cluster settings the measurement reads. twin figures writes them: those
# P runs on where P's own table has the key, else the settings in force.
CL = {
    "cache_ram_mib": 2048,
    "node_host_cache_ram_mib": 0,
    "ctx_checkpoints": 32,
    "checkpoint_near_min_step": 2048,
    "ctx_checkpoints_device": 2,
    "host_no_mmap": False,
    "host_device_first": False,
    "count_host_memory": False,
    "fill_reserve_kib_per_token": 0,
    "device_overhead_mib": 128,
    "host_overhead_mib": 1024,
    "host_lazy_resident_mib": 1280,
    "margin_measured_mib": 0,
}

# agent capability (agentproto CapHostDeviceLast)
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

def numbered(opts, prefix):
    """prefix1, prefix2, ... as a list in number order; a gap is refused."""
    n = len([k for k in opts if k.startswith(prefix)])
    out = []
    for i in range(1, n + 1):
        k = prefix + str(i)
        if k not in opts:
            fail("options %s1 to %s%d must all be set (%s is missing)" % (prefix, prefix, n, k))
        out.append(opts[k])
    return out

def _word(s):
    """s in quotes for the JSON answer; only plain names are written."""
    if s.strip("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-+") != "":
        fail("cannot write %r in the answer" % s)
    return '"' + s + '"'

def _numbers(d, keys):
    return ",".join(['"%s":%d' % (k, d[k]) for k in keys])

def plan(req, fleet):
    opts = req.options
    prof = {
        "model": opts.get("model", ""),
        "ctx": _int(opts, "ctx"),
        "parallel": _int(opts, "parallel", 1),
        "kv_quant": opts.get("kv_quant", ""),
        "flash_attn": opts.get("flash_attn", "false") == "true",
        "extra_args": numbered(opts, "extra_arg_"),
    }
    if "llama" not in req.engines:
        fail("pin the llama build: engines: {llama: <build>} in the profile")
    e = engine("llama")
    cl = cluster_settings(CL)
    nodes = [fleet.node(x) for x in numbered(opts, "figures_node_")]
    parts = len(nodes)
    group = "group_platform" in opts
    split = group or "node_1" in opts
    weights, n_layer = [], 0
    if split:
        weights = [_int(opts, "weight_%d" % (i + 1)) for i in range(len(numbered(opts, "weight_")))]
        n_layer = _int(opts, "n_layer")
    if parts == 0 or parts != max(len(weights), 1):
        fail("%d nodes to measure on (figures_node_1 ...) for %d parts" % (parts, max(len(weights), 1)))
    for n in nodes:
        if n.platform not in e.platforms:
            fail("node %s (platform %s) has no programs in llama build %s" % (n.name, n.platform or "unknown", e.build))
    host = nodes[0]

    # as the profile's own script: the platforms its check names, and the
    # host's device last only through an agent that can
    platforms = [n.platform for n in nodes]
    if group:
        platforms = [host.platform, opts["group_platform"]]
    if split and HOST_DEVICE_LAST not in host.capabilities:
        prof["host_device_first"] = True
    holds = figures_for({}, prof, cl, model_bytes(files.path(prof["model"])), platforms, [host.shared_memory], weights, n_layer)

    args = ["--model", "{file:%s}" % prof["model"], "--ctx-per-slot", str(prof["ctx"])]
    if prof["kv_quant"] != "":
        args += ["--kv-quant", prof["kv_quant"]]
    facts = probe(e, "gguf-facts", args)
    c = facts["checkpoint"]
    ck = {"family": c["family"], "cell_mib": c["cell_bytes"] / 1048576, "unknown": c["unknown"]}

    # The counted host memory. single.star adds it itself when it plans, so
    # its figure holds none. A split has no such option: its host's figure
    # holds the term, on the node kind where it is device memory too.
    host_term = 0
    if split:
        t = host_memory_term(prof, cl, ck, {}, True)
        if t["counted"]:
            if not host.shared_memory or ck["unknown"]:
                fail("host memory is counted for this profile (count_host_memory, or its own --ctx-checkpoints or --cache-ram), and a split's figures can hold it only on a host whose device memory is system memory, for a model whose checkpoint size is known")
            host_term = t["counted_mib"]

    pl = {"nodes": [{"id": n.id} for n in nodes], "tensor_split": weights if parts > 1 else [], "host": host.id}
    r = probe_needs(e, fleet, prof, cl, pl, n_layer = n_layer, terms = {
        "host_term_mib": host_term,
        "ckpt_total_mib": dev_ckpt_copies(prof, cl) * max(ck["cell_mib"], 0),
        "dequant_cell_bytes": facts["dequant_cell_bytes"],
    })
    if r == None:
        fail("measuring")
    needs, shares = r
    rows = []
    for i in range(parts):
        rows.append("{%s,%s}" % (
            _numbers(needs[i], ["total_mib", "fill_mib", "host_mib"]),
            _numbers(shares[i], ["model_mib", "context_mib", "compute_mib", "output_mib", "self_mib", "scratch_mib", "dequant_mib", "ckpt_mib", "runtime_mib"]),
        ))
    fail('figures: {"schema":"potluck-figures/1","build":%s,"figures_for":%s,"host_process_mib":%d,"checkpoint":{"family":%s,"cell_bytes":%d,"unknown":%s},"parts":[%s]}' % (
        _word(e.build),
        _word(holds),
        needs[0]["host_process_mib"],
        _word(c["family"]),
        c["cell_bytes"],
        "true" if c["unknown"] else "false",
        ",".join(rows),
    ))
