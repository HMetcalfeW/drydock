package hack_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// announcedGateway is the line task.sh and pr-review.sh print when DRYDOCK_GATEWAY_URL names the gateway,
// without the script's name before it and the address after it.
const announcedGateway = "DRYDOCK_GATEWAY_URL is set: the token and the request go to "

// runToMint runs script with its stderr in a file that the kubectl stub copies when it is asked for a token.
// It returns the result and that copy: what the caller had been told before any token was issued, or ""
// when none was asked for.
func (f *fixture) runToMint(t *testing.T, script string, args []string, extra ...string) (result, string) {
	t.Helper()
	f.trusted(t, "kubectl", `case " $* " in
  *" create token "*) cp "$REC/script.stderr" "$REC/stderr.at-mint" ;;
esac
`+gatewayKubectlStub)
	stderr, err := os.Create(filepath.Join(f.rec, "script.stderr"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = stderr.Close() })

	cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", script), args...) //nolint:gosec // fixture script
	cmd.Env = f.env(extra...)
	f.writeTestEnv(t, cmd.Env)
	var stdout bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, stderr
	res := result{}
	if err := runRetrying(t, cmd); err != nil {
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit, "running %s", script)
		res.code = exit.ExitCode()
	}
	res.stdout = stdout.String()

	said, err := os.ReadFile(stderr.Name())
	require.NoError(t, err)
	res.stderr = string(said)
	atMint, err := os.ReadFile(filepath.Join(f.rec, "stderr.at-mint"))
	if !errors.Is(err, os.ErrNotExist) {
		require.NoError(t, err)
	}
	return res, string(atMint)
}

// announcingClients are the two clients that send a task or files to the gateway.
var announcingClients = []struct {
	script  string
	args    []string
	fixture func(t *testing.T) *fixture
	env     func(extra ...string) []string
}{
	{script: "task.sh", args: []string{"hello"}, fixture: taskFixture, env: taskEnv},
	{script: "pr-review.sh", args: []string{"get"}, env: prReviewEnv,
		fixture: func(t *testing.T) *fixture {
			t.Helper()
			return prReviewFixture(t, 0)
		}},
}

func TestGatewayClientsSayWhereTheyConnect(t *testing.T) {
	t.Parallel()
	for _, client := range announcingClients {
		for _, tc := range []struct {
			name, origin, want string
		}{
			{"a bare origin", "https://gateway.example.test:8443", "https://gateway.example.test:8443"},
			{"the normalised form, not the variable as written", "HTTPS://Gateway.Example.TEST:0443/", "https://gateway.example.test"},
			{"an IPv6 address", "https://[2001:DB8::1]:8443", "https://[2001:db8::1]:8443"},
		} {
			t.Run(client.script+" "+tc.name, func(t *testing.T) {
				t.Parallel()
				f := client.fixture(t)
				res, atMint := f.runToMint(t, client.script, client.args, client.env("DRYDOCK_GATEWAY_URL="+tc.origin)...)
				require.Equal(t, 0, res.code, res.stderr)
				line := client.script + ": " + announcedGateway + tc.want + "\n"
				assert.Contains(t, atMint, line, "said before the token is issued")
				assert.Equal(t, 1, strings.Count(res.stderr, announcedGateway), "said once: %s", res.stderr)
				assert.NotContains(t, res.stdout, announcedGateway, "on stderr only")
				assert.NotContains(t, res.stderr, fixtureGatewayToken)
			})
		}
	}
}

func TestTaskShSaysNothingAboutTheLocalGateway(t *testing.T) {
	t.Parallel()
	f := taskFixture(t)
	res, atMint := f.runToMint(t, "task.sh", []string{"hello"}, taskEnv("DRYDOCK_GATEWAY_URL=")...)
	require.Equal(t, 0, res.code, res.stderr)
	require.NotEmpty(t, atMint+res.stderr)
	assert.NotContains(t, res.stderr, announcedGateway)
	assert.NotContains(t, res.stderr, "localhost")
}

// TestGatewayClientsDoNotEchoARefusedAddress: a refused DRYDOCK_GATEWAY_URL may hold a password or terminal
// control sequences; neither the announcement nor the refusal prints any of it.
func TestGatewayClientsDoNotEchoARefusedAddress(t *testing.T) {
	t.Parallel()
	for _, client := range announcingClients {
		for _, tc := range []struct{ name, origin string }{
			{"plaintext", "http://leaked.example.test"},
			{"credentials in the URL", "https://leaked:leaked@gateway.example.test"},
			{"control characters", "https://leaked.example.test\x1b]0;leaked\x07"},
			{"a second line", "https://gateway.example.test\nleaked"},
			{"a path", "https://gateway.example.test/leaked"},
		} {
			t.Run(client.script+" "+tc.name, func(t *testing.T) {
				t.Parallel()
				f := client.fixture(t)
				res, atMint := f.runToMint(t, client.script, client.args, client.env("DRYDOCK_GATEWAY_URL="+tc.origin)...)
				assert.Equal(t, 1, res.code, res.stderr)
				assert.Contains(t, res.stderr, "must be a bare HTTPS origin")
				assert.NotContains(t, res.stderr, announcedGateway)
				assert.NotContains(t, res.stderr, "leaked")
				assert.NotContains(t, res.stderr, "\x1b")
				assert.Empty(t, atMint)
				assert.Empty(t, f.callsTo(t, "kubectl"), "no token is issued")
				assert.Empty(t, f.callsTo(t, "curl"), "nothing is sent")
				assert.NoFileExists(t, filepath.Join(f.rec, "client-args"), "the review client never runs")
			})
		}
	}
}
