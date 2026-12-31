# Private repositories

An opt-in way to run an agent on a private `github.com` repository. The operator lists the repository and
the name of a Secret, and an agent that takes a [workspace](orchestrator.md#run-an-agent-on-one-repository-workspace)
can then run on that repository at a full commit. A [build agent](build-agent.md) cannot: it takes a public
repository only. A caller never names or sees a credential. Only the
listed repositories open up. The list is empty by default, and then nothing here applies.

The repository's code goes to the model provider of the agent you run. Read
[Limits and risks](#limits-and-risks) before you list a repository. To send it to a model server that you run
instead, see [`selfhosted.md`](selfhosted.md).

## What it is

`orchestration.privateRepositories` is a map from `<owner>/<repo>` to the name of a Secret. For a listed
repository the gateway adds one field to the per-request Agent it creates: a `credentialRef` to that Secret,
key `authorization`. kagent gives the credential only to the preparation of the Agent, the step that clones
the repository. A running agent has no credential and cannot reach `github.com`.

The cluster's admission policy for per-request Agents enforces the same list. It admits a `credentialRef`
only for a listed URL, only with that entry's Secret and the key `authorization`, and it refuses a listed
URL without one.

## How the token travels

1. You paste the token at a silent prompt in your own terminal. It goes on a standard stream into a Secret
   in namespace `kagent`, key `authorization`. The value is `Basic ` and the base64 of
   `x-access-token:<token>`. Base64 is not encryption: whoever can read that Secret has the token.
2. When kagent prepares a per-request Agent, the sandbox holds only the placeholder
   `kagent-credential-injected`. The Substrate egress gateway replaces it with the Secret's value on the
   requests to `github.com`.

The token is never in a chart value, the gateway's filter, the Agent or a snapshot. drydock's chart,
scripts and tests never create, read or print the Secret.

## Set up

The stack must be up, with [the orchestration gateway](orchestrator.md) on. If you are upgrading from a
release without private repositories, run `make profile` and then `make orchestration` first: `make profile`
keeps the older filter image, which does not know the list.

1. On GitHub, create a fine-grained personal access token:
   - resource owner: the account or organization that owns the repository;
   - repository access: **Only select repositories**, with the repositories you will list and no other;
   - permissions: **Contents: Read-only** (GitHub adds read-only Metadata), and no other;
   - expiry: 90 days or less.

2. Store it. Run this in the root of your drydock checkout, in bash or zsh, with your own Secret name on the
   second line. Paste the whole block, wait for the prompt, then paste the token. A token pasted before the
   prompt shows on the screen.

   ```sh
   /bin/bash -p -c '
     S=github-read-example
     unset T
     pinned_kubectl() { .bin/kubectl --kubeconfig .kube/config --context kind-drydock -n kagent "$@"; }
     [ -x .bin/kubectl ] || { echo "Run this in the root of the drydock checkout. Nothing was stored." >&2; exit 1; }
     found=$(pinned_kubectl get secret "$S" --ignore-not-found -o name) || { echo "The cluster does not answer. Nothing was stored." >&2; exit 1; }
     verb=create; [ -z "$found" ] || verb=replace
     printf "GitHub token (hidden): " >&2
     IFS= read -rs T; echo >&2
     [[ $T == github_pat_* && $T != *[^A-Za-z0-9_]* ]] || { echo "That is not a github_pat_ token. Nothing was stored." >&2; exit 1; }
     set -o pipefail
     printf "Basic %s" "$(printf "x-access-token:%s" "$T" | base64 | tr -d "\n")" |
       pinned_kubectl create secret generic "$S" --from-file=authorization=/dev/stdin --dry-run=client -o yaml |
       pinned_kubectl "$verb" -f - >/dev/null || { echo "Storing it failed." >&2; exit 1; }
     echo "Stored $S ($verb)."
   '
   ```

   The whole block is one quoted script for a new bash, so your shell's aliases and functions do not change
   what it runs, and an error in it does not close your shell.
   The token is in no argument, exported variable, shell history or file. The block creates the Secret, or
   replaces it when it exists. It never uses `kubectl apply`, which would copy the value into an annotation.

3. List the repository in your [deployment file](deployment.md):

   ```yaml
   orchestration:
     privateRepositories:
       example-org/private-repo:
         secretName: github-read-example
   ```

   The key is `<owner>/<repo>` in the exact characters that callers will pass, without `.git`. The list
   holds at most 32 repositories. Several may name one Secret. The names of your private repositories are
   private too, so keep this file out of any public repository.

4. Run `make profile` with your usual `INFERENCE_PROFILE` and all your `DRYDOCK_VALUES` files, this one
   included. Your deployment files hold the whole list: `make profile` carries the rest of `orchestration`
   over from the release, but not this list, so a repository that no file lists is removed. Helm merges the
   lists of several files, so a later file can add a repository but not remove one. If the gateway
   refuses a run right after that, wait a minute: its filter may still be restarting.

The agent you run needs `workspace: true`, as for
[any repository run](orchestrator.md#what-can-take-a-workspace).

## Use it

1. Get the full commit with your own credential. The gateway resolves no branch or tag of a listed
   repository:

   ```sh
   git ls-remote https://github.com/example-org/private-repo refs/heads/main
   ```

2. Call `prepare_invoke` with that URL and `commit`. The values here are made up:

   ```json
   {"agent":{"namespace":"kagent","name":"sample"},
    "message":"Summarise the README.",
    "workspace":{"url":"https://github.com/example-org/private-repo","commit":"0123456789abcdef0123456789abcdef01234567"}}
   ```

3. Read the receipt before you approve:

   | Field | For a listed repository |
   |---|---|
   | `private` | `true`. The operator's credential will be used, and private code goes to `provider`. The field is absent for every other repository |
   | `model`, `provider` | where the code goes |
   | `commit_check` | `unverified`: the gateway did not ask GitHub about the commit |
   | `size_check` | `not_checked`: the gateway did not compare the size with the limit |

4. Approve `invoke_agent` and follow the run as in [the flow](orchestrator.md#the-flow).

The URL must match the list byte for byte. Another case or a `.git` suffix is a repository that is not
listed: no credential is used, and a private repository answers `workspace_not_found`.

## When a run does not start

The gateway does not look at the Secret. A missing Secret or a wrong Secret name, the likeliest set-up mistakes,
end in `workspace_failed` after `orchestration.runStartMinutes` (5 by default), with a text that says, among
other causes, that the operator's repository credential is missing or has expired.

To see the true reason at once, read the `ResolvedRefs` condition of the per-request Agent. Its name is
`run_agent` in the receipt. The Agent exists from the first `invoke_agent` until the gateway removes it, so look
while the call still answers `workspace_preparing`:

```sh
.bin/kubectl --kubeconfig .kube/config --context kind-drydock -n kagent get agents.api.kagent.dev <name> \
  -o jsonpath='{.status.conditions[?(@.type=="ResolvedRefs")].message}'
```

For a missing or empty Secret it says `workspace credential Secret ... is missing or empty`. A credential that
GitHub refuses (wrong, expired or without access to the repository) shows no reason there.

## Rotate or revoke

To rotate, create a new token on GitHub and run the block of step 2 again. It replaces the Secret under the
same name. An Agent that exists is not rebuilt or interrupted, and nothing is cloned again. An Agent prepared
after that uses the new token; the egress gateway may cache the old value for up to 5 minutes. A wrong new value
is not noticed until something new is cloned, for example for a new commit, so run one before you delete the old
token on GitHub.

To stop using a repository, remove its entry first: it is the fastest way to stop use. If the token leaked, start
with step 2 instead: whoever holds it does not need the gateway.

1. Remove its entry from your deployment file and run `make profile` as in step 4 of [Set up](#set-up). Once the
   gateway's filter has restarted with the new list, the gateway starts no new run on the private repository, and
   it refuses to continue a run made on it (`permission_denied`, nothing is sent). `list_sessions` no longer
   lists those runs. `list_runs` still does, without their repository.
2. Revoke the token on GitHub. If other entries use the same token, remove only this repository from the
   token's access.
3. Delete the Secret, if no other entry names it:

   ```sh
   .bin/kubectl --kubeconfig .kube/config --context kind-drydock -n kagent delete secret github-read-example
   ```

   From then on kagent refuses a new Agent within 5 seconds, with the reason
   `workspace credential Secret ... is missing or empty`.
4. Delete its per-request Agents, which hold the code. This lists them:

   ```sh
   .bin/kubectl --kubeconfig .kube/config --context kind-drydock -n kagent get agents.api.kagent.dev -o json |
     .bin/jq -r --arg url https://github.com/example-org/private-repo \
       '.items[] | select(any(.spec.workspace.repositories[]?; .url == $url)) | .metadata.name'
   ```

   Delete each with:

   ```sh
   .bin/kubectl --kubeconfig .kube/config --context kind-drydock -n kagent delete agents.api.kagent.dev <name>
   ```

Step 1 stops use through the gateway. It does not stop a turn that is already running. That turn goes on
sending code to the model provider until it ends or is stopped; deleting its Agent does not stop it either. The
caller who started it can try [`cancel_task`](orchestrator.md#stop-a-run). Nobody has tested that after the
repository was taken off the list. Step 1 erases nothing. The Agent, its copy of the code and the session
results stay until you delete them, the sweep removes them or they expire:

- A per-request Agent lives up to 24 hours (`orchestration.runMaxAgeHours`). The sweep runs only while the
  gateway's filter does.
- A session expires 25 hours after its last activity, and a session with an unfinished task does not expire. So
  the results of a session that was continued late in its Agent's life stay about 49 hours after the Agent was
  created.
- Results stay readable with `list_tasks` and `get_task` until the session expires. Deleting an Agent does not
  erase them.

Deleting only the Secret, with the entry still listed, does not stop use of what was copied:

- The Agent changes to not Ready within 5 seconds, but the kagent controller still starts new sessions on it,
  and they still hold the repository's files.
- A call that continues a session does not depend on the Secret. So by the gateway's code a continuation keeps
  working after the Secret is deleted. This is read from the source, not measured.
- A new run on the same commit answers `workspace_preparing` again and again, until the Secret is back or the
  Agent is gone.
- A new value stored under the same name makes the Agent Ready again within 5 seconds, with no new clone.

When you change the Secret name of an entry, a call that continues a run made before is refused with
`permission_denied`. A new run for the same caller, agent and commit finds an Agent that no longer matches and
answers `internal`. Delete that Agent, or wait for the sweep.

The same happens when you list a repository that was public. An Agent from before has no credential, so a new
run by the same caller on the same agent and commit answers `internal` until that Agent is deleted or swept.
Its existing sessions continue as before.

## What was verified, and what was not

Verified once, by hand, on a disposable kind cluster with a real private repository and a fine-grained token:

- GitHub accepts the stored value.
- An Agent without the credential does not start.
- The running agent's environment, processes, git configuration, files and memory-backed directories held no
  trace of the token, and neither did kagent's and Substrate's events, objects, logs and database.
- `github.com` is unreachable from the running agent.

The search did not cover process memory or compressed content, git objects included. The egress gateway holds
the value in memory, and the cluster's etcd holds the Secret.

Also measured by hand, with kagent 1.1.0 on a disposable kind cluster: what deleting the Secret and storing it
again do to an Agent that exists ([Rotate or revoke](#rotate-or-revoke)). The one exception is marked there.

CI has no such token, so it cannot repeat these checks. Repeat them by hand when kagent or Substrate is
bumped.

## Limits and risks

- **The code goes to the model provider** of the agent you run. In the cluster it stays with the Agent and its
  sessions: up to about 49 hours for a session continued late, and longer while a task is unfinished.
- **The gateway does not check the commit or the size** of a listed repository:
  `orchestration.maxRepositoryMiB` is not enforced. A wrong or unpushed commit, a missing Secret or an expired
  token shows to the caller only as a run that does not start in time (`workspace_failed` after
  `orchestration.runStartMinutes`, 5 by default; see [When a run does not start](#when-a-run-does-not-start)).
  While it has not started it holds a worker slot.
- **Removing an entry stops use and erases nothing.** Revoking does not take back code that was copied. See
  [Rotate or revoke](#rotate-or-revoke).
- **A full commit only.** `ref` is refused (`invalid_argument`).
- **One caller.** While the list is not empty, the chart refuses a second entry in
  `orchestration.allowedSubjects`. Whoever holds that identity can run on every listed repository.
- **The token is a long-lived credential in a cluster Secret.** A cluster administrator, the kagent
  controller, Substrate's credential provider, agentgateway's controller (it can read every Secret in the
  cluster) and Substrate's `ate-controller` (through its right to create Deployments) can read it. A read-only
  token, few repositories and a short expiry bound what it gives away.
- **The clone step holds the grant while it handles the repository's content.** A flaw in git there could
  reach every repository the token covers. One token and Secret for each repository narrows that to one.
- **The egress gateway's log records the owner and name** of each cloned repository.
- **A running agent can also reach `https://api.openai.com`** with kagent 1.1.1. drydock reaches its gateway
  through a model of provider type OpenAI, and kagent adds that provider's public host to the agent's network
  policy. No key is injected there, and no agent that can run on a private repository has a shell. kagent has fixed this upstream
  ([kagent-dev/kagent#3537](https://github.com/kagent-dev/kagent/pull/3537)); 1.1.1 does not have the fix.
- **Text in the repository can steer the agent.** A clean review is not an approval.
