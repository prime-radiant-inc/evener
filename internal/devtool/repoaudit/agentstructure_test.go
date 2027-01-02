package repoaudit

import (
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/testfs"
)

func TestAgentStructureRuleReportContract(t *testing.T) {
	t.Parallel()
	rule := agentStructureRule{
		name:    "sampleMetric",
		what:    "items",
		ceiling: 5,
		advice:  "shrink it",
	}

	var atOut strings.Builder
	atStatus := runChecks([]check{{"agent-structure-ratchets", func(a *audit) { rule.report(a, 5) }}}, &atOut)
	if atStatus != 0 {
		t.Fatalf("at ceiling status = %d, want 0; output:\n%s", atStatus, atOut.String())
	}
	if strings.Contains(atOut.String(), "FAIL ") || strings.Contains(atOut.String(), "NOTE ") {
		t.Fatalf("at ceiling emitted unexpected findings or notes:\n%s", atOut.String())
	}

	var aboveOut strings.Builder
	aboveStatus := runChecks([]check{{"agent-structure-ratchets", func(a *audit) { rule.report(a, 6) }}}, &aboveOut)
	if aboveStatus != 1 {
		t.Fatalf("above ceiling status = %d, want 1; output:\n%s", aboveStatus, aboveOut.String())
	}
	if !strings.Contains(aboveOut.String(), "FAIL agent-structure-ratchets: sampleMetric") {
		t.Fatalf("above ceiling output missing FAIL line naming metric:\n%s", aboveOut.String())
	}

	var belowOut strings.Builder
	belowStatus := runChecks([]check{{"agent-structure-ratchets", func(a *audit) { rule.report(a, 4) }}}, &belowOut)
	if belowStatus != 0 {
		t.Fatalf("below ceiling status = %d, want 0; output:\n%s", belowStatus, belowOut.String())
	}
	if !strings.Contains(belowOut.String(), "NOTE agent-structure-ratchets: sampleMetric") {
		t.Fatalf("below ceiling output missing NOTE line naming metric:\n%s", belowOut.String())
	}
	if strings.Contains(belowOut.String(), "FAIL ") {
		t.Fatalf("below ceiling unexpectedly failed:\n%s", belowOut.String())
	}
}

func syntheticAgentFixture() map[string]string {
	var bigPkg strings.Builder
	bigPkg.WriteString("package big\n\n")
	for range 205 {
		bigPkg.WriteString("// padding\n")
	}
	bigPkg.WriteString("func F() {}\n")

	return map[string]string{
		".gitignore": "ignored/\n",
		"cmd/app/main.go": `package main
func main() {}
`,
		"agent/session.go": `package agent

import (
	"sync"

	"primeradiant.com/evener/agent/internal/big"
	"primeradiant.com/evener/agent/internal/tinyone"
	"primeradiant.com/evener/agent/internal/tinytwo"
)

type Session struct {
	sync.Mutex
	id      string
	a, b    int
	pending bool
}

func (s *Session) Start() {
	tinyone.F()
	tinytwo.F()
	big.F()
}
func (s Session) ID() string     { return s.id }
func (s (*Session)) Done() bool  { return !s.pending }
func plainHelper()               {}
`,
		"agent/session_testhooks.go": `package agent

type testConfig struct {
	hookA  func()
	hookB  func() error
	flagOK bool
}

type other struct{}

func (*other) Method() {}
`,
		"agent/cov_helper.go": `package agent
func helper() {}
`,
		"agent/session_test.go": `package agent
import "testing"
func (*Session) testOnlyMethod() {}
func TestSession(t *testing.T) {}
`,
		"agent/cov_alpha_test.go": `package agent
`,
		"agent/beta_cov_test.go": `package agent
`,
		"agent/gamma_covtest_test.go": `package agent
`,
		"agent/delta_covtest2_test.go": `package agent
`,
		"agent/epsilon_covfuzz_test.go": `package agent
`,
		"agent/discover_test.go": `package agent
`,
		"agent/recovery_test.go": `package agent
`,
		"agent/testdata/cov_fixture_test.go": `package fixture
`,
		"ignored/agent/cov_ignored_test.go": `package agent
`,
		"agent/internal/tinyone/tinyone.go": `package tinyone
func F() {}
`,
		"agent/internal/tinyone/tinyone_test.go": `package tinyone_test
import "primeradiant.com/evener/agent/internal/tinyone"
var _ = tinyone.F
`,
		"agent/internal/tinytwo/tinytwo.go": `package tinytwo
func F() {}
`,
		"agent/internal/other/other.go": `package other
func F() {}
`,
		"agent/internal/other/other_test.go": `package other
import "primeradiant.com/evener/agent/internal/tinytwo"
var _ = tinytwo.F
`,
		"agent/internal/peeronly/peeronly.go": `package peeronly
import "primeradiant.com/evener/agent/internal/other"
func F() { other.F() }
`,
		"agent/internal/big/big.go": bigPkg.String(),
		"agent/internal/big/sub_covtest_test.go": `package big
`,
	}
}

func writeAgentFixture(t *testing.T, extraUntracked map[string]string) string {
	t.Helper()
	root := writeTestTree(t, syntheticAgentFixture())
	gittest.Run(t, root, "add", "-A")
	for rel, content := range extraUntracked {
		testfs.WriteFile(t, filepath.Join(root, filepath.FromSlash(rel)), content)
	}
	return root
}

func TestCountAgentStructureSyntheticFixture(t *testing.T) {
	t.Parallel()
	root := writeAgentFixture(t, nil)
	got, err := countAgentStructure(root)
	if err != nil {
		t.Fatal(err)
	}
	want := agentStructureCounts{
		// Direct agent/*.go (11) + agent/internal/*/*.go (8), excluding testdata, ignored, cmd.
		totalAgentGoFiles:            19,
		rootAgentGoFiles:             11,
		sessionStructFields:          5, // Mutex + id + a + b + pending
		sessionMethodCount:           3, // Start (*Session), ID (Session), Done ((*Session))
		testConfigHooks:              3, // hookA + hookB + flagOK
		coverageLabeledAgentTests:    6, // 5 in agent/ + 1 in agent/internal/big/
		tinySingleCallerInternalPkgs: 1, // tinyone only (tinytwo has other_test.go importer; big >= 200L; other only imported by peeronly)
	}
	if got != want {
		t.Fatalf("countAgentStructure() = %+v, want %+v", got, want)
	}
}

func TestCountAgentStructureIgnoresUntrackedImporters(t *testing.T) {
	t.Parallel()
	root := writeAgentFixture(t, map[string]string{
		"agent/internal/other/untracked_tmp_test.go": `package other
import "primeradiant.com/evener/agent/internal/tinyone"
var _ = tinyone.F
`,
	})
	got, err := countAgentStructure(root)
	if err != nil {
		t.Fatal(err)
	}
	if got.tinySingleCallerInternalPkgs != 1 {
		t.Fatalf("tinySingleCallerInternalPkgs = %d, want 1 (untracked test importer must not disqualify tinyone)", got.tinySingleCallerInternalPkgs)
	}
	// Make sure git config/env isolation didn't hide the file from RepoFiles.
	if got.totalAgentGoFiles != 20 {
		t.Fatalf("totalAgentGoFiles = %d, want 20 (worktree inventory includes untracked non-ignored file)", got.totalAgentGoFiles)
	}
}

func TestAgentStructureRatchetsEndToEnd(t *testing.T) {
	var registered check
	found := false
	for _, c := range checks {
		if c.name == "agent-structure-ratchets" {
			registered = c
			found = true
			break
		}
	}
	if !found {
		t.Fatal("agent-structure-ratchets is not registered in checks")
	}

	root := writeAgentFixture(t, nil)
	t.Chdir(root)

	saved := make([]int, len(agentStructureRules))
	for i := range agentStructureRules {
		saved[i] = agentStructureRules[i].ceiling
	}
	t.Cleanup(func() {
		for i := range agentStructureRules {
			agentStructureRules[i].ceiling = saved[i]
		}
	})

	exact := []int{19, 11, 5, 3, 3, 6, 1}
	setCeilings := func(vals []int) {
		for i, v := range vals {
			agentStructureRules[i].ceiling = v
		}
	}

	// Exact ceilings: pass with no notes and no findings.
	setCeilings(exact)
	var out strings.Builder
	if status := runChecks([]check{registered}, &out); status != 0 {
		t.Fatalf("at exact ceilings status = %d, want 0:\n%s", status, out.String())
	}
	if strings.Contains(out.String(), "NOTE ") || strings.Contains(out.String(), "FAIL ") {
		t.Fatalf("at exact ceilings unexpected output:\n%s", out.String())
	}

	// One ceiling lowered below found: hard fail naming that metric.
	lowered := append([]int(nil), exact...)
	lowered[2] = 4 // sessionStructFields
	setCeilings(lowered)
	out.Reset()
	if status := runChecks([]check{registered}, &out); status != 1 {
		t.Fatalf("above ceiling status = %d, want 1:\n%s", status, out.String())
	}
	if !strings.Contains(out.String(), "FAIL agent-structure-ratchets: sessionStructFields") {
		t.Fatalf("above ceiling output missing expected FAIL:\n%s", out.String())
	}

	// One ceiling raised above found: passes with NOTE naming that metric.
	raised := append([]int(nil), exact...)
	raised[6] = 2 // tinySingleCallerInternalPkgs
	setCeilings(raised)
	out.Reset()
	if status := runChecks([]check{registered}, &out); status != 0 {
		t.Fatalf("below ceiling status = %d, want 0:\n%s", status, out.String())
	}
	if !strings.Contains(out.String(), "NOTE agent-structure-ratchets: tinySingleCallerInternalPkgs") {
		t.Fatalf("below ceiling output missing expected NOTE:\n%s", out.String())
	}
	if strings.Contains(out.String(), "FAIL ") {
		t.Fatalf("below ceiling unexpectedly failed:\n%s", out.String())
	}
}

func TestCountAgentStructureMissingRequiredFiles(t *testing.T) {
	t.Parallel()
	rootNoSession := writeTestTree(t, map[string]string{
		"agent/session_testhooks.go": "package agent\ntype testConfig struct{}\n",
	})
	if _, err := countAgentStructure(rootNoSession); err == nil {
		t.Fatal("expected error when agent/session.go is missing")
	}
	rootNoHooks := writeTestTree(t, map[string]string{
		"agent/session.go": "package agent\ntype Session struct{}\n",
	})
	if _, err := countAgentStructure(rootNoHooks); err == nil {
		t.Fatal("expected error when agent/session_testhooks.go is missing")
	}
}

func TestCheckAgentHostInterfacesGuardrails(t *testing.T) {
	t.Parallel()

	t.Run("passing cases including BridgeHost above 10 and test files ignored", func(t *testing.T) {
		t.Parallel()
		root := writeTestTree(t, map[string]string{
			"agent/internal/good/runtime.go": `package good
type Host interface {
	M1(); M2(); M3(); M4(); M5()
	M6(); M7(); M8(); M9(); M10()
}
type SessionHost interface {
	S1(); S2(); S3()
}
type BridgeHost interface {
	B1(); B2(); B3(); B4(); B5(); B6()
	B7(); B8(); B9(); B10(); B11(); B12()
}
type AgentHost interface {
	A1(); A2(); A3(); A4(); A5(); A6()
	A7(); A8(); A9(); A10(); A11()
}
type NotAnInterfaceHost struct{}
`,
			"agent/internal/good/runtime_test.go": `package good
type Host interface {
	Lock()
	Unlock()
	SaveLocked()
}
`,
			"agent/internal/good/testdata/skip.go": `package skip
type Host interface {
	Lock()
}
`,
			"agent/other.go": `package agent
type Host interface {
	Lock()
}
`,
		})
		var out strings.Builder
		status := runChecks([]check{{"agent-structure-ratchets", func(a *audit) {
			checkAgentHostInterfaces(a, root)
		}}}, &out)
		if status != 0 {
			t.Fatalf("expected pass (status 0), got %d:\n%s", status, out.String())
		}
	})

	t.Run("forbids Lock, Unlock, LockMetaSave, UnlockMetaSave, and *Locked on all *Host interfaces", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			iface  string
			method string
		}{
			{"Host", "Lock"},
			{"Host", "Unlock"},
			{"SessionHost", "LockMetaSave"},
			{"AgentHost", "UnlockMetaSave"},
			{"BridgeHost", "MutateLocked"},
		} {
			root := writeTestTree(t, map[string]string{
				"agent/internal/bad/runtime.go": "package bad\ntype " + tc.iface + " interface { " + tc.method + "() }\n",
			})
			var out strings.Builder
			status := runChecks([]check{{"agent-structure-ratchets", func(a *audit) {
				checkAgentHostInterfaces(a, root)
			}}}, &out)
			if status != 1 {
				t.Fatalf("%s.%s: expected failure (status 1), got %d:\n%s", tc.iface, tc.method, status, out.String())
			}
			if !strings.Contains(out.String(), tc.method) {
				t.Fatalf("%s.%s: output missing forbidden method name:\n%s", tc.iface, tc.method, out.String())
			}
		}
	})

	t.Run("caps Host and SessionHost at 10 methods", func(t *testing.T) {
		t.Parallel()
		for _, iface := range []string{"Host", "SessionHost"} {
			root := writeTestTree(t, map[string]string{
				"agent/internal/wide/runtime.go": "package wide\ntype " + iface + " interface {\n" +
					"\tM1(); M2(); M3(); M4(); M5()\n" +
					"\tM6(); M7(); M8(); M9(); M10(); M11()\n" +
					"}\n",
			})
			var out strings.Builder
			status := runChecks([]check{{"agent-structure-ratchets", func(a *audit) {
				checkAgentHostInterfaces(a, root)
			}}}, &out)
			if status != 1 {
				t.Fatalf("%s with 11 methods: expected failure (status 1), got %d:\n%s", iface, status, out.String())
			}
			if !strings.Contains(out.String(), iface) || !strings.Contains(out.String(), "11") {
				t.Fatalf("%s with 11 methods: output missing iface or count:\n%s", iface, out.String())
			}
		}
	})
}
