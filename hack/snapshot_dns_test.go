package hack_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	snapshotDNSLine = "rewrite name exact drydock-snapshots.kagent.svc drydock-snapshots.kagent.svc.cluster.local"
	// kindCorefile is the Corefile a kind cluster starts with.
	kindCorefile = `.:53 {
    errors
    health {
       lameduck 5s
    }
    ready
    kubernetes cluster.local in-addr.arpa ip6.arpa {
       pods insecure
       fallthrough in-addr.arpa ip6.arpa
       ttl 30
    }
    prometheus :9153
    forward . /etc/resolv.conf {
       max_concurrent 1000
    }
    cache 30
    loop
    reload
    loadbalance
}
`
)

// corefileWithLine is kindCorefile once the store's line is in it.
var corefileWithLine = strings.Replace(kindCorefile, "    ready\n", "    ready\n    "+snapshotDNSLine+"\n", 1)

// corednsConfigMap is what `kubectl get configmap coredns -o json` prints for corefile.
func corednsConfigMap(t *testing.T, corefile string) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "coredns", "namespace": "kube-system", "resourceVersion": "4711"},
		"data":     map[string]any{"Corefile": corefile},
	})
	require.NoError(t, err)
	return string(data)
}

type replacedConfigMap struct {
	Metadata struct {
		ResourceVersion string `json:"resourceVersion"`
	} `json:"metadata"`
	Data map[string]string `json:"data"`
}

// replaced is the ConfigMap the script handed to kubectl replace, and false when it wrote none.
func replaced(t *testing.T, f *fixture) (replacedConfigMap, bool) {
	t.Helper()
	var cm replacedConfigMap
	data, err := os.ReadFile(filepath.Join(f.rec, "coredns.replaced"))
	if errors.Is(err, os.ErrNotExist) {
		return cm, false
	}
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &cm))
	return cm, true
}

// writeVerbs are the kubectl calls that write to kube-system.
func corednsWrites(t *testing.T, f *fixture) []string {
	t.Helper()
	var writes []string
	for _, c := range f.callsTo(t, "kubectl") {
		if !strings.Contains(c, "\tkube-system\t") {
			continue
		}
		for _, verb := range []string{"replace", "apply", "patch", "create", "delete", "edit", "rollout"} {
			if strings.Contains(c, "\t"+verb+"\t") {
				writes = append(writes, c)
			}
		}
	}
	return writes
}

func requireNothingBuiltOrInstalled(t *testing.T, f *fixture) {
	t.Helper()
	assert.Empty(t, f.callsTo(t, "docker"), "nothing is built")
	assert.False(t, slices.ContainsFunc(f.callsTo(t, "helm"), func(c string) bool { return strings.HasPrefix(c, "helm\tupgrade") }))
	assert.NotContains(t, strings.Join(f.callsTo(t, "kubectl"), "\n"), "create\tsecret")
}

func TestLocalGatewaySnapshotDNS(t *testing.T) {
	t.Parallel()
	shellCorefile := ".:53 {\n\tready\n\t# `touch pwned` ; $(touch pwned)\n\tlog . \"$(touch pwned); `touch pwned` & {$HOME} \\n *\"\n\treload 10s\n}\n" +
		"example.org:53 {\n\tready\n\tforward . 192.0.2.1\n}\n"
	for _, tc := range []struct {
		name     string
		corefile string
		want     string // the Corefile written
	}{
		{name: "kind's own Corefile", corefile: kindCorefile, want: corefileWithLine},
		{name: "shell syntax is data", corefile: shellCorefile,
			want: strings.Replace(shellCorefile, "\tready\n", "\tready\n\t"+snapshotDNSLine+"\n", 1)},
		{name: "a comment naming the store is not a line", corefile: "# drydock-snapshots.kagent.svc\n" + kindCorefile,
			want: "# drydock-snapshots.kagent.svc\n" + corefileWithLine},
		{name: "a commented line is not the line", corefile: strings.Replace(kindCorefile, "ready\n", "ready\n    # "+snapshotDNSLine+"\n", 1),
			want: strings.Replace(corefileWithLine, snapshotDNSLine+"\n", snapshotDNSLine+"\n    # "+snapshotDNSLine+"\n", 1)},
	} {
		t.Run("added: "+tc.name, func(t *testing.T) {
			t.Parallel()
			f := localGatewayFixture(t)
			f.write(t, "coredns.json", corednsConfigMap(t, tc.corefile))
			res := f.run(t, "local-gateway.sh", nil, "LG_COREDNS="+filepath.Join(f.root, "coredns.json"))
			require.Equal(t, 0, res.code, res.stderr)
			cm, wrote := replaced(t, f)
			require.True(t, wrote)
			assert.Equal(t, tc.want, cm.Data["Corefile"])
			assert.Equal(t, "4711", cm.Metadata.ResourceVersion, "the write is bound to the version that was read")
			assert.Equal(t, []string{"kubectl\t-n\tkube-system\treplace\t-f\t-"}, corednsWrites(t, f), "one write, no restart")
			assert.Contains(t, res.stderr, "added to kube-system/coredns: "+snapshotDNSLine+" (CoreDNS's reload plugin takes it within about a minute; no restart)")
			assert.NoFileExists(t, filepath.Join(f.root, "pwned"))
		})
	}

	t.Run("there already: nothing is written", func(t *testing.T) {
		t.Parallel()
		f := localGatewayFixture(t)
		f.write(t, "coredns.json", corednsConfigMap(t, corefileWithLine))
		res := f.run(t, "local-gateway.sh", nil, "LG_COREDNS="+filepath.Join(f.root, "coredns.json"))
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "kube-system/coredns already has the snapshot store's DNS line")
		assert.Empty(t, corednsWrites(t, f))
	})

	const other = "another line of the Corefile already names drydock-snapshots.kagent.svc"
	with := func(old, repl string) string { return strings.Replace(kindCorefile, old, repl, 1) }
	for _, tc := range []struct {
		name     string
		corefile string
		want     string
	}{
		{name: "a different rewrite", corefile: with("loop", "rewrite name exact drydock-snapshots.kagent.svc elsewhere.example"), want: other},
		{name: "a different rewrite beside the line", corefile: strings.Replace(corefileWithLine, "loop", "rewrite stop name DryDock-Snapshots.kagent.svc. x.example", 1), want: other},
		{name: "a rewrite block", corefile: with("loop", "rewrite stop {\n name exact drydock-snapshots.kagent.svc x.example\n }"), want: other},
		{name: "a hosts entry", corefile: with("loop", "hosts {\n 192.0.2.1 drydock-snapshots.kagent.svc\n }"), want: other},
		{name: "the line in another block", corefile: kindCorefile + "example.org:53 {\n    " + snapshotDNSLine + "\n}\n", want: other},
		{name: "no ready", corefile: with("    ready\n", ""), want: "does not have exactly one 'ready' line"},
		{name: "two ready", corefile: with("loop", "ready"), want: "does not have exactly one 'ready' line"},
		{name: "ready only in a nested block", corefile: with("    ready\n", "    x {\n ready\n }\n"), want: "does not have exactly one 'ready' line"},
		{name: "ready only in another block", corefile: with("    ready\n", "") + "example.org:53 {\n ready\n}\n", want: "does not have exactly one 'ready' line"},
		{name: "no reload", corefile: with("    reload\n", ""), want: "has no 'reload'"},
		{name: "no .:53 block", corefile: with(".:53 {", ". {"), want: "does not have exactly one '.:53 {' block"},
		{name: "two .:53 blocks", corefile: kindCorefile + kindCorefile, want: "does not have exactly one '.:53 {' block"},
		{name: "a block left open", corefile: strings.TrimSuffix(kindCorefile, "}\n"), want: "braces of the Corefile do not balance"},
		{name: "a stray closing brace", corefile: "}\n" + kindCorefile + "x {\n", want: "braces of the Corefile do not balance"},
		{name: "a huge Corefile", corefile: kindCorefile + strings.Repeat("# filler\n", 8000), want: "is over 65536 bytes"},
	} {
		t.Run("refused: "+tc.name, func(t *testing.T) {
			t.Parallel()
			f := localGatewayFixture(t)
			f.write(t, "coredns.json", corednsConfigMap(t, tc.corefile))
			res := f.run(t, "local-gateway.sh", nil, "LG_COREDNS="+filepath.Join(f.root, "coredns.json"))
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.Contains(t, res.stderr, "nothing was changed")
			assert.Empty(t, corednsWrites(t, f))
			requireNothingBuiltOrInstalled(t, f)
		})
	}

	for _, tc := range []struct{ name, answer, want string }{
		{name: "no Corefile", answer: `{"metadata":{"resourceVersion":"1"},"data":{}}`, want: "the ConfigMap has no Corefile; nothing was changed"},
		{name: "an answer that is not JSON", answer: "not json", want: "could not read ConfigMap kube-system/coredns; nothing was changed"},
		{name: "no ConfigMap", want: "could not read ConfigMap kube-system/coredns; nothing was changed"},
	} {
		t.Run("refused: "+tc.name, func(t *testing.T) {
			t.Parallel()
			f := localGatewayFixture(t)
			if tc.answer != "" {
				f.write(t, "coredns.json", tc.answer)
			}
			res := f.run(t, "local-gateway.sh", nil, "LG_COREDNS="+filepath.Join(f.root, "coredns.json"))
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.Empty(t, corednsWrites(t, f))
			requireNothingBuiltOrInstalled(t, f)
		})
	}

	t.Run("a conflict on the write stops the run, with no retry", func(t *testing.T) {
		t.Parallel()
		f := localGatewayFixture(t)
		res := f.run(t, "local-gateway.sh", nil, "LG_COREDNS_CONFLICT=1")
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "could not write kube-system/coredns (it may have changed since it was read)")
		assert.Len(t, corednsWrites(t, f), 1)
		requireNothingBuiltOrInstalled(t, f)
	})
}

func TestClusterCheckSnapshotDNS(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		store    bool
		storeErr bool
		corefile string // "" for a ConfigMap that cannot be read
		want     string
	}{
		{name: "no store, no line", corefile: kindCorefile, want: "not needed (no snapshot store)"},
		{name: "no store and no ConfigMap", want: "not needed (no snapshot store)"},
		{name: "present", store: true, corefile: corefileWithLine, want: "present"},
		{name: "missing", store: true, corefile: kindCorefile,
			want: "missing (the .:53 block of kube-system/coredns needs, after ready: " + snapshotDNSLine + ")"},
		{name: "missing in a Corefile the script would refuse", store: true, corefile: ". {\n}\n",
			want: "missing (the .:53 block of kube-system/coredns needs, after ready: " + snapshotDNSLine + ")"},
		{name: "another line", store: true, corefile: strings.Replace(kindCorefile, "loop", "rewrite name exact drydock-snapshots.kagent.svc x.example", 1),
			want: "unexpected (another line of kube-system/coredns names drydock-snapshots.kagent.svc)"},
		{name: "no ConfigMap", store: true, want: "unknown (cannot read ConfigMap kube-system/coredns)"},
		{name: "not allowed to look for the store", storeErr: true, corefile: kindCorefile, want: "unknown (cannot look for the snapshot store in kagent)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := clusterCheckFixture(t)
			var env []string
			if tc.store {
				env = append(env, "STUB_STORE=yes")
			}
			if tc.storeErr {
				env = append(env, "STUB_STORE_FAIL=yes")
			}
			if tc.corefile != "" {
				f.write(t, "coredns.json", corednsConfigMap(t, tc.corefile))
				env = append(env, "STUB_COREDNS="+filepath.Join(f.root, "coredns.json"))
			}
			res := f.run(t, "cluster-check.sh", nil, env...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.True(t, strings.HasSuffix(res.stdout, "\nsnapshot dns: "+tc.want+"\n"), res.stdout)
			assert.Empty(t, corednsWrites(t, f), "the check reads only")
		})
	}
}
