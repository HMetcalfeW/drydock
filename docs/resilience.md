# Retries, timeouts and lost answers

Two separate things, both about calls that can cost money.

- The inference gateway can retry a failed model call and can put a time limit on it. This is opt-in.
  Nothing is on by default, no profile turns it on, and a default install renders no policy and
  retries nothing. It is a setting for the operator: it applies to every model call through the
  inference gateway, and the operator's provider key pays for any retry.
- `hack/task.sh` can send a task again when the answer to it was lost. kagent treats a repeat of the
  same message ID as the same run, so a re-send is not expected to start a second one. This is on by
  default; the limits are listed under [Lost answers](#lost-answers-in-the-task-runner). It is for a
  caller who sends tasks with `hack/task.sh`; it needs no chart value and nothing from the operator.

Read [What a retry can cost](#what-a-retry-can-cost) before you turn the first one on.

## Gateway retry and timeouts

One optional values key, `inference`, sets one policy for the whole inference gateway. It applies to
all three models and to every provider alike. The chart cannot set it per model or per provider.
When `inference.timeouts` or `inference.retry` is set, the chart renders one `AgentgatewayPolicy`
named `inference-gateway` in `drydock-inference` that targets the Gateway `inference-gateway`. With
neither set it renders nothing.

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

Every key is optional, but `retry` needs all three of its keys. The recommended starting point is
`attempts: 1`, `backoff: 1s` and `codes: [429, 503, 529]`, with no `request` timeout.

### Limits

`values.schema.json` is closed: an unknown key is an error. A condition on a retry is not offered,
because a condition could match a successful answer and send a billed call again.

| Key | Allowed |
|---|---|
| `inference` | an object, or `null` (off). `inference: {}` is valid and renders nothing |
| `inference.timeouts` | an object with `request`, `responseIdle` or both. `timeouts: {}` is rejected |
| `request`, `responseIdle`, `backoff` | a duration of 1 to 99999 with the unit `ms`, `s` or `m`, such as `500ms`, `30s` or `10m`. Zero, hours, decimals and words are rejected |
| `inference.retry` | an object with `attempts`, `backoff` and `codes`, all three required |
| `attempts` | the integer 1 or 2 |
| `codes` | a list without repeats, from 429, 500, 502, 503, 504 and 529. An empty list is valid: the retry then covers only the connection failures described below |

The template checks the same limits again, so `--skip-schema-validation` does not lift them.

### Turn it on

Put the block in a values file outside the repository. Then upgrade the release with the same flags
`hack/profile.sh` uses and the checkout's pinned helm and kubeconfig:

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

Look for `Accepted` and `Attached` under `status`. The gateway can take a little longer than that to
start using the policy, so a call made right away may still behave as before.

`--reset-then-reuse-values` keeps the setting across later `make profile` runs, which use the same
flag.

### Turn it off

Run the same upgrade with `--set inference=null` in place of `-f`:

```sh
.bin/helm upgrade drydock charts/drydock --namespace drydock-inference \
  --kubeconfig .kube/config --kube-context kind-drydock \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  --set inference=null
```

The policy is deleted and the gateway goes back to no retry and no time limit. To keep one block
and drop the other, turn both off, then turn on again with a file that holds only the block you want.

## What the gateway does with it

- With no policy the gateway never retries and has no time limit on a model call.
- A retry happens when the response headers arrive. A response is retried when its status is in
  `codes`. A failure after the headers, in the middle of a streamed answer, is never retried.
- A retried call reaches the provider with the extra request header `x-retry-attempt: N`, where N
  is the number of the retry.
- `timeouts.request` runs from the start of the request to the response headers. When it expires,
  the caller gets 504 and the gateway does not retry. A non-streaming call sends its headers only
  with the finished answer, so for that call `request` limits the whole generation.
- `timeouts.responseIdle` is the longest allowed gap between two pieces of an answer that is
  coming back.
- Once `inference.retry` is set, three kinds of failure are retried whatever `codes` says: the
  connection to the provider failed before any response headers, the connection timed out, and a DNS
  lookup failed. You cannot switch these off while a retry is set. For a non-streaming call, a
  connection that breaks before the headers can break in the middle of a generation the provider has
  already started.
- The agent harness has retries of its own, which drydock does not set. Gateway retries multiply
  with them (see below).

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

Gateway retries multiply with the harness's own. For one model call the worst case is
(1 + `attempts`) gateway tries for each harness try, and only when every try fails. If the harness
retries twice, which is its library's default and is not verified here, that is 6 provider calls at
`attempts: 1` and 9 at `attempts: 2`.

A short `request` timeout can abort a long non-streaming generation that was already billed, and the
harness may then send it again. That is why the recommended example sets none. To catch a stream that
hangs, prefer `responseIdle`.

### What is tested

The end-to-end suite (`test/e2e/resilience_test.go`) runs against the mock model, which fails on
request (see [the mock's fault marker](#the-mocks-fault-marker)). It checks that a default install
retries nothing, that a listed code is retried once, that the cap of `attempts` holds, that an
unlisted code is not retried, that `request` returns 504 and is not retried, that ordinary traffic
still works, that the policy changes no model, and that `--set inference=null` removes the policy
and the retry. That suite runs in CI only, never against a real provider.

Not covered by any automated test: `responseIdle`, the retry of connection failures, the harness's
retry count and what any provider bills for a refused, aborted or failed call.

### The mock's fault marker

The mock model fails a chat completion on request, so a test needs no real provider. If the last
message of a `/v1/chat/completions` request contains one of these, the mock applies it:

| Text | Effect |
|---|---|
| `DRYDOCK-MOCK-FAULT status=<429\|500\|503\|529> until=<1\|2\|3>` | answers with that status and an error body while the request's retry number is below `until`. The retry number is the value of `x-retry-attempt`; without the header it is 0 |
| `DRYDOCK-MOCK-FAULT delay=<1-9>s` | waits that many seconds, or until the client goes away, then answers normally |

Any other text that contains `DRYDOCK-MOCK-FAULT` gets 400 and a message that shows the two forms.
Every such request still counts in `GET /stats`. Streaming and non-streaming requests behave the
same.

## Lost answers in the task runner

A send can reach kagent and start a run while its answer is lost on the way back. `hack/task.sh`
handles that by sending the same request again under the same ID, which kagent treats as the same run.

Every run gets a message ID of the form `task-<epoch>-<nonce>-<bind>`. The epoch is the time in
seconds. The nonce is 16 random bytes in hex. The bind is the first 16 hex characters of a SHA-256
over the nonce, the gateway, the agent and the task text. An example, made up for illustration:

```
task-1765000000-00112233445566778899aabbccddeeff-0123456789abcdef
```

The ID is not a secret and carries no token. The prompt cannot be read from it. The runner logs it
before it sends:

```
task.sh: sending the task to agent sample as message task-1765000000-...
```

### Redelivery

kagent treats the authenticated caller, the agent and the message ID of a first send as the key for
retrying it. Sending the same request again returns the task kagent already accepted, or joins the
work in progress, rather than executing it again. That is kagent's behaviour as read from its source at
the pinned version; drydock relies on it, and the end-to-end test checks only the usual case (see the
known limit below). A new message ID starts a new run.

So when the answer to a send is lost, the runner sends the same bytes again, under the same ID. It
does this when:

- curl reports exit 7, 16, 18, 28, 52, 55, 56 or 92 (no connection, no answer, a reset), or
- the gateway answers 502, 503 or 504.

It sends at most three times: once, then again after 2 seconds, then after 5 more. Each request
waits at most 85 seconds. Before each re-send it logs:

```
task.sh: the answer to message <id> was lost (HTTP 504); sending the same message again under the same ID (1 of 2)
```

A JSON-RPC error counts as a lost answer in two cases: on any re-send, and on the first send of a
run started with `--message-id`. kagent answers a repeat that way while an earlier send of the same ID
is still being set up. On the first send of a run without `--message-id`, a JSON-RPC error is final.

Any other failure is final and is not sent again: a TLS or trust error, 401, 403, 409 (when the
gateway rejects an uncorrelated or ambiguous `SendMessage` reply), a redirect, any other HTTP
status, a reply without the gateway's `X-Drydock-Edge` marker, or a reply that is not a valid
JSON-RPC answer, whatever its HTTP status. A re-send that fails in any other way than a lost
answer or a JSON-RPC error ends the run. `KAGENT_TASK_TIMEOUT` still bounds the whole run.

The runner never sends a different ID by itself. There is no automatic resubmit.

Known limit: kagent holds a first send as reserved for two minutes while it sets the run up, and
the runner's re-sends come within seven seconds plus the waiting time of the requests. If a first send
stalled for longer than two minutes before kagent recorded it, a re-send could start the run, and
whether the stalled send had already called the model is not verified. The end-to-end test
(`test/e2e/redelivery_test.go`) checks only the usual case: a second send under the same ID leaves
the mock's call count unchanged.

### The resume hint

When a run ends without a task result and a run may exist, the runner prints this as its last line
and exits 1:

```
task.sh: to pick this run up (reusing --message-id may start and bill a second run if the earlier send stalled past kagent's 2-minute setup window): hack/task.sh --agent <agent> --message-id <id> "<the same task text>"
```

A run may exist when any of these is true:

- this invocation was started with `--message-id`, because an earlier invocation may have started the
  run,
- any send of this message had an unknown outcome (including HTTP 409 on the first send, when the
  gateway could not correlate the controller's reply and the outcome of `SendMessage` is unknown), or
- the gateway answered a send with a valid JSON-RPC result that held no usable task or agent reply.

Once a send has been attempted, the hint appears in those cases whatever ended the run, except an
interrupt: all three sends got no answer, `KAGENT_TASK_TIMEOUT` ran out before a re-send or while the
task was being polled, reading the task failed after kagent accepted it, or a later re-send was
refused.

An interrupt (exit 130) or a termination (exit 143) ends the run with no hint, even after a send. The
ID is in the earlier log line `sending the task to agent <agent> as message <id>`; pass it to
`--message-id` to pick the run up.

Without `--message-id`, a refusal on the very first send prints no hint, because nothing is running.
That covers a JSON-RPC error, a TLS or trust error, 401, 403, a redirect, any other non-retryable,
non-409 HTTP status (that is, anything other than 502, 503, 504 or 409), a reply without the
`X-Drydock-Edge` marker, and a reply that is not a valid JSON-RPC answer. HTTP 409 is not retried
but still prints the hint even on the first send without `--message-id`, because the controller
already answered 200 and may have started the run; the hint warns that reusing `--message-id` may
start and bill a second run if the earlier send stalled past kagent's 2-minute setup window. In the
no-hint cases the ID is still in the same `sending the task ... as message <id>` log line, so a
reader who wants to be careful can still re-run with `--message-id`.

A failure before anything is sent prints no hint, even with `--message-id`: minting the token,
reaching or forwarding to the local gateway, or a tool check. This invocation sent nothing, and the ID
and the task are unchanged, so run the same command again.

The hint holds a placeholder, not your task text; the runner never echoes the text.

### Pick a run up with `--message-id`

```sh
hack/task.sh --agent sample --message-id <id> "Say hello"
```

`make task` takes no `--message-id`; call `hack/task.sh` directly. Use the same agent, the same
task text and the same `DRYDOCK_GATEWAY_URL` (unset, for the local gateway) as the first run. The
runner then sends the same request. If the first send did arrive, kagent returns that task, running
or finished, and the runner polls it and prints the result as usual, and the model is not expected to
be called a second time. If the first send never arrived, this send starts the run for the first
time. Either way one run is expected, with two known exceptions: reusing a message ID can start and
bill a second run if the earlier send stalled past kagent's 2-minute setup window, and do not reuse
a message ID across a recreated local cluster.

The runner refuses these, before it mints a token or sends anything. It checks `DRYDOCK_GATEWAY_URL`
and `DRYDOCK_GATEWAY_CA` even earlier, and a bad value there ends the run with exit 1 and its own
message. Each refusal below ends with `nothing was sent`, and the exit code is 2. The checks run in
the order of the table, so an ID that is both old and made for another agent or task text reports the
bind refusal:

| Refused | Why |
|---|---|
| the ID is not in the form `task-<epoch>-<nonce>-<bind>` | it is not an ID this script made |
| the bind does not match | the ID was made for another agent, task text or gateway. kagent does not compare content, so it would hand back the old task for a different prompt |
| the ID is more than a day old | kagent may expire the session, after which the same ID could run again. Start the task again without `--message-id` |
| the ID is dated more than five minutes ahead | it did not come from this script |

Giving `--message-id` twice, or with no value, is a usage error and also exits 2: the runner prints
`--message-id takes one ID and may be given once; nothing was sent`, then the usage line.

If the bind cannot be computed while the ID is checked, the run ends with exit 1 and the message
`could not compute the message ID`, with no `nothing was sent`.

Known limit: every local kind cluster uses the same fixed label, `local-kind`, in the ID's bind, so an
ID made against a local cluster is still accepted after you recreate the cluster (`make down && make
up`). The new cluster's kagent has never seen that ID, so the resume starts a fresh run. On a billed
profile that run is billed, even if the first one already called the model. After recreating a local
cluster, start the task again without `--message-id`.

### Run it again by hand

Running the task again without `--message-id` is a new run under a new ID. On a billed profile it is
billed again. Do that only when you have decided the first run is not wanted or has failed.

## Not built

- **An `onCrash` resubmit setting.** A crashed run is not visible to a client. kagent marks an
  interrupted task as failed only when a session is reverted, and the orchestration gateway does not
  expose session revert. Until then a crashed task stays submitted or working, and a polling client
  sees only its own timeout. Resubmitting on a timeout could run and bill a task that is only slow
  twice. So there is no such setting, and no values key that would do nothing.
- **Provider health eviction.** The gateway can drop a provider that keeps failing, but with one
  provider per model it picks the dropped one again when nothing else is left, so the setting would
  change nothing.
- **A retry or timeout policy per provider or per model.** The policy can attach only to the Gateway
  here, so it is gateway-wide.
- **Retrying inside the polling loop.** If reading a task fails, the runner stops and prints the
  hint. You pick the run up with `--message-id`.
