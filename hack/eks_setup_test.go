package hack_test

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// What drydock adds to an EKS cluster that infra/aws/eks made: the default StorageClass and the script that
// applies it, the kagent config that places the worker pool, and the two IAM policies of docs/eks.md.

// --- the StorageClass -----------------------------------------------------------------------------------

func TestEKSStorageClass(t *testing.T) {
	t.Parallel()
	raw := readRepoFile(t, "install", "eks", "storageclass.yaml")
	require.NotContains(t, raw, "\n---", "one object: the script applies the whole file")
	var doc map[string]any
	require.NoError(t, yaml.UnmarshalStrict([]byte(raw), &doc))
	want := map[string]any{
		"apiVersion": "storage.k8s.io/v1",
		"kind":       "StorageClass",
		"metadata": map[string]any{
			"name":        "drydock-gp3",
			"annotations": map[string]any{"storageclass.kubernetes.io/is-default-class": "true"},
		},
		"provisioner": "ebs.csi.aws.com",
		// A string: the API server takes no boolean in parameters.
		"parameters":        map[string]any{"type": "gp3", "encrypted": "true"},
		"volumeBindingMode": "WaitForFirstConsumer",
		"reclaimPolicy":     "Delete",
	}
	for _, field := range []string{"apiVersion", "kind", "metadata", "provisioner", "parameters", "volumeBindingMode", "reclaimPolicy"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, want[field], doc[field])
		})
	}
	t.Run("nothing else", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, want, doc)
	})
}

// --- hack/eks-setup.sh ----------------------------------------------------------------------------------

const eksSetupKubectlStub = `case "$*" in
  *"get configmap drydock-e2e-disposable"*)
    [ -z "${STUB_DISPOSABLE_CM-}" ] || printf '%s\n' "$STUB_DISPOSABLE_CM" ;;
  "get storageclass -o json --request-timeout=10s")
    [ -z "${STUB_SC_FAIL-}" ] || exit 1
    if [ -n "${STUB_SC_JSON+x}" ]; then printf '%s\n' "$STUB_SC_JSON"; else printf '%s\n' '{"items":[]}'; fi ;;
  "apply --server-side -f "*)
    [ -z "${STUB_APPLY_FAIL-}" ] || exit 1 ;;
  *)
    echo "unexpected kubectl call: $*" >&2
    exit 64 ;;
esac`

const eksSetupManifest = "install/eks/storageclass.yaml"

// eksSetupUncommitted is a fixture whose repository has no commit yet.
func eksSetupUncommitted(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "eks-setup.sh")
	copyFile(t, filepath.Join(repoRoot(t), filepath.FromSlash(eksSetupManifest)), filepath.Join(f.root, filepath.FromSlash(eksSetupManifest)), 0o600)
	f.gitInit(t)
	f.trusted(t, "kubectl", eksSetupKubectlStub)
	f.trusted(t, "jq", `exec "`+realJQ(t)+`" "$@"`)
	return f
}

func eksSetupFixture(t *testing.T) *fixture {
	t.Helper()
	f := eksSetupUncommitted(t)
	gitRun(t, f.root, "add", "install")
	gitRun(t, f.root, "commit", "-q", "-m", "install")
	return f
}

func eksSetupExisting(t *testing.T, f *fixture) []string {
	t.Helper()
	kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
	return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
}

func (f *fixture) eksSetupApply() string {
	return "kubectl\tapply\t--server-side\t-f\t" + f.root + "/" + eksSetupManifest
}

func (f *fixture) eksSetup(t *testing.T, extra ...string) result {
	t.Helper()
	return f.run(t, "eks-setup.sh", nil, extra...)
}

// assertNoApply fails when any kubectl call could have changed the cluster.
func assertNoApply(t *testing.T, f *fixture) {
	t.Helper()
	for _, call := range f.callsTo(t, "kubectl") {
		assert.Contains(t, call, "\tget\t", "only reads")
	}
}

func TestEKSSetup(t *testing.T) {
	t.Parallel()

	t.Run("refused under kind before any tool runs", func(t *testing.T) {
		t.Parallel()
		for name, env := range map[string][]string{
			"unset platform": nil,
			"empty platform": {"DRYDOCK_PLATFORM="},
			"explicit kind":  {"DRYDOCK_PLATFORM=kind"},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := eksSetupFixture(t)
				res := f.eksSetup(t, env...)
				assert.Equal(t, 2, res.code, res.stderr)
				assert.Contains(t, res.stderr, "error: eks-setup is for DRYDOCK_PLATFORM=existing or disposable")
				assert.Empty(t, f.calls(t))
				git, err := filepath.Glob(filepath.Join(f.rec, "childenv-git-*"))
				require.NoError(t, err)
				assert.Empty(t, git, "not even git")
			})
		}
	})

	t.Run("takes no argument", func(t *testing.T) {
		t.Parallel()
		f := eksSetupFixture(t)
		res := f.run(t, "eks-setup.sh", []string{"--force"}, eksSetupExisting(t, f)...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "usage: eks-setup.sh")
		assert.Empty(t, f.calls(t))
	})

	t.Run("the default class", func(t *testing.T) {
		t.Parallel()
		sc := func(items ...string) string { return `{"items":[` + strings.Join(items, ",") + `]}` }
		class := func(name, annotation, value string) string {
			return `{"metadata":{"name":"` + name + `","annotations":{"` + annotation + `":"` + value + `"}}}`
		}
		const ga = "storageclass.kubernetes.io/is-default-class"
		const beta = "storageclass.beta.kubernetes.io/is-default-class"
		for _, tc := range []struct {
			name     string
			env      []string
			wantCode int
			wantErr  string
			applies  bool
		}{
			{name: "no storage class at all", applies: true},
			{name: "classes that are not default", env: []string{"STUB_SC_JSON=" + sc(`{"metadata":{"name":"gp2"}}`, class("fast", ga, "false"))}, applies: true},
			{name: "our own class is the default already", env: []string{"STUB_SC_JSON=" + sc(class("drydock-gp3", ga, "true"))}, applies: true},
			{name: "another class is the default", env: []string{"STUB_SC_JSON=" + sc(class("gp2", ga, "true"))}, wantCode: 1, wantErr: "StorageClass gp2 is already the default"},
			{name: "another default beside ours", env: []string{"STUB_SC_JSON=" + sc(class("drydock-gp3", ga, "true"), class("io2", ga, "true"))}, wantCode: 1, wantErr: "StorageClass io2 is already the default"},
			{name: "another default by the old annotation", env: []string{"STUB_SC_JSON=" + sc(class("old", beta, "true"))}, wantCode: 1, wantErr: "StorageClass old is already the default"},
			{name: "two other defaults are both named", env: []string{"STUB_SC_JSON=" + sc(class("one", ga, "true"), class("two", ga, "true"))}, wantCode: 1, wantErr: "StorageClass one, two is already the default"},
			{name: "the list call fails", env: []string{"STUB_SC_FAIL=1"}, wantCode: 1, wantErr: "cannot list the StorageClasses"},
			{name: "an empty answer is not an empty list", env: []string{"STUB_SC_JSON="}, wantCode: 1, wantErr: "cannot read the list of StorageClasses"},
			{name: "an answer without a list", env: []string{"STUB_SC_JSON={}"}, wantCode: 1, wantErr: "cannot read the list of StorageClasses"},
			{name: "an answer that is not JSON", env: []string{"STUB_SC_JSON=nope"}, wantCode: 1, wantErr: "cannot read the list of StorageClasses"},
			{name: "the apply fails", env: []string{"STUB_APPLY_FAIL=1"}, wantCode: 1, wantErr: "cannot apply " + eksSetupManifest, applies: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := eksSetupFixture(t)
				res := f.eksSetup(t, append(eksSetupExisting(t, f), tc.env...)...)
				require.Equal(t, tc.wantCode, res.code, res.stderr)
				if tc.wantErr != "" {
					assert.Contains(t, res.stderr, tc.wantErr)
				}
				want := []string{
					"kubectl\t-n\tkube-system\tget\tconfigmap\tdrydock-e2e-disposable\t--ignore-not-found\t-o\tname",
					"kubectl\tget\tstorageclass\t-o\tjson\t--request-timeout=10s",
				}
				if tc.applies {
					want = append(want, f.eksSetupApply())
				}
				assert.Equal(t, want, f.callsTo(t, "kubectl"))
			})
		}
	})

	t.Run("the apply reaches the trusted server through a kubeconfig of the script's own", func(t *testing.T) {
		t.Parallel()
		f := eksSetupFixture(t)
		res := f.eksSetup(t, eksSetupExisting(t, f)...)
		require.Equal(t, 0, res.code, res.stderr)
		configs, err := filepath.Glob(filepath.Join(f.rec, "kubeconfig-kubectl-*"))
		require.NoError(t, err)
		require.Len(t, configs, 3)
		for _, c := range configs {
			data, err := os.ReadFile(c) //nolint:gosec // the stub's own record
			require.NoError(t, err)
			assert.Contains(t, string(data), testExistingServer)
		}
	})

	t.Run("disposable needs its marker", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name, marker string
			wantCode     int
		}{
			{name: "with the marker", marker: disposableMarkerJSON(testDisposableUID, testDisposableServer)},
			{name: "without it", wantCode: 1},
			{name: "with the marker of another cluster", marker: disposableMarkerJSON("other-uid", testDisposableServer), wantCode: 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := eksSetupFixture(t)
				trust, digest := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
				res := f.eksSetup(t, "DRYDOCK_PLATFORM=disposable", "DRYDOCK_DISPOSABLE_TRUST_FILE="+trust,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256="+digest, "STUB_DISPOSABLE_CM="+tc.marker)
				require.Equal(t, tc.wantCode, res.code, res.stderr)
				if tc.wantCode == 0 {
					assert.Contains(t, f.callsTo(t, "kubectl"), f.eksSetupApply())
					return
				}
				assertNoApply(t, f)
			})
		}
	})

	t.Run("applies the committed manifest only", func(t *testing.T) {
		t.Parallel()
		manifest := func(f *fixture) string { return filepath.Join(f.root, filepath.FromSlash(eksSetupManifest)) }
		appendTo := func(t *testing.T, path string) {
			t.Helper()
			data, err := os.ReadFile(path) //nolint:gosec // the fixture's own copy
			require.NoError(t, err)
			writeFile(t, path, string(data)+"# local edit\n", 0o600)
		}
		for _, tc := range []struct {
			name    string
			build   func(*testing.T) *fixture
			change  func(*testing.T, *fixture)
			wantErr string
		}{
			{name: "untracked", change: func(t *testing.T, f *fixture) {
				t.Helper()
				gitRun(t, f.root, "rm", "-q", "--cached", eksSetupManifest)
				gitRun(t, f.root, "commit", "-q", "-m", "untrack")
			}, wantErr: "is not in the checked-out commit"},
			{name: "a repository with no commit", build: eksSetupUncommitted, wantErr: "is not in the checked-out commit"},
			{name: "staged but not committed", build: eksSetupUncommitted, change: func(t *testing.T, f *fixture) {
				t.Helper()
				gitRun(t, f.root, "add", "install/versions.env")
				gitRun(t, f.root, "commit", "-q", "-m", "other")
				gitRun(t, f.root, "add", eksSetupManifest)
			}, wantErr: "is not in the checked-out commit"},
			{name: "edited", change: func(t *testing.T, f *fixture) {
				t.Helper()
				appendTo(t, manifest(f))
			}, wantErr: "differs from the checked-out commit"},
			{name: "edited and staged", change: func(t *testing.T, f *fixture) {
				t.Helper()
				appendTo(t, manifest(f))
				gitRun(t, f.root, "add", eksSetupManifest)
			}, wantErr: "differs from the checked-out commit"},
			// git would read this file as unchanged if it applied the line-ending filter of the attributes file.
			{name: "other line endings under a filter that hides them", change: func(t *testing.T, f *fixture) {
				t.Helper()
				data, err := os.ReadFile(manifest(f))
				require.NoError(t, err)
				writeFile(t, manifest(f), strings.ReplaceAll(string(data), "\n", "\r\n"), 0o600)
				writeFile(t, filepath.Join(f.root, ".git", "info", "attributes"), "*.yaml text eol=lf\n", 0o600)
			}, wantErr: "differs from the checked-out commit"},
			{name: "deleted", change: func(t *testing.T, f *fixture) {
				t.Helper()
				require.NoError(t, os.Remove(manifest(f)))
			}, wantErr: "is missing or not a plain file"},
			{name: "a link to an identical copy", change: func(t *testing.T, f *fixture) {
				t.Helper()
				copyOf := filepath.Join(f.root, "copy.yaml")
				require.NoError(t, os.Rename(manifest(f), copyOf))
				require.NoError(t, os.Symlink(copyOf, manifest(f)))
			}, wantErr: "is missing or not a plain file"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				build := tc.build
				if build == nil {
					build = eksSetupFixture
				}
				f := build(t)
				if tc.change != nil {
					tc.change(t, f)
				}
				res := f.eksSetup(t, eksSetupExisting(t, f)...)
				assert.Equal(t, 2, res.code, res.stderr)
				assert.Contains(t, res.stderr, "error: "+eksSetupManifest)
				assert.Contains(t, res.stderr, tc.wantErr)
				assert.Empty(t, f.callsTo(t, "kubectl"))
			})
		}
	})

	t.Run("a .bin tool with another sha256 does not run", func(t *testing.T) {
		t.Parallel()
		for _, tool := range []string{"kubectl", "jq"} {
			t.Run(tool, func(t *testing.T) {
				t.Parallel()
				f := eksSetupFixture(t)
				ran := filepath.Join(f.rec, "planted-ran")
				writeFile(t, filepath.Join(f.root, ".bin", tool), "#!/bin/sh\n: > '"+ran+"'\n", 0o700)
				res := f.eksSetup(t, eksSetupExisting(t, f)...)
				assert.Equal(t, 1, res.code, res.stderr)
				assert.Contains(t, res.stderr, tool)
				assert.NoFileExists(t, ran)
				assertNoApply(t, f)
			})
		}
	})

	t.Run("CDPATH, BASH_ENV, SHELLOPTS and the rest have no effect", func(t *testing.T) {
		t.Parallel()
		f := eksSetupFixture(t)
		hostile, markers := hostileEnv(t, f)
		res := f.runRelative(t, "eks-setup.sh", nil, append(eksSetupExisting(t, f), hostile...)...)
		require.Equal(t, 0, res.code, res.stderr)
		for _, m := range markers {
			assert.NoFileExists(t, m, "a planted file ran")
		}
		assert.NotContains(t, res.stderr, "+ ", "SHELLOPTS=xtrace did not trace the script")
		envs := f.childEnvs(t, "kubectl")
		require.NotEmpty(t, envs)
		for _, got := range envs {
			for _, name := range []string{"CDPATH", "GLOBIGNORE", "DEVELOPER_DIR", "SDKROOT", "BASH_ENV", "SHELLOPTS", "STRAY_VARIABLE"} {
				assert.NotContains(t, got, name)
			}
			assert.NotContains(t, got["PATH"], ".bin")
		}
	})
}

// --- the kagent config ----------------------------------------------------------------------------------

func TestKagentConfigEKS(t *testing.T) {
	t.Parallel()
	parse := func(t *testing.T, rel ...string) map[string]any {
		t.Helper()
		var doc map[string]any
		require.NoError(t, yaml.UnmarshalStrict([]byte(readRepoFile(t, rel...)), &doc))
		return doc
	}
	kagentSection := func(t *testing.T, doc map[string]any) map[string]any {
		t.Helper()
		install, ok := doc["install"].(map[string]any)
		require.True(t, ok, "install")
		kagent, ok := install["kagent"].(map[string]any)
		require.True(t, ok, "install.kagent")
		return kagent
	}

	t.Run("one difference from the kind config: the list of kagent values files", func(t *testing.T) {
		t.Parallel()
		base := parse(t, "install", "kagent-config.yaml")
		eks := parse(t, "install", "kagent-config-eks.yaml")
		assert.Equal(t, []any{"values/kagent.yaml"}, kagentSection(t, base)["valuesFiles"])
		assert.Equal(t, []any{"values/kagent.yaml", "values/kagent-eks.yaml"}, kagentSection(t, eks)["valuesFiles"])
		kagentSection(t, eks)["valuesFiles"] = kagentSection(t, base)["valuesFiles"]
		assert.Equal(t, base, eks)
	})

	t.Run("every entry is a file under install, with no ..", func(t *testing.T) {
		t.Parallel()
		entries, ok := kagentSection(t, parse(t, "install", "kagent-config-eks.yaml"))["valuesFiles"].([]any)
		require.True(t, ok)
		for _, e := range entries {
			rel, ok := e.(string)
			require.True(t, ok)
			assert.NotContains(t, rel, "..")
			assert.True(t, filepath.IsLocal(rel), rel)
			assert.FileExists(t, filepath.Join(repoRoot(t), "install", filepath.FromSlash(rel)))
		}
	})

	t.Run("the values file holds the node selector and the toleration only", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, map[string]any{"substrateWorkerPool": map[string]any{"template": map[string]any{
			"nodeSelector": map[string]any{"ate.dev/sandboxClass": "gvisor"},
			"tolerations": []any{map[string]any{
				"key": "ate.dev/sandboxClass", "operator": "Equal", "value": "gvisor", "effect": "NoSchedule",
			}},
		}}}, parse(t, "install", "values", "kagent-eks.yaml"))
	})

	t.Run("they are the label and the taint of the module's worker node group", func(t *testing.T) {
		t.Parallel()
		var worker string
		for _, b := range resourceBlocks(eksSource(t)) {
			if b.typ == "aws_eks_node_group" && b.name == "worker" {
				worker = b.body
			}
		}
		require.NotEmpty(t, worker)
		assert.Regexp(t, `labels\s*=\s*\{\s*"ate\.dev/sandboxClass"\s*=\s*"gvisor"\s*\}`, worker)
		assert.Regexp(t, `taint\s*\{\s*key\s*=\s*"ate\.dev/sandboxClass"\s*value\s*=\s*"gvisor"\s*effect\s*=\s*"NO_SCHEDULE"\s*\}`, worker)
	})

	t.Run("make install takes it on an existing cluster and both files reach the worker pool", func(t *testing.T) {
		t.Parallel()
		f := installKagentFixture(t, true)
		for _, rel := range []string{"install/kagent-config-eks.yaml", "install/values/kagent-eks.yaml"} {
			copyFile(t, filepath.Join(repoRoot(t), filepath.FromSlash(rel)), filepath.Join(f.root, filepath.FromSlash(rel)), 0o600)
		}
		gitRun(t, f.root, "add", "install")
		gitRun(t, f.root, "commit", "-q", "-m", "eks")
		kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
		res := f.run(t, "install-kagent.sh", nil, "DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG="+kc,
			"DRYDOCK_KAGENT_CONFIG="+filepath.Join(f.root, "install", "kagent-config-eks.yaml"))
		require.Equal(t, 0, res.code, res.stderr)
		merged, err := os.ReadFile(filepath.Join(f.rec, "plan-kagent.yaml"))
		require.NoError(t, err)
		assert.Contains(t, string(merged), "ate.dev/sandboxClass: gvisor")
		assert.Contains(t, string(merged), "effect: NoSchedule")
		assert.Contains(t, string(merged), "mode: trusted-proxy", "the first values file is still read")
	})
}

// --- the two IAM policies of docs/eks.md ----------------------------------------------------------------

const (
	eksProvisionerPolicy = "DrydockEksProvisioner"
	eksBoundaryPolicy    = "DrydockEksBoundary"
)

// eksProvisionerActions is, for each resource type of infra/aws/eks, what the identity that runs make eks-plan,
// eks-up and eks-down needs for it. A new type fails TestEKSPolicies until it has an entry here, and the entry
// fails it until the policy of docs/eks.md allows each action.
var eksProvisionerActions = map[string][]string{
	"aws_vpc": {"ec2:CreateVpc", "ec2:DeleteVpc", "ec2:DescribeVpcs", "ec2:DescribeVpcAttribute", "ec2:ModifyVpcAttribute",
		"ec2:DescribeNetworkAcls", "ec2:DescribeRouteTables", "ec2:DescribeSecurityGroups", "ec2:CreateTags"},
	"aws_subnet": {"ec2:CreateSubnet", "ec2:DeleteSubnet", "ec2:DescribeSubnets", "ec2:ModifySubnetAttribute",
		"ec2:DescribeNetworkInterfaces", "ec2:CreateTags"},
	"aws_internet_gateway": {"ec2:CreateInternetGateway", "ec2:AttachInternetGateway", "ec2:DescribeInternetGateways",
		"ec2:DetachInternetGateway", "ec2:DeleteInternetGateway", "ec2:CreateTags"},
	"aws_eip": {"ec2:AllocateAddress", "ec2:DescribeAddresses", "ec2:DescribeAddressesAttribute",
		"ec2:DisassociateAddress", "ec2:ReleaseAddress", "ec2:CreateTags"},
	"aws_nat_gateway": {"ec2:CreateNatGateway", "ec2:DescribeNatGateways", "ec2:DeleteNatGateway", "ec2:CreateTags"},
	"aws_route_table": {"ec2:CreateRouteTable", "ec2:DescribeRouteTables", "ec2:DeleteRouteTable", "ec2:CreateTags"},
	"aws_route":       {"ec2:CreateRoute", "ec2:ReplaceRoute", "ec2:DeleteRoute", "ec2:DescribeRouteTables"},
	"aws_route_table_association": {"ec2:AssociateRouteTable", "ec2:DisassociateRouteTable",
		"ec2:ReplaceRouteTableAssociation", "ec2:DescribeRouteTables"},
	"aws_vpc_endpoint": {"ec2:CreateVpcEndpoint", "ec2:DescribeVpcEndpoints", "ec2:ModifyVpcEndpoint",
		"ec2:DeleteVpcEndpoints", "ec2:DescribePrefixLists", "ec2:CreateTags"},
	"aws_default_security_group": {"ec2:DescribeSecurityGroups", "ec2:DescribeSecurityGroupRules",
		"ec2:RevokeSecurityGroupIngress", "ec2:RevokeSecurityGroupEgress", "ec2:CreateTags"},
	"aws_cloudwatch_log_group": {"logs:CreateLogGroup", "logs:DescribeLogGroups", "logs:PutRetentionPolicy",
		"logs:ListTagsForResource", "logs:TagResource", "logs:UntagResource", "logs:DeleteLogGroup"},
	"aws_iam_role": {"iam:CreateRole", "iam:GetRole", "iam:ListRolePolicies", "iam:ListAttachedRolePolicies",
		"iam:ListInstanceProfilesForRole", "iam:UpdateRole",
		"iam:UpdateAssumeRolePolicy", "iam:TagRole", "iam:UntagRole", "iam:DeleteRole", "iam:PassRole"},
	"aws_iam_role_policy_attachment": {"iam:AttachRolePolicy", "iam:DetachRolePolicy", "iam:ListAttachedRolePolicies"},
	"aws_iam_role_policy":            {"iam:PutRolePolicy", "iam:GetRolePolicy", "iam:DeleteRolePolicy", "iam:ListRolePolicies"},
	"aws_eks_cluster": {"eks:CreateCluster", "eks:DescribeCluster", "eks:UpdateClusterConfig", "eks:UpdateClusterVersion",
		"eks:DescribeUpdate", "eks:DeleteCluster", "eks:TagResource", "eks:UntagResource", "eks:ListTagsForResource",
		"iam:PassRole", "iam:CreateServiceLinkedRole"},
	"aws_launch_template": {"ec2:CreateLaunchTemplate", "ec2:DescribeLaunchTemplates", "ec2:DescribeLaunchTemplateVersions",
		"ec2:CreateLaunchTemplateVersion", "ec2:ModifyLaunchTemplate", "ec2:DeleteLaunchTemplate", "ec2:CreateTags"},
	"aws_eks_node_group": {"eks:CreateNodegroup", "eks:DescribeNodegroup", "eks:UpdateNodegroupConfig",
		"eks:UpdateNodegroupVersion", "eks:DescribeUpdate", "eks:DeleteNodegroup", "eks:TagResource",
		"iam:PassRole", "iam:CreateServiceLinkedRole", "ec2:RunInstances", "ec2:CreateTags"},
	"aws_eks_addon": {"eks:CreateAddon", "eks:DescribeAddon", "eks:UpdateAddon", "eks:DescribeUpdate", "eks:DeleteAddon",
		"eks:CreatePodIdentityAssociation", "eks:DescribePodIdentityAssociation", "eks:UpdatePodIdentityAssociation",
		"eks:DeletePodIdentityAssociation", "eks:ListPodIdentityAssociations", "eks:TagResource", "iam:PassRole"},
	"aws_eks_access_entry": {"eks:CreateAccessEntry", "eks:DescribeAccessEntry", "eks:UpdateAccessEntry",
		"eks:DeleteAccessEntry", "eks:TagResource"},
	"aws_eks_access_policy_association": {"eks:AssociateAccessPolicy", "eks:ListAssociatedAccessPolicies",
		"eks:DisassociateAccessPolicy"},
}

// eksScanIAM is the IAM action behind each call of the leftover scan (eksScanOperations).
var eksScanIAM = map[string]string{
	"sts get-caller-identity":                  "sts:GetCallerIdentity",
	"ec2 describe-regions":                     "ec2:DescribeRegions",
	"resourcegroupstaggingapi get-resources":   "tag:GetResources",
	"logs describe-log-groups":                 "logs:DescribeLogGroups",
	"eks describe-cluster":                     "eks:DescribeCluster",
	"autoscaling describe-auto-scaling-groups": "autoscaling:DescribeAutoScalingGroups",
	"iam get-role":                             "iam:GetRole",
}

type iamStrings []string

func (s *iamStrings) UnmarshalJSON(data []byte) error {
	var one string
	if json.Unmarshal(data, &one) == nil {
		*s = iamStrings{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(data, &many); err != nil {
		return err
	}
	*s = many
	return nil
}

type iamStatement struct {
	Sid       string
	Effect    string
	Action    iamStrings
	Resource  iamStrings
	Condition map[string]map[string]iamStrings
}

type iamPolicy struct {
	Version   string
	Statement []iamStatement
}

// eksStatements is every statement of the two policies of docs/eks.md by its ID, without its actions: its effect,
// its resources and its whole condition block. TestEKSPolicies compares the document with it, so a statement that
// is added, removed or loosened fails.
func eksStatements() map[string]map[string]iamStatement {
	type when = map[string]map[string]iamStrings
	const (
		ec2      = "arn:aws:ec2:<region>:<account-id>:"
		eks      = "arn:aws:eks:<region>:<account-id>:"
		role     = "arn:aws:iam::<account-id>:role/"
		linked   = role + "aws-service-role/"
		boundary = "arn:aws:iam::<account-id>:policy/DrydockEksBoundary"
		managed  = "arn:aws:iam::aws:policy/"
		logGroup = "arn:aws:logs:<region>:<account-id>:log-group:/aws/eks/<cluster-name>/cluster"
		template = ec2 + "launch-template/*"
	)
	allow := func(condition when, resources ...string) iamStatement {
		return iamStatement{Effect: "Allow", Resource: resources, Condition: condition}
	}
	deny := func(condition when, resources ...string) iamStatement {
		return iamStatement{Effect: "Deny", Resource: resources, Condition: condition}
	}
	equals := func(key string, values ...string) when { return when{"StringEquals": {key: values}} }
	inRegion := equals("aws:RequestedRegion", "<region>")
	requestTag := equals("aws:RequestTag/drydock:cluster", "<cluster-name>")
	resourceTag := equals("aws:ResourceTag/drydock:cluster", "<cluster-name>")
	underBoundary := when{"ArnEquals": {"iam:PermissionsBoundary": {boundary}}}

	return map[string]map[string]iamStatement{
		eksProvisionerPolicy: {
			"ReadsWithoutAResource": allow(nil, "*"),
			"ReadCluster":           allow(nil, "arn:aws:eks:*:<account-id>:cluster/<cluster-name>"),
			"ReadNetwork":           allow(inRegion, "*"),
			"CreateTagged":          allow(requestTag, ec2+"*"),
			"ChangeTagged":          allow(resourceTag, ec2+"*"),
			"TagAtCreate": allow(equals("ec2:CreateAction", "CreateVpc", "CreateSubnet", "CreateInternetGateway",
				"AllocateAddress", "CreateNatGateway", "CreateRouteTable", "CreateVpcEndpoint", "CreateLaunchTemplate",
				"RunInstances"), ec2+"*"),
			"TagDefaultGroup":  allow(requestTag, ec2+"security-group/*"),
			"DetachOurAddress": allow(nil, ec2+"network-interface/*"),
			"NodeGroupLaunchCheck": allow(when{"ArnLike": {"ec2:LaunchTemplate": {template}}},
				ec2+"instance/*", ec2+"volume/*", ec2+"network-interface/*",
				"arn:aws:ec2:<region>::image/*", "arn:aws:ec2:<region>::snapshot/*"),
			"NodeGroupLaunchGroup": allow(when{
				"StringEquals": {"aws:ResourceTag/aws:eks:cluster-name": {"<cluster-name>"}},
				"ArnLike":      {"ec2:LaunchTemplate": {template}},
			}, ec2+"security-group/*"),
			"NeverLaunchFromYourOwnDisks": deny(equals("ec2:Owner", "<account-id>"),
				"arn:aws:ec2:<region>::image/*", "arn:aws:ec2:<region>::snapshot/*"),
			"CreateClusterTagged": allow(when{"StringEquals": {
				"aws:RequestTag/drydock:cluster": {"<cluster-name>"}, "aws:RequestedRegion": {"<region>"},
			}}, "*"),
			"Cluster": allow(nil, eks+"cluster/<cluster-name>", eks+"nodegroup/<cluster-name>/*",
				eks+"addon/<cluster-name>/*", eks+"access-entry/<cluster-name>/*",
				eks+"podidentityassociation/<cluster-name>/*"),
			"EntriesForTwoRoles": allow(when{"ArnEquals": {"eks:principalArn": {
				role + "<cluster-name>-operator", role + "<cluster-name>-caller",
			}}}, eks+"cluster/<cluster-name>"),
			"ClusterAdminPolicyOnly": allow(when{"ArnEquals": {"eks:policyArn": {
				"arn:aws:eks::aws:cluster-access-policy/AmazonEKSClusterAdminPolicy",
			}}}, eks+"access-entry/<cluster-name>/*"),
			"ClusterLogGroup":           allow(nil, logGroup, logGroup+":*"),
			"Roles":                     allow(nil, role+"<cluster-name>-*"),
			"RolesOnlyUnderTheBoundary": allow(underBoundary, role+"<cluster-name>-*"),
			"OnlyTheModulesPolicies": allow(when{"ArnEquals": {
				"iam:PermissionsBoundary": {boundary},
				"iam:PolicyARN": {
					managed + "AmazonEKSClusterPolicy", managed + "AmazonEKSWorkerNodePolicy",
					managed + "AmazonEC2ContainerRegistryPullOnly", managed + "AmazonEKS_CNI_Policy",
					managed + "AmazonEBSCSIDriverPolicyV2",
				},
			}}, role+"<cluster-name>-*"),
			"PassServiceRoles": allow(equals("iam:PassedToService", "eks.amazonaws.com", "ec2.amazonaws.com",
				"pods.eks.amazonaws.com"),
				role+"<cluster-name>-cluster", role+"<cluster-name>-node", role+"<cluster-name>-ebs-csi"),
			"ServiceLinkedRoles": allow(equals("iam:AWSServiceName", "eks.amazonaws.com", "eks-nodegroup.amazonaws.com",
				"autoscaling.amazonaws.com"),
				linked+"eks.amazonaws.com/*", linked+"eks-nodegroup.amazonaws.com/*", linked+"autoscaling.amazonaws.com/*"),
			"ReadServiceLinkedRoles": allow(nil, linked+"eks.amazonaws.com/AWSServiceRoleForAmazonEKS",
				linked+"eks-nodegroup.amazonaws.com/AWSServiceRoleForAmazonEKSNodegroup",
				linked+"autoscaling.amazonaws.com/AWSServiceRoleForAutoScaling"),
			"AssumeClusterRoles":       allow(nil, role+"<cluster-name>-operator", role+"<cluster-name>-caller"),
			"NeverItselfOrTheBoundary": deny(nil, role+"drydock-provisioner", boundary),
		},
		eksBoundaryPolicy: {
			"Reads":               allow(inRegion, "*"),
			"NodeAndDriverSignIn": allow(nil, eks+"cluster/<cluster-name>"),
			"RegistryToken":       allow(nil, "*"),
			"PullImages":          allow(nil, "arn:aws:ecr:<region>:*:repository/*"),
			"PodNetwork":          allow(nil, ec2+"*"),
			"TagPodNetwork":       allow(nil, ec2+"network-interface/*"),
			"TagClusterNodes": allow(when{
				"StringEquals":           {"aws:ResourceTag/drydock:cluster": {"<cluster-name>"}},
				"ForAnyValue:StringLike": {"aws:TagKeys": {"kubernetes.io/cluster/*"}},
			}, ec2+"instance/*"),
			"CreateClusterVolumes": allow(requestTag, ec2+"volume/*"),
			"TagNewVolumes":        allow(equals("ec2:CreateAction", "CreateVolume"), ec2+"volume/*"),
			"UseClusterVolumes":    allow(resourceTag, ec2+"volume/*", ec2+"instance/*"),
		},
	}
}

// eksPolicyText is the first json block of docs/eks.md under a heading that names the policy in backticks.
func eksPolicyText(t *testing.T, name string) string {
	t.Helper()
	var block []string
	fenced, inSection, inPolicy := false, false, false
	for _, line := range strings.Split(readRepoFile(t, "docs", "eks.md"), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "```"):
			if inPolicy {
				return strings.Join(block, "\n")
			}
			inPolicy = !fenced && inSection && trimmed == "```json"
			fenced = !fenced
		case inPolicy:
			block = append(block, line)
		case !fenced && strings.HasPrefix(line, "#"):
			inSection = strings.Contains(line, "`"+name+"`")
		}
	}
	require.Failf(t, "no policy", "docs/eks.md has no json block under a heading that names %s", name)
	return ""
}

// eksPolicy parses a policy of docs/eks.md. An unknown key, NotAction and NotResource included, fails it.
func eksPolicy(t *testing.T, name string) iamPolicy {
	t.Helper()
	d := json.NewDecoder(strings.NewReader(eksPolicyText(t, name)))
	d.DisallowUnknownFields()
	var p iamPolicy
	require.NoError(t, d.Decode(&p), name)
	require.False(t, d.More(), name+": one document")
	require.Equal(t, "2012-10-17", p.Version)
	require.NotEmpty(t, p.Statement)
	return p
}

// allowing returns the Allow statements that list action by its name.
func (p iamPolicy) allowing(action string) []iamStatement {
	var out []iamStatement
	for _, s := range p.Statement {
		if s.Effect == "Allow" && slices.Contains(s.Action, action) {
			out = append(out, s)
		}
	}
	return out
}

func (s iamStatement) condition(operator, key string) []string { return s.Condition[operator][key] }

// eksRoleNames returns the names the module gives its roles, split by who may assume them: an AWS service, which
// needs the role passed to it, or a person, who needs to assume it.
func eksRoleNames(t *testing.T) (passed, assumed []string) {
	t.Helper()
	name := regexp.MustCompile(`(?m)^\s*name\s*=\s*"\$\{var\.cluster_name\}-([a-z-]+)"`)
	for _, b := range resourceBlocks(eksSource(t)) {
		if b.typ != "aws_iam_role" {
			continue
		}
		m := name.FindStringSubmatch(b.body)
		require.NotNil(t, m, b.name)
		arn := "arn:aws:iam::<account-id>:role/<cluster-name>-" + m[1]
		if strings.Contains(b.body, "Principal = { Service = ") {
			passed = append(passed, arn)
		} else {
			assumed = append(assumed, arn)
		}
	}
	require.NotEmpty(t, passed)
	require.NotEmpty(t, assumed)
	slices.Sort(passed)
	slices.Sort(assumed)
	return passed, assumed
}

func sortedResources(statements []iamStatement) []string {
	var out []string
	for _, s := range statements {
		out = append(out, s.Resource...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func TestEKSPolicies(t *testing.T) {
	t.Parallel()

	t.Run("every resource type of the module has an entry in the table, and no other", func(t *testing.T) {
		t.Parallel()
		var inModule, inTable []string
		for _, b := range resourceBlocks(eksSource(t)) {
			inModule = append(inModule, b.typ)
		}
		for typ, actions := range eksProvisionerActions {
			inTable = append(inTable, typ)
			assert.NotEmpty(t, actions, typ)
		}
		slices.Sort(inModule)
		slices.Sort(inTable)
		assert.Equal(t, inTable, slices.Compact(inModule))
	})

	t.Run("the provisioner allows each action of the table", func(t *testing.T) {
		t.Parallel()
		p := eksPolicy(t, eksProvisionerPolicy)
		for typ, actions := range eksProvisionerActions {
			for _, action := range actions {
				assert.NotEmpty(t, p.allowing(action), "%s needs %s", typ, action)
			}
		}
	})

	t.Run("neither policy allows an action that nothing needs", func(t *testing.T) {
		t.Parallel()
		allowed := func(name string) []string {
			var out []string
			for _, s := range eksPolicy(t, name).Statement {
				if s.Effect == "Allow" {
					out = append(out, s.Action...)
				}
			}
			slices.Sort(out)
			return slices.Compact(out)
		}
		needed := slices.Concat(slices.Collect(maps.Values(eksProvisionerActions))...)
		needed = slices.AppendSeq(needed, maps.Values(eksScanIAM))
		// What the provider reads or undoes beside the needs of one resource type, and the cluster's two roles.
		needed = append(needed, "ec2:DeleteTags", "ec2:DescribeInstanceTypes", "iam:ListRoleTags", "sts:AssumeRole")
		assert.Subset(t, needed, allowed(eksProvisionerPolicy))
		assert.Equal(t, []string{
			"autoscaling:DescribeAutoScalingGroups",
			"ec2:AssignPrivateIpAddresses", "ec2:AttachNetworkInterface", "ec2:AttachVolume",
			"ec2:CreateNetworkInterface", "ec2:CreateTags", "ec2:CreateVolume", "ec2:DeleteNetworkInterface",
			"ec2:DeleteTags", "ec2:DeleteVolume", "ec2:Describe*", "ec2:DetachNetworkInterface", "ec2:DetachVolume",
			"ec2:GetAwsNetworkPerformanceData", "ec2:ModifyNetworkInterfaceAttribute", "ec2:ModifyVolume",
			"ec2:UnassignPrivateIpAddresses", "ecr:BatchCheckLayerAvailability", "ecr:BatchGetImage",
			"ecr:BatchImportUpstreamImage", "ecr:GetAuthorizationToken", "ecr:GetDownloadUrlForLayer",
			"eks-auth:AssumeRoleForPodIdentity", "eks:DescribeCluster",
		}, allowed(eksBoundaryPolicy))
	})

	t.Run("the provisioner lists each read of the leftover scan by name, for every region", func(t *testing.T) {
		t.Parallel()
		p := eksPolicy(t, eksProvisionerPolicy)
		require.Len(t, eksScanOperations, 7)
		for _, op := range eksScanOperations {
			action := eksScanIAM[op]
			require.NotEmpty(t, action, "no IAM action known for %q", op)
			everywhere := slices.ContainsFunc(p.allowing(action), func(s iamStatement) bool {
				return len(s.Condition) == 0 && slices.ContainsFunc(s.Resource, func(r string) bool {
					parts := strings.Split(r, ":")
					return r == "*" || (len(parts) > 3 && (parts[3] == "*" || parts[3] == ""))
				})
			})
			assert.True(t, everywhere, "%s is needed in every region", action)
		}
	})

	for _, name := range []string{eksProvisionerPolicy, eksBoundaryPolicy} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			t.Run("names no account, region or ARN of a real deployment", func(t *testing.T) {
				t.Parallel()
				text := eksPolicyText(t, name)
				assert.NotRegexp(t, `[0-9]{12}`, text)
				assert.NotRegexp(t, `\b(af|ap|ca|cn|eu|il|me|mx|sa|us)(-gov)?-[a-z]+-[0-9]\b`, text)
				for _, s := range eksPolicy(t, name).Statement {
					values := slices.Clone(s.Resource)
					for _, keys := range s.Condition {
						for _, v := range keys {
							values = append(values, v...)
						}
					}
					for _, v := range values {
						if !strings.HasPrefix(v, "arn:") {
							continue
						}
						parts := strings.SplitN(v, ":", 6)
						require.Len(t, parts, 6, v)
						assert.Contains(t, []string{"<region>", "", "*"}, parts[3], v)
						accounts := []string{"<account-id>", "", "aws"}
						if parts[2] == "ecr" { // EKS keeps the add-on images in accounts of its own
							accounts = append(accounts, "*")
						}
						assert.Contains(t, accounts, parts[4], v)
					}
				}
			})

			t.Run("has the effects, resources and conditions of the table, statement by statement", func(t *testing.T) {
				t.Parallel()
				got := map[string]iamStatement{}
				for _, s := range eksPolicy(t, name).Statement {
					require.NotContains(t, got, s.Sid, "a statement ID used twice")
					got[s.Sid] = iamStatement{Effect: s.Effect, Resource: s.Resource, Condition: s.Condition}
				}
				assert.Equal(t, eksStatements()[name], got)
			})

			t.Run("allows no action by a wildcard", func(t *testing.T) {
				t.Parallel()
				for _, s := range eksPolicy(t, name).Statement {
					assert.NotEmpty(t, s.Action, s.Sid)
					assert.NotContains(t, s.Action, "*", s.Sid)
					if s.Effect != "Allow" {
						continue
					}
					for _, a := range s.Action {
						if name == eksBoundaryPolicy && a == "ec2:Describe*" {
							continue // a ceiling over the reads of AWS's managed policies, which change
						}
						assert.NotContains(t, a, "*", s.Sid)
					}
				}
			})

			t.Run("says why each action on every resource is not narrower", func(t *testing.T) {
				t.Parallel()
				explained := map[string]bool{}
				for _, line := range strings.Split(readRepoFile(t, "docs", "eks.md"), "\n") {
					if strings.HasPrefix(line, "|") {
						for _, m := range regexp.MustCompile("`([a-z0-9-]+:[A-Za-z*]+)`").FindAllStringSubmatch(line, -1) {
							explained[m[1]] = true
						}
					}
				}
				for _, s := range eksPolicy(t, name).Statement {
					if s.Effect == "Allow" && slices.Contains(s.Resource, "*") {
						for _, a := range s.Action {
							assert.True(t, explained[a], "no line of a table says why %s is on *", a)
						}
					}
				}
			})

			t.Run("fits where the document puts it, with the longest names", func(t *testing.T) {
				t.Parallel()
				text := strings.NewReplacer("<account-id>", strings.Repeat("0", 12), "<region>", strings.Repeat("r", 14),
					"<cluster-name>", strings.Repeat("c", 25)).Replace(eksPolicyText(t, name))
				size := len(regexp.MustCompile(`\s`).ReplaceAllString(text, ""))
				// The boundary must be a managed policy. The provisioner is an inline policy of a role.
				limit := map[string]int{eksBoundaryPolicy: 6144, eksProvisionerPolicy: 10240}[name]
				assert.LessOrEqual(t, size, limit, "IAM counts no white space")
			})
		})
	}

	t.Run("roles are made only under the boundary, with the module's managed policies", func(t *testing.T) {
		t.Parallel()
		p := eksPolicy(t, eksProvisionerPolicy)
		boundary := []string{"arn:aws:iam::<account-id>:policy/" + eksBoundaryPolicy}
		assert.Contains(t, eksSource(t), `default     = "`+eksBoundaryPolicy+`"`, "the module's default name")
		// With this one the holder could put a role that is not theirs under the boundary, and then change it.
		assert.Empty(t, p.allowing("iam:PutRolePermissionsBoundary"))
		for _, action := range []string{
			"iam:CreateRole", "iam:UpdateRole", "iam:UpdateAssumeRolePolicy", "iam:DeleteRole",
			"iam:PutRolePolicy", "iam:DeleteRolePolicy", "iam:AttachRolePolicy", "iam:DetachRolePolicy",
		} {
			statements := p.allowing(action)
			require.NotEmpty(t, statements, action)
			for _, s := range statements {
				assert.Equal(t, boundary, s.condition("ArnEquals", "iam:PermissionsBoundary"), "%s in %s", action, s.Sid)
				assert.Equal(t, []string{"arn:aws:iam::<account-id>:role/<cluster-name>-*"}, []string(s.Resource), "%s in %s", action, s.Sid)
			}
		}
		managed := regexp.MustCompile(`arn:aws:iam::aws:policy/[A-Za-z0-9_/.-]+`).FindAllString(eksSource(t), -1)
		slices.Sort(managed)
		require.NotEmpty(t, managed)
		for _, action := range []string{"iam:AttachRolePolicy", "iam:DetachRolePolicy"} {
			for _, s := range p.allowing(action) {
				got := slices.Sorted(slices.Values(s.condition("ArnEquals", "iam:PolicyARN")))
				assert.Equal(t, slices.Compact(managed), got, "%s in %s", action, s.Sid)
			}
		}
	})

	t.Run("starts instances in the cluster's network only, and never from the account's own disks", func(t *testing.T) {
		t.Parallel()
		p := eksPolicy(t, eksProvisionerPolicy)
		require.NotEmpty(t, p.allowing("ec2:RunInstances"))
		for _, s := range p.allowing("ec2:RunInstances") {
			for _, r := range s.Resource {
				if strings.HasSuffix(r, ":subnet/*") || strings.HasSuffix(r, ":security-group/*") || strings.HasSuffix(r, ":*") {
					ours := append(s.condition("StringEquals", "aws:ResourceTag/drydock:cluster"),
						s.condition("StringEquals", "aws:ResourceTag/aws:eks:cluster-name")...)
					assert.Equal(t, []string{"<cluster-name>"}, ours, "%s: %s", s.Sid, r)
				} else {
					assert.NotEmpty(t, s.condition("ArnLike", "ec2:LaunchTemplate"), "%s: %s", s.Sid, r)
				}
			}
		}
		var denied []string
		for _, s := range p.Statement {
			if s.Effect == "Deny" && slices.Contains(s.Action, "ec2:RunInstances") {
				assert.Equal(t, map[string]map[string]iamStrings{"StringEquals": {"ec2:Owner": {"<account-id>"}}}, s.Condition, s.Sid)
				denied = append(denied, s.Resource...)
			}
		}
		assert.ElementsMatch(t, []string{"arn:aws:ec2:<region>::image/*", "arn:aws:ec2:<region>::snapshot/*"}, denied)
	})

	t.Run("reads the settings of the cluster's VPC only", func(t *testing.T) {
		t.Parallel()
		// Of the reads the module needs from EC2, this one alone takes a resource, so it is not on *.
		statements := eksPolicy(t, eksProvisionerPolicy).allowing("ec2:DescribeVpcAttribute")
		require.Len(t, statements, 1)
		assert.Equal(t, "ChangeTagged", statements[0].Sid, "the table holds its resource and its condition")
	})

	t.Run("makes a cluster only with its tag and in its region, on a resource of *", func(t *testing.T) {
		t.Parallel()
		// eks:CreateCluster takes no resource, so a statement that names the cluster might never match it.
		statements := eksPolicy(t, eksProvisionerPolicy).allowing("eks:CreateCluster")
		require.Len(t, statements, 1)
		assert.Equal(t, "CreateClusterTagged", statements[0].Sid, "the table holds its resource and its condition")
	})

	t.Run("passes the service roles to their services and assumes the two roles of people", func(t *testing.T) {
		t.Parallel()
		p := eksPolicy(t, eksProvisionerPolicy)
		passed, assumed := eksRoleNames(t)
		require.NotEmpty(t, p.allowing("iam:PassRole"))
		for _, s := range p.allowing("iam:PassRole") {
			assert.NotEmpty(t, s.condition("StringEquals", "iam:PassedToService"), s.Sid)
		}
		assert.Equal(t, passed, sortedResources(p.allowing("iam:PassRole")))
		assert.Equal(t, assumed, sortedResources(p.allowing("sts:AssumeRole")))
		for _, s := range p.allowing("iam:CreateServiceLinkedRole") {
			assert.NotEmpty(t, s.condition("StringEquals", "iam:AWSServiceName"), s.Sid)
		}
	})

	t.Run("only creates and reads the service-linked roles", func(t *testing.T) {
		t.Parallel()
		p := eksPolicy(t, eksProvisionerPolicy)
		var actions []string
		for _, s := range p.Statement {
			linked := func(r string) bool { return strings.Contains(r, ":role/aws-service-role/") }
			if s.Effect == "Allow" && slices.ContainsFunc(s.Resource, linked) {
				actions = append(actions, s.Action...)
			}
		}
		assert.ElementsMatch(t, []string{"iam:CreateServiceLinkedRole", "iam:GetRole"}, actions)
		// The read of the module's own roles is a right of its own, which the one above must not stand in for.
		assert.Contains(t, sortedResources(p.allowing("iam:GetRole")), "arn:aws:iam::<account-id>:role/<cluster-name>-*")
	})

	t.Run("cannot change its own role or the boundary", func(t *testing.T) {
		t.Parallel()
		var denied []string
		for _, s := range eksPolicy(t, eksProvisionerPolicy).Statement {
			if s.Effect == "Deny" && slices.Contains(s.Action, "iam:*") && len(s.Condition) == 0 {
				denied = append(denied, s.Resource...)
			}
		}
		assert.Contains(t, denied, "arn:aws:iam::<account-id>:policy/"+eksBoundaryPolicy)
		assert.Contains(t, denied, "arn:aws:iam::<account-id>:role/drydock-provisioner")
	})

	t.Run("the boundary gives no role any right in IAM or STS", func(t *testing.T) {
		t.Parallel()
		for _, s := range eksPolicy(t, eksBoundaryPolicy).Statement {
			for _, a := range s.Action {
				assert.NotRegexp(t, `^(iam|sts|organizations|account):`, a, s.Sid)
			}
		}
	})
}
