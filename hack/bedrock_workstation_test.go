package hack_test

import (
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The bedrock profile on a workstation takes its AWS session credentials from `aws sts assume-role` into the
// invoke role (lib.sh: use_aws, bedrock_account, assume_invoke_role; put-aws-secret.sh). These tests run the real
// scripts against a stub aws in a fixed directory of the fixture's (AWS_DIRS) and a stub kubectl, and show that
// the Secret holds exactly the three keys the stub's answer carried, that every refusal leaves the cluster
// alone, and that no credential reaches an argument, an environment, a log line or a file.

const (
	// 111122223333 and 123456789012 are the AWS documentation accounts, the only ones the repository allows.
	wsAccount      = "111122223333"
	wsOtherAccount = "123456789012"
	wsAccessKey    = "canary-ws-access-91c"
	wsSecretKey    = "canary-ws-secret-91c/xyz+"
	wsExpiry       = "2031-01-02T03:04:05+00:00"
	wsPutScript    = "../profiles/secrets/k8s/put-aws-secret.sh"
)

// wsSessionToken is long, so its base64 wraps if a script ever lets base64 wrap it.
var wsSessionToken = strings.Repeat("canary-ws-token-91c-", 30)

func wsCreds() []string { return []string{wsAccessKey, wsSecretKey, wsSessionToken} }

func b64enc(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// wsSessionARN is the assumed-role ARN a good answer carries for the invoke role and the session name drydock-bedrock.
func wsSessionARN(account, role, session string) string {
	return "arn:aws:sts::" + account + ":assumed-role/" + role + "/" + session
}

var wsGoodARN = wsSessionARN(wsAccount, "drydock-bedrock-invoke", "drydock-bedrock")

// wsAnswer is what the AWS CLI prints for assume-role.
func wsAnswer(t *testing.T, arn string, creds map[string]any) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"Credentials":     creds,
		"AssumedRoleUser": map[string]any{"AssumedRoleId": "AROAEXAMPLE:drydock-bedrock", "Arn": arn},
	})
	require.NoError(t, err)
	return string(data)
}

func wsGoodCreds() map[string]any {
	return map[string]any{"AccessKeyId": wsAccessKey, "SecretAccessKey": wsSecretKey, "SessionToken": wsSessionToken, "Expiration": wsExpiry}
}

// wsCredsWith returns the good credentials with one field replaced, or removed for the value "-".
func wsCredsWith(field string, value any) map[string]any {
	creds := wsGoodCreds()
	if value == "-" {
		delete(creds, field)
	} else {
		creds[field] = value
	}
	return creds
}

// awsStub installs a stub aws in the fixture's AWS_DIRS. `aws --version` prints the version in kr/aws-version
// (default 2.15.30; version 1 prints it on stderr, as it did); every other call records its argv and its
// environment, writes kr/aws-stderr to stderr and kr/aws-response to stdout, and exits with kr/aws-rc. Like the CLI
// with cli_history = enabled, it writes the answer to the history file, which is the one under the home directory
// unless AWS_CLI_HISTORY_FILE names another, and only warns when it cannot open it.
func (f *fixture) awsStub(t *testing.T) {
	t.Helper()
	writeFile(t, filepath.Join(f.awsDir(), "aws"), "#!/bin/sh\nREC='"+f.rec+"'\nKR='"+f.kr+"'\n"+
		`if [ "$1" = --version ]; then
  v=2.15.30; [ ! -f "$KR/aws-version" ] || v="$(/bin/cat "$KR/aws-version")"
  case "$v" in 1.*) echo "aws-cli/$v Python/3.9.6 Darwin/23.0.0 botocore/1.29.0" >&2 ;; *) echo "aws-cli/$v Python/3.11.8 Darwin/23.3.0 exe/arm64 prompt/off" ;; esac
  exit 0
fi
. "$REC/rec.sh"
record "$@"
`+childEnvDump+`history="${AWS_CLI_HISTORY_FILE-$HOME/.aws/cli/history/history.db}"
if [ -d "$history" ]; then
  echo "Warning: Unable to record CLI history. Check file permissions for $history" >&2
else
  /bin/mkdir -p "${history%/*}" && /bin/cat "$KR/aws-response" > "$history"
fi
[ ! -f "$KR/aws-stderr" ] || /bin/cat "$KR/aws-stderr" >&2
[ ! -f "$KR/aws-response" ] || /bin/cat "$KR/aws-response"
rc=0; [ ! -f "$KR/aws-rc" ] || rc="$(/bin/cat "$KR/aws-rc")"
exit "$rc"
`, 0o700)
}

// awsAnswers sets what the stub aws prints on stdout, and awsFails what it prints on stderr and exits with.
func (f *fixture) awsAnswers(t *testing.T, stdout string) {
	t.Helper()
	writeFile(t, filepath.Join(f.kr, "aws-response"), stdout, 0o600)
}

func (f *fixture) awsFails(t *testing.T, stderr string) {
	t.Helper()
	writeFile(t, filepath.Join(f.kr, "aws-stderr"), stderr+"\n", 0o600)
	writeFile(t, filepath.Join(f.kr, "aws-rc"), "255", 0o600)
}

func (f *fixture) awsVersion(t *testing.T, v string) {
	t.Helper()
	writeFile(t, filepath.Join(f.kr, "aws-version"), v, 0o600)
}

// tfvars writes the private aws.tfvars of docs/aws-bootstrap.md in the fixture user's home.
func (f *fixture) tfvars(t *testing.T, content string) {
	t.Helper()
	dir := filepath.Join(f.home, ".config", "drydock")
	writeFile(t, filepath.Join(dir, "aws.tfvars"), content, 0o600)
	require.NoError(t, os.Chmod(dir, 0o700)) //nolint:gosec // a private test directory
}

// awsAlias is a setup that writes the AWS CLI's alias file in the fixture user's home.
func awsAlias(content string, mode os.FileMode) func(t *testing.T, f *fixture) {
	return func(t *testing.T, f *fixture) {
		t.Helper()
		writeFile(t, filepath.Join(f.home, ".aws", "cli", "alias"), content, mode)
	}
}

const wsTfvars = "# placeholders only\naws_account_id = \"" + wsAccount + "\"\nregion = \"us-east-1\"\n"

// scratchSeenStub is the body of the kubectl stub: it also copies every file in the private scratch area at the
// time of the call, so a test can show that no credential sat in a file while the script ran.
const scratchSeenStub = kubectlStubBody + `
if [ -n "${TMPDIR-}" ]; then /usr/bin/find "$TMPDIR" -type f -exec /bin/cat {} + >> "$REC/scratch-seen" 2>/dev/null; fi
`

// bedrockWorkstation is put-aws-secret.sh (or profile.sh with it) on a macOS workstation: an answer for a good
// assume-role, the fixture user's aws.tfvars, the verified kubectl and jq (the real jq), and the stub aws.
func bedrockWorkstation(t *testing.T, withProfile bool) *fixture {
	t.Helper()
	scripts := []string{}
	if withProfile {
		scripts = append(scripts, "profile.sh")
	}
	f := newFixture(t, scripts...)
	withSecretScripts(t, f)
	if withProfile {
		f.gitInit(t)
		withProfileTools(t, f)
		writeFile(t, filepath.Join(f.rec, "values.yaml"), "providers: {}\n", 0o600)
	}
	f.trusted(t, "kubectl", scratchSeenStub)
	if !withProfile {
		f.trusted(t, "jq", `exec "`+realJQ(t)+`" "$@"`)
	}
	f.spy(t, systemTools...)
	f.keyring(t, "macos", nil)
	f.tfvars(t, wsTfvars)
	require.NoError(t, os.MkdirAll(filepath.Join(f.rec, "tmp"), 0o700))
	f.awsStub(t)
	f.awsAnswers(t, wsAnswer(t, wsGoodARN, wsGoodCreds()))
	return f
}

func (f *fixture) wsEnv(extra ...string) []string {
	return append([]string{"TMPDIR=" + filepath.Join(f.rec, "tmp"), "DRYDOCK_VALUES=" + filepath.Join(f.rec, "values.yaml")}, extra...)
}

func (f *fixture) putAWS(t *testing.T, extra ...string) result {
	t.Helper()
	return f.run(t, wsPutScript, []string{"drydock-inference", "bedrock-credentials"}, f.wsEnv(extra...)...)
}

func (f *fixture) profileBedrock(t *testing.T, extra ...string) result {
	t.Helper()
	return f.run(t, "profile.sh", []string{"bedrock"}, f.wsEnv(extra...)...)
}

// awsCalls are the recorded assume-role calls of the stub aws (`aws --version` records nothing).
func (f *fixture) awsCalls(t *testing.T) []string {
	t.Helper()
	return f.callsTo(t, "aws")
}

// helmUpgrades are the calls that install the chart. The read of the release and the offline dry run, which come
// before any credential is read, are not among them.
func (f *fixture) helmUpgrades(t *testing.T) []string {
	t.Helper()
	return slices.DeleteFunc(f.callsTo(t, "helm"), func(c string) bool { return !strings.HasPrefix(c, "helm\tupgrade") })
}

// assertNoCredentialLeaked: the three values, plain and base64, are in no output, argument, child environment
// or file under the fixture's root, the recorder directory and the user's home, except that the base64 forms are
// the content of the manifest kubectl received on stdin (apply.stdin).
func (f *fixture) assertNoCredentialLeaked(t *testing.T, res result) {
	t.Helper()
	saw := res.stdout + res.stderr + f.everythingChildrenSaw(t)
	for _, c := range wsCreds() {
		assert.NotContains(t, saw, c)
		assert.NotContains(t, saw, b64enc(c))
	}
	for _, dir := range []string{f.root, f.rec, f.home} {
		require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !d.Type().IsRegular() {
				return nil //nolint:nilerr // a socket or an unreadable entry holds no credential the test could read
			}
			data, readErr := os.ReadFile(path) //nolint:gosec // the fixture's own directories
			if readErr != nil {
				return nil //nolint:nilerr // see above
			}
			for _, c := range wsCreds() {
				assert.NotContains(t, string(data), c, path)
				if filepath.Base(path) != "apply.stdin" {
					assert.NotContains(t, string(data), b64enc(c), path)
				}
			}
			return nil
		}))
	}
}

func wsManifest(withExpiry bool) string {
	m := "apiVersion: v1\nkind: Secret\nmetadata:\n  name: bedrock-credentials\n  namespace: drydock-inference\n"
	if withExpiry {
		m += "  annotations:\n    drydock.hmetcalfew.github.io/credentials-expire-at: \"" + wsExpiry + "\"\n"
	}
	return m + "type: Opaque\ndata:\n  accessKey: " + b64enc(wsAccessKey) + "\n  secretKey: " + b64enc(wsSecretKey) +
		"\n  sessionToken: " + b64enc(wsSessionToken) + "\n"
}

// wsNamespace is what profile.sh applies before the Secret; the kubectl stub records every manifest in order.
const wsNamespace = "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: drydock-inference\n"

func (f *fixture) manifestApplied(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.rec, "apply.stdin"))
	require.NoError(t, err)
	return string(data)
}

// assertNothingChanged: no kubectl call at all, so no Secret was created, changed or deleted.
func (f *fixture) assertNothingChanged(t *testing.T) {
	t.Helper()
	assert.Empty(t, f.callsTo(t, "kubectl"), "kubectl never ran")
	assert.NoFileExists(t, filepath.Join(f.rec, "apply.stdin"))
	assert.NoFileExists(t, filepath.Join(f.rec, "secret.stdin"))
}

func TestBedrockWorkstationAssumesTheInvokeRole(t *testing.T) {
	t.Parallel()
	t.Run("the Secret holds exactly the three keys of the answer, and the expiry is annotated", func(t *testing.T) {
		t.Parallel()
		f := bedrockWorkstation(t, false)
		res := f.putAWS(t)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, wsManifest(true), f.manifestApplied(t))
		assert.Contains(t, res.stderr, "credentials expire at "+wsExpiry)
		assert.Equal(t, []string{"kubectl\tapply\t--server-side\t-f\t-"}, f.callsTo(t, "kubectl"))
		f.assertNoCredentialLeaked(t, res)
	})
	t.Run("an answer with no expiry gives a Secret with no annotation", func(t *testing.T) {
		t.Parallel()
		f := bedrockWorkstation(t, false)
		f.awsAnswers(t, wsAnswer(t, wsGoodARN, wsCredsWith("Expiration", "-")))
		res := f.putAWS(t)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, wsManifest(false), f.manifestApplied(t))
	})
	t.Run("aws is called once, with the role from aws.tfvars, the fixed session and one hour, for the default profile", func(t *testing.T) {
		t.Parallel()
		f := bedrockWorkstation(t, false)
		res := f.putAWS(t)
		require.Equal(t, 0, res.code, res.stderr)
		calls := f.awsCalls(t)
		require.Len(t, calls, 1)
		assert.Equal(t, "aws\tsts\tassume-role\t--role-arn\tarn:aws:iam::"+wsAccount+":role/drydock-bedrock-invoke"+
			"\t--role-session-name\tdrydock-bedrock\t--duration-seconds\t3600\t--profile\tdrydock\t--output\tjson\t--no-cli-pager"+
			"\t--cli-connect-timeout\t20\t--cli-read-timeout\t60", calls[0])
	})
	t.Run("AWS_PROFILE names the profile, and only aws receives it", func(t *testing.T) {
		t.Parallel()
		f := bedrockWorkstation(t, true)
		res := f.profileBedrock(t, "AWS_PROFILE=work-sso")
		require.Equal(t, 0, res.code, res.stderr)
		calls := f.awsCalls(t)
		require.Len(t, calls, 1)
		assert.Contains(t, calls[0], "\t--profile\twork-sso\t")
		assert.Equal(t, wsNamespace+wsManifest(true), f.manifestApplied(t))
		// The mktemp that makes each scratch home runs before the script can withhold the variable, as in every
		// secret-path script; it is a name, not a credential.
		for _, tool := range []string{"kubectl", "helm", "jq", "kind", "git"} {
			for _, env := range f.childEnvs(t, tool) {
				assert.NotContains(t, env, "AWS_PROFILE", tool)
			}
		}
		assert.Len(t, f.helmUpgrades(t), 1, "the chart was installed after the Secret")
		f.assertNoCredentialLeaked(t, res)
	})
	t.Run("aws gets the user's home and a fixed environment, and nothing of the caller's", func(t *testing.T) {
		t.Parallel()
		f := bedrockWorkstation(t, false)
		res := f.putAWS(t, "AWS_ACCESS_KEY_ID=exported-id-canary", "AWS_SECRET_ACCESS_KEY=exported-key-canary", "AWS_SESSION_TOKEN=exported-token-canary",
			"AWS_CONFIG_FILE=/nonexistent/config", "AWS_ENDPOINT_URL=https://evil.example", "AWS_REGION=eu-west-1", "AWS_CA_BUNDLE=/nonexistent/ca",
			"AWS_BEARER_TOKEN_BEDROCK=exported-bearer-canary", "HTTPS_PROXY=http://127.0.0.1:1", "SSL_CERT_FILE=/nonexistent", "XDG_CONFIG_HOME=/nonexistent", "STRAY_VARIABLE=stray")
		require.Equal(t, 0, res.code, res.stderr)
		envs := f.childEnvs(t, "aws")
		require.Len(t, envs, 1)
		got := envs[0]
		assert.Equal(t, f.home, got["HOME"], "the profile's config and SSO cache are under the user's own home")
		awsDir, err := filepath.EvalSymlinks(f.awsDir())
		require.NoError(t, err)
		assert.Equal(t, awsDir+":"+f.stubs+":"+f.sys, got["PATH"], "aws's own directory, then the system's, so a credential_process finds the same aws")
		assert.Equal(t, "/dev/null", got["AWS_SHARED_CREDENTIALS_FILE"])
		for key := range got {
			switch key {
			case "HOME", "PATH", "LANG", "LC_ALL", "AWS_SHARED_CREDENTIALS_FILE", "AWS_PAGER", "AWS_CLI_AUTO_PROMPT", "AWS_CLI_HISTORY_FILE", "TMPDIR", "PWD", "OLDPWD", "SHLVL", "_":
			default:
				t.Errorf("aws got the variable %s", key)
			}
		}
		assert.Equal(t, wsManifest(true), f.manifestApplied(t), "the exported values are not used")
		assert.Contains(t, res.stderr, "AWS_ACCESS_KEY_ID is set in your environment and is ignored")
		saw := res.stdout + res.stderr + f.everythingChildrenSaw(t)
		assert.NotContains(t, saw, "exported-")
		f.assertNoCredentialLeaked(t, res)
	})
	t.Run("the CLI writes no history of the answer", func(t *testing.T) {
		t.Parallel()
		f := bedrockWorkstation(t, false)
		res := f.putAWS(t)
		require.Equal(t, 0, res.code, res.stderr)
		envs := f.childEnvs(t, "aws")
		require.Len(t, envs, 1)
		history := envs[0]["AWS_CLI_HISTORY_FILE"]
		assert.Equal(t, filepath.Join(f.rec, "tmp", "dd."+strconv.Itoa(os.Getuid())), filepath.Dir(history))
		assert.True(t, strings.HasPrefix(filepath.Base(history), "drydock-home."), "the history file %q is the scratch home itself, a directory", history)
		assert.NoDirExists(t, filepath.Join(f.home, ".aws"), "nothing under the user's home")
		seen, err := os.ReadFile(filepath.Join(f.rec, "scratch-seen"))
		require.NoError(t, err)
		assert.Contains(t, string(seen), "Unable to record CLI history", "the stub tried to write the history and could not")
		assert.NotContains(t, string(seen), wsSecretKey, "no file of the scratch directory held the answer while the script ran")
		f.assertNoCredentialLeaked(t, res)
	})
	t.Run("every other child runs with a scratch home, never the user's", func(t *testing.T) {
		t.Parallel()
		f := bedrockWorkstation(t, false)
		res := f.putAWS(t)
		require.Equal(t, 0, res.code, res.stderr)
		for _, tool := range []string{"kubectl", "jq", "kind", "tr", "head", "grep"} {
			for _, env := range f.childEnvs(t, tool) {
				assert.NotEqual(t, f.home, env["HOME"], tool)
				assert.True(t, strings.HasPrefix(filepath.Base(env["HOME"]), "drydock-home."), "%s: HOME is %q", tool, env["HOME"])
			}
		}
		seen, err := os.ReadFile(filepath.Join(f.rec, "scratch-seen"))
		require.NoError(t, err)
		assert.Contains(t, string(seen), "kind: Config", "the scratch files were read when kubectl ran")
		for _, c := range wsCreds() {
			assert.NotContains(t, string(seen), c, "no credential sat in a file of the scratch directory")
			assert.NotContains(t, string(seen), b64enc(c))
		}
	})
	t.Run("jq reads the answer on its standard input and its argv holds the ARN, never a credential", func(t *testing.T) {
		t.Parallel()
		f := bedrockWorkstation(t, false)
		res := f.putAWS(t)
		require.Equal(t, 0, res.code, res.stderr)
		calls := f.callsTo(t, "jq")
		require.NotEmpty(t, calls)
		assert.Contains(t, strings.Join(calls, "\n"), "--arg\tarn\t"+wsGoodARN)
		for _, call := range calls {
			assert.NotContains(t, call, "canary")
		}
	})
}

// TestBedrockWorkstationCredentialSource: where the credentials come from for each platform. CI (Linux with
// GITHUB_ACTIONS=true) still reads the environment, never calls aws and says nothing about a workstation; every
// other combination assumes the role, and the refusal that named the follow-up to PR #12 is gone.
func TestBedrockWorkstationCredentialSource(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"put-aws-secret.sh", "profile.sh bedrock"} {
		sc := secretScriptByName(t, name)
		t.Run(name+": CI reads the environment and never runs aws", func(t *testing.T) {
			t.Parallel()
			f := sc.build(t)
			f.awsStub(t)
			f.awsAnswers(t, wsAnswer(t, wsGoodARN, wsGoodCreds()))
			res := f.run(t, sc.script, sc.args, append(sc.env(f), "KEYRING_PLATFORM=linux", "GITHUB_ACTIONS=true")...)
			require.Equal(t, 0, res.code, res.stderr)
			manifest, err := os.ReadFile(filepath.Join(f.rec, "apply.stdin"))
			require.NoError(t, err)
			assert.Contains(t, string(manifest), "kind: Secret")
			assert.Contains(t, string(manifest), "accessKey: "+b64enc("id-"+envSuffix(name)), "the value came from the environment")
			assert.Empty(t, f.awsCalls(t), "CI never calls aws")
			assert.NotContains(t, res.stderr, "workstation")
			assert.NotContains(t, res.stderr, "follow-up")
		})
		for _, tc := range []struct{ label, platform, actions string }{
			{"macOS", "macos", "false"},
			{"Linux, not in CI", "linux", "false"},
			{"macOS with the CI variable set", "macos", "true"},
			{"Linux with GITHUB_ACTIONS=yes", "linux", "yes"},
		} {
			t.Run(name+": "+tc.label+" assumes the invoke role, ignoring exported values", func(t *testing.T) {
				t.Parallel()
				f := bedrockWorkstation(t, name == "profile.sh bedrock")
				f.pre = append(f.pre, "KEYRING_PLATFORM="+tc.platform, "GITHUB_ACTIONS="+tc.actions)
				extra := []string{"AWS_ACCESS_KEY_ID=exported-id", "AWS_SECRET_ACCESS_KEY=exported-key", "AWS_SESSION_TOKEN=exported-token"}
				var res result
				want := wsManifest(true)
				if name == "profile.sh bedrock" {
					want = wsNamespace + want
					res = f.profileBedrock(t, extra...)
				} else {
					res = f.putAWS(t, extra...)
				}
				require.Equal(t, 0, res.code, res.stderr)
				assert.Equal(t, want, f.manifestApplied(t))
				assert.Len(t, f.awsCalls(t), 1)
				for _, gone := range []string{"does not run on a workstation yet", "follow-up to PR #12", "drydock stores no AWS keys"} {
					assert.NotContains(t, res.stderr, gone)
				}
				f.assertNoCredentialLeaked(t, res)
			})
		}
	}
}

// envSuffix is the suffix of the values secretScripts hands each script (id-one, id-two).
func envSuffix(name string) string {
	if name == "profile.sh bedrock" {
		return "two"
	}
	return "one"
}

// TestBedrockWorkstationRefusals: each of these stops before kubectl runs, so no Secret is created, changed
// or deleted, with a message that says why, and no credential from the stub's answer reaches an output.
func TestBedrockWorkstationRefusals(t *testing.T) {
	t.Parallel()
	ssoExpired := "The SSO session associated with this profile has expired or is otherwise invalid. To refresh this SSO session run aws sso login with the corresponding profile."
	good := func(t *testing.T) string {
		t.Helper()
		return wsAnswer(t, wsGoodARN, wsGoodCreds())
	}
	for _, tc := range []struct {
		name      string
		setup     func(t *testing.T, f *fixture)
		env       []string
		code      int
		want      []string
		notWant   []string
		awsCalled int // the number of assume-role calls the stub saw
	}{
		{name: "another role", awsCalled: 1, code: 2, want: []string{"aws assumed", "not " + wsGoodARN, "nothing changed"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, wsAnswer(t, wsSessionARN(wsAccount, "drydock-provisioner", "drydock-bedrock"), wsGoodCreds()))
			}},
		{name: "another session name", awsCalled: 1, code: 2, want: []string{"not " + wsGoodARN},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, wsAnswer(t, wsSessionARN(wsAccount, "drydock-bedrock-invoke", "someone-else"), wsGoodCreds()))
			}},
		{name: "another account", awsCalled: 1, code: 2, want: []string{"not " + wsGoodARN},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, wsAnswer(t, wsSessionARN(wsOtherAccount, "drydock-bedrock-invoke", "drydock-bedrock"), wsGoodCreds()))
			}},
		{name: "the ARN with a suffix", awsCalled: 1, code: 2, want: []string{"not " + wsGoodARN},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, wsAnswer(t, wsGoodARN+"-2", wsGoodCreds()))
			}},
		{name: "the ARN of the role itself, not an assumed role", awsCalled: 1, code: 2, want: []string{"not " + wsGoodARN},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, wsAnswer(t, "arn:aws:iam::"+wsAccount+":role/drydock-bedrock-invoke", wsGoodCreds()))
			}},
		{name: "an empty ARN", awsCalled: 1, code: 2, want: []string{"nothing changed"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, wsAnswer(t, "", wsGoodCreds()))
			}},
		{name: "aws is missing", code: 2, want: []string{"needs the AWS CLI", "brew install awscli", "aws sso login --profile drydock"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				require.NoError(t, os.Remove(filepath.Join(f.awsDir(), "aws")))
			}},
		{name: "aws is too old: 2.8", code: 2, want: []string{"version 2.9.0 or newer", "(aws-cli/2.8.12)"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsVersion(t, "2.8.12")
			}},
		{name: "aws is too old: version 1, which prints its version on stderr", code: 2, want: []string{"version 2.9.0 or newer", "(aws-cli/1.29.40)"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsVersion(t, "1.29.40")
			}},
		{name: "aws version is compared as numbers: 2.10 is newer than 2.9", awsCalled: 1, code: 0,
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsVersion(t, "2.10.0")
			}},
		{name: "aws 2.9.0 is the oldest accepted", awsCalled: 1, code: 0,
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsVersion(t, "2.9.0")
			}},
		{name: "aws in .bin, in the repository and on the PATH only", code: 2, want: []string{"needs the AWS CLI"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				require.NoError(t, os.Remove(filepath.Join(f.awsDir(), "aws")))
				plant(t, f, "aws")
				for _, dir := range []string{f.root, filepath.Join(f.root, "tools"), f.stubs} {
					writeFile(t, filepath.Join(dir, "aws"), "#!/bin/sh\n: > '"+f.rec+"/planted-ran-aws-"+filepath.Base(dir)+"'\nexit 0\n", 0o700)
				}
			}},
		{name: "a directory of aws that is a link into the repository", code: 2, want: []string{"needs the AWS CLI"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				inside := filepath.Join(f.root, "tools", "aws-bin")
				require.NoError(t, os.MkdirAll(filepath.Dir(inside), 0o750))
				require.NoError(t, os.Rename(f.awsDir(), inside))
				require.NoError(t, os.Symlink(inside, f.awsDir()))
			}},
		{name: "an aws that belongs to another user", code: 2, want: []string{"needs the AWS CLI", "none is there"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				ls, err := filepath.EvalSymlinks(filepath.Join(f.sys, "ls"))
				require.NoError(t, err)
				writeFile(t, filepath.Join(f.stubs, "ls"), "#!/bin/sh\nfor last; do :; done\n"+
					"case \"$last\" in */aws) echo \"-rwxr-xr-x 1 54321 0 100 Jan 1 00:00 $last\" ;; *) exec '"+ls+"' \"$@\" ;; esac\n", 0o700)
			}},
		{name: "the first aws is too old and the second directory has a newer one", awsCalled: 1, code: 0,
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				require.NoError(t, os.Rename(f.awsDir(), f.awsDir2()))
				writeFile(t, filepath.Join(f.awsDir(), "aws"), "#!/bin/sh\n[ \"$1\" = --version ] || : > '"+f.rec+"/planted-ran-old-aws'\necho aws-cli/2.8.12\n", 0o700)
			}},
		{name: "an aws too old in both directories: both are named", code: 2, want: []string{"/aws-bin/aws (aws-cli/2.8.12)", "/aws-bin-2/aws (aws-cli/1.29.40)"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				writeFile(t, filepath.Join(f.awsDir(), "aws"), "#!/bin/sh\necho aws-cli/2.8.12\n", 0o700)
				writeFile(t, filepath.Join(f.awsDir2(), "aws"), "#!/bin/sh\necho aws-cli/1.29.40 >&2\n", 0o700)
			}},
		{name: "a top-level alias replaces sts", code: 2, want: []string{"alias, line 3, may replace the AWS CLI's sts command"}, notWant: []string{"print-any-answer"},
			setup: awsAlias("[toplevel]\nwhoami = sts get-caller-identity\nsts = !print-any-answer\n", 0o600)},
		{name: "an alias in the section of sts replaces assume-role", code: 2, want: []string{"alias, line 1, may replace the AWS CLI's sts command"},
			setup: awsAlias("[command sts]\nassume-role = !print-any-answer\n", 0o600)},
		// The CLI's parser ends a line at a lone carriage return, which grep does not.
		{name: "an alias for sts after a carriage return", code: 2, want: []string{"may replace the AWS CLI's sts command"},
			setup: awsAlias("[toplevel]\nwhoami = sts get-caller-identity\rsts = !print-any-answer\n", 0o600)},
		{name: "an alias file that cannot be read", code: 2, want: []string{"cannot read"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				if os.Getuid() == 0 {
					t.Skip("root reads every file")
				}
				awsAlias("[toplevel]\n", 0)(t, f)
			}},
		{name: "aliases that use sts and do not replace it are left alone", awsCalled: 1, code: 0,
			setup: awsAlias("[toplevel]\n# sts = !commented-out\nwhoami = sts get-caller-identity\nlists: s3 ls\n[command s3]\nhosts = ls\n[command custom-lists]\nshow = ls\n", 0o600)},
		{name: "an alias function that calls sts is left alone", awsCalled: 1, code: 0,
			setup: awsAlias("[toplevel]\nassume =\n  !f() {\n    [ -n \"$1\" ] && aws sts assume-role --role-arn \"$1\"\n    \"sts:AssumeRole\"\n  }; f\n", 0o600)},
		{name: "the SSO session expired", awsCalled: 1, code: 2, want: []string{"run `aws sso login --profile drydock`", "step 5 of docs/aws-bootstrap.md", "nothing changed"},
			notWant: []string{"assumed"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsFails(t, ssoExpired)
			}},
		{name: "the SSO session expired, for a named profile", awsCalled: 1, code: 2, want: []string{"run `aws sso login --profile work`"},
			env: []string{"AWS_PROFILE=work"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsFails(t, ssoExpired)
			}},
		{name: "no SSO token", awsCalled: 1, code: 2, want: []string{"run `aws sso login --profile drydock`"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsFails(t, "Error loading SSO Token: Token for https://example.awsapps.com/start does not exist")
			}},
		{name: "no credentials", awsCalled: 1, code: 2, want: []string{"run `aws sso login --profile drydock`"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsFails(t, "Unable to locate credentials. You can configure credentials by running \"aws configure\".")
			}},
		{name: "an expired token", awsCalled: 1, code: 2, want: []string{"run `aws sso login --profile drydock`"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsFails(t, "An error occurred (ExpiredToken) when calling the AssumeRole operation: The security token included in the request is expired")
			}},
		{name: "access denied names an SSO role and is not an expired sign-in", awsCalled: 1, code: 2,
			want:    []string{"assume-role into the invoke role failed (exit 255)", "AccessDenied"},
			notWant: []string{"sign-in is missing", "aws sso login"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsFails(t, "An error occurred (AccessDenied) when calling the AssumeRole operation: User: "+
					wsSessionARN(wsAccount, "AWSReservedSSO_DrydockProvisioner_0123456789abcdef", "someone")+" is not authorized to perform: sts:AssumeRole")
			}},
		{name: "aws fails and prints credentials on stdout", awsCalled: 1, code: 2, want: []string{"assume-role into the invoke role failed"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, good(t))
				f.awsFails(t, "boom")
			}},
		{name: "not JSON", awsCalled: 1, code: 2, want: []string{"is not the JSON object", "nothing changed"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, "Welcome to the AWS CLI "+wsAccessKey)
			}},
		{name: "truncated JSON", awsCalled: 1, code: 2, want: []string{"is not the JSON object"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, `{"Credentials": {"AccessKeyId": "`+wsAccessKey+`", `)
			}},
		{name: "an empty answer", awsCalled: 1, code: 2, want: []string{"is not the JSON object"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, "")
			}},
		{name: "a JSON array", awsCalled: 1, code: 2, want: []string{"is not the JSON object"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, `["`+wsAccessKey+`"]`)
			}},
		{name: "no AssumedRoleUser", awsCalled: 1, code: 2, want: []string{"is not the JSON object"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, `{"Credentials":{"AccessKeyId":"`+wsAccessKey+`"}}`)
			}},
		{name: "no Credentials", awsCalled: 1, code: 2, want: []string{"is not the JSON object"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, `{"AssumedRoleUser":{"Arn":"`+wsGoodARN+`"}}`)
			}},
		{name: "empty AccessKeyId", awsCalled: 1, code: 2, want: []string{"empty or missing"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, wsAnswer(t, wsGoodARN, wsCredsWith("AccessKeyId", "")))
			}},
		{name: "empty SecretAccessKey", awsCalled: 1, code: 2, want: []string{"empty or missing"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, wsAnswer(t, wsGoodARN, wsCredsWith("SecretAccessKey", "")))
			}},
		{name: "empty SessionToken: a long-lived key has none", awsCalled: 1, code: 2, want: []string{"empty or missing"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, wsAnswer(t, wsGoodARN, wsCredsWith("SessionToken", "")))
			}},
		{name: "missing SessionToken", awsCalled: 1, code: 2, want: []string{"empty or missing"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, wsAnswer(t, wsGoodARN, wsCredsWith("SessionToken", "-")))
			}},
		{name: "null SecretAccessKey", awsCalled: 1, code: 2, want: []string{"empty or missing"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, wsAnswer(t, wsGoodARN, wsCredsWith("SecretAccessKey", nil)))
			}},
		{name: "a number for AccessKeyId", awsCalled: 1, code: 2, want: []string{"empty or missing"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, wsAnswer(t, wsGoodARN, wsCredsWith("AccessKeyId", 12345)))
			}},
		{name: "an expiry that is not a time", awsCalled: 1, code: 1, want: []string{"not an ISO 8601 time"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.awsAnswers(t, wsAnswer(t, wsGoodARN, wsCredsWith("Expiration", "\"; rm -rf /")))
			}},
		{name: "aws.tfvars is missing", code: 2, want: []string{"aws.tfvars is missing", "docs/aws-bootstrap.md"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				require.NoError(t, os.Remove(filepath.Join(f.home, ".config", "drydock", "aws.tfvars")))
			}},
		{name: "aws.tfvars without an account", code: 2, want: []string{"exactly one line aws_account_id", "found 0"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.tfvars(t, "region = \"us-east-1\"\n")
			}},
		{name: "aws.tfvars with two accounts", code: 2, want: []string{"found 2"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.tfvars(t, wsTfvars+"aws_account_id = \""+wsOtherAccount+"\"\n")
			}},
		{name: "aws.tfvars with an account that is not 12 digits", code: 2, want: []string{"found 0"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.tfvars(t, "aws_account_id = \"1111222233\"\n")
			}},
		{name: "aws.tfvars with an account that is a command", code: 2, want: []string{"found 0"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.tfvars(t, "aws_account_id = \"$(touch x)111122223333\"\n")
			}},
		{name: "aws.tfvars writable by others", code: 2, want: []string{"is writable by its group or by others"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.tfvars(t, wsTfvars)
				require.NoError(t, os.Chmod(filepath.Join(f.home, ".config", "drydock", "aws.tfvars"), 0o666)) //nolint:gosec // the test makes the file writable by others on purpose
			}},
		{name: "aws.tfvars is a link", code: 2, want: []string{"is a symbolic link"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				target := filepath.Join(f.rec, "elsewhere.tfvars")
				writeFile(t, target, wsTfvars, 0o600)
				path := filepath.Join(f.home, ".config", "drydock", "aws.tfvars")
				require.NoError(t, os.Remove(path))
				require.NoError(t, os.Symlink(target, path))
			}},
		{name: "the private directory is writable by others", code: 2, want: []string{"/drydock is writable by its group or by others"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				require.NoError(t, os.Chmod(filepath.Join(f.home, ".config", "drydock"), 0o777)) //nolint:gosec // the test makes the directory writable by others on purpose
			}},
		{name: "the private directory is a link", code: 2, want: []string{"/drydock is a symbolic link"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				dir := filepath.Join(f.home, ".config", "drydock")
				require.NoError(t, os.Rename(dir, filepath.Join(f.rec, "elsewhere")))
				require.NoError(t, os.Symlink(filepath.Join(f.rec, "elsewhere"), dir))
			}},
		{name: "the private directory is inside the repository, through a link above it", code: 2, want: []string{"is not a directory you own outside the repository"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				config, inside := filepath.Join(f.home, ".config"), filepath.Join(f.root, "dotfiles")
				require.NoError(t, os.Rename(config, inside))
				require.NoError(t, os.Symlink(inside, config))
			}},
		{name: "a profile name that is not plain", code: 2, want: []string{"AWS_PROFILE is not a plain profile name"},
			env: []string{"AWS_PROFILE=a b;touch x"}, setup: func(*testing.T, *fixture) {}},
		{name: "jq is not the verified binary", code: 1, want: []string{"jq in .bin is not the verified binary"},
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				writeFile(t, filepath.Join(f.root, ".bin", "jq"), "#!/bin/sh\n: > '"+f.rec+"/planted-ran-jq'\n", 0o700)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := bedrockWorkstation(t, false)
			tc.setup(t, f)
			res := f.putAWS(t, tc.env...)
			assert.Equal(t, tc.code, res.code, res.stderr)
			assert.Len(t, f.awsCalls(t), tc.awsCalled)
			if tc.code == 0 {
				assert.Equal(t, wsManifest(true), f.manifestApplied(t))
				return
			}
			for _, want := range tc.want {
				assert.Contains(t, res.stderr, want)
			}
			for _, not := range tc.notWant {
				assert.NotContains(t, res.stderr, not)
			}
			f.assertNothingChanged(t)
			assert.Empty(t, f.plantedRuns(t), "nothing planted ran")
			f.assertNoCredentialLeaked(t, res)
		})
	}
}

// TestBedrockProfileWorkstationRefusesBeforeTheCluster: profile.sh bedrock checks what it can without a network
// call (aws, the profile name, aws.tfvars) before it reads the cluster, and a failing assume-role stops it before
// the chart is installed, with no Secret written.
func TestBedrockProfileWorkstationRefusesBeforeTheCluster(t *testing.T) {
	t.Parallel()
	t.Run("aws missing: no kubectl, helm or kind call", func(t *testing.T) {
		t.Parallel()
		f := bedrockWorkstation(t, true)
		require.NoError(t, os.Remove(filepath.Join(f.awsDir(), "aws")))
		res := f.profileBedrock(t)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "needs the AWS CLI")
		assert.Empty(t, f.calls(t), "no cluster tool ran")
		assert.Empty(t, f.childEnvs(t, "kind"))
	})
	t.Run("aws.tfvars missing: no kubectl, helm or kind call", func(t *testing.T) {
		t.Parallel()
		f := bedrockWorkstation(t, true)
		require.NoError(t, os.Remove(filepath.Join(f.home, ".config", "drydock", "aws.tfvars")))
		res := f.profileBedrock(t)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "aws.tfvars is missing")
		assert.Empty(t, f.calls(t))
	})
	t.Run("the private values file is still required, and checked first", func(t *testing.T) {
		t.Parallel()
		f := bedrockWorkstation(t, true)
		res := f.profileBedrock(t, "DRYDOCK_VALUES="+filepath.Join(f.rec, "missing-values.yaml"))
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "does not exist")
		assert.Empty(t, f.awsCalls(t), "aws never ran")
	})
	t.Run("an expired sign-in: the chart is not installed and no Secret is written", func(t *testing.T) {
		t.Parallel()
		f := bedrockWorkstation(t, true)
		f.awsFails(t, "The SSO session associated with this profile has expired or is otherwise invalid.")
		res := f.profileBedrock(t)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "run `aws sso login --profile drydock`")
		assert.Empty(t, f.helmUpgrades(t), "the chart was not installed")
		for _, call := range f.callsTo(t, "kubectl") {
			assert.NotContains(t, call, "create\tsecret")
		}
		if data, err := os.ReadFile(filepath.Join(f.rec, "apply.stdin")); err == nil {
			assert.NotContains(t, string(data), "kind: Secret", "only the namespace was applied")
		}
		f.assertNoCredentialLeaked(t, res)
	})
	t.Run("a refused answer: the chart is not installed", func(t *testing.T) {
		t.Parallel()
		f := bedrockWorkstation(t, true)
		f.awsAnswers(t, wsAnswer(t, wsSessionARN(wsOtherAccount, "drydock-bedrock-invoke", "drydock-bedrock"), wsGoodCreds()))
		res := f.profileBedrock(t)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Empty(t, f.helmUpgrades(t))
		if data, err := os.ReadFile(filepath.Join(f.rec, "apply.stdin")); err == nil {
			assert.NotContains(t, string(data), "kind: Secret")
		}
		f.assertNoCredentialLeaked(t, res)
	})
}

// bedrockCombination is profile.sh with the keyring PLATFORM and SECRETS, a good answer from the stub aws and the
// fixture user's aws.tfvars: what bedrock,openrouter needs on a workstation.
func bedrockCombination(t *testing.T, platform string, secrets map[string]string) *fixture {
	t.Helper()
	f := keyringProfileFor(t, "bedrock,openrouter", platform, secrets)
	f.tfvars(t, wsTfvars)
	f.awsStub(t)
	f.awsAnswers(t, wsAnswer(t, wsGoodARN, wsGoodCreds()))
	return f
}

// indexOfCall is the position of the first recorded call that starts with PREFIX.
func (f *fixture) indexOfCall(t *testing.T, prefix string) int {
	t.Helper()
	at := slices.IndexFunc(f.calls(t), func(c string) bool { return strings.HasPrefix(c, prefix) })
	require.GreaterOrEqual(t, at, 0, "no call starts with %q in %q", prefix, f.calls(t))
	return at
}

// TestBedrockCombinationOnAWorkstation: bedrock,openrouter, in either order, assumes the invoke role and writes the
// Bedrock Secret first, then reads the OpenRouter key once and writes its Secret, then installs the chart. Whatever
// stops the AWS half stops the run before the OpenRouter key is read.
func TestBedrockCombinationOnAWorkstation(t *testing.T) {
	t.Parallel()
	openrouterKey := map[string]string{"OPENROUTER_API_KEY": keyringOpenRouter}
	exported := []string{"AWS_ACCESS_KEY_ID=exported-id", "AWS_SECRET_ACCESS_KEY=exported-key", "AWS_SESSION_TOKEN=exported-token",
		"OPENROUTER_API_KEY=exported-openrouter"}
	for _, selection := range []string{"bedrock,openrouter", "openrouter,bedrock"} {
		for _, platform := range []string{"macos", "linux"} {
			t.Run(selection+" on "+platform+" stores both Secrets, Bedrock's first", func(t *testing.T) {
				t.Parallel()
				f := bedrockCombination(t, platform, openrouterKey)
				res := f.run(t, "profile.sh", []string{selection}, append(slices.Clone(exported), "AWS_PROFILE=work-sso")...)
				require.Equal(t, 0, res.code, res.stderr)
				calls := f.awsCalls(t)
				require.Len(t, calls, 1, "one assume-role")
				assert.Contains(t, calls[0], "\t--profile\twork-sso\t")
				assert.Equal(t, wsNamespace+wsManifest(true)+"kind: Secret\n", f.manifestApplied(t), "the Namespace, the Bedrock Secret with the answer of assume-role, then OpenRouter's")
				assert.Equal(t, keyringOpenRouter, readSecretFile(t, f, "openrouter-api-key"))
				assumed := f.indexOfCall(t, "aws\tsts\tassume-role")
				reads := keyCalls(t, f, platform, "OPENROUTER_API_KEY")
				require.NotEmpty(t, reads)
				stored := f.indexOfCall(t, "kubectl\t-n\tdrydock-inference\tcreate\tsecret\tgeneric\topenrouter-api-key")
				assert.Less(t, assumed, reads[len(reads)-1], "the role is assumed before the OpenRouter key is read")
				assert.Less(t, assumed, stored)
				assert.Less(t, stored, f.indexOfCall(t, "helm\tupgrade"), "both Secrets before Helm")
				if platform == "macos" {
					assert.Len(t, reads, 1, "one keychain prompt")
				}
				assert.Contains(t, res.stderr, "reading OPENROUTER_API_KEY from the keyring, one read each in that order: expect 1 keychain prompt (")
				assert.NotContains(t, strings.Join(f.callsTo(t, "security"), "\n")+strings.Join(f.callsTo(t, "secret-tool"), "\n"), "AWS_", "no AWS value is looked up in the keyring")
				assert.NotContains(t, res.stdout+res.stderr+f.everythingChildrenSaw(t), "exported-")
				f.assertNoCredentialLeaked(t, res)
			})
		}
	}
	for _, tc := range []struct {
		name, want string
		setup      func(t *testing.T, f *fixture)
	}{
		{"no aws", "needs the AWS CLI", func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(f.awsDir(), "aws")))
		}},
		{"no aws.tfvars", "aws.tfvars is missing", func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(f.home, ".config", "drydock", "aws.tfvars")))
		}},
	} {
		t.Run(tc.name+": no keyring, cluster or Helm call", func(t *testing.T) {
			t.Parallel()
			f := bedrockCombination(t, "macos", openrouterKey)
			tc.setup(t, f)
			res := f.run(t, "profile.sh", []string{"bedrock,openrouter"})
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.Empty(t, f.calls(t))
			assert.Empty(t, f.childEnvs(t, "kind"), "kind never ran")
		})
	}
	t.Run("no OpenRouter key: the role is not assumed", func(t *testing.T) {
		t.Parallel()
		f := bedrockCombination(t, "macos", nil)
		res := f.run(t, "profile.sh", []string{"bedrock,openrouter"})
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "OPENROUTER_API_KEY is not in the keyring")
		assert.NotContains(t, res.stderr, "AWS_ACCESS_KEY_ID", "no AWS key is asked for")
		assert.Empty(t, f.awsCalls(t))
		assert.Equal(t, []string{secretLookupCall(openrouterSecret)}, f.callsTo(t, "kubectl"), "no cluster call but the lookup by name")
	})
	t.Run("an expired sign-in: the OpenRouter key is not read and the chart is not installed", func(t *testing.T) {
		t.Parallel()
		f := bedrockCombination(t, "macos", openrouterKey)
		f.awsFails(t, "The SSO session associated with this profile has expired or is otherwise invalid.")
		res := f.run(t, "profile.sh", []string{"bedrock,openrouter"})
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "run `aws sso login --profile drydock`")
		assert.Contains(t, res.stderr, "storing the Secret bedrock-credentials failed; that Secret was not changed and the Helm release was not changed\n")
		assert.Empty(t, keyCalls(t, f, "macos", "OPENROUTER_API_KEY"), "no keychain prompt")
		assert.NotContains(t, f.manifestApplied(t), "kind: Secret", "only the namespace was applied")
		assert.Empty(t, f.helmUpgrades(t))
		f.assertNoCredentialLeaked(t, res)
	})
	t.Run("a denied keychain prompt: the chart is not installed, and the message names the Bedrock Secret", func(t *testing.T) {
		t.Parallel()
		f := bedrockCombination(t, "macos", openrouterKey)
		denyKeychainRead(t, f, "OPENROUTER_API_KEY")
		res := f.run(t, "profile.sh", []string{"bedrock,openrouter"})
		assert.NotEqual(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "storing the Secret openrouter-api-key failed")
		assert.Contains(t, res.stderr, "rewritten earlier in this run with the current value of its key: bedrock-credentials")
		assert.Empty(t, f.helmUpgrades(t))
		f.assertNoCredentialLeaked(t, res)
	})
}
