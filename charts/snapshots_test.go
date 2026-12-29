package charts_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	storeImage = "drydock/snapshot-store:ci"
	storeName  = "drydock-snapshots"
)

func snapshotArgs() []string {
	return append(orchestrationArgs(), "--set", "orchestration.snapshotImage="+storeImage)
}

func decisionSnapshotArgs() []string {
	return append(decisionOrchestrationArgs(), "--set", "orchestration.snapshotImage="+storeImage)
}

// storePod is the store's pod spec under the store's arguments and args.
func storePod(t *testing.T, args ...string) object {
	t.Helper()
	docs := parseDocs(t, renderOK(t, append(snapshotArgs(), args...)...))
	pod, ok := at(t, named(t, docs, "Deployment", storeName), "spec", "template", "spec").(object)
	require.True(t, ok)
	return pod
}

func storeEnv(t *testing.T, pod object) map[string]string {
	t.Helper()
	list, ok := at(t, pod, "containers", 0, "env").([]any)
	require.True(t, ok)
	env := map[string]string{}
	for _, e := range list {
		entry, ok := e.(object)
		require.True(t, ok)
		env[str(entry, "name")] = str(entry, "value")
	}
	return env
}

func TestNoSnapshotStoreWithoutAnImage(t *testing.T) {
	t.Parallel()
	unused := []string{
		"--set", "orchestration.snapshotKeepMinutes=5",
		"--set", "orchestration.snapshotStorageMiB=64",
		"--set", "orchestration.snapshotUploadMinutes=60",
		"--set", "orchestration.snapshotMemoryLimitMiB=768",
	}
	for _, tc := range []struct {
		name      string
		base, add []string
	}{
		{"an empty image", orchestrationArgs(), []string{"--set", "orchestration.snapshotImage="}},
		// A release from before the values carries an orchestration key without them.
		{"a release without the values", orchestrationArgs(), []string{
			"--set", "orchestration.snapshotImage=null", "--set", "orchestration.snapshotKeepMinutes=null",
			"--set", "orchestration.snapshotStorageMiB=null", "--set", "orchestration.snapshotUploadMinutes=null",
			"--set", "orchestration.snapshotMemoryLimitMiB=null",
		}},
		{"the other keys set", orchestrationArgs(), unused},
		{"an image with orchestration off", append(orchestrationArgs(), "--set", "orchestration.enabled=false"),
			append([]string{"--set", "orchestration.snapshotImage=" + storeImage}, unused...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := tc.base[:len(tc.base):len(tc.base)]
			assert.Equal(t, renderOK(t, base...), renderOK(t, append(base, tc.add...)...))
		})
	}
	t.Run("nothing but the admission policy names the store", func(t *testing.T) {
		t.Parallel()
		for _, d := range parseDocs(t, renderOK(t, orchestrationArgs()...)) {
			if d.source == admissionSource {
				continue
			}
			for _, s := range collectStrings(d.obj) {
				assert.NotContains(t, s, storeName, d.source)
				assert.NotContains(t, s, "DRYDOCK_SNAPSHOT", d.source)
				assert.NotContains(t, s, "/snapshots", d.source)
			}
		}
	})
}

func TestSnapshotStoreObjects(t *testing.T) {
	t.Parallel()
	docs := parseDocs(t, renderOK(t, snapshotArgs()...))
	assert.Len(t, docs, len(parseDocs(t, renderOK(t, orchestrationArgs()...)))+4)
	for _, kind := range []string{"ServiceAccount", "Deployment", "Service", "NetworkPolicy"} {
		assert.Equal(t, "kagent", at2(named(t, docs, kind, storeName), "metadata", "namespace"), kind)
	}
	assert.Equal(t, false, named(t, docs, "ServiceAccount", storeName)["automountServiceAccountToken"])
	for _, binding := range append(ofKind(docs, "RoleBinding"), ofKind(docs, "ClusterRoleBinding")...) {
		assert.NotContains(t, collectStrings(binding.obj["subjects"]), storeName, "the store holds no grant")
	}
	assert.Empty(t, ofKind(docs, "Secret"))

	assert.Equal(t, mustParse(`
replicas: 1
strategy: {type: Recreate}
selector:
  matchLabels: {app.kubernetes.io/name: drydock-snapshots}
template:
  metadata:
    labels: {app.kubernetes.io/name: drydock-snapshots}
  spec:
    serviceAccountName: drydock-snapshots
    automountServiceAccountToken: false
    enableServiceLinks: false
    shareProcessNamespace: true
    terminationGracePeriodSeconds: 30
    securityContext:
      runAsNonRoot: true
      runAsUser: 65532
      runAsGroup: 65532
      fsGroup: 65532
      seccompProfile: {type: RuntimeDefault}
    containers:
      - name: snapshot-store
        image: drydock/snapshot-store:ci
        imagePullPolicy: IfNotPresent
        securityContext:
          allowPrivilegeEscalation: false
          readOnlyRootFilesystem: true
          capabilities: {drop: [ALL]}
        ports:
          - {name: https, containerPort: 8443}
          - {name: write, containerPort: 8080}
        env:
          - {name: DRYDOCK_SNAPSHOT_ROOT, value: /var/lib/drydock-snapshots}
          - {name: DRYDOCK_SNAPSHOT_LIMIT_MIB, value: "250"}
          - {name: DRYDOCK_SNAPSHOT_STORAGE_MIB, value: "1024"}
          - {name: DRYDOCK_SNAPSHOT_KEEP_MINUTES, value: "60"}
        readinessProbe:
          httpGet: {path: /readyz, port: write}
          periodSeconds: 2
          timeoutSeconds: 1
          failureThreshold: 2
        resources:
          requests: {cpu: 10m, memory: 32Mi, ephemeral-storage: 64Mi}
          limits: {memory: 1024Mi, ephemeral-storage: 1594Mi}
        volumeMounts:
          - {name: snapshots, mountPath: /var/lib/drydock-snapshots}
          - {name: tls, mountPath: /run/servicedns.podcert.ate.dev, readOnly: true}
    volumes:
      - name: snapshots
        emptyDir: {sizeLimit: 1530Mi}
      - name: tls
        projected:
          sources:
            - podCertificate:
                signerName: servicedns.podcert.ate.dev/identity
                keyType: ECDSAP384
                credentialBundlePath: credential-bundle.pem
`), named(t, docs, "Deployment", storeName)["spec"])

	assert.Equal(t, mustParse(`
type: ClusterIP
selector: {app.kubernetes.io/name: drydock-snapshots}
ports:
  - {name: https, port: 443, targetPort: https}
  - {name: write, port: 8080, targetPort: write}
`), named(t, docs, "Service", storeName)["spec"])

	assert.Equal(t, mustParse(`
podSelector:
  matchLabels: {app.kubernetes.io/name: drydock-snapshots}
policyTypes: [Ingress, Egress]
ingress:
  - from:
      - namespaceSelector:
          matchLabels: {kubernetes.io/metadata.name: ate-system}
        podSelector:
          matchLabels: {app: atenet-egress}
    ports: [{protocol: TCP, port: 8443}]
  - from:
      - podSelector:
          matchLabels: {app.kubernetes.io/name: orchestration-filter}
    ports: [{protocol: TCP, port: 8080}]
egress: []
`), named(t, docs, "NetworkPolicy", storeName)["spec"])
}

func TestSnapshotStoreEdge(t *testing.T) {
	t.Parallel()
	plain := parseDocs(t, renderOK(t, orchestrationArgs()...))
	docs := parseDocs(t, renderOK(t, snapshotArgs()...))

	env := envOf(t, docs)
	assert.Equal(t, "http://drydock-snapshots.kagent.svc.cluster.local:8080", env["DRYDOCK_SNAPSHOT_STORE"])
	assert.Equal(t, "10", env["DRYDOCK_SNAPSHOT_UPLOAD_MINUTES"])
	delete(env, "DRYDOCK_SNAPSHOT_STORE")
	delete(env, "DRYDOCK_SNAPSHOT_UPLOAD_MINUTES")
	assert.Equal(t, envOf(t, plain), env, "a store changes no other variable of the filter")

	rules := func(docs []rendered) []any {
		list, ok := at2(named(t, docs, "HTTPRoute", "orchestration"), "spec", "rules").([]any)
		require.True(t, ok)
		return list
	}
	require.Len(t, rules(plain), 1)
	require.Len(t, rules(docs), 2)
	assert.Equal(t, rules(plain)[0], rules(docs)[0], "the other paths keep their rule, with no timeout")
	assert.Equal(t, mustParse(`
matches:
  - path: {type: Exact, value: /snapshots}
    method: POST
timeouts: {request: 11m}
filters:
  - type: ResponseHeaderModifier
    responseHeaderModifier:
      set: [{name: X-Drydock-Edge, value: agentgateway}]
backendRefs:
  - {name: orchestration-filter, port: 8080}
`), rules(docs)[1])

	logged := func(docs []rendered) string {
		return str(named(t, docs, "AgentgatewayParameters", "orchestration"),
			"spec", "rawConfig", "frontendPolicies", "accessLog", "add", "drydock_path")
	}
	assert.Contains(t, logged(docs), `request.path in ["/mcp","/snapshots"] || `)
	assert.Contains(t, logged(plain), `request.path in ["/mcp"] || `)
	assert.NotContains(t, logged(plain), "/snapshots")
}

func TestSnapshotStoreValues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                         string
		args                         []string
		limit, storage, keep, size   string
		upload, routeTimeout, memory string
	}{
		{name: "the low end", args: []string{
			"--set", "orchestration.maxRepositoryMiB=1", "--set", "orchestration.snapshotStorageMiB=64",
			"--set", "orchestration.snapshotKeepMinutes=5", "--set", "orchestration.snapshotUploadMinutes=1",
			"--set", "orchestration.snapshotMemoryLimitMiB=768",
		}, memory: "768Mi", limit: "1", storage: "64", keep: "5", size: "321Mi", upload: "1", routeTimeout: "2m"},
		{name: "the high end", args: []string{
			"--set", "orchestration.maxRepositoryMiB=102400", "--set", "orchestration.snapshotStorageMiB=102400",
			"--set", "orchestration.snapshotKeepMinutes=1440", "--set", "orchestration.snapshotUploadMinutes=60",
			"--set", "orchestration.snapshotMemoryLimitMiB=16384",
		}, memory: "16384Mi", limit: "102400", storage: "102400", keep: "1440", size: "205056Mi", upload: "60", routeTimeout: "61m"},
		{name: "storage equal to the largest repository", args: []string{"--set", "orchestration.maxRepositoryMiB=1024"},
			memory: "1024Mi", limit: "1024", storage: "1024", keep: "60", size: "2304Mi", upload: "10", routeTimeout: "11m"},
		{name: "a repository limit above the default storage", args: []string{"--set", "orchestration.maxRepositoryMiB=1025"},
			memory: "1024Mi", limit: "1025", storage: "1025", keep: "60", size: "2306Mi", upload: "10", routeTimeout: "11m"},
		{name: "a repository limit above a lowered storage", args: []string{"--set", "orchestration.snapshotStorageMiB=249"},
			memory: "1024Mi", limit: "250", storage: "250", keep: "60", size: "756Mi", upload: "10", routeTimeout: "11m"},
		{name: "storage above the repository limit", args: []string{"--set", "orchestration.snapshotStorageMiB=2048"},
			memory: "1024Mi", limit: "250", storage: "2048", keep: "60", size: "2554Mi", upload: "10", routeTimeout: "11m"},
		{name: "a release without the storage key, its repository limit above the default", args: []string{
			"--set", "orchestration.maxRepositoryMiB=4096", "--set", "orchestration.snapshotStorageMiB=null",
		}, memory: "1024Mi", limit: "4096", storage: "4096", keep: "60", size: "8448Mi", upload: "10", routeTimeout: "11m"},
		{name: "a release without the other values", args: []string{
			"--set", "orchestration.maxRepositoryMiB=null", "--set", "orchestration.snapshotKeepMinutes=null",
			"--set", "orchestration.snapshotStorageMiB=null", "--set", "orchestration.snapshotUploadMinutes=null",
			"--set", "orchestration.snapshotMemoryLimitMiB=null",
		}, memory: "1024Mi", limit: "250", storage: "1024", keep: "60", size: "1530Mi", upload: "10", routeTimeout: "11m"},
		{name: "an image by digest", args: []string{"--set", "orchestration.snapshotImage=registry.test:5000/store@sha256:" + strings.Repeat("a", 64)},
			memory: "1024Mi", limit: "250", storage: "1024", keep: "60", size: "1530Mi", upload: "10", routeTimeout: "11m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			docs := parseDocs(t, renderOK(t, append(snapshotArgs(), tc.args...)...))
			pod, ok := at(t, named(t, docs, "Deployment", storeName), "spec", "template", "spec").(object)
			require.True(t, ok)
			env := storeEnv(t, pod)
			assert.Equal(t, tc.limit, env["DRYDOCK_SNAPSHOT_LIMIT_MIB"])
			assert.Equal(t, tc.storage, env["DRYDOCK_SNAPSHOT_STORAGE_MIB"])
			assert.Equal(t, tc.keep, env["DRYDOCK_SNAPSHOT_KEEP_MINUTES"])
			assert.Equal(t, tc.size, at(t, pod, "volumes", 0, "emptyDir", "sizeLimit"))
			assert.Equal(t, tc.memory, at(t, pod, "containers", 0, "resources", "limits", "memory"))
			assert.Equal(t, tc.upload, envOf(t, docs)["DRYDOCK_SNAPSHOT_UPLOAD_MINUTES"])
			assert.Equal(t, tc.routeTimeout, at(t, named(t, docs, "HTTPRoute", "orchestration"), "spec", "rules", 1, "timeouts", "request"))
		})
	}
	t.Run("the image is the one set", func(t *testing.T) {
		t.Parallel()
		image := "registry.test:5000/store@sha256:" + strings.Repeat("a", 64)
		pod := storePod(t, "--set", "orchestration.snapshotImage="+image)
		assert.Equal(t, image, at(t, pod, "containers", 0, "image"))
	})
}

func TestSnapshotStoreValuesFailClosed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, set, key, value string }{
		{"an image with no version", "--set", "snapshotImage", "drydock/snapshot-store"},
		{"an upper-case image", "--set", "snapshotImage", "Drydock/store:ci"},
		{"an image with a space", "--set", "snapshotImage", "drydock/store:c i"},
		{"a short digest", "--set", "snapshotImage", "drydock/store@sha256:abc"},
		{"an image that is a number", "--set", "snapshotImage", "5"},
		{"keep below the range", "--set", "snapshotKeepMinutes", "4"},
		{"keep above the range", "--set", "snapshotKeepMinutes", "1441"},
		{"keep as a fraction", "--set", "snapshotKeepMinutes", "5.5"},
		{"keep as a text", "--set-string", "snapshotKeepMinutes", "60"},
		{"storage below the range", "--set", "snapshotStorageMiB", "63"},
		{"storage above the range", "--set", "snapshotStorageMiB", "102401"},
		{"storage as a fraction", "--set", "snapshotStorageMiB", "1024.5"},
		{"storage as a text", "--set-string", "snapshotStorageMiB", "1024"},
		{"upload below the range", "--set", "snapshotUploadMinutes", "0"},
		{"upload above the range", "--set", "snapshotUploadMinutes", "61"},
		{"upload as a fraction", "--set", "snapshotUploadMinutes", "1.5"},
		{"upload as a text", "--set-string", "snapshotUploadMinutes", "10"},
		{"memory below the range", "--set", "snapshotMemoryLimitMiB", "767"},
		{"memory above the range", "--set", "snapshotMemoryLimitMiB", "16385"},
		{"memory as a fraction", "--set", "snapshotMemoryLimitMiB", "1024.5"},
		{"memory as a text", "--set-string", "snapshotMemoryLimitMiB", "1024"},
		{"memory with a unit", "--set", "snapshotMemoryLimitMiB", "1Gi"},
		{"an unknown key", "--set", "snapshotPort", "8080"},
	} {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, append(snapshotArgs(), tc.set, "orchestration."+tc.key+"="+tc.value)...)
			assert.NotZero(t, res.exit)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, tc.key)
		})
	}
}

// TestSnapshotURLAdmission judges repository entries by the rendered policy. The test has no CEL, so it
// requires the expression's condition on url and ref as text, (github url, or snapshot url that ends in the
// ref) and a full ref, takes the patterns from it and joins them the same way, with a credential only for a
// listed url. The cases are those of the server-side dry runs that the rule was first tried with.
func TestSnapshotURLAdmission(t *testing.T) {
	t.Parallel()
	docs := parseDocs(t, renderOK(t, append(append(orchestrationArgs(), oneCaller()...),
		privateList(t, object{privateRepo: object{"secretName": privateSecret}})...)...))
	expr, ok := at(t, named(t, docs, "ValidatingAdmissionPolicy", perRequestPolicy), "spec", "validations", workspaceRule, "expression").(string)
	require.True(t, ok)
	found := regexp.MustCompile(`&&\s+\(r\.url\.matches\('([^']+)'\)\s+\|\|\s+` +
		`\(r\.url\.matches\('([^']+)'\) && r\.url\.endsWith\('/' \+ r\.ref\)\)\)\s+&&\s+` +
		`r\.ref\.matches\('([^']+)'\)\s+&&`).FindStringSubmatch(expr)
	require.Len(t, found, 4, "the condition on url and ref changed: %s", expr)
	pattern := func(cel string) *regexp.Regexp { return regexp.MustCompile(strings.ReplaceAll(cel, `\\`, `\`)) }
	urls, ref := []*regexp.Regexp{pattern(found[1]), pattern(found[2])}, pattern(found[3])
	require.Contains(t, expr, ": !has(r.credentialRef)")
	listed := mustParse(strings.Trim(privateReposExpression(t, docs), "'"))

	const (
		commit      = "90e435c42d21b363c29b80363048f0c1998cbb42"
		other       = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"
		fingerprint = "0123456789abcdef"
		host        = "https://drydock-snapshots.kagent.svc"
		path        = "/" + fingerprint + "/" + commit
	)
	for _, tc := range []struct {
		name, url, ref string
		credential     bool
		admitted       bool
	}{
		{name: "a snapshot url, ref its last segment", url: host + path, ref: commit, admitted: true},
		{name: "a public repository", url: "https://github.com/octocat/Hello-World", ref: other, admitted: true},
		{name: "the controller's host", url: "https://kagent-controller.kagent.svc" + path, ref: commit},
		{name: "a port", url: host + ":8443" + path, ref: commit},
		{name: "a suffix on the host", url: host + ".example.com" + path, ref: commit},
		{name: "the full cluster name", url: host + ".cluster.local" + path, ref: commit},
		{name: "another namespace", url: "https://drydock-snapshots.default.svc" + path, ref: commit},
		{name: "a longer service name", url: "https://x-drydock-snapshots.kagent.svc" + path, ref: commit},
		{name: "plain http", url: "http://drydock-snapshots.kagent.svc" + path, ref: commit},
		{name: "another scheme before the url", url: "x" + host + path, ref: commit},
		{name: "a trailing slash", url: host + path + "/", ref: commit},
		{name: "upper-case hex", url: host + "/" + fingerprint + "/" + strings.ToUpper(commit), ref: commit},
		{name: "a ref that is not the last segment", url: host + path, ref: other},
		{name: "a 64-hex ref", url: host + path, ref: strings.Repeat("0", 64)},
		{name: "a branch as ref", url: host + path, ref: "snapshot"},
		{name: "a credentialRef", url: host + path, ref: commit, credential: true},
		{name: "a third path segment", url: host + path + "/" + commit, ref: commit},
		{name: "dots in the path", url: host + "/" + fingerprint + "/../" + fingerprint + "/" + commit, ref: commit},
		{name: "a 15-hex fingerprint", url: host + "/" + fingerprint[1:] + "/" + commit, ref: commit},
		{name: "a 17-hex fingerprint", url: host + "/0" + path[1:], ref: commit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			list, ok := listed.(object)
			require.True(t, ok)
			_, isListed := list[tc.url]
			admitted := (urls[0].MatchString(tc.url) || (urls[1].MatchString(tc.url) && strings.HasSuffix(tc.url, "/"+tc.ref))) &&
				ref.MatchString(tc.ref) && tc.credential == isListed
			assert.Equal(t, tc.admitted, admitted)
		})
	}
}
