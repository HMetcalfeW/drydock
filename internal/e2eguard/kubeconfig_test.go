package e2eguard_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/e2eguard"
)

type kubeconfigCanary struct {
	clientKey  string
	token      string
	password   string
	clusterURL string
	symlink    string
	yaml       string
	secrets    []string
}

func newKubeconfigCanary() kubeconfigCanary {
	// Built at run time so literal high-entropy token shapes never trigger gitleaks.
	clientKey := strings.Join([]string{"CANARY", "CLIENT", "KEY", "DATA", "9f8e7d6c"}, "-")
	token := strings.Join([]string{"CANARY", "BEARER", "TOKEN", "1a2b3c4d"}, "-")
	password := strings.Join([]string{"CANARY", "BASIC", "PASSWORD", "5e6f7a8b"}, "-")
	clusterURL := "https://canary-prod-cluster.internal:6443"
	symlink := strings.Join([]string{"canary", "secret", "symlink", "target"}, "-")
	yaml := "apiVersion: v1\nkind: Config\nclusters:\n- name: prod\n  cluster:\n    server: " + clusterURL +
		"\nusers:\n- name: prod-admin\n  user:\n    client-key-data: " + clientKey +
		"\n    token: " + token +
		"\n    password: " + password + "\n"
	return kubeconfigCanary{
		clientKey:  clientKey,
		token:      token,
		password:   password,
		clusterURL: clusterURL,
		symlink:    symlink,
		yaml:       yaml,
		secrets:    []string{clientKey, token, password, clusterURL, symlink, "apiVersion: v1", "prod-admin"},
	}
}

func assertNoCanaryLeak(t *testing.T, msg string, c kubeconfigCanary, extra ...string) {
	t.Helper()
	for _, s := range c.secrets {
		assert.NotContains(t, msg, s)
	}
	for _, s := range extra {
		if s != "" {
			assert.NotContains(t, msg, s)
		}
	}
}

func sha256OfString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func TestHostKubeconfigPathIgnoresHomeEnv(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	cur, err := user.LookupId(strconv.Itoa(os.Getuid()))
	require.NoError(t, err)
	got, err := e2eguard.HostKubeconfigPath()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(cur.HomeDir, ".kube", "config"), got)
	assert.NotEqual(t, filepath.Join(fakeHome, ".kube", "config"), got)
}

func TestCallerHomeDigest(t *testing.T) {
	t.Parallel()
	assert.Empty(t, e2eguard.CallerHomeDigest(""))
	assert.Empty(t, e2eguard.CallerHomeDigest("relative/home"))
	assert.Empty(t, e2eguard.CallerHomeDigest("/"))
	assert.Empty(t, e2eguard.CallerHomeDigest("//"))
	want := sha256OfString("/tmp/scratch-home")
	assert.Equal(t, want, e2eguard.CallerHomeDigest("/tmp/scratch-home"))
	assert.Equal(t, want, e2eguard.CallerHomeDigest("/tmp/scratch-home/"))
	assert.Equal(t, want, e2eguard.CallerHomeDigest("/tmp/scratch-home///"))
}

func TestValidHostKubeconfigDigest(t *testing.T) {
	t.Parallel()
	hex64 := strings.Repeat("0123456789abcdef", 4)
	c := newKubeconfigCanary()
	valid := []string{
		"absent",
		"dir",
		"other",
		"file:" + hex64,
		"symlink:" + hex64 + ":absent",
		"symlink:" + hex64 + ":dir",
		"symlink:" + hex64 + ":other",
		"symlink:" + hex64 + ":file:" + hex64,
	}
	for _, fp := range valid {
		assert.True(t, e2eguard.ValidHostKubeconfigDigest(fp), "should accept %q", fp)
	}

	invalid := []string{
		"",
		"unknown",
		"absent\n",
		"file:",
		"file:" + hex64[:63],
		"file:" + hex64 + "0",
		"file:" + strings.ToUpper(hex64),
		"file:" + strings.Repeat("g", 64),
		"symlink:" + hex64,
		"symlink:" + hex64 + ":",
		"symlink:" + hex64 + ":unknown",
		"symlink:" + hex64 + ":symlink:" + hex64 + ":absent",
		"symlink:short:absent",
		"file:" + c.token,
		c.yaml,
	}
	for _, fp := range invalid {
		assert.False(t, e2eguard.ValidHostKubeconfigDigest(fp), "should reject %q", fp)
	}
}

func TestHostKubeconfigDigestAndCompare(t *testing.T) {
	t.Parallel()
	c := newKubeconfigCanary()

	t.Run("absent equals absent and differs from empty file", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), ".kube", "config")
		before, err := e2eguard.HostKubeconfigDigest(path)
		require.NoError(t, err)
		assert.Equal(t, "absent", before)
		require.NoError(t, e2eguard.CompareHostKubeconfig(before, "absent"))

		writeTestFile(t, path, "")
		after, err := e2eguard.HostKubeconfigDigest(path)
		require.NoError(t, err)
		assert.Equal(t, "file:"+sha256OfString(""), after)
		err = e2eguard.CompareHostKubeconfig(before, after)
		require.EqualError(t, err, "host kubeconfig changed: file was created")
		assertNoCanaryLeak(t, err.Error(), c, sha256OfString(""))
	})

	t.Run("regular file created with canary secrets does not echo content or hash", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "config")
		writeTestFile(t, path, c.yaml)
		after, err := e2eguard.HostKubeconfigDigest(path)
		require.NoError(t, err)
		hash := sha256OfString(c.yaml)
		assert.Equal(t, "file:"+hash, after)

		err = e2eguard.CompareHostKubeconfig("absent", after)
		require.EqualError(t, err, "host kubeconfig changed: file was created")
		assertNoCanaryLeak(t, err.Error(), c, hash)
	})

	t.Run("regular file removed", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "config")
		writeTestFile(t, path, c.yaml)
		before, err := e2eguard.HostKubeconfigDigest(path)
		require.NoError(t, err)
		require.NoError(t, os.Remove(path))
		after, err := e2eguard.HostKubeconfigDigest(path)
		require.NoError(t, err)
		assert.Equal(t, "absent", after)

		err = e2eguard.CompareHostKubeconfig(before, after)
		require.EqualError(t, err, "host kubeconfig changed: file was removed")
		assertNoCanaryLeak(t, err.Error(), c, sha256OfString(c.yaml))
	})

	t.Run("regular file modified with and without kind-drydock", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "config")
		writeTestFile(t, path, c.yaml)
		before, err := e2eguard.HostKubeconfigDigest(path)
		require.NoError(t, err)
		require.NoError(t, e2eguard.CompareHostKubeconfig(before, before))

		for _, tc := range []struct {
			name    string
			updated string
		}{
			{"without kind-drydock", c.yaml + "# edited comment\n"},
			{"with kind-drydock", c.yaml + "current-context: kind-drydock\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				writeTestFile(t, path, tc.updated)
				after, err := e2eguard.HostKubeconfigDigest(path)
				require.NoError(t, err)
				err = e2eguard.CompareHostKubeconfig(before, after)
				require.EqualError(t, err, "host kubeconfig changed: digest differs")
				assertNoCanaryLeak(t, err.Error(), c, sha256OfString(c.yaml), sha256OfString(tc.updated))
			})
		}
	})

	t.Run("entry type changes file to symlink and file to dir", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "config")
		target := filepath.Join(dir, c.symlink)
		writeTestFile(t, path, c.yaml)
		writeTestFile(t, target, c.yaml)
		fileFP, err := e2eguard.HostKubeconfigDigest(path)
		require.NoError(t, err)

		require.NoError(t, os.Remove(path))
		require.NoError(t, os.Symlink(target, path))
		linkFP, err := e2eguard.HostKubeconfigDigest(path)
		require.NoError(t, err)
		targetHash := sha256OfString(target)
		contentHash := sha256OfString(c.yaml)
		assert.Equal(t, "symlink:"+targetHash+":file:"+contentHash, linkFP)
		assertNoCanaryLeak(t, linkFP, c)

		err = e2eguard.CompareHostKubeconfig(fileFP, linkFP)
		require.EqualError(t, err, "host kubeconfig changed: entry type changed")
		assertNoCanaryLeak(t, err.Error(), c, targetHash, contentHash)

		require.NoError(t, os.Remove(path))
		require.NoError(t, os.Mkdir(path, 0o750))
		dirFP, err := e2eguard.HostKubeconfigDigest(path)
		require.NoError(t, err)
		assert.Equal(t, "dir", dirFP)
		err = e2eguard.CompareHostKubeconfig(fileFP, dirFP)
		require.EqualError(t, err, "host kubeconfig changed: entry type changed")
		assertNoCanaryLeak(t, err.Error(), c, contentHash)
	})

	t.Run("symlink target change, target content change, and dangling symlink", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "config")
		targetA := filepath.Join(dir, c.symlink+"-a")
		targetB := filepath.Join(dir, c.symlink+"-b")
		writeTestFile(t, targetA, c.yaml)
		writeTestFile(t, targetB, c.yaml)

		require.NoError(t, os.Symlink(targetA, path))
		fpA, err := e2eguard.HostKubeconfigDigest(path)
		require.NoError(t, err)

		require.NoError(t, os.Remove(path))
		require.NoError(t, os.Symlink(targetB, path))
		fpB, err := e2eguard.HostKubeconfigDigest(path)
		require.NoError(t, err)
		err = e2eguard.CompareHostKubeconfig(fpA, fpB)
		require.EqualError(t, err, "host kubeconfig changed: digest differs")
		assertNoCanaryLeak(t, err.Error(), c, sha256OfString(targetA), sha256OfString(targetB))

		writeTestFile(t, targetB, c.yaml+"# modified\n")
		fpBMod, err := e2eguard.HostKubeconfigDigest(path)
		require.NoError(t, err)
		err = e2eguard.CompareHostKubeconfig(fpB, fpBMod)
		require.EqualError(t, err, "host kubeconfig changed: digest differs")
		assertNoCanaryLeak(t, err.Error(), c, sha256OfString(targetB))

		require.NoError(t, os.Remove(targetB))
		danglingFP, err := e2eguard.HostKubeconfigDigest(path)
		require.NoError(t, err)
		assert.Equal(t, "symlink:"+sha256OfString(targetB)+":absent", danglingFP)
		err = e2eguard.CompareHostKubeconfig("absent", danglingFP)
		require.EqualError(t, err, "host kubeconfig changed: file was created")
		assertNoCanaryLeak(t, err.Error(), c, sha256OfString(targetB))
	})

	t.Run("FIFO and symlink to dir or FIFO return without hanging", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		fifo := filepath.Join(dir, "fifo")
		require.NoError(t, syscall.Mkfifo(fifo, 0o600))
		fp, err := e2eguard.HostKubeconfigDigest(fifo)
		require.NoError(t, err)
		assert.Equal(t, "other", fp)

		linkFIFO := filepath.Join(dir, "link-fifo")
		require.NoError(t, os.Symlink(fifo, linkFIFO))
		fp, err = e2eguard.HostKubeconfigDigest(linkFIFO)
		require.NoError(t, err)
		assert.Equal(t, "symlink:"+sha256OfString(fifo)+":other", fp)

		subDir := filepath.Join(dir, "subdir")
		require.NoError(t, os.Mkdir(subDir, 0o750))
		linkDir := filepath.Join(dir, "link-dir")
		require.NoError(t, os.Symlink(subDir, linkDir))
		fp, err = e2eguard.HostKubeconfigDigest(linkDir)
		require.NoError(t, err)
		assert.Equal(t, "symlink:"+sha256OfString(subDir)+":dir", fp)
	})

	t.Run("symlink loop and stat errors never echo target", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		linkA := filepath.Join(dir, "config")
		linkB := filepath.Join(dir, c.symlink)
		require.NoError(t, os.Symlink(linkB, linkA))
		require.NoError(t, os.Symlink(linkA, linkB))

		_, err := e2eguard.HostKubeconfigDigest(linkA)
		require.ErrorContains(t, err, "stat host kubeconfig target")
		assertNoCanaryLeak(t, err.Error(), c)

		blocker := filepath.Join(dir, "blocker")
		writeTestFile(t, blocker, "x")
		_, err = e2eguard.HostKubeconfigDigest(filepath.Join(blocker, "config"))
		require.ErrorContains(t, err, "stat host kubeconfig")
	})

	t.Run("unreadable file fails cleanly without echoing", func(t *testing.T) {
		t.Parallel()
		if os.Geteuid() == 0 {
			t.Skip("root can read mode 0000 files")
		}
		path := filepath.Join(t.TempDir(), "config")
		writeTestFile(t, path, c.yaml)
		require.NoError(t, os.Chmod(path, 0))
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

		_, err := e2eguard.HostKubeconfigDigest(path)
		require.ErrorContains(t, err, "open host kubeconfig")
		assertNoCanaryLeak(t, err.Error(), c)
	})

	t.Run("CompareHostKubeconfig rejects malformed and canary-stuffed digests without echoing", func(t *testing.T) {
		t.Parallel()
		err := e2eguard.CompareHostKubeconfig("file:"+c.token, "absent")
		require.EqualError(t, err, "invalid host kubeconfig baseline digest")
		assertNoCanaryLeak(t, err.Error(), c)

		err = e2eguard.CompareHostKubeconfig("absent", c.yaml)
		require.EqualError(t, err, "invalid host kubeconfig digest")
		assertNoCanaryLeak(t, err.Error(), c)
	})
}

func TestCheckNoDrydockContext(t *testing.T) {
	t.Parallel()
	c := newKubeconfigCanary()

	t.Run("absent, dangling symlink, directory, FIFO, and clean file pass", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, e2eguard.CheckNoDrydockContext(filepath.Join(dir, "missing")))

		dangling := filepath.Join(dir, "dangling")
		require.NoError(t, os.Symlink(filepath.Join(dir, c.symlink), dangling))
		require.NoError(t, e2eguard.CheckNoDrydockContext(dangling))

		sub := filepath.Join(dir, "dir")
		require.NoError(t, os.Mkdir(sub, 0o750))
		require.NoError(t, e2eguard.CheckNoDrydockContext(sub))

		fifo := filepath.Join(dir, "fifo")
		require.NoError(t, syscall.Mkfifo(fifo, 0o600))
		require.NoError(t, e2eguard.CheckNoDrydockContext(fifo))

		clean := filepath.Join(dir, "clean")
		writeTestFile(t, clean, c.yaml+strings.Repeat("# clean line\n", 4000))
		require.NoError(t, e2eguard.CheckNoDrydockContext(clean))

		cleanLink := filepath.Join(dir, "clean-link")
		require.NoError(t, os.Symlink(clean, cleanLink))
		require.NoError(t, e2eguard.CheckNoDrydockContext(cleanLink))
	})

	t.Run("file or symlink containing kind-drydock fails without echoing canary secrets", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "config")
		writeTestFile(t, path, c.yaml+"current-context: kind-drydock\n")
		err := e2eguard.CheckNoDrydockContext(path)
		require.EqualError(t, err, "host kubeconfig contains the kind-drydock context")
		assertNoCanaryLeak(t, err.Error(), c)

		link := filepath.Join(dir, "link")
		require.NoError(t, os.Symlink(path, link))
		err = e2eguard.CheckNoDrydockContext(link)
		require.EqualError(t, err, "host kubeconfig contains the kind-drydock context")
		assertNoCanaryLeak(t, err.Error(), c)
	})

	t.Run("kind-drydock split across the 32 KiB chunk boundary is caught without echoing", func(t *testing.T) {
		t.Parallel()
		for _, beforeBoundary := range []int{1, 5, 11} {
			dir := t.TempDir()
			path := filepath.Join(dir, "boundary")
			prefixLen := 32*1024 - beforeBoundary
			padding := strings.Repeat("x", prefixLen-len(c.yaml))
			writeTestFile(t, path, c.yaml+padding+"kind-drydock\n"+c.yaml)
			err := e2eguard.CheckNoDrydockContext(path)
			require.EqualError(t, err, "host kubeconfig contains the kind-drydock context")
			assertNoCanaryLeak(t, err.Error(), c)
		}
	})

	t.Run("symlink loop, stat error, and unreadable file fail cleanly", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		linkA := filepath.Join(dir, "config")
		linkB := filepath.Join(dir, c.symlink)
		require.NoError(t, os.Symlink(linkB, linkA))
		require.NoError(t, os.Symlink(linkA, linkB))
		err := e2eguard.CheckNoDrydockContext(linkA)
		require.ErrorContains(t, err, "stat host kubeconfig target")
		assertNoCanaryLeak(t, err.Error(), c)

		blocker := filepath.Join(dir, "blocker")
		writeTestFile(t, blocker, "x")
		err = e2eguard.CheckNoDrydockContext(filepath.Join(blocker, "config"))
		require.ErrorContains(t, err, "stat host kubeconfig")

		if os.Geteuid() != 0 {
			unreadable := filepath.Join(dir, "unreadable")
			writeTestFile(t, unreadable, c.yaml+"kind-drydock\n")
			require.NoError(t, os.Chmod(unreadable, 0))
			t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })
			err = e2eguard.CheckNoDrydockContext(unreadable)
			require.ErrorContains(t, err, "open host kubeconfig")
			assertNoCanaryLeak(t, err.Error(), c)
		}
	})
}

func TestParseBaselineFile(t *testing.T) {
	t.Parallel()
	c := newKubeconfigCanary()
	hex64 := strings.Repeat("ab", 32)

	t.Run("valid baselines", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		for _, tc := range []struct {
			name    string
			content string
			want    e2eguard.Baseline
		}{
			{
				name:    "absent",
				content: "real=absent\n",
				want:    e2eguard.Baseline{Real: "absent"},
			},
			{
				name:    "paired caller_home and caller absent",
				content: "real=file:" + hex64 + "\ncaller_home=" + hex64 + "\ncaller=absent\n",
				want:    e2eguard.Baseline{Real: "file:" + hex64, CallerHomeSHA256: hex64, Caller: "absent"},
			},
			{
				name:    "paired caller_home and caller file",
				content: "real=absent\ncaller_home=" + hex64 + "\ncaller=file:" + hex64 + "\n",
				want:    e2eguard.Baseline{Real: "absent", CallerHomeSHA256: hex64, Caller: "file:" + hex64},
			},
			{
				name:    "symlink",
				content: "real=symlink:" + hex64 + ":file:" + hex64 + "\n",
				want:    e2eguard.Baseline{Real: "symlink:" + hex64 + ":file:" + hex64},
			},
		} {
			path := filepath.Join(dir, tc.name)
			writeTestFile(t, path, tc.content)
			got, err := e2eguard.ParseBaselineFile(path)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		}
	})

	t.Run("invalid baselines fail without echoing canary contents", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

		_, err := e2eguard.ParseBaselineFile(filepath.Join(dir, "missing"))
		require.ErrorContains(t, err, "stat host kubeconfig baseline")

		target := filepath.Join(dir, c.symlink)
		writeTestFile(t, target, "real=absent\n")
		link := filepath.Join(dir, "baseline-link")
		require.NoError(t, os.Symlink(target, link))
		_, err = e2eguard.ParseBaselineFile(link)
		require.EqualError(t, err, "host kubeconfig baseline must not be a symlink")
		assertNoCanaryLeak(t, err.Error(), c)

		subDir := filepath.Join(dir, "baseline-dir")
		require.NoError(t, os.Mkdir(subDir, 0o750))
		_, err = e2eguard.ParseBaselineFile(subDir)
		require.EqualError(t, err, "host kubeconfig baseline is not a regular file")

		for _, tc := range []struct {
			name    string
			content string
			wantErr string
		}{
			{"empty file", "", "invalid host kubeconfig baseline file"},
			{"missing real line", c.yaml, "invalid host kubeconfig baseline file"},
			{"unknown key line", "real=absent\nextra=" + c.token + "\n", "invalid host kubeconfig baseline file"},
			{"non key-value line", "real=absent\n" + c.token + "\n", "invalid host kubeconfig baseline file"},
			{"duplicate real lines", "real=absent\nreal=absent\n", "invalid host kubeconfig baseline file"},
			{"canary-stuffed real digest", "real=" + c.token + "\n", "invalid host kubeconfig baseline file"},
			{"malformed caller_home", "real=absent\ncaller_home=" + c.token + "\ncaller=absent\n", "invalid host kubeconfig baseline file"},
			{"malformed caller", "real=absent\ncaller_home=" + hex64 + "\ncaller=" + c.password + "\n", "invalid host kubeconfig baseline file"},
			{"duplicate caller_home", "real=absent\ncaller_home=" + hex64 + "\ncaller_home=" + hex64 + "\ncaller=absent\n", "invalid host kubeconfig baseline file"},
			{"duplicate caller", "real=absent\ncaller_home=" + hex64 + "\ncaller=absent\ncaller=absent\n", "invalid host kubeconfig baseline file"},
			{"unpaired caller_home", "real=absent\ncaller_home=" + hex64 + "\n", "invalid host kubeconfig baseline file"},
			{"unpaired caller", "real=absent\ncaller=absent\n", "invalid host kubeconfig baseline file"},
			{"embedded NUL byte", "real=absent\n\x00", "invalid host kubeconfig baseline file"},
			{"oversized file", "real=absent\n" + strings.Repeat(c.yaml, 60), "host kubeconfig baseline file is too large"},
		} {
			path := filepath.Join(dir, tc.name)
			writeTestFile(t, path, tc.content)
			_, err := e2eguard.ParseBaselineFile(path)
			require.EqualError(t, err, tc.wantErr)
			assertNoCanaryLeak(t, err.Error(), c)
		}

		if os.Geteuid() != 0 {
			unreadable := filepath.Join(dir, "unreadable")
			writeTestFile(t, unreadable, "real=absent\n")
			require.NoError(t, os.Chmod(unreadable, 0))
			t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })
			_, err = e2eguard.ParseBaselineFile(unreadable)
			require.ErrorContains(t, err, "open host kubeconfig baseline")
		}
	})
}
