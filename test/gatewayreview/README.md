# Gateway review acceptance

`go test ./test/gatewayreview` runs in-memory fixtures for A2A and native Streamable HTTP MCP. They include the orchestration filter with a synthetic controller and exercise request routing, ownership checks, and review output validation.

The standalone acceptance test runs against an installed HTTPS AgentGateway and the `kagent/review` agent. CI runs it through `hack/orchestration-kind.sh test` against a mock deployment on a throwaway kind cluster. That script mints the two bearers below with `kubectl create token` for two dedicated ServiceAccounts admitted by the CI gateway. It passes them only to this `go test` process, which runs under an explicit environment. No workstation target exports them, and `make` removes both names from every recipe. The test sends one fixed public example of a Go function and an invented diff. The same configured gateway origin receives every request. Its TLS certificate must validate against `DRYDOCK_GATEWAY_CA` when that is set, and otherwise against the system trust store.

The test reads these inputs from its process environment.

| Input | Required value |
| --- | --- |
| `DRYDOCK_GATEWAY_URL` | Bare HTTPS origin for the deployed AgentGateway listener, such as `https://review.example.invalid`. |
| `DRYDOCK_GATEWAY_CA` | Optional absolute path of the PEM file that signs the gateway's certificate. |
| `DRYDOCK_GATEWAY_TOKEN` | Minted bearer for the subject that will submit and read the synthetic review. |
| `DRYDOCK_GATEWAY_OTHER_TOKEN` | Minted bearer for a separately authorized subject that can read its own review, without the `Bearer` prefix. |
| `DRYDOCK_GATEWAY_OTHER_TASK_ID` | Task ID of a pre-existing, completed synthetic review owned by the other subject on this `kagent/review` deployment. |
| `DRYDOCK_GATEWAY_OTHER_CONTEXT_ID` | Context ID paired with that task. This is the MCP session ID. |

CI uses this command for the attested mock deployment (see `gateway_go_test` in `hack/orchestration-kind.sh`).

```sh
DRYDOCK_GATEWAY_REVIEW=mock go test -count=1 -v -run '^TestGatewayReviewAcceptance$' ./test/gatewayreview
```

Mock mode expects the mock model marker in both protocols. With explicit authorization for one model-backed synthetic review, use `DRYDOCK_GATEWAY_REVIEW=live` in the same command. Live mode requires the same review artifact to pass the PR review validator for the synthetic input. A provider-backed run may incur inference charges.

Before submitting work, preflight fetches the A2A agent card (`review`, plus `sample` in mock mode and `triage` in the hosted CI mock fixture) and verifies the agent identity, advertised gateway URL, and description against the chart files in this checkout (`charts/drydock/values.yaml`, `charts/drydock/personas/review.yaml`, and `charts/drydock/personas/triage.yaml`). The test checks that the other subject can read its completed control task through both protocols and verifies the submitting subject cannot read it. It then performs one A2A 1.0 `SendMessage`, polls `GetTask` to a bounded deadline, and creates a fresh MCP client for `get_task`. Both responses must identify the original task and context, include the original submission in the history, and return the same completed artifact. The other subject must receive the task or session ownership denial through both interfaces. If submission is unresolved, investigate the original request before running another test.

The listener provides `X-Drydock-Edge: agentgateway` on each response. Correlate the emitted `drydock-acceptance-…` ID with the AgentGateway access log field `drydock_acceptance_id` and confirm entries for `/agents/kagent/review` and `/mcp` on the expected listener. Record the inference profile with this evidence. The test reports the generated correlation ID and outcome without printing bearer values, task IDs, request bodies, or response bodies.
