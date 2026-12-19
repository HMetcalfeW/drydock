# install

This folder holds every pinned version, the checksums of the pinned tools, the kagent install configuration, and the generated records that the drift checks compare against. You edit these files when you bump a version or change how kagent or Agent Substrate installs. You do not edit the generated ones by hand.

To bump a version, follow [`AGENTS.md`](../AGENTS.md#versions). It lists the steps and the files that restate a pin.

## Pins and checksums

| File | What it is | Who reads it | How it changes |
|---|---|---|---|
| `versions.env` | The one place a version is set: Go, the tools, kind and its node image, Kubernetes, kagent, Agent Substrate, agentgateway, Gateway API, metrics-server (version, manifest sha256 and image digest) and the registry image. Plain `KEY=VALUE` lines. | The `Makefile` includes it. `hack/lib.sh` reads it as data. `hack/check-versions.sh` (`make lint`) compares it with the files that restate a pin. | By hand. |
| `checksums.txt` | The sha256 of each pinned tool download on `darwin-arm64`, `linux-amd64` and `linux-arm64`. | `hack/tools.sh` (`make tools`) refuses a download that does not match. | By hand, then `hack/tools.sh --verify-all`. |
| `binaries.sha256` | The sha256 of each tool's binary inside those downloads, on every platform. | `trusted_tool` in `hack/lib.sh` runs `.bin/<tool>` only when it matches. `make lint` checks it is complete and agrees with `checksums.txt`. `make drift` checks it against the real archives. | `hack/tools.sh --update-binaries`. |

## kagent and Agent Substrate

| Path | What it is | Who reads it | How it changes |
|---|---|---|---|
| `kagent-config.yaml` | The configuration for the pinned `kagent` CLI: the default model provider, the Agent Substrate version, and the values files below. | `hack/install-kagent.sh` (`make install`) and `hack/drift.sh`. `hack/check-versions.sh` checks that its Substrate version equals `SUBSTRATE_VERSION`. | By hand. |
| `values/kagent.yaml` | Helm values for the kagent release: lower CPU requests, and the controller authentication mode. | The `kagent` CLI, through `kagent-config.yaml`. | By hand, then `hack/drift.sh --update`. |
| `values/substrate.yaml` | Helm values for the Agent Substrate release: lower CPU requests. | The `kagent` CLI, through `kagent-config.yaml`. | By hand, then `hack/drift.sh --update`. |
| [`kagent-export/`](kagent-export/README.md) | The dry-run export of what `kagent install` applies with the config above. | `make drift` regenerates it in a scratch directory and compares. | `hack/drift.sh --update`. Do not edit it. |

The controller authentication rules are in [`AGENTS.md`](../AGENTS.md#controller-authentication).

## Chart schemas

| Path | What it is | Who reads it | How it changes |
|---|---|---|---|
| `crd-schemas/` | JSON schemas of the custom resources that the chart renders, grouped by API group: `agentgateway.dev`, `api.kagent.dev` and `gateway.networking.k8s.io`. Descriptions and CEL rules are stripped, so they prove the shape only. | `hack/lint-chart.sh` (`make lint`) validates the rendered chart against them. `make drift` regenerates them from the pinned CRDs and compares. | `hack/crd-schemas.sh --update`. Add a new kind to `KINDS` in that script first. |

## Checks

`make lint` and `make drift` check these files. `make drift` needs network access.

```sh
make lint
make drift
```
