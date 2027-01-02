# install

This folder holds every pinned version, the checksums of the pinned tools, the kagent install configuration, and the generated records that the drift checks compare against. You edit these files when you bump a version or change how kagent or Agent Substrate installs. You do not edit the generated ones by hand.

To bump a version, follow [`AGENTS.md`](../AGENTS.md#versions). It lists the steps and the files that restate a pin.

## Pins and checksums

| File | What it is | Who reads it | How it changes |
|---|---|---|---|
| `versions.env` | The one place a version is set: Go, the tools, kind and its node image, Kubernetes, kagent, Agent Substrate, agentgateway, Gateway API, metrics-server (version, manifest sha256 and image digest), the image of kagent's bundled PostgreSQL, the RustFS and AWS CLI images and the registry image. Plain `KEY=VALUE` lines. | The `Makefile` includes it. `hack/lib.sh` reads it as data. `hack/check-versions.sh` (`make lint`) compares it with the files that restate a pin. | By hand. |
| `checksums.txt` | The sha256 of each pinned tool download on `darwin-arm64`, `linux-amd64` and `linux-arm64`. | `hack/tools.sh` (`make tools`) refuses a download that does not match. | By hand, then `hack/tools.sh --verify-all`. |
| `binaries.sha256` | The sha256 of each tool's binary inside those downloads, on every platform. | `trusted_tool` in `hack/lib.sh` runs `.bin/<tool>` only when it matches. `hack/tools.sh` (`make tools`) keeps `.bin/<tool>` only when it matches, and stops without this file. `make lint` checks it is complete and agrees with `checksums.txt`. `make drift` checks it against the real archives. | `hack/tools.sh --update-binaries`. |
| `oci-digests.txt` | The digest of each upstream chart and image of kagent and Agent Substrate, and of the two agentgateway charts, one `REFERENCE DIGEST` per line. A digest proves that the bytes are the ones recorded here, not that upstream was honest when they were recorded. The agentgateway images are pinned in `versions.env`. | `hack/install-kagent.sh`, `hack/install-gateway.sh`, `hack/crd-schemas.sh` and `hack/check-images.sh` read each chart by it, and `hack/install-kagent.sh` names the controller's and the worker's image by it. `make lint` checks that it lists exactly the pinned versions. `make drift` fails when a tag no longer points to it. | `hack/drift.sh --update-digests`. Find out why before you commit a digest that changed under the same tag. |

## kagent and Agent Substrate

| Path | What it is | Who reads it | How it changes |
|---|---|---|---|
| `kagent-config.yaml` | The configuration for the pinned `kagent` CLI: the default model provider, the image of the bundled PostgreSQL, the Agent Substrate version, and the values files below. | `hack/install-kagent.sh` (`make install`) and `hack/drift.sh`. `hack/check-versions.sh` checks that its Substrate version equals `SUBSTRATE_VERSION` and its PostgreSQL image `POSTGRES_IMAGE`. | By hand. |
| `values/kagent.yaml` | Helm values for the kagent release: lower CPU requests, and the controller authentication mode. | The `kagent` CLI, through `kagent-config.yaml`. | By hand, then `hack/drift.sh --update`. |
| `values/substrate.yaml` | Helm values for the Agent Substrate release: lower CPU requests, and the RustFS and AWS CLI images in place of the chart's own, which `hack/check-versions.sh` compares with `RUSTFS_IMAGE` and `AWSCLI_IMAGE`. | The `kagent` CLI, through `kagent-config.yaml`. | By hand, then `hack/drift.sh --update`. |
| `kagent-config-eks.yaml` | `kagent-config.yaml` for Amazon EKS: the same, plus `values/kagent-eks.yaml`. | `make install`, when `DRYDOCK_KAGENT_CONFIG` names it ([`docs/eks.md`](../docs/eks.md)). A test keeps it in step with `kagent-config.yaml`, and `hack/check-versions.sh` checks its Substrate version and PostgreSQL image too. | By hand. |
| `values/kagent-eks.yaml` | Helm values that put the sandbox worker pool on the labelled and tainted worker node. | The `kagent` CLI, through `kagent-config-eks.yaml`. | By hand. |
| `eks/storageclass.yaml` | The default StorageClass of an EKS cluster: encrypted gp3 volumes of the EBS CSI driver. | `hack/eks-setup.sh` (`make eks-setup`). | By hand. |
| [`kagent-export/`](kagent-export/README.md) | The dry-run export of what `kagent install` applies with the config above. | `make drift` regenerates it in a scratch directory and compares. | `hack/drift.sh --update`. Do not edit it. |

`make install` pulls the six kagent and Agent Substrate charts by digest, writes each Substrate image's
digest into its chart, adds the controller's and the worker's image to the values, and runs `kagent install`
from those local copies. It stops before it touches the cluster when a chart cannot be pulled by its digest,
has image lines it cannot pin, or would run an image by tag. On a cluster that already runs the stack, it first
deletes Substrate's Job `ate-system/rustfs-bucket-init` when the chart gives it another image than the Job has,
because a Job's template cannot be changed. The new Job creates the snapshot bucket only if it is missing.

With your own config (`DRYDOCK_KAGENT_CONFIG`, on an existing or disposable cluster):

- A `repository` is a place to pull the charts from by the same digests, such as an `oci://` mirror
  that copies upstream's charts unchanged. A mirror must serve TLS, also one on this host.
- A `version` must be the one in `versions.env`, or left out.
- Your values files replace `values/kagent.yaml`. The controller and worker images still come from
  `oci-digests.txt` unless your files name others.
- The PostgreSQL pin is not inherited: set `install.bundledPostgresImage` to `POSTGRES_IMAGE`, or the CLI's
  own image runs.
- Name every image of your own by digest. An image left by tag stops the install: name its digest, or turn
  its component off.

The controller authentication rules are in [`AGENTS.md`](../AGENTS.md#controller-authentication).

## Chart schemas

| Path | What it is | Who reads it | How it changes |
|---|---|---|---|
| `crd-schemas/` | JSON schemas of the custom resources that the chart renders, grouped by API group: `agentgateway.dev`, `api.kagent.dev` and `gateway.networking.k8s.io`. Descriptions and CEL rules are stripped, so they prove the shape only. | `hack/lint-chart.sh` (`make lint`) validates the rendered chart against them. `make drift` regenerates them from the pinned CRDs and compares. | `hack/crd-schemas.sh --update`. Add a new kind to `KINDS` in that script first. |
| `core-schemas/` | JSON schemas of the core Kubernetes kinds that the chart and the test data render, without their descriptions, from the `yannh/kubernetes-json-schema` commit that `versions.env` pins. `SOURCE` records the version and commit they were made from. | `hack/lint-chart.sh` validates the same renders against them, with no network. `make drift` downloads the originals and compares. | `hack/crd-schemas.sh --update`. Add a new kind to `CORE_KINDS` in that script and to `coreKinds` in `hack/crd_schemas_test.go` first. |

## Checks

`make lint` and `make drift` check these files. `make drift` needs network access.

```sh
make lint
make drift
```
