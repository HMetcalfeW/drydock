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

// coreKinds are the core schemas hack/crd-schemas.sh downloads, in its order.
var coreKinds = []string{
	"configmap-v1", "resourcequota-v1", "service-v1", "serviceaccount-v1", "deployment-apps-v1",
	"networkpolicy-networking-v1", "clusterrole-rbac-v1", "clusterrolebinding-rbac-v1", "role-rbac-v1",
	"rolebinding-rbac-v1", "validatingadmissionpolicy-admissionregistration-v1",
	"validatingadmissionpolicybinding-admissionregistration-v1",
}

// crdSchemasFixture stubs helm, curl, go and sleep; the go stub copies $REC/fresh, or $REC/fresh-core for the
// core schemas, into -out, so a test controls what a "fresh" generation produces. The curl stub answers a
// core schema's URL with the HTTP code CORE_HTTP and curl's exit status CORE_EXIT when a test sets them.
func crdSchemasFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "crd-schemas.sh")
	f.write(t, "install/versions.env", readFileString(t, filepath.Join(repoRoot(t), "install", "versions.env"))+
		"GATEWAY_API_SHA256="+sha(gatewayCRDsBody)+"\n")
	f.stub(t, "helm", `[ -z "$HELM_FAIL_ON" ] || case "$*" in *"$HELM_FAIL_ON"*) exit 1 ;; esac
echo "kind: CustomResourceDefinition"`)
	f.stub(t, "curl", `[ -z "$CURL_FAIL" ] || exit 22
for url in "$@"; do :; done
while [ $# -gt 0 ]; do [ "$1" != -o ] || out="$2"; shift; done
case "$url" in
  *kubernetes-json-schema*)
    [ -z "$CORE_HTTP" ] || { printf '%s' "$CORE_HTTP"; exit "$CORE_EXIT"; }
    printf '{}' > "$out"
    printf 200 ;;
  *) printf '`+gatewayCRDsBody+`' > "$out" ;;
esac`)
	f.stub(t, "go", `[ -z "$GO_FAIL" ] || exit 1
from=fresh
for a in "$@"; do [ "$a" != -core ] || from=fresh-core; done
[ "$from" != fresh-core ] || [ -z "$GO_CORE_FAIL" ] || exit 1
while [ $# -gt 0 ]; do [ "$1" != -out ] || out="$2"; shift; done
mkdir -p "$out"
cp -R "$REC/$from/." "$out/"`)
	f.stub(t, "sleep", "")
	writeFile(t, filepath.Join(f.rec, "fresh", "api.kagent.dev", "agent_v1alpha3.json"), "{\"fresh\":1}\n", 0o600)
	writeFile(t, filepath.Join(f.rec, "fresh", "gateway.networking.k8s.io", "gateway_v1.json"), "{\"gw\":1}\n", 0o600)
	writeFile(t, filepath.Join(f.rec, "fresh-core", "configmap-v1.json"), "{\"cm\":1}\n", 0o600)
	writeFile(t, filepath.Join(f.rec, "fresh-core", "deployment-apps-v1.json"), "{\"deploy\":1}\n", 0o600)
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

func (f *fixture) coreCommitted() string { return filepath.Join(f.root, "install", "core-schemas") }

func (f *fixture) freshTree(t *testing.T) map[string]string {
	t.Helper()
	return tree(t, filepath.Join(f.rec, "fresh"))
}

// freshCoreTree is the generated core schemas and the SOURCE the script writes beside them.
func (f *fixture) freshCoreTree(t *testing.T) map[string]string {
	t.Helper()
	out := tree(t, filepath.Join(f.rec, "fresh-core"))
	out["SOURCE"] = coreSource(t, filepath.Join(f.root, "install", "versions.env"))
	return out
}

// commitFresh makes the committed schemas equal to what the generator will produce.
func (f *fixture) commitFresh(t *testing.T) {
	t.Helper()
	copyTree(t, filepath.Join(f.rec, "fresh"), f.committed())
	for name, body := range f.freshCoreTree(t) {
		writeFile(t, filepath.Join(f.coreCommitted(), name), body, 0o600)
	}
}

// committedTrees is both committed directories, each absent one as an empty tree.
func (f *fixture) committedTrees(t *testing.T) map[string]map[string]string {
	t.Helper()
	out := map[string]map[string]string{}
	for _, dir := range []string{f.committed(), f.coreCommitted()} {
		out[filepath.Base(dir)] = map[string]string{}
		if _, err := os.Stat(dir); err == nil {
			out[filepath.Base(dir)] = tree(t, dir)
		}
	}
	return out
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
		{name: "a core schema changed", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			f.commitFresh(t)
			writeFile(t, filepath.Join(f.coreCommitted(), "configmap-v1.json"), "{}\n", 0o600)
		}, wantCode: 1, wantStderr: "error: install/core-schemas has drifted; run hack/crd-schemas.sh --update"},
		{name: "a core schema is missing from the committed set", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			f.commitFresh(t)
			require.NoError(t, os.Remove(filepath.Join(f.coreCommitted(), "deployment-apps-v1.json")))
		}, wantCode: 1, wantStderr: "install/core-schemas has drifted"},
		{name: "a committed core schema is no longer generated", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			f.commitFresh(t)
			writeFile(t, filepath.Join(f.coreCommitted(), "secret-v1.json"), "{}\n", 0o600)
		}, wantCode: 1, wantStderr: "install/core-schemas has drifted"},
		{name: "KUBERNETES_VERSION bumped without regenerating", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			f.commitFresh(t)
			bumpPin(t, f, "KUBERNETES_VERSION", "1.99.0")
		}, wantCode: 1, wantStderr: "install/core-schemas has drifted; run hack/crd-schemas.sh --update"},
		{name: "no committed core schemas", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			f.commitFresh(t)
			require.NoError(t, os.RemoveAll(f.coreCommitted()))
		}, wantCode: 1, wantStderr: "install/core-schemas is missing; run hack/crd-schemas.sh --update"},
		{name: "both directories drifted", prep: func(t *testing.T, f *fixture) {
			t.Helper()
			f.commitFresh(t)
			writeFile(t, filepath.Join(f.committed(), "api.kagent.dev", "agent_v1alpha3.json"), "{}\n", 0o600)
			writeFile(t, filepath.Join(f.coreCommitted(), "configmap-v1.json"), "{}\n", 0o600)
		}, wantCode: 1, wantStderr: "install/crd-schemas install/core-schemas has drifted"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := crdSchemasFixture(t)
			if tc.prep != nil {
				tc.prep(t, f)
			}
			before := f.committedTrees(t)
			res := f.run(t, "crd-schemas.sh", nil)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
			assert.Equal(t, before, f.committedTrees(t), "check mode never writes")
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
	writeFile(t, filepath.Join(f.coreCommitted(), "secret-v1.json"), "{}\n", 0o600)
	writeFile(t, filepath.Join(f.coreCommitted(), "configmap-v1.json"), "{\"old\":1}\n", 0o600)
	writeFile(t, filepath.Join(f.coreCommitted(), "SOURCE"), "KUBERNETES_VERSION=1.0.0\n", 0o600)

	res := f.run(t, "crd-schemas.sh", []string{"--update"})
	require.Equal(t, 0, res.code, res.stderr)
	assert.Equal(t, f.freshTree(t), tree(t, f.committed()), "stale files go, changed files are replaced")
	assert.Equal(t, f.freshCoreTree(t), tree(t, f.coreCommitted()), "stale files go, changed files are replaced")

	res = f.run(t, "crd-schemas.sh", nil)
	assert.Equal(t, 0, res.code, "a check right after --update finds no drift")
}

func TestCRDSchemasUpdateCreatesTheDirectory(t *testing.T) {
	t.Parallel()
	f := crdSchemasFixture(t)
	res := f.run(t, "crd-schemas.sh", []string{"--update"})
	require.Equal(t, 0, res.code, res.stderr)
	assert.Equal(t, f.freshTree(t), tree(t, f.committed()))
	assert.Equal(t, f.freshCoreTree(t), tree(t, f.coreCommitted()))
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
	require.Len(t, curl, 1+len(coreKinds))
	assert.Contains(t, curl[0], "/releases/download/v"+versions["GATEWAY_API_VERSION"]+"/standard-install.yaml")

	base := "https://raw.githubusercontent.com/yannh/kubernetes-json-schema/" + versions["KUBERNETES_JSON_SCHEMA_REF"] +
		"/v" + versions["KUBERNETES_VERSION"] + "-standalone-strict/"
	for i, kind := range coreKinds {
		call := curl[1+i]
		assert.True(t, strings.HasSuffix(call, "\t"+base+kind+".json"), call)
		for _, flag := range []string{"\t-fsS\t", "\t--proto\t=https\t", "\t--connect-timeout\t10\t", "\t--max-time\t60\t"} {
			assert.Contains(t, call, flag, "the download is bounded and fails on an HTTP error")
		}
		assert.Less(t, strings.Index(call, "\t--max-time\t600\t"), strings.Index(call, "\t--max-time\t60\t"), "the shorter limit wins")
	}

	gen := f.callsTo(t, "go")
	require.Len(t, gen, 2)
	assert.Contains(t, gen[1], "run\t./hack/crdschemas\t-core\t-out\t")
	for _, kind := range coreKinds {
		assert.Contains(t, gen[1], "/"+kind+".json")
	}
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
		{name: "core generator fails", args: []string{"--update"}, env: []string{"GO_CORE_FAIL=1"},
			wantCode: 1, wantStderr: "core schema generation failed"},
		{name: "no helm", noHelm: true, wantCode: 1, wantStderr: "helm not found"},
		{name: "chart not in the record", noRecord: true, wantCode: 1, wantStderr: "has 0 lines for ghcr.io/kagent-dev/kagent/helm/kagent-crds:"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := crdSchemasFixture(t)
			writeFile(t, filepath.Join(f.committed(), "keep.json"), "{}\n", 0o600)
			writeFile(t, filepath.Join(f.coreCommitted(), "keep.json"), "{}\n", 0o600)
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
			assert.Equal(t, map[string]string{"keep.json": "{}\n"}, tree(t, f.coreCommitted()), "the committed schemas are untouched")
		})
	}
}

// TestCRDSchemasCoreDownloadFails: a schema host that refuses or does not answer stops the script with the
// HTTP status, after a bounded number of tries, and changes nothing.
func TestCRDSchemasCoreDownloadFails(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		http      string
		exit      string
		args      []string
		wantTries int
	}{
		{name: "429 is retried, then fails", http: "429", exit: "22", wantTries: 4},
		{name: "429 under --update", http: "429", exit: "22", args: []string{"--update"}, wantTries: 4},
		{name: "404 fails at once", http: "404", exit: "22", args: []string{"--update"}, wantTries: 1},
		{name: "no connection", http: "000", exit: "7", args: []string{"--update"}, wantTries: 4},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := crdSchemasFixture(t)
			f.commitFresh(t)
			before := f.committedTrees(t)
			res := f.run(t, "crd-schemas.sh", tc.args, "CORE_HTTP="+tc.http, "CORE_EXIT="+tc.exit)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "(exit "+tc.exit+" from curl, HTTP "+tc.http+")")
			assert.Regexp(t, `error: download failed: https://raw\.githubusercontent\.com/\S+/configmap-v1\.json`, res.stderr)
			assert.Len(t, f.callsTo(t, "curl"), 1+tc.wantTries, "the Gateway API CRDs, then the tries of the first schema only")
			assert.Len(t, f.callsTo(t, "go"), 1, "no core schema is generated")
			assert.Equal(t, before, f.committedTrees(t))
		})
	}
}

// TestCRDSchemasNeedsThePins: the core schemas cannot be made without the version and the commit.
func TestCRDSchemasNeedsThePins(t *testing.T) {
	t.Parallel()
	for _, pin := range []string{"KUBERNETES_VERSION", "KUBERNETES_JSON_SCHEMA_REF"} {
		t.Run(pin, func(t *testing.T) {
			t.Parallel()
			f := crdSchemasFixture(t)
			bumpPin(t, f, pin, "")
			res := f.run(t, "crd-schemas.sh", []string{"--update"})
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, pin+" is not set")
			assert.Empty(t, f.callsTo(t, "curl"))
			assert.NoDirExists(t, f.coreCommitted())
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
