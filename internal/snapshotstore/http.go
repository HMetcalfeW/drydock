package snapshotstore

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"time"
)

const (
	// maxRequestBytes bounds the body of an upload-pack request, packed and unpacked.
	maxRequestBytes = 64 << 10
	serviceLine     = "001e# service=git-upload-pack\n0000"
)

var (
	writePath       = regexp.MustCompile(`^/snapshots/([0-9a-f]{16})(?:/([0-9a-f]{40}))?$`)
	readPath        = regexp.MustCompile(`^/([0-9a-f]{16}/[0-9a-f]{40})/(info/refs|git-upload-pack)$`)
	protocolVersion = regexp.MustCompile(`^version=[012]$`)

	refuseNotFound    = &refusal{status: http.StatusNotFound, Code: "not_found"}
	refuseMethod      = &refusal{status: http.StatusMethodNotAllowed, Code: "method_not_allowed"}
	refuseRequest     = &refusal{status: http.StatusBadRequest, Code: "bad_request"}
	refuseRequestSize = &refusal{status: http.StatusRequestEntityTooLarge, Code: "too_large"}
	refuseBusy        = &refusal{status: http.StatusServiceUnavailable, Code: "store_busy"}
)

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func refuse(w http.ResponseWriter, r *refusal) { reply(w, r.status, r) }

func allow(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	refuse(w, refuseMethod)
	return false
}

// WriteHandler serves the uploads, the metadata and /readyz. It trusts the fingerprint in the path: only the
// orchestration filter may reach it.
func (s *Store) WriteHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plain := r.URL.RawPath == "" && r.URL.RawQuery == ""
		m := writePath.FindStringSubmatch(r.URL.Path)
		switch {
		case plain && r.URL.Path == "/readyz":
			if allow(w, r, http.MethodGet) {
				reply(w, http.StatusOK, struct{}{})
			}
		case !plain || m == nil:
			refuse(w, refuseNotFound)
		case m[2] == "":
			if allow(w, r, http.MethodPost) {
				s.upload(w, r, m[1])
			}
		default:
			if allow(w, r, http.MethodGet) {
				s.metadata(w, m[1]+"/"+m[2])
			}
		}
	})
}

// endReadWithContext ends a read of the body when the request's context does, which a read does not see by
// itself: a stalled upload would hold the shutdown. It returns what the handler calls before it returns.
func endReadWithContext(w http.ResponseWriter, r *http.Request) func() {
	ended := make(chan struct{})
	stop := context.AfterFunc(r.Context(), func() {
		defer close(ended)
		// Refused only by a test's recorder, which has no connection.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now())
	})
	return func() {
		if !stop() {
			<-ended
		}
	}
}

func (s *Store) upload(w http.ResponseWriter, r *http.Request, fingerprint string) {
	defer endReadWithContext(w, r)()
	snapshot, refused := s.receive(r, fingerprint)
	if refused != nil {
		s.log.Info("snapshot refused", "func", "upload", "fingerprint", fingerprint, "status", refused.status,
			"error", refused.Code, "reason", refused.Reason)
		refuse(w, refused)
		return
	}
	s.log.Info("snapshot held", "func", "upload", "fingerprint", fingerprint, "commit", snapshot.Commit,
		"files", snapshot.Files, "bytes", snapshot.Bytes, "status", http.StatusOK)
	reply(w, http.StatusOK, snapshot)
}

func (s *Store) receive(r *http.Request, fingerprint string) (Snapshot, *refusal) {
	// The server gives 0 for a request that declares no length at all, and -1 for a chunked one.
	if r.ContentLength < 0 || r.Header.Get("Content-Length") == "" {
		return Snapshot{}, &refusal{status: http.StatusLengthRequired, Code: "length_required"}
	}
	if r.ContentLength > s.limit {
		return Snapshot{}, s.tooLarge(r.ContentLength)
	}
	if !s.uploading.TryLock() {
		return Snapshot{}, refuseBusy
	}
	defer s.uploading.Unlock()
	s.Sweep()
	return s.add(r.Context(), fingerprint, r.Body, r.ContentLength)
}

func (s *Store) metadata(w http.ResponseWriter, key string) {
	snapshot, release, ok := s.acquire(key)
	if !ok {
		refuse(w, refuseNotFound)
		return
	}
	release()
	// The caller named the commit.
	snapshot.Commit = ""
	reply(w, http.StatusOK, snapshot)
}

// ReadHandler serves the two requests of a smart-HTTP clone and nothing else.
func (s *Store) ReadHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := readPath.FindStringSubmatch(r.URL.Path)
		if m == nil || r.URL.RawPath != "" {
			refuse(w, refuseNotFound)
			return
		}
		advertise := m[2] == "info/refs" && r.Method == http.MethodGet && r.URL.RawQuery == "service=git-upload-pack"
		fetch := m[2] == "git-upload-pack" && r.Method == http.MethodPost && r.URL.RawQuery == ""
		if !advertise && !fetch {
			refuse(w, refuseNotFound)
			return
		}
		_, release, ok := s.acquire(m[1])
		if !ok {
			refuse(w, refuseNotFound)
			return
		}
		defer release()
		s.uploadPack(w, r, filepath.Join(s.root, m[1]), advertise)
	})
}

// answerWriter puts first before git's first byte and remembers that the answer has begun.
type answerWriter struct {
	to    io.Writer
	first string
	begun bool
}

func (a *answerWriter) Write(p []byte) (int, error) {
	if !a.begun {
		a.begun = true
		if _, err := io.WriteString(a.to, a.first); err != nil {
			return 0, err
		}
	}
	return a.to.Write(p)
}

func (s *Store) uploadPack(w http.ResponseWriter, r *http.Request, dir string, advertise bool) {
	args := []string{"upload-pack", "--stateless-rpc"}
	answer := &answerWriter{to: w}
	version := r.Header.Get("Git-Protocol")
	kind := "result"
	var body []byte
	if advertise {
		args, kind = append(args, "--http-backend-info-refs"), "advertisement"
		if version != "version=2" {
			answer.first = serviceLine
		}
	} else {
		var refused *refusal
		if body, refused = requestBody(w, r); refused != nil {
			refuse(w, refused)
			return
		}
	}
	var env []string
	if protocolVersion.MatchString(version) {
		env = []string{"GIT_PROTOCOL=" + version}
	}
	// One deadline for the wait for a place and for git.
	ctx, cancel := context.WithTimeout(r.Context(), s.serveTimeout)
	defer cancel()
	select {
	case s.serving <- struct{}{}:
		defer func() { <-s.serving }()
	case <-ctx.Done():
		s.log.Warn("a read failed", "func", "uploadPack", "reason", "busy")
		refuse(w, refuseBusy)
		return
	}
	w.Header().Set("Content-Type", "application/x-git-upload-pack-"+kind)
	w.Header().Set("Cache-Control", "no-cache")
	err := s.git.run(ctx, bytes.NewReader(body), answer, env, append(args, dir)...)
	if err == nil {
		return
	}
	reason := "git_failed"
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		reason = "deadline"
	}
	s.log.Warn("a read failed", "func", "uploadPack", "reason", reason)
	if answer.begun {
		// Part of the answer is out: break the connection, so that it cannot pass for a whole one.
		panic(http.ErrAbortHandler)
	}
	refuse(w, refuseInternal)
}

func requestBody(w http.ResponseWriter, r *http.Request) ([]byte, *refusal) {
	var body io.Reader = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	if r.Header.Get("Content-Encoding") == "gzip" {
		unpacked, err := gzip.NewReader(body)
		if err != nil {
			return nil, refuseRequest
		}
		body = io.LimitReader(unpacked, maxRequestBytes+1)
	}
	data, err := io.ReadAll(body)
	var tooLong *http.MaxBytesError
	switch {
	case errors.As(err, &tooLong) || len(data) > maxRequestBytes:
		return nil, refuseRequestSize
	case err != nil:
		return nil, refuseRequest
	}
	return data, nil
}
