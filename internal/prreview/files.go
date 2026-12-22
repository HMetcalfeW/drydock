package prreview

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

func safeGitPath(name string) bool {
	return name != "" && name != "." && len(name) <= maxPathBytes && path.Clean(name) == name &&
		!path.IsAbs(name) && !strings.ContainsAny(name, "\\:") &&
		utf8.ValidString(name) && strings.IndexFunc(name, unicode.IsControl) == -1 && !sensitivePath(name)
}

func sensitivePath(name string) bool {
	for part := range strings.SplitSeq(strings.ToLower(name), "/") {
		switch part {
		case "..", ".git", ".aws", ".ssh", ".gnupg", ".kube", ".docker", ".netrc", ".npmrc",
			".pypirc", "credentials", "credentials.json", "kubeconfig", "id_rsa", "id_ed25519",
			"secrets", "secret.yml", "secret.yaml", "secrets.yml", "secrets.yaml":
			return true
		}
		if strings.Contains(part, ".env.") || strings.HasSuffix(part, ".env") ||
			strings.HasSuffix(part, ".pem") || strings.HasSuffix(part, ".key") ||
			strings.HasSuffix(part, ".p12") || strings.HasSuffix(part, ".pfx") ||
			strings.HasSuffix(part, ".tfstate") || strings.HasSuffix(part, ".tfvars") ||
			strings.Contains(part, ".tfstate.") {
			return true
		}
	}
	return strings.Contains("/"+strings.ToLower(name)+"/", "/.config/gh/")
}

// drydockConfigPath reports whether a slash-separated path lies in a .config/drydock directory. It is
// not part of sensitivePath, which receipts also apply when they reopen paths recorded by older runs.
func drydockConfigPath(name string) bool {
	return strings.Contains("/"+strings.ToLower(name)+"/", "/.config/drydock/")
}

// credentialPath reports whether a slash-separated path has a credential name that is refused only for
// files about to be sent. Like drydockConfigPath, it is not part of sensitivePath.
func credentialPath(name string) bool {
	lower := strings.ToLower(name)
	for part := range strings.SplitSeq(lower, "/") {
		switch part {
		case ".envrc", ".git-credentials", ".pgpass", ".htpasswd", ".vault-token", ".terraformrc",
			"terraform.rc", "_netrc", ".boto", ".s3cfg", ".my.cnf", ".dockerconfigjson", "id_dsa",
			"id_ecdsa", "id_ecdsa_sk", "id_ed25519_sk", "secret.json", "secrets.json",
			"service-account.json", "service_account.json", "serviceaccount.json",
			"application_default_credentials.json", "client_secret.json", "credentials.tfrc.json", ".dockercfg":
			return true
		}
	}
	// A suffix names a kind of file, so it counts on the last component only: a source directory may
	// carry one.
	switch path.Ext(lower) {
	case ".jks", ".keystore", ".kdbx", ".ppk":
		return true
	}
	return strings.HasSuffix(lower, ".tfvars.json") || strings.Contains("/"+lower+"/", "/.config/hub/")
}

func plainText(value string) bool {
	return utf8.ValidString(value) && strings.IndexFunc(value, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t'
	}) == -1
}

// containsPrivateKey reports whether any line is a private key header. plainText allows a byte order
// mark, which TrimSpace does not strip, so it is trimmed with the surrounding whitespace.
func containsPrivateKey(data []byte) bool {
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		line = bytes.TrimFunc(line, func(r rune) bool { return unicode.IsSpace(r) || r == '\uFEFF' })
		if bytes.HasPrefix(line, []byte("-----BEGIN ")) && bytes.HasSuffix(line, []byte("PRIVATE KEY-----")) ||
			bytes.HasPrefix(line, []byte("-----BEGIN PGP PRIVATE KEY BLOCK-----")) ||
			bytes.HasPrefix(line, []byte("-----BEGIN PGP SECRET KEY BLOCK-----")) {
			return true
		}
	}
	return false
}

// privateKeyHeader is the pattern of the headers that open a private key.
const privateKeyHeader = `-----BEGIN (?:PGP (?:PRIVATE|SECRET) KEY BLOCK|[A-Za-z0-9 _-]{0,64}PRIVATE KEY)-----`

// embeddedPrivateKey matches a private key header anywhere that key-like text follows, as in a key kept
// in a JSON, YAML or source string or in a comment. RE2 matches in linear time, however many headers a file holds.
var embeddedPrivateKey = regexp.MustCompile(privateKeyHeader +
	// Spacing, quotes, concatenation, comment marks and margins may stand before the key.
	`(?:[\s"'+,#*;>|` + "`" + `-]|//` +
	// An escaped line break or tab is taken whole, so that none of its letters counts as key text.
	`|\\+(?:[nrt]|\r?\n|(?i:u000|x0)[9aAdD])` +
	// So are a string prefix, as before Python bytes, and a join between quoted parts, as in PHP.
	`|(?i:[rbuf]{1,2})["']|["']\s*\.\s*["'])*` +
	`(?:[A-Za-z0-9+/]{20}|(?:Proc-Type|DEK-Info|Version|Comment|Hash|Charset):)`)

var (
	leadingPrivateKey = regexp.MustCompile(`^` + privateKeyHeader)
	leadingBase64     = regexp.MustCompile(`^[A-Za-z0-9+/]*`)
	// encodedBegin is how the base64 form of a header starts, as in a Kubernetes Secret or a kubeconfig.
	encodedBegin = []byte("LS0tLS1CRUdJTi")
)

// maxEncodedPrefix holds the base64 form of the longest header, with room for line wrapping.
const maxEncodedPrefix = 512

// encodedPrivateKey reports whether base64 text that starts at a private key header appears anywhere.
func encodedPrivateKey(data []byte) bool {
	for {
		start := bytes.Index(data, encodedBegin)
		if start < 0 {
			return false
		}
		data = data[start:]
		unwrapped := bytes.Join(bytes.Fields(data[:min(len(data), maxEncodedPrefix)]), nil)
		// A run cut mid-group still decodes up to the cut, which is past any header.
		decoded, _ := base64.RawStdEncoding.DecodeString(string(leadingBase64.Find(unwrapped)))
		if leadingPrivateKey.Match(decoded) {
			return true
		}
		data = data[len(encodedBegin):]
	}
}

// outgoingPrivateKey is the check for content about to be sent. Receipts apply only containsPrivateKey
// to the reasoning that older runs saved.
func outgoingPrivateKey(data []byte) bool {
	return containsPrivateKey(data) || embeddedPrivateKey.Match(data) || encodedPrivateKey(data)
}

var errCriteriaInConfig = errors.New("criteria file must not be in a .config/drydock directory")

func readCriteria(name string) (string, error) {
	if name == "" {
		return "", errors.New("a criteria file is required")
	}
	absolute, err := filepath.Abs(name)
	if err != nil {
		return "", fmt.Errorf("open criteria path: %w", err)
	}
	if drydockConfigPath(filepath.ToSlash(absolute)) {
		return "", errCriteriaInConfig
	}
	if credentialPath(filepath.ToSlash(absolute)) {
		return "", fmt.Errorf("criteria file %q has a name reserved for credentials", name)
	}
	root, base, err := openParent(name)
	if err != nil {
		return "", fmt.Errorf("open criteria path: %w", err)
	}
	defer func() { _ = root.Close() }()
	resolved, err := resolvedPath(root)
	if err != nil {
		return "", fmt.Errorf("resolve criteria path: %w", err)
	}
	if drydockConfigPath(filepath.ToSlash(resolved)) {
		return "", errCriteriaInConfig
	}
	data, err := readRegular(root, base, maxCriteriaBytes, false)
	if err != nil {
		return "", fmt.Errorf("read criteria file: %w", err)
	}
	value := string(data)
	if !plainText(value) || strings.TrimSpace(value) == "" {
		return "", errors.New("criteria must be nonempty plain UTF-8 text")
	}
	if outgoingPrivateKey(data) {
		return "", errors.New("criteria file contains private key material")
	}
	return value, nil
}

func openParent(name string) (*os.File, string, error) {
	absolute, err := filepath.Abs(name)
	if err != nil {
		return nil, "", err
	}
	if name == "" || sensitivePath(filepath.ToSlash(absolute)) {
		return nil, "", errors.New("file path is missing or reserved for credentials")
	}
	parent, err := openDir(filepath.Dir(absolute))
	return parent, filepath.Base(absolute), err
}

func existingDir(name string) (string, error) {
	absolute, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", err
	}
	if resolved != standardSystemPath(absolute) {
		return "", errors.New("symlinks in input directory paths are unsupported")
	}
	return resolved, nil
}

func standardSystemPath(absolute string) string {
	// macOS exposes /tmp and /var as aliases of their standard /private directories.
	if runtime.GOOS == "darwin" &&
		(strings.HasPrefix(absolute+"/", "/tmp/") || strings.HasPrefix(absolute+"/", "/var/")) {
		return "/private" + absolute
	}
	return absolute
}

func openDir(absolute string) (*os.File, error) {
	dir, err := os.Open("/")
	if err != nil {
		return nil, err
	}
	for part := range strings.SplitSeq(strings.TrimPrefix(standardSystemPath(absolute), "/"), "/") {
		if part == "" {
			continue
		}
		next, err := openAt(dir, part, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		_ = dir.Close()
		if err != nil {
			return nil, fmt.Errorf("open input directory without following symlinks: %w", err)
		}
		dir = next
	}
	return dir, nil
}

func openAt(dir *os.File, name string, flags int, mode uint32) (*os.File, error) {
	// os.Root may resolve a symlink within the root even when called with O_NOFOLLOW.
	fd, err := unix.Openat(int(dir.Fd()), name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, mode)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), filepath.Join(dir.Name(), name)), nil
}

func readRegular(root *os.File, name string, limit int, private bool) ([]byte, error) {
	file, err := openAt(root, name, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || private && info.Mode().Perm() != 0o600 {
		return nil, errors.New("path must be a regular file with the required permissions")
	}
	if info.Size() > int64(limit) {
		return nil, fmt.Errorf("file exceeds the %d byte limit", limit)
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err == nil && len(data) > limit {
		return nil, fmt.Errorf("file exceeds the %d byte limit", limit)
	}
	return data, err
}
