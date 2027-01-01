package hack_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// eks-scan.sh says whether anything of a destroyed EKS cluster is left in the account. These tests run it against a
// stub aws in the fixture's AWS_DIRS that answers from rules, fails on any call outside the closed list, and
// otherwise answers as an account with nothing left does.

// eksScanOperations is every AWS call the scan may make.
var eksScanOperations = []string{
	"sts get-caller-identity",
	"ec2 describe-regions",
	"resourcegroupstaggingapi get-resources",
	"logs describe-log-groups",
	"eks describe-cluster",
	"autoscaling describe-auto-scaling-groups",
	"iam get-role",
}

const (
	eksScanTfvars = "# placeholders only\naws_account_id = \"" + wsAccount + "\"\nregion = \"us-east-1\"\n"
	// The stub names three regions, so a scan makes 7 calls and 8 more a region.
	eksScanCalls = 7 + 8*3
	eksScanNone  = "no resources of cluster eks-drydock found in 3 regions\n"
)

// eksRule answers the calls whose arguments, each followed by a space, match the sh pattern match.
type eksRule struct {
	match, out, err string
	rc              int
}

func eksAnswer(match, out string) eksRule { return eksRule{match: match, out: out} }

// eksRefusal is a call the service refuses with the error code, as the AWS CLI prints it.
func eksRefusal(match, code, operation string) eksRule {
	return eksRule{match: match, rc: 254, err: "\nAn error occurred (" + code + ") when calling the " + operation + " operation: not allowed\n"}
}

func eksJSON(t *testing.T, list, item string, values ...string) string {
	t.Helper()
	items := make([]map[string]string, 0, len(values))
	for _, v := range values {
		items = append(items, map[string]string{item: v})
	}
	data, err := json.Marshal(map[string]any{list: items})
	require.NoError(t, err)
	return string(data)
}

func eksTagged(t *testing.T, arns ...string) string {
	t.Helper()
	return eksJSON(t, "ResourceTagMappingList", "ResourceARN", arns...)
}

func eksARN(region, resource string) string {
	return "arn:aws:ec2:" + region + ":" + wsAccount + ":" + resource
}

const eksScanStubBody = `line="$* "
case "$1 $2" in
  "sts get-caller-identity" | "ec2 describe-regions" | "resourcegroupstaggingapi get-resources" | "logs describe-log-groups" | \
    "eks describe-cluster" | "autoscaling describe-auto-scaling-groups" | "iam get-role") ;;
  *)
    printf '%s\n' "$line" >>"$REC/aws-outside-list"
    echo "stub aws: a call outside the closed list: $line" >&2
    exit 97
    ;;
esac
for rule in "$KR"/eks-rules/*; do
  [ -d "$rule" ] || continue
  pattern="$(/bin/cat "$rule/match")"
  case "$line" in
    $pattern)
      /bin/cat "$rule/err" >&2
      /bin/cat "$rule/out"
      exit "$(/bin/cat "$rule/rc")"
      ;;
  esac
done
notfound() {
  printf '\nAn error occurred (%s) when calling the %s operation: not there\n' "$1" "$2" >&2
  exit 254
}
case "$1 $2" in
  "sts get-caller-identity") echo '{"Account":"111122223333"}' ;;
  "ec2 describe-regions") echo '{"Regions":[{"RegionName":"us-east-1"},{"RegionName":"ap-south-1"},{"RegionName":"eu-west-1"}]}' ;;
  "resourcegroupstaggingapi get-resources") echo '{"ResourceTagMappingList":[]}' ;;
  "logs describe-log-groups") echo '{"logGroups":[]}' ;;
  "autoscaling describe-auto-scaling-groups") echo '{"AutoScalingGroups":[]}' ;;
  "eks describe-cluster") notfound ResourceNotFoundException DescribeCluster ;;
  "iam get-role") notfound NoSuchEntity GetRole ;;
esac
`

// eksStub installs the stub aws and its rules; the first rule that matches a call answers it.
func (f *fixture) eksStub(t *testing.T, rules ...eksRule) {
	t.Helper()
	for i, r := range rules {
		dir := filepath.Join(f.kr, "eks-rules", strconv.Itoa(100+i))
		writeFile(t, filepath.Join(dir, "match"), r.match, 0o600)
		writeFile(t, filepath.Join(dir, "out"), r.out, 0o600)
		writeFile(t, filepath.Join(dir, "err"), r.err, 0o600)
		writeFile(t, filepath.Join(dir, "rc"), strconv.Itoa(r.rc), 0o600)
	}
	writeFile(t, filepath.Join(f.awsDir(), "aws"), "#!/bin/sh\nREC='"+f.rec+"'\nKR='"+f.kr+"'\n"+
		`[ "$1" != --version ] || { echo "aws-cli/2.15.30 Python/3.11.8 Darwin/23.3.0 exe/arm64 prompt/off"; exit 0; }
. "$REC/rec.sh"
record "$@"
`+childEnvDump+eksScanStubBody, 0o700)
}

// eksTfvars writes the private eks.tfvars of docs/eks.md in the fixture user's home.
func (f *fixture) eksTfvars(t *testing.T, content string) {
	t.Helper()
	dir := filepath.Join(f.home, ".config", "drydock")
	writeFile(t, filepath.Join(dir, "eks.tfvars"), content, 0o600)
	require.NoError(t, os.Chmod(dir, 0o700)) //nolint:gosec // a private test directory
}

// eksScanFixture is eks-scan.sh with the verified jq, the fixture user's eks.tfvars and the stub aws.
func eksScanFixture(t *testing.T, rules ...eksRule) *fixture {
	t.Helper()
	f := newFixture(t, "eks-scan.sh")
	f.trusted(t, "jq", `exec "`+realJQ(t)+`" "$@"`)
	f.eksTfvars(t, eksScanTfvars)
	require.NoError(t, os.MkdirAll(filepath.Join(f.rec, "tmp"), 0o700))
	f.eksStub(t, rules...)
	return f
}

func (f *fixture) eksScan(t *testing.T, extra ...string) result {
	t.Helper()
	return f.run(t, "eks-scan.sh", nil, append([]string{"TMPDIR=" + filepath.Join(f.rec, "tmp")}, extra...)...)
}

// eksScanArgs are the arguments of every call the stub aws recorded.
func (f *fixture) eksScanArgs(t *testing.T) [][]string {
	t.Helper()
	var out [][]string
	for _, c := range f.callsTo(t, "aws") {
		out = append(out, strings.Split(c, "\t")[1:])
	}
	return out
}

var (
	eksScanCallSite = regexp.MustCompile(`\b(?:aws_read|read_list) "\$[A-Za-z_]+" ([a-z0-9]+) ([a-z0-9-]+)`)
	eksScanBare     = regexp.MustCompile(`(?:^|[;&|(])\s*(?:command\s+)?aws\s`)
	eksScanUnquoted = regexp.MustCompile(`(?:^|[^"])\$\{?AWS\}?(?:[^_%"A-Za-z0-9}]|$)`)
)

// eksScanBadCalls returns what in src could reach AWS outside the closed list, and the operations src calls.
func eksScanBadCalls(src string) (bad, calls []string) {
	runs := 0
	for _, line := range strings.Split(src, "\n") {
		code := strings.TrimSpace(line)
		if strings.HasPrefix(code, "#") {
			continue
		}
		// The advice to sign in again names two aws commands and runs neither.
		code = strings.ReplaceAll(code, signInAgain("$AWS_PROFILE_NAME"), "")
		runs += strings.Count(code, `"$AWS"`)
		if eksScanBare.MatchString(code) || eksScanUnquoted.MatchString(code) {
			bad = append(bad, "runs aws outside aws_read: "+code)
		}
		sites := eksScanCallSite.FindAllStringSubmatch(code, -1)
		for _, m := range sites {
			call := m[1] + " " + m[2]
			calls = append(calls, call)
			if !slices.Contains(eksScanOperations, call) {
				bad = append(bad, "not a call of the closed list: "+call)
			}
		}
		// Every other use of the two helpers is their forwarding of "$@", which names nothing.
		uses := strings.Count(code, "aws_read ") + strings.Count(code, "read_list ") - strings.Count(code, `aws_read "$@"`)
		if uses != len(sites) {
			bad = append(bad, "a call whose service and operation are not written out: "+code)
		}
	}
	if runs > 1 {
		bad = append(bad, `"$AWS" is run in more than one place`)
	}
	return bad, calls
}

func TestEKSScanIsReadOnly(t *testing.T) {
	t.Parallel()

	for name, line := range map[string]string{
		"a delete":                  `aws_read "$region" ec2 delete-volume --volume-id vol-1`,
		"a read that is not listed": `read_list "$region" iam list-roles`,
		"a command without a dash":  `aws_read "$region" s3 rm s3://bucket`,
		"an unquoted region":        `aws_read $region ec2 delete-volume`,
		"an operation in a name":    `aws_read "$region" ec2 "$operation"`,
		"a bare aws":                `  aws ec2 delete-nat-gateway`,
		"aws in a substitution":     `out="$(aws ec2 describe-regions)"`,
		"aws beside the advice":     signInAgain("$AWS_PROFILE_NAME") + `; aws ec2 delete-volume`,
		"the path unquoted":         `$AWS ec2 delete-volume`,
		"a second run of the path":  "\"$AWS\" \"$@\"\n\"$AWS\" ec2 delete-volume",
	} {
		t.Run("the check finds "+name, func(t *testing.T) {
			t.Parallel()
			bad, _ := eksScanBadCalls(line)
			assert.NotEmpty(t, bad)
		})
	}
	t.Run("the script makes the listed calls, each of them, and no other", func(t *testing.T) {
		t.Parallel()
		bad, calls := eksScanBadCalls(readRepoFile(t, "hack", "eks-scan.sh"))
		assert.Empty(t, bad)
		slices.Sort(calls)
		want := slices.Clone(eksScanOperations)
		slices.Sort(want)
		assert.Equal(t, want, slices.Compact(calls))
	})
}

func TestEKSScanMatchesOnlyThisCluster(t *testing.T) {
	t.Parallel()
	const name = "canary-eks"
	f := eksScanFixture(t)
	f.eksTfvars(t, eksScanTfvars+"cluster_name = \""+name+"\"\n")
	res := f.eksScan(t)
	require.Equal(t, 0, res.code, res.stderr)

	got := map[string]map[string]bool{}
	for _, args := range f.eksScanArgs(t) {
		require.GreaterOrEqual(t, len(args), 2)
		call, value := args[0]+" "+args[1], ""
		switch call {
		case "resourcegroupstaggingapi get-resources":
			value = argAfter(args, "--tag-filters")
		case "logs describe-log-groups":
			value = argAfter(args, "--log-group-name-prefix")
		case "eks describe-cluster":
			value = argAfter(args, "--name")
		case "autoscaling describe-auto-scaling-groups":
			value = argAfter(args, "--filters")
		case "iam get-role":
			value = argAfter(args, "--role-name")
		default:
			continue
		}
		assert.Contains(t, value, name, "%v", args)
		if got[call] == nil {
			got[call] = map[string]bool{}
		}
		got[call][value] = true
	}
	set := func(values ...string) map[string]bool {
		out := map[string]bool{}
		for _, v := range values {
			out[v] = true
		}
		return out
	}

	t.Run("the tag filters", func(t *testing.T) {
		assert.Equal(t, set(
			"Key=drydock:cluster,Values="+name,
			"Key=kubernetes.io/cluster/"+name,
			"Key=eks:cluster-name,Values="+name,
			"Key=aws:eks:cluster-name,Values="+name,
			"Key=cluster.k8s.amazonaws.com/name,Values="+name,
		), got["resourcegroupstaggingapi get-resources"])
	})
	t.Run("the other names", func(t *testing.T) {
		assert.Equal(t, set("/aws/eks/"+name+"/"), got["logs describe-log-groups"], "the slash keeps canary-eks2 out")
		assert.Equal(t, set(name), got["eks describe-cluster"])
		assert.Equal(t, set("Name=tag:eks:cluster-name,Values="+name), got["autoscaling describe-auto-scaling-groups"])
	})
	t.Run("the role names are the module's", func(t *testing.T) {
		roleName := regexp.MustCompile(`(?m)^\s*name\s*=\s*"\$\{var\.cluster_name\}(-[a-z-]+)"$`)
		var want []string
		for _, b := range resourceBlocks(eksSource(t)) {
			if b.typ != "aws_iam_role" {
				continue
			}
			m := roleName.FindStringSubmatch(b.body)
			require.NotNil(t, m, "aws_iam_role.%s is not named <cluster_name>-<suffix>", b.name)
			want = append(want, name+m[1])
		}
		require.Len(t, want, 5)
		assert.Equal(t, set(want...), got["iam get-role"])
	})
}

func TestEKSScanReports(t *testing.T) {
	t.Parallel()
	volume := eksARN("eu-west-1", "volume/vol-0example")
	eni, sg := eksARN("us-east-1", "network-interface/eni-0example"), eksARN("us-east-1", "security-group/sg-0example")
	left := func(n string) string {
		return "cluster eks-drydock has left something behind (lines above: " + n + "; a resource can be on two); nothing was deleted\n"
	}
	cases := []struct {
		name  string
		rules []eksRule
		want  string
		code  int
	}{
		{name: "nothing left", want: eksScanNone},
		{
			name:  "a volume in one region, matched by every tag filter",
			rules: []eksRule{eksAnswer("resourcegroupstaggingapi get-resources *--region eu-west-1 *", eksTagged(t, volume))},
			want:  "found eu-west-1 tagged-resource " + volume + "\n" + left("1"), code: 1,
		},
		{
			name: "an auto scaling group in one region, which the tagging API never lists",
			rules: []eksRule{eksAnswer("autoscaling * --region ap-south-1 *",
				eksJSON(t, "AutoScalingGroups", "AutoScalingGroupName", "eks-eks-drydock-worker-0example"))},
			want: "found ap-south-1 autoscaling-group eks-eks-drydock-worker-0example\n" + left("1"), code: 1,
		},
		{
			name: "one of each kind, in a fixed order",
			rules: []eksRule{
				eksAnswer("resourcegroupstaggingapi *Key=drydock:cluster,* --region us-east-1 *", eksTagged(t, sg)),
				eksAnswer("resourcegroupstaggingapi *Key=eks:cluster-name,* --region us-east-1 *", eksTagged(t, sg, eni)),
				eksAnswer("iam get-role --role-name eks-drydock-operator *", `{"Role":{"RoleName":"eks-drydock-operator"}}`),
				eksAnswer("eks describe-cluster *--region eu-west-1 *", `{"cluster":{"name":"eks-drydock"}}`),
				eksAnswer("autoscaling *--region eu-west-1 *", eksJSON(t, "AutoScalingGroups", "AutoScalingGroupName", "eks-b", "eks-a")),
				eksAnswer("logs *--region ap-south-1 *", eksJSON(t, "logGroups", "logGroupName", "/aws/eks/eks-drydock/cluster")),
			},
			want: "found ap-south-1 log-group /aws/eks/eks-drydock/cluster\n" +
				"found eu-west-1 cluster eks-drydock\n" +
				"found eu-west-1 autoscaling-group eks-a\n" +
				"found eu-west-1 autoscaling-group eks-b\n" +
				"found us-east-1 tagged-resource " + eni + "\n" +
				"found us-east-1 tagged-resource " + sg + "\n" +
				"found global role eks-drydock-operator\n" + left("7"),
			code: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := eksScanFixture(t, tc.rules...)
			res := f.eksScan(t)
			assert.Equal(t, tc.code, res.code, res.stderr)
			assert.Equal(t, tc.want, res.stdout)
			assert.Empty(t, res.stderr)
			assert.Len(t, f.callsTo(t, "aws"), eksScanCalls)
			assert.NoFileExists(t, filepath.Join(f.rec, "aws-outside-list"))
		})
	}
}

func TestEKSScanNeverReadsAFailureAsNothing(t *testing.T) {
	t.Parallel()
	const tagging, eu = "resourcegroupstaggingapi", "eu-west-1"
	inEU := func(service string) string { return service + " *--region eu-west-1 *" }
	cases := []struct {
		name          string
		rule          eksRule
		service, zone string
		stops         int // the number of calls of a run that cannot go on, else every call is made
	}{
		{name: "sts is refused", rule: eksRefusal("sts *", "AccessDenied", "GetCallerIdentity"), service: "sts", zone: "us-east-1", stops: 1},
		{name: "sts answers nothing", rule: eksAnswer("sts *", ""), service: "sts", zone: "us-east-1", stops: 1},
		{name: "sts names no account", rule: eksAnswer("sts *", `{}`), service: "sts", zone: "us-east-1", stops: 1},
		{name: "the regions are refused", rule: eksRefusal("ec2 *", "UnauthorizedOperation", "DescribeRegions"), service: "ec2", zone: "us-east-1", stops: 2},
		{name: "no region at all", rule: eksAnswer("ec2 *", `{"Regions":[]}`), service: "ec2", zone: "us-east-1", stops: 2},
		{name: "the regions answer nothing", rule: eksAnswer("ec2 *", ""), service: "ec2", zone: "us-east-1", stops: 2},
		{name: "the tagging API is refused", rule: eksRefusal(inEU(tagging), "AccessDeniedException", "GetResources"), service: tagging, zone: eu},
		{name: "one tag filter is refused", rule: eksRefusal(tagging+" *Key=cluster.k8s.amazonaws.com/name,*--region eu-west-1 *", "ThrottlingException", "GetResources"), service: tagging, zone: eu},
		{name: "the tagging API answers nothing", rule: eksAnswer(inEU(tagging), ""), service: tagging, zone: eu},
		{name: "the tagging API answers text", rule: eksAnswer(inEU(tagging), "<html>"), service: tagging, zone: eu},
		{name: "the tagging API answers no list", rule: eksAnswer(inEU(tagging), `{}`), service: tagging, zone: eu},
		{name: "a tagged resource has no ARN", rule: eksAnswer(inEU(tagging), `{"ResourceTagMappingList":[{}]}`), service: tagging, zone: eu},
		{name: "logs is refused", rule: eksRefusal(inEU("logs"), "AccessDeniedException", "DescribeLogGroups"), service: "logs", zone: eu},
		{name: "logs answers no list", rule: eksAnswer(inEU("logs"), `{"logGroups":null}`), service: "logs", zone: eu},
		{name: "eks is refused", rule: eksRefusal(inEU("eks"), "AccessDeniedException", "DescribeCluster"), service: "eks", zone: eu},
		{name: "eks cannot be reached", rule: eksRule{match: inEU("eks"), rc: 255, err: "\nCould not connect to the endpoint URL\n"}, service: "eks", zone: eu},
		{name: "a refusal that quotes the not-found code", rule: eksRule{match: inEU("eks"), rc: 254, err: "\nAn error occurred (AccessDeniedException) when calling the DescribeCluster operation: ResourceNotFoundException is not for you\n"}, service: "eks", zone: eu},
		{name: "autoscaling is refused", rule: eksRefusal(inEU("autoscaling"), "AccessDenied", "DescribeAutoScalingGroups"), service: "autoscaling", zone: eu},
		{name: "autoscaling answers no list", rule: eksAnswer(inEU("autoscaling"), `{}`), service: "autoscaling", zone: eu},
		{name: "iam is refused", rule: eksRefusal("iam get-role --role-name eks-drydock-node *", "AccessDenied", "GetRole"), service: "iam", zone: "global"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := eksScanFixture(t, tc.rule)
			res := f.eksScan(t)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Empty(t, res.stdout, "a scan that could not read says nothing about what is there")
			assert.Equal(t, 1, strings.Count(res.stderr, "eks-scan.sh: could not read "+tc.service+" in "+tc.zone+"\n"), res.stderr)
			assert.Contains(t, res.stderr, "eks-scan.sh: error: the scan is incomplete\n")
			want := eksScanCalls
			if tc.stops > 0 {
				want = tc.stops
			}
			assert.Len(t, f.callsTo(t, "aws"), want)
		})
	}

	t.Run("what was found is listed, and the scan is still incomplete", func(t *testing.T) {
		t.Parallel()
		volume := eksARN("us-east-1", "volume/vol-0example")
		f := eksScanFixture(t,
			eksRefusal(inEU("logs"), "AccessDeniedException", "DescribeLogGroups"),
			eksAnswer("resourcegroupstaggingapi *--region us-east-1 *", eksTagged(t, volume)))
		res := f.eksScan(t)
		assert.Equal(t, 1, res.code)
		assert.Equal(t, "found us-east-1 tagged-resource "+volume+"\ncluster eks-drydock has left something behind (lines above: 1; a resource can be on two); nothing was deleted\n", res.stdout)
		assert.Contains(t, res.stderr, "could not read logs in eu-west-1\n")
		assert.Contains(t, res.stderr, "AccessDeniedException", "what aws said")
		assert.Contains(t, res.stderr, "error: the scan is incomplete\n")
	})

	t.Run("what aws said is printed without an account number", func(t *testing.T) {
		t.Parallel()
		said := func(caller, owner string) string {
			return "An error occurred (AccessDeniedException) when calling the DescribeLogGroups operation: User: arn:aws:sts::" +
				caller + ":assumed-role/eks-drydock-operator/drydock is not authorized on resource: arn:aws:logs:eu-west-1:" +
				owner + ":log-group::log-stream:"
		}
		f := eksScanFixture(t, eksRule{match: inEU("logs"), rc: 254, err: "\n" + said(wsAccount, wsOtherAccount) + "\n"})
		res := f.eksScan(t)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "eks-scan.sh: aws: "+said("<account-id>", "<account-id>")+"\n")
		for _, account := range []string{wsAccount, wsOtherAccount} {
			assert.NotContains(t, res.stdout+res.stderr, account)
		}
	})
}

// The AWS CLI follows the pages of a list by itself, unless an option tells it not to.
func TestEKSScanPassesNoOptionThatLimitsAList(t *testing.T) {
	t.Parallel()
	limits := []string{
		"--max-items", "--page-size", "--no-paginate", "--starting-token", "--next-token", "--pagination-token",
		"--max-results", "--max-records", "--resources-per-page", "--tags-per-page", "--limit", "--cli-input-json", "--cli-input-yaml",
	}
	f := eksScanFixture(t)
	res := f.eksScan(t)
	require.Equal(t, 0, res.code, res.stderr)
	calls := f.eksScanArgs(t)
	require.Len(t, calls, eksScanCalls)
	script := readRepoFile(t, "hack", "eks-scan.sh")
	for _, limit := range limits {
		for _, args := range calls {
			for _, arg := range args {
				assert.False(t, arg == limit || strings.HasPrefix(arg, limit+"="), "%v", args)
			}
		}
		assert.NotContains(t, script, limit)
	}
}

func TestEKSScanRefuses(t *testing.T) {
	t.Parallel()
	type refusal struct {
		name  string
		setup func(t *testing.T, f *fixture)
		rules []eksRule
		env   []string
		args  []string
		want  string
		calls int
	}
	tfvars := func(content string) func(t *testing.T, f *fixture) {
		return func(t *testing.T, f *fixture) { t.Helper(); f.eksTfvars(t, content) }
	}
	configDir := func(f *fixture) string { return filepath.Join(f.home, ".config", "drydock") }
	const blockText = "eks.tfvars holds a /* comment, a << string, a { or a byte order mark, which this script does not read"
	chmod := func(rel string, mode os.FileMode) func(t *testing.T, f *fixture) {
		return func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.Chmod(filepath.Join(configDir(f), rel), mode))
		}
	}
	link := func(t *testing.T, f *fixture) {
		t.Helper()
		path := filepath.Join(configDir(f), "eks.tfvars")
		require.NoError(t, os.Rename(path, path+".real"))
		require.NoError(t, os.Symlink(path+".real", path))
	}
	account, region := "aws_account_id = \""+wsAccount+"\"\n", "region = \"us-east-1\"\n"
	cases := []refusal{
		{name: "another account", rules: []eksRule{eksAnswer("sts *", `{"Account":"`+wsOtherAccount+`"}`)}, want: "error: this sign-in is for another account than eks.tfvars names\n", calls: 1},
		{
			name:  "a lapsed sign-in",
			rules: []eksRule{{match: "sts *", rc: 255, err: "\nError when retrieving token from sso: Token has expired and refresh failed\n"}},
			want:  "your AWS sign-in is missing or has expired: " + signInAgain("drydock") + ", then run this again", calls: 1,
		},
		{
			name:  "a sign-in that lapses during the scan",
			rules: []eksRule{eksRefusal("iam *", "ExpiredToken", "GetRole")},
			want:  "the scan is incomplete", calls: eksScanCalls - 4,
		},
		{name: "a profile name that is not plain", env: []string{"AWS_PROFILE=a b"}, want: "AWS_PROFILE is not a plain profile name"},
		{name: "an argument", args: []string{"--delete"}, want: "takes no argument"},
		{name: "no aws", setup: func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(f.awsDir(), "aws")))
		}, want: "the EKS leftover scan needs the AWS CLI"},
		{name: "no eks.tfvars", setup: func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(configDir(f), "eks.tfvars")))
		}, want: "eks.tfvars is missing"},
		{name: "eks.tfvars is a link", setup: link, want: "is a symbolic link"},
		{name: "eks.tfvars is writable by others", setup: chmod("eks.tfvars", 0o602), want: "is writable by its group or by others"},
		{name: "eks.tfvars is writable by the group", setup: chmod("eks.tfvars", 0o620), want: "is writable by its group or by others"},
		{name: "the directory is writable by others", setup: chmod(".", 0o702), want: "is writable by its group or by others"},
		{name: "no account", setup: tfvars(region), want: "aws_account_id"},
		{name: "two accounts", setup: tfvars(account + account + region), want: "aws_account_id"},
		{name: "a short account", setup: tfvars("aws_account_id = \"11112222333\"\n" + region), want: "aws_account_id"},
		{name: "no region", setup: tfvars(account), want: "region"},
		{name: "two regions", setup: tfvars(account + region + region), want: "region"},
		{name: "a region of another shape", setup: tfvars(account + "region = \"--profile\"\n"), want: "region"},
		{name: "a cluster name of another shape", setup: tfvars(account + region + "cluster_name = \"Drydock\"\n"), want: "cluster_name"},
		{name: "a cluster name that is short", setup: tfvars(account + region + "cluster_name = \"ab\"\n"), want: "cluster_name"},
		{name: "a cluster name without quotes", setup: tfvars(account + region + "cluster_name = other-eks\n"), want: "cluster_name"},
		{name: "two cluster names", setup: tfvars(account + region + "cluster_name = \"one-eks\"\ncluster_name = \"two-eks\"\n"), want: "cluster_name"},
		{name: "a cluster named drydock", setup: tfvars(account + region + "cluster_name = \"drydock\"\n"), want: "start with drydock-"},
		{name: "a cluster name that starts with drydock-", setup: tfvars(account + region + "cluster_name = \"drydock-eks\"\n"), want: "start with drydock-"},
		// tofu reads a name in the first two and none in the others; a reader of lines sees the opposite.
		{name: "a cluster name after a byte order mark", setup: tfvars("\ufeffcluster_name = \"real-eks\"\n" + account + region), want: blockText},
		{name: "a cluster name after a block comment", setup: tfvars(account + region + "/**/ cluster_name = \"real-eks\"\n"), want: blockText},
		{name: "a cluster name in a block comment", setup: tfvars(account + region + "/*\ncluster_name = \"old-eks\"\n*/\n"), want: blockText},
		{name: "a cluster name in an object", setup: tfvars(account + region + "extra = {\ncluster_name = \"old-eks\"\n}\n"), want: blockText},
		{name: "a cluster name in a heredoc", setup: tfvars(account + region + "note = <<EOT\ncluster_name = \"old-eks\"\nEOT\n"), want: blockText},
	}
	for _, service := range []string{"sts", "ec2", "eks", "logs", "iam", "resourcegroupstaggingapi", "autoscaling"} {
		cases = append(cases, refusal{
			name:  "an alias for " + service,
			setup: awsAlias("[toplevel]\n"+service+" = !echo\n", 0o600),
			want:  "may replace the AWS CLI's " + service + " command",
		})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := eksScanFixture(t, tc.rules...)
			if tc.setup != nil {
				tc.setup(t, f)
			}
			res := f.run(t, "eks-scan.sh", tc.args, append([]string{"TMPDIR=" + filepath.Join(f.rec, "tmp")}, tc.env...)...)
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.Empty(t, res.stdout)
			assert.NotContains(t, res.stderr, wsAccount, "no message prints an account")
			assert.NotContains(t, res.stderr, wsOtherAccount, "no message prints an account")
			assert.Len(t, f.callsTo(t, "aws"), tc.calls)
		})
	}
}

func TestEKSScanReadsTheClusterName(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ lines, want string }{
		"no line gives the default": {want: "eks-drydock"},
		"a commented line is not one": {
			lines: "# cluster_name = \"old-eks\"\n// cluster_name = \"older-eks\"\n", want: "eks-drydock",
		},
		"a line with a comment and a CR":       {lines: "  cluster_name=\"lab-eks\" # the lab\r\n", want: "lab-eks"},
		"the last line without a newline":      {lines: "cluster_name = \"lab-eks\"", want: "lab-eks"},
		"a name that only begins like drydock": {lines: "cluster_name = \"drydocks\"\n", want: "drydocks"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := eksScanFixture(t)
			f.eksTfvars(t, eksScanTfvars+tc.lines)
			res := f.eksScan(t)
			assert.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, "no resources of cluster "+tc.want+" found in 3 regions\n", res.stdout)
		})
	}
}

func TestEKSScanRunsOnlyTheSystemAWS(t *testing.T) {
	t.Parallel()

	t.Run("a planted .bin/aws is ignored", func(t *testing.T) {
		t.Parallel()
		f := eksScanFixture(t)
		plant(t, f, "aws")
		res := f.eksScan(t)
		assert.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, eksScanNone, res.stdout)
		assert.Empty(t, f.plantedRuns(t))
		assert.Len(t, f.callsTo(t, "aws"), eksScanCalls)
	})
	t.Run("aws gets a clean environment and the profile", func(t *testing.T) {
		t.Parallel()
		f := eksScanFixture(t)
		res := f.eksScan(t, "AWS_PROFILE=work", "AWS_ACCESS_KEY_ID=canary-key", "AWS_CONFIG_FILE=/dev/zero",
			"AWS_ENDPOINT_URL=http://127.0.0.1:1", "AWS_CLI_ERROR_FORMAT=json", "STRAY_VARIABLE=1")
		require.Equal(t, 0, res.code, res.stderr)
		envs := f.childEnvs(t, "aws")
		require.NotEmpty(t, envs)
		for _, env := range envs {
			assert.Equal(t, f.home, env["HOME"])
			assert.Equal(t, "/dev/null", env["AWS_SHARED_CREDENTIALS_FILE"])
			assert.Equal(t, "legacy", env["AWS_CLI_ERROR_FORMAT"], "the form the not-found answers are read in")
			for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_CONFIG_FILE", "AWS_ENDPOINT_URL", "STRAY_VARIABLE"} {
				assert.NotContains(t, env, name)
			}
		}
		for _, args := range f.eksScanArgs(t) {
			assert.Equal(t, "work", argAfter(args, "--profile"), "%v", args)
			assert.Equal(t, "json", argAfter(args, "--output"), "%v", args)
			assert.NotEmpty(t, argAfter(args, "--region"), "%v", args)
		}
	})
}
