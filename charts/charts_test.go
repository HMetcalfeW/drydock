package charts_test

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

var update = flag.Bool("update", false, "rewrite charts/testdata/golden from the current templates")

const (
	releaseNS = "drydock-inference"
	// testImage is the digest-pinned subscription image every subscription case renders with.
	testImage = "registry.test:5000/drydock/claude-subscription@sha256:" +
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

type object = map[string]any

// rendered is one document of `helm template` output and the template file it came from.
type rendered struct {
	source string
	obj    object
}

type helmResult struct {
	stdout string
	stderr string
	exit   int
}

var (
	chartDir  = mustAbs("drydock")
	goldenDir = mustAbs(filepath.Join("testdata", "golden"))
	repoDir   = mustAbs("..")

	helmOnce sync.Once
	helmPath string
	helmErr  error

	docSplit  = regexp.MustCompile(`(?m)^---[ \t]*$`)
	sourceRe  = regexp.MustCompile(`(?m)^# Source: (\S+)$`)
	secretRe  = regexp.MustCompile(`(?m)^\s*kind:\s*"?Secret"?\s*$`)
	lookupRe  = regexp.MustCompile(`\blookup\b`)
	filesRe   = regexp.MustCompile(`\.Files\b`)
	actionRe  = regexp.MustCompile(`\{\{.*?\}\}`)
	tokenLike = regexp.MustCompile(`sk-[A-Za-z0-9_-]{8,}|sk-ant-|[A-Za-z0-9_+/=-]{40,}`)
)

func mustAbs(rel string) string {
	abs, err := filepath.Abs(rel)
	if err != nil {
		panic(err)
	}
	return abs
}

// pinnedHelmVersion reads HELM_VERSION from install/versions.env.
func pinnedHelmVersion() (string, error) {
	data, err := os.ReadFile(filepath.Join(repoDir, "install", "versions.env")) //nolint:gosec // repo file
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "HELM_VERSION="); ok {
			return strings.TrimSpace(v), nil
		}
	}
	return "", errors.New("HELM_VERSION is not set in install/versions.env")
}

// requireHelm finds helm on PATH and insists it is the pinned version, so goldens always come from
// the same binary.
func requireHelm(t *testing.T) string {
	t.Helper()
	helmOnce.Do(func() {
		want, err := pinnedHelmVersion()
		if err != nil {
			helmErr = err
			return
		}
		path, err := exec.LookPath("helm")
		if err != nil {
			helmErr = errors.New("helm is not on PATH: run make tools; use make test")
			return
		}
		out, err := exec.CommandContext(t.Context(), path, "version", "--short").Output() //nolint:gosec // helm found on PATH
		if err != nil {
			helmErr = err
			return
		}
		if !strings.HasPrefix(strings.TrimSpace(string(out)), "v"+want) {
			helmErr = errors.New("helm is " + strings.TrimSpace(string(out)) + ", want v" + want + ": run make tools; use make test")
			return
		}
		helmPath = path
	})
	require.NoError(t, helmErr)
	return helmPath
}

// helmTemplate renders the chart as release drydock in the release namespace; later args win.
func helmTemplate(t *testing.T, args ...string) helmResult {
	t.Helper()
	helm := requireHelm(t)
	full := append([]string{"template", "drydock", chartDir, "--namespace", releaseNS}, args...)
	cmd := exec.CommandContext(t.Context(), helm, full...) //nolint:gosec // pinned helm, fixed chart path
	home := t.TempDir()
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"HELM_CACHE_HOME=" + t.TempDir(),
		"HELM_CONFIG_HOME=" + t.TempDir(),
		"HELM_DATA_HOME=" + t.TempDir(),
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	res := helmResult{}
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr, "helm did not start")
		res.exit = exitErr.ExitCode()
	}
	res.stdout = stdout.String()
	res.stderr = stderr.String()
	return res
}

func overlay(name string) string {
	return filepath.Join(chartDir, "profiles", name+".yaml")
}

// fixture is a synthetic values overlay under charts/testdata/overlay, standing in for the private file.
func fixture(name string) string {
	return filepath.Join(chartDir, "..", "testdata", "overlay", name+".yaml")
}

// valuesFile writes YAML values to a temp file and returns its path.
func valuesFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "values.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

// parseDocs splits multi-document YAML and drops documents with no object (comments only).
func parseDocs(t *testing.T, text string) []rendered {
	t.Helper()
	var out []rendered
	for _, part := range docSplit.Split(text, -1) {
		var obj object
		require.NoError(t, yaml.Unmarshal([]byte(part), &obj), part)
		if len(obj) == 0 {
			continue
		}
		source := ""
		if m := sourceRe.FindStringSubmatch(part); m != nil {
			source = m[1]
		}
		out = append(out, rendered{source: source, obj: obj})
	}
	return out
}

func str(o object, path ...string) string {
	var cur any = o
	for _, p := range path {
		m, ok := cur.(object)
		if !ok {
			return ""
		}
		cur = m[p]
	}
	s, _ := cur.(string)
	return s
}

func identity(o object) string {
	return strings.Join([]string{
		str(o, "apiVersion"), str(o, "kind"), str(o, "metadata", "namespace"), str(o, "metadata", "name"),
	}, "|")
}

func ofKind(docs []rendered, kind string) []rendered {
	var out []rendered
	for _, d := range docs {
		if str(d.obj, "kind") == kind {
			out = append(out, d)
		}
	}
	return out
}

func named(t *testing.T, docs []rendered, kind, name string) object {
	t.Helper()
	for _, d := range ofKind(docs, kind) {
		if str(d.obj, "metadata", "name") == name {
			return d.obj
		}
	}
	require.Failf(t, "object missing", "%s %s", kind, name)
	return nil
}

// at walks nested maps and slices by key or index and fails the test when the path is absent.
func at(t *testing.T, doc any, path ...any) any {
	t.Helper()
	cur := doc
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, ok := cur.(map[string]any)
			require.True(t, ok, "path %v: %v is not a map", path, cur)
			cur, ok = m[k]
			require.True(t, ok, "path %v: missing %q", path, k)
		case int:
			l, ok := cur.([]any)
			require.True(t, ok && k < len(l), "path %v: no index %d", path, k)
			cur = l[k]
		}
	}
	return cur
}

// collectStrings collects every string value in doc.
func collectStrings(doc any) []string {
	switch v := doc.(type) {
	case string:
		return []string{v}
	case map[string]any:
		var out []string
		for _, e := range v {
			out = append(out, collectStrings(e)...)
		}
		return out
	case []any:
		var out []string
		for _, e := range v {
			out = append(out, collectStrings(e)...)
		}
		return out
	}
	return nil
}

// hasKey reports whether any map under doc has the key.
func hasKey(doc any, key string) bool {
	switch v := doc.(type) {
	case map[string]any:
		for k, e := range v {
			if k == key || hasKey(e, key) {
				return true
			}
		}
	case []any:
		for _, e := range v {
			if hasKey(e, key) {
				return true
			}
		}
	}
	return false
}

// emptySelector reports whether a podSelector or namespaceSelector anywhere under doc is empty,
// which a NetworkPolicy reads as "every pod" or "every namespace".
func emptySelector(doc any) bool {
	switch v := doc.(type) {
	case map[string]any:
		for k, e := range v {
			if k == "podSelector" || k == "namespaceSelector" {
				if m, ok := e.(map[string]any); ok && len(m) == 0 {
					return true
				}
			}
			if emptySelector(e) {
				return true
			}
		}
	case []any:
		for _, e := range v {
			if emptySelector(e) {
				return true
			}
		}
	}
	return false
}

// renderCase is one golden case: a values selection and what its render must contain.
type renderCase struct {
	name    string
	args    func() []string
	objects int
	// models maps each model to the provider type that serves it.
	models       map[string]string
	subscription bool
	// bedrockURL is the baseURL every bedrock model must carry; empty means none.
	bedrockURL string
}

var allModels = []string{"claude-haiku-5-5", "claude-opus-5-5", "claude-sonnet-5-5"}

func uniform(providerType string) map[string]string {
	m := map[string]string{}
	for _, name := range allModels {
		m[name] = providerType
	}
	return m
}

func subscriptionArgs() []string {
	return []string{"--set", "subscription.enabled=true", "--set-string", "subscription.image=" + testImage}
}

func reviewArgs() []string {
	return []string{"-f", filepath.Join(chartDir, "personas", "review.yaml")}
}

func orchestrationArgs() []string {
	return append(reviewArgs(), "-f", fixture("orchestration"))
}

const (
	fixtureRegion     = "us-east-1"
	fixtureMockURL    = "http://mock-llm.drydock-inference.svc.cluster.local:8080"
	bedrockSecretName = "bedrock-credentials" //nolint:gosec // the name of a Secret, not a credential
)

// fixtureModelID is the synthetic upstream ID the fixtures give a drydock model name.
func fixtureModelID(name string) string {
	family := strings.Split(strings.TrimPrefix(name, "claude-"), "-")[0]
	return "us.anthropic.claude-example-" + family + "-v1:0"
}

func cases() []renderCase {
	anthropic := func() []string { return []string{"-f", overlay("anthropic")} }
	bedrock := func() []string { return []string{"-f", overlay("bedrock"), "-f", fixture("bedrock")} }
	bedrockMock := func() []string {
		return []string{"-f", overlay("bedrock"), "-f", fixture("bedrock-mock-endpoint")}
	}
	mixed := map[string]string{"claude-opus-5-5": "anthropic", "claude-sonnet-5-5": "mock", "claude-haiku-5-5": "mock"}
	return []renderCase{
		{name: "mock", args: func() []string { return nil }, objects: 17, models: uniform("mock")},
		{name: "anthropic", args: anthropic, objects: 15, models: uniform("anthropic")},
		{
			name: "mixed",
			args: func() []string {
				return []string{
					"-f", overlay("anthropic"),
					"--set", "models.claude-sonnet-5-5.provider=mock",
					"--set", "models.claude-haiku-5-5.provider=mock",
				}
			},
			objects: 17, models: mixed,
		},
		{
			name: "mock-subscription", args: subscriptionArgs, objects: 21,
			models: uniform("mock"), subscription: true,
		},
		{
			name:    "anthropic-subscription",
			args:    func() []string { return append(anthropic(), subscriptionArgs()...) },
			objects: 19, models: uniform("anthropic"), subscription: true,
		},
		{name: "bedrock", args: bedrock, objects: 15, models: uniform("bedrock")},
		{
			name: "bedrock-mock-endpoint", args: bedrockMock, objects: 17, bedrockURL: fixtureMockURL,
			models: map[string]string{"claude-opus-5-5": "bedrock", "claude-sonnet-5-5": "bedrock", "claude-haiku-5-5": "mock"},
		},
		{
			name:    "bedrock-subscription",
			args:    func() []string { return append(bedrock(), subscriptionArgs()...) },
			objects: 19, models: uniform("bedrock"), subscription: true,
		},
		{name: "mock-review", args: reviewArgs, objects: 18, models: uniform("mock")},
		{name: "mock-resilience", args: resilienceArgs, objects: 18, models: uniform("mock")},
	}
}

func (c renderCase) usesMock() bool {
	for _, p := range c.models {
		if p == "mock" {
			return true
		}
	}
	return false
}

func renderOK(t *testing.T, args ...string) string {
	t.Helper()
	res := helmTemplate(t, args...)
	require.Equal(t, 0, res.exit, res.stderr)
	return res.stdout
}

func readGolden(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(goldenDir, name+".yaml")) //nolint:gosec // repo file
	require.NoError(t, err, "missing golden %s: run go test ./charts -update and review the diff", name)
	return string(data)
}

func TestGolden(t *testing.T) {
	all := append(cases(), renderCase{name: "mock-orchestration", args: orchestrationArgs, objects: 28})
	if *update {
		require.NoError(t, os.MkdirAll(goldenDir, 0o750))
	}
	for _, c := range all {
		t.Run(c.name, func(t *testing.T) {
			got := renderOK(t, c.args()...)
			if *update {
				require.NoError(t, os.WriteFile(filepath.Join(goldenDir, c.name+".yaml"), []byte(got), 0o600))
				return
			}
			assert.Equal(t, readGolden(t, c.name), got, "templates changed: run go test ./charts -update and review the diff")
			assert.Len(t, parseDocs(t, got), c.objects)
		})
	}

	t.Run("no stale goldens", func(t *testing.T) {
		entries, err := os.ReadDir(goldenDir)
		require.NoError(t, err)
		var have, want []string
		for _, e := range entries {
			have = append(have, strings.TrimSuffix(e.Name(), ".yaml"))
		}
		for _, c := range all {
			want = append(want, c.name)
		}
		assert.ElementsMatch(t, want, have)
	})

	t.Run("the comparison tells cases apart", func(t *testing.T) {
		mock := renderOK(t)
		assert.NotEqual(t, readGolden(t, "anthropic"), mock)
		assert.NotEqual(t, readGolden(t, "mixed"), readGolden(t, "anthropic"))
		assert.NotEqual(t, readGolden(t, "bedrock"), readGolden(t, "anthropic"))
		assert.NotEqual(t, readGolden(t, "bedrock"), readGolden(t, "bedrock-mock-endpoint"))
	})
}

func TestOverlays(t *testing.T) {
	defaults := renderOK(t)
	tests := []struct {
		name string
		args []string
		same bool
	}{
		{"mock overlay equals the defaults", []string{"-f", overlay("mock")}, true},
		{"anthropic then mock equals the defaults", []string{"-f", overlay("anthropic"), "-f", overlay("mock")}, true},
		{"anthropic differs from the defaults", []string{"-f", overlay("anthropic")}, false},
		{"bedrock then mock equals the defaults", []string{"-f", overlay("bedrock"), "-f", fixture("bedrock"), "-f", overlay("mock")}, true},
		{"bedrock differs from the defaults", []string{"-f", overlay("bedrock"), "-f", fixture("bedrock")}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := renderOK(t, tt.args...)
			if tt.same {
				assert.Equal(t, defaults, got)
				return
			}
			assert.NotEqual(t, defaults, got)
		})
	}
}

func TestSchemaAndValidationRejections(t *testing.T) {
	const canary = "CANARY-not-a-real-key-0123"
	tests := []struct {
		name    string
		values  string
		wantErr string
	}{
		{"unknown top-level key", "foo: 1", "foo"},
		{"network policies toggle", "networkPolicies:\n  enabled: false", "networkPolicies"},
		{"global key", "global:\n  x: 1", "global"},
		{"unknown key in a model", "models:\n  claude-opus-5-5:\n    provider: mock\n    baseURL: http://x", "baseURL"},
		{"unknown key in an agent", "agents:\n  sample:\n    replicas: 2", "replicas"},
		{"unknown key in subscription", "subscription:\n  enabled: false\n  token: x", "token"},
		{"provider type openai", "providers:\n  x:\n    type: openai", "/providers/x/type"},
		{"anthropic without secretRef", "providers:\n  a:\n    type: anthropic", "secretRef"},
		{
			"provider carrying a key",
			"providers:\n  anthropic:\n    type: anthropic\n    secretRef:\n      name: s\n    apiKey: " + canary,
			"apiKey",
		},
		{"secretRef on a mock provider", "providers:\n  mock:\n    type: mock\n    secretRef:\n      name: s", "/providers/mock"},
		{"secretRef with a value", "providers:\n  a:\n    type: anthropic\n    secretRef:\n      name: s\n      value: " + canary, "value"},
		{"secretRef name with uppercase", "providers:\n  a:\n    type: anthropic\n    secretRef:\n      name: Anthropic-Key", "Anthropic-Key"},
		{"secretRef name with underscore", "providers:\n  a:\n    type: anthropic\n    secretRef:\n      name: anthropic_key", "anthropic_key"},
		{"model key with a date suffix", "models:\n  claude-opus-5-5-20251101:\n    provider: mock", "claude-opus-5-5-20251101"},
		{"model key that is not a DNS label", "models:\n  Bad_Name:\n    provider: mock", "Bad_Name"},
		{"models as a list", "models:\n  - a\n  - b", "models"},
		{"model naming an undeclared provider", "models:\n  claude-opus-5-5:\n    provider: nope", `"nope" is not declared under providers`},
		{"agent naming an undeclared model", "agents:\n  sample:\n    models:\n      - use: nope", `"nope" is not declared under models`},
		{"harness claude", "agents:\n  sample:\n    harness: claude", "/agents/sample/harness"},
		{
			"two models on one agent",
			"agents:\n  sample:\n    models:\n      - use: claude-opus-5-5\n      - use: claude-haiku-5-5",
			"models",
		},
		{"empty prompt", "agents:\n  sample:\n    prompt:\n      text: \"\"", "text"},
		{"empty description", "agents:\n  sample:\n    description: \"\"", "description"},
		{"whitespace-only description", "agents:\n  sample:\n    description: \"   \"", "description"},
		{"multiline description", "agents:\n  sample:\n    description: \"a\\nb\"", "description"},
		{"carriage-return description", "agents:\n  sample:\n    description: \"a\\rb\"", "description"},
		{"NUL in description", "agents:\n  sample:\n    description: \"a\\x00b\"", "description"},
		{"ANSI escape in description", "agents:\n  sample:\n    description: \"\\x1b[31mred\\x1b[0m\"", "description"},
		{"vertical tab in description", "agents:\n  sample:\n    description: \"a\\vb\"", "description"},
		{"form feed in description", "agents:\n  sample:\n    description: \"a\\fb\"", "description"},
		{"tab in description", "agents:\n  sample:\n    description: \"a\\tb\"", "description"},
		{"DEL in description", "agents:\n  sample:\n    description: \"a\\x7fb\"", "description"},
		{"NEL in description", "agents:\n  sample:\n    description: \"a\\u0085b\"", "description"},
		{"line separator in description", "agents:\n  sample:\n    description: \"a\\u2028b\"", "description"},
		{"paragraph separator in description", "agents:\n  sample:\n    description: \"a\\u2029b\"", "description"},
		{"NBSP-only description", "agents:\n  sample:\n    description: \"\\u00a0\"", "description"},
		{"Braille blank-only description", "agents:\n  sample:\n    description: \"\\u2800\"", "description"},
		{"zero-width space in description", "agents:\n  sample:\n    description: \"a\\u200bb\"", "description"},
		{"bidi RLO in description", "agents:\n  sample:\n    description: \"a\\u202eb\"", "description"},
		{"replacement character in description", "agents:\n  sample:\n    description: \"a\\ufffdb\"", "description"},
		{"description over 256 characters", "agents:\n  sample:\n    description: " + strings.Repeat("a", 257), "description"},
		{"multibyte description over 256 characters", "agents:\n  sample:\n    description: " + strings.Repeat("🚀", 257), "description"},
		{"numeric description", "agents:\n  sample:\n    description: 123", "description"},
		{"boolean description", "agents:\n  sample:\n    description: true", "description"},
		{"list description", "agents:\n  sample:\n    description: [a]", "description"},
		// A fresh agent is used for null because Helm coalescing deletes a null override of a default key.
		{"null description", "agents:\n  zeta:\n    description: null\n    harness: kagent\n    models:\n      - use: claude-opus-5-5\n    prompt:\n      text: hi", "description"},
		{"object description", "agents:\n  sample:\n    description:\n      text: x", "description"},
		{"subscription enabled without an image", "subscription:\n  enabled: true", "image"},
		{"image with a tag only", "subscription:\n  enabled: true\n  image: registry.test:5000/x:latest", "image"},
		{"image placeholder", "subscription:\n  enabled: true\n  image: SUBSCRIPTION_IMAGE_REF", "image"},
		{
			"image with a 63 character digest",
			"subscription:\n  enabled: true\n  image: registry.test:5000/x@sha256:" + strings.Repeat("a", 63),
			"image",
		},
		{
			"unpinned image while disabled",
			"subscription:\n  enabled: false\n  image: registry.test:5000/x:latest",
			"image",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := helmTemplate(t, "-f", valuesFile(t, tt.values))
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, tt.wantErr)
			assert.NotContains(t, res.stdout+res.stderr, canary, "a rejected value is never echoed")
		})
	}

	t.Run("invalid UTF-8 bytes via --set-file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "desc.txt")
		require.NoError(t, os.WriteFile(path, []byte("a\x9bb"), 0o600))
		res := helmTemplate(t, "--set-file", "agents.sample.description="+path)
		assert.NotEqual(t, 0, res.exit, "must be rejected")
		assert.Empty(t, res.stdout, "nothing renders")
		assert.Contains(t, res.stderr, "description")
	})
}

// TestTemplateValidation covers the rules drydock.validate enforces on its own, so they hold even
// when the schema is bypassed with --skip-schema-validation.
func TestTemplateValidation(t *testing.T) {
	digest := strings.Repeat("a", 64)
	tests := []struct {
		name    string
		values  string
		skip    bool
		wantErr string
	}{
		{"unpinned tag", "subscription:\n  enabled: true\n  image: registry.test:5000/x:latest", true, "pinned by sha256 digest"},
		{"empty image", "subscription:\n  enabled: true\n  image: \"\"", true, "pinned by sha256 digest"},
		{"no image", "subscription:\n  enabled: true", true, "pinned by sha256 digest"},
		{"63 character digest", "subscription:\n  enabled: true\n  image: registry.test:5000/x@sha256:" + digest[:63], true, "pinned by sha256 digest"},
		{"image with whitespace", "subscription:\n  enabled: true\n  image: \"a b@sha256:" + digest + "\"", true, "pinned by sha256 digest"},
		{"no repository", "subscription:\n  enabled: true\n  image: \"@sha256:" + digest + "\"", true, "pinned by sha256 digest"},
		{"model named like the subscription ModelConfig", "models:\n  claude-subscription:\n    provider: mock", false, "models.claude-subscription"},
		{"agent named like the subscription Agent", "agents:\n  subscription-probe:\n    harness: kagent\n    models:\n      - use: claude-opus-5-5\n    prompt:\n      text: hi", false, "agents.subscription-probe"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := []string{"-f", valuesFile(t, tt.values)}
			if tt.skip {
				args = append(args, "--skip-schema-validation")
			}
			res := helmTemplate(t, args...)
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, tt.wantErr)
		})
	}

	t.Run("a pinned image still renders with the schema skipped", func(t *testing.T) {
		got := renderOK(t, "--skip-schema-validation", "--set", "subscription.enabled=true", "--set-string", "subscription.image="+testImage)
		assert.Contains(t, got, testImage)
	})
	t.Run("an unpinned image is not checked while subscription is off", func(t *testing.T) {
		renderOK(t, "--skip-schema-validation", "--set-string", "subscription.image=x:latest")
	})
}

func TestSubscriptionImageAccepted(t *testing.T) {
	tests := []struct {
		name  string
		image string
	}{
		{"registry with port", testImage},
		{"registry without port", "ghcr.io/example/claude-subscription@sha256:" + strings.Repeat("0123456789abcdef", 4)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := renderOK(t, "--set", "subscription.enabled=true", "--set-string", "subscription.image="+tt.image)
			harness := named(t, parseDocs(t, out), "Harness", "claude-subscription")
			assert.Equal(t, tt.image, at(t, harness, "spec", "workload", "image"))
		})
	}
}

// expected holds what the security claim pins, written out in full so a widened rule fails here.
const (
	wantControllerPolicy = `
podSelector:
  matchLabels:
    app.kubernetes.io/name: kagent
    app.kubernetes.io/component: controller
policyTypes: [Ingress]
ingress:
  - from:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: ate-system
        podSelector:
          matchLabels:
            app: atenet-egress
      - podSelector:
          matchLabels:
            app.kubernetes.io/name: kagent
            app.kubernetes.io/component: ui
    ports:
      - protocol: TCP
        port: 8083
`
	wantUIPolicy = `
podSelector:
  matchLabels:
    app.kubernetes.io/name: kagent
    app.kubernetes.io/component: ui
policyTypes: [Ingress]
ingress: []
`
	wantGatewayPolicy = `
podSelector:
  matchLabels:
    gateway.networking.k8s.io/gateway-name: inference-gateway
policyTypes: [Ingress]
ingress:
  - from:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: ate-system
        podSelector:
          matchLabels:
            app: atenet-egress
    ports:
      - protocol: TCP
        port: 8080
`
	wantMockPolicy = `
podSelector:
  matchLabels:
    app.kubernetes.io/name: mock-llm
policyTypes: [Ingress]
ingress:
  - from:
      - podSelector:
          matchLabels:
            gateway.networking.k8s.io/gateway-name: inference-gateway
    ports:
      - protocol: TCP
        port: 8080
`
	wantRoleRules = `
- apiGroups: [api.kagent.dev]
  resources: [agents]
  verbs: [get, list]
`
)

func mustParse(text string) any {
	var v any
	if err := yaml.Unmarshal([]byte(text), &v); err != nil {
		panic(err)
	}
	return v
}

func parseAny(t *testing.T, text string) any {
	t.Helper()
	var v any
	require.NoError(t, yaml.Unmarshal([]byte(text), &v))
	return v
}

var (
	clusterScoped = []string{"Namespace", "ClusterRole", "ClusterRoleBinding", "CustomResourceDefinition", "Node", "PersistentVolume"}
	wantRole      = mustParse(wantRoleRules)
)

// find returns the first object of the kind and name, or nil.
func find(docs []rendered, kind, name string) object {
	for _, d := range ofKind(docs, kind) {
		if str(d.obj, "metadata", "name") == name {
			return d.obj
		}
	}
	return nil
}

// securityViolations lists how the NetworkPolicies, Role and ServiceAccount differ from the claim
// that AGENTS.md "Controller authentication" rests on.
func securityViolations(docs []rendered, ns string) []string {
	var bad []string
	policies := ofKind(docs, "NetworkPolicy")
	var names []string
	for _, p := range policies {
		names = append(names, str(p.obj, "metadata", "name"))
	}
	sort.Strings(names)
	if !slices.Equal(names, []string{"inference-gateway", "kagent-controller", "kagent-ui", "mock-llm"}) {
		bad = append(bad, fmt.Sprintf("NetworkPolicies are %v", names))
	}
	want := map[string]struct{ ns, spec string }{
		"kagent-controller": {"kagent", wantControllerPolicy},
		"kagent-ui":         {"kagent", wantUIPolicy},
		"inference-gateway": {ns, wantGatewayPolicy},
		"mock-llm":          {ns, wantMockPolicy},
	}
	for name, w := range want {
		p := find(docs, "NetworkPolicy", name)
		if p == nil {
			continue
		}
		if str(p, "metadata", "namespace") != w.ns {
			bad = append(bad, name+" is in the wrong namespace")
		}
		if !reflect.DeepEqual(mustParse(w.spec), p["spec"]) {
			bad = append(bad, name+" spec differs from the pinned spec")
		}
	}
	for _, p := range policies {
		if hasKey(p.obj, "ipBlock") || emptySelector(p.obj) {
			bad = append(bad, str(p.obj, "metadata", "name")+" admits more than the named pods")
		}
		for _, s := range collectStrings(p.obj) {
			if strings.Contains(s, "0.0.0.0/0") {
				bad = append(bad, "0.0.0.0/0 in a policy")
			}
		}
	}

	role := find(docs, "Role", "drydock-orchestrator")
	switch {
	case role == nil:
		bad = append(bad, "Role drydock-orchestrator is missing")
	case str(role, "metadata", "namespace") != "kagent" || !reflect.DeepEqual(wantRole, role["rules"]):
		bad = append(bad, "Role differs from the pinned rules")
	}
	if role != nil {
		for _, s := range collectStrings(role["rules"]) {
			if strings.Contains(s, "*") {
				bad = append(bad, "wildcard in the Role")
			}
		}
	}
	if len(ofKind(docs, "Role")) != 1 || len(ofKind(docs, "RoleBinding")) != 0 || len(ofKind(docs, "ClusterRoleBinding")) != 0 {
		bad = append(bad, "exactly one Role and no binding is expected")
	}
	sas := ofKind(docs, "ServiceAccount")
	if len(sas) != 1 || str(sas[0].obj, "metadata", "name") != "drydock-orchestrator" || str(sas[0].obj, "metadata", "namespace") != "kagent" {
		bad = append(bad, "exactly one ServiceAccount drydock-orchestrator in kagent is expected")
	}
	return bad
}

// bedrockViolations lists how a bedrock AgentgatewayModel differs from the fixture's expectations.
func bedrockViolations(model object, name, baseURL string) []string {
	var bad []string
	spec, _ := model["spec"].(object)
	if str(model, "spec", "provider") != "Bedrock" || str(model, "spec", "bedrock", "region") != fixtureRegion {
		bad = append(bad, name+" is not a bedrock model in the fixture region")
	}
	if str(model, "spec", "policies", "auth", "aws", "secretRef", "name") != bedrockSecretName {
		bad = append(bad, name+" does not read "+bedrockSecretName)
	}
	if got, _ := spec["baseURL"].(string); got != baseURL {
		bad = append(bad, fmt.Sprintf("%s baseURL is %q, want %q", name, got, baseURL))
	}
	if hasKey(model, "headers") {
		bad = append(bad, name+" sets headers: x-drydock-via marks the mock")
	}
	transformations, _ := at2(model, "spec", "policies", "transformations").([]any)
	if len(transformations) != 1 {
		return append(bad, fmt.Sprintf("%s has %d transformations, want 1", name, len(transformations)))
	}
	tr, _ := transformations[0].(object)
	if str(tr, "field") != "model" || str(tr, "expression") != `"`+fixtureModelID(name)+`"` {
		bad = append(bad, name+" does not rewrite model to its fixture ID")
	}
	return bad
}

// at2 walks maps like at but returns nil instead of failing.
func at2(doc any, path ...string) any {
	cur := doc
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[p]
	}
	return cur
}

// modelViolations lists how the AgentgatewayModels and ModelConfigs differ from the case.
func modelViolations(docs []rendered, c renderCase, ns string) []string {
	var bad []string
	url := "http://inference-gateway." + ns + ".svc.cluster.local:8080/v1"
	var models, configs []string
	for _, m := range ofKind(docs, "AgentgatewayModel") {
		name := str(m.obj, "metadata", "name")
		models = append(models, name)
		if str(m.obj, "metadata", "namespace") != ns {
			bad = append(bad, name+" is not in the release namespace")
		}
		spec, _ := m.obj["spec"].(object)
		switch c.models[name] {
		case "mock":
			if str(m.obj, "spec", "provider") != "OpenAI" ||
				str(m.obj, "spec", "baseURL") != "http://mock-llm."+ns+".svc.cluster.local:8080/v1" ||
				hasKey(m.obj, "secretRef") {
				bad = append(bad, name+" is not a mock model")
			}
		case "anthropic":
			if str(m.obj, "spec", "provider") != "Anthropic" ||
				str(m.obj, "spec", "policies", "auth", "secretRef", "name") != "anthropic-api-key" ||
				spec["baseURL"] != nil {
				bad = append(bad, name+" is not an anthropic model")
			}
		case "bedrock":
			bad = append(bad, bedrockViolations(m.obj, name, c.bedrockURL)...)
		default:
			bad = append(bad, "unexpected model "+name)
		}
	}
	for _, m := range ofKind(docs, "ModelConfig") {
		name := str(m.obj, "metadata", "name")
		if name == "claude-subscription" {
			continue
		}
		configs = append(configs, name)
		if str(m.obj, "metadata", "namespace") != "kagent" || str(m.obj, "spec", "model") != name ||
			str(m.obj, "spec", "openAI", "baseUrl") != url {
			bad = append(bad, "ModelConfig "+name+" does not point at the gateway in the release namespace")
		}
	}
	sort.Strings(models)
	sort.Strings(configs)
	if !slices.Equal(models, allModels) || !slices.Equal(models, configs) {
		bad = append(bad, fmt.Sprintf("models %v and ModelConfigs %v differ from %v", models, configs, allModels))
	}
	return bad
}

// scopeViolations lists Secrets, cluster-scoped objects, stray namespaces and objects that appear
// when they should not.
func scopeViolations(docs []rendered, c renderCase, ns string) []string {
	var bad []string
	var subscription []string
	for _, d := range docs {
		id := identity(d.obj)
		kind := str(d.obj, "kind")
		if kind == "Secret" {
			bad = append(bad, "Secret "+id)
		}
		if slices.Contains(clusterScoped, kind) {
			bad = append(bad, "cluster-scoped "+id)
		}
		if namespace := str(d.obj, "metadata", "namespace"); namespace != ns && namespace != "kagent" {
			bad = append(bad, "namespace "+namespace+" in "+id)
		}
		if strings.HasPrefix(d.source, "drydock/templates/subscription/") {
			subscription = append(subscription, kind)
		}
	}
	if got, want := len(ofKind(docs, "Deployment")), map[bool]int{true: 1, false: 0}[c.usesMock()]; got != want {
		bad = append(bad, fmt.Sprintf("%d Deployments, want %d", got, want))
	}
	if got, want := len(ofKind(docs, "Service")), map[bool]int{true: 1, false: 0}[c.usesMock()]; got != want {
		bad = append(bad, fmt.Sprintf("%d Services, want %d", got, want))
	}
	sort.Strings(subscription)
	wantSub := []string(nil)
	if c.subscription {
		wantSub = []string{"Agent", "EgressPolicy", "Harness", "ModelConfig"}
	}
	if !slices.Equal(subscription, wantSub) {
		bad = append(bad, fmt.Sprintf("subscription objects %v, want %v", subscription, wantSub))
	}
	return bad
}

// gatewayViolations checks that the inference Gateway pins its data-plane Service to ClusterIP,
// pins its proxy image by digest and configures Pod Security Admission restricted-compliant
// security contexts through a single AgentgatewayParameters in the release namespace, with no extra
// metadata or external address configuration.
func gatewayViolations(t testing.TB, docs []rendered, ns string) []string {
	t.Helper()
	var bad []string
	var paramsList []object
	for _, d := range ofKind(docs, "AgentgatewayParameters") {
		if str(d.obj, "metadata", "name") == "inference-gateway" || str(d.obj, "metadata", "namespace") == ns {
			paramsList = append(paramsList, d.obj)
		}
	}
	if len(paramsList) != 1 {
		bad = append(bad, fmt.Sprintf("expected 1 inference AgentgatewayParameters, got %d", len(paramsList)))
	} else {
		params := paramsList[0]
		if str(params, "apiVersion") != "agentgateway.dev/v1alpha1" {
			bad = append(bad, "AgentgatewayParameters inference-gateway has unexpected apiVersion "+str(params, "apiVersion"))
		}
		wantMeta := object{"name": "inference-gateway", "namespace": ns}
		if !reflect.DeepEqual(wantMeta, params["metadata"]) {
			bad = append(bad, "AgentgatewayParameters inference-gateway metadata must contain only name and release namespace")
		}
		bad = append(bad, gatewayHardeningViolations(t, params, "AgentgatewayParameters inference-gateway")...)
		wantSpec := object{
			"image":      wantGatewayImage(t),
			"service":    object{"spec": object{"type": "ClusterIP"}},
			"deployment": wantGatewayDeployment(),
		}
		if !reflect.DeepEqual(wantSpec, params["spec"]) {
			bad = append(bad, "AgentgatewayParameters inference-gateway spec must set only the pinned image, ClusterIP service and PSA restricted deployment")
		}
	}

	var gwList []object
	for _, d := range ofKind(docs, "Gateway") {
		if str(d.obj, "metadata", "name") == "inference-gateway" || str(d.obj, "metadata", "namespace") == ns {
			gwList = append(gwList, d.obj)
		}
	}
	if len(gwList) != 1 {
		bad = append(bad, fmt.Sprintf("expected 1 inference Gateway, got %d", len(gwList)))
	} else {
		gw := gwList[0]
		if str(gw, "apiVersion") != "gateway.networking.k8s.io/v1" {
			bad = append(bad, "Gateway inference-gateway has unexpected apiVersion "+str(gw, "apiVersion"))
		}
		wantMeta := object{"name": "inference-gateway", "namespace": ns}
		if !reflect.DeepEqual(wantMeta, gw["metadata"]) {
			bad = append(bad, "Gateway inference-gateway metadata must contain only name and release namespace")
		}
		wantInfra := object{
			"parametersRef": object{
				"group": "agentgateway.dev",
				"kind":  "AgentgatewayParameters",
				"name":  "inference-gateway",
			},
		}
		if !reflect.DeepEqual(wantInfra, at2(gw, "spec", "infrastructure")) {
			bad = append(bad, "Gateway inference-gateway spec.infrastructure must contain only parametersRef to AgentgatewayParameters inference-gateway")
		}
		if spec, ok := gw["spec"].(object); ok {
			if _, has := spec["addresses"]; has {
				bad = append(bad, "Gateway inference-gateway must not set spec.addresses")
			}
		}
	}
	return bad
}

func violations(t testing.TB, docs []rendered, c renderCase, ns string) []string {
	t.Helper()
	var bad []string
	bad = append(bad, securityViolations(docs, ns)...)
	bad = append(bad, gatewayViolations(t, docs, ns)...)
	bad = append(bad, modelViolations(docs, c, ns)...)
	bad = append(bad, scopeViolations(docs, c, ns)...)
	return bad
}

func TestInvariants(t *testing.T) {
	for _, c := range cases() {
		t.Run(c.name, func(t *testing.T) {
			docs := parseDocs(t, renderOK(t, c.args()...))
			require.Len(t, docs, c.objects)
			assert.Empty(t, violations(t, docs, c, releaseNS))
		})
	}
}

// clone deep-copies docs through YAML so one mutation cannot leak into the next case.
func clone(t *testing.T, docs []rendered) []rendered {
	t.Helper()
	var out []rendered
	for _, d := range docs {
		data, err := yaml.Marshal(d.obj)
		require.NoError(t, err)
		var obj object
		require.NoError(t, yaml.Unmarshal(data, &obj))
		out = append(out, rendered{source: d.source, obj: obj})
	}
	return out
}

func TestInvariantsDetectViolations(t *testing.T) {
	c := cases()[0]
	good := parseDocs(t, renderOK(t))
	require.Len(t, good, c.objects)
	require.Empty(t, violations(t, good, c, releaseNS))

	drop := func(kind, name string) func([]rendered) []rendered {
		return func(docs []rendered) []rendered {
			return slices.DeleteFunc(docs, func(d rendered) bool {
				return str(d.obj, "kind") == kind && str(d.obj, "metadata", "name") == name
			})
		}
	}
	tests := []struct {
		name   string
		mutate func(docs []rendered) []rendered
	}{
		{"a Secret appears", func(docs []rendered) []rendered {
			return append(docs, rendered{obj: object{"kind": "Secret", "metadata": object{"name": "x", "namespace": "kagent"}}})
		}},
		{"a policy is dropped", drop("NetworkPolicy", "kagent-ui")},
		{"the Role is dropped", drop("Role", "drydock-orchestrator")},
		{"the mock Deployment is dropped", drop("Deployment", "mock-llm")},
		{"a policy admits every pod", func(docs []rendered) []rendered {
			find(docs, "NetworkPolicy", "kagent-controller")["spec"] = object{"podSelector": object{}, "ingress": []any{}}
			return docs
		}},
		{"a policy gains an ipBlock", func(docs []rendered) []rendered {
			spec, _ := find(docs, "NetworkPolicy", "mock-llm")["spec"].(object)
			spec["ingress"] = []any{object{"from": []any{object{"ipBlock": object{"cidr": "0.0.0.0/0"}}}}}
			return docs
		}},
		{"the Role gains a wildcard", func(docs []rendered) []rendered {
			find(docs, "Role", "drydock-orchestrator")["rules"] = []any{object{"apiGroups": []any{"*"}, "resources": []any{"*"}, "verbs": []any{"*"}}}
			return docs
		}},
		{"a RoleBinding appears", func(docs []rendered) []rendered {
			return append(docs, rendered{obj: object{"kind": "RoleBinding", "metadata": object{"name": "x", "namespace": "kagent"}}})
		}},
		{"a namespace object appears", func(docs []rendered) []rendered {
			return append(docs, rendered{obj: object{"kind": "Namespace", "metadata": object{"name": releaseNS}}})
		}},
		{"an object lands in a third namespace", func(docs []rendered) []rendered {
			find(docs, "Gateway", "inference-gateway")["metadata"] = object{"name": "inference-gateway", "namespace": "other"}
			return docs
		}},
		{"a ModelConfig points elsewhere", func(docs []rendered) []rendered {
			spec, _ := find(docs, "ModelConfig", "claude-opus-5-5")["spec"].(object)
			spec["openAI"] = object{"baseUrl": "http://elsewhere:8080/v1"}
			return docs
		}},
		{"a model is on the wrong provider", func(docs []rendered) []rendered {
			spec, _ := find(docs, "AgentgatewayModel", "claude-opus-5-5")["spec"].(object)
			spec["provider"] = "Anthropic"
			return docs
		}},
		{"a subscription object appears while disabled", func(docs []rendered) []rendered {
			return append(docs, rendered{source: "drydock/templates/subscription/agent.yaml", obj: object{"kind": "Agent", "metadata": object{"name": "x", "namespace": "kagent"}}})
		}},
		{"AgentgatewayParameters inference-gateway is dropped", drop("AgentgatewayParameters", "inference-gateway")},
		{"AgentgatewayParameters changes ClusterIP to LoadBalancer", func(docs []rendered) []rendered {
			svcSpec, _ := at2(find(docs, "AgentgatewayParameters", "inference-gateway"), "spec", "service", "spec").(object)
			svcSpec["type"] = "LoadBalancer"
			return docs
		}},
		{"Gateway inference-gateway drops parametersRef", func(docs []rendered) []rendered {
			spec, _ := find(docs, "Gateway", "inference-gateway")["spec"].(object)
			delete(spec, "infrastructure")
			return docs
		}},
		{"Gateway inference-gateway alters parametersRef", func(docs []rendered) []rendered {
			ref, _ := at2(find(docs, "Gateway", "inference-gateway"), "spec", "infrastructure", "parametersRef").(object)
			ref["name"] = "other"
			return docs
		}},
		{"AgentgatewayParameters gains a label", func(docs []rendered) []rendered {
			meta, _ := find(docs, "AgentgatewayParameters", "inference-gateway")["metadata"].(object)
			meta["labels"] = object{"app": "inference"}
			return docs
		}},
		{"AgentgatewayParameters gains an annotation", func(docs []rendered) []rendered {
			meta, _ := find(docs, "AgentgatewayParameters", "inference-gateway")["metadata"].(object)
			meta["annotations"] = object{"example.test/key": "val"}
			return docs
		}},
		{"duplicate AgentgatewayParameters inference-gateway", func(docs []rendered) []rendered {
			return append(docs, rendered{obj: object{
				"apiVersion": "agentgateway.dev/v1alpha1",
				"kind":       "AgentgatewayParameters",
				"metadata":   object{"name": "inference-gateway", "namespace": releaseNS},
				"spec":       object{"service": object{"spec": object{"type": "LoadBalancer"}}},
			}})
		}},
		{"duplicate Gateway inference-gateway", func(docs []rendered) []rendered {
			return append(docs, rendered{obj: object{
				"apiVersion": "gateway.networking.k8s.io/v1",
				"kind":       "Gateway",
				"metadata":   object{"name": "inference-gateway", "namespace": releaseNS},
				"spec":       object{"gatewayClassName": "agentgateway"},
			}})
		}},
		{"AgentgatewayParameters has wrong apiVersion", func(docs []rendered) []rendered {
			find(docs, "AgentgatewayParameters", "inference-gateway")["apiVersion"] = "agentgateway.dev/v1beta1"
			return docs
		}},
		{"AgentgatewayParameters moves to kagent namespace", func(docs []rendered) []rendered {
			meta, _ := find(docs, "AgentgatewayParameters", "inference-gateway")["metadata"].(object)
			meta["namespace"] = "kagent"
			return docs
		}},
		{"AgentgatewayParameters sets externalIPs", func(docs []rendered) []rendered {
			svcSpec, _ := at2(find(docs, "AgentgatewayParameters", "inference-gateway"), "spec", "service", "spec").(object)
			svcSpec["externalIPs"] = []any{"203.0.113.10"}
			return docs
		}},
		{"AgentgatewayParameters drops image digest", func(docs []rendered) []rendered {
			img, _ := at2(find(docs, "AgentgatewayParameters", "inference-gateway"), "spec", "image").(object)
			delete(img, "digest")
			return docs
		}},
		{"AgentgatewayParameters sets pullPolicy Always", func(docs []rendered) []rendered {
			img, _ := at2(find(docs, "AgentgatewayParameters", "inference-gateway"), "spec", "image").(object)
			img["pullPolicy"] = "Always"
			return docs
		}},
		{"AgentgatewayParameters weakens pod seccompProfile", func(docs []rendered) []rendered {
			sec, _ := at2(find(docs, "AgentgatewayParameters", "inference-gateway"), "spec", "deployment", "spec", "template", "spec", "securityContext").(object)
			sec["seccompProfile"] = object{"type": "Unconfined"}
			return docs
		}},
		{"AgentgatewayParameters allows container privilege escalation", func(docs []rendered) []rendered {
			containers, _ := at2(find(docs, "AgentgatewayParameters", "inference-gateway"), "spec", "deployment", "spec", "template", "spec", "containers").([]any)
			c, _ := containers[0].(object)
			c["securityContext"].(object)["allowPrivilegeEscalation"] = true
			return docs
		}},
		{"AgentgatewayParameters disables readOnlyRootFilesystem", func(docs []rendered) []rendered {
			containers, _ := at2(find(docs, "AgentgatewayParameters", "inference-gateway"), "spec", "deployment", "spec", "template", "spec", "containers").([]any)
			c, _ := containers[0].(object)
			c["securityContext"].(object)["readOnlyRootFilesystem"] = false
			return docs
		}},
		{"AgentgatewayParameters drops capabilities.drop ALL", func(docs []rendered) []rendered {
			containers, _ := at2(find(docs, "AgentgatewayParameters", "inference-gateway"), "spec", "deployment", "spec", "template", "spec", "containers").([]any)
			c, _ := containers[0].(object)
			c["securityContext"].(object)["capabilities"] = object{"drop": []any{}}
			return docs
		}},
		{"Gateway inference-gateway is dropped", drop("Gateway", "inference-gateway")},
		{"Gateway inference-gateway has wrong apiVersion", func(docs []rendered) []rendered {
			find(docs, "Gateway", "inference-gateway")["apiVersion"] = "gateway.networking.k8s.io/v1beta1"
			return docs
		}},
		{"Gateway inference-gateway moves to kagent namespace", func(docs []rendered) []rendered {
			meta, _ := find(docs, "Gateway", "inference-gateway")["metadata"].(object)
			meta["namespace"] = "kagent"
			return docs
		}},
		{"Gateway inference-gateway gains a label", func(docs []rendered) []rendered {
			meta, _ := find(docs, "Gateway", "inference-gateway")["metadata"].(object)
			meta["labels"] = object{"app": "inference"}
			return docs
		}},
		{"Gateway inference-gateway gains an annotation", func(docs []rendered) []rendered {
			meta, _ := find(docs, "Gateway", "inference-gateway")["metadata"].(object)
			meta["annotations"] = object{"example.test/key": "val"}
			return docs
		}},
		{"Gateway inference-gateway gains infrastructure labels", func(docs []rendered) []rendered {
			infra, _ := at2(find(docs, "Gateway", "inference-gateway"), "spec", "infrastructure").(object)
			infra["labels"] = object{"app": "inference"}
			return docs
		}},
		{"Gateway inference-gateway sets spec.addresses", func(docs []rendered) []rendered {
			spec, _ := find(docs, "Gateway", "inference-gateway")["spec"].(object)
			spec["addresses"] = []any{object{"type": "IPAddress", "value": "203.0.113.10"}}
			return docs
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.NotEmpty(t, violations(t, tt.mutate(clone(t, good)), c, releaseNS))
		})
	}
}

func TestReleaseNamespace(t *testing.T) {
	for _, c := range cases() {
		t.Run(c.name, func(t *testing.T) {
			defaults := parseDocs(t, renderOK(t, c.args()...))
			out := renderOK(t, append(c.args(), "--namespace", "other")...)
			moved := parseDocs(t, out)
			require.Len(t, moved, c.objects)
			if c.bedrockURL == "" {
				assert.NotContains(t, out, releaseNS, "no literal release namespace is left")
			}
			assert.Empty(t, violations(t, moved, c, "other"))

			kagent := func(docs []rendered) []string {
				var ids []string
				for _, d := range docs {
					if str(d.obj, "metadata", "namespace") == "kagent" {
						ids = append(ids, identity(d.obj))
					}
				}
				sort.Strings(ids)
				return ids
			}
			assert.Equal(t, kagent(defaults), kagent(moved), "kagent objects stay in kagent")
			for _, d := range moved {
				if ns := str(d.obj, "metadata", "namespace"); ns != "kagent" {
					assert.Equal(t, "other", ns, identity(d.obj))
				}
			}
		})
	}
}

func TestSubscriptionPins(t *testing.T) {
	var first []rendered
	for _, c := range cases() {
		if !c.subscription {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			var sub []rendered
			for _, d := range parseDocs(t, renderOK(t, c.args()...)) {
				if strings.HasPrefix(d.source, "drydock/templates/subscription/") {
					sub = append(sub, d)
				}
			}
			require.Len(t, sub, 4)
			if first == nil {
				first = sub
			}
			assert.Equal(t, first, sub, "subscription mode is additive: identical under both profiles")

			harness := named(t, sub, "Harness", "claude-subscription")
			model := named(t, sub, "ModelConfig", "claude-subscription")
			egress := named(t, sub, "EgressPolicy", "claude-subscription")
			agent := named(t, sub, "Agent", "subscription-probe")
			pins := []struct {
				name string
				doc  object
				path []any
				want any
			}{
				{"harness env name", harness, []any{"spec", "env", 0, "name"}, "CLAUDE_CODE_OAUTH_TOKEN"},
				{"harness env is the placeholder", harness, []any{"spec", "env", 0, "value"}, "kagent-credential-injected"},
				{"harness image is the value", harness, []any{"spec", "workload", "image"}, testImage},
				{"egress origin", egress, []any{"spec", "destinations", 0, "origin"}, "https://api.anthropic.com"},
				{"egress header", egress, []any{"spec", "destinations", 0, "authentication", "header"}, "Authorization"},
				{"egress prefix", egress, []any{"spec", "destinations", 0, "authentication", "prefix"}, "Bearer "},
				{"egress secret name", egress, []any{"spec", "destinations", 0, "authentication", "secretKeyRef", "name"}, "claude-oauth-token"},
				{"egress secret key", egress, []any{"spec", "destinations", 0, "authentication", "secretKeyRef", "key"}, "token"},
				{"model provider", model, []any{"spec", "provider"}, "Anthropic"},
				{"model ID", model, []any{"spec", "model"}, "claude-sonnet-5-5"},
				{"model audience", model, []any{"spec", "actorJwt", "audiences", 0}, "https://api.anthropic.com"},
				{"agent harness", agent, []any{"spec", "harnessRef", "name"}, "claude-subscription"},
				{"agent egress policy", agent, []any{"spec", "egressPolicyRefs", 0, "name"}, "claude-subscription"},
				{"agent model config", agent, []any{"spec", "template", "inline", "modelConfig", "name"}, "claude-subscription"},
			}
			for _, p := range pins {
				assert.Equal(t, p.want, at(t, p.doc, p.path...), p.name)
			}
			assert.Len(t, at(t, egress, "spec", "destinations"), 1)
			assert.Len(t, at(t, harness, "spec", "env"), 1, "ANTHROPIC_API_KEY is reserved and must not be set")
			spec, ok := model["spec"].(object)
			require.True(t, ok)
			assert.Contains(t, spec, "actorJwt")
			assert.NotContains(t, spec, "apiKeySecret")

			for _, d := range sub {
				for _, s := range collectStrings(d.obj) {
					if s == testImage {
						continue // a 64-hex digest is long enough to look like a token
					}
					assert.False(t, tokenLike.MatchString(s), "%s holds a token-like value", identity(d.obj))
				}
			}
		})
	}
}

func TestTokenPattern(t *testing.T) {
	for _, v := range []string{"sk-ant-oat01-abcdefghijklmnop", "sk-abcdefghijkl", strings.Repeat("a1B2", 12), testImage} {
		assert.True(t, tokenLike.MatchString(v), v)
	}
	for _, v := range []string{"kagent-credential-injected", "https://api.anthropic.com", "claude-oauth-token", "s3://ate-snapshots/kagent/", "Bearer "} {
		assert.False(t, tokenLike.MatchString(v), v)
	}
}

// TestPromptIsQuoted renders free text that would break an unquoted scalar and expects it back
// byte for byte.
func TestPromptIsQuoted(t *testing.T) {
	prompts := []string{
		"You are a helpful assistant.",
		"colon: here, # not a comment, \"quotes\" and 'apostrophes'",
		"line one\nline two\n---\nline four",
		"{{ .Values }} stays literal; unicode: caf\u00e9",
		"true",
		"- starts like a list",
	}
	for i, prompt := range prompts {
		t.Run(fmt.Sprintf("prompt %d", i), func(t *testing.T) {
			data, err := yaml.Marshal(object{"agents": object{"sample": object{
				"harness": "kagent",
				"models":  []any{object{"use": "claude-opus-5-5"}},
				"prompt":  object{"text": prompt},
			}}})
			require.NoError(t, err)
			docs := parseDocs(t, renderOK(t, "-f", valuesFile(t, string(data))))
			agent := named(t, docs, "Agent", "sample")
			assert.Equal(t, prompt, at(t, agent, "spec", "template", "inline", "systemPrompt"))
		})
	}
}

// TestDescriptionIsQuoted renders descriptions that would break an unquoted YAML scalar and expects
// them back byte for byte.
func TestDescriptionIsQuoted(t *testing.T) {
	descriptions := []string{
		"General-purpose sample assistant.",
		`- "review": #1 {{ .Values.x }}`,
		"colon: here, # not a comment, \"quotes\" and 'apostrophes'",
		"{{ .Values }} stays literal; unicode: caf\u00e9",
		"<no value>",
		"abc<no value>def",
		`\<no value>`,
		`a\b`,
		`trailing\`,
		"x",
		" padded ",
		"true",
		"false",
		"null",
		"123",
		strings.Repeat("a", 256),
		strings.Repeat("é", 256),
		strings.Repeat("🚀", 256),
	}
	for i, desc := range descriptions {
		t.Run("description "+strconv.Itoa(i), func(t *testing.T) {
			data, err := yaml.Marshal(object{"agents": object{"sample": object{
				"description": desc,
				"harness":     "kagent",
				"models":      []any{object{"use": "claude-opus-5-5"}},
				"prompt":      object{"text": "You are a helpful assistant."},
			}}})
			require.NoError(t, err)
			docs := parseDocs(t, renderOK(t, "-f", valuesFile(t, string(data))))
			agent := named(t, docs, "Agent", "sample")
			assert.Equal(t, desc, at(t, agent, "spec", "template", "inline", "description"))
		})
	}
}

func TestAgentsRender(t *testing.T) {
	data, err := yaml.Marshal(object{"agents": object{
		"zeta": object{
			"harness": "kagent",
			"models":  []any{object{"use": "claude-haiku-5-5"}},
			"prompt":  object{"text": "Be brief."},
		},
	}})
	require.NoError(t, err)
	docs := parseDocs(t, renderOK(t, "-f", valuesFile(t, string(data))))
	agents := ofKind(docs, "Agent")
	require.Len(t, agents, 2, "sample from the defaults and zeta")
	sample := named(t, docs, "Agent", "sample")
	assert.Equal(t, "General-purpose sample assistant.", at(t, sample, "spec", "template", "inline", "description"))
	zeta := named(t, docs, "Agent", "zeta")
	assert.Equal(t, "claude-haiku-5-5", at(t, zeta, "spec", "template", "inline", "modelConfig", "name"))
	assert.Equal(t, "kagent-default", at(t, zeta, "spec", "harnessRef", "name"))
	assert.Equal(t, "kagent", str(zeta, "metadata", "namespace"))
	assert.False(t, hasKey(at(t, zeta, "spec", "template", "inline"), "description"), "omitted description renders no description key")
}

func TestReviewOverlay(t *testing.T) {
	tests := []struct {
		name   string
		args   []string
		agents []string
	}{
		{name: "defaults", agents: []string{"sample"}},
		{
			name:   "bedrock and subscription",
			args:   append([]string{"-f", overlay("bedrock"), "-f", fixture("bedrock")}, subscriptionArgs()...),
			agents: []string{"sample", "subscription-probe"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseline := parseDocs(t, renderOK(t, tt.args...))
			var agentNames []string
			for _, agent := range ofKind(baseline, "Agent") {
				agentNames = append(agentNames, str(agent.obj, "metadata", "name"))
			}
			assert.ElementsMatch(t, tt.agents, agentNames)

			withReview := parseDocs(t, renderOK(t, append(tt.args, reviewArgs()...)...))
			require.Len(t, withReview, len(baseline)+1)
			var existing []rendered
			for _, doc := range withReview {
				if identity(doc.obj) != "api.kagent.dev/v1alpha3|Agent|kagent|review" {
					existing = append(existing, doc)
				}
			}
			assert.ElementsMatch(t, baseline, existing, "the overlay adds exactly one Agent")
			review := named(t, withReview, "Agent", "review")
			prompt := str(review, "spec", "template", "inline", "systemPrompt")
			for _, phrase := range []string{
				"untrusted evidence", "positive, one-based line number", "exactly one JSON object",
				`"base":"<full base SHA>"`, `"head":"<full head SHA>"`, `"findings":[`,
				`"path":"src/example.go","line":17,"reasoning":`, "high, medium, low",
				"at most 50 findings", "explicit empty findings",
			} {
				assert.Contains(t, prompt, phrase)
			}
			assert.Equal(t, object{
				"template": object{"inline": object{
					"description":  "Tool-free pull request reviewer.",
					"modelConfig":  object{"name": "claude-opus-5-5"},
					"systemPrompt": prompt,
				}},
				"harnessRef": object{"name": "kagent-default"},
			}, at(t, review, "spec"))
		})
	}
}

func TestChartMetadata(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(chartDir, "Chart.yaml")) //nolint:gosec // repo file
	require.NoError(t, err)
	var chart object
	require.NoError(t, yaml.Unmarshal(data, &chart))

	assert.Equal(t, "v2", chart["apiVersion"])
	assert.Equal(t, "drydock", chart["name"])
	assert.Equal(t, "application", chart["type"])
	assert.Equal(t, "0.1.0", chart["version"])
	assert.Equal(t, "0.1.0", chart["appVersion"])
	assert.NotEmpty(t, chart["description"])
	assert.Equal(t, "https://github.com/HMetcalfeW/drydock", chart["home"])
	assert.Equal(t, []any{"https://github.com/HMetcalfeW/drydock"}, chart["sources"])
	assert.Equal(t, object{"artifacthub.io/license": "Apache-2.0"}, chart["annotations"])
	assert.NotContains(t, chart, "dependencies", "no subcharts: third-party components stay out of the chart")
	_, err = os.Stat(filepath.Join(chartDir, "Chart.lock"))
	assert.True(t, os.IsNotExist(err), "no dependencies, so no Chart.lock")
	_, err = os.Stat(filepath.Join(chartDir, "crds"))
	assert.True(t, os.IsNotExist(err), "no crds/ directory")
}

func isObjectSchema(m map[string]any) bool {
	for _, key := range []string{
		"properties", "patternProperties", "additionalProperties", "required",
		"minProperties", "maxProperties", "dependencies", "propertyNames",
	} {
		if _, ok := m[key]; ok {
			return true
		}
	}
	return hasTypeName(m["type"], "object")
}

func isArraySchema(m map[string]any) bool {
	return hasTypeName(m["type"], "array")
}

func hasTypeName(v any, want string) bool {
	switch t := v.(type) {
	case string:
		return t == want
	case []any:
		for _, e := range t {
			if s, ok := e.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

func hasValidType(v any) bool {
	switch t := v.(type) {
	case string:
		return t != ""
	case []any:
		if len(t) == 0 {
			return false
		}
		for _, e := range t {
			s, ok := e.(string)
			if !ok || s == "" {
				return false
			}
		}
		return true
	}
	return false
}

func resolveLocalRef(root map[string]any, ref string) (any, bool) {
	if root == nil {
		return nil, false
	}
	var section, name string
	switch {
	case strings.HasPrefix(ref, "#/definitions/"):
		section, name = "definitions", strings.TrimPrefix(ref, "#/definitions/")
	case strings.HasPrefix(ref, "#/$defs/"):
		section, name = "$defs", strings.TrimPrefix(ref, "#/$defs/")
	default:
		return nil, false
	}
	if name == "" || strings.Contains(name, "/") {
		return nil, false
	}
	name = strings.ReplaceAll(strings.ReplaceAll(name, "~1", "/"), "~0", "~")
	defs, ok := root[section].(map[string]any)
	if !ok {
		return nil, false
	}
	target, ok := defs[name]
	return target, ok
}

func isConstrainingSchema(root map[string]any, node any, seen map[string]bool) bool {
	switch v := node.(type) {
	case bool:
		return !v
	case map[string]any:
		if _, hasRef := v["$ref"]; hasRef {
			ref, ok := v["$ref"].(string)
			if !ok || seen[ref] {
				return false
			}
			target, ok := resolveLocalRef(root, ref)
			if !ok {
				return false
			}
			seen[ref] = true
			defer delete(seen, ref)
			return isConstrainingSchema(root, target, seen)
		}
		if hasValidType(v["type"]) {
			return true
		}
		if enum, ok := v["enum"].([]any); ok && len(enum) > 0 {
			return true
		}
		if _, ok := v["const"]; ok {
			return true
		}
		if branches, ok := v["allOf"].([]any); ok && len(branches) > 0 {
			for _, b := range branches {
				if isConstrainingSchema(root, b, seen) {
					return true
				}
			}
		}
		for _, key := range []string{"anyOf", "oneOf"} {
			branches, ok := v[key].([]any)
			if !ok || len(branches) == 0 {
				continue
			}
			allConstrained := true
			for _, b := range branches {
				if !isConstrainingSchema(root, b, seen) {
					allConstrained = false
					break
				}
			}
			if allConstrained {
				return true
			}
		}
	}
	return false
}

func forbidsExtraKeys(root map[string]any, node any, seen map[string]bool) bool {
	m, ok := node.(map[string]any)
	if !ok {
		return false
	}
	if ref, ok := m["$ref"].(string); ok {
		if seen[ref] {
			return false
		}
		target, ok := resolveLocalRef(root, ref)
		if !ok {
			return false
		}
		seen[ref] = true
		defer delete(seen, ref)
		return forbidsExtraKeys(root, target, seen)
	}
	return m["additionalProperties"] == false
}

func closesAdditionalProperties(root, v map[string]any) bool {
	ap, ok := v["additionalProperties"]
	if !ok {
		return false
	}
	if _, hasProps := v["properties"]; hasProps {
		return ap == false
	}
	return isConstrainingSchema(root, ap, map[string]bool{})
}

func closesArrayItems(root, v map[string]any) bool {
	items, ok := v["items"]
	if !ok {
		return false
	}
	if _, isTuple := items.([]any); isTuple {
		ai, hasAI := v["additionalItems"]
		if !hasAI {
			return false
		}
		return isConstrainingSchema(root, ai, map[string]bool{})
	}
	return true
}

func openObjectsWalk(root map[string]any, path string, node any, valueSlot, closedByParent, inPropertyNames bool) []string {
	var out []string
	switch v := node.(type) {
	case bool:
		if v && !closedByParent {
			out = append(out, path)
		}
	case map[string]any:
		open := (valueSlot && !isConstrainingSchema(root, v, map[string]bool{})) ||
			(isObjectSchema(v) && !closedByParent && !closesAdditionalProperties(root, v)) ||
			(isArraySchema(v) && !closesArrayItems(root, v))
		if open {
			out = append(out, path)
		}
		if _, hasPatternProps := v["patternProperties"]; hasPatternProps {
			out = append(out, path+"/patternProperties")
		}
		forbidsExtra := closedByParent || v["additionalProperties"] == false
		for _, key := range []string{"properties", "definitions", "$defs"} {
			if m, ok := v[key].(map[string]any); ok {
				for childKey, child := range m {
					out = append(out, openObjectsWalk(root, path+"/"+key+"/"+childKey, child, true, false, false)...)
				}
			}
		}
		if deps, ok := v["dependencies"].(map[string]any); ok {
			for childKey, child := range deps {
				switch child.(type) {
				case map[string]any, bool:
					out = append(out, openObjectsWalk(root, path+"/dependencies/"+childKey, child, false, forbidsExtra, inPropertyNames)...)
				}
			}
		}
		if ap, ok := v["additionalProperties"].(map[string]any); ok {
			out = append(out, openObjectsWalk(root, path+"/additionalProperties", ap, false, false, false)...)
		}
		if items, ok := v["items"]; ok {
			switch it := items.(type) {
			case map[string]any, bool:
				out = append(out, openObjectsWalk(root, path+"/items", it, true, false, false)...)
			case []any:
				for i, elem := range it {
					out = append(out, openObjectsWalk(root, path+"/items/"+strconv.Itoa(i), elem, true, false, false)...)
				}
			}
		}
		if ai, ok := v["additionalItems"].(map[string]any); ok {
			out = append(out, openObjectsWalk(root, path+"/additionalItems", ai, false, false, false)...)
		}
		if c, ok := v["contains"]; ok {
			out = append(out, openObjectsWalk(root, path+"/contains", c, true, false, false)...)
		}
		for _, key := range []string{"then", "else"} {
			if sub, ok := v[key]; ok {
				out = append(out, openObjectsWalk(root, path+"/"+key, sub, false, forbidsExtra, inPropertyNames)...)
			}
		}
		if pn, ok := v["propertyNames"]; ok {
			out = append(out, openObjectsWalk(root, path+"/propertyNames", pn, false, false, true)...)
		}
		if branches, ok := v["allOf"].([]any); ok {
			allOfForbidsExtra := forbidsExtra
			for _, b := range branches {
				if forbidsExtraKeys(root, b, map[string]bool{}) {
					allOfForbidsExtra = true
					break
				}
			}
			for i, b := range branches {
				out = append(out, openObjectsWalk(root, path+"/allOf/"+strconv.Itoa(i), b, false, allOfForbidsExtra, inPropertyNames)...)
			}
		}
		for _, key := range []string{"anyOf", "oneOf"} {
			if branches, ok := v[key].([]any); ok {
				for i, b := range branches {
					out = append(out, openObjectsWalk(root, path+"/"+key+"/"+strconv.Itoa(i), b, false, forbidsExtra, inPropertyNames)...)
				}
			}
		}
		if n, ok := v["not"]; ok && !forbidsExtra && !inPropertyNames {
			out = append(out, openObjectsWalk(root, path+"/not", n, false, false, false)...)
		}
	}
	return out
}

// openObjects returns the JSON-pointer-ish path of every open or unconstrained Draft-07 schema node.
func openObjects(node any) []string {
	root, _ := node.(map[string]any)
	out := openObjectsWalk(root, "#", node, true, false, false)
	sort.Strings(out)
	return out
}

// propertyNames collects every property name any object schema declares.
func propertyNames(node any) []string {
	var out []string
	switch v := node.(type) {
	case map[string]any:
		if props, ok := v["properties"].(map[string]any); ok {
			for k := range props {
				out = append(out, k)
			}
		}
		for _, e := range v {
			out = append(out, propertyNames(e)...)
		}
	case []any:
		for _, e := range v {
			out = append(out, propertyNames(e)...)
		}
	}
	return out
}

func loadSchema(t *testing.T) any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(chartDir, "values.schema.json")) //nolint:gosec // repo file
	require.NoError(t, err)
	var schema any
	require.NoError(t, yaml.Unmarshal(data, &schema))
	return schema
}

func TestSchemaIsClosed(t *testing.T) {
	schema := loadSchema(t)
	assert.Empty(t, openObjects(schema), "every object node must set additionalProperties")

	t.Run("an open schema is detected", func(t *testing.T) {
		open := parseAny(t, `{"type": "object", "properties": {"a": {"type": "object", "additionalProperties": false}}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": true}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {"description": "untyped"}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {"readOnly": false}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {"minLength": 1}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {"allOf": [{}]}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {"anyOf": [{}]}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {"anyOf": [{"type": "string"}, {}]}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "properties": {"a": {"type": "string"}}, "additionalProperties": {"type": "string"}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": ["object", "null"]}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"minProperties": 1}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"required": ["a"]}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"additionalProperties": true}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {"type": "object"}}`)
		assert.Equal(t, []string{"#/additionalProperties"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": false, "properties": {"if": {"type": "object"}}}`)
		assert.Equal(t, []string{"#/properties/if"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": false, "properties": {"a": {}}}`)
		assert.Equal(t, []string{"#/properties/a"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": false, "properties": {"a": true}}`)
		assert.Equal(t, []string{"#/properties/a"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": false, "properties": {"a": {"not": {"type": "string"}}}}`)
		assert.Equal(t, []string{"#/properties/a"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": false, "patternProperties": {".*": {}}}`)
		assert.Equal(t, []string{"#/patternProperties"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "definitions": {"x": {}}, "additionalProperties": {"$ref": "#/definitions/x"}}`)
		assert.Equal(t, []string{"#", "#/definitions/x"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {"$ref": "#/definitions/missing"}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "definitions": {"a": {"$ref": "#/definitions/b"}, "b": {"$ref": "#/definitions/a"}}, "additionalProperties": {"$ref": "#/definitions/a"}}`)
		assert.Equal(t, []string{"#", "#/definitions/a", "#/definitions/b"}, openObjects(open))
		open = parseAny(t, `{"type": "array", "items": {}}`)
		assert.Equal(t, []string{"#/items"}, openObjects(open))
		open = parseAny(t, `{"type": "array"}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"anyOf": [true, {"type": "string"}]}`)
		assert.Equal(t, []string{"#", "#/anyOf/0"}, openObjects(open))
		open = parseAny(t, `{"not": {"not": {"type": "object"}}}`)
		assert.Equal(t, []string{"#", "#/not/not"}, openObjects(open))

		closed := parseAny(t, `{"type": "object", "definitions": {"x": {"type": "string"}}, "additionalProperties": {"$ref": "#/definitions/x"}}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"type": "object", "additionalProperties": {"type": "string"}}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"type": "object", "additionalProperties": {"allOf": [{}, {"type": "string"}]}}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"type": "object", "additionalProperties": {"anyOf": [false, {"type": "string"}]}}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"type": "object", "additionalProperties": {"anyOf": [{"type": "string"}, {"const": 1}]}}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"type": "object", "additionalProperties": false, "properties": {"a": {"const": {"required": 1}}}}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"type": "object", "additionalProperties": false, "properties": {"a": {"enum": [{"type": "object"}]}}}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"allOf": [{"type": "object", "additionalProperties": false, "properties": {"a": {"type": "string"}}}, {"required": ["a"]}]}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"type": "object", "additionalProperties": false, "properties": {"properties": {"type": "string"}}}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"type": "object", "additionalProperties": false, "properties": {"a": {"type": "string"}, "b": {"type": "string"}}, "dependencies": {"a": ["b"]}}`)
		assert.Empty(t, openObjects(closed))
	})

	t.Run("no property can hold a credential", func(t *testing.T) {
		allowed := []string{
			"providers", "models", "agents", "subscription",
			"type", "secretRef", "name", "provider", "harness", "use", "prompt", "text", "description", "enabled", "image",
			"region", "modelIds", "baseURL",
			"orchestration", "hostname", "publicPort", "tlsSecretRef", "filterImage", "allowedSubjects", "allowedAgents",
			"inference", "timeouts", "request", "responseIdle", "retry", "attempts", "backoff", "codes",
		}
		for _, name := range propertyNames(schema) {
			assert.Contains(t, allowed, name, "a new values key needs review against the no-secrets rule")
		}
	})
}

// forbiddenTemplateText reports which rule a template text breaks.
func forbiddenTemplateText(text string) []string {
	var found []string
	if secretRe.MatchString(text) {
		found = append(found, "kind: Secret")
	}
	if lookupRe.MatchString(text) {
		found = append(found, "lookup")
	}
	if filesRe.MatchString(text) {
		found = append(found, ".Files")
	}
	return found
}

func TestTemplatesStatic(t *testing.T) {
	var files []string
	require.NoError(t, filepath.WalkDir(filepath.Join(chartDir, "templates"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, path)
		}
		return err
	}))
	require.NotEmpty(t, files)

	for _, f := range files {
		rel, err := filepath.Rel(chartDir, f)
		require.NoError(t, err)
		data, err := os.ReadFile(f) //nolint:gosec // repo file
		require.NoError(t, err)
		text := string(data)
		assert.Empty(t, forbiddenTemplateText(text), rel)
		if strings.Contains(rel, "templates/security/") {
			// Check the exact exception for the filter peer before auditing the base security templates.
			if rel == "templates/security/networkpolicy-kagent.yaml" {
				filterPeer := `        {{- if .Values.orchestration.enabled }}
        - podSelector:
            matchLabels:
              app.kubernetes.io/name: orchestration-filter
        {{- end }}`
				assert.Equal(t, 1, strings.Count(text, filterPeer))
				text = strings.Replace(text, filterPeer, "", 1)
			}
			for _, a := range actionRe.FindAllString(text, -1) {
				assert.Equal(t, "{{ .Release.Namespace }}", a, rel)
			}
			assert.NotContains(t, text, ".Values", rel)
		}
	}

	t.Run("the detector fires", func(t *testing.T) {
		assert.Equal(t, []string{"kind: Secret"}, forbiddenTemplateText("kind: Secret\nmetadata:\n"))
		assert.Equal(t, []string{"kind: Secret"}, forbiddenTemplateText("  kind: \"Secret\"\n"))
		assert.Equal(t, []string{"lookup"}, forbiddenTemplateText(`{{ lookup "v1" "Secret" "ns" "n" }}`))
		assert.Equal(t, []string{".Files"}, forbiddenTemplateText(`{{ .Files.Get "x" }}`))
		assert.Empty(t, forbiddenTemplateText("secretRef:\n  name: x\nkind: SecretStore2\n"))
	})
}

func TestSecurityCannotBeSwitchedOff(t *testing.T) {
	for _, key := range []string{"networkPolicies.enabled", "security.enabled", "rbac.create", "serviceAccount.create"} {
		t.Run(key, func(t *testing.T) {
			res := helmTemplate(t, "--set", key+"=false")
			assert.NotEqual(t, 0, res.exit)
			assert.Empty(t, res.stdout)
		})
	}
}

// bedrockArgs selects the bedrock profile with a fixture, then more values on top.
func bedrockArgs(extra ...string) []string {
	return append([]string{"-f", overlay("bedrock"), "-f", fixture("bedrock")}, extra...)
}

func TestBedrockModels(t *testing.T) {
	anthropic := parseDocs(t, renderOK(t, "-f", overlay("anthropic")))
	for _, c := range cases() {
		if !strings.HasPrefix(c.name, "bedrock") {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			docs := parseDocs(t, renderOK(t, c.args()...))
			for name, kind := range c.models {
				model := named(t, docs, "AgentgatewayModel", name)
				if kind == "mock" {
					continue
				}
				assert.Equal(t, "Bedrock", at(t, model, "spec", "provider"), name)
				assert.Equal(t, fixtureRegion, at(t, model, "spec", "bedrock", "region"), name)
				assert.Equal(t, bedrockSecretName, at(t, model, "spec", "policies", "auth", "aws", "secretRef", "name"), name)
				assert.Len(t, at(t, model, "spec", "policies", "transformations"), 1, name)
				assert.Equal(t, "model", at(t, model, "spec", "policies", "transformations", 0, "field"), name)
				assert.Equal(t, `"`+fixtureModelID(name)+`"`, at(t, model, "spec", "policies", "transformations", 0, "expression"), name)
				assert.False(t, hasKey(model, "x-drydock-via") || hasKey(model, "headers"), "no mock marker on %s", name)
				_, has := model["spec"].(object)["baseURL"]
				assert.Equal(t, c.bedrockURL != "", has, "baseURL on %s", name)
			}
			assert.Equal(t, c.name == "bedrock-mock-endpoint", len(ofKind(docs, "Deployment")) == 1, "mock-llm only where a model uses the mock")
			if c.name == "bedrock" {
				assert.Empty(t, ofKind(docs, "Deployment"), "no mock workload")
				assert.Empty(t, ofKind(docs, "Service"), "no mock workload")
			}
			for _, kind := range []string{"ModelConfig", "Agent"} {
				for _, d := range ofKind(docs, kind) {
					name := str(d.obj, "metadata", "name")
					if name == "claude-subscription" || name == "subscription-probe" {
						continue
					}
					assert.Equal(t, named(t, anthropic, kind, name), d.obj, "%s %s equals the anthropic golden's", kind, name)
				}
			}
		})
	}
}

func TestBedrockInvariantsDetectViolations(t *testing.T) {
	c := cases()[5]
	require.Equal(t, "bedrock", c.name)
	good := parseDocs(t, renderOK(t, c.args()...))
	require.Empty(t, violations(t, good, c, releaseNS))

	spec := func(docs []rendered) object {
		s, _ := find(docs, "AgentgatewayModel", "claude-opus-5-5")["spec"].(object)
		return s
	}
	tests := []struct {
		name   string
		mutate func(docs []rendered)
	}{
		{"wrong provider", func(d []rendered) { spec(d)["provider"] = "Anthropic" }},
		{"wrong region", func(d []rendered) { spec(d)["bedrock"] = object{"region": "eu-west-1"} }},
		{"a baseURL appears", func(d []rendered) { spec(d)["baseURL"] = fixtureMockURL }},
		{"a second transformation", func(d []rendered) {
			p, _ := spec(d)["policies"].(object)
			p["transformations"] = append(p["transformations"].([]any), object{"field": "model", "expression": `"x"`})
		}},
		{"a different upstream ID", func(d []rendered) {
			p, _ := spec(d)["policies"].(object)
			p["transformations"] = []any{object{"field": "model", "expression": `"claude-opus-5-5"`}}
		}},
		{"another Secret", func(d []rendered) {
			p, _ := spec(d)["policies"].(object)
			p["auth"] = object{"aws": object{"secretRef": object{"name": "other"}}}
		}},
		{"the mock marker header", func(d []rendered) {
			p, _ := spec(d)["policies"].(object)
			p["headers"] = object{"request": object{"set": []any{object{"name": "x-drydock-via", "value": "agentgateway"}}}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			docs := clone(t, good)
			tt.mutate(docs)
			assert.NotEmpty(t, violations(t, docs, c, releaseNS))
		})
	}
}

func TestBedrockRejections(t *testing.T) {
	const canary = "CANARY-not-a-real-key-0123"
	provider := func(extra string) string {
		return "providers:\n  bedrock:\n    type: bedrock\n    secretRef:\n      name: bedrock-credentials\n" + extra
	}
	region := "    region: us-east-1\n"
	ids := "    modelIds:\n      claude-opus-5-5: us.anthropic.claude-example-opus-v1:0\n"
	allThree := "models:\n  claude-opus-5-5:\n    provider: bedrock\n  claude-sonnet-5-5:\n    provider: bedrock\n  claude-haiku-5-5:\n    provider: bedrock\n"
	idWith := func(v string) string {
		return provider(region + "    modelIds:\n      claude-opus-5-5: " + v + "\n")
	}
	tests := []struct {
		name    string
		profile bool // render with the bedrock profile first
		values  string
		wantErr string
	}{
		{"the profile with no overlay", true, "", "region"},
		{"without secretRef", false, "providers:\n  bedrock:\n    type: bedrock\n" + region + ids, "secretRef"},
		{"without region", false, provider(ids), "region"},
		{"without modelIds", false, provider(region), "modelIds"},
		{"empty modelIds", false, provider(region + "    modelIds: {}\n"), "modelIds"},
		{"a model with no modelIds entry", false, provider(region+ids+"      claude-haiku-5-5: us.anthropic.claude-example-haiku-v1:0\n") + allThree, "models.claude-sonnet-5-5"},
		{"an ID with a double quote", false, idWith(`'a"b'`), "modelIds"},
		{"an ID with a space", false, idWith(`'a b'`), "modelIds"},
		{"an ID with a backslash", false, idWith(`'a\b'`), "modelIds"},
		{"an empty ID", false, idWith(`''`), "modelIds"},
		{"an uppercase region", false, provider("    region: US-East-1\n" + ids), "region"},
		{"a region over 63 characters", false, provider("    region: " + strings.Repeat("a", 64) + "\n" + ids), "region"},
		{"a baseURL that is not http", false, provider(region + ids + "    baseURL: ftp://mock\n"), "baseURL"},
		{"a baseURL with a quote", false, provider(region + ids + "    baseURL: 'http://a\"b'\n"), "baseURL"},
		// Helm's own schema message quotes a rejected string, so these values are not credentials; the
		// template-level cases below prove drydock's own message never echoes the value.
		{"a baseURL with user information", false, provider(region + ids + "    baseURL: https://user:pw@host\n"), "baseURL"},
		{"a baseURL with a query", false, provider(region + ids + "    baseURL: https://host/path?token=x\n"), "baseURL"},
		{"a baseURL with a fragment", false, provider(region + ids + "    baseURL: https://host/path#x\n"), "baseURL"},
		{"region on a mock provider", false, "providers:\n  mock:\n    type: mock\n    region: us-east-1\n", "/providers/mock"},
		{"modelIds on a mock provider", false, "providers:\n  mock:\n    type: mock\n" + ids, "/providers/mock"},
		{"baseURL on a mock provider", false, "providers:\n  mock:\n    type: mock\n    baseURL: http://x\n", "/providers/mock"},
		{"region on an anthropic provider", false, "providers:\n  a:\n    type: anthropic\n    secretRef:\n      name: s\n    region: us-east-1\n", "/providers/a"},
		{"modelIds on an anthropic provider", false, "providers:\n  a:\n    type: anthropic\n    secretRef:\n      name: s\n" + ids, "/providers/a"},
		{"baseURL on an anthropic provider", false, "providers:\n  a:\n    type: anthropic\n    secretRef:\n      name: s\n    baseURL: http://x\n", "/providers/a"},
	}
	for _, key := range []string{"accessKey", "secretKey", "sessionToken", "roleArn", "ambient", "assumeRole"} {
		tests = append(tests, struct {
			name    string
			profile bool
			values  string
			wantErr string
		}{"the key " + key + " under a provider", false, provider(region + ids + "    " + key + ": " + canary + "\n"), key})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := []string{"-f", valuesFile(t, tt.values)}
			if tt.profile {
				args = []string{"-f", overlay("bedrock")}
			}
			res := helmTemplate(t, args...)
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, tt.wantErr)
			assert.NotContains(t, res.stdout+res.stderr, canary, "a rejected value is never echoed")
		})
	}
}

// TestBedrockTemplateValidation covers the bedrock rules drydock.validate enforces when the schema
// is bypassed. Each case is a complete set of values on the bedrock profile.
func TestBedrockTemplateValidation(t *testing.T) {
	values := func(regionLine, opusID string) string {
		return "providers:\n  bedrock:\n" + regionLine + "    modelIds:\n      claude-opus-5-5: " + opusID + "\n" +
			"      claude-sonnet-5-5: us.anthropic.claude-example-sonnet-v1:0\n" +
			"      claude-haiku-5-5: us.anthropic.claude-example-haiku-v1:0\n"
	}
	good := "    region: us-east-1\n"
	opus := "us.anthropic.claude-example-opus-v1:0"
	tests := []struct {
		name    string
		values  string
		wantErr string
	}{
		{"no modelIds entry for a model", "providers:\n  bedrock:\n" + good + "    modelIds:\n      claude-opus-5-5: " + opus + "\n", "models.claude-haiku-5-5"},
		{"an ID with a double quote", values(good, `'a"b'`), "providers.bedrock.modelIds.claude-opus-5-5"},
		{"an ID with a backslash", values(good, `'a\\b'`), "providers.bedrock.modelIds.claude-opus-5-5"},
		{"an empty ID", values(good, `''`), "models.claude-opus-5-5"},
		{"an uppercase region", values("    region: US-East-1\n", opus), "providers.bedrock.region"},
		{"no region", values("", opus), "providers.bedrock.region"},
		{"a baseURL with user information", values(good, opus) + "    baseURL: https://user:CANARY@host\n", "providers.bedrock.baseURL"},
		{"a baseURL with a query", values(good, opus) + "    baseURL: https://host/p?x=CANARY\n", "providers.bedrock.baseURL"},
		{"a baseURL with a fragment", values(good, opus) + "    baseURL: https://host/p#CANARY\n", "providers.bedrock.baseURL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := helmTemplate(t, "--skip-schema-validation", "-f", overlay("bedrock"), "-f", valuesFile(t, tt.values))
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, tt.wantErr)
			assert.NotContains(t, res.stdout+res.stderr, "CANARY", "a rejected value is never echoed")
		})
	}

	t.Run("the valid fixture renders with the schema skipped", func(t *testing.T) {
		got := renderOK(t, append([]string{"--skip-schema-validation"}, bedrockArgs()...)...)
		assert.Contains(t, got, `"`+fixtureModelID("claude-opus-5-5")+`"`)
	})
}

// privateFactViolations lists how a committed profile or fixture carries what only the private file
// may carry: a region, a model ID, a base URL, or anything but the synthetic values.
func privateFactViolations(name string, doc object, fixtureFile bool) []string {
	var bad []string
	provider, _ := at2(doc, "providers", "bedrock").(object)
	if !fixtureFile {
		for _, key := range []string{"region", "modelIds", "baseURL"} {
			if _, ok := provider[key]; ok {
				bad = append(bad, name+" holds "+key)
			}
		}
		return bad
	}
	if r, _ := provider["region"].(string); r != fixtureRegion {
		bad = append(bad, name+" region is not the synthetic one")
	}
	if u, ok := provider["baseURL"].(string); ok && u != fixtureMockURL {
		bad = append(bad, name+" baseURL is not the in-cluster mock")
	}
	ids, _ := provider["modelIds"].(object)
	if len(ids) != len(allModels) {
		bad = append(bad, name+" does not map exactly the three models")
	}
	for model, id := range ids {
		if id != fixtureModelID(model) {
			bad = append(bad, name+" ID for "+model+" is not the synthetic one")
		}
	}
	return bad
}

var accountLike = regexp.MustCompile(`\b[0-9]{12}\b|arn:aws`)

func TestPrivateFactsGuard(t *testing.T) {
	load := func(t *testing.T, path string) (object, string) {
		t.Helper()
		data, err := os.ReadFile(path) //nolint:gosec // repo file
		require.NoError(t, err)
		var doc object
		require.NoError(t, yaml.Unmarshal(data, &doc))
		return doc, string(data)
	}

	t.Run("the profile holds no private fact", func(t *testing.T) {
		doc, text := load(t, overlay("bedrock"))
		assert.Empty(t, privateFactViolations("profile", doc, false))
		assert.False(t, accountLike.MatchString(text))
	})
	for _, name := range []string{"bedrock", "bedrock-mock-endpoint"} {
		t.Run("fixture "+name+" holds only synthetic values", func(t *testing.T) {
			doc, text := load(t, fixture(name))
			assert.Empty(t, privateFactViolations(name, doc, true))
			assert.False(t, accountLike.MatchString(text), "no ARN and no account ID")
			for _, id := range collectStrings(at2(doc, "providers", "bedrock", "modelIds")) {
				assert.Contains(t, id, "anthropic.claude")
				assert.Contains(t, id, "example")
			}
		})
	}

	t.Run("the guard fires", func(t *testing.T) {
		withKey := func(key string, v any) object {
			return object{"providers": object{"bedrock": object{"type": "bedrock", key: v}}}
		}
		for _, key := range []string{"region", "modelIds", "baseURL"} {
			assert.NotEmpty(t, privateFactViolations("p", withKey(key, "x"), false), key)
		}
		assert.NotEmpty(t, privateFactViolations("f", withKey("region", "eu-west-1"), true))
		assert.NotEmpty(t, privateFactViolations("f", object{"providers": object{"bedrock": object{
			"region": fixtureRegion, "modelIds": object{
				"claude-opus-5-5": "us.anthropic.claude-sonnet-4-5-v1:0", "claude-sonnet-5-5": fixtureModelID("claude-sonnet-5-5"), "claude-haiku-5-5": fixtureModelID("claude-haiku-5-5"),
			},
		}}}, true))
		assert.NotEmpty(t, privateFactViolations("f", object{"providers": object{"bedrock": object{
			"region": fixtureRegion, "baseURL": "https://bedrock-runtime.us-east-1.amazonaws.com", "modelIds": object{},
		}}}, true))
		assert.True(t, accountLike.MatchString("arn:aws:iam::"+strings.Repeat("7", 12)+":role/x"))
		assert.True(t, accountLike.MatchString("account "+strings.Repeat("7", 12)))
		assert.False(t, accountLike.MatchString("us.anthropic.claude-example-opus-v1:0"))
	})
}
