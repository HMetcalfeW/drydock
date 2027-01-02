package hack_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	platformHead = "| Platform image | Platform | Critical | High |\n|---|---|---|---|\n"
	digestsFile  = "install/oci-digests.txt"
	versionsFile = "install/versions.env"
)

// The charts that --platform renders, which are those hack/install-kagent.sh installs and checks.
var platformChartNames = []string{"kagent", "substrate", "substrate-atelet", "substrate-podcert"}

func chartRef(name string) string {
	path := "substrate"
	if name == "kagent" {
		path = "kagent"
	}
	return "ghcr.io/kagent-dev/" + path + "/helm/" + name
}

func chartValues(name string) string { return "install/kagent-export/values/" + name + ".yaml" }

// recordedChart is the digest install/oci-digests.txt records for the chart.
func recordedChart(t *testing.T, name string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(chartRef(name)) + `:[0-9.]+ (sha256:[a-f0-9]{64})$`).
		FindStringSubmatch(readRepoFile(t, "install", "oci-digests.txt"))
	require.Len(t, m, 2, name)
	return m[1]
}

// recordedImage is the "repository:tag" install/oci-digests.txt records for a kagent or Substrate image.
func recordedImage(t *testing.T, name string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^(ghcr\.io/kagent-dev/(?:kagent|substrate)/` + regexp.QuoteMeta(name) + `:[v0-9.]+) `).
		FindStringSubmatch(readRepoFile(t, "install", "oci-digests.txt"))
	require.Len(t, m, 2, name)
	return m[1]
}

// The images that the fake charts pin, in their order, with synthetic digests: the harness images of the fake
// kagent chart and the three of the fake substrate chart.
var (
	harnessPinned = []string{
		"ghcr.io/kagent-dev/kagent/claude-harness@sha256:" + strings.Repeat("1", 64),
		"ghcr.io/kagent-dev/kagent/codex-harness@sha256:" + strings.Repeat("2", 64),
		"ghcr.io/kagent-dev/kagent/golang-adk@sha256:" + strings.Repeat("3", 64),
	}
	chartGateway = "cr.agentgateway.dev/agentgateway:v0.0.0-alpha.9dcde506@sha256:" + strings.Repeat("b", 64)
	chartRustfs  = "rustfs/rustfs:1.0.3@sha256:" + strings.Repeat("c", 64)
	chartAWSCLI  = "amazon/aws-cli:2.38.5@sha256:" + strings.Repeat("d", 64)
	chartPinned  = []string{
		"cr.agentgateway.dev/agentgateway@sha256:" + strings.Repeat("b", 64),
		"docker.io/rustfs/rustfs@sha256:" + strings.Repeat("c", 64),
		"docker.io/amazon/aws-cli@sha256:" + strings.Repeat("d", 64),
	}
)

// fakeCharts is what the fake helm prints for each chart, in the shapes of the real renders: the harness images of
// kagent's controller config, its empty guestImage and quoted images, the Substrate images by tag, and the three
// that the substrate chart pins by digest, the gateway twice.
func fakeCharts(t *testing.T) map[string]string {
	t.Helper()
	image := func(name string) string { return "        image: " + recordedImage(t, name) + "\n" }
	var substrate strings.Builder
	substrate.WriteString("---\nkind: Deployment\n# the image's roots\n")
	for _, name := range []string{"ate-idp-server", "ateapi", "atecontroller", "kubernetes-secrets", "objectstore-plugin"} {
		substrate.WriteString(image(name) + "        imagePullPolicy: IfNotPresent\n")
	}
	substrate.WriteString("      - image: " + chartGateway + "\n")
	for _, pinned := range []string{chartGateway, chartRustfs, chartAWSCLI} {
		substrate.WriteString("        image: " + pinned + "\n")
	}
	return map[string]string{
		"kagent": "---\nkind: ConfigMap\ndata:\n    harnessImages:\n" +
			"      claude: " + harnessPinned[0] + "\n" +
			"      codex: " + harnessPinned[1] + "\n" +
			"      kagent: " + harnessPinned[2] + "\n" +
			"      guestImage: \"\"\n" +
			"          image: \"" + recordedImage(t, "controller") + "\"\n" +
			"  workerImage: \"" + recordedImage(t, "ateworker-gvisor") + "\"\n",
		"substrate":         substrate.String(),
		"substrate-atelet":  "---\nkind: DaemonSet\n" + image("objectstore-plugin") + image("atelet"),
		"substrate-podcert": "---\nkind: Deployment\n" + image("podcertcontroller"),
	}
}

// platformImages is what --platform scans, read from the tracked files apart from the script: the lines of
// oci-digests.txt that are no chart, the five pins of versions.env and the images that the fake charts pin, each
// by digest.
func platformImages(t *testing.T) []string {
	t.Helper()
	var out []string
	charts := 0
	for _, line := range strings.Split(strings.TrimSpace(readRepoFile(t, "install", "oci-digests.txt")), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		require.Len(t, fields, 2, line)
		if strings.Contains(fields[0], "/helm/") || strings.Contains(fields[0], "/charts/") {
			charts++
			continue
		}
		repository, _, ok := strings.Cut(fields[0], ":")
		require.True(t, ok, line)
		out = append(out, repository+"@"+fields[1])
	}
	require.NotEmpty(t, out)
	require.Positive(t, charts, "the record holds chart lines to leave out")
	versions := readRepoFile(t, "install", "versions.env")
	for _, pin := range []struct{ key, repository string }{
		{"AGENTGATEWAY_CONTROLLER_DIGEST", "cr.agentgateway.dev/controller"},
		{"AGENTGATEWAY_PROXY_DIGEST", "cr.agentgateway.dev/agentgateway"},
		{"METRICS_SERVER_IMAGE_DIGEST", "registry.k8s.io/metrics-server/metrics-server"},
		{"REGISTRY_IMAGE", "docker.io/library/registry"},
		{"POSTGRES_IMAGE", "docker.io/library/postgres"},
	} {
		m := regexp.MustCompile(`(?m)^` + pin.key + `=(?:[^@\n]*@)?(sha256:[a-f0-9]{64})$`).FindStringSubmatch(versions)
		require.Len(t, m, 2, pin.key)
		out = append(out, pin.repository+"@"+m[1])
	}
	return append(append(out, harnessPinned...), chartPinned...)
}

// platformScans is "registry:REF PLATFORM" of every call of Grype, in order.
func platformScans(t *testing.T, f *fixture) []string {
	t.Helper()
	var out []string
	for _, call := range f.callsTo(t, "grype") {
		args := strings.Split(call, "\t")
		require.Len(t, args, 8, call)
		out = append(out, args[3]+" "+args[5])
	}
	return out
}

func wantScans(images []string) []string {
	var out []string
	for _, image := range images {
		out = append(out, "registry:"+image+" linux/amd64", "registry:"+image+" linux/arm64")
	}
	return out
}

// platformTable is the table with the counts that counts gives for a row, "0 | 0" for a row it does not name.
func platformTable(images []string, counts map[string]string) string {
	var table strings.Builder
	table.WriteString(platformHead)
	for _, image := range images {
		name, _, _ := strings.Cut(image, "@")
		for _, platform := range []string{"linux/amd64", "linux/arm64"} {
			count, ok := counts[name+" "+platform]
			if !ok {
				count = "0 | 0"
			}
			table.WriteString("| " + image + " | " + platform + " | " + count + " |\n")
		}
	}
	return table.String()
}

// everyPlatformRow gives count to every row of images.
func everyPlatformRow(images []string, count string) map[string]string {
	out := map[string]string{}
	for _, image := range images {
		name, _, _ := strings.Cut(image, "@")
		out[name+" linux/amd64"], out[name+" linux/arm64"] = count, count
	}
	return out
}

func TestImageScanPlatform(t *testing.T) {
	t.Parallel()
	images := platformImages(t)
	args := []string{"--platform"}
	answer := func(t *testing.T, f *fixture, name, content string) {
		t.Helper()
		writeFile(t, filepath.Join(f.rec, name), content, 0o600)
	}
	// run has the summary file only in the caller's environment, so it reaches the script only if the script
	// keeps it.
	run := func(t *testing.T, f *fixture, extra ...string) (result, string) {
		t.Helper()
		summary := filepath.Join(t.TempDir(), "summary.md")
		res := scanIn(t, f, f.root, args, append([]string{"GITHUB_STEP_SUMMARY=" + summary}, extra...)...)
		data, err := os.ReadFile(summary) //nolint:gosec // the test's own file
		if !os.IsNotExist(err) {
			require.NoError(t, err)
		}
		return res, string(data)
	}
	renders := fakeCharts(t)
	// clean answers every scan with no finding and renders the fake charts. The fixture holds no Dockerfile.
	clean := func(t *testing.T) *fixture {
		t.Helper()
		f := scanFixture(t)
		for _, name := range platformChartNames {
			f.write(t, chartValues(name), readRepoFile(t, chartValues(name)))
			answer(t, f, "chart-"+name+".yaml", renders[name])
		}
		f.trusted(t, "helm", helmFindsFolders+`cat "$REC/chart-$2.yaml"
[ ! -f "$REC/helm-exit-$2" ] || exit "$(cat "$REC/helm-exit-$2")"`)
		answer(t, f, "out.json", grypeReport())
		return f
	}
	// rendered says whether helm was asked for the chart.
	rendered := func(t *testing.T, f *fixture, name string) bool {
		t.Helper()
		return slices.ContainsFunc(f.callsTo(t, "helm"), func(call string) bool {
			return strings.HasPrefix(call, "helm\ttemplate\t"+name+"\t")
		})
	}

	t.Run("scans exactly the tracked images, charts left out, on both platforms", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		res, summary := run(t, f)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, wantScans(images), platformScans(t, f))
		assert.Equal(t, platformTable(images, nil), res.stdout)
		assert.Equal(t, res.stdout, summary, "the job summary gets the same table")
		for _, call := range f.callsTo(t, "grype") {
			for _, unwanted := range []string{"/helm/", "/charts/", "kindest/node", "buildkit", "syft"} {
				assert.NotContains(t, call, unwanted)
			}
		}
	})

	critical := scanMatch{"CVE-2026-0002", "Critical", "busybox", "1.37.0-r1", "not-fixed"}
	high := scanMatch{"GO-2026-7038", "High", "stdlib", "go1.27.4", "fixed"}
	// pinned is the reference of the platform image of repository.
	pinned := func(t *testing.T, repository string) string {
		t.Helper()
		i := slices.IndexFunc(images, func(s string) bool { return strings.HasPrefix(s, repository+"@") })
		require.GreaterOrEqual(t, i, 0, repository)
		return images[i]
	}
	const postgresName, registryName = "docker.io/library/postgres", "docker.io/library/registry"
	// unaccepted is the line on stderr that names critical in the image of repository on platform.
	unaccepted := func(t *testing.T, repository, platform string) string {
		t.Helper()
		return "image-scan.sh: error: " + pinned(t, repository) + " (" + platform +
			"): unaccepted Critical finding: CVE-2026-0002 busybox 1.37.0-r1 fix:not-fixed\n"
	}
	unused := func(id, image string) string {
		return "image-scan.sh: note: install/accepted-vulnerabilities.json: " + id + " for " + image + " matches no Critical or High finding\n"
	}
	entry := func(id, image string) map[string]any { return scanAcceptance(id, image, scanDay(30)) }

	t.Run("an unaccepted Critical fails after the whole table and is named", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		answer(t, f, "out-postgres-arm64.json", grypeReport(critical, high, high,
			scanMatch{"GO-2026-7038", "High", "golang.org/x/net", "v0.1.0", "fixed"},
			scanMatch{"CVE-2026-0004", "Medium", "git", "2.54.1-r0", "fixed"}))
		answer(t, f, "out-registry.json", grypeReport(critical))
		res, summary := run(t, f)
		require.Equal(t, 1, res.code, res.stderr)
		want := platformTable(images, map[string]string{
			postgresName + " linux/arm64": "1 | 2",
			registryName + " linux/amd64": "1 | 0",
			registryName + " linux/arm64": "1 | 0",
		})
		assert.Equal(t, want, res.stdout)
		assert.Equal(t, want, summary)
		assert.Equal(t, wantScans(images), platformScans(t, f), "a finding stops no scan")
		assert.Equal(t, unaccepted(t, registryName, "linux/amd64")+unaccepted(t, registryName, "linux/arm64")+
			unaccepted(t, postgresName, "linux/arm64"), res.stderr, "each Critical once, and no High")
	})

	t.Run("High findings alone pass", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		answer(t, f, "out.json", grypeReport(high))
		res, _ := run(t, f)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, platformTable(images, everyPlatformRow(images, "0 | 1")), res.stdout)
		assert.Empty(t, res.stderr)
	})

	t.Run("a Critical that is accepted for its image passes and stays counted", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		f.write(t, "install/accepted-vulnerabilities.json",
			scanAccepted(entry(critical.id, postgresName), entry(critical.id, registryName)))
		answer(t, f, "out-postgres-arm64.json", grypeReport(critical))
		answer(t, f, "out-registry.json", grypeReport(critical))
		res, _ := run(t, f)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, platformTable(images, map[string]string{
			postgresName + " linux/arm64": "1 | 0",
			registryName + " linux/amd64": "1 | 0",
			registryName + " linux/arm64": "1 | 0",
		}), res.stdout)
		assert.Empty(t, res.stderr, "both entries matched")
	})

	// Critical in postgres alone, with an acceptance that is not one of that id for that image.
	for _, tc := range []struct {
		name, id, image, note string
	}{
		{name: "another platform image", id: critical.id, image: registryName, note: unused(critical.id, registryName)},
		{name: "an image of drydock's with the same last name", id: critical.id, image: "postgres"},
		{name: "the repository under another registry name", id: critical.id, image: "index.docker.io/library/postgres",
			note: unused(critical.id, "index.docker.io/library/postgres")},
		{name: "another id", id: "CVE-2026-0003", image: postgresName, note: unused("CVE-2026-0003", postgresName)},
	} {
		t.Run("an acceptance does not count when it is for "+tc.name, func(t *testing.T) {
			t.Parallel()
			f := clean(t)
			f.write(t, "install/accepted-vulnerabilities.json", scanAccepted(entry(tc.id, tc.image)))
			answer(t, f, "out-postgres.json", grypeReport(critical))
			res, _ := run(t, f)
			require.Equal(t, 1, res.code, res.stderr)
			assert.Equal(t, unaccepted(t, postgresName, "linux/amd64")+unaccepted(t, postgresName, "linux/arm64")+tc.note, res.stderr)
		})
	}

	t.Run("a platform entry that matches nothing is noted, and one of drydock's is not", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		f.write(t, "install/accepted-vulnerabilities.json",
			scanAccepted(entry(critical.id, postgresName), entry(high.id, "mock-llm")))
		res, _ := run(t, f)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, unused(critical.id, postgresName), res.stderr)
	})

	for _, tc := range []struct{ name, image string }{{"a platform image", postgresName}, {"an image of drydock's", "mock-llm"}} {
		t.Run("an expired acceptance of "+tc.name+" fails before any scan", func(t *testing.T) {
			t.Parallel()
			f := clean(t)
			f.write(t, "install/accepted-vulnerabilities.json", scanAccepted(scanAcceptance(critical.id, tc.image, scanDay(-1))))
			answer(t, f, "out-postgres.json", grypeReport(critical))
			res, summary := run(t, f)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "the acceptance of "+critical.id+" for "+tc.image+" expired on "+scanDay(-1))
			assert.Empty(t, res.stdout+summary)
			assert.Empty(t, f.callsTo(t, "grype"))
		})
	}

	for name, accepted := range map[string]string{
		"a broken file":          "not JSON\n",
		"an image named by tag":  scanAccepted(entry(critical.id, postgresName+":18.7-alpine")),
		"an image by its digest": scanAccepted(entry(critical.id, postgresName+"@sha256:"+strings.Repeat("a", 64))),
	} {
		t.Run("an accepted file that breaks the rules is refused before any scan: "+name, func(t *testing.T) {
			t.Parallel()
			f := clean(t)
			f.write(t, "install/accepted-vulnerabilities.json", accepted)
			res, _ := run(t, f)
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, "install/accepted-vulnerabilities.json: ")
			assert.Empty(t, f.callsTo(t, "grype"))
		})
	}

	t.Run("a scan that did not complete fails beside an unaccepted Critical, and notes no entry", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		f.write(t, "install/accepted-vulnerabilities.json", scanAccepted(entry(high.id, postgresName)))
		answer(t, f, "exit-postgres-amd64", "3")
		answer(t, f, "out-registry.json", grypeReport(critical))
		res, _ := run(t, f)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Equal(t, "image-scan.sh: error: the scan of "+pinned(t, postgresName)+" (linux/amd64) did not complete\n"+
			unaccepted(t, registryName, "linux/amd64")+unaccepted(t, registryName, "linux/arm64"), res.stderr)
	})

	t.Run("the summary is appended to, and without one the table is only printed", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		summary := filepath.Join(t.TempDir(), "summary.md")
		writeFile(t, summary, "earlier\n", 0o600)
		res := scanIn(t, f, f.root, args, "GITHUB_STEP_SUMMARY="+summary)
		require.Equal(t, 0, res.code, res.stderr)
		data, err := os.ReadFile(summary) //nolint:gosec // the test's own file
		require.NoError(t, err)
		assert.Equal(t, "earlier\n"+res.stdout, string(data))

		for _, extra := range [][]string{nil, {"GITHUB_STEP_SUMMARY="}} {
			res = scanIn(t, f, f.root, args, extra...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, platformTable(images, nil), res.stdout)
		}
	})

	for _, tc := range []struct{ name, file, content string }{
		{"Grype fails", "exit-postgres-amd64", "3"},
		{"the report is no report", "out-postgres-amd64.json", "{}\n"},
		{"a severity Grype does not define", "out-postgres-amd64.json", grypeReport(scanMatch{"CVE-2026-0013", "Severe", "git", "1", "fixed"})},
		{"an empty id", "out-postgres-amd64.json", grypeReport(scanMatch{"", "Critical", "git", "1", "fixed"})},
		{"an id with a space", "out-postgres-amd64.json", grypeReport(scanMatch{"X Low", "Critical", "git", "1", "fixed"})},
		{"an id with a newline", "out-postgres-amd64.json", grypeReport(scanMatch{"X\nbelow", "Critical", "git", "1", "fixed"})},
		{"an id with a tab", "out-postgres-amd64.json", grypeReport(scanMatch{"X\tLow", "Critical", "git", "1", "fixed"})},
		{"an id outside ASCII", "out-postgres-amd64.json", grypeReport(scanMatch{"CVE\u00a02026", "Critical", "git", "1", "fixed"})},
		{"a bad id beside a good match", "out-postgres-amd64.json", grypeReport(
			scanMatch{"CVE-2026-0014", "High", "git", "1", "fixed"}, scanMatch{"", "Low", "git", "1", "fixed"})},
	} {
		t.Run("a scan that did not complete exits 1 and names the image: "+tc.name, func(t *testing.T) {
			t.Parallel()
			f := clean(t)
			answer(t, f, tc.file, tc.content)
			res, summary := run(t, f)
			assert.Equal(t, 1, res.code, res.stderr)
			i := slices.IndexFunc(images, func(s string) bool { return strings.HasPrefix(s, "docker.io/library/postgres@") })
			require.GreaterOrEqual(t, i, 0)
			postgres := images[i]
			assert.Contains(t, res.stderr, "error: the scan of "+postgres+" (linux/amd64) did not complete")
			assert.NotContains(t, res.stderr, "(linux/arm64)")
			want := platformTable(images, map[string]string{"docker.io/library/postgres linux/amd64": "not scanned | not scanned"})
			assert.Equal(t, want, res.stdout)
			assert.Equal(t, want, summary)
			assert.Equal(t, wantScans(images), platformScans(t, f), "the other scans still run")
		})
	}

	t.Run("ids of the other forms that Grype gives are counted", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		var matches []scanMatch
		for _, id := range []string{"GHSA-abcd-2345-wxyz", "TEMP-0841856-B18BAF", "RHSA-2026:1234", "ALAS2023-2026-001", "CGA-2222-3333-4444"} {
			matches = append(matches, scanMatch{id, "Critical", "git", "1", "fixed"})
		}
		answer(t, f, "out-registry.json", grypeReport(matches...))
		res, _ := run(t, f)
		require.Equal(t, 1, res.code, res.stderr)
		assert.Equal(t, platformTable(images, map[string]string{
			"docker.io/library/registry linux/amd64": "5 | 0",
			"docker.io/library/registry linux/arm64": "5 | 0",
		}), res.stdout)
		for _, match := range matches {
			assert.Contains(t, res.stderr, "unaccepted Critical finding: "+match.id+" git 1 fix:fixed\n")
		}
	})

	t.Run("a summary that cannot be written exits 1 before any scan", func(t *testing.T) {
		t.Parallel()
		for name, summary := range map[string]string{
			"a directory":      t.TempDir(),
			"a missing parent": filepath.Join(t.TempDir(), "none", "summary.md"),
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := clean(t)
				res := scanIn(t, f, f.root, args, "GITHUB_STEP_SUMMARY="+summary)
				assert.Equal(t, 1, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
				assert.Contains(t, res.stderr, summary)
				assert.Empty(t, f.callsTo(t, "grype"))
			})
		}
	})

	once := func(t *testing.T, f *fixture, image string) {
		t.Helper()
		scans := platformScans(t, f)
		for _, want := range wantScans([]string{image}) {
			count := 0
			for _, scan := range scans {
				if scan == want {
					count++
				}
			}
			assert.Equal(t, 1, count, want)
		}
	}

	t.Run("an image listed twice is scanned once", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		_, digest, _ := strings.Cut(harnessPinned[2], "@")
		record := readRepoFile(t, "install", "oci-digests.txt")
		first := record[strings.Index(record, "\nghcr.io/kagent-dev/kagent/controller:")+1:]
		first, _, _ = strings.Cut(first, "\n")
		require.NotEmpty(t, first)
		again := strings.Replace(first, ":", ":again-", 1)
		f.write(t, digestsFile, record+again+"\nghcr.io/kagent-dev/kagent/golang-adk:1.1.1 "+digest+"\n")
		answer(t, f, "chart-substrate-atelet.yaml", renders["substrate-atelet"]+"        image: "+harnessPinned[1]+"\n")
		res, _ := run(t, f)
		require.Equal(t, 0, res.code, res.stderr)
		assert.ElementsMatch(t, wantScans(images), platformScans(t, f))
	})

	t.Run("the codex harness image and the three of the substrate chart are scanned once each", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		res, _ := run(t, f)
		require.Equal(t, 0, res.code, res.stderr)
		for _, image := range append([]string{harnessPinned[1]}, chartPinned...) {
			once(t, f, image)
		}
	})

	t.Run("helm renders each recorded chart by digest alone, with the install's values", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		res, _ := run(t, f, "HELM_CACHE_HOME=/nowhere/cache", "HELM_REGISTRY_CONFIG=/nowhere/config")
		require.Equal(t, 0, res.code, res.stderr)
		var want []string
		for _, name := range platformChartNames {
			want = append(want, strings.Join([]string{
				"helm", "template", name, "oci://" + chartRef(name) + "@" + recordedChart(t, name),
				"-f", filepath.Join(f.root, chartValues(name)),
			}, "\t"))
		}
		assert.Equal(t, want, f.callsTo(t, "helm"))
		envs := f.childEnvs(t, "helm")
		require.Len(t, envs, len(platformChartNames))
		for _, env := range envs {
			assert.Contains(t, env["HOME"], "drydock-home.")
			assert.NotContains(t, env, "HELM_CACHE_HOME")
			assert.NotContains(t, env, "HELM_REGISTRY_CONFIG")
		}
	})

	t.Run("a folder named like a chart in the working directory is not taken for it", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		dir := t.TempDir()
		for _, name := range platformChartNames {
			plantChart(t, dir, "oci://"+chartRef(name)+"@"+recordedChart(t, name))
		}
		res := scanIn(t, f, dir, args)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, wantScans(images), platformScans(t, f))
		f.assertHelmRanFromRoot(t, len(platformChartNames))
	})

	for i, name := range platformChartNames {
		t.Run("an image that "+name+" pins under any key is added", func(t *testing.T) {
			t.Parallel()
			f := clean(t)
			digest := "@sha256:" + strings.Repeat(strconv.Itoa(4+i), 64)
			answer(t, f, "chart-"+name+".yaml",
				renders[name]+"    toolImage: example.com/tools/"+name+":1"+digest+"\n")
			res, _ := run(t, f)
			require.Equal(t, 0, res.code, res.stderr)
			once(t, f, "example.com/tools/"+name+digest)
			assert.Len(t, platformScans(t, f), 2*len(images)+2)
		})
	}

	t.Run("the forms of a line that pins an image, and empty worker and guest images", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		digest := func(c string) string { return "@sha256:" + strings.Repeat(c, 64) }
		answer(t, f, "chart-substrate-atelet.yaml", renders["substrate-atelet"]+
			"        image: \"example.com/double"+digest("4")+"\"\n"+
			"      - image: 'example.com:1"+digest("5")+"'  \n"+
			"      - some.other_key-2: example.com/list:v1"+digest("6")+"\n"+
			"        image: busybox:1"+digest("e")+"\n"+
			"      guestImage:\n      workerImage: ''\n      - guestImage: \"\"\n")
		res, _ := run(t, f)
		require.Equal(t, 0, res.code, res.stderr)
		for _, image := range []string{
			"docker.io/library/example.com" + digest("5"), "example.com/double" + digest("4"),
			"example.com/list" + digest("6"), "docker.io/library/busybox" + digest("e"),
		} {
			once(t, f, image)
		}
		assert.Len(t, platformScans(t, f), 2*len(images)+8)
	})

	t.Run("a recorded kagent-dev image by tag under another key is accepted", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		// The chart names no image under image, workerImage or guestImage.
		answer(t, f, "chart-substrate-atelet.yaml", "---\nkind: ConfigMap\n"+
			"      claude: "+recordedImage(t, "atelet")+"\n"+
			"      toolImage: \""+recordedImage(t, "ateapi")+"\"\n"+
			"      - other.image_key-2: '"+recordedImage(t, "controller")+"'  \n")
		res, _ := run(t, f)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, wantScans(images), platformScans(t, f))
	})

	// A chart that is not what this script reads, or that could not be rendered: nothing is scanned.
	const unrecorded = "has an image without a digest that install/oci-digests.txt does not record"
	const badRef = "has an image that is not key: repository[:tag]@sha256:<64 lowercase hex>"
	const noPin = "pins no image by digest"
	const noImage = "renders no image"
	type chartCase struct {
		name, chart, render, exit, want string
		code                            int
		line                            bool
	}
	var chartCases []chartCase
	// appended is one bad line after a chart that is otherwise good: the message names the chart and that line.
	appended := func(name, chart, line, want string) {
		chartCases = append(chartCases, chartCase{
			name: chart + " with " + name, chart: chart, render: renders[chart] + "        " + line + "\n",
			want: want, code: 2, line: true,
		})
	}
	for key, chart := range map[string]string{"image": "substrate-podcert", "workerImage": "kagent", "guestImage": "substrate-atelet"} {
		appended("an unrecorded "+key, chart, key+": ghcr.io/kagent-dev/substrate/other:v1.1.0", unrecorded)
	}
	hex := strings.Repeat("a", 64)
	recorded := recordedImage(t, "ateapi")
	for _, bad := range []struct{ name, line, want string }{
		{"a foreign image by tag", "image: docker.io/library/alpine:3", unrecorded},
		{"a quoted foreign image by tag", `image: "docker.io/library/alpine:3"`, unrecorded},
		{"a list item with a foreign image", "- image: alpine:3", unrecorded},
		{"a recorded image at another tag", "image: " + recorded + "9", unrecorded},
		{"a recorded image with no tag", "image: ghcr.io/kagent-dev/substrate/ateapi", unrecorded},
		{"a recorded image with a quote on one side", `image: "` + recorded, unrecorded},
		{"an empty image", "image:", unrecorded},
		{"an empty quoted image", `image: ""`, unrecorded},
		{"a short digest", "image: rustfs/rustfs@sha256:" + hex[1:], badRef},
		{"a long digest", "image: rustfs/rustfs@sha256:" + hex + "a", badRef},
		{"an upper case digest", "image: rustfs/rustfs@sha256:" + strings.ToUpper(hex), badRef},
		{"another digest algorithm", "image: rustfs/rustfs@sha512:" + hex, badRef},
		{"something after the digest", "image: " + chartRustfs + " x", badRef},
		{"a comment after the digest", "image: " + chartRustfs + " # x", badRef},
		{"quotes that do not match", `image: "` + chartRustfs + "'", badRef},
		{"two pairs of quotes", `image: ""` + chartRustfs + `""`, badRef},
		{"a pinned image with no key", "- busybox@sha256:" + hex, badRef},
		{"a pinned image with a tag and no key", "- busybox:1@sha256:" + hex, badRef},
		{"a pinned image in an argument", "- --image=rustfs/rustfs@sha256:" + hex, badRef},
		{"a pinned image in a flow list", `args: ["rustfs/rustfs@sha256:` + hex + `"]`, badRef},
		{"a pinned image in a comment", "# rustfs/rustfs@sha256:" + hex, badRef},
	} {
		appended(bad.name, "substrate", bad.line, bad.want)
	}
	// Under any other key, a line that names a kagent-dev image without a digest must be "key: reference" too.
	unknown := "ghcr.io/kagent-dev/kagent/claude-harness:1.1.1"
	for _, bad := range []struct{ name, line string }{
		{"an unrecorded kagent-dev image under another key", "claude: " + unknown},
		{"a quoted unrecorded kagent-dev image under another key", `codex: "` + unknown + `"`},
		{"a recorded image at another tag under another key", "toolImage: " + recorded + "9"},
		{"a kagent-dev image with no tag under another key", "toolImage: ghcr.io/kagent-dev/substrate/ateapi"},
		{"a kagent-dev image in a flow mapping", "- {image: " + recorded + "}"},
		{"a kagent-dev image under a quoted key", `"image": "` + recorded + `"`},
		{"a kagent-dev image in a flow list", `images: ["` + recorded + `"]`},
		{"a kagent-dev image as a list item with no key", "- " + recorded},
		{"a kagent-dev image in an argument", "- --image=" + recorded},
		{"a comment after a kagent-dev image", "toolImage: " + recorded + " # x"},
		{"a kagent-dev image in a comment", "# " + recorded},
	} {
		appended(bad.name, "kagent", bad.line, unrecorded)
	}
	noImages := func(name, chart, render string) {
		chartCases = append(chartCases, chartCase{name: chart + " with " + name, chart: chart, render: render, want: noImage, code: 2})
	}
	for _, chart := range platformChartNames {
		noImages("no image at all", chart, "kind: List\n")
	}
	noImages("an empty render", "substrate-atelet", "")
	noImages("only an empty guestImage", "kagent", "      guestImage: \"\"\n")
	const last = "substrate-podcert"
	failed := "helm template of the " + last + " chart failed"
	chartCases = append(chartCases,
		chartCase{name: last + " and a failing helm", chart: last, render: "", exit: "1", want: failed, code: 1},
		chartCase{name: last + " and a helm that fails after a whole render", chart: last, render: renders[last],
			exit: "3", want: failed, code: 1})
	for _, chart := range []string{"kagent", "substrate"} {
		chartCases = append(chartCases, chartCase{
			name: chart + " with no image by digest", chart: chart, render: "        image: " + recorded + "\n",
			want: noPin, code: 2,
		})
	}
	for _, tc := range chartCases {
		t.Run(tc.name+" scans nothing", func(t *testing.T) {
			t.Parallel()
			f := clean(t)
			answer(t, f, "chart-"+tc.chart+".yaml", tc.render)
			if tc.exit != "" {
				answer(t, f, "helm-exit-"+tc.chart, tc.exit)
			}
			res, summary := run(t, f)
			assert.Equal(t, tc.code, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			if tc.line {
				assert.Contains(t, res.stderr, chartRef(tc.chart)+": line "+strconv.Itoa(strings.Count(tc.render, "\n"))+" ")
			}
			if tc.want == noPin || tc.want == noImage {
				assert.Contains(t, res.stderr, chartRef(tc.chart)+" ")
			}
			assert.Empty(t, res.stdout)
			assert.Empty(t, summary)
			assert.Empty(t, f.callsTo(t, "grype"))
		})
	}

	type brokenCase struct {
		name, chart, want string
		change            func(t *testing.T, f *fixture)
	}
	var broken []brokenCase
	for _, name := range []string{"kagent", "substrate-podcert"} {
		broken = append(broken,
			brokenCase{"a record without " + name, name, "has 0 lines for " + chartRef(name) + ":", func(t *testing.T, f *fixture) {
				t.Helper()
				record := readRepoFile(t, "install", "oci-digests.txt")
				f.write(t, digestsFile, regexp.MustCompile(`(?m)^`+regexp.QuoteMeta(chartRef(name))+`:.*\n`).ReplaceAllString(record, ""))
			}},
			brokenCase{"no values file of " + name, name, chartValues(name) + " is missing", func(t *testing.T, f *fixture) {
				t.Helper()
				require.NoError(t, os.Remove(filepath.Join(f.root, chartValues(name))))
			}})
	}
	for key, name := range map[string]string{"KAGENT_VERSION": "kagent", "SUBSTRATE_VERSION": "substrate"} {
		broken = append(broken, brokenCase{"versions without " + key, name, "has 0 lines for " + chartRef(name) + ":", func(t *testing.T, f *fixture) {
			t.Helper()
			versions := readRepoFile(t, "install", "versions.env")
			f.write(t, versionsFile, regexp.MustCompile(`(?m)^`+key+`=.*\n`).ReplaceAllString(versions, ""))
		}})
	}
	for _, tc := range broken {
		t.Run(tc.name+" exits 2 and does not render that chart", func(t *testing.T) {
			t.Parallel()
			f := clean(t)
			tc.change(t, f)
			res, _ := run(t, f, "KAGENT_VERSION=1.1.1", "SUBSTRATE_VERSION=1.1.0")
			assert.Equal(t, 2, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.False(t, rendered(t, f, tc.chart))
			assert.Empty(t, f.callsTo(t, "grype"))
		})
	}

	t.Run("a helm whose sha256 is not recorded is refused and not run", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		plant(t, f, "helm")
		res, _ := run(t, f)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "run make tools")
		assert.Empty(t, f.plantedRuns(t))
		assert.Empty(t, f.callsTo(t, "grype"))
	})

	t.Run("a first image that did not complete stops no other", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		answer(t, f, "exit", "1")
		res, _ := run(t, f)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Equal(t, platformTable(images, everyPlatformRow(images, "not scanned | not scanned")), res.stdout)
		assert.Equal(t, wantScans(images), platformScans(t, f))
	})

	// A list that is malformed or empty: exit 2, and nothing is scanned.
	record := readRepoFile(t, "install", "oci-digests.txt")
	versions := readRepoFile(t, "install", "versions.env")
	digest := "sha256:" + strings.Repeat("a", 64)
	controller := "ghcr.io/kagent-dev/kagent/controller:1.1.1"
	const badLine = " is not registry/path:tag sha256:<64 lowercase hex>"
	const badImage = " is not a kagent or Substrate image on ghcr.io"
	lineNumber := strconv.Itoa(strings.Count(record, "\n") + 1)
	type listCase struct{ name, file, content, want string }
	var lists []listCase
	for _, bad := range []struct{ name, line, want string }{
		{"a tag without a digest", controller, badLine},
		{"a digest without a tag", "ghcr.io/kagent-dev/kagent/controller " + digest, badLine},
		{"a short digest", controller + " sha256:" + strings.Repeat("a", 63), badLine},
		{"an upper case digest", controller + " sha256:" + strings.Repeat("A", 64), badLine},
		{"something after the digest", controller + " " + digest + " x", badLine},
		{"another owner", "ghcr.io/someone/kagent/controller:1 " + digest, badImage},
		{"another registry", "docker.io/library/alpine:3 " + digest, badImage},
		{"a registry that starts like ghcr.io", "ghcr.io.example.com/kagent-dev/kagent/controller:1 " + digest, badImage},
	} {
		lists = append(lists, listCase{"a record with " + bad.name, digestsFile, record + bad.line + "\n", "line " + lineNumber + bad.want})
	}
	var charts []string
	for _, line := range strings.Split(record, "\n") {
		if strings.Contains(line, "/helm/") || strings.Contains(line, "/charts/") {
			charts = append(charts, line)
		}
	}
	lists = append(lists,
		listCase{"an empty record", digestsFile, "\n", digestsFile + " lists no image"},
		listCase{"a record of charts only", digestsFile, strings.Join(charts, "\n") + "\n", digestsFile + " lists no image"},
	)
	for _, pin := range []struct {
		key, value string
	}{
		{"AGENTGATEWAY_CONTROLLER_DIGEST", ""},
		{"AGENTGATEWAY_PROXY_DIGEST", "v1.8.1"},
		{"METRICS_SERVER_IMAGE_DIGEST", "sha256:abc"},
		{"REGISTRY_IMAGE", "registry:2"},
		{"REGISTRY_IMAGE", "other:2@" + digest},
		{"POSTGRES_IMAGE", "postgres:18.7-alpine"},
		{"POSTGRES_IMAGE", "postgres@" + digest},
		{"POSTGRES_IMAGE", ""},
	} {
		line := regexp.MustCompile(`(?m)^` + pin.key + `=.*$`)
		require.Regexp(t, line, versions)
		lists = append(lists, listCase{
			"the pin " + pin.key + "=" + pin.value, versionsFile,
			line.ReplaceAllLiteralString(versions, pin.key+"="+pin.value), versionsFile + ": " + pin.key + " is not ",
		})
	}
	for _, tc := range lists {
		t.Run(tc.name+" exits 2 and scans nothing", func(t *testing.T) {
			t.Parallel()
			f := clean(t)
			f.write(t, tc.file, tc.content)
			res, summary := run(t, f)
			assert.Equal(t, 2, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.Empty(t, res.stdout)
			assert.Empty(t, summary)
			assert.Empty(t, f.callsTo(t, "grype"))
		})
	}

	t.Run("a missing record exits 2 and scans nothing", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		require.NoError(t, os.Remove(filepath.Join(f.root, digestsFile)))
		res, _ := run(t, f)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, digestsFile+" is missing")
		assert.Empty(t, f.callsTo(t, "grype"))
	})

	other := "sha256:" + strings.Repeat("e", 64)
	caller := []string{
		"AGENTGATEWAY_CONTROLLER_DIGEST=" + other, "AGENTGATEWAY_PROXY_DIGEST=" + other, "METRICS_SERVER_IMAGE_DIGEST=" + other,
		"REGISTRY_IMAGE=registry:9@" + other, "POSTGRES_IMAGE=postgres:9@" + other, "DIGESTS=/nowhere", "ROOT=/nowhere",
		"refs=" + other, "SUBSTRATE_VERSION=9.9.9", "KAGENT_VERSION=9.9.9",
	}

	t.Run("no value of the caller's environment changes the list", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		res, _ := run(t, f, caller...)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, wantScans(images), platformScans(t, f))
	})

	t.Run("a pin the file lacks is not taken from the caller", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		f.write(t, versionsFile, regexp.MustCompile(`(?m)^REGISTRY_IMAGE=.*\n`).ReplaceAllString(versions, ""))
		res, _ := run(t, f, caller...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "REGISTRY_IMAGE is not ")
		assert.Empty(t, f.callsTo(t, "grype"))
	})

	t.Run("one scratch database, an empty config and HTTPS for every scan", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		res, _ := run(t, f, "GRYPE_ONLY_FIXED=true", "GRYPE_DB_CACHE_DIR=/nowhere/db")
		require.Equal(t, 0, res.code, res.stderr)
		config, err := os.ReadFile(filepath.Join(f.rec, "config.empty"))
		require.NoError(t, err, "no call had an empty config file")
		assert.Len(t, strings.Fields(string(config)), 2*len(images))
		envs := f.childEnvs(t, "grype")
		require.Len(t, envs, 2*len(images))
		for _, env := range envs {
			assert.Equal(t, envs[0]["GRYPE_DB_CACHE_DIR"], env["GRYPE_DB_CACHE_DIR"])
			assert.Contains(t, env["GRYPE_DB_CACHE_DIR"], "drydock-home.")
			assert.Equal(t, "false", env["GRYPE_REGISTRY_INSECURE_USE_HTTP"])
			assert.NotContains(t, env, "GRYPE_ONLY_FIXED")
		}
	})

	t.Run("less than 8 GB free fails before any scan", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		scanFree(t, f, 8<<20-1)
		res, summary := run(t, f)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "less than 8 GB free")
		assert.Empty(t, summary)
		assert.Empty(t, f.callsTo(t, "grype"))
	})

	t.Run("a grype whose sha256 is not recorded is refused and not run", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		plant(t, f, "grype")
		res, _ := run(t, f)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "run make tools")
		assert.Empty(t, f.plantedRuns(t))
	})
}
