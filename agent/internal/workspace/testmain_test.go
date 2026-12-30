package workspace

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

func TestMain(m *testing.M) {
	// Local execution inherits the process environment, including any
	// repository selection exported by the hook that launched the tests.
	env := os.Environ()
	filtered := identifier.FilteredGitEnvironment(env)
	for _, entry := range env {
		if !slices.Contains(filtered, entry) {
			key, _, _ := strings.Cut(entry, "=")
			if err := os.Unsetenv(key); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
		}
	}
	removeGitConfig, err := gittest.IsolateProcess()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	code := sandboxtest.Run(m, "evener-workspace-test-")
	removeGitConfig()
	os.Exit(code)
}
