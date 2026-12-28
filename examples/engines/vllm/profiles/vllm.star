# A kind: script profile that runs one vLLM model on ONE named node.
#
# It works with either package of this folder:
#   - packages/container: runtime container, the vLLM image by digest. The
#     agent runs it on its container engine (--container-launch on); how
#     the port is reached is the agent's choice (its container network
#     flags, see the README), not this script's.
#   - packages/program: runtime program, one file vllm-serve that runs the
#     vllm of the agent's own image (an agent image built FROM the vLLM
#     image, agent-image/Dockerfile). No container engine, no published
#     port: vLLM is a child process of the agent and binds BIND.
#
# Pin the build in the profile (engines: {vllm: <build>}): the pin decides
# which package, and so which runtime, the role gets. The script refuses a
# profile without a pin, so a test never follows the active build.
#
# Options (all strings in req.options):
#
#   node             the node's name or id (required). Name a node that is
#                    in no_auto_nodes: nothing else then lands on it.
#   model            a Hugging Face model id or a path under the node's
#                    models folder, "models:<rel>" (default
#                    TinyLlama/TinyLlama-1.1B-Chat-v1.0)
#   gpu_util         --gpu-memory-utilization, a fraction (default 0.5):
#                    the share of the GPU vLLM claims; below 1 so the GPU
#                    is never fully claimed
#   max_model_len    --max-model-len (default 2048)
#   device_mib       GPU memory the role needs, in MiB (required)
#   ram_mib          host RAM the role needs, in MiB (required). For a
#                    container this is also its hard memory limit, plus the
#                    agent's margin.
#   shm_mib          /dev/shm size of the container (container package
#                    only; default: the container engine's default). For the
#                    program package, size /dev/shm on the agent's own
#                    container instead.
#   cache_dir        the folder vLLM keeps downloads and caches in, for the
#                    program package (sets HF_HOME and VLLM_CACHE_ROOT
#                    under it; default: the process's own home). A
#                    container has no writable cache mount: it downloads
#                    at every start.
#   ready_timeout_s  how long the load may take (default 600)
#
# Any other option is refused. The script never evicts: it refuses when the
# node holds another of Potluck's instances.
#
# --enable-prompt-tokens-details: vLLM then reports the cached prompt tokens
# in usage (prompt_tokens_details.cached_tokens). It only adds that field to
# the usage object ("If set to True, enable prompt_tokens_details in usage.",
# https://docs.vllm.ai/en/v0.36.0/cli/serve.html); generation is unchanged.
#
# Token figures: vLLM reports no rates, and a stream's token counts only when
# the request asks for them (stream_options.include_usage). REQUEST_DEFAULTS
# asks for them on every streamed chat or completion request that does not
# say otherwise, so the request log gets the counts and Potluck derives the
# rates from the stream's timing (docs/script-profiles.md, "Request defaults
# and usage" and "Derived rates"). The scheduler inserts it whatever its
# setting requests_live_timings says (benchmarks too); a client's own value is kept.
# Streaming clients then get one more event at the end, "choices": [] with
# the usage. USAGE = {} selects the OpenAI places of the usage mapping, which
# read prompt_tokens_details.cached_tokens as tokens_reused (the built-in
# reader of a plan without usage reads llama-server's cache_n instead), so a
# prefill rate is derived from the prompt tokens vLLM really read.

OPTIONS = ["node", "model", "gpu_util", "max_model_len", "device_mib", "ram_mib",
           "shm_mib", "cache_dir", "ready_timeout_s"]
REQUEST_DEFAULTS = {"/stream_options/include_usage": True}
USAGE = {}

DEFAULTS = {
    "model": "TinyLlama/TinyLlama-1.1B-Chat-v1.0",
    "gpu_util": "0.5",
    "max_model_len": "2048",
    "ready_timeout_s": "600",
}

def opt(o, name):
    if name in o:
        return o[name]
    return DEFAULTS.get(name, "")

def need_int(o, name):
    s = opt(o, name)
    if s == "":
        fail("option %s is required" % name)
    if not s.isdigit():
        fail("option %s must be a whole number, got %r" % (name, s))
    return int(s)

def check_fraction(s):
    # a decimal like 0.5 or 0.85, above 0 and below 1
    parts = s.split(".")
    if len(parts) != 2 or parts[0] != "0" or not parts[1].isdigit() or parts[1].strip("0") == "":
        fail("option gpu_util must be a fraction above 0 and below 1 such as 0.5, got %r" % s)

def plan(req, fleet):
    o = req.options
    for k in o:
        if k not in OPTIONS:
            fail("unknown option %r" % k)
    if "vllm" not in req.engines:
        fail("pin the vllm build: engines: {vllm: <build>} in the profile")
    v = engine("vllm")
    node_name = opt(o, "node")
    if node_name == "":
        fail("option node is required")
    n = fleet.node(node_name)
    if n.held_by != "":
        fail("node %s holds %s; this profile never evicts" % (n.name, n.held_by))

    gpu_util = opt(o, "gpu_util")
    check_fraction(gpu_util)
    model = opt(o, "model")
    if model.startswith("models:"):
        model = MODELS + "/" + model[len("models:"):]
    args = ["--model", model,
            "--served-model-name", req.profile,
            "--gpu-memory-utilization", gpu_util,
            "--max-model-len", str(need_int(o, "max_model_len")),
            "--enforce-eager",
            "--enable-prompt-tokens-details",
            "--port", PORT]
    need = mem(device_mib = need_int(o, "device_mib"), ram_mib = need_int(o, "ram_mib"))
    env = {"VLLM_API_KEY": KEY}
    ready = need_int(o, "ready_timeout_s")

    if v.runtime == "container":
        if "container_launch" not in n.capabilities:
            fail("node %s cannot launch containers (agent flag --container-launch on)" % n.name)
        if opt(o, "cache_dir") != "":
            fail("option cache_dir is for the program package; a container has no writable cache mount")
        shm = None
        if opt(o, "shm_mib") != "":
            shm = need_int(o, "shm_mib")
        r = role(n, v, args = args, env = env, needs = need, shm_mib = shm)
    else:
        if opt(o, "shm_mib") != "":
            fail("option shm_mib is for the container package; size /dev/shm on the agent's container")
        cache = opt(o, "cache_dir")
        if cache != "":
            if not cache.startswith("/"):
                fail("option cache_dir must be an absolute path, got %r" % cache)
            env["HF_HOME"] = cache + "/hf"
            env["VLLM_CACHE_ROOT"] = cache + "/vllm"
        # A program binds where the agent says; inside a container image the
        # node's address is the only interface besides loopback.
        r = role(n, v, program = "vllm-serve", args = ["--host", BIND] + args, env = env, needs = need)
    return plan([r], api = "chat", health = "/health", ready_timeout_s = ready,
                request_defaults = REQUEST_DEFAULTS, usage = USAGE)
