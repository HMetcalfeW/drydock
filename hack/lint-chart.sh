#!/usr/bin/env bash
# PLACEHOLDER: replaced at merge by the real hack/lint-chart.sh. Runs what `make lint` ran inline.
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

cd "$ROOT" || exit 1
chart=charts/drydock
helm lint --strict "$chart"
for f in "$chart"/profiles/*.yaml; do
  echo "helm lint --strict $chart -f $f"
  helm lint --strict "$chart" -f "$f"
done
go tool kubeconform -strict -ignore-missing-schemas -kubernetes-version 1.37.0 -summary charts/testdata/golden test/e2e/testdata
