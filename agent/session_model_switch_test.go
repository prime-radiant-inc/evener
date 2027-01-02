package agent

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// Tests for Task 5: the persisted model-switch marker turn (N5) and the
// pre-refresh knowledge-cutoff recompute (G15).
//
// (a) a successful switch appends a TurnModelSwitch turn reading
//     "Switched model: <old> → <new>";
// (c) replay.Expand excludes the marker turn from model requests;
// (d) the marker carries a warning line when estimated context usage
//     exceeds the new profile's compaction threshold, and another when the
//     switch dropped now-invalid cfg.ModelFallbacks entries;
// (e) the cached system prompt reflects the new model's knowledge cutoff
//     after a switch.
//
// (b), the live-projector systemMessage echo, is covered in
// internal/appprojector/appwire_projection_test.go
// (TestProject_ModelChanged); ProjectTurn's TurnModelSwitch case is covered
// in internal/apptranscript/apptranscript_test.go.

// tinyWindowResolver maps "tiny/<model>" to an openai profile whose context
// window is overridden down to a handful of tokens, so even the base system
// prompt alone pushes estimated pressure over the compaction threshold —
// deterministic, no need to seed a huge synthetic history.
func tinyWindowResolver(ref string) (*provider.Profile, error) {
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) != 2 {
		return nil, nil
	}
	switch parts[0] {
	case "openai":
		return NewOpenAIProfile(parts[1]), nil
	case "tiny":
		return withContextWindow(NewOpenAIProfile(parts[1]), 100), nil
	}
	return nil, nil
}

// assumedWindowResolver maps "openai/<model>" to the catalog profile and
// "gw/<model>" to an openai-compatible custom gateway whose model row declares
// no context window — the unknown-window target a switch now budgets against
// contextmgr.AssumedContextWindow (issue #4598).
func assumedWindowResolver(ref string) (*provider.Profile, error) {
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) != 2 {
		return nil, nil
	}
	switch parts[0] {
	case "openai":
		return NewOpenAIProfile(parts[1]), nil
	case "gw":
		return newOpenAICompatProfile("gw", parts[1], 0), nil
	}
	return nil, nil
}

// declaredWindowResolver maps "openai/<model>" to the catalog profile and
// "win/<model>" to a profile whose context window is declared at 4096 — a known
// window small enough that the base system prompt alone crosses its 0.80
// compaction threshold, with a window figure (4096) the rendered percentage
// cannot collide with.
func declaredWindowResolver(ref string) (*provider.Profile, error) {
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) != 2 {
		return nil, nil
	}
	switch parts[0] {
	case "openai":
		return NewOpenAIProfile(parts[1]), nil
	case "win":
		return withContextWindow(NewOpenAIProfile(parts[1]), 4096), nil
	}
	return nil, nil
}

// lastMarkerTurn returns the most recently appended TurnModelSwitch turn, or
// fails the test if none exists.
func lastMarkerTurn(t *testing.T, sess *Session) schema.Turn {
	t.Helper()
	sess.mu.Lock()
	defer sess.mu.Unlock()
	for _, h := range slices.Backward(sess.history) {
		if h.Kind == schema.TurnModelSwitch {
			return h
		}
	}
	t.Fatal("no TurnModelSwitch turn in history")
	return schema.Turn{}
}

// newPickSession builds a persisted session on openai/gpt-5.4 that can also
// reach anthropic, whose surface differs, and glm, whose Chat protocol cannot
// carry a document the model said.
func newPickSession(t *testing.T, steps ...func(llm.Request) llm.Response) (*Session, string) {
	t.Helper()
	dir := t.TempDir()
	s := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(newFakeAdapter("openai", steps...)),
		withAdapter(&fakeAdapter{name: "anthropic"}),
		withAdapter(&fakeAdapter{name: "glm"}),
		withDir(dir),
		withConfig(SessionConfig{
			StateDir:         dir,
			MaxSubagentDepth: 1,
			ResolveProfile:   testResolver,
			ModelFallbacks:   []string{"openai/gpt-4.1-mini"},
			testOnly:         testConfig{minimalSystemPrompt: true, noSyncJobStore: true},
		}))
	return s, dir
}

func savedModel(t *testing.T, s *Session, dir string) (string, schema.SessionMeta) {
	t.Helper()
	meta, err := schema.LoadSessionMeta(dir, s.ID())
	if err != nil {
		t.Errorf("LoadSessionMeta: %v", err)
	}
	return meta.ProfileID + "/" + meta.Model, meta
}

func pickModel(t *testing.T, s *Session, provider, model string) {
	t.Helper()
	if err := s.SetModel(provider, model); err != nil {
		t.Errorf("SetModel(%s/%s): %v", provider, model, err)
	}
}

// TestSetModel_AppendsMarkerTurnOnSuccess verifies (a): a successful switch
// appends a TurnModelSwitch turn reading "Switched model: <old> → <new>",
// with no warning lines when nothing warrants one.
func TestSetModel_AppendsMarkerTurnOnSuccess(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(&fakeAdapter{name: "openai"}),
		withAdapter(&fakeAdapter{name: "anthropic"}),
		withConfig(SessionConfig{
			ResolveProfile: testResolver,
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)

	if err := sess.SetModel("", "anthropic/claude-opus-4-6"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	marker := lastMarkerTurn(t, sess)
	want := "Switched model: openai/gpt-5.4 → anthropic/claude-opus-4-6"
	if got := marker.Message.Text(); got != want {
		t.Fatalf("marker text = %q, want %q", got, want)
	}
}

// TestSetModel_PersistsModelSwitchIdentity exercises the durable semantic record,
// including two transitions whose intermediate model is absent from meta.json.
func TestSetModel_PersistsModelSwitchIdentity(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(&fakeAdapter{name: "openai"}),
		withAdapter(&fakeAdapter{name: "anthropic"}),
		withConfig(SessionConfig{StateDir: t.TempDir(), ResolveProfile: testResolver, testOnly: testConfig{skipGitSnapshot: true}}),
	)
	for _, model := range []string{"openai/gpt-5.2", "anthropic/claude-opus-4-6"} {
		if err := sess.SetModel("", model); err != nil {
			t.Fatal(err)
		}
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), sess.TranscriptPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	var got []schema.ModelSwitchInfo
	for _, entry := range data.Entries {
		if entry.Turn.Kind != schema.TurnModelSwitch {
			continue
		}
		if entry.Turn.ModelSwitch == nil {
			t.Fatal("persisted model switch has no structured identity")
		}
		if entry.Turn.ModelSwitch.ContextWindow <= 0 || entry.Turn.ModelSwitch.ContextWindowSource == "" {
			t.Fatalf("persisted model switch records no budgeting window: %+v", *entry.Turn.ModelSwitch)
		}
		identity := *entry.Turn.ModelSwitch
		identity.ContextWindow, identity.ContextWindowSource = 0, ""
		got = append(got, identity)
	}
	want := []schema.ModelSwitchInfo{
		{OldProvider: "openai", OldModel: "gpt-5.4", NewProvider: "openai", NewModel: "gpt-5.2"},
		{OldProvider: "openai", OldModel: "gpt-5.2", NewProvider: "anthropic", NewModel: "claude-opus-4-6"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("persisted transitions = %+v, want %+v", got, want)
	}
	if marker := lastMarkerTurn(t, sess); marker.ModelSwitch == nil || marker.ModelSwitch.OldModel != want[1].OldModel || marker.ModelSwitch.NewModel != want[1].NewModel {
		t.Fatalf("live history transition = %+v, want %+v", marker.ModelSwitch, want[1])
	}
}

// TestSetModel_FailedSwitchAppendsNoMarker verifies a rejected switch never
// appends a marker turn.
func TestSetModel_FailedSwitchAppendsNoMarker(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(&fakeAdapter{name: "openai"}),
		withConfig(SessionConfig{
			ResolveProfile: unknownInstanceResolver,
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)

	if err := sess.SetModel("", "bogus/some-model"); err == nil {
		t.Fatal("SetModel with unknown instance = nil error, want non-nil")
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnModelSwitch {
			t.Fatalf("marker turn appended after a rejected switch: %+v", turn)
		}
	}
}

// TestExpandHistory_ExcludesModelSwitchMarker verifies (c): the marker turn
// is presentational only and never reaches replay.Expand's output.
func TestExpandHistory_ExcludesModelSwitchMarker(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
		schema.NewTurn(schema.TurnModelSwitch, llm.System("Switched model: openai/gpt-5.4 → anthropic/claude-opus-4-6")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("hi")),
	}
	out := replay.Expand(turns, replay.Scope{})
	if len(out) != 2 {
		t.Fatalf("replay.Expand returned %d messages, want 2 (marker excluded): %+v", len(out), out)
	}
	for _, m := range out {
		if strings.Contains(m.Text(), "Switched model:") {
			t.Fatalf("replay.Expand leaked the marker text into a model message: %+v", m)
		}
	}
}

// TestSetModel_MarkerWarnsOnContextWindowShrink verifies (d): when estimated
// context usage exceeds the new profile's compaction threshold, the marker
// carries a warning line.
func TestSetModel_MarkerWarnsOnContextWindowShrink(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(&fakeAdapter{name: "openai"}),
		withAdapter(&fakeAdapter{name: "tiny"}), // non-enumerable: fails open
		withConfig(SessionConfig{
			ResolveProfile: tinyWindowResolver,
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)

	if err := sess.SetModel("", "tiny/whatever"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	marker := lastMarkerTurn(t, sess)
	text := marker.Message.Text()
	if !strings.HasPrefix(text, "Switched model: openai/gpt-5.4 → openai/whatever") {
		t.Fatalf("marker text = %q, want it to start with the switch line", text)
	}
	if !strings.Contains(text, "compaction threshold") {
		t.Fatalf("marker text = %q, want a context-window-shrink warning line", text)
	}
}

// TestSetModel_MarkerIdentifiesAssumedWindow pins the fast-follow for #4598's
// reviewed LOW: an unknown window budgets against the assumed 128K, so a switch
// above roughly 102K tokens composes the context-warning line against an
// assumption. Left undisclosed, the percentage reads as a fact about the new
// model's real window; the marker must name the assumed window it was
// calculated against.
func TestSetModel_MarkerIdentifiesAssumedWindow(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(&fakeAdapter{name: "openai"}),
		withAdapter(&fakeAdapter{name: "gw"}),
		withConfig(SessionConfig{
			ResolveProfile: assumedWindowResolver,
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)
	target, err := assumedWindowResolver("gw/deepseek-4.1-flash")
	if err != nil || target == nil {
		t.Fatalf("resolve fixture target: %v", err)
	}
	if target.ContextWindowSize() != 0 {
		t.Fatalf("fixture target window = %d, want 0 (unknown)", target.ContextWindowSize())
	}
	// ~150K tokens by the char/4 estimate ("token " counts ~1.5): past the
	// assumed 128K window's 0.80 checkpoint threshold, so the switch warns.
	sess.history = []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("token ", 100_000)))}

	if err := sess.SetModel("", "gw/deepseek-4.1-flash"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	marker := lastMarkerTurn(t, sess).Message.Text()
	// A warning line fired, so the marker is more than the bare switch line.
	if strings.Count(marker, "\n") < 1 {
		t.Fatalf("marker = %q, want a context warning line", marker)
	}
	if !strings.Contains(marker, strconv.Itoa(contextmgr.AssumedContextWindow)) {
		t.Fatalf("marker = %q, want the warning to identify the assumed %d-token window its percentage is against", marker, contextmgr.AssumedContextWindow)
	}
}

// TestSetModel_KnownWindowMarkerStaysUnassumed replaces the known-window
// full-copy golden (review of #4633): the old test compared the whole marker
// against hardcoded prose, so a wording edit broke it with no behavior change.
// A switch to a model with a declared window now drives the same marker path
// behaviorally, and each claim is a structured fact around the marker, not its
// prose:
//   - the switch turn's structured identity names both models;
//   - the context metrics the marker budgeted against report the declared
//     4096-token window and Assumed == false, so the disclosure stays off;
//   - estimated usage crossed the 0.80 checkpoint threshold, so the marker
//     carries the warning line with the percentage derived from that estimate;
//   - the marker does not print the assumed token figure the unknown-window
//     branch adds — the one clause that must stay absent for a known window.
//
// The last claim is an absence, so it is mutation-checked: forcing the assumed
// branch in SetModel makes this test fail. The figure is the window the metrics
// report, not hardcoded copy, so a reworded warning still passes.
func TestSetModel_KnownWindowMarkerStaysUnassumed(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(&fakeAdapter{name: "openai"}),
		withAdapter(&fakeAdapter{name: "win"}),
		withConfig(SessionConfig{
			ResolveProfile:          declaredWindowResolver,
			AgentsDocPath:           filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			UserInstructionOverride: strings.Repeat("x", 4000),
			testOnly:                testConfig{skipGitSnapshot: true},
		}),
	)

	// The turn before the switch must survive it: the marker is appended, not a
	// replacement for history. Pad the prior turn so estimated tokens exceed
	// win/gpt-5.5's 4096-token compaction threshold and exercise the warning branch.
	priorText := "before the switch\n" + strings.Repeat("prior turn context ", 600)
	prior := schema.NewTurn(schema.TurnUserInput, llm.User(priorText))
	sess.history = []schema.Turn{prior}

	if err := sess.SetModel("", "win/gpt-5.5"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	marker := lastMarkerTurn(t, sess)
	// The turn's machine identity, not its rendered line, names the models.
	wantIdentity := schema.ModelSwitchInfo{
		OldProvider: "openai", OldModel: "gpt-5.4",
		NewProvider: "openai", NewModel: "gpt-5.5",
	}
	if marker.ModelSwitch == nil {
		t.Fatal("marker carries no structured identity")
	}
	// The switch also records the declared window it budgets against.
	if marker.ModelSwitch.ContextWindow != 4096 {
		t.Fatalf("marker window = %d, want the declared 4096", marker.ModelSwitch.ContextWindow)
	}
	identity := *marker.ModelSwitch
	identity.ContextWindow, identity.ContextWindowSource = 0, ""
	if identity != wantIdentity {
		t.Fatalf("marker identity = %v, want %+v", marker.ModelSwitch, wantIdentity)
	}
	sess.mu.Lock()
	history := append([]schema.Turn(nil), sess.history...)
	sess.mu.Unlock()
	if len(history) != 2 {
		t.Fatalf("history after switch = %d turns, want 2 (the prior turn plus the marker): %+v", len(history), history)
	}
	if history[0].Kind != schema.TurnUserInput || history[0].Message.Text() != priorText {
		t.Fatalf("switch did not preserve the pre-switch turn: %+v", history[0])
	}

	// The window the marker budgeted against is the declared one, reported as
	// NOT assumed — measured with the same history and prompt the marker saw
	// (the marker turn itself is recorded after that estimate).
	metrics := sess.contextMgr.EstimateUsage([]schema.Turn{prior}, len(sess.cachedSystemPrompt))
	if metrics.Assumed {
		t.Fatalf("context metrics = %+v, want a declared window, not the unknown-window assumption", metrics)
	}
	if metrics.Window != 4096 {
		t.Fatalf("context metrics window = %d, want the declared 4096", metrics.Window)
	}
	// Estimated usage crossed the threshold, so a warning line fired, with the
	// percentage the estimate produces.
	pressure := float64(metrics.Used) / float64(metrics.Window)
	if pressure < sess.contextMgr.CheckpointThreshold {
		t.Fatalf("estimated pressure %.3f < threshold %.2f; no warning would fire", pressure, sess.contextMgr.CheckpointThreshold)
	}
	text := marker.Message.Text()
	if strings.Count(text, "\n") < 1 {
		t.Fatalf("marker = %q, want a warning line beyond the bare switch line", text)
	}
	if wantPct := strconv.Itoa(int(pressure*100 + 0.5)); !strings.Contains(text, wantPct) {
		t.Fatalf("marker = %q, want the ~%s%% warning percentage the estimate produces", text, wantPct)
	}
	// A known window must not disclose an assumed token figure — the clause the
	// forced-assumed mutation adds. The figure is the window the metrics report,
	// so no prose is pinned.
	if assumedFigure := strconv.Itoa(metrics.Window); strings.Contains(text, assumedFigure) {
		t.Fatalf("marker = %q, want no assumed-window disclosure for a known window (found window figure %s)", text, assumedFigure)
	}
}

// TestSetModel_MarkerWarnsOnDroppedFallbacks verifies (d): a cross-tag switch
// that drops now-invalid cfg.ModelFallbacks entries names them in a warning
// line, consuming Task 2's DroppedModelFallbacksFromLastSwitch.
func TestSetModel_MarkerWarnsOnDroppedFallbacks(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(&fakeAdapter{name: "openai"}),
		withAdapter(&fakeAdapter{name: "anthropic"}),
		withConfig(SessionConfig{
			ResolveProfile: testResolver,
			ModelFallbacks: []string{"openai/gpt-4.1-mini"},
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)

	if err := sess.SetModel("", "anthropic/claude-opus-4-6"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	dropped := sess.DroppedModelFallbacksFromLastSwitch()
	if len(dropped) != 1 || dropped[0] != "openai/gpt-4.1-mini" {
		t.Fatalf("DroppedModelFallbacksFromLastSwitch() = %v, want [openai/gpt-4.1-mini]", dropped)
	}

	marker := lastMarkerTurn(t, sess)
	text := marker.Message.Text()
	if !strings.Contains(text, "openai/gpt-4.1-mini") {
		t.Fatalf("marker text = %q, want it to name the dropped fallback", text)
	}
}

// TestSetModel_RecomputesKnowledgeCutoffBeforePromptRefresh verifies (e) and
// G15 under the immutable launch prompt: envInfo carries the NEW cutoff.
func TestSetModel_RecomputesKnowledgeCutoffBeforePromptRefresh(t *testing.T) {
	t.Parallel()
	launch := NewOpenAIProfile("gpt-5.4")
	switched := newAnthropicProfile("claude-opus-4-6")
	launchCutoff, switchedCutoff := launch.KnowledgeCutoff(), switched.KnowledgeCutoff()
	if launchCutoff == "" || switchedCutoff == "" || launchCutoff == switchedCutoff {
		t.Fatalf("fixture models must carry two different cutoffs: %q and %q", launchCutoff, switchedCutoff)
	}
	sess := newSession(t,
		withProfile(launch),
		withAdapter(&fakeAdapter{name: "openai"}),
		withAdapter(&fakeAdapter{name: "anthropic"}),
		withConfig(SessionConfig{
			ResolveProfile: testResolver,
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)

	if got := sess.envInfo.KnowledgeCutoff; got != launchCutoff {
		t.Fatalf("launch KnowledgeCutoff = %q, want %q", got, launchCutoff)
	}
	launchPrompt := sess.cachedSystemPrompt
	if !strings.Contains(launchPrompt, launchCutoff) {
		t.Fatalf("launch cachedSystemPrompt does not mention %s:\n%s", launchCutoff, launchPrompt)
	}

	if err := sess.SetModel("", "anthropic/claude-opus-4-6"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	if got := sess.envInfo.KnowledgeCutoff; got != switchedCutoff {
		t.Fatalf("post-switch KnowledgeCutoff = %q, want %q", got, switchedCutoff)
	}
	if sess.cachedSystemPrompt != launchPrompt {
		t.Fatalf("a switch rewrote the launch system prompt:\n%s", sess.cachedSystemPrompt)
	} else if err := sess.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	} else if b := lastTurnOfKind(t, sess, schema.TurnEnvironment).Message.Text(); !strings.Contains(b, "model: "+switched.Model()) || !strings.Contains(b, "knowledge cutoff: "+switchedCutoff) {
		t.Fatalf("the environment diff does not report the new model and cutoff:\n%s", b)
	}
}

// A pick the boundary rejects leaves the saved metadata on the model the
// session runs, with that model's fallbacks. A pick the history already rules
// out is never saved.
func TestPickRejectedByHistoryDoesNotStaySaved(t *testing.T) {
	doc := documentTurn()
	doc.Message.Role = llm.RoleAssistant
	for name, before := range map[string]bool{"content before the pick": true, "content after the pick": false} {
		t.Run(name, func(t *testing.T) {
			var s *Session
			var dir string
			s, dir = newPickSession(t, func(llm.Request) llm.Response {
				want := "glm/glm-test"
				if before {
					s.appendTurn(schema.TurnAssistant, doc.Message)
					want = "openai/gpt-5.4"
				}
				pickModel(t, s, "glm", "glm-test")
				if saved, _ := savedModel(t, s, dir); saved != want {
					t.Errorf("saved model during the turn = %q, want %q", saved, want)
				}
				if !before {
					s.appendTurn(schema.TurnAssistant, doc.Message)
				}
				return agenttest.CommunicateResponse(true, "done")
			})
			if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			saved, meta := savedModel(t, s, dir)
			if saved != "openai/gpt-5.4" || !slices.Equal(meta.Config.ModelFallbacks, []string{"openai/gpt-4.1-mini"}) {
				t.Fatalf("saved %q with fallbacks %v after the rejected pick", saved, meta.Config.ModelFallbacks)
			}
		})
	}
}

// A session that closes during the turn never reaches the boundary, so no save
// of the close may put the replaced model back.
func TestCloseDuringTheTurnKeepsTheAcceptedPick(t *testing.T) {
	var s *Session
	var dir string
	s, dir = newPickSession(t, func(llm.Request) llm.Response {
		pickModel(t, s, "anthropic", "claude-opus-4-6")
		s.Close()
		return agenttest.CommunicateResponse(true, "done")
	})
	_, _ = s.ProcessInput(context.Background(), "go", nil)
	s.maybeAutoSave()
	if saved, _ := savedModel(t, s, dir); saved != "anthropic/claude-opus-4-6" {
		t.Fatalf("saved model after the close = %q", saved)
	}
}

func TestS2Cov_MutatorsAfterClose(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{MaxSubagentDepth: 1})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	model, effort := sess.currentProfile().Model(), sess.ReasoningEffort()
	sess.Close()

	// A closed session ignores both mutators.
	if err := sess.SetModel("", "gpt-5.1"); err != nil {
		t.Fatalf("SetModel after close: %v", err)
	}
	if err := sess.SetReasoningEffort("high"); err != nil {
		t.Fatalf("SetReasoningEffort after close: %v", err)
	}
	if gotModel, gotEffort := sess.currentProfile().Model(), sess.ReasoningEffort(); gotModel != model || gotEffort != effort {
		t.Fatalf("closed session changed to %s/%q, want %s/%q", gotModel, gotEffort, model, effort)
	}

	if sess.State() != SessionClosed {
		t.Fatalf("State = %v, want SessionClosed", sess.State())
	}
}

// gatedListingAdapter wraps fakeAdapter with per-call scripted live-listing
// behavior, so a test can block or fail each enumeration in turn while the
// recorded model requests show what each round actually ran on.
type gatedListingAdapter struct {
	fakeAdapter

	modelsMu  sync.Mutex
	models    []func() ([]registry.Model, error)
	modelsIdx int
}

func (a *gatedListingAdapter) LiveModels(context.Context) ([]registry.Model, error) {
	a.modelsMu.Lock()
	if a.modelsIdx >= len(a.models) {
		a.modelsMu.Unlock()
		return nil, errors.New("gated adapter: no scripted listing")
	}
	// The scripted call runs outside the mutex: a test parks one listing to
	// let another pick enumerate concurrently.
	fn := a.models[a.modelsIdx]
	a.modelsIdx++
	a.modelsMu.Unlock()
	return fn()
}

// The queue's application point is the input loop, not the processing
// boundary: a pick that lands after a turn's boundary but before the next
// turn starts must still apply to that next turn, and a queued switch must
// not apply until the turn it interrupts has finished settling its own
// deferred work (attention finalizers included).
func runQueuedPick(t *testing.T, s *Session, mutationID, instance, model string) {
	t.Helper()
	serveSessionWithMutationStore(t, s)
	queueOneMutation(t, s, mutationID, "the message queued behind the first turn")

	var picked atomic.Bool
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.afterCommunicateBoundary = func(sess *Session) {
			if picked.Swap(true) {
				return
			}
			if err := sess.SetModel(instance, model); err != nil {
				t.Errorf("SetModel mid-input: %v", err)
			}
		}
	})

	if _, err := s.ProcessInput(context.Background(), "the first message", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !picked.Load() {
		t.Fatal("the mid-input pick never ran")
	}
}

// TestModelPickBetweenTurnsAppliesToTheNextTurn pins the window between a
// turn's committed boundary and the next drained turn: the boundary has
// already applied whatever was queued when it fired, so a pick landing after
// it (here, from the boundary hook the serve loop's post-communicate window
// sits in) queues again and must apply to the very next turn, not the one
// after it.
func TestModelPickBetweenTurnsAppliesToTheNextTurn(t *testing.T) {
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "first turn done") }, func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "queued turn done") })
	dir := t.TempDir()
	s := newSession(t, withAdapter(adapter), withDir(dir), withConfig(SessionConfig{
		StateDir:         dir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	runQueuedPick(t, s, "cm-pick-between-turns", "", "gpt-5.4")

	requests := adapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("model requests = %d, want the first turn and the drained queued message (2)", len(requests))
	}
	if requests[1].Model != "gpt-5.4" {
		t.Fatalf("the queued message ran on model %q; a pick made between turns must apply to the next turn (%q)", requests[1].Model, "gpt-5.4")
	}
}

// TestModelPickOnExplicitProviderQueuesToTheTurnBoundary pins the queued path:
// a pick made while an input is in flight is stored with the instance it
// named, and the boundary applies both halves, so the turn queued behind the
// pick runs on the direct instance rather than the current one's namespaced id.
func TestModelPickOnExplicitProviderQueuesToTheTurnBoundary(t *testing.T) {
	openRouter := newFakeAdapter("openrouter", func(llm.Request) llm.Response {
		return agenttest.CommunicateResponse(true, "first turn done")
	})
	anthropic := newFakeAdapter("anthropic", func(llm.Request) llm.Response {
		return agenttest.CommunicateResponse(true, "queued turn done")
	})
	dir := t.TempDir()
	s := newSession(t,
		withAdapter(openRouter),
		withAdapter(anthropic),
		withDir(dir),
		withProfile(newOpenAICompatProfile("openrouter", "anthropic/claude-opus-5", 0)),
		withConfig(SessionConfig{
			StateDir:         dir,
			MaxSubagentDepth: 1,
			ResolveProfile:   testResolverFull,
			testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}),
	)
	runQueuedPick(t, s, "cm-explicit-provider-boundary", "anthropic", "claude-opus-5")

	first := openRouter.Requests()
	if len(first) != 1 || first[0].Provider != "openrouter" || first[0].Model != "anthropic/claude-opus-5" {
		t.Fatalf("the interrupted turn ran %d request(s) %v, want one on openrouter/anthropic/claude-opus-5", len(first), requestTargets(first))
	}
	queued := anthropic.Requests()
	if len(queued) != 1 || queued[0].Provider != "anthropic" || queued[0].Model != "claude-opus-5" {
		t.Fatalf("the turn queued behind the pick ran %d request(s) %v, want one on anthropic/claude-opus-5", len(queued), requestTargets(queued))
	}
	if got := s.currentProfile(); got.ID() != "anthropic" || got.Model() != "claude-opus-5" {
		t.Fatalf("profile after the boundary = %s/%s, want anthropic/claude-opus-5", got.ID(), got.Model())
	}
}

// requestTargets renders the provider/model of each request for failure
// messages.
func requestTargets(reqs []llm.Request) []string {
	out := make([]string, len(reqs))
	for i, req := range reqs {
		out[i] = req.Provider + "/" + req.Model
	}
	return out
}

// pickFailingStreamAdapter queues a model pick at the first stream attempt,
// then fails the stream permanently the way a dead credential does.
type pickFailingStreamAdapter struct {
	pick func()
}

func (a *pickFailingStreamAdapter) Name() string { return "openai" }

func (a *pickFailingStreamAdapter) Complete(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{}, llm.ErrStreamUnsupported
}

func (a *pickFailingStreamAdapter) Stream(_ context.Context, _ llm.Request) (llm.Stream, error) {
	if pick := a.pick; pick != nil {
		a.pick = nil
		pick()
	}
	return nil, llm.ErrorFromHTTPStatus("openai", 401, "unauthorized", nil, nil)
}

func (a *pickFailingStreamAdapter) LiveModels(context.Context) ([]registry.Model, error) {
	return nil, errors.New("no listing in this test")
}

// TestQueuedModelSwitchAppliesAfterTheFailedTurnSettlesAttention pins the
// failure ordering: a switch queued during a turn that then fails
// permanently must apply AFTER that turn's deferred attention settlement. A
// committed switch re-arms attention a permanent failure deferred
// (resumeRootAttentionAfterModelSwitch); applied before the settlement
// instead, the finalizer's pause lands last and the session sits paused
// despite the fresh, healthy model.
func TestQueuedModelSwitchAppliesAfterTheFailedTurnSettlesAttention(t *testing.T) {
	dir := t.TempDir()
	adapter := &pickFailingStreamAdapter{}
	c := llm.NewClient()
	c.Register(adapter)
	policy := llm.RetryPolicy{MaxRetries: 0}
	s := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &policy,
	}))
	adapter.pick = func() {
		if err := s.SetModel("", "gpt-5.4"); err != nil {
			t.Errorf("mid-turn SetModel: %v", err)
		}
	}
	serveSession(t, s)

	armOneRootAttention(t, s, "dlg_pick401", "delegate:dlg_pick401/delivery/1")
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the 401 notification turn unexpectedly succeeded")
	}

	wake, retryActive, pending := attentionRailState(s)
	if !wake || retryActive || pending != 1 {
		t.Fatalf("after the queued switch to a healthy model: wake=%t retry=%t pending=%d, want the deferred attention re-armed and the permanent failure's paced retry left off (true, false, 1)", wake, retryActive, pending)
	}
}

// TestAtRestPickDoesNotSwapUnderATurnThatStartedWhileItValidated pins the
// queue fallback's commit window: the input that owned a mid-turn pick can
// end while the pick's preflight is still fetching, and the fallback then
// validates at rest. A turn that starts during that validation must not have
// the switch swapped under it - the pick queues for that turn's boundary
// instead, and the running turn keeps the model it was admitted with.
func TestAtRestPickDoesNotSwapUnderATurnThatStartedWhileItValidated(t *testing.T) {
	dir := t.TempDir()
	adapter := &gatedListingAdapter{name: "openai"}
	releasePickPreflight := make(chan struct{})
	releaseRefetch := make(chan struct{})
	refetchCalled := make(chan struct{}, 1)
	afterTool := make(chan struct{}, 1)
	resumeAfterTool := make(chan struct{})
	s := newSession(t, withAdapter(adapter), withDir(dir), withConfig(SessionConfig{
		StateDir:         dir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	// Armed after construction: NewSession's own startup resolve enumerates
	// the instance once, and that call must fail open on the unscripted
	// adapter rather than consume the pick's scripted gates.
	pickListingCalled := make(chan struct{}, 1)
	adapter.models = []func() ([]registry.Model, error){
		func() ([]registry.Model, error) {
			pickListingCalled <- struct{}{}
			<-releasePickPreflight
			return nil, errors.New("pick-time listing unavailable")
		},
		func() ([]registry.Model, error) {
			refetchCalled <- struct{}{}
			<-releaseRefetch
			return nil, errors.New("fallback listing unavailable")
		},
	}
	pickDone := make(chan error, 1)
	adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			go func() { pickDone <- s.SetModel("", "gpt-5.4") }()
			// Do not end the first turn until the pick has reached its
			// preflight listing: the pick is then guaranteed to have taken
			// the queue path while this turn was still running, not the
			// at-rest path if its goroutine happened to start late.
			<-pickListingCalled
			return agenttest.CommunicateResponse(true, "first turn done")
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "t2_tasks", Name: "task_list", Arguments: []byte(`{}`), Type: "function"})
		},
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "second turn done") },
	})
	if _, err := s.ProcessInput(context.Background(), "first message", nil); err != nil {
		t.Fatalf("first ProcessInput: %v", err)
	}
	// The first input is over. Let the pick's blocked preflight fail open; the
	// fallback re-fetches on listing #2 and blocks there.
	close(releasePickPreflight)
	<-refetchCalled
	// Gate the second input between its tool execution and its second round,
	// so the fallback's decision has always landed before that round's
	// request is built. Installed here, after the first input is done: the
	// checkpoint fires for the communicate tool too, and the first input's
	// own communicate must not park at a gate nothing opens for it.
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.execToolCheckpoint = func(name string) {
			if name == "after_execute" {
				afterTool <- struct{}{}
				<-resumeAfterTool
			}
		}
	})
	// A second input starts while the fallback's re-fetch is blocked...
	secondDone := make(chan error, 1)
	go func() {
		_, err := s.ProcessInput(context.Background(), "second message", nil)
		secondDone <- err
	}()
	// ...and gets through its tool round, parked at the gate.
	<-afterTool
	// Now the fallback resumes: whatever it decides has landed before the
	// second input's next round builds its request.
	close(releaseRefetch)
	if err := <-pickDone; err != nil {
		t.Fatalf("mid-turn pick: %v", err)
	}
	close(resumeAfterTool)
	if err := <-secondDone; err != nil {
		t.Fatalf("second ProcessInput: %v", err)
	}

	requests := adapter.Requests()
	if len(requests) != 3 {
		t.Fatalf("model requests = %d, want the first turn and the second input's two rounds (3)", len(requests))
	}
	if requests[2].Model != "gpt-5.2" {
		t.Fatalf("the second input's second round ran on model %q; a turn that started while an at-rest pick was still validating must keep the model it was admitted with (%q)", requests[2].Model, "gpt-5.2")
	}
}

// TestSupersededPendingApplicationDoesNotOverwriteANewerPick pins
// last-pick-wins across the pending application's fetch: a queued switch whose
// carried listing failed re-fetches at the idle tail, and while that fetch is
// in flight a newer at-rest pick can commit. The older application must drop
// when it resumes instead of overwriting the newer choice.
func TestSupersededPendingApplicationDoesNotOverwriteANewerPick(t *testing.T) {
	dir := t.TempDir()
	adapter := &gatedListingAdapter{name: "openai"}
	releaseTailFetch := make(chan struct{})
	tailFetchCalled := make(chan struct{}, 1)
	newerPicked := make(chan struct{}, 1)
	s := newSession(t, withAdapter(adapter), withDir(dir), withConfig(SessionConfig{
		StateDir:         dir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	// Armed after construction: NewSession's startup resolve must not consume
	// the queued pick's scripted listing calls.
	adapter.models = []func() ([]registry.Model, error){
		func() ([]registry.Model, error) { return nil, errors.New("pick-time listing unavailable") },
		func() ([]registry.Model, error) {
			tailFetchCalled <- struct{}{}
			<-releaseTailFetch
			return nil, errors.New("tail listing unavailable")
		},
		func() ([]registry.Model, error) { return nil, errors.New("newer pick listing unavailable") },
	}
	adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			// The queued pick: its preflight fails open, so the pending switch
			// carries no listing and the tail must re-fetch.
			if err := s.SetModel("", "gpt-5.4"); err != nil {
				t.Errorf("mid-turn SetModel: %v", err)
			}
			return agenttest.CommunicateResponse(true, "first turn done")
		},
	})

	// The newer pick arrives from its own goroutine while the main goroutine
	// is blocked inside the idle tail's listing fetch; the same goroutine
	// releases the fetch once the newer pick has committed, so the older
	// application then resumes against the newer choice.
	go func() {
		<-tailFetchCalled
		// The queued pick's application is parked inside its boundary listing
		// fetch - popped from the queue, not yet committed, nothing newer
		// committed - so the read sample must keep naming the validating pick
		// itself: the thread/model/set hook's synchronous refresh can run
		// exactly here when a pick races the end of its turn.
		model, instance := s.ReportedModelRef()
		if model != "gpt-5.4" || instance != "openai" {
			t.Errorf("advertised pair while the pick's application validates = %s/%s, want the accepted pick gpt-5.4/openai", instance, model)
		}
		if err := s.SetModel("", "gpt-4.1-mini"); err != nil {
			t.Errorf("newer SetModel: %v", err)
		}
		// The newer pick has committed and published while the queued pick's
		// application is still parked mid-validation. The read sample must
		// name the committed pick, not the validating pick it superseded:
		// model-set's synchronous refresh runs exactly here, and reporting
		// the parked pick would overwrite the committed choice in thread/read
		// for as long as the superseded application takes to drop.
		model, instance = s.ReportedModelRef()
		if model != "gpt-4.1-mini" || instance != "openai" {
			t.Errorf("advertised pair while the superseded pick validates = %s/%s, want the committed newer pick gpt-4.1-mini/openai", instance, model)
		}
		newerPicked <- struct{}{}
		close(releaseTailFetch)
	}()

	if _, err := s.ProcessInput(context.Background(), "the only turn", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	<-newerPicked
	// The tail's fetch has failed open by now (ProcessInput returned), so the
	// older application has had its say: the newer pick must have won.
	if got := s.Profile().Model(); got != "gpt-4.1-mini" {
		t.Fatalf("profile model = %q after the queued pick resumed past a newer at-rest pick; the newer choice must win (%q)", got, "gpt-4.1-mini")
	}
}

// TestConcurrentMidTurnPicksLastAcceptedChoiceWins pins the queue's store
// under concurrent mid-turn picks: a slower preflight from an earlier pick
// must not overwrite the newer pick's queued choice when it finishes late.
func TestConcurrentMidTurnPicksLastAcceptedChoiceWins(t *testing.T) {
	dir := t.TempDir()
	adapter := &gatedListingAdapter{name: "openai"}
	releaseSlowListing := make(chan struct{})
	aListingCalled := make(chan struct{}, 1)
	s := newSession(t, withAdapter(adapter), withDir(dir), withConfig(SessionConfig{
		StateDir:         dir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	adapter.models = []func() ([]registry.Model, error){
		// The earlier pick's preflight: parked while the turn runs.
		func() ([]registry.Model, error) {
			aListingCalled <- struct{}{}
			<-releaseSlowListing
			return nil, errors.New("slow listing unavailable")
		},
		// The newer pick's preflight: fails fast and queues.
		func() ([]registry.Model, error) { return nil, errors.New("fast listing unavailable") },
	}
	aDone, bDone := make(chan error, 1), make(chan error, 1)
	adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			go func() { aDone <- s.SetModel("", "gpt-5.4") }()
			// The second pick only enters its preflight once the first one
			// has claimed the parked listing, so the two listings route
			// deterministically.
			go func() {
				<-aListingCalled
				bDone <- s.SetModel("", "gpt-4.1-mini")
			}()
			return agenttest.CommunicateResponse(true, "first turn done")
		},
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "queued turn done") },
	})
	var evMu sync.Mutex
	evs := []events.SessionEvent{}
	drained := make(chan struct{})
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		evMu.Lock()
		evs = append(evs, ev)
		evMu.Unlock()
	}, func() { close(drained) })
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	queueOneMutation(t, s, "cm-last-accepted", "the queued message")
	// The boundary hook is the rendezvous: it fires after the first turn's
	// boundary and before the loop applies the pending switch, so it can
	// order the two picks' stores and release the parked one deterministically.
	// One-shot: it also fires at the drained turn's own communicate boundary,
	// where nothing is left to wait for.
	hookOnce := make(chan struct{}, 1)
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.afterCommunicateBoundary = func(*Session) {
			select {
			case hookOnce <- struct{}{}:
				<-bDone
				close(releaseSlowListing)
				if err := <-aDone; err != nil {
					t.Errorf("earlier pick: %v", err)
				}
			default:
			}
		}
	})

	if _, err := s.ProcessInput(context.Background(), "first message", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	requests := adapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("model requests = %d, want the first turn and the drained queued message (2)", len(requests))
	}
	if requests[1].Model != "gpt-4.1-mini" {
		t.Fatalf("the queued message ran on model %q; the newer pick's accepted choice must survive the earlier pick's late store (%q)", requests[1].Model, "gpt-4.1-mini")
	}
	s.Close()
	<-drained
	// The earlier pick's preflight finished after the newer pick queued and
	// announced, so its late arrival must not move the visible choice back to
	// itself: the queue selects the newer pick, and the announcement the
	// composer last saw must still name it.
	evMu.Lock()
	var lastAnnounce events.NextModelChangedData
	for _, ev := range evs {
		if d, ok := ev.Data.(events.NextModelChangedData); ok {
			lastAnnounce = d
		}
	}
	evMu.Unlock()
	if lastAnnounce.Model != "gpt-4.1-mini" {
		t.Fatalf("the last acceptance announcement named %q; the earlier pick's late arrival must not announce itself over the newer pick the queue selects (%q)", lastAnnounce.Model, "gpt-4.1-mini")
	}
}

// TestLateOlderPickAppliesWhenTheNewerPickFailsAtTheBoundary pins the queue's
// ordering under the interleaving roborev found on #6683: pick A (older) has a
// slow preflight, pick B (newer) stores first, then A's preflight finishes. An
// implementation that lets the newer store stop the older pick from queueing
// reproduces #6621 exactly - if B then fails the boundary's deferred history
// check, neither pick applies.
//
// The queue must instead keep both and let the pop choose. B's target cannot
// carry the content the turn adds before the boundary, so B is rejected there
// and A, still queued, must be what the next turn runs on.
func TestLateOlderPickAppliesWhenTheNewerPickFailsAtTheBoundary(t *testing.T) {
	dir := t.TempDir()
	openaiAdapter := &gatedListingAdapter{name: "openai"}
	glmAdapter := &gatedListingAdapter{name: "glm"}
	s := newSession(t,
		withAdapter(openaiAdapter),
		withAdapter(glmAdapter),
		withDir(dir),
		withConfig(SessionConfig{
			StateDir:         dir,
			MaxSubagentDepth: 1,
			ResolveProfile:   testResolver,
			testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}))
	// B's target speaks the Chat protocol (unrepresentable for a non-user
	// document); A's target is OpenAI Responses and can carry it. That
	// asymmetry is what makes B fail at the boundary while A survives.
	doc := documentTurn()
	doc.Message.Role = llm.RoleAssistant
	if len(model.UnrepresentableHistoryKinds([]schema.Turn{doc}, registry.ProtocolOpenAIChat)) == 0 {
		t.Fatal("pre-condition: a non-user document must be unrepresentable for B's target")
	}
	if got := len(model.UnrepresentableHistoryKinds([]schema.Turn{doc}, NewOpenAIProfile("gpt-5.4").Protocol())); got != 0 {
		t.Fatalf("pre-condition: A's target must carry the document, got %d offending kinds", got)
	}

	releaseA := make(chan struct{})
	aListingCalled := make(chan struct{}, 1)
	openaiAdapter.models = []func() ([]registry.Model, error){
		// A's preflight: parked until B has stored, so A arrives last.
		func() ([]registry.Model, error) {
			aListingCalled <- struct{}{}
			<-releaseA
			return []registry.Model{{ID: "gpt-5.2"}, {ID: "gpt-5.4"}}, nil
		},
	}
	glmAdapter.models = []func() ([]registry.Model, error){
		// B's preflight: resolves and queues immediately.
		func() ([]registry.Model, error) { return []registry.Model{{ID: "glm-test"}}, nil },
	}

	aDone, bDone := make(chan error, 1), make(chan error, 1)
	openaiAdapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			go func() { aDone <- s.SetModel("", "gpt-5.4") }()
			// B enters its own preflight only once A has claimed its parked
			// listing, so the two route deterministically.
			go func() {
				<-aListingCalled
				bDone <- s.SetModel("", "glm/glm-test")
			}()
			return agenttest.CommunicateResponse(true, "first turn done")
		},
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "queued turn done") },
	})
	serveSessionWithMutationStore(t, s)
	queueOneMutation(t, s, "cm-late-older-pick", "the queued message")
	// The boundary hook is the rendezvous: B has stored by now, so releasing
	// A here makes A the late arrival. The content B cannot carry is added
	// before A finishes, so it is settled history when the boundary runs.
	hookOnce := make(chan struct{}, 1)
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.afterCommunicateBoundary = func(*Session) {
			select {
			case hookOnce <- struct{}{}:
				if err := <-bDone; err != nil {
					t.Errorf("newer pick: %v", err)
				}
				s.appendTurn(schema.TurnAssistant, doc.Message)
				close(releaseA)
				if err := <-aDone; err != nil {
					t.Errorf("older pick: %v", err)
				}
			default:
			}
		}
	})

	if _, err := s.ProcessInput(context.Background(), "first message", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	requests := openaiAdapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("model requests = %d, want the first turn and the drained queued message (2)", len(requests))
	}
	if requests[1].Model != "gpt-5.4" {
		t.Fatalf("the queued message ran on model %q; the newer pick fails its deferred history check, so the older still-queued pick must apply (%q)", requests[1].Model, "gpt-5.4")
	}
	if got := s.Profile().Model(); got != "gpt-5.4" {
		t.Fatalf("selected model = %q; the older pick must be selected once the newer one is rejected (%q)", got, "gpt-5.4")
	}
}

// TestBusyRequeueDoesNotCancelAnOlderPickItMightStillFail pins the re-queue's
// acceptance rule: a pick that finds a turn in flight queues for that turn's
// boundary, where the history check runs again against what the turn appended.
// Queuing therefore must not mark the pick accepted, or it cancels an older
// pick that would still have been valid.
func TestBusyRequeueDoesNotCancelAnOlderPickItMightStillFail(t *testing.T) {
	dir := t.TempDir()
	openaiAdapter := &gatedListingAdapter{name: "openai"}
	glmAdapter := &gatedListingAdapter{name: "glm"}
	s := newSession(t,
		withAdapter(openaiAdapter),
		withAdapter(glmAdapter),
		withDir(dir),
		withConfig(SessionConfig{
			StateDir:         dir,
			MaxSubagentDepth: 1,
			ResolveProfile:   testResolver,
			testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}))
	doc := documentTurn()
	doc.Message.Role = llm.RoleAssistant
	if len(model.UnrepresentableHistoryKinds([]schema.Turn{doc}, registry.ProtocolOpenAIChat)) == 0 {
		t.Fatal("pre-condition: a non-user document must be unrepresentable for B's target")
	}

	releaseB, releaseA := make(chan struct{}), make(chan struct{})
	bListingCalled, aListingCalled := make(chan struct{}, 1), make(chan struct{}, 1)
	glmAdapter.models = []func() ([]registry.Model, error){
		func() ([]registry.Model, error) {
			bListingCalled <- struct{}{}
			<-releaseB
			return []registry.Model{{ID: "glm-test"}}, nil
		},
	}
	openaiAdapter.models = []func() ([]registry.Model, error){
		func() ([]registry.Model, error) {
			aListingCalled <- struct{}{}
			<-releaseA
			return []registry.Model{{ID: "gpt-5.2"}, {ID: "gpt-5.4"}}, nil
		},
	}

	// Both picks are admitted at rest, before any turn runs, so each takes the
	// at-rest path and reaches the busy re-queue once the turn starts. A is
	// admitted first, so it owns the older issue; B is admitted second and
	// finishes first, which is the interleaving the re-queue rule is about.
	bDone, aDone := make(chan error, 1), make(chan error, 1)
	go func() { aDone <- s.SetModel("", "gpt-5.4") }()
	<-aListingCalled
	go func() { bDone <- s.SetModel("", "glm/glm-test") }()
	<-bListingCalled

	openaiAdapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			// The turn is in flight now: release B, which re-queues, adding
			// history the boundary's check will reject.
			close(releaseB)
			if err := <-bDone; err != nil {
				t.Errorf("newer pick: %v", err)
			}
			s.appendTurn(schema.TurnAssistant, doc.Message)
			// Then release A: it finds a turn in flight and re-queues too.
			close(releaseA)
			if err := <-aDone; err != nil {
				t.Errorf("older pick: %v", err)
			}
			return agenttest.CommunicateResponse(true, "first turn done")
		},
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "queued turn done") },
	})
	serveSessionWithMutationStore(t, s)
	queueOneMutation(t, s, "cm-busy-requeue", "the queued message")

	if _, err := s.ProcessInput(context.Background(), "first message", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	requests := openaiAdapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("model requests = %d, want the first turn and the drained queued message (2)", len(requests))
	}
	if requests[1].Model != "gpt-5.4" {
		t.Fatalf("the queued message ran on model %q; the re-queued newer pick fails its deferred history check, so the older re-queued pick must apply (%q)", requests[1].Model, "gpt-5.4")
	}
	if got := s.Profile().Model(); got != "gpt-5.4" {
		t.Fatalf("selected model = %q; the older pick must be selected once the newer one is rejected (%q)", got, "gpt-5.4")
	}
}

// TestRejectedPickDoesNotCancelAnEarlierQueuedPick pins the watermark's
// acceptance rule: a pick that fails validation (here, an unresolvable ref)
// must not advance it, or the switch queued before it would drop as superseded
// at the boundary.
func TestRejectedPickDoesNotCancelAnEarlierQueuedPick(t *testing.T) {
	dir := t.TempDir()
	listModels := attemptRecordingLiveModels("openai", "gpt-5.2", "gpt-5.4")
	adapter := &fakeAdapter{
		name:       "openai",
		liveModels: func(ctx context.Context) ([]registry.Model, error) { return listModels(ctx) },
	}
	s := newSession(t, withAdapter(adapter), withDir(dir), withConfig(SessionConfig{
		StateDir:         dir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			if err := s.SetModel("", "gpt-5.4"); err != nil {
				t.Errorf("accepted pick: %v", err)
			}
			if err := s.SetModel("", "bogus/no-such-model"); err == nil {
				t.Error("the bogus pick was accepted; its validation must fail")
			}
			return agenttest.CommunicateResponse(true, "first turn done")
		},
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "queued turn done") },
	})
	serveSessionWithMutationStore(t, s)
	queueOneMutation(t, s, "cm-rejected-pick", "the queued message")

	if _, err := s.ProcessInput(context.Background(), "first message", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	requests := adapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("model requests = %d, want the first turn and the drained queued message (2)", len(requests))
	}
	if requests[1].Model != "gpt-5.4" {
		t.Fatalf("the queued message ran on model %q; a rejected later pick must not cancel the accepted queued switch (%q)", requests[1].Model, "gpt-5.4")
	}
}

// TestSupersededLoopTopApplicationAppliesTheNewerQueuedPick pins the loop's
// re-drain: when the pending application the loop popped is superseded while
// it refetches, the newer pick queued in the meantime must still apply before
// the turn the loop is about to admit.
func TestSupersededLoopTopApplicationAppliesTheNewerQueuedPick(t *testing.T) {
	dir := t.TempDir()
	adapter := &gatedListingAdapter{name: "openai"}
	releaseLoopFetch := make(chan struct{})
	loopFetchCalled := make(chan struct{}, 1)
	s := newSession(t, withAdapter(adapter), withDir(dir), withConfig(SessionConfig{
		StateDir:         dir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	adapter.models = []func() ([]registry.Model, error){
		// The queued pick's preflight fails open, so the loop-top application
		// must refetch.
		func() ([]registry.Model, error) { return nil, errors.New("pick-time listing unavailable") },
		// The loop-top refetch, parked while the newer pick queues.
		func() ([]registry.Model, error) {
			loopFetchCalled <- struct{}{}
			<-releaseLoopFetch
			return nil, errors.New("loop listing unavailable")
		},
		// The newer pick's preflight.
		func() ([]registry.Model, error) { return nil, errors.New("newer pick listing unavailable") },
	}
	adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			if err := s.SetModel("", "gpt-5.4"); err != nil {
				t.Errorf("queued pick: %v", err)
			}
			return agenttest.CommunicateResponse(true, "first turn done")
		},
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "queued turn done") },
	})
	serveSessionWithMutationStore(t, s)
	queueOneMutation(t, s, "cm-loop-superseded", "the queued message")
	// While the loop-top application's refetch is parked, a newer pick queues
	// from its own goroutine and releases the refetch once it has stored.
	go func() {
		<-loopFetchCalled
		if err := s.SetModel("", "gpt-4.1-mini"); err != nil {
			t.Errorf("newer pick: %v", err)
		}
		close(releaseLoopFetch)
	}()

	if _, err := s.ProcessInput(context.Background(), "first message", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	requests := adapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("model requests = %d, want the first turn and the drained queued message (2)", len(requests))
	}
	if requests[1].Model != "gpt-4.1-mini" {
		t.Fatalf("the queued message ran on model %q; a newer pick queued while the loop's application refetched must apply before the turn it admits (%q)", requests[1].Model, "gpt-4.1-mini")
	}
}

// TestCommittedSwitchPublicationsLandInCommitOrder pins the publication lock's
// span: a queued application that committed its swap publishes before a newer
// at-rest pick that arrives while the older application sits between its swap
// and its publication. The newer pick's application cannot commit inside that
// window, so both publications land - the older first, the newer last - and
// subscribers end on the newer model without the older one ever publishing
// over it.
func TestCommittedSwitchPublicationsLandInCommitOrder(t *testing.T) {
	dir := t.TempDir()
	listModels := attemptRecordingLiveModels("openai", "gpt-5.2", "gpt-5.4", "gpt-4.1-mini")
	adapter := &fakeAdapter{
		name:       "openai",
		liveModels: func(ctx context.Context) ([]registry.Model, error) { return listModels(ctx) },
	}
	s := newSession(t, withAdapter(adapter), withDir(dir), withConfig(SessionConfig{
		StateDir:         dir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			// The queued pick: mid-turn, so it stores and the idle tail
			// applies it.
			if err := s.SetModel("", "gpt-5.4"); err != nil {
				t.Errorf("queued pick: %v", err)
			}
			return agenttest.CommunicateResponse(true, "first turn done")
		},
	})
	// Gate the queued application between its swap and its publication: the
	// newer pick's application then waits on the publication lock until the
	// older application has told its story. One-shot: the newer pick's own
	// publication passes the gate without parking.
	releaseAPublish := make(chan struct{})
	aPublishEntered := make(chan struct{}, 1)
	hookOnce := make(chan struct{}, 1)
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeModelSwitchPublish = func() {
			select {
			case hookOnce <- struct{}{}:
				aPublishEntered <- struct{}{}
				<-releaseAPublish
			default:
			}
		}
	})

	evs, stop := captureEvents(s)
	newerDone := make(chan error, 1)
	go func() {
		<-aPublishEntered
		// Release the older application first: its publication owns the lock,
		// and the newer pick's application waits behind it.
		close(releaseAPublish)
		newerDone <- s.SetModel("", "gpt-4.1-mini")
	}()

	if _, err := s.ProcessInput(context.Background(), "the only turn", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if err := <-newerDone; err != nil {
		t.Fatalf("newer pick: %v", err)
	}
	stop()

	var order []string
	for _, ev := range *evs {
		if d, ok := ev.Data.(events.ModelChangedData); ok {
			order = append(order, d.NewModel)
		}
	}
	want := []string{"gpt-5.4", "gpt-4.1-mini"}
	if len(order) != 2 || order[0] != want[0] || order[1] != want[1] {
		t.Fatalf("model-changed publications = %v, want the committed switch's publication to land before the newer pick's (%v)", order, want)
	}
	if got := s.Profile().Model(); got != "gpt-4.1-mini" {
		t.Fatalf("profile model = %q, want the newer pick (%q)", got, "gpt-4.1-mini")
	}
}

// TestNewerPickReconcilesToolsAgainstTheProfileItActuallyReplaces pins the
// commit path's transition facts: a pick classifies its switch against the
// profile current when it validated, but commits later, and an older pick's
// application can move the session through another provider while this one
// sat parked in its live-listing preflight. The commit must reconcile the
// provider-specific tools against the profile it actually replaces, so a
// same-provider pick landing past an intervening cross-provider switch still
// re-registers the tools that switch removed.
func TestNewerPickReconcilesToolsAgainstTheProfileItActuallyReplaces(t *testing.T) {
	dir := t.TempDir()
	googleAdapter := &gatedListingAdapter{name: "google"}
	openaiAdapter := &gatedListingAdapter{name: "openai"}
	s := newSession(t,
		withAdapter(googleAdapter),
		withAdapter(openaiAdapter),
		withProfile(newGeminiProfile("gemini-2.5-pro")),
		withDir(dir),
		withConfig(SessionConfig{
			StateDir:         dir,
			MaxSubagentDepth: 1,
			testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}))
	hasWireTool := func(name string) bool {
		for _, td := range s.ToolDefinitions() {
			if td.Name == name {
				return true
			}
		}
		return false
	}
	if s.reg.Get("web_search") != nil {
		t.Fatal("pre-condition: google session must not register legacy web_search function tool")
	}
	if !hasWireTool("run_shell_command") || hasWireTool("shell") {
		t.Fatal("pre-condition: the session must start with google wire tool aliases")
	}
	// The fixture session carries no cross-instance resolver; production wires
	// cfg.ResolveProfile to the client's registry, so wire the same here and the
	// openai pick resolves as the cross-provider switch it is.
	s.resolveProfile = func(ref string) (*provider.Profile, error) {
		res, err := s.client.Resolve(ref)
		if err != nil {
			return nil, err
		}
		return provider.FromResolved(res, s.client.Registry()), nil
	}
	// Armed after construction: NewSession's startup resolve must not consume
	// the picks' scripted listing calls.
	releaseOlder, releaseNewer := make(chan struct{}), make(chan struct{})
	olderCalled, newerCalled := make(chan struct{}, 1), make(chan struct{}, 1)
	openaiAdapter.models = []func() ([]registry.Model, error){
		func() ([]registry.Model, error) {
			olderCalled <- struct{}{}
			<-releaseOlder
			return []registry.Model{{ID: "gpt-5.2"}}, nil
		},
	}
	googleAdapter.models = []func() ([]registry.Model, error){
		func() ([]registry.Model, error) {
			newerCalled <- struct{}{}
			<-releaseNewer
			return []registry.Model{{ID: "gemini-2.5-pro"}}, nil
		},
	}

	// The older pick (openai) is admitted first and parks in its enumeration
	// after classifying its cross-provider switch against the google profile.
	olderDone := make(chan error, 1)
	go func() { olderDone <- s.SetModel("", "openai/gpt-5.2") }()
	<-olderCalled
	// The newer pick (google) is admitted second: it classifies itself
	// same-provider against the still-google profile, then parks in its own
	// enumeration. Its commit lands after the older pick's, which the
	// acceptance watermark permits: neither application superseded the other.
	newerDone := make(chan error, 1)
	go func() { newerDone <- s.SetModel("", "gemini-2.5-pro") }()
	<-newerCalled

	// The older pick's enumeration returns and its commit lands while the
	// newer pick is still parked: google -> openai, wire tools updated.
	close(releaseOlder)
	if err := <-olderDone; err != nil {
		t.Fatalf("older pick: %v", err)
	}
	if !hasWireTool("shell") || hasWireTool("run_shell_command") {
		t.Fatal("pre-condition: the intervening openai switch must update wire tool aliases")
	}

	// The newer pick's enumeration returns and its commit lands on the openai
	// profile: the transition it actually replaces is openai -> google, and
	// the google wire tool aliases must be restored.
	close(releaseNewer)
	if err := <-newerDone; err != nil {
		t.Fatalf("newer pick: %v", err)
	}
	if !hasWireTool("run_shell_command") || hasWireTool("shell") {
		t.Fatal("google wire tool aliases missing after a same-provider pick landed past an intervening cross-provider switch")
	}
	if got := s.Profile().Model(); got != "gemini-2.5-pro" {
		t.Fatalf("profile model = %q; the newer pick must own the outcome (%q)", got, "gemini-2.5-pro")
	}
}

// TestACommittedSwitchPublishesEvenWhenANewerQueuedPickLaterFails pins the
// publication contract behind supersession: a newer pick can queue while an
// older switch is committing, and that queued pick can still fail its deferred
// validation at the boundary it was waiting for. Suppressing an already
// committed switch's publication because a newer pick queued would then leave
// the session running a model no marker or event ever named - subscribers
// keep showing the previous model with nothing to correct them. A switch that
// has committed its swap must publish; supersession belongs before the swap,
// never after it.
func TestACommittedSwitchPublishesEvenWhenANewerQueuedPickLaterFails(t *testing.T) {
	dir := t.TempDir()
	openaiAdapter := &fakeAdapter{
		name: "openai",
		liveModels: func(context.Context) ([]registry.Model, error) {
			return []registry.Model{{ID: "gpt-5.2"}, {ID: "gpt-5.4"}}, nil
		},
	}
	glmAdapter := &fakeAdapter{
		name: "glm",
		liveModels: func(context.Context) ([]registry.Model, error) {
			return []registry.Model{{ID: "glm-test"}}, nil
		},
	}
	s := newSession(t,
		withAdapter(openaiAdapter),
		withAdapter(glmAdapter),
		withDir(dir),
		withConfig(SessionConfig{
			StateDir:         dir,
			MaxSubagentDepth: 1,
			ResolveProfile:   testResolver,
			testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}))
	// Pre-condition: the newer queued pick's target must fail the deferred
	// history check. OpenAIChat carries USER documents as file parts (#5485)
	// but still drops non-user ones, so the seeded history carries an
	// assistant-role document.
	doc := documentTurn()
	doc.Message.Role = llm.RoleAssistant
	if len(model.UnrepresentableHistoryKinds([]schema.Turn{doc}, registry.ProtocolOpenAIChat)) == 0 {
		t.Fatal("pre-condition: a non-user document must be unrepresentable for the queued pick's OpenAIChat target")
	}
	s.appendTurn(schema.TurnAssistant, doc.Message)

	releaseAPublish := make(chan struct{})
	aPublishEntered := make(chan struct{}, 1)
	hookOnce := make(chan struct{}, 1)
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeModelSwitchPublish = func() {
			select {
			case hookOnce <- struct{}{}:
				aPublishEntered <- struct{}{}
				<-releaseAPublish
			default:
			}
		}
	})
	openaiAdapter.setSteps([]func(llm.Request) llm.Response{
		// Turn 1: pick A mid-turn; the pick queues for this turn's boundary.
		func(llm.Request) llm.Response {
			if err := s.SetModel("", "gpt-5.4"); err != nil {
				t.Errorf("mid-turn pick of A: %v", err)
			}
			return agenttest.CommunicateResponse(true, "first turn done")
		},
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "queued turn done") },
	})
	// Serve the session through this test's own lossless consumer: one drain
	// owns the events, so nothing races the capture for them.
	var evMu sync.Mutex
	evs := []events.SessionEvent{}
	drained := make(chan struct{})
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		evMu.Lock()
		evs = append(evs, ev)
		evMu.Unlock()
	}, func() { close(drained) })
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	queueOneMutation(t, s, "cm-committed-publish", "the message queued behind the first turn")

	// The RPC-side goroutine: while A's application sits between its swap and
	// its publication, the newer pick arrives and queues for the next
	// boundary. One-shot hook: A's own publication is the one parked.
	go func() {
		<-aPublishEntered
		if err := s.SetModel("", "glm/glm-test"); err != nil {
			t.Errorf("queued pick of B: %v", err)
		}
		close(releaseAPublish)
	}()

	// The one input drains turn 1, applies A at the boundary (parked, then
	// released past B's queueing), runs the queued message on A's model, and
	// at its tail pops B - whose deferred history check fails there, so the
	// pick is dropped with a warning, not a switch.
	if _, err := s.ProcessInput(context.Background(), "the first message", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	s.Close()
	<-drained

	var last events.ModelChangedData
	sawModelChanged := false
	var nextModel []events.NextModelChangedData
	evMu.Lock()
	for _, ev := range evs {
		if d, ok := ev.Data.(events.ModelChangedData); ok {
			last = d
			sawModelChanged = true
		}
		if d, ok := ev.Data.(events.NextModelChangedData); ok {
			nextModel = append(nextModel, d)
		}
	}
	evMu.Unlock()
	if !sawModelChanged || last.NewModel != "gpt-5.4" {
		t.Fatalf("the last thread/model/changed named %q (seen any = %t); the session runs the committed switch's model %q even though the newer queued pick failed its deferred history check, so the committed switch's publication must not be suppressed", last.NewModel, sawModelChanged, "gpt-5.4")
	}
	if got := s.Profile().Model(); got != "gpt-5.4" {
		t.Fatalf("profile model = %q, want the committed switch's model %q; the failed queued pick must not swap", got, "gpt-5.4")
	}
	// The acceptance publications must keep a subscriber's label truthful
	// throughout: A's pick is announced when it queues, B's pick is announced
	// when it queues, A's commit re-asserts B (the commit frame names the model
	// the session runs now, so the newer accepted pick must follow it), and
	// B's deferred rejection must retract its announcement back to the model
	// the session actually runs — the last acceptance names A again, never B,
	// so no surface keeps showing a pick that failed.
	wantNext := []struct{ provider, model string }{
		{"openai", "gpt-5.4"},
		{"glm", "glm-test"},
		{"glm", "glm-test"},
		{"openai", "gpt-5.4"},
	}
	if len(nextModel) != len(wantNext) {
		t.Fatalf("next-model announcements = %+v, want %d: A accepted, B accepted, B re-asserted at A's commit, B's failed deferred check reverting to A", nextModel, len(wantNext))
	}
	for i, want := range wantNext {
		if nextModel[i].Provider != want.provider || nextModel[i].Model != want.model {
			t.Fatalf("next-model announcement %d = %s/%s, want %s/%s", i, nextModel[i].Provider, nextModel[i].Model, want.provider, want.model)
		}
	}
	// Commit-relative order: B's acceptance precedes A's commit publication,
	// and the re-assertion follows it - the commit frame names the model the
	// session runs now, so the re-assertion is what keeps a subscriber's
	// label from resting on the committed model until B's own boundary.
	evMu.Lock()
	bAccept, aCommit, bReassert := -1, -1, -1
	for i, ev := range evs {
		if d, ok := ev.Data.(events.NextModelChangedData); ok && d.Model == "glm-test" {
			if bAccept < 0 {
				bAccept = i
			} else if aCommit >= 0 && bReassert < 0 {
				bReassert = i
			}
		}
		if d, ok := ev.Data.(events.ModelChangedData); ok && d.NewModel == "gpt-5.4" {
			aCommit = i
		}
	}
	evMu.Unlock()
	if bAccept < 0 || aCommit <= bAccept || bReassert <= aCommit {
		t.Fatalf("commit-relative order = B accepted at %d, A committed at %d, B re-asserted at %d; the acceptance must precede the commit that would bury it and the re-assertion must follow that commit", bAccept, aCommit, bReassert)
	}
}

// stagedLadderProtocol is an instance whose live listing names the target's
// effort tiers only from its second listing on: the session's startup capture
// saw the model reason without naming tiers, and the pick's own fetch is what
// carries them. The listing must run through the transport protocol - a
// registered adapter override's rows are never applied to the registry's live
// layer - for the tiers to reach a later resolve. The transport stubs come
// from windowListingProtocol; only the staged ListModels is this test's own.
type stagedLadderProtocol struct {
	windowListingProtocol
	instance string
	mu       sync.Mutex
	calls    int
}

func (p *stagedLadderProtocol) ListModels(_ context.Context, res registry.Resolved) ([]registry.Model, error) {
	if res.Instance != p.instance {
		return []registry.Model{{ID: "gpt-launch"}}, nil
	}
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()
	if call < 2 {
		return []registry.Model{{ID: "gpt-tier", Caps: registry.Caps{Reasoning: new(true)}}}, nil
	}
	return []registry.Model{{ID: "gpt-tier", Caps: registry.Caps{Reasoning: new(true), EffortValues: []string{"low", "high"}}}}, nil
}

// newStagedLadderProtocol returns the id's registered ladder protocol,
// resetting its listing counter for a repeated test run, or registers a new
// one serving instance.
func newStagedLadderProtocol(id, instance string) *stagedLadderProtocol {
	if existing, ok := llm.ProtocolFor(id); ok {
		p, ok := existing.(*stagedLadderProtocol)
		if !ok {
			panic("staged ladder protocol registered with another type")
		}
		p.mu.Lock()
		p.calls = 0
		p.mu.Unlock()
		return p
	}
	p := &stagedLadderProtocol{instance: instance}
	p.id = id
	llm.RegisterProtocol(p)
	return p
}

func (p *stagedLadderProtocol) listingCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// TestQueuedPickAnnouncementCarriesTheLiveListedReasoningLadder pins the
// acceptance against the profile the pick-time enumeration enriched: the
// target's static registry row reasons but names no effort tiers, and the
// instance's live listing is the only place the tiers appear. The acceptance
// must publish the enriched ladder - what the boundary's commit frame already
// carries - or the composer's effort ladder is empty between the pick and its
// boundary.
func TestQueuedPickAnnouncementCarriesTheLiveListedReasoningLadder(t *testing.T) {
	const protocolID = "test-proto-agent-queue-ladder"
	proto := newStagedLadderProtocol(protocolID, "lunaroute")
	dir := t.TempDir()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"home": {
				Base: "openai-compatible", APIKey: "test",
				Transport: registry.Transport{BaseURL: "https://home.example.com/v1"},
				Models:    map[string]registry.Model{"gpt-launch": {}},
			},
			"lunaroute": {
				Base: "openai-compatible", APIKey: "test",
				Transport: registry.Transport{BaseURL: "https://lunaroute.example.com/v1"},
				Protocol:  protocolID,
				Models: map[string]registry.Model{
					// The static row reasons but names no ladder; only the
					// instance's live listing carries the tiers.
					"gpt-tier": {Caps: registry.Caps{Reasoning: new(true)}},
				},
			},
		}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	homeAdapter := &fakeAdapter{
		name:       "home",
		liveModels: func(context.Context) ([]registry.Model, error) { return []registry.Model{{ID: "gpt-launch"}}, nil },
	}
	client.Register(homeAdapter)
	// Every other instance gets a scripted adapter so the session's startup
	// enumeration stays offline; lunaroute keeps none, so its listings run
	// through the staged transport protocol.
	for _, inst := range r.Instances() {
		if inst.Name != "home" && inst.Name != "lunaroute" {
			client.Register(&fakeAdapter{name: inst.Name})
		}
	}
	launch, err := provider.Resolve(r, "home/gpt-launch")
	if err != nil {
		t.Fatalf("launch profile: %v", err)
	}
	s := newSession(t,
		withClient(client),
		withProfile(launch),
		withDir(dir),
		withConfig(SessionConfig{
			StateDir:         dir,
			MaxSubagentDepth: 1,
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(r, ref)
			},
			testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}))
	var pickUsage ContextMetrics
	var pickPressure float64
	homeAdapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			if err := s.SetModel("", "lunaroute/gpt-tier"); err != nil {
				t.Errorf("mid-turn pick: %v", err)
			}
			// Sampled in the same step as the pick: the acceptance frame
			// describes this same session state, so what thread/read would
			// answer here is what the frame must carry.
			pickUsage, pickPressure = s.ContextStatus()
			return agenttest.CommunicateResponse(true, "first turn done")
		},
	})

	var evMu sync.Mutex
	evs := []events.SessionEvent{}
	drained := make(chan struct{})
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		evMu.Lock()
		evs = append(evs, ev)
		evMu.Unlock()
	}, func() { close(drained) })
	if _, err := s.ProcessInput(context.Background(), "the only turn", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	s.Close()
	<-drained

	var acceptance *events.NextModelChangedData
	evMu.Lock()
	for _, ev := range evs {
		if d, ok := ev.Data.(events.NextModelChangedData); ok {
			acceptance = &d
		}
	}
	evMu.Unlock()
	if acceptance == nil {
		t.Fatal("no acceptance announcement for the queued pick")
	}
	if acceptance.Provider != "lunaroute" || acceptance.Model != "gpt-tier" {
		t.Fatalf("acceptance = %s/%s, want lunaroute/gpt-tier", acceptance.Provider, acceptance.Model)
	}
	if len(acceptance.ReasoningEffortLevels) != 2 || acceptance.ReasoningEffortLevels[0] != "low" || acceptance.ReasoningEffortLevels[1] != "high" {
		t.Fatalf("acceptance ladder = %v, want the live listing's [low high]", acceptance.ReasoningEffortLevels)
	}
	// The frame's context figures are the status sample's for this same
	// state: a subscriber's meter and thread/read must never disagree about
	// the running model's context.
	if acceptance.ContextUsed != pickUsage.Used ||
		acceptance.ContextWindow != pickUsage.Window ||
		acceptance.ContextPressure != pickPressure ||
		acceptance.ContextAssumed != pickUsage.Assumed ||
		acceptance.CompactionThreshold != pickUsage.CompactionThreshold {
		t.Fatalf("acceptance context = used %d window %d pressure %.4f assumed %t threshold %d, want the status sample's used %d window %d pressure %.4f assumed %t threshold %d",
			acceptance.ContextUsed, acceptance.ContextWindow, acceptance.ContextPressure, acceptance.ContextAssumed, acceptance.CompactionThreshold,
			pickUsage.Used, pickUsage.Window, pickPressure, pickUsage.Assumed, pickUsage.CompactionThreshold)
	}
	if got := proto.listingCount(); got < 2 {
		t.Fatalf("lunaroute listed %d times, want the pick's fetch among them", got)
	}
}

// TestRejectedDeferredPickDoesNotCancelAnEarlierValidPick pins the ordering in
// issue #6621: pick A is valid, pick B is later and fails only the boundary's
// deferred history check. B's rejection must not take A's accepted choice with
// it.
//
// The pair is the whole matrix the store and the commit check must agree on:
//   - valid then invalid: A applies even though B was picked later.
//   - invalid then valid: B's rejection leaves nothing queued, so A applies.
//
// The assertions are behavioral: the model each turn actually ran on and the
// session's selected model. B's pick is shown to pass pick-time validation
// (SetModel returns nil for it) while its target cannot carry the settled
// history, so the only place it can fail is the boundary - which is the path
// that used to cancel A.
func TestRejectedDeferredPickDoesNotCancelAnEarlierValidPick(t *testing.T) {
	t.Run("valid then invalid", func(t *testing.T) {
		dir := t.TempDir()
		listModels := attemptRecordingLiveModels("openai", "gpt-5.2", "gpt-5.4")
		openaiAdapter := &fakeAdapter{
			name:       "openai",
			liveModels: func(ctx context.Context) ([]registry.Model, error) { return listModels(ctx) },
		}
		glmAdapter := &fakeAdapter{
			name: "glm",
			liveModels: func(context.Context) ([]registry.Model, error) {
				return []registry.Model{{ID: "glm-test"}}, nil
			},
		}
		s := newSession(t,
			withAdapter(openaiAdapter),
			withAdapter(glmAdapter),
			withDir(dir),
			withConfig(SessionConfig{
				StateDir:         dir,
				MaxSubagentDepth: 1,
				ResolveProfile:   testResolver,
				testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}))
		// B's target speaks the Chat protocol, which cannot carry a non-user
		// document, while A's target (OpenAI Responses) can. That asymmetry is
		// what makes B fail at the boundary and A survive it.
		doc := documentTurn()
		doc.Message.Role = llm.RoleAssistant
		if len(model.UnrepresentableHistoryKinds([]schema.Turn{doc}, registry.ProtocolOpenAIChat)) == 0 {
			t.Fatal("pre-condition: a non-user document must be unrepresentable for B's target")
		}
		if got := len(model.UnrepresentableHistoryKinds([]schema.Turn{doc}, NewOpenAIProfile("gpt-5.4").Protocol())); got != 0 {
			t.Fatalf("pre-condition: A's target must carry the document, got %d offending kinds", got)
		}

		openaiAdapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				// A is valid: it resolves, passes membership, and queues.
				if err := s.SetModel("", "gpt-5.4"); err != nil {
					t.Errorf("valid pick: %v", err)
				}
				// The content B cannot carry arrives after A queued, so only
				// B's deferred check sees it.
				s.appendTurn(schema.TurnAssistant, doc.Message)
				// B passes pick-time resolution and membership; only the
				// boundary rejects it.
				if err := s.SetModel("", "glm/glm-test"); err != nil {
					t.Errorf("B must pass pick-time validation and fail only at the boundary, got: %v", err)
				}
				return agenttest.CommunicateResponse(true, "first turn done")
			},
			func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "queued turn done") },
		})
		serveSessionWithMutationStore(t, s)
		queueOneMutation(t, s, "cm-valid-then-invalid", "the queued message")

		if _, err := s.ProcessInput(context.Background(), "first message", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}

		requests := openaiAdapter.Requests()
		if len(requests) != 2 {
			t.Fatalf("model requests = %d, want the first turn and the drained queued message (2)", len(requests))
		}
		if requests[1].Model != "gpt-5.4" {
			t.Fatalf("the queued message ran on model %q; the rejected later pick must not cancel the earlier valid pick (%q)", requests[1].Model, "gpt-5.4")
		}
		if got := s.Profile().Model(); got != "gpt-5.4" {
			t.Fatalf("selected model = %q after the later pick's deferred rejection; the earlier valid pick must still be selected (%q)", got, "gpt-5.4")
		}
	})

	t.Run("invalid then valid", func(t *testing.T) {
		dir := t.TempDir()
		listModels := attemptRecordingLiveModels("openai", "gpt-5.2", "gpt-5.4")
		openaiAdapter := &fakeAdapter{
			name:       "openai",
			liveModels: func(ctx context.Context) ([]registry.Model, error) { return listModels(ctx) },
		}
		s := newSession(t,
			withAdapter(openaiAdapter),
			withDir(dir),
			withConfig(SessionConfig{
				StateDir:         dir,
				MaxSubagentDepth: 1,
				testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}))
		openaiAdapter.setSteps([]func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				if err := s.SetModel("", "bogus/no-such-model"); err == nil {
					t.Error("the invalid pick was accepted; it must be rejected")
				}
				// The rejection must not change the selection on its own.
				if got := s.Profile().Model(); got != "gpt-5.2" {
					t.Fatalf("the rejected pick changed the selected model to %q; a rejection selects nothing (%q)", got, "gpt-5.2")
				}
				if err := s.SetModel("", "gpt-5.4"); err != nil {
					t.Errorf("the valid pick after a rejection: %v", err)
				}
				return agenttest.CommunicateResponse(true, "first turn done")
			},
			func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "queued turn done") },
		})
		serveSessionWithMutationStore(t, s)
		queueOneMutation(t, s, "cm-invalid-then-valid", "the queued message")

		if _, err := s.ProcessInput(context.Background(), "first message", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}

		requests := openaiAdapter.Requests()
		if len(requests) != 2 {
			t.Fatalf("model requests = %d, want the first turn and the drained queued message (2)", len(requests))
		}
		if requests[1].Model != "gpt-5.4" {
			t.Fatalf("the queued message ran on model %q; the valid pick after a rejection must apply (%q)", requests[1].Model, "gpt-5.4")
		}
		if got := s.Profile().Model(); got != "gpt-5.4" {
			t.Fatalf("selected model = %q, want the later valid pick (%q)", got, "gpt-5.4")
		}
	})
}

// TestSetModelDropsWhenSessionStartsClosingDuringListing pins the commit
// window after a pick's live listing: a session that starts closing while the
// listing is in flight keeps its model, and the pick is not an error.
func TestSetModelDropsWhenSessionStartsClosingDuringListing(t *testing.T) {
	t.Parallel()
	adapter := &gatedListingAdapter{name: "openai"}
	s := newSession(t, withAdapter(adapter))
	// Armed after construction so NewSession's own startup listing does not
	// consume the gate.
	listingEntered := make(chan struct{})
	releaseListing := make(chan struct{})
	adapter.models = []func() ([]registry.Model, error){
		func() ([]registry.Model, error) {
			close(listingEntered)
			<-releaseListing
			return []registry.Model{{ID: "gpt-5.4"}}, nil
		},
	}
	before := s.currentProfile().Model()

	pickDone := make(chan error, 1)
	go func() { pickDone <- s.SetModel("", "gpt-5.4") }()
	<-listingEntered
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	close(releaseListing)

	if err := <-pickDone; err != nil {
		t.Fatalf("SetModel on a closing session: %v", err)
	}
	if got := s.currentProfile().Model(); got != before {
		t.Fatalf("closing session changed model from %q to %q", before, got)
	}
}
