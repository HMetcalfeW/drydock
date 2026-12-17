package e2eguard

import (
	"errors"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHostKubeconfigPathLookup(t *testing.T) {
	t.Parallel()
	lookupErr := errors.New("passwd unavailable")
	tests := []struct {
		name    string
		lookup  func() (*user.User, error)
		want    string
		wantErr string
	}{
		{
			name:   "valid absolute home",
			lookup: func() (*user.User, error) { return &user.User{HomeDir: "/home/alice"}, nil },
			want:   filepath.Join("/home/alice", ".kube", "config"),
		},
		{
			name:    "lookup error",
			lookup:  func() (*user.User, error) { return nil, lookupErr },
			wantErr: "resolve user home directory: passwd unavailable",
		},
		{
			name:    "nil user",
			lookup:  func() (*user.User, error) { return nil, nil },
			wantErr: "user home directory is not an absolute path",
		},
		{
			name:    "empty home",
			lookup:  func() (*user.User, error) { return &user.User{HomeDir: ""}, nil },
			wantErr: "user home directory is not an absolute path",
		},
		{
			name:    "relative home",
			lookup:  func() (*user.User, error) { return &user.User{HomeDir: "relative/home"}, nil },
			wantErr: "user home directory is not an absolute path",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := hostKubeconfigPath(tc.lookup)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestHostKubeconfigPathLookupFailsClosedWithSpoofedHome(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	got, err := hostKubeconfigPath(func() (*user.User, error) {
		return nil, errors.New("uid not in passwd")
	})
	require.ErrorContains(t, err, "resolve user home directory: uid not in passwd")
	assert.Empty(t, got)
}

func TestOpenRegularFileHardening(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	reg := filepath.Join(dir, "regular")
	require.NoError(t, os.WriteFile(reg, []byte("ok"), 0o600))

	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(reg, link))

	fifo := filepath.Join(dir, "fifo")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))

	subDir := filepath.Join(dir, "dir")
	require.NoError(t, os.Mkdir(subDir, 0o750))

	// O_NOFOLLOW rejects symlinks when followSymlink is false.
	f, err := openRegularFile(link, false, "host kubeconfig baseline")
	require.ErrorContains(t, err, "open host kubeconfig baseline")
	assert.Nil(t, f)

	// Verified symlink target opens cleanly when followSymlink is true.
	f, err = openRegularFile(link, true, "host kubeconfig")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	// O_NONBLOCK opens FIFOs without blocking and f.Stat rejects non-regular entries.
	f, err = openRegularFile(fifo, false, "host kubeconfig")
	require.EqualError(t, err, "host kubeconfig is not a regular file")
	assert.Nil(t, f)

	f, err = openRegularFile(subDir, false, "host kubeconfig")
	require.EqualError(t, err, "host kubeconfig is not a regular file")
	assert.Nil(t, f)
}

type failingReader struct {
	chunks [][]byte
	err    error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if len(r.chunks) > 0 {
		n := copy(p, r.chunks[0])
		r.chunks = r.chunks[1:]
		return n, nil
	}
	return 0, r.err
}

func TestScanNoDrydockContextShortChunksAndErrors(t *testing.T) {
	t.Parallel()
	t.Run("small chunks below overlap length match across reads", func(t *testing.T) {
		t.Parallel()
		r := &failingReader{
			chunks: [][]byte{[]byte("abc"), []byte("kind-"), []byte("dry"), []byte("dock")},
			err:    io.EOF,
		}
		err := scanNoDrydockContext(r)
		require.EqualError(t, err, "host kubeconfig contains the kind-drydock context")
	})
	t.Run("small clean chunks pass", func(t *testing.T) {
		t.Parallel()
		r := &failingReader{
			chunks: [][]byte{[]byte("hi"), []byte(" there")},
			err:    io.EOF,
		}
		require.NoError(t, scanNoDrydockContext(r))
	})
	t.Run("read error propagates without echoing data", func(t *testing.T) {
		t.Parallel()
		r := &failingReader{
			chunks: [][]byte{[]byte("secret-payload-bytes")},
			err:    errors.New("disk I/O failure"),
		}
		err := scanNoDrydockContext(r)
		require.ErrorContains(t, err, "read host kubeconfig: disk I/O failure")
		assert.NotContains(t, err.Error(), "secret-payload-bytes")
	})
}
