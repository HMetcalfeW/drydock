# Sign in to an Amazon EKS cluster

drydock's scripts can work on an EKS cluster that you already have. You describe the cluster and an IAM role in a
trust file. The scripts then sign in with your own AWS profile through the `aws` command. No long-lived
credential is stored, and you give them no kubeconfig.

**Not yet tried against EKS.** The tests cover the file checks, the kubeconfig that is written and the refusals,
with a stand-in for `aws` and for the cluster. No test has signed in to a real one.

## What you need

- The AWS CLI, 2.9.0 or newer, in `/opt/homebrew/bin`, `/usr/local/bin` or `/usr/bin`, and a profile you can sign
  in with.
- That profile in `~/.aws/config`. drydock's scripts do not read `~/.aws/credentials`, where `aws configure` puts
  access keys, so a profile that exists only there is not seen. If your profile keeps its keys there, move them to
  its `[profile <name>]` section in `~/.aws/config`. That file then holds a secret: set its mode to 600, and keep it
  out of a dotfiles repository.
- No AWS CLI alias that replaces the `eks` command. The scripts refuse an alias file (`~/.aws/cli/alias`) that does.
- An IAM role that your profile may assume, and an EKS access entry that gives this role administrator rights in
  the cluster. Leave the access entry's user name at its default: the scripts expect the cluster to report the
  role itself.
- Network access from your computer to the cluster's API endpoint.

## Write the trust file

For `DRYDOCK_PLATFORM=existing` the file is `~/.config/drydock/cluster-trust.json`. It must be yours, a regular
file with mode 0600, outside every git repository.

```json
{
  "api_server": "https://<32 hex characters>.<two to four characters>.<region>.eks.amazonaws.com",
  "api_ca_sha256": "<sha256 of the decoded certificate authority data, 64 lowercase hex characters>",
  "eks": {
    "cluster_name": "<cluster name>",
    "region": "<region>",
    "role_arn": "arn:aws:iam::<account ID>:role/<role name>",
    "aws_profile": "<your AWS profile>",
    "certificate_authority_data": "<the cluster's certificate authority data, base64>"
  }
}
```

`aws eks describe-cluster` prints the endpoint and the certificate authority data. The `eks` object takes exactly
those five keys, and all are required. A cluster name is 1 to 100 characters: a letter or digit first, then
letters, digits, hyphens and underscores. The role must have no path. Only endpoints and role ARNs of the forms
shown work, so clusters in the China and GovCloud partitions are refused.

Leave `DRYDOCK_KUBECONFIG` unset. A trust file with an `eks` object and a kubeconfig together are refused.

For `DRYDOCK_PLATFORM=disposable`, `DRYDOCK_DISPOSABLE_TRUST_FILE` names a file with the same content and one more
key, `cluster_uid`. `DRYDOCK_DISPOSABLE_TRUST_SHA256` is the sha256 of that file. The cluster must hold the ConfigMap
`kube-system/drydock-e2e-disposable` with `mode: disposable` and the same `cluster_uid`.

## Check it

Sign in to AWS first, for example with `aws sso login --profile <your AWS profile>`. Then run:

```sh
DRYDOCK_PLATFORM=existing make cluster-check
```

It changes nothing. [What `make cluster-check` says about your cluster](deployment.md#what-make-cluster-check-says-about-your-cluster)
explains the last lines of its answer.

Before any other request, every script that uses the cluster asks it who you are (`kubectl auth whoami`) and stops
unless the answer is the role in the trust file.

| Message | What to do |
|---|---|
| `the AWS sign-in for profile ... is missing or has lapsed` | Sign in again and rerun. The script asks before it changes anything in the cluster |
| `kubectl: aws: [ERROR]: The config profile (...) could not be found` | Check `aws_profile`, and that the profile is in `~/.aws/config`. A profile that is only in `~/.aws/credentials` is not seen |
| `the cluster sees this sign-in as another identity than the trusted role` | Check `role_arn`, and that the role's access entry sets no user name of its own |
| `api_server is not an EKS endpoint of the region in eks.region` | Copy the endpoint again, and check `region` |
| `eks.certificate_authority_data does not match api_ca_sha256` | Compute the sha256 of the decoded data, not of the base64 text |

Later errors are printed as `kubectl` and `helm` write them and can name the role and the account, so read them
before you paste them anywhere. `make diag` removes the account ID from the ARNs and ECR registry hosts in its report,
but not the role name.

## Where the token goes

`kubectl`, `helm` and the `kagent` installer run `aws eks get-token` themselves and keep the token in memory. drydock never reads, stores or
passes on a token. The kubeconfig that tells them to do this is written to a private temporary directory and
removed when the script ends. [The threat model](threat-model.md) and "No secrets" in [`AGENTS.md`](../AGENTS.md)
say what these scripts trust.
