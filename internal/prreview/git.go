package prreview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type gitRepository struct {
	dir        string
	objects    string
	attrSource string
}

func newGitRepository(dir string, hashLength int) (gitRepository, func(), error) {
	if dir == "" {
		return gitRepository{}, nil, errors.New("review repository is required")
	}
	objects, err := gitObjects(dir)
	if err != nil {
		return gitRepository{}, nil, fmt.Errorf("locate review Git objects: %w", err)
	}
	scratch, err := os.MkdirTemp("", "drydock-review-git-")
	if err != nil {
		return gitRepository{}, nil, fmt.Errorf("create isolated Git metadata directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(scratch) }
	format := "sha1"
	if hashLength == 64 {
		format = "sha256"
	}
	// An isolated Git directory keeps repository config includes and worktree attributes out of the read.
	repo := gitRepository{dir: scratch}
	if _, err := repo.run(4096, "init", "--bare", "--quiet", "--template=", "--object-format="+format); err != nil {
		cleanup()
		return gitRepository{}, nil, err
	}
	repo.objects = objects
	return repo, cleanup, nil
}

func gitObjects(repo string) (string, error) {
	dir, err := gitAdminDir(repo)
	if err != nil {
		return "", err
	}
	root, err := openDir(dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	target, err := readRegular(root, "commondir", 4096, false)
	switch {
	case err == nil:
		dir, err = adminPath(joinAdminPath(dir, string(target)))
		if err != nil {
			return "", err
		}
	case !errors.Is(err, os.ErrNotExist):
		return "", err
	}
	objects, err := existingDir(filepath.Join(dir, "objects"))
	if err != nil {
		return "", err
	}
	info, err := os.Stat(objects)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("the Git object store must be a directory")
	}
	return objects, nil
}

func gitAdminDir(dir string) (string, error) {
	resolved, err := adminPath(dir)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(filepath.Join(resolved, ".git"))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return resolved, nil
	case err != nil:
		return "", err
	case info.IsDir():
		return filepath.Join(resolved, ".git"), nil
	case !info.Mode().IsRegular():
		return "", errors.New(".git must be a directory or a regular worktree pointer")
	}
	root, err := openDir(resolved)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	pointer, err := readRegular(root, ".git", 4096, false)
	if err != nil {
		return "", err
	}
	value, valid := strings.CutPrefix(string(pointer), "gitdir: ")
	if !valid {
		return "", errors.New("invalid Git worktree pointer")
	}
	return adminPath(joinAdminPath(resolved, value))
}

func adminPath(dir string) (string, error) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	// sensitivePath refuses any .git component, but a linked worktree's gitdir and commondir normally pass
	// through one, so mask it for this check.
	pathForCheck := strings.ReplaceAll(filepath.ToSlash(absolute)+"/", "/.git/", "/git/")
	if sensitivePath(pathForCheck) {
		return "", errors.New("invalid Git administration path")
	}
	return existingDir(absolute)
}

func joinAdminPath(dir, target string) string {
	name := strings.TrimSpace(target)
	if filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(dir, name)
}

func (g gitRepository) requireCommit(object string) error {
	output, err := g.run(32, "cat-file", "-t", object)
	if err != nil {
		return fmt.Errorf("read commit %s: %w", object, err)
	}
	if string(output) != "commit\n" {
		return fmt.Errorf("object %s is not a commit", object)
	}
	return nil
}

func (g gitRepository) treeBlobs(commit string, paths []string) (map[string]string, error) {
	args := append([]string{"-z", "--full-tree", commit, "--"}, paths...)
	listing, err := g.run(maxPaths*(maxPathBytes+128), "ls-tree", args...)
	if err != nil {
		return nil, err
	}
	blobs := make(map[string]string, len(paths))
	for len(listing) > 0 {
		row, rest, terminated := bytes.Cut(listing, []byte{0})
		metadata, name, delimited := bytes.Cut(row, []byte{'\t'})
		fields := strings.Fields(string(metadata))
		if !terminated || !delimited || len(fields) != 3 || !slices.Contains(paths, string(name)) {
			return nil, errors.New("unexpected Git tree entry")
		}
		if (fields[0] != "100644" && fields[0] != "100755") || fields[1] != "blob" {
			return nil, fmt.Errorf("selected path %q in %s is not a regular file", string(name), commit)
		}
		if len(fields[2]) != len(commit) || !lowerHex(fields[2]) {
			return nil, errors.New("invalid Git tree object ID")
		}
		blobs[string(name)] = fields[2]
		listing = rest
	}
	return blobs, nil
}

func (g gitRepository) readTextBlob(object, name string, remaining *int) ([]byte, error) {
	output, err := g.run(32, "cat-file", "-s", object)
	if err != nil {
		return nil, fmt.Errorf("measure selected path %q: %w", name, err)
	}
	size, err := strconv.Atoi(strings.TrimSpace(string(output)))
	if err != nil || size < 0 {
		return nil, fmt.Errorf("invalid Git object size for selected path %q", name)
	}
	if size > maxBlobBytes || size > *remaining {
		return nil, fmt.Errorf("selected path %q exceeds the review file or total source byte limit", name)
	}
	data, err := g.run(size, "cat-file", "blob", object)
	if err != nil {
		return nil, fmt.Errorf("read selected path %q: %w", name, err)
	}
	if len(data) != size || !plainText(string(data)) {
		return nil, fmt.Errorf("selected path %q must contain plain UTF-8 text", name)
	}
	if containsPrivateKey(data) {
		return nil, fmt.Errorf("selected path %q contains private key material", name)
	}
	*remaining -= size
	return data, nil
}

func (g gitRepository) diff(base, head string, paths []string) (string, error) {
	g.attrSource = head
	args := []string{"--no-ext-diff", "--no-textconv", "--full-index",
		"--no-renames", "--no-color", "--no-relative", "--no-indent-heuristic", "--diff-algorithm=myers",
		"--src-prefix=a/", "--dst-prefix=b/", "--unified=3", "--inter-hunk-context=0", "--text",
		"-O" + os.DevNull, base, head, "--"}
	data, err := g.run(maxDiffBytes, "diff", append(args, paths...)...)
	return string(data), err
}

func (g gitRepository) run(limit int, operation string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	opts := []string{"--no-replace-objects", "--literal-pathspecs", "-c", "core.attributesFile=" + os.DevNull,
		"-c", "core.fsmonitor=false", "-c", "protocol.allow=never"}
	opts = append(opts, operation)
	cmd := exec.CommandContext(ctx, "git", append(opts, args...)...) //nolint:gosec // Only local Git operations with validated object IDs and literal paths.
	cmd.Dir = g.dir
	cmd.Env = []string{"LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_ATTR_NOSYSTEM=1", "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0"}
	if g.objects != "" {
		cmd.Env = append(cmd.Env, "GIT_OBJECT_DIRECTORY="+g.objects)
	}
	if g.attrSource != "" {
		cmd.Env = append(cmd.Env, "GIT_ATTR_SOURCE="+g.attrSource)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("open git %s output: %w", operation, err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start git %s: %w", operation, err)
	}
	data, readErr := io.ReadAll(io.LimitReader(stdout, int64(limit)+1))
	if readErr != nil || len(data) > limit {
		cancel()
	}
	waitErr := cmd.Wait()
	switch {
	case len(data) > limit:
		return nil, fmt.Errorf("git %s exceeded the %d byte limit", operation, limit)
	case readErr != nil:
		return nil, fmt.Errorf("read git %s: %w", operation, readErr)
	case ctx.Err() != nil:
		return nil, fmt.Errorf("git %s: %w", operation, ctx.Err())
	case waitErr != nil:
		return nil, fmt.Errorf("git %s failed: %w", operation, waitErr)
	default:
		return data, nil
	}
}
