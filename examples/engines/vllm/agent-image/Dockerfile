# A Potluck agent that runs vLLM as a program launch: the pinned vLLM image
# with the agent binary added (the one-layer pattern of
# deploy/scripts/release/docker-agent-update.sh). Use it with the program
# package (packages/program): vllm-serve execs this image's vllm.
#
# No container engine is involved in a launch: vLLM is a child process of
# the agent, inside this container, and binds the address the agent gives
# it ({bind}). Run the container on a Docker network the scheduler is on,
# with no published ports (README, "Running it").
#
# Build context: this Dockerfile and the agent binary Potluck serves
# (GET /api/pool/release, sha256 checked), named potluck-agent-linux-amd64:
#   docker build -t potluck-agent:vllm-<release> -f Dockerfile <context>
FROM vllm/vllm-openai@sha256:690e6f539ad5745f0637f6eb0aff180733778e80c3a15fbed66952b131456aa2

COPY potluck-agent-linux-amd64 /usr/local/bin/potluck-agent
RUN chmod 755 /usr/local/bin/potluck-agent

ENTRYPOINT ["/usr/local/bin/potluck-agent"]
