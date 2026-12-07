package gatewayreview

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/orchestration"
)

const fixtureControllerHost = "controller.fixture.invalid"

func TestCrossProtocolThroughFilter(t *testing.T) {
	const ownerSubject = "system:serviceaccount:kagent:review-owner"
	const otherSubject = "system:serviceaccount:kagent:review-other"
	authenticate := func(_ context.Context, bearer, aud string) (orchestration.Identity, error) {
		assert.Equal(t, orchestration.Audience, aud)
		var identity orchestration.Identity
		switch bearer {
		case fixtureOwner:
			identity.User.Username, identity.User.UID = ownerSubject, "a"
		case fixtureOther:
			identity.User.Username, identity.User.UID = otherSubject, "b"
		default:
			return identity, nil
		}
		identity.Authenticated, identity.Audiences = true, []string{aud}
		return identity, nil
	}
	controller := &fixture{t: t, output: mockReply, controller: true}
	filter, err := orchestration.New(orchestration.Config{
		Hostname: "localhost", PublicPort: 18443, Audience: orchestration.Audience,
		Subjects: []string{ownerSubject, otherSubject}, Agents: []string{"review", "sample"},
	}, authenticate, "http://"+fixtureControllerHost, &http.Client{Transport: controller})
	require.NoError(t, err)
	edge := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		assert.Equal(t, fixtureRun, req.Header.Get(runHeader))
		response := httptest.NewRecorder()
		response.Header().Set(edgeHeader, "agentgateway")
		filter.ServeHTTP(response, req)
		return response.Result(), nil
	})
	cfg, err := loadAcceptance(mockMode, fixtureEnv, edge, fixtureRun)
	require.NoError(t, err)
	cfg.interval = 0
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, cfg.verify(ctx))
	controller.mu.Lock()
	defer controller.mu.Unlock()
	assert.Equal(t, 1, controller.submits)
}
