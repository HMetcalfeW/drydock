package hack_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bucketInitChart is the part of Substrate's chart that holds its one-time bucket Job. Beside the Job are
// documents that must not count: another kind with the same name, another image and a selector that names the Job.
const bucketInitChart = `apiVersion: v1
kind: ServiceAccount
metadata:
  name: rustfs-bucket-init
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: rustfs
spec:
  template:
    spec:
      containers:
      - name: rustfs
        image: {{ .Values.images.rustfs }}
---
apiVersion: batch/v1
kind: Job
metadata:
  name: rustfs-bucket-init
  namespace: {{ .Release.Namespace }}
spec:
  backoffLimit: 10
  template:
    spec:
      restartPolicy: OnFailure
      containers:
      - name: create-bucket
        image: {{ .Values.images.awsCli }}
        command:
        - /bin/sh
        - -c
        - |
          aws s3api create-bucket --bucket ate-snapshots
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: rustfs
spec:
  ingress:
  - from:
    - podSelector:
        matchLabels:
          batch.kubernetes.io/job-name: rustfs-bucket-init
`

const (
	bucketJobGet    = "kubectl\t-n\tate-system\tget\tjob\trustfs-bucket-init\t--ignore-not-found\t-o\tjsonpath={.spec.template.spec.containers[*].image}"
	bucketJobDelete = "kubectl\t-n\tate-system\tdelete\tjob\trustfs-bucket-init\t--timeout=2m"
	bucketReplaced  = "replacing the Job ate-system/rustfs-bucket-init"
	oldAWSCLI       = "amazon/aws-cli:2.38.5@sha256:c8156a0e74e13929a42d7e60f0d4e14e7d28d980cd21822505d4bff80e5460c1"
)

// bucketJobFixture is installKagentFixture with chart as a template of the Substrate chart that helm serves.
func bucketJobFixture(t *testing.T, chart string) *fixture {
	t.Helper()
	f := installKagentFixture(t, true)
	writeFile(t, filepath.Join(f.rec, "platform-charts", "substrate", "templates", "rustfs.yaml"), chart, 0o600)
	return f
}

// pinnedAWSCLI is the image that the tracked Substrate values give the Job.
func pinnedAWSCLI(t *testing.T) string {
	t.Helper()
	image := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))["AWSCLI_IMAGE"]
	require.NotEmpty(t, image)
	require.NotEqual(t, oldAWSCLI, image)
	return image
}

// deletions returns every kubectl call that deletes something.
func deletions(t *testing.T, f *fixture) []string {
	t.Helper()
	return slices.DeleteFunc(f.callsTo(t, "kubectl"), func(c string) bool { return !strings.Contains(c, "\tdelete\t") })
}

func TestInstallKagentBucketJob(t *testing.T) {
	t.Parallel()
	pinned := pinnedAWSCLI(t)
	for _, platform := range installKagentPlatforms() {
		for _, tc := range []struct {
			name     string
			live     string // the image of the cluster's Job; empty means no Job, or no namespace ate-system
			replaced bool
		}{
			{name: "a Job with another image is deleted after the base policy and before the install", live: oldAWSCLI, replaced: true},
			{name: "a Job with the chart's image is left", live: pinned},
			{name: "no Job, as on a fresh cluster without the namespace, deletes nothing"},
		} {
			t.Run(platform.name+": "+tc.name, func(t *testing.T) {
				t.Parallel()
				f := bucketJobFixture(t, bucketInitChart)
				res := f.run(t, "install-kagent.sh", nil, append(platform.env(t, f), "STUB_JOB_IMAGE="+tc.live)...)
				require.Equal(t, 0, res.code, res.stderr)

				calls := f.calls(t)
				_, apply, install := installSteps(t, f)
				get := slices.Index(calls, bucketJobGet)
				require.GreaterOrEqual(t, apply, 0, calls)
				assert.Greater(t, get, apply, "the Job is read after the base policy")
				assert.Greater(t, install, get, "kagent is installed after the Job is read")
				if !tc.replaced {
					assert.Empty(t, deletions(t, f))
					assert.NotContains(t, res.stderr, bucketReplaced)
					assert.NotContains(t, res.stderr, "error")
					return
				}
				assert.Equal(t, []string{bucketJobDelete}, deletions(t, f), "that Job, once, and nothing else")
				del := slices.Index(calls, bucketJobDelete)
				assert.Greater(t, del, get)
				assert.Greater(t, install, del, "the Job is deleted before the install")
				assert.Equal(t, 1, strings.Count(res.stderr, bucketReplaced), res.stderr)
				assert.Contains(t, res.stderr, "its image is "+oldAWSCLI+", the chart's is "+pinned+", and a Job's template cannot be changed")
			})
		}
	}
}

// A cluster that cannot be read or changed stops the script before kagent is installed.
func TestInstallKagentBucketJobFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		env         []string
		wantStderr  string
		wantDeletes []string
	}{
		{name: "a read that fails is not taken for no Job", env: []string{"STUB_JOB_GET_RC=1"},
			wantStderr: "could not read the Job ate-system/rustfs-bucket-init; kagent was not installed"},
		{name: "a read that fails after it printed an image deletes nothing", env: []string{"STUB_JOB_IMAGE=" + oldAWSCLI, "STUB_JOB_GET_RC=1"},
			wantStderr: "could not read the Job ate-system/rustfs-bucket-init; kagent was not installed"},
		{name: "a delete that fails", env: []string{"STUB_JOB_IMAGE=" + oldAWSCLI, "STUB_JOB_DELETE_FAIL=1"},
			wantStderr:  "could not delete the Job ate-system/rustfs-bucket-init; kagent was not installed",
			wantDeletes: []string{bucketJobDelete}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := bucketJobFixture(t, bucketInitChart)
			res := f.run(t, "install-kagent.sh", nil, tc.env...)

			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
			assert.Contains(t, res.stderr, "run make install again")
			assert.ElementsMatch(t, tc.wantDeletes, deletions(t, f))
			_, _, install := installSteps(t, f)
			assert.Equal(t, -1, install, "kagent was installed")
			assert.Len(t, f.callsTo(t, "kagent"), 1, "only the dry run")
		})
	}
}

// The chart as rendered with the dry run's values says which Job and which image, not versions.env.
func TestInstallKagentBucketJobFollowsTheRenderedChart(t *testing.T) {
	t.Parallel()
	pinned := pinnedAWSCLI(t)
	const mirrored = "registry.example.com/aws-cli:2.44.2@sha256:" + digestA
	hashed := strings.Replace(bucketInitChart, "name: rustfs-bucket-init\n  namespace:", "name: rustfs-bucket-init-5f6a7b8c9d\n  namespace:", 1)
	quoted := strings.NewReplacer(
		"kind: Job\nmetadata:\n  name: rustfs-bucket-init", "kind: Job\nmetadata:\n  name: \"rustfs-bucket-init\"",
		"image: {{ .Values.images.awsCli }}", "image: '{{ .Values.images.awsCli }}'",
	).Replace(bucketInitChart)
	noJob, _, found := strings.Cut(bucketInitChart, "---\napiVersion: batch/v1")
	require.True(t, found)
	require.NotEqual(t, bucketInitChart, hashed)
	require.NotEqual(t, bucketInitChart, quoted)

	tests := []struct {
		name     string
		chart    string
		awsCLI   string // replaces the pinned image in the tracked values
		live     string
		wantRead bool
		replaced bool
	}{
		{name: "a chart that names the Job by a hash deletes nothing", chart: hashed, live: oldAWSCLI},
		{name: "a chart without the Job deletes nothing", chart: noJob, live: oldAWSCLI},
		{name: "a quoted name and image are read", chart: quoted, live: pinned, wantRead: true},
		{name: "a quoted name with another image is replaced", chart: quoted, live: oldAWSCLI, wantRead: true, replaced: true},
		{name: "the values' own image is left", chart: bucketInitChart, awsCLI: mirrored, live: mirrored, wantRead: true},
		{name: "the pinned image is replaced when the values name another", chart: bucketInitChart, awsCLI: mirrored, live: pinned, wantRead: true, replaced: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := bucketJobFixture(t, tc.chart)
			if tc.awsCLI != "" {
				values := filepath.Join("install", "values", "substrate.yaml")
				body := readFileString(t, filepath.Join(f.root, values))
				require.Contains(t, body, pinned)
				f.write(t, values, strings.Replace(body, pinned, tc.awsCLI, 1))
			}
			res := f.run(t, "install-kagent.sh", nil, "STUB_JOB_IMAGE="+tc.live)
			require.Equal(t, 0, res.code, res.stderr)

			assert.Equal(t, tc.wantRead, slices.Contains(f.calls(t), bucketJobGet), f.callsTo(t, "kubectl"))
			_, _, install := installSteps(t, f)
			assert.GreaterOrEqual(t, install, 0, "kagent is installed")
			if !tc.replaced {
				assert.Empty(t, deletions(t, f))
				assert.NotContains(t, res.stderr, bucketReplaced)
				return
			}
			assert.Equal(t, []string{bucketJobDelete}, deletions(t, f))
			assert.Contains(t, res.stderr, bucketReplaced)
		})
	}
}

// Nothing reads or deletes the Job of a cluster when a check before it stops the script.
func TestInstallKagentBucketJobKeptOnEarlierFailure(t *testing.T) {
	t.Parallel()
	pinned := pinnedAWSCLI(t)
	tests := []struct {
		name       string
		env        []string
		byTag      bool
		wantStderr string
	}{
		{name: "the auth guard", env: []string{"KAGENT_DRYRUN_YAML=config:\n  server:\n    auth:\n      mode: insecure\n"},
			wantStderr: "auth configuration failed validation"},
		{name: "an image by tag", byTag: true, wantStderr: "these images have no digest"},
		{name: "the base policy apply", env: []string{"KUBECTL_APPLY_FAIL=1"}, wantStderr: "could not apply the controller's base NetworkPolicy"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := bucketJobFixture(t, bucketInitChart)
			if tc.byTag {
				values := filepath.Join("install", "values", "substrate.yaml")
				body := readFileString(t, filepath.Join(f.root, values))
				require.Contains(t, body, pinned)
				f.write(t, values, strings.Replace(body, pinned, "amazon/aws-cli:2.44.2", 1))
			}
			res := f.run(t, "install-kagent.sh", nil, append(tc.env, "STUB_JOB_IMAGE="+oldAWSCLI)...)

			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
			assert.NotContains(t, f.calls(t), bucketJobGet)
			assert.Empty(t, deletions(t, f))
		})
	}
}
