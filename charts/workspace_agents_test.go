package charts_test

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	// personasWithWorkspace are the shipped personas whose job is to read a repository, and
	// personasWithoutWorkspace those that read only the message. Every file in personas/ is in one of them.
	personasWithWorkspace    = []string{"build", "docs-check", "finding-check", "general-deep", "general-fast", "security-audit", "security-audit-max"}
	personasWithoutWorkspace = []string{"review", "security-review", "security-verify", "test-gaps", "threat-model", "triage"}
)

// workspaceLists returns the admission policy's template list and the filter's DRYDOCK_WORKSPACE_AGENTS as
// rendered, the latter "" when the variable is not set.
func workspaceLists(t *testing.T, args ...string) (policy, filter string) {
	t.Helper()
	docs := parseDocs(t, renderOK(t, args...))
	policy, ok := at(t, named(t, docs, "ValidatingAdmissionPolicy", perRequestPolicy), "spec", "variables", 0, "expression").(string)
	require.True(t, ok)
	if find(docs, "Deployment", "orchestration-filter") != nil {
		value, ok := envOf(t, docs)["DRYDOCK_WORKSPACE_AGENTS"]
		require.Equal(t, ok, value != "", "the variable is absent, never empty")
		filter = value
	}
	return policy, filter
}

func TestWorkspaceAgentsShippedPersonas(t *testing.T) {
	t.Parallel()
	entries, err := os.ReadDir(personaDir)
	require.NoError(t, err)
	var shipped []string
	for _, e := range entries {
		shipped = append(shipped, strings.TrimSuffix(e.Name(), ".yaml"))
	}
	require.ElementsMatch(t, slices.Concat(personasWithWorkspace, personasWithoutWorkspace), shipped,
		"a new persona says here whether it takes a repository")

	args := append(openrouterArgs(), "-f", fixture("orchestration"))
	for _, name := range shipped {
		args = append(args, personaArgs(name)...)
	}
	args = append(args, buildOn()...)
	all := append([]string{"sample"}, shipped...)
	args = append(args, "-f", valuesFile(t, "orchestration:\n  allowedAgents: ["+strings.Join(all, ", ")+"]\n"))

	const want = `["build","docs-check","finding-check","general-deep","general-fast","sample","security-audit","security-audit-max"]`
	// The policy also lists a template for each level a caller may choose; the filter's list names agents.
	const templates = `["build","docs-check","finding-check","general-deep","general-deep.high","general-deep.max","general-fast","sample",` +
		`"security-audit","security-audit-max","security-audit.high","security-audit.max"]`
	policy, filter := workspaceLists(t, args...)
	assert.Equal(t, templates, policy)
	assert.Equal(t, want, filter)
	_, definitions, ok := agentDefinitions(t, args...)
	require.True(t, ok)
	for _, name := range all {
		assert.Contains(t, definitions, name, "every declared agent keeps its definition")
	}

	for _, name := range personasWithoutWorkspace {
		t.Run(name+" is told to use no tool", func(t *testing.T) {
			t.Parallel()
			_, prompt := loadPersona(t, name)
			assert.Contains(t, strings.Join(strings.Fields(prompt), " "), "Do not use any tool")
		})
	}
}

// ownAgent is an operator's agent zeta, with extra lines under it.
func ownAgent(extra string) string {
	return "agents:\n  zeta:\n    harness: kagent\n" + extra + "    models:\n      - use: claude-haiku-5-5\n" +
		"    prompt:\n      text: hi\n"
}

func TestWorkspaceAgentsLists(t *testing.T) {
	t.Parallel()
	allowed := func(names string) string { return "orchestration:\n  allowedAgents: [" + names + "]\n" }
	for _, tc := range []struct {
		name           string
		values         []string
		policy, filter string
	}{
		{"the defaults", nil, `["sample"]`, `["sample"]`},
		{"an operator's agent with the key", []string{ownAgent("    workspace: true\n"), allowed("zeta, sample")},
			`["sample","zeta"]`, `["sample","zeta"]`},
		{"an operator's agent without the key", []string{ownAgent(""), allowed("zeta, sample")}, `["sample"]`, `["sample"]`},
		{"an operator's agent with the key false", []string{ownAgent("    workspace: false\n"), allowed("zeta, sample")},
			`["sample"]`, `["sample"]`},
		{"a declared agent the list omits reaches the filter too", []string{ownAgent("    workspace: true\n"), allowed("sample")},
			`["sample","zeta"]`, `["sample","zeta"]`},
		{"an allowed name that is not declared", []string{allowed("sample, ghost")}, `["sample"]`, `["sample"]`},
		{"the declared sample takes one though the list omits it", []string{ownAgent(""), allowed("zeta")},
			`["sample"]`, `["sample"]`},
		{"a listed name removed from the declared agents takes none",
			[]string{ownAgent("    workspace: true\n"), allowed("sample, zeta"), "agents:\n  sample: null\n"},
			`["zeta"]`, `["zeta"]`},
		{"no callable agent takes one", []string{ownAgent(""), allowed("zeta, sample"), "agents:\n  sample: null\n"},
			`[]`, ""},
		{"an empty list", []string{"agents:\n  sample:\n    workspace: false\n"}, `[]`, ""},
		{"the key removed with null", []string{"agents:\n  sample:\n    workspace: null\n"}, `[]`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := orchestrationArgs()
			for _, v := range tc.values {
				args = append(args, "-f", valuesFile(t, v))
			}
			policy, filter := workspaceLists(t, args...)
			assert.Equal(t, tc.policy, policy)
			assert.Equal(t, tc.filter, filter)
		})
	}

	t.Run("without orchestration the policy still holds the list", func(t *testing.T) {
		t.Parallel()
		policy, filter := workspaceLists(t, "-f", valuesFile(t, ownAgent("    workspace: true\n")))
		assert.Equal(t, `["sample","zeta"]`, policy)
		assert.Empty(t, filter)
	})
	t.Run("a string that skips the schema takes no repository", func(t *testing.T) {
		t.Parallel()
		policy, filter := workspaceLists(t, append(orchestrationArgs(),
			"--skip-schema-validation", "--set-string", "agents.sample.workspace=true")...)
		assert.Equal(t, `[]`, policy)
		assert.Empty(t, filter)
	})
}

func TestWorkspaceKeyRejections(t *testing.T) {
	t.Parallel()
	model := "    models:\n      - use: claude-haiku-5-5\n"
	agent := func(body string) string { return "agents:\n  zeta:\n    harness: kagent\n" + body }
	for _, tc := range []struct{ name, values, wantErr string }{
		{"a string", ownAgent("    workspace: \"true\"\n"), "/agents/zeta/workspace': got string, want boolean"},
		{"a number", ownAgent("    workspace: 1\n"), "/agents/zeta/workspace': got number, want boolean"},
		{"null", ownAgent("    workspace: null\n"), "/agents/zeta/workspace': got null, want boolean"},
		{"under a model", agent("    models:\n      - use: claude-haiku-5-5\n        workspace: true\n    prompt:\n      text: hi\n"),
			"/agents/zeta/models/0': additional properties 'workspace' not allowed"},
		{"under the prompt", agent(model + "    prompt:\n      text: hi\n      workspace: true\n"),
			"/agents/zeta/prompt': additional properties 'workspace' not allowed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, "-f", valuesFile(t, tc.values))
			assert.NotZero(t, res.exit)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, tc.wantErr)
		})
	}
}

// workspaceTemplates are the rendered AgentTemplates that the per-request policy should list: those of sample,
// of the shipped personas that take a repository and of own, each agent's template and its "<agent>.<level>".
func workspaceTemplates(docs []rendered, own ...string) []string {
	takers := slices.Concat([]string{"sample"}, personasWithWorkspace, own)
	return slices.DeleteFunc(releaseTemplates(docs), func(name string) bool {
		agent, _, _ := strings.Cut(name, ".")
		return !slices.Contains(takers, agent)
	})
}

func TestPersonaWorkspaceKey(t *testing.T) {
	t.Parallel()
	for _, name := range append(slices.Clone(personasWithWorkspace), personasWithoutWorkspace...) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			agent, _ := loadPersona(t, name)
			want := slices.Contains(personasWithWorkspace, name)
			got, _ := agent["workspace"].(bool)
			assert.Equal(t, want, got)
			if !want {
				assert.NotContains(t, agent, "workspace", "a persona that takes none does not set the key")
			}
		})
	}
}
