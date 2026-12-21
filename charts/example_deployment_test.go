package charts_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func exampleDeploymentPath() string {
	return filepath.Join(repoDir, "examples", "openrouter-deployment.yaml")
}

func readExampleDeployment(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(exampleDeploymentPath())
	require.NoError(t, err)
	return string(data)
}

// TestExampleDeploymentHoldsNoWiring checks the example holds deployment choices only: provider types and
// Secret references stay in the profile files. The goldens of the openrouter selections pin what the
// profile with the example renders.
func TestExampleDeploymentHoldsNoWiring(t *testing.T) {
	t.Parallel()
	valid := readExampleDeployment(t)
	cases := []struct {
		name    string
		text    string
		wantBad []string
	}{
		{name: "the shipped example", text: valid},
		{
			name:    "a provider type",
			text:    strings.Replace(valid, "  openrouter:\n", "  openrouter:\n    type: openrouter\n", 1),
			wantBad: []string{"providers.openrouter.type"},
		},
		{
			name:    "a secretRef",
			text:    strings.Replace(valid, "  openrouter:\n", "  openrouter:\n    secretRef:\n      name: x\n", 1),
			wantBad: []string{"providers.openrouter.secretRef"},
		},
		{
			name:    "a provider on a Claude name",
			text:    strings.Replace(valid, "  claude-opus-5-5:\n", "  claude-opus-5-5:\n    provider: mock\n", 1),
			wantBad: []string{"models.claude-opus-5-5.provider"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.ElementsMatch(t, tc.wantBad, wiringIn(t, tc.text))
		})
	}
}

// wiringIn lists the wiring keys a deployment file holds.
func wiringIn(t *testing.T, text string) []string {
	t.Helper()
	var doc struct {
		Providers map[string]map[string]any `json:"providers"`
		Models    map[string]map[string]any `json:"models"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(text), &doc))
	var bad []string
	for name, p := range doc.Providers {
		for _, key := range []string{"type", "secretRef"} {
			if _, ok := p[key]; ok {
				bad = append(bad, "providers."+name+"."+key)
			}
		}
	}
	for name, m := range doc.Models {
		if _, ok := m["provider"]; ok && strings.HasPrefix(name, "claude-") {
			bad = append(bad, "models."+name+".provider")
		}
	}
	return bad
}
