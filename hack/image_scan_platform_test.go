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
	// substrateChartRef is the chart that --platform renders, and substrateValues the values it renders it with.
	substrateChartRef = "ghcr.io/kagent-dev/substrate/helm/substrate"
	substrateValues   = "install/kagent-export/values/substrate.yaml"
)

// The images that the fake substrate chart pins itself, in its order, with synthetic digests.
var (
	chartGateway = "cr.agentgateway.dev/agentgateway:v0.0.0-alpha.9dcde506@sha256:" + strings.Repeat("b", 64)
	chartRustfs  = "rustfs/rustfs:1.0.3@sha256:" + strings.Repeat("c", 64)
	chartAWSCLI  = "amazon/aws-cli:2.38.5@sha256:" + strings.Repeat("d", 64)
	chartPinned  = []string{
		"cr.agentgateway.dev/agentgateway@sha256:" + strings.Repeat("b", 64),
		"docker.io/rustfs/rustfs@sha256:" + strings.Repeat("c", 64),
		"docker.io/amazon/aws-cli@sha256:" + strings.Repeat("d", 64),
	}
)

// substrateChart is what the fake helm prints: every Substrate image of the record by its tag, then the three
// that the chart pins by digest, the gateway twice as the real chart has it.
func substrateChart(t *testing.T) string {
	t.Helper()
	tagged := regexp.MustCompile(`(?m)^ghcr\.io/kagent-dev/substrate/[a-z-]+:v[0-9.]+`).
		FindAllString(readRepoFile(t, "install", "oci-digests.txt"), -1)
	require.NotEmpty(t, tagged)
	var out strings.Builder
	out.WriteString("---\nkind: Deployment\n# the image's roots\n")
	for _, image := range tagged {
		out.WriteString("        image: " + image + "\n        imagePullPolicy: IfNotPresent\n")
	}
	out.WriteString("      - image: " + chartGateway + "\n")
	for _, image := range []string{chartGateway, chartRustfs, chartAWSCLI} {
		out.WriteString("        image: " + image + "\n")
	}
	return out.String()
}

// The Dockerfiles whose last stage names a harness image that --platform scans.
var harnessDockerfiles = []struct{ image, repository string }{
	{"snapshot-store", "ghcr.io/kagent-dev/kagent/golang-adk"},
	{"claude-subscription", "ghcr.io/kagent-dev/kagent/claude-harness"},
}

// platformImages is what --platform scans, read from the tracked files apart from the script: the lines of
// oci-digests.txt that are no chart, the two harness images of the Dockerfiles, the five pins of versions.env and
// the three images that the fake substrate chart pins, each by digest.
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
	for _, harness := range harnessDockerfiles {
		m := regexp.MustCompile(`(?m)^FROM `+regexp.QuoteMeta(harness.repository)+`@(sha256:[a-f0-9]{64})$`).
			FindAllStringSubmatch(readRepoFile(t, "images", harness.image, "Dockerfile"), -1)
		require.Len(t, m, 1, harness.image)
		out = append(out, harness.repository+"@"+m[0][1])
	}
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
	return append(out, chartPinned...)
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
	// clean answers every scan with no finding and renders the fake substrate chart.
	clean := func(t *testing.T) *fixture {
		t.Helper()
		f := scanFixture(t)
		for _, harness := range harnessDockerfiles {
			rel := filepath.Join("images", harness.image, "Dockerfile")
			f.write(t, rel, readRepoFile(t, rel))
		}
		f.write(t, substrateValues, readRepoFile(t, substrateValues))
		f.trusted(t, "helm", `cat "$REC/substrate.yaml"
[ ! -f "$REC/helm-exit" ] || exit "$(cat "$REC/helm-exit")"`)
		answer(t, f, "substrate.yaml", substrateChart(t))
		answer(t, f, "out.json", grypeReport())
		return f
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

	t.Run("findings are counted for their image and platform and fail nothing", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		critical := scanMatch{"CVE-2026-0002", "Critical", "busybox", "1.37.0-r1", "not-fixed"}
		high := scanMatch{"GO-2026-7038", "High", "stdlib", "go1.27.4", "fixed"}
		answer(t, f, "out-postgres-arm64.json", grypeReport(critical, high, high,
			scanMatch{"GO-2026-7038", "High", "golang.org/x/net", "v0.1.0", "fixed"},
			scanMatch{"CVE-2026-0004", "Medium", "git", "2.54.1-r0", "fixed"}))
		answer(t, f, "out-registry.json", grypeReport(critical))
		res, summary := run(t, f)
		require.Equal(t, 0, res.code, res.stderr)
		want := platformTable(images, map[string]string{
			"docker.io/library/postgres linux/arm64": "1 | 2",
			"docker.io/library/registry linux/amd64": "1 | 0",
			"docker.io/library/registry linux/arm64": "1 | 0",
		})
		assert.Equal(t, want, res.stdout)
		assert.Equal(t, want, summary)
	})

	t.Run("the accepted file has no say", func(t *testing.T) {
		t.Parallel()
		for name, accepted := range map[string]string{
			"an expired acceptance": scanAccepted(scanAcceptance("GO-2026-7038", "mock-llm", scanDay(-1))),
			"an acceptance":         scanAccepted(scanAcceptance("GO-2026-7038", "registry", scanDay(30))),
			"a broken file":         "not JSON\n",
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := clean(t)
				f.write(t, "install/accepted-vulnerabilities.json", accepted)
				answer(t, f, "out-registry.json", grypeReport(scanMatch{"GO-2026-7038", "High", "stdlib", "go1.27.4", "fixed"}))
				res, _ := run(t, f)
				require.Equal(t, 0, res.code, res.stderr)
				assert.Contains(t, res.stdout, " | linux/amd64 | 0 | 1 |\n")
			})
		}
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
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, platformTable(images, map[string]string{
			"docker.io/library/registry linux/amd64": "5 | 0",
			"docker.io/library/registry linux/arm64": "5 | 0",
		}), res.stdout)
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

	t.Run("an image listed twice is scanned once", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		harness := images[slices.IndexFunc(images, func(s string) bool { return strings.HasPrefix(s, harnessDockerfiles[0].repository+"@") })]
		_, digest, _ := strings.Cut(harness, "@")
		record := readRepoFile(t, "install", "oci-digests.txt")
		first := record[strings.Index(record, "\nghcr.io/kagent-dev/kagent/controller:")+1:]
		first, _, _ = strings.Cut(first, "\n")
		require.NotEmpty(t, first)
		f.write(t, digestsFile, record+first+"\n"+harnessDockerfiles[0].repository+":1.1.1 "+digest+"\n")
		res, _ := run(t, f)
		require.Equal(t, 0, res.code, res.stderr)
		scans := platformScans(t, f)
		assert.ElementsMatch(t, wantScans(images), scans)
	})

	// A Dockerfile that does not give its one harness reference: exit 2, and nothing is scanned.
	for _, harness := range harnessDockerfiles {
		rel := filepath.Join("images", harness.image, "Dockerfile")
		dockerfile := readRepoFile(t, rel)
		from := regexp.MustCompile(`(?m)^FROM ` + regexp.QuoteMeta(harness.repository) + `@.*$`)
		require.Len(t, from.FindAllString(dockerfile, -1), 1)
		good := from.FindString(dockerfile)
		pinned := "FROM " + harness.repository + "@sha256:"
		other := pinned + strings.Repeat("d", 64)
		notPinned := "a FROM line names " + harness.repository + " other than as "
		notLast := "the last FROM line is not " + harness.repository + "@sha256:"
		for _, bad := range []struct{ name, content, want string }{
			{"no reference", from.ReplaceAllLiteralString(dockerfile, "FROM scratch"), notLast},
			{"only a comment with the reference", from.ReplaceAllLiteralString(dockerfile, "# "+good+"\nFROM scratch"), notLast},
			{"a later stage on another image", dockerfile + "\nFROM scratch\n", notLast},
			{"two different references", other + " \n" + dockerfile, "names two references of " + harness.repository},
			{"a tag without a digest", from.ReplaceAllLiteralString(dockerfile, "FROM "+harness.repository+":1.1.1"), notPinned},
			{"a tag beside the digest", from.ReplaceAllLiteralString(dockerfile, strings.Replace(good, "@", ":1.1.1@", 1)), notPinned},
			{"an earlier stage by tag", "FROM " + harness.repository + ":1.1.1 AS build\n" + dockerfile, notPinned},
			{"no tag and no digest", from.ReplaceAllLiteralString(dockerfile, "FROM "+harness.repository), notPinned},
			{"a short digest", from.ReplaceAllLiteralString(dockerfile, pinned+strings.Repeat("a", 63)), notPinned},
			{"a long digest", from.ReplaceAllLiteralString(dockerfile, pinned+strings.Repeat("a", 65)), notPinned},
			{"an upper case digest", from.ReplaceAllLiteralString(dockerfile, pinned+strings.Repeat("A", 64)), notPinned},
			{"something after the digest", from.ReplaceAllLiteralString(dockerfile, good+" x"), notPinned},
			{"another owner", from.ReplaceAllLiteralString(dockerfile, strings.Replace(good, "kagent-dev", "someone", 1)), notLast},
			{"another repository", from.ReplaceAllLiteralString(dockerfile, strings.Replace(good, "@", "-other@", 1)), notLast},
		} {
			t.Run(harness.image+" with "+bad.name+" exits 2 and scans nothing", func(t *testing.T) {
				t.Parallel()
				f := clean(t)
				f.write(t, rel, bad.content)
				res, summary := run(t, f)
				assert.Equal(t, 2, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
				assert.Contains(t, res.stderr, rel+": ")
				assert.Contains(t, res.stderr, bad.want)
				assert.Empty(t, res.stdout)
				assert.Empty(t, summary)
				assert.Empty(t, f.callsTo(t, "grype"))
			})
		}
		t.Run("a missing "+harness.image+" Dockerfile exits 2 and scans nothing", func(t *testing.T) {
			t.Parallel()
			f := clean(t)
			require.NoError(t, os.Remove(filepath.Join(f.root, rel)))
			res, _ := run(t, f)
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, rel+" is missing")
			assert.Empty(t, f.callsTo(t, "grype"))
		})
	}

	chartDigest := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(substrateChartRef) + `:[0-9.]+ (sha256:[a-f0-9]{64})$`).
		FindStringSubmatch(readRepoFile(t, "install", "oci-digests.txt"))
	require.Len(t, chartDigest, 2)

	t.Run("helm renders the recorded chart by digest alone, with the install's values", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		res, _ := run(t, f, "HELM_CACHE_HOME=/nowhere/cache", "HELM_REGISTRY_CONFIG=/nowhere/config")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, []string{strings.Join([]string{
			"helm", "template", "substrate", "oci://" + substrateChartRef + "@" + chartDigest[1],
			"-f", filepath.Join(f.root, substrateValues),
		}, "\t")}, f.callsTo(t, "helm"))
		envs := f.childEnvs(t, "helm")
		require.Len(t, envs, 1)
		assert.Contains(t, envs[0]["HOME"], "drydock-home.")
		assert.NotContains(t, envs[0], "HELM_CACHE_HOME")
		assert.NotContains(t, envs[0], "HELM_REGISTRY_CONFIG")
	})

	t.Run("the three images of the chart are scanned once each", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		res, _ := run(t, f)
		require.Equal(t, 0, res.code, res.stderr)
		scans := platformScans(t, f)
		for _, image := range wantScans(chartPinned) {
			count := 0
			for _, scan := range scans {
				if scan == image {
					count++
				}
			}
			assert.Equal(t, 1, count, image)
		}
	})

	t.Run("a single name is on docker.io's library", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		answer(t, f, "substrate.yaml", "        image: busybox:1@sha256:"+strings.Repeat("e", 64)+"\n")
		res, _ := run(t, f)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stdout, "| docker.io/library/busybox@sha256:"+strings.Repeat("e", 64)+" | linux/amd64 |")
	})

	// A chart that is not what it was, or that could not be rendered: nothing is scanned.
	recorded := regexp.MustCompile(`(?m)^ghcr\.io/kagent-dev/substrate/ateapi:v[0-9.]+`).FindString(readRepoFile(t, "install", "oci-digests.txt"))
	require.NotEmpty(t, recorded)
	const unrecorded = "has an image without a digest that install/oci-digests.txt does not record"
	const badRef = "has an image that is not repository[:tag]@sha256:<64 lowercase hex>"
	const noPin = "pins no image by digest"
	line := func(image string) string { return "        image: " + image + "\n" }
	whole := substrateChart(t)
	with := func(image string) string { return whole + line(image) }
	lastLine := strconv.Itoa(strings.Count(whole, "\n") + 1)
	for _, tc := range []struct {
		name, chart, exit, want string
		code                    int
	}{
		{name: "an undigested foreign image", chart: with("docker.io/library/alpine:3"), want: unrecorded, code: 2},
		{name: "an undigested image of another owner", chart: with("rustfs/rustfs:1.0.3"), want: unrecorded, code: 2},
		{name: "an unknown substrate image", chart: with("ghcr.io/kagent-dev/substrate/other:v1.1.0"), want: unrecorded, code: 2},
		{name: "a substrate image at another tag", chart: with(recorded + "9"), want: unrecorded, code: 2},
		{name: "a substrate image with no tag", chart: with("ghcr.io/kagent-dev/substrate/ateapi"), want: unrecorded, code: 2},
		{name: "an undigested kagent image", chart: with("ghcr.io/kagent-dev/kagent/controller:1.1.1"), want: unrecorded, code: 2},
		{name: "a quoted image", chart: with(`"` + chartRustfs + `"`), want: badRef, code: 2},
		{name: "a short digest", chart: with("rustfs/rustfs@sha256:" + strings.Repeat("a", 63)), want: badRef, code: 2},
		{name: "a long digest", chart: with("rustfs/rustfs@sha256:" + strings.Repeat("a", 65)), want: badRef, code: 2},
		{name: "an upper case digest", chart: with("rustfs/rustfs@sha256:" + strings.Repeat("A", 64)), want: badRef, code: 2},
		{name: "another digest algorithm", chart: with("rustfs/rustfs@sha512:" + strings.Repeat("a", 64)), want: badRef, code: 2},
		{name: "something after the digest", chart: with(chartRustfs + " x"), want: badRef, code: 2},
		{name: "an empty image", chart: with(""), want: unrecorded, code: 2},
		{name: "no image by digest", chart: line(recorded), want: noPin, code: 2},
		{name: "no image at all", chart: "kind: List\n", want: noPin, code: 2},
		{name: "an empty render", chart: "", want: noPin, code: 2},
		{name: "a failing helm", chart: "", exit: "1", want: "helm template of the substrate chart failed", code: 1},
		{name: "a helm that fails after a whole render", chart: whole, exit: "3", want: "helm template of the substrate chart failed", code: 1},
	} {
		t.Run("a chart with "+tc.name+" scans nothing", func(t *testing.T) {
			t.Parallel()
			f := clean(t)
			answer(t, f, "substrate.yaml", tc.chart)
			if tc.exit != "" {
				answer(t, f, "helm-exit", tc.exit)
			}
			res, summary := run(t, f)
			assert.Equal(t, tc.code, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			if tc.want == unrecorded || tc.want == badRef {
				assert.Contains(t, res.stderr, substrateChartRef+": line "+lastLine+" ")
			}
			if tc.want == noPin {
				assert.Contains(t, res.stderr, substrateChartRef)
			}
			assert.Empty(t, res.stdout)
			assert.Empty(t, summary)
			assert.Empty(t, f.callsTo(t, "grype"))
		})
	}

	for _, tc := range []struct {
		name, want string
		change     func(t *testing.T, f *fixture)
	}{
		{"a record without the chart", "has 0 lines for " + substrateChartRef, func(t *testing.T, f *fixture) {
			t.Helper()
			record := readRepoFile(t, "install", "oci-digests.txt")
			f.write(t, digestsFile, regexp.MustCompile(`(?m)^`+regexp.QuoteMeta(substrateChartRef)+`:.*\n`).ReplaceAllString(record, ""))
		}},
		{"versions without SUBSTRATE_VERSION", "has 0 lines for " + substrateChartRef + ":", func(t *testing.T, f *fixture) {
			t.Helper()
			versions := readRepoFile(t, "install", "versions.env")
			f.write(t, versionsFile, regexp.MustCompile(`(?m)^SUBSTRATE_VERSION=.*\n`).ReplaceAllString(versions, ""))
		}},
		{"no values file", substrateValues + " is missing", func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(f.root, substrateValues)))
		}},
	} {
		t.Run(tc.name+" exits 2 and renders nothing", func(t *testing.T) {
			t.Parallel()
			f := clean(t)
			tc.change(t, f)
			res, _ := run(t, f, "SUBSTRATE_VERSION=1.1.0")
			assert.Equal(t, 2, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.Empty(t, f.callsTo(t, "helm"))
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
		"refs=" + other, "SUBSTRATE_VERSION=9.9.9",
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

	t.Run("make scan-platform runs this mode", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		copyFile(t, filepath.Join(repoRoot(t), "Makefile"), filepath.Join(f.root, "Makefile"), 0o600)
		res := f.make(t, "-n", "scan-platform")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stdout, "hack/image-scan.sh --platform")
	})
}
