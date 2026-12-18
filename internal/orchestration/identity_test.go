package orchestration

import (
	"context"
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

func TestAuthenticateReturnsVerifiedIdentity(t *testing.T) {
	t.Run("success returns full identity and clones audiences", func(t *testing.T) {
		backed := []string{Audience, "extra-audience"}
		review := func(_ context.Context, token, _ string) (Identity, error) {
			var id Identity
			id.Authenticated = true
			id.Audiences = backed
			id.User.UID = token + "-uid"
			if token == testTokenA {
				id.User.Username = testSubject
			} else {
				id.User.Username = testOther
			}
			return id, nil
		}
		h, ok := fixtureFilter(t, review, func(http.ResponseWriter, *http.Request) {}).(*filter)
		require.True(t, ok)

		for _, tc := range []struct {
			token   string
			subject string
		}{
			{testTokenA, testSubject},
			{testTokenB, testOther},
		} {
			t.Run(tc.token, func(t *testing.T) {
				backed[0] = Audience
				backed[1] = "extra-audience"
				tok, id, status := h.authenticate(fixtureRequest(http.MethodPost, "/mcp", tc.token, "{}"))
				require.Equal(t, http.StatusOK, status)
				assert.Equal(t, tc.token, tok)
				assert.True(t, id.Authenticated)
				assert.Equal(t, tc.subject, id.User.Username)
				assert.Equal(t, tc.token+"-uid", id.User.UID)
				assert.Equal(t, []string{Audience, "extra-audience"}, id.Audiences)

				// Mutating the reviewer's slice must not affect the returned Identity.
				backed[0] = "mutated"
				assert.Equal(t, []string{Audience, "extra-audience"}, id.Audiences)
			})
		}
	})

	t.Run("failures return zero identity", func(t *testing.T) {
		h, ok := fixtureFilter(t, fixtureReview, func(http.ResponseWriter, *http.Request) {}).(*filter)
		require.True(t, ok)

		for _, tc := range []struct {
			name   string
			token  string
			status int
		}{
			{"missing", "", http.StatusUnauthorized},
			{"expired", "expired", http.StatusUnauthorized},
			{"wrong audience", "wrong-audience", http.StatusUnauthorized},
			{"empty UID", "empty-uid", http.StatusUnauthorized},
			{"review error", "review-error", http.StatusUnauthorized},
			{"unadmitted", "unknown", http.StatusForbidden},
			{"unavailable", "unavailable", http.StatusServiceUnavailable},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tok, id, status := h.authenticate(fixtureRequest(http.MethodPost, "/mcp", tc.token, "{}"))
				assert.Equal(t, tc.status, status)
				assert.Empty(t, tok)
				assert.Equal(t, Identity{}, id)
			})
		}

		for _, tc := range []struct {
			name     string
			username string
			uid      string
		}{
			{"leading and trailing whitespace UID", testSubject, " uid-a "},
			{"trailing newline UID", testSubject, "uid-a\n"},
			{"leading whitespace username", " " + testSubject, "uid-a"},
			{"trailing whitespace username", testSubject + " ", "uid-a"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				review := func(_ context.Context, _, audience string) (Identity, error) {
					var id Identity
					id.Authenticated = true
					id.Audiences = []string{audience}
					id.User.Username = tc.username
					id.User.UID = tc.uid
					return id, nil
				}
				hf, ok := fixtureFilter(t, review, func(http.ResponseWriter, *http.Request) {}).(*filter)
				require.True(t, ok)
				tok, id, status := hf.authenticate(fixtureRequest(http.MethodPost, "/mcp", testTokenA, "{}"))
				assert.Equal(t, http.StatusUnauthorized, status)
				assert.Empty(t, tok)
				assert.Equal(t, Identity{}, id)
			})
		}
	})
}

func TestCallerIdentity(t *testing.T) {
	valid := Identity{
		Authenticated: true,
		Audiences:     []string{Audience},
	}
	valid.User.Username = testSubject
	valid.User.UID = "uid-a"

	t.Run("verified identity clones audiences", func(t *testing.T) {
		ctx := context.WithValue(t.Context(), identityKey{}, valid)
		got, ok := callerIdentity(ctx)
		require.True(t, ok)
		assert.Equal(t, valid, got)

		got.Audiences[0] = "tampered"
		again, ok := callerIdentity(ctx)
		require.True(t, ok)
		assert.Equal(t, []string{Audience}, again.Audiences)
		assert.Equal(t, []string{Audience}, valid.Audiences)
	})

	unauthenticated := valid
	unauthenticated.Authenticated = false
	withError := valid
	withError.Error = "token rejected"
	emptyUsername := valid
	emptyUsername.User.Username = ""
	whitespaceUsername := valid
	whitespaceUsername.User.Username = " \t\n"
	leadingUsername := valid
	leadingUsername.User.Username = " " + testSubject
	trailingUsername := valid
	trailingUsername.User.Username = testSubject + " "
	emptyUID := valid
	emptyUID.User.UID = ""
	whitespaceUID := valid
	whitespaceUID.User.UID = " \t\n"
	paddedUID := valid
	paddedUID.User.UID = " uid-a "
	newlineUID := valid
	newlineUID.User.UID = "uid-a\n"
	wrongAudience := valid
	wrongAudience.Audiences = []string{"other"}
	emptyAudiences := valid
	emptyAudiences.Audiences = nil

	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"missing key", t.Context()},
		{"wrong type", context.WithValue(t.Context(), identityKey{}, "not-an-identity")},
		{"unauthenticated", context.WithValue(t.Context(), identityKey{}, unauthenticated)},
		{"review error", context.WithValue(t.Context(), identityKey{}, withError)},
		{"empty username", context.WithValue(t.Context(), identityKey{}, emptyUsername)},
		{"whitespace username", context.WithValue(t.Context(), identityKey{}, whitespaceUsername)},
		{"leading whitespace username", context.WithValue(t.Context(), identityKey{}, leadingUsername)},
		{"trailing whitespace username", context.WithValue(t.Context(), identityKey{}, trailingUsername)},
		{"empty UID", context.WithValue(t.Context(), identityKey{}, emptyUID)},
		{"whitespace UID", context.WithValue(t.Context(), identityKey{}, whitespaceUID)},
		{"padded UID", context.WithValue(t.Context(), identityKey{}, paddedUID)},
		{"trailing newline UID", context.WithValue(t.Context(), identityKey{}, newlineUID)},
		{"wrong audience", context.WithValue(t.Context(), identityKey{}, wrongAudience)},
		{"empty audiences", context.WithValue(t.Context(), identityKey{}, emptyAudiences)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := callerIdentity(tc.ctx)
			assert.False(t, ok)
			assert.Equal(t, Identity{}, got)
		})
	}
}
