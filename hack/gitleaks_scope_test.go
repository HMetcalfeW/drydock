package hack_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	historyConfig = ".gitleaks.toml"
	treeConfig    = ".gitleaks-dir.toml"
)

type gitleaksHit struct {
	RuleID string
	File   string
}

// gitleaksScope is a git repository of its own that holds copies of the repository's gitleaks configs.
type gitleaksScope struct {
	bin, root, home string
}

func newGitleaksScope(t *testing.T) *gitleaksScope {
	t.Helper()
	repo := repoRoot(t)
	bin := filepath.Join(repo, ".bin", "gitleaks")
	if _, err := os.Stat(bin); err != nil {
		t.Skip("pinned gitleaks is missing; run make tools")
	}
	s := &gitleaksScope{bin: bin, root: t.TempDir(), home: t.TempDir()}
	for _, name := range []string{historyConfig, treeConfig} {
		copyFile(t, filepath.Join(repo, name), filepath.Join(s.root, name), 0o600)
	}
	s.git(t, "init", "-q")
	return s
}

// env keeps the user's git configuration out of the test's git and of the one gitleaks starts.
func (s *gitleaksScope) env() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + s.home, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
}

func (s *gitleaksScope) git(t *testing.T, args ...string) {
	t.Helper()
	argv := append([]string{"-C", s.root, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.CommandContext(t.Context(), "git", argv...) //nolint:gosec // fixed tool, test arguments
	cmd.Env = s.env()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}

// scan runs gitleaks MODE with CONFIG from the repository root, as make lint does.
func (s *gitleaksScope) scan(t *testing.T, mode, config string) []gitleaksHit {
	t.Helper()
	report := filepath.Join(t.TempDir(), "report.json")
	cmd := exec.CommandContext(t.Context(), s.bin, mode, "--config", config, "--no-banner", "--redact", //nolint:gosec // pinned tool, test arguments
		"--report-format", "json", "--report-path", report, ".")
	cmd.Dir = s.root
	cmd.Env = s.env()
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatalf("gitleaks: %v\n%s", err, out)
	}
	data, readErr := os.ReadFile(report) //nolint:gosec // temp dir
	require.NoError(t, readErr, string(out))
	var hits []gitleaksHit
	require.NoError(t, json.Unmarshal(data, &hits), string(data))
	return hits
}

func hitFiles(hits []gitleaksHit) []string {
	var files []string
	for _, h := range hits {
		files = append(files, h.File)
	}
	slices.Sort(files)
	return slices.Compact(files)
}

// syntheticHex is 64 hex digits made at run time, so no key shape is in the tree.
func syntheticHex() string {
	sum := sha256.Sum256([]byte("drydock synthetic value"))
	return hex.EncodeToString(sum[:])
}

// syntheticToken is a line with the shape of a GitHub token.
func syntheticToken() string {
	return "token: " + strings.Join([]string{"gh", "p_"}, "") + syntheticHex()[:36] + "\n"
}

var localStatePaths = []string{
	".bin/settings",
	".cache/entry",
	".kube/config",
	"infra/kind/.terraform/environment",
	"terraform.tfstate",
	"infra/kind/terraform.tfstate.backup",
}

func TestGitleaksScopeOfLocalState(t *testing.T) {
	t.Parallel()
	s := newGitleaksScope(t)
	for _, path := range localStatePaths {
		writeFile(t, filepath.Join(s.root, path), syntheticToken(), 0o600)
	}

	t.Run("the working tree scan is quiet about untracked local state", func(t *testing.T) {
		assert.Empty(t, s.scan(t, "dir", treeConfig))
	})
	t.Run("the working tree scan reports any other untracked file", func(t *testing.T) {
		other := filepath.Join(s.root, "notes", "plain.txt")
		writeFile(t, other, syntheticToken(), 0o600)
		defer func() { require.NoError(t, os.Remove(other)) }()
		assert.Equal(t, []string{"notes/plain.txt"}, hitFiles(s.scan(t, "dir", treeConfig)))
	})

	s.git(t, append([]string{"add", "-f", "--", historyConfig, treeConfig}, localStatePaths...)...)
	s.git(t, "commit", "-q", "-m", "add local state")
	history := hitFiles(s.scan(t, "git", historyConfig))
	for _, path := range localStatePaths {
		t.Run("the history scan reports a committed "+path, func(t *testing.T) {
			assert.Contains(t, history, path)
		})
	}
	t.Run("the history scan reports nothing else", func(t *testing.T) {
		assert.Len(t, history, len(localStatePaths))
	})
}

func TestGitleaksScopeAllowlistsHoldInBothScans(t *testing.T) {
	t.Parallel()
	const tag = "iamPrincipal/drydock"
	const testFile = "infra/aws/bedrock/tests/filter.tftest.hcl"
	digestLine := "GATEWAY_API_SHA256=" + syntheticHex() + "\n"
	tagLine := func(value string) string { return "variables {\n  cost_tag_key = \"" + value + "\"\n}\n" }
	account := strings.Repeat("7", 12)

	cases := []struct {
		name, path, content, rule string // rule is empty for a file no scan reports
	}{
		{"the manifest digest in versions.env", "install/versions.env", digestLine, ""},
		{"the same line in another file", "install/other.env", digestLine, "generic-api-key"},
		{"the tag key in a module test", testFile, tagLine(tag), ""},
		{"the tag key elsewhere", "docs/example.hcl", tagLine(tag), "generic-api-key"},
		{"another key in a module test", testFile, tagLine("q8Zk3vLw0pXr7NtB" + "2yHd9sFa"), "generic-api-key"},
		{"a built-in rule", "notes.txt", syntheticToken(), "github-pat"},
		{"a drydock rule", "role.txt", "arn:aws:iam::" + account + ":role/x\n", "drydock-aws-arn-account"},
	}
	scans := []struct{ mode, config string }{{"git", historyConfig}, {"dir", treeConfig}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newGitleaksScope(t)
			writeFile(t, filepath.Join(s.root, tc.path), tc.content, 0o600)
			s.git(t, "add", "-f", "--", tc.path)
			s.git(t, "commit", "-q", "-m", "add a file")
			for _, scan := range scans {
				t.Run("gitleaks "+scan.mode, func(t *testing.T) {
					hits := s.scan(t, scan.mode, scan.config)
					if tc.rule == "" {
						assert.Empty(t, hits)
						return
					}
					assert.Equal(t, []gitleaksHit{{RuleID: tc.rule, File: tc.path}}, hits)
				})
			}
		})
	}
}

func TestGitleaksScopeOfMakeLint(t *testing.T) {
	t.Parallel()
	makefile := readRepoFile(t, "Makefile")
	cases := []struct{ name, mode, config string }{
		{"the working tree scan", "dir", treeConfig},
		{"the history scan", "git", historyConfig},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, 1, strings.Count(makefile, "gitleaks "+tc.mode+" "), "one gitleaks %s call", tc.mode)
			assert.Contains(t, makefile, "gitleaks "+tc.mode+" --config "+tc.config+" ")
		})
	}
}
