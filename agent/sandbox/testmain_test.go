package sandbox_test

import (
	"fmt"
	"os"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/gittest"
)

func TestMain(m *testing.M) {
	removeGitConfig, err := gittest.IsolateProcess()
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandbox TestMain: %v\n", err)
		os.Exit(2)
	}
	// A self-exec helper running inside a sandbox cannot see the parent's temp
	// root's host-temp base; redirecting there would mint a root under the
	// sandbox's session temp and change the nested session base the helper
	// observes. A helper inherits the parent's redirect through RootVar, so only
	// the outermost test binary redirects. The prefix avoids the legacy session
	// scratch prefix so redirected paths stay non-session-scoped.
	var redirect *sandboxtest.HostTemp
	if os.Getenv(sandboxtest.RootVar) == "" {
		redirect, err = sandboxtest.RedirectHostTemp("evener-sbtest-")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			removeGitConfig()
			os.Exit(1)
		}
	}
	sandbox.PrepareSandboxTestMain()
	code := m.Run()
	if err := sandbox.CleanupSandboxTestMain(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	if redirect != nil {
		if err := redirect.Discard(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}
	removeGitConfig()
	os.Exit(code)
}
