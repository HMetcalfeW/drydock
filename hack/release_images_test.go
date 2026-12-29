package hack_test

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

type releaseImagesWorkflow struct {
	Name        string                      `json:"name"`
	On          map[string]any              `json:"on"`
	Permissions map[string]string           `json:"permissions"`
	Jobs        map[string]releaseImagesJob `json:"jobs"`
}

type releaseImagesJob struct {
	ciJob
	RunsOn      string              `json:"runs-on"`
	Concurrency map[string]any      `json:"concurrency"`
	Steps       []releaseImagesStep `json:"steps"`
}

type releaseImagesStep struct {
	ciStep
	Shell string `json:"shell"`
}

const (
	releaseImagePrefix = "ghcr.io/hmetcalfew/drydock/"
	releaseIdentity    = "https://github.com/HMetcalfeW/drydock/.github/workflows/release-images.yml@refs/heads/main"
	releaseIssuer      = "https://token.actions.githubusercontent.com"
)

func loadReleaseImagesWorkflow(t *testing.T) (string, releaseImagesWorkflow) {
	t.Helper()
	src := readRepoFile(t, ".github", "workflows", "release-images.yml")
	var wf releaseImagesWorkflow
	require.NoError(t, yaml.UnmarshalStrict([]byte(src), &wf))
	return src, wf
}

// releaseImagesStepNamed returns the one publish step with this name and its place in the job.
func releaseImagesStepNamed(t *testing.T, wf releaseImagesWorkflow, name string) (int, releaseImagesStep) {
	t.Helper()
	steps := wf.Jobs["publish"].Steps
	named := func(s releaseImagesStep) bool { return s.Name == name }
	i := slices.IndexFunc(steps, named)
	require.GreaterOrEqual(t, i, 0, "no step named %q", name)
	require.Equal(t, -1, slices.IndexFunc(steps[i+1:], named), "two steps named %q", name)
	return i, steps[i]
}

func TestReleaseImagesWorkflow(t *testing.T) {
	t.Parallel()
	src, wf := loadReleaseImagesWorkflow(t)
	assert.Equal(t, map[string]any{"workflow_dispatch": map[string]any{}}, wf.On)
	assert.Equal(t, map[string]string{}, wf.Permissions)

	require.Len(t, wf.Jobs, 1)
	job, ok := wf.Jobs["publish"]
	require.True(t, ok)
	assert.Equal(t, "github.repository == 'HMetcalfeW/drydock' && github.ref == 'refs/heads/main'", job.If)
	assert.Equal(t, "ubuntu-24.04-arm", job.RunsOn)
	assert.InDelta(t, 45, job.TimeoutMins, 0)
	assert.Nil(t, job.ContinueOnError)
	assert.Equal(t, map[string]any{
		"group":              "release-images-${{ matrix.image }}-${{ github.sha }}",
		"cancel-in-progress": false,
	}, job.Concurrency)
	assert.Equal(t, map[string]string{
		"contents": "read",
		"packages": "write",
		"id-token": "write",
	}, job.Permissions)
	require.NotNil(t, job.Strategy.FailFast)
	assert.False(t, *job.Strategy.FailFast)
	assert.Equal(t, []map[string]any{
		{"image": "mock-llm", "dockerfile": "Dockerfile"},
		{"image": "orchestration-filter", "dockerfile": "images/orchestration-filter/Dockerfile"},
		{"image": "snapshot-store", "dockerfile": "images/snapshot-store/Dockerfile"},
	}, job.Strategy.Matrix.Include)

	// An action step names its whole `with` map and the exact commit it is pinned to: these actions run with the
	// right to publish and sign, so a bump is made here too, on purpose. A run step has a script: run is its
	// exact text where one line says everything, and empty where a test below runs it.
	want := []struct {
		name   string
		id     string
		action string
		with   map[string]any
		env    map[string]string
		run    string
	}{
		{name: "Check release repository and ref"},
		{name: "Check out", action: "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1", with: map[string]any{
			"ref": "${{ github.sha }}", "persist-credentials": false,
		}},
		{name: "Read the image pins", id: "pins"},
		{name: "Set up Buildx", action: "docker/setup-buildx-action@f87e5991a6d7451dcb8d9637bfbc97413f497069 # v4.4.1", with: map[string]any{
			"driver-opts": "network=host\nimage=${{ steps.pins.outputs.buildkit }}\n",
		}},
		{name: "Install Cosign", action: "sigstore/cosign-installer@881c63bd87e38389154debd8331404ce7ca8a3ab # v4.1.4", with: map[string]any{
			"cosign-release": "v3.1.7",
		}},
		{name: "Install the pinned tools", run: "make tools"},
		{
			name: "Start the scan registry", env: map[string]string{"REGISTRY_IMAGE": "${{ steps.pins.outputs.registry }}"},
			run: "set -euo pipefail\n" +
				`docker run -d --name scan-registry -p 127.0.0.1:5000:5000 "$REGISTRY_IMAGE"` + "\n" +
				"curl -q -fsS --retry 30 --retry-delay 1 --retry-all-errors --max-time 5 -o /dev/null http://127.0.0.1:5000/v2/\n",
		},
		{name: "Build to the scan registry", id: "build", action: "docker/build-push-action@c3c9e263c25d99ce0380d002d59b67737d91b0dc # v7.4.0", with: map[string]any{
			"context": ".", "file": "${{ matrix.dockerfile }}", "platforms": "linux/amd64,linux/arm64",
			"push": true, "tags": "localhost:5000/${{ matrix.image }}:scan",
			"provenance": "mode=max", "attests": "type=sbom,generator=${{ steps.pins.outputs.sbom }}",
			"labels": "org.opencontainers.image.revision=${{ github.sha }}\n" +
				"org.opencontainers.image.version=sha-${{ github.sha }}\n",
		}},
		{
			name: "Scan",
			env:  map[string]string{"IMAGE_NAME": "${{ matrix.image }}", "IMAGE_DIGEST": "${{ steps.build.outputs.digest }}"},
			run:  `hack/image-scan.sh "$IMAGE_NAME" "localhost:5000/$IMAGE_NAME@$IMAGE_DIGEST"`,
		},
		{name: "Log in to GHCR", action: "docker/login-action@8aa5831fb8d48d8f76594c7ddde61ae58019f550 # v4.8.0", with: map[string]any{ //nolint:gosec // the password input is a GitHub Actions expression
			"registry": "ghcr.io", "username": "${{ github.actor }}", "password": "${{ github.token }}",
		}},
		{name: "Upload the scanned image", env: map[string]string{
			"IMAGE_NAME":       "${{ matrix.image }}",
			"IMAGE_REPOSITORY": releaseImagePrefix + "${{ matrix.image }}",
			"SCANNED_DIGEST":   "${{ steps.build.outputs.digest }}",
		}},
		{name: "Look up the release tag", id: "release", env: map[string]string{
			"IMAGE_REPOSITORY": releaseImagePrefix + "${{ matrix.image }}",
			"IMAGE_TAG":        "sha-${{ github.sha }}",
			"SCANNED_DIGEST":   "${{ steps.build.outputs.digest }}",
		}},
		{name: "Sign, verify and tag", env: map[string]string{
			"IMAGE_REPOSITORY": releaseImagePrefix + "${{ matrix.image }}",
			"IMAGE_TAG":        "sha-${{ github.sha }}",
			"IMAGE_DIGEST":     "${{ steps.release.outputs.digest }}",
			"TAG_ABSENT":       "${{ steps.release.outputs.absent }}",
		}},
	}
	require.Len(t, job.Steps, len(want))
	pins := regexp.MustCompile(`(?m)^[ \t]+uses: (([^ @]+@[0-9a-f]{40}) # v[0-9]+\.[0-9]+\.[0-9]+)$`).FindAllStringSubmatch(src, -1)
	for i, w := range want {
		step := job.Steps[i]
		assert.Equal(t, w.name, step.Name)
		assert.Equal(t, w.id, step.ID, w.name)
		assert.Empty(t, step.If, w.name)
		assert.Nil(t, step.ContinueOnError, w.name)
		assert.Equal(t, w.with, step.With, w.name)
		assert.Equal(t, w.env, step.Env, w.name)
		if w.action == "" {
			assert.Empty(t, step.Uses, w.name)
			assert.Equal(t, "bash", step.Shell, w.name)
			assert.NotEmpty(t, step.Run, w.name)
			if w.run != "" {
				assert.Equal(t, w.run, step.Run, w.name)
			}
			continue
		}
		assert.Empty(t, step.Run, w.name)
		require.NotEmpty(t, pins, "%s is not pinned to a commit with its version", w.name)
		assert.Equal(t, w.action, pins[0][1], w.name)
		assert.Equal(t, pins[0][2], step.Uses, w.name)
		pins = pins[1:]
	}
	assert.Empty(t, pins)
}

func TestReleaseImagesScanGate(t *testing.T) {
	t.Parallel()
	_, wf := loadReleaseImagesWorkflow(t)
	t.Run("a build that fails the scan is not published or signed", func(t *testing.T) {
		t.Parallel()
		build, _ := releaseImagesStepNamed(t, wf, "Build to the scan registry")
		scan, step := releaseImagesStepNamed(t, wf, "Scan")
		assert.Less(t, build, scan)
		for _, later := range []string{"Log in to GHCR", "Upload the scanned image", "Look up the release tag", "Sign, verify and tag"} {
			i, _ := releaseImagesStepNamed(t, wf, later)
			assert.Less(t, scan, i, later)
		}
		assert.Equal(t, `hack/image-scan.sh "$IMAGE_NAME" "localhost:5000/$IMAGE_NAME@$IMAGE_DIGEST"`, step.Run)
		// A failed scan stops the job only while no step runs regardless of it.
		for _, s := range wf.Jobs["publish"].Steps {
			assert.Empty(t, s.If, s.Name)
			assert.Nil(t, s.ContinueOnError, s.Name)
		}
	})
	t.Run("nothing is pushed to the public registry before the login", func(t *testing.T) {
		t.Parallel()
		_, build := releaseImagesStepNamed(t, wf, "Build to the scan registry")
		assert.True(t, strings.HasPrefix(fmt.Sprint(build.With["tags"]), "localhost:5000/"), "tags: %v", build.With["tags"])
		login, _ := releaseImagesStepNamed(t, wf, "Log in to GHCR")
		for _, s := range wf.Jobs["publish"].Steps[:login] {
			for key, value := range s.With {
				assert.NotContains(t, fmt.Sprint(value), "ghcr.io", "%s: with %s", s.Name, key)
			}
			for key, value := range s.Env {
				assert.NotContains(t, value, "ghcr.io", "%s: env %s", s.Name, key)
			}
			assert.NotContains(t, s.Run, "ghcr.io", s.Name)
		}
	})
}

// TestReleaseImagesPins runs the step that reads the image pins of install/versions.env.
func TestReleaseImagesPins(t *testing.T) {
	t.Parallel()
	_, wf := loadReleaseImagesWorkflow(t)
	_, step := releaseImagesStepNamed(t, wf, "Read the image pins")
	versions := readRepoFile(t, "install", "versions.env")
	pins := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	outputs := []struct{ output, key string }{
		{"registry", "REGISTRY_IMAGE"},
		{"buildkit", "BUILDKIT_IMAGE"},
		{"sbom", "SBOM_SCANNER_IMAGE"},
	}

	type pinCase struct {
		name     string
		versions string
		refused  string
	}
	cases := []pinCase{{name: "the pins of this repository", versions: versions}}
	for _, o := range outputs {
		line := regexp.MustCompile(`(?m)^` + o.key + `=.*\n`)
		require.Len(t, line.FindAllString(versions, -1), 1, "%s in install/versions.env", o.key)
		ref, digest, ok := strings.Cut(pins[o.key], "@")
		require.True(t, ok, "%s has no digest", o.key)
		repository, _, ok := strings.Cut(ref, ":")
		require.True(t, ok, "%s has no tag", o.key)
		for _, bad := range []struct{ name, lines string }{
			{"without a digest", o.key + "=" + ref + "\n"},
			{"without a tag", o.key + "=" + repository + "@" + digest + "\n"},
			{"with a short digest", o.key + "=" + pins[o.key][:len(pins[o.key])-1] + "\n"},
			{"followed by arguments", o.key + "=" + pins[o.key] + " --privileged\n"},
			{"set twice", o.key + "=" + pins[o.key] + "\n" + o.key + "=" + pins[o.key] + "\n"},
			{"missing", ""},
		} {
			cases = append(cases, pinCase{
				name:     o.key + " " + bad.name,
				versions: line.ReplaceAllLiteralString(versions, bad.lines),
				refused:  o.key,
			})
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "install", "versions.env"), tc.versions, 0o600)
			cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", step.Run) //nolint:gosec // repository workflow script
			cmd.Dir = dir
			cmd.Env = []string{"PATH=/usr/bin:/bin", "GITHUB_OUTPUT=" + filepath.Join(dir, "output")}
			out, err := cmd.CombinedOutput()
			if tc.refused != "" {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit, "%s", out)
				assert.Equal(t, 1, exit.ExitCode(), "%s", out)
				assert.Contains(t, string(out), tc.refused+" is not an image pinned as name:tag@sha256")
				return
			}
			require.NoError(t, err, "%s", out)
			var want strings.Builder
			for _, o := range outputs {
				want.WriteString(o.output + "=" + pins[o.key] + "\n")
			}
			got, err := os.ReadFile(filepath.Join(dir, "output")) //nolint:gosec // a file this test made
			require.NoError(t, err)
			assert.Equal(t, want.String(), string(got))
		})
	}
}

// writeReleaseImagesStubs puts a registry (docker), a Cosign and a scanner that are stubs into dir. Each
// records its call in the file calls: a NUL after every argument, and one more after the call.
func writeReleaseImagesStubs(t *testing.T, dir string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, "calls"), "", 0o600)
	// UPLOAD_READ and TAG_READ are what the registry names under a tag once it is written; before that,
	// REGISTRY_* is its answer about the release tag.
	writeFile(t, filepath.Join(dir, "docker"), `#!/bin/bash
{ printf '%s\0' docker "$@"; printf '\0'; } >>calls
if [ "$3" = create ]; then
  case "$5" in
  *:scanned-*) [ "$UPLOAD_CREATE" = 0 ] || exit 1; : >uploaded ;;
  *) [ "$TAG_CREATE" = 0 ] || exit 1; : >tagged ;;
  esac
  exit 0
fi
case "$4" in
*:scanned-*)
  [ -e uploaded ] && [ -n "$UPLOAD_READ" ] || exit 1
  printf '%s\n' "$UPLOAD_READ"
  ;;
*)
  if [ -e tagged ]; then
    [ -n "$TAG_READ" ] || exit 1
    printf '%s\n' "$TAG_READ"
    exit 0
  fi
  printf '%s' "$REGISTRY_STDOUT"
  printf '%s' "$REGISTRY_STDERR" >&2
  exit "$REGISTRY_STATUS"
  ;;
esac
`, 0o700)
	// Like Cosign, the stub takes an empty or absent commit to mean any commit.
	writeFile(t, filepath.Join(dir, "cosign"), `#!/bin/bash
{ printf '%s\0' cosign "$@"; printf '\0'; } >>calls
[ "$1" != "$COSIGN_FAIL" ] || exit 42
[ "$1" = verify ] || exit 0
commit=''
while [ "$#" -gt 0 ]; do
  [ "$1" != --certificate-github-workflow-sha ] || commit="$2"
  shift
done
[ -z "$commit" ] || [ "$commit" = "$SIGNED_COMMIT" ]
`, 0o700)
	writeFile(t, filepath.Join(dir, "hack", "image-scan.sh"), `#!/bin/bash
{ printf '%s\0' image-scan "$@"; printf '\0'; } >>calls
`, 0o700)
}

func releaseImagesCalls(t *testing.T, dir string) [][]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "calls")) //nolint:gosec // a file this test made
	require.NoError(t, err)
	var calls [][]string
	for call := range strings.SplitSeq(string(raw), "\x00\x00") {
		if call != "" {
			calls = append(calls, strings.Split(call, "\x00"))
		}
	}
	return calls
}

// runReleaseImagesSteps runs steps as the runner does: in order, each with the env that its expressions
// give, an earlier step's outputs included, until one fails.
func runReleaseImagesSteps(
	t *testing.T, dir string, steps []releaseImagesStep, values map[string]string, env []string,
) (string, error) {
	t.Helper()
	expression := regexp.MustCompile(`\$\{\{ ([^ }]+) \}\}`)
	var log strings.Builder
	for _, step := range steps {
		output := filepath.Join(dir, "output")
		writeFile(t, output, "", 0o600)
		cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", step.Run) //nolint:gosec // repository workflow script
		cmd.Dir = dir
		cmd.Env = append(slices.Clone(env), "GITHUB_OUTPUT="+output)
		for key, value := range step.Env {
			resolved := expression.ReplaceAllStringFunc(value, func(found string) string {
				name := expression.FindStringSubmatch(found)[1]
				known, ok := values[name]
				// An output that no step wrote is empty, as on the runner. Anything else must be known here.
				require.True(t, ok || strings.HasPrefix(name, "steps."), "%s: %s", step.Name, found)
				return known
			})
			require.NotContains(t, resolved, "${{", "%s: env %s", step.Name, key)
			cmd.Env = append(cmd.Env, key+"="+resolved)
		}
		out, err := cmd.CombinedOutput()
		log.Write(out)
		if err != nil {
			return log.String(), err
		}
		written, err := os.ReadFile(output) //nolint:gosec // a file this test made
		require.NoError(t, err)
		for line := range strings.Lines(string(written)) {
			key, value, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
			require.True(t, ok, "%s wrote %q", step.Name, line)
			values["steps."+step.ID+".outputs."+key] = value
		}
	}
	return log.String(), nil
}

// TestReleaseImagesPublish runs every step after the login against stubs. The scanned image is uploaded
// under a tag named after its content, then the registry is asked about the release tag, and that tag is
// written last: only when it is absent, and only for an image that this run built, signed and verified.
func TestReleaseImagesPublish(t *testing.T) {
	t.Parallel()
	_, wf := loadReleaseImagesWorkflow(t)
	login, _ := releaseImagesStepNamed(t, wf, "Log in to GHCR")
	steps := wf.Jobs["publish"].Steps[login+1:]
	require.NotEmpty(t, steps)

	const image = "mock-llm"
	const repository = releaseImagePrefix + image
	const commit = "0123456789012345678901234567890123456789"
	const otherCommit = "9876543210987654321098765432109876543210"
	const tag = repository + ":sha-" + commit
	scanned := "sha256:" + strings.Repeat("a1", 32)
	older := "sha256:" + strings.Repeat("b2", 32)
	upload := repository + ":scanned-" + strings.Repeat("a1", 32)
	notFound := "ERROR: " + tag + ": not found\n"
	unknown := "error: could not tell whether " + tag + " exists; the release tag is not written\n"
	unsigned := "error: " + tag + " names " + repository + "@" + older +
		", which this workflow did not sign for this commit. Look at that package version, delete it and run " +
		"the workflow again."

	inspect := func(ref string) []string {
		return []string{"docker", "buildx", "imagetools", "inspect", ref, "--format", "{{ println .Manifest.Digest }}"}
	}
	create := func(ref, source string) []string {
		return []string{"docker", "buildx", "imagetools", "create", "--tag", ref, source}
	}
	verify := func(digest string) []string {
		return []string{
			"cosign", "verify", "--certificate-identity", releaseIdentity, "--certificate-oidc-issuer", releaseIssuer,
			"--certificate-github-workflow-sha", commit, repository + "@" + digest,
		}
	}
	uploaded := [][]string{create(upload, "localhost:5000/"+image+"@"+scanned), inspect(upload)}
	asked := slices.Concat(uploaded, [][]string{inspect(tag)})
	signing := slices.Concat(asked, [][]string{{"cosign", "sign", "--yes", repository + "@" + scanned}})
	verified := slices.Concat(signing, [][]string{verify(scanned)})
	writing := slices.Concat(verified, [][]string{create(tag, repository+"@"+scanned)})
	tagged := slices.Concat(writing, [][]string{inspect(tag)})
	present := slices.Concat(asked, [][]string{verify(older)})

	answers := map[string]string{
		"REGISTRY_STDOUT": "", "REGISTRY_STDERR": notFound, "REGISTRY_STATUS": "1",
		"UPLOAD_CREATE": "0", "UPLOAD_READ": scanned, "TAG_CREATE": "0", "TAG_READ": scanned,
		"SIGNED_COMMIT": commit, "COSIGN_FAIL": "", "GITHUB_SHA": commit,
	}
	exists := map[string]string{"REGISTRY_STDOUT": older + "\n", "REGISTRY_STDERR": "", "REGISTRY_STATUS": "0"}
	existsAnd := func(key, value string) map[string]string {
		set := maps.Clone(exists)
		set[key] = value
		return set
	}
	unclear := func(name, stdout, stderr, status string) releaseImagesPublishCase {
		return releaseImagesPublishCase{
			name: name, set: map[string]string{"REGISTRY_STDOUT": stdout, "REGISTRY_STDERR": stderr, "REGISTRY_STATUS": status},
			wantExit: 1, wantCalls: asked, wantOutput: unknown,
		}
	}

	cases := []releaseImagesPublishCase{
		{name: "an absent tag is written last", wantCalls: tagged, wantRef: scanned},
		{
			name:      "an unknown manifest is an absent tag",
			set:       map[string]string{"REGISTRY_STDERR": "ERROR: " + tag + ": MANIFEST UNKNOWN\n"},
			wantCalls: tagged, wantRef: scanned,
		},
		{
			name:      "an unknown name is an absent tag",
			set:       map[string]string{"REGISTRY_STDERR": "error: " + tag + ": Name Unknown\n"},
			wantCalls: tagged, wantRef: scanned,
		},
		{
			name: "an existing tag that this workflow signed for this commit passes", set: exists,
			wantCalls: present, wantRef: older, wantOutput: tag + " already names " + older + "; it is not moved\n",
		},
		{
			name: "an existing tag signed for another commit fails", set: existsAnd("SIGNED_COMMIT", otherCommit),
			wantExit: 1, wantCalls: present, wantOutput: unsigned,
		},
		{
			name: "an existing tag that does not verify fails", set: existsAnd("COSIGN_FAIL", "verify"),
			wantExit: 1, wantCalls: present, wantOutput: unsigned,
		},
		unclear("a registry that times out", "",
			`ERROR: failed to do request: Head "https://ghcr.io/v2/x/manifests/y": net/http: TLS handshake timeout`+"\n", "1"),
		unclear("a refused token", "", "ERROR: failed to authorize: failed to fetch anonymous token: unexpected status "+
			"from GET request to https://ghcr.io/token?scope=repository%3Ax%3Apull&service=ghcr.io: 403 Forbidden\n", "1"),
		unclear("a denied read", "",
			"ERROR: unexpected status from HEAD request to https://ghcr.io/v2/x/manifests/y: 403 Forbidden\ndenied: denied\n", "1"),
		unclear("something else not found", "",
			`ERROR: error getting credentials: exec: "docker-credential-x": executable file not found in $PATH`+"\n", "1"),
		unclear("another reference not found", "", "ERROR: "+tag+"-debug: not found\n", "1"),
		unclear("an answer that is not a digest", "Name:      "+tag+"\nDigest:    "+older+"\n", "", "0"),
		unclear("an empty answer", "", "", "0"),
		unclear("a failed read that printed a digest", older+"\n", "", "1"),
		{
			name: "a signing failure writes no release tag", set: map[string]string{"COSIGN_FAIL": "sign"},
			wantExit: 42, wantCalls: signing,
		},
		{
			name: "a signature that does not verify writes no release tag", set: map[string]string{"COSIGN_FAIL": "verify"},
			wantExit: 42, wantCalls: verified,
		},
		{
			name: "a signature for another commit writes no release tag", set: map[string]string{"SIGNED_COMMIT": otherCommit},
			wantExit: 1, wantCalls: verified,
		},
		{
			name: "the upload fails", set: map[string]string{"UPLOAD_CREATE": "1"},
			wantExit: 1, wantCalls: uploaded[:1],
		},
		{
			name: "the upload reads back as another digest", set: map[string]string{"UPLOAD_READ": older},
			wantExit: 1, wantCalls: uploaded,
			wantOutput: "error: the registry holds " + older + " under " + upload + ", not the scanned " + scanned +
				"; it is not signed\n",
		},
		{
			name: "the upload cannot be read back", set: map[string]string{"UPLOAD_READ": ""},
			wantExit: 1, wantCalls: uploaded, wantOutput: "error: the registry holds no readable digest under " + upload,
		},
		{
			name: "the release tag cannot be written", set: map[string]string{"TAG_CREATE": "1"},
			wantExit: 1, wantCalls: writing,
		},
		{
			name: "the release tag reads back as another digest", set: map[string]string{"TAG_READ": older},
			wantExit: 1, wantCalls: tagged,
			wantOutput: "error: the registry holds " + older + " under " + tag + ", not the signed " + scanned + "\n",
		},
		{
			name: "the release tag cannot be read back", set: map[string]string{"TAG_READ": ""},
			wantExit: 1, wantCalls: tagged, wantOutput: "error: the registry holds no readable digest under " + tag,
		},
		{name: "no scanned digest", scanned: new(""), wantExit: 1},
		{name: "short scanned digest", scanned: new(scanned[:len(scanned)-1]), wantExit: 1},
		{name: "uppercase scanned digest", scanned: new("sha256:" + strings.Repeat("B", 64)), wantExit: 1},
		{name: "scanned digest with arguments", scanned: new(scanned + " --insecure"), wantExit: 1},
		{
			name: "an empty commit is never verified against", set: map[string]string{"GITHUB_SHA": ""},
			wantExit: 1, wantCalls: asked,
		},
		{
			name: "a short commit is never verified against", set: map[string]string{"GITHUB_SHA": commit[:39]},
			wantExit: 1, wantCalls: asked,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeReleaseImagesStubs(t, dir)
			const existing = "Existing summary\n"
			writeFile(t, filepath.Join(dir, "summary"), existing, 0o600)

			set := maps.Clone(answers)
			maps.Copy(set, tc.set)
			env := []string{"PATH=" + dir + ":/usr/bin:/bin", "TMPDIR=" + dir, "GITHUB_STEP_SUMMARY=summary"}
			for key, value := range set {
				env = append(env, key+"="+value)
			}
			digest := scanned
			if tc.scanned != nil {
				digest = *tc.scanned
			}
			out, err := runReleaseImagesSteps(t, dir, steps, map[string]string{
				"matrix.image": image, "github.sha": commit, "steps.build.outputs.digest": digest,
			}, env)
			if tc.wantExit == 0 {
				require.NoError(t, err, "%s", out)
			} else {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit, "%s", out)
				assert.Equal(t, tc.wantExit, exit.ExitCode(), "%s", out)
			}
			assert.Contains(t, out, tc.wantOutput)
			assert.Equal(t, tc.wantCalls, releaseImagesCalls(t, dir), "%s", out)

			wantSummary := existing
			if tc.wantRef != "" {
				wantSummary += "Verified image: " + repository + "@" + tc.wantRef + "\n"
			}
			summary, err := os.ReadFile(filepath.Join(dir, "summary")) //nolint:gosec // a file this test made
			require.NoError(t, err)
			assert.Equal(t, wantSummary, string(summary))
		})
	}
}

type releaseImagesPublishCase struct {
	name string
	// scanned is the build step's digest where it is not the usual one.
	scanned *string
	// set replaces answers of the stubs, and GITHUB_SHA.
	set        map[string]string
	wantExit   int
	wantCalls  [][]string
	wantOutput string
	// wantRef is the digest that the summary names; empty for no summary line.
	wantRef string
}

func TestReleaseImagesGuard(t *testing.T) {
	t.Parallel()
	_, wf := loadReleaseImagesWorkflow(t)
	steps := wf.Jobs["publish"].Steps
	require.NotEmpty(t, steps)
	script := steps[0].Run
	require.NotEmpty(t, script)

	const repo = "HMetcalfeW/drydock"
	const main = "refs/heads/main"
	cases := []struct {
		name       string
		repository string
		ref        string
		allowed    bool
	}{
		{name: "exact repository and branch", repository: repo, ref: main, allowed: true},
		{name: "branch case", repository: repo, ref: "refs/heads/Main"},
		{name: "repository case", repository: "hmetcalfew/drydock", ref: main},
		{name: "other repository", repository: "HMetcalfeW/other", ref: main},
		{name: "other branch", repository: repo, ref: "refs/heads/feature"},
		{name: "tag named main", repository: repo, ref: "refs/tags/main"},
		{name: "empty repository", ref: main},
		{name: "empty ref", repository: repo},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", script) //nolint:gosec // repository workflow script
			cmd.Env = []string{"GITHUB_REPOSITORY=" + tc.repository, "GITHUB_REF=" + tc.ref}
			out, err := cmd.CombinedOutput()
			if tc.allowed {
				require.NoError(t, err, "%s", out)
				return
			}
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, "%s", out)
			assert.Equal(t, 1, exit.ExitCode(), "%s", out)
		})
	}
}

// TestReleaseImagesSigning runs the last step: each image is signed under its own repository, and an input
// that is not what the steps before give is refused before anything is called.
func TestReleaseImagesSigning(t *testing.T) {
	t.Parallel()
	_, wf := loadReleaseImagesWorkflow(t)
	steps := wf.Jobs["publish"].Steps
	require.NotEmpty(t, steps)
	script := steps[len(steps)-1].Run
	require.NotEmpty(t, script)
	valid := "sha256:" + strings.Repeat("a1", 32)
	const commit = "0123456789012345678901234567890123456789"
	cases := []struct {
		name    string
		image   string
		digest  *string
		absent  *string
		refused bool
	}{
		{name: "mock", image: "mock-llm", digest: &valid, absent: new("true")},
		{name: "filter", image: "orchestration-filter", digest: &valid, absent: new("true")},
		{name: "store", image: "snapshot-store", digest: &valid, absent: new("true")},
		{name: "absent digest", image: "mock-llm", absent: new("true"), refused: true},
		{name: "empty digest", image: "mock-llm", digest: new(""), absent: new("true"), refused: true},
		{name: "short digest", image: "mock-llm", digest: new(valid[:len(valid)-1]), absent: new("true"), refused: true},
		{name: "long digest", image: "mock-llm", digest: new(valid + "1"), absent: new("true"), refused: true},
		{
			name: "uppercase digest", image: "mock-llm", digest: new("sha256:" + strings.Repeat("B", 64)),
			absent: new("true"), refused: true,
		},
		{
			name: "digest with arguments", image: "mock-llm", digest: new(valid + " --insecure-ignore-tlog"),
			absent: new("true"), refused: true,
		},
		{name: "no word on the tag", image: "mock-llm", digest: &valid, refused: true},
		{name: "empty word on the tag", image: "mock-llm", digest: &valid, absent: new(""), refused: true},
		{name: "another word on the tag", image: "mock-llm", digest: &valid, absent: new("yes"), refused: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeReleaseImagesStubs(t, dir)
			writeFile(t, filepath.Join(dir, "summary"), "", 0o600)

			repository := releaseImagePrefix + tc.image
			tag := repository + ":sha-" + commit
			cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", script) //nolint:gosec // repository workflow script
			cmd.Dir = dir
			cmd.Env = []string{
				"PATH=" + dir, "IMAGE_REPOSITORY=" + repository, "IMAGE_TAG=sha-" + commit, "GITHUB_SHA=" + commit,
				"GITHUB_STEP_SUMMARY=summary", "SIGNED_COMMIT=" + commit, "COSIGN_FAIL=",
				"TAG_CREATE=0", "TAG_READ=" + valid,
			}
			if tc.digest != nil {
				cmd.Env = append(cmd.Env, "IMAGE_DIGEST="+*tc.digest)
			}
			if tc.absent != nil {
				cmd.Env = append(cmd.Env, "TAG_ABSENT="+*tc.absent)
			}
			out, err := cmd.CombinedOutput()

			var wantCalls [][]string
			var wantSummary string
			if tc.refused {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit, "%s", out)
				assert.Equal(t, 1, exit.ExitCode(), "%s", out)
			} else {
				require.NoError(t, err, "%s", out)
				ref := repository + "@" + valid
				wantCalls = [][]string{
					{"cosign", "sign", "--yes", ref},
					{
						"cosign", "verify", "--certificate-identity", releaseIdentity, "--certificate-oidc-issuer", releaseIssuer,
						"--certificate-github-workflow-sha", commit, ref,
					},
					{"docker", "buildx", "imagetools", "create", "--tag", tag, ref},
					{"docker", "buildx", "imagetools", "inspect", tag, "--format", "{{ println .Manifest.Digest }}"},
				}
				wantSummary = "Verified image: " + ref + "\n"
			}
			assert.Equal(t, wantCalls, releaseImagesCalls(t, dir), "%s", out)
			summary, err := os.ReadFile(filepath.Join(dir, "summary")) //nolint:gosec // a file this test made
			require.NoError(t, err)
			assert.Equal(t, wantSummary, string(summary))
		})
	}
}
