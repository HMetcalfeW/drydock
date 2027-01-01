package hack_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckVersionsCustomGCL(t *testing.T) {
	t.Parallel()
	pins := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	gclVer := pins["GOLANGCI_LINT_VERSION"]
	ngVer := pins["NILGUARD_VERSION"]
	require.NotEmpty(t, gclVer)
	require.NotEmpty(t, ngVer)

	dropPin := func(key string) func(t *testing.T, f *fixture) {
		return func(t *testing.T, f *fixture) {
			t.Helper()
			path := filepath.Join(f.root, "install", "versions.env")
			data, err := os.ReadFile(path) //nolint:gosec // test fixture file
			require.NoError(t, err)
			var kept []string
			for _, line := range strings.Split(string(data), "\n") {
				if !strings.HasPrefix(line, key+"=") {
					kept = append(kept, line)
				}
			}
			f.write(t, "install/versions.env", strings.Join(kept, "\n"))
		}
	}

	tests := []struct {
		name       string
		content    string // empty keeps the committed .custom-gcl.yml
		remove     bool
		mutate     func(t *testing.T, f *fixture)
		wantCode   int
		wantStderr []string
	}{
		{name: "committed file passes", wantStderr: []string{"versions consistent"}},
		{
			name: "quoted values with inline comments pass",
			content: "version: \"v" + gclVer + "\" # pinned\n" +
				"name: custom-gcl\n" +
				"destination: ./.bin\n" +
				"plugins:\n" +
				"  - module: 'github.com/HMetcalfeW/nilguard' # module\n" +
				"    import: \"github.com/HMetcalfeW/nilguard/golangci\"\n" +
				"    version: 'v" + ngVer + "' # release\n",
			wantStderr: []string{"versions consistent"},
		},
		{
			name: "reordered fields with another plugin and nested list pass",
			content: "version: v" + gclVer + "\n" +
				"plugins:\n" +
				"  - module: example.com/other\n" +
				"    version: v1.0.0\n" +
				"    nested:\n" +
				"      - item\n" +
				"  - version: v" + ngVer + "\n" +
				"    import: github.com/HMetcalfeW/nilguard/golangci\n" +
				"    module: github.com/HMetcalfeW/nilguard\n",
			wantStderr: []string{"versions consistent"},
		},
		{
			name: "zero-indented plugins list passes",
			content: "version: v" + gclVer + "\n" +
				"plugins:\n" +
				"- module: github.com/HMetcalfeW/nilguard\n" +
				"  import: github.com/HMetcalfeW/nilguard/golangci\n" +
				"  version: v" + ngVer + "\n",
			wantStderr: []string{"versions consistent"},
		},
		{
			name:       "missing file",
			remove:     true,
			wantCode:   1,
			wantStderr: []string{".custom-gcl.yml is missing", "1 version mismatch"},
		},
		{
			name: "top-level version mismatch",
			content: "version: v0.0.1\nplugins:\n" +
				"  - module: github.com/HMetcalfeW/nilguard\n" +
				"    import: github.com/HMetcalfeW/nilguard/golangci\n" +
				"    version: v" + ngVer + "\n",
			wantCode: 1,
			wantStderr: []string{
				".custom-gcl.yml has version 'v0.0.1', versions.env GOLANGCI_LINT_VERSION is '" + gclVer + "' (want 'v" + gclVer + "')",
				"1 version mismatch",
			},
		},
		{
			name: "top-level version without v prefix fails",
			content: "version: " + gclVer + "\nplugins:\n" +
				"  - module: github.com/HMetcalfeW/nilguard\n" +
				"    import: github.com/HMetcalfeW/nilguard/golangci\n" +
				"    version: v" + ngVer + "\n",
			wantCode:   1,
			wantStderr: []string{".custom-gcl.yml has version '" + gclVer + "'", "want 'v" + gclVer + "'"},
		},
		{
			name: "missing top-level version fails",
			content: "plugins:\n" +
				"  - module: github.com/HMetcalfeW/nilguard\n" +
				"    import: github.com/HMetcalfeW/nilguard/golangci\n" +
				"    version: v" + ngVer + "\n",
			wantCode:   1,
			wantStderr: []string{".custom-gcl.yml has version '<none>'", "1 version mismatch"},
		},
		{
			name: "duplicate top-level version fails",
			content: "version: v" + gclVer + "\nversion: v" + gclVer + "\nplugins:\n" +
				"  - module: github.com/HMetcalfeW/nilguard\n" +
				"    import: github.com/HMetcalfeW/nilguard/golangci\n" +
				"    version: v" + ngVer + "\n",
			wantCode:   1,
			wantStderr: []string{".custom-gcl.yml has version 'v" + gclVer + ",v" + gclVer + "'"},
		},
		{
			name:     "missing nilguard plugin fails",
			content:  "version: v" + gclVer + "\nplugins:\n  - module: example.com/other\n    version: v1.0.0\n",
			wantCode: 1,
			wantStderr: []string{
				".custom-gcl.yml has 0 plugin entries for github.com/HMetcalfeW/nilguard, need 1",
				"1 version mismatch",
			},
		},
		{
			name: "duplicate nilguard plugin fails",
			content: "version: v" + gclVer + "\nplugins:\n" +
				"  - module: github.com/HMetcalfeW/nilguard\n" +
				"    import: github.com/HMetcalfeW/nilguard/golangci\n" +
				"    version: v" + ngVer + "\n" +
				"  - module: github.com/HMetcalfeW/nilguard\n" +
				"    import: github.com/HMetcalfeW/nilguard/golangci\n" +
				"    version: v" + ngVer + "\n",
			wantCode: 1,
			wantStderr: []string{
				".custom-gcl.yml has 2 plugin entries for github.com/HMetcalfeW/nilguard, need 1",
				"1 version mismatch",
			},
		},
		{
			name: "nilguard plugin version mismatch",
			content: "version: v" + gclVer + "\nplugins:\n" +
				"  - module: github.com/HMetcalfeW/nilguard\n" +
				"    import: github.com/HMetcalfeW/nilguard/golangci\n" +
				"    version: v0.1.0\n",
			wantCode: 1,
			wantStderr: []string{
				".custom-gcl.yml has nilguard plugin version 'v0.1.0', versions.env NILGUARD_VERSION is '" + ngVer + "' (want 'v" + ngVer + "')",
				"1 version mismatch",
			},
		},
		{
			name: "nilguard plugin version without v prefix fails",
			content: "version: v" + gclVer + "\nplugins:\n" +
				"  - module: github.com/HMetcalfeW/nilguard\n" +
				"    import: github.com/HMetcalfeW/nilguard/golangci\n" +
				"    version: " + ngVer + "\n",
			wantCode:   1,
			wantStderr: []string{".custom-gcl.yml has nilguard plugin version '" + ngVer + "'", "want 'v" + ngVer + "'"},
		},
		{
			name: "nilguard plugin import mismatch",
			content: "version: v" + gclVer + "\nplugins:\n" +
				"  - module: github.com/HMetcalfeW/nilguard\n" +
				"    import: github.com/HMetcalfeW/nilguard/other\n" +
				"    version: v" + ngVer + "\n",
			wantCode: 1,
			wantStderr: []string{
				".custom-gcl.yml has nilguard plugin import 'github.com/HMetcalfeW/nilguard/other', want 'github.com/HMetcalfeW/nilguard/golangci'",
				"1 version mismatch",
			},
		},
		{
			name: "nilguard plugin missing import fails",
			content: "version: v" + gclVer + "\nplugins:\n" +
				"  - module: github.com/HMetcalfeW/nilguard\n" +
				"    version: v" + ngVer + "\n",
			wantCode:   1,
			wantStderr: []string{".custom-gcl.yml has nilguard plugin import '<none>', want 'github.com/HMetcalfeW/nilguard/golangci'"},
		},
		{
			name: "nilguard version nested under another key is ignored",
			content: "version: v" + gclVer + "\nplugins:\n" +
				"  - module: github.com/HMetcalfeW/nilguard\n" +
				"    import: github.com/HMetcalfeW/nilguard/golangci\n" +
				"    nested:\n" +
				"      version: v" + ngVer + "\n",
			wantCode:   1,
			wantStderr: []string{".custom-gcl.yml has nilguard plugin version '<none>'"},
		},
		{
			name:       "GOLANGCI_LINT_VERSION unset in versions.env fails",
			mutate:     dropPin("GOLANGCI_LINT_VERSION"),
			wantCode:   1,
			wantStderr: []string{"versions.env GOLANGCI_LINT_VERSION is '<unset>'"},
		},
		{
			name:       "NILGUARD_VERSION unset in versions.env fails",
			mutate:     dropPin("NILGUARD_VERSION"),
			wantCode:   1,
			wantStderr: []string{"versions.env NILGUARD_VERSION is '<unset>'"},
		},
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
			f.writeEKSModule(t)
			f.writeCustomGCL(t)
			if tc.remove {
				require.NoError(t, os.Remove(filepath.Join(f.root, ".custom-gcl.yml")))
			} else if tc.content != "" {
				f.write(t, ".custom-gcl.yml", tc.content)
			}
			if tc.mutate != nil {
				tc.mutate(t, f)
			}
			res := f.run(t, "check-versions.sh", nil)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			for _, s := range tc.wantStderr {
				assert.Contains(t, res.stderr, s)
			}
		})
	}
}

func newGolangciFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "golangci-lint.sh")
	f.writeCustomGCL(t)
	f.writeGoEnvStub(t, "go1.27.5", "darwin", "arm64")
	f.writeGCLBuilderStub(t, "v1")
	return f
}

func (f *fixture) writeGoEnvStub(t *testing.T, version, goos, goarch string) {
	t.Helper()
	f.stub(t, "go", `if [ "$1" = env ]; then
  printf '%s\n%s\n%s\n' '`+version+`' '`+goos+`' '`+goarch+`'
  exit 0
fi
exit 1`)
}

// writeGCLBuilderStub installs a fake .bin/golangci-lint that implements `custom --destination DIR`
// by producing an executable custom-gcl printing tag and its arguments.
func (f *fixture) writeGCLBuilderStub(t *testing.T, tag string) {
	t.Helper()
	script := `#!/bin/sh
REC='` + f.rec + `'
. "$REC/rec.sh"
record "$@"
[ "$1" = custom ] || exit 2
dest=""
shift
while [ "$#" -gt 0 ]; do
  case "$1" in
    --destination) dest="$2"; shift ;;
  esac
  shift
done
[ -n "$dest" ] || exit 3
cat >"$dest/custom-gcl" <<'BIN'
#!/bin/sh
REC='` + f.rec + `'
. "$REC/rec.sh"
record "$@"
printf 'custom-gcl-` + tag + `:%s\n' "$*"
BIN
chmod 0755 "$dest/custom-gcl"
echo "built custom-gcl (` + tag + `)"
`
	writeFile(t, filepath.Join(f.root, ".bin", "golangci-lint"), script, 0o700)
}

func TestGolangciLintWrapper(t *testing.T) {
	t.Parallel()

	t.Run("first build installs binary and stamp, keeps stdout clean, and execs with args", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		res := f.run(t, "golangci-lint.sh", []string{"run", "--timeout=5m"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, "custom-gcl-v1:run --timeout=5m\n", res.stdout)
		assert.Contains(t, res.stderr, "built custom-gcl (v1)")
		assert.Len(t, f.callsTo(t, "golangci-lint"), 1)
		assert.Equal(t, []string{"custom-gcl\trun\t--timeout=5m"}, f.callsTo(t, "custom-gcl"))

		dest := filepath.Join(f.root, ".bin", "custom-gcl")
		info, err := os.Lstat(dest)
		require.NoError(t, err)
		assert.Zero(t, info.Mode()&os.ModeSymlink)
		assert.Positive(t, info.Size())
		assert.NotZero(t, info.Mode()&0o111)
		assert.FileExists(t, filepath.Join(f.root, ".bin", ".custom-gcl.stamp"))

		left, err := filepath.Glob(filepath.Join(f.root, ".bin", ".custom-gcl.*"))
		require.NoError(t, err)
		assert.Equal(t, []string{filepath.Join(f.root, ".bin", ".custom-gcl.stamp")}, left, "no temp build dir left")
	})

	t.Run("second run reuses cached binary without rebuilding", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		res1 := f.run(t, "golangci-lint.sh", []string{"run"})
		require.Equal(t, 0, res1.code, res1.stderr)
		res2 := f.run(t, "golangci-lint.sh", []string{"run", "./internal/..."})
		require.Equal(t, 0, res2.code, res2.stderr)
		assert.Equal(t, "custom-gcl-v1:run ./internal/...\n", res2.stdout)
		assert.Len(t, f.callsTo(t, "golangci-lint"), 1, "builder runs once")
		assert.Len(t, f.callsTo(t, "custom-gcl"), 2, "custom-gcl runs twice")
	})

	t.Run("editing .custom-gcl.yml triggers rebuild", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		require.Equal(t, 0, f.run(t, "golangci-lint.sh", []string{"run"}).code)
		data, err := os.ReadFile(filepath.Join(f.root, ".custom-gcl.yml"))
		require.NoError(t, err)
		f.write(t, ".custom-gcl.yml", string(data)+"# changed\n")

		res := f.run(t, "golangci-lint.sh", []string{"run"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.Len(t, f.callsTo(t, "golangci-lint"), 2)

		res3 := f.run(t, "golangci-lint.sh", []string{"run"})
		require.Equal(t, 0, res3.code, res3.stderr)
		assert.Len(t, f.callsTo(t, "golangci-lint"), 2, "third run hits updated cache")
	})

	t.Run("replacing .bin/golangci-lint triggers rebuild", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		require.Equal(t, 0, f.run(t, "golangci-lint.sh", []string{"run"}).code)
		f.writeGCLBuilderStub(t, "v2")

		res := f.run(t, "golangci-lint.sh", []string{"run"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, "custom-gcl-v2:run\n", res.stdout)
		assert.Len(t, f.callsTo(t, "golangci-lint"), 2)
	})

	t.Run("changing Go toolchain triggers rebuild", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		require.Equal(t, 0, f.run(t, "golangci-lint.sh", []string{"run"}).code)
		f.writeGoEnvStub(t, "go1.27.6", "darwin", "arm64")

		res := f.run(t, "golangci-lint.sh", []string{"run"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.Len(t, f.callsTo(t, "golangci-lint"), 2)
	})

	t.Run("stray .custom-gcl.json and .custom-gcl.yaml in repo root cannot shadow .custom-gcl.yml", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		f.write(t, ".custom-gcl.json", `{"version":"v0.0.0"}`+"\n")
		f.write(t, ".custom-gcl.yaml", "version: v0.0.0\n")
		builder := `#!/bin/sh
REC='` + f.rec + `'
. "$REC/rec.sh"
record "$@"
ls -A | LC_ALL=C sort >"$REC/cfg-files"
cp -- ./.custom-gcl.yml "$REC/seen-config.yml"
dest=""
shift
while [ "$#" -gt 0 ]; do
  case "$1" in --destination) dest="$2"; shift ;; esac
  shift
done
cat >"$dest/custom-gcl" <<'BIN'
#!/bin/sh
printf 'custom-gcl-isolated:%s\n' "$*"
BIN
chmod 0755 "$dest/custom-gcl"
`
		writeFile(t, filepath.Join(f.root, ".bin", "golangci-lint"), builder, 0o700)

		res := f.run(t, "golangci-lint.sh", []string{"run"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, "custom-gcl-isolated:run\n", res.stdout)

		filesBytes, err := os.ReadFile(filepath.Join(f.rec, "cfg-files"))
		require.NoError(t, err)
		assert.Equal(t, []string{".custom-gcl.yml"}, strings.Fields(string(filesBytes)),
			"builder working dir must contain only .custom-gcl.yml")

		wantCfg, err := os.ReadFile(filepath.Join(f.root, ".custom-gcl.yml"))
		require.NoError(t, err)
		seenCfg, err := os.ReadFile(filepath.Join(f.rec, "seen-config.yml"))
		require.NoError(t, err)
		assert.Equal(t, string(wantCfg), string(seenCfg), "builder must read the exact stamped .custom-gcl.yml")
	})

	t.Run("builder receives GOTOOLCHAIN matching recorded GOVERSION and rebuilds on change", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		subDir := filepath.Join(f.root, "sub")
		require.NoError(t, os.MkdirAll(subDir, 0o750))
		f.stub(t, "go", `if [ "$1" = env ]; then
  pwd -P >>"$REC/go-cwd.log"
  printf '%s\n%s\n%s\n' "${TEST_GO_VER:-go1.27.5}" darwin arm64
  exit 0
fi
exit 1`)
		builder := `#!/bin/sh
REC='` + f.rec + `'
. "$REC/rec.sh"
record "$@"
printf '%s\n' "${GOTOOLCHAIN-}" >>"$REC/gotoolchain.log"
dest=""
shift
while [ "$#" -gt 0 ]; do
  case "$1" in --destination) dest="$2"; shift ;; esac
  shift
done
cat >"$dest/custom-gcl" <<'BIN'
#!/bin/sh
printf 'custom-gcl-tc:%s\n' "$*"
BIN
chmod 0755 "$dest/custom-gcl"
`
		writeFile(t, filepath.Join(f.root, ".bin", "golangci-lint"), builder, 0o700)

		runInSub := func(goVer string) result {
			t.Helper()
			cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", "golangci-lint.sh"), "run") //nolint:gosec // fixture script
			cmd.Dir = subDir
			cmd.Env = f.env("TEST_GO_VER=" + goVer)
			f.writeTestEnv(t, cmd.Env)
			return f.finish(t, "golangci-lint.sh", cmd)
		}

		res1 := runInSub("go1.27.5")
		require.Equal(t, 0, res1.code, res1.stderr)
		stamp1, err := os.ReadFile(filepath.Join(f.root, ".bin", ".custom-gcl.stamp"))
		require.NoError(t, err)
		assert.Contains(t, string(stamp1), "go=go1.27.5 darwin arm64\n")

		res2 := runInSub("go1.27.6")
		require.Equal(t, 0, res2.code, res2.stderr)
		stamp2, err := os.ReadFile(filepath.Join(f.root, ".bin", ".custom-gcl.stamp"))
		require.NoError(t, err)
		assert.Contains(t, string(stamp2), "go=go1.27.6 darwin arm64\n")

		tcBytes, err := os.ReadFile(filepath.Join(f.rec, "gotoolchain.log"))
		require.NoError(t, err)
		assert.Equal(t, []string{"go1.27.5", "go1.27.6"}, strings.Split(strings.TrimSpace(string(tcBytes)), "\n"))

		cwdBytes, err := os.ReadFile(filepath.Join(f.rec, "go-cwd.log"))
		require.NoError(t, err)
		for _, dir := range strings.Split(strings.TrimSpace(string(cwdBytes)), "\n") {
			assert.Equal(t, f.root, dir, "go env must run in repository root")
		}
	})

	t.Run("checksum tool failure fails closed without building or writing empty digest", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		f.stub(t, "sha256sum", `echo "simulated sha256sum failure" >&2; exit 1`)

		res := f.run(t, "golangci-lint.sh", []string{"run"})
		require.NotEqual(t, 0, res.code, "hash failure must abort")
		assert.Contains(t, res.stderr, "failed to hash")
		assert.Empty(t, f.callsTo(t, "golangci-lint"), "must not build when checksum fails")
		assert.NoFileExists(t, filepath.Join(f.root, ".bin", ".custom-gcl.stamp"))
	})

	t.Run("malformed checksum output fails closed without reusing stale cache", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		require.Equal(t, 0, f.run(t, "golangci-lint.sh", []string{"run"}).code)
		f.stub(t, "sha256sum", `printf 'not-a-digest  %s\n' "$1"`)

		res := f.run(t, "golangci-lint.sh", []string{"run"})
		require.NotEqual(t, 0, res.code, "malformed digest must abort")
		assert.Contains(t, res.stderr, "failed to hash")
		assert.Len(t, f.callsTo(t, "custom-gcl"), 1, "must not execute cached binary on malformed digest")
	})

	t.Run("previous-format stamp triggers rebuild and updates stamp", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		require.Equal(t, 0, f.run(t, "golangci-lint.sh", []string{"run"}).code)
		stampPath := filepath.Join(f.root, ".bin", ".custom-gcl.stamp")
		currentBytes, err := os.ReadFile(stampPath) //nolint:gosec // fixture file
		require.NoError(t, err)
		current := string(currentBytes)
		assert.Contains(t, current, "format=2\n")
		assert.Contains(t, current, "wrapper=")

		// Simulate the unversioned stamp written before format=2/wrapper= existed.
		var legacy []string
		for _, line := range strings.Split(strings.TrimRight(current, "\n"), "\n") {
			if strings.HasPrefix(line, "format=") || strings.HasPrefix(line, "wrapper=") {
				continue
			}
			legacy = append(legacy, line)
		}
		writeFile(t, stampPath, strings.Join(legacy, "\n")+"\n", 0o600)

		res := f.run(t, "golangci-lint.sh", []string{"run"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, "custom-gcl-v1:run\n", res.stdout)
		assert.Len(t, f.callsTo(t, "golangci-lint"), 2, "unversioned stamp must trigger rebuild")

		rebuiltBytes, err := os.ReadFile(stampPath) //nolint:gosec // fixture file
		require.NoError(t, err)
		assert.Equal(t, current, string(rebuiltBytes))
	})

	t.Run("empty .bin/custom-gcl triggers rebuild", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		require.Equal(t, 0, f.run(t, "golangci-lint.sh", []string{"run"}).code)
		writeFile(t, filepath.Join(f.root, ".bin", "custom-gcl"), "", 0o700)

		res := f.run(t, "golangci-lint.sh", []string{"run"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, "custom-gcl-v1:run\n", res.stdout)
		assert.Len(t, f.callsTo(t, "golangci-lint"), 2)
	})

	t.Run("symlink at .bin/custom-gcl is not reused and is replaced by regular file", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		require.Equal(t, 0, f.run(t, "golangci-lint.sh", []string{"run"}).code)
		target := filepath.Join(f.rec, "planted-bin")
		writeFile(t, target, "#!/bin/sh\necho planted\nexit 99\n", 0o700)
		dest := filepath.Join(f.root, ".bin", "custom-gcl")
		require.NoError(t, os.Remove(dest))
		require.NoError(t, os.Symlink(target, dest))

		res := f.run(t, "golangci-lint.sh", []string{"run"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, "custom-gcl-v1:run\n", res.stdout)
		assert.Len(t, f.callsTo(t, "golangci-lint"), 2)
		info, err := os.Lstat(dest)
		require.NoError(t, err)
		assert.Zero(t, info.Mode()&os.ModeSymlink, "symlink must be replaced by regular file")
		targetBytes, err := os.ReadFile(target) //nolint:gosec // temp dir
		require.NoError(t, err)
		assert.Contains(t, string(targetBytes), "planted", "symlink target was not overwritten")
	})

	t.Run("interrupted installation invalidates old stamp before replacing binary", func(t *testing.T) {
		t.Parallel()
		realMV, err := exec.LookPath("mv")
		require.NoError(t, err)
		f := newGolangciFixture(t)
		require.Equal(t, 0, f.run(t, "golangci-lint.sh", []string{"run"}).code)

		origConfig, err := os.ReadFile(filepath.Join(f.root, ".custom-gcl.yml"))
		require.NoError(t, err)
		f.write(t, ".custom-gcl.yml", string(origConfig)+"# trigger rebuild\n")
		f.writeGCLBuilderStub(t, "v2")

		// Fail the stamp move after the binary move succeeds while the marker exists.
		failMarker := filepath.Join(f.rec, "fail-stamp-mv")
		writeFile(t, failMarker, "1\n", 0o600)
		f.stub(t, "mv", `if [ -e '`+failMarker+`' ]; then
  case "$*" in
    *.custom-gcl.stamp*)
      echo "simulated stamp move failure" >&2
      exit 1
      ;;
  esac
fi
exec '`+realMV+`' "$@"`)

		res := f.run(t, "golangci-lint.sh", []string{"run"})
		require.NotEqual(t, 0, res.code, "interrupted stamp move must fail")
		assert.Contains(t, res.stderr, "simulated stamp move failure")
		assert.NoFileExists(t, filepath.Join(f.root, ".bin", ".custom-gcl.stamp"), "old stamp must be removed before binary replacement")

		// Reverting inputs and restoring mv must rebuild rather than accepting the v2 binary under v1's inputs.
		require.NoError(t, os.Remove(failMarker))
		f.write(t, ".custom-gcl.yml", string(origConfig))
		f.writeGCLBuilderStub(t, "v1")
		res2 := f.run(t, "golangci-lint.sh", []string{"run"})
		require.Equal(t, 0, res2.code, res2.stderr)
		assert.Equal(t, "custom-gcl-v1:run\n", res2.stdout)
		assert.Len(t, f.callsTo(t, "golangci-lint"), 3, "missing stamp must force rebuild")
	})

	t.Run("failed build preserves previous working binary and cleans temp dir", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		require.Equal(t, 0, f.run(t, "golangci-lint.sh", []string{"run"}).code)
		dest := filepath.Join(f.root, ".bin", "custom-gcl")
		prevBytes, err := os.ReadFile(dest) //nolint:gosec // fixture file
		require.NoError(t, err)

		writeFile(t, filepath.Join(f.root, ".bin", "golangci-lint"), "#!/bin/sh\necho 'build boom' >&2\nexit 1\n", 0o700)
		res := f.run(t, "golangci-lint.sh", []string{"run"})
		assert.Equal(t, 1, res.code)
		assert.Contains(t, res.stderr, "build boom")
		assert.Contains(t, res.stderr, "failed to build custom-gcl")

		gotBytes, err := os.ReadFile(dest) //nolint:gosec // fixture file
		require.NoError(t, err)
		assert.Equal(t, prevBytes, gotBytes, "previous working binary must remain intact")

		left, err := filepath.Glob(filepath.Join(f.root, ".bin", ".custom-gcl.*"))
		require.NoError(t, err)
		assert.Equal(t, []string{filepath.Join(f.root, ".bin", ".custom-gcl.stamp")}, left, "temp build dir must be cleaned up")
	})

	for _, tc := range []struct {
		name string
		body string
	}{
		{"missing artifact", `exit 0`},
		{"empty artifact", `: >"$dest/custom-gcl"; chmod 0755 "$dest/custom-gcl"`},
		{"non-executable artifact", `printf '#!/bin/sh\n' >"$dest/custom-gcl"; chmod 0644 "$dest/custom-gcl"`},
		{"symlink artifact", `printf '#!/bin/sh\n' >"$dest/real"; chmod 0755 "$dest/real"; ln -s "$dest/real" "$dest/custom-gcl"`},
	} {
		t.Run("invalid builder output ("+tc.name+") preserves previous binary and cleans temp dir", func(t *testing.T) {
			t.Parallel()
			f := newGolangciFixture(t)
			require.Equal(t, 0, f.run(t, "golangci-lint.sh", []string{"run"}).code)
			dest := filepath.Join(f.root, ".bin", "custom-gcl")
			prevBytes, err := os.ReadFile(dest) //nolint:gosec // fixture file
			require.NoError(t, err)

			badBuilder := `#!/bin/sh
dest=""
shift
while [ "$#" -gt 0 ]; do
  case "$1" in --destination) dest="$2"; shift ;; esac
  shift
done
` + tc.body + "\n"
			writeFile(t, filepath.Join(f.root, ".bin", "golangci-lint"), badBuilder, 0o700)

			res := f.run(t, "golangci-lint.sh", []string{"run"})
			assert.Equal(t, 1, res.code)
			assert.Contains(t, res.stderr, "did not produce a valid executable")

			gotBytes, err := os.ReadFile(dest) //nolint:gosec // fixture file
			require.NoError(t, err)
			assert.Equal(t, prevBytes, gotBytes, "previous working binary must remain intact")

			left, err := filepath.Glob(filepath.Join(f.root, ".bin", ".custom-gcl.*"))
			require.NoError(t, err)
			assert.Equal(t, []string{filepath.Join(f.root, ".bin", ".custom-gcl.stamp")}, left, "temp build dir must be cleaned up")
		})
	}

	t.Run("directory at .bin/custom-gcl fails cleanly before building", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		dest := filepath.Join(f.root, ".bin", "custom-gcl")
		require.NoError(t, os.MkdirAll(dest, 0o750))

		res := f.run(t, "golangci-lint.sh", []string{"run"})
		assert.Equal(t, 1, res.code)
		assert.Contains(t, res.stderr, "refusing directory destination")
		assert.Empty(t, f.callsTo(t, "golangci-lint"), "must refuse before running builder")
		entries, err := os.ReadDir(dest)
		require.NoError(t, err)
		assert.Empty(t, entries)
	})

	t.Run("symlink to directory at .bin/custom-gcl fails cleanly before building", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		targetDir := filepath.Join(f.rec, "dir-target")
		require.NoError(t, os.MkdirAll(targetDir, 0o750))
		dest := filepath.Join(f.root, ".bin", "custom-gcl")
		require.NoError(t, os.Symlink(targetDir, dest))

		res := f.run(t, "golangci-lint.sh", []string{"run"})
		assert.Equal(t, 1, res.code)
		assert.Contains(t, res.stderr, "refusing directory destination")
		assert.Empty(t, f.callsTo(t, "golangci-lint"))
		entries, err := os.ReadDir(targetDir)
		require.NoError(t, err)
		assert.Empty(t, entries)
	})

	t.Run("missing .bin/golangci-lint fails cleanly", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		require.NoError(t, os.Remove(filepath.Join(f.root, ".bin", "golangci-lint")))
		res := f.run(t, "golangci-lint.sh", []string{"run"})
		assert.Equal(t, 1, res.code)
		assert.Contains(t, res.stderr, "run make tools")
	})

	t.Run("missing .custom-gcl.yml fails cleanly", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		require.NoError(t, os.Remove(filepath.Join(f.root, ".custom-gcl.yml")))
		res := f.run(t, "golangci-lint.sh", []string{"run"})
		assert.Equal(t, 1, res.code)
		assert.Contains(t, res.stderr, ".custom-gcl.yml is missing")
	})

	t.Run("exec replaces wrapper process with custom-gcl", func(t *testing.T) {
		t.Parallel()
		f := newGolangciFixture(t)
		builder := `#!/bin/sh
dest=""
shift
while [ "$#" -gt 0 ]; do
  case "$1" in --destination) dest="$2"; shift ;; esac
  shift
done
cat >"$dest/custom-gcl" <<'BIN'
#!/bin/sh
printf '%d\n' "$$"
BIN
chmod 0755 "$dest/custom-gcl"
`
		writeFile(t, filepath.Join(f.root, ".bin", "golangci-lint"), builder, 0o700)

		cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", "golangci-lint.sh"), "run") //nolint:gosec // fixture script
		cmd.Env = f.env()
		f.writeTestEnv(t, cmd.Env)
		var out strings.Builder
		cmd.Stdout = &out
		require.NoError(t, cmd.Start())
		pid := cmd.Process.Pid
		require.NoError(t, cmd.Wait())
		assert.Equal(t, strconv.Itoa(pid), strings.TrimSpace(out.String()), "custom-gcl must inherit the wrapper PID via exec")
	})
}
