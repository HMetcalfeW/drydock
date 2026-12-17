# Bedrock profile

The `bedrock` inference profile serves the three drydock models (`claude-opus-5-5`,
`claude-sonnet-5-5`, `claude-haiku-5-5`) from Claude models on Amazon Bedrock, through the same
agentgateway as the other profiles. Agents, ModelConfigs and the gateway URL do not change. Your AWS
account, region and model IDs live in a private file outside this repository.

**Every request to a Bedrock model is billed to your AWS account.** Nothing in CI, `make up`,
`make lint`, `make test` or `make e2e` reaches AWS. The only ways to spend are the two paths in
[Cost](#cost), and both are manual and opt-in.

The pilot is Claude-only: only Claude model IDs are designed and tested.

On a workstation one command installs it: `make profile INFERENCE_PROFILE=bedrock`. It signs in to AWS
through your own SSO login and stores short-lived credentials; see [Credentials](#credentials). CI runs the
profile against the mock.

## What the profile does

```
actor (gVisor) -> atenet-egress -> inference-gateway :8080     (unchanged; no AWS credential here)
  AgentgatewayModel claude-haiku-5-5: provider Bedrock, bedrock.region, model -> <your Bedrock ID>
  signed (AWS SigV4) with the session credentials in Secret bedrock-credentials
    -> https://bedrock-runtime.<region>.amazonaws.com/anthropic/v1/messages
    -> or /model/<id>/converse[-stream] when the ID does not contain "anthropic.claude"
```

- The gateway holds the only AWS credential and signs every request. No sandbox ever holds an AWS
  credential or signs anything.
- Each model's name is rewritten to the Bedrock ID from your private file before the gateway routes
  it, so the request that leaves for AWS names your ID, not the drydock name.
- An ID that contains `anthropic.claude` (a foundation-model ID, a system inference-profile ID or an
  inference-profile ARN) takes the Anthropic-native Messages route. Any other ID, for example an
  application inference-profile ARN, falls back to the Converse API. Nothing in CI exercises
  Converse (see [What is proved where](#what-is-proved-where)).

### Two paths

| | (a) Through agentgateway (built, the default) | (b) Direct from a sandbox (not built) |
|---|---|---|
| Harnesses | `kagent` | the `claude` harness only |
| Credential | session credentials in `drydock-inference`, signed at the gateway | a Bedrock API key (bearer) in a Secret in `kagent`, injected at egress |
| Model allow-list | the three `AgentgatewayModel` names | none at the gateway; IAM only |
| Sandbox egress | the gateway only | `bedrock-runtime.<region>.amazonaws.com:443` |
| Metering | the gateway sees every request | not metered; AWS Budgets is the only limit |

Path (b) is a documented fallback and is not built. kagent already supports it, so it can be added
in the pattern of the [subscription mode](subscription.md) if the claude harness does not work
through the gateway on Bedrock. Subscription mode is unaffected by this profile; a stack meant to
run entirely on Bedrock leaves it off.

## Prerequisites

1. An AWS account with a valid payment method, and access to the Claude model you will use. The
   first invocation of a third-party model subscribes the account through AWS Marketplace, can take
   up to 15 minutes, and accepts the model's licence. Anthropic models earlier than Claude Opus 4.7
   also need a one-time first-use form per account. This is done by hand, in the Bedrock console,
   once. drydock never requests model access.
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
   and drop the condition. For the first checks name only the cheapest model.

   This policy was checked against AWS's documentation, not against AWS. `bedrock:CountTokens` is
   deliberately absent: a client that counts tokens (Claude Code does) will be refused.
3. [`docs/aws-bootstrap.md`](aws-bootstrap.md) describes how the role, a monthly budget and its
   stop are created in your own account with OpenTofu (`make aws-plan`, `make aws-up`,
   `make aws-down`). This page does not repeat those steps.
4. The AWS CLI, version 2.9.0 or newer, installed where drydock looks for it: `/opt/homebrew/bin`,
   `/usr/local/bin` or `/usr/bin` (`brew install awscli`). You use it to sign in
   (`aws sso login --profile drydock`); `make profile INFERENCE_PROFILE=bedrock` then calls
   `aws sts assume-role` once, and nothing else. drydock does not install it, and does not look for it in
   `.bin`, in the repository or on your `PATH`.

## The private file

Your region and model IDs go in a file outside the repository:

- `$DRYDOCK_VALUES` if set, else `${XDG_CONFIG_HOME:-$HOME/.config}/drydock/values.yaml`.
- Only the `bedrock` profile reads it. `mock` and `anthropic` ignore it, so a file in your home
  directory never changes what the mock profile installs.
- `hack/profile.sh bedrock` stops if the file is missing (it names the path and this page), if it
  resolves to a path inside the repository, or if its directory has a `.git` in it or in a parent
  (another worktree or clone of this repository, or a dotfiles repository that tracks `~/.config`).
  If git cannot answer, for any reason other than "not a repository", it stops too. Without `git`
  on the PATH it warns and skips that last check. A bare dotfiles repository used through `--git-dir`
  and `--work-tree` leaves no `.git` for git to find and is not detected: keep the file out of it.
- It should hold only `providers.<name>.region`, `.modelIds` and `.baseURL`. Helm merges whatever
  is in it, so keep to those keys.

An annotated example, placeholders only:

```yaml
providers:
  bedrock:                              # the provider declared by charts/drydock/profiles/bedrock.yaml
    region: <aws-region>                # lowercase letters, digits and hyphens
    modelIds:                           # key = drydock model name; all three are required
      claude-opus-5-5:   <bedrock model or inference-profile ID>
      claude-sonnet-5-5: <bedrock model or inference-profile ID>
      claude-haiku-5-5:  <bedrock model or inference-profile ID>
    # baseURL: https://...              # optional; sends the signed request elsewhere (CI points it at the mock)
```

- IDs may contain letters, digits and `. _ : / -` only (IDs and ARNs; no quote, space or backslash).
- For the first checks, map all three names to the cheapest model's ID. A task on the `sample` agent
  (which uses `claude-opus-5-5`) then also runs on the cheapest model, and a request for anything
  else is refused by AWS because the policy names only that model.
- The repository's profile, `charts/drydock/profiles/bedrock.yaml`, declares the provider and its
  Secret name and points the three models at it. It has no region and no ID, so it does not render
  without your file.
- `make profile` installs with `--reset-then-reuse-values` so that it and `make subscription-image` do
  not undo each other. The side effect: a key you delete from your file stays in the release from the
  earlier install. To change a value, edit it; to remove a key (`baseURL`, say), recreate the cluster
  with `make down && make up`, or set the key to its new value.
- After `make profile INFERENCE_PROFILE=bedrock` the Helm release record in your cluster holds your
  region and IDs. They are not credentials. Do not commit the output of `helm get values` or
  `helm template` for this release.

## Credentials

The credential is the Secret `bedrock-credentials` in `drydock-inference`, keys `accessKey`,
`secretKey` and `sessionToken` (agentgateway's names). The chart only names it.

`profiles/secrets/k8s/put-aws-secret.sh` writes it with a server-side apply. No value is in a file, an
argument, an environment variable or a log line.

On a workstation (anything but Linux with `GITHUB_ACTIONS=true`) the credentials are made when you apply
the profile, from your AWS sign-in:

```sh
aws sso login --profile drydock           # your own terminal, when the sign-in has expired
make profile INFERENCE_PROFILE=bedrock    # assume-role, then the Secret, then the chart
```

- The script runs `aws sts assume-role` with `--profile` set to `$AWS_PROFILE`, else `drydock`, the
  profile of [`docs/aws-bootstrap.md`](aws-bootstrap.md), with `--role-session-name drydock-bedrock` and
  `--duration-seconds 3600`.
- The role is `arn:aws:iam::<account-id>:role/drydock-bedrock-invoke`, with `<account-id>` taken from
  `aws_account_id` in `~/.config/drydock/aws.tfvars`, the private file `make aws-plan` already reads. It
  must be yours, not a link, not writable by others and outside the repository. The profile's own
  identity must be one the role's trust names (`invoke_trusted_principals`; for an IAM Identity Center
  profile that is the permission set's reserved role).
- The answer is used only when its `AssumedRoleUser.Arn` is exactly
  `arn:aws:sts::<account-id>:assumed-role/drydock-bedrock-invoke/drydock-bedrock`. Another role, another
  session name or another account refuses. So does an answer that is not the JSON object the CLI prints, and
  one with an empty or missing `AccessKeyId`, `SecretAccessKey` or `SessionToken`.
- The credentials go from `aws`'s standard output into the script's memory, through the pinned `jq` and
  on to `kubectl` on its standard input. They are never in an environment variable, an argument, a file or a
  log line, and nothing is written to the cluster until all of the above has passed: if `aws` fails or the
  check refuses, the Secret is left as it was.
- `aws` is the one found in `/opt/homebrew/bin`, `/usr/local/bin` or `/usr/bin` (version 2.9.0 or newer),
  never `.bin`, the repository or your `PATH`. It runs with a fixed environment and your real home
  directory, which holds the profile and its sign-in cache; no other program drydock starts gets that home.
  Credentials you exported (`AWS_ACCESS_KEY_ID` and the rest) and the other `AWS_*` variables are ignored,
  with a warning for the keys.
- When the sign-in has expired the script stops and tells you to run
  ``aws sso login --profile drydock`` (your profile's name).
- The expiry the answer carries is logged and recorded as the annotation
  `drydock.hmetcalfew.github.io/credentials-expire-at` on the Secret. An expiry time is not a credential.
- `make bedrock-credentials` runs only the Secret step, with the same rules.

In CI (`GITHUB_ACTIONS=true` on Linux) the three values come from `AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN` in the environment, which CI generates and points at the
mock; `AWS_CREDENTIAL_EXPIRATION` is optional and annotated the same way. All three are required. A session
token means temporary credentials, so a long-lived IAM user key is refused. There is no switch to turn the
check off. CI never calls `aws`.

To check the assume-role by itself, once, by hand (it prints no credential, only the role session it
got, and changes nothing):

```sh
aws sts assume-role --profile drydock --role-session-name drydock-bedrock --duration-seconds 3600 \
  --role-arn "arn:aws:iam::<account-id>:role/drydock-bedrock-invoke" \
  --query 'AssumedRoleUser.Arn' --output text
```

It must print `arn:aws:sts::<account-id>:assumed-role/drydock-bedrock-invoke/drydock-bedrock`.

Session credentials expire (at most one hour for the invoke role): run `make profile
INFERENCE_PROFILE=bedrock` again to renew them. The gateway controller watches the
Secret and pushes new credentials to the proxy. That this needs no gateway restart is checked by the
end-to-end test against the mock, not against AWS.

## Cost

Every live request is manual, opt-in and billed. The bounds, from fastest to slowest:

1. **The live check is two requests.** `make bedrock-live` (`hack/bedrock-live.sh`) needs
   `DRYDOCK_LIVE=bedrock` in the environment, refuses to run unless `claude-haiku-5-5` is a Bedrock
   model with no `baseURL`, and sends exactly two requests to the gateway: one non-streaming
   `/v1/chat/completions` and one streaming `/v1/messages`, both to `claude-haiku-5-5`, each with
   `max_tokens: 16` and a one-line prompt. No retries. The counts and the limit are constants in
   the script; no flag or variable raises them. At most 32 output tokens. Map that name to the
   cheapest model.
2. **The IAM policy names only the models you allow** (above). It limits which model, not how much.
3. **Short-lived credentials** last minutes to hours.
4. **A drydock cap.** The planned M2 CLI gives a bedrock provider a default cap of 25 USD per
   calendar month, enforced when a task is dispatched. It does not exist yet, so before M2 a
   `make task` on this profile is **not bounded by drydock**, and a running task can overshoot
   even then.
5. **AWS Budgets, the hard limit.** The AWS module in [`docs/aws-bootstrap.md`](aws-bootstrap.md)
   creates a monthly budget, 25 USD by default (`monthly_cap_usd`, overridable in your private
   inputs), with email alerts at 50, 80 and 100 percent of actual spend and 100 percent of forecast.
   At 100 percent actual, a budget action automatically attaches a deny policy for model invocation
   to the invoke role, so every call by that role is refused until you reset it.

The hard stop is a backstop, not a meter. AWS billing data updates at least once a day, and Bedrock
cost can take up to a day to appear, so the stop can arrive hours to a day after the money is spent.
Forecast alerts stay silent for about the first five weeks. What can be spent in that gap is bounded
only by items 1 to 4 and by the account's Bedrock rate quotas.

To reset the stop, after raising `monthly_cap_usd` if the cap was the cause (plan, review, apply):
in the AWS Budgets console, open the budget `drydock-bedrock`, reverse the completed budget action
and reset it so it is armed again for the rest of the month. Applying the module again never lifts
the stop, so an unattended apply cannot undo it.

Bedrock prices differ from Anthropic's list prices; any dollar figure drydock reports for a
Bedrock-served model is an estimate.

## The first live check

By hand, never from CI or an agent session that has no credential:

1. Complete the prerequisites, write the private file, and sign in: `aws sso login --profile drydock`.
2. `make profile INFERENCE_PROFILE=bedrock` (see [Credentials](#credentials)).
3. `DRYDOCK_LIVE=bedrock make bedrock-live`. Two requests, 32 output tokens at most.
4. For an optional agent task, use a caller identity admitted by the orchestration gateway and
   include `sample` in the gateway's agent allowlist. Export the origin and caller credential, then
   run `make task TASK="Reply with ok"`. This can cost more than the live check and has no drydock
   spending cap. [Orchestration setup](orchestrator.md#configure-the-gateway-and-caller)
5. `make profile` to return to the mock.

AWS accepting the gateway's SigV4 request on `/anthropic/v1/messages` with the policy above is not
yet confirmed against AWS. AWS documents SigV4 on `bedrock-runtime` but gives its Messages example
with an API key. The first live check is what settles it. If AWS refuses, the fallback is to force
the Converse API, which needs a proxy environment variable and a design change.

## What is proved where

| Claim | Proved by |
|---|---|
| The script, private file, Secret, chart and gateway produce a signed Anthropic Messages request for the configured region and service, for chat completions and Messages clients, streaming and not | CI, against the mock, with a synthetic region and IDs and generated credentials |
| The drydock model name is rewritten to the private ID upstream | CI, against the mock |
| Replacing the Secret changes the signing identity | CI, against the mock |
| On a workstation the credentials come from `aws sts assume-role` into the invoke role, are used only for exactly that role and session, and reach the Secret and nothing else; every refusal (another role, session or account, aws missing or too old or not in a system directory, an expired sign-in, a malformed or incomplete answer) leaves the cluster unchanged | script tests, with a stub `aws` |
| A missing private file, missing or incomplete credentials in CI, a private file inside the repository | script tests |
| `aws sts assume-role` as run by `make profile`, against AWS | only the first live check |
| AWS accepts the signature and the IAM policy | only the live check |
| Converse requests (an ID without `anthropic.claude`) | nothing, until the mock gains the Converse shape |
| The claude harness through the gateway on Bedrock, throttling (429) and expiry messages | not tested |

The mock does not verify signatures; it records the signing scope and hashes of the access key ID
and session token, never the values.

## Errors

The gateway passes AWS's error status and body through. What to look for:

| Symptom | Likely cause | Fix |
|---|---|---|
| 403 mentioning an expired or invalid security token or signature | the session credentials expired | run `make profile INFERENCE_PROFILE=bedrock` again (sign in first if it says so) |
| 403 or "not authorized" naming `bedrock:InvokeModel` or `InvokeModelWithResponseStream` | the policy does not name this model, inference profile or destination Region; or the budget stop is on | add the missing ARN to the role's policy; check the budget action |
| 400 or 404 from AWS saying the model identifier is invalid, or access not enabled | wrong ID or region in the private file, or model access not granted | fix the file and re-run `make profile INFERENCE_PROFILE=bedrock`; grant access in the console |
| 404 `model_not_found` from the gateway | the request named something other than the three drydock models | use one of the three names |
| `hack/profile.sh` stops before any cluster call | no `aws` 2.9.0 or newer in a system directory, `aws.tfvars` missing or without `aws_account_id`, the private values file missing or inside the repository; in CI, an AWS variable unset | the message names the reason, the path or the variable |
| "your AWS sign-in is missing or has expired" | the SSO session of the profile ended | `aws sso login --profile drydock`, then run it again |
| "aws assumed ..., not arn:aws:sts::..." | the profile is signed in to another account, or the invoke role is not the one `aws.tfvars` names | fix `AWS_PROFILE` or `aws.tfvars`; nothing was written |
| "assume-role into the invoke role failed" with `AccessDenied` | the profile's identity is not one `invoke_trusted_principals` names, or it may not call `sts:AssumeRole` on the role | add the principal in your tfvars (`make aws-plan`, `make aws-up`) |
| the render fails naming a model | a model has no `modelIds` entry | add it to the private file |
| a request for a model that the policy does not name | refused by AWS by design | map the name to a permitted model |

An unsigned or malformed request to the mock's Bedrock route gets 403 with an AWS-shaped body. The
exact wording AWS uses for an expired token has not been recorded here yet.
