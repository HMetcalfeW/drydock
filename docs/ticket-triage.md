# Triage GitHub issues with drydock

Reporters open the **Issues** tab on GitHub, choose **New issue**, then choose **Report an issue or
request a feature**. The form needs a GitHub account. It asks for the impact, the expected behavior
and any useful context. The form is available once it is on the repository's default branch. Teams
can copy the form to their own issue repository, or triage existing issues without it.

## Work the inbox

Create the `triaged` and `waiting-for-reporter` labels in GitHub if they do not exist. Use these
searches in the GitHub Issues search box.

- Actionable inbox: `is:issue is:open -label:triaged -label:waiting-for-reporter`
- Waiting for a reporter: `is:issue is:open label:waiting-for-reporter`

1. Choose an issue from the actionable inbox. Classify it as a bug, a feature request, a
   documentation gap or `needs-info`. Choose a priority and a next action yourself, or request a
   recommendation from the pilot below. Check any model suggestion against the issue.
2. For `needs-info`, post a question and apply `waiting-for-reporter`. That moves the issue out of
   the actionable inbox. Check the waiting list for replies. When the reporter replies, remove
   `waiting-for-reporter`. That returns the issue to the inbox. If you need another answer, post the
   follow-up question and apply `waiting-for-reporter` again.
3. When you finish triaging an issue, record your decision in GitHub and apply the labels that fit.
   If needed, route the issue to the right maintainer. Apply `triaged` yourself.

## Enable and verify the pilot

On a fresh default `make up`, use the checkout's `.kube/config` to install and verify the opt-in
`kagent/triage` Agent. The overlay adds an Agent that has no shell (it runs on the `kagent-default` harness and
holds only that harness's file tools and `ask_user`, in its own sandbox) and uses the existing `claude-haiku-5-5` ModelConfig. Helm reuses the
release's values for this one command, so the inference profile and other settings stay.

```sh
.bin/helm upgrade drydock charts/drydock --namespace drydock-inference \
  --kubeconfig .kube/config --kube-context kind-drydock \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  -f charts/drydock/personas/triage.yaml
```

This install lasts only until the next `make profile`, which applies exactly the files of its own run
and drops a persona that none of them holds. To keep the Agent, list the persona file in
`DRYDOCK_VALUES`, before your deployment file if you have one, so that your file can rebind it
([`deployment.md`](deployment.md#use-a-shipped-persona)):

```sh
make profile INFERENCE_PROFILE=<your selection> \
  DRYDOCK_VALUES=$PWD/charts/drydock/personas/triage.yaml:$HOME/.config/drydock/deployment.yaml
```

Under a selection that does not name `bedrock`, a tracked file in the repository is accepted. Under
`bedrock` every file must be outside the repository (see [Bedrock setup](bedrock.md)): copy the persona
file there.

Check the installed Agent with read-only Kubernetes commands.

```sh
.bin/kubectl --kubeconfig .kube/config --context kind-drydock \
  -n kagent wait --for=condition=Ready agent/triage --timeout=10m
.bin/kubectl --kubeconfig .kube/config --context kind-drydock \
  -n kagent get agenttemplate.api.kagent.dev/triage -o jsonpath='{.spec.modelConfig.name}{"\n"}'
```

The second command should print `claude-haiku-5-5`. These checks verify the installation. They do
not dispatch a task, and they need no orchestration credential. If the agent is missing, check the
Helm result and the kubeconfig. If it does not become ready, run `make diag`. If a release reset
removed the Agent, apply the overlay again.

## Admit the Agent for task submission

The manual inbox and the local readiness check work on a default installation. Task submission goes
through the orchestration gateway. The gateway that `make up` installs on kind already admits `triage`
for the `drydock-orchestrator` caller. Once the Agent above is Ready, `hack/task.sh --agent triage` and
MCP `invoke_agent` reach it. `make task` always runs the `sample` agent. `hack/task.sh` mints its own
short-lived token and trusts the local gateway's CA, so you export nothing (see the
[orchestration guide](orchestrator.md)).

For a deployed gateway, set `DRYDOCK_GATEWAY_URL` as that guide describes. Then append `triage` to the
complete `orchestration.allowedAgents` list in the gateway's operator-managed values file. Helm
replaces lists, so keep every name that is currently admitted. For example, if the current list is
`[sample, review]`, make it `[sample, review, triage]`. Keep the hostname, TLS reference, caller
subjects, port and filter image as configured. Repeat the upgrade command above against the deployed
cluster's own kubeconfig and context, not the local kind ones. Add
`-f /path/to/updated-orchestration.yaml` after the persona overlay. On HTTP 401 or 403, check the
caller's credential and admission. On HTTP 404, check the origin and the gateway's `allowedAgents` list
before you retry.

## Optionally verify dispatch and request recommendations

Task submission can incur charges. Before you invoke the Agent, get operator approval for the call.
Also confirm which gateway the client reaches: the local one, or the one in the `DRYDOCK_GATEWAY_URL`
you set. Ask the operator to verify the ModelConfig that `kagent/triage` references and its active
inference profile in that same deployment. Skip invocation if you cannot confirm the deployment or the
profile, or if approval is unavailable.

With the default mock profile confirmed for that gateway, send this synthetic issue over A2A.

```sh
hack/task.sh --agent triage 'Title: Help is missing the diag target
After a fresh setup, make help lists cluster commands but omits diag. I expected to find the diagnostic command in the list.'
```

You can send the same synthetic text through MCP `invoke_agent`. Pass
`{"namespace":"kagent","name":"triage"}` as the `agent` object and the text in `message`.
On the default mock route, the completed task returns `DRYDOCK-MOCK-OK model=claude-haiku-5-5`.
The mock returns this fixed marker for every prompt. GitHub Actions sends a synthetic ticket through
the loopback HTTPS gateway on its fresh mock kind cluster. It verifies the Haiku reply and the dispatch
with the mock's request counters.

A recommendation needs an approved live Haiku backend. Live inference sends the excerpt to the
provider. Of the [inference profiles](../README.md#profiles-and-models), use `anthropic` (API key).
`bedrock` serves Haiku too, but has not been tried against AWS yet.

For a real issue, write an excerpt of up to 2,000 characters and review it. Include the title, the
observed and expected behavior or the request, and any relevant impact. Remove credentials, personal
data, private logs and unnecessary links. Treat ticket text as untrusted and keep it out of shell
code. Get approval for the call and the excerpt. Then paste the excerpt into the MCP `message` field.
For the example above, a recommendation might classify the issue as a low-priority bug, summarize the
missing help entry, and ask the maintainer to check whether `make help` lists the `diag` target.
