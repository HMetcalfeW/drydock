// Package e2eguard holds the untagged checks test/e2e uses, so that they are tested without a cluster: when a
// kagent Agent is Ready for a change, and the guards around a suite, which refuse to start when an
// AgentgatewayModel could reach a live provider, and verify that the host's kubeconfig is untouched without
// echoing its contents.
package e2eguard

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
)

// Namespace is where drydock's models live.
const Namespace = "drydock-inference"

// MockRoot is the in-cluster mock without a path: where a Bedrock model points under the fixture, and
// the base of the path an OpenRouter model points at.
const MockRoot = "http://mock-llm.drydock-inference.svc.cluster.local:8080"

// ModelSpec is the part of an AgentgatewayModel the guard reads.
type ModelSpec struct {
	Name     string
	Provider string
	BaseURL  string
	// Formats are the spec.custom.formats[].type values of a Custom model; empty for other providers.
	Formats []string
	// CustomFields are the keys of spec.custom other than formats (backendRef, providerOverride and
	// any field a later CRD adds); empty for other providers.
	CustomFields []string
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
				Provider string                     `json:"provider"`
				BaseURL  string                     `json:"baseURL"`
				Custom   map[string]json.RawMessage `json:"custom"`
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
		spec := ModelSpec{Name: it.Metadata.Name, Provider: it.Spec.Provider, BaseURL: it.Spec.BaseURL}
		if err := readCustom(&spec, it.Spec.Custom); err != nil {
			return nil, fmt.Errorf("parse spec.custom of %s: %w", spec.Name, err)
		}
		specs = append(specs, spec)
	}
	return LiveModels(specs), nil
}

// readCustom fills the formats and the other keys of a Custom model's spec.custom. Every key but
// formats is recorded, not interpreted, so a routing field the chart never renders (backendRef) or a
// future one is refused by liveReason rather than ignored.
func readCustom(spec *ModelSpec, custom map[string]json.RawMessage) error {
	for key, raw := range custom {
		if key != "formats" {
			spec.CustomFields = append(spec.CustomFields, key)
			continue
		}
		var formats []struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &formats); err != nil {
			return err
		}
		for _, f := range formats {
			spec.Formats = append(spec.Formats, f.Type)
		}
	}
	sort.Strings(spec.CustomFields)
	return nil
}

// LiveModels returns one description per model that could send a request outside the cluster. Safe is
// an OpenAI model with an in-cluster URL (the mock, or a test's dead backend), a Bedrock or Openrouter
// model pointed at the mock's URL (an Openrouter model with no URL uses the live default and is
// refused), or a Custom model with exactly one format at the mock's URL (Decisions, or Completions at /v1
// alone, the shape of a self-hosted model) and no other spec.custom field, since backendRef or
// providerOverride could route somewhere other than baseURL. Anthropic and any unknown provider are refused.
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
	case "Openrouter":
		if strings.TrimSuffix(s.BaseURL, "/") != MockRoot+"/api/v1" {
			return fmt.Sprintf("provider Openrouter with baseURL %q is not the mock's", s.BaseURL)
		}
	case "Custom":
		if len(s.CustomFields) > 0 {
			return fmt.Sprintf("provider Custom sets spec.custom.%s, which could route somewhere other than its baseURL", strings.Join(s.CustomFields, ", spec.custom."))
		}
		var safe []string
		switch {
		case len(s.Formats) == 1 && s.Formats[0] == "Decisions":
			safe = []string{MockRoot + "/v1", MockRoot + "/api/v1"}
		case len(s.Formats) == 1 && s.Formats[0] == "Completions":
			safe = []string{MockRoot + "/v1"}
		default:
			return fmt.Sprintf("provider Custom with formats %q is not decisions-only or completions-only", s.Formats)
		}
		if !slices.Contains(safe, strings.TrimSuffix(s.BaseURL, "/")) {
			return fmt.Sprintf("provider Custom with baseURL %q is not the mock's", s.BaseURL)
		}
	case "Anthropic":
		return "provider Anthropic calls a live API"
	default:
		return fmt.Sprintf("provider %q is not known to be safe", s.Provider)
	}
	return ""
}

func inCluster(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		return false
	}
	return strings.HasSuffix(u.Hostname(), ".svc.cluster.local")
}
