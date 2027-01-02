# docs

Guides and reference for people who run or change drydock. The [root README](../README.md) has the
quickstart. Each page below stands alone. The pages are grouped by what you want to do. A page that
fits two goals is listed under the first, and its sections are linked under the second.

## Set up and run

- [`pr-review.md`](pr-review.md): install the opt-in `review` agent, configure `hack/pr-review.sh` and
  submit, retrieve or cancel a review of two exact commits.
- [`pr-review-local.md`](pr-review-local.md): run one live review on your own kind cluster with
  `hack/local-review-kind.py`, and learn what the receipt and the cleanup leave behind.
- [`security-review.md`](security-review.md): install the `security-review` and `security-verify`
  agents, run them on a diff by hand or from Claude Code and read the result.
- [`private-repos.md`](private-repos.md): list a private repository, store its token, run an agent on it,
  and rotate or revoke the token.
- [`local-folders.md`](local-folders.md): upload a folder from your computer with `drydock-snapshot` and run an
  agent on it: what is sent, the secret scan, where the files stay, setup and errors.
- [`build-agent.md`](build-agent.md): turn on the opt-in build agents, have one change a public repository and
  apply the patch it returns, with the limits, what a build sandbox can still do and what was not verified.
- [`security-audit.md`](security-audit.md): install the opt-in `security-audit` agent, the lighter
  `security-audit-flash` or the deeper `security-audit-max`, run it on a
  repository at a pinned commit through the gateway and read its findings and coverage. Then
  [check the findings with a second model](security-audit.md#check-the-findings-with-a-second-model): the
  opt-in `finding-check` agent, on `claude-opus-5-6` by default. It did not pass our trial, and the guide says why.
  The opt-in `security-test` build agent [tests one finding by running it](security-audit.md#test-a-finding-by-running-it).
  It has had three trial runs, all on one weakness that is fixed.
- [`check-agents.md`](check-agents.md): install the opt-in `test-gaps`, `docs-check` and `threat-model`
  agents, send them a diff, a repository or a design and read the reply.
- [`ticket-triage.md`](ticket-triage.md): work the GitHub issue inbox, and install the opt-in `triage`
  agent for maintainer-reviewed recommendations.

## Connect a client

- [`orchestrator.md`](orchestrator.md): configure the HTTPS orchestration gateway, register it with
  Claude Code or Codex over MCP, require approval for `invoke_agent` and send a task over A2A.

## Providers and profiles

The root README has a [table of the profiles](../README.md#profiles-and-models) and what each one needs.

- [`deployment.md`](deployment.md): choose a profile, [run Claude on your Anthropic
  key](deployment.md#run-claude-on-your-anthropic-key), and write your own deployment file: pick your OpenRouter
  models and hosts, set reasoning-effort levels, define a persona, use a shipped persona and rebind it
  to another model.
- [`openrouter.md`](openrouter.md): the `openrouter` profile, with the example's eight models and hosts, the
  settings the gateway fixes on each request and how to run it beside the Anthropic key.
- [`selfhosted.md`](selfhosted.md): point drydock at a model server that you run, such as vLLM or Ollama,
  store its key and see what still leaves your network.
- [`bedrock.md`](bedrock.md): the `bedrock` profile, with its private values file, credentials, cost
  limits and live check, and [how to test it against the mock](bedrock.md#test-it-against-the-mock). It has
  not run against AWS yet ([status](bedrock.md#status)).
- [`aws-bootstrap.md`](aws-bootstrap.md): create the invoke role, the monthly budget and its stop in
  your own AWS account with `make aws-plan` and `make aws-up`.
- [`eks.md`](eks.md): run drydock on Amazon EKS. Make the cluster with `make eks-plan` and `make eks-up`, or use
  one you have, install drydock with its mock model, and remove it all again. It has not run on AWS yet
  ([status](eks.md#what-was-verified-and-what-was-not)).
- [`subscription.md`](subscription.md): the opt-in mode that runs an agent on your own Claude plan,
  with setup, token handling, rotation and limits.

## Security

- [`threat-model.md`](threat-model.md): what drydock protects, against whom, which test shows it, what no
  test shows and what you should do. Start here.

These sections of other pages hold more detail:

- [Controller authentication](architecture.md#controller-authentication): why the controller runs in
  `trusted-proxy` mode and where the real boundary is.
- [Known gaps](architecture.md#known-gaps-stated-plainly): the gaps that the threat model does not list, and the
  mechanism behind some that it does.
- [Require approval for invocation](orchestrator.md#require-approval-for-invocation): keep a person in
  the loop for each billed call.
- [Threat model of the AWS wrapper](aws-bootstrap.md#threat-model-of-the-wrapper) and
  [spend protections](aws-bootstrap.md#spend-protections-and-how-fast-each-acts): what `hack/aws.sh`
  defends against and how fast each cost limit acts.
- [Where OpenRouter data goes](openrouter.md#where-your-data-goes) and
  [how the subscription token is handled](subscription.md#how-the-token-is-handled).
- [Where an uploaded folder stays](local-folders.md#where-the-files-are-afterwards) and
  [what the secret scan misses](local-folders.md#the-secret-scan).
- [How a repository token travels](private-repos.md#how-the-token-travels) and
  [the limits of private repositories](private-repos.md#limits-and-risks).
- The rules for scripts that handle credentials are in [`AGENTS.md`](../AGENTS.md#no-secrets).

## Operating and recovering

- [`resilience.md`](resilience.md): the opt-in gateway retries and timeouts, what a retry can cost and
  how `hack/task.sh` recovers a lost answer with `--message-id`.
- Undo a provider: [switch away from OpenRouter](openrouter.md#switching-away),
  [rotate or revoke the subscription token](subscription.md#rotate-or-revoke),
  [rotate or revoke a repository token](private-repos.md#rotate-or-revoke),
  [reset the Bedrock budget stop](aws-bootstrap.md#resetting-the-stop) and
  [remove the AWS objects](aws-bootstrap.md#removal).
- Diagnose an error: [Bedrock errors](bedrock.md#errors) and [OpenRouter errors](openrouter.md#errors).

## Reference

- [`architecture.md`](architecture.md): the M1 stack with its request path and contract table, the
  decisions behind them, the chart, the private orchestration gateway, swap points and known gaps.

`drydock.png` is the logo that the root README shows. `images/` holds the diagrams.
