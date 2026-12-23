package snapshotstore

import (
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testCA signs the certificates of these tests, as the servicedns signer signs the pod's.
var testCA = sync.OnceValues(func() (*x509.Certificate, *ecdsa.PrivateKey) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1000), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		panic(err)
	}
	return ca, key
})

// testPEM is a key and a certificate for 127.0.0.1 in one file, as the pod's bundle is.
func testPEM(t *testing.T, serial int64) []byte {
	t.Helper()
	ca, caKey := testCA()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "test"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	require.NoError(t, err)
	encoded, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return append(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
}

func TestClone(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 4)
	// Over core.bigFileThreshold: it is served without being held in memory.
	files := map[string]string{"a.txt": "alpha\n", "big.bin": strings.Repeat("z", 2*testMiB), "sub/b.txt": "beta\n"}
	src := source(t, files)
	head := commitTree(t, src)
	require.Equal(t, http.StatusOK, e.post(t, caller, packObjects(t, src, nil, head)).status)

	bundle := filepath.Join(t.TempDir(), "bundle.pem")
	require.NoError(t, os.WriteFile(bundle, testPEM(t, 1), 0o600))
	certificate, err := Certificate(bundle, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	seen := &logBuffer{}
	handler := e.store.ReadHandler()
	// Not httptest: it adds a certificate of its own, which a client that sends no server name would get.
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &http.Server{
		ReadHeaderTimeout: time.Minute,
		TLSConfig:         &tls.Config{GetCertificate: certificate, MinVersion: tls.VersionTLS12},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = seen.Write([]byte(r.Method + " " + r.Proto + " " + r.Header.Get("Git-Protocol") + "\n"))
			handler.ServeHTTP(w, r)
		}),
	}
	go func() { _ = server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() { _ = server.Close() })
	base := "https://" + listener.Addr().String() + "/"
	url := base + caller + "/" + head
	authority := filepath.Join(t.TempDir(), "ca.pem")
	ca, _ := testCA()
	require.NoError(t, os.WriteFile(authority, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}), 0o600))
	trust := []string{"GIT_SSL_CAINFO=" + authority}

	for _, protocol := range []string{"0", "2"} {
		t.Run("protocol "+protocol, func(t *testing.T) {
			dir := t.TempDir()
			git := func(args ...string) string {
				out, err := runGit(t, dir, trust, "", append([]string{"-c", "protocol.version=" + protocol}, args...)...)
				require.NoError(t, err, out)
				return out
			}
			refs := git("ls-remote", url)
			assert.Contains(t, refs, head+"\tHEAD")
			assert.Contains(t, refs, head+"\trefs/heads/main")
			git("init", "--quiet")
			git("remote", "add", "origin", url)
			git("fetch", "--quiet", "--no-tags", "--depth=1", "origin", head)
			git("checkout", "--quiet", "FETCH_HEAD")
			assert.Equal(t, head, strings.TrimSpace(git("rev-parse", "HEAD")))
			for name, content := range files {
				got, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // test
				require.NoError(t, err)
				assert.Equal(t, content, string(got), name)
			}
		})
	}
	assert.Contains(t, seen.String(), "HTTP/2.0 version=2")

	t.Run("a push is refused", func(t *testing.T) {
		out, err := runGit(t, src, trust, "", "push", url, head+":refs/heads/other")
		assert.Error(t, err, out)
	})
	t.Run("another caller's path has nothing", func(t *testing.T) {
		out, err := runGit(t, t.TempDir(), trust, "", "ls-remote", base+otherCaller+"/"+head)
		assert.Error(t, err, out)
	})
}

func TestReadRequests(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	body, head := simple(t, map[string]string{"a": "alpha"})
	require.Equal(t, http.StatusOK, e.post(t, caller, body).status)
	base := "/" + caller + "/" + head
	refs := base + "/info/refs?service=git-upload-pack"
	fetch := base + "/git-upload-pack"
	zipped := func(data []byte) []byte {
		var b bytes.Buffer
		w := gzip.NewWriter(&b)
		_, err := w.Write(data)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		return b.Bytes()
	}
	lsRefs := []byte("0014command=ls-refs\n00010000")

	do := func(t *testing.T, method, path string, body []byte, header ...string) answer {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewReader(body))
		for i := 0; i < len(header); i += 2 {
			r.Header.Set(header[i], header[i+1])
		}
		return serve(t, e.store.ReadHandler(), r)
	}

	t.Run("the advertisement names the service before protocol 2", func(t *testing.T) {
		for version, named := range map[string]bool{
			"": true, "version=0": true, "version=1": true, "version=2": false,
			// Not a version: git is not given it.
			"version=3": true, "version=2:x": true,
		} {
			got := do(t, http.MethodGet, refs, nil, "Git-Protocol", version)
			require.Equal(t, http.StatusOK, got.status)
			assert.Equal(t, "application/x-git-upload-pack-advertisement", got.header.Get("Content-Type"))
			assert.Equal(t, named, strings.HasPrefix(got.raw, serviceLine), "%q", version)
			assert.Equal(t, version == "version=2", strings.Contains(got.raw, "version 2"), "%q: %q", version, got.raw)
		}
	})
	t.Run("a packed request", func(t *testing.T) {
		got := do(t, http.MethodPost, fetch, zipped(lsRefs), "Git-Protocol", "version=2", "Content-Encoding", "gzip")
		assert.Equal(t, http.StatusOK, got.status)
		assert.Equal(t, "application/x-git-upload-pack-result", got.header.Get("Content-Type"))
		assert.Contains(t, got.raw, head+" refs/heads/main")
	})
	for _, tc := range []struct {
		name, method, path string
		body               []byte
		encoding           string
		status             int
		code               string
	}{
		{name: "a body over 64 KiB", method: "POST", path: fetch, body: make([]byte, maxRequestBytes+1), status: 413, code: "too_large"},
		{name: "a body that unpacks to more", method: "POST", path: fetch, body: zipped(make([]byte, 10*testMiB)), encoding: "gzip", status: 413, code: "too_large"},
		{name: "not gzip", method: "POST", path: fetch, body: []byte("x"), encoding: "gzip", status: 400, code: "bad_request"},
		{name: "cut gzip", method: "POST", path: fetch, body: zipped(lsRefs)[:15], encoding: "gzip", status: 400, code: "bad_request"},
		{name: "receive-pack refs", method: "GET", path: base + "/info/refs?service=git-receive-pack"},
		{name: "receive-pack", method: "POST", path: base + "/git-receive-pack"},
		{name: "dumb refs", method: "GET", path: base + "/info/refs"},
		{name: "a dumb file", method: "GET", path: base + "/HEAD"},
		{name: "a pack list", method: "GET", path: base + "/objects/info/packs"},
		{name: "the config", method: "GET", path: base + "/config"},
		{name: "a path with ..", method: "GET", path: base + "/../" + head + "/info/refs?service=git-upload-pack"},
		{name: "an encoded path", method: "GET", path: "/%30" + base[2:] + "/info/refs?service=git-upload-pack"},
		{name: "a query on the fetch", method: "POST", path: fetch + "?x=1"},
		{name: "POST of the refs", method: "POST", path: refs},
		{name: "GET of the fetch", method: "GET", path: fetch},
		{name: "HEAD of the refs", method: "HEAD", path: refs},
		{name: "an upload", method: "POST", path: "/snapshots/" + caller},
		{name: "the metadata", method: "GET", path: "/snapshots/" + caller + "/" + head},
		{name: "readyz", method: "GET", path: "/readyz"},
		{name: "a listing", method: "GET", path: "/" + caller + "/"},
		{name: "the root", method: "GET", path: "/"},
		{name: "an unknown commit", method: "POST", path: "/" + caller + "/" + strings.Repeat("0", 40) + "/git-upload-pack"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := do(t, tc.method, tc.path, tc.body, "Content-Encoding", tc.encoding)
			status, code := tc.status, tc.code
			if status == 0 {
				status, code = http.StatusNotFound, "not_found"
			}
			assert.Equal(t, status, got.status, got.raw)
			assert.Equal(t, map[string]any{"error": code}, got.body)
		})
	}
}

func TestCertificate(t *testing.T) {
	t.Parallel()
	// The layout of a projected volume: the file is a link through ..data, which is swapped on renewal.
	dir := t.TempDir()
	generation := 0
	publish := func(t *testing.T, content []byte) {
		t.Helper()
		generation++
		name := "..gen" + strconv.Itoa(generation)
		require.NoError(t, os.Mkdir(filepath.Join(dir, name), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name, "bundle.pem"), content, 0o600))
		require.NoError(t, os.Symlink(name, filepath.Join(dir, "..tmp")))
		require.NoError(t, os.Rename(filepath.Join(dir, "..tmp"), filepath.Join(dir, "..data")))
	}
	bundle := filepath.Join(dir, "bundle.pem")
	require.NoError(t, os.Symlink(filepath.Join("..data", "bundle.pem"), bundle))
	logs := &logBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, nil))

	_, err := Certificate(bundle, logger)
	require.Error(t, err, "no file")
	publish(t, []byte{})
	_, err = Certificate(bundle, logger)
	require.Error(t, err, "empty")
	publish(t, []byte("not a certificate"))
	_, err = Certificate(bundle, logger)
	require.Error(t, err, "not PEM")

	publish(t, testPEM(t, 1))
	get, err := Certificate(bundle, logger)
	require.NoError(t, err)
	serial := func() int64 {
		c, err := get(nil)
		require.NoError(t, err)
		leaf, err := x509.ParseCertificate(c.Certificate[0])
		require.NoError(t, err)
		return leaf.SerialNumber.Int64()
	}
	assert.Equal(t, int64(1), serial())
	publish(t, testPEM(t, 2))
	assert.Equal(t, int64(2), serial(), "the renewed file is taken up")

	half := testPEM(t, 3)
	half = half[:len(half)/2]
	publish(t, half)
	assert.Equal(t, int64(2), serial(), "one that does not parse leaves the last")
	assert.Equal(t, int64(2), serial())
	assert.Equal(t, 1, strings.Count(logs.String(), "not reloaded"), "said once")
	require.NoError(t, os.Remove(filepath.Join(dir, "..data")))
	assert.Equal(t, int64(2), serial(), "a file that is gone leaves the last")
	assert.NotContains(t, logs.String(), "BEGIN")
	assert.NotContains(t, logs.String(), string(half[40:80]))

	publish(t, []byte{})
	assert.Equal(t, int64(2), serial(), "an empty file leaves the last")
	publish(t, testPEM(t, 4))
	assert.Equal(t, int64(4), serial())
}
