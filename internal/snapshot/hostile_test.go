package snapshot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHostile_GitDirectoryRunsNothing(t *testing.T) {
	root := folder(t, map[string]string{"a": "x\n", ".gitattributes": "* filter=evil diff=evil\n"})
	gitIn(t, root, "init", "-q")
	marker := filepath.Join(t.TempDir(), "ran")
	trap := "#!/bin/sh\necho x >>" + marker + "\ncat\n"
	write(t, root, map[string]string{
		".git/trap": trap, ".git/hooks/pre-commit": trap, ".git/hooks/post-index-change": trap,
		".git/hooks/reference-transaction": trap, ".git/hooks/fsmonitor-watchman": trap,
		".git/included": "[filter \"evil\"]\n\tclean = " + filepath.Join(root, ".git/trap") + "\n",
		".git/config": "[core]\n\trepositoryformatversion = 0\n\tfsmonitor = " + filepath.Join(root, ".git/trap") +
			"\n\thooksPath = " + filepath.Join(root, ".git/hooks") + "\n[include]\n\tpath = included\n",
	})
	for _, name := range []string{"trap", "hooks/pre-commit", "hooks/post-index-change", "hooks/reference-transaction", "hooks/fsmonitor-watchman"} {
		require.NoError(t, os.Chmod(filepath.Join(root, ".git", name), 0o700)) //nolint:gosec // the trap has to be runnable
	}
	// The trap is live: the folder's own git runs it.
	gitIn(t, root, "add", "a")
	require.FileExists(t, marker)
	require.NoError(t, os.Remove(marker))

	s := take(t, root)
	_, err := s.pack(t.Context())
	require.NoError(t, err)
	assert.NoFileExists(t, marker)
	assert.Equal(t, []string{".gitattributes", "a"}, paths(s))
}

func TestHostile_LinkToAFileOutside(t *testing.T) {
	content := "content that must stay on this computer\n"
	outside := folder(t, map[string]string{"key": content, "dir/deeper": content})
	root := folder(t, map[string]string{"a": "x"})
	require.NoError(t, os.Symlink(filepath.Join(outside, "key"), filepath.Join(root, "file-link")))
	require.NoError(t, os.Symlink(filepath.Join(outside, "dir"), filepath.Join(root, "dir-link")))

	s := take(t, root)
	objects, err := s.git.output(t.Context(), nil, "cat-file", "--batch-all-objects", "--batch")
	require.NoError(t, err)
	assert.NotContains(t, string(objects), "stay on this computer")
	assert.Equal(t, map[string]string{"a": "100644", "file-link": "120000", "dir-link": "120000"}, tree(t, s))
	assert.Equal(t, filepath.Join(outside, "key"), blob(t, s, "file-link"))
}

func TestHostile_FIFOsDoNotBlock(t *testing.T) {
	root := folder(t, map[string]string{"a": "x", "nested/.git/objects/x": "x", "sub/b": "x"})
	for _, name := range []string{"pipe", "sub/pipe", "nested/.git/HEAD"} {
		require.NoError(t, syscall.Mkfifo(filepath.Join(root, name), 0o600))
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	s, err := Take(ctx, root, options())
	require.NoError(t, err)
	require.NoError(t, ctx.Err())
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	assert.Equal(t, []string{"a", "sub/b"}, paths(s))
	assert.Equal(t, []string{"pipe", "sub/pipe"}, s.special)
}

func TestHostile_NestedRepositoriesAndSubmodules(t *testing.T) {
	root := folder(t, map[string]string{
		"a": "x", "committed/f": "x", "unborn/f": "x", "deep/er/repo/f": "x",
		"submodule/.git": "gitdir: ../../modules/submodule\n", "submodule/f": "x",
		"cased/.GIT/HEAD": "x", "cased/f": "x",
	})
	for _, dir := range []string{"committed", "unborn", "deep/er/repo"} {
		gitIn(t, filepath.Join(root, dir), "init", "-q")
	}
	gitIn(t, filepath.Join(root, "committed"), "add", "f")
	gitIn(t, filepath.Join(root, "committed"), "commit", "-q", "-m", "one")

	s := take(t, root)
	assert.Equal(t, []string{"a"}, paths(s))
	assert.Equal(t, []string{"cased", "committed", "deep/er/repo", "submodule", "unborn"}, s.nested)
}

func TestHostile_NamesCannotForgeTheSummary(t *testing.T) {
	name := "a\nsecret scan: no hit\x1b[31m\u202ecod.exe"
	root := folder(t, map[string]string{name: "x", ".gitignore": "ig*\n", "ig\nnored": "x", "ta\tb": "x"})
	require.NoError(t, os.Symlink("../\x1b]0;title\a", filepath.Join(root, "l\rink")))
	require.NoError(t, syscall.Mkfifo(filepath.Join(root, "p\nipe"), 0o600))
	s := take(t, root)
	assert.Equal(t, "x", blob(t, s, name))
	got := s.Summary()
	for _, raw := range []string{"\x1b", "\u202e", "\r", "\a", "\t", "a\nsecret", "ig\nnored", "p\nipe"} {
		assert.NotContains(t, got, raw)
	}
	assert.Contains(t, got, `"a\nsecret scan: no hit\x1b[31m\u202ecod.exe"`)
	assert.Contains(t, got, `"l\rink" -> "../\x1b]0;title\a"`)
	assert.Equal(t, 1, strings.Count(got, "\nsecret scan: "))
}
