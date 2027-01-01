package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func TestDescribeImage_OffMakesNoCall(t *testing.T) {
	t.Parallel()
	called := false
	sess := newVisionSession(t, SessionConfig{VisionModel: "off"}, func(req llm.Request) llm.Response {
		called = true
		return llm.Response{Message: llm.Assistant("vision")}
	})
	if got := sess.describeImage(context.Background(), visionImageResult()); got != "" {
		t.Fatalf("off description = %q, want empty", got)
	}
	if called {
		t.Fatal("off made a vision call")
	}
}

func TestDescribeImage_RoutesToConfiguredProvider(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	openai := newFakeAdapter("openai", func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("session-vision")} })
	anthropic := newFakeAdapter("anthropic", func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("routed-vision")} })
	sess := newVisionClientSession(t, dir, SessionConfig{StateDir: dir, VisionModel: "anthropic/claude-x"}, NewOpenAIProfile("m"), openai, anthropic)
	t.Cleanup(func() { sess.Close() })
	drainSessionEvents(sess)

	if got := sess.describeImage(context.Background(), visionImageResult()); got != "routed-vision" {
		t.Fatalf("routed description = %q", got)
	}
	if len(openai.Requests()) != 0 {
		t.Fatal("session provider received a vision call despite the pinned route")
	}
	reqs := anthropic.Requests()
	if len(reqs) != 1 || reqs[0].Model != "claude-x" {
		t.Fatalf("anthropic requests = %#v, want one claude-x call", reqs)
	}
}

func TestSetVisionModelRejectsInvalidRefs(t *testing.T) {
	t.Parallel()
	sess := newVisionSession(t, SessionConfig{}, func(req llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("vision")}
	})

	if err := sess.SetVisionModel("anthropic/claude-x"); err == nil {
		t.Fatal("unregistered cross-provider ref must fail")
	}
	if got := sess.VisionModel(); got != "" {
		t.Fatalf("failed set changed the setting to %q", got)
	}
	if err := sess.SetVisionModel("anthropic/"); err == nil {
		t.Fatal("malformed ref with an empty model must fail")
	}
}

func TestSetVisionModelCanonicalizesOffAndSuppressesSemanticNoopEvent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("vision")} })
	sess := newVisionClientSession(t, dir, SessionConfig{StateDir: dir}, NewOpenAIProfile("m"), adapter)

	var changes []events.VisionModelChangedData
	done := make(chan struct{})
	sess.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if ev.Kind == events.EventVisionModelChanged {
			changes = append(changes, ev.Data.(events.VisionModelChangedData))
		}
	}, func() { close(done) })

	if err := sess.SetVisionModel("OFF"); err != nil {
		t.Fatalf("SetVisionModel(OFF): %v", err)
	}
	if err := sess.SetVisionModel("OfF"); err != nil {
		t.Fatalf("SetVisionModel(OfF): %v", err)
	}
	if got := sess.VisionModel(); got != "off" {
		t.Fatalf("VisionModel() = %q, want canonical off", got)
	}
	persisted, err := schema.LoadSessionMeta(dir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if persisted.VisionModel != "off" {
		t.Fatalf("persisted VisionModel = %q, want canonical off", persisted.VisionModel)
	}
	sess.Close()
	<-done
	if len(changes) != 1 || changes[0] != (events.VisionModelChangedData{OldVisionModel: "", NewVisionModel: "off"}) {
		t.Fatalf("vision events = %#v, want one canonical off transition", changes)
	}
}

func TestSetVisionModelCanonicalizesLegacyOffSpellingWithoutEvent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("vision")} })
	sess := newVisionClientSession(t, dir, SessionConfig{StateDir: dir, VisionModel: "OFF"}, NewOpenAIProfile("m"), adapter)

	var changes int
	done := make(chan struct{})
	sess.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if ev.Kind == events.EventVisionModelChanged {
			changes++
		}
	}, func() { close(done) })

	if err := sess.SetVisionModel("OfF"); err != nil {
		t.Fatalf("SetVisionModel(OfF): %v", err)
	}
	if got := sess.VisionModel(); got != "off" {
		t.Fatalf("VisionModel() = %q, want canonical off", got)
	}
	persisted, err := schema.LoadSessionMeta(dir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if persisted.VisionModel != "off" {
		t.Fatalf("persisted VisionModel = %q, want canonical off", persisted.VisionModel)
	}
	sess.Close()
	<-done
	if changes != 0 {
		t.Fatalf("legacy off canonicalization emitted %d events, want none", changes)
	}
}

func TestSetVisionModelPreservesQualifiedOffRef(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	openai := newFakeAdapter("openai", func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("vision")} })
	off := newFakeAdapter("off", func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("vision")} })
	sess := newVisionClientSession(t, dir, SessionConfig{StateDir: dir}, NewOpenAIProfile("m"), openai, off)
	t.Cleanup(func() { sess.Close() })
	drainSessionEvents(sess)

	if err := sess.SetVisionModel("off/model"); err != nil {
		t.Fatalf("SetVisionModel(off/model): %v", err)
	}
	if got := sess.VisionModel(); got != "off/model" {
		t.Fatalf("VisionModel() = %q, want qualified off ref unchanged", got)
	}
}

func TestSetVisionModelStoresAndEmitsEvent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("vision")} })
	sess := newVisionClientSession(t, dir, SessionConfig{StateDir: dir}, NewOpenAIProfile("m"), adapter)
	t.Cleanup(func() { sess.Close() })

	var sawEvent bool
	done := make(chan struct{})
	sess.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if ev.Kind == events.EventVisionModelChanged {
			if d, ok := ev.Data.(events.VisionModelChangedData); ok && d.NewVisionModel == "off" && d.OldVisionModel == "" {
				sawEvent = true
			}
		}
	}, func() { close(done) })

	if err := sess.SetVisionModel("off"); err != nil {
		t.Fatalf("SetVisionModel(off): %v", err)
	}
	if got := sess.VisionModel(); got != "off" {
		t.Fatalf("VisionModel() = %q, want off", got)
	}
	if got := sess.cfg.toSnapshot().VisionModel; got != "off" {
		t.Fatalf("snapshot VisionModel = %q, want off (persistence rides the snapshot)", got)
	}
	persisted, err := schema.LoadSessionMeta(dir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if persisted.VisionModel != "off" {
		t.Fatalf("persisted VisionModel = %q, want off before Close", persisted.VisionModel)
	}
	sess.Close()
	<-done
	if !sawEvent {
		t.Fatal("no EventVisionModelChanged emitted")
	}
}

func TestDescribeImageDefaultsAnUnnamedMediaTypeToPNG(t *testing.T) {
	t.Parallel()
	var sent llm.Request
	sess := newVisionSession(t, SessionConfig{}, func(req llm.Request) llm.Response {
		sent = req
		return llm.Response{Message: llm.Assistant("described")}
	})
	if got := sess.describeImage(context.Background(), tool.ExecResult{ImageData: []byte("image")}); got != "described" {
		t.Fatalf("description = %q", got)
	}
	var image *llm.ImageData
	for _, m := range sent.Messages {
		for _, p := range m.Content {
			if p.Kind == llm.ContentImage {
				image = p.Image
			}
			if p.Kind == llm.ContentDocument {
				t.Fatal("an unnamed media type was sent as a document")
			}
		}
	}
	if image == nil || image.MediaType != "image/png" {
		t.Fatalf("image part = %#v, want an image/png part", image)
	}
}

// Anthropic delivers PDFs inline in tool_result when the row declares PDF
// input. A side-channel call would duplicate the document.
func TestDescribeImage_AnthropicPDFToolResultSkipsTheSideChannel(t *testing.T) {
	t.Parallel()
	anthropic := newFakeAdapter("anthropic", func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("a pdf about cats")} })
	profile := newAnthropicProfile("claude-opus-4-6")
	pdf := []byte("%PDF-1.4 fake")
	if !profile.AcceptsDocumentInput(&llm.DocumentData{Data: pdf, MediaType: "application/pdf"}) {
		t.Fatal("test premise: the fixture Anthropic row must declare pdf input")
	}
	sess := newSession(t, withAdapter(anthropic), withProfile(profile))

	result := sess.describeImageCall(context.Background(), tool.ExecResult{
		ImageData: pdf, ImageMediaType: "application/pdf",
	})
	if result.outcome != visionSideChannelSuccess || result.description != "" {
		t.Fatalf("result = %+v, want the native-delivery skip", result)
	}
	if reqs := anthropic.Requests(); len(reqs) != 0 {
		t.Fatalf("side-channel calls = %d, want 0: the document rides inline", len(reqs))
	}
}

// Keep routing, capability checks, and Google serialization real. Only the
// external provider is scripted: inspect the describing request and the later
// serving request to catch a PDF delivered both as a document and tool media.
func TestDescribeImage_GooglePDFRoutingAndSingleDelivery(t *testing.T) {
	t.Parallel()
	for _, route := range []string{"session", "refusal", "failure"} {
		t.Run(route, func(t *testing.T) {
			t.Parallel()
			type wireContent struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				MIMEType string `json:"mime_type"`
				Data     string `json:"data"`
			}
			type wireStep struct {
				Type    string        `json:"type"`
				Content []wireContent `json:"content"`
				Name    string        `json:"name"`
				CallID  string        `json:"call_id"`
				Result  any           `json:"result"`
			}
			type wireRequest struct {
				Input []wireStep `json:"input"`
			}
			requests := make(chan wireRequest, 2)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(`{"models":[{"name":"models/pdf-model"}]}`))
					return
				}
				var body wireRequest
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				requests <- body
				_, _ = w.Write([]byte(`{"id":"int_pdf","model":"pdf-model","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"pdf-result-4463"}]}]}`))
			}))
			t.Cleanup(srv.Close)
			configured := newFakeErrAdapter("pdfroute", []func(llm.Request) (llm.Response, error){
				func(llm.Request) (llm.Response, error) {
					if route == "refusal" {
						return llm.Response{}, visionRouteRefusal("pdfroute")
					}
					return llm.Response{}, visionRouteError("pdfroute")
				},
			})
			dir := t.TempDir()
			client := registryClientAt(t, dir, map[string]registry.Provider{
				// The configured vision route is deliberately a document-delivering
				// protocol: these subroutes pin the failure→session-model retry
				// choreography, and a chat route never gets that far — the
				// side-channel declines to send a document its adapter strips
				// (#5472), which session_vision_chat_document_test.go holds.
				"pdfroute": {
					Base: "anthropic", APIKey: "test",
					Transport: registry.Transport{BaseURL: "http://pdfroute.test.invalid"},
				},
				"pdfgoogle": {
					Base: "google", APIKey: "test", DefaultModel: "pdf-model", InheritModels: new(false),
					Transport: registry.Transport{BaseURL: srv.URL + "/v1beta"},
					Models: map[string]registry.Model{"pdf-model": {Caps: registry.Caps{
						InputModalities: []string{"text", "image", "pdf"}, MultimodalToolResults: new(true),
					}}},
				},
			}, []string{"pdfgoogle"}, configured)
			cfg := SessionConfig{StateDir: dir}
			if route != "session" {
				cfg.VisionModel = "pdfroute/model-4463"
			}
			sess := newSession(t, withClient(client), withProfile(resolveClientProfile(t, client, "pdfgoogle/pdf-model")), withConfig(cfg))
			pdf := []byte("%PDF-1.4 pdf-data-4463")
			result := sess.describeImageCall(context.Background(), tool.ExecResult{ImageData: pdf, ImageMediaType: "application/pdf"})
			if result.outcome != visionSideChannelSuccess || result.description != "pdf-result-4463" {
				t.Fatalf("route=%s: result=%+v, want Google PDF description", route, result)
			}
			wantConfiguredCalls := 0
			if route != "session" {
				wantConfiguredCalls = 1
			}
			if got := len(configured.Requests()); got != wantConfiguredCalls {
				t.Fatalf("configured-route calls=%d, want %d", got, wantConfiguredCalls)
			}
			if len(requests) != 1 {
				t.Fatalf("Google describe requests=%d, want 1", len(requests))
			}
			description := <-requests
			if len(description.Input) != 1 || description.Input[0].Type != "user_input" || len(description.Input[0].Content) != 2 {
				t.Fatalf("describe request=%+v", description)
			}
			media := description.Input[0].Content[1]
			if media.Type != "document" || media.MIMEType != "application/pdf" {
				t.Fatalf("PDF document item=%+v", media)
			}
			decoded, err := base64.StdEncoding.DecodeString(media.Data)
			if err != nil || !bytes.Equal(decoded, pdf) {
				t.Fatalf("PDF bytes changed: decoded=%q err=%v", decoded, err)
			}

			retained := &llm.ToolResultData{ToolCallID: "call-4463", Name: "read_file", Content: "tool-result-4463", ImageData: pdf, ImageMediaType: "application/pdf"}
			_, err = client.Complete(context.Background(), llm.Request{Provider: "pdfgoogle", Model: "pdf-model", Messages: []llm.Message{
				{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call-4463", Name: "read_file", Arguments: json.RawMessage(`{}`)}}}},
				{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: retained}}},
				llm.User(result.description),
			}})
			if err != nil {
				t.Fatal(err)
			}
			if len(requests) != 1 {
				t.Fatalf("Google serving requests=%d, want 1", len(requests))
			}
			serving := <-requests
			responses, descriptions := 0, 0
			for _, step := range serving.Input {
				switch step.Type {
				case "function_result":
					responses++
					if step.Name != "read_file" || step.Result != "tool-result-4463" {
						t.Fatalf("tool response=%+v, want string result without binary parts", step)
					}
				case "user_input":
					for _, item := range step.Content {
						if item.Type == "document" || item.Type == "image" {
							t.Fatal("PDF was delivered again in the serving request")
						}
						if item.Text == result.description {
							descriptions++
						}
					}
				}
			}
			if responses != 1 || descriptions != 1 || !bytes.Equal(retained.ImageData, pdf) {
				t.Fatalf("responses=%d descriptions=%d retainedPDF=%q", responses, descriptions, retained.ImageData)
			}
		})
	}
}
