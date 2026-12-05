//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"testing"
)

// TestMain starts one kubectl proxy for the whole run, so tests reach the gateway and the mock
// through the API server without a port-forward per request.
func TestMain(m *testing.M) {
	stop, err := startProxy()
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e setup failed (is the stack up? run make up):", err)
		os.Exit(1)
	}
	code := m.Run()
	stop()
	os.Exit(code)
}
