package hack_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// buildImageFixture answers docker as subscriptionDockerStub does: build-image.sh makes the same calls. It is
// a git work tree that tracks the image's sources, as a checkout does.
func buildImageFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "build-image.sh")
	f.gitInit(t)
	f.write(t, "images/build-agent/Dockerfile", "FROM scratch\n")
	gitRun(t, f.root, "add", "images")
	f.stub(t, "docker", subscriptionDockerStub)
	return f
}

const buildImageRef = "172.19.0.7:5000/drydock/build-agent@" + pushedDigest

func TestBuildImageScript(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		regState string
		port     string // DRYDOCK_REGISTRY_PORT, unset when empty
		wantPort string
		want     []string // the registry step between the two inspect calls
	}{
		{name: "creates the registry on the kind network", regState: "absent", wantPort: "5001",
			want: []string{"docker\trun\t-d\t--restart\tunless-stopped\t--name\tdrydock-registry\t--network\tkind\t-p\t127.0.0.1:5001:5000\t"}},
		{name: "starts a stopped registry", regState: "stopped", wantPort: "5001", want: []string{"docker\tstart\tdrydock-registry"}},
		{name: "reuses a running registry", regState: "running", wantPort: "5001"},
		{name: "another port", regState: "running", port: "5443", wantPort: "5443"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := buildImageFixture(t)
			env := []string{"REG_STATE=" + tc.regState}
			if tc.port != "" {
				env = append(env, "DRYDOCK_REGISTRY_PORT="+tc.port)
			}
			res := f.run(t, "build-image.sh", nil, env...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, buildImageRef+"\n", res.stdout, "the reference is the one line of stdout")

			pins := parseEnvFile(t, filepath.Join(f.root, "install", "versions.env"))
			assert.Contains(t, pins["REGISTRY_IMAGE"], "@sha256:")
			want := []string{
				"docker\tbuild\t--provenance=false\t--sbom=false\t-q\t-t\tdrydock/build-agent:dev\t" + filepath.Join(f.root, "images", "build-agent"),
				"docker\tinspect\t--format\t{{.State.Running}}\tdrydock-registry",
			}
			for _, step := range tc.want {
				if strings.HasSuffix(step, "\t") {
					step += pins["REGISTRY_IMAGE"] // the registry image is the digest-pinned one
				}
				want = append(want, step)
			}
			local := "localhost:" + tc.wantPort + "/drydock/build-agent:dev"
			want = append(want,
				"docker\tinspect\t--format\t{{(index .NetworkSettings.Networks \"kind\").IPAddress}}\tdrydock-registry",
				"docker\ttag\tdrydock/build-agent:dev\t"+local,
				"docker\tpush\t"+local)
			assert.Equal(t, want, f.calls(t), "docker alone: no helm, kubectl or other cluster call")
			assert.Empty(t, f.childEnvs(t, "kind"))
		})
	}
}

func TestBuildImageScriptFailures(t *testing.T) {
	t.Parallel()
	type failure struct {
		name       string
		args       []string
		env        []string
		setup      func(t *testing.T, f *fixture)
		wantCode   int
		wantStderr string
		noDocker   bool // refused before docker is asked for anything
	}
	tests := []failure{
		{name: "extra argument", args: []string{"x"}, wantCode: 2, wantStderr: "usage: build-image.sh", noDocker: true},
		{name: "existing platform", env: []string{"DRYDOCK_PLATFORM=existing"}, wantCode: 2,
			wantStderr: "supports only DRYDOCK_PLATFORM=kind", noDocker: true},
		{name: "disposable platform", env: []string{"DRYDOCK_PLATFORM=disposable"}, wantCode: 2,
			wantStderr: "supports only DRYDOCK_PLATFORM=kind", noDocker: true},
		{name: "docker build fails", env: []string{"REG_STATE=running", "BUILD_FAIL=1"}, wantCode: 1, wantStderr: "docker build failed"},
		{name: "docker push fails", env: []string{"REG_STATE=running", "PUSH_FAIL=1"}, wantCode: 1, wantStderr: "docker push failed"},
		{name: "push prints no digest", env: []string{"REG_STATE=running", "PUSH_OUTPUT=pushed"}, wantCode: 1,
			wantStderr: "could not read the pushed image digest"},
		{name: "registry is not on the kind network", env: []string{"REG_STATE=running", "REG_IP_FAIL=1"}, wantCode: 1,
			wantStderr: "has no address on the kind network"},
		{name: "registry has no address", env: []string{"REG_STATE=running", "REG_IP="}, wantCode: 1, wantStderr: "has no address"},
		{name: "no docker", wantCode: 1, wantStderr: "docker not found", noDocker: true,
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				require.NoError(t, os.Remove(filepath.Join(f.stubs, "docker")))
			}},
		{name: "no buildx plugin", wantCode: 1, wantStderr: "buildx plugin was not found", noDocker: true,
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				require.NoError(t, os.Remove(filepath.Join(f.kr, "plugins", "docker-buildx")))
			}},
	}
	// images/build-agent is the build context: it holds tracked files only.
	const untracked = "the build agent image's sources hold files git does not track"
	for _, src := range []struct {
		name, file string
		ignored    bool
	}{
		{name: "an untracked file in the image's sources", file: "planted"},
		{name: "an ignored file in the image's sources", file: "planted", ignored: true},
		{name: "an untracked .dockerignore in the image's sources", file: ".dockerignore"},
	} {
		tests = append(tests, failure{name: src.name, wantCode: 1, wantStderr: untracked, noDocker: true,
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.write(t, "images/build-agent/"+src.file, "planted\n")
				if src.ignored {
					f.write(t, ".gitignore", src.file+"\n")
				}
			}})
	}
	for _, port := range []string{"80", "1023", "65536", "500x", "5001:5000", "localhost", "-p"} {
		tests = append(tests, failure{name: "port " + port, env: []string{"DRYDOCK_REGISTRY_PORT=" + port},
			wantCode: 2, wantStderr: "DRYDOCK_REGISTRY_PORT must be a port", noDocker: true})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := buildImageFixture(t)
			if tc.setup != nil {
				tc.setup(t, f)
			}
			res := f.run(t, "build-image.sh", tc.args, tc.env...)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
			assert.Empty(t, res.stdout, "no reference after a failure")
			if tc.noDocker {
				assert.Empty(t, f.callsTo(t, "docker"))
			}
		})
	}
}

// TestBuildImageScriptEnvironment: what the caller's environment and .bin hold does not steer the build.
func TestBuildImageScriptEnvironment(t *testing.T) {
	t.Parallel()
	t.Run("a planted .bin/docker and a hostile environment have no effect", func(t *testing.T) {
		t.Parallel()
		f := buildImageFixture(t)
		plant(t, f, "docker")
		plant(t, f, "git")
		env, markers := hostileEnv(t, f)
		res := f.runRelative(t, "build-image.sh", nil, env...)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, buildImageRef+"\n", res.stdout)
		assert.Empty(t, f.plantedRuns(t))
		for _, marker := range markers {
			assert.NoFileExists(t, marker)
		}
		assert.NotEmpty(t, f.callsTo(t, "docker"), "the system's docker, here the stub, built the image")
	})
	t.Run("a tracked file that was modified still builds", func(t *testing.T) {
		t.Parallel()
		f := buildImageFixture(t)
		f.write(t, "images/build-agent/Dockerfile", "FROM scratch\n# changed, not committed\n")
		res := f.run(t, "build-image.sh", nil, "REG_STATE=running")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, buildImageRef+"\n", res.stdout)
	})
	t.Run("docker gets the fixed socket and no default platform of the caller", func(t *testing.T) {
		t.Parallel()
		f := buildImageFixture(t)
		// Not f.run: its test seam would export the variable again after the script dropped it.
		cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", "build-image.sh")) //nolint:gosec // fixture script
		cmd.Env = f.env("DOCKER_DEFAULT_PLATFORM=linux/386", "DOCKER_HOST=tcp://example.test:2375")
		res := f.finish(t, "build-image.sh", cmd)
		require.Equal(t, 0, res.code, res.stderr)
		envs := f.childEnvs(t, "docker")
		require.NotEmpty(t, envs)
		for _, env := range envs {
			assert.NotContains(t, env, "DOCKER_DEFAULT_PLATFORM")
			assert.Equal(t, "unix://"+f.sock, env["DOCKER_HOST"])
			assert.NotEqual(t, f.home, env["HOME"], "a scratch home")
		}
	})
}

func TestBuildImageMakeTarget(t *testing.T) {
	t.Parallel()
	res := makeFixture(t).make(t, "-n", "build-image")
	require.Equal(t, 0, res.code, res.stderr)
	assert.Equal(t, "hack/build-image.sh\n", res.stdout)
}

// TestCheckImagesBuildAgent: the stage of the build agent's image that ships is kagent's Claude harness.
func TestCheckImagesBuildAgent(t *testing.T) {
	t.Parallel()
	dockerfile := func(base string) string {
		return "FROM golang:1.27.4-alpine@sha256:" + digestB + " AS go\nFROM " + base + "\nUSER 65532:65532\n"
	}
	for _, tc := range []struct {
		name       string
		dockerfile string
		wantCode   int
		wantStderr string
	}{
		{name: "base matches", dockerfile: dockerfile(harnessRepo + digestA), wantStderr: "build-agent base image matches kagent"},
		{name: "base is stale", dockerfile: dockerfile(harnessRepo + digestB), wantCode: 1,
			wantStderr: "images/build-agent/Dockerfile is based on " + harnessRepo + digestB},
		{name: "a later stage ships something else", dockerfile: dockerfile(harnessRepo+digestA) + "FROM alpine\n", wantCode: 1,
			wantStderr: "images/build-agent/Dockerfile has no 'FROM"},
		{name: "no Dockerfile", wantCode: 1, wantStderr: "images/build-agent/Dockerfile is missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "check-images.sh")
			f.write(t, "images/claude-subscription/Dockerfile", "FROM "+harnessRepo+digestA+"\n")
			f.write(t, "images/snapshot-store/Dockerfile", storeDockerfile(adkRepo+digestA))
			if tc.dockerfile != "" {
				f.write(t, "images/build-agent/Dockerfile", tc.dockerfile)
			}
			writeFile(t, filepath.Join(f.rec, "configmap.yaml"), configMapWith(harnessRepo+digestA), 0o600)
			f.stub(t, "helm", `cat "$REC/configmap.yaml"`)
			res := f.run(t, "check-images.sh", nil)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
		})
	}
}

// TestCheckVersionsBuildAgent: the Go stage of the build agent's image names GO_VERSION, plain or -alpine.
func TestCheckVersionsBuildAgent(t *testing.T) {
	t.Parallel()
	const path = "images/build-agent/Dockerfile"
	_, rest, ok := strings.Cut(goModOK, "\ngo ")
	require.True(t, ok)
	version := strings.TrimSpace(rest)
	stage := func(tag string) string { return "FROM golang:" + tag + "@sha256:abc AS go\nFROM scratch\n" }
	for _, tc := range []struct {
		name    string
		path    string
		content string
		ok      bool
	}{
		{name: "the alpine tag of GO_VERSION", path: path, content: stage(version + "-alpine"), ok: true},
		{name: "the plain tag of GO_VERSION", path: path, content: stage(version), ok: true},
		{name: "an old version", path: path, content: stage("1.26.0-alpine")},
		{name: "a longer patch number", path: path, content: stage(version + "0-alpine")},
		{name: "a minor tag", path: path, content: stage("1.27-alpine")},
		{name: "another variant", path: path, content: stage(version + "-bookworm")},
		{name: "a longer variant", path: path, content: stage(version + "-alpine3.24")},
		{name: "a second stage that is old", path: path, content: stage(version+"-alpine") + stage("1.26.0-alpine")},
		{name: "no Go stage", path: path, content: "FROM scratch\n"},
		{name: "the alpine tag in another image", path: "images/x/Dockerfile", content: stage(version + "-alpine")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "check-versions.sh")
			f.write(t, "go.mod", goModOK)
			f.write(t, "Dockerfile", dockerfileOK)
			f.write(t, "infra/kind/versions.tf", versionsTFOK)
			f.write(t, "infra/aws/bedrock/versions.tf", awsVersionsTFOK)
			f.writeGatewayTemplates(t)
			f.writeEKSModule(t)
			f.writeCustomGCL(t)
			f.write(t, tc.path, tc.content)
			res := f.run(t, "check-versions.sh", nil)
			if tc.ok {
				assert.Equal(t, 0, res.code, res.stderr)
				return
			}
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.path+" has no 'FROM golang:"+version+"'")
			assert.Contains(t, res.stderr, "1 version mismatch")
		})
	}
}
