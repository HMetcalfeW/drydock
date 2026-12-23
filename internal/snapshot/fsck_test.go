package snapshot

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fsckRefusal is the refusal that Take answers for root.
func fsckRefusal(t *testing.T, root string) error {
	t.Helper()
	s, err := Take(t.Context(), root, options())
	require.Nil(t, s)
	var refusal *Refusal
	require.ErrorAs(t, err, &refusal)
	return err
}

func TestTake_FsckRefuses(t *testing.T) {
	longLine := strings.Repeat("a", 3000) + " text\n"
	badURL := "[submodule \"x\"]\n\tpath = x\n\turl = -u./evil\n"
	for _, tc := range []struct {
		name, path, content, check string
	}{
		{"a long attributes line", ".gitattributes", longLine, "gitattributesLineLength"},
		{"an attributes file over the store's threshold", "d/.gitattributes", strings.Repeat("*.x text\n", 200_000), "gitattributesLarge"},
		{"a bad submodule URL at depth", "a/b/c/.gitmodules", badURL, "gitmodulesUrl"},
		{"a name in another capitalisation", "d/.GitModules", badURL, "gitmodulesUrl"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := privateTMPDIR(t)
			root := folder(t, map[string]string{"keep": "x", tc.path: tc.content})
			err := fsckRefusal(t, root)
			assert.Equal(t, "git's fsck fails, as the gateway's check would, for \""+tc.path+"\" ("+tc.check+
				"); fix each file, or leave it out with --exclude PATH", err.Error(), "no text of git's")
			requireEmpty(t, tmp)
			assert.Equal(t, []string{"keep"}, paths(take(t, root, tc.path)))
		})
	}

	t.Run("files that pass", func(t *testing.T) {
		take(t, folder(t, map[string]string{
			".gitattributes": strings.Repeat("a", 2000) + " text\n",
			"d/.gitmodules":  "[submodule \"x\"]\n\tpath = x\n\turl = https://example.invalid/x\n",
			"notes":          longLine,
		}))
	})
	t.Run("every file is named, to a limit", func(t *testing.T) {
		files := map[string]string{"z/.gitattributes": longLine}
		for i := range 52 {
			files["m"+strconv.Itoa(100+i)+"/.gitmodules"] = badURL
		}
		err := fsckRefusal(t, folder(t, files))
		assert.Contains(t, err.Error(), `"m100/.gitmodules" (gitmodulesUrl), "m101/.gitmodules" (gitmodulesUrl), `)
		assert.Contains(t, err.Error(), `"m149/.gitmodules" (gitmodulesUrl) and 3 more; fix each file`)
		assert.NotContains(t, err.Error(), "m150")
	})
}

func TestFsck_Failures(t *testing.T) {
	t.Parallel()
	root := folder(t, map[string]string{".gitattributes": strings.Repeat("a", 3000) + "\n"})
	tmp := t.TempDir()
	g, err := findGit(t.Context(), tmp, root)
	require.NoError(t, err)
	require.NoError(t, g.open(t.Context(), tmp, root))
	files := []entry{{path: ".gitattributes", mode: 0o600}}
	commit, err := g.commit(t.Context(), files)
	require.NoError(t, err)

	err = g.fsck(t.Context(), commit, nil)
	require.ErrorContains(t, err, "for a directory (gitattributesLineLength);")

	// A check that fails without a finding says so, with none of git's text.
	clean := folder(t, map[string]string{"a": "x"})
	require.NoError(t, g.open(t.Context(), t.TempDir(), clean))
	err = g.fsck(t.Context(), strings.Repeat("0", 40), files)
	require.ErrorContains(t, err, "git fsck of the snapshot failed: exit status")
	var refusal *Refusal
	assert.NotErrorAs(t, err, &refusal)
}
