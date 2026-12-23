# AWS bootstrap for Bedrock

The AWS side of drydock's Bedrock provider is one OpenTofu module, `infra/aws/bedrock`, applied to
your own AWS account. It creates two IAM roles, three IAM policies and one monthly budget with a
stop action. It never creates an IAM user or an access key.

This page uses placeholders. `<account-id>` stands for your 12-digit account ID. Your real account
ID, the ARNs and your email stay in `~/.config/drydock/aws.tfvars`, outside the repository.
`hack/aws.sh` refuses a tfvars path inside the repository, whether direct or through a symlink. The
state, the saved plan and OpenTofu's data directory live in the same private directory.

The author did not run anything in this document against AWS. The two hand-made policies and the
module's resource arguments come from AWS and provider documentation. The first `make aws-plan` and
`make aws-up` are what prove them. If AWS denies an action, the error names it. Add it to the policy
below by hand. Never widen a resource to `*`.

## Threat model of the wrapper

`hack/aws.sh` follows the threat model in [`AGENTS.md`](../AGENTS.md), "No secrets". It defends
against four things:

- files in the repository that git does not track, ignored or not (`.bin/` included);
- the caller's environment variables;
- your own config files for git, curl, AWS and OpenTofu;
- stale files in the private directory.

It trusts two things: the tracked files of the commit you checked out, which is what you reviewed,
and the settings of the AWS profile you name in `~/.aws/config`. It does not defend against code
already running as you. That code already holds your AWS sign-in session and your files, and it could
call AWS directly, so nothing a wrapper does would stop it. A process of your own user can also
change your private files while the wrapper runs.

Git does not track `.bin/`, so it can hold anything. Your environment can hold `CDPATH`,
`DEVELOPER_DIR`, `SDKROOT`, `BASH_ENV` or an exported function. For the environment, `hack/aws.sh` starts
with a `-p` shebang, so the shell ignores `BASH_ENV` and imported functions as it starts. It then
re-executes itself once under `env -i` and keeps only `AWS_PROFILE`, `AWS_REGION` and `HOME`, so `CDPATH`,
`DEVELOPER_DIR` and `SDKROOT` do not reach it. It drops any other `AWS_*` variable
in your shell (a key, a role, a credentials file, an endpoint) without a message, so the profile you
name wins. If you rely on `AWS_CONFIG_FILE`, OpenTofu reports that it cannot find the profile. Put
the profile in `~/.aws/config` instead. For `.bin/`, `PATH` is the system directories from then on
(`/usr/bin:/bin:/usr/sbin:/sbin`), and the script looks up nothing in `.bin`. OpenTofu comes from the
release archive and not from `.bin/tofu`.

The other scripts that hand a secret to a tool follow the same rules. These are `make profile`,
`make bedrock-credentials`, `make task`, `make orchestrator`, `make bedrock-live` and
`hack/subscription-image.sh`. Each one:

- re-executes under `env -i` with the variables it documents;
- runs `kubectl`, `helm`, `jq` and `kind` only when the binary in `.bin` has the sha256 that
  `install/binaries.sha256` tracks;
- passes a secret to kubectl on stdin and never in its environment;
- reaches the cluster through a kubeconfig it writes from `kind get kubeconfig`, and not through
  `.kube/config`. It refuses that kubeconfig when it names a plugin, a proxy or a server other than
  `https://127.0.0.1:PORT`.

On a workstation, `make profile INFERENCE_PROFILE=bedrock` and `make bedrock-credentials` also run
`aws sts assume-role`. Like OpenTofu above, `aws` gets your real home directory, and it comes from a fixed
system directory and never from `.bin` ([`docs/bedrock.md`](bedrock.md#credentials)).

`make profile` and `hack/subscription-image.sh` also refuse a `charts/drydock` that holds a file git
does not track, ignored or not.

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

Every object is named `drydock-*`, so you can find a leftover by name, and is tagged `drydock=true`.
The provider sets `allowed_account_ids`, so logging in to the wrong account fails before any change.

## Spend protections, and how fast each acts

| # | Protection | Acts | Limits |
|---|---|---|---|
| 1 | The live check is two requests and 32 output tokens, fixed in its script | at once | only the live check |
| 2 | The invoke role may call only the models named in your tfvars; for the first checks, only the cheapest | at once | which model, not how much |
| 3 | Invoke credentials last one hour | within the hour | a cluster left alone; not a busy hour |
| 4 | drydock's own cap for a Bedrock provider, 25 USD a month by default | at the next dispatch; not available until the CLI that enforces it exists | drydock's tasks; a running task can overshoot |
| 5 | Budget alerts at 50, 80 and 100 percent actual and 100 percent forecast | after AWS's billing data updates: at least daily, and Bedrock cost can take up to 24 hours. The forecast alert stays silent for about the first five weeks | tells, does not stop |
| 6 | The budget action attaches the stop policy at 100 percent actual | the same delay as 5: hours to a day after the money is spent | every call by the invoke role until you reset it. Unproven until you have run both drills of "Prove the stop" below |

Nothing on the AWS side is a meter. Up to a day can pass between the spend and the stop. Only rows 2
to 4 and the account's Bedrock rate quotas bound what can be spent in that day. This page does not
cover the quotas. Row 6 is a backstop against a mistake that runs for days. It does not protect
against one that runs for an hour.

The budget filters on the service names in `budget_services`. The variable is required and has no
default. AWS may bill Claude usage on Bedrock under "Amazon Bedrock", under the model's AWS
Marketplace edition name (for example "<model name> (Amazon Bedrock Edition)"), or under both. List
both. With too few names the budget reads low, and so do the alerts and the stop. The day after the
first live call, open Cost Explorer, group by Service, filter on that day, and confirm that the
charge sits under a name in the list. If it sits under another name, add that name and apply again.
The exact alternative is `cost_tag_key`. It filters the budget on the tag that the invoke role
carries (`drydock`, or `iamPrincipal/drydock` as the cost reports spell it). You must activate the
tag, which can take up to two days and changes the account's cost reports.

## Bootstrap (you, once)

Steps 1 to 5 and 7 are yours, in the console or your own terminal. An agent may run step 6 only.

1. **Model access, in the Bedrock console, with your existing administrator identity.** Open the
   cheapest Claude model in the model catalog and send one prompt from the playground. If the
   console shows the Anthropic first-time-use form, submit it. It asks for a short description and a
   URL, and some Anthropic models require it once per account. The first prompt subscribes the
   account through AWS Marketplace and accepts the model's licence. It needs Marketplace permissions
   and a valid payment method, and it can take up to 15 minutes. This step is manual on purpose. The
   licence acceptance is yours. Neither drydock identity should hold Marketplace permissions.
   `make aws-down` could not undo the subscription.
2. **The boundary.** In the IAM console, create a policy named `DrydockBoundary`. Use the boundary
   JSON below, with your account ID.
3. **The provisioner.** Choose one of these:
   - If IAM Identity Center is enabled, create a permission set `DrydockProvisioner` with the
     provisioner JSON below as its inline policy, and assign it to your user for this account. Then
     run `aws configure sso --profile drydock`.
   - If it is not, create a customer managed policy `DrydockProvisioner` with the same JSON. Create
     a role `drydock-provisioner` that carries it. Its trust policy allows your existing identity
     to assume it only with MFA (`"Bool": {"aws:MultiFactorAuthPresent": "true"}`). Then add two
     profiles to `~/.aws/config`. `drydock-mfa` has `role_arn`, `source_profile` (your existing
     profile) and `mfa_serial`. `drydock` has
     `credential_process = aws configure export-credentials --profile drydock-mfa --format process`.
     The second profile exists because OpenTofu cannot ask for an MFA code.

     drydock's scripts do not read `~/.aws/credentials`, where `aws configure` puts access keys. If your
     existing profile keeps its keys there, move them to its `[profile <name>]` section in `~/.aws/config`.
     That file then holds a secret: set its mode to 600, and keep it out of a dotfiles repository.
4. **The private inputs.** Copy `infra/aws/bedrock/aws.tfvars.example` to
   `~/.config/drydock/aws.tfvars`, set its mode to 600, and fill in:
   - the account ID;
   - the Region;
   - the ARN of the one cheapest model, and the inference profile if the model needs one (one model
     ARN per Region the profile routes to). The module takes `inference-profile/` ARNs and refuses
     `application-inference-profile/` ones;
   - the role that may assume the invoke role (the provisioner's own role ARN pattern is enough);
   - the alert email;
   - `budget_services` (see above). The example lists both kinds of name.

   `monthly_cap_usd` is 25 unless you write another number, with at most one decimal place. The
   module refuses a `*` in a model or profile ARN, a user ARN, any principal or profile of another
   account, and a trusted-principal pattern with a wildcard in its path or with fewer than 8 literal
   characters of the role name before the first wildcard.
5. **Log in, in your own terminal.** Run `aws sso login --profile drydock`. On the role path, run
   `aws sts get-caller-identity --profile drydock-mfa` instead. It asks for the MFA code and caches
   the session.
6. **The agent, and only these.**
   ```sh
   AWS_PROFILE=drydock make aws-plan
   ```
   `aws-plan` saves a plan, shows it to you and prints the plan file's sha256. Approve that output
   yourself. Then apply the plan. `aws-up` asks for the digest on the terminal, and you type it:
   ```sh
   AWS_PROFILE=drydock make aws-up      # asks: type the sha256 that aws-plan printed
   ```
   The agent runs no `aws` command. It opens none of `~/.aws`, the SSO cache or the tfvars, and it
   writes no account ID into the repository. It runs `make aws-down` only when you ask for removal.
7. **Use it.** Sign in as in step 5, then run `make profile INFERENCE_PROFILE=bedrock`. It assumes the invoke
   role `drydock-bedrock-invoke` for one hour and puts the credentials in the cluster's Secret
   ([`docs/bedrock.md`](bedrock.md#credentials)). You need no AWS profile for that role. You need:
   - the AWS CLI, version 2.9.0 or newer, in `/opt/homebrew/bin`, `/usr/local/bin` or `/usr/bin`;
   - the account ID in `aws.tfvars`, from step 4, which gives the role's ARN;
   - the identity you sign in as, in `invoke_trusted_principals`. With IAM Identity Center, that is the
     permission set's reserved role.

   `AWS_PROFILE` names a profile other than `drydock`. On the role path, the `drydock` profile's
   `credential_process` runs the same `aws` that `make profile` found.

The day after the first live check, look at the budget `drydock-bedrock` in the Billing console.
Decide whether to set `cost_tag_key`.

### What the four targets do

- `make aws-plan` needs `AWS_PROFILE`. Only `AWS_PROFILE` and `AWS_REGION` reach OpenTofu. The
  wrapper drops any other `AWS_*` variable (see the threat model above). `HOME` must be your own
  home directory from the password database. The wrapper refuses a different `HOME` and names both
  paths. It reads `~/.aws/config` from that home. It refuses when the tfvars file is missing. It also
  refuses when the tfvars file or the private directory resolves to a path inside the repository. It
  ignores `XDG_CONFIG_HOME`, because the private directory is under the home from the password
  database. It runs `tofu init -lockfile=readonly` and `tofu plan`, and saves `plan.tfplan` in the
  private directory.
- `aws-up` needs a saved plan. It asks for that plan file's sha256 on the terminal (`/dev/tty`). It
  refuses any other text, including `yes`, and it refuses a plan that changed after it was printed.
  A person must type the digest. An environment variable, a pipe or a file is not consent.
  `DRYDOCK_AWS_APPLY` was such a variable and no longer exists. With no terminal, `aws-up` refuses.
  After `tofu init`, it copies the plan file, checks the copy's digest again and applies the copy,
  so the approved bytes are what `apply` reads. A process running as your own user can still change
  your files while this runs. That is outside the threat model above. `aws-up` applies the saved plan
  and nothing else, then deletes the plan, whether or not the apply succeeded. No path plans and
  applies in one step, and OpenTofu itself refuses a plan that is stale against the state. The digest
  ties the apply to the plan, not to a person. Whoever can read the plan output can read the digest,
  but only you can type it. An agent without your terminal cannot apply.
- `make aws-plan-destroy` runs `tofu plan -destroy` with your tfvars. It saves the plan and prints
  its sha256 and what the plan removes. `aws-down` asks for that sha256 on the terminal, as `aws-up`
  does. `DRYDOCK_AWS_DESTROY` no longer exists. `aws-down` applies exactly that saved plan, with the
  same copy-then-check as `aws-up`, then deletes it. Nothing destroys without a plan you saw.

`aws-plan`, `aws-plan-destroy`, `aws-up` and `aws-down` run OpenTofu by construction, not by deny-list:

- **A copy of the committed module.** OpenTofu loads every `*.auto.tfvars` and `terraform.tfvars` in
  its directory. Git ignores those files, so one left in `infra/aws/bedrock` would change your
  inputs unseen. The wrapper copies the module as git tracks it at HEAD into a fresh directory inside
  the private directory. Each file is its blob, byte for byte, so no git filter or attribute can
  alter it. The wrapper runs OpenTofu there, with the tracked lock file, and removes the copy on
  every exit path. It refuses a module with uncommitted changes. It also refuses a module with an
  untracked or ignored file other than `.terraform/`. Commit or remove such a file first, so the
  plan is of the code that was reviewed.
- **A fixed environment.** OpenTofu runs under `env -i` with only these variables: `PATH`, `HOME`
  (from the password database), `AWS_PROFILE`, `AWS_REGION` when set, `TF_DATA_DIR`,
  `TF_CLI_CONFIG_FILE=/dev/null` (an empty CLI config, so a `~/.tofurc` with `dev_overrides` or
  `provider_installation` cannot swap the provider), `TF_IN_AUTOMATION=1`, `TF_INPUT=0`,
  `TF_WORKSPACE=default`, `AWS_SHARED_CREDENTIALS_FILE=/dev/null`, `LANG=C`, `LC_ALL=C` and, when
  absolute, `TMPDIR`. Proxies, certificates, `OTEL_*`, `GODEBUG`, `TF_*`, `TOFU_*` and all other
  `AWS_*` variables never reach it. The wrapper also removes a workspace selection left in the data
  directory before init.
- **A verified OpenTofu.** Git ignores `.bin/tofu`, so someone can replace it, and the wrapper does
  not run it. The wrapper takes the version from `install/versions.env` and the archive's sha256 from
  `install/checksums.txt`, both as git tracks them at HEAD. It keeps the release archive in
  `<private>/cache/`. When the archive is missing, the wrapper downloads it from the release URL with
  the system `curl`. It checks the archive on every run and refuses one that does not match. Remove a
  refused archive to download it again. The wrapper extracts the archive into a fresh directory and
  runs that binary by absolute path. `lint` and `test` do the same with the archive that `make tools`
  leaves in `.cache/`.
- **A fixed `PATH`.** OpenTofu gets `PATH` set to the system directories, so a `credential_process`
  in your profile that names `aws` runs the system's `aws`, not one in `.bin`.
- **Offline commands see no credentials.** `lint` and `test` run OpenTofu with an empty temporary
  `HOME`. They set `AWS_CONFIG_FILE` and `AWS_SHARED_CREDENTIALS_FILE` to `/dev/null`. They are the
  pre-commit gates, so they check the module as it is in your working tree, including modified and
  new files. They work on a copy that leaves out ignored files such as `*.tfvars` and `.terraform/`.
  No account is reachable, whatever a module or test file contains, even a `provider "aws"` block.
  Only `plan`, `up` and `down` need the module committed. They use a blob-exact copy of what git
  tracks at HEAD and refuse any difference. They set `AWS_SHARED_CREDENTIALS_FILE=/dev/null` too,
  because the SSO sign-in needs only `~/.aws/config`.

The wrapper does not close one thing. It trusts the named profile's own settings in `~/.aws/config`
(`credential_process`, `endpoint_url`, per-service endpoints and similar settings) as they are, like
the profile itself, because OpenTofu has to read them to sign in. Protect that file as carefully as
the profile.

The agent sees the plan and apply output. That output contains the account ID, the role ARNs and the
alert email. It goes into the agent's session, not into the repository.

## Prove the stop (required before you rely on it)

The stop has not been exercised against AWS. Do both drills before you treat protection 6 as real.
Neither costs more than one refused request.

Both drills need a Bedrock request made as the invoke role. `make profile INFERENCE_PROFILE=bedrock` and the
live check ([`docs/bedrock.md`](bedrock.md#the-first-live-check)) make one.
Until they have run, protection 6 is unproven.

1. **The policy works.** In the IAM console, as yourself, attach the policy `drydock-bedrock-stop` to
   the role `drydock-bedrock-invoke`. Run the live check ([`docs/bedrock.md`](bedrock.md)). AWS must
   refuse it with an access-denied error. Then detach the policy in the console and confirm that the
   request succeeds again. Until you detach the policy, nothing can invoke.
2. **The budget action fires.** After the first live check, the budget has some spend. Set
   `monthly_cap_usd` in your tfvars to a value below the month's spend so far, but at least `0.1`.
   Run `make aws-plan`, approve the plan, then run `make aws-up`. When the action fires, look in
   CloudTrail for an `AssumeRole` event from `budgets.amazonaws.com` on `drydock-budget-action`. If
   AWS denies that event, suspect the trust policy's `aws:SourceArn` condition first. Within about a
   day of billing data, the action should reach the executed state, and the stop policy should appear
   on the role's permissions. Check the Budgets console (action history) and IAM. If the Budgets
   console offers a manual run of the action, it may stand in for the wait. The author did not check
   that. Then reverse and reset the action as described below, and put `monthly_cap_usd` back: run
   `make aws-plan`, approve, then run `make aws-up`. An apply never touches the attachment.

If drill 2 fails, the stop is not a protection. Rely on the other rows, and say so wherever you
describe this setup.

## Resetting the stop

An apply never detaches the stop policy. The budget action attaches it outside the module's state,
so an agent's `make aws-up` cannot lift a spend stop as a side effect. Resetting is yours:

1. If the cap caused the stop, raise `monthly_cap_usd` in your tfvars. Then run `make aws-plan`,
   approve, and run `make aws-up`.
2. In the Budgets console, open `drydock-bedrock`, reverse the action, then reset it so it is armed
   again for the rest of the month. A reversed action is not evaluated again in that period unless
   it is reset.

## Removal

`AWS_PROFILE=drydock make aws-plan-destroy` saves a destroy plan and prints its sha256. Read the
plan. Then run `AWS_PROFILE=drydock make aws-down` and type that sha256 when it asks. It destroys
what the state lists: the two roles, the three policies, the budget with its action, and the cost
allocation tag's activation if the module made it. It changes no other account setting and does not
touch what you made by hand.

These stay behind. Remove them by hand if you want:

- the provisioner (the permission set, or the role `drydock-provisioner` and the policy
  `DrydockProvisioner`),
- the policy `DrydockBoundary`,
- the CLI profiles `drydock` and `drydock-mfa`,
- the account's access to the model (the Marketplace subscription and the accepted licence),
- the private files in `~/.config/drydock` (`aws.tfvars`, `aws/`).

`make aws-up` can fail to create the budget action because the new role cannot be assumed yet. IAM
changes can take a short while to propagate. If that happens, run `make aws-plan` and `make aws-up`
again. The apply is idempotent, and the module orders the action after both roles and their policy
attachments.

If you lose the state file, you can still find the objects by their fixed `drydock-*` names. A second
apply fails on the first name that already exists. Delete the leftovers by hand, or import them,
then plan again.

## The two hand-made policies

The author wrote both from general knowledge of IAM. Neither has been exercised yet. Replace
`<account-id>`.

### The provisioner (`DrydockProvisioner`)

The provisioner may manage `drydock-*` roles and policies, create a role only with the boundary,
attach only `drydock-*` policies, manage `drydock-*` budgets, read Bedrock's model lists and assume
the invoke role. An explicit Deny covers the provisioner itself and the boundary.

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

Add one more statement only if you set `cost_tag_key`. It allows `ce:ListCostAllocationTags` and
`ce:UpdateCostAllocationTagsStatus` on `*`. It has no resource-level scope because the setting is
account-wide.

### The boundary (`DrydockBoundary`)

The boundary is what stops escalation. The provisioner can write any `drydock-*` policy and attach
it to a `drydock-*` role. But a role's effective permissions cannot exceed its boundary, and this
boundary allows only invoking Bedrock models and the stop's attach and detach. The boundary policy
and the `DrydockProvisioner` policy have names that `drydock-*` does not match. The role
`drydock-provisioner` does match `drydock-*`, so the provisioner policy's explicit Deny covers it.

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

The fence leaves one thing open. The provisioner could create a second `drydock-*` role that invokes
any Bedrock model (the boundary's first statement) and that the stop does not cover. The boundary
names no model, because you write it once by hand and the models change. The module never creates
such a role, and a test in `hack/aws_test.go` fails if it starts to.

One more thing is open, by design. The provisioner can detach `drydock-bedrock-stop` from the invoke
role, through `iam:DetachRolePolicy` on `drydock-*` roles, which a destroy needs. Whoever runs
OpenTofu as the provisioner can therefore lift the stop, for example with `make aws-down`. The stop
protects against a runaway mistake, not against the identity that provisions it. Only you run
`make aws-down`. Give an agent that holds the provisioner profile `aws-plan` and, after your
approval, `aws-up`, and nothing else.
