package charts_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	admissionSource   = "drydock/templates/security/admission.yaml"
	perRequestPolicy  = "drydock-per-request-agents"
	reservedPolicy    = "drydock-per-request-names-reserved"
	controllerPolicy  = "drydock-kagent-controller-no-config-writes"
	creatorRole       = "drydock-per-request-creator"
	agentQuota        = "drydock-agents"
	quotaHeadroom     = 24 // 4 and the default orchestration.maxRuns
	creatorUser       = "system:serviceaccount:kagent:orchestration-filter"
	templatesListMark = "TEMPLATES"

	// wantPerRequestSpec is the creator's allow-list. TEMPLATES stands for the JSON list of the
	// release's AgentTemplate names.
	wantPerRequestSpec = `
failurePolicy: Fail
matchConstraints:
  resourceRules:
    - apiGroups: [api.kagent.dev]
      apiVersions: ["*"]
      operations: [CREATE, UPDATE, DELETE]
      resources: [agents]
matchConditions:
  - name: per-request-creator
    expression: request.userInfo.username == 'system:serviceaccount:kagent:orchestration-filter'
variables:
  - name: templates
    expression: 'TEMPLATES'
  - name: privateRepos
    expression: '{}'
  - name: harnesses
    expression: "['kagent-default']"
validations:
  - expression: request.namespace == 'kagent'
    message: per-request Agents live only in namespace kagent
  - expression: request.name.matches('^dd-run-[0-9a-f]{20}$')
    messageExpression: "'refused: ' + request.operation + ' of Agent ' + request.name + ', not a per-request Agent name (dd-run-<20 hex>)'"
  - expression: request.operation != 'UPDATE'
    message: per-request Agents are immutable; delete and create instead
  - expression: >-
      request.operation == 'DELETE' ||
      object.metadata.all(k, k in ['name', 'namespace', 'uid', 'creationTimestamp', 'generation', 'managedFields', 'resourceVersion'])
    messageExpression: "'metadata may carry only name and namespace; found: ' + object.metadata.filter(k, !(k in ['name', 'namespace', 'uid', 'creationTimestamp', 'generation', 'managedFields', 'resourceVersion'])).join(', ')"
  - expression: >-
      request.operation == 'DELETE' ||
      object.spec.all(k, k in ['template', 'harnessRef', 'workspace'])
    messageExpression: "'spec may carry only template, harnessRef and workspace; found: ' + object.spec.filter(k, !(k in ['template', 'harnessRef', 'workspace'])).join(', ')"
  - expression: >-
      request.operation == 'DELETE' ||
      (object.spec.template.all(k, k == 'ref') &&
       object.spec.template.ref.all(k, k == 'name') &&
       object.spec.template.ref.name in variables.templates)
    message: spec.template must be a ref (name only) to a release AgentTemplate on the closed list; no inline template
  - expression: >-
      request.operation == 'DELETE' ||
      (object.spec.harnessRef.all(k, k == 'name') && object.spec.harnessRef.name in variables.harnesses)
    message: spec.harnessRef must name a Harness on the closed list
  - expression: >-
      request.operation == 'DELETE' || !has(object.spec.workspace) ||
      (object.spec.workspace.all(k, k == 'repositories') &&
       (!has(object.spec.workspace.repositories) ||
        (size(object.spec.workspace.repositories) <= 1 &&
         object.spec.workspace.repositories.all(r,
           r.all(k, k in ['url', 'ref', 'credentialRef']) &&
           (r.url.matches('^https://github\\.com/[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$') ||
            (r.url.matches('^https://drydock-snapshots\\.kagent\\.svc/[0-9a-f]{16}/[0-9a-f]{40}$') && r.url.endsWith('/' + r.ref))) &&
           r.ref.matches('^([0-9a-f]{40}|[0-9a-f]{64})$') &&
           (r.url in variables.privateRepos
             ? has(r.credentialRef) &&
               r.credentialRef.all(k, k in ['name', 'key']) &&
               has(r.credentialRef.name) && r.credentialRef.name == variables.privateRepos[r.url] &&
               has(r.credentialRef.key) && r.credentialRef.key == 'authorization'
             : !has(r.credentialRef))))))
    message: "spec.workspace: at most one repository, url https://github.com/<owner>/<repo> or https://drydock-snapshots.kagent.svc/<fingerprint>/<commit> with that commit as ref, ref a full 40- or 64-hex commit SHA, credentialRef only for a listed private repository and only its own Secret, key authorization; no credentialProvider"
`
	wantReservedSpec = `
failurePolicy: Fail
matchConstraints:
  resourceRules:
    - apiGroups: [api.kagent.dev]
      apiVersions: ["*"]
      operations: [CREATE, UPDATE]
      resources: [agents]
matchConditions:
  - name: not-the-creator
    expression: request.userInfo.username != 'system:serviceaccount:kagent:orchestration-filter'
validations:
  - expression: >-
      !object.metadata.name.startsWith('dd-run-') ||
      (request.operation == 'UPDATE' && has(oldObject.metadata.deletionTimestamp) &&
       object.spec == oldObject.spec &&
       object.metadata.all(k, k in ['finalizers', 'managedFields', 'resourceVersion'] ||
         (k in oldObject.metadata && object.metadata[k] == oldObject.metadata[k])) &&
       oldObject.metadata.all(k, k in ['finalizers', 'managedFields', 'resourceVersion'] || k in object.metadata) &&
       (!has(object.metadata.finalizers) ||
        object.metadata.finalizers.all(f, has(oldObject.metadata.finalizers) && f in oldObject.metadata.finalizers)))
    messageExpression: "'refused: Agent ' + object.metadata.name + ': the dd-run- prefix is reserved for per-request Agents created by the gateway filter (' + request.userInfo.username + '); the only update open to others removes finalizers from an Agent that is being deleted'"
`
	wantControllerSpec = `
failurePolicy: Fail
matchConstraints:
  resourceRules:
    - apiGroups: [api.kagent.dev]
      apiVersions: ["*"]
      operations: [CREATE, UPDATE, DELETE]
      resources: ["*"]
matchConditions:
  - name: kagent-config-writer
    expression: request.userInfo.username in ['system:serviceaccount:kagent:kagent-controller', 'system:serviceaccount:kagent:kagent-tools']
validations:
  - expression: >-
      request.userInfo.username == 'system:serviceaccount:kagent:kagent-controller' &&
      request.resource.resource == 'sandboxtemplates' && request.operation == 'UPDATE' &&
      object.spec == oldObject.spec &&
      object.metadata.all(k, k in ['finalizers', 'managedFields', 'resourceVersion'] ||
        (k in oldObject.metadata && object.metadata[k] == oldObject.metadata[k])) &&
      oldObject.metadata.all(k, k in ['finalizers', 'managedFields', 'resourceVersion'] || k in object.metadata)
    messageExpression: "'refused: ' + request.userInfo.username + ' may not ' + request.operation + ' ' + request.resource.resource + ' ' + request.namespace + '/' + request.name + ' (configuration is written only by the drydock release or the per-request creator)'"
`
	wantCreatorRules = `
- apiGroups: [api.kagent.dev]
  resources: [agents]
  verbs: [create, delete, get, list, watch]
`
	wantCreatorBinding = `
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: drydock-per-request-creator}
subjects:
  - {kind: ServiceAccount, name: orchestration-filter, namespace: kagent}
`
)

var admissionPolicies = []string{controllerPolicy, perRequestPolicy, reservedPolicy}

// allPolicyNames is every policy the release renders, sorted: admissionPolicies and the two cluster-wide
// ones, whose content TestClusterPolicies pins.
func allPolicyNames() []string {
	names := append([]string{ownerNamesPolicy, proxyDeniedPolicy}, admissionPolicies...)
	slices.Sort(names)
	return names
}

// releaseTemplates lists the AgentTemplates the render installs, sorted.
func releaseTemplates(docs []rendered) []string {
	names := []string{}
	for _, d := range ofKind(docs, "AgentTemplate") {
		names = append(names, str(d.obj, "metadata", "name"))
	}
	sort.Strings(names)
	return names
}

// agentNames is the release's agents as their templates name them: a template "<agent>.<level>" is a level
// of an agent, with no Agent of its own.
func agentNames(docs []rendered) []string {
	return slices.DeleteFunc(releaseTemplates(docs), func(n string) bool { return strings.Contains(n, ".") })
}

// wantPolicySpecs is each policy's pinned spec, with the per-request list of templates filled in and no
// private repository listed. A render with the build Harness has the build exception's shape, with the
// templates of the build agents, those on a ".build" ModelConfig, filled in.
func wantPolicySpecs(templates []string, docs []rendered) map[string]any {
	list := func(names []string) string {
		data, err := json.Marshal(names)
		if err != nil {
			panic(err)
		}
		return string(data)
	}
	perRequest := wantPerRequestSpec
	if find(docs, "Harness", buildName) != nil {
		perRequest = strings.Replace(wantPerRequestBuildSpec(), "BUILDERS", list(buildAgentNames(docs)), 1)
	}
	return map[string]any{
		perRequestPolicy: mustParse(strings.Replace(perRequest, templatesListMark, list(templates), 1)),
		reservedPolicy:   mustParse(wantReservedSpec),
		controllerPolicy: mustParse(wantControllerSpec),
	}
}

// admissionObject reports whether d is one of the three cluster-scoped admission policies or their
// bindings from the security templates, the only cluster-scoped objects outside the orchestration
// templates.
func admissionObject(d rendered) bool {
	kind := str(d.obj, "kind")
	return (kind == "ValidatingAdmissionPolicy" || kind == "ValidatingAdmissionPolicyBinding") &&
		d.source == admissionSource && slices.Contains(admissionPolicies, str(d.obj, "metadata", "name"))
}

// withoutAgentScoped drops the two objects that follow the release's agents, the per-request allow-list
// (which names each AgentTemplate) and the Agent quota (which counts them), so a test of an overlay that
// adds an agent can compare the rest unchanged. admissionViolations checks those two against the agents.
func withoutAgentScoped(docs []rendered) []rendered {
	return slices.DeleteFunc(slices.Clone(docs), func(d rendered) bool {
		name := str(d.obj, "metadata", "name")
		return (str(d.obj, "kind") == "ValidatingAdmissionPolicy" && name == perRequestPolicy) ||
			(str(d.obj, "kind") == "ResourceQuota" && name == agentQuota)
	})
}

func namesOf(docs []rendered, kind string) []string {
	var names []string
	for _, d := range ofKind(docs, kind) {
		names = append(names, str(d.obj, "metadata", "name"))
	}
	sort.Strings(names)
	return names
}

// admissionViolations lists how the per-request creator's grant, the three admission policies and the
// Agent quota differ from the pinned objects. bound says the render has the orchestration filter, so
// the creator Role must be bound to it, and only then. ownWorkspace names the agents a test declares with
// workspace: true itself.
func admissionViolations(docs []rendered, bound bool, ownWorkspace ...string) []string {
	var bad []string
	if got := namesOf(docs, "ValidatingAdmissionPolicy"); !slices.Equal(got, allPolicyNames()) {
		bad = append(bad, fmt.Sprintf("ValidatingAdmissionPolicies are %v", got))
	}
	if got := namesOf(docs, "ValidatingAdmissionPolicyBinding"); !slices.Equal(got, allPolicyNames()) {
		bad = append(bad, fmt.Sprintf("ValidatingAdmissionPolicyBindings are %v", got))
	}
	for name, spec := range wantPolicySpecs(workspaceTemplates(docs, ownWorkspace...), docs) {
		policy := find(docs, "ValidatingAdmissionPolicy", name)
		if policy == nil {
			continue
		}
		if !reflect.DeepEqual(object{"name": name}, policy["metadata"]) || !reflect.DeepEqual(spec, policy["spec"]) {
			bad = append(bad, "ValidatingAdmissionPolicy "+name+" differs from the pinned policy")
		}
		binding := find(docs, "ValidatingAdmissionPolicyBinding", name)
		if binding == nil {
			continue
		}
		want := object{"policyName": name, "validationActions": []any{"Deny"}}
		if !reflect.DeepEqual(object{"name": name}, binding["metadata"]) || !reflect.DeepEqual(want, binding["spec"]) {
			bad = append(bad, "ValidatingAdmissionPolicyBinding "+name+" differs from the pinned binding")
		}
	}
	for _, kind := range []string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"} {
		for _, d := range ofKind(docs, kind) {
			if d.source != "" && d.source != admissionSource && !clusterPolicyObject(d) {
				bad = append(bad, kind+" from "+d.source)
			}
		}
	}

	quotas := ofKind(docs, "ResourceQuota")
	wantQuota := object{"hard": object{"count/agents.api.kagent.dev": strconv.Itoa(len(agentNames(docs)) + quotaHeadroom)}}
	switch {
	case len(quotas) != 1:
		bad = append(bad, fmt.Sprintf("%d ResourceQuotas, want 1", len(quotas)))
	case !reflect.DeepEqual(object{"name": agentQuota, "namespace": "kagent"}, quotas[0].obj["metadata"]) ||
		!reflect.DeepEqual(wantQuota, quotas[0].obj["spec"]):
		bad = append(bad, "ResourceQuota differs from the pinned quota")
	}

	role := find(docs, "Role", creatorRole)
	if role == nil || !reflect.DeepEqual(object{"name": creatorRole, "namespace": "kagent"}, role["metadata"]) ||
		!reflect.DeepEqual(mustParse(wantCreatorRules), role["rules"]) {
		bad = append(bad, "Role "+creatorRole+" differs from the pinned rules")
	}
	bindings := ofKind(docs, "RoleBinding")
	switch {
	case !bound && len(bindings) != 0:
		bad = append(bad, "a RoleBinding renders without the orchestration filter")
	case bound && len(bindings) != 1:
		bad = append(bad, fmt.Sprintf("%d RoleBindings, want only %s", len(bindings), creatorRole))
	case bound:
		b := bindings[0].obj
		want, _ := mustParse(wantCreatorBinding).(object)
		if !reflect.DeepEqual(object{"name": creatorRole, "namespace": "kagent"}, b["metadata"]) ||
			!reflect.DeepEqual(want["roleRef"], b["roleRef"]) || !reflect.DeepEqual(want["subjects"], b["subjects"]) {
			bad = append(bad, "RoleBinding "+creatorRole+" differs from the pinned binding")
		}
	}
	return bad
}

func TestPerRequestAdmission(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		args      []string
		bound     bool
		templates []string // every AgentTemplate
		workspace []string // those the per-request policy lists
	}{
		{"defaults", nil, false, []string{"sample"}, []string{"sample"}},
		{"review persona", reviewArgs(), false, []string{"review", "sample"}, []string{"sample"}},
		{"orchestration", orchestrationArgs(), true, []string{"review", "sample"}, []string{"sample"}},
		{"mock orchestration with a decision model", decisionOrchestrationArgs(), true, []string{"review", "sample"}, []string{"sample"}},
		{"orchestration disabled", append(orchestrationArgs(), "--set", "orchestration.enabled=false"), false, []string{"review", "sample"}, []string{"sample"}},
		{"subscription", subscriptionArgs(), false, []string{"sample"}, []string{"sample"}},
		{"no agents", []string{"-f", valuesFile(t, "agents:\n  sample: null\n")}, false, []string{}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			docs := parseDocs(t, renderOK(t, tc.args...))
			require.Equal(t, tc.templates, releaseTemplates(docs))
			assert.Empty(t, admissionViolations(docs, tc.bound))
			list, err := json.Marshal(tc.workspace)
			require.NoError(t, err)
			vars := at(t, named(t, docs, "ValidatingAdmissionPolicy", perRequestPolicy), "spec", "variables")
			assert.Equal(t, mustParse(fmt.Sprintf("[{name: templates, expression: '%s'}, {name: privateRepos, expression: '{}'}, "+
				"{name: harnesses, expression: \"['kagent-default']\"}]", list)), vars)
			assert.Equal(t, strconv.Itoa(len(tc.templates)+quotaHeadroom),
				at(t, named(t, docs, "ResourceQuota", agentQuota), "spec", "hard", "count/agents.api.kagent.dev"))
			for _, b := range ofKind(docs, "RoleBinding") {
				for _, s := range collectStrings(b.obj["subjects"]) {
					assert.NotEqual(t, "drydock-orchestrator", s, "drydock-orchestrator must never hold the creator grant")
				}
			}
		})
	}
}

// workspaceRule is the index of the per-request policy's spec.workspace validation.
const workspaceRule = 7

// mutateExpression returns a mutation that replaces old with new in the first validation of a policy. It
// panics when old is absent, so a mutation can never be a silent no-op.
func mutateExpression(policy, old, repl string) func([]rendered) []rendered {
	return mutateValidation(policy, 0, old, repl)
}

// mutateValidation is mutateExpression for the validation at index.
func mutateValidation(policy string, index int, old, repl string) func([]rendered) []rendered {
	return func(docs []rendered) []rendered {
		s, _ := find(docs, "ValidatingAdmissionPolicy", policy)["spec"].(object)
		vals, _ := s["validations"].([]any)
		v, _ := vals[index].(object)
		expr, _ := v["expression"].(string)
		if !strings.Contains(expr, old) {
			panic("mutation target not found: " + old)
		}
		v["expression"] = strings.Replace(expr, old, repl, 1)
		return docs
	}
}

// mutateCondition replaces old with repl in the first match condition of a policy.
func mutateCondition(policy, old, repl string) func([]rendered) []rendered {
	return func(docs []rendered) []rendered {
		s, _ := find(docs, "ValidatingAdmissionPolicy", policy)["spec"].(object)
		conds, _ := s["matchConditions"].([]any)
		c, _ := conds[0].(object)
		expr, _ := c["expression"].(string)
		if !strings.Contains(expr, old) {
			panic("mutation target not found: " + old)
		}
		c["expression"] = strings.Replace(expr, old, repl, 1)
		return docs
	}
}

func TestAdmissionInvariantsDetectViolations(t *testing.T) {
	t.Parallel()
	good := parseDocs(t, renderOK(t, orchestrationArgs()...))
	require.Empty(t, admissionViolations(good, true))
	require.NotEmpty(t, admissionViolations(good, false), "a bound creator Role must fail the unbound expectation")

	drop := func(kind, name string) func([]rendered) []rendered {
		return func(docs []rendered) []rendered {
			return slices.DeleteFunc(docs, func(d rendered) bool {
				return str(d.obj, "kind") == kind && str(d.obj, "metadata", "name") == name
			})
		}
	}
	spec := func(docs []rendered, kind, name string) object {
		s, _ := find(docs, kind, name)["spec"].(object)
		return s
	}
	tests := []struct {
		name   string
		mutate func(docs []rendered) []rendered
	}{
		{"the per-request policy is dropped", drop("ValidatingAdmissionPolicy", perRequestPolicy)},
		{"the reservation binding is dropped", drop("ValidatingAdmissionPolicyBinding", reservedPolicy)},
		{"the controller policy is dropped", drop("ValidatingAdmissionPolicy", controllerPolicy)},
		{"the quota is dropped", drop("ResourceQuota", agentQuota)},
		{"the creator Role is dropped", drop("Role", creatorRole)},
		{"the creator binding is dropped", drop("RoleBinding", creatorRole)},
		{"a policy fails open", func(docs []rendered) []rendered {
			spec(docs, "ValidatingAdmissionPolicy", perRequestPolicy)["failurePolicy"] = "Ignore"
			return docs
		}},
		{"a binding only warns", func(docs []rendered) []rendered {
			spec(docs, "ValidatingAdmissionPolicyBinding", controllerPolicy)["validationActions"] = []any{"Warn"}
			return docs
		}},
		{"a binding is scoped by a selector", func(docs []rendered) []rendered {
			spec(docs, "ValidatingAdmissionPolicyBinding", reservedPolicy)["matchResources"] = object{"namespaceSelector": object{}}
			return docs
		}},
		{"the template list gains a name", func(docs []rendered) []rendered {
			vars, _ := spec(docs, "ValidatingAdmissionPolicy", perRequestPolicy)["variables"].([]any)
			vars[0] = object{"name": "templates", "expression": `["sample","other"]`}
			return docs
		}},
		{"the template list gains an agent that takes no repository", func(docs []rendered) []rendered {
			vars, _ := spec(docs, "ValidatingAdmissionPolicy", perRequestPolicy)["variables"].([]any)
			vars[0] = object{"name": "templates", "expression": `["review","sample"]`}
			return docs
		}},
		{"the harness list gains a Claude harness", func(docs []rendered) []rendered {
			vars, _ := spec(docs, "ValidatingAdmissionPolicy", perRequestPolicy)["variables"].([]any)
			vars[2] = object{"name": "harnesses", "expression": "['kagent-default', 'claude-default']"}
			return docs
		}},
		{"the private repository list gains an entry", func(docs []rendered) []rendered {
			vars, _ := spec(docs, "ValidatingAdmissionPolicy", perRequestPolicy)["variables"].([]any)
			vars[1] = object{"name": "privateRepos", "expression": `{"https://github.com/example-org/private-repo":"github-read-example"}`}
			return docs
		}},
		{"a listed repository may name another Secret", mutateValidation(perRequestPolicy, workspaceRule,
			"has(r.credentialRef.name) && r.credentialRef.name == variables.privateRepos[r.url] &&", "")},
		{"a listed repository may name another key", mutateValidation(perRequestPolicy, workspaceRule,
			"has(r.credentialRef.key) && r.credentialRef.key == 'authorization'", "true")},
		{"a listed repository may carry optional", mutateValidation(perRequestPolicy, workspaceRule,
			"['name', 'key']", "['name', 'key', 'optional']")},
		{"a listed repository may come without its credential", mutateValidation(perRequestPolicy, workspaceRule,
			"? has(r.credentialRef) &&", "? !has(r.credentialRef) ||")},
		{"an unlisted repository may carry a credential", mutateValidation(perRequestPolicy, workspaceRule,
			": !has(r.credentialRef)", ": true")},
		{"the listed-url condition is gone", mutateValidation(perRequestPolicy, workspaceRule,
			"r.url in variables.privateRepos", "has(r.credentialRef)")},
		{"a repository may carry a credentialProvider", mutateValidation(perRequestPolicy, workspaceRule,
			"'credentialRef']", "'credentialRef', 'credentialProvider']")},
		{"a validation is dropped", func(docs []rendered) []rendered {
			s := spec(docs, "ValidatingAdmissionPolicy", perRequestPolicy)
			vals, _ := s["validations"].([]any)
			s["validations"] = vals[1:]
			return docs
		}},
		{"the snapshot host is any kagent Service", mutateValidation(perRequestPolicy, workspaceRule,
			`drydock-snapshots\\.kagent`, `[a-z-]+\\.kagent`)},
		{"the snapshot url is not anchored at its start", mutateValidation(perRequestPolicy, workspaceRule,
			"'^https://drydock-snapshots", "'https://drydock-snapshots")},
		{"the snapshot url is not anchored at its end", mutateValidation(perRequestPolicy, workspaceRule,
			"[0-9a-f]{40}$') && r.url.endsWith", "[0-9a-f]{40}') && r.url.endsWith")},
		{"the snapshot ref need not be the url's commit", mutateValidation(perRequestPolicy, workspaceRule,
			" && r.url.endsWith('/' + r.ref)", "")},
		{"the creator is another identity", func(docs []rendered) []rendered {
			conds, _ := spec(docs, "ValidatingAdmissionPolicy", perRequestPolicy)["matchConditions"].([]any)
			conds[0] = object{"name": "per-request-creator", "expression": "request.userInfo.username == 'system:serviceaccount:kagent:drydock-orchestrator'"}
			return docs
		}},
		{"the controller rule matches a status subresource", func(docs []rendered) []rendered {
			rules, _ := at2(find(docs, "ValidatingAdmissionPolicy", controllerPolicy), "spec", "matchConstraints", "resourceRules").([]any)
			rule, _ := rules[0].(object)
			rule["resources"] = append(rule["resources"].([]any), "agents/status")
			return docs
		}},
		{"the controller rule narrows to a list of kinds", func(docs []rendered) []rendered {
			rules, _ := at2(find(docs, "ValidatingAdmissionPolicy", controllerPolicy), "spec", "matchConstraints", "resourceRules").([]any)
			rule, _ := rules[0].(object)
			rule["resources"] = []any{"agents", "agenttemplates", "harnesses", "modelconfigs", "modelproviderconfigs",
				"egresspolicies", "remotemcpservers", "sandboxtemplates"}
			return docs
		}},
		{"the controller rule gains an exception", func(docs []rendered) []rendered {
			vals, _ := spec(docs, "ValidatingAdmissionPolicy", controllerPolicy)["validations"].([]any)
			v, _ := vals[0].(object)
			v["expression"] = "request.resource.resource in ['sandboxtemplates', 'agents'] && request.operation == 'UPDATE' && object.spec == oldObject.spec"
			return docs
		}},
		{"the reservation exception drops the deletion requirement", mutateExpression(reservedPolicy, "has(oldObject.metadata.deletionTimestamp) &&", "")},
		{"the reservation exception drops the spec comparison", mutateExpression(reservedPolicy, "object.spec == oldObject.spec &&", "")},
		{"the reservation exception drops the metadata comparison", mutateExpression(reservedPolicy, "object.metadata.all(k, k in ['finalizers', 'managedFields', 'resourceVersion'] ||", "object.metadata.all(k, true ||")},
		{"the reservation exception ignores removed metadata keys", mutateExpression(reservedPolicy, "oldObject.metadata.all(k, k in ['finalizers', 'managedFields', 'resourceVersion'] || k in object.metadata) &&", "")},
		{"the reservation exception also ignores labels", mutateExpression(reservedPolicy, "'resourceVersion'] ||", "'resourceVersion', 'labels'] ||")},
		{"the reservation exception allows adding finalizers", mutateExpression(reservedPolicy, "f in oldObject.metadata.finalizers", "true")},
		{"the reservation exception allows every update", mutateExpression(reservedPolicy, "(request.operation == 'UPDATE' &&", "(request.operation != 'CREATE' ||")},
		{"the controller exception drops the metadata comparison", mutateExpression(controllerPolicy, "object.metadata.all(k, k in ['finalizers', 'managedFields', 'resourceVersion'] ||", "object.metadata.all(k, true ||")},
		{"the controller exception reaches every identity", mutateExpression(controllerPolicy, "request.userInfo.username == 'system:serviceaccount:kagent:kagent-controller' &&", "")},
		{"the controller exception also ignores annotations", mutateExpression(controllerPolicy, "'resourceVersion'] ||", "'resourceVersion', 'annotations'] ||")},
		{"the controller rule stops matching kagent-tools", mutateCondition(controllerPolicy, ", 'system:serviceaccount:kagent:kagent-tools'", "")},
		{"the controller rule stops matching the controller", mutateCondition(controllerPolicy, "'system:serviceaccount:kagent:kagent-controller', ", "")},
		{"the reservation checks the request name", func(docs []rendered) []rendered {
			vals, _ := spec(docs, "ValidatingAdmissionPolicy", reservedPolicy)["validations"].([]any)
			v, _ := vals[0].(object)
			v["expression"] = "!request.name.startsWith('dd-run-')"
			return docs
		}},
		{"the reservation also guards DELETE", func(docs []rendered) []rendered {
			rules, _ := at2(find(docs, "ValidatingAdmissionPolicy", reservedPolicy), "spec", "matchConstraints", "resourceRules").([]any)
			rule, _ := rules[0].(object)
			rule["operations"] = []any{"CREATE", "UPDATE", "DELETE"}
			return docs
		}},
		{"a fourth policy appears", func(docs []rendered) []rendered {
			return append(docs, rendered{obj: object{"kind": "ValidatingAdmissionPolicy", "metadata": object{"name": "extra"}}})
		}},
		{"a policy comes from another template", func(docs []rendered) []rendered {
			for i := range docs {
				if str(docs[i].obj, "kind") == "ValidatingAdmissionPolicy" {
					docs[i].source = "drydock/templates/kagent/agents.yaml"
					break
				}
			}
			return docs
		}},
		{"a policy gains a label", func(docs []rendered) []rendered {
			find(docs, "ValidatingAdmissionPolicy", reservedPolicy)["metadata"] = object{"name": reservedPolicy, "labels": object{"a": "b"}}
			return docs
		}},
		{"the quota is raised", func(docs []rendered) []rendered {
			spec(docs, "ResourceQuota", agentQuota)["hard"] = object{"count/agents.api.kagent.dev": "1000"}
			return docs
		}},
		{"the quota counts another resource", func(docs []rendered) []rendered {
			spec(docs, "ResourceQuota", agentQuota)["hard"] = object{"pods": "26"}
			return docs
		}},
		{"the creator Role gains update", func(docs []rendered) []rendered {
			find(docs, "Role", creatorRole)["rules"] = mustParse("[{apiGroups: [api.kagent.dev], resources: [agents], verbs: [create, delete, get, list, watch, update, patch]}]")
			return docs
		}},
		{"the creator Role gains AgentTemplates", func(docs []rendered) []rendered {
			find(docs, "Role", creatorRole)["rules"] = mustParse("[{apiGroups: [api.kagent.dev], resources: [agents, agenttemplates], verbs: [create, delete, get, list, watch]}]")
			return docs
		}},
		{"the creator grant goes to drydock-orchestrator", func(docs []rendered) []rendered {
			find(docs, "RoleBinding", creatorRole)["subjects"] = mustParse("[{kind: ServiceAccount, name: drydock-orchestrator, namespace: kagent}]")
			return docs
		}},
		{"a second RoleBinding appears", func(docs []rendered) []rendered {
			return append(docs, rendered{obj: object{"kind": "RoleBinding", "metadata": object{"name": "x", "namespace": "kagent"}}})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.NotEmpty(t, admissionViolations(tt.mutate(clone(t, good)), true))
		})
	}
}

// TestPerRequestPrefixIsReserved checks that no release agent and no orchestration route can take a
// dd-run- name, which the admission policies keep for per-request Agents.
func TestPerRequestPrefixIsReserved(t *testing.T) {
	t.Parallel()
	agent := func(name string) string {
		return "agents:\n  " + name + ":\n    harness: kagent\n    models:\n      - use: claude-haiku-5-5\n" +
			"    prompt:\n      text: hello\n"
	}
	for _, tc := range []struct {
		name  string
		args  []string
		field string // the value path the refusal names; empty means the render succeeds
	}{
		{"a release agent named dd-run-", []string{"-f", valuesFile(t, agent("dd-run-0123456789abcdef0123"))}, "invalid propertyName 'dd-run-0123456789abcdef0123'"},
		{"a release agent named dd-run-x", []string{"-f", valuesFile(t, agent("dd-run-x"))}, "invalid propertyName 'dd-run-x'"},
		{"a release agent named dd-runner", []string{"-f", valuesFile(t, agent("dd-runner"))}, ""},
		{"an allowed agent named dd-run-", append(orchestrationArgs(), "--set", "orchestration.allowedAgents={sample,dd-run-0123456789abcdef0123}"), "/orchestration/allowedAgents/1"},
		{"an allowed agent named dd-runner", append(orchestrationArgs(), "--set", "orchestration.allowedAgents={sample,dd-runner}"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, tc.args...)
			if tc.field == "" {
				require.Equal(t, 0, res.exit, res.stderr)
				return
			}
			assert.NotEqual(t, 0, res.exit)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, tc.field)
		})
	}
}
