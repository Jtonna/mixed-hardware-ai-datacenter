# llama.star: Potluck's llama.cpp launch logic as a profile script library.
#
# Ships in a llama engine package as lib/llama.star and is loaded with
#
#     load("@llama//llama.star", "hosted_roles", "host_launch_args", ...)
#
# It is a line-by-line port of internal/engine/llama (args.go, split.go,
# project.go), internal/llamaflags and internal/modelpath, plus the part of a
# host launch the scheduler (scheduler/hostnode.go hostSpec,
# deviceorder.go outputHostOf) and the agent (agent/launch/manager.go host
# and worker launches, hostDevices) add. The tests beside this folder
# (examples/engines/llama/*_test.go) check it against that Go code.
#
# Inputs are plain dicts:
#
#   prof  the llama profile: model, ctx, parallel, kv_quant, flash_attn,
#         extra_args (list), tensor_split (list of ints), host_device_first,
#         kind ("llama", the default)
#   cl    the cluster settings the llama path reads: server_bin, models_dir,
#         local_device, cache_ram_mib, ctx_checkpoints,
#         checkpoint_near_min_step, ctx_checkpoints_device, host_device_first,
#         host_no_mmap, node_host_cache_ram_mib, worker_model_dir
#   pl    a placement: nodes (list of dicts id, addr, local, budget_mib,
#         split_mib; device order, host first), tensor_split (list of ints),
#         host (node id or ""), host_device_first, host_reserve_mib
#
# Functions that can fail return (value, error) with error "" on success;
# hosted_roles calls fail() with the error.
#
# cluster_settings(defaults) is cl for a script: engine_settings("llama")
# over the script's own table, key by key. remote_shares, model_bytes and
# load_timeout_s port the Go load timeout (instance/timeout.go, with the
# model's size from scheduler/deps.go) for a ready_timeout_s; shard_names
# ports gguf.ShardPaths, the naming rule of a model stored as several files.
#
# The file has two parts. Part 1 is what a script can use today:
# hosted_roles (a host and its RPC workers on nodes), placement_from_fleet,
# and what they call (the split, the profile's arguments, the flag
# helpers), and REQUEST_DEFAULTS, LIVE_TIMINGS and USAGE for plan(). Part 2 holds the rest of the Go code's ports (llama on the
# scheduler's own machine, memory projections), which no script role can
# use yet; it is kept, and tested, for the next steps.

LOG_VERBOSITY = 4
SPLIT_STEPS = 32

CTX_CHECKPOINTS = "--ctx-checkpoints"
CACHE_RAM = "--cache-ram"
CHECKPOINT_NEAR_MIN_STEP = "--checkpoint-near-min-step"
CTX_CHECKPOINTS_DEVICE = "--ctx-checkpoints-device"
MAX_CTX_CHECKPOINTS = 1024

RPC_FILE_LOAD_ENV = "LLAMA_RPC_FILE_LOAD"

_SPELLINGS = {
    "-ctxcp": CTX_CHECKPOINTS,
    "--ctx-checkpoints": CTX_CHECKPOINTS,
    "--swa-checkpoints": CTX_CHECKPOINTS,
    "-cram": CACHE_RAM,
    "--cache-ram": CACHE_RAM,
}

_DIGITS = "0123456789"
_INT64_MAX = 9223372036854775807

# ======================================================================
# Part 1: a host and its RPC workers on nodes. This is what a script uses
# today: hosted_roles and everything it calls.
# ======================================================================

# ---- a host and its RPC workers on nodes (a host launch, phase 6) ----

def host_device_last(prof, cl, pl, n_layer):
    """Whether the host's own device is named last (deviceorder.go
    outputHostOf with an agent that can): wanted, a split, and the host's
    share above 1/(n_layer+1). n_layer None: the layer count could not be
    read (the old order is kept); 0: not known, no share check."""
    nodes = pl["nodes"]
    if _opt(prof, "kind", "llama") != "llama" or len(nodes) < 2:
        return False
    if not want_host_device_last(prof, _opt(cl, "host_device_first", False)):
        return False
    fr = split_fractions(prof, pl)
    if fr[0] <= 0:
        return False
    if n_layer == None:
        return False
    if n_layer <= 0:
        return True
    return fr[0] > 1 / (n_layer + 1)

def host_devices(own, workers, split, last):
    """agent hostDevices: (--device list, --tensor-split values, error)."""
    if len(split) != workers + 1:
        return (None, None, "tensor_split needs %d entries (host first), got %d" % (workers + 1, len(split)))
    rpc = ["RPC" + str(i) for i in range(workers)]
    if not last:
        return ([own] + rpc, split, "")
    return (rpc + [own], split[1:] + [split[0]], "")

def worker_args(cl):
    """An rpc-server worker on a node: the agent's worker launch."""
    args = ["--host", BIND, "--port", PORT]
    if _opt(cl, "worker_model_dir", False):
        args += ["--model-dir", MODELS]
    return args

def worker_files(cl):
    """The model files an rpc-server worker's launch gets: the plan's files
    (None) only with worker_model_dir, as the Go path sends the worker the
    model dir only then (pool workers.go WorkerSpec.ModelDir, and the agent
    wants the model source only for such a worker); else none, so a node
    without the model source can be a worker."""
    if _opt(cl, "worker_model_dir", False):
        return None
    return []

def host_args(prof, cl, pl, model, own_device, worker_addrs, n_layer = 0):
    """(args, env, error) of llama-server hosting on pl's first node, its
    workers at worker_addrs (pl's other nodes, in order)."""
    parallel = max(_opt(prof, "parallel", 0), 1)
    args = ["--host", BIND, "--port", PORT, "-m", model,
            "-c", str(_opt(prof, "ctx", 0) * parallel), "--parallel", str(parallel)]
    if len(worker_addrs) > 0:
        fr = split_fractions(prof, pl)
        split = [fmt_float(f) for f in fr]
        if own_device == "":
            return (None, None, "no device of this node is known, so the host cannot name its own device first")
        devs, ts, err = host_devices(own_device, len(worker_addrs), split, host_device_last(prof, cl, pl, n_layer))
        if err:
            return (None, None, err)
        args += ["--rpc", ",".join(worker_addrs), "--device", ",".join(devs), "--tensor-split", ",".join(ts)]
    args += ["--api-key-file", KEYFILE]
    args += host_launch_args(prof, cl)
    mode = "0"
    if _opt(cl, "worker_model_dir", False):
        mode = "required"
    return (args, {RPC_FILE_LOAD_ENV: mode}, "")

def hosted_roles(eng, fleet, prof, cl, pl, model, n_layer = 0, needs = {}, server = "llama-server", worker = "rpc-server"):
    """The roles of prof placed on pl with its host on pl's first node: the
    host (serves) and one rpc-server worker per other node, named w1, w2,
    ... in placement order. model is files.path(prof["model"]). needs maps
    a node id to its mem(); a node without one gets mem(). The workers get
    no model file unless worker_model_dir (worker_files)."""
    nodes = pl["nodes"]
    if len(nodes) == 0:
        fail("instance: placement has no nodes")
    roles = []
    for i in range(1, len(nodes)):
        n = nodes[i]
        roles.append(role(fleet.node(n["id"]), eng, program = worker, name = "w%d" % i,
                          args = worker_args(cl), needs = needs.get(n["id"], mem()),
                          files = worker_files(cl)))
    args, env = hosted_args(fleet, prof, cl, pl, model, n_layer)
    host = role(fleet.node(nodes[0]["id"]), eng, program = server, name = "host", serves = True, args = args, env = env,
                needs = needs.get(nodes[0]["id"], mem()))
    return [host] + roles

def hosted_args(fleet, prof, cl, pl, model, n_layer = 0):
    """(args, env) of the host role hosted_roles makes: llama-server on
    pl's first node, the workers w1, w2, ... by their addr()."""
    nodes = pl["nodes"]
    if len(nodes) == 0:
        fail("instance: placement has no nodes")
    addrs = [addr("w%d" % i) for i in range(1, len(nodes))]
    hn = fleet.node(nodes[0]["id"])
    own = ""
    if len(hn.devices) > 0:
        own = hn.devices[0].name
    args, env, err = host_args(prof, cl, pl, model, own, addrs, n_layer)
    if err:
        fail(err)
    return args, env

# The cluster settings the Go path refuses below zero (config validateDefaults:
# "defaults: <key>: must not be negative"); 0 is allowed for each. The bools
# have no rule beyond their type.
NOT_NEGATIVE = ["cache_ram_mib", "node_host_cache_ram_mib", "ctx_checkpoints", "checkpoint_near_min_step", "ctx_checkpoints_device",
                "fill_reserve_kib_per_token", "device_overhead_mib", "host_overhead_mib"]

# The upper bounds of validateDefaults ("defaults: <key>: must be at most
# <n>, got <v>").
_AT_MOST = {"fill_reserve_kib_per_token": 1024, "host_overhead_mib": 16384}

def cluster_settings(defaults):
    """The cluster settings a script uses: for each key of defaults (the
    script's own table, CL), the value of engine_settings("llama") when it
    has the key, else the default. A value of the wrong type fails (a bool
    for a bool, a whole number for an int, a string for a string), and so
    does a value the Go settings refuse (a negative value of a key in
    NOT_NEGATIVE: --cache-ram -1 would mean no limit; one above its bound
    in _AT_MOST). Keys of
    engine_settings("llama") that defaults lacks are left alone: other
    scripts may use them."""
    es = engine_settings("llama")
    out = {}
    for k, d in defaults.items():
        if k not in es:
            out[k] = d
            continue
        v = es[k]
        if type(v) != type(d):
            fail("engine_settings llama %s: want a %s like the script's default (%r), got %s %r" % (k, type(d), d, type(v), v))
        if k in NOT_NEGATIVE and v < 0:
            fail("engine_settings llama %s: must not be negative, got %d" % (k, v))
        if k in _AT_MOST and v > _AT_MOST[k]:
            fail("engine_settings llama %s: must be at most %d, got %d" % (k, _AT_MOST[k], v))
        out[k] = v
    return out

BASE_LOAD_TIMEOUT_S = 120

def remote_shares(prof, pl, link_mbs):
    """RemoteShares (instance/timeout.go): the split fraction and link speed
    of every node of pl that is not the scheduler's own (local), in
    placement order, as two lists. link_mbs maps a node id to its link
    speed in MB/s (fleet.node(id).link_mbs; a missing id is 0, unknown)."""
    fr = split_fractions(prof, pl)
    shares = []
    links = []
    if fr == None:
        return shares, links
    nodes = pl["nodes"]
    for i in range(len(nodes)):
        n = nodes[i]
        if n.get("local", False):
            continue
        shares.append(fr[i])
        links.append(link_mbs.get(n["id"], 0))
    return shares, links

def _digits(s):
    """s is made of ASCII digits only (RE2's \\d), and is not empty."""
    if s == "":
        return False
    for c in s.elems():
        if c < "0" or c > "9":
            return False
    return True

def _pad5(n):
    s = str(n)
    return "0" * (5 - len(s)) + s

def shard_names(rel):
    """gguf.ShardPaths on a catalog path: every file of the model rel names.
    A file named <base>-<5 digits>-of-<5 digits>.gguf is shard i of a model
    of that many files (1 to 999), whatever its own index: all of them are
    returned, <base>-00001-of-<count>.gguf to the last, the count spelt as
    in rel. Any other name (a line break in <base> too: Go's . does not
    match one), or a count outside 1 to 999, is the file alone."""
    i = rel.rfind("/")
    d, name = rel[:i + 1], rel[i + 1:]
    tail = len("-00000-of-00000.gguf")
    if len(name) < tail or not name.endswith(".gguf"):
        return [rel]
    base, t = name[:len(name) - tail], name[len(name) - tail:]
    idx, count = t[1:6], t[10:15]
    if t[0] != "-" or t[6:10] != "-of-" or not _digits(idx) or not _digits(count) or "\n" in base:
        return [rel]
    n = int(count)
    if n < 1 or n > 999:
        return [rel]
    return [d + base + "-" + _pad5(k) + "-of-" + count + ".gguf" for k in range(1, n + 1)]

def model_bytes(model):
    """The model's size in bytes as the Go path counts it for the load
    timeout (scheduler/deps.go compute, FileBytes): the sum over every file
    of shard_names(model.rel) that the catalog has (files.stat; a missing
    one adds nothing), and never less than the named file itself
    (model.size_bytes, model from files.path). The other shards are only
    stat'ed: they do not join the plan's files."""
    total = 0
    for rel in shard_names(model.rel):
        st = files.stat(rel)
        if st != None:
            total += st.size_bytes
    return max(total, model.size_bytes)

def load_timeout_s(file_bytes, shares, link_mbs):
    """LoadTimeoutFor (instance/timeout.go) in whole seconds, rounded up:
    120 s + 2 x the sum over the nodes of file bytes x share / link bytes
    per second. file_bytes is the model's size in bytes (model_bytes);
    shares and link_mbs are the lists remote_shares returns (MB = 10^6
    bytes). A node whose link speed is unknown (0) or whose share is 0
    adds nothing. Rounding up keeps it no shorter than Go's timeout."""
    if len(shares) != len(link_mbs):
        fail("load_timeout_s: %d shares but %d link speeds" % (len(shares), len(link_mbs)))
    file_bytes = float(file_bytes)
    secs = 0.0
    for i in range(len(shares)):
        f = float(shares[i])
        l = float(link_mbs[i])
        if l <= 0 or f <= 0:
            continue
        secs += file_bytes * f / (l * 1e6)
    ns = BASE_LOAD_TIMEOUT_S * 1000000000 + int(2 * secs * 1e9)
    return (ns + 999999999) // 1000000000

def placement_from_fleet(fleet, eng, count, host_reserve_mib = 0):
    """A simple placement for a profile script that chooses its own nodes:
    the first count nodes that can run eng, in the placer's order, weighed
    by their free device memory with ours evicted, host first. This is NOT
    the scheduler's placer (no fit search, no tiers, no steady split)."""
    nodes = fleet.nodes(can_run = eng)
    if len(nodes) < count:
        fail("need %d nodes that can run %s, have %d" % (count, eng.name, len(nodes)))
    chosen = nodes[:count]
    return {
        "nodes": [{"id": n.id, "budget_mib": n.free_device_mib_if_evicted} for n in chosen],
        "host": chosen[0].id,
        "host_reserve_mib": host_reserve_mib,
    }

# ---- the split (args.go splitWeights, QuantizeSplit; split.go) ----
#
# How a model is split over the placement's nodes. split_weights takes the
# first of these that is set, in this order:
#
#   1. the placement's tensor_split (pl["tensor_split"]);
#   2. the profile's tensor_split (prof["tensor_split"]): this is the one
#      to set by hand, for example [2, 1, 1] gives the first node half;
#   3. the steady split: when every node has a split_mib above 0, the
#      nodes are weighed by it;
#   4. free memory: every node weighed by its budget_mib (at least 1).
#
# Weights are in placement order, the host first, one per node; only their
# ratio counts. In 3 and 4 the host's weight is first reduced by the
# placement's host_reserve_mib (it keeps room for the server's own buffers),
# then the weights are rounded by quantize_split. Weights set by hand (1
# and 2) are used as they are. A list of the wrong length, a negative
# value, or no positive value refuses the load.

def quantize_split(w):
    """QuantizeSplit: w rounded to 32 steps (SPLIT_STEPS) in the same ratio,
    the steps left after rounding down going to the largest remainders
    first; every node gets at least one step, taken from the largest. w is
    returned unchanged with fewer than 2 or more than 32 values, or no
    positive one."""
    n = len(w)
    if n < 2 or n > SPLIT_STEPS:
        return w
    total = 0
    for v in w:
        total += max(v, 0)
    if total <= 0:
        return w
    out = [0] * n
    rem = [0] * n
    given = 0
    for i in range(n):
        num = max(w[i], 0) * SPLIT_STEPS
        out[i], rem[i] = num // total, num % total
        given += num // total
    for _ in range(SPLIT_STEPS - given):
        best = 0
        for i in range(n):
            if rem[i] > rem[best]:
                best = i
        out[best] += 1
        rem[best] = -1
    for i in range(n):
        if out[i] == 0:
            big = 0
            for j in range(n):
                if out[j] > out[big]:
                    big = j
            out[big] -= 1
            out[i] = 1
    return out

def _host_reserved(pl, w):
    nodes = pl["nodes"]
    res = _opt(pl, "host_reserve_mib", 0)
    host = _opt(pl, "host", "")
    if res > 0 and host != "" and len(nodes) > 1 and nodes[0]["id"] == host:
        w[0] = max(w[0] - res, 1)

def _steady_split(pl):
    for node in pl["nodes"]:
        if _opt(node, "split_mib", 0) <= 0:
            return False
    return len(pl["nodes"]) > 1

def split_weights(prof, pl):
    """splitWeights: (weights in placement order, error), chosen in the
    order of the section comment above."""
    nodes = pl["nodes"]
    n = len(nodes)
    if n == 1:
        return ([1], "")
    pts = _opt(pl, "tensor_split", [])
    fts = _opt(prof, "tensor_split", [])
    if len(pts) > 0:
        w = list(pts)
    elif len(fts) > 0:
        w = list(fts)
    elif _steady_split(pl):
        w = [node["split_mib"] for node in nodes]
        _host_reserved(pl, w)
        w = quantize_split(w)
    else:
        w = [max(_opt(node, "budget_mib", 0), 1) for node in nodes]
        _host_reserved(pl, w)
        w = quantize_split(w)
    if len(w) != n:
        return (None, "instance: tensor split has %d values for %d nodes" % (len(w), n))
    total = 0
    for v in w:
        if v < 0:
            return (None, "instance: tensor split has a negative value")
        total += v
    if total <= 0:
        return (None, "instance: tensor split has no positive value")
    return (list(w), "")

def split_fractions(prof, pl):
    """SplitFractions: every node's share, placement order; even when the weights are unusable."""
    n = len(pl["nodes"])
    if n == 0:
        return None
    w, err = split_weights(prof, pl)
    if err:
        w = [1] * n
    total = 0
    for v in w:
        total += v
    return [w[i] / total for i in range(n)]

# ---- the profile's part of a command line (args.go) ----

def want_host_device_last(prof, setting_first):
    """WantHostDeviceLast: whether the host's device should go last, as
    neither the cluster setting (setting_first) nor the profile puts it
    first."""
    return not setting_first and not _opt(prof, "host_device_first", False)

def checkpoint_args(cl, prof):
    """CheckpointArgs: --checkpoint-near-min-step and
    --ctx-checkpoints-device from the cluster settings, each unless the
    profile's extra_args set it."""
    extra = _opt(prof, "extra_args", [])
    args = []
    near = _opt(cl, "checkpoint_near_min_step", 0)
    dev = _opt(cl, "ctx_checkpoints_device", 0)
    if near > 0 and CHECKPOINT_NEAR_MIN_STEP not in extra:
        args += [CHECKPOINT_NEAR_MIN_STEP, str(near)]
    if dev > 0 and CTX_CHECKPOINTS_DEVICE not in extra:
        args += [CTX_CHECKPOINTS_DEVICE, str(dev)]
    return args

def host_memory_args(cache_ram_mib, ctx_checkpoints):
    """HostMemoryArgs: --cache-ram and --ctx-checkpoints with these values."""
    return [CACHE_RAM, str(cache_ram_mib), CTX_CHECKPOINTS, str(ctx_checkpoints)]

def _profile_host_memory(prof, cache_ram_mib, ctx_checkpoints):
    h = parse_host_memory(_opt(prof, "extra_args", []))
    if h["has_cache"]:
        cache_ram_mib = h["cache"]
    if h["has_ctx"]:
        ctx_checkpoints = h["ctx"]
    return (cache_ram_mib, ctx_checkpoints)

def _profile_head(cache_ram_mib, ctx_checkpoints):
    return ["--jinja"] + host_memory_args(cache_ram_mib, ctx_checkpoints) + ["-lv", str(LOG_VERBOSITY)]

def _profile_tail(prof):
    args = []
    kv = _opt(prof, "kv_quant", "")
    if kv != "" and kv != "f16":
        args += ["-ctk", kv, "-ctv", kv]
    if _opt(prof, "flash_attn", False):
        args += ["--flash-attn", "on"]
    return args + strip_host_memory(_opt(prof, "extra_args", []))

def host_launch_args(prof, cl):
    """HostLaunchArgs: the engine's part of a host launch on a node."""
    cache, ck = _profile_host_memory(prof, _opt(cl, "node_host_cache_ram_mib", 0), _opt(cl, "ctx_checkpoints", 0))
    args = ["--n-gpu-layers", "999", "--fit", "off"] + _profile_head(cache, ck)
    args += checkpoint_args(cl, prof)
    if _opt(cl, "host_no_mmap", False):
        args.append("--no-mmap")
    return args + _profile_tail(prof)

# ---- llamaflags ----

def _flag_of(arg):
    name, sep, _ = arg.partition("=")
    if name.startswith("--"):
        name = name.replace("_", "-")
    return (_SPELLINGS.get(name, ""), sep != "")

def parse_host_memory(args):
    """llamaflags.Parse without the problem texts: the profile's own
    --ctx-checkpoints and --cache-ram."""
    h = {"ctx": 0, "has_ctx": False, "cache": 0, "has_cache": False}
    seen = {}
    skip = False
    for i in range(len(args)):
        if skip:
            skip = False
            continue
        a = args[i]
        if not a.startswith("-"):
            continue
        flag, eq = _flag_of(a)
        if flag == "":
            continue
        if eq:
            continue
        if i + 1 >= len(args):
            continue
        raw = args[i + 1]
        skip = True
        if flag in seen:
            if flag == CTX_CHECKPOINTS:
                h["ctx"], h["has_ctx"] = 0, False
            else:
                h["cache"], h["has_cache"] = 0, False
            continue
        seen[flag] = a
        v, ok = atoi(raw)
        if not ok or v < 0:
            continue
        if flag == CTX_CHECKPOINTS and v > MAX_CTX_CHECKPOINTS:
            continue
        if flag == CTX_CHECKPOINTS:
            h["ctx"], h["has_ctx"] = v, True
        else:
            h["cache"], h["has_cache"] = v, True
    return h

def strip_host_memory(args):
    """llamaflags.Strip: args without --ctx-checkpoints and --cache-ram (any spelling) and their values."""
    out = []
    skip = False
    for i in range(len(args)):
        if skip:
            skip = False
            continue
        a = args[i]
        if a.startswith("-"):
            flag, eq = _flag_of(a)
            if flag != "":
                if not eq and i + 1 < len(args):
                    _, ok = atoi(args[i + 1])
                    if ok or not args[i + 1].startswith("-"):
                        skip = True
                continue
        out.append(a)
    return out

# ---- small helpers ----

def atoi(s):
    """strconv.Atoi on a 64-bit platform: (value, True) or (0, False)."""
    if s == "":
        return (0, False)
    neg = False
    body = s
    if s[0] == "+" or s[0] == "-":
        neg = s[0] == "-"
        body = s[1:]
    if body == "":
        return (0, False)
    v = 0
    for c in body.elems():
        d = _DIGITS.find(c)
        if d < 0:
            return (0, False)
        v = v * 10 + d
    if neg:
        if v > _INT64_MAX + 1:
            return (0, False)
        return (-v, True)
    if v > _INT64_MAX:
        return (0, False)
    return (v, True)

def _opt(d, k, default):
    v = d.get(k)
    if v == None:
        return default
    return v

def fmt_float(f):
    """strconv.FormatFloat(f, 'f', -1, 64) for a finite float."""
    s = str(float(f))
    if "e" in s:
        mant, _, ex = s.partition("e")
        neg = mant.startswith("-")
        if neg:
            mant = mant[1:]
        e, _ = atoi(ex)
        whole, _, frac = mant.partition(".")
        digits = whole + frac
        point = len(whole) + e  # digits before the point
        if point <= 0:
            out = "0." + "0" * (-point) + digits
        elif point >= len(digits):
            out = digits + "0" * (point - len(digits))
        else:
            out = digits[:point] + "." + digits[point:]
        if "." in out:
            out = out.rstrip("0").rstrip(".")
        if neg:
            out = "-" + out
        return out
    if s.endswith(".0"):
        s = s[:-2]
    if s == "-0":
        s = "0"
    return s

# ---- the proxy: request defaults and usage (proxy/extract.go, forward.go) ----

# REQUEST_DEFAULTS is plan(request_defaults=) for a llama twin: nothing.
# A kind: llama profile's requests reach llama-server as sent while the
# cluster setting requests_live_timings is off (the default), and a twin's
# must be the same bytes; a script plan's request_defaults apply whatever
# that setting says (it is a kind: llama setting), so the library inserts
# nothing.
REQUEST_DEFAULTS = {}

# LIVE_TIMINGS is for a profile that wants llama-server's timings on every
# streamed event (a running request then shows tokens in and the prefill
# rate): plan(request_defaults = LIVE_TIMINGS) inserts the key into a
# streamed chat or completion request that lacks it, in the same bytes as
# the built-in rewrite of requests_live_timings (proxy AddTimingsPerToken),
# benchmark requests included, whatever that setting says. The client then
# sees a "timings" object on each event.
LIVE_TIMINGS = {"/timings_per_token": True}

# USAGE is plan(usage=) for llama-server: where the built-in reader
# (proxy extractUsage and extractTimings) finds each request-log figure.
# Prompt tokens are the whole prompt, reused ones included: usage's
# prompt_tokens, else timings' prompt_n (the tokens read) plus cache_n (the
# reused ones). One difference, on a shape llama-server never sends: an
# answer whose usage object has no prompt_tokens and no input_tokens but
# whose timings have cache_n > 0 reads prompt_n alone built in, and
# prompt_n + cache_n here.
USAGE = {
    "tokens_in": ["/usage/prompt_tokens", "/usage/input_tokens", "/timings/prompt_n + /timings/cache_n"],
    "tokens_out": ["/usage/completion_tokens", "/usage/output_tokens", "/timings/predicted_n"],
    "tokens_reused": ["/timings/cache_n"],
    "decode_tps": ["/timings/predicted_per_second"],
    "prefill_tps": ["/timings/prompt_per_second"],
    "prefill_ms": ["/timings/prompt_ms"],
    "decode_ms": ["/timings/predicted_ms"],
}

# ======================================================================
# Part 2: not used by hosted_roles. llama-server on the scheduler's own
# machine (BuildArgs) and memory projections (llama-fit-params). No script
# role runs there today; these are tested ports of the Go code, kept for
# the next steps of moving the llama logic into this library.
# ======================================================================

FIT_PRINT_ARGS = ["--fit-print", "json"]

# llamaflags serverOnly: flag -> takes a value
_SERVER_ONLY = {
    "--jinja": False, "--no-jinja": False,
    "-lv": True, "--verbosity": True, "--log-verbosity": True,
    "-ctxcp": True, "--ctx-checkpoints": True, "--swa-checkpoints": True,
    "-cram": True, "--cache-ram": True,
    CHECKPOINT_NEAR_MIN_STEP: True, CTX_CHECKPOINTS_DEVICE: True,
    "--chat-template": True, "--chat-template-file": True, "--chat-template-kwargs": True,
    "--reasoning-format": True, "--reasoning-budget": True,
    "-a": True, "--alias": True,
    "--host": True, "--port": True, "--path": True, "--api-prefix": True,
    "--api-key": True, "--api-key-file": True,
    "--ssl-key-file": True, "--ssl-cert-file": True,
    "-to": True, "--timeout": True, "--threads-http": True,
    "--metrics": False, "--slots": False, "--no-slots": False, "--props": False,
    "--webui": False, "--no-webui": False,
    "--slot-save-path": True, "--cache-reuse": True,
    "-sps": True, "--slot-prompt-similarity": True,
    "--log-file": True,
}

_OTHER_MODEL_FILE = [
    "-mm", "--mmproj", "-mmu", "--mmproj-url",
    "-md", "--model-draft", "--spec-draft-model",
    "-hfd", "-hfrd", "--hf-repo-draft", "--spec-draft-hf",
    "--fim-qwen-7b-spec", "--fim-qwen-14b-spec",
    "--lora", "--lora-scaled", "--control-vector", "--control-vector-scaled",
    "-mv", "--model-vocoder", "-hfv", "--hf-repo-v",
]

_FIT_FLAGS = ["-fit", "--fit", "-fitp", "--fit-print", "-fitt", "--fit-target", "-fitc", "--fit-ctx"]

def permute(v, order):
    """engine.Permute: v in the order order gives; v unchanged when the lengths differ."""
    if len(v) != len(order):
        return v
    return [v[j] for j in order]

# ---- modelpath ----

def _is_letter(c):
    return ("a" <= c and c <= "z") or ("A" <= c and c <= "Z")

def model_path_check(model):
    """modelpath.Check: "" or the problem."""
    if model == "":
        return "no model file named"
    if "\x00" in model:
        return "the model path has a NUL byte"
    if len(model) >= 2 and model[1] == ":" and _is_letter(model[0]):
        return "model path %r names a drive: name a file relative to models_dir" % model
    if "\\" in model:
        return "model path %r has a backslash: use forward slashes" % model
    if model.startswith("/"):
        return "model path %r is absolute: name a file relative to models_dir" % model
    for part in model.split("/"):
        if part == "":
            return "model path %r has an empty part" % model
        if part == "..":
            return "model path %r has a \"..\" part: it would leave models_dir" % model
        if part.startswith("."):
            return "model path %r has a part that starts with a dot (%r): the dot-folders of models_dir are not for profiles" % (model, part)
    return ""

def model_path_join(dir, model):
    """modelpath.Join: (path, error)."""
    err = model_path_check(model)
    if err:
        return ("", err)
    if dir == "":
        return (model, "")
    if "\\" in dir and "/" not in dir:
        return (dir.rstrip("\\") + "\\" + model.replace("/", "\\"), "")
    return (dir.rstrip("/\\") + "/" + model, "")

# ---- llamaflags (the rest) ----

def _spelling(arg):
    name, _, _ = arg.partition("=")
    if name.startswith("--"):
        name = name.replace("_", "-")
    return name

def strip_server_only(args):
    """llamaflags.StripServerOnly."""
    out = []
    skip = False
    for i in range(len(args)):
        if skip:
            skip = False
            continue
        a = args[i]
        if a.startswith("-"):
            s = _spelling(a)
            if s in _SERVER_ONLY:
                if _SERVER_ONLY[s] and "=" not in a and i + 1 < len(args):
                    skip = True
                continue
        out.append(a)
    return out

def _first_of(args, names):
    for a in args:
        if not a.startswith("-"):
            continue
        if _spelling(a) in names:
            return a
    return ""

def other_model_file(args):
    """llamaflags.OtherModelFile: the first flag of args that loads a second
    model file (mmproj, draft, lora, ...), "" for none."""
    return _first_of(args, _OTHER_MODEL_FILE)

def fit_flag(args):
    """llamaflags.FitFlag: the first --fit* flag of args, "" for none."""
    return _first_of(args, _FIT_FLAGS)

# ---- device order (args.go) ----

def local_device_last(prof, pl, cl):
    """LocalDeviceLast: whether the scheduler's own device goes last on its
    command line (a split with the local node, not put first by the
    placement, the profile or the cluster setting)."""
    nodes = pl["nodes"]
    if len(nodes) < 2 or _opt(pl, "host_device_first", False) or not want_host_device_last(prof, _opt(cl, "host_device_first", False)):
        return False
    for n in nodes:
        if _opt(n, "local", False):
            return True
    return False

def device_order(prof, pl, cl):
    """DeviceOrder: the placement's node indexes in --device order (the
    local node moved last when local_device_last)."""
    order = []
    last = local_device_last(prof, pl, cl)
    local = -1
    for i, n in enumerate(pl["nodes"]):
        if last and _opt(n, "local", False) and local < 0:
            local = i
            continue
        order.append(i)
    if local >= 0:
        order.append(local)
    return order

# ---- a command line on the scheduler's machine (args.go BuildArgs) ----

def llama_args(prof, pl, cl):
    """llamaArgs: (args after --host/--port, devices, error)."""
    nodes = pl["nodes"]
    if len(nodes) == 0:
        return (None, None, "instance: placement has no nodes")
    model, err = model_path_join(_opt(cl, "models_dir", ""), _opt(prof, "model", ""))
    if err:
        return (None, None, "instance: " + err)
    split, err = split_weights(prof, pl)
    if err:
        return (None, None, err)
    parallel = _opt(prof, "parallel", 0)
    if parallel < 1:
        parallel = 1
    rpc = []
    devices = []
    remotes = 0
    for n in nodes:
        if _opt(n, "local", False):
            ld = _opt(cl, "local_device", "")
            if ld == "":
                return (None, None, "instance: placement includes the local node but no local device is configured")
            devices.append(ld)
            continue
        a = _opt(n, "addr", "")
        if a == "":
            return (None, None, "instance: remote node %r has no rpc address" % n["id"])
        rpc.append(a)
        devices.append("RPC" + str(remotes))
        remotes += 1
    args = [
        "--model", model,
        "--n-gpu-layers", "999",
        "--fit", "off",
        "--ctx-size", str(_opt(prof, "ctx", 0) * parallel),
        "--parallel", str(parallel),
    ]
    cache, ck = _profile_host_memory(prof, _opt(cl, "cache_ram_mib", 0), _opt(cl, "ctx_checkpoints", 0))
    args += _profile_head(cache, ck)
    args += checkpoint_args(cl, prof)
    if len(rpc) > 0:
        args += ["--rpc", ",".join(rpc)]
    order = device_order(prof, pl, cl)
    devices, split = permute(devices, order), permute(split, order)
    args += ["--device", ",".join(devices)]
    if len(devices) > 1:
        args += ["--tensor-split", ",".join([str(v) for v in split])]
    return (args + _profile_tail(prof), devices, "")

def build_args(prof, pl, port, cl):
    """BuildArgs: (argv, error) of llama-server on the scheduler's machine."""
    args, _, err = llama_args(prof, pl, cl)
    if err:
        return (None, err)
    return ([_opt(cl, "server_bin", ""), "--host", "127.0.0.1", "--port", str(port)] + args, "")

def server_args(prof, pl, cl):
    """(args, env, error) of llama-server hosted on the scheduler's machine
    as a script role (fleet.local(), R4): build_args after the program,
    with its --host and --port as {bind} and {port} (127.0.0.1 and a port
    of the scheduler's child range there), and child_env as the role's env.
    The model file is MODELS + "/" + the profile's model: the local launcher
    fills {models} with the scheduler's own models folder, which a script
    cannot read (no fact or route gives it), so cl's models_dir is not used
    here. The local launcher renders exactly the Go path's argv and env from
    them (server_render_test.go)."""
    cl = dict(cl)
    cl["models_dir"] = MODELS
    args, _, err = llama_args(prof, pl, cl)
    if err:
        return (None, None, err)
    env = {}
    for kv in child_env(pl):
        k, v = kv.split("=", 1)
        env[k] = v
    return (["--host", BIND, "--port", PORT] + args, env, "")

def child_env(pl):
    """ChildEnvOverrides: CUDA_VISIBLE_DEVICES= (no CUDA device) when the
    placement has no local node. The Go function also takes the profile,
    which it does not read."""
    for n in pl["nodes"]:
        if _opt(n, "local", False):
            return []
    return ["CUDA_VISIBLE_DEVICES="]

# ---- projections (project.go) ----

def project_args(prof, pl, cl, bin):
    """ProjectArgs: (argv, devices, error) of a llama-fit-params run."""
    if _opt(prof, "kind", "llama") != "llama":
        return (None, None, "instance: only a kind: llama profile has a projection")
    if bin == "":
        return (None, None, "instance: no llama-fit-params program is configured")
    extra = _opt(prof, "extra_args", [])
    f = other_model_file(extra)
    if f != "":
        return (None, None, "instance: extra_args load a second model file (%s); the projection covers the model file alone" % f)
    f = fit_flag(extra)
    if f != "":
        return (None, None, "instance: extra_args set %s, which the projection sets itself" % f)
    args, devices, err = llama_args(prof, pl, cl)
    if err:
        return (None, None, err)
    return ([bin] + strip_server_only(args) + FIT_PRINT_ARGS, devices, "")

def project_args_hosted(prof, pl, host, host_last, no_mmap, cl, bin):
    """ProjectArgsHosted: (argv, devices, order, error)."""
    nodes = pl["nodes"]
    if host < 0 or host >= len(nodes):
        return (None, None, None, "instance: the host is not a node of the placement")
    order = []
    if not host_last:
        order.append(host)
    for i in range(len(nodes)):
        if i != host:
            order.append(i)
    if host_last:
        order.append(host)
    w, err = split_weights(prof, pl)
    if err:
        return (None, None, None, err)
    qnodes = []
    for n in permute(nodes, order):
        m = dict(n)
        m["local"] = False
        qnodes.append(m)
    q = {"nodes": qnodes, "host": "", "host_device_first": True, "host_reserve_mib": 0, "tensor_split": []}
    if len(nodes) > 1:
        q["tensor_split"] = permute(w, order)
    pp = dict(prof)
    pp["tensor_split"] = []
    argv, devices, err = project_args(pp, q, cl, bin)
    if err:
        return (None, None, None, err)
    if no_mmap:
        argv = argv + ["--no-mmap"]
    return (argv, devices, order, "")

# ======================================================================
# Part 3: what a load measured. The scheduler keeps the log lines a plan's
# log_match names (LOG_MATCH), calls the script's on_ready(lines, need,
# info) once the load is ready and on_end(lines, need, info) while it serves
# (its needs may raise the serving instance's reservation) and when it ends;
# what they return at ready and at the end is stored with the launch's
# measurements, and
# fleet.measured(key, node, engine) reads it back on the next plan. A profile
# script binds them at the top level:
#
#     load("@llama//llama.star", "LOG_MATCH", "learned_need", "load_log_on_ready", "load_log_on_end")
#     on_ready = load_log_on_ready
#     on_end = load_log_on_end
#
# and plans with plan(..., log_match = LOG_MATCH, reduce_args = {...}).
# load_log_reduce is a port of internal/engine/llama/loadlog.go (LoadLog.Feed
# and Snapshot); logged_by_node of memfit.go loadPartsByNode; self_check of
# selfcheck.go; learned_needs of what reserve.go reservedShares reserves for
# a llama profile from what was measured: the logged buffers in place of the
# projected ones once a load disagreed, a stored peak (with the fill reserve
# on) above that. A memory kill raises nothing, as no fit of the scheduler
# uses its kill raise (agents.go raiseNeedOnKill); it clears the peaks.
# ======================================================================

# The lines load_log_reduce reads (RE2, for plan(log_match=)): every line
# that changes LoadLog's state contains one of these.
LOG_MATCH = [
    "buffer size",
    "constructing llama_context",
    "reserving \\.\\.\\.",
    "reserve took",
    "context checkpoint",
    "llama_memory_recurrent: size",
]

# The version of what this library's reducers store (reduced and
# reduced_end carry "v"): a row of another version, or of another shape,
# is ignored, never fatal, and the next load's reducer warns about it.
REDUCED_VERSION = 1

# Self-check: a logged figure may differ from the figure in force by
# max(1 %, SELF_CHECK_FLOOR_MIB) on every node.
SELF_CHECK_FLOOR_MIB = 32

_WS = " \t\n\f\r"  # RE2's \s
_BUFFER_KINDS = ["model", "KV", "compute"]

def _ll_digits(s, i):
    """[0-9]+ at s[i:]: (text, end) or ("", -1)."""
    j = i
    for c in s[i:].elems():
        if _DIGITS.find(c) < 0:
            break
        j += 1
    if j == i:
        return ("", -1)
    return (s[i:j], j)

def _ll_number(s, i):
    """[0-9]+(?:\\.[0-9]+)? at s[i:]: (text, end) or ("", -1)."""
    _, j = _ll_digits(s, i)
    if j < 0:
        return ("", -1)
    if j < len(s) and s[j] == ".":
        _, k = _ll_digits(s, j + 1)
        if k > 0:
            j = k
    return (s[i:j], j)

def _ll_skip_ws(s, i):
    for c in s[i:].elems():
        if c not in _WS:
            break
        i += 1
    return i

def _ll_size_mib(s, i):
    """\\s*=\\s*([0-9]+(?:\\.[0-9]+)?) MiB at s[i:]: the number's text or ""."""
    i = _ll_skip_ws(s, i)
    if i >= len(s) or s[i] != "=":
        return ""
    num, end = _ll_number(s, _ll_skip_ws(s, i + 1))
    if end < 0 or not s[end:].startswith(" MiB"):
        return ""
    return num

def _ll_buffer_line(line):
    """loadlog.go bufferLineRE, the leftmost match:
    (\\S+)\\s+(model|KV|compute) buffer size\\s*=\\s*([0-9]+(?:\\.[0-9]+)?) MiB
    as (name, kind, mib) or None."""
    at = 0
    for _ in range(len(line)):
        p = line.find(" buffer size", at)
        if p < 0:
            return None
        at = p + 1
        kind = ""
        for k in _BUFFER_KINDS:
            if p >= len(k) and line[p - len(k):p] == k:
                kind = k
        if kind == "":
            continue
        q = p - len(kind)  # the kind's start: whitespace, then the name, before it
        w = q
        for _ in range(q):
            if line[w - 1] not in _WS:
                break
            w -= 1
        if w == q or w == 0:
            continue
        n = w
        for _ in range(w):
            if line[n - 1] in _WS:
                break
            n -= 1
        num = _ll_size_mib(line, p + len(" buffer size"))
        if num == "":
            continue
        return (line[n:w], kind, float(num))
    return None

def _ll_last_size(s):
    """.*size = ([0-9]+(?:\\.[0-9]+)?) MiB: the last match in s, or ""."""
    end = len(s)
    for _ in range(len(s)):
        p = s.rfind("size = ", 0, end)
        if p < 0:
            return ""
        num, e = _ll_number(s, p + len("size = "))
        if e >= 0 and s[e:].startswith(" MiB"):
            return num
        end = p + len("size = ") - 1
    return ""

def _ll_checkpoint_mib(line):
    """loadlog.go ckptSizeRE:
    created context checkpoint \\d+ of \\d+ \\(.*size = ([0-9]+(?:\\.[0-9]+)?) MiB"""
    at = 0
    head = "created context checkpoint "
    for _ in range(len(line)):
        p = line.find(head, at)
        if p < 0:
            return ""
        at = p + 1
        _, e = _ll_digits(line, p + len(head))
        if e < 0 or not line[e:].startswith(" of "):
            continue
        _, e = _ll_digits(line, e + len(" of "))
        if e < 0 or not line[e:].startswith(" ("):
            continue
        num = _ll_last_size(line[e + 2:])
        if num != "":
            return num
    return ""

def _ll_recurrent_mib(line):
    """loadlog.go recurrentSizeRE:
    llama_memory_recurrent: size\\s*=\\s*([0-9]+(?:\\.[0-9]+)?) MiB"""
    at = 0
    head = "llama_memory_recurrent: size"
    for _ in range(len(line)):
        p = line.find(head, at)
        if p < 0:
            return ""
        at = p + 1
        num = _ll_size_mib(line, p + len(head))
        if num != "":
            return num
    return ""

def _ll_round():
    return {"names": [], "mib": {}}

def _ll_round_key(r):
    return "\x00".join(sorted(r["names"]))

def _ll_new():
    return {"index": {}, "devs": [], "ctxs": [[]], "open": None,
            "host": {"recurrent_mib": 0.0, "checkpoint_mib": 0.0, "checkpoints_created": 0, "checkpoints_held": 0,
                     "largest_checkpoint_mib": 0.0, "first_checkpoint_mib": 0.0}}

def _ll_contains_all(compute, names):
    for n in names:
        if n not in compute:
            return False
    return True

def _ll_place(st, r, partial):
    """loadlog.go place: (context, scheduler) indexes of the scheduler round r
    belongs to, or None when r starts a new scheduler of the current context."""
    ctxs = st["ctxs"]
    if len(ctxs[-1]) == 0:
        return None
    key = _ll_round_key(r)
    for ci in range(len(ctxs) - 1, -1, -1):
        for si in range(len(ctxs[ci])):
            s = ctxs[ci][si]
            if s["set"] == key or (partial and _ll_contains_all(s["compute"], r["names"])):
                return (ci, si)
    return None

def _ll_close(st):
    """loadlog.go closeRound."""
    r = st["open"]
    st["open"] = None
    if r == None or len(r["names"]) == 0:
        return
    at = _ll_place(st, r, False)
    if at != None:
        s = st["ctxs"][at[0]][at[1]]
        for n, v in r["mib"].items():
            s["compute"][n] = max(s["compute"].get(n, 0.0), v)
        return
    s = {"set": _ll_round_key(r), "compute": {}}
    for n, v in r["mib"].items():
        s["compute"][n] = v
    st["ctxs"][-1].append(s)

def _ll_host(st, line):
    """loadlog.go feedHost."""
    h = st["host"]
    if "created context checkpoint" in line:
        num = _ll_checkpoint_mib(line)
        if num != "":
            v = float(num)
            if h["first_checkpoint_mib"] == 0:
                h["first_checkpoint_mib"] = v  # not in LoadLog: what checkHostMemorySizes compares
            h["checkpoint_mib"] = v
            h["largest_checkpoint_mib"] = max(h["largest_checkpoint_mib"], v)
        h["checkpoints_created"] += 1
        h["checkpoints_held"] += 1
    elif ("erasing old context checkpoint" in line or "erasing context checkpoint" in line or
          "erased invalidated context checkpoint" in line):
        h["checkpoints_held"] = max(h["checkpoints_held"] - 1, 0)
    else:
        num = _ll_recurrent_mib(line)
        if num != "":
            h["recurrent_mib"] = float(num)

def _ll_is_host_buffer(name):
    return name.startswith("CPU") or name.endswith("_Host")

def _ll_feed(st, line):
    """loadlog.go LoadLog.Feed."""
    if "context checkpoint" in line or "llama_memory_recurrent: size" in line:
        _ll_host(st, line)
        return
    if "constructing llama_context" in line:
        _ll_close(st)
        st["ctxs"].append([])
        return
    if "reserving ..." in line:
        _ll_close(st)
        st["open"] = _ll_round()
        return
    if "reserve took" in line:
        _ll_close(st)
        return
    if "buffer size" not in line:
        return
    m = _ll_buffer_line(line)
    if m == None:
        return
    name, kind, mib = m
    if name not in st["index"]:
        st["index"][name] = len(st["devs"])
        st["devs"].append({"name": name, "host": _ll_is_host_buffer(name), "model_mib": 0.0, "kv_mib": 0.0, "compute_mib": 0.0})
    d = st["devs"][st["index"][name]]
    if kind == "model":
        d["model_mib"] += mib
    elif kind == "KV":
        d["kv_mib"] += mib
    else:
        if st["open"] != None and name in st["open"]["mib"]:
            _ll_close(st)
        if st["open"] == None:
            st["open"] = _ll_round()
        st["open"]["names"].append(name)
        st["open"]["mib"][name] = mib

def _ll_snapshot(st):
    """loadlog.go LoadLog.Snapshot: the devices in first-seen order, the
    open round placed as closeRound would place it, and the host memory."""
    op = st["open"]
    into = None
    if op != None and len(op["names"]) > 0:
        into = _ll_place(st, op, True)
    compute = {}
    for ci in range(len(st["ctxs"])):
        for si in range(len(st["ctxs"][ci])):
            for n, v in st["ctxs"][ci][si]["compute"].items():
                if into != None and into[0] == ci and into[1] == si:
                    v = max(v, op["mib"].get(n, 0.0))
                compute[n] = compute.get(n, 0.0) + v
    if op != None and into == None:
        for n, v in op["mib"].items():
            compute[n] = compute.get(n, 0.0) + v
    devs = []
    for d in st["devs"]:
        devs.append({"name": d["name"], "host": d["host"], "model_mib": d["model_mib"], "kv_mib": d["kv_mib"],
                     "compute_mib": compute.get(d["name"], 0.0)})
    return {"devices": devs, "host_mem": dict(st["host"])}

def load_log_reduce(lines):
    """What a llama-server load log reported: {"devices": [{name, host,
    model_mib, kv_mib, compute_mib}], "host_mem": {recurrent_mib,
    checkpoint_mib, checkpoints_created, checkpoints_held,
    largest_checkpoint_mib}}, as llama.LoadLog's Snapshot after the same
    lines."""
    st = _ll_new()
    for line in lines:
        _ll_feed(st, line)
    return _ll_snapshot(st)

def _ceil_mib(f):
    """selfcheck.go ceilMiB: math.Ceil(f - 1e-6), never below 0."""
    f = f - 0.000001
    i = int(f)
    if f > i:
        i += 1
    return max(i, 0)

# ---- reading a fleet.measured() row: anything unexpected is "nothing" ----

def _dict(v):
    if type(v) == "dict":
        return v
    return {}

def _list(v):
    if type(v) == "list":
        return v
    return []

def _num(v, default):
    if type(v) == "int" or type(v) == "float":
        return v
    return default

def _text(v):
    if type(v) == "string":
        return v
    return ""

def _ours(d):
    """d (a stored reduced or reduced_end) when this library wrote it
    (REDUCED_VERSION), else {}."""
    d = _dict(d)
    if d.get("v") == REDUCED_VERSION:
        return d
    return {}

def _foreign_note(d, what):
    """A warning when d is a stored result that is not this library's."""
    d = _dict(d)
    if len(d) == 0 or d.get("v") == REDUCED_VERSION:
        return []
    return ["the stored %s is not this llama library's (format %r, this library writes %d): it is ignored, and this load's figures replace it" %
            (what, d.get("v"), REDUCED_VERSION)]

# ---- the placement in reduce_args ----

def log_placement(nodes, host):
    """reduce_args' "placement" for the reducers and learned_needs: nodes
    is a list of {"node": id, "endpoint": "host:port" of its worker ("":
    the host node, or the address its role reports, from info's roles),
    "buffers_mib": the projection's model + context + compute
    buffers there (the plan check's figures, what the scheduler's
    self-check compares), "device_mib": what a logged figure replaces there
    (the projection's device figure less its output buffer; buffers_mib
    when left out)}, host the node llama-server runs on. Without
    buffers_mib on every node there is no self-check."""
    return {"nodes": nodes, "host": host}

def _placement(args, roles = None):
    """The placement in args; a node's endpoint left out is the address
    its role reported (info's roles), as a worker's is known only once it
    runs."""
    addr = {}
    for r in _list(roles):
        r = _dict(r)
        if _text(r.get("addr")) != "":
            addr[_text(r.get("node"))] = r["addr"]
    p = _dict(_dict(args).get("placement"))
    nodes = []
    for n in _list(p.get("nodes")):
        n = _dict(n)
        if _text(n.get("node")) == "":
            continue
        b = int(_num(n.get("buffers_mib"), 0))
        ep = _text(n.get("endpoint"))
        if ep == "":
            ep = addr.get(n["node"], "")
        nodes.append({"node": n["node"], "endpoint": ep, "buffers_mib": b, "device_mib": int(_num(n.get("device_mib"), b))})
    return nodes, _text(p.get("host"))

def _endpoint(name):
    """snapshot.go endpointOf: the host:port in "RPC0[host:port]"."""
    i = name.find("[")
    if i < 0 or not name.endswith("]"):
        return ""
    return name[i + 1:len(name) - 1]

def logged_by_node(reduced, nodes, host):
    """memfit.go loadPartsByNode and selfcheck.go's rounding: what a
    load_log_reduce result put on each node of a placement (nodes and host
    as in log_placement): {node: {model_mib, context_mib, compute_mib,
    total_mib}}, each buffer kind rounded up per node, host buffers left
    out; and whether the log named a device on every node. A worker's
    device is the node whose endpoint it names; a device named without one
    is the host node's."""
    key_of = {}
    for n in nodes:
        if n["node"] == host:
            key_of[host] = host
        else:
            key_of[n["endpoint"]] = n["node"]
    parts = {}
    for d in _list(_dict(reduced).get("devices")):
        d = _dict(d)
        if d.get("host") == True:
            continue
        name = _text(d.get("name"))
        key = _endpoint(name)
        if key == "":
            key = name
            if host != "":
                key = host
        node = key_of.get(key)
        if node == None:
            continue
        p = parts.get(node, [0.0, 0.0, 0.0])
        parts[node] = [p[0] + _num(d.get("model_mib"), 0.0), p[1] + _num(d.get("kv_mib"), 0.0), p[2] + _num(d.get("compute_mib"), 0.0)]
    out = {}
    for node, p in parts.items():
        m, c, k = _ceil_mib(p[0]), _ceil_mib(p[1]), _ceil_mib(p[2])
        out[node] = {"model_mib": m, "context_mib": c, "compute_mib": k, "total_mib": m + c + k}
    return out, len(nodes) > 0 and len(out) == len(nodes)

def _signed(d):
    if d < 0:
        return "%d" % d
    return "+%d" % d

def self_check(logged, all_seen, in_force, nodes):
    """selfcheck.go: the logged total on each node against the figure in
    force there (the projection's buffers, or the logged figures of the
    load that last disagreed), within max(1 %, SELF_CHECK_FLOOR_MIB). When
    a node is off by more, the logged figures of every node become the
    figures in force: (new figures, [warning]); else (None, []). A log that
    does not name every node is not checked."""
    if not all_seen:
        return None, []
    bad = []
    for n in nodes:
        node = n["node"]
        want, got = in_force[node], logged[node]["total_mib"]
        tol = max(want // 100, SELF_CHECK_FLOOR_MIB)
        d = got - want
        if d > tol or -d > tol:
            bad.append("%s logged %d MiB, projected %d (%s, tolerance %d)" % (node, got, want, _signed(d), tol))
    if not bad:
        return None, []
    new = {}
    for n in nodes:
        new[n["node"]] = logged[n["node"]]["total_mib"]
    return new, ["the load log disagrees with the memory llama.cpp projected (%s); loads are planned with the logged figures until the llama build changes" %
                 "; ".join(bad)]

def load_log_on_ready(lines, need, info = None):
    """A profile's on_ready(lines, need, info): the reduced load log
    (load_log_reduce) and, when reduce_args has a "placement" with every
    node's buffers_mib (log_placement), the scheduler's self-check of it
    ("self_check": {marked, in_force_mib, logged_mib}): the figures in
    force are the projection's until a load disagrees, then that load's,
    until another disagrees, as a projection's mark holds until the build
    changes (the row is per build). It fails, keeping the last result as
    the scheduler does, when the log names no device or was cut."""
    info = _dict(info)
    r = load_log_reduce(lines)
    named = [d for d in r["devices"] if not d["host"]]
    if len(named) == 0:
        fail("the load log names no device (%d lines); the last result is kept" % len(lines))
    dropped = int(_num(info.get("lines_dropped"), 0))
    if dropped > 0:
        fail("the load log was cut (%d matching lines dropped); the last result is kept" % dropped)
    prior = _dict(info.get("prior"))
    warnings = _foreign_note(prior.get("reduced"), "log result")
    prev = _ours(prior.get("reduced"))
    out = {"v": REDUCED_VERSION, "devices": r["devices"], "host_mem": r["host_mem"]}
    nodes, host = _placement(info.get("args"), info.get("roles"))
    if len(nodes) > 0 and all([n["buffers_mib"] > 0 for n in nodes]):
        sc = _dict(prev.get("self_check"))
        marked = sc.get("marked") == True
        held = _dict(sc.get("in_force_mib"))
        in_force = {}
        for n in nodes:
            in_force[n["node"]] = n["buffers_mib"]
            if marked and _num(held.get(n["node"]), 0) > 0:
                in_force[n["node"]] = int(held[n["node"]])
        logged, all_seen = logged_by_node(r, nodes, host)
        new, w = self_check(logged, all_seen, in_force, nodes)
        if new != None:
            marked, in_force = True, new
        warnings += w
        totals = {}
        for node, l in logged.items():
            totals[node] = l["total_mib"]
        out["self_check"] = {"marked": marked, "in_force_mib": in_force, "logged_mib": totals}
    if warnings:
        out["warnings"] = warnings
    return out

def peaks_in_use(cl):
    """The scheduler uses stored peaks only with the fill reserve on
    (reserve.go reserveOn): cl's fill_reserve_kib_per_token above 0."""
    return _num(_dict(cl).get("fill_reserve_kib_per_token"), 0) > 0

def learned_needs(stated, rows, log_row, args, peaks, reader = None):
    """The device need of each node of a load, as the scheduler reserves a
    llama profile's (reserve.go reservedShares), from:

      stated   {node: MiB}: the plan's figure there before anything was
               measured (the Go plan's reserved total: projection, host
               buffers, fill reserve)
      rows     {node: fleet.measured() row of the role there} ({} when none)
      log_row  the row whose reduced holds the load log (the role running
               llama-server)
      args     the plan's reduce_args (its "placement", log_placement)
      peaks    peaks_in_use(cl)
      reader   the profile planning (req.profile), or None

    On a node whose log self-check is marked, the logged buffers replace
    the projected ones: stated - device_mib + the figure in force. With
    peaks, when every node has a cycle peak (cycle_peak_mib: the last
    normal cycle's, raised by other ends, cleared by a memory kill) a peak
    above that figure counts whole. Kills raise nothing: no fit of the
    scheduler uses its kill raise. Nothing in a row that is not this
    library's, or not of the shape it writes, counts.

    A profile lowers only its own reservation: with reader given, a mark
    that would lower the figure counts only when the reader's own on_ready
    wrote it (the row's reduced_by, which the scheduler sets and no script
    can); a mark another profile wrote on a shared key only raises. A
    profile renamed (a twin's swap) reserves the higher figure until its
    first load under the new name."""
    nodes, host = _placement(args)
    replaced = {}
    for n in nodes:
        replaced[n["node"]] = n["device_mib"]
    sc = _dict(_ours(_dict(log_row).get("reduced")).get("self_check"))
    held = _dict(sc.get("in_force_mib"))
    out = {}
    for node, s in stated.items():
        out[node] = s
        f = _num(held.get(node), 0)
        if sc.get("marked") == True and f > 0 and replaced.get(node, 0) > 0:
            v = s - replaced[node] + int(f)
            if v < s and reader != None and _text(_dict(log_row).get("reduced_by")) != reader:
                v = s  # another profile's mark: it may raise, not lower
            out[node] = v
    if peaks and len(stated) > 0:
        ps = {}
        for node in stated:
            ps[node] = int(_num(_dict(_dict(rows).get(node)).get("cycle_peak_mib"), 0))
        if all([p > 0 for p in ps.values()]):
            for node in stated:
                out[node] = max(out[node], ps[node])
    return out

def learned_need(stated_mib, m, args = None, peaks = False, reader = None):
    """learned_needs for a load on one node: m is that node's row, which
    also holds its log."""
    node = _text(_dict(m).get("node"))
    nodes, _ = _placement(args)
    if len(nodes) > 0:
        node = nodes[0]["node"]
    return learned_needs({node: stated_mib}, {node: m}, m, args, peaks, reader)[node]

# ---- the build a twin's figures were copied on ----
#
# A twin's device_mib and buffers (and split.star's device_mib_N) are
# copied from the Go plan for one llama build's programs: another build
# projects other figures, and a twin cannot project. twin make records
# the build and the digest of its programs per platform in the options
# (figures_build, figures_digests); check_figures refuses a load of other
# programs, so a build change ends in a named refusal, never a reservation
# too small.

FIGURES_REMAKE = "make the twin again (twin make --build <the build>)"

def recorded_figures(opts):
    """The build and {platform: digest} twin make recorded in opts
    (figures_build, figures_digests "<platform>=<digest>,...")."""
    out = {}
    for part in _text(opts.get("figures_digests")).split(","):
        part = part.strip()
        if part != "":
            k, _, v = part.partition("=")
            out[k] = v
    return _text(opts.get("figures_build")), out

def check_figures(opts, e, platforms):
    """Fails, naming both builds, when the build e this plan launches runs
    other programs on one of the platforms than the build the twin's
    figures were copied on (a build that differs only in its library
    passes), or when the options record no build (a twin made by an
    older twin tool). On a scheduler without engine.digest the build names
    are compared."""
    made, recorded = recorded_figures(opts)
    if made == "" or len(recorded) == 0:
        fail("the twin's figures (device_mib, buffers) record no build they were copied on (a twin made by an older twin tool): " + FIGURES_REMAKE)
    if not hasattr(e, "digest"):
        if made != e.build:
            fail("the twin's figures were made for build %s, this load uses build %s: %s" % (made, e.build, FIGURES_REMAKE))
        return
    for p in platforms:
        got = e.digest(p)
        if recorded.get(p, "") != got:
            fail("the twin's figures were made for build %s (%s on %s), this load uses build %s (%s): %s" %
                 (made, recorded.get(p, "no programs"), p, e.build, got, FIGURES_REMAKE))

_MAX_ARG_FILES = 256  # files.stat calls for one profile's arguments

def _clean_path(name):
    """The parts of name as a cleaned path (no ".", no empty part, ".." goes
    back one, by the text alone), None when that leaves its folder. An
    absolute path stays at its root."""
    parts = []
    for p in name.split("/"):
        if p == "" or p == ".":
            continue
        if p != "..":
            parts.append(p)
        elif len(parts) > 0:
            parts.pop()
        elif not name.startswith("/"):
            return None
    return parts

def _arg_files(args):
    """(["<name>=<bytes>"], complete) for every file of the models folder that
    args name (a draft model, a projector, an adapter), in their order; every
    shard's bytes. No option names: any value counts that is such a file, spelled as
    its name, {file:<name>}, {models}/<name> or an absolute path that ends
    in it, cleaned as a path (_clean_path), alone, after "=", or in a comma
    list, with or without :<scale>. An argument that names no file, or one
    outside the models folder, adds nothing.
    complete is False when _MAX_ARG_FILES lookups were not enough."""
    out, seen, left = [], {}, _MAX_ARG_FILES
    for a in args:
        v = a.partition("=")[2] if a.startswith("-") else a
        v = v.replace("{file:", "").replace("{models}/", "").replace("}", "")
        for piece in [v] + v.split(","):
            for name in [piece, piece.rpartition(":")[0]]:
                absolute = name.startswith("/")
                parts = _clean_path(name)
                if parts == None:
                    continue
                name = ("/" if absolute else "") + "/".join(parts)
                if name in seen:
                    continue
                seen[name] = True
                starts = range(len(parts)) if absolute else [0]
                for k in starts:
                    rel = "/".join(parts[k:])
                    if "{" in rel or model_path_check(rel) != "":
                        continue
                    if left <= 0:
                        return out, False
                    left -= 1
                    st = files.stat(rel)
                    if st == None:
                        continue
                    size = st.size_bytes
                    for other in shard_names(rel):
                        if other != rel:
                            if left <= 0:
                                return out, False
                            left -= 1
                            st = files.stat(other)
                            size += st.size_bytes if st != None else 0
                    out.append("%s=%d" % (rel, size))
                    break
    return out, True

def figures_for(opts, prof, cl, model_size, platforms, host_shared, weights = [], n_layer = 0):
    """What measured figures hold for besides the build's programs
    (check_figures), as 16 hex digits: the model file (its name and its size
    in bytes, every shard's: model_bytes), the context, the slots, the KV
    cache type, flash attention, the extra arguments and the size of every
    file of the models folder they name (_arg_files), the nodes' platforms,
    the split (weights and n_layer; none on one node), whether the host's
    device memory is system memory (host_shared: a bool per node that may
    host), and what the cluster settings cl put into them. Of a setting only
    its effect on these figures counts: host_overhead_mib is in them on a
    shared-memory host alone, and the counted host memory in a split's there
    (a script of one node adds it itself when it plans). twin figures writes
    the digits to the option figures_for with the figures. Fails when opts
    records others, or when the extra arguments need more than _MAX_ARG_FILES
    file lookups; an opts without the option is not checked (figures from
    before it, or copied from a plan). figures.star, which makes the digits,
    passes an empty opts: over the cap it gets a refusal too."""
    shared = sorted({b: True for b in host_shared})
    slots = {"nodes": [{"id": str(i)} for i in range(max(len(weights), 1))], "tensor_split": weights if len(weights) > 1 else [], "host": "0"}
    overhead, host_memory = 0, "none"
    if True in shared:
        overhead = max(_opt(cl, "host_overhead_mib", 0), 0)
        h = parse_host_memory(_opt(prof, "extra_args", []))
        if len(weights) > 0 and (_opt(cl, "count_host_memory", False) or h["has_ctx"] or h["has_cache"]):
            host_memory = "%d checkpoints, cache %d" % (
                h["ctx"] if h["has_ctx"] else _opt(cl, "ctx_checkpoints", 0),
                h["cache"] if h["has_cache"] else _opt(cl, "node_host_cache_ram_mib", 0),
            )
    recorded = _text(opts.get("figures_for"))
    named, complete = _arg_files(_opt(prof, "extra_args", []))
    if not complete and (recorded != "" or len(opts) == 0):
        fail("the figures (device_mib, buffers) cannot be checked: the extra arguments need more than %d file lookups to find the files they name; shorten the lists in them, or remove the option figures_for to load without the check" % _MAX_ARG_FILES)
    made = _hex16(fnv1a64("\n".join([
        "model=" + prof["model"],
        "model_bytes=%d" % model_size,
        "ctx=%d" % _opt(prof, "ctx", 0),
        "parallel=%d" % max(_opt(prof, "parallel", 1), 1),
        "kv_quant=" + _opt(prof, "kv_quant", ""),
        "flash_attn=%s" % _opt(prof, "flash_attn", False),
        "extra_args=" + "\x1f".join(_opt(prof, "extra_args", [])),
        "extra_files=" + "\x1f".join(named),
        "platforms=" + ",".join(platforms),
        "weights=" + ",".join([str(w) for w in weights]),
        "n_layer=%d" % n_layer,
        "host_shared_memory=" + ",".join([str(b) for b in shared]),
        "host_device_last=%s" % host_device_last(prof, cl, slots, n_layer),
        "host_no_mmap=%s" % _opt(cl, "host_no_mmap", False),
        "fill_reserve_mib=%d" % fill_reserve_mib(prof, cl),
        "device_checkpoints=%d" % dev_ckpt_copies(prof, cl),
        "device_overhead_mib=%d" % max(_opt(cl, "device_overhead_mib", 0), 0),
        "host_overhead_mib=%d" % overhead,
        "host_memory=" + host_memory,
    ])))
    if recorded != "" and recorded != made:
        fail("the figures (device_mib, buffers) were measured for other inputs (figures_for %s, now %s): the model file, the context, the slots, the KV type, flash attention, the extra arguments or a file they name, the platforms, the split, the host's kind of memory or a cluster setting in the figures changed since: run twin figures <profile> --apply" % (recorded, made))
    return made

# ---- the measure key ----
#
# A llama load's measurements are kept under measure_key(prof, pl, cl,
# model_bytes, argv), not under the profile's name: the key is made of what
# decides the memory a node needs (the model file and its size, the
# context and slots, the KV cache type, flash attention, the extra
# arguments, the split and the device order, the checkpoints kept on the
# device, whether the host maps the model, and the arguments llama-server
# gets), so a twin (P--script) and the profile it replaces share their figures,
# a swap of their names loses nothing, and two profiles of the same load
# learn together. The node, the engine and the digest of the programs
# that run are in the row's identity already; this library's version is
# not in the key: a new library that gives llama-server the same
# arguments reads the same rows, one that changes them (argv) does not.

MEASURE_KEY_PREFIX = "llama/"
_KEY_SAFE = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._-"
_FNV_OFFSET = 14695981039346656037
_FNV_PRIME = 1099511628211
_U64 = 18446744073709551616
_HEX = "0123456789abcdef"

def fnv1a64(s):
    """FNV-1a, 64 bits, over the UTF-8 bytes of s (hash/fnv New64a)."""
    h = _FNV_OFFSET
    for b in s.elem_ords():
        h = ((h ^ b) * _FNV_PRIME) % _U64
    return h

def _hex16(h):
    out = ""
    for _ in range(16):
        out = _HEX[h % 16] + out
        h = h // 16
    return out

def _key_safe(s, n):
    out = ""
    for c in s.elems():
        if c in _KEY_SAFE:
            out += c
        else:
            out += "_"
    return out[:n]

def measure_key_text(prof, pl, cl = None, model_size = 0, argv = None):
    """What measure_key hashes: the memory-relevant settings, one per line.
    The split and the device order count only on more than one node.
    cl gives ctx_checkpoints_device and host_no_mmap; model_size is the
    model's size in bytes, every shard's (model_bytes(model)), so a file
    replaced under the same name is a new key, however little it changed; argv is the serving program's
    arguments (hosted_args), so a library that launches it differently
    starts a new key."""
    cl = cl or {}
    nodes = len(_opt(pl, "nodes", []))
    split, first = [], False
    if nodes > 1:
        split = _opt(pl, "tensor_split", []) or _opt(prof, "tensor_split", [])
        first = _opt(pl, "host_device_first", False) or _opt(prof, "host_device_first", False)
    parts = [
        "model=" + prof["model"],
        "ctx=%d" % _opt(prof, "ctx", 0),
        "parallel=%d" % max(_opt(prof, "parallel", 1), 1),
        "kv_quant=" + _opt(prof, "kv_quant", ""),
        "flash_attn=%s" % _opt(prof, "flash_attn", False),
        "extra_args=" + "\x1f".join(_opt(prof, "extra_args", [])),
        "nodes=%d" % nodes,
        "tensor_split=" + ",".join([str(x) for x in split]),
        "host_device_first=%s" % first,
        "ctx_checkpoints_device=%d" % _opt(cl, "ctx_checkpoints_device", 0),
        "host_no_mmap=%s" % _opt(cl, "host_no_mmap", False),
        "model_bytes=%d" % model_size,
        "argv=" + "\x1f".join([str(a) for a in (argv or [])]),
    ]
    return "\n".join(parts)

def measure_key(prof, pl, cl = None, model_size = 0, argv = None):
    """The plan's measure_key for a llama load: llama/<model>/c<ctx>/<hash
    of measure_key_text>. It never holds the profile's name."""
    base = prof["model"].rpartition("/")[2]
    return "%s%s/c%d/%s" % (MEASURE_KEY_PREFIX, _key_safe(base, 64), _opt(prof, "ctx", 0), _hex16(fnv1a64(measure_key_text(prof, pl, cl, model_size, argv))))

# ---- the lines after ready: checkpoints and the host-memory term ----
#
# llama-server logs a line for every context checkpoint it creates or
# erases while it serves. The Go path reads them all the time
# (scheduler/hostmem.go checkHostMemorySizes): for a model whose
# checkpoint size it has no rule for, the largest one logged becomes the
# size the next load's host-memory term counts (hostMemoryOf, hostTermOn);
# for a known size, a logged size more than 1 % off warns. A script gets
# the same lines in on_end, when the instance ends:
#
#     load("@llama//llama.star", "load_log_on_end", ...)
#     on_end = load_log_on_end
#
# with plan(..., reduce_args = {"ckpt": ck, "parallel": slots}) and plans
# the term with host_memory_term(prof, cl, ck, fleet.measured(...), True).
#
# ck is the model's checkpoint as the Go plan check shows it
# (host_memory): {"family": "recurrent" | "windowed" | "" (none),
# "cell_mib": one checkpoint in MiB (exact, or the bound of a window
# model), "unknown": True when there is no rule for its size}.

CKPT_DRIFT_PCT = 1.0

def load_log_on_end(lines, need, info):
    """An on_end: the checkpoints logged after ready (load_log_reduce's
    host_mem), merged with the stored figures so that none goes down by
    itself: largest_checkpoint_mib is the largest ever logged,
    first_checkpoint_mib the first ever, checkpoints_created a sum. Its
    warnings are checkpoint_warnings for this instance.

    Called while the instance serves (info's serving), it also gives the
    need the host role should be reserved at now, as the scheduler's own
    host-memory term grows with the largest checkpoint logged while a
    llama instance serves (hostmem.go): needs = {role: {"device_mib":
    learned_need(stated + host_memory_raise_mib(...), the row with this
    result, ...)}}, from args' "live" (live_args). The scheduler only
    raises the reservation with it, and stores only the result of the
    call at the end."""
    info = _dict(info)
    prior, args = _dict(info.get("prior")), _dict(info.get("args"))
    hm = load_log_reduce(lines)["host_mem"]
    warnings = _foreign_note(prior.get("reduced_end"), "result of the lines after ready")
    prev = _dict(_ours(prior.get("reduced_end")).get("host_mem"))
    first = _num(prev.get("first_checkpoint_mib"), 0.0)
    if first <= 0:
        first = hm["first_checkpoint_mib"]
    out = {"v": REDUCED_VERSION, "host_mem": {
        "largest_checkpoint_mib": max(end_checkpoint_mib(prior), hm["largest_checkpoint_mib"], hm["checkpoint_mib"]),
        "first_checkpoint_mib": first,
        "checkpoints_created": int(_num(prev.get("checkpoints_created"), 0)) + hm["checkpoints_created"],
    }}
    out["floor"] = {CKPT_FLOOR: out["host_mem"]["largest_checkpoint_mib"]}
    ready = _dict(_ours(prior.get("reduced")).get("host_mem"))
    warnings += checkpoint_warnings(_dict(args.get("ckpt")), _num(ready.get("recurrent_mib"), 0.0), hm, int(_num(args.get("parallel"), 1)))
    if warnings:
        out["warnings"] = warnings
    if info.get("serving") == True:
        live = _dict(args.get("live"))
        role = _text(live.get("role"))
        if role != "":
            row = dict(prior)
            row["reduced_end"] = out
            raise_mib = host_memory_raise_mib(_dict(live.get("prof")), _dict(live.get("cl")), _dict(args.get("ckpt")), row)
            need = learned_need(int(_num(live.get("stated_mib"), 0)) + raise_mib, row, args, live.get("peaks") == True)
            out["needs"] = {role: {"device_mib": need}}
    return out

def live_args(role, stated_mib, prof, cl, peaks):
    """The "live" entry of reduce_args that lets load_log_on_end raise a
    serving host role's reservation: the role's name, its stated need
    before the measured checkpoints (learned_need's stated_mib less
    host_memory_raise_mib), peaks as given to learned_need, and the parts
    of the profile and CL the host-memory term reads."""
    return {"role": role, "stated_mib": stated_mib, "peaks": peaks,
            "prof": {"extra_args": _opt(prof, "extra_args", []), "parallel": _opt(prof, "parallel", 1)},
            "cl": {k: _opt(cl, k, 0) for k in ["cache_ram_mib", "node_host_cache_ram_mib", "ctx_checkpoints", "count_host_memory"]}}

def checkpoint_warnings(ck, recurrent_mib, hm, parallel):
    """hostmem.go checkHostMemorySizes for one instance: the recurrent
    state per slot (logged at load) and the first checkpoint created,
    against an exact size, more than CKPT_DRIFT_PCT apart either way; for
    a window model's bound, the largest checkpoint above it by more than
    CKPT_DRIFT_PCT. Nothing for an unknown size or no checkpoint family."""
    family, cell = _opt(ck, "family", ""), _opt(ck, "cell_mib", 0.0)
    largest = max(hm["largest_checkpoint_mib"], hm["checkpoint_mib"])
    first = hm["first_checkpoint_mib"]
    if family == "" or _opt(ck, "unknown", False) or (recurrent_mib == 0 and first == 0 and largest == 0):
        return []
    out = []
    if family == "windowed":
        if cell > 0 and largest > cell * (1 + CKPT_DRIFT_PCT / 100):
            out.append("the largest context checkpoint is %s MiB in the server log; the window bound says at most %s MiB" % (fmt_float(largest), fmt_float(cell)))
        return out
    if cell == 0:
        return out
    checks = [("context checkpoint", first)]
    if family == "recurrent":
        checks = [("recurrent state per slot", recurrent_mib / max(parallel, 1))] + checks
    for what, logged in checks:
        if logged == 0:
            continue
        d = logged - cell
        if d < 0:
            d = -d
        if 100 * d / cell > CKPT_DRIFT_PCT:
            out.append("the %s is %s MiB in the server log; the checkpoint formula says %s MiB" % (what, fmt_float(logged), fmt_float(cell)))
    return out

def _ceil(f):
    i = int(f)
    if f > i:
        i += 1
    return i

def end_checkpoint_mib(row):
    """The largest context checkpoint this library's on_end stored on the
    row: in the latest result (reduced_end) and in each profile's own
    (reduced_end_of, kept by the scheduler per profile). The figure only
    goes up, as load_log_on_end merges it: another profile on a shared key
    can raise it, and cannot lower it by storing a smaller one, since the
    results of the profiles that logged more stay, and the row's floor
    (reduced_end_floor) keeps the largest even when those give way."""
    row = _dict(row)
    ends = [row.get("reduced_end")] + list(_dict(row.get("reduced_end_of")).values())
    out = _num(_dict(row.get("reduced_end_floor")).get(CKPT_FLOOR), 0.0)
    for e in ends:
        out = max(out, _num(_dict(_ours(e).get("host_mem")).get("largest_checkpoint_mib"), 0.0))
    return out

# CKPT_FLOOR is the name load_log_on_end gives its largest checkpoint in
# its result's floor, which the scheduler keeps at its largest per row
# (reduced_end_floor): the results of four other profiles on the key can
# push this profile's own result out of reduced_end_of, never under it.
CKPT_FLOOR = "llama_largest_checkpoint_mib"

def host_memory_term(prof, cl, ck, m, on_node):
    """hostmem.go hostMemoryOf and hostTermOn for the host node: the host
    process's context checkpoints (ctx-checkpoints per slot x slots x one
    checkpoint) plus its prompt cache, and whether it is counted (cl
    count_host_memory, or the profile's own --ctx-checkpoints or
    --cache-ram). A size unknown to the Go code is the largest checkpoint
    measured (m: a fleet.measured() row whose end results came from
    load_log_on_end, end_checkpoint_mib), 0 until one is. counted_mib is what the host node's
    reservation adds (0 when not counted)."""
    if _opt(ck, "family", "") == "":
        return {"checkpoints": 0, "checkpoints_mib": 0, "prompt_cache_mib": 0, "term_mib": 0, "counted": False, "counted_mib": 0, "from_log": False}
    cache = _opt(cl, "cache_ram_mib", 0)
    if on_node:
        cache = _opt(cl, "node_host_cache_ram_mib", 0)
    h = parse_host_memory(_opt(prof, "extra_args", []))
    per_slot = _opt(cl, "ctx_checkpoints", 0)
    if h["has_ctx"]:
        per_slot = h["ctx"]
    if h["has_cache"]:
        cache = h["cache"]
    n = max(per_slot, 0) * max(_opt(prof, "parallel", 1), 1)
    ckpt_mib, from_log = 0, False
    if _opt(ck, "unknown", False):
        seen = end_checkpoint_mib(m)
        if seen > 0:
            ckpt_mib, from_log = _ceil(n * seen - 0.000000001), True
    elif n > 0 and _opt(ck, "cell_mib", 0.0) > 0:
        ckpt_mib = _ceil(n * ck["cell_mib"])
    counted = _opt(cl, "count_host_memory", False) or h["has_ctx"] or h["has_cache"]
    term = ckpt_mib + max(cache, 0)
    counted_mib = 0
    if counted:
        counted_mib = term
    return {"checkpoints": n, "checkpoints_mib": ckpt_mib, "prompt_cache_mib": max(cache, 0), "term_mib": term, "counted": counted,
            "counted_mib": counted_mib, "from_log": from_log}

def host_memory_raise_mib(prof, cl, ck, m):
    """What the measured checkpoints add to a host node's need stated
    before anything was measured (a twin's device_mib, copied from the Go
    plan when the size was not yet known): the counted term now less the
    counted term with nothing measured. 0 for a known size."""
    return host_memory_term(prof, cl, ck, m, True)["counted_mib"] - host_memory_term(prof, cl, ck, {}, True)["counted_mib"]

# ---- host memory terms (scheduler devckpt.go) ----

def dev_ckpt_copies(prof, cl):
    """devCkptCopies: the context checkpoints kept on the devices, N x
    slots; N is the profile's own --ctx-checkpoints-device (the last one
    that is a number) else the ctx_checkpoints_device setting; 0 is off."""
    n = _opt(cl, "ctx_checkpoints_device", 0)
    args = _opt(prof, "extra_args", [])
    for i in range(len(args)):
        if args[i] == CTX_CHECKPOINTS_DEVICE and i + 1 < len(args):
            v, ok = atoi(args[i + 1])
            if ok:
                n = v
    if n <= 0:
        return 0
    return n * max(_opt(prof, "parallel", 0), 1)

# Each device line's part of the cells (devCkptShares) is ckpt_shares,
# from the probe helpers (feat/script-probe-helpers), not repeated here.

# ---- host memory terms (scheduler lazyinput.go) ----
#
# A projection doc is the stored llama-fit-params row as a dict: host (a
# dict of model_mib, context_mib, compute_mib, output_mib, self_mib,
# resident_mib, lazy_mib, scratch_mib, draft: a dict with scratch_mib, or
# None) and lazy_split.

def lazy_reads(prof, no_mmap):
    """lazyReads: a host of prof reads the large per-layer token tables on
    demand; not with --no-mmap (host_no_mmap or the profile's), a load mode
    without the mapping (-lm none or dio) or lazy reading off (-lzm off)."""
    if no_mmap:
        return False
    args = _opt(prof, "extra_args", [])
    for i in range(len(args)):
        name, eq, val = args[i].partition("=")
        if name == "--no-mmap":
            return False
        if eq == "" and i + 1 < len(args):
            val = args[i + 1]
        if (name == "-lm" or name == "--load-mode") and (val == "none" or val == "dio"):
            return False
        if (name == "-lzm" or name == "--lazy-mode") and val == "off":
            return False
    return True

def lazy_allowance(prof, cl, lazy_input_mib, host_model_mib):
    """lazyAllowance: (the part of the host line's model read on demand,
    the charge in its place); (0, 0) when the host does not read lazily or
    the lazily read MiB of the model (lazy_input_mib, from its tensor list)
    is not known (0 or less)."""
    if not lazy_reads(prof, _opt(cl, "host_no_mmap", False)) or lazy_input_mib <= 0:
        return (0, 0)
    lazy = min(lazy_input_mib, host_model_mib)
    return (lazy, min(max(_opt(cl, "host_lazy_resident_mib", 0), 0), lazy))

def _fig(h, k):
    return _opt(h, k, 0)

def host_self_mib(h):
    """hostSelfMiB: a split host line's resident part, its self, else
    model_resident + context + compute + output."""
    if _fig(h, "self_mib") > 0:
        return _fig(h, "self_mib")
    return _fig(h, "resident_mib") + _fig(h, "context_mib") + _fig(h, "compute_mib") + _fig(h, "output_mib")

def projected_host_mib_on(prof, cl, doc, shared, lazy_input_mib):
    """projectedHostMiBOn: what the host process takes beside its device.
    On a shared-memory node (shared) the lazily read tensors are charged
    whole; else a lazy-split row charges self + min(lazy,
    host_lazy_resident_mib) when the host reads lazily, and a row without
    the split is charged with lazy_allowance."""
    h = doc["host"]
    draft = _opt(h, "draft", None)
    ds = _fig(draft, "scratch_mib") if draft else 0
    split = _opt(doc, "lazy_split", False)
    if shared:
        if split:
            return host_self_mib(h) + max(_fig(h, "lazy_mib"), 0) + _fig(h, "scratch_mib") + ds
        return _fig(h, "model_mib") + _fig(h, "context_mib") + _fig(h, "compute_mib")
    if split:
        lazy = max(_fig(h, "lazy_mib"), 0)
        if lazy_reads(prof, _opt(cl, "host_no_mmap", False)):
            lazy = min(lazy, max(_opt(cl, "host_lazy_resident_mib", 0), 0))
        return host_self_mib(h) + lazy + _fig(h, "scratch_mib") + ds
    lazy, allow = lazy_allowance(prof, cl, lazy_input_mib, _fig(h, "model_mib"))
    return _fig(h, "model_mib") - lazy + allow + _fig(h, "context_mib") + _fig(h, "compute_mib")

# ---- a fleet.place answer as a placement ----
#
# fleet.place answers with nodes in device order, each with its budget_mib
# and its steady split share split_mib (0 when there is none). Core knows
# nothing of llama.cpp's --tensor-split: the library turns the answer into
# the placement the functions above read, adding what only it knows (a
# tensor split set by hand or forced, the host and its reserve), and
# formats the value itself. For place_args, prof also has force_nodes,
# allow_tiers and max_nodes, and cl max_pool, min_share_mib and
# fill_reserve_kib_per_token.

def placement_of(answer, tensor_split = [], host = "", host_reserve_mib = 0, host_device_first = False):
    """The placement dict of a fleet.place answer (no node of it is the
    scheduler's machine: fleet.place never returns that one)."""
    return {
        "nodes": [{"id": n.id, "addr": "", "local": False, "budget_mib": n.budget_mib, "split_mib": n.split_mib} for n in answer.nodes],
        "tensor_split": list(tensor_split),
        "host": host,
        "host_reserve_mib": host_reserve_mib,
        "host_device_first": host_device_first,
    }

# ---- calling fleet.place and fleet.wait ----
#
# A scheduler from before fleet.place and fleet.wait serves a stored script
# that names them, and fails that script's run when it calls one. Library
# code calls them only through these two functions, which test for them
# first (a test fails on any other call), so a profile built on the library
# keeps planning there; a tool that writes profile scripts does the same.

def fleet_place(fleet, need_mib, **kwargs):
    """fleet.place(need_mib, **kwargs), or None on a scheduler without it:
    the caller then plans without the placer's answer."""
    if not hasattr(fleet, "place"):
        return None
    return fleet.place(need_mib, **kwargs)

def fleet_wait(fleet, msg):
    """fleet.wait(msg): the request waits, held with msg as the reason. On a
    scheduler without it the run fails with msg instead."""
    if hasattr(fleet, "wait"):
        fleet.wait(msg)
    fail(msg)

# MAX_PLACE_POOL is the most nodes fleet.place takes (script.MaxPlacePool).
MAX_PLACE_POOL = 8

def fill_reserve_mib(prof, cl):
    """fillReserveMiB (scheduler/reserve.go): the room for the KV cache to
    grow, kept free on every node besides its share; rounded up, 0 when the
    setting fill_reserve_kib_per_token is off."""
    kib = _opt(cl, "fill_reserve_kib_per_token", 0)
    if kib <= 0 or _opt(prof, "kind", "llama") == "command":
        return 0
    tokens = max(_opt(prof, "ctx", 0), 0) * max(_opt(prof, "parallel", 0), 1)
    return (kib * tokens + 1023) // 1024

def place_args(prof, cl):
    """The fleet.place arguments (all but the need) that ask for the
    placement the Go placer makes for a llama profile (scheduler
    placeRequest): min_share_mib and tiers always; force_nodes as nodes=
    (no fit check, the order given); else the fill reserve, the pool limit
    (max_pool, lowered by the profile's max_nodes, at most MAX_PLACE_POOL)
    and the model file as prefer_last_loaded. prof here also has
    force_nodes, allow_tiers and max_nodes; cl has max_pool, min_share_mib
    and fill_reserve_kib_per_token."""
    args = {"min_share_mib": _opt(cl, "min_share_mib", 0)}
    tiers = _opt(prof, "allow_tiers", [])
    if tiers:
        args["tiers"] = [str(t) for t in tiers]
    force = _opt(prof, "force_nodes", [])
    if force:
        args["nodes"] = list(force)
        return args
    fill = fill_reserve_mib(prof, cl)
    if fill > 0:
        args["reserve_mib"] = fill
    limit = max(_opt(cl, "max_pool", 0), 1)
    cap = _opt(prof, "max_nodes", 0)
    if cap > 0 and cap < limit:
        limit = cap
    args["max_nodes"] = min(limit, MAX_PLACE_POOL)
    if _opt(prof, "model", ""):
        args["prefer_last_loaded"] = prof["model"]
    return args

def tensor_split_arg(prof, pl, cl):
    """(the --tensor-split value llama_args gives pl, in --device order, ""
    for a single device; error)."""
    split, err = split_weights(prof, pl)
    if err:
        return ("", err)
    if len(pl["nodes"]) < 2:
        return ("", "")
    return (",".join([str(v) for v in permute(split, device_order(prof, pl, cl))]), "")

# ---- any free nodes of a group ----

# the agent capability a role that runs a program needs (agentproto
# CapGenericLaunch); a plan naming a node without it is refused for good
_GENERIC_LAUNCH = "generic_launch"

def _ranked(nodes, holders):
    """nodes with the free ones first, then those of an instance in holders,
    then the other held ones; each by tier (as listed), then id."""
    tiers = [n.tier for n in nodes]

    def rank(n):
        held = 0
        if n.held_by != "":
            held = 1 if n.held_by in holders else 2
        return (held, tiers.index(n.tier), n.id)

    return sorted(nodes, key = rank)

def _fill(able, order, used, holders):
    """One node for each index of order, out of able[index] (nodes, best tier
    first): (nodes by index, None or the index left without one). used are
    the node ids taken already, holders the instances that go anyway."""
    out, used, holders = {}, list(used), list(holders)
    for i in order:
        nodes = [n for n in able[i] if n.id not in used]
        if len(nodes) == 0:
            return out, i
        best = _ranked(nodes, holders)[0]
        out[i] = best
        used.append(best.id)
        if best.held_by != "":
            holders.append(best.held_by)
    return out, None

def pick_nodes(fleet, eng, needs, platform, shared_memory = None, exclude = [], first = None, evict = True):
    """Any nodes of a group, one for each entry of needs (a list of mem()),
    as a list in the order of needs.

    The group is the nodes of platform (a name or a list; as their agents
    report it) and, with shared_memory given, only those whose device memory
    is (True) or is not (False) system RAM. exclude is a list of nodes
    already used by the plan, such as a host named by the profile. With
    first, a list of nodes, the first entry gets one of those: a host role,
    which not every node can run.

    Only a node that takes new load now and has room for the entry's need is
    picked: never a paused, held back, excluded or no_auto one (fleet.nodes
    does not list them), and never a full one. Free nodes come first, in a
    stable order (tier, then id), so the same nodes are used again while
    they are free. When too few are free, nodes that hold another of
    Potluck's instances fill up, as few instances as possible: the scheduler
    evicts an idle one and waits for a busy one, as for any plan that names
    a held node, and the script runs again while the request waits. With
    evict = False only free nodes are picked.

    When the group has too few such nodes, there is no plan: the request
    waits, naming the shortage (fleet_wait), and is refused with the same
    words on a scheduler without fleet.wait."""
    def size(i):
        return needs[i].device_mib + needs[i].ram_mib

    used = [n.id for n in exclude]
    holders = [n.held_by for n in exclude if n.held_by != ""]
    able = [
        [
            n
            for n in fleet.nodes(can_run = eng, platform = platform, fits = need, evict = evict)
            if n.id not in used and _GENERIC_LAUNCH in n.capabilities and (evict or n.held_by == "") and
               (shared_memory == None or n.shared_memory == shared_memory)
        ]
        for need in needs
    ]

    # the largest need first: a node with room for it has room for the rest
    order = sorted(range(len(needs)), key = size, reverse = True)
    if first == None:
        out, short = _fill(able, order, used, holders)
    else:
        # each node for the first entry in turn, the rest filled around it:
        # the choice that sends the fewest instances away wins, the best
        # ranked node of equals
        ids = [n.id for n in first]
        rest = [i for i in order if i != 0]
        out, short, best = {}, 0, None
        for h in _ranked([n for n in able[0] if n.id in ids], holders):
            got, lacks = _fill(able, rest, used + [h.id], holders + [h.held_by])
            got[0] = h
            if lacks != None:
                if best == None and len(got) > len(out):
                    out, short = got, lacks
                continue
            held = [n.held_by for n in got.values() if n.held_by != "" and n.held_by not in holders]
            score = (len(set(held)), len(held))
            if best == None or score < best:
                out, short, best = got, None, score
    if short != None:
        part = "the host's part" if first != None and short == 0 else "a part"
        fleet_wait(fleet, "%d of the %d nodes needed on platform %s can take their part now; none is left with room for %s of device %d MiB and RAM %d MiB" %
                          (len(out), len(needs), platform, part, needs[short].device_mib, needs[short].ram_mib))
    return [out[i] for i in range(len(needs))]

# ---- Part 4: the projection's arithmetic (R6) ----
#
# fit_parse is a port of internal/fitparams (Parse, parseText, parseJSON);
# projected_shares of the scheduler's share arithmetic
# (internal/scheduler/projsharearith.go shareArith, devckpt.go
# devCkptShares). A script that runs llama-fit-params through probe() with
# helper roles reads its answer with fit_parse and charges each node with
# projected_shares; the core-state terms (the node's measured runtime, a
# self-checked line, the host process's buffers, the checkpoint total, the
# dequant cell size) are inputs. The tests beside this folder check both
# against the Go code over every call the Go tests make.

_FIT_SCHEMA = "potluck-fit/1"
_FIT_MAX_MIB = 1048576
_FIT_DUPLICATE_SHARE_PCT = 25
_FIT_HOST = "Host"
_CUDA_CONTEXT_MIB = 66
_FP_INT_LIMIT = 9223372036854775808

_FP_FIGS = {"model": "int", "context": "int", "compute": "int", "output": "int", "self": "int", "scratch": "int"}
_FP_TOP = {"schema": "string", "unit": "string", "build": "dict", "devices": "list", "host": "dict",
           "n_ctx": "int", "type_k": "string", "type_v": "string", "flash_attn": "string"}
_FP_DEV = dict(_FP_FIGS, index = "int", name = "string", kind = "string", backend = "string", draft = "dict")
_FP_HOSTF = dict(_FP_FIGS, name = "string", model_resident = "int", model_mapped_lazy = "int", draft = "dict")

def _fit_tolerance(file_mib):
    """fitparams.Tolerance: 2% of the file, at least 128 MiB."""
    t = file_mib * 2 // 100
    if t < 128:
        t = 128
    return t

def _fp_abs(n):
    if n < 0:
        return -n
    return n

def _fp_clip(s):
    if len(s) > 120:
        return s[:120] + "..."
    return s

def _fp_figs(model, context, compute, output, self, scratch):
    return {"model_mib": model, "context_mib": context, "compute_mib": compute, "output_mib": output,
            "self_mib": self, "scratch_mib": scratch}

def _fp_atoi(s):
    """strconv.Atoi for the text form: None when s is not a whole number."""
    d = s
    neg = False
    if d.startswith("+") or d.startswith("-"):
        neg = d.startswith("-")
        d = d[1:]
    if d == "" or len(d) > 19:
        return None
    n = 0
    for c in d.elems():
        k = "0123456789".find(c)
        if k < 0:
            return None
        n = n * 10 + k
    if neg:
        n = -n
    if n >= _FP_INT_LIMIT or n < -_FP_INT_LIMIT:
        return None
    return n

def _fp_text(out):
    devs = []
    host = None
    hosts = 0
    lines = out.split("\n")
    for n in range(len(lines)):
        line = lines[n].strip()
        if line == "":
            continue
        fields = line.split()
        if len(fields) != 4:
            return (None, "line %d %r: expected a name and three whole numbers, found %d fields" % (n + 1, _fp_clip(line), len(fields)))
        v = []
        for s in fields[1:]:
            k = _fp_atoi(s)
            if k == None or k < 0 or k > _FIT_MAX_MIB:
                return (None, "line %d %r: %r is not a whole number of MiB in 0..%d" % (n + 1, _fp_clip(line), s, _FIT_MAX_MIB))
            v.append(k)
        f = _fp_figs(v[0], v[1], v[2], 0, v[0] + v[1] + v[2], 0)
        if fields[0] == _FIT_HOST:
            hosts += 1
            host = dict(f, resident_mib = 0, lazy_mib = 0, draft = None)
            continue
        devs.append(dict(f, name = fields[0], kind = "", backend = "", draft = None))
    if hosts != 1:
        return (None, "expected exactly one %s line, found %d" % (_FIT_HOST, hosts))
    return ({"devices": devs, "host": host, "lazy_split": False, "build": "", "scratch_known": False,
             "n_ctx": 0, "flash_attn": False, "kv_quant": False}, "")

def _fp_typed(obj, table, where):
    """The decoded JSON's types as the Go decoder reads them: "" or the fault."""
    if obj == None:
        return ""
    if type(obj) != "dict":
        return "%s is a %s, not an object" % (where, type(obj))
    for k in table:
        v = obj.get(k)
        if v == None:
            continue
        if type(v) != table[k]:
            return "%s%s is a %s, not a %s" % (where, k, type(v), table[k])
        if type(v) == "int" and (v >= _FP_INT_LIMIT or v < -_FP_INT_LIMIT):
            return "%s%s %d does not fit an int" % (where, k, v)
    return ""

def _fp_types(o):
    if type(o) != "dict":
        return "the output is a %s, not an object" % type(o)
    checks = [(o, _FP_TOP, "")]
    if _fp_typed(o, _FP_TOP, ""):
        return _fp_typed(o, _FP_TOP, "")
    checks.append((o.get("build"), {"commit": "string"}, "build."))
    for i, d in enumerate(o.get("devices") or []):
        if d != None and type(d) != "dict":
            return "devices[%d] is a %s, not an object" % (i, type(d))
        checks.append((d, _FP_DEV, "devices[%d]." % i))
        if d != None:
            checks.append((d.get("draft"), _FP_FIGS, "devices[%d].draft." % i))
    h = o.get("host")
    checks.append((h, _FP_HOSTF, "host."))
    if type(h) == "dict":
        checks.append((h.get("draft"), _FP_FIGS, "host.draft."))
    for obj, table, where in checks:
        e = _fp_typed(obj, table, where)
        if e:
            return e
    return ""

def _fp_figure(what, name, v):
    if v == None:
        return (0, "%s: no %s figure" % (what, name))
    if v < 0 or v > _FIT_MAX_MIB:
        return (0, "%s: %s %d is not a whole number of MiB in 0..%d" % (what, name, v, _FIT_MAX_MIB))
    return (v, "")

def _fp_figures(what, j):
    v = []
    for name in ["model", "context", "compute", "output", "self"]:
        n, err = _fp_figure(what, name, j.get(name))
        if err:
            return (None, err)
        v.append(n)
    scratch = 0
    if j.get("scratch") != None:
        n, err = _fp_figure(what, "scratch", j["scratch"])
        if err:
            return (None, err)
        scratch = n
    return (_fp_figs(v[0], v[1], v[2], v[3], v[4], scratch), "")

def _fp_self_agrees(what, self, parts, draft):
    total = 0
    for x in parts:
        total += x
    n = len(parts)
    if draft != None:
        total += draft["self_mib"]
        n += 1
    if _fp_abs(self - total) > n:
        return "%s: self %d MiB is not the sum of its parts (%d MiB, within %d)" % (what, self, total, n)
    return ""

def _fp_draft(what, j):
    if j == None:
        return (None, "")
    what += " draft"
    f, err = _fp_figures(what, j)
    if err:
        return (None, err)
    err = _fp_self_agrees(what, f["self_mib"], [f["model_mib"], f["context_mib"], f["compute_mib"], f["output_mib"]], None)
    if err:
        return (None, err)
    return (f, "")

def _fp_commit(s):
    if len(s) < 7 or len(s) > 40:
        return False
    for c in s.lower().elems():
        if "0123456789abcdef".find(c) < 0:
            return False
    return True

def _fp_quant(t):
    return (t or "").strip().lower() not in ["", "f32", "f16", "bf16"]

def _fp_json(o):
    terr = _fp_types(o)
    if terr:
        return (None, "the JSON output cannot be read: " + terr)
    schema = o.get("schema")
    b = o.get("build") or {}
    commit = b.get("commit")
    if schema == None:
        return (None, "the JSON output has no schema")
    if schema != _FIT_SCHEMA:
        return (None, "the JSON output is schema %r, this build reads %r" % (_fp_clip(schema), _FIT_SCHEMA))
    if o.get("unit") != "MiB":
        return (None, "the JSON output's unit is not MiB")
    if commit == None or not _fp_commit(commit):
        return (None, "the JSON output names no build commit")
    if o.get("devices") == None:
        return (None, "the JSON output has no devices")
    h = o.get("host")
    if h == None:
        return (None, "the JSON output has no %s" % _FIT_HOST)
    known = h.get("scratch") != None
    for d in o["devices"]:
        known = known or (d != None and d.get("scratch") != None)
    fa = o.get("flash_attn")
    p = {"lazy_split": True, "build": commit, "n_ctx": max(o.get("n_ctx") or 0, 0), "flash_attn": fa == "enabled" or fa == "on",
         "kv_quant": _fp_quant(o.get("type_k")) or _fp_quant(o.get("type_v")), "scratch_known": known}
    devs = []
    for i, d in enumerate(o["devices"]):
        d = d or {}
        what = "device %d" % (i + 1)
        if d.get("index") == None or d["index"] != i:
            return (None, "%s: index is not %d" % (what, i))
        name = d.get("name")
        if name == None or name.strip() == "":
            return (None, "%s: no name" % what)
        what = "device %d (%s)" % (i + 1, _fp_clip(name))
        f, err = _fp_figures(what, d)
        if err:
            return (None, err)
        dr, err = _fp_draft(what, d.get("draft"))
        if err:
            return (None, err)
        err = _fp_self_agrees(what, f["self_mib"], [f["model_mib"], f["context_mib"], f["compute_mib"], f["output_mib"]], dr)
        if err:
            return (None, err)
        devs.append(dict(f, name = name, kind = d.get("kind") or "", backend = d.get("backend") or "", draft = dr))
    hn = h.get("name")
    if hn != None and hn != _FIT_HOST:
        return (None, "the host entry is named %r, not %s" % (_fp_clip(hn), _FIT_HOST))
    resident, err = _fp_figure(_FIT_HOST, "model_resident", h.get("model_resident"))
    if err:
        return (None, err)
    lazy, err = _fp_figure(_FIT_HOST, "model_mapped_lazy", h.get("model_mapped_lazy"))
    if err:
        return (None, err)
    f, err = _fp_figures(_FIT_HOST, h)
    if err:
        return (None, err)
    if _fp_abs(f["model_mib"] - (resident + lazy)) > 2:
        return (None, "%s: model %d MiB is not model_resident %d + model_mapped_lazy %d" % (_FIT_HOST, f["model_mib"], resident, lazy))
    dr, err = _fp_draft(_FIT_HOST, h.get("draft"))
    if err:
        return (None, err)
    err = _fp_self_agrees(_FIT_HOST, f["self_mib"], [resident, f["context_mib"], f["compute_mib"], f["output_mib"]], dr)
    if err:
        return (None, err)
    p["devices"] = devs
    p["host"] = dict(f, resident_mib = resident, lazy_mib = lazy, draft = dr)
    return (p, "")

def fit_parse(out, devices, model_bytes):
    """fitparams.Parse: (projection, error). out is the tool's text form as a
    string, or the JSON form as probe() returns it (decoded). devices is the
    run's --device list, model_bytes the model file's size. The projection
    has devices (name, kind, backend, model_mib, context_mib, compute_mib,
    output_mib, self_mib, scratch_mib, draft), host (the same figures with
    resident_mib, lazy_mib, draft), lazy_split, build, scratch_known, n_ctx,
    flash_attn and kv_quant; a draft has the six figures."""
    if type(out) == "string":
        if out.strip().startswith("{"):
            return (None, "fit_parse: pass the JSON form as probe() returns it (decoded), not as text")
        p, err = _fp_text(out)
    else:
        p, err = _fp_json(out)
    if err:
        return (None, err)
    if len(p["devices"]) != len(devices):
        return (None, "expected %d device lines (%s), found %d" % (len(devices), ",".join(devices), len(p["devices"])))
    for i, d in enumerate(p["devices"]):
        if d["name"].partition("[")[0] != devices[i]:
            return (None, "device line %d is %s, expected %s" % (i + 1, d["name"], devices[i]))
    if model_bytes <= 0:
        return (None, "the model file's size is not known")
    file_mib = (model_bytes + 524288) // 1048576
    total = p["host"]["model_mib"]
    for d in p["devices"]:
        total += d["model_mib"]
    tol = _fit_tolerance(file_mib)
    above = tol + file_mib * _FIT_DUPLICATE_SHARE_PCT // 100
    if total < file_mib - tol or total > file_mib + above:
        return (None, "the model buffers sum to %d MiB but the model file is %d MiB (outside -%d/+%d MiB)" % (total, file_mib, tol, above))
    return (p, "")

def ckpt_shares(total, models):
    """devCkptShares: each device line's part of total by its model buffers, rounded up."""
    out = [0] * len(models)
    s = 0
    for m in models:
        s += max(m, 0)
    if total <= 0 or s == 0:
        return out
    for i, m in enumerate(models):
        if m > 0:
            v = float(total) * float(m) / float(s)
            out[i] = int(v)
            if float(out[i]) < v:
                out[i] += 1
    return out

def projected_shares(proj, terms, ckpt_total_mib, dequant_cell_bytes):
    """The scheduler's share arithmetic (shareArith): one share per device line
    of proj (fit_parse's projection), in --device order. terms[i] is what the
    core knows of line i's node: runtime_mib and runtime_src ("setting",
    "measured", ...), host_mib (the host process's buffers when the node hosts
    the load on shared memory, else 0) and logged (None, or the line's
    model_mib, context_mib and compute_mib as a load logged them).
    ckpt_total_mib is the device-held checkpoints over all devices;
    dequant_cell_bytes a worker's flash-attention dequant bytes per KV cell.
    A share has model_mib, context_mib, compute_mib, output_mib, self_mib,
    device_mib, scratch_mib, dequant_mib, ckpt_mib, runtime_mib, runtime_src,
    host_mib and share_mib (device + runtime + host)."""
    devs = proj["devices"]
    ckpts = ckpt_shares(ckpt_total_mib, [d["model_mib"] for d in devs])
    out = []
    for i, d in enumerate(devs):
        t = terms[i]
        dr = d.get("draft")
        device = d["self_mib"]
        if device <= 0:
            device = d["model_mib"] + d["context_mib"] + d["compute_mib"]
        s = {"model_mib": d["model_mib"], "context_mib": d["context_mib"], "compute_mib": d["compute_mib"],
             "output_mib": d["output_mib"], "self_mib": 0, "device_mib": device, "scratch_mib": 0, "dequant_mib": 0,
             "ckpt_mib": 0, "runtime_mib": t["runtime_mib"], "runtime_src": t["runtime_src"], "host_mib": 0}
        if proj["scratch_known"]:
            s["scratch_mib"] = d["scratch_mib"]
            if dr != None:
                s["scratch_mib"] += dr["scratch_mib"]
            if d["backend"] == "RPC":
                if proj["flash_attn"] and proj["kv_quant"] and proj["n_ctx"] > 0:
                    s["dequant_mib"] = (proj["n_ctx"] * dequant_cell_bytes + 1048575) // 1048576 + 1
            elif t["runtime_src"] == "setting":
                # a device in the host process: its scratch is reported, so the
                # setting gives way to what the scratch leaves out
                s["runtime_mib"] = 0
                s["runtime_src"] = "local_backend_default"
                if d["backend"] == "CUDA":
                    s["runtime_mib"] = _CUDA_CONTEXT_MIB
                    if dr != None:
                        s["runtime_mib"] += _CUDA_CONTEXT_MIB
        if proj["lazy_split"]:
            s["self_mib"] = d["self_mib"]
        l = t.get("logged")
        if l != None:
            s["model_mib"] = l["model_mib"]
            s["context_mib"] = l["context_mib"]
            s["compute_mib"] = l["compute_mib"]
            s["self_mib"] = 0
            s["device_mib"] = l["model_mib"] + l["context_mib"] + l["compute_mib"] + d["output_mib"]
        s["host_mib"] = t["host_mib"]
        s["ckpt_mib"] = ckpts[i]
        s["device_mib"] += s["scratch_mib"] + s["dequant_mib"] + s["ckpt_mib"]
        s["share_mib"] = s["device_mib"] + s["runtime_mib"] + s["host_mib"]
        out.append(s)
    return out

# ---- Part 5: the projection as a probe with helpers ----
#
# The Go projection pass (scheduler projpass.go) launches an rpc-server on
# every node of a hosted placement, runs llama-fit-params against them,
# then stops them. A script does the same with probe(..., helpers=[...]):
# _projection_input is the tool's run, checked against the Go pass's
# (projection.go projectionInput) over every hosted run of the scheduler's
# tests.

_FIT_PARAMS = "llama-fit-params"

def _projection_input(prof, cl, pl, host, host_last, addrs, model_arg):
    """The llama-fit-params run of prof on pl, hosted on pl's node host, with
    node i's rpc-server at addrs[i] (addr() of its helper in a plan): the
    tool's arguments (without the program; the model as model_arg, which
    is {file:<model>} in a probe), devices (the --device list: the tool's line order),
    order (line i is placement node order[i]) and hosted_at (the host's
    line). (input, error).
    The Go pass also sets the host child's environment (no CUDA device, how
    workers read their files); a probe has none, and the tool needs neither:
    it opens only the devices it is given and loads no tensors."""
    nodes = pl["nodes"]
    if len(addrs) != len(nodes):
        return (None, "instance: %d rpc addresses for %d nodes" % (len(addrs), len(nodes)))
    q = dict(pl)
    q["nodes"] = []
    for i, n in enumerate(nodes):
        m = dict(n)
        m["addr"] = addrs[i]
        q["nodes"].append(m)
    argv, devices, order, err = project_args_hosted(prof, q, host, host_last, _opt(cl, "host_no_mmap", False), cl, _FIT_PARAMS)
    if err:
        return (None, err)
    args = list(argv[1:])
    for i in range(len(args) - 1):
        if args[i] == "--model":
            args[i + 1] = model_arg
    return ({"args": args, "devices": devices, "order": order, "hosted_at": order.index(host)}, "")

def _fill_shares(fill, shares):
    """fillShares: the fill reserve spread over the shares (placement
    order) by their projected context buffers, else by their model
    buffers, else evenly; whole on one share. Rounded up."""
    n = len(shares)
    if fill <= 0 or n == 0:
        return [0] * n
    if n == 1:
        return [fill]
    key = "context_mib"
    total = 0
    for s in shares:
        total += max(s[key], 0)
    if total == 0:
        key = "model_mib"
        for s in shares:
            total += max(s[key], 0)
    if total == 0:
        return [(fill + n - 1) // n] * n
    return [(fill * max(s[key], 0) + total - 1) // total for s in shares]

def _reserved_needs(shares, host, host_extra, fill, peaks, shared, margin_measured_mib):
    """reservedShares of a llama profile: what each node of a placement is
    charged, from projected_shares' shares put in placement order. host is
    the host's index (-1 for none) and host_extra what its process adds
    beside its device (host_overhead_mib on a shared-memory node and the
    counted host-memory term); fill the load's fill reserve; peaks None, or
    a stored peak per node (one above share + fill counts whole); shared[i]
    whether node i's device memory is its system memory. Each result has
    basis (projected or peak), weights_mib, context_mib, host_mib, fill_mib,
    total_mib, margin_mib and margin_rule."""
    fills = _fill_shares(fill, shares)
    out = []
    for i, s in enumerate(shares):
        share = s["share_mib"]
        hm = 0
        if i == host:
            hm = s["host_mib"] + host_extra
            share += host_extra
        f = fills[i]
        basis = "projected"
        if peaks != None and peaks[i] > share + f:
            share, f, basis = peaks[i], 0, "peak"
        w = min(s["model_mib"], share)
        r = {"basis": basis, "weights_mib": w, "context_mib": share - w, "host_mib": hm, "fill_mib": f, "total_mib": share + f,
             "margin_mib": 0, "margin_rule": "dedicated memory: no per-node margin"}
        if shared[i]:
            r["margin_rule"] = "margin_measured_mib"
            r["margin_mib"] = max(margin_measured_mib, 0)
        out.append(r)
    return out

def _projected_needs(proj, inp, terms, shared, ckpt_total_mib, dequant_cell_bytes, fill, host_extra, peaks, margin_measured_mib):
    """(needs, shares): what each node of the placement is charged
    (_reserved_needs) and the shares it comes from (projected_shares), both in
    placement order, from proj, fit_parse's reading of the run inp
    (_projection_input). terms[i] is placement node i's runtime_mib,
    runtime_src and logged (as projected_shares takes them, without
    host_mib: the host's line gets projected_host_mib_on on a shared-memory
    node); shared[i] whether node i's device memory is its system memory.
    The other arguments are _reserved_needs' and projected_shares'."""
    order = inp["order"]
    n = len(order)
    dev_terms = []
    for i in range(n):
        j = order[i]
        t = terms[j]
        hm = 0
        if i == inp["hosted_at"] and shared[j]:
            hm = projected_host_mib_on({}, {}, proj, True, 0)
        dev_terms.append({"runtime_mib": t["runtime_mib"], "runtime_src": t["runtime_src"], "host_mib": hm, "logged": t.get("logged")})
    s = projected_shares(proj, dev_terms, ckpt_total_mib, dequant_cell_bytes)
    shares = [None] * n
    for i in range(n):
        shares[order[i]] = s[i]
    return (_reserved_needs(shares, order[inp["hosted_at"]], host_extra, fill, peaks, shared, margin_measured_mib), shares)

def probe_needs(eng, fleet, prof, cl, pl, terms = {}, n_layer = 0, worker = "rpc-server"):
    """_projected_needs of prof on pl, hosted on pl's first node, measured now
    as the Go projection pass does it: llama-fit-params run as a probe
    against one helper rpc-server per node of pl (named p1, p2, ...), one
    node or more. None while the probe runs; else (needs, shares). It
    launches nothing: what is made of the figures is the script's.

    The helpers get no model folder, also with worker_model_dir on: the tool
    loads no tensors, and the Go pass gives its workers none either.

    terms gives what the core knows and a script does not; leaving one out
    takes the Go path's figure with nothing measured: runtime (a list per
    placement node of runtime_mib, runtime_src and logged; default
    device_overhead_mib, "setting"), host_term_mib (the counted host memory;
    0), ckpt_total_mib (0.0), dequant_cell_bytes (4096), peaks (None). The
    fill reserve, host_overhead_mib and the margin come from cl as in the Go
    path."""
    nodes = pl["nodes"]
    if len(nodes) == 0:
        fail("instance: placement has no nodes")
    helpers = []
    addrs = []
    for i, n in enumerate(nodes):
        name = "p%d" % (i + 1)
        helpers.append(role(fleet.node(n["id"]), eng, program = worker, name = name, args = ["--host", BIND, "--port", PORT]))
        addrs.append(addr(name))
    inp, err = _projection_input(prof, cl, pl, 0, host_device_last(prof, cl, pl, n_layer), addrs, "{file:%s}" % prof["model"])
    if err:
        fail(err)
    out = probe(eng, _FIT_PARAMS, inp["args"], helpers = helpers, wait = False)
    if out == None:
        return None
    proj, err = fit_parse(out, inp["devices"], model_bytes(files.path(prof["model"])))
    if err:
        fail(err)
    shared = [fleet.node(n["id"]).shared_memory for n in nodes]
    runtime = terms.get("runtime")
    if runtime == None:
        rt = max(_opt(cl, "device_overhead_mib", 0), 0)
        runtime = [{"runtime_mib": rt, "runtime_src": "setting", "logged": None} for n in nodes]
    host_extra = terms.get("host_term_mib", 0)
    if shared[0]:
        host_extra += max(_opt(cl, "host_overhead_mib", 0), 0)
    needs, shares = _projected_needs(proj, inp, runtime, shared, terms.get("ckpt_total_mib", 0.0), terms.get("dequant_cell_bytes", 4096),
                                     fill_reserve_mib(prof, cl), host_extra, terms.get("peaks"), _opt(cl, "margin_measured_mib", 0))
    # what the host process takes of its machine, also where the node's
    # device memory is its own and total_mib holds none of it
    needs[0]["host_process_mib"] = projected_host_mib_on(prof, cl, proj, shared[0], 0)
    return needs, shares
