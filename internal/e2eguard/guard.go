// Package e2eguard decides whether a cluster's AgentgatewayModels could reach a live provider. The
// end-to-end suite (test/e2e, build tag e2e) refuses to start when one could; the decision is here,
// untagged, so make test covers it without a cluster.
package e2eguard

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Namespace is where drydock's models live.
const Namespace = "drydock-inference"

// MockRoot is the in-cluster mock without a path: where a Bedrock model points under the fixture.
const MockRoot = "http://mock-llm.drydock-inference.svc.cluster.local:8080"

// ModelSpec is the part of an AgentgatewayModel the guard reads.
type ModelSpec struct {
	Name     string
	Provider string
	BaseURL  string
}

// LiveModelsIn parses `kubectl get agentgatewaymodel -o json` and describes every model that is not
// safe to call from a test. It is an error to find no models at all, since nothing was checked.
func LiveModelsIn(data []byte) ([]string, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Provider string `json:"provider"`
				BaseURL  string `json:"baseURL"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("parse the model list: %w", err)
	}
	if len(list.Items) == 0 {
		return nil, errors.New("no AgentgatewayModel in " + Namespace)
	}
	specs := make([]ModelSpec, 0, len(list.Items))
	for _, it := range list.Items {
		specs = append(specs, ModelSpec{it.Metadata.Name, it.Spec.Provider, it.Spec.BaseURL})
	}
	return LiveModels(specs), nil
}

// LiveModels returns one description per model that could send a request outside the cluster. Safe
// is: OpenAI-shaped with an in-cluster URL (the mock, or a test's dead backend), or Bedrock with the
// mock's own URL. Anthropic, and anything unrecognised, is refused.
func LiveModels(specs []ModelSpec) []string {
	var live []string
	for _, s := range specs {
		if reason := liveReason(s); reason != "" {
			live = append(live, s.Name+": "+reason)
		}
	}
	return live
}

func liveReason(s ModelSpec) string {
	switch s.Provider {
	case "OpenAI":
		if !inCluster(s.BaseURL) {
			return fmt.Sprintf("provider OpenAI with baseURL %q is not in-cluster", s.BaseURL)
		}
	case "Bedrock":
		if strings.TrimSuffix(s.BaseURL, "/") != MockRoot {
			return fmt.Sprintf("provider Bedrock with baseURL %q is not the mock's", s.BaseURL)
		}
	case "Anthropic":
		return "provider Anthropic calls a live API"
	default:
		return fmt.Sprintf("provider %q is not known to be safe", s.Provider)
	}
	return ""
}

// inCluster reports whether raw is an http URL whose host is a cluster Service name.
func inCluster(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		return false
	}
	return strings.HasSuffix(u.Hostname(), ".svc.cluster.local")
}
