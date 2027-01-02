# Install: from nothing to a working pool

This guide sets up a Potluck host and its first node. Potluck is the internal name of Mixed Hardware AI Datacenter; the commands, folders and images use it.

## Before you start

- There is **no authentication**. Run Potluck on a network you trust.
- Nodes are Linux machines with AMD graphics (Vulkan) or Nvidia cards (CUDA).
- **Restarting the scheduler ends every loaded model.** The first request after a restart loads the model again.

The examples use `192.0.2.1` for the Potluck host on the network the nodes use, and `192.0.2.0/24` for that network. Use your own addresses.

### 1. Prepare the host

You need:

- A Linux machine with Docker and the Compose plugin.
- An Nvidia GPU with the NVIDIA Container Toolkit. The compose file reserves the GPU for the scheduler, so its own card can serve models.
- The kernel modules `nfs` and `nfsd` loaded at boot (a file in `/etc/modules-load.d/` that lists them). The share container cannot load them itself.
- The model files (GGUF) in one folder, readable by everyone.
- A base image that contains `llama-server-rpc`: a `llama-server` built with RPC from the [llama.cpp fork](https://github.com/Jtonna/llama.cpp-for-datacenter-gpu-orchestrator). `examples/engines/llama/build/rpc-build.Dockerfile` is the build recipe. The scheduler image is built on top of it (`BASE_IMAGE` below).

### 2. Build the scheduler image

From the repository root:

```sh
docker build -f deploy/Dockerfile -t llm-scheduler:local \
  --build-arg BASE_IMAGE=<your base image> \
  --build-arg VERSION="$(git describe --always --dirty)" .
docker run --rm --entrypoint llm-scheduler llm-scheduler:local --version
```

`BASE_IMAGE` has no default: a build without it stops in its first step with "BASE_IMAGE is required: pass --build-arg BASE_IMAGE=<image>". `examples/engines/llama/build/rpc-build.Dockerfile` takes the same required argument (the image it adds `llama-server-rpc` to).

### 3. Install the deployment files

```sh
sudo mkdir -p /opt/potluck /srv/potluck
cp deploy/docker-compose.yml deploy/seed-config.yaml deploy/share-nfs.conf /opt/potluck/
```

Create `/opt/potluck/.env` with the share's address and network:

```sh
POTLUCK_SHARE_BIND=192.0.2.1
POTLUCK_SHARE_NET=192.0.2.0/24
```

Then edit two things in `/opt/potluck/docker-compose.yml`:

- `device:` of the `models` volume at the bottom: the folder that holds your model files.
- `0.0.0.0:3122` if Potluck should listen on one address only.

Everything Potluck stores goes under `/srv/potluck` (set `POTLUCK_ROOT` in `.env` to move it).

The scheduler container is limited to 8 GB of memory (`POTLUCK_MEM_LIMIT` in `.env`, for example `POTLUCK_MEM_LIMIT=24g`). The limit protects the host from a runaway child. If the scheduler machine hosts model layers in RAM, raise it to fit those `llama-server` children.

### 4. Put a program release in place

Agents fetch their programs from the scheduler. The scheduler serves exactly one release, the one it was built as (`0.1.13` today), from `/srv/potluck/programs/0.1.13/`:

- `release.json`: the release, the llama build commit and the platforms.
- `agent/`: `potluck-agent-linux-amd64` and `potluck-starter.sh`.
- One folder per platform, for example `linux-amd64-cuda/` and `linux-amd64-vulkan/`, with `llama-server` and `rpc-server` built from the fork commit named in `release.json`, plus the stats exporters.
- A `SHA256SUMS` file in every folder.

The layout and every rule are in [agent contract section 5.2](agent-contract.md). Build the agent with:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o potluck-agent-linux-amd64 ./cmd/potluck-agent
```

### 5. Write the first configuration

Edit `/opt/potluck/seed-config.yaml`: at least `local_node` (a name for the host), `tiers` (how your machines are matched and ranked) and `profiles` (programs Potluck starts itself; take the example out, or make it yours: models are added in step 8). Then check it and import it once:

```sh
cd /opt/potluck
docker compose run --rm --no-deps potluck import-config --check /seed/seed-config.yaml
docker compose run --rm --no-deps potluck import-config /seed/seed-config.yaml
```

From now on the configuration lives in the database. Change it in the web UI, over REST or with MCP. The seed file is not read again.

### 6. Start Potluck

```sh
docker compose up -d
curl -fsS http://127.0.0.1:3122/health
curl -s http://127.0.0.1:3122/api/system
```

In the `/api/system` answer, `programs.served` must be `true`.

### 7. Add a node

Copy `deploy/agent/potluck-agent-setup` to the node and run it as root. For a node with Docker (Nvidia cards):

```sh
sudo sh potluck-agent-setup --docker --potluck 192.0.2.1:3122 --model-source share:192.0.2.1:/
```

Use `--bare` instead of `--docker` to install the agent as a systemd service. A node that runs from RAM only uses `deploy/agent/potluck-starter.sh` at every boot instead. [deploy/agent/README.md](../deploy/agent/README.md) lists the three paths.

The node must accept TCP `50060` (agent API) and `50100`-`50199` (where the engines of script profiles listen) from the Potluck host. When ufw is active the script opens both, also from every `--allow-from` address; for a load over several nodes, give each node the serving node's address with `--allow-from`. A rule that is already there for the same address and port and that the script did not add is left as it is, and the uninstall does not remove it. Write the `--allow-from` address the way `ufw show added` shows it: another spelling of the same address (host bits in a CIDR, a dotted netmask, capitals in IPv6) is not recognised as the same rule. Run again on a machine set up by an older version, it keeps the rules it had listed for `50052` and `50061`, and the uninstall removes all the listed rules. Check that the node joined:

```sh
curl -s http://127.0.0.1:3122/api/nodes
```

Its entry says `"state": "active"`. When it gets no load, `unplaced` says why ([runbook section D](runbook.md)).

### 8. Add a model and send a request

A model needs an engine package, which holds the programs that run it ([engine packages](engine-packages.md)), and a profile. The example package's tool makes the profile from a model file: [Add a model](../examples/engines/llama/README.md#add-a-model). With a profile `my-model`:

```sh
curl -s -X POST http://127.0.0.1:3122/api/plan -d '{"model":"my-model"}'
curl -s -X POST http://127.0.0.1:3122/api/load -d '{"model":"my-model"}'
curl -s http://127.0.0.1:3122/v1/chat/completions -H 'Content-Type: application/json' \
  -d '{"model":"my-model","messages":[{"role":"user","content":"Say hello."}]}'
```

`/api/plan` says what would happen and changes nothing. `/api/load` is optional: the first chat request loads the model too.

### 9. Open the UI

The web UI is at `http://192.0.2.1:3122/ui/`. The log search page is at `http://192.0.2.1:3122/logs/`. AI agents connect over MCP at `http://192.0.2.1:3122/mcp`.
