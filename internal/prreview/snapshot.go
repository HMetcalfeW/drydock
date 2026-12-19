// Package prreview prepares and validates an immutable pull request review input.
package prreview

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	maxPaths         = 16
	maxPathBytes     = 256
	maxCriteriaBytes = 16 << 10
	maxBlobBytes     = 64 << 10
	maxSourceBytes   = 192 << 10
	maxDiffBytes     = 128 << 10
	maxPromptBytes   = 256 << 10
)

var errConfigPath = errors.New("selected paths must not be in a .config/drydock directory")

// Snapshot retains the commits and HEAD line counts that define valid finding anchors.
type Snapshot struct {
	Base  string         `json:"base"`
	Head  string         `json:"head"`
	Paths map[string]int `json:"paths"`

	prompt string
}

type headFile struct {
	Path  string `json:"path"`
	Lines string `json:"numbered_lines"`
}

type reviewInput struct {
	Base     string     `json:"base"`
	Head     string     `json:"head"`
	Criteria string     `json:"criteria"`
	Diff     string     `json:"diff"`
	Files    []headFile `json:"head_files"`
}

// Prepare freezes selected Git commit objects and local criteria into one bounded prompt.
func Prepare(repo, base, head, criteriaFile string, paths []string) (Snapshot, error) {
	if err := validateCommits(base, head); err != nil {
		return Snapshot{}, err
	}
	paths, err := selectPaths(paths)
	if err != nil {
		return Snapshot{}, err
	}
	if err := rejectConfigRoot(repo, paths); err != nil {
		return Snapshot{}, err
	}
	repoGit, cleanup, err := newGitRepository(repo, len(base))
	if err != nil {
		return Snapshot{}, err
	}
	defer cleanup()
	for _, object := range []string{base, head} {
		if err := repoGit.requireCommit(object); err != nil {
			return Snapshot{}, err
		}
	}
	criteria, err := readCriteria(criteriaFile)
	if err != nil {
		return Snapshot{}, err
	}
	return prepareSnapshot(repoGit, base, head, criteria, paths)
}

func prepareSnapshot(git gitRepository, base, head, criteria string, paths []string) (Snapshot, error) {
	baseEntries, err := git.treeBlobs(base, paths)
	if err != nil {
		return Snapshot{}, err
	}
	headEntries, err := git.treeBlobs(head, paths)
	if err != nil {
		return Snapshot{}, err
	}
	snapshot := Snapshot{Base: base, Head: head, Paths: make(map[string]int, len(paths))}
	input := reviewInput{Base: base, Head: head, Criteria: criteria, Files: make([]headFile, 0, len(paths))}
	remaining := maxSourceBytes
	for _, name := range paths {
		headBlob, found := headEntries[name]
		if !found {
			return Snapshot{}, fmt.Errorf("selected path %q is absent from HEAD", name)
		}
		if baseBlob, found := baseEntries[name]; found && baseBlob != headBlob {
			if _, err := git.readTextBlob(baseBlob, name, &remaining); err != nil {
				return Snapshot{}, err
			}
		}
		headText, err := git.readTextBlob(headBlob, name, &remaining)
		if err != nil {
			return Snapshot{}, err
		}
		lineCount, lines := numberLines(headText)
		snapshot.Paths[name] = lineCount
		input.Files = append(input.Files, headFile{Path: name, Lines: lines})
	}
	diff, err := git.diff(base, head, paths)
	if err != nil {
		return Snapshot{}, err
	}
	input.Diff = diff
	snapshot.prompt, err = makePrompt(input)
	return snapshot, err
}

func selectPaths(paths []string) ([]string, error) {
	if len(paths) == 0 || len(paths) > maxPaths {
		return nil, fmt.Errorf("select between 1 and %d explicit paths", maxPaths)
	}
	selected := slices.Clone(paths)
	slices.Sort(selected)
	for i, name := range selected {
		if !safeGitPath(name) {
			return nil, errors.New("selected paths must be safe repo-relative file paths")
		}
		if drydockConfigPath(name) {
			return nil, errConfigPath
		}
		if i > 0 && selected[i-1] == name {
			return nil, fmt.Errorf("selected path %q is repeated", name)
		}
	}
	return selected, nil
}

// rejectConfigRoot refuses selected paths whose location on disk lies in a .config/drydock directory
// even though the repo-relative name does not show it. It tests the repository argument and the
// working tree of the repository the objects come from, which differ when the argument is a Git
// administration directory or a linked worktree.
func rejectConfigRoot(repo string, paths []string) error {
	if repo == "" {
		return nil
	}
	roots, err := spellings(repo)
	if err != nil {
		return err
	}
	if configPathUnder(roots, paths) {
		return errConfigPath
	}
	objects, err := gitObjects(repo)
	if err != nil {
		return fmt.Errorf("locate review Git objects: %w", err)
	}
	// objects is <git dir>/objects. Whatever the git dir is called, the directory that holds it is the
	// nearest candidate for a working tree: a bare repository has none, so refusing there is only
	// conservative, whereas trusting the name would let a differently named git dir skip the check.
	gitDir := filepath.Dir(objects)
	for _, dir := range []string{gitDir, filepath.Dir(gitDir)} {
		roots, err = spellings(dir)
		if err != nil {
			return err
		}
		if configPathUnder(roots, paths) {
			return errConfigPath
		}
	}
	return nil
}

func configPathUnder(roots, paths []string) bool {
	for _, name := range paths {
		for _, root := range roots {
			if drydockConfigPath(filepath.ToSlash(filepath.Join(root, name))) {
				return true
			}
		}
	}
	return false
}

// spellings returns the absolute, symlink-resolved and filesystem-reported spellings of a directory.
func spellings(dir string) ([]string, error) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve review repository: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return nil, fmt.Errorf("resolve review repository: %w", err)
	}
	roots := []string{absolute, resolved}
	reported, err := filesystemPath(resolved)
	if err != nil {
		return nil, fmt.Errorf("resolve review repository: %w", err)
	}
	if reported != "" {
		roots = append(roots, reported)
	}
	return roots, nil
}

// filesystemPath returns the path the filesystem reports for a directory, or "" where it does not
// fold names.
func filesystemPath(dir string) (string, error) {
	file, err := openDir(dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	return resolvedPath(file)
}

func validateCommits(base, head string) error {
	if (len(base) != 40 && len(base) != 64) || len(base) != len(head) ||
		!lowerHex(base) || !lowerHex(head) {
		return errors.New("base and head must be full lowercase Git commit SHAs")
	}
	return nil
}

func lowerHex(value string) bool {
	return strings.Trim(value, "0123456789abcdef") == ""
}

func numberLines(data []byte) (int, string) {
	var numbered strings.Builder
	lines := 0
	for len(data) > 0 {
		line, rest, _ := bytes.Cut(data, []byte{'\n'})
		lines++
		numbered.WriteString(strconv.Itoa(lines))
		numbered.WriteString(" | ")
		numbered.Write(line)
		numbered.WriteByte('\n')
		data = rest
	}
	return lines, numbered.String()
}

func makePrompt(input reviewInput) (string, error) {
	data, err := json.Marshal(input)
	if err != nil {
		return "", fmt.Errorf("encode review input: %w", err)
	}
	if len(data) > maxPromptBytes {
		return "", fmt.Errorf("review prompt exceeds %d bytes", maxPromptBytes)
	}
	return string(data), nil
}

// Prompt returns the exact outbound prompt for a freshly prepared snapshot.
func (s Snapshot) Prompt() (string, error) {
	if s.prompt == "" {
		return "", errors.New("review content is only available from a newly prepared snapshot")
	}
	return s.prompt, nil
}
