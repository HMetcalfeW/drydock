package snapshotstore_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/snapshot"
	"github.com/HMetcalfeW/drydock/internal/snapshotstore"
)

const (
	fingerprint = "0123456789abcdef"
	serviceURL  = "https://drydock-snapshots.kagent.svc/"
)

// drydock is a real store behind a loopback gateway that does with an upload what the orchestration filter is
// planned to do.
type drydock struct {
	gateway, reads *httptest.Server
	ca             string      // the certificate of both, as a PEM file
	packs          chan []byte // what the gateway was sent
}

func bearer() string { return "Bearer " + strings.Repeat("t", 32) }

func start(t *testing.T, limitMiB int) *drydock {
	t.Helper()
	store, err := snapshotstore.New(snapshotstore.Config{
		Root: t.TempDir(), LimitMiB: limitMiB, StorageMiB: 64, Keep: time.Hour, Logger: slog.New(slog.DiscardHandler),
	})
	require.NoError(t, err)
	writes := httptest.NewServer(store.WriteHandler()) // plain HTTP, as the filter reaches it
	t.Cleanup(writes.Close)
	d := &drydock{reads: httptest.NewTLSServer(store.ReadHandler()), packs: make(chan []byte, 2)}
	t.Cleanup(d.reads.Close)
	d.gateway = httptest.NewTLSServer(d.filter(writes.URL))
	t.Cleanup(d.gateway.Close)
	d.ca = filepath.Join(t.TempDir(), "ca.pem")
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: d.reads.Certificate().Raw})
	require.NoError(t, os.WriteFile(d.ca, certificate, 0o600))
	return d
}

func (d *drydock) filter(store string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != bearer() || r.Method != http.MethodPost || r.URL.Path != "/snapshots" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		pack, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		d.packs <- pack
		relay, err := http.NewRequestWithContext(r.Context(), http.MethodPost, store+"/snapshots/"+fingerprint,
			bytes.NewReader(pack))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		res, err := http.DefaultClient.Do(relay)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = res.Body.Close() }()
		body, err := io.ReadAll(res.Body)
		var held snapshotstore.Snapshot
		if err == nil && res.StatusCode == http.StatusOK && json.Unmarshal(body, &held) == nil {
			body, err = json.Marshal(map[string]any{
				"workspace": map[string]string{"url": serviceURL + fingerprint + "/" + held.Commit, "commit": held.Commit},
				"files":     held.Files, "bytes": held.Bytes,
			})
		}
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(res.StatusCode)
		_, _ = w.Write(body)
	}
}

// send previews the folder and sends it, as the two calls of drydock-snapshot do.
func (d *drydock) send(t *testing.T, folder string) (commit, line string, err error) {
	t.Helper()
	s, err := snapshot.Take(t.Context(), folder, snapshot.Options{MaxMiB: snapshot.DefaultMaxMiB})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.Empty(t, s.Hits)
	env := map[string]string{"DRYDOCK_GATEWAY_URL": d.gateway.URL, "DRYDOCK_GATEWAY_CA": d.ca}
	g, err := snapshot.NewGateway(func(name string) string { return env[name] },
		strings.NewReader(`{"Authorization":"`+bearer()+`"}`))
	require.NoError(t, err)
	line, err = g.Send(t.Context(), s)
	return s.Commit, line, err
}

// clone does with a workspace what kagent does: ls-remote, a fetch of the commit alone and a checkout. The
// service's name leads to the read server, as it would inside the cluster.
func (d *drydock) clone(t *testing.T, url, commit string) string {
	t.Helper()
	dir := t.TempDir()
	remote := func(args ...string) string {
		return git(t, dir, append([]string{
			"-c", "url." + d.reads.URL + "/.insteadOf=" + serviceURL, "-c", "http.sslCAInfo=" + d.ca,
		}, args...)...)
	}
	assert.Contains(t, remote("ls-remote", url), commit+"\trefs/heads/main")
	git(t, dir, "init", "--quiet")
	remote("fetch", "--quiet", "--no-tags", "--depth=1", url, commit)
	git(t, dir, "checkout", "--quiet", "FETCH_HEAD")
	return dir
}

// git runs this computer's git with nothing of the user's configuration.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // test
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "LANG=C", "HOME=" + dir, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=drydock", "GIT_AUTHOR_EMAIL=test@drydock.invalid",
		"GIT_COMMITTER_NAME=drydock", "GIT_COMMITTER_EMAIL=test@drydock.invalid",
	}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return string(out)
}

func write(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		full := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o700))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
	}
}

// contents is every file and link below dir, but for .git: its mode and its target or the hash of its bytes.
func contents(t *testing.T, dir string) map[string]string {
	t.Helper()
	found := map[string]string{}
	require.NoError(t, filepath.WalkDir(dir, func(p string, entry fs.DirEntry, err error) error {
		require.NoError(t, err)
		switch {
		case entry.Name() == ".git":
			return filepath.SkipDir
		case entry.IsDir():
			return nil
		}
		name, err := filepath.Rel(dir, p)
		require.NoError(t, err)
		info, err := entry.Info()
		require.NoError(t, err)
		if info.Mode()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			require.NoError(t, err)
			found[name] = "link to " + target
			return nil
		}
		data, err := os.ReadFile(p) //nolint:gosec // test
		require.NoError(t, err)
		found[name] = fmt.Sprintf("executable %t, %x", info.Mode()&0o100 != 0, sha256.Sum256(data))
		return nil
	}))
	return found
}

// deltas counts the objects that the pack holds as deltas.
func deltas(t *testing.T, pack []byte) (n int) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sent.pack"), pack, 0o600))
	git(t, dir, "index-pack", "sent.pack")
	for line := range strings.SplitSeq(git(t, dir, "verify-pack", "-v", "sent.idx"), "\n") {
		if len(strings.Fields(line)) == 7 {
			n++
		}
	}
	return n
}

func random(seed byte, size int) []byte {
	data := make([]byte, size)
	_, _ = rand.NewChaCha8([32]byte{seed}).Read(data)
	return data
}

func TestClientAndStore(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		make func(t *testing.T, root string)
		left []string // what the folder holds that the checkout does not
	}{
		{name: "a plain folder", make: func(t *testing.T, root string) {
			t.Helper()
			every := make([]byte, 256)
			for i := range every {
				every[i] = byte(i)
			}
			write(t, root, map[string]string{
				"with space": "a", "-dash": "b", `quo"te`: "c", `back\slash`: "d", "new\nline": "e", "é/ü": "f",
				"a/b/c/deep": "g", "empty": "", "binary": string(every), "crlf": "one\r\ntwo\r\n", "run.sh": "#!/bin/sh\n",
			})
			require.NoError(t, os.Chmod(filepath.Join(root, "run.sh"), 0o700)) //nolint:gosec // an executable to keep
			for name, target := range map[string]string{"in": "with space", "up": "../outside", "absolute": "/etc/hosts", "dangling": "nothing"} {
				require.NoError(t, os.Symlink(target, filepath.Join(root, name)))
			}
		}},
		{name: "a work tree with uncommitted work", make: func(t *testing.T, root string) {
			t.Helper()
			write(t, root, map[string]string{".gitignore": "*.log\nbuild/\n", "changed": "before", "gone": "x"})
			git(t, root, "init", "--quiet")
			git(t, root, "add", "-A")
			git(t, root, "commit", "--quiet", "-m", "first")
			require.NoError(t, os.Remove(filepath.Join(root, "gone")))
			write(t, root, map[string]string{"changed": "after", "untracked": "y", "ignored.log": "z", "build/out": "o"})
		}, left: []string{"ignored.log", "build/out"}},
		{name: "files that are nearly equal, small and large", make: func(t *testing.T, root string) {
			t.Helper()
			one := random(1, 3<<19)
			two := slices.Clone(one)
			two[100] ^= 1
			lines := strings.Repeat("a line that both files hold\n", 100)
			files := map[string]string{"one": string(one), "two": string(two), "small": lines + "1\n", "alike": lines + "2\n"}
			for i := range 20 {
				name := fmt.Sprintf("file-%02d", i)
				files["a/"+name], files["b/"+name] = name, name
			}
			files["b/file-19"] = "another"
			write(t, root, files)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, root := start(t, 8), t.TempDir()
			tc.make(t, root)
			commit, line, err := d.send(t, root)
			require.NoError(t, err)
			url := serviceURL + fingerprint + "/" + commit
			require.Equal(t, `workspace {"url":"`+url+`","commit":"`+commit+`"}`, line)

			want := contents(t, root)
			for _, name := range tc.left {
				require.Contains(t, want, name)
				delete(want, name)
			}
			assert.Equal(t, want, contents(t, d.clone(t, url, commit)))
			assert.Zero(t, deltas(t, <-d.packs))
		})
	}
}

func TestClientAndStoreAnswers(t *testing.T) {
	t.Parallel()
	t.Run("a folder over the store's limit", func(t *testing.T) {
		t.Parallel()
		d, root := start(t, 1), t.TempDir()
		write(t, root, map[string]string{"big": string(random(2, 2<<20))})
		_, line, err := d.send(t, root)
		require.ErrorContains(t, err, "status 413: the snapshot is too large")
		require.ErrorContains(t, err, "(limit 1 MiB, this snapshot about 3 MiB)")
		assert.Empty(t, line)
		// Not a refusal, so the command exits with 1: the pack had left the computer.
		var refusal *snapshot.Refusal
		assert.NotErrorAs(t, err, &refusal)
	})
	t.Run("a second send of the same snapshot", func(t *testing.T) {
		t.Parallel()
		d, root := start(t, 1), t.TempDir()
		write(t, root, map[string]string{"a": "x"})
		_, first, err := d.send(t, root)
		require.NoError(t, err)
		_, second, err := d.send(t, root)
		require.NoError(t, err)
		assert.Equal(t, first, second)
		assert.Len(t, d.packs, 2, "both reached the store")
	})
}
