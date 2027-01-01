package hack_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lintImage is the digest-pinned subscription image hack/lint-chart.sh renders with.
const lintImage = "registry.test:5000/drydock/claude-subscription@sha256:" +
	"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// lintFixture is lint-chart.sh with a two-profile chart and stub helm and kubeconform that fail on the
// FAIL variables they read.
func lintFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "lint-chart.sh")
	f.write(t, "charts/drydock/Chart.yaml", "name: drydock\n")
	f.write(t, "charts/drydock/profiles/alpha.yaml", "x: 1\n")
	f.write(t, "charts/drydock/profiles/beta.yaml", "x: 2\n")
	f.write(t, "install/crd-schemas/api.kagent.dev/agent_v1alpha3.json", "{}\n")
	f.write(t, "install/core-schemas/SOURCE", coreSource(t, filepath.Join(f.root, "install", "versions.env")))
	f.write(t, "test/e2e/testdata/agents/a.yaml", "kind: Agent\n")
	f.stub(t, "helm", `case "$1" in
  lint) [ -z "$HELM_LINT_FAIL" ] || exit 1
    [ -z "$HELM_LINT_FAIL_MATCH" ] || case "$*" in *"$HELM_LINT_FAIL_MATCH"*) exit 1 ;; esac ;;
  template) [ -z "$HELM_TEMPLATE_FAIL" ] || exit 1; echo "kind: Agent" ;;
esac`)
	f.stub(t, "kubeconform", `cat >/dev/null
[ -z "$KUBECONFORM_FAIL" ] || exit 1
[ -z "$KUBECONFORM_FAIL_NTH" ] || [ "$(grep -c '^kubeconform' "$REC/calls.log")" -ne "$KUBECONFORM_FAIL_NTH" ] || exit 1`)
	return f
}

// coreSource is the install/core-schemas/SOURCE that matches the pins of a versions.env.
func coreSource(t *testing.T, versionsEnv string) string {
	t.Helper()
	versions := parseEnvFile(t, versionsEnv)
	require.NotEmpty(t, versions["KUBERNETES_VERSION"])
	require.Regexp(t, `^[0-9a-f]{40}$`, versions["KUBERNETES_JSON_SCHEMA_REF"], "pinned to a full commit, not a branch")
	return "KUBERNETES_VERSION=" + versions["KUBERNETES_VERSION"] +
		"\nKUBERNETES_JSON_SCHEMA_REF=" + versions["KUBERNETES_JSON_SCHEMA_REF"] + "\n"
}

func (f *fixture) lint(t *testing.T, extra ...string) result {
	t.Helper()
	extra = append(extra,
		"KUBECONFORM="+filepath.Join(f.stubs, "kubeconform"),
		"LINT_CHART_DIR="+filepath.Join(f.root, "charts", "drydock"))
	return f.run(t, "lint-chart.sh", nil, extra...)
}

func TestLintChartValueSets(t *testing.T) {
	t.Parallel()
	f := lintFixture(t)
	res := f.lint(t)
	require.Equal(t, 0, res.code, res.stderr)

	chart := filepath.Join(f.root, "charts", "drydock")
	sub := []string{"--set", "subscription.enabled=true", "--set-string", "subscription.image=" + lintImage}
	sets := [][]string{
		nil,
		{"-f", filepath.Join(chart, "profiles", "alpha.yaml")},
		{"-f", filepath.Join(chart, "profiles", "beta.yaml")},
		sub,
	}
	var wantHelm []string
	for _, s := range sets {
		wantHelm = append(wantHelm,
			strings.Join(append([]string{"helm", "lint", "--strict", chart, "--namespace", "drydock-inference"}, s...), "\t"),
			strings.Join(append([]string{"helm", "template", "drydock", chart, "--namespace", "drydock-inference"}, s...), "\t"))
	}
	assert.Equal(t, wantHelm, f.callsTo(t, "helm"))

	versions := parseEnvFile(t, filepath.Join(f.root, "install", "versions.env"))
	calls := f.callsTo(t, "kubeconform")
	common := strings.Join([]string{
		"-strict", "-summary", "-kubernetes-version", versions["KUBERNETES_VERSION"],
		"-schema-location", filepath.Join(f.root, "install", "crd-schemas") + "/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json",
		"-schema-location", filepath.Join(f.root, "install", "core-schemas") + "/{{.ResourceKind}}{{.KindSuffix}}.json",
	}, "\t")
	want := []string{
		"kubeconform\t" + common + "\t-",
		"kubeconform\t" + common + "\t-",
		"kubeconform\t" + common + "\t-",
		"kubeconform\t" + common + "\t-",
		"kubeconform\t" + common + "\t" + filepath.Join(f.root, "charts", "testdata", "golden"),
		"kubeconform\t" + common + "\t" + filepath.Join(f.root, "test", "e2e", "testdata"),
	}
	assert.Equal(t, want, calls)
	for _, c := range calls {
		assert.NotContains(t, c, "-ignore-missing-schemas")
		assert.NotContains(t, c, "://", "no schema comes from the network")
	}
}

// TestLintChartProfileFixtures: a profile with fixtures is linted with each, never alone.
func TestLintChartProfileFixtures(t *testing.T) {
	t.Parallel()
	f := lintFixture(t)
	f.write(t, "charts/testdata/overlay/alpha.yaml", "y: 1\n")
	f.write(t, "charts/testdata/overlay/alpha-extra.yaml", "y: 2\n")
	f.write(t, "charts/testdata/overlay/gamma.yaml", "y: 3\n") // no profile gamma: never linted
	res := f.lint(t)
	require.Equal(t, 0, res.code, res.stderr)

	chart := filepath.Join(f.root, "charts", "drydock")
	overlay := filepath.Join(f.root, "charts", "testdata", "overlay")
	sub := []string{"--set", "subscription.enabled=true", "--set-string", "subscription.image=" + lintImage}
	sets := [][]string{
		nil,
		{"-f", filepath.Join(chart, "profiles", "alpha.yaml"), "-f", filepath.Join(overlay, "alpha.yaml")},
		{"-f", filepath.Join(chart, "profiles", "alpha.yaml"), "-f", filepath.Join(overlay, "alpha-extra.yaml")},
		{"-f", filepath.Join(chart, "profiles", "beta.yaml")},
		sub,
	}
	var wantHelm []string
	for _, s := range sets {
		wantHelm = append(wantHelm,
			strings.Join(append([]string{"helm", "lint", "--strict", chart, "--namespace", "drydock-inference"}, s...), "\t"),
			strings.Join(append([]string{"helm", "template", "drydock", chart, "--namespace", "drydock-inference"}, s...), "\t"))
	}
	assert.Equal(t, wantHelm, f.callsTo(t, "helm"), "alpha only with each fixture, never alone; beta alone; gamma not at all")
	assert.Len(t, f.callsTo(t, "kubeconform"), 7, "five value sets, the goldens and the e2e data")
	assert.Contains(t, res.stderr, "helm lint --strict: profile alpha with alpha-extra\n")
	assert.Contains(t, res.stderr, "helm lint --strict: profile alpha with alpha\n")
	assert.NotContains(t, res.stderr, "profile gamma")
}

// TestLintChartOpenRouterWithItsExample: the openrouter profile is wiring only (no host, no model), so it is
// never linted alone and never with a fixture alone: it is linted with the example deployment, and with each
// fixture laid after the example. Other profiles are unchanged, and a profile with the name does not need the
// example to exist unless it is the openrouter one.
func TestLintChartOpenRouterWithItsExample(t *testing.T) {
	t.Parallel()
	t.Run("the example goes before the fixtures", func(t *testing.T) {
		t.Parallel()
		f := lintFixture(t)
		f.write(t, "charts/drydock/profiles/openrouter.yaml", "x: 3\n")
		f.write(t, "examples/openrouter-deployment.yaml", "y: 4\n")
		f.write(t, "charts/testdata/overlay/openrouter-mock-endpoint.yaml", "y: 5\n")
		f.write(t, "charts/testdata/overlay/openrouter-other.yaml", "y: 6\n")
		res := f.lint(t)
		require.Equal(t, 0, res.code, res.stderr)

		chart := filepath.Join(f.root, "charts", "drydock")
		profile := filepath.Join(chart, "profiles", "openrouter.yaml")
		example := filepath.Join(f.root, "examples", "openrouter-deployment.yaml")
		overlay := filepath.Join(f.root, "charts", "testdata", "overlay")
		sub := []string{"--set", "subscription.enabled=true", "--set-string", "subscription.image=" + lintImage}
		sets := [][]string{
			nil,
			{"-f", filepath.Join(chart, "profiles", "alpha.yaml")},
			{"-f", filepath.Join(chart, "profiles", "beta.yaml")},
			{"-f", profile, "-f", example},
			{"-f", profile, "-f", example, "-f", filepath.Join(overlay, "openrouter-mock-endpoint.yaml")},
			{"-f", profile, "-f", example, "-f", filepath.Join(overlay, "openrouter-other.yaml")},
			sub,
		}
		var wantHelm []string
		for _, s := range sets {
			wantHelm = append(wantHelm,
				strings.Join(append([]string{"helm", "lint", "--strict", chart, "--namespace", "drydock-inference"}, s...), "\t"),
				strings.Join(append([]string{"helm", "template", "drydock", chart, "--namespace", "drydock-inference"}, s...), "\t"))
		}
		assert.Equal(t, wantHelm, f.callsTo(t, "helm"))
		assert.Contains(t, res.stderr, "helm lint --strict: profile openrouter with openrouter-deployment\n")
		assert.Contains(t, res.stderr, "helm lint --strict: profile openrouter with openrouter-deployment and openrouter-mock-endpoint\n")
		assert.NotContains(t, res.stderr, "helm lint --strict: profile openrouter\n", "never alone")
		assert.NotContains(t, res.stderr, "profile alpha with openrouter-deployment", "only the openrouter profile takes the example")
	})

	t.Run("with no fixture it is still linted, with the example", func(t *testing.T) {
		t.Parallel()
		f := lintFixture(t)
		f.write(t, "charts/drydock/profiles/openrouter.yaml", "x: 3\n")
		f.write(t, "examples/openrouter-deployment.yaml", "y: 4\n")
		res := f.lint(t)
		require.Equal(t, 0, res.code, res.stderr)
		chart := filepath.Join(f.root, "charts", "drydock")
		want := strings.Join([]string{"helm", "lint", "--strict", chart, "--namespace", "drydock-inference",
			"-f", filepath.Join(chart, "profiles", "openrouter.yaml"), "-f", filepath.Join(f.root, "examples", "openrouter-deployment.yaml")}, "\t")
		assert.Contains(t, f.callsTo(t, "helm"), want)
		assert.Len(t, f.callsTo(t, "helm"), 10, "defaults, alpha, beta, openrouter with the example, subscription: a lint and a template each")
	})

	t.Run("a missing example fails the lint, before any render of that profile", func(t *testing.T) {
		t.Parallel()
		f := lintFixture(t)
		f.write(t, "charts/drydock/profiles/openrouter.yaml", "x: 3\n")
		res := f.lint(t)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "openrouter-deployment.yaml is missing")
		for _, call := range f.callsTo(t, "helm") {
			assert.NotContains(t, call, "openrouter.yaml", "the profile is never linted without its example")
		}
	})

	t.Run("a failing lint of the profile with the example names it", func(t *testing.T) {
		t.Parallel()
		f := lintFixture(t)
		f.write(t, "charts/drydock/profiles/openrouter.yaml", "x: 3\n")
		f.write(t, "examples/openrouter-deployment.yaml", "y: 4\n")
		res := f.lint(t, "HELM_LINT_FAIL_MATCH=openrouter-deployment.yaml")
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "helm lint failed for profile openrouter with openrouter-deployment")
	})
}

func TestLintChartProfileFixtureFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		env        []string
		wantStderr string
	}{
		{"a fixture that fails helm lint", []string{"HELM_LINT_FAIL_MATCH=alpha-extra.yaml"}, "helm lint failed for profile alpha with alpha-extra"},
		{"a fixture whose render is invalid", []string{"KUBECONFORM_FAIL_NTH=2"}, "rendered manifests are invalid for profile alpha with alpha\n"},
		{"the second fixture's render is invalid", []string{"KUBECONFORM_FAIL_NTH=3"}, "rendered manifests are invalid for profile alpha with alpha-extra\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := lintFixture(t)
			f.write(t, "charts/testdata/overlay/alpha.yaml", "y: 1\n")
			f.write(t, "charts/testdata/overlay/alpha-extra.yaml", "y: 2\n")
			res := f.lint(t, tc.env...)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
		})
	}
}

func TestLintChartFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		env        []string
		prep       func(*testing.T, *fixture)
		wantStderr string
		wantHelm   int // helm calls made before the script stopped
		wantConf   int // kubeconform calls made before the script stopped
	}{
		{name: "helm lint fails", env: []string{"HELM_LINT_FAIL=1"},
			wantStderr: "helm lint failed for defaults", wantHelm: 1},
		{name: "helm template fails", env: []string{"HELM_TEMPLATE_FAIL=1"},
			wantStderr: "rendered manifests are invalid for defaults", wantHelm: 2, wantConf: 1},
		{name: "kubeconform rejects a render", env: []string{"KUBECONFORM_FAIL=1"},
			wantStderr: "rendered manifests are invalid for defaults", wantHelm: 2, wantConf: 1},
		{name: "kubeconform rejects the subscription render", env: []string{"KUBECONFORM_FAIL_NTH=4"},
			wantStderr: "rendered manifests are invalid for subscription", wantHelm: 8, wantConf: 4},
		{name: "kubeconform rejects the goldens", env: []string{"KUBECONFORM_FAIL_NTH=5"},
			wantStderr: "charts/testdata/golden is invalid", wantHelm: 8, wantConf: 5},
		{name: "kubeconform rejects the e2e test data", env: []string{"KUBECONFORM_FAIL_NTH=6"},
			wantStderr: "test/e2e/testdata is invalid", wantHelm: 8, wantConf: 6},
		{name: "no schema directory", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.RemoveAll(filepath.Join(f.root, "install", "crd-schemas")))
		}, wantStderr: "crd-schemas.sh --update"},
		{name: "no overlays", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.RemoveAll(filepath.Join(f.root, "charts", "drydock", "profiles")))
		}, wantStderr: "no profile overlays", wantHelm: 2, wantConf: 1},
		{name: "no pinned Kubernetes version", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			f.write(t, "install/versions.env", "GO_VERSION=1.27.4\n")
		}, wantStderr: "KUBERNETES_VERSION is not set"},
		{name: "no pinned schema commit", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			f.write(t, "install/versions.env", "GO_VERSION=1.27.4\nKUBERNETES_VERSION=1.37.0\n")
		}, wantStderr: "KUBERNETES_JSON_SCHEMA_REF is not set"},
		{name: "no committed core schemas", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.RemoveAll(filepath.Join(f.root, "install", "core-schemas")))
		}, wantStderr: "core-schemas/SOURCE is missing; run hack/crd-schemas.sh --update"},
		{name: "KUBERNETES_VERSION bumped without regenerating", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			bumpPin(t, f, "KUBERNETES_VERSION", "1.99.0")
		}, wantStderr: "were not made from KUBERNETES_VERSION 1.99.0"},
		{name: "KUBERNETES_JSON_SCHEMA_REF bumped without regenerating", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			bumpPin(t, f, "KUBERNETES_JSON_SCHEMA_REF", strings.Repeat("b", 40))
		}, wantStderr: "at KUBERNETES_JSON_SCHEMA_REF " + strings.Repeat("b", 40) +
			", which install/versions.env pins; run hack/crd-schemas.sh --update"},
		{name: "no helm", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(f.stubs, "helm")))
		}, wantStderr: "helm not found"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := lintFixture(t)
			if tc.prep != nil {
				tc.prep(t, f)
			}
			res := f.lint(t, tc.env...)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
			assert.Len(t, f.callsTo(t, "helm"), tc.wantHelm)
			assert.Len(t, f.callsTo(t, "kubeconform"), tc.wantConf)
		})
	}
}

// bumpPin rewrites one pin of the fixture's versions.env and leaves the committed schemas as they were.
func bumpPin(t *testing.T, f *fixture, name, value string) {
	t.Helper()
	path := filepath.Join(f.root, "install", "versions.env")
	old := parseEnvFile(t, path)[name]
	require.NotEmpty(t, old)
	data := readFileString(t, path)
	require.Contains(t, data, "\n"+name+"="+old+"\n")
	writeFile(t, path, strings.Replace(data, "\n"+name+"="+old+"\n", "\n"+name+"="+value+"\n", 1), 0o600)
}

func TestLintChartResolvesGoToolOnce(t *testing.T) {
	t.Parallel()
	t.Run("resolves go tool kubeconform once", func(t *testing.T) {
		t.Parallel()
		f := lintFixture(t)
		f.stub(t, "go", `printf '%s\n' "`+filepath.Join(f.stubs, "kubeconform")+`"`)
		res := f.run(t, "lint-chart.sh", nil,
			"LINT_CHART_DIR="+filepath.Join(f.root, "charts", "drydock"))
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, []string{"go\ttool\t-n\tkubeconform"}, f.callsTo(t, "go"), "go tool -n runs once per script invocation")
		assert.Len(t, f.callsTo(t, "kubeconform"), 6)
	})
	t.Run("fails when go tool -n kubeconform fails", func(t *testing.T) {
		t.Parallel()
		f := lintFixture(t)
		f.stub(t, "go", `exit 1`)
		res := f.run(t, "lint-chart.sh", nil,
			"LINT_CHART_DIR="+filepath.Join(f.root, "charts", "drydock"))
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "could not locate go tool kubeconform")
		assert.Empty(t, f.callsTo(t, "helm"))
		assert.Empty(t, f.callsTo(t, "kubeconform"))
	})
	t.Run("fails when go tool -n kubeconform prints empty output", func(t *testing.T) {
		t.Parallel()
		f := lintFixture(t)
		f.stub(t, "go", `exit 0`)
		res := f.run(t, "lint-chart.sh", nil,
			"LINT_CHART_DIR="+filepath.Join(f.root, "charts", "drydock"))
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "could not locate go tool kubeconform")
		assert.Empty(t, f.callsTo(t, "helm"))
		assert.Empty(t, f.callsTo(t, "kubeconform"))
	})
}

// --- real helm and kubeconform ---------------------------------------------------------------

var (
	kubeconformBinMu   sync.Mutex
	kubeconformBinPath string
)

func failOrSkipPrereq(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("CI") == "true" || os.Getenv("GITHUB_ACTIONS") == "true" {
		t.Fatalf(format, args...)
	}
	t.Skipf(format, args...)
}

func resolveKubeconformBin(repo string) (string, error) {
	kubeconformBinMu.Lock()
	defer kubeconformBinMu.Unlock()
	if kubeconformBinPath != "" {
		return kubeconformBinPath, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "tool", "-n", "kubeconform")
	cmd.Dir = repo
	bin, err := cmd.Output()
	if err != nil {
		return "", err
	}
	resolved := strings.TrimSpace(string(bin))
	if resolved == "" {
		return "", errors.New("empty path from go tool -n kubeconform")
	}
	kubeconformBinPath = resolved
	return resolved, nil
}

func realKubeconform(t *testing.T, repo string) string {
	t.Helper()
	bin, err := resolveKubeconformBin(repo)
	if err != nil {
		failOrSkipPrereq(t, "go tool kubeconform is unavailable: %v", err)
	}
	return bin
}

// realLint runs hack/lint-chart.sh from root against the pinned helm and the repo's kubeconform, with
// every proxy variable pointed at a closed port: the script needs no network. It skips locally and fails
// in CI when prerequisites are unavailable.
func realLint(t *testing.T, root, chart string) result {
	t.Helper()
	repo := repoRoot(t)
	helm := filepath.Join(repo, ".bin", "helm")
	if _, err := os.Stat(helm); err != nil {
		failOrSkipPrereq(t, "pinned helm is missing; run make tools")
	}
	bin := realKubeconform(t, repo)
	f := &fixture{root: root, stubs: t.TempDir(), rec: t.TempDir(), sys: systemBin(t)}
	require.NoError(t, os.Symlink(helm, filepath.Join(f.stubs, "helm")))
	const closed = "http://127.0.0.1:1"
	return f.run(t, "lint-chart.sh", nil,
		"KUBECONFORM="+bin, "LINT_CHART_DIR="+chart,
		"HTTP_PROXY="+closed, "HTTPS_PROXY="+closed, "ALL_PROXY="+closed)
}

func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o750)
		}
		copyFile(t, path, filepath.Join(dst, rel), 0o600)
		return nil
	}))
}

// realLintRoot is a copy of the repo files the script reads, so a test can damage them.
func realLintRoot(t *testing.T) *fixture {
	t.Helper()
	repo := repoRoot(t)
	f := newFixture(t, "lint-chart.sh")
	copyTree(t, filepath.Join(repo, "charts", "drydock"), filepath.Join(f.root, "charts", "drydock"))
	copyTree(t, filepath.Join(repo, "install", "crd-schemas"), filepath.Join(f.root, "install", "crd-schemas"))
	copyTree(t, filepath.Join(repo, "install", "core-schemas"), filepath.Join(f.root, "install", "core-schemas"))
	copyTree(t, filepath.Join(repo, "charts", "testdata", "golden"), filepath.Join(f.root, "charts", "testdata", "golden"))
	copyTree(t, filepath.Join(repo, "charts", "testdata", "overlay"), filepath.Join(f.root, "charts", "testdata", "overlay"))
	copyTree(t, filepath.Join(repo, "test", "e2e", "testdata"), filepath.Join(f.root, "test", "e2e", "testdata"))
	return f
}

func TestLintChartRealChart(t *testing.T) {
	t.Parallel()
	repo := repoRoot(t)
	res := realLint(t, repo, filepath.Join(repo, "charts", "drydock"))
	assert.Equal(t, 0, res.code, res.stderr)
	assert.Contains(t, res.stderr, "chart and test data are valid")
	assert.Contains(t, res.stdout, "Skipped: 0")
	assert.NotContains(t, res.stdout, "Skipped: 1")
	assert.Contains(t, res.stderr, "helm lint --strict: profile bedrock with bedrock\n")
	assert.Contains(t, res.stderr, "helm lint --strict: profile bedrock with bedrock-mock-endpoint\n")
	assert.NotContains(t, res.stderr, "helm lint --strict: profile bedrock\n", "the bedrock profile does not render alone")
	assert.Contains(t, res.stderr, "helm lint --strict: profile openrouter with openrouter-deployment\n", "the profile declares no model: it is linted with the example")
	assert.Contains(t, res.stderr, "helm lint --strict: profile openrouter with openrouter-deployment and openrouter-mock-endpoint\n")
	assert.NotContains(t, res.stderr, "helm lint --strict: profile openrouter\n", "the openrouter profile is never linted alone")
	assert.Contains(t, res.stderr, "helm lint --strict: selfhosted\n", "a selfhosted provider has no profile file: its fixture is linted over mock")
}

// TestLintChartRealBedrockNeedsItsFixture shows the fixtures are what make the profile lintable:
// without them the profile is linted alone, which fails because it carries no region or model IDs.
func TestLintChartRealBedrockNeedsItsFixture(t *testing.T) {
	t.Parallel()
	f := realLintRoot(t)
	require.NoError(t, os.RemoveAll(filepath.Join(f.root, "charts", "testdata", "overlay")))

	res := realLint(t, f.root, filepath.Join(f.root, "charts", "drydock"))
	assert.Equal(t, 1, res.code, res.stderr)
	assert.Contains(t, res.stderr, "helm lint failed for profile bedrock")
}

func TestLintChartRealUnknownField(t *testing.T) {
	t.Parallel()
	f := realLintRoot(t)
	tmpl := filepath.Join(f.root, "charts", "drydock", "templates", "kagent", "modelconfigs.yaml")
	data, err := os.ReadFile(tmpl) //nolint:gosec // temp copy
	require.NoError(t, err)
	require.Contains(t, string(data), "\nspec:\n")
	writeFile(t, tmpl, strings.Replace(string(data), "\nspec:\n", "\nspec:\n  bogusField: true\n", 1), 0o600)

	res := realLint(t, f.root, filepath.Join(f.root, "charts", "drydock"))
	assert.Equal(t, 1, res.code, res.stderr)
	assert.Contains(t, res.stdout, "ModelConfig")
	assert.Contains(t, res.stdout, "additional properties 'bogusField' not allowed")
}

func TestLintChartRealMissingSchema(t *testing.T) {
	t.Parallel()
	f := realLintRoot(t)
	require.NoError(t, os.Remove(filepath.Join(f.root, "install", "crd-schemas", "gateway.networking.k8s.io", "gateway_v1.json")))

	res := realLint(t, f.root, filepath.Join(f.root, "charts", "drydock"))
	assert.Equal(t, 1, res.code, res.stderr)
	assert.Contains(t, res.stdout, "could not find schema for Gateway")
}

func gatewayChart(t *testing.T, f *fixture, spec string) string {
	t.Helper()
	dir := filepath.Join(f.root, "gw-chart")
	f.write(t, "gw-chart/Chart.yaml", "apiVersion: v2\nname: gw\nversion: 0.1.0\ndescription: test\n")
	f.write(t, "gw-chart/profiles/p.yaml", "{}\n")
	f.write(t, "gw-chart/templates/gw.yaml", "apiVersion: gateway.networking.k8s.io/v1\nkind: Gateway\nmetadata:\n  name: g\n  namespace: n\nspec:\n"+spec)
	return dir
}

const gatewayBase = "  gatewayClassName: agentgateway\n  listeners:\n  - name: http\n    port: 8080\n    protocol: HTTP\n"

// TestLintChartRealGatewayAddresses guards the oneOf-style branches in the Gateway schema: Kubernetes
// does not prune inside them, so a valid hostname or IP address must pass and an unknown spec field
// must still fail.
func TestLintChartRealGatewayAddresses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		spec    string
		wantErr string
	}{
		{name: "hostname address", spec: gatewayBase + "  addresses:\n  - type: Hostname\n    value: gw.example.com\n"},
		{name: "ip address", spec: gatewayBase + "  addresses:\n  - type: IPAddress\n    value: 10.0.0.1\n"},
		{name: "unknown spec field", spec: gatewayBase + "  bogusField: true\n", wantErr: "additional properties 'bogusField' not allowed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := realLintRoot(t)
			res := realLint(t, f.root, gatewayChart(t, f, tc.spec))
			if tc.wantErr == "" {
				assert.Equal(t, 0, res.code, res.stdout+res.stderr)
				return
			}
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stdout, tc.wantErr)
		})
	}
}

// coreChart is a chart that renders one manifest of core kinds.
func coreChart(t *testing.T, f *fixture, manifest string) string {
	t.Helper()
	f.write(t, "core-chart/Chart.yaml", "apiVersion: v2\nname: core\nversion: 0.1.0\ndescription: test\n")
	f.write(t, "core-chart/profiles/p.yaml", "{}\n")
	f.write(t, "core-chart/templates/m.yaml", manifest)
	return filepath.Join(f.root, "core-chart")
}

const (
	coreDeployment = "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: d\n  namespace: ns\nspec:\n"
	coreSelector   = "  selector:\n    matchLabels:\n      app: a\n"
	coreTemplate   = "  template:\n    metadata:\n      labels:\n        app: a\n    spec:\n      containers:\n      - name: c\n        image: i\n"
	coreBinding    = "apiVersion: rbac.authorization.k8s.io/v1\nkind: RoleBinding\nmetadata:\n  name: b\n  namespace: ns\n"
	coreConfigMap  = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\n  namespace: ns\n"
)

// TestLintChartRealCoreKinds: the committed core schemas are strict, and a core kind with none fails.
func TestLintChartRealCoreKinds(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		manifest string
		wantErr  string
	}{
		{name: "valid documents", manifest: coreDeployment + "  replicas: 2\n" + coreSelector + coreTemplate +
			"---\n" + coreConfigMap + "data:\n  k: v\n" +
			"---\n" + coreBinding + "roleRef:\n  apiGroup: rbac.authorization.k8s.io\n  kind: Role\n  name: r\n"},
		{name: "unknown field", manifest: coreDeployment + "  bogusField: true\n" + coreSelector + coreTemplate,
			wantErr: "additional properties 'bogusField' not allowed"},
		{name: "unknown field deep in a pod", manifest: coreDeployment + coreSelector + coreTemplate + "        bogusField: true\n",
			wantErr: "additional properties 'bogusField' not allowed"},
		{name: "wrong type", manifest: coreDeployment + "  replicas: two\n" + coreSelector + coreTemplate,
			wantErr: "at '/spec/replicas': got string"},
		{name: "wrong type in a ConfigMap", manifest: coreConfigMap + "data:\n  k: 1\n",
			wantErr: "at '/data/k': got number"},
		{name: "missing required field", manifest: coreDeployment + coreSelector,
			wantErr: "missing property 'template'"},
		{name: "missing required roleRef", manifest: coreBinding, wantErr: "missing property 'roleRef'"},
		{name: "a core kind with no committed schema", manifest: "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: n\n",
			wantErr: "could not find schema for Namespace"},
		{name: "a grouped kind with no committed schema", manifest: "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: j\n",
			wantErr: "could not find schema for Job"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := realLintRoot(t)
			res := realLint(t, f.root, coreChart(t, f, tc.manifest))
			if tc.wantErr == "" {
				assert.Equal(t, 0, res.code, res.stdout+res.stderr)
				return
			}
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stdout, tc.wantErr)
		})
	}
}

// annotations returns the paths of the description annotations in a schema. A property that is named
// description is an object, so only a string value is an annotation.
func annotations(node any, path string) []string {
	var out []string
	switch v := node.(type) {
	case map[string]any:
		for k, sub := range v {
			if _, ok := sub.(string); ok && k == "description" {
				out = append(out, path)
				continue
			}
			out = append(out, annotations(sub, path+"/"+k)...)
		}
	case []any:
		for _, sub := range v {
			out = append(out, annotations(sub, path+"/[]")...)
		}
	}
	return out
}

func TestLintChartCommittedCoreSchemas(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(repoRoot(t), "install", "core-schemas")
	files := tree(t, dir)
	want := []string{
		"clusterrole-rbac-v1.json", "clusterrolebinding-rbac-v1.json", "configmap-v1.json", "deployment-apps-v1.json",
		"networkpolicy-networking-v1.json", "resourcequota-v1.json", "role-rbac-v1.json", "rolebinding-rbac-v1.json",
		"service-v1.json", "serviceaccount-v1.json", "validatingadmissionpolicy-admissionregistration-v1.json",
		"validatingadmissionpolicybinding-admissionregistration-v1.json", "SOURCE",
	}
	var got []string
	total := 0
	for name, body := range files {
		got = append(got, name)
		total += len(body)
	}
	require.ElementsMatch(t, want, got, "the committed files are the ones hack/crd-schemas.sh lists, and no other")
	assert.Less(t, total, 2<<20, "the schemas stay small")
	assert.Equal(t, coreSource(t, filepath.Join(repoRoot(t), "install", "versions.env")), files["SOURCE"],
		"run hack/crd-schemas.sh --update")
	for _, name := range want {
		if name == "SOURCE" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var schema map[string]any
			require.NoError(t, json.Unmarshal([]byte(files[name]), &schema))
			assert.NotEmpty(t, schema["properties"])
			assert.Empty(t, annotations(schema, ""), "descriptions are stripped")
		})
	}
}

func TestLintChartCommittedSchemas(t *testing.T) {
	t.Parallel()
	for _, rel := range []string{
		"agentgateway.dev/agentgatewaymodel_v1alpha1.json",
		"agentgateway.dev/agentgatewayparameters_v1alpha1.json",
		"agentgateway.dev/agentgatewaypolicy_v1alpha1.json",
		"api.kagent.dev/agent_v1alpha3.json",
		"api.kagent.dev/egresspolicy_v1alpha3.json",
		"api.kagent.dev/harness_v1alpha3.json",
		"api.kagent.dev/modelconfig_v1alpha3.json",
		"gateway.networking.k8s.io/gateway_v1.json",
	} {
		t.Run(rel, func(t *testing.T) {
			t.Parallel()
			info, err := os.Stat(filepath.Join(repoRoot(t), "install", "crd-schemas", filepath.FromSlash(rel)))
			require.NoError(t, err)
			assert.Positive(t, info.Size())
		})
	}
}
