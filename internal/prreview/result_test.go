package prreview

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testSnapshot() Snapshot {
	return Snapshot{
		Base:  strings.Repeat("a", 40),
		Head:  strings.Repeat("b", 40),
		Paths: map[string]int{"source.go": 8, "empty": 0},
	}
}

func TestValidateResult(t *testing.T) {
	t.Parallel()
	snapshot := testSnapshot()
	valid := Finding{Severity: "high", Path: "source.go", Line: 8, Reasoning: "The error is discarded."}
	for _, findings := range [][]Finding{{valid}, {}} {
		want := Result{Base: snapshot.Base, Head: snapshot.Head, Findings: findings}
		raw, err := json.Marshal(want)
		require.NoError(t, err)
		result, err := snapshot.Validate(raw)
		require.NoError(t, err)
		assert.Equal(t, want, result)
	}
}

func TestValidateRejectsMalformedAndUnanchoredResults(t *testing.T) {
	t.Parallel()
	s := testSnapshot()
	wrap := func(findings string) string {
		return "{\"base\":\"" + s.Base + "\",\"head\":\"" + s.Head + "\",\"findings\":" + findings + "}"
	}
	finding := func(severity, name, line, reason string) string {
		return "{\"severity\":" + strconv.Quote(severity) + ",\"path\":" + strconv.Quote(name) +
			",\"line\":" + line + ",\"reasoning\":" + strconv.Quote(reason) + "}"
	}
	valid := finding("medium", "source.go", "1", "The earlier error is hidden.")
	for _, tt := range []struct {
		name  string
		raw   string
		match string
	}{
		{name: "unstructured marker", raw: "DRYDOCK-MOCK-OK model=placeholder", match: "expected one JSON object"},
		{name: "markdown", raw: "\x60\x60\x60" + wrap("[]") + "\x60\x60\x60", match: "expected one JSON object"},
		{name: "trailing", raw: wrap("[]") + " {}", match: "unexpected data"},
		{name: "unknown", raw: strings.Replace(wrap("[]"), "\"base\"", "\"extra\"", 1), match: "unexpected JSON field"},
		{name: "case", raw: strings.Replace(wrap("[]"), "\"base\"", "\"Base\"", 1), match: "unexpected JSON field"},
		{name: "duplicate", raw: "{\"base\":\"another\"," + wrap("[]")[1:], match: "duplicate JSON field"},
		{name: "wrong revisions", raw: strings.Replace(wrap("[]"), s.Base, strings.Repeat("c", 40), 1), match: "do not match"},
		{name: "missing findings", raw: "{\"base\":\"" + s.Base + "\",\"head\":\"" + s.Head + "\"}", match: "missing required"},
		{name: "null findings", raw: wrap("null"), match: "must be an array"},
		{name: "missing finding fields", raw: wrap("[{}]"), match: "missing required"},
		{name: "null finding", raw: wrap("[null]"), match: "expected one JSON object"},
		{name: "extra finding field", raw: wrap("[{\"explanation\":\"ignored\"," + valid[1:] + "]"), match: "unexpected JSON field"},
		{name: "duplicate finding field", raw: wrap("[{\"severity\":\"critical\"," + valid[1:] + "]"), match: "duplicate JSON field"},
		{name: "invalid severity", raw: wrap("[" + finding("critical", "source.go", "1", "reason") + "]"), match: "severity must"},
		{name: "unselected path", raw: wrap("[" + finding("medium", "other.go", "1", "reason") + "]"), match: "selected path"},
		{name: "empty file", raw: wrap("[" + finding("medium", "empty", "1", "reason") + "]"), match: "valid HEAD line"},
		{name: "line too large", raw: wrap("[" + finding("medium", "source.go", "9", "reason") + "]"), match: "valid HEAD line"},
		{name: "line too small", raw: wrap("[" + finding("medium", "source.go", "0", "reason") + "]"), match: "valid HEAD line"},
		{name: "noninteger", raw: wrap("[" + finding("medium", "source.go", "1.5", "reason") + "]"), match: "invalid types"},
		{name: "missing reasoning", raw: wrap("[" + finding("medium", "source.go", "1", " \n") + "]"), match: "nonempty bounded"},
		{name: "too much reasoning", raw: wrap("[" + finding("medium", "source.go", "1", strings.Repeat("a", maxReasonBytes+1)) + "]"), match: "nonempty bounded"},
		{name: "too many findings", raw: wrap("[" + strings.Repeat(valid+",", maxFindings) + valid + "]"), match: "exceeds 50 findings"},
		{name: "oversized", raw: strings.Repeat(" ", maxResultBytes+1), match: "exceeds"},
		{name: "invalid UTF-8", raw: wrap("\xff"), match: "UTF-8 JSON"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := s.Validate([]byte(tt.raw))
			assert.ErrorContains(t, err, tt.match)
		})
	}
}
