package hack_test

// Claude Code reads the repository's skills from .claude/skills and Codex reads them from .agents/skills.
// These tests keep the two copies identical.

import (
	"bytes"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	claudeSkills = ".claude/skills"
	agentsSkills = ".agents/skills"
)

// skillFiles is the content of each file that git tracks under dir, a slash path under root, keyed by its path
// inside dir. It asks git, so a local skill that nobody added is not a skill of the repository.
func skillFiles(t *testing.T, root, dir string) map[string]string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "-C", root, "ls-files", "-z", "--", dir) //nolint:gosec // fixed tool, repository directory
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, "git ls-files in %s: %s", root, stderr.String())

	files := map[string]string{}
	for _, rel := range strings.Split(string(out), "\x00") {
		if rel == "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel))) //nolint:gosec // a repository file
		require.NoError(t, err)
		files[strings.TrimPrefix(rel, dir+"/")] = string(data)
	}
	return files
}

// skillCopyProblems says which files of the two skill directories have no copy or a different one.
func skillCopyProblems(claude, agents map[string]string) []string {
	names := slices.AppendSeq(slices.Collect(maps.Keys(claude)), maps.Keys(agents))
	slices.Sort(names)
	var problems []string
	for _, name := range slices.Compact(names) {
		first, inClaude := claude[name]
		second, inAgents := agents[name]
		switch {
		case !inAgents:
			problems = append(problems, path.Join(claudeSkills, name)+" has no copy in "+agentsSkills)
		case !inClaude:
			problems = append(problems, path.Join(agentsSkills, name)+" has no copy in "+claudeSkills)
		case first != second:
			problems = append(problems, path.Join(claudeSkills, name)+" differs from "+path.Join(agentsSkills, name))
		}
	}
	return problems
}

func TestSkillCopiesAreIdentical(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	if skipOutsideCheckout(root, os.Getenv("CI")) != "" {
		t.Skip("not a git checkout: git cannot say which skill files the repository holds")
	}
	claude := skillFiles(t, root, claudeSkills)
	require.NotEmpty(t, claude, "git tracks no files to check in %s", claudeSkills)

	assert.Empty(t, skillCopyProblems(claude, skillFiles(t, root, agentsSkills)), "edit both copies of a skill together")
}

func TestSkillCopyCheck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		tracked   map[string]string
		untracked map[string]string
		want      []string
	}{
		{
			name:    "identical copies",
			tracked: map[string]string{".claude/skills/a/SKILL.md": "a\n", ".agents/skills/a/SKILL.md": "a\n"},
		},
		{
			name:    "copies that differ by one byte",
			tracked: map[string]string{".claude/skills/a/SKILL.md": "a\n", ".agents/skills/a/SKILL.md": "a \n"},
			want:    []string{".claude/skills/a/SKILL.md differs from .agents/skills/a/SKILL.md"},
		},
		{
			name: "a supporting file that differs",
			tracked: map[string]string{
				".claude/skills/a/SKILL.md": "a\n", ".agents/skills/a/SKILL.md": "a\n",
				".claude/skills/a/ref/x.md": "x\n", ".agents/skills/a/ref/x.md": "y\n",
			},
			want: []string{".claude/skills/a/ref/x.md differs from .agents/skills/a/ref/x.md"},
		},
		{
			name:    "a skill only for Claude Code",
			tracked: map[string]string{".claude/skills/a/SKILL.md": "a\n"},
			want:    []string{".claude/skills/a/SKILL.md has no copy in .agents/skills"},
		},
		{
			name:    "a skill only for Codex",
			tracked: map[string]string{".agents/skills/a/SKILL.md": "a\n"},
			want:    []string{".agents/skills/a/SKILL.md has no copy in .claude/skills"},
		},
		{
			name:    "the same text under another name",
			tracked: map[string]string{".claude/skills/a/SKILL.md": "a\n", ".agents/skills/b/SKILL.md": "a\n"},
			want: []string{
				".claude/skills/a/SKILL.md has no copy in .agents/skills",
				".agents/skills/b/SKILL.md has no copy in .claude/skills",
			},
		},
		{
			name:      "an untracked local skill",
			tracked:   map[string]string{".claude/skills/a/SKILL.md": "a\n", ".agents/skills/a/SKILL.md": "a\n"},
			untracked: map[string]string{".claude/skills/mine/SKILL.md": "mine\n"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := t.TempDir()
			gitIn(t, repo, "init", "-q")
			for rel, content := range tc.tracked {
				writeFile(t, filepath.Join(repo, filepath.FromSlash(rel)), content, 0o600)
				// -f: a global ignore file may list .claude or .agents.
				gitIn(t, repo, "add", "-f", rel)
			}
			for rel, content := range tc.untracked {
				writeFile(t, filepath.Join(repo, filepath.FromSlash(rel)), content, 0o600)
			}

			got := skillCopyProblems(skillFiles(t, repo, claudeSkills), skillFiles(t, repo, agentsSkills))
			assert.Equal(t, tc.want, got)
		})
	}
}
