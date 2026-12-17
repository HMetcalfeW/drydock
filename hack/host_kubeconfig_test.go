package hack_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/e2eguard"
)

type hackCanary struct {
	clientKey  string
	token      string
	password   string
	clusterURL string
	symlink    string
	yaml       string
	secrets    []string
}

func newHackCanary() hackCanary {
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
	return hackCanary{
		clientKey:  clientKey,
		token:      token,
		password:   password,
		clusterURL: clusterURL,
		symlink:    symlink,
		yaml:       yaml,
		secrets:    []string{clientKey, token, password, clusterURL, symlink, "apiVersion: v1", "prod-admin"},
	}
}

func assertNoHackCanaryLeak(t *testing.T, out string, c hackCanary, extra ...string) {
	t.Helper()
	for _, s := range c.secrets {
		assert.NotContains(t, out, s)
	}
	for _, s := range extra {
		if s != "" {
			assert.NotContains(t, out, s)
		}
	}
}

func TestHostKubeconfigFingerprintParity(t *testing.T) {
	t.Parallel()
	c := newHackCanary()
	dir := t.TempDir()

	emptyPath := filepath.Join(dir, "empty")
	writeFile(t, emptyPath, "", 0o600)

	regPath := filepath.Join(dir, "regular")
	writeFile(t, regPath, c.yaml, 0o600)

	validLink := filepath.Join(dir, "valid-link")
	require.NoError(t, os.Symlink(regPath, validLink))

	danglingLink := filepath.Join(dir, "dangling-link")
	require.NoError(t, os.Symlink(filepath.Join(dir, c.symlink), danglingLink))

	newlineLink := filepath.Join(dir, "newline-link")
	require.NoError(t, os.Symlink(filepath.Join(dir, c.symlink+"\n"), newlineLink))

	subDir := filepath.Join(dir, "dir")
	require.NoError(t, os.Mkdir(subDir, 0o750))

	linkDir := filepath.Join(dir, "link-dir")
	require.NoError(t, os.Symlink(subDir, linkDir))

	fifoPath := filepath.Join(dir, "fifo")
	require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))

	linkFIFO := filepath.Join(dir, "link-fifo")
	require.NoError(t, os.Symlink(fifoPath, linkFIFO))

	cases := []struct {
		name string
		path string
	}{
		{"absent", filepath.Join(dir, "absent")},
		{"empty file", emptyPath},
		{"regular file", regPath},
		{"valid symlink", validLink},
		{"dangling symlink", danglingLink},
		{"symlink target ending in newline", newlineLink},
		{"directory", subDir},
		{"symlink to directory", linkDir},
		{"FIFO", fifoPath},
		{"symlink to FIFO", linkFIFO},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "host-kubeconfig.sh")
			want, err := e2eguard.HostKubeconfigDigest(tc.path)
			require.NoError(t, err)
			res := f.run(t, "host-kubeconfig.sh", []string{"fingerprint", tc.path})
			require.Equal(t, 0, res.code, res.stderr)
			got := strings.TrimSuffix(res.stdout, "\n")
			assert.Equal(t, want, got)
			assert.True(t, e2eguard.ValidHostKubeconfigDigest(got))
			assertNoHackCanaryLeak(t, res.stdout+res.stderr, c)
		})
	}

	t.Run("failure parity for ELOOP, ENOTDIR, EACCES, and unreadable file", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, "host-kubeconfig.sh")
		errDir := t.TempDir()

		loopA := filepath.Join(errDir, "config")
		loopB := filepath.Join(errDir, c.symlink)
		require.NoError(t, os.Symlink(loopB, loopA))
		require.NoError(t, os.Symlink(loopA, loopB))
		_, goErr := e2eguard.HostKubeconfigDigest(loopA)
		require.Error(t, goErr)
		res := f.run(t, "host-kubeconfig.sh", []string{"fingerprint", loopA})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "cannot stat host kubeconfig target")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c)

		blocker := filepath.Join(errDir, "blocker")
		writeFile(t, blocker, "x", 0o600)
		enotdirPath := filepath.Join(blocker, "config")
		_, goErr = e2eguard.HostKubeconfigDigest(enotdirPath)
		require.Error(t, goErr)
		res = f.run(t, "host-kubeconfig.sh", []string{"fingerprint", enotdirPath})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "cannot stat host kubeconfig")

		enotdirLink := filepath.Join(errDir, "link-enotdir")
		require.NoError(t, os.Symlink(filepath.Join(blocker, c.symlink), enotdirLink))
		_, goErr = e2eguard.HostKubeconfigDigest(enotdirLink)
		require.Error(t, goErr)
		res = f.run(t, "host-kubeconfig.sh", []string{"fingerprint", enotdirLink})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "cannot stat host kubeconfig target")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c)

		if os.Geteuid() != 0 {
			lockedDir := filepath.Join(errDir, "locked")
			require.NoError(t, os.Mkdir(lockedDir, 0o700))
			lockedPath := filepath.Join(lockedDir, "config")
			writeFile(t, lockedPath, c.yaml, 0o600)
			require.NoError(t, os.Chmod(lockedDir, 0))
			t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o700) }) //nolint:gosec // restore directory permissions so t.TempDir cleanup can remove it

			_, goErr = e2eguard.HostKubeconfigDigest(lockedPath)
			require.Error(t, goErr)
			res = f.run(t, "host-kubeconfig.sh", []string{"fingerprint", lockedPath})
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "cannot stat host kubeconfig")
			assertNoHackCanaryLeak(t, res.stdout+res.stderr, c)

			lockedLink := filepath.Join(errDir, "link-locked")
			require.NoError(t, os.Symlink(filepath.Join(lockedDir, c.symlink), lockedLink))
			_, goErr = e2eguard.HostKubeconfigDigest(lockedLink)
			require.Error(t, goErr)
			res = f.run(t, "host-kubeconfig.sh", []string{"fingerprint", lockedLink})
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "cannot stat host kubeconfig target")
			assertNoHackCanaryLeak(t, res.stdout+res.stderr, c)

			unreadable := filepath.Join(errDir, "unreadable")
			writeFile(t, unreadable, c.yaml, 0o600)
			require.NoError(t, os.Chmod(unreadable, 0))
			t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })

			_, goErr = e2eguard.HostKubeconfigDigest(unreadable)
			require.Error(t, goErr)
			res = f.run(t, "host-kubeconfig.sh", []string{"fingerprint", unreadable})
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "cannot read host kubeconfig")
			assertNoHackCanaryLeak(t, res.stdout+res.stderr, c)
		}
	})

	t.Run("failing hash tool exits non-zero with empty stdout on regular file and symlink target", func(t *testing.T) {
		t.Parallel()
		fReg := newFixture(t, "host-kubeconfig.sh")
		fReg.stub(t, "sha256sum", "exit 1")
		fReg.stub(t, "shasum", "exit 1")
		res := fReg.run(t, "host-kubeconfig.sh", []string{"fingerprint", regPath})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Empty(t, res.stdout, "failed hash must produce empty stdout")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c)

		// Succeed on the symlink target path hash, then fail when hashing the target regular file.
		failSecond := `if [ ! -f "$REC/hash-once" ]; then
  : > "$REC/hash-once"
  echo 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  -'
  exit 0
fi
exit 1`
		fLink := newFixture(t, "host-kubeconfig.sh")
		fLink.stub(t, "sha256sum", failSecond)
		fLink.stub(t, "shasum", failSecond)
		res = fLink.run(t, "host-kubeconfig.sh", []string{"fingerprint", validLink})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Empty(t, res.stdout, "failed symlink-target hash must produce empty stdout")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c)
	})
}

func TestHostKubeconfigCleanEnvAndPlantedBin(t *testing.T) {
	t.Parallel()
	c := newHackCanary()
	f := newFixture(t, "host-kubeconfig.sh")
	realKube := filepath.Join(f.home, ".kube", "config")
	writeFile(t, realKube, c.yaml, 0o600)
	wantDigest, err := e2eguard.HostKubeconfigDigest(realKube)
	require.NoError(t, err)

	planted := []string{"shasum", "sha256sum", "readlink", "stat", "mkdir", "mktemp", "mv", "rm", "cut", "tr", "wc", "dirname", "bash", "sh", "env"}
	for _, name := range planted {
		plant(t, f, name)
	}
	hostile, markers := hostileEnv(t, f)
	env := append(slices.Clone(hostile), "PATH="+filepath.Join(f.root, ".bin")+":"+f.stubs+":"+f.sys)

	rec := f.runRelative(t, "host-kubeconfig.sh", []string{"record", ".kube/host-kubeconfig-before"}, env...)
	require.Equal(t, 0, rec.code, rec.stderr)
	assert.NotContains(t, rec.stderr, "+ ")

	pr := f.runRelative(t, "host-kubeconfig.sh", []string{"print-real", ".kube/host-kubeconfig-before"}, env...)
	require.Equal(t, 0, pr.code, pr.stderr)
	assert.Equal(t, wantDigest+"\n", pr.stdout)
	assert.NotContains(t, pr.stderr, "+ ")

	ver := f.runRelative(t, "host-kubeconfig.sh", []string{"verify", "--remove", ".kube/host-kubeconfig-before"}, env...)
	require.Equal(t, 0, ver.code, ver.stderr)
	assert.NotContains(t, ver.stderr, "+ ")
	assert.NoFileExists(t, filepath.Join(f.root, ".kube", "host-kubeconfig-before"))

	for _, m := range markers {
		assert.NoFileExists(t, m, "a planted hostile hook ran")
	}
	assert.Empty(t, f.plantedRuns(t), "no planted .bin tool ran")
}

func makeUpGuardFixture(t *testing.T) *fixture {
	t.Helper()
	f := makeStubFixture(t)
	for _, name := range []string{"tools.sh", "install-kagent.sh", "install-gateway.sh", "local-gateway.sh"} {
		writeFile(t, filepath.Join(f.root, "hack", name), "#!/bin/sh\n. \"$REC/rec.sh\"\nrecord \"$@\"\n", 0o700)
	}
	f.binRecorder(t, "terraform")
	f.binRecorder(t, "kind")
	f.stub(t, "docker", `[ "$1" != version ] || echo arm64`)
	return f
}

func TestMakeUpHostKubeconfigGuard(t *testing.T) {
	t.Parallel()
	c := newHackCanary()

	t.Run("unchanged absent passes and removes baseline", func(t *testing.T) {
		t.Parallel()
		f := makeUpGuardFixture(t)
		res := f.makeWithEnv(t, nil, "up")
		require.Equal(t, 0, res.code, res.stderr)
		assert.NoFileExists(t, filepath.Join(f.root, ".kube", "host-kubeconfig-before"))
	})

	t.Run("unchanged existing passes and removes baseline", func(t *testing.T) {
		t.Parallel()
		f := makeUpGuardFixture(t)
		writeFile(t, filepath.Join(f.home, ".kube", "config"), c.yaml, 0o600)
		res := f.makeWithEnv(t, nil, "up")
		require.Equal(t, 0, res.code, res.stderr)
		assert.NoFileExists(t, filepath.Join(f.root, ".kube", "host-kubeconfig-before"))
	})

	t.Run("created with canary secrets fails without echoing", func(t *testing.T) {
		t.Parallel()
		f := makeUpGuardFixture(t)
		writeFile(t, filepath.Join(f.rec, "canary.yaml"), c.yaml, 0o600)
		target := filepath.Join(f.home, ".kube", "config")
		writeFile(t, filepath.Join(f.root, ".bin", "terraform"),
			"#!/bin/sh\n. \"$REC/rec.sh\"\nrecord \"$@\"\nif [ \"$2\" = apply ]; then mkdir -p '"+filepath.Dir(target)+"' && cp \"$REC/canary.yaml\" '"+target+"'; fi\n", 0o700)

		res := f.makeWithEnv(t, nil, "up")
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "host kubeconfig changed: file was created")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c, sha(c.yaml))
		assert.FileExists(t, filepath.Join(f.root, ".kube", "host-kubeconfig-before"))
	})

	t.Run("modified without kind-drydock fails without echoing", func(t *testing.T) {
		t.Parallel()
		f := makeUpGuardFixture(t)
		target := filepath.Join(f.home, ".kube", "config")
		writeFile(t, target, c.yaml, 0o600)
		updated := c.yaml + "# mutated without drydock\n"
		writeFile(t, filepath.Join(f.rec, "updated.yaml"), updated, 0o600)
		writeFile(t, filepath.Join(f.root, ".bin", "terraform"),
			"#!/bin/sh\n. \"$REC/rec.sh\"\nrecord \"$@\"\nif [ \"$2\" = apply ]; then cp \"$REC/updated.yaml\" '"+target+"'; fi\n", 0o700)

		res := f.makeWithEnv(t, nil, "up")
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "host kubeconfig changed: digest differs")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c, sha(c.yaml), sha(updated))
	})

	t.Run("removed fails without echoing", func(t *testing.T) {
		t.Parallel()
		f := makeUpGuardFixture(t)
		target := filepath.Join(f.home, ".kube", "config")
		writeFile(t, target, c.yaml, 0o600)
		writeFile(t, filepath.Join(f.root, ".bin", "terraform"),
			"#!/bin/sh\n. \"$REC/rec.sh\"\nrecord \"$@\"\nif [ \"$2\" = apply ]; then rm -f '"+target+"'; fi\n", 0o700)

		res := f.makeWithEnv(t, nil, "up")
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "host kubeconfig changed: file was removed")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c, sha(c.yaml))
	})

	t.Run("failed mid-way after mutation leaves baseline, re-run fails immediately, make down cleans it up", func(t *testing.T) {
		t.Parallel()
		f := makeUpGuardFixture(t)
		target := filepath.Join(f.home, ".kube", "config")
		writeFile(t, filepath.Join(f.rec, "canary.yaml"), c.yaml, 0o600)
		writeFile(t, filepath.Join(f.root, ".bin", "terraform"),
			"#!/bin/sh\n. \"$REC/rec.sh\"\nrecord \"$@\"\nif [ \"$2\" = apply ]; then mkdir -p '"+filepath.Dir(target)+"' && cp \"$REC/canary.yaml\" '"+target+"'; exit 1; fi\n", 0o700)

		first := f.makeWithEnv(t, nil, "up")
		assert.NotEqual(t, 0, first.code)
		baselineFile := filepath.Join(f.root, ".kube", "host-kubeconfig-before")
		assert.FileExists(t, baselineFile)
		require.Len(t, f.callsTo(t, "tools.sh"), 1)

		// Even with clean steps, re-running make up catches the prior mutation immediately before tools.sh.
		f.binRecorder(t, "terraform")
		second := f.makeWithEnv(t, nil, "up")
		assert.NotEqual(t, 0, second.code)
		assert.Contains(t, second.stderr, "host kubeconfig changed: file was created")
		assert.Contains(t, second.stderr, "a previous incomplete run left .kube/host-kubeconfig-before")
		assertNoHackCanaryLeak(t, second.stdout+second.stderr, c, sha(c.yaml))
		assert.Len(t, f.callsTo(t, "tools.sh"), 1, "re-run failed in host-kubeconfig-before before tools.sh")
		assert.FileExists(t, baselineFile)

		down := f.makeWithEnv(t, nil, "down")
		require.Equal(t, 0, down.code, down.stderr)
		assert.Contains(t, down.stderr, "host kubeconfig changed: file was created")
		assert.Contains(t, down.stderr, "removing baseline after detected host kubeconfig drift")
		assertNoHackCanaryLeak(t, down.stdout+down.stderr, c, sha(c.yaml))
		assert.NoFileExists(t, baselineFile)
	})

	t.Run("make down never executes planted .bin/rm and refuses symlinked .kube", func(t *testing.T) {
		t.Parallel()
		f := makeUpGuardFixture(t)
		f.write(t, ".kube/host-kubeconfig-before", "real=absent\n")
		plant(t, f, "rm")
		res := f.makeWithEnv(t, nil, "down")
		require.Equal(t, 0, res.code, res.stderr)
		assert.NoFileExists(t, filepath.Join(f.root, ".kube", "host-kubeconfig-before"))
		assert.Empty(t, f.plantedRuns(t), "planted .bin/rm never ran")

		g := makeUpGuardFixture(t)
		plant(t, g, "rm")
		outsideDir := t.TempDir()
		outsideFile := filepath.Join(outsideDir, "host-kubeconfig-before")
		writeFile(t, outsideFile, "real=absent\n", 0o600)
		require.NoError(t, os.Symlink(outsideDir, filepath.Join(g.root, ".kube")))
		down := g.makeWithEnv(t, nil, "down")
		assert.NotEqual(t, 0, down.code)
		assert.Contains(t, down.stderr, "symlink")
		assert.FileExists(t, outsideFile, "symlinked .kube target was not deleted")
		assert.Empty(t, g.plantedRuns(t), "planted .bin/rm never ran")
	})
}

func TestHostKubeconfigPathGuardsAndMalformedBaselines(t *testing.T) {
	t.Parallel()
	c := newHackCanary()

	t.Run("refuses symlink baseline file and symlink parent directories", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, "host-kubeconfig.sh")
		outside := filepath.Join(t.TempDir(), c.symlink)
		writeFile(t, outside, "real=absent\n", 0o600)
		require.NoError(t, os.MkdirAll(filepath.Join(f.root, ".kube"), 0o750))
		linkFile := filepath.Join(f.root, ".kube", "baseline-link")
		require.NoError(t, os.Symlink(outside, linkFile))

		for _, tc := range []struct {
			args []string
			want string
		}{
			{[]string{"record", ".kube/baseline-link"}, "symlink"},
			{[]string{"verify", ".kube/baseline-link"}, "symlink"},
			{[]string{"print-real", ".kube/baseline-link"}, "symlink"},
			{[]string{"clean", ".kube/baseline-link"}, "symlink"},
			{[]string{"record", ".kube/baseline-link\n"}, "baseline path is invalid"},
			{[]string{"verify", ".kube/baseline-link\n"}, "baseline path is invalid"},
			{[]string{"print-real", ".kube/baseline-link\n"}, "baseline path is invalid"},
			{[]string{"clean", ".kube/baseline-link\n"}, "baseline path is invalid"},
		} {
			res := f.runRelative(t, "host-kubeconfig.sh", tc.args)
			assert.Equal(t, 1, res.code, "%v: %s", tc.args, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assertNoHackCanaryLeak(t, res.stdout+res.stderr, c)
		}
		outsideData, err := os.ReadFile(outside) //nolint:gosec // test temp file
		require.NoError(t, err)
		assert.Equal(t, "real=absent\n", string(outsideData), "symlink target was not overwritten")

		subOutside := t.TempDir()
		require.NoError(t, os.Symlink(subOutside, filepath.Join(f.root, ".kube", "sublink")))
		for _, args := range [][]string{
			{"record", ".kube/sublink/baseline"},
			{"verify", ".kube/sublink/baseline"},
			{"print-real", ".kube/sublink/baseline"},
		} {
			res := f.runRelative(t, "host-kubeconfig.sh", args)
			assert.Equal(t, 1, res.code, "%v: %s", args, res.stderr)
			assert.Contains(t, res.stderr, "symlink")
		}

		g := newFixture(t, "host-kubeconfig.sh")
		require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(g.root, ".kube")))
		res := g.runRelative(t, "host-kubeconfig.sh", []string{"record", ".kube/baseline"})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "symlink")
	})

	t.Run("refuses baseline path outside .kube and caller HOME", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, "host-kubeconfig.sh")
		outside := filepath.Join(t.TempDir(), "baseline")
		badPaths := []string{
			outside,
			".kube/../outside",
			"../outside",
			f.rec + "/../outside",
		}
		for _, p := range badPaths {
			for _, cmd := range []string{"record", "verify", "print-real"} {
				res := f.runRelative(t, "host-kubeconfig.sh", []string{cmd, p})
				assert.Equal(t, 1, res.code, "%s %s: %s", cmd, p, res.stderr)
			}
		}
		assert.NoFileExists(t, outside)

		for _, rootHome := range []string{"/", "//"} {
			for _, cmd := range []string{"record", "verify", "print-real"} {
				res := f.runRelative(t, "host-kubeconfig.sh", []string{cmd, outside}, "HOME="+rootHome)
				assert.Equal(t, 1, res.code, "HOME=%s %s: %s", rootHome, cmd, res.stderr)
			}
		}
		assert.NoFileExists(t, outside)
	})

	t.Run("handles caller HOME with trailing slashes cleanly", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, "host-kubeconfig.sh")
		callerHome := t.TempDir()
		env := "HOME=" + callerHome + "/"
		for _, baseline := range []string{filepath.Join(callerHome, "baseline-one"), callerHome + "//baseline-two"} {
			rec := f.runRelative(t, "host-kubeconfig.sh", []string{"record", baseline}, env)
			require.Equal(t, 0, rec.code, rec.stderr)
			pr := f.runRelative(t, "host-kubeconfig.sh", []string{"print-real", baseline}, env)
			require.Equal(t, 0, pr.code, pr.stderr)
			assert.Equal(t, "absent\n", pr.stdout)
			ver := f.runRelative(t, "host-kubeconfig.sh", []string{"verify", "--remove", baseline}, env)
			require.Equal(t, 0, ver.code, ver.stderr)
		}
		// Mutating caller HOME/.kube/config is still detected when HOME has a trailing slash.
		baseline := filepath.Join(callerHome, "baseline-mut")
		require.Equal(t, 0, f.runRelative(t, "host-kubeconfig.sh", []string{"record", baseline}, env).code)
		writeFile(t, filepath.Join(callerHome, ".kube", "config"), c.yaml, 0o600)
		ver := f.runRelative(t, "host-kubeconfig.sh", []string{"verify", baseline}, env)
		assert.Equal(t, 1, ver.code, ver.stderr)
		assert.Contains(t, ver.stderr, "host kubeconfig changed: file was created")
		assertNoHackCanaryLeak(t, ver.stdout+ver.stderr, c, sha(c.yaml))
	})

	t.Run("refuses malformed and canary-stuffed baselines without echoing contents", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, "host-kubeconfig.sh")
		cases := []struct {
			name    string
			content string
		}{
			{"raw canary yaml", c.yaml},
			{"canary digest", "real=" + c.token + "\n"},
			{"duplicate real", "real=absent\nreal=absent\n"},
			{"unpaired caller_home", "real=absent\ncaller_home=" + sha("x") + "\n"},
			{"canary caller digest", "real=absent\ncaller_home=" + sha("x") + "\ncaller=" + c.password + "\n"},
			{"embedded NUL byte", "real=ab\x00sent\n" + c.token + "\n"},
			{"oversized baseline", "real=absent\n" + strings.Repeat(c.yaml, 60)},
		}
		for _, tc := range cases {
			rel := ".kube/bad-" + strings.ReplaceAll(tc.name, " ", "-")
			f.write(t, rel, tc.content)
			for _, cmd := range []string{"verify", "print-real", "record"} {
				res := f.runRelative(t, "host-kubeconfig.sh", []string{cmd, rel})
				assert.Equal(t, 1, res.code, "%s %s: %s", cmd, tc.name, res.stderr)
				assertNoHackCanaryLeak(t, res.stdout+res.stderr, c)
			}
		}
	})

	t.Run("usage and missing baseline errors", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, "host-kubeconfig.sh")
		for _, args := range [][]string{nil, {"bogus"}, {"record"}, {"verify"}, {"print-real"}, {"clean"}, {"fingerprint"}} {
			res := f.run(t, "host-kubeconfig.sh", args)
			assert.Equal(t, 2, res.code, "%v: %s", args, res.stderr)
			assert.Contains(t, res.stderr, "usage:")
		}
		require.NoError(t, os.MkdirAll(filepath.Join(f.root, ".kube"), 0o750))
		for _, cmd := range []string{"verify", "print-real"} {
			res := f.runRelative(t, "host-kubeconfig.sh", []string{cmd, ".kube/missing"})
			assert.Equal(t, 1, res.code, res.stderr)
		}
	})
}
