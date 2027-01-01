package charts_test

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The two cluster-wide admission policies of templates/security/admission-cluster.yaml. The expressions
// are the Kubernetes project's text (kubernetes/kubernetes issue 144790); a change to one is a change
// to what the cluster accepts, so each is pinned here in full.

const (
	clusterPoliciesSource = "drydock/templates/security/admission-cluster.yaml"

	ownerNamesPolicy  = "drydock-ownerreference-names"
	proxyDeniedPolicy = "drydock-garbage-collector-no-proxy"

	garbageCollectorUser  = "system:serviceaccount:kube-system:generic-garbage-collector"
	controllerManagerUser = "system:kube-controller-manager"

	ownerNamesExpression = "!has(object.metadata) || !has(object.metadata.ownerReferences) || " +
		"object.metadata.ownerReferences.all(o,\n" +
		"  !o.name.contains('/') && !o.name.contains('%') &&\n" +
		"  o.name != '.' && o.name != '..')"
	ownerNamesMessage = "ownerReferences[].name must be a valid object name (no '/', '%', '.', '..')"

	proxyCallerExpression = "request.userInfo.username == '" + garbageCollectorUser + "' || " +
		"request.userInfo.username == '" + controllerManagerUser + "'"
	proxyDeniedMessage = "the garbage collector does not use proxy subresources"
)

func wantClusterPolicies() map[string]object {
	return map[string]object{
		ownerNamesPolicy: {
			"failurePolicy": "Fail",
			"matchConstraints": object{"resourceRules": []any{object{
				"apiGroups": []any{"*"}, "apiVersions": []any{"*"},
				"operations": []any{"CREATE", "UPDATE"}, "resources": []any{"*/*"},
			}}},
			"validations": []any{object{"expression": ownerNamesExpression, "message": ownerNamesMessage}},
		},
		proxyDeniedPolicy: {
			"failurePolicy": "Fail",
			"matchConstraints": object{"resourceRules": []any{object{
				"apiGroups": []any{""}, "apiVersions": []any{"v1"}, "operations": []any{"CONNECT"},
				"resources": []any{"pods/proxy", "services/proxy", "nodes/proxy"},
			}}},
			"matchConditions": []any{object{"name": "garbage-collector", "expression": proxyCallerExpression}},
			"validations":     []any{object{"expression": "false", "message": proxyDeniedMessage}},
		},
	}
}

// clusterPolicyViolations lists how the render differs from the two pinned policies and their bindings.
// Metadata is compared whole, so a namespace (both kinds are cluster-scoped) or an annotation shows too.
func clusterPolicyViolations(docs []rendered) []string {
	var bad []string
	for name, spec := range wantClusterPolicies() {
		wantSpecs := map[string]object{
			"ValidatingAdmissionPolicy":        spec,
			"ValidatingAdmissionPolicyBinding": {"policyName": name, "validationActions": []any{"Deny"}},
		}
		for kind, want := range wantSpecs {
			got := find(docs, kind, name)
			switch {
			case got == nil:
				bad = append(bad, kind+" "+name+" is missing")
			case str(got, "apiVersion") != "admissionregistration.k8s.io/v1",
				!reflect.DeepEqual(object{"name": name}, got["metadata"]),
				!reflect.DeepEqual(want, got["spec"]):
				bad = append(bad, kind+" "+name+" differs from the pinned object")
			}
		}
	}
	count := 0
	for _, d := range docs {
		if d.source == clusterPoliciesSource {
			count++
		}
	}
	if count != 2*len(wantClusterPolicies()) {
		bad = append(bad, "the template renders other objects than the two policies and their bindings")
	}
	slices.Sort(bad)
	return bad
}

func TestClusterPolicies(t *testing.T) {
	t.Parallel()
	all := append(cases(),
		renderCase{name: "orchestration", args: orchestrationArgs},
		renderCase{name: "orchestration-snapshots", args: snapshotArgs},
	)
	for _, c := range all {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			assert.Empty(t, clusterPolicyViolations(parseDocs(t, renderOK(t, c.args()...))))
		})
	}

	t.Run("the template has no directive", func(t *testing.T) {
		t.Parallel()
		data, err := os.ReadFile(filepath.Join(chartDir, "templates", "security", "admission-cluster.yaml"))
		require.NoError(t, err)
		assert.NotContains(t, string(data), "{{")
	})
}

func TestClusterPoliciesDetectViolations(t *testing.T) {
	t.Parallel()
	good := parseDocs(t, renderOK(t))
	require.Empty(t, clusterPolicyViolations(good))

	const policy, binding = "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"
	spec := func(docs []rendered, kind, name string) object {
		s, ok := find(docs, kind, name)["spec"].(object)
		require.True(t, ok)
		return s
	}
	rule := func(docs []rendered, name string) object {
		r, ok := at(t, spec(docs, policy, name), "matchConstraints", "resourceRules", 0).(object)
		require.True(t, ok)
		return r
	}
	condition := func(docs []rendered, expression string) {
		c, ok := at(t, spec(docs, policy, proxyDeniedPolicy), "matchConditions", 0).(object)
		require.True(t, ok)
		c["expression"] = expression
	}
	drop := func(kind, name string) func([]rendered) []rendered {
		return func(docs []rendered) []rendered {
			return slices.DeleteFunc(docs, func(d rendered) bool {
				return str(d.obj, "kind") == kind && str(d.obj, "metadata", "name") == name
			})
		}
	}
	change := func(mutate func([]rendered)) func([]rendered) []rendered {
		return func(docs []rendered) []rendered {
			mutate(docs)
			return docs
		}
	}
	tests := []struct {
		name   string
		mutate func([]rendered) []rendered
	}{
		{"subresources are not matched", change(func(d []rendered) {
			rule(d, ownerNamesPolicy)["resources"] = []any{"*"}
		})},
		{"updates are not matched", change(func(d []rendered) {
			rule(d, ownerNamesPolicy)["operations"] = []any{"CREATE"}
		})},
		{"the owner name binding only audits", change(func(d []rendered) {
			spec(d, binding, ownerNamesPolicy)["validationActions"] = []any{"Audit"}
		})},
		{"the proxy binding only audits", change(func(d []rendered) {
			spec(d, binding, proxyDeniedPolicy)["validationActions"] = []any{"Audit"}
		})},
		{"a binding also warns", change(func(d []rendered) {
			spec(d, binding, ownerNamesPolicy)["validationActions"] = []any{"Deny", "Warn"}
		})},
		{"a binding is scoped by a selector", change(func(d []rendered) {
			spec(d, binding, ownerNamesPolicy)["matchResources"] = object{"namespaceSelector": object{}}
		})},
		{"the garbage collector is not named", change(func(d []rendered) {
			condition(d, "request.userInfo.username == '"+controllerManagerUser+"'")
		})},
		{"the controller manager is not named", change(func(d []rendered) {
			condition(d, "request.userInfo.username == '"+garbageCollectorUser+"'")
		})},
		{"node proxies are not matched", change(func(d []rendered) {
			rule(d, proxyDeniedPolicy)["resources"] = []any{"pods/proxy", "services/proxy"}
		})},
		{"the owner name rule accepts everything", change(func(d []rendered) {
			spec(d, policy, ownerNamesPolicy)["validations"] = []any{object{"expression": "true", "message": ownerNamesMessage}}
		})},
		{"the owner name policy gains an exception", change(func(d []rendered) {
			spec(d, policy, ownerNamesPolicy)["matchConditions"] = []any{object{"name": "x", "expression": "false"}}
		})},
		{"a policy fails open", change(func(d []rendered) {
			spec(d, policy, proxyDeniedPolicy)["failurePolicy"] = "Ignore"
		})},
		{"a policy is dropped", drop(policy, ownerNamesPolicy)},
		{"a binding is dropped", drop(binding, proxyDeniedPolicy)},
		{"the template renders another object", func(docs []rendered) []rendered {
			return append(docs, rendered{source: clusterPoliciesSource, obj: object{"kind": "ConfigMap"}})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.NotEmpty(t, clusterPolicyViolations(tt.mutate(clone(t, good))))
		})
	}
}
