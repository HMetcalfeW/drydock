package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path"
	"regexp"
	"sync"
	"time"
)

// The filter's side of the snapshot store: the one URL form that a caller passes as a workspace, and the two
// calls to the store. The store trusts the fingerprint in a path, so the filter alone chooses it.

const (
	snapshotURLPrefix   = "https://drydock-snapshots.kagent.svc/"
	snapshotPackType    = "application/x-git-packed-objects"
	snapshotMetaTimeout = 10 * time.Second
	// snapshotIdle ends a body that delivers nothing, since an upload holds the store's one slot.
	snapshotIdle = 30 * time.Second
	// snapshotReadGrace lets the upload's own deadline pass before its last read's, which would otherwise
	// pass for the caller hanging up.
	snapshotReadGrace = 250 * time.Millisecond
	maxStoreReply     = 4 << 10

	opSnapshotPut  = "snapshot_put"
	opSnapshotMeta = "snapshot_meta"

	// The gateway's route and the client both allow an upload of up to an hour.
	defaultSnapshotUploadMinutes, minSnapshotUploadMinutes, maxSnapshotUploadMinutes = 10, 1, 60
)

var (
	snapshotURLPattern = regexp.MustCompile(`^https://drydock-snapshots\.kagent\.svc/([0-9a-f]{16})/[0-9a-f]{40}$`)

	errSnapshotCommit = fmt.Errorf("%w: commit must be the last segment of the snapshot's url", errWorkspaceInvalid)
	errSnapshotRef    = fmt.Errorf("%w: a snapshot takes its commit, not a ref", errWorkspaceInvalid)

	failSnapshotMissing    = &workspaceFailure{"workspace_not_found", "the gateway holds no snapshot of yours at that URL; it may have expired. Run drydock-snapshot again, the preview and then --send; nothing was created or sent"}
	failSnapshotUnresolved = &workspaceFailure{"workspace_unresolved", "the snapshot store did not answer whether it holds that snapshot; nothing was created or sent. A person decides whether to try again"}
)

func failSnapshotFailed(deadline time.Duration) *workspaceFailure {
	return failNotReady(deadline, "The snapshot may have expired, or the worker pool was full")
}

type snapshotStore struct {
	origin   string
	client   *http.Client
	maxBytes int64
	// uploadLimit bounds one upload and idle the wait for the next bytes of its body.
	uploadLimit, idle time.Duration
	// uploading caps the uploads in flight at one, as the store's single slot does.
	uploading sync.Mutex
}

// newSnapshotStore returns nil with no origin: the filter then has no upload path and no snapshot workspace.
func newSnapshotStore(origin string, limits Limits, maxMiB int) (*snapshotStore, error) {
	if origin == "" {
		return nil, nil
	}
	u, ok := bareOrigin(origin)
	if !ok {
		return nil, errors.New("the snapshot store is not a bare http origin")
	}
	// A transport of its own, with no proxy: the store is in the cluster.
	transport := &http.Transport{
		DialContext:            (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		IdleConnTimeout:        30 * time.Second,
		MaxResponseHeaderBytes: 32 << 10,
		DisableCompression:     true,
	}
	return &snapshotStore{
		origin:      u.String(),
		client:      directClient(&http.Client{Transport: transport}),
		maxBytes:    int64(maxMiB) << 20,
		uploadLimit: time.Duration(limits.SnapshotUploadMinutes) * time.Minute,
		idle:        snapshotIdle,
	}, nil
}

// storedSnapshot is what the store answers about a snapshot it holds. Its metadata leaves the commit out.
type storedSnapshot struct {
	Commit string `json:"commit"`
	Files  int64  `json:"files"`
	Bytes  int64  `json:"bytes"`
}

func (s storedSnapshot) countsValid() bool { return s.Files >= 0 && s.Bytes >= 0 }

func (s *snapshotStore) do(req *http.Request) (int, []byte, error) {
	resp, err := s.client.Do(req) //nolint:gosec,nolintlint // the operator's origin and a path of checked hex; gosec reports this only in some runs
	if err != nil {
		return 0, nil, &callError{errBackend, transportClass(err), 0}
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := readBounded(resp.Body, maxStoreReply)
	if err != nil {
		return 0, nil, &callError{errBackend, transportClass(err), resp.StatusCode}
	}
	return resp.StatusCode, data, nil
}

// snapshotMeta asks the store what it holds of one snapshot. found is false with no error only on its 404.
func (s *snapshotStore) snapshotMeta(ctx context.Context, fingerprint, commit string) (files, size int64, found bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, snapshotMetaTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.origin+snapshotsPath+"/"+fingerprint+"/"+commit, nil)
	if err != nil {
		return 0, 0, false, err
	}
	status, data, err := s.do(req)
	if err != nil {
		return 0, 0, false, err
	}
	var held storedSnapshot
	switch {
	case status == http.StatusNotFound:
		return 0, 0, false, nil
	case status != http.StatusOK:
		return 0, 0, false, &callError{errBackend, classStatus, status}
	case json.Unmarshal(data, &held) != nil || !held.countsValid():
		return 0, 0, false, &callError{errBackend, classDecode, status}
	}
	return held.Files, held.Bytes, true, nil
}

// put streams the caller's body to the store in one request: no redirect, no proxy and no retry. gone is true
// when it failed on the caller's side: a body that stalled, broke off or ended early.
func (s *snapshotStore) put(w http.ResponseWriter, r *http.Request, fingerprint string) (status int, data []byte, gone bool, err error) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	end, _ := r.Context().Deadline()
	body := &uploadBody{from: r.Body, conn: http.NewResponseController(w), idle: s.idle, end: end.Add(snapshotReadGrace), closed: make(chan struct{})}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.origin+snapshotsPath+"/"+fingerprint, body) //nolint:gosec,nolintlint // the operator's origin and the filter's own fingerprint; gosec reports this only in some runs
	if err != nil {
		return 0, nil, false, err
	}
	req.ContentLength = r.ContentLength
	if r.ContentLength == 0 {
		// Go would send a body of unknown length.
		body.err = io.EOF
		_ = body.Close()
		req.Body = http.NoBody
	}
	req.Header.Set("Content-Type", snapshotPackType)
	status, data, err = s.do(req)
	// Read both before stop, which fails a read still under way and so ends the request's context.
	ended := r.Context().Err()
	gone = err != nil && !errors.Is(ended, context.DeadlineExceeded) && (ended != nil || body.broke())
	cancel()
	body.stop()
	return status, data, gone, err
}

// uploadBody is the caller's body as the transport reads it, on a goroutine of its own. Each read has a
// deadline, so that a stalled body does not hold the store's slot.
type uploadBody struct {
	from   io.Reader
	conn   *http.ResponseController
	idle   time.Duration
	end    time.Time
	closed chan struct{}
	once   sync.Once

	mu      sync.Mutex
	err     error // of the last read
	stopped bool
}

func (b *uploadBody) Read(p []byte) (int, error) {
	if err := b.arm(); err != nil {
		return 0, err
	}
	n, err := b.from.Read(p)
	b.mu.Lock()
	b.err = err
	b.mu.Unlock()
	return n, err
}

// arm sets the deadline of the next read. Nothing is set once the body has ended: the server then reads the
// connection itself, and a deadline would end the request.
func (b *uploadBody) arm() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped {
		return io.ErrClosedPipe
	}
	if b.err != nil {
		return b.err
	}
	next := time.Now().Add(b.idle)
	if next.After(b.end) {
		next = b.end
	}
	// Refused only by a test's recorder, which has no connection.
	_ = b.conn.SetReadDeadline(next)
	return nil
}

func (b *uploadBody) broke() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err != nil && !errors.Is(b.err, io.EOF)
}

// stop ends a read still under way and waits until the transport lets go of the body, which the handler must
// not return before.
func (b *uploadBody) stop() {
	b.mu.Lock()
	b.stopped = true
	if b.err == nil {
		_ = b.conn.SetReadDeadline(time.Now())
	}
	b.mu.Unlock()
	<-b.closed
}

// Close is the transport's: it leaves the caller's body to the server.
func (b *uploadBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

// isSnapshot reports whether url is a snapshot's. With no store there is no such form, and the URL is refused
// as any foreign one.
func (r *runs) isSnapshot(url string) bool {
	return r.snapshots != nil && snapshotURLPattern.MatchString(url)
}

// validate accepts a workspace of either form.
func (r *runs) validate(in workspaceInput) error {
	if !r.isSnapshot(in.URL) {
		_, _, err := in.validate()
		return err
	}
	if path.Base(in.URL) != in.Commit {
		return errSnapshotCommit
	}
	return nil
}

// checkPrepare checks the workspace of prepare_invoke, with no network.
func (r *runs) checkPrepare(in prepareWorkspaceInput) error {
	switch {
	case r.isSnapshot(in.URL) && in.Ref != "":
		return errSnapshotRef
	case r.isSnapshot(in.URL):
		return r.validate(workspaceInput{URL: in.URL, Commit: in.Commit})
	case in.Ref != "" && r.secretFor(in.URL) != "":
		return errPrivateRef
	}
	_, _, err := in.validate()
	return err
}

type snapshotSize struct{ files, bytes int64 }

// held asks the store for the caller's snapshot that in, a valid snapshot workspace, names. Another caller's
// is answered as one that is not there, and the store is not asked.
func (r *runs) held(ctx context.Context, fingerprint string, in workspaceInput) (*snapshotSize, *workspaceFailure) {
	if in.URL != snapshotURLPrefix+fingerprint+"/"+in.Commit {
		return nil, failSnapshotMissing
	}
	files, size, found, err := r.snapshots.snapshotMeta(ctx, fingerprint, in.Commit)
	switch {
	case err != nil:
		class, status := causeOf(err)
		writeFailure(ctx, r.logger, "held", opSnapshotMeta, class, status)
		return nil, failSnapshotUnresolved
	case !found:
		return nil, failSnapshotMissing
	}
	return &snapshotSize{files: files, bytes: size}, nil
}
