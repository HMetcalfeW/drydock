package profiles_test

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The saved selection: hack/profile.sh with no selection reads it, and DRYDOCK_VALUES, from
// <home>/.config/drydock/apply.env, the home of the password database (the sandbox's s.home).

const (
	savedScript = "hack/profile.sh"
	savedShown  = "~/.config/drydock/apply.env"
	// savedCanary sits in the bad lines: no output may show it.
	savedCanary = "NOTFORTHELOG"
	savedLog    = "profile.sh: no selection was given: applying selection "
)

func savedPath(s *sandbox) string { return filepath.Join(s.home, ".config", "drydock", "apply.env") }

// writeSaved writes apply.env with this content, mode 600 in a directory of mode 700, and returns its path.
func writeSaved(t *testing.T, s *sandbox, content string) string {
	t.Helper()
	path := savedPath(s)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

// savedContent is the two lines of apply.env, the second only when there are files.
func savedContent(selection string, files ...string) string {
	content := "INFERENCE_PROFILE=" + selection + "\n"
	if len(files) > 0 {
		content += "DRYDOCK_VALUES=" + strings.Join(files, ":") + "\n"
	}
	return content
}

// savedEnv is the environment of a run with no selection: the keys and the stub cluster's answers of the
// selection the file holds, and no DRYDOCK_VALUES.
func savedEnv(selection string) []string {
	return withClusterStubs(dropVar(selectionEnv(selection), "DRYDOCK_VALUES"), selection)
}

// refusedSandbox is a sandbox in which a run that gets as far as a tool fails with exit 1 (there is no .bin),
// off CI, with a secret-tool of its own that records a call: what a refusal of apply.env must never reach.
func refusedSandbox(t *testing.T) (*sandbox, []string, string) {
	t.Helper()
	s := newSandbox(t)
	require.NoError(t, os.RemoveAll(filepath.Join(s.root, ".bin")))
	return s, []string{"GITHUB_ACTIONS="}, s.stubSecretTool(t)
}

func assertRefused(t *testing.T, s *sandbox, res result, keyringCalled string) {
	t.Helper()
	assert.Equal(t, 2, res.exit, res.output)
	assert.Empty(t, s.allCalls(t), "no kubectl or helm call")
	assert.NoFileExists(t, keyringCalled, "the keyring is not asked")
	assert.NotContains(t, res.output, savedCanary)
	assert.NotContains(t, res.output, "trusted", "no tool is looked for")
	assert.NotContains(t, res.output, " ready")
}

// With no argument and a valid apply.env the run is the explicit run with those values: the same Helm command,
// the same dry run and the same calls. The two ends of a pipe log in either order, so the calls are compared as
// a set with counts.
func TestSavedApplyGivesTheSameRunAsTheArgument(t *testing.T) {
	t.Parallel()
	for _, selection := range allSelections {
		for _, count := range []int{0, 2} {
			if count == 0 && needsDeploymentFile(selection) {
				continue // openrouter has no run without a file, saved or not
			}
			t.Run(selection+" files="+strconv.Itoa(count), func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				var files, extra, passed []string
				for range count {
					files = append(files, privateValues(t))
				}
				if count > 0 {
					extra = []string{"DRYDOCK_VALUES=" + strings.Join(files, ":")}
					passed = files
				} else if strings.HasPrefix(selection, "bedrock") {
					passed = []string{bedrockDefaultFile(t, s)} // no DRYDOCK_VALUES line: the default path
				}
				env := dropVar(selectionEnv(selection), "DRYDOCK_VALUES")
				explicit := s.run(t, savedScript, append(env, extra...), selection)
				require.Equal(t, 0, explicit.exit, explicit.output)
				explicitCalls := s.allCalls(t)

				writeSaved(t, s, savedContent(selection, files...))
				saved := s.run(t, savedScript, savedEnv(selection))
				require.Equal(t, 0, saved.exit, saved.output)
				want := selectionArgv(s, selection, passed...)
				assert.Equal(t, []string{want, want}, s.helmCalls(t))
				assert.Equal(t, []string{dryRunArgv(s, want), dryRunArgv(s, want)}, s.dryRunCalls(t))
				all := s.allCalls(t)
				require.Len(t, all, 2*len(explicitCalls))
				assert.ElementsMatch(t, explicitCalls, all[len(explicitCalls):])

				assert.NotContains(t, explicit.output, "apply.env", "a run with a selection is today's")
				assert.Equal(t, 1, strings.Count(saved.output, savedLog+selection+", from "+savedShown+"\n"), saved.output)
				assert.Less(t, strings.Index(saved.output, savedLog), strings.Index(saved.output, "installing the drydock chart"))
			})
		}
	}
}

// apply.env is read as lines of data: blank lines and # comment lines are skipped (as in install/versions.env),
// the order of the two lines is free, and the last needs no newline. Nothing else chooses the file: not
// XDG_CONFIG_HOME, not HOME.
func TestSavedApplyReadsTheFile(t *testing.T) {
	t.Parallel()
	other := func(t *testing.T, dir string) string {
		t.Helper()
		path := filepath.Join(dir, "drydock", "apply.env")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte("INFERENCE_PROFILE=anthropic\n"), 0o600))
		return dir
	}
	tests := []struct {
		name    string
		content func(file string) string
		env     func(t *testing.T, s *sandbox) []string
		withVal bool
	}{
		{name: "one line, no newline", content: func(string) string { return "INFERENCE_PROFILE=mock" }},
		{name: "comments and blank lines", content: func(string) string {
			return "# the saved selection\n\nINFERENCE_PROFILE=mock\n\n# DRYDOCK_VALUES=/nowhere.yaml\n"
		}},
		{name: "the values line first", withVal: true, content: func(file string) string {
			return "DRYDOCK_VALUES=" + file + "\nINFERENCE_PROFILE=mock\n"
		}},
		{name: "XDG_CONFIG_HOME holds another apply.env", content: func(string) string { return savedContent("mock") },
			env: func(t *testing.T, _ *sandbox) []string {
				t.Helper()
				return []string{"XDG_CONFIG_HOME=" + other(t, plainTempDir(t))}
			}},
		{name: "HOME holds another apply.env", content: func(string) string { return savedContent("mock") },
			env: func(t *testing.T, s *sandbox) []string {
				t.Helper()
				other(t, filepath.Join(s.stubDir, ".config"))
				return nil
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			file := privateValues(t)
			writeSaved(t, s, tt.content(file))
			env := savedEnv("mock")
			if tt.env != nil {
				env = append(env, tt.env(t, s)...)
			}
			res := s.run(t, savedScript, env)
			require.Equal(t, 0, res.exit, res.output)
			var files []string
			if tt.withVal {
				files = []string{file}
			}
			assert.Equal(t, []string{selectionArgv(s, "mock", files...)}, s.helmCalls(t))
		})
	}
}

func TestSavedApplyMissingFile(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		setup func(t *testing.T, s *sandbox) []string
	}{
		{"no directory", func(*testing.T, *sandbox) []string { return nil }},
		{"a directory without the file", func(t *testing.T, s *sandbox) []string {
			t.Helper()
			require.NoError(t, os.MkdirAll(filepath.Dir(savedPath(s)), 0o700))
			return nil
		}},
		{"only XDG_CONFIG_HOME holds one", func(t *testing.T, _ *sandbox) []string {
			t.Helper()
			dir := plainTempDir(t)
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "drydock"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "drydock", "apply.env"), []byte("INFERENCE_PROFILE=mock\n"), 0o600))
			return []string{"XDG_CONFIG_HOME=" + dir}
		}},
	}
	for _, tt := range tests {
		for _, args := range [][]string{nil, {"--rotate-keys"}} {
			t.Run(tt.name+" "+strings.Join(args, " "), func(t *testing.T) {
				t.Parallel()
				s, env, keyring := refusedSandbox(t)
				env = append(env, tt.setup(t, s)...)
				res := s.run(t, savedScript, env, args...)
				assertRefused(t, s, res, keyring)
				assert.Contains(t, res.output, "profile.sh: error: "+savedShown+" does not exist")
				assert.Contains(t, res.output, "\n  INFERENCE_PROFILE=<mock|anthropic|bedrock|openrouter|anthropic,openrouter|bedrock,openrouter>\n")
				assert.Contains(t, res.output, "\n  DRYDOCK_VALUES=<absolute paths of your deployment files, separated by ':'>\n")
				assert.Contains(t, res.output, usageLine)
				assert.NotContains(t, res.output, s.home, "the path is printed with ~")
			})
		}
	}
}

// A missing key, an unknown or repeated key, a malformed line, a bad selection or a path that is not absolute
// ends the run with exit 2 before any tool, and no message shows the content of the line.
func TestSavedApplyRefusesABadFile(t *testing.T) {
	t.Parallel()
	const good = "INFERENCE_PROFILE=mock\n"
	line := func(n int) string { return savedShown + " line " + strconv.Itoa(n) }
	const notALine = " is not INFERENCE_PROFILE=..., DRYDOCK_VALUES=..., a blank line or a # comment"
	const badPaths = ": DRYDOCK_VALUES must be absolute paths separated by ':'"
	const badSelection = "INFERENCE_PROFILE in " + savedShown + " is not a selection"
	const noSelection = savedShown + " has no INFERENCE_PROFILE line"
	const nulByte = " holds a NUL byte; write it again as plain text"
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{"an empty file", "", noSelection},
		{"comments only", "# " + savedCanary + "\n\n", noSelection},
		{"the values line only", "DRYDOCK_VALUES=/" + savedCanary + "\n", noSelection},
		{"no equals sign", good + savedCanary + "\n", line(2) + notALine},
		{"an unknown key", good + savedCanary + "=1\n", line(2) + notALine},
		{"a secret's name", "ANTHROPIC_API_KEY=" + savedCanary + "\n" + good, line(1) + notALine},
		{"a lowercase key", "inference_profile=" + savedCanary + "\n", line(1) + notALine},
		{"a space before the key", " INFERENCE_PROFILE=" + savedCanary + "\n", line(1) + notALine},
		{"a space before the equals sign", "INFERENCE_PROFILE =" + savedCanary + "\n", line(1) + notALine},
		{"export", "export INFERENCE_PROFILE=" + savedCanary + "\n", line(1) + notALine},
		{"an indented comment", good + "  # " + savedCanary + "\n", line(2) + notALine},
		{"a line of spaces", good + "   \n", line(2) + notALine},
		{"a carriage return", "INFERENCE_PROFILE=mock\r\n", line(1) + notALine},
		{"a tab in a path", good + "DRYDOCK_VALUES=/a\t" + savedCanary + "\n", line(2) + notALine},
		{"a repeated selection", good + "INFERENCE_PROFILE=" + savedCanary + "\n", line(2) + " repeats INFERENCE_PROFILE"},
		{"a repeated values line", good + "DRYDOCK_VALUES=/a.yaml\nDRYDOCK_VALUES=/" + savedCanary + "\n", line(3) + " repeats DRYDOCK_VALUES"},
		{"an empty selection", "INFERENCE_PROFILE=\n", badSelection},
		{"an unknown selection", "INFERENCE_PROFILE=paid\n", badSelection},
		{"an uppercase selection", "INFERENCE_PROFILE=" + savedCanary + "\n", badSelection},
		{"a quoted selection", "INFERENCE_PROFILE=\"mock\"\n", badSelection},
		{"a comment after the selection", "INFERENCE_PROFILE=mock # " + savedCanary + "\n", badSelection},
		{"a repeated name", "INFERENCE_PROFILE=mock,mock\n", badSelection},
		{"a trailing comma", "INFERENCE_PROFILE=mock,\n", badSelection},
		{"two Claude backends", "INFERENCE_PROFILE=anthropic,bedrock\n", "more than one Claude backend"},
		{"mock and openrouter", "INFERENCE_PROFILE=mock,openrouter\n", "mock,openrouter is not a selection"},
		{"an empty values line", good + "DRYDOCK_VALUES=\n", line(2) + badPaths},
		{"a relative path", good + "DRYDOCK_VALUES=rel/" + savedCanary + ".yaml\n", line(2) + badPaths},
		{"a tilde", good + "DRYDOCK_VALUES=~/" + savedCanary + ".yaml\n", line(2) + badPaths},
		{"a quoted path", good + "DRYDOCK_VALUES=\"/" + savedCanary + "\"\n", line(2) + badPaths},
		{"a second path that is relative", good + "DRYDOCK_VALUES=/a.yaml:" + savedCanary + "\n", line(2) + badPaths},
		{"a trailing colon", good + "DRYDOCK_VALUES=/" + savedCanary + ":\n", line(2) + badPaths},
		{"a doubled colon", good + "DRYDOCK_VALUES=/a::/" + savedCanary + "\n", line(2) + badPaths},
		{"a . component", good + "DRYDOCK_VALUES=/a/./b.yaml\n", "holds a . or .. component"},
		{"17 files", good + "DRYDOCK_VALUES=" + strings.Repeat("/a.yaml:", 16) + "/a.yaml\n", "names more than 16 files"},
		{"no selection is an error before a bad path", "DRYDOCK_VALUES=rel.yaml\n", line(1) + badPaths},
		// bash's read drops a NUL byte, so each of these would otherwise be read as something else than it holds.
		{"a NUL byte in a path", good + "DRYDOCK_VALUES=/" + savedCanary + "\x00.yaml\n", savedShown + nulByte},
		{"a NUL byte in a key", "INFERENCE_PRO\x00FILE=mock\n", savedShown + nulByte},
		{"a NUL byte in a comment", good + "# " + savedCanary + "\x00\n", savedShown + nulByte},
		{"a NUL byte at the end", good + "\x00", savedShown + nulByte},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, env, keyring := refusedSandbox(t)
			writeSaved(t, s, tt.content)
			res := s.run(t, savedScript, env)
			assertRefused(t, s, res, keyring)
			assert.Contains(t, res.output, tt.want)
		})
	}
	t.Run("a command in the file runs nothing", func(t *testing.T) {
		t.Parallel()
		s, env, keyring := refusedSandbox(t)
		marker := filepath.Join(s.stubDir, "pwned")
		for _, content := range []string{
			"touch " + marker + "\n",
			"INFERENCE_PROFILE=$(touch " + marker + ")\n",
			good + "DRYDOCK_VALUES=$(touch " + marker + ")\n",
			good + "DRYDOCK_VALUES=/a;touch " + marker + "\n",
		} {
			writeSaved(t, s, content)
			res := s.run(t, savedScript, env)
			assert.NotEqual(t, 0, res.exit, res.output)
			assert.NoFileExists(t, marker, content)
			assert.NoFileExists(t, keyring)
		}
	})
}

// stubLsOwner makes the sandbox's ls report another owner for the path that ends in suffix.
func stubLsOwner(t *testing.T, s *sandbox, suffix string) {
	t.Helper()
	s.useMutableSystemBin(t)
	ls := filepath.Join(s.sys, "ls")
	require.NoError(t, os.Remove(ls))
	stub := "#!/bin/sh\nfor last in \"$@\"; do :; done\n" +
		"case \"$last\" in *" + suffix + ") echo \"-rw------- 1 4242 0 1 Jan 1 00:00 $last\"; exit 0 ;; esac\n" +
		"exec /bin/ls \"$@\"\n"
	require.NoError(t, os.WriteFile(ls, []byte(stub), 0o700)) //nolint:gosec // a stub must be executable
}

// apply.env is the operator's own input: a regular file of theirs, not a link, not writable by others, in a
// directory of theirs that is the same and is outside the repository.
func TestSavedApplyRefusesAnUnsafeFile(t *testing.T) {
	t.Parallel()
	const content = "INFERENCE_PROFILE=mock\n"
	chmod := func(path string, mode os.FileMode) func(*testing.T, *sandbox) {
		return func(t *testing.T, s *sandbox) {
			t.Helper()
			writeSaved(t, s, content)
			require.NoError(t, os.Chmod(filepath.Join(filepath.Dir(savedPath(s)), path), mode))
		}
	}
	linkedFile := func(write bool) func(*testing.T, *sandbox) {
		return func(t *testing.T, s *sandbox) {
			t.Helper()
			target := filepath.Join(plainTempDir(t), "apply.env")
			if write {
				require.NoError(t, os.WriteFile(target, []byte(content), 0o600))
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(savedPath(s)), 0o700))
			require.NoError(t, os.Symlink(target, savedPath(s)))
		}
	}
	tests := []struct {
		name  string
		setup func(t *testing.T, s *sandbox)
		want  string
	}{
		{"a link", linkedFile(true), savedShown + " is a symbolic link"},
		{"a link to nothing", linkedFile(false), savedShown + " is a symbolic link"},
		{"writable by the group", chmod("apply.env", 0o620), savedShown + " is writable by its group or by others"},
		{"writable by others", chmod("apply.env", 0o602), savedShown + " is writable by its group or by others"},
		{"not readable", func(t *testing.T, s *sandbox) {
			t.Helper()
			if os.Geteuid() == 0 {
				t.Skip("root reads a file of any mode")
			}
			chmod("apply.env", 0o200)(t, s)
		}, savedShown + " cannot be read; make it readable with chmod 600"},
		{"owned by another user", func(t *testing.T, s *sandbox) {
			t.Helper()
			writeSaved(t, s, content)
			stubLsOwner(t, s, "/.config/drydock/apply.env")
		}, savedShown + " is not owned by you"},
		{"a directory in its place", func(t *testing.T, s *sandbox) {
			t.Helper()
			require.NoError(t, os.MkdirAll(savedPath(s), 0o700))
		}, savedShown + " is not a regular file"},
		{"a directory that is a link", func(t *testing.T, s *sandbox) {
			t.Helper()
			dir := plainTempDir(t)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "apply.env"), []byte(content), 0o600))
			require.NoError(t, os.MkdirAll(filepath.Join(s.home, ".config"), 0o700))
			require.NoError(t, os.Symlink(dir, filepath.Dir(savedPath(s))))
		}, "~/.config/drydock is a symbolic link"},
		{"a directory writable by the group", chmod(".", 0o720), "~/.config/drydock is writable by its group or by others"},
		{"a directory owned by another user", func(t *testing.T, s *sandbox) {
			t.Helper()
			writeSaved(t, s, content)
			stubLsOwner(t, s, "/.config/drydock")
		}, "~/.config/drydock is not owned by you"},
		{"a directory inside the repository", func(t *testing.T, s *sandbox) {
			t.Helper()
			require.NoError(t, os.MkdirAll(filepath.Join(s.root, "inside"), 0o700))
			require.NoError(t, os.Symlink(filepath.Join(s.root, "inside"), filepath.Join(s.home, ".config")))
			writeSaved(t, s, content)
		}, "~/.config/drydock is not a directory you own outside the repository"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, env, keyring := refusedSandbox(t)
			tt.setup(t, s)
			res := s.run(t, savedScript, env)
			assertRefused(t, s, res, keyring)
			assert.Contains(t, res.output, tt.want)
			assert.NotContains(t, res.output, s.home, "the path is printed with ~")
		})
	}
}

// The selection has one source too: make apply refuses an INFERENCE_PROFILE, and so does the script run with no
// selection, which would otherwise drop it without a word. An empty one is unset.
func TestSavedApplyRefusesASelectionFromTheEnvironment(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{
		"no apply.env":                   "",
		"apply.env":                      "INFERENCE_PROFILE=mock\n",
		"apply.env that would be broken": savedCanary + "\n",
	} {
		for _, args := range [][]string{nil, {"--rotate-keys"}} {
			t.Run(name+" "+strings.Join(args, " "), func(t *testing.T) {
				t.Parallel()
				s, env, keyring := refusedSandbox(t)
				if content != "" {
					writeSaved(t, s, content)
				}
				res := s.run(t, savedScript, append(env, "INFERENCE_PROFILE=anthropic"), args...)
				assertRefused(t, s, res, keyring)
				assert.Contains(t, res.output, "profile.sh: error: INFERENCE_PROFILE is set and no selection is given: with no selection it comes from "+
					savedShown+" alone; unset INFERENCE_PROFILE, or give the selection as the argument")
				assert.Contains(t, res.output, usageLine)
			})
		}
	}
	t.Run("an empty INFERENCE_PROFILE is unset", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		writeSaved(t, s, savedContent("mock"))
		res := s.run(t, savedScript, append(savedEnv("mock"), "INFERENCE_PROFILE="))
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{selectionArgv(s, "mock")}, s.helmCalls(t))
	})
	t.Run("a selection given as the argument wins, as make profile gives it", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, savedScript, []string{"INFERENCE_PROFILE=anthropic"}, "mock")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{selectionArgv(s, "mock")}, s.helmCalls(t))
	})
}

// Two sources for one list is how a wrong file gets applied: with no selection, DRYDOCK_VALUES in the
// environment is refused. An empty one is unset, as it is everywhere in the script.
func TestSavedApplyRefusesDeploymentFilesFromTheEnvironment(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{
		"no apply.env":                   "",
		"apply.env without a list":       "INFERENCE_PROFILE=mock\n",
		"apply.env with a list":          "INFERENCE_PROFILE=mock\nDRYDOCK_VALUES=/a.yaml\n",
		"apply.env that would be broken": savedCanary + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, env, keyring := refusedSandbox(t)
			if content != "" {
				writeSaved(t, s, content)
			}
			res := s.run(t, savedScript, append(env, "DRYDOCK_VALUES=/"+savedCanary+".yaml"))
			assertRefused(t, s, res, keyring)
			assert.Contains(t, res.output, "profile.sh: error: DRYDOCK_VALUES is set and no selection is given")
			assert.Contains(t, res.output, usageLine)
		})
	}
	t.Run("an empty DRYDOCK_VALUES is unset", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		file := privateValues(t)
		writeSaved(t, s, savedContent("mock", file))
		res := s.run(t, savedScript, append(savedEnv("mock"), "DRYDOCK_VALUES="))
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{selectionArgv(s, "mock", file)}, s.helmCalls(t))
	})
}

// The files apply.env names pass the checks every deployment file passes.
func TestSavedApplyDeploymentFilesKeepTheirChecks(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		selection string
		file      func(t *testing.T, s *sandbox) string
		want      string
	}{
		{"a file that does not exist", "mock", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			return filepath.Join(plainTempDir(t), "absent.yaml")
		}, "does not exist"},
		{"a file writable by others", "mock", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			file := privateValues(t)
			require.NoError(t, os.Chmod(file, 0o602)) //nolint:gosec // the unsafe mode under test
			return file
		}, "is writable by its group or by others"},
		{"an untracked file in the repository", "mock", func(t *testing.T, s *sandbox) string {
			t.Helper()
			file := filepath.Join(s.root, "untracked.yaml")
			require.NoError(t, os.WriteFile(file, []byte("providers: {}\n"), 0o600))
			return file
		}, "git does not track it"},
		{"under bedrock, a file in the repository", "bedrock", func(t *testing.T, s *sandbox) string {
			t.Helper()
			file := filepath.Join(s.root, "private.yaml")
			require.NoError(t, os.WriteFile(file, []byte("providers: {}\n"), 0o600))
			return file
		}, "is inside the repository"},
		{"under bedrock, no line and no default file", "bedrock", func(*testing.T, *sandbox) string { return "" }, "does not exist"},
		{"under openrouter, no line", "openrouter", func(*testing.T, *sandbox) string { return "" }, openrouterNeedsAFile},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			var files []string
			if file := tt.file(t, s); file != "" {
				files = []string{file}
			}
			writeSaved(t, s, savedContent(tt.selection, files...))
			res := s.run(t, savedScript, savedEnv(tt.selection))
			assert.NotEqual(t, 0, res.exit, res.output)
			assert.Contains(t, res.output, tt.want)
			assert.Empty(t, s.allCalls(t), "no kubectl or helm call")
		})
	}
}

// With a selection apply.env is not looked at, whatever it is: the run is today's.
func TestSavedApplyIsNotOpenedForASelection(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]func(t *testing.T, s *sandbox){
		"a bad line that others can write": func(t *testing.T, s *sandbox) {
			t.Helper()
			path := writeSaved(t, s, savedCanary+"\n")
			require.NoError(t, os.Chmod(path, 0o666)) //nolint:gosec // the unsafe mode under test
		},
		"a file nobody can read": func(t *testing.T, s *sandbox) {
			t.Helper()
			require.NoError(t, os.Chmod(writeSaved(t, s, savedCanary+"\n"), 0o000))
		},
		"a directory in its place": func(t *testing.T, s *sandbox) {
			t.Helper()
			require.NoError(t, os.MkdirAll(savedPath(s), 0o700))
		},
		"another selection and another list": func(t *testing.T, s *sandbox) {
			t.Helper()
			writeSaved(t, s, savedContent("anthropic", "/"+savedCanary+".yaml"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			setup(t, s)
			file := privateValues(t)
			res := s.run(t, savedScript, []string{"DRYDOCK_VALUES=" + file}, "mock")
			require.Equal(t, 0, res.exit, res.output)
			assert.Equal(t, []string{selectionArgv(s, "mock", file)}, s.helmCalls(t))
			assert.NotContains(t, res.output, "apply.env")
			assert.NotContains(t, res.output, savedCanary)
		})
	}
}

// A second argument is the usage line, with apply.env there or not, and so is an empty one.
func TestSavedApplyTakesOneSelectionAtMost(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"two selections":                     {"mock", "anthropic"},
		"the flag and two selections":        {"--rotate-keys", "mock", "anthropic"},
		"an empty argument":                  {""},
		"the flag and an empty argument":     {"--rotate-keys", ""},
		"the flag twice":                     {"--rotate-keys", "--rotate-keys"},
		"an option":                          {"--help"},
		"a selection with the flag after it": {"mock", "--rotate-keys"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, env, keyring := refusedSandbox(t)
			writeSaved(t, s, savedContent("mock"))
			res := s.run(t, savedScript, env, args...)
			assertRefused(t, s, res, keyring)
			assert.Contains(t, res.output, usageLine)
			assert.Contains(t, res.output, "with no selection, the selection and DRYDOCK_VALUES come from "+savedShown)
			assert.NotContains(t, res.output, savedLog)
		})
	}
}

// keyringSandbox is a sandbox off CI whose Linux keyring holds every key: a secret-tool of its own, which
// records each call, and a session bus socket of its own.
func keyringSandbox(t *testing.T) (*sandbox, string) {
	t.Helper()
	s := newSandbox(t)
	calls := filepath.Join(s.stubDir, "secret-tool.argv")
	tool := filepath.Join(s.stubDir, "secret-tool")
	require.NoError(t, os.WriteFile(tool, []byte("#!/bin/sh\necho \"$*\" >>'"+calls+"'\nprintf 'stored-%s' \"$5\"\n"), 0o700)) //nolint:gosec // a stub must be executable
	run, err := os.MkdirTemp("", "dd")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(run) })
	bus := filepath.Join(run, strconv.Itoa(os.Getuid()), "bus")
	require.NoError(t, os.MkdirAll(filepath.Dir(bus), 0o700))
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", bus)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	lib := filepath.Join(s.root, "hack", "lib.sh")
	data, err := os.ReadFile(lib) //nolint:gosec // the sandbox's own file
	require.NoError(t, err)
	patched := string(data)
	for old, new := range map[string]string{
		`SECRET_TOOL_BIN="/usr/bin/secret-tool"`: `SECRET_TOOL_BIN="` + tool + `"`,
		`RUN_USER_DIR="/run/user"`:               `RUN_USER_DIR="` + run + `"`,
	} {
		require.Contains(t, patched, old)
		patched = strings.Replace(patched, old, new, 1)
	}
	require.NoError(t, os.WriteFile(lib, []byte(patched), 0o600)) //nolint:gosec // the sandbox's own file
	return s, calls
}

// Off CI a key Secret that exists is kept, and the line says how to replace it: for a run with no selection,
// by --rotate-keys with no selection, which reads apply.env again. --rotate-keys then reads and stores every
// key of the saved selection.
func TestSavedApplyRotateKeys(t *testing.T) {
	t.Parallel()
	const selection = "anthropic,openrouter"
	const replace = ", then run hack/profile.sh --rotate-keys "
	saved := func(t *testing.T) (*sandbox, string, string, []string) {
		t.Helper()
		s, calls := keyringSandbox(t)
		file := privateValues(t)
		writeSaved(t, s, savedContent(selection, file))
		env := []string{"GITHUB_ACTIONS=", "STUB_OPENROUTER_MODELS=deepseek-v4-1-flash"}
		return s, calls, file, withClusterStubs(env, selection)
	}
	t.Run("without the flag both Secrets are kept", func(t *testing.T) {
		t.Parallel()
		s, calls, file, env := saved(t)
		res := s.run(t, savedScript, env)
		require.Equal(t, 0, res.exit, res.output)
		assert.NoFileExists(t, calls, "the keyring is not asked")
		assert.NotContains(t, strings.Join(s.calls(t), "\n"), "create secret")
		assert.Equal(t, []string{selectionArgv(s, selection, file)}, s.helmCalls(t))
		assert.Equal(t, 2, strings.Count(res.output, replace+"with no selection, so that "+savedShown+
			" is read again, and with the same DRYDOCK_* settings as this run (on a server that nobody sits at, see docs/deployment.md)\n"), res.output)
		assert.NotContains(t, res.output, replace+selection)
	})
	t.Run("with a selection the line names it", func(t *testing.T) {
		t.Parallel()
		s, _, file, env := saved(t)
		res := s.run(t, savedScript, append(env, "DRYDOCK_VALUES="+file), selection)
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, 2, strings.Count(res.output, replace+selection+
			" with the same DRYDOCK_* settings as this run (on a server that nobody sits at, see docs/deployment.md)\n"), res.output)
		assert.NotContains(t, res.output, "apply.env")
	})
	t.Run("with the flag every key of the saved selection is stored", func(t *testing.T) {
		t.Parallel()
		s, calls, file, env := saved(t)
		res := s.run(t, savedScript, env, "--rotate-keys")
		require.Equal(t, 0, res.exit, res.output)
		for secret, name := range map[string]string{"anthropic-api-key": "ANTHROPIC_API_KEY", "openrouter-api-key": "OPENROUTER_API_KEY"} {
			assert.Equal(t, "stored-"+name, s.stdin(t, "create."+secret))
		}
		for _, name := range []string{"ANTHROPIC_API_KEY", "OPENROUTER_API_KEY"} {
			assert.Contains(t, readFile(t, calls), "lookup service drydock account "+name+"\n")
		}
		assert.NotContains(t, res.output, "keeping the existing Secret")
		assert.Equal(t, 1, strings.Count(res.output, savedLog+selection+", from "+savedShown+"\n"), res.output)
		assert.Equal(t, []string{selectionArgv(s, selection, file)}, s.helmCalls(t))
	})
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // the test's own file
	require.NoError(t, err)
	return string(data)
}
