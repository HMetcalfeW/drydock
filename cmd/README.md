# cmd

The Go programs that drydock builds. Each subfolder is one `package main`. `mock-llm` and
`orchestration-filter` keep their request handling in a package under [`internal/`](../internal), and
their `main.go` sets up the process around it. `pr-review` keeps its gateway client in its own folder
and takes only the snapshot, receipt and result code from `internal/prreview`.

| Program | Runs | Logic in |
|---|---|---|
| [`mock-llm`](#mock-llm) | In the cluster, as an image | `internal/mockllm` |
| [`orchestration-filter`](#orchestration-filter) | In the cluster, as an image | `internal/orchestration` |
| [`pr-review`](#pr-review) | On a workstation | `cmd/pr-review` and `internal/prreview` |

## mock-llm

A mock model server. It answers chat completions on the OpenAI-compatible route
`/v1/chat/completions` and on the OpenRouter route `/api/v1/chat/completions`, and it answers the
Bedrock Anthropic-native Messages route `/anthropic/v1/messages`. With it drydock can prove that a
request travelled from an agent through the gateway to a backend without calling a paid model. On the
Bedrock route it also records the thinking type and effort that arrived.

- **What `main.go` does.** It parses the one flag, `--addr`, which defaults to `:8080`, then listens
  and shuts down on SIGINT or SIGTERM. The routes and the responses are in `internal/mockllm`.
- **Where it runs.** It runs as the `mock-llm` Deployment in `drydock-inference`. The chart renders it
  from [`mock-llm.yaml`](../charts/drydock/templates/inference/mock-llm.yaml) for the profiles that
  use the mock. The CI e2e job runs it.
- **How it is built.** The root [`Dockerfile`](../Dockerfile) builds `drydock/mock-llm:dev`.
  `make image` builds it for amd64 and arm64. `make image-load` builds it for the Docker server's
  architecture and loads it into kind, and `make up` runs that step. `make build` cross-compiles the
  binary for linux/amd64 and linux/arm64.
- **Docs.** [`docs/architecture.md`](../docs/architecture.md) describes the mock.
  [`docs/resilience.md`](../docs/resilience.md) describes its fault marker.

## orchestration-filter

The private ingress filter for kagent. It sits behind the `orchestration` Gateway and in front of the
kagent controller. It checks each caller's bearer token and the agent that the request names, then
forwards the permitted MCP and A2A requests. The chart sets its `DRYDOCK_*` environment variables.

- **What `main.go` does.** It reads those variables and the service-account CA and token that the pod
  mounts, builds the TokenReview client and a client for per-request Agents (plain `net/http`, using the filter's
  ServiceAccount token and the mounted CA), parses `DRYDOCK_AGENT_DEFINITIONS` and
  `DRYDOCK_WORKSPACE_AGENTS` and `DRYDOCK_MAX_REPOSITORY_MIB` (250 when unset; a bad value stops the
  start), the limits `DRYDOCK_MAX_RUNS` (20 by default), `DRYDOCK_RUN_START_MINUTES` (5),
  `DRYDOCK_RUN_MAX_AGE_HOURS` (24), `DRYDOCK_ROUTING_CONFIDENCE` (0.7), `DRYDOCK_RESULT_PAGE_KIB` (128),
  `DRYDOCK_LIST_RUNS` (20) and
  `DRYDOCK_MAX_CALLS` (48, the [calls it serves at once](../docs/deployment.md#calls-at-once-memory-and-replicas)),
  each from the key of the same name under `orchestration`
  ([`docs/deployment.md`](../docs/deployment.md#limits-of-workspace-runs-and-results); a value that is not a
  number or is out of range stops the start) and serves HTTP. For a workspace run the filter
  also makes anonymous calls to `github.com` (the commit check, or the resolution of a `ref`,
  [`docs/orchestrator.md`](../docs/orchestrator.md#what-commit_check-means)), to `api.github.com` (the
  [size check](../docs/orchestrator.md#the-size-limit): the list of files) and to
  `raw.githubusercontent.com` (up to 16 `.gitattributes` files of the same check). On a stop signal it answers
  `/readyz` with 503 for ten seconds, then shuts the server down. The checks and the forwarding are in
  `internal/orchestration`.
- **Where it runs.** It runs as the `orchestration-filter` Deployment in the `kagent` namespace when
  the chart's `orchestration.enabled` value is on. The chart's
  [`filter.yaml`](../charts/drydock/templates/orchestration/filter.yaml) renders it with the image that
  `orchestration.filterImage` names.
- **How it is built.** [`images/orchestration-filter/Dockerfile`](../images/orchestration-filter/Dockerfile)
  builds it (see [`images/README.md`](../images/README.md#orchestration-filter)). `make orchestration`
  runs `hack/local-gateway.sh`, which builds the image and loads it into kind, and `make up` runs that
  step. CI's `hack/orchestration-kind.sh` builds its own copy for the e2e job.
- **Docs.** [`docs/orchestrator.md`](../docs/orchestrator.md) covers the gateway and its callers.
  [`docs/architecture.md`](../docs/architecture.md) shows where the filter sits in the stack.
- **Rules.** [Controller authentication](../AGENTS.md#controller-authentication) in AGENTS.md makes the
  filter the only orchestration peer that may reach the controller.

## pr-review

A client for reviewing a pull request with the `review` agent. Its commands are `submit`, `get`,
`verify-mcp` and `cancel`. It sends the review material to the gateway over A2A and reads the result
back. It keeps a receipt file, so a lost connection can be recovered without starting a second run.

- **What is in the folder.** `main.go` parses the commands and flags. `gateway.go` builds the client
  from `DRYDOCK_GATEWAY_URL`, `DRYDOCK_GATEWAY_CA` and the bearer on standard input, and `a2a.go` is the
  A2A client. `workflow.go` runs the `submit`, `get` and `cancel` commands and validates the result.
  `recovery.go` finds a task again after a lost reply, and `mcp.go` is the MCP client behind
  `verify-mcp`. This logic is in the folder, not under `internal/`. `internal/prreview` holds the
  snapshot, receipt and result code.
- **Where it runs.** It runs on a workstation, against the private HTTPS gateway. It is not an image,
  and nothing in the cluster runs it.
- **How it is built and started.** Run `hack/pr-review.sh submit|get|verify-mcp|cancel`. The script
  builds `./cmd/pr-review` from the working tree, mints a short-lived token and hands it to the client
  on standard input. `hack/local-review-kind.py` builds and runs the same client for a live review on
  local kind. `make build` compiles it with the other packages.
- **Docs.** [`docs/pr-review.md`](../docs/pr-review.md) describes the commands and the review inputs.
  [`docs/pr-review-local.md`](../docs/pr-review-local.md) describes the live run on kind.
- **Frozen.** AGENTS.md freezes new feature growth in `cmd/pr-review` and `internal/prreview`. See
  [Declarative-first](../AGENTS.md#declarative-first).
