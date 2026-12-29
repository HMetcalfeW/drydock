# infra

Three OpenTofu modules, not Terraform. A person running drydock uses them through `make` targets. A
contributor changes them. CI checks all three without an AWS account.

| Module | Creates | Run it with |
|---|---|---|
| [`kind/`](kind) | The local kind cluster `drydock`. | `make up`, `make cluster`, `make down` |
| [`aws/bedrock/`](aws/bedrock) | The AWS side of the `bedrock` profile, in your own AWS account. | `make aws-plan`, `make aws-up`, `make aws-plan-destroy`, `make aws-down` |
| [`aws/eks/`](aws/eks) | An EKS cluster for drydock with its network, in your own AWS account. | `make eks-plan`, `make eks-up`, `make eks-plan-destroy`, `make eks-down` |

## kind

One root module that creates one kind cluster and writes its kubeconfig to `.kube/config` in the
repository. The node image is `KIND_NODE_IMAGE` from `install/versions.env`.

- `make cluster` runs `tofu init` and `tofu apply`. `make up` runs it as one step of the full stack.
- `make down` runs `tofu destroy`, then removes the local subscription-image registry and the host
  kubeconfig record.
- The module outputs `kubeconfig_path`, `context_name` and `endpoint`.
- The state is a local file that git ignores, because it holds the cluster's client key.

## aws/bedrock

One root module for the AWS account that serves the `bedrock` profile. It creates two IAM roles, three
IAM policies and one monthly budget with an action that blocks further model calls at the cap. It
creates no IAM user and no access key. The inputs, the objects and the removal steps are in
[`docs/aws-bootstrap.md`](../docs/aws-bootstrap.md).

- `aws.tfvars.example` is the template for your private inputs.
- `tests/` holds the mocked `tofu test` files. They need no credentials.
- `hack/aws.sh` runs the four targets, and they need `AWS_PROFILE`.
- `make aws-plan` and `make aws-plan-destroy` save a plan and print its sha256. They apply nothing.
- `make aws-up` and `make aws-down` apply only the plan that was saved. Each asks for that plan's
  sha256 on the terminal, and you type it. An environment variable, a pipe or a file does not count.
  With no terminal the command refuses.
- The state, your `aws.tfvars`, the saved plans and OpenTofu's data directory live in
  `<your home directory>/.config/drydock`. Nothing from your account enters the repository.
- The four targets run the module as git tracks it at HEAD, so commit a module change before you run
  `make aws-plan`.

## aws/eks

One root module for a cluster that runs drydock on Amazon EKS: a network of its own, the cluster, one
node for the system and nodes for the sandboxes, the EKS add-ons, and the two roles that an operator and
a caller sign in with. It creates no IAM user and no access key. The cluster, its nodes, its NAT gateway
and its disks cost money for as long as they exist.

- `eks.tfvars.example` is the template for your private inputs, `eks.tfvars`.
- `make eks-plan`, `make eks-up`, `make eks-plan-destroy` and `make eks-down` work like the four Bedrock
  targets above, with the same guards. This module's inputs, state and saved plans are files of its own in
  the same private directory, so neither module can apply the other's plan by mistake.
- `hack/aws.sh eks output trust` and `hack/aws.sh eks output caller_trust` print those outputs of the state.
- `make eks-setup` adds the default StorageClass to the cluster, and `make eks-scan` lists what a destroyed
  cluster left behind. Neither runs OpenTofu.

The whole path, with the IAM policies it needs, is in [`docs/eks.md`](../docs/eks.md). The module has not been
applied to a real account.

## Checks

`make lint` checks the formatting, validity and style of every module. `hack/aws.sh lint` does the AWS
modules' part. `make test` runs the mocked tests of both AWS modules with `hack/aws.sh test`. Neither
reaches AWS.

## Rules

- Versions and how to bump them: [`AGENTS.md#versions`](../AGENTS.md#versions). Each module pins
  OpenTofu and its provider in `versions.tf`, and `.terraform.lock.hcl` locks the provider.
- The gates: [`AGENTS.md#gates`](../AGENTS.md#gates).
- How `hack/aws.sh` handles credentials: [`AGENTS.md#no-secrets`](../AGENTS.md#no-secrets).
