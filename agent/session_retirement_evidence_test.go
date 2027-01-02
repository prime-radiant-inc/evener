package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/schema/schematest"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// This forwards the real launcher and retains its actual completion receipt.
// It does not expose or pretend to observe the launcher's private signal API.
type retirementDetachedEnvironment struct {
	*execenv.LocalExecutionEnvironment
	entered chan struct{}
	resume  chan struct{}
	started execenv.DetachedProcess
	calls   atomic.Int32
}

func (e *retirementDetachedEnvironment) DetachCommand(ctx context.Context, command, workingDir string, envVars map[string]string) (execenv.DetachedProcess, error) {
	e.calls.Add(1)
	close(e.entered)
	<-e.resume
	started, err := e.LocalExecutionEnvironment.DetachCommand(ctx, command, workingDir, envVars)
	e.started = started
	return started, err
}

func TestRetirementSafetyDetachedLifetime(t *testing.T) {
	for _, claimFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("claim-first=%t", claimFirst), func(t *testing.T) {
			dir := t.TempDir()
			mkfifo := exec.CommandContext(t.Context(), "mkfifo", "retirement-gate")
			mkfifo.Dir = dir
			if out, err := mkfifo.CombinedOutput(); err != nil {
				t.Fatalf("real detached FIFO setup: %v: %s", err, out)
			}
			gate, err := os.OpenFile(filepath.Join(dir, "retirement-gate"), os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			env := &retirementDetachedEnvironment{LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(dir), entered: make(chan struct{}), resume: make(chan struct{})}
			var turnDone chan error
			turnJoined := false
			client := llm.NewClient()
			adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "original-detached-launch", Name: "shell", Type: "function", Arguments: []byte(`{"command":"read -r line < retirement-gate; printf '%s' \"$line\" > retirement-finished","mode":"detached"}`)})
			}, func(llm.Request) llm.Response { return agenttest.FinalResponse("detached launch settled") })
			client.Register(adapter)
			root, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), env, SessionConfig{StateDir: t.TempDir()})
			if err != nil {
				_ = gate.Close()
				t.Fatal(err)
			}
			defer root.Close()
			defer func() {
				select {
				case <-env.resume:
				default:
					close(env.resume)
				}
				if turnDone != nil && !turnJoined {
					if err := <-turnDone; err != nil {
						t.Error(err)
					}
				}
				if _, err := gate.WriteString("original-natural-completion\n"); err != nil {
					t.Error(err)
				}
				if env.started.Done != nil {
					retirementAwait(t, env.started.Done)
				}
				if err := gate.Close(); err != nil {
					t.Error(err)
				}
			}()
			c := retirementEvidenceController(t, root)
			if claimFirst {
				claim, state, err := c.TryClaim(true)
				if err != nil || claim == nil {
					t.Fatalf("initial claim: %+v %v", state, err)
				}
				_, runErr := root.ProcessInput(context.Background(), "launch independent detached process", nil)
				if err := c.Abort(claim, ""); err != nil {
					t.Fatal(err)
				}
				if !errors.Is(runErr, ErrRetirementUnavailable) || env.calls.Load() != 0 || len(adapter.Requests()) != 0 {
					t.Fatalf("refused launch reached provider/launcher: %v calls=%d", runErr, env.calls.Load())
				}
			}
			turnDone = make(chan error, 1)
			go func() {
				_, err := root.ProcessInput(context.Background(), "launch independent detached process", nil)
				turnDone <- err
			}()
			retirementAwait(t, env.entered)
			claim, state, claimErr := c.TryClaim(true)
			close(env.resume)
			runErr := <-turnDone
			turnJoined = true
			if runErr != nil {
				t.Fatal(runErr)
			}
			if claim != nil {
				if err := c.Abort(claim, ""); err != nil {
					t.Fatal(err)
				}
			}
			if claimErr != nil || claim != nil {
				t.Fatalf("launching real detached tool escaped: %+v %v", state, claimErr)
			}
			original := env.started
			sawOriginal := false
			for _, req := range adapter.Requests() {
				for _, msg := range req.Messages {
					for _, part := range msg.Content {
						if result := part.ToolResult; result != nil && result.ToolCallID == "original-detached-launch" {
							var receipt struct {
								PID          int
								Mode, Status string
							}
							if err := json.Unmarshal([]byte(fmt.Sprint(result.Content)), &receipt); err != nil || result.IsError || receipt.PID != original.PID || receipt.Mode != "detached" || receipt.Status != "started" {
								t.Fatalf("original launch tool receipt: %+v %v", result, err)
							}
							sawOriginal = true
						}
					}
				}
			}
			if original.PID <= 0 || original.Done == nil || !sawOriginal {
				t.Fatalf("actual detached launch receipt missing: %+v", original)
			}
			root.mu.Lock()
			before := slices.Clone(root.detachedProcesses)
			root.mu.Unlock()
			if len(before) != 1 || before[0].pid != original.PID || before[0].done != original.Done {
				t.Fatal("warning owner lost exact launch receipt")
			}
			// This is root's first successfully-processed turn, so it also
			// launched the async session namer (launchInitialPromptNamer,
			// session_namer.go). retirementClaimAfterFirstTurn waits for it
			// before claiming, for the same reason assertRetirementEvidenceEligible
			// does (#1879): a raw TryClaim this close to that turn can
			// otherwise race the namer goroutine and see a spurious
			// "autonomous" blocker.
			claim, state, err = retirementClaimAfterFirstTurn(root, c)
			if err != nil || claim == nil {
				t.Fatalf("independent detached lifetime blocked eligibility: %+v %v", state, err)
			}
			root.mu.Lock()
			after := slices.Clone(root.detachedProcesses)
			root.mu.Unlock()
			select {
			case <-original.Done:
				t.Error("original independent process exited before fixture completion")
			default:
			}
			if !reflect.DeepEqual(after, before) {
				t.Error("claim changed original detached warning receipt")
			}
			if err := c.Abort(claim, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := gate.WriteString("original-natural-completion\n"); err != nil {
				t.Fatal(err)
			}
			retirementAwait(t, original.Done)
			content, err := os.ReadFile(filepath.Join(dir, "retirement-finished"))
			if err != nil || string(content) != "original-natural-completion" {
				t.Fatalf("original process did not complete naturally: %q %v", content, err)
			}
			if live := root.runningDetachedProcessIDs(); len(live) != 0 {
				t.Fatalf("exited process retained warning: %v", live)
			}
			assertRetirementEvidenceEligible(t, c)
		})
	}
}

// Sandbox teardown is terminal owner work: while Close reaps the session's
// execution environment, a retirement claim would tear the same runtime down
// under it. The closing session must block claims, and the settled (closed)
// session must keep blocking them — retirement of a torn-down runtime is
// never eligible.
func TestRetirementSandboxTeardownBlocks(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	// This test owns the close; no deferred root.Close().
	c := retirementEvidenceController(t, root)
	assertRetirementEvidenceEligible(t, c)
	entered := make(chan struct{})
	resume := make(chan struct{})
	root.cfg.testOnly.envCleanupObserved = func(execenv.ExecutionEnvironment) {
		close(entered)
		<-resume
	}
	closed := make(chan struct{})
	go func() {
		root.Close()
		close(closed)
	}()
	<-entered
	claim, state, err := c.TryClaim(true)
	if claim != nil {
		if abortErr := c.Abort(claim, ""); abortErr != nil {
			t.Fatal(abortErr)
		}
	}
	if claim != nil || err != nil {
		t.Fatalf("sandbox teardown escaped: %+v %v", state, err)
	}
	if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "delegate" && b.SessionID == root.id
	}) {
		t.Fatalf("teardown evidence lost its original owner: %+v", state)
	}
	close(resume)
	<-closed
	claim, state, err = c.TryClaim(true)
	if claim != nil {
		if abortErr := c.Abort(claim, ""); abortErr != nil {
			t.Fatal(abortErr)
		}
	}
	if claim != nil || err != nil {
		t.Fatalf("settled teardown escaped: %+v %v", state, err)
	}
	if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "delegate" && b.SessionID == root.id
	}) {
		t.Fatalf("settled teardown evidence lost its original owner: %+v", state)
	}
}

// An admitted environment operation must prevent a claim until its real owner
// ends it; omitting environment ownership from retirement makes this fail.
func TestRetirementEnvironmentLeaseBlocks(t *testing.T) {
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
	work, ok := root.beginEnvWork("retirement-test")
	if !ok {
		t.Fatal("environment work was refused")
	}
	claim, state, err := c.TryClaim(true)
	root.endEnvWork(work)
	if claim != nil {
		defer func() {
			if err := c.Abort(claim, ""); err != nil {
				t.Error(err)
			}
		}()
	}
	if err != nil {
		t.Fatal(err)
	}
	if claim != nil || !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "environment" || b.Category == "admission"
	}) {
		t.Fatalf("environment operation escaped: %+v", state)
	}
	settled, state, err := c.TryClaim(true)
	if err != nil {
		t.Fatal(err)
	}
	if settled == nil {
		t.Fatalf("settled environment remained blocked: %+v", state)
	}
	if err := c.Abort(settled, ""); err != nil {
		t.Fatal(err)
	}
}

func TestRetirementEnvironmentClaimFirstRefuses(t *testing.T) {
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
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("initial claim: %+v, %v", state, err)
	}
	defer func() {
		if err := c.Abort(claim, ""); err != nil {
			t.Error(err)
		}
	}()
	work, ok := root.beginEnvWork("refused-work")
	if ok {
		root.endEnvWork(work)
		t.Fatal("environment work admitted after claim")
	}
	if labels := root.outstandingEnvWork(); len(labels) != 0 {
		t.Fatalf("refusal registered work: %v", labels)
	}
}

// A direct setter must not bypass a claim even when no daemon route wraps it.
func TestRetirementSafetyDirectSetterClaimFirst(t *testing.T) {
	t.Parallel()
	for _, setter := range []string{"Rename", "ClearGoal"} {
		t.Run(setter, func(t *testing.T) {
			dir := t.TempDir()
			root := newQueuePersistTestSession(t, dir)
			defer root.Close()
			if err := root.Rename("original-name"); err != nil {
				t.Fatal(err)
			}
			if _, err := root.SetGoal(context.Background(), "original-objective"); err != nil {
				t.Fatal(err)
			}
			if _, changed := root.setGoalTerminal(goal.StatusComplete, ""); !changed {
				t.Fatal("goal did not complete")
			}
			root.reportGoalEnded()
			root.maybeAutoSave()
			before := root.Meta()
			persisted, err := schema.LoadSessionMeta(dir, root.ID())
			if err != nil {
				t.Fatal(err)
			}
			drainRetirementTestEvents(root)
			c, err := NewRetirementController(0, clock.Real())
			if err != nil {
				t.Fatal(err)
			}
			if err := c.AttachRoot(root); err != nil {
				t.Fatal(err)
			}
			claim, state, err := c.TryClaim(true)
			if err != nil || claim == nil {
				t.Fatalf("initial claim: %+v, %v", state, err)
			}
			defer func() {
				if err := c.Abort(claim, ""); err != nil {
					t.Error(err)
				}
			}()
			switch setter {
			case "Rename":
				err = root.Rename("refused-name")
			case "ClearGoal":
				err = root.ClearGoal()
			}
			if !errors.Is(err, ErrRetirementUnavailable) {
				t.Errorf("setter error = %v", err)
			}
			after := root.Meta()
			if before.Name != after.Name || before.NameSource != after.NameSource || !reflect.DeepEqual(before.Goal, after.Goal) {
				t.Errorf("refused setter changed original state: before=%+v after=%+v", before, after)
			}
			got, err := schema.LoadSessionMeta(dir, root.ID())
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(persisted, got) {
				t.Error("refused setter changed original persisted record")
			}
			if emitted := drainRetirementTestEvents(root); len(emitted) != 0 {
				t.Errorf("refused setter emitted events: %v", emitted)
			}
		})
	}
}

func TestRetirementSafetyEscalation(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"claim-first", "pending", "resolved-rerun", "pre-attach", "close"} {
		t.Run(order, func(t *testing.T) {
			// The sandbox refuses to traverse a symlinked path component unless
			// the request carries a grant for the resolved location, so a test
			// that pins a denied boundary must name the physical path. On macOS
			// t.TempDir sits under /var, a symlink to /private/var; the lexical
			// spelling never settles through a grant. Resolve both temp roots so
			// the boundary is the supported one on every platform.
			home := schematest.ResolvedPath(t, t.TempDir())
			workdir := filepath.Join(home, "work")
			if err := os.Mkdir(workdir, 0o755); err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(schematest.ResolvedPath(t, t.TempDir()), "original.txt")
			originalBytes := []byte("original escalation content")
			if err := os.WriteFile(outside, originalBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			// Only in-process file-tool enforcement is exercised, not the bwrap
			// executable or kernel sandbox capability represented by these facts.
			policy, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted}, sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}, workdir)
			if err != nil {
				t.Fatal(err)
			}
			env := execenv.NewLocalExecutionEnvironment(workdir)
			env.Sandbox = &policy
			client := llm.NewClient()
			client.Register(&fakeAdapter{name: "openai"})
			root, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), env, SessionConfig{StateDir: t.TempDir(), testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true}})
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			root.SetSubscriberCountFunc(func() int { return 1 })
			call := llm.ToolCallData{ID: "original-denied-read", Name: "read_file", Arguments: []byte(fmt.Sprintf(`{"file_path":%q}`, outside))}
			original := root.reg.ExecuteCall(t.Context(), env, call)
			if denied, ok := sandbox.AsDenied(original.Err); !ok || denied.Path != outside || !denied.ReasonKind.Curable() {
				t.Fatalf("real read did not produce original curable denial: %+v", original)
			}
			var c *RetirementController
			if order != "pre-attach" {
				c = retirementEvidenceController(t, root)
			}
			rerunEntered, resume := make(chan struct{}), make(chan struct{})
			rerun := func(ctx context.Context) tooldefs.ExecResult {
				if order == "resolved-rerun" || order == "pre-attach" {
					close(rerunEntered)
					<-resume
				}
				grant, ok := invocationGrant(ctx)
				if !ok || grant.path != outside {
					return tooldefs.ExecResult{IsError: true, Err: errors.New("original invocation grant missing")}
				}
				return root.reg.ExecuteCall(ctx, env.WithSandboxInvocationGrant(grant.path, grant.target), call)
			}
			if order == "claim-first" {
				claim, state, err := c.TryClaim(true)
				if err != nil || claim == nil {
					t.Fatalf("claim: %+v %v", state, err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				cancel() // bounds a broken admission path without fabricating a phase
				got := root.escalateOnSandboxDenial(ctx, call.Name, original, rerun)
				if err := c.Abort(claim, ""); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(original, got) {
					t.Fatal("refusal changed original typed denial")
				}
				for _, kind := range drainRetirementTestEvents(root) {
					if kind == events.EventSandboxEscalationRequested {
						t.Fatal("claim-first published escalation")
					}
				}
			} else {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan tooldefs.ExecResult, 1)
				finished := make(chan struct{})
				go func() { defer close(finished); done <- root.escalateOnSandboxDenial(ctx, call.Name, original, rerun) }()
				defer func() { cancel(); close(resume); <-finished }()
				var card events.SandboxEscalationRequestedData
				for card.EscalationID == "" {
					select {
					case ev := <-root.Events():
						if ev.Kind == events.EventSandboxEscalationRequested {
							card = ev.Data.(events.SandboxEscalationRequestedData)
						}
					case <-time.After(5 * time.Second):
						t.Fatal("actual escalation card not published")
					}
				}
				if card.DeniedPath != outside {
					t.Fatalf("original denied path changed: %+v", card)
				}
				if order == "close" {
					joined, continueClose, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
					root.cfg.testOnly.closeAfterDisposeSweepJoin = func() { close(joined); <-continueClose }
					go func() { defer close(closed); root.Close() }()
					<-joined
					stillPending := root.hasPendingEscalations()
					// Release the broken implementation without waiting its close
					// budget only on failure. On success, Close must supply the
					// original denial without cancellation from the test context.
					if stillPending {
						cancel()
					}
					close(continueClose)
					<-closed
					got := <-done
					if stillPending {
						t.Error("Close reached environment join before denying original escalation")
					} else if err := ctx.Err(); err != nil {
						t.Errorf("Close denial relied on caller context cancellation: %v", err)
					}
					if !reflect.DeepEqual(original, got) {
						t.Error("Close changed original typed denial")
					}
					return
				}
				if order == "pre-attach" {
					c = retirementEvidenceController(t, root)
				}
				if order == "pending" {
					before := root.PendingEscalations()
					assertRetirementEvidenceBlocked(t, c, "environment")
					if !reflect.DeepEqual(before, root.PendingEscalations()) {
						t.Fatal("claim consumed original escalation")
					}
				}
				if err := root.ResolveSandboxEscalation(card.EscalationID, true); err != nil {
					t.Fatal(err)
				}
				if order != "pending" {
					testwait.Receive(t, "the approved rerun to enter", rerunEntered)
					if root.hasPendingEscalations() {
						t.Fatal("rerun barrier precedes actual resolution")
					}
					assertRetirementEvidenceBlocked(t, c, "environment")
					resume <- struct{}{}
				}
				got := <-done
				if got.IsError || !bytes.Contains([]byte(got.FullOutput), originalBytes) {
					t.Fatalf("original read did not settle through grant: %+v", got)
				}
			}
			got, err := os.ReadFile(outside)
			if err != nil || !bytes.Equal(got, originalBytes) {
				t.Fatalf("original file changed: %q %v", got, err)
			}
			assertRetirementEvidenceEligible(t, c)
		})
	}
}

func retirementEvidenceController(t *testing.T, root *Session) *RetirementController {
	t.Helper()
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	return c
}

func assertRetirementEvidenceBlocked(t *testing.T, c *RetirementController, category string) {
	t.Helper()
	claim, state, err := c.TryClaim(true)
	if err != nil {
		t.Fatal(err)
	}
	if claim != nil {
		if err := c.Abort(claim, ""); err != nil {
			t.Fatal(err)
		}
		t.Fatalf("%s work escaped: %+v", category, state)
	}
	if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool { return b.Category == category }) {
		t.Fatalf("missing %s evidence: %+v", category, state)
	}
}

// retirementClaimAfterFirstTurn is the shared guard for a TryClaim call made
// close to a session's first non-empty turn. That turn also launches the
// async session namer (launchInitialPromptNamer / launchCompactionNamerGated,
// session_namer.go) in its own goroutine, which is never joined before
// ProcessInput returns and correctly holds an "autonomous" blocker
// (session_retirement_evidence.go) until it settles. Waiting on every
// registered sender before reading evidence is what
// assertRetirementEvidenceEligible and TestRetirementSafetyDetachedLifetime's
// own raw eligibility check both need to avoid racing that goroutine and
// intermittently reporting a settled owner ineligible (#1879); this is the
// one place that wait lives, so both call it, and both are exercised by the
// same regression tests below. The wait covers the whole delegate tree: a
// delegate child's first turn launches the child's own namer, and a namer
// whose call fails (a scripted provider that answers with no JSON title)
// leaves the session unnamed, so the next prompt launches another one.
func retirementClaimAfterFirstTurn(root *Session, c *RetirementController) (*RetirementClaim, RetirementSnapshot, error) {
	joinRetirementTreeEmitters(root)
	return c.TryClaim(true)
}

// joinRetirementTreeEmitters waits for the detached event emitters (subagent
// runs, drives, session namers) of s and of every resident descendant. A
// parent joins before its children, because a child's run goroutine is the
// parent's emitter and is what launches the child's namer. A test that has
// awaited a delegate child's done channel calls it on the child alone to join
// the namer that turn launched: while that namer holds its "autonomous" lease,
// TryClaim refuses before it reads any other evidence, so a claim the test
// expects to succeed, or to refuse for a named reason, sees only the lease.
func joinRetirementTreeEmitters(s *Session) {
	s.sendersWG.Wait()
	if s.subagents == nil {
		return
	}
	for _, child := range s.subagents.sessions() {
		joinRetirementTreeEmitters(child)
	}
}

func assertRetirementEvidenceEligible(t *testing.T, c *RetirementController) {
	t.Helper()
	var root *Session
	if adapter, ok := c.Root().(retirementRootAdapter); ok {
		root = adapter.s
	}
	claim, state, err := retirementClaimAfterFirstTurn(root, c)
	if err != nil || claim == nil {
		t.Fatalf("settled owner not eligible: %+v, %v", state, err)
	}
	if err := c.Abort(claim, ""); err != nil {
		t.Fatal(err)
	}
}

func TestRetirementSafetyDirectSetterAdmissionFirst(t *testing.T) {
	t.Parallel()
	for _, setter := range []string{"Rename", "ClearGoal"} {
		t.Run(setter, func(t *testing.T) {
			entered, resume := make(chan struct{}), make(chan struct{})
			var armed atomic.Bool
			root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), spawn: spawnConfig{
				descendantEvent: func(ev events.SessionEvent) {
					if (ev.Kind == events.EventSessionNameChanged || ev.Kind == events.EventGoalUpdated) && armed.CompareAndSwap(true, false) {
						close(entered)
						<-resume
					}
				},
			}}))
			c := retirementEvidenceController(t, root)
			armed.Store(true)
			done := make(chan error, 1)
			go func() {
				if setter == "Rename" {
					done <- root.Rename("accepted-name")
				} else {
					done <- root.ClearGoal()
				}
			}()
			<-entered // actual external event receiver, after mutation, before return
			claim, state, err := c.TryClaim(true)
			close(resume)
			if result := <-done; result != nil {
				t.Fatal(result)
			}
			if err != nil || claim != nil {
				t.Fatalf("claim passed unsettled setter event: %+v, %v", state, err)
			}
			assertRetirementEvidenceEligible(t, c)
		})
	}
}

func TestRetirementQuestionPendingAndReply(t *testing.T) {
	t.Parallel()
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir()}), withAdapter(newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(agenttest.AskUserCall("original-question", agenttest.AskUserArgsValid()))
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse("answered") })))
	c := retirementEvidenceController(t, root)
	if _, err := root.ProcessInput(context.Background(), "ask", nil); err != nil {
		t.Fatal(err)
	}
	if !root.HasPendingAsk() {
		t.Fatal("scripted tool did not register question")
	}
	before := currentHistory(t, root)
	assertRetirementEvidenceBlocked(t, c, "question")
	if !root.HasPendingAsk() || !reflect.DeepEqual(before, currentHistory(t, root)) {
		t.Fatal("claim changed original question source")
	}
	if _, err := root.ProcessInput(context.Background(), "answer", nil); err != nil {
		t.Fatal(err)
	}
	if root.HasPendingAsk() {
		t.Fatal("real answer did not settle pending question")
	}
	assertRetirementEvidenceEligible(t, c)
}

func TestRetirementAwaitingAnswerAndReply(t *testing.T) {
	t.Parallel()
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir()}), withAdapter(newFakeAdapter("openai",
		awaitAnswerCall("await-retire"),
		func(llm.Request) llm.Response { return agenttest.FinalResponse("answered") },
	)))
	c := retirementEvidenceController(t, root)
	if _, err := root.ProcessInput(context.Background(), "ask free-form", nil); err != nil {
		t.Fatal(err)
	}
	if !root.AwaitingAnswer() {
		t.Fatal("scripted tool did not set awaitingAnswer")
	}
	before := currentHistory(t, root)
	assertRetirementEvidenceBlocked(t, c, "question")
	if !root.AwaitingAnswer() || !reflect.DeepEqual(before, currentHistory(t, root)) {
		t.Fatal("claim changed original awaiting-answer state")
	}
	if _, err := root.ProcessInput(context.Background(), "answer", nil); err != nil {
		t.Fatal(err)
	}
	if root.AwaitingAnswer() {
		t.Fatal("real answer did not clear awaitingAnswer")
	}
	assertRetirementEvidenceEligible(t, c)
}

func TestRetirementChildRequiresReplayableTaskSteering(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"input", "hook", "other daemon steering", "failed write", "stale snapshot"} {
		t.Run(reason, func(t *testing.T) {
			dir := t.TempDir()
			s := newQueueSession(t, dir, SessionConfig{StateDir: dir, ToolsOnly: true, ToolsOnlyChild: true})
			defer s.Close()
			if reason == "failed write" {
				if err := os.MkdirAll(queuesFilePath(dir, s.id), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.steerKind("current", events.SteeringKindCurrentTask); err != nil {
				t.Fatal(err)
			}
			if reason != "failed write" && ExternalChildRetirementBlocked(s) {
				t.Fatal("persisted task reminder blocked an idle child")
			}
			switch reason {
			case "input":
				enqueueTexts(t, s, "input")
			case "hook":
				if err := s.steerKind("hook", events.SteeringKindHookContext); err != nil {
					t.Fatal(err)
				}
			case "other daemon steering":
				if err := s.steerKind("other", events.SteeringKindNotification); err != nil {
					t.Fatal(err)
				}
			case "failed write":
				if warnings := warningMessages(s); len(warnings) != 1 {
					t.Fatalf("write warnings: %v", warnings)
				}
			case "stale snapshot":
				if err := saveQueues(dir, s.id, []steeringMessage{{Text: "prior", Kind: events.SteeringKindCurrentTask}}); err != nil {
					t.Fatal(err)
				}
			}
			if !ExternalChildRetirementBlocked(s) {
				t.Fatal("child could retire with outstanding work")
			}
		})
	}
}

func TestRetirementSafetyShellRecordLifecycle(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	c := retirementEvidenceController(t, root)
	rec, err := root.jobManager.createShell(createShellOpts{Command: "fixture-owned"})
	if err != nil {
		t.Fatal(err)
	}
	assertRetirementEvidenceBlocked(t, c, "job")
	if !ExternalChildRetirementBlocked(root) {
		t.Fatal("external host ignored a running job")
	}
	// This is the owner's terminal-read settlement path: a result consumed
	// synchronously owes no asynchronous completion notification.
	if err := root.jobManager.finalizeKeptSync(runningJobByID(t, root.jobManager, rec.JobID), jobstore.StatusCompleted, "", nil); err != nil {
		t.Fatal(err)
	}
	stored, err := root.jobManager.loadStoredJob(rec.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if got := stored; got == nil || got.JobID != rec.JobID || got.Status != jobstore.StatusCompleted {
		t.Fatalf("original shell record not settled: %+v", got)
	}
	assertRetirementEvidenceEligible(t, c)
	if ExternalChildRetirementBlocked(root) {
		t.Fatal("settled job still blocks the external host")
	}
}

func TestRetirementWatchActiveRegistration(t *testing.T) {
	t.Parallel()
	for _, trigger := range []string{"event", "one-shot", "repeating"} {
		for _, claimFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/claim-first-%t", trigger, claimFirst), func(t *testing.T) {
				root := newQueuePersistTestSession(t, t.TempDir())
				defer root.Close()
				c := retirementEvidenceController(t, root)
				a := watch.Request{Target: "caller", Source: "self"}
				switch trigger {
				case "event":
					a.Events = []string{"communicate"}
				case "one-shot":
					a.AfterSeconds = 60
				case "repeating":
					a.RepeatSeconds = 60
				}
				var claim *RetirementClaim
				if claimFirst {
					var err error
					claim, _, err = c.TryClaim(true)
					if err != nil || claim == nil {
						t.Fatalf("claim: %v", err)
					}
					defer func() {
						if err := c.Abort(claim, ""); err != nil {
							t.Error(err)
						}
					}()
				}
				registered, err := root.jobManager.configureWatch(a)
				if claimFirst {
					if !errors.Is(err, ErrRetirementUnavailable) {
						t.Fatalf("watch admitted behind claim: %+v %v", registered, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				assertRetirementEvidenceBlocked(t, c, "watch")
				if !ExternalChildRetirementBlocked(root) {
					t.Fatal("external host ignored a registered watch")
				}
				if _, err := root.jobManager.clearWatchByID(registered.WatchID); err != nil {
					t.Fatal(err)
				}
				assertRetirementEvidenceEligible(t, c)
			})
		}
	}
}

func TestRetirementEnvironmentPreAttachWork(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	work, ok := root.beginEnvWork("original-operation")
	if !ok {
		t.Fatal("begin refused")
	}
	defer root.endEnvWork(work)
	c := retirementEvidenceController(t, root)
	assertRetirementEvidenceBlocked(t, c, "environment")
}

func TestRetirementEnvironmentSwapClaimFirst(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	c := retirementEvidenceController(t, root)
	original := root.env.(*execenv.LocalExecutionEnvironment)
	next := original.WithWorkingDirectory(t.TempDir())
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %+v %v", state, err)
	}
	defer func() {
		if err := c.Abort(claim, ""); err != nil {
			t.Error(err)
		}
	}()
	if err := root.swapEnvAndRefresh(next, nil); !errors.Is(err, ErrRetirementUnavailable) {
		t.Errorf("swap admission = %v", err)
	}
	if root.env != original {
		t.Error("refused swap replaced original environment")
	}
}

func TestRetirementEnvironmentDispose(t *testing.T) {
	t.Parallel()
	for _, claimFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("claim-first-%t", claimFirst), func(t *testing.T) {
			root := newQueuePersistTestSession(t, t.TempDir())
			defer root.Close()
			c := retirementEvidenceController(t, root)
			if claimFirst {
				claim, state, err := c.TryClaim(true)
				if err != nil || claim == nil {
					t.Fatalf("claim: %+v %v", state, err)
				}
				defer func() {
					if err := c.Abort(claim, ""); err != nil {
						t.Error(err)
					}
				}()
				if root.beginDispose() {
					root.endDispose()
					t.Fatal("dispose admitted behind claim")
				}
				return
			}
			if !root.beginDispose() {
				t.Fatal("dispose refused")
			}
			claim, state, err := c.TryClaim(true)
			root.endDispose()
			if claim != nil {
				if err := c.Abort(claim, ""); err != nil {
					t.Fatal(err)
				}
			}
			if err != nil || claim != nil {
				t.Fatalf("dispose escaped: %+v %v", state, err)
			}
			assertRetirementEvidenceEligible(t, c)
		})
	}
}

func TestRetirementQuestionDirectClaimFirst(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	c := retirementEvidenceController(t, root)
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %+v %v", state, err)
	}
	defer func() {
		if err := c.Abort(claim, ""); err != nil {
			t.Error(err)
		}
	}()
	result := root.reg.ExecuteCall(context.Background(), root.env, agenttest.AskUserCall("refused-question", agenttest.AskUserArgsValid()))
	if !result.IsError || !errors.Is(result.Err, ErrRetirementUnavailable) {
		t.Errorf("question admitted behind claim: %+v", result)
	}
	if root.HasPendingAsk() {
		t.Fatal("refused question published")
	}
}

func TestRetirementEnvironmentOverlappingDisposals(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	// One caller is admitted before process-controller attachment, the second
	// after it. Settlement of the later caller cannot erase the earlier work.
	if !root.beginDispose() {
		t.Fatal("first dispose refused")
	}
	c := retirementEvidenceController(t, root)
	if !root.beginDispose() {
		root.endDispose()
		t.Fatal("second dispose refused")
	}
	root.endDispose() // second caller settles first
	claim, state, err := c.TryClaim(true)
	root.endDispose() // first caller settles last
	if claim != nil {
		if err := c.Abort(claim, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err != nil || claim != nil {
		t.Fatalf("partial disposal settlement escaped: %+v %v", state, err)
	}
	assertRetirementEvidenceEligible(t, c)
}

func TestRetirementWatchFiredOneShot(t *testing.T) {
	t.Parallel()
	for _, paused := range []bool{false, true} {
		t.Run(fmt.Sprintf("notification-callback-paused-%t", paused), func(t *testing.T) {
			clk := agenttest.NewFakeClockAt(time.Unix(1_700_000_000, 0))
			adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("timer acknowledged") })
			root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk}), withAdapter(adapter))
			c := retirementEvidenceController(t, root)
			registered, err := root.jobManager.configureWatch(watch.Request{Target: "caller", Source: "self", AfterSeconds: 60, Note: "original-timer-note"})
			if err != nil {
				t.Fatal(err)
			}
			jm := root.jobManager
			jm.mu.Lock()
			key, cfg, ok := jm.watchConfigByIDLocked(registered.WatchID)
			jm.mu.Unlock()
			if !ok {
				t.Fatal("timer not registered")
			}
			before, err := jm.store.LoadWatches()
			if err != nil {
				t.Fatal(err)
			}
			entered, resume := make(chan struct{}), make(chan struct{})
			if paused {
				// Public external wake receiver: the actual callback has detached
				// the one-shot and queued its frame, but has not handed off the wake.
				root.SetNotifyFunc(func() { close(entered); <-resume })
			}
			done := make(chan bool, 1)
			go func() { done <- jm.fireProgressTick(key, cfg) }()
			if paused {
				<-entered
				snapshot, _ := jm.observeWatchByID(registered.WatchID)
				live := snapshot != nil
				claim, state, err := c.TryClaim(true)
				close(resume)
				if keep := <-done; keep {
					t.Error("one-shot kept timer alive")
				}
				root.SetNotifyFunc(nil)
				if claim != nil {
					if err := c.Abort(claim, ""); err != nil {
						t.Fatal(err)
					}
				}
				// BeginMutation retains the caller's category, not "admission".
				// No live watch remains, so this watch blocker is the firing lease.
				if live || err != nil || claim != nil || !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool { return b.Category == "watch" }) {
					t.Fatalf("timer callback escaped before wake handoff: %+v %v", state, err)
				}
			} else if keep := <-done; keep {
				t.Fatal("one-shot kept timer alive")
			}
			root.pendingJobNotifsMu.Lock()
			pending := pendingJobNotifications(&root.jobNotifs)
			root.pendingJobNotifsMu.Unlock()
			if len(pending) != 1 || pending[0].WatchID != registered.WatchID || !pending[0].Terminal || pending[0].Note != "original-timer-note" {
				t.Fatalf("original timer source missing: %+v", pending)
			}
			assertRetirementEvidenceBlocked(t, c, "notification")
			root.pendingJobNotifsMu.Lock()
			unchanged := reflect.DeepEqual(pending, pendingJobNotifications(&root.jobNotifs))
			root.pendingJobNotifsMu.Unlock()
			if !unchanged {
				t.Fatal("claim changed original pending timer source")
			}
			after, err := jm.store.LoadWatches()
			if err != nil {
				t.Fatal(err)
			}
			if before[registered.WatchID] == nil || after[registered.WatchID] == nil || before[registered.WatchID].Generation != after[registered.WatchID].Generation {
				t.Fatal("timer source generation changed")
			}
			if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
				t.Fatal(err)
			}
			if !requestsContain(adapter.Requests(), registered.WatchID, "original-timer-note") {
				t.Fatal("original timer frame did not reach provider")
			}
			if root.peekNotifications() != 0 {
				t.Fatal("real notification turn did not settle timer")
			}
			assertRetirementEvidenceEligible(t, c)
		})
	}
}

func TestRetirementWatchTerminalPendingSend(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("terminal watch acknowledged") })
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir()}), withAdapter(adapter))
	c := retirementEvidenceController(t, root)
	jm := root.jobManager
	rec, err := jm.createShell(createShellOpts{Command: "original-watched-shell"})
	if err != nil {
		t.Fatal(err)
	}
	registered, err := jm.configureWatch(watch.Request{Target: rec.JobID, Source: rec.JobID, OutputMatch: "never-seen", Note: "original-send-message", Send: &watch.Send{To: "caller"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "fixture-settled", nil); err != nil {
		t.Fatal(err)
	}
	original, err := jm.store.LoadWatchSends()
	if err != nil {
		t.Fatal(err)
	}
	if len(original.Pending) != 1 {
		t.Fatalf("real terminal source not populated: %+v", original)
	}
	var source jobstore.WatchSendState
	for _, p := range original.Pending {
		source = *p
	}
	if source.Key.WatchID != registered.WatchID || source.DeliveryID == "" || source.Key.WatchGeneration == "" {
		t.Fatalf("missing source identity: %+v", source)
	}
	snapshot, _ := jm.observeWatchByID(registered.WatchID)
	live := snapshot != nil
	if live {
		t.Fatal("terminal watch still live")
	}
	assertRetirementEvidenceBlocked(t, c, "watch")
	after, err := jm.store.LoadWatchSends()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(original, after) {
		t.Fatal("claim altered original pending watch record")
	}
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatal(err)
	}
	if !requestsContain(adapter.Requests(), source.DeliveryID, "original-send-message") {
		t.Fatal("original pending send never reached provider")
	}
	after, err = jm.store.LoadWatchSends()
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Pending) != 0 {
		t.Fatalf("real turn left pending sends: %+v", after)
	}
	assertRetirementEvidenceEligible(t, c)
}

func TestRetirementSafetyUnreadableJobEvidence(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"malformed", "incomplete-tail", "missing", "directory"} {
		t.Run(fault, func(t *testing.T) {
			root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir()}))
			c := retirementEvidenceController(t, root)
			jm := root.jobManager
			rec, err := jm.createShell(createShellOpts{Command: "original-terminal-source"})
			if err != nil {
				t.Fatal(err)
			}
			if err := jm.finalizeKeptSync(runningJobByID(t, jm, rec.JobID), jobstore.StatusCompleted, "", nil); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(jm.dir, "jobs.jsonl")
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var damaged []byte
			if fault == "missing" || fault == "directory" {
				if err := os.Rename(path, path+".original"); err != nil {
					t.Fatal(err)
				}
				if fault == "directory" {
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				damaged = bytes.Clone(original)
				if fault == "malformed" {
					damaged = append(damaged, []byte("not-json\n")...)
				} else {
					damaged = append(damaged, []byte(`{"kind":`)...)
				}
				if err := os.WriteFile(path, damaged, 0600); err != nil {
					t.Fatal(err)
				}
			}
			claim, state, evidenceErr := c.TryClaim(true)
			var inspectionErr error
			var preserved bool
			if fault == "missing" || fault == "directory" {
				copied, err := os.ReadFile(path + ".original")
				inspectionErr = err
				preserved = bytes.Equal(copied, original)
				if fault == "directory" {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				} else if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("evidence read recreated missing journal: %v", err)
				}
				if err := os.Rename(path+".original", path); err != nil {
					t.Fatal(err)
				}
			} else {
				got, err := os.ReadFile(path)
				inspectionErr = err
				preserved = bytes.Equal(got, damaged)
				if err := os.WriteFile(path, original, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if claim != nil {
				if err := c.Abort(claim, ""); err != nil {
					t.Fatal(err)
				}
			}
			if inspectionErr != nil || !preserved {
				t.Fatalf("evidence read repaired or changed original bytes: %v", inspectionErr)
			}
			if claim != nil || evidenceErr == nil {
				t.Fatalf("unknown required job evidence allowed claim: %+v %v", state, evidenceErr)
			}
			assertRetirementEvidenceEligible(t, c)
		})
	}
}

func TestRetirementSafetyDurableShellNotification(t *testing.T) {
	t.Parallel()
	// The fixture arms a notification retry of its own -- the requeue below --
	// and then reads eligibility, so it runs on a pinned clock: the fake clock
	// is what lets that armed one-shot be settled deterministically before the
	// read, the handshake the sibling retry tests in this file use. On the real
	// clock that one-shot was armed unjoined and fired mid-body whenever the body
	// outran the 250ms retry delay (the failing run's body was 2.17s), which is
	// #4131.
	clk := agenttest.NewFakeClockAt(time.Unix(1_700_000_000, 0))
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("durable receipt acknowledged") })
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk}), withAdapter(adapter))
	c := retirementEvidenceController(t, root)
	jm := root.jobManager
	rec, err := jm.createShell(createShellOpts{Command: "original-durable-shell"})
	if err != nil {
		t.Fatal(err)
	}
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "fixture-settled", nil); err != nil {
		t.Fatal(err)
	}
	before, err := jm.loadStoredJob(rec.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if got := before; got == nil || got.NotifyState != jobstore.NotifyPending || got.TerminalGen == "" {
		t.Fatalf("original receipt missing: %+v", got)
	}
	// The real source owner hands out a queue batch. That is not a durable
	// acknowledgement: the original terminal receipt still owes delivery.
	batch := root.drainJobNotifications()
	if len(batch) != 1 || batch[0].JobID != rec.JobID {
		t.Fatalf("source batch missing: %+v", batch)
	}
	claim, state, claimErr := c.TryClaim(true)
	after, err := jm.loadStoredJob(rec.JobID)
	if claim != nil {
		if err := c.Abort(claim, ""); err != nil {
			t.Fatal(err)
		}
	}
	root.requeueJobNotifications(batch)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatal("claim changed original terminal receipt")
	}
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatal(err)
	}
	settled, err := jm.loadStoredJob(rec.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if got := settled; got == nil || got.TerminalGen != before.TerminalGen || got.NotifyState != jobstore.NotifyDelivered {
		t.Fatalf("original receipt did not settle: %+v", got)
	}
	if !requestsContain(adapter.Requests(), rec.JobID) {
		t.Fatal("original job never reached provider")
	}
	if claimErr != nil || claim != nil {
		t.Fatalf("unacknowledged original durable receipt escaped: %+v %v", state, claimErr)
	}
	// Delivery invalidated the retry generation but did not cancel its timer.
	// Join real background work before measuring admission: even a brief stale
	// lease would increment nextLease and clear eligibleSince (#4504).
	joinRetirementTreeEmitters(root)
	root.pendingJobNotifsMu.Lock()
	retryBefore := root.jobNotifs.RetryState()
	root.pendingJobNotifsMu.Unlock()
	if retryBefore.Active() {
		t.Fatal("delivery did not supersede the armed retry")
	}
	var wakes atomic.Int32
	root.SetNotifyFunc(func() { wakes.Add(1) })
	defer root.SetNotifyFunc(nil)
	wakesBefore := wakes.Load()
	eligibleSince := settleRetirement(c)
	leaseBefore := c.LeaseSequence()
	// Only the notification retry is due here, not the 10m lane sweep.
	armedBefore := clk.PendingCallbacks()
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	if armedAfter := clk.PendingCallbacks(); armedAfter >= armedBefore {
		t.Fatalf("the fixture's armed notification retry did not fire: armed before=%d after=%d", armedBefore, armedAfter)
	}
	leaseAfter := c.LeaseSequence()
	state = c.Snapshot()
	if leaseAfter != leaseBefore || len(state.Blockers) != 0 {
		t.Errorf("superseded retry took retirement admission: leases before=%d after=%d blockers=%+v", leaseBefore, leaseAfter, state.Blockers)
	}
	if !state.EligibleSince.Equal(eligibleSince) {
		t.Errorf("superseded retry reset idle eligibility: before=%v after=%v", eligibleSince, state.EligibleSince)
	}
	root.pendingJobNotifsMu.Lock()
	retryAfter, callbacks, pending := root.jobNotifs.RetryState(), root.jobNotifyCallbacks, len(pendingJobNotifications(&root.jobNotifs))
	root.pendingJobNotifsMu.Unlock()
	if retryAfter != retryBefore || callbacks != 0 || pending != 0 || wakes.Load() != wakesBefore {
		t.Errorf("superseded retry did work: retry before=%+v after=%+v callbacks=%d pending=%d wakes=%d before=%d", retryBefore, retryAfter, callbacks, pending, wakes.Load(), wakesBefore)
	}
	assertRetirementEvidenceEligible(t, c)
}

func TestRetirementSafetyColdGoal(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	if err := root.Rename("cold-goal-root"); err != nil {
		t.Fatal(err)
	}
	d := retirementIdleDelegate(t, root)
	child := tree.residentDelegateRuntime(d.DelegateID)
	if child == nil {
		t.Fatal("original idle runtime missing")
	}
	if err := child.Rename("cold-goal-child"); err != nil {
		t.Fatal(err)
	}
	firstClaim, firstState, err := c.TryClaim(true)
	if err != nil || firstClaim == nil {
		t.Fatalf("settled original delegate not eligible: %+v %v", firstState, err)
	}
	_, refused := child.SetGoal(t.Context(), "original-cold-goal-objective")
	if err := c.Abort(firstClaim, ""); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(refused, ErrRetirementUnavailable) || child.Meta().Goal != nil {
		t.Fatalf("claim-first mutated original goal: %v %+v", refused, child.Meta().Goal)
	}
	if _, err := child.SetGoal(t.Context(), "original-cold-goal-objective"); err != nil {
		t.Fatal(err)
	}
	if err := root.reclaimDelegateRuntimeCapacity(tree.maxRetainedTerminal); err != nil {
		t.Fatal(err)
	}
	if tree.residentDelegateRuntime(d.DelegateID) != nil || root.subagents.get(d.ChildSessionID) != nil {
		t.Fatal("real reclamation did not make delegate cold")
	}
	original, err := schema.LoadSessionMeta(root.stateDir, d.ChildSessionID)
	if err != nil || original.Goal == nil || original.Goal.Objective != "original-cold-goal-objective" || original.Goal.Status != "active" {
		t.Fatalf("original goal was not durably retained by actual reclamation: %+v %v", original.Goal, err)
	}
	claim, state, evidenceErr := c.TryClaim(true)
	if claim != nil {
		if err := c.Abort(claim, ""); err != nil {
			t.Fatal(err)
		}
	}
	after, err := schema.LoadSessionMeta(root.stateDir, d.ChildSessionID)
	if err != nil || !reflect.DeepEqual(after, original) || tree.residentDelegateRuntime(d.DelegateID) != nil {
		t.Fatalf("claim changed original cold source or materialized runtime: %v", err)
	}
	if claim != nil || evidenceErr != nil || !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "autonomous" && b.SessionID == d.ChildSessionID
	}) {
		t.Fatalf("original cold active goal escaped: %+v %v", state, evidenceErr)
	}
	entered, resume := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-resume:
		default:
			close(resume)
		}
	}()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		close(entered)
		<-resume
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: "complete-original-cold-goal", Name: "update_goal", Type: "function", Arguments: []byte(`{"status":"complete","intent":"completing original objective"}`)})
	}, func(llm.Request) llm.Response { return communicateWithDefaultOutput("original-cold-goal-result") }, func(llm.Request) llm.Response { return communicateWithDefaultOutput("original-cold-goal-delivered") })
	root.client.Register(adapter)
	outcome := (delegateRuntime{owner: root}).send(t.Context(), d.DelegateID, "complete-original-cold-goal", 0)
	if outcome.result.Err != nil {
		t.Fatal(outcome.result.Err)
	}
	testwait.Receive(t, "the restored delegate to reach the provider", entered)
	restored := tree.residentDelegateRuntime(d.DelegateID)
	if restored == nil || restored == child || !reflect.DeepEqual(restored.Meta().Goal, original.Goal) {
		t.Fatal("real restoration did not retain the original goal")
	}
	assertRetirementEvidenceBlocked(t, c, "autonomous")
	close(resume)
	retirementSettleDelegate(t, root, d)
	settled := restored.Meta().Goal
	if settled == nil || settled.Objective != original.Goal.Objective || settled.Status != "complete" {
		t.Fatalf("actual resumed tool did not settle original goal: %+v", settled)
	}
	if err := root.reclaimDelegateRuntimeCapacity(tree.maxRetainedTerminal); err != nil {
		t.Fatal(err)
	}
	terminal, err := schema.LoadSessionMeta(root.stateDir, d.ChildSessionID)
	if err != nil {
		t.Fatal(err)
	}
	// GoalSnapshot is a JSON contract: unmarshalling preserves the timestamp
	// instant but not time.Time's Local location pointer. Compare every field
	// through the actual schema encoding, not internal time representation.
	wantGoal, err := json.Marshal(settled)
	if err != nil {
		t.Fatal(err)
	}
	gotGoal, err := json.Marshal(terminal.Goal)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotGoal, wantGoal) || tree.residentDelegateRuntime(d.DelegateID) != nil {
		t.Fatalf("original terminal goal not durably retained cold: persisted=%#v runtime=%#v resident=%p err=%v", terminal.Goal, settled, tree.residentDelegateRuntime(d.DelegateID), err)
	}
	assertRetirementEvidenceEligible(t, c)
}

func TestRetirementSafetyColdJobEvidence(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	if err := root.reclaimDelegateRuntimeCapacity(tree.maxRetainedTerminal); err != nil {
		t.Fatal(err)
	}
	if tree.residentDelegateRuntime(d.DelegateID) != nil || root.subagents.get(d.ChildSessionID) != nil {
		t.Fatal("real reclamation did not make delegate cold")
	}
	assertRetirementEvidenceEligible(t, c)
	path := filepath.Join(jobsDir(root.stateDir, d.ChildSessionID), "jobs.jsonl")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	damaged := append(bytes.Clone(original), []byte(`{"kind":`)...)
	if err := os.WriteFile(path, damaged, 0600); err != nil {
		t.Fatal(err)
	}
	claim, state, evidenceErr := c.TryClaim(true)
	after, readErr := os.ReadFile(path)
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	if claim != nil {
		if err := c.Abort(claim, ""); err != nil {
			t.Fatal(err)
		}
	}
	if readErr != nil || !bytes.Equal(after, damaged) {
		t.Fatalf("cold evidence repaired original journal: %v", readErr)
	}
	if claim != nil || evidenceErr == nil {
		t.Fatalf("unknown cold job evidence escaped: %+v %v", state, evidenceErr)
	}
	if tree.residentDelegateRuntime(d.DelegateID) != nil {
		t.Fatal("evidence check materialized cold runtime")
	}
	assertRetirementEvidenceEligible(t, c)
}

// TestRetirementEvidenceStableWatchSettlementPending drives the real stable
// watch drain to a superseded source-acknowledgement failure so the exact
// delivery receipt and settlement retry outlive every watch projection the
// collector already had: the live config, its pending sends, and the terminal
// flush are then cleared for real while the receipt and retry remain.
func TestRetirementEvidenceStableWatchSettlementPending(t *testing.T) {
	fs := newAttentionSyncBarrierFS()
	fixture := newStableWatchRuntimeFixture(t, fs)
	old, _, originalAppend := seedSupersededStableWatchAckFailure(t, fixture, fs)
	jm := fixture.sourceJM
	receiptHeld := jm.stableWatchReceipt(old.DeliveryID) != nil
	jm.mu.Lock()
	retryHeld := jm.watchSends.HasRetry(old.DeliveryID)
	jm.mu.Unlock()
	if !receiptHeld || !retryHeld {
		t.Fatalf("superseded acknowledgement failure did not retain receipt and retry: receipt=%v retry=%v", receiptHeld, retryHeld)
	}
	cfg := fixture.onlyWatchConfig(t)
	if _, err := jm.clearWatchByIDMatching(cfg.watchID, func(*watchConfig) bool { return true }, true); err != nil {
		t.Fatalf("clear watch: %v", err)
	}
	residual := len(jm.watchStatusSnapshots()) != 0 || jm.hasRuntimeObligations()
	jm.mu.Lock()
	stillRetrying := jm.watchSends.HasRetry(old.DeliveryID)
	stillReceipt := jm.watchSends.HasReceipts()
	jm.mu.Unlock()
	if residual {
		t.Fatal("cleared watch left live, terminal, or running projections that mask settlement evidence")
	}
	if !stillRetrying || !stillReceipt {
		t.Fatalf("watch clear erased settlement state: retries=%v receipts=%v", stillRetrying, stillReceipt)
	}
	blockers, err := fixture.source.retirementEvidence()
	if err != nil {
		t.Fatalf("collect evidence over pending settlement: %v", err)
	}
	if !slices.Equal(blockers, []RetirementBlocker{{Category: "watch", SessionID: fixture.source.ID()}}) {
		t.Fatalf("claimed watch delivery and settlement retry escaped evidence: %+v", blockers)
	}
	// Real settlement: the original acknowledgement append succeeds now, the
	// exact retry and receipt are consumed, and evidence goes quiet.
	jm.appendEvent = originalAppend
	settled, err := jm.retryStableWatchSettlements()
	if err != nil || !settled {
		t.Fatalf("settle original retry: settled=%v err=%v", settled, err)
	}
	if jm.hasPendingStableWatchSettlementRetry() {
		t.Fatal("settled retry still pending")
	}
	jm.mu.Lock()
	receiptsLeft := jm.watchSends.HasReceipts()
	jm.mu.Unlock()
	if receiptsLeft {
		t.Fatal("settlement left receipts behind")
	}
	blockers, err = fixture.source.retirementEvidence()
	if err != nil {
		t.Fatalf("collect evidence after settlement: %v", err)
	}
	if len(blockers) != 0 {
		t.Fatalf("settled watch delivery still blocks: %+v", blockers)
	}
	journal, err := jm.store.LoadEvents()
	if err != nil {
		t.Fatalf("load source journal: %v", err)
	}
	if got := countExactWatchSendEvents(journal, jobstore.EventWatchSendDelivered, old); got != 1 {
		t.Fatalf("original acknowledgement count = %d, want exactly 1", got)
	}
}

// retirementHeldAttentionAdapter holds every agent turn at the LLM boundary
// until release closes, signalling started on the first one, so a test can
// keep a delegate's attention generation in flight for as long as it asserts.
// Structured-output calls (the session namer's JSON-schema requests, which
// share this provider when no cheap model is configured and may still be in
// flight from earlier turns) pass straight through: started must mean the
// attention generation reached the provider, not a namer.
type retirementHeldAttentionAdapter struct {
	retirementDelegateAdapter
	started   chan struct{}
	release   chan struct{}
	startOnce sync.Once
}

func (a *retirementHeldAttentionAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if req.ResponseFormat != nil {
		return a.retirementDelegateAdapter.Complete(ctx, req)
	}
	a.startOnce.Do(func() { close(a.started) })
	select {
	case <-a.release:
		return a.retirementDelegateAdapter.Complete(ctx, req)
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	}
}

// TestRetirementSafetyNotificationPinsDelegateResident documents the cold
// notification boundary: a delegate child's shell completion is delivered
// through the durable stable-attention stream at finalize, and production
// reclamation refuses to make a child that still owes that attention cold,
// so the obligation stays on the resident evidence path.
//
// Arming the attention drives the child synchronously inside finalize: the
// parent reserves and commits an attention generation and launches its run
// before finalize returns. The obligation then lives on the child only until
// that run finishes and its outcome is delivered to the root, after which the
// child is quiescent and legitimately reclaimable. The provider holds the
// attention generation in flight so the pin is asserted while the child
// provably owns the obligation, not at whatever settlement stage the run
// happens to have reached.
func TestRetirementSafetyNotificationPinsDelegateResident(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	child := tree.residentDelegateRuntime(d.DelegateID)
	if child == nil || child.jobManager == nil {
		t.Fatal("original idle runtime or its job manager missing")
	}
	held := &retirementHeldAttentionAdapter{
		retirementDelegateAdapter: retirementDelegateAdapter{fakeAdapter{name: "openai"}},
		started:                   make(chan struct{}),
		release:                   make(chan struct{}),
	}
	root.client.Register(held)
	released := false
	defer func() {
		if !released {
			close(held.release)
		}
	}()
	rec, err := child.jobManager.createShell(createShellOpts{Command: "original-pinned-shell"})
	if err != nil {
		t.Fatal(err)
	}
	if err := child.jobManager.finalize(rec.JobID, jobstore.StatusCompleted, "pin-fixture-settled", nil); err != nil {
		t.Fatal(err)
	}
	recs, err := child.jobManager.loadStoredJob(rec.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if recs == nil || recs.NotifyState != jobstore.NotifyDelivered || recs.TerminalGen == "" {
		t.Fatalf("original shell completion not stably delivered: %+v", recs)
	}
	retirementAwait(t, held.started)
	sub := root.subagents.get(d.ChildSessionID)
	if sub == nil {
		t.Fatal("original child missing from root manager while its attention generation runs")
	}
	sub.mu.Lock()
	attentionRunDone := sub.done
	sub.mu.Unlock()
	if err := root.reclaimDelegateRuntimeCapacity(tree.maxRetainedTerminal); err != nil {
		t.Fatal(err)
	}
	if tree.residentDelegateRuntime(d.DelegateID) == nil {
		t.Fatal("pending shell attention did not pin the delegate resident")
	}
	// A TryClaim whose evidence collection races the still-settling durable
	// attention stream legitimately returns errDelegateTargetBusy — the tree
	// version moved mid-collection; that is
	// a retry signal, never an escape. The pin holds when every attempt
	// refuses and a settled attempt still names the original owner.
	settledRefusal := func(stage string) RetirementSnapshot {
		t.Helper()
		var state RetirementSnapshot
		testwait.Until(t, stage+" refusal settles", func() bool {
			claim, got, err := c.TryClaim(true)
			if claim != nil {
				if abortErr := c.Abort(claim, ""); abortErr != nil {
					t.Fatal(abortErr)
				}
				t.Fatalf("%s: pinned shell attention escaped: %+v", stage, got)
			}
			state = got
			return err == nil
		})
		return state
	}
	// While the attention generation is held, the obligation belongs to the
	// original delegate child and nothing else.
	state := settledRefusal("held attention generation")
	if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.DelegateID == d.DelegateID || b.SessionID == d.ChildSessionID
	}) {
		t.Fatalf("held attention generation lost its original owner: %+v", state)
	}
	close(held.release)
	released = true
	retirementAwait(t, attentionRunDone)
	state = settledRefusal("finished attention generation")
	// Once the run finishes, the obligation's owner at the settled instant
	// is timing-dependent: an outcome still being delivered blocks with the
	// original DelegateID, while an outcome already delivered blocks with
	// root-owned work. All name the original root/child pair; an empty or
	// foreign-owned refusal would mean the obligation was lost.
	if len(state.Blockers) == 0 {
		t.Fatalf("pinned shell attention escaped with empty blockers: %+v", state)
	}
	for _, b := range state.Blockers {
		if b.DelegateID != d.DelegateID && b.SessionID != root.id && b.SessionID != d.ChildSessionID {
			t.Fatalf("pinned shell attention lost its original owner: %+v", state)
		}
	}
}

// A resident delegate child whose job manager still runs a shell blocks
// retirement through the resident evidence walk, and the blocker names the
// original owner — the child's session — not the root. Mirrored cold side:
// TestRetirementSafetyColdJobWatchContent.
func TestRetirementSafetyDescendantShellResidentRunning(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	child := tree.residentDelegateRuntime(d.DelegateID)
	if child == nil || child.jobManager == nil {
		t.Fatal("original idle runtime or its job manager missing")
	}
	rec, err := child.jobManager.createShell(createShellOpts{Command: "original-resident-running-shell"})
	if err != nil {
		t.Fatal(err)
	}
	runningRun, _, _ := child.jobManager.recordForRead(rec.JobID)
	running := runningRun != nil
	if !running {
		t.Fatal("original shell not resident-running")
	}
	claim, state, err := c.TryClaim(true)
	if claim != nil {
		if abortErr := c.Abort(claim, ""); abortErr != nil {
			t.Fatal(abortErr)
		}
	}
	if claim != nil || err != nil {
		t.Fatalf("resident running shell escaped: %+v %v", state, err)
	}
	if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "job" && b.SessionID == d.ChildSessionID
	}) {
		t.Fatalf("running shell evidence lost its original owner: %+v", state)
	}
}

// TestRetirementSafetyColdJobWatchContent seeds a real active repeating timer
// and a real running shell on a resident delegate child, then crashes: runtime
// handles are abandoned and every store closes without teardown appends, so
// the durable journal keeps exactly what a dead daemon leaves — an active
// watch and a nonterminal job. (Clean reclamation can never produce this
// state: its teardown durably clears watches, and pending attention pins the
// delegate resident.) A real daemon restart — the same root session resumed
// from its durable meta over the same state dir — enumerates the cold member
// and must block retirement on both obligations, each through its real owner:
// boot reconciliation adopts the crashed shell into durable transcript
// attention, while the active watch stays in the cold journal and has no
// other evidence owner than the cold fold.
func TestRetirementSafetyColdJobWatchContent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root1 := newQueuePersistTestSession(t, dir)
	d := retirementIdleDelegate(t, root1)
	tree1 := root1.delegateController
	child := tree1.residentDelegateRuntime(d.DelegateID)
	if child == nil || child.jobManager == nil {
		t.Fatal("original idle runtime or its job manager missing")
	}
	registered, err := child.jobManager.configureWatch(watch.Request{Target: "caller", Source: "self", RepeatSeconds: 3600, Note: "original-cold-watch"})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := child.jobManager.createShell(createShellOpts{Command: "sleep 60", Description: "original-cold-shell"})
	if err != nil {
		t.Fatal(err)
	}
	watches, err := child.jobManager.store.LoadWatches()
	if err != nil {
		t.Fatal(err)
	}
	if watches[registered.WatchID] == nil || !watches[registered.WatchID].Active {
		t.Fatalf("original watch not durably active: %+v", watches[registered.WatchID])
	}
	meta := root1.Meta()
	journalPath := filepath.Join(jobsDir(dir, d.ChildSessionID), "jobs.jsonl")

	// Crash: abandon runtime handles and close stores with no teardown
	// appends. root1 is intentionally never Close()d — its child teardown
	// would durably clear the watch and erase the state under test.
	child.jobManager.abandonRunningJobs()
	if err := child.jobManager.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}
	if err := root1.jobManager.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}
	if err := child.closeAttachedTranscript(); err != nil {
		t.Fatal(err)
	}
	if err := root1.closeAttachedTranscript(); err != nil {
		t.Fatal(err)
	}
	// The crash fixture must genuinely leave the shell nonterminal on disk.
	crashEvents, _, err := jobstore.ScanEventsFrom(context.Background(), journalPath, 0, jobstore.ScanLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if crashed := jobstore.Fold(crashEvents)[rec.JobID]; crashed == nil || crashed.Status.IsTerminal() {
		t.Fatalf("crash fixture lost the original running shell: %+v", crashed)
	}

	// Daemon restart: resume the same root session from its durable meta over
	// the same state dir. The restarted delegate controller folds its journal
	// with an empty live map, so the member is enumerated cold for real.
	client2 := llm.NewClient()
	client2.Register(&fakeAdapter{name: "openai"})
	root2, err := RestoreSessionFromMetaWithConfig(client2, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer root2.Close()
	rc, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.AttachRoot(root2); err != nil {
		t.Fatal(err)
	}
	tree2 := root2.delegateController
	if tree2 == nil {
		t.Fatal("restored root missing delegate controller")
	}
	// Boot reconciliation adopts the crashed shell durably: a terminal record
	// with a delivered notification, and exactly one pending stable attention
	// entry naming the original job and its terminal generation.
	postEvents, _, err := jobstore.ScanEventsFrom(context.Background(), journalPath, 0, jobstore.ScanLimits{})
	if err != nil {
		t.Fatal(err)
	}
	repaired := jobstore.Fold(postEvents)[rec.JobID]
	if repaired == nil || !repaired.Status.IsTerminal() || repaired.NotifyState != jobstore.NotifyDelivered || repaired.TerminalGen == "" {
		t.Fatalf("restart did not durably reconcile original crashed shell: %+v", repaired)
	}
	tree2.mu.Lock()
	desc := tree2.durable[d.DelegateID].Descriptor
	tree2.mu.Unlock()
	transcriptPath, transcriptSessionID, err := delivery.DelegateTranscriptPathFromRef(dir, desc.TranscriptRef)
	if err != nil || transcriptSessionID != d.ChildSessionID {
		t.Fatalf("original transcript ref: %q %v", transcriptSessionID, err)
	}
	attn, err := attentionReader.Existing(transcriptPath, d.ChildSessionID)
	if err != nil {
		t.Fatal(err)
	}
	pending := attn.PendingIDs()
	wantAttention := job.ShellAttentionID(rec.JobID, repaired.TerminalGen)
	if len(pending) != 1 || pending[0] != wantAttention {
		t.Fatalf("restart attention fold = %v, want exactly %q", pending, wantAttention)
	}
	journalBaseline, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	transcriptBaseline, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatal(err)
	}
	claim, state, evidenceErr := rc.TryClaim(true)
	if claim != nil {
		if err := rc.Abort(claim, ""); err != nil {
			t.Fatal(err)
		}
	}
	// The active watch is projected from the cold journal itself; the crashed
	// shell's obligation is the durable attention recorded by reconciliation.
	if claim != nil || evidenceErr != nil ||
		!slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
			return b.Category == "watch" && b.SessionID == d.ChildSessionID && b.DelegateID == d.DelegateID
		}) ||
		!slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
			return b.Category == "delegate" && b.DelegateID == d.DelegateID
		}) {
		t.Fatalf("original cold crash content escaped: %+v %v", state, evidenceErr)
	}
	if after, readErr := os.ReadFile(journalPath); readErr != nil || !bytes.Equal(after, journalBaseline) {
		t.Fatalf("evidence changed original cold journal: %v", readErr)
	}
	if after, readErr := os.ReadFile(transcriptPath); readErr != nil || !bytes.Equal(after, transcriptBaseline) {
		t.Fatalf("evidence changed original cold transcript: %v", readErr)
	}
	if tree2.residentDelegateRuntime(d.DelegateID) != nil {
		t.Fatal("evidence check materialized cold runtime")
	}

	// Settle for real: materialize the original delegate through the restored
	// root, let restore reconcile the crashed shell, and clear the original
	// watch through the resident API.
	client2.Register(&retirementDelegateAdapter{name: "openai"})
	outcome := (delegateRuntime{owner: root2}).send(t.Context(), d.DelegateID, "settle-original-cold-content", 0)
	if outcome.result.Err != nil {
		t.Fatal(outcome.result.Err)
	}
	restored := tree2.residentDelegateRuntime(d.DelegateID)
	if restored == nil || restored.jobManager == nil {
		t.Fatal("real restoration did not occur")
	}
	recs, err := restored.jobManager.loadStoredJob(rec.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if got := recs; got == nil || got.Status != repaired.Status || got.TerminalGen != repaired.TerminalGen {
		t.Fatalf("restored original shell lost its reconciled identity: got %+v want %+v", got, repaired)
	}
	if _, err := restored.jobManager.clearWatchByID(registered.WatchID); err != nil {
		t.Fatal(err)
	}
	settled, err := restored.jobManager.store.LoadWatches()
	if err != nil {
		t.Fatal(err)
	}
	if got := settled[registered.WatchID]; got == nil || got.Active {
		t.Fatalf("restored original watch not cleared: %+v", got)
	}
	retirementSettleDelegate(t, root2, d)
	if _, err := root2.ProcessInput(context.Background(), "drain-original-crash-attention", nil); err != nil {
		t.Fatal(err)
	}
	// The store queue is the authority; the transcript keeps the steering
	// turns as rendered history.
	settledAttn := pendingAttentionRowsForTest(t, tree2, d.DelegateID)
	if len(settledAttn) != 0 {
		t.Fatalf("settled delegate still owes original shell attention: %#v", settledAttn)
	}
	if err := root2.reclaimDelegateRuntimeCapacity(tree2.maxRetainedTerminal); err != nil {
		t.Fatal(err)
	}
	if tree2.residentDelegateRuntime(d.DelegateID) != nil {
		t.Fatal("settled original did not go cold again")
	}
	assertRetirementEvidenceEligible(t, rc)
}

// The manage_worktree dispatch holds one environment admission for the whole
// call (session_tools_worktree.go: beginOp around every operation), so a held
// claim refuses a create before any git runs, an in-flight create blocks the
// claim, and the rollback a failed enter owes keeps its own admission — named
// for the rollback — until the lane is gone. Drives the registered tool
// surface over the scripted git boundary; lane creation and rollback effects
// are asserted on the real registry/sidecar state.
func TestRetirementEnvironmentWorktreeCreate(t *testing.T) {
	t.Parallel()
	t.Run("claim-first", func(t *testing.T) {
		sr := newScriptedLaneRepo(t)
		r := sr.wt()
		c := retirementEvidenceController(t, r.s)
		assertRetirementEvidenceEligible(t, c)
		claim, state, err := c.TryClaim(true)
		if err != nil || claim == nil {
			t.Fatalf("claim: %+v, %v", state, err)
		}
		if _, err := r.create(t, map[string]any{"name": "lane"}); !errors.Is(err, errWorktreeOpWhileClosing) {
			t.Fatalf("create under claim = %v, want refusal", err)
		}
		if calls := sr.gitCalls(); len(calls) != 0 {
			t.Fatalf("refused create performed git: %v", calls)
		}
		if labels := r.s.outstandingEnvWork(); len(labels) != 0 {
			t.Fatalf("refused create leaked admissions: %v", labels)
		}
		if err := c.Abort(claim, ""); err != nil {
			t.Fatal(err)
		}
		path, _ := createLaneExpectations(t, r, "lane")
		if _, err := r.create(t, map[string]any{"name": "lane"}); err != nil {
			t.Fatalf("post-release create: %v", err)
		}
		if !sr.lanePresent(path) {
			t.Fatal("post-release create did not register the lane")
		}
		assertRetirementEvidenceEligible(t, c)
	})

	t.Run("work-first", func(t *testing.T) {
		sr := newScriptedLaneRepo(t)
		r := sr.wt()
		c := retirementEvidenceController(t, r.s)
		entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		var once sync.Once
		sr.wrapRunner(func(next worktree.GitRunner, args []string) (string, error) {
			once.Do(func() { close(entered); <-resume })
			return next(args...)
		})
		go func() {
			rt := r.s.reg.Get("manage_worktree")
			_, err := rt.Exec(context.Background(), r.s.currentEnv(), map[string]any{"operation": "create", "name": "lane"})
			done <- err
		}()
		defer func() {
			select {
			case <-resume:
			default:
				close(resume)
			}
			// The main path consumes done on its way through; a tripwire exit
			// leaves the buffered result unread. Never block here either way.
			select {
			case <-done:
			default:
			}
		}()
		testwait.Receive(t, "the create to reach the git boundary", entered)
		assertRetirementEvidenceBlocked(t, c, "environment")
		close(resume)
		if err := <-done; err != nil {
			t.Fatalf("in-flight create: %v", err)
		}
		path, _ := createLaneExpectations(t, r, "lane")
		if !sr.lanePresent(path) {
			t.Fatal("resumed create did not register the lane")
		}
		assertRetirementEvidenceEligible(t, c)
	})

	t.Run("rollback", func(t *testing.T) {
		sr := newScriptedLaneRepo(t)
		r := sr.wt()
		path, sidecar := createLaneExpectations(t, r, "lane")
		boom := errors.New("injected enter failure")
		installWorktreeSeams(t, r.s, worktreeTestSeams{enterWorktree: func(string, bool) error { return boom }})
		c := retirementEvidenceController(t, r.s)
		entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		var holding atomic.Bool
		sr.wrapRunner(func(next worktree.GitRunner, args []string) (string, error) {
			// The rollback's first command is the lane unlock; hold there so the
			// claim observes the rollback's own admission, not the create's.
			if len(args) == 3 && args[0] == "worktree" && args[1] == "unlock" && args[2] == path && holding.CompareAndSwap(false, true) {
				close(entered)
				<-resume
			}
			return next(args...)
		})
		go func() {
			rt := r.s.reg.Get("manage_worktree")
			_, err := rt.Exec(context.Background(), r.s.currentEnv(), map[string]any{"operation": "create", "name": "lane"})
			done <- err
		}()
		defer func() {
			select {
			case <-resume:
			default:
				close(resume)
			}
			// The main path consumes done on its way through; a tripwire exit
			// leaves the buffered result unread. Never block here either way.
			select {
			case <-done:
			default:
			}
		}()
		testwait.Receive(t, "the rollback to run its lane unlock", entered)
		assertRetirementEvidenceBlocked(t, c, "environment")
		if labels := r.s.outstandingEnvWork(); !slices.Contains(labels, "create rollback for "+path) {
			t.Fatalf("rollback admission not named for the rollback: %v", labels)
		}
		close(resume)
		if err := <-done; !errors.Is(err, boom) {
			t.Fatalf("create error = %v, want the injected %v", err, boom)
		}
		assertLaneRolledBack(t, sr, r, "lane", path, sidecar)
		assertRetirementEvidenceEligible(t, c)
	})
}

func TestRetirementWatchFiredRepeating(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClockAt(time.Unix(1_700_000_000, 0))
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return quietYieldResponse("first-repeat-ack", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		func(llm.Request) llm.Response {
			return quietYieldResponse("second-repeat-ack", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	)
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), clock: clk}), withAdapter(adapter))
	c := retirementEvidenceController(t, root)
	registered, err := root.jobManager.configureWatch(watch.Request{Target: "caller", Source: "self", RepeatSeconds: 60, Note: "repeating-timer-note"})
	if err != nil {
		t.Fatal(err)
	}
	jm := root.jobManager
	jm.mu.Lock()
	key, cfg, ok := jm.watchConfigByIDLocked(registered.WatchID)
	jm.mu.Unlock()
	if !ok {
		t.Fatal("timer not registered")
	}

	// First tick: the fire delivers a non-terminal notification and keeps the
	// timer armed; both the live registration and the pending frame block.
	if keep := jm.fireProgressTick(key, cfg); !keep {
		t.Fatal("repeating tick stopped the timer")
	}
	root.pendingJobNotifsMu.Lock()
	pending := pendingJobNotifications(&root.jobNotifs)
	root.pendingJobNotifsMu.Unlock()
	if len(pending) != 1 || pending[0].WatchID != registered.WatchID || pending[0].Terminal ||
		pending[0].Note != "repeating-timer-note" || pending[0].Fires != 1 || pending[0].IntervalSeconds != 60 {
		t.Fatalf("repeating tick notification wrong: %+v", pending)
	}
	assertRetirementEvidenceBlocked(t, c, "watch")
	assertRetirementEvidenceBlocked(t, c, "notification")

	// Settling the frame clears only the notification blocker; the live
	// registration keeps retirement blocked.
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatal(err)
	}
	if !requestsContain(adapter.Requests(), registered.WatchID, "repeating-timer-note") {
		t.Fatal("repeating frame did not reach provider")
	}
	if root.peekNotifications() != 0 {
		t.Fatal("real notification turn did not settle repeating tick")
	}
	assertRetirementEvidenceBlocked(t, c, "watch")

	// A second tick after settlement proves the timer survived retirement
	// pressure: it delivers again and stays armed.
	if keep := jm.fireProgressTick(key, cfg); !keep {
		t.Fatal("second repeating tick stopped the timer")
	}
	root.pendingJobNotifsMu.Lock()
	second := pendingJobNotifications(&root.jobNotifs)
	root.pendingJobNotifsMu.Unlock()
	if len(second) != 1 || second[0].WatchID != registered.WatchID || second[0].Terminal || second[0].Note != "repeating-timer-note" {
		t.Fatalf("second tick notification wrong: %+v", second)
	}
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatal(err)
	}
	if root.peekNotifications() != 0 {
		t.Fatal("second frame did not settle")
	}
	// Clearing through admission removes the last blocker.
	if _, err := jm.clearWatchByID(registered.WatchID); err != nil {
		t.Fatal(err)
	}
	assertRetirementEvidenceEligible(t, c)
}
