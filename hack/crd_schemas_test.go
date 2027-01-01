package hack_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const gatewayCRDsBody = "gateway-crds"

// crdSchemasFixture stubs helm, curl and go; the go stub copies $REC/fresh into -out, so a test controls
// what a "fresh" generation produces.
func crdSchemasFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "crd-schemas.sh")
	f.write(t, "install/versions.env", readFileString(t, filepath.Join(repoRoot(t), "install", "versions.env"))+
		"GATEWAY_API_SHA256="+sha(gatewayCRDsBody)+"\n")
	f.stub(t, "helm", `[ -z "$HELM_FAIL_ON" ] || case "$*" in *"$HELM_FAIL_ON"*) exit 1 ;; esac
echo "kind: CustomResourceDefinition"`)
	f.stub(t, "curl", `[ -z "$CURL_FAIL" ] || exit 22
while [ $# -gt 0 ]; do [ "$1" != -o ] || out="$2"; shift; done
printf '`+gatewayCRDsBody+`' > "$out"`)
	f.stub(t, "go", `[ -z "$GO_FAIL" ] || exit 1
while [ $# -gt 0 ]; do [ "$1" != -out ] || out="$2"; shift; done
mkdir -p "$out"
cp -R "$REC/fresh/." "$out/"`)
	writeFile(t, filepath.Join(f.rec, "fresh", "api.kagent.dev", "agent_v1alpha3.json"), "{\"fresh\":1}\n", 0o600)
	writeFile(t, filepath.Join(f.rec, "fresh", "gateway.networking.k8s.io", "gateway_v1.json"), "{\"gw\":1}\n", 0o600)
	return f
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // repo or temp file
	require.NoError(t, err)
	return string(data)
}

func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = readFileString(t, path)
		return nil
	}))
	return out
}

func (f *fixture) committed() string { return filepath.Join(f.root, "install", "crd-schemas") }

func (f *fixture) freshTree(t *testing.T) map[string]string {
	t.Helper()
	return tree(t, filepath.Join(f.rec, "fresh"))
}

// commitFresh makes the committed schemas equal to what the generator will produce.
func (f *fixture) commitFresh(t *testing.T) {
	t.Helper()
	copyTree(t, filepath.Join(f.rec, "fresh"), f.committed())
}

func TestCRDSchemasCheck(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		prep       func(*testing.T, *fixture)
		wantCode   int
		wantStderr string
	}{
		{name: "no drift", prep: func(t *testing.T, f *fixture) { t.Helper(); f.commitFresh(t) },
			wantStderr: "no drift"},
		{name: "a schema changed", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			f.commitFresh(t)
			writeFile(t, filepath.Join(f.committed(), "api.kagent.dev", "agent_v1alpha3.json"), "{\"old\":1}\n", 0o600)
		}, wantCode: 1, wantStderr: "has drifted"},
		{name: "a schema is missing from the committed set", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			f.commitFresh(t)
			require.NoError(t, os.Remove(filepath.Join(f.committed(), "gateway.networking.k8s.io", "gateway_v1.json")))
		}, wantCode: 1, wantStderr: "has drifted"},
		{name: "a committed schema is no longer generated", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			f.commitFresh(t)
			writeFile(t, filepath.Join(f.committed(), "api.kagent.dev", "stale_v1.json"), "{}\n", 0o600)
		}, wantCode: 1, wantStderr: "has drifted"},
		{name: "no committed schemas", wantCode: 1, wantStderr: "install/crd-schemas is missing"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := crdSchemasFixture(t)
			if tc.prep != nil {
				tc.prep(t, f)
			}
			before := map[string]string{}
			if _, err := os.Stat(f.committed()); err == nil {
				before = tree(t, f.committed())
			}
			res := f.run(t, "crd-schemas.sh", nil)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
			if _, err := os.Stat(f.committed()); err == nil {
				assert.Equal(t, before, tree(t, f.committed()), "check mode never writes")
			}
		})
	}
}

func TestCRDSchemasIgnoresChartFoldersInTheWorkingDirectory(t *testing.T) {
	t.Parallel()
	f := crdSchemasFixture(t)
	f.commitFresh(t)
	f.stub(t, "helm", helmFindsFolders+`echo "kind: CustomResourceDefinition"`)
	versions := parseEnvFile(t, filepath.Join(f.root, "install", "versions.env"))
	record := ociRecord(t, f.recordPath())
	dir := t.TempDir()
	plantChart(t, dir, "oci://ghcr.io/kagent-dev/kagent/helm/kagent-crds@"+
		record["ghcr.io/kagent-dev/kagent/helm/kagent-crds:"+versions["KAGENT_VERSION"]])
	plantChart(t, dir, "oci://cr.agentgateway.dev/charts/agentgateway-crds@"+
		record["cr.agentgateway.dev/charts/agentgateway-crds:v"+versions["AGENTGATEWAY_VERSION"]])

	res := f.runIn(t, dir, "crd-schemas.sh")
	require.Equal(t, 0, res.code, res.stderr)
	f.assertHelmRanFromRoot(t, 2)
}

func TestCRDSchemasUpdate(t *testing.T) {
	t.Parallel()
	f := crdSchemasFixture(t)
	f.commitFresh(t)
	writeFile(t, filepath.Join(f.committed(), "api.kagent.dev", "stale_v1.json"), "{}\n", 0o600)
	writeFile(t, filepath.Join(f.committed(), "api.kagent.dev", "agent_v1alpha3.json"), "{\"old\":1}\n", 0o600)

	res := f.run(t, "crd-schemas.sh", []string{"--update"})
	require.Equal(t, 0, res.code, res.stderr)
	assert.Equal(t, f.freshTree(t), tree(t, f.committed()), "stale files go, changed files are replaced")

	res = f.run(t, "crd-schemas.sh", nil)
	assert.Equal(t, 0, res.code, "a check right after --update finds no drift")
}

func TestCRDSchemasUpdateCreatesTheDirectory(t *testing.T) {
	t.Parallel()
	f := crdSchemasFixture(t)
	res := f.run(t, "crd-schemas.sh", []string{"--update"})
	require.Equal(t, 0, res.code, res.stderr)
	assert.Equal(t, f.freshTree(t), tree(t, f.committed()))
}

func TestCRDSchemasArgv(t *testing.T) {
	t.Parallel()
	f := crdSchemasFixture(t)
	f.commitFresh(t)
	require.Equal(t, 0, f.run(t, "crd-schemas.sh", nil).code)

	versions := parseEnvFile(t, filepath.Join(f.root, "install", "versions.env"))
	record := ociRecord(t, f.recordPath())
	assert.Equal(t, []string{
		"helm\ttemplate\tkagent-crds\toci://ghcr.io/kagent-dev/kagent/helm/kagent-crds@" +
			record["ghcr.io/kagent-dev/kagent/helm/kagent-crds:"+versions["KAGENT_VERSION"]],
		"helm\ttemplate\tagentgateway-crds\toci://cr.agentgateway.dev/charts/agentgateway-crds@" +
			record["cr.agentgateway.dev/charts/agentgateway-crds:v"+versions["AGENTGATEWAY_VERSION"]],
	}, f.callsTo(t, "helm"))
	curl := f.callsTo(t, "curl")
	require.Len(t, curl, 1)
	assert.Contains(t, curl[0], "/releases/download/v"+versions["GATEWAY_API_VERSION"]+"/standard-install.yaml")

	gen := f.callsTo(t, "go")
	require.Len(t, gen, 1)
	assert.Contains(t, gen[0], "run\t./hack/crdschemas\t-out\t")
	for _, kind := range []string{
		"agentgateway.dev/AgentgatewayModel", "api.kagent.dev/Agent", "api.kagent.dev/EgressPolicy",
		"api.kagent.dev/Harness", "api.kagent.dev/ModelConfig", "gateway.networking.k8s.io/Gateway",
	} {
		assert.Contains(t, gen[0], kind)
	}
}

func TestCRDSchemasFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		args       []string
		env        []string
		noHelm     bool
		noRecord   bool
		wantCode   int
		wantStderr string
	}{
		{name: "usage", args: []string{"--bogus"}, wantCode: 2, wantStderr: "usage: crd-schemas.sh"},
		{name: "kagent-crds template fails", env: []string{"HELM_FAIL_ON=kagent-crds"},
			wantCode: 1, wantStderr: "helm template of kagent-crds failed"},
		{name: "agentgateway-crds template fails", env: []string{"HELM_FAIL_ON=agentgateway-crds"},
			wantCode: 1, wantStderr: "helm template of agentgateway-crds failed"},
		{name: "Gateway API download fails", env: []string{"CURL_FAIL=1"},
			wantCode: 1, wantStderr: "download failed"},
		{name: "generator fails", env: []string{"GO_FAIL=1"},
			wantCode: 1, wantStderr: "schema generation failed"},
		{name: "update with a failing generator", args: []string{"--update"}, env: []string{"GO_FAIL=1"},
			wantCode: 1, wantStderr: "schema generation failed"},
		{name: "no helm", noHelm: true, wantCode: 1, wantStderr: "helm not found"},
		{name: "chart not in the record", noRecord: true, wantCode: 1, wantStderr: "has 0 lines for ghcr.io/kagent-dev/kagent/helm/kagent-crds:"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := crdSchemasFixture(t)
			writeFile(t, filepath.Join(f.committed(), "keep.json"), "{}\n", 0o600)
			if tc.noRecord {
				writeFile(t, f.recordPath(), "", 0o600)
			}
			if tc.noHelm {
				require.NoError(t, os.Remove(filepath.Join(f.stubs, "helm")))
			}
			res := f.run(t, "crd-schemas.sh", tc.args, tc.env...)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
			assert.Equal(t, map[string]string{"keep.json": "{}\n"}, tree(t, f.committed()), "the committed schemas are untouched")
		})
	}
}

func TestCRDSchemasNeedsNoArguments(t *testing.T) {
	t.Parallel()
	data := readFileString(t, filepath.Join(repoRoot(t), "hack", "crd-schemas.sh"))
	assert.True(t, strings.HasPrefix(data, "#!/usr/bin/env bash"))
	info, err := os.Stat(filepath.Join(repoRoot(t), "hack", "crd-schemas.sh"))
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&0o100, "executable")
}
