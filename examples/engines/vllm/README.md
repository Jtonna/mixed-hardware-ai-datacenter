# vLLM engine example: a second text engine through the script path

This folder shows that Potluck runs an engine it knows nothing about. It holds one vLLM model, on one named node, launched from an engine package by a `kind: script` profile. The same launch, health and proxy code serves sd.cpp and llama.cpp. Nothing in it is used by Potluck itself.

It proves:

- that a vLLM build fits the engine store in two ways (below), and both pass the store's full verification;
- that one profile script plans for either package;
- that the script refuses what it must: no build pin, an unknown option, an unknown or busy node, a GPU share of 1 or more, options of the other runtime.

The tests do this against a fake fleet; `go test ./examples/engines/vllm/`.

| Path | What |
|---|---|
| `packages/container/vllm/v0.36.0/` | `runtime: container`: the image `vllm/vllm-openai@sha256:690e6f539ad5745f0637f6eb0aff180733778e80c3a15fbed66952b131456aa2` (v0.36.0, CUDA 13.2), by digest. The agent runs it on its container engine. |
| `packages/program/vllm/v0.36.0-agentimage/` | `runtime: program`: one file, `vllm-serve`, which execs the `vllm` of the agent's own image. Use it with an agent built from `agent-image/Dockerfile`. |
| `agent-image/Dockerfile` | The agent image for the program package: the same vLLM image with the agent binary added. |
| `profiles/vllm.star` | The profile script; its options are listed at its top. |
| `prompts/p1.txt`, `prompts/p2.txt` | Two fixed prompts for a speed check: a short one, and a text of about 1,500 tokens to summarise (prefill). |
| `testdata/plan-*.json` | Golden plans, one per runtime. |

A Python environment for vLLM is not a program package: torch and vLLM are tens of thousands of files and several GB, with links. The store refuses that (10,000 files, 8 GiB a file, no links; `docs/engine-packages.md`). It also exceeds the 8 GiB of engine sets a node keeps. So the Python side always comes from the image, in one of two ways.

## Which package

**Container package.** The node's agent runs with `--container-launch on` and the Docker socket.

- Every launch is a new container from the image, with a hard memory limit of `ram_mib` plus the agent's margin, the GPUs, the models folder read-only and its own `/dev/shm` (`shm_mib`).
- How the engine's port is reached is the agent's choice. Today it publishes the port on `--container-publish-ip`, by default the node's address. A Docker-published port bypasses a host firewall such as ufw, so use this only where that is acceptable.
- There is no writable cache: a Hugging Face model downloads at every start.

**Program package.** The node's agent runs in a container built from `agent-image/Dockerfile`, with no published ports, on a Docker network the scheduler is also on.

- vLLM is a child process of the agent, in that container, and binds `{bind}`, the agent's address on that network. Nothing is published and nothing is on the host's own interfaces.
- The container's own `--memory`, `--memory-swap` and `--shm-size` cap the agent and vLLM together.
- `cache_dir` keeps downloads in a volume of the agent's container, so later loads are warm.
- No Docker socket and no `--container-launch` are needed.

## Package and import

From a clean checkout, with `llm-scheduler` built from the same commit:

```sh
cd examples/engines/vllm/packages
llm-scheduler engine pack container/vllm/v0.36.0 -o vllm-v0.36.0.tgz
llm-scheduler engine pack program/vllm/v0.36.0-agentimage -o vllm-v0.36.0-agentimage.tgz
llm-scheduler engine import vllm-v0.36.0.tgz --comment "vllm v0.36.0 container"
llm-scheduler engine import vllm-v0.36.0-agentimage.tgz --comment "vllm v0.36.0 in the agent image"
```

An import never activates a build. The profile pins the build it wants, so no activation is needed.

For the program package, build the agent image on the node from this commit. The context is the Dockerfile and the agent binary Potluck serves (`GET /api/pool/release`; check its sha256):

```sh
docker build -t potluck-agent:vllm-<release> -f agent-image/Dockerfile <context folder>
```

## Run

1. Put the node's name in `no_auto_nodes` before its agent starts, so nothing but this profile lands there. `fleet.nodes()` never lists such a node, so the script names it.
2. Add the profile. The values are examples; size `device_mib` and `ram_mib` from a hand run of the same flags.

   ```json
   {"kind": "script", "stage": "test", "engines": {"vllm": "v0.36.0-agentimage"},
    "script": "<profiles/vllm.star>",
    "options": {"node": "<node name>", "device_mib": "4300", "ram_mib": "5000",
                "gpu_util": "0.5", "cache_dir": "/var/lib/potluck-agent/vllm"}}
   ```
3. Check the plan before anything loads: `POST /api/plan {"model":"<profile>"}`. It should say `start` on that node with no victims.
4. Send a request. For the speed check, send each prompt three times with `"temperature": 0, "seed": 42, "stream": true, "stream_options": {"include_usage": true}`. Use `max_tokens` 256 for p1, and 64 for p2 followed by "Summarise this in three sentences."
   - Prefill tok/s = `prompt_tokens` / time to the first content chunk.
   - Decode tok/s = (`completion_tokens` - 1) / (last chunk - first chunk).
   - vLLM sends no llama-style `timings`, so these figures are measured by the client.
   - The profile starts vLLM with `--enable-prompt-tokens-details`, so its `usage` also carries `prompt_tokens_details.cached_tokens` (the prompt tokens served from its prefix cache). vLLM v0.36.0's CLI reference: "If set to True, enable prompt_tokens_details in usage." (https://docs.vllm.ai/en/v0.36.0/cli/serve.html). It adds that field only; generation is unchanged.
   - What Potluck records: the profile's plan sets `request_defaults = {"/stream_options/include_usage": True}`, so every streamed request carries usage even when its client does not ask, benchmark requests included. The defaults are part of the plan and apply whatever the scheduler setting `requests_live_timings` says; a client's own `include_usage` is kept. A streaming client therefore gets one extra final event before `[DONE]`: `"choices": []` with the `usage`. The plan also sets `usage = {}` (the OpenAI places), so the request log reads `cached_tokens` as `tokens_reused`. A finished stream's row then has `tokens_in`, `tokens_reused` and `tokens_out`, plus a `decode_tps` and a `prefill_tps` that Potluck derived from the stream's timing (its `message` says so). A non-streamed answer gets its counts but no rate. No decode rate is derived for an answer under 32 completion tokens.
5. Unload: `POST /api/unload {"model":"<profile>"}`. The GPU should be back to idle within 30 s.

## Remove

1. Delete the profile.
2. Take the node's name out of `no_auto_nodes`.
3. Stop and remove the agent container and its volumes, then `DELETE /api/nodes/<id>`.
4. Remove the derived agent image.
5. Remove the build from the store, if wanted: `DELETE /api/engines/vllm/<build>`. That is refused while a profile names it.
6. Remove the vLLM image only if no other test needs it: `docker rmi vllm/vllm-openai@sha256:690e…`. It takes about 37 GB on disk once unpacked.
