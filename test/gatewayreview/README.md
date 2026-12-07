# Gateway review acceptance

`go test ./test/gatewayreview` runs in-memory fixtures for A2A and native Streamable HTTP MCP. They include the orchestration filter with a synthetic controller and exercise request routing, ownership checks, and review output validation.

Run the standalone acceptance test against an installed HTTPS AgentGateway and the `kagent/review` agent. Authorize the synthetic submission and confirm the deployed inference profile before running it. The test sends one fixed public example of a Go function and an invented diff. The same configured gateway origin receives every request and its TLS certificate must validate against the system trust store.

Set these inputs in the calling process environment. Supply the short-lived bearers through your approved credential mechanism and keep them out of command arguments, files, and shell history.

| Input | Required value |
| --- | --- |
| `DRYDOCK_GATEWAY_URL` | Bare HTTPS origin for the deployed AgentGateway listener, such as `https://review.example.invalid`. |
| `DRYDOCK_GATEWAY_TOKEN` | Bearer value for the subject that will submit and read the synthetic review. |
| `DRYDOCK_GATEWAY_OTHER_TOKEN` | Bearer value for a separately authorized subject that can read its own review. Supply token values without the `Bearer` prefix. |
| `DRYDOCK_GATEWAY_OTHER_TASK_ID` | Task ID of a pre-existing, completed synthetic review owned by the other subject on this `kagent/review` deployment. |
| `DRYDOCK_GATEWAY_OTHER_CONTEXT_ID` | Context ID paired with that task. This is the MCP session ID. |

Use this command for an attested mock deployment.

```sh
DRYDOCK_GATEWAY_REVIEW=mock go test -count=1 -v -run '^TestGatewayReviewAcceptance$' ./test/gatewayreview
```

Mock mode expects the mock model marker in both protocols. With explicit authorization for one model-backed synthetic review, use `DRYDOCK_GATEWAY_REVIEW=live` in the same command. Live mode requires the same review artifact to pass the PR review validator for the synthetic input. A provider-backed run may incur inference charges.

The test checks that the other subject can read its completed control task through both protocols and verifies the submitting subject cannot read it. It then performs one A2A 1.0 `SendMessage`, polls `GetTask` to a bounded deadline, and creates a fresh MCP client for `get_task`. Both responses must identify the original task and context, include the original submission in the history, and return the same completed artifact. The other subject must receive the task or session ownership denial through both interfaces. If submission is unresolved, investigate the original request before running another test.

The listener provides `X-Drydock-Edge: agentgateway` on each response. Correlate the emitted `drydock-acceptance-…` ID with the AgentGateway access log field `drydock_acceptance_id` and confirm entries for `/agents/kagent/review` and `/mcp` on the expected listener. Record the inference profile with this evidence. The test reports the generated correlation ID and outcome without printing bearer values, task IDs, request bodies, or response bodies.
