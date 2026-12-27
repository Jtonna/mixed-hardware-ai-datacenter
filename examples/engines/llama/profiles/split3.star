# A kind: script profile that splits one llama.cpp model over three nodes:
# llama-server with the model on the first, rpc-server on the other two.
# Everything about llama.cpp comes from the package's library
# (lib/llama.star, loaded as @llama//llama.star); the choice of nodes is
# the script's. Profile and cluster settings are literals: a script cannot
# read the scheduler's settings, so they are copied here.
load("@llama//llama.star", "hosted_roles", "placement_from_fleet")

PROF = {
    "model": "example.gguf",
    "ctx": 8192,
    "parallel": 1,
    "kv_quant": "q8_0",
    "flash_attn": True,
    "extra_args": [],
}

CL = {
    "node_host_cache_ram_mib": 128,
    "ctx_checkpoints": 4,
    "checkpoint_near_min_step": 48,
    "ctx_checkpoints_device": 1,
    "host_no_mmap": True,
    "worker_model_dir": False,
}

def plan(req, fleet):
    e = engine("llama")
    pl = placement_from_fleet(fleet, e, 3)
    need = mem(device_mib = 3000)
    roles = hosted_roles(e, fleet, PROF, CL, pl, files.path(PROF["model"]),
                         n_layer = 0, needs = {n["id"]: need for n in pl["nodes"]})
    return plan(roles, api = "chat", ready_timeout_s = 600)
