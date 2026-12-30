package llm

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestGenerateObject_Success(t *testing.T) {
	t.Parallel()
	c := NewClient()
	c.Register(&scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				return Response{Message: Assistant(`{"name":"Alice","age":30}`)}, nil
			},
		},
	})

	prompt := "extract"
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
			"age":  map[string]any{"type": "integer"},
		},
		"required": []string{"name", "age"},
	}
	res, err := GenerateObject(context.Background(), GenerateObjectOptions{
		Client: c,
		Model:  "m",
		Prompt: &prompt,
		Schema: schema,
	})
	if err != nil {
		t.Fatalf("GenerateObject: %v", err)
	}
	m, ok := res.Output.(map[string]any)
	if !ok {
		t.Fatalf("output type: %T", res.Output)
	}
	if m["name"] != "Alice" {
		t.Fatalf("name: %v", m["name"])
	}
	if _, ok := m["age"].(json.Number); !ok {
		t.Fatalf("age type: %T (%v)", m["age"], m["age"])
	}
}

func TestGenerateObject_ParseFailure_RaisesNoObjectGeneratedError(t *testing.T) {
	t.Parallel()
	c := NewClient()
	c.Register(&scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) { return Response{Message: Assistant("not json")}, nil },
		},
	})

	prompt := "extract"
	_, err := GenerateObject(context.Background(), GenerateObjectOptions{
		Client: c,
		Model:  "m",
		Prompt: &prompt,
		Schema: map[string]any{"type": "object"},
	})
	if err == nil {
		t.Fatalf("expected error")
	}
	var noe *NoObjectGeneratedError
	if !errors.As(err, &noe) {
		t.Fatalf("expected NoObjectGeneratedError, got %T (%v)", err, err)
	}
	if noe.RawText == "" {
		t.Fatalf("expected RawText to be set")
	}
}

func TestStreamGenerateObject_Success(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &scriptedStreamAdapter{
		name: "openai",
		scripts: []func(ctx context.Context, req Request) (Stream, error){
			func(ctx context.Context, req Request) (Stream, error) {
				sctx, cancel := context.WithCancel(ctx)
				st := NewChanStream(cancel)
				go func() {
					defer st.CloseSend()
					st.Send(StreamEvent{Type: StreamEventStreamStart})
					st.Send(StreamEvent{Type: StreamEventTextStart, TextID: "text_1"})
					// Stream JSON in chunks
					st.Send(StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: `{"na`})
					st.Send(StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: `me":"Al`})
					st.Send(StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: `ice","ag`})
					st.Send(StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: `e":30}`})
					st.Send(StreamEvent{Type: StreamEventTextEnd, TextID: "text_1"})
					resp := Response{Provider: "openai", Model: "m", Message: Assistant(`{"name":"Alice","age":30}`), Finish: FinishReason{Reason: "stop"}}
					rp := resp
					st.Send(StreamEvent{Type: StreamEventFinish, FinishReason: &resp.Finish, Response: &rp})
					cancel()
				}()
				_ = sctx
				return st, nil
			},
		},
	}
	c.Register(a)

	prompt := "extract"
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
			"age":  map[string]any{"type": "integer"},
		},
		"required": []string{"name", "age"},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res, err := StreamGenerateObject(ctx, GenerateObjectOptions{
		Client:   c,
		Model:    "m",
		Provider: "openai",
		Prompt:   &prompt,
		Schema:   schema,
	})
	if err != nil {
		t.Fatalf("StreamGenerateObject: %v", err)
	}
	defer res.Close() //nolint:errcheck

	var objectDeltas int
	for ev := range res.Events() {
		if ev.Type == StreamEventObjectDelta {
			objectDeltas++
		}
	}
	if objectDeltas == 0 {
		t.Fatalf("expected at least one OBJECT_DELTA event")
	}

	resp, err := res.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if resp == nil {
		t.Fatalf("expected non-nil response")
	}

	output := res.Output()
	if output == nil {
		t.Fatalf("expected non-nil output")
	}
	m, ok := output.(map[string]any)
	if !ok {
		t.Fatalf("output type: %T", output)
	}
	if m["name"] != "Alice" {
		t.Fatalf("name: %v", m["name"])
	}
	if _, ok := m["age"].(json.Number); !ok {
		t.Fatalf("age type: %T (%v)", m["age"], m["age"])
	}
}

func TestStreamGenerateObject_ParseFailure_ReturnsNoObjectGeneratedError(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &scriptedStreamAdapter{
		name: "openai",
		scripts: []func(ctx context.Context, req Request) (Stream, error){
			func(ctx context.Context, req Request) (Stream, error) {
				sctx, cancel := context.WithCancel(ctx)
				st := NewChanStream(cancel)
				go func() {
					defer st.CloseSend()
					st.Send(StreamEvent{Type: StreamEventStreamStart})
					st.Send(StreamEvent{Type: StreamEventTextStart, TextID: "text_1"})
					st.Send(StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: "not json at all"})
					st.Send(StreamEvent{Type: StreamEventTextEnd, TextID: "text_1"})
					resp := Response{Provider: "openai", Model: "m", Message: Assistant("not json at all"), Finish: FinishReason{Reason: "stop"}}
					rp := resp
					st.Send(StreamEvent{Type: StreamEventFinish, FinishReason: &resp.Finish, Response: &rp})
					cancel()
				}()
				_ = sctx
				return st, nil
			},
		},
	}
	c.Register(a)

	prompt := "extract"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res, err := StreamGenerateObject(ctx, GenerateObjectOptions{
		Client:   c,
		Model:    "m",
		Provider: "openai",
		Prompt:   &prompt,
		Schema:   map[string]any{"type": "object"},
	})
	if err != nil {
		t.Fatalf("StreamGenerateObject: %v", err)
	}
	defer res.Close() //nolint:errcheck

	// Drain events
	for range res.Events() {
	}

	_, rerr := res.Response()
	if rerr == nil {
		t.Fatalf("expected error from Response()")
	}
	var noe *NoObjectGeneratedError
	if !errors.As(rerr, &noe) {
		t.Fatalf("expected NoObjectGeneratedError, got %T (%v)", rerr, rerr)
	}
	if noe.RawText == "" {
		t.Fatalf("expected RawText to be set")
	}
}

// objectOutcome is what a caller sees from one object generation: the call's
// error (or, when streaming, the error that settles the stream) and whether a
// validated object came back.
type objectOutcome struct {
	err    error
	object any
}

// generateObjectOutcome runs GenerateObject against a client whose adapter
// answers every Complete with resp and err.
func generateObjectOutcome(schema map[string]any, resp Response, respErr error) objectOutcome {
	c := NewClient()
	c.Register(&scriptedAdapter{name: "openai", steps: []func(Request) (Response, error){
		func(Request) (Response, error) { return resp, respErr },
	}})
	prompt := "object"
	res, err := GenerateObject(context.Background(), GenerateObjectOptions{
		Client: c, Model: "m", Provider: "openai", Prompt: &prompt, Sleep: noSleep,
		Schema: schema,
	})
	if err != nil {
		return objectOutcome{err: err}
	}
	return objectOutcome{object: res.Output}
}

// streamObjectOutcome runs StreamGenerateObject against a client whose adapter
// plays script as its one stream, and drains it.
func streamObjectOutcome(schema map[string]any, script ...StreamEvent) objectOutcome {
	c := NewClient()
	c.Register(&scriptedStreamAdapter{name: "openai", scripts: []func(context.Context, Request) (Stream, error){replayEvents(script...)}})
	prompt := "object"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := StreamGenerateObject(ctx, GenerateObjectOptions{
		Client: c, Model: "m", Provider: "openai", Prompt: &prompt, Sleep: noSleep,
		Schema: schema,
	})
	if err != nil {
		return objectOutcome{err: err}
	}
	defer res.Close() //nolint:errcheck
	for range res.Events() {
	}
	_, err = res.Response()
	return objectOutcome{err: err, object: res.Output()}
}

func objectStreamOf(text string, withDeltas bool) []StreamEvent {
	resp := Response{Provider: "openai", Model: "m", Message: Assistant(text), Finish: FinishReason{Reason: FinishReasonStop}}
	events := []StreamEvent{{Type: StreamEventStreamStart}}
	if withDeltas {
		events = append(events, StreamEvent{Type: StreamEventTextDelta, Delta: text})
	}
	return append(events, finishEvent(resp))
}

func TestGenerateObject_ConfigurationErrors(t *testing.T) {
	t.Parallel()
	// The adapter would answer, so only the missing schema stops the call.
	c := NewClient()
	c.Register(&scriptedAdapter{name: "openai"})
	prompt := "object"
	opts := GenerateObjectOptions{Client: c, Model: "m", Provider: "openai", Prompt: &prompt}
	if _, err := GenerateObject(context.Background(), opts); !errors.As(err, new(*ConfigurationError)) {
		t.Fatalf("GenerateObject without a schema error = %v, want a ConfigurationError", err)
	}
	if _, err := StreamGenerateObject(context.Background(), opts); !errors.As(err, new(*ConfigurationError)) {
		t.Fatalf("StreamGenerateObject without a schema error = %v, want a ConfigurationError", err)
	}

	opts.Schema, opts.Model = map[string]any{"type": "object"}, ""
	if res, err := GenerateObject(context.Background(), opts); err == nil || res != nil {
		t.Fatalf("GenerateObject without a model = %v, %v, want only an error", res, err)
	}
	if res, err := StreamGenerateObject(context.Background(), opts); err == nil || res != nil {
		t.Fatalf("StreamGenerateObject without a model = %v, %v, want only an error", res, err)
	}
}

func TestGenerateObject_RejectsABadSchemaWithoutAnObject(t *testing.T) {
	t.Parallel()
	bad := map[string]any{"type": "not-a-json-schema-type"}
	ok := Response{Message: Assistant(`{}`)}

	if got := generateObjectOutcome(bad, ok, nil); got.err == nil || got.object != nil {
		t.Fatalf("GenerateObject = %+v, want an error and no object", got)
	}
	if got := streamObjectOutcome(bad, objectStreamOf(`{}`, true)...); got.err == nil || got.object != nil {
		t.Fatalf("StreamGenerateObject = %+v, want an error and no object", got)
	}
}

func TestGenerateObject_ReturnsTheProviderError(t *testing.T) {
	t.Parallel()
	object := map[string]any{"type": "object"}
	providerErr := ErrorFromHTTPStatus("openai", 400, "bad request", nil, nil)

	got := generateObjectOutcome(object, Response{}, providerErr)
	if provided, ok := errors.AsType[Error](got.err); !ok || provided.StatusCode() != 400 || got.object != nil {
		t.Fatalf("GenerateObject = %+v, want the provider's 400 and no object", got)
	}
	// The provider fails before any text arrives, and again mid-stream.
	got = streamObjectOutcome(object, StreamEvent{Type: StreamEventError, Err: providerErr})
	if provided, ok := errors.AsType[Error](got.err); !ok || provided.StatusCode() != 400 || got.object != nil {
		t.Fatalf("StreamGenerateObject = %+v, want the provider's 400 and no object", got)
	}
	got = streamObjectOutcome(object,
		StreamEvent{Type: StreamEventTextDelta, Delta: `{"a"`},
		StreamEvent{Type: StreamEventError, Err: providerErr})
	if provided, ok := errors.AsType[Error](got.err); !ok || provided.StatusCode() != 400 || got.object != nil {
		t.Fatalf("StreamGenerateObject after partial text = %+v, want the provider's 400 and no object", got)
	}
}

// A well-formed document that is not an object fails the schema with a
// NoObjectGeneratedError that keeps the text.
func TestGenerateObject_RejectsOutputThatIsNotAnObject(t *testing.T) {
	t.Parallel()
	object := map[string]any{"type": "object"}

	got := generateObjectOutcome(object, Response{Message: Assistant(`[]`)}, nil)
	if noe, ok := errors.AsType[*NoObjectGeneratedError](got.err); !ok || noe.RawText != `[]` || got.object != nil {
		t.Fatalf("GenerateObject = %+v, want a NoObjectGeneratedError and no object", got)
	}
	got = streamObjectOutcome(object, objectStreamOf(`[]`, true)...)
	if noe, ok := errors.AsType[*NoObjectGeneratedError](got.err); !ok || noe.RawText != `[]` || got.object != nil {
		t.Fatalf("StreamGenerateObject = %+v, want a NoObjectGeneratedError and no object", got)
	}
}

// A stream that carries the whole answer in its finish response and no text
// deltas still yields the validated object.
func TestStreamGenerateObject_UsesTheFinishResponseWhenThereAreNoDeltas(t *testing.T) {
	t.Parallel()
	got := streamObjectOutcome(map[string]any{"type": "object"}, objectStreamOf(`{"a":1}`, false)...)
	object, ok := got.object.(map[string]any)
	if got.err != nil || !ok || object["a"] == nil {
		t.Fatalf("StreamGenerateObject = %+v, want the object from the finish response", got)
	}
}

func TestStreamObjectResult_NilAccessors(t *testing.T) {
	t.Parallel()
	var r *StreamObjectResult
	if r.Output() != nil {
		t.Fatal("nil result Output() != nil")
	}
	if resp, err := r.Response(); resp != nil || err == nil {
		t.Fatalf("nil result Response() = %v, %v, want nil and an error", resp, err)
	}
}

func TestTryParsePartialJSON(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want any
	}{
		{"complete object", `{"a":1}`, map[string]any{"a": json.Number("1")}},
		{"open object", `{"a":1`, map[string]any{"a": json.Number("1")}},
		{"open string value", `{"a":"x`, map[string]any{"a": "x"}},
		{"open array after a closed one", `{"a":[]`, map[string]any{"a": []any{}}},
		{"trailing comma", `{"a":[1,`, map[string]any{"a": []any{json.Number("1")}}},
		{"string ending in a dangling escape", `{"a":"x\`, nil},
		{"string ending in an escaped backslash", `{"a":"x\\`, map[string]any{"a": `x\`}},
		{"blank", "  ", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tryParsePartialJSON(tc.in); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("tryParsePartialJSON(%q) = %#v, want %#v", tc.in, got, tc.want)
			}
		})
	}
}

func TestStripMarkdownCodeFence(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"no fence trims whitespace", "  {\"a\":1}  ", `{"a":1}`},
		{"fenced json", "```json\n{\"a\":1}\n```", `{"a":1}`},
		{"bare fence", "```\n[1,2]\n```", `[1,2]`},
		{"opening fence with no newline returned as-is", "```json", "```json"},
		{"fence without closing", "```\n{\"a\":1}", `{"a":1}`},
		// The opening line is dropped and content is cut at the LAST closing
		// fence, so an interior fence survives.
		{"interior fence kept", "```\nline1\n```\nline2\n```", "line1\n```\nline2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := stripMarkdownCodeFence(tt.in); got != tt.want {
				t.Errorf("stripMarkdownCodeFence(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
