package llm

import (
	"cmp"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/llm/registry"
)

func resolved(protocol string, caps registry.Caps) registry.Resolved {
	if caps.Fields == nil {
		caps.Fields = registry.Baseline(protocol)
	}
	return registry.Resolved{Protocol: protocol, Caps: caps}
}

func TestShapeRequest_ReasoningOffAndClamp(t *testing.T) {
	t.Parallel()
	req := Request{ReasoningEffort: new("high")}
	got := ShapeRequest(req, resolved(registry.ProtocolOpenAIChat, registry.Caps{Reasoning: new(false)}))
	if got.ReasoningEffort != nil {
		t.Fatal("reasoning = false must clear the effort")
	}
	got = ShapeRequest(req, resolved(registry.ProtocolOpenAIChat, registry.Caps{EffortValues: []string{"low", "medium"}}))
	if got.ReasoningEffort == nil || *got.ReasoningEffort != "medium" {
		t.Fatalf("effort must clamp to the ladder, got %v", got.ReasoningEffort)
	}
	got = ShapeRequest(req, resolved(registry.ProtocolOpenAIChat, registry.Caps{}))
	if got.ReasoningEffort == nil || *got.ReasoningEffort != "high" {
		t.Fatal("an empty ladder passes the effort through")
	}
	got = ShapeRequest(Request{}, resolved(registry.ProtocolAnthropic, registry.Caps{ThinkingAlwaysOn: new(true), EffortValues: []string{"low", "high"}}))
	if got.ReasoningEffort != nil {
		t.Fatal("ShapeRequest never adds an effort the caller did not set")
	}
}

func TestShapeRequest_MaxTokensAndSampling(t *testing.T) {
	t.Parallel()
	req := Request{Temperature: new(0.2), TopP: new(0.9), StopSequences: []string{"a", "b"}}
	got := ShapeRequest(req, resolved(registry.ProtocolOpenAIChat, registry.Caps{MaxOutputTokens: new(4096)}))
	if got.MaxTokens == nil || *got.MaxTokens != 4096 || got.Temperature == nil || got.TopP == nil || len(got.StopSequences) != 2 {
		t.Fatalf("defaults: %+v", got)
	}
	req.MaxTokens = new(10)
	if got := ShapeRequest(req, resolved(registry.ProtocolOpenAIChat, registry.Caps{MaxOutputTokens: new(4096)})); *got.MaxTokens != 10 {
		t.Fatal("a caller's max tokens is kept")
	}
	got = ShapeRequest(req, resolved(registry.ProtocolOpenAIChat, registry.Caps{Sampling: new(false)}))
	if got.Temperature != nil || got.TopP != nil {
		t.Fatal("sampling = false drops temperature and top_p")
	}
	fields := registry.Baseline(registry.ProtocolOpenAIChat)
	fields["temperature"], fields["stop"] = false, false
	got = ShapeRequest(req, resolved(registry.ProtocolOpenAIChat, registry.Caps{Fields: fields}))
	if got.Temperature != nil || got.TopP == nil || got.StopSequences != nil {
		t.Fatalf("fields gate the request-level values: %+v", got)
	}
	gfields := registry.Baseline(registry.ProtocolGoogle)
	gfields["generation_config.top_p"] = false
	got = ShapeRequest(req, resolved(registry.ProtocolGoogle, registry.Caps{Fields: gfields}))
	if got.TopP != nil || got.Temperature == nil || len(got.StopSequences) != 2 {
		t.Fatalf("google paths: %+v", got)
	}
	got = ShapeRequest(req, resolved(registry.ProtocolOpenAIResponses, registry.Caps{}))
	if got.StopSequences != nil {
		t.Fatal("the Responses API has no stop parameter")
	}
	got = ShapeRequest(req, resolved(registry.ProtocolAnthropic, registry.Caps{MaxStopSequences: new(1)}))
	if !reflect.DeepEqual(got.StopSequences, []string{"a"}) {
		t.Fatalf("max_stop_sequences truncates: %v", got.StopSequences)
	}
}

func TestEffortReachesWire_GoogleInteractions(t *testing.T) {
	t.Parallel()
	res := resolved(registry.ProtocolGoogle, registry.Caps{
		ThinkingShape: new("level"),
		EffortValues:  []string{"minimal", "low", "medium", "high", "xhigh"},
	})
	for _, tier := range []string{"minimal", "low", "medium", "high", "xhigh"} {
		if !EffortReachesWire(tier, res) {
			t.Errorf("EffortReachesWire(%q) = false, want true", tier)
		}
	}
	if EffortReachesWire("max", res) {
		t.Error("EffortReachesWire(max) = true, want false (clamps to ceiling)")
	}
	res.Caps.Fields[registry.FieldGoogleThinkingLevel] = false
	if EffortReachesWire("high", res) {
		t.Error("EffortReachesWire with FieldGoogleThinkingLevel=false must be false")
	}
}

func TestShapeRequest_PromptCacheGates(t *testing.T) {
	t.Parallel()
	req := Request{PromptCacheKey: "k", PromptCacheRetention: "24h"}
	fields := registry.Baseline(registry.ProtocolOpenAIResponses)
	fields["prompt_cache_key"] = true
	got := ShapeRequest(req, resolved(registry.ProtocolOpenAIResponses, registry.Caps{Fields: fields}))
	if got.PromptCacheKey != "k" || got.PromptCacheRetention != "" {
		t.Fatalf("two independent gates: %+v", got)
	}
}

func TestShapeRequest_DoesNotMutateInput(t *testing.T) {
	t.Parallel()
	req := Request{Temperature: new(0.2), ReasoningEffort: new("max")}
	_ = ShapeRequest(req, resolved(registry.ProtocolOpenAIChat, registry.Caps{Sampling: new(false), EffortValues: []string{"low"}}))
	if *req.Temperature != 0.2 || *req.ReasoningEffort != "max" {
		t.Fatal("ShapeRequest must not write through the caller's pointers")
	}
}

// registry validates default_effort against its own copy of the effort
// vocabulary, because llm imports registry and cannot be imported back. This
// is the seam that keeps the two lists honest: every level a session accepts
// must parse as a default, and a value the session would reject must not.
func TestDefaultEffortVocabularyMatchesTheSessionVocabulary(t *testing.T) {
	t.Parallel()
	for _, level := range append(ReasoningEffortVocabulary(), ReasoningEffortNone) {
		if err := ValidateReasoningEffort(level); err != nil {
			t.Fatalf("fixture: %q is not a session level: %v", level, err)
		}
		if _, err := registry.ParseConfig([]byte("[providers.x]\ndefault_effort = \"" + level + "\"\n")); err != nil {
			t.Errorf("default_effort = %q: %v", level, err)
		}
	}
	// The disable aliases normalize to "none" before they reach a session, so
	// they are not levels; nor is a retired or misspelled tier.
	for _, bad := range []string{"off", "null", "false", "0", "ultra", "High", ""} {
		if _, err := registry.ParseConfig([]byte("[providers.x]\ndefault_effort = \"" + bad + "\"\n")); err == nil {
			t.Errorf("default_effort = %q parsed, want a refusal", bad)
		}
	}
}

// The registry rank-orders a resolved row's effort ladder with its own copy
// of the session vocabulary's rank, because llm imports registry and cannot
// be imported back. This is the seam that keeps the two orders honest: for
// every level the session ranks, the ladder a resolve serves must order it
// the way ReasoningEffortRank ranks it, and the levels the session cannot
// rank (the off level, a tier outside the vocabulary) must keep their
// authored relative order ahead of the ranked tiers.
func TestResolveServesEffortLaddersInSessionRankOrder(t *testing.T) {
	t.Parallel()
	authored := []string{"max", "turbo", "low", "none", "high", "minimal", "medium", "xhigh"}
	want := append([]string(nil), authored...)
	slices.SortStableFunc(want, func(a, b string) int {
		return cmp.Compare(ReasoningEffortRank(a), ReasoningEffortRank(b))
	})
	path := filepath.Join(t.TempDir(), "providers.toml")
	levels := make([]string, 0, len(authored))
	for _, level := range authored {
		levels = append(levels, strconv.Quote(level))
	}
	config := "[providers.anthropic.models.\"ladder-probe\"]\neffort_values = [" + strings.Join(levels, ", ") + "]\n"
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := registry.Load(
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithConfigPath(path),
		registry.WithOffline(true),
		registry.WithoutCache(),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	res, err := r.Resolve("anthropic/ladder-probe")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !reflect.DeepEqual(res.Caps.EffortValues, want) {
		t.Fatalf("resolved ladder = %v, want %v (authored %v, ordered by the session rank)", res.Caps.EffortValues, want, authored)
	}
}

func TestShapeRequestForcesStoreForPlannedContinuation(t *testing.T) {
	t.Parallel()
	res := resolved(registry.ProtocolOpenAIResponses, registry.Caps{Fields: map[string]bool{"store": true, "previous_response_id": true}})
	req := Request{HistoryMode: HistoryModeResponsesDelta, PreviousResponseID: "resp_1"}
	if got := ShapeRequest(req, res); got.Store == nil || !*got.Store {
		t.Fatal("a planned continuation needs store = true (spec §7.6)")
	}
	explicit := req
	explicit.Store = new(false)
	if got := ShapeRequest(explicit, res); *got.Store {
		t.Fatal("an explicit store decision is never overridden")
	}
	full := Request{HistoryMode: HistoryModeFullHistory}
	if got := ShapeRequest(full, res); got.Store != nil {
		t.Fatal("no continuation, no override")
	}
}

// TestShapeRequestStoreOverrideFollowsTheRowsContinuationSupport pins §7.6's
// definition of a planned continuation: the Responses protocol on a row that
// sends both store and previous_response_id. Nothing else is forced to store.
func TestShapeRequestStoreOverrideFollowsTheRowsContinuationSupport(t *testing.T) {
	t.Parallel()
	req := Request{HistoryMode: HistoryModeResponsesDelta, PreviousResponseID: "resp_1"}
	for _, tc := range []struct {
		name string
		res  registry.Resolved
	}{
		{"chat protocol", resolved(registry.ProtocolOpenAIChat, registry.Caps{Fields: map[string]bool{"store": true, "previous_response_id": true}})},
		{"store off", resolved(registry.ProtocolOpenAIResponses, registry.Caps{Fields: map[string]bool{"store": false, "previous_response_id": true}})},
		{"previous_response_id off", resolved(registry.ProtocolOpenAIResponses, registry.Caps{Fields: map[string]bool{"store": true, "previous_response_id": false}})},
		{"no field table", registry.Resolved{Protocol: registry.ProtocolOpenAIResponses}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShapeRequest(req, tc.res); got.Store != nil {
				t.Fatalf("store = %v, want untouched: the row plans no continuation", *got.Store)
			}
		})
	}
}
