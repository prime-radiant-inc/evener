package agent

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/gittest"
)

// TestHarnessContextSitesDeriveFromPredicate is the site half of issue #4538's
// completeness guard: each of the four production lists the issue named must
// call TurnKind.HarnessContext, so a new context kind cannot silently miss one
// of these sites. The schema half lives in
// agent/schema/turn_identity_test.go and fails when a new TurnKind is declared
// without a harness-context decision.
func TestHarnessContextSitesDeriveFromPredicate(t *testing.T) {
	t.Parallel()
	harnessKinds := harnessContextKindNames(t)
	sites := []struct {
		file       string
		function   string
		allowedRef string
	}{
		{"session_init.go", "conversationSignals", ""},
		{"internal/transcriptview/outline.go", "outlineRoleLabel", ""},
		{"internal/model/replay/expand.go", "Expand", "TurnNotesContext"},
		{"internal/model/continuation_anchor.go", "responsesContinuationDeltaIneligibleReason", ""},
	}
	for _, site := range sites {
		file, err := parser.ParseFile(token.NewFileSet(), site.file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", site.file, err)
		}
		fn := findFuncDecl(file, site.function)
		if fn == nil {
			t.Errorf("%s: %s not found; update this guard with the function's new name or location", site.file, site.function)
			continue
		}
		if got := harnessContextCallCount(fn.Body); got != 1 {
			t.Errorf("%s: %s calls HarnessContext %d times, want 1; the site must derive its harness-context kinds from the schema predicate", site.file, site.function, got)
		}
		for _, ref := range harnessContextKindRefs(fn.Body, harnessKinds) {
			if ref != site.allowedRef {
				t.Errorf("%s: %s still names schema.%s directly; harness-context kinds belong in TurnKind.HarnessContext", site.file, site.function, ref)
			}
		}
		for _, ref := range harnessContextCaseRefs(fn.Body, harnessKinds) {
			t.Errorf("%s: %s names schema.%s in a case clause; harness-context kinds belong in TurnKind.HarnessContext", site.file, site.function, ref)
		}
	}
}

func findFuncDecl(file *ast.File, name string) *ast.FuncDecl {
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == name {
			return fn
		}
	}
	return nil
}

func harnessContextCallCount(body *ast.BlockStmt) (count int) {
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if ok && sel.Sel.Name == "HarnessContext" {
			count++
		}
		return true
	})
	return count
}

// harnessContextKindNames reads the kinds named in HarnessContext's own switch,
// so the site guard tracks a new harness-context kind without a third
// hand-maintained list.
func harnessContextKindNames(t *testing.T) map[string]bool {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "schema/turn.go", nil, 0)
	if err != nil {
		t.Fatalf("parse schema/turn.go: %v", err)
	}
	fn := findFuncDecl(file, "HarnessContext")
	if fn == nil {
		t.Fatal("schema.TurnKind.HarnessContext not found; update the site guard with its new name")
	}
	names := map[string]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		clause, ok := n.(*ast.CaseClause)
		if !ok {
			return true
		}
		for _, expr := range clause.List {
			if ident, ok := expr.(*ast.Ident); ok {
				names[ident.Name] = true
			}
		}
		return true
	})
	if len(names) == 0 {
		t.Fatal("HarnessContext names no kinds in its switch; update the site guard")
	}
	return names
}

// harnessContextKindRefs lists the schema.TurnKind constants from the
// harness-context set that a function body names directly. A site that still
// carries a literal list names them; a site that derives from the predicate
// does not (replay.Expand keeps one deliberate TurnNotesContext self-echo
// check outside a case clause).
func harnessContextKindRefs(body *ast.BlockStmt, harnessKinds map[string]bool) []string {
	var refs []string
	ast.Inspect(body, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok || pkg.Name != "schema" {
			return true
		}
		if harnessKinds[sel.Sel.Name] {
			refs = append(refs, sel.Sel.Name)
		}
		return true
	})
	return refs
}

// harnessContextCaseRefs lists harness-context kinds named in a case clause.
// The allowed direct reference (replay.Expand's notes self-echo check) belongs
// in an if condition, so a re-added literal case cannot hide behind it.
func harnessContextCaseRefs(body *ast.BlockStmt, harnessKinds map[string]bool) []string {
	var refs []string
	ast.Inspect(body, func(n ast.Node) bool {
		clause, ok := n.(*ast.CaseClause)
		if !ok {
			return true
		}
		for _, expr := range clause.List {
			ast.Inspect(expr, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, ok := sel.X.(*ast.Ident)
				if ok && pkg.Name == "schema" && harnessKinds[sel.Sel.Name] {
					refs = append(refs, sel.Sel.Name)
				}
				return true
			})
		}
		return true
	})
	return refs
}

// lockFieldClass is the rule class a lock field carries in the agent module.
type lockFieldClass string

const (
	// lockOrder marks a lock that takes part in a rule about which lock comes
	// first.
	lockOrder lockFieldClass = "order"
	// lockExclusion marks a lock with a rule that something must never happen
	// while it is held, or that it must never be taken while another is held.
	lockExclusion lockFieldClass = "exclusion"
	// lockMode marks a lock with a rule about read mode or a single instance.
	lockMode lockFieldClass = "mode"
	// lockUnclassified marks a lock field whose rule class is not recorded yet.
	lockUnclassified lockFieldClass = "unclassified"
)

const (
	// classifiedLockCountPin is the exact number of lock fields whose rule
	// class is recorded.
	classifiedLockCountPin = 36
	// unclassifiedLockCountPin is the exact number of lock fields still waiting
	// for a rule class. The count may go down in a change that lowers this pin;
	// it never goes up.
	unclassifiedLockCountPin = 68
)

const (
	agentPackagePath     = "primeradiant.com/evener/agent"
	locktracePackagePath = agentPackagePath + "/internal/locktrace"
)

// lockFieldInventory records every production lock field in the agent module
// and its rule class where the production code and its guard tests state one.
//
// The Session struct's lock order is stated beside the struct
// (agent/session.go), in status.go, and in
// docs/internals/architecture.md. The subagent manager and child lock orders
// are documented in agent/subagent_manager.go. Leaf exclusions,
// never-nested rules, read-mode rules, and one-instance guards come from the
// field comments and their guard tests.
//
// A lock taken while another lock is held is not classed as ordered until
// the lock-order monitor enforces the rule for that acquisition order; the
// monitor classifies the locks each of its rules names. The inventory lists
// every lock field and does not enumerate every nested acquisition.
//
// The count of unclassified locks never grows: a new lock must be classified,
// and an entry leaves the unclassified class when its lock is classified or
// removed.
var lockFieldInventory = map[lockFieldKey]lockFieldClass{
	// Order rules.
	{agentPackagePath, "Session", "mu"}:                                     lockOrder, // under session serializers, jm.watchNotifyMu and sub.mu; before readFilesMu, executionAnnouncements.mu and subagentManager.mu
	{agentPackagePath, "Session", "responseSideEffectsMu"}:                  lockOrder, // before mu, attentionMu, delegateDeliveryMu, notesRuntime.mu, metaSaveMu, executionAnnouncements.mu, controller.mu, jm.mu and subagentManager.mu
	{agentPackagePath, "Session", "delegateDeliveryMu"}:                     lockOrder, // delegateDeliveryMu > mu, attentionMu and controller.mu
	{agentPackagePath, "Session", "metaSaveMu"}:                             lockOrder, // under responseSideEffectsMu, notesRuntime.mu and modelSwitchPublishMu; before mu
	{agentPackagePath + "/internal/goal", "Runtime", "mu"}:                  lockOrder, // goalRuntime.mu > mu and jm.mu
	{agentPackagePath + "/internal/notes", "Runtime", "mu"}:                 lockOrder, // notesRuntime.mu > mu, attentionMu, metaSaveMu, executionAnnouncements.mu and jm.mu
	{agentPackagePath + "/internal/admission", "Runtime", "queueEventsMu"}:  lockOrder, // queueEventsMu > queuePersistMu and mu
	{agentPackagePath + "/internal/admission", "Runtime", "queuePersistMu"}: lockOrder, // queuePersistMu then briefly mu; never the reverse
	{agentPackagePath, "Session", "modelSwitchPublishMu"}:                   lockOrder, // before mu, attentionMu, executionAnnouncements.mu, metaSaveMu and jm.mu; never under mu
	{agentPackagePath, "jobManager", "mu"}:                                  lockOrder, // watchNotifyMu > jm.mu; controller.mu > jm.mu; never under sub.mu
	{agentPackagePath, "jobManager", "watchNotifyMu"}:                       lockOrder, // watchNotifyMu > jm.mu and > the receiving session's pendingJobNotifsMu (forwarded watches)
	{agentPackagePath, "delegateTreeController", "mu"}:                      lockOrder, // subagentManager.mu > controller.mu > jm.mu
	{agentPackagePath, "Session", "pendingJobNotifsMu"}:                     lockOrder, // jm.watchNotifyMu > pendingJobNotifsMu for forwarded watches; never under sub.mu
	{agentPackagePath, "Session", "readFilesMu"}:                            lockOrder, // fold takes this leaf for writing under attentionMu and mu
	{agentPackagePath, "Session", "attentionMu"}:                            lockOrder, // before s.mu, controller.mu and jm.mu; descendant before root on retry; non-blocking readers use TryLock
	{agentPackagePath, "subagentManager", "mu"}:                             lockOrder, // under responseSideEffectsMu and s.mu on close; before controller.mu on reconstruction
	{agentPackagePath, "subagent", "mu"}:                                    lockOrder, // sub.mu > s.mu on notification drive; retirement releases the manager mutex before taking sub.mu

	{agentPackagePath + "/internal/conversation", "ExecutionAnnouncements", "mu"}: lockOrder, // leaf under mu for sampling; under attentionMu, modelSwitchPublishMu, notesRuntime.mu and responseSideEffectsMu for publication

	// Exclusion rules.
	{agentPackagePath + "/internal/mcp", "Runtime", "exclusionsMu"}: lockExclusion, // nothing takes s.mu while held
	{agentPackagePath + "/internal/mcp", "Runtime", "probesMu"}:     lockExclusion, // no other lock, I/O, emit, or channel wait under it
	{agentPackagePath, "Session", "laneEvidenceMu"}:                 lockExclusion, // leaf: nothing is taken under it
	{agentPackagePath, "Session", "childCommittedSendMu"}:           lockExclusion, // leaf: nothing is taken under it
	{agentPackagePath, "Session", "uploadsInitMu"}:                  lockExclusion, // no staging while the sweep holds it
	{agentPackagePath, "Session", "externalSessionStartMu"}:         lockExclusion, // taken outside any worker lock
	{agentPackagePath + "/internal/memoryview", "Runtime", "mu"}:    lockExclusion, // no host I/O under it; shared through the pre-read window
	{agentPackagePath, "Session", "turnNameRetryMu"}:                lockExclusion, // never held across notify, which takes s.mu
	{agentPackagePath, "Session", "releaseRetryMu"}:                 lockExclusion, // never held across notify, which takes s.mu

	{agentPackagePath + "/internal/codemode", "Runtime", "escMu"}:           lockExclusion, // leaf exclusion: at most one pending escalation card per cell
	{agentPackagePath + "/internal/codemode", "Runtime", "mu"}:              lockExclusion, // leaf lock: never calls back into host
	{agentPackagePath + "/internal/supervision/children", "Drain", "Mutex"}: lockExclusion, // leaf: nothing is taken under it

	// Mode rules.
	{agentPackagePath, "eventStream", "mu"}:                   lockMode, // emit holds the read lock; Close takes the write lock
	{agentPackagePath, "closeDeadline", "budgetMu"}:           lockMode, // hot path reads; the first emitter upgrades to write
	{agentPackagePath, "Session", "clientMutationsInitMu"}:    lockMode, // one-time store initialization instance
	{agentPackagePath, "Session", "outputReductionMu"}:        lockMode, // guards outputReductionWarned alone
	{agentPackagePath, "Session", "delegateAttentionWarnMu"}:  lockMode, // guards delegateAttentionWarned alone
	{agentPackagePath + "/transcript", "archiveReader", "mu"}: lockMode, // ReadAt and Close share one decoder and frame cache per reader

	// Unclassified locks, grouped by package path and owner type.
	// primeradiant.com/evener/agent
	{agentPackagePath + "/internal/admission", "HeadlessStore", "mu"}:    lockUnclassified,
	{agentPackagePath + "/internal/retirement", "Controller", "mu"}:      lockUnclassified,
	{"primeradiant.com/evener/agent", "delegateQuietWatchHost", "mu"}:    lockUnclassified,
	{"primeradiant.com/evener/agent", "diskWait", "mu"}:                  lockUnclassified,
	{"primeradiant.com/evener/agent", "driveTurn", "mu"}:                 lockUnclassified,
	{"primeradiant.com/evener/agent", "inlineDelegateState", "mu"}:       lockUnclassified,
	{"primeradiant.com/evener/agent", "jobManager", "watchActivityMu"}:   lockUnclassified,
	{"primeradiant.com/evener/agent", "jobManager", "watchPersistMu"}:    lockUnclassified,
	{"primeradiant.com/evener/agent", "owedBootstrapRestore", "mu"}:      lockUnclassified,
	{"primeradiant.com/evener/agent", "sessionActivityIndexes", "Mutex"}: lockUnclassified,
	{"primeradiant.com/evener/agent", "sessionCodeAgentHost", "mu"}:      lockUnclassified,
	// primeradiant.com/evener/agent/acpdelegate
	{"primeradiant.com/evener/agent/acpdelegate", "Controller", "closeMu"}: lockUnclassified,
	{"primeradiant.com/evener/agent/acpdelegate", "Controller", "mu"}:      lockUnclassified,
	// primeradiant.com/evener/agent/execenv
	{"primeradiant.com/evener/agent/execenv", "ConfinedFileRoot", "mu"}:                 lockUnclassified,
	{"primeradiant.com/evener/agent/execenv", "LocalExecutionEnvironment", "envMu"}:     lockUnclassified,
	{"primeradiant.com/evener/agent/execenv", "LocalExecutionEnvironment", "sbMu"}:      lockUnclassified,
	{"primeradiant.com/evener/agent/execenv", "LocalExecutionEnvironment", "scratchMu"}: lockUnclassified,
	{"primeradiant.com/evener/agent/execenv", "gitRootCache", "mu"}:                     lockUnclassified,
	{"primeradiant.com/evener/agent/execenv", "ignoreMatcherCache", "mu"}:               lockUnclassified,
	{"primeradiant.com/evener/agent/execenv", "sandboxFS", "mu"}:                        lockUnclassified,
	// primeradiant.com/evener/agent/internal/agenttest
	{"primeradiant.com/evener/agent/internal/agenttest", "FakeAdapter", "mu"}:          lockUnclassified,
	{"primeradiant.com/evener/agent/internal/agenttest", "FakeClock", "mu"}:            lockUnclassified,
	{"primeradiant.com/evener/agent/internal/agenttest", "ModelTrackingAdapter", "mu"}: lockUnclassified,
	{"primeradiant.com/evener/agent/internal/agenttest", "Script", "mu"}:               lockUnclassified,
	{"primeradiant.com/evener/agent/internal/agenttest", "ScriptedAdapter", "mu"}:      lockUnclassified,
	// primeradiant.com/evener/agent/internal/artifactstore
	{"primeradiant.com/evener/agent/internal/artifactstore", "Store", "mu"}: lockUnclassified,
	// primeradiant.com/evener/agent/internal/codemode
	{"primeradiant.com/evener/agent/internal/codemode", "NestedCallScheduler", "mu"}:         lockUnclassified,
	{"primeradiant.com/evener/agent/internal/codemode", "NestedToolRequest", "EscalationMu"}: lockUnclassified,
	{"primeradiant.com/evener/agent/internal/codemode", "WorkerLease", "mu"}:                 lockUnclassified,
	{"primeradiant.com/evener/agent/internal/codemode", "WorkerPool", "mu"}:                  lockUnclassified,
	{"primeradiant.com/evener/agent/internal/codemode", "WorkspaceStore", "mu"}:              lockUnclassified,
	{"primeradiant.com/evener/agent/internal/codemode", "pauseableTimer", "mu"}:              lockUnclassified,
	{"primeradiant.com/evener/agent/internal/codemode", "cellRun", "hookStopReasonMu"}:       lockUnclassified,
	{"primeradiant.com/evener/agent/internal/codemode", "cellRun", "stateMu"}:                lockUnclassified,
	{"primeradiant.com/evener/agent/internal/codemode", "workerEntry", "writeMu"}:            lockUnclassified,
	// primeradiant.com/evener/agent/internal/contextmgr
	{"primeradiant.com/evener/agent/internal/contextmgr", "Manager", "mu"}: lockUnclassified,
	// primeradiant.com/evener/agent/internal/delegatestore
	{"primeradiant.com/evener/agent/internal/delegatestore", "Store", "mu"}: lockUnclassified,
	// primeradiant.com/evener/agent/internal/delivery
	{"primeradiant.com/evener/agent/internal/delivery", "DelegateAttentionCauses", "mu"}: lockUnclassified,
	// primeradiant.com/evener/agent/internal/foldcache
	{"primeradiant.com/evener/agent/internal/foldcache", "Cache", "mu"}: lockUnclassified,
	// primeradiant.com/evener/agent/internal/goal
	{"primeradiant.com/evener/agent/internal/goal", "Store", "mu"}: lockUnclassified,
	// primeradiant.com/evener/agent/internal/jobstore
	{"primeradiant.com/evener/agent/internal/jobstore", "LiveFold", "mu"}:      lockUnclassified,
	{"primeradiant.com/evener/agent/internal/jobstore", "OutputStore", "mu"}:   lockUnclassified,
	{"primeradiant.com/evener/agent/internal/jobstore", "Store", "mu"}:         lockUnclassified,
	{"primeradiant.com/evener/agent/internal/jobstore", "journalWriter", "mu"}: lockUnclassified,
	// primeradiant.com/evener/agent/internal/mcp
	{"primeradiant.com/evener/agent/internal/mcp", "authRefusalObserver", "mu"}: lockUnclassified,
	{"primeradiant.com/evener/agent/internal/mcp", "conn", "mu"}:                lockUnclassified,
	{"primeradiant.com/evener/agent/internal/mcp", "reconnectFlight", "mu"}:     lockUnclassified,
	// primeradiant.com/evener/agent/internal/mutationstore
	{"primeradiant.com/evener/agent/internal/mutationstore", "Store", "mu"}:      lockUnclassified,
	{"primeradiant.com/evener/agent/internal/mutationstore", "Store", "stateMu"}: lockUnclassified,
	// primeradiant.com/evener/agent/internal/sessionlog
	{"primeradiant.com/evener/agent/internal/sessionlog", "SessionLog", "mu"}: lockUnclassified,
	// primeradiant.com/evener/agent/internal/singlecall
	{"primeradiant.com/evener/agent/internal/singlecall", "auxState", "mu"}: lockUnclassified,
	// primeradiant.com/evener/agent/internal/supervision
	{"primeradiant.com/evener/agent/internal/supervision", "JobStatusPolls", "mu"}:   lockUnclassified,
	{"primeradiant.com/evener/agent/internal/supervision", "TreeCounter", "freedMu"}: lockUnclassified,
	// primeradiant.com/evener/agent/internal/supervision/delegatetree
	{"primeradiant.com/evener/agent/internal/supervision/delegatetree", "ShellEvidenceMemo", "mu"}: lockUnclassified,
	// primeradiant.com/evener/agent/internal/supervision/job
	{"primeradiant.com/evener/agent/internal/supervision/job", "ShellReceipt", "mu"}:     lockUnclassified,
	{"primeradiant.com/evener/agent/internal/supervision/job", "StartOnlyContext", "mu"}: lockUnclassified,
	// primeradiant.com/evener/agent/internal/tool
	{"primeradiant.com/evener/agent/internal/tool", "Registry", "mu"}:      lockUnclassified,
	{"primeradiant.com/evener/agent/internal/tool", "failureLedger", "mu"}: lockUnclassified,
	// primeradiant.com/evener/agent/mcpauth
	{"primeradiant.com/evener/agent/mcpauth", "Service", "mu"}:                 lockUnclassified,
	{"primeradiant.com/evener/agent/mcpauth", "authenticatingTransport", "mu"}: lockUnclassified,
	// primeradiant.com/evener/agent/sandbox
	{"primeradiant.com/evener/agent/sandbox", "BackendRecheck", "mu"}: lockUnclassified,
	// primeradiant.com/evener/agent/task
	{"primeradiant.com/evener/agent/task", "TaskStore", "mu"}:                    lockUnclassified,
	{"primeradiant.com/evener/agent/task", "TaskStore", "mutationPublicationMu"}: lockUnclassified,
	// primeradiant.com/evener/agent/transcript
	{"primeradiant.com/evener/agent/transcript", "Writer", "mu"}:             lockUnclassified,
	{"primeradiant.com/evener/agent/transcript", "appendTail", "mu"}:         lockUnclassified,
	{"primeradiant.com/evener/agent/transcript", "openTails", "mu"}:          lockUnclassified,
	{"primeradiant.com/evener/agent/transcript", "resumeDecodeBudget", "mu"}: lockUnclassified,
	// primeradiant.com/evener/agent/internal/transcriptview
	{"primeradiant.com/evener/agent/internal/transcriptview", "Hydration", "mu"}: lockUnclassified,
}

// TestLockFieldsAreInventoriedAndClassified pins every plain and traced
// mutex and read-write mutex field in the agent module's production
// code. Every lock field must have one inventory entry, and the classified
// and unclassified counts are fixed.
func TestLockFieldsAreInventoriedAndClassified(t *testing.T) {
	t.Parallel()

	found := scanAgentLockFields(t)
	if len(found) == 0 {
		t.Fatal("scan found no lock fields in the agent module; it has stopped checking anything")
	}

	classifiedCount := 0
	unclassifiedCount := 0
	for _, key := range sortedLockFieldKeys(lockFieldInventory) {
		class := lockFieldInventory[key]
		switch class {
		case lockOrder, lockExclusion, lockMode, lockUnclassified:
		default:
			t.Errorf("lockFieldInventory entry %s has unknown rule class %q", key, class)
		}
		if class == lockUnclassified {
			unclassifiedCount++
		} else {
			classifiedCount++
		}
		if !found[key] {
			t.Errorf("lockFieldInventory names %s, which is not a lock field in the agent module any more: remove the stale entry", key)
		}
	}
	for _, key := range sortedLockFieldKeys(found) {
		if _, ok := lockFieldInventory[key]; !ok {
			t.Errorf("lock field %s has no inventory entry: classify it with its rule class; if it truly has no rule, report it to the inventory owner instead of pinning it", key)
		}
	}

	if classifiedCount != classifiedLockCountPin {
		t.Errorf("classified lock field count is %d, want pinned %d", classifiedCount, classifiedLockCountPin)
	}
	if unclassifiedCount != unclassifiedLockCountPin {
		if unclassifiedCount > unclassifiedLockCountPin {
			t.Errorf("unclassified lock field count grew from pinned %d to %d: classify the new lock instead of pinning it", unclassifiedLockCountPin, unclassifiedCount)
		} else {
			t.Errorf("unclassified lock field count dropped from pinned %d to %d: lower the pin in the same change", unclassifiedLockCountPin, unclassifiedCount)
		}
	}
}

type lockFieldKey struct {
	PackagePath string
	OwnerType   string
	FieldName   string
}

func (k lockFieldKey) String() string {
	return k.PackagePath + "." + k.OwnerType + "." + k.FieldName
}

// scanAgentLockFields walks every production Go file in the agent module,
// including files excluded by build constraints, and returns every struct
// field whose type is a plain or traced mutex or read-write mutex, including
// embedded fields and pointers to those types. It skips test files, testdata, vendor,
// node_modules, directories whose names start with "." or "_", and nested
// modules.
func scanAgentLockFields(t *testing.T) map[lockFieldKey]bool {
	t.Helper()

	found := map[lockFieldKey]bool{}
	err := filepath.WalkDir(".", func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if path == "." {
				return nil
			}
			name := entry.Name()
			if name == "testdata" || name == "vendor" || name == "node_modules" ||
				strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		relDir, err := filepath.Rel(".", filepath.Dir(path))
		if err != nil {
			return err
		}
		pkgPath := agentPackagePath
		if relDir != "." {
			pkgPath += "/" + filepath.ToSlash(relDir)
		}
		scanLockFieldsInFile(t, pkgPath, path, found)
		return nil
	})
	if err != nil {
		t.Fatalf("walk agent module for lock fields: %v", err)
	}
	return found
}

// scanLockFieldsInFile parses one production file and adds every lock field
// declared by a struct type in it. Named type declarations use the type name;
// an anonymous struct held in a package variable uses the variable name.
func scanLockFieldsInFile(t *testing.T, pkgPath, path string, found map[lockFieldKey]bool) {
	t.Helper()

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	locks := lockTypeNames(file, pkgPath)
	if len(locks) == 0 {
		return
	}
	owners, aliases := structOwnersAndAliases(file, fset, path, locks)
	for _, alias := range aliases {
		t.Errorf("%s declares lock type alias %s; lock types may not be aliased", path, alias)
	}
	for st, owner := range owners {
		if st.Fields == nil {
			continue
		}
		for _, field := range st.Fields.List {
			lock := locks.lookup(field.Type)
			if lock.name == "" {
				continue
			}
			if isWrappedMutex(pkgPath, owner, field, lock) {
				continue
			}
			if len(field.Names) == 0 {
				found[lockFieldKey{PackagePath: pkgPath, OwnerType: owner, FieldName: lock.name}] = true
				continue
			}
			for _, name := range field.Names {
				found[lockFieldKey{PackagePath: pkgPath, OwnerType: owner, FieldName: name.Name}] = true
			}
		}
	}
}

type lockType struct{ pkg, name string }

// lockNames maps the spelling in one file to the type's declaring package,
// including renamed imports, dot imports and wrappers local to the package.
type lockNames map[string]lockType

func lockTypeNames(file *ast.File, pkgPath string) lockNames {
	names := lockNames{}
	switch pkgPath {
	case agentPackagePath:
		names["tracedRWMutex"] = lockType{pkgPath, "tracedRWMutex"}
	case locktracePackagePath:
		names["Mutex"] = lockType{pkgPath, "Mutex"}
	}
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || (importPath != "sync" && importPath != locktracePackagePath) {
			continue
		}
		prefix := filepath.Base(importPath) + "."
		if imp.Name != nil {
			switch imp.Name.Name {
			case "_":
				continue
			case ".":
				prefix = ""
			default:
				prefix = imp.Name.Name + "."
			}
		}
		names[prefix+"Mutex"] = lockType{importPath, "Mutex"}
		if importPath == "sync" {
			names[prefix+"RWMutex"] = lockType{importPath, "RWMutex"}
		}
	}
	return names
}

// isWrappedMutex identifies each wrapper's own backing mutex.
func isWrappedMutex(pkgPath, owner string, field *ast.Field, lock lockType) bool {
	return lock.pkg == "sync" && len(field.Names) == 1 && field.Names[0].Name == "mu" &&
		((pkgPath == locktracePackagePath && owner == "Mutex" && lock.name == "Mutex") ||
			(pkgPath == agentPackagePath && owner == "tracedRWMutex" && lock.name == "RWMutex"))
}

func (names lockNames) lookup(expr ast.Expr) lockType {
	for {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.StarExpr:
			expr = e.X
		case *ast.SelectorExpr:
			if ident, ok := e.X.(*ast.Ident); ok {
				return names[ident.Name+"."+e.Sel.Name]
			}
			return lockType{}
		case *ast.Ident:
			return names[e.Name]
		default:
			return lockType{}
		}
	}
}

// structOwnersAndAliases maps each struct type in file to the name reported as
// its owner and returns the names of type aliases to a lock type,
// wherever they are declared. Named types use the type name, a package
// variable whose value is an anonymous struct uses the variable name, and any
// other anonymous struct is named by file and line.
func structOwnersAndAliases(file *ast.File, fset *token.FileSet, path string, locks lockNames) (map[*ast.StructType]string, []string) {
	owners := map[*ast.StructType]string{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gen.Specs {
			switch s := spec.(type) {
			case *ast.TypeSpec:
				if st, ok := s.Type.(*ast.StructType); ok {
					owners[st] = s.Name.Name
				}
			case *ast.ValueSpec:
				if gen.Tok != token.VAR || len(s.Names) == 0 {
					continue
				}
				if st, ok := s.Type.(*ast.StructType); ok {
					owners[st] = s.Names[0].Name
					continue
				}
				if len(s.Values) == len(s.Names) {
					if st := compositeStructType(s.Values[0]); st != nil {
						owners[st] = s.Names[0].Name
					}
				}
			}
		}
	}
	var aliases []string
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.StructType:
			if _, ok := owners[n]; !ok {
				owners[n] = fmt.Sprintf("<anonymous@%s:%d>", filepath.Base(path), fset.Position(n.Pos()).Line)
			}
		case *ast.TypeSpec:
			if n.Assign.IsValid() && locks.lookup(n.Type).name != "" {
				aliases = append(aliases, n.Name.Name)
			}
		}
		return true
	})
	return owners, aliases
}

// compositeStructType returns the struct type of an anonymous struct composite
// literal, unwrapping parentheses and address-of operators, or nil.
func compositeStructType(expr ast.Expr) *ast.StructType {
	for {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.UnaryExpr:
			expr = e.X
		case *ast.CompositeLit:
			if st, ok := e.Type.(*ast.StructType); ok {
				return st
			}
			return nil
		default:
			return nil
		}
	}
}

func sortedLockFieldKeys[V any](m map[lockFieldKey]V) []lockFieldKey {
	keys := make([]lockFieldKey, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].PackagePath != keys[j].PackagePath {
			return keys[i].PackagePath < keys[j].PackagePath
		}
		if keys[i].OwnerType != keys[j].OwnerType {
			return keys[i].OwnerType < keys[j].OwnerType
		}
		return keys[i].FieldName < keys[j].FieldName
	})
	return keys
}

// The rule these tests protect, and the reason it is enforceable at all.
//
// With an authoritative consumer attached, sendEvent BLOCKS rather than
// dropping (session_events.go). A goroutine that emits while holding a lock
// that consumer takes therefore wedges the pair: the consumer cannot drain, the
// emitter cannot proceed, and because the emitter blocks holding
// eventStream.mu.RLock the session can no longer even be closed. Nothing in the
// compiler, in `go vet`, or in any linter here checks that.
//
// What DOES check it is the emit path itself — incidentally, as a side effect
// of two functions doing their real jobs. The daemon's consumer reaches exactly
// two mutexes that live in package agent and that agent code can plausibly hold
// across an emit: Session.mu and jobManager.mu (server/bridge.go's LOCK RULE
// note; cmd/evener/serve.go's liveThreadEnvelopeSource is the whole of the
// consumer's reach into this package). The emit path re-acquires BOTH:
//
//	emit                 -> activeCausalProvenance -> Session.mu
//	emitWithProvenance   -> jobManager.onSessionEvent -> jobManager.mu
//
// Go mutexes are not reentrant, so a violation of the rule at either lock
// self-deadlocks on its FIRST execution, with no concurrency and no full buffer
// required — you find it by running the code, not by reviewing it. Both halves
// were confirmed by experiment (kata cb1k): an emit hoisted into either
// critical section parks the emitting goroutine at session_provenance.go's
// s.mu.Lock or at the watch code's jm.mu.Lock respectively.
//
// That guard is incidental to both functions, which is exactly why it needs a
// test. Two plausible, well-intentioned refactors delete it in silence and
// convert every violation of the rule from a loud local hang into a silent
// daemon wedge, and neither would fail any other test in this repo:
//
//   - caching the active provenance, so emit no longer takes Session.mu;
//   - evaluating watches off the emitting goroutine (`go jm.onSessionEvent(ev)`),
//     so emitWithProvenance no longer takes jobManager.mu.
//
// This file covers one direction only: an EMIT that happens under a lock the
// consumer takes. The mirror hazard — a SAMPLE the consumer takes under a lock
// an emitter holds — has no self-deadlock to lean on and is covered by
// status.go and its test instead.
//
// Known residual, deliberately not tested here: emitDiagnosticWarning reaches
// sendEvent WITHOUT going through onSessionEvent, so it carries the Session.mu
// guard but not the jobManager.mu one. Its call sites are all outside any
// critical section today. Proving that statically needs an interprocedural
// held-lock analysis over the whole package, which is a different and much
// noisier tool than these four assertions.

// TestSessionReadLockIsALeaf pins the invariant that makes mu's read lock safe
// to share with the emit path.
//
// mu is a read/write lock. activeCausalProvenance and ContextStatus take it as
// READERS so the per-event provenance stamp and the per-sample history copy stop
// serializing each other; that is the whole point of the conversion. Sharing
// costs readers the write lock's loud guarantee: a goroutine that already holds
// the read lock and emits re-enters as a SECOND reader, which parks only while a
// writer is pending — Go read locks are not recursive, and a pending writer
// blocks new readers — so the violation becomes the silent wedge this file
// exists to prevent instead of an immediate hang.
//
// The compensation is this assertion: a read lock stays a leaf. Its holder takes
// no other lock except one classified below, and does not emit. The danger is a
// cycle: a reader parked on lock L while a holder of L waits for mu's write lock
// behind the reader. So a lock may appear under a read section only when its
// holder cannot reach Session — which is a fact to state, not to assume, exactly
// as envelopeSamplingPermittedLocks requires for the sampling surface.
var readLockPermittedCollaboratorLocks = map[string]string{
	"contextMgr": "contextmgr does not import package agent, and its one Session callback " +
		"(OnCompactionTurn) runs only with no cm.mu held, so no cm.mu holder can wait on mu",
}

// Known residual, the same shape as the emitDiagnosticWarning note above: these
// are direct-call assertions. A reader that reaches another lock or an emitter
// through a helper is not caught, which would take the interprocedural analysis
// this file deliberately does not attempt. It covers today's readers completely
// because both have tiny bodies — a clone, or a slice copy and a call to the
// context manager outside the lock — and neither can reach an emit.
func TestSessionReadLockIsALeaf(t *testing.T) {
	t.Parallel()
	files := agentSourceFiles(t)

	readers := 0
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			if !sessionReadLockUse(fn) {
				continue
			}
			readers++
			name := methodName(fn)
			if unclassified := unclassifiedReaderLock(fn); unclassified != "" {
				t.Errorf("%s takes s.mu's read lock and also takes another lock, or mu as a writer: "+
					"a read lock must stay a leaf, because a reader that waits on a second lock "+
					"can park behind it while a writer waits on the reader, and emit's own read "+
					"lock turns that into the daemon wedge. %s is not classified as a collaborator "+
					"whose holder cannot reach Session: add it to readLockPermittedCollaboratorLocks "+
					"with the structural reason, or take the lock outside the read section", name, unclassified)
			}
			for _, emits := range []string{"emit", "emitWithProvenance", "emitDiagnosticWarning", "sendEvent", "sendEventContext"} {
				if callsOwnMethodOnTheSameGoroutine(fn, emits) {
					t.Errorf("%s takes s.mu's read lock and calls %s: "+
						"a reader that emits re-enters the lock as a second reader and wedges "+
						"as soon as a writer is pending", name, emits)
				}
			}
		}
	}
	if readers == 0 {
		t.Fatal("no method takes s.mu's read lock any more; this guard has stopped checking anything")
	}
}

// sessionReadLockUse reports whether fn acquires the receiver's own mu as a
// reader.
func sessionReadLockUse(fn *ast.FuncDecl) bool {
	recv := methodReceiverName(fn)
	if recv == "" {
		return false
	}
	takes := false
	ast.Inspect(fn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "RLock" {
			return true
		}
		field, ok := sel.X.(*ast.SelectorExpr)
		if ok && field.Sel.Name == "mu" && exprText(field.X) == recv {
			takes = true
		}
		return true
	})
	return takes
}

// unclassifiedReaderLock returns the first lock acquisition in fn that the
// read-lock rule does not permit: the receiver's own mu taken as a writer, or a
// lock on any value not listed in readLockPermittedCollaboratorLocks. It returns
// "" when every acquisition is permitted.
func unclassifiedReaderLock(fn *ast.FuncDecl) string {
	recv := methodReceiverName(fn)
	unclassified := ""
	ast.Inspect(fn, func(n ast.Node) bool {
		if unclassified != "" {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "Lock" && sel.Sel.Name != "RLock" && sel.Sel.Name != "TryLock") {
			return true
		}
		field, ok := sel.X.(*ast.SelectorExpr)
		if !ok || field.Sel.Name != "mu" {
			unclassified = exprText(sel.X)
			return false
		}
		if exprText(field.X) == recv {
			if sel.Sel.Name != "RLock" {
				unclassified = recv + ".mu (write lock)"
			}
			return true
		}
		if _, ok := readLockPermittedCollaboratorLocks[exprText(field.X)]; !ok {
			unclassified = exprText(field.X) + ".mu"
		}
		return true
	})
	return unclassified
}

// callsOwnMethodOnTheSameGoroutine is callsOnTheSameGoroutine restricted to
// calls on fn's own receiver, so a reader is not failed for another value's
// method that happens to share a name.
func callsOwnMethodOnTheSameGoroutine(fn *ast.FuncDecl, method string) bool {
	recv := methodReceiverName(fn)
	if recv == "" {
		return false
	}
	var spawned []*ast.GoStmt
	ast.Inspect(fn, func(n ast.Node) bool {
		if g, ok := n.(*ast.GoStmt); ok {
			spawned = append(spawned, g)
		}
		return true
	})
	found := false
	ast.Inspect(fn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != method || exprText(sel.X) != recv {
			return true
		}
		for _, g := range spawned {
			if g.Pos() <= call.Pos() && call.End() <= g.End() {
				return true
			}
		}
		found = true
		return false
	})
	return found
}

// methodReceiverName returns the receiver identifier of a method, or "" when fn
// is not a method with exactly one named receiver of one pointer or value
// parameter.
func methodReceiverName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) != 1 || len(fn.Recv.List[0].Names) != 1 {
		return ""
	}
	return fn.Recv.List[0].Names[0].Name
}

// methodName renders a method for a failure message, tolerating a function with
// no receiver instead of panicking on one.
func methodName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) != 1 {
		return fn.Name.Name
	}
	return "(*" + receiverTypeName(fn.Recv.List[0].Type) + ")." + fn.Name.Name
}

// TestEmitReacquiresSessionMu pins the first guard: emit's own first act must
// take Session.mu, so emitting from inside a Session.mu critical section
// deadlocks immediately instead of wedging the daemon later.
//
// session_prompts.go's refreshSystemPromptCache is the worked example of the
// rule this enforces — it RETURNS its diagnostic rather than emitting it,
// because three of its four callers run under s.mu.
func TestEmitReacquiresSessionMu(t *testing.T) {
	t.Parallel()
	files := agentSourceFiles(t)

	emit := methodDecl(t, files, "Session", "emit")
	if !callsOnTheSameGoroutine(emit, "activeCausalProvenance") {
		t.Error("Session.emit no longer calls activeCausalProvenance on the emitting goroutine: " +
			"an emit under Session.mu now wedges the daemon silently instead of self-deadlocking on the spot")
	}

	stamp := methodDecl(t, files, "Session", "activeCausalProvenance")
	if !acquiresBeforeAnyReturn(stamp, "mu") {
		t.Error("Session.activeCausalProvenance no longer takes s.mu unconditionally: " +
			"emit stops being self-guarding, and an emit under Session.mu becomes a silent daemon wedge")
	}
}

// TestEmitWithProvenanceReacquiresJobManagerMu pins the second guard, which is
// the one that covers every jobManager emit — jm.emit is wired to
// emitWithProvenance, and emitWithProvenance hands the event to
// jobManager.onSessionEvent, which locks jm.mu.
//
// It matters most at the four jm.emit call sites in agent/jobs.go,
// agent/job_shell.go and agent/job_delegate.go, each of which unlocks jm.mu on
// the line immediately before emitting. Hoisting any of those three lines up is
// caught today only because this guard turns it into an immediate hang.
func TestEmitWithProvenanceReacquiresJobManagerMu(t *testing.T) {
	t.Parallel()
	files := agentSourceFiles(t)

	emitWith := methodDecl(t, files, "Session", "emitWithProvenance")
	if !callsOnTheSameGoroutine(emitWith, "onSessionEvent") {
		t.Error("Session.emitWithProvenance no longer calls jobManager.onSessionEvent on the emitting goroutine: " +
			"an emit under jobManager.mu now wedges the daemon silently instead of self-deadlocking on the spot")
	}

	onEvent := methodDecl(t, files, "jobManager", "onSessionEvent")
	if !acquiresBeforeAnyReturn(onEvent, "mu") {
		t.Error("jobManager.onSessionEvent no longer takes jm.mu unconditionally: " +
			"emitWithProvenance stops being self-guarding, and an emit under jobManager.mu becomes a silent daemon wedge")
	}
}

// TestJobManagerEmitIsWiredToTheGuardedPath pins the link the guard above rides
// on. jm.emit is a func field; wiring it to anything that reaches sendEvent
// without passing through onSessionEvent — sendEvent itself, or a future
// leaner emitter — removes the guard from every job emit while leaving both
// halves of TestEmitWithProvenanceReacquiresJobManagerMu green. A synchronous
// wrapper is allowed only when it still calls emitWithProvenance on the same
// goroutine.
func TestJobManagerEmitIsWiredToTheGuardedPath(t *testing.T) {
	t.Parallel()
	files := agentSourceFiles(t)
	jobTreeEmitter := methodDecl(t, files, "Session", "emitWithJobTreeRevision")
	if !callsOnTheSameGoroutine(jobTreeEmitter, "emitWithProvenance") {
		t.Fatal("Session.emitWithJobTreeRevision no longer calls emitWithProvenance on the emitting goroutine: " +
			"the job tree wrapper has bypassed the jobManager.mu self-deadlock guard")
	}

	ownerWirings := 0
	assignWirings := 0
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.CompositeLit:
				ident, ok := node.Type.(*ast.Ident)
				if !ok || ident.Name != "jobManagerBinding" {
					return true
				}
				for _, elt := range node.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					key, ok := kv.Key.(*ast.Ident)
					if !ok || key.Name != "emit" {
						continue
					}
					ownerWirings++
					if got := exprText(kv.Value); got != "s.emitWithProvenance" && got != "s.emitWithJobTreeRevision" {
						t.Errorf("jobManagerBinding.emit is wired to %s, want s.emitWithProvenance or its guarded s.emitWithJobTreeRevision wrapper: "+
							"a job emit that skips onSessionEvent skips the jobManager.mu self-deadlock guard", got)
					}
				}
			case *ast.AssignStmt:
				for i, lhs := range node.Lhs {
					sel, ok := lhs.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "emit" {
						continue
					}
					if recv, ok := sel.X.(*ast.Ident); !ok || recv.Name != "jm" {
						continue
					}
					assignWirings++
					if got := exprText(node.Rhs[i]); got != "binding.emit" {
						t.Errorf("jm.emit is wired to %s, want binding.emit from the guarded jobManagerBinding: "+
							"a job emit that skips onSessionEvent skips the jobManager.mu self-deadlock guard", got)
					}
				}
			}
			return true
		})
	}
	if ownerWirings == 0 {
		t.Fatal("found no jobManagerBinding.emit wiring in agent/*.go; this test has stopped checking anything")
	}
	if assignWirings == 0 {
		t.Fatal("found no jm.emit assignment in agent/*.go; this test has stopped checking anything")
	}
}

// agentSourceFiles parses the package's non-test sources. The guards live in
// production code, so a mutation applied to a _test.go file must not satisfy
// these tests.
func agentSourceFiles(t *testing.T) []*ast.File {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(".", name)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, path, b, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		files = append(files, file)
	}
	return files
}

// methodDecl returns the named method on the named receiver type, failing if it
// is absent — a renamed guard must fail loudly rather than silently pass.
func methodDecl(t *testing.T, files []*ast.File, recvType, name string) *ast.FuncDecl {
	t.Helper()
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != name || fn.Recv == nil || len(fn.Recv.List) != 1 {
				continue
			}
			if receiverTypeName(fn.Recv.List[0].Type) == recvType {
				return fn
			}
		}
	}
	t.Fatalf("no method (*%s).%s in agent/*.go: the emit lock guard it anchors can no longer be checked", recvType, name)
	return nil
}

func receiverTypeName(expr ast.Expr) string {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	if ident, ok := expr.(*ast.Ident); ok {
		return ident.Name
	}
	return ""
}

// callsOnTheSameGoroutine reports whether fn calls the named method somewhere
// that is NOT inside a `go` statement. The distinction is the whole point: a
// call moved behind `go` still appears in the body and still runs, but it no
// longer takes its lock on the emitting goroutine, so it no longer turns an
// emit-under-that-lock into a self-deadlock.
func callsOnTheSameGoroutine(fn *ast.FuncDecl, method string) bool {
	var spawned []*ast.GoStmt
	ast.Inspect(fn, func(n ast.Node) bool {
		if g, ok := n.(*ast.GoStmt); ok {
			spawned = append(spawned, g)
		}
		return true
	})

	found := false
	ast.Inspect(fn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != method {
			return true
		}
		for _, g := range spawned {
			if g.Pos() <= call.Pos() && call.End() <= g.End() {
				return true
			}
		}
		found = true
		return false
	})
	return found
}

// acquiresBeforeAnyReturn reports whether fn locks the named mutex field at the
// top level of its body with no return ahead of it. An acquisition guarded by
// an early return is not a guard: the caller that skips it emits unprotected.
func acquiresBeforeAnyReturn(fn *ast.FuncDecl, mutexField string) bool {
	for _, stmt := range fn.Body.List {
		if locksMutexField(stmt, mutexField) {
			return true
		}
		returns := false
		ast.Inspect(stmt, func(n ast.Node) bool {
			if _, ok := n.(*ast.ReturnStmt); ok {
				returns = true
			}
			return !returns
		})
		if returns {
			return false
		}
	}
	return false
}

// locksMutexField reports whether stmt is `x.<mutexField>.Lock()` or
// `x.<mutexField>.RLock()`.
func locksMutexField(stmt ast.Stmt, mutexField string) bool {
	expr, ok := stmt.(*ast.ExprStmt)
	if !ok {
		return false
	}
	call, ok := expr.X.(*ast.CallExpr)
	if !ok {
		return false
	}
	lock, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || (lock.Sel.Name != "Lock" && lock.Sel.Name != "RLock") {
		return false
	}
	field, ok := lock.X.(*ast.SelectorExpr)
	return ok && field.Sel.Name == mutexField
}

// exprText renders a selector or identifier for a failure message.
func exprText(expr ast.Expr) string {
	switch v := expr.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return exprText(v.X) + "." + v.Sel.Name
	default:
		return "a non-selector expression"
	}
}

// TestSessionGitRunsUnderTheTestProcessGitConfig pins TestMain's git isolation
// at the boundary the worktree lifecycle spawns git through: that runner
// inherits the process environment, so TestMain's gittest.IsolateProcess must
// reach it.
func TestSessionGitRunsUnderTheTestProcessGitConfig(t *testing.T) {
	t.Parallel()
	gittest.RequireIsolated(t, func(dir string, args ...string) (string, error) {
		return worktree.NewGitRunner(t.Context(), execenv.NewLocalExecutionEnvironment(dir))(args...)
	})
}

// Session field ownership.
//
// TestSessionOwnershipFields enforces that every field of Session has exactly
// one owner from a closed set, that the table names only fields Session
// declares, and that every owner is in the set. Later steps move state out of
// Session by owner.
func TestSessionOwnershipFields(t *testing.T) {
	t.Parallel()
	fields := map[string]bool{}
	for field := range reflect.TypeFor[Session]().Fields() {
		fields[field.Name] = true
	}
	var missing []string
	for name := range fields {
		if _, ok := sessionFieldOwners[name]; !ok {
			missing = append(missing, name)
		}
	}
	slices.Sort(missing)
	for _, name := range missing {
		t.Errorf("Session field %q has no owner in sessionFieldOwners", name)
	}
	var stale, unknownOwners []string
	for name, owner := range sessionFieldOwners {
		if !fields[name] {
			stale = append(stale, name)
		}
		if !sessionOwners[owner] {
			unknownOwners = append(unknownOwners, owner)
		}
	}
	slices.Sort(stale)
	for _, name := range stale {
		t.Errorf("sessionFieldOwners names Session field %q, which Session does not declare", name)
	}
	slices.Sort(unknownOwners)
	for _, owner := range unknownOwners {
		t.Errorf("sessionFieldOwners uses owner %q, which is not in the closed owner set", owner)
	}
}

// sessionOwners is the closed set of owners a Session field can belong to.
var sessionOwners = map[string]bool{
	"identity": true, "metadata": true, "hub": true, "models": true, "environment": true,
	"conversation": true, "context": true, "execution": true, "transcript": true, "events": true,
	"attention": true, "delegation": true, "jobs": true, "lifecycle": true, "worktree": true,
	"memory": true, "notes": true, "goals": true, "tasks": true, "steering": true,
	"clientMutations": true, "ask": true, "hooks": true, "plugins": true, "skills": true,
	"mcp": true, "tools": true, "prompts": true, "codemode": true, "failClosed": true,
}

// sessionFieldOwners maps every top-level field of Session to one owner.
var sessionFieldOwners = map[string]string{
	"conversation": "conversation", "hub": "hub",
	"mcp": "mcp", "plugins": "plugins",
	"id": "identity", "cfg": "identity", "delegateController": "delegation",
	"quietWatch": "delegation", "delegateRootSessionID": "delegation", "owningDelegateID": "delegation", "ownsDelegateController": "delegation",
	"drainHeld": "delegation", "jobTreeDraining": "jobs", "subagentTallyForTest": "delegation", "artifactStore": "codemode",
	"ownsArtifactStore": "codemode", "codeMode": "codemode", "hasMutated": "execution",
	"client": "models", "auxLLM": "models", "profile": "models", "resolveProfile": "models",
	"savedModelFallbacks": "models", "delegateModelDescription": "models", "modelSnapshot": "models", "lastDroppedModelFallbacks": "models", "mediaReplay": "tools",
	"httpClient": "tools", "env": "environment", "ownsEnv": "environment", "parentSharedEnv": "environment",
	"clock": "identity", "stateDir": "identity", "installID": "identity", "origin": "identity",
	"workspaceRef": "identity", "strictTranscriptMaxLineBytes": "transcript", "stream": "events", "shutdown": "events",
	"descendantEvent": "events", "envInfo": "environment",
	"capabilities": "prompts", "envCollector": "environment", "envTracker": "environment", "envContextState": "environment",
	"launchEnvBaseline": "environment", "notes": "notes", "pendingToolPreviews": "tools",
	"memory": "memory", "mu": "conversation", "retirementController": "lifecycle", "parentReports": "delegation",
	"metaSaveMu": "metadata", "jobTreeShapeUnsaved": "jobs", "goal": "goals",
	"worktree":        "worktree",
	"livelockRelease": "lifecycle", "responseSideEffectsMu": "execution", "delegateDrain": "lifecycle", "laneEvidenceMu": "jobs",
	"laneEvidenceJobs": "jobs", "laneEvidenceStop": "jobs",
	"childCommittedSendMu": "lifecycle", "childCommittedSendChildren": "lifecycle", "toolEventsWG": "events", "sendersWG": "events",
	"disposeWG": "lifecycle", "disposeRetirement": "lifecycle", "sweepWG": "lifecycle", "envWork": "lifecycle",
	"envWorkDrained": "lifecycle", "abandonedEnvs": "environment", "envWorkSeq": "lifecycle", "laneSweepTimer": "worktree",
	"laneReLockRetryTimer": "worktree", "pendingReLock": "worktree", "state": "conversation", "closing": "lifecycle",
	"turns": "conversation", "turnBudgetWarningEmitted": "conversation", "modelResponses": "execution", "createdAt": "metadata",
	"workMillis": "metadata", "turnStartedAt": "conversation", "lastTurnEndedAt": "metadata", "lastMessage": "metadata",
	"turnBoundaries": "conversation", "turnBaselineCaptured": "conversation", "turnInputCarriesImages": "conversation", "history": "conversation",
	"historyRevision": "conversation", "recorder": "conversation", "newestPublishedFoldRevision": "transcript",
	"responsesContinuation": "models", "hydration": "transcript", "requestMeasurement": "execution", "currentRoundRecorder": "execution",
	"salvagedTurnRound": "execution", "fork": "identity", "reg": "tools", "closeDrainWarnings": "events", "lockTracer": "identity",
	"closeDrainHooksWG": "events", "inbox": "steering",
	"activeProvenance": "conversation", "completedInputProvenance": "conversation", "unrenewedSessionMessageIDs": "conversation",
	"admission": "clientMutations", "clientMutations": "clientMutations", "clientMutationsInitMu": "clientMutations", "clientMutationTranscriptAppend": "clientMutations", "clientMutationPreAppendFailure": "clientMutations",
	"clientMutationFailureRecoveryFault": "clientMutations", "clientMutationInterruptJoined": "clientMutations", "uploadsInitMu": "clientMutations", "uploadsSweepDone": "clientMutations",
	"uploadsSweepHook": "clientMutations",
	"execution":        "execution", "failedClosed": "failClosed", "disk": "failClosed",
	"userInputEntry": "transcript", "openPendingExecutions": "transcript", "cutOffRounds": "transcript",
	"recordedExecutions": "transcript", "roundID": "execution", "roundAuthorship": "transcript", "lastRoundID": "execution",
	"lastRoundEnded": "execution", "sessionStarted": "events", "executionStarted": "execution", "compactionRunning": "context",
	"requestedCompaction": "context", "transcriptRecorded": "transcript", "transcriptFrontier": "transcript", "announcements": "execution",
	"frontierEmitterWG": "execution", "transcriptPublished": "transcript",
	"comm": "conversation", "stopHookActive": "hooks", "toolHookStop": "hooks", "toolHookStopReason": "hooks",
	"promptHookStop": "hooks", "sessionStartHookStop": "hooks", "hookStoppedInput": "hooks", "hookStopReason": "hooks",
	"stopHookReplacedReply": "hooks", "batchHookStoppedTurn": "hooks", "dispatchedToolArgs": "tools", "turnInterrupted": "conversation",
	"latestReport": "conversation", "runProse": "conversation", "proseBeforeTurn": "conversation", "restBeforeInput": "conversation",
	"terminalCommunicateAccepted": "conversation", "inputsInFlight": "execution", "quotaWait": "execution", "quotaWakes": "execution",
	"quotaWaitStamps": "execution", "questions": "ask",
	"bootGeneration": "identity", "steeringCarrierClaimClientMutationID": "steering", "steeringCarrierStoodDowns": "steering",
	"pendingEscalations": "ask", "idleBlocked": "ask", "subscriberCountFn": "ask", "depth": "delegation",
	"delegationAllowance": "delegation", "jobActivityClock": "jobs", "driveCounter": "delegation",
	"subagents": "delegation", "delegateRestoreBeforeSideEffects": "delegation", "delegateRestoreAfterCommit": "delegation", "restoredMetaIsSubagent": "delegation",
	"restoredMetaParentSessionID": "delegation", "restoredScratchTreeRoot": "delegation", "pendingJobNotifsMu": "jobs", "jobNotifs": "jobs",
	"jobStatusPolls": "jobs", "notifyWakeHolds": "jobs",
	"notifyWakeDeferred": "jobs", "notifyFunc": "jobs", "notifyWakeRefused": "jobs",
	"jobNotifyCallbacks": "jobs", "jobManager": "jobs", "detachedProcesses": "jobs", "contextMgr": "context",
	"strategy": "context", "strategyDegraded": "context", "skills": "skills",
	"pendingHookWarnings": "hooks", "pendingInstructionWarnings": "prompts", "pendingTranscriptWarnings": "transcript",
	"hookRunner": "hooks", "pendingSessionStartKind": "hooks", "pendingSessionStartResult": "hooks",
	"pendingSessionStartInFlight": "hooks", "pendingSessionStartCond": "hooks", "externalSessionStartMu": "hooks", "externalStartupContext": "hooks",
	"externalStartupStop": "hooks", "pendingSessionStartWaitEntered": "hooks", "coreToolNames": "tools", "worktreeDisposeOnly": "worktree",
	"projectDocs": "prompts", "projectDocsTruncated": "prompts", "readFilesMu": "tools", "readHistory": "tools",
	"sessionEndEmitted": "events", "naming": "metadata",
	"nameSessionFromTextFunc": "metadata", "closeOnce": "lifecycle", "sessionCtx": "lifecycle", "cancelFunc": "lifecycle",
	"taskStore": "tasks", "taskStoreOnce": "tasks",
	"sandboxHostFactsOnce": "environment", "sandboxHostFactsValue": "environment", "modelSelection": "models",
	"modelSwitchPublishMu": "models",
	"contLoopBefore":       "goals", "contLoopTracked": "goals", "contStoodDown": "goals",
	"kickFunc": "goals", "taskToolLastRound": "tasks", "taskToolEverUsed": "tasks", "totalRounds": "execution",
	"pinnedNoteText": "context", "pinnedNoteGen": "context", "pendingInstructions": "context", "forceRequested": "context", "nudgedSinceCompact": "context",
	"earlyCompactDisclosedSinceCompact": "context", "elicitNoteFn": "context", "loopDetectionCount": "execution", "transcript": "transcript",
	"attentionMu": "attention", "attentionCallbacks": "attention", "delegateDeliveryMu": "delegation", "delegateDeliveryCommits": "delegation",
	"pendingDelegateDeliveries": "delegation", "attentionFoldCursor": "attention", "rootAttentionWakeIDs": "attention", "rootAttentionWake": "attention",
	"rootAttentionRetry": "attention", "rootAttentionPaused": "attention", "attentionCov": "attention",
	"turnNameRetryMu": "clientMutations", "turnNameRetry": "clientMutations", "turnNameStoreUnhealthy": "clientMutations", "releaseRetryMu": "clientMutations",
	"runningTurnReleaseRetry": "clientMutations", "outputReductionMu": "models", "outputReductionWarned": "models", "delegateAttentionWarnMu": "delegation",
	"delegateAttentionWarned": "delegation", "delegateAttentionArmIDs": "delegation", "delegateAttentionArmRetry": "delegation", "stableAttentionRetry": "attention",
	"delegateDeliveryWake": "delegation", "delegateDeliveryPumping": "delegation", "delegateDeliveryRetry": "delegation",
	"toolAdvert": "tools", "systemPromptOverride": "prompts", "cachedSystemPrompt": "prompts",
	"promptSourceLog": "prompts", "envContextPending": "environment", "envContextFoldRemoved": "environment",
	"systemPromptFrozen": "prompts", "persistFallbackPrompt": "prompts", "savedFallbackPrompt": "prompts",
}
