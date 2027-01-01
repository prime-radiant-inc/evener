package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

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

func TestPromptCacheAfterRenderPolicy(t *testing.T) {
	t.Parallel()
	const prior, rendered = "PRIOR_PROMPT_SENTINEL", "RENDERED_PROMPT_SENTINEL"
	for _, tc := range []struct {
		name       string
		cached     string
		rendered   string
		failed     bool
		wantCached string
		wantFrozen bool
	}{
		{name: "success replaces a prior prompt and freezes", cached: prior, rendered: rendered, wantCached: rendered, wantFrozen: true},
		{name: "success installs into an empty cache", rendered: rendered, wantCached: rendered, wantFrozen: true},
		{name: "failure keeps a prior prompt unfrozen", cached: prior, rendered: rendered, failed: true, wantCached: prior, wantFrozen: false},
		{name: "failure installs diagnostic prose only into an empty cache", rendered: rendered, failed: true, wantCached: rendered, wantFrozen: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cached, frozen := promptCacheAfterRender(tc.cached, tc.rendered, tc.failed)
			if cached != tc.wantCached || frozen != tc.wantFrozen {
				t.Fatalf("promptCacheAfterRender(%q, %q, %v) = (%q, %v), want (%q, %v)",
					tc.cached, tc.rendered, tc.failed, cached, frozen, tc.wantCached, tc.wantFrozen)
			}
		})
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
