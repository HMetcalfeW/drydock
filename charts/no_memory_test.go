package charts_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/mockllm"
)

// renderedHarnesses returns, sorted, the names of the Harnesses in docs and those whose
// spec.kagent.memory is set. It feeds the same checker the e2e suite runs on a live cluster.
func renderedHarnesses(t *testing.T, docs []rendered) (names, withMemory []string) {
	t.Helper()
	items := []object{}
	for _, d := range docs {
		if str(d.obj, "kind") == "Harness" {
			items = append(items, d.obj)
		}
	}
	list, err := json.Marshal(object{"items": items})
	require.NoError(t, err)
	names, err = mockllm.HarnessNames(list)
	require.NoError(t, err)
	withMemory, err = mockllm.HarnessesWithMemory(list)
	require.NoError(t, err)
	return names, withMemory
}

// TestNoRenderedHarnessHasMemory renders the chart under every profile, with the subscription and the
// orchestration switched on, and requires that no Harness it renders sets spec.kagent.memory: with
// memory on, kagent offers the model save_memory and load_memory and appends stored memories to the
// system instruction. The e2e suite checks the Harnesses installed in a cluster, which does not hold
// the subscription Harness unless the subscription is on.
func TestNoRenderedHarnessHasMemory(t *testing.T) {
	t.Parallel()
	type selection struct {
		name                string
		args                []string
		subscription, build bool
	}
	var selections []selection
	for _, c := range cases() {
		selections = append(selections, selection{c.name, c.args(), c.subscription, c.build})
	}
	selections = append(selections,
		selection{"mock-orchestration", decisionOrchestrationArgs(), false, false},
		selection{"mock-subscription-orchestration", append(decisionOrchestrationArgs(), subscriptionArgs()...), true, false},
		selection{"openrouter-subscription", append(openrouterArgs(), subscriptionArgs()...), true, false},
		selection{"bedrock-openrouter", bedrockCombinationArgs(), false, false},
		selection{"mock-orchestration-build", decisionBuildArgs(), false, true},
		selection{"mock-subscription-build", append(append(mockArgs(), subscriptionArgs()...), buildArgs()...), true, true},
	)
	for _, sel := range selections {
		t.Run(sel.name, func(t *testing.T) {
			t.Parallel()
			names, withMemory := renderedHarnesses(t, parseDocs(t, renderOK(t, sel.args...)))
			assert.Empty(t, withMemory, "kagent memory must stay off for every drydock agent")
			var want []string
			if sel.subscription {
				want = append(want, "claude-subscription")
			}
			if sel.build {
				want = append(want, buildName)
			}
			assert.ElementsMatch(t, want, names, "the subscription and build each render their Harness, or the check proves nothing")
		})
	}
}

func TestRenderedHarnessMemoryCheckFlagsMemory(t *testing.T) {
	t.Parallel()
	harness := func(name string, kagent object) rendered {
		spec := object{"substrate": object{"workerPoolRef": object{"name": "kagent-default"}}}
		if kagent != nil {
			spec["kagent"] = kagent
		}
		return rendered{obj: object{"apiVersion": "api.kagent.dev/v1alpha3", "kind": "Harness", "metadata": object{"name": name}, "spec": spec}}
	}
	other := rendered{obj: object{"kind": "ConfigMap", "metadata": object{"name": "cm"}, "spec": object{"kagent": object{"memory": object{}}}}}
	tests := []struct {
		name       string
		docs       []rendered
		wantNames  []string
		wantMemory []string
	}{
		{name: "no documents"},
		{name: "harness without kagent block", docs: []rendered{harness("a", nil)}, wantNames: []string{"a"}},
		{name: "memory unset", docs: []rendered{harness("a", object{"compaction": object{}})}, wantNames: []string{"a"}},
		{name: "memory null", docs: []rendered{harness("a", object{"memory": nil})}, wantNames: []string{"a"}},
		{
			name:       "memory set is flagged",
			docs:       []rendered{harness("b", object{"memory": object{"modelConfigRef": object{"name": "m"}}}), harness("a", nil)},
			wantNames:  []string{"a", "b"},
			wantMemory: []string{"b"},
		},
		{name: "only Harnesses count", docs: []rendered{other, harness("a", nil)}, wantNames: []string{"a"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			names, withMemory := renderedHarnesses(t, tc.docs)
			assert.ElementsMatch(t, tc.wantNames, names)
			assert.ElementsMatch(t, tc.wantMemory, withMemory)
		})
	}
}
