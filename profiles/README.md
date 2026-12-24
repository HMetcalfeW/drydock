# profiles

This folder holds the helpers that write inference credentials into Kubernetes Secrets, and their tests. It does not hold the chart's profile overlays. Those are in [`charts/drydock/profiles/`](../charts/drydock/README.md#profiles). A profile overlay is provider wiring only (the provider type, the Secret a helper here writes, and for a Claude backend the three Claude names), and your own models, hosts, levels and agents go in a deployment file ([`docs/deployment.md`](../docs/deployment.md)).

The chart never creates a Secret. It names one, and a helper here creates it before Helm runs, unless the run keeps one that is already there (see the table). You do not run the helpers yourself in normal use. `hack/profile.sh` calls them.

## Helpers

| Script | Writes | Called by |
|---|---|---|
| `secrets/k8s/put-secret.sh NAMESPACE NAME KEY ENVVAR` | The Secret `NAME` with one key `KEY`, from the secret `ENVVAR`. Used for `anthropic-api-key` and `openrouter-api-key`, both with key `Authorization`. | `hack/profile.sh`, once for each of those two keys that the run stores: off CI a key whose Secret is missing, or every key of the selection with `--rotate-keys`; in CI every key of the selection. |
| `secrets/k8s/put-aws-secret.sh NAMESPACE NAME` | The Secret `NAME` with the keys `accessKey`, `secretKey` and `sessionToken`, from `aws sts assume-role` on a workstation and from the AWS session variables in CI. It accepts only temporary credentials. | `hack/profile.sh bedrock`, and `make bedrock-credentials`. |

`hack/profile.sh` runs the helpers after it creates the namespace and before `helm upgrade --install`. If a store fails, the run stops and the Helm release is unchanged.

On a workstation the Bedrock helper uses your AWS sign-in and takes nothing from the keyring. It exits with status 2, and writes nothing, when it cannot assume the invoke role. See [`docs/bedrock.md`](../docs/bedrock.md#credentials).

## How a secret travels

Each helper reads its own secret. In CI it comes from the environment. On a workstation, `put-secret.sh` reads the OS keyring and `put-aws-secret.sh` the output of `aws`. It passes the value to the verified `kubectl` on standard input, and applies the Secret with server-side apply. The value is never in an argument, a file, a log line or the environment of a child process. The rules and the threat model are in [`AGENTS.md`](../AGENTS.md#no-secrets).

## Tests

`profiles_test.go` copies the scripts into a scratch repository and runs `put-secret.sh`, `put-aws-secret.sh` and `hack/profile.sh` against a stub `kubectl` and a stub `helm`. The tests check what each stub received, including that no secret value appears in any argument or output.

```sh
go test ./profiles
```
