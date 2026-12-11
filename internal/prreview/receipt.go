package prreview

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// ReceiptVersion identifies the format of receipts written by this client.
const ReceiptVersion = 2

// JSON escaping can expand text by up to six times. At the field limits, 50 findings
// with 1024-byte reasons and 256-byte paths, 16 snapshot paths of 256 bytes each,
// and four 512-byte IDs take 411 KiB, leaving room for syntax and fixed metadata.
const maxReceiptBytes = 512 << 10

// Receipt records the review identity, task state, and fields needed to validate its result.
type Receipt struct {
	Version       int      `json:"version"`
	GatewayOrigin string   `json:"gateway_origin,omitempty"`
	Reviewer      string   `json:"reviewer"`
	MessageID     string   `json:"message_id"`
	ContextID     string   `json:"context_id,omitempty"`
	TaskID        string   `json:"task_id,omitempty"`
	State         string   `json:"state"`
	PromptSHA256  string   `json:"prompt_sha256"`
	Snapshot      Snapshot `json:"snapshot"`
	Result        *Result  `json:"result,omitempty"`
}

// LockReceipt protects lifecycle transitions while the caller interacts with the review task.
func LockReceipt(path string) (func(), error) {
	dir, _, err := openParent(path)
	if err != nil {
		return nil, fmt.Errorf("open receipt directory: %w", err)
	}
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = dir.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errors.New("another review operation holds the receipt directory lock")
		}
		return nil, fmt.Errorf("lock receipt directory: %w", err)
	}
	return sync.OnceFunc(func() { _ = dir.Close() }), nil
}

// CreateReceipt writes a private receipt atomically and fails if the path already exists.
func CreateReceipt(path string, receipt Receipt) error {
	return writeReceipt(path, receipt, true)
}

// LoadReceipt reads and validates a private receipt.
func LoadReceipt(path string) (Receipt, error) {
	dir, name, err := openParent(path)
	if err != nil {
		return Receipt{}, fmt.Errorf("open receipt path: %w", err)
	}
	defer func() { _ = dir.Close() }()
	data, err := readRegular(dir, name, maxReceiptBytes, true)
	if err != nil {
		return Receipt{}, fmt.Errorf("read receipt: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var receipt Receipt
	if err := decoder.Decode(&receipt); err != nil {
		return Receipt{}, errors.New("invalid receipt JSON")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return Receipt{}, errors.New("unexpected data after receipt JSON")
	}
	if err := validateReceipt(receipt); err != nil {
		return Receipt{}, err
	}
	return receipt, nil
}

// SaveReceipt atomically replaces an existing receipt while the caller holds its lifecycle lock.
func SaveReceipt(path string, receipt Receipt) error {
	return writeReceipt(path, receipt, false)
}

func writeReceipt(path string, receipt Receipt, create bool) error {
	if err := validateReceipt(receipt); err != nil {
		return err
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		return fmt.Errorf("encode receipt: %w", err)
	}
	if len(data)+1 > maxReceiptBytes {
		return fmt.Errorf("receipt exceeds %d bytes", maxReceiptBytes)
	}
	dir, name, err := openParent(path)
	if err != nil {
		return fmt.Errorf("open receipt path: %w", err)
	}
	defer func() { _ = dir.Close() }()
	dirFD := int(dir.Fd())
	if !create {
		var info unix.Stat_t
		if err := unix.Fstatat(dirFD, name, &info, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("read existing receipt metadata: %w", err)
		}
		if info.Mode&unix.S_IFMT != unix.S_IFREG || info.Mode&0o777 != 0o600 {
			return errors.New("existing receipt must be a regular file with mode 0600")
		}
	}
	temp := ".drydock-review-" + rand.Text()
	if err := stageReceipt(dir, temp, append(data, '\n')); err != nil {
		return err
	}
	defer func() { _ = unix.Unlinkat(dirFD, temp, 0) }()
	if create {
		// Linking the complete file keeps readers from seeing a partial new receipt.
		if err := unix.Linkat(dirFD, temp, dirFD, name, 0); err != nil {
			return fmt.Errorf("create receipt: %w", err)
		}
		if err := unix.Unlinkat(dirFD, temp, 0); err != nil {
			return fmt.Errorf("remove temporary receipt: %w", err)
		}
	} else if err := unix.Renameat(dirFD, temp, dirFD, name); err != nil {
		return fmt.Errorf("replace receipt: %w", err)
	}
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync receipt directory: %w", err)
	}
	return nil
}

func stageReceipt(dir *os.File, name string, data []byte) error {
	file, err := openAt(dir, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create temporary receipt: %w", err)
	}
	_, writeErr := file.Write(data)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		_ = unix.Unlinkat(int(dir.Fd()), name, 0)
		return fmt.Errorf("flush receipt: %w", err)
	}
	return nil
}

func validateReceipt(r Receipt) error {
	if r.Version == 1 {
		return errors.New("version 1 receipt has no AgentGateway binding; the receipt and any saved result remain local")
	}
	if r.Version != ReceiptVersion {
		return errors.New("unsupported receipt version")
	}
	if origin, ok := NormalizeGatewayOrigin(r.GatewayOrigin); !ok || origin != r.GatewayOrigin {
		return errors.New("receipt has an invalid AgentGateway origin")
	}
	if !validReceiptID(r.Reviewer) || !validReceiptID(r.MessageID) ||
		len(r.PromptSHA256) != 64 || !lowerHex(r.PromptSHA256) {
		return errors.New("invalid receipt review identity")
	}
	if err := validateCommits(r.Snapshot.Base, r.Snapshot.Head); err != nil {
		return err
	}
	if len(r.Snapshot.Paths) == 0 || len(r.Snapshot.Paths) > maxPaths {
		return errors.New("receipt is missing bounded snapshot anchors")
	}
	for name, lines := range r.Snapshot.Paths {
		if !safeGitPath(name) || lines < 0 || lines > maxBlobBytes {
			return errors.New("receipt contains invalid snapshot anchors")
		}
	}
	return validateReceiptState(r)
}

func validateReceiptState(r Receipt) error {
	switch r.State {
	case "unresolved":
		if r.TaskID != "" || r.ContextID != "" || r.Result != nil {
			return errors.New("unresolved receipt contains task data")
		}
		return nil
	case "TASK_STATE_SUBMITTED", "TASK_STATE_WORKING", "TASK_STATE_COMPLETED", "TASK_STATE_FAILED",
		"TASK_STATE_CANCELED", "TASK_STATE_REJECTED", "TASK_STATE_INPUT_REQUIRED", "TASK_STATE_AUTH_REQUIRED":
	default:
		return errors.New("invalid receipt task state")
	}
	if !validReceiptID(r.TaskID) || !validReceiptID(r.ContextID) {
		return errors.New("receipt task identity is incomplete")
	}
	if r.Result == nil {
		return nil
	}
	if r.State != "TASK_STATE_COMPLETED" {
		return errors.New("receipt contains a result for an incomplete task")
	}
	return r.Snapshot.validateResult(*r.Result)
}

func validReceiptID(value string) bool {
	return value != "" && len(value) <= 512 && plainText(value) && strings.TrimSpace(value) == value &&
		!strings.ContainsAny(value, " \t\r\n")
}
