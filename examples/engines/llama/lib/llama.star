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
NOT_NEGATIVE = ["node_host_cache_ram_mib", "ctx_checkpoints", "checkpoint_near_min_step", "ctx_checkpoints_device",
                "fill_reserve_kib_per_token"]

# The upper bounds of validateDefaults ("defaults: <key>: must be at most
# <n>, got <v>").
AT_MOST = {"fill_reserve_kib_per_token": 1024}

def cluster_settings(defaults):
    """The cluster settings a script uses: for each key of defaults (the
    script's own table, CL), the value of engine_settings("llama") when it
    has the key, else the default. A value of the wrong type fails (a bool
    for a bool, a whole number for an int, a string for a string), and so
    does a value the Go settings refuse (a negative value of a key in
    NOT_NEGATIVE: --cache-ram -1 would mean no limit; one above its bound
    in AT_MOST). Keys of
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
        if k in AT_MOST and v > AT_MOST[k]:
            fail("engine_settings llama %s: must be at most %d, got %d" % (k, AT_MOST[k], v))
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

# ---- the host of an auto-hosted load (scheduler hostauto.go) ----
#
# Which node runs llama-server for a profile whose host is chosen at load
# time: a placed node that can host, else an idle node added as the host,
# else the scheduler's machine. The memory figures each candidate is held
# to (its memory rows, the host's projected RAM, the host weight's
# reserve, a balanced split) are llama.cpp projections and Go reservation
# rules that the library planner computes; here they are the callbacks of
# fig, so the choice itself is proven against Go before they are ported:
#
#   fig.reserve(hp, q)        the host's weight reserve: its host process
#                             plus the output layer, for a split from the
#                             budgets (MiB)
#   fig.rows(hp, q)           {"ok", "rows", "pending", "can_wait"}: the
#                             memory rows of hp on q, host first (each:
#                             node, remains_mib, host_overhead_mib,
#                             host_overhead_source, free_now_mib,
#                             weights_mib); pending: a projection of q is
#                             due; can_wait: a pass can run for it now
#   fig.ram(hp, q)            the host process's system RAM on a discrete
#                             host (projected host buffers), None without
#                             a projection
#   fig.balanced(hp, q, rows) the split with equal room after all charges,
#                             None when there is none
#
# nodes are fleet.nodes() (each: id, name, capabilities, shared_memory,
# free_device_mib, free_ram_mib, held_by); cl has auto_host, agents,
# server_off and server_name.

# HOST_RESERVE_MIB is the system RAM a discrete-GPU host keeps for
# checkpoints and the prompt cache besides its input layer.
HOST_RESERVE_MIB = 4096

# HOST_PROJECTION_PENDING is the reason a load waits for the projection of
# a placement hosted on a node, instead of falling back to the server.
HOST_PROJECTION_PENDING = "waiting for llama.cpp's projection of the placement hosted on a node"

def auto_host(prof, cl):
    """autoHost: the profile's host is chosen at load time. prof: kind,
    host (the word written: "node", "server" or ""), force_nodes."""
    if not _opt(cl, "agents", False) or _opt(prof, "kind", "llama") != "llama":
        return False
    word = _opt(prof, "host", "")
    force = _opt(prof, "force_nodes", [])
    if word == "node":
        return len(force) == 0
    if word == "server":
        return False
    if len(force) == 1:
        return False
    return _opt(cl, "auto_host", False)

def _front(s, i):
    if i < 0 or i >= len(s):
        return list(s)
    return [s[i]] + s[:i] + s[i + 1:]

def hosted_copy(prof, node):
    """hostedCopy: prof hosted on node (a fleet node): host "node", and a
    forced profile lists that node first, its tensor_split weight moved the
    same way."""
    q = dict(prof)
    q["host"] = "node"
    force = _opt(prof, "force_nodes", [])
    if not force:
        return q
    j = -1
    for i, f in enumerate(force):
        if f == node.id or f == node.name:
            j = i
            break
    q["force_nodes"] = _front(force, j)
    split = _opt(prof, "tensor_split", [])
    if len(split) == len(force):
        q["tensor_split"] = _front(split, j)
    return q

def _host_before(a, b):
    """The host candidates' order (hostauto.go): the most room first; two
    discrete-GPU candidates with RAM room compare it, then the GPU room."""
    if a["ram_room"] > 0 and b["ram_room"] > 0:
        if a["ram_room"] == b["ram_room"]:
            return b["gpu_room"] - a["gpu_room"]
        return b["ram_room"] - a["ram_room"]
    return b["room"] - a["room"]

def _sort_hosts(cands):
    """Go's slices.SortStableFunc as it runs on up to 20 elements (one
    insertion-sorted block); the order above is not a strict weak order
    for mixed ties, so the algorithm matters."""
    out = list(cands)
    for i in range(1, len(out)):
        j = i
        for _ in range(i):
            if j <= 0 or _host_before(out[j], out[j - 1]) >= 0:
                break
            out[j - 1], out[j] = out[j], out[j - 1]
            j -= 1
    return out

def _short_worker(rows):
    for r in rows:
        if r["remains_mib"] < 0:
            return (r["node"], -r["remains_mib"])
    return ("", 0)

def _ram_room(node, need):
    """(room, reason) of a discrete host's system RAM: free RAM less the
    host process and HOST_RESERVE_MIB."""
    avail = node.free_ram_mib
    if avail == -1:
        return (0, "%s cannot host (system RAM unknown)" % node.name)
    room = avail - need - HOST_RESERVE_MIB
    if room < 0:
        return (room, "%s has %d MiB RAM free, needs %d MiB (projected host buffers %d + %d reserve)" % (node.name, avail, need + HOST_RESERVE_MIB, need, HOST_RESERVE_MIB))
    return (room, "")

def _can_host(node):
    return "host_launch" in node.capabilities

def _node_id(n):
    return n.id

def _placed_hosts(prof, pl, nodes, fig):
    """hostCands: every placed node of pl as a host of prof. (cands, nots,
    why): why is non-empty when no node's room can be checked."""
    by_id = {n.id: n for n in nodes}
    cands, nots = [], []
    for i, pn in enumerate(pl["nodes"]):
        n = by_id.get(pn["id"])
        if n == None:
            nots.append("%s cannot host (not a node the script sees)" % pn["id"])
            continue
        if not _can_host(n):
            nots.append("%s cannot host (its agent does not advertise host_launch)" % n.name)
            continue
        q = dict(pl)
        q["nodes"] = _front(pl["nodes"], i)
        if len(pl["tensor_split"]) == len(pl["nodes"]):
            q["tensor_split"] = _front(pl["tensor_split"], i)
        q["host"] = n.id
        hp = hosted_copy(prof, n)
        if len(q["tensor_split"]) == 0 and len(_opt(hp, "tensor_split", [])) == 0:
            q["host_reserve_mib"] = fig.reserve(hp, q)
        got = fig.rows(hp, q)
        if not got["ok"]:
            if got["pending"]:
                return ([], [], HOST_PROJECTION_PENDING)
            return ([], [], "the memory need is not known, so no node's room for the host can be checked")
        rows = got["rows"]
        r = rows[0]
        if r["remains_mib"] < 0:
            nots.append("%s has no room for the host (short by %d MiB with the host process's %d MiB (%s) and the margin)" % (n.name, -r["remains_mib"], r["host_overhead_mib"], r["host_overhead_source"]))
            continue
        w, short = _short_worker(rows[1:])
        if short > 0:
            nots.append("%s as host leaves %s short by %d MiB (its share grows when the host's shrinks for the host process's %d MiB (%s))" % (n.name, w, short, r["host_overhead_mib"], r["host_overhead_source"]))
            continue
        cand = {"pl": q, "prof": hp, "id": n.id, "name": n.name, "room": r["remains_mib"], "overhead": r["host_overhead_mib"], "ram_room": 0, "gpu_room": 0, "share": 0}
        if not n.shared_memory:
            need = fig.ram(hp, q)
            if need != None:
                room, why = _ram_room(n, need)
                if why:
                    nots.append(why)
                    continue
                cand["room"], cand["ram_room"], cand["gpu_room"] = room, room, r["free_now_mib"]
        cands.append(cand)
    return (cands, nots, "")

def _extra_hosts(prof, pl, nodes, nots, fig):
    """extraHostCands: idle nodes outside pl that can host, with pl's nodes
    as workers and the split worked out again from the budgets. (cands,
    reasons, pending); reasons begin with nots; pending are the nodes whose
    hosted layout waits for its projection."""
    placed = {pn["id"]: True for pn in pl["nodes"]}
    budget = {n.id: n.free_device_mib for n in nodes}
    reasons = list(nots)
    cands, pending = [], []
    cap = _opt(prof, "max_nodes", 0)
    for n in sorted(nodes, key = _node_id):
        if placed.get(n.id) or n.local:
            continue
        if n.held_by != "":
            reasons.append("%s is busy with another instance" % n.name)
            continue
        if not _can_host(n):
            reasons.append("%s cannot host (its agent does not advertise host_launch)" % n.name)
            continue
        if cap > 0 and len(pl["nodes"]) + 1 > cap:
            reasons.append("%s: not added as the host: the profile's max_nodes %d allows at most %d nodes (the host and every worker counted), this placement needs %d" % (n.name, cap, cap, len(pl["nodes"]) + 1))
            continue
        if len(_opt(prof, "tensor_split", [])) > 0:
            reasons.append("%s: forced split present, extra host not offered" % n.name)
            continue
        q = dict(pl)
        q["tensor_split"] = []
        q["nodes"] = [{"id": n.id, "addr": "", "local": False, "budget_mib": n.free_device_mib, "split_mib": 0}]
        for pn in pl["nodes"]:
            w = dict(pn)
            w["split_mib"] = 0
            if pn["id"] in budget:
                w["budget_mib"] = budget[pn["id"]]
            q["nodes"].append(w)
        hp = hosted_copy(prof, n)
        q["host"] = n.id
        q["host_reserve_mib"] = fig.reserve(hp, q)
        got = fig.rows(hp, q)
        if not got["ok"]:
            if got["can_wait"]:
                pending.append(n.id)
                reasons.append("%s: waiting for llama.cpp's projection of the layout it hosts" % n.name)
            elif got["pending"]:
                reasons.append("%s: no free nodes to project the layout it hosts" % n.name)
            else:
                reasons.append("%s: need unknown, cannot check room" % n.name)
            continue
        rows = got["rows"]
        w = fig.balanced(hp, q, rows)
        if w != None:
            qb = dict(q)
            qb["tensor_split"] = w
            gb = fig.rows(hp, qb)
            if gb["ok"]:
                if _min_remains(gb["rows"]) > _min_remains(rows):
                    q, rows = qb, gb["rows"]
            elif gb["can_wait"]:
                pending.append(n.id)
                reasons.append("%s: waiting for llama.cpp's projection of the layout it hosts" % n.name)
                continue
        r = rows[0]
        if r["remains_mib"] < 0:
            reasons.append("%s has no room for host (short by %d MiB)" % (n.name, -r["remains_mib"]))
            continue
        wn, short = _short_worker(rows[1:])
        if short > 0:
            reasons.append("%s as host leaves %s short by %d MiB" % (n.name, wn, short))
            continue
        cand = {"pl": q, "prof": hp, "id": n.id, "name": n.name, "room": r["remains_mib"], "overhead": r["host_overhead_mib"], "ram_room": 0, "gpu_room": 0, "share": r["weights_mib"]}
        if not n.shared_memory:
            need = fig.ram(hp, q)
            if need != None:
                room, why = _ram_room(n, need)
                if why:
                    reasons.append(why)
                    continue
                cand["room"], cand["ram_room"], cand["gpu_room"] = room, room, r["free_now_mib"]
        cands.append(cand)
    return (cands, reasons, pending)

def _min_remains(rows):
    m = None
    for r in rows:
        if m == None or r["remains_mib"] < m:
            m = r["remains_mib"]
    return m

def _chosen(k, why):
    return {"prof": k["prof"], "pl": k["pl"], "node": k["id"], "room": k["room"], "overhead": k["overhead"], "refused": "", "why": why}

def choose_host_as(prof, cl, pl, nodes, fig):
    """chooseHostAs on the plan path (no reservation gate): the host of
    prof's load on pl. A dict: prof and pl (the hosted copy and its
    placement, host first, or as given), node (the host's id, "" for the
    scheduler's machine), why, refused (non-empty: the load must not
    start), room and overhead."""
    out = {"prof": prof, "pl": pl, "node": "", "why": "", "refused": "", "room": 0, "overhead": 0}
    if not auto_host(prof, cl):
        return out
    off = _opt(cl, "server_off", False)
    server_name = _opt(cl, "server_name", "the scheduler's machine")
    why = ""
    if len(pl["nodes"]) == 0:
        why = "no node is placed"
    for pn in pl["nodes"]:
        if pn["local"]:
            why = "the placement uses the scheduler's machine, whose device only its own llama-server can use"
            break
    if not why:
        cands, nots, why = _placed_hosts(prof, pl, nodes, fig)
        if why == HOST_PROJECTION_PENDING:
            out["refused"] = why
            return out
    if not why:
        ordered = _sort_hosts(cands)
        if ordered:
            k = ordered[0]
            return _chosen(k, "hosted on %s: it offers host_launch and keeps %d MiB after its share, the host process (%d MiB) and the margin" % (k["name"], k["room"], k["overhead"]))
        extra, reasons, _ = _extra_hosts(prof, pl, nodes, nots, fig)
        if extra:
            k = _sort_hosts(extra)[0]
            return _chosen(k, "hosted on %s: no placed node can host (%s); it keeps %d MiB" % (k["name"], "; ".join(reasons), k["room"]))
        if off:
            out["why"] = "none of the placed nodes or extra hosts can host: " + "; ".join(reasons)
            out["refused"] = out["why"]
            return out
        why = "no placed node can host: " + "; ".join(reasons)
    if off:
        out["refused"] = "server is off and cannot host: " + why
        return out
    out["why"] = "hosted on " + server_name + ": " + why
    return out

# ---- the fewest stages and max_nodes on the host choice (stages.go, maxnodes.go) ----

# STAGE_REASONS bounds the host reasons fewer_stages shows per set.
STAGE_REASONS = 4

# STAGE_WAIT_BOUND is the longest the scheduler waits for one hosted
# layout's projection before deciding without that host (stages.go
# stageWaitBound), as the reasons name it. The library keeps no clock
# between runs: a layout that waits keeps the set waiting.
STAGE_WAIT_BOUND = "3m0s"

def _shared_nodes(pl, by_id):
    n = 0
    for pn in pl["nodes"]:
        f = by_id.get(pn["id"])
        if f != None and f.shared_memory:
            n += 1
    return n

def _stage_before(a, b, by_id):
    d = _shared_nodes(a["pl"], by_id) - _shared_nodes(b["pl"], by_id)
    if d != 0:
        return d
    return _host_before(a, b)

def _sort_stages(cands, by_id):
    out = list(cands)
    for i in range(1, len(out)):
        j = i
        for _ in range(i):
            if j <= 0 or _stage_before(out[j], out[j - 1], by_id) >= 0:
                break
            out[j - 1], out[j] = out[j], out[j - 1]
            j -= 1
    return out

def _cut_reasons(reasons):
    if len(reasons) > STAGE_REASONS:
        return reasons[:STAGE_REASONS] + ["and %d more" % (len(reasons) - STAGE_REASONS)]
    return reasons

def fewer_stages(prof, cl, pl, ch, nodes, fig):
    """fewerStages: the set with the fewest nodes that fits, a node outside
    it added as the host (and, at the same stage count, one with fewer
    shared-memory nodes than a set hosted on its own shared-memory node).
    ch is the host choice on pl; it is returned when no smaller set fits.
    fig.need(prof) is the profile's need before the margin (0 when not
    known)."""
    stages = len(ch["pl"]["nodes"])
    if ch["refused"] or ch["node"] == "" or stages < 3 or _opt(prof, "force_nodes", []) or _opt(prof, "tensor_split", []):
        return ch
    by_id = {n.id: n for n in nodes}
    def budget(pn):
        f = by_id.get(pn["id"])
        if f != None:
            return f.free_device_mib
        return pn["budget_mib"]
    keyed = sorted([(-budget(pn), pn["id"], i) for i, pn in enumerate(pl["nodes"])])
    workers = [pl["nodes"][k[2]] for k in keyed]
    need = fig.need(prof)
    got = fig.rows(ch["prof"], ch["pl"])
    if got["ok"]:
        proj = 0
        for r in got["rows"]:
            proj += r["weights_mib"] + r["context_mib"]
        if proj > 0 and (need == 0 or proj < need):
            need = proj
    in_pl = {pn["id"]: True for pn in pl["nodes"]}
    outside = 0
    for n in nodes:
        if not n.local and not in_pl.get(n.id):
            outside = max(outside, n.free_device_mib)
    ch_shared = _shared_nodes(ch["pl"], by_id)
    equal = in_pl.get(ch["node"], False) and ch_shared > 0
    notes = []
    total = 0
    for w in range(1, len(workers) + 1):
        if not (w + 1 < stages or (equal and w + 1 == stages)):
            break
        same = w + 1 == stages
        total += budget(workers[w - 1])
        host_max = outside
        if w < len(workers):
            host_max = max(host_max, budget(workers[w]))
        if total + host_max < need:
            notes.append("%d workers: budgets %d MiB with the largest host's %d are below the need %d" % (w, total, host_max, need))
            continue
        q = dict(pl)
        q["host"] = ""
        q["nodes"] = list(workers[:w])
        cands, reasons, pending = _extra_hosts(prof, q, nodes, [], fig)
        if pending:
            out = dict(ch)
            out["refused"] = "%s (%d of the hosts beside %d workers; at most %s each)" % (HOST_PROJECTION_PENDING, len(pending), w, STAGE_WAIT_BOUND)
            return out
        if not cands:
            names = [by_id[pn["id"]].name if pn["id"] in by_id else pn["id"] for pn in q["nodes"]]
            notes.append("%d workers (%s): no host fits: %s" % (w, ", ".join(names), "; ".join(_cut_reasons(reasons))))
            continue
        cands = _sort_stages(cands, by_id)
        if same:
            kept = [k for k in cands if _shared_nodes(k["pl"], by_id) < ch_shared]
            if not kept:
                notes.append("%d workers beside another host: no host with fewer than %d shared-memory nodes fits" % (w, ch_shared))
                continue
            cands = kept
        best = cands[0]
        others = ["%s (%d shared-memory nodes, keeps %d MiB)" % (k["name"], _shared_nodes(k["pl"], by_id), k["room"]) for k in cands[1:]]
        reasons = _cut_reasons(reasons)
        why = "hosted on %s with %d workers: the fewest stages that fit (%d nodes instead of %d), %d of them shared-memory; its share is %d MiB and it keeps %d MiB" % (
            best["name"], w, w + 1, stages, _shared_nodes(best["pl"], by_id), best["share"], best["room"])
        if same:
            why = "hosted on %s with %d workers: as many stages as the placed set (%d nodes) with fewer shared-memory nodes (%d instead of %d); its share is %d MiB and it keeps %d MiB" % (
                best["name"], w, w + 1, _shared_nodes(best["pl"], by_id), ch_shared, best["share"], best["room"])
        if others:
            why += "; other hosts that fit: " + ", ".join(others)
        if reasons:
            why += "; not: " + "; ".join(reasons)
        return _chosen(best, why)
    out = dict(ch)
    if notes:
        out["why"] = ch["why"] + "; fewer stages not possible: " + "; ".join(notes)
    return out

def _over_cap(prof, n):
    cap = _opt(prof, "max_nodes", 0)
    if cap <= 0 or n <= cap:
        return ""
    return "the profile's max_nodes %d allows at most %d nodes (the host and every worker counted), this placement needs %d" % (cap, cap, n)

def cap_host_choice(prof, ch):
    """capHostChoice: ch refused when its placement has more nodes than
    the profile's max_nodes."""
    if ch["refused"]:
        return ch
    why = _over_cap(prof, len(ch["pl"]["nodes"]))
    if not why:
        return ch
    out = dict(ch)
    out["refused"] = "max_nodes: " + why
    out["why"] = out["refused"]
    return out

def choose_host(prof, cl, pl, nodes, fig):
    """chooseHost on the plan path: choose_host_as, the fewest stages, held
    to max_nodes; when the cap alone kept an outside host from being tried
    (an automatic profile without a forced split), the choice is made
    again as if there were no cap and taken when it keeps to it."""
    ch = cap_host_choice(prof, fewer_stages(prof, cl, pl, choose_host_as(prof, cl, pl, nodes, fig), nodes, fig))
    if not ch["refused"] or _opt(prof, "max_nodes", 0) <= 0 or _opt(prof, "force_nodes", []) or _opt(prof, "tensor_split", []):
        return ch
    if ": not added as the host: " not in ch["refused"]:
        return ch
    u = dict(prof)
    u["max_nodes"] = 0
    alt = fewer_stages(u, cl, pl, choose_host_as(u, cl, pl, nodes, fig), nodes, fig)
    if alt["refused"] or _over_cap(prof, len(alt["pl"]["nodes"])):
        return ch
    alt = dict(alt)
    q = dict(alt["prof"])
    q["max_nodes"] = _opt(prof, "max_nodes", 0)
    alt["prof"] = q
    return alt
