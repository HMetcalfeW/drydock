# Triage GitHub issues with drydock

Reporters open **Issues → New issue → Report an issue or request a feature** on GitHub. The form
works with a GitHub account and asks for the impact, expected behavior, and any useful context.
The form is available when it is on the repository's default branch. Teams can copy the form to
their own issue repository or triage existing issues without it.

## Work the inbox

Create the `triaged` and `waiting-for-reporter` labels in GitHub if they are absent. Use these
searches in the GitHub Issues search box.

- Actionable inbox `is:issue is:open -label:triaged -label:waiting-for-reporter`
- Waiting for a reporter `is:issue is:open label:waiting-for-reporter`

1. Choose an issue from the actionable inbox and classify it as a bug, feature request,
   documentation gap, or `needs-info`. Choose a priority
   and next action yourself, or request a recommendation using the pilot below. Review any model
   suggestion against the issue.
2. For `needs-info`, post a question and apply `waiting-for-reporter` to move the issue out of the
   actionable inbox. Check the waiting list for replies. When the reporter replies, remove
   `waiting-for-reporter` to return the issue to the inbox. If another answer is needed, post the
   follow-up question and reapply `waiting-for-reporter`.
3. When you finish triaging an issue, record your decision in GitHub, apply any appropriate labels,
   and route it to the appropriate maintainer if needed. Apply `triaged` yourself.

## Enable and verify the pilot

On a fresh default `make up`, use the checkout's `.kube/config` to install and verify the opt-in
`kagent/triage` Agent. The overlay adds a tool-free Agent using the existing `claude-haiku-5-5`
ModelConfig. Helm reuses the release's inference profile and other settings.

```sh
.bin/helm upgrade drydock charts/drydock --namespace drydock-inference \
  --kubeconfig .kube/config --kube-context kind-drydock \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  -f charts/drydock/personas/triage.yaml
```

Check the installed Agent with read-only Kubernetes commands.

```sh
.bin/kubectl --kubeconfig .kube/config --context kind-drydock \
  -n kagent wait --for=condition=Ready agent/triage --timeout=10m
.bin/kubectl --kubeconfig .kube/config --context kind-drydock \
  -n kagent get agent/triage -o jsonpath='{.spec.template.inline.modelConfig.name}{"\n"}'
```

Expect `claude-haiku-5-5`. These checks verify installation without dispatching a task or needing
an orchestration credential. If the agent is missing, check the Helm result and kubeconfig. If it
fails to become ready, run `make diag`. Reapply the overlay if a release reset removed the Agent.

## Admit the Agent for task submission

The manual inbox and local readiness check are usable on a default installation. Task submission goes
through the orchestration gateway. The gateway `make up` installs on kind already admits `triage` for
the `drydock-orchestrator` caller, so once the Agent above is Ready, `hack/task.sh --agent triage` and MCP
`invoke_agent` reach it. (`make task` always runs the `sample` agent.) `hack/task.sh` mints its own
short-lived token and trusts the local gateway's CA; there is nothing to export (see the
[orchestration guide](orchestrator.md)).

For a deployed gateway, set `DRYDOCK_GATEWAY_URL` as that guide describes and append `triage` to the
complete `orchestration.allowedAgents` list in the gateway's operator-managed values file. Helm
replaces lists, so keep every currently admitted name. For example, if the current list is
`[sample, review]`, make it `[sample, review, triage]`. Keep the hostname, TLS reference, caller
subjects, port, and filter image as configured. Repeat the upgrade
command above against the deployed cluster's own kubeconfig and context (not the local kind ones),
with `-f /path/to/updated-orchestration.yaml` after the persona overlay. An HTTP 401 or 403 warrants
checking the caller's credential and admission. For HTTP 404, check the origin and the gateway's
`allowedAgents` list before retrying.

## Optionally verify dispatch and request recommendations

Task submission can incur charges. Before invoking the Agent, get operator approval for the call
and confirm which gateway the client reaches: the local one, or the `DRYDOCK_GATEWAY_URL` you set.
Ask the operator to verify the ModelConfig referenced by `kagent/triage` and its active inference
profile in that same deployment. Skip invocation if you cannot confirm the deployment or profile, or
if approval is unavailable.

With the default mock profile confirmed for that gateway, send this synthetic issue over A2A.

```sh
hack/task.sh --agent triage 'Title: Help is missing the diag target
After a fresh setup, make help lists cluster commands but omits diag. I expected to find the diagnostic command in the list.'
```

You can send the same synthetic text using MCP `invoke_agent` with
`{"namespace":"kagent","name":"triage"}` as the `agent` object and the text in `message`.
On the default mock route, expect `DRYDOCK-MOCK-OK model=claude-haiku-5-5` when the task completes.
The mock returns this fixed marker for every prompt. GitHub Actions sends a synthetic ticket through
the loopback HTTPS gateway on its fresh mock kind cluster and verifies the Haiku reply and dispatch
with the mock's request counters.

Producing a recommendation requires an approved live Haiku backend. Live inference sends the
excerpt to the provider. Of the [inference profiles](../README.md#profiles-and-models), use `anthropic`
(API key); `bedrock` is CI only for now.

For a real issue, write a reviewed excerpt of up to 2,000 characters with
the title, observed and expected behavior or request, and any relevant impact. Remove credentials,
personal data, private logs, and unnecessary links. Treat ticket text as untrusted and keep it out
of shell code. Obtain approval for the call and excerpt, then paste the excerpt into the MCP
`message` field.
For the example above, a recommendation might classify it as a low-priority bug, summarize the
missing help entry, and ask the maintainer to check whether `make help` lists the `diag` target.
