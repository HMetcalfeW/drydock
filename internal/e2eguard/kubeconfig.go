package e2eguard

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	scanChunkSize    = 32 * 1024
	maxBaselineBytes = 4096
)

var drydockContextNeedle = []byte("kind-drydock")

// Baseline holds the validated entries parsed from a hack/host-kubeconfig.sh baseline file.
type Baseline struct {
	Real             string
	CallerHomeSHA256 string
	Caller           string
}

// HostKubeconfigPath returns the user's host kubeconfig path from the OS user database rather
// than $HOME, so clean-env wrappers, CI scratch homes, and CGO_ENABLED=0 builds never bypass
// host checks or fall back to environment variables.
func HostKubeconfigPath() (string, error) {
	return hostKubeconfigPath(func() (*user.User, error) {
		return user.LookupId(strconv.Itoa(os.Getuid()))
	})
}

func hostKubeconfigPath(lookup func() (*user.User, error)) (string, error) {
	u, err := lookup()
	if err != nil {
		return "", fmt.Errorf("resolve user home directory: %w", err)
	}
	if u == nil || u.HomeDir == "" || !filepath.IsAbs(u.HomeDir) {
		return "", errors.New("user home directory is not an absolute path")
	}
	return filepath.Join(u.HomeDir, ".kube", "config"), nil
}

// CallerHomeDigest returns the canonical lowercase SHA-256 hex digest of home after stripping
// trailing slashes (matching normalize_caller_home in hack/host-kubeconfig.sh), or "" when home
// is empty, relative, or consists only of slashes.
func CallerHomeDigest(home string) string {
	if home == "" || !filepath.IsAbs(home) {
		return ""
	}
	trimmed := strings.TrimRight(home, "/")
	if trimmed == "" {
		return ""
	}
	return sha256HexBytes([]byte(trimmed))
}

// HostKubeconfigDigest returns a canonical, non-secret fingerprint of the host kubeconfig entry at
// path, matching `hack/host-kubeconfig.sh fingerprint` byte for byte. It never opens non-regular
// files (FIFOs, sockets, devices) and never echoes file contents or symlink targets.
func HostKubeconfigDigest(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "absent", nil
		}
		return "", fmt.Errorf("stat host kubeconfig: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(path)
		if err != nil {
			return "", errors.New("read host kubeconfig symlink")
		}
		targetHash := sha256HexBytes([]byte(target))
		targetState, err := statTargetState(path)
		if err != nil {
			return "", err
		}
		return "symlink:" + targetHash + ":" + targetState, nil
	}
	return regularOrKindDigest(path, info, false)
}

func statTargetState(path string) (string, error) {
	targetInfo, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "absent", nil
		}
		return "", fmt.Errorf("stat host kubeconfig target: %w", err)
	}
	return regularOrKindDigest(path, targetInfo, true)
}

func regularOrKindDigest(path string, info os.FileInfo, followSymlink bool) (string, error) {
	switch {
	case info.Mode().IsRegular():
		digest, err := hashFile(path, followSymlink)
		if err != nil {
			return "", err
		}
		return "file:" + digest, nil
	case info.IsDir():
		return "dir", nil
	default:
		return "other", nil
	}
}

func openRegularFile(path string, followSymlink bool, label string) (*os.File, error) {
	flags := os.O_RDONLY | syscall.O_NONBLOCK
	if !followSymlink {
		flags |= syscall.O_NOFOLLOW
	}
	f, err := os.OpenFile(path, flags, 0) //nolint:gosec // fixed host kubeconfig or baseline path validated by caller
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", label, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat %s: %w", label, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, errors.New(label + " is not a regular file")
	}
	return f, nil
}

func hashFile(path string, followSymlink bool) (string, error) {
	f, err := openRegularFile(path, followSymlink, "host kubeconfig")
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("read host kubeconfig: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validTargetState(s string) bool {
	if s == "absent" || s == "dir" || s == "other" {
		return true
	}
	digest, ok := strings.CutPrefix(s, "file:")
	return ok && isLowerHex64(digest)
}

// ValidHostKubeconfigDigest reports whether fp matches the canonical host kubeconfig fingerprint
// format produced by HostKubeconfigDigest and hack/host-kubeconfig.sh.
func ValidHostKubeconfigDigest(fp string) bool {
	if validTargetState(fp) {
		return true
	}
	rest, ok := strings.CutPrefix(fp, "symlink:")
	if !ok {
		return false
	}
	targetHash, targetState, ok := strings.Cut(rest, ":")
	return ok && isLowerHex64(targetHash) && validTargetState(targetState)
}

func fingerprintKind(fp string) string {
	kind, _, _ := strings.Cut(fp, ":")
	return kind
}

// CompareHostKubeconfig compares two canonical host kubeconfig fingerprints and returns a fixed,
// non-echoing error when either fingerprint is invalid or the entry changed.
func CompareHostKubeconfig(before, after string) error {
	if !ValidHostKubeconfigDigest(before) {
		return errors.New("invalid host kubeconfig baseline digest")
	}
	if !ValidHostKubeconfigDigest(after) {
		return errors.New("invalid host kubeconfig digest")
	}
	if before == after {
		return nil
	}
	switch {
	case before == "absent":
		return errors.New("host kubeconfig changed: file was created")
	case after == "absent":
		return errors.New("host kubeconfig changed: file was removed")
	case fingerprintKind(before) != fingerprintKind(after):
		return errors.New("host kubeconfig changed: entry type changed")
	default:
		return errors.New("host kubeconfig changed: digest differs")
	}
}

// CheckNoDrydockContext scans a regular file at path in bounded chunks without converting contents
// to string, failing with a constant non-echoing error if "kind-drydock" appears anywhere. Absent
// paths, dangling symlinks and non-regular files (directories, FIFOs, sockets, devices) pass
// without opening.
func CheckNoDrydockContext(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat host kubeconfig: %w", err)
	}
	followSymlink := info.Mode()&os.ModeSymlink != 0
	if followSymlink {
		info, err = os.Stat(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("stat host kubeconfig target: %w", err)
		}
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	f, err := openRegularFile(path, followSymlink, "host kubeconfig")
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return scanNoDrydockContext(f)
}

func scanNoDrydockContext(r io.Reader) error {
	overlap := len(drydockContextNeedle) - 1
	buf := make([]byte, overlap+scanChunkSize)
	carry := 0
	for {
		n, err := r.Read(buf[carry : carry+scanChunkSize])
		if n > 0 {
			window := buf[:carry+n]
			if bytes.Contains(window, drydockContextNeedle) {
				return errors.New("host kubeconfig contains the kind-drydock context")
			}
			if len(window) >= overlap {
				copy(buf[:overlap], window[len(window)-overlap:])
				carry = overlap
			} else {
				carry = len(window)
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read host kubeconfig: %w", err)
		}
	}
}

// ParseBaselineFile reads a baseline file written by hack/host-kubeconfig.sh, rejecting symlinks
// and oversized, NUL-containing, or malformed inputs without echoing file contents, and returns
// the validated Baseline.
func ParseBaselineFile(path string) (Baseline, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return Baseline{}, fmt.Errorf("stat host kubeconfig baseline: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return Baseline{}, errors.New("host kubeconfig baseline must not be a symlink")
	}
	if !info.Mode().IsRegular() {
		return Baseline{}, errors.New("host kubeconfig baseline is not a regular file")
	}
	f, err := openRegularFile(path, false, "host kubeconfig baseline")
	if err != nil {
		return Baseline{}, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBaselineBytes+1))
	if err != nil {
		return Baseline{}, fmt.Errorf("read host kubeconfig baseline: %w", err)
	}
	if len(data) > maxBaselineBytes {
		return Baseline{}, errors.New("host kubeconfig baseline file is too large")
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return Baseline{}, errors.New("invalid host kubeconfig baseline file")
	}
	var (
		base           Baseline
		seenReal       bool
		seenCallerHome bool
		seenCaller     bool
	)
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			return Baseline{}, errors.New("invalid host kubeconfig baseline file")
		}
		switch key {
		case "real":
			if seenReal || !ValidHostKubeconfigDigest(val) {
				return Baseline{}, errors.New("invalid host kubeconfig baseline file")
			}
			base.Real = val
			seenReal = true
		case "caller_home":
			if seenCallerHome || !isLowerHex64(val) {
				return Baseline{}, errors.New("invalid host kubeconfig baseline file")
			}
			base.CallerHomeSHA256 = val
			seenCallerHome = true
		case "caller":
			if seenCaller || !ValidHostKubeconfigDigest(val) {
				return Baseline{}, errors.New("invalid host kubeconfig baseline file")
			}
			base.Caller = val
			seenCaller = true
		default:
			return Baseline{}, errors.New("invalid host kubeconfig baseline file")
		}
	}
	if !seenReal || seenCallerHome != seenCaller {
		return Baseline{}, errors.New("invalid host kubeconfig baseline file")
	}
	return base, nil
}
