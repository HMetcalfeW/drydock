package hack_test

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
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

// The module's static checks read the committed files; the wrapper's tests run hack/aws.sh against
// stub tofu and tflint binaries. Nothing here calls AWS or a real tofu.

// documentationAccounts are the account IDs that may appear in the tree (AWS's documentation
// accounts and the all-zero ID).
var documentationAccounts = []string{"111122223333", "123456789012", "000000000000"}

// allowedResourceTypes is section 14.1's list. A new type fails TestModuleCreatesOnlyTheListedTypes
// until the list changes, which a reviewer then sees.
var allowedResourceTypes = []string{
	"aws_iam_role", "aws_iam_policy", "aws_iam_role_policy_attachment",
	"aws_budgets_budget", "aws_budgets_budget_action", "aws_ce_cost_allocation_tag",
}

// taggedResourceTypes are the allowed types that take a tags argument.
var taggedResourceTypes = []string{"aws_iam_role", "aws_iam_policy", "aws_budgets_budget", "aws_budgets_budget_action"}

const moduleDir = "infra/aws/bedrock"

// moduleFiles returns the module's root .tf files by name.
func moduleFiles(t *testing.T) map[string]string {
	t.Helper()
	dir := filepath.Join(repoRoot(t), filepath.FromSlash(moduleDir))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	out := map[string]string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".tf") {
			continue
		}
		out[e.Name()] = readRepoFile(t, moduleDir, e.Name())
	}
	require.NotEmpty(t, out)
	return out
}

func moduleSource(t *testing.T) string {
	t.Helper()
	files := moduleFiles(t)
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

var resourceHeader = regexp.MustCompile(`(?m)^resource\s+"([a-z0-9_]+)"\s+"([a-z0-9_]+)"\s*\{`)

type hclBlock struct {
	typ, name, body string
}

// resourceBlocks returns every top-level resource block of src, by brace matching.
func resourceBlocks(src string) []hclBlock {
	var out []hclBlock
	for _, m := range resourceHeader.FindAllStringSubmatchIndex(src, -1) {
		depth, end := 0, -1
		for i := m[1] - 1; i < len(src) && end < 0; i++ {
			switch src[i] {
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					end = i
				}
			}
		}
		if end < 0 {
			continue
		}
		out = append(out, hclBlock{typ: src[m[2]:m[3]], name: src[m[4]:m[5]], body: src[m[1]:end]})
	}
	return out
}

var tagsLine = regexp.MustCompile(`(?m)^\s*tags\s*=\s*local\.tags\s*$`)

func TestResourceBlocksParser(t *testing.T) {
	src := "locals {\n  x = 1\n}\n\nresource \"aws_a\" \"one\" {\n  v = \"${var.x}-y\"\n  inner {\n    k = 1\n  }\n}\n" +
		"resource \"aws_b\" \"two\" {\n  tags = local.tags\n}\n"
	blocks := resourceBlocks(src)
	require.Len(t, blocks, 2)
	assert.Equal(t, "aws_a", blocks[0].typ)
	assert.Equal(t, "one", blocks[0].name)
	assert.Contains(t, blocks[0].body, "inner")
	assert.NotContains(t, blocks[0].body, "tags")
	assert.True(t, tagsLine.MatchString(blocks[1].body))
	assert.False(t, tagsLine.MatchString(blocks[0].body), "the tag check fails a block without tags")
}

func TestModuleCreatesOnlyTheListedTypes(t *testing.T) {
	src := moduleSource(t)

	t.Run("no data source and no child module", func(t *testing.T) {
		assert.NotRegexp(t, `(?m)^\s*data\s+"`, src, "a data source returns invented values under a mocked provider (A4)")
		assert.NotRegexp(t, `(?m)^\s*module\s+"`, src, "one root module, no child module")
	})
	t.Run("only the types of section 14.1", func(t *testing.T) {
		blocks := resourceBlocks(src)
		require.NotEmpty(t, blocks)
		seen := map[string]bool{}
		for _, b := range blocks {
			seen[b.typ] = true
			assert.Contains(t, allowedResourceTypes, b.typ, "resource %s.%s is not in section 14.1", b.typ, b.name)
		}
		for _, typ := range allowedResourceTypes {
			assert.True(t, seen[typ], "%s is listed in section 14.1 but the module has none", typ)
		}
		assert.Len(t, blocks, strings.Count(src, "\nresource \""), "every resource header was parsed")
	})
	t.Run("nothing makes a user, a key or a group", func(t *testing.T) {
		for _, forbidden := range []string{"aws_iam_user", "aws_iam_access_key", "aws_iam_group", "aws_iam_service_specific_credential", "aws_secretsmanager", "aws_ssm_parameter"} {
			assert.NotContains(t, src, forbidden)
		}
	})
}

func TestModuleTagsEveryTaggedResource(t *testing.T) {
	blocks := resourceBlocks(moduleSource(t))
	count := 0
	for _, b := range blocks {
		if !slices.Contains(taggedResourceTypes, b.typ) {
			continue
		}
		count++
		assert.Regexp(t, tagsLine, b.body, "%s.%s must set tags = local.tags", b.typ, b.name)
	}
	assert.Equal(t, 7, count, "two roles, three policies, the budget and its action")
}

var (
	arnNameRe  = regexp.MustCompile(`:(?:role|policy|budget)/([^"]*)"`)
	stringLoc  = regexp.MustCompile(`(?m)^\s*([a-z_]+)\s*=\s*"([^"$]*)"\s*$`)
	localRefRe = regexp.MustCompile(`^\$\{local\.([a-z_]+)\}$`)
)

// TestModuleNamesOnlyDrydockObjects: every IAM or Budgets ARN the module composes ends in a local
// whose value is a drydock-* name (or the boundary the user creates by hand), and the only wildcard
// resource is the stop policy's Deny.
func TestModuleNamesOnlyDrydockObjects(t *testing.T) {
	src := moduleFiles(t)["main.tf"]
	values := map[string]string{}
	for _, m := range stringLoc.FindAllStringSubmatch(src, -1) {
		values[m[1]] = m[2]
	}
	arns := arnNameRe.FindAllStringSubmatch(src, -1)
	require.GreaterOrEqual(t, len(arns), 5, "the module composes its ARNs from names")
	for _, m := range arns {
		ref := localRefRe.FindStringSubmatch(m[1])
		require.NotNil(t, ref, "ARN name %q must be a reference to a named local, not a literal or a wildcard", m[1])
		name, ok := values[ref[1]]
		require.True(t, ok, "local %s has no literal value", ref[1])
		assert.True(t, strings.HasPrefix(name, "drydock-") || name == "DrydockBoundary", "ARN names %q", name)
		assert.NotContains(t, name, "*")
	}
	assert.Equal(t, 1, strings.Count(src, `Resource = "*"`), "one wildcard resource: the stop policy's Deny")
	assert.Contains(t, resourceByName(t, "aws_iam_policy", "stop"), `Effect   = "Deny"`)
}

func resourceByName(t *testing.T, typ, name string) string {
	t.Helper()
	for _, b := range resourceBlocks(moduleSource(t)) {
		if b.typ == typ && b.name == name {
			return b.body
		}
	}
	t.Fatalf("resource %s.%s not found", typ, name)
	return ""
}

// TestModuleNeverAttachesTheStop: only the budget action attaches the stop policy, outside the state,
// so an apply cannot detach it (A8).
func TestModuleNeverAttachesTheStop(t *testing.T) {
	blocks := resourceBlocks(moduleSource(t))
	attachments := map[string]string{}
	for _, b := range blocks {
		if b.typ != "aws_iam_role_policy_attachment" {
			continue
		}
		assert.NotContains(t, b.body, "stop", "attachment %s must not mention the stop policy", b.name)
		attachments[b.name] = b.body
	}
	require.Len(t, attachments, 2, "the invoke policy on the invoke role and the budget policy on the budget role")
	assert.Contains(t, attachments["invoke"], "aws_iam_role.invoke.name")
	assert.Contains(t, attachments["invoke"], "aws_iam_policy.invoke.arn")
	assert.Contains(t, attachments["budget_action"], "aws_iam_role.budget_action.name")

	src := moduleSource(t)
	for _, forbidden := range []string{"aws_iam_policy_attachment", "aws_iam_role_policies_exclusive", "aws_iam_role_policy\"", "managed_policy_arns", "inline_policy"} {
		assert.NotContains(t, src, forbidden, "a resource that would own or detach the role's other policies")
	}
	var invokeRole, action string
	for _, b := range blocks {
		switch b.typ + "." + b.name {
		case "aws_iam_role.invoke":
			invokeRole = b.body
		case "aws_budgets_budget_action.stop":
			action = b.body
		}
	}
	assert.Regexp(t, `depends_on\s*=\s*\[aws_iam_policy\.stop\]`, invokeRole, "a destroy removes the role before the stop policy (A4)")
	assert.Contains(t, invokeRole, "force_detach_policies = true")
	assert.Contains(t, action, "APPLY_IAM_POLICY")
}

func TestModuleLockFile(t *testing.T) {
	lock := readRepoFile(t, moduleDir, ".terraform.lock.hcl")
	assert.Contains(t, lock, `provider "registry.opentofu.org/hashicorp/aws"`)
	assert.Regexp(t, `(?m)^\s*version\s*=\s*"6\.75\.0"`, lock)
	assert.GreaterOrEqual(t, len(regexp.MustCompile(`(?m)^\s*"h1:[A-Za-z0-9+/]+=*",$`).FindAllString(lock, -1)), 3, "three platforms, three h1 hashes")

	versions := readRepoFile(t, moduleDir, "versions.tf")
	assert.Contains(t, versions, `version = "6.75.0"`)
	assert.Contains(t, versions, `backend "local" {}`)
}

// strayAccountNumbers returns every run of twelve digits in text that is not a documentation account,
// the same test as the acceptance command's rg.
func strayAccountNumbers(text string) []string {
	var out []string
	for _, n := range regexp.MustCompile(`[0-9]{12}`).FindAllString(text, -1) {
		if !slices.Contains(documentationAccounts, n) {
			out = append(out, n)
		}
	}
	return out
}

func TestNoAccountNumberOutsideTheDocumentationAccounts(t *testing.T) {
	assert.Equal(t, []string{"999988887777"}, strayAccountNumbers("x 999988887777 y 123456789012 z"), "the check finds a stray number")

	root := filepath.Join(repoRoot(t), filepath.FromSlash(moduleDir))
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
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
		assert.Empty(t, strayAccountNumbers(string(data)), path)
		return nil
	})
	require.NoError(t, err)
}

func TestExampleTfvarsHoldsOnlyPlaceholders(t *testing.T) {
	example := readRepoFile(t, moduleDir, "aws.tfvars.example")
	assert.Regexp(t, `(?m)^aws_account_id\s*=\s*"111122223333"$`, example)
	for _, n := range regexp.MustCompile(`[0-9]{12}`).FindAllString(example, -1) {
		assert.Equal(t, "111122223333", n, "the example names only AWS's documentation account")
	}
	for _, addr := range regexp.MustCompile(`[A-Za-z0-9._+-]+@[A-Za-z0-9.-]+`).FindAllString(example, -1) {
		assert.True(t, strings.HasSuffix(addr, "@example.com"), "the example email is %q", addr)
	}
	assert.NotRegexp(t, `\*`, regexp.MustCompile(`(?m)^\s*#.*$`).ReplaceAllString(example, ""), "no wildcard in a value the example sets")
	assert.NotRegexp(t, `(AKIA|ASIA)[A-Z0-9]{16}`, example)
}

func TestEveryTofuTestFileMocksTheProvider(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(repoRoot(t), filepath.FromSlash(moduleDir), "tests", "*.tftest.hcl"))
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(files), 7)
	for _, f := range files {
		data, err := os.ReadFile(f) //nolint:gosec // repo file found by glob
		require.NoError(t, err)
		assert.Regexp(t, `(?m)^mock_provider "aws"`, string(data), "%s must mock the provider: no credential, no call", filepath.Base(f))
		assert.NotRegexp(t, `(?m)^provider "aws"`, string(data), filepath.Base(f))
	}
}

// blockAfter returns the brace-matched body that follows header in src.
func blockAfter(t *testing.T, src, header string) string {
	t.Helper()
	start := strings.Index(src, header)
	require.GreaterOrEqual(t, start, 0, header)
	depth := 0
	for i := start + len(header) - 1; i < len(src); i++ {
		switch src[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return src[start+len(header) : i]
			}
		}
	}
	t.Fatalf("unterminated block after %q", header)
	return ""
}

func TestModuleVariableContracts(t *testing.T) {
	vars := moduleFiles(t)["variables.tf"]
	main := moduleFiles(t)["main.tf"]

	t.Run("budget_services is required", func(t *testing.T) {
		body := blockAfter(t, vars, `variable "budget_services" {`)
		assert.NotRegexp(t, `(?m)^\s*default\s*=`, body, "a default would let a first apply under-count (A7)")
		assert.Contains(t, body, "length(var.budget_services) > 0")
	})
	t.Run("the account, models and principals have no default", func(t *testing.T) {
		for _, name := range []string{"aws_account_id", "region", "model_arns", "invoke_trusted_principals", "budget_email"} {
			assert.NotRegexp(t, `(?m)^\s*default\s*=`, blockAfter(t, vars, `variable "`+name+`" {`), name)
		}
	})
	t.Run("cost_tag_key names a tag the invoke role carries", func(t *testing.T) {
		assert.Contains(t, main, `tags = { drydock = "true" }`, "the role's only tag is drydock")
		assert.Contains(t, blockAfter(t, vars, `variable "cost_tag_key" {`), `^(iamPrincipal/)?drydock$`)
	})
	t.Run("the cap has one decimal and a stable amount", func(t *testing.T) {
		assert.Contains(t, blockAfter(t, vars, `variable "monthly_cap_usd" {`), `([.][0-9])?`)
		assert.Contains(t, main, `limit_amount = format("%.1f", var.monthly_cap_usd)`)
	})
	t.Run("the budget role trust matches the budget and its actions", func(t *testing.T) {
		assert.Contains(t, main, `budget_source_arns = [local.budget_arn, "${local.budget_arn}/action/*"]`)
		assert.Contains(t, main, `ArnLike      = { "aws:SourceArn" = local.budget_source_arns }`)
	})
}

func TestGitignoreCoversPrivateTerraformFiles(t *testing.T) {
	ignore := readRepoFile(t, ".gitignore")
	for _, pattern := range []string{"*.tfvars", "*.tfplan", "*.tfstate", "**/.terraform/"} {
		assert.Contains(t, strings.Split(ignore, "\n"), pattern)
	}
	assert.NotContains(t, strings.Split(ignore, "\n"), "*.example", "the committed example must not be ignored")
}

// --- hack/aws.sh ----------------------------------------------------------------------------------

const awsEnvStub = `n=$(wc -l < "$REC/calls.log" | tr -d ' ')
env | sort > "$REC/env.$n"
[ -f "$REC/fail-$2" ] && exit 1
if [ "$2" = init ]; then
  d=$(dirname "$TF_DATA_DIR")
  if [ -f "$REC/swap-copy" ]; then
    for f in "$d"/apply.*; do [ -e "$f" ] && echo evil > "$f"; done
  fi
  [ -f "$REC/swap-plan" ] && echo evil > "$d/plan.tfplan"
fi
if [ "$2" = apply ]; then cat "$4" > "$REC/applied"; fi
if [ "$2" = plan ]; then
  for a in "$@"; do
    case "$a" in -out=*) printf 'stub plan\n' > "${a#-out=}" ;; esac
  done
fi
exit 0`

// awsFixture is a fixture with aws.sh, a private aws.tfvars under HOME, and stub tofu and tflint that
// record argv (calls.log) and the environment of each call (env.N, N being the call's line number).
type awsFixture struct {
	*fixture
	priv string
}

func newAWSFixture(t *testing.T) *awsFixture {
	t.Helper()
	f := &awsFixture{fixture: newFixture(t, "aws.sh")}
	f.priv = filepath.Join(f.rec, ".config", "drydock")
	writeFile(t, filepath.Join(f.priv, "aws.tfvars"), "aws_account_id = \"111122223333\"\n", 0o600)
	// aws.sh resolves symlinks (on macOS the temp directory is one) and passes the physical path on.
	physical, err := filepath.EvalSymlinks(f.priv)
	require.NoError(t, err)
	f.priv = physical
	f.stub(t, "tofu", awsEnvStub)
	f.stub(t, "tflint", awsEnvStub)
	writeFile(t, filepath.Join(f.root, ".bin", "tflint-ruleset-aws"), "#!/bin/sh\nexit 0\n", 0o700)
	return f
}

func (f *awsFixture) module() string { return filepath.Join(f.root, "infra", "aws", "bedrock") }

func (f *awsFixture) aws(t *testing.T, sub string, extra ...string) result {
	t.Helper()
	return f.run(t, "aws.sh", []string{sub}, extra...)
}

func (f *awsFixture) plan() string { return filepath.Join(f.priv, "aws", "plan.tfplan") }

// copies lists the private plan copies that aws.sh up leaves behind (none, when it works).
func (f *awsFixture) copies(t *testing.T) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(f.priv, "aws", "apply.*"))
	require.NoError(t, err)
	return found
}

func (f *awsFixture) savePlan(t *testing.T) {
	t.Helper()
	writeFile(t, f.plan(), "saved plan", 0o600)
}

// envOf returns the environment recorded for the i-th call (0-based) as a map.
func (f *awsFixture) envOf(t *testing.T, i int) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.rec, "env."+strconv.Itoa(i+1)))
	require.NoError(t, err)
	out := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			out[k] = v
		}
	}
	return out
}

func tab(fields ...string) string { return strings.Join(fields, "\t") }

// savedPlanDigest is the DRYDOCK_AWS_APPLY value that approves the plan savePlan writes.
var savedPlanDigest = sha("saved plan")

func applyEnv(consent string) string { return "DRYDOCK_AWS_APPLY=" + consent }

// loggedIn is the environment a developer has after `aws sso login`: only the profile.
var loggedIn = []string{"AWS_PROFILE=drydock-test"}

func TestAWSPlan(t *testing.T) {
	f := newAWSFixture(t)
	// Debug and argument variables the caller might have set: none may reach tofu.
	res := f.aws(t, "plan", append(slices.Clone(loggedIn), "TF_LOG=trace", "TF_LOG_PATH=/tmp/x.log", "TF_CLI_ARGS=-lock=false", "TF_CLI_ARGS_plan=-refresh=false", "TF_VAR_budget_email=other@example.com", "TF_LOG_PROVIDER=trace",
		"TF_CLI_CONFIG_FILE=/x/tfrc", "TOFU_CLI_CONFIG_FILE=/x/tofurc", "TF_REATTACH_PROVIDERS={}", "TF_WORKSPACE=other", "TOFU_WORKSPACE=other",
		"AWS_REGION=eu-west-1", "AWS_PAGER=cat", "AWS_DEFAULT_REGION=us-east-1", "AWS_DEFAULT_PROFILE=other", "AWS_SDK_LOAD_CONFIG=1",
		"HTTPS_PROXY=http://p:1", "HTTP_PROXY=http://p:1", "ALL_PROXY=http://p:1", "NO_PROXY=x", "https_proxy=http://p:1", "http_proxy=http://p:1",
		"all_proxy=http://p:1", "no_proxy=x", "SSL_CERT_FILE=/x/ca.pem", "SSL_CERT_DIR=/x/certs")...)
	require.Equal(t, 0, res.code, res.stderr)

	chdir := "-chdir=" + f.module()
	assert.Equal(t, []string{
		tab("tofu", chdir, "init", "-input=false", "-lockfile=readonly", "-backend-config=path="+filepath.Join(f.priv, "aws", "terraform.tfstate")),
		tab("tofu", chdir, "plan", "-input=false", "-var-file="+filepath.Join(f.priv, "aws.tfvars"), "-out="+f.plan()),
	}, f.calls(t))

	for i := range 2 {
		env := f.envOf(t, i)
		assert.Equal(t, filepath.Join(f.priv, "aws", ".terraform"), env["TF_DATA_DIR"])
		assert.Equal(t, filepath.Join(f.root, ".cache", "tofu-plugins"), env["TF_PLUGIN_CACHE_DIR"])
		assert.Equal(t, "1", env["TF_IN_AUTOMATION"])
		assert.Equal(t, "drydock-test", env["AWS_PROFILE"])
		assert.Equal(t, "eu-west-1", env["AWS_REGION"])
		assert.Equal(t, f.rec, env["HOME"], "~/.aws/config is read from the caller's HOME")
		for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "all_proxy", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
			assert.NotContains(t, env, k, "%s reached tofu", k)
		}
		assert.Equal(t, "/dev/null", env["TF_CLI_CONFIG_FILE"], "an empty CLI config: no dev_overrides or provider_installation from ~/.tofurc")
		assert.Equal(t, "/dev/null", env["TOFU_CLI_CONFIG_FILE"])
		for k := range env {
			if strings.HasPrefix(k, "TOFU_") {
				assert.Equal(t, "TOFU_CLI_CONFIG_FILE", k, "%s reached tofu", k)
			}
			if strings.HasPrefix(k, "TF_") {
				assert.Contains(t, []string{"TF_DATA_DIR", "TF_PLUGIN_CACHE_DIR", "TF_IN_AUTOMATION", "TF_CLI_CONFIG_FILE"}, k, "%s reached tofu", k)
			}
			if strings.HasPrefix(k, "AWS_") {
				assert.Contains(t, []string{"AWS_PROFILE", "AWS_REGION"}, k, "%s reached tofu", k)
			}
		}
	}

	f.assertPrivatePathsAreAbsoluteAndOutside(t)

	info, err := os.Stat(filepath.Join(f.priv, "aws"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm(), "the state directory is private")
	digest := sha("stub plan\n")
	assert.Contains(t, res.stderr, "plan sha256: "+digest)
	assert.Contains(t, res.stderr, "DRYDOCK_AWS_APPLY="+digest+" make aws-up")
}

func TestAWSPlanHonoursXDGConfigHome(t *testing.T) {
	f := newAWSFixture(t)
	xdg := filepath.Join(f.rec, "xdg")
	writeFile(t, filepath.Join(xdg, "drydock", "aws.tfvars"), "x\n", 0o600)
	res := f.aws(t, "plan", append(slices.Clone(loggedIn), "XDG_CONFIG_HOME="+xdg)...)
	require.Equal(t, 0, res.code, res.stderr)
	physical, err := filepath.EvalSymlinks(xdg)
	require.NoError(t, err)
	assert.Contains(t, f.calls(t)[1], "-var-file="+filepath.Join(physical, "drydock", "aws.tfvars"))
}

// awsIn runs aws.sh from dir, which is where a relative path would be looked up.
func (f *awsFixture) awsIn(t *testing.T, dir, sub string, extra ...string) result {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", "aws.sh"), sub) //nolint:gosec // fixture script
	cmd.Dir = dir
	cmd.Env = f.env(extra...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	res := result{stdout: out.String(), stderr: errb.String()}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.code = ee.ExitCode()
	default:
		t.Fatalf("aws.sh %s: %v", sub, err)
	}
	return res
}

// assertPrivatePathsAreAbsoluteAndOutside checks every path tofu was given for the private files and
// its data directory: absolute (tofu runs with -chdir, so a relative path would resolve elsewhere) and
// outside the repository.
func (f *awsFixture) assertPrivatePathsAreAbsoluteAndOutside(t *testing.T) {
	t.Helper()
	root, err := filepath.EvalSymlinks(f.root)
	require.NoError(t, err)
	check := func(what, path string) {
		t.Helper()
		assert.True(t, filepath.IsAbs(path), "%s %q must be absolute", what, path)
		rel, err := filepath.Rel(root, path)
		require.NoError(t, err)
		assert.True(t, rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)), "%s %q is inside the repository", what, path)
	}
	paths := 0
	for i, call := range f.calls(t) {
		args := strings.Split(call, "\t")[1:]
		for j, a := range args {
			for _, prefix := range []string{"-var-file=", "-out=", "-backend-config=path="} {
				if v, ok := strings.CutPrefix(a, prefix); ok {
					check(prefix, v)
					paths++
				}
			}
			if j == len(args)-1 && !strings.HasPrefix(a, "-") && slices.Contains(args, "apply") {
				check("the plan argument", a)
				paths++
			}
		}
		check("TF_DATA_DIR", f.envOf(t, i)["TF_DATA_DIR"])
		paths++
	}
	assert.Positive(t, paths)
}

func TestAWSRelativePrivatePathsAreRefused(t *testing.T) {
	cases := []struct {
		name string
		env  []string
	}{
		{"XDG_CONFIG_HOME relative", []string{"XDG_CONFIG_HOME=rel"}},
		{"XDG_CONFIG_HOME dot", []string{"XDG_CONFIG_HOME=."}},
		{"XDG_CONFIG_HOME dotdot into the repository", []string{"XDG_CONFIG_HOME=../cfg"}},
		{"HOME relative", []string{"HOME=rel"}},
		{"HOME empty", []string{"HOME="}},
	}
	for _, sub := range []string{"plan", "up", "down"} {
		for _, tc := range cases {
			t.Run(sub+": "+tc.name, func(t *testing.T) {
				f := newAWSFixture(t)
				f.savePlan(t)
				outside := t.TempDir()
				// A tfvars where the wrapper's own cwd would find it, so a relative path would pass its checks.
				writeFile(t, filepath.Join(outside, "rel", "drydock", "aws.tfvars"), "x\n", 0o600)
				writeFile(t, filepath.Join(outside, ".config", "drydock", "aws.tfvars"), "x\n", 0o600)
				env := append(slices.Clone(loggedIn), tc.env...)
				switch sub {
				case "up":
					env = append(env, applyEnv(savedPlanDigest))
				case "down":
					env = append(env, applyEnv("destroy"))
				}
				res := f.awsIn(t, outside, sub, env...)
				assert.Equal(t, 2, res.code, res.stderr)
				assert.Empty(t, f.calls(t), "refused before any tofu call")
			})
		}
	}
}

func TestAWSPlanRemovesAStalePlanFirst(t *testing.T) {
	f := newAWSFixture(t)
	f.savePlan(t)
	writeFile(t, filepath.Join(f.rec, "fail-plan"), "", 0o600)
	res := f.aws(t, "plan", loggedIn...)
	assert.NotEqual(t, 0, res.code)
	assert.NoFileExists(t, f.plan(), "a failed plan must not leave an older approved plan to apply")
}

// guardCase is a refusal that applies to plan, up and down alike; each exits 2 before any tofu call.
// build edits the fixture and returns the environment to run with and the message to expect.
type guardCase struct {
	name  string
	build func(t *testing.T, f *awsFixture) (env []string, want string)
}

func withProfile(extra ...string) []string { return append(slices.Clone(loggedIn), extra...) }

// replaceTfvars swaps the private aws.tfvars for a symlink to target.
func replaceTfvars(t *testing.T, f *awsFixture, target string) {
	t.Helper()
	require.NoError(t, os.Remove(filepath.Join(f.priv, "aws.tfvars")))
	require.NoError(t, os.Symlink(target, filepath.Join(f.priv, "aws.tfvars")))
}

var guardCases = []guardCase{
	{"AWS_PROFILE unset", func(*testing.T, *awsFixture) ([]string, string) { return nil, "AWS_PROFILE is required" }},
	{"AWS_PROFILE empty", func(*testing.T, *awsFixture) ([]string, string) {
		return []string{"AWS_PROFILE="}, "AWS_PROFILE is required"
	}},
	{"AWS_ACCESS_KEY_ID set", func(*testing.T, *awsFixture) ([]string, string) {
		return withProfile("AWS_ACCESS_KEY_ID=x"), "must not be set"
	}},
	{"AWS_SECRET_ACCESS_KEY set", func(*testing.T, *awsFixture) ([]string, string) {
		return withProfile("AWS_SECRET_ACCESS_KEY=x"), "must not be set"
	}},
	{"AWS_SESSION_TOKEN set", func(*testing.T, *awsFixture) ([]string, string) {
		return withProfile("AWS_SESSION_TOKEN=x"), "must not be set"
	}},
	{"AWS_SESSION_TOKEN set and empty", func(*testing.T, *awsFixture) ([]string, string) {
		return withProfile("AWS_SESSION_TOKEN="), "must not be set"
	}},
	{"tfvars missing", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		require.NoError(t, os.Remove(filepath.Join(f.priv, "aws.tfvars")))
		return loggedIn, "docs/aws-bootstrap.md"
	}},
	{"tfvars inside the repository", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		cfg := filepath.Join(f.root, "cfg")
		writeFile(t, filepath.Join(cfg, "drydock", "aws.tfvars"), "x\n", 0o600)
		return withProfile("XDG_CONFIG_HOME=" + cfg), "inside the repository"
	}},
	{"tfvars a symlink into the repository", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		inside := filepath.Join(f.root, "stash", "aws.tfvars")
		writeFile(t, inside, "x\n", 0o600)
		replaceTfvars(t, f, inside)
		return loggedIn, "inside the repository"
	}},
	{"tfvars a symlink to a symlink into the repository", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		inside := filepath.Join(f.root, "stash", "aws.tfvars")
		writeFile(t, inside, "x\n", 0o600)
		hop := filepath.Join(f.rec, "hop.tfvars")
		require.NoError(t, os.Symlink(inside, hop))
		replaceTfvars(t, f, hop)
		return loggedIn, "inside the repository"
	}},
	{"the private directory a symlink into the repository", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		inside := filepath.Join(f.root, "stash")
		writeFile(t, filepath.Join(inside, "aws.tfvars"), "x\n", 0o600)
		require.NoError(t, os.RemoveAll(f.priv))
		require.NoError(t, os.Symlink(inside, f.priv))
		return loggedIn, "inside the repository"
	}},
	{"the state directory a symlink into the repository", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		inside := filepath.Join(f.root, "state")
		require.NoError(t, os.MkdirAll(inside, 0o750))
		require.NoError(t, os.RemoveAll(filepath.Join(f.priv, "aws")))
		require.NoError(t, os.Symlink(inside, filepath.Join(f.priv, "aws")))
		return loggedIn, "inside the repository"
	}},
}

// overrideVariables are the AWS_* variables that would override AWS_PROFILE or redirect AWS; each is
// refused by name, and its value is never printed.
var overrideVariables = []string{
	"AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY", "AWS_SESSION_TOKEN",
	"AWS_SECURITY_TOKEN", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN", "AWS_ROLE_SESSION_NAME",
	"AWS_SHARED_CREDENTIALS_FILE", "AWS_CONFIG_FILE", "AWS_CONTAINER_CREDENTIALS_FULL_URI",
	"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_AUTHORIZATION_TOKEN",
	"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE", "AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3", "AWS_ENDPOINT_URL_IAM",
}

func init() {
	for _, name := range overrideVariables {
		guardCases = append(guardCases, guardCase{name + " set", func(*testing.T, *awsFixture) ([]string, string) {
			return withProfile(name + "=value-that-must-not-print"), name + " must not be set"
		}})
	}
}

func TestAWSGuardsNeverPrintOverrideValues(t *testing.T) {
	for _, name := range overrideVariables {
		t.Run(name, func(t *testing.T) {
			f := newAWSFixture(t)
			res := f.aws(t, "plan", withProfile(name+"=value-that-must-not-print")...)
			assert.Equal(t, 2, res.code, res.stderr)
			assert.NotContains(t, res.stdout+res.stderr, "must-not-print")
		})
	}
}

func TestAWSGuards(t *testing.T) {
	for _, sub := range []string{"plan", "up", "down"} {
		for _, tc := range guardCases {
			t.Run(sub+": "+tc.name, func(t *testing.T) {
				f := newAWSFixture(t)
				f.savePlan(t)
				env, want := tc.build(t, f)
				switch sub {
				case "up":
					env = append(slices.Clone(env), applyEnv(savedPlanDigest))
				case "down":
					env = append(slices.Clone(env), applyEnv("destroy"))
				}
				res := f.aws(t, sub, env...)
				assert.Equal(t, 2, res.code, res.stderr)
				assert.Contains(t, res.stderr, want)
				assert.Empty(t, f.calls(t), "no tofu call")
			})
		}
	}
}

// TestAWSGuardsCaseVariantPaths: on a case-insensitive filesystem (the macOS default) a differently
// cased spelling of the repository is the same directory, and a path check that compares spelling
// misses it. The guard compares file identity.
func TestAWSGuardsCaseVariantPaths(t *testing.T) {
	variantOf := func(t *testing.T, f *awsFixture) string {
		t.Helper()
		variant := strings.ToUpper(f.root)
		a, errA := os.Stat(f.root)
		b, errB := os.Stat(variant)
		if variant == f.root || errA != nil || errB != nil || !os.SameFile(a, b) {
			t.Skip("case-sensitive filesystem: a case variant is a different path")
		}
		return variant
	}
	cases := []struct {
		name  string
		build func(t *testing.T, f *awsFixture, variant string) []string
	}{
		{"XDG_CONFIG_HOME spelled in another case", func(t *testing.T, f *awsFixture, variant string) []string {
			t.Helper()
			writeFile(t, filepath.Join(f.root, "cfg", "drydock", "aws.tfvars"), "x\n", 0o600)
			return withProfile("XDG_CONFIG_HOME=" + filepath.Join(variant, "cfg"))
		}},
		{"tfvars a symlink to a case variant of an in-repo path", func(t *testing.T, f *awsFixture, variant string) []string {
			t.Helper()
			writeFile(t, filepath.Join(f.root, "stash", "aws.tfvars"), "x\n", 0o600)
			replaceTfvars(t, f, filepath.Join(variant, "stash", "aws.tfvars"))
			return loggedIn
		}},
		{"the private directory a symlink to a case variant", func(t *testing.T, f *awsFixture, variant string) []string {
			t.Helper()
			writeFile(t, filepath.Join(f.root, "stash", "aws.tfvars"), "x\n", 0o600)
			require.NoError(t, os.RemoveAll(f.priv))
			require.NoError(t, os.Symlink(filepath.Join(variant, "stash"), f.priv))
			return loggedIn
		}},
	}
	for _, sub := range []string{"plan", "up", "down"} {
		for _, tc := range cases {
			t.Run(sub+": "+tc.name, func(t *testing.T) {
				f := newAWSFixture(t)
				env := tc.build(t, f, variantOf(t, f))
				switch sub {
				case "up":
					env = append(slices.Clone(env), applyEnv(savedPlanDigest))
				case "down":
					env = append(slices.Clone(env), applyEnv("destroy"))
				}
				res := f.aws(t, sub, env...)
				assert.Equal(t, 2, res.code, res.stderr)
				assert.Contains(t, res.stderr, "inside the repository")
				assert.Empty(t, f.calls(t))
			})
		}
	}
}

func TestAWSGuardsNeverPrintCredentialValues(t *testing.T) {
	f := newAWSFixture(t)
	res := f.aws(t, "plan", append(slices.Clone(loggedIn), "AWS_SECRET_ACCESS_KEY=value-that-must-not-print", "AWS_SESSION_TOKEN=token-that-must-not-print")...)
	assert.Equal(t, 2, res.code)
	assert.NotContains(t, res.stdout+res.stderr, "must-not-print")
}

func TestAWSUp(t *testing.T) {
	t.Run("applies the saved plan and nothing else, then removes it", func(t *testing.T) {
		f := newAWSFixture(t)
		f.savePlan(t)
		res := f.aws(t, "up", append(slices.Clone(loggedIn), applyEnv(savedPlanDigest), "TF_LOG=trace")...)
		require.Equal(t, 0, res.code, res.stderr)

		chdir := "-chdir=" + f.module()
		require.Len(t, f.calls(t), 2)
		assert.Equal(t, tab("tofu", chdir, "init", "-input=false", "-lockfile=readonly", "-backend-config=path="+filepath.Join(f.priv, "aws", "terraform.tfstate")), f.calls(t)[0])
		assert.Regexp(t, "^"+regexp.QuoteMeta(tab("tofu", chdir, "apply", "-input=false", filepath.Join(f.priv, "aws", "apply.")))+`[A-Za-z0-9]+$`, f.calls(t)[1],
			"the apply takes a private copy of the plan, not the saved file")
		applied, err := os.ReadFile(filepath.Join(f.rec, "applied"))
		require.NoError(t, err)
		assert.Equal(t, "saved plan", string(applied), "the copy holds the approved plan")
		assert.Empty(t, f.copies(t), "the copy is removed")
		f.assertPrivatePathsAreAbsoluteAndOutside(t)
		for _, c := range f.calls(t) {
			assert.NotContains(t, c, "-var-file")
			assert.NotContains(t, c, "-auto-approve")
		}
		assert.NotContains(t, f.envOf(t, 1), "TF_LOG")
		assert.NoFileExists(t, f.plan(), "the approved plan is applied once")
	})

	for _, consent := range []string{
		"", "1", "true", "YES", "yes", "y", "no", "destroy", sha("another plan"),
		strings.ToUpper(savedPlanDigest), savedPlanDigest + " ", savedPlanDigest[:32],
	} {
		t.Run("refuses DRYDOCK_AWS_APPLY="+strconv.Quote(consent), func(t *testing.T) {
			f := newAWSFixture(t)
			f.savePlan(t)
			res := f.aws(t, "up", append(slices.Clone(loggedIn), applyEnv(consent))...)
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, "DRYDOCK_AWS_APPLY")
			assert.Empty(t, f.calls(t))
			assert.FileExists(t, f.plan(), "a refusal leaves the plan alone")
			assert.Empty(t, f.copies(t))
		})
	}
	t.Run("refuses with DRYDOCK_AWS_APPLY unset", func(t *testing.T) {
		f := newAWSFixture(t)
		f.savePlan(t)
		res := f.aws(t, "up", loggedIn...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Empty(t, f.calls(t))
	})
	t.Run("a plan replaced after it was approved is refused", func(t *testing.T) {
		f := newAWSFixture(t)
		f.savePlan(t)
		writeFile(t, f.plan(), "a different plan", 0o600)
		res := f.aws(t, "up", append(slices.Clone(loggedIn), applyEnv(savedPlanDigest))...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "not the sha256 of the saved plan")
		assert.Empty(t, f.calls(t))
		assert.FileExists(t, f.plan())
		assert.Empty(t, f.copies(t), "a refusal leaves no copy")
	})
	t.Run("files named apply.* that init rewrites are never applied: the copy is made after init", func(t *testing.T) {
		f := newAWSFixture(t)
		f.savePlan(t)
		writeFile(t, filepath.Join(f.rec, "swap-copy"), "", 0o600)
		res := f.aws(t, "up", append(slices.Clone(loggedIn), applyEnv(savedPlanDigest))...)
		require.Equal(t, 0, res.code, res.stderr)
		applied, err := os.ReadFile(filepath.Join(f.rec, "applied"))
		require.NoError(t, err)
		assert.Equal(t, "saved plan", string(applied), "the approved bytes are what apply reads")
	})
	t.Run("a plan swapped while init runs is refused before apply", func(t *testing.T) {
		f := newAWSFixture(t)
		f.savePlan(t)
		writeFile(t, filepath.Join(f.rec, "swap-plan"), "", 0o600)
		res := f.aws(t, "up", append(slices.Clone(loggedIn), applyEnv(savedPlanDigest))...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "not the sha256 of the saved plan")
		require.Len(t, f.callsTo(t, "tofu"), 1, "init only: no apply")
		assert.NoFileExists(t, filepath.Join(f.rec, "applied"))
		assert.Empty(t, f.copies(t))
	})
	t.Run("consent without a saved plan says to run make aws-plan", func(t *testing.T) {
		f := newAWSFixture(t)
		res := f.aws(t, "up", append(slices.Clone(loggedIn), applyEnv(savedPlanDigest))...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "make aws-plan")
		assert.Empty(t, f.calls(t))
	})
	t.Run("a failing apply fails the command and still removes the plan", func(t *testing.T) {
		f := newAWSFixture(t)
		f.savePlan(t)
		writeFile(t, filepath.Join(f.rec, "fail-apply"), "", 0o600)
		res := f.aws(t, "up", append(slices.Clone(loggedIn), applyEnv(savedPlanDigest))...)
		assert.NotEqual(t, 0, res.code)
		assert.Len(t, f.callsTo(t, "tofu"), 2)
		assert.NoFileExists(t, f.plan())
		assert.Empty(t, f.copies(t), "a failed apply leaves no copy")
	})
	t.Run("a failing init applies nothing and removes the plan", func(t *testing.T) {
		f := newAWSFixture(t)
		f.savePlan(t)
		writeFile(t, filepath.Join(f.rec, "fail-init"), "", 0o600)
		res := f.aws(t, "up", append(slices.Clone(loggedIn), applyEnv(savedPlanDigest))...)
		assert.NotEqual(t, 0, res.code)
		assert.Len(t, f.callsTo(t, "tofu"), 1, "init only")
		assert.NoFileExists(t, f.plan())
		assert.Empty(t, f.copies(t))
	})
}

func TestAWSDown(t *testing.T) {
	t.Run("destroys with the private var file", func(t *testing.T) {
		f := newAWSFixture(t)
		res := f.aws(t, "down", append(slices.Clone(loggedIn), applyEnv("destroy"), "TF_CLI_ARGS=-lock=false")...)
		require.Equal(t, 0, res.code, res.stderr)
		chdir := "-chdir=" + f.module()
		assert.Equal(t, []string{
			tab("tofu", chdir, "init", "-input=false", "-lockfile=readonly", "-backend-config=path="+filepath.Join(f.priv, "aws", "terraform.tfstate")),
			tab("tofu", chdir, "destroy", "-input=false", "-auto-approve", "-var-file="+filepath.Join(f.priv, "aws.tfvars")),
		}, f.calls(t))
		assert.NotContains(t, f.envOf(t, 1), "TF_CLI_ARGS")
		f.assertPrivatePathsAreAbsoluteAndOutside(t)
	})
	for _, consent := range []string{"", "1", "true", "yes", "YES", "Destroy", "destroy ", "destroy-all", savedPlanDigest} {
		t.Run("refuses DRYDOCK_AWS_APPLY="+strconv.Quote(consent), func(t *testing.T) {
			f := newAWSFixture(t)
			res := f.aws(t, "down", append(slices.Clone(loggedIn), applyEnv(consent))...)
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Empty(t, f.calls(t))
		})
	}
	t.Run("refuses with DRYDOCK_AWS_APPLY unset", func(t *testing.T) {
		f := newAWSFixture(t)
		res := f.aws(t, "down", loggedIn...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Empty(t, f.calls(t))
	})
	t.Run("a failing destroy fails the command", func(t *testing.T) {
		f := newAWSFixture(t)
		writeFile(t, filepath.Join(f.rec, "fail-destroy"), "", 0o600)
		res := f.aws(t, "down", append(slices.Clone(loggedIn), applyEnv("destroy"))...)
		assert.NotEqual(t, 0, res.code)
	})
}

func TestAWSNeedsTofuFromMakeTools(t *testing.T) {
	f := newAWSFixture(t)
	require.NoError(t, os.Remove(filepath.Join(f.stubs, "tofu")))
	res := f.aws(t, "plan", loggedIn...)
	assert.Equal(t, 1, res.code)
	assert.Contains(t, res.stderr, "tofu not found")
	assert.Contains(t, res.stderr, "make tools")
}

func TestAWSLintAndTest(t *testing.T) {
	// A developer's login must not reach the offline commands.
	dirty := []string{"AWS_PROFILE=drydock-test", "AWS_ACCESS_KEY_ID=x", "AWS_SECRET_ACCESS_KEY=x", "AWS_SESSION_TOKEN=x", "AWS_REGION=us-east-1", "TF_LOG=trace", "TF_VAR_budget_email=a@example.com"}
	chdirOf := func(f *awsFixture) string { return "-chdir=" + f.module() }

	t.Run("lint", func(t *testing.T) {
		f := newAWSFixture(t)
		res := f.aws(t, "lint", dirty...)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, []string{
			tab("tofu", chdirOf(f), "init", "-backend=false", "-input=false", "-lockfile=readonly"),
			tab("tofu", chdirOf(f), "fmt", "-check", "-recursive"),
			tab("tofu", chdirOf(f), "validate"),
			tab("tflint", "--config="+filepath.Join(f.module(), ".tflint.hcl"), "--chdir="+f.module(), "--minimum-failure-severity=notice"),
		}, f.calls(t))
		for i := range 4 {
			env := f.envOf(t, i)
			for k := range env {
				assert.False(t, strings.HasPrefix(k, "AWS_"), "%s reached call %d", k, i)
				assert.False(t, strings.HasPrefix(k, "TF_LOG") || strings.HasPrefix(k, "TF_VAR_"), "%s reached call %d", k, i)
			}
		}
		assert.Equal(t, filepath.Join(f.root, ".cache", "tofu-data"), f.envOf(t, 0)["TF_DATA_DIR"])
		assert.Equal(t, filepath.Join(f.root, ".bin"), f.envOf(t, 3)["TFLINT_PLUGIN_DIR"])
		assert.NoDirExists(t, filepath.Join(f.rec, ".config", "drydock", "aws"), "no private state for lint")
	})
	t.Run("test", func(t *testing.T) {
		f := newAWSFixture(t)
		res := f.aws(t, "test", dirty...)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, []string{
			tab("tofu", chdirOf(f), "init", "-backend=false", "-input=false", "-lockfile=readonly"),
			tab("tofu", chdirOf(f), "test", "-var-file="+filepath.Join(f.module(), "aws.tfvars.example")),
		}, f.calls(t))
		for i := range 2 {
			for k := range f.envOf(t, i) {
				assert.False(t, strings.HasPrefix(k, "AWS_"), "%s reached call %d", k, i)
			}
		}
		assert.Equal(t, filepath.Join(f.root, ".cache", "tofu-data"), f.envOf(t, 1)["TF_DATA_DIR"])
	})
	t.Run("lint and test need no profile and no private files", func(t *testing.T) {
		for _, sub := range []string{"lint", "test"} {
			f := newAWSFixture(t)
			require.NoError(t, os.RemoveAll(f.priv))
			res := f.aws(t, sub)
			assert.Equal(t, 0, res.code, sub+": "+res.stderr)
		}
	})
	t.Run("a failing check fails lint", func(t *testing.T) {
		for _, step := range []string{"init", "fmt", "validate"} {
			f := newAWSFixture(t)
			writeFile(t, filepath.Join(f.rec, "fail-"+step), "", 0o600)
			res := f.aws(t, "lint")
			assert.NotEqual(t, 0, res.code, step)
			assert.Empty(t, f.callsTo(t, "tflint"), "stops before tflint when "+step+" fails")
		}
	})
	t.Run("a failing test fails make test's step", func(t *testing.T) {
		f := newAWSFixture(t)
		writeFile(t, filepath.Join(f.rec, "fail-test"), "", 0o600)
		assert.NotEqual(t, 0, f.aws(t, "test").code)
	})
	t.Run("lint without the ruleset names make tools", func(t *testing.T) {
		f := newAWSFixture(t)
		require.NoError(t, os.Remove(filepath.Join(f.root, ".bin", "tflint-ruleset-aws")))
		res := f.aws(t, "lint")
		assert.Equal(t, 1, res.code)
		assert.Contains(t, res.stderr, "make tools")
		assert.Empty(t, f.calls(t))
	})
}

func TestAWSUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"apply"}, {"PLAN"}, {""}, {"plan", "extra"}, {"--help"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			f := newAWSFixture(t)
			res := f.run(t, "aws.sh", args, "AWS_PROFILE=x", applyEnv("destroy"))
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, "usage: aws.sh plan|up|down|lint|test")
			assert.Empty(t, f.calls(t))
		})
	}
}

func TestAWSScriptNeverCallsTheAWSCLI(t *testing.T) {
	f := newAWSFixture(t)
	f.stub(t, "aws", "exit 0")
	for _, sub := range []string{"plan", "up", "down", "lint", "test"} {
		f.savePlan(t)
		consent := map[string]string{"up": savedPlanDigest, "down": "destroy"}[sub]
		res := f.aws(t, sub, append(slices.Clone(loggedIn), applyEnv(consent))...)
		require.Equal(t, 0, res.code, sub+": "+res.stderr)
	}
	assert.Empty(t, f.callsTo(t, "aws"))
	script := readRepoFile(t, "hack", "aws.sh")
	assert.NotRegexp(t, `(?m)^\s*aws\s`, script)
	assert.NotContains(t, script, "~/.aws")
	assert.NotContains(t, script, ".aws/")
}

// --- Make ----------------------------------------------------------------------------------------

func (f *fixture) makeWithEnv(t *testing.T, extra []string, args ...string) result {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "make", args...) //nolint:gosec // fixed tool, test arguments
	cmd.Dir = f.root
	cmd.Env = f.env(extra...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	res := result{stdout: out.String(), stderr: errb.String()}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.code = ee.ExitCode()
	default:
		t.Fatalf("make %v: %v", args, err)
	}
	return res
}

func TestMakeAWSTargets(t *testing.T) {
	newMakeAWS := func(t *testing.T) *awsFixture {
		t.Helper()
		f := &awsFixture{fixture: makeFixture(t)}
		f.priv = filepath.Join(f.rec, ".config", "drydock")
		writeFile(t, filepath.Join(f.priv, "aws.tfvars"), "x\n", 0o600)
		physical, err := filepath.EvalSymlinks(f.priv)
		require.NoError(t, err)
		f.priv = physical
		f.stub(t, "tofu", awsEnvStub)
		return f
	}

	t.Run("plan runs through the wrapper", func(t *testing.T) {
		f := newMakeAWS(t)
		res := f.makeWithEnv(t, loggedIn, "aws-plan")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Len(t, f.callsTo(t, "tofu"), 2)
	})
	t.Run("up refuses without the consent variable", func(t *testing.T) {
		f := newMakeAWS(t)
		f.savePlan(t)
		res := f.makeWithEnv(t, loggedIn, "aws-up")
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "DRYDOCK_AWS_APPLY")
		assert.Empty(t, f.calls(t))
		assert.FileExists(t, f.plan())
	})
	t.Run("down runs with the destroy consent", func(t *testing.T) {
		f := newMakeAWS(t)
		res := f.makeWithEnv(t, append(slices.Clone(loggedIn), applyEnv("destroy")), "aws-down")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, f.calls(t)[1], "destroy")
	})
	t.Run("down refuses the old consent value", func(t *testing.T) {
		f := newMakeAWS(t)
		res := f.makeWithEnv(t, append(slices.Clone(loggedIn), applyEnv("yes")), "aws-down")
		assert.NotEqual(t, 0, res.code)
		assert.Empty(t, f.calls(t))
	})
	t.Run("down refuses without the consent variable", func(t *testing.T) {
		f := newMakeAWS(t)
		res := f.makeWithEnv(t, loggedIn, "aws-down")
		assert.NotEqual(t, 0, res.code)
		assert.Empty(t, f.calls(t))
	})
	t.Run("up applies the saved plan with the consent variable", func(t *testing.T) {
		f := newMakeAWS(t)
		f.savePlan(t)
		res := f.makeWithEnv(t, append(slices.Clone(loggedIn), applyEnv(savedPlanDigest)), "aws-up")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, f.calls(t)[1], tab("apply", "-input=false", filepath.Join(f.priv, "aws", "apply.")))
		assert.NoFileExists(t, f.plan())
		assert.Empty(t, f.copies(t))
	})
	t.Run("make's own command-line variable counts as consent", func(t *testing.T) {
		f := newMakeAWS(t)
		f.savePlan(t)
		res := f.makeWithEnv(t, loggedIn, "aws-up", applyEnv(savedPlanDigest))
		require.Equal(t, 0, res.code, res.stderr)
	})
}

// TestGitleaksAllowlistForTheModuleTests: the one allowlist entry for the module's tests is narrow. The
// tag key it names is accepted only in the module's test files, and a real-looking key in the same
// files, or the same tag key anywhere else, is still a finding. Values are built at run time so that
// make lint does not flag this file.
func TestGitleaksAllowlistForTheModuleTests(t *testing.T) {
	const testFile = "infra/aws/bedrock/tests/filter.tftest.hcl"
	tag := "iamPrincipal" + "/drydock"
	realLooking := "q8Zk3vLw" + "0pXr7NtB" + "2yHd9sFa"
	line := func(value string) string { return "variables {\n  cost_tag_key = \"" + value + "\"\n}\n" }

	t.Run("the tag key is allowed in the module's test files", func(t *testing.T) {
		assert.NotContains(t, gitleaksFindings(t, testFile, line(tag)), "generic-api-key")
	})
	t.Run("the same tag key is still flagged elsewhere", func(t *testing.T) {
		for _, path := range []string{"docs/example.hcl", "infra/aws/bedrock/example.tfvars", "infra/aws/bedrock/tests/nested/x.tftest.hcl", "infra/aws/bedrock/tests/filter.tf"} {
			assert.Contains(t, gitleaksFindings(t, path, line(tag)), "generic-api-key", path)
		}
	})
	t.Run("a real-looking key is flagged in a test file", func(t *testing.T) {
		assert.Contains(t, gitleaksFindings(t, testFile, line(realLooking)), "generic-api-key")
	})
	t.Run("the allowed value only matches exactly", func(t *testing.T) {
		assert.Contains(t, gitleaksFindings(t, testFile, line(tag+realLooking)), "generic-api-key")
	})
}
