# Bedrock provider and private values overlay

Status: plan, nothing built. Written 2026-12-06 by the architect on branch `docs/bedrock-plan`
(from main `ab21815`, fast-forwarded to `445e116` the same day). It adds Amazon Bedrock as an inference provider (Claude models, through
agentgateway) and a private values overlay that keeps a user's own provider configuration out of
this repository. It amends `docs/plans/m2-design.md` (section 11 of this plan lists every edit;
the edits are made in the same change).

Superseded by the built code (2026-12-07): consent to `up` and `down` is no longer an environment variable
(`DRYDOCK_AWS_APPLY`, `DRYDOCK_AWS_DESTROY`, wherever the text below names them). `hack/aws.sh up` and `down` ask
for the saved plan's sha256 on the terminal and refuse without one; `down` applies the saved destroy plan
`plan-destroy` wrote. The OS keyring holds one secret, the Anthropic key; it stores no AWS keys, and the
`bedrock` profile runs only in CI until credentials derived from the AWS sign-in come in the follow-up to PR #12
(`docs/plans/pr12-clean-core.md`). Read the passages below with that in mind; `docs/aws-bootstrap.md` is current.

Amended 2026-12-06, twice relayed by the coordinator: the AWS side of Bedrock as OpenTofu in
Hunter's existing AWS account (package BR6, sections 14 and 15), and Hunter's answers to NH-B1
to NH-B4 (section 12).

Read with: the playbook (`~/.claude/skills/playbook/SKILL.md`), `AGENTS.md`,
`docs/architecture.md`, `docs/plans/helm-chart.md`, `docs/plans/m2-design.md`. The playbook
non-negotiables apply to every package: stage with `git add`, never commit, push or merge; no AI
attribution; no secrets; nothing temporary in the tree.

Decision markers: `Hunter decided` (a stated requirement), `architect decided: <why>`, and
`needs Hunter` (one open, section 12: NH-B5).

Clean-room: everything here comes from the pinned sources and public documentation. Source paths
are relative to `/private/tmp/claude-501/s/770938704302/scratchpad/up/` (agentgateway at tag
v1.8.1, the version drydock pins; kagent at tag v1.0.1). AWS pages, the OpenTofu release page
and the `hashicorp/aws` provider's resource pages at tag v6.75.0 were read on 2026-12-06.
Nothing about any employer's or any user's AWS setup is in this plan, and none may be added to
the repository.

Claim status: **Confirmed** (source read at the cited lines, public page read, or run offline
with the pinned tool), **Plausible** (follows from source, not run; each has a verification item
in section 8.4).

## 1. Goal

`Hunter decided (2026-12-06):` Bedrock now, not after the pilot. The pilot stays Claude-only:
these are Claude models served by Bedrock. Hunter's own provider configuration (AWS account,
region, model and inference-profile IDs, role ARNs) lives in a private file outside the
repository.

1. `make profile INFERENCE_PROFILE=bedrock` points the three models at Bedrock through the
   existing gateway. Agents, ModelConfigs and the gateway URL do not change, and no AWS credential
   or AWS request signing happens inside a sandbox.
2. A private values file, outside the repository, supplies the region and the Bedrock model ID
   for each drydock model name. The repository holds no real region choice, model ID, account ID
   or ARN, and `make lint` fails if an ARN or account ID is committed.
3. CI proves the whole path (script, overlay, Secret, chart, gateway, wire format, credential
   rotation) against the mock, with no AWS account. A live check exists, is manual and opt-in,
   and is bounded to two short requests on the cheapest model.
4. `docs/plans/m2-design.md` accepts provider type `bedrock` from wave 1.
5. `make aws-plan`, `make aws-up` and `make aws-down` add and remove the AWS side in the user's
   own account with OpenTofu: a role that may invoke only the named models, and a monthly budget
   with alerts and an automatic stop. Its inputs and its state stay outside the repository.

## 2. Non-goals

- Non-Claude models on Bedrock. Nothing checks the ID, but only Claude IDs are designed and
  tested (Claude-only pilot).
- Bedrock Guardrails, the `bedrock-mantle` endpoint as a choice, Bedrock API keys at the gateway,
  embeddings, rerank, provisioned throughput, batch.
- Ambient AWS identity for the gateway (EKS Pod Identity or IRSA) and `assumeRole`. Designed in
  D4 so the schema has room; built with the M3 cloud work (Hunter decided, NH-B1).
- The direct path, where a claude-harness sandbox calls Bedrock itself with a bearer token
  injected at egress (D10). Documented as the fallback, not built (Hunter decided, NH-B3).
- A credential refresher. On kind the user re-runs one command when the session credentials
  expire (D5).
- Any M2 CLI code. Section 11 amends the M2 plan; the M2 packages build it.
- An egress NetworkPolicy for the gateway. None exists today for `api.anthropic.com` either (D7).
- A drydock MCP server or a Kiro adapter (section 10 records the candidate).
- Calling AWS from CI, from `make up`, `make test`, `make lint` or `make e2e`. Ever. The only
  targets that reach AWS are `make aws-plan`, `aws-up`, `aws-down` (section 14) and the two
  spending paths of D9.
- Any AWS resource beyond the list in section 14.1: no VPC or endpoint, no model invocation
  logging (prompts are never logged), no S3 bucket, no KMS key, no IAM user or access key, no
  application inference profile, no anomaly monitor, no Organizations or SCP change.
- Requesting model access or accepting a model's licence from code. Hunter does that once by
  hand (section 15).
- Moving the kind module from Terraform to OpenTofu. `terraform/kind` is untouched; M2 removes
  it (M2 NH1).

## 3. Facts the design rests on

| # | Fact | Status |
|---|---|---|
| F1 | `AgentgatewayModel` takes `provider: Bedrock` with a required `bedrock` block (`region`, default `us-east-1`; optional `guardrail`, `endpointPreference`). | Confirmed: `agentgateway/controller/api/v1alpha1/agentgateway/agentgateway_model_types.go:55, 94-96, 266`; `agentgateway_backend_types.go:570-592` |
| F2 | `AgentgatewayModel` has no model-name field for Bedrock. The upstream name is the requested name unless a `policies.transformations` entry rewrites `model`; that rewrite runs before the gateway reads the model, so it drives the path, the wire format and the request sent upstream. The client's original name is kept for logs. | Confirmed: `controller/pkg/agentgateway/translator/model_collections.go:608-621, 780-791, 911-915`; `crates/agentgateway/src/llm/mod.rs:3473-3540, 3557-3558`; upstream test data `controller/test/e2e/testdata/modelrouting/setup.yaml:65-68` |
| F3 | Credentials: `policies.auth.aws`. With `secretRef` the controller reads Secret keys `accessKey`, `secretKey` and optional `sessionToken` and sends them to the proxy as explicit credentials. Without it the proxy uses the AWS SDK default chain (environment, web identity, container credentials, instance metadata). `assumeRole` uses the ambient credentials as its source and cannot be combined with `secretRef`. | Confirmed: `agentgateway_policy_types.go:2360-2390, 2395-2434`; `controller/pkg/wellknown/constants.go:4-9`; `controller/pkg/agentgateway/plugins/backend_policies.go:1686-1760`; `crates/agentgateway/src/http/auth/aws.rs:773-826, 854-904` |
| F4 | Requests are signed with SigV4, service name `bedrock` by default, over the body and the `host`, `content-type`, `date`, `x-amz-*` and `x-amzn-*` headers; the region comes from the model's `bedrock.region`. | Confirmed: `aws.rs:579-589, 591-711, 731-737`; `mod.rs:1712-1716` |
| F5 | For a model ID that contains `anthropic.claude` (a foundation-model ID, a system inference-profile ID such as `us.anthropic.claude-...`, or an inference-profile ARN), the gateway uses the Anthropic-native route on the runtime endpoint: `POST https://bedrock-runtime.<region>.amazonaws.com/anthropic/v1/messages`, Anthropic JSON and SSE. A `/v1/messages` client passes through; a `/v1/chat/completions` client is translated to Messages and back. | Confirmed: `crates/llm/src/bedrock.rs:34-38, 64-68, 95-121, 215-250, 292-327`; `mod.rs:359-388` |
| F6 | For any other ID (for example an application inference-profile ARN, which does not contain `anthropic.claude`) the gateway falls back to Converse: `/model/<id>/converse` and `/converse-stream`, whose streaming is AWS event-stream framing, not SSE. Setting `AGENTGATEWAY_BEDROCK_RUNTIME_CONVERSE=true` on the proxy forces Converse for every model. | Confirmed: `bedrock.rs:36-37, 260-266, 303-313`; `crates/llm/src/conversion/bedrock.rs:1311, 2286, 3482` |
| F7 | `endpointPreference` on an `AgentgatewayModel` is dropped by the controller (it is translated only for `AgentgatewayBackend`), so a model always gets `RuntimePreferred`. | Confirmed: `model_collections.go:786-791` against `controller/pkg/syncer/backend/backend_plugin.go:608-620` |
| F8 | `baseURL` works with any provider: it becomes a host override with path prefix `/`, TLS only for `https`, and the Bedrock path is still appended and the request still signed. | Confirmed in source: `model_collections.go:722-724`; `crates/agentgateway/src/types/agent_xds.rs:196-237`; `mod.rs:1310-1313, 1497-1514`. That an in-cluster HTTP mock then receives the signed request is Plausible (VB1) |
| F9 | The gateway already adapts Claude Code traffic for Bedrock: it strips characters Bedrock rejects from `metadata`, drops `web_search` server tools, and removes `oauth-*` beta headers. | Confirmed: `bedrock.rs:131-205`; `conversion/bedrock.rs:4435-4460` |
| F10 | AWS documents the Messages API on `bedrock-runtime` at the `/anthropic` base path, with SigV4, a Bedrock API key or a short-term bearer token. The page's SigV4 example uses `/model/<id>/invoke`; its `/anthropic/v1/messages` example uses an API key. That AWS accepts SigV4 on `/anthropic/v1/messages` is therefore Plausible (VB4). | Page read: `https://docs.aws.amazon.com/bedrock/latest/userguide/inference-messages-api.html`, `.../apis.html` |
| F11 | Inference needs `bedrock:InvokeModel` and, for streaming (including ConverseStream), `bedrock:InvokeModelWithResponseStream`. A policy that names an inference profile must also name the foundation model in every Region the profile routes to; the `bedrock:InferenceProfileArn` condition restricts the model to use through that profile. | Confirmed (pages read): `.../inference-prereq.html`, `.../inference-profiles-prereq.html` |
| F12 | `aws configure export-credentials --format env` prints the resolved credentials as shell `export` lines; `--format process` prints JSON. | Confirmed (page read): `https://docs.aws.amazon.com/cli/latest/reference/configure/export-credentials.html`. That the `env` format includes `AWS_CREDENTIAL_EXPIRATION` was not on the page: unverified, treated as optional |
| F13 | kagent's claude harness accepts a `ModelConfig` with `provider: Bedrock`: `bedrock.region` only, `apiKeySecret` without a key name. It sets `CLAUDE_CODE_USE_BEDROCK=1` and `AWS_REGION`, adds `https://bedrock-runtime.<region>.amazonaws.com:443` to the actor's egress, and binds only the bearer form (`AWS_BEARER_TOKEN_BEDROCK`) to header injection at the Substrate egress gateway (`authorization: Bearer`). IAM keys in that Secret are rejected ("cannot use gateway header injection"), and `actorJwt` is rejected for Bedrock. | Confirmed: `kagent/go/core/internal/translator/claude/compiler.go:225-262`; `go/core/internal/translator/credentials.go:194-206, 243-246, 282-286`; `claude/compiler_test.go:66-78`; `docs/architecture/credential-injection.md:64`; `go/api/v1alpha3/modelconfig_types.go:585` |
| F14 | A Bedrock API key is either short-term (at most 12 hours, bound to one Region, inherits the generating principal's permissions) or long-term (creates an IAM user; AWS says exploration only). | Confirmed (page read): `.../api-keys.html` |
| F15 | drydock's NetworkPolicies are ingress-only. No policy limits what the gateway pod can reach. | Confirmed: `charts/drydock/templates/security/networkpolicy-inference.yaml:12, 34`, `networkpolicy-kagent.yaml:14` |
| F16 | Two gitleaks rules (an ARN carrying a 12-digit account, and an account ID assigned to an `aws_account`-shaped key), with the AWS documentation accounts allowlisted, flag three synthetic lines, pass a file with documentation ARNs and a sha256 digest, and add no finding on the current tree. | Confirmed: run with the pinned gitleaks 8.30.1 in the scratchpad |
| F17 | kagent serves MCP at `/mcp` on the controller port behind the same authentication middleware as A2A, with tools `list_agents` and `invoke_agent`. | Confirmed: `kagent/go/core/pkg/app/app.go:450`; `go/core/internal/mcp/server.go:28, 103-113` |
| F18 | Bedrock model access: the first invocation of a third-party model in an account starts an AWS Marketplace subscription in the background (up to 15 minutes), and the caller of that first invocation needs `aws-marketplace:Subscribe`, `Unsubscribe` and `ViewSubscriptions` and the account a valid payment method; after that, invoking needs no Marketplace permission. Invoking for the first time accepts the model's licence. Anthropic models earlier than Claude Opus 4.7 also need a first-time-use form once per account (a description and a URL), submitted in the console's model catalog or with the `PutUseCaseForModelAccess` API; the agreement can stay pending, and AWS sends an email when it completes. So it can be done by API, and it is one-time and account-level. | Confirmed (page read): `https://docs.aws.amazon.com/bedrock/latest/userguide/model-access.html` |
| F19 | AWS Budgets: billing data "is updated at least once per day" and alerts follow that cadence; forecast alerts need about five weeks of usage data. A budget action can apply an IAM policy to a role, automatically, at a threshold, through a role that AWS Budgets assumes. A completed action can be reversed, after which it is not evaluated again in that period unless it is reset. | Confirmed (pages read): `.../cost-management/latest/userguide/budgets-best-practices.html`, `budgets-controls.html`, `budgets-action-configure.html`, `budgets-action-review.html`. The example policy for the execution role did not survive text extraction, so the role's exact permissions are Plausible (VA2) |
| F20 | The newer "block Amazon Bedrock requests" budget action works only from the management account of an AWS Organization, through a service control policy, and does not block the management account or a standalone account. | Confirmed (page read): `.../budgets-action-block-bedrock.html`. Not usable in one existing account; the IAM-policy action of F19 is used instead |
| F21 | Bedrock records the calling IAM principal on every inference request, and tags on that principal become cost allocation tags (key prefix `iamPrincipal/` in the cost reports) once activated. Activation is done from a standalone account or an Organization's payer account, applies to the billing data as a whole, is not retroactive, and can take 24 hours; a tag is offered for activation only after the principal has made a Bedrock call. Cost data can take up to 24 hours to appear. Application inference profiles are the other way to tag Bedrock cost. | Confirmed (pages read): `.../bedrock/latest/userguide/cost-mgmt-iam-principal-tracking.html`, `cost-mgmt-application-inference-profiles.html`, `.../awsaccountbilling/latest/aboutv2/activating-tags.html`. That a budget can filter on such a key, and the exact key string, are Plausible (VA4) |
| F22 | Cost Anomaly Detection allows one AWS-managed "AWS services" monitor per account, and monitors on cost allocation tags only from a management account. | Confirmed (pages read): `.../cost-management/latest/userguide/management-limits.html`, `getting-started-ad.html` |
| F23 | Pins available today: OpenTofu v1.13.11 (published 2026-11-30) with `tofu_1.13.11_{darwin_arm64,linux_amd64,linux_arm64}.zip` and `tofu_1.13.11_SHA256SUMS` on its GitHub release; provider `hashicorp/aws` 6.75.0 on `registry.opentofu.org`; `tflint-ruleset-aws` v0.50.0. The provider at v6.75.0 documents `aws_budgets_budget` (`filter_expression`, `notification`), `aws_budgets_budget_action` (`APPLY_IAM_POLICY`, `AUTOMATIC`, `iam_action_definition` with `policy_arn` and `roles`, `execution_role_arn`) and `aws_ce_cost_allocation_tag`. | Confirmed (release API, registry API and those three resource pages read). The `aws_iam_role` arguments used (`permissions_boundary`, `max_session_duration`, `force_detach_policies`) are from general knowledge. Not run: no `tofu` binary was downloaded for this plan |
| F24 | The two gitleaks rules of F16 flag a tfvars line `aws_account_id = "<12 digits>"`, a role ARN in a tfvars list and a role ARN in a state file, and pass the same lines written with a documentation account. A key named `account_id` without the `aws` prefix is not matched. | Confirmed: run with the pinned gitleaks 8.30.1 in the scratchpad on generated values |
| F25 | Since main `445e116`: `hack/tools.sh` installs every tool into `.bin/` from `install/versions.env` and verifies it against `install/checksums.txt` (30 assets: ten tools, three platforms); `hack/check-versions.sh` checks restated pins and keeps the kind provider's version as a constant because it lives in `versions.tf` and the lock file; `make lint` runs `terraform fmt`, `init -backend=false -lockfile=readonly`, `validate` and `tflint` on `terraform/kind`; `.gitignore` already has `**/.terraform/`, `*.tfstate` and `*.tfstate.*`; CI calls only `make` targets. | Confirmed: `hack/tools.sh:2-11, 51-59`, `hack/check-versions.sh:6-7, 37-47`, `Makefile:87-106`, `.gitignore:4-6`, `.github/workflows/ci.yml` |

## 4. Design

### 4.1 The request path

```
actor (gVisor) -> atenet-egress -> inference-gateway :8080       (unchanged; no AWS credential here)
  AgentgatewayModel claude-haiku-5-5: provider Bedrock, bedrock.region, model -> <private model ID>
  SigV4 with the session credentials in Secret bedrock-credentials
    -> https://bedrock-runtime.<region>.amazonaws.com/anthropic/v1/messages      (F5)
    -> or /model/<id>/converse[-stream] when the ID does not contain "anthropic.claude"   (F6)
```

### 4.2 Decisions

D1. **Bedrock is a provider type behind the gateway; the kagent side does not change.**
`architect decided:` it is D7 and D8 of `docs/architecture.md` applied again. The ModelConfigs
stay `OpenAI` pointed at the gateway (and, in M2, `Anthropic` with `actorJwt` for the claude
harness). The gateway holds the only AWS credential and does the signing, so both harnesses work,
the allow-list still holds, and M2's metering and budgets see every request. D10 covers the other
path.

D2. **Provider block.** The chart value, and the same keys in M2's `drydock.yaml`:

```yaml
providers:
  bedrock:
    type: bedrock
    secretRef: {name: bedrock-credentials}   # repository: charts/drydock/profiles/bedrock.yaml
    region: <aws-region>                     # private file
    modelIds:                                # private file; key = drydock model name
      claude-opus-5-5:   <bedrock model or inference-profile ID>
      claude-sonnet-5-5: <...>
      claude-haiku-5-5:  <...>
    # baseURL: https://...                   # optional (D8)
```

Rendered for each model that uses the provider:

```yaml
spec:
  provider: Bedrock
  bedrock: {region: <region>}
  baseURL: <only when set>
  policies:
    auth: {aws: {secretRef: {name: bedrock-credentials}}}
    transformations:
      - {field: model, expression: '"<modelIds[<model name>]>"'}
```

`architect decided:`
- The ID map sits under the provider, not on `models.<n>`. Switching a model between `anthropic`
  (where the drydock name is the real name) and `bedrock` is then one field, nothing dangles on
  the model after a profile switch with `--reset-then-reuse-values`, and every private fact lives
  under `providers.<name>`, which renders nothing unless a model selects it. This departs from
  the unbuilt CRD sketch in M2 Q4 ("`InferenceModel` (provider ref, upstream ID)"); section 11
  notes it there.
- `modelIds` values match `^[A-Za-z0-9._:/-]+$` (IDs and ARNs; no quote or backslash, so the
  value is safe inside the CEL string literal). `region` matches `^[a-z0-9-]+$`, at most 63
  characters, as upstream does.
- No `endpointPreference` (F7 makes it a no-op) and no guardrail (non-goal).
- Schema: type `bedrock` requires `secretRef`, `region` and `modelIds`; `region`, `modelIds` and
  `baseURL` are rejected on `mock` and `anthropic`. Template validation: every model that uses a
  bedrock provider has a `modelIds` entry, else `fail` naming the model and the private file.
- Family (M2 section 6.2): `anthropic` by default for type `bedrock`, because the pilot is
  Claude-only; `family:` on a model still overrides it.

D3. **Profile and private overlay.** `charts/drydock/profiles/bedrock.yaml` declares the
provider (type and Secret name) and points the three models at it, exactly as `anthropic.yaml`
does. It holds no region and no model ID, so it does not render alone. The private file supplies
them and is passed as a second `-f`, after the profile:

```
helm upgrade --install drydock charts/drydock ... \
  -f charts/drydock/profiles/bedrock.yaml -f "$private"
```

- Path: `$DRYDOCK_VALUES` if set, else `${XDG_CONFIG_HOME:-$HOME/.config}/drydock/values.yaml`.
  `architect decided:` this is the path Hunter's coordinator proposed and nothing argues against
  it. One thing to know: M2's state directory (`os.UserConfigDir()/drydock`, D7 there) is
  `~/Library/Application Support/drydock` on macOS, so the hand-written private file and the
  CLI's state are in different places on purpose. The private file is user-authored
  configuration; the state directory holds tools and a kubeconfig.
- Only the `bedrock` profile reads it. `architect decided:` `mock` and `anthropic` need nothing
  private, and `make up`, `make profile` and `make e2e` must behave the same on every machine. A
  file that exists in a home directory must never change what the mock profile installs.
- The script refuses a private file that is missing (it names the path and `docs/bedrock.md`) or
  that resolves to a path inside the repository. `.gitignore` gains `/values.yaml`,
  `*.private.yaml` and `/.drydock/` as a second line of defence.
- The file should contain only `providers.<name>.region`, `.modelIds` and `.baseURL`. On the make
  path Helm merges whatever is in it; M2's CLI enforces the rule (section 11).
- After a bedrock run the Helm release record in the cluster holds the private values (region,
  IDs). That is the user's cluster, not the repository, and no value can hold a credential.

D4. **Credentials: where they live.** Secret `bedrock-credentials` in `drydock-inference`, keys
`accessKey`, `secretKey`, `sessionToken` (F3; the names are agentgateway's and cannot be
changed). Read only by the agentgateway controller, as the Anthropic key is. The chart only names
it.

`profiles/secrets/k8s/put-aws-secret.sh NAMESPACE NAME` reads `AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN` from the caller's environment and writes the
Secret with a server-side apply. Each value goes through the shell builtin `printf` and a pipe
into `base64`, and the manifest is assembled by `printf` into `kubectl apply --server-side -f -`.
No file, no argv, no log line, no here-document (bash 3.2 writes those to a temporary file).

`architect decided:`
- The standard AWS variable names, read from the environment, like `ANTHROPIC_API_KEY`. The
  `aws` CLI stays the user's own tool; drydock neither downloads nor calls it.
- `AWS_SESSION_TOKEN` is required. A session token means temporary credentials, so the script
  cannot be handed a long-lived IAM user key by accident. Someone who has only such a key runs
  `aws sts get-session-token` first. There is no switch to turn the check off.
- When `AWS_CREDENTIAL_EXPIRATION` is set the script logs the expiry and records it as the
  annotation `drydock.hmetcalfew.github.io/credentials-expire-at` on the Secret. An expiry time is
  not a credential.
- Ambient identity, for a later EKS cluster: `policies.auth.aws: {}` (no Secret; the SDK chain
  finds Pod Identity or IRSA credentials on the gateway pod, F3) with optional
  `assumeRole.roleArn`. The values shape reserved for it is `providers.<n>.ambient: {}` in place
  of `secretRef`, plus `assumeRole: {roleArn}`. Not built now: on kind it could only fail, and it
  needs a ServiceAccount association on a Deployment the agentgateway controller creates, which
  was not read in source (NH-B1).

D5. **Credentials: refresh on kind.** Session credentials from IAM Identity Center or
`sts:AssumeRole` expire (commonly after an hour; the permission set or role decides). When they
do, Bedrock rejects the signature and tasks fail. The refresh is one command, which touches only
the Secret:

```sh
( eval "$(aws configure export-credentials --profile <profile> --format env)" && make bedrock-credentials )
```

With BR6 the profile is `drydock-invoke`, which assumes the role `drydock-bedrock-invoke` from
the login profile (section 15). That is a chained role session, which AWS limits to one hour
(Plausible, VA3), so on the live profile the refresh is hourly; section 14.4 counts that as a
protection. The subshell keeps the credentials out of the interactive shell. The controller watches the
Secret and pushes the new credentials to the proxy; that this happens without a gateway restart
is Plausible (VB2; fallback: `make bedrock-credentials` also restarts `deployment/inference-gateway`).
`architect decided:` no refresher workload. The source of fresh credentials is a browser login on
the laptop, which nothing in the cluster can perform. OpenBao (M2 add-on) does not change this:
it would store the same expiring values. On EKS the problem disappears with ambient identity.

D6. **Least-privilege IAM, documented with placeholders.** `docs/bedrock.md` carries this policy
for a dedicated role that the user's own identity may assume (BR6 creates it as
`drydock-bedrock-invoke` and renders this policy from variables, section 14), so the gateway never
holds broader
credentials than "invoke these models" (F11):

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

One foundation-model line per Region the profile routes to. Only the named models: no wildcard
resource, no `bedrock:*`. `Hunter decided (2026-12-06):` the documentation recommends allowing
only the named model ARNs. For the first checks, name only the cheapest model (D9). The document
states that the policy as written was checked against AWS's pages, not against AWS (VB4), and
that `bedrock:CountTokens` is deliberately absent (Claude Code's token counting will be refused;
VB5 records whether that matters).

D7. **Egress.** The gateway pod reaches `bedrock-runtime.<region>.amazonaws.com:443`. No
NetworkPolicy changes: the policies are ingress-only (F15) and the gateway already reaches
`api.anthropic.com` the same way. `architect decided:` not adding an egress policy here. A
NetworkPolicy cannot name a DNS host, and the chart's invariants forbid `ipBlock` and
`0.0.0.0/0`. The sandbox's own egress is untouched: it still reaches only the gateway. The
missing gateway egress limit is added to "Known gaps" in `docs/architecture.md`.

D8. **`baseURL` on a bedrock provider.** Optional, `http` or `https`.
`architect decided:` it is what lets CI run the real user path (profile script, private overlay,
Secret, chart, gateway) against the mock, which a rendered-only test cannot do; `AgentgatewayModel`
has the field for every provider (F8). The live-check script refuses to run when it is set.

D9. **Cost controls.** `Hunter decided (2026-12-06, relayed by the coordinator):` live checks on
Hunter's AWS account are approved, with a hard, small spend: the cheapest Claude model, a low
`max_tokens`, one or two short requests; drydock's own budget defaults to a tiny dollar cap for a
bedrock provider; the documentation describes an AWS Budgets alert with placeholder amounts and
recommends an IAM policy that allows only the named model ARNs.

- Nothing automatic can reach AWS. CI has no AWS credential. `make up`, `lint`, `test` and `e2e`
  never select the bedrock profile with a real endpoint. `test/e2e` refuses to start when any
  model points at a live provider (section 8.3), which also closes the same hole for the
  `anthropic` profile.
- The only two ways to spend: `make profile INFERENCE_PROFILE=bedrock` followed by a task, and
  `make bedrock-live`. Both need the private file and fresh credentials first.
- `make bedrock-live` (`hack/bedrock-live.sh`) is the bounded check. It requires
  `DRYDOCK_LIVE=bedrock` in the environment, requires that `claude-haiku-5-5` is a Bedrock model
  with no `baseURL`, and sends exactly two requests to the gateway (reached as
  `test/e2e/gateway_test.go` reaches it): one non-streaming `/v1/chat/completions` and one
  streaming `/v1/messages`, each to `claude-haiku-5-5`, each with `max_tokens: 16` and a
  one-line prompt. No retries. The counts and the limit are constants; no flag or variable raises
  them. Upper bound: two requests, 32 output tokens.
- Cheapest by construction: for the first checks the private file maps all three drydock names to
  the cheapest model's ID, and the IAM policy names only that model. An agent task on the
  `sample` agent (which uses `claude-opus-5-5`) then also runs on the cheapest model, and a
  request for anything else is refused by AWS.
- A `make task` on the bedrock profile is not bounded by drydock before M2. The document says so.
- M2 (section 11): a provider of type `bedrock` with no entry under `budgets.providers` gets a
  default cap of 25 USD per calendar month (`Hunter decided`, NH-B4). M2 budgets are enforced
  at dispatch, so the AWS side is the hard limit.
- The AWS side is BR6: a monthly budget, 25 USD by default (the same number, `Hunter decided`),
  with email alerts and an automatic stop. Section 14.4 lists every layer and says how fast
  each one acts. `docs/bedrock.md` links `docs/aws-bootstrap.md` and describes no console steps
  of its own.

D10. **Two Bedrock paths; the gateway path is the default.**

| | (a) Through agentgateway (default, built) | (b) Direct from a claude-harness sandbox (not built) |
|---|---|---|
| Harnesses | `kagent` and, in M2, `claude` | `claude` only (F13) |
| kagent `ModelConfig` | unchanged: `OpenAI` or `Anthropic` at the gateway | `provider: Bedrock`, `bedrock.region`, `apiKeySecret` |
| Credential | Session credentials in `drydock-inference`, SigV4 at the gateway; ambient identity later | A Bedrock API key (bearer) in a Secret in `kagent`; the sandbox sees a placeholder and the Substrate egress gateway injects it (F13). IAM keys are refused |
| Sandbox egress | the gateway only | `https://bedrock-runtime.<region>.amazonaws.com:443`, added by kagent's compiler |
| Model allow-list | `AgentgatewayModel` names | none at the gateway; IAM only |
| M2 usage and budgets | metered at the gateway; caps apply | not metered (the gateway never sees it), as in subscription mode; no drydock cap can count it; AWS Budgets is the only limit |
| Credential lifetime | minutes to hours, refreshed by one command | short-term key at most 12 hours and one Region, or a long-term key tied to an IAM user (F14) |

`architect decided:` (a) is the default and the only path built. It keeps one credential in one
namespace, needs no API key, works for both harnesses and keeps M2's metering. (b) stays written
down because it is the fallback if the claude harness does not work through the gateway on
Bedrock (VB5), and because kagent already supports it. If it is ever built it follows
subscription mode's pattern: its own ModelConfig, opt-in, direct, reported as unmetered (NH-B3).

D11. **Subscription mode and the `anthropic` profile.** Subscription mode is unaffected: its four
objects talk to `api.anthropic.com` directly and coexist with the bedrock profile as with the
other two. A persona is either on subscription (direct, unmetered) or behind the gateway; a stack
meant to run entirely on Bedrock leaves subscription mode off. `anthropic` and `bedrock` are
alternative profiles for the same three names on the make path. In M2 the choice is per model:
`models.<name>.provider` names a provider, so a persona picks Bedrock by listing a model whose
provider is the bedrock one (M2 section 8.5 is keyed by provider and model name already). One
model name has one provider; the same Claude model on two providers at once needs two model names
and is not designed here (M2 keeps same-model failover across providers for M3).

### 4.3 Contract (binding names)

| Name | Value |
|---|---|
| Provider type | `bedrock` |
| Profile overlay | `charts/drydock/profiles/bedrock.yaml` (provider `bedrock`, `secretRef.name: bedrock-credentials`, three models) |
| Fixture overlays (synthetic, committed) | `charts/testdata/overlay/bedrock.yaml` (region and three `modelIds`); `charts/testdata/overlay/bedrock-mock-endpoint.yaml` (the same plus `baseURL` to the mock, and `claude-haiku-5-5` back on provider `mock` so the mock stays deployed) |
| Fixture values | region `us-east-1`; IDs `us.anthropic.claude-example-{opus,sonnet,haiku}-v1:0`. Not real model IDs; each contains `anthropic.claude` (F5) and `example` |
| Private file | `$DRYDOCK_VALUES`, else `${XDG_CONFIG_HOME:-$HOME/.config}/drydock/values.yaml` |
| Secret | `bedrock-credentials` in `drydock-inference`; keys `accessKey`, `secretKey`, `sessionToken`; optional annotation `drydock.hmetcalfew.github.io/credentials-expire-at` |
| Environment | `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN` (all required), `AWS_CREDENTIAL_EXPIRATION` (optional), `DRYDOCK_LIVE=bedrock` (live check only) |
| Scripts | `profiles/secrets/k8s/put-aws-secret.sh NAMESPACE NAME`; `hack/bedrock-live.sh` |
| Make targets | `profile INFERENCE_PROFILE=bedrock`; `bedrock-credentials`; `bedrock-live` |
| Mock route | `POST /anthropic/v1/messages` (Anthropic Messages, JSON and SSE); reply text `DRYDOCK-MOCK-OK model=<model in the body>` |
| Mock stats | `/stats` gains `"bedrock": {"messages": N, "streamed": N, "rejected": N, "models": {"<id>": N}, "last": {"region", "service", "access_key_sha256", "session_token_sha256"}}` |
| Golden cases | `bedrock` (14 objects), `bedrock-mock-endpoint` (16), `bedrock-subscription` (18) |
| gitleaks rules | `drydock-aws-arn-account`, `drydock-aws-account-id`; allowlisted accounts `111122223333`, `123456789012`, `000000000000` |
| AWS module (BR6) | `infra/aws/bedrock/`; wrapper `hack/aws.sh plan\|up\|down\|lint\|test`; Make targets `aws-plan`, `aws-up`, `aws-down` |
| AWS module environment | `AWS_PROFILE` (required for plan, up, down); `DRYDOCK_AWS_APPLY` (required for up: the sha256 `make aws-plan` printed; for down: `destroy`) |
| AWS private files | directory `${XDG_CONFIG_HOME:-$HOME/.config}/drydock`: `aws.tfvars` (inputs), `aws/terraform.tfstate`, `aws/plan.tfplan`, `aws/.terraform/` |
| AWS names made by the module | roles `drydock-bedrock-invoke`, `drydock-budget-action`; policies `drydock-bedrock-invoke`, `drydock-bedrock-stop`, `drydock-budget-action`; budget `drydock-bedrock`; tag `drydock=true` on each |
| AWS names made by hand | permission set `DrydockProvisioner` or role `drydock-provisioner` with policy `DrydockProvisioner`; boundary policy `DrydockBoundary`; CLI profiles `drydock` (provisioner) and `drydock-invoke` |
| Module variables | `aws_account_id`, `region`, `model_arns`, `inference_profile_arns`, `invoke_trusted_principals`, `budget_email`, `monthly_cap_usd` (default 25), `budget_services` (default `["Amazon Bedrock"]`), `cost_tag_key` (default unset) |
| Module outputs | `invoke_role_arn`, `budget_name` |
| New pins | `OPENTOFU_VERSION=1.13.11`, `TFLINT_AWS_RULESET_VERSION=0.50.0` in `install/versions.env`; provider `hashicorp/aws` 6.75.0 in `versions.tf` and the lock file |

## 5. Guarding the repository against private values

Three layers, strongest first.

1. Structure. The private file lives outside the repository and the script refuses one inside
   it. The committed profile cannot carry a region or an ID (a test fails if
   `profiles/bedrock.yaml` has `region`, `modelIds` or `baseURL`), and the fixtures must use the
   synthetic values of section 4.3 (a test fails otherwise). The AWS module follows the same
   rule: its tfvars, state, saved plan and OpenTofu data directory are in the private
   directory, `hack/aws.sh` refuses a tfvars path inside the repository, and the committed
   example uses a documentation account.
2. gitleaks. The two rules of F16 are added to `.gitleaks.toml`; `make lint` scans the tree and
   every commit, so an ARN or account ID that was committed and deleted still fails. The built-in
   rules already catch AWS access key IDs. The module's account variable is named
   `aws_account_id` so that a tfvars line or a state file copied into the tree is caught (F24).
3. `.gitignore`, for a file someone drops in the tree anyway (BR6 adds `*.tfvars` and
   `*.tfplan`; `**/.terraform/` and `*.tfstate` are already there).

Stated plainly: region names and system inference-profile IDs are public strings and no pattern
can tell a user's choice from an example. Layer 1 is what keeps them out. gitleaks runs at lint
time, not at commit time, so a pushed branch can hold a finding until CI fails it.

## 6. Work packages

Pre-wave: one pull request, before M2 wave 1 starts. `architect decided:` wave 1's WP1, WP3 and
WP4 edit the same schema, mock and chart files; landing this first gives them one base and makes
`bedrock` an existing type they extend, not a parallel edit. BR1, BR2, BR3 and BR5 own disjoint
files and can run in parallel in separate worktrees (names come from section 4.3); BR4 follows.
Builders are Sonnet; the reviewer is Opus and sees the diff, this plan and the playbook only. No
builder runs a cluster-changing command or any `aws` command.

BR6, the AWS module, is a second pull request. It needs nothing from BR1 to BR5 and they need
nothing from it. `architect decided:` it is not built at the same time as BR2, because both edit
`Makefile`, `hack/hack_test.go` and `.gitignore`; it starts from main after the pre-wave pull
request has merged (recommended, so its lint already has BR2's gitleaks rules), or it merges
before BR2 starts. Either way it merges before M2 wave 1, because it also edits files that M2's
WP2 and WP11 own (`install/versions.env`, `install/checksums.txt`, `hack/check-versions.sh`,
`Makefile`, `hack/hack_test.go`). The first live check (section 9) needs both pull requests.

### BR1. Chart: provider type, profile, fixtures, goldens

Files: `charts/drydock/values.schema.json`, `charts/drydock/templates/_helpers.tpl`,
`charts/drydock/templates/inference/models.yaml`, `charts/drydock/profiles/bedrock.yaml`,
`charts/drydock/values.yaml` (comment only), `charts/testdata/overlay/**`,
`charts/testdata/golden/bedrock*.yaml`, `charts/charts_test.go`.

Spec: D2, D3 (profile content), D8 and the tests of section 8.1. The template branch renders the
block shown in D2; the expression is the ID inside a CEL string literal. Existing goldens must not
change.

Acceptance:
```
PATH="$PWD/.bin:$PATH" go test -race -count=1 ./charts/...
.bin/helm lint --strict charts/drydock -f charts/drydock/profiles/bedrock.yaml -f charts/testdata/overlay/bedrock.yaml
! .bin/helm template drydock charts/drydock -f charts/drydock/profiles/bedrock.yaml
go tool kubeconform -strict -ignore-missing-schemas -kubernetes-version 1.37.0 -summary charts/testdata/golden
git diff --exit-code -- charts/testdata/golden/mock.yaml charts/testdata/golden/anthropic.yaml charts/testdata/golden/mixed.yaml
```
Depends on: nothing.

### BR2. Scripts, Make targets and repository guards

Files: `hack/profile.sh`, `profiles/secrets/k8s/put-aws-secret.sh` (new), `hack/bedrock-live.sh`
(new), `profiles/profiles_test.go`, `hack/hack_test.go`, `Makefile`, `.gitignore`,
`.gitleaks.toml`.

Spec:
- `hack/profile.sh mock|anthropic|bedrock`. For `bedrock`, before any cluster call: resolve the
  private file (D3), refuse a missing file or one inside the repository, require the three AWS
  variables. Then the namespace, `put-aws-secret.sh drydock-inference bedrock-credentials`, the
  Helm command of D3, the existing waits, and a final line that says requests to these models are
  billed to the caller's AWS account. `mock` and `anthropic` are unchanged and ignore
  `DRYDOCK_VALUES`.
- `put-aws-secret.sh`: D4.
- `hack/bedrock-live.sh`: D9.
- `Makefile`: `bedrock-credentials` and `bedrock-live` targets; `profile` help text names
  `bedrock`; in `lint`, a profile that has a fixture of the same name under
  `charts/testdata/overlay/` is linted with it (`-f profile -f fixture`).
- `.gitignore` and `.gitleaks.toml`: section 5.
- Bash 3.2, shellcheck, `shfmt -i 2 -ci`. Tests of section 8.2.

Acceptance: `make lint && go test -race -count=1 ./profiles/... ./hack/...` (`make lint` needs
BR1's profile and fixture present; in a separate worktree run it after merging BR1).
Depends on: BR1 for names and for the `make lint` step.

### BR3. Mock: the Bedrock-native Messages route

Files: `internal/mockllm/**`, `cmd/mock-llm/**`.

Spec: `POST /anthropic/v1/messages`, written from the public Anthropic Messages wire format:
non-streaming JSON and the SSE event sequence, with usage fields. The request must carry
`Authorization: AWS4-HMAC-SHA256 Credential=<id>/<date>/<region>/<service>/aws4_request,
SignedHeaders=..., Signature=<64 hex>`; anything else gets 403 with an AWS-shaped body and counts
as `rejected`. The mock does not verify the signature (it has no secret); it records the scope's
region and service, and sha256 hashes of the access key ID and of `x-amz-security-token`, never
the values. Stats as in section 4.3, counted apart from `chat_completions` so the existing
`chat_completions - via_gateway == 0` invariant holds. `/v1/chat/completions` and its tests do not
change.

Acceptance: `go test -race -cover ./internal/mockllm/... ./cmd/mock-llm/...` and `make build`.
Depends on: nothing.

### BR4. End to end against the mock

Files: `test/e2e/bedrock_test.go` (new), `test/e2e/main_test.go`, `test/e2e/helpers_test.go`.

Spec: section 8.3, including VB1, VB2 and VB3 recorded as Confirmed or Refuted in the handoff. A
Refuted VB1 stops the package and returns to the architect.

Acceptance: `go vet -tags e2e ./test/e2e/...` locally; job `e2e` green in CI. The orchestrator,
not the builder, runs `make e2e` on a recreated cluster.
Depends on: BR1, BR2, BR3.

### BR5. Documentation

Files: `docs/bedrock.md` (new), `docs/architecture.md`, `AGENTS.md`, `README.md`.

Spec: `docs/bedrock.md`: what the profile does and the two paths (D10); prerequisites (model
access, the dedicated role and the policy of D6; a link to `docs/aws-bootstrap.md`, which BR6
writes, for how they are created); the private file with an annotated example
using placeholders only; credentials and refresh (D4, D5); the cheap first check, `make
bedrock-live`, AWS Budgets, and the sentence that every live request is manual, opt-in and
billed (D9); what CI proves and what only the live check proves; errors (expired token, access
denied, unknown model). `docs/architecture.md`: contract rows, D10 gains the bedrock Secret, the
values table gains the provider keys, swap points, and the known gap of D7. `AGENTS.md`: the "No
secrets" section gains the AWS variables and the rule that AWS account IDs, ARNs, regions and
model IDs of a real deployment never enter the tree; "Workflow" lists the bedrock profile with the
checks that need a live credential. `README.md`: the pilot line and the profile list.

Acceptance, after BR1 and BR2 are merged into its worktree: `make lint`, and
`! rg -n '[0-9]{12}' docs/bedrock.md | rg -v '111122223333|123456789012|000000000000'`
(no 12-digit number other than the documentation accounts).
Depends on: BR1 and BR2 for names; its `make lint` step needs both.

### BR6. AWS module (its own pull request)

Files: `infra/aws/bedrock/**` (new: `versions.tf`, `variables.tf`, `main.tf`, `outputs.tf`,
`.terraform.lock.hcl`, `.tflint.hcl`, `aws.tfvars.example`, `tests/*.tftest.hcl`), `hack/aws.sh`
(new), `hack/aws_test.go` (new), `docs/aws-bootstrap.md` (new), `hack/tools.sh`,
`hack/check-versions.sh`, `hack/hack_test.go` (the tool, checksum, version and Make tests only),
`install/versions.env`, `install/checksums.txt`, `Makefile`, `.gitignore`.

Spec: section 14 (module, wrapper, decisions A1 to A12, the two policies) and the tests of
section 8.6.
- Tools: `tofu` and `tflint-ruleset-aws` join `hack/tools.sh` as two more tools installed into
  `.bin/`, with `OPENTOFU_VERSION` and `TFLINT_AWS_RULESET_VERSION` in `install/versions.env` and
  three checksums each in `install/checksums.txt`, copied from the upstream release's checksum
  file (`tofu_<version>_SHA256SUMS`; the ruleset's `checksums.txt`). `hack/tools.sh --verify-all`
  then covers 36 assets. `hack/check-versions.sh` checks `~> $OPENTOFU_VERSION` in
  `infra/aws/bedrock/versions.tf`, keeps the AWS provider's version as a constant beside the kind
  provider's, and fails on a stale `.bin/tofu`.
- Lock file: `tofu providers lock -platform=darwin_arm64 -platform=linux_amd64
  -platform=linux_arm64`, committed. Every `init` in the repository uses `-lockfile=readonly`.
- `Makefile`: `aws-plan`, `aws-up`, `aws-down` call `hack/aws.sh plan|up|down`; `lint` gains
  `hack/aws.sh lint`; `test` gains `hack/aws.sh test`; `lint-prereqs` lists `tofu`.
- `.gitignore`: `*.tfvars`, `*.tfplan`.
- `docs/aws-bootstrap.md`: section 15 as steps, the two policies of section 14.6 with
  placeholders only, the protections table of section 14.4 with its lag statement, the reset, the
  removal, and what stays behind after `make aws-down`.
- Bash 3.2, shellcheck, `shfmt -i 2 -ci`.

The builder has no AWS credential and sets no `AWS_PROFILE`: it runs `tofu fmt`, `validate`,
`providers lock` and the mocked `tofu test` only. It never runs `hack/aws.sh plan`, `up` or
`down` outside the stubbed tests.

Acceptance:
```
make tools && hack/tools.sh --verify-all
make lint
make test
go test -race -count=1 ./hack/...
! rg -n '[0-9]{12}' infra docs/aws-bootstrap.md | rg -v '111122223333|123456789012|000000000000'
```
Depends on: nothing in BR1 to BR5. Serialized with BR2 on three files (section 6, above).

### Gate, then review

`make tools && make lint && make test && make build && make image && make drift`, coverage
reported from `make test`; then the e2e in CI; then the independent reviewer. BR6's pull request
passes the same gate; its e2e job is unchanged and nothing in it reaches AWS. The first
`make aws-plan` against Hunter's account happens after BR6 has merged, from the main checkout
(section 15).

### Where the rest lands in M2

| M2 package | Addition (section 11 has the text) |
|---|---|
| WP1 config | type `bedrock` with `region`, `modelIds`, `baseURL`, `credentials: {aws: ...}`; the private overlay and its strict key set; the default cap; family default |
| WP3 mock | keeps BR3's route; adds Converse and ConverseStream (F6) and 429 on the Bedrock routes |
| WP4 chart | bedrock goldens with per-persona aliases; the schema keeps BR1's rules |
| WP6 release | the three-key AWS Secret in `secrets.Specs`; `credentials.aws` to `secretRef.name` |
| WP8 doctor | credential expiry from the annotation; a bedrock provider with a `baseURL` |
| WP9 docs, WP11 CLI, WP12 e2e, WP13 routing | user docs; `drydock secrets put` replaces the script; the mock e2e and the live items; cap and price handling |
| WP2 toolchain, WP11 CLI | BR6's pins stay in `install/versions.env` and `install/checksums.txt`; `hack/tools.sh`, `hack/aws.sh`, the `aws-*` targets and `infra/aws/bedrock/**` stay as BR6 left them; the CLI does not wrap them in M2 |

## 7. Builder notes

- No real-looking AWS value anywhere: tests generate credentials at run time (`drydock-e2e-` plus
  random hex), and unit tests use canaries such as `canary-secret-key`. A test that needs a
  non-documentation account number builds it at run time (`strings.Repeat("7", 12)`), because
  `make lint` scans test sources too.
- Template map iteration is key-sorted; compare objects by identity.
- `helm` in Go tests runs with its cache, config and data homes in `t.TempDir()`.
- The e2e copies its fixture to `t.TempDir()` and sets `DRYDOCK_VALUES`, because the script
  refuses a private file inside the repository. It sets its own AWS variables and never inherits
  the caller's.

## 8. Test plan

### 8.1 Chart, offline (`charts/charts_test.go`)

| Test | Positive | Negative |
|---|---|---|
| Goldens | `bedrock`, `bedrock-mock-endpoint`, `bedrock-subscription` render byte for byte; the five existing goldens are unchanged | a changed template fails until `-update` |
| Rejections | none | the bedrock profile with no overlay; type `bedrock` without `secretRef`, without `region`, without `modelIds`; a model on the provider with no `modelIds` entry (message names the model); a `modelIds` value with a quote, a space or a backslash; an uppercase region; a `baseURL` that is not http or https; `region`, `modelIds` or `baseURL` on a `mock` or `anthropic` provider; the keys `accessKey`, `secretKey`, `sessionToken`, `roleArn`, `ambient`, `assumeRole` under a provider |
| Invariants on the bedrock goldens | each model has `provider: Bedrock`, the fixture region, `policies.auth.aws.secretRef.name: bedrock-credentials` and exactly one transformation, on `model`, whose expression is the quoted ID for that name; ModelConfigs and the Agent are byte-identical to the `anthropic` golden's; the existing invariants (four NetworkPolicies, no Secret kind, no cluster-scoped object) | no `x-drydock-via` header on a bedrock model; no `baseURL` in the `bedrock` case; no `mock-llm` in the `bedrock` case |
| Private-facts guard | the fixtures hold only the synthetic values of section 4.3 | `profiles/bedrock.yaml` with `region`, `modelIds` or `baseURL` fails |

### 8.2 Scripts and guards, unit (stub `kubectl`, `helm`, `curl`; recorded argv and stdin)

- `profile.sh bedrock`: the Secret is written before Helm runs; Helm gets `-f` the profile then
  `-f` the private file, in that order; no AWS value is in any argv or output. Negative: no
  private file (exit non-zero, path named, no `kubectl` or `helm` call); a private file inside the
  repository, directly and through a symlink; each AWS variable missing in turn, the session token
  with its own message; `helm` failing. `profile.sh mock` with `DRYDOCK_VALUES` set passes no
  second `-f`.
- `put-aws-secret.sh`: the manifest on `kubectl`'s stdin has the three keys, base64 of the
  canaries, and the annotation only when the expiry variable is set; no canary in argv. Negative:
  wrong argument count (exit 2); a missing variable (named, no `kubectl` call).
- `bedrock-live.sh`: exactly two requests, both for `claude-haiku-5-5`, both with
  `max_tokens` 16, one streaming. Negative: `DRYDOCK_LIVE` unset or another value (exit 2, no
  request); the model is not `Bedrock`; the model has a `baseURL`; a non-200 reply (non-zero, no
  retry, second request not sent).
- gitleaks rules, with the pinned binary: an IAM role ARN, an application inference-profile ARN
  and an `aws_account_id` assignment with a generated account are found; the same with each
  documentation account, a foundation-model ARN with no account, and a sha256 digest are not.

### 8.3 End to end (`make e2e`, kind, CI; mock only)

- Guard, in `TestMain`: the suite exits before any test if a model's provider is `Anthropic`, or
  `Bedrock` without the mock's `baseURL`. Negative proof: a unit-testable helper with table cases
  for mock, anthropic, bedrock with and without the mock URL.
- `TestBedrockProfileThroughMock`: generated credentials; `hack/profile.sh bedrock` with the
  mock-endpoint fixture. Then:
  - the two Bedrock models report Accepted and ResolvedRefs (VB1);
  - through the gateway, `claude-opus-5-5` over `/v1/chat/completions` and over `/v1/messages`,
    each streaming and not: 200, and the reply names the fixture's upstream ID, not the drydock
    name (VB3); the mock's `bedrock.messages` rises by one each time, `streamed` on the streaming
    ones, and `chat_completions` does not move;
  - the mock's recorded scope has the fixture region, service `bedrock`, and the hashes of the
    generated access key ID and session token (VB1);
  - `claude-haiku-5-5`, still on the mock provider, is served as before; an unknown model still
    gets 404 `model_not_found`;
  - a task on `sample` completes with the marker (the whole path, kagent harness);
  - rotation: `put-aws-secret.sh` with a second generated set; within a minute the mock records
    the new hashes and the gateway pod was not restarted (VB2).
- Negative: with the Secret's `secretKey` removed, a request fails and `bedrock.messages` does not
  move; `profile.sh bedrock` without a session token fails and the release revision does not
  change; a direct unsigned request to the mock route gets 403 and counts as `rejected`.
- Cleanup: `hack/profile.sh mock`, then one `helm upgrade --reset-values -f profiles/mock.yaml`
  with the other install flags so the fixture's values leave the release, then delete the Secret.
  `assertModelsPointAtMock` and `assertKagentUnchanged` close the test.

### 8.4 Verification items

| # | Item | Where | If refuted |
|---|---|---|---|
| VB1 | A Bedrock `AgentgatewayModel` with an `http` `baseURL` is accepted, and the mock receives `POST /anthropic/v1/messages` signed for the configured region and service, for both client formats, streaming and not | CI, BR4 | Back to the architect. Options: the Converse shape in the mock, or apply the fixture models directly |
| VB2 | Replacing the Secret changes the signing identity without a gateway restart | CI, BR4 | `make bedrock-credentials` restarts the gateway Deployment; documented |
| VB3 | The `model` transformation maps the drydock name to the ID for a Bedrock provider | CI, BR4 | Back to the architect |
| VB4 | AWS accepts the gateway's SigV4 request on `/anthropic/v1/messages` with the policy of D6, streaming and not | By hand: `make bedrock-live` | Force Converse (F6); that needs the proxy environment variable, so back to the architect |
| VB5 | A claude-harness task through the gateway on Bedrock: beta headers, token counting without `bedrock:CountTokens`, dropped `web_search` (F9) | By hand, M2 WP12, under a cap | Path (b) of D10 (NH-B3) |
| VB6 | A Bedrock throttle reaches the client as 429, so M2's provider-limited marking works | Observed if it happens; the mock's 429 on the Bedrock routes covers the format in WP3 | Map the Bedrock error in M2 WP13 |
| VB7 | Expired credentials produce an error a user can recognise | By hand, optional (wait for expiry) | Document the message seen |

### 8.5 Every output path

| Path | Covered by |
|---|---|
| Provider types `mock`, `anthropic`, `bedrock` | goldens for each; rejections for each; e2e traffic for mock and for bedrock against the mock; anthropic and live Bedrock by hand |
| Client formats on a Bedrock model: chat completions, Messages; streaming and not | e2e, four cases, on the native route |
| Upstream shapes: native Messages (F5), Converse (F6) | native: mock and e2e in this change. Converse: not covered until M2 WP3 (NH-B2); until then only a live check would exercise it |
| Subscription on and off with the bedrock profile | goldens |
| Credential present, rotated, incomplete, missing session token | e2e and script tests |
| Private file: default path, `DRYDOCK_VALUES`, missing, inside the repository | script tests |
| AWS module: plan, apply, destroy, lint, test; consent given and refused; filter by service and by tag | section 8.6: mocked `tofu test` and script tests; the real calls by hand (VA1 to VA7) |

Not covered by any test, stated plainly: a real AWS call (VB4 to VB7), ambient identity, path (b),
the Converse shape before WP3, `bedrock-mantle` routing, and anything the AWS module does in a
real account (VA1 to VA7).

### 8.6 The AWS module (BR6)

Module, offline: `tofu test` with `mock_provider "aws"` in every test file; no credential, no
call. Inputs for the positive runs come from the committed `aws.tfvars.example`.

| Test | Positive | Negative |
|---|---|---|
| Invoke policy | the document's resources are exactly the given ARNs, its actions exactly `bedrock:InvokeModel` and `bedrock:InvokeModelWithResponseStream`; with profiles given, the model statement carries the `bedrock:InferenceProfileArn` condition (D6); with none, one statement | `model_arns` empty; a `*` anywhere in a model or profile ARN; an ARN that is not a foundation model; a profile ARN in another account |
| Roles | both roles are named `drydock-*`, carry the boundary `DrydockBoundary` and the tag; the invoke role's session limit is 3600; its trust is the account with `aws:PrincipalArn` equal to the given patterns | `invoke_trusted_principals` empty; `*`; a pattern whose name starts with `*`; a user ARN; another account |
| Stop | `drydock-bedrock-stop` is a Deny on `bedrock:InvokeModel*`; the module attaches it to nothing; the budget-action policy allows only attach and detach of that policy on the invoke role | none |
| Budget | the limit is 25 with the variable unset and the given number when set; monthly; four notifications (50, 80, 100 actual; 100 forecast) to the given address | `monthly_cap_usd` zero or negative; `budget_email` without `@` |
| Budget action | `APPLY_IAM_POLICY`, `AUTOMATIC`, 100 percent actual, the stop policy, the invoke role, the budget-action role | none |
| Filter | unset `cost_tag_key`: a `SERVICE` filter with `budget_services`, and no cost allocation tag resource; set: a tag filter on that key with value `true`, and one cost allocation tag resource, `Active` | `budget_services` empty |
| Inputs | none | `aws_account_id` that is not 12 digits; an uppercase `region` |

Module, static (`hack/aws_test.go`, Go): every `*.tftest.hcl` declares `mock_provider "aws"`;
the module declares no `data` block and no resource type outside the list in section 14.1 (a new
type fails the test until the list in the test changes); every resource that takes tags has
`tags = local.tags`; the lock file names provider 6.75.0 with three `h1:` hashes; the example
tfvars holds only a documentation account.

Wrapper (`hack/aws_test.go`, stub `tofu` and `tflint` recording argv and environment):
- `plan`: `init` with `-input=false -lockfile=readonly` and the state path in the private
  directory; `plan` with the private `-var-file` and `-out` in the private directory;
  `TF_DATA_DIR` in the private directory; no `TF_LOG` in the environment even when the caller
  set one. Negative, each with exit 2 and no `tofu` call: `AWS_PROFILE` unset or empty;
  `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` or `AWS_SESSION_TOKEN` set; the tfvars missing
  (path and `docs/aws-bootstrap.md` named); the tfvars inside the repository, directly and
  through a symlink.
- `up`: applies the saved plan file and nothing else (no `-var-file`, no `-auto-approve`), then
  removes it. Negative: `DRYDOCK_AWS_APPLY` unset, empty, `1`, `true`, `YES` (exit 2, no `tofu`
  call); consent given but no saved plan (exit 2, message says to run `make aws-plan`); `tofu`
  failing (non-zero, the plan file still removed).
- `down`: `destroy -input=false -auto-approve` with the private `-var-file`. Negative: the same
  consent cases; the tfvars missing.
- `lint` and `test`: `init -backend=false -lockfile=readonly`; no `AWS_*` variable reaches
  `tofu`, even when the caller has `AWS_PROFILE` set; the data directory is under `.cache/`.
- An unknown subcommand and a missing one: exit 2 with usage.
- Make: `make -n aws-plan`, `aws-up`, `aws-down` name the script; `lint-prereqs` fails without
  `tofu`.

Tools: the existing tool, checksum and version tests in `hack/hack_test.go` extended to the two
new tools (install, tampered archive rejected, 36 assets in `--verify-all`, a stale `.bin/tofu`,
a `versions.tf` that disagrees with `OPENTOFU_VERSION`).

By hand, in Hunter's account (section 15); none of these runs in CI:

| # | Item | When | If refuted |
|---|---|---|---|
| VA1 | `make aws-plan` succeeds with the provisioner's policy as written in section 14.6 | first plan | The denied action is named in the error; add it to the policy in `docs/aws-bootstrap.md` and by hand, never by widening a resource to `*` |
| VA2 | `make aws-up` creates exactly the planned resources, the budget action reaches `Standby`, and a second `make aws-plan` shows no changes | first apply | Budgets cannot assume the role: drop the `aws:SourceArn` condition first, then compare with AWS's example policy; an attribute that never settles goes back to the architect |
| VA3 | The `drydock-invoke` profile assumes the invoke role from the login profile, the session lasts an hour, and `make bedrock-live` passes with it (with VB4) | first live check | Trust pattern: read the caller's role ARN from `aws sts get-caller-identity` and correct the pattern in the private tfvars |
| VA4 | The live check's cost shows in the budget `drydock-bedrock` within two days | the day after | Find the service name the charge sits under in Cost Explorer and add it to `budget_services`; then decide NH-B5 |
| VA5 | The stop works: with the cap set below the month's spend the action attaches the stop policy within a day, the gateway's requests are refused, and reversing then resetting the action in the Budgets console restores them | optional drill, costs nothing more | The stop is not a protection; say so in the docs and rely on the other layers |
| VA6 | `make aws-down` removes all six named objects and the budget action, and leaves the account's other resources and settings as they were | at removal | Delete the named leftovers by hand; fix the module |
| VA7 | Without IAM Identity Center: OpenTofu gets credentials from the `credential_process` profile after Hunter has entered his MFA code in his own terminal | first plan on that path | Hunter runs the three targets himself in the terminal where he authenticated |

## 9. Manual live check (Hunter runs it; nothing else does)

1. One-time, in AWS: section 15. Model access for the cheapest Claude model by hand; the invoke
   role, the budget and the stop from `make aws-up`, with only that model named.
2. Private file at `~/.config/drydock/values.yaml`: the region, and all three names mapped to
   that one model's ID.
3. Log in (section 15, step 5), then in a subshell export the `drydock-invoke` credentials (D5) and run
   `make profile INFERENCE_PROFILE=bedrock`.
4. `DRYDOCK_LIVE=bedrock make bedrock-live`. Two requests, 32 output tokens at most. Record VB4
   in `docs/bedrock.md` with the two status codes and the token counts, never an ID or account.
5. Optional, more expensive and unbounded by drydock before M2: `make task TASK="Reply with ok"`.
6. `make profile` to return to the mock.

## 10. Related: MCP-client orchestrators (candidate adapter, not in this change)

Input from the coordinator's research, not verified by the architect: Kiro is not usable as a
backend harness for now (its terms, its credential and its routing do not fit), but it can be a
local orchestrator, like Claude Code.

What exists: kagent serves MCP at `/mcp` on the controller with `list_agents` and `invoke_agent`
(F17), behind the same `trusted-proxy` authentication as A2A. An MCP client therefore reaches
drydock personas the way `hack/task.sh` does: `kubectl port-forward` to the controller on a local
port and a ServiceAccount token from `kubectl create token drydock-orchestrator --audience
kagent-invocation`, sent as a bearer header.

Why it is not a one-line adapter: the token lasts ten minutes and `AGENTS.md` keeps it out of
files, while MCP clients read a static URL and header from a configuration file; the port-forward
needs an owner; and `invoke_agent` goes straight to kagent, past M2's input validation, model
selection, budgets and ledger. `architect decided:` this is the `drydock mcp` stdio server that
M2 section 8.4 already places in M3. It owns the port-forward, mints tokens in memory, and
exposes drydock's own operations rather than kagent's raw tools. A candidate adapter; no M2 scope.

## 11. Amendments to `docs/plans/m2-design.md` (made in this change)

| Place | Change |
|---|---|
| Status line; section 1 | Records this plan as a prerequisite; the pilot's providers are Anthropic, Bedrock and a mock |
| Section 2 | Bedrock leaves the non-goals; self-hosted providers stay |
| Section 4 Q4 sketch | Notes that `modelIds` sits on the provider |
| Section 5.1 | The diagram gains the Bedrock upstream |
| Section 5.3 | The Secret for a bedrock provider has three keys; expiry is the same under either backend |
| Sections 6.1, 6.2, 6.3, 6.4 | The provider block, the validation rules, the rendered model, the allowed types per harness, the private overlay |
| Section 8.5 | The default cap for a bedrock provider; prices for Bedrock-served models are estimates from the embedded table unless overridden |
| Section 11 | Prerequisite 5 (this plan); Bedrock leaves "After the pilot" |
| Section 12 | Contract: `config.Load(path, overlay)` and `config.OverlayPath`; WP1, WP3, WP4, WP6, WP8, WP9, WP11, WP12, WP13 |
| Section 13 | Output-path rows and the by-hand list |
| Section 15 | NH10 amended; the two decisions of 2026-12-06; risks |
| Second amendment: status line; sections 2, 4, 11, 15 | OpenTofu arrives before M3 for one module (BR6); NH2 amended; prerequisite 6; the existing-account decision; NH-B1 to NH-B4 recorded as `Hunter decided` |
| Second amendment: section 8.5 | The default cap for a bedrock provider is 25 USD per calendar month |
| Second amendment: section 12 | WP2 keeps BR6's pins; WP11 keeps `hack/tools.sh` for the lint and infrastructure tools and leaves BR6's files alone |

How the future CLI reads the private file: `config.OverlayPath` returns `$DRYDOCK_VALUES` or
`${XDG_CONFIG_HOME:-$HOME/.config}/drydock/values.yaml` (computed that way on every OS, not from
`os.UserConfigDir()`), and `config.Load` merges it over `drydock.yaml` when it exists. The CLI is
strict where Helm cannot be: the overlay may hold only `providers.<name>.region`, `.modelIds` and
`.baseURL`; any other key is exit code 2; an entry for a provider the config does not declare is
ignored, so the file never changes a stack that does not select that provider. `drydock render`
of a bedrock stack prints the private IDs; the documentation says not to commit its output.

## 12. Open decisions

### needs Hunter

- **NH-B5. Activate the cost allocation tag for the invoke role, account-wide, so the AWS budget
  counts exactly what drydock spent?** Without it the budget filters on service names, which may
  under-count Claude usage (A7; VA4 tells you the day after the first live check). With it the
  budget and the stop count exactly the invoke role's spend, but activating a cost allocation tag
  is a billing setting for the whole account (it changes reports, not resources), it needs two
  more permissions on the provisioner (section 14.6), and it can be switched on only a day or two
  after the first Bedrock call. Recommended: yes, as a second `make aws-up` once the key shows on
  the Cost allocation tags page. If the account belongs to an AWS Organization and is not the
  payer account, this cannot be done from it; say so and the plan stays on service names.

### Hunter decided (recorded)

- 2026-12-06: Bedrock now; the Claude-only pilot holds; M2's NH10 is amended; Hunter's provider
  configuration lives in a private overlay, never in the repository; clean-room.
- 2026-12-06 (relayed by the coordinator): live checks on Hunter's AWS account are approved with
  a hard, small spend (cheapest model, low `max_tokens`, one or two short requests); a tiny
  default dollar cap for a bedrock provider; an AWS Budgets alert documented with placeholders;
  the IAM policy allows only named model ARNs.
- 2026-12-06 (relayed): the AWS side of Bedrock is OpenTofu, easy to add and remove; an agent
  runs the plan and, after Hunter approves the plan output, the apply.
- 2026-12-06 (relayed): Hunter's existing AWS account, not a separate member account, with
  protections in the account around budgets and limited spend.
- 2026-12-06 (relayed), NH-B1: ambient AWS identity for the gateway (EKS Pod Identity or IRSA,
  optional `assumeRole`) is built with the M3 cloud work. The values shape is reserved now (D4).
- 2026-12-06 (relayed), NH-B2: the Converse wire shape lands in the mock in M2 WP3, not in BR3.
  Until then that shape is covered only by a live call (F6, section 8.5).
- 2026-12-06 (relayed), NH-B3: the direct path (D10 b) is not built. It stays the documented
  fallback for VB5.
- 2026-12-06 (relayed), NH-B4: the default cap is 25 USD per calendar month, for drydock's
  default cap on a bedrock provider (M2 section 8.5) and for the AWS budget and its stop
  (`monthly_cap_usd`, overridable in the private tfvars).

### architect decided (reasons with each decision)

D1 gateway path, kagent side unchanged. D2 provider block, `modelIds` on the provider, no
`endpointPreference`. D3 profile plus private file; default path under `~/.config`; only the
bedrock profile reads it; refusal of in-repository paths. D4 standard AWS variables, session
token required, expiry annotation, ambient identity deferred. D5 manual refresh, no refresher. D6
dedicated role, named resources only. D7 no egress policy. D8 `baseURL`. D9 the live check's
fixed bound and the e2e guard. D10 path (a) default. D11 one provider per model name. Pre-wave
before wave 1. Fixtures are synthetic IDs. The mock records hashes and does not verify
signatures. MCP adapter stays `drydock mcp` in M3.

BR6 (section 14.2): A1 fixed `drydock-` names. A2 the invoke identity is a module-made role with
one-hour sessions. A3 the provisioner is hand-made and fenced by a boundary. A4 `jsonencode`,
composed ARNs, explicit tags, no data sources. A5 local state in the private directory. A6
`aws-up` applies only the saved plan. A7 two filter modes, service names by default. A8 the
IAM-policy budget action; an apply never lifts the stop. A9 no application inference profile.
A10 no anomaly monitor. A11 model access by hand. A12 tools through `hack/tools.sh`, the tflint
AWS ruleset, no checkov or trivy. BR6 is its own pull request, serialized with BR2 and merged
before M2 wave 1. M2's WP11 keeps `hack/tools.sh` (section 11).

## 13. Risks

| Risk | Effect | Mitigation |
|---|---|---|
| AWS does not accept SigV4 on `/anthropic/v1/messages` at the runtime endpoint (F10) | The live profile fails though CI is green | VB4 is the first live act and costs two requests; fallback is forcing Converse (F6) |
| VB1 refuted: the gateway treats `baseURL` differently for Bedrock | No mock proof of the path | BR4 runs it first and returns to the architect |
| A user's ID routes to Converse (F6), which nothing tests before WP3 | A streaming or translation fault shows up only live | Stated in the docs and in 8.5; NH-B2 |
| The gateway's embedded catalog tags a Claude model as Mantle-only | Requests go to `bedrock-mantle.<region>.api.aws`, signed as `bedrock-mantle`, needing `bedrock-mantle:CreateInference`; the D6 policy denies them, and F7 leaves no switch | The live check shows the denial; documented as a known limit of `AgentgatewayModel` in 1.8.1 |
| Session credentials expire mid-task | The task fails | One-command refresh; the expiry is logged and annotated; M2 `doctor` warns |
| Explicit credentials travel from the controller to the proxy over xDS | Anyone who can read the proxy's configuration reads the session credentials | Same exposure as the Anthropic key today; short-lived by rule (D4); ambient identity removes it |
| The gateway has no authentication of its own | A pod that could reach it could spend on the AWS account | Unchanged known gap; the ingress NetworkPolicy is the control; the IAM policy and the cap bound the damage |
| No limit on what the gateway pod can reach (D7) | A compromised gateway can send the credentials anywhere | Known gap, stated; credentials are short-lived and narrowly scoped |
| A private value is committed anyway | Account ID or ARN in history | Section 5; gitleaks scans history; the structure makes the mistake hard, not impossible |
| `make task` on the live profile before M2 | Unbounded by drydock | Documented; cheapest-model mapping and the IAM policy (D9); one-hour credentials and the budget stop (section 14.4) |
| The Helm release record and `drydock render` output hold the private IDs | They leave the private file | The cluster is the user's; the docs warn against committing rendered output |
| M2 budgets are enforced at dispatch | A running task can overshoot the cap | AWS-side limits are the hard ones: IAM names the models; one-hour credentials; the budget stop, which lags by up to a day (section 14.4) |
| Bedrock prices differ from the embedded Anthropic list prices | Dollar estimates are off for Bedrock-served models | Marked as estimates; `prices:` overrides; token caps are exact |
| The claude harness through the gateway on Bedrock is unproven (VB5) | Claude Code features that rely on dropped tools or refused betas fail | By hand in M2 WP12; fallback D10 (b) |
| agentgateway 1.8.1's Bedrock code is new and alpha | A version bump changes routing (native versus Converse) | Pinned; the mock e2e fails on a path change |
| The AWS budget filters on a service name that Claude usage is not billed under (A7) | The alerts and the stop read low or never fire | VA4 the day after the first live check; one more name in the private tfvars; the tag mode (NH-B5); rows 1 to 4 of section 14.4 do not depend on it |
| Billing data lags by up to a day (F19, F21) | The stop arrives after the money is spent | Stated in section 14.4 and in the docs; named models, one-hour credentials and drydock's cap are the fast layers |
| The provisioner's policy was written, not exercised | `make aws-plan` or `aws-up` stops on an access error | VA1 and VA2; the error names the action; the fix is one line by hand, never a wider resource |
| The first apply fails halfway (IAM propagation, a Budgets role check) | Some `drydock-*` objects exist, others do not | The state records what exists; plan and apply again; names are fixed, so nothing is duplicated |
| The local state file is lost (A5) | OpenTofu no longer knows the objects | They are findable by name; delete by hand or import; documented |
| An agent sees the account ID, ARNs and the alert email in plan output | Private values in an agent session | Inherent in "the agent runs the plan"; they do not reach the repository (section 5); Hunter can run the three targets himself |
| The provisioner can create another `drydock-*` role that invokes any Bedrock model (section 14.6) | Spend outside the stop | Only the module uses the provisioner; a static test fails on a new resource; the boundary still forbids everything but invoking |
| `lint` and `test` download the AWS provider (large) on every CI run | Slower jobs, more runner disk | Verified by the lock file; cached locally under `.cache/`; if CI time suffers, cache that directory keyed on the lock file |
| Two infrastructure tools are pinned at once (`terraform` for kind, `tofu` for AWS) | Confusion over which runs what | Each is called only by its own Make lines; `terraform/kind` leaves in M2 |
| A cost allocation tag is activated for the whole account (NH-B5) | A new tag column in the account's cost reports | Opt-in; reports only; `make aws-down` deactivates it |
| Budget actions beyond AWS's free allowance are charged per day | A small recurring charge | One action; AWS's pricing page was not read; noted in the docs for Hunter to check |

## 14. The AWS side as OpenTofu (BR6)

`Hunter decided (2026-12-06, relayed by the coordinator):` the AWS side of Bedrock is OpenTofu,
easy to add and remove. It goes into Hunter's existing AWS account (his own local development,
billing already set up), not a separate member account, with protections around budgets and
limited spend. An agent runs the plan and, after Hunter approves the plan output, the apply.

Nothing in this section was run against AWS. Resource and argument names come from the provider's
pages at v6.75.0 (F23); IAM action names come from general knowledge of the services and are
proved or corrected by VA1 and VA2.

### 14.1 What the module creates, and nothing else

`infra/aws/bedrock/`: one root module, no child module, no data source.

| Resource type | Name | What it is for |
|---|---|---|
| `aws_iam_role` | `drydock-bedrock-invoke` | The role whose session credentials go into the `bedrock-credentials` Secret (D4, D5). Trust: this account, narrowed by `aws:PrincipalArn` to `invoke_trusted_principals`. `max_session_duration` 3600. Permissions boundary `DrydockBoundary`. `force_detach_policies = true` |
| `aws_iam_policy` | `drydock-bedrock-invoke` | D6, rendered from `model_arns` and `inference_profile_arns` |
| `aws_iam_role_policy_attachment` | invoke policy on invoke role | the only attachment the module makes on that role |
| `aws_iam_policy` | `drydock-bedrock-stop` | Deny `bedrock:InvokeModel*` on `*`. The module attaches it to nothing; the budget action does |
| `aws_iam_role` | `drydock-budget-action` | Assumed by `budgets.amazonaws.com` only, with `aws:SourceAccount` and `aws:SourceArn` (the budget ARN and its action ARNs) conditions. Same boundary |
| `aws_iam_policy`, `aws_iam_role_policy_attachment` | `drydock-budget-action` | `iam:AttachRolePolicy` and `iam:DetachRolePolicy` on the invoke role, only for the stop policy (`iam:PolicyARN`) |
| `aws_budgets_budget` | `drydock-bedrock` | Monthly cost budget of `monthly_cap_usd` (25 by default, `Hunter decided`), email alerts at 50, 80 and 100 percent actual and 100 percent forecast |
| `aws_budgets_budget_action` | on that budget | At 100 percent actual, automatically, `APPLY_IAM_POLICY`: attach the stop policy to the invoke role |
| `aws_ce_cost_allocation_tag` | the key in `cost_tag_key` | Only when that variable is set (A7, NH-B5). The one account-wide setting the module can touch |

Every object is named `drydock-*` and tagged `drydock=true`. The provider block sets
`allowed_account_ids = [var.aws_account_id]`, so a login to the wrong account fails before any
change. There is no IAM user, no access key, no secret in the state, and nothing from the
non-goals of section 2.

| Variable | Rule | Used for |
|---|---|---|
| `aws_account_id` | 12 digits | the provider's allowed account; the ARNs the module composes |
| `region` | `^[a-z0-9-]+$` | the provider's Region (IAM and Budgets are global) |
| `model_arns` | at least one; each a foundation-model ARN; no `*` | the invoke policy. One per Region the profile routes to (F11) |
| `inference_profile_arns` | default empty; each an inference-profile ARN in this account; no `*` | the invoke policy and its condition (D6) |
| `invoke_trusted_principals` | at least one; each a role ARN or role ARN pattern in this account, never a user, with no wildcard in the path and at least 8 literal characters of the role name before any wildcard (an exact name may be shorter) | who may assume the invoke role |
| `budget_email` | one `@`, no whitespace | alerts and the action's notice |
| `monthly_cap_usd` | greater than zero, at most one decimal place; default 25 | the budget (`limit_amount` is formatted `%.1f`), and so the stop |
| `budget_services` | required, no default; at least one non-empty name; list both `Amazon Bedrock` and the model's Marketplace edition name | the budget's filter while `cost_tag_key` is unset (A7) |
| `cost_tag_key` | default unset; when set, `drydock` or `iamPrincipal/drydock` (a tag key of the invoke role) | set to switch the budget to an exact tag filter (A7) |

Outputs: `invoke_role_arn`, `budget_name`.

### 14.2 Decisions

A1. **One existing account, so names are the fence.** `Hunter decided:` the existing account.
`architect decided:` every module object has a fixed `drydock-` name, so two applies cannot make
two sets, a leftover is findable by name, and the provisioner's policy can be written against
`drydock-*` ARNs with no wildcard over IAM (section 14.6).

A2. **The invoke identity is an IAM role the module creates.** `architect decided:` the stop
works by attaching a policy to the identity that invokes, and a budget action can do that to a
role in the account; a role that IAM Identity Center manages is not ours to attach to
(Plausible). A plain role also works the same whether or not Identity Center is enabled. The
user reaches it by assuming it from the login profile, which is role chaining, and AWS caps a
chained session at one hour (Plausible, VA3). That cap is kept on purpose: credentials left in a
cluster stop working within the hour.

A3. **The provisioner is made by hand, once, and is fenced.** The identity that runs OpenTofu
cannot be created by the module it runs. Hunter creates it (section 15) with the policy of
section 14.6, which lets it: manage roles and policies named `drydock-*`; create a role only
with the boundary `DrydockBoundary`; attach only `drydock-*` policies; manage budgets named
`drydock-*`; read Bedrock's model lists; assume the invoke role. `architect decided:` the
boundary is what stops escalation. The provisioner can write any `drydock-*` policy and attach
it to a `drydock-*` role, but a role's effective permissions cannot exceed its boundary, and the
boundary allows only invoking Bedrock models and the stop's attach and detach. The boundary and
the provisioner's own role and policy are named so that `drydock-*` does not match them
(`DrydockBoundary`, `DrydockProvisioner`), and an explicit Deny covers them and the role
`drydock-provisioner` anyway. The provisioner has no Marketplace and no model-access permission
(A11).

A4. **Documents are built with `jsonencode`, ARNs are composed from names, tags are explicit.**
`architect decided:` with a mocked provider, a data source such as `aws_iam_policy_document` or
`aws_caller_identity` returns invented values, and an attribute such as a policy's ARN is unknown
at plan time. Building each policy with `jsonencode`, composing ARNs from `aws_account_id` and
the fixed names, and writing `tags = local.tags` on each resource (not provider `default_tags`)
makes every property in section 8.6 assertable offline. The invoke role declares
`depends_on` the stop policy so that a destroy removes the role, with its attachments, before
the policy.

A5. **State is a local file in the private directory.** `architect decided:` one user, one
laptop, and no secret in the state (it holds the account ID, ARNs and the email, which is why it
is private). An S3 backend would be one more resource to create, protect and remove, against the
"easy to add and remove" requirement. If the file is lost the objects are still findable by
their fixed names, and a second apply fails loudly on the first name that already exists.
`hack/aws.sh` passes the state path with `-backend-config` to a `backend "local" {}` block and
sets `TF_DATA_DIR` beside it, so the repository's working tree gets no state, no plan and no
record of the private path.

A6. **`make aws-up` applies the saved plan and only that.** `architect decided:` `make aws-plan`
writes `plan.tfplan` in the private directory and prints it; `make aws-up` applies that file. What
Hunter approved is what is applied, OpenTofu itself refuses a plan that is stale against the
state, and there is no path that plans and applies in one step. `make aws-down` is `destroy
-auto-approve` behind the same consent variable: its effect is fixed by the state, and OpenTofu
prints what it removes.

A7. **The budget's filter has two modes, and the default may under-count.**
- `cost_tag_key` unset (the default): the budget filters on the service names in
  `budget_services`. Whether Claude usage on Bedrock is billed under the service name "Amazon
  Bedrock" or under per-model AWS Marketplace names was not verified. If it is the latter the
  budget reads low, and the alerts and the stop with it. VA4 settles it the day after the first
  live check; the fix is one more name in the private tfvars.
- `cost_tag_key` set: the module activates that cost allocation tag and the budget filters on
  it with value `true`. The invoke role carries `drydock=true`, and Bedrock attributes every
  request to the calling principal and its tags (F21), so the budget counts what that role
  spent and nothing else in the account. This is the exact mode, and it cannot be the first
  apply: the key appears for activation only after the role's first Bedrock call, up to a day
  later, and activation takes up to another day. Activating a cost allocation tag is an
  account-wide billing setting (it changes reports, not resources), and inside an AWS
  Organization only the payer account can do it. That is why it is opt-in (NH-B5). `make
  aws-down` deactivates it (Plausible, VA6).

A8. **The stop is the IAM-policy budget action.** `architect decided:` AWS's purpose-built
Bedrock block needs an Organization's management account and never blocks that account or a
standalone one (F20). The IAM-policy action works in any account. The attachment the action
makes is deliberately outside the module's state: an apply never detaches the stop policy, so
an agent's `make aws-up` cannot lift a spend stop as a side effect. Reset is Hunter's act: raise
`monthly_cap_usd` if the cap was the cause (`make aws-plan`, approve, `make aws-up`), then in
the Budgets console reverse the action on `drydock-bedrock` and reset it so it is armed again
for the rest of the month (F19). The coordinator's note offered "`make aws-up` after raising the
cap" as a reset by itself; this design does not do that, for the reason above.

A9. **No application inference profile.** `architect decided:` it would tag cost exactly, but
its ARN does not contain `anthropic.claude`, so the gateway would use Converse (F6), which
nothing tests before M2 WP3 (`Hunter decided`, NH-B2). The principal tag of A7 gives the same
exactness with no change to the request path.

A10. **No Cost Anomaly Detection monitor.** `architect decided:` an account gets one "AWS
services" monitor (F22), which an existing account may already have, in which case the apply
would fail; a monitor scoped to the tag needs a management account; and with a cap this small
the budget's 50 percent alert fires from the same daily billing data before an anomaly model
has a baseline. If the account has no such monitor, turning on the default one in the console
is free and unrelated to drydock.

A11. **Model access is a manual step.** It can be done by API (F18). `architect decided:` it is
done once, by Hunter, in the console: the first invocation accepts the model's licence, which
is his act; it needs Marketplace permissions that neither drydock identity should hold; and
`make aws-down` could not undo it.

A12. **Tools and lint.** `tofu` and the tflint AWS ruleset are installed by `hack/tools.sh`
from pinned versions with checksums in `install/checksums.txt`, like every other tool (F25).
The ruleset is a single binary named `tflint-ruleset-aws` in `.bin/`, found through
`TFLINT_PLUGIN_DIR`, so `tflint --init` and its separate download path are not used
(Plausible: that tflint 0.66.0 loads it this way; if it does not, the ruleset is dropped and the
handoff says so, since the tag rule is also a Go test). The module's `.tflint.hcl` enables the
`terraform` preset, the `aws` plugin and `aws_resource_missing_tags` for `drydock`. `make lint`
runs `tofu fmt -check`, `init -backend=false -lockfile=readonly`, `validate` and `tflint`;
`make test` runs the mocked `tofu test`. Both run with every `AWS_*` variable removed, so a
test file that forgot its mock fails for want of credentials instead of reaching an account.
`architect decided:` no checkov and no trivy. Each is another pinned tool on three platforms
for about ten resources, and the properties that matter here (named ARNs only, no wildcard, the
boundary, the stop) are asserted directly by the tests of section 8.6. `terraform` stays the
tool for `terraform/kind` until M2 removes that module; for a while the repository pins both.

### 14.3 The wrapper and the Make targets

`hack/aws.sh plan|up|down|lint|test`. For `plan`, `up` and `down`, in this order and before any
`tofu` call:

1. `up` requires `DRYDOCK_AWS_APPLY` set to the sha256 of the saved plan, which `plan` prints; any
   other value, including `yes`, exits 2. `down` requires `DRYDOCK_AWS_APPLY=destroy`, exactly.
2. `AWS_PROFILE` must be set. Every `AWS_*` variable that selects credentials, a role, a credentials
   source or an endpoint (`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`,
   `AWS_ROLE_ARN`, `AWS_CONFIG_FILE`, `AWS_ENDPOINT_URL*` and the others listed in
   `docs/aws-bootstrap.md`) must not be set: it exits 2 naming the variable, never its value.
3. `HOME` must be the home directory the password database has for the current user; otherwise it
   exits 2 naming both paths. The AWS config files are read from it.
4. The private directory is `${XDG_CONFIG_HOME:-<home>/.config}/drydock`. The parent must be an
   absolute path, or the wrapper and `tofu -chdir` would read it relative to different
   directories. The directory is resolved physically (symlinks followed) and every path handed to
   `tofu` is that absolute, resolved path. `aws.tfvars` must exist there, and neither it nor the
   directory may resolve to a path inside the repository. `aws/` is created with mode 700.

`tofu` is never run in the repository's module directory, because it loads every `*.auto.tfvars`
and `terraform.tfvars` in its directory and those are gitignored. The wrapper copies the module
as git tracks it at HEAD into a fresh directory under `<private>/aws/` and runs
`tofu -chdir` there, so the plan is of the committed code and the lock file is the tracked one.
Each file is its blob (`git cat-file blob`, with no attributes file, hooks or filesystem monitor
from configuration), checked again with `git hash-object --no-filters`, so no smudge, ident,
export-subst or eol conversion can alter it. The wrapper refuses, before any `tofu` call, a module
with uncommitted changes or with any untracked or ignored file other than `.terraform/`, any entry
that is not a plain file (mode 100644), a tracked variable file that `tofu` would load by itself,
and a copy that differs from its blob. The copy is removed on every exit path. The wrapper also
removes the previous saved plan before it starts a `plan`, so a refusal leaves none.

`tofu` runs under `env -i` with this environment and no other: `PATH` (the system directories,
as below, never `.bin`), `HOME` (from the password database; the only child that gets it, because the
profile's config and its SSO cache are under it: every other child of the wrapper, `git`, `curl`,
`unzip` and `mktemp` included, runs with `HOME` set to a fresh empty directory, and no `AWS_*`
variable is in their environment), `AWS_PROFILE`, `AWS_REGION` when set,
`TF_DATA_DIR=<private>/aws/.terraform`, `TF_CLI_CONFIG_FILE=/dev/null` (an empty CLI config, so a
`~/.tofurc` cannot swap the provider), `TF_IN_AUTOMATION=1`, `TF_INPUT=0`,
`TF_WORKSPACE=default`, `AWS_SHARED_CREDENTIALS_FILE=/dev/null`, `LANG=C`, `LC_ALL=C`, and `TMPDIR`
when it is set and absolute; `PATH` there is `/usr/bin:/bin:/usr/sbin:/sbin`, which the wrapper
itself uses (the shebang is `#!/bin/bash -p`, so `BASH_ENV` and imported functions are ignored, and
`clean_env` re-executes the script once under `env -i` keeping only `AWS_*`, `HOME`, `XDG_CONFIG_HOME`
and `DRYDOCK_AWS_APPLY`, so `CDPATH`, `DEVELOPER_DIR`, `SDKROOT` and the rest never reach it) and never `.bin`.
With an empty CLI config tofu still searches the implied local mirror directories under the real
`HOME` (`~/.terraform.d/plugins`, the XDG data directory, `~/Library/Application Support/io.terraform/plugins`);
a provider planted there is found and then rejected, because `init -lockfile=readonly` checks it against
the hashes of the tracked `.terraform.lock.hcl` (`TestOpenTofuRejectsAProviderPlantedInAnImpliedMirror`).
The scripts that hand a secret to kubectl or helm (`put-secret.sh`, `put-aws-secret.sh`, `profile.sh`,
`task.sh`, `bedrock-live.sh`, `subscription-image.sh`, `orchestrator.sh`) do the same with the variables they document,
withhold a secret from every child before they start any process (it goes on stdin only), run every child
with `HOME` set to a fresh empty directory (so no `~/.gitconfig`, `~/.curlrc`, `~/.kube/kuberc` or
`~/.docker/config.json` steers one), point docker and kind at a socket from a fixed list (`DOCKER_HOST`),
and use a kubeconfig from the verified `kind get kubeconfig` that
names only `https://127.0.0.1:PORT`. The tofu is not `.bin/tofu`: it is extracted from the release
archive, cached in `<private>/cache/`, whose sha256 is checked on every run against
`install/checksums.txt` as tracked at HEAD (downloaded with `/usr/bin/curl` when missing, refused on a
mismatch). A stale workspace selection in the data directory is removed before `init`. `lint` and
`test` are the pre-commit gates: they use the same verified tofu on a copy of the module as it is in
the working tree (tracked and untracked files that git does not ignore, modified or not; plan, up and
down keep the blob-exact copy of HEAD and refuse a dirty module), with an empty temporary `HOME` and
`AWS_CONFIG_FILE` and `AWS_SHARED_CREDENTIALS_FILE` at `/dev/null`, so no account is reachable
whatever the module or a test file contains. The named profile's own settings in `~/.aws/config` (`credential_process`,
`endpoint_url`) are trusted as they are. `OTEL_*`, `GODEBUG`, proxies, `SSL_*` and every other
`AWS_*`, `TF_*` and `TOFU_*` variable never reach it.

Then `tofu -chdir=<copy> init -input=false -lockfile=readonly
-backend-config=path=<private>/aws/terraform.tfstate`, and:
- `plan`: `plan -input=false -var-file=<private>/aws.tfvars -out=<private>/aws/plan.tfplan`; it
  prints the plan's sha256.
- `up`: after `init` the saved plan is copied to a fresh temporary file in `<private>/aws/`, the
  copy's sha256 is checked against `DRYDOCK_AWS_APPLY`, and `apply -input=false <copy>` runs. The
  copy and the saved plan are removed afterwards, whether or not the apply succeeded.
- `down`: `destroy -input=false -auto-approve -var-file=<private>/aws.tfvars`.

`lint` and `test` need none of that: no profile and no private directory. They run the verified tofu
on a copy of the module as it is in the working tree (`copy_working_module`: tracked and untracked
files that git does not ignore, modified or not, so uncommitted edits are gated) with `-backend=false`, a
data directory under `.cache/`, an empty temporary `HOME` and an `env -i` allow-list without any
`AWS_*` variable.

What an agent sees: the plan and apply output, which contains the account ID, role ARNs and the
alert email. That goes into the agent's session, not into the repository. The agent never opens
`~/.aws`, the SSO cache or the private tfvars; the `tofu` process reads the profile and the
cached login through the AWS SDK, which is how `AWS_PROFILE` works.

### 14.4 Spend protections, and how fast each one acts

| # | Protection | Acts | Limits |
|---|---|---|---|
| 1 | The live check is two requests and 32 output tokens, fixed in the script (D9) | at once | only `make bedrock-live` |
| 2 | The invoke role may call only the models named in the private tfvars; for the first checks, only the cheapest | at once | which model, not how much |
| 3 | Invoke credentials last one hour (A2) | within the hour | a cluster left alone; not a busy hour |
| 4 | drydock's own cap for a bedrock provider, 25 USD a month by default (M2, enforced at dispatch) | at the next dispatch; does not exist before M2 | drydock's tasks; a running task can overshoot |
| 5 | Budget alerts at 50, 80 and 100 percent actual and 100 percent forecast | after AWS's billing data updates: at least daily, and Bedrock cost can take up to 24 hours (F19, F21). The forecast alert stays silent for about the first five weeks | tells, does not stop |
| 6 | The budget action attaches the stop policy at 100 percent actual | the same delay as 5: hours to a day after the money is spent | every call by the invoke role until Hunter resets it (A8) |

Stated plainly: nothing on the AWS side is a meter. Between the spend and the stop there can be
up to a day, and what can be spent in that day is bounded only by rows 2 to 4 and by the
account's Bedrock rate quotas, which this plan did not read. Row 6 is a backstop against a
mistake that runs for days, not against one that runs for an hour. Until VA4 and NH-B5 are
settled, rows 5 and 6 may also under-count (A7).

### 14.5 Removal

`make aws-down` destroys what the state lists: the two roles, the three policies, the budget
with its action, and the cost allocation tag's activation if the module made it. It changes no
other account setting, and it does not touch what was made by hand. Left behind, to remove by
hand if wanted: the provisioner (permission set or role and policy), `DrydockBoundary`, the two
CLI profiles, and the account's access to the model (the Marketplace subscription and the
accepted licence).

### 14.6 The two hand-made policies

Both go into `docs/aws-bootstrap.md` exactly like this, with placeholders. Written from general
knowledge of IAM, not exercised (VA1, VA2).

The provisioner (`DrydockProvisioner`):

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Sid": "RolesRead", "Effect": "Allow",
     "Action": ["iam:GetRole", "iam:ListRolePolicies", "iam:ListAttachedRolePolicies",
                "iam:ListInstanceProfilesForRole", "iam:ListRoleTags"],
     "Resource": "arn:aws:iam::<account-id>:role/drydock-*"},
    {"Sid": "RolesCreateOnlyBounded", "Effect": "Allow",
     "Action": ["iam:CreateRole", "iam:PutRolePermissionsBoundary"],
     "Resource": "arn:aws:iam::<account-id>:role/drydock-*",
     "Condition": {"ArnEquals": {"iam:PermissionsBoundary":
       "arn:aws:iam::<account-id>:policy/DrydockBoundary"}}},
    {"Sid": "RolesChange", "Effect": "Allow",
     "Action": ["iam:DeleteRole", "iam:UpdateRole", "iam:UpdateAssumeRolePolicy",
                "iam:TagRole", "iam:UntagRole"],
     "Resource": "arn:aws:iam::<account-id>:role/drydock-*"},
    {"Sid": "RolesAttachOnlyDrydockPolicies", "Effect": "Allow",
     "Action": ["iam:AttachRolePolicy", "iam:DetachRolePolicy"],
     "Resource": "arn:aws:iam::<account-id>:role/drydock-*",
     "Condition": {"ArnLike": {"iam:PolicyARN": "arn:aws:iam::<account-id>:policy/drydock-*"}}},
    {"Sid": "Policies", "Effect": "Allow",
     "Action": ["iam:CreatePolicy", "iam:GetPolicy", "iam:GetPolicyVersion",
                "iam:ListPolicyVersions", "iam:CreatePolicyVersion", "iam:DeletePolicyVersion",
                "iam:DeletePolicy", "iam:TagPolicy", "iam:UntagPolicy", "iam:ListPolicyTags"],
     "Resource": "arn:aws:iam::<account-id>:policy/drydock-*"},
    {"Sid": "PassOnlyTheBudgetRoleToBudgets", "Effect": "Allow", "Action": "iam:PassRole",
     "Resource": "arn:aws:iam::<account-id>:role/drydock-budget-action",
     "Condition": {"StringEquals": {"iam:PassedToService": "budgets.amazonaws.com"}}},
    {"Sid": "Budgets", "Effect": "Allow",
     "Action": ["budgets:ViewBudget", "budgets:ModifyBudget", "budgets:CreateBudgetAction",
                "budgets:DescribeBudgetAction", "budgets:UpdateBudgetAction",
                "budgets:DeleteBudgetAction",
                "budgets:TagResource", "budgets:UntagResource", "budgets:ListTagsForResource"],
     "Resource": ["arn:aws:budgets::<account-id>:budget/drydock-*",
                  "arn:aws:budgets::<account-id>:budget/drydock-*/action/*"]},
    {"Sid": "BedrockRead", "Effect": "Allow",
     "Action": ["bedrock:ListFoundationModels", "bedrock:GetFoundationModel",
                "bedrock:ListInferenceProfiles", "bedrock:GetInferenceProfile",
                "bedrock:GetFoundationModelAvailability"],
     "Resource": "*"},
    {"Sid": "AssumeInvoke", "Effect": "Allow", "Action": "sts:AssumeRole",
     "Resource": "arn:aws:iam::<account-id>:role/drydock-bedrock-invoke"},
    {"Sid": "NeverItselfOrTheBoundary", "Effect": "Deny", "Action": "iam:*",
     "Resource": ["arn:aws:iam::<account-id>:role/drydock-provisioner",
                  "arn:aws:iam::<account-id>:policy/DrydockProvisioner",
                  "arn:aws:iam::<account-id>:policy/DrydockBoundary"]}
  ]
}
```

Only with `cost_tag_key` (NH-B5), one more statement, which has no resource-level scope because
the setting is account-wide: `ce:ListCostAllocationTags` and `ce:UpdateCostAllocationTagsStatus`
on `*`.

The boundary (`DrydockBoundary`):

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Sid": "InvokeModels", "Effect": "Allow",
     "Action": ["bedrock:InvokeModel", "bedrock:InvokeModelWithResponseStream"],
     "Resource": "*"},
    {"Sid": "TheStop", "Effect": "Allow",
     "Action": ["iam:AttachRolePolicy", "iam:DetachRolePolicy"],
     "Resource": "arn:aws:iam::<account-id>:role/drydock-bedrock-invoke",
     "Condition": {"ArnEquals": {"iam:PolicyARN":
       "arn:aws:iam::<account-id>:policy/drydock-bedrock-stop"}}}
  ]
}
```

What the fence leaves open, stated plainly: the provisioner could create a second `drydock-*`
role that invokes any Bedrock model (the boundary's first statement) and that the stop does not
cover. The boundary names no model because it is written once by hand and the models change;
the module never creates such a role, and the static test of section 8.6 fails if it starts to.

## 15. Bootstrap (Hunter, once) and who runs what

BR6 turns this into `docs/aws-bootstrap.md`. Steps 1 to 5 and 7 are Hunter's, in the console or
his own terminal. An agent runs step 6 only. Nothing here creates an IAM user or an access key
for drydock.

1. **Model access, in the Bedrock console, with your existing administrator identity.** Open
   the cheapest Claude model in the model catalog and send one prompt from the playground. If
   the console shows the Anthropic first-time-use form, submit it (a short description and a
   URL; required once per account for Anthropic models earlier than Claude Opus 4.7). The first
   prompt subscribes the account through AWS Marketplace and accepts the model's licence; it
   needs Marketplace permissions and a valid payment method, and can take up to 15 minutes
   (F18). This is the only step that is manual by decision and not by necessity (A11).
2. **The boundary.** IAM, Policies, Create: name `DrydockBoundary`, the JSON of section 14.6
   with your account ID.
3. **The provisioner**, one of:
   - IAM Identity Center is enabled: a permission set `DrydockProvisioner` with the provisioner
     JSON of section 14.6 as its inline policy, assigned to your user for this account. Then
     `aws configure sso --profile drydock`.
   - It is not: a customer managed policy `DrydockProvisioner` (the same JSON) and a role
     `drydock-provisioner` that carries it, whose trust policy allows your existing identity to
     assume it only with MFA (`"Bool": {"aws:MultiFactorAuthPresent": "true"}`). Then two
     profiles in `~/.aws/config`: `drydock-mfa` with `role_arn`, `source_profile` (your existing
     profile) and `mfa_serial`; and `drydock` with `credential_process = aws configure
     export-credentials --profile drydock-mfa --format process`. The second exists because
     OpenTofu cannot ask for an MFA code (Plausible, VA7).
4. **The private inputs.** Copy `infra/aws/bedrock/aws.tfvars.example` to
   `~/.config/drydock/aws.tfvars`, mode 600, and fill in: the account ID, the Region, the ARN of
   the one cheapest model (and the inference profile, if the model needs one), the role that may
   assume the invoke role (the provisioner's own role ARN pattern is enough), the alert email.
   `monthly_cap_usd` is 25 unless you write another number.
5. **Log in, in your own terminal.** `aws sso login --profile drydock`; or, on the role path,
   `aws sts get-caller-identity --profile drydock-mfa`, which asks for the MFA code and caches
   the session.
6. **The agent, and only these.** `AWS_PROFILE=drydock make aws-plan`, and it shows you the
   output. After you approve that output yourself: `AWS_PROFILE=drydock DRYDOCK_AWS_APPLY=<the
   sha256 of the plan, as `make aws-plan` printed it> make aws-up`. The agent runs no `aws` command, opens neither `~/.aws` nor the SSO cache nor
   the tfvars, and writes no account ID into the repository. `make aws-down` is run only when
   you ask for removal.
7. **Use it.** Add a profile `drydock-invoke` with `role_arn` set to the `invoke_role_arn`
   output and `source_profile = drydock`. Then section 9: the private values file, the
   credentials (D5, hourly), the bedrock profile, `make bedrock-live`.

The day after the first live check: look at the budget `drydock-bedrock` in the Billing console
(VA4), decide NH-B5, and optionally run the stop drill (VA5).

To remove: `AWS_PROFILE=drydock DRYDOCK_AWS_APPLY=destroy make aws-down`, then by hand whatever of
section 14.5's list you no longer want.
