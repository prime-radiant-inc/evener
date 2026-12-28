package sandbox_test

import (
	"testing"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
)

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
