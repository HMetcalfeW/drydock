package hack_test

import (
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lintImage is the digest-pinned subscription image hack/lint-chart.sh renders with.
const lintImage = "registry.test:5000/drydock/claude-subscription@sha256:" +
	"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// lintFixture is a fixture with a two-overlay chart, an empty schema directory and stub helm and
// kubeconform. The stubs fail when the matching variable is set; KUBECONFORM_FAIL_NTH makes
// kubeconform fail on its Nth call only and HELM_LINT_FAIL_MATCH makes helm lint fail when its
// arguments contain the value.
func lintFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "lint-chart.sh")
	f.write(t, "charts/drydock/Chart.yaml", "name: drydock\n")
	f.write(t, "charts/drydock/profiles/alpha.yaml", "x: 1\n")
	f.write(t, "charts/drydock/profiles/beta.yaml", "x: 2\n")
	f.write(t, "install/crd-schemas/api.kagent.dev/agent_v1alpha3.json", "{}\n")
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
	require.NotEmpty(t, versions["KUBERNETES_VERSION"])
	require.Regexp(t, `^[0-9a-f]{40}$`, versions["KUBERNETES_JSON_SCHEMA_REF"], "pinned to a full commit, not a branch")
	common := strings.Join([]string{
		"-strict", "-summary", "-kubernetes-version", versions["KUBERNETES_VERSION"],
		"-schema-location", filepath.Join(f.root, "install", "crd-schemas") + "/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json",
		"-schema-location", "https://raw.githubusercontent.com/yannh/kubernetes-json-schema/" +
			versions["KUBERNETES_JSON_SCHEMA_REF"] + "/{{.NormalizedKubernetesVersion}}-standalone{{.StrictSuffix}}/{{.ResourceKind}}{{.KindSuffix}}.json",
	}, "\t")
	want := []string{
		"kubeconform\t" + common + "\t-",
		"kubeconform\t" + common + "\t-",
		"kubeconform\t" + common + "\t-",
		"kubeconform\t" + common + "\t-",
		"kubeconform\t" + common + "\t" + filepath.Join(f.root, "charts", "testdata", "golden"),
		"kubeconform\t" + common + "\t" + filepath.Join(f.root, "test", "e2e", "testdata"),
	}
	assert.Equal(t, want, f.callsTo(t, "kubeconform"))
	for _, c := range f.callsTo(t, "kubeconform") {
		assert.NotContains(t, c, "-ignore-missing-schemas")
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
		{name: "no helm", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(f.stubs, "helm")))
		}, wantStderr: "helm not found"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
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

// --- real helm and kubeconform ---------------------------------------------------------------

// realLint runs hack/lint-chart.sh from root against the pinned helm and the repo's kubeconform. It
// skips when either is unavailable. kubeconform fetches the core Kubernetes schemas from GitHub, as
// make lint does.
func realLint(t *testing.T, root, chart string) result {
	t.Helper()
	repo := repoRoot(t)
	helm := filepath.Join(repo, ".bin", "helm")
	if _, err := os.Stat(helm); err != nil {
		t.Skip("pinned helm is missing; run make tools")
	}
	skipUnlessSchemaHostReachable(t)
	cmd := exec.CommandContext(t.Context(), "go", "tool", "-n", "kubeconform")
	cmd.Dir = repo
	bin, err := cmd.Output()
	if err != nil {
		t.Skipf("go tool kubeconform is unavailable: %v", err)
	}
	f := &fixture{root: root, stubs: t.TempDir(), rec: t.TempDir(), sys: systemBin(t)}
	require.NoError(t, os.Symlink(helm, filepath.Join(f.stubs, "helm")))
	return f.run(t, "lint-chart.sh", nil,
		"KUBECONFORM="+strings.TrimSpace(string(bin)), "LINT_CHART_DIR="+chart)
}

// skipUnlessSchemaHostReachable skips a test that needs the pinned core Kubernetes schemas when
// raw.githubusercontent.com cannot be reached, so an offline run skips instead of failing.
func skipUnlessSchemaHostReachable(t *testing.T) {
	t.Helper()
	versions := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	url := "https://raw.githubusercontent.com/yannh/kubernetes-json-schema/" + versions["KUBERNETES_JSON_SCHEMA_REF"] +
		"/v" + versions["KUBERNETES_VERSION"] + "-standalone-strict/deployment.json"
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(url) //nolint:noctx // short probe with a client timeout
	if err != nil {
		t.Skipf("schema host is unreachable: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Skipf("schema host answered %s for %s", resp.Status, url)
	}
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
	assert.Contains(t, res.stderr, "helm lint --strict: profile openrouter with openrouter-mock-endpoint\n")
	assert.NotContains(t, res.stderr, "helm lint --strict: profile openrouter\n", "a profile with a fixture is linted only with it")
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

// gatewayChart writes a one-template chart whose only object is a Gateway built from spec, and
// returns its directory.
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
			info, err := os.Stat(filepath.Join(repoRoot(t), "install", "crd-schemas", filepath.FromSlash(rel)))
			require.NoError(t, err)
			assert.Positive(t, info.Size())
		})
	}
}
