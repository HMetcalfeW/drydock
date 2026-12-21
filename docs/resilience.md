# Retries, timeouts and lost answers

Two separate things, both about calls that can cost money.

- The inference gateway can retry a failed model call and can put a time limit on it. This is opt-in.
  Nothing is on by default, and no profile turns it on. A default install renders no policy and retries
  nothing. The setting belongs to the operator. It applies to every model call through the inference
  gateway, and the operator's provider key pays for any retry.
- `hack/task.sh` can send a task again when the answer to it was lost. kagent treats a repeat of the
  same message ID as the same run, so a re-send is not expected to start a second run. This is on by
  default. The limits are listed under [Lost answers](#lost-answers-in-the-task-runner). It is for a
  caller who sends tasks with `hack/task.sh`. It needs no chart value and nothing from the operator.

Read [What a retry can cost](#what-a-retry-can-cost) before you turn on the gateway retry.

## Gateway retry and timeouts

One optional values key, `inference`, sets one policy for the whole inference gateway. The policy applies
to every model and to every provider alike. The chart cannot set it per model or per provider. When
`inference.timeouts` or `inference.retry` is set, the chart renders one `AgentgatewayPolicy` named
`inference-gateway` in `drydock-inference`. The policy targets the Gateway `inference-gateway`. When
neither is set, the chart renders nothing.

```yaml
inference:
  timeouts:
    request: 10m        # start of request to response headers
    responseIdle: 2m    # largest gap between upstream body frames
  retry:
    attempts: 1
    backoff: 1s
    codes: [429, 503, 529]
```

Every key is optional, except that `retry` needs all three of its keys. The recommended starting point
is `attempts: 1`, `backoff: 1s` and `codes: [429, 503, 529]`, with no `request` timeout.

### Limits

`values.schema.json` is closed, so an unknown key is an error. The schema offers no condition on a
retry, because a condition could match a successful answer and send a billed call again.

| Key | Allowed |
|---|---|
| `inference` | an object, or `null` (off). `inference: {}` is valid and renders nothing |
| `inference.timeouts` | an object with `request`, `responseIdle` or both. `timeouts: {}` is rejected |
| `request`, `responseIdle`, `backoff` | a duration of 1 to 99999 with the unit `ms`, `s` or `m`, such as `500ms`, `30s` or `10m`. Zero, hours, decimals and words are rejected |
| `inference.retry` | an object with `attempts`, `backoff` and `codes`, all three required |
| `attempts` | the integer 1 or 2 |
| `codes` | a list without repeats, from 429, 500, 502, 503, 504 and 529. An empty list is valid. The retry then covers only the connection failures described below |

The template checks the same limits again, so `--skip-schema-validation` does not lift them.

### Turn it on

Put the block in a values file outside the repository. Then upgrade the release with helm's flags for a
one-off change, and with the checkout's pinned helm and kubeconfig:

```sh
.bin/helm upgrade drydock charts/drydock --namespace drydock-inference \
  --kubeconfig .kube/config --kube-context kind-drydock \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  -f /path/to/inference.yaml
```

Check that the policy exists and that the controller accepted it:

```sh
.bin/kubectl --kubeconfig .kube/config --context kind-drydock \
  -n drydock-inference get agentgatewaypolicy inference-gateway -o yaml
```

Look for `Accepted` and `Attached` under `status`. After both appear, the gateway can take a little
longer to start using the policy, so a call made right away may still behave as before.

This upgrade lasts only until the next `make profile`, which applies exactly the chart defaults, the
profile files and your deployment files of its run, and drops a setting that none of them holds. To keep
the setting, name the same file in `DRYDOCK_VALUES` (after your deployment file if you have one, as in
`DRYDOCK_VALUES=$HOME/.config/drydock/deployment.yaml:/path/to/inference.yaml`) or put the block in your
deployment file, and pass it with each `make profile`. Under `bedrock` the file must be outside the
repository, as it is here. See [Use your own deployment file](openrouter.md#use-your-own-deployment-file).

### Turn it off

Run the same upgrade with `--set inference=null` in place of `-f`:

```sh
.bin/helm upgrade drydock charts/drydock --namespace drydock-inference \
  --kubeconfig .kube/config --kube-context kind-drydock \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  --set inference=null
```

The upgrade deletes the policy, and the gateway goes back to no retry and no time limit. If a file in
`DRYDOCK_VALUES` holds the block, the next `make profile` turns it on again, so remove it from the file
too. To keep one
block and drop the other, turn both off. Then turn the setting on again with a file that holds only the
block you want.

## What the gateway does with it

- With no policy, the gateway never retries and has no time limit on a model call.
- A retry happens when the response headers arrive. The gateway retries a response when its status is in
  `codes`. It never retries a failure after the headers, in the middle of a streamed answer.
- A retried call reaches the provider with the extra request header `x-retry-attempt: N`, where N is the
  number of the retry.
- `timeouts.request` runs from the start of the request to the response headers. When it expires, the
  caller gets 504 and the gateway does not retry. A non-streaming call sends its headers only with the
  finished answer, so for that call `request` limits the whole generation.
- `timeouts.responseIdle` is the longest allowed gap between two pieces of an answer as it comes back.
- Once `inference.retry` is set, the gateway retries three kinds of failure whatever `codes` says. They
  are a failed connection to the provider before any response headers, a connection timeout, and a failed
  DNS lookup. You cannot switch these off while a retry is set. For a non-streaming call, a connection
  that breaks before the headers can break in the middle of a generation that the provider has already
  started.
- The agent harness has retries of its own, and drydock does not set them. Gateway retries multiply with
  the harness retries, as the next section shows.

## What a retry can cost

Gateway retries send the request to the provider again. Whether a provider bills a failed call is the
provider's rule, and drydock has not checked it for any provider.

| Event | Does the gateway retry it? | Can it bill twice? |
|---|---|---|
| Nothing configured | Never | The gateway makes no second call. The agent harness's own retries still apply |
| 429 or 529, listed in `codes` | Yes, up to `attempts` | Normally no: the provider refused the call. Not verified with any provider |
| 503, listed in `codes` | Yes | Unlikely: a provider would normally refuse before it generates. Not verified with any provider |
| 500, 502 or 504, listed in `codes` | Yes | Possible: the provider may have started work |
| Connection failure, connection timeout or DNS failure before response headers | Yes, always, once `retry` is set. `codes` cannot turn it off | Possible for a non-streaming call that was cut off during generation |
| `timeouts.request` expires | No: the caller gets 504 | The aborted call may still be billed, and the harness may then retry on its own |
| Failure after response headers, in a streamed answer | No | No second call |

Gateway retries multiply with the harness's own retries. For one model call, the worst case is
(1 + `attempts`) gateway tries for each harness try, and it happens only when every try fails. Suppose
the harness retries twice, the default of its library. drydock has not verified that default. The worst
case is then 6 provider calls at `attempts: 1` and 9 at `attempts: 2`.

A short `request` timeout can abort a long non-streaming generation that was already billed. The
harness may then send the call again. That is why the recommended example sets no `request` timeout. To
catch a stream that hangs, prefer `responseIdle`.

### What is tested

The end-to-end suite (`test/e2e/resilience_test.go`) runs against the mock model, which fails on
request (see [the mock's fault marker](#the-mocks-fault-marker)). The suite checks that:

- a default install retries nothing,
- a listed code is retried once,
- the cap of `attempts` holds,
- an unlisted code is not retried,
- `request` returns 504 and is not retried,
- ordinary traffic still works,
- the policy changes no model, and
- `--set inference=null` removes the policy and the retry.

That suite runs in CI only, never against a real provider.

No automated test covers `responseIdle`, the retry of connection failures, the harness's retry count, or
what any provider bills for a refused, aborted or failed call.

### The mock's fault marker

The mock model fails a chat completion on request, so a test needs no real provider. The mock applies one
of these when the last message of a `/v1/chat/completions` request contains it:

| Text | Effect |
|---|---|
| `DRYDOCK-MOCK-FAULT status=<429\|500\|503\|529> until=<1\|2\|3>` | answers with that status and an error body while the request's retry number is below `until`. The retry number is the value of `x-retry-attempt`. Without the header it is 0 |
| `DRYDOCK-MOCK-FAULT delay=<1-9>s` | waits that many seconds, or until the client goes away, then answers normally |

Any other text that contains `DRYDOCK-MOCK-FAULT` gets 400 and a message that shows the two forms. Every
such request still counts in `GET /stats`. Streaming and non-streaming requests behave the same.

## Lost answers in the task runner

A send can reach kagent and start a run, and the answer can be lost on the way back. `hack/task.sh`
handles that case by sending the same request again under the same ID. kagent treats that as the same
run.

Every run gets a message ID of the form `task-<epoch>-<nonce>-<bind>`. The epoch is the time in
seconds. The nonce is 16 random bytes in hex. The bind is the first 16 hex characters of a SHA-256
over the nonce, the gateway, the agent and the task text. This example is made up:

```
task-1765000000-00112233445566778899aabbccddeeff-0123456789abcdef
```

The ID is not a secret and carries no token. The prompt cannot be read from it. The runner logs the ID
before it sends:

```
task.sh: sending the task to agent sample as message task-1765000000-...
```

### Redelivery

kagent uses the authenticated caller, the agent and the message ID of a first send as the key for
retrying that send. When you send the same request again, kagent returns the task it already accepted,
or joins the work in progress. It does not execute the request again. This is kagent's behaviour as
read from its source at the pinned version. drydock relies on it. The end-to-end test checks only the
usual case (see the known limit below). A new message ID starts a new run.

When the answer to a send is lost, the runner sends the same bytes again, under the same ID. It does
this when either of these happens:

- curl reports exit 7, 16, 18, 28, 52, 55, 56 or 92, which mean no connection, no answer or a reset.
- The gateway answers 502, 503 or 504.

The runner sends at most three times. It sends once, again after 2 seconds, and again after 5 more
seconds. Each request waits at most 85 seconds. Before each re-send, the runner logs:

```
task.sh: the answer to message <id> was lost (HTTP 504); sending the same message again under the same ID (1 of 2)
```

A JSON-RPC error counts as a lost answer in two cases. One is any re-send. The other is the first send of
a run started with `--message-id`. kagent answers a repeat that way while an earlier send of the same ID
is still being set up. On the first send of a run without `--message-id`, a JSON-RPC error is final.

Any other failure is final, and the runner does not send again. These failures are final:

- a TLS or trust error
- 401 or 403
- 409, when the gateway rejects an uncorrelated or ambiguous `SendMessage` reply
- a redirect
- any other HTTP status
- a reply without the gateway's `X-Drydock-Edge` marker
- a reply that is not a valid JSON-RPC answer, whatever its HTTP status

A re-send that fails in any way other than a lost answer or a JSON-RPC error ends the run.
`KAGENT_TASK_TIMEOUT` still bounds the whole run.

The runner never sends a different ID by itself. There is no automatic resubmit.

Known limit: kagent holds a first send as reserved for two minutes while it sets the run up. The
runner's re-sends come within seven seconds, plus the waiting time of the requests. Suppose a first send
stalled for longer than two minutes before kagent recorded it. A re-send could then start the run, and
drydock has not verified whether the stalled send had already called the model. The end-to-end test
(`test/e2e/redelivery_test.go`) checks only the usual case. In that case, a second send under the same
ID leaves the mock's call count unchanged.

### The resume hint

When a run ends without a task result and a run may exist, the runner prints this as its last line
and exits 1:

```
task.sh: to pick this run up (reusing --message-id may start and bill a second run if the earlier send stalled past kagent's 2-minute setup window): hack/task.sh --agent <agent> --message-id <id> "<the same task text>"
```

A run may exist when any of these is true:

- This invocation was started with `--message-id`, because an earlier invocation may have started the
  run.
- Any send of this message had an unknown outcome. An HTTP 409 on the first send is one example: the
  gateway could not correlate the controller's reply, so the outcome of `SendMessage` is unknown.
- The gateway answered a send with a valid JSON-RPC result that held no usable task or agent reply.

Once a send has been attempted, the hint appears in any of those cases, whatever ended the run. An
interrupt or a termination is the exception. These endings print the hint:

- All three sends got no answer.
- `KAGENT_TASK_TIMEOUT` ran out before a re-send or while the task was being polled.
- Reading the task failed after kagent accepted it.
- A later re-send was refused.

An interrupt (exit 130) or a termination (exit 143) ends the run with no hint, even after a send. The
ID is in the earlier log line `sending the task to agent <agent> as message <id>`. Pass it to
`--message-id` to pick the run up.

Without `--message-id`, a refusal on the very first send prints no hint, because nothing is running.
These refusals print no hint:

- a JSON-RPC error
- a TLS or trust error
- 401 or 403
- a redirect
- any other non-retryable HTTP status, that is, any status other than 502, 503, 504 or 409
- a reply without the `X-Drydock-Edge` marker
- a reply that is not a valid JSON-RPC answer

HTTP 409 is not retried, but it prints the hint even on the first send without `--message-id`. The
controller already answered 200 and may have started the run. The hint warns that reusing `--message-id`
may start and bill a second run if the earlier send stalled past kagent's 2-minute setup window.

In the no-hint cases the ID is still in the same `sending the task ... as message <id>` log line. A
reader who wants to be careful can still re-run with `--message-id`.

A failure before anything is sent prints no hint, even with `--message-id`. Such failures are minting the
token, reaching or forwarding to the local gateway, and a tool check. This invocation sent nothing, and
the ID and the task are unchanged, so run the same command again.

The hint holds a placeholder, not your task text. The runner never echoes the text.

### Pick a run up with `--message-id`

```sh
hack/task.sh --agent sample --message-id <id> "Say hello"
```

`make task` takes no `--message-id`, so call `hack/task.sh` directly. Use the same agent, the same task
text and the same `DRYDOCK_GATEWAY_URL` as the first run. For the local gateway, leave
`DRYDOCK_GATEWAY_URL` unset. The runner then sends the same request.

If the first send did arrive, kagent returns that task, running or finished. The runner polls it and
prints the result as usual, and the model is not expected to be called a second time. If the first send
never arrived, this send starts the run for the first time. Either way, one run is expected. There are
two known exceptions. First, reusing a message ID can start and bill a second run if the earlier send
stalled past kagent's 2-minute setup window. Second, do not reuse a message ID across a recreated local
cluster.

The runner refuses the IDs in the table below before it mints a token or sends anything. It checks
`DRYDOCK_GATEWAY_URL` and `DRYDOCK_GATEWAY_CA` even earlier. A bad value in either ends the run with
exit 1 and its own message. Each refusal in the table ends with `nothing was sent`, and the exit code is
2. The checks run in the order of the table. An ID that is both old and made for another agent or task
text therefore reports the bind refusal:

| Refused | Why |
|---|---|
| the ID is not in the form `task-<epoch>-<nonce>-<bind>` | it is not an ID this script made |
| the bind does not match | the ID was made for another agent, task text or gateway. kagent does not compare content, so it would hand back the old task for a different prompt |
| the ID is more than a day old | kagent expires a session 25 hours after its last activity (`install/values/kagent.yaml`), after which the same ID could run again. The runner stops one hour earlier, at 24 hours. Start the task again without `--message-id` |
| the ID is dated more than five minutes ahead | it did not come from this script |

Giving `--message-id` twice, or with no value, is a usage error. It also exits 2. The runner prints
`--message-id takes one ID and may be given once; nothing was sent`, then the usage line.

If the bind cannot be computed while the ID is checked, the run ends with exit 1 and the message
`could not compute the message ID`, with no `nothing was sent`.

Known limit: every local kind cluster uses the same fixed label, `local-kind`, in the ID's bind. An ID
made against a local cluster is therefore still accepted after you recreate the cluster with
`make down && make up`. The new cluster's kagent has never seen that ID, so the resume starts a fresh
run. On a billed profile, that run is billed, even if the first run already called the model. After you
recreate a local cluster, start the task again without `--message-id`.

### Run it again by hand

Running the task again without `--message-id` is a new run under a new ID. On a billed profile it is
billed again. Do that only when you have decided the first run is not wanted or has failed.

## Workspace runs

A request that names a `workspace` (see [`orchestrator.md`](orchestrator.md#run-an-agent-on-one-repository-workspace))
runs on a per-request Agent that the filter creates. This adds a wait before the send, and the same rules
hold around it.

- **Nothing is resent. The only background work is the sweep, which lists and deletes and cannot send.** The
  filter never resends a message, never retries a create on its own and never mints a message ID outside
  `prepare_invoke`. The sweep holds only the client for Agents: no controller client, no caller's bearer and
  no way to create. It removes Agents by the rules under "Cleanup" below.
- **Repeating after `workspace_preparing` is the same message.** When the Agent is not Ready within the wait,
  the call returns `workspace_preparing` and says nothing was sent. The caller repeats the identical
  `invoke_agent` call, with the same `message_id` and the same bytes, after about 15 seconds. That is not a
  resubmit: the filter reached no send in the first call. It is a new call, so it stays under per-call
  approval, and a person approves it. There is no approval-free readiness probe. Do not prepare a new
  message ID for it: a new ID is a new, separately billed run.
- **A branch or tag is resolved once, at `prepare_invoke`, and nowhere else.** The receipt pins the full
  commit. `invoke_agent` and `find_invocation` take that commit and refuse a `ref`, so nothing after the
  receipt can move to a newer commit, and a repeat after `workspace_preparing` runs on the commit the person
  approved. Preparing again after the branch moved is a new commit and a new message ID, which a person
  approves, as for a new SHA. A resolution that fails (`workspace_unresolved`, `workspace_ref_ambiguous`,
  `workspace_not_found`) creates nothing, sends nothing and mints no message ID. It fails closed, because
  without an answer there is no commit to bind. See
  [`orchestrator.md`](orchestrator.md#what-ref-means).
- **`workspace_failed` also sent nothing.** An Agent that had never been Ready (no
  `status.latestSuccessfulRevision`) was 5 minutes old when the caller returned, and the filter removed it.
  A person decides whether to try again. A repeat creates a new Agent. An Agent that was Ready and then lost
  that state answers `workspace_preparing` instead, and is left to the sweep.
- **After an ambiguous end** (a dropped reply, a 502 or 504, `outcome_unknown`) the rule is the one above:
  reconcile with `find_invocation` first, now with the receipt's `workspace`. If it answers
  `outcome_unknown`, stop and show the saved receipt. A task handle means the input was accepted, so do
  not resend.
- **A send into a revision that is not quite ready** can map to `outcome_unknown` although nothing ran.
  Reconciliation then finds nothing, and a person decides. It is rare, because the Agent was Ready just
  before the send.
- **A model or provider change** between the dispatch and its reconciliation makes `find_invocation`
  answer `outcome_unknown`, because the receipt binds both. Stop and show the receipt.
- **A recreated Agent returns the task it already has.** If a send was accepted, the Agent was then removed
  (by the sweep or by hand), and a client resends the same message ID without reconciling, the filter
  recreates the Agent of the same name and sends again. kagent keys a first send on the caller and the
  message ID and compares the Agent by namespace and name, so it returns the same task and session and
  makes no further model call. `TestPerRequestResendAfterRecreate` asserts exactly that: the same task, the
  same session and zero extra model calls. It runs on every pull request, so a kagent change that breaks
  this fails CI. Reconcile before any resend, as always.

### Cleanup

Per-request Agents and their sessions are removed even when the caller never returns, and removal never
re-runs a request.

- **The sweep removes Agents.** Inside the orchestration filter, once a minute and at start-up, it lists the
  `dd-run-` Agents and deletes with the Agent's UID as a precondition: an Agent that has never been Ready
  and is at least 6 minutes old, any Agent at least 24 hours old, and, while more than 15 remain, the oldest
  ones at least 6 minutes old. It never deletes a release Agent, an Agent younger than 6 minutes or an Agent
  that is already being deleted. A list that fails, is too large or does not decode deletes nothing.
  Nothing is kept between passes, so a restart loses nothing.
- **kagent removes sessions.** `config.sessions.idleTtl` is 25 hours (`install/values/kagent.yaml`), counted
  from a session's last task event. A session with an unfinished task never expires. The setting is
  cluster-wide, so every agent's sessions expire after 25 hours. After that, reads answer `not_found`.
- **A receipt cannot outlive its session.** A message ID is valid for 24 hours, and kagent keeps its record
  that the ID already ran in the session, which idle expiry deletes. If both ended together, a resend of a
  still-valid ID just after the session expired would start the run again. The session lasts an hour longer
  than the ID, and a test fails when the two numbers come together.
- **Deleting an Agent does not stop a task.** A turn in flight finishes and its result stays readable until
  the session expires. A continuation of that session answers `workspace_gone` and sends nothing.
- **Known window.** A pass can delete an Agent between the moment a call found it Ready and the moment the
  message reaches the controller. The send then fails with nothing sent. Reconcile with `find_invocation`;
  it finds nothing, and a person repeats the same call, which rebuilds the Agent.
- **The sweep runs only while the filter does.** With `orchestration.enabled` off, nothing sweeps. Remove
  the `dd-run-` Agents first (see [`orchestrator.md`](orchestrator.md#cleanup)). Sessions still expire.

## Not built

- **An `onCrash` resubmit setting.** A client cannot see a crashed run. kagent marks an interrupted task
  as failed only when a session is reverted, and the orchestration gateway does not expose session
  revert. Until it does, a crashed task stays submitted or working, and a polling client sees only its
  own timeout. Resubmitting on a timeout could run and bill twice a task that is only slow. So there is
  no such setting, and no values key that would do nothing.
- **Provider health eviction.** The gateway can drop a provider that keeps failing. With one provider
  per model, it picks the dropped provider again when nothing else is left, so the setting would change
  nothing.
- **A retry or timeout policy per provider or per model.** Here the policy can attach only to the
  Gateway, so it is gateway-wide.
- **Retrying inside the polling loop.** If reading a task fails, the runner stops and prints the hint.
  You pick the run up with `--message-id`.
