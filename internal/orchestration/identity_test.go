package orchestration

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTokenReview(t *testing.T) {
	var serviceCredential atomic.Value
	serviceCredential.Store("fixture-reviewer-a")
	api := recordingClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, tokenReviewPath, r.URL.Path)
		assert.Equal(t, "https", r.URL.Scheme)
		assert.Equal(t, "Bearer "+serviceCredential.Load().(string), r.Header.Get("Authorization"))
		var input struct {
			Kind    string `json:"kind"`
			Version string `json:"apiVersion"`
			Spec    struct {
				Token     string   `json:"token"`
				Audiences []string `json:"audiences"`
			} `json:"spec"`
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&input)) {
			return
		}
		assert.Equal(t, "TokenReview", input.Kind)
		assert.Equal(t, "authentication.k8s.io/v1", input.Version)
		assert.Equal(t, []string{Audience}, input.Spec.Audiences)
		assert.Equal(t, testTokenA, input.Spec.Token)
		response, err := fixtureReview(r.Context(), input.Spec.Token, input.Spec.Audiences[0])
		assert.NoError(t, err)
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, map[string]any{"status": response})
	}))
	review := TokenReviewer(api, "https://api.fixture.test", func() (string, error) { return serviceCredential.Load().(string), nil })
	for _, credential := range []string{"fixture-reviewer-a", "fixture-reviewer-b"} {
		serviceCredential.Store(credential)
		id, err := review(t.Context(), testTokenA, Audience)
		require.NoError(t, err)
		assert.True(t, id.Authenticated)
		assert.Equal(t, testSubject, id.User.Username)
		assert.Equal(t, testTokenA+"-uid", id.User.UID)
	}
}

func TestTokenReviewFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"unavailable", http.StatusServiceUnavailable, testTokenA},
		{"no redirect", http.StatusTemporaryRedirect, testTokenA},
		{"malformed", http.StatusCreated, "malformed response " + testTokenA},
		{"oversize", http.StatusCreated, strings.Repeat("x", (64<<10)+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := recordingClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !assert.Equal(t, tokenReviewPath, r.URL.Path) {
					return
				}
				w.Header().Set("Location", "/untrusted-destination")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			review := TokenReviewer(api, "https://api.fixture.test", func() (string, error) { return "fixture-reviewer", nil })
			identity, err := review(t.Context(), testTokenA, Audience)
			require.EqualError(t, err, "credential verification unavailable")
			assert.False(t, identity.Authenticated)
		})
	}
	review := TokenReviewer(&http.Client{}, "https://unused.example.test", func() (string, error) {
		return "", errors.New("fixture credential unavailable")
	})
	_, err := review(t.Context(), testTokenA, Audience)
	require.EqualError(t, err, "credential verification unavailable")
}
