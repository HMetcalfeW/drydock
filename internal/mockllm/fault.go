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

// The trailing \b rejects a longer number or unit (until=10, delay=10s,
// delay=1m), so a typo is a 400 and not a silent partial match.
var faultForms = regexp.MustCompile(
	`^` + faultMarker + ` (?:status=(429|500|503|529) until=([123])|delay=([1-9])s)\b`)

var errFaultForm = errors.New(faultMarker + " must be one of: " +
	"`" + faultMarker + " status=<429|500|503|529> until=<1|2|3>` or `" +
	faultMarker + " delay=<1-9>s`")

type fault struct {
	status int
	until  int
	delay  time.Duration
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
	if len(m[3]) > 0 {
		secs, _ := strconv.Atoi(string(m[3]))
		return fault{delay: time.Duration(secs) * time.Second}, true, nil
	}
	f.status, _ = strconv.Atoi(string(m[1]))
	f.until, _ = strconv.Atoi(string(m[2]))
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
// normally.
func applyFault(w http.ResponseWriter, r *http.Request, last json.RawMessage) bool {
	f, found, err := parseFault(last)
	switch {
	case !found:
		return false
	case err != nil:
		writeError(w, http.StatusBadRequest, err.Error())
		return true
	case f.delay > 0:
		return !sleepCtx(r.Context(), f.delay)
	}
	attempt := retryAttempt(r)
	if attempt >= f.until {
		return false
	}
	errType := "server_error"
	if f.status == http.StatusTooManyRequests {
		errType = "rate_limit_error"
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
