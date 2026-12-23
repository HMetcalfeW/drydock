package orchestration

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	// Audience matches the pinned controller's ServiceAccount verifier.
	Audience        = "kagent-invocation"
	tokenReviewPath = "/apis/authentication.k8s.io/v1/tokenreviews"
	maxTokenBytes   = 8192
	reviewTimeout   = 5 * time.Second
	// expiryMargin is how long before its exp a token is refused: one request can make several controller
	// calls in turn, and the clocks of two nodes can differ slightly.
	expiryMargin = 10 * time.Second
)

// Identity contains the verified Kubernetes TokenReview status fields used by the filter.
type Identity struct {
	Authenticated bool     `json:"authenticated"`
	Audiences     []string `json:"audiences"`
	Error         string   `json:"error"`
	User          struct {
		Username string `json:"username"`
		UID      string `json:"uid"`
	} `json:"user"`
}

// ReviewFunc verifies the caller token for the requested audience.
type ReviewFunc func(context.Context, string, string) (Identity, error)

// TokenReviewer creates TokenReviews using the filter's separately mounted credential.
func TokenReviewer(client *http.Client, origin string, credential func() (string, error)) ReviewFunc {
	client = directClient(client)
	return func(ctx context.Context, token, audience string) (Identity, error) {
		identity, err := reviewToken(ctx, client, origin, credential, token, audience)
		if err != nil {
			// The API can echo submitted credential material in either its response or error.
			class, status := causeOf(err)
			return Identity{}, &callError{errors.New("credential verification unavailable"), class, status}
		}
		return identity, nil
	}
}

func reviewToken(ctx context.Context, client *http.Client, origin string, credential func() (string, error), token, audience string) (Identity, error) {
	var request struct {
		Version string `json:"apiVersion"`
		Kind    string `json:"kind"`
		Spec    struct {
			Token     string   `json:"token"`
			Audiences []string `json:"audiences"`
		} `json:"spec"`
	}
	request.Version, request.Kind = "authentication.k8s.io/v1", "TokenReview"
	request.Spec.Token, request.Spec.Audiences = token, []string{audience}
	body, err := json.Marshal(request)
	if err != nil {
		return Identity{}, err
	}
	reviewer, err := credential()
	if err != nil {
		return Identity{}, &callError{err, classCredential, 0}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+tokenReviewPath, bytes.NewReader(body))
	if err != nil {
		return Identity{}, err
	}
	req.Header.Set("Authorization", "Bearer "+reviewer)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return Identity{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return Identity{}, &callError{errors.New("TokenReview rejected"), classStatus, resp.StatusCode}
	}
	var reply struct {
		Status Identity `json:"status"`
	}
	data, err := readBounded(resp.Body, 64<<10)
	if err != nil {
		return Identity{}, err
	}
	if err := json.Unmarshal(data, &reply); err != nil {
		return Identity{}, &callError{err, classDecode, resp.StatusCode}
	}
	return reply.Status, nil
}

func callerToken(header http.Header) string {
	values := header.Values("Authorization")
	if len(values) != 1 {
		return ""
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(token) > maxTokenBytes {
		return ""
	}
	if strings.ContainsFunc(token, func(c rune) bool {
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		digit := c >= '0' && c <= '9'
		return !letter && !digit && !strings.ContainsRune("-._~+/=", c)
	}) {
		return ""
	}
	return token
}

// tokenExpired reports whether the token's own exp claim is not later than now plus expiryMargin. It
// verifies nothing: call it only on a token that has already been verified. A token that is not a JWT, or
// has no exp, is not reported expired; an exp that is not a number is.
func tokenExpired(token string, now time.Time) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]json.RawMessage
	if err != nil || json.Unmarshal(payload, &claims) != nil {
		return false
	}
	raw, found := claims["exp"]
	if !found {
		return false
	}
	var exp *float64
	return json.Unmarshal(raw, &exp) != nil || exp == nil || *exp <= float64(now.Add(expiryMargin).UnixNano())/1e9
}

type identityKey struct{}

func validIdentity(id Identity) bool {
	return id.Authenticated && id.Error == "" &&
		id.User.Username != "" && strings.TrimSpace(id.User.Username) == id.User.Username &&
		id.User.UID != "" && strings.TrimSpace(id.User.UID) == id.User.UID &&
		slices.Contains(id.Audiences, Audience)
}

func callerIdentity(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(identityKey{}).(Identity)
	if !ok || !validIdentity(id) {
		return Identity{}, false
	}
	id.Audiences = slices.Clone(id.Audiences)
	return id, true
}

func (h *filter) authenticate(r *http.Request) (string, Identity, int) {
	token := callerToken(r.Header)
	if token == "" {
		return "", Identity{}, http.StatusUnauthorized
	}
	ctx, cancel := context.WithTimeout(r.Context(), reviewTimeout)
	defer cancel()
	identity, err := h.review(ctx, token, Audience)
	if err != nil {
		h.logCallError(ctx, "authenticate", "token_review", err)
		return "", Identity{}, http.StatusServiceUnavailable
	}
	// TokenReview accepts a token for 60 s past its exp and the controller does not, so the caller must be
	// told here to renew.
	if !validIdentity(identity) || tokenExpired(token, h.currentTime()) {
		return "", Identity{}, http.StatusUnauthorized
	}
	if !h.subjects[identity.User.Username] {
		return "", Identity{}, http.StatusForbidden
	}
	identity.Audiences = slices.Clone(identity.Audiences)
	return token, identity, http.StatusOK
}
