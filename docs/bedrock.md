# Bedrock profile

The `bedrock` inference profile serves the three drydock models (`claude-opus-5-6`,
`claude-sonnet-5-5`, `claude-haiku-5-5`) from Claude models on Amazon Bedrock, through the same
agentgateway as the other profiles. Agents, ModelConfigs and the gateway URL do not change. Your AWS
account, region and model IDs live in a private file outside this repository.

**Every request to a Bedrock model is billed to your AWS account.** Nothing in CI, `make up`,
`make lint`, `make test` or `make e2e` reaches AWS. The only ways to spend are the live check
(`make bedrock-live`) and the requests and tasks that you send on this profile. Both are manual and opt-in,
and [Cost](#cost) lists their bounds.

Only Claude models are supported. CI also sends requests for a made-up ID of another vendor, to test the
Converse route against the mock, but drydock has run no such model.

## Status

Every part is built, and none of it has run against AWS.

| Part | State |
|---|---|
| The profile, the chart and both gateway routes to Bedrock | CI runs them against the mock |
| The AWS side, `infra/aws/bedrock` ([`aws-bootstrap.md`](aws-bootstrap.md)) | tested with a mocked provider, never applied to an account |
| Credentials on a workstation ([Credentials](#credentials)) | tested with a stand-in for the `aws` command, never with a real sign-in |
| The live check, `make bedrock-live` ([The first live check](#the-first-live-check)) | tested with stub replies, never run against AWS |

To set Bedrock up, go in this order: the AWS side with [`aws-bootstrap.md`](aws-bootstrap.md), then
[the private file](#the-private-file), then [the first live check](#the-first-live-check). To work on the
integration without an AWS account, see [Test it against the mock](#test-it-against-the-mock).

## What the profile does

```
actor (gVisor) -> atenet-egress -> inference-gateway :8080     (unchanged; no AWS credential here)
  AgentgatewayModel claude-haiku-5-5: provider Bedrock, bedrock.region, model -> <your Bedrock ID>
  signed (AWS SigV4) with the session credentials in Secret bedrock-credentials
    -> https://bedrock-runtime.<region>.amazonaws.com/anthropic/v1/messages
    -> or /model/<id>/converse[-stream] for most IDs without "anthropic.claude"
```

- The gateway holds the only AWS credential and signs every request. No sandbox ever holds an AWS
  credential or signs anything.
- The gateway rewrites each model's name to the Bedrock ID from your private file before it routes the
  request. The request that leaves for AWS names your ID, not the drydock name.
- An ID that contains `anthropic.claude` (a foundation-model ID, a system inference-profile ID or an
  inference-profile ARN) takes the Anthropic-native Messages route. Most other IDs, for example an
  application inference-profile ARN, fall back to the Converse API. CI exercises both against the mock
  (see [What is proved where](#what-is-proved-where)). An ID with `openai` or `grok` in it, or one the
  gateway's catalog tags with another API, takes a route that drydock does not test.
- Each model admits only `POST /v1/chat/completions`, which kagent uses, and `POST /v1/messages`. The gateway
  would sign its other model paths too, such as `/v1/responses` or the native `/model/<name>/converse`, so the
  model's `authorization` policy refuses them with a 403 before anything is signed. The gateway checks the same
  policy when it lists models, so `GET /v1/models` leaves these models out. The `anthropic` provider's models
  carry the same policy.

### Two paths

| | (a) Through agentgateway (built, the default) | (b) Direct from a sandbox (not built) |
|---|---|---|
| Harnesses | `kagent`, and `claude` for [build agents](build-agent.md), which nobody has tried on Bedrock | the `claude` harness only |
| Credential | session credentials in `drydock-inference`, signed at the gateway | a Bedrock API key (bearer) in a Secret in `kagent`, injected at egress |
| Model allow-list | the three `AgentgatewayModel` names | none at the gateway; IAM only |
| Sandbox egress | for model calls, the gateway only. A build agent's sandbox also reaches `build.egressOrigins` | `bedrock-runtime.<region>.amazonaws.com:443` |
| Metering | the gateway sees every request | not metered; AWS Budgets is the only limit |

Path (b) is a documented fallback and is not built. kagent already supports it. You can add it in the
pattern of the [subscription mode](subscription.md) if the claude harness does not work through the
gateway on Bedrock. This profile does not affect subscription mode. A stack meant to run entirely on
Bedrock leaves subscription mode off.

### Reasoning effort

The chart sets no reasoning-effort level on a model, and neither does the `bedrock` profile, so the Opus
model has none under this profile unless the file you pass sets one. A shipped persona states its own: the
`review`, `security-review`, `security-verify`, `threat-model` and `finding-check` files set `high` on their agent. To set one
on the model, add this to the private file, which goes to Helm last (the maintainers' own OpenRouter example
does the same, with `high`):

```yaml
models:
  claude-opus-5-6:
    reasoningEffort: high
```

A level can raise cost and latency (expected for Opus, not verified), on every agent turn that runs at it: the
model's level covers `sample`, `triage` runs on Haiku with none, and `review`, `security-review`, `security-verify`,
`threat-model` and `finding-check` carry `high` from their persona files. The table of levels and the other models are in
[`openrouter.md`](openrouter.md#reasoning-effort).

The pinned agentgateway's model catalog does not have every Bedrock ID of `claude-opus-5-6`. The chart adds
your ID to the catalog when it contains that name, or is an ARN that names no Claude model, so the gateway sends
a level as adaptive thinking with that effort and no token budget.
CI checks that against the mock. Whether Bedrock accepts the request for the model ID in your private file
drydock has not verified (see [What is proved where](#what-is-proved-where)). If Opus requests fail with a 400 that names thinking
after you set a level, take the key out of the private file or set it to `null`:

```yaml
models:
  claude-opus-5-6:
    reasoningEffort: null
```

That does not remove a persona's level. To run a persona without one, give it a `models` list with no level
in a file that comes after its persona file (`max` is refused here, because it needs OpenRouter):

```yaml
agents:
  security-review:
    models:
      - use: claude-opus-5-6
```

You can set a level on `claude-sonnet-5-5` and `claude-haiku-5-5` too, whether your ID for it is a model ID, a
system inference-profile ID or an ARN. The shipped agents set none on either. The gateway looks your ID up in its
catalog, first whole and then by the part after its last dot, such as `claude-opus-5-6` in
`us.anthropic.claude-opus-5-6`. It finds neither for the ARN of an application inference profile, or for an ID with
a suffix that the catalog lacks. For such an ID it sends a level as a token budget, which AWS says these models and
every Claude model since Opus 4.7 refuse with a 400
([thinking configuration by model](https://docs.aws.amazon.com/bedrock/latest/userguide/claude-messages-adaptive-thinking.html)).
So the chart adds your ID to the catalog as a model with adaptive thinking in two cases:

- The ID contains `claude-opus-5-6`, `claude-sonnet-5-5` or `claude-haiku-5-5`, under any name you give the model.
- You give the ID for one of those three names, and it is an ARN that names no Claude model, as the ARN of an
  application inference profile does. The chart cannot see which model is behind it and goes by the name. An older
  Claude model there refuses adaptive thinking, so give it a name of its own.
  Give each of the three names an ARN of its own: the catalog holds one entry for each ID, so two names that share
  one such ARN both get the tags of the name that sorts last (Opus and Sonnet on one ARN both get Sonnet's).

A model of your own name behind any other ARN is not added. Nor is an ARN under one of those three names that
names a Claude model outside the three. The gateway still finds an ARN when the part after its last dot is a name in
its catalog, as in the ARN of a system inference profile for Claude Opus 5.5. On one it does not find, set no level
unless the model takes a budget. Claude Opus 5.5, for one, does not, so under a name of your own do not give it by
the ARN of an application inference profile.

An older Claude model can take a budget, but it must be less than the request's `maxTokens`. Behind an
application inference-profile ARN, which goes to Converse, the gateway does not check that. It sends 1024 tokens
for `minimal` and `low`, 2048 for `medium`, 4096 for `high` and 8192 for `xhigh`. An agent on one of the three
names states a `maxTokens` of 32000 by default
([`maxOutputTokens`](deployment.md#set-the-output-limit-of-a-model)), so the `high` and `xhigh` budgets fit. For
a client that states no limit, and for a model of your own name without the key, the gateway sends 4096, so `high`
and `xhigh` fail there, unless the client asks for more tokens than the budget. On the Messages route the gateway
lowers the budget to fit. Bedrock counts the whole `maxTokens` against your quota when a request starts, so a
higher limit leaves room for fewer requests at once.

If the model behind one of the three names allows fewer than 32000 output tokens, set the key lower. Nobody has
tested what Bedrock answers to a limit above a model's own.

Read the result back with
`.bin/kubectl --kubeconfig .kube/config --context kind-drydock -n kagent get modelconfig claude-opus-5-6 -o jsonpath='{.spec.openAI.reasoningEffort}'`,
which prints nothing when no level is set. For an agent with a level, read `claude-opus-5-6.<level>` instead.

The gateway's catalog also decides what happens to a Messages client's `thinking: {"type": "disabled"}`. The gateway
drops it for Claude Opus 5.6, which always thinks, sends `between_tools` instead for Claude Sonnet 5.5, and passes it on
for Claude Haiku 5.5 and for an ID that it does not find.

## Prerequisites

1. An AWS account with a valid payment method, and access to the Claude model you will use. The
   first invocation of a third-party model subscribes the account through AWS Marketplace, can take
   up to 15 minutes, and accepts the model's licence. Anthropic models earlier than Claude Opus 4.7
   also need a one-time first-use form per account. You do this by hand, in the Bedrock console,
   once. drydock never requests model access.

   Claude Opus 5.6 needs 30-day data retention, which may need turning on for your account. drydock has
   not checked how Bedrock answers without it. To keep Claude Opus 5.5 instead, see
   [`deployment.md`](deployment.md#keep-claude-opus-5-5).
2. A dedicated IAM role that your own identity may assume and that can invoke only the models you
   name. The gateway then never holds broader credentials than "invoke these models". Allow only
   the named model ARNs, no wildcard resource and no `bedrock:*`:

   ```json
   {
     "Version": "2012-10-17",
     "Statement": [
       {
         "Effect": "Allow",
         "Action": ["bedrock:InvokeModel", "bedrock:InvokeModelWithResponseStream"],
         "Resource": ["arn:aws:bedrock:<region>:<account-id>:inference-profile/<profile-id>"]
       },
       {
         "Effect": "Allow",
         "Action": ["bedrock:InvokeModel", "bedrock:InvokeModelWithResponseStream"],
         "Resource": ["arn:aws:bedrock:<destination-region>::foundation-model/<model-id>"],
         "Condition": {"StringLike": {"bedrock:InferenceProfileArn":
           "arn:aws:bedrock:<region>:<account-id>:inference-profile/<profile-id>"}}
       }
     ]
   }
   ```

   Add one foundation-model resource per Region the inference profile routes to. If you invoke a
   foundation model directly, with no inference profile, keep only the second statement's resource
   and drop the condition. For the first checks, name only the cheapest model.

   This policy was checked against AWS's documentation, not against AWS. `bedrock:CountTokens` is
   deliberately absent. Each model refuses `/v1/messages/count_tokens` with a 403, so when a client counts
   tokens (Claude Code does) that call never reaches AWS.
3. [`docs/aws-bootstrap.md`](aws-bootstrap.md) describes how to create the role, a monthly budget and
   its stop in your own account with OpenTofu (`make aws-plan`, `make aws-up`, `make aws-down`). This
   page does not repeat those steps.
4. The AWS CLI, version 2.9.0 or newer, in `/opt/homebrew/bin`, `/usr/local/bin` or `/usr/bin`
   (`brew install awscli`). You sign in with it, and drydock runs its `sts assume-role` to get credentials.
   drydock does not install it, and does not look for it anywhere else.

## The private file

Your region and model IDs go in a file outside the repository:

- `$DRYDOCK_VALUES` if set, else `<your home directory>/.config/drydock/values.yaml` (the home of the password database; `XDG_CONFIG_HOME` is ignored).
- The `bedrock` profile always reads it. Every other selection reads `$DRYDOCK_VALUES` only when you set
  it, and never the default path ([`openrouter.md`](openrouter.md#use-your-own-deployment-file)). Set the
  variable for the one command rather than exporting it, or every other selection will pick up this file.
  A file in your home directory at the default path never changes what the mock profile installs.
- `$DRYDOCK_VALUES` may hold 1 to 16 absolute paths separated by `:`. They go to Helm after the profile
  files, in the order written, and the last one wins. Each is checked as below, and a comma in a path is refused because Helm's `-f` would split it. Under a selection that
  names `bedrock`, every one must be outside the repository and every git work tree. The tracked-file
  allowance that other selections have does not apply here, because a real AWS account, ARN, region or
  model ID must never enter any repository.
- `hack/profile.sh bedrock` stops if the file is missing. The message names the path and this page. It
  also stops if the file resolves to a path inside the repository, or if its directory has a `.git` in
  it or in a parent (another worktree or clone of this repository, or a dotfiles repository that tracks
  `~/.config`). It stops too if git cannot answer, for any reason other than "not a repository".
  Without `git` on the PATH, it warns and skips the git work-tree check. A bare dotfiles repository
  used through `--git-dir` and `--work-tree` leaves no `.git` for git to find, so the script does not
  detect it. Keep the file out of it.
- The file should hold only `providers.<name>.region`, `.modelIds` and `.baseURL`, a level or an output limit
  for one of the three names (`models.<name>.reasoningEffort`, [Reasoning effort](#reasoning-effort);
  `.maxOutputTokens`), and any Bedrock model of
  your own (`models.<name>`, with its ID in `modelIds`). Helm merges whatever is in it, so keep to those
  keys. Under `bedrock,openrouter` this one file is also the deployment file, so it may carry your
  `providers.openrouter`, `models` and `agents` too ([`deployment.md`](deployment.md#under-bedrock)). Such a
  file does not work under `bedrock` alone: the bedrock profile does not declare the type of
  `providers.openrouter`, so Helm refuses the file with `at '/providers/openrouter': missing property 'type'`, and
  nothing is changed. If you use both selections, move `providers.openrouter`, the models and agents that use
  it, and `orchestration.decisionModel` if it names one of those models, to a second file outside every
  repository. For `bedrock,openrouter`, list both files in `DRYDOCK_VALUES`, because setting it replaces the
  default path. For `bedrock` alone, leave the second one out.

An annotated example, placeholders only:

```yaml
providers:
  bedrock:                              # the provider declared by charts/drydock/profiles/bedrock.yaml
    region: <aws-region>                # lowercase letters, digits and hyphens
    modelIds:                           # key = drydock model name; all three are required
      claude-opus-5-6:   <bedrock model or inference-profile ID>
      claude-sonnet-5-5: <bedrock model or inference-profile ID>
      claude-haiku-5-5:  <bedrock model or inference-profile ID>
    # baseURL: https://...              # optional; sends the signed request elsewhere. https only, or the in-cluster mock (CI)
```

- An ID or an ARN may contain only letters, digits and `. _ : / -`, so it can hold no quote, space or
  backslash.
- `modelIds` must match your `aws.tfvars` ([`aws-bootstrap.md`](aws-bootstrap.md#bootstrap-you-once)), or the
  invoke role's policy does not allow the call and AWS refuses it with a 403:
  - With `inference_profile_arns` set, as in the example file, use the IDs or ARNs of those profiles. The policy
    then allows the models in `model_arns` only through those profiles, so a plain model ID is refused.
  - With `inference_profile_arns` empty, use the IDs of the models in `model_arns`.
- `region` is the Region in the inference profile's ARN, or in the model's ARN if you call the model directly.
- Do not use a global inference profile (`global.<model-id>`) with the AWS module or with the policy in
  [Prerequisites](#prerequisites). AWS also requires a model ARN without a Region for it
  ([Global cross-Region inference](https://docs.aws.amazon.com/bedrock/latest/userguide/global-cross-region-inference.html)),
  which that policy does not name and `model_arns` refuses. Use a profile for one geography, such as `us.` or `eu.`.
- An application inference profile (`application-inference-profile/<id>`) is an exception to the rule on `modelIds`,
  because the AWS module refuses its ARN. drydock has not tried one on AWS. From the module's code:
  - Attach a second customer managed policy, not an inline one, to the role `drydock-bedrock-invoke` by hand. Copy
    the policy in [Prerequisites](#prerequisites) and put the application profile's ARN in place of the inference
    profile's, in both statements.
  - Give the policy a name that starts with `drydock-`. The provisioner may detach only such policies, and
    `make aws-down` has to detach it. Delete the policy yourself after that.
  - `make aws-up` leaves the policy attached, and the budget stop still covers the role.
  - `model_arns` still needs at least one model. With `inference_profile_arns` empty, the role may also call that
    model directly.
- `modelIds` must map `claude-opus-5-6`. A file that maps only the old name `claude-opus-5-5` is refused
  ([`deployment.md`](deployment.md#opus-is-now-claude-opus-5-6)).
- For the first checks, map all three names to the cheapest model, with the ID that the rule above gives: its
  inference profile's, or its own. A task on the `sample` agent (which uses `claude-opus-5-6`) then also runs on the
  cheapest model. If `aws.tfvars` names only that model, AWS refuses a request for anything else. Each name asks
  for 32000 output tokens, so if the cheapest model allows fewer,
  [set the limit lower](deployment.md#set-the-output-limit-of-a-model) for each name.
- The repository's profile, `charts/drydock/profiles/bedrock.yaml`, declares the provider and its
  Secret name and points the three models at it. It has no region and no ID, so it does not render
  without your file.
- `make profile` applies exactly the chart defaults, the profile files and your files of that run
  (`--reset-values`). It carries forward only `orchestration` and `subscription`, so that it and
  `make subscription-image` do not undo each other. A key you delete from your file is gone at the next
  run. To change a value, edit it. To remove a key (`baseURL`, say), delete it and run `make profile`
  again.
- After `make profile INFERENCE_PROFILE=bedrock`, the Helm release record in your cluster holds your
  region and IDs. They are not credentials. Do not commit the output of `helm get values` or
  `helm template` for this release.

## Credentials

The credential is the Secret `bedrock-credentials` in `drydock-inference`, keys `accessKey`,
`secretKey` and `sessionToken` (agentgateway's names). The chart only names it. drydock stores no AWS key
anywhere else: on a workstation it makes one-hour credentials from your AWS sign-in each time you apply the profile.

```sh
aws sso login --profile drydock           # when your sign-in has expired
make profile INFERENCE_PROFILE=bedrock    # gets the credentials, writes the Secret, installs the chart
```

`make bedrock-credentials` does only the Secret, which is enough to renew the credentials.

**What it runs.** `profiles/secrets/k8s/put-aws-secret.sh` calls `aws sts assume-role` once, for one hour:

- The AWS profile is `$AWS_PROFILE`, or `drydock`, the one [`aws-bootstrap.md`](aws-bootstrap.md) sets up. The
  identity behind it must be one that the role trusts (`invoke_trusted_principals`).
- The role is `drydock-bedrock-invoke` in the account that `aws_account_id` names in
  `~/.config/drydock/aws.tfvars`, the private file `make aws-plan` reads. That file must be yours, not a link, not
  writable by others, and outside the repository.
- `aws` comes only from the three directories in [Prerequisites](#prerequisites), never from `.bin`, the repository
  or your `PATH`. It runs with a fixed environment and your real home directory, because your profile and its
  sign-in cache are there. It does not read `~/.aws/credentials`, and the script refuses to run it if your AWS CLI
  aliases replace its `sts` command. It does not check `~/.aws/models`: a service model for `sts` that you put there
  replaces the CLI's own.

**What it accepts.** The script uses the answer only when it is for exactly that role, account and session name
(`drydock-bedrock`), and holds all three values. Otherwise it stops before it writes the Secret, and Helm does not run. It
also stops when your sign-in has expired, and tells you to sign in again with `aws sso login` or `aws login`.

**Where the credentials go.** From the output of `aws` into the script's memory, through the verified `jq`, and to
`kubectl` on its standard input. They are never in a file, an argument, an environment variable or a log line, and
the script keeps them out of the AWS CLI's own history (`cli_history`). The
script logs when they expire, and records it on the Secret as the annotation
`drydock.hmetcalfew.github.io/credentials-expire-at`.

An AWS key that you exported in your shell is ignored, with a warning.

**With OpenRouter.** `bedrock,openrouter` works the same way. It checks `aws`, your profile's name and the account
before it looks at the keyring, writes the Bedrock Secret first, and then reads the OpenRouter key, with one keychain
prompt. If the first step fails there is no prompt.

**In CI** (`GITHUB_ACTIONS=true` on Linux) the script never calls `aws`. It reads `AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN` from the environment. CI generates them and points the profile at the
mock. All three are required: a session token means temporary credentials, so the script refuses a long-lived IAM
user key, and no switch turns the check off. `AWS_CREDENTIAL_EXPIRATION` is optional.

To check the role by itself, without drydock, run this in your own terminal. It prints the session that you got and
no credential, and changes nothing:

```sh
aws sts assume-role --profile drydock --role-session-name drydock-bedrock --duration-seconds 3600 \
  --role-arn "arn:aws:iam::<account-id>:role/drydock-bedrock-invoke" \
  --query 'AssumedRoleUser.Arn' --output text
```

The answer must be `arn:aws:sts::<account-id>:assumed-role/drydock-bedrock-invoke/drydock-bedrock`.

The credentials expire after one hour. Run `make bedrock-credentials` to renew them. The gateway controller watches the
Secret and pushes new credentials to the proxy. The end-to-end test checks against the mock, not
against AWS, that this needs no gateway restart.

## Cost

Every live request is manual, opt-in and billed. The bounds, from fastest to slowest:

1. **The live check is two requests.** `make bedrock-live` (`hack/bedrock-live.sh`) needs
   `DRYDOCK_LIVE=bedrock` in the environment. It refuses to run unless `claude-haiku-5-5` is a Bedrock
   model with no `baseURL`. It sends exactly two requests to the gateway: one non-streaming
   `/v1/chat/completions` and one streaming `/v1/messages`, both to `claude-haiku-5-5`. Each has
   `max_tokens: 16` and a one-line prompt. There are no retries. A 200 alone is not a pass: the chat
   reply must hold text, and the stream must hold text, carry no error event and end with
   `message_stop`. One reply without text passes, with a note: a whole one that reached `max_tokens` first.
   Claude Haiku 5.5 thinks by default, its thinking counts toward the 16 tokens, and the reply does not show
   it. A failed check says which and never prints the reply. It can still have been billed.
   The counts and the limit are constants in the script, and no flag or variable raises them. Together
   the two requests produce at most 32 output tokens. Map `claude-haiku-5-5` to the cheapest model.
2. **The IAM policy names only the models you allow** (above). It limits which model, not how much.
3. **Short-lived credentials** last minutes to hours.
4. **A drydock cap.** The planned M2 CLI gives a bedrock provider a default cap of 25 USD per
   calendar month, enforced when a task is dispatched. It does not exist yet, so before M2 a
   `make task` on this profile is **not bounded by drydock**. Even with the cap, a running task can
   overshoot.
5. **AWS Budgets, the hard limit.** The AWS module in [`docs/aws-bootstrap.md`](aws-bootstrap.md)
   creates a monthly budget, 25 USD by default (`monthly_cap_usd`, overridable in your private
   inputs), with email alerts at 50, 80 and 100 percent of actual spend and 100 percent of forecast.
   At 100 percent actual, a budget action automatically attaches a deny policy for model invocation
   to the invoke role. AWS then refuses every call by that role until you reset it.

The hard stop is a backstop, not a meter. AWS billing data updates at least once a day, and Bedrock
cost can take up to a day to appear, so the stop can arrive hours to a day after the money is spent.
Forecast alerts stay silent for about the first five weeks. Items 1 to 4 and the account's Bedrock
rate quotas are the only bounds on what can be spent in that gap.

To reset the stop, first raise `monthly_cap_usd` if the cap was the cause (plan, review, apply). Then,
in the AWS Budgets console, open the budget `drydock-bedrock`. Reverse the completed budget action,
and reset it so it is armed again for the rest of the month. Applying the module again never lifts
the stop, so an unattended apply cannot undo it.

Bedrock prices differ from Anthropic's list prices. Any dollar figure drydock reports for a
Bedrock-served model is an estimate.

## The first live check

Run the steps by hand, never from CI or from an agent session that has no credential:

1. Complete the prerequisites, write the private file, and sign in: `aws sso login --profile drydock`.
2. `make profile INFERENCE_PROFILE=bedrock` (see [Credentials](#credentials)).
3. `DRYDOCK_LIVE=bedrock make bedrock-live`. Two requests, 32 output tokens at most.
4. For an optional agent task, run `make task TASK="Reply with ok"`. It runs `sample`, which the local
   gateway admits by default, and mints its own short-lived token, so you export nothing. This can cost
   more than the live check and has no drydock spending cap.
   [Orchestration setup](orchestrator.md#configure-the-gateway-and-caller)
5. `make profile` to return to the mock.

drydock has not yet confirmed against AWS that AWS accepts the gateway's SigV4 request on
`/anthropic/v1/messages` with the policy above. AWS documents SigV4 on `bedrock-runtime`, but its
Messages example uses an API key. The first live check settles it. If AWS refuses, the fallback is to
force the Converse API, which needs a proxy environment variable and a design change.

## What is proved where

| Claim | Proved by |
|---|---|
| The script, private file, Secret, chart and gateway produce a signed Anthropic Messages request for the configured region and service, for chat completions and Messages clients, streaming and not | CI, against the mock, with a synthetic region and IDs and generated credentials |
| The drydock model name is rewritten to the private ID upstream | CI, against the mock |
| Replacing the Secret changes the signing identity | CI, against the mock |
| The gateway's SigV4 signature is correct for the request it sends: the mock recomputes it from the method, path, headers, body and secret key | CI, against the mock |
| A wrong secret key, an expired session or a model outside the policy reaches chat and Messages clients as a 403 that says why, and is not retried | CI, against the mock |
| A Responses request, a native Converse request, a token count and a `PUT` for a Claude name are refused at the gateway with a 403, and nothing reaches the Bedrock route | CI, against the mock |
| The live check fails on an empty reply that did not reach `max_tokens`, an error event in the stream or a stream that stops early | script tests, with stub replies |
| On a workstation, the credentials come from `aws sts assume-role`, are used only for exactly the invoke role and session, and reach the Secret and nothing else | script tests, with a stub `aws` |
| Another role, account or session, an `aws` that is missing, too old or outside the three directories, an expired sign-in, and an incomplete answer each stop the run before the Secret or the chart changes | script tests, with a stub `aws` |
| A missing private file, missing credentials in CI, a private file inside the repository | script tests |
| `aws sts assume-role` works with your sign-in, and AWS accepts the credential, the signature and the IAM policy | only the live check |
| The chart and this profile set no level on `claude-opus-5-6`, and a `reasoningEffort` in the private file renders on it | chart tests |
| A `sample` task on `claude-opus-5-6` still succeeds under this profile with the level set | CI, against the mock |
| A chat completion for `claude-opus-5-6` with `reasoning_effort: high` arrives as adaptive thinking with effort `high` and no token budget | CI, against the mock |
| Bedrock accepts a request that carries the level, for the model ID in your private file | only the live check, not yet run (the [2026-12-20 check](openrouter.md#live-check-2026-12-20) did not touch Bedrock) |
| An ID the gateway does not know, and an application inference-profile ARN, goes to Converse or ConverseStream, signed, and the answer or the refusal reaches chat completions and Messages clients, streaming and not | CI, against the mock |
| An agent task on a Converse model succeeds | CI, against the mock |
| An agent calls tools on the Messages route and on Converse, and each result comes back to the model | CI, against the mock |
| An agent's request carries the model's own output limit on the Messages route and on Converse, and not the gateway's 4096 | CI, against the mock |
| A throttled call (429), or one AWS has no capacity for (503), reaches chat and Messages clients with its status and `Retry-After`, and `get_task` labels a failed task `rate_limited` or `provider_unavailable` | CI, against the mock |
| With the opt-in [inference policy](resilience.md#gateway-retry-and-timeouts), the gateway retries such a call with a valid signature and the task goes on | CI, against the mock |
| An error in the middle of a stream reaches chat and Messages clients on the Messages route, and fails a task. On Converse only a Messages client gets it, and a task completes with half a reply (see [Errors](#errors)) | CI, against the mock |
| On Converse, `reasoning_effort: high` arrives as adaptive thinking for an ID that contains `claude-opus-5-6`, and for `claude-sonnet-5-5` behind an application inference-profile ARN. For an ID the gateway does not know, a level arrives as a token budget, and one that is not below `maxTokens` is refused | CI, against the mock |
| A Messages client's `thinking: disabled` is dropped for an ID that contains `claude-opus-5-6`, on the Messages route and on Converse, and arrives as `between_tools` for `claude-sonnet-5-5` behind an application inference-profile ARN. On the Messages route it arrives as sent for an ID the gateway does not know | CI, against the mock |
| The claude harness through the gateway on Bedrock | not tested |

The mock follows AWS's published signing rules. It refuses an unsigned request, an access key it did not
issue, an expired session token, a scope for another service or day, a date more than five minutes off, an
unsigned `host` or `x-amz-*` header, a list of signed headers that is not sorted, repeats a name or holds one
that did not arrive, a signature that does not match, and a model the session does not allow. The test suite
issues its own credentials (`internal/mockllm/awsauth.go`): their secret key is derived from the access key ID
by a public rule, so the mock holds no Secret, and their access key IDs start with `E2E`, so a real AWS
credential is always refused.

What it cannot show:

- That AWS accepts anything. The live check does that.
- That the region is right. The mock takes any region and records it, and the test compares it with the
  private file's.
- The exact error body of `/anthropic/v1/messages` on Bedrock, which AWS does not document. The mock uses the
  JSON body with a `message` that other AWS APIs return.
- The wording of a Converse validation error, which AWS does not document. The mock applies documented rules (a
  known role, one documented member in each content block, `maxTokens` of at least 1, `temperature` and `topP`
  from 0 to 1, and a thinking budget below `maxTokens`) in its own words. It also requires a message, and it does
  not know the exception that interleaved thinking makes to the budget rule.
- That a model accepts a token budget. The mock takes one below `maxTokens` for any ID, and AWS says current
  Claude models refuse every budget.
- That a model can do what a request asks, or calls a tool well. The mock answers any ID, and calls only the tools
  a [mock script](architecture.md) names.
- Which tool history Bedrock refuses. On the Messages route the mock applies Anthropic's documented rule, that the
  results of all tool calls come first in the next user turn. AWS documents no such rule for Converse, so the mock
  checks only the form of each block there.
- When AWS throttles, and the body of a refused call. The mock refuses on request
  ([fault marker](resilience.md#the-mocks-fault-marker)), with the error names AWS documents. It sends 529
  `overloaded_error` on the Messages route only, because that is Anthropic's error and AWS documents none for
  Converse.

`/stats` holds the signing scope, hashes of the access key ID and session token (never the values), the
thinking type and effort of the request, and a count of refusals by AWS error type.

## Test it against the mock

The mock (`internal/mockllm`) answers on Bedrock's Messages and Converse routes and checks every signature. No
test needs an AWS account or calls AWS. Run `make tools` once and `export PATH="$PWD/.bin:$PATH"`, then the tests
for what you changed:

| What you change | Command |
|---|---|
| the mock's Bedrock routes or its signature check | `go test ./internal/mockllm` |
| the chart or `charts/drydock/profiles/bedrock.yaml` | `go test ./charts` |
| `hack/profile.sh` or `profiles/secrets/k8s/put-aws-secret.sh` | `go test ./profiles -run Bedrock` and `go test ./profiles -run AWS` |
| `hack/bedrock-live.sh`, or the credentials on a workstation | `go test ./hack -run Bedrock` |
| the AWS module | `hack/aws.sh lint` and `hack/aws.sh test` |
| `hack/aws.sh` | `go test -timeout 20m ./hack -run AWS` (4 to 8 minutes) |

**End to end.** `TestBedrockProfileThroughMock` (`test/e2e/bedrock_test.go`) installs the profile on a kind
cluster, with the synthetic region and IDs of `charts/testdata/overlay/bedrock-mock-endpoint.yaml` and credentials
that it generates. It then sends requests and agent tasks through the gateway to the mock.
`TestCombinedProfileThroughMock` covers `bedrock,openrouter`. Both run only in CI, because on a workstation the
profile takes its credentials from AWS, so `make e2e` skips them there. To run them, open a pull request that
changes a file the cluster tests use, or start the workflow on a branch you pushed:
`gh workflow run ci.yml --ref <branch>`.

**To add a case**, control the mock from the request:

- A [fault marker](resilience.md#the-mocks-fault-marker) makes it refuse, delay or break off an answer.
- A mock script ([contract table](architecture.md#contract)) makes an agent call tools.
- `GET /stats` on the mock shows what arrived: the route, the model ID, the output limit, the signing scope and the
  refusals.

Add the new claim to the table in [What is proved where](#what-is-proved-where). The fixture must point at the mock
(the test stops if it does not) and may hold no ID, ARN or Region choice of a real deployment.

## Errors

The gateway keeps AWS's error status and answers with an error in the client's own format. For a refused
credential, its `message` holds AWS's message on Converse, and AWS's whole body, as text, on the Messages route.
The type can mislead: a 403 is an `invalid_request_error` for a chat completions client, and on Converse for a
Messages client too. So read the message and not the type. A 429 or 503 is an
`invalid_request_error` in the same cases. A Messages client on the Messages route gets `rate_limit_error` for a 429
and `api_error` for a 503.

**An answer on Converse can be cut short with no error.** When AWS sends an exception in the middle of a
ConverseStream, the pinned gateway (agentgateway 1.9.0) drops it for a chat completions client: the stream ends with
`[DONE]` and no `finish_reason`, as if it were whole. kagent's agents are such clients, so the task completes with
the part that arrived. Only a cut in the middle of a tool call's arguments fails the task, with
`MALFORMED_FUNCTION_CALL` in its text. A Messages client gets an `error` event. On the Messages route both clients
get the error and the task fails; a chat completions stream then ends without `[DONE]`.

What to look for:

| Symptom | Likely cause | Fix |
|---|---|---|
| 403 `The security token included in the request is expired` | the session credentials expired | `make bedrock-credentials` (sign in first if it says so) |
| 403 `The security token included in the request is invalid`, or `The request signature we calculated does not match the signature you provided` | the three values in the Secret do not belong together | `make bedrock-credentials`, which writes all three from one session |
| 403 or "not authorized" naming `bedrock:InvokeModel` or `InvokeModelWithResponseStream` | the policy does not name this model, inference profile or destination Region, or the budget stop is on | add the missing ARN to the role's policy, or check the budget action |
| 400 or 404 from AWS saying the model identifier is invalid, or access not enabled | wrong ID or region in the private file, or model access not granted | fix the file and re-run `make profile INFERENCE_PROFILE=bedrock`, or grant access in the console |
| 404 `model_not_found` from the gateway | the request named something other than the three drydock models | use one of the three names |
| 403 `model_authorization_denied` from the gateway | the request used a path or method the model does not admit, such as `/v1/responses` or a token count; the credentials and the IAM policy are not involved | send `POST /v1/chat/completions` or `POST /v1/messages` |
| `hack/profile.sh` stops before any cluster call | the private file is missing or inside the repository; no `aws` of version 2.9.0 or newer; `aws.tfvars` is missing or has no `aws_account_id`. In CI, an AWS variable is unset | the message names the reason, the path or the variable |
| `your AWS sign-in is missing or has expired` | the sign-in of your AWS profile ended | sign in again with `aws sso login` or `aws login`, with the `--profile` it names, or on the MFA path use the command in [step 5](aws-bootstrap.md#bootstrap-you-once) of the setup, then run it again |
| `The source_profile ... does not exist`, or it has no credentials | on the MFA path, your existing profile keeps its keys in `~/.aws/credentials`, which drydock does not read | move them to `~/.aws/config` ([step 3](aws-bootstrap.md#bootstrap-you-once)) |
| `unable to open database file` | your AWS profile has `cli_history = enabled`, and your AWS CLI stops when it cannot write its history | upgrade the AWS CLI, or turn `cli_history` off for that profile |
| `aws assumed ..., not arn:aws:sts::...` | the profile is signed in to another account, or the role is not the one `aws.tfvars` names | correct `AWS_PROFILE` or `aws.tfvars` |
| `aws sts assume-role into the invoke role failed`, with `AccessDenied` | `invoke_trusted_principals` does not name the identity you signed in as | add it to your tfvars, then `make aws-plan` and `make aws-up` |
| the live check stops with `HTTP 200, but no text in the reply`, `an error event in the stream`, `an event in the stream is not a JSON object` or `the stream did not end with message_stop` | AWS accepted the request, and the reply failed or broke off after that | that request is billed; read the gateway's log for the call, then run the check again by hand |
| the live check passes and adds `the model reached max_tokens before it wrote any text` | the model spent its 16 tokens on thinking, which the reply does not show | nothing to fix |
| the render fails naming a model | a model has no `modelIds` entry | add it to the private file |
| a request for a model that the policy does not name | AWS refuses it by design | map the name to a permitted model |

The quoted messages are the ones AWS documents for its APIs in general. drydock has not yet seen them from
Bedrock itself.
