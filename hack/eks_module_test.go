package hack_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Nothing here calls AWS or runs tofu: the checks of infra/aws/eks read the committed files.

const (
	eksModuleDir = "infra/aws/eks"
	eksExample   = "eks.tfvars.example"
	// eksExampleEndpoint is the only API server address a file of the module may hold.
	eksExampleEndpoint = "https://0123456789ABCDEF0123456789ABCDEF.gr7.us-east-1.eks.amazonaws.com"
)

// eksResourceTypes is the closed list of types the module may create. A new type fails
// TestEKSModuleCreatesOnlyTheListedTypes until the list changes, which a reviewer then sees.
var eksResourceTypes = []string{
	"aws_vpc", "aws_subnet", "aws_internet_gateway", "aws_eip", "aws_nat_gateway",
	"aws_route_table", "aws_route", "aws_route_table_association", "aws_vpc_endpoint",
	"aws_default_security_group", "aws_cloudwatch_log_group",
	"aws_iam_role", "aws_iam_role_policy_attachment", "aws_eks_cluster",
	"aws_launch_template", "aws_eks_node_group", "aws_eks_addon", "aws_iam_role_policy",
	"aws_eks_access_entry", "aws_eks_access_policy_association",
}

// eksUnnamedTypes are the allowed types that take neither a name nor tags.
var eksUnnamedTypes = []string{"aws_route", "aws_route_table_association", "aws_iam_role_policy_attachment"}

// eksFiles returns the module's root .tf files by name.
func eksFiles(t *testing.T) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(repoRoot(t), filepath.FromSlash(eksModuleDir)))
	require.NoError(t, err)
	out := map[string]string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".tf") {
			continue
		}
		out[e.Name()] = readRepoFile(t, eksModuleDir, e.Name())
	}
	require.NotEmpty(t, out)
	return out
}

func eksSource(t *testing.T) string {
	t.Helper()
	files := eksFiles(t)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		b.WriteString(files[n])
		b.WriteString("\n")
	}
	return b.String()
}

// eksUnlistedTypes returns every resource of src whose type the module may not create.
func eksUnlistedTypes(src string) []string {
	var out []string
	for _, b := range resourceBlocks(src) {
		if !slices.Contains(eksResourceTypes, b.typ) {
			out = append(out, b.typ+"."+b.name)
		}
	}
	return out
}

func TestEKSModuleCreatesOnlyTheListedTypes(t *testing.T) {
	t.Parallel()

	t.Run("the check finds an unlisted type", func(t *testing.T) {
		src := "resource \"aws_vpc\" \"a\" {\n}\nresource \"aws_kms_key\" \"b\" {\n}\n"
		assert.Equal(t, []string{"aws_kms_key.b"}, eksUnlistedTypes(src))
	})
	t.Run("only the listed types, and each of them", func(t *testing.T) {
		src := eksSource(t)
		assert.Empty(t, eksUnlistedTypes(src))
		blocks := resourceBlocks(src)
		assert.Len(t, blocks, len(regexp.MustCompile(`(?m)^\s*resource\s`).FindAllString(src, -1)), "every resource header was parsed")
		seen := map[string]int{}
		for _, b := range blocks {
			seen[b.typ]++
		}
		for _, typ := range eksResourceTypes {
			assert.Positive(t, seen[typ], "%s is in eksResourceTypes but the module has none", typ)
		}
	})
	t.Run("one NAT gateway and one Elastic IP", func(t *testing.T) {
		count := map[string]int{}
		for _, b := range resourceBlocks(eksSource(t)) {
			if b.typ != "aws_nat_gateway" && b.typ != "aws_eip" {
				continue
			}
			count[b.typ]++
			assert.NotRegexp(t, `(?m)^\s*(count|for_each)\s*=`, b.body, "%s.%s is one object", b.typ, b.name)
		}
		assert.Equal(t, map[string]int{"aws_nat_gateway": 1, "aws_eip": 1}, count)
	})
	t.Run("no file the checks do not read", func(t *testing.T) {
		// OpenTofu loads these beside the .tf files.
		for _, pattern := range []string{"*.tf.json", "*.tofu", "*.tofu.json"} {
			found, err := filepath.Glob(filepath.Join(repoRoot(t), filepath.FromSlash(eksModuleDir), pattern))
			require.NoError(t, err)
			assert.Empty(t, found, pattern)
		}
	})
}

var eksDataOrModule = regexp.MustCompile(`(?m)^\s*(?:data|module)\s+"[^"]*"`)

func TestEKSModuleHasNoDataSourceOrModule(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, src string
		want      int
	}{
		{name: "a data source", src: "data \"aws_caller_identity\" \"me\" {}\n", want: 1},
		{name: "a data source inside a check", src: "check \"c\" {\n  data \"aws_region\" \"here\" {}\n}\n", want: 1},
		{name: "a child module", src: "module \"vpc\" {\n  source = \"./vpc\"\n}\n", want: 1},
		{name: "neither", src: "# data \"x\" is not used\nresource \"aws_vpc\" \"main\" {}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Len(t, eksDataOrModule.FindAllString(tc.src, -1), tc.want)
		})
	}
	t.Run("the module", func(t *testing.T) {
		// A data source returns invented values under a mocked provider, and a child module hides resources.
		assert.Empty(t, eksDataOrModule.FindAllString(eksSource(t), -1))
	})
}

var (
	eksComment  = regexp.MustCompile(`(?m)^\s*(#|//).*$`)
	eksNameLine = regexp.MustCompile(`(?m)(?:^|[\s{,])([A-Za-z_]*[Nn]ame(?:_prefix)?)\s*=\s*("[^"]*"|[^\s,}]+)`)
)

// eksFixedNames name what AWS or the node's image already has, not an object of the module: an add-on of
// EKS, and the root device of the AL2023 image.
var eksFixedNames = []string{
	`addon_name = "vpc-cni"`, `addon_name = "kube-proxy"`, `addon_name = "eks-pod-identity-agent"`,
	`addon_name = "coredns"`, `addon_name = "aws-ebs-csi-driver"`, `device_name = "/dev/xvda"`,
}

// eksModuleNames take the name of a resource of the module, which carries the cluster name itself.
var eksModuleNames = []string{"cluster_name = aws_eks_cluster.main.name", "name = aws_launch_template.node.name"}

// eksNameArguments returns the name arguments of a resource block's body, the Name tag among them, and
// those of them that do not carry the cluster name. service_name names an AWS service, and eksFixedNames
// likewise name no object of the module.
func eksNameArguments(body string) (all, foreign []string) {
	for _, m := range eksNameLine.FindAllStringSubmatch(eksComment.ReplaceAllString(body, ""), -1) {
		key, value := m[1], m[2]
		argument := key + " = " + value
		if key == "service_name" || slices.Contains(eksFixedNames, argument) {
			continue
		}
		all = append(all, argument)
		quoted := strings.HasPrefix(value, `"`) && strings.Contains(value, "${var.cluster_name}")
		if value != "var.cluster_name" && !quoted && !slices.Contains(eksModuleNames, argument) {
			foreign = append(foreign, argument)
		}
	}
	return all, foreign
}

func TestEKSModuleTagsAndNames(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, body   string
		all, foreign int
	}{
		{name: "a fixed name", body: `  name = "cluster"`, all: 1, foreign: 1},
		{name: "a name from a local", body: `  name = local.name`, all: 1, foreign: 1},
		{name: "a fixed prefix", body: `  name_prefix = "drydock-"`, all: 1, foreign: 1},
		{name: "a fixed Name tag on one line", body: `  tags = { Name = "vpc" }`, all: 1, foreign: 1},
		{name: "another argument ending in name", body: `  node_group_name = "system"`, all: 1, foreign: 1},
		{name: "a name in the string only", body: `  name = "var.cluster_name-node"`, all: 1, foreign: 1},
		{name: "the cluster name", body: `  name = var.cluster_name`, all: 1},
		{name: "a name with the cluster name", body: `  name = "/aws/eks/${var.cluster_name}/cluster"`, all: 1},
		{name: "a Name tag with the cluster name", body: `  tags = { Name = "${var.cluster_name}-vpc" }`, all: 1},
		{name: "the name of an AWS service", body: `  service_name = "com.amazonaws.${var.region}.s3"`},
		{name: "a comment", body: `  # name = "cluster"`},
		{name: "a reference to a name", body: `  role = aws_iam_role.cluster.name`},
		{name: "the cluster's own name", body: `  cluster_name = aws_eks_cluster.main.name`, all: 1},
		{name: "another cluster's name", body: `  cluster_name = aws_eks_cluster.other.name`, all: 1, foreign: 1},
		{name: "a fixed cluster", body: `  cluster_name = "other"`, all: 1, foreign: 1},
		{name: "the cluster's name under another key", body: `  node_group_name = aws_eks_cluster.main.name`, all: 1, foreign: 1},
		{name: "the launch template's name", body: `  name    = aws_launch_template.node.name`, all: 1},
		{name: "an add-on of EKS", body: `  addon_name = "vpc-cni"`},
		{name: "an add-on the module does not install", body: `  addon_name = "amazon-cloudwatch-observability"`, all: 1, foreign: 1},
		{name: "the root device", body: `    device_name = "/dev/xvda"`},
		{name: "another device", body: `    device_name = "/dev/sdf"`, all: 1, foreign: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			all, foreign := eksNameArguments(tc.body)
			assert.Len(t, all, tc.all, all)
			assert.Len(t, foreign, tc.foreign, foreign)
		})
	}

	t.Run("every name carries the cluster name", func(t *testing.T) {
		blocks := resourceBlocks(eksSource(t))
		require.NotEmpty(t, blocks)
		for _, b := range blocks {
			all, foreign := eksNameArguments(b.body)
			assert.Empty(t, foreign, "%s.%s", b.typ, b.name)
			if !slices.Contains(eksUnnamedTypes, b.typ) {
				assert.NotEmpty(t, all, "%s.%s needs a name or a Name tag", b.typ, b.name)
			}
		}
	})
	t.Run("the provider tags every resource with the cluster", func(t *testing.T) {
		src := eksSource(t)
		assert.Len(t, regexp.MustCompile(`(?m)^\s*provider\s+"`).FindAllString(src, -1), 1, "a second provider would need the tag too")
		provider := blockAfter(t, src, `provider "aws" {`)
		assert.Regexp(t, `default_tags\s*\{\s*tags\s*=\s*\{\s*"drydock:cluster"\s*=\s*var\.cluster_name\s*\}\s*\}`, provider)
		for _, m := range regexp.MustCompile(`"drydock:cluster"\s*=\s*([^\s,}]+)`).FindAllStringSubmatch(src, -1) {
			assert.Equal(t, "var.cluster_name", m[1], "the cluster tag names this cluster")
		}
	})
}

var (
	eksAccountNumber = regexp.MustCompile(`[0-9]{12}`)
	eksRegionShaped  = regexp.MustCompile(`\b[a-z]{2}(?:-[a-z]+)+-[0-9]`)
	eksIPv4          = regexp.MustCompile(`\b(?:[0-9]{1,3}\.){3}[0-9]{1,3}(?:/[0-9]{1,2})?`)
	eksEndpoint      = regexp.MustCompile(`https://[A-Za-z0-9.-]+\.eks\.amazonaws\.com`)
)

// eksPrivateFacts returns each account number, region, IPv4 address and API server address that text may
// not hold, by the rule for the module's code or by the one for its example and tests. The rules are
// called by name: a func value here would put every func(string) bool of the package on gosec's taint path.
func eksPrivateFacts(text string, code bool) []string {
	var out []string
	for _, re := range []*regexp.Regexp{eksAccountNumber, eksRegionShaped, eksIPv4, eksEndpoint} {
		for _, fact := range re.FindAllString(text, -1) {
			allowed := eksSyntheticFact(fact)
			if code {
				allowed = eksCodeFact(fact)
			}
			if !allowed {
				out = append(out, fact)
			}
		}
	}
	return out
}

// eksCodeFact allows what the module's code may hold: the route and refusal of every address, and the
// default range of the VPC.
func eksCodeFact(fact string) bool {
	return fact == "0.0.0.0/0" || fact == "10.64.0.0/16"
}

// eksSyntheticFact allows what the example and the tests may hold: documentation accounts and addresses,
// private addresses, the example Region, and xx-test-1, which is no Region.
func eksSyntheticFact(fact string) bool {
	return slices.Contains(documentationAccounts, fact) || fact == "us-east-1" || fact == "xx-test-1" ||
		strings.HasPrefix(fact, "203.0.113.") || strings.HasPrefix(fact, "10.") || fact == "0.0.0.0/0" ||
		fact == eksExampleEndpoint
}

func TestEKSModuleHoldsNoPrivateFact(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, text string
		code       bool
		want       []string
	}{
		{name: "code: an account", text: `x = "999988887777"`, code: true, want: []string{"999988887777"}},
		{name: "code: even a documentation account", text: `x = "111122223333"`, code: true, want: []string{"111122223333"}},
		{name: "code: a zone names its region", text: `x = "us-east-1a"`, code: true, want: []string{"us-east-1"}},
		{name: "code: an address", text: `x = ["203.0.113.7/32"]`, code: true, want: []string{"203.0.113.7/32"}},
		{name: "code: an API server", text: eksExampleEndpoint, code: true, want: []string{"us-east-1", eksExampleEndpoint}},
		{name: "code: what it may hold", text: `"0.0.0.0/0" "10.64.0.0/16" "eks.amazonaws.com" "1.37" "2012-10-17"`, code: true},
		{name: "synthetic values", text: `"111122223333" "us-east-1a" "203.0.113.7/32" ` + eksExampleEndpoint},
		{
			name: "anything else", text: `"999988887777" "xx-other-1a" "198.51.100.1" "https://abc.eks.amazonaws.com"`,
			want: []string{"999988887777", "xx-other-1", "198.51.100.1", "https://abc.eks.amazonaws.com"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, eksPrivateFacts(tc.text, tc.code))
		})
	}

	t.Run("the module", func(t *testing.T) {
		seen := map[string]bool{}
		err := filepath.WalkDir(filepath.Join(repoRoot(t), filepath.FromSlash(eksModuleDir)), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == ".terraform" {
					return fs.SkipDir
				}
				return nil
			}
			if d.Name() == ".terraform.lock.hcl" {
				return nil // provider zip hashes are hex digests that can hold twelve digits in a row
			}
			data, readErr := os.ReadFile(path) //nolint:gosec // repo file found by the walk
			require.NoError(t, readErr)
			seen[filepath.Ext(d.Name())] = true
			assert.Empty(t, eksPrivateFacts(string(data), strings.HasSuffix(d.Name(), ".tf")), path)
			return nil
		})
		require.NoError(t, err)
		assert.True(t, seen[".tf"] && seen[".example"] && seen[".hcl"], "the walk read the code, the example and the tests: %v", seen)
	})
	t.Run("the example sets synthetic values only", func(t *testing.T) {
		got := map[string]string{}
		for _, m := range regexp.MustCompile(`(?m)^([a-z_]+)\s*=\s*(.+)$`).FindAllStringSubmatch(readRepoFile(t, eksModuleDir, eksExample), -1) {
			got[m[1]] = m[2]
		}
		assert.Equal(t, map[string]string{
			"aws_account_id":              `"111122223333"`,
			"region":                      `"us-east-1"`,
			"availability_zones":          `["us-east-1a", "us-east-1b"]`,
			"api_allowed_cidrs":           `["203.0.113.7/32"]`,
			"operator_trusted_principals": `["arn:aws:iam::111122223333:role/drydock-provisioner"]`,
			"caller_trusted_principals":   `["arn:aws:iam::111122223333:role/drydock-provisioner"]`,
		}, got)
	})
}

func TestEKSModuleClusterIsMadeAfterWhatItNeeds(t *testing.T) {
	t.Parallel()
	var cluster string
	for _, b := range resourceBlocks(eksSource(t)) {
		if b.typ == "aws_eks_cluster" {
			cluster = b.body
		}
	}
	require.NotEmpty(t, cluster)
	// Without the first, EKS makes the log group itself, one that never expires.
	assert.Regexp(t, `depends_on\s*=\s*\[[^\]]*\baws_cloudwatch_log_group\.cluster\b`, cluster)
	assert.Regexp(t, `depends_on\s*=\s*\[[^\]]*\baws_iam_role_policy_attachment\.cluster\b`, cluster)
}

func TestEKSModuleNodesAndAddonsAreMadeAfterWhatTheyNeed(t *testing.T) {
	t.Parallel()
	// A node that boots before its network add-ons, its policies or its route out never joins. A destroy that
	// removes the NAT gateway's own route out first cuts that way out while nodes are still being removed.
	node := []string{
		"aws_eks_addon.vpc_cni", "aws_eks_addon.kube_proxy", "aws_iam_role_policy_attachment.node",
		"aws_route.private", "aws_route_table_association.private",
	}
	blocks := map[string]string{}
	for _, b := range resourceBlocks(eksSource(t)) {
		blocks[b.typ+"."+b.name] = b.body
	}
	for _, tc := range []struct {
		resource string
		after    []string
	}{
		{resource: "aws_nat_gateway.main", after: []string{"aws_route.public", "aws_route_table_association.public"}},
		{resource: "aws_eks_node_group.system", after: node},
		{resource: "aws_eks_node_group.worker", after: node},
		{resource: "aws_eks_addon.coredns", after: []string{"aws_eks_node_group.system"}},
		{
			resource: "aws_eks_addon.ebs_csi",
			after: []string{
				"aws_eks_node_group.system", "aws_eks_addon.pod_identity_agent",
				"aws_iam_role_policy_attachment.ebs_csi", "aws_iam_role_policy.ebs_csi",
			},
		},
	} {
		t.Run(tc.resource, func(t *testing.T) {
			require.NotEmpty(t, blocks[tc.resource])
			for _, dependency := range tc.after {
				assert.Regexp(t, `depends_on\s*=\s*\[[^\]]*`+regexp.QuoteMeta(dependency)+`\b`, blocks[tc.resource])
			}
		})
	}
}

// eksAddons returns the add-on of each aws_eks_addon of src, and each of those that pins a version.
func eksAddons(src string) (names, pinned []string) {
	for _, b := range resourceBlocks(src) {
		if b.typ != "aws_eks_addon" {
			continue
		}
		name := strings.Trim(eksArgument(b.body, "addon_name"), `"`)
		names = append(names, name)
		if eksArgument(b.body, "addon_version") != "" {
			pinned = append(pinned, name)
		}
	}
	return names, pinned
}

// eksArgument returns the value of the argument key of a resource block's body, or "".
func eksArgument(body, key string) string {
	m := regexp.MustCompile(`(?m)^\s*` + key + `\s*=\s*(.*?)\s*$`).FindStringSubmatch(eksComment.ReplaceAllString(body, ""))
	if m == nil {
		return ""
	}
	return m[1]
}

func TestEKSModuleAddons(t *testing.T) {
	t.Parallel()
	t.Run("the check finds a pinned version", func(t *testing.T) {
		names, pinned := eksAddons("resource \"aws_eks_addon\" \"a\" {\n  addon_name    = \"coredns\"\n  addon_version = \"v1\"\n}\n")
		assert.Equal(t, []string{"coredns"}, names)
		assert.Equal(t, []string{"coredns"}, pinned)
	})
	t.Run("exactly five, none pinned", func(t *testing.T) {
		names, pinned := eksAddons(eksSource(t))
		assert.ElementsMatch(t, []string{"vpc-cni", "kube-proxy", "eks-pod-identity-agent", "coredns", "aws-ebs-csi-driver"}, names)
		assert.Empty(t, pinned, "EKS picks each version")
	})
}

// eksAWSPolicies is every policy of AWS's own that the module may name. The EBS driver's is V2: the older
// one under service-role/ reaches every volume of the account.
var eksAWSPolicies = []string{
	"arn:aws:iam::aws:policy/AmazonEKSClusterPolicy",
	"arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy",
	"arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryPullOnly",
	"arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy",
	"arn:aws:iam::aws:policy/AmazonEBSCSIDriverPolicyV2",
	"arn:aws:eks::aws:cluster-access-policy/AmazonEKSClusterAdminPolicy",
}

var eksAWSPolicy = regexp.MustCompile(`arn:aws:[a-z]+::aws:[A-Za-z0-9_/-]+`)

// eksUnlistedPolicies returns each AWS policy that src names and the module may not.
func eksUnlistedPolicies(src string) []string {
	var out []string
	for _, arn := range eksAWSPolicy.FindAllString(eksComment.ReplaceAllString(src, ""), -1) {
		if !slices.Contains(eksAWSPolicies, arn) {
			out = append(out, arn)
		}
	}
	return out
}

func TestEKSModuleNamesOnlyTheListedAWSPolicies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, arn string }{
		{name: "the older EBS driver policy", arn: "arn:aws:iam::aws:policy/service-role/AmazonEBSCSIDriverPolicy"},
		{name: "a wide policy", arn: "arn:aws:iam::aws:policy/ReadOnlyAccess"},
		{name: "another access policy", arn: "arn:aws:eks::aws:cluster-access-policy/AmazonEKSViewPolicy"},
	} {
		t.Run("the check finds "+tc.name, func(t *testing.T) {
			assert.Equal(t, []string{tc.arn}, eksUnlistedPolicies(`policy_arn = "`+tc.arn+`"`))
		})
	}
	t.Run("the module", func(t *testing.T) {
		src := eksSource(t)
		assert.Empty(t, eksUnlistedPolicies(src))
		for _, arn := range eksAWSPolicies {
			assert.Contains(t, src, `"`+arn+`"`)
		}
	})
}

// eksRolesWithPolicies are the roles that may hold a policy: those that AWS's services assume.
var eksRolesWithPolicies = []string{"aws_iam_role.cluster.name", "aws_iam_role.node.name", "aws_iam_role.ebs_csi.name"}

var eksRoleOwnPolicy = regexp.MustCompile(`\b(?:inline_policy|managed_policy_arns)\b`)

// eksRights returns everything in src that could give the operator or the caller role a right in AWS, or
// anyone but the operator a right in the cluster.
func eksRights(src string) []string {
	var out []string
	var associations int
	for _, b := range resourceBlocks(src) {
		id := b.typ + "." + b.name
		switch b.typ {
		case "aws_iam_role_policy", "aws_iam_role_policy_attachment":
			if role := eksArgument(b.body, "role"); !slices.Contains(eksRolesWithPolicies, role) {
				out = append(out, id+" gives a policy to "+role)
			}
		case "aws_iam_role":
			if eksRoleOwnPolicy.MatchString(eksComment.ReplaceAllString(b.body, "")) {
				out = append(out, id+" holds a policy of its own")
			}
		case "aws_eks_access_policy_association":
			associations++
			if principal := eksArgument(b.body, "principal_arn"); principal != "aws_iam_role.operator.arn" {
				out = append(out, id+" gives an access policy to "+principal)
			}
		case "aws_eks_access_entry":
			groups := eksArgument(b.body, "kubernetes_groups")
			isCaller := eksArgument(b.body, "principal_arn") == "aws_iam_role.caller.arn"
			if groups != "" && (!isCaller || groups != `["drydock-callers"]`) {
				out = append(out, id+" joins "+groups)
			}
		}
	}
	if associations != 1 {
		out = append(out, strconv.Itoa(associations)+" access policy associations, not 1")
	}
	return out
}

func TestEKSModuleCallerHasNoRights(t *testing.T) {
	t.Parallel()
	block := func(typ, name, body string) string {
		return "resource \"" + typ + "\" \"" + name + "\" {\n" + body + "\n}\n"
	}
	operator := block("aws_eks_access_policy_association", "operator", "  principal_arn = aws_iam_role.operator.arn")
	for _, tc := range []struct {
		name, src string
		want      []string
	}{
		{name: "the operator's association alone", src: operator},
		{name: "no association", want: []string{"0 access policy associations, not 1"}},
		{
			name: "the caller's association",
			src:  operator + block("aws_eks_access_policy_association", "caller", "  principal_arn = aws_iam_role.caller.arn"),
			want: []string{
				"aws_eks_access_policy_association.caller gives an access policy to aws_iam_role.caller.arn",
				"2 access policy associations, not 1",
			},
		},
		{
			name: "a policy on the caller role",
			src:  operator + block("aws_iam_role_policy_attachment", "c", "  role = aws_iam_role.caller.name"),
			want: []string{"aws_iam_role_policy_attachment.c gives a policy to aws_iam_role.caller.name"},
		},
		{
			name: "an inline policy on the operator role",
			src:  operator + block("aws_iam_role_policy", "o", "  role = aws_iam_role.operator.id"),
			want: []string{"aws_iam_role_policy.o gives a policy to aws_iam_role.operator.id"},
		},
		{
			name: "a role named in a string",
			src:  operator + block("aws_iam_role_policy", "o", `  role = "${var.cluster_name}-caller"`),
			want: []string{`aws_iam_role_policy.o gives a policy to "${var.cluster_name}-caller"`},
		},
		{
			name: "a policy inside the role",
			src:  operator + block("aws_iam_role", "caller", "  managed_policy_arns = []"),
			want: []string{"aws_iam_role.caller holds a policy of its own"},
		},
		{
			name: "the caller in an admin group",
			src: operator + block("aws_eks_access_entry", "caller",
				"  principal_arn = aws_iam_role.caller.arn\n  kubernetes_groups = [\"drydock-callers\", \"admins\"]"),
			want: []string{`aws_eks_access_entry.caller joins ["drydock-callers", "admins"]`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, eksRights(tc.src))
		})
	}
	t.Run("the module", func(t *testing.T) {
		src := eksSource(t)
		assert.Empty(t, eksRights(src))
		assert.Contains(t, src, `resource "aws_iam_role" "operator"`)
		assert.Contains(t, src, `resource "aws_iam_role" "caller"`)
		assert.Contains(t, src, `resource "aws_eks_access_entry" "caller"`)
	})
}

var eksUserName = regexp.MustCompile(`\buser_name\s*=`)

func TestEKSModuleSetsNoUserName(t *testing.T) {
	t.Parallel()
	// drydock checks that the cluster knows its caller by the assumed role's ARN, EKS's default name.
	for _, tc := range []struct {
		name, src string
		want      int
	}{
		{name: "a user name", src: "  user_name = \"admin\"\n", want: 1},
		{name: "a comment", src: "  # user_name = \"admin\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Len(t, eksUserName.FindAllString(eksComment.ReplaceAllString(tc.src, ""), -1), tc.want)
		})
	}
	t.Run("the module", func(t *testing.T) {
		assert.Empty(t, eksUserName.FindAllString(eksComment.ReplaceAllString(eksSource(t), ""), -1))
	})
}

var eksCorefileHeredoc = regexp.MustCompile(`(?ms)^\s*coredns_corefile\s*=\s*<<-EOT\n(.*?\n)[ \t]*EOT$`)

// eksCorefile returns the module's Corefile as OpenTofu reads a <<- heredoc: the smallest indent of its
// lines removed from every line.
func eksCorefile(t *testing.T) string {
	t.Helper()
	m := eksCorefileHeredoc.FindStringSubmatch(eksSource(t))
	require.NotNil(t, m, "addons.tf holds coredns_corefile as a <<-EOT heredoc")
	lines := strings.SplitAfter(strings.TrimSuffix(m[1], "\n"), "\n")
	indent := len(m[1])
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			indent = min(indent, len(line)-len(strings.TrimLeft(line, " ")))
		}
	}
	var b strings.Builder
	for _, line := range lines {
		b.WriteString(line[min(indent, len(line)-len(strings.TrimLeft(line, " "))):])
	}
	return b.String() + "\n"
}

// eksSnapshotDNSState is what read_snapshot_dns of lib.sh says of a cluster whose Corefile is corefile.
func eksSnapshotDNSState(t *testing.T, corefile string) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "stub.json"), corednsConfigMap(t, corefile), 0o600)
	writeFile(t, filepath.Join(dir, "kubectl"), "#!/bin/bash\nexec /bin/cat \"${0%/*}/stub.json\"\n", 0o700)
	out, err := shellRun(t, `SCRATCH_HOME="$DIR" KUBECTL="$DIR/kubectl" JQ="$REAL_JQ"
read_snapshot_dns "$DIR/answer.json"
"$JQ" -r .state "$DIR/answer.json"`, "DIR="+dir, "REAL_JQ="+realJQ(t))
	require.NoError(t, err, out)
	return strings.TrimSpace(out)
}

func TestEKSModuleCorefileCarriesTheSnapshotLine(t *testing.T) {
	t.Parallel()
	out, err := shellRun(t, `printf '%s' "$SNAPSHOT_DNS_LINE"`)
	require.NoError(t, err, out)
	require.NotEmpty(t, out)
	line := out
	corefile := eksCorefile(t)
	require.True(t, strings.HasPrefix(corefile, ".:53 {\n"), corefile)

	for _, tc := range []struct{ name, corefile, want string }{
		{name: "the module's", corefile: corefile, want: "present"},
		{name: "without the line", corefile: strings.Replace(corefile, "    "+line+"\n", "", 1), want: "insert"},
		{
			name:     "with the line in another block",
			corefile: strings.Replace(corefile, "    "+line+"\n", "", 1) + "example.org:53 {\n    " + line + "\n}\n",
			want:     "other",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, eksSnapshotDNSState(t, tc.corefile))
		})
	}
	t.Run("the exact line, once", func(t *testing.T) {
		assert.Equal(t, 1, strings.Count(corefile, "\n    "+line+"\n"), corefile)
	})
}

func TestEKSModuleLockFile(t *testing.T) {
	t.Parallel()
	lock := readRepoFile(t, eksModuleDir, ".terraform.lock.hcl")
	assert.Contains(t, lock, `provider "registry.opentofu.org/hashicorp/aws"`)
	assert.Regexp(t, `(?m)^\s*version\s*=\s*"6\.75\.0"`, lock)
	assert.GreaterOrEqual(t, len(regexp.MustCompile(`(?m)^\s*"h1:[A-Za-z0-9+/]+=*",$`).FindAllString(lock, -1)), 3, "three platforms, three h1 hashes")

	versions := readRepoFile(t, eksModuleDir, "versions.tf")
	assert.Contains(t, versions, `version = "6.75.0"`)
	assert.Contains(t, versions, `backend "local" {}`)
}

func TestEKSModuleTofuTestsMockTheProvider(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob(filepath.Join(repoRoot(t), filepath.FromSlash(eksModuleDir), "tests", "*.tftest.hcl"))
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(files), 3)
	for _, f := range files {
		data, err := os.ReadFile(f) //nolint:gosec // repo file found by glob
		require.NoError(t, err)
		assert.Regexp(t, `(?m)^mock_provider "aws"`, string(data), "%s must mock the provider: no credential, no call", filepath.Base(f))
		assert.NotRegexp(t, `(?m)^provider "aws"`, string(data), filepath.Base(f))
	}
}

// writeEKSModule copies the two files of the module that check-versions.sh reads.
func (f *fixture) writeEKSModule(t *testing.T) {
	t.Helper()
	repo := repoRoot(t)
	for _, name := range []string{"versions.tf", "variables.tf"} {
		copyFile(t, filepath.Join(repo, eksModuleDir, name), filepath.Join(f.root, eksModuleDir, name), 0o600)
	}
}

// editEKSFile replaces the one match of re in a fixture's copy of a module file.
func (f *fixture) editEKSFile(t *testing.T, name string, re *regexp.Regexp, replacement string) {
	t.Helper()
	data := readFileString(t, filepath.Join(f.root, eksModuleDir, name))
	require.Len(t, re.FindAllString(data, -1), 1, "%s in %s", re, name)
	f.write(t, eksModuleDir+"/"+name, re.ReplaceAllString(data, replacement))
}

var eksKubernetesDefault = regexp.MustCompile(`(variable "kubernetes_version" \{[^}]*?)default\s*=\s*"[^"]*"`)

// setEKSKubernetesDefault changes the default of kubernetes_version in a fixture, for a test that moves
// KUBERNETES_VERSION.
func (f *fixture) setEKSKubernetesDefault(t *testing.T, value string) {
	t.Helper()
	f.editEKSFile(t, "variables.tf", eksKubernetesDefault, `${1}default = "`+value+`"`)
}

func TestCheckVersionsEKSModule(t *testing.T) {
	t.Parallel()
	pins := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	kubernetes := pins["KUBERNETES_VERSION"]
	minor := kubernetes[:strings.LastIndex(kubernetes, ".")]
	remove := func(name string) func(*testing.T, *fixture) {
		return func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(f.root, eksModuleDir, name)))
		}
	}
	edit := func(name, old, replacement string) func(*testing.T, *fixture) {
		return func(t *testing.T, f *fixture) {
			t.Helper()
			f.editEKSFile(t, name, regexp.MustCompile(regexp.QuoteMeta(old)), replacement)
		}
	}
	setDefault := func(value string) func(*testing.T, *fixture) {
		return func(t *testing.T, f *fixture) {
			t.Helper()
			f.setEKSKubernetesDefault(t, value)
		}
	}
	const wrongDefault = "infra/aws/eks/variables.tf has kubernetes_version default '"
	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, *fixture)
		want   string // the one mismatch; empty means the check passes
	}{
		{name: "consistent"},
		{
			name: "opentofu constraint differs", mutate: edit("versions.tf", "~> "+pins["OPENTOFU_VERSION"], "~> 1.12.0"),
			want: "infra/aws/eks/versions.tf lacks '~> " + pins["OPENTOFU_VERSION"] + "'",
		},
		{
			name: "aws provider differs", mutate: edit("versions.tf", `"6.75.0"`, `"6.74.0"`),
			want: "infra/aws/eks/versions.tf lacks AWS provider version 6.75.0",
		},
		{
			name: "default is another minor", mutate: setDefault("1.00"),
			want: wrongDefault + "1.00', KUBERNETES_VERSION in versions.env is minor '" + minor + "'",
		},
		{name: "default has a longer minor", mutate: setDefault(minor + "0"), want: wrongDefault + minor + "0'"},
		{name: "default is a patch version", mutate: setDefault(kubernetes), want: wrongDefault + kubernetes + "'"},
		{
			name: "no default",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				f.editEKSFile(t, "variables.tf", eksKubernetesDefault, `${1}`)
			},
			want: wrongDefault + "<none>'",
		},
		{
			name: "only another variable has the value",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				f.editEKSFile(t, "variables.tf", eksKubernetesDefault, `${1}`)
				path := filepath.Join(f.root, eksModuleDir, "variables.tf")
				f.write(t, eksModuleDir+"/variables.tf", readFileString(t, path)+"\nvariable \"other\" {\n  default = \""+minor+"\"\n}\n")
			},
			want: wrongDefault + "<none>'",
		},
		{name: "no versions.tf", mutate: remove("versions.tf"), want: "infra/aws/eks/versions.tf is missing"},
		{name: "no variables.tf", mutate: remove("variables.tf"), want: "infra/aws/eks/variables.tf is missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "check-versions.sh")
			f.write(t, "go.mod", goModOK)
			f.write(t, "Dockerfile", dockerfileOK)
			f.write(t, "infra/kind/versions.tf", versionsTFOK)
			f.write(t, "infra/aws/bedrock/versions.tf", awsVersionsTFOK)
			f.writeGatewayTemplates(t)
			f.writeEKSModule(t)
			f.writeCustomGCL(t)
			if tc.mutate != nil {
				tc.mutate(t, f)
			}
			res := f.run(t, "check-versions.sh", nil)
			if tc.want == "" {
				assert.Equal(t, 0, res.code, res.stderr)
				assert.Contains(t, res.stderr, "versions consistent")
				return
			}
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.Contains(t, res.stderr, "1 version mismatch")
		})
	}
}
