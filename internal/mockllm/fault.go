package mockllm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"time"
)

const (
	faultMarker   = "DRYDOCK-MOCK-FAULT"
	attemptHeader = "X-Retry-Attempt"
	// statusOverloaded is Anthropic's 529, for which net/http has no name.
	statusOverloaded = 529
)

var faultForms = regexp.MustCompile(`^` + faultMarker +
	` (?:status=(429|500|503|529) until=([123])(?: retry-after=([1-9]))?|delay=([1-9])s|(midstream)(?: status=(429|500|503|529))?)`)

// faultEnd and faultOption make a typo a 400 and not a silent partial match. They read the raw JSON after a
// form. faultEnd allows the end of the string, or, after an optional full stop, one space or a line break and
// more text; it captures the first word of that text. faultOption refuses a word that looks like a further
// option (retry_after=5, Retry-After=5, a bare retry-after).
var (
	faultEnd    = regexp.MustCompile(`^\.?(?:"|(?: |(?:(?:\\r)?\\n)+)(?:"|((?:\\[^nrt]|[^ "\\])+)))`)
	faultOption = regexp.MustCompile(`(?i)^retry|=`)
)

var (
	errFaultForm = errors.New(faultMarker + " must be one of: " +
		"`" + faultMarker + " status=<429|500|503|529> until=<1|2|3>`, `" +
		faultMarker + " status=<429|503> until=<1|2|3> retry-after=<1-9>`, `" +
		faultMarker + " delay=<1-9>s`, `" +
		faultMarker + " midstream` (a streamed request only) or `" +
		faultMarker + " midstream status=<429|500|503|529>` (a streamed request to /v1/messages or a Bedrock route only)")
	errFaultStatus = errors.New(faultMarker + ": this route's API documents no such error for that status")
)

// faultRoute is how one route fails, in its own API's shapes. A status with no error type is one its API does not
// document, and a marker that asks for it is refused.
type faultRoute struct {
	answerTypes map[int]string
	streamTypes map[int]string
	refuse      func(message string)
	fail        func(status int, errType, message string)
	// breakOff starts the answer and then sends errType as the stream's own error, or with no errType drops the
	// connection. It is nil for a request that does not stream, which cannot be broken off that way.
	breakOff func(errType, message string)
}

// supports refuses a well-formed marker that this route cannot apply.
func (route faultRoute) supports(f fault) error {
	switch {
	case f.midstream && (route.breakOff == nil || f.status > 0 && route.streamTypes == nil):
		return errFaultForm
	case f.midstream && f.status > 0 && route.streamTypes[f.status] == "",
		!f.midstream && f.status > 0 && route.answerTypes[f.status] == "":
		return errFaultStatus
	}
	return nil
}

type fault struct {
	// status with midstream is the error inside the stream, and otherwise the answer's own.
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
		f.midstream = true
		f.status, _ = strconv.Atoi(string(m[6])) // 0 when the marker names none
		return f, true, nil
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

// markerMessage returns the message in which the fault and structured-invalid markers are read: the last one that
// is not a system message (Claude Code writes those after the user's), from a user only, because a tool message
// holds what the agent's tools read, a repository's files included. In a script a marker is data.
func (r *chatRequest) markerMessage(turn *scriptTurn) json.RawMessage {
	if turn != nil {
		return nil
	}
	for _, message := range slices.Backward(r.Messages) {
		switch readMessage(message).Role {
		case roleSystem:
		case roleUser:
			return message
		default:
			return nil
		}
	}
	return nil
}

// applyFault applies the marker in message, if any, before the handler
// writes a byte. It reports true when it has answered the request or the
// client has gone away, and false when the request should be served normally.
func applyFault(w http.ResponseWriter, r *http.Request, message json.RawMessage, route faultRoute) bool {
	f, found, err := parseFault(message)
	if !found {
		return false
	}
	if err == nil {
		err = route.supports(f)
	}
	switch {
	case err != nil:
		route.refuse(err.Error())
		return true
	case f.delay > 0:
		return !sleepCtx(r.Context(), f.delay)
	case f.midstream:
		route.breakOff(route.streamTypes[f.status], fmt.Sprintf("injected fault: status %d in the stream", f.status))
		return true
	}
	attempt := retryAttempt(r)
	if attempt >= f.until {
		return false
	}
	if f.retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(f.retryAfter))
	}
	route.fail(f.status, route.answerTypes[f.status],
		fmt.Sprintf("injected fault: status %d until attempt %d (this is attempt %d)", f.status, f.until, attempt))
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
