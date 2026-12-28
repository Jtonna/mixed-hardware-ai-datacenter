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
#         kind ("llama", the default); for place_args also force_nodes,
#         allow_tiers, max_nodes
#   cl    the cluster settings the llama path reads: server_bin, models_dir,
#         local_device, cache_ram_mib, ctx_checkpoints,
#         checkpoint_near_min_step, ctx_checkpoints_device, host_device_first,
#         host_no_mmap, node_host_cache_ram_mib, worker_model_dir; for
#         place_args also max_pool, min_share_mib, fill_reserve_kib_per_token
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
# helpers). Part 2 holds the rest of the Go code's ports (llama on the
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
    addrs = []
    for i in range(1, len(nodes)):
        name = "w%d" % i
        n = nodes[i]
        roles.append(role(fleet.node(n["id"]), eng, program = worker, name = name,
                          args = worker_args(cl), needs = needs.get(n["id"], mem()),
                          files = worker_files(cl)))
        addrs.append(addr(name))
    hn = fleet.node(nodes[0]["id"])
    own = ""
    if len(hn.devices) > 0:
        own = hn.devices[0].name
    args, env, err = host_args(prof, cl, pl, model, own, addrs, n_layer)
    if err:
        fail(err)
    host = role(hn, eng, program = server, name = "host", serves = True, args = args, env = env,
                needs = needs.get(nodes[0]["id"], mem()))
    return [host] + roles

# The cluster settings the Go path refuses below zero (config validateDefaults:
# "defaults: <key>: must not be negative"); 0 is allowed for each. The bools
# have no rule beyond their type.
NOT_NEGATIVE = ["node_host_cache_ram_mib", "ctx_checkpoints", "checkpoint_near_min_step", "ctx_checkpoints_device"]

def cluster_settings(defaults):
    """The cluster settings a script uses: for each key of defaults (the
    script's own table, CL), the value of engine_settings("llama") when it
    has the key, else the default. A value of the wrong type fails (a bool
    for a bool, a whole number for an int, a string for a string), and so
    does a value the Go settings refuse (a negative value of a key in
    NOT_NEGATIVE: --cache-ram -1 would mean no limit). Keys of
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

# ---- a fleet.place answer as a placement ----
#
# fleet.place answers with nodes in device order, each with its budget_mib
# and its steady split share split_mib (0 when there is none). Core knows
# nothing of llama.cpp's --tensor-split: the library turns the answer into
# the placement the functions above read, adding what only it knows (a
# tensor split set by hand or forced, the host and its reserve), and
# formats the value itself.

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
