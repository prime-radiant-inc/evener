package agent

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestNameSession_UsesCheapModelAndStructuredOutput(t *testing.T) {
	t.Parallel()
	profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano")
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		if req.Model != "gpt-4.1-nano" {
			t.Fatalf("model = %q, want cheap model", req.Model)
		}
		if req.Provider != "openai" {
			t.Fatalf("provider = %q, want openai", req.Provider)
		}
		if req.ResponseFormat == nil || req.ResponseFormat.Type != "json_schema" {
			t.Fatalf("ResponseFormat = %#v, want json_schema", req.ResponseFormat)
		}
		if len(req.Tools) != 0 {
			t.Fatalf("Tools len = %d, want 0", len(req.Tools))
		}
		joined := messagesText(req.Messages)
		if !strings.Contains(joined, "initial user prompt") || !strings.Contains(joined, "fix the flaky test") {
			t.Fatalf("prompt did not include expected source text: %q", joined)
		}
		return llm.Response{
			Message: llm.Assistant(`{"name":"Fix Flaky Test"}`),
			Usage:   llm.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
		}
	})
	client := llm.NewClient()
	client.Register(adapter)

	got, err := nameSession(context.Background(), client, profile, sessionNameSourcePrompt, "fix the flaky test in agent/session_test.go", "", noNamerSleep)
	if err != nil {
		t.Fatalf("nameSession: %v", err)
	}
	if got.Name != "Fix Flaky Test" {
		t.Fatalf("Name = %q, want Fix Flaky Test", got.Name)
	}
	if got.Source != sessionNameSourcePrompt {
		t.Fatalf("Source = %q, want prompt", got.Source)
	}
	if got.Usage.TotalTokens != 15 {
		t.Fatalf("Usage.TotalTokens = %d, want 15", got.Usage.TotalTokens)
	}
}

// TestNameSession_RequestsReasoningOffAndLeavesOutputUncapped pins the naming
// call's reasoning and output-token policy. A reasoning model that spends a
// small output budget on chain-of-thought emits no JSON content at all, so the
// namer asks the model not to reason. It also leaves MaxTokens unset: a model
// whose row cannot spell an explicit off still needs room to finish thinking
// and emit the schema-validated title. Evener caps the title locally.
//
// The model ref is deliberately unknown to the catalog: a known non-reasoning
// row has its reasoning control stripped by request shaping before the adapter
// sees it, which is correct but hides what the namer asked for. An unknown row
// carries no reasoning verdict, so the explicit off survives to the adapter.
func TestNameSession_RequestsReasoningOffAndLeavesOutputUncapped(t *testing.T) {
	t.Parallel()
	profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano-namer")
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		if req.ReasoningEffort == nil || *req.ReasoningEffort != llm.ReasoningEffortNone {
			t.Fatalf("ReasoningEffort = %#v, want %q", req.ReasoningEffort, llm.ReasoningEffortNone)
		}
		if req.MaxTokens != nil {
			t.Fatalf("MaxTokens = %#v, want nil so a reasoning model cannot starve the title", req.MaxTokens)
		}
		return llm.Response{Message: llm.Assistant(`{"name":"Fix Flaky Test"}`)}
	})
	client := llm.NewClient()
	client.Register(adapter)

	got, err := nameSession(context.Background(), client, profile, sessionNameSourcePrompt, "fix the flaky test", "", noNamerSleep)
	if err != nil {
		t.Fatalf("nameSession: %v", err)
	}
	if got.Name != "Fix Flaky Test" {
		t.Fatalf("Name = %q, want Fix Flaky Test", got.Name)
	}
}

func TestNameSession_RoutesToCheapProvider(t *testing.T) {
	t.Parallel()
	// A cross-provider cheap model ("anthropic/...") must route the namer's call
	// to the cheap provider, not the active provider.
	profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "anthropic/claude-haiku-4-5-20251001")
	mainAdapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		t.Errorf("namer routed to active provider %q, want cheap provider anthropic", req.Provider)
		return llm.Response{Message: llm.Assistant(`{"name":"Wrong"}`)}
	})
	cheapAdapter := newFakeAdapter("anthropic", func(req llm.Request) llm.Response {
		if req.Provider != "anthropic" {
			t.Fatalf("provider = %q, want anthropic", req.Provider)
		}
		if req.Model != "claude-haiku-4-5-20251001" {
			t.Fatalf("model = %q, want claude-haiku-4-5-20251001", req.Model)
		}
		return llm.Response{Message: llm.Assistant(`{"name":"Cheap Routed"}`)}
	})
	client := llm.NewClient()
	client.Register(mainAdapter)
	client.Register(cheapAdapter)

	got, err := nameSession(context.Background(), client, profile, sessionNameSourcePrompt, "name this session", "", noNamerSleep)
	if err != nil {
		t.Fatalf("nameSession: %v", err)
	}
	if got.Name != "Cheap Routed" {
		t.Fatalf("Name = %q, want Cheap Routed", got.Name)
	}
}

func TestNameSession_FallsBackToActiveModel(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		if req.Model != "gpt-5.2" {
			t.Fatalf("model = %q, want active model", req.Model)
		}
		return llm.Response{Message: llm.Assistant(`{"name":"Review System Prompt"}`)}
	})
	client := llm.NewClient()
	client.Register(adapter)

	got, err := nameSession(context.Background(), client, NewOpenAIProfile("gpt-5.2"), sessionNameSourcePrompt, "review the system prompt", "", noNamerSleep)
	if err != nil {
		t.Fatalf("nameSession: %v", err)
	}
	if got.Name != "Review System Prompt" {
		t.Fatalf("Name = %q, want Review System Prompt", got.Name)
	}
}

func TestSessionNamerEnabledUsesActiveModelFallback(t *testing.T) {
	t.Parallel()
	if !sessionNamerEnabled(NewOpenAIProfile("gpt-5.2")) {
		t.Fatal("session namer should enable from active model")
	}
	// A registry profile always resolves a model (default_model fills a blank
	// ref), so "no model" means no profile at all.
	if sessionNamerEnabled(nil) {
		t.Fatal("session namer should remain disabled without a profile")
	}
	if !sessionNamerEnabled(WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano")) {
		t.Fatal("session namer should enable when cheap model is configured")
	}
}

func TestSessionNamerUsableSkipsOneShot(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name            string
		turnEndsProcess bool
		nonInteractive  bool
		want            bool
	}{
		{name: "persistent interactive", turnEndsProcess: false, nonInteractive: false, want: true},
		{name: "persistent non-interactive", turnEndsProcess: false, nonInteractive: true, want: true},
		{name: "one-shot non-interactive", turnEndsProcess: true, nonInteractive: true, want: false},
		{name: "one-shot turn-ends-process", turnEndsProcess: true, nonInteractive: false, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := newSession(t, withConfig(SessionConfig{
				StateDir:        t.TempDir(),
				TurnEndsProcess: tc.turnEndsProcess,
				NonInteractive:  tc.nonInteractive,
			}))
			if got := sess.sessionNamerUsable(); got != tc.want {
				t.Fatalf("sessionNamerUsable() = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("one-shot initial prompt does not launch namer", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		sess := newSession(t, withConfig(SessionConfig{
			StateDir:        t.TempDir(),
			TurnEndsProcess: true,
			NonInteractive:  true,
		}))
		sess.nameSessionFromTextFunc = func(context.Context, string, string) error {
			calls.Add(1)
			return nil
		}
		sess.launchInitialPromptNamer(context.Background(), "fix the flaky test")
		sess.sendersWG.Wait()
		if got := calls.Load(); got != 0 {
			t.Fatalf("one-shot launchInitialPromptNamer invoked namer %d times, want 0", got)
		}
	})
}

func TestNameSession_SanitizesGeneratedName(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(`{"name":"  \"Fix Parser Bug!!!\"  "}`)}
	})
	client := llm.NewClient()
	client.Register(adapter)

	got, err := nameSession(context.Background(), client, NewOpenAIProfile("gpt-5.2"), sessionNameSourceCompaction, "[CONTEXT SUMMARY] parser failures", "", noNamerSleep)
	if err != nil {
		t.Fatalf("nameSession: %v", err)
	}
	if got.Name != "Fix Parser Bug" {
		t.Fatalf("Name = %q, want Fix Parser Bug", got.Name)
	}
	if got.Source != sessionNameSourceCompaction {
		t.Fatalf("Source = %q, want compaction", got.Source)
	}
}

func TestNameSession_RejectsEmptySourceText(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	_, err := nameSession(context.Background(), client, NewOpenAIProfile("gpt-5.2"), sessionNameSourcePrompt, "   ", "", noNamerSleep)
	if err == nil || !strings.Contains(err.Error(), "source text is empty") {
		t.Fatalf("err = %v, want source text error", err)
	}
}

func messagesText(messages []llm.Message) string {
	var b strings.Builder
	for _, m := range messages {
		b.WriteString(m.Text())
		b.WriteByte('\n')
	}
	return b.String()
}

func checkNameProperty(t *testing.T, props map[string]any) {
	t.Helper()
	name, _ := props["name"].(map[string]any)
	if name["type"] != "string" {
		t.Fatalf("name property = %#v, want a string", name)
	}
	for _, key := range []string{"minLength", "maxLength"} {
		if _, ok := name[key]; ok {
			t.Errorf("naming request includes unsupported keyword %s", key)
		}
	}
}

// TestNameSession_CompactionRefreshUsesChangeSchema pins the compaction
// refresh request shape: a title already exists, so the model answers whether
// the goal changed rather than being forced to emit a replacement title. The
// schema must accept an empty replacement name.
func TestNameSession_CompactionRefreshUsesChangeSchema(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		if req.ResponseFormat == nil || req.ResponseFormat.Type != "json_schema" {
			t.Fatalf("ResponseFormat = %#v, want json_schema", req.ResponseFormat)
		}
		props, _ := req.ResponseFormat.JSONSchema["properties"].(map[string]any)
		changed, _ := props["changed"].(map[string]any)
		if changed == nil || changed["type"] != "boolean" {
			t.Fatalf("changed property = %#v, want a boolean", changed)
		}
		checkNameProperty(t, props)
		if !requiredFieldsAre(req.ResponseFormat.JSONSchema, "changed", "name") {
			t.Fatalf("required = %#v, want changed and name", req.ResponseFormat.JSONSchema["required"])
		}
		return llm.Response{Message: llm.Assistant(`{"changed":true,"name":"New Overarching Goal"}`)}
	})
	client := llm.NewClient()
	client.Register(adapter)

	got, err := nameSession(context.Background(), client, NewOpenAIProfile("gpt-5.2"), sessionNameSourceCompaction, "[CONTEXT SUMMARY] new direction", "Old Title", noNamerSleep)
	if err != nil {
		t.Fatalf("nameSession: %v", err)
	}
	if got.Unchanged {
		t.Fatal("Unchanged = true, want the replacement title applied")
	}
	if got.Name != "New Overarching Goal" {
		t.Fatalf("Name = %q, want New Overarching Goal", got.Name)
	}
}

// TestNameSession_CompactionRefreshPreservesTitleWhenUnchanged pins the
// preserve-by-default contract: only a genuinely changed goal replaces an
// existing title. A missing/false changed flag, an empty replacement, and a
// case-insensitive repetition of the current title all report Unchanged
// without an error or a replacement name.
func TestNameSession_CompactionRefreshPreservesTitleWhenUnchanged(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		response string
	}{
		{name: "changed false empty name", response: `{"changed":false,"name":""}`},
		{name: "changed false drifted name", response: `{"changed":false,"name":"Some Drift"}`},
		{name: "changed true empty name", response: `{"changed":true,"name":""}`},
		{name: "changed true same title", response: `{"changed":true,"name":"  fix parser crashes  "}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := llm.NewClient()
			client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
				return llm.Response{Message: llm.Assistant(tc.response)}
			}))

			got, err := nameSession(context.Background(), client, NewOpenAIProfile("gpt-5.2"), sessionNameSourceCompaction, "[CONTEXT SUMMARY] continued work", "Fix Parser Crashes", noNamerSleep)
			if err != nil {
				t.Fatalf("nameSession: %v", err)
			}
			if !got.Unchanged {
				t.Fatalf("Unchanged = false, want the existing title preserved")
			}
			if got.Name != "" {
				t.Fatalf("Name = %q, want empty on an unchanged result", got.Name)
			}
			if got.Source != sessionNameSourceCompaction {
				t.Fatalf("Source = %q, want compaction", got.Source)
			}
		})
	}
}

// TestNameSession_CompactionWithoutTitleUsesInitialSchema pins the fallback:
// when compaction naming runs before any title exists (initial naming never
// succeeded), it uses the first-time schema and sets the title normally.
func TestNameSession_CompactionWithoutTitleUsesInitialSchema(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		if req.ResponseFormat == nil || req.ResponseFormat.JSONSchema == nil {
			t.Fatalf("ResponseFormat = %#v, want a json schema", req.ResponseFormat)
		}
		props, _ := req.ResponseFormat.JSONSchema["properties"].(map[string]any)
		if _, ok := props["changed"]; ok {
			t.Fatalf("first-time naming schema = %#v, want no changed flag", props)
		}
		checkNameProperty(t, props)
		if !requiredFieldsAre(req.ResponseFormat.JSONSchema, "name") {
			t.Fatalf("required = %#v, want name", req.ResponseFormat.JSONSchema["required"])
		}
		return llm.Response{Message: llm.Assistant(`{"name":"Fresh Title"}`)}
	})
	client := llm.NewClient()
	client.Register(adapter)

	got, err := nameSession(context.Background(), client, NewOpenAIProfile("gpt-5.2"), sessionNameSourceCompaction, "[CONTEXT SUMMARY] fresh work", "", noNamerSleep)
	if err != nil {
		t.Fatalf("nameSession: %v", err)
	}
	if got.Unchanged {
		t.Fatal("Unchanged = true, want the first title applied")
	}
	if got.Name != "Fresh Title" {
		t.Fatalf("Name = %q, want Fresh Title", got.Name)
	}
}

// TestApplySessionNameResult_UnchangedKeepsTitleAndSkipsEffects pins the
// apply-side half of preserve-by-default: an unchanged result leaves the
// naming state alone, emits no name-changed event, and triggers no autosave.
func TestApplySessionNameResult_UnchangedKeepsTitleAndSkipsEffects(t *testing.T) {
	t.Parallel()
	fs := &metaWriteCountingFS{Fs: afero.NewMemMapFs()}
	sess := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), testOnly: testConfig{metaFS: fs}}))
	seededAt := seedNamingState(sess, "Fix Parser Crashes", sessionNameSourcePrompt)
	drainPendingEvents(sess)
	fs.resetWrites()

	if err := sess.applySessionNameResult(sessionNameResult{Unchanged: true, Source: sessionNameSourceCompaction}, ungatedFoldRevision); err != nil {
		t.Fatalf("applySessionNameResult: %v", err)
	}

	sess.mu.Lock()
	value, source, updated := sess.naming.value, sess.naming.source, sess.naming.updated
	sess.mu.Unlock()
	if value != "Fix Parser Crashes" || source != sessionNameSourcePrompt {
		t.Fatalf("naming = %q/%q, want the seeded title and source untouched", value, source)
	}
	if !updated.Equal(seededAt) {
		t.Fatalf("naming updated = %v, want %v", updated, seededAt)
	}
	if got := len(sessionNameChangedEvents(drainPendingEvents(sess))); got != 0 {
		t.Fatalf("session name changed events = %d, want 0", got)
	}
	if got := fs.writeCount(); got != 0 {
		t.Fatalf("metadata writes = %d, want 0 autosaves", got)
	}

	// The publication and closing gates run before the no-op, exactly as they
	// run before a rename.
	sess.mu.Lock()
	sess.newestPublishedFoldRevision = 5
	sess.mu.Unlock()
	if err := sess.applySessionNameResult(sessionNameResult{Unchanged: true, Source: sessionNameSourceCompaction}, 4); err != nil {
		t.Fatalf("stale unchanged applySessionNameResult: %v", err)
	}
	sess.mu.Lock()
	sess.closing = true
	sess.mu.Unlock()
	if err := sess.applySessionNameResult(sessionNameResult{Unchanged: true, Source: sessionNameSourceCompaction}, ungatedFoldRevision); !errors.Is(err, context.Canceled) {
		t.Fatalf("closing unchanged error = %v, want context.Canceled", err)
	}
	if got := len(sessionNameChangedEvents(drainPendingEvents(sess))); got != 0 {
		t.Fatalf("gated unchanged name changed events = %d, want 0", got)
	}
	if got := fs.writeCount(); got != 0 {
		t.Fatalf("gated unchanged metadata writes = %d, want 0", got)
	}
	if got := sess.currentSessionName(); got != "Fix Parser Crashes" {
		t.Fatalf("Name after gated unchanged applies = %q, want the seeded title", got)
	}
}

// TestApplySessionNameResult_ChangedUpdatesTitlePersistsAndGates pins the
// changed-goal path end to end: a genuine replacement updates the naming
// state, autosaves before emitting the event, and honors the fold-publication
// staleness gate.
func TestApplySessionNameResult_ChangedUpdatesTitlePersistsAndGates(t *testing.T) {
	t.Parallel()
	fs := &metaWriteCountingFS{Fs: afero.NewMemMapFs()}
	dir := realTempDirForTest(t)
	cfg := SessionConfig{StateDir: dir, testOnly: testConfig{metaFS: fs}}
	cfg.spawn.descendantEvent = func(ev events.SessionEvent) {
		if changed, ok := ev.Data.(events.SessionNameChangedData); ok {
			meta, err := schema.LoadSessionMetaWithFS(fs, dir, ev.SessionID)
			if err != nil || meta.Name != changed.Name {
				t.Errorf("name at notification = %q, %v; want %q", meta.Name, err, changed.Name)
			}
		}
	}
	sess := newSession(t, withConfig(cfg))
	seedNamingState(sess, "Old Title", sessionNameSourcePrompt)
	drainPendingEvents(sess)
	fs.resetWrites()

	if err := sess.applySessionNameResult(sessionNameResult{Name: "New Overarching Goal", Source: sessionNameSourceCompaction}, ungatedFoldRevision); err != nil {
		t.Fatalf("applySessionNameResult: %v", err)
	}
	if got := sess.Meta().Name; got != "New Overarching Goal" {
		t.Fatalf("Name = %q, want New Overarching Goal", got)
	}
	if got := sess.Meta().NameSource; got != sessionNameSourceCompaction {
		t.Fatalf("NameSource = %q, want compaction", got)
	}
	changed := sessionNameChangedEvents(drainPendingEvents(sess))
	if len(changed) != 1 || changed[0].Name != "New Overarching Goal" {
		t.Fatalf("name changed events = %#v, want one New Overarching Goal", changed)
	}
	if fs.writeCount() == 0 {
		t.Fatal("metadata writes = 0, want the changed title autosaved")
	}

	// A naming attempt launched for an older fold must not overwrite a newer
	// publication's title.
	sess.mu.Lock()
	sess.newestPublishedFoldRevision = 7
	sess.mu.Unlock()
	fs.resetWrites()
	if err := sess.applySessionNameResult(sessionNameResult{Name: "Stale Fold Title", Source: sessionNameSourceCompaction}, 6); err != nil {
		t.Fatalf("stale applySessionNameResult: %v", err)
	}
	if got := sess.Meta().Name; got != "New Overarching Goal" {
		t.Fatalf("Name after stale fold = %q, want New Overarching Goal", got)
	}
	if got := len(sessionNameChangedEvents(drainPendingEvents(sess))); got != 0 {
		t.Fatalf("stale fold name changed events = %d, want 0", got)
	}
	if got := fs.writeCount(); got != 0 {
		t.Fatalf("stale fold metadata writes = %d, want 0", got)
	}
}

// TestNameSessionFromText_UserSetTitleImmutable pins that a user-set title is
// never re-derived by compaction naming.
func TestNameSessionFromText_UserSetTitleImmutable(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		t.Error("namer called for a user-set title")
		return llm.Response{Message: llm.Assistant(`{"changed":true,"name":"Overwritten"}`)}
	})
	client := llm.NewClient()
	client.Register(adapter)
	sess := newSession(t, withClient(client), withConfig(SessionConfig{StateDir: t.TempDir()}))
	seedNamingState(sess, "User Chosen Title", sessionNameSourceUser)

	if err := sess.nameSessionFromText(context.Background(), sessionNameSourceCompaction, "[CONTEXT SUMMARY] unrelated work"); err != nil {
		t.Fatalf("nameSessionFromText: %v", err)
	}
	if got := sess.Meta().Name; got != "User Chosen Title" {
		t.Fatalf("Name = %q, want the user-set title", got)
	}
}

// metaWriteCountingFS counts filesystem opens that can write. It makes "no
// autosave" observable without inspecting timing or log output.
type metaWriteCountingFS struct {
	afero.Fs
	mu     sync.Mutex
	writes int
}

func (fs *metaWriteCountingFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE) != 0 {
		fs.mu.Lock()
		fs.writes++
		fs.mu.Unlock()
	}
	return fs.Fs.OpenFile(name, flag, perm)
}

func (fs *metaWriteCountingFS) writeCount() int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.writes
}

func (fs *metaWriteCountingFS) resetWrites() {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.writes = 0
}

func seedNamingState(sess *Session, value, source string) time.Time {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	sess.naming.value = value
	sess.naming.source = source
	sess.naming.updated = sess.sclock().Now().UTC()
	sess.naming.set = true
	return sess.naming.updated
}

func requiredFieldsAre(schema map[string]any, want ...string) bool {
	return slices.Equal(toStringSlice(schema["required"]), want)
}

func sessionNameChangedEvents(evs []events.SessionEvent) []events.SessionNameChangedData {
	var changed []events.SessionNameChangedData
	for _, ev := range evs {
		if data, ok := ev.Data.(events.SessionNameChangedData); ok {
			changed = append(changed, data)
		}
	}
	return changed
}

// A session that already has a title only accepts a compaction-derived name, and
// only when the title it holds was itself derived from the prompt or from a
// compaction; a user-chosen title is never replaced.
func TestShouldApplySessionNameLockedPrecedence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		value, source string
		incoming      string
		want          bool
	}{
		{"untitled accepts a prompt name", "", "", sessionNameSourcePrompt, true},
		{"untitled accepts a compaction name", "", "", sessionNameSourceCompaction, true},
		{"prompt title accepts a compaction name", "named", sessionNameSourcePrompt, sessionNameSourceCompaction, true},
		{"compaction title accepts a compaction name", "named", sessionNameSourceCompaction, sessionNameSourceCompaction, true},
		{"prompt title keeps against a prompt name", "named", sessionNameSourcePrompt, sessionNameSourcePrompt, false},
		{"user title keeps against a prompt name", "named", sessionNameSourceUser, sessionNameSourcePrompt, false},
		{"user title keeps against a compaction name", "named", sessionNameSourceUser, sessionNameSourceCompaction, false},
		{"user title keeps against an unknown source", "named", sessionNameSourceUser, "unknown", false},
	} {
		s := &Session{}
		s.naming.value, s.naming.source = tc.value, tc.source
		if got := s.naming.acceptsSource(tc.incoming); got != tc.want {
			t.Errorf("%s: acceptsSource = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A late name result never replaces a user-chosen title, whatever its source.
func TestApplySessionNameResultKeepsAUserTitle(t *testing.T) {
	t.Parallel()
	s := &Session{}
	s.naming.value, s.naming.source = "manual", sessionNameSourceUser
	for _, source := range []string{sessionNameSourceCompaction, sessionNameSourcePrompt} {
		if err := s.applySessionNameResult(sessionNameResult{Name: "late", Source: source}, ungatedFoldRevision); err != nil {
			t.Fatalf("applySessionNameResult(%s): %v", source, err)
		}
	}
	if s.naming.value != "manual" || s.naming.source != sessionNameSourceUser {
		t.Fatalf("naming = %q from %q, want the user title kept", s.naming.value, s.naming.source)
	}
}

// TestSessionNameOwnerKeepsUserRenameBeforeGeneratedResults pins precedence on
// the naming state: once a user rename has landed, a pending prompt or
// compaction result offered afterward is refused and the user title remains.
func TestSessionNameOwnerKeepsUserRenameBeforeGeneratedResults(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 29, 7, 0, 0, 0, time.UTC)
	var n sessionName
	if !n.acceptsSource(sessionNameSourcePrompt) || !n.acceptsSource(sessionNameSourceCompaction) {
		t.Fatal("untitled naming state must accept both generated sources")
	}
	n.applyUser("User Chosen Title", now)
	for _, source := range []string{sessionNameSourcePrompt, sessionNameSourceCompaction} {
		if n.acceptsSource(source) {
			t.Fatalf("user rename must refuse a later %s result", source)
		}
	}
	if n.value != "User Chosen Title" || n.source != sessionNameSourceUser || !n.set || !n.updated.Equal(now) {
		t.Fatalf("naming state = %q from %q set=%v updated=%v, want the user rename", n.value, n.source, n.set, n.updated)
	}
}

// TestSessionNameOwnerDropsGeneratedResultForNewerCompaction pins the complete
// generated-name acceptance decision: source precedence and the fold
// publication staleness gate apply together at completion.
func TestSessionNameOwnerDropsGeneratedResultForNewerCompaction(t *testing.T) {
	t.Parallel()
	var n sessionName
	now := time.Date(2026, 12, 29, 7, 0, 0, 0, time.UTC)
	n.applyGenerated(sessionNameResult{Name: "Prompt Title", Source: sessionNameSourcePrompt}, now)
	if !n.acceptsGeneratedName(sessionNameSourceCompaction, 5, 5) {
		t.Fatal("current prompt title must accept the newest compaction refresh")
	}
	if n.acceptsGeneratedName(sessionNameSourceCompaction, 4, 5) {
		t.Fatal("result from an older fold must be dropped after a newer compaction published")
	}
	if n.acceptsGeneratedName(sessionNameSourcePrompt, ungatedFoldRevision, 5) {
		t.Fatal("ungated result must still obey prompt-over-prompt precedence")
	}
	if !n.acceptsGeneratedName(sessionNameSourceCompaction, ungatedFoldRevision, 5) {
		t.Fatal("ungated compaction refresh must pass the revision check when precedence allows it")
	}
	n.applyUser("User Chosen Title", now)
	if n.acceptsGeneratedName(sessionNameSourceCompaction, 5, 5) {
		t.Fatal("user rename must reject even the newest compaction refresh")
	}
	if n.acceptsGeneratedName(sessionNameSourcePrompt, ungatedFoldRevision, 5) {
		t.Fatal("user rename must reject an ungated prompt result")
	}
}

// TestSessionNameOwnerTracksPendingAttemptsAndQuota pins the pending-attempt
// bookkeeping and quota-exhaustion latch the Session consults at launch and
// failure-completion points.
func TestSessionNameOwnerTracksPendingAttemptsAndQuota(t *testing.T) {
	t.Parallel()
	var n sessionName
	if !n.beginPromptAttempt() {
		t.Fatal("untitled naming state must accept an initial prompt attempt")
	}
	if n.beginPromptAttempt() {
		t.Fatal("in-flight prompt attempt must refuse another")
	}
	if n.pending != 1 || !n.promptPending || !n.hasPendingAttempt() {
		t.Fatalf("pending state = %d promptPending=%v, want one in-flight attempt", n.pending, n.promptPending)
	}
	n.endAttempt()
	if n.pending != 0 || n.hasPendingAttempt() {
		t.Fatalf("pending = %d after finish, want none registered", n.pending)
	}
	n.clearPromptPendingAfterAttempt(errors.New("naming failed"))
	if n.promptPending {
		t.Fatal("failed prompt attempt left promptPending set")
	}
	if !n.quotaAllowsAttempt() || !n.suppressQuotaExhausted() || n.suppressQuotaExhausted() || n.quotaAllowsAttempt() {
		t.Fatal("quota latch did not suppress once and stay latched")
	}
	n.clearQuotaSuppression()
	if !n.quotaAllowsAttempt() {
		t.Fatal("cleared quota latch still refused attempts")
	}
}

// A compaction turn with no text, or one that lands on a user-titled session,
// is not named and returns no error.
func TestNameSessionFromCompactionTurnSkipsTurnsItCannotName(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if err := s.nameSessionFromCompactionTurn(context.Background(), schema.NewTurn(schema.TurnSummary, llm.User(" "))); err != nil {
		t.Fatalf("empty summary: %v", err)
	}
	s.naming.value, s.naming.source = "manual", sessionNameSourceUser
	if err := s.nameSessionFromCompactionTurn(context.Background(), schema.NewTurn(schema.TurnSummary, llm.User("summary"))); err != nil {
		t.Fatalf("user-titled session: %v", err)
	}
	if s.naming.value != "manual" {
		t.Fatalf("title = %q, want the user title kept", s.naming.value)
	}
}

// A provider failure while naming is returned to the caller as the provider's
// error.
func TestNameSessionFromTextReturnsTheProviderFailure(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{
		Provider:  "openai",
		Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("unused") },
		FaultResponder: func(llm.Request) error {
			return llm.ErrorFromHTTPStatus("openai", 400, "bad request", nil, nil)
		},
	})
	s := &Session{stateDir: t.TempDir(), id: "failure", client: client, profile: WithCheapModel(NewOpenAIProfile("main"), "cheap")}
	s.cfg.LLMSleep = func(context.Context, time.Duration) error { return nil }
	s.cfg.testOnly.namerClient = client
	err := s.nameSessionFromText(context.Background(), sessionNameSourcePrompt, "fail")
	if _, ok := errors.AsType[llm.Error](err); !ok {
		t.Fatalf("nameSessionFromText error = %v, want the provider's llm.Error", err)
	}
	if s.naming.value != "" {
		t.Fatalf("title = %q after a failed naming, want none", s.naming.value)
	}
}

// A closing session starts no naming work for a compaction turn; an open one
// names the session from it.
func TestLaunchCompactionNamerStartsNothingWhileClosing(t *testing.T) {
	t.Parallel()
	summary := schema.NewTurn(schema.TurnSummary, llm.User("summary"))
	for _, tc := range []struct {
		name    string
		closing bool
		want    int32
	}{
		{"open", false, 1},
		{"closing", true, 0},
	} {
		s := &Session{stateDir: t.TempDir(), profile: WithCheapModel(NewOpenAIProfile("main"), "cheap"), closing: tc.closing}
		var named atomic.Int32
		s.nameSessionFromTextFunc = func(context.Context, string, string) error { named.Add(1); return nil }
		s.launchCompactionNamer(context.Background(), summary)
		s.sendersWG.Wait()
		if got := named.Load(); got != tc.want {
			t.Errorf("%s: naming ran %d times, want %d", tc.name, got, tc.want)
		}
	}
}
