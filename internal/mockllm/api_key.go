package mockllm

import (
	"maps"
	"net/http"
	"regexp"
)

// The api_key_headers section of /stats counts, for each requested model, the x-api-key headers of the accepted
// model calls, by class and never by value. An agent's harness can send its identity token in that header, so a
// count of tokens shows that a gateway passed one on to the model provider. Nothing of a value is kept, logged
// or returned: not a prefix of it and not its length.

const (
	apiKeyHeader = "X-Api-Key" //nolint:gosec // the name of a header, not a credential
	// apiKeyPlaceholder is what a sandbox holds in place of a credential that is injected outside it.
	apiKeyPlaceholder = "kagent-credential-injected" //nolint:gosec // a public placeholder, not a credential
)

// signedToken is the shape of one: three base64url parts joined by dots, the first starting with eyJ.
var signedToken = regexp.MustCompile(`^eyJ[A-Za-z0-9_-]*\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$`)

// APIKeyCounts counts x-api-key header values by class.
type APIKeyCounts struct {
	Token       int `json:"token"`
	Placeholder int `json:"placeholder"`
	Other       int `json:"other"`
}

func (a *APIKeyCounts) add(value string) {
	switch {
	case value == apiKeyPlaceholder:
		a.Placeholder++
	case signedToken.MatchString(value):
		a.Token++
	default:
		a.Other++
	}
}

// apiKeyCounters is bounded like the model maps: overflow collects the names past the bound.
type apiKeyCounters struct {
	models   map[string]APIKeyCounts
	overflow APIKeyCounts
}

// recordAPIKeys counts each x-api-key header of one model call. A call with none is not counted.
func (c *counters) recordAPIKeys(model string, h http.Header) {
	values := h.Values(apiKeyHeader)
	if len(values) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	counts, known := c.apiKeys.models[model]
	overflow := model == "" || len(model) > maxModelNameLen || (!known && len(c.apiKeys.models) >= maxTrackedModels)
	if overflow {
		counts = c.apiKeys.overflow
	}
	for _, value := range values {
		counts.add(value)
	}
	if overflow {
		c.apiKeys.overflow = counts
		return
	}
	c.apiKeys.models[model] = counts
}

// snapshot is never nil, so the section is always in the document. The caller holds the counters' lock.
func (a *apiKeyCounters) snapshot() map[string]APIKeyCounts {
	out := maps.Clone(a.models)
	if a.overflow != (APIKeyCounts{}) {
		counts := out[otherModelBucket]
		counts.Token += a.overflow.Token
		counts.Placeholder += a.overflow.Placeholder
		counts.Other += a.overflow.Other
		out[otherModelBucket] = counts
	}
	return out
}
