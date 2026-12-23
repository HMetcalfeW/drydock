package hack_test

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// otherDigest is well formed and is the digest of nothing the registries of the fixtures serve.
const otherDigest = "sha256:" + digestA

// ociRecord reads a record file, "REFERENCE DIGEST" per line, and fails on a reference that is listed twice.
func ociRecord(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // a repo or fixture file
	require.NoError(t, err)
	record := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		require.Len(t, fields, 2, "record line %q", line)
		require.NotContains(t, record, fields[0], "listed twice")
		record[fields[0]] = fields[1]
	}
	return record
}

func (f *fixture) recordPath() string { return filepath.Join(f.root, "install", "oci-digests.txt") }

// editRecord replaces the record's line for ref with lines, which can be none or several.
func (f *fixture) editRecord(t *testing.T, ref string, lines ...string) {
	t.Helper()
	data, err := os.ReadFile(f.recordPath())
	require.NoError(t, err)
	var out []string
	found := false
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if fields := strings.Fields(line); len(fields) == 2 && fields[0] == ref {
			found = true
			out = append(out, lines...)
			continue
		}
		out = append(out, line)
	}
	require.True(t, found, "no record line for %s", ref)
	writeFile(t, f.recordPath(), strings.Join(out, "\n")+"\n", 0o600)
}

// substrateImageLines are the image lines of the Substrate charts, per chart and template, by the name
// their componentImage helper is given: the shapes of the pinned version.
var substrateImageLines = map[string]map[string][]string{
	"substrate": {
		"ate-api-server.yaml":          {"objectstore-plugin", "ateapi"},
		"ate-controller.yaml":          {"atecontroller"},
		"ate-idp-server.yaml":          {"ate-idp-server"},
		"atelet.yaml":                  {"objectstore-plugin", "atelet"},
		"k8s-credential-provider.yaml": {"kubernetes-secrets"},
	},
	"substrate-atelet":  {"atelet.yaml": {"objectstore-plugin", "atelet"}},
	"substrate-podcert": {"pod-certificate-controller.yaml": {"podcertcontroller"}},
}

func componentImageLine(chart, name string) string {
	helper := "substrate.componentImage"
	if chart == "substrate-podcert" {
		helper = "podcert.componentImage"
	}
	return `        image: {{ include "` + helper + `" (list "` + name + `" .) }}`
}

// helmPullStub is the start of a helm stub. Like a registry asked by digest, `helm pull CHART@DIGEST`
// serves a chart only for a digest that the record held when platformCharts ran.
const helmPullStub = `if [ "$1" = pull ]; then
  name="${2%@*}"
  name="${name##*/}"
  digest="${2##*@}"
  grep -q "/$name:[^ ]* $digest\$" "$REC/served" || { echo "Error: $2: not found" >&2; exit 1; }
  while [ "$#" -gt 1 ]; do
    [ "$1" != --untardir ] || dir="$2"
    shift
  done
  cp -R "$REC/platform-charts/$name" "$dir/$name"
  exit 0
fi
`

// platformCharts writes what helmPullStub serves: the six charts, with the Substrate charts' image lines.
func (f *fixture) platformCharts(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(f.recordPath())
	require.NoError(t, err)
	writeFile(t, filepath.Join(f.rec, "served"), string(data), 0o600)
	charts := filepath.Join(f.rec, "platform-charts")
	for _, chart := range []string{"kagent", "kagent-crds", "substrate-crds"} {
		writeFile(t, filepath.Join(charts, chart, "templates", "other.yaml"), "kind: ConfigMap\n", 0o600)
	}
	for chart, templates := range substrateImageLines {
		writeFile(t, filepath.Join(charts, chart, "templates", "_helpers.tpl"), `{{- define "substrate.componentImage" -}}`+"\n", 0o600)
		for file, names := range templates {
			var body strings.Builder
			body.WriteString("containers:\n")
			for _, name := range names {
				body.WriteString("      - name: " + name + "\n" + componentImageLine(chart, name) + "\n")
			}
			writeFile(t, filepath.Join(charts, chart, "templates", file), body.String(), 0o600)
		}
	}
}

// pinnedLines returns every line that uses componentImage in the templates under dir, sorted, as
// "CHART/FILE:LINE".
func pinnedLines(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*", "templates", "*.yaml"))
	require.NoError(t, err)
	var out []string
	for _, file := range files {
		data, err := os.ReadFile(file) //nolint:gosec // fixture file
		require.NoError(t, err)
		chart := filepath.Base(filepath.Dir(filepath.Dir(file)))
		for _, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line, "componentImage") {
				out = append(out, chart+"/"+filepath.Base(file)+":"+line)
			}
		}
	}
	slices.Sort(out)
	return out
}

type installedSection struct {
	Repository string `json:"repository"`
	Version    string `json:"version"`
}

// assertLocalCharts checks what a kagent call was given: every chart repository of its config is the one
// directory that helm pulled into, and every Substrate image line there carries its recorded digest.
func assertLocalCharts(t *testing.T, f *fixture, call, chartDir string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.rec, call+"-config.yaml")) //nolint:gosec // fixture file
	require.NoError(t, err)
	var cfg struct {
		Install map[string]json.RawMessage `json:"install"`
	}
	require.NoError(t, json.Unmarshal(raw, &cfg))
	for key, value := range cfg.Install {
		if key == "defaultModelProvider" {
			continue
		}
		var s installedSection
		require.NoError(t, json.Unmarshal(value, &s), key)
		switch key {
		case "kagent", "substrate":
			assert.Equal(t, chartDir, s.Repository, "%s: install.%s.repository", call, key)
		default:
			assert.Empty(t, s.Repository, "%s: install.%s takes Substrate's repository", call, key)
		}
	}
	assert.Contains(t, cfg.Install, "kagent", call)
	assert.Contains(t, cfg.Install, "substrate", call)

	versions := parseEnvFile(t, filepath.Join(f.root, "install", "versions.env"))
	record := ociRecord(t, f.recordPath())
	var want []string
	for chart, templates := range substrateImageLines {
		for file, names := range templates {
			for _, name := range names {
				digest := record["ghcr.io/kagent-dev/substrate/"+name+":v"+versions["SUBSTRATE_VERSION"]]
				require.NotEmpty(t, digest, name)
				want = append(want, chart+"/"+file+":"+componentImageLine(chart, name)+"@"+digest)
			}
		}
	}
	slices.Sort(want)
	require.Len(t, want, 10)
	assert.Equal(t, want, pinnedLines(t, filepath.Join(f.rec, call+"-charts")), call)
}

// pulls maps each chart that helm was asked for to "REFERENCE VERSION", and returns the one directory
// they were all unpacked into.
func pulls(t *testing.T, f *fixture) (map[string]string, string) {
	t.Helper()
	got := map[string]string{}
	dirs := map[string]bool{}
	for _, call := range f.callsTo(t, "helm") {
		args := strings.Split(call, "\t")
		if args[1] != "pull" {
			continue
		}
		require.Len(t, args, 8, call)
		require.Equal(t, []string{"--version", "--untar", "--untardir"}, []string{args[3], args[5], args[6]}, call)
		name := args[2][strings.LastIndex(args[2], "/")+1 : strings.Index(args[2], "@")]
		require.NotContains(t, got, name, "pulled twice")
		got[name] = args[2] + " " + args[4]
		dirs[args[7]] = true
	}
	require.Len(t, dirs, 1, "one private chart directory")
	return got, slices.Collect(maps.Keys(dirs))[0]
}

// wantPulls is what pulls returns when each chart comes from the repository named for it.
func wantPulls(t *testing.T, f *fixture, repos map[string]string) map[string]string {
	t.Helper()
	versions := parseEnvFile(t, filepath.Join(f.root, "install", "versions.env"))
	record := ociRecord(t, f.recordPath())
	want := map[string]string{}
	for chart, repo := range repos {
		path, version := "kagent-dev/substrate", versions["SUBSTRATE_VERSION"]
		if strings.HasPrefix(chart, "kagent") {
			path, version = "kagent-dev/kagent", versions["KAGENT_VERSION"]
		}
		digest := record["ghcr.io/"+path+"/helm/"+chart+":"+version]
		require.NotEmpty(t, digest, chart)
		want[chart] = repo + "/" + chart + "@" + digest + " " + version
	}
	return want
}

func TestOCIDigest(t *testing.T) {
	t.Parallel()
	const ref = "ghcr.io/kagent-dev/substrate/atelet:v1.1.0"
	good := "sha256:" + digestB
	tests := []struct {
		name       string
		record     string
		noRecord   bool
		wantStdout string
		wantStderr string
	}{
		{name: "found", record: "# comment\nother:1 " + otherDigest + "\n" + ref + " " + good + "\n", wantStdout: good + "\n"},
		{name: "found on a last line with no newline", record: ref + " " + good, wantStdout: good + "\n"},
		{name: "missing", record: ref + "-debug " + good + "\n# " + ref + " " + good + "\n", wantStderr: "has 0 lines for " + ref},
		{name: "listed twice", record: ref + " " + good + "\n" + ref + " " + good + "\n", wantStderr: "has 2 lines for " + ref},
		{name: "short digest", record: ref + " sha256:abc\n", wantStderr: "has a malformed digest for " + ref},
		{name: "upper-case digest", record: ref + " sha256:" + strings.Repeat("A", 64) + "\n", wantStderr: "has a malformed digest for " + ref},
		{name: "a tag for a digest", record: ref + " latest\n", wantStderr: "has a malformed digest for " + ref},
		{name: "text after the digest", record: ref + " " + good + " extra\n", wantStderr: "has a malformed digest for " + ref},
		{name: "no digest", record: ref + "\n", wantStderr: "has a malformed digest for " + ref},
		{name: "no record file", noRecord: true, wantStderr: "install/oci-digests.txt is missing"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if tc.noRecord {
				require.NoError(t, os.Remove(f.recordPath()))
			} else {
				writeFile(t, f.recordPath(), tc.record, 0o600)
			}
			res := f.bash(t, `oci_digest "$2"`, ref)
			assert.Equal(t, tc.wantStdout, res.stdout)
			if tc.wantStderr == "" {
				assert.Equal(t, 0, res.code, res.stderr)
				return
			}
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
		})
	}
}

// TestCommittedOCIRecord: the record in the tree holds well-formed digests, in sorted order.
func TestCommittedOCIRecord(t *testing.T) {
	t.Parallel()
	path := filepath.Join(repoRoot(t), "install", "oci-digests.txt")
	record := ociRecord(t, path)
	require.NotEmpty(t, record)
	for ref, digest := range record {
		assert.Regexp(t, `^sha256:[0-9a-f]{64}$`, digest, ref)
	}
	data, err := os.ReadFile(path) //nolint:gosec // repo file
	require.NoError(t, err)
	var refs []string
	for _, line := range strings.Split(string(data), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			refs = append(refs, strings.Fields(line)[0])
		}
	}
	assert.IsIncreasing(t, refs)
}

func TestInstallKagentPinsCharts(t *testing.T) {
	t.Parallel()
	const (
		kagentCharts    = "oci://ghcr.io/kagent-dev/kagent/helm"
		substrateCharts = "oci://ghcr.io/kagent-dev/substrate/helm"
	)
	f := installKagentFixture(t, true)
	res := f.run(t, "install-kagent.sh", nil)
	require.Equal(t, 0, res.code, res.stderr)

	got, chartDir := pulls(t, f)
	assert.Equal(t, wantPulls(t, f, map[string]string{
		"kagent": kagentCharts, "kagent-crds": kagentCharts,
		"substrate": substrateCharts, "substrate-crds": substrateCharts,
		"substrate-atelet": substrateCharts, "substrate-podcert": substrateCharts,
	}), got)
	assertLocalCharts(t, f, "dryrun", chartDir)
	assertLocalCharts(t, f, "installed", chartDir)

	calls := f.calls(t)
	lastPull, firstKubectl := -1, -1
	for i, c := range calls {
		if strings.HasPrefix(c, "helm\tpull\t") {
			lastPull = i
		}
		if firstKubectl < 0 && strings.HasPrefix(c, "kubectl\t") {
			firstKubectl = i
		}
	}
	require.GreaterOrEqual(t, firstKubectl, 0, calls)
	assert.Less(t, lastPull, firstKubectl, "every chart is here before the cluster is touched")
	for _, env := range f.childEnvs(t, "helm") {
		assert.Contains(t, env["HOME"], "/drydock-home.", "helm runs with the script's private home")
	}
	assert.NoDirExists(t, chartDir, "the charts are removed with the private directory")
}

// existingOperatorRun runs install-kagent.sh on an existing cluster with the operator's config CFG, in
// which VALUES stands for the tracked kagent values file.
func existingOperatorRun(t *testing.T, f *fixture, cfg string) result {
	t.Helper()
	kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path := filepath.Join(dir, "kagent-config.yaml")
	writeFile(t, path, strings.ReplaceAll(cfg, "VALUES", filepath.Join(f.root, "install", "values", "kagent.yaml")), 0o600)
	return f.run(t, "install-kagent.sh", nil, "DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG="+kc, "DRYDOCK_KAGENT_CONFIG="+path)
}

func TestInstallKagentPullsFromAMirrorByTheSameDigest(t *testing.T) {
	t.Parallel()
	const (
		kagentMirror    = "oci://mirror.example.com:5000/kagent"
		substrateMirror = "oci://mirror.example.com:5000/substrate"
		ownAtelet       = "oci://atelet.example.com/charts"
		ownPodcert      = "oci://podcert.example.com/charts"
	)
	versions := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	base := "install:\n  defaultModelProvider: Ollama\n  kagent:\n    repository: " + kagentMirror + "\n    version: \"" + versions["KAGENT_VERSION"] +
		"\"\n    valuesFiles: [VALUES]\n  substrate:\n    repository: " + substrateMirror + "/\n    version: \"" + versions["SUBSTRATE_VERSION"] + "\"\n"
	tests := []struct {
		name            string
		config          string
		atelet, podcert string
	}{
		{name: "atelet and the certificate controller follow substrate", config: base, atelet: substrateMirror, podcert: substrateMirror},
		{name: "their own repositories, podCertificate", atelet: ownAtelet, podcert: ownPodcert,
			config: base + "  atelet:\n    repository: " + ownAtelet + "\n  podCertificate:\n    repository: " + ownPodcert + "\n"},
		{name: "their own repositories, pod_certificate", atelet: ownAtelet, podcert: ownPodcert,
			config: base + "  atelet:\n    repository: " + ownAtelet + "\n  pod_certificate:\n    repository: " + ownPodcert + "\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := installKagentFixture(t, true)
			res := existingOperatorRun(t, f, tc.config)
			require.Equal(t, 0, res.code, res.stderr)
			got, chartDir := pulls(t, f)
			assert.Equal(t, wantPulls(t, f, map[string]string{
				"kagent": kagentMirror, "kagent-crds": kagentMirror,
				"substrate": substrateMirror, "substrate-crds": substrateMirror,
				"substrate-atelet": tc.atelet, "substrate-podcert": tc.podcert,
			}), got)
			assertLocalCharts(t, f, "installed", chartDir)
		})
	}
}

func TestInstallKagentRefusesOperatorConfig(t *testing.T) {
	t.Parallel()
	versions := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	const head = "install:\n  defaultModelProvider: Ollama\n"
	wantPin := func(section, variable string) string {
		return "install." + section + ".version is '9.9.9', but drydock installs " + versions[variable] + " (" + variable + " in install/versions.env)"
	}
	tests := []struct {
		name       string
		config     string
		wantStderr string
	}{
		{name: "another kagent version", config: head + "  kagent:\n    version: \"9.9.9\"\n", wantStderr: wantPin("kagent", "KAGENT_VERSION")},
		{name: "another substrate version", config: head + "  substrate:\n    version: \"9.9.9\"\n", wantStderr: wantPin("substrate", "SUBSTRATE_VERSION")},
		{name: "another atelet version", config: head + "  atelet:\n    version: \"9.9.9\"\n", wantStderr: wantPin("atelet", "SUBSTRATE_VERSION")},
		{name: "another certificate controller version", config: head + "  pod_certificate:\n    version: \"9.9.9\"\n",
			wantStderr: wantPin("pod_certificate", "SUBSTRATE_VERSION")},
		{name: "https repository", config: head + "  kagent:\n    repository: https://charts.example.com\n",
			wantStderr: "install.kagent.repository must be an oci:// repository"},
		{name: "local directory", config: head + "  substrate:\n    repository: /srv/charts\n",
			wantStderr: "install.substrate.repository must be an oci:// repository"},
		{name: "repository with user information", config: head + "  atelet:\n    repository: oci://user:hunter2@example.com/charts\n",
			wantStderr: "install.atelet.repository must be an oci:// repository without user information"},
		{name: "repository with a space", config: head + "  podCertificate:\n    repository: \"oci://example.com/a --plain-http\"\n",
			wantStderr: "install.podCertificate.repository must be an oci:// repository"},
		{name: "both spellings", config: head + "  podCertificate:\n    repository: oci://example.com/a\n  pod_certificate:\n    repository: oci://example.com/b\n",
			wantStderr: "cannot define both install.podCertificate and install.pod_certificate"},
		{name: "section is not a mapping", config: head + "  substrate: oci://example.com/charts\n",
			wantStderr: "install.substrate must be a mapping"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := installKagentFixture(t, false)
			res := existingOperatorRun(t, f, tc.config)
			assert.NotEqual(t, 0, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
			assert.NotContains(t, res.stderr, "hunter2", "user information is not echoed")
			assert.Empty(t, f.callsTo(t, "helm"))
			assert.Empty(t, f.callsTo(t, "kagent"))
			assert.Empty(t, f.callsTo(t, "kubectl"))
		})
	}
}

func TestInstallKagentRefusesUnpinnedCharts(t *testing.T) {
	t.Parallel()
	versions := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	ateletChart := "ghcr.io/kagent-dev/substrate/helm/substrate-atelet:" + versions["SUBSTRATE_VERSION"]
	chartFile := func(t *testing.T, f *fixture, rel, body string) {
		t.Helper()
		writeFile(t, filepath.Join(f.rec, "platform-charts", rel), body, 0o600)
	}
	tests := []struct {
		name       string
		setup      func(t *testing.T, f *fixture)
		wantStderr []string
	}{
		{name: "the record has another digest than the registry holds",
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.editRecord(t, ateletChart, ateletChart+" "+otherDigest)
			},
			wantStderr: []string{"Error: oci://ghcr.io/kagent-dev/substrate/helm/substrate-atelet@" + otherDigest + ": not found",
				"could not pull oci://ghcr.io/kagent-dev/substrate/helm/substrate-atelet@" + otherDigest, "run make install again"}},
		{name: "a chart is not in the record", setup: func(t *testing.T, f *fixture) {
			t.Helper()
			f.editRecord(t, ateletChart)
		},
			wantStderr: []string{"has 0 lines for " + ateletChart, "hack/drift.sh --update-digests"}},
		{name: "a chart is in the record twice",
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.editRecord(t, ateletChart, ateletChart+" "+otherDigest, ateletChart+" "+otherDigest)
			},
			wantStderr: []string{"has 2 lines for " + ateletChart}},
		{name: "a malformed digest", setup: func(t *testing.T, f *fixture) {
			t.Helper()
			f.editRecord(t, ateletChart, ateletChart+" latest")
		},
			wantStderr: []string{"has a malformed digest for " + ateletChart}},
		{name: "an image the record does not name",
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				chartFile(t, f, "substrate/templates/new.yaml", componentImageLine("substrate", "newthing")+"\n")
			},
			wantStderr: []string{"has 0 lines for ghcr.io/kagent-dev/substrate/newthing:v" + versions["SUBSTRATE_VERSION"]}},
		{name: "a chart without the expected line",
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				chartFile(t, f, "substrate-podcert/templates/pod-certificate-controller.yaml", "        image: {{ .Values.image }}\n")
			},
			wantStderr: []string{"unexpected shape of chart substrate-podcert", "<no image line found>"}},
		{name: "an image line in another shape",
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				chartFile(t, f, "substrate/templates/new.yaml", `        image: "{{ include "substrate.componentImage" (list "atelet" .) }}"`+"\n")
			},
			wantStderr: []string{"unexpected shape of chart substrate:", `Lines left:         image: "{{ include`}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := installKagentFixture(t, false)
			tc.setup(t, f)
			res := f.run(t, "install-kagent.sh", nil)
			assert.Equal(t, 1, res.code, res.stderr)
			for _, want := range tc.wantStderr {
				assert.Contains(t, res.stderr, want)
			}
			assert.Empty(t, f.callsTo(t, "kagent"), "neither the dry run nor the install ran")
			assert.Empty(t, f.callsTo(t, "kubectl"), "no cluster contact")
		})
	}
}

func TestCheckVersionsOCIDigests(t *testing.T) {
	t.Parallel()
	pins := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	chart := "ghcr.io/kagent-dev/substrate/helm/substrate:" + pins["SUBSTRATE_VERSION"]
	controller := "ghcr.io/kagent-dev/kagent/controller:" + pins["KAGENT_VERSION"]
	worker := "ghcr.io/kagent-dev/substrate/ateworker-gvisor:v" + pins["SUBSTRATE_VERSION"]
	editRecord := func(ref string, lines ...string) func(t *testing.T, f *fixture) {
		return func(t *testing.T, f *fixture) {
			t.Helper()
			f.editRecord(t, ref, lines...)
		}
	}
	editValues := func(old, repl string) func(t *testing.T, f *fixture) {
		return func(t *testing.T, f *fixture) {
			t.Helper()
			values := readFileString(t, filepath.Join(f.root, "install", "values", "kagent.yaml"))
			require.Contains(t, values, old)
			f.write(t, "install/values/kagent.yaml", strings.Replace(values, old, repl, 1))
		}
	}
	tests := []struct {
		name       string
		mutate     func(t *testing.T, f *fixture)
		wantStderr []string
	}{
		{name: "the committed record and values"},
		{name: "a line no pin uses", mutate: editRecord(chart, chart+" "+otherDigest, "ghcr.io/kagent-dev/substrate/extra:v1 "+otherDigest),
			wantStderr: []string{"records ghcr.io/kagent-dev/substrate/extra:v1, which no pinned version uses", "1 version mismatch"}},
		{name: "a line is missing", mutate: editRecord(chart),
			wantStderr: []string{"has 0 lines for " + chart + ", need 1; run hack/drift.sh --update-digests", "1 version mismatch"}},
		{name: "a line twice", mutate: editRecord(chart, chart+" "+otherDigest, chart+" "+otherDigest),
			wantStderr: []string{"has 2 lines for " + chart, "1 version mismatch"}},
		{name: "a malformed digest", mutate: editRecord(chart, chart+" sha256:12"),
			wantStderr: []string{"has a malformed digest for " + chart + ": 'sha256:12'", "1 version mismatch"}},
		{name: "a version bumped and the record not", mutate: func(t *testing.T, f *fixture) {
			t.Helper()
			data := readFileString(t, filepath.Join(f.root, "install", "versions.env"))
			f.write(t, "install/versions.env", data+"SUBSTRATE_VERSION=9.9.9\n")
		}, wantStderr: []string{"records " + chart + ", which no pinned version uses",
			"has 0 lines for ghcr.io/kagent-dev/substrate/helm/substrate:9.9.9"}},
		{name: "no record", mutate: func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.Remove(f.recordPath()))
		}, wantStderr: []string{"install/oci-digests.txt is missing"}},
		{name: "the controller by another digest", mutate: editRecord(controller, controller+" "+otherDigest),
			wantStderr: []string{"has controller.image.tag '" + pins["KAGENT_VERSION"] + "@sha256:", "wants '" + pins["KAGENT_VERSION"] + "@" + otherDigest + "'", "1 version mismatch"}},
		{name: "the controller by tag alone", mutate: editValues(`tag: "`+pins["KAGENT_VERSION"]+"@", `tag: "`+pins["KAGENT_VERSION"]+`" # `),
			wantStderr: []string{"has controller.image.tag", "1 version mismatch"}},
		{name: "the worker by another digest", mutate: editRecord(worker, worker+" "+otherDigest),
			wantStderr: []string{"has substrateWorkerPool.workerImage", "wants '" + worker + "@" + otherDigest + "'", "1 version mismatch"}},
		{name: "no worker image", mutate: editValues("workerImage:", "otherImage:"),
			wantStderr: []string{"has substrateWorkerPool.workerImage '<none>'", "1 version mismatch"}},
		{name: "no values file", mutate: func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(f.root, "install", "values", "kagent.yaml")))
		}, wantStderr: []string{"install/values/kagent.yaml is missing", "1 version mismatch"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "check-versions.sh")
			f.write(t, "go.mod", goModOK)
			f.write(t, "Dockerfile", dockerfileOK)
			f.write(t, "infra/kind/versions.tf", versionsTFOK)
			f.write(t, "infra/aws/bedrock/versions.tf", awsVersionsTFOK)
			f.writeGatewayTemplates(t)
			if tc.mutate != nil {
				tc.mutate(t, f)
			}
			res := f.run(t, "check-versions.sh", nil)
			if tc.wantStderr == nil {
				assert.Equal(t, 0, res.code, res.stderr)
				return
			}
			assert.Equal(t, 1, res.code, res.stderr)
			for _, s := range tc.wantStderr {
				assert.Contains(t, res.stderr, s)
			}
		})
	}
}

// TestOCIReferences: what hack/drift.sh --update-digests records is what the committed record lists.
func TestOCIReferences(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "check-versions.sh")
	res := f.run(t, "check-versions.sh", []string{"--oci-references"})
	require.Equal(t, 0, res.code, res.stderr)
	record := ociRecord(t, filepath.Join(repoRoot(t), "install", "oci-digests.txt"))
	assert.ElementsMatch(t, slices.Collect(maps.Keys(record)), strings.Fields(res.stdout))
}
