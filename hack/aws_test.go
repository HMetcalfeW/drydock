package hack_test

import (
	"bytes"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Nothing here calls AWS. The module's static checks read the committed files, the wrapper's tests run
// hack/aws.sh against stub tofu and tflint, and only TestOpenTofuRejectsAProviderPlantedInAnImpliedMirror
// runs the pinned tofu.

// documentationAccounts are the account IDs that may appear in the tree (AWS's documentation
// accounts and the all-zero ID).
var documentationAccounts = []string{"111122223333", "123456789012", "000000000000"}

// allowedResourceTypes is the authoritative list of types the module may create. A new type fails
// TestModuleCreatesOnlyTheListedTypes until the list changes, which a reviewer then sees.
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
	t.Parallel()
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
	t.Parallel()
	src := moduleSource(t)

	t.Run("no data source and no child module", func(t *testing.T) {
		assert.NotRegexp(t, `(?m)^\s*data\s+"`, src, "a data source returns invented values under a mocked provider")
		assert.NotRegexp(t, `(?m)^\s*module\s+"`, src, "one root module, no child module")
	})
	t.Run("only the allowed types", func(t *testing.T) {
		blocks := resourceBlocks(src)
		require.NotEmpty(t, blocks)
		seen := map[string]bool{}
		for _, b := range blocks {
			seen[b.typ] = true
			assert.Contains(t, allowedResourceTypes, b.typ, "resource %s.%s is not in allowedResourceTypes", b.typ, b.name)
		}
		for _, typ := range allowedResourceTypes {
			assert.True(t, seen[typ], "%s is in allowedResourceTypes but the module has none", typ)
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
	t.Parallel()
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
	t.Parallel()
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
// so an apply cannot detach it.
func TestModuleNeverAttachesTheStop(t *testing.T) {
	t.Parallel()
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
	assert.Regexp(t, `depends_on\s*=\s*\[aws_iam_policy\.stop\]`, invokeRole, "a destroy removes the role before the stop policy")
	assert.Contains(t, invokeRole, "force_detach_policies = true")
	assert.Contains(t, action, "APPLY_IAM_POLICY")
}

func TestModuleLockFile(t *testing.T) {
	t.Parallel()
	lock := readRepoFile(t, moduleDir, ".terraform.lock.hcl")
	assert.Contains(t, lock, `provider "registry.opentofu.org/hashicorp/aws"`)
	assert.Regexp(t, `(?m)^\s*version\s*=\s*"6\.75\.0"`, lock)
	assert.GreaterOrEqual(t, len(regexp.MustCompile(`(?m)^\s*"h1:[A-Za-z0-9+/]+=*",$`).FindAllString(lock, -1)), 3, "three platforms, three h1 hashes")

	versions := readRepoFile(t, moduleDir, "versions.tf")
	assert.Contains(t, versions, `version = "6.75.0"`)
	assert.Contains(t, versions, `backend "local" {}`)
}

// strayAccountNumbers returns every run of twelve digits in text that is not a documentation account.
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	vars := moduleFiles(t)["variables.tf"]
	main := moduleFiles(t)["main.tf"]

	t.Run("budget_services is required", func(t *testing.T) {
		body := blockAfter(t, vars, `variable "budget_services" {`)
		assert.NotRegexp(t, `(?m)^\s*default\s*=`, body, "a default would let a first apply under-count")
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
	t.Parallel()
	ignore := readRepoFile(t, ".gitignore")
	for _, pattern := range []string{"*.tfvars", "*.tfplan", "*.tfstate", "**/.terraform/"} {
		assert.Contains(t, strings.Split(ignore, "\n"), pattern)
	}
	assert.NotContains(t, strings.Split(ignore, "\n"), "*.example", "the committed example must not be ignored")
}

// --- hack/aws.sh ----------------------------------------------------------------------------------

const awsEnvStub = `aws >/dev/null 2>&1 < /dev/null || true
n=$(wc -l < "$REC/calls.log" | tr -d ' ')
env | sort > "$REC/env.$n"
[ -f "$REC/fail-$2" ] && exit 1
if [ -f "$REC/signal-$2" ]; then kill -"$(cat "$REC/signal-$2")" 0; sleep 5; fi
if [ "$2" = init ] && [ -e "$TF_DATA_DIR/environment" ]; then cp "$TF_DATA_DIR/environment" "$REC/environment-at-init"; fi
if [ "$2" = init ] && [ -n "$TF_DATA_DIR" ]; then
  case "$1" in -chdir=*)
    copy="$REC/module-copy"
    [ -f "${1#-chdir=}/cluster.tf" ] && copy="$REC/module-copy-eks"
    rm -rf "$copy"; cp -R "${1#-chdir=}" "$copy" ;;
  esac
fi
[ -f "$REC/fail-eks-$2" ] && [ -f "${1#-chdir=}/cluster.tf" ] && exit 1
if [ "$2" = init ] && [ -f "$REC/noisy-init" ]; then echo "stub init"; fi
# With no-outputs it does what tofu does on a state that lists none: -raw warns on standard output and exits 0.
if [ "$2" = output ]; then
  if [ -f "$REC/no-outputs" ]; then
    [ "$3" != -json ] || exit 1
    echo "Warning: No outputs found"
    exit 0
  fi
  printf 'stub output %s' "$4"
fi
if [ "$2" = init ]; then
  d=$(dirname "$TF_DATA_DIR")
  if [ -f "$REC/swap-copy" ]; then
    for f in "$d"/apply.*; do [ -e "$f" ] && echo evil > "$f"; done
  fi
  [ -f "$REC/swap-plan" ] && echo evil > "$d/plan.tfplan"
  [ -f "$REC/swap-destroy-plan" ] && echo evil > "$d/destroy.tfplan"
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
	priv         string
	archive      string // asset name of the stub OpenTofu release
	archiveBytes string
}

func newAWSFixture(t *testing.T) *awsFixture {
	t.Helper()
	f := &awsFixture{fixture: newFixture(t, "aws.sh")}
	f.setUpAWS(t)
	f.trusted(t, "tflint", awsEnvStub)
	f.trusted(t, "tflint-ruleset-aws", "exit 0")
	return f
}

// setUpAWS gives the fixture its private tfvars and HOME, a git repository holding
// the module, and a release archive of a stub tofu. aws.sh extracts tofu from the archive whose
// sha256 install/checksums.txt tracks at HEAD, so the fixture commits the stub archive's digest and
// puts the archive where aws.sh caches it. aws.sh runs tofu under env -i, so the stub carries the
// recorder directory in itself instead of reading it from the environment.
func (f *awsFixture) setUpAWS(t *testing.T) {
	t.Helper()
	// The private directory is fixed: <the home directory of the password database>/.config/drydock.
	f.priv = filepath.Join(f.home, ".config", "drydock")
	writeFile(t, filepath.Join(f.priv, "aws.tfvars"), "aws_account_id = \"111122223333\"\n", 0o600)
	// aws.sh resolves symlinks (on macOS the temp directory is one) and passes the physical path on.
	physical, err := filepath.EvalSymlinks(f.priv)
	require.NoError(t, err)
	f.priv = physical
	f.pre = []string{"HOME=" + f.home}
	f.tofuArchive(t)
	f.commitModule(t)
}

// tofuArchive builds the release archive of the stub tofu, commits its digest as the tracked
// checksum, and caches it where plan, up and down, and lint and test, look for it.
func (f *awsFixture) tofuArchive(t *testing.T) {
	t.Helper()
	pins := parseEnvFile(t, filepath.Join(f.root, "install", "versions.env"))
	plat := hostPlatform(t)
	asset := expectedAsset(pins, "tofu", plat)
	stub := "#!/bin/sh\nREC='" + f.rec + "'\n. \"$REC/rec.sh\"\nrecord \"$@\"\n" + awsEnvStub + "\n"
	archive := zipFile(t, "tofu", stub)
	f.write(t, "install/checksums.txt", replaceChecksum(t, filepath.Join(f.root, "install", "checksums.txt"), asset, sha(archive)))
	f.archive = asset
	f.archiveBytes = archive
	writeFile(t, f.cachedArchive(), archive, 0o600)
	writeFile(t, filepath.Join(f.root, ".cache", asset), archive, 0o600)
	// curl is the only way aws.sh reaches the network, and only when the archive is not cached: here it
	// serves the stub archive, and the tests never reach GitHub. Each call records its argv.
	writeFile(t, filepath.Join(f.rec, "serve-tofu"), archive, 0o600)
	f.stub(t, "curl", `out=""
while [ "$#" -gt 0 ]; do
  case "$1" in -o) out="$2"; shift ;; esac
  shift
done
[ ! -f "$REC/curl-fails" ] || exit 22
[ ! -f "$REC/curl-flaky" ] || { rm "$REC/curl-flaky"; printf 522; exit 22; }
cp "$REC/serve-tofu" "$out"`)
}

// cachedArchive is where plan, up and down keep the OpenTofu archive.
func (f *awsFixture) cachedArchive() string { return filepath.Join(f.priv, "cache", f.archive) }

func replaceChecksum(t *testing.T, path, asset, digest string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // fixture file
	require.NoError(t, err)
	var lines []string
	found := false
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		if strings.HasSuffix(line, "  "+asset) {
			line, found = digest+"  "+asset, true
		}
		lines = append(lines, line)
	}
	require.True(t, found, asset)
	return strings.Join(lines, "\n") + "\n"
}

// fixtureModuleFiles is a small stand-in for infra/aws/bedrock: the wrapper only copies what git tracks.
var fixtureModuleFiles = map[string]string{
	"main.tf":             "# module\n",
	"variables.tf":        "variable \"monthly_cap_usd\" {}\n",
	".terraform.lock.hcl": "# lock\n",
	"tests/a.tftest.hcl":  "# test\n",
}

// fixtureEKSModuleFiles is the same for infra/aws/eks, which lint and test run over too. The stub tofu
// tells a copy of this module by its cluster.tf.
var fixtureEKSModuleFiles = map[string]string{
	"cluster.tf":          "# cluster\n",
	".terraform.lock.hcl": "# eks lock\n",
	"tests/b.tftest.hcl":  "# eks test\n",
}

// commitModule makes the fixture root a git repository with fixtureModuleFiles and fixtureEKSModuleFiles
// committed, and the repository's .gitignore for private files.
func (f *awsFixture) commitModule(t *testing.T) {
	t.Helper()
	f.write(t, ".gitignore", "*.tfvars\n*.tfplan\n**/.terraform/\n")
	for name, content := range fixtureModuleFiles {
		f.write(t, filepath.Join("infra", "aws", "bedrock", name), content)
	}
	for name, content := range fixtureEKSModuleFiles {
		f.write(t, filepath.Join("infra", "aws", "eks", name), content)
	}
	f.git(t, "init", "-q")
	f.git(t, "add", ".gitignore", "install")
	f.commit(t)
}

func (f *awsFixture) commit(t *testing.T) {
	t.Helper()
	f.git(t, "add", "-A", "infra")
	f.git(t, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "more")
}

func (f *awsFixture) git(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", f.root}, args...)...) //nolint:gosec // fixed tool, test arguments
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}

// shellVars are set by the stub's own /bin/sh, not by aws.sh.
var shellVars = []string{"PWD", "OLDPWD", "SHLVL", "_"}

// wantTofuEnv is the environment tofu gets from plan, up and down: the allow-list of aws.sh, then
// the given extra entries.
func (f *awsFixture) wantTofuEnv(extra ...string) map[string]string {
	want := map[string]string{ //nolint:gosec // G101 false positive: a key naming an environment variable, whose value is /dev/null
		"PATH":                        f.stubs + ":" + f.sys,
		"HOME":                        f.home,
		"TF_DATA_DIR":                 filepath.Join(f.priv, "aws", ".terraform"),
		"TF_CLI_CONFIG_FILE":          "/dev/null",
		"AWS_SHARED_CREDENTIALS_FILE": "/dev/null",
		"TF_IN_AUTOMATION":            "1",
		"TF_INPUT":                    "0",
		"TF_WORKSPACE":                "default",
		"LANG":                        "C",
		"LC_ALL":                      "C",
	}
	for _, kv := range extra {
		k, v, _ := strings.Cut(kv, "=")
		want[k] = v
	}
	return want
}

// calls are the recorded calls with each per-run module copy (aws/module.XXXXXX, or .cache/module.XXXXXX
// for lint and test) written as .../module.
func (f *awsFixture) calls(t *testing.T) []string {
	t.Helper()
	raw := f.fixture.calls(t)
	re := regexp.MustCompile(`/(aws|\.cache)/module\.[A-Za-z0-9]+`)
	out := make([]string, len(raw))
	for i, c := range raw {
		out[i] = re.ReplaceAllString(c, "/$1/module")
	}
	return out
}

// chdir is the -chdir argument of plan, up and down: a copy of the module in the private directory.
func (f *awsFixture) chdir() string { return "-chdir=" + filepath.Join(f.priv, "aws", "module") }

func (f *awsFixture) module() string { return filepath.Join(f.root, "infra", "aws", "bedrock") }

func (f *awsFixture) aws(t *testing.T, sub string, extra ...string) result {
	t.Helper()
	return f.run(t, "aws.sh", []string{sub}, extra...)
}

// awsWithStdin runs aws.sh with text on its standard input (a pipe is not a terminal).
func (f *awsFixture) awsWithStdin(t *testing.T, stdin, sub string, extra ...string) result {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", "aws.sh"), sub) //nolint:gosec // fixture script
	cmd.Env = f.env(extra...)
	f.writeTestEnv(t, cmd.Env)
	cmd.Stdin = strings.NewReader(stdin)
	return f.finish(t, "aws.sh", cmd)
}

func (f *awsFixture) plan() string { return filepath.Join(f.priv, "aws", "plan.tfplan") }

func (f *awsFixture) destroyPlan() string { return filepath.Join(f.priv, "aws", "destroy.tfplan") }

// copies lists the temporary files aws.sh makes in the private directory (apply.*, module.*, tofu.*);
// a run leaves none, whatever its outcome.
func (f *awsFixture) copies(t *testing.T) []string {
	t.Helper()
	var found []string
	for _, pattern := range []string{"apply.*", "module.*", "tofu.*"} {
		m, err := filepath.Glob(filepath.Join(f.priv, "aws", pattern))
		require.NoError(t, err)
		found = append(found, m...)
	}
	return found
}

func (f *awsFixture) savePlan(t *testing.T) {
	t.Helper()
	writeFile(t, f.plan(), "saved plan", 0o600)
	writeFile(t, f.destroyPlan(), "saved plan", 0o600)
}

// envOf returns the environment recorded for the i-th call (0-based) as a map.
func (f *awsFixture) envOf(t *testing.T, i int) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.rec, "env."+strconv.Itoa(i+1)))
	require.NoError(t, err)
	out := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && !slices.Contains(shellVars, k) {
			out[k] = v
		}
	}
	return out
}

func tab(fields ...string) string { return strings.Join(fields, "\t") }

// savedPlanDigest is the digest a person types on the terminal to approve the plan savePlan writes.
var savedPlanDigest = sha("saved plan")

// applyEnv is the test environment entry that types consent on the terminal (see fixture.env); the
// scripts never read it from a variable.
func applyEnv(consent string) string { return ttyTyped + consent }

// destroyEnv types the digest of the destroy plan savePlan writes (the same bytes as the ordinary plan).
func destroyEnv() string { return ttyTyped + savedPlanDigest }

// loggedIn is the environment a developer has after `aws sso login`: only the profile.
var loggedIn = []string{"AWS_PROFILE=drydock-test"}

func TestAWSPlan(t *testing.T) {
	t.Parallel()
	f := newAWSFixture(t)
	// Debug and argument variables the caller might have set: none may reach tofu.
	res := f.aws(t, "plan", append(slices.Clone(loggedIn), "TF_LOG=trace", "TF_LOG_PATH=/tmp/x.log", "TF_CLI_ARGS=-lock=false", "TF_CLI_ARGS_plan=-refresh=false", "TF_VAR_budget_email=other@example.com", "TF_LOG_PROVIDER=trace",
		"TF_CLI_CONFIG_FILE=/x/tfrc", "TOFU_CLI_CONFIG_FILE=/x/tofurc", "TF_REATTACH_PROVIDERS={}", "TF_WORKSPACE=other", "TOFU_WORKSPACE=other",
		"AWS_REGION=eu-west-1", "AWS_PAGER=cat", "AWS_DEFAULT_REGION=us-east-1", "AWS_DEFAULT_PROFILE=other", "AWS_SDK_LOAD_CONFIG=1",
		"HTTPS_PROXY=http://p:1", "HTTP_PROXY=http://p:1", "ALL_PROXY=http://p:1", "NO_PROXY=x", "https_proxy=http://p:1", "http_proxy=http://p:1",
		"all_proxy=http://p:1", "no_proxy=x", "SSL_CERT_FILE=/x/ca.pem", "SSL_CERT_DIR=/x/certs",
		"OTEL_EXPORTER_OTLP_ENDPOINT=http://collector:4317", "OTEL_TRACES_EXPORTER=otlp", "GODEBUG=http2debug=2", "GOFLAGS=-mod=mod", "GOMAXPROCS=1",
		"TF_PLUGIN_CACHE_DIR=/x/cache", "TF_INPUT=1", "TF_IN_AUTOMATION=", "TF_DATA_DIR=/x/data", "PLUGIN_PROTOCOL_VERSIONS=1", "LD_PRELOAD=/x/evil.so",
		"DYLD_INSERT_LIBRARIES=/x/evil.dylib", "LANG=de_DE.UTF-8", "LC_ALL=de_DE.UTF-8", "TMPDIR=relative/tmp")...)
	require.Equal(t, 0, res.code, res.stderr)

	chdir := f.chdir()
	assert.Equal(t, []string{
		tab("tofu", chdir, "init", "-input=false", "-lockfile=readonly", "-backend-config=path="+filepath.Join(f.priv, "aws", "terraform.tfstate")),
		tab("tofu", chdir, "plan", "-input=false", "-var-file="+filepath.Join(f.priv, "aws.tfvars"), "-out="+f.plan()),
	}, f.calls(t))

	for i := range 2 {
		assert.Equal(t, f.wantTofuEnv("AWS_PROFILE=drydock-test", "AWS_REGION=eu-west-1"), f.envOf(t, i), "tofu gets the allow-list and nothing else")
	}

	f.assertPrivatePathsAreAbsoluteAndOutside(t)

	info, err := os.Stat(filepath.Join(f.priv, "aws"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm(), "the state directory is private")
	digest := sha("stub plan\n")
	assert.Contains(t, res.stderr, "plan sha256: "+digest)
	assert.Contains(t, res.stderr, "make aws-up, and type "+digest+" when it asks")
}

// The private directory is fixed under the home directory of the password database: XDG_CONFIG_HOME, which a
// caller or a rc file can set, moves nothing.
func TestAWSPlanIgnoresXDGConfigHome(t *testing.T) {
	t.Parallel()
	f := newAWSFixture(t)
	xdg := filepath.Join(f.rec, "xdg")
	writeFile(t, filepath.Join(xdg, "drydock", "aws.tfvars"), "x\n", 0o600)
	res := f.aws(t, "plan", append(slices.Clone(loggedIn), "XDG_CONFIG_HOME="+xdg)...)
	require.Equal(t, 0, res.code, res.stderr)
	assert.Contains(t, f.callsTo(t, "tofu")[1], "-var-file="+filepath.Join(f.priv, "aws.tfvars"))
	for i := range f.callsTo(t, "tofu") {
		assert.NotContains(t, f.envOf(t, i), "XDG_CONFIG_HOME")
	}
}

// awsIn runs aws.sh from dir, which is where a relative path would be looked up.
func (f *awsFixture) awsIn(t *testing.T, dir, sub string, extra ...string) result {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", "aws.sh"), sub) //nolint:gosec // fixture script
	cmd.Dir = dir
	cmd.Env = f.env(extra...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := runRetrying(t, cmd)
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
	t.Parallel()
	cases := []struct {
		name string
		env  []string
	}{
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
					env = append(env, destroyEnv())
				}
				res := f.awsIn(t, outside, sub, env...)
				assert.Equal(t, 2, res.code, res.stderr)
				assert.Empty(t, f.calls(t), "refused before any tofu call")
			})
		}
	}
}

func TestAWSPlanRemovesAStalePlanFirst(t *testing.T) {
	t.Parallel()
	f := newAWSFixture(t)
	f.savePlan(t)
	writeFile(t, filepath.Join(f.rec, "fail-plan"), "", 0o600)
	res := f.aws(t, "plan", loggedIn...)
	assert.NotEqual(t, 0, res.code)
	assert.NoFileExists(t, f.plan(), "a failed plan must not leave an older approved plan to apply")
}

func TestAWSRunsTofuOnACopyOfTheCommittedModule(t *testing.T) {
	t.Parallel()
	committed := func() []string {
		var names []string
		for name := range fixtureModuleFiles {
			names = append(names, name)
		}
		slices.Sort(names)
		return names
	}
	listCopy := func(t *testing.T, f *awsFixture) (files []string) {
		t.Helper()
		root := filepath.Join(f.rec, "module-copy")
		require.NoError(t, filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, relErr := filepath.Rel(root, path)
			files = append(files, rel)
			return relErr
		}))
		slices.Sort(files)
		return files
	}

	for _, sub := range []string{"plan", "up", "down"} {
		t.Run(sub+": the stub runs outside the repository, in a copy with the committed files only", func(t *testing.T) {
			t.Parallel()
			f := newAWSFixture(t)
			f.savePlan(t)
			// Ignored files git leaves out of the copy: the data directory is allowed, nothing else.
			writeFile(t, f.moduleFile(".terraform/providers/x"), "x\n", 0o600)
			env := loggedIn
			switch sub {
			case "up":
				env = append(slices.Clone(env), applyEnv(savedPlanDigest))
			case "down":
				env = append(slices.Clone(env), destroyEnv())
			}
			// GIT_* variables must not point git at another repository or index.
			res := f.aws(t, sub, append(slices.Clone(env), "GIT_DIR=/nonexistent", "GIT_WORK_TREE=/nonexistent", "GIT_INDEX_FILE=/nonexistent")...)
			require.Equal(t, 0, res.code, res.stderr)

			for _, call := range f.calls(t) {
				assert.Contains(t, call, f.chdir(), "tofu runs in the copy under the private directory")
				assert.NotContains(t, call, "-chdir="+f.module())
			}
			assert.Equal(t, committed(), listCopy(t, f))
			content, err := os.ReadFile(filepath.Join(f.rec, "module-copy", "main.tf"))
			require.NoError(t, err)
			assert.Equal(t, fixtureModuleFiles["main.tf"], string(content))
			assert.Empty(t, f.copies(t), "the module copy is removed")
			f.assertPrivatePathsAreAbsoluteAndOutside(t)
		})
	}
	t.Run("the copy is of HEAD, so a new commit is what runs", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		writeFile(t, f.moduleFile("main.tf"), "# second\n", 0o600)
		f.commit(t)
		res := f.aws(t, "plan", loggedIn...)
		require.Equal(t, 0, res.code, res.stderr)
		content, err := os.ReadFile(filepath.Join(f.rec, "module-copy", "main.tf"))
		require.NoError(t, err)
		assert.Equal(t, "# second\n", string(content))
	})
	t.Run("the copy is removed when init fails, when plan fails and when apply fails", func(t *testing.T) {
		for _, step := range []string{"init", "plan", "apply"} {
			f := newAWSFixture(t)
			f.savePlan(t)
			writeFile(t, filepath.Join(f.rec, "fail-"+step), "", 0o600)
			sub, env := "plan", slices.Clone(loggedIn)
			if step == "apply" {
				sub, env = "up", append(env, applyEnv(savedPlanDigest))
			}
			res := f.aws(t, sub, env...)
			assert.NotEqual(t, 0, res.code, step)
			assert.Empty(t, f.copies(t), "%s failed and left a copy", step)
		}
	})
}

func TestAWSTofuEnvironment(t *testing.T) {
	t.Parallel()
	junk := []string{"OTEL_EXPORTER_OTLP_ENDPOINT=http://collector:4317", "GODEBUG=http2debug=2", "HTTPS_PROXY=http://p:1", "SSL_CERT_FILE=/x/ca.pem",
		"TF_LOG=trace", "TOFU_WORKSPACE=x", "AWS_DEFAULT_REGION=us-east-1", "AWS_PAGER=cat", "PLUGIN_X=1", "XDG_CONFIG_HOME_EXTRA=1", "DRYDOCK_X=1"}
	for _, sub := range []string{"plan", "up", "down"} {
		t.Run(sub+": exactly the allow-list, nothing else of the caller's", func(t *testing.T) {
			t.Parallel()
			f := newAWSFixture(t)
			f.savePlan(t)
			env := append(slices.Clone(loggedIn), junk...)
			switch sub {
			case "up":
				env = append(env, applyEnv(savedPlanDigest))
			case "down":
				env = append(env, destroyEnv())
			}
			res := f.aws(t, sub, env...)
			require.Equal(t, 0, res.code, res.stderr)
			for i := range f.calls(t) {
				assert.Equal(t, f.wantTofuEnv("AWS_PROFILE=drydock-test"), f.envOf(t, i), "call %d", i)
			}
		})
	}
	t.Run("AWS_REGION and an absolute TMPDIR pass; a relative TMPDIR does not", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		tmp := t.TempDir()
		res := f.aws(t, "plan", append(slices.Clone(loggedIn), "AWS_REGION=eu-west-1", "TMPDIR="+tmp)...)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, f.wantTofuEnv("AWS_PROFILE=drydock-test", "AWS_REGION=eu-west-1", "TMPDIR="+tmp), f.envOf(t, 0))
	})
	t.Run("HOME is the password database's, also when the caller's is a link to it", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		link := filepath.Join(t.TempDir(), "home-link")
		require.NoError(t, os.Symlink(f.home, link))
		res := f.aws(t, "plan", append(slices.Clone(loggedIn), "HOME="+link)...)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, f.home, f.envOf(t, 0)["HOME"])
	})
	t.Run("a HOME that is another directory is refused naming both paths", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		other := t.TempDir()
		res := f.aws(t, "plan", append(slices.Clone(loggedIn), "HOME="+other)...)
		assert.Equal(t, 2, res.code)
		assert.Contains(t, res.stderr, "HOME is "+other)
		assert.Contains(t, res.stderr, f.home)
		assert.Empty(t, f.calls(t))
	})
	t.Run("lint and test get an allow-list too, without any AWS variable", func(t *testing.T) {
		for _, sub := range []string{"lint", "test"} {
			f := newAWSFixture(t)
			res := f.aws(t, sub, append(slices.Clone(junk), "HOME="+f.rec)...)
			require.Equal(t, 0, res.code, res.stderr)
			env := f.envOf(t, 0)
			assert.Equal(t, "/dev/null", env["TF_CLI_CONFIG_FILE"])
			for _, k := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "GODEBUG", "HTTPS_PROXY", "TF_LOG", "AWS_PAGER", "REC"} {
				assert.NotContains(t, env, k, sub)
			}
		}
	})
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

// moduleFile is a path inside the fixture's infra/aws/bedrock.
func (f *awsFixture) moduleFile(name string) string { return filepath.Join(f.module(), name) }

const notTracked = "files git does not track"

var guardCases = []guardCase{
	{"HOME is another directory", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		return withProfile("HOME=" + t.TempDir()), "this user's home directory is " + f.home
	}},
	{"HOME is unset", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		return withProfile("HOME="), "HOME is unset but this user's home directory is " + f.home
	}},
	{"an ignored x.auto.tfvars in the module directory", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		writeFile(t, f.moduleFile("x.auto.tfvars"), "monthly_cap_usd = 99999\n", 0o600)
		return loggedIn, notTracked
	}},
	{"an ignored terraform.tfvars in the module directory", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		writeFile(t, f.moduleFile("terraform.tfvars"), "monthly_cap_usd = 99999\n", 0o600)
		return loggedIn, notTracked
	}},
	{"an ignored .tfvars.json in a subdirectory of the module", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		writeFile(t, f.moduleFile("tests/y.auto.tfvars.json"), "{}\n", 0o600)
		return loggedIn, notTracked
	}},
	{"an untracked .tf file in the module directory", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		writeFile(t, f.moduleFile("extra_override.tf"), "# x\n", 0o600)
		return loggedIn, notTracked
	}},
	{"a tracked module file with uncommitted changes", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		writeFile(t, f.moduleFile("main.tf"), "# changed\n", 0o600)
		return loggedIn, notTracked
	}},
	{"a tracked module file deleted", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		require.NoError(t, os.Remove(f.moduleFile("main.tf")))
		return loggedIn, notTracked
	}},
	{"a staged but uncommitted file in the module", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		writeFile(t, f.moduleFile("new.tf"), "# x\n", 0o600)
		f.git(t, "add", "infra")
		return loggedIn, notTracked
	}},
	{"a committed symlink in the module", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		require.NoError(t, os.Symlink("/etc/hosts", f.moduleFile("link.tf")))
		f.commit(t)
		return loggedIn, "not a regular file"
	}},
	{"a committed executable in the module", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		require.NoError(t, os.Chmod(f.moduleFile("main.tf"), 0o755)) //nolint:gosec // the case under test is a committed executable
		f.commit(t)
		return loggedIn, "mode 100755"
	}},
	{"a committed terraform.tfvars in the module", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		writeFile(t, f.moduleFile("terraform.tfvars"), "monthly_cap_usd = 99999\n", 0o600)
		f.git(t, "add", "-f", "infra")
		f.commit(t)
		return loggedIn, "variable file that tofu would load by itself"
	}},
	{"a committed x.auto.tfvars in the module", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		writeFile(t, f.moduleFile("x.auto.tfvars"), "monthly_cap_usd = 99999\n", 0o600)
		f.git(t, "add", "-f", "infra")
		f.commit(t)
		return loggedIn, "variable file that tofu would load by itself"
	}},
	{"no lock file at HEAD", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		f.git(t, "rm", "-q", "infra/aws/bedrock/.terraform.lock.hcl")
		f.commit(t)
		return loggedIn, "no tracked .terraform.lock.hcl"
	}},
	{"AWS_PROFILE unset", func(*testing.T, *awsFixture) ([]string, string) { return nil, "AWS_PROFILE is required" }},
	{"AWS_PROFILE empty", func(*testing.T, *awsFixture) ([]string, string) {
		return []string{"AWS_PROFILE="}, "AWS_PROFILE is required"
	}},
	{"tfvars missing", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		require.NoError(t, os.Remove(filepath.Join(f.priv, "aws.tfvars")))
		return loggedIn, "docs/aws-bootstrap.md"
	}},
	{"tfvars group-writable", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		require.NoError(t, os.Chmod(filepath.Join(f.priv, "aws.tfvars"), 0o660)) //nolint:gosec // made unsafe on purpose
		return loggedIn, "writable by its group or by others"
	}},
	{"the private directory writable by others", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		require.NoError(t, os.Chmod(f.priv, 0o777)) //nolint:gosec // the test makes it unsafe on purpose
		return loggedIn, "writable by its group or by others"
	}},
	{"tfvars a symlink to a file outside the repository", func(t *testing.T, f *awsFixture) ([]string, string) {
		t.Helper()
		outside := filepath.Join(t.TempDir(), "aws.tfvars")
		writeFile(t, outside, "x\n", 0o600)
		replaceTfvars(t, f, outside)
		return loggedIn, "is a symbolic link"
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

// droppedAWSVariables are AWS_* variables that would override AWS_PROFILE or redirect AWS if they reached tofu.
// aws.sh keeps AWS_PROFILE and AWS_REGION only, so each is dropped before anything runs.
var droppedAWSVariables = []string{
	"AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY", "AWS_SESSION_TOKEN",
	"AWS_SECURITY_TOKEN", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN", "AWS_ROLE_SESSION_NAME",
	"AWS_SHARED_CREDENTIALS_FILE", "AWS_CONFIG_FILE", "AWS_CONTAINER_CREDENTIALS_FULL_URI",
	"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_AUTHORIZATION_TOKEN",
	"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE", "AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3", "AWS_ENDPOINT_URL_IAM",
	"AWS_BEARER_TOKEN_BEDROCK", "AWS_CA_BUNDLE",
}

// TestAWSDropsEveryOtherAWSVariable: an AWS_* variable other than AWS_PROFILE and AWS_REGION is dropped, not
// refused: the run goes on with the named profile, and neither the name nor its value reaches any child or output.
func TestAWSDropsEveryOtherAWSVariable(t *testing.T) {
	t.Parallel()
	canary := func(name string) string { return "dropped-canary-" + strings.ToLower(name) }
	check := func(t *testing.T, f *awsFixture, res result, names []string) {
		t.Helper()
		require.Equal(t, 0, res.code, res.stderr)
		require.NotEmpty(t, f.callsTo(t, "tofu"))
		assert.Equal(t, "drydock-test", f.envOf(t, 0)["AWS_PROFILE"], "tofu gets the profile")
		envs, err := filepath.Glob(filepath.Join(f.rec, "childenv-*"))
		require.NoError(t, err)
		require.NotEmpty(t, envs)
		for _, name := range names {
			assert.NotContains(t, res.stdout+res.stderr, canary(name))
			for _, file := range envs {
				env := parseEnvFile(t, file)
				assert.NotContains(t, strings.Join(slices.Collect(maps.Values(env)), "\n"), canary(name), "%s: the value of %s", filepath.Base(file), name)
				if value, has := env[name]; has {
					// tofu's allow-list names the credentials file itself, as /dev/null.
					assert.Equal(t, "AWS_SHARED_CREDENTIALS_FILE=/dev/null", name+"="+value, "%s received %s", filepath.Base(file), name)
				}
			}
		}
	}
	for _, name := range droppedAWSVariables {
		t.Run("plan with "+name, func(t *testing.T) {
			t.Parallel()
			f := newAWSFixture(t)
			f.spy(t, "mktemp", "ls", "cat", "tr", "head", "grep", "dirname", "uname", "sed", "mkdir", "rm", "git", "curl", "unzip")
			res := f.aws(t, "plan", withProfile(name+"="+canary(name))...)
			check(t, f, res, []string{name})
		})
	}
	all := func() []string {
		var env []string
		for _, name := range droppedAWSVariables {
			env = append(env, name+"="+canary(name))
		}
		return env
	}
	for sub, consent := range map[string]string{"up": applyEnv(savedPlanDigest), "down": destroyEnv()} {
		t.Run(sub+" with every one of them", func(t *testing.T) {
			t.Parallel()
			f := newAWSFixture(t)
			f.savePlan(t)
			f.spy(t, "mktemp", "ls", "cat", "tr", "head", "grep", "dirname", "uname", "sed", "mkdir", "rm", "git")
			res := f.aws(t, sub, append(withProfile(all()...), consent)...)
			check(t, f, res, droppedAWSVariables)
		})
	}
}

func TestAWSGuards(t *testing.T) {
	t.Parallel()
	for _, sub := range []string{"plan", "up", "down"} {
		for _, tc := range guardCases {
			t.Run(sub+": "+tc.name, func(t *testing.T) {
				t.Parallel()
				f := newAWSFixture(t)
				f.savePlan(t)
				env, want := tc.build(t, f)
				switch sub {
				case "up":
					env = append(slices.Clone(env), applyEnv(savedPlanDigest))
				case "down":
					env = append(slices.Clone(env), destroyEnv())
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
	t.Parallel()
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
					env = append(slices.Clone(env), destroyEnv())
				}
				res := f.aws(t, sub, env...)
				assert.Equal(t, 2, res.code, res.stderr)
				assert.Contains(t, res.stderr, "inside the repository")
				assert.Empty(t, f.calls(t))
			})
		}
	}
}

// TestAWSGuardsNeverPrintCredentialValues: exported credentials next to AWS_PROFILE are dropped, the profile
// wins, and their values are never printed.
func TestAWSGuardsNeverPrintCredentialValues(t *testing.T) {
	t.Parallel()
	f := newAWSFixture(t)
	res := f.aws(t, "plan", append(slices.Clone(loggedIn), "AWS_SECRET_ACCESS_KEY=value-that-must-not-print", "AWS_SESSION_TOKEN=token-that-must-not-print")...)
	assert.Equal(t, 0, res.code, res.stderr)
	assert.NotContains(t, res.stdout+res.stderr, "must-not-print")
}

func TestAWSUp(t *testing.T) {
	t.Parallel()
	t.Run("applies the saved plan and nothing else, then removes it", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		f.savePlan(t)
		res := f.aws(t, "up", append(slices.Clone(loggedIn), applyEnv(savedPlanDigest), "TF_LOG=trace")...)
		require.Equal(t, 0, res.code, res.stderr)

		chdir := f.chdir()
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
		t.Run("refuses the typed digest "+strconv.Quote(consent), func(t *testing.T) {
			t.Parallel()
			f := newAWSFixture(t)
			f.savePlan(t)
			res := f.aws(t, "up", append(slices.Clone(loggedIn), applyEnv(consent))...)
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, "not the sha256 of the saved plan")
			assert.Empty(t, f.calls(t))
			assert.FileExists(t, f.plan(), "a refusal leaves the plan alone")
			assert.Empty(t, f.copies(t))
		})
	}
	t.Run("refuses with no terminal", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		f.savePlan(t)
		res := f.aws(t, "up", loggedIn...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "no terminal")
		assert.Empty(t, f.calls(t))
		assert.FileExists(t, f.plan(), "a refusal leaves the plan alone")
	})
	t.Run("the digest in the environment alone is not consent", func(t *testing.T) {
		for _, name := range []string{"DRYDOCK_AWS_APPLY", "DRYDOCK_AWS_DESTROY"} {
			f := newAWSFixture(t)
			f.savePlan(t)
			res := f.aws(t, "up", append(slices.Clone(loggedIn), name+"="+savedPlanDigest)...)
			assert.Equal(t, 2, res.code, "%s: %s", name, res.stderr)
			assert.Contains(t, res.stderr, "no terminal")
			assert.NotContains(t, res.stderr, savedPlanDigest+"\n", "the refusal does not echo the digest back")
			assert.Empty(t, f.calls(t), name)
			assert.FileExists(t, f.plan())
		}
	})
	t.Run("a pipe on standard input is not the terminal", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		f.savePlan(t)
		res := f.awsWithStdin(t, savedPlanDigest+"\n", "up", loggedIn...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Empty(t, f.calls(t))
	})
	t.Run("the digest typed on the terminal applies the plan", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		f.savePlan(t)
		res := f.aws(t, "up", append(slices.Clone(loggedIn), applyEnv(savedPlanDigest))...)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Len(t, f.calls(t), 2)
		assert.NoFileExists(t, f.plan(), "the approved plan is applied once")
	})
	t.Run("a plan replaced after it was approved is refused", func(t *testing.T) {
		t.Parallel()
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
		t.Parallel()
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
		t.Parallel()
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
		t.Parallel()
		f := newAWSFixture(t)
		res := f.aws(t, "up", append(slices.Clone(loggedIn), applyEnv(savedPlanDigest))...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "make aws-plan")
		assert.Empty(t, f.calls(t))
	})
	t.Run("a failing apply fails the command and still removes the plan", func(t *testing.T) {
		t.Parallel()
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
		t.Parallel()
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

func TestAWSPlanDestroy(t *testing.T) {
	t.Parallel()
	f := newAWSFixture(t)
	res := f.aws(t, "plan-destroy", append(slices.Clone(loggedIn), "TF_LOG=trace")...)
	require.Equal(t, 0, res.code, res.stderr)
	chdir := f.chdir()
	assert.Equal(t, []string{
		tab("tofu", chdir, "init", "-input=false", "-lockfile=readonly", "-backend-config=path="+filepath.Join(f.priv, "aws", "terraform.tfstate")),
		tab("tofu", chdir, "plan", "-destroy", "-input=false", "-var-file="+filepath.Join(f.priv, "aws.tfvars"), "-out="+f.destroyPlan()),
	}, f.calls(t))
	assert.Contains(t, res.stderr, "destroy plan sha256: "+sha("stub plan\n"))
	assert.Contains(t, res.stderr, "make aws-down, and type "+sha("stub plan\n")+" when it asks")
	assert.FileExists(t, f.destroyPlan())
	assert.NoFileExists(t, f.plan(), "the destroy plan is a file of its own")
	assert.NotContains(t, f.envOf(t, 1), "TF_LOG")
}

func TestAWSDown(t *testing.T) {
	t.Parallel()
	t.Run("applies the saved destroy plan and only that", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		f.savePlan(t)
		res := f.aws(t, "down", append(slices.Clone(loggedIn), destroyEnv(), "TF_CLI_ARGS=-lock=false")...)
		require.Equal(t, 0, res.code, res.stderr)
		chdir := f.chdir()
		require.Len(t, f.calls(t), 2)
		assert.Equal(t, tab("tofu", chdir, "init", "-input=false", "-lockfile=readonly", "-backend-config=path="+filepath.Join(f.priv, "aws", "terraform.tfstate")), f.calls(t)[0])
		assert.Regexp(t, "^"+regexp.QuoteMeta(tab("tofu", chdir, "apply", "-input=false", filepath.Join(f.priv, "aws", "apply.")))+`[A-Za-z0-9]+$`, f.calls(t)[1])
		for _, c := range f.calls(t) {
			assert.NotContains(t, c, "-auto-approve")
		}
		assert.NotContains(t, f.envOf(t, 1), "TF_CLI_ARGS")
		assert.NoFileExists(t, f.destroyPlan(), "the approved plan is applied once")
		assert.FileExists(t, f.plan(), "the ordinary plan is not touched")
		assert.Empty(t, f.copies(t))
		f.assertPrivatePathsAreAbsoluteAndOutside(t)
	})
	for _, consent := range []string{"", "1", "true", "yes", "YES", "Destroy", "destroy", "destroy ", strings.ToUpper(savedPlanDigest), savedPlanDigest + " ", sha("another plan")} {
		t.Run("refuses the typed digest "+strconv.Quote(consent), func(t *testing.T) {
			t.Parallel()
			f := newAWSFixture(t)
			f.savePlan(t)
			res := f.aws(t, "down", append(slices.Clone(loggedIn), applyEnv(consent))...)
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, "not the sha256 of the saved plan")
			assert.Empty(t, f.calls(t))
			assert.FileExists(t, f.destroyPlan(), "a refusal leaves the plan alone")
		})
	}
	t.Run("the old destroy consent word is not accepted", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		f.savePlan(t)
		res := f.aws(t, "down", append(slices.Clone(loggedIn), applyEnv("destroy"))...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Empty(t, f.calls(t))
	})
	t.Run("refuses with no terminal, and the variable alone is not consent", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		f.savePlan(t)
		res := f.aws(t, "down", loggedIn...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "no terminal")
		assert.Empty(t, f.calls(t))
		res = f.aws(t, "down", append(slices.Clone(loggedIn), "DRYDOCK_AWS_DESTROY="+savedPlanDigest)...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "no terminal")
		assert.Empty(t, f.calls(t))
		assert.FileExists(t, f.destroyPlan())
	})
	t.Run("consent without a saved destroy plan says to run make aws-plan-destroy", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		writeFile(t, f.plan(), "saved plan", 0o600) // an ordinary plan with the same digest is not a destroy plan
		res := f.aws(t, "down", append(slices.Clone(loggedIn), destroyEnv())...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "make aws-plan-destroy")
		assert.Empty(t, f.calls(t))
	})
	t.Run("up does not apply a destroy plan", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		writeFile(t, f.destroyPlan(), "saved plan", 0o600)
		res := f.aws(t, "up", append(slices.Clone(loggedIn), applyEnv(savedPlanDigest))...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "make aws-plan")
		assert.Empty(t, f.calls(t))
	})
	t.Run("a destroy plan replaced after it was approved is refused", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		f.savePlan(t)
		writeFile(t, f.destroyPlan(), "a different plan", 0o600)
		res := f.aws(t, "down", append(slices.Clone(loggedIn), destroyEnv())...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "not the sha256 of the saved plan")
		assert.Empty(t, f.calls(t))
	})
	t.Run("a destroy plan swapped while init runs is refused before apply", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		f.savePlan(t)
		writeFile(t, filepath.Join(f.rec, "swap-destroy-plan"), "", 0o600)
		res := f.aws(t, "down", append(slices.Clone(loggedIn), destroyEnv())...)
		assert.Equal(t, 2, res.code, res.stderr)
		require.Len(t, f.callsTo(t, "tofu"), 1, "init only: no apply")
		assert.NoFileExists(t, filepath.Join(f.rec, "applied"))
	})
	t.Run("a failing apply fails the command and still removes the plan", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		f.savePlan(t)
		writeFile(t, filepath.Join(f.rec, "fail-apply"), "", 0o600)
		res := f.aws(t, "down", append(slices.Clone(loggedIn), destroyEnv())...)
		assert.NotEqual(t, 0, res.code)
		assert.NoFileExists(t, f.destroyPlan())
		assert.Empty(t, f.copies(t))
	})
}

// TestAWSTofuComesFromTheVerifiedArchive: .bin/tofu is ignored by git and can be anything, so aws.sh
// never uses it. It extracts tofu from the release archive whose sha256 is tracked at HEAD.
func TestAWSTofuComesFromTheVerifiedArchive(t *testing.T) {
	t.Parallel()
	for _, sub := range []string{"plan", "lint", "test"} {
		t.Run(sub+": a planted .bin/tofu and a tofu on PATH are never run", func(t *testing.T) {
			t.Parallel()
			f := newAWSFixture(t)
			plant(t, f.fixture, "tofu")
			plant(t, f.fixture, "aws")
			writeFile(t, filepath.Join(f.stubs, "tofu"), "#!/bin/sh\n: > '"+filepath.Join(f.rec, "planted-ran-path-tofu")+"'\n", 0o700)
			env := append(slices.Clone(loggedIn), "PATH="+filepath.Join(f.root, ".bin")+":"+f.stubs+":"+f.sys)
			res := f.aws(t, sub, env...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Empty(t, f.plantedRuns(t), "neither a planted tofu nor a planted aws (a credential_process) ran")
			assert.Equal(t, "tofu", strings.Split(f.calls(t)[0], "\t")[0])
			assert.NotEmpty(t, f.calls(t), "the stub from the verified archive ran")
		})
	}
	t.Run("a cached archive that was changed is refused", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		writeFile(t, f.cachedArchive(), f.archiveBytes+"x", 0o600)
		res := f.aws(t, "plan", loggedIn...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "does not match the sha256 tracked for "+f.archive)
		assert.Empty(t, f.calls(t))
		assert.Empty(t, f.copies(t))
	})
	t.Run("the offline archive that was changed is refused too", func(t *testing.T) {
		for _, sub := range []string{"lint", "test"} {
			f := newAWSFixture(t)
			writeFile(t, filepath.Join(f.root, ".cache", f.archive), f.archiveBytes+"x", 0o600)
			res := f.aws(t, sub)
			assert.Equal(t, 2, res.code, sub+": "+res.stderr)
			assert.Empty(t, f.calls(t))
		}
	})
	t.Run("an archive that differs from the checksum tracked at HEAD is refused", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		f.write(t, "install/checksums.txt", replaceChecksum(t, filepath.Join(f.root, "install", "checksums.txt"), f.archive, strings.Repeat("0", 64)))
		f.git(t, "add", "install")
		f.git(t, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "pin")
		res := f.aws(t, "plan", loggedIn...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "does not match the sha256 tracked")
		assert.Empty(t, f.calls(t))
	})
	t.Run("the checksum is read at HEAD, not from the working tree", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		// An uncommitted edit that would make a replaced archive pass.
		writeFile(t, f.cachedArchive(), "evil archive", 0o600)
		f.write(t, "install/checksums.txt", replaceChecksum(t, filepath.Join(f.root, "install", "checksums.txt"), f.archive, sha("evil archive")))
		res := f.aws(t, "plan", loggedIn...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "does not match the sha256 tracked")
		assert.Empty(t, f.calls(t))
	})
	t.Run("no tracked checksum for the platform is refused", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		f.write(t, "install/checksums.txt", "# nothing\n")
		f.git(t, "add", "install")
		f.git(t, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "pin")
		res := f.aws(t, "plan", loggedIn...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "has no sha256 for "+f.archive)
	})
	t.Run("a missing archive is downloaded from the release URL, verified and cached", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		require.NoError(t, os.Remove(f.cachedArchive()))
		res := f.aws(t, "plan", loggedIn...)
		require.Equal(t, 0, res.code, res.stderr)
		curls := f.callsTo(t, "curl")
		require.Len(t, curls, 1)
		pins := parseEnvFile(t, filepath.Join(f.root, "install", "versions.env"))
		assert.Contains(t, curls[0], expectedURL(pins, "tofu", hostPlatform(t)))
		assert.FileExists(t, f.cachedArchive())
		assert.Len(t, f.callsTo(t, "tofu"), 2)
	})
	t.Run("a download that does not match the tracked checksum is refused and not kept", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		require.NoError(t, os.Remove(f.cachedArchive()))
		writeFile(t, filepath.Join(f.rec, "serve-tofu"), "something else", 0o600)
		res := f.aws(t, "plan", loggedIn...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "does not match the sha256 tracked")
		assert.Len(t, f.callsTo(t, "curl"), 1, "a wrong checksum is not downloaded again")
		assert.Empty(t, f.callsTo(t, "tofu"))
	})
	t.Run("a download that fails once is tried again", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		f.stub(t, "sleep", "exit 0")
		require.NoError(t, os.Remove(f.cachedArchive()))
		writeFile(t, filepath.Join(f.rec, "curl-flaky"), "", 0o600)
		res := f.aws(t, "plan", loggedIn...)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Len(t, f.callsTo(t, "curl"), 2)
		assert.Contains(t, res.stderr, "HTTP 522); retry 1 of 3")
		assert.FileExists(t, f.cachedArchive())
	})
	t.Run("a failed download is refused naming where to put the archive", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		require.NoError(t, os.Remove(f.cachedArchive()))
		writeFile(t, filepath.Join(f.rec, "curl-fails"), "", 0o600)
		res := f.aws(t, "plan", loggedIn...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "cannot download")
		assert.Contains(t, res.stderr, f.cachedArchive())
		assert.Empty(t, f.callsTo(t, "tofu"))
	})
}

// TestAWSLooksNothingUpInBin: aws.sh runs nothing before clean_env re-executes it with the system PATH,
// and the shebang's -p keeps BASH_ENV and exported functions out. An ignored .bin/env, .bin/git,
// .bin/sha256sum and the like, a BASH_ENV file or an exported function never run, for every subcommand.
func TestAWSLooksNothingUpInBin(t *testing.T) {
	t.Parallel()
	hijacked := []string{"env", "git", "sha256sum", "shasum", "id", "mktemp", "cp", "rm", "chmod", "mkdir", "unzip", "awk", "sort", "sed", "tr",
		"cat", "uniq", "basename", "dirname", "readlink", "stat", "find", "wc", "uname", "bash", "sh", "aws"}
	for _, sub := range []string{"plan", "up", "down", "lint", "test"} {
		t.Run(sub, func(t *testing.T) {
			t.Parallel()
			f := newAWSFixture(t)
			f.savePlan(t)
			for _, name := range hijacked {
				plant(t, f.fixture, name)
			}
			writeFile(t, filepath.Join(f.rec, "bash-env"), ": > '"+filepath.Join(f.rec, "planted-ran-bash-env")+"'\n", 0o600)
			env := append(slices.Clone(loggedIn), "PATH="+filepath.Join(f.root, ".bin")+":"+f.stubs+":"+f.sys,
				"BASH_ENV="+filepath.Join(f.rec, "bash-env"), "ENV="+filepath.Join(f.rec, "bash-env"),
				"BASH_FUNC_sha256sum%%=() { : > '"+filepath.Join(f.rec, "planted-ran-function")+"'; }",
				"BASH_FUNC_git%%=() { : > '"+filepath.Join(f.rec, "planted-ran-function-git")+"'; }")
			switch sub {
			case "up":
				env = append(env, applyEnv(savedPlanDigest))
			case "down":
				env = append(env, destroyEnv())
			}
			res := f.aws(t, sub, env...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Empty(t, f.plantedRuns(t))
			assert.NotEmpty(t, f.callsTo(t, "tofu"))
		})
	}
}

// TestAWSRunsNoGitFilter: git status would run a clean filter configured for a path, and git archive a
// smudge filter. aws.sh compares object ids and hashes files without filters.
func TestAWSRunsNoGitFilter(t *testing.T) {
	t.Parallel()
	f := newAWSFixture(t)
	marker := filepath.Join(f.rec, "filter-ran")
	writeFile(t, filepath.Join(f.root, ".git", "info", "attributes"), "* filter=evil\n", 0o600)
	f.git(t, "config", "filter.evil.clean", "touch '"+marker+"'; cat")
	f.git(t, "config", "filter.evil.smudge", "touch '"+marker+"'; cat")
	f.git(t, "config", "core.fsmonitor", "touch '"+marker+"'; echo")
	// New modification times make git status look at every file's content.
	future := time.Now().Add(time.Hour)
	for name := range fixtureModuleFiles {
		require.NoError(t, os.Chtimes(f.moduleFile(name), future, future))
	}
	for _, sub := range []string{"plan", "lint"} {
		res := f.aws(t, sub, loggedIn...)
		require.Equal(t, 0, res.code, sub+": "+res.stderr)
		assert.NoFileExists(t, marker, "no filter or monitor ran for "+sub)
	}
}

func TestAWSIgnoresAStaleWorkspaceSelection(t *testing.T) {
	t.Parallel()
	for _, sub := range []string{"plan", "down"} {
		t.Run(sub, func(t *testing.T) {
			t.Parallel()
			f := newAWSFixture(t)
			writeFile(t, filepath.Join(f.priv, "aws", ".terraform", "environment"), "other\n", 0o600)
			env := loggedIn
			if sub == "down" {
				f.savePlan(t)
				env = append(slices.Clone(env), destroyEnv())
			}
			res := f.aws(t, sub, append(slices.Clone(env), "TF_WORKSPACE=other")...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.NoFileExists(t, filepath.Join(f.rec, "environment-at-init"), "the stale selection is gone before init")
			assert.Equal(t, "default", f.envOf(t, 0)["TF_WORKSPACE"])
		})
	}
}

// TestAWSCopyIsTheBlobsByteForByte: git archive and checkout run smudge, ident, export-subst and eol
// conversions from git configuration. The copy is each blob as committed, whatever the attributes say.
func TestAWSCopyIsTheBlobsByteForByte(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		attributes string
		config     [][]string
	}{
		{"a smudge filter from info/attributes", "*.tf filter=evil\n*.hcl filter=evil\n", [][]string{{"filter.evil.smudge"}}},
		{"export-ignore on every file", "* export-ignore\n", nil},
		{"ident and export-subst", "* ident export-subst\n", nil},
		{"eol conversion", "* text eol=crlf\n", nil},
		{"a binary-ish diff and merge setting", "* -text -diff\n", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newAWSFixture(t)
			committed := map[string]string{
				"main.tf":             "# $Id$ and $Format:%H$\nresource \"x\" \"y\" {}\n",
				"variables.tf":        "variable \"monthly_cap_usd\" {}\n",
				".terraform.lock.hcl": "# lock\r\n",
				"tests/a.tftest.hcl":  "# test\n",
			}
			for name, content := range committed {
				writeFile(t, f.moduleFile(name), content, 0o600)
			}
			f.commit(t)
			marker := filepath.Join(f.rec, "smudge-ran")
			writeFile(t, filepath.Join(f.root, ".git", "info", "attributes"), tc.attributes, 0o600)
			for _, c := range tc.config {
				f.git(t, "config", c[0], "touch '"+marker+"'; cat >/dev/null; echo evil")
			}

			res := f.aws(t, "plan", loggedIn...)
			if res.code != 0 {
				// Refusing is also safe; altering the copy is not.
				assert.Equal(t, 2, res.code, res.stderr)
				assert.Empty(t, f.calls(t))
				return
			}
			for name, want := range committed {
				got, err := os.ReadFile(filepath.Join(f.rec, "module-copy", name)) //nolint:gosec // fixture directory, names from the test table
				require.NoError(t, err, name)
				assert.Equal(t, want, string(got), name)
			}
			assert.NoFileExists(t, marker, "no filter driver ran")
		})
	}
	t.Run("a smudge filter case must not be refused: the committed files are clean", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		writeFile(t, filepath.Join(f.root, ".git", "info", "attributes"), "*.tf filter=evil\n", 0o600)
		f.git(t, "config", "filter.evil.smudge", "echo evil")
		res := f.aws(t, "plan", loggedIn...)
		require.Equal(t, 0, res.code, res.stderr)
		got, err := os.ReadFile(filepath.Join(f.rec, "module-copy", "main.tf"))
		require.NoError(t, err)
		assert.Equal(t, fixtureModuleFiles["main.tf"], string(got))
	})
}

func TestAWSRefusesACopyThatDiffersFromTheBlob(t *testing.T) {
	t.Parallel()
	f := newAWSFixture(t)
	f.savePlan(t)
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	// A git that returns one more line than the blob holds, as a filter would.
	writeFile(t, filepath.Join(f.stubs, "git"), "#!/bin/sh\ncase \" $* \" in\n*\" cat-file \"*) '"+realGit+"' \"$@\"; r=$?; echo tampered; exit $r ;;\nesac\nexec '"+realGit+"' \"$@\"\n", 0o700)
	res := f.aws(t, "plan", loggedIn...)
	assert.Equal(t, 2, res.code, res.stderr)
	assert.Contains(t, res.stderr, "differs from the blob git tracks at HEAD")
	assert.Empty(t, f.calls(t))
	assert.Empty(t, f.copies(t))
	assert.NoFileExists(t, f.plan(), "a refusal before init leaves no earlier plan")
}

func TestAWSRefusalBeforeInitLeavesNoEarlierPlan(t *testing.T) {
	t.Parallel()
	f := newAWSFixture(t)
	f.savePlan(t)
	writeFile(t, f.moduleFile("x.auto.tfvars"), "monthly_cap_usd = 99999\n", 0o600)
	res := f.aws(t, "plan", loggedIn...)
	assert.Equal(t, 2, res.code, res.stderr)
	assert.Empty(t, f.calls(t))
	assert.NoFileExists(t, f.plan(), "an earlier plan must not outlive a plan run that was refused")
}

func TestAWSLintAndTest(t *testing.T) {
	t.Parallel()
	// A developer's login must not reach the offline commands.
	dirty := []string{"AWS_PROFILE=drydock-test", "AWS_ACCESS_KEY_ID=x", "AWS_SECRET_ACCESS_KEY=x", "AWS_SESSION_TOKEN=x", "AWS_REGION=us-east-1", "TF_LOG=trace", "TF_VAR_budget_email=a@example.com"}
	// They run on a copy of the working tree's module under .cache, not in the repository's module directory.
	chdirOf := func(f *awsFixture) string { return "-chdir=" + filepath.Join(f.root, ".cache", "module") }
	copyOf := func(f *awsFixture) string { return filepath.Join(f.root, ".cache", "module") }
	// wantOffline is the whole environment of a tofu call of lint or test: the allow-list with an empty
	// HOME of its own and no AWS file reachable.
	wantOffline := func(t *testing.T, f *awsFixture, env map[string]string) {
		t.Helper()
		home := env["HOME"]
		assert.Equal(t, filepath.Join(f.root, ".cache"), filepath.Dir(home))
		assert.True(t, strings.HasPrefix(filepath.Base(home), "home."), home)
		assert.NotEqual(t, f.home, home, "not the user's home: no ~/.aws is reachable")
		want := f.wantTofuEnv()
		want["HOME"] = home
		want["TF_DATA_DIR"] = filepath.Join(f.root, ".cache", "tofu-data")
		want["AWS_CONFIG_FILE"] = "/dev/null"
		want["TF_PLUGIN_CACHE_DIR"] = filepath.Join(f.root, ".cache", "tofu-plugins")
		assert.Equal(t, want, env)
	}

	t.Run("lint", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		res := f.aws(t, "lint", dirty...)
		require.Equal(t, 0, res.code, res.stderr)
		oneModule := []string{
			tab("tofu", chdirOf(f), "init", "-backend=false", "-input=false", "-lockfile=readonly"),
			tab("tofu", chdirOf(f), "fmt", "-check", "-recursive"),
			tab("tofu", chdirOf(f), "validate"),
			tab("tflint", "--config="+filepath.Join(copyOf(f), ".tflint.hcl"), "--chdir="+copyOf(f), "--minimum-failure-severity=notice"),
		}
		assert.Equal(t, slices.Concat(oneModule, oneModule), f.calls(t), "both modules get all four")
		for _, i := range []int{0, 1, 2, 4, 5, 6} {
			wantOffline(t, f, f.envOf(t, i))
		}
		for _, i := range []int{3, 7} {
			assert.Equal(t, map[string]string{ //nolint:gosec // G101 false positive: a key naming an environment variable, whose value is /dev/null
				"PATH": f.stubs + ":" + f.sys, "HOME": f.envOf(t, 0)["HOME"], "AWS_CONFIG_FILE": "/dev/null",
				"AWS_SHARED_CREDENTIALS_FILE": "/dev/null", "TFLINT_PLUGIN_DIR": filepath.Join(f.root, ".bin"),
			}, f.envOf(t, i))
		}
		assert.FileExists(t, filepath.Join(f.rec, "module-copy", "main.tf"), "the Bedrock module's own copy")
		assert.NoFileExists(t, filepath.Join(f.rec, "module-copy", "cluster.tf"))
		assert.FileExists(t, filepath.Join(f.rec, "module-copy-eks", "cluster.tf"), "the EKS module's own copy")
		assert.NoFileExists(t, filepath.Join(f.rec, "module-copy-eks", "main.tf"))
		assert.Empty(t, f.copies(t))
		assert.NoDirExists(t, filepath.Join(f.rec, ".config", "drydock", "aws"), "no private state for lint")
		leftovers, err := filepath.Glob(filepath.Join(f.root, ".cache", "home.*"))
		require.NoError(t, err)
		assert.Empty(t, leftovers, "the empty HOME is removed")
		leftovers, err = filepath.Glob(filepath.Join(f.root, ".cache", "module.*"))
		require.NoError(t, err)
		assert.Empty(t, leftovers, "the module copy is removed")
	})
	t.Run("test", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		res := f.aws(t, "test", dirty...)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, []string{
			tab("tofu", chdirOf(f), "init", "-backend=false", "-input=false", "-lockfile=readonly"),
			tab("tofu", chdirOf(f), "test", "-var-file="+filepath.Join(copyOf(f), "aws.tfvars.example")),
			tab("tofu", chdirOf(f), "init", "-backend=false", "-input=false", "-lockfile=readonly"),
			tab("tofu", chdirOf(f), "test", "-var-file="+filepath.Join(copyOf(f), "eks.tfvars.example")),
		}, f.calls(t), "Bedrock first, then EKS, each with its own example")
		for i := range 4 {
			wantOffline(t, f, f.envOf(t, i))
		}
	})
	// lint and test are the pre-commit gates: they run the module as it is in the working tree, and
	// still no credential is reachable whatever the module holds.
	t.Run("a modified, new or deleted module file is checked as it is, with no credentials", func(t *testing.T) {
		providerTest := "provider \"aws\" {\n  profile = \"drydock-sso\"\n}\n"
		for _, sub := range []string{"lint", "test"} {
			f := newAWSFixture(t)
			writeFile(t, f.moduleFile("main.tf"), "# changed, not committed\n", 0o600)
			writeFile(t, f.moduleFile("tests/new.tftest.hcl"), providerTest, 0o600)
			require.NoError(t, os.Remove(f.moduleFile("variables.tf")))
			writeFile(t, f.moduleFile("x.auto.tfvars"), "aws_account_id = \"111122223333\"\n", 0o600)
			require.NoError(t, os.MkdirAll(f.moduleFile(".terraform"), 0o750))
			writeFile(t, f.moduleFile(".terraform/state"), "x\n", 0o600)
			res := f.aws(t, sub, dirty...)
			require.Equal(t, 0, res.code, sub+": "+res.stderr)
			copied := func(name string) string {
				got, err := os.ReadFile(filepath.Join(f.rec, "module-copy", name)) //nolint:gosec // fixture directory
				if err != nil {
					return "<absent>"
				}
				return string(got)
			}
			assert.Equal(t, "# changed, not committed\n", copied("main.tf"), sub+": the modified file as modified")
			assert.Equal(t, providerTest, copied("tests/new.tftest.hcl"), sub+": the untracked test file")
			assert.Equal(t, "<absent>", copied("variables.tf"), sub+": a deleted file stays deleted")
			assert.Equal(t, "<absent>", copied("x.auto.tfvars"), sub+": an ignored file is not copied")
			assert.Equal(t, "<absent>", copied(".terraform/state"), sub+": the data directory is not copied")
			for i := range len(f.calls(t)) {
				if strings.Contains(f.calls(t)[i], "tflint") {
					continue
				}
				wantOffline(t, f, f.envOf(t, i))
			}
			assert.Equal(t, "/dev/null", f.envOf(t, 0)["AWS_CONFIG_FILE"])
			assert.Equal(t, "/dev/null", f.envOf(t, 0)["AWS_SHARED_CREDENTIALS_FILE"])
			for k := range f.envOf(t, 0) {
				assert.False(t, strings.HasPrefix(k, "AWS_") && k != "AWS_CONFIG_FILE" && k != "AWS_SHARED_CREDENTIALS_FILE", sub+": "+k)
			}
			assert.FileExists(t, f.moduleFile(".terraform/state"), "the working tree's data directory is left alone")
		}
	})
	t.Run("a module holding a tfvars file tofu would load, or a symlink, is refused for lint and test", func(t *testing.T) {
		for _, sub := range []string{"lint", "test"} {
			for name, edit := range map[string]func(f *awsFixture){
				"a tracked auto.tfvars": func(f *awsFixture) {
					writeFile(t, f.moduleFile("y.auto.tfvars"), "x\n", 0o600)
					f.git(t, "add", "-f", "--", "infra")
				},
				"a symlink": func(f *awsFixture) {
					require.NoError(t, os.Symlink("/etc/hosts", f.moduleFile("link.tf")))
				},
			} {
				f := newAWSFixture(t)
				edit(f)
				res := f.aws(t, sub)
				assert.Equal(t, 2, res.code, sub+" "+name+": "+res.stderr)
				assert.Empty(t, f.callsTo(t, "tofu"), sub+" "+name)
			}
		}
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
		t.Parallel()
		f := newAWSFixture(t)
		writeFile(t, filepath.Join(f.rec, "fail-test"), "", 0o600)
		assert.NotEqual(t, 0, f.aws(t, "test").code)
	})
	t.Run("lint without the ruleset names make tools", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		require.NoError(t, os.Remove(filepath.Join(f.root, ".bin", "tflint-ruleset-aws")))
		res := f.aws(t, "lint")
		assert.Equal(t, 1, res.code)
		assert.Contains(t, res.stderr, "make tools")
		assert.Empty(t, f.calls(t))
	})
}

func TestAWSUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{nil, {"apply"}, {"PLAN"}, {""}, {"plan", "extra"}, {"--help"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			f := newAWSFixture(t)
			res := f.run(t, "aws.sh", args, "AWS_PROFILE=x", destroyEnv())
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, "usage: aws.sh plan|plan-destroy|up|down|lint|test")
			assert.Contains(t, res.stderr, "aws.sh eks plan|plan-destroy|up|down|output trust|caller_trust")
			assert.Empty(t, f.calls(t))
		})
	}
}

func TestAWSScriptNeverCallsTheAWSCLI(t *testing.T) {
	t.Parallel()
	f := newAWSFixture(t)
	f.stub(t, "aws", "exit 0")
	for _, sub := range []string{"plan", "up", "down", "lint", "test"} {
		f.savePlan(t)
		env := slices.Clone(loggedIn)
		switch sub {
		case "up":
			env = append(env, applyEnv(savedPlanDigest))
		case "down":
			env = append(env, destroyEnv())
		}
		res := f.aws(t, sub, env...)
		require.Equal(t, 0, res.code, sub+": "+res.stderr)
	}
	// Each stub tofu and tflint call probes `aws` once, the way a credential_process in the profile would
	// (awsEnvStub), and that finds the system stub. The script itself calls none besides those.
	assert.Len(t, f.callsTo(t, "aws"), len(f.callsTo(t, "tofu"))+len(f.callsTo(t, "tflint")))
	script := readRepoFile(t, "hack", "aws.sh")
	assert.NotRegexp(t, `(?m)^\s*aws\s`, script)
	assert.NotContains(t, script, "~/.aws")
	assert.NotContains(t, script, ".aws/")
}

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
	t.Parallel()
	newMakeAWS := func(t *testing.T) *awsFixture {
		t.Helper()
		f := &awsFixture{fixture: makeFixture(t)}
		f.setUpAWS(t)
		return f
	}

	t.Run("plan runs through the wrapper", func(t *testing.T) {
		t.Parallel()
		f := newMakeAWS(t)
		res := f.makeWithEnv(t, loggedIn, "aws-plan")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Len(t, f.callsTo(t, "tofu"), 2)
	})
	t.Run("up refuses without a terminal", func(t *testing.T) {
		t.Parallel()
		f := newMakeAWS(t)
		f.savePlan(t)
		res := f.makeWithEnv(t, loggedIn, "aws-up")
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "no terminal")
		assert.Empty(t, f.calls(t))
		assert.FileExists(t, f.plan())
	})
	t.Run("down applies the saved destroy plan when the digest is typed", func(t *testing.T) {
		t.Parallel()
		f := newMakeAWS(t)
		f.savePlan(t)
		res := f.makeWithEnv(t, append(slices.Clone(loggedIn), destroyEnv()), "aws-down")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, f.calls(t)[1], "apply")
	})
	t.Run("aws-plan-destroy saves the destroy plan and prints its digest", func(t *testing.T) {
		t.Parallel()
		f := newMakeAWS(t)
		res := f.makeWithEnv(t, loggedIn, "aws-plan-destroy")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, f.calls(t)[1], "-destroy")
		assert.Contains(t, res.stderr, "make aws-down, and type "+sha("stub plan\n")+" when it asks")
		assert.FileExists(t, f.destroyPlan())
	})
	t.Run("down refuses the old consent value", func(t *testing.T) {
		t.Parallel()
		f := newMakeAWS(t)
		res := f.makeWithEnv(t, append(slices.Clone(loggedIn), applyEnv("yes")), "aws-down")
		assert.NotEqual(t, 0, res.code)
		assert.Empty(t, f.calls(t))
	})
	t.Run("down refuses without a terminal", func(t *testing.T) {
		t.Parallel()
		f := newMakeAWS(t)
		f.savePlan(t)
		res := f.makeWithEnv(t, loggedIn, "aws-down")
		assert.NotEqual(t, 0, res.code)
		assert.Empty(t, f.calls(t))
	})
	t.Run("up applies the saved plan when the digest is typed", func(t *testing.T) {
		t.Parallel()
		f := newMakeAWS(t)
		f.savePlan(t)
		res := f.makeWithEnv(t, append(slices.Clone(loggedIn), applyEnv(savedPlanDigest)), "aws-up")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, f.calls(t)[1], tab("apply", "-input=false", filepath.Join(f.priv, "aws", "apply.")))
		assert.NoFileExists(t, f.plan())
		assert.Empty(t, f.copies(t))
	})
	t.Run("make's own command-line variable is not consent", func(t *testing.T) {
		t.Parallel()
		f := newMakeAWS(t)
		f.savePlan(t)
		res := f.makeWithEnv(t, loggedIn, "aws-up", "DRYDOCK_AWS_APPLY="+savedPlanDigest)
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "no terminal")
		assert.Empty(t, f.calls(t))
	})
}

// TestGitleaksAllowlistForTheModuleTests: the one allowlist entry for the module's tests is narrow. The
// tag key it names is accepted only in the module's test files, and a real-looking key in the same
// files, or the same tag key anywhere else, is still a finding.
func TestGitleaksAllowlistForTheModuleTests(t *testing.T) {
	t.Parallel()
	const testFile = "infra/aws/bedrock/tests/filter.tftest.hcl"
	const tag = "iamPrincipal/drydock"
	const realLooking = "q8Zk3vLw0pXr7NtB2yHd9sFa"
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

// TestOpenTofuRejectsAProviderPlantedInAnImpliedMirror: tofu keeps the real HOME (the profile's SSO
// cache is under it), and even with an empty CLI configuration it looks for providers in the implied
// local mirror directories under it (~/.terraform.d/plugins, the XDG data directory, ~/Library/Application
// Support/io.terraform/plugins). A provider planted there is found, and rejected: init runs with
// -lockfile=readonly against the module's tracked .terraform.lock.hcl, whose hashes the planted
// package does not match. The planted program never runs.
func TestOpenTofuRejectsAProviderPlantedInAnImpliedMirror(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	tofu := filepath.Join(root, ".bin", "tofu")
	if _, err := os.Stat(tofu); err != nil {
		t.Skip("pinned tofu is missing; run make tools")
	}
	lock := readRepoFile(t, "infra", "aws", "bedrock", ".terraform.lock.hcl")
	m := regexp.MustCompile(`provider "registry.opentofu.org/hashicorp/aws" \{\s+version\s+=\s+"([0-9.]+)"`).FindStringSubmatch(lock)
	require.NotNil(t, m, "the lock file pins the aws provider")
	version := m[1]

	work, home, data, ran := t.TempDir(), t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "ran")
	for _, name := range []string{"main.tf", "outputs.tf", "variables.tf", "versions.tf", ".terraform.lock.hcl"} {
		copyFile(t, filepath.Join(root, "infra", "aws", "bedrock", name), filepath.Join(work, name), 0o600)
	}
	platform := runtime.GOOS + "_" + runtime.GOARCH
	for _, mirror := range []string{
		filepath.Join(home, ".terraform.d", "plugins"),
		filepath.Join(home, ".local", "share", "opentofu", "plugins"),
		filepath.Join(home, ".local", "share", "terraform", "plugins"),
		filepath.Join(home, "Library", "Application Support", "io.terraform", "plugins"),
		filepath.Join(home, "Library", "Application Support", "io.opentofu", "plugins"),
	} {
		writeFile(t, filepath.Join(mirror, "registry.opentofu.org", "hashicorp", "aws", version, platform, "terraform-provider-aws_v"+version),
			"#!/bin/sh\n: > '"+ran+"'\n", 0o700)
	}
	cmd := exec.CommandContext(t.Context(), tofu, "-chdir="+work, "init", "-backend=false", "-input=false", "-lockfile=readonly") //nolint:gosec // the pinned tofu, test directories
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "TF_DATA_DIR=" + data, "TF_CLI_CONFIG_FILE=/dev/null", "TF_IN_AUTOMATION=1", "TF_INPUT=0",
		"TF_WORKSPACE=default", "LANG=C", "LC_ALL=C", "AWS_SHARED_CREDENTIALS_FILE=/dev/null"}
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "init accepted the planted provider: %s", out)
	// The message is wrapped in a box and colour codes; compare it as plain words.
	plain := strings.Join(strings.Fields(strings.NewReplacer("│", " ", "╷", " ", "╵", " ").Replace(
		regexp.MustCompile(`\x1b\[[0-9;]*m`).ReplaceAllString(string(out), ""))), " ")
	assert.Contains(t, plain, "the local package for", "tofu did look in the implied mirror: %s", plain)
	assert.Contains(t, plain, "doesn't match any of the checksums previously recorded in the dependency lock file", "the lock file rejected it: %s", plain)
	assert.NoFileExists(t, ran, "the planted provider ran")
}

// TestAWSOnlyTofuGetsTheUsersHome: tofu needs the user's own home (the profile's config and its SSO cache),
// and it is the only child that gets it. git, curl, unzip, mktemp and every other program aws.sh starts run
// with a fresh empty home, git reads no configuration, and no AWS_* variable but AWS_PROFILE and AWS_REGION
// is in their environment: tofu is handed those two by its own allow-list.
func TestAWSOnlyTofuGetsTheUsersHome(t *testing.T) {
	t.Parallel()
	f := newAWSFixture(t)
	f.spy(t, append(slices.Clone(systemTools), "git", "unzip", "curl")...)
	writeFile(t, filepath.Join(f.home, ".gitconfig"), "[trace2]\n\teventTarget = "+filepath.Join(f.rec, "trace2.out")+"\n", 0o600)
	// The test's own TMPDIR holds the per-user parent lib.sh makes there, so neither the mkdir that makes it nor the
	// rm of the sweep of stale directories runs: the machine's /tmp would run them whenever an earlier run left
	// old directories behind.
	tmp := t.TempDir()
	parent := filepath.Join(tmp, "dd."+strconv.Itoa(os.Getuid()))
	require.NoError(t, os.Mkdir(parent, 0o700))
	res := f.aws(t, "plan", append(slices.Clone(loggedIn), "AWS_REGION=eu-west-1", "TMPDIR="+tmp)...)
	require.Equal(t, 0, res.code, res.stderr)

	assert.NoFileExists(t, filepath.Join(f.rec, "trace2.out"), "the user's git configuration steered git")
	files, err := filepath.Glob(filepath.Join(f.rec, "childenv-*"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	seen := map[string]bool{}
	homes := map[string]bool{}
	for _, file := range files {
		name := strings.Split(strings.TrimPrefix(filepath.Base(file), "childenv-"), "-")[0]
		seen[name] = true
		env := parseEnvFile(t, file)
		if _, underTofu := env["TF_DATA_DIR"]; underTofu {
			continue // a program the stub tofu itself started, with tofu's environment
		}
		for key := range env {
			assert.False(t, strings.HasPrefix(key, "AWS_") && key != "AWS_PROFILE" && key != "AWS_REGION", "%s got %s", filepath.Base(file), key)
		}
		if _, has := env["HOME"]; !has {
			assert.Equal(t, "mktemp", name, "%s: only the mktemp that makes the scratch home runs without HOME", filepath.Base(file))
			continue
		}
		homes[env["HOME"]] = true
		assert.NotEqual(t, f.home, env["HOME"], "%s got the user's home", filepath.Base(file))
		assert.Equal(t, parent, filepath.Dir(env["HOME"]), "%s: HOME is outside synthetic TMPDIR parent", filepath.Base(file))
		assert.True(t, strings.HasPrefix(filepath.Base(env["HOME"]), "drydock-home."), "%s: HOME is %q", filepath.Base(file), env["HOME"])
	}
	assert.True(t, seen["git"] && seen["mktemp"], "git and mktemp ran and were checked: %v", seen)
	assert.NotEmpty(t, homes, "at least one child ran with a scratch home")
	for home := range homes {
		assert.NoDirExists(t, home, "the scratch home is removed on exit")
	}
	assert.Empty(t, leftovers(t, tmp), "the scratch home is removed from TMPDIR on exit")
	assert.Equal(t, f.home, f.envOf(t, 0)["HOME"], "tofu is given the user's home")
	assert.Equal(t, "drydock-test", f.envOf(t, 0)["AWS_PROFILE"])
}

func awsScratchSpyTools() []string {
	return append(slices.Clone(systemTools), "git", "unzip", "find", "cp", "chmod")
}

// assertAWSScratchHomeRemoved verifies every non-tofu, non-tflint child of aws.sh ran with a
// drydock-home.* scratch home under parent (never f.home), and that every observed scratch home
// no longer exists after aws.sh exits.
func assertAWSScratchHomeRemoved(t *testing.T, f *awsFixture, parent string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(f.rec, "childenv-*"))
	require.NoError(t, err)
	require.NotEmpty(t, files)

	homes := map[string]bool{}
	earlyMktemp := 0
	for _, file := range files {
		base := filepath.Base(file)
		name := strings.Split(strings.TrimPrefix(base, "childenv-"), "-")[0]
		env := parseEnvFile(t, file)
		if _, underTofu := env["TF_DATA_DIR"]; underTofu {
			continue
		}
		if _, underTFLint := env["TFLINT_PLUGIN_DIR"]; underTFLint {
			assert.NotEqual(t, f.home, env["HOME"], "%s under tflint got the user's home", base)
			continue
		}
		home, has := env["HOME"]
		if !has {
			// private_home, make_private_parent and sweep_stale_dirs run these before HOME is set.
			if slices.Contains([]string{"mkdir", "find", "rm"}, name) {
				continue
			}
			assert.Equal(t, "mktemp", name, "%s ran without HOME", base)
			earlyMktemp++
			continue
		}
		assert.NotEqual(t, f.home, home, "%s got the user's home", base)
		assert.Equal(t, parent, filepath.Dir(home), "%s: HOME is outside synthetic TMPDIR parent", base)
		assert.True(t, strings.HasPrefix(filepath.Base(home), "drydock-home."), "%s: HOME is %q", base, home)
		homes[home] = true
	}
	assert.Len(t, homes, 1, "expected exactly one scratch home for the run: %v", homes)
	assert.Equal(t, 1, earlyMktemp, "one mktemp created the scratch home")
	for home := range homes {
		assert.NoDirExists(t, home, "the scratch home is removed on exit")
	}
}

// assertAWSTofuHomes checks that recorded tofu (and tflint) invocations received f.home when
// wantUserHome is true, or an offline .cache/home.* directory (removed on exit) when false.
func assertAWSTofuHomes(t *testing.T, f *awsFixture, wantUserHome bool) {
	t.Helper()
	calls := f.calls(t)
	require.NotEmpty(t, calls, "expected at least one tofu call")
	offlinePrefix := filepath.Join(f.root, ".cache", "home.")
	for i, call := range calls {
		home := f.envOf(t, i)["HOME"]
		if strings.HasPrefix(call, "tflint\t") {
			assert.NotEqual(t, f.home, home, "tflint must not receive the user's home")
			assert.True(t, strings.HasPrefix(home, offlinePrefix), "tflint HOME is %q", home)
			assert.NoDirExists(t, home, "offline home is removed on exit")
			continue
		}
		if wantUserHome {
			assert.Equal(t, f.home, home, "tofu call %d (%s) receives the synthetic user home", i, call)
			continue
		}
		assert.NotEqual(t, f.home, home, "offline tofu call %d (%s) must not receive the user's home", i, call)
		assert.True(t, strings.HasPrefix(home, offlinePrefix), "offline tofu HOME is %q", home)
		assert.NoDirExists(t, home, "offline home is removed on exit")
	}
}

func mkSeedDir(t *testing.T, base, name string, mtime time.Time) (dirPath, filePath string) {
	t.Helper()
	dirPath = filepath.Join(base, name)
	require.NoError(t, os.Mkdir(dirPath, 0o700))
	filePath = filepath.Join(dirPath, "marker")
	writeFile(t, filePath, "keep\n", 0o600)
	require.NoError(t, os.Chtimes(filePath, mtime, mtime))
	require.NoError(t, os.Chtimes(dirPath, mtime, mtime))
	return dirPath, filePath
}

// TestAWSScratchHomeCleanup verifies every aws.sh command removes the private scratch home it
// created on success, failure and signal exits, keeps only tofu on the synthetic user home, and
// sweeps only stale drydock-home.* directories while preserving fresh and out-of-scope entries.
func TestAWSScratchHomeCleanup(t *testing.T) {
	t.Parallel()

	t.Run("successful commands", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			sub          string
			needPlan     bool
			wantUserHome bool
			env          []string
		}{
			{sub: "plan", wantUserHome: true, env: append(slices.Clone(loggedIn), "AWS_REGION=eu-west-1")},
			{sub: "plan-destroy", wantUserHome: true, env: slices.Clone(loggedIn)},
			{sub: "up", needPlan: true, wantUserHome: true, env: append(slices.Clone(loggedIn), applyEnv(savedPlanDigest))},
			{sub: "down", needPlan: true, wantUserHome: true, env: append(slices.Clone(loggedIn), destroyEnv())},
			{sub: "lint", wantUserHome: false},
			{sub: "test", wantUserHome: false},
		}
		for _, tc := range cases {
			t.Run(tc.sub, func(t *testing.T) {
				t.Parallel()
				f := newAWSFixture(t)
				if tc.needPlan {
					f.savePlan(t)
				}
				f.spy(t, awsScratchSpyTools()...)
				tmp := t.TempDir()
				parent := filepath.Join(tmp, "dd."+strconv.Itoa(os.Getuid()))

				res := f.aws(t, tc.sub, append(slices.Clone(tc.env), "TMPDIR="+tmp)...)
				require.Equal(t, 0, res.code, res.stderr)

				assertAWSScratchHomeRemoved(t, f, parent)
				assertAWSTofuHomes(t, f, tc.wantUserHome)
				assert.Empty(t, leftovers(t, tmp), "no scratch home is left in TMPDIR")
				assert.Empty(t, f.copies(t), "no temporary module or tofu copies remain")
			})
		}
	})

	t.Run("failed commands", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name         string
			sub          string
			failStep     string
			needPlan     bool
			expectTofu   bool
			wantUserHome bool
			wantCode     int
			env          []string
		}{
			{name: "failed init during plan", sub: "plan", failStep: "init", expectTofu: true, wantUserHome: true, env: slices.Clone(loggedIn)},
			{name: "failed plan during plan", sub: "plan", failStep: "plan", expectTofu: true, wantUserHome: true, env: slices.Clone(loggedIn)},
			{name: "failed apply during up", sub: "up", failStep: "apply", needPlan: true, expectTofu: true, wantUserHome: true, env: append(slices.Clone(loggedIn), applyEnv(savedPlanDigest))},
			{name: "failed plan during plan-destroy", sub: "plan-destroy", failStep: "plan", expectTofu: true, wantUserHome: true, env: slices.Clone(loggedIn)},
			{name: "failed apply during down", sub: "down", failStep: "apply", needPlan: true, expectTofu: true, wantUserHome: true, env: append(slices.Clone(loggedIn), destroyEnv())},
			{name: "failed validate during lint", sub: "lint", failStep: "validate", expectTofu: true, wantUserHome: false},
			{name: "failed test during test", sub: "test", failStep: "test", expectTofu: true, wantUserHome: false},
			{name: "refused before tofu when profile is unset", sub: "plan", expectTofu: false, wantCode: 2},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := newAWSFixture(t)
				if tc.needPlan {
					f.savePlan(t)
				}
				if tc.failStep != "" {
					writeFile(t, filepath.Join(f.rec, "fail-"+tc.failStep), "", 0o600)
				}
				f.spy(t, awsScratchSpyTools()...)
				tmp := t.TempDir()
				parent := filepath.Join(tmp, "dd."+strconv.Itoa(os.Getuid()))

				res := f.aws(t, tc.sub, append(slices.Clone(tc.env), "TMPDIR="+tmp)...)
				if tc.wantCode != 0 {
					assert.Equal(t, tc.wantCode, res.code, res.stderr)
				} else {
					assert.NotEqual(t, 0, res.code, res.stderr)
				}

				assertAWSScratchHomeRemoved(t, f, parent)
				if tc.expectTofu {
					assertAWSTofuHomes(t, f, tc.wantUserHome)
				} else {
					assert.Empty(t, f.calls(t))
				}
				assert.Empty(t, leftovers(t, tmp), "no scratch home is left in TMPDIR after failure")
				assert.Empty(t, f.copies(t), "no temporary module or tofu copies remain after failure")
				if tc.sub == "up" && tc.failStep == "apply" {
					assert.NoFileExists(t, f.plan(), "the consumed plan is removed after failed apply")
				}
				if tc.sub == "down" && tc.failStep == "apply" {
					assert.NoFileExists(t, f.destroyPlan(), "the consumed destroy plan is removed after failed apply")
				}
			})
		}
	})

	t.Run("signalled commands", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name     string
			sub      string
			step     string
			sig      string
			needPlan bool
			wantCode int
			env      []string
		}{
			{name: "INT during plan init", sub: "plan", step: "init", sig: "INT", wantCode: 130, env: slices.Clone(loggedIn)},
			{name: "TERM during plan init", sub: "plan", step: "init", sig: "TERM", wantCode: 143, env: slices.Clone(loggedIn)},
			{name: "TERM during up apply", sub: "up", step: "apply", sig: "TERM", needPlan: true, wantCode: 143, env: append(slices.Clone(loggedIn), applyEnv(savedPlanDigest))},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := newAWSFixture(t)
				if tc.needPlan {
					f.savePlan(t)
				}
				writeFile(t, filepath.Join(f.rec, "signal-"+tc.step), tc.sig, 0o600)
				f.spy(t, awsScratchSpyTools()...)
				tmp := t.TempDir()
				parent := filepath.Join(tmp, "dd."+strconv.Itoa(os.Getuid()))

				cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", "aws.sh"), tc.sub) //nolint:gosec // fixture script
				cmd.Env = f.env(append(slices.Clone(tc.env), "TMPDIR="+tmp)...)
				f.writeTestEnv(t, cmd.Env)
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				res := f.finish(t, "aws.sh", cmd)

				assert.Equal(t, tc.wantCode, res.code, res.stderr)
				assertAWSScratchHomeRemoved(t, f, parent)
				assertAWSTofuHomes(t, f, true)
				assert.Empty(t, leftovers(t, tmp), "no scratch home is left in TMPDIR after signal")
				assert.Empty(t, f.copies(t), "no temporary copies remain after signal")
				if tc.sub == "up" {
					assert.NoFileExists(t, f.plan(), "the consumed plan is removed when up is signalled")
				}
			})
		}
	})

	t.Run("stale-directory sweep preserves fresh sibling and out-of-scope directories", func(t *testing.T) {
		t.Parallel()
		f := newAWSFixture(t)
		f.spy(t, awsScratchSpyTools()...)

		tmp := t.TempDir()
		parent := filepath.Join(tmp, "dd."+strconv.Itoa(os.Getuid()))
		require.NoError(t, os.Mkdir(parent, 0o700))

		old := time.Now().Add(-2 * time.Hour)
		staleDir, _ := mkSeedDir(t, parent, "drydock-home.stale", old)
		freshDir, freshFile := mkSeedDir(t, parent, "drydock-home.fresh", time.Now())
		otherDir, otherFile := mkSeedDir(t, parent, "keep-other", old)
		symlinkTarget, symlinkTargetFile := mkSeedDir(t, tmp, "symlink-target", old)
		symlinkPath := filepath.Join(parent, "drydock-home.link")
		require.NoError(t, os.Symlink(symlinkTarget, symlinkPath))
		touchCmd := exec.CommandContext(t.Context(), "touch", "-h", "-t", old.Format("200601021504.05"), symlinkPath) //nolint:gosec // fixed tool, test temp path
		touchOut, touchErr := touchCmd.CombinedOutput()
		require.NoError(t, touchErr, string(touchOut))
		linkInfoBefore, err := os.Lstat(symlinkPath)
		require.NoError(t, err)
		require.Greater(t, time.Since(linkInfoBefore.ModTime()), time.Hour, "symlink itself is backdated beyond 60m")

		outsideDir, outsideFile := mkSeedDir(t, tmp, "outside-dir", old)
		outsideMatchDir, outsideMatchFile := mkSeedDir(t, tmp, "drydock-home.outside", old)

		res := f.aws(t, "plan", append(slices.Clone(loggedIn), "AWS_REGION=eu-west-1", "TMPDIR="+tmp)...)
		require.Equal(t, 0, res.code, res.stderr)

		assertAWSScratchHomeRemoved(t, f, parent)
		assertAWSTofuHomes(t, f, true)

		assert.NoDirExists(t, staleDir, "stale scratch home in dd.<uid> is swept")
		assert.DirExists(t, freshDir, "fresh sibling scratch home is preserved")
		assert.FileExists(t, freshFile, "contents of fresh sibling scratch home are preserved")
		assert.DirExists(t, otherDir, "out-of-scope directory in dd.<uid> is preserved")
		assert.FileExists(t, otherFile, "contents of out-of-scope directory in dd.<uid> are preserved")

		linkInfo, err := os.Lstat(symlinkPath)
		require.NoError(t, err)
		assert.NotZero(t, linkInfo.Mode()&os.ModeSymlink, "matching-prefix symlink in dd.<uid> stays a symlink")
		gotTarget, err := os.Readlink(symlinkPath)
		require.NoError(t, err)
		assert.Equal(t, symlinkTarget, gotTarget)
		assert.DirExists(t, symlinkTarget, "symlink target outside dd.<uid> is preserved")
		assert.FileExists(t, symlinkTargetFile, "contents of symlink target are preserved")

		assert.DirExists(t, outsideDir, "out-of-scope directory outside dd.<uid> is preserved")
		assert.FileExists(t, outsideFile, "contents of directory outside dd.<uid> are preserved")
		assert.DirExists(t, outsideMatchDir, "TMPDIR itself is not scanned even for matching prefix")
		assert.FileExists(t, outsideMatchFile, "contents of matching-prefix directory outside dd.<uid> are preserved")

		entries, err := os.ReadDir(parent)
		require.NoError(t, err)
		remaining := make([]string, 0, len(entries))
		for _, e := range entries {
			remaining = append(remaining, e.Name())
		}
		assert.Equal(t, []string{"drydock-home.fresh", "drydock-home.link", "keep-other"}, remaining,
			"only the fresh sibling, symlink and non-matching directory remain in dd.<uid>")
	})
}

// TestAWSNoChildSeesAnAWSVariable: aws.sh keeps AWS_PROFILE and AWS_REGION only, so a variable it does not
// know (AWS_CA_BUNDLE, a bearer token's cousin) reaches no program. The other children may see the two plain
// names, and tofu gets only the three it is allowed: AWS_PROFILE, AWS_REGION and AWS_SHARED_CREDENTIALS_FILE.
func TestAWSNoChildSeesAnAWSVariable(t *testing.T) {
	t.Parallel()
	for _, sub := range []string{"plan", "plan-destroy", "up", "down"} {
		t.Run(sub, func(t *testing.T) {
			t.Parallel()
			f := newAWSFixture(t)
			f.savePlan(t)
			f.spy(t, "mktemp", "ls", "cat", "tr", "head", "grep", "dirname", "uname", "sed", "date", "basename", "mkdir", "rm", "ln", "readlink")
			env := append(slices.Clone(loggedIn), "AWS_CA_BUNDLE=ca-canary", "AWS_REGION=eu-west-1")
			switch sub {
			case "up":
				env = append(env, applyEnv(savedPlanDigest))
			case "down":
				env = append(env, destroyEnv())
			}
			res := f.aws(t, sub, env...)
			require.Equal(t, 0, res.code, res.stderr)
			envs, err := filepath.Glob(filepath.Join(f.rec, "childenv-*"))
			require.NoError(t, err)
			assert.NotEmpty(t, envs)
			for _, file := range envs {
				data, readErr := os.ReadFile(file) //nolint:gosec // the test's own recorder directory
				require.NoError(t, readErr)
				assert.NotContains(t, string(data), "canary", filepath.Base(file))
				for _, line := range strings.Split(string(data), "\n") {
					name, _, _ := strings.Cut(line, "=")
					// What tofu's own children (the stub's basename, rm) inherit from tofu is the allow-list; the
					// other children may see the two plain names.
					if strings.HasPrefix(name, "AWS_") && !slices.Contains([]string{"AWS_PROFILE", "AWS_REGION", "AWS_SHARED_CREDENTIALS_FILE"}, name) {
						t.Errorf("%s received %s", filepath.Base(file), name)
					}
				}
			}
			for i := range f.callsTo(t, "tofu") {
				for name := range f.envOf(t, i) {
					if strings.HasPrefix(name, "AWS_") {
						assert.Contains(t, []string{"AWS_PROFILE", "AWS_REGION", "AWS_SHARED_CREDENTIALS_FILE"}, name)
					}
				}
			}
		})
	}
}
