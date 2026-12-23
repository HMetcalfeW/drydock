// Package snapshotstore keeps one-commit Git snapshots for a short time and serves them read-only over smart
// HTTP. Nothing outlives the process: the root is emptied at start.
package snapshotstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

const (
	// A check may take checkBase and checkPerMiB for each MiB of the limit.
	checkBase    = time.Minute
	checkPerMiB  = 50 * time.Millisecond
	serveTimeout = 5 * time.Minute
	// maxServing is how many read requests run git at once; it bounds their memory together.
	maxServing = 4

	// Neither checking nor serving may hold a large file. pack.window=0 keeps the git that serves a clone from
	// searching for deltas, which the pack does not hold and each clone would pay for.
	repositoryConfig = "[core]\n\tbigFileThreshold = 1m\n\tdeltaBaseCacheLimit = 16m\n" +
		"[pack]\n\twindow = 0\n\tthreads = 1\n"
)

// Config is what a store needs. Now defaults to time.Now.
type Config struct {
	Root                 string
	LimitMiB, StorageMiB int
	Keep                 time.Duration
	Logger               *slog.Logger
	Now                  func() time.Time
}

// Snapshot is what the store says of one it holds. Bytes is the size of a checkout in disk blocks.
type Snapshot struct {
	Commit string `json:"commit,omitempty"`
	Files  int64  `json:"files"`
	Bytes  int64  `json:"bytes"`
}

type held struct {
	Snapshot
	disk    int64
	expires time.Time
	// readers are the requests served from it now; it is not removed while there is one.
	readers int
}

// Store holds the snapshots of one directory.
type Store struct {
	root           string
	limit, storage int64
	keep           time.Duration
	log            *slog.Logger
	now            func() time.Time
	git            git

	checkTimeout, serveTimeout time.Duration

	// serving holds a place for each read request that runs git.
	serving chan struct{}

	// uploading is held for the whole of an upload: one at a time.
	uploading sync.Mutex

	mu   sync.Mutex
	held map[string]*held // by "<fingerprint>/<commit>", the directory under root
	used int64
	// swept numbers the directories that expired snapshots are renamed to.
	swept int
}

// New empties cfg.Root and returns a store on it.
func New(cfg Config) (*Store, error) {
	path, err := exec.LookPath("git")
	if err == nil {
		path, err = filepath.Abs(path)
	}
	if err != nil {
		return nil, fmt.Errorf("git: %w", err)
	}
	if err := empty(cfg.Root); err != nil {
		return nil, fmt.Errorf("empty the root: %w", err)
	}
	home := filepath.Join(cfg.Root, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		return nil, fmt.Errorf("make git's home: %w", err)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Store{
		root: cfg.Root, limit: int64(cfg.LimitMiB) << 20, storage: int64(cfg.StorageMiB) << 20, keep: cfg.Keep,
		log: cfg.Logger, now: now, git: git{path: path, home: home},
		checkTimeout: checkBase + time.Duration(cfg.LimitMiB)*checkPerMiB, serveTimeout: serveTimeout,
		serving: make(chan struct{}, maxServing), held: map[string]*held{},
	}, nil
}

// empty removes what is in dir, which is a mount and stays.
func empty(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

// add checks the pack in body and keeps it for the caller with this fingerprint.
func (s *Store) add(ctx context.Context, fingerprint string, body io.Reader, length int64) (Snapshot, *refusal) {
	// On the store's own volume, so that the rename is one step.
	dir, err := os.MkdirTemp(s.root, "incoming-")
	if err != nil {
		return Snapshot{}, s.internal("add", err)
	}
	// Nothing is left of a refused or already held upload; a kept one has been renamed away.
	defer func() { _ = os.RemoveAll(dir) }()
	if err := s.git.run(ctx, nil, nil, nil, "init", "--quiet", "--bare", "--template=", "--initial-branch=main", dir); err != nil {
		return Snapshot{}, s.internal("add", err)
	}
	if err := appendFile(filepath.Join(dir, "config"), repositoryConfig); err != nil {
		return Snapshot{}, s.internal("add", err)
	}
	pack, count, refused := s.spool(dir, body, length)
	if refused != nil {
		return Snapshot{}, refused
	}
	ctx, cancel := context.WithTimeout(ctx, s.checkTimeout)
	defer cancel()
	snapshot, refused := s.check(ctx, dir, pack, count)
	if refused != nil {
		return Snapshot{}, refused
	}
	if err := s.git.run(ctx, nil, nil, nil, "--git-dir="+dir, "update-ref", "refs/heads/main", snapshot.Commit); err != nil {
		return Snapshot{}, s.internal("add", err)
	}
	return s.publish(fingerprint, dir, snapshot)
}

func appendFile(name, content string) error {
	file, err := os.OpenFile(name, os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // our own directory
	if err != nil {
		return err
	}
	_, err = file.WriteString(content)
	return errors.Join(err, file.Close())
}

func (s *Store) publish(fingerprint, dir string, snapshot Snapshot) (Snapshot, *refusal) {
	disk, err := diskUse(dir)
	if err != nil {
		return Snapshot{}, s.internal("publish", err)
	}
	key := fingerprint + "/" + snapshot.Commit
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.held[key]; old != nil {
		old.expires = s.now().Add(s.keep)
		return old.Snapshot, nil
	}
	if s.used+disk > s.storage {
		return Snapshot{}, refuseFull
	}
	dest := filepath.Join(s.root, key)
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil { //nolint:gosec // the route admits 16 hex digits and the store computed the commit
		return Snapshot{}, s.internal("publish", err)
	}
	if err := os.Rename(dir, dest); err != nil { //nolint:gosec // the same path
		return Snapshot{}, s.internal("publish", err)
	}
	s.held[key] = &held{Snapshot: snapshot, disk: disk, expires: s.now().Add(s.keep)}
	s.used += disk
	return snapshot, nil
}

// diskUse is what dir takes on disk: every file in whole blocks, and a block for every directory.
func diskUse(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			total += diskBlock
			return nil
		}
		info, err := entry.Info()
		if err == nil {
			total += (info.Size() + diskBlock - 1) / diskBlock * diskBlock
		}
		return err
	})
	return total, err
}

// acquire returns the snapshot under key that has not expired. It is not removed until release is called.
func (s *Store) acquire(key string) (snapshot Snapshot, release func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.held[key]
	if entry == nil || !s.now().Before(entry.expires) {
		return Snapshot{}, nil, false
	}
	entry.readers++
	return entry.Snapshot, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		entry.readers--
	}, true
}

// Sweep removes the expired snapshots that no request is reading; the others go at a later call.
func (s *Store) Sweep() {
	// The bytes of one that cannot be removed stay counted: they are still on the disk.
	for dir, disk := range s.retire() {
		if err := os.RemoveAll(dir); err != nil {
			s.log.Error("an expired snapshot was not removed", "func", "Sweep", "error", err)
			continue
		}
		s.mu.Lock()
		s.used -= disk
		s.mu.Unlock()
	}
}

// retire forgets the expired snapshots and renames their directories out of the way in one step, so that a
// new upload never finds one half removed. It returns the directories and what each takes on disk.
func (s *Store) retire() map[string]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	retired := map[string]int64{}
	for key, entry := range s.held {
		if entry.readers > 0 || s.now().Before(entry.expires) {
			continue
		}
		dir := filepath.Join(s.root, key)
		s.swept++
		away := filepath.Join(s.root, "expired-"+strconv.Itoa(s.swept))
		if err := os.Rename(dir, away); err != nil {
			s.log.Error("an expired snapshot was not removed", "func", "retire", "error", err)
			continue
		}
		// Fails while the fingerprint has another snapshot.
		_ = os.Remove(filepath.Dir(dir))
		delete(s.held, key)
		retired[away] = entry.disk
	}
	return retired
}
