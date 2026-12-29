package charts_test

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tokenMounters are the Deployments that call the Kubernetes API, so they mount their ServiceAccount token.
// The orchestration filter reviews each caller's token there.
var tokenMounters = []string{"kagent/orchestration-filter"}

// restrictedVolumes are the volume types the restricted Pod Security Standard allows.
var restrictedVolumes = []string{
	"configMap", "csi", "downwardAPI", "emptyDir", "ephemeral", "persistentVolumeClaim", "projected", "secret",
}

// podViolations lists how a Deployment's pod falls short of the restricted Pod Security Standard and of
// drydock's own rules: bounded memory and disk, no service links, and no ServiceAccount token unless the pod
// calls the Kubernetes API.
func podViolations(deployment object) []string {
	id := str(deployment, "metadata", "namespace") + "/" + str(deployment, "metadata", "name")
	var bad []string
	report := func(format string, args ...any) {
		bad = append(bad, id+": "+fmt.Sprintf(format, args...))
	}
	pod, ok := at2(deployment, "spec", "template", "spec").(object)
	if !ok {
		report("no pod spec")
		return bad
	}

	for _, field := range []string{"hostNetwork", "hostPID", "hostIPC"} {
		if v, set := pod[field]; set && v != false {
			report("%s is %v", field, v)
		}
	}
	if pod["enableServiceLinks"] != false {
		report("enableServiceLinks is not false")
	}
	mounts := slices.Contains(tokenMounters, id)
	if !mounts && pod["automountServiceAccountToken"] != false {
		report("automountServiceAccountToken is not false")
	}
	volumes, _ := pod["volumes"].([]any)
	for _, entry := range volumes {
		volume, _ := entry.(object)
		for _, kind := range slices.Sorted(maps.Keys(volume)) {
			if kind != "name" && !slices.Contains(restrictedVolumes, kind) {
				report("volume %v is a %s volume", volume["name"], kind)
			}
		}
		sources, _ := at2(volume, "projected", "sources").([]any)
		for _, source := range sources {
			if !mounts && at2(source, "serviceAccountToken") != nil {
				report("volume %v projects a ServiceAccount token", volume["name"])
			}
		}
	}

	containers, _ := pod["containers"].([]any)
	if len(containers) == 0 {
		report("no container")
	}
	initContainers, _ := pod["initContainers"].([]any)
	for _, entry := range slices.Concat(initContainers, containers) {
		c, _ := entry.(object)
		name := str(c, "name")
		// What the container runs with: its own setting, or else the pod's.
		effective := func(path ...string) any {
			full := append([]string{"securityContext"}, path...)
			if v := at2(c, full...); v != nil {
				return v
			}
			return at2(pod, full...)
		}
		if effective("runAsNonRoot") != true {
			report("container %s does not set runAsNonRoot", name)
		}
		if user := effective("runAsUser"); user != nil && fmt.Sprint(user) == "0" {
			report("container %s runs as user 0", name)
		}
		if effective("seccompProfile", "type") != "RuntimeDefault" {
			report("container %s: seccompProfile is not RuntimeDefault", name)
		}
		if at2(c, "securityContext", "privileged") == true {
			report("container %s is privileged", name)
		}
		if at2(c, "securityContext", "allowPrivilegeEscalation") != false {
			report("container %s: allowPrivilegeEscalation is not false", name)
		}
		if at2(c, "securityContext", "readOnlyRootFilesystem") != true {
			report("container %s: the root filesystem is not read-only", name)
		}
		drop, _ := at2(c, "securityContext", "capabilities", "drop").([]any)
		if !slices.Contains(drop, any("ALL")) {
			report("container %s does not drop ALL capabilities", name)
		}
		if add, _ := at2(c, "securityContext", "capabilities", "add").([]any); len(add) > 0 {
			report("container %s adds capabilities", name)
		}
		for _, resource := range []string{"memory", "ephemeral-storage"} {
			if v := at2(c, "resources", "limits", resource); v == nil || v == "" {
				report("container %s has no %s limit", name, resource)
			}
		}
		ports, _ := c["ports"].([]any)
		for _, port := range ports {
			if at2(port, "hostPort") != nil {
				report("container %s takes a port on the node", name)
			}
		}
	}
	return bad
}

// chartDeployments are the Deployments of the fullest render: the mock, orchestration, the snapshot store and
// subscription mode.
func chartDeployments(t *testing.T) []rendered {
	t.Helper()
	docs := parseDocs(t, renderOK(t, append(decisionSnapshotArgs(), subscriptionArgs()...)...))
	deployments := ofKind(docs, "Deployment")
	var names []string
	for _, d := range deployments {
		names = append(names, str(d.obj, "metadata", "name"))
	}
	require.Subset(t, names, []string{"mock-llm", "orchestration-filter", storeName}, "this render no longer has every Deployment")
	return deployments
}

// Every Deployment the chart renders is checked, one added later included.
func TestPodsMeetRestricted(t *testing.T) {
	t.Parallel()
	for _, d := range chartDeployments(t) {
		t.Run(str(d.obj, "metadata", "name"), func(t *testing.T) {
			t.Parallel()
			assert.Empty(t, podViolations(d.obj))
		})
	}
}

func podSpec(t *testing.T, deployment object) object {
	t.Helper()
	pod, ok := at(t, deployment, "spec", "template", "spec").(object)
	require.True(t, ok)
	return pod
}

func firstContainer(t *testing.T, deployment object) object {
	t.Helper()
	c, ok := at(t, podSpec(t, deployment), "containers", 0).(object)
	require.True(t, ok)
	return c
}

// remove deletes the field at path under m and reports whether it was there.
func remove(m object, path ...string) bool {
	parent, ok := at2(m, path[:len(path)-1]...).(object)
	if !ok {
		return false
	}
	_, found := parent[path[len(path)-1]]
	delete(parent, path[len(path)-1])
	return found
}

// set puts value at path under m, making the objects on the way.
func set(m object, value any, path ...string) {
	for _, key := range path[:len(path)-1] {
		next, ok := m[key].(object)
		if !ok {
			next = object{}
			m[key] = next
		}
		m = next
	}
	m[path[len(path)-1]] = value
}

// The checker is shown each Deployment with one thing wrong at a time, and must name it.
func TestPodsMeetRestrictedDetectsViolations(t *testing.T) {
	t.Parallel()
	good := chartDeployments(t)

	// Each field the chart sets for the rules, taken away from wherever it is set.
	removals := []struct {
		name      string
		pod       []string
		container []string
		want      string
	}{
		{name: "enableServiceLinks", pod: []string{"enableServiceLinks"}, want: "enableServiceLinks is not false"},
		{name: "automountServiceAccountToken", pod: []string{"automountServiceAccountToken"}, want: "automountServiceAccountToken is not false"},
		{
			name: "runAsNonRoot", pod: []string{"securityContext", "runAsNonRoot"},
			container: []string{"securityContext", "runAsNonRoot"}, want: "does not set runAsNonRoot",
		},
		{
			name: "seccompProfile", pod: []string{"securityContext", "seccompProfile"},
			container: []string{"securityContext", "seccompProfile"}, want: "seccompProfile is not RuntimeDefault",
		},
		{name: "allowPrivilegeEscalation", container: []string{"securityContext", "allowPrivilegeEscalation"}, want: "allowPrivilegeEscalation is not false"},
		{name: "capabilities.drop", container: []string{"securityContext", "capabilities", "drop"}, want: "does not drop ALL capabilities"},
		{name: "readOnlyRootFilesystem", container: []string{"securityContext", "readOnlyRootFilesystem"}, want: "the root filesystem is not read-only"},
		{name: "the memory limit", container: []string{"resources", "limits", "memory"}, want: "has no memory limit"},
		{name: "the ephemeral-storage limit", container: []string{"resources", "limits", "ephemeral-storage"}, want: "has no ephemeral-storage limit"},
	}

	additions := []struct {
		name string
		add  func(pod, container object)
		want string
		// tokenAllowed is true for the one thing that a Deployment in tokenMounters may do.
		tokenAllowed bool
	}{
		{name: "an added capability", want: "adds capabilities", add: func(_, c object) {
			set(c, []any{"NET_ADMIN"}, "securityContext", "capabilities", "add")
		}},
		{name: "a privileged container", want: "is privileged", add: func(_, c object) {
			set(c, true, "securityContext", "privileged")
		}},
		{name: "a container that runs as root", want: "runs as user 0", add: func(_, c object) {
			set(c, 0, "securityContext", "runAsUser")
		}},
		{name: "a container that turns runAsNonRoot off", want: "does not set runAsNonRoot", add: func(_, c object) {
			set(c, false, "securityContext", "runAsNonRoot")
		}},
		{name: "a container that takes seccomp off", want: "seccompProfile is not RuntimeDefault", add: func(_, c object) {
			set(c, "Unconfined", "securityContext", "seccompProfile", "type")
		}},
		{name: "hostNetwork", want: "hostNetwork is true", add: func(pod, _ object) {
			pod["hostNetwork"] = true
		}},
		{name: "hostPID", want: "hostPID is true", add: func(pod, _ object) {
			pod["hostPID"] = true
		}},
		{name: "hostIPC", want: "hostIPC is true", add: func(pod, _ object) {
			pod["hostIPC"] = true
		}},
		{name: "a port on the node", want: "takes a port on the node", add: func(_, c object) {
			set(c["ports"].([]any)[0].(object), 8080, "hostPort")
		}},
		{name: "a hostPath volume", want: "volume node is a hostPath volume", add: func(pod, _ object) {
			volumes, _ := pod["volumes"].([]any)
			pod["volumes"] = append(volumes, mustParse(`{name: node, hostPath: {path: /}}`))
		}},
		{name: "a projected ServiceAccount token", want: "volume token projects a ServiceAccount token", tokenAllowed: true, add: func(pod, _ object) {
			volumes, _ := pod["volumes"].([]any)
			pod["volumes"] = append(volumes, mustParse(`{name: token, projected: {sources: [{serviceAccountToken: {path: t}}]}}`))
		}},
		{name: "a mounted ServiceAccount token", want: "automountServiceAccountToken is not false", tokenAllowed: true, add: func(pod, _ object) {
			pod["automountServiceAccountToken"] = true
		}},
	}

	for _, deployment := range good {
		name := str(deployment.obj, "metadata", "name")
		require.Empty(t, podViolations(deployment.obj), name)
		mounts := slices.Contains(tokenMounters, str(deployment.obj, "metadata", "namespace")+"/"+name)

		for _, tc := range removals {
			t.Run(name+" without "+tc.name, func(t *testing.T) {
				t.Parallel()
				d := clone(t, []rendered{deployment})[0].obj
				found := tc.pod != nil && remove(podSpec(t, d), tc.pod...)
				if tc.container != nil && remove(firstContainer(t, d), tc.container...) {
					found = true
				}
				if !found {
					require.True(t, mounts && tc.name == "automountServiceAccountToken", "the chart no longer sets this field")
					return
				}
				got := podViolations(d)
				require.Len(t, got, 1)
				assert.Contains(t, got[0], tc.want)
			})
		}
		for _, tc := range additions {
			t.Run(name+" with "+tc.name, func(t *testing.T) {
				t.Parallel()
				d := clone(t, []rendered{deployment})[0].obj
				tc.add(podSpec(t, d), firstContainer(t, d))
				got := podViolations(d)
				if tc.tokenAllowed && mounts {
					assert.Empty(t, got)
					return
				}
				require.Len(t, got, 1)
				assert.Contains(t, got[0], tc.want)
			})
		}
		// A second container and an init container are held to the same rules as the first.
		for _, list := range []string{"containers", "initContainers"} {
			t.Run(name+" with a bare entry in "+list, func(t *testing.T) {
				t.Parallel()
				d := clone(t, []rendered{deployment})[0].obj
				pod := podSpec(t, d)
				entries, _ := pod[list].([]any)
				pod[list] = append(entries, object{"name": "extra", "image": "example"})
				got := strings.Join(podViolations(d), "\n")
				for _, want := range []string{
					"container extra: allowPrivilegeEscalation is not false",
					"container extra does not drop ALL capabilities",
					"container extra: the root filesystem is not read-only",
					"container extra has no memory limit",
					"container extra has no ephemeral-storage limit",
				} {
					assert.Contains(t, got, want)
				}
			})
		}
	}

	t.Run("a new Deployment with no settings", func(t *testing.T) {
		t.Parallel()
		bare, ok := mustParse(`
kind: Deployment
metadata: {name: new, namespace: kagent}
spec: {template: {spec: {containers: [{name: new, image: example}]}}}
`).(object)
		require.True(t, ok)
		assert.ElementsMatch(t, []string{
			"kagent/new: enableServiceLinks is not false",
			"kagent/new: automountServiceAccountToken is not false",
			"kagent/new: container new does not set runAsNonRoot",
			"kagent/new: container new: seccompProfile is not RuntimeDefault",
			"kagent/new: container new: allowPrivilegeEscalation is not false",
			"kagent/new: container new: the root filesystem is not read-only",
			"kagent/new: container new does not drop ALL capabilities",
			"kagent/new: container new has no memory limit",
			"kagent/new: container new has no ephemeral-storage limit",
		}, podViolations(bare))
	})
}

// mebibytes reads a size the chart renders, such as 1530Mi.
func mebibytes(t *testing.T, v any) int {
	t.Helper()
	text, ok := v.(string)
	require.True(t, ok, "%v is not a size", v)
	number, ok := strings.CutSuffix(text, "Mi")
	require.True(t, ok, "%q is not in Mi", text)
	n, err := strconv.Atoi(number)
	require.NoError(t, err)
	return n
}

// When every container of a pod has an ephemeral-storage limit, a disk-backed emptyDir counts against their
// sum, so a limit under the volume's size would evict the store for filling the volume it may fill. The limit
// is the volume's size and 64 MiB more. The volume follows the storage, the largest repository and 256 MiB.
func TestStoreEphemeralLimitCoversItsVolume(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, storage, memory, repository, limit string }{
		{"the low ends", "64", "768", "1", "385Mi"},
		{"the defaults", "1024", "1024", "250", "1594Mi"},
		{"the high ends", "102400", "16384", "102400", "205120Mi"},
		{"a repository limit far above the storage and the memory", "1024", "768", "4096", "8512Mi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pod := storePod(t,
				"--set", "orchestration.snapshotStorageMiB="+tc.storage,
				"--set", "orchestration.snapshotMemoryLimitMiB="+tc.memory,
				"--set", "orchestration.maxRepositoryMiB="+tc.repository)
			volume := at(t, pod, "volumes", 0, "emptyDir", "sizeLimit")
			limit := at(t, pod, "containers", 0, "resources", "limits", "ephemeral-storage")
			assert.GreaterOrEqual(t, mebibytes(t, limit), mebibytes(t, volume))
			assert.Equal(t, tc.limit, limit)
		})
	}
}

// The ephemeral-storage settings: each default, each end of each range, and a release or a values file without
// the key. The store's limit has no key of its own.
func TestEphemeralStorageSettings(t *testing.T) {
	t.Parallel()
	const (
		mockKey   = "mock.ephemeralStorageLimitMiB"
		filterKey = "orchestration.filter.ephemeralStorageLimitMiB"
	)
	for _, tc := range []struct {
		name, deployment string
		args             []string
		request, limit   string
	}{
		{"the mock's default", "mock-llm", nil, "16Mi", "64Mi"},
		{"the mock's low end", "mock-llm", []string{"--set-json", mockKey + "=16"}, "16Mi", "16Mi"},
		{"the mock's high end", "mock-llm", []string{"--set-json", mockKey + "=1024"}, "16Mi", "1024Mi"},
		{"the mock without the key", "mock-llm", []string{"--set", mockKey + "=null"}, "16Mi", "64Mi"},
		{"no mock object", "mock-llm", []string{"--set", "mock=null"}, "16Mi", "64Mi"},
		{"the filter's default", "orchestration-filter", nil, "32Mi", "256Mi"},
		{"the filter's low end", "orchestration-filter", []string{"--set-json", filterKey + "=64"}, "32Mi", "64Mi"},
		{"the filter's high end", "orchestration-filter", []string{"--set-json", filterKey + "=4096"}, "32Mi", "4096Mi"},
		// A release from before the key carries an orchestration key without it.
		{"the filter without the key", "orchestration-filter", []string{"--set", filterKey + "=null"}, "32Mi", "256Mi"},
		{"no filter object", "orchestration-filter", []string{"--set", "orchestration.filter=null"}, "32Mi", "256Mi"},
		{"the store's default", storeName, nil, "64Mi", "1594Mi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			docs := parseDocs(t, renderOK(t, append(decisionSnapshotArgs(), tc.args...)...))
			c := firstContainer(t, named(t, docs, "Deployment", tc.deployment))
			assert.Equal(t, tc.request, at(t, c, "resources", "requests", "ephemeral-storage"))
			assert.Equal(t, tc.limit, at(t, c, "resources", "limits", "ephemeral-storage"))
		})
	}

	type refusal struct{ name, key, value string }
	var refused []refusal
	for _, k := range []struct{ key, below, above, def string }{
		{mockKey, "15", "1025", "64"},
		{filterKey, "63", "4097", "256"},
	} {
		refused = append(
			refused,
			refusal{k.key + " below the range", k.key, k.below},
			refusal{k.key + " above the range", k.key, k.above},
			refusal{k.key + " as a text", k.key, `"` + k.def + `"`},
			refusal{k.key + " as a fraction", k.key, k.def + ".5"},
		)
	}
	for _, tc := range refused {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, append(decisionSnapshotArgs(), "--set-json", tc.key+"="+tc.value)...)
			assert.NotZero(t, res.exit)
			assert.Empty(t, res.stdout)
			// The schema knows the key and stops the value there, not the key as unknown.
			assert.Contains(t, res.stderr, "at '/"+strings.ReplaceAll(tc.key, ".", "/")+"':")
		})
	}
}
