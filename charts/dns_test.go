package charts_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// filterPod renders the orchestration filter with args after the orchestration ones and returns its pod spec.
func filterPod(t *testing.T, args ...string) object {
	t.Helper()
	docs := parseDocs(t, renderOK(t, append(orchestrationArgs(), args...)...))
	spec, ok := at(t, named(t, docs, "Deployment", "orchestration-filter"), "spec", "template", "spec").(object)
	require.True(t, ok)
	return spec
}

// dnsOptions is the whole of the dnsConfig that the filter's pod must hold: three options, and no name server
// or search domain of its own.
func dnsOptions(timeout, attempts string) object {
	return object{"options": []any{
		object{"name": "timeout", "value": timeout},
		object{"name": "attempts", "value": attempts},
		object{"name": "ndots", "value": "1"},
	}}
}

func TestOrchestrationFilterDNS(t *testing.T) {
	t.Parallel()
	// An older chart's orchestration values, which make profile carries to this one, have no dns key.
	carried := filepath.Join(t.TempDir(), "carried.yaml")
	require.NoError(t, os.WriteFile(carried, []byte("orchestration:\n  enabled: true\n  publicPort: 443\n  maxRuns: 20\n"), 0o600))

	for _, tc := range []struct {
		name              string
		args              []string
		timeout, attempts string
	}{
		{"the default", nil, "1", "3"},
		{"an operator's values", []string{"--set", "orchestration.dns.timeoutSeconds=2", "--set", "orchestration.dns.attempts=4"}, "2", "4"},
		{"the low end", []string{"--set", "orchestration.dns.timeoutSeconds=1", "--set", "orchestration.dns.attempts=2"}, "1", "2"},
		{"the high end", []string{"--set", "orchestration.dns.timeoutSeconds=3", "--set", "orchestration.dns.attempts=5"}, "3", "5"},
		{"the timeout left out", []string{"--set", "orchestration.dns.timeoutSeconds=null", "--set", "orchestration.dns.attempts=4"}, "1", "4"},
		{"the attempts left out", []string{"--set", "orchestration.dns.timeoutSeconds=2", "--set", "orchestration.dns.attempts=null"}, "2", "3"},
		{"an empty object", []string{"--set-json", `orchestration.dns={"timeoutSeconds":null,"attempts":null}`}, "1", "3"},
		{"the object missing", []string{"--set", "orchestration.dns=null"}, "1", "3"},
		{"a release carried over from an older chart", []string{"-f", carried}, "1", "3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pod := filterPod(t, tc.args...)
			assert.Equal(t, dnsOptions(tc.timeout, tc.attempts), pod["dnsConfig"])
			// The cluster's own policy, name servers and search list stay.
			assert.NotContains(t, pod, "dnsPolicy")
		})
	}

	for _, tc := range []struct{ name, set, field string }{
		{"a timeout of zero", "dns.timeoutSeconds=0", "timeoutSeconds"},
		{"a timeout that reaches the filter's limits", "dns.timeoutSeconds=5", "timeoutSeconds"},
		{"a timeout above the range", "dns.timeoutSeconds=4", "timeoutSeconds"},
		{"a negative timeout", "dns.timeoutSeconds=-1", "timeoutSeconds"},
		{"a fraction of a second", "dns.timeoutSeconds=1.5", "timeoutSeconds"},
		{"a timeout as text", `dns.timeoutSeconds="1"`, "timeoutSeconds"},
		{"a timeout as a switch", "dns.timeoutSeconds=false", "timeoutSeconds"},
		{"one attempt", "dns.attempts=1", "attempts"},
		{"no attempt", "dns.attempts=0", "attempts"},
		{"six attempts", "dns.attempts=6", "attempts"},
		{"a fraction of an attempt", "dns.attempts=2.5", "attempts"},
		{"attempts as text", `dns.attempts="3"`, "attempts"},
		{"an unknown key", "dns.ndots=1", "ndots"},
		{"name servers", `dns.nameservers=["10.0.0.1"]`, "nameservers"},
		{"search domains", `dns.searches=["fixture.test"]`, "searches"},
		{"a number for the object", "dns=3", "dns"},
		{"a list for the object", "dns=[1,3]", "dns"},
	} {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, append(orchestrationArgs(), "--set-json", "orchestration."+tc.set)...)
			assert.NotZero(t, res.exit)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, tc.field)
		})
	}
}

// sourceHosts is the host of every URL written as a string in the filter's Go code. The constants are not
// exported, so the source is read.
func sourceHosts(t *testing.T) []string {
	t.Helper()
	var hosts []string
	for _, dir := range []string{"cmd/orchestration-filter", "internal/orchestration"} {
		files, err := filepath.Glob(filepath.Join(repoDir, dir, "*.go"))
		require.NoError(t, err)
		require.NotEmpty(t, files, dir)
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			tree, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
			require.NoError(t, err)
			ast.Inspect(tree, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				value, err := strconv.Unquote(lit.Value)
				require.NoError(t, err)
				if !strings.HasPrefix(value, "http://") && !strings.HasPrefix(value, "https://") {
					return true
				}
				target, err := url.Parse(value)
				require.NoError(t, err, value)
				// A scheme alone is the start of a URL built at run time.
				if target.Hostname() != "" {
					hosts = append(hosts, target.Hostname())
				}
				return true
			})
		}
	}
	return hosts
}

// ndots:1 rests on this: a name with no dot would be asked in the search list first, as a service's short name
// needs, and every name the filter is given or holds has one.
func TestOrchestrationFilterHostsHaveADot(t *testing.T) {
	t.Parallel()
	hosts := sourceHosts(t)
	assert.Subset(t, hosts, []string{
		"github.com", "api.github.com", "raw.githubusercontent.com", "kagent-controller.kagent.svc.cluster.local",
	}, "the source was read")
	env := envOf(t, parseDocs(t, renderOK(t, decisionOrchestrationArgs()...)))
	decisions, err := url.Parse(env["DRYDOCK_DECISIONS_URL"])
	require.NoError(t, err)
	require.NotEmpty(t, decisions.Hostname())
	for _, host := range append(hosts, decisions.Hostname()) {
		assert.Contains(t, host, ".")
	}
}
