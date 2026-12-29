package hack_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lib.sh's use_aws, refuse_aws_alias and aws_signin_lapsed serve the bedrock profile and the EKS sign-in of
// hack/existing-admin.sh. These tests run them against a stub aws in the fixture's AWS_DIRS and an alias file in
// the fixture user's home.

// eksPurpose is what hack/existing-admin.sh sets before it calls use_aws.
const eksPurpose = `AWS_PURPOSE="the EKS sign-in"; AWS_GUIDE=docs/eks.md; `

// signInAgain is the advice both sign-in paths give once aws_signin_lapsed matched.
func signInAgain(profile string) string {
	return "sign in again (aws sso login or aws login, with --profile " + profile + ")"
}

func TestAWSPurpose(t *testing.T) {
	t.Parallel()

	useAWS := func(t *testing.T, f *fixture, before string) result {
		t.Helper()
		return f.bash(t, `SCRATCH_HOME="$2"; `+before+`use_aws; printf '%s' "$AWS"`, t.TempDir())
	}
	resolved := func(t *testing.T, path string) string {
		t.Helper()
		out, err := filepath.EvalSymlinks(path)
		require.NoError(t, err)
		return out
	}

	t.Run("messages", func(t *testing.T) {
		t.Parallel()
		const (
			tooOld = " needs the AWS CLI version 2.9.0 or newer, and no aws in {dirs} is that new: {aws} (aws-cli/2.8.9); upgrade it (brew upgrade awscli)"
			none   = " needs the AWS CLI (version 2.9.0 or newer) in {dirs}, and none is there; install it (brew install awscli), then sign in: aws sso login --profile drydock"
		)
		for _, tc := range []struct {
			name, before, version, want string
		}{
			{name: "neither variable set, an old aws", version: "2.8.9", want: "the bedrock profile" + tooOld},
			{name: "neither variable set, no aws", want: "the bedrock profile" + none},
			{name: "the EKS sign-in, an old aws", before: eksPurpose, version: "2.8.9", want: "the EKS sign-in" + tooOld + "; see docs/eks.md"},
			{name: "the EKS sign-in, no aws", before: eksPurpose, want: "the EKS sign-in" + none + "; see docs/eks.md"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				aws := ""
				if tc.version != "" {
					f.awsStub(t)
					f.awsVersion(t, tc.version)
					aws = filepath.Join(resolved(t, f.awsDir()), "aws")
				}
				res := useAWS(t, f, tc.before)
				require.Equal(t, 2, res.code, res.stderr)
				want := strings.NewReplacer("{dirs}", f.awsDir()+":"+f.awsDir2(), "{aws}", aws).Replace(tc.want)
				assert.Equal(t, "bash: error: "+want+"\n", res.stderr)
				assert.Empty(t, res.stdout)
			})
		}
	})

	t.Run("a planted aws is not chosen", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name      string
			systemAWS bool
			code      int
		}{
			{name: "the one of AWS_DIRS is chosen", systemAWS: true, code: 0},
			{name: "with only planted ones it is refused", code: 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				if tc.systemAWS {
					f.awsStub(t)
				}
				plant(t, f, "aws")
				writeFile(t, filepath.Join(f.stubs, "aws"), "#!/bin/sh\n: > '"+f.rec+"/planted-ran-path-aws'\necho aws-cli/2.99.0\n", 0o700)
				res := useAWS(t, f, eksPurpose)
				require.Equal(t, tc.code, res.code, res.stderr)
				assert.Empty(t, f.plantedRuns(t))
				if tc.code == 0 {
					assert.Equal(t, filepath.Join(resolved(t, f.awsDir()), "aws"), res.stdout)
					return
				}
				assert.Contains(t, res.stderr, "the EKS sign-in needs the AWS CLI")
			})
		}
	})

	// The EKS side of these is in TestExistingAdminEKS.
	t.Run("the bedrock path with aws login", func(t *testing.T) {
		t.Parallel()
		lapsed := "your AWS sign-in is missing or has expired: " + signInAgain("drydock")
		for _, tc := range []struct {
			name, stderr, want string
		}{
			{
				name:   "an expired session is a lapsed sign-in",
				stderr: "aws: [ERROR]: Your session has expired. Please reauthenticate using 'aws login'.",
				want:   lapsed,
			},
			{
				name:   "a session ended by a password change is a lapsed sign-in",
				stderr: "aws: [ERROR]: Unable to refresh login credentials because of a change in your password. Please reauthenticate with your new password using 'aws login'.",
				want:   lapsed,
			},
			{
				name:   "a login with no cached token is a lapsed sign-in",
				stderr: "aws: [ERROR]: Error loading login session token: Unable to load a existing login session for session example, Please reauthenticate with 'aws login'.",
				want:   lapsed,
			},
			{
				name:   "a refused permission is not",
				stderr: "aws: [ERROR]: Unable to create or refresh login credentials due to insufficient permissions. You may be missing permission for the 'signin:CreateOAuth2Token' action.",
				want:   "aws sts assume-role into the invoke role failed (exit 255); nothing changed",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := bedrockWorkstation(t, false)
				f.awsFails(t, tc.stderr)
				res := f.putAWS(t)
				require.Equal(t, 2, res.code, res.stderr)
				assert.Contains(t, res.stderr, tc.want)
				assert.Equal(t, tc.want == lapsed, strings.Contains(res.stderr, "sign-in is missing"), res.stderr)
				assert.Len(t, f.awsCalls(t), 1)
				assert.Empty(t, f.callsTo(t, "kubectl"), "no Secret is written")
			})
		}
	})

	t.Run("aliases", func(t *testing.T) {
		t.Parallel()
		replaces := func(command, line string) string {
			return "{file}, line " + line + ", may replace the AWS CLI's " + command + " command, which drydock needs as it is; remove or rename that alias"
		}
		const (
			eks = "refuse_aws_alias eks"
			sts = "refuse_sts_alias"
		)
		for _, tc := range []struct {
			name, call, content string
			noFile, unreadable  bool
			want                string // empty: not refused
		}{
			{name: "no alias file", call: eks, noFile: true},
			{name: "a top-level alias replaces eks", call: eks, content: "[toplevel]\neks = !print-any-token\n", want: replaces("eks", "2")},
			{name: "the key in another case", call: eks, content: "[toplevel]\nEKS: !print-any-token\n", want: replaces("eks", "2")},
			{name: "an alias in the section of eks", call: eks, content: "[command eks]\nget-token = !print-any-token\n", want: replaces("eks", "1")},
			{name: "an alias for eks after a carriage return", call: eks, content: "[toplevel]\nwho = sts get-caller-identity\reks = !print-any-token\n", want: replaces("eks", "2")},
			{name: "a file that cannot be read", call: eks, content: "[toplevel]\n", unreadable: true, want: "cannot read {file}, which may redefine the AWS CLI's eks command"},
			{name: "one that replaces only sts", call: eks, content: "[toplevel]\nsts = !print-any-answer\n[command sts]\nassume-role = !print-any-answer\n"},
			{name: "aliases that use eks and do not replace it", call: eks, content: "[toplevel]\n# eks = !commented-out\nks = eks list-clusters\n[command s3]\nhosts = ls\n"},
			{name: "refuse_sts_alias says what it said", call: sts, content: "[toplevel]\nsts = !print-any-answer\n", want: replaces("sts", "2")},
			{name: "refuse_sts_alias leaves eks alone", call: sts, content: "[toplevel]\neks = !print-any-token\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				if tc.unreadable && os.Geteuid() == 0 {
					t.Skip("root reads every file")
				}
				f := newFixture(t)
				if !tc.noFile {
					mode := os.FileMode(0o600)
					if tc.unreadable {
						mode = 0
					}
					awsAlias(tc.content, mode)(t, f)
				}
				res := f.bash(t, `REAL_HOME="$(passwd_home)"; `+tc.call)
				if tc.want == "" {
					require.Equal(t, 0, res.code, res.stderr)
					assert.Empty(t, res.stderr)
					return
				}
				require.Equal(t, 2, res.code, res.stderr)
				want := strings.ReplaceAll(tc.want, "{file}", filepath.Join(f.home, ".aws", "cli", "alias"))
				assert.Equal(t, "bash: error: "+want+"\n", res.stderr)
			})
		}
	})
}
