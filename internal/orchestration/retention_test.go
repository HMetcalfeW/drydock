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
