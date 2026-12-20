package orchestration

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const kagentValuesFile = "../../install/values/kagent.yaml"

// sessionRetentionMargin is the room kagent's session must keep beyond a receipt: kagent records that a
// message ID already ran inside the session, so a session that expired first would let a client resend a
// still-valid ID and start the run a second time. The hour covers the clock skew both ends allow.
const sessionRetentionMargin = time.Hour

// sessionIdleTTL returns config.sessions.idleTtl from a kagent values document. A missing key, a zero
// duration (kagent's "never expire", which would not clean anything up) and a malformed value are errors.
func sessionIdleTTL(doc []byte) (time.Duration, error) {
	var values struct {
		Config struct {
			Sessions struct {
				IdleTTL *string `json:"idleTtl"`
			} `json:"sessions"`
		} `json:"config"`
	}
	if err := yaml.Unmarshal(doc, &values); err != nil {
		return 0, fmt.Errorf("parse kagent values: %w", err)
	}
	raw := values.Config.Sessions.IdleTTL
	if raw == nil {
		return 0, errors.New("config.sessions.idleTtl is not set")
	}
	d, err := time.ParseDuration(*raw)
	if err != nil {
		return 0, fmt.Errorf("config.sessions.idleTtl %q: %w", *raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("config.sessions.idleTtl %q must be positive", *raw)
	}
	return d, nil
}

// sessionOutlivesReceipt reports whether a session lifetime keeps the required margin over a receipt.
func sessionOutlivesReceipt(idleTTL time.Duration) bool {
	return idleTTL >= asyncMessageMaxAge+sessionRetentionMargin
}

func TestSessionTTLRetentionParse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		doc     string
		want    time.Duration
		wantErr string
	}{
		{name: "25 hours", doc: "config:\n  sessions:\n    idleTtl: 90000s\n", want: 25 * time.Hour},
		{name: "hours form", doc: "config:\n  sessions:\n    idleTtl: 25h\n", want: 25 * time.Hour},
		{name: "24 hours parses", doc: "config:\n  sessions:\n    idleTtl: 86400s\n", want: 24 * time.Hour},
		{name: "zero is never expire", doc: "config:\n  sessions:\n    idleTtl: 0s\n", wantErr: "must be positive"},
		{name: "negative", doc: "config:\n  sessions:\n    idleTtl: -5s\n", wantErr: "must be positive"},
		{name: "missing key", doc: "config:\n  sessions: {}\n", wantErr: "is not set"},
		{name: "missing sessions", doc: "config:\n  server: {}\n", wantErr: "is not set"},
		{name: "empty document", doc: "", wantErr: "is not set"},
		{name: "not a duration", doc: "config:\n  sessions:\n    idleTtl: soon\n", wantErr: "idleTtl"},
		{name: "no unit", doc: "config:\n  sessions:\n    idleTtl: 90000\n", wantErr: "missing unit"},
		{name: "not yaml", doc: "config: [", wantErr: "parse kagent values"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := sessionIdleTTL([]byte(tc.doc))
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestSessionTTLRetentionMargin(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ttl  time.Duration
		want bool
	}{
		{name: "25 hours", ttl: 25 * time.Hour, want: true},
		{name: "longer", ttl: 7 * 24 * time.Hour, want: true},
		{name: "exactly receipt plus margin", ttl: asyncMessageMaxAge + sessionRetentionMargin, want: true},
		{name: "one second short", ttl: asyncMessageMaxAge + sessionRetentionMargin - time.Second, want: false},
		{name: "equal to the receipt", ttl: asyncMessageMaxAge, want: false},
		{name: "24 hours", ttl: 24 * time.Hour, want: false},
		{name: "one hour", ttl: time.Hour, want: false},
		{name: "zero", ttl: 0, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, sessionOutlivesReceipt(tc.ttl))
		})
	}
}

// TestSessionTTLRetention pins the values file: kagent's session must outlive a receipt by the margin,
// so the receipt lifetime and idleTtl cannot be changed one without the other.
func TestSessionTTLRetention(t *testing.T) {
	t.Parallel()
	doc, err := os.ReadFile(kagentValuesFile)
	require.NoError(t, err)
	ttl, err := sessionIdleTTL(doc)
	require.NoError(t, err)
	assert.True(t, sessionOutlivesReceipt(ttl),
		"config.sessions.idleTtl is %s; it must be at least asyncMessageMaxAge (%s) plus %s",
		ttl, asyncMessageMaxAge, sessionRetentionMargin)
}
