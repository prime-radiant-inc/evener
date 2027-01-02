package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/internal/retirement"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// ── Retirement preservation ──────────────────────────────────────────────────

// retirementPrimaryFiles captures the durable primary records of a state dir so
// a before/after comparison can demand exact preservation where no write is
// expected. Lock/socket files are excluded: they are process-local.
type retirementPrimaryFiles map[string][]byte

func readRetirementPrimaryFiles(t *testing.T, stateDir string) retirementPrimaryFiles {
	t.Helper()
	files := retirementPrimaryFiles{}
	err := filepath.WalkDir(stateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		// Capture primary stores and required artifacts, not lock/socket files.
		rel, err := filepath.Rel(stateDir, path)
		if err != nil {
			return err
		}
		if strings.HasSuffix(rel, ".lock") || d.Type()&os.ModeSocket != 0 {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[rel] = data
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestRetirementReleasePreservesRootTranscript is the plan's simple isolation
// case: the non-terminal release appends no terminal transcript evidence and
// the same root id restores from the same state dir.
func TestRetirementReleasePreservesRootTranscript(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root := newQueuePersistTestSession(t, dir)
	id := root.ID()
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v %v", claim, err)
	}
	prepared, err := c.Prepare(context.Background(), claim)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(root.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Commit(claim); err != nil {
		t.Fatal(err)
	}
	if err := c.DrainReaders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := root.ReleaseForRetirement(context.Background(), prepared); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(root.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("retirement appended terminal transcript evidence")
	}
	// The session is not terminated: its durable state restores the same root,
	// and the controller stays in the retiring phase (no fallback terminal Close).
	if snap := c.Snapshot(); snap.Phase != "retiring" {
		t.Fatalf("phase after release = %q, want retiring", snap.Phase)
	}
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	if restored.ID() != id {
		t.Fatalf("restored another root: %s", restored.ID())
	}
}

// TestRetirementReleaseRefusesUncommittedPreparation proves the exact
// committed preparation is required: an uncommitted claim is refused before any
// side effect, and the claim can still be aborted (admission reopens).
func TestRetirementReleaseRefusesUncommittedPreparation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root := newQueuePersistTestSession(t, dir)
	id := root.ID()
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v %v", claim, err)
	}
	prepared, err := c.Prepare(context.Background(), claim)
	if err != nil {
		t.Fatal(err)
	}
	before, err := readFileOrEmpty(root.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	// Not committed yet: release must refuse.
	if err := root.ReleaseForRetirement(context.Background(), prepared); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("release of an uncommitted preparation = %v, want ErrRetirementUnavailable", err)
	}
	after, err := readFileOrEmpty(root.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("refused release still changed the transcript")
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatalf("Abort after refused release: %v", err)
	}
	if snap := c.Snapshot(); snap.Phase != "resident" {
		t.Fatalf("phase after Abort = %q, want resident", snap.Phase)
	}
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	if restored.ID() != id {
		t.Fatalf("restored another root: %s", restored.ID())
	}
}

// TestRetirementReleaseFailureAfterCommitStaysRetiring injects a transcript
// close failure after Commit and asserts a failed retiring diagnostic with no
// Abort path and no reopened admission.
func TestRetirementReleaseFailureAfterCommitStaysRetiring(t *testing.T) {
	dir := t.TempDir()
	root := newQueuePersistTestSession(t, dir)
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v %v", claim, err)
	}
	prepared, err := c.Prepare(context.Background(), claim)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Commit(claim); err != nil {
		t.Fatal(err)
	}
	if err := c.DrainReaders(context.Background()); err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected transcript close failure")
	defer setRetirementReleaseFault(func(point string) error {
		if point == "transcript_close" {
			return injected
		}
		return nil
	})()

	if err := root.ReleaseForRetirement(context.Background(), prepared); !errors.Is(err, injected) {
		t.Fatalf("release error = %v, want injected failure", err)
	}
	snap := c.Snapshot()
	if snap.Phase != "retiring" {
		t.Fatalf("phase after failed release = %q, want retiring", snap.Phase)
	}
	if snap.Failure != "release_failed" {
		t.Fatalf("failure diagnostic = %q, want release_failed", snap.Failure)
	}
	// There is no Abort path after Commit.
	if err := c.Abort(claim, "prepare_failed"); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("Abort after failed release = %v, want ErrRetirementUnavailable", err)
	}
	// A failed release never reopens admission: reads still refuse.
	if _, err := c.Borrow(); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("Borrow after failed release = %v, want ErrRetirementUnavailable", err)
	}
}

// TestRetirementReleaseRefusesAfterTerminalClose pins the API contract that
// succeeded only when THIS call performed the non-terminal release. If a
// terminal Close already consumed the session's single teardown pass, the
// release must error before any side effect rather than report a vacuous
// success over a terminally stopped tree.
func TestRetirementReleaseRefusesAfterTerminalClose(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root := newQueuePersistTestSession(t, dir)
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v %v", claim, err)
	}
	prepared, err := c.Prepare(context.Background(), claim)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Commit(claim); err != nil {
		t.Fatal(err)
	}
	if err := c.DrainReaders(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A terminal Close consumes the one teardown pass first.
	root.Close()
	before, err := os.ReadFile(root.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := root.ReleaseForRetirement(context.Background(), prepared); err == nil {
		t.Fatal("ReleaseForRetirement reported success after a terminal Close spent the teardown pass")
	}
	after, err := os.ReadFile(root.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("refused post-Close release still changed the transcript")
	}
	// The terminal Close did not touch the controller; the release must not
	// reopen admission or run a second teardown.
	if snap := c.Snapshot(); snap.Phase != "retiring" {
		t.Fatalf("phase after refused post-Close release = %q, want retiring", snap.Phase)
	}
}

// TestRetirementDeferredCloseAfterReleaseIsNoOp pins plan 803: closeOnce/terminal
// ownership must not let a later deferred Close execute a destructive second
// pass after a successful non-terminal release.
func TestRetirementDeferredCloseAfterReleaseIsNoOp(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root := newQueuePersistTestSession(t, dir)
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v %v", claim, err)
	}
	prepared, err := c.Prepare(context.Background(), claim)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Commit(claim); err != nil {
		t.Fatal(err)
	}
	if err := c.DrainReaders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := root.ReleaseForRetirement(context.Background(), prepared); err != nil {
		t.Fatalf("release: %v", err)
	}
	before, err := os.ReadFile(root.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	// A deferred Close must be a no-op: no terminal transcript evidence, no
	// phase change, no stop/disposal/unlock.
	root.Close()
	after, err := os.ReadFile(root.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("deferred Close after retirement ran a destructive second pass on the transcript")
	}
	if snap := c.Snapshot(); snap.Phase != "retiring" {
		t.Fatalf("phase after deferred Close = %q, want retiring", snap.Phase)
	}
}

func readFileOrEmpty(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	return data, err
}

// retirementPreservationFixture is a real-git root with a genuinely TWO-LEVEL
// delegate chain: the root creates an isolated delegate, and that delegate
// creates a second isolated delegate, each ending through the real
// communicate/result path. It carries one clean and one tracked-dirty occupied
// lane, a required scratch artifact per child environment, and captures the
// original durable records and git occupancy markers so both can be compared
// before and after a non-terminal retirement.
type retirementPreservationFixture struct {
	t              *testing.T
	repo           *wtRepo
	root           *Session
	controller     *RetirementController
	rootID         string
	delegateIDs    []string
	childIDs       []string
	childRuntimes  []*Session
	lanePaths      []string
	rootTranscript string
	primaryBefore  retirementPrimaryFiles
	laneBlocks     map[string]string
	laneHeads      []string
	laneStatuses   []string
}

func retirementFixtureConfig() SessionConfig {
	cfg := worktreeTestSessionConfig()
	cfg.MaxSubagentDepth = 2
	// The minimal worktree registry removes the `delegate` tool from children
	// (hasConfiguredDelegateCapability), which would make a genuine two-level
	// chain impossible. Use the full registry so the first delegate can create
	// the second through its real turn.
	cfg.testOnly.minimalWorktreeToolRegistry = false
	return cfg
}

// newRetirementWorktreeRepo builds a real one-commit git repo and a session
// rooted at it whose state dir is fixed AT CONSTRUCTION, so the session's
// transcript writer, delegate controller and task store all agree on one
// durable location (the plain wtRepo reassigns stateDir afterward, which leaves
// a delegate's attention path without an attached writer).
func newRetirementWorktreeRepo(t *testing.T) *wtRepo {
	t.Helper()
	root, err := filepath.EvalSymlinks(packageFixtureTempDir(t, "retirement-repo-*"))
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	copyWorktreeBaseRepo(t, root)
	_, head := worktreeBaseRepo(t)
	stateDir, err := filepath.EvalSymlinks(packageFixtureTempDir(t, "retirement-state-*"))
	if err != nil {
		t.Fatalf("EvalSymlinks state: %v", err)
	}
	cfg := retirementFixtureConfig()
	cfg.StateDir = stateDir
	s := newSession(t, withDir(root), withConfig(cfg))
	s.mu.Lock()
	s.worktree.SetGitVersionOK(true)
	s.mu.Unlock()
	return &wtRepo{s: s, mainRoot: root, stateDir: stateDir, head: head}
}

// newRetirementForeignSession builds an independent root on the same repo and
// state dir, for an intervening residue sweep by another session.
func newRetirementForeignSession(t *testing.T, repo *wtRepo) *Session {
	t.Helper()
	cfg := retirementFixtureConfig()
	cfg.StateDir = repo.stateDir
	s := newSession(t, withDir(repo.mainRoot), withConfig(cfg))
	s.mu.Lock()
	s.worktree.SetGitVersionOK(true)
	s.mu.Unlock()
	return s
}

func newRetirementPreservationFixture(t *testing.T) *retirementPreservationFixture {
	t.Helper()
	repo := newRetirementWorktreeRepo(t)
	root := repo.s
	root.client.Register(&retirementDelegateAdapter{name: "openai"})
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	f := &retirementPreservationFixture{t: t, repo: repo, root: root, controller: c, rootID: root.ID(), rootTranscript: root.TranscriptPath()}

	// Level 1: the root creates an isolated delegate.
	f.addIsolatedChild(root, "retirement-lane-one")
	// Level 2: the first delegate creates another isolated delegate from its own
	// real run, driven by a scripted provider that issues a real `delegate` tool
	// call routed by the structural request SessionID. This is what actually
	// reaches depth 2.
	root.client.Register(&nestedDelegateAdapter{
		name:             "openai",
		creatorSessionID: f.childIDs[0],
		nestedTask:       "retirement-lane-two",
	})
	outcome := (delegateRuntime{owner: root}).send(context.Background(), f.delegateIDs[0], "create a nested delegate", 0)
	if outcome.result.Err != nil {
		t.Fatalf("send nested-create to first delegate: %v", outcome.result.Err)
	}
	// Settle the first delegate's turn (and, transitively, the nested child's
	// result) through the real result path before restoring the base adapter.
	retirementSettleDelegate(t, root, delegateResult{DelegateID: f.delegateIDs[0], ChildSessionID: f.childIDs[0]})
	// Drain the nested result's notification through one more real root turn so
	// the tree reaches quiescence.
	if _, err := root.ProcessInput(context.Background(), "drain-nested-notification", nil); err != nil {
		t.Fatalf("drain nested notification: %v", err)
	}
	root.client.Register(&retirementDelegateAdapter{name: "openai"})
	secondID, secondChildID := f.nestedDelegateUnder(f.delegateIDs[0])
	if secondID == "" {
		t.Fatal("first delegate did not create a nested delegate")
	}
	f.recordIsolatedChild(secondID, secondChildID, "retirement-lane-two")
	// The nested delegate runs asynchronously: its terminal result, and the root
	// attention that result arms, can land AFTER the explicit drain above. Under
	// load that leaves a genuinely undelivered delegate notification pending, and
	// retirement then correctly refuses (a safety property of this branch). Settle
	// the whole tree through the production drain before capturing the live
	// reference, so retirement is attempted only once the tree is quiescent. This
	// is a real readiness condition -- DrainJobTree runs notification turns until
	// every job notification, delegate attention and running child has settled --
	// never a timing guess.
	awaitTreeQuiesced(t, root)
	// One clean and one tracked-dirty occupied lane.
	if err := os.WriteFile(filepath.Join(f.lanePaths[1], "README.md"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	f.laneBlocks = retirementLaneBlocks(t, repo.mainRoot)
	for i := range f.lanePaths {
		f.laneHeads = append(f.laneHeads, strings.TrimSpace(wtGit(t, f.lanePaths[i], "rev-parse", "HEAD")))
		f.laneStatuses = append(f.laneStatuses, wtGit(t, f.lanePaths[i], "status", "--porcelain=v1"))
	}
	f.primaryBefore = readRetirementPrimaryFiles(t, repo.stateDir)
	return f
}

// awaitTreeQuiesced settles the whole delegate tree through the production
// drain before any retirement attempt. DrainJobTree is the real readiness
// signal: it runs notification turns until no job notification, delegate
// attention, delegate delivery or running/finalizing/driving child remains, so
// a retirement that follows cannot be refused for work the tree had not yet
// surfaced when an ad-hoc drain returned. The deadline only bounds a genuinely
// wedged tree; a well-formed tree quiesces on its own.
func awaitTreeQuiesced(t *testing.T, root *Session) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := root.DrainJobTree(ctx); err != nil {
		t.Fatalf("settle delegate tree before retirement: %v", err)
	}
}

// nestedDelegateUnder returns the delegate whose descriptor names parentID as
// its parent (the real depth-2 identity the controller recorded).
func (f *retirementPreservationFixture) nestedDelegateUnder(parentID string) (delegateID, childSessionID string) {
	f.t.Helper()
	f.root.delegateController.mu.Lock()
	defer f.root.delegateController.mu.Unlock()
	for id, aggregate := range f.root.delegateController.durable {
		if aggregate.Descriptor.ParentDelegateID == parentID {
			return id, aggregate.Descriptor.ChildSessionID
		}
	}
	return "", ""
}

// nestedDelegateAdapter is a scripted provider. For exactly one creator child
// session it issues a real `delegate` tool call (worktree isolation) on that
// session's first turn, then ends; every other session ends through the real
// communicate/result path. Routing is by the structural Request.SessionID, never
// by prompt prose.
type nestedDelegateAdapter struct {
	fakeAdapter
	creatorSessionID string
	nestedTask       string
	mu               sync.Mutex
	issued           bool
}

func (a *nestedDelegateAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	if req.SessionID == a.creatorSessionID {
		a.mu.Lock()
		first := !a.issued
		a.issued = true
		a.mu.Unlock()
		if first {
			raw, err := json.Marshal(map[string]any{"prompt": a.nestedTask, "isolation": "worktree"})
			if err != nil {
				return llm.Response{}, err
			}
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "nested-create-" + a.nestedTask, Name: "delegate", Arguments: raw}), nil
		}
	}
	response := communicateWithDefaultOutput("nested-result")
	response.Provider, response.Model = a.name, req.Model
	return response, nil
}

// addIsolatedChild creates one isolated delegate under owner, settles it through
// the real result path, mints and pins a required scratch artifact through the
// child's own environment, and records the live lane/scratch/bytes.
func (f *retirementPreservationFixture) addIsolatedChild(owner *Session, task string) {
	f.t.Helper()
	result := owner.createDelegate(context.Background(), delegateArgs{Task: task, Isolation: "worktree"})
	if result.Err != nil {
		f.t.Fatalf("create isolated delegate %q: %v", task, result.Err)
	}
	retirementSettleDelegate(f.t, f.root, result)
	f.recordIsolatedChild(result.DelegateID, result.ChildSessionID, task)
}

// recordIsolatedChild records one already-created isolated child: it mints and
// pins a required scratch artifact through the child's own live environment and
// captures the lane/scratch/bytes from the live environment, never the manifest.
func (f *retirementPreservationFixture) recordIsolatedChild(delegateID, childSessionID, task string) {
	f.t.Helper()
	child := f.root.delegateController.residentDelegateRuntime(delegateID)
	if child == nil {
		f.t.Fatalf("delegate %q runtime missing", task)
	}
	childEnv, ok := child.env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		f.t.Fatalf("delegate %q has no local environment", task)
	}
	if childEnv.SessionScratchDir() == "" {
		if _, err := childEnv.ExecCommand(context.Background(), "true", 5000, childEnv.WorkingDirectory(), nil); err != nil {
			f.t.Fatalf("mint delegate %q scratch: %v", task, err)
		}
	}
	scratchDir := childEnv.SessionScratchDir()
	if scratchDir == "" {
		f.t.Fatalf("delegate %q minted no scratch", task)
	}
	f.t.Cleanup(func() { _ = os.RemoveAll(scratchDir) })
	f.delegateIDs = append(f.delegateIDs, delegateID)
	f.childIDs = append(f.childIDs, childSessionID)
	f.childRuntimes = append(f.childRuntimes, child)
	f.lanePaths = append(f.lanePaths, childEnv.WorkingDirectory())
}

// assertLanesUnchanged verifies every original occupancy marker, lane and
// tracked bytes is byte-identical to the captured live reference. label names
// the checkpoint in failure messages.
func (f *retirementPreservationFixture) assertLanesUnchanged(label string) {
	f.t.Helper()
	current := retirementLaneBlocks(f.t, f.repo.mainRoot)
	for i, lanePath := range f.lanePaths {
		want, ok := f.laneBlocks[lanePath]
		if !ok {
			f.t.Fatalf("no captured porcelain block for lane %q", lanePath)
		}
		got, present := current[lanePath]
		if !present {
			f.t.Fatalf("%s removed lane %q from the worktree registry", label, lanePath)
		}
		if got != want {
			f.t.Fatalf("%s changed lane %q occupancy marker:\nbefore:\n%s\nafter:\n%s", label, lanePath, want, got)
		}
		if !strings.Contains(got, "locked ") {
			f.t.Fatalf("%s left lane %q unlocked", label, lanePath)
		}
		if !f.repo.lanePresent(lanePath) {
			f.t.Fatalf("%s removed the required lane %q", label, lanePath)
		}
		if got := strings.TrimSpace(wtGit(f.t, lanePath, "rev-parse", "HEAD")); got != f.laneHeads[i] {
			f.t.Fatalf("%s changed lane %q HEAD: %q != %q", label, lanePath, got, f.laneHeads[i])
		}
		if got := wtGit(f.t, lanePath, "status", "--porcelain=v1"); got != f.laneStatuses[i] {
			f.t.Fatalf("%s changed lane %q status: %q != %q", label, lanePath, got, f.laneStatuses[i])
		}
	}
}

func retirementPorcelain(t *testing.T, mainRoot string) string {
	t.Helper()
	return wtGit(t, mainRoot, "worktree", "list", "--porcelain")
}

// retirementLaneBlocks returns each worktree's own porcelain block keyed by its
// exact path, so a comparison targets the original occupancy lanes without being
// perturbed by an unrelated main-checkout HEAD change or a seeded lane.
func retirementLaneBlocks(t *testing.T, mainRoot string) map[string]string {
	t.Helper()
	blocks := map[string]string{}
	for chunk := range strings.SplitSeq(retirementPorcelain(t, mainRoot), "\n\n") {
		trimmed := strings.TrimSpace(chunk)
		if trimmed == "" {
			continue
		}
		for line := range strings.SplitSeq(trimmed, "\n") {
			if path, ok := strings.CutPrefix(line, "worktree "); ok {
				blocks[strings.TrimSpace(path)] = trimmed
			}
		}
	}
	return blocks
}

// retire runs the exact preparation/commit/release sequence and requires the
// non-terminal release to succeed.
func (f *retirementPreservationFixture) retire() *RetirementPreparation {
	f.t.Helper()
	claim, state, err := f.controller.TryClaim(true)
	if err != nil || claim == nil {
		f.t.Fatalf("claim: %+v %v", state, err)
	}
	prepared, err := f.controller.Prepare(context.Background(), claim)
	if err != nil {
		f.t.Fatalf("prepare: %v", err)
	}
	if err := f.controller.Commit(claim); err != nil {
		f.t.Fatalf("commit: %v", err)
	}
	if err := f.controller.DrainReaders(context.Background()); err != nil {
		f.t.Fatalf("drain readers: %v", err)
	}
	if err := f.root.ReleaseForRetirement(context.Background(), prepared); err != nil {
		f.t.Fatalf("release: %v", err)
	}
	return prepared
}

// foreignSweep creates an independent root on the same repo and state dir and
// runs the real residue sweep, returning a real seeded foreign lane that the
// same pass must collect.
func (f *retirementPreservationFixture) foreignSweep() {
	f.t.Helper()
	// Seed an unlocked, merged foreign lane that the same pass must collect:
	// collection was not globally disabled.
	seedDelegateID, seedPath, _ := f.repo.seedForeignUnlockedLane(f.t)
	f.repo.commitAndFastForwardMerge(f.t, seedDelegateID, seedPath)
	f.repo.ageBeyondGrace(f.t, seedDelegateID)

	foreign := newRetirementForeignSession(f.t, f.repo)
	foreign.worktreeRuntime().RunLaneResidueSweep(context.Background(), foreign.residueSweepPolicy(), foreign.worktree.Seams.BeforeStrandedMarkerRelease)

	if f.repo.lanePresent(seedPath) {
		f.t.Error("the intervening foreign sweep did not collect a collectible foreign lane")
	}
	// The sweep must not have touched any original occupancy marker or lane.
	f.assertLanesUnchanged("foreign sweep")
}

// assertRestored restores a fresh root from the durable state and cold-sends to
// EVERY recorded delegate id, requiring each original lane, scratch path and
// artifact, and then re-verifies every git occupancy marker/registry entry.
func (f *retirementPreservationFixture) assertRestored() *Session {
	f.t.Helper()
	meta, err := schema.LoadSessionMeta(f.repo.stateDir, f.rootID)
	if err != nil {
		f.t.Fatalf("load root meta: %v", err)
	}
	client := llm.NewClient()
	client.Register(&retirementDelegateAdapter{name: "openai"})
	restored, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(f.repo.mainRoot), meta, RestoreSessionConfig{StateDir: f.repo.stateDir})
	if err != nil {
		f.t.Fatalf("restore root: %v", err)
	}
	if restored.ID() != f.rootID {
		f.t.Fatalf("restored another root: %s", restored.ID())
	}
	for i, delegateID := range f.delegateIDs {
		if i == 0 {
			// A direct delegate is cold-sent from the restored root.
			outcome := (delegateRuntime{owner: restored}).send(context.Background(), delegateID, "read-artifact", 0)
			if outcome.result.Err != nil {
				f.t.Fatalf("cold send to %s: %v", delegateID, outcome.result.Err)
			}
			// The send only launches the child's run. The next iteration
			// sends to this delegate again (as the nested child's parent),
			// which a run still completing refuses as target_busy.
			sub := restored.subagents.get(f.childIDs[i])
			if sub == nil {
				f.t.Fatalf("cold-sent delegate %s missing from the restored root", delegateID)
			}
			sub.mu.Lock()
			done := sub.done
			sub.mu.Unlock()
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				f.t.Fatalf("cold-sent delegate %s run did not finish", delegateID)
			}
		} else {
			// A descendant delegate is controllable only by its direct parent, so
			// it is cold-sent from the already-restored parent's own live turn.
			f.coldSendThroughParent(restored, i)
		}
		rchild := restored.delegateController.residentDelegateRuntime(delegateID)
		if rchild == nil {
			f.t.Fatalf("cold delegate %s was not restored", delegateID)
		}
		rchildEnv, ok := rchild.env.(*execenv.LocalExecutionEnvironment)
		if !ok {
			f.t.Fatalf("restored child %s has no local environment", delegateID)
		}
		if got := filepath.Clean(rchildEnv.WorkingDirectory()); got != filepath.Clean(f.lanePaths[i]) {
			f.t.Fatalf("restored child %s lane = %q, want original %q", delegateID, got, f.lanePaths[i])
		}
	}
	// The restored tree must re-adopt every recorded lane marker unchanged.
	f.assertLanesUnchanged("cold restore")
	return restored
}

// coldSendThroughParent reconstructs the i-th (nested) delegate by driving its
// direct parent's real turn: the scripted adapter has the parent issue a
// delegate_send with a blocking wait, which cold-restores the child through the
// real send path.
func (f *retirementPreservationFixture) coldSendThroughParent(restored *Session, i int) {
	f.t.Helper()
	parentID := f.delegateIDs[i-1]
	senderChildID := f.childIDs[i-1]
	if restored.delegateController.residentDelegateRuntime(parentID) == nil {
		f.t.Fatalf("parent delegate %s was not restored before its child", parentID)
	}
	restored.client.Register(&nestedSendAdapter{
		name:             "openai",
		senderSessionID:  senderChildID,
		targetDelegateID: f.delegateIDs[i],
	})
	outcome := (delegateRuntime{owner: restored}).send(context.Background(), parentID, "resolve-nested-child", 0)
	if outcome.result.Err != nil {
		f.t.Fatalf("start parent %s turn: %v", parentID, outcome.result.Err)
	}
	sub := restored.subagents.get(senderChildID)
	if sub == nil {
		f.t.Fatalf("parent subagent %s missing", senderChildID)
	}
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		f.t.Fatal("parent delegate turn did not finish")
	}
	if _, err := restored.ProcessInput(context.Background(), "settle-nested-restore", nil); err != nil {
		f.t.Fatalf("settle nested restore: %v", err)
	}
	restored.client.Register(&retirementDelegateAdapter{name: "openai"})
}

// nestedSendAdapter is a scripted provider that has exactly one sender child
// issue a blocking delegate_send to a target delegate on its first turn, then
// ends. Routing is by the structural Request.SessionID.
type nestedSendAdapter struct {
	fakeAdapter
	senderSessionID  string
	targetDelegateID string
	mu               sync.Mutex
	issued           bool
}

func (a *nestedSendAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	if req.SessionID == a.senderSessionID {
		a.mu.Lock()
		first := !a.issued
		a.issued = true
		a.mu.Unlock()
		if first {
			raw, err := json.Marshal(map[string]any{"to": a.targetDelegateID, "content": "read-nested-artifact", "max_wait_ms": 30000})
			if err != nil {
				return llm.Response{}, err
			}
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "nested-send", Name: "delegate_send", Arguments: raw}), nil
		}
	}
	response := communicateWithDefaultOutput("nested-send-result")
	response.Provider, response.Model = a.name, req.Model
	return response, nil
}

// TestRetirementPreservationNestedColdRestore is the real-git end-to-end proof:
// a root with a genuinely two-level delegate chain (one clean and one
// tracked-dirty occupied lane, a required scratch artifact per child) retires
// non-terminally, an intervening foreign sweep leaves every original occupancy
// marker intact, and a fresh root cold-sends to BOTH delegates which resolve
// their original lanes and artifacts.
func TestRetirementPreservationNestedColdRestore(t *testing.T) {
	f := newRetirementPreservationFixture(t)
	if len(f.delegateIDs) != 2 || len(f.lanePaths) != 2 {
		t.Fatalf("fixture depth = %d delegates / %d lanes, want a two-level chain", len(f.delegateIDs), len(f.lanePaths))
	}
	if parent := f.root.delegateController.durable[f.delegateIDs[1]].Descriptor.ParentDelegateID; parent != f.delegateIDs[0] {
		t.Fatalf("second delegate parent = %q, want first delegate %q (not a nested chain)", parent, f.delegateIDs[0])
	}
	if f.laneStatuses[1] == "" {
		t.Fatal("second occupied lane must be tracked-dirty")
	}
	if f.laneStatuses[0] != "" {
		t.Fatal("first occupied lane must be clean")
	}
	f.retire()

	// The durable git occupancy markers are unchanged by retirement.
	f.assertLanesUnchanged("retirement")
	// Release appended no terminal transcript evidence.
	if got, err := os.ReadFile(f.rootTranscript); err != nil || len(got) == 0 {
		t.Fatalf("root transcript unreadable: %v", err)
	}
	before := f.primaryBefore
	after := readRetirementPrimaryFiles(t, f.repo.stateDir)
	for name, want := range before {
		if strings.HasSuffix(name, ".lock") {
			continue
		}
		got, ok := after[name]
		if !ok {
			t.Fatalf("primary record %q disappeared across retirement", name)
		}
		// A meta.json may take a legitimate final save (work time, usage); its
		// IDENTITY must be preserved instead of its exact bytes.
		if strings.HasSuffix(name, ".meta.json") {
			continue
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("primary record %q changed across retirement", name)
		}
	}
	// A newly created primary record would be a durable stop/cancel/watch-drop/
	// disposal event written to a new file. Only the tolerated writes the plan
	// sanctions (a final .meta.json save, the scratch manifest revision bump, and
	// process-local lock/temp files) may appear.
	for name := range after {
		if _, existed := before[name]; existed {
			continue
		}
		if toleratedRetirementPrimaryAddition(name) {
			continue
		}
		t.Fatalf("retirement created a new primary record %q", name)
	}
	// No terminal session state may be persisted: the root and every child
	// metadata still names the same session.
	rootMeta, err := schema.LoadSessionMeta(f.repo.stateDir, f.rootID)
	if err != nil {
		t.Fatalf("root meta after retirement: %v", err)
	}
	if rootMeta.ID != f.rootID {
		t.Fatalf("root meta after retirement = %+v", rootMeta)
	}
	for _, childID := range f.childIDs {
		childMeta, err := schema.LoadSessionMeta(f.repo.stateDir, childID)
		if err != nil {
			t.Fatalf("child %s meta after retirement: %v", childID, err)
		}
		if childMeta.ID != childID {
			t.Fatalf("child meta id = %q, want %q", childMeta.ID, childID)
		}
	}

	f.foreignSweep()

	restored := f.assertRestored()
	restored.Close()
}

// TestRetirementTreeSettleDrainsPendingRootAttention is the deterministic
// regression for the load-dependent nested-cold-restore flake. A delegate
// completion arms a durable, undelivered root delegate attention; while it is
// pending the retirement safety property correctly refuses. The fixture must
// therefore settle the whole tree through the production drain before
// retiring. This test builds a real delegate, lets it finish WITHOUT draining
// its result, requires the armed attention to be observable, then requires the
// settle step to drain it and leave retirement claimable. It fails if the
// settle step is absent or a no-op.
func TestRetirementTreeSettleDrainsPendingRootAttention(t *testing.T) {
	repo := newRetirementWorktreeRepo(t)
	root := repo.s
	t.Cleanup(func() { root.Close() })
	root.client.Register(&retirementDelegateAdapter{name: "openai"})
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	result := root.createDelegate(context.Background(), delegateArgs{Task: "late-root-attention"})
	if result.Err != nil {
		t.Fatalf("create delegate: %v", result.Err)
	}
	sub := root.subagents.get(result.ChildSessionID)
	if sub == nil {
		t.Fatal("created delegate missing from the manager")
	}
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	// Wait for the runner only: no ProcessInput drain, so the completion's root
	// attention stays genuinely undelivered -- the state the flake retired in.
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("delegate runner did not finish")
	}
	// done does not cover the namer the child's first turn launched; the
	// root's emitters stay unjoined so nothing drains the root attention.
	joinRetirementTreeEmitters(sub.sess)
	deadline := time.Now().Add(10 * time.Second)
	for !root.hasPendingRootDelegateAttention() {
		if time.Now().After(deadline) {
			t.Fatal("fixture: the delegate completion armed no pending root attention to drain")
		}
		time.Sleep(time.Millisecond)
	}
	// The safety property holds while the attention is pending: retirement
	// refuses rather than discarding an undelivered delegate notification.
	if _, state, err := c.TryClaim(true); err != nil || !hasRetirementBlocker(state.Blockers, "notification") {
		t.Fatalf("claim with pending root attention = %+v %v, want a notification refusal", state, err)
	}
	// The production readiness path drains the tree, after which retirement is
	// claimable.
	awaitTreeQuiesced(t, root)
	if root.hasPendingRootDelegateAttention() {
		t.Fatal("tree settle left the root delegate attention pending")
	}
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim after tree settle = %+v %v, want a claim", state, err)
	}
	c.Abort(claim, "")
}

// toleratedRetirementPrimaryAddition reports whether name is a legitimate
// addition the plan sanctions: process-local lock/temp files, the root scratch
// manifest (whose revision bumps on adoption), and executed ATIF output.
func toleratedRetirementPrimaryAddition(name string) bool {
	if strings.HasSuffix(name, ".lock") || strings.Contains(name, ".tmp-") {
		return true
	}
	if strings.HasPrefix(filepath.ToSlash(name), "scratch-retention/") {
		return true
	}
	return false
}

// TestRetirementForeignSweepPreservesOccupiedLanes is the plan's sweep-scoped
// proof on the same fixture: an intervening foreign root's real residue sweep
// preserves the retired root's occupied clean and dirty lanes while still
// collecting an independently seeded collectible foreign lane.
func TestRetirementForeignSweepPreservesOccupiedLanes(t *testing.T) {
	f := newRetirementPreservationFixture(t)
	if f.laneStatuses[1] == "" {
		t.Fatal("second occupied lane must be tracked-dirty")
	}
	f.retire()
	f.assertLanesUnchanged("retirement")

	f.foreignSweep()
	for _, id := range f.delegateIDs {
		if !f.repo.branchExists(t, id) {
			t.Fatalf("foreign sweep deleted the occupied lane branch %s", id)
		}
	}
	restored := f.assertRestored()
	restored.Close()
}

// TestRetirementConcurrentReleaseOnlyOneProceeds is the regression test for the
// unsynchronized one-use release guard. Concurrent ReleaseForRetirement calls
// for the same committed preparation must win teardown exactly once; run under
// -race so the detector observes the guard access.
func TestRetirementConcurrentReleaseOnlyOneProceeds(t *testing.T) {
	dir := t.TempDir()
	root := newQueuePersistTestSession(t, dir)
	defer root.Close()
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v %v", claim, err)
	}
	prepared, err := c.Prepare(context.Background(), claim)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Commit(claim); err != nil {
		t.Fatal(err)
	}
	if err := c.DrainReaders(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Count every caller that actually enters the teardown path. The fault point
	// runs after the one-use guard is claimed, so it distinguishes "proceeded"
	// from "refused" without changing teardown behavior.
	var entered atomic.Int32
	defer setRetirementReleaseFault(func(point string) error {
		if point == "before_release" {
			entered.Add(1)
		}
		return nil
	})()

	const callers = 8
	results := make([]error, callers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i] = root.ReleaseForRetirement(context.Background(), prepared)
		}(i)
	}
	close(start)
	wg.Wait()

	if got := entered.Load(); got != 1 {
		t.Fatalf("%d callers entered teardown, want exactly 1 (release results=%v)", got, results)
	}
	successes := 0
	for _, result := range results {
		if result == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("%d callers reported release success, want exactly 1 (results=%v)", successes, results)
	}
}

// TestRetirementReleaseFaultSeamIsRaceFree is the regression for the
// retirement-release fault seam being an unsynchronized package global read on
// a production path and written by tests. The release path can run on a
// goroutine outliving the test that set the seam, so a plain read racing a
// plain write is a data race under the Go memory model; this repository runs
// -race. Driving the production reader concurrently with writers must be
// race-free.
func TestRetirementReleaseFaultSeamIsRaceFree(t *testing.T) {
	defer setRetirementReleaseFault(nil)()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 1000 {
			setRetirementReleaseFault(func(string) error { return nil })
		}
	}()
	go func() {
		defer wg.Done()
		for range 1000 {
			_ = retirementReleaseFailure("race-probe")
		}
	}()
	wg.Wait()
}

// TestRetirementClaimsTeardownBeforeChildRelease proves retirement reserves the
// session's single teardown pass before releasing any child runtime. A terminal
// Close racing the boundary must never find the pass still free after children
// were already released; the reservation point must precede every child_release.
func TestRetirementClaimsTeardownBeforeChildRelease(t *testing.T) {
	f := newRetirementPreservationFixture(t)
	if len(f.childIDs) == 0 {
		t.Fatal("fixture produced no resident children to release")
	}
	claim, state, err := f.controller.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %+v %v", state, err)
	}
	prepared, err := f.controller.Prepare(context.Background(), claim)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if err := f.controller.Commit(claim); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := f.controller.DrainReaders(context.Background()); err != nil {
		t.Fatalf("drain readers: %v", err)
	}

	var order []string
	defer setRetirementReleaseFault(func(point string) error {
		if point == "teardown_claimed" || point == "child_release" {
			order = append(order, point)
		}
		return nil
	})()

	if err := f.root.ReleaseForRetirement(context.Background(), prepared); err != nil {
		t.Fatalf("release: %v", err)
	}
	if len(order) == 0 || order[0] != "teardown_claimed" {
		t.Fatalf("retirement did not claim the teardown pass before releasing children; order=%v", order)
	}
	childReleases := 0
	claimIndex := -1
	for i, point := range order {
		switch point {
		case "teardown_claimed":
			claimIndex = i
		case "child_release":
			childReleases++
		}
	}
	if childReleases == 0 {
		t.Fatalf("fixture released no child runtime; order=%v", order)
	}
	if claimIndex != 0 {
		t.Fatalf("teardown claim was not the first recorded step; order=%v", order)
	}
}

// ── Retirement admission ─────────────────────────────────────────────────────

func TestRetirementAcceptedStartBlocksBeforeRunnerWake(t *testing.T) {
	t.Parallel()
	testRetirementPendingStart(t, false)
}

func TestRetirementClaimedStartBlocksBeforeTurn(t *testing.T) {
	t.Parallel()
	testRetirementPendingStart(t, true)
}

// Removing pending/claimed durable input from the predicate would allow a
// process retirement to strand input before its runner has executed anything.
func testRetirementPendingStart(t *testing.T, claimFirst bool) {
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	p := appwire.TurnStartParams{ClientMutationID: "retirement-start-race", Input: []appwire.InputItem{{Type: "text", Text: "opaque-input"}}}
	response, err := root.AcceptClientMutationStart(p)
	if err != nil {
		t.Fatal(err)
	}
	if claimFirst {
		claimed, ok, err := root.claimClientMutationStart()
		if err != nil || !ok || claimed.StableTurnID != response.Turn.ID {
			t.Fatalf("claim: %#v %v %v", claimed, ok, err)
		}
	}
	claim, snapshot, err := c.TryClaim(true)
	if err != nil {
		t.Fatal(err)
	}
	if claim != nil {
		t.Fatal("retired accepted or claimed input before runner wake")
	}
	if !slices.ContainsFunc(snapshot.Blockers, func(b RetirementBlocker) bool { return b.Category == "input" && b.SessionID == root.ID() }) {
		t.Fatalf("missing input blocker: %+v", snapshot)
	}
	replay, err := root.AcceptClientMutationStart(p)
	if err != nil {
		t.Fatal(err)
	}
	if response.Receipt.Disposition != appwire.MutationDispositionApplied || replay.Receipt.Disposition != appwire.MutationDispositionReplayed || response.Turn.ID == "" || replay.Turn.ID != response.Turn.ID || response.Receipt.TurnID != response.Turn.ID || replay.Receipt.TurnID != response.Turn.ID || response.Receipt.ProjectionState != appwire.MutationProjectionPending || replay.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("wrong acceptance/replay identity or receipt: %#v %#v", response, replay)
	}
	journal := root.clientMutations.Snapshot()
	pending := journal.PendingExecutions[p.ClientMutationID]
	wantAccepted := uint64(0)
	if claimFirst {
		wantAccepted = 1
	}
	if pending.TurnID != response.Turn.ID || !reflect.DeepEqual(pending.Input, p.Input) || len(journal.PendingExecutions) != 1 || journal.AcceptedTurns != wantAccepted {
		t.Fatalf("replay duplicated or changed input: %#v", journal)
	}
}

func retirementRefusalRoot(t *testing.T) (*Session, *RetirementController) {
	t.Helper()
	root := newQueuePersistTestSession(t, t.TempDir())
	t.Cleanup(root.Close)
	// Persist real rejected history so refusal must preserve an existing primary
	// journal, not merely leave an absent file absent.
	_, err := root.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{ClientMutationID: "seed-rejected", Index: 0})
	if err == nil {
		t.Fatal("expected empty queue rejection")
	}
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	claim, snapshot, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v %+v", err, snapshot)
	}
	return root, c
}

func TestRetirementClaimFirstPreservesOriginalJournal(t *testing.T) {
	t.Parallel()
	input := []appwire.InputItem{{Type: "text", Text: "opaque-input"}}
	cases := []struct {
		name   string
		effect func(*Session) error
	}{
		{"start", func(s *Session) error {
			_, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "refused-start", Input: input})
			return err
		}},
		{"queue", func(s *Session) error {
			_, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "refused-queue", Input: input})
			return err
		}},
		{"steer", func(s *Session) error {
			_, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "refused-steer", Input: input})
			return err
		}},
		{"drain", func(s *Session) error {
			_, err := s.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{ClientMutationID: "refused-drain", Input: input})
			return err
		}},
		{"promote", func(s *Session) error {
			_, err := s.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: "refused-promote"})
			return err
		}},
		{"cancel", func(s *Session) error {
			_, err := s.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{ClientMutationID: "refused-cancel"})
			return err
		}},
		{"interrupt", func(s *Session) error {
			_, err := s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "refused-interrupt"}, func() { t.Error("refused interrupt invoked callback") })
			return err
		}},
		{"pre-turn-claim", func(s *Session) error {
			_, ok, err := s.claimClientMutationStart()
			if ok {
				t.Error("refused claim returned work")
			}
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := retirementRefusalRoot(t)
			before := root.clientMutations.Snapshot()
			path := mutationstore.FilePath(root.stateDir, root.ID())
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.effect(root); !errors.Is(err, ErrRetirementUnavailable) {
				t.Errorf("effect error = %v, want retirement unavailable", err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(original, after) {
				t.Error("refused effect changed original journal bytes")
			}
			if !reflect.DeepEqual(before, root.clientMutations.Snapshot()) {
				t.Error("refused effect changed journal snapshot")
			}
		})
	}
}

func TestRetirementEffectRefusalReportsError(t *testing.T) {
	t.Parallel()
	root, _ := retirementRefusalRoot(t)
	effects, ok := any(root).(interface {
		SetReasoningEffort(string) error
		Steer(string) error
	})
	if !ok {
		t.Fatal("reasoning and steering effects do not report lifecycle errors")
	}
	beforeEffort := root.cfg.ReasoningEffort
	beforeQueue := root.SteeringQueueSnapshot()
	if err := effects.SetReasoningEffort("high"); !errors.Is(err, ErrRetirementUnavailable) {
		t.Errorf("reasoning error: %v", err)
	}
	if err := effects.Steer("opaque-input"); !errors.Is(err, ErrRetirementUnavailable) {
		t.Errorf("steer error: %v", err)
	}
	if root.cfg.ReasoningEffort != beforeEffort || !reflect.DeepEqual(beforeQueue, root.SteeringQueueSnapshot()) {
		t.Fatal("refused effect changed session")
	}
}

func TestRetirementAdmissionDirectEffects(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		effect func(*Session) error
	}{
		{"model", func(s *Session) error { return s.SetModel("", "gpt-5.2") }},
		{"vision", func(s *Session) error { return s.SetVisionModel("off") }},
		{"compact", func(s *Session) error { return s.Compact(context.Background()) }},
		{"goal", func(s *Session) error { _, err := s.SetGoal(context.Background(), "opaque-goal"); return err }},
		{"enqueue", func(s *Session) error { return s.Enqueue(context.Background(), "opaque-input") }},
		{"enqueue-images", func(s *Session) error { return s.EnqueueWithImages(context.Background(), "opaque-input", nil) }},
		{"drain", func(s *Session) error { return s.DrainAsSteer(context.Background()) }},
		{"drain-input", func(s *Session) error { return s.DrainAsSteerWithInput(context.Background(), "opaque-input", nil) }},
		{"promote", func(s *Session) error { return s.PromoteQueuedAsSteer(context.Background(), 0, "") }},
		{"cancel", func(s *Session) error { _, _, err := s.CancelQueued(context.Background(), 0, ""); return err }},
		{"turn", func(s *Session) error {
			_, err := s.ProcessInput(context.Background(), "opaque-input", nil)
			return err
		}},
		{"steer-kind", func(s *Session) error { return s.steerKind("opaque-input", "") }},
		{"steer-task", func(s *Session) error { return s.steerTaskCompletion("opaque-input", nil) }},
		{"steer-provenance", func(s *Session) error { return s.steerWithProvenance("opaque-input", nil, "") }},
		{"steer-images", func(s *Session) error { return s.SteerWithImages("opaque-input", nil) }},
		{"steer-user", func(s *Session) error { return s.SteerFromUser("opaque-input") }},
		{"steer-user-images", func(s *Session) error { return s.SteerFromUserWithImages("opaque-input", nil) }},
		{"hook", func(s *Session) error { return s.deliverHookContext("opaque-input") }},
		{"fold", func(s *Session) error { return s.steerKindForFold("opaque-input", "", naming.UngatedFoldRevision) }},
		{"task-tool-dependency", func(s *Session) error { return newToolDeps(s).sendTaskCompletionSteering("opaque-input", nil) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := retirementRefusalRoot(t)
			before := root.clientMutations.Snapshot()
			if err := tc.effect(root); !errors.Is(err, ErrRetirementUnavailable) {
				t.Errorf("effect error = %v, want retirement unavailable", err)
			}
			if !reflect.DeepEqual(before, root.clientMutations.Snapshot()) {
				t.Error("direct effect changed durable journal")
			}
		})
	}
}

func TestRetirementAdmissionNotificationStaysPending(t *testing.T) {
	t.Parallel()
	root, _ := retirementRefusalRoot(t)
	if root.enqueueSystemNotification("opaque-notice") {
		t.Fatal("refused notification was acknowledged")
	}
	if len(root.SteeringQueueSnapshot()) != 0 {
		t.Fatal("refused notification enqueued")
	}
}

// The only substituted dependency is the OS filesystem. Every store serializer,
// validation, write, fsync, rename, projection and replay path remains real.
type retirementBarrierFS struct {
	afero.Fs
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
}
type retirementBarrierFile struct {
	afero.File
	fs *retirementBarrierFS
}

func (f *retirementBarrierFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := f.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &retirementBarrierFile{File: file, fs: f}, nil
}
func (f *retirementBarrierFile) Write(data []byte) (int, error) {
	f.fs.once.Do(func() { close(f.fs.entered); <-f.fs.resume })
	return f.File.Write(data)
}

func TestRetirementAdmissionFilesystemBarrier(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"start", "queue", "steer", "drain", "promote", "cancel", "interrupt", "pre-turn-claim"} {
		t.Run(name, func(t *testing.T) {
			root := newQueuePersistTestSession(t, t.TempDir())
			defer root.Close()
			input := []appwire.InputItem{{Type: "text", Text: "opaque-input"}}
			if name == "pre-turn-claim" || name == "interrupt" {
				if _, err := root.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "seed-start", Input: input}); err != nil {
					t.Fatal(err)
				}
			}
			if name == "promote" || name == "cancel" {
				if _, err := root.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "seed-queue", Input: input}); err != nil {
					t.Fatal(err)
				}
			}
			if err := root.ensureClientMutationStore(); err != nil {
				t.Fatal(err)
			}
			c, err := NewRetirementController(0, clock.Real())
			if err != nil {
				t.Fatal(err)
			}
			if err := c.AttachRoot(root); err != nil {
				t.Fatal(err)
			}
			var releaseOnce sync.Once
			fs := &retirementBarrierFS{Fs: afero.NewOsFs(), entered: make(chan struct{}), resume: make(chan struct{})}
			resume := func() { releaseOnce.Do(func() { close(fs.resume) }) }
			defer resume()
			barrierStore, err := mutationstore.New(fs, root.stateDir, root.id, mutationstore.Faults{})
			if err != nil {
				t.Fatal(err)
			}
			root.clientMutations = barrierStore
			effect := func() (any, error) {
				switch name {
				case "start":
					return root.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "barrier-start", Input: input})
				case "queue":
					return root.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "barrier-queue", Input: input})
				case "steer":
					return root.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "barrier-steer", Input: input})
				case "drain":
					return root.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{ClientMutationID: "barrier-drain", Input: input})
				case "promote":
					return root.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: "barrier-promote"})
				case "cancel":
					return root.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{ClientMutationID: "barrier-cancel"})
				case "interrupt":
					return root.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "barrier-interrupt"}, nil)
				case "pre-turn-claim":
					item, ok, err := root.claimClientMutationStart()
					if !ok && err == nil {
						return item, errors.New("no start claimed")
					}
					return item, err
				default:
					panic("unknown test case")
				}
			}
			type result struct {
				value any
				err   error
			}
			done := make(chan result, 1)
			go func() { v, err := effect(); done <- result{v, err} }()
			select {
			case <-fs.entered:
			case r := <-done:
				t.Fatalf("effect missed write barrier: %v", r.err)
			case <-time.After(5 * time.Second):
				t.Fatal("write barrier was not reached")
			}
			// The claim must return before the filesystem is released, not wait for I/O.
			claimDone := make(chan error, 1)
			go func() {
				claim, snapshot, err := c.TryClaim(true)
				if err == nil && (claim != nil || !slices.ContainsFunc(snapshot.Blockers, func(b RetirementBlocker) bool { return b.Category == "input" && b.SessionID == root.ID() })) {
					err = errors.New("write did not hold input admission")
				}
				claimDone <- err
			}()
			select {
			case err := <-claimDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("claim waited on mutation journal I/O")
			}
			resume()
			first := <-done
			if first.err != nil {
				t.Fatal(first.err)
			}
			store := root.clientMutations
			// Cold-load the primary file through the production loader, not a snapshot
			// copied from the writer. Restore normalization is deliberately retained.
			cold, err := newClientMutationStore(root.stateDir, root.ID())
			if err != nil {
				t.Fatal(err)
			}
			before := store.Snapshot()
			if name == "pre-turn-claim" {
				pending := before.PendingExecutions["seed-start"]
				if pending.ExecutionState != "claimed" || pending.TurnID == "" || !reflect.DeepEqual(pending.Input, input) {
					t.Fatalf("claim lost durable payload: %#v", pending)
				}
				if cold.Snapshot().PendingExecutions["seed-start"].TurnID != pending.TurnID {
					t.Fatal("cold load changed claimed identity")
				}
				root.clientMutations = cold
				replay, err := root.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "seed-start", Input: input})
				if err != nil || replay.Receipt.Disposition != appwire.MutationDispositionReplayed || replay.Receipt.ProjectionState != appwire.MutationProjectionPending || replay.Turn.ID != pending.TurnID || replay.Receipt.TurnID != pending.TurnID {
					t.Fatalf("cold pre-turn retry: %#v %v", replay, err)
				}
				if len(cold.Snapshot().Journal) != len(before.Journal) {
					t.Fatal("cold pre-turn retry duplicated intent")
				}
				return
			}
			root.clientMutations = cold
			replay, replayErr := effect()
			if replayErr != nil {
				t.Fatal(replayErr)
			}
			var accepted, replayed struct{ Receipt appwire.MutationReceipt }
			b, err := json.Marshal(first.value)
			if err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(b, &accepted); err != nil {
				t.Fatal(err)
			}
			b, err = json.Marshal(replay)
			if err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(b, &replayed); err != nil {
				t.Fatal(err)
			}
			if accepted.Receipt.Disposition != appwire.MutationDispositionApplied || replayed.Receipt.Disposition != appwire.MutationDispositionReplayed || accepted.Receipt.TurnID != replayed.Receipt.TurnID || !reflect.DeepEqual(accepted.Receipt.QueueEntryIDs, replayed.Receipt.QueueEntryIDs) {
				t.Fatalf("cold retry changed identity: %#v %#v", accepted, replayed)
			}
			if len(before.Journal) != len(cold.Snapshot().Journal) {
				t.Fatal("retry duplicated journal intent")
			}
		})
	}
}

func TestRetirementStartReplayExecutesOnce(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	entered, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(resume) }) }
	defer unblock()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		close(entered)
		<-resume
		return agenttest.FinalResponse("opaque-result")
	})
	root.client.Register(adapter)
	root.profile = withTestSessionNamer(root.client, root.profile)
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err = c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	params := appwire.TurnStartParams{ClientMutationID: "replay-executes-once", Input: []appwire.InputItem{{Type: "text", Text: "opaque-input"}}}
	accepted, err := root.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := root.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatal(err)
	}
	if accepted.Receipt.Disposition != appwire.MutationDispositionApplied || replay.Receipt.Disposition != appwire.MutationDispositionReplayed || accepted.Receipt.ProjectionState != appwire.MutationProjectionPending || replay.Receipt.ProjectionState != appwire.MutationProjectionPending || accepted.Turn.ID == "" || replay.Turn.ID != accepted.Turn.ID {
		t.Fatalf("pending acceptance/replay: %#v %#v", accepted, replay)
	}
	done := make(chan error, 1)
	go func() {
		_, ok, err := root.ProcessClientMutationStart(context.Background(), nil)
		if !ok && err == nil {
			err = errors.New("runner did not claim input")
		}
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("runner missed provider: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("provider not entered")
	}
	if claim, _, err := c.TryClaim(true); err != nil || claim != nil {
		t.Fatalf("active turn claimed: %v", err)
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	reflected, err := root.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatal(err)
	}
	if reflected.Receipt.Disposition != appwire.MutationDispositionReplayed || reflected.Receipt.ProjectionState != appwire.MutationProjectionReflected || reflected.Turn.ID != accepted.Turn.ID || reflected.Receipt.TurnID != accepted.Turn.ID {
		t.Fatalf("settled replay: %#v", reflected)
	}
	if _, ok, err := root.ProcessClientMutationStart(context.Background(), nil); err != nil || ok {
		t.Fatalf("replay reran: %v %v", ok, err)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("provider executions = %d, want one", got)
	}
	var users []schema.Turn
	root.mu.Lock()
	for _, turn := range root.history {
		if turn.Kind == schema.TurnUserInput {
			users = append(users, turn)
		}
	}
	root.mu.Unlock()
	if len(users) != 1 || users[0].ClientMutationID != params.ClientMutationID || users[0].StableTurnID != accepted.Turn.ID || users[0].Message.Text() != params.Input[0].Text {
		t.Fatalf("user input identity: %#v", users)
	}
	// Check the original primary transcript independently, not a reconstruction
	// from the in-memory history or the acceptance response.
	primary, err := os.ReadFile(root.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(primary), []byte("\n"))
	header, err := transcript.DecodeHeader(lines[0])
	if err != nil || header.SessionID != root.ID() {
		t.Fatalf("primary header: %#v %v", header, err)
	}
	var primaryUsers []schema.Turn
	for _, line := range lines[1:] {
		entry, err := transcript.DecodeEntry(line)
		if err != nil {
			t.Fatal(err)
		}
		if entry.Turn.Kind == schema.TurnUserInput {
			primaryUsers = append(primaryUsers, entry.Turn)
		}
	}
	if len(primaryUsers) != 1 || primaryUsers[0].ClientMutationID != params.ClientMutationID || primaryUsers[0].StableTurnID != accepted.Turn.ID || primaryUsers[0].Message.Text() != params.Input[0].Text {
		t.Fatalf("primary transcript user input identity: %#v", primaryUsers)
	}
	settled := root.clientMutations.Snapshot()
	if len(settled.PendingExecutions) != 0 || settled.AcceptedTurns != 1 || len(settled.Journal) != 1 {
		t.Fatalf("settlement did not retain one executed intent: %#v", settled)
	}
	if claim, snapshot, err := retirementClaimAfterFirstTurn(root, c); err != nil || claim == nil {
		t.Fatalf("terminal history blocked retirement: %v %+v", err, snapshot)
	}
}

func TestRetirementClaimFirstPrivateInputHandoffs(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"queue-claim", "steering-carrier-claim", "turn-owned-steer"} {
		t.Run(name, func(t *testing.T) {
			root, _ := retirementRefusalRoot(t)
			before := root.clientMutations.Snapshot()
			path := mutationstore.FilePath(root.stateDir, root.ID())
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			drainRetirementTestEvents(root)
			switch name {
			case "queue-claim":
				if got := root.popQueueHead(); got.ClientMutationID != "" {
					t.Fatal("refused queue claim returned input")
				}
			case "steering-carrier-claim":
				if _, ok := root.claimSteeringCarrierTurn(); ok {
					t.Fatal("refused carrier claimed")
				}
			case "turn-owned-steer":
				if root.trySteerTurnOwnedMessage(steeringMessage{Text: "opaque-input"}, admission.NewTurnOwner()) {
					t.Fatal("refused turn-owned steering appended")
				}
			}
			if name == "queue-claim" || name == "steering-carrier-claim" {
				if !slices.Contains(drainRetirementTestEvents(root), events.EventWarning) {
					t.Error("refused private claim did not report admission failure")
				}
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(original, after) || !reflect.DeepEqual(before, root.clientMutations.Snapshot()) || len(root.SteeringQueueSnapshot()) != 0 {
				t.Fatal("refused private handoff changed input")
			}
		})
	}
}

func drainRetirementTestEvents(root *Session) []events.EventKind {
	var kinds []events.EventKind
	for {
		select {
		case ev := <-root.Events():
			kinds = append(kinds, ev.Kind)
		default:
			return kinds
		}
	}
}

func TestRetirementAdmissionEnqueue(t *testing.T) {
	t.Parallel()
	root, _ := retirementRefusalRoot(t)
	if err := root.Enqueue(t.Context(), "opaque-queued"); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("Enqueue error: %v", err)
	}
	if got := root.queueDepth(); got != 0 {
		t.Fatalf("refused enqueue changed queue depth to %d", got)
	}
}

func TestRetirementAcceptedQueuedInputBlocks(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	if err := root.Enqueue(t.Context(), "opaque-queued"); err != nil {
		t.Fatal(err)
	}
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err = c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	claim, snapshot, err := c.TryClaim(true)
	if err != nil || claim != nil || !slices.ContainsFunc(snapshot.Blockers, func(b RetirementBlocker) bool { return b.Category == "input" && b.SessionID == root.ID() }) {
		t.Fatalf("accepted queued input lost blocker: %v %+v", err, snapshot)
	}
}

func TestRetirementReasoningPersistenceError(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	root.cfg.testOnly.metaFS = afero.NewReadOnlyFs(afero.NewOsFs())
	if err := root.SetReasoningEffort("high"); err == nil {
		t.Fatal("reasoning setter hid metadata persistence failure")
	}
	if root.ReasoningEffort() != "high" {
		t.Fatal("setter must report save failure after mutation")
	}
}

// The serve loop probes for a runnable durable start after every message it
// processes, including right after the turn that just settled. A probe that
// finds nothing to run is not admitted work: it must leave the settled instant,
// and so the idle deadline, where the settlement put it. Counting it as work
// restarted the interval at whenever the probe happened to run, which under
// load was after virtual time had already moved on.
func TestRetirementIdleStartProbeKeepsInterval(t *testing.T) {
	t.Parallel()
	root, c, settled := newSettledRetirementRoot(t)
	if _, processed, err := root.ProcessClientMutationStart(context.Background(), nil); err != nil || processed {
		t.Fatalf("idle probe = processed %v, err %v; want nothing to run", processed, err)
	}
	if got := c.Snapshot().EligibleSince; !got.Equal(settled) {
		t.Fatalf("idle probe moved the settled instant from %v to %v; it is not admitted work", settled, got)
	}
}

// A queued-input wake that finds no queued message and no user steering is the
// same kind of no-op as an idle start probe: it must not restart the idle
// interval either. Wakes are unconditional and coalesce, so one can arrive
// after the work it was sent for has already run.
func TestRetirementIdleQueuedInputWakeKeepsInterval(t *testing.T) {
	t.Parallel()
	root, c, settled := newSettledRetirementRoot(t)
	if _, processed, err := root.ProcessPendingUserInput(context.Background(), nil); err != nil || processed {
		t.Fatalf("idle wake = processed %v, err %v; want nothing to run", processed, err)
	}
	if got := c.Snapshot().EligibleSince; !got.Equal(settled) {
		t.Fatalf("idle wake moved the settled instant from %v to %v; it is not admitted work", settled, got)
	}
}

// User steering that a wake cannot carry -- parked by a failed attempt, or held
// by a Stop -- makes the wake a no-op just as an empty queue does, so it must
// not restart the idle interval either. The steer is a real durable one that a
// wake would carry but for the block, so each case fails if its own gate goes.
func TestRetirementUncarriableSteeringWakeKeepsInterval(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		block func(t *testing.T, root *Session)
	}{
		{"parked", func(_ *testing.T, root *Session) { root.parkSteering() }},
		{"held", func(t *testing.T, root *Session) {
			if err := root.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
				snapshot.SteeringHeld = true
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, c, _ := newSettledRetirementRoot(t)
			if _, err := root.AcceptClientMutationSteer(appwire.TurnSteerParams{
				ClientMutationID: "retirement-uncarriable-steer",
				Input:            []appwire.InputItem{{Type: "text", Text: "opaque-steer"}},
			}); err != nil {
				t.Fatal(err)
			}
			if !root.hasPendingUserInputToRun() {
				t.Fatal("an accepted idle steer is not work for a wake; the block below would prove nothing")
			}
			tc.block(t, root)
			// Accepting the steer was admitted work; settle again after it.
			settled := settleRetirement(c)
			if _, processed, err := root.ProcessPendingUserInput(context.Background(), nil); err != nil || processed {
				t.Fatalf("wake = processed %v, err %v; want the steer left for the user", processed, err)
			}
			if got := c.Snapshot().EligibleSince; !got.Equal(settled) {
				t.Fatalf("wake moved the settled instant from %v to %v; it ran nothing", settled, got)
			}
		})
	}
}

// newSettledRetirementRoot returns an idle root with its client mutation store
// open, attached to a controller whose settled instant is already recorded, so
// the call under test is the only thing that can move it.
func newSettledRetirementRoot(t *testing.T) (*Session, *RetirementController, time.Time) {
	t.Helper()
	root := newQueuePersistTestSession(t, t.TempDir())
	t.Cleanup(root.Close)
	if err := root.ensureClientMutationStore(); err != nil {
		t.Fatal(err)
	}
	clk := agenttest.NewFakeClock()
	c, err := NewRetirementController(time.Hour, clk)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	return root, c, settleRetirement(c)
}

// settleRetirement records the controller's settled instant through Run's
// first evaluation, and returns it.
func settleRetirement(c *RetirementController) time.Time {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.Run(ctx, func(context.Context, *RetirementClaim) error { return nil }, nil)
	}()
	deadline := time.Now().Add(10 * time.Second)
	var settled time.Time
	for time.Now().Before(deadline) {
		if settled = c.Snapshot().EligibleSince; !settled.IsZero() {
			break
		}
		runtime.Gosched()
	}
	cancel()
	<-done
	if settled.IsZero() {
		panic("settleRetirement: Run did not establish EligibleSince")
	}
	return settled
}

// residencyWakeRig is one session under a retirement controller, with both
// input wakes recorded. The wakes fire synchronously inside the controller
// call that reopens admission, so a test reads them with no wait at all:
// their presence or absence is the assertion, and a missing wake fails on the
// first read rather than after a timeout.
type residencyWakeRig struct {
	root *Session
	c    *RetirementController
	woke chan struct{}
}

func newResidencyWakeRig(t *testing.T, adapter *fakeAdapter) *residencyWakeRig {
	t.Helper()
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(adapter)
	// The session namer runs on its own goroutine and, with no cheap model
	// configured, names with the session model -- which is the adapter this
	// test scripts. It would take the one scripted turn and leave the real
	// turn answering with bare text, intermittently and only under load. The
	// namer gets its own provider so the script is the turn's alone.
	root, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir, testOnly: sharingHostProbe(testConfig{})})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(root.Close)
	if err := root.ensureClientMutationStore(); err != nil {
		t.Fatal(err)
	}
	c, err := NewRetirementController(time.Hour, agenttest.NewFakeClock())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	settleRetirement(c)
	rig := &residencyWakeRig{root: root, c: c, woke: make(chan struct{}, 8)}
	root.SetPendingUserInputWakeFunc(rig.record)
	root.SetClientMutationStartWakeFunc(rig.record)
	return rig
}

func (r *residencyWakeRig) record() {
	select {
	case r.woke <- struct{}{}:
	default:
	}
}

// drain forgets the wakes acceptance already sent, so the next assertion sees
// only what the transition under test owes.
func (r *residencyWakeRig) drain() {
	for {
		select {
		case <-r.woke:
		default:
			return
		}
	}
}

// refuseClaim drives the refusal a non-resident phase produces over this
// session's own admitted work, and returns the snapshot it presented.
func (r *residencyWakeRig) refuseClaim(t *testing.T) RetirementSnapshot {
	t.Helper()
	claim, snap, err := r.c.TryManualClaim(context.Background())
	if claim != nil || err != nil {
		t.Fatalf("TryManualClaim = claim %v, err %v; want the refusal this work owes", claim, err)
	}
	if snap.Phase != "resident" {
		t.Fatalf("phase after the refusal = %q, want resident", snap.Phase)
	}
	return snap
}

// TestResidencyReturnWakesRunnableQueuedInput pins the queued-input half.
//
// beginRetirementMutation refuses every lease while the controller's phase is
// not resident, so the serve loop's queued-input probe can find runnable
// durable input and still have its claim refused. The refusal returns the
// controller to resident, and that return is what makes the input claimable
// again. Nothing observed it on the input path: Changed notifies only Run, and
// the client already holds its Applied receipt, so no later accept arrives to
// send a wake.
//
// The test supplies no wake of its own. It asserts the session's own wake
// fired for the transition, then relays that wake, which is the serve loop's
// response.
func TestResidencyReturnWakesRunnableQueuedInput(t *testing.T) {
	t.Parallel()
	rig := newResidencyWakeRig(t, newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "the queued message ran") }))
	if _, err := rig.root.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "residency-return-queue",
		Input:            clientMutationInput("run me when residency returns", nil, nil),
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	if !rig.root.hasPendingUserInputToRun() {
		t.Fatal("the probe reports nothing runnable, so the refusal below would prove nothing")
	}
	rig.drain()

	rig.refuseClaim(t)

	if !rig.root.hasPendingUserInputToRun() {
		t.Fatal("the refused claim consumed the work; the wake below would prove nothing")
	}
	select {
	case <-rig.woke:
	default:
		t.Fatal("no wake followed the return to resident: the queued input is durably accepted, runnable, and nothing will look again")
	}

	// The wake is what the serve loop answers.
	if _, ran, err := rig.root.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput after the wake = ran %v, err %v; want the queued message to run", ran, err)
	}
}

// TestResidencyReturnWakesRunnableClientMutationStart pins the start half.
// A pending start takes the same admission lease (ProcessClientMutationStart)
// and is the same retirement evidence (PendingExecutions), so the same refusal
// strands it -- and hasPendingUserInputToRun does not report a start, so the
// queued-input wake alone would leave it durably accepted and unrun.
func TestResidencyReturnWakesRunnableClientMutationStart(t *testing.T) {
	t.Parallel()
	rig := newResidencyWakeRig(t, newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "the accepted start ran") }))
	response, err := rig.root.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "residency-return-start",
		Input:            clientMutationInput("run me when residency returns", nil, nil),
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if _, runnable := rig.root.runnableClientMutationStartTurnID(); !runnable {
		t.Fatal("the start is not runnable, so the refusal below would prove nothing")
	}
	rig.drain()

	rig.refuseClaim(t)

	if _, runnable := rig.root.runnableClientMutationStartTurnID(); !runnable {
		t.Fatal("the refused claim consumed the start; the wake below would prove nothing")
	}
	select {
	case <-rig.woke:
	default:
		t.Fatal("no wake followed the return to resident: the start is durably accepted, runnable, and nothing will look again")
	}

	// The wake is what the serve loop answers.
	claimed := ""
	_, ran, err := rig.root.ProcessClientMutationStart(context.Background(), func(turnID string, phase ClientMutationStartPhase) {
		if phase == ClientMutationStartClaimed {
			claimed = turnID
		}
	})
	if err != nil || !ran || claimed != response.Turn.ID {
		t.Fatalf("ProcessClientMutationStart after the wake = claimed %q ran %v err %v; want %q to run", claimed, ran, err, response.Turn.ID)
	}
}

// TestResidencyReturnOnAnIdleSessionWakesNothing pins the gate through Abort,
// the other return to resident: a retire with no accepted work must not kick
// the input paths, or every idle interval would send a wake that finds
// nothing.
func TestResidencyReturnOnAnIdleSessionWakesNothing(t *testing.T) {
	t.Parallel()
	rig := newResidencyWakeRig(t, &fakeAdapter{name: "openai"})
	if rig.root.hasPendingUserInputToRun() {
		t.Fatal("the idle session reports runnable work")
	}
	if _, runnable := rig.root.runnableClientMutationStartTurnID(); runnable {
		t.Fatal("the idle session has a runnable start")
	}
	rig.drain()

	// A settled session is claimable outright -- there is no work for the
	// evidence to refuse over -- so the return under test is the Abort that
	// abandons it.
	claim, snap, err := rig.c.TryManualClaim(context.Background())
	if claim == nil || err != nil {
		t.Fatalf("TryManualClaim on a settled session = claim %v, err %v; want the claim", claim, err)
	}
	if snap.Phase != "preparing" {
		t.Fatalf("phase while claimed = %q, want preparing", snap.Phase)
	}
	if err := rig.c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatalf("Abort: %v", err)
	}

	select {
	case <-rig.woke:
		t.Fatal("an idle session's return to resident sent a wake, so the gate does not hold")
	default:
	}
}

// retirementPrepareFixture builds a root session with an attached controller and
// returns both, plus the claim a manual TryClaim produced.
func retirementPrepareFixture(t *testing.T) (*Session, *RetirementController, *RetirementClaim) {
	t.Helper()
	root := newQueuePersistTestSession(t, t.TempDir())
	t.Cleanup(func() { root.Close() })
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	claim, state, err := c.TryClaim(true)
	if err != nil {
		t.Fatalf("TryClaim: %v", err)
	}
	if claim == nil {
		t.Fatalf("fixture was not claimable: %+v", state)
	}
	return root, c, claim
}

// TestRetirementPreparationCorruptTranscriptStaysResident is the plan's Step 1
// primary-file failure case: the real transcript file is replaced with garbage,
// preparation must refuse it, the session stays resident, and admission reopens.
func TestRetirementPreparationCorruptTranscriptStaysResident(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	path := root.TranscriptPath()
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not-json\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.WriteFile(path, original, 0600); err != nil {
			t.Error(err)
		}
	})
	claim, state, err := c.TryClaim(true)
	if err != nil {
		t.Fatal(err)
	}
	// Either the evidence read or preparation must refuse the corrupt original.
	if claim != nil {
		if _, err := c.Prepare(context.Background(), claim); err == nil {
			t.Fatal("preparation accepted corrupt original transcript")
		}
		if err := c.Abort(claim, "prepare_failed"); err != nil {
			t.Fatal(err)
		}
	} else if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "persistence"
	}) {
		t.Fatalf("corruption lacked persistence diagnostic: %+v", state)
	}
	if got := c.Snapshot().Phase; got != "resident" {
		t.Fatalf("phase = %s", got)
	}
	release, err := c.BeginMutation(root.ID(), "input")
	if err != nil {
		t.Fatalf("preparation failure closed admission: %v", err)
	}
	release()
}

// TestRetirementPreparationMetadataWriteFailureStaysResident forces the
// metadata write through SessionConfig.testOnly.metaFS to fail; preparation
// must surface the persistence error instead of succeeding.
func TestRetirementPreparationMetadataWriteFailureStaysResident(t *testing.T) {
	t.Parallel()
	root, c, claim := retirementPrepareFixture(t)
	root.cfg.testOnly.metaFS = afero.NewReadOnlyFs(afero.NewMemMapFs())
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted a failed metadata write")
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
	if got := c.Snapshot().Phase; got != "resident" {
		t.Fatalf("phase = %s", got)
	}
}

// TestRetirementPreparationCorruptMutationStaysResident replaces the committed
// client-mutation snapshot with malformed JSON; readiness reads the primary
// file, so preparation must refuse it.
func TestRetirementPreparationCorruptMutationStaysResident(t *testing.T) {
	root, c, claim := retirementPrepareFixture(t)
	path := mutationstore.FilePath(root.stateDir, root.id)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if original == nil {
			_ = os.Remove(path)
			return
		}
		if err := os.WriteFile(path, original, 0o600); err != nil {
			t.Error(err)
		}
	})
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted a corrupt client mutation snapshot")
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
}

// TestRetirementPreparationMissingStateDirStaysResident proves a session with
// no durable state cannot be validated as reconstructible.
func TestRetirementPreparationMissingStateDirStaysResident(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	root, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer root.Close()
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("TryClaim: claim=%v err=%v", claim, err)
	}
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted a session without a state directory")
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
}

// TestRetirementPreparationStaleClaimRefused proves Prepare requires the exact
// live preparation and never manufactures one from an aborted claim.
func TestRetirementPreparationStaleClaimRefused(t *testing.T) {
	t.Parallel()
	_, c, claim := retirementPrepareFixture(t)
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted an aborted claim")
	}
	if _, err := c.Prepare(context.Background(), nil); err == nil {
		t.Fatal("preparation accepted a nil claim")
	}
}

// TestRetirementPreparationCorruptTaskStoreStaysResident proves preparation
// finishes/flushes the session's durable task store and surfaces a corrupt
// primary task file as a persistence failure rather than a warning.
func TestRetirementPreparationCorruptTaskStoreStaysResident(t *testing.T) {
	root, c, claim := retirementPrepareFixture(t)
	path := filepath.Join(root.stateDir, "tasks", root.id+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted a corrupt task store")
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
	if got := c.Snapshot().Phase; got != "resident" {
		t.Fatalf("phase = %s", got)
	}
}

// TestRetirementPreparationCapturesOccupiedLane proves preparation carries the
// occupied managed lane's identity and lock ownership, verified against the
// live lock, rather than only refusing a bad lane in tree evidence.
func TestRetirementPreparationCapturesOccupiedLane(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create lane: %v", err)
	}
	lanePath := res["path"].(string)
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(r.s); err != nil {
		t.Fatal(err)
	}
	claim, state, err := c.TryClaim(true)
	if err != nil {
		t.Fatalf("TryClaim: %v", err)
	}
	if claim == nil {
		t.Fatalf("lane fixture was not claimable: %+v", state)
	}
	prep, err := c.Prepare(context.Background(), claim)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if len(prep.lanes) != 1 {
		t.Fatalf("preparation lanes = %+v, want the occupied lane", prep.lanes)
	}
	lane := prep.lanes[0]
	if lane.sessionID != r.s.id || lane.path != lanePath || lane.branch == "" || lane.owner == "" {
		t.Fatalf("lane evidence = %+v (want session %q path %q with branch and owner)", lane, r.s.id, lanePath)
	}
}

// TestRetirementPreparationFailureEmitsNoTerminalEventOrClose proves plan 572's
// requirement that a preparation failure leaves the session resident: no
// session-end event is emitted and the job and delegate stores stay open.
func TestRetirementPreparationFailureEmitsNoTerminalEventOrClose(t *testing.T) {
	t.Parallel()
	root, c, claim := retirementPrepareFixture(t)
	evs, mu, _ := collectEvents(root)
	path := root.TranscriptPath()
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.WriteFile(path, original, 0o600) })
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted a corrupt transcript")
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := root.jobManager.listing().ListPage(jobview.Filter{IncludeNested: true}); err != nil {
		t.Fatalf("preparation failure closed the job store: %v", err)
	}
	if _, err := root.delegateController.store.Load(); err != nil {
		t.Fatalf("preparation failure closed the delegate store: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, ev := range *evs {
		if ev.Kind == events.EventSessionEnd {
			t.Fatalf("preparation failure emitted a session-end event: %+v", ev)
		}
	}
	if root.state == SessionClosed {
		t.Fatal("preparation failure closed the session")
	}
}

// TestRetirementPreparationWrongOwnerLaneStaysResident exercises the lane
// verification error branches: a foreign-locked and an unlocked occupied lane
// both refuse preparation.
func TestRetirementPreparationWrongOwnerLaneStaysResident(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, r *scriptedLaneRepo, lanePath string)
		want   string
	}{
		{name: "foreign owner", mutate: func(t *testing.T, r *scriptedLaneRepo, lanePath string) {
			r.setLaneLock(t, lanePath, "foreign-owner-marker")
		}, want: "another owner"},
		{name: "unlocked", mutate: func(t *testing.T, r *scriptedLaneRepo, lanePath string) {
			r.unlockLane(t, lanePath)
		}, want: "not locked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sr := newScriptedLaneRepo(t)
			r := sr.wt()
			res, err := r.create(t, map[string]any{"name": "lane"})
			if err != nil {
				t.Fatalf("create lane: %v", err)
			}
			lanePath := res["path"].(string)
			tc.mutate(t, sr, lanePath)
			c, err := NewRetirementController(0, clock.Real())
			if err != nil {
				t.Fatal(err)
			}
			if err := c.AttachRoot(r.s); err != nil {
				t.Fatal(err)
			}
			claim, state, err := c.TryClaim(true)
			if err != nil || claim == nil {
				t.Fatalf("lane fixture not claimable: %+v %v", state, err)
			}
			if _, err := c.Prepare(context.Background(), claim); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Prepare error = %v, want %q", err, tc.want)
			}
			if err := c.Abort(claim, "prepare_failed"); err != nil {
				t.Fatal(err)
			}
			if got := c.Snapshot().Phase; got != "resident" {
				t.Fatalf("phase = %s", got)
			}
		})
	}
}

// TestRetirementPreparationMissingChildTranscriptStaysResident exercises a
// missing child transcript through Prepare, not only the TryClaim predicate.
func TestRetirementPreparationMissingChildTranscriptStaysResident(t *testing.T) {
	t.Parallel()
	root, _, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("idle delegate not claimable: %+v %v", state, err)
	}
	child := root.delegateController.residentDelegateRuntime(d.DelegateID)
	if child == nil {
		t.Fatal("resident delegate missing")
	}
	if err := os.Remove(child.TranscriptPath()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted a missing child transcript")
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
}

// TestRetirementPreparationMalformedDescriptorStaysResident exercises a
// corrupt durable delegate descriptor through Prepare's strict store readiness.
func TestRetirementPreparationMalformedDescriptorStaysResident(t *testing.T) {
	t.Parallel()
	root, _, c := newRetirementDelegateController(t)
	defer root.Close()
	_ = retirementIdleDelegate(t, root)
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("idle delegate not claimable: %+v %v", state, err)
	}
	journal := filepath.Join(jobsDir(root.stateDir, root.id), "delegates.jsonl")
	original, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, []byte("{not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.WriteFile(journal, original, 0o600) })
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted a malformed delegate descriptor log")
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
}

// TestRetirementPreparationUnreadableColdEvidenceStaysResident exercises a cold
// delegate whose reconstruction evidence cannot be read, through Prepare.
func TestRetirementPreparationUnreadableColdEvidenceStaysResident(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("idle delegate not claimable: %+v %v", state, err)
	}
	tree.mu.Lock()
	if live := tree.live[d.DelegateID]; live != nil {
		live.runtime = nil
	}
	tree.mu.Unlock()
	jobs := filepath.Join(jobsDir(root.stateDir, d.ChildSessionID), "jobs.jsonl")
	if err := os.Remove(jobs); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted unreadable cold reconstruction evidence")
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
}

type idleRetirementRoot struct{}

func (idleRetirementRoot) AttachRetirementController(*retirement.Controller) bool { return true }
func (idleRetirementRoot) NonBlockingRetirementEvidence(bool) []RetirementBlocker { return nil }
func (idleRetirementRoot) FenceAndReadRetirementEvidence(*RetirementClaim) ([]RetirementBlocker, error) {
	return nil, nil
}
func (idleRetirementRoot) ClearRetirementFence(*RetirementClaim) {}
func (idleRetirementRoot) WakeRunnableInputAfterResidency()      {}

// newRetiringRetirementController returns a controller in the retiring phase
// (admission closed) through the real AttachRoot -> TryClaim -> Commit path.
func newRetiringRetirementController(t *testing.T) *RetirementController {
	t.Helper()
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.retirementController.AttachRoot(idleRetirementRoot{}); err != nil {
		t.Fatal(err)
	}
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("TryClaim = %v, %v", claim, err)
	}
	if err := c.Commit(claim); err != nil {
		t.Fatal(err)
	}
	return c
}

func hasRetirementBlocker(blockers []RetirementBlocker, category string) bool {
	return slices.ContainsFunc(blockers, func(b RetirementBlocker) bool { return b.Category == category })
}

func hasRetirementBlockerFor(blockers []RetirementBlocker, category, sessionID string) bool {
	return slices.ContainsFunc(blockers, func(b RetirementBlocker) bool { return b.Category == category && b.SessionID == sessionID })
}

func TestRetirementSettledBlockerIsNotReportedAsCurrent(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	c := retirementEvidenceController(t, root)

	root.mu.Lock()
	root.inbox.ReflectClientInput([]queuedInput{{ID: "held", Text: "held input"}})
	root.mu.Unlock()

	claim, state, err := c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("queued input did not refuse the claim: claim=%v err=%v state=%+v", claim, err, state)
	}
	if !hasRetirementBlocker(state.Blockers, "input") {
		t.Fatalf("refusal lost the queued-input blocker: %+v", state)
	}

	root.mu.Lock()
	root.inbox.ReflectClientInput(nil)
	root.mu.Unlock()

	if snap := c.Snapshot(); hasRetirementBlocker(snap.Blockers, "input") {
		t.Fatalf("settled input blocker still reported as current: %+v", snap.Blockers)
	}
}

func TestRetirementEarlyReturnDoesNotPresentResolvedBlocker(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	c := retirementEvidenceController(t, root)

	root.mu.Lock()
	root.inbox.ReflectClientInput([]queuedInput{{ID: "held", Text: "held input"}})
	root.mu.Unlock()
	claim, state, err := c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("queued input did not refuse the claim: claim=%v err=%v state=%+v", claim, err, state)
	}
	if !hasRetirementBlocker(state.Blockers, "input") {
		t.Fatalf("refusal lost the queued-input blocker: %+v", state)
	}

	root.mu.Lock()
	root.inbox.ReflectClientInput(nil)
	root.mu.Unlock()

	release, err := c.BeginMutation(root.ID(), "turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	_, snapshot, err := c.TryClaim(true)
	if err != nil {
		t.Fatalf("early-return claim: %v", err)
	}
	if hasRetirementBlocker(snapshot.Blockers, "input") {
		t.Fatalf("early return re-presented a resolved obligation: %+v", snapshot.Blockers)
	}
	if !hasRetirementBlocker(snapshot.Blockers, "turn") {
		t.Fatalf("early return dropped the live obligation: %+v", snapshot.Blockers)
	}
}

func TestRetirementEarlyReturnDoesNotLeakPreviousRootRefusal(t *testing.T) {
	t.Parallel()
	first := newQueuePersistTestSession(t, t.TempDir())
	defer first.Close()
	c := retirementEvidenceController(t, first)

	first.mu.Lock()
	first.inbox.ReflectClientInput([]queuedInput{{ID: "held", Text: "held input"}})
	first.mu.Unlock()
	claim, state, err := c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("queued input did not refuse the claim: claim=%v err=%v state=%+v", claim, err, state)
	}
	if !hasRetirementBlocker(state.Blockers, "input") {
		t.Fatalf("refusal lost the queued-input blocker: %+v", state)
	}

	second := newQueuePersistTestSession(t, t.TempDir())
	defer second.Close()
	if err := c.AttachRoot(second); err != nil {
		t.Fatal(err)
	}

	release, err := c.BeginMutation(second.ID(), "turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	_, snapshot, err := c.TryClaim(true)
	if err != nil {
		t.Fatalf("early-return claim: %v", err)
	}
	if hasRetirementBlocker(snapshot.Blockers, "input") {
		t.Fatalf("previous root's refusal leaked into the new root: %+v", snapshot.Blockers)
	}
	if !hasRetirementBlocker(snapshot.Blockers, "turn") {
		t.Fatalf("new root's live obligation missing: %+v", snapshot.Blockers)
	}
	for _, blocker := range snapshot.Blockers {
		if blocker.SessionID == first.ID() {
			t.Fatalf("snapshot presents an obligation owned by the previous root: %+v", snapshot.Blockers)
		}
	}
}

func TestRetirementEarlyReturnReportsFreshNonLeaseObligation(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	c := retirementEvidenceController(t, root)

	release, err := c.BeginMutation(root.ID(), "turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	root.mu.Lock()
	root.inbox.ReflectClientInput([]queuedInput{{ID: "held", Text: "held input"}})
	root.mu.Unlock()

	claim, snapshot, err := c.TryClaim(true)
	if err != nil {
		t.Fatalf("early-return claim: %v", err)
	}
	if claim != nil {
		t.Fatalf("early return admitted a claim: %+v", snapshot)
	}
	if !hasRetirementBlockerFor(snapshot.Blockers, "input", root.ID()) {
		t.Fatalf("early return dropped the fresh non-lease obligation: %+v", snapshot.Blockers)
	}
	if !hasRetirementBlockerFor(snapshot.Blockers, "turn", root.ID()) {
		t.Fatalf("early return dropped the live lease: %+v", snapshot.Blockers)
	}
}

func TestRetirementNonBlockingEvidenceFailsClosedOnOwnerContention(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()

	release, err := c.BeginMutation(root.ID(), "turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	tree.mu.Lock()
	_, snapshot, err := c.TryClaim(true)
	tree.mu.Unlock()
	if err != nil {
		t.Fatalf("early-return claim: %v", err)
	}
	if !hasRetirementBlockerFor(snapshot.Blockers, "delegate", root.ID()) {
		t.Fatalf("owner contention reported the tree clear: %+v", snapshot.Blockers)
	}
	for _, blocker := range snapshot.Blockers {
		if blocker.Category == "delegate" && blocker.DelegateID != "" {
			t.Fatalf("placeholder named a delegate it never read: %+v", snapshot.Blockers)
		}
	}
}

type retirementAckClock struct {
	*agenttest.FakeClock
	mu      sync.Mutex
	arms    chan time.Duration
	disarms chan struct{}
	timers  []*retirementAckTimer
}

func newRetirementAckClock() *retirementAckClock {
	return &retirementAckClock{
		FakeClock: agenttest.NewFakeClock(),
		arms:      make(chan time.Duration, 32),
		disarms:   make(chan struct{}, 32),
	}
}

func (c *retirementAckClock) NewTimer(d time.Duration) clock.Timer {
	tm := &retirementAckTimer{clk: c, c: make(chan time.Time, 1)}
	c.mu.Lock()
	c.timers = append(c.timers, tm)
	c.mu.Unlock()
	c.arms <- d
	return tm
}

func (c *retirementAckClock) fire(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	if len(c.timers) == 0 {
		c.mu.Unlock()
		t.Fatal("fire with no timer created")
	}
	tm := c.timers[len(c.timers)-1]
	c.mu.Unlock()
	select {
	case tm.c <- c.Now():
	case <-time.After(10 * time.Second):
		t.Fatal("timer channel never drained; Run is not selecting on it")
	}
}

func (c *retirementAckClock) awaitArm(t *testing.T) time.Duration {
	t.Helper()
	select {
	case d := <-c.arms:
		return d
	case <-time.After(10 * time.Second):
		t.Fatal("no timer arm observed")
		return 0
	}
}

type retirementAckTimer struct {
	clk *retirementAckClock
	c   chan time.Time
}

func (t *retirementAckTimer) C() <-chan time.Time        { return t.c }
func (t *retirementAckTimer) Reset(d time.Duration) bool { t.clk.arms <- d; return true }
func (t *retirementAckTimer) Stop() bool                 { t.clk.disarms <- struct{}{}; return true }

type retirementRunHarness struct {
	ctrl  *RetirementController
	calls chan *RetirementClaim
	done  chan error
}

func startRetirementRun(t *testing.T, ctrl *RetirementController, consume func(context.Context, *RetirementClaim) error) *retirementRunHarness {
	t.Helper()
	h := &retirementRunHarness{
		ctrl:  ctrl,
		calls: make(chan *RetirementClaim, 8),
		done:  make(chan error, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		h.done <- ctrl.Run(ctx, func(runCtx context.Context, claim *RetirementClaim) error {
			h.calls <- claim
			return consume(runCtx, claim)
		}, nil)
	}()
	return h
}

func (h *retirementRunHarness) awaitCall(t *testing.T) *RetirementClaim {
	t.Helper()
	select {
	case c := <-h.calls:
		return c
	case <-time.After(10 * time.Second):
		t.Fatal("retire consumer not called")
		return nil
	}
}

func (h *retirementRunHarness) awaitPhase(t *testing.T, phase string) {
	t.Helper()
	testwait.Until(t, "retirement phase "+phase, func() bool {
		return h.ctrl.Snapshot().Phase == phase
	})
}

func commitClaim(ctrl *RetirementController) func(context.Context, *RetirementClaim) error {
	return func(ctx context.Context, claim *RetirementClaim) error {
		if _, err := ctrl.Prepare(ctx, claim); err != nil {
			_ = ctrl.Abort(claim, "prepare_failed")
			return err
		}
		return ctrl.Commit(claim)
	}
}

func TestRetirementTimerPreparationFailureRearmsFreshInterval(t *testing.T) {
	t.Parallel()
	clk := newRetirementAckClock()
	ctrl, err := NewRetirementController(time.Hour, clk)
	if err != nil {
		t.Fatalf("NewRetirementController: %v", err)
	}
	calls := 0
	consume := func(runCtx context.Context, claim *RetirementClaim) error {
		calls++
		if calls == 1 {
			canceled, cancel := context.WithCancel(context.Background())
			cancel()
			if _, err := ctrl.Prepare(canceled, claim); err == nil {
				t.Errorf("Prepare with a canceled context must fail")
			}
			if err := ctrl.Abort(claim, "prepare_failed"); err != nil {
				t.Errorf("Abort: %v", err)
			}
			return errors.New("prepare failed")
		}
		if _, err := ctrl.Prepare(runCtx, claim); err != nil {
			return err
		}
		return ctrl.Commit(claim)
	}
	h := startRetirementRun(t, ctrl, consume)
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	clk.Advance(time.Hour)
	clk.fire(t)
	h.awaitCall(t)
	if d := clk.awaitArm(t); d != time.Hour {
		t.Fatalf("re-arm after preparation failure = %v, want a fresh full 1h interval", d)
	}
	if got := h.ctrl.Snapshot().Failure; got != "prepare_failed" {
		t.Fatalf("failure = %q, want prepare_failed recorded", got)
	}

	clk.Advance(time.Hour)
	clk.fire(t)
	h.awaitCall(t)
	h.awaitPhase(t, "retiring")
	if calls != 2 {
		t.Fatalf("consumer calls = %d, want 2", calls)
	}
}

func TestRetirementExternalClaimFencesEvidence(t *testing.T) {
	t.Parallel()
	c, _ := newAckRetirementController(t)
	blocked := []RetirementBlocker{{Category: "turn"}}
	if err := c.AttachExternalRoot(nil, func() []RetirementBlocker {
		if _, err := c.BeginMutation("", "input"); !errors.Is(err, ErrRetirementUnavailable) {
			t.Fatalf("mutation during evidence: %v", err)
		}
		return blocked
	}); err != nil {
		t.Fatal(err)
	}
	if snapshot := c.Snapshot(); len(snapshot.Blockers) != 0 {
		t.Fatalf("snapshot before claim: %+v", snapshot)
	}
	if claim, snapshot, err := c.TryClaim(true); err != nil || claim != nil || !reflect.DeepEqual(snapshot.Blockers, blocked) {
		t.Fatalf("blocked claim = %p, %+v, %v", claim, snapshot, err)
	}
	blocked = nil
	release, err := c.BeginMutation("", "input")
	if err != nil {
		t.Fatal(err)
	}
	if claim, _, err := c.TryClaim(true); err != nil || claim != nil {
		t.Fatalf("claim during mutation = %p, %v", claim, err)
	}
	release()
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("idle claim = %p, %v", claim, err)
	}
	if _, err := c.Prepare(t.Context(), claim); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("native preparation of a sessionless claim: %v", err)
	}
	if err := c.Abort(claim, ""); err != nil {
		t.Fatal(err)
	}
	if err := c.Commit(claim); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("commit after abort: %v", err)
	}
}

func TestRetirementExternalClaimIncludesSessionEvidence(t *testing.T) {
	t.Parallel()
	c, _ := newAckRetirementController(t)
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	root.getOrCreateGoalStore().Set("finish the job", time.Now())
	if err := c.AttachExternalRoot(root, func() []RetirementBlocker {
		return []RetirementBlocker{{Category: "turn", SessionID: root.ID()}}
	}); err != nil {
		t.Fatal(err)
	}
	want := []RetirementBlocker{{Category: "autonomous", SessionID: root.ID()}, {Category: "turn", SessionID: root.ID()}}
	if claim, snapshot, err := c.TryClaim(true); err != nil || claim != nil || !reflect.DeepEqual(snapshot.Blockers, want) {
		t.Fatalf("combined evidence = %p, %+v, %v", claim, snapshot, err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	if claim, snapshot, err := c.TryClaim(true); err != nil || claim != nil || !reflect.DeepEqual(snapshot.Blockers, want[:1]) {
		t.Fatalf("native evidence = %p, %+v, %v", claim, snapshot, err)
	}
}

func newAckRetirementController(t *testing.T) (*RetirementController, *retirementAckClock) {
	t.Helper()
	clk := newRetirementAckClock()
	ctrl, err := NewRetirementController(time.Hour, clk)
	if err != nil {
		t.Fatalf("NewRetirementController: %v", err)
	}
	return ctrl, clk
}

func TestRetirementTimerCommitsExternalClaimWithoutSession(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckRetirementController(t)
	h := startRetirementRun(t, ctrl, func(_ context.Context, claim *RetirementClaim) error {
		return ctrl.Commit(claim)
	})
	if err := ctrl.AttachExternalRoot(nil, func() []RetirementBlocker { return nil }); err != nil {
		t.Fatal(err)
	}
	if d := clk.awaitArm(t); d != time.Hour {
		t.Fatalf("first arm = %v", d)
	}
	clk.Advance(time.Hour)
	clk.fire(t)
	h.awaitCall(t)
	h.awaitPhase(t, "retiring")
}

// ── Autonomous attention retry overlap and staleness ─────────────────────────

type retirementAttentionAdapter struct {
	retirementDelegateAdapter
	fail    atomic.Bool
	settled atomic.Int32
}

func (a *retirementAttentionAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	a.mu.Unlock()
	if a.fail.Load() {
		return llm.Response{}, context.Canceled
	}
	a.settled.Add(1)
	return a.retirementDelegateAdapter.Complete(ctx, req)
}

// A real delegate result creates root attention. A failed provider turn arms
// the actual retry, whose wake can outlive successful receipt consumption.
func TestRetirementAutonomousAttentionRetryWake(t *testing.T) {
	t.Parallel()
	for _, attachBefore := range []bool{true, false} {
		t.Run(fmt.Sprintf("attached-first=%t", attachBefore), func(t *testing.T) {
			retirementAttentionRetryWake(t, attachBefore)
		})
	}
}

func retirementAttentionRetryWake(t *testing.T, attachBefore bool) {
	t.Helper()
	clk := agenttest.NewFakeClock()
	adapter := &retirementAttentionAdapter{name: "openai"}
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk, MaxSubagentDepth: 1}), withAdapter(adapter))
	var c *RetirementController
	if attachBefore {
		c = retirementEvidenceController(t, root)
	}
	d := root.createDelegate(context.Background(), delegateArgs{Task: "original attention retry source"})
	if d.Err != nil {
		t.Fatal(d.Err)
	}
	sub := root.subagents.get(d.ChildSessionID)
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	retirementAwait(t, done)
	// done does not cover the namer the child's first turn launched.
	joinRetirementTreeEmitters(sub.sess)
	path := transcriptPath(root.stateDir, root.id)
	original, err := attentionfold.Read(path, root.id)
	if err != nil || len(original.PendingIDs()) != 1 {
		t.Fatalf("actual delegate result did not create original attention: %+v %v", original.PendingIDs(), err)
	}
	id := original.PendingIDs()[0]
	adapter.fail.Store(true)
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); !errors.Is(err, context.Canceled) {
		t.Fatalf("provider failure = %v", err)
	}
	adapter.fail.Store(false)
	root.attentionMu.Lock()
	active := root.rootAttentionRetry.Active()
	root.attentionMu.Unlock()
	if !active {
		t.Fatal("failed original attention turn did not arm retry")
	}
	entered, resume := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	root.SetNotifyFunc(func() {
		if armed.CompareAndSwap(true, false) {
			close(entered)
			<-resume
		}
	})
	defer func() { close(resume); clk.Drain(); root.SetNotifyFunc(nil) }()
	armed.Store(true)
	clk.Advance(backoff.InitialDelay)
	retirementAwait(t, entered)
	if c == nil {
		c = retirementEvidenceController(t, root)
	}
	pendingClaim, pendingState, pendingErr := c.TryClaim(true)
	if pendingClaim != nil {
		if err := c.Abort(pendingClaim, ""); err != nil {
			t.Fatal(err)
		}
	}
	if pendingErr != nil || pendingClaim != nil {
		t.Fatalf("original pending attention escaped: %+v %v", pendingState, pendingErr)
	}
	preserved, err := attentionfold.Read(path, root.id)
	if err != nil || !reflect.DeepEqual(preserved, original) {
		t.Fatalf("refused claim changed original pending source: %v", err)
	}
	beforeCalls := adapter.settled.Load()
	beforeRequests := len(adapter.Requests())
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatal(err)
	}
	settled, err := attentionfold.Read(path, root.id)
	if err != nil || !reflect.DeepEqual(settled.Content[id], original.Content[id]) || settled.Resolutions[id] != attentionfold.Consumed || len(settled.PendingIDs()) != 0 || adapter.settled.Load() <= beforeCalls || !requestsContain(adapter.Requests()[beforeRequests:], original.Content[id].Text()) {
		t.Fatalf("original source did not reach provider and settle: %v %+v", err, settled.Resolutions)
	}
	claim, state, claimErr := c.TryClaim(true)
	if claim != nil {
		if err := c.Abort(claim, ""); err != nil {
			t.Fatal(err)
		}
	}
	if claimErr != nil || claim != nil {
		t.Fatalf("unsettled original attention wake escaped: %+v %v", state, claimErr)
	}
	resume <- struct{}{}
	clk.Drain()
	assertRetirementEvidenceEligible(t, c)
}

func TestRetirementAutonomousAttentionRetryOverlap(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	adapter := &retirementAttentionAdapter{name: "openai"}
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk, MaxSubagentDepth: 1}), withAdapter(adapter))
	entered := []chan struct{}{make(chan struct{}), make(chan struct{})}
	resume := []chan struct{}{make(chan struct{}), make(chan struct{})}
	defer func() {
		for _, ch := range resume {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
		clk.Drain()
	}()
	// Pause each root attention retry callback in place. The seam fires inside
	// scheduleRootAttentionRetryLocked's callback, right after it takes ownership
	// (beginAttentionCallback succeeded, so the outstanding callback already
	// projects a notification blocker), so the pause belongs to that callback by
	// construction. It replaces a notify hook gated on root.attentionCallbacks,
	// which identified a counter value rather than the caller: a foreign wake
	// landing between the retry's increment and its own notify matched the same
	// count and could still steal the pause, letting the retry run unpaused and
	// the later blocker check find no notification evidence (#1879's "missing
	// notification evidence").
	var gate atomic.Int32
	root.cfg.testOnly.rootAttentionRetryCallback = func() {
		if selected := gate.Swap(0); selected != 0 {
			close(entered[selected-1])
			<-resume[selected-1]
		}
	}
	var c *RetirementController
	for i := range 2 {
		d := root.createDelegate(context.Background(), delegateArgs{Task: "original overlapping attention"})
		if d.Err != nil {
			t.Fatal(d.Err)
		}
		sub := root.subagents.get(d.ChildSessionID)
		sub.mu.Lock()
		done := sub.done
		sub.mu.Unlock()
		retirementAwait(t, done)
		// done does not cover the namer the child's first turn launched.
		joinRetirementTreeEmitters(sub.sess)
		path := transcriptPath(root.stateDir, root.id)
		original, err := attentionfold.Read(path, root.id)
		if err != nil || len(original.PendingIDs()) != 1 {
			t.Fatalf("original overlapping source missing: %v %v", original.PendingIDs(), err)
		}
		id := original.PendingIDs()[0]
		adapter.fail.Store(true)
		if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); !errors.Is(err, context.Canceled) {
			t.Fatalf("provider failure = %v", err)
		}
		adapter.fail.Store(false)
		gate.Store(int32(i + 1))
		clk.Advance(backoff.InitialDelay)
		retirementAwait(t, entered[i])
		if c == nil {
			c = retirementEvidenceController(t, root)
		}
		assertRetirementEvidenceBlocked(t, c, "notification")
		preserved, err := attentionfold.Read(path, root.id)
		if err != nil || !reflect.DeepEqual(preserved, original) {
			t.Fatalf("refusal changed original overlapping source: %v", err)
		}
		beforeRequests := len(adapter.Requests())
		if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
			t.Fatal(err)
		}
		settled, err := attentionfold.Read(path, root.id)
		if err != nil || !reflect.DeepEqual(settled.Content[id], original.Content[id]) || settled.Resolutions[id] != attentionfold.Consumed || !requestsContain(adapter.Requests()[beforeRequests:], original.Content[id].Text()) {
			t.Fatalf("original overlapping source did not reach provider and settle: %v", err)
		}
	}
	close(resume[1])
	testwait.Until(t, "later attention callback settlement", func() bool {
		root.attentionMu.Lock()
		defer root.attentionMu.Unlock()
		return root.attentionCallbacks == 1
	})
	assertRetirementEvidenceBlocked(t, c, "notification")
	close(resume[0])
	clk.Drain()
	root.attentionMu.Lock()
	remaining := root.attentionCallbacks
	root.attentionMu.Unlock()
	if remaining != 0 {
		t.Fatalf("settled callbacks retained %d registrations", remaining)
	}
	assertRetirementEvidenceEligible(t, c)
}

// A superseded root attention retry callback must not take the pause seam: its
// generation no longer matches, so it returns at scheduleRootAttentionRetryLocked's
// early return instead of proceeding. If the seam fired before that check, a
// doomed timer would consume the gate a live retry needs, reintroducing the
// mis-attribution #1879's flake was.
func TestRetirementRootAttentionRetrySeamSkipsStaleCallback(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk}))
	defer root.Close()
	var fired atomic.Int32
	root.cfg.testOnly.rootAttentionRetryCallback = func() { fired.Add(1) }

	root.attentionMu.Lock()
	root.rootAttentionWakeIDs["stale-seam-source"] = struct{}{}
	root.scheduleRootAttentionRetryLocked()
	// Supersede the armed callback (a newer schedule or a reset invalidated it)
	// before it fires; the parked timer is not cancelled, so it still runs.
	root.resetRootAttentionRetryLocked()
	root.attentionMu.Unlock()

	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	if got := fired.Load(); got != 0 {
		t.Fatalf("stale retry callback fired the pause seam %d times, want 0", got)
	}
}

// A root attention retry callback that fires while the rail is parked must not
// take the pause seam either: it returns at the parkedAtFire early return
// instead of proceeding. Parking is the durable hold a Stop takes, so this is
// the second early return the seam must sit behind, beside the stale-generation
// case above.
func TestRetirementRootAttentionRetrySeamSkipsParkedCallback(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk}))
	defer root.Close()
	var fired atomic.Int32
	root.cfg.testOnly.rootAttentionRetryCallback = func() { fired.Add(1) }

	root.attentionMu.Lock()
	root.rootAttentionWakeIDs["parked-seam-source"] = struct{}{}
	root.scheduleRootAttentionRetryLocked()
	root.attentionMu.Unlock()

	// Park the rail before the armed callback fires; the parked timer is not
	// cancelled, so it still runs and reads the hold.
	if err := root.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.QueueHeld = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !root.rootAttentionRailParked() {
		t.Fatal("fixture: the attention rail is not parked")
	}

	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	if got := fired.Load(); got != 0 {
		t.Fatalf("parked retry callback fired the pause seam %d times, want 0", got)
	}
}

func TestRetirementAutonomousAttentionRetryStale(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	adapter := &retirementAttentionAdapter{name: "openai"}
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk, MaxSubagentDepth: 1}), withAdapter(adapter))
	c := retirementEvidenceController(t, root)
	var wakes atomic.Int32
	root.SetNotifyFunc(func() { wakes.Add(1) })
	for _, stale := range []bool{true, false} {
		d := root.createDelegate(context.Background(), delegateArgs{Task: "original stale/rearmed attention"})
		if d.Err != nil {
			t.Fatal(d.Err)
		}
		sub := root.subagents.get(d.ChildSessionID)
		sub.mu.Lock()
		done := sub.done
		sub.mu.Unlock()
		retirementAwait(t, done)
		// done does not cover the namer the child's first turn launched.
		joinRetirementTreeEmitters(sub.sess)
		path := transcriptPath(root.stateDir, root.id)
		original, err := attentionfold.Read(path, root.id)
		if err != nil || len(original.PendingIDs()) != 1 {
			t.Fatalf("original source not pending: %v %v", original.PendingIDs(), err)
		}
		id := original.PendingIDs()[0]
		adapter.fail.Store(true)
		if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); !errors.Is(err, context.Canceled) {
			t.Fatalf("provider failure = %v", err)
		}
		adapter.fail.Store(false)
		root.attentionMu.Lock()
		active := root.rootAttentionRetry.Active()
		root.attentionMu.Unlock()
		if !active {
			t.Fatal("real failure did not schedule retry")
		}
		if !stale {
			beforeWake := wakes.Load()
			clk.Advance(backoff.InitialDelay)
			clk.Drain()
			if wakes.Load() != beforeWake+1 {
				t.Fatalf("retry after Abort did not wake: %d -> %d", beforeWake, wakes.Load())
			}
		}
		beforeRequests := len(adapter.Requests())
		if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
			t.Fatal(err)
		}
		beforeClaim, err := attentionfold.Read(path, root.id)
		if err != nil || !reflect.DeepEqual(beforeClaim.Content[id], original.Content[id]) || beforeClaim.Resolutions[id] != attentionfold.Consumed || !requestsContain(adapter.Requests()[beforeRequests:], original.Content[id].Text()) {
			t.Fatalf("original source not delivered/consumed: %v", err)
		}
		claim, state, err := c.TryClaim(true)
		if err != nil || claim == nil {
			t.Fatalf("settled source remained blocked: %+v %v", state, err)
		}
		beforeWake := wakes.Load()
		clk.Advance(backoff.InitialDelay)
		clk.Drain()
		afterClaim, readErr := attentionfold.Read(path, root.id)
		root.attentionMu.Lock()
		active = root.rootAttentionRetry.Active()
		root.attentionMu.Unlock()
		if err := c.Abort(claim, ""); err != nil {
			t.Fatal(err)
		}
		if readErr != nil || !reflect.DeepEqual(afterClaim, beforeClaim) || active || wakes.Load() != beforeWake {
			t.Fatalf("stale callback changed original source or stranded retry: %v active=%t wakes=%d/%d", readErr, active, beforeWake, wakes.Load())
		}
	}
	assertRetirementEvidenceEligible(t, c)
}
