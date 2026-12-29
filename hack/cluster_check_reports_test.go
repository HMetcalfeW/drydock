package hack_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The three lines hack/cluster-check.sh prints after "snapshot dns": the default StorageClass, what kube-system
// says about network policy, and the nodes labelled for worker pods. Each is a report: the exit status stays 0,
// and the script only reads.

// kubectlBeyondReading returns the calls, as the stubs record them, whose verb is not get, version or auth whoami.
// A flag other than -n before the verb counts too, so an argument list this does not understand is not passed.
func kubectlBeyondReading(calls []string) []string {
	var out []string
	for _, call := range calls {
		args := strings.Split(call, "\t")[1:]
		for len(args) >= 2 && args[0] == "-n" {
			args = args[2:]
		}
		switch {
		case len(args) > 0 && (args[0] == "get" || args[0] == "version"):
		case len(args) > 1 && args[0] == "auth" && args[1] == "whoami":
		default:
			out = append(out, call)
		}
	}
	return out
}

// reportLine returns what follows "label: " on the line of stdout that starts with it.
func reportLine(t *testing.T, stdout, label string) string {
	t.Helper()
	var found []string
	for _, line := range strings.Split(stdout, "\n") {
		if rest, ok := strings.CutPrefix(line, label+": "); ok {
			found = append(found, rest)
		}
	}
	require.Len(t, found, 1, "one %q line in:\n%s", label, stdout)
	return found[0]
}

func TestClusterCheckReports(t *testing.T) {
	t.Parallel()

	const (
		storage = "storage class"
		policy  = "network policy"
		workers = "worker nodes"

		noStorage  = "unknown (could not list StorageClasses)"
		notShown   = "default (not shown: its name or provisioner has a character that such a name cannot have)"
		noDefault  = "none (no StorageClass is marked default; a volume claim with no class stays Pending)"
		noSets     = "unknown (could not list DaemonSets in kube-system)"
		noSetting  = "unknown (aws-node gives no network policy setting)"
		noAgent    = "unknown (no known policy agent in kube-system)"
		noNodes    = "unknown (could not list nodes)"
		noLabelled = "none (no node carries the label ate.dev/sandboxClass; worker pods run on any node)"

		isDefault = `"annotations":{"storageclass.kubernetes.io/is-default-class":"true"}`
		notMarked = `"annotations":{"storageclass.kubernetes.io/is-default-class":"false"}`
		awsNode   = `STUB_DS_JSON={"items":[{"metadata":{"name":"aws-node"}},{"metadata":{"name":"kube-proxy"}}]}`
		cniOn     = `STUB_CNI_JSON={"data":{"enable-network-policy-controller":"true"}}`
		cniOff    = `STUB_CNI_JSON={"data":{"enable-network-policy-controller":"false"}}`
		ready     = `"status":{"conditions":[{"type":"MemoryPressure","status":"False"},{"type":"Ready","status":"True"}]}`
		notReady  = `"status":{"conditions":[{"type":"Ready","status":"Unknown"}]}`
	)
	classes := func(items ...string) string { return `STUB_SC_JSON={"items":[` + strings.Join(items, ",") + `]}` }
	class := func(name, provisioner, annotations string) string {
		return `{"metadata":{"name":"` + name + `",` + annotations + `},"provisioner":"` + provisioner + `"}`
	}
	sets := func(names ...string) string {
		items := make([]string, 0, len(names))
		for _, n := range names {
			items = append(items, `{"metadata":{"name":"`+n+`"}}`)
		}
		return `STUB_DS_JSON={"items":[` + strings.Join(items, ",") + `]}`
	}

	for _, tc := range []struct {
		name  string
		env   []string
		label string
		want  string
	}{
		// storage class
		{"one default", []string{classes(
			class("slow", "ebs.csi.aws.com", notMarked),
			class("gp3.encrypted-1", "ebs.csi.aws.com", isDefault),
			`{"metadata":{"name":"bare"},"provisioner":"kubernetes.io/no-provisioner"}`,
		)}, storage, "default gp3.encrypted-1 (ebs.csi.aws.com)"},
		{"no default", []string{classes(class("gp2", "kubernetes.io/aws-ebs", notMarked))}, storage, noDefault},
		{"no StorageClass at all", []string{classes()}, storage, noDefault},
		{"two defaults", []string{classes(class("a", "x.io/a", isDefault), class("b", "x.io/b", isDefault))}, storage, "several (2 StorageClasses are marked default)"},
		{"StorageClasses cannot be listed", []string{"STUB_SC_FAIL=yes"}, storage, noStorage},
		{"StorageClass answer is not JSON", []string{"STUB_SC_JSON=<html>no</html>"}, storage, noStorage},
		{"StorageClass answer is empty", []string{"STUB_SC_JSON="}, storage, noStorage},
		{"StorageClass answer has no items", []string{"STUB_SC_JSON={}"}, storage, noStorage},
		{"a terminal escape in the name is not printed", []string{classes(class(`gp3\u001b[2J`, "ebs.csi.aws.com", isDefault))}, storage, notShown},
		{"a second line in the name is not printed", []string{classes(class(`gp3\nreadyz: ok`, "ebs.csi.aws.com", isDefault))}, storage, notShown},
		{"a newline at the end of the name is not printed", []string{classes(class(`gp3\n`, "ebs.csi.aws.com", isDefault))}, storage, notShown},
		{"a bidirectional override in the provisioner is not printed", []string{classes(class("gp3", `ebs\u202ecsi`, isDefault))}, storage, notShown},
		{"a space in the provisioner is not printed", []string{classes(class("gp3", "ebs csi", isDefault))}, storage, notShown},
		{"a default with no provisioner", []string{classes(`{"metadata":{"name":"gp3",` + isDefault + `}}`)}, storage, notShown},

		// network policy
		{"aws-node with its setting on", []string{awsNode, cniOn}, policy, "on (aws-node, by its own setting; not proven)"},
		{"aws-node with its setting off", []string{awsNode, cniOff}, policy, "off (aws-node runs with network policy disabled)"},
		{"aws-node with no such key", []string{awsNode, `STUB_CNI_JSON={"data":{"other":"true"}}`}, policy, noSetting},
		{"aws-node with no ConfigMap", []string{awsNode}, policy, noSetting},
		{"aws-node with another value", []string{awsNode, `STUB_CNI_JSON={"data":{"enable-network-policy-controller":"yes"}}`}, policy, noSetting},
		{"aws-node with an unreadable ConfigMap", []string{awsNode, "STUB_CNI_JSON=not json"}, policy, noSetting},
		{"calico-node", []string{sets("kube-proxy", "calico-node")}, policy, "on (calico-node; not proven)"},
		{"cilium", []string{sets("cilium")}, policy, "on (cilium; not proven)"},
		{"kindnet", []string{sets("kindnet", "kube-proxy")}, policy, "on (kindnet; not proven)"},
		{"the others come before aws-node", []string{sets("aws-node", "kindnet", "cilium", "calico-node"), cniOff}, policy, "on (calico-node; not proven)"},
		{"aws-node with its setting off beside calico-node", []string{sets("aws-node", "calico-node"), cniOff}, policy, "on (calico-node; not proven)"},
		{"aws-node with its setting off beside cilium", []string{sets("aws-node", "cilium"), cniOff}, policy, "on (cilium; not proven)"},
		{"aws-node with its setting off beside kindnet", []string{sets("aws-node", "kindnet"), cniOff}, policy, "on (kindnet; not proven)"},
		{"calico-node comes before cilium", []string{sets("cilium", "calico-node")}, policy, "on (calico-node; not proven)"},
		{"no known agent", []string{sets("kube-proxy", "aws-node-termination-handler")}, policy, noAgent},
		{"no DaemonSet", []string{sets()}, policy, noAgent},
		{"DaemonSets cannot be listed", []string{"STUB_DS_FAIL=yes"}, policy, noSets},
		{"DaemonSet answer is not JSON", []string{"STUB_DS_JSON={"}, policy, noSets},
		{"DaemonSet answer is empty", []string{"STUB_DS_JSON="}, policy, noSets},
		{"DaemonSet answer has no items", []string{`STUB_DS_JSON={"kind":"Status"}`}, policy, noSets},

		// worker nodes
		{"labelled nodes", []string{`STUB_WORKERS_JSON={"items":[{` + ready + `},{` + notReady + `},{"status":{}}]}`}, workers, "3 labelled ate.dev/sandboxClass, 1 Ready"},
		{"no labelled node", []string{`STUB_WORKERS_JSON={"items":[]}`}, workers, noLabelled},
		{"nodes cannot be listed", []string{"STUB_WORKERS_FAIL=yes"}, workers, noNodes},
		{"node answer is not JSON", []string{"STUB_WORKERS_JSON=nope"}, workers, noNodes},
		{"node answer is empty", []string{"STUB_WORKERS_JSON="}, workers, noNodes},
		{"node answer has no items", []string{`STUB_WORKERS_JSON={"items":null}`}, workers, noNodes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := clusterCheckFixture(t)
			res := f.run(t, "cluster-check.sh", nil, tc.env...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, tc.want, reportLine(t, res.stdout, tc.label))
			assert.Empty(t, kubectlBeyondReading(kubectlCalls(t, f)))
		})
	}

	t.Run("the lines follow snapshot dns and every call only reads", func(t *testing.T) {
		t.Parallel()
		f := clusterCheckFixture(t)
		res := f.run(t, "cluster-check.sh", nil, awsNode, cniOn)
		require.Equal(t, 0, res.code, res.stderr)
		assert.True(t, strings.HasSuffix(res.stdout, "\nsnapshot dns: not needed (no snapshot store)\n"+
			"storage class: default standard (rancher.io/local-path)\n"+
			"network policy: on (aws-node, by its own setting; not proven)\n"+
			"worker nodes: "+noLabelled+"\n"), res.stdout)
		calls := kubectlCalls(t, f)
		for _, want := range []string{
			"kubectl\tget\tstorageclass\t-o\tjson\t--request-timeout=10s",
			"kubectl\t-n\tkube-system\tget\tdaemonsets\t-o\tjson\t--request-timeout=10s",
			"kubectl\t-n\tkube-system\tget\tconfigmap\tamazon-vpc-cni\t-o\tjson\t--request-timeout=10s",
			"kubectl\tget\tnodes\t-l\tate.dev/sandboxClass\t-o\tjson\t--request-timeout=10s",
		} {
			assert.Contains(t, calls, want)
		}
		// Every call after the look for the snapshot store reads for these lines, a later one included.
		store := slices.Index(calls, "kubectl\t-n\tkagent\tget\tdeployment\tdrydock-snapshots\t--ignore-not-found\t-o\tname")
		require.GreaterOrEqual(t, store, 0, calls)
		for _, call := range calls[store+1:] {
			assert.True(t, strings.HasSuffix(call, "\t--request-timeout=10s"), call)
		}
		assert.Empty(t, kubectlBeyondReading(calls))
	})

	t.Run("every read of these lines is bounded, and one that fails gives unknown", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name, call, label, want string
			env                     []string
		}{
			{"the StorageClasses", "get\tstorageclass\t-o\tjson", storage, noStorage, []string{"STUB_SC_FAIL=yes"}},
			{"the DaemonSets", "-n\tkube-system\tget\tdaemonsets\t-o\tjson", policy, noSets, []string{"STUB_DS_FAIL=yes"}},
			{"the setting of aws-node", "-n\tkube-system\tget\tconfigmap\tamazon-vpc-cni\t-o\tjson", policy, noSetting, []string{awsNode}},
			{"the labelled nodes", "get\tnodes\t-l\tate.dev/sandboxClass\t-o\tjson", workers, noNodes, []string{"STUB_WORKERS_FAIL=yes"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := clusterCheckFixture(t)
				res := f.run(t, "cluster-check.sh", nil, tc.env...)
				require.Equal(t, 0, res.code, res.stderr)
				assert.Equal(t, tc.want, reportLine(t, res.stdout, tc.label))
				assert.Contains(t, kubectlCalls(t, f), "kubectl\t"+tc.call+"\t--request-timeout=10s")
			})
		}
	})

	t.Run("a write added to the script is caught", func(t *testing.T) {
		t.Parallel()
		f := clusterCheckFixture(t)
		path := filepath.Join(f.root, "hack", "cluster-check.sh")
		data, err := os.ReadFile(path) //nolint:gosec // the fixture's own copy
		require.NoError(t, err)
		const seam = "\nprintf 'snapshot dns: %s\\n'"
		require.Contains(t, string(data), seam)
		const write = "\n" + `"$KUBECTL" -n kube-system label node node-1 drydock=yes >/dev/null 2>&1 || true`
		writeFile(t, path, strings.Replace(string(data), seam, write+seam, 1), 0o700)
		res := f.run(t, "cluster-check.sh", nil)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, []string{"kubectl\t-n\tkube-system\tlabel\tnode\tnode-1\tdrydock=yes"}, kubectlBeyondReading(kubectlCalls(t, f)))
	})

	t.Run("which verbs only read", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			call  string
			reads bool
		}{
			{"get\tnodes", true},
			{"-n\tkube-system\tget\tdaemonsets", true},
			{"version\t-o\tjson", true},
			{"auth\twhoami\t-o\tjson", true},
			{"apply\t-f\t-", false},
			{"-n\tkagent\tpatch\tdeployment\tx", false},
			{"delete\tpod\tget", false},
			{"auth\treconcile", false},
			{"auth", false},
			{"--context=x\tget\tnodes", false},
			{"-n\tkube-system", false},
		} {
			t.Run(strings.ReplaceAll(tc.call, "\t", " "), func(t *testing.T) {
				t.Parallel()
				got := kubectlBeyondReading([]string{"kubectl\t" + tc.call})
				assert.Equal(t, tc.reads, len(got) == 0, "%q", got)
			})
		}
	})
}
