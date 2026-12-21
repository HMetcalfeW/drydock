# charts

This folder holds drydock's Helm chart and the Go tests that render it. `make profile` installs the chart. CI and `make test` run the tests.

Work here when you change a template, a value, the values schema, or a profile or persona overlay. The chart's own README lists what it installs: [`drydock/README.md`](drydock/README.md).

## What is here

| Path | What it is |
|---|---|
| [`drydock/`](drydock/README.md) | The chart: templates, default values, the strict values schema, and the profile and persona overlays. |
| `charts_test.go` | Renders the chart with `helm template` for each case and compares the output with its golden. The cases include the defaults, each profile, the `anthropic,openrouter` combination, subscription mode and private orchestration. The `bedrock,openrouter` combination has no golden: the test checks it against invariants instead. Also checks the schema is closed, that bad values are refused, that no template renders a Secret or uses `lookup` or `.Files`, and that the security objects are always present. |
| `personas_test.go` | Checks each overlay in `drydock/personas/`: one agent, named after the file, nothing else, and the prompt contract. |
| `orchestration_test.go` | Checks the private orchestration gateway objects, and that missing or wrong `orchestration` values fail. |
| `resilience_test.go` | Checks the `inference.timeouts` and `inference.retry` policy and its limits. |
| `reasoning_effort_test.go` | Checks `models.<n>.reasoningEffort`. The key renders into that model's `ModelConfig` for each provider type and changes no other object. Each level in kagent's list renders as the same string. The shipped levels (`high` on `claude-opus-5-5`, `xhigh` on four OpenRouter models) render on exactly those models under each selection and on no other ModelConfig. The `mock`, `anthropic` and `bedrock` profile files do not mention the key. An operator's level wins over a shipped one, and `null` (by `--set` or a last values file) removes a shipped level and changes nothing else. An absent key and `null` on a model without a level render exactly as before. The schema refuses the key where it has no effect. A bad value and any value but `null` on a decision model are refused with and without schema validation. The chart's list equals the one in `install/crd-schemas`. It uses the overlay `testdata/overlay/reasoning-effort.yaml`. |
| `general_purpose_test.go` | Checks the `general-fast` and `general-deep` overlays (agents on `deepseek-v4-1-flash` and `deepseek-v4-pro`): each renders one AgentTemplate and Agent under the openrouter selections and is refused without its model; an agent has no field for a model or a level; they reach the filter, the route and the admission policy only once named in `allowedAgents`. Also the variants an operator can declare with values alone (two model keys on one slug, and Claude names). |
| `security_audit_test.go` | Checks the `security-audit` overlay (a whole-repository auditor on `deepseek-v4-pro`): it renders one AgentTemplate and Agent under the openrouter selections and is refused with Helm's message without its model; its prompt holds the read-only, untrusted-evidence, budget, redaction and JSON-with-coverage contract, and a guard test shows each phrase and key is checked; it reaches the filter, the route and the admission policy only once named in `allowedAgents`. |
| `triage_test.go` | Checks the `triage` overlay and the ticket issue form in `.github/ISSUE_TEMPLATE/ticket.yml`. |
| `testdata/golden/` | One file per render case: the full `helm template` output. |
| `testdata/overlay/` | Synthetic values files that the tests and `hack/lint-chart.sh` layer on a profile, such as the stand-in for the private Bedrock values file. They hold no real account, Region or model ID. |

## Run the tests

The tests call the pinned `helm` from `.bin/`. Run `make tools` once, then put `.bin` first on `PATH`:

```sh
PATH="$PWD/.bin:$PATH" go test ./charts
```

A different `helm` version fails the tests with a message that names the pin. Pins are in [`install/versions.env`](../install/versions.env).

## Change a golden

Goldens change only through the test's `-update` flag. Run it with the pinned `helm` on `PATH`, then read the diff of `testdata/golden/` line by line before you commit.

```sh
PATH="$PWD/.bin:$PATH" go test ./charts -update
```

A file in `testdata/golden/` that no case names fails the test. Delete it by hand.

## Rules

The rules for the chart and its tests are in [`AGENTS.md`](../AGENTS.md#helm-chart).
