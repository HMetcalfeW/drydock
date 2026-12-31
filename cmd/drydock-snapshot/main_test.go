package main

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/snapshot"
)

const (
	bearer = "fixture.bearer-value"
	header = `{"Authorization":"Bearer ` + bearer + `"}` + "\n"
)

// TestMain lets a test run this binary as the command itself, to signal it. The tests get a temporary
// directory of their own: the command removes old copies from the one it uses.
func TestMain(m *testing.M) {
	if os.Getenv("DRYDOCK_SNAPSHOT_TEST_RUN_MAIN") == "1" {
		main()
	}
	os.Exit(inPrivateTMPDIR(m))
}

func inPrivateTMPDIR(m *testing.M) int {
	tmp, err := os.MkdirTemp("", "drydock-snapshot-test-")
	if err == nil {
		defer func() { _ = os.RemoveAll(tmp) }()
		err = os.Setenv("TMPDIR", tmp)
	}
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

type gateway struct {
	env   map[string]string
	posts atomic.Int32
}

// newGateway answers each upload with status, and with 200 as the store would.
func newGateway(t *testing.T, status int, handler http.HandlerFunc) *gateway {
	t.Helper()
	g := &gateway{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.posts.Add(1)
		if handler != nil {
			handler(w, r)
			return
		}
		pack, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		commit := commitOf(t, pack)
		_, _ = io.WriteString(w, `{"workspace":{"url":"https://drydock-snapshots.kagent.svc/0123456789abcdef/`+commit+
			`","commit":"`+commit+`"},"files":1,"bytes":1}`)
	}))
	t.Cleanup(srv.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600))
	g.env = map[string]string{"DRYDOCK_GATEWAY_URL": srv.URL, "DRYDOCK_GATEWAY_CA": ca}
	return g
}

// commitOf reads the one commit of a pack with git, as the store does.
func commitOf(t *testing.T, pack []byte) string {
	t.Helper()
	dir := t.TempDir()
	git := func(stdin []byte, args ...string) string {
		cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // arguments of this test
		cmd.Dir, cmd.Stdin = dir, bytes.NewReader(stdin)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1"}
		out, err := cmd.Output()
		if err != nil {
			t.Error(err)
		}
		return string(out)
	}
	git(nil, "init", "-q", "--bare")
	git(pack, "unpack-objects", "-q")
	for line := range strings.SplitSeq(git(nil, "cat-file", "--batch-all-objects", "--batch-check"), "\n") {
		if fields := strings.Fields(line); len(fields) == 3 && fields[1] == "commit" {
			return fields[0]
		}
	}
	t.Error("no commit in the pack")
	return ""
}

func folder(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		p := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	}
	return root
}

type result struct {
	status         int
	stdout, stderr string
}

func invoke(t *testing.T, env map[string]string, stdin io.Reader, args ...string) result {
	t.Helper()
	var stdout, stderr bytes.Buffer
	status := run(t.Context(), args, func(name string) string { return env[name] }, stdin, &stdout, &stderr)
	for _, out := range []string{stdout.String(), stderr.String()} {
		assert.NotContains(t, out, bearer)
	}
	return result{status, stdout.String(), stderr.String()}
}

type unread struct{ t *testing.T }

func (u unread) Read([]byte) (int, error) {
	u.t.Error("the preview read standard input")
	return 0, io.EOF
}

var commitLine = regexp.MustCompile(`\ncommit ([0-9a-f]{40})\n$`)

func preview(t *testing.T, root string) string {
	t.Helper()
	r := invoke(t, nil, unread{t}, root)
	require.Equal(t, 0, r.status, r.stderr)
	require.Empty(t, r.stderr)
	m := commitLine.FindStringSubmatch(r.stdout)
	require.NotNil(t, m, r.stdout)
	return m[1]
}

func TestPreviewThenSend(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	root := folder(t, map[string]string{"main.go": "package main\n", ".gitignore": "out/\n", "out/bin": "x"})
	commit := preview(t, root)
	t.Logf("preview:\n%s", invoke(t, nil, unread{t}, root).stdout)

	g := newGateway(t, http.StatusOK, nil)
	r := invoke(t, g.env, strings.NewReader(header), "--send", commit, root)
	require.Equal(t, 0, r.status, r.stderr)
	require.Empty(t, r.stderr)
	lines := strings.Split(strings.TrimSuffix(r.stdout, "\n"), "\n")
	assert.Equal(t, `workspace {"url":"https://drydock-snapshots.kagent.svc/0123456789abcdef/`+commit+`","commit":"`+commit+`"}`,
		lines[len(lines)-1])
	assert.Equal(t, int32(1), g.posts.Load())
	t.Logf("send:\n%s", r.stdout)

	assert.Empty(t, copies(t, tmp))
}

func TestPreviewOpensNoConnection(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	address := "https://" + listener.Addr().String()
	for _, name := range []string{"DRYDOCK_GATEWAY_URL", "HTTPS_PROXY", "HTTP_PROXY"} {
		t.Setenv(name, address)
	}
	r := invoke(t, map[string]string{"DRYDOCK_GATEWAY_URL": address}, unread{t}, folder(t, map[string]string{"a": "x"}))
	require.Equal(t, 0, r.status, r.stderr)
	// The listener is live: a connection made now is counted, and none was before it.
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.Eventually(t, func() bool { return accepted.Load() > 0 }, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, int32(1), accepted.Load())
}

func TestExitStatus(t *testing.T) {
	t.Parallel()
	root := folder(t, map[string]string{"a": "x"})
	commit := preview(t, root)
	secret := folder(t, map[string]string{"a": "gh" + "p_" + strings.Repeat("a1B2", 9)})
	ok := newGateway(t, http.StatusOK, nil)
	failing := newGateway(t, http.StatusBadGateway, nil)
	wrong := strings.Repeat("0", 40)

	for _, tc := range []struct {
		name   string
		env    map[string]string
		stdin  string
		args   []string
		status int
		stderr string
	}{
		{"no argument", nil, "", nil, 2, "usage:"},
		{"help", nil, "", []string{"--help"}, 2, "usage:"},
		{"an unknown flag", nil, "", []string{"--force", root}, 2, "flag provided but not defined: -force"},
		{"a flag that holds a line of its own", nil, "", []string{"--x\ncommit " + commit, root}, 2, `\ncommit`},
		{"a flag after the folder", nil, "", []string{root, "--exclude", "a"}, 2, "give one folder, after the flags"},
		{"no limit", nil, "", []string{"--max-mib", "0", root}, 2, "from 1 to 102400"},
		{"a limit too large", nil, "", []string{"--max-mib", "102401", root}, 2, "from 1 to 102400"},
		{"a negative limit", nil, "", []string{"--max-mib=-1", root}, 2, "from 1 to 102400"},
		{"a limit that is no whole number", nil, "", []string{"--max-mib", "1.5", root}, 2, "from 1 to 102400"},
		{"a limit in another base", nil, "", []string{"--max-mib", "0x10", root}, 2, "from 1 to 102400"},
		{"an exclude that matches nothing", nil, "", []string{"--exclude", "b", root}, 2, `--exclude "b" names no file`},
		{"two folders", nil, "", []string{root, root}, 2, "usage:"},
		{"a list with a send", ok.env, header, []string{"--list", "--send", commit, root}, 2,
			"--list is for the preview; leave it out with --send"},
		{"send without a folder", nil, "", []string{"--send", commit}, 2, "usage:"},
		{"send of a short commit", ok.env, header, []string{"--send", commit[:12], root}, 2, "usage:"},
		{"not a folder", nil, "", []string{filepath.Join(root, "a")}, 2, "is not a folder"},
		{"a folder name with a newline", nil, "", []string{root + "/a\nb"}, 2, `a\nb`},
		{"no gateway URL", nil, header, []string{"--send", commit, root}, 2, "DRYDOCK_GATEWAY_URL"},
		{"no CA", map[string]string{"DRYDOCK_GATEWAY_URL": "https://gateway.example.invalid"}, header,
			[]string{"--send", commit, root}, 2, "DRYDOCK_GATEWAY_CA"},
		{"no bearer", ok.env, "", []string{"--send", commit, root}, 2, "no bearer on standard input"},
		{"changed since the preview", ok.env, header, []string{"--send", wrong, root}, 2,
			"the folder changed since the preview; run the preview again"},
		{"a secret at the preview", nil, "", []string{secret}, 2, "nothing was sent"},
		{"the gateway fails", failing.env, header, []string{"--send", commit, root}, 1, "status 502"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := invoke(t, tc.env, strings.NewReader(tc.stdin), tc.args...)
			assert.Equal(t, tc.status, r.status)
			assert.Contains(t, r.stderr, tc.stderr)
			assert.NotContains(t, r.stdout, "workspace ")
			if tc.status == 2 {
				assert.NotContains(t, r.stdout, "\ncommit ")
			}
		})
	}
	assert.Zero(t, ok.posts.Load(), "a refusal sends nothing")
	assert.Equal(t, int32(1), failing.posts.Load(), "a failed upload is not retried")

	t.Run("a secret at the send", func(t *testing.T) {
		// The preview prints no commit on a hit; a caller who works it out still sends nothing.
		s, err := snapshot.Take(t.Context(), secret, snapshot.Options{MaxMiB: snapshot.DefaultMaxMiB})
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, s.Close()) })
		r := invoke(t, ok.env, strings.NewReader(header), "--send", s.Commit, secret)
		assert.Equal(t, 2, r.status)
		assert.Contains(t, r.stderr, "nothing was sent")
		assert.Contains(t, r.stdout, `github-token  "a"  line 1`)
		assert.NotContains(t, r.stdout, strings.Repeat("a1B2", 2))
		assert.Zero(t, ok.posts.Load())
	})
}

// A preview and its send name the same files to leave out.
func TestExcludeAndLimit(t *testing.T) {
	t.Parallel()
	root := folder(t, map[string]string{"a": "x", "testdata/key": "-----BEGIN " + "RSA PRIVATE" + " KEY-----", "b": "y"})
	refusal := invoke(t, nil, unread{t}, root)
	require.Equal(t, 2, refusal.status)
	require.Contains(t, refusal.stdout, "leave the file out with --exclude")

	flags := []string{"--exclude", "testdata", "--exclude=b", "--max-mib", "102400"}
	shown := invoke(t, nil, unread{t}, append(flags, root)...)
	require.Equal(t, 0, shown.status, shown.stderr)
	m := commitLine.FindStringSubmatch(shown.stdout)
	require.NotNil(t, m, shown.stdout)
	assert.Contains(t, shown.stdout, "left out by --exclude, not reviewed: 2\n  \"b\"\n  \"testdata/key\"\n")
	t.Logf("preview with --exclude:\n%s", shown.stdout)

	g := newGateway(t, http.StatusOK, nil)
	without := invoke(t, g.env, strings.NewReader(header), "--send", m[1], "--exclude", "testdata", root)
	assert.Equal(t, 2, without.status)
	assert.Contains(t, without.stderr, "give --send the same --exclude")
	assert.Empty(t, without.stdout)
	assert.Zero(t, g.posts.Load())

	sent := invoke(t, g.env, strings.NewReader(header), append(append([]string{"--send", m[1]}, flags...), root)...)
	require.Equal(t, 0, sent.status, sent.stderr)
	assert.Equal(t, int32(1), g.posts.Load())

	big := folder(t, map[string]string{"big": strings.Repeat("x", 1<<20+1)})
	over := invoke(t, nil, unread{t}, "--max-mib", "1", big)
	assert.Equal(t, 2, over.status)
	assert.Contains(t, over.stderr, "over the limit of 1 MiB")
	assert.Equal(t, 0, invoke(t, nil, unread{t}, "--max-mib", "2", big).status)
}

// No name a folder holds, or is called, may make a refusal look like it offered a commit or a workspace.
func TestARefusalHoldsNoLineOfTheCommand(t *testing.T) {
	t.Parallel()
	forged := "commit " + strings.Repeat("0", 40)
	const workspace = `workspace {"url":"x","commit":"y"}`
	token := "gh" + "p_" + strings.Repeat("a1B2", 9)
	named := folder(t, map[string]string{
		forged: token, workspace: token, "a\n" + forged: token, "i\n" + forged: "x", ".gitignore": "i*\n",
	})
	require.NoError(t, os.Symlink("x\n"+workspace, filepath.Join(named, "l")))
	excluded := folder(t, map[string]string{forged: "x", workspace: "x", "a": token})
	for name, args := range map[string][]string{
		"a secret":            {named},
		"a secret, excluding": {"--exclude", forged, "--exclude", workspace, excluded},
		"a missing folder":    {filepath.Join(named, "no\n"+forged)},
		"a missing exclude":   {"--exclude", "x\n" + workspace, named},
		"a control file":      {folder(t, map[string]string{"a\n" + forged + "/.GITIGNORE": "x"})},
		"a send that changed": {"--send", strings.Repeat("1", 40), named},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGateway(t, http.StatusOK, nil)
			r := invoke(t, g.env, strings.NewReader(header), args...)
			require.Equal(t, 2, r.status, r.stderr)
			for line := range strings.SplitSeq(r.stdout+"\n"+r.stderr, "\n") {
				assert.False(t, strings.HasPrefix(line, "commit ") || strings.HasPrefix(line, "workspace "), "%q", line)
			}
			assert.Zero(t, g.posts.Load())
		})
	}
}

type closed struct{}

func (closed) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestAFailedWriteIsAFailure(t *testing.T) {
	t.Parallel()
	root := folder(t, map[string]string{"a": "x"})
	secret := folder(t, map[string]string{".env": "x"})
	for name, folder := range map[string]string{"a preview": root, "a refusal with a summary": secret} {
		t.Run(name, func(t *testing.T) {
			var stderr bytes.Buffer
			status := run(t.Context(), []string{folder}, func(string) string { return "" }, unread{t}, closed{}, &stderr)
			assert.Equal(t, 1, status)
			assert.Equal(t, "drydock-snapshot: cannot write to standard output: broken pipe\n", stderr.String())
		})
	}
}

func TestInterruptRemovesTheTemporaryDirectory(t *testing.T) {
	t.Parallel()
	for _, signal := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(signal.String(), func(t *testing.T) {
			root := folder(t, map[string]string{"a": "x"})
			commit := preview(t, root)
			arrived := make(chan struct{})
			g := newGateway(t, http.StatusOK, func(_ http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				close(arrived)
				<-r.Context().Done()
			})
			tmp := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "--send", commit, root) //nolint:gosec // this test binary
			// GOCOVERDIR: without it a binary built for coverage writes a warning on exit.
			cmd.Env = []string{"DRYDOCK_SNAPSHOT_TEST_RUN_MAIN=1", "TMPDIR=" + tmp, "HOME=" + t.TempDir(), "GOCOVERDIR=" + t.TempDir()}
			for name, value := range g.env {
				cmd.Env = append(cmd.Env, name+"="+value)
			}
			var stderr bytes.Buffer
			cmd.Stdin, cmd.Stderr = strings.NewReader(header), &stderr
			require.NoError(t, cmd.Start())
			select {
			case <-arrived:
			case <-ctx.Done():
				t.Fatal("the upload never arrived")
			}
			held := copies(t, tmp)
			require.Len(t, held, 1)
			require.NoError(t, cmd.Process.Signal(signal))
			var exit *exec.ExitError
			require.ErrorAs(t, cmd.Wait(), &exit)
			assert.Equal(t, 1, exit.ExitCode())
			assert.Equal(t, "drydock-snapshot: interrupted\n", stderr.String())
			assert.NoDirExists(t, held[0])
			assert.Equal(t, int32(1), g.posts.Load())
		})
	}
}

func TestList(t *testing.T) {
	t.Parallel()
	root := folder(t, map[string]string{"a": "x", "sub/b": "y", ".gitignore": "c\n", "c": "z"})
	plain := invoke(t, nil, unread{t}, root)
	listed := invoke(t, nil, unread{t}, "--list", root)
	require.Equal(t, 0, listed.status, listed.stderr)
	assert.Equal(t, "every file that goes in:\n  \".gitignore\"\n  \"a\"\n  \"sub/b\"\n"+
		"every name left out, and why:\n  \"c\"  ignored by .gitignore\n"+plain.stdout, listed.stdout)
	assert.NotContains(t, plain.stdout, "every name left out")

	// With a hit the list is printed too, and nothing offers the commit.
	secret := folder(t, map[string]string{"k": "-----BEGIN " + "RSA PRIVATE" + " KEY-----"})
	refusal := invoke(t, nil, unread{t}, "--list", secret)
	assert.Equal(t, 2, refusal.status)
	assert.True(t, strings.HasPrefix(refusal.stdout,
		"every file that goes in:\n  \"k\"\nevery name left out, and why:\n  none\nfolder: "), refusal.stdout)
	assert.NotContains(t, refusal.stdout, "\ncommit ")
}

// A reader that has gone, as with "| head", ends the command at its first write. The temporary directory is
// removed before anything is written, so no signal handling is needed for that.
func TestAClosedOutputLeavesNoTemporaryDirectory(t *testing.T) {
	t.Parallel()
	root := folder(t, map[string]string{"a": "x"})
	tmp := t.TempDir()
	read, write, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, read.Close())
	defer func() { _ = write.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], root) //nolint:gosec // this test binary
	cmd.Env = []string{"DRYDOCK_SNAPSHOT_TEST_RUN_MAIN=1", "TMPDIR=" + tmp, "HOME=" + t.TempDir(), "GOCOVERDIR=" + t.TempDir()}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = write, &stderr
	var exit *exec.ExitError
	require.ErrorAs(t, cmd.Run(), &exit)
	assert.Equal(t, syscall.SIGPIPE, exit.Sys().(syscall.WaitStatus).Signal())
	assert.Empty(t, stderr.String())
	left, err := os.ReadDir(tmp)
	require.NoError(t, err)
	require.Len(t, left, 1, "only the directory of the copies is left")
	assert.Equal(t, filepath.Base(parentOf(tmp)), left[0].Name())
	assert.Empty(t, copies(t, tmp))
}

// parentOf is the directory in tmp that the command makes its copies in.
func parentOf(tmp string) string {
	return filepath.Join(tmp, "drydock-snapshot."+strconv.Itoa(os.Geteuid()))
}

// copies lists what that directory holds.
func copies(t *testing.T, tmp string) []string {
	t.Helper()
	held, err := filepath.Glob(filepath.Join(parentOf(tmp), "*"))
	require.NoError(t, err)
	return held
}

// oldFolder makes a directory with a file in it, last changed twelve hours ago.
func oldFolder(t *testing.T, dir string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "repo"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "repo", "a"), []byte("x"), 0o600))
	then := time.Now().Add(-12 * time.Hour)
	require.NoError(t, os.Chtimes(dir, then, then))
	return dir
}

// leftBehind makes what a killed run leaves in tmp. name is digits, as the command's own names end.
func leftBehind(t *testing.T, tmp, name string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(parentOf(tmp), 0o700))
	return oldFolder(t, filepath.Join(parentOf(tmp), "drydock-snapshot-"+name))
}

func TestOldCopiesAreRemoved(t *testing.T) {
	root := folder(t, map[string]string{"a": "x"})
	commit := preview(t, root)
	g := newGateway(t, http.StatusOK, nil)
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"a preview", []string{root}},
		{"a list", []string{"--list", root}},
		{"a send", []string{"--send", commit, root}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			old := leftBehind(t, tmp, "1")
			young := filepath.Join(parentOf(tmp), "drydock-snapshot-2")
			require.NoError(t, os.Mkdir(young, 0o700))
			foreign := oldFolder(t, filepath.Join(parentOf(tmp), "drydock-snapshot-demo"))
			r := invoke(t, g.env, strings.NewReader(header), tc.args...)
			require.Equal(t, 0, r.status, r.stderr)
			assert.Empty(t, r.stderr)
			assert.NoDirExists(t, old)
			assert.Equal(t, []string{young, foreign}, copies(t, tmp))
		})
	}
}

// A folder of yours in the temporary directory stays, whatever its name, when it is packed and when another is.
func TestAFolderInTheTemporaryDirectoryStays(t *testing.T) {
	other := folder(t, map[string]string{"a": "x"})
	for _, name := range []string{"drydock-snapshot-demo", "drydock-snapshot-2024"} {
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			mine := oldFolder(t, filepath.Join(tmp, name))
			preview(t, mine)
			require.FileExists(t, filepath.Join(mine, "repo", "a"))
			preview(t, other)
			assert.FileExists(t, filepath.Join(mine, "repo", "a"))
		})
	}
}

func TestADirectoryOfCopiesThatIsNotPrivate(t *testing.T) {
	root := folder(t, map[string]string{"a": "x"})
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, tmp string) string // returns what has to stay
	}{
		{"writable by others", func(t *testing.T, tmp string) string {
			t.Helper()
			old := leftBehind(t, tmp, "1")
			require.NoError(t, os.Chmod(parentOf(tmp), 0o777)) //nolint:gosec // what the command must refuse
			return old
		}},
		{"a link", func(t *testing.T, tmp string) string {
			t.Helper()
			target := t.TempDir()
			old := oldFolder(t, filepath.Join(target, "drydock-snapshot-1"))
			require.NoError(t, os.Symlink(target, parentOf(tmp)))
			return old
		}},
		{"a file", func(t *testing.T, tmp string) string {
			t.Helper()
			require.NoError(t, os.WriteFile(parentOf(tmp), []byte("x"), 0o600))
			return parentOf(tmp)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			kept := tc.prepare(t, tmp)
			r := invoke(t, nil, unread{t}, root)
			assert.Equal(t, 2, r.status)
			assert.Empty(t, r.stdout)
			assert.Contains(t, r.stderr, parentOf(tmp))
			assert.Contains(t, r.stderr, "must be a directory, not a link")
			_, err := os.Lstat(kept)
			assert.NoError(t, err)
		})
	}
}

func TestAFolderAmongTheCopiesIsRefused(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	mine := leftBehind(t, tmp, "1")
	r := invoke(t, nil, unread{t}, mine)
	assert.Equal(t, 2, r.status)
	assert.Contains(t, r.stderr, "where drydock-snapshot keeps its copies")
	assert.FileExists(t, filepath.Join(mine, "repo", "a"))
}

// The run goes on, and says nothing, when an old copy cannot be removed or the copies cannot be listed.
func TestAnOldCopyThatStays(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes and lists everything")
	}
	root := folder(t, map[string]string{"a": "x"})
	for _, tc := range []struct {
		name string
		shut func(tmp, old string) string // the directory that loses a permission
		mode os.FileMode
	}{
		{"it cannot be removed", func(_, old string) string { return filepath.Join(old, "repo") }, 0o500},
		{"the copies cannot be listed", func(tmp, _ string) string { return parentOf(tmp) }, 0o300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			old := leftBehind(t, tmp, "4141")
			shut := tc.shut(tmp, old)
			require.NoError(t, os.Chmod(shut, tc.mode))
			t.Cleanup(func() { assert.NoError(t, os.Chmod(shut, 0o700)) }) //nolint:gosec // so the test can clean up
			r := invoke(t, nil, unread{t}, root)
			assert.Equal(t, 0, r.status, r.stderr)
			assert.Empty(t, r.stderr)
			assert.NotContains(t, r.stdout, "4141")
			assert.FileExists(t, filepath.Join(old, "repo", "a"))
		})
	}
}

// A run whose upload has gone on keeps its copy, however old it looks. One that was killed leaves it, and a
// later run removes it.
func TestACopyStaysWhileItsRunLives(t *testing.T) {
	root := folder(t, map[string]string{"a": "x"})
	commit := preview(t, root)
	arrived := make(chan struct{})
	g := newGateway(t, http.StatusOK, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(arrived)
		<-r.Context().Done()
	})
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "--send", commit, root) //nolint:gosec // this test binary
	cmd.Env = []string{"DRYDOCK_SNAPSHOT_TEST_RUN_MAIN=1", "TMPDIR=" + tmp, "HOME=" + t.TempDir(), "GOCOVERDIR=" + t.TempDir()}
	for name, value := range g.env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	cmd.Stdin = strings.NewReader(header)
	require.NoError(t, cmd.Start())
	select {
	case <-arrived:
	case <-ctx.Done():
		t.Fatal("the upload never arrived")
	}
	held := copies(t, tmp)
	require.Len(t, held, 1)
	then := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(held[0], then, then))

	preview(t, root)
	assert.DirExists(t, held[0], "the run is alive")

	require.NoError(t, cmd.Process.Kill())
	var exit *exec.ExitError
	require.ErrorAs(t, cmd.Wait(), &exit)
	require.DirExists(t, held[0], "a killed run removes nothing")
	preview(t, root)
	assert.NoDirExists(t, held[0])
}
