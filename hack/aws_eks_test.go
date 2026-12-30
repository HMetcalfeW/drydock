package hack_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- hack/aws.sh eks ------------------------------------------------------------------------------
//
// Both modules keep their files in one private directory, so the fixture here holds the files of both, with
// different bytes, and the tests show that a command of one module reads, writes and removes only its own.

const (
	savedBedrockPlan        = "saved bedrock plan"
	savedBedrockDestroyPlan = "saved bedrock destroy plan"
	savedEKSPlan            = "saved eks plan"
	savedEKSDestroyPlan     = "saved eks destroy plan"
	eksUsageLine            = "aws.sh eks plan|plan-destroy|up|down|output trust|caller_trust"
)

func newEKSFixture(t *testing.T) *awsFixture {
	t.Helper()
	f := newAWSFixture(t)
	f.setUpEKS(t)
	return f
}

// setUpEKS gives the fixture the EKS module's private inputs, next to the Bedrock ones.
func (f *awsFixture) setUpEKS(t *testing.T) {
	t.Helper()
	writeFile(t, filepath.Join(f.priv, "eks.tfvars"), "aws_account_id = \"111122223333\"\nregion = \"us-east-1\"\n", 0o600)
}

func (f *awsFixture) eks(t *testing.T, env []string, args ...string) result {
	t.Helper()
	return f.run(t, "aws.sh", append([]string{"eks"}, args...), env...)
}

func (f *awsFixture) eksPath(name string) string { return filepath.Join(f.priv, "eks", name) }

func (f *awsFixture) eksModule(name string) string {
	return filepath.Join(f.root, "infra", "aws", "eks", name)
}

// saveBothModules gives each module a state file, a saved plan and a saved destroy plan.
func (f *awsFixture) saveBothModules(t *testing.T) {
	t.Helper()
	for path, content := range map[string]string{
		f.plan():                                          savedBedrockPlan,
		f.destroyPlan():                                   savedBedrockDestroyPlan,
		f.eksPath("eks-plan.tfplan"):                      savedEKSPlan,
		f.eksPath("eks-destroy.tfplan"):                   savedEKSDestroyPlan,
		f.eksPath("terraform.tfstate"):                    "eks state\n",
		filepath.Join(f.priv, "aws", "terraform.tfstate"): "bedrock state\n",
	} {
		writeFile(t, path, content, 0o600)
	}
}

// privateTree is everything in the private directory by relative path: a file with its bytes, a link with
// its target, a directory as such.
func (f *awsFixture) privateTree(t *testing.T) map[string]string {
	t.Helper()
	tree := map[string]string{}
	require.NoError(t, filepath.WalkDir(f.priv, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(f.priv, path)
		if err != nil {
			return err
		}
		entry := "directory"
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			entry = "link to " + target
		case d.Type().IsRegular():
			data, err := os.ReadFile(path) //nolint:gosec // fixture directory
			if err != nil {
				return err
			}
			entry = "file " + string(data)
		}
		tree[filepath.ToSlash(rel)] = entry
		return nil
	}))
	return tree
}

// changedPaths lists what was added, removed or rewritten between two trees.
func changedPaths(before, after map[string]string) []string {
	var changed []string
	for path, entry := range before {
		if got, ok := after[path]; !ok || got != entry {
			changed = append(changed, path)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			changed = append(changed, path)
		}
	}
	sort.Strings(changed)
	return changed
}

var perRunCopyRE = regexp.MustCompile(`/(aws|eks)/(module|apply)\.[A-Za-z0-9]+`)

// stateCalls are the recorded calls with each per-run module copy and plan copy written without its suffix.
func (f *awsFixture) stateCalls(t *testing.T) []string {
	t.Helper()
	calls := f.fixture.calls(t)
	for i, c := range calls {
		calls[i] = perRunCopyRE.ReplaceAllString(c, "/$1/$2")
	}
	return calls
}

// TestAWSEKSKeepsTheModulesApart runs every command that reaches a state with the files of both modules
// present. Nothing outside the command's own state directory changes, byte for byte, and tofu gets that
// module's copy, state, data directory, inputs and plan.
func TestAWSEKSKeepsTheModulesApart(t *testing.T) {
	t.Parallel()
	cases := []struct {
		args    []string
		own     string // the state directory the command may change
		inputs  string
		saves   string // the plan file it writes
		applies string // the plan file it applies and consumes
		typed   string // the bytes whose sha256 the person types
		destroy bool
	}{
		{args: []string{"eks", "plan"}, own: "eks", inputs: "eks.tfvars", saves: "eks-plan.tfplan"},
		{args: []string{"eks", "plan-destroy"}, own: "eks", inputs: "eks.tfvars", saves: "eks-destroy.tfplan", destroy: true},
		{args: []string{"eks", "up"}, own: "eks", applies: "eks-plan.tfplan", typed: savedEKSPlan},
		{args: []string{"eks", "down"}, own: "eks", applies: "eks-destroy.tfplan", typed: savedEKSDestroyPlan},
		{args: []string{"plan"}, own: "aws", inputs: "aws.tfvars", saves: "plan.tfplan"},
		{args: []string{"plan-destroy"}, own: "aws", inputs: "aws.tfvars", saves: "destroy.tfplan", destroy: true},
		{args: []string{"up"}, own: "aws", applies: "plan.tfplan", typed: savedBedrockPlan},
		{args: []string{"down"}, own: "aws", applies: "destroy.tfplan", typed: savedBedrockDestroyPlan},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			t.Parallel()
			f := newEKSFixture(t)
			f.saveBothModules(t)
			env := slices.Clone(loggedIn)
			if tc.typed != "" {
				env = append(env, applyEnv(sha(tc.typed)))
			}
			before := f.privateTree(t)
			res := f.run(t, "aws.sh", tc.args, env...)
			require.Equal(t, 0, res.code, res.stderr)

			changed := changedPaths(before, f.privateTree(t))
			for _, path := range changed {
				assert.True(t, strings.HasPrefix(path, tc.own+"/"), "%s is not the %s module's", path, tc.own)
			}
			assert.Contains(t, changed, tc.own+"/"+tc.saves+tc.applies)

			own := filepath.Join(f.priv, tc.own)
			chdir := "-chdir=" + filepath.Join(own, "module")
			init := tab("tofu", chdir, "init", "-input=false", "-lockfile=readonly", "-backend-config=path="+filepath.Join(own, "terraform.tfstate"))
			var verb string
			switch {
			case tc.applies != "":
				verb = tab("tofu", chdir, "apply", "-input=false", filepath.Join(own, "apply"))
				applied, err := os.ReadFile(filepath.Join(f.rec, "applied"))
				require.NoError(t, err)
				assert.Equal(t, tc.typed, string(applied), "the approved plan of this module is applied")
				assert.NoFileExists(t, filepath.Join(own, tc.applies), "consumed")
			default:
				words := []string{"tofu", chdir, "plan"}
				if tc.destroy {
					words = append(words, "-destroy")
				}
				words = append(words, "-input=false", "-var-file="+filepath.Join(f.priv, tc.inputs), "-out="+filepath.Join(own, tc.saves))
				verb = tab(words...)
			}
			assert.Equal(t, []string{init, verb}, f.stateCalls(t))
			assert.Equal(t, filepath.Join(own, ".terraform"), f.envOf(t, 0)["TF_DATA_DIR"])

			// The copy tofu ran in holds this module's files and none of the other's.
			copyName, present, absent := "module-copy", "main.tf", "cluster.tf"
			if tc.own == "eks" {
				copyName, present, absent = "module-copy-eks", "cluster.tf", "main.tf"
			}
			assert.FileExists(t, filepath.Join(f.rec, copyName, present))
			assert.NoFileExists(t, filepath.Join(f.rec, copyName, absent))
			for _, pattern := range []string{"apply.*", "module.*", "tofu.*"} {
				leftover, err := filepath.Glob(filepath.Join(own, pattern))
				require.NoError(t, err)
				assert.Empty(t, leftover, "no module, plan or tofu copy remains")
			}
		})
	}
}

func TestAWSEKSPlanNamesTheEKSTargets(t *testing.T) {
	t.Parallel()
	for sub, next := range map[string]string{"plan": "make eks-up", "plan-destroy": "make eks-down"} {
		t.Run(sub, func(t *testing.T) {
			t.Parallel()
			f := newEKSFixture(t)
			res := f.eks(t, loggedIn, sub)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Contains(t, res.stderr, "AWS_PROFILE=drydock-test "+next+", and type "+sha("stub plan\n")+" when it asks")
		})
	}
}

// TestAWSEKSAppliesOnlyItsOwnSavedPlan: every refusal exits 2 before any tofu call and leaves the private
// directory as it was.
func TestAWSEKSAppliesOnlyItsOwnSavedPlan(t *testing.T) {
	t.Parallel()
	bedrockOnly := func(t *testing.T, f *awsFixture) {
		t.Helper()
		writeFile(t, f.plan(), savedBedrockPlan, 0o600)
		writeFile(t, f.destroyPlan(), savedBedrockDestroyPlan, 0o600)
		require.NoError(t, os.MkdirAll(f.eksPath(""), 0o700))
	}
	eksOnly := func(t *testing.T, f *awsFixture) {
		t.Helper()
		writeFile(t, f.eksPath("eks-plan.tfplan"), savedEKSPlan, 0o600)
		writeFile(t, f.eksPath("eks-destroy.tfplan"), savedEKSDestroyPlan, 0o600)
		require.NoError(t, os.MkdirAll(filepath.Join(f.priv, "aws"), 0o700))
	}
	both := func(t *testing.T, f *awsFixture) {
		t.Helper()
		f.saveBothModules(t)
	}
	cases := []struct {
		name  string
		args  []string
		setup func(t *testing.T, f *awsFixture)
		typed string // empty: there is no terminal
		want  []string
	}{
		{"eks up with only the Bedrock plan", []string{"eks", "up"}, bedrockOnly, savedBedrockPlan,
			[]string{"no saved plan at ", "/eks/eks-plan.tfplan; run make eks-plan first"}},
		{"eks down with only the Bedrock destroy plan", []string{"eks", "down"}, bedrockOnly, savedBedrockDestroyPlan,
			[]string{"no saved plan at ", "/eks/eks-destroy.tfplan; run make eks-plan-destroy first"}},
		{"eks up with the Bedrock file names in its own directory", []string{"eks", "up"}, func(t *testing.T, f *awsFixture) {
			t.Helper()
			writeFile(t, f.eksPath("plan.tfplan"), savedBedrockPlan, 0o600)
		}, savedBedrockPlan, []string{"/eks/eks-plan.tfplan; run make eks-plan first"}},
		{"eks up with only a destroy plan", []string{"eks", "up"}, func(t *testing.T, f *awsFixture) {
			t.Helper()
			writeFile(t, f.eksPath("eks-destroy.tfplan"), savedEKSDestroyPlan, 0o600)
		}, savedEKSDestroyPlan, []string{"run make eks-plan first"}},
		{"eks down with only an up plan", []string{"eks", "down"}, func(t *testing.T, f *awsFixture) {
			t.Helper()
			writeFile(t, f.eksPath("eks-plan.tfplan"), savedEKSPlan, 0o600)
		}, savedEKSPlan, []string{"run make eks-plan-destroy first"}},
		{"up with only the EKS plans", []string{"up"}, eksOnly, savedEKSPlan,
			[]string{"/aws/plan.tfplan; run make aws-plan first"}},
		{"down with only the EKS plans", []string{"down"}, eksOnly, savedEKSDestroyPlan,
			[]string{"/aws/destroy.tfplan; run make aws-plan-destroy first"}},
		{"eks up, the Bedrock plan's sha256 typed", []string{"eks", "up"}, both, savedBedrockPlan,
			[]string{"not the sha256 of the saved plan; review the plan make eks-plan printed"}},
		{"eks down, the Bedrock destroy plan's sha256 typed", []string{"eks", "down"}, both, savedBedrockDestroyPlan,
			[]string{"not the sha256 of the saved plan; review the plan make eks-plan-destroy printed"}},
		{"eks down, the sha256 of the plan for eks up typed", []string{"eks", "down"}, both, savedEKSPlan,
			[]string{"not the sha256 of the saved plan"}},
		{"up, the EKS plan's sha256 typed", []string{"up"}, both, savedEKSPlan,
			[]string{"not the sha256 of the saved plan; review the plan make aws-plan printed"}},
		{"eks up with no terminal", []string{"eks", "up"}, both, "",
			[]string{"type the sha256 that make eks-plan printed: ", "there is no terminal", "docs/eks.md"}},
		{"eks down with no terminal", []string{"eks", "down"}, both, "",
			[]string{"type the sha256 that make eks-plan-destroy printed: ", "there is no terminal"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newEKSFixture(t)
			tc.setup(t, f)
			env := slices.Clone(loggedIn)
			if tc.typed != "" {
				env = append(env, applyEnv(sha(tc.typed)))
			}
			before := f.privateTree(t)
			res := f.run(t, "aws.sh", tc.args, env...)
			assert.Equal(t, 2, res.code, res.stderr)
			for _, want := range tc.want {
				assert.Contains(t, res.stderr, want)
			}
			assert.Empty(t, f.calls(t))
			assert.Empty(t, changedPaths(before, f.privateTree(t)))
		})
	}
}

// TestAWSEKSGuards are the guards of the Bedrock module, met by the EKS module's own files, and the refusals
// of two modules that share a state. Each exits 2 before any tofu call, and the other module's files stay.
func TestAWSEKSGuards(t *testing.T) {
	t.Parallel()
	const notTracked = "files git does not track"
	replaceWithLink := func(t *testing.T, path, target string) {
		t.Helper()
		require.NoError(t, os.RemoveAll(path))
		require.NoError(t, os.Symlink(target, path))
	}
	cases := []struct {
		name string
		args []string
		edit func(t *testing.T, f *awsFixture)
		env  []string // nil: a logged in developer
		want string
	}{
		{name: "no eks.tfvars, though aws.tfvars is there", edit: func(t *testing.T, f *awsFixture) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(f.priv, "eks.tfvars")))
		}, want: "eks.tfvars is missing; copy infra/aws/eks/eks.tfvars.example there and fill it in (see docs/eks.md)"},
		{name: "eks.tfvars is writable by others", edit: func(t *testing.T, f *awsFixture) {
			t.Helper()
			require.NoError(t, os.Chmod(filepath.Join(f.priv, "eks.tfvars"), 0o666)) //nolint:gosec // the refused mode
		}, want: "is writable by its group or by others"},
		{name: "eks.tfvars is a link to aws.tfvars", edit: func(t *testing.T, f *awsFixture) {
			t.Helper()
			replaceWithLink(t, filepath.Join(f.priv, "eks.tfvars"), filepath.Join(f.priv, "aws.tfvars"))
		}, want: "is a symbolic link"},
		{name: "an untracked file in the module", edit: func(t *testing.T, f *awsFixture) {
			t.Helper()
			writeFile(t, f.eksModule("extra.tf"), "# new\n", 0o600)
		}, want: notTracked},
		{name: "an ignored x.auto.tfvars in the module", edit: func(t *testing.T, f *awsFixture) {
			t.Helper()
			writeFile(t, f.eksModule("x.auto.tfvars"), "worker_nodes = 1\n", 0o600)
		}, want: notTracked},
		{name: "a module file that is not committed", edit: func(t *testing.T, f *awsFixture) {
			t.Helper()
			writeFile(t, f.eksModule("cluster.tf"), "# changed\n", 0o600)
		}, want: "differs from HEAD"},
		{name: "no AWS_PROFILE", edit: func(*testing.T, *awsFixture) {}, env: []string{},
			want: "AWS_PROFILE is required; name the login profile of docs/eks.md"},
		{name: "HOME is another directory", edit: func(*testing.T, *awsFixture) {},
			env: withProfile("HOME=/nonexistent"), want: "this user's home directory is"},
		{name: "the state directory is a link to Bedrock's", edit: func(t *testing.T, f *awsFixture) {
			t.Helper()
			replaceWithLink(t, f.eksPath(""), filepath.Join(f.priv, "aws"))
		}, want: "are the same state; each module keeps its own"},
		{name: "the state directory is a link to Bedrock's, before either has a state", edit: func(t *testing.T, f *awsFixture) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(f.priv, "aws", "terraform.tfstate")))
			replaceWithLink(t, f.eksPath(""), filepath.Join(f.priv, "aws"))
		}, want: "are the same state; each module keeps its own"},
		{name: "Bedrock's state directory is a link to this one", args: []string{"plan"}, edit: func(t *testing.T, f *awsFixture) {
			t.Helper()
			require.NoError(t, os.Rename(filepath.Join(f.priv, "aws"), filepath.Join(f.priv, "moved")))
			replaceWithLink(t, filepath.Join(f.priv, "aws"), filepath.Join(f.priv, "eks"))
		}, want: "are the same state; each module keeps its own"},
		{name: "the state file is a link to Bedrock's", edit: func(t *testing.T, f *awsFixture) {
			t.Helper()
			replaceWithLink(t, f.eksPath("terraform.tfstate"), filepath.Join(f.priv, "aws", "terraform.tfstate"))
		}, want: "are the same state; each module keeps its own"},
		{name: "output without AWS_PROFILE", args: []string{"eks", "output", "trust"}, edit: func(*testing.T, *awsFixture) {},
			env: []string{}, want: "AWS_PROFILE is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newEKSFixture(t)
			f.saveBothModules(t)
			tc.edit(t, f)
			args, env := tc.args, tc.env
			if args == nil {
				args = []string{"eks", "plan"}
			}
			if env == nil {
				env = loggedIn
			}
			before := f.privateTree(t)
			res := f.run(t, "aws.sh", args, env...)
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.Empty(t, f.calls(t))
			// Only the command's own saved plan may be gone: a refused plan run leaves none to apply.
			changed := changedPaths(before, f.privateTree(t))
			for _, path := range changed {
				assert.Contains(t, []string{"eks/eks-plan.tfplan"}, path)
			}
		})
	}

	t.Run("an untracked file in the module is refused by every command", func(t *testing.T) {
		t.Parallel()
		for sub, typed := range map[string]string{"plan": "", "plan-destroy": "", "up": savedEKSPlan, "down": savedEKSDestroyPlan} {
			f := newEKSFixture(t)
			f.saveBothModules(t)
			writeFile(t, f.eksModule("extra.tf"), "# new\n", 0o600)
			env := slices.Clone(loggedIn)
			if typed != "" {
				env = append(env, applyEnv(sha(typed)))
			}
			res := f.eks(t, env, sub)
			assert.Equal(t, 2, res.code, sub+": "+res.stderr)
			assert.Contains(t, res.stderr, notTracked, sub)
			assert.Empty(t, f.calls(t), sub)
		}
	})

	t.Run("a file in the other module stops neither module", func(t *testing.T) {
		t.Parallel()
		f := newEKSFixture(t)
		writeFile(t, f.moduleFile("extra.tf"), "# new\n", 0o600)
		res := f.eks(t, loggedIn, "plan")
		require.Equal(t, 0, res.code, res.stderr)
		require.NoError(t, os.Remove(f.moduleFile("extra.tf")))
		writeFile(t, f.eksModule("extra.tf"), "# new\n", 0o600)
		res = f.aws(t, "plan", loggedIn...)
		require.Equal(t, 0, res.code, res.stderr)
	})
}

func TestAWSEKSUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"eks"}, {"eks", "foo"}, {"eks", "output"}, {"eks", "output", "other"}, {"eks", "output", ""},
		{"eks", "output", "trust caller_trust"}, {"eks", "output", "trust", "extra"}, {"eks", "plan", "extra"},
		{"eks", "lint"}, {"eks", "test"}, {"eks", "eks", "plan"}, {"output", "trust"}, {"lint", "eks"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			f := newEKSFixture(t)
			res := f.run(t, "aws.sh", args, "AWS_PROFILE=x", destroyEnv())
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, "usage: aws.sh plan|plan-destroy|up|down|lint|test")
			assert.Contains(t, res.stderr, eksUsageLine)
			assert.Empty(t, f.calls(t))
		})
	}
}

func TestAWSEKSOutput(t *testing.T) {
	t.Parallel()
	dirty := []string{"AWS_PROFILE=drydock-test", "AWS_ACCESS_KEY_ID=x", "AWS_SECRET_ACCESS_KEY=x", "AWS_SESSION_TOKEN=x", "TF_LOG=trace", "TF_DATA_DIR=/x/data", "HTTPS_PROXY=http://p:1"}
	for _, name := range []string{"trust", "caller_trust"} {
		t.Run(name+" goes to standard output alone, and no file is written", func(t *testing.T) {
			t.Parallel()
			f := newEKSFixture(t)
			f.saveBothModules(t)
			// tofu init prints to standard output, which the operator redirects into a trust file.
			writeFile(t, filepath.Join(f.rec, "noisy-init"), "", 0o600)
			before := f.privateTree(t)

			res := f.eks(t, dirty, "output", name)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, "stub output "+name, res.stdout)
			assert.Contains(t, res.stderr, "stub init")

			own := filepath.Join(f.priv, "eks")
			chdir := "-chdir=" + filepath.Join(own, "module")
			assert.Equal(t, []string{
				tab("tofu", chdir, "init", "-input=false", "-lockfile=readonly", "-backend-config=path="+filepath.Join(own, "terraform.tfstate")),
				tab("tofu", chdir, "output", "-json", name),
				tab("tofu", chdir, "output", "-raw", name),
			}, f.stateCalls(t))
			want := f.wantTofuEnv("TF_DATA_DIR="+filepath.Join(own, ".terraform"), "AWS_PROFILE=drydock-test")
			assert.Equal(t, want, f.envOf(t, 0))
			assert.Equal(t, want, f.envOf(t, 1))
			assert.Equal(t, want, f.envOf(t, 2))
			assert.Empty(t, changedPaths(before, f.privateTree(t)))
		})
	}
	t.Run("a state with no outputs prints nothing on standard output", func(t *testing.T) {
		t.Parallel()
		f := newEKSFixture(t)
		writeFile(t, filepath.Join(f.rec, "no-outputs"), "", 0o600)
		res := f.eks(t, loggedIn, "output", "trust")
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Empty(t, res.stdout)
		assert.Contains(t, res.stderr, "run make eks-plan and make eks-up first")
	})
	t.Run("a failing output fails the command", func(t *testing.T) {
		t.Parallel()
		f := newEKSFixture(t)
		writeFile(t, filepath.Join(f.rec, "fail-output"), "", 0o600)
		res := f.eks(t, loggedIn, "output", "trust")
		assert.NotEqual(t, 0, res.code)
		assert.Empty(t, res.stdout)
	})
}

// TestAWSEKSLintAndTest: the EKS module fails the gates on its own. TestAWSLintAndTest shows the calls.
func TestAWSEKSLintAndTest(t *testing.T) {
	t.Parallel()
	for step, sub := range map[string]string{"init": "lint", "fmt": "lint", "validate": "lint", "test": "test"} {
		t.Run("a failing "+step+" of the EKS module alone fails "+sub, func(t *testing.T) {
			t.Parallel()
			f := newEKSFixture(t)
			writeFile(t, filepath.Join(f.rec, "fail-eks-"+step), "", 0o600)
			res := f.aws(t, sub)
			assert.NotEqual(t, 0, res.code, res.stderr)
			assert.FileExists(t, filepath.Join(f.rec, "module-copy", "main.tf"), "the Bedrock module ran first")
		})
	}
	for _, sub := range []string{"lint", "test"} {
		t.Run(sub+" fails without the EKS module rather than pass over it", func(t *testing.T) {
			t.Parallel()
			f := newEKSFixture(t)
			require.NoError(t, os.RemoveAll(f.eksModule("")))
			res := f.aws(t, sub)
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, "git lists no module files")
		})
		t.Run(sub+" refuses a variable file that tofu would load in the EKS module", func(t *testing.T) {
			t.Parallel()
			f := newEKSFixture(t)
			writeFile(t, f.eksModule("y.auto.tfvars"), "worker_nodes = 1\n", 0o600)
			f.git(t, "add", "-f", "--", "infra")
			res := f.aws(t, sub)
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, "a variable file that tofu would load by itself (infra/aws/eks/y.auto.tfvars)")
		})
		t.Run(sub+" checks the EKS module as it is in the working tree", func(t *testing.T) {
			t.Parallel()
			f := newEKSFixture(t)
			writeFile(t, f.eksModule("cluster.tf"), "# changed, not committed\n", 0o600)
			res := f.aws(t, sub)
			require.Equal(t, 0, res.code, res.stderr)
			got, err := os.ReadFile(filepath.Join(f.rec, "module-copy-eks", "cluster.tf"))
			require.NoError(t, err)
			assert.Equal(t, "# changed, not committed\n", string(got))
		})
	}
}

func TestMakeEKSTargets(t *testing.T) {
	t.Parallel()
	newMakeEKS := func(t *testing.T) *awsFixture {
		t.Helper()
		f := &awsFixture{fixture: makeFixture(t)}
		f.setUpAWS(t)
		f.setUpEKS(t)
		return f
	}

	t.Run("the plan targets run through the wrapper and save the EKS plans", func(t *testing.T) {
		t.Parallel()
		for target, tc := range map[string]struct{ plan, flag, next string }{
			"eks-plan":         {"eks-plan.tfplan", "-input=false", "make eks-up"},
			"eks-plan-destroy": {"eks-destroy.tfplan", "-destroy", "make eks-down"},
		} {
			f := newMakeEKS(t)
			res := f.makeWithEnv(t, loggedIn, target)
			require.Equal(t, 0, res.code, res.stderr)
			require.Len(t, f.callsTo(t, "tofu"), 2)
			assert.Contains(t, f.callsTo(t, "tofu")[1], tc.flag)
			assert.FileExists(t, f.eksPath(tc.plan))
			assert.NoFileExists(t, f.plan())
			assert.NoFileExists(t, f.destroyPlan())
			assert.Contains(t, res.stderr, tc.next+", and type "+sha("stub plan\n")+" when it asks")
		}
	})
	t.Run("up and down apply the saved EKS plan when its sha256 is typed", func(t *testing.T) {
		t.Parallel()
		for target, plan := range map[string]string{"eks-up": savedEKSPlan, "eks-down": savedEKSDestroyPlan} {
			f := newMakeEKS(t)
			f.saveBothModules(t)
			res := f.makeWithEnv(t, append(slices.Clone(loggedIn), applyEnv(sha(plan))), target)
			require.Equal(t, 0, res.code, res.stderr)
			applied, err := os.ReadFile(filepath.Join(f.rec, "applied"))
			require.NoError(t, err)
			assert.Equal(t, plan, string(applied), target)
		}
	})
	t.Run("up and down refuse without a terminal, and with the old consent value", func(t *testing.T) {
		t.Parallel()
		for _, target := range []string{"eks-up", "eks-down"} {
			for name, env := range map[string][]string{"no terminal": loggedIn, "not the sha256": withProfile(applyEnv("yes"))} {
				f := newMakeEKS(t)
				f.saveBothModules(t)
				res := f.makeWithEnv(t, env, target)
				assert.NotEqual(t, 0, res.code, target+" "+name)
				assert.Contains(t, res.stderr, name, target)
				assert.Empty(t, f.calls(t), target+" "+name)
			}
		}
	})
	t.Run("eks-up does not apply the Bedrock plan", func(t *testing.T) {
		t.Parallel()
		f := newMakeEKS(t)
		f.savePlan(t)
		res := f.makeWithEnv(t, withProfile(applyEnv(savedPlanDigest)), "eks-up")
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "run make eks-plan first")
		assert.Empty(t, f.calls(t))
		assert.FileExists(t, f.plan())
	})
	t.Run("eks-setup and eks-scan run their scripts", func(t *testing.T) {
		t.Parallel()
		// The script records the sign-in variable it was given: make-shell.sh strips it from other recipes.
		record := "#!/bin/sh\necho \"${DRYDOCK_KUBECONFIG-unset}\" >\"$REC/ran-${0##*/}\"\n"
		for _, tc := range []struct {
			target, script, kubeconfig string
		}{
			{"eks-setup", "eks-setup.sh", "/tmp/existing-kc"},
			{"eks-scan", "eks-scan.sh", "unset"},
		} {
			f := makeFixture(t)
			writeFile(t, filepath.Join(f.root, "hack", tc.script), record, 0o700)
			var env []string
			if tc.target == "eks-setup" {
				env = []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=/tmp/existing-kc"}
			}
			res := f.makeWithEnv(t, env, tc.target)
			require.Equal(t, 0, res.code, res.stderr)
			got, err := os.ReadFile(filepath.Join(f.rec, "ran-"+tc.script))
			require.NoError(t, err, tc.target)
			assert.Equal(t, tc.kubeconfig+"\n", string(got), tc.target)
		}
	})
	t.Run("make help lists the six targets with their page", func(t *testing.T) {
		t.Parallel()
		res := makeFixture(t).make(t, "help")
		require.Equal(t, 0, res.code, res.stderr)
		for _, target := range []string{"eks-plan", "eks-plan-destroy", "eks-up", "eks-down", "eks-setup", "eks-scan"} {
			assert.Regexp(t, `(?m)^.*`+target+`\s.*docs/eks\.md`, res.stdout)
		}
	})
}
