package charts_test

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Ingress rules for two targets that the platform install creates and the chart does not: the bundled
// PostgreSQL of `kagent install` and the agentgateway controller. The labels in the selectors are
// upstream's (the manifest the kagent CLI embeds, and the Substrate and agentgateway charts).

const (
	databasePolicy           = "kagent-database"
	controllerIngressPolicy  = "agentgateway-controller"
	databaseSource           = "drydock/templates/security/networkpolicy-database.yaml"
	controllerIngressSource  = "drydock/templates/security/networkpolicy-agentgateway.yaml"
	kagentControllerSource   = "drydock/templates/security/networkpolicy-kagent.yaml"
	gatewayNameLabel         = "gateway.networking.k8s.io/gateway-name"
	platformPolicyAPIVersion = "networking.k8s.io/v1"

	wantDatabasePolicy = `
podSelector:
  matchLabels:
    app.kubernetes.io/name: kagent
    app.kubernetes.io/component: database
policyTypes: [Ingress]
ingress:
  - from:
      - podSelector:
          matchLabels:
            app.kubernetes.io/name: kagent
            app.kubernetes.io/component: controller
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: ate-system
        podSelector:
          matchLabels:
            app: ate-api-server
    ports:
      - protocol: TCP
        port: 5432
`
	wantControllerIngressPolicy = `
podSelector:
  matchLabels:
    app.kubernetes.io/name: agentgateway
    app.kubernetes.io/instance: agentgateway
policyTypes: [Ingress]
ingress:
  - from:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: kagent
        podSelector:
          matchExpressions:
            - key: gateway.networking.k8s.io/gateway-name
              operator: Exists
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: drydock-inference
        podSelector:
          matchExpressions:
            - key: gateway.networking.k8s.io/gateway-name
              operator: Exists
    ports:
      - protocol: TCP
        port: 9978
`
)

var platformPolicies = map[string]struct{ namespace, source, spec string }{
	databasePolicy:          {"kagent", databaseSource, wantDatabasePolicy},
	controllerIngressPolicy: {"agentgateway-system", controllerIngressSource, wantControllerIngressPolicy},
}

// platformPolicyViolations lists how the render differs from the two pinned policies.
func platformPolicyViolations(docs []rendered) []string {
	var bad []string
	for name, want := range platformPolicies {
		got := find(docs, "NetworkPolicy", name)
		switch {
		case got == nil:
			bad = append(bad, name+" is missing")
		case str(got, "apiVersion") != platformPolicyAPIVersion,
			!reflect.DeepEqual(object{"name": name, "namespace": want.namespace}, got["metadata"]),
			!reflect.DeepEqual(mustParse(want.spec), got["spec"]):
			bad = append(bad, name+" differs from the pinned policy")
		}
		count := 0
		for _, d := range docs {
			if d.source == want.source {
				count++
			}
		}
		if count != 1 {
			bad = append(bad, want.source+" does not render exactly one object")
		}
	}
	slices.Sort(bad)
	return bad
}

// selectsKagentPod reports whether a NetworkPolicy selects a kagent namespace pod with labels. A selector
// other than a non-empty matchLabels counts as selecting it, so the check errs towards failing.
func selectsKagentPod(policy object, labels object) bool {
	if str(policy, "metadata", "namespace") != "kagent" {
		return false
	}
	selector, _ := at2(policy, "spec", "podSelector").(object)
	match, _ := selector["matchLabels"].(object)
	if len(selector) != 1 || len(match) == 0 {
		return true
	}
	for key, value := range match {
		if labels[key] != value {
			return false
		}
	}
	return true
}

var gatewayNamespacesAssignment = regexp.MustCompile(`gateway_namespaces\+?=\(([^)]*)\)`)

// scriptGatewayNamespaces reads the list gateway_namespaces from the text of hack/install-gateway.sh. A second
// assignment of it, an append included, fails the test, because the first one would not be the whole list.
func scriptGatewayNamespaces(t *testing.T) []string {
	t.Helper()
	script, err := os.ReadFile(filepath.Join(chartDir, "..", "..", "hack", "install-gateway.sh"))
	require.NoError(t, err)
	assignments := gatewayNamespacesAssignment.FindAllStringSubmatch(string(script), -1)
	require.Len(t, assignments, 1)
	names := strings.Fields(assignments[0][1])
	require.NotEmpty(t, names)
	return names
}

// admittedNamespaces lists the namespace of every peer that a policy's ingress rules admit. A peer that names
// no namespace by its name label is listed as "".
func admittedNamespaces(t *testing.T, policy object) []string {
	t.Helper()
	rules, ok := at(t, policy, "spec", "ingress").([]any)
	require.True(t, ok)
	var names []string
	for i := range rules {
		peers, ok := at(t, rules, i, "from").([]any)
		require.True(t, ok)
		for j := range peers {
			peer, ok := at(t, peers, j).(object)
			require.True(t, ok)
			names = append(names, str(peer, "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name"))
		}
	}
	return names
}

// A namespace that may hold a Gateway needs a peer in the controller's policy, or its proxy cannot fetch its
// configuration.
func TestGatewayNamespacesMatchControllerPolicy(t *testing.T) {
	t.Parallel()
	listed := scriptGatewayNamespaces(t)
	docs := parseDocs(t, renderOK(t))
	admitted := admittedNamespaces(t, named(t, docs, "NetworkPolicy", controllerIngressPolicy))
	assert.ElementsMatch(t, listed, admitted,
		"gateway_namespaces in hack/install-gateway.sh and the namespaces in %s differ", controllerIngressSource)
}

func TestGatewayNamespacesMismatchIsDetected(t *testing.T) {
	t.Parallel()
	listed := scriptGatewayNamespaces(t)
	good := parseDocs(t, renderOK(t))
	otherNamespace := object{"matchLabels": object{"kubernetes.io/metadata.name": "other"}}
	for name, change := range map[string]func([]any) []any{
		"the policy admits a namespace that the script does not list": func(from []any) []any {
			return append(from, object{"namespaceSelector": otherNamespace})
		},
		"the script lists a namespace that the policy does not admit": func(from []any) []any { return from[1:] },
		"a peer names no namespace": func(from []any) []any {
			return append(from, object{"podSelector": object{}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			policy := find(clone(t, good), "NetworkPolicy", controllerIngressPolicy)
			rule, ok := at(t, policy, "spec", "ingress", 0).(object)
			require.True(t, ok)
			from, ok := rule["from"].([]any)
			require.True(t, ok)
			rule["from"] = change(from)
			assert.NotElementsMatch(t, listed, admittedNamespaces(t, policy))
		})
	}
}

func TestPlatformNetworkPolicies(t *testing.T) {
	t.Parallel()
	all := append(cases(),
		renderCase{name: "orchestration", args: orchestrationArgs},
		renderCase{name: "orchestration-snapshots", args: snapshotArgs},
	)
	for _, c := range all {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			assert.Empty(t, platformPolicyViolations(parseDocs(t, renderOK(t, c.args()...))))
		})
	}

	t.Run("the snapshot store and the kagent controller are left alone", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, snapshotArgs()...))
		store, ok := at(t, named(t, docs, "Deployment", storeName), "spec", "template", "metadata", "labels").(object)
		require.True(t, ok)
		kagentController := object{"app.kubernetes.io/name": "kagent", "app.kubernetes.io/component": "controller"}
		for name := range platformPolicies {
			policy := named(t, docs, "NetworkPolicy", name)
			assert.False(t, selectsKagentPod(policy, store), "%s selects the snapshot store", name)
			assert.False(t, selectsKagentPod(policy, kagentController), "%s selects the kagent controller", name)
		}
		var sources []string
		for _, d := range ofKind(docs, "NetworkPolicy") {
			if str(d.obj, "metadata", "name") == "kagent-controller" {
				sources = append(sources, d.source)
			}
		}
		assert.Equal(t, []string{kagentControllerSource}, sources)
	})

	t.Run("the gateway peer follows the release namespace", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, "--namespace", "other"))
		policy := named(t, docs, "NetworkPolicy", controllerIngressPolicy)
		for i, namespace := range []string{"kagent", "other"} {
			got := at(t, policy, "spec", "ingress", 0, "from", i, "namespaceSelector", "matchLabels")
			assert.Equal(t, object{"kubernetes.io/metadata.name": namespace}, got)
		}
		assert.Equal(t, "agentgateway-system", str(policy, "metadata", "namespace"))
	})

	t.Run("the only directive is the release namespace", func(t *testing.T) {
		t.Parallel()
		for name, want := range map[string]int{"networkpolicy-database.yaml": 0, "networkpolicy-agentgateway.yaml": 1} {
			data, err := os.ReadFile(filepath.Join(chartDir, "templates", "security", name)) //nolint:gosec // repo file
			require.NoError(t, err)
			assert.Equal(t, want, strings.Count(string(data), "{{"), name)
			assert.Equal(t, want, strings.Count(string(data), "{{ .Release.Namespace }}"), name)
		}
	})
}

func TestPlatformNetworkPoliciesDetectViolations(t *testing.T) {
	t.Parallel()
	good := parseDocs(t, renderOK(t))
	require.Empty(t, platformPolicyViolations(good))

	node := func(docs []rendered, name string, path ...any) object {
		o, ok := at(t, find(docs, "NetworkPolicy", name), path...).(object)
		require.True(t, ok)
		return o
	}
	rule := func(docs []rendered, name string) object { return node(docs, name, "spec", "ingress", 0) }
	peer := func(docs []rendered, name string, i int) object {
		return node(docs, name, "spec", "ingress", 0, "from", i)
	}
	addPeer := func(docs []rendered, name string) {
		r := rule(docs, name)
		from, ok := r["from"].([]any)
		require.True(t, ok)
		r["from"] = append(from, object{"podSelector": object{"matchLabels": object{"app": "other"}}})
	}
	addPort := func(docs []rendered, name string, port float64) {
		r := rule(docs, name)
		ports, ok := r["ports"].([]any)
		require.True(t, ok)
		r["ports"] = append(ports, object{"protocol": "TCP", "port": port})
	}
	tests := []struct {
		name   string
		mutate func([]rendered)
	}{
		{"the database admits another peer", func(d []rendered) { addPeer(d, databasePolicy) }},
		{"the controller admits another peer", func(d []rendered) { addPeer(d, controllerIngressPolicy) }},
		{"the database rule has an empty from", func(d []rendered) { rule(d, databasePolicy)["from"] = []any{} }},
		{"the controller rule has no from", func(d []rendered) { delete(rule(d, controllerIngressPolicy), "from") }},
		{"the database opens a second port", func(d []rendered) { addPort(d, databasePolicy, 8080) }},
		{"the controller opens a second port", func(d []rendered) { addPort(d, controllerIngressPolicy, 9092) }},
		{"the Substrate peer loses its namespace", func(d []rendered) {
			delete(peer(d, databasePolicy, 1), "namespaceSelector")
		}},
		{"a gateway peer loses its namespace", func(d []rendered) {
			delete(peer(d, controllerIngressPolicy, 1), "namespaceSelector")
		}},
		{"a gateway peer names one gateway", func(d []rendered) {
			peer(d, controllerIngressPolicy, 0)["podSelector"] = object{"matchLabels": object{gatewayNameLabel: "orchestration"}}
		}},
		{"the database selector is empty", func(d []rendered) {
			node(d, databasePolicy, "spec")["podSelector"] = object{}
		}},
		{"the policy also restricts egress", func(d []rendered) {
			node(d, databasePolicy, "spec")["policyTypes"] = []any{"Ingress", "Egress"}
		}},
		{"the controller policy moves", func(d []rendered) {
			node(d, controllerIngressPolicy, "metadata")["namespace"] = "kagent"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			docs := clone(t, good)
			tt.mutate(docs)
			assert.NotEmpty(t, platformPolicyViolations(docs))
		})
	}

	t.Run("a dropped policy", func(t *testing.T) {
		docs := slices.DeleteFunc(clone(t, good), func(d rendered) bool { return d.source == databaseSource })
		assert.NotEmpty(t, platformPolicyViolations(docs))
	})

	t.Run("a selector that would select the store", func(t *testing.T) {
		store := object{"app.kubernetes.io/name": storeName}
		policy := clone(t, good)
		p := find(policy, "NetworkPolicy", databasePolicy)
		assert.False(t, selectsKagentPod(p, store))
		node(policy, databasePolicy, "spec")["podSelector"] = object{}
		assert.True(t, selectsKagentPod(p, store))
	})
}
