package charts_test

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// callableValues turns orchestration on with no allowedAgents, so the declared agents decide the list.
const callableValues = `orchestration:
  enabled: true
  hostname: orchestration.test
  tlsSecretRef: orchestration-tls
  filterImage: drydock/orchestration-filter:dev
  allowedSubjects: [system:serviceaccount:kagent:reviewer-a]
`

const noSample = "agents:\n  sample: null\n"

const tooManyOrNone = "agents and orchestration.allowedAgents must together name 1 to 31 agents"

func noListArgs(t *testing.T, more ...string) []string {
	t.Helper()
	return append([]string{"-f", valuesFile(t, callableValues)}, more...)
}

func listOf(names ...string) string {
	return "orchestration:\n  allowedAgents: [" + strings.Join(names, ", ") + "]\n"
}

// declaredAgents is a values file that declares agent-00 to agent-<count-1>.
func declaredAgents(count int) string {
	var b strings.Builder
	b.WriteString("agents:\n")
	for i := range count {
		fmt.Fprintf(&b, "  agent-%02d:\n    harness: kagent\n    models:\n      - use: claude-haiku-5-5\n    prompt:\n      text: hi\n", i)
	}
	return b.String()
}

// agentPathPattern is the fixed pattern of the agent paths that the access log writes as they came.
const agentPathPattern = `^/agents/kagent/[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(/[.]well-known/agent-card[.]json)?$`

// assertCallable checks that the route and the filter's allowed agents are exactly names, in that order,
// and that the access log's expression holds none of them.
func assertCallable(t *testing.T, docs []rendered, names ...string) {
	t.Helper()
	matches := []string{"POST /mcp", "GET /mcp"}
	for _, name := range names {
		path := "/agents/kagent/" + name
		card := path + "/.well-known/agent-card.json"
		matches = append(matches, "POST "+path, "GET "+card)
	}

	route := named(t, docs, "HTTPRoute", "orchestration")
	var got []string
	for _, m := range at(t, route, "spec", "rules", 0, "matches").([]any) {
		assert.Equal(t, "Exact", at(t, m, "path", "type"))
		got = append(got, str(m.(object), "method")+" "+str(m.(object), "path", "value"))
	}
	assert.Equal(t, matches, got, "route matches")

	params := named(t, docs, "AgentgatewayParameters", "orchestration")
	expression := str(params, "spec", "rawConfig", "frontendPolicies", "accessLog", "add", "drydock_path")
	assert.Equal(t, `request.path in ["/mcp"] || request.path.matches("`+agentPathPattern+`") ? request.path : "unmatched"`,
		expression, "access log paths")

	assert.Equal(t, strings.Join(names, ","), envOf(t, docs)["DRYDOCK_ALLOWED_AGENTS"])
}

// envNames returns the sorted keys of a filter variable that holds a JSON object.
func envNames(t *testing.T, env map[string]string, variable string) []string {
	t.Helper()
	var entries map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(env[variable]), &entries), "%s: %q", variable, env[variable])
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func assertRefused(t *testing.T, message string, args ...string) {
	t.Helper()
	res := helmTemplate(t, args...)
	assert.NotZero(t, res.exit)
	assert.Empty(t, res.stdout)
	assert.Contains(t, res.stderr, message)
}

func TestCallableAgentsWithoutAList(t *testing.T) {
	t.Parallel()
	const own = `agents:
  zeta:
    description: Zeta answers.
    harness: kagent
    workspace: true
    models:
      - use: claude-sonnet-5-5
        allowedEfforts: [high]
    prompt:
      text: hi
  sample:
    models:
      - use: claude-opus-5-6
        allowedEfforts: [high]
  review:
    workspace: true
    models:
      - use: claude-opus-5-6
        reasoningEffort: high
        allowedEfforts: [low]
`
	args := append(mockArgs(), reviewArgs()...)
	docs := parseDocs(t, renderOK(t, append(args, noListArgs(t, "-f", valuesFile(t, own))...)...))

	all := []string{"review", "sample", "zeta"}
	assertCallable(t, docs, all...)
	env := envOf(t, docs)
	assert.Equal(t, all, envNames(t, env, "DRYDOCK_AGENT_DEFINITIONS"))
	assert.Equal(t, all, envNames(t, env, "DRYDOCK_AGENT_DESCRIPTIONS"))
	assert.JSONEq(t, `["review","sample","zeta"]`, env["DRYDOCK_WORKSPACE_AGENTS"])
	assert.JSONEq(t, `{"review":{"allowed":["low"],"default":"high"},"sample":{"allowed":["high"]},"zeta":{"allowed":["high"]}}`,
		env["DRYDOCK_AGENT_EFFORTS"])
}

func TestCallableAgentsListAddsNames(t *testing.T) {
	t.Parallel()
	t.Run("a listed name the values do not declare gets a route and no definition", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, noListArgs(t, "-f", valuesFile(t, listOf("ghost")))...))
		assertCallable(t, docs, "ghost", "sample")
		assert.Equal(t, []string{"sample"}, envNames(t, envOf(t, docs), "DRYDOCK_AGENT_DEFINITIONS"))
		assert.Nil(t, find(docs, "Agent", "ghost"))
	})
	t.Run("the list alone is enough with no declared agent", func(t *testing.T) {
		t.Parallel()
		args := noListArgs(t, "-f", valuesFile(t, noSample), "-f", valuesFile(t, listOf("ghost")))
		docs := parseDocs(t, renderOK(t, args...))
		assertCallable(t, docs, "ghost")
		assert.NotContains(t, envOf(t, docs), "DRYDOCK_AGENT_DEFINITIONS")
	})
}

func TestCallableAgentsKeepsListOrder(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		list []string
		want []string
	}{
		{"a list that holds every declared name is left as written", []string{"sample", "review"}, []string{"sample", "review"}},
		{"the declared names the list lacks follow it, sorted", []string{"zz-hand-applied"},
			[]string{"zz-hand-applied", "review", "sample"}},
		{"a listed declared name keeps its place and is not repeated", []string{"sample"}, []string{"sample", "review"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := append(reviewArgs(), noListArgs(t, "-f", valuesFile(t, listOf(tc.list...)))...)
			assertCallable(t, parseDocs(t, renderOK(t, args...)), tc.want...)
		})
	}
}

// A change of the agents must not change the gateway's own configuration: that would restart its pod and end
// the connections that are open.
func TestCallableAgentsLeaveTheGatewayAlone(t *testing.T) {
	t.Parallel()
	before := parseDocs(t, renderOK(t, noListArgs(t)...))
	after := parseDocs(t, renderOK(t, noListArgs(t, "-f", valuesFile(t, noSample), "-f", valuesFile(t, declaredAgents(2)))...))
	require.Equal(t, "sample", envOf(t, before)["DRYDOCK_ALLOWED_AGENTS"])
	require.Equal(t, "agent-00,agent-01", envOf(t, after)["DRYDOCK_ALLOWED_AGENTS"])

	for _, kind := range []string{"AgentgatewayParameters", "Gateway"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			was, err := json.Marshal(named(t, before, kind, "orchestration"))
			require.NoError(t, err)
			is, err := json.Marshal(named(t, after, kind, "orchestration"))
			require.NoError(t, err)
			assert.Equal(t, string(was), string(is))
		})
	}
}

func TestCallableAgentsAccessLogPathPattern(t *testing.T) {
	t.Parallel()
	docs := parseDocs(t, renderOK(t, noListArgs(t)...))
	expression := str(named(t, docs, "AgentgatewayParameters", "orchestration"),
		"spec", "rawConfig", "frontendPolicies", "accessLog", "add", "drydock_path")
	_, rest, ok := strings.Cut(expression, `request.path.matches("`)
	require.True(t, ok, "no pattern in %q", expression)
	pattern, _, ok := strings.Cut(rest, `")`)
	require.True(t, ok, "no end of the pattern in %q", expression)
	// With no backslash the CEL string literal is the pattern, byte for byte.
	require.NotContains(t, pattern, `\`)
	re := regexp.MustCompile(pattern)

	const card = "/.well-known/agent-card.json"
	for _, tc := range []struct {
		name string
		path string
		want bool
	}{
		{"an agent", "/agents/kagent/sample", true},
		{"its card", "/agents/kagent/sample" + card, true},
		{"inner hyphens", "/agents/kagent/security-review", true},
		{"one character", "/agents/kagent/a", true},
		{"63 characters", "/agents/kagent/" + strings.Repeat("a", 63), true},
		{"a name that no file declares", "/agents/kagent/ghost-7", true},
		{"64 characters", "/agents/kagent/" + strings.Repeat("a", 64), false},
		{"64 characters with a card", "/agents/kagent/" + strings.Repeat("a", 64) + card, false},
		{"no name", "/agents/kagent/", false},
		{"a leading hyphen", "/agents/kagent/-sample", false},
		{"a trailing hyphen", "/agents/kagent/sample-", false},
		{"upper case", "/agents/kagent/Sample", false},
		{"a query-like suffix", "/agents/kagent/sample?token=x", false},
		{"a parameter suffix", "/agents/kagent/sample;x=1", false},
		{"a second slash", "/agents/kagent/sample/x", false},
		{"a trailing slash", "/agents/kagent/sample/", false},
		{"a doubled slash", "/agents/kagent//sample", false},
		{"a newline inside", "/agents/kagent/sam\nple", false},
		{"a trailing newline", "/agents/kagent/sample\n", false},
		{"a second line", "/agents/kagent/sample\nx", false},
		{"an encoded byte", "/agents/kagent/sam%2Fple", false},
		{"another namespace", "/agents/other/x", false},
		{"a prefix", "/x/agents/kagent/sample", false},
		{"other characters for the first dot", "/agents/kagent/sample/xwell-known/agent-card.json", false},
		{"other characters for the second dot", "/agents/kagent/sample/.well-known/agent-cardxjson", false},
		{"more after the card", "/agents/kagent/sample" + card + "x", false},
		{"a slash after the card", "/agents/kagent/sample" + card + "/", false},
		{"a card without an agent", "/agents/kagent" + card, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, re.MatchString(tc.path), "%q", tc.path)
		})
	}
}

func TestCallableAgentsLimit(t *testing.T) {
	t.Parallel()
	ghosts := func(count int) []string {
		names := make([]string, count)
		for i := range names {
			names[i] = fmt.Sprintf("ghost-%02d", i)
		}
		return names
	}
	// Every case also declares sample, from the chart's defaults.
	for _, tc := range []struct {
		name     string
		declared int
		listed   []string
		fits     bool
	}{
		{"31 declared", 30, nil, true},
		{"19 declared and 12 listed", 18, ghosts(12), true},
		{"a name both declared and listed counts once", 30, []string{"agent-00", "sample"}, true},
		{"32 declared", 31, nil, false},
		{"20 declared and 12 listed", 19, ghosts(12), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := noListArgs(t, "-f", valuesFile(t, declaredAgents(tc.declared)))
			if tc.listed != nil {
				args = append(args, "-f", valuesFile(t, listOf(tc.listed...)))
			}
			if !tc.fits {
				assertRefused(t, tooManyOrNone, args...)
				return
			}
			route := named(t, parseDocs(t, renderOK(t, args...)), "HTTPRoute", "orchestration")
			assert.Len(t, at(t, route, "spec", "rules", 0, "matches"), 64)
		})
	}
	t.Run("a skipped schema does not lift the limit", func(t *testing.T) {
		t.Parallel()
		args := noListArgs(t, "-f", valuesFile(t, listOf(ghosts(31)...)), "--skip-schema-validation")
		assertRefused(t, tooManyOrNone, args...)
	})
	t.Run("orchestration off takes any number of agents", func(t *testing.T) {
		t.Parallel()
		out := renderOK(t, "-f", valuesFile(t, declaredAgents(40)))
		assert.Nil(t, find(parseDocs(t, out), "HTTPRoute", "orchestration"))
	})
}

func TestCallableAgentsNone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		args    []string
		message string
	}{
		{"no declared agent and no list", []string{"-f", valuesFile(t, noSample)}, tooManyOrNone},
		{"the subjects are still required when the schema is skipped",
			[]string{"--set-json", "orchestration.allowedSubjects=[]", "--skip-schema-validation"},
			"orchestration.allowedSubjects must be nonempty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertRefused(t, tc.message, noListArgs(t, tc.args...)...)
		})
	}
}

func TestCallableAgentsNeverImpliesTheProbe(t *testing.T) {
	t.Parallel()
	t.Run("subscription mode alone admits no probe", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, append(noListArgs(t), subscriptionArgs()...)...))
		named(t, docs, "Agent", "subscription-probe")
		assertCallable(t, docs, "sample")
	})
	t.Run("the list admits it", func(t *testing.T) {
		t.Parallel()
		args := append(noListArgs(t, "-f", valuesFile(t, listOf("subscription-probe"))), subscriptionArgs()...)
		assertCallable(t, parseDocs(t, renderOK(t, args...)), "subscription-probe", "sample")
	})
}

func TestCallableAgentsNullAgent(t *testing.T) {
	t.Parallel()
	t.Run("a default agent set to null in a later file is not callable", func(t *testing.T) {
		t.Parallel()
		earlier := valuesFile(t, "agents:\n  sample:\n    description: Declared again.\n")
		args := append(mockArgs(), reviewArgs()...)
		args = append(args, noListArgs(t, "-f", earlier, "-f", valuesFile(t, noSample))...)
		docs := parseDocs(t, renderOK(t, args...))
		assertCallable(t, docs, "review")
		assert.Equal(t, []string{"review"}, envNames(t, envOf(t, docs), "DRYDOCK_AGENT_DEFINITIONS"))
		assert.Equal(t, []string{"review"}, envNames(t, envOf(t, docs), "DRYDOCK_AGENT_DESCRIPTIONS"))
	})
	// Helm keeps a null for a key the chart does not default, and the schema refuses it.
	t.Run("an agent of a file cannot be nulled by a later file", func(t *testing.T) {
		t.Parallel()
		args := noListArgs(t, "-f", valuesFile(t, declaredAgents(1)), "-f", valuesFile(t, "agents:\n  agent-00: null\n"))
		assertRefused(t, "/agents/agent-00", args...)
	})
}

// Helm drops a key of the chart that a file sets to null, so a bare "agents:" line reaches the templates
// with no agents map at all, and takes the chart's own sample with it.
func TestCallableAgentsWithoutAnAgentsMap(t *testing.T) {
	t.Parallel()
	const bare, empty = "agents:\n", "agents: {}\n"
	const later = "agents:\n  later:\n    harness: kagent\n    models:\n      - use: claude-haiku-5-5\n    prompt:\n      text: hi\n"
	for _, tc := range []struct {
		name   string
		files  []string
		agents []string // the agents the files declare, sorted
	}{
		{"a bare agents line", []string{bare}, nil},
		{"an empty agents map keeps sample", []string{empty}, []string{"sample"}},
		{"a bare line after a file with agents drops them too", []string{declaredAgents(1), bare}, nil},
		{"a later file with agents overrides a bare line", []string{bare, declaredAgents(1)}, []string{"agent-00", "sample"}},
		{"a later file does not bring back what a bare line dropped", []string{declaredAgents(1), bare, later}, []string{"later", "sample"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := mockArgs()
			for _, f := range tc.files {
				args = append(args, "-f", valuesFile(t, f))
			}
			quota := strconv.Itoa(len(tc.agents) + 4 + 20)
			check := func(t *testing.T, docs []rendered) {
				t.Helper()
				text := func(kind string) []string {
					var out []string
					for _, d := range docs {
						if str(d.obj, "kind") == kind {
							out = append(out, str(d.obj, "metadata", "name"))
						}
					}
					slices.Sort(out)
					return out
				}
				assert.Equal(t, tc.agents, text("Agent"))
				assert.Equal(t, tc.agents, text("AgentTemplate"))
				assert.Equal(t, quota, at(t, named(t, docs, "ResourceQuota", agentQuota), "spec", "hard", "count/agents.api.kagent.dev"))
			}

			t.Run("gateway off", func(t *testing.T) {
				t.Parallel()
				check(t, parseDocs(t, renderOK(t, args...)))
			})
			t.Run("gateway on with one listed name", func(t *testing.T) {
				t.Parallel()
				on := append(noListArgs(t, args...), "-f", valuesFile(t, listOf("by-hand")),
					"--set", "orchestration.decisionModel=jev-1-14")
				docs := parseDocs(t, renderOK(t, on...))
				check(t, docs)
				assertCallable(t, docs, append([]string{"by-hand"}, tc.agents...)...)
				env := envOf(t, docs)
				require.Contains(t, env, "DRYDOCK_DECISIONS_MODEL")
				if tc.agents == nil {
					assert.NotContains(t, env, "DRYDOCK_AGENT_DEFINITIONS")
					assert.NotContains(t, env, "DRYDOCK_AGENT_DESCRIPTIONS")
					assert.NotContains(t, env, "DRYDOCK_WORKSPACE_AGENTS")
				} else {
					assert.Equal(t, tc.agents, envNames(t, env, "DRYDOCK_AGENT_DEFINITIONS"))
				}
			})
			if tc.agents == nil {
				t.Run("gateway on with nothing listed", func(t *testing.T) {
					t.Parallel()
					assertRefused(t, tooManyOrNone, noListArgs(t, args...)...)
				})
			}
		})
	}
}
