package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// newVisionMetaSession builds a session persisted in a fresh temp state
// directory with the openai vision adapter and the given initial setting.
func newVisionMetaSession(t *testing.T, initial string) (*Session, string) {
	t.Helper()
	dir := t.TempDir()
	sess := newVisionClientSession(t, dir, SessionConfig{StateDir: dir, VisionModel: initial}, NewOpenAIProfile("m"), visionReplyAdapter("openai", "vision"))
	return sess, dir
}

// assertVisionModelPersisted asserts the live setting and persisted session
// metadata both hold want.
func assertVisionModelPersisted(t *testing.T, sess *Session, dir, want string) {
	t.Helper()
	if got := sess.VisionModel(); got != want {
		t.Fatalf("VisionModel() = %q, want %q", got, want)
	}
	persisted, err := schema.LoadSessionMeta(dir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if persisted.VisionModel != want {
		t.Fatalf("persisted VisionModel = %q, want %q", persisted.VisionModel, want)
	}
}

// visionModelTransitions closes sess and returns the vision-model change
// events collected from collect.
func visionModelTransitions(t *testing.T, sess *Session, collect func() []events.SessionEvent) []events.VisionModelChangedData {
	t.Helper()
	sess.Close()
	var changes []events.VisionModelChangedData
	for _, ev := range collect() {
		if ev.Kind != events.EventVisionModelChanged {
			continue
		}
		data, ok := ev.Data.(events.VisionModelChangedData)
		if !ok {
			t.Fatalf("EventVisionModelChanged data is %T, want events.VisionModelChangedData", ev.Data)
		}
		changes = append(changes, data)
	}
	return changes
}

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

// VisionSetting off, none, and disabled all skip the side-channel even when the primary is text-only.
func TestDescribeImage_VisionSettingOffNoneDisabled(t *testing.T) {
	t.Parallel()
	for _, setting := range []string{"off", "OFF", "none", "NONE", "disabled", "DISABLED"} {
		t.Run(setting, func(t *testing.T) {
			openai := newFakeErrAdapter("openai", nil)
			sess := newSession(t, withAdapter(openai), withProfile(NewOpenAIProfile("gpt-5.2-codex")),
				withConfig(SessionConfig{VisionModel: setting}))
			result := sess.describeImageCall(context.Background(), visionImageResult())
			if result.outcome != visionSideChannelSuccess || result.description != "" {
				t.Fatalf("setting %q result = %+v, want success with no description", setting, result)
			}
			if len(openai.Requests()) != 0 {
				t.Fatalf("setting %q fired %d calls, want 0", setting, len(openai.Requests()))
			}
		})
	}
}

func TestDescribeImage_RoutesToConfiguredProvider(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	openai := visionReplyAdapter("openai", "session-vision")
	anthropic := visionReplyAdapter("anthropic", "routed-vision")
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
	sess, dir := newVisionMetaSession(t, "")

	collect := drainEventsLossless(sess)

	if err := sess.SetVisionModel("OFF"); err != nil {
		t.Fatalf("SetVisionModel(OFF): %v", err)
	}
	if err := sess.SetVisionModel("OfF"); err != nil {
		t.Fatalf("SetVisionModel(OfF): %v", err)
	}
	assertVisionModelPersisted(t, sess, dir, "off")
	changes := visionModelTransitions(t, sess, collect)
	if len(changes) != 1 || changes[0] != (events.VisionModelChangedData{OldVisionModel: "", NewVisionModel: "off"}) {
		t.Fatalf("vision events = %#v, want one canonical off transition", changes)
	}
}

func TestSetVisionModelCanonicalizesLegacyOffSpellingWithoutEvent(t *testing.T) {
	t.Parallel()
	sess, dir := newVisionMetaSession(t, "OFF")

	collect := drainEventsLossless(sess)

	if err := sess.SetVisionModel("OfF"); err != nil {
		t.Fatalf("SetVisionModel(OfF): %v", err)
	}
	assertVisionModelPersisted(t, sess, dir, "off")
	if changes := visionModelTransitions(t, sess, collect); len(changes) != 0 {
		t.Fatalf("legacy off canonicalization emitted %d events, want none", len(changes))
	}
}

func TestSetVisionModelPreservesQualifiedOffRef(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	openai := visionReplyAdapter("openai", "vision")
	off := visionReplyAdapter("off", "vision")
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
	sess, dir := newVisionMetaSession(t, "")
	t.Cleanup(func() { sess.Close() })

	collect := drainEventsLossless(sess)

	if err := sess.SetVisionModel("off"); err != nil {
		t.Fatalf("SetVisionModel(off): %v", err)
	}
	assertVisionModelPersisted(t, sess, dir, "off")
	if got := sess.cfg.toSnapshot().VisionModel; got != "off" {
		t.Fatalf("snapshot VisionModel = %q, want off (persistence rides the snapshot)", got)
	}
	changes := visionModelTransitions(t, sess, collect)
	var sawEvent bool
	for _, d := range changes {
		if d.NewVisionModel == "off" && d.OldVisionModel == "" {
			sawEvent = true
		}
	}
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

// A document media type reaches the side-channel normalized: case and
// surrounding whitespace must not reclassify a PDF as a raster image, which
// would send document bytes in an image part and open the retry gate to
// documents.
func TestDescribeImage_NormalizesDocumentMediaTypes(t *testing.T) {
	t.Parallel()
	openai := visionReplyAdapter("openai", "a pdf")
	sess := newSession(t, withAdapter(openai), withProfile(NewOpenAIProfile("gpt-5.2")))

	result := sess.describeImageCall(context.Background(), tool.ExecResult{
		ImageData: []byte("%PDF-1.4 fake"), ImageMediaType: " Application/PDF ", ImagePrompt: "describe",
	})
	if result.outcome != visionSideChannelSuccess || result.description != "a pdf" {
		t.Fatalf("normalized-PDF result = %+v, want the side-channel description", result)
	}
	reqs := openai.Requests()
	if len(reqs) != 1 {
		t.Fatalf("side-channel calls = %d, want 1", len(reqs))
	}
	if media := reqs[0].Messages[0].Content[1]; media.Kind != llm.ContentDocument {
		t.Fatalf("media part for a normalized PDF = %v, want ContentDocument", media.Kind)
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
				// (#5472), which the chat-route document cases in this suite hold.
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

// The #5472 host: a session model served behind an OpenAI-compatible gateway
// (chat completions) whose row declares image input only. The chat file part
// is a gateway extension, not a wire contract, so a row that does not declare
// pdf input cannot vouch that the endpoint speaks it — a document describe
// sent there carries the text prompt only, the provider never sees the PDF,
// answers "no document provided", and the round reports the vision provider
// failed after a full round trip, which agents reading the result took for an
// empty or scanned document.
//
// The side-channel must not send that request at all: a document whose route
// cannot represent it stays undelivered, with no wire round trip, and the
// round steers vision unavailable for the file instead of blaming a provider
// that was handed nothing.

type chatVisionFixture struct {
	providerID      string
	inputModalities []string
	mediaPart       string
	description     string
}

// chatVisionSession builds the #5472 session: an openai-compatible provider
// with a real chat-completions transport behind an httptest server, a row
// that declares image input the way a gateway vision model does, and a live
// instance so dispatch reaches the server. The server records every request
// body it receives; a describe request that carries an image part is answered
// as the gateway would answer a populated vision request, and any request
// without one is answered with the document-less error the real gateway
// produced for the stripped PDF describe.
func chatVisionSession(t *testing.T) (*Session, *[]map[string]any) {
	t.Helper()
	return newChatVisionSession(t, chatVisionFixture{
		providerID:      "chatvision",
		inputModalities: []string{"text", "image"},
		mediaPart:       "image_url",
		description:     "image-result-5472",
	})
}

// chatFileVisionSession mirrors chatVisionSession with the one difference
// that matters for the composed world: the row declares pdf input, vouching
// that this gateway speaks the chat file part. The server answers requests
// carrying a file part as a populated vision request, and any request
// without one with the document-less error — a gateway that implements the
// file part but was handed nothing.
func chatFileVisionSession(t *testing.T) (*Session, *[]map[string]any) {
	t.Helper()
	return newChatVisionSession(t, chatVisionFixture{
		providerID:      "chatdocvision",
		inputModalities: []string{"text", "image", "pdf"},
		mediaPart:       "file",
		description:     "file-result-5472",
	})
}

func newChatVisionSession(t *testing.T, fixture chatVisionFixture) (*Session, *[]map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var requests []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"vision-model","object":"model"}]}`))
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, body)
		mu.Unlock()
		if !chatRequestCarriesPart(body, fixture.mediaPart) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"no document provided","type":"invalid_request_error"}}`))
			return
		}
		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			chunk := map[string]any{"id": "describe", "object": "chat.completion.chunk", "model": "vision-model", "choices": []any{
				map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": fixture.description}, "finish_reason": "stop"},
			}}
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", mustJSON(t, chunk))
			return
		}
		fmt.Fprintf(w, `{"id":"describe","object":"chat.completion","model":"vision-model","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, fixture.description)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	client := registryClientAt(t, dir, map[string]registry.Provider{
		fixture.providerID: {
			Base: "openai-compatible", APIKey: "test", DefaultModel: "vision-model", InheritModels: new(false),
			Transport: registry.Transport{BaseURL: srv.URL},
			Models: map[string]registry.Model{"vision-model": {Caps: registry.Caps{
				InputModalities: fixture.inputModalities,
			}}},
		},
	}, []string{fixture.providerID})
	sess := newSession(t, withClient(client),
		withProfile(resolveClientProfile(t, client, fixture.providerID+"/vision-model")),
		withConfig(SessionConfig{StateDir: dir}))
	return sess, &requests
}

// The composed world the file part enables: a chat route whose row declares
// pdf input vouches that the gateway speaks the chat file part, so a PDF
// describe rides the wire as a file part carrying the bytes and the gateway
// answers the description — the #5472 recovery, not a steering message.
func TestDescribeImage_ChatRouteWithPdfInputCarriesFilePart(t *testing.T) {
	t.Parallel()
	sess, requests := chatFileVisionSession(t)

	result := sess.describeImageCall(context.Background(), tool.ExecResult{
		ImageData:      agenttest.PDF(t),
		ImageMediaType: "application/pdf",
		ImagePrompt:    "describe the document",
	})
	if result.outcome != visionSideChannelSuccess || result.description != "file-result-5472" {
		t.Fatalf("PDF describe result = %+v, want the scripted description", result)
	}
	if got := len(*requests); got != 1 {
		t.Fatalf("provider requests = %d, want the one file-part describe: %v", got, *requests)
	}
	body := (*requests)[0]
	messages, _ := body["messages"].([]any)
	message, _ := messages[0].(map[string]any)
	content, _ := message["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("describe content = %#v, want a text part and a file part", message["content"])
	}
	file, _ := content[1].(map[string]any)
	fileObj, _ := file["file"].(map[string]any)
	fileData, _ := fileObj["file_data"].(string)
	if file["type"] != "file" || !strings.HasPrefix(fileData, "data:application/pdf;base64,") {
		t.Fatalf("file part = %#v, want the PDF bytes as a data URI", content[1])
	}
}

// A PDF through the failing path never becomes a wire request: the image-only
// row cannot vouch that this gateway speaks the chat file part, so the
// side-channel reports the undeliverable outcome without spending the round
// trip.
func TestDescribeImage_ChatRoutePDFNeverReachesTheWire(t *testing.T) {
	t.Parallel()
	sess, requests := chatVisionSession(t)

	result := sess.describeImageCall(context.Background(), tool.ExecResult{
		ImageData:      agenttest.PDF(t),
		ImageMediaType: "application/pdf",
		ImagePrompt:    "describe the document",
	})
	if got := len(*requests); got != 0 {
		t.Fatalf("provider requests = %d, want 0: the document cannot reach a chat-completions describe request; wire body: %v", got, *requests)
	}
	if result.outcome == visionSideChannelSuccess || result.description != "" {
		t.Fatalf("PDF describe unexpectedly succeeded: %+v", result)
	}
	if result.outcome != visionSideChannelUndeliverableDocument {
		t.Fatalf("PDF describe outcome = %v, want the undeliverable-document outcome", result.outcome)
	}
}

// The undeliverable outcome must reach the agent as steering that names the
// file, not as a provider failure that sends the agent chasing an empty or
// scanned document.
func TestPersistToolResults_UndeliverablePDFSteersUnavailableNotFailed(t *testing.T) {
	t.Parallel()
	sess, requests := chatVisionSession(t)
	pdf := agenttest.PDF(t)

	calls := []llm.ToolCallData{{
		ID: "call-pdf", Name: "read_file", Type: "function",
		Arguments: json.RawMessage(`{"file_path":"/tmp/report.pdf"}`),
	}}
	results := []tool.ExecResult{{
		CallID: "call-pdf", ToolName: "read_file",
		Output:         "[document: pdf, 48213 bytes, base64 data follows]",
		ImageData:      pdf,
		ImageMediaType: "application/pdf",
	}}
	if err := sess.persistToolResults(context.Background(), calls, results); err != nil {
		t.Fatalf("persistToolResults: %v", err)
	}
	if got := len(*requests); got != 0 {
		t.Fatalf("provider requests = %d, want 0: the document cannot reach a chat-completions describe request; wire body: %v", got, *requests)
	}
	steered := sess.drainSteering()
	if len(steered) != 1 || steered[0].Kind != events.SteeringKindImageDescription {
		t.Fatalf("undeliverable PDF steering = %#v, want one image-description entry", steered)
	}
	if !strings.Contains(steered[0].Text, "/tmp/report.pdf") {
		t.Fatalf("undeliverable PDF steering did not name the file: %q", steered[0].Text)
	}
}

// The gate also covers a vision model the session explicitly configures:
// a chat-protocol route is refused for documents no matter who chose it,
// while the same configured route keeps describing images.
func TestDescribeImage_ConfiguredChatVisionRouteBlocksDocumentsOnly(t *testing.T) {
	t.Parallel()
	sess, requests := chatVisionSession(t)
	sess.cfg.VisionModel = "chatvision/other-model"

	result := sess.describeImageCall(context.Background(), tool.ExecResult{
		ImageData:      agenttest.PDF(t),
		ImageMediaType: "application/pdf",
		ImagePrompt:    "describe the document",
	})
	if result.outcome != visionSideChannelUndeliverableDocument {
		t.Fatalf("configured-route PDF outcome = %v, want the undeliverable-document outcome", result.outcome)
	}
	if got := len(*requests); got != 0 {
		t.Fatalf("configured-route provider requests = %d, want 0", got)
	}

	image := sess.describeImageCall(context.Background(), tool.ExecResult{
		ImageData:      agenttest.PNG(t),
		ImageMediaType: "image/png",
		ImagePrompt:    "describe the image",
	})
	if image.outcome != visionSideChannelSuccess || image.description != "image-result-5472" {
		t.Fatalf("configured-route image result = %+v, want the scripted description", image)
	}
}

// The gate is document-only: a chat vision session skips the side-channel by
// default (delivering tool-result images natively), and when an explicit
// VisionModel is configured it still describes raster images over the wire.
func TestDescribeImage_ChatRouteStillDescribesImages(t *testing.T) {
	t.Parallel()
	sess, requests := chatVisionSession(t)

	native := sess.describeImageCall(context.Background(), tool.ExecResult{
		ImageData:      agenttest.PNG(t),
		ImageMediaType: "image/png",
		ImagePrompt:    "describe the image",
	})
	if native.outcome != visionSideChannelSuccess || native.description != "" || len(*requests) != 0 {
		t.Fatalf("default chat vision result = %+v (requests=%d), want native skip", native, len(*requests))
	}
	sess.cfg.VisionModel = "chatvision/vision-model"
	result := sess.describeImageCall(context.Background(), tool.ExecResult{
		ImageData:      agenttest.PNG(t),
		ImageMediaType: "image/png",
		ImagePrompt:    "describe the image",
	})
	if result.outcome != visionSideChannelSuccess || result.description != "image-result-5472" {
		t.Fatalf("image describe result = %+v, want the scripted description", result)
	}
	if got := len(*requests); got != 1 {
		t.Fatalf("provider requests = %d, want the one image describe", got)
	}
	body := (*requests)[0]
	messages, _ := body["messages"].([]any)
	message, _ := messages[0].(map[string]any)
	content, _ := message["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("image describe content = %#v, want a text part and an image part", message["content"])
	}
	image, _ := content[1].(map[string]any)
	imageURL, _ := image["image_url"].(map[string]any)
	url, _ := imageURL["url"].(string)
	if image["type"] != "image_url" || !strings.HasPrefix(url, "data:image/png;base64,") {
		t.Fatalf("image part = %#v, want image_url carrying the raster data URI", content[1])
	}
}

// The gate must not strand a document the session model can still describe:
// a configured chat vision route cannot carry a PDF, but a document-capable
// session model can, so the side-channel routes there — the same fallback
// the retry leg gives a failed attempt — instead of steering vision
// unavailable. Only when neither route can represent the document is it
// undeliverable.
func TestDescribeImage_ChatVisionRouteFallsBackToDocumentCapableSessionModel(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	chatRequests := 0
	chatSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		chatRequests++
		mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"no document provided","type":"invalid_request_error"}}`))
	}))
	t.Cleanup(chatSrv.Close)

	googleRequests := 0
	googleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"models":[{"name":"models/pdf-model"}]}`))
			return
		}
		mu.Lock()
		googleRequests++
		mu.Unlock()
		_, _ = w.Write([]byte(`{"id":"int_pdf","model":"pdf-model","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"pdf-result-chat-fallback"}]}]}`))
	}))
	t.Cleanup(googleSrv.Close)

	dir := t.TempDir()
	client := registryClientAt(t, dir, map[string]registry.Provider{
		"chatvision": {
			Base: "openai-compatible", APIKey: "test", DefaultModel: "vision-model", InheritModels: new(false),
			Transport: registry.Transport{BaseURL: chatSrv.URL},
			Models: map[string]registry.Model{"vision-model": {Caps: registry.Caps{
				InputModalities: []string{"text", "image"},
			}}},
		},
		"pdfgoogle": {
			Base: "google", APIKey: "test", DefaultModel: "pdf-model", InheritModels: new(false),
			Transport: registry.Transport{BaseURL: googleSrv.URL},
			Models: map[string]registry.Model{"pdf-model": {Caps: registry.Caps{
				InputModalities: []string{"text", "image", "pdf"}, MultimodalToolResults: new(true),
			}}},
		},
	}, []string{"pdfgoogle"})
	cfg := SessionConfig{StateDir: dir, VisionModel: "chatvision/vision-model"}
	sess := newSession(t, withClient(client), withProfile(resolveClientProfile(t, client, "pdfgoogle/pdf-model")), withConfig(cfg))

	result := sess.describeImageCall(context.Background(), tool.ExecResult{
		ImageData:      agenttest.PDF(t),
		ImageMediaType: "application/pdf",
		ImagePrompt:    "describe the document",
	})
	if result.outcome != visionSideChannelSuccess || result.description != "pdf-result-chat-fallback" {
		t.Fatalf("PDF describe via document-capable session model = %+v, want the scripted description", result)
	}
	if chatRequests != 0 {
		t.Fatalf("chat route requests = %d, want 0: the document must never be sent to a route that strips it", chatRequests)
	}
	if googleRequests != 1 {
		t.Fatalf("session model requests = %d, want 1", googleRequests)
	}
}

func TestVisionPromptContractIsUnconditional(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	visionStep := func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("vision")} }
	adapter := newFakeAdapter("openai", agenttest.RepeatSteps(visionStep, 2)...)
	client := llm.NewClient()
	client.Register(adapter)
	sess := newSession(t, withClient(client), withProfile(NewOpenAIProfile("o3-mini")), withDir(dir), withConfig(SessionConfig{}), withStateDir(dir))
	t.Cleanup(func() { sess.Close() })
	go func() {
		for range sess.Events() {
		}
	}()

	intents := []string{
		"Describe the layout and visible controls.",
		"Transcribe the rendered text exactly, including punctuation.",
	}
	var suffix string
	for _, intent := range intents {
		if got := sess.describeImage(context.Background(), tool.ExecResult{ImageData: []byte("image"), ImagePrompt: intent}); got != "vision" {
			t.Fatalf("vision response = %q", got)
		}
		requests := adapter.Requests()
		request := requests[len(requests)-1]
		if len(request.Messages) != 1 || len(request.Messages[0].Content) != 2 {
			t.Fatalf("vision request content shape = %#v", request.Messages)
		}
		prompt := request.Messages[0].Content[0].Text
		wantPrefix := strings.TrimSpace(intent) + "\n\n"
		if !strings.HasPrefix(prompt, wantPrefix) {
			t.Fatalf("prompt does not preserve intent: %q", prompt)
		}
		gotSuffix := strings.TrimPrefix(prompt, wantPrefix)
		if gotSuffix != visionRequestContract {
			t.Fatalf("prompt contract = %q, want one shared contract", gotSuffix)
		}
		if strings.Count(prompt, visionRequestContract) != 1 {
			t.Fatalf("prompt contains %d contract copies, want one", strings.Count(prompt, visionRequestContract))
		}
		if suffix == "" {
			suffix = gotSuffix
		} else if gotSuffix != suffix {
			t.Fatal("description and transcription intents received different contracts")
		}
	}
}

func TestS3Cov_DescribeImage_EmptyData(t *testing.T) {
	t.Parallel()
	called := false
	sess := newVisionSession(t, SessionConfig{}, func(req llm.Request) llm.Response {
		called = true
		return llm.Response{Message: llm.Assistant("x")}
	})
	if got := sess.describeImage(context.Background(), tool.ExecResult{}); got != "" {
		t.Fatalf("expected empty for no image data, got %q", got)
	}
	if called {
		t.Fatal("no API call should be made for empty image data")
	}
}

func TestS3Cov_DescribeImage_ExplorerSkips(t *testing.T) {
	t.Parallel()
	called := false
	sess := newVisionSession(t, SessionConfig{AgentName: "explorer"}, func(req llm.Request) llm.Response {
		called = true
		return llm.Response{Message: llm.Assistant("x")}
	})
	got := sess.describeImage(context.Background(), tool.ExecResult{ImageData: []byte("png")})
	if got != "" || called {
		t.Fatalf("explorer should skip vision; got=%q called=%v", got, called)
	}
}

func TestS3Cov_DescribeImage_PDFDocumentPart(t *testing.T) {
	t.Parallel()
	var sawDocument bool
	sess := newVisionSession(t, SessionConfig{}, func(req llm.Request) llm.Response {
		for _, m := range req.Messages {
			for _, p := range m.Content {
				if p.Kind == llm.ContentDocument && p.Document != nil {
					sawDocument = true
				}
			}
		}
		return llm.Response{Message: llm.Assistant("a pdf about cats")}
	})
	got := sess.describeImage(context.Background(), tool.ExecResult{
		ImageData:      []byte("%PDF-1.4 fake"),
		ImageMediaType: "application/pdf",
	})
	if got != "a pdf about cats" {
		t.Fatalf("description = %q", got)
	}
	if !sawDocument {
		t.Fatal("PDF media type should be sent as a ContentDocument part")
	}
}

func TestS3Cov_DescribeImage_ErrorReturnsEmpty(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&errAdapter{name: "openai", err: errors.New("vision boom")})
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("m")), withDir(dir), withConfig(SessionConfig{}), withStateDir(dir))
	t.Cleanup(func() { sess.Close() })
	go func() {
		for range sess.Events() {
		}
	}()
	got := sess.describeImage(context.Background(), tool.ExecResult{
		ImageData:      []byte("png"),
		ImageMediaType: "image/png",
	})
	if got != "" {
		t.Fatalf("expected empty on API error, got %q", got)
	}
}

// TestS3Cov_DescribeImage_DoesNotPinDetail pins that the side-channel's image
// part names no wire detail: the row's image_detail cap (and each protocol
// builder's own default) governs instead. The literal "original" it used to
// pin is not a valid OpenAI detail, so strict OpenAI-compatible endpoints
// rejected the whole vision request with HTTP 400 (#4489).
func TestS3Cov_DescribeImage_DoesNotPinDetail(t *testing.T) {
	t.Parallel()
	var detail string
	sess := newVisionSession(t, SessionConfig{}, func(req llm.Request) llm.Response {
		for _, m := range req.Messages {
			for _, p := range m.Content {
				if p.Kind == llm.ContentImage && p.Image != nil {
					detail = p.Image.Detail
				}
			}
		}
		return llm.Response{Message: llm.Assistant("x")}
	})
	if got := sess.describeImage(context.Background(), tool.ExecResult{ImageData: []byte("png"), ImageMediaType: "image/png"}); got != "x" {
		t.Fatalf("description = %q", got)
	}
	if detail != "" {
		t.Fatalf(`side-channel image detail = %q, want empty`, detail)
	}
}
