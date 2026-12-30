package chatcompletions

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// chatStreamEvents drives one Chat Completions SSE body through the real
// Protocol.Stream and returns every emitted event.
func chatStreamEvents(t *testing.T, sse string, mutate func(c *registry.Caps)) ([]llm.StreamEvent, error) {
	t.Helper()
	srv, _ := server(t, 200, sse)
	res := liveRes(srv, mutate)
	s, err := (&Protocol{Client: srv.Client()}).Stream(context.Background(), userReq("hi"), res)
	if err != nil {
		return nil, err
	}
	defer s.Close() //nolint:errcheck
	var out []llm.StreamEvent
	for ev := range s.Events() {
		out = append(out, ev)
	}
	var terminal error
	for _, ev := range out {
		if ev.Type == llm.StreamEventError {
			terminal = ev.Err
		}
	}
	return out, terminal
}

func successfulChatEvents(t *testing.T, sse string) []llm.StreamEvent {
	t.Helper()
	events, terminal := chatStreamEvents(t, sse, nil)
	if terminal != nil {
		t.Fatalf("stream error: %v", terminal)
	}
	return events
}

// countEvents tallies the events of each given type.
func countEvents(events []llm.StreamEvent) map[llm.StreamEventType]int {
	counts := make(map[llm.StreamEventType]int)
	for _, ev := range events {
		counts[ev.Type]++
	}
	return counts
}

// TestStreamReasoningOnlyClosesAtDone pins the reasoning-only close: a stream
// that emitted reasoning and no text or tool call closes the reasoning segment
// at [DONE], before the finish event.
func TestStreamReasoningOnlyClosesAtDone(t *testing.T) {
	t.Parallel()
	sse := "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"only thinking\"}}]}\n\n" +
		"data: [DONE]\n\n"
	events := successfulChatEvents(t, sse)
	counts := countEvents(events)
	if counts[llm.StreamEventReasoningEnd] != 1 {
		t.Fatalf("reasoning end events = %d, want exactly one at [DONE]: %+v", counts[llm.StreamEventReasoningEnd], events)
	}
	var reasoningEndSeen, finishSeen bool
	for _, ev := range events {
		if ev.Type == llm.StreamEventReasoningEnd {
			if finishSeen {
				t.Fatalf("reasoning ended only after the finish event: %+v", events)
			}
			reasoningEndSeen = true
		}
		if ev.Type == llm.StreamEventFinish {
			finishSeen = true
			if !reasoningEndSeen {
				t.Fatalf("finish event before the reasoning segment closed: %+v", events)
			}
			if ev.Response == nil {
				t.Fatal("the finish event must carry the settled response")
			}
			if text := ev.Response.Text(); text != "" {
				t.Fatalf("a reasoning-only stream settles with no text content, got %q", text)
			}
		}
	}
	if !reasoningEndSeen || !finishSeen {
		t.Fatalf("events = %+v, want reasoning end then finish", events)
	}
}

// TestStreamEncryptedDetailsRideThinkingPart pins the accumulation of opaque
// encrypted reasoning items: they survive to the settled thinking part's
// EncryptedContent, verbatim.
func TestStreamEncryptedDetailsRideThinkingPart(t *testing.T) {
	t.Parallel()
	sse := "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_details\":[" +
		`{"type":"reasoning.encrypted","id":"e1","data":"d1"}]}}]}` + "\n\n" +
		"data: [DONE]\n\n"
	events := successfulChatEvents(t, sse)
	var final *llm.Response
	for _, ev := range events {
		if ev.Type == llm.StreamEventFinish {
			final = ev.Response
		}
	}
	if final == nil {
		t.Fatal("no finish event")
	}
	var thinking *llm.ThinkingData
	for _, p := range final.Message.Content {
		if p.Kind == llm.ContentThinking {
			thinking = p.Thinking
		}
	}
	if thinking == nil {
		t.Fatalf("content = %+v, want a thinking part carrying the encrypted items", final.Message.Content)
	}
	var want []map[string]any
	if err := json.Unmarshal([]byte(thinking.EncryptedContent), &want); err != nil || len(want) != 1 ||
		want[0]["type"] != "reasoning.encrypted" || want[0]["id"] != "e1" || want[0]["data"] != "d1" {
		t.Fatalf("EncryptedContent = %q (%v), want the verbatim item", thinking.EncryptedContent, err)
	}
}

// TestStreamMappedFinishReason pins the row's FinishReasonMap applying on the
// streaming settle path, not only in the non-streaming decode.
func TestStreamMappedFinishReason(t *testing.T) {
	t.Parallel()
	sse := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	events, terminal := chatStreamEvents(t, sse, func(c *registry.Caps) {
		c.FinishReasonMap = map[string]string{"stop": "end_turn"}
	})
	if terminal != nil {
		t.Fatalf("stream error: %v", terminal)
	}
	for _, ev := range events {
		if ev.Type == llm.StreamEventFinish {
			if ev.Response.Finish.Reason != "end_turn" || ev.Response.Finish.Raw != "stop" {
				t.Fatalf("finish = %+v, want the mapped reason with the raw kept", ev.Response.Finish)
			}
			return
		}
	}
	t.Fatal("no finish event")
}

// TestStreamToolCallThoughtSignature survives the SSE delta state machine and
// lands on the settled response used to build the next assistant turn.
func TestStreamToolCallThoughtSignature(t *testing.T) {
	t.Parallel()
	sse := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_gemini","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"x\"}"},"extra_content":{"google":{"thought_signature":"sig-1"}}}]},"finish_reason":"tool_calls"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	events := successfulChatEvents(t, sse)
	for _, ev := range events {
		if ev.Type != llm.StreamEventFinish {
			continue
		}
		if ev.Response == nil {
			t.Fatal("finish event has no response")
		}
		calls := ev.Response.ToolCalls()
		if len(calls) != 1 || calls[0].ThoughtSignature != "sig-1" {
			t.Fatalf("tool calls = %+v, want one call with the Gemini signature", calls)
		}
		return
	}
	t.Fatal("no finish event")
}

// TestStreamInbandErrorWithoutMessage pins the message-less in-band error
// chunk: with only a code, the stream still ends typed with that status.
func TestStreamInbandErrorWithoutMessage(t *testing.T) {
	t.Parallel()
	sse := "data: {\"error\":{\"code\":429,\"type\":\"rate_limit_error\"}}\n\n"
	_, terminal := chatStreamEvents(t, sse, nil)
	if terminal == nil {
		t.Fatal("an error chunk without a message must still end the stream")
	}
	le, ok := errors.AsType[llm.Error](terminal)
	if !ok || le.StatusCode() != 429 {
		t.Fatalf("terminal error = %v, want a typed 429", terminal)
	}
}

// TestStreamChoiceLevelUsage pins the per-choice usage fallback on the settle:
// with no top-level usage, choices[0].usage becomes the final response usage.
func TestStreamChoiceLevelUsage(t *testing.T) {
	t.Parallel()
	sse := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3,\"total_tokens\":10}}]}\n\n" +
		"data: [DONE]\n\n"
	events := successfulChatEvents(t, sse)
	for _, ev := range events {
		if ev.Type == llm.StreamEventFinish {
			if ev.Response.Usage.InputTokens != 7 || ev.Response.Usage.OutputTokens != 3 || ev.Response.Usage.TotalTokens != 10 {
				t.Fatalf("usage = %+v, want the per-choice numbers", ev.Response.Usage)
			}
			return
		}
	}
	t.Fatal("no finish event")
}

// TestStreamToolCallClosesReasoningOnce pins the reasoning→tool-call
// transition: the reasoning segment closes before the first tool-call start,
// and does not close a second time at [DONE].
func TestStreamToolCallClosesReasoningOnce(t *testing.T) {
	t.Parallel()
	sse := "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"prelude\"}}]}\n\n" +
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_r","type":"function","function":{"name":"f","arguments":"{}"}}]}}]}` + "\n\n" +
		"data: [DONE]\n\n"
	events := successfulChatEvents(t, sse)
	counts := countEvents(events)
	if counts[llm.StreamEventReasoningEnd] != 1 {
		t.Fatalf("reasoning end events = %d, want exactly one (at the tool-call open, not again at [DONE]): %+v",
			counts[llm.StreamEventReasoningEnd], events)
	}
	var order []llm.StreamEventType
	for _, ev := range events {
		if ev.Type == llm.StreamEventReasoningEnd || ev.Type == llm.StreamEventToolCallStart {
			order = append(order, ev.Type)
		}
	}
	if len(order) != 2 || order[0] != llm.StreamEventReasoningEnd || order[1] != llm.StreamEventToolCallStart {
		t.Fatalf("event order = %v, want reasoning end before tool call start", order)
	}
}

func TestStreamMixedReasoningMatchesNonStreaming(t *testing.T) {
	t.Parallel()
	const enc = `{"z":1,"type":"reasoning.encrypted","id":"r1","data":"blob"}`
	const details = `[{"type":"reasoning.text","text":"step one"},` + enc + `]`
	const mixed = `{"reasoning_content":"scalar reasoning","reasoning_details":` + details + `}`
	const plan, i0, ifrag = `{"reasoning_details":[{"type":"reasoning.text","text":"plan","index":0},{"type":"reasoning.text","text":"fore","index":1}]}`, `[{"type":"reasoning.text","text":"step one","index":0}]`, `[{"type":"reasoning.text","text":"step ","index":0}]`
	// A single unindexed thought split across frames: one item, no separator.
	const unindexedMsg = `{"reasoning_details":[{"type":"reasoning.text","text":"step one"}]}`
	const unindexedSplit = `{"reasoning_details":[{"type":"reasoning.text","text":"step "}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"one"}]}`
	// Scalar and structured frames carrying the same text: the live pane must
	// show it once, and the settled text still comes from the structured item.
	const mirrorMsg = `{"reasoning_content":"hello world","reasoning_details":[{"type":"reasoning.text","text":"hello world"}]}`
	const mirrorScalar = `{"reasoning_content":"hello world"}`
	const mirrorStructured = `{"reasoning_details":[{"type":"reasoning.text","text":"hello "}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"world"}]}`
	// Two indexed items whose scalar mirror omits the separator the preview
	// synthesizes between them.
	const multiItemMsg = `{"reasoning_content":"planfore","reasoning_details":[{"type":"reasoning.text","text":"plan","index":0},{"type":"reasoning.text","text":"fore","index":1}]}`
	const pairAB = `[{"type":"reasoning.text","text":"a","index":0},{"type":"reasoning.text","text":"b","index":1}]`
	const tripletABC = `[{"type":"reasoning.text","text":"a","index":0},{"type":"reasoning.text","text":"b","index":1},{"type":"reasoning.text","text":"c","index":0}]`
	for _, tc := range []struct{ name, msg, text, emits, deltas string }{
		{"single-chunk-mixed", mixed, "step one", "step one", mixed},
		{"scalar-then-structured", mixed, "step one", "scalar reasoning|step one", `{"reasoning_content":"scalar reasoning"}` + "\x00" + `{"reasoning_details":` + details + `}`},
		{"structured-then-scalar", mixed, "step one", "step one|scalar reasoning", `{"reasoning_details":` + details + `}` + "\x00" + `{"reasoning_content":"scalar reasoning"}`},
		{"indexed-fragments", `{"reasoning_details":` + i0 + `}`, "step one", "step |one", `{"reasoning_details":` + ifrag + `}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"one","index":0}]}`},
		{"distinct-items-one-chunk", `{"reasoning_details":[{"type":"reasoning.text","text":"plan","index":0},{"type":"reasoning.text","text":"forecast","index":1}]}`, "plan\nforecast", "plan\nfore|cast", plan + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"cast","index":1}]}`},
		// A distinct index that arrives in its own frame still starts a new
		// preview item, so the separator is not lost at the frame boundary.
		{"distinct-index-separator-across-frames", `{"reasoning_details":[{"type":"reasoning.text","text":"plan","index":0},{"type":"reasoning.text","text":"forecast","index":1}]}`, "plan\nforecast", "plan|\nforecast", `{"reasoning_details":[{"type":"reasoning.text","text":"plan","index":0}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"forecast","index":1}]}`},
		{"unindexed-thought-split", unindexedMsg, "step one", "step |one", unindexedSplit},
		// A newline starts each preview item, including when an earlier
		// index resumes after another index appeared.
		{"out-of-order-index", `{"reasoning_details":[{"type":"reasoning.text","text":"ac","index":0},{"type":"reasoning.text","text":"b","index":1}]}`, "ac\nb", "a|\nb|\nc", `{"reasoning_details":[{"type":"reasoning.text","text":"a","index":0}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"b","index":1}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"c","index":0}]}`},
		{"mirror-scalar-first", mirrorMsg, "hello world", "hello world", mirrorScalar + "\x00" + mirrorStructured},
		{"mirror-structured-first", mirrorMsg, "hello world", "hello |world", mirrorStructured + "\x00" + mirrorScalar},
		// A multi-item structured preview shows its items joined by a newline;
		// a scalar frame mirroring that joined text must not repeat it.
		{"mirror-multi-item-scalar", `{"reasoning_content":"plan\nfore","reasoning_details":[{"type":"reasoning.text","text":"plan","index":0},{"type":"reasoning.text","text":"fore","index":1}]}`, "plan\nfore", "plan\nfore", `{"reasoning_details":[{"type":"reasoning.text","text":"plan","index":0},{"type":"reasoning.text","text":"fore","index":1}]}` + "\x00" + `{"reasoning_content":"plan\nfore"}`},
		// A scalar mirror that omits the synthesized separator still matches the
		// provider content, so the pane must not repeat the preview text.
		{"mirror-multi-item-scalar-without-separator", multiItemMsg, "plan\nfore", "plan\nfore", plan + "\x00" + `{"reasoning_content":"planfore"}`},
		// The same mirror may arrive as scalar fragments; each must be suppressed
		// against the provider text the preview already shows, separator aside.
		{"mirror-multi-item-scalar-fragments", multiItemMsg, "plan\nfore", "plan\nfore", plan + "\x00" + `{"reasoning_content":"plan"}` + "\x00" + `{"reasoning_content":"fore"}`},
		// A scalar extension already on the pane must not be emitted again when a
		// later structured item makes the preview the same byte length.
		{"mirror-extension-then-structured-item", `{"reasoning_content":"abcd","reasoning_details":` + tripletABC + `}`, "ac\nb", "a\nb|cd", `{"reasoning_details":` + pairAB + `}` + "\x00" + `{"reasoning_content":"abcd"}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"c","index":0}]}`},
		// Each synthesized separator is optional independently: a scalar mirror
		// that keeps the first and omits the second still matches the content.
		{"mirror-partial-separators", `{"reasoning_content":"a\nbc","reasoning_details":` + tripletABC + `}`, "ac\nb", "a\nb\nc", `{"reasoning_details":` + tripletABC + `}` + "\x00" + `{"reasoning_content":"a\nbc"}`},
		// A scalar stream that already showed more than the structured preview
		// keeps its spelling; the arriving preview must not repeat the tail.
		{"mirror-scalar-first-keeps-its-spelling", `{"reasoning_content":"planfore!","reasoning_details":[{"type":"reasoning.text","text":"plan","index":0},{"type":"reasoning.text","text":"fore","index":1}]}`, "plan\nfore", "planfore!", `{"reasoning_content":"planfore!"}` + "\x00" + plan},
		// Differing text is not a mirror: the live pane keeps both, and the
		// settled text comes from the structured item.
		{"near-miss-sends-unseen-suffix", `{"reasoning_content":"hello world","reasoning_details":[{"type":"reasoning.text","text":"hello world!"}]}`, "hello world!", "hello world|!", `{"reasoning_content":"hello world"}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"hello world!"}]}`},
		// The mixed frame's scalar bytes are displayed through the structured
		// candidate, so a later scalar repeat of the same item must not
		// repeat them on the live pane.
		{"mixed-frame-mirror-then-scalar-repeat", `{"reasoning_content":"ab","reasoning_details":[{"type":"reasoning.text","text":"a","index":0},{"type":"reasoning.text","text":"b","index":0}]}`, "ab", "a|b", `{"reasoning_content":"a","reasoning_details":[{"type":"reasoning.text","text":"a","index":0}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"b","index":0}]}` + "\x00" + `{"reasoning_content":"b"}`},
		// Fragments of one explicit index concatenate whether they share a
		// frame or not: the frame boundary is not an item boundary.
		{"adjacent-same-index-one-chunk", `{"reasoning_details":[{"type":"reasoning.text","text":"recheck","index":0}]}`, "recheck", "recheck", `{"reasoning_details":[{"type":"reasoning.text","text":"re","index":0},{"type":"reasoning.text","text":"check","index":0}]}`},
		// A mixed frame's scalar fragment mirrors the pane and extends it:
		// the unseen scalar suffix must join the same preview.
		{"mixed-mirror-extension-joins-preview", `{"reasoning_content":"abc","reasoning_details":[{"type":"reasoning.text","text":"abc","index":0}]}`, "abc", "ab|c", `{"reasoning_content":"ab","reasoning_details":[{"type":"reasoning.text","text":"a","index":0}]}` + "\x00" + `{"reasoning_content":"c"}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"bc","index":0}]}`},
		// Unindexed pieces of one array keep their newline in the implicit
		// item even when an indexed piece arrives between them.
		{"unindexed-pieces-around-indexed", `{"reasoning_details":[{"type":"reasoning.text","text":"step"},{"type":"reasoning.text","text":"other","index":1},{"type":"reasoning.text","text":"one"}]}`, "step\none\nother", "step\nother\none", `{"reasoning_details":[{"type":"reasoning.text","text":"step"},{"type":"reasoning.text","text":"other","index":1},{"type":"reasoning.text","text":"one"}]}`},
		// An indexed item's identity is registered on first appearance even
		// when that appearance carries no text, so settled order follows
		// appearance rather than first non-empty text.
		{"empty-first-index-orders-by-appearance", `{"reasoning_details":[{"type":"reasoning.text","text":"","index":0},{"type":"reasoning.text","text":"forecast","index":1},{"type":"reasoning.text","text":"plan","index":0}]}`, "plan\nforecast", "forecast|\nplan", `{"reasoning_details":[{"type":"reasoning.text","text":"","index":0}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"forecast","index":1}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"plan","index":0}]}`},
		// The structured mirror lags the scalar stream by a frame: each scalar
		// growth must reach the pane even when the structured item catches up
		// in the next frame, so the preview keeps the stream's order.
		{"staggered-mirror-keeps-scalar-growth", `{"reasoning_content":"abc","reasoning_details":[{"type":"reasoning.text","text":"abc","index":0}]}`, "abc", "a|b|c", `{"reasoning_content":"a"}` + "\x00" + `{"reasoning_content":"b","reasoning_details":[{"type":"reasoning.text","text":"a","index":0}]}` + "\x00" + `{"reasoning_content":"c"}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"bc","index":0}]}`},
		// A later scalar frame can mirror the items in assembled order rather
		// than the preview's arrival order; it must be recognized against the
		// assembled text instead of being appended to the arrival-order pane.
		{"mirror-assembled-item-order", `{"reasoning_content":"ac\nb","reasoning_details":[{"type":"reasoning.text","text":"ac","index":0},{"type":"reasoning.text","text":"b","index":1}]}`, "ac\nb", "a|\nb|\nc", `{"reasoning_details":[{"type":"reasoning.text","text":"a","index":0}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"b","index":1}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"c","index":0}]}` + "\x00" + `{"reasoning_content":"ac\nb"}`},
		// A scalar mirror recognized in assembled order may grow before the
		// next frame: only its unseen part is new, not the suffix once more.
		{"assembled-mirror-continuation", `{"reasoning_content":"ac\nbde","reasoning_details":[{"type":"reasoning.text","text":"ac","index":0},{"type":"reasoning.text","text":"b","index":1}]}`, "ac\nb", "a|\nb|\nc|d|e", `{"reasoning_details":[{"type":"reasoning.text","text":"a","index":0}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"b","index":1}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"c","index":0}]}` + "\x00" + `{"reasoning_content":"ac\nbd"}` + "\x00" + `{"reasoning_content":"e"}`},
		// An item may grow by a line break alone; the assembled path must emit
		// it even though the content count does not change.
		{"assembled-mirror-line-break-growth", `{"reasoning_content":"ac\nbd\ne","reasoning_details":[{"type":"reasoning.text","text":"ac","index":0},{"type":"reasoning.text","text":"bd\n","index":1}]}`, "ac\nbd\n", "a|\nb|\nc|\nd|\ne", `{"reasoning_details":[{"type":"reasoning.text","text":"a","index":0}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"b","index":1}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"c","index":0}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"d","index":1}]}` + "\x00" + `{"reasoning_content":"ac\nbd"}` + "\x00" + `{"reasoning_content":"\ne","reasoning_details":[{"type":"reasoning.text","text":"\n","index":1}]}`},
		// A scalar that runs ahead of a recognized assembled prefix must not be
		// repeated when the lagging item catches up on a later frame.
		{"assembled-mirror-catch-up", `{"reasoning_content":"acd\nb","reasoning_details":[{"type":"reasoning.text","text":"acd","index":0},{"type":"reasoning.text","text":"b","index":1}]}`, "acd\nb", "a|\nb|\nc|d", `{"reasoning_details":[{"type":"reasoning.text","text":"a","index":0}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"b","index":1}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"c","index":0}]}` + "\x00" + `{"reasoning_content":"ac"}` + "\x00" + `{"reasoning_content":"d"}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"d","index":0}]}` + "\x00" + `{"reasoning_content":"\nb"}`},
		// A trailing line break the scalar already showed must not be emitted
		// again by a later scalar fragment.
		{"assembled-mirror-trailing-line-break", `{"reasoning_content":"ac\nb\nd","reasoning_details":[{"type":"reasoning.text","text":"ac","index":0},{"type":"reasoning.text","text":"b","index":1}]}`, "ac\nb", "a|\nb|\nc|\n|d", `{"reasoning_details":[{"type":"reasoning.text","text":"a","index":0}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"b","index":1}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"c","index":0}]}` + "\x00" + `{"reasoning_content":"ac\nb\n"}` + "\x00" + `{"reasoning_content":"d"}`},
		// An unindexed text-bearing entry registers the implicit item on first
		// appearance even when its text is empty, so later unindexed text keeps
		// the position of its earlier empty appearance.
		{"empty-unindexed-first-orders-by-appearance", `{"reasoning_details":[{"type":"reasoning.text","text":""},{"type":"reasoning.text","text":"forecast","index":1},{"type":"reasoning.text","text":"plan"}]}`, "plan\nforecast", "forecast|\nplan", `{"reasoning_details":[{"type":"reasoning.text","text":""}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"forecast","index":1}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"plan"}]}`},
		// After divergence a fragment equal to the pane's suffix is still new
		// text: the pane already ends with "ha", and the next "ha" extends the
		// item rather than repeating text the pane has shown.
		{"divergent-repeat-is-new-text", `{"reasoning_content":"x","reasoning_details":[{"type":"reasoning.text","text":"haha","index":0}]}`, "haha", "ha|ha", `{"reasoning_content":"x","reasoning_details":[{"type":"reasoning.text","text":"ha","index":0}]}` + "\x00" + `{"reasoning_details":[{"type":"reasoning.text","text":"ha","index":0}]}`},
		// An indexed encrypted entry carries no text, so it must not reserve an
		// order position ahead of the text items.
		{"encrypted-index-does-not-order-text", `{"reasoning_details":[{"type":"reasoning.encrypted","id":"r1","data":"blob","index":1},{"type":"reasoning.text","text":"plan","index":0},{"type":"reasoning.text","text":"forecast","index":1}]}`, "plan\nforecast", "plan\nforecast", `{"reasoning_details":[{"type":"reasoning.encrypted","id":"r1","data":"blob","index":1},{"type":"reasoning.text","text":"plan","index":0},{"type":"reasoning.text","text":"forecast","index":1}]}`},
		{"null-entry-does-not-take-implicit-slot", `{"reasoning_details":[null,{"type":"reasoning.text","text":"forecast","index":1},{"type":"reasoning.text","text":"plan"}]}`, "forecast\nplan", "forecast\nplan", `{"reasoning_details":[null,{"type":"reasoning.text","text":"forecast","index":1},{"type":"reasoning.text","text":"plan"}]}`},
		{"encrypted-text-stays-out-of-display", `{"reasoning_details":[{"type":"reasoning.encrypted","id":"r1","data":"blob","index":1,"text":"SECRET"},{"type":"reasoning.text","text":"plan","index":0},{"type":"reasoning.text","text":"forecast","index":1}]}`, "plan\nforecast", "plan\nforecast", `{"reasoning_details":[{"type":"reasoning.encrypted","id":"r1","data":"blob","index":1,"text":"SECRET"},{"type":"reasoning.text","text":"plan","index":0},{"type":"reasoning.text","text":"forecast","index":1}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := ExtractRecordedResponse([]byte(`{"choices":[{"message":`+tc.msg+`}]}`), "m")
			if err != nil {
				t.Fatal(err)
			}
			sse := `data: {"choices":[{"delta":` + strings.ReplaceAll(tc.deltas, "\x00", "}]}\n\ndata: {\"choices\":[{\"delta\":") + "}]}\n\ndata: [DONE]\n\n"
			events := successfulChatEvents(t, sse)
			var got *llm.ThinkingData
			var emitted []string
			for _, ev := range events {
				switch ev.Type {
				case llm.StreamEventReasoningDelta:
					emitted = append(emitted, ev.ReasoningDelta)
				case llm.StreamEventFinish:
					got = ev.Response.Message.Content[0].Thinking
				}
			}
			want := resp.Message.Content[0].Thinking
			if strings.Join(emitted, "|") != tc.emits || got == nil || got.Text != tc.text || !reflect.DeepEqual(got, want) {
				t.Fatalf("stream = %+v (deltas %q), want %+v (text %q, deltas %q)", got, emitted, want, tc.text, tc.emits)
			}
		})
	}
}

// TestStreamMirrorSendsUnseenSuffix pins that a structured delta which extends
// what the scalar preview already showed sends only the unseen suffix, and that
// the suppressed scalar text still reaches the settled thinking part's replay
// fields: only the live preview converges, the replay keeps both.
func TestStreamMirrorSendsUnseenSuffix(t *testing.T) {
	t.Parallel()
	sse := `data: {"choices":[{"delta":{"reasoning_content":"a"}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"reasoning_content":"b","reasoning_details":[{"type":"reasoning.text","text":"ab"}]}}]}` + "\n\n" +
		"data: [DONE]\n\n"
	events := successfulChatEvents(t, sse)
	var emitted []string
	for _, ev := range events {
		if ev.Type == llm.StreamEventReasoningDelta {
			emitted = append(emitted, ev.ReasoningDelta)
			continue
		}
		if ev.Type != llm.StreamEventFinish {
			continue
		}
		var thinking *llm.ThinkingData
		for _, p := range ev.Response.Message.Content {
			if p.Kind == llm.ContentThinking {
				thinking = p.Thinking
			}
		}
		if thinking == nil {
			t.Fatalf("content = %+v, want a thinking part", ev.Response.Message.Content)
		}
		if strings.Join(emitted, "|") != "a|b" {
			t.Fatalf("live deltas = %q, want the unseen suffix only", emitted)
		}
		if thinking.Text != "ab" {
			t.Fatalf("thinking text = %q, want the structured item's text", thinking.Text)
		}
		if thinking.ScalarReasoningField != "reasoning_content" || thinking.ScalarReasoningText != "ab" {
			t.Fatalf("scalar replay = (%q, %q), want the suppressed scalar stream replayed",
				thinking.ScalarReasoningField, thinking.ScalarReasoningText)
		}
		return
	}
	t.Fatal("no finish event")
}
