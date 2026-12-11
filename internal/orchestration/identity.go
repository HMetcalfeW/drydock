package orchestration

import (
	"bytes"
	"context"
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
			return Identity{}, errors.New("credential verification unavailable")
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
		return Identity{}, err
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
		return Identity{}, errors.New("TokenReview rejected")
	}
	var reply struct {
		Status Identity `json:"status"`
	}
	data, err := readBounded(resp.Body, 64<<10)
	if err != nil {
		return Identity{}, err
	}
	if err := json.Unmarshal(data, &reply); err != nil {
		return Identity{}, err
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

func (h *filter) authenticate(r *http.Request) (string, int) {
	token := callerToken(r.Header)
	if token == "" {
		return "", http.StatusUnauthorized
	}
	ctx, cancel := context.WithTimeout(r.Context(), reviewTimeout)
	defer cancel()
	identity, err := h.review(ctx, token, Audience)
	if err != nil {
		return "", http.StatusServiceUnavailable
	}
	if !identity.Authenticated || identity.Error != "" || strings.TrimSpace(identity.User.UID) == "" || !slices.Contains(identity.Audiences, Audience) {
		return "", http.StatusUnauthorized
	}
	if !h.subjects[identity.User.Username] {
		return "", http.StatusForbidden
	}
	return token, http.StatusOK
}
