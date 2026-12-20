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

const exampleHostDropped = "      - azure\n"

func exampleDeploymentPath() string {
	return filepath.Join(repoDir, "examples", "openrouter-deployment.yaml")
}

func readExampleDeployment(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(exampleDeploymentPath())
	require.NoError(t, err)
	return string(data)
}

// differingDocs returns the identities of the documents that are in only one render or differ between two.
func differingDocs(t *testing.T, a, b string) []string {
	t.Helper()
	index := func(text string) map[string]object {
		m := map[string]object{}
		for _, d := range parseDocs(t, text) {
			m[identity(d.obj)] = d.obj
		}
		return m
	}
	left, right := index(a), index(b)
	var out []string
	for id, doc := range left {
		if other, ok := right[id]; !ok || !assert.ObjectsAreEqual(doc, other) {
			out = append(out, id)
		}
	}
	for id := range right {
		if _, ok := left[id]; !ok {
			out = append(out, id)
		}
	}
	return out
}

// TestExampleDeployment proves examples/openrouter-deployment.yaml carries the data of the openrouter
// profile: passing it on top of the profile changes nothing in the render.
func TestExampleDeployment(t *testing.T) {
	t.Parallel()
	example := exampleDeploymentPath()

	t.Run("render is identical with and without the example", func(t *testing.T) {
		t.Parallel()
		want := renderOK(t, "-f", overlay("openrouter"))
		got := renderOK(t, "-f", overlay("openrouter"), "-f", example)
		assert.Equal(t, want, got)
	})

	t.Run("anthropic,openrouter differs only in the sample agent's model", func(t *testing.T) {
		t.Parallel()
		base := []string{"-f", overlay("openrouter"), "-f", overlay("anthropic")}
		want := renderOK(t, base...)
		got := renderOK(t, append(base, "-f", example)...)
		// anthropic.yaml returns sample to Opus after openrouter.yaml moved it; the example, applied last,
		// puts it back on DeepSeek.
		assert.Equal(t, []string{"api.kagent.dev/v1alpha3|Agent|kagent|sample"}, differingDocs(t, want, got))
		wantSample := named(t, parseDocs(t, want), "Agent", "sample")
		gotSample := named(t, parseDocs(t, got), "Agent", "sample")
		assert.Equal(t, "claude-opus-5-5", str(wantSample, "spec", "template", "inline", "modelConfig", "name"))
		assert.Equal(t, "deepseek-v4-1-flash", str(gotSample, "spec", "template", "inline", "modelConfig", "name"))
	})

	t.Run("a render with a host removed is not identical", func(t *testing.T) {
		t.Parallel()
		text := readExampleDeployment(t)
		require.Contains(t, text, exampleHostDropped)
		broken := valuesFile(t, strings.Replace(text, exampleHostDropped, "", 1))
		want := renderOK(t, "-f", overlay("openrouter"))
		got := renderOK(t, "-f", overlay("openrouter"), "-f", broken)
		assert.NotEqual(t, want, got)
	})
}

// wiringOnlyProfile is what profiles/openrouter.yaml holds besides the deployment choices: the provider
// type, the Secret reference and the three Claude names pinned to the mock.
const wiringOnlyProfile = `providers:
  openrouter:
    type: openrouter
    secretRef:
      name: openrouter-api-key
models:
  claude-opus-5-5:
    provider: mock
  claude-sonnet-5-5:
    provider: mock
  claude-haiku-5-5:
    provider: mock
`

// TestExampleDeploymentIsComplete proves the example holds every deployment choice: the wiring alone plus
// the example renders exactly what the whole openrouter profile renders. Maps merge, so the test that adds
// the example to the full profile cannot see a missing entry; this one can.
func TestExampleDeploymentIsComplete(t *testing.T) {
	t.Parallel()
	example := readExampleDeployment(t)
	want := renderOK(t, "-f", overlay("openrouter"))

	cases := []struct {
		name     string
		mutate   func(string) string
		wantSame bool
	}{
		{name: "the shipped example", mutate: func(s string) string { return s }, wantSame: true},
		{
			name:   "without the minimax-m4 model",
			mutate: func(s string) string { return strings.Replace(s, "  minimax-m4:\n    provider: openrouter\n", "", 1) },
		},
		{
			name:   "without the minimax-m4 slug",
			mutate: func(s string) string { return strings.Replace(s, "      minimax-m4: minimax/minimax-m4\n", "", 1) },
		},
		{
			name: "without the xhigh level on deepseek-v4-pro",
			mutate: func(s string) string {
				return strings.Replace(s, "  deepseek-v4-pro:\n    provider: openrouter\n    reasoningEffort: xhigh\n",
					"  deepseek-v4-pro:\n    provider: openrouter\n", 1)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			text := tc.mutate(example)
			if !tc.wantSame {
				require.NotEqual(t, example, text, "the mutation must change the example")
			}
			wiring := valuesFile(t, wiringOnlyProfile)
			res := helmTemplate(t, "-f", wiring, "-f", valuesFile(t, text))
			if tc.wantSame {
				require.Equal(t, 0, res.exit, res.stderr)
				assert.Equal(t, want, res.stdout)
				return
			}
			// A refused render (for example a model with no slug) also proves the check bites.
			assert.True(t, res.exit != 0 || res.stdout != want, "the render must not match the full profile")
		})
	}
}

// TestExampleDeploymentHoldsNoWiring checks the example holds deployment choices only: provider types and
// Secret references stay in the profile files.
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
