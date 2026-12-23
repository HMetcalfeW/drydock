package snapshot

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// gitDirs are the only places git is taken from: never PATH and never the folder.
var gitDirs = []string{"/usr/bin", "/opt/homebrew/bin", "/usr/local/bin"}

var gitVersion = regexp.MustCompile(`^git version (\d+)\.(\d+)`)

// gitSettings keep a commit ID the same on every computer: names and modes as they are on disk, the same
// ignore matching on a filesystem that folds case, and the same refusal of names that stand for .git.
// bigFileThreshold bounds memory: git streams a larger file, when it stages and when it checks, instead of
// holding it whole.
var gitSettings = []string{
	"-c", "core.autocrlf=false", "-c", "core.safecrlf=false", "-c", "core.fileMode=true",
	"-c", "core.symlinks=true", "-c", "core.ignoreCase=false", "-c", "core.precomposeUnicode=false",
	"-c", "core.protectHFS=true", "-c", "core.protectNTFS=true", "-c", "core.hooksPath=/dev/null",
	"-c", "core.excludesFile=/dev/null", "-c", "core.attributesFile=/dev/null",
	"-c", "core.bigFileThreshold=1m",
}

// packSettings keep every delta out of the pack, as the store requires: git looks for none, and carries none
// over that a pack of the private repository already holds.
var packSettings = []string{"--window=0", "--no-reuse-delta"}

// attributes goes into the private repository's info/attributes, which outranks every .gitattributes in the
// folder, so no file is converted on the way in.
const attributes = "* -text -ident !working-tree-encoding\n"

type git struct {
	bin, dir string
	env      []string
	// batches says that update-index writes its large files into one pack, which git does from 2.37.
	batches bool
}

// findGit returns the first git in gitDirs that starts and is 2.26 or newer, with an environment built from
// nothing.
func findGit(ctx context.Context, tmp, root string) (*git, error) {
	for _, dir := range gitDirs {
		bin := filepath.Join(dir, "git")
		resolved, err := filepath.EvalSymlinks(bin)
		if err != nil || within(root, resolved) {
			continue
		}
		g := &git{bin: bin, dir: tmp, env: []string{
			"PATH=" + dir + ":/usr/bin:/bin", "HOME=" + tmp, "TMPDIR=" + tmp, "LANG=C", "LC_ALL=C",
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_ATTR_NOSYSTEM=1",
			"GIT_TERMINAL_PROMPT=0", "GIT_DEFAULT_HASH=sha1",
			"GIT_AUTHOR_NAME=drydock snapshot", "GIT_AUTHOR_EMAIL=snapshot@drydock.invalid",
			"GIT_COMMITTER_NAME=drydock snapshot", "GIT_COMMITTER_EMAIL=snapshot@drydock.invalid",
			"GIT_AUTHOR_DATE=@946684800 +0000", "GIT_COMMITTER_DATE=@946684800 +0000",
		}}
		// On macOS /usr/bin/git can be a stub that fails to launch, so a failure tries the next.
		out, err := g.output(ctx, nil, "version")
		if err != nil {
			continue
		}
		if m := gitVersion.FindSubmatch(out); m != nil {
			major, _ := strconv.Atoi(string(m[1]))
			minor, _ := strconv.Atoi(string(m[2]))
			// 2.25 reads "!" rules differently in check-ignore, which changes what goes in.
			if major > 2 || major == 2 && minor >= 26 {
				g.batches = major > 2 || minor >= 37
				return g, nil
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, refuse("no git 2.26 or newer starts in %s", strings.Join(gitDirs, ", "))
}

// open makes a fresh repository in tmp and points git at it with root as the work tree. The folder's own
// .git is never opened.
func (g *git) open(ctx context.Context, tmp, root string) error {
	repo := filepath.Join(tmp, "repo")
	// git init refuses GIT_WORK_TREE, so the variables are set afterwards.
	if _, err := g.output(ctx, nil, "init", "-q", "--template=", repo); err != nil {
		return err
	}
	info := filepath.Join(repo, ".git", "info")
	if err := os.MkdirAll(info, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(info, "attributes"), []byte(attributes), 0o600); err != nil {
		return err
	}
	g.env = append(g.env, "GIT_DIR="+filepath.Join(repo, ".git"), "GIT_WORK_TREE="+root)
	g.dir = root
	return nil
}

func (g *git) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, g.bin, append(slices.Clone(gitSettings), args...)...) //nolint:gosec // a git from gitDirs, with arguments this package builds
	cmd.Env, cmd.Dir, cmd.WaitDelay = g.env, g.dir, time.Second
	return cmd
}

func (g *git) run(ctx context.Context, stdin io.Reader, stdout io.Writer, args ...string) error {
	var stderr bytes.Buffer
	cmd := g.command(ctx, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, &stderr
	if err := cmd.Run(); err != nil {
		name := args[0]
		if name == "-c" {
			name = args[2]
		}
		return fmt.Errorf("git %s failed: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func (g *git) output(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	var out bytes.Buffer
	err := g.run(ctx, stdin, &out, args...)
	return out.Bytes(), err
}

// within reports whether path is below root.
func within(root, path string) bool {
	return strings.HasPrefix(path, root+string(filepath.Separator))
}
