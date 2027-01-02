package children

import (
	"context"
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestRunDiagnosticsRecordsAttemptAndReminderEvidence(t *testing.T) {
	t.Parallel()

	t.Run("fresh run omits attempt and reports zero flags", func(t *testing.T) {
		t.Parallel()
		ctx, diagnostics := WithRunDiagnostics(context.Background())
		if got := RunDiagnosticsFromContext(ctx); got != diagnostics {
			t.Fatalf("RunDiagnosticsFromContext = %p, want %p", got, diagnostics)
		}
		if got := RunDiagnosticsFromContext(context.Background()); got != nil {
			t.Fatalf("RunDiagnosticsFromContext without evidence = %#v, want nil", got)
		}
		if diagnostics.LastModelAttempt != nil || diagnostics.ReminderDelivered || diagnostics.PriorTurnHitEmptyRetryLimit {
			t.Fatalf("fresh diagnostics = %#v, want absent attempt and false flags", diagnostics)
		}
		payload := marshalDiagnostics(t, diagnostics)
		if _, present := payload["last_model_attempt"]; present {
			t.Fatalf("fresh diagnostics payload gained last_model_attempt: %v", payload)
		}
		if payload["reminder_delivered"] != false || payload["prior_turn_hit_empty_retry_limit"] != false {
			t.Fatalf("fresh diagnostics flags = %v, want false/false", payload)
		}
	})

	t.Run("a fresh run shadows prior generation evidence", func(t *testing.T) {
		t.Parallel()
		firstCtx, first := WithRunDiagnostics(context.Background())
		first.RecordAttempt(llm.FinishReasonStop, true, schema.CumulativeUsage{InputTokens: 1, OutputTokens: 2, TotalTokens: 3})
		first.MarkReminderDelivered(true)
		secondCtx, second := WithRunDiagnostics(firstCtx)
		if got := RunDiagnosticsFromContext(secondCtx); got != second || got == first {
			t.Fatalf("second run diagnostics = %p, want fresh %p distinct from %p", got, second, first)
		}
		if second.LastModelAttempt != nil || second.ReminderDelivered || second.PriorTurnHitEmptyRetryLimit {
			t.Fatalf("second run diagnostics = %#v, want fresh state", second)
		}
		if got := RunDiagnosticsFromContext(firstCtx); got != first {
			t.Fatalf("first run diagnostics = %p, want unchanged %p", got, first)
		}
	})

	t.Run("record attempt replaces the final provider attempt", func(t *testing.T) {
		t.Parallel()
		_, diagnostics := WithRunDiagnostics(context.Background())
		diagnostics.RecordAttempt(llm.FinishReasonStop, true, schema.CumulativeUsage{InputTokens: 1, OutputTokens: 2, TotalTokens: 3})
		diagnostics.RecordAttempt(llm.FinishReasonToolCalls, false, schema.CumulativeUsage{InputTokens: 23, OutputTokens: 7, TotalTokens: 30})
		attempt := diagnostics.LastModelAttempt
		if attempt == nil || attempt.FinishReason != llm.FinishReasonToolCalls || attempt.EmptyContent {
			t.Fatalf("last model attempt = %#v, want non-empty tool calls attempt", attempt)
		}
		wantUsage := schema.CumulativeUsage{InputTokens: 23, OutputTokens: 7, TotalTokens: 30}
		if attempt.AttemptUsage != wantUsage {
			t.Fatalf("attempt usage = %#v, want %#v", attempt.AttemptUsage, wantUsage)
		}
		payload := marshalDiagnostics(t, diagnostics)
		rawAttempt, ok := payload["last_model_attempt"].(map[string]any)
		if !ok {
			t.Fatalf("payload missing last_model_attempt: %v", payload)
		}
		if rawAttempt["finish_reason"] != llm.FinishReasonToolCalls || rawAttempt["empty_content"] != false {
			t.Fatalf("last_model_attempt = %v, want tool calls with empty_content false", rawAttempt)
		}
		rawUsage, ok := rawAttempt["attempt_usage"].(map[string]any)
		if !ok {
			t.Fatalf("last_model_attempt missing attempt_usage: %v", rawAttempt)
		}
		if rawUsage["input_tokens"] != float64(23) || rawUsage["output_tokens"] != float64(7) || rawUsage["total_tokens"] != float64(30) {
			t.Fatalf("attempt_usage = %v, want 23/7/30", rawUsage)
		}
	})

	t.Run("empty attempt keeps empty content and omits absent fields", func(t *testing.T) {
		t.Parallel()
		_, diagnostics := WithRunDiagnostics(context.Background())
		diagnostics.RecordAttempt("", true, schema.CumulativeUsage{})
		rawAttempt, ok := marshalDiagnostics(t, diagnostics)["last_model_attempt"].(map[string]any)
		if !ok {
			t.Fatal("payload missing last_model_attempt")
		}
		if _, present := rawAttempt["finish_reason"]; present {
			t.Fatalf("empty finish_reason present: %v", rawAttempt)
		}
		if _, present := rawAttempt["attempt_usage"]; present {
			t.Fatalf("zero attempt_usage present: %v", rawAttempt)
		}
		if rawAttempt["empty_content"] != true {
			t.Fatalf("empty_content = %v, want true", rawAttempt["empty_content"])
		}
	})

	t.Run("reminder delivery distinguishes prior empty retry exhaustion", func(t *testing.T) {
		t.Parallel()
		_, plain := WithRunDiagnostics(context.Background())
		plain.MarkReminderDelivered(false)
		if !plain.ReminderDelivered || plain.PriorTurnHitEmptyRetryLimit {
			t.Fatalf("plain reminder state = %#v, want delivered without empty-retry evidence", plain)
		}
		_, exhausted := WithRunDiagnostics(context.Background())
		exhausted.MarkReminderDelivered(true)
		if !exhausted.ReminderDelivered || !exhausted.PriorTurnHitEmptyRetryLimit {
			t.Fatalf("exhausted reminder state = %#v, want delivered with empty-retry evidence", exhausted)
		}
		payload := marshalDiagnostics(t, exhausted)
		if payload["reminder_delivered"] != true || payload["prior_turn_hit_empty_retry_limit"] != true {
			t.Fatalf("exhausted reminder payload = %v, want both flags true", payload)
		}
	})
}

func marshalDiagnostics(t *testing.T, diagnostics *RunDiagnostics) map[string]any {
	t.Helper()
	raw, err := json.Marshal(diagnostics)
	if err != nil {
		t.Fatalf("marshal run diagnostics: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode run diagnostics: %v", err)
	}
	return payload
}
