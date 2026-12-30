//go:build evenerfuzz

package naming

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// FuzzSessionNamerInputs checks the raw title, bounded prompt and inferred result
// against the normalization rules, including malformed UTF-8 at the input boundary.
func FuzzSessionNamerInputs(f *testing.F) {
	f.Add("  Fix flaky tests!!!  ", "gpt-5", byte(0))
	f.Add("\"quoted title\"", " claude ", byte(1))
	f.Add(strings.Repeat("界", 100), "", byte(2))
	f.Add("repair the session name fuzzer", "Repair Session Name Fuzzer", byte(0))
	f.Add("[CONTEXT SUMMARY] parser work complete", `  "Parser Work Complete!!!"  `, byte(1))
	f.Add(strings.Repeat("long source ", 700), strings.Repeat("Long Name ", 20), byte(2))
	f.Add("non-ascii input", "\u66f4\u65b0\u4f1a\u8bdd\u6807\u9898", byte(3))
	f.Add("punctuation", "...!!!", byte(4))
	f.Add("", "Empty Source", byte(5))
	f.Fuzz(func(t *testing.T, text, candidate string, mode byte) {
		if len(text) > 16<<10 {
			text = text[:16<<10]
		}
		gotName := sanitizeSessionName(text)
		if gotName != sanitizeSessionName(gotName) {
			t.Fatalf("session-name sanitizer is not idempotent: %q", gotName)
		}
		if utf8.RuneCountInString(gotName) > sessionNameMaxRunes || gotName != strings.TrimSpace(gotName) {
			t.Fatalf("invalid sanitized session name %q", gotName)
		}
		trimmed := trimForSessionNamer(text)
		if utf8.ValidString(text) && !utf8.ValidString(trimmed) {
			t.Fatal("session-namer trimming corrupted valid UTF-8")
		}
		if !strings.Contains(sessionNamerUserPrompt(string(mode), text, ""), trimForSessionNamer(text)) {
			t.Fatal("namer prompt omitted the bounded source text")
		}
		if _, err := Infer(context.Background(), nil, nil, string(mode), text, "", nil); err == nil {
			t.Fatal("session namer accepted a nil client")
		}

		if NormalizeSource(string(mode)) != SourcePrompt {
			t.Fatal("unexpected source normalization")
		}
		candidate = strings.ToValidUTF8(candidate[:min(len(candidate), 6000)], "?")
		if strings.TrimSpace(text) == "" {
			text = "repair fuzz coverage"
		}
		// The pure normalization helpers define the model-facing contract. Repeat
		// them rather than comparing against a hand-written duplicate algorithm.
		source := "unexpected"
		if mode&1 != 0 {
			source = SourceCompaction
		}
		prompt := sessionNamerUserPrompt(source, text, "")
		if again := sessionNamerUserPrompt(source, text, ""); prompt != again {
			t.Fatalf("session namer prompt was not deterministic")
		}
		clean := sanitizeSessionName(candidate)
		if again := sanitizeSessionName(candidate); clean != again {
			t.Fatalf("session name sanitization was not deterministic")
		}
		if utf8.RuneCountInString(clean) > sessionNameMaxRunes {
			t.Fatalf("sanitized name has %d runes, exceeds %d", utf8.RuneCountInString(clean), sessionNameMaxRunes)
		}
		if clean != "" {
			last, _ := utf8.DecodeLastRuneInString(clean)
			if unicode.IsPunct(last) || unicode.IsSpace(last) {
				t.Fatalf("sanitized name retains trailing punctuation or space: %q", clean)
			}
		}
		if len([]rune(trimForSessionNamer(text))) > 4015 { // 4,000 input runes plus the marker.
			t.Fatalf("trimmed model input exceeded its bound")
		}
		if !strings.Contains(prompt, trimForSessionNamer(text)) {
			t.Fatalf("model prompt omitted normalized source text")
		}

		profile := provider.NewOpenAIProfile("gpt-main")
		if mode&2 != 0 {
			profile = provider.WithCheapModel(profile, "gpt-cheap")
		}
		if Enabled(nil) || sessionNamerModel(nil) != "" || configuredSessionNamerModel(nil) != "" {
			t.Fatal("nil profile unexpectedly enabled the namer")
		}
		if !Enabled(provider.NewOpenAIProfile("gpt-main")) {
			t.Fatal("active model did not enable automatic naming")
		}
		if !Enabled(provider.WithCheapModel(provider.NewOpenAIProfile("gpt-main"), "gpt-cheap")) {
			t.Fatal("configured cheap model did not enable automatic naming")
		}

		// Exercise public input guards before constructing a valid scripted call.
		if _, err := Infer(context.Background(), nil, profile, source, text, "", noNamerSleep); err == nil {
			t.Fatal("nil client was accepted")
		}
		if _, err := Infer(context.Background(), llm.NewClient(), nil, source, text, "", noNamerSleep); err == nil {
			t.Fatal("nil profile was accepted")
		}
		if _, err := Infer(context.Background(), llm.NewClient(), profile, source, " ", "", noNamerSleep); err == nil {
			t.Fatal("empty source text was accepted")
		}
		// A record with no model id: the degenerate profile the namer must refuse.
		emptyModel := provider.FromResolved(registry.Resolved{Instance: "openai"}, nil)
		if _, err := Infer(context.Background(), llm.NewClient(), emptyModel, source, text, "", noNamerSleep); err == nil {
			t.Fatal("empty model was accepted")
		}
		failureClient := llm.NewClient()
		failure := errors.New("scripted failure")
		failureClient.Register(&agenttest.ScriptedAdapter{Provider: "openai", FaultResponder: func(llm.Request) error { return failure }})
		if _, err := Infer(context.Background(), failureClient, profile, source, text, "", noNamerSleep); !errors.Is(err, failure) {
			t.Fatalf("scripted provider error = %v", err)
		}
		body, err := json.Marshal(map[string]string{"name": candidate})
		if err != nil {
			t.Fatal(err)
		}
		client := inferenceClient(func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant(string(body))} })
		result, err := Infer(context.Background(), client, profile, source, text, "", noNamerSleep)
		if result.Name != clean || (err != nil) != (clean == "") {
			t.Fatalf("inferred title = %q, %v; sanitized title = %q", result.Name, err, clean)
		}
	})
}
