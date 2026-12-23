package e2eguard_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/e2eguard"
)

func TestAgentNotReady(t *testing.T) {
	t.Parallel()
	// at is an Agent that is Ready on revision "a1" of inputs "a".
	at := func(change func(*e2eguard.AgentState)) e2eguard.AgentState {
		s := e2eguard.AgentState{Exists: true, Generation: 2, ObservedGeneration: 2, Desired: "a1", Latest: "a1", Ready: true, Inputs: "a"}
		if change != nil {
			change(&s)
		}
		return s
	}
	next := func(s *e2eguard.AgentState) { s.Inputs, s.Desired, s.Latest = "b", "b1", "b1" }
	var none e2eguard.AgentState
	for _, tc := range []struct {
		name        string
		before, now e2eguard.AgentState
		want        string
	}{
		{"a first install", none, at(nil), ""},
		{"nothing changed", at(nil), at(nil), ""},
		{"Ready on the new revision", at(nil), at(next), ""},
		{"back on an earlier revision", at(next), at(nil), ""},
		{"recreated with the same inputs", at(nil), at(func(s *e2eguard.AgentState) { s.Desired, s.Latest = "a2", "a2" }), ""},
		{"no Agent", none, none, "no such Agent"},
		{"removed", at(nil), none, "no such Agent"},
		{"the old Ready after a change", at(nil), at(func(s *e2eguard.AgentState) { s.Inputs = "b" }), "desiredRevision is still a1"},
		{"the new revision is not prepared", at(nil), at(func(s *e2eguard.AgentState) { next(s); s.Latest = "a1" }), "revision b1 is not prepared yet"},
		{"a first install that is not prepared", none, at(func(s *e2eguard.AgentState) { s.Latest = "" }), "not prepared yet"},
		{"an old status", none, at(func(s *e2eguard.AgentState) { s.ObservedGeneration = 1 }), "the status is of generation 1"},
		{"no revision", none, at(func(s *e2eguard.AgentState) {
			s.Desired, s.Latest, s.NotTrue = "", "", "Compatible=False (UnsupportedConfiguration: no)"
		}), "no desiredRevision: Compatible=False (UnsupportedConfiguration: no)"},
		{"not Ready", at(nil), at(func(s *e2eguard.AgentState) { s.Ready = false }), "Ready is not True"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := e2eguard.AgentNotReady(tc.before, tc.now)
			if tc.want == "" {
				assert.Empty(t, got)
				return
			}
			assert.Contains(t, got, tc.want)
		})
	}
}

func TestAfterRun(t *testing.T) {
	t.Parallel()
	unread, unready := errors.New("unread"), errors.New("unready")
	for _, tc := range []struct {
		name          string
		code          int
		readErr, wait error
		waits         bool
		want          error
	}{
		{name: "a run that succeeded", waits: true},
		{name: "a run that succeeded and an Agent that is not Ready", wait: unready, waits: true, want: unready},
		{name: "a run that failed", code: 2, wait: unready},
		{name: "a run that failed and an Agent that was not read", code: 1, readErr: unread},
		{name: "an Agent that was not read", readErr: unread, want: unread},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			waited := false
			err := e2eguard.AfterRun(tc.code, tc.readErr, func() error {
				waited = true
				return tc.wait
			})
			assert.Equal(t, tc.waits, waited)
			if tc.want == nil {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, tc.want)
		})
	}
}

func TestReadAgentState(t *testing.T) {
	t.Parallel()
	const agent = `{"metadata":{"generation":3},"spec":{"template":{"ref":{"name":"sample"}},"harnessRef":{"name":"kagent-default"}},
		"status":{"observedGeneration":3,"desiredRevision":"d","latestSuccessfulRevision":"l","conditions":[
		{"type":"Accepted","status":"True"},{"type":"Ready","status":"True"}]}}`
	objects := func() map[string]string {
		return map[string]string{
			"modelconfig.api.kagent.dev/same":           `{"spec":{"model":"m"}}`,
			"agenttemplate.api.kagent.dev/same":         `{"spec":{"modelConfig":{"name":"same"},"systemPrompt":"p"}}`,
			"harness.api.kagent.dev/same":               `{"spec":{"kagent":{}}}`,
			"agenttemplate.api.kagent.dev/sample":       `{"spec":{"modelConfig":{"name":"m"},"systemPrompt":"p"}}`,
			"modelconfig.api.kagent.dev/m":              `{"spec":{"model":"m"},"status":{"x":1}}`,
			"harness.api.kagent.dev/kagent-default":     `{"spec":{"kagent":{}}}`,
			"modelconfig.api.kagent.dev/unrelated":      `{"spec":{"model":"u"}}`,
			"agenttemplate.api.kagent.dev/sample.other": `{"spec":{}}`,
		}
	}
	read := func(t *testing.T, agent string, objects map[string]string) e2eguard.AgentState {
		t.Helper()
		state, err := e2eguard.ReadAgentState([]byte(agent), func(resource, name string) ([]byte, error) {
			return []byte(objects[resource+"/"+name]), nil
		})
		require.NoError(t, err)
		return state
	}
	base := read(t, agent, objects())
	want := base
	want.Inputs = ""
	assert.Equal(t, e2eguard.AgentState{Exists: true, Generation: 3, ObservedGeneration: 3, Desired: "d", Latest: "l", Ready: true}, want)

	for _, tc := range []struct {
		name, object, value string
		changes             bool
	}{
		{"the template", "agenttemplate.api.kagent.dev/sample", `{"spec":{"modelConfig":{"name":"m"},"systemPrompt":"q"}}`, true},
		{"the model config", "modelconfig.api.kagent.dev/m", `{"spec":{"model":"n"}}`, true},
		{"the harness", "harness.api.kagent.dev/kagent-default", `{"spec":{"claude":{}}}`, true},
		{"a model config that is gone", "modelconfig.api.kagent.dev/m", "", true},
		{"a status alone", "modelconfig.api.kagent.dev/m", `{"spec":{"model":"m"},"status":{"x":2}}`, false},
		{"another model config", "modelconfig.api.kagent.dev/unrelated", `{"spec":{"model":"v"}}`, false},
		{"another template", "agenttemplate.api.kagent.dev/sample.other", `{"spec":{"systemPrompt":"q"}}`, false},
		{"another model config of the same spec", "agenttemplate.api.kagent.dev/sample", `{"spec":{"modelConfig":{"name":"same"},"systemPrompt":"p"}}`, false},
		{"another model config of another spec", "agenttemplate.api.kagent.dev/sample", `{"spec":{"modelConfig":{"name":"unrelated"},"systemPrompt":"p"}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := objects()
			o[tc.object] = tc.value
			assert.Equal(t, tc.changes, base.Inputs != read(t, agent, o).Inputs)
		})
	}

	t.Run("other names for equal specs", func(t *testing.T) {
		t.Parallel()
		renamed := strings.NewReplacer(`"name":"sample"`, `"name":"same"`, `"name":"kagent-default"`, `"name":"same"`).Replace(agent)
		require.NotEqual(t, agent, renamed)
		assert.Equal(t, base.Inputs, read(t, renamed, objects()).Inputs)
	})
	t.Run("an inline template", func(t *testing.T) {
		t.Parallel()
		inline := func(model string) string {
			return `{"spec":{"template":{"inline":{"modelConfig":{"name":"` + model + `"}}}}}`
		}
		assert.NotEqual(t, read(t, inline("m"), objects()).Inputs, read(t, inline("unrelated"), objects()).Inputs)
	})
	t.Run("grants alone change no input", func(t *testing.T) {
		t.Parallel()
		const bare = `{"spec":{"harnessRef":{"name":"kagent-default"}}}`
		const granted = `{"spec":{"harnessRef":{"name":"kagent-default"},"egressPolicyRefs":[{"name":"e"}]}}`
		assert.Equal(t, read(t, bare, objects()).Inputs, read(t, granted, objects()).Inputs)
	})
	t.Run("conditions that are not True", func(t *testing.T) {
		t.Parallel()
		got := read(t, `{"status":{"conditions":[{"type":"Ready","status":"False","reason":"R","message":"m"}]}}`, nil)
		assert.False(t, got.Ready)
		assert.Equal(t, "Ready=False (R: m)", got.NotTrue)
	})
	t.Run("no Agent", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, e2eguard.AgentState{}, read(t, " \n", nil))
	})

	broken := errors.New("broken")
	for _, tc := range []struct {
		name, agent, fails, garbled string
	}{
		{name: "an Agent that does not read", agent: "{"},
		{name: "a template that cannot be read", agent: agent, fails: "agenttemplate.api.kagent.dev"},
		{name: "a model config that cannot be read", agent: agent, fails: "modelconfig.api.kagent.dev"},
		{name: "a harness that cannot be read", agent: agent, fails: "harness.api.kagent.dev"},
		{name: "a harness that does not read", agent: agent, garbled: "harness.api.kagent.dev"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := e2eguard.ReadAgentState([]byte(tc.agent), func(resource, name string) ([]byte, error) {
				switch resource {
				case tc.fails:
					return nil, broken
				case tc.garbled:
					return []byte("{"), nil
				}
				return []byte(objects()[resource+"/"+name]), nil
			})
			require.Error(t, err)
			if tc.fails != "" {
				assert.ErrorIs(t, err, broken)
			}
		})
	}
}
