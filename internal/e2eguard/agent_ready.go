package e2eguard

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// AgentState is what says whether a kagent Agent is Ready for what it is made of now.
type AgentState struct {
	Exists                         bool
	Generation, ObservedGeneration int64
	// Desired and Latest are status.desiredRevision and status.latestSuccessfulRevision.
	Desired, Latest string
	Ready           bool
	// NotTrue names the conditions that are not True, for a failure message.
	NotTrue string
	// Inputs is what kagent compiles the revision from: the specs of the Agent, its AgentTemplate, that one's
	// ModelConfig and the Harness, without the names by which one refers to another. kagent keeps those names
	// as provenance, which its Revision.Digest leaves out.
	Inputs string
}

// ReadAgentState reads an Agent from the answer of `kubectl get --ignore-not-found -o json`, which is empty when
// there is none. get gives the same answer for each object the Agent is compiled from, all in its namespace.
func ReadAgentState(agent []byte, get func(resource, name string) ([]byte, error)) (AgentState, error) {
	if len(bytes.TrimSpace(agent)) == 0 {
		return AgentState{}, nil
	}
	var obj struct {
		Metadata struct {
			Generation int64 `json:"generation"`
		} `json:"metadata"`
		Spec   map[string]any `json:"spec"`
		Status struct {
			ObservedGeneration       int64  `json:"observedGeneration"`
			DesiredRevision          string `json:"desiredRevision"`
			LatestSuccessfulRevision string `json:"latestSuccessfulRevision"`
			Conditions               []struct {
				Type    string `json:"type"`
				Status  string `json:"status"`
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"conditions"`
		} `json:"status"`
	}
	if err := json.Unmarshal(agent, &obj); err != nil {
		return AgentState{}, fmt.Errorf("agent: %w", err)
	}
	state := AgentState{
		Exists:     true,
		Generation: obj.Metadata.Generation, ObservedGeneration: obj.Status.ObservedGeneration,
		Desired: obj.Status.DesiredRevision, Latest: obj.Status.LatestSuccessfulRevision,
	}
	var notTrue []string
	for _, c := range obj.Status.Conditions {
		if c.Status != "True" {
			notTrue = append(notTrue, fmt.Sprintf("%s=%s (%s: %s)", c.Type, c.Status, c.Reason, c.Message))
		} else if c.Type == "Ready" {
			state.Ready = true
		}
	}
	state.NotTrue = strings.Join(notTrue, "; ")

	// spec is the spec of one object the Agent names, nil while there is no such object.
	spec := func(resource string, ref any) (map[string]any, error) {
		named, _ := ref.(map[string]any)
		name, _ := named["name"].(string)
		if name == "" {
			return nil, nil
		}
		data, err := get(resource, name)
		if err != nil || len(bytes.TrimSpace(data)) == 0 {
			return nil, err
		}
		var o struct {
			Spec map[string]any `json:"spec"`
		}
		if err := json.Unmarshal(data, &o); err != nil {
			return nil, fmt.Errorf("%s/%s: %w", resource, name, err)
		}
		return o.Spec, nil
	}
	ref, _ := obj.Spec["template"].(map[string]any)
	template, _ := ref["inline"].(map[string]any)
	var err error
	if template == nil {
		if template, err = spec("agenttemplate.api.kagent.dev", ref["ref"]); err != nil {
			return AgentState{}, err
		}
	}
	model, err := spec("modelconfig.api.kagent.dev", template["modelConfig"])
	if err != nil {
		return AgentState{}, err
	}
	harness, err := spec("harness.api.kagent.dev", obj.Spec["harnessRef"])
	if err != nil {
		return AgentState{}, err
	}
	// Grants are applied without a new revision, and a reference by another name to an equal spec gives none.
	for _, key := range []string{"egressPolicyRefs", "template", "harnessRef"} {
		delete(obj.Spec, key)
	}
	delete(template, "modelConfig")
	inputs, err := json.Marshal([]map[string]any{obj.Spec, template, model, harness})
	if err != nil {
		return AgentState{}, fmt.Errorf("agent inputs: %w", err)
	}
	state.Inputs = string(inputs)
	return state, nil
}

// AfterRun is what follows a run of a script that can change what an Agent is made of. A run that failed leaves
// nothing to wait for. readErr is of the read before the run: without that state an old Ready cannot be told
// from a new one. wait waits for the Agent.
func AfterRun(code int, readErr error, wait func() error) error {
	switch {
	case code != 0:
		return nil
	case readErr != nil:
		return fmt.Errorf("the Agent was not read before the run: %w", readErr)
	}
	return wait()
}

// AgentNotReady says why now is not Ready on the revision of what it is made of, or is "". before is the state
// read before the change that led to now, the zero value for an Agent that did not exist.
//
// A Ready from before a change stays on the Agent until the controller has compiled the change, and a change of
// an AgentTemplate or a ModelConfig alone moves no generation of the Agent. So where the inputs differ from
// before's, desiredRevision must differ too. Where they do not, no new revision is coming. A change of a field
// that kagent does not compile would break the first rule and time out: the suite makes none.
func AgentNotReady(before, now AgentState) string {
	var why string
	switch {
	case !now.Exists:
		return "there is no such Agent"
	case now.ObservedGeneration != now.Generation:
		why = fmt.Sprintf("the status is of generation %d and the spec of generation %d", now.ObservedGeneration, now.Generation)
	case now.Desired == "":
		why = "there is no desiredRevision"
	case before.Exists && before.Inputs != now.Inputs && before.Desired == now.Desired:
		why = fmt.Sprintf("what the Agent is made of changed and desiredRevision is still %.12s", now.Desired)
	case now.Latest != now.Desired:
		why = fmt.Sprintf("revision %.12s is not prepared yet, latestSuccessfulRevision is %.12s", now.Desired, now.Latest)
	case !now.Ready:
		why = "Ready is not True"
	default:
		return ""
	}
	if now.NotTrue != "" {
		why += ": " + now.NotTrue
	}
	return why
}
