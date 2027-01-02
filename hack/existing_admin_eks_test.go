package hack_test

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// A trust file with an eks object (hack/existing-admin.sh): the projected kubeconfig holds no credential, only the
// one exec entry that drydock builds from the trust's values, and the first request to the cluster asks who the
// sign-in is. These tests run hack/cluster-check.sh against a stub aws in the fixture's AWS_DIRS and a stub
// kubectl, in a fixture home.

const (
	eksCluster  = "drydock-test"
	eksRegion   = "us-east-1"
	eksProfile  = "drydock-eks"
	eksRoleName = "drydock-admin"
	eksRoleARN  = "arn:aws:iam::" + wsAccount + ":role/" + eksRoleName
	eksServer   = "https://0123456789ABCDEF0123456789ABCDEF.gr7.us-east-1.eks.amazonaws.com"
	// eksServerProjected is eksServer as every projected kubeconfig writes a server: lower case, with its port.
	eksServerProjected = "https://0123456789abcdef0123456789abcdef.gr7.us-east-1.eks.amazonaws.com:443"
	eksCAPEM           = "-----BEGIN CERTIFICATE-----\nEKS-TEST-CA\n-----END CERTIFICATE-----\n"
	eksTokenMarker     = "k8s-aws-v1.canary-eks-token-7f3" //nolint:gosec // a synthetic marker, not a token
	eksWhoamiCall      = "kubectl\tauth\twhoami\t-o\tjson"
)

var eksUser = wsSessionARN(wsAccount, eksRoleName, "EKSGetTokenAuth")

// eksKubectlStub notes where the projected kubeconfig is, its mode and, call by call, the files beside it, and answers
// `auth whoami` from STUB_WHOAMI*. Every other call is clusterCheckKubectlStub's.
const eksKubectlStub = `if [ -n "${KUBECONFIG-}" ] && [ -f "$KUBECONFIG" ]; then
  printf '%s' "$KUBECONFIG" > "$REC/kubeconfig-path"
  /bin/ls -ln "$KUBECONFIG" > "$REC/kubeconfig-mode"
  {
    printf '%s:' "$*"
    for entry in "${KUBECONFIG%/*}"/*; do printf ' %s' "${entry##*/}"; done
    echo
  } >> "$REC/kube-dir"
fi
if [ "$*" = "auth whoami -o json" ]; then
  [ -z "${STUB_WHOAMI_STDERR-}" ] || printf '%s\n' "$STUB_WHOAMI_STDERR" >&2
  [ -z "${STUB_WHOAMI-}" ] || printf '%s\n' "$STUB_WHOAMI"
  exit "${STUB_WHOAMI_RC:-0}"
fi
` + clusterCheckKubectlStub

func eksFixture(t *testing.T) *fixture {
	t.Helper()
	f := clusterCheckFixture(t)
	f.trusted(t, "kubectl", eksKubectlStub)
	f.awsStub(t)
	require.NoError(t, os.MkdirAll(filepath.Join(f.rec, "tmp"), 0o700))
	return f
}

func eksWhoami(t *testing.T, username string) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"apiVersion": "authentication.k8s.io/v1",
		"kind":       "SelfSubjectReview",
		"status":     map[string]any{"userInfo": map[string]any{"username": username, "groups": []string{"system:authenticated"}}},
	})
	require.NoError(t, err)
	return string(data)
}

// eksTrust is a persistent trust document for an EKS cluster.
func eksTrust() map[string]any {
	return map[string]any{
		"api_server":    eksServer,
		"api_ca_sha256": sha256Hex([]byte(eksCAPEM)),
		"eks": map[string]any{
			"cluster_name":               eksCluster,
			"region":                     eksRegion,
			"role_arn":                   eksRoleARN,
			"aws_profile":                eksProfile,
			"certificate_authority_data": b64String(eksCAPEM),
		},
	}
}

// enroll writes doc as the persistent trust file of the fixture user.
func enroll(t *testing.T, f *fixture, doc map[string]any) {
	t.Helper()
	data, err := json.Marshal(doc)
	require.NoError(t, err)
	dir := filepath.Join(f.home, ".config", "drydock")
	writeFile(t, filepath.Join(dir, "cluster-trust.json"), string(data)+"\n", 0o600)
	require.NoError(t, os.Chmod(dir, 0o700)) //nolint:gosec // a private test directory
}

// eksExistingEnv enrolls doc and returns the environment of an existing-cluster run with a good sign-in.
func eksExistingEnv(t *testing.T, f *fixture, doc map[string]any) []string {
	t.Helper()
	enroll(t, f, doc)
	return []string{
		"DRYDOCK_PLATFORM=existing",
		"TMPDIR=" + filepath.Join(f.rec, "tmp"),
		"STUB_WHOAMI=" + eksWhoami(t, eksUser),
	}
}

// eksDisposableEnv writes doc as a disposable trust file, with cluster_uid, and returns the environment of a
// disposable run with a good sign-in and marker.
func eksDisposableEnv(t *testing.T, f *fixture, doc map[string]any) []string {
	t.Helper()
	doc["cluster_uid"] = testDisposableUID
	data, err := json.Marshal(doc)
	require.NoError(t, err)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path := filepath.Join(dir, "disposable-trust.json")
	writeFile(t, path, string(data), 0o600)
	return []string{
		"DRYDOCK_PLATFORM=disposable",
		"DRYDOCK_DISPOSABLE_TRUST_FILE=" + path,
		"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + sha256Hex(data),
		"TMPDIR=" + filepath.Join(f.rec, "tmp"),
		"STUB_WHOAMI=" + eksWhoami(t, eksUser),
		"STUB_DISPOSABLE_CM=" + disposableMarkerJSON(testDisposableUID, eksServer),
	}
}

func kubectlCalls(t *testing.T, f *fixture) []string {
	t.Helper()
	var out []string
	for _, call := range f.calls(t) {
		if strings.HasPrefix(call, "kubectl\t") {
			out = append(out, call)
		}
	}
	return out
}

// projections are the copies the kubectl stub's calls took of the kubeconfig they ran with.
func projections(t *testing.T, f *fixture) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(f.rec, "kubeconfig-kubectl-*"))
	require.NoError(t, err)
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		data, err := os.ReadFile(p) //nolint:gosec // the fixture's own file
		require.NoError(t, err)
		out = append(out, string(data))
	}
	return out
}

// requireNoProjection asserts that no kubeconfig is left anywhere under the run's TMPDIR.
func requireNoProjection(t *testing.T, f *fixture) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(filepath.Join(f.rec, "tmp"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		assert.False(t, !d.IsDir() && filepath.Base(path) == "config" && filepath.Base(filepath.Dir(path)) == "kube",
			"a projected kubeconfig is left at %s", path)
		return nil
	}))
}

func resolvedAWS(t *testing.T, f *fixture) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(f.awsDir())
	require.NoError(t, err)
	return filepath.Join(dir, "aws")
}

// expectedEKSKubeconfig is the whole projected file for a run of f whose private home is scratch.
func expectedEKSKubeconfig(t *testing.T, f *fixture, scratch string) string {
	t.Helper()
	aws := resolvedAWS(t, f)
	return `apiVersion: v1
kind: Config
clusters:
- name: drydock
  cluster:
    server: ` + eksServerProjected + `
    certificate-authority-data: ` + b64String(eksCAPEM) + `
users:
- name: drydock
  user:
    exec:
      apiVersion: "client.authentication.k8s.io/v1beta1"
      interactiveMode: "Never"
      command: "` + aws + `"
      args: ["eks", "get-token", "--cluster-name", "` + eksCluster + `", "--region", "` + eksRegion + `", "--role-arn", "` + eksRoleARN + `", "--profile", "` + eksProfile + `", "--output", "json"]
      env:
      - {name: "HOME", value: "` + f.home + `"}
      - {name: "PATH", value: "` + filepath.Dir(aws) + ":" + f.stubs + ":" + f.sys + `"}
      - {name: "AWS_SHARED_CREDENTIALS_FILE", value: "/dev/null"}
      - {name: "AWS_PAGER", value: ""}
      - {name: "AWS_CLI_AUTO_PROMPT", value: "off"}
      - {name: "AWS_CLI_HISTORY_FILE", value: "` + scratch + `"}
contexts:
- name: drydock
  context:
    cluster: drydock
    user: drydock
current-context: drydock
`
}

// eksRefused runs with env and asserts the refusal: the exit status, the message, no request to the cluster beyond
// kubectl's want calls, and no kubeconfig left.
func eksRefused(t *testing.T, f *fixture, env []string, code int, message string, want ...string) result {
	t.Helper()
	res := f.run(t, "cluster-check.sh", nil, env...)
	require.Equal(t, code, res.code, res.stdout+res.stderr)
	assert.Contains(t, res.stderr, message)
	assert.Equal(t, want, kubectlCalls(t, f))
	requireNoProjection(t, f)
	assert.Empty(t, res.stdout)
	return res
}

func TestExistingAdminEKS(t *testing.T) {
	t.Parallel()

	t.Run("existing: the projected kubeconfig holds only the exec entry", func(t *testing.T) {
		t.Parallel()
		f := eksFixture(t)
		res := f.run(t, "cluster-check.sh", nil, eksExistingEnv(t, f, eksTrust())...)
		require.Equal(t, 0, res.code, res.stdout+res.stderr)
		assert.Contains(t, res.stdout, "platform: existing")
		assert.Contains(t, res.stdout, "server: "+eksServerProjected)

		path, err := os.ReadFile(filepath.Join(f.rec, "kubeconfig-path"))
		require.NoError(t, err)
		scratch := filepath.Dir(filepath.Dir(string(path)))
		got := projections(t, f)
		require.NotEmpty(t, got)
		for _, projected := range got {
			assert.Equal(t, expectedEKSKubeconfig(t, f, scratch), projected)
			for _, forbidden := range []string{"token:", "tokenFile", "client-key-data", "client-certificate-data", "auth-provider"} {
				assert.NotContains(t, projected, forbidden)
			}
		}
		var doc struct {
			Users []struct {
				User struct {
					Exec struct {
						Command string   `json:"command"`
						Args    []string `json:"args"`
						Env     []struct {
							Name  string `json:"name"`
							Value string `json:"value"`
						} `json:"env"`
					} `json:"exec"`
				} `json:"user"`
			} `json:"users"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(got[0]), &doc))
		require.Len(t, doc.Users, 1)
		assert.Equal(t, resolvedAWS(t, f), doc.Users[0].User.Exec.Command)
		assert.Len(t, doc.Users[0].User.Exec.Args, 12)
		assert.Len(t, doc.Users[0].User.Exec.Env, 6)

		mode, err := os.ReadFile(filepath.Join(f.rec, "kubeconfig-mode"))
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(string(mode), "-rw-------"), string(mode))

		calls := kubectlCalls(t, f)
		require.Greater(t, len(calls), 1)
		assert.Equal(t, eksWhoamiCall, calls[0], "the identity is asked before any other request")
		assert.Equal(t, "kubectl\t-n\tkube-system\tget\tconfigmap\tdrydock-e2e-disposable\t--ignore-not-found\t-o\tname", calls[1])
	})

	t.Run("disposable: a correct marker succeeds", func(t *testing.T) {
		t.Parallel()
		f := eksFixture(t)
		res := f.run(t, "cluster-check.sh", nil, eksDisposableEnv(t, f, eksTrust())...)
		require.Equal(t, 0, res.code, res.stdout+res.stderr)
		assert.Contains(t, res.stdout, "platform: disposable")
		calls := kubectlCalls(t, f)
		require.Greater(t, len(calls), 1)
		assert.Equal(t, eksWhoamiCall, calls[0])
		assert.Equal(t, "kubectl\t-n\tkube-system\tget\tconfigmap\tdrydock-e2e-disposable\t-o\tjson", calls[1])
	})

	t.Run("the answer to the identity check is removed and the run goes on", func(t *testing.T) {
		t.Parallel()
		for mode, env := range map[string]func(*testing.T, *fixture, map[string]any) []string{
			"existing": eksExistingEnv, "disposable": eksDisposableEnv,
		} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				f := eksFixture(t)
				res := f.run(t, "cluster-check.sh", nil, env(t, f, eksTrust())...)
				require.Equal(t, 0, res.code, res.stdout+res.stderr)
				data, err := os.ReadFile(filepath.Join(f.rec, "kube-dir"))
				require.NoError(t, err)
				seen := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
				require.Greater(t, len(seen), 2)
				assert.Equal(t, "auth whoami -o json: config meta.json whoami.err whoami.json", seen[0])
				for _, call := range seen[1:] {
					assert.NotContains(t, call, "whoami.")
				}
				assert.Contains(t, seen[len(seen)-1], "get nodes -l ate.dev/sandboxClass")
				assert.Contains(t, res.stdout, "\nworker nodes: ")
			})
		}
	})

	t.Run("no token is asked for, logged or kept", func(t *testing.T) {
		t.Parallel()
		f := eksFixture(t)
		f.awsAnswers(t, `{"kind":"ExecCredential","apiVersion":"client.authentication.k8s.io/v1beta1","status":{"token":"`+eksTokenMarker+`"}}`)
		res := f.run(t, "cluster-check.sh", nil, eksExistingEnv(t, f, eksTrust())...)
		require.Equal(t, 0, res.code, res.stdout+res.stderr)
		assert.NotContains(t, res.stdout+res.stderr, eksTokenMarker)
		for _, call := range f.calls(t) {
			assert.NotContains(t, call, eksTokenMarker)
			assert.False(t, strings.HasPrefix(call, "aws\t"), "the script ran aws itself: %s", call)
		}
		require.NoError(t, filepath.WalkDir(f.rec, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || path == filepath.Join(f.kr, "aws-response") {
				return err
			}
			data, err := os.ReadFile(path) //nolint:gosec // the fixture's own file
			if err == nil {
				assert.NotContains(t, string(data), eksTokenMarker, path)
			}
			return nil
		}))
	})

	t.Run("an eks object excludes a supplied kubeconfig", func(t *testing.T) {
		t.Parallel()
		t.Run("existing with DRYDOCK_KUBECONFIG", func(t *testing.T) {
			t.Parallel()
			f := eksFixture(t)
			kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
			env := append(eksExistingEnv(t, f, eksTrust()), "DRYDOCK_KUBECONFIG="+kc)
			eksRefused(t, f, env, 1, "cluster-trust.json has an eks object, so DRYDOCK_KUBECONFIG must be unset")
		})
		for name, path := range map[string]any{"a path": "/nonexistent/kubeconfig", "an empty string": "", "null": nil} {
			t.Run("disposable with kubeconfig_path "+name, func(t *testing.T) {
				t.Parallel()
				f := eksFixture(t)
				doc := eksTrust()
				doc["kubeconfig_path"] = path
				eksRefused(t, f, eksDisposableEnv(t, f, doc), 1, "disposable trust has an eks object, so kubeconfig_path must be absent")
			})
		}
	})

	t.Run("a trust file without eks still needs DRYDOCK_KUBECONFIG", func(t *testing.T) {
		t.Parallel()
		for _, enrolled := range []bool{true, false} {
			t.Run(map[bool]string{true: "enrolled", false: "not enrolled"}[enrolled], func(t *testing.T) {
				t.Parallel()
				f := eksFixture(t)
				if enrolled {
					enroll(t, f, map[string]any{"api_server": testExistingServer, "api_ca_sha256": sha256Hex([]byte(testExistingCAPEM))})
				}
				env := []string{"DRYDOCK_PLATFORM=existing", "TMPDIR=" + filepath.Join(f.rec, "tmp")}
				eksRefused(t, f, env, 1, "DRYDOCK_KUBECONFIG is required when DRYDOCK_PLATFORM=existing")
			})
		}
	})

	t.Run("a bad eks object", func(t *testing.T) {
		t.Parallel()
		set := func(key string, value any) func(map[string]any) {
			return func(eks map[string]any) { eks[key] = value }
		}
		type bad struct {
			name, key string
			edit      func(map[string]any)
			value     string // must not be in the message
		}
		cases := []bad{
			{name: "an unknown key", key: "kubeconfig_path", edit: set("kubeconfig_path", "canary-value-55"), value: "canary-value-55"},
			{name: "an unknown key that is a value", key: "<key>", edit: set(eksRoleARN, "x"), value: eksRoleARN},
		}
		for _, key := range []string{"cluster_name", "region", "role_arn", "aws_profile", "certificate_authority_data"} {
			cases = append(cases,
				bad{name: key + " missing", key: key, edit: func(eks map[string]any) { delete(eks, key) }},
				bad{name: key + " not a string", key: key, edit: set(key, []string{"canary-value-55"}), value: "canary-value-55"},
				bad{name: key + " empty", key: key, edit: set(key, "")})
		}
		for name, v := range map[string][2]string{
			"a region with a space":             {"region", "us-east 1"},
			"a region with a newline":           {"region", "us-east-1\n"},
			"a region that is a pattern":        {"region", "us-.*-1"},
			"a role with a path":                {"role_arn", "arn:aws:iam::" + wsAccount + ":role/team/" + eksRoleName},
			"a user instead of a role":          {"role_arn", "arn:aws:iam::" + wsAccount + ":user/" + eksRoleName},
			"a role of a short account":         {"role_arn", "arn:aws:iam::1111:role/" + eksRoleName},
			"a role ending in a newline":        {"role_arn", eksRoleARN + "\n"},
			"a profile that starts with a dash": {"aws_profile", "-canary-profile"},
			"a profile with a space":            {"aws_profile", "canary profile"},
			"a profile too long":                {"aws_profile", strings.Repeat("p", 65)},
			"CA data that is not base64":        {"certificate_authority_data", "not base64!"},
			"CA data with a line break":         {"certificate_authority_data", b64String(eksCAPEM) + "\n"},
		} {
			cases = append(cases, bad{name: name, key: v[0], edit: set(v[0], v[1]), value: strings.TrimSpace(v[1])})
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := eksFixture(t)
				doc := eksTrust()
				eks, ok := doc["eks"].(map[string]any)
				require.True(t, ok)
				tc.edit(eks)
				res := eksRefused(t, f, eksExistingEnv(t, f, doc), 1, "cluster-trust.json eks."+tc.key+" ")
				if tc.value != "" {
					assert.NotContains(t, res.stderr, tc.value)
				}
			})
		}
		for name, value := range map[string]any{"null": nil, "a string": "eks", "a list": []string{}} {
			t.Run("eks is "+name, func(t *testing.T) {
				t.Parallel()
				f := eksFixture(t)
				doc := eksTrust()
				doc["eks"] = value
				eksRefused(t, f, eksExistingEnv(t, f, doc), 1, "cluster-trust.json eks must be an object")
			})
		}
		t.Run("in a disposable trust", func(t *testing.T) {
			t.Parallel()
			f := eksFixture(t)
			doc := eksTrust()
			doc["eks"] = map[string]any{}
			eksRefused(t, f, eksDisposableEnv(t, f, doc), 1, "disposable trust eks.cluster_name ")
		})
	})

	// EKS allows 1 to 100 characters: a letter or digit first, then letters, digits, hyphens and underscores.
	t.Run("a cluster name", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name, cluster string
			accepted      bool
		}{
			{name: "of 1 character", cluster: "a", accepted: true},
			{name: "of 100 characters", cluster: "a" + strings.Repeat("b", 99), accepted: true},
			{name: "in upper case", cluster: "Drydock-Test", accepted: true},
			{name: "with an underscore", cluster: "drydock_test", accepted: true},
			{name: "with a leading digit", cluster: "1-drydock", accepted: true},
			{name: "of 0 characters", cluster: ""},
			{name: "of 101 characters", cluster: "a" + strings.Repeat("b", 100)},
			{name: "with a leading hyphen", cluster: "-canary-cluster"},
			{name: "with a leading underscore", cluster: "_canary-cluster"},
			{name: "with a dot", cluster: "canary.cluster"},
			{name: "with a space", cluster: "canary cluster"},
			{name: "with a quote", cluster: `canary"cluster`},
			{name: "with a newline at the end", cluster: "canary-cluster\n"},
			{name: "with a non-ASCII letter", cluster: "canary-clust\u00e9r"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := eksFixture(t)
				doc := eksTrust()
				eks, ok := doc["eks"].(map[string]any)
				require.True(t, ok)
				eks["cluster_name"] = tc.cluster
				env := eksExistingEnv(t, f, doc)
				if !tc.accepted {
					res := eksRefused(t, f, env, 1, "cluster-trust.json eks.cluster_name is malformed")
					if tc.cluster != "" {
						assert.NotContains(t, res.stderr, strings.TrimSpace(tc.cluster))
					}
					return
				}
				res := f.run(t, "cluster-check.sh", nil, env...)
				require.Equal(t, 0, res.code, res.stdout+res.stderr)
				got := projections(t, f)
				require.NotEmpty(t, got)
				assert.Contains(t, got[0], `"--cluster-name", "`+tc.cluster+`", "--region"`)
			})
		}
	})

	t.Run("a changed CA", func(t *testing.T) {
		t.Parallel()
		f := eksFixture(t)
		doc := eksTrust()
		doc["api_ca_sha256"] = sha256Hex([]byte("another CA"))
		eksRefused(t, f, eksExistingEnv(t, f, doc), 1, "cluster-trust.json eks.certificate_authority_data does not match api_ca_sha256")
	})

	t.Run("a server that is not an EKS endpoint of the region", func(t *testing.T) {
		t.Parallel()
		const id = "0123456789ABCDEF0123456789ABCDEF"
		for name, server := range map[string]string{
			"another region":            "https://" + id + ".gr7.eu-west-1.eks.amazonaws.com",
			"an address":                "https://203.0.113.7",
			"a host under another name": "https://" + id + ".gr7.us-east-1.eks.amazonaws.com.example.test",
			"a short cluster ID":        "https://0123456789ABCDEF.gr7.us-east-1.eks.amazonaws.com",
			"another service":           "https://" + id + ".gr7.us-east-1.es.amazonaws.com",
			"with a port":               eksServer + ":6443",
			"with a path":               eksServer + "/canary",
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := eksFixture(t)
				doc := eksTrust()
				doc["api_server"] = server
				res := eksRefused(t, f, eksExistingEnv(t, f, doc), 1, "cluster-trust.json api_server ")
				assert.NotContains(t, res.stderr, id)
			})
		}
	})

	t.Run("a planted aws", func(t *testing.T) {
		t.Parallel()
		plantBoth := func(t *testing.T, f *fixture) {
			t.Helper()
			plant(t, f, "aws")
			writeFile(t, filepath.Join(f.stubs, "aws"), "#!/bin/sh\n: > '"+f.rec+"/planted-ran-path-aws'\necho aws-cli/2.99.0\n", 0o700)
		}
		t.Run("is not the command written into the file", func(t *testing.T) {
			t.Parallel()
			f := eksFixture(t)
			plantBoth(t, f)
			res := f.run(t, "cluster-check.sh", nil, eksExistingEnv(t, f, eksTrust())...)
			require.Equal(t, 0, res.code, res.stdout+res.stderr)
			got := projections(t, f)
			require.NotEmpty(t, got)
			assert.Contains(t, got[0], `command: "`+resolvedAWS(t, f)+`"`)
			assert.Empty(t, f.plantedRuns(t))
		})
		t.Run("alone is refused", func(t *testing.T) {
			t.Parallel()
			f := eksFixture(t)
			require.NoError(t, os.Remove(filepath.Join(f.awsDir(), "aws")))
			plantBoth(t, f)
			res := eksRefused(t, f, eksExistingEnv(t, f, eksTrust()), 2, "the EKS sign-in needs the AWS CLI")
			assert.Contains(t, res.stderr, "aws sso login --profile "+eksProfile+"; see docs/eks.md")
			assert.Empty(t, f.plantedRuns(t))
		})
	})

	t.Run("an aws path with a space", func(t *testing.T) {
		t.Parallel()
		f := eksFixture(t)
		dir := filepath.Join(f.kr, "aws bin")
		stub, err := os.ReadFile(filepath.Join(f.awsDir(), "aws"))
		require.NoError(t, err)
		f.writeStub(t, filepath.Join(dir, "aws"), strings.TrimPrefix(string(stub), stubHead(sharedScripts.strays(t))))
		libPath := filepath.Join(f.root, "hack", "lib.sh")
		lib, err := os.ReadFile(libPath) //nolint:gosec // the fixture's own copy
		require.NoError(t, err)
		patched := strings.Replace(string(lib), `AWS_DIRS="`+f.awsDir()+":", `AWS_DIRS="`+dir+":", 1)
		require.NotEqual(t, string(lib), patched)
		writeFile(t, libPath, patched, 0o600)
		eksRefused(t, f, eksExistingEnv(t, f, eksTrust()), 1, "the aws path must be absolute with no whitespace or control character")
	})

	t.Run("an alias that replaces eks", func(t *testing.T) {
		t.Parallel()
		f := eksFixture(t)
		awsAlias("[toplevel]\neks = !print-any-token\n", 0o600)(t, f)
		eksRefused(t, f, eksExistingEnv(t, f, eksTrust()), 2, "may replace the AWS CLI's eks command")
	})

	t.Run("another identity", func(t *testing.T) {
		t.Parallel()
		prefix := "arn:aws:sts::" + wsAccount + ":assumed-role/" + eksRoleName
		for name, answer := range map[string]string{
			"another role":                  eksWhoami(t, wsSessionARN(wsAccount, "another-role", "EKSGetTokenAuth")),
			"a role whose name starts same": eksWhoami(t, prefix+"-x/EKSGetTokenAuth"),
			"another account":               eksWhoami(t, wsSessionARN(wsOtherAccount, eksRoleName, "EKSGetTokenAuth")),
			"an IAM user":                   eksWhoami(t, "arn:aws:iam::"+wsAccount+":user/"+eksRoleName),
			"the role itself":               eksWhoami(t, eksRoleARN),
			"no session name":               eksWhoami(t, prefix+"/"),
			"a session name with a slash":   eksWhoami(t, prefix+"/a/b"),
			"no username":                   `{"kind":"SelfSubjectReview","status":{"userInfo":{}}}`,
			"a username that is a list":     `{"kind":"SelfSubjectReview","status":{"userInfo":{"username":["` + eksUser + `"]}}}`,
			"the username given twice":      `{"status":{"userInfo":{"username":"system:admin","username":"` + eksUser + `"}}}`,
			"not JSON":                      "Username: " + eksUser,
			"nothing":                       "",
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := eksFixture(t)
				env := append(eksExistingEnv(t, f, eksTrust()), "STUB_WHOAMI="+answer)
				res := eksRefused(t, f, env, 1, "the cluster sees this sign-in as another identity than the trusted role", eksWhoamiCall)
				assert.NotContains(t, res.stderr, wsAccount)
			})
		}
	})

	t.Run("a lapsed sign-in", func(t *testing.T) {
		t.Parallel()
		for name, stderr := range map[string]string{ //nolint:gosec // what aws prints for a lapsed sign-in, no credential
			"never signed in":              "Error loading SSO Token: Token for " + eksProfile + " does not exist",
			"session over":                 "The SSO session associated with this profile has expired or is otherwise invalid. To refresh this SSO session run aws sso login with the corresponding profile.",
			"refresh failed":               "Error when retrieving token from sso: Token has expired and refresh failed",
			"no credentials":               "Unable to locate credentials. You can configure credentials by running \"aws configure\".",
			"an expired token":             "An error occurred (ExpiredToken) when calling the AssumeRole operation: The security token included in the request is expired",
			"among other lines":            "E1228 memcache.go] unhandled error\nUnable to locate credentials\nUnable to connect to the server: getting credentials: exec: exit status 255",
			"an expired aws login session": "aws: [ERROR]: Your session has expired. Please reauthenticate using 'aws login'.",
			"a changed password":           "aws: [ERROR]: Unable to refresh login credentials because of a change in your password. Please reauthenticate with your new password using 'aws login'.",
			"no cached login token":        "aws: [ERROR]: Error loading login session token: Unable to load a existing login session for session example, Please reauthenticate with 'aws login'.",
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := eksFixture(t)
				env := append(eksExistingEnv(t, f, eksTrust()), "STUB_WHOAMI=", "STUB_WHOAMI_RC=1", "STUB_WHOAMI_STDERR="+stderr)
				res := eksRefused(t, f, env, 2, "error: the AWS sign-in for profile "+eksProfile+" is missing or has lapsed; "+signInAgain(eksProfile)+" and rerun", eksWhoamiCall)
				assert.Equal(t, 1, strings.Count(res.stderr, "\n"), res.stderr)
			})
		}
	})

	t.Run("another whoami failure", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name, stderr string
			logged       []string
		}{
			{name: "no route", stderr: "Unable to connect to the server: dial tcp: i/o timeout", logged: []string{"kubectl: Unable to connect to the server: dial tcp: i/o timeout"}},
			{name: "not authorised", stderr: "error: You must be logged in to the server (Unauthorized)", logged: []string{"Unauthorized"}},
			{
				name:   "aws login without the permission is not a lapsed sign-in",
				stderr: "aws: [ERROR]: Unable to create or refresh login credentials due to insufficient permissions. You may be missing permission for the 'signin:CreateOAuth2Token' action.",
				logged: []string{"due to insufficient permissions"},
			},
			{
				name: "a denied role: no ARN, account or token is logged",
				stderr: "An error occurred (AccessDenied) when calling the AssumeRole operation: User: " +
					wsSessionARN(wsAccount, "AWSReservedSSO_Admin_0123", "person@example.test") + " is not authorized to perform: sts:AssumeRole on resource: " + eksRoleARN +
					"\naccount " + wsOtherAccount + " refused\ngot " + eksTokenMarker + "\nline four\nline five",
				logged: []string{"User: <arn> is not authorized", "on resource: <arn>", "account <account> refused", "got <token>", "line four"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := eksFixture(t)
				env := append(eksExistingEnv(t, f, eksTrust()), "STUB_WHOAMI=", "STUB_WHOAMI_RC=1", "STUB_WHOAMI_STDERR="+tc.stderr)
				res := eksRefused(t, f, env, 1, "error: could not confirm the EKS identity", eksWhoamiCall)
				for _, want := range tc.logged {
					assert.Contains(t, res.stderr, want)
				}
				for _, secret := range []string{wsAccount, wsOtherAccount, eksTokenMarker, "person@example.test", "arn:aws", "line five"} {
					assert.NotContains(t, res.stderr, secret)
				}
			})
		}
	})

	t.Run("the checks every trust has still hold", func(t *testing.T) {
		t.Parallel()
		t.Run("a disposable trust whose sha256 does not match", func(t *testing.T) {
			t.Parallel()
			f := eksFixture(t)
			env := append(eksDisposableEnv(t, f, eksTrust()), "DRYDOCK_DISPOSABLE_TRUST_SHA256="+strings.Repeat("0", 64))
			eksRefused(t, f, env, 1, "DRYDOCK_DISPOSABLE_TRUST_FILE sha256 does not match")
		})
		t.Run("a disposable trust of the enrolled cluster", func(t *testing.T) {
			t.Parallel()
			f := eksFixture(t)
			enroll(t, f, eksTrust())
			eksRefused(t, f, eksDisposableEnv(t, f, eksTrust()), 1, "disposable trust collides with enrolled persistent cluster-trust.json")
		})
		t.Run("an existing cluster with the disposable marker", func(t *testing.T) {
			t.Parallel()
			f := eksFixture(t)
			env := append(eksExistingEnv(t, f, eksTrust()), "STUB_DISPOSABLE_CM=configmap/drydock-e2e-disposable")
			eksRefused(t, f, env, 1, "refusing existing-cluster admin against a disposable cluster",
				eksWhoamiCall, "kubectl\t-n\tkube-system\tget\tconfigmap\tdrydock-e2e-disposable\t--ignore-not-found\t-o\tname")
		})
	})

}

// swapTrust makes the stub aws write next over the trust file at path when a script asks for its version, which is
// between the two reads of that file: the one that says what it names and the one that writes the kubeconfig.
func swapTrust(t *testing.T, f *fixture, path string, next []byte) {
	t.Helper()
	from := filepath.Join(f.kr, "next-trust.json")
	writeFile(t, from, string(next), 0o600)
	writeFile(t, filepath.Join(f.awsDir(), "aws"), "#!/bin/sh\n[ \"$1\" = --version ] || exit 64\n"+
		"/bin/cp '"+from+"' '"+path+"'\necho 'aws-cli/2.15.30 Python/3.11.8'\n", 0o700)
}

// The trust file is read twice, first to say what it names, so that the script can find aws, and then to write the
// kubeconfig. Bytes that differ between the two are refused.
func TestExistingAdminTrustReadTwice(t *testing.T) {
	t.Parallel()
	const changed = "the trust file changed while it was read; run this again"
	enrolled := func(f *fixture) string { return filepath.Join(f.home, ".config", "drydock", "cluster-trust.json") }

	t.Run("existing: another trust at the second read", func(t *testing.T) {
		t.Parallel()
		set := func(key string, value any) func(doc, eks map[string]any) {
			return func(_, eks map[string]any) { eks[key] = value }
		}
		for _, tc := range []struct {
			name   string
			edit   func(doc, eks map[string]any)
			indent string
			// user is who the cluster says the sign-in is: the new trust's role, so only the change can refuse.
			user string
		}{
			{name: "another cluster name", edit: set("cluster_name", "drydock-other"), user: eksUser},
			{name: "another profile", edit: set("aws_profile", "drydock-other"), user: eksUser},
			{
				name: "another role", edit: set("role_arn", "arn:aws:iam::"+wsOtherAccount+":role/"+eksRoleName),
				user: wsSessionARN(wsOtherAccount, eksRoleName, "EKSGetTokenAuth"),
			},
			{name: "the same object in other bytes", edit: func(_, _ map[string]any) {}, indent: "  ", user: eksUser},
			{name: "a kubeconfig form", edit: func(doc, _ map[string]any) { delete(doc, "eks") }, user: eksUser},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := eksFixture(t)
				env := append(eksExistingEnv(t, f, eksTrust()), "STUB_WHOAMI="+eksWhoami(t, tc.user))
				doc := eksTrust()
				eks, ok := doc["eks"].(map[string]any)
				require.True(t, ok)
				tc.edit(doc, eks)
				next, err := json.MarshalIndent(doc, "", tc.indent)
				require.NoError(t, err)
				swapTrust(t, f, enrolled(f), next)
				eksRefused(t, f, env, 1, changed)
				got, err := os.ReadFile(enrolled(f))
				require.NoError(t, err)
				assert.Equal(t, string(next), string(got), "the stub aws wrote the new trust")
			})
		}
	})

	t.Run("disposable: another trust at the second read", func(t *testing.T) {
		t.Parallel()
		f := eksFixture(t)
		env := eksDisposableEnv(t, f, eksTrust())
		var path string
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, "DRYDOCK_DISPOSABLE_TRUST_FILE="); ok {
				path = v
			}
		}
		require.NotEmpty(t, path)
		doc := eksTrust()
		doc["cluster_uid"] = testDisposableUID + "-other"
		next, err := json.Marshal(doc)
		require.NoError(t, err)
		swapTrust(t, f, path, next)
		eksRefused(t, f, env, 1, changed)
	})

	t.Run("the same bytes written again are accepted", func(t *testing.T) {
		t.Parallel()
		f := eksFixture(t)
		env := eksExistingEnv(t, f, eksTrust())
		same, err := os.ReadFile(enrolled(f))
		require.NoError(t, err)
		swapTrust(t, f, enrolled(f), same)
		res := f.run(t, "cluster-check.sh", nil, env...)
		require.Equal(t, 0, res.code, res.stdout+res.stderr)
	})

	t.Run("a kubeconfig form in other bytes at the second read", func(t *testing.T) {
		t.Parallel()
		f := eksFixture(t)
		kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
		const second = `  if ! _existing_admin_py project "$mode"`
		f.patchScript(t, "existing-admin.sh", second, `  printf '\n' >>"$REAL_HOME/.config/drydock/cluster-trust.json"`+"\n"+second)
		env := []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc, "TMPDIR=" + filepath.Join(f.rec, "tmp")}
		eksRefused(t, f, env, 1, changed)
	})

	t.Run("an answer of the first read in another shape is refused", func(t *testing.T) {
		t.Parallel()
		// The edit is made to what the first read printed, before the script takes it apart.
		const after = `"${form:-existing-cluster trust validation failed}"` + "\n  fi\n"
		for name, edit := range map[string]string{
			"a word after it":            `form="$form extra"`,
			"a second line":              `form="$form"$'\n'extra`,
			"a hash one character short": `form="${form%?}"`,
			"a hash that is not hex":     `form="${form%?}g"`,
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := eksFixture(t)
				f.patchScript(t, "existing-admin.sh", after, after+"  "+edit+"\n")
				eksRefused(t, f, eksExistingEnv(t, f, eksTrust()), 1, "existing-cluster trust validation failed")
			})
		}
	})
}
