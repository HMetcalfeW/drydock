# AWS bootstrap for Bedrock

The AWS side of drydock's Bedrock provider is one OpenTofu module, `infra/aws/bedrock`, applied to
your own AWS account. It creates two IAM roles, three IAM policies and one monthly budget with a
stop action. It never creates an IAM user or an access key.

Everything below uses placeholders: `<account-id>` is your 12-digit account. Your real account ID,
the ARNs and your email stay in `~/.config/drydock/aws.tfvars`, outside the
repository. `hack/aws.sh` refuses a tfvars path inside the repository, directly or through a
symlink, and the state, the saved plan and OpenTofu's data directory live in the same private
directory.

Nothing in this document was run against AWS by its author. The two hand-made policies and the
module's resource arguments come from AWS and provider documentation; the first `make aws-plan` and
`make aws-up` are what prove them (a denied action is named in the error: add it to the policy
below, by hand, never by widening a resource to `*`).

## Threat model of the wrapper

`hack/aws.sh` follows the threat model in [`AGENTS.md`](../AGENTS.md), "No secrets". It defends
against files in the repository that git does not track, ignored or not (`.bin/` included), the
caller's environment variables, your own config files for git, curl, AWS and OpenTofu, and stale
files in the private directory. It trusts two things: the tracked files of the commit you checked
out, which is what you reviewed, and the settings of the AWS profile you name in `~/.aws/config`. It
does not defend against code already running as you. That code already holds your AWS sign-in
session and your files, and could call AWS directly, so nothing a wrapper does would stop it. A
process of your own user can also change your private files while the wrapper runs.

Anything can be put in the ignored `.bin/` directory, and your environment can hold `CDPATH`,
`DEVELOPER_DIR`, `SDKROOT`, `BASH_ENV` or an exported function. So `hack/aws.sh` has a `-p` shebang (no
`BASH_ENV`, no imported functions) and re-executes itself once under `env -i`, keeping only
`AWS_PROFILE`, `AWS_REGION` and `HOME`. Any other `AWS_*` variable in your shell (a key, a role, a
credentials file, an endpoint) is dropped without a message, so the profile you name wins. If you rely
on `AWS_CONFIG_FILE`, OpenTofu reports that it cannot find the profile: put the profile in
`~/.aws/config`. From then on `PATH` is the system directories
(`/usr/bin:/bin:/usr/sbin:/sbin`), nothing is looked up in `.bin`, and OpenTofu comes from the release
archive instead of `.bin/tofu`. The same holds for the other scripts that hand a secret to a tool
(`make profile`, `make bedrock-credentials`, `make task`, `make orchestrator`, `make bedrock-live` and
`hack/subscription-image.sh`): each re-executes under `env -i` with the variables it documents, runs
`kubectl`, `helm`, `jq` and `kind` only when the binary in `.bin` has the sha256 that
`install/binaries.sha256` tracks, passes a secret to kubectl on stdin and never in its environment, and reaches the cluster through a
kubeconfig it writes from `kind get kubeconfig` (refused when it names a plugin, a proxy or a server other
than `https://127.0.0.1:PORT`), not `.kube/config`. `make profile INFERENCE_PROFILE=bedrock` also runs
`aws sts assume-role`, with the `aws` of a fixed system directory (never `.bin`) and your real home, like
OpenTofu above ([`docs/bedrock.md`](bedrock.md#credentials)).
`make profile` and `hack/subscription-image.sh` also refuse a `charts/drydock` that holds a file git does
not track, ignored or not.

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
| 6 | The budget action attaches the stop policy at 100 percent actual | the same delay as 5: hours to a day after the money is spent | every call by the invoke role until you reset it. Unproven until you have run both drills of "Prove the stop" below |

Nothing on the AWS side is a meter. Between the spend and the stop there can be up to a day, and
what can be spent in that day is bounded only by rows 2 to 4 and by the account's Bedrock rate
quotas, which this document does not cover. Row 6 is a backstop against a mistake that runs for
days, not against one that runs for an hour.

The budget filters on the service names in `budget_services`, which is required and has no default.
Claude usage on Bedrock may be billed under "Amazon Bedrock", under the model's AWS Marketplace
edition name (for example "<model name> (Amazon Bedrock Edition)"), or both, so list both. With too
few names the budget reads low, and the alerts and the stop with it. The day after the first live
call, open Cost Explorer, group by Service, filter on that day, and confirm the charge sits under a
name in the list; add any other name and apply again. The exact alternative is `cost_tag_key`, which
filters the budget on the tag the invoke role carries (`drydock`, or `iamPrincipal/drydock` as the
cost reports spell it); the tag must be activated, which can take up to two days and changes the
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
   pattern is enough), the alert email, and `budget_services` (see above; the example lists both
   kinds of name). `monthly_cap_usd` is 25 unless you write another number, with at most one
   decimal place. The module refuses a `*` in a model or profile ARN, a user ARN, any principal or
   profile of another account, and a trusted-principal pattern with a wildcard in its path or with
   fewer than 8 literal characters of the role name before the first wildcard.
5. **Log in, in your own terminal.** `aws sso login --profile drydock`; or, on the role path,
   `aws sts get-caller-identity --profile drydock-mfa`, which asks for the MFA code and caches the
   session.
6. **The agent, and only these.**
   ```sh
   AWS_PROFILE=drydock make aws-plan
   ```
   It saves a plan, shows it to you and prints the plan file's sha256. After you have approved that
   output yourself, apply that plan; `aws-up` asks for the digest on the terminal and you type it:
   ```sh
   AWS_PROFILE=drydock make aws-up      # asks: type the sha256 that aws-plan printed
   ```
   The agent runs no `aws` command, opens neither `~/.aws` nor the SSO cache nor the tfvars, and
   writes no account ID into the repository. `make aws-down` is run only when you ask for removal.
7. **Use it.** Sign in (`aws sso login --profile drydock`) and run `make profile INFERENCE_PROFILE=bedrock`.
   It calls `aws sts assume-role` with that profile into `drydock-bedrock-invoke` (session name
   `drydock-bedrock`, one hour), builds the role's ARN from the `aws_account_id` in your
   `~/.config/drydock/aws.tfvars`, and puts the session credentials in the cluster's Secret
   ([`docs/bedrock.md`](bedrock.md#credentials)). No `drydock-invoke` profile is needed, and the AWS CLI
   (2.9.0 or newer) must be in `/opt/homebrew/bin`, `/usr/local/bin` or `/usr/bin`. A profile other than
   `drydock` is named with `AWS_PROFILE`. On the role and MFA path of step 3, sign in first with
   `aws sts get-caller-identity --profile drydock-mfa` (it asks for the code and caches the session); the
   `drydock` profile's `credential_process` then runs `aws configure export-credentials`, which finds the same
   `aws` that `make profile` selected, because that directory is first on the `PATH` it is given. The invoke
   role trusts only what `invoke_trusted_principals` lists, so list the principal your profile signs in as:
   with IAM Identity Center that is the permission set's reserved role, as a literal ARN or with a wildcard only
   in the role name after at least 8 literal characters (the module refuses a wildcard in the path).

The day after the first live check: look at the budget `drydock-bedrock` in the Billing console and
decide whether to set `cost_tag_key`.

### What the four targets do

- `make aws-plan` needs `AWS_PROFILE`. Only `AWS_PROFILE` and `AWS_REGION` reach OpenTofu; any other
  `AWS_*` variable is dropped (see the threat model above). `HOME` must be your own home directory from the password database; the wrapper refuses a
  different `HOME`, naming both paths, and `~/.aws/config` is read from it. It refuses when the
  tfvars is missing, and when it, or the private directory, resolves to a path inside the
  repository; `XDG_CONFIG_HOME` is ignored (the private directory is under the home of the password database). It runs `tofu init -lockfile=readonly` and
  `tofu plan`, and saves `plan.tfplan` in the private directory.
- `aws-up` needs a saved plan and asks for that plan file's sha256 on the terminal (`/dev/tty`). It
  refuses any other text, including `yes`, and a plan that changed after it was printed. The digest is
  typed by a person: an environment variable (`DRYDOCK_AWS_APPLY` was one, and is gone), a pipe or a file
  is not consent, and with no terminal it refuses. After
  `tofu init` it copies the plan file, checks the copy's digest again and applies the copy, so the
  approved bytes are what `apply` reads. A process running as your own user can still change
  your files while this runs; that is outside the threat model above. It applies the saved plan and
  nothing else, then deletes it, whether or not the apply succeeded. There is no
  path that plans and applies in one step, and OpenTofu itself refuses a plan that is stale against
  the state. The digest ties the apply to the plan, not to a person: whoever can read the plan
  output can read the digest, but only you can type it: an agent without your terminal cannot apply.
- `make aws-plan-destroy` runs `tofu plan -destroy` with your tfvars, saves the plan and prints its sha256 and
  what it removes. `aws-down` asks for that sha256 on the terminal (as `aws-up` does; `DRYDOCK_AWS_DESTROY` is
  gone) and applies exactly that saved plan (the same copy-then-check as `aws-up`), then deletes it. Nothing destroys without a plan you saw.

`aws-plan`, `aws-plan-destroy`, `aws-up` and `aws-down` run OpenTofu by construction, not by deny-list:

- **A copy of the committed module.** OpenTofu loads every `*.auto.tfvars` and `terraform.tfvars` in
  its directory, and those files are gitignored, so one left in `infra/aws/bedrock` would change
  your inputs unseen. The wrapper copies the module as git tracks it at HEAD into a fresh directory
  in the private directory (each file is its blob, byte for byte, so no git filter or attribute can
  alter it), runs OpenTofu there (the lock file is the tracked one) and removes the
  copy on every exit path. It refuses a module with uncommitted changes, or with an untracked or
  ignored file other than `.terraform/`: commit or remove it first, so the plan is of the code that
  was reviewed.
- **A fixed environment.** OpenTofu runs under `env -i` with only `PATH`, `HOME` (from the password
  database), `AWS_PROFILE`, `AWS_REGION` when set, `TF_DATA_DIR`, `TF_CLI_CONFIG_FILE=/dev/null` (an
  empty CLI config, so a `~/.tofurc` with `dev_overrides` or `provider_installation` cannot swap the
  provider), `TF_IN_AUTOMATION=1`, `TF_INPUT=0`, `TF_WORKSPACE=default`, `LANG=C`, `LC_ALL=C` and, when
  absolute, `TMPDIR`. Proxies, certificates, `OTEL_*`, `GODEBUG`, `TF_*`, `TOFU_*` and all other
  `AWS_*` variables never reach it, and a workspace selection left in the data directory is removed
  before init.
- **A verified OpenTofu.** `.bin/tofu` is ignored by git and can be replaced, so the wrapper does not
  run it. It takes the version from `install/versions.env` and the archive's sha256 from
  `install/checksums.txt` as git tracks them at HEAD, keeps the release archive in
  `<private>/cache/` (downloaded from the release URL with the system `curl` when missing, and
  checked on every run; an archive that does not match is refused, remove it to download again),
  extracts it into a fresh directory and runs that binary by absolute path. `lint` and `test` do the
  same with the archive `make tools` leaves in `.cache/`.
- **A fixed `PATH`.** OpenTofu gets `PATH` set to the system directories, so a `credential_process`
  in your profile that names `aws` runs the system's `aws`, not one in `.bin`.
- **Offline commands see no credentials.** `lint` and `test` run OpenTofu with an empty temporary
  `HOME`, `AWS_CONFIG_FILE` and `AWS_SHARED_CREDENTIALS_FILE` set to `/dev/null`. They are the
  pre-commit gates, so they check the module as it is in your working tree, modified or new files
  included (a copy without ignored files such as `*.tfvars` and `.terraform/`), and no account is
  reachable whatever a module or test file contains, a `provider "aws"` block included. Only `plan`,
  `up` and `down` need the module committed: they use a blob-exact copy of what git tracks at HEAD
  and refuse any difference. They set `AWS_SHARED_CREDENTIALS_FILE=/dev/null` too; the SSO sign-in
  needs only `~/.aws/config`.

What is not closed: the named profile's own settings in `~/.aws/config` (`credential_process`,
`endpoint_url`, per-service endpoints and the like) are trusted as they are, like the profile
itself, because OpenTofu has to read them to sign in. Keep that file as carefully as the profile.

What the agent sees is the plan and apply output, which contains the account ID, the role ARNs and
the alert email. It goes into the agent's session, not into the repository.

## Prove the stop (required before you rely on it)

The stop has not been exercised against AWS. Do both drills before you treat protection 6 as real.
Neither costs more than one refused request.

Both drills need a Bedrock request made as the invoke role: `make profile INFERENCE_PROFILE=bedrock`
and the live check ([`docs/bedrock.md`](bedrock.md)) make one. Until they have run, protection 6
is unproven.

1. **The policy works.** In the IAM console, as yourself, attach the policy `drydock-bedrock-stop` to
   the role `drydock-bedrock-invoke`. Run the live check ([`docs/bedrock.md`](bedrock.md)): it must be
   refused with an access-denied error. Then detach the policy in the console, and confirm the request succeeds again. Until you detach
   it, nothing can invoke.
2. **The budget action fires.** After the first live check, the budget has some spend. Set
   `monthly_cap_usd` in your tfvars to a value below the month's spend so far (at least `0.1`), run
   `make aws-plan`, approve, `make aws-up`. In CloudTrail, look for an `AssumeRole` event from `budgets.amazonaws.com` on
   `drydock-budget-action` when the action fires; if it is denied, the trust policy's `aws:SourceArn`
   condition is the first suspect. Within about a day of billing data the action should
   reach the executed state and the stop policy should appear on the role's permissions. Check in
   the Budgets console (action history) and in IAM. If the Budgets console offers a manual run of the
   action, it may stand in for the wait; that was not checked. Then reverse and reset the action as
   below, and put `monthly_cap_usd` back (`make aws-plan`, approve, `make aws-up`; an apply never
   touches the attachment).

If drill 2 fails, the stop is not a protection; rely on the other rows and say so wherever you
describe this setup.

## Resetting the stop

An apply never detaches the stop policy: the budget action attaches it outside the module's state,
so an agent's `make aws-up` cannot lift a spend stop as a side effect. Resetting is yours:

1. If the cap was the cause, raise `monthly_cap_usd` in your tfvars, then `make aws-plan`, approve,
   `make aws-up`.
2. In the Budgets console, open `drydock-bedrock`, reverse the action, then reset it so it is armed
   again for the rest of the month. A reversed action is not evaluated again in that period unless
   it is reset.

## Removal

`AWS_PROFILE=drydock make aws-plan-destroy` saves a destroy plan and prints its sha256; after you have read it,
`AWS_PROFILE=drydock make aws-down` (type that sha256 when it asks) destroys what the state lists: the two
roles, the three policies, the budget with its action, and the cost allocation tag's activation if
the module made it. It changes no other account setting and does not touch what you made by hand.

Left behind, to remove by hand if you want:

- the provisioner (the permission set, or the role `drydock-provisioner` and the policy
  `DrydockProvisioner`),
- the policy `DrydockBoundary`,
- the CLI profiles `drydock`, `drydock-mfa` and `drydock-invoke`,
- the account's access to the model (the Marketplace subscription and the accepted licence),
- the private files in `~/.config/drydock` (`aws.tfvars`, `aws/`).

If `make aws-up` fails creating the budget action because the new role cannot yet be assumed
(IAM changes can take a short while to propagate), run `make aws-plan` and `make aws-up` again; the
apply is idempotent and the module orders the action after both roles and their policy attachments.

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

Only if you set `cost_tag_key`, add one more statement. It has no resource-level scope because the
setting is account-wide: `ce:ListCostAllocationTags` and `ce:UpdateCostAllocationTagsStatus` on `*`.

### The boundary (`DrydockBoundary`)

The boundary is what stops escalation: the provisioner can write any `drydock-*` policy and attach
it to a `drydock-*` role, but a role's effective permissions cannot exceed its boundary, and this
boundary allows only invoking Bedrock models and the stop's attach and detach. The boundary policy
and the `DrydockProvisioner` policy are named so that `drydock-*` does not match them. The role
`drydock-provisioner` does match `drydock-*`; the provisioner policy's explicit Deny covers it.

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

Also open, and by design: the provisioner can detach `drydock-bedrock-stop` from the invoke role
(`iam:DetachRolePolicy` on `drydock-*` roles, which a destroy needs). Whoever runs OpenTofu as the
provisioner can therefore lift the stop, for example with `make aws-down`. The stop protects against
a runaway mistake, not against the identity that provisions it. Only you run `make aws-down`, and an
agent given the provisioner profile should be given `aws-plan` and, after your approval, `aws-up`
only.
