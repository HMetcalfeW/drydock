# cmd

The Go programs that drydock builds. Each subfolder is one `package main`. The logic of each program
lives in a package under [`internal/`](../internal), and its `main.go` wires that package up.

| Program | Runs | Logic in |
|---|---|---|
| [`mock-llm`](#mock-llm) | In the cluster, as an image | `internal/mockllm` |
| [`orchestration-filter`](#orchestration-filter) | In the cluster, as an image | `internal/orchestration` |
| [`pr-review`](#pr-review) | On a workstation | `internal/prreview` |

## mock-llm

A mock model server. It answers OpenAI-compatible chat completions and the Bedrock Anthropic-native
Messages route, so drydock can prove that a request travelled from an agent through the gateway to a
backend without calling a paid model. Its only flag is `--addr`, which defaults to `:8080`.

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
