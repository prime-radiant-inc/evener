package agent

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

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
// (agent/session.go), in session_envelope_sampling.go, and in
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
	{agentPackagePath, "Session", "mu"}:                                             lockOrder, // under session serializers, jm.watchNotifyMu and sub.mu; before readFilesMu, executionAnnouncements.mu and subagentManager.mu
	{agentPackagePath, "Session", "responseSideEffectsMu"}:                          lockOrder, // before mu, attentionMu, delegateDeliveryMu, notesRuntime.mu, metaSaveMu, executionAnnouncements.mu, controller.mu, jm.mu and subagentManager.mu
	{agentPackagePath, "Session", "delegateDeliveryMu"}:                             lockOrder, // delegateDeliveryMu > mu, attentionMu and controller.mu
	{agentPackagePath, "Session", "metaSaveMu"}:                                     lockOrder, // under responseSideEffectsMu, notesRuntime.mu and modelSwitchPublishMu; before mu
	{agentPackagePath + "/internal/goal", "Runtime", "mu"}:                          lockOrder, // goalRuntime.mu > mu and jm.mu
	{agentPackagePath + "/internal/notes", "Runtime", "mu"}:                         lockOrder, // notesRuntime.mu > mu, attentionMu, metaSaveMu, executionAnnouncements.mu and jm.mu
	{agentPackagePath, "Session", "queueEventsMu"}:                                  lockOrder, // queueEventsMu > queuePersistMu and mu
	{agentPackagePath, "Session", "queuePersistMu"}:                                 lockOrder, // queuePersistMu then briefly mu; never the reverse
	{agentPackagePath, "Session", "modelSwitchPublishMu"}:                           lockOrder, // before mu, attentionMu, executionAnnouncements.mu, metaSaveMu and jm.mu; never under mu
	{agentPackagePath + "/internal/supervision/jobmgr", "Manager", "mu"}:            lockOrder, // watchNotifyMu > jm.mu; controller.mu > jm.mu; never under sub.mu
	{agentPackagePath + "/internal/supervision/jobmgr", "Manager", "watchNotifyMu"}: lockOrder, // watchNotifyMu > jm.mu and > the receiving session's pendingJobNotifsMu (forwarded watches)
	{agentPackagePath, "delegateTreeController", "mu"}:                              lockOrder, // subagentManager.mu > controller.mu > jm.mu
	{agentPackagePath, "Session", "pendingJobNotifsMu"}:                             lockOrder, // jm.watchNotifyMu > pendingJobNotifsMu for forwarded watches; never under sub.mu
	{agentPackagePath, "Session", "readFilesMu"}:                                    lockOrder, // fold takes this leaf for writing under attentionMu and mu
	{agentPackagePath, "Session", "attentionMu"}:                                    lockOrder, // before s.mu, controller.mu and jm.mu; descendant before root on retry; non-blocking readers use TryLock
	{agentPackagePath, "subagentManager", "mu"}:                                     lockOrder, // under responseSideEffectsMu and s.mu on close; before controller.mu on reconstruction
	{agentPackagePath, "subagent", "mu"}:                                            lockOrder, // sub.mu > s.mu on notification drive; retirement releases the manager mutex before taking sub.mu

	{agentPackagePath + "/internal/conversation", "ExecutionAnnouncements", "mu"}: lockOrder, // leaf under mu for sampling; under attentionMu, modelSwitchPublishMu, notesRuntime.mu and responseSideEffectsMu for publication

	// Exclusion rules.
	{agentPackagePath, "Session", "delegateExclusionsMu"}:        lockExclusion, // nothing takes s.mu while held
	{agentPackagePath, "Session", "evidenceProbesMu"}:            lockExclusion, // no other lock, I/O, emit, or channel wait under it
	{agentPackagePath, "Session", "laneEvidenceMu"}:              lockExclusion, // leaf: nothing is taken under it
	{agentPackagePath, "Session", "childCommittedSendMu"}:        lockExclusion, // leaf: nothing is taken under it
	{agentPackagePath, "Session", "uploadsInitMu"}:               lockExclusion, // no staging while the sweep holds it
	{agentPackagePath, "Session", "externalSessionStartMu"}:      lockExclusion, // taken outside any worker lock
	{agentPackagePath + "/internal/memoryview", "Runtime", "mu"}: lockExclusion, // no host I/O under it; shared through the pre-read window
	{agentPackagePath, "Session", "turnNameRetryMu"}:             lockExclusion, // never held across notify, which takes s.mu
	{agentPackagePath, "Session", "releaseRetryMu"}:              lockExclusion, // never held across notify, which takes s.mu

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
	{"primeradiant.com/evener/agent", "HeadlessClientMutationStore", "mu"}:                      lockUnclassified,
	{"primeradiant.com/evener/agent", "RetirementController", "mu"}:                             lockUnclassified,
	{"primeradiant.com/evener/agent", "delegateQuietWatchHost", "mu"}:                           lockUnclassified,
	{"primeradiant.com/evener/agent", "diskWait", "mu"}:                                         lockUnclassified,
	{"primeradiant.com/evener/agent", "driveTurn", "mu"}:                                        lockUnclassified,
	{"primeradiant.com/evener/agent", "inlineDelegateState", "mu"}:                              lockUnclassified,
	{"primeradiant.com/evener/agent/internal/supervision/jobmgr", "Manager", "watchActivityMu"}: lockUnclassified,
	{"primeradiant.com/evener/agent/internal/supervision/jobmgr", "Manager", "watchPersistMu"}:  lockUnclassified,
	{"primeradiant.com/evener/agent", "owedBootstrapRestore", "mu"}:                             lockUnclassified,
	{"primeradiant.com/evener/agent", "sessionActivityIndexes", "Mutex"}:                        lockUnclassified,
	{"primeradiant.com/evener/agent", "sessionCodeAgentHost", "mu"}:                             lockUnclassified,
	{"primeradiant.com/evener/agent", "shellEvidenceMemo", "mu"}:                                lockUnclassified,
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
