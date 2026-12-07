package main

import (
	"errors"
	"os"
	"regexp"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

const maxTokenBytes = 16 << 10

var validBearer = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
var validAcceptanceID = regexp.MustCompile(`^drydock-acceptance-[0-9a-f]{32}$`)

func gatewayClient() (*a2aClient, error) {
	rawOrigin := os.Getenv("DRYDOCK_GATEWAY_URL")
	if rawOrigin == "" {
		return nil, errors.New("DRYDOCK_GATEWAY_URL is required")
	}
	origin, ok := prreview.NormalizeGatewayOrigin(rawOrigin)
	if !ok {
		return nil, errors.New("DRYDOCK_GATEWAY_URL must be a bare HTTPS origin")
	}
	token := os.Getenv("DRYDOCK_GATEWAY_TOKEN")
	if token == "" {
		return nil, errors.New("DRYDOCK_GATEWAY_TOKEN is required")
	}
	if len(token) > maxTokenBytes || !validBearer.MatchString(token) {
		return nil, errors.New("DRYDOCK_GATEWAY_TOKEN is not a valid bearer value")
	}
	acceptanceID := os.Getenv("DRYDOCK_GATEWAY_ACCEPTANCE_ID")
	if acceptanceID != "" && !validAcceptanceID.MatchString(acceptanceID) {
		return nil, errors.New("DRYDOCK_GATEWAY_ACCEPTANCE_ID must match drydock-acceptance- followed by 32 lowercase hexadecimal digits")
	}
	client := newA2AClient(origin, token)
	client.acceptanceID = acceptanceID
	return client, nil
}
