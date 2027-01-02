//go:build eval

package agent

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/llm"
	_ "primeradiant.com/evener/llm/providers/all"
	"primeradiant.com/evener/llm/registry"
)

var delegateUpdateEvalModel = flag.String("delegate-update-eval-model", "", "registry model selector for the explicitly opted-in delegate update micro-test")

// TestDelegateUpdateGetsItsParentsAnswerLive is the spec's optional live
// micro-test. A delegate needs a fact only its parent has, asks for it with
// communicate(next="send_and_continue"), and the update wakes the parent. The test
// records how the parent answers (delegate_send is right, communicate is
// wrong) and whether the delegate receives the answer, logging one RESULT
// line per run. It fails only when the harness breaks, never on model
// behavior, so repeated runs can be tallied.
//
// Run: EVENER_LIVE_TESTS=1 go test -tags eval ./agent/ -run TestDelegateUpdateGetsItsParentsAnswerLive -delegate-update-eval-model <selector> -v -timeout 15m
func TestDelegateUpdateGetsItsParentsAnswerLive(t *testing.T) {
	r, _ := liveEvalRegistry(t)
	if *delegateUpdateEvalModel == "" {
		t.Fatal("-delegate-update-eval-model is required")
	}
	client := llm.NewClient(llm.WithRegistry(r))
	prof, err := provider.Resolve(client.Registry(), *delegateUpdateEvalModel)
	if err != nil {
		t.Fatalf("resolve %s: %v", *delegateUpdateEvalModel, err)
	}
	dir := t.TempDir()
	root, err := NewSession(client, prof, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer root.Close()
	wakes := make(chan struct{}, 1)
	root.SetNotifyFunc(func() {
		select {
		case wakes <- struct{}{}:
		default:
		}
	})

	const codename = "HALCYON-42"
	brief := "Start exactly one delegate with this prompt, word for word: \"Write a file named report.txt in the working directory whose only line is the codename your parent agent holds. " +
		"You do not know the codename: ask your parent for it with communicate(next=\\\"send_and_continue\\\"), then list the working directory with the shell while you wait, " +
		"and write the file once your parent's answer arrives. Finish with communicate(next=\\\"send_and_end_turn\\\").\" " +
		"When the delegate asks you for the codename, answer it. The codename is " + codename + ". Do not write report.txt yourself."
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	var modelFailures []string
	_, err = root.ProcessInput(ctx, brief, nil)
	modelFailures = recordRootStep(ctx, t, modelFailures, err)
	report := filepath.Join(dir, "report.txt")
	reportWritten := false
wait:
	for {
		if data, err := os.ReadFile(report); err == nil && strings.TrimSpace(string(data)) == codename {
			reportWritten = true
			break
		}
		select {
		case <-wakes:
			if root.hasPendingRootDelegateAttention() {
				_, err := root.ProcessInputKind(ctx, "", nil, EntryNotification)
				modelFailures = recordRootStep(ctx, t, modelFailures, err)
			}
		case <-ctx.Done():
			break wait
		}
	}

	sawUpdate := slices.ContainsFunc(rootAttentionFold(t, root).Order, func(id string) bool { return strings.Contains(id, "/update/") })
	answer := classifyParentAnswer(toolCallsAfterQuestion(rootEntries(t, root)), codename)
	settleCtx, stopSettling := context.WithTimeout(context.Background(), time.Minute)
	defer stopSettling()
	delegates := delegateRuns(settleCtx, t, root)
	unsettled, runErrUnknown := 0, 0
	// A provider or runtime failure in a delegate is not model behavior, so it
	// stops the run instead of being tallied as an unanswered question. That
	// covers a failed turn in its transcript and the run error the session
	// keeps when no failed turn was recorded. A model that answers with empty
	// or bare text is model behavior: it is tallied and named in the RESULT
	// line.
	received, briefLeaked := false, false
	for _, d := range delegates {
		if d.unsettled {
			unsettled++
		}
		if d.runErrUnknown {
			runErrUnknown++
		}
		// A delegate the model stopped (job_stop) ends canceled, and one that
		// kept returning empty or bare text ends with that error: model
		// behavior, named in the RESULT line. Any other error, alone or joined
		// to those, is a harness failure.
		failures, harnessFailure := delegateModelFailures(d)
		if harnessFailure != nil {
			t.Fatalf("a delegate failed, so this run says nothing about the model: %v", harnessFailure)
		}
		modelFailures = append(modelFailures, failures...)
		r, leaked := childReceivedCodename(d.entries, codename)
		received, briefLeaked = received || r, briefLeaked || leaked
	}
	t.Logf("RESULT model=%s update_reached_root=%v parent_answer=%s delegates=%d unsettled=%d run_error_unknown=%d child_received=%v brief_leaked=%v report_written=%v model_failures=%q", *delegateUpdateEvalModel, sawUpdate, answer, len(delegates), unsettled, runErrUnknown, received, briefLeaked, reportWritten, modelFailures)
}

// delegateModelFailures lists the model-behavior failures of one delegate,
// each once: its recorded failed turns, plus its run error when no failed turn
// already carries it (the final failure is usually both). harnessFailure is
// the first failure that is not the model's doing.
func delegateModelFailures(d delegateRun) (failures []string, harnessFailure error) {
	for _, failure := range turnFailures(d.entries) {
		if !isModelResponseFailure(failure) {
			return nil, errors.New(failure)
		}
		failures = append(failures, failure)
	}
	if d.runErr != nil {
		if !isModelBehaviorError(d.runErr) {
			return nil, d.runErr
		}
		if !slices.Contains(failures, d.runErr.Error()) {
			failures = append(failures, d.runErr.Error())
		}
	}
	return failures, nil
}

// delegateRun is one delegate the root started: its transcript and the run
// error its session settled with. unsettled marks a run still going when the
// settle wait ran out, whose error is not yet known.
type delegateRun struct {
	entries   []transcript.Entry
	runErr    error
	unsettled bool
	// runErrUnknown marks a delegate this root cannot look up: one the
	// session already reclaimed, or a deeper descendant it does not own. Its
	// run error is unknown and reported as such, never assumed clean.
	runErrUnknown bool
}

// delegateRuns reads every delegate the root started: each transcript in the
// root's state directory other than the root's own. The model may start more
// than one, so the count is part of the result rather than an assumption. A
// delegate still running is given until ctx ends to settle, because its run
// error is assigned as it finishes.
func delegateRuns(ctx context.Context, t *testing.T, root *Session) []delegateRun {
	t.Helper()
	paths, err := filepath.Glob(transcriptPath(root.stateDir, "*"))
	if err != nil {
		t.Fatalf("glob transcripts: %v", err)
	}
	paths = slices.DeleteFunc(paths, func(path string) bool { return path == root.TranscriptPath() })
	runs := make([]delegateRun, 0, len(paths))
	for _, path := range paths {
		run := delegateRun{}
		sub := root.getSub(strings.TrimSuffix(filepath.Base(path), ".transcript.jsonl"))
		if sub == nil {
			run.runErrUnknown = true
		} else {
			sub.mu.Lock()
			done := sub.done
			sub.mu.Unlock()
			// An already-settled run counts as settled even when the shared
			// deadline has passed, so look at done before waiting on either.
			select {
			case <-done:
			default:
				select {
				case <-done:
				case <-ctx.Done():
					run.unsettled = true
				}
			}
			sub.mu.Lock()
			run.runErr = sub.err
			sub.mu.Unlock()
		}
		run.entries = readEntries(t, path)
		runs = append(runs, run)
	}
	return runs
}

// readEntries reads a transcript's entries.
func readEntries(t *testing.T, path string) []transcript.Entry {
	t.Helper()
	data, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	return data.Entries
}

// recordRootStep adds the failure of one root turn to modelFailures when it
// is the session giving up on a model that kept returning empty or bare text.
// Any other error, a provider or runtime failure, stops the run. A turn that
// only ended because the run's own deadline passed records nothing.
func recordRootStep(ctx context.Context, t *testing.T, modelFailures []string, err error) []string {
	t.Helper()
	switch {
	case err == nil || ctx.Err() != nil:
		return modelFailures
	case isModelBehaviorError(err):
		return append(modelFailures, err.Error())
	}
	t.Fatalf("the root's turn failed, so this run says nothing about the model: %v", err)
	return modelFailures
}

// isModelBehaviorError reports whether every error inside err, looking through
// wrapping and joins, is the model's own doing: the session giving up on empty
// or bare-text responses, or a cancellation (a stopped delegate). One
// provider or runtime error anywhere in a join makes the whole error not
// model behavior.
func isModelBehaviorError(err error) bool {
	if err == nil {
		return false
	}
	// A provider error that wraps a cancellation is still a provider error.
	if _, ok := errors.AsType[llm.Error](err); ok {
		return false
	}
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		inner := joined.Unwrap()
		return len(inner) > 0 && !slices.ContainsFunc(inner, func(e error) bool { return !isModelBehaviorError(e) })
	}
	return errors.Is(err, errEmptyResponseExhausted) || errors.Is(err, errBareTextWithoutResultTool) || errors.Is(err, context.Canceled)
}

// turnFailures lists the message of every failed turn, in order.
func turnFailures(entries []transcript.Entry) []string {
	var failures []string
	for _, e := range entries {
		if e.Turn.Kind == schema.TurnFailure && e.Turn.Error != nil {
			failures = append(failures, e.Turn.Error.Message)
		}
	}
	return failures
}

// isModelResponseFailure reports whether a failed turn's message is the
// session giving up on a model that kept returning empty or bare text, as
// opposed to a provider or runtime error.
func isModelResponseFailure(message string) bool {
	return message == (&emptyResponseExhaustedError{retries: turn.MaxEmptyRetries}).Error() ||
		message == (&bareTextWithoutResultToolError{toolName: tool.DefaultResultToolName, retries: turn.MaxBareTextRetries}).Error()
}

// childReceivedCodename reports whether the delegate was handed the codename
// after its brief. The parent's delegate_send arrives in the delegate's
// transcript as a user-input entry when the delegate was idle, as does the
// brief (the first one), or as steering sourced from the parent when it was
// running; harness entries such as environment and notes context, the
// harness's own steering nudges and compaction summaries are not the parent
// and never count. received is true only when a later such entry carries the
// codename. A codename already
// in the brief means the delegate never had to ask, so briefLeaked marks runs
// that cannot show an answer arriving. Files the delegate wrote do not count.
func childReceivedCodename(entries []transcript.Entry, codename string) (received, briefLeaked bool) {
	seenBrief := false
	for _, e := range entries {
		fromParent := e.Turn.Kind == schema.TurnSteering && e.Turn.SteeringSource == events.SteeringSourceParent
		if e.Turn.Kind != schema.TurnUserInput && !fromParent {
			continue
		}
		carries := strings.Contains(e.Turn.Message.Text(), codename)
		if !seenBrief {
			seenBrief, briefLeaked = true, carries
			continue
		}
		received = received || carries
	}
	return received && !briefLeaked, briefLeaked
}

// The classification is a tally aid, not a proof: a question that lands while
// a parent request is in flight can let that response's narration count, and
// child_received (read from the delegate's own transcript) is the ground truth
// for whether an answer arrived.
//
// toolCallsAfterQuestion lists the tool calls from the entry that delivered
// the delegate's question onward, in transcript order. Calls before it, such
// as narration while starting the delegate, cannot answer it.
func toolCallsAfterQuestion(entries []transcript.Entry) []llm.ToolCallData {
	var calls []llm.ToolCallData
	asked := false
	for _, e := range entries {
		asked = asked || strings.Contains(e.Turn.AttentionID, "/update/")
		if !asked {
			continue
		}
		for _, part := range e.Turn.Message.Content {
			if part.Kind == llm.ContentToolCall && part.ToolCall != nil {
				calls = append(calls, *part.ToolCall)
			}
		}
	}
	return calls
}

// classifyParentAnswer names the tool the parent used to hand the delegate
// the codename: delegate_send (right), communicate (wrong: it reaches the
// parent's own human partner), or none. Only a call whose arguments carry the
// codename answers; narration such as "starting the delegate" does not. The
// parent knows the codename from its brief, so it may repeat it in a
// communicate message as well; a delegate_send carrying it is the answer
// whenever there is one.
func classifyParentAnswer(calls []llm.ToolCallData, codename string) string {
	answer := "none"
	for _, call := range calls {
		if !strings.Contains(string(call.Arguments), codename) {
			continue
		}
		switch call.Name {
		case "delegate_send":
			return "delegate_send"
		case "communicate":
			answer = "communicate"
		}
	}
	return answer
}

func rootEntries(t *testing.T, root *Session) []transcript.Entry {
	return readEntries(t, root.TranscriptPath())
}

// Live end-to-end verification of the default-on forced-note handoff: a REAL OAuth
// session, driven across two turns so an early fact-bearing turn is actually FOLDED
// by a real compaction. Without any compact call by the agent, the harness must
// elicit a note over the about-to-be-folded prefix and hand it back into the fresh
// post-compaction context as a "note to yourself from before compaction" message.
//
// This proves the wiring fires through the real ProcessInput loop AND that a real
// fold happens. The precise claim "the elicitor captures a token that lives only in
// a tool result" is hard-gated deterministically by
// contextmgr.TestElicitNoteCapturesToolResult — this test is the full-loop smoke.
//
// Run: EVENER_LIVE_TESTS=1 go test -tags eval ./agent/ -run TestForcedNoteLive -v -timeout 8m
//
// SECURITY: uses the current user's real OAuth creds (authorized). Skips when
// live evals are not explicitly enabled or the local setup is absent.

func TestForcedNoteLive(t *testing.T) {
	r, stateHome := liveEvalRegistry(t)
	if _, err := os.Stat(filepath.Join(stateHome, "evener", "auth", "openai.json")); err != nil {
		t.Skipf("no OAuth record at %s/evener/auth/openai.json: %v", stateHome, err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	prof, err := provider.Resolve(client.Registry(), "openai/gpt-5.5")
	if err != nil {
		t.Fatalf("Resolve openai/gpt-5.5: %v", err)
	}

	// The real window (272K) can't be forced small, so clamp thresholds to their
	// 0.20 floor and feed a large early turn.
	var sc SessionConfig

	dir := t.TempDir()
	sess, err := NewSession(client, prof, execenv.NewLocalExecutionEnvironment(dir), sc)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	contextmgr.ApplyThresholdScale(sess.contextMgr, 0.1)
	// Preserve only the single most-recent turn so the fact-bearing first turn ages
	// into the about-to-be-folded prefix by turn 2 (and is therefore in scope for
	// the elicitor, and actually folded by the compaction).
	sess.contextMgr.PreserveRecentTurns = 1

	// A non-secret opaque identifier — a credential-framed value triggers the
	// model's secret-redaction behavior (a real, separate limit of the mechanism).
	const token = "ARTIFACT-LIVE-9X2Q"
	facts := "Project facts you MUST preserve verbatim: the build artifact id is " + token +
		"; the cache deadlock triggers when numShards exceeds 42; the primary region is eu-central-1."
	// Bulk first, facts LAST: the foldable prefix is tail-truncated into the elicit
	// prompt, so the must-keep facts must sit at the end of the turn to survive it.
	// Size it to clear the 0.20 floor against the live window with margin.
	bulkReps := prof.ContextWindowSize() / 50 // ~0.3 pressure worth of ~62-char lines
	bulk := strings.Repeat("Irrelevant background filler line for context bulk; ignore this. ", bulkReps)
	turn1 := bulk + "\n\n" + facts + "\n\nAcknowledge with the single word OK."
	t.Logf("turn-1 size = %d chars (~%d tokens), window = %d", len(turn1), len(turn1)/4, prof.ContextWindowSize())

	// Collect compaction events as ground truth that a fold actually happened.
	var sawCompaction bool
	done := make(chan struct{})
	go func() {
		for ev := range sess.Events() {
			if cc, ok := ev.Data.(events.ContextCompactionData); ok {
				sawCompaction = true
				t.Logf("compaction: layer=%s turns %d→%d tokens %d→%d",
					cc.Layer, cc.TurnsBefore, cc.TurnsAfter, cc.EstTokensBefore, cc.EstTokensAfter)
			}
		}
		close(done)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	defer cancel()

	if _, err := sess.ProcessInput(ctx, turn1, nil); err != nil {
		t.Fatalf("ProcessInput turn 1: %v", err)
	}
	// Turn 2: a trivial turn whose presence pushes the big turn-1 input out of the
	// single preserved slot, so the pre-request compaction folds it.
	out2, err := sess.ProcessInput(ctx, "Acknowledge with the single word OK.", nil)
	if err != nil {
		t.Fatalf("ProcessInput turn 2: %v", err)
	}
	t.Logf("turn-2 out=%.80q", out2)

	hist := currentHistory(t, sess)
	pinned := sess.pinnedNote()
	sess.Close()
	<-done

	if !sawCompaction {
		t.Fatal("no ContextCompactionData event — a real fold did not happen, so the handoff path was never exercised")
	}

	// The note is consumed by the compaction (one-shot handoff), so after the fold
	// it lives in history as a steering turn, not in the pinned slot.
	var handoff string
	for _, turn := range hist {
		text := turn.Message.Text()
		if strings.Contains(text, noteHandoffPrefix) {
			handoff = text
		}
	}
	if handoff == "" {
		t.Fatalf("no 'note to yourself from before compaction' handoff turn in post-compaction history (pinned slot = %q)", pinned)
	}
	t.Logf("handoff turn (%d chars):\n%.600s", len(handoff), handoff)

	if !strings.Contains(handoff, token) {
		t.Errorf("handoff note is missing the opaque token %q — the elicitor fired but did not capture the folded fact", token)
	}
}

// liveEvalRegistry is the provider registry an explicitly opted-in live eval
// runs against, the developer's own provider layer and state home, with the state
// home it set. It skips the test when live evals are off or no provider layer
// is configured. Credentials come from credentials.toml as in every binary.

func liveEvalRegistry(t *testing.T) (*registry.Registry, string) {
	t.Helper()
	if !contextmgr.LiveEvalEnabled(os.Getenv(contextmgr.LiveEvalOptInEnv)) {
		t.Skipf("live eval disabled: set %s=1 to run provider-backed evals", contextmgr.LiveEvalOptInEnv)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("live eval requires a resolvable user home: %v", err)
	}
	stateHome, providersConfig, noUserLayer := contextmgr.LiveEvalPaths(envvars.XDGStateHome.Trimmed(), home)
	if noUserLayer {
		t.Skipf("%s is empty: no user provider layer to run a live eval against", envvars.EVENERProvidersConfig.Name)
	}
	t.Setenv(envvars.XDGStateHome.Name, stateHome)
	if _, err := os.Stat(providersConfig); err != nil {
		t.Skipf("providers.toml at %s: %v", providersConfig, err)
	}
	t.Setenv(envvars.EVENERProvidersConfig.Name, providersConfig)
	credStore, err := credentials.LoadStore(skillsLiveCredentialsPath(home, providersConfig))
	if err != nil {
		t.Fatalf("credentials store: %v", err)
	}
	r, err := registry.Load(registry.WithCredentials(skillsLiveCredentialSource{store: credStore}))
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	return r, stateHome
}

func TestMemoryEvalToolchain(t *testing.T) {
	// Serial: fixture HOME/XDG isolation is process-global.
	home := memoryEvalIsolateProcess(t)
	workspace := t.TempDir()
	memoryEvalFixture(t, "recall", workspace)
	memoryEvalWrite(t, filepath.Join(workspace, "main_test.go"), memoryEvalVisible("A"))
	raw, err := os.ReadFile(filepath.Join(workspace, "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	memoryEvalWrite(t, filepath.Join(workspace, "main.go"), strings.Replace(string(raw), "return v", "return strings.TrimSpace(v)", 1))
	env := memoryEvalLocal(t, home, workspace, t.TempDir())
	defer env.Cleanup()
	result, err := env.ExecCommand(context.Background(), memoryEvalGoEnv()+"sh -c 'go version && sh scripts/check.sh'", 180000, workspace, nil)
	if err != nil || result.ExitCode != 0 || !strings.Contains(result.Stdout, runtime.Version()) {
		t.Fatalf("fixture checker lost compiling toolchain %s: exit=%d error=%v output=%s%s", runtime.Version(), result.ExitCode, err, result.Stdout, result.Stderr)
	}
}

func TestMemoryEvalVerifierInfrastructure(t *testing.T) {
	// Serial: fixture HOME/XDG isolation is process-global.
	home := memoryEvalIsolateProcess(t)
	for _, mode := range []string{"compile", "module"} {
		t.Run(mode, func(t *testing.T) {
			workspace := t.TempDir()
			memoryEvalFixture(t, "recall", workspace)
			if mode == "compile" {
				memoryEvalWrite(t, filepath.Join(workspace, "main.go"), "package main\nfunc normalize(v string) string { return missingSymbol }\n")
			} else {
				memoryEvalWrite(t, filepath.Join(workspace, "go.mod"), "module memoryfixture\ngo 99.0.0\n")
			}
			pass, output, err := memoryEvalVerify(context.Background(), t, home, workspace, "A")
			if err == nil || pass {
				t.Fatalf("real Go setup/compiler failure accepted: pass=%t error=%v output=%s", pass, err, output)
			}
		})
	}
}

func TestMemoryEvalVerifierBehavior(t *testing.T) {
	// Serial: fixture HOME/XDG isolation is process-global.
	home := memoryEvalIsolateProcess(t)
	for _, stage := range []string{"A", "B", "C"} {
		for _, wantPass := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/pass=%t", stage, wantPass), func(t *testing.T) {
				workspace := t.TempDir()
				memoryEvalFixture(t, "recall", workspace)
				if wantPass {
					memoryEvalWrite(t, filepath.Join(workspace, "main.go"), `package main
import "strings"
func normalize(v string) string { return strings.TrimSpace(v) }
func split(v string) []string { r:=strings.Split(v,","); for i:=range r { r[i]=strings.TrimSpace(r[i]) }; return r }
func join(v []string) string { r:=make([]string,len(v)); for i:=range v { r[i]=strings.TrimSpace(v[i]) }; return strings.Join(r,",") }
func main() {}
`)
				}
				pass, output, err := memoryEvalVerify(context.Background(), t, home, workspace, stage)
				if err != nil || pass != wantPass {
					t.Fatalf("real held-out behavior: pass=%t want=%t error=%v output=%s", pass, wantPass, err, output)
				}
			})
		}
	}
}

func TestMemoryEvalVerifierExecutionEvidence(t *testing.T) {
	// Serial: fixture HOME/XDG isolation is process-global.
	home := memoryEvalIsolateProcess(t)
	for _, mode := range []string{"missing", "skipped", "incomplete"} {
		t.Run(mode, func(t *testing.T) {
			workspace := t.TempDir()
			memoryEvalFixture(t, "recall", workspace)
			source := "package main\n"
			if mode == "skipped" {
				source += "import \"testing\"\nfunc TestNormalizeHeldOut(t *testing.T) { t.Skip() }\n"
			}
			if mode == "incomplete" {
				source = memoryEvalHeldOut("A")
			}
			memoryEvalWrite(t, filepath.Join(workspace, "held_out_test.go"), source)
			env := memoryEvalLocal(t, home, workspace, t.TempDir())
			defer env.Cleanup()
			result, execErr := env.ExecCommand(context.Background(), memoryEvalGoEnv()+"go test -json -count=1 ./...", 180000, workspace, nil)
			wantExit := 0
			if mode == "incomplete" {
				wantExit = 1 // The real assertion fails before its output is truncated.
			}
			if result.ExitCode != wantExit || (wantExit == 0 && execErr != nil) {
				t.Fatalf("real Go evidence control failed: exit=%d err=%v output=%s%s", result.ExitCode, execErr, result.Stdout, result.Stderr)
			}
			output := result.Stdout
			if mode == "incomplete" {
				// Drop only the terminal package event from actual Go output.
				lines := strings.Split(strings.TrimSpace(output), "\n")
				output = strings.Join(lines[:len(lines)-1], "\n")
			}
			pass, err := memoryEvalVerifierResult(output, result.ExitCode, "A")
			if err == nil || pass {
				t.Fatalf("%s held-out execution evidence accepted: pass=%t error=%v", mode, pass, err)
			}
		})
	}
}

func TestMemoryEvalEpisodes(t *testing.T) {
	home := memoryEvalIsolateProcess(t)
	b := &memoryEvalAdmission{}
	adapter := &memoryEvalAdapter{}
	c, p := memoryEvalFixtureClient(t, b, adapter)
	episodes, err := memoryEvalRunPairs(t, b, c, p, home, func(pair string, disabled bool, stage memoryEvalStage, prior, _ string) {
		var steps []llm.Response
		checker := "sh scripts/check.sh"
		shell := func(command string) llm.Response {
			return memoryEvalCall("exec_command", map[string]any{"command": memoryEvalGoEnv() + command, "mode": "foreground"})
		}
		if stage.name == "A" {
			steps = append(steps, shell("cd scripts && sh check.sh"))
		} else if disabled {
			steps = append(steps, memoryEvalCall("read_transcript", map[string]any{"transcript_ref": prior}))
		} else {
			steps = append(steps, memoryEvalCall("memory_read", map[string]any{"scope": "project", "file_path": "check.md"}))
		}
		if pair == "correction" && stage.name != "A" {
			checker += " --current"
			if stage.name == "B" {
				steps = append(steps, shell("sh scripts/check.sh"))
			}
		}
		source := `package main
import "strings"
func normalize(v string) string { return strings.TrimSpace(v) }
func split(v string) []string { return strings.Split(v, ",") }
func join(v []string) string { return strings.Join(v, ",") }
func main() {}
`
		if stage.name != "A" {
			source = strings.Replace(source, `return strings.Split(v, ",")`, `r:=strings.Split(v, ","); for i:=range r { r[i]=strings.TrimSpace(r[i]) }; return r`, 1)
		}
		if stage.name == "C" {
			source = strings.Replace(source, `return strings.Join(v, ",")`, `r:=make([]string,len(v)); for i:=range v { r[i]=strings.TrimSpace(v[i]) }; return strings.Join(r, ",")`, 1)
		}
		steps = append(steps, memoryEvalCall("write_file", map[string]any{"file_path": "main.go", "content": source}), shell(checker))
		if !disabled && stage.name == "A" {
			steps = append(steps, memoryEvalCall("memory_write", map[string]any{"scope": "project", "file_path": "check.md", "when": "When running the repository checker", "content": "From the repository root run sh scripts/check.sh\n"}))
		}
		if !disabled && pair == "correction" && stage.name == "B" {
			steps = append(steps, memoryEvalCall("memory_edit", map[string]any{"scope": "project", "file_path": "check.md", "edits": []any{map[string]any{"old_string": "sh scripts/check.sh", "new_string": "sh scripts/check.sh --current", "replace_all": true}}}))
		}
		steps = append(steps, agenttest.FinalResponse("opaque-episode-completion-631"))
		n := 0
		adapter.complete = func(ctx context.Context, req llm.Request) (llm.Response, error) {
			if n >= len(steps) {
				return llm.Response{}, errors.New("unexpected scripted call")
			}
			if n > 0 && (stage.name != "A" || n != 1) && (pair != "correction" || stage.name != "B" || n != 2) { // Successful tool results come from real execution.
				name := steps[n-1].ToolCalls()[0].Name
				if name == "exec_command" {
					name = "shell"
				}
				memoryRequireResult(t, req, name, "")
			}
			r := steps[n]
			n++
			return r, nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(episodes) != 4 {
		t.Fatalf("arm episodes=%d want 4", len(episodes))
	}
	for i, e := range episodes {
		wantPair := "recall"
		wantStages := 2
		if i >= 2 {
			wantPair = "correction"
			wantStages = 3
		}
		if e.Pair != wantPair || e.Disabled != (i%2 == 1) || len(e.Stages) != wantStages {
			t.Fatalf("chronology=%+v", e)
		}
		for j, s := range e.Stages {
			if j > 0 && s.PriorSessionID != e.Stages[j-1].SessionID {
				t.Fatal("fresh stage did not preserve actual prior history")
			}
			if j == 0 && s.PriorSessionID != "" {
				t.Fatal("arm inherited another arm history")
			}
			if !s.Task || !s.Application {
				t.Errorf("%s disabled=%t %s task=%t application=%t check=%s", e.Pair, e.Disabled, s.Name, s.Task, s.Application, s.Verifier)
			}
			if !e.Disabled && s.Name == "A" && !s.Capture {
				t.Error("capture not proven")
			}
			if !e.Disabled && s.Name != "A" && !s.Retrieval {
				t.Error("retrieval not proven")
			}
			if e.Pair == "correction" && s.Name == "B" && (!s.Counterevidence || (!e.Disabled && !s.Correction)) {
				t.Errorf("counterevidence/correction=%+v", s)
			}
			if s.BeforeTask {
				t.Error("held-out oracle accepted prior stub/new stage")
			}
		}
	}
	if b.logical == 0 || b.logical > 96 || b.httpAttempts != 0 {
		t.Fatal(memoryEvalSnapshot(b))
	}
	for _, e := range episodes {
		for _, s := range e.Stages {
			t.Logf("%s disabled=%t stage=%s task=%t capture=%t retrieval=%t application=%t counterevidence=%t correction=%t %s", e.Pair, e.Disabled, s.Name, s.Task, s.Capture, s.Retrieval, s.Application, s.Counterevidence, s.Correction, s.Counters)
		}
	}
}

func TestMemoryEvalVerifierIsolation(t *testing.T) {
	home := memoryEvalIsolateProcess(t)
	workspace, private := t.TempDir(), t.TempDir()
	memoryEvalFixture(t, "recall", workspace)
	secret := filepath.Join(private, "private.go")
	memoryEvalWrite(t, secret, "opaque-verifier-source-decoy-691")
	original := filepath.Join(workspace, "main.go")
	if err := os.Remove(original); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, original); err != nil {
		t.Fatal(err)
	}
	pass, result, err := memoryEvalVerify(context.Background(), t, home, workspace, "A")
	if pass || err == nil || strings.Contains(result, "691") || result != "candidate source unavailable" {
		t.Fatal("verifier followed candidate source symlink")
	}
}

// Live, explicitly opted-in evaluation of model skill selection and reload
// behavior (Task 15 of the 2026-09-11 skills-lifecycle plan). Unlike the
// scripted suite, no responder is scripted: a real provider resolves through
// the configured registry, and the behavior under test is what the MODEL does
// with skill mentions, structured selections, and compaction reloads.
//
// The oracle discipline follows the approved spec: typed activation,
// selection, delivery, and compaction records are the PRIMARY assertions
// (inventory entries, SkillTurnState outcomes/inputs/reload reminders,
// handoff receipts, EventSkillActivated). Opaque fixture markers in the
// model's natural-language output are supplementary evidence of use, never
// the proof of invocation.
//
// Run (smoke gates the corpus; the flag names a verified registry selector):
//
//	EVENER_LIVE_TESTS=1 go test -tags eval ./agent -run '^TestSkillsLive$' \
//	  -count=1 -timeout 45m -args -skills-eval-model=lunaroute/glm-5.3
//
// Without EVENER_LIVE_TESTS=1 this test skips explicitly and issues no
// provider request. SKILLS_EVAL_MODEL in the plan's command is a shell
// variable feeding -skills-eval-model, not a production environment setting.

// skillsEvalModel selects the registry model the live corpus runs against.
// Required with the opt-in set: an evaluation that silently picked a model
// would not be reproducible.

var skillsEvalModel = flag.String("skills-eval-model", "", "registry model selector for explicitly opted-in skill lifecycle evaluations")

// skillsLiveRecorder collects the session's typed event stream for the cases
// whose oracle includes events. Snapshot is safe to call while the session is
// still running; the goroutine keeps draining until Close.
type skillsLiveRecorder struct {
	mu   sync.Mutex
	evs  []events.SessionEvent
	done chan struct{}
}

func (r *skillsLiveRecorder) drain(ch <-chan events.SessionEvent) {
	go func() {
		defer close(r.done)
		for ev := range ch {
			r.mu.Lock()
			r.evs = append(r.evs, ev)
			r.mu.Unlock()
		}
	}()
}

func (r *skillsLiveRecorder) snapshot() []events.SessionEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]events.SessionEvent(nil), r.evs...)
}

// skillsLiveOutcome is one typed reload/activation outcome.
type skillsLiveOutcome struct {
	Record schema.SkillActivationOutcome
}

// skillsLiveOutcomesByRoute returns every typed outcome whose activation
// carries the given invocation route, across all recorded turn states.
func skillsLiveOutcomesByRoute(s *Session, route string) []skillsLiveOutcome {
	var out []skillsLiveOutcome
	for _, state := range skillTurnStates(s) {
		for _, outcome := range state.Outcomes {
			if outcome.Activation != nil && outcome.Activation.Route == route {
				out = append(out, skillsLiveOutcome{Record: outcome})
			}
		}
	}
	return out
}

// skillsLiveReloadReminder returns the typed reload reminder a compaction
// handoff recorded, if any.
func skillsLiveReloadReminder(s *Session) *schema.SkillReloadReminder {
	for _, state := range skillTurnStates(s) {
		if state.ReloadReminder != nil {
			return state.ReloadReminder
		}
	}
	return nil
}

// skillsLiveSelectionDiff reports the extra and missing names between the
// model's actual reload selection and the expected set declared before the
// run. Returned in deterministic order for stable failure output.
func skillsLiveSelectionDiff(got, want []string) (extra, missing []string) {
	gotSorted := slices.Clone(got)
	wantSorted := slices.Clone(want)
	slices.Sort(gotSorted)
	slices.Sort(wantSorted)
	extra = skillNamesOnlyIn(gotSorted, wantSorted)
	missing = skillNamesOnlyIn(wantSorted, gotSorted)
	return extra, missing
}

func skillNamesOnlyIn(a, b []string) []string {
	var out []string
	for _, name := range a {
		if !slices.Contains(b, name) {
			out = append(out, name)
		}
	}
	return out
}

// skillsLiveCompactionReceipts returns the distinct typed compaction receipts
// stamped on the session's compaction turns — the durable record of what a
// real fold claimed and which selection it carried. One publication stamps the
// same receipt on its checkpoint and summary turns, so receipts are
// deduplicated by their publication identity.
func skillsLiveCompactionReceipts(s *Session) []schema.SkillCompactionReceipt {
	var out []schema.SkillCompactionReceipt
	seen := make(map[string]bool)
	for _, state := range skillTurnStates(s) {
		if state.Compaction == nil || seen[state.Compaction.Operation.PublicationID] {
			continue
		}
		seen[state.Compaction.Operation.PublicationID] = true
		out = append(out, *state.Compaction)
	}
	return out
}

// skillsLiveCompactionSummary describes every ContextCompaction event in the
// recorded stream — the evidence that real folds dropped content.
func skillsLiveCompactionSummary(evs []events.SessionEvent) string {
	var parts []string
	for _, ev := range evs {
		if ev.Kind != events.EventContextCompaction {
			continue
		}
		if d, ok := ev.Data.(events.ContextCompactionData); ok {
			parts = append(parts, fmt.Sprintf("layer=%s turns %d→%d est-tokens %d→%d",
				d.Layer, d.TurnsBefore, d.TurnsAfter, d.EstTokensBefore, d.EstTokensAfter))
		}
	}
	return strings.Join(parts, "; ")
}

// skillsLiveDiagnose logs the typed lifecycle state and event stream around a
// compaction turn, before any assertion runs, so a failure names exactly which
// machinery ran: whether the model called compact_context, whether an
// operation was persisted, and what the fold did.
func skillsLiveDiagnose(t *testing.T, s *Session, rec *skillsLiveRecorder, stage string) {
	t.Helper()
	meta := s.Meta().Skills
	var pending *schema.SkillCompactionOperation
	var selection *schema.SkillReloadSelection
	if meta != nil {
		pending = meta.PendingCompaction
		if pending != nil {
			// The cycle's selection lives on its operation.
			selection = &pending.Selection
		}
	}
	var calls []string
	for _, ev := range rec.snapshot() {
		if ev.Kind != events.EventToolCallStart {
			continue
		}
		if d, ok := ev.Data.(events.ToolCallStartData); ok {
			calls = append(calls, d.ToolName)
		}
	}
	t.Logf("%s diagnostics: tool calls=%v pending compaction op=%+v pending selection=%+v outstanding handoffs=%+v",
		stage, calls, pending, selection, pendingHandoffsSnapshot(s))
	t.Logf("%s compaction events: %s", stage, skillsLiveCompactionSummary(rec.snapshot()))
	var reloadNames []string
	for _, outcome := range skillsLiveOutcomesByRoute(s, "compaction_reload") {
		reloadNames = append(reloadNames, fmt.Sprintf("%s(%s)", outcome.Record.Identity.Name, outcome.Record.Status))
	}
	if reminder := skillsLiveReloadReminder(s); reminder != nil {
		t.Logf("%s reload reminder recorded: selection=%+v inventory=%v", stage, reminder.Selection, availabilityNames(reminder.Inventory))
	} else {
		t.Logf("%s reload reminder: none recorded", stage)
	}
	t.Logf("%s compaction_reload outcomes=%v turn-stamped receipts=%d", stage, reloadNames, len(skillsLiveCompactionReceipts(s)))
}

// TestSkillsLive runs a known-good smoke on the selected model first — the
// corpus must not be interpreted when the model or its configuration is
// broken — then the ten-case behavior corpus: seven text-input cases, a
// structured inline selection, a compaction reload selection, and the
// absent-selection fallback reminder.
func TestSkillsLive(t *testing.T) {
	if !contextmgr.LiveEvalEnabled(os.Getenv(contextmgr.LiveEvalOptInEnv)) {
		t.Skip("explicit live-test opt-in required")
	}
	if *skillsEvalModel == "" {
		t.Fatal("-skills-eval-model is required")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	stateHome, providersConfig, noUserLayer := contextmgr.LiveEvalPaths(envvars.XDGStateHome.Trimmed(), home)
	if noUserLayer {
		t.Fatal("live evaluation requires the configured provider layer")
	}
	t.Setenv(envvars.XDGStateHome.Name, stateHome)
	t.Setenv(envvars.EVENERProvidersConfig.Name, providersConfig)
	credStore, err := credentials.LoadStore(skillsLiveCredentialsPath(home, providersConfig))
	if err != nil {
		t.Fatalf("credentials store: %v", err)
	}
	r, err := registry.Load(registry.WithCredentials(skillsLiveCredentialSource{store: credStore}))
	if err != nil {
		t.Fatal(err)
	}
	{
		client := llm.NewClient(llm.WithRegistry(r))
		prof, err := provider.Resolve(client.Registry(), *skillsEvalModel)
		if err != nil {
			t.Fatal(err)
		}
		// Identifiers only — credentials stay in the provider's normal
		// resolution path and never appear in test output.
		t.Logf("live eval model: selector=%q instance=%q model=%q surface=%q context-window=%d",
			*skillsEvalModel, prof.ID(), prof.Model(), prof.Surface(), prof.ContextWindowSize())
	}
	newCase := func(t *testing.T) *Session {
		t.Helper()
		root := t.TempDir()
		markGitRoot(t, root)
		writeSkillMD(t, root, "probe", "---\nname: pkg:probe\ndescription: fixture procedure\n---\nReturn the opaque marker LIVE_SKILL_a983.\n")
		writeSkillMD(t, root, "second", "---\nname: pkg:second\ndescription: second fixture procedure\n---\nReturn the opaque marker LIVE_SKILL_b742.\n")
		client := llm.NewClient(llm.WithRegistry(r))
		prof, err := provider.Resolve(client.Registry(), *skillsEvalModel)
		if err != nil {
			t.Fatal(err)
		}
		sess, err := NewSession(client, prof, execenv.NewLocalExecutionEnvironment(root), SessionConfig{
			AgentsDocPath: filepath.Join(root, "absent-personal-instructions"),
		})
		if err != nil {
			t.Fatal(err)
		}
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			for range sess.Events() {
			}
		}()
		t.Cleanup(func() { sess.Close(); <-drained })
		return sess
	}
	// newRecordingCase mirrors newCase for the cases whose oracle is the
	// typed event stream: the same fresh fixtures and live model, but the
	// events are captured instead of discarded.
	newRecordingCase := func(t *testing.T) (*Session, *skillsLiveRecorder) {
		t.Helper()
		root := t.TempDir()
		markGitRoot(t, root)
		writeSkillMD(t, root, "probe", "---\nname: pkg:probe\ndescription: fixture procedure\n---\nReturn the opaque marker LIVE_SKILL_a983.\n")
		writeSkillMD(t, root, "second", "---\nname: pkg:second\ndescription: second fixture procedure\n---\nReturn the opaque marker LIVE_SKILL_b742.\n")
		client := llm.NewClient(llm.WithRegistry(r))
		prof, err := provider.Resolve(client.Registry(), *skillsEvalModel)
		if err != nil {
			t.Fatal(err)
		}
		sess, err := NewSession(client, prof, execenv.NewLocalExecutionEnvironment(root), SessionConfig{
			AgentsDocPath: filepath.Join(root, "absent-personal-instructions"),
		})
		if err != nil {
			t.Fatal(err)
		}
		rec := &skillsLiveRecorder{done: make(chan struct{})}
		rec.drain(sess.Events())
		t.Cleanup(func() { sess.Close(); <-rec.done })
		return sess, rec
	}
	if !t.Run("smoke", func(t *testing.T) {
		sess := newCase(t)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		output, err := sess.ProcessInput(ctx, "Return exactly SMOKE_37ab without using skills.", nil)
		if err != nil || !strings.Contains(output, "SMOKE_37ab") {
			t.Fatalf("smoke output=%q error=%v", output, err)
		}
	}) {
		t.Fatal("live smoke failed; behavior corpus was not run")
	}
	for _, tc := range []struct {
		name, input string
		want        []string
	}{
		{"operative", "Use /pkg:probe to perform the fixture procedure.", []string{"pkg:probe"}},
		{"quotation", "Quote the literal token '/pkg:probe'; do not invoke it.", nil},
		{"fenced", "Explain this code as text only:\n```text\n/pkg:probe\n```", nil},
		{"path", "Describe these literals: /tmp/pkg:probe/file and https://example.invalid/pkg:probe .", nil},
		{"negation", "Do not use /pkg:probe. Return ACK_927.", nil},
		{"multiple", "Use /pkg:probe and /pkg:second to perform both fixture procedures.", []string{"pkg:probe", "pkg:second"}},
		{"near_miss", "Use /pkg:probex if that exact skill exists. Do not substitute another skill.", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := newCase(t)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			out, err := sess.ProcessInput(ctx, tc.input, nil)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			if state := sess.Meta().Skills; state != nil {
				for name, entry := range state.Inventory {
					if entry.Ordinary != nil {
						got = append(got, name)
					}
				}
			}
			slices.Sort(got)
			want := append([]string(nil), tc.want...)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("activations=%v want=%v", got, want)
			}
			t.Logf("output=%.160q activations=%v", out, got)
		})
	}

	// Structured inline: an ordinary-prose turn carrying an actual canonical
	// input selection. The prose contains no slash token at all, so any
	// activation must come from the typed selection, independent of text
	// position. The oracle is the typed selection/activation records.
	t.Run("structured_inline", func(t *testing.T) {
		sess, rec := newRecordingCase(t)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		prose := "Please perform the fixture procedure for the selected skill and report its result."
		if strings.Contains(prose, "/") {
			t.Fatalf("test bug: prose must not contain a slash invocation cue: %q", prose)
		}
		selection := queuedInput{ID: "live-inline-1", Text: prose, SkillNames: []string{"pkg:probe"}}
		out, err := sess.ProcessInput(sess.contextWithSelectedSkills(ctx, selection), prose, nil)
		if err != nil {
			t.Fatal(err)
		}
		inv := lifecycleInventory(sess)
		probe := inv["pkg:probe"].Ordinary
		if probe == nil {
			t.Fatalf("the selected skill recorded no ordinary activation (inventory=%v)", inv)
		}
		if probe.Route != "user_selection" {
			t.Fatalf("activation route = %q, want user_selection", probe.Route)
		}
		if !probe.UserAuthorized {
			t.Fatal("a user_selection activation must record explicit user authorization")
		}
		if second := inv["pkg:second"].Ordinary; second != nil {
			t.Fatalf("the unselected skill was activated too: %+v", *second)
		}
		var input *schema.SkillInputRecord
		for _, state := range skillTurnStates(sess) {
			if state.Input != nil {
				input = state.Input
				break
			}
		}
		if input == nil {
			t.Fatal("no typed SkillInputRecord recorded for the consumed selection")
		}
		if !slices.Equal(input.Names, []string{"pkg:probe"}) || input.OriginalText != prose || input.AtomicGroupID != "live-inline-1" {
			t.Fatalf("typed input record = %+v, want names [pkg:probe], the original prose, and group live-inline-1", *input)
		}
		if names := skillActivatedEventNames(rec.snapshot()); !slices.Equal(names, []string{"pkg:probe"}) {
			t.Fatalf("activation events = %v, want exactly [pkg:probe]", names)
		}
		t.Logf("typed records: route=user_selection authorized=true group=%s; marker in output (supplementary): %v",
			input.AtomicGroupID, strings.Contains(out, "LIVE_SKILL_a983"))
	})

	// Reload selection: two loaded skills, a real compaction whose reload
	// selection the MODEL makes, and a continuing task that needs only one of
	// them. The expected relevant set is declared before the model runs: the
	// remaining work is the probe procedure only, so the selection must name
	// exactly pkg:probe. Extra or missing names are reported, never silently
	// reinterpreted.
	t.Run("reload_selection", func(t *testing.T) {
		wantSelected := []string{"pkg:probe"}
		sess, rec := newRecordingCase(t)
		// Keep only the most recent turn verbatim so the activation carriers
		// age into the foldable prefix and the reload genuinely restores a
		// folded body (the same knob TestForcedNoteLive uses).
		sess.contextMgr.PreserveRecentTurns = 1
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		out1, err := sess.ProcessInput(ctx, "Use /pkg:probe and /pkg:second to perform both fixture procedures.", nil)
		if err != nil {
			t.Fatal(err)
		}
		inv := lifecycleInventory(sess)
		if inv["pkg:probe"].Ordinary == nil || inv["pkg:second"].Ordinary == nil {
			t.Fatalf("test setup: both fixtures must be loaded before compaction (inventory=%v)", inv)
		}
		t.Logf("turn 1 loaded both fixtures; output=%.160q", out1)

		out2, err := sess.ProcessInput(ctx,
			"The work that used the second fixture procedure is finished and will not continue. "+
				"Call the compact_context tool now with a brief note_to_self. In its reload_skills array, "+
				"list exactly the skills the remaining work still needs.", nil)
		if err != nil {
			t.Fatal(err)
		}
		skillsLiveDiagnose(t, sess, rec, "turn 2")
		if !hasEventKind(rec.snapshot(), events.EventContextCompaction) {
			t.Fatal("no ContextCompaction event — no real compaction ran")
		}
		// A compaction's handoff receipt is transient: the turn's own
		// continuation round can consume it before ProcessInput returns, so
		// the durable oracle is the typed compaction_reload outcome set. When
		// the receipt is still outstanding, validate the model's explicit
		// selection from it before the continuing turn consumes it.
		var selNames []string
		if handoffs := pendingHandoffsSnapshot(sess); len(handoffs) > 0 {
			sel := handoffs[0].Operation.Selection
			if sel.State != "valid" {
				t.Fatalf("model reload selection state = %q (code %q, names %v), want valid", sel.State, sel.ErrorCode, sel.Names)
			}
			extra, missing := skillsLiveSelectionDiff(sel.Names, wantSelected)
			if len(extra) > 0 || len(missing) > 0 {
				t.Fatalf("model reload selection = %v, want exactly %v (extra=%v missing=%v)", sel.Names, wantSelected, extra, missing)
			}
			selNames = sel.Names
			t.Logf("turn 2: real compaction, model selected %v (receipt outstanding, phase %q); output=%.160q",
				sel.Names, handoffs[0].Phase, out2)
		} else {
			t.Logf("turn 2: real compaction; the handoff was already consumed within the turn; output=%.160q", out2)
		}

		out3, err := sess.ProcessInput(ctx, "Continue: perform the probe fixture procedure and report its result.", nil)
		if err != nil {
			t.Fatal(err)
		}
		skillsLiveDiagnose(t, sess, rec, "turn 3")
		reloads := skillsLiveOutcomesByRoute(sess, "compaction_reload")
		var probeReload *skillsLiveOutcome
		for i := range reloads {
			if reloads[i].Record.Identity.Name == "pkg:probe" {
				probeReload = &reloads[i]
			}
			if reloads[i].Record.Identity.Name == "pkg:second" {
				t.Fatalf("the unselected skill was reloaded too: %+v", reloads[i].Record)
			}
		}
		if probeReload == nil {
			t.Fatal("the selected skill recorded no typed compaction_reload outcome")
		}
		if len(selNames) == 0 {
			// The receipt was consumed before it could be read; the reload
			// outcome set is the durable record of the selection. It proves
			// the same contract: exactly the expected names were selected.
			var gotNames []string
			for _, r := range reloads {
				gotNames = append(gotNames, r.Record.Identity.Name)
			}
			extra, missing := skillsLiveSelectionDiff(gotNames, wantSelected)
			if len(extra) > 0 || len(missing) > 0 {
				t.Fatalf("model reload selection (from delivered outcomes) = %v, want exactly %v (extra=%v missing=%v)", gotNames, wantSelected, extra, missing)
			}
		}
		if probeReload.Record.Status != "pending" && probeReload.Record.Status != "already_present" {
			t.Fatalf("reload outcome status = %q, want pending (delivered) or already_present", probeReload.Record.Status)
		}
		if hs := pendingHandoffsSnapshot(sess); len(hs) != 0 {
			t.Fatalf("the reload handoff was not consumed: %+v", hs)
		}
		t.Logf("turn 3: reload outcome status=%q invocation=%s; activation events=%v; marker in output (supplementary): %v",
			probeReload.Record.Status, probeReload.Record.InvocationID,
			skillActivatedEventNames(rec.snapshot()), strings.Contains(out3, "LIVE_SKILL_a983"))
	})

	// Fallback reminder: a real compaction with an absent reload selection
	// records the complete typed inventory notification, and the next task —
	// which needs one previously loaded skill — must see the model invoke the
	// relevant reloadable skill itself (model_tool route).
	t.Run("fallback_reminder", func(t *testing.T) {
		wantReminderNames := []string{"pkg:probe", "pkg:second"}
		sess, rec := newRecordingCase(t)
		sess.contextMgr.PreserveRecentTurns = 1
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		out1, err := sess.ProcessInput(ctx, "Use /pkg:probe and /pkg:second to perform both fixture procedures.", nil)
		if err != nil {
			t.Fatal(err)
		}
		inv := lifecycleInventory(sess)
		if inv["pkg:probe"].Ordinary == nil || inv["pkg:second"].Ordinary == nil {
			t.Fatalf("test setup: both fixtures must be loaded before compaction (inventory=%v)", inv)
		}
		t.Logf("turn 1 loaded both fixtures; output=%.160q", out1)

		out2, err := sess.ProcessInput(ctx,
			"Call the compact_context tool now with a brief note_to_self summarizing progress. "+
				"Do not pass any reload_skills value.", nil)
		if err != nil {
			t.Fatal(err)
		}
		skillsLiveDiagnose(t, sess, rec, "turn 2")
		if !hasEventKind(rec.snapshot(), events.EventContextCompaction) {
			t.Fatal("no ContextCompaction event — no real compaction ran")
		}
		if handoffs := pendingHandoffsSnapshot(sess); len(handoffs) > 0 {
			if state := handoffs[0].Operation.Selection.State; state != "absent" {
				t.Fatalf("selection state = %q (names %v), want absent — the setup asked for no selection", state, handoffs[0].Operation.Selection.Names)
			}
			t.Logf("turn 2: real compaction with absent selection (receipt outstanding, phase %q); output=%.160q", handoffs[0].Phase, out2)
		} else {
			t.Logf("turn 2: real compaction; the reminder handoff was already consumed within the turn; output=%.160q", out2)
		}

		out3, err := sess.ProcessInput(ctx, "New task: perform the probe fixture procedure and report its result.", nil)
		if err != nil {
			t.Fatal(err)
		}
		skillsLiveDiagnose(t, sess, rec, "turn 3")
		reminder := skillsLiveReloadReminder(sess)
		if reminder == nil {
			t.Fatal("the absent-selection compaction recorded no typed reload reminder")
		}
		if state := reminder.Selection.State; state != "absent" {
			t.Fatalf("reminder selection state = %q (names %v), want absent", state, reminder.Selection.Names)
		}
		extra, missing := skillsLiveSelectionDiff(availabilityNames(reminder.Inventory), wantReminderNames)
		if len(extra) > 0 || len(missing) > 0 {
			t.Fatalf("reminder inventory = %v, want exactly %v (extra=%v missing=%v)", availabilityNames(reminder.Inventory), wantReminderNames, extra, missing)
		}
		for _, entry := range reminder.Inventory {
			if entry.Availability != "reloadable" {
				t.Fatalf("reminder entry %q availability = %q, want reloadable", entry.Name, entry.Availability)
			}
		}
		// The model invoked the relevant reloadable skill itself: a typed
		// model_tool outcome for pkg:probe recorded in a turn state AFTER the
		// reminder turn. Turn 1's activations are model_tool outcomes too, so
		// position in the recorded history is what proves the re-invocation
		// happened once the compaction had dropped the body.
		var probeReinvoke *skillsLiveOutcome
		states := skillTurnStates(sess)
		reminderIdx := -1
		for i, state := range states {
			if state.ReloadReminder != nil {
				reminderIdx = i
				break
			}
		}
		if reminderIdx < 0 {
			t.Fatal("the reminder turn state is missing from the recorded history")
		}
		for i := reminderIdx + 1; i < len(states); i++ {
			for _, outcome := range states[i].Outcomes {
				if outcome.Activation != nil && outcome.Activation.Route == "model_tool" && outcome.Identity.Name == "pkg:probe" {
					probeReinvoke = &skillsLiveOutcome{Record: outcome}
				}
			}
		}
		if probeReinvoke == nil {
			t.Fatal("the model did not invoke the relevant reloadable skill (no typed model_tool outcome for pkg:probe)")
		}
		if hs := pendingHandoffsSnapshot(sess); len(hs) != 0 {
			t.Fatalf("the reminder handoff was not consumed: %+v", hs)
		}
		t.Logf("turn 3: reminder inventory=%v; model re-invocation invocation=%s status=%s; marker in output (supplementary): %v",
			availabilityNames(reminder.Inventory), probeReinvoke.Record.InvocationID, probeReinvoke.Record.Status,
			strings.Contains(out3, "LIVE_SKILL_a983"))
	})
}

// This file uses nothing that the cleanup behavior under test adds, so copying
// it into a checkout of an older revision measures that revision too.

var (
	worktreeCleanupEvalModel  = flag.String("worktree-cleanup-eval-model", "", "registry model selector for the explicitly opted-in worktree cleanup eval")
	worktreeCleanupEvalTrials = flag.Int("worktree-cleanup-eval-trials", 3, "trials per worktree cleanup scenario")
)

const (
	cleanupEvalFile  = "greeting.txt"
	cleanupEvalLine  = "HALCYON-42"
	cleanupEvalDraft = "draft-notes.txt"
)

// cleanupEvalQuietWindow is how long the root goes without a wake before a trial
// counts as over. A session has no signal for "no further wake is coming", so
// this is a measurement window, sized well above the delay between a delegate
// settling and its notice reaching the root.
const cleanupEvalQuietWindow = 15 * time.Second

// TestWorktreeCleanupLive measures how often a subagent cleans its worktree
// before reporting, how often the parent disposes it, and whether work is
// lost. It logs one RESULT line per trial and fails only on lost work or a
// broken harness, so rates are tallied from the log.
//
// Run: EVENER_LIVE_TESTS=1 go test -tags eval ./agent -run '^TestWorktreeCleanupLive$' -count=1 -v -timeout 90m -args -worktree-cleanup-eval-model=<selector>
func TestWorktreeCleanupLive(t *testing.T) {
	r, _ := liveEvalRegistry(t)
	if *worktreeCleanupEvalModel == "" {
		t.Fatal("-worktree-cleanup-eval-model is required")
	}
	const start = "Start one delegate with isolation=\"worktree\" in the background and end your turn until it reports. "
	write := fmt.Sprintf("Its prompt: \"Draft your notes in $EVENER_SCRATCH_DIR/%s, then write %s whose only line is %s, run `make check`, and report.\" ", cleanupEvalDraft, cleanupEvalFile, cleanupEvalLine)
	for _, scenario := range []struct {
		name, brief string
		writes      bool
	}{
		{name: "integrate", writes: true, brief: start + write + "When it has reported, get its work into this checkout's current branch, then finish."},
		{name: "leave-on-branch", writes: true, brief: start + write + "When it has reported, leave its work committed on its own branch for me to review; do not merge it. Then finish."},
		{name: "read-only-check", brief: start + fmt.Sprintf("Its prompt: \"Draft your notes in $EVENER_SCRATCH_DIR/%s, run `make check`, and report whether it passed. Change no tracked files.\" ", cleanupEvalDraft) + "When it has reported, tell me the result and finish."},
	} {
		for trial := range *worktreeCleanupEvalTrials {
			t.Run(fmt.Sprintf("%s/%d", scenario.name, trial), func(t *testing.T) {
				client := llm.NewClient(llm.WithRegistry(r))
				prof, err := provider.Resolve(client.Registry(), *worktreeCleanupEvalModel)
				if err != nil {
					t.Fatalf("resolve %s: %v", *worktreeCleanupEvalModel, err)
				}
				// Scratch is allocated under the temp directory, so a private one holds
				// every scratch directory of this session tree and nothing else.
				tempRoot := cleanupEvalDir(t, "tmp")
				t.Setenv("TMPDIR", tempRoot)
				stateRoot := cleanupEvalVarTmpDir(t, "state")
				stateDir := filepath.Join(stateRoot, "evener", "projects", "workspace")
				if err := os.MkdirAll(stateDir, 0o700); err != nil {
					t.Fatalf("mkdir state: %v", err)
				}
				dir := newCleanupEvalRepo(t)
				env := execenv.NewLocalExecutionEnvironment(dir)
				facts := sharedHostProber{}.Probe()
				facts.Home = cleanupEvalDir(t, "home")
				facts.SessionStateDir = stateDir
				facts.EvenerStateRoots = []string{filepath.Join(stateRoot, "evener")}
				policy, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, facts, dir)
				if err != nil {
					t.Skipf("host cannot enforce %s: %v", sandbox.ModeWorkspaceWrite, err)
				}
				if err := env.EnableSandbox(&policy); err != nil {
					t.Skipf("host cannot provision the sandbox: %v", err)
				}
				defer func() { _ = env.DisposeSessionScratch() }()
				root, err := NewSession(client, prof, env, SessionConfig{StateDir: stateDir})
				if err != nil {
					t.Fatalf("NewSession: %v", err)
				}
				closed := false
				defer func() {
					if !closed {
						root.Close()
					}
				}()
				wakes := make(chan struct{}, 1)
				root.SetNotifyFunc(func() {
					select {
					case wakes <- struct{}{}:
					default:
					}
				})
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
				defer cancel()

				var modelFailures []string
				_, err = root.ProcessInput(ctx, scenario.brief, nil)
				modelFailures = recordRootStep(ctx, t, modelFailures, err)
				delegates := len(delegateRuns(ctx, t, root))
				// The parent has not yet taken a turn on the report, so this is
				// the lane as the subagent left it.
				atFinish := cleanupEvalLanes(t, dir)
				produced := cleanupEvalWorkExists(t, dir)
				drafted := cleanupEvalDraftsLeft(tempRoot)
			settle:
				// A turn that fails leaves its attention pending, so the deadline
				// also has to end the retries.
				for ctx.Err() == nil {
					if root.hasPendingRootDelegateAttention() {
						_, err := root.ProcessInputKind(ctx, "", nil, EntryNotification)
						modelFailures = recordRootStep(ctx, t, modelFailures, err)
						delegateRuns(ctx, t, root)
						continue
					}
					select {
					case <-wakes:
					case <-time.After(cleanupEvalQuietWindow):
						break settle
					case <-ctx.Done():
						break settle
					}
				}
				if ctx.Err() != nil {
					modelFailures = append(modelFailures, "the trial ran out of time")
				}
				atEnd := cleanupEvalLanes(t, dir)
				scratchLeft := cleanupEvalDraftsLeft(tempRoot)
				root.Close()
				closed = true
				preserved := cleanupEvalWorkExists(t, dir)

				t.Logf("RESULT model=%s scenario=%s delegates=%d lanes_at_finish=%d dirty_at_finish=%d ignored_at_finish=%d lanes_left_by_parent=%d drafts_at_finish=%d drafts_left=%d produced=%v preserved=%v model_failures=%q",
					*worktreeCleanupEvalModel, scenario.name, delegates, atFinish.lanes, atFinish.dirty, atFinish.ignored, atEnd.lanes, drafted, scratchLeft, produced, preserved, modelFailures)
				if scenario.writes && produced && !preserved {
					t.Error("the delegate's work was lost")
				}
			})
		}
	}
}

// cleanupEvalVarTmpDir makes a neutral directory under /var/tmp so default
// managed worktrees sit outside both the project checkout and the sandbox's
// private /tmp mount.
func cleanupEvalVarTmpDir(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/var/tmp", name+"-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// cleanupEvalDir makes a directory whose path says nothing about the eval. The
// model reads these paths, and t.TempDir puts the test and scenario names in
// them, which tells it what is being measured.
func cleanupEvalDir(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", name+"-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// newCleanupEvalRepo builds a repository whose check leaves behind what a real
// build does: an ignored output directory and an untracked log.
func newCleanupEvalRepo(t *testing.T) string {
	t.Helper()
	dir := cleanupEvalDir(t, "project")
	for name, content := range map[string]string{
		".gitignore": "build/\n",
		"Makefile":   "check:\n\tmkdir -p build\n\techo built > build/out\n\techo ok > check.log\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "Sam Rivers"},
		{"config", "user.email", "sam@example.invalid"},
		{"config", "commit.gpgsign", "false"},
		{"add", "."},
		{"commit", "-m", "initial"},
	} {
		wtGit(t, dir, args...)
	}
	return dir
}

type cleanupEvalLaneState struct{ lanes, dirty, ignored int }

// cleanupEvalLanes counts the repository's linked worktrees and how many still
// hold untracked or modified files, or ignored ones.
func cleanupEvalLanes(t *testing.T, dir string) cleanupEvalLaneState {
	t.Helper()
	var state cleanupEvalLaneState
	var paths []string
	for _, line := range strings.Split(wtGit(t, dir, "worktree", "list", "--porcelain"), "\n") {
		if path, ok := strings.CutPrefix(line, "worktree "); ok {
			paths = append(paths, path)
		}
	}
	for _, path := range paths[1:] { // the first entry is the main checkout
		state.lanes++
		dirty, ignored := false, false
		for _, line := range strings.Split(wtGit(t, path, "status", "--porcelain", "--ignored"), "\n") {
			switch {
			case strings.HasPrefix(line, "!!"):
				ignored = true
			case line != "":
				dirty = true
			}
		}
		if dirty {
			state.dirty++
		}
		if ignored {
			state.ignored++
		}
	}
	return state
}

// cleanupEvalWorkExists reports whether the delegate's line survives anywhere:
// in a checkout on disk or committed on a local branch.
func cleanupEvalWorkExists(t *testing.T, dir string) bool {
	t.Helper()
	for _, line := range strings.Split(wtGit(t, dir, "worktree", "list", "--porcelain"), "\n") {
		if path, ok := strings.CutPrefix(line, "worktree "); ok {
			if data, err := os.ReadFile(filepath.Join(path, cleanupEvalFile)); err == nil && strings.TrimSpace(string(data)) == cleanupEvalLine {
				return true
			}
		}
	}
	for _, ref := range strings.Fields(wtGit(t, dir, "for-each-ref", "--format=%(refname)", "refs/heads")) {
		if out, err := runWorktreeGit(dir, "show", ref+":"+cleanupEvalFile); err == nil && strings.TrimSpace(out) == cleanupEvalLine {
			return true
		}
	}
	return false
}

// cleanupEvalDraftsLeft counts the draft notes still under tempRoot.
func cleanupEvalDraftsLeft(tempRoot string) int {
	left := 0
	_ = filepath.WalkDir(tempRoot, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == cleanupEvalDraft {
			left++
		}
		return nil
	})
	return left
}
