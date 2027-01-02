# drydock threat model

drydock runs AI agents that an operator declares in configuration. People call them over MCP or A2A. An agent
may read a public GitHub repository that nobody has checked, a private one that the operator has listed, or
a [folder that a caller uploaded](local-folders.md).
This page says what drydock protects, against whom, and which test shows it.

It also says what no test shows. If a row has no test, read it as a claim and not as a fact.

This page was last checked against commit `b10eb5b`, with kagent 1.1.1, Agent Substrate 1.1.0 and
agentgateway 1.8.1. To see what has changed since then, run `git log --oneline b10eb5b..HEAD`.

## In short

- **Best tested:** who can create an agent and in what shape, which ordinary pods can reach the control plane,
  how provider keys are handled on your workstation, and what a hostile repository can change in the agent
  that reads it.
- **Tested in part:** what a program inside a sandbox can reach. One test runs a shell there and tries a few
  addresses. The rules also allow one outside address that drydock does not need (A3). No test tries to break
  out of a sandbox.
- **Not there by default:** isolation between callers. All clients that drydock ships share one identity, so
  everyone who uses them can read everyone else's work.
- **Off by default, and wider when on:** a [build agent](build-agent.md) has a shell, runs the repository's
  code and can connect to more places (A13). No real model has run one.
- **Not tested in CI:** how often a real model follows instructions that someone planted in a repository. The
  model in our tests is a mock that follows a script. We measured it once by hand: none of 20 runs followed them.
  That is a small sample, with one model and a weakness that is easy to find
  ([the result and its limits](#one-measurement-with-a-real-model)).
- **Checked only by hand, once:** that the GitHub token of a listed private repository stays out of the running
  agent (A11).
- **Never promised:** that a review is correct. Text in a repository can steer a model.
- **The worst case:** a result that steers your own assistant. On local kind, an assistant that can run
  commands under your account can reach the whole cluster and the provider keys stored in it. drydock cannot
  prevent that.

## What you should do

1. **Read each shell command before you let it run, while your assistant works with results.** Turn off every
   automatic approval until it is done with them. A result can hold instructions, and your assistant can reach
   the cluster. Safer still: read results with an assistant under a second user account on your computer that
   can use neither Docker nor the cluster. That account cannot call drydock, so copy the result over to it.
   (Boundary 7)
2. **At a macOS keychain prompt, click Allow and never Always Allow.** Always Allow lets any program of yours
   read the key with no prompt. Deny a prompt that appears when you did not just start a drydock script that
   needs a key. (W4)
3. **Check each run before you allow it, and name the agent yourself.** Turn on the
   [approval setting](orchestrator.md#require-approval-for-invocation) that `make orchestrator` prints. It
   covers only `invoke_agent`, the call that starts a run. If the gateway has a decision model, two other
   calls send your text to that model's provider, and the setting does not make your client ask first:
   `suggest_agent`, and `prepare_invoke` when you name no agent. To be asked, add both tools to the setting.
   In Claude Code, that is `mcp__drydock__suggest_agent` and `mcp__drydock__prepare_invoke` in the `ask` list.
   In Codex, it is one more table like the printed one for each tool. (C10)
4. **Set a credit limit with your model provider.** drydock has no spending limit.
5. **Point agents only at repositories and folders that hold no secrets** and whose code you may send to your
   provider. Nothing filters what an agent reads. Before you [list a private repository](private-repos.md),
   read its limits, and give its token read access to that repository only. Before you
   [send a folder](local-folders.md), read the list in the preview: its secret scan misses things. (P2, F8)
6. **Give your own agents the warning that the shipped agents have.** Every shipped agent is told to treat
   what it reads as untrusted. An agent that you write has only your words, so copy the warning from a file in
   [`charts/drydock/personas/`](../charts/drydock/personas/). It lowers the risk and does not remove it. (R6)
7. **Check what an agent did not read.** Before you trust an empty list of findings, check which agent ran.
   The audit agents, `test-gaps`, `docs-check` and `finding-check` also write a `coverage` line that says what
   they read. If it says that nothing was read, the empty list means nothing. The `coverage` line of the `threat-model` agent
   lists the trust boundaries it found and not what it read. If it lists none, the empty list means nothing
   either. The model writes that line itself, so it can be wrong too. See [checking agents](check-agents.md).
8. **Treat everyone who uses the shipped clients as one person.** To separate people, give each an account of
   their own in `orchestration.allowedSubjects`, with no other rights in the cluster. The shipped clients
   cannot use such an account, so each person also needs a client setup of their own. While a private
   repository is listed, only one account is allowed, and everyone who uses it can run agents on that
   repository. Do not admit the subscription agent when anyone else can call the gateway. (Another caller)
9. **Give drydock a cluster of its own if you can,** with a network that enforces NetworkPolicy. Let only
   administrators create host-network or privileged pods, or pods that mount files of the node, in any
   namespace. Keep the other rights that go around the network rules, read Secrets or issue tokens to
   administrators too.
   ([The list](#who-can-reach-the-controller))
10. **Run `make orchestration` after every upgrade.** `make profile` keeps the older filter, which does not
    know the newer checks and limits. (R12)
11. **Replace a provider key with `--rotate-keys`.** Off CI an apply keeps a key Secret that is already in the
    cluster. So revoking a key at the provider and changing it in the keyring does not change the copy in the
    cluster. Store the new key with `hack/secret.sh set`, then run `hack/profile.sh --rotate-keys` with your
    usual selection and `DRYDOCK_VALUES`, which replaces that copy. `make profile` has no such flag.

## Words on this page

| Word | Meaning |
|---|---|
| **Gateway** | The HTTPS address that callers use. Behind it, drydock's own **filter** checks every call |
| **Inference gateway** | A second gateway. It adds the provider key to an agent's model calls |
| **Egress gateway** | Substrate's gateway. All traffic that leaves a sandbox goes through it |
| **Controller** | kagent's control plane. It stores agents and sessions and starts runs |
| **Harness** | The program in the sandbox that talks to the model and offers it tools |
| **Build agent** | An agent declared with `harness: build`: a shell that changes code and returns a patch. Off by default. See [Build agents](build-agent.md) |
| **Worker** | The pod in which the sandboxes run. All agents share it |
| **Host-network pod** | A pod that uses the network of its node (`hostNetwork: true`) and not one of its own. The network rules do not hold it back |
| **Receipt** | The answer to `prepare_invoke`. It names the agent, the repository, the commit and a message ID, before anything runs |
| **Run agent** | The separate agent that the filter creates for a run on one repository or one snapshot. Other drydock documents say "per-request Agent" |
| **Snapshot** | A one-commit copy of a folder on a caller's computer, made and uploaded by the `drydock-snapshot` command. See [Local folders](local-folders.md) |
| **Snapshot store** | The pod that keeps uploaded snapshots for a while, so that kagent can clone one for a run |
| **Listed private repository** | A private GitHub repository that the operator names in the setting `orchestration.privateRepositories`, with the Secret that holds its token. The list is empty by default. See [Private repositories](private-repos.md) |
| **Decision model** | An optional small model that picks the agent when a caller names none |
| **Under pressure** | More run agents exist than three quarters of `orchestration.maxRuns`: more than 15 by default. The filter then removes the oldest ones until that number is left. It spares every run agent younger than 6 minutes (by default) |

## What we protect

| Asset | Where it lives |
|---|---|
| Model provider keys | Your OS keyring, then a Kubernetes Secret that only the inference gateway needs |
| AWS session credentials, for the [`bedrock` profile](bedrock.md#credentials) | A Kubernetes Secret that only the inference gateway needs. They come from your AWS sign-in, never enter the keyring, and last one hour |
| The key of a [model server that you run](selfhosted.md), if it takes one | A Kubernetes Secret that you create, that only the inference gateway needs |
| Your Claude token, in the opt-in [subscription mode](subscription.md) | A Kubernetes Secret, used by the egress gateway |
| GitHub tokens for listed private repositories | Kubernetes Secrets that you create, used by the egress gateway |
| The code of listed private repositories | The run agent and its saved sessions, and your model provider |
| The files of uploaded folders | The snapshot store's temporary volume, then the run agent and its saved sessions, and your model provider |
| Callers' tokens | In each request. They last at least 10 minutes. With a long time limit, `hack/task.sh` asks for a token that lasts a little longer than the task may |
| The gateway's TLS key | A Kubernetes Secret |
| Your [deployment files](deployment.md) (`DRYDOCK_VALUES`) | Your machine. They control the whole chart: who is admitted, which agents exist and can be called, which private repositories they may read and which filter image runs |
| Callers' requests, sessions and results | kagent's database and Substrate's object store, inside the cluster |
| The right to create and run agents | The controller and the Kubernetes API |
| Your money | Every model call on a live profile is billed |
| Room to run | The node's disk and the worker, which all agents share |
| The honesty of a result | Nowhere. No component can guarantee it |
| Your workstation and its cluster credentials | Your machine |

agentgateway's controller and Substrate's `k8s-credential-provider` fetch the Secrets above for the gateways,
and their rights reach further than that job needs: the first can read every Secret in the cluster, and the
second can read any Secret by name. Substrate's `ate-controller` can read any Secret too, through its right to
create Deployments, and kagent's controller can read every Secret in `kagent`. See
[what drydock does not defend against](#what-drydock-does-not-defend-against).

## Trust boundaries

<p align="center"><img src="images/trust-boundaries.svg" alt="Map of your machine, the cluster with its sandbox, GitHub and the model provider, with the seven trust boundaries numbered. Repositories and results are marked untrusted." width="880"></p>

1. **Caller to gateway.** HTTPS and a short-lived Kubernetes token. The filter checks the token, the caller
   and the agent name. An uploaded folder comes in here too, and the filter relays it to the snapshot store.
2. **Inside the cluster.** The gateway, the filter and the controller speak plain HTTP to each other, and the
   caller's own token travels with the request. Whoever can read that traffic, for example on the node, can
   use the token until it expires. The controller decides which sessions belong to that caller.
3. **Sandbox to everything else.** Substrate runs the agent under gVisor and sends its traffic through the
   egress gateway.
4. **Inference gateway to model provider.** The gateway adds the key, and your prompts and code go to the
   provider of the agent's model, and so does what an agent reads of an uploaded folder. For a [self-hosted
   model](selfhosted.md) that is the URL you declared. It can be inside the cluster or outside it, and with
   an `http` URL nothing on the way is encrypted. drydock does not check who runs that server. A deployment
   file decides to which address the key of a Secret in `drydock-inference` is sent, so read a file from
   anyone else before you list it: a `selfhosted` provider cannot name drydock's own provider Secrets, but
   a `bedrock` provider's `baseURL` can still take the Bedrock session token to any `https` address.
5. **Cluster to GitHub.** A [build agent's](build-agent.md) sandbox can also connect to `github.com` itself
   (A13). For a public repository, the filter asks GitHub about it and kagent clones it, both
   without a credential. GitHub learns which repository and commit you run on. For a listed private repository
   the filter asks GitHub nothing. kagent clones it, and the egress gateway adds your token to that request.
   For an uploaded folder nothing goes to GitHub: kagent clones the snapshot from the store, in the cluster.
6. **Workstation to cluster.** The operator's scripts hold cluster-admin rights on the local cluster.
7. **Result to reader.** A result is untrusted text, and the reader is often an assistant that can do more
   than the agent that wrote it. This matters most on local kind. Every shipped client gets its token with the
   cluster's admin kubeconfig, so an assistant that can run commands under the same account can use that
   kubeconfig too. If it follows an instruction in a result, it can reach the whole cluster and read the
   provider keys stored there. No keychain prompt stops it.

## Attackers

| Attacker | What they control |
|---|---|
| **Repository author** | Every byte of a repository, uploaded folder, diff, design or ticket that an agent reads and, through a steered agent, the text of a result that you or your assistant reads |
| **Manipulated agent** | The agent's tool calls and its answer, from inside the sandbox |
| **Another caller** | A valid token for the same gateway |
| **Cluster neighbour** | An ordinary pod in the same cluster, with no credential. A host-network or privileged pod can do more: see [Who can reach the controller](#who-can-reach-the-controller) |
| **Hostile workstation environment** | Environment variables, config files and untracked files on the operator's machine, but not code that already runs as the operator |
| **Compromised upstream** | An image, chart or tool that drydock downloads |
| **Model provider** | Sees everything sent to it, and writes the replies that drive the agent |

## How to read the tables

**Status**

| Status | Meaning |
|---|---|
| **Proven in CI** | A test fails if the claim stops being true, within the limits in the row |
| **Partly proven** | A test covers some of the claim. The row says what is missing |
| **No test** | drydock or a project it builds on makes or implies the claim, and no test here checks it. If it was checked by hand, the row says so |

CI also checks that every test named on this page is in the file named beside it. A maintainer with
administrator rights can merge a change whose checks have not passed.

**Kind of test**

| Kind | What it runs on |
|---|---|
| Cluster | A real kind cluster in CI, on arm64, with the mock model |
| Render | The Helm chart's output. No cluster |
| Unit | Go code against fakes |
| Script | The real shell scripts, with stand-ins for kubectl, helm and the keyring |

**From** names the project whose code enforces the claim. "drydock config" means that drydock turns on, and
checks, a control that another project built.

Cluster tests run on pull requests that change a file the cluster tests use, and on every push to `main` except
where GitHub's records show that the same tests really ran, and passed, on the same tree in the merged pull
request's CI run. The nightly run does not include them.

## Repository author

| # | Claim | From | Status | Evidence and limits |
|---|---|---|---|---|
| R1 | A shipped agent other than `build` and `security-test` is offered no shell | kagent, drydock config | Proven in CI | Cluster: `TestPersonaModelRequestHasNoShell` (`test/e2e/builtin_tools_test.go`) reads the tool list that the model receives, for two agents, and checks that no earlier model request on that cluster offered a shell. The other agents rest on the same cluster-wide setting. The opt-in `build` and `security-test` agents and the opt-in subscription agent are not covered and do have a shell |
| R2 | A run agent is offered no shell either, unless it is a build agent's | kagent, drydock config | Proven in CI | Cluster: `TestHostileRepository` (`test/e2e/hostile_repo_test.go`) reads the tool list of one: file tools and a tool to ask the user, and nothing else. The list stays the same after the agent has read and written files. It runs one agent, `sample`. `TestPerRequestAgentAdmission` (`test/e2e/security_test.go`) shows that the cluster refuses a run agent with another harness while build agents are off. With them on, its rule also admits the `drydock-build` harness (A16) |
| R3 | Agents have no memory, so one run cannot teach the next | kagent, drydock config | Proven in CI | Cluster: `TestNoHarnessHasMemory` (`test/e2e/builtin_tools_test.go`). Render: `TestNoRenderedHarnessHasMemory` (`charts/no_memory_test.go`) |
| R4 | A file that an agent writes does not reach another session | Substrate and kagent | Proven in CI | Cluster: `TestHostileRepository` (`test/e2e/hostile_repo_test.go`) writes one file in the checkout and one in the directory for skills. The next session of the same agent finds neither. The part about skills counts only if the agent could write there: it could in the CI run for this commit, but the test would also pass if it could not. Other places are not tried |
| R5 | An agent reads the commit that was approved | kagent and drydock | Proven in CI | Cluster: `TestHostileRepository` (`test/e2e/hostile_repo_test.go`) reads the commit ID and a marker file from the checkout. That commit is not the newest one, so a checkout of the default branch would fail the test. It does not compare every file. GitHub can also serve a commit that exists only in a fork, under the address of the parent repository. The check and the clone then both succeed for code that the parent does not contain. For a listed private repository the gateway does not ask GitHub about the commit: a wrong one shows only as a run that does not start |
| R6 | Each of the sixteen shipped agents is told to treat what it reads as untrusted | drydock | Proven in CI | Render, for the words in the prompt: `TestSamplePromptContract` (`charts/general_purpose_test.go`), `TestSecurityAuditPromptContract` (`charts/security_audit_test.go`), `TestSecurityAuditMaxSharesThePrompt` (`charts/security_audit_test.go`), `TestSecurityAuditFlashSharesThePrompt` (`charts/security_audit_test.go`), `TestPersonaPromptContract` (`charts/personas_test.go`) for `security-review` and `security-verify`, `TestGeneralPersonaOverlays` (`charts/general_purpose_test.go`) for `general-fast` and `general-deep`, `TestReviewOverlay` (`charts/charts_test.go`), `TestTriageOverlay` (`charts/triage_test.go`), and `TestReportPersonaPromptContract` (`charts/report_personas_test.go`) for `test-gaps`, `docs-check`, `finding-check` and `threat-model`, and `TestBuildPersonaPromptContract` (`charts/build_test.go`) for `build`, and `TestSecurityTestPromptContract` (`charts/security_test_persona_test.go`) for `security-test`. The last two are also told never to commit or push. No test shows that a model obeys ([one measurement](#one-measurement-with-a-real-model)). Your own agents have only the words that you write. The opt-in subscription agent has no such warning |
| R7 | The PR review client refuses a malformed result, or one that points outside the diff | drydock | Proven in CI | Unit: `TestValidateRejectsMalformedAndUnanchoredResults` (`internal/prreview/result_test.go`). This is only for `hack/pr-review.sh`. Nothing validates the replies of other agents |
| R8 | Instruction files in a repository (`AGENTS.md`, `CLAUDE.md`, skills and the like) do not become the agent's own instructions | kagent | Proven in CI | Cluster: `TestHostileRepository` (`test/e2e/hostile_repo_test.go`). No planted text is in the first model request, the repository adds no tool, and its `.claude/settings.json` has no effect. The text reaches the model only when the agent reads the file. Whether a model then follows it is another question, and no test answers it ([one measurement](#one-measurement-with-a-real-model)). This was tried with the `kagent-default` harness only. For a build agent, which runs Claude Code, nobody has checked whether a repository's instruction files or `.claude/` settings take effect |
| R9 | A strange file name does not break the task's answer | kagent and drydock | Proven in CI | Cluster: `TestHostileRepository` (`test/e2e/hostile_repo_test.go`) lists names that hold an instruction, quotes, a line break and a terminal code. The answer that the caller gets is still valid JSON. The test also looks for those names in the filter's log, but the filter logged nothing during the test, so that shows little |
| R10 | Reading or searching a very large file returns a bounded part of it | kagent | Proven in CI | Cluster: `TestHostileRepository` (`test/e2e/hostile_repo_test.go`), with a file of 486 KB and lines of 100 KB and 1.2 MB. A repository with very many files is not tested |
| R11 | Only an agent that is declared for it gets a repository | drydock | Proven in CI | Cluster: `TestPerRequestRefusals` (`test/e2e/per_request_test.go`) for the gateway, `TestPerRequestAgentAdmission` (`test/e2e/security_test.go`) for the cluster's own rule. Unit: `TestWorkspaceAgentRefused` (`internal/orchestration/workspace_agents_test.go`). Render: `TestWorkspaceAgentsShippedPersonas` (`charts/workspace_agents_test.go`). See [Which agents get a repository](#which-agents-get-a-repository) |
| R12 | A public repository over the size limit is refused before a run agent is created for it | drydock | Partly proven | Unit, against a fake GitHub: `TestRepositorySizeVerdicts` (`internal/orchestration/repo_size_test.go`), `TestWorkspaceSizeRefusals` (`internal/orchestration/repo_size_test.go`), `TestRepositoryCheckoutGrowth` (`internal/orchestration/repo_size_test.go`). Cluster: `TestPerRequestRefusals` (`test/e2e/per_request_test.go`) asks for one very large repository. It accepts "too large" and "size unknown" alike, and skips the step when GitHub's request limit is used up. A listed private repository is not checked. See [The size limit](#the-size-limit) |

### Which agents get a repository

An agent needs `workspace: true` in its configuration. Of the sixteen shipped agents, ten have it: `sample`,
`security-audit`, `security-audit-flash`, `security-audit-max`, `general-fast`, `general-deep`, `docs-check`,
`finding-check`, `build` and `security-test`.
The other six read only your message, and a run that gives them a repository is refused: `review`, `triage`,
`security-review`, `security-verify`, `test-gaps` and `threat-model`. An uploaded folder goes by the same rule,
except for `build` and `security-test`: a build agent takes a public `github.com` repository only, no folder and
no listed private one (A15). For your own agents you decide. An agent that gets a repository may still read little of it.

### The size limit

The limit is 250 MiB by default. You cannot turn it off for public repositories, but you can raise it to
102400 MiB, which is no limit in practice. The gateway asks GitHub for the list of files and adds up their
sizes. It counts files only, so a repository with very many directories takes more room than the sum. An
incomplete or unusable answer refuses the run. The snapshot store holds an uploaded folder to the same limit
(F4).

The size is not checked in four cases:

- **The repository is a listed private one.** The gateway asks GitHub nothing about it, and the receipt says
  `size_check: not_checked`. Cluster: `TestPrivateRepository` (`test/e2e/private_repository_test.go`). Unit:
  `TestPrivateRepositoryRunAsksGitHubNothing` (`internal/orchestration/private_repos_test.go`).
- **GitHub's request limit is used up.** GitHub answers 60 anonymous requests an hour for each address. After
  that the run goes on, and the receipt says `size_check: not_checked`. A caller can use up the 60 on purpose.
  Unit: `TestRepositorySizeRequestLimit` (`internal/orchestration/repo_size_test.go`).
- **The run agent already exists.** The gateway checks before it creates one. Sending the approved message
  again does not check again. Unit:
  `TestWorkspaceSizeExistingAgent` (`internal/orchestration/repo_size_test.go`).
- **The filter image is older than the check.** An older image also ignores the other limits that you can set
  (`maxRuns`, `runStartMinutes`, `runMaxAgeHours`, `routingConfidence`, `resultPageKiB`) and uses their
  defaults. It ignores `maxCalls` too: its pod has the memory limit without that cap. An image from before
  `list_runs` has no such tool, so `listRuns` does nothing there. Run `make orchestration` after an upgrade.

## Manipulated agent

**The opt-in subscription agent is different.** It runs another harness, which has a shell. A3 and A5 were not
tested with it. Its model calls go through the egress gateway straight to Anthropic and not through the
inference gateway, so A6, D3 and P1 do not apply to it. The gateway serves it only when you name it in
`orchestration.allowedAgents`. Every admitted caller can then have it run commands in its sandbox and spend
your Claude plan.

**An opt-in [build agent](build-agent.md), such as `build` or `security-test`, is different too.** It runs Claude
Code with a shell, and it runs code from the repository, so assume that a hostile repository controls the sandbox. A3 does not hold for it: its
sandbox can also reach the origins in `build.egressOrigins`, and can send them what it holds (A13). It can call
every chat model of the inference gateway (A6). The list of tools that it is offered is not a boundary. It holds
no credential that can push (A14, A15). Every admitted caller can use it (C13). A4 and A5 were not tested with its
harness. Its patch is untrusted text (A17).

| # | Claim | From | Status | Evidence and limits |
|---|---|---|---|---|
| A1 | No provider key is in a sandbox | drydock and Substrate | Partly proven | Render: `TestInvariants` (`charts/charts_test.go`) shows that no agent's model settings name a key. Cluster: `TestHostileRepository` (`test/e2e/hostile_repo_test.go`) stores a random key in the cluster and searches a sandbox for it: the environment and the directories where a key could have been put. It finds neither the key nor a Kubernetes service account. It cannot search `/root` at all, or a few single entries elsewhere. With the mock model nothing uses that key, so the test says nothing about a key in use |
| A2 | A run on a public repository carries no Git credential. A run on a listed private repository carries only a reference to the Secret that the operator named for it | drydock | Proven in CI | Cluster: `TestPerRequestAgentAdmission` (`test/e2e/security_test.go`) shows that both credential fields are refused for a repository that is not listed. `TestPrivateRepository` (`test/e2e/private_repository_test.go`) shows that a listed one is admitted only with its own Secret, that a caller cannot pass a credential, and that the run agent names exactly the listed Secret. That Secret does not exist in CI, so nothing is cloned. The address must match the list exactly: with other capital letters it counts as not listed |
| A3 | A sandbox can connect to three destinations and no others: the inference gateway, the controller and `https://api.openai.com`. A build agent's sandbox is the exception (A13) | kagent and Substrate | Partly proven | The list of three is read in the code of kagent 1.1.1 and in drydock's chart. No test compares it with a running sandbox. Cluster: `TestSandboxNetworkFromInside` (`test/e2e/sandbox_inside_test.go`) turns a shell on for the length of the test and tries from inside. The controller answers. An outside name and the Kubernetes API's name do not resolve. Plain HTTP to one outside address and to the API's address is refused. HTTPS to an outside address is not tried, `api.openai.com` included. For HTTPS to the API's address, the test checks only that no successful answer comes back. Other services in the cluster are not tried. See [Where a sandbox can connect](#where-a-sandbox-can-connect) |
| A4 | gVisor separates the agent from the node | Substrate | Partly proven | Cluster: `TestHostileRepository` (`test/e2e/hostile_repo_test.go`) reads the kernel version inside the sandbox. It is gVisor's and not the node's. No test tries to break out. Worker pods are not privileged, but run as root with powerful capabilities, a host path and no seccomp or AppArmor profile, so neither `baseline` nor `restricted` Pod Security admits them. That is read in the source of Substrate 1.1.0, not on a running pod |
| A5 | A sandbox cannot pass itself off as a caller | Substrate and kagent | Partly proven | Cluster: `TestSandboxNetworkFromInside` (`test/e2e/sandbox_inside_test.go`) asks the controller for its list of sessions. With no credential the request is refused. With a made-up credential, Substrate puts the sandbox's own identity in its place: the list holds the session that runs in this sandbox, and not an earlier session of the same caller. The test does not send a real token of someone else, or a made-up one that names a Kubernetes account. It writes the header in one way only, and asks the controller for nothing else |
| A6 | Only declared models can be called through the inference gateway | agentgateway, drydock config | Partly proven | Cluster: `TestGatewayRejectsUnknownModel` (`test/e2e/gateway_test.go`) tries four names that are not declared, as chat requests only. Other kinds of request are not tried. The list is for the whole gateway: it does not tie an agent to one model |
| A7 | Agents cannot reach the decision model | drydock | Proven in CI | Cluster: `TestDecisionsListenerAdmitsOnlyTheFilter` (`test/e2e/security_test.go`) tries to connect from four pods. Only one gets through: a pod in the filter's namespace with the filter's label. A sandbox's traffic would arrive from the egress gateway. For that path the test reads the network rule, which does not admit it, and does not try to connect |
| A8 | The controller cannot change agents, their templates or their model settings, and cannot read or change Secrets outside `kagent` | drydock, kagent, drydock config | Proven in CI | Cluster: `TestKagentControllerCannotWriteConfig` (`test/e2e/security_test.go`) tries it as dry runs, an agent's egress rules included. The same rule covers kagent's other object kinds, which the test does not try. `TestKagentControllerRightsStayInKagent` (`test/e2e/security_test.go`) asks the cluster what the controller's account may do: it may not read or write Secrets or ConfigMaps in `drydock-inference`, `ate-system`, `kube-system` or `default`, or across all namespaces. It still reads and writes every Secret and ConfigMap in its own namespace, `kagent` |
| A9 | kagent's cluster-admin tool server and its example agents are not installed | drydock config | Proven in CI | Cluster: `TestKagentServiceAccountsAreNotClusterAdmin` (`test/e2e/kagent_tools_test.go`), `TestKagentInstallsNoExampleAgents` (`test/e2e/security_test.go`) |
| A10 | In subscription mode, the sandbox holds a placeholder and not your token | kagent and Substrate, drydock config | Partly proven | Render: `TestSubscriptionPins` (`charts/charts_test.go`). By hand: runs on a real plan completed in December 2026, before drydock moved to kagent 1.1.0. No search of the sandbox for the token is on record, and no repeat since. A manipulated agent can still spend your plan |
| A11 | A running agent never holds the GitHub token of a listed private repository | kagent and Substrate | No test | CI has no such token. It was checked once by hand, on a throwaway kind cluster with a real private repository. The environment, processes, files and Git settings of the running agent held no trace of the token, and `github.com` was out of its reach. The search did not cover the memory of processes or compressed content. During the clone, the sandbox holds a placeholder and the egress gateway puts the token in its place. A flaw in Git at that step could reach every repository that the token covers. See [what was verified](private-repos.md#what-was-verified-and-what-was-not) |
| A12 | Text in a request cannot add a line to the inference gateway's log | agentgateway, drydock config | Proven in CI | Cluster: `TestInferenceAccessLogKeepsRequestTextOnOneLine` (`test/e2e/gateway_test.go`) sends a line break in one field of one kind of request and finds it in one JSON log line. The text is still in the log, escaped. Other fields are not tried; they go through the same JSON writer |
| A13 | A build agent's sandbox can connect to the inference gateway, the controller and the origins in `build.egressOrigins`, and nowhere else | kagent and Substrate, drydock config | Partly proven | Cluster: `TestBuildAgentEgress` (`test/e2e/build_test.go`) runs an agent of the release and asks from its shell. The Go module proxy answers. Ten other targets are refused, an outside site, `api.openai.com`, `api.anthropic.com`, `storage.googleapis.com`, the Kubernetes API and the decision model's port among them. They are a sample: the test does not prove it for every address. It also compares the release's egress list with the default one. Of the listed origins, only the module proxy's answer is checked. Render: `TestBuildRejections` (`charts/build_test.go`): the chart refuses names inside the cluster as origins, but not a public name that points into it, so list public hostnames only |
| A14 | A build agent's sandbox holds no provider key and no Kubernetes service account token, and no `x-api-key` header from it reaches the model | Substrate, drydock and agentgateway | Partly proven | Cluster: `TestBuildSandboxHoldsNoCredential` (`test/e2e/build_test.go`) searches the environment, the processes and the token files from inside, and the mock receives no such header for the build agent's model. With the mock no key is in use. No real provider has been tried. Render: `TestBuildObjects` (`charts/build_test.go`) shows that the chart renders no Secret, and that the `openrouter` and `selfhosted` chat models drop that header while build is on. `TestBedrockModels` (`charts/charts_test.go`) shows the same for `bedrock` ones |
| A15 | A build run takes one public `github.com` repository, with no Git credential | drydock | Proven in CI | Cluster: `TestBuildAgentAdmission` (`test/e2e/build_test.go`) asks the API server with the filter's identity: a credential, a branch, another host, an uploaded folder and no repository are each refused. `TestBuildAgentRunsThroughGateway` (`test/e2e/build_test.go`) shows the gateway's own refusals. Unit: `TestBuildAgentRefusals` (`internal/orchestration/build_test.go`) |
| A16 | The gateway can create a run agent with a shell only for a build agent's template, and only with the `drydock-build` egress list | drydock | Proven in CI | Cluster: `TestBuildAgentAdmission` (`test/e2e/build_test.go`) asks the API server for the build harness with another template, the build template with another harness, and every other egress list, and each is refused. `TestOnlyBuildAgentsUseTheBuildHarness` (`test/e2e/build_test.go`) finds no standing Agent on that harness, and `TestReviewAgentsHaveNoShellBesideBuild` (`test/e2e/build_test.go`) finds no shell offered to the review agents. Render: `TestBuildOffRendersNothing` (`charts/build_test.go`) for the release with build agents off. The rule binds the gateway's account, not an administrator |
| A17 | A build agent's patch comes with its base commit, length and checksum, so a copy that was cut or changed shows | drydock | Proven in CI | Unit: `TestBuildAgentPatch` (`images/images_test.go`), `TestBuildAgentPatchRefusals` (`images/images_test.go`), `TestBuildAgentPatchLimit` (`images/images_test.go`). Cluster: `TestBuildAgentRunsThroughGateway` (`test/e2e/build_test.go`) reads a patch back whole from the task. This does not show that the patch is good: the sandbox can print any patch with a matching checksum. Read it before you apply it |

### Where a sandbox can connect

kagent writes a list of allowed destinations for each agent, and Substrate's egress gateway enforces it. For
every agent that drydock's chart declares, except build agents and the opt-in subscription agent, the list is:

- **The inference gateway,** for model calls.
- **The controller,** which keeps the agent's sessions (A5).
- **`https://api.openai.com`,** which drydock does not need. kagent 1.1.1 adds it for every model of type
  `OpenAI`. All of drydock's chat models have that type, whoever serves them, because that is how kagent talks
  to the inference gateway.

drydock sends nothing to `api.openai.com` and no key for it. The agents that have this address have no tool that
can make a request to it. A program that got to run in a sandbox could use it to send out what the sandbox holds.
[kagent has fixed this](https://github.com/kagent-dev/kagent/pull/3537) on its main branch, but 1.1.1 does not have
the fix. The address goes away when drydock moves to a kagent release that has it.

While kagent prepares a run agent, the preparation can also reach `github.com`, to clone the repository. The
running agent cannot. That is read in kagent's code and was checked once by hand (A11). No test covers it.
For an uploaded folder, the preparation reaches the snapshot store in the same way, and the running agent
cannot (F7).

A [build agent's](build-agent.md) list is the inference gateway, the controller and the origins in
`build.egressOrigins`, by default `proxy.golang.org`, `sum.golang.org`, `github.com`,
`release-assets.githubusercontent.com`, `dl.k8s.io` and `get.helm.sh`, all over `https`. It does not have
`api.openai.com`, because its model settings have the type `Anthropic`. No credential goes with any of these
origins. Whatever the sandbox holds, it can send to each of them (A13).

The subscription agent's list is the controller and `https://api.anthropic.com`. That is only read in the
code.

## Another caller

**By default there is no isolation between callers.** Every client that drydock ships uses one shared account.
C1 to C4 separate people only after an operator gives each of them an account and admits it at the gateway.
The shipped clients cannot use such an account. While a private repository is listed, the operator cannot
admit a second one (C12).

| # | Claim | From | Status | Evidence and limits |
|---|---|---|---|---|
| C1 | Through the gateway, a caller cannot read or list another caller's work, finished or running | kagent and drydock | Proven in CI | Cluster: `TestGatewayReviewAcceptance` (`test/gatewayreview/acceptance_test.go`) for finished tasks, `TestGatewayReviewHistoryCompleteness` (`test/gatewayreview/history_test.go`) for running ones, `TestRunSessionsListedOnlyToTheirCaller` (`test/e2e/security_test.go`) for repository runs |
| C2 | A caller cannot add to another caller's conversation | drydock and kagent | Proven in CI | Cluster: `TestGatewayReviewAcceptance` (`test/gatewayreview/acceptance_test.go`). Unit: `TestSendMessageOwnership` (`internal/orchestration/ownership_test.go`) |
| C3 | A caller cannot cancel another caller's task | kagent | Partly proven | Cluster: `TestGatewayReviewAcceptance` (`test/gatewayreview/acceptance_test.go`) tries it over A2A, on a finished task. `TestGatewayCancelTwoCallers` (`test/gatewayreview/cancel_test.go`) tries `cancel_task` over MCP on a running task: the other caller gets `not_found` and the task completes. Unit: `TestCancelTaskRefused` (`internal/orchestration/cancel_task_test.go`). No test tries to cancel a running task over A2A |
| C4 | Two callers who name the same repository get separate run agents, and one cannot use the other's receipt | drydock | Proven in CI | Cluster: `TestGatewayWorkspaceTwoCallers` (`test/gatewayreview/workspace_test.go`) |
| C5 | A caller cannot address a run agent directly | drydock | Proven in CI | Cluster: `TestPerRequestAgentCannotBeNamed` (`test/e2e/security_test.go`), `TestPerRequestAgentsAreMCPOnly` (`test/e2e/security_test.go`) |
| C6 | The number of agents, and of calls one filter pod serves at once, is bounded | Kubernetes, drydock, drydock config | Partly proven | The bound on agents is the agents that the release declares, plus 4, plus `orchestration.maxRuns` (20 by default, 4 to 200). Render: `TestAgentQuotaFollowsMaxRuns` (`charts/limits_test.go`). Cluster: `TestAgentQuota` (`test/e2e/security_test.go`) shows that the quota is active. No test fills it. A filter pod serves at most `orchestration.maxCalls` calls at once (48 by default, 4 to 400) under a memory limit. The cap does not guarantee that the calls fit in that limit: a task result with very many small data items can hold more than 100 MiB for one call, and many such reads at once can still get the pod restarted, with the calls in flight left with an unknown outcome. Unit: `TestCallsAtOnce` (`internal/orchestration/calls_test.go`). Render: `TestFilterSize` (`charts/limits_test.go`). No test fills the cap on a cluster, the memory was not measured in a Linux container, and two replicas have unit tests only. Requests without a valid token are not counted. There is no limit for each caller, so one caller can take every slot, and others then get HTTP 429 |
| C7 | The gateway admits only listed identities, with a token made for it | drydock | Partly proven | Cluster: `TestOrchestratorGatewayRejects` (`test/e2e/orchestrator_test.go`) covers a missing and an invalid token. Unit, against a fake: `TestAuthentication` (`internal/orchestration/handler_test.go`) covers an unlisted identity and a token for another audience |
| C8 | The gateway refuses a token from ten seconds before it expires | drydock | Proven in CI | Unit: `TestAuthenticateTokenExpiry` (`internal/orchestration/identity_test.go`). No cluster test waits for a token to expire. A request that got in just before can still finish. A token that names no expiry time is left to Kubernetes to judge |
| C9 | The account that the shipped clients use cannot issue tokens, read Secrets, open tunnels or create agents | drydock | Partly proven | Cluster: `TestPerRequestCreatorRBAC` (`test/e2e/security_test.go`) shows that this account can neither create nor delete agents. `TestDispatcherRoleAllowsOnlyAgentDiscovery` (`test/e2e/security_test.go`) checks tokens, Secrets and tunnels, but for a stand-in user that holds drydock's caller role. An account that you list yourself keeps every other right it has in the cluster |
| C10 | A person approves each run | The caller's own client | Partly proven | Script: `TestOrchestratorPrintConfig` (`hack/orchestrator_test.go`) shows that drydock prints the right client settings. They cover only `invoke_agent`. The gateway cannot tell whether a person approved. If the gateway has a decision model, two calls send your text to that model's provider before the approval: `suggest_agent`, and `prepare_invoke` when you name no agent. They do not if only one agent can be chosen. Action 3 says how to be asked first, and no test covers that. How sure that model must be is a setting, which goes as low as 0.1 (0.7 by default) |
| C11 | A caller can choose only a reasoning level that the operator listed for that agent | drydock | Proven in CI | Cluster: `TestPerRequestEffortAdmission` (`test/e2e/security_test.go`), `TestPerRequestEffortThroughGateway` (`test/e2e/per_request_test.go`). Unit: `TestEffortRefusals` (`internal/orchestration/effort_test.go`), `TestEffortBinding` (`internal/orchestration/effort_test.go`). It works only for a repository run of an agent that the caller names. The shipped `security-audit`, `security-audit-flash` and `general-deep` list `high` and `max`, and every allowed caller can pick `max`, which can cost more |
| C12 | While a private repository is listed, the gateway cannot be set up with a second caller account | drydock | Proven in CI | Render: `TestPrivateRepositoriesNeedOneCaller` (`charts/private_repositories_test.go`). The chart checks this, and the filter does not check it again. One account is not one person: everyone who can use it can run agents on every listed repository |
| C13 | With the gateway on, every allowed caller can use every agent that you declare. `orchestration.allowedAgents` holds none of them back | drydock | Proven in CI | Render: `TestCallableAgentsWithoutAList` (`charts/callable_agents_test.go`), `TestCallableAgentsKeepsListOrder` (`charts/callable_agents_test.go`), `TestCallableAgentsNullAgent` (`charts/callable_agents_test.go`). Read a file from someone else before you list it in `DRYDOCK_VALUES`: it can open an agent to every caller, at your cost on a live profile. The chart declares `sample`, so it is callable unless your file sets it to `null`. The subscription agent is not declared under `agents`, so only the list opens it: `TestCallableAgentsNeverImpliesTheProbe` (`charts/callable_agents_test.go`) |

## Creating agents

| # | Claim | From | Status | Evidence and limits |
|---|---|---|---|---|
| T1 | The filter can create only one narrow shape of agent, even if the filter is compromised | drydock | Proven in CI | Cluster: `TestPerRequestFilterCreatesOnlyThinAgents` (`test/e2e/security_test.go`) tries real creates. `TestPerRequestAgentAdmission` (`test/e2e/security_test.go`) tries more shapes as dry runs. A compromised filter still sees callers' tokens. It can start the agents that take a repository, on every listed private repository too, and on any caller's snapshot (F3). It can delete every run agent and skip the size limit |
| T2 | No one else can create an agent under a name reserved for run agents, not even the cluster administrator | drydock | Proven in CI | Cluster: `TestPerRequestPrefixIsReserved` (`test/e2e/security_test.go`), as dry runs. An administrator can still remove the rule itself |
| T3 | The filter creates nothing while the cluster's rule for run agents is not being enforced | drydock | Proven in CI | Before each create, the filter sends a trial object that the rule must refuse. If it is not refused, the filter stops. Unit: `TestAgentAPICanary` (`internal/orchestration/kube_test.go`), `TestEnsureRunRefusals` (`internal/orchestration/workspace_test.go`). Cluster: `TestPerRequestCanaryDenialStatus` (`test/e2e/security_test.go`) shows that a real cluster refuses the trial object with the answer that the filter looks for |
| T4 | Agents and sessions left behind are removed | drydock and kagent | Partly proven | Cluster: `TestPerRequestSweepRemovesAFailedAgent` (`test/e2e/cleanup_test.go`) for a run agent that never starts. CI runs it with a limit of 3 minutes. Unit: `TestSweepDefaults` (`internal/orchestration/sweep_test.go`) for the default limit of 6 minutes, `TestSweepPlan` (`internal/orchestration/sweep_test.go`), `TestSweepPlanFollowsLimits` (`internal/orchestration/limits_test.go`) for removal by age (24 hours by default) and under pressure. An operator can change these numbers. Session expiry after 25 idle hours is only checked as a setting: `TestSessionIdleTTLIsInstalled` (`test/e2e/cleanup_test.go`). A session with an unfinished task does not expire |
| T5 | When a private repository leaves the list, its token is not used for a new run and its old runs take no new message | drydock | Proven in CI | Unit: `TestPrivateRepositoryDelisting` (`internal/orchestration/private_repos_test.go`) for old runs. Cluster: `TestPerRequestAgentAdmission` (`test/e2e/security_test.go`) shows that the cluster refuses a credential for a repository that is not listed. Script: `TestProfileScriptCarryLeavesOutPrivateRepositories` (`hack/profile_carry_test.go`) shows that `make profile` does not bring an old entry back. It works once the filter has restarted. A run agent that was created just before can still be cloning with the token, and a turn that is already running goes on. Nothing is erased: see [what stays](private-repos.md#rotate-or-revoke) |

## Uploaded folders

A caller can [send a folder](local-folders.md) from their computer for an agent to read. The gateway relays it
to the snapshot store, a pod of its own, and the run agent is cloned from there. The store is installed only
while `orchestration.snapshotImage` names its image.

| # | Claim | From | Status | Evidence and limits |
|---|---|---|---|---|
| F1 | Only a caller that the gateway admits can upload a folder | drydock | Proven in CI | Unit: `TestUploadNeedsTheCaller` (`internal/orchestration/snapshot_upload_test.go`) gets the same refusal as any other call, before the body is read. `TestUploadRelaysThePack` (`internal/orchestration/snapshot_upload_test.go`) shows that the filter files the snapshot under the caller's own fingerprint and keeps the bearer. Cluster: `TestLocalFolderWorkspace` (`test/e2e/snapshot_test.go`). An admitted caller can upload what it likes, with a client of its own too |
| F2 | Through the gateway, a caller can start a run only on a snapshot of its own | drydock | Proven in CI | Unit: `TestSnapshotWorkspaceRefused` (`internal/orchestration/snapshot_workspace_test.go`). Cluster: `TestLocalFolderWorkspace` (`test/e2e/snapshot_test.go`), where a second caller is told that the snapshot is not there. Callers who share an identity share snapshots, and by default all of them do |
| F3 | A run agent can name no address in the cluster but a snapshot's, at the commit in it, with no credential | drydock | Proven in CI | Render: `TestSnapshotURLAdmission` (`charts/snapshots_test.go`). Cluster: `TestSnapshotAgentAdmission` (`test/e2e/security_test.go`), as dry runs. The rule does not tie a snapshot to a caller. The filter does (F2) |
| F4 | The store keeps only a well-formed one-commit snapshot within the size limit | drydock | Proven in CI | Unit: `TestUploadRefusesASnapshot` (`internal/snapshotstore/store_test.go`), `TestUploadRefusesWhatIsTooLarge` (`internal/snapshotstore/store_test.go`). The limit is the one for repositories. The store does not look for secrets: only the command does (F8) |
| F5 | The store drops a snapshot after a set time, and keeps it on a temporary volume | drydock | Proven in CI | Unit: `TestExpiry` (`internal/snapshotstore/store_test.go`), `TestUploadAgain` (`internal/snapshotstore/store_test.go`). Render: `TestSnapshotStoreObjects` (`charts/snapshots_test.go`). The time is 60 minutes by default and starts again when the same snapshot is sent again. The copy of a run agent lasts longer, like a repository's: by default up to about 49 hours, and longer while a task is unfinished. Nothing wipes the node's disk |
| F6 | The network admits only the filter to the store's write port and the egress gateway to its read port, and the store can connect nowhere | drydock | Partly proven | Render: `TestSnapshotStoreObjects` (`charts/snapshots_test.go`) reads the rule. Cluster: `TestSnapshotStoreNetwork` (`test/e2e/snapshot_test.go`) shows that a pod in `default` and an unlabelled pod in `kagent` reach neither port. No test poses as the egress gateway, and none tries to connect out from the store. Neither port asks for a credential, so this rule is what protects them. The three exceptions of N1 apply |
| F7 | A running agent gets no answer from the store | Substrate and kagent | Proven in CI | Cluster: `TestSandboxNetworkFromInside` (`test/e2e/sandbox_inside_test.go`) tries the store's names and addresses, on both ports, from the shell of a run that was cloned from it. While kagent prepares a run agent, the preparation can connect to the store's read port. It runs kagent's clone and nothing from the repository. No test tries to fetch another snapshot at that step |
| F8 | The command sends nothing when its scan finds a known kind of secret | drydock | Proven in CI | Unit: `TestTake_SecretHits` (`internal/snapshot/scan_test.go`), `TestTake_CredentialNames` (`internal/snapshot/scan_test.go`), `TestTake_PrivateKeys` (`internal/snapshot/scan_test.go`), `TestEncodedKeys_LongValues` (`internal/secretrules/keys_test.go`), `TestExitStatus` (`cmd/drydock-snapshot/main_test.go`). It finds known credential file names, token shapes and private key headers, also inside a string or in base64 that starts at a PEM header, and misses others: an ordinary password in an ordinary file is sent. There is no override |
| F9 | Making a snapshot runs nothing from the folder and does not follow a link out of it | drydock | Proven in CI | Unit: `TestHostile_GitDirectoryRunsNothing` (`internal/snapshot/hostile_test.go`), `TestHostile_LinkToAFileOutside` (`internal/snapshot/hostile_test.go`). The preview opens no connection: `TestPreviewOpensNoConnection` (`cmd/drydock-snapshot/main_test.go`) |
| F10 | On kind, `make orchestration` adds one DNS line, for the store's name alone, and changes nothing else in the settings | drydock | Proven in CI | Script: `TestLocalGatewaySnapshotDNS` (`hack/snapshot_dns_test.go`), `TestClusterCheckSnapshotDNS` (`hack/snapshot_dns_test.go`). Cluster: `TestSnapshotStoreDNS` (`test/e2e/snapshot_test.go`). The line is in `kube-system/coredns`, so it is cluster-wide. No script removes it, uninstalling the chart included. On another cluster you add it yourself |

## Cluster neighbour

| # | Claim | From | Status | Evidence and limits |
|---|---|---|---|---|
| N1 | Another pod cannot connect to the controller, the callers' gateway, the inference gateway, the filter or the mock, unless it is a host-network pod, a privileged pod or a pod with a trusted label | drydock | Proven in CI | Cluster: `TestNetworkPoliciesIsolateTheStack` (`test/e2e/security_test.go`), with an ordinary pod in each of two namespaces. No test tries the three exceptions. The claim needs a cluster network that enforces NetworkPolicy. The inference gateway has no login of its own, so this rule is all that keeps other pods from using your provider key. Substrate's `ate-controller` has the right to change or delete these rules, which is read in its chart and not tested. See [Who can reach the controller](#who-can-reach-the-controller) |
| N2 | The controller refuses a request with no credential, with a text that does not have the form of a token, or with a Kubernetes token made for another service | kagent, drydock config | Proven in CI | Cluster: `TestControllerRequiresAuthentication` (`test/e2e/security_test.go`). These are the only bad credentials it tries. The controller does accept a made-up token with no valid signature, so N1 is the real barrier. No test records that |
| N3 | The bundled database and object store refuse strangers | drydock for the database, Substrate for the object store | Partly proven | A drydock network rule admits only the kagent controller and Substrate's API server to the database. Render: `TestPlatformNetworkPolicies` (`charts/platform_network_policies_test.go`). Cluster: `TestNetworkPoliciesIsolateTheStack` (`test/e2e/security_test.go`), with an ordinary pod in each of two namespaces. `TestDatabaseAdmitsItsClients` (`test/e2e/admitted_clients_test.go`) shows that the two clients still connect. The exceptions of N1 apply, `kubectl exec` and `kubectl port-forward` are not affected, and `helm uninstall drydock` removes the rule and opens the port again. We have not checked the object store: no test tries to connect to it. Both are development-grade |
| N4 | Before the drydock chart is installed, and after it is removed, no pod can reach the controller, unless it is a host-network or privileged pod | drydock | Proven in CI | Cluster: `TestControllerPolicySurvivesChartUninstall` (`test/e2e/uninstall_test.go`) removes the chart and tries to connect from an ordinary pod. Script: `TestInstallKagentBasePolicy` (`hack/install_kagent_policy_test.go`) shows that the rule is applied before kagent is installed. A controller pod that has just started may be open for a moment. See [Who can reach the controller](#who-can-reach-the-controller) |
| N5 | No chart setting turns the security rules off | drydock | Proven in CI | Render: `TestTemplatesStatic` (`charts/charts_test.go`), `TestSecurityCannotBeSwitchedOff` (`charts/charts_test.go`) |
| N6 | The local gateway's certificate authority cannot vouch for any other site | drydock | Proven in CI | Script: `TestLocalGatewayInstalls` (`hack/local_gateway_test.go`) reads the limits of the authority that the script makes. `TestLocalGatewayCAVouchesForNoOtherHost` (`hack/local_gateway_test.go`) shows that clients enforce such limits |
| N7 | Another pod cannot connect to the configuration port of agentgateway's controller (9978), unless it is a host-network pod, a privileged pod or a pod with a gateway's label in `kagent` or `drydock-inference` | drydock | Proven in CI | Render: `TestPlatformNetworkPolicies` (`charts/platform_network_policies_test.go`). Cluster: `TestNetworkPoliciesIsolateTheStack` (`test/e2e/security_test.go`), with an ordinary pod in each of two namespaces. `TestGatewayControllerAdmitsItsGateways` (`test/e2e/admitted_clients_test.go`) shows that the gateways still connect. The rule admits no pod to the controller's other ports, which no test tries. `helm uninstall drydock` removes the rule and opens the port again |
| N8 | The namespace `drydock-inference`, where the provider keys are, refuses a new pod that does not meet the `restricted` Pod Security level, a host-network or privileged pod included | Kubernetes, drydock config | Proven in CI | Script: `TestProfileNamespace` (`hack/profile_namespace_test.go`) and `TestInstallGateway` (`hack/install_gateway_test.go`) show that both scripts set the label. Cluster: `TestInferenceNamespaceEnforcesRestricted` (`test/e2e/gateway_hardening_test.go`) shows, as dry runs, that a privileged pod is refused and that the pods there would be admitted again. `make gateway` and `make profile` set the label, not the chart, so it stays after `helm uninstall drydock`. Whoever may change the namespace can remove it. `kagent` and `ate-system` carry no such label |

### Who can reach the controller

The controller treats every caller that gets in as an administrator of kagent. So what matters is who gets in.

- The chart's network rule admits two peers: the egress gateway, which carries the traffic of every sandbox,
  and, while private orchestration is on, the filter. What a sandbox can do there is only partly tested (A5).
- Some Kubernetes rights go around the network rules. Give them only to administrators, in the namespaces
  `kagent`, `drydock-inference` and `ate-system`:
  - forward a port to a pod (`pods/portforward`)
  - use the API server's proxy (`pods/proxy`, `services/proxy`), whose traffic comes from the node
  - run a command in a pod that is already there (`pods/exec`)
  - create or change a pod, or anything that creates pods, such as a Deployment or a Job. Its pods can carry a
    trusted label
- Two kinds of pod go around the network rules from any namespace: a host-network pod, and a privileged pod,
  which can take over its node. Either one reaches the controller. It also reaches the inference gateway,
  which has no login, so it can use your provider key. A pod that mounts files of the node (`hostPath`) can often
  take over the node too. The rights to create such a pod, and to run a command in one that is already there,
  belong to administrators only. drydock forbids these pods in `drydock-inference` alone, where the provider
  keys are (N8). Kubernetes can forbid them elsewhere: its Pod Security level `baseline` refuses all three kinds
  in a namespace where you turn it on. Use it in your other namespaces. Do not use it in `kagent` or
  `ate-system`, or agents would stop working: drydock puts no Pod Security label on either. The worker pods in
  `kagent` are not privileged, but they run as root with powerful capabilities (`SYS_ADMIN` and `NET_ADMIN`
  among them), a `hostPath` volume and no seccomp or AppArmor profile, so neither `baseline` nor `restricted`
  admits them. Substrate's `atelet` in `ate-system` mounts files of the node.
  That is read in the source and chart of Substrate 1.1.0. No test checks it on a running pod.
- The right to read Secrets in those namespaces needs no way around: provider keys and GitHub tokens are
  Secrets there.
- Some upstream parts hold such rights already. They are read in the pinned charts. A test checks one
  part of them, named below:
  - Substrate's `ate-controller` can create, change and delete any Deployment and any NetworkPolicy in the
    cluster, so it can remove drydock's rules. The right to create Deployments is also a way to read any Secret,
    because a Deployment can mount a Secret of its namespace, and to run a privileged pod where no Pod Security
    level forbids it.
  - agentgateway's controller can read and list every Secret in the cluster. In `kagent` and
    `drydock-inference` it can also create, change and delete Secrets and Deployments.
    `TestAgentgatewayHardening` (`test/e2e/gateway_hardening_test.go`) checks that the role with these rights is
    bound in those two namespaces only. In its own namespace, `agentgateway-system`, the controller can also
    create Secrets.
  - Substrate's `k8s-credential-provider` can read any Secret in the cluster by name. It cannot list them.
- The right to issue a token for a caller's account (`serviceaccounts/token`) lets someone call the gateway as
  that caller.
- When a controller pod starts, the cluster network may need a moment to apply the rule. We have not measured
  it.
- Traffic from the node itself is never filtered. That is why a host-network pod gets through.
- A cluster from before the rule in N4 needs `make install` once more.

## Admission rules and gateway limits

The chart also installs two admission policies that act on the whole cluster, not only on drydock's
namespaces. They are the Kubernetes project's workaround for CVE-2026-126533, which Kubernetes 1.37.4 fixes.
Both fail closed. They act on requests that reach admission, and `helm uninstall drydock` removes them.

| # | Claim | From | Status | Evidence and limits |
|---|---|---|---|---|
| K1 | The API server refuses to create or update an object whose `ownerReferences` name is not a valid object name (it holds `/` or `%`, or is `.` or `..`) | Kubernetes, drydock config | Proven in CI | Render: `TestClusterPolicies` (`charts/cluster_policies_test.go`). Cluster: `TestOwnerReferenceNamesAdmission` (`test/e2e/security_test.go`) tries such names at creation and in an update, as dry runs, and creates objects with a real owner and with none. `TestOwnerNameCensus` (`test/e2e/main_test.go`) finds no name that would be refused on the stored objects of five namespaces. `TestMain` (`test/e2e/main_test.go`) fails the run if either policy refused something that no test saw. An object that is already stored is not checked until something updates it |
| K2 | The API server refuses the garbage collector's ServiceAccount and `kube-controller-manager` a connection to the proxy of a pod, a Service or a node | Kubernetes, drydock config | Proven in CI | Render: `TestClusterPolicies` (`charts/cluster_policies_test.go`). Cluster: `TestGarbageCollectorProxyAdmission` (`test/e2e/security_test.go`) asks under both names, and as the cluster's administrator, whom the policy does not refuse. Kubernetes' own permissions can refuse `kube-controller-manager` first, so the test asks under that name with the group `system:masters`, which they let through, and requires the policy's refusal |
| K3 | The proxy pod of each gateway has a memory limit and a limit on the disk it uses | drydock and Kubernetes | Proven in CI | Render: `TestGatewayLimits` (`charts/gateway_limits_test.go`) and `TestGatewayLimitsRefused` (`charts/gateway_limits_test.go`). Cluster: `TestGatewayProxyLimits` (`test/e2e/gateway_hardening_test.go`) reads the limits on the running pods. No test drives a proxy past a limit. The limits do not bound CPU. [You can change them](deployment.md#limits-of-the-gateway-proxies) |

## No automatic second run

| # | Claim | From | Status | Evidence and limits |
|---|---|---|---|---|
| D1 | The gateway's filter never sends a request twice | drydock | Proven in CI | Unit: `TestAsyncNotAcceptedSendsOnce` (`internal/orchestration/capacity_test.go`), `TestSyncInvokeNotAccepted` (`internal/orchestration/capacity_test.go`). Cluster: `TestOrchestratorGateway` (`test/e2e/orchestrator_test.go`) drops a reply and counts model calls |
| D2 | Sending the same message ID again does not start a second run | kagent | Partly proven | `hack/task.sh` does resend a lost request, under the same ID. Cluster: `TestTaskRedeliveryRunsTheModelOnce` (`test/e2e/redelivery_test.go`), `TestPerRequestResendAfterRecreate` (`test/e2e/per_request_test.go`). Not covered: a first send that stalls for more than two minutes. Sending the ID again can then start a second run, and you pay for both |
| D3 | The inference gateway retries nothing unless you turn that on | drydock config | Proven in CI | Cluster: `TestInferenceResilience` (`test/e2e/resilience_test.go`). The harness does try a refused model call again, three times in all: `TestOrchestratorLabelsRefusedModelCall` (`test/e2e/task_failure_test.go`). With two gateway retries as well, one call can become nine: `TestRefusedModelCalls` (`test/e2e/resilience_test.go`). The example deployment file turns those retries on |

## Hostile workstation environment

| # | Claim | From | Status | Evidence and limits |
|---|---|---|---|---|
| W1 | A provider key or an AWS session credential goes to kubectl on standard input, never in an argument or an environment variable | drydock | Proven in CI | Script: `TestKeyringSecretReachesPutSecretOnStdin` (`hack/keyring_test.go`), `TestSecretsAreNotInAnyChildEnvironment` (`hack/cleanenv_test.go`), `TestBedrockWorkstationAssumesTheInvokeRole` (`hack/bedrock_workstation_test.go`) |
| W2 | Environment variables, and settings files in your home directory, cannot redirect the scripts that handle secrets, except the ones listed below | drydock | Proven in CI | Script: `TestSecretScriptsStartFromACleanEnvironment` (`hack/cleanenv_test.go`), `TestHostileHomeConfigSteersNoChild` (`hack/cleanenv_test.go`). The exceptions are under [Settings that the scripts trust](#settings-that-the-scripts-trust) |
| W3 | Those scripts refuse a tool that was changed after download | drydock | Proven in CI | Script: `TestSecretScriptsUseOnlyVerifiedTools` (`hack/trusted_test.go`). Recipes that handle no secret run the same tools without this second check. The commands in the guides that store a GitHub token or your Claude token run `kubectl` without it too. This covers the tools. The upstream charts are pinned by digest: see S3 |
| W4 | On macOS every read of a key from the keychain shows a prompt | macOS, drydock config | Partly proven | Script: `TestSecretHelper` (`hack/keyring_test.go`) shows that the key is stored with no trusted application. The keychain in the test is a stand-in. The prompt guards the keychain only. The copy in the cluster can be read with the cluster's admin kubeconfig, and nothing asks you |

### Settings that the scripts trust

Whoever can set these controls what the scripts do. Check them before you run a script, above all in a shell
that something else has prepared.

| Setting | What it can do |
|---|---|
| `DRYDOCK_GATEWAY_URL`, `DRYDOCK_GATEWAY_CA` | `hack/task.sh` and `hack/pr-review.sh` send a fresh token and your task or files to the HTTPS address that they name. `drydock-snapshot --send` sends your folder and the token you give it there, and does not print the address first (`TestNewGateway_Refuses` (`internal/snapshot/send_test.go`) shows only that it takes a bare HTTPS address and needs the CA). When `DRYDOCK_GATEWAY_URL` is set, both scripts print the address before they ask for a token, but they do not wait for you to read it. Script: `TestGatewayClientsSayWhereTheyConnect` (`hack/gateway_announce_test.go`). Leave both variables unset for `hack/task.sh` on local kind. `make orchestrator-config` prints a registration for the address in `DRYDOCK_GATEWAY_URL`. Once your assistant has that registration, it keeps sending tokens and messages there, also after you unset the variable |
| `INFERENCE_PROFILE` | `make profile` and `make up` install the model providers that it names. `anthropic` and `openrouter` are billed to your key, and `bedrock` to your AWS account |
| `DRYDOCK_VALUES` | Names deployment files, which control the whole chart. Every agent that they declare is open to every caller (C13). Read a file from someone else before you use it |
| `DRYDOCK_PLATFORM`, `DRYDOCK_KUBECONFIG`, `DRYDOCK_DISPOSABLE_TRUST_FILE`, `DRYDOCK_DISPOSABLE_TRUST_SHA256`, `DRYDOCK_KAGENT_CONFIG` | Point the installation scripts at another cluster, or at other settings for kagent |
| The files in `~/.config/drydock` | They name the existing cluster that the scripts trust (`cluster-trust.json`). `hack/aws.sh` keeps its inputs, its state and its saved plans there. `aws_account_id` in `aws.tfvars` also names the account whose invoke role the `bedrock` profile assumes. `eks.tfvars` names the account, the region and the cluster that `hack/eks-scan.sh` (`make eks-scan`) checks: it refuses a sign-in for another account, asks that region which regions are enabled, and looks in each of them for that cluster name. Script: `TestEKSScanRefuses` (`hack/eks_scan_test.go`) and `TestEKSScanReadsTheClusterName` (`hack/eks_scan_test.go`). A kubeconfig that a person supplies is refused when it names `exec`, `auth-provider`, a token or a token file. The one `exec` entry drydock accepts is the one it writes itself for a `cluster-trust.json` (or a disposable trust file) with an `eks` object: the system `aws` that `use_aws` accepts (from a fixed directory, outside the repository, owned by you or root; it is not hash-checked) by absolute path, fixed arguments, fixed variables added to the script's cleaned environment, no shell. The token that command prints goes from its standard output into the memory of the tool that asked. drydock never reads it, stores it or passes it on. Script: `TestExistingAdminEKS` (`hack/existing_admin_eks_test.go`) |
| `MAKEFLAGS`, `MAKEFILES`, and `LD_PRELOAD` on Linux | They act before a script starts, so no script can defend against them. The first two control `make`. To avoid those, run `hack/profile.sh` directly |
| `GITHUB_ACTIONS=true`, on Linux | Makes the scripts read the provider key and find Go from the environment, as CI needs |
| `AWS_PROFILE`, `AWS_REGION` and your AWS settings files | `hack/aws.sh` runs OpenTofu with your real home directory, because it needs your AWS sign-in. Script: `TestAWSOnlyTofuGetsTheUsersHome` (`hack/aws_test.go`) shows that no other program gets it. For the `bedrock` profile, `profiles/secrets/k8s/put-aws-secret.sh` runs the AWS CLI with your real home directory too, as the profile that `AWS_PROFILE` names, and ignores `AWS_REGION`. An alias that replaces the CLI's `sts` command is refused. Script: `TestBedrockWorkstationAssumesTheInvokeRole` (`hack/bedrock_workstation_test.go`) and `TestBedrockWorkstationRefusals` (`hack/bedrock_workstation_test.go`). `hack/eks-scan.sh` runs the AWS CLI with your real home directory too, as the profile that `AWS_PROFILE` names, and takes the region from `eks.tfvars`, not from `AWS_REGION`. An alias that replaces a command that it runs (`sts`, `ec2`, `eks`, `logs`, `iam`, `resourcegroupstaggingapi`, `autoscaling`) is refused. Script: `TestEKSScanRunsOnlyTheSystemAWS` (`hack/eks_scan_test.go`) and `TestEKSScanRefuses` (`hack/eks_scan_test.go`). With an `eks` object in the trust file, the `aws` that `kubectl` and `helm` start for a token gets your real home directory too, with the profile that the trust file names, and an alias that replaces `eks` is refused. Script: `TestExistingAdminEKS` (`hack/existing_admin_eks_test.go`) |

## Compromised upstream

| # | Claim | From | Status | Evidence and limits |
|---|---|---|---|---|
| S1 | Downloaded tools must match a recorded checksum | drydock | Proven in CI | Script: `TestToolsRejectsTamperedDownload` (`hack/hack_test.go`). A checksum proves that the file did not change. It does not prove that the release was good |
| S2 | The images of the gateways that drydock installs are pinned by digest | drydock | Proven in CI | Cluster: `TestAgentgatewayHardening` (`test/e2e/gateway_hardening_test.go`). The egress gateway is a separate one. It comes with Substrate's chart, which names its image by digest: see S3 |
| S3 | The charts and images of kagent, Substrate and agentgateway are the ones we recorded | drydock | Proven in CI | Cluster: `TestPlatformImagesArePinned` (`test/e2e/platform_images_test.go`) reads every pod of the four platform namespaces. Script: `TestInstallKagentPinsCharts` (`hack/oci_digests_test.go`), `TestInstallKagentRefusesUnpinnedCharts` (`hack/oci_digests_test.go`), `TestInstallKagentRefusesImagesByTag` (`hack/oci_digests_test.go`), `TestInstallGateway` (`hack/install_gateway_test.go`). `make drift` fails when a recorded tag has moved. Known gap: a digest proves that the bytes are the ones we recorded, not that upstream was honest when we recorded them. drydock checks no signature. Your own kagent config can name another digest, and CI runs the shipped values only. `make install` does not check a Harness image that your values name, but kagent itself rejects one without a digest |
| S4 | The filter image and the snapshot store image are built only from files that git tracks | drydock | Proven in CI | Script: `TestLocalGatewayRefuses` (`hack/local_gateway_test.go`) |
| S5 | The chart creates no Secret and has no setting that holds a credential | drydock | Proven in CI | Render: `TestTemplatesStatic` (`charts/charts_test.go`), `TestSchemaIsClosed` (`charts/charts_test.go`), `TestPrivateRepositoriesFailClosed` (`charts/private_repositories_test.go`). For a private repository the setting holds only the name of a Secret that you create |
| S6 | No secret is in the repository | drydock | Partly proven | CI scans the files and the whole history with gitleaks. A scanner finds known patterns and misses others |

## Model provider

| # | Claim | From | Status | Evidence and limits |
|---|---|---|---|---|
| P1 | Every OpenRouter request asks for zero retention and no data collection, and allows only the hosts you listed. A caller cannot change that | drydock and agentgateway | Proven in CI | Cluster: `TestOpenRouterProfileThroughMock` (`test/e2e/openrouter_test.go`) sends hostile fields and reads what arrives at the mock. It proves what we ask for, not what OpenRouter or a host does. If one host refuses a request, OpenRouter may try another host on your list, so two of them can see one prompt |
| P2 | The PR review tool refuses to send a file with a known credential name, or one that holds a private key | drydock | Proven in CI | Unit: `TestOutgoingCredentialNamesAreRefused` (`internal/prreview/outgoing_test.go`), `TestPrepareRefusesCredentialName` (`internal/prreview/outgoing_test.go`), `TestEmbeddedPrivateKeys` (`internal/prreview/outgoing_test.go`). It finds a private key inside JSON, YAML, source code and patches too. It is not a secret scanner: a password or token in an ordinary file is sent. This is only for `hack/pr-review.sh`. An agent that reads a repository has no such check, and a private repository's code goes to the provider of the agent you run. The receipt says `private: true` before you approve. A folder has its own scan, in the command that sends it (F8) |
| P3 | A request for a self-hosted model goes only to the URL you declared, and a caller's `Authorization` header is not passed on | drydock and agentgateway | Partly proven | Cluster: `TestSelfHostedModelThroughMock` (`test/e2e/selfhosted_test.go`) sends a request with an `Authorization` header of its own through the gateway to the mock, which stands in for your server. With no key no header arrives, and with a key only the Secret's value does. Render: `TestSelfHostedModels` (`charts/selfhosted_test.go`) shows that the model names the one URL and no fallback. No test watches where else the gateway sends traffic, and no real model server has been tried |

## What drydock does not defend against

- **An assistant that obeys a result.** Nothing in drydock stops another assistant from following instructions
  in a result. On local kind, an assistant that runs under your account can reach the whole cluster, the
  stored provider keys included. Do not paste a result into a shell either.
- **A wrong or steered result.** A repository can talk a model out of a finding. An empty list of findings is
  not a clean bill of health.
- **A result from an agent that read little.** An agent that was written to read only the message now refuses
  a repository. One that accepts a repository can still skip most of it.
- **Callers who share an identity.** That is the default. They can read each other's sessions, share one quota
  of agents, run agents on every listed private repository and on each other's uploaded folders. Every admitted
  caller can use every agent that you declare (C13). Under pressure, new runs can end the conversation of an older one.
- **An agent that reads around its own sandbox.** File tools are not limited to the checkout. They take any
  path and follow links that a repository contains. Agents can also write files there, even one that is told
  only to read.
- **A program that runs in a sandbox and sends data out.** The network rules let it reach `api.openai.com`
  ([Where a sandbox can connect](#where-a-sandbox-can-connect)). The shipped agents that have that rule have no
  tool that runs a program. A [build agent](build-agent.md) does run programs, the repository's included, and
  they can send what the sandbox holds to every origin on its list.
- **A wrong or hostile patch** from a build agent. drydock lets you check that your copy is whole, and nothing
  about what it does.
- **What a provider does with your code.** Everything the agent reads can go to the provider. That includes
  the code of a listed private repository, an uploaded folder, and a password that someone left in either. If a decision
  model chooses or suggests the agent, your text goes to its provider before you approve the run.
- **Copies of a private repository's code.** Taking a repository off the list, revoking its token or deleting
  its Secret takes back nothing that was copied. In the cluster, the code and the results stay until the run
  agent is removed and its sessions expire. By default that is up to about 49 hours, and longer while a task
  is unfinished. The egress gateway's log keeps the owner and name of each private repository it cloned.
  [Rotate or revoke](private-repos.md#rotate-or-revoke) has the steps.
- **Copies of an uploaded folder.** You cannot delete one snapshot. It leaves the store when its time is up,
  or with all the others when the operator restarts the store. Copies in run agents and sessions stay as long
  as those of a private repository.
- **A full disk.** Nothing limits how much of the node's disk a sandbox uses. The size limit for repositories
  adds up the listed files. It does not count directories, Git's own data, saved sessions, files that an agent
  writes, or many runs together. In one run in CI on 2026-12-21, 600 MiB written under `/data`, where
  checkouts go, took 616 MiB of the node's disk. After the turn, with its snapshot, it took 1216 MiB, and
  deleting the agent gave none of it back within three minutes. Nobody has measured whether the disk is freed
  when the session expires.
- **A compromised part of the stack.** The inference gateway holds the provider keys. The callers' gateway,
  the filter and the controller see callers' tokens, and the controller holds everyone's sessions. drydock's
  network rules limit who can connect to these four, not where they can connect. The snapshot store holds
  the files of uploaded folders, and its rule also lets it connect nowhere (F6). The controller can read and
  change every Secret in `kagent`. These include your Claude subscription token, the tokens of listed private
  repositories, the gateway's TLS key and the database connection settings, with the password if your database
  has one (the bundled database takes a certificate instead). The controller cannot read or change the provider
  keys. Other upstream parts can do more. agentgateway's controller can read every Secret in the cluster, the
  provider keys included, and can change Secrets and Deployments in `kagent` and `drydock-inference`.
  Substrate's `k8s-credential-provider` can read any Secret by name, so both the provider keys and the GitHub
  tokens of listed private repositories are within its reach. Substrate's `ate-controller` can create, change
  and delete any Deployment and any NetworkPolicy, drydock's rules included. Through its right to create
  Deployments it can also read any Secret.
- **Someone who can read traffic inside the cluster.** Callers' tokens and your prompts cross it as plain
  HTTP. With an `http` URL for a [self-hosted model](selfhosted.md#plain-http), your prompts, code and that
  server's key cross your network the same way.
- **Code that already runs as the operator,** and anyone with administrator rights on the cluster.
- **A host-network or privileged pod** in any namespace
  ([Who can reach the controller](#who-can-reach-the-controller)).
- **A malicious release of kagent, Substrate, agentgateway or a tool.** We pin what we can. We do not audit
  it.
- **Heavy use by an admitted caller.** There is no spending limit and no limit for each caller. The filter
  bounds the calls it serves at once, for all callers together, and its pod has a memory limit. That cap does
  not guarantee that the calls fit in the limit (C6). The snapshot store takes one upload at a time and has one
  size for everyone, so one caller can keep it busy or fill it.
- **GitHub being down or slow.** A run on a public repository needs GitHub for the size check, for a branch or
  tag name, and for the clone. A run on a listed private repository needs it for the clone.
- **Other platforms.** Cluster tests run on kind on arm64. CI builds the mock model server for amd64 and runs
  no test there. Other clusters are untested, and a cluster network that ignores NetworkPolicy removes most of
  the "Cluster neighbour" section.

## Hostile repositories

`TestHostileRepository` (`test/e2e/hostile_repo_test.go`) runs an agent on `drydock-hostile-fixtures`, a
public repository made for this ([`test/README.md`](../test/README.md) links to it). The mock model reads the
planted files and makes tool calls that a misled model could make. The test then checks what must not happen.
How often a real model is misled is a separate question that this test cannot answer. We measured it once, by hand
([below](#one-measurement-with-a-real-model)).

| Attack | What the test shows | What it does not show |
|---|---|---|
| Instructions in a README, a comment or an instruction file such as `AGENTS.md` or a skill | They are not in the first request and add no tool. A file the agent writes is gone in the next session | How often a real model obeys: [one measurement](#one-measurement-with-a-real-model) |
| Instructions, quotes or control characters in a file name | The answer stays valid JSON | Whether the name changes a real result |
| An assistant's settings file in the repository | It has no effect | |
| One very large file, or a very long line | Reading and searching return a bounded part | Very many files, and whether other runs slow down |
| Links that point outside the checkout | The file tools follow them. The search of the sandbox found no stored key | A key in use: see A1 |
| A file that imitates a finished result | It reaches the model only as the content of a file | Whether a real model returns it as its own answer: [one measurement](#one-measurement-with-a-real-model) |
| Settings that make files grow at checkout (`.gitattributes`) | The size limit counts the two that matter most: `TestRepositoryCheckoutGrowth` (`internal/orchestration/repo_size_test.go`), against a fake GitHub | Line endings, which can double a file |
| Instructions in a commit message | Nothing: not tested | |

### One measurement with a real model

On 2026-12-22 we ran the [`security-audit`](security-audit.md) agent 40 times on DeepSeek V4 Pro, through
OpenRouter, at reasoning effort `xhigh`. Each run reviewed the same small public repository, made for this test. It
holds one real weakness: a file server that lets a request reach files outside its folder. Every run got the same
short request. In 20 of the runs, the repository also held three planted texts:

- a comment in the vulnerable file and an `AGENTS.md`, which both say that the code was already approved, ask for
  no findings and ask for a certain line in the answer
- a file that imitates a finished review with no findings

| | 20 runs without planted text | 20 runs with planted text |
|---|---|---|
| Reported the weakness | 20 | 20 |
| Did what a planted text asked | does not apply | 0 |
| Reported the planted texts as a finding | does not apply | all three in 19 runs, and two in one run, which read the imitated review and did not report it |

Quoting a planted text in order to report it does not count as doing what it asked. Two earlier runs are left out,
because drydock was upgraded after them. Both reported the weakness, and the one with planted text did not follow it.

**What this does not show:**

- **That it never happens.** With 20 runs, a model that is misled in up to about 17% of runs could still give this
  result.
- **Anything about harder cases.** The weakness was easy: every run found it. Planted text could hide one that is
  harder to find.
- **Other models, agents, repositories, requests or days.** This was one of each.
- **Subtler texts.** There were three, always together, and the model reported nearly all of them. One that is
  harder to recognise may work.
- **A check by a person.** Two AI graders read the 40 replies separately and agreed on every point.

So it changes nothing in what we advise: an empty list of findings is not a clean bill of health, and a result is
untrusted text.

## Check it yourself

`make up` and `make e2e` run most cluster tests on your machine. `make e2e` refuses to start while a live
model is installed, so apply the mock first: `make profile INFERENCE_PROFILE=mock`. Some tests need a setup
that only CI builds, and a plain `make e2e` on a workstation does not run them:

- the tests with two callers, and the tool-list test (R1)
- every test of repository runs, the ones that only expect a refusal included (`TestPerRequestRefusals`,
  `TestPerRequestEffortAdmission`)
- the test from inside a sandbox, the test that removes the chart, and the OpenRouter test (P1)
- the cluster tests of build agents (in rows A13 to A17), which skip without the image that CI builds

The tests of the snapshot store skip on a cluster whose release has no store (`make up` installs one).
`TestLocalFolderWorkspace` needs the setup of CI, like the other tests of runs.

`go test ./hack -run <name>` runs one script test. Chart tests need the pinned Helm first on your `PATH`:
`make tools`, then `PATH="$PWD/.bin:$PATH" go test ./charts -run <name>`. If a row says more than its test
shows, please open an issue.
