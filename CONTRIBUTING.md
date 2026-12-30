# Contributing

Potluck is the internal name of Mixed Hardware AI Datacenter; the code, folders and commands use it. The Go module path is `github.com/Jtonna/mixed-hardware-ai-datacenter`.

## Build and test

```sh
go vet ./...
go test -count=1 -timeout 40m -p 1 ./...
```

The tests use a fake `llama-server` and fake agents, so they need no GPU.

Run the whole suite with these flags:

- `-timeout 40m`: Go stops a package after 10 minutes by default, and the slowest ones can take longer on a small or busy machine.
- `-p 1`: one package at a time. As root on Linux the probe sandbox runs its tools under one fixed user id and refuses to start while another process has it. Packages whose tests use the sandbox disturb each other when they run side by side.
- `-count=1`: no cached results.

## Try the web UI without a cluster

```sh
go run ./cmd/devcluster --listen 127.0.0.1:8790 --scenario demo
```

It runs the real scheduler against simulated machines. The UI is at `http://127.0.0.1:8790/ui/`.

## Sending a change

- Open a pull request against `main`. Keep it to one change, with tests for new behaviour.
- `go vet ./...` and the whole suite, run as above, must pass.
- Keep the code generic: no machine names, addresses or details of one deployment. `go run ./internal/genericguard/cmd/genericguard` checks the staged files.
- A change that reaches a live scheduler goes through the release gates in [docs/release-gates.md](docs/release-gates.md).
