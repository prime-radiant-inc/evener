package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appoverlay"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// instructionDocConfig builds a workspace holding a repo instruction file, a
// personal instruction file, and a --system-prompt-append file, and returns its
// directory with the session config that reads all three.
func instructionDocConfig(t *testing.T, role string, delegate bool) (string, SessionConfig) {
	t.Helper()
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "AGENTS.md"), sentinelProjectDoc+"\n")
	personal := filepath.Join(t.TempDir(), "AGENTS.md")
	writeTestFile(t, personal, sentinelPersonalDoc+"\n")
	appended := filepath.Join(t.TempDir(), "append.md")
	writeTestFile(t, appended, sentinelAppend+"\n")
	cfg := SessionConfig{
		AgentName:          role,
		MaxSubagentDepth:   2,
		AgentsDocPath:      personal,
		SystemPromptAppend: []string{appended},
		testOnly:           testConfig{skipGitSnapshot: true},
	}
	if delegate {
		cfg.spawn.parentSessionID = "instruction-doc-parent"
		cfg.spawn.depth = 1
	}
	return dir, cfg
}

// checkInstructionDocSentinels asserts whether the rendered prompt carries the
// personal and repo instruction files. The sentinels are opaque markers of the
// input files, so this reads the data flow and no prompt prose.
func checkInstructionDocSentinels(t *testing.T, prompt string, want bool) {
	t.Helper()
	for _, sentinel := range []string{sentinelProjectDoc, sentinelPersonalDoc} {
		if got := strings.Contains(prompt, sentinel); got != want {
			t.Errorf("prompt contains %q = %v, want %v", sentinel, got, want)
		}
	}
}

// TestPromptInstructionDocsByRole pins which sessions render the user's
// instruction files (#2579): a root and every working delegate render the
// personal and repo docs, the read-only explorer skips them, and only a root
// renders the --system-prompt-append files.
func TestPromptInstructionDocsByRole(t *testing.T) {
	t.Parallel()
	roles := []struct {
		name     string
		role     string
		delegate bool
	}{
		{name: "root", role: "", delegate: false},
		{name: "default delegate", role: "default", delegate: true},
		{name: "subagent delegate", role: "subagent", delegate: true},
		{name: "doctor delegate", role: "doctor", delegate: true},
		{name: "custom working delegate", role: "reviewer", delegate: true},
		{name: "explorer delegate", role: "explorer", delegate: true},
	}
	for _, tc := range roles {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, cfg := instructionDocConfig(t, tc.role, tc.delegate)
			sess := newSession(t, withDir(dir), withConfig(cfg))

			// Premise: every session loads both docs and the append file. Only
			// the render gate differs, so an absent sentinel below is the gate
			// and not missing data.
			data, _ := sess.buildPromptData(sess.env)
			if len(data.ProjectDocs) != 2 {
				t.Fatalf("test setup: loaded %d instruction docs, want 2", len(data.ProjectDocs))
			}
			if len(data.CLIAppends) != 1 {
				t.Fatalf("test setup: loaded %d CLI appends, want 1", len(data.CLIAppends))
			}

			prompt, warning, _ := sess.renderSystemPrompt(sess.env)
			if warning != "" {
				t.Fatalf("render system prompt: %s", warning)
			}

			checkInstructionDocSentinels(t, prompt, tc.role != "explorer")

			// The append files stay root-only: a delegate never gets them.
			wantAppend := !tc.delegate
			if got := strings.Contains(prompt, sentinelAppend); got != wantAppend {
				t.Errorf("prompt contains the CLI append = %v, want %v", got, wantAppend)
			}
		})
	}
}

// buildInstructionDocDelegate spawns a real delegate under a parent whose
// workspace and personal path carry the instruction docs, so the child's own
// init loads them the way a production delegate does.
func buildInstructionDocDelegate(t *testing.T, agentType string) *Session {
	t.Helper()
	dir, cfg := instructionDocConfig(t, "", false)
	cfg.StateDir = t.TempDir()
	cfg.testOnly.sandboxProber = bwrapCapableProber(t.TempDir())
	parent := newSession(t, withDir(dir), withConfig(cfg))
	var allowance int
	prepared := prepareStableChild(t, parent, delegateArgs{Task: "task", AgentType: agentType, DelegationAllowance: &allowance})
	child := prepared.sub.sess
	t.Cleanup(child.Close)
	return child
}

// TestSpawnedDelegateInstructionDocs proves the render gate through the stable
// spawn path: a working delegate's prompt carries the personal and repo docs
// and no append text, while an explorer's prompt carries neither doc.
func TestSpawnedDelegateInstructionDocs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		agentType string
		wantDocs  bool
	}{
		{name: "working subagent", agentType: "", wantDocs: true},
		{name: "explorer", agentType: "explorer", wantDocs: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			child := buildInstructionDocDelegate(t, tc.agentType)
			if !child.isSubagentSession() {
				t.Fatal("test setup: spawned session is not a delegate")
			}
			data, _ := child.buildPromptData(child.env)
			if len(data.ProjectDocs) != 2 {
				t.Fatalf("test setup: delegate loaded %d instruction docs, want 2", len(data.ProjectDocs))
			}
			prompt, warning, _ := child.renderSystemPrompt(child.env)
			if warning != "" {
				t.Fatalf("render system prompt: %s", warning)
			}
			checkInstructionDocSentinels(t, prompt, tc.wantDocs)
			if strings.Contains(prompt, sentinelAppend) {
				t.Error("delegate prompt carries the root-only CLI append")
			}
		})
	}
}

// forceSystemPromptRenderFailure makes the embedded template renderer fail, so
// renderSystemPrompt takes its warning path. The renderer is a package var
// precisely so a test can do this; it is the only way to reach that path,
// because the templates it renders are compiled into the binary.
func forceSystemPromptRenderFailure(t *testing.T) {
	old := executeSystemPromptTemplate
	executeSystemPromptTemplate = func(promptData) (string, error) {
		return "", errors.New("forced render failure")
	}
	t.Cleanup(func() { executeSystemPromptTemplate = old })
}

// awaitOrFail runs fn and fails loudly if it has not returned within the
// budget, instead of hanging until the package timeout. A self-deadlock and a
// slow machine look identical to a bare channel receive; only one of them
// should be able to eat the whole package clock.
func awaitOrFail(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not return within 30s: it is deadlocked, not slow", what)
	}
}

// TestSetModelReportsRenderFailureWithoutSelfDeadlock is the third site that
// refreshes the prompt cache under s.mu, and the one an earlier lexical scan of
// mine missed: SetModel's guard clauses unlock and return, which fooled a
// held-lock counter into thinking the region had closed by the time it reached
// the refresh.
//
// That miss is the reason the rule is enforced in the callee rather than at the
// call sites -- but reportPromptRenderFailure still says callers MUST invoke it
// after releasing s.mu, so the rule was RELOCATED, not retired, and each of the
// three unlocked call sites needs its own pin. Moving this one above
// s.mu.Unlock() leaves the whole package green without this test.
//
// Unlike its two siblings this drives a real session, because SetModel resolves
// a profile and rewrites session state before it ever reaches the refresh.
func TestSetModelReportsRenderFailureWithoutSelfDeadlock(t *testing.T) {
	// Built directly rather than through newSession: that helper registers
	// t.Cleanup(sess.Close), and Close needs s.mu -- the exact mutex the failure
	// under test leaves held. The cleanup would then block forever and convert a
	// named 10s failure into a package timeout that reads as a flake. This is the
	// same fixture hazard, one layer down.
	//
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	const cachedSentinel = "CACHED_VALID_PROMPT_SENTINEL"
	sess.mu.Lock()
	sess.cachedSystemPrompt = cachedSentinel
	// The state a session that launched with a failed render is in: nothing
	// frozen, so SetModel's recovery path runs. A successful launch freezes turn 0
	// and every later refresh short-circuits, which would leave SetModel's warning
	// unexercised. Flipped here rather than by breaking the render before
	// NewSession, because a construction-time failure has already put its own
	// warning on the channel by the time this test drains it.
	sess.systemPromptFrozen = false
	sess.mu.Unlock()
	forceSystemPromptRenderFailure(t)

	awaitOrFail(t, "SetModel with a failing prompt render", func() {
		if err := sess.SetModel("", "gpt-5.2"); err != nil {
			t.Errorf("SetModel: %v", err)
		}
	})

	if !sawRenderFailureWarning(sess) {
		t.Fatal("no warning emitted: the render failure was swallowed")
	}
	if sess.cachedSystemPrompt != cachedSentinel {
		t.Fatalf("cached prompt after a failed SetModel refresh = %q, want the previous valid prompt", sess.cachedSystemPrompt)
	}
	// Closed here rather than in a t.Cleanup, and deliberately: the failure this
	// test exists to catch leaves s.mu held by a parked goroutine, and Close
	// needs that mutex. A cleanup would hang on it and turn a named 10s failure
	// into a package timeout that reads as a flake. Reached only when SetModel
	// returned, so the lock is free.
	sess.Close()
}

// TestConstructionRenderFailureArrivesAfterSessionStart pins the fourth call
// site, which is the one that must NOT emit.
//
// initSessionState refreshes the prompt cache during construction, before
// SESSION_START has been emitted. A diagnostic that reaches the stream first has
// no tracked thread to land on and is lost for good rather than merely reordered
// (see emitSessionStartEnvelope), so this site buffers into
// pendingTranscriptWarnings instead of reporting immediately.
//
// Asserting ORDER rather than presence is what makes this a pin: replacing the
// buffer with a direct report still emits the warning, and only its position
// relative to SESSION_START says which one happened.
func TestConstructionRenderFailureArrivesAfterSessionStart(t *testing.T) {
	forceSystemPromptRenderFailure(t)
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	sawStart := false
	for {
		select {
		case ev := <-sess.Events():
			if ev.Kind == events.EventSessionStart {
				sawStart = true
				continue
			}
			warning, ok := ev.Data.(events.WarningData)
			if !ok || !strings.Contains(warning.Message, "forced render failure") {
				continue
			}
			if !sawStart {
				t.Fatal("the render-failure warning was emitted BEFORE SESSION_START: " +
					"a client has no thread to land it on yet, so it is lost, not reordered")
			}
			return
		default:
			t.Fatal("construction never reported the render failure")
		}
	}
}

// sawRenderFailureWarning drains what the session has emitted and reports
// whether the prompt render failure is among it. SetModel emits a model-changed
// event too, so this cannot just read the first event off the channel.
func sawRenderFailureWarning(s *Session) bool {
	for {
		select {
		case ev := <-s.Events():
			if warning, ok := ev.Data.(events.WarningData); ok &&
				strings.Contains(warning.Message, "forced render failure") {
				return true
			}
		default:
			return false
		}
	}
}

func promptWarningSession(t *testing.T) *Session {
	t.Helper()
	return &Session{
		id:      "prompt-warning",
		profile: NewOpenAIProfile("gpt-5.2"),
		reg:     tool.NewRegistry(),
		env:     execenv.NewLocalExecutionEnvironment(t.TempDir()),
		stream:  newEventStream(16),
	}
}

// TestRegisterToolReportsRenderFailureWithoutSelfDeadlock pins the lock
// discipline for the system prompt's own failure warning.
//
// registerTool rebuilds the prompt cache under s.mu, and it must: the cache and
// the env it derives from are both guarded by that mutex. But the render can
// fail, and reporting that failure means emitting -- and emit's very first act
// is activeCausalProvenance(), which takes s.mu. On a non-reentrant mutex that
// is a self-deadlock, reached with no concurrency at all.
//
// So the warning must leave the critical section before it is emitted. This
// test drives the real entry point rather than renderSystemPrompt directly:
// calling the renderer straight only proves the failure path returns a string,
// which it did while the lock bug was live.
func TestRegisterToolReportsRenderFailureWithoutSelfDeadlock(t *testing.T) {
	forceSystemPromptRenderFailure(t)
	s := promptWarningSession(t)

	awaitOrFail(t, "RegisterTool with a failing prompt render", func() {
		s.registerTool("probe", "d", map[string]any{}, func(context.Context, any) (any, error) { return nil, nil })
	})

	// The failure must still be reported. A fix that silences the warning to
	// dodge the lock would pass a liveness-only assertion.
	select {
	case ev := <-s.Events():
		warning, ok := ev.Data.(events.WarningData)
		if !ok {
			t.Fatalf("emitted %T, want WarningData", ev.Data)
		}
		if !strings.Contains(warning.Message, "forced render failure") {
			t.Fatalf("warning = %q, want it to name the render failure", warning.Message)
		}
	default:
		t.Fatal("no warning emitted: the render failure was swallowed")
	}
}

// TestSwapEnvAndRefreshReportsRenderFailureWithoutSelfDeadlock is the same
// contract at the other call site that refreshes the prompt cache under s.mu.
// The two are pinned separately because they are separate critical sections:
// fixing one does not fix the other, and only a per-site test says so.
func TestSwapEnvAndRefreshReportsRenderFailureWithoutSelfDeadlock(t *testing.T) {
	forceSystemPromptRenderFailure(t)
	s := promptWarningSession(t)
	// Built via WithWorkingDirectory, never NewLocalExecutionEnvironment:
	// swapEnvAndRefresh's contract requires it, and a test that violates the
	// contract is testing a state production cannot reach.
	next := s.env.(*execenv.LocalExecutionEnvironment).WithWorkingDirectory(t.TempDir())

	awaitOrFail(t, "swapEnvAndRefresh with a failing prompt render", func() {
		s.swapEnvAndRefresh(next, nil)
	})

	select {
	case ev := <-s.Events():
		changed, ok := ev.Data.(events.EnvironmentChangedData)
		if ev.Kind != events.EventEnvironmentChanged || !ok || changed.WorkingDir != next.WorkingDirectory() {
			t.Fatalf("installed cwd event = %#v, want EnvironmentChangedData for %q", ev, next.WorkingDirectory())
		}
	default:
		t.Fatal("no installed cwd event emitted")
	}

	select {
	case ev := <-s.Events():
		warning, ok := ev.Data.(events.WarningData)
		if !ok {
			t.Fatalf("emitted %T, want WarningData", ev.Data)
		}
		if !strings.Contains(warning.Message, "forced render failure") {
			t.Fatalf("warning = %q, want it to name the render failure", warning.Message)
		}
	default:
		t.Fatal("no warning emitted: the render failure was swallowed")
	}
	select {
	case ev := <-s.Events():
		t.Fatalf("unexpected event after installed cwd and warning: %#v", ev)
	default:
	}
}

func TestSetGoalReportsRenderFailureWithoutSelfDeadlock(t *testing.T) {
	forceSystemPromptRenderFailure(t)
	s := promptWarningSession(t)

	awaitOrFail(t, "SetGoal with a failing prompt render", func() {
		if _, err := s.SetGoal(context.Background(), "test goal"); err != nil {
			t.Errorf("SetGoal: %v", err)
		}
	})

	if !sawRenderFailureWarning(s) {
		t.Fatal("no warning emitted: the render failure was swallowed")
	}
}

func TestClearGoalReportsRenderFailureWithoutSelfDeadlock(t *testing.T) {
	forceSystemPromptRenderFailure(t)
	s := promptWarningSession(t)

	awaitOrFail(t, "ClearGoal with a failing prompt render", func() {
		if err := s.ClearGoal(); err != nil {
			t.Errorf("ClearGoal: %v", err)
		}
	})

	if !sawRenderFailureWarning(s) {
		t.Fatal("no warning emitted: the render failure was swallowed")
	}
}

// SystemPromptAppend files are documented as always applied. A file that cannot
// be read is still skipped, but the omission must be disclosed through the
// existing render-warning channel instead of silently dropping the operator's
// instructions (CORE-08).
func TestRefreshSystemPromptCacheDisclosesUnreadableAppend(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "extra.md")
	const goodSentinel = "GOOD_APPEND_SENTINEL"
	if err := os.WriteFile(good, []byte(goodSentinel), 0o644); err != nil {
		t.Fatalf("write append file: %v", err)
	}
	missing := filepath.Join(dir, "does-not-exist.md")

	sess := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth:   1,
		SystemPromptAppend: []string{good, missing},
	}))
	sess.systemPromptFrozen = false // the launch render is the refresh path's only frozen caller
	warning, _ := sess.refreshSystemPromptCache(sess.env)
	if warning == "" {
		t.Fatal("an unreadable SystemPromptAppend file was skipped without any diagnostic")
	}
	if !strings.Contains(sess.cachedSystemPrompt, goodSentinel) {
		t.Fatalf("the readable append file was not applied:\n%s", sess.cachedSystemPrompt)
	}
}

// A failed refresh must not replace a valid cached prompt with diagnostic
// prose: the model would then run on "Template rendering failed: ..." instead
// of the last prompt that rendered (CORE-08).
func TestRefreshSystemPromptCacheKeepsValidPromptOnRenderFailure(t *testing.T) {
	const cachedSentinel = "CACHED_VALID_PROMPT_SENTINEL"
	sess := newSession(t)
	sess.mu.Lock()
	sess.cachedSystemPrompt = cachedSentinel
	sess.mu.Unlock()

	forceSystemPromptRenderFailure(t)
	sess.systemPromptFrozen = false // the launch render is the refresh path's only frozen caller
	warning, _ := sess.refreshSystemPromptCache(sess.env)
	if warning == "" {
		t.Fatal("the render failure was not reported")
	}
	if sess.cachedSystemPrompt != cachedSentinel {
		t.Fatalf("cached prompt after a failed refresh = %q, want the previous valid prompt", sess.cachedSystemPrompt)
	}
}

func TestPrepareLaunchSystemPromptSelection(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	overridePath := filepath.Join(dir, "override.md")
	const overrideSentinel = "PREPARE_LAUNCH_OVERRIDE_SENTINEL"
	writeTestFile(t, overridePath, overrideSentinel)
	missing := filepath.Join(dir, "does-not-exist.md")
	const restoredSentinel = "PREPARE_LAUNCH_RESTORED_SENTINEL"
	failedRender := schema.RenderFailureSystemPrompt(errors.New("forced render failure"))
	for _, tc := range []struct {
		name         string
		file         string
		restored     string
		subagent     bool
		wantRestored string
		wantOverride string
		wantReadErr  bool
	}{
		{name: "fresh root reads configured override", file: overridePath, wantOverride: overrideSentinel},
		{name: "restored prompt suppresses override read", file: missing, restored: restoredSentinel, wantRestored: restoredSentinel},
		{name: "failed render prose asks for override", file: overridePath, restored: failedRender, wantOverride: overrideSentinel},
		{name: "subagent skips root-only override read", file: overridePath, subagent: true},
		{name: "missing override fails fresh root", file: missing, wantReadErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := promptWarningSession(t)
			s.cfg.SystemPromptFile = tc.file
			if tc.subagent {
				s.cfg.spawn.parentSessionID = "prepare-launch-parent"
			}
			restored, err := s.prepareLaunchSystemPrompt(tc.restored)
			if tc.wantReadErr {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("prepareLaunchSystemPrompt error = %v, want os.ErrNotExist", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("prepareLaunchSystemPrompt: %v", err)
			}
			if restored != tc.wantRestored {
				t.Fatalf("restored prompt = %q, want %q", restored, tc.wantRestored)
			}
			if s.systemPromptOverride != tc.wantOverride {
				t.Fatalf("override = %q, want %q", s.systemPromptOverride, tc.wantOverride)
			}
		})
	}
}

func TestInstallLaunchSystemPromptSelection(t *testing.T) {
	t.Parallel()
	t.Run("restored prompt installs verbatim with its source", func(t *testing.T) {
		t.Parallel()
		s := newSession(t)
		const restoredSentinel = "INSTALL_RESTORED_PROMPT_SENTINEL"
		s.cachedSystemPrompt, s.systemPromptFrozen, s.promptSourceLog, s.persistFallbackPrompt = "", false, nil, false
		s.projectDocs = nil

		warning, failed := s.installLaunchSystemPrompt(s.env, restoredSentinel)
		if warning != "" || failed {
			t.Fatalf("install restored: warning=%q failed=%v", warning, failed)
		}
		if s.cachedSystemPrompt != restoredSentinel || !s.systemPromptFrozen || s.persistFallbackPrompt {
			t.Fatalf("restored install: prompt=%q frozen=%v persistFallback=%v",
				s.cachedSystemPrompt, s.systemPromptFrozen, s.persistFallbackPrompt)
		}
		wantSources := []promptSource{{Label: restoredSystemPromptLabel, Size: len(restoredSentinel)}}
		if !slices.Equal(s.promptSourceLog, wantSources) {
			t.Fatalf("restored sources = %+v, want %+v", s.promptSourceLog, wantSources)
		}
		if s.projectDocs != nil {
			t.Fatalf("restored install loaded instruction docs: %+v", s.projectDocs)
		}
	})
	t.Run("fresh launch renders the prompt and reports every source", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		appendPath := filepath.Join(dir, "append.md")
		const appendSentinel = "INSTALL_FRESH_APPEND_SENTINEL"
		writeTestFile(t, appendPath, appendSentinel)
		s := newSession(t, withConfig(SessionConfig{
			MaxSubagentDepth:   1,
			SystemPromptAppend: []string{appendPath},
			testOnly:           testConfig{skipGitSnapshot: true},
		}))
		s.cachedSystemPrompt, s.systemPromptFrozen, s.promptSourceLog, s.persistFallbackPrompt = "", false, nil, false
		wantPrompt, wantWarning, wantFailed := s.renderSystemPrompt(s.env)
		if wantWarning != "" || wantFailed {
			t.Fatalf("reference render: warning=%q failed=%v", wantWarning, wantFailed)
		}
		wantSources := append([]promptSource(nil), s.promptSourceLog...)
		if !strings.Contains(wantPrompt, appendSentinel) {
			t.Fatalf("reference render missing append sentinel:\n%s", wantPrompt)
		}
		s.cachedSystemPrompt, s.systemPromptFrozen, s.promptSourceLog, s.persistFallbackPrompt = "", false, nil, false

		warning, failed := s.installLaunchSystemPrompt(s.env, "")
		if warning != "" || failed {
			t.Fatalf("install fresh: warning=%q failed=%v", warning, failed)
		}
		if s.cachedSystemPrompt != wantPrompt {
			t.Fatal("fresh install rendered different bytes than renderSystemPrompt")
		}
		if !slices.Equal(s.promptSourceLog, wantSources) {
			t.Fatalf("fresh sources = %+v, want %+v", s.promptSourceLog, wantSources)
		}
		if !s.systemPromptFrozen || s.persistFallbackPrompt {
			t.Fatalf("fresh install state: frozen=%v persistFallback=%v", s.systemPromptFrozen, s.persistFallbackPrompt)
		}
	})
}

// Not parallel: forceSystemPromptRenderFailure replaces the package-wide
// template renderer.
func TestInstallLaunchSystemPromptRenderFailureFallback(t *testing.T) {
	s := newSession(t)
	s.cachedSystemPrompt, s.systemPromptFrozen, s.promptSourceLog, s.persistFallbackPrompt = "", false, nil, false
	forceSystemPromptRenderFailure(t)

	warning, failed := s.installLaunchSystemPrompt(s.env, "")
	if !failed || warning == "" {
		t.Fatalf("failed launch render: warning=%q failed=%v", warning, failed)
	}
	if s.cachedSystemPrompt == "" {
		t.Fatal("a failed launch render with an empty cache installed no diagnostic prose")
	}
	if s.systemPromptFrozen || !s.persistFallbackPrompt {
		t.Fatalf("failed launch state: frozen=%v persistFallback=%v", s.systemPromptFrozen, s.persistFallbackPrompt)
	}
	if len(s.promptSourceLog) != 0 {
		t.Fatalf("failed launch render recorded sources %+v, want none", s.promptSourceLog)
	}
}

// Callers must run serially because the logger is process-wide.
func captureSummaryLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &output
}

// Removing the log at publication must fail even though the warning still
// reaches the event stream.
func TestSummaryFailureJourney(t *testing.T) {
	output := captureSummaryLog(t)

	stateDir := t.TempDir()
	hookPath := filepath.Join(stateDir, "hook-input.json")
	command, err := json.Marshal("cat > " + fmt.Sprintf("%q", hookPath))
	if err != nil {
		t.Fatal(err)
	}
	pluginDir := writePluginHooks(t, "summary-notification", fmt.Sprintf(`{"hooks":{"Notification":[{"matcher":"*","hooks":[{"type":"command","command":%s}]}]}}`, command))
	var recovered atomic.Bool
	adapter := &agenttest.ModelTrackingAdapter{Provider: "openai", Respond: func(req llm.Request) (llm.Response, error) {
		if req.Model != "cheap-fixture" {
			return agenttest.FinalResponse("next-turn-32b1"), nil
		}
		if !recovered.Load() {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 429, "private-body-a8d9", map[string]any{"prompt": "private-prompt-f6c2"}, nil)
		}
		return llm.Response{Message: llm.Assistant("## Progress\nsummary-restored-94a1")}, nil
	}}
	client := llm.NewClient()
	client.Register(adapter)
	sess := newSession(t, withClient(client), withProfile(WithCheapModel(NewOpenAIProfile("gpt-5.2"), "cheap-fixture")), withDir(stateDir), withConfig(SessionConfig{
		StateDir: stateDir, AgentsDocPath: filepath.Join(stateDir, "absent-AGENTS.md"), PluginDirs: []string{pluginDir},
	}))
	if err := sess.Rename("summary-journey"); err != nil {
		t.Fatal(err)
	}
	collect := drainEvents(sess)
	sess.contextMgr.PreserveRecentTurns = 2
	var humanMarkers []string
	for i := range 12 {
		marker := fmt.Sprintf("human-content-%02d-71e9", i)
		humanMarkers = append(humanMarkers, marker)
		turn := schema.NewTurn(schema.TurnUserInput, llm.User(marker))
		sess.recordTurn(turn, turn)
	}
	if err := sess.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	failedHistory, err := json.Marshal(currentHistory(t, sess))
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range humanMarkers {
		if !bytes.Contains(failedHistory, []byte(marker)) {
			t.Errorf("failed compaction lost human input %s", marker)
		}
	}
	beforeRecovery := summaryFailureLogRecords(t, output.Bytes())
	if len(beforeRecovery) != 1 {
		t.Errorf("failure log count = %d, want 1", len(beforeRecovery))
	} else {
		assertSummaryFailureLogRecord(t, beforeRecovery[0], sess.ID())
	}
	hookInput, err := os.ReadFile(hookPath)
	if err != nil {
		t.Fatal(err)
	}
	var hook struct{ Message string }
	if err := json.Unmarshal(hookInput, &hook); err != nil {
		t.Fatal(err)
	}

	recovered.Store(true)
	if err := sess.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(currentHistory(t, sess), func(turn schema.Turn) bool {
		return turn.Kind == schema.TurnSummary && strings.Contains(turn.Message.Text(), "summary-restored-94a1")
	}) {
		t.Error("recovery did not install the summary")
	}
	if _, err := sess.ProcessInput(context.Background(), "continue-11de", nil); err != nil {
		t.Fatal(err)
	}
	sess.Close()
	captured := collect()
	var warnings []events.WarningData
	completed := false
	for _, ev := range captured {
		if warning, ok := ev.Data.(events.WarningData); ok && warning.Code == "summary_failure" {
			warnings = append(warnings, warning)
			if ev.SessionID != sess.ID() || warning.SummaryFailure == nil || hook.Message != warning.Message {
				t.Error("warning attribution, metadata or hook delivery lost")
			}
		}
		if ev.Kind == events.EventTurnEnded {
			completed = true
		}
	}
	if len(warnings) != 1 || !completed {
		t.Errorf("warnings = %d, next turn completed = %v", len(warnings), completed)
	}
	if got := len(summaryFailureLogRecords(t, output.Bytes())); got != len(beforeRecovery) {
		t.Errorf("recovery logged another failure: before %d, after %d", len(beforeRecovery), got)
	}
	transcript, err := os.ReadFile(sess.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range append(humanMarkers, "next-turn-32b1") {
		if !bytes.Contains(transcript, []byte(marker)) {
			t.Errorf("durable transcript lost %s", marker)
		}
	}
	encodedWarnings, err := json.Marshal(warnings)
	if err != nil {
		t.Fatal(err)
	}
	for _, surface := range [][]byte{output.Bytes(), hookInput, encodedWarnings, transcript} {
		for _, canary := range []string{"private-body-a8d9", "private-prompt-f6c2"} {
			if bytes.Contains(surface, []byte(canary)) {
				t.Error("provider content escaped to a retained or public surface")
			}
		}
	}
}

// The exhaustion end of the resample ladder keeps the session alive exactly as
// the single-call failure did: every route's rejected replies spend their
// budget, the history stands untouched, the next turn completes, and the
// model-recovery fold's identical repeat stays suppressed. Replacing the
// process logger keeps this test serial like the others in this file.
func TestSummaryFailureJourneyRejectedReplyExhaustionKeepsHistory(t *testing.T) {
	output := captureSummaryLog(t)

	stateDir := t.TempDir()
	var summaryCalls atomic.Int32
	adapter := &agenttest.ModelTrackingAdapter{Provider: "openai", Respond: func(req llm.Request) (llm.Response, error) {
		// Both summarize routes must reject: the cheap route by its model
		// name, the session route (the conversation's own model) by the
		// summarize request's single-message shape.
		if req.Model == "cheap-fixture" || len(req.Messages) == 1 {
			summaryCalls.Add(1)
			return llm.Response{Message: llm.Assistant("")}, nil
		}
		return agenttest.FinalResponse("next-turn-9d7f"), nil
	}}
	client := llm.NewClient()
	client.Register(adapter)
	sess := newSession(t, withClient(client), withProfile(WithCheapModel(NewOpenAIProfile("gpt-5.2"), "cheap-fixture")), withDir(stateDir), withConfig(SessionConfig{
		StateDir: stateDir, AgentsDocPath: filepath.Join(stateDir, "absent-AGENTS.md"),
	}))
	if err := sess.Rename("summary-exhaustion-journey"); err != nil {
		t.Fatal(err)
	}
	collect := drainEvents(sess)
	sess.contextMgr.PreserveRecentTurns = 2
	var humanMarkers []string
	for i := range 12 {
		marker := fmt.Sprintf("exhaustion-human-%02d-52c9", i)
		humanMarkers = append(humanMarkers, marker)
		turn := schema.NewTurn(schema.TurnUserInput, llm.User(marker))
		sess.recordTurn(turn, turn)
	}

	sess.forceCompactForModelRecovery(context.Background())
	sess.forceCompactForModelRecovery(context.Background())

	history, err := json.Marshal(currentHistory(t, sess))
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range humanMarkers {
		if !bytes.Contains(history, []byte(marker)) {
			t.Errorf("exhausted compaction lost human input %s", marker)
		}
	}
	if summaryCalls.Load() != 12 {
		t.Fatalf("summary attempts across both folds = %d, want 12 (three per route, two routes, two folds)", summaryCalls.Load())
	}
	if _, err := sess.ProcessInput(context.Background(), "continue-after-exhaustion-71b2", nil); err != nil {
		t.Fatal(err)
	}
	sess.Close()
	warnings := 0
	completed := false
	for _, ev := range collect() {
		if warning, ok := ev.Data.(events.WarningData); ok && warning.Code == "summary_failure" {
			warnings++
			if warning.SummaryFailure == nil || warning.SummaryFailure.Terminal.Attempts != 3 {
				t.Error("exhaustion warning lost its terminal attempt count")
			}
		}
		if ev.Kind == events.EventTurnEnded {
			completed = true
		}
	}
	if warnings != 1 || !completed {
		t.Errorf("warnings = %d, next turn completed = %v, want the first failure only and a completed turn", warnings, completed)
	}
	if got := len(summaryFailureLogRecords(t, output.Bytes())); got != 1 {
		t.Errorf("suppressed repeat logged another record: %d", got)
	}
}

func TestSummaryFailureChildWithUnreadEvents(t *testing.T) {
	for _, brokenSink := range []bool{false, true} {
		t.Run(fmt.Sprintf("broken_sink_%t", brokenSink), func(t *testing.T) {
			var output bytes.Buffer
			var sink io.Writer = &output
			if brokenSink {
				file, err := os.CreateTemp(t.TempDir(), "closed-log")
				if err != nil {
					t.Fatal(err)
				}
				if err := file.Close(); err != nil {
					t.Fatal(err)
				}
				if _, err := file.WriteString("probe"); !errors.Is(err, os.ErrClosed) {
					t.Fatalf("sink must reject writes: %v", err)
				}
				sink = file
			}
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(sink, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			var forwarded []events.SessionEvent
			var recovered atomic.Bool
			client := llm.NewClient()
			client.Register(&agenttest.ModelTrackingAdapter{Provider: "openai", Respond: func(llm.Request) (llm.Response, error) {
				if recovered.Load() {
					return llm.Response{Message: llm.Assistant("## Progress\nchild-summary-f3a7")}, nil
				}
				return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 429, "private-child-body-f6e1", nil, nil)
			}})
			stateDir := t.TempDir()
			sess := newSession(t, withClient(client), withProfile(WithCheapModel(NewOpenAIProfile("gpt-5.2"), "cheap-fixture")), withDir(stateDir), withConfig(SessionConfig{
				StateDir: stateDir, AgentsDocPath: filepath.Join(stateDir, "absent-AGENTS.md"),
				spawn: spawnConfig{parentSessionID: "root-fixture", descendantEvent: func(ev events.SessionEvent) { forwarded = append(forwarded, ev) }},
			}))
			if err := sess.Rename("child-evidence"); err != nil {
				t.Fatal(err)
			}
			sess.contextMgr.PreserveRecentTurns = 2
			for i := range 12 {
				turn := schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("child-human-%d-a8f3", i)))
				sess.recordTurn(turn, turn)
			}
			for len(sess.Events()) < cap(sess.Events()) {
				sess.stream.queue <- events.New(events.WarningData{Code: "filler"})
			}
			if err := sess.Compact(context.Background()); err != nil {
				t.Fatal(err)
			}
			failures := 0
			for _, ev := range forwarded {
				if warning, ok := ev.Data.(events.WarningData); ok && warning.Code == "summary_failure" {
					failures++
					if ev.SessionID != sess.ID() || ev.SessionID == "root-fixture" {
						t.Error("child callback lost its identity")
					}
				}
			}
			if failures != 1 {
				t.Errorf("forwarded failure count = %d", failures)
			}
			history, err := json.Marshal(currentHistory(t, sess))
			if err != nil {
				t.Fatal(err)
			}
			for i := range 12 {
				if !bytes.Contains(history, fmt.Appendf(nil, "child-human-%d-a8f3", i)) {
					t.Error("logging changed preservation")
				}
			}
			recovered.Store(true)
			if err := sess.Compact(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(currentHistory(t, sess), func(turn schema.Turn) bool {
				return turn.Kind == schema.TurnSummary && strings.Contains(turn.Message.Text(), "child-summary-f3a7")
			}) {
				t.Error("logging prevented later summary installation")
			}
			sess.Close()
			if !brokenSink {
				records := summaryFailureLogRecords(t, output.Bytes())
				if len(records) != 1 {
					t.Fatalf("child log records = %d", len(records))
				}
				assertSummaryFailureLogRecord(t, records[0], sess.ID())
			}
		})
	}
}

func TestSummaryFailurePublicationFilters(t *testing.T) {
	output := captureSummaryLog(t)
	sess := newSession(t)
	failure := &diagnostic.SummaryFailure{Terminal: diagnostic.SummaryAttempt{Kind: "unknown"}}
	for _, warning := range []events.WarningData{
		{Code: "another_warning", SummaryFailure: failure},
		{Code: "summary_failure"},
	} {
		sess.sendEvent(warning, nil)
	}
	if got := len(summaryFailureLogRecords(t, output.Bytes())); got != 0 {
		t.Errorf("unrelated or incomplete warnings logged: %d", got)
	}
	warning := events.WarningData{Code: "summary_failure", SummaryFailure: failure, Message: "private-copy-e4c2", Hint: "private-hint-2e7c"}
	sess.sendEvent(warning, nil)
	sess.Close()
	sess.sendEvent(warning, nil)
	if got := len(summaryFailureLogRecords(t, output.Bytes())); got != 1 {
		t.Errorf("open/closed publication records = %d, want 1", got)
	}
	for _, canary := range []string{"private-copy-e4c2", "private-hint-2e7c"} {
		if bytes.Contains(output.Bytes(), []byte(canary)) {
			t.Error("warning copy entered the safe metadata log")
		}
	}
}

func summaryFailureLogRecords(t *testing.T, output []byte) []map[string]json.RawMessage {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(output))
	var records []map[string]json.RawMessage
	for {
		var record map[string]json.RawMessage
		err := decoder.Decode(&record)
		if err == io.EOF {
			return records
		}
		if err != nil {
			t.Fatal(err)
		}
		var code string
		if err := json.Unmarshal(record["code"], &code); err == nil && code == "summary_failure" {
			records = append(records, record)
		}
	}
}

func assertSummaryFailureLogRecord(t *testing.T, record map[string]json.RawMessage, sessionID string) {
	t.Helper()
	var gotSession, payload string
	if err := json.Unmarshal(record["session_id"], &gotSession); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(record["summary_failure"], &payload); err != nil {
		t.Fatal(err)
	}
	var failure struct {
		Terminal struct {
			Route, Provider, Model, Kind string
			Status                       int
			Retryable                    *bool
		}
	}
	if err := json.Unmarshal([]byte(payload), &failure); err != nil {
		t.Fatal(err)
	}
	got := failure.Terminal
	if gotSession != sessionID || got.Route != "cheap" || got.Provider != "openai" || got.Model != "cheap-fixture" || got.Kind != "rate_limit" || got.Status != 429 || got.Retryable == nil || !*got.Retryable {
		t.Errorf("wrong diagnostic session %q, attempt %+v", gotSession, got)
	}
}

// Serial: captures the process logger while exercising real session publication.
func TestSummaryFailureWireFixtures(t *testing.T) {
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	var recovered atomic.Bool
	client := llm.NewClient()
	client.Register(&agenttest.ModelTrackingAdapter{Provider: "openai", Respond: func(req llm.Request) (llm.Response, error) {
		// Both summarize routes reject until the recovery leg: the cheap
		// route by its model name, the session route (the conversation's own
		// model) by the summarize request's single-message shape.
		if req.Model == "summary-model-8af1" || len(req.Messages) == 1 {
			if !recovered.Load() {
				return llm.Response{Message: llm.Assistant("")}, nil
			}
			return llm.Response{Message: llm.Assistant("## Progress\nrecovered-summary-731c")}, nil
		}
		return agenttest.FinalResponse("continued-41bc"), nil
	}})
	stateDir := t.TempDir()
	sess := newSession(t, withClient(client), withProfile(WithCheapModel(NewOpenAIProfile("gpt-5.2"), "summary-model-8af1")), withDir(stateDir), withConfig(SessionConfig{
		StateDir: stateDir, AgentsDocPath: filepath.Join(stateDir, "absent-AGENTS.md"),
	}))
	if err := sess.Rename("summary-wire-fixture"); err != nil {
		t.Fatal(err)
	}
	collect := drainEvents(sess)
	sess.contextMgr.PreserveRecentTurns = 2
	for i := range 12 {
		turn := schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("private-human-%d-28ef", i)))
		sess.recordTurn(turn, turn)
	}
	if err := sess.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	recovered.Store(true)
	if err := sess.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(currentHistory(t, sess), func(turn schema.Turn) bool {
		return turn.Kind == schema.TurnSummary && strings.Contains(turn.Message.Text(), "recovered-summary-731c")
	}) {
		t.Fatal("successful compaction did not install its summary")
	}
	if _, err := sess.ProcessInput(context.Background(), "continue-94ae", nil); err != nil {
		t.Fatal(err)
	}
	sess.Close()

	var fixture struct {
		Warning  events.WarningData `json:"warning"`
		Item     appwire.ThreadItem `json:"item"`
		Recovery appwire.ThreadItem `json:"recovery"`
	}
	overlay := appoverlay.New(appoverlay.NewBudget(appoverlay.DefaultBudgetBytes))
	defer overlay.Close()
	overlay.Event(events.New(events.ExecutionStartedData{TurnID: "turn_1"}))
	warnings, completed := 0, false
	for _, ev := range collect() {
		switch data := ev.Data.(type) {
		case events.WarningData:
			if data.Code != "summary_failure" {
				continue
			}
			warnings++
			fixture.Warning = data
			changes := overlay.Event(ev)
			if len(changes) != 1 {
				t.Fatalf("warning projection changes = %d", len(changes))
			}
			fixture.Item = changes[0].Params.(appwire.OverlayUpsertedParams).Item.Item
		case events.ContextCompactionData:
			if data.Layer == "summarize" {
				var ok bool
				fixture.Recovery, ok = apptranscript.SystemMessage(apptranscript.ContextCompactionAnnouncement(data), "recovery_1", "turn_1")
				if !ok {
					t.Fatal("recovery notice missing")
				}
			}
		case events.TurnEndedData:
			completed = true
		}
	}
	if warnings != 1 || !completed || fixture.Recovery.ID == "" {
		t.Fatalf("warnings %d, continued %v, recovery %q", warnings, completed, fixture.Recovery.ID)
	}
	encoded, err := json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	for _, canary := range []string{"private-human-", "recovered-summary-731c"} {
		if bytes.Contains(encoded, []byte(canary)) {
			t.Fatal("private content entered the shared fixture")
		}
	}
	if records := summaryFailureLogRecords(t, log.Bytes()); len(records) != 1 {
		t.Fatalf("diagnostic lifecycle records = %d", len(records))
	}
	checkWireFixture(t, "testdata/summaryfailurewire/events.json", fixture, "summary failure shared-client, browser, native and terminal tests")
}
