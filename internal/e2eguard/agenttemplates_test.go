package e2eguard_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/e2eguard"
)

// TestUnownedAgentTemplates is the proof for TestKagentInstallsNoExampleAgents: an AgentTemplate passes
// only when the drydock release owns it, so a kagent example template still fails the check.
func TestUnownedAgentTemplates(t *testing.T) {
	template := func(namespace, name string, annotations map[string]string) map[string]any {
		meta := map[string]any{"name": name, "namespace": namespace}
		if annotations != nil {
			meta["annotations"] = annotations
		}
		return map[string]any{"kind": "AgentTemplate", "metadata": meta}
	}
	owned := map[string]string{"meta.helm.sh/release-name": "drydock", "meta.helm.sh/release-namespace": "drydock-inference"}
	tests := []struct {
		name  string
		items []map[string]any
		want  []string
	}{
		{"no template at all", nil, nil},
		{"the release's own templates", []map[string]any{template("kagent", "sample", owned), template("kagent", "triage", owned)}, nil},
		{"a kagent example template", []map[string]any{
			template("kagent", "sample", owned),
			template("kagent", "k8s-agent", map[string]string{"meta.helm.sh/release-name": "kagent", "meta.helm.sh/release-namespace": "kagent"}),
		}, []string{"kagent/k8s-agent"}},
		{"a template with no annotations", []map[string]any{template("kagent", "applied-by-hand", nil)}, []string{"kagent/applied-by-hand"}},
		{"the right release in another namespace", []map[string]any{
			template("kagent", "other", map[string]string{"meta.helm.sh/release-name": "drydock", "meta.helm.sh/release-namespace": "default"}),
		}, []string{"kagent/other"}},
		{"only the release name", []map[string]any{
			template("kagent", "partial", map[string]string{"meta.helm.sh/release-name": "drydock"}),
		}, []string{"kagent/partial"}},
		{"another release named alike", []map[string]any{
			template("kagent", "lookalike", map[string]string{"meta.helm.sh/release-name": "drydock-extra", "meta.helm.sh/release-namespace": "drydock-inference"}),
		}, []string{"kagent/lookalike"}},
		{"results are sorted across namespaces", []map[string]any{
			template("kagent", "b", nil), template("default", "z", nil), template("kagent", "a", nil),
		}, []string{"default/z", "kagent/a", "kagent/b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := json.Marshal(map[string]any{"kind": "List", "items": tt.items})
			require.NoError(t, err)
			got, err := e2eguard.UnownedAgentTemplatesIn(data, "drydock", "drydock-inference")
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("malformed input is an error", func(t *testing.T) {
		_, err := e2eguard.UnownedAgentTemplatesIn([]byte("not json"), "drydock", "drydock-inference")
		assert.Error(t, err)
	})
}
