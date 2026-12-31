package contextmgr

import (
	"context"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// testEstimateTokens runs the manager's history estimate with the package's
// standard test profile, so these arithmetic tests exercise the same resolved
// rule the compaction paths use.
func testEstimateTokens(t *testing.T, turns []schema.Turn) int {
	t.Helper()
	return NewManager(testProfile("openai", "gpt-5.2", 1_000_000), nil, newAuxCaller(nil)).estimateTokens(turns)
}

// testEstimateUsedTokens runs the manager's used-token accounting with the same
// standard profile.
func testEstimateUsedTokens(t *testing.T, lastTokens, measuredLen int, history []schema.Turn, sysPromptChars int) int {
	t.Helper()
	return NewManager(testProfile("openai", "gpt-5.2", 1_000_000), nil, newAuxCaller(nil)).estimateUsedTokens(lastTokens, measuredLen, "", history, sysPromptChars)
}

// TestEstimateTokens_PricesChatThinkingLikeRequestAssembly: chat bills replay, reasoning = false none.
func TestEstimateTokens_PricesChatThinkingLikeRequestAssembly(t *testing.T) {
	t.Parallel()
	reasoning := true
	chat := provider.FromResolved(registry.Resolved{
		Instance: "gw", ModelID: "m", Protocol: registry.ProtocolOpenAIChat,
		Caps: registry.Caps{Reasoning: &reasoning},
	}, nil)
	cm := NewManager(chat, nil, newAuxCaller(nil))
	const text = 4000
	assistant := func(thinking llm.ContentPart) []schema.Turn {
		return []schema.Turn{schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			thinking, {Kind: llm.ContentText, Text: "answer"},
		}})}
	}
	plain := assistant(llm.ContentPart{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: strings.Repeat("t", text)}})
	without := []schema.Turn{schema.NewTurn(schema.TurnAssistant, llm.Assistant("answer"))}
	if with, bare := cm.estimateTokens(plain), cm.estimateTokens(without); with != bare+text/4 {
		t.Fatalf("chat compaction estimate = %d, want %d: request assembly replays the reasoning", with, bare+text/4)
	}
	off := false
	disabled := NewManager(provider.FromResolved(registry.Resolved{Protocol: registry.ProtocolOpenAIChat, Caps: registry.Caps{Reasoning: &off}}, nil), nil, newAuxCaller(nil))
	if with, bare := disabled.estimateTokens(plain), cm.estimateTokens(without); with != bare {
		t.Fatalf("reasoning=false compaction estimate = %d, want %d: the row drops the part", with, bare)
	}
	signed := assistant(llm.ContentPart{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{
		EncryptedContent: `[{"type":"reasoning.text","text":"","signature":"sig"}]`,
		Text:             strings.Repeat("t", text),
	}})
	if withSigned, unsigned := cm.estimateTokens(signed), cm.estimateTokens(plain); withSigned <= unsigned {
		t.Fatalf("signed reasoning estimate = %d, want more than %d: the builder serializes the text", withSigned, unsigned)
	}
}

func TestEstimateTokens_EmptyHistory(t *testing.T) {
	got := testEstimateTokens(t, nil)
	if got != 0 {
		t.Fatalf("EstimateTokens(nil) = %d, want 0", got)
	}
	got = testEstimateTokens(t, []schema.Turn{})
	if got != 0 {
		t.Fatalf("EstimateTokens([]) = %d, want 0", got)
	}
}

func TestEstimateTokens_SingleUserTurn(t *testing.T) {
	text := "Hello, world! This is a test message."
	turns := []schema.Turn{{Kind: schema.TurnUserInput, Message: llm.User(text)}}
	got := testEstimateTokens(t, turns)
	want := len(text) / 4
	if got != want {
		t.Fatalf("EstimateTokens = %d, want %d (len=%d)", got, want, len(text))
	}
}

func TestEstimateTokens_WithToolResults(t *testing.T) {
	content := "file contents here with lots of text"
	turns := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("read a file")},
		{Kind: schema.TurnTool, Message: llm.ToolResultNamed("c1", "read_file", content, false)},
	}
	got := testEstimateTokens(t, turns)
	// messageCharCount counts: message.ToolCallID + part.ToolCallID + part.Name + content
	// Message-level ToolCallID = "c1" (2), part ToolCallID = "c1" (2), part Name = "read_file" (9), content (36)
	// User text = "read a file" (11)
	// Total = 11 + 2 + 2 + 9 + 36 = 60, /4 = 15
	want := 15
	if got != want {
		t.Fatalf("EstimateTokens = %d, want %d", got, want)
	}
}

func TestEstimateTokens_WithThinking(t *testing.T) {
	turns := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "let me think about this carefully"}},
				{Kind: llm.ContentText, Text: "answer"},
			},
		}},
	}
	got := testEstimateTokens(t, turns)
	// A thinking part with no replay metadata (no signature, no encrypted
	// content) is display-only — the adapter never re-sends it — so it must not
	// be billed to the context estimate (issue #653). Only the answer counts.
	want := len("answer") / 4
	if got != want {
		t.Fatalf("EstimateTokens = %d, want %d", got, want)
	}

	// Thinking the adapter will replay is billed. The signature-bearing block is
	// a shape only the Anthropic adapter emits (anthropic/request.go: the text
	// plus the signature), so it is billed against an Anthropic target; the
	// OpenAI Responses target this profile resolves to emits no signature-only
	// part at all (responses/input.go), so only the answer counts there.
	replayable := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "let me think about this carefully", Signature: "crypto-sig"}},
				{Kind: llm.ContentText, Text: "answer"},
			},
		}},
	}
	totalChars := len("let me think about this carefully") + len("crypto-sig") + len("answer")
	anthropic := NewManager(provider.FromResolved(registry.Resolved{Instance: "anthropic", Protocol: registry.ProtocolAnthropic}, nil), nil, newAuxCaller(nil))
	if got := anthropic.estimateTokens(replayable); got != totalChars/4 {
		t.Fatalf("anthropic EstimateTokens = %d, want %d: the adapter emits text and signature", got, totalChars/4)
	}
	if got := testEstimateTokens(t, replayable); got != len("answer")/4 {
		t.Fatalf("responses EstimateTokens = %d, want %d: a signature-only part never rides", got, len("answer")/4)
	}
}

// History accounting follows the resolved row rather than a provider name: an
// Anthropic row's adapter replays an unsigned thinking block, so its text must
// be billed; a Responses row keeps that text for display only, so it must not.
// Billing neither (the state before this) under-reported pressure and let
// compaction defer past the window an oversized request would cross.
func TestEstimateTokens_BillsUnsignedThinkingByResolvedProtocol(t *testing.T) {
	const text = 400 // chars → 100 tokens
	history := []schema.Turn{{Kind: schema.TurnAssistant, Message: llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{
			{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: strings.Repeat("t", text)}},
		},
	}}}

	anthropic := NewManager(provider.FromResolved(registry.Resolved{Instance: "anthropic", Protocol: registry.ProtocolAnthropic}, nil), nil, newAuxCaller(nil))
	if got, want := anthropic.estimateTokens(history), text/4; got != want {
		t.Fatalf("anthropic history = %d, want %d: the adapter replays the unsigned thinking block", got, want)
	}
	responses := NewManager(provider.FromResolved(registry.Resolved{Instance: "openai", Protocol: registry.ProtocolOpenAIResponses}, nil), nil, newAuxCaller(nil))
	if got := responses.estimateTokens(history); got != 0 {
		t.Fatalf("responses history = %d, want 0: the adapter keeps raw reasoning text for display only", got)
	}
}

func TestEstimateTokens_ImageDataDoesNotScaleWithByteLength(t *testing.T) {
	turnsWithImage := func(size int) []schema.Turn {
		return []schema.Turn{{Kind: schema.TurnUserInput, Message: llm.Message{
			Role: llm.RoleUser,
			Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: "describe this image"},
				{Kind: llm.ContentImage, Image: &llm.ImageData{
					Data:      make([]byte, size),
					MediaType: "image/png",
				}},
			},
		}}}
	}

	small := testEstimateTokens(t, turnsWithImage(1))
	large := testEstimateTokens(t, turnsWithImage(1_500_000))

	if large != small {
		t.Fatalf("EstimateTokens scaled with raw image bytes: small=%d large=%d", small, large)
	}
	if large > 1_000 {
		t.Fatalf("EstimateTokens counted raw image payload: got %d", large)
	}
}

// A measurement belongs to the profile that produced it: a SetProfile that lands
// while a request is in flight invalidates the measurement that request belonged
// to, so recording it afterwards must not attribute one model's count to another.
func TestRecordInputTokensForRejectsAStaleAnsweringProfile(t *testing.T) {
	live := provider.FromResolved(registry.Resolved{Instance: "openai", ModelID: "gpt-5.2", Protocol: registry.ProtocolOpenAIResponses}, nil)
	previous := provider.FromResolved(registry.Resolved{Instance: "anthropic", ModelID: "claude-opus-5", Protocol: registry.ProtocolAnthropic}, nil)
	cm := NewManager(live, nil, newAuxCaller(nil))

	if !cm.RecordInputTokensFor(live, 321, 7, "") {
		t.Fatal("the live profile's own measurement was refused")
	}
	if got := cm.LastInputTokens(); got != 321 {
		t.Fatalf("LastInputTokens = %d, want 321", got)
	}
	if cm.RecordInputTokensFor(previous, 999, 9, "") {
		t.Fatal("a measurement from a profile the manager no longer holds was accepted")
	}
	if got := cm.LastInputTokens(); got != 321 {
		t.Fatalf("LastInputTokens = %d after the stale write, want the live measurement 321", got)
	}
}

// The estimate readers must stay total without a profile: a Manager built with
// none (NewManager(nil, ...), as the session-log strategy tests do) has no window
// and no resolved row to read, which is "unknown", not a crash. These paths were
// pure and total before the profile-aware accounting.
func TestContextManager_NilProfileEstimatesStayTotal(t *testing.T) {
	cm := NewManager(nil, nil, newAuxCaller(nil))
	const text = "hello from a manager with no profile"
	history := []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User(text))}

	if usage := cm.EstimateUsage(history, 0); usage != (schema.ContextMetrics{}) {
		t.Fatalf("EstimateUsage with no profile = %+v, want the zero metrics: no window is known", usage)
	}
	if got := cm.EstimatePressure(history, 0); got != 0 {
		t.Fatalf("EstimatePressure with no profile = %v, want 0: no window is known", got)
	}
	messages := []llm.Message{llm.User(text)}
	if got, want := cm.estimateTokens(history), llm.EstimateMessagesInputTokens(messages).Tokens; got != want {
		t.Fatalf("estimateTokens with no profile = %d, want the targetless estimate %d", got, want)
	}
}

func TestContextManager_SetProfileInvalidatesMeasurementsOnlyWhenTargetChanges(t *testing.T) {
	profile := testProfile("openai", "gpt-5.2", 0)
	resolved := profile.Resolved()

	t.Run("same target", func(t *testing.T) {
		cm := NewManager(profile, nil, newAuxCaller(nil))
		cm.RecordInputTokens(321, 7, "")
		cm.SetProfile(profile.WithResolved(resolved))
		if got := cm.LastInputTokens(); got != 321 {
			t.Fatalf("LastInputTokens = %d, want retained measurement 321", got)
		}
		if got := cm.historyLenAtMeasure; got != 7 {
			t.Fatalf("historyLenAtMeasure = %d, want retained measurement length 7", got)
		}
	})

	// Reasoning is the estimator's predicate, not the raw capability: a row that
	// never stated it bills exactly as one that states it permits, so the
	// measurement stands for that refresh -- and is cleared when the row disables
	// reasoning, because then the adapter drops the thinking text the count
	// included.
	t.Run("reasoning metadata refresh", func(t *testing.T) {
		silent := registry.Resolved{Instance: "openai", ModelID: "test", Protocol: registry.ProtocolOpenAIChat}
		permits := silent
		permits.Caps.Reasoning = new(true)
		disabled := silent
		disabled.Caps.Reasoning = new(false)

		cm := NewManager(provider.FromResolved(silent, nil), nil, newAuxCaller(nil))
		cm.RecordInputTokens(321, 7, "")
		cm.SetProfile(provider.FromResolved(permits, nil))
		if got := cm.LastInputTokens(); got != 321 {
			t.Fatalf("silent -> explicit true: LastInputTokens = %d, want retained measurement 321", got)
		}
		cm.SetProfile(provider.FromResolved(disabled, nil))
		if got := cm.LastInputTokens(); got != 0 {
			t.Fatalf("silent -> explicit false: LastInputTokens = %d, want the measurement cleared", got)
		}
	})

	for _, tc := range []struct {
		name   string
		mutate func(*registry.Resolved)
	}{
		{name: "instance", mutate: func(res *registry.Resolved) { res.Instance = "other" }},
		{name: "model", mutate: func(res *registry.Resolved) { res.ModelID = "other-model" }},
		{name: "protocol", mutate: func(res *registry.Resolved) { res.Protocol = registry.ProtocolAnthropic }},
		{name: "surface", mutate: func(res *registry.Resolved) { res.Surface = registry.SurfaceAnthropic }},
		{name: "model family", mutate: func(res *registry.Resolved) { res.Model.Family = "claude" }},
		{name: "thinking as text", mutate: func(res *registry.Resolved) { res.Caps.ThinkingAsText = new(true) }},
		{name: "reasoning", mutate: func(res *registry.Resolved) { res.Caps.Reasoning = new(false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cm := NewManager(profile, nil, newAuxCaller(nil))
			cm.RecordInputTokens(321, 7, "")
			next := resolved
			tc.mutate(&next)
			cm.SetProfile(provider.FromResolved(next, nil))
			if got := cm.LastInputTokens(); got != 0 {
				t.Fatalf("LastInputTokens = %d after target change, want 0", got)
			}
			if got := cm.historyLenAtMeasure; got != 0 {
				t.Fatalf("historyLenAtMeasure = %d after target change, want 0", got)
			}
		})
	}
}

// Token-based pressure: Manager should use actual InputTokens from API
// responses for pressure calculation instead of relying solely on char/4.
func TestContextManager_UsesLastInputTokensForPressure(t *testing.T) {
	profile := testProfile("openai", "test", 1000)
	cm := NewManager(profile, nil, newAuxCaller(nil))

	// Record that the last API response reported 550 input tokens for a 10-turn history.
	cm.RecordInputTokens(550, 10, "")

	// Add 2 new turns since the measurement (~20 chars = ~5 tokens).
	history := make([]schema.Turn, 12)
	for i := range 10 {
		history[i] = schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("x")}
	}
	history[10] = schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant(strings.Repeat("y", 20))}
	history[11] = schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant(strings.Repeat("z", 20))}

	// Pressure should be based on: 550 (known) + ~10 (new turns) = ~560 tokens
	// Not char/4 of entire history which would be much less.
	pressure := cm.estimatePressure(history, 0)

	// With 1000 token window, pressure should be ~0.56 (not the ~0.03 from char/4).
	if pressure < 0.5 {
		t.Fatalf("pressure should use lastInputTokens, got %.2f (expected ~0.56)", pressure)
	}
}

func TestContextManager_EstimateUsageReportsRemainingWindow(t *testing.T) {
	profile := testProfile("openai", "test", 1000)
	cm := NewManager(profile, nil, newAuxCaller(nil))
	cm.RecordInputTokens(550, 10, "")

	history := make([]schema.Turn, 11)
	history[10] = schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant(strings.Repeat("y", 40))}

	got := cm.EstimateUsage(history, 0)
	if got.Used != 560 || got.Window != 1000 || got.Remaining != 440 {
		t.Fatalf("EstimateUsage = %+v, want used=560 window=1000 remaining=440", got)
	}
}

// A usage or pressure reading pairs one profile's window with the same
// profile's token accounting. SetProfile runs on a model switch; a swap landing
// between the window read and the token estimate would otherwise blend one
// model's window with another model's rules. The invariant under a concurrent
// swap is that every result equals one of the two single-profile outcomes and
// never a blend of both.
func TestContextManager_UsageEstimatePairsOneProfilesWindow(t *testing.T) {
	openai := testProfile("openai", "gpt-5.2", 1_000_000)
	anthropic := testProfile("anthropic", "claude-opus-4-6", 200_000)

	// A long history widens the window between the estimator's profile reads,
	// and replayable thinking text makes the two profiles' accounting differ.
	history := thinkingHeavyHistory()

	cm := NewManager(openai, nil, newAuxCaller(nil))
	wantOpenAI := NewManager(openai, nil, newAuxCaller(nil)).EstimateUsage(history, 0)
	wantAnthropic := NewManager(anthropic, nil, newAuxCaller(nil)).EstimateUsage(history, 0)
	if wantOpenAI == wantAnthropic {
		t.Fatalf("degenerate fixture: both profiles estimate %+v", wantOpenAI)
	}
	wantOpenAIPressure := float64(wantOpenAI.Used) / float64(wantOpenAI.Window)
	wantAnthropicPressure := float64(wantAnthropic.Used) / float64(wantAnthropic.Window)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if i%2 == 0 {
				cm.SetProfile(anthropic)
			} else {
				cm.SetProfile(openai)
			}
		}
	})

	for range 200 {
		got := cm.EstimateUsage(history, 0)
		if got != wantOpenAI && got != wantAnthropic {
			close(stop)
			wg.Wait()
			t.Fatalf("EstimateUsage = %+v, want %+v or %+v: the window and the estimate must come from one profile snapshot", got, wantOpenAI, wantAnthropic)
		}
		gotPressure := cm.Pressure(history, 0)
		if gotPressure != wantOpenAIPressure && gotPressure != wantAnthropicPressure {
			close(stop)
			wg.Wait()
			t.Fatalf("Pressure = %v, want %v or %v: the window and the estimate must come from one profile snapshot", gotPressure, wantOpenAIPressure, wantAnthropicPressure)
		}
	}
	close(stop)
	wg.Wait()
}

func TestContextManager_FallsBackToCharHeuristicWithoutMeasurement(t *testing.T) {
	profile := testProfile("openai", "test", 1000)
	cm := NewManager(profile, nil, newAuxCaller(nil))

	// No RecordInputTokens called — should fall back to char/4.
	history := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Assistant(strings.Repeat("x", 400))},
	}

	pressure := cm.estimatePressure(history, 0)

	// 400 chars / 4 = 100 tokens, 100/1000 = 0.10
	if pressure < 0.09 || pressure > 0.11 {
		t.Fatalf("expected pressure ~0.10 from char/4 fallback, got %.2f", pressure)
	}
}

func TestPressure_ReturnsEstimate(t *testing.T) {
	profile := testProfile("openai", "test", 1000)
	cm := NewManager(profile, nil, newAuxCaller(nil))

	history := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Assistant(strings.Repeat("x", 400))},
	}

	p := cm.Pressure(history, 0)
	// 400 chars / 4 = 100 tokens, 100/1000 = 0.10
	if p < 0.09 || p > 0.11 {
		t.Fatalf("Pressure() = %.2f, want ~0.10", p)
	}
}

func TestPressure_ZeroContextWindow(t *testing.T) {
	profile := &provider.Profile{} // zero value reports ContextWindowSize() == 0: unknown
	cm := NewManager(profile, nil, newAuxCaller(nil))

	p := cm.Pressure(nil, 0)
	if p != 0 {
		t.Fatalf("Pressure() = %.2f, want 0 with nothing in history", p)
	}
	// Unknown no longer means "no budget" (issue #4564): with history present,
	// the same zero-window profile pressure-reads against the assumed default,
	// so the fraction is low but no longer pinned to 0.
	history := []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("token ", 4_000)))}
	if m := cm.EstimateUsage(history, 0); m.Window != AssumedContextWindow {
		t.Fatalf("EstimateUsage window = %d, want the assumed %d", m.Window, AssumedContextWindow)
	}
	p = cm.Pressure(history, 0)
	if p <= 0 || p >= 1 {
		t.Fatalf("Pressure() = %v, want a fraction of the assumed window", p)
	}
}

func TestContextManager_SetProfile_UpdatesContextWindow(t *testing.T) {
	// Start with a 200K profile, then update the same target to 1M. Pressure
	// should retain that target's measurement and reflect the new window.
	smallProfile := testProfile("anthropic", "claude-opus-4-6", 200_000)
	cm := NewManager(smallProfile, nil, newAuxCaller(nil))

	// Record 100K tokens.
	cm.RecordInputTokens(100_000, 5, "")
	history := make([]schema.Turn, 5)
	for i := range history {
		history[i] = schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("x")}
	}

	// With 200K window: pressure ≈ 100K/200K = 0.50
	p1 := cm.estimatePressure(history, 0)
	if p1 < 0.45 || p1 > 0.55 {
		t.Fatalf("pressure before SetProfile = %.2f, expected ~0.50", p1)
	}

	// Apply a 1M window override without changing the target identity.
	bigProfile := withContextWindow(smallProfile, 1_000_000)
	cm.SetProfile(bigProfile)

	// With 1M window: pressure ≈ 100K/1M = 0.10
	p2 := cm.estimatePressure(history, 0)
	if p2 < 0.08 || p2 > 0.12 {
		t.Fatalf("pressure after SetProfile = %.2f, expected ~0.10", p2)
	}
}

// The API measurement belongs to the profile that produced it, and SetProfile
// swaps the profile and clears the measurement in one critical section. A
// pressure or usage reading must take that pair in one section too: reading the
// profile and the measurement separately can pair one model's window with
// another model's cleared measurement. The invariant under a concurrent swap is
// that every result is one of the three states a single critical section can
// produce — the starting profile with its measurement, or either profile with
// the measurement already cleared. The torn pair itself is not reproducible in
// a bounded run (the reads sit nanoseconds apart and Go's mutex barging keeps
// them together), so this pins the invariant the single-section snapshot
// guarantees rather than reproducing the blend.
func TestContextManager_UsageEstimateKeepsProfileAndMeasurementTogether(t *testing.T) {
	openai := testProfile("openai", "gpt-5.2", 1_000_000)
	anthropic := testProfile("anthropic", "claude-opus-4-6", 200_000)

	history := thinkingHeavyHistory()

	measured := func(prof *provider.Profile) schema.ContextMetrics {
		cm := NewManager(prof, nil, newAuxCaller(nil))
		cm.RecordInputTokens(500, 3, "")
		return cm.EstimateUsage(history, 0)
	}
	cleared := func(prof *provider.Profile) schema.ContextMetrics {
		return NewManager(prof, nil, newAuxCaller(nil)).EstimateUsage(history, 0)
	}
	wantMeasured := measured(openai)
	wantClearedOpenAI := cleared(openai)
	wantClearedAnthropic := cleared(anthropic)
	if wantMeasured == wantClearedOpenAI || wantMeasured == wantClearedAnthropic || wantClearedOpenAI == wantClearedAnthropic {
		t.Fatalf("degenerate fixture: outcomes collide: %+v %+v %+v", wantMeasured, wantClearedOpenAI, wantClearedAnthropic)
	}
	allowed := map[schema.ContextMetrics]bool{
		wantMeasured:         true,
		wantClearedOpenAI:    true,
		wantClearedAnthropic: true,
	}

	cm := NewManager(openai, nil, newAuxCaller(nil))
	cm.RecordInputTokens(500, 3, "")

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if i%2 == 0 {
				cm.SetProfile(anthropic)
			} else {
				cm.SetProfile(openai)
			}
		}
	})

	for range 200 {
		got := cm.EstimateUsage(history, 0)
		if !allowed[got] {
			close(stop)
			wg.Wait()
			t.Fatalf("EstimateUsage = %+v, want %+v, %+v or %+v: the profile and its measurement must come from one snapshot", got, wantMeasured, wantClearedOpenAI, wantClearedAnthropic)
		}
	}
	close(stop)
	wg.Wait()
}

// thinkingHeavyHistory is the shared input for the profile-read concurrency
// tests: a long history whose turns are replayable thinking text, so the two
// profiles' accounting differs across any window between their reads.
func thinkingHeavyHistory() []schema.Turn {
	history := make([]schema.Turn, 0, 3000)
	for range 3000 {
		history = append(history, schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "reasoning the anthropic adapter replays and the responses adapter does not"}},
			},
		}})
	}
	return history
}

// TestEstimateTokens_ForeignResponsesKeepsPlaintext is #6891's billing half:
// only the plaintext BuildBody sends bills, and pricing allocates nothing.
func TestEstimateTokens_ForeignResponsesKeepsPlaintext(t *testing.T) {
	item := func(blob string) []schema.Turn {
		return []schema.Turn{{Kind: schema.TurnAssistant, ResponseProvider: "openai-b", Message: llm.Message{Role: llm.RoleAssistant,
			Content: []llm.ContentPart{{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{EncryptedContent: blob,
				ResponsesContentParts: []llm.ResponsesReasoningPart{{Type: "reasoning_text", Text: strings.Repeat("t", 400)}}}}}}}}
	}
	plain, withBlob := item(""), item(strings.Repeat("z", 4_000))
	if got, want := testEstimateTokens(t, withBlob), testEstimateTokens(t, plain); got != want || got == 0 {
		t.Fatalf("foreign item with a 4KB blob bills %d, without it %d, want equal and nonzero", got, want)
	}
	res := pressureBenchmarkManager().currentProfile().Resolved()
	if allocs := testing.AllocsPerRun(20, func() { _ = estimateTokenPartsFor(res, withBlob) }); allocs != 0 {
		t.Fatalf("foreign Responses estimate allocates %.0f times per reading, want 0", allocs)
	}
	// A bare Text projection never reaches reasoningItem, so it bills nothing.
	if got := testEstimateTokens(t, []schema.Turn{{Kind: schema.TurnAssistant, ResponseProvider: "openai-b",
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{
			Text: strings.Repeat("t", 400)}}}}}}); got != 0 {
		t.Fatalf("bare Text foreign estimate = %d, want 0: the wire drops it", got)
	}
	// A row declaring reasoning = false builds no item, so the foreign plaintext
	// must not bill: pressure equals the same history without the thinking.
	off := false
	mgr := NewManager(provider.FromResolved(registry.Resolved{Instance: "openai", Protocol: registry.ProtocolOpenAIResponses,
		ModelID: "gpt-5.4", WireID: "gpt-5.4", Caps: registry.Caps{Reasoning: &off}}, nil), nil, newAuxCaller(nil))
	if got, want := mgr.estimateTokens(plain), mgr.estimateTokens(
		[]schema.Turn{{Kind: schema.TurnAssistant, ResponseProvider: "openai-b", Message: llm.Message{Role: llm.RoleAssistant}}}); got != want {
		t.Fatalf("reasoning=false foreign estimate = %d, without thinking %d: BuildBody sends neither", got, want)
	}
}

// textHistory builds n assistant turns of exactly chars ASCII characters each.
// The char/4 estimator bills a text-only turn at len(chars)/4, so 400-char
// turns are exactly 100 tokens apiece.
func textHistory(n, chars int) []schema.Turn {
	history := make([]schema.Turn, 0, n)
	for range n {
		history = append(history, schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("x", chars))))
	}
	return history
}

// TestContextManager_EstimateStatusMatchesFixtureValues pins EstimateStatus
// against values authored here, not computed by the estimator it exercises.
// The measured rows pin today's rule that the API-measurement path ignores
// sysPromptChars; the overflow row pins Remaining == 0 while pressure exceeds
// 1.0. EstimateUsage and Pressure are checked only as a secondary preservation
// check, so the fixture arithmetic above is the primary oracle.
func TestContextManager_EstimateStatusMatchesFixtureValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		profile        *provider.Profile
		history        []schema.Turn
		sysPromptChars int
		recordTokens   int
		recordLen      int
		want           schema.ContextMetrics
		wantPressure   float64
	}{
		{
			name:    "nil profile",
			profile: nil,
			history: textHistory(3, 400),
			want:    schema.ContextMetrics{},
		},
		{
			name:           "known window",
			profile:        testProfile("openai", "test", 1000),
			history:        textHistory(3, 400),
			sysPromptChars: 400,
			want:           schema.ContextMetrics{Used: 400, Window: 1000, Remaining: 600},
			wantPressure:   0.4,
		},
		{
			name:           "measured",
			profile:        testProfile("openai", "test", 1000),
			history:        textHistory(3, 400),
			sysPromptChars: 400,
			recordTokens:   500,
			recordLen:      1,
			want:           schema.ContextMetrics{Used: 700, Window: 1000, Remaining: 300},
			wantPressure:   0.7,
		},
		{
			name:           "measured length beyond history",
			profile:        testProfile("openai", "test", 1000),
			history:        textHistory(3, 400),
			sysPromptChars: 400,
			recordTokens:   500,
			recordLen:      99,
			want:           schema.ContextMetrics{Used: 400, Window: 1000, Remaining: 600},
			wantPressure:   0.4,
		},
		{
			name:    "overflow",
			profile: testProfile("openai", "test", 1000),
			history: textHistory(3, 4000),
			want:    schema.ContextMetrics{Used: 3000, Window: 1000, Remaining: 0},
			// Pressure is allowed to exceed 1.0.
			wantPressure: 3.0,
		},
		{
			name:    "assumed window",
			profile: &provider.Profile{},
			history: textHistory(3, 400),
			want: schema.ContextMetrics{
				Used:      300,
				Window:    AssumedContextWindow,
				Remaining: 127700,
				Assumed:   true,
			},
			wantPressure: 300.0 / 128000.0,
		},
		{
			name:           "empty history",
			profile:        testProfile("openai", "test", 1000),
			sysPromptChars: 400,
			want:           schema.ContextMetrics{Used: 100, Window: 1000, Remaining: 900},
			wantPressure:   0.1,
		},
		{
			name:    "estimate from history without prior measurement",
			profile: testProfile("openai", "gpt-5.2", 1_000_000),
			history: []schema.Turn{
				schema.NewTurn(schema.TurnUserInput, llm.User("write a parser for the config file")),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant("Sure, here is the plan.")),
			},
			sysPromptChars: 4000,
			want:           schema.ContextMetrics{Used: 1014, Window: 1_000_000, Remaining: 998_986},
			wantPressure:   0.001014,
		},
		{
			name:           "remaining clamps at zero when system prompt exceeds window",
			profile:        testProfile("openai", "gpt-5.2", 1000),
			sysPromptChars: 8000,
			want:           schema.ContextMetrics{Used: 2000, Window: 1000, Remaining: 0},
			wantPressure:   2.0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cm := NewManager(tc.profile, nil, nil)
			if tc.recordTokens != 0 {
				cm.RecordInputTokens(tc.recordTokens, tc.recordLen, "")
			}

			got, gotPressure := cm.EstimateStatus(tc.history, tc.sysPromptChars)
			if got != tc.want {
				t.Fatalf("EstimateStatus metrics = %+v, want %+v", got, tc.want)
			}
			if gotPressure != tc.wantPressure {
				t.Fatalf("EstimateStatus pressure = %v, want %v", gotPressure, tc.wantPressure)
			}

			if wantRemaining := max(got.Window-got.Used, 0); got.Remaining != wantRemaining {
				t.Fatalf("Remaining = %d, want max(Window-Used, 0) = %d", got.Remaining, wantRemaining)
			}
			wantRatio := 0.0
			if got.Window != 0 {
				wantRatio = float64(got.Used) / float64(got.Window)
			}
			if gotPressure != wantRatio {
				t.Fatalf("pressure = %v, want Used/Window = %v", gotPressure, wantRatio)
			}

			// Secondary preservation checks: the existing readers must agree
			// with the combined calculation.
			if usage := cm.EstimateUsage(tc.history, tc.sysPromptChars); usage != got {
				t.Fatalf("EstimateUsage = %+v, want EstimateStatus metrics %+v", usage, got)
			}
			if p := cm.Pressure(tc.history, tc.sysPromptChars); p != gotPressure {
				t.Fatalf("Pressure = %v, want EstimateStatus pressure %v", p, gotPressure)
			}
			if p := cm.EstimatePressure(tc.history, tc.sysPromptChars); p != gotPressure {
				t.Fatalf("EstimatePressure = %v, want EstimateStatus pressure %v", p, gotPressure)
			}
		})
	}
}

// TestContextManager_ExplicitCompactAtPrecedenceAndProjectedBudget pins the
// session percentage as the effective trigger in either direction over the
// model default, checks that unset sessions keep the model/default behaviour,
// requires the projected status budget to be the smallest token count whose
// pressure reaches the trigger even when the model has no threshold, and checks
// that an explicit session's warn/summarize layers do not change with the
// model row. The window itself stays the real or assumed one.
func TestContextManager_ExplicitCompactAtPrecedenceAndProjectedBudget(t *testing.T) {
	t.Parallel()

	const modelWindow = 1_000_000
	const fractionalWindow = 1 << 20
	modelDefault := withCompactionThreshold(testProfile("openai", "test", modelWindow), 900_000)
	noModelDefault := testProfile("openai", "test", modelWindow)
	fractionalDefault := testProfile("openai", "test", fractionalWindow)
	unknownDefault := withCompactionThreshold(unknownGatewayProfile(), 250_000)
	tinyWindow := testProfile("openai", "test", 100)

	cases := []struct {
		name                                    string
		profile                                 *provider.Profile
		explicit                                float64
		wantBudget, wantWindow                  int
		wantWarn, wantCheckpoint, wantSummarize float64
		wantAssumed                             bool
	}{
		{
			name:           "unset keeps model default",
			profile:        modelDefault,
			wantBudget:     900_000,
			wantWindow:     modelWindow,
			wantWarn:       0.75,
			wantCheckpoint: 0.90,
			wantSummarize:  0.95,
		},
		{
			name:           "explicit above model default wins",
			profile:        modelDefault,
			explicit:       0.95,
			wantBudget:     950_000,
			wantWindow:     modelWindow,
			wantWarn:       0.75,
			wantCheckpoint: 0.95,
			wantSummarize:  0.95,
		},
		{
			name:           "explicit below model default wins with session layers",
			profile:        modelDefault,
			explicit:       0.20,
			wantBudget:     200_000,
			wantWindow:     modelWindow,
			wantWarn:       0.15,
			wantCheckpoint: 0.20,
			wantSummarize:  0.95,
		},
		{
			name:           "session only explicit projects its budget",
			profile:        noModelDefault,
			explicit:       0.95,
			wantBudget:     950_000,
			wantWindow:     modelWindow,
			wantWarn:       0.75,
			wantCheckpoint: 0.95,
			wantSummarize:  0.95,
		},
		{
			name:           "fractional session budget meets first triggering token",
			profile:        fractionalDefault,
			explicit:       0.70,
			wantBudget:     734_004,
			wantWindow:     fractionalWindow,
			wantWarn:       0.65,
			wantCheckpoint: 0.70,
			wantSummarize:  0.95,
		},
		{
			name:           "fractional pressure comparison keeps exact boundary",
			profile:        tinyWindow,
			explicit:       0.07,
			wantBudget:     7,
			wantWindow:     100,
			wantWarn:       0.02,
			wantCheckpoint: 0.07,
			wantSummarize:  0.95,
		},
		{
			name:           "unknown window with model default uses assumed denominator",
			profile:        unknownDefault,
			explicit:       0.60,
			wantBudget:     166_667,
			wantWindow:     277_778,
			wantWarn:       0.55,
			wantCheckpoint: 0.60,
			wantSummarize:  0.95,
			wantAssumed:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			newManager := func() *Manager {
				cm := NewManager(tc.profile, nil, newAuxCaller(nil))
				cm.PreserveRecentTurns = 2
				if tc.explicit > 0 {
					cm.SetExplicitCompactAt(tc.explicit)
				}
				return cm
			}

			cm := newManager()
			th := cm.thresholdsFor(tc.profile)
			if !approxEqual(th.warn, tc.wantWarn) || !approxEqual(th.checkpoint, tc.wantCheckpoint) || !approxEqual(th.summarize, tc.wantSummarize) {
				t.Fatalf("thresholdsFor = %+v, want warn=%v checkpoint=%v summarize=%v", th, tc.wantWarn, tc.wantCheckpoint, tc.wantSummarize)
			}
			usage := cm.EstimateUsage(nil, 0)
			if usage.Window != tc.wantWindow || usage.Assumed != tc.wantAssumed || usage.CompactionThreshold != tc.wantBudget {
				t.Fatalf("EstimateUsage = %+v, want Window=%d Assumed=%v CompactionThreshold=%d", usage, tc.wantWindow, tc.wantAssumed, tc.wantBudget)
			}

			for _, probe := range []struct {
				tokens   int
				wantFold bool
			}{
				{tokens: tc.wantBudget - 1},
				{tokens: tc.wantBudget, wantFold: true},
			} {
				cm := newManager()
				history := bulkHistory(6, 100)
				cm.RecordInputTokens(probe.tokens, len(history), "")
				spy := &emitSpy{}
				cm.MaybeCompact(context.Background(), &history, 0, spy.fn)
				layers := spy.layers()
				if probe.wantFold {
					if len(layers) != 1 || layers[0] != "checkpoint" {
						t.Fatalf("at %d tokens: compaction layers = %v, want [checkpoint]", probe.tokens, layers)
					}
				} else if len(layers) != 0 {
					t.Fatalf("at %d tokens: compaction layers = %v, want none", probe.tokens, layers)
				}
			}
		})
	}
}
