package mockllm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

const (
	faultMarker   = "DRYDOCK-MOCK-FAULT"
	attemptHeader = "X-Retry-Attempt"
)

var faultForms = regexp.MustCompile(`^` + faultMarker +
	` (?:status=(429|500|503|529) until=([123])(?: retry-after=([1-9]))?|delay=([1-9])s|(midstream))`)

// faultEnd and faultOption make a typo a 400 and not a silent partial match. They read the raw JSON after a
// form. faultEnd allows the end of the string, or, after an optional full stop, one space or a line break and
// more text; it captures the first word of that text. faultOption refuses a word that looks like a further
// option (retry_after=5, Retry-After=5, a bare retry-after).
var (
	faultEnd    = regexp.MustCompile(`^\.?(?:"|(?: |(?:(?:\\r)?\\n)+)(?:"|((?:\\[^nrt]|[^ "\\])+)))`)
	faultOption = regexp.MustCompile(`(?i)^retry|=`)
)

var errFaultForm = errors.New(faultMarker + " must be one of: " +
	"`" + faultMarker + " status=<429|500|503|529> until=<1|2|3>`, `" +
	faultMarker + " status=<429|503> until=<1|2|3> retry-after=<1-9>`, `" +
	faultMarker + " delay=<1-9>s` or `" +
	faultMarker + " midstream` (a streamed request only)")

type fault struct {
	status     int
	until      int
	retryAfter int
	delay      time.Duration
	midstream  bool
}

// parseFault searches the raw JSON of a chat message, so string content and a
// list of parts both work; the first marker decides.
func parseFault(raw []byte) (f fault, found bool, err error) {
	i := bytes.Index(raw, []byte(faultMarker))
	if i < 0 {
		return fault{}, false, nil
	}
	m := faultForms.FindSubmatch(raw[i:])
	if m == nil {
		return fault{}, true, errFaultForm
	}
	end := faultEnd.FindSubmatch(raw[i+len(m[0]):])
	if end == nil || faultOption.Match(end[1]) {
		return fault{}, true, errFaultForm
	}
	if len(m[5]) > 0 {
		return fault{midstream: true}, true, nil
	}
	if len(m[4]) > 0 {
		secs, _ := strconv.Atoi(string(m[4]))
		return fault{delay: time.Duration(secs) * time.Second}, true, nil
	}
	f.status, _ = strconv.Atoi(string(m[1]))
	f.until, _ = strconv.Atoi(string(m[2]))
	if len(m[3]) > 0 {
		if f.status != http.StatusTooManyRequests && f.status != http.StatusServiceUnavailable {
			return fault{}, true, errFaultForm
		}
		f.retryAfter, _ = strconv.Atoi(string(m[3]))
	}
	return f, true, nil
}

func retryAttempt(r *http.Request) int {
	n, err := strconv.Atoi(r.Header.Get(attemptHeader))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// applyFault applies the marker in the last message, if any, before the
// handler writes a byte. It reports true when it has answered the request or
// the client has gone away, and false when the request should be served
// normally. cut starts the answer and breaks it off; it is nil for a request
// that does not stream, which cannot be broken off that way.
func applyFault(w http.ResponseWriter, r *http.Request, last json.RawMessage, cut func()) bool {
	f, found, err := parseFault(last)
	switch {
	case !found:
		return false
	case err != nil:
		writeError(w, http.StatusBadRequest, err.Error())
		return true
	case f.delay > 0:
		return !sleepCtx(r.Context(), f.delay)
	case f.midstream && cut == nil:
		writeError(w, http.StatusBadRequest, errFaultForm.Error())
		return true
	case f.midstream:
		cut()
		return true
	}
	attempt := retryAttempt(r)
	if attempt >= f.until {
		return false
	}
	errType := "server_error"
	if f.status == http.StatusTooManyRequests {
		errType = "rate_limit_error"
	}
	if f.retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(f.retryAfter))
	}
	writeJSON(w, f.status, map[string]any{
		"error": map[string]any{
			"message": fmt.Sprintf("injected fault: status %d until attempt %d (this is attempt %d)", f.status, f.until, attempt),
			"type":    errType,
		},
	})
	return true
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
