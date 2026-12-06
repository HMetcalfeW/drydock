# AWS bootstrap for Bedrock

The AWS side of drydock's Bedrock provider is one OpenTofu module, `infra/aws/bedrock`, applied to
your own AWS account. It creates two IAM roles, three IAM policies and one monthly budget with a
stop action, and nothing else. It never creates an IAM user or an access key.

Everything below uses placeholders: `<account-id>` is your 12-digit account. Your real account ID,
the ARNs and your email stay in `${XDG_CONFIG_HOME:-$HOME/.config}/drydock/aws.tfvars`, outside the
repository. `hack/aws.sh` refuses a tfvars path inside the repository, directly or through a
symlink, and the state, the saved plan and OpenTofu's data directory live in the same private
directory.

Nothing in this document was run against AWS by its author. The two hand-made policies and the
module's resource arguments come from AWS and provider documentation; the first `make aws-plan` and
`make aws-up` are what prove them (a denied action is named in the error: add it to the policy
below, by hand, never by widening a resource to `*`).

## What the module creates

| Object | Name | Purpose |
|---|---|---|
| IAM role | `drydock-bedrock-invoke` | Its session credentials go into the Bedrock credentials Secret. Trust is this account, narrowed by `aws:PrincipalArn` to the principals you list. Sessions last at most one hour. Permissions boundary `DrydockBoundary`. |
| IAM policy | `drydock-bedrock-invoke` | Allows `bedrock:InvokeModel` and `bedrock:InvokeModelWithResponseStream` on exactly the model ARNs (and inference profiles) you list. No wildcard. |
| IAM policy | `drydock-bedrock-stop` | Denies `bedrock:InvokeModel*` on every resource. The module attaches it to nothing. |
| IAM role | `drydock-budget-action` | Assumed by AWS Budgets only. Same boundary. |
| IAM policy | `drydock-budget-action` | Lets that role attach and detach the stop policy, and only that policy, on the invoke role. |
| Budget | `drydock-bedrock` | Monthly, 25 USD unless you set `monthly_cap_usd`. Email alerts at 50, 80 and 100 percent of actual spend and 100 percent of forecast spend. |
| Budget action | on `drydock-bedrock` | At 100 percent of actual spend, automatically attaches the stop policy to the invoke role. |
| Cost allocation tag | your `cost_tag_key` | Only when you set that variable. It is an account-wide billing setting. |

Every object is named `drydock-*` (so a leftover is findable by name) and tagged `drydock=true`. The
provider is configured with `allowed_account_ids`, so logging in to the wrong account fails before
any change.

## Spend protections, and how fast each acts

| # | Protection | Acts | Limits |
|---|---|---|---|
| 1 | The live check is two requests and 32 output tokens, fixed in its script | at once | only the live check |
| 2 | The invoke role may call only the models named in your tfvars; for the first checks, only the cheapest | at once | which model, not how much |
| 3 | Invoke credentials last one hour | within the hour | a cluster left alone; not a busy hour |
| 4 | drydock's own cap for a Bedrock provider, 25 USD a month by default | at the next dispatch; not available until the CLI that enforces it exists | drydock's tasks; a running task can overshoot |
| 5 | Budget alerts at 50, 80 and 100 percent actual and 100 percent forecast | after AWS's billing data updates: at least daily, and Bedrock cost can take up to 24 hours. The forecast alert stays silent for about the first five weeks | tells, does not stop |
| 6 | The budget action attaches the stop policy at 100 percent actual | the same delay as 5: hours to a day after the money is spent | every call by the invoke role until you reset it |

Nothing on the AWS side is a meter. Between the spend and the stop there can be up to a day, and
what can be spent in that day is bounded only by rows 2 to 4 and by the account's Bedrock rate
quotas, which this document does not cover. Row 6 is a backstop against a mistake that runs for
days, not against one that runs for an hour.

The budget filters on service names (`budget_services`, default `Amazon Bedrock`). If Claude usage
on Bedrock is billed under another service name, for example per-model AWS Marketplace names, the
budget reads low, and the alerts and the stop with it. Look at the budget in the Billing console the
day after the first live check; if the spend sits under another name, add that name to
`budget_services`. The exact alternative is `cost_tag_key`, which filters the budget on the tag the
invoke role carries; it needs the tag to be activated, which can take up to two days and changes the
account's cost reports.

## Bootstrap (you, once)

Steps 1 to 5 and 7 are yours, in the console or your own terminal. An agent may run step 6 only.

1. **Model access, in the Bedrock console, with your existing administrator identity.** Open the
   cheapest Claude model in the model catalog and send one prompt from the playground. If the
   console shows the Anthropic first-time-use form, submit it (a short description and a URL;
   required once per account for some Anthropic models). The first prompt subscribes the account
   through AWS Marketplace and accepts the model's licence; it needs Marketplace permissions and a
   valid payment method, and can take up to 15 minutes. This step is manual on purpose: the licence
   acceptance is yours, neither drydock identity should hold Marketplace permissions, and
   `make aws-down` could not undo it.
2. **The boundary.** IAM, Policies, Create: name `DrydockBoundary`, the JSON below with your account
   ID.
3. **The provisioner**, one of:
   - IAM Identity Center is enabled: a permission set `DrydockProvisioner` with the provisioner JSON
     below as its inline policy, assigned to your user for this account. Then
     `aws configure sso --profile drydock`.
   - It is not: a customer managed policy `DrydockProvisioner` (the same JSON) and a role
     `drydock-provisioner` that carries it, whose trust policy allows your existing identity to
     assume it only with MFA (`"Bool": {"aws:MultiFactorAuthPresent": "true"}`). Then two profiles in
     `~/.aws/config`: `drydock-mfa` with `role_arn`, `source_profile` (your existing profile) and
     `mfa_serial`; and `drydock` with
     `credential_process = aws configure export-credentials --profile drydock-mfa --format process`.
     The second exists because OpenTofu cannot ask for an MFA code.
4. **The private inputs.** Copy `infra/aws/bedrock/aws.tfvars.example` to
   `~/.config/drydock/aws.tfvars`, mode 600, and fill in: the account ID, the Region, the ARN of the
   one cheapest model (and the inference profile, if the model needs one; one model ARN per Region
   the profile routes to), the role that may assume the invoke role (the provisioner's own role ARN
   pattern is enough), the alert email. `monthly_cap_usd` is 25 unless you write another number.
   The module refuses a `*` in a model or profile ARN, a trusted principal whose name starts with
   `*`, a user ARN, and any principal or profile of another account.
5. **Log in, in your own terminal.** `aws sso login --profile drydock`; or, on the role path,
   `aws sts get-caller-identity --profile drydock-mfa`, which asks for the MFA code and caches the
   session.
6. **The agent, and only these.**
   ```sh
   AWS_PROFILE=drydock make aws-plan
   ```
   It saves a plan and shows it to you. After you have approved that output yourself:
   ```sh
   AWS_PROFILE=drydock DRYDOCK_AWS_APPLY=yes make aws-up
   ```
   The agent runs no `aws` command, opens neither `~/.aws` nor the SSO cache nor the tfvars, and
   writes no account ID into the repository. `make aws-down` is run only when you ask for removal.
7. **Use it.** Add a profile `drydock-invoke` with `role_arn` set to the `invoke_role_arn` output
   (`make aws-up` prints it under Outputs; it is also the role ARN `arn:aws:iam::<account-id>:role/drydock-bedrock-invoke`) and
   `source_profile = drydock`. Then the Bedrock documentation's live check: the private values file,
   the hourly credentials, the bedrock profile.

The day after the first live check: look at the budget `drydock-bedrock` in the Billing console and
decide whether to set `cost_tag_key`.

### What the three targets do

- `make aws-plan` needs `AWS_PROFILE`. It refuses when `AWS_ACCESS_KEY_ID`,
  `AWS_SECRET_ACCESS_KEY` or `AWS_SESSION_TOKEN` is set (they would override the profile silently),
  when the tfvars is missing, and when it resolves to a path inside the repository. It runs
  `tofu init -lockfile=readonly` and `tofu plan`, and saves `plan.tfplan` in the private directory.
- `make aws-up` needs `DRYDOCK_AWS_APPLY=yes`, exactly, and a saved plan. It applies that plan file
  and nothing else, then deletes it, whether or not the apply succeeded. There is no path that plans
  and applies in one step, and OpenTofu itself refuses a plan that is stale against the state.
- `make aws-down` needs `DRYDOCK_AWS_APPLY=yes` and runs `tofu destroy -auto-approve` with your
  tfvars; OpenTofu prints what it removes.

`TF_LOG`, `TF_LOG_PATH`, `TF_CLI_ARGS*` and `TF_VAR_*` are removed from the environment first: debug
logs can carry request headers, and the plan must reflect your tfvars and nothing else. What the
agent sees is the plan and apply output, which contains the account ID, the role ARNs and the alert
email. It goes into the agent's session, not into the repository.

## Resetting the stop

An apply never detaches the stop policy: the budget action attaches it outside the module's state,
so an agent's `make aws-up` cannot lift a spend stop as a side effect. Resetting is yours:

1. If the cap was the cause, raise `monthly_cap_usd` in your tfvars, then `make aws-plan`, approve,
   `make aws-up`.
2. In the Budgets console, open `drydock-bedrock`, reverse the action, then reset it so it is armed
   again for the rest of the month. A reversed action is not evaluated again in that period unless
   it is reset.

## Removal

`AWS_PROFILE=drydock DRYDOCK_AWS_APPLY=yes make aws-down` destroys what the state lists: the two
roles, the three policies, the budget with its action, and the cost allocation tag's activation if
the module made it. It changes no other account setting and does not touch what you made by hand.

Left behind, to remove by hand if you want:

- the provisioner (the permission set, or the role `drydock-provisioner` and the policy
  `DrydockProvisioner`),
- the policy `DrydockBoundary`,
- the CLI profiles `drydock`, `drydock-mfa` and `drydock-invoke`,
- the account's access to the model (the Marketplace subscription and the accepted licence),
- the private files in `~/.config/drydock` (`aws.tfvars`, `aws/`).

If the state file is lost, the objects are still findable by their fixed `drydock-*` names. A second
apply fails on the first name that already exists; delete the leftovers by hand (or import them),
then plan again.

## The two hand-made policies

Written from general knowledge of IAM and not yet exercised. Replace `<account-id>`.

### The provisioner (`DrydockProvisioner`)

It may manage `drydock-*` roles and policies, create a role only with the boundary, attach only
`drydock-*` policies, manage `drydock-*` budgets, read Bedrock's model lists, and assume the invoke
role. An explicit Deny covers itself and the boundary.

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
                "budgets:DeleteBudgetAction", "budgets:ExecuteBudgetAction",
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

Only if you set `cost_tag_key`, add one more statement. It has no resource-level scope because the
setting is account-wide: `ce:ListCostAllocationTags` and `ce:UpdateCostAllocationTagsStatus` on `*`.

### The boundary (`DrydockBoundary`)

The boundary is what stops escalation: the provisioner can write any `drydock-*` policy and attach
it to a `drydock-*` role, but a role's effective permissions cannot exceed its boundary, and this
boundary allows only invoking Bedrock models and the stop's attach and detach. The boundary and the
provisioner are named so that `drydock-*` does not match them.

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

What the fence leaves open, stated plainly: the provisioner could create a second `drydock-*` role
that invokes any Bedrock model (the boundary's first statement) and that the stop does not cover.
The boundary names no model because it is written once by hand and the models change. The module
never creates such a role, and a test in `hack/aws_test.go` fails if it starts to.
