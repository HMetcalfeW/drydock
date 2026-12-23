package orchestration

import (
	"cmp"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"time"
)

const (
	snapshotsPath = "/snapshots"
	// snapshotReplyGrace is what the answer to an upload has after its limit.
	snapshotReplyGrace = 5 * time.Second
)

// uploadRefusal is the answer to an upload that leaves no snapshot: a fixed code, and the store's reason and
// numbers only where they are ones the client knows. The store's own text never reaches the caller.
type uploadRefusal struct {
	status      int
	Code        string `json:"error"`
	Reason      string `json:"reason,omitempty"`
	LimitMiB    int64  `json:"limit_mib,omitempty"`
	EstimateMiB int64  `json:"estimate_mib,omitempty"`
}

var (
	refuseUploadBody   = &uploadRefusal{status: http.StatusBadRequest, Code: "bad_request"}
	refuseUploadMethod = &uploadRefusal{status: http.StatusMethodNotAllowed, Code: "method_not_allowed"}
	refuseUploadLength = &uploadRefusal{status: http.StatusLengthRequired, Code: "length_required"}
	refuseUploadBusy   = &uploadRefusal{status: http.StatusServiceUnavailable, Code: "store_busy"}
	refuseUploadStore  = &uploadRefusal{status: http.StatusBadGateway, Code: "store_unavailable"}

	// packReasons is the store's closed list of reasons for a refused pack.
	packReasons = []string{
		"not_a_pack", "broken_object", "not_one_commit", "has_parent", "has_tag", "bad_mode",
		"unreferenced_object", "object_too_large", "has_delta",
	}
)

type uploadAnswer struct {
	Workspace workspaceInput `json:"workspace"`
	Files     int64          `json:"files"`
	Bytes     int64          `json:"bytes"`
}

// serveUpload relays an authenticated caller's pack to the store, and logs one line whatever came of it.
func (h *filter) serveUpload(w http.ResponseWriter, r *http.Request, id Identity) {
	start := time.Now()
	// The server's write timeout is far shorter than an upload.
	end, _ := r.Context().Deadline()
	_ = http.NewResponseController(w).SetWriteDeadline(end.Add(snapshotReplyGrace))
	fingerprint := principalFingerprint(h.publicOrigin, id)
	held, refused := h.relayUpload(w, r, fingerprint)
	status := http.StatusOK
	if refused != nil {
		status = refused.status
	}
	cmp.Or(h.logger, slog.Default()).LogAttrs(r.Context(), slog.LevelInfo, "snapshot upload",
		slog.String("func", "serveUpload"), slog.String("fingerprint", fingerprint), slog.String("commit", held.Commit),
		slog.Int64("files", held.Files), slog.Int64("bytes", held.Bytes), slog.Int("status", status),
		slog.Duration("duration", time.Since(start)))
	if refused == nil {
		writeJSON(w, uploadAnswer{
			Workspace: workspaceInput{URL: snapshotURLPrefix + fingerprint + "/" + held.Commit, Commit: held.Commit},
			Files:     held.Files, Bytes: held.Bytes,
		})
		return
	}
	// The body may be unread: without this the server reads some of it away before it sends the answer.
	w.Header().Set("Connection", "close")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(refused.status)
	_ = json.NewEncoder(w).Encode(refused)
}

// relayUpload refuses what it can from the head of the request, before a byte of the body, and streams the
// rest to the store.
func (h *filter) relayUpload(w http.ResponseWriter, r *http.Request, fingerprint string) (storedSnapshot, *uploadRefusal) {
	s := h.snapshots
	var none storedSnapshot
	switch {
	case r.Method != http.MethodPost:
		w.Header().Set("Allow", http.MethodPost)
		return none, refuseUploadMethod
	// The server gives 0 for a request that declares no length at all, and -1 for a chunked one.
	case r.ContentLength < 0 || r.Header.Get("Content-Length") == "":
		return none, refuseUploadLength
	case r.ContentLength > s.maxBytes:
		return none, &uploadRefusal{
			status: http.StatusRequestEntityTooLarge, Code: "too_large",
			LimitMiB: s.maxBytes >> 20, EstimateMiB: (r.ContentLength-1)>>20 + 1,
		}
	}
	if !s.uploading.TryLock() {
		return none, refuseUploadBusy
	}
	defer s.uploading.Unlock()
	status, data, gone, err := s.put(w, r, fingerprint)
	switch {
	case gone:
		return none, refuseUploadBody
	case err != nil:
		h.logCallError(r.Context(), "relayUpload", opSnapshotPut, err)
		return none, refuseUploadStore
	}
	held, refused := readStoreAnswer(status, data)
	if refused == refuseUploadStore {
		h.logFailure(r.Context(), "relayUpload", opSnapshotPut, classRejected, status)
	}
	return held, refused
}

// readStoreAnswer is the snapshot the store holds, or the refusal to pass on. Any answer that is not one of
// the store's known ones is refuseUploadStore.
func readStoreAnswer(status int, data []byte) (storedSnapshot, *uploadRefusal) {
	var none storedSnapshot
	if status == http.StatusOK {
		var held storedSnapshot
		if json.Unmarshal(data, &held) != nil || !commitPattern.MatchString(held.Commit) || !held.countsValid() {
			return none, refuseUploadStore
		}
		return held, nil
	}
	var answer uploadRefusal
	if json.Unmarshal(data, &answer) != nil {
		return none, refuseUploadStore
	}
	switch {
	case status == http.StatusRequestEntityTooLarge && answer.Code == "too_large":
		return none, &uploadRefusal{status: status, Code: "too_large", LimitMiB: max(answer.LimitMiB, 0), EstimateMiB: max(answer.EstimateMiB, 0)}
	case status == http.StatusUnprocessableEntity && answer.Code == "invalid_snapshot" && slices.Contains(packReasons, answer.Reason):
		return none, &uploadRefusal{status: status, Code: "invalid_snapshot", Reason: answer.Reason}
	case status == http.StatusInsufficientStorage && answer.Code == "store_full":
		return none, &uploadRefusal{status: status, Code: "store_full"}
	case status == http.StatusServiceUnavailable && answer.Code == "store_busy":
		return none, refuseUploadBusy
	}
	return none, refuseUploadStore
}
