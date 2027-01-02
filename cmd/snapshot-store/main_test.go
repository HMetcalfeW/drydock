package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/snapshotstore"
)

const fingerprint = "0123456789abcdef"

func environment(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func valid(t *testing.T) map[string]string {
	t.Helper()
	return map[string]string{
		writeAddrVar: "127.0.0.1:0", readAddrVar: "127.0.0.1:0", rootVar: t.TempDir(),
		certVar: bundle(t), limitVar: "4", storageVar: "64", keepVar: "5",
	}
}

// bundle is a key and a self-signed certificate for 127.0.0.1 in one file.
func bundle(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	encoded, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "bundle.pem")
	require.NoError(t, os.WriteFile(path, append(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...), 0o600))
	return path
}

func TestParse(t *testing.T) {
	t.Parallel()
	full := map[string]string{rootVar: "/var/snapshots", limitVar: "250", storageVar: "1024", keepVar: "60"}
	got, err := parse(environment(full))
	require.NoError(t, err)
	assert.Equal(t, ":8080", got.writeAddr)
	assert.Equal(t, ":8443", got.readAddr)
	assert.Equal(t, defaultCert, got.cert)
	assert.Equal(t, time.Minute, got.sweepEvery)
	assert.Equal(t, "/var/snapshots", got.store.Root)
	assert.Equal(t, 250, got.store.LimitMiB)
	assert.Equal(t, 1024, got.store.StorageMiB)
	assert.Equal(t, time.Hour, got.store.Keep)

	for name, values := range map[string][]string{
		limitVar:   {"1", "102400"},
		storageVar: {"64", "102400"},
		keepVar:    {"5", "1440"},
	} {
		for _, value := range values {
			t.Run(name+" accepts "+value, func(t *testing.T) {
				changed := map[string]string{name: value}
				_, err := parse(func(n string) string {
					if v, ok := changed[n]; ok {
						return v
					}
					return full[n]
				})
				assert.NoError(t, err)
			})
		}
	}
	for name, values := range map[string][]string{
		rootVar:    {"", "relative/dir", "/", "/tmp/.."},
		limitVar:   {"", "0", "102401", "1.5", "-1", "a"},
		storageVar: {"", "63", "102401", "a"},
		keepVar:    {"", "4", "1441", "60m"},
	} {
		for _, value := range values {
			t.Run(name+" refuses "+value, func(t *testing.T) {
				_, err := parse(func(n string) string {
					if n == name {
						return value
					}
					return full[n]
				})
				assert.ErrorContains(t, err, name)
			})
		}
	}
}

func TestRunRefusesToStart(t *testing.T) {
	t.Parallel()
	busy, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = busy.Close() })
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o600))
	empty := filepath.Join(t.TempDir(), "empty")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	for _, tc := range []struct{ name, variable, value string }{
		{"a bad number", limitVar, "none"},
		{"no certificate", certVar, file + ".absent"},
		{"a certificate that does not parse", certVar, file},
		{"an empty certificate", certVar, empty},
		{"a root under a file", rootVar, filepath.Join(file, "root")},
		{"a write address in use", writeAddrVar, busy.Addr().String()},
		{"a read address in use", readAddrVar, busy.Addr().String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := valid(t)
			values[tc.variable] = tc.value
			err := run(t.Context(), environment(values), slog.New(slog.DiscardHandler), func(net.Addr, net.Addr) {
				t.Error("started")
			})
			assert.ErrorContains(t, err, tc.variable)
		})
	}
}

// git runs this computer's git with nothing of the user's configuration.
func git(t *testing.T, dir, stdin string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // test
	cmd.Dir = dir
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"), "LANG=C", "HOME=" + dir, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=drydock", "GIT_AUTHOR_EMAIL=snapshot@drydock.invalid",
		"GIT_COMMITTER_NAME=drydock", "GIT_COMMITTER_EMAIL=snapshot@drydock.invalid",
	}, env...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	require.NoError(t, cmd.Run(), errs.String())
	return out.String()
}

// snapshot is a commit of one file and its pack.
func snapshot(t *testing.T) (head, pack string) {
	t.Helper()
	src := t.TempDir()
	git(t, src, "", nil, "init", "--quiet")
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("alpha\n"), 0o600))
	git(t, src, "", nil, "add", "a.txt")
	tree := strings.TrimSpace(git(t, src, "", nil, "write-tree"))
	head = strings.TrimSpace(git(t, src, "", nil, "commit-tree", "-m", "snapshot", tree))
	return head, git(t, src, head+"\n", nil, "pack-objects", "--stdout", "--revs", "--quiet")
}

func TestRunServesBothListeners(t *testing.T) {
	t.Parallel()
	values := valid(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	addresses := make(chan [2]string, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, environment(values), slog.New(slog.DiscardHandler), func(write, read net.Addr) {
			addresses <- [2]string{write.String(), read.String()}
		})
	}()
	var open [2]string
	select {
	case open = <-addresses:
	case err := <-done:
		require.NoError(t, err)
		t.Fatal("stopped")
	}
	writes, reads := "http://"+open[0], "https://"+open[1]

	head, pack := snapshot(t)

	roots := x509.NewCertPool()
	data, err := os.ReadFile(values[certVar])
	require.NoError(t, err)
	require.True(t, roots.AppendCertsFromPEM(data))
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}}
	call := func(method, url, body string) (int, string) {
		r, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
		require.NoError(t, err)
		response, err := client.Do(r)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		answer, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return response.StatusCode, string(answer)
	}

	status, body := call(http.MethodGet, writes+"/readyz", "")
	assert.Equal(t, http.StatusOK, status, body)
	status, body = call(http.MethodPost, writes+"/snapshots/"+fingerprint, pack)
	require.Equal(t, http.StatusOK, status, body)
	var stored struct{ Commit string }
	require.NoError(t, json.Unmarshal([]byte(body), &stored))
	assert.Equal(t, head, stored.Commit)

	path := "/" + fingerprint + "/" + head
	status, body = call(http.MethodGet, writes+"/snapshots"+path, "")
	assert.Equal(t, http.StatusOK, status)
	assert.JSONEq(t, `{"files":1,"bytes":4096}`, body)
	status, _ = call(http.MethodGet, reads+path+"/info/refs?service=git-upload-pack", "")
	assert.Equal(t, http.StatusOK, status)

	// Neither listener answers the other's paths.
	for _, wrong := range []struct{ method, url string }{
		{http.MethodGet, writes + path + "/info/refs?service=git-upload-pack"},
		{http.MethodPost, writes + path + "/git-upload-pack"},
		{http.MethodPost, reads + "/snapshots/" + fingerprint},
		{http.MethodGet, reads + "/snapshots" + path},
		{http.MethodGet, reads + "/readyz"},
	} {
		status, body = call(wrong.method, wrong.url, "")
		assert.Equal(t, http.StatusNotFound, status, "%s %s", wrong.method, wrong.url)
		assert.JSONEq(t, `{"error":"not_found"}`, body)
	}

	refs := git(t, t.TempDir(), "", []string{"GIT_SSL_CAINFO=" + values[certVar]}, "ls-remote", reads+path)
	assert.Contains(t, refs, head+"\trefs/heads/main")

	client.CloseIdleConnections()
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("did not stop")
	}
}

// start serves cfg until the test ends it. done gets what serve returned.
func start(t *testing.T, cfg config) (write, read string, stop context.CancelFunc, done chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	addresses := make(chan [2]string, 1)
	done = make(chan error, 1)
	go func() {
		done <- serve(ctx, cfg, slog.New(slog.DiscardHandler), func(w, r net.Addr) { addresses <- [2]string{w.String(), r.String()} })
	}()
	select {
	case open := <-addresses:
		return open[0], open[1], cancel, done
	case err := <-done:
		require.NoError(t, err)
		t.Fatal("stopped")
		return "", "", nil, nil
	}
}

func upload(ctx context.Context, address, pack string) (int, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+address+"/snapshots/"+fingerprint,
		strings.NewReader(pack))
	if err != nil {
		return 0, err
	}
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		return 0, err
	}
	return response.StatusCode, response.Body.Close()
}

func stopped(t *testing.T, done chan error, within time.Duration) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(within):
		t.Fatalf("still serving after %s", within)
		return nil
	}
}

func TestServers(t *testing.T) {
	t.Parallel()
	writer, reader := servers(t.Context(), t.Context(), &snapshotstore.Store{}, nil)
	assert.Equal(t, time.Hour, writer.ReadTimeout)
	assert.Equal(t, 70*time.Minute, writer.WriteTimeout)
	assert.Equal(t, 30*time.Second, reader.ReadTimeout)
	assert.Equal(t, 6*time.Minute, reader.WriteTimeout, "longer than git may take")
	assert.Equal(t, uint16(tls.VersionTLS12), reader.TLSConfig.MinVersion)
}

func TestServeSweeps(t *testing.T) {
	t.Parallel()
	cfg, err := parse(environment(valid(t)))
	require.NoError(t, err)
	var later atomic.Int64
	cfg.store.Now = func() time.Time { return time.Unix(later.Load(), 0) }
	cfg.sweepEvery = 10 * time.Millisecond
	write, _, stop, done := start(t, cfg)
	head, pack := snapshot(t)
	status, err := upload(t.Context(), write, pack)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	kept := filepath.Join(cfg.store.Root, fingerprint, head)
	require.DirExists(t, kept)

	later.Store(int64(cfg.store.Keep / time.Second))
	assert.Eventually(t, func() bool {
		_, err := os.Stat(kept)
		return os.IsNotExist(err)
	}, 10*time.Second, 10*time.Millisecond)
	http.DefaultClient.CloseIdleConnections()
	stop()
	require.NoError(t, stopped(t, done, 30*time.Second))
}

// A clone that is being served at a signal finishes; a check that runs is ended at once. Not parallel: it
// puts its own git first on PATH.
func TestShutdownEndsAnUploadAndNotAClone(t *testing.T) {
	found, err := exec.LookPath("git")
	require.NoError(t, err)
	head, pack := snapshot(t)
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	appeared := func(name string) func() bool {
		return func() bool {
			_, err := os.Stat(at(name))
			return err == nil
		}
	}
	// The check waits while "hold" exists, and the answer to a fetch waits for "go".
	text := "#!/bin/sh\nd='" + dir + "'\ncase \"$*\" in\n" +
		"*index-pack*) if [ -e \"$d/hold\" ]; then : >\"$d/checking\"; sleep 60; fi; exec '" + found + "' \"$@\" ;;\n" +
		"*upload-pack*) cat >\"$d/in.$$\"\n" +
		"  if grep -q command=fetch \"$d/in.$$\"; then : >\"$d/cloning\"; n=0; while [ ! -e \"$d/go\" ] && [ $n -lt 3000 ]; do sleep 0.02; n=$((n+1)); done; fi\n" +
		"  exec '" + found + "' \"$@\" <\"$d/in.$$\" ;;\n" +
		"*) exec '" + found + "' \"$@\" ;;\nesac\n"
	require.NoError(t, os.WriteFile(at("git"), []byte(text), 0o700)) //nolint:gosec // a test stub
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	values := valid(t)
	cfg, err := parse(environment(values))
	require.NoError(t, err)
	write, read, stop, done := start(t, cfg)
	status, err := upload(t.Context(), write, pack)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)

	clone := exec.CommandContext(t.Context(), found, "clone", "--quiet", "--depth=1", //nolint:gosec // test
		"https://"+read+"/"+fingerprint+"/"+head, at("copy"))
	clone.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_SSL_CAINFO=" + values[certVar],
	}
	var said bytes.Buffer
	clone.Stderr = &said
	cloned := make(chan error, 1)
	go func() { cloned <- clone.Run() }()
	require.Eventually(t, appeared("cloning"), 30*time.Second, 10*time.Millisecond)

	require.NoError(t, os.WriteFile(at("hold"), nil, 0o600))
	answered := make(chan int, 1)
	go func() {
		status, _ := upload(t.Context(), write, pack)
		answered <- status
	}()
	require.Eventually(t, appeared("checking"), 30*time.Second, 10*time.Millisecond)

	stop()
	select {
	case status := <-answered:
		assert.Equal(t, http.StatusInternalServerError, status)
	case <-time.After(shutdownTimeout / 2):
		t.Fatal("the upload did not end")
	}
	select {
	case err := <-done:
		t.Fatalf("stopped while a clone was being served: %v", err)
	default:
	}
	require.NoError(t, os.WriteFile(at("go"), nil, 0o600))
	require.NoError(t, <-cloned, said.String())
	assert.FileExists(t, filepath.Join(at("copy"), "a.txt"))
	require.NoError(t, stopped(t, done, shutdownTimeout/2))
}

// A body that has stalled does not hold the shutdown.
func TestShutdownEndsAStalledUpload(t *testing.T) {
	t.Parallel()
	cfg, err := parse(environment(valid(t)))
	require.NoError(t, err)
	write, _, stop, done := start(t, cfg)
	stalled, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", write)
	require.NoError(t, err)
	defer func() { _ = stalled.Close() }()
	_, err = io.WriteString(stalled, "POST /snapshots/"+fingerprint+" HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\nPACK")
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		found, err := filepath.Glob(filepath.Join(cfg.store.Root, "incoming-*", "objects", "pack", "incoming"))
		return err == nil && len(found) == 1
	}, 30*time.Second, 10*time.Millisecond)

	stop()
	require.NoError(t, stopped(t, done, shutdownTimeout/2), "a signal ends the upload and the store exits 0")
	require.NoError(t, stalled.SetReadDeadline(time.Now().Add(shutdownTimeout)))
	reply, err := io.ReadAll(stalled)
	require.NoError(t, err)
	assert.Contains(t, string(reply), "500 Internal Server Error")
	assert.Contains(t, string(reply), `{"error":"internal"}`)
}

// While a request holds one server open, the other takes nothing new.
func TestShutDownStopsBothServersAtOnce(t *testing.T) {
	t.Parallel()
	inHandler, release := make(chan struct{}), make(chan struct{})
	serving := func() (*http.Server, string) {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			inHandler <- struct{}{}
			<-release
		})}
		go func() { _ = server.Serve(listener) }()
		t.Cleanup(func() { _ = server.Close() })
		return server, listener.Addr().String()
	}
	first, address := serving()
	second, other := serving()
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address, nil)
		if err != nil {
			return
		}
		if response, err := http.DefaultClient.Do(r); err == nil {
			_ = response.Body.Close()
		}
	}()
	<-inHandler

	done := make(chan error, 1)
	go func() { done <- shutDown(first, second) }()
	assert.Eventually(t, func() bool {
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", other)
		if err == nil {
			_ = conn.Close()
		}
		return err != nil
	}, shutdownTimeout/3, 20*time.Millisecond)
	close(release)
	require.NoError(t, stopped(t, done, shutdownTimeout))
	<-answered
}

func TestImage(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../images/snapshot-store/Dockerfile")
	require.NoError(t, err)
	file := string(data)
	stages := strings.Split(file, "\nFROM ")
	runtime := stages[len(stages)-1]
	base, _, _ := strings.Cut(runtime, "\n")
	assert.Equal(t, "scratch", base, "the image holds only what is copied into it")
	assert.Contains(t, runtime, "\nUSER 65532:65532\n")
	assert.Contains(t, runtime, "\nENTRYPOINT [\"/snapshot-store\"]\n")
	assert.NotContains(t, runtime, "\nRUN ", "nothing is installed")
	var kagent []string
	for _, stage := range stages[1:] {
		if from, _, _ := strings.Cut(stage, "\n"); strings.HasSuffix(from, " AS kagent") {
			kagent = append(kagent, stage)
		}
	}
	require.Len(t, kagent, 1, "git comes from one stage, named kagent")
	assert.Regexp(t, `^ghcr\.io/kagent-dev/kagent/golang-adk@sha256:[0-9a-f]{64} AS kagent\n`, kagent[0])
	assert.NotContains(t, kagent[0], "\nRUN ", "nothing runs in it")
	assert.Regexp(t, `(?m)^FROM .*\bgolang:[^@\s]+@sha256:`, file, "the builder is pinned by digest")
}
