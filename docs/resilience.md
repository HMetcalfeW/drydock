# Retries, timeouts and lost answers

Two separate things, both about calls that can cost money. For what happens when a provider refuses a
model call, such as with a rate limit, start at [Refused model calls](#refused-model-calls).

- The inference gateway can retry a failed model call and can put a time limit on it. This is opt-in.
  Nothing is on by default, and no profile turns it on. A default install renders no policy, so the
  gateway retries nothing. The setting belongs to the operator. It applies to every model call through
  the inference gateway, and the operator's provider key pays for any retry. The maintainers' example
  deployment file, [`examples/openrouter-deployment.yaml`](../examples/openrouter-deployment.yaml),
  turns a retry on, so a run that passes that file, or a copy of it, has one.
- `hack/task.sh` can send a task again when the answer to it was lost. kagent treats a repeat of the
  same message ID as the same run, so a re-send is not expected to start a second run. This is on by
  default. The limits are listed under [Lost answers](#lost-answers-in-the-task-runner). It is for a
  caller who sends tasks with `hack/task.sh`. It needs no chart value and nothing from the operator.

Read [What a retry can cost](#what-a-retry-can-cost) before you turn on the gateway retry.

## Refused model calls

A provider can refuse a model call before it answers, with 429 (a rate limit), 503 or 529. An agent task
makes many model calls, so one refusal must not end it when a bounded wait, or another host you listed,
would have served it. From the provider inward:

| Layer | What it does with a refusal | Setting |
|---|---|---|
| OpenRouter, for its models | tries another zero-retention host from your list before it answers | always on. See [`openrouter.md`](openrouter.md#what-the-gateway-fixes-on-every-request) |
| Inference gateway | waits `backoff` and sends the same call again, up to `attempts` times | `inference.retry`, off by default |
| Agent harness | makes three tries in all, and waits as long as `Retry-After` says | kagent's. drydock cannot change it |
| Task | ends `TASK_STATE_FAILED`. The session and its history stay | none |
| Caller | reads the label `get_task` puts on the task, and a person decides | see [`orchestrator.md`](orchestrator.md#a-task-that-the-model-provider-refused) |

### The harness's own tries

The agent harness (kagent's `kagent-default`) calls models with the OpenAI Go library and its defaults.
This is read from the source of openai-go 3.111.0:

- It tries a call again twice, so three tries in all. It does so for 408, 409, 429, any 5xx and a failed
  connection. An `x-should-retry` header on the answer overrides the status.
- When the refusal has a `Retry-After` header of at most 2 minutes, it waits that long. A longer value
  ends the tries at once.
- With no such header it waits about 0.5 seconds and then about 1 second, each shortened by up to a quarter
  at random.

So with no gateway retry and no `Retry-After`, the three tries are over in about 1.5 seconds. A limit that
resets each minute then ends the task. The end-to-end suite checks the three tries, and that a
`Retry-After` passes the gateway and is waited out.

A task that ends this way fails with the text
`llm error response (code STREAM_ERROR): "OpenAI API error: 429 Too Many Requests"`. The status is in that
text, and the provider's own message is not.

The opt-in [subscription mode](subscription.md) does not go through the inference gateway. Its harness has
retries of its own, and nothing on this page about the gateway applies to it.

A [build agent](build-agent.md) does go through the inference gateway, but it runs Claude Code and not
`kagent-default`. The tries above are not its tries, and drydock has not measured them.

### The recommended setting

For a deployment that meets rate limits:

```yaml
inference:
  retry:
    attempts: 2
    backoff: 15s
    codes: [429, 503, 529]
```

It is not a default. The maintainers' example deployment file holds it.

The worst case for one model call, when every try is refused and no `Retry-After` comes back, is 9 provider
calls in about 92 seconds: three harness tries, each with two 15-second gateway waits. That is long enough
to pass a limit that resets each minute. With a `Retry-After`, the harness adds up to two waits of 2 minutes
each.

`backoff` is at most 60 seconds. With `attempts` at most 2, the waits for one model call therefore add up
to at most 10 minutes, whatever you set and whatever the provider asks for. The time the calls themselves
take comes on top.

Before you turn it on:

- The wait is fixed. The gateway does not use `Retry-After` for it and adds no random part, so agents that
  were refused together try again together.
- A synchronous `invoke_agent` waits at most 90 seconds. A task that is waiting out refusals can take
  longer, so send long tasks with `return_immediately`
  (see [`orchestrator.md`](orchestrator.md#asynchronous-mcp-invocation-prepare_invoke-invoke_agent-and-find_invocation)).
- The policy covers every model on the gateway, decision models included, though a decision call cannot
  use all of it (next point). Under `anthropic,openrouter` it covers the Anthropic calls too, and the
  Anthropic key pays for their retries.
- The orchestration filter gives a decision-model call 20 seconds in all, and no setting changes that. With
  the recommended setting, a refused decision call is retried once, after 15 seconds, with under 5 seconds
  left to answer, and the second retry never happens. A refusal that lasts takes 20 seconds to fail, where
  without the policy it fails at once. In `prepare_invoke` with no `agent` that is a slow
  `routing_undecided`, and `suggest_agent` fails just as late. A `backoff` of 20 seconds or more gives a
  decision call no retry.
- A call refused after the answer began is not retried by anything. OpenRouter, for one, reports a failure
  of a host that had accepted the request inside the streamed answer.

### What counts as a resubmit

A resubmit is anything that could run a task's work a second time: a new run, or the task sent under a new
message ID. drydock never does that on its own.

A repeated model call is not a resubmit. It starts no run and mints no message ID. The gateway, or the
harness, sends one HTTP request to the provider again. The task, its message ID, its session and every
earlier step stay as they are, and nothing resends the task.

With the recommended setting, the gateway repeats only a call that the provider refused before any output:
the refusal is the status in the response headers. No setting makes it repeat a call once the response
headers have arrived. Three cases go beyond a refusal. Two are the gateway's, and
[What a retry can cost](#what-a-retry-can-cost) lists them: a connection that fails before the headers,
which the gateway always retries once `retry` is set, and 500, 502 or 504 if you add them to `codes`. The
third is [the harness's](#the-harnesss-own-tries), with or without a gateway retry: it also repeats 408,
409, every 5xx and a failed connection, the gateway's own 504 after a `request` timeout included. Such a
call may already have done billable work.

When the tries are used up, the task has failed, and a person decides what to do next. The one send that
drydock does repeat is `hack/task.sh` redelivering a send whose answer was lost, under the same message ID
(see [Lost answers](#lost-answers-in-the-task-runner)). It is meant to be the same run, not a
resubmit. [Redelivery](#redelivery) gives its known limit.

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
    attempts: 2
    backoff: 15s
    codes: [429, 503, 529]
```

Every key is optional, except that `retry` needs all three of its keys. For rate limits, use the `retry`
block above ([The recommended setting](#the-recommended-setting)) and set no `request` timeout.

### Limits

`values.schema.json` is closed, so an unknown key is an error. The schema offers no condition on a
retry, because a condition could match a successful answer and send a billed call again.

| Key | Allowed |
|---|---|
| `inference` | an object, or `null` (off). `inference: {}` is valid and renders nothing |
| `inference.timeouts` | an object with `request`, `responseIdle` or both. `timeouts: {}` is rejected |
| `request`, `responseIdle` | a duration of 1 to 99999 with the unit `ms`, `s` or `m`, such as `500ms`, `30s` or `10m`. Zero, hours, decimals and words are rejected |
| `backoff` | a wait of 1 to 9999 `ms`, 1 to 60 `s`, or `1m`. Anything longer, zero, hours, decimals and words are rejected |
| `inference.retry` | an object with `attempts`, `backoff` and `codes`, all three required |
| `attempts` | the integer 1 or 2 |
| `codes` | a list without repeats, from 429, 500, 502, 503, 504 and 529. An empty list is valid. The retry then covers only the connection failures described below |

The template checks the same limits again, so `--skip-schema-validation` does not lift them. An earlier
chart allowed other `backoff` values, such as `2m`, `61s` or `30000ms`, so an existing file may need changing,
for example from `30000ms` to `30s`.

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
  Long reasoning may arrive as one silent gap, and nobody has tested `responseIdle` together with a high
  [output limit](deployment.md#set-the-output-limit-of-a-model).
- Once `inference.retry` is set, the gateway retries three kinds of failure whatever `codes` says. They
  are a failed connection to the provider before any response headers, a connection timeout, and a failed
  DNS lookup. You cannot switch these off while a retry is set. For a non-streaming call, a connection
  that breaks before the headers can break in the middle of a generation that the provider has already
  started.
- The gateway passes a refusal's `Retry-After` header on to the harness, also after its own retries.
- The agent harness has retries of its own, and drydock does not set them
  (see [The harness's own tries](#the-harnesss-own-tries)). Gateway retries multiply with them, as the next
  section shows.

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
(1 + `attempts`) gateway tries for each of the harness's three tries, and it happens only when every try
fails: 6 provider calls at `attempts: 1` and 9 at `attempts: 2`.

A short `request` timeout can abort a long non-streaming generation that was already billed. The
harness may then send the call again. That is why the recommended example sets no `request` timeout. To
catch a stream that hangs, prefer `responseIdle`.

### What is tested

The end-to-end suite (`test/e2e/resilience_test.go`) runs against the mock model, which fails on
request (see [the mock's fault marker](#the-mocks-fault-marker)). The suite checks that:

- a default install has no gateway retry,
- a listed code is retried once,
- the cap of `attempts` holds,
- an unlisted code is not retried,
- `request` returns 504 and is not retried,
- ordinary traffic still works,
- the policy changes no model, and
- `--set inference=null` removes the policy and the retry.

It also runs agent tasks and checks that:

- with the recommended setting, a task completes after two 429s, taking at least 30 seconds, and after
  one 503,
- a refusal that lasts ends the task after 9 model calls, and none follows,
- the harness waits as long as `Retry-After` says, and the header passes the gateway with and without a
  gateway retry, and
- an answer that breaks off after it began is not retried, for a direct call and for a task.

`test/e2e/task_failure_test.go` checks the harness's three tries and the label on `get_task`. These suites
run in CI only, never against a real provider.

No automated test covers `responseIdle`, the retry of connection failures, a `request` timeout together
with a long `backoff`, a retried decision-model call, OpenRouter's failover between hosts, or what any
provider bills for a refused, aborted or failed call.

### The mock's fault marker

The mock model fails a request on demand, so a test needs no real provider. The mock applies one of these when
the last message of a request to `/v1/chat/completions`, to `/v1/messages` or to a
[Bedrock route](bedrock.md#what-is-proved-where) has the role `user` and contains it. A `system` message after it
does not count, because Claude Code writes one there. The mock reads no marker from any other message, such as a
`tool` message or a tool result, which hold what an agent's tools have read, or from a
[mock script](architecture.md). On `/v1/messages` and the Bedrock routes each text block counts as a message of its
own, because the gateway joins consecutive user messages for Converse, so only the last text block of the last
message can hold a marker:

| Text | Effect |
|---|---|
| `DRYDOCK-MOCK-FAULT status=<429\|500\|503\|529> until=<1\|2\|3>` | answers with that status and an error body while the request's retry number is below `until`. The retry number is the value of `x-retry-attempt`. Without the header it is 0 |
| `DRYDOCK-MOCK-FAULT status=<429\|503> until=<1\|2\|3> retry-after=<1-9>` | as the row above, and each refusal carries `Retry-After` with that number of seconds |
| `DRYDOCK-MOCK-FAULT delay=<1-9>s` | waits that many seconds, or until the client goes away, then answers normally |
| `DRYDOCK-MOCK-FAULT midstream` | for a streamed request, answers 200, writes the first chunk and closes the connection with no `[DONE]`. For a request that does not stream, answers 400 |
| `DRYDOCK-MOCK-FAULT midstream status=<429\|500\|503\|529>` | on `/v1/messages` and the Bedrock routes, as the row above, but the stream ends with that error in the route's own form: an `error` event for Messages, an exception for Converse |

On the Bedrock routes an error has the name AWS or Anthropic gives it, and on `/v1/messages` the one Anthropic
gives it. A status for which neither documents one gets 400: 529 on Converse, 503 in the middle of a Messages
stream, any 503 on `/v1/messages`, and any `midstream status=` on `/v1/chat/completions`.

More text may follow a form after one space or a line break, with or without a full stop first. Any other text
that contains `DRYDOCK-MOCK-FAULT` gets 400 and a message that shows the forms. That includes a form followed
by a comma, a tab or two spaces, and one whose next word holds `=` or begins with `retry`. The requests that a
marker fails or refuses still count in `GET /stats`. Streaming and non-streaming requests behave the same,
except for `midstream`.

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

HTTP 429 means that the gateway was serving
[its limit of calls at once](deployment.md#calls-at-once-memory-and-replicas). It did not pass that request on,
and the script does not send it again by itself. On a first send nothing is running, so you can simply run the
command again. If the script printed the resume hint, a run may exist: use the command from that hint. That is
so for a 429 on a repeated send or on a `GetTask` poll.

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

## Stopping a run

`cancel_task` stops a task over MCP (see [`orchestrator.md`](orchestrator.md#stop-a-run)). It sends no message
to an agent, so it starts nothing, and calling it again is not a resubmit. A confirmed stop prevents further
model calls for that task; what was already used stays billed, and the call that it interrupted may be billed
too, which nobody has checked with a provider.

- **A lost reply leaves the stop unconfirmed.** When the reply to the stop is lost, the tool returns an error
  that says the stop is not confirmed. The task may have stopped, or it may still be running and spending. A
  client that gets no answer at all is in the same place. Read the task with `get_task`. If it has not ended,
  call `cancel_task` again. That is a new tool call, under your client's approval settings. drydock does not
  repeat a stop on its own.
- **When the stop keeps failing,** read the state with `get_task`. If the run's worker crashed, kagent usually
  ends the task as failed by itself within a few minutes (see [Crashed runs](#crashed-runs)). If the task stays
  open, ask the operator to look at the run.
- **drydock never starts a stopped run again.** Nothing resends its message, and no new message ID is minted.
  Repeating its `invoke_agent` call with the same `message_id` returns the stopped task and does not start it.
  To do the work again, a person prepares a new call, which is a new, separately billed run.

## Crashed runs

The worker is the pod that runs every sandbox. If it is lost in the middle of a turn, kagent ends that turn by
itself. The setting is `config.sessions.automaticRecovery` in `install/values/kagent.yaml`.

- **What ends.** A turn whose runtime Substrate reports as crashed ends `TASK_STATE_FAILED`, usually within a
  few minutes. kagent then restores the session to its last snapshot. The turn is finished, so the session can
  expire like any other.
- **What you see.** The failed task says: "The runtime crashed before this turn completed. Send a new message
  to continue."
- **Nothing is sent again.** Neither kagent nor drydock sends the lost input again. It may already have done
  billable work. The same message ID names the same failed task.
- **To go on,** send a new message in the session. It continues from the last completed turn and is a new run,
  billed on its own. A crash in the first turn of a session is not tested.
- **While kagent restores the session,** a send can answer `outcome_unknown`. The usual rule applies:
  reconcile with `find_invocation` before you send anything again, and do not prepare a new message ID. See
  [`orchestrator.md`](orchestrator.md#asynchronous-mcp-invocation-prepare_invoke-invoke_agent-and-find_invocation).
- **A lost runtime is different.** If the session's runtime is missing or was replaced, kagent fails the open
  turn and says: "The runtime was lost before this turn completed. Start another conversation to continue."
- **That session cannot continue.** Start a new session. It is a new run, billed on its own. drydock does not
  test this case.
- **Not covered.** A node that stops answering while its Pod object remains. The turn stays open, and a
  polling client sees only its own timeout.

`TestCrashedRunEndsFailed` (`test/e2e/crash_recovery_test.go`) force-deletes the worker pod during a turn. It
checks that the turn ends failed, that the model is not called again and that the session takes a new message.

## Workspace runs

A request that names a `workspace` (see [`orchestrator.md`](orchestrator.md#run-an-agent-on-one-repository-workspace))
runs on a per-request Agent that the filter creates. This adds a wait before the send, and the same rules
hold around it.

- **Nothing is resent. The filter's only background work is the sweep, which lists and deletes and cannot
  send.** The filter never resends a message, never retries a create on its own and never mints a message ID outside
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
  `status.latestSuccessfulRevision`) was 5 minutes old by default (`orchestration.runStartMinutes`) when the
  caller returned, and the filter removed it.
  A person decides whether to try again. A repeat creates a new Agent. An Agent that was Ready and then lost
  that state answers `workspace_preparing` instead, and is left to the sweep.
- **After an ambiguous end** (a dropped reply, a 502 or 504, `outcome_unknown` or the plain answer
  `orchestration backend unavailable`) the rule is the one above: reconcile with `find_invocation` first, now with the receipt's `workspace`. If it answers
  `outcome_unknown`, stop and show the saved receipt. A task handle means the input was accepted, so do
  not resend.
- **A send into a revision that is not quite ready** can map to `outcome_unknown` although nothing ran.
  Reconciliation then finds nothing, and a person decides. It is rare, because the Agent was Ready just
  before the send.
- **A model or provider change** between the dispatch and its reconciliation makes `find_invocation`
  answer `outcome_unknown`, because the receipt binds both. An agent's change to or from a
  [build agent](build-agent.md#earlier-runs-after-a-switch) can do the same. Stop and show the receipt.
- **A recreated Agent returns the task it already has.** If a send was accepted, the Agent was then removed
  (by the sweep or by hand), and a client resends the same message ID without reconciling, the filter
  recreates the Agent of the same name and sends again. kagent keys a first send on the caller and the
  message ID and compares the Agent by namespace and name, so it returns the same task and session and
  makes no further model call. `TestPerRequestResendAfterRecreate` asserts exactly that: the same task, the
  same session and zero extra model calls. It runs on every pull request that changes a file the cluster
  tests use, a kagent bump included, so a kagent change that breaks this fails CI. Reconcile before any
  resend, as always.

### Cleanup

Per-request Agents and their sessions are removed even when the caller never returns, and removal never
re-runs a request.

- **The sweep removes Agents.** Inside the orchestration filter, once a minute and at start-up, it lists the
  `dd-run-` Agents and deletes with the Agent's UID as a precondition: an Agent that has never been Ready
  and is at least 6 minutes old, any Agent at least 24 hours old, and, while more than 15 remain, the oldest
  ones at least 6 minutes old. It never deletes a release Agent, an Agent younger than 6 minutes or an Agent
  that is already being deleted. These are the defaults, from `orchestration.runStartMinutes` (6 is one more),
  `orchestration.runMaxAgeHours` (24) and `orchestration.maxRuns` (15 is three quarters of 20)
  ([the keys](deployment.md#limits-of-workspace-runs-and-results)). A list that fails, is too large or does
  not decode deletes nothing. Nothing is kept between passes, so a restart loses nothing.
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

- **An `onCrash` resubmit setting.** A crash is visible: kagent ends the interrupted task as failed (see
  [Crashed runs](#crashed-runs)). drydock still never resubmits it on its own, because the lost turn may
  already have done billable work. A person decides whether to send a new message. So there is no such
  setting, and no values key for it.
- **Provider health eviction.** The gateway can drop a provider that keeps failing. With one provider
  per model, it picks the dropped provider again when nothing else is left, so the setting would change
  nothing.
- **A retry or timeout policy per provider or per model.** Here the policy can attach only to the
  Gateway, so it is gateway-wide.
- **Retrying inside the polling loop.** If reading a task fails, the runner stops and prints the hint.
  You pick the run up with `--message-id`.
