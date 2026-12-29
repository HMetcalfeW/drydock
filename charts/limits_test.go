package charts_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The limits of workspace runs: each key under orchestration, the filter's variable, its default and its
// range. The quota also follows maxRuns.
var limitKeys = []struct {
	key, env, def, low, high string
	below, above             string
	whole                    bool
}{
	{"maxRuns", "DRYDOCK_MAX_RUNS", "20", "4", "200", "3", "201", true},
	{"runStartMinutes", "DRYDOCK_RUN_START_MINUTES", "5", "1", "30", "0", "31", true},
	{"runMaxAgeHours", "DRYDOCK_RUN_MAX_AGE_HOURS", "24", "1", "24", "0", "25", true},
	{"routingConfidence", "DRYDOCK_ROUTING_CONFIDENCE", "0.7", "0.1", "1", "0.09", "1.01", false},
	{"resultPageKiB", "DRYDOCK_RESULT_PAGE_KIB", "128", "32", "1024", "31", "1025", true},
	{"listRuns", "DRYDOCK_LIST_RUNS", "20", "1", "50", "0", "51", true},
}

// setJSON sets an orchestration key to a JSON value, so a number reaches the schema as a number.
func setJSON(key, value string) []string {
	return []string{"--set-json", "orchestration." + key + "=" + value}
}

func quotaOf(t *testing.T, args ...string) any {
	t.Helper()
	docs := parseDocs(t, renderOK(t, args...))
	return at(t, named(t, docs, "ResourceQuota", agentQuota), "spec", "hard", "count/agents.api.kagent.dev")
}

func TestOrchestrationLimits(t *testing.T) {
	t.Parallel()
	for _, k := range limitKeys {
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{"the default", nil, k.def},
			{"the low end", setJSON(k.key, k.low), k.low},
			{"the high end", setJSON(k.key, k.high), k.high},
			// A release from before the key carries an orchestration key without it.
			{"a release without the value", []string{"--set", "orchestration." + k.key + "=null"}, k.def},
		} {
			t.Run(k.key+" "+tc.name, func(t *testing.T) {
				t.Parallel()
				env := envOf(t, parseDocs(t, renderOK(t, append(orchestrationArgs(), tc.args...)...)))
				assert.Equal(t, tc.want, env[k.env])
			})
		}

		refused := [][2]string{{"below the range", k.below}, {"above the range", k.above}, {"a text", `"` + k.def + `"`}, {"a switch", "false"}}
		if k.whole {
			refused = append(refused, [2]string{"a fraction", k.def + ".5"})
		}
		for _, bad := range refused {
			t.Run(k.key+" "+bad[0]+" is refused", func(t *testing.T) {
				t.Parallel()
				res := helmTemplate(t, append(orchestrationArgs(), setJSON(k.key, bad[1])...)...)
				assert.NotZero(t, res.exit)
				assert.Empty(t, res.stdout)
				assert.Contains(t, res.stderr, k.key)
			})
		}
	}
}

// The quota is the release's agents, 4 (one probe, three by hand) and maxRuns. It renders in every case, with
// orchestration on or off.
func TestAgentQuotaFollowsMaxRuns(t *testing.T) {
	t.Parallel()
	second := []string{
		"--set", "agents.second.harness=kagent",
		"--set", "agents.second.models[0].use=claude-opus-5-6",
		"--set", "agents.second.prompt.text=p",
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"the default, orchestration off", nil, "25"},
		{"the default", orchestrationArgs(), "26"}, // the fixture declares a second agent
		{"the low end", append(orchestrationArgs(), setJSON("maxRuns", "4")...), "10"},
		{"the high end", append(orchestrationArgs(), setJSON("maxRuns", "200")...), "206"},
		{"a value with orchestration off", setJSON("maxRuns", "50"), "55"},
		{"another agent adds one", append(second, setJSON("maxRuns", "4")...), "10"},
		{"a release without the value", []string{"--set", "orchestration.maxRuns=null"}, "25"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, quotaOf(t, tc.args...))
		})
	}
	t.Run("the quota and the filter read one key", func(t *testing.T) {
		t.Parallel()
		args := append(orchestrationArgs(), setJSON("maxRuns", "60")...)
		require.Equal(t, "66", quotaOf(t, args...))
		assert.Equal(t, "60", envOf(t, parseDocs(t, renderOK(t, args...)))["DRYDOCK_MAX_RUNS"])
	})
}

// The size of the orchestration filter's pod and the calls each pod serves at once.
func TestFilterSize(t *testing.T) {
	t.Parallel()
	resources := func(cpu, request, limit string) object {
		return object{
			"requests": object{"cpu": cpu, "memory": request, "ephemeral-storage": "32Mi"},
			"limits":   object{"memory": limit, "ephemeral-storage": "256Mi"},
		}
	}
	defaults := resources("50m", "64Mi", "2048Mi")
	for _, tc := range []struct {
		name       string
		args       []string
		replicas   int
		resources  object
		gomemlimit string
		calls      string
	}{
		{"the defaults", nil, 1, defaults, "1536MiB", "48"},
		// A release from before the values carries an orchestration key without them.
		{"a release without the values", []string{"--set", "orchestration.maxCalls=null,orchestration.filter=null"}, 1, defaults, "1536MiB", "48"},
		{
			"every value", append(setJSON("maxCalls", "8"), setJSON("filter",
				`{"memoryLimitMiB":512,"memoryRequestMiB":128,"cpuRequestMillicores":250,"replicas":2}`)...),
			2, resources("250m", "128Mi", "512Mi"), "384MiB", "8",
		},
		{
			"the low ends", append(setJSON("maxCalls", "4"), setJSON("filter",
				`{"memoryLimitMiB":256,"memoryRequestMiB":32,"cpuRequestMillicores":10,"replicas":1}`)...),
			1, resources("10m", "32Mi", "256Mi"), "192MiB", "4",
		},
		{
			// The largest memory limit holds the most calls.
			"the high ends", append(setJSON("maxCalls", "400"), setJSON("filter",
				`{"memoryLimitMiB":16384,"memoryRequestMiB":16384,"cpuRequestMillicores":4000,"replicas":4}`)...),
			4, resources("4000m", "16384Mi", "16384Mi"), "12288MiB", "400",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			docs := parseDocs(t, renderOK(t, append(orchestrationArgs(), tc.args...)...))
			deployment := named(t, docs, "Deployment", "orchestration-filter")
			assert.EqualValues(t, tc.replicas, at(t, deployment, "spec", "replicas"))
			assert.Equal(t, tc.resources, at(t, deployment, "spec", "template", "spec", "containers", 0, "resources"))
			env := envOf(t, docs)
			assert.Equal(t, tc.gomemlimit, env["GOMEMLIMIT"])
			assert.Equal(t, tc.calls, env["DRYDOCK_MAX_CALLS"])
		})
	}

	type refusal struct {
		name string
		args []string
		want []string
	}
	refused := []refusal{
		{"an unknown key under filter", setJSON("filter.cpuLimitMillicores", "100"), []string{"cpuLimitMillicores"}},
		{
			"a limit under what the calls need", setJSON("filter.memoryLimitMiB", "1983"),
			[]string{"orchestration.filter.memoryLimitMiB (1983)", "orchestration.maxCalls (48)"},
		},
		{
			"more calls than the limit holds", setJSON("maxCalls", "50"),
			[]string{"orchestration.filter.memoryLimitMiB (2048)", "orchestration.maxCalls (50)"},
		},
		{
			"a request over the limit", setJSON("filter.memoryRequestMiB", "2049"),
			[]string{"orchestration.filter.memoryRequestMiB (2049)", "orchestration.filter.memoryLimitMiB (2048)"},
		},
	}
	for _, k := range []struct{ key, below, above string }{
		{"maxCalls", "3", "401"},
		{"filter.memoryLimitMiB", "255", "16385"},
		{"filter.memoryRequestMiB", "31", "16385"},
		{"filter.cpuRequestMillicores", "9", "4001"},
		{"filter.replicas", "0", "5"},
	} {
		name := k.key[strings.LastIndex(k.key, ".")+1:]
		for _, bad := range []string{k.below, k.above, "40.5"} {
			refused = append(refused, refusal{k.key + " " + bad, setJSON(k.key, bad), []string{name}})
		}
	}
	for _, tc := range refused {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, append(orchestrationArgs(), tc.args...)...)
			assert.NotZero(t, res.exit)
			assert.Empty(t, res.stdout)
			for _, want := range tc.want {
				assert.Contains(t, res.stderr, want)
			}
		})
	}
	t.Run("the least limit the calls need renders", func(t *testing.T) {
		t.Parallel()
		renderOK(t, append(orchestrationArgs(), setJSON("filter.memoryLimitMiB", "1984")...)...)
	})
}
