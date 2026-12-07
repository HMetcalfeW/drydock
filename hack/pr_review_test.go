package hack_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPRReviewWrapper(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
	}{
		{name: "passes the bearer only to the client"},
		{name: "propagates helper failure", code: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fixture{root: t.TempDir(), stubs: t.TempDir(), rec: t.TempDir(), sys: systemBin(t)}
			for _, script := range []string{"lib.sh", "pr-review.sh"} {
				copyFile(t, filepath.Join(repoRoot(t), "hack", script), filepath.Join(f.root, "hack", script), 0o700)
			}
			f.write(t, "install/versions.env", "# This wrapper does not use version variables.\n")
			writeFile(t, filepath.Join(f.rec, "rec.sh"), recorderLib, 0o600)
			f.write(t, "inherited.sh", "printf '%s\n' 'tracing fixture' >&2\n")
			f.stub(t, "go", `[ "$1" = -C ] && [ "$2" = "$ROOT" ] && [ "$3" = build ] &&
  [ "$4" = -o ] && [ "$6" = ./cmd/pr-review ] || exit 99
[ -z "${DRYDOCK_GATEWAY_TOKEN+x}${KUBECONFIG+x}${DRYDOCK_REVIEW_KUBECONFIG+x}" ] || exit 98
cp "$REC/client" "$5"
printf '%s\n' "$5" > "$REC/executable"`)
			writeFile(t, filepath.Join(f.rec, "client"), `#!/bin/sh
[ "$DRYDOCK_GATEWAY_URL" = "https://gateway.example.invalid" ] || exit 97
[ "$DRYDOCK_GATEWAY_TOKEN" = "synthetic.gateway.fixture" ] || exit 96
[ -z "${KUBECONFIG+x}${DRYDOCK_REVIEW_KUBECONFIG+x}" ] || exit 95
printf '%s\n' "$PWD" "$@" > "$REC/client-args"
exit "$FIXTURE_CODE"
`, 0o700)
			receipt := "review receipt.json"
			env := []string{
				"KUBECONFIG=/ambient/config", "DRYDOCK_REVIEW_KUBECONFIG=/legacy/config",
				"DRYDOCK_GATEWAY_URL=https://gateway.example.invalid", "DRYDOCK_GATEWAY_TOKEN=synthetic.gateway.fixture",
				"BASH_ENV=" + filepath.Join(f.root, "inherited.sh"), "SHELLOPTS=xtrace", "FIXTURE_CODE=" + strconv.Itoa(tc.code),
			}
			r := f.run(t, "pr-review.sh", []string{"get", "--receipt", receipt}, env...)
			assert.Equal(t, tc.code, r.code, r.stderr)
			assert.Empty(t, r.stderr)
			assert.Empty(t, r.stdout)
			args, err := os.ReadFile(filepath.Join(f.rec, "client-args"))
			require.NoError(t, err)
			cwd, err := os.Getwd()
			require.NoError(t, err)
			pwd, err := filepath.EvalSymlinks(cwd)
			require.NoError(t, err)
			assert.Equal(t, []string{pwd, "get", "--receipt", receipt}, strings.Split(strings.TrimSpace(string(args)), "\n"))
			executable, err := os.ReadFile(filepath.Join(f.rec, "executable"))
			require.NoError(t, err)
			assert.NoDirExists(t, filepath.Dir(strings.TrimSpace(string(executable))))
		})
	}
}
