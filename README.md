# Mixed Hardware AI Datacenter

Potluck is the project's internal name; you'll see it in folders, images and commands.

If it runs Linux, it can run Potluck. Pool every machine you have into one AI datacenter and run large language models across all of them, using llama.cpp or another model server.

Clients ask for a model by name over an OpenAI-compatible API. Potluck picks the machines, starts the model server for that model, and forwards the request. A model too large for one machine is split across several. Potluck runs model servers through scripts: a profile's script says which programs run on which machines. [llama.cpp](https://github.com/ggml-org/llama.cpp) and sd.cpp are the engines it ships examples for ([examples/engines/llama](examples/engines/llama/README.md), [engine packages](docs/engine-packages.md)). The repository holds the scheduler (`llm-scheduler`), the node agent (`potluck-agent`), the web UI and the deployment files.

There is **no authentication**. Run Potluck on a network you trust.

## Quick start

On a Linux host with Docker, an Nvidia GPU and your GGUF model files (the full steps, prerequisites and options are in [docs/install.md](docs/install.md)):

```sh
docker build -f deploy/Dockerfile -t llm-scheduler:local --build-arg BASE_IMAGE=<your base image> .
sudo mkdir -p /opt/potluck /srv/potluck
cp deploy/docker-compose.yml deploy/seed-config.yaml deploy/share-nfs.conf /opt/potluck/
cd /opt/potluck   # set .env, the models folder and seed-config.yaml first (see the install guide)
docker compose run --rm --no-deps potluck import-config /seed/seed-config.yaml
docker compose up -d
```

Add a node (run as root on the node):

```sh
sudo sh potluck-agent-setup --docker --potluck <host>:3122 --model-source share:<host>:/
```

Add a model ([how](docs/install.md#8-add-a-model-and-send-a-request)) and send a request:

```sh
curl -s http://<host>:3122/v1/chat/completions -H 'Content-Type: application/json' \
  -d '{"model":"my-model","messages":[{"role":"user","content":"Say hello."}]}'
```

The web UI is at `http://<host>:3122/ui/`.

## Documents

- [docs/install.md](docs/install.md): from nothing to a working pool, step by step.
- [docs/architecture.md](docs/architecture.md): the parts and how they work together.
- [docs/runbook.md](docs/runbook.md): running a deployment day to day, troubleshooting.
- [docs/releases.md](docs/releases.md): what each release brings and what to do at a roll-out.
- [docs/release-gates.md](docs/release-gates.md): how a release candidate is judged before it replaces the live scheduler.
- [docs/benchmark-guide.md](docs/benchmark-guide.md): designing, running and reading benchmarks.
- [docs/agent-contract.md](docs/agent-contract.md): the wire contract between Potluck and `potluck-agent`.
- [docs/stats-contract.md](docs/stats-contract.md): the stats an agent reports.
- [deploy/agent/README.md](deploy/agent/README.md): the node install, start and removal scripts.
- [configs/example.yaml](configs/example.yaml): every configuration field, in the import format.
- [CONTRIBUTING.md](CONTRIBUTING.md): building, testing and sending changes.
- [SECURITY.md](SECURITY.md): the security model and how to report a problem.
- [LICENSE](LICENSE): MIT.
