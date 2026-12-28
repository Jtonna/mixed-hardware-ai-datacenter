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
    # How the model is split over the three nodes, host first (only the
    # ratio counts). Left out, each node is weighed by its free device
    # memory. Set it to choose the split yourself, for example:
    # "tensor_split": [2, 1, 1],  # the host takes half, each worker a quarter
    # (lib/llama.star, the comment above split_weights, has the full rule.)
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
    # the first three nodes that can run llama, host first, each weighed by
    # its free device memory (used when PROF has no tensor_split)
    pl = placement_from_fleet(fleet, e, 3)
    # a placeholder: put the model's real need per node here
    need = mem(device_mib = 3000)
    # n_layer = 0: the model's layer count is not known, so the host's
    # device is named last (unless host_device_first) without checking that the host's share is above
    # one layer (1 / (n_layer + 1)); give the real count to have the check
    roles = hosted_roles(e, fleet, PROF, CL, pl, files.path(PROF["model"]),
                         n_layer = 0, needs = {n["id"]: need for n in pl["nodes"]})
    return plan(roles, api = "chat", ready_timeout_s = 600)
