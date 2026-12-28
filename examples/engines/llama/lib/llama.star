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

# ---- Part 3: the projection's arithmetic (R6) ----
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

FIT_SCHEMA = "potluck-fit/1"
FIT_MAX_MIB = 1048576
FIT_DUPLICATE_SHARE_PCT = 25
FIT_HOST = "Host"
CUDA_CONTEXT_MIB = 66
_FP_INT_LIMIT = 9223372036854775808

_FP_FIGS = {"model": "int", "context": "int", "compute": "int", "output": "int", "self": "int", "scratch": "int"}
_FP_TOP = {"schema": "string", "unit": "string", "build": "dict", "devices": "list", "host": "dict",
           "n_ctx": "int", "type_k": "string", "type_v": "string", "flash_attn": "string"}
_FP_DEV = dict(_FP_FIGS, index = "int", name = "string", kind = "string", backend = "string", draft = "dict")
_FP_HOSTF = dict(_FP_FIGS, name = "string", model_resident = "int", model_mapped_lazy = "int", draft = "dict")

def fit_tolerance(file_mib):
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
            if k == None or k < 0 or k > FIT_MAX_MIB:
                return (None, "line %d %r: %r is not a whole number of MiB in 0..%d" % (n + 1, _fp_clip(line), s, FIT_MAX_MIB))
            v.append(k)
        f = _fp_figs(v[0], v[1], v[2], 0, v[0] + v[1] + v[2], 0)
        if fields[0] == FIT_HOST:
            hosts += 1
            host = dict(f, resident_mib = 0, lazy_mib = 0, draft = None)
            continue
        devs.append(dict(f, name = fields[0], kind = "", backend = "", draft = None))
    if hosts != 1:
        return (None, "expected exactly one %s line, found %d" % (FIT_HOST, hosts))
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
    if v < 0 or v > FIT_MAX_MIB:
        return (0, "%s: %s %d is not a whole number of MiB in 0..%d" % (what, name, v, FIT_MAX_MIB))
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
    if schema != FIT_SCHEMA:
        return (None, "the JSON output is schema %r, this build reads %r" % (_fp_clip(schema), FIT_SCHEMA))
    if o.get("unit") != "MiB":
        return (None, "the JSON output's unit is not MiB")
    if commit == None or not _fp_commit(commit):
        return (None, "the JSON output names no build commit")
    if o.get("devices") == None:
        return (None, "the JSON output has no devices")
    h = o.get("host")
    if h == None:
        return (None, "the JSON output has no %s" % FIT_HOST)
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
    if hn != None and hn != FIT_HOST:
        return (None, "the host entry is named %r, not %s" % (_fp_clip(hn), FIT_HOST))
    resident, err = _fp_figure(FIT_HOST, "model_resident", h.get("model_resident"))
    if err:
        return (None, err)
    lazy, err = _fp_figure(FIT_HOST, "model_mapped_lazy", h.get("model_mapped_lazy"))
    if err:
        return (None, err)
    f, err = _fp_figures(FIT_HOST, h)
    if err:
        return (None, err)
    if _fp_abs(f["model_mib"] - (resident + lazy)) > 2:
        return (None, "%s: model %d MiB is not model_resident %d + model_mapped_lazy %d" % (FIT_HOST, f["model_mib"], resident, lazy))
    dr, err = _fp_draft(FIT_HOST, h.get("draft"))
    if err:
        return (None, err)
    err = _fp_self_agrees(FIT_HOST, f["self_mib"], [resident, f["context_mib"], f["compute_mib"], f["output_mib"]], dr)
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
    tol = fit_tolerance(file_mib)
    above = tol + file_mib * FIT_DUPLICATE_SHARE_PCT // 100
    if total < file_mib - tol or total > file_mib + above:
        return (None, "the model buffers sum to %d MiB but the model file is %d MiB (outside -%d/+%d MiB)" % (total, file_mib, tol, above))
    return (p, "")

def dev_ckpt_shares(total, models):
    """devCkptShares: each device line's part of total (MiB, a float) by
    its model buffers, rounded up; all 0 when there is nothing to share."""
    out = [0 for _ in models]
    s = 0
    for m in models:
        s += max(m, 0)
    if total <= 0 or s == 0:
        return out
    for i in range(len(models)):
        m = models[i]
        if m > 0:
            v = total * float(m) / float(s)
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
    ckpts = dev_ckpt_shares(ckpt_total_mib, [d["model_mib"] for d in devs])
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
                    s["runtime_mib"] = CUDA_CONTEXT_MIB
                    if dr != None:
                        s["runtime_mib"] += CUDA_CONTEXT_MIB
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
