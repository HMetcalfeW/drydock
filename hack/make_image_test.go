package hack_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockImageSources are tracked files at the four paths the Dockerfile copies.
var mockImageSources = []string{"go.mod", "go.sum", "cmd/mock-llm/main.go", "internal/mockllm/server.go"}

// imageFixture is a make fixture that is a git work tree with the mock image's sources tracked, and with
// stubs for docker and kind.
func imageFixture(t *testing.T) *fixture {
	t.Helper()
	f := makeFixture(t)
	f.gitInit(t)
	f.write(t, ".gitignore", "*.local.go\n")
	for _, path := range mockImageSources {
		f.write(t, path, "tracked\n")
	}
	argv := append([]string{"-C", f.root, "add", "--", ".gitignore"}, mockImageSources...)
	out, err := exec.CommandContext(t.Context(), "git", argv...).CombinedOutput() //nolint:gosec // fixed tool, fixture directory
	require.NoError(t, err, string(out))
	f.binRecorder(t, "kind")
	f.stub(t, "docker", `[ "$1" != version ] || echo arm64`)
	f.stubSnapshotCheck(t, "")
	return f
}

// stubSnapshotCheck stands in for hack/check-snapshot-image.sh, which `make image` runs. It records its call and
// runs body; check_snapshot_image_test.go tests the script itself.
func (f *fixture) stubSnapshotCheck(t *testing.T, body string) {
	t.Helper()
	writeFile(t, filepath.Join(f.root, "hack", "check-snapshot-image.sh"),
		"#!/bin/sh\nREC='"+f.rec+"'\n. \"$REC/rec.sh\"\nrecord \"$@\"\n"+body+"\n", 0o700)
}

func TestMakeImageChecksItsSources(t *testing.T) {
	t.Parallel()
	targets := []string{"image", "image-load"}
	refused := []struct{ name, path string }{
		{"an untracked file in the command", "cmd/mock-llm/extra.go"},
		{"an untracked file in the package", "internal/mockllm/extra.go"},
		{"an untracked file in a new directory of the package", "internal/mockllm/sub/extra.go"},
		{"an ignored file in the package", "internal/mockllm/extra.local.go"},
	}
	accepted := []struct{ name, path, content string }{
		{"a clean tree", "", ""},
		{"a modified tracked file", "internal/mockllm/server.go", "changed\n"},
		{"an untracked file the image is not built from", "cmd/other/main.go", "untracked\n"},
	}
	for _, target := range targets {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			for _, tc := range refused {
				t.Run("refuses "+tc.name, func(t *testing.T) {
					t.Parallel()
					f := imageFixture(t)
					f.write(t, tc.path, "untracked\n")
					res := f.make(t, target)
					assert.NotEqual(t, 0, res.code)
					assert.Contains(t, res.stderr, "the mock LLM image's sources hold files git does not track")
					assert.Contains(t, res.stderr, tc.path)
					assert.Empty(t, f.callsTo(t, "docker"))
					assert.Empty(t, f.callsTo(t, "kind"))
					assert.Empty(t, f.callsTo(t, "check-snapshot-image.sh"))
				})
			}
			for _, tc := range accepted {
				t.Run("builds with "+tc.name, func(t *testing.T) {
					t.Parallel()
					f := imageFixture(t)
					if tc.path != "" {
						f.write(t, tc.path, tc.content)
					}
					res := f.make(t, target)
					require.Equal(t, 0, res.code, res.stderr)
					assert.NotEmpty(t, f.callsTo(t, "docker"))
				})
			}
			t.Run("refuses a directory that is no git work tree", func(t *testing.T) {
				t.Parallel()
				f := imageFixture(t)
				require.NoError(t, os.RemoveAll(filepath.Join(f.root, ".git")))
				res := f.make(t, target)
				assert.NotEqual(t, 0, res.code)
				assert.Contains(t, res.stderr, "git cannot list the files the mock LLM image builds from")
				assert.Empty(t, f.callsTo(t, "docker"))
			})
		})
	}
}
