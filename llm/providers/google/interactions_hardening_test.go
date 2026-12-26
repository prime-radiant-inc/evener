package google

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/internal/transport"
)

// interactionSteps builds the response "steps" array from step maps.
func interactionSteps(steps ...map[string]any) []any {
	out := make([]any, len(steps))
	for i, s := range steps {
		out[i] = s
	}
	return out
}

func interactionResponse(id, status string, steps ...map[string]any) map[string]any {
	return map[string]any{"id": id, "status": status, "steps": interactionSteps(steps...)}
}

// Every status the Interactions API emits settles cleanly: the six that finish a
// foreground call map to a FinishReason, the two pending ones report
// ErrPendingInteractionStatus, and only a status Google does not emit lands in
// the unexpected-status bucket.
func TestInteractionStatusMappingCoversEveryEmittedStatus(t *testing.T) {
	t.Parallel()
	textStep := map[string]any{"type": "model_output", "content": []any{map[string]any{"type": "text", "text": "hi"}}}

	for _, tc := range []struct {
		status string
		want   llm.FinishReason
	}{
		{status: "completed", want: llm.FinishReason{Reason: llm.FinishReasonStop, Raw: "completed"}},
		{status: "requires_action", want: llm.FinishReason{Reason: llm.FinishReasonToolCalls, Raw: "requires_action"}},
		{status: "incomplete", want: llm.FinishReason{Reason: llm.FinishReasonLength, Raw: "incomplete"}},
		{status: "budget_exceeded", want: llm.FinishReason{Reason: llm.FinishReasonLength, Raw: "budget_exceeded"}},
		{status: "requires_continuation", want: llm.FinishReason{Reason: llm.FinishReasonLength, Raw: "requires_continuation"}},
		{status: "cancelled", want: llm.FinishReason{Reason: llm.FinishReasonOther, Raw: "cancelled"}},
	} {
		resp, err := fromInteraction(interactionResponse("int_"+tc.status, tc.status, textStep), "gemini-x", nil, "gemini-prod", "gemini-x")
		if err != nil {
			t.Errorf("status %q: fromInteraction error = %v, want clean settlement", tc.status, err)
			continue
		}
		if !reflect.DeepEqual(resp.Finish, tc.want) {
			t.Errorf("status %q: Finish = %+v, want %+v", tc.status, resp.Finish, tc.want)
		}
	}

	for _, status := range []string{"queued", "in_progress"} {
		_, err := fromInteraction(interactionResponse("int_"+status, status, textStep), "gemini-x", nil, "gemini-prod", "gemini-x")
		if !errors.Is(err, ErrPendingInteractionStatus) {
			t.Errorf("status %q: error = %v, want ErrPendingInteractionStatus", status, err)
		}
	}

	if _, err := fromInteraction(interactionResponse("int_failed", "failed", textStep), "gemini-x", nil, "gemini-prod", "gemini-x"); err == nil {
		t.Error(`status "failed": fromInteraction error = nil, want the provider failure surfaced`)
	} else if errors.Is(err, ErrUnexpectedInteractionStatus) {
		t.Errorf(`status "failed": error = %v, want a provider failure rather than an unexpected status`, err)
	}

	if _, err := fromInteraction(interactionResponse("int_odd", "teleported", textStep), "gemini-x", nil, "gemini-prod", "gemini-x"); !errors.Is(err, ErrUnexpectedInteractionStatus) {
		t.Errorf("unknown status: error = %v, want ErrUnexpectedInteractionStatus", err)
	}
}

// A thought step whose text is empty still carries the signature the next
// request must send back, so it survives the response and round-trips into the
// outbound thought step with no summary invented for it.
func TestInteractionEmptyTextThoughtSignatureRoundTrip(t *testing.T) {
	t.Parallel()
	raw := interactionResponse("int_thought", "requires_action",
		map[string]any{"type": "thought", "signature": "sig_empty"},
		map[string]any{"type": "function_call", "id": "call_1", "name": "read_file", "arguments": map[string]any{"path": "a.go"}, "signature": "sig_empty"},
	)
	resp, err := fromInteraction(raw, "gemini-x", nil, "gemini-prod", "gemini-x")
	if err != nil {
		t.Fatalf("fromInteraction: %v", err)
	}
	if len(resp.Message.Content) < 2 || resp.Message.Content[0].Kind != llm.ContentThinking || resp.Message.Content[0].Thinking == nil {
		t.Fatalf("content = %+v, want a leading thought part", resp.Message.Content)
	}
	if thought := resp.Message.Content[0].Thinking; thought.Text != "" || thought.Signature != "sig_empty" {
		t.Fatalf("thought = %+v, want an empty text with sig_empty", thought)
	}

	body := protoBuild(t, llm.Request{Model: "gemini-x", Messages: []llm.Message{resp.Message}}, protoRes(nil))
	steps, _ := body["input"].([]any)
	if len(steps) != 2 {
		t.Fatalf("outbound steps = %s, want thought + function_call", hardeningJSON(t, steps))
	}
	thought, _ := steps[0].(map[string]any)
	if thought["type"] != "thought" || thought["signature"] != "sig_empty" {
		t.Fatalf("outbound thought step = %s, want the empty-text signature kept", hardeningJSON(t, thought))
	}
	if _, hasSummary := thought["summary"]; hasSummary {
		t.Fatalf("outbound thought step = %s, want no summary invented for empty text", hardeningJSON(t, thought))
	}
	call, _ := steps[1].(map[string]any)
	if call["type"] != "function_call" || call["signature"] != "sig_empty" {
		t.Fatalf("outbound function_call = %s, want the signature kept", hardeningJSON(t, call))
	}
}

// An unknown SSE event is forward-compatibility surface, not a failure: it is
// published as a passthrough provider event and the stream still settles.
func TestInteractionUnknownSSEEventPassesThrough(t *testing.T) {
	t.Parallel()
	sse := buildSSE(
		[2]string{"interaction.created", `{"event_type":"interaction.created","interaction":{"id":"int_unknown","status":"in_progress"}}`},
		[2]string{"step.revision", `{"event_type":"step.revision","index":0,"revision":{"kind":"future"}}`},
		[2]string{"", `{"event_type":"interaction.completed","interaction":{"id":"int_unknown","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"hello"}]}]}}`},
		[2]string{"", `[DONE]`},
	)
	resp, events, err := runInteractionsSSETest(t, sse, "gemini-prod", "gemini-x", false)
	if err != nil {
		t.Fatalf("unknown event failed the stream: %v", err)
	}
	if resp.Text() != "hello" {
		t.Fatalf("response text = %q, want hello", resp.Text())
	}
	var passedThrough bool
	for _, ev := range events {
		if ev.Type != llm.StreamEventProviderEvent || ev.Raw == nil {
			continue
		}
		if raw, ok := ev.Raw["revision"].(map[string]any); ok && raw["kind"] == "future" {
			passedThrough = true
		}
	}
	if !passedThrough {
		t.Fatalf("unknown event was not passed through: %+v", events)
	}
}

type repeatChunkReader struct {
	chunk []byte
	n     int
	at    int
}

func (r *repeatChunkReader) Read(p []byte) (int, error) {
	if r.n == 0 {
		return 0, io.EOF
	}
	copied := copy(p, r.chunk[r.at:])
	r.at += copied
	if r.at == len(r.chunk) {
		r.at = 0
		r.n--
	}
	return copied, nil
}

// An event that outgrows the parser's bound ends the stream permanently:
// an unstored interaction stops without retrying the oversized response, and a
// stored one stays pending under its ID.
func TestInteractionOversizedSSEEventFailsTheStream(t *testing.T) {
	t.Parallel()
	if raceDetectorEnabled {
		t.Skip("buffers production-size events, which race instrumentation multiplies several times over")
	}
	chunk := []byte(strings.Repeat("x", 32<<10))
	requireOversizedInteractionReader(t, func() io.Reader {
		return io.MultiReader(
			strings.NewReader(`data: {"event_type":"interaction.created","interaction":{"id":"int_huge","status":"in_progress"}}`+"\n\nevent: step.revision\ndata: "),
			&repeatChunkReader{chunk: chunk, n: (256<<20)/len(chunk) + 1},
			strings.NewReader("\n\n"+`data: {"event_type":"interaction.completed","interaction":{"id":"int_huge","status":"completed"}}`+"\n\n"),
		)
	}, llm.ErrSSEEventTooLarge)
}

// requireOversizedInteraction decodes sse as an unstored and as a stored
// interaction and requires both to fail permanently with want, and pending
// under the interaction's ID when stored.
func requireOversizedInteraction(t *testing.T, sse string, want error) {
	t.Helper()
	requireOversizedInteractionReader(t, func() io.Reader { return strings.NewReader(sse) }, want)
}

func requireOversizedInteractionReader(t *testing.T, newBody func() io.Reader, want error) {
	t.Helper()
	for _, stored := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		stream := llm.NewChanStream(cancel)
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(newBody())}
		go decodeInteractionStream(ctx, cancel, resp, stream, llm.Request{Model: "gemini-x"}, "gemini-prod", "gemini-x", "", llm.APILogCredentialMaterial{}, nil, false, stored, nil)
		var err error
		for ev := range stream.Events() {
			if ev.Type == llm.StreamEventError {
				err = ev.Err
			}
		}
		cancel()
		if !errors.Is(err, want) {
			t.Fatalf("stored=%t: error = %v, want %v", stored, err, want)
		}
		if got := errors.Is(err, ErrPendingInteractionStatus); got != stored {
			t.Fatalf("stored=%t: error = %v, pending = %t", stored, err, got)
		}
		if llm.Classify(err) != llm.ErrorClassPermanent {
			t.Fatalf("stored=%t: error = %v classifies as %v, want permanent", stored, err, llm.Classify(err))
		}
	}
}

func hardeningJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

// A stream that opens steps without end fails like any other oversized
// response, whether the steps arrive one by one or together in the closing event.
func TestInteractionUnboundedStepsFailTheStream(t *testing.T) {
	t.Parallel()
	const created = `data: {"event_type":"interaction.created","interaction":{"id":"int_huge","status":"in_progress"}}` + "\n\n"
	const completed = `data: {"event_type":"interaction.completed","interaction":{"id":"int_huge","status":"completed"}}` + "\n\n"
	const steps = maxInteractionSteps + 1
	for _, tc := range []struct {
		name string
		body func(b *strings.Builder)
	}{
		{"streamed steps", func(b *strings.Builder) {
			for i := range steps {
				fmt.Fprintf(b, "data: {\"event_type\":\"step.start\",\"index\":%d,\"step\":{}}\n\n", i)
			}
			b.WriteString(completed)
		}},
		{"closing event steps", func(b *strings.Builder) {
			b.WriteString(`data: {"event_type":"interaction.completed","interaction":{"id":"int_huge","status":"completed","steps":[{}`)
			b.WriteString(strings.Repeat(",{}", steps))
			b.WriteString("]}}\n\n")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var b strings.Builder
			b.WriteString(created)
			tc.body(&b)
			requireOversizedInteraction(t, b.String(), transport.ErrResponseTooLarge)
		})
	}
}

// A very long real interaction completes: a thousand steps, and a reply at the
// largest output-token limit held back behind a step that never closes.
func TestInteractionLongRealStreamCompletes(t *testing.T) {
	t.Parallel()
	const steps, deltas = 1_000, 65_536
	var b strings.Builder
	b.WriteString(`data: {"event_type":"step.start","index":0,"step":{"type":"model_output"}}` + "\n\n")
	for i := 1; i <= steps; i++ {
		fmt.Fprintf(&b, "data: {\"event_type\":\"step.start\",\"index\":%d,\"step\":{\"type\":\"google_search_call\",\"id\":\"s%d\"}}\n\n", i, i)
		fmt.Fprintf(&b, "data: {\"event_type\":\"step.stop\",\"index\":%d}\n\n", i)
	}
	fmt.Fprintf(&b, "data: {\"event_type\":\"step.start\",\"index\":%d,\"step\":{\"type\":\"model_output\"}}\n\n", steps+1)
	b.WriteString(strings.Repeat(fmt.Sprintf("data: {\"event_type\":\"step.delta\",\"index\":%d,\"delta\":{\"type\":\"text\",\"text\":\"token \"}}\n\n", steps+1), deltas))
	b.WriteString(`data: {"event_type":"interaction.completed","interaction":{"id":"int_long","status":"completed"}}` + "\n\n")
	resp, _, err := runInteractionsSSETest(t, b.String(), "gemini-prod", "gemini-x", false)
	if err != nil {
		t.Fatalf("long interaction failed: %v", err)
	}
	if got, want := len(resp.Text()), deltas*len("token "); got != want {
		t.Fatalf("reply holds %d bytes, want %d", got, want)
	}
}

// Only events still waiting for an earlier step count toward the held-back
// limit: events held past it are an oversized response, and releasing them
// makes room again.
func TestInteractionHeldBackEventsAreBoundedUntilReleased(t *testing.T) {
	t.Parallel()
	acc := newInteractionStreamAccumulator(llm.NewChanStream(nil), "gemini-prod", "gemini-x", "", false)
	text := func(n int) map[string]any {
		content := make([]any, n)
		for i := range content {
			content[i] = map[string]any{"type": "text", "text": "x"}
		}
		return map[string]any{"type": "model_output", "content": content}
	}

	acc.handleStepStart(0, map[string]any{"type": "google_search_call", "id": "s0"}, nil)
	acc.handleStepStart(1, text(8), nil)
	acc.handleStepStop(1, nil)
	held := acc.deferredCount
	if held < 8 {
		t.Fatalf("held-back count = %d, want at least the 8 text events", held)
	}
	acc.handleStepStop(0, nil)
	if acc.deferredCount != 0 {
		t.Fatalf("held-back count after release = %d, want 0", acc.deferredCount)
	}

	acc.deferredCount = maxInteractionDeferredEvents - 1
	acc.handleStepStart(2, map[string]any{"type": "google_search_call", "id": "s2"}, nil)
	if err := acc.checkSize(len(acc.slots)); err != nil {
		t.Fatalf("below the held-back limit: %v", err)
	}
	acc.handleStepStart(3, text(8), nil)
	if err := acc.checkSize(len(acc.slots)); !errors.Is(err, transport.ErrResponseTooLarge) {
		t.Fatalf("past the held-back limit: error = %v, want ErrResponseTooLarge", err)
	}
}
