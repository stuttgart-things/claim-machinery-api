// Package rendertest holds test helpers for code that renders through KCL.
package rendertest

import (
	"os/exec"
	"testing"
)

// RequireKCL skips a test that renders from an OCI source when the kcl CLI
// is not on PATH: render.RenderKCLFromOCI runs it (and fetches the module from the
// registry). CI runs the tests with kcl installed (.dagger Test, #164).
func RequireKCL(t testing.TB) {
	t.Helper()
	if _, err := exec.LookPath("kcl"); err != nil {
		t.Skip("needs the kcl CLI on PATH (OCI render) and network access to the registry")
	}
}
