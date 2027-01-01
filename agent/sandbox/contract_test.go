package sandbox_test

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/gittest"
)

func TestMain(m *testing.M) {
	removeGitConfig := func() {}
	var err error
	if os.Getenv("EVENER_SEATBELT_LIVE") != "1" {
		// The opt-in live Seatbelt tests run git against the developer's real
		// global config. IsolateProcess replaces GIT_CONFIG_GLOBAL with a fixture
		// holding only the quiescent settings, which would let those tests pass
		// without proving the sandbox can read the real config. Ordinary runs
		// stay isolated.
		removeGitConfig, err = gittest.IsolateProcess()
		if err != nil {
			fmt.Fprintf(os.Stderr, "sandbox TestMain: %v\n", err)
			os.Exit(2)
		}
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

// TestContractMatrix runs the golden floor-matrix table against the real
// resolver. This is the exact suite M2/M3/M6 re-run against their backends, so a
// green here is the cross-backend contract for M1.
func TestContractMatrix(t *testing.T) {
	t.Parallel()
	sandboxtest.AssertResolve(t, sandbox.Resolve)
}

func TestReRootContract(t *testing.T) {
	t.Parallel()
	sandboxtest.AssertReRoot(t, sandboxtest.ReRootCases())
}

// recordingT is a sandboxtest.TestingT that records Errorf/Fatalf calls instead of
// failing, so a test can assert that AssertResolve REJECTS a bad resolver. It
// borrows a real *testing.T for TempDir/Helper and delegates Skipf (git-missing
// skips the whole test).
type recordingT struct {
	*testing.T
	errors int
}

func (r *recordingT) Errorf(string, ...any) { r.errors++ }
func (r *recordingT) Fatalf(string, ...any) { r.errors++ }

// TestAssertResolveRejectsOverBroadGrants proves the strengthened oracle: a
// resolver that grants an over-broad ancestor ("/" as a write root, or as a
// restricted file-tool read root) must FAIL AssertResolve. Exact-root checks let
// such grants slip through; ancestor-aware checks catch them.
func TestAssertResolveRejectsOverBroadGrants(t *testing.T) {
	t.Parallel()
	overBroad := func(p sandbox.SandboxPolicy, h sandbox.HostFacts, cwd string) (sandbox.ResolvedPolicy, error) {
		rp, err := sandbox.Resolve(p, h, cwd)
		if err != nil {
			return rp, err
		}
		if rp.Enforced() {
			// "/" is an ancestor of every worktree yet equals no worktree, so an
			// exact-match oracle would never flag it.
			rp.FileTool.WriteRoots = append(rp.FileTool.WriteRoots, "/")
			rp.FileTool.ReadRoots = append(rp.FileTool.ReadRoots, "/")
			rp.Spawned.WriteRoots = append(rp.Spawned.WriteRoots, "/")
		}
		return rp, nil
	}
	rec := &recordingT{T: t}
	sandboxtest.AssertResolve(rec, overBroad)
	if rec.errors == 0 {
		t.Fatal("AssertResolve accepted an over-broad-granting resolver; the oracle must reject over-broad ancestor grants")
	}

	// Sanity: the real resolver still passes the strengthened oracle.
	if rec2 := (&recordingT{T: t}); func() int { sandboxtest.AssertResolve(rec2, sandbox.Resolve); return rec2.errors }() != 0 {
		t.Fatalf("real Resolve failed the strengthened oracle with %d errors", rec2.errors)
	}
}

// TestSeatbeltContractParity re-runs M1's exported contract suite through a
// resolver-equivalent that also generates the SBPL for every resolving darwin
// cell, holding the seatbelt backend to the same contract as bwrap. Beyond
// AssertResolve's own invariants it asserts, for every enforced seatbelt cell,
// that the generator never panics; no GRANTED root is itself a masked path; every
// masked path (except the intentional /dev/fd exemption) is emitted as an
// authoritative MASKED_ read+write deny; and every protected git surface is
// emitted as a PROTECTED_ write deny. Because the denials are trailing and
// unconditional (no per-root gating), a masked path is denied regardless of which
// allow — including the static platform-defaults — might otherwise re-grant it.
// (No-path-interpolation is proven separately by FuzzSeatbeltPolicyNoInterpolation.)
func TestSeatbeltContractParity(t *testing.T) {
	t.Parallel()
	sandboxtest.AssertResolve(t, func(p sandbox.SandboxPolicy, h sandbox.HostFacts, cwd string) (sandbox.ResolvedPolicy, error) {
		rp, err := sandbox.Resolve(p, h, cwd)
		if err != nil || rp.Backend != sandbox.BackendSeatbelt {
			return rp, err
		}
		_, params := sandbox.SeatbeltPolicy(rp, sandbox.SessionDirs{Scratch: "/evener-session-scratch", Tmp: "/evener-session-tmp"}, nil)

		grantedRoots := map[string]bool{}
		maskedDenied := map[string]bool{}
		protectedDenied := map[string]bool{}
		for _, pr := range params {
			switch {
			case strings.HasPrefix(pr.Key, "MASKED_"):
				maskedDenied[pr.Path] = true
			case strings.HasPrefix(pr.Key, "PROTECTED_"):
				protectedDenied[pr.Path] = true
			case strings.HasPrefix(pr.Key, "WRITABLE_ROOT_"), strings.HasPrefix(pr.Key, "READABLE_ROOT_"):
				grantedRoots[pr.Path] = true
			}
		}
		// No granted root is itself a masked path.
		for _, m := range rp.MaskedPaths {
			if grantedRoots[m] {
				t.Errorf("case %v/net=%v: masked path %q is a granted root", rp.Mode, rp.Network, m)
			}
		}
		// Every masked path is authoritatively denied (except the /dev/fd exemption).
		for _, m := range rp.MaskedPaths {
			if m == "/dev/fd" {
				continue
			}
			if !maskedDenied[m] {
				t.Errorf("case %v/net=%v: masked path %q is not authoritatively denied", rp.Mode, rp.Network, m)
			}
		}
		// Every protected git surface is authoritatively write-denied. These
		// fixtures never produce worktree-shaped surfaces — every enforced case
		// materializes a main checkout with no linked worktrees — so the scoped
		// WORKTREE_CONFIG_ coverage is pinned by
		// TestSeatbeltWorktreeConfigDenyScales against the real generator.
		for _, pp := range rp.Git.ProtectedPaths {
			if !protectedDenied[pp] {
				t.Errorf("case %v/net=%v: protected surface %q is not write-denied", rp.Mode, rp.Network, pp)
			}
		}
		return rp, err
	})
}
