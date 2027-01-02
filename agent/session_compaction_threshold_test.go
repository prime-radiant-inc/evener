package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

const millionTokenWindow = 1 << 20

// millionWindowProfile is gpt-5.2 with a 1,048,576-token window and no input
// cap, so a request at 0.9 of the window is still dispatched.
func millionWindowProfile() *provider.Profile {
	base := NewOpenAIProfile("gpt-5.2")
	res := base.Resolved()
	window := millionTokenWindow
	res.Caps.ContextWindow = &window
	res.Caps.MaxInputTokens = nil
	return base.WithResolved(res)
}

// compactAtSession is a session on a 1,048,576-token window with the given
// compact_at_percent setting and a history long enough to fold.
func compactAtSession(t *testing.T, percent int) *Session {
	t.Helper()
	return thresholdProfileSession(t, millionWindowProfile(), percent)
}

// thresholdProfileSession builds a 12-turn session on profile with note
// elicitation muted so tests script exact model steps. A non-zero percent sets
// an explicit compact_at_percent.
func thresholdProfileSession(t *testing.T, profile *provider.Profile, percent int) *Session {
	t.Helper()
	s := newSession(t,
		withProfile(profile),
		withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir(), CompactAtPercent: percent}),
	)
	muteNoteElicitation(s)
	seedNumberedSessionHistory(t, s, 12)
	return s
}

// requestRound runs one request preparation at the given measured usage and
// reports the history it sent and whether a fold published a checkpoint.
func requestRound(t *testing.T, s *Session, usage float64) (before, after []schema.Turn) {
	t.Helper()
	forcePressureAbove(t, s, usage)
	before = currentHistory(t, s)
	var rt events.RoundTimings
	if _, err := s.prepareModelRequestWithError(context.Background(), 1, &rt); err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	return before, currentHistory(t, s)
}

func hasCheckpoint(history []schema.Turn) bool {
	for _, turn := range history {
		if turn.Kind == schema.TurnCheckpoint {
			return true
		}
	}
	return false
}

func TestCompactAt_DefaultTriggersAboveNinetyPercent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		usage float64
		want  bool
	}{{0.65, false}, {0.85, false}, {0.91, true}} {
		s := compactAtSession(t, 0)
		before, after := requestRound(t, s, tc.usage)
		if got := hasCheckpoint(after); got != tc.want {
			t.Errorf("usage %.2f: checkpoint published = %v, want %v", tc.usage, got, tc.want)
		}
		if !tc.want && !reflect.DeepEqual(before, after) {
			t.Errorf("usage %.2f: history before the fold point changed below the trigger", tc.usage)
		}
	}
	s := compactAtSession(t, 0)
	metrics, pressure := s.ContextStatus()
	if metrics.Window != millionTokenWindow || metrics.CompactionThreshold != 0 {
		t.Fatalf("unset session ContextStatus = %+v, want Window=%d CompactionThreshold=0", metrics, millionTokenWindow)
	}
	checkContextStatusInvariants(t, metrics, pressure)
}

func withModelCompactionThreshold(p *provider.Profile, window, threshold int) *provider.Profile {
	res := p.Resolved()
	if window > 0 {
		res.Caps.ContextWindow = &window
	} else {
		res.Caps.ContextWindow = nil
	}
	res.Caps.MaxInputTokens = nil
	if threshold > 0 {
		res.Caps.CompactionThreshold = &threshold
	} else {
		res.Caps.CompactionThreshold = nil
	}
	return p.WithResolved(res)
}

func TestCompactAt_ModelCompactionThresholdGovernsNudgeElicitationAndPrecedence(t *testing.T) {
	t.Parallel()
	prof250 := withModelCompactionThreshold(NewOpenAIProfile("gpt-5.2"), 1_000_000, 250_000)
	s := thresholdProfileSession(t, prof250, 0)
	elicited := 0
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) {
		elicited++
		return "must keep", nil
	}

	// WarnThresholdFor = 0.20 (200,000 tokens on 1,000,000).
	forcePressureAbove(t, s, 0.19)
	if s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudged at 0.19 pressure (below 0.20 warn threshold)")
	}
	forcePressureAbove(t, s, 0.20)
	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("did not nudge at 0.20 pressure (200,000 tokens)")
	}

	// At 240,000 tokens (0.24): neither note elicitation nor checkpoint fires.
	forcePressureAbove(t, s, 0.24)
	s.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s), 0)
	if elicited != 0 {
		t.Fatalf("elicited %d times at 0.24 pressure, want 0", elicited)
	}
	before, after := requestRound(t, s, 0.24)
	if hasCheckpoint(after) || !reflect.DeepEqual(before, after) {
		t.Fatal("checkpoint fired at 0.24 pressure (below 0.25 threshold)")
	}

	// At 250,000 tokens (0.25): note elicitation and Layer 1 checkpoint both fire.
	forcePressureAbove(t, s, 0.25)
	s.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s), 0)
	if elicited != 1 {
		t.Fatalf("elicited %d times at 0.25 pressure, want 1", elicited)
	}
	_, after250 := requestRound(t, s, 0.25)
	if !hasCheckpoint(after250) {
		t.Fatal("expected checkpoint at 0.25 pressure (250,000 tokens)")
	}

	// CompactionThreshold = 920,000 above DefaultCompactAt (900,000) with CompactAtPercent == 0.
	prof920 := withModelCompactionThreshold(NewOpenAIProfile("gpt-5.2"), 1_000_000, 920_000)
	s920 := thresholdProfileSession(t, prof920, 0)
	if metrics, _ := s920.ContextStatus(); metrics.CompactionThreshold != 920_000 {
		t.Fatalf("ContextStatus.CompactionThreshold = %d, want 920000", metrics.CompactionThreshold)
	}
	if _, after910 := requestRound(t, s920, 0.91); hasCheckpoint(after910) {
		t.Fatal("checkpoint fired at 0.91 when model CompactionThreshold is 0.92")
	}
	if _, after920 := requestRound(t, s920, 0.92); !hasCheckpoint(after920) {
		t.Fatal("expected checkpoint at 0.92 when model CompactionThreshold is 920,000")
	}

	// Explicit CompactAtPercent = 20 (200,000) is tighter than 920,000 and wins.
	s20 := thresholdProfileSession(t, prof920, 20)
	if metrics, _ := s20.ContextStatus(); metrics.CompactionThreshold != 200_000 {
		t.Fatalf("with CompactAtPercent=20, ContextStatus.CompactionThreshold = %d, want 200000", metrics.CompactionThreshold)
	}
	if _, after20 := requestRound(t, s20, 0.21); !hasCheckpoint(after20) {
		t.Fatal("expected checkpoint at 0.21 when CompactAtPercent=20 overrides 920,000")
	}

	// Explicit CompactAtPercent = 95 (950,000) is looser than 900,000 and wins.
	prof900 := withModelCompactionThreshold(NewOpenAIProfile("gpt-5.2"), 1_000_000, 900_000)
	s95 := thresholdProfileSession(t, prof900, 95)
	metrics95, pressure95 := s95.ContextStatus()
	if metrics95.CompactionThreshold != 950_000 || metrics95.Window != 1_000_000 || metrics95.Assumed {
		t.Fatalf("with CompactAtPercent=95, ContextStatus = %+v, want CompactionThreshold=950000 Window=1000000 Assumed=false", metrics95)
	}
	checkContextStatusInvariants(t, metrics95, pressure95)
	if _, after90 := requestRound(t, s95, 0.90); hasCheckpoint(after90) {
		t.Fatal("checkpoint fired at 0.90 when CompactAtPercent=95 overrides model 900,000")
	}
	if _, after95 := requestRound(t, s95, 0.95); !hasCheckpoint(after95) {
		t.Fatal("expected checkpoint at 0.95 when CompactAtPercent=95 overrides model 900,000")
	}

	// Small threshold edge case: 4096 on 1,048,576 does not nudge on zero tokens.
	prof4096 := withModelCompactionThreshold(NewOpenAIProfile("gpt-5.2"), millionTokenWindow, 4096)
	s4096 := newSession(t,
		withProfile(prof4096),
		withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}),
	)
	if s4096.maybeNudgeSelfCompact(0) {
		t.Fatal("nudged on zero tokens with CompactionThreshold=4096")
	}
}

func TestCompactAt_UnknownWindowWithCompactionThresholdParity(t *testing.T) {
	unknownWithThreshold := withModelCompactionThreshold(newOpenAICompatProfile("gw", "deepseek-4.1-flash", 0), 0, 250_000)
	resolver := func(ref string) (*provider.Profile, error) {
		if ref == "gw/deepseek-4.1-flash" {
			return unknownWithThreshold, nil
		}
		return NewOpenAIProfile("gpt-5.2"), nil
	}
	s := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.2")),
		withAdapter(&fakeAdapter{name: "openai"}),
		withAdapter(&fakeAdapter{name: "gw"}),
		withConfig(SessionConfig{
			StateDir:       t.TempDir(),
			ResolveProfile: resolver,
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)
	if err := s.SetModel("", "gw/deepseek-4.1-flash"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	const wantDerivedWindow = 277_778
	metrics, pressure := s.ContextStatus()
	if metrics.Window != wantDerivedWindow || !metrics.Assumed || metrics.WindowSource != provider.ContextWindowSourceAssumed || metrics.CompactionThreshold != 250_000 {
		t.Fatalf("ContextStatus = %+v, want Window=%d Assumed=true WindowSource=assumed CompactionThreshold=250000", metrics, wantDerivedWindow)
	}
	checkContextStatusInvariants(t, metrics, pressure)

	meta := s.Meta()
	if meta.ContextWindow != wantDerivedWindow || meta.ContextWindowSource != provider.ContextWindowSourceAssumed {
		t.Fatalf("Meta window = %d (%q), want %d (assumed)", meta.ContextWindow, meta.ContextWindowSource, wantDerivedWindow)
	}
	rec := lastModelSwitchRecord(t, s)
	if rec.ContextWindow != wantDerivedWindow || rec.ContextWindowSource != provider.ContextWindowSourceAssumed {
		t.Fatalf("TurnModelSwitch window = %d (%q), want %d (assumed)", rec.ContextWindow, rec.ContextWindowSource, wantDerivedWindow)
	}

	allocs := testing.AllocsPerRun(20, func() { _, _ = s.ContextStatus() })
	if allocs > 2 {
		t.Fatalf("ContextStatus with CompactionThreshold allocates %v, budget 2", allocs)
	}
}

func TestCompactAt_SetModelEmitsThresholdContextAndMarkerWarning(t *testing.T) {
	t.Parallel()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"work": {
				Base:     "openai-compatible",
				Protocol: registry.ProtocolOpenAIChat,
				Surface:  registry.SurfaceOpenAI,
				APIKey:   "k",
				Transport: registry.Transport{
					BaseURL: "http://gw.invalid/v1",
				},
				Models: map[string]registry.Model{
					"model-1m-none": {
						Caps: registry.Caps{ContextWindow: new(1_000_000)},
					},
					"model-1m-250k": {
						Caps: registry.Caps{ContextWindow: new(1_000_000), CompactionThreshold: new(250_000)},
					},
					"model-1m-900k": {
						Caps: registry.Caps{ContextWindow: new(1_000_000), CompactionThreshold: new(900_000)},
					},
					"model-0w-250k": {
						Caps: registry.Caps{CompactionThreshold: new(250_000)},
					},
					"model-0w-none": {},
				},
			},
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	unthresholded, err := provider.Resolve(r, "work/model-1m-none")
	if err != nil {
		t.Fatalf("provider.Resolve: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	client.Register(&fakeAdapter{name: "work"})

	drainModelChanged := func(s *Session, missing string) *events.ModelChangedData {
		t.Helper()
		var switched *events.ModelChangedData
		for _, ev := range drainPendingEvents(s) {
			if d, ok := ev.Data.(events.ModelChangedData); ok {
				switched = &d
			}
		}
		if switched == nil {
			t.Fatal(missing)
		}
		return switched
	}

	s := newSession(t,
		withClient(client),
		withProfile(unthresholded),
		withConfig(SessionConfig{
			StateDir:       t.TempDir(),
			ResolveProfile: func(ref string) (*provider.Profile, error) { return provider.Resolve(r, ref) },
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)
	// Size history so EstimateUsage(s.history, len(s.cachedSystemPrompt)).Used == 260,000.
	sysTokens := len(s.cachedSystemPrompt) / 4
	s.history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("x", (260_000-sysTokens)*4))),
	}

	if err := s.SetModel("", "work/model-1m-250k"); err != nil {
		t.Fatalf("SetModel to thresholded 1M: %v", err)
	}

	switched := drainModelChanged(s, "no EventModelChanged emitted")
	if switched.ContextUsed != 260_000 || switched.ContextWindow != 1_000_000 || !approxEqualFloat(switched.ContextPressure, 0.26) || switched.ContextAssumed || switched.CompactionThreshold != 250_000 {
		t.Fatalf("EventModelChanged = %+v, want Used=260000 Window=1000000 Pressure=0.26 Assumed=false CompactionThreshold=250000", *switched)
	}
	marker := lastMarkerTurn(t, s).Message.Text()
	if strings.Count(marker, "\n") < 1 || !strings.Contains(marker, "250000") {
		t.Fatalf("switch marker = %q, want warning line naming the 250000 threshold", marker)
	}

	// Switching to unknown-window model with CompactionThreshold = 250,000 omits the synthetic 277,778 figure from the marker.
	s.history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("x", (260_000-sysTokens)*4))),
	}
	if err := s.SetModel("", "work/model-0w-250k"); err != nil {
		t.Fatalf("SetModel to unknown-window thresholded: %v", err)
	}
	markerUnknown := lastMarkerTurn(t, s).Message.Text()
	if strings.Count(markerUnknown, "\n") < 1 || !strings.Contains(markerUnknown, "250000") {
		t.Fatalf("unknown-window threshold marker = %q, want warning line naming 250000", markerUnknown)
	}
	if strings.Contains(markerUnknown, strconv.Itoa(277_778)) {
		t.Fatalf("unknown-window threshold marker = %q, must not cite synthetic window 277778", markerUnknown)
	}

	if err := s.SetModel("", "work/model-1m-none"); err != nil {
		t.Fatalf("SetModel back to unthresholded 1M: %v", err)
	}
	switchedBack := drainModelChanged(s, "no EventModelChanged emitted when switching back to work/model-1m-none")
	if switchedBack.CompactionThreshold != 0 || switchedBack.ContextWindow != 1_000_000 || switchedBack.ContextAssumed {
		t.Fatalf("EventModelChanged on switch back = %+v, want CompactionThreshold=0 ContextWindow=1000000 ContextAssumed=false", *switchedBack)
	}

	// An explicit session CompactAtPercent wins over the model threshold in
	// either direction, and still projects its budget without a model threshold.
	s95 := newSession(t,
		withClient(client),
		withProfile(unthresholded),
		withConfig(SessionConfig{
			StateDir:         t.TempDir(),
			CompactAtPercent: 95,
			ResolveProfile:   func(ref string) (*provider.Profile, error) { return provider.Resolve(r, ref) },
			testOnly:         testConfig{skipGitSnapshot: true},
		}),
	)
	for _, tc := range []struct {
		ref           string
		wantThreshold int
	}{
		{ref: "work/model-1m-900k", wantThreshold: 950_000},
		{ref: "work/model-1m-none", wantThreshold: 950_000},
	} {
		if err := s95.SetModel("", tc.ref); err != nil {
			t.Fatalf("SetModel(%s): %v", tc.ref, err)
		}
		switched := drainModelChanged(s95, "no EventModelChanged emitted for "+tc.ref)
		if switched.CompactionThreshold != tc.wantThreshold || switched.ContextWindow != 1_000_000 || switched.ContextAssumed {
			t.Fatalf("EventModelChanged for %s = %+v, want CompactionThreshold=%d ContextWindow=1000000 ContextAssumed=false", tc.ref, *switched, tc.wantThreshold)
		}
		metrics, pressure := s95.ContextStatus()
		if metrics.CompactionThreshold != tc.wantThreshold || metrics.Window != 1_000_000 || metrics.Assumed {
			t.Fatalf("ContextStatus for %s = %+v, want CompactionThreshold=%d Window=1000000 Assumed=false", tc.ref, metrics, tc.wantThreshold)
		}
		checkContextStatusInvariants(t, metrics, pressure)
	}

	// An over-budget switch to an unknown-window model with an explicit
	// session percentage warns against the assumed window, even when the model
	// row also sets a threshold; the session budget is not cited as the model's
	// threshold.
	for _, tc := range []struct {
		ref        string
		usedTokens int
		wantWindow int
		wantBudget int
	}{
		{ref: "work/model-0w-none", usedTokens: 125_000, wantWindow: 128_000, wantBudget: 121_600},
		{ref: "work/model-0w-250k", usedTokens: 270_000, wantWindow: 277_778, wantBudget: 263_890},
	} {
		sysTokens95 := len(s95.cachedSystemPrompt) / 4
		s95.history = []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("x", (tc.usedTokens-sysTokens95)*4))),
		}
		if err := s95.SetModel("", tc.ref); err != nil {
			t.Fatalf("SetModel(%s): %v", tc.ref, err)
		}
		switched := drainModelChanged(s95, "no EventModelChanged emitted for "+tc.ref)
		if switched.CompactionThreshold != tc.wantBudget || switched.ContextWindow != tc.wantWindow || !switched.ContextAssumed {
			t.Fatalf("EventModelChanged for %s = %+v, want CompactionThreshold=%d ContextWindow=%d ContextAssumed=true", tc.ref, *switched, tc.wantBudget, tc.wantWindow)
		}
		metrics, pressure := s95.ContextStatus()
		if metrics.CompactionThreshold != tc.wantBudget || metrics.Window != tc.wantWindow || !metrics.Assumed {
			t.Fatalf("ContextStatus for %s = %+v, want CompactionThreshold=%d Window=%d Assumed=true", tc.ref, metrics, tc.wantBudget, tc.wantWindow)
		}
		checkContextStatusInvariants(t, metrics, pressure)
		marker := lastMarkerTurn(t, s95).Message.Text()
		if !strings.Contains(marker, strconv.Itoa(metrics.Window)) {
			t.Fatalf("marker for %s = %q, want assumed window %d disclosed", tc.ref, marker, metrics.Window)
		}
		if strings.Contains(marker, strconv.Itoa(metrics.CompactionThreshold)) {
			t.Fatalf("marker for %s = %q, must not cite session budget %d as the model threshold", tc.ref, marker, metrics.CompactionThreshold)
		}
	}
}

func TestCompactAt_FallbackProfileGovernsNudgeAndNoteElicitation(t *testing.T) {
	t.Parallel()
	unthresholded := withModelCompactionThreshold(NewOpenAIProfile("gpt-5.4"), 1_000_000, 0)
	thresholded := withModelCompactionThreshold(NewOpenAIProfile("gpt-5.2"), 1_000_000, 250_000)

	// Case 1: unthresholded primary (s.profile), thresholded fallback on s.contextMgr.
	s1 := thresholdProfileSession(t, unthresholded, 0)
	s1.contextMgr.SetProfile(thresholded)
	s1.contextMgr.RecordInputTokensFor(thresholded, 200_000, len(currentHistory(t, s1)), "")
	if !s1.maybeNudgeSelfCompact(0) {
		t.Fatal("expected nudge at 200,000 tokens when contextMgr holds thresholded fallback profile")
	}

	elicited1 := 0
	s1.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) {
		elicited1++
		return "fallback note", nil
	}
	s1.contextMgr.RecordInputTokensFor(thresholded, 250_000, len(currentHistory(t, s1)), "")
	s1.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s1), 0)
	if elicited1 != 1 {
		t.Fatalf("elicited %d times at 250,000 tokens under thresholded fallback, want 1", elicited1)
	}

	// Case 2: thresholded primary (s.profile), unthresholded fallback on s.contextMgr.
	s2 := thresholdProfileSession(t, thresholded, 0)
	s2.contextMgr.SetProfile(unthresholded)
	s2.contextMgr.RecordInputTokensFor(unthresholded, 260_000, len(currentHistory(t, s2)), "")
	if s2.maybeNudgeSelfCompact(0) {
		t.Fatal("unexpected premature nudge at 260,000 tokens when contextMgr holds unthresholded fallback profile")
	}
	elicited2 := 0
	s2.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) {
		elicited2++
		return "premature note", nil
	}
	s2.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s2), 0)
	if elicited2 != 0 {
		t.Fatalf("elicited %d times at 260,000 tokens under unthresholded fallback, want 0", elicited2)
	}
}

func TestCompactAt_ConfiguredPercentMovesTheTrigger(t *testing.T) {
	t.Parallel()
	s := compactAtSession(t, 70)
	metrics, pressure := s.ContextStatus()
	if metrics.Window != millionTokenWindow || metrics.CompactionThreshold != 734_004 {
		t.Fatalf("session-only compact_at_percent ContextStatus = %+v, want Window=%d CompactionThreshold=734004", metrics, millionTokenWindow)
	}
	checkContextStatusInvariants(t, metrics, pressure)
	_, after := requestRound(t, s, 0.75)
	if !hasCheckpoint(after) {
		t.Fatal("0.75 usage with compact_at_percent 70 should publish a checkpoint")
	}
}

func TestCompactAt_NudgeStaysBelowTheTrigger(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		percent    int
		nudgeAt    float64
		silentJust float64
	}{
		{0, 0.75, 0.74},
		{70, 0.65, 0.64},
		{50, 0.45, 0.44},
	} {
		s := compactAtSession(t, tc.percent)
		forcePressureAbove(t, s, tc.silentJust)
		if s.maybeNudgeSelfCompact(0) {
			t.Errorf("percent %d: nudged at %.2f", tc.percent, tc.silentJust)
		}
		forcePressureAbove(t, s, tc.nudgeAt)
		if !s.maybeNudgeSelfCompact(0) {
			t.Errorf("percent %d: no nudge at %.2f", tc.percent, tc.nudgeAt)
		}
		if got := s.contextMgr.Pressure(currentHistory(t, s), 0); got >= s.contextMgr.CheckpointThreshold {
			t.Errorf("percent %d: nudge pressure %.2f is not before the trigger %.2f", tc.percent, got, s.contextMgr.CheckpointThreshold)
		}
	}
}

func TestCompactAt_RejectsOutOfRangePercent(t *testing.T) {
	t.Parallel()
	for _, bad := range []int{-1, 1, 19, 101, 1000} {
		if err := ValidateCompactAtPercent(bad); err == nil {
			t.Errorf("percent %d accepted", bad)
		}
	}
	for _, good := range []int{0, 20, 75, 90, 100} {
		if err := ValidateCompactAtPercent(good); err != nil {
			t.Errorf("percent %d rejected: %v", good, err)
		}
	}
}

func TestCompactAt_NewSessionRejectsBadPercent(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	good, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), env, SessionConfig{CompactAtPercent: 60})
	if err != nil {
		t.Fatalf("NewSession rejected compact_at_percent 60: %v", err)
	}
	good.Close()
	if _, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), env, SessionConfig{CompactAtPercent: 5}); err == nil {
		t.Fatal("NewSession accepted compact_at_percent 5")
	}
}

func TestCompactAt_RoundTripsThroughSnapshot(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{CompactAtPercent: 80}
	if got := configFromSnapshot(cfg.toSnapshot()).CompactAtPercent; got != 80 {
		t.Fatalf("snapshot round trip = %d, want 80", got)
	}
}

func TestCompactAt_ResumeKeepsPersistedValueUnlessOverridden(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	persisted := SessionConfig{CompactAtPercent: 80}.toSnapshot()
	for _, tc := range []struct {
		override int
		want     float64
	}{{0, 0.80}, {60, 0.60}} {
		meta := schema.SessionMeta{ID: "compact-at-resume", ProfileID: "openai", Model: "gpt-5.2", Config: persisted}
		restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta,
			RestoreSessionConfig{CompactAtPercent: tc.override, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}})
		if err != nil {
			t.Fatal(err)
		}
		if got := restored.contextMgr.CheckpointThreshold; !approxEqualFloat(got, tc.want) {
			t.Errorf("override %d: trigger = %v, want %v", tc.override, got, tc.want)
		}
		restored.Close()
	}
}

func approxEqualFloat(a, b float64) bool { return a-b < 1e-9 && b-a < 1e-9 }

// A request that has filled most of the window raises no user-facing usage
// warning: compaction and the self-compact nudge manage the window.
func TestRequestNearTheWindowRaisesNoContextBudgetWarning(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	base := withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2"))
	standing := standingRequestTokens(t, dir, base, SessionConfig{StateDir: t.TempDir()}, "hi")
	// Keep synthetic headroom above the pre-dispatch safety reserve floor
	// while still placing the request near the context window.
	window := max(standing*100/90, standing+llm.SafetyReserveTokens(standing)+64)
	profile := withContextWindow(base, window)

	c.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }))
	sess := newSession(t, withClient(c), withProfile(profile), withDir(dir), withConfig(SessionConfig{StateDir: t.TempDir()}))
	captured := captureSessionEvents(sess)
	if _, err := sess.ProcessInput(context.Background(), "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	for _, w := range warningEvents(<-captured) {
		// The output-allocation notice shares the code; only the usage
		// warning carried the percent and token estimate.
		if w.Code == events.WarningCodeContextBudget && (w.Percent != 0 || w.ApproxTokens != 0) {
			t.Fatalf("request near the window raised a usage warning: %+v", w)
		}
	}
}

// TestUnknownWindowSessionCompactsAndDiscloses drives the real per-request
// path: a session on the unknown-window gateway model folds once its exact API
// measurement outgrows the assumed window, and the assumption is disclosed
// exactly once through the session's own event wiring.
func TestUnknownWindowSessionCompactsAndDiscloses(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	doneStep := func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") }
	steps := []func(llm.Request) llm.Response{
		// First round: a tool call whose reported usage already fills the
		// assumed window, the way a real gateway reports input tokens.
		func(req llm.Request) llm.Response {
			return llm.Response{
				Usage: llm.Usage{InputTokens: 150_000},
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
							ID:        "c1",
							Name:      "read_file",
							Arguments: json.RawMessage(`{"file_path":"big.txt"}`),
						}},
					},
				},
			}
		},
	}
	// A real fold launches auxiliary calls (session naming rides the cheap
	// caller) and then the closing round; every remaining step ends the turn
	// cleanly.
	steps = append(steps, agenttest.RepeatSteps(doneStep, 5)...)
	c.Register(newFakeAdapter("gw", steps...))
	env := execenv.NewLocalExecutionEnvironment(dir)
	if _, err := env.WriteFile("big.txt", strings.Repeat("line of content\n", 200)); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	profile := newOpenAICompatProfile("gw", "deepseek-4.1-flash", 0)
	sess, err := NewSession(c, profile, env, SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	// The fold must be real, not the turn-count no-op a bare tool round
	// produces under the default six preserved turns (the checkpoint layer
	// emits either way): seed a short filler prefix and preserve two recent
	// turns, the way the contextmgr tests size their folds.
	sess.history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("earlier task")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("earlier reply")),
		schema.NewTurn(schema.TurnUserInput, llm.User("follow-up")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("follow-up reply")),
	}
	sess.contextMgr.PreserveRecentTurns = 2

	var evs []events.SessionEvent
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range sess.Events() {
			evs = append(evs, ev)
		}
	}()

	if _, err := sess.ProcessInput(context.Background(), "read the file", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	<-done

	var compactions, disclosures int
	var firstFold *events.ContextCompactionData
	for _, ev := range evs {
		if ev.Kind == events.EventContextCompaction {
			compactions++
			if c, ok := ev.Data.(events.ContextCompactionData); ok && firstFold == nil {
				firstFold = &c
			}
		}
		if ev.Kind == events.EventWarning {
			if w, ok := ev.Data.(events.WarningData); ok && w.Code == events.WarningCodeContextWindowAssumed {
				disclosures++
			}
		}
	}
	if compactions == 0 {
		t.Fatal("unknown-window session never compacted under the assumed window")
	}
	if firstFold == nil || firstFold.TurnsAfter >= firstFold.TurnsBefore {
		t.Fatalf("compaction was a no-op fold: %+v", firstFold)
	}
	if disclosures != 1 {
		t.Fatalf("assumption disclosures = %d, want exactly 1", disclosures)
	}
}
func seedFoldableTurns(t *testing.T, s *Session, n int) {
	t.Helper()
	hist := make([]schema.Turn, 0, n)
	for range n {
		hist = append(hist, schema.NewTurn(schema.TurnUserInput, llm.User("work step")))
	}
	s.mu.Lock()
	s.history = hist
	s.mu.Unlock()
}

func recordUsedTokens(t *testing.T, s *Session, tokens int) {
	t.Helper()
	s.mu.Lock()
	n := len(s.history)
	s.mu.Unlock()
	s.contextMgr.RecordInputTokens(tokens, n, "")
}

func newEarlyCompactTestSession(t *testing.T, model string, window int, extraOpts ...sessionOpt) *Session {
	t.Helper()
	prof := withContextWindow(newOpenAICompatProfile("gw", model, 0), window)
	opts := append([]sessionOpt{withProfile(prof)}, extraOpts...)
	s := newSession(t, opts...)
	drainSessionEvents(s)
	return s
}

// nonSystemRequestText joins a request's non-system message text so a test can
// assert on steering disclosure without matching the system prompt.
func nonSystemRequestText(req llm.Request) string {
	var b strings.Builder
	for _, m := range req.Messages {
		if m.Role == llm.RoleSystem {
			continue
		}
		b.WriteString(m.Text())
		b.WriteByte('\n')
	}
	return b.String()
}

func TestEarlyCompactDisclosure_SuppressedByExplicitConfig(t *testing.T) {
	t.Parallel()
	const (
		window = 1_000_000
		used   = 520_000
	)

	cases := []struct {
		name string
		opts []sessionOpt
	}{
		{
			name: "compact_at_percent",
			opts: []sessionOpt{withConfig(SessionConfig{
				StateDir:         t.TempDir(),
				NonInteractive:   true,
				CompactAtPercent: 70,
			})},
		},
		{
			name: "model_compaction_threshold",
			opts: []sessionOpt{withProfile(withModelCompactionThreshold(
				withContextWindow(newOpenAICompatProfile("gw", "deepseek-4.1-flash", 0), window),
				window, 900_000,
			))},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newEarlyCompactTestSession(t, "deepseek-4.1-flash", window, tc.opts...)
			seedFoldableTurns(t, s, 10)
			recordUsedTokens(t, s, 20_000)
			recordUsedTokens(t, s, used)
			if s.maybeSteerCompact(0, compactSteerOptions{allowEarly: true}) {
				t.Fatal("early disclosure fired despite explicit compaction config")
			}
		})
	}
}

func TestEarlyCompactDisclosure_ThresholdAndLatch(t *testing.T) {
	t.Parallel()
	const millionWindow = 1_000_000
	s := newEarlyCompactTestSession(t, "deepseek-4.1-flash", millionWindow)

	earlyOpts := compactSteerOptions{allowEarly: true}

	// Unfoldable short history never triggers even at the mid-task threshold.
	seedFoldableTurns(t, s, 2)
	recordUsedTokens(t, s, 20_000)
	recordUsedTokens(t, s, 510_000)
	if s.maybeSteerCompact(0, earlyOpts) {
		t.Fatal("fired on unfoldable short history")
	}

	// A 20k baseline leaves 980k available. Half of that brings us to 510k.
	seedFoldableTurns(t, s, 10)
	recordUsedTokens(t, s, 509_999)
	if s.maybeSteerCompact(0, earlyOpts) {
		t.Fatal("fired below 510k threshold")
	}

	// Crossing 510k fires once, discloses deferred compact_context schema, and latches.
	recordUsedTokens(t, s, 510_000)
	if !s.maybeSteerCompact(0, earlyOpts) {
		t.Fatal("did not fire at 510k threshold")
	}
	if s.maybeSteerCompact(0, earlyOpts) {
		t.Fatal("fired a second time despite per-compaction latch")
	}

	recordUsedTokens(t, s, 800_000)
	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("missing warning after early disclosure")
	}
	steered := s.drainSteering()
	if len(steered) != 2 || steered[0].Kind != events.SteeringKindCompactNudge || steered[1].Kind != events.SteeringKindCompactNudge {
		t.Fatalf("expected both early and warning reminders, got %+v", steered)
	}
	if items := schemaItemsInText(steered[0].Text, "compact_context"); len(items) != 1 || !strings.Contains(string(items[0]), `"note_to_self"`) {
		t.Fatalf("early compact_context definitions: %s", items)
	}
	if items := schemaItemsInText(steered[1].Text, "compact_context"); len(items) != 0 {
		t.Fatalf("warning repeated the pending compact_context definition: %s", items)
	}
}

func TestEarlyCompactDisclosure_RepeatedFallback(t *testing.T) {
	t.Parallel()
	const window = 1_000_000
	s := newEarlyCompactTestSession(t, "primary", window)
	seedFoldableTurns(t, s, 10)
	fallback := withContextWindow(newOpenAICompatProfile("gw", "fallback", 0), window)
	s.contextMgr.SetProfile(fallback)
	recordUsedTokens(t, s, 20_000)

	// Each round starts on the primary even when the fallback keeps answering.
	s.contextMgr.SetProfile(s.profile)
	s.contextMgr.SetProfile(fallback)
	recordUsedTokens(t, s, 510_000)
	if !s.maybeSteerCompact(0, compactSteerOptions{allowEarly: true}) {
		t.Fatal("missed the 510k mid-task threshold after a second fallback")
	}
}

func TestEarlyCompactDisclosure_WindowScalingAndWarnDeferral(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                  string
		window, seam, midTask int
	}{
		{"128k", 128_000, 45_361, 80_778},
		{"200k", 200_000, 54_361, 116_778},
		{"272k", 272_000, 63_361, 152_778},
		{"400k", 400_000, 79_361, 216_778},
		{"1M", 1_048_576, 160_433, 541_066},
	}
	for _, tc := range cases {
		for _, seam := range []bool{false, true} {
			name, threshold := "mid-task", tc.midTask
			if seam {
				name, threshold = "task-seam", tc.seam
			}
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				s := newEarlyCompactTestSession(t, "model-x", tc.window)
				seedFoldableTurns(t, s, 10)
				opts := compactSteerOptions{allowEarly: true, taskSeam: seam}
				recordUsedTokens(t, s, 33_555)
				recordUsedTokens(t, s, threshold-1)
				if s.maybeSteerCompact(0, opts) {
					t.Fatalf("fired one token below %d", threshold)
				}
				recordUsedTokens(t, s, threshold)
				if !s.maybeSteerCompact(0, opts) {
					t.Fatalf("did not fire at %d tokens", threshold)
				}
			})
		}
	}

	// Above WarnThreshold defers to maybeNudgeSelfCompact instead of early disclosure.
	s := newEarlyCompactTestSession(t, "model-warn", 200_000)
	seedFoldableTurns(t, s, 10)
	recordUsedTokens(t, s, 20_000)
	recordUsedTokens(t, s, 160_000) // 0.80 >= default 0.75 WarnThreshold
	if s.maybeSteerCompact(0, compactSteerOptions{allowEarly: true, taskSeam: true}) {
		t.Fatal("early disclosure fired at or above WarnThreshold on task seam")
	}
	if s.maybeSteerCompact(0, compactSteerOptions{allowEarly: true}) {
		t.Fatal("early disclosure fired at or above WarnThreshold on ordinary round")
	}
	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("expected warn nudge to fire at or above WarnThreshold")
	}
	s.mu.Lock()
	earlyLatched, warnLatched := s.earlyCompactDisclosedSinceCompact, s.nudgedSinceCompact
	s.mu.Unlock()
	if earlyLatched || !warnLatched {
		t.Fatalf("at WarnThreshold latches = (early=%v, warn=%v), want (false, true)", earlyLatched, warnLatched)
	}
}

func TestEarlyCompactDisclosure_TaskCompletionSeam(t *testing.T) {
	t.Parallel()
	s := newEarlyCompactTestSession(t, "deepseek-4.1-flash", 1_000_000, withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		NonInteractive: true,
	}))
	seedFoldableTurns(t, s, 10)
	recordUsedTokens(t, s, 8_000)

	// Add 3 tasks so completing task 1 leaves actionable work, and completing
	// the last task leaves none.
	addRes := s.execTool(context.Background(), llm.ToolCallData{
		ID:   "t-add",
		Name: "task_list",
		Arguments: json.RawMessage(`{"add":[
			{"description":"step 1","prompt":"do step 1"},
			{"description":"step 2","prompt":"do step 2"},
			{"description":"step 3","prompt":"do step 3"}
		]}`),
	}, "")
	if addRes.IsError {
		t.Fatalf("task_list add failed: %s", addRes.Output)
	}
	_ = s.drainSteering()

	// The seam is 8k + 12.5% of the remaining 992k.
	recordUsedTokens(t, s, 131_999)
	res1 := s.execTool(context.Background(), llm.ToolCallData{
		ID:        "t-done-1",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id":1,"status":"done"}]}`),
	}, "")
	if res1.IsError {
		t.Fatalf("task_list update 1 failed: %s", res1.Output)
	}
	if !taskResultsCompletedWithRemaining([]tool.ExecResult{res1}) {
		t.Fatal("expected taskResultsCompletedWithRemaining=true when task 1 finished with tasks remaining")
	}
	if s.maybeSteerCompact(0, compactSteerOptions{allowEarly: true, taskSeam: taskResultsCompletedWithRemaining([]tool.ExecResult{res1})}) {
		t.Fatal("unexpected compact disclosure at 131,999 tokens")
	}

	// Completing task 2 at 132k tokens with task 3 remaining MUST trigger early disclosure once.
	recordUsedTokens(t, s, 132_000)
	res2 := s.execTool(context.Background(), llm.ToolCallData{
		ID:        "t-done-2",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id":2,"status":"done"}]}`),
	}, "")
	if res2.IsError {
		t.Fatalf("task_list update 2 failed: %s", res2.Output)
	}
	if !s.maybeSteerCompact(0, compactSteerOptions{allowEarly: true, taskSeam: taskResultsCompletedWithRemaining([]tool.ExecResult{res2})}) {
		t.Fatal("expected compact disclosure at 132k task seam with task 3 remaining")
	}
	var compactSteers []steeringMessage
	for _, st := range s.drainSteering() {
		if st.Kind == events.SteeringKindCompactNudge {
			compactSteers = append(compactSteers, st)
		}
	}
	if len(compactSteers) != 1 {
		t.Fatalf("compact steering count at 132k task seam = %d, want 1", len(compactSteers))
	}
	if !strings.Contains(compactSteers[0].Text, "compact_context") || !strings.Contains(compactSteers[0].Text, "note_to_self") {
		t.Fatalf("task seam disclosure missing compact_context schema: %q", compactSteers[0].Text)
	}

	// Completing the final task (no actionable tasks remain) must NOT select the task seam even if latch is reset.
	recordUsedTokens(t, s, 140_000) // above the 132k seam, so only the seam check can suppress
	s.mu.Lock()
	s.earlyCompactDisclosedSinceCompact = false
	s.mu.Unlock()
	res3 := s.execTool(context.Background(), llm.ToolCallData{
		ID:        "t-done-3",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id":3,"status":"done"}]}`),
	}, "")
	if res3.IsError {
		t.Fatalf("task_list update 3 failed: %s", res3.Output)
	}
	if taskResultsCompletedWithRemaining([]tool.ExecResult{res3}) {
		t.Fatal("expected taskResultsCompletedWithRemaining=false when all tasks completed")
	}
	if s.maybeSteerCompact(0, compactSteerOptions{allowEarly: true, taskSeam: taskResultsCompletedWithRemaining([]tool.ExecResult{res3})}) {
		t.Fatal("unexpected compact disclosure at 140k when all tasks completed")
	}
}

func TestEarlyCompactDisclosure_ResetsAfterCompaction(t *testing.T) {
	t.Parallel()
	s := newEarlyCompactTestSession(t, "deepseek-4.1-flash", 272_000, withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		NonInteractive: true,
	}))
	earlyOpts := compactSteerOptions{allowEarly: true, taskSeam: true}
	seedFoldableTurns(t, s, 10)
	recordUsedTokens(t, s, 18_525)
	recordUsedTokens(t, s, 50_210)
	if !s.maybeSteerCompact(0, earlyOpts) {
		t.Fatal("initial early disclosure did not fire")
	}
	_ = s.drainSteering()

	// The fold resets the early reminder. The drained notice never reached history.
	if ok, refusal := s.foldWithForceCompact(context.Background(), "", nil, triggerAuto, false); !ok {
		t.Fatalf("foldWithForceCompact failed: %v", refusal)
	}
	_ = s.drainSteering()

	seedFoldableTurns(t, s, 10)
	for _, used := range []int{33_555, 42_000, 63_360} {
		recordUsedTokens(t, s, used)
		if s.maybeSteerCompact(0, earlyOpts) {
			t.Fatalf("re-fired at %d tokens before enough growth from the new baseline", used)
		}
	}
	recordUsedTokens(t, s, 63_361)
	if !s.maybeSteerCompact(0, earlyOpts) {
		t.Fatal("early disclosure did not re-fire after compaction reset")
	}
	steered := s.drainSteering()
	if len(steered) != 1 || !strings.Contains(steered[0].Text, "compact_context") || !strings.Contains(steered[0].Text, "note_to_self") {
		t.Fatalf("post-compaction early disclosure missing schema: %+v", steered)
	}
}

func TestEarlyCompactDisclosure_SystemPromptAloneDoesNotTriggerTaskSeam(t *testing.T) {
	t.Parallel()
	s := newEarlyCompactTestSession(t, "model-sysprompt", 128_000)
	seedFoldableTurns(t, s, 10)

	seamOpts := compactSteerOptions{allowEarly: true, taskSeam: true}
	if s.maybeSteerCompact(0, seamOpts) {
		t.Fatal("fired on tiny history with zero system prompt size")
	}
	if s.maybeSteerCompact(70_000, seamOpts) {
		t.Fatal("counted the estimated system prompt as growth")
	}
}

func TestMaybeSteerCompact_Precedence(t *testing.T) {
	t.Parallel()
	// Below WarnThreshold, a mid-task disclosure leaves the warning latch open.
	s := newEarlyCompactTestSession(t, "model-roundtail", 200_000)
	seedFoldableTurns(t, s, 10)
	recordUsedTokens(t, s, 20_000)
	recordUsedTokens(t, s, 110_000)
	if !s.maybeSteerCompact(0, compactSteerOptions{allowEarly: true}) {
		t.Fatal("expected early disclosure below WarnThreshold")
	}
	steered := s.drainSteering()
	if len(steered) != 1 || steered[0].Kind != events.SteeringKindCompactNudge {
		t.Fatalf("below WarnThreshold steered = %+v, want 1 early disclosure", steered)
	}
	s.mu.Lock()
	earlyLatched, warnLatched := s.earlyCompactDisclosedSinceCompact, s.nudgedSinceCompact
	s.mu.Unlock()
	if !earlyLatched || warnLatched {
		t.Fatalf("after early disclosure latches = (early=%v, warn=%v), want (true, false)", earlyLatched, warnLatched)
	}

	// Crossing WarnThreshold (80% >= 75%) still fires the low-headroom warn nudge once.
	recordUsedTokens(t, s, 160_000)
	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("expected warn nudge at WarnThreshold")
	}
	steered = s.drainSteering()
	if len(steered) != 1 || steered[0].Kind != events.SteeringKindCompactNudge {
		t.Fatalf("at WarnThreshold steered = %+v, want 1 warn nudge", steered)
	}
	s.mu.Lock()
	warnLatched = s.nudgedSinceCompact
	s.mu.Unlock()
	if !warnLatched {
		t.Fatal("expected nudgedSinceCompact latch to be set after crossing WarnThreshold")
	}
}

func TestEarlyCompactDisclosure_ThresholdCrossingToolResultDeliveredNextRequest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bigFile := filepath.Join(dir, "large.txt")
	if err := os.WriteFile(bigFile, []byte(strings.Repeat("diagnostic line payload!\n", 1800)), 0o600); err != nil {
		t.Fatal(err)
	}

	var reqs []llm.Request
	adapter := newFakeAdapter("gw",
		func(req llm.Request) llm.Response {
			reqs = append(reqs, req)
			resp := agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "read-big",
				Name:      "read_file",
				Type:      "function",
				Arguments: []byte(`{"file_path":"large.txt","intent":"Inspect diagnostic file"}`),
			})
			resp.Usage = llm.Usage{InputTokens: 68_000} // below the 74k mid-task threshold
			return resp
		},
		func(req llm.Request) llm.Response {
			reqs = append(reqs, req)
			resp := agenttest.FinalResponse("inspected")
			resp.Usage = llm.Usage{InputTokens: 79_000}
			return resp
		},
	)
	client := llm.NewClient()
	client.Register(adapter)

	prof := withContextWindow(newOpenAICompatProfile("gw", "deepseek-4.1-flash", 0), 128_000)
	s, err := NewSession(client, prof, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:        t.TempDir(),
		NonInteractive:  true,
		TurnEndsProcess: true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	drainSessionEvents(s)
	seedFoldableTurns(t, s, 10)
	recordUsedTokens(t, s, 20_000)

	if _, err := s.ProcessInput(context.Background(), "inspect large.txt", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if len(reqs) != 2 {
		t.Fatalf("model request count = %d, want 2", len(reqs))
	}

	if strings.Contains(nonSystemRequestText(reqs[0]), `"name":"compact_context"`) {
		t.Fatalf("first request unexpectedly carried early compact_context disclosure")
	}
	req2Text := nonSystemRequestText(reqs[1])
	if !strings.Contains(req2Text, `"name":"compact_context"`) || !strings.Contains(req2Text, "note_to_self") {
		t.Fatalf("second request carrying threshold-crossing read_file result missed early compact_context disclosure:\n%s", req2Text)
	}
}

func TestEarlyCompactDisclosure_ToolFreeReplyQueuesForNextTurn(t *testing.T) {
	t.Parallel()
	var reqs []llm.Request
	adapter := newFakeAdapter("gw",
		func(req llm.Request) llm.Response {
			reqs = append(reqs, req)
			return llm.Response{
				Message: llm.Assistant("detailed analysis without tools"),
				Finish:  llm.FinishReason{Reason: llm.FinishReasonStop},
				Usage:   llm.Usage{InputTokens: 75_000}, // above 74k, below the 96k warning
			}
		},
		func(req llm.Request) llm.Response {
			reqs = append(reqs, req)
			return llm.Response{
				Message: llm.Assistant("follow-up reply"),
				Finish:  llm.FinishReason{Reason: llm.FinishReasonStop},
				Usage:   llm.Usage{InputTokens: 76_000},
			}
		},
	)
	client := llm.NewClient()
	client.Register(adapter)

	s := newEarlyCompactTestSession(t, "deepseek-4.1-flash", 128_000, withClient(client), withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		NonInteractive: true,
	}))
	seedFoldableTurns(t, s, 10)
	recordUsedTokens(t, s, 20_000)

	if _, err := s.ProcessInput(context.Background(), "analyze without tools", nil); err != nil {
		t.Fatalf("ProcessInput turn 1: %v", err)
	}
	if len(reqs) != 1 {
		t.Fatalf("turn 1 model requests = %d, want 1 (must not trigger extra model call)", len(reqs))
	}
	if _, err := s.ProcessInput(context.Background(), "next question", nil); err != nil {
		t.Fatalf("ProcessInput turn 2: %v", err)
	}
	if len(reqs) != 2 {
		t.Fatalf("total model requests = %d, want 2", len(reqs))
	}

	text := nonSystemRequestText(reqs[1])
	if !strings.Contains(text, `"name":"compact_context"`) || !strings.Contains(text, "note_to_self") {
		t.Fatalf("next-turn request after tool-free threshold crossing missed early compact_context disclosure:\n%s", text)
	}
}

func TestEarlyCompactDisclosure_BatchedTaskCompletionWithReadFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// The read adds ~9k to a 10k baseline, crossing the 16,750 seam but staying below 37k mid-task.
	if err := os.WriteFile(filepath.Join(dir, "batch.txt"), []byte(strings.Repeat("batched context line!\n", 1650)), 0o600); err != nil {
		t.Fatal(err)
	}

	var reqs []llm.Request
	adapter := newFakeAdapter("gw",
		func(req llm.Request) llm.Response {
			reqs = append(reqs, req)
			resp := agenttest.ToolCallResponse(
				llm.ToolCallData{
					ID:        "done-1",
					Name:      "task_list",
					Type:      "function",
					Arguments: []byte(`{"update":[{"id":1,"status":"done"}]}`),
				},
				llm.ToolCallData{
					ID:        "read-batch",
					Name:      "read_file",
					Type:      "function",
					Arguments: []byte(`{"file_path":"batch.txt","intent":"Read file for next task"}`),
				},
			)
			resp.Usage = llm.Usage{InputTokens: 10_000}
			return resp
		},
		func(req llm.Request) llm.Response {
			reqs = append(reqs, req)
			resp := agenttest.FinalResponse("all set")
			resp.Usage = llm.Usage{InputTokens: 20_000}
			return resp
		},
	)
	client := llm.NewClient()
	client.Register(adapter)

	prof := withContextWindow(newOpenAICompatProfile("gw", "deepseek-4.1-flash", 0), 64_000)
	s, err := NewSession(client, prof, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:        t.TempDir(),
		NonInteractive:  true,
		TurnEndsProcess: true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	drainSessionEvents(s)
	seedFoldableTurns(t, s, 10)

	// Seed 2 tasks so completing task 1 leaves actionable task 2 remaining.
	addRes := s.execTool(context.Background(), llm.ToolCallData{
		ID:   "seed-tasks",
		Name: "task_list",
		Arguments: json.RawMessage(`{"add":[
			{"description":"step 1","prompt":"do step 1"},
			{"description":"step 2","prompt":"do step 2"}
		]}`),
	}, "")
	if addRes.IsError {
		t.Fatalf("task_list add failed: %s", addRes.Output)
	}
	_ = s.drainSteering()

	if _, err := s.ProcessInput(context.Background(), "finish step 1 and read batch.txt", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if len(reqs) != 2 {
		t.Fatalf("model request count = %d, want 2", len(reqs))
	}
	text := nonSystemRequestText(reqs[1])
	if !strings.Contains(text, `"name":"compact_context"`) || !strings.Contains(text, "note_to_self") {
		t.Fatalf("second request after batched task_list+read_file crossing 16,750 seam missed early disclosure:\n%s", text)
	}
}

func TestSetPinnedNote_AndClear(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.setPinnedNote("remember the API signature")
	if got := s.pinnedNote(); got != "remember the API signature" {
		t.Fatalf("note not stored: %q", got)
	}
	s.setPinnedNote("")
	if got := s.pinnedNote(); got != "" {
		t.Fatalf("empty note should clear: %q", got)
	}
}

func TestRequestForceCompact_OnePerRound(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	if err := s.requestForceCompact("drop logs"); err != nil {
		t.Fatalf("first request should succeed: %v", err)
	}
	if err := s.requestForceCompact("drop more"); err == nil {
		t.Fatal("second request in the same round must error")
	}
	instr, ok := s.takeForceRequest()
	if !ok || instr != "drop logs" {
		t.Fatalf("takeForceRequest = %q,%v", instr, ok)
	}
	if err := s.requestForceCompact("next round"); err != nil {
		t.Fatalf("after consume, a new request should succeed: %v", err)
	}
}

func TestApplyPendingForceCompact_CompactsWithNote(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	seedSessionHistory(t, s, 14) // >PreserveRecentTurns ordinary turns
	const note = "REMEMBER: API is Foo(ctx, id)"
	s.setPinnedNote(note)
	if err := s.requestForceCompact("drop the file dumps"); err != nil {
		t.Fatal(err)
	}

	s.applyPendingForceCompact(context.Background())

	if _, ok := s.takeForceRequest(); ok {
		t.Fatal("force request should be consumed by applyPendingForceCompact")
	}
	h := currentHistory(t, s)
	if len(h) >= 14 {
		t.Fatalf("history not compacted: %d turns remain", len(h))
	}
	requireNoteHandoffs(t, h, note, 1)
	if s.pinnedNote() != "" {
		t.Fatalf("note must be cleared after the compaction consumed it, still have %q", s.pinnedNote())
	}
}

func TestApplyPendingForceCompact_NoRequest_NoOp(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	seedSessionHistory(t, s, 14)
	before := len(currentHistory(t, s))
	s.applyPendingForceCompact(context.Background()) // no pending request
	if len(currentHistory(t, s)) != before {
		t.Fatal("with no pending request, applyPendingForceCompact must be a no-op")
	}
}

// assertInFlightBaselineAfterFold seeds the numbered history, marks the third
// turn from the end as the in-flight boundary, runs fold, and verifies the
// post-fold boundary names that same turn's actual position by content.
func assertInFlightBaselineAfterFold(t *testing.T, withGoalSteering bool, fold func(*Session) error) {
	t.Helper()
	s := newTestSession(t)
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual checkpoint fold
	if withGoalSteering {
		s.getOrCreateGoalStore().Set("Ship the feature", time.Now()) // goalCompactionSteering injects 1 turn, unconsumed, every fold
	}

	preHistory := currentHistory(t, s)
	baselineIdx := len(preHistory) - 3 // last 3 turns simulate the in-flight turn
	baselineText := preHistory[baselineIdx].Message.Text()
	s.mu.Lock()
	s.turnBoundaries.InFlight = baselineIdx
	s.mu.Unlock()

	if err := fold(s); err != nil {
		t.Fatalf("fold: %v", err)
	}

	postHistory := currentHistory(t, s)
	if len(postHistory) >= len(preHistory) {
		t.Fatalf("test setup didn't force an actual fold: history len %d -> %d", len(preHistory), len(postHistory))
	}
	wantBaseline := indexOfTurnText(postHistory, baselineText)
	if wantBaseline < 0 {
		t.Fatalf("in-flight turn %q did not survive the fold — test setup invalid", baselineText)
	}

	s.mu.Lock()
	gotBaseline := s.turnBoundaries.InFlight
	s.mu.Unlock()

	if gotBaseline != wantBaseline {
		t.Errorf("replay.Boundaries.InFlight = %d after a %d-turn fold (history %d -> %d), want %d (the in-flight turn's actual post-fold index)",
			gotBaseline, len(preHistory)-len(postHistory), len(preHistory), len(postHistory), wantBaseline)
	}
}

// TestApplyPendingForceCompact_AdjustsTurnHistoryBaselineOnFold pins issue
// #798 (folded into #634): applyPendingForceCompact — the agent's own
// compact_context tool, run at every round tail (session_lifecycle.go) — runs
// the identical ForceCompact fold as the content-filter retry path
// (handleModelError's modelErrorContentFilterRetry, already fixed) but was
// never wired to the paired boundary shrink, so replay.Boundaries.InFlight silently
// drifted right every time an agent self-compacted mid-turn via
// compact_context — the exact symptom issue #634 was filed to eliminate,
// reachable through a third path. Ground-truthed the same way as the
// content-filter and ManageContext pins: find the in-flight turn's actual
// post-fold position by content, not a hand-derived formula.
// testApplyPendingForceCompactAdjustsBaseline parameterizes
// TestApplyPendingForceCompact_AdjustsTurnHistoryBaselineOnFold with an
// injected-steering variant, mirroring testContentFilterRecoveryAdjustsBaseline
// and testManageContextShrinksBaselineOnFold: withGoalSteering activates a
// goal before the fold so goalCompactionSteering injects one turn through
// runPreCompactHook, verifying the injected count is correctly threaded
// through this entry point too, not just the two already covered.
func testApplyPendingForceCompactAdjustsBaseline(t *testing.T, withGoalSteering bool) {
	t.Helper()
	assertInFlightBaselineAfterFold(t, withGoalSteering, func(s *Session) error {
		if err := s.requestForceCompact("drop the file dumps"); err != nil {
			return err
		}
		s.applyPendingForceCompact(context.Background())
		return nil
	})
}

func TestApplyPendingForceCompact_AdjustsTurnHistoryBaselineOnFold(t *testing.T) {
	t.Parallel()
	testApplyPendingForceCompactAdjustsBaseline(t, false)
}

func TestApplyPendingForceCompact_AdjustsTurnHistoryBaselineOnFold_WithInjectedSteering(t *testing.T) {
	t.Parallel()
	testApplyPendingForceCompactAdjustsBaseline(t, true)
}

// newBlockingFoldSession builds a session whose first cheap-model summary call
// blocks until proceed is called, so a test can observe or mutate history
// while a fold is in flight. Later summary calls complete immediately, and
// blockedSummary names the summary the blocked attempt returns.
func newBlockingFoldSession(t *testing.T, provider, blockedSummary string, opts ...sessionOpt) (*Session, <-chan struct{}, func()) {
	t.Helper()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var calls atomic.Int32
	s := newScriptedSummaryCompactSession(t, provider, func(llm.Request) llm.Response {
		if calls.Add(1) == 1 {
			close(entered)
			<-proceed
		}
		summary := blockedSummary
		if summary == "" {
			summary = "summary"
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\n" + summary + "\n[END SUMMARY]")}
	}, opts...)
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual checkpoint fold, and ForceCompact always attempts Layer 2 given a real client
	return s, entered, func() { close(proceed) }
}

// TestApplyPendingForceCompact_PreservesConcurrentAppendDuringSlowFold pins
// merge-back for applyPendingForceCompact (the agent's own compact_context
// tool, run at every round tail): it snapshots s.history and folds UNLOCKED
// (ForceCompact's Layer 2 summarization can be slow), so republishing the
// snapshot unconditionally would silently drop a turn appended to s.history
// by another goroutine while the fold ran (e.g. a queued tool result), which
// sits past the snapshot's length — the same data-loss class Compact()
// guards against.
//
// No sleep-based synchronization: a scripted cheap-model adapter blocks on a
// channel inside Layer 2's LLM call, mirroring
// TestSessionCompact_PreservesConcurrentAppendDuringSlowFold's approach for
// this different entry point.
func TestApplyPendingForceCompact_PreservesConcurrentAppendDuringSlowFold(t *testing.T) {
	t.Parallel()
	const blockingProvider = "apfc-blocking-cheap"
	s, entered, proceed := newBlockingFoldSession(t, blockingProvider, "")

	if err := s.requestForceCompact("drop the file dumps"); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		s.applyPendingForceCompact(context.Background())
		close(done)
	}()

	<-entered // the fold is now blocked inside Layer 2's LLM call, past its unlocked snapshot

	const concurrentText = "concurrent append during self-compact fold"
	s.mu.Lock()
	s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User(concurrentText)))
	s.mu.Unlock()

	proceed() // let the fold finish
	<-done

	if indexOfTurnText(currentHistory(t, s), concurrentText) < 0 {
		t.Fatal("turn appended to s.history while applyPendingForceCompact's fold ran unlocked did not survive publication")
	}
}

// TestSessionCompact_AdjustsTurnHistoryBaselineOnFold pins Session.Compact()
// (the /compact command) as a mid-turn publisher: the server exposes
// /compact while a thread is active, and askPendingCount()>0 — Compact's
// only guard — does not check whether a round loop is active, so a mid-turn
// Compact() is reachable the same way applyPendingForceCompact and the
// content-filter retry are. It runs the identical ForceCompact fold as those
// two and must apply the paired boundary shrink the same way; ground-truthed
// the same way as the other three entry points.
func TestSessionCompact_AdjustsTurnHistoryBaselineOnFold(t *testing.T) {
	t.Parallel()
	assertInFlightBaselineAfterFold(t, false, func(s *Session) error {
		return s.Compact(context.Background())
	})
}

// TestSessionCompact_PreservesConcurrentAppendDuringSlowFold pins merge-back
// for Compact(): it snapshots s.history and folds UNLOCKED (ForceCompact's
// Layer 2 summarization can be slow -- a real LLM call), so republishing the
// snapshot unconditionally would drop a turn appended to s.history by
// another goroutine while the fold is in flight (e.g. a concurrent tool
// result), which sits past the snapshot's length. The baseline wiring makes
// every ForceCompact/ManageContext caller load-bearing, so this is a real
// defect class, not a theoretical one.
//
// No sleep-based synchronization: a scripted cheap-model adapter blocks on a
// channel inside Layer 2's LLM call (a real seam ForceCompact always reaches
// given a real client and >PreserveRecentTurns history -- see
// seedNumberedSessionHistory's callers elsewhere in this file), so the test
// deterministically controls exactly when the concurrent append happens
// relative to the fold's unlocked window.
func TestSessionCompact_PreservesConcurrentAppendDuringSlowFold(t *testing.T) {
	t.Parallel()
	const blockingProvider = "compact-blocking-cheap"
	s, entered, proceed := newBlockingFoldSession(t, blockingProvider, "")

	compactErr := make(chan error, 1)
	go func() {
		compactErr <- s.Compact(context.Background())
	}()

	<-entered // the fold is now blocked inside Layer 2's LLM call, past its unlocked snapshot

	const concurrentText = "concurrent append during fold"
	s.mu.Lock()
	s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User(concurrentText)))
	s.mu.Unlock()

	proceed() // let the fold finish

	if err := <-compactErr; err != nil {
		t.Fatalf("Compact: %v", err)
	}

	if indexOfTurnText(currentHistory(t, s), concurrentText) < 0 {
		t.Fatal("turn appended to s.history while Compact's fold ran unlocked did not survive publication")
	}
}

// TestSessionCompact_DoesNotClobberConcurrentCompaction pins conflict
// detection against a COMPETING fold, not just an ordinary append: a
// length-based merge that only checks whether s.history GREW past the
// snapshot length is insufficient, since a competing fold can leave s.history
// the same length (or shorter) while replacing its content entirely -- a
// stale snapshot would then unconditionally win, silently discarding the
// competing fold's work.
//
// Fold A snapshots and then blocks inside its Layer 2 LLM call. While
// blocked, a competing fold's publish is simulated directly via
// publishFoldedHistory -- the same primitive any real competing publisher
// (applyPendingForceCompact, the content-filter retry, or another Compact()
// call landing first) goes through, so this exercises exactly the conflict
// this fix protects against without needing a second concurrent LLM call.
// (A second real ForceCompact racing the same cheap-model route would itself
// serialize behind A's in-flight call via singlecall.Caller's single-flight
// probe -- a real, separate mechanism this test must not fight to stay
// focused on the history-publication race.) A is then unblocked, finds its
// publish conflicts with the competing one (s.historyRevision moved), and --
// via foldWithForceCompact's built-in retry -- re-folds against the
// now-current (competitor-published) history and publishes that instead. No
// sleep-based synchronization: the adapter blocks only until the test
// signals it.
func TestSessionCompact_DoesNotClobberConcurrentCompaction(t *testing.T) {
	t.Parallel()
	const blockingProvider = "compact-race-blocking-cheap"
	s, entered, proceed := newBlockingFoldSession(t, blockingProvider, "A's stale first-attempt summary")

	errA := make(chan error, 1)
	go func() {
		errA <- s.Compact(context.Background()) // fold A: blocks inside its Layer 2 call
	}()

	<-entered // A is now blocked inside its Layer 2 call, past its unlocked snapshot

	// Simulate a competing fold's publish landing first, directly through
	// publishFoldedHistory -- the same seam every real ForceCompact/
	// ManageContext caller now shares.
	const competingMarker = "competing fold's published summary"
	competingResult := []schema.Turn{
		schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\n"+competingMarker+"\n[END SUMMARY]")),
	}
	s.mu.Lock()
	snapLen := len(s.history)
	snapRevision := s.historyRevision
	_, publishedCompeting := s.publishFoldedHistory(snapLen, snapRevision, competingResult)
	revisionAfterCompeting := s.historyRevision
	s.mu.Unlock()
	if !publishedCompeting {
		t.Fatal("test setup: the simulated competing publish itself unexpectedly conflicted")
	}

	proceed() // let A's blocked call return its (now-stale) result

	if err := <-errA; err != nil {
		t.Fatalf("Compact (A): %v", err)
	}

	final := currentHistory(t, s)
	foundCompeting := false
	for _, turn := range final {
		text := turn.Message.Text()
		if strings.Contains(text, "A's stale first-attempt summary") {
			t.Fatal("A's stale first-attempt summary reached s.history — it should have conflicted and retried instead of clobbering the competing publish")
		}
		if strings.Contains(text, competingMarker) {
			foundCompeting = true
		}
	}
	if !foundCompeting {
		t.Fatal("the competing fold's published content is gone — A's retry should have carried it forward (it's a single turn, well within PreserveRecentTurns, so A's retry fold cannot legitimately absorb it into a new checkpoint/summary either)")
	}

	s.mu.Lock()
	finalRevision := s.historyRevision
	s.mu.Unlock()
	if finalRevision < revisionAfterCompeting+1 {
		t.Fatalf("historyRevision = %d after the competing publish (%d) and A's retry; want at least %d — A's conflict should have produced a retried publish, not a silent no-op",
			finalRevision, revisionAfterCompeting, revisionAfterCompeting+1)
	}
}

// TestSessionCompact_DoesNotResurrectConcurrentlyRemovedAttentionTurn pins
// historyRevision's coverage of non-append mutations:
// removeUnverifiedDelegateAttentionTurn deleting a turn must bump it, because
// a fold snapshotted BEFORE such a removal still has the removed turn in its
// (stale) working copy -- with an unmoved revision, publishFoldedHistory's
// equality check would pass and the publish would resurrect the turn the
// removal deliberately discarded.
//
// Drives Compact() blocked mid-fold (past its unlocked snapshot, which still
// contains the turn), removes the turn via
// removeUnverifiedDelegateAttentionTurn while blocked (bumping
// historyRevision, per this round's fix), then unblocks: the fold must
// detect the conflict, retry against the now-current (turn already removed)
// history, and publish a result that does NOT resurrect it.
func TestSessionCompact_DoesNotResurrectConcurrentlyRemovedAttentionTurn(t *testing.T) {
	t.Parallel()
	const blockingProvider = "compact-attention-blocking-cheap"
	s, entered, proceed := newBlockingFoldSession(t, blockingProvider, "") // the removed turn below (appended last) survives the fold as a distinct, preserved turn

	unverified := schema.NewTurn(schema.TurnSteering, llm.User("unverified delegate attention turn"))
	unverified.AttentionID = "att-1"
	s.mu.Lock()
	s.history = append(s.history, unverified)
	s.mu.Unlock()

	errA := make(chan error, 1)
	go func() {
		errA <- s.Compact(context.Background()) // blocks inside its first Layer 2 call, past its unlocked snapshot
	}()

	<-entered

	s.removeUnverifiedDelegateAttentionTurn(unverified)

	// Ground truth: the removal itself is synchronous and unconditional --
	// verify it actually took effect before trusting the rest of the test.
	for _, turn := range currentHistory(t, s) {
		if turn.AttentionID == "att-1" {
			t.Fatal("test setup: removeUnverifiedDelegateAttentionTurn did not remove the turn")
		}
	}

	proceed() // let the blocked fold's first attempt finish (its retry, if any, answers immediately)

	if err := <-errA; err != nil {
		t.Fatalf("Compact: %v", err)
	}

	for _, turn := range currentHistory(t, s) {
		if turn.AttentionID == "att-1" {
			t.Fatal("the concurrently-removed attention turn was resurrected by a fold that snapshotted before the removal")
		}
	}
}

// TestFoldConflict_LosingAttemptDoesNotConsumeSideEffects pins side-effect
// staging: a fold attempt must not commit its side effects (pinned note
// consumption, transcript writes for its own steering turn) before the
// publish decision, or a losing attempt would clear the pinned note and write
// a transcript entry for a compaction that never took effect, and the retry
// that eventually wins would find the note already gone.
//
// Drives Compact() blocked mid-fold on its first attempt (which has already
// run runPreCompactHook, handing the note off into its own soon-to-be-
// discarded fold content) -- verifies the note and the transcript are
// untouched while that attempt is still in flight and hasn't published.
// Forces it to lose via a simulated competing publish, then unblocks:
// Compact()'s built-in retry re-folds against the now-current history and
// wins, and ONLY THEN must the note be consumed and the transcript entry
// written -- exactly once.
func TestFoldConflict_LosingAttemptDoesNotConsumeSideEffects(t *testing.T) {
	t.Parallel()
	const blockingProvider = "fold-side-effects-blocking-cheap"
	dir := t.TempDir()
	s, entered, proceed := newBlockingFoldSession(t, blockingProvider, "", withStateDir(dir))

	const note = "REMEMBER: the API signature"
	s.setPinnedNote(note)

	recordedTurns := func() []schema.Turn {
		var turns []schema.Turn
		for _, entry := range transcripttest.ReadPersistedEntries(t, dir, s.ID()) {
			turns = append(turns, entry.Turn)
		}
		return turns
	}

	errA := make(chan error, 1)
	go func() {
		errA <- s.Compact(context.Background()) // blocks inside its first attempt's Layer 2 call, AFTER runPreCompactHook already handed the note off into that attempt's own (soon-to-be-discarded) fold content
	}()

	<-entered

	// Nothing has published yet -- this attempt's side effects must still be
	// staged, not committed.
	if s.pinnedNote() == "" {
		t.Fatal("the pinned note was cleared before any fold won publication -- a losing attempt's side effects must not commit eagerly")
	}
	requireNoteHandoffs(t, recordedTurns(), note, 0)

	// Force the in-flight attempt to lose: a competing fold publishes first,
	// directly through publishFoldedHistory -- the same seam any real
	// competing publisher goes through.
	s.mu.Lock()
	snapLen := len(s.history)
	snapRevision := s.historyRevision
	_, competingOK := s.publishFoldedHistory(snapLen, snapRevision, []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("competing"))})
	s.mu.Unlock()
	if !competingOK {
		t.Fatal("test setup: competing publish itself conflicted")
	}

	proceed() // let the blocked (losing) attempt's LLM call return; Compact()'s built-in retry then re-folds against the competing publish's result and wins

	if err := <-errA; err != nil {
		t.Fatalf("Compact: %v", err)
	}

	// The winning retry -- not the losing first attempt -- must be what
	// consumed the note, exactly once: gone from s.pinnedNote(), handed off
	// exactly once into the published history, and written to the
	// transcript exactly once.
	if s.pinnedNote() != "" {
		t.Fatalf("note must be consumed by the winning retry, still have %q", s.pinnedNote())
	}
	requireNoteHandoffs(t, currentHistory(t, s), note, 1)
	requireNoteHandoffs(t, recordedTurns(), note, 1)
}

// TestPinnedNote_MetaRoundTrip verifies that setPinnedNote is captured by Meta()
// and survives a JSON marshal/unmarshal round-trip (the wire format used by
// SaveSessionMeta/LoadSessionMeta).
func TestPinnedNote_MetaRoundTrip(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.setPinnedNote("REMEMBER: resume me")
	meta := s.Meta()
	if meta.PinnedNote != "REMEMBER: resume me" {
		t.Fatalf("meta.PinnedNote = %q", meta.PinnedNote)
	}
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	var back schema.SessionMeta
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.PinnedNote != "REMEMBER: resume me" {
		t.Fatalf("json round-trip lost the note: %q", back.PinnedNote)
	}
}

// TestPinnedNote_SurvivesResume verifies that PinnedNote is restored when a
// session is reconstructed via RestoreSessionFromMeta. It uses the same
// RestoreSessionFromMeta helper that the real resume path uses, with a
// SessionMeta carrying PinnedNote set directly (mirroring how
// LoadSessionMeta would return it after SaveSessionMeta wrote it).
func TestPinnedNote_SurvivesResume(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	stateDir := t.TempDir()

	meta := schema.SessionMeta{
		ID:         "resume-pinned-note",
		ProfileID:  "openai",
		Model:      "gpt-5.2",
		PinnedNote: "REMEMBER: resume me",
	}

	restored, err := RestoreSessionFromMeta(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, stateDir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer restored.Close()

	if got := restored.pinnedNote(); got != "REMEMBER: resume me" {
		t.Fatalf("PinnedNote after resume = %q, want %q", got, "REMEMBER: resume me")
	}
}
func seedSelfCompactHistory(sess *Session, n int) []schema.Turn {
	hist := makeSteeringSeed(n)
	sess.mu.Lock()
	sess.history = hist
	sess.mu.Unlock()
	return hist
}

// An elicited note pins once and suppresses repeat elicitation for the cycle.
func TestMaybeElicitNoteBeforeCompaction_PinsElicitedNote(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	drainSessionEvents(sess)
	// Force "compaction imminent" and a non-empty foldable prefix.
	sess.contextMgr.CheckpointThreshold = 0
	sess.contextMgr.PreserveRecentTurns = 0
	hist := seedSelfCompactHistory(sess, 3)

	var gotFoldable int
	sess.elicitNoteFn = func(_ context.Context, foldable []schema.Turn) (string, error) {
		gotFoldable = len(foldable)
		return "KEEP_THIS_VERBATIM", nil
	}
	sess.maybeElicitNoteBeforeCompaction(context.Background(), hist, 0)
	if gotFoldable != 3 {
		t.Fatalf("foldable len = %d, want 3", gotFoldable)
	}
	if got := sess.pinnedNote(); got != "KEEP_THIS_VERBATIM" {
		t.Fatalf("PinnedNote = %q, want elicited note", got)
	}

	// A second call is a no-op: the note is already pinned (per-cycle latch).
	sess.elicitNoteFn = func(_ context.Context, _ []schema.Turn) (string, error) {
		t.Fatal("elicit must not run when a note is already pinned")
		return "", nil
	}
	sess.maybeElicitNoteBeforeCompaction(context.Background(), hist, 0)
}

func TestMaybeElicitNoteBeforeCompaction_ErrorWarns(t *testing.T) {
	t.Parallel()
	warningFor := func(err error, source diagnostic.Source) string {
		t.Helper()
		sess := newSession(t)
		warnings := newChanCollector()
		go warnings.drain(sess)
		sess.contextMgr.CheckpointThreshold = 0
		sess.contextMgr.PreserveRecentTurns = 0
		hist := seedSelfCompactHistory(sess, 2)
		calls := 0
		sess.elicitNoteFn = func(_ context.Context, foldable []schema.Turn) (string, error) {
			calls++
			if len(foldable) != len(hist) {
				t.Errorf("elicited over %d turns, want %d", len(foldable), len(hist))
			}
			return "", err
		}
		sess.maybeElicitNoteBeforeCompaction(context.Background(), hist, 0)
		if note := sess.pinnedNote(); calls != 1 || note != "" {
			t.Errorf("elicitation calls = %d, pinned note = %q; want one failed attempt and no note", calls, note)
		}
		sess.Close()
		<-warnings.done
		got := warnings.warnings()
		if len(got) != 1 {
			t.Fatalf("want one %s warning, got %+v", source, got)
		}
		w := got[0]
		if w.Source != string(source) || strings.TrimSpace(w.Message) == "" ||
			strings.TrimSpace(w.Title) == "" || strings.TrimSpace(w.Hint) == "" {
			t.Fatalf("want a structured %s warning, got %+v", source, w)
		}
		return w.Message
	}
	generic := warningFor(errors.New("boom"), diagnostic.SourceEvener)
	timeout := warningFor(llm.NewRequestTimeoutError("fixture-note-provider", "fixture-note-timeout", nil), diagnostic.SourceProvider)
	if generic != timeout {
		t.Error("the bare elicitation warning changed with the error cause")
	}
}

func TestMaybeElicitNoteBeforeCompaction_FiresWhenEnabledAndHighPressure(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	// on by default (no flag needed)
	s.elicitNoteFn = func(ctx context.Context, h []schema.Turn) (string, error) { return "STUB elicited note", nil }
	seedSessionHistory(t, s, 10)
	forcePressureAbove(t, s, s.contextMgr.CheckpointThreshold)

	s.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s), 0)
	if got := s.pinnedNote(); got != "STUB elicited note" {
		t.Fatalf("expected elicited note pinned, got %q", got)
	}
}

func TestMaybeElicitNoteBeforeCompaction_NoopWhenLowPressure(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.elicitNoteFn = func(ctx context.Context, h []schema.Turn) (string, error) { return "SHOULD NOT FIRE", nil }
	seedSessionHistory(t, s, 10)

	// low pressure (below CheckpointThreshold) — no compaction imminent
	s.contextMgr.RecordInputTokens(1, len(currentHistory(t, s)), "") // ~0 pressure
	s.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s), 0)
	if s.pinnedNote() != "" {
		t.Fatal("low pressure: no compaction imminent, should not elicit")
	}
}

func TestMaybeElicitNoteBeforeCompaction_AttentionResolutionDoesNotCreateFoldableHistory(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	called := false
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) {
		called = true
		return "should not be elicited", nil
	}
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("must stay")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent answer")),
	}
	for i := range 6 {
		marker := delegateAttentionResolutionTurn(fmt.Sprintf("private-%d", i), attentionfold.Consumed)
		history = append(history, marker)
	}
	history = append(history, schema.NewTurn(schema.TurnUserInput, llm.User("latest")))
	s.contextMgr.RecordInputTokens(s.contextMgr.EstimateUsage(nil, 0).Window, len(history), "")
	s.maybeElicitNoteBeforeCompaction(context.Background(), history, 0)
	if called {
		t.Fatal("private resolution markers created a lossy foldable prefix")
	}
}

// TestMaybeElicitNoteBeforeCompaction_SkipsWhenNoteAlreadySet proves the
// don't-overwrite rule: with a note already set (e.g. the agent's compact-tool
// note), high pressure must NOT trigger elicitation — the agent's note wins, and
// the side LLM call is skipped (the per-compaction latch).
func TestMaybeElicitNoteBeforeCompaction_SkipsWhenNoteAlreadySet(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	called := false
	s.elicitNoteFn = func(ctx context.Context, h []schema.Turn) (string, error) {
		called = true
		return "ELICITED — SHOULD NOT REPLACE", nil
	}
	s.setPinnedNote("AGENT'S OWN NOTE")
	seedSessionHistory(t, s, 10)
	forcePressureAbove(t, s, s.contextMgr.CheckpointThreshold)

	s.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s), 0)
	if called {
		t.Fatal("elicitor must not be called when a note is already set")
	}
	if got := s.pinnedNote(); got != "AGENT'S OWN NOTE" {
		t.Fatalf("agent note must be preserved, got %q", got)
	}
}

// TestMaybeNudgeSelfCompact_NudgesOnceThenLatches covers the WarnThreshold
// nudge and its per-compaction latch.
func TestMaybeNudgeSelfCompact_NudgesOnceThenLatches(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	drainSessionEvents(sess)
	sess.contextMgr.WarnThreshold = 0
	seedSelfCompactHistory(sess, 2)

	if !sess.maybeNudgeSelfCompact(0) {
		t.Fatal("first nudge did not fire")
	}
	if sess.maybeNudgeSelfCompact(0) {
		t.Fatal("second nudge fired despite latch")
	}
	steered := sess.drainSteering()
	if len(steered) != 1 || !strings.Contains(steered[0].Text, "compact_context") {
		t.Fatalf("steered = %+v, want a single self-compact nudge naming compact_context", steered)
	}
}

func TestNudge_FiresOnceUntilCompaction(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	forcePressureAbove(t, s, s.contextMgr.WarnThreshold)

	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge should fire when pressure crosses WarnThreshold and latch is clear")
	}
	// The nudge must reach the model: it is queued as steering, which the round
	// loop drains into history before the next model call.
	if got := s.SteeringQueueSnapshot(); len(got) != 1 || !strings.Contains(got[0].Text, "compact_context") {
		t.Fatalf("nudge did not queue a steering message naming the compact_context tool: %+v", got)
	}
	if s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge must not re-fire until after a compaction")
	}

	// A compaction resets the latch.
	if err := s.requestForceCompact(""); err != nil {
		t.Fatal(err)
	}
	s.applyPendingForceCompact(context.Background())
	forcePressureAbove(t, s, s.contextMgr.WarnThreshold)
	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge should fire again after a compaction reset the latch")
	}
}

// TestNudge_ResetsOnSessionCompact verifies Session.Compact (the idle/explicit
// path, distinct from applyPendingForceCompact) also clears the latch so the
// nudge can fire again afterward.
func TestNudge_ResetsOnSessionCompact(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	forcePressureAbove(t, s, s.contextMgr.WarnThreshold)
	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge should fire on first crossing")
	}
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	forcePressureAbove(t, s, s.contextMgr.WarnThreshold)
	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge should fire again after Session.Compact reset the latch")
	}
}

// TestNudge_ResetsOnAutomaticCompaction verifies that the nudge latch resets via
// the shared compactionEmitFunc path — the same emit site used by ALL compaction
// paths (auto ManageContext, content-filter recovery, and both force paths).
// Driving the shared emit site directly is the correct test: it proves the reset
// is wired to the mechanism that every path flows through, not just the force paths.
func TestNudge_ResetsOnAutomaticCompaction(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	// Arm the latch as if a nudge already fired.
	s.mu.Lock()
	s.nudgedSinceCompact = true
	s.mu.Unlock()

	// Invoke compactionEmitFunc and fire EventContextCompaction through it.
	// This is the shared emit site that all compaction paths (auto, content-filter,
	// and force) route through; the latch reset must live here.
	hist := makeSteeringSeed(2)
	_, emitFn, flush, _ := s.compactionEmitFunc(context.Background(), &hist)
	emitFn(events.EventContextCompaction, events.ContextCompactionData{Layer: "test"})
	flush()

	s.mu.Lock()
	stuck := s.nudgedSinceCompact
	s.mu.Unlock()
	if stuck {
		t.Fatal("nudge latch must reset when EventContextCompaction flows through compactionEmitFunc (auto-compaction path)")
	}
}

// TestNudge_SilentBelowThreshold verifies no nudge fires when pressure is below
// WarnThreshold and the latch stays clear.
func TestNudge_SilentBelowThreshold(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	if s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge must not fire below WarnThreshold")
	}
	s.mu.Lock()
	latched := s.nudgedSinceCompact
	s.mu.Unlock()
	if latched {
		t.Fatal("latch must stay clear when pressure is below threshold")
	}
}

// TestSelfCompactWithoutContextManagerDoesNothing covers the guard for a
// session that has no context manager: nothing is elicited or nudged.
func TestSelfCompactWithoutContextManagerDoesNothing(t *testing.T) {
	t.Parallel()
	sess := &Session{}
	sess.maybeElicitNoteBeforeCompaction(context.Background(), nil, 0)
	if got := sess.pinnedNote(); got != "" {
		t.Fatalf("PinnedNote = %q, want empty", got)
	}
	if sess.maybeNudgeSelfCompact(0) {
		t.Fatal("nudged a session with no context manager")
	}
}
