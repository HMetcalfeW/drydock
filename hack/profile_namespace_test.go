package hack_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// inferenceNamespace is the Namespace drydock-inference as the scripts apply it: the name, the label that
// enforces the restricted Pod Security Standard, and nothing else.
func inferenceNamespace() map[string]any {
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata": map[string]any{
			"name":   "drydock-inference",
			"labels": map[string]any{"pod-security.kubernetes.io/enforce": "restricted"},
		},
	}
}

// profileNamespaceManifest runs profile.sh and returns the Namespace manifest it applied, without the text AFTER
// that later applies of the same run add. It also checks that the apply is server-side and precedes the upgrade.
func profileNamespaceManifest(t *testing.T, selection string, secrets map[string]string, after string) string {
	t.Helper()
	f := keyringProfile(t, "linux", secrets)
	res := f.run(t, "profile.sh", []string{selection})
	require.Equal(t, 0, res.code, res.stderr)

	calls := f.calls(t)
	applyAt := slices.Index(calls, "kubectl\tapply\t--server-side\t-f\t-")
	upgradeAt := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "helm\tupgrade\t") })
	require.GreaterOrEqual(t, applyAt, 0, "no server-side apply from standard input: %v", calls)
	require.GreaterOrEqual(t, upgradeAt, 0, "no helm upgrade: %v", calls)
	assert.Less(t, applyAt, upgradeAt, "the Namespace is applied before Helm")

	applied, err := os.ReadFile(filepath.Join(f.rec, "apply.stdin"))
	require.NoError(t, err)
	manifest, found := strings.CutSuffix(string(applied), after)
	require.True(t, found, "the applies after the Namespace: %q", applied)
	return manifest
}

func TestProfileNamespace(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, selection string
		secrets         map[string]string
		after           string
	}{
		{name: "mock", selection: "mock"},
		{
			name: "a selection that stores a key", selection: "anthropic",
			secrets: map[string]string{"ANTHROPIC_API_KEY": keyringSecret}, after: "kind: Secret\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name+" applies the name and the label", func(t *testing.T) {
			t.Parallel()
			var doc map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(profileNamespaceManifest(t, tc.selection, tc.secrets, tc.after)), &doc))
			assert.Equal(t, inferenceNamespace(), doc)
		})
	}

	// One field manager applies both, so a difference between them would be undone by whichever script ran last.
	t.Run("the manifest is byte for byte the one of install-gateway.sh", func(t *testing.T) {
		t.Parallel()
		gateway, _ := installGatewayFixture(t)
		res := gateway.run(t, "install-gateway.sh", nil)
		require.Equal(t, 0, res.code, res.stderr)
		// The second Namespace it applies; TestInstallGateway pins the order.
		want, err := os.ReadFile(filepath.Join(gateway.rec, "ns-2.yaml"))
		require.NoError(t, err)
		require.Contains(t, string(want), "name: drydock-inference\n")

		assert.Equal(t, string(want), profileNamespaceManifest(t, "mock", nil, ""))
	})
}
