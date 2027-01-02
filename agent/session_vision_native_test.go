package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/model/vision"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// When the session model sees tool-result images natively and no vision model
// is configured, the describing side-channel is pure duplication: the same
// bytes already travel inline in the tool result. The call must not fire.
func TestDescribeImage_SkipsCallWhenSessionModelSeesImagesNatively(t *testing.T) {
	t.Parallel()
	openai := newFakeErrAdapter("openai", nil)
	sess := newSession(t, withClient(newEmbeddedVisionClient(openai)), withProfile(NewOpenAIProfile("gpt-5.2")))

	assertNativeVisionSkip(t, sess, openai)
}

// The skip is per-media and per-protocol: the Responses tool-result shape
// carries no document, so a vision-capable Responses session model still gets
// PDFs described out of band (Anthropic delivers them inline, #4465).
func TestDescribeImage_StillDescribesPDFsWhenSessionModelSeesImages(t *testing.T) {
	t.Parallel()
	openai := visionReplyAdapter("openai", "session-described")
	sess := newSession(t, withAdapter(openai), withProfile(NewOpenAIProfile("gpt-5.2")))

	result := sess.describeImageCall(context.Background(), tool.ExecResult{
		ImageData: []byte("%PDF-1.4 fake"), ImageMediaType: "application/pdf", ImagePrompt: "describe it",
	})
	if result.Outcome != vision.SideChannelSuccess || result.Description != "session-described" {
		t.Fatalf("PDF result = %+v, want the side-channel description", result)
	}
	reqs := openai.Requests()
	if len(reqs) != 1 {
		t.Fatalf("PDF side-channel calls = %d, want 1", len(reqs))
	}
	media := reqs[0].Messages[0].Content[1]
	if media.Kind != llm.ContentDocument {
		t.Fatalf("PDF media part = %v, want ContentDocument", media.Kind)
	}
}

// Anthropic delivers PDFs inline in tool_result when the row declares PDF
// input. A side-channel call would duplicate the document.
func TestDescribeImage_AnthropicPDFToolResultSkipsTheSideChannel(t *testing.T) {
	t.Parallel()
	anthropic := visionReplyAdapter("anthropic", "a pdf about cats")
	profile := newAnthropicProfile("claude-opus-4-6")
	pdf := []byte("%PDF-1.4 fake")
	if !profile.AcceptsDocumentInput(&llm.DocumentData{Data: pdf, MediaType: "application/pdf"}) {
		t.Fatal("test premise: the fixture Anthropic row must declare pdf input")
	}
	sess := newSession(t, withAdapter(anthropic), withProfile(profile))

	result := sess.describeImageCall(context.Background(), tool.ExecResult{
		ImageData: pdf, ImageMediaType: "application/pdf",
	})
	if result.Outcome != vision.SideChannelSuccess || result.Description != "" {
		t.Fatalf("result = %+v, want the native-delivery skip", result)
	}
	if reqs := anthropic.Requests(); len(reqs) != 0 {
		t.Fatalf("side-channel calls = %d, want 0: the document rides inline", len(reqs))
	}
}

// Under Jesse's ruling on #6190, when the active primary model sees media inline
// and VisionModel == "", model_fallbacks entries (including text-only rows) do NOT
// trigger preventive side-channel calls.
func TestDescribeImage_FallbackThatCannotSeeImagesDoesNotPreventNativeSkip(t *testing.T) {
	t.Parallel()
	openai := newFakeErrAdapter("openai", nil)
	sess := newSession(t, withClient(newEmbeddedVisionClient(openai)), withProfile(NewOpenAIProfile("gpt-5.2")),
		withConfig(SessionConfig{ModelFallbacks: []string{"openai/gpt-5.2-codex"}}))

	assertNativeVisionSkip(t, sess, openai)
}

// When the active primary model is text-only, the side-channel runs.
func TestDescribeImage_TextOnlyPrimaryModelRunsSideChannel(t *testing.T) {
	t.Parallel()
	openai := visionReplyAdapter("openai", "session-described")
	sess := newSession(t, withClient(newEmbeddedVisionClient(openai)), withProfile(NewOpenAIProfile("o3-mini")))

	result := sess.describeImageCall(context.Background(), visionImageResult())
	if result.Outcome != vision.SideChannelSuccess || result.Description != "session-described" {
		t.Fatalf("text-only primary result = %+v, want side-channel description", result)
	}
	if len(openai.Requests()) != 1 {
		t.Fatalf("side-channel calls = %d, want 1 for text-only primary", len(openai.Requests()))
	}
}

// Fallbacks that all see tool-result images natively preserve the skip.
func TestDescribeImage_FallbacksThatSeeImagesKeepTheNativeSkip(t *testing.T) {
	t.Parallel()
	openai := newFakeErrAdapter("openai", nil)
	sess := newSession(t, withClient(newEmbeddedVisionClient(openai)), withProfile(NewOpenAIProfile("gpt-5.2")),
		withConfig(SessionConfig{ModelFallbacks: []string{"openai/o4-mini", "openai/gpt-5.2"}}))

	assertNativeVisionSkip(t, sess, openai)
}

// An explicitly configured vision model stays a deliberate instruction even
// when the session model is vision-capable: the ref keeps describing.
func TestDescribeImage_ExplicitRefStillRunsWhenSessionModelSeesImages(t *testing.T) {
	t.Parallel()
	openai := newFakeErrAdapter("openai", nil)
	anthropic := visionReplyAdapter("anthropic", "routed-vision")
	sess := newVisionRouteSession(t, "gpt-5.2", openai, anthropic)

	if got := sess.describeImage(context.Background(), visionImageResult()); got != "routed-vision" {
		t.Fatalf("routed description = %q, want routed-vision", got)
	}
	if len(openai.Requests()) != 0 {
		t.Fatal("session provider received a vision call despite the pinned route")
	}
	reqs := anthropic.Requests()
	if len(reqs) != 1 || reqs[0].Model != "claude-x" {
		t.Fatalf("anthropic requests = %d (model %q), want one claude-x call", len(reqs), visionModelOf(reqs))
	}
}

// The always-try-the-main-model rule: when the configured vision route fails
// for an ordinary provider reason and the session model accepts image input,
// the description retries once on the session model before vision is
// declared unavailable.
func TestDescribeImage_FallsBackToSessionModelWhenConfiguredRouteFails(t *testing.T) {
	t.Parallel()
	openai := visionReplyAdapter("openai", "session-described")
	anthropic := visionRouteFailingAdapter("anthropic", visionRouteError)
	sess := newVisionRouteSession(t, "gpt-5.2", openai, anthropic)

	result := sess.describeImageCall(context.Background(), visionImageResult())
	if result.Outcome != vision.SideChannelSuccess || result.Description != "session-described" {
		t.Fatalf("fallback result = %+v, want the session model's description", result)
	}
	if len(anthropic.Requests()) != 1 {
		t.Fatalf("configured-route calls = %d, want 1", len(anthropic.Requests()))
	}
	reqs := openai.Requests()
	if len(reqs) != 1 || reqs[0].Model != "gpt-5.2" {
		t.Fatalf("session-model fallback calls = %d (model %q), want one gpt-5.2 call", len(reqs), visionModelOf(reqs))
	}
	if reqs[0].ReasoningEffort == nil || *reqs[0].ReasoningEffort != "low" {
		t.Fatalf("fallback effort = %#v, want the clamped vision cap low", reqs[0].ReasoningEffort)
	}
}

// A session model that cannot take image input must never be handed a
// describe request for an image it cannot see: that produces confident
// hallucinated descriptions. Its side-channel failures stay unavailable.
func TestDescribeImage_NoSessionFallbackWhenSessionModelCannotSeeImages(t *testing.T) {
	t.Parallel()
	openai := newFakeErrAdapter("openai", nil)
	anthropic := visionRouteFailingAdapter("anthropic", visionRouteError)
	sess := newVisionRouteSession(t, "m", openai, anthropic)

	result := sess.describeImageCall(context.Background(), visionImageResult())
	if result.Outcome != vision.SideChannelProviderFailure {
		t.Fatalf("text-only main outcome = %v, want provider failure", result.Outcome)
	}
	if len(anthropic.Requests()) != 1 {
		t.Fatalf("configured-route calls = %d, want 1", len(anthropic.Requests()))
	}
	if len(openai.Requests()) != 0 {
		t.Fatalf("text-only session model was asked to describe an image: %d calls", len(openai.Requests()))
	}
}

// The refusal fallback singlecall already owns stays as is: the route
// refuses, the session model describes, no extra attempt appears.
func TestDescribeImage_RefusalOfConfiguredRouteFallsBackToSession(t *testing.T) {
	t.Parallel()
	openai := visionReplyAdapter("openai", "session-described")
	anthropic := visionRouteFailingAdapter("anthropic", visionRouteRefusal)
	sess := newVisionRouteSession(t, "gpt-5.2", openai, anthropic)

	if got := sess.describeImage(context.Background(), visionImageResult()); got != "session-described" {
		t.Fatalf("refusal fallback description = %q, want session-described", got)
	}
	if len(anthropic.Requests()) != 1 || len(openai.Requests()) != 1 {
		t.Fatalf("calls = anthropic %d, session %d; want 1 each", len(anthropic.Requests()), len(openai.Requests()))
	}
}

// A text-only session model is never handed the describe request through
// singlecall's refusal fallback: the configured route's refusal reports
// unavailable instead of asking a model that cannot see the image — the
// hallucination hazard in #4213.
func TestDescribeImage_TextOnlySessionRefusesToDescribeOnRouteRefusal(t *testing.T) {
	t.Parallel()
	openai := newFakeErrAdapter("openai", nil)
	anthropic := visionRouteFailingAdapter("anthropic", visionRouteRefusal)
	sess := newVisionRouteSession(t, "m", openai, anthropic)

	result := sess.describeImageCall(context.Background(), visionImageResult())
	if result.Outcome != vision.SideChannelProviderFailure {
		t.Fatalf("text-only refusal outcome = %v, want provider failure", result.Outcome)
	}
	if len(anthropic.Requests()) != 1 {
		t.Fatalf("configured-route calls = %d, want 1", len(anthropic.Requests()))
	}
	if len(openai.Requests()) != 0 {
		t.Fatalf("refusal fallback handed the image to a text-only session model: %d calls", len(openai.Requests()))
	}
}

// The same refusal path must not hand a PDF to an image-only session model:
// the row declares no pdf input, so a refusing configured route reports
// unavailable instead of describing with a model that cannot see the document.
func TestDescribeImage_PDFRouteRefusalNeverFallsBackToAnImageOnlySessionModel(t *testing.T) {
	t.Parallel()
	openai := newFakeErrAdapter("openai", nil)
	anthropic := visionRouteFailingAdapter("anthropic", visionRouteRefusal)
	sess := newVisionRouteSession(t, "gpt-5.2", openai, anthropic)

	result := sess.describeImageCall(context.Background(), tool.ExecResult{
		ImageData: []byte("%PDF-1.4 fake"), ImageMediaType: "application/pdf",
	})
	if result.Outcome != vision.SideChannelProviderFailure {
		t.Fatalf("PDF refusal outcome = %v, want provider failure", result.Outcome)
	}
	if len(anthropic.Requests()) != 1 {
		t.Fatalf("configured-route calls = %d, want 1", len(anthropic.Requests()))
	}
	if len(openai.Requests()) != 0 {
		t.Fatalf("document refusal fell back to the session model: %d calls", len(openai.Requests()))
	}
}

// The retry is for media the session model is known to take. An image-only
// row never retries a PDF there: the row declares no pdf input, and asking
// blind repeats the hallucination hazard the gate exists to prevent.
func TestDescribeImage_PDFRouteFailureDoesNotRetryOnAnImageOnlySessionModel(t *testing.T) {
	t.Parallel()
	openai := newFakeErrAdapter("openai", nil)
	anthropic := visionRouteFailingAdapter("anthropic", visionRouteError)
	sess := newVisionRouteSession(t, "gpt-5.2", openai, anthropic)

	result := sess.describeImageCall(context.Background(), tool.ExecResult{
		ImageData: []byte("%PDF-1.4 fake"), ImageMediaType: "application/pdf",
	})
	if result.Outcome != vision.SideChannelProviderFailure {
		t.Fatalf("PDF route failure outcome = %v, want provider failure", result.Outcome)
	}
	if len(anthropic.Requests()) != 1 {
		t.Fatalf("configured-route calls = %d, want 1", len(anthropic.Requests()))
	}
	if len(openai.Requests()) != 0 {
		t.Fatalf("PDF retried on the session model: %d calls", len(openai.Requests()))
	}
}

// A refusing configured route falls back to a session model that can see the
// document: the row declares pdf input and the Responses builder represents a
// user-message document as input_file, so the fallback describes rather than
// reporting the route unavailable.
func TestDescribeImage_PDFRouteRefusalFallsBackToADocumentCapableSessionModel(t *testing.T) {
	t.Parallel()
	openai := visionReplyAdapter("openai", "session pdf description")
	anthropic := visionRouteFailingAdapter("anthropic", visionRouteRefusal)
	sess := newVisionRouteSession(t, "gpt-5.4", openai, anthropic)

	result := sess.describeImageCall(context.Background(), tool.ExecResult{
		ImageData: []byte("%PDF-1.4 fake"), ImageMediaType: "application/pdf",
	})
	if result.Outcome != vision.SideChannelSuccess || result.Description != "session pdf description" {
		t.Fatalf("PDF refusal fallback result = %+v, want the session model's description", result)
	}
	if len(anthropic.Requests()) != 1 {
		t.Fatalf("configured-route calls = %d, want 1", len(anthropic.Requests()))
	}
	if len(openai.Requests()) != 1 {
		t.Fatalf("session-model calls = %d, want the refusal fallback", len(openai.Requests()))
	}
}

// The raster-image retry has a document counterpart: when the failed route
// attempt never reached the session model and the session row can see the
// document (pdf input declared, Responses input_file), the PDF retries there
// once before vision is declared unavailable.
func TestDescribeImage_PDFRouteFailureRetriesOnADocumentCapableSessionModel(t *testing.T) {
	t.Parallel()
	openai := visionReplyAdapter("openai", "session pdf description")
	anthropic := visionRouteFailingAdapter("anthropic", visionRouteError)
	sess := newVisionRouteSession(t, "gpt-5.4", openai, anthropic)

	result := sess.describeImageCall(context.Background(), tool.ExecResult{
		ImageData: []byte("%PDF-1.4 fake"), ImageMediaType: "application/pdf",
	})
	if result.Outcome != vision.SideChannelSuccess || result.Description != "session pdf description" {
		t.Fatalf("PDF retry result = %+v, want the session model's description", result)
	}
	if len(anthropic.Requests()) != 1 {
		t.Fatalf("configured-route calls = %d, want 1", len(anthropic.Requests()))
	}
	if len(openai.Requests()) != 1 {
		t.Fatalf("session-model calls = %d, want the retry", len(openai.Requests()))
	}
}

// An unknown fallback does not prevent the native skip when the active primary
// model sees media inline and VisionModel is unset (#6190).
func TestDescribeImage_UncataloguedFallbackDoesNotPreventNativeSkip(t *testing.T) {
	t.Parallel()
	openai := newFakeErrAdapter("openai", nil)
	sess := newSession(t, withClient(newEmbeddedVisionClient(openai)), withProfile(NewOpenAIProfile("gpt-5.2")),
		withConfig(SessionConfig{ModelFallbacks: []string{"openai/gpt-5.2-not-in-catalog"}}))

	assertNativeVisionSkip(t, sess, openai)
}

// When the active primary model is uncatalogued (unknown modalities), it tries
// native image delivery once instead of running the preemptive side-channel.
func TestDescribeImage_UncataloguedPrimaryModelTriesNativeImageOnce(t *testing.T) {
	t.Parallel()
	openai := newFakeErrAdapter("openai", nil)
	sess := newSession(t, withClient(newEmbeddedVisionClient(openai)), withProfile(NewOpenAIProfile("gpt-5.2-not-in-catalog")))

	assertNativeVisionSkip(t, sess, openai)
}

// The unservable-route reroute never hands media to a session model that
// cannot see it either: an unroutable configured vision model plus a
// text-only session row reports vision unavailable with no adapter call.
func TestDescribeImage_UnroutableRouteBlindSessionModelReportsUnavailable(t *testing.T) {
	t.Parallel()
	openai := newFakeErrAdapter("openai", nil)
	sess := newSession(t, withAdapter(openai), withProfile(NewOpenAIProfile("m")),
		withConfig(SessionConfig{VisionModel: "nosuchprov/vision-missing"}))

	result := sess.describeImageCall(context.Background(), visionImageResult())
	if result.Outcome != vision.SideChannelProviderFailure {
		t.Fatalf("unroutable-route blind-session outcome = %v, want provider failure", result.Outcome)
	}
	if len(openai.Requests()) != 0 {
		t.Fatalf("blind session received %d describe calls", len(openai.Requests()))
	}
}

// Under Jesse's ruling on #6190, when the active primary model sees media inline
// and VisionModel is unset, fallbacks (even unresolvable ones) do not trigger
// preventive side-channel calls.
func TestDescribeImage_UnresolvableFallbackDoesNotPreventNativeSkip(t *testing.T) {
	t.Parallel()
	openai := newFakeErrAdapter("openai", nil)
	var resolves atomic.Int32
	sess := newSession(t, withClient(newEmbeddedVisionClient(openai)), withProfile(NewOpenAIProfile("gpt-5.2")),
		withConfig(SessionConfig{
			ModelFallbacks: []string{"ghostprov/ghost-model"},
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				resolves.Add(1)
				return NewOpenAIProfile("gpt-5.2"), nil
			},
		}))

	assertNativeVisionSkip(t, sess, openai)
	if got := resolves.Load(); got != 1 {
		t.Fatalf("resolver calls after describe = %d, want init validation's 1 only", got)
	}
}

// The native-vision check runs without resolving fallbacks: when the primary
// model sees media inline, fallbacks are not resolved and command credentials
// are never executed.
func TestDescribeImage_NativeVisionCheckRunsNoCommandCredentials(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "minted")
	instances := map[string]registry.Provider{
		"cmdprov": {
			Surface:       registry.SurfaceOpenAI,
			Protocol:      registry.ProtocolOpenAIResponses,
			APIKey:        "$(touch " + marker + ")",
			DefaultModel:  "cmd-1",
			Transport:     registry.Transport{BaseURL: "http://cmdprov.test.invalid/v1"},
			InheritModels: new(false),
			Models: map[string]registry.Model{
				"cmd-1": {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
			},
		},
	}
	r := visionScriptedRegistry(t, t.TempDir(), instances)
	sessionProfile, err := provider.Resolve(r, "openai/gpt-5.2")
	if err != nil {
		t.Fatalf("resolve session profile: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	openai := newFakeErrAdapter("openai", nil)
	client.Register(openai)
	var resolves atomic.Int32
	sess := newSession(t, withClient(client), withProfile(sessionProfile),
		withConfig(SessionConfig{
			ModelFallbacks: []string{"cmdprov/cmd-1"},
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				resolves.Add(1)
				return provider.Resolve(r, ref)
			},
		}))
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("init validation did not mint the command credential: %v", statErr)
	}
	os.Remove(marker)

	assertNativeVisionSkip(t, sess, openai)
	if got := resolves.Load(); got != 1 {
		t.Fatalf("resolver calls after describe = %d, want the init validation's 1 only", got)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("the native-vision check materialized the fallback's command credential")
	}
}

// When the active primary model on a gateway sees images inline, fallbacks do not
// trigger side-channel calls (#6190).
func TestDescribeImage_NamespacedFallbackOnAGatewayDoesNotBreakTheNativeSkip(t *testing.T) {
	t.Parallel()
	gw := newFakeErrAdapter("gw", nil)
	r := visionScriptedRegistry(t, t.TempDir(), map[string]registry.Provider{
		"gw": {
			Surface:       registry.SurfaceOpenAI,
			Protocol:      registry.ProtocolOpenAIResponses,
			APIKey:        "k",
			DefaultModel:  "vis-1",
			Transport:     registry.Transport{BaseURL: "http://gw.test.invalid/v1"},
			InheritModels: new(false),
			Models: map[string]registry.Model{
				"vis-1":                     {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
				"anthropic/claude-opus-4-5": {Caps: registry.Caps{InputModalities: []string{"text"}}},
			},
		},
	})
	sessionProfile, err := provider.Resolve(r, "gw/vis-1")
	if err != nil {
		t.Fatalf("resolve session profile: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	client.Register(gw)
	sess := newSession(t, withClient(client), withProfile(sessionProfile),
		withConfig(SessionConfig{ModelFallbacks: []string{"anthropic/claude-opus-4-5"}}))

	assertNativeVisionSkip(t, sess, gw)
}

// A profile renamed through withModelID inherits its source row's input
// modalities, and inherited image input is no evidence the named model sees
// media. An ordinary configured-route failure must not retry the image on
// such a session model: the retry would ask an uncatalogued, possibly
// text-only model and could accept a hallucinated description.
func TestDescribeImage_RouteFailureDoesNotRetryMediaOnAnInheritedRowProfile(t *testing.T) {
	t.Parallel()
	openai := newFakeErrAdapter("openai", nil)
	anthropic := visionRouteFailingAdapter("anthropic", visionRouteError)
	sess := newSession(t, withAdapter(openai), withAdapter(anthropic),
		withProfile(NewOpenAIProfile("gpt-5.2").WithModel("anthropic/claude-x")),
		withConfig(SessionConfig{VisionModel: "anthropic/claude-route-x"}))

	result := sess.describeImageCall(context.Background(), visionImageResult())
	if result.Outcome != vision.SideChannelProviderFailure {
		t.Fatalf("route-failure outcome = %v, want provider failure", result.Outcome)
	}
	if len(anthropic.Requests()) != 1 {
		t.Fatalf("configured-route calls = %d, want 1", len(anthropic.Requests()))
	}
	if len(openai.Requests()) != 0 {
		t.Fatalf("inherited-capability session model received %d retry calls", len(openai.Requests()))
	}
}

// A disabled row in fallbacks does not prevent native skip when the primary sees images (#6190).
func TestDescribeImage_DisabledGatewayRowFallbackDoesNotBreakTheNativeSkip(t *testing.T) {
	t.Parallel()
	gw := newFakeErrAdapter("gw", nil)
	// The session asks every instance it can delegate to for its models as it
	// starts, and no fake adapter answers for the second one.
	second := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(second.Close)
	r := visionScriptedRegistry(t, t.TempDir(), map[string]registry.Provider{
		"gw": {
			Surface:       registry.SurfaceOpenAI,
			Protocol:      registry.ProtocolOpenAIResponses,
			APIKey:        "k",
			DefaultModel:  "vis-1",
			Transport:     registry.Transport{BaseURL: "http://gw.test.invalid/v1"},
			InheritModels: new(false),
			Models: map[string]registry.Model{
				"vis-1": {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
				// Image-capable on a delivering protocol, but disabled —
				// serving never uses this row.
				"anthropic/claude-opus-4-5": {Caps: registry.Caps{InputModalities: []string{"text", "image"}}, Disabled: new(true)},
			},
		},
		// The prefix's instance serves the ref through chat completions,
		// which strips tool-result images.
		"anthropic": {
			Surface:       registry.SurfaceOpenAI,
			Protocol:      registry.ProtocolOpenAIChat,
			APIKey:        "k",
			DefaultModel:  "claude-opus-4-5",
			Transport:     registry.Transport{BaseURL: second.URL + "/v1"},
			InheritModels: new(false),
			Models: map[string]registry.Model{
				"claude-opus-4-5": {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
			},
		},
	})
	sessionProfile, err := provider.Resolve(r, "gw/vis-1")
	if err != nil {
		t.Fatalf("resolve session profile: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	client.Register(gw)
	sess := newSession(t, withClient(client), withProfile(sessionProfile),
		withConfig(SessionConfig{
			ModelFallbacks: []string{"anthropic/claude-opus-4-5"},
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				// Validation needs a same-surface answer; the disabled row
				// means the runner treats the ref as cross-instance.
				return provider.Resolve(r, "openai/gpt-5.2")
			},
		}))

	assertNativeVisionSkip(t, sess, gw)
}

// A session whose profile was resolved on a different registry than its
// client's cannot vouch for native vision at all: the profile's facts say
// nothing about what this client dispatches. Side-channel descriptions keep
// flowing for such a session.
func TestDescribeImage_MismatchedRegistriesKeepTheSideChannel(t *testing.T) {
	t.Parallel()
	gwAdapter := visionReplyAdapter("gw", "a png")
	registryFor := func(imageFallback bool) *registry.Registry {
		mods := []string{"text", "image"}
		if !imageFallback {
			mods = []string{"text"}
		}
		return visionScriptedRegistry(t, t.TempDir(), map[string]registry.Provider{
			"gw": {
				Surface:       registry.SurfaceOpenAI,
				Protocol:      registry.ProtocolOpenAIResponses,
				APIKey:        "k",
				DefaultModel:  "vis-1",
				Transport:     registry.Transport{BaseURL: "http://gw.test.invalid/v1"},
				InheritModels: new(false),
				Models: map[string]registry.Model{
					"vis-1": {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
					"fb-1":  {Caps: registry.Caps{InputModalities: mods}},
				},
			},
		})
	}
	// The profile's registry vouches for the fallback; the client's registry,
	// the one serving answers from, does not.
	profileRegistry := registryFor(true)
	clientRegistry := registryFor(false)
	sessionProfile, err := provider.Resolve(profileRegistry, "gw/vis-1")
	if err != nil {
		t.Fatalf("resolve session profile: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(clientRegistry))
	client.Register(gwAdapter)
	// A fallback whose row the profile's registry vouches for, and the same
	// registry mismatch, so the guard must break the chain before the
	// fallback's facts are even read.
	sess := newSession(t, withClient(client), withProfile(sessionProfile),
		withConfig(SessionConfig{ModelFallbacks: []string{"fb-1"}}))

	result := sess.describeImageCall(context.Background(), visionImageResult())
	if result.Outcome != vision.SideChannelSuccess || result.Description != "a png" {
		t.Fatalf("client-registry result = %+v, want the side-channel description", result)
	}
	if len(gwAdapter.Requests()) != 1 {
		t.Fatalf("side-channel calls = %d, want 1", len(gwAdapter.Requests()))
	}
}

// The primary alone cannot vouch across a registry mismatch either: a
// Responses-protocol profile from another registry must not skip when this
// client's registry knows the same provider/model as chat completions, which
// strips tool-result images.
func TestDescribeImage_MismatchedRegistryProfileDoesNotSkipForThePrimaryAlone(t *testing.T) {
	t.Parallel()
	gwAdapter := visionReplyAdapter("gw", "a png")
	registryFor := func(protocol string) *registry.Registry {
		return visionScriptedRegistry(t, t.TempDir(), map[string]registry.Provider{
			"gw": {
				Surface:       registry.SurfaceOpenAI,
				Protocol:      protocol,
				APIKey:        "k",
				DefaultModel:  "vis-1",
				Transport:     registry.Transport{BaseURL: "http://gw.test.invalid/v1"},
				InheritModels: new(false),
				Models: map[string]registry.Model{
					"vis-1": {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
				},
			},
		})
	}
	// The profile's registry says Responses — the primary sees tool-result
	// images natively; the client's registry says chat completions, which
	// strip them.
	sessionProfile, err := provider.Resolve(registryFor(registry.ProtocolOpenAIResponses), "gw/vis-1")
	if err != nil {
		t.Fatalf("resolve session profile: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(registryFor(registry.ProtocolOpenAIChat)))
	client.Register(gwAdapter)
	sess := newSession(t, withClient(client), withProfile(sessionProfile))

	result := sess.describeImageCall(context.Background(), visionImageResult())
	if result.Outcome != vision.SideChannelSuccess || result.Description != "a png" {
		t.Fatalf("primary-mismatch result = %+v, want the side-channel description", result)
	}
	if len(gwAdapter.Requests()) != 1 {
		t.Fatalf("side-channel calls = %d, want 1", len(gwAdapter.Requests()))
	}
}

// When both the configured route and the session model refuse, singlecall
// reports ErrAllModelsRefused after its own single session attempt; the
// vision path must not add a third.
func TestDescribeImage_AllModelsRefusedMakesNoExtraSessionAttempt(t *testing.T) {
	t.Parallel()
	openai := visionRouteFailingAdapter("openai", visionRouteRefusal)
	anthropic := visionRouteFailingAdapter("anthropic", visionRouteRefusal)
	sess := newVisionRouteSession(t, "gpt-5.2", openai, anthropic)

	result := sess.describeImageCall(context.Background(), visionImageResult())
	if result.Outcome != vision.SideChannelProviderFailure {
		t.Fatalf("all-refused outcome = %v, want provider failure", result.Outcome)
	}
	if len(anthropic.Requests()) != 1 || len(openai.Requests()) != 1 {
		t.Fatalf("calls = anthropic %d, session %d; want 1 each with no third attempt", len(anthropic.Requests()), len(openai.Requests()))
	}
}

// An unservable configured route is singlecall's to reroute onto the session
// model; when that run fails ordinarily, the retry must not re-ask the
// session model singlecall already tried.
func TestDescribeImage_UnservableRouteReroutesWithoutRetry(t *testing.T) {
	t.Parallel()
	openai := visionRouteFailingAdapter("openai", visionRouteError)
	// The route's provider does not exist: no override is registered and the
	// registry cannot resolve it, so CanServe fails and singlecall reroutes
	// the attempt onto the session model before any wire call.
	sess := newSession(t, withAdapter(openai), withProfile(NewOpenAIProfile("gpt-5.2")),
		withConfig(SessionConfig{VisionModel: "nosuchprov/vision-missing"}))

	result := sess.describeImageCall(context.Background(), visionImageResult())
	if result.Outcome != vision.SideChannelProviderFailure {
		t.Fatalf("rerouted failure outcome = %v, want provider failure", result.Outcome)
	}
	reqs := openai.Requests()
	if len(reqs) != 1 {
		t.Fatalf("session-model calls = %d, want exactly the one rerouted attempt", len(reqs))
	}
}

// A refusal whose session-model fallback then fails ordinarily returns a
// joined error, not ErrAllModelsRefused; the retry must still not re-ask the
// session model that already failed.
func TestDescribeImage_RefusalFallbackFailureDoesNotRetryTheSessionModel(t *testing.T) {
	t.Parallel()
	openai := visionRouteFailingAdapter("openai", visionRouteError)
	anthropic := visionRouteFailingAdapter("anthropic", visionRouteRefusal)
	sess := newVisionRouteSession(t, "gpt-5.2", openai, anthropic)

	result := sess.describeImageCall(context.Background(), visionImageResult())
	if result.Outcome != vision.SideChannelProviderFailure {
		t.Fatalf("refusal fallback failure outcome = %v, want provider failure", result.Outcome)
	}
	if len(anthropic.Requests()) != 1 || len(openai.Requests()) != 1 {
		t.Fatalf("calls = anthropic %d, session %d; want 1 each with no retry", len(anthropic.Requests()), len(openai.Requests()))
	}
}

// An owned side-channel timeout spends the fixed deadline; the retry must not
// fire a doomed second request on the session model under the dead context.
func TestDescribeImage_OwnedTimeoutDoesNotRetryOnTheSessionModel(t *testing.T) {
	t.Parallel()
	openai := newFakeErrAdapter("openai", nil)
	anthropic := &contextBlockingAdapter{name: "anthropic", started: make(chan struct{}), canceled: make(chan struct{})}
	sess := newSession(t, withAdapter(openai), withAdapter(anthropic), withProfile(NewOpenAIProfile("gpt-5.2")),
		withConfig(SessionConfig{
			VisionModel: "anthropic/claude-x",
			testOnly:    testConfig{visionSideChannelTimeout: 20 * time.Millisecond},
		}))

	result := sess.describeImageCall(context.Background(), visionImageResult())
	if result.Outcome != vision.SideChannelOwnedTimeout {
		t.Fatalf("timeout outcome = %v, want owned timeout", result.Outcome)
	}
	if len(openai.Requests()) != 0 {
		t.Fatalf("timeout retried on the session model: %d calls", len(openai.Requests()))
	}
}

// The tool round mirrors the call-level skip: a session model with native
// tool-result vision reads an image with no steering, no warning, and no
// side-channel call.
func TestPersistImage_NoSteeringWhenSessionModelSeesImagesNatively(t *testing.T) {
	t.Parallel()
	openai := newFakeErrAdapter("openai", nil)
	// A per-test git root bounds instruction-doc discovery: an ambient temp
	// workspace inside an enclosing repository would otherwise load that
	// repository's oversized AGENTS.md and emit the intentional truncation
	// warning this test asserts none of.
	workDir := t.TempDir()
	initGitRepo(t, workDir)
	sess := newSession(t, withClient(newEmbeddedVisionClient(openai)), withProfile(NewOpenAIProfile("gpt-5.2")), withDir(workDir))

	var kinds []events.EventKind
	done := make(chan struct{})
	sess.ConsumeEventsLossless(func(ev events.SessionEvent) {
		kinds = append(kinds, ev.Kind)
	}, func() { close(done) })

	if err := sess.persistToolResults(context.Background(),
		[]llm.ToolCallData{{ID: "c1", Name: "read_file", Arguments: []byte(`{"file_path":"/tmp/a.png"}`)}},
		[]tool.ExecResult{{CallID: "c1", ToolName: "read_file", ImageData: []byte("png"), ImageMediaType: "image/png"}},
	); err != nil {
		t.Fatalf("persistToolResults: %v", err)
	}
	if steered := sess.drainSteering(); len(steered) != 0 {
		t.Fatalf("native-vision round steered %#v, want no image-description or unavailable steering", steered)
	}
	sess.Close()
	<-done
	if slices.Contains(kinds, events.EventWarning) {
		t.Fatalf("native-vision round emitted warnings %v, want none", kinds)
	}
	if len(openai.Requests()) != 0 {
		t.Fatalf("native-vision round made %d side-channel calls, want 0", len(openai.Requests()))
	}
}

func visionModelOf(reqs []llm.Request) string {
	if len(reqs) == 0 {
		return ""
	}
	return reqs[0].Model
}

// assertNativeVisionSkip drives the side channel through sess and requires the
// native skip: success with no description and no provider adapter call.
func assertNativeVisionSkip(t *testing.T, sess *Session, adapter *fakeErrAdapter) {
	t.Helper()
	result := sess.describeImageCall(context.Background(), visionImageResult())
	if result.Outcome != vision.SideChannelSuccess || result.Description != "" {
		t.Fatalf("native-vision result = %+v, want success with no description", result)
	}
	if len(adapter.Requests()) != 0 {
		t.Fatalf("side-channel fired %d calls, want 0", len(adapter.Requests()))
	}
}

// newEmbeddedVisionClient is the one-registry production shape: the client
// answers from the same embedded registry NewOpenAIProfile resolves on.
func newEmbeddedVisionClient(openai llm.ProviderAdapter) *llm.Client {
	c := llm.NewClient()
	c.Register(openai)
	return c
}

// newVisionRouteSession builds a session whose explicit vision route is
// anthropic/claude-x, with openai as the session model provider and anthropic
// serving the configured route.
func newVisionRouteSession(t *testing.T, sessionModel string, openai, anthropic llm.ProviderAdapter) *Session {
	t.Helper()
	return newSession(t, withAdapter(openai), withAdapter(anthropic),
		withProfile(NewOpenAIProfile(sessionModel)),
		withConfig(SessionConfig{VisionModel: "anthropic/claude-x"}))
}

// newVisionProviderFailureSession builds a session whose configured vision
// route is served by the openai adapter and fails every request with failure.
func newVisionProviderFailureSession(t *testing.T, failure error) *Session {
	t.Helper()
	adapter := newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, failure
		},
	})
	return newSession(t, withAdapter(adapter), withProfile(NewOpenAIProfile("m")),
		withConfig(SessionConfig{VisionModel: "openai/vision-m"}))
}

// visionWarningMessages collects every warning message emitted while f runs.
func visionWarningMessages(sess *Session, f func()) []string {
	var msgs []string
	done := make(chan struct{})
	sess.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if w, ok := ev.Data.(events.WarningData); ok {
			msgs = append(msgs, w.Message)
		}
	}, func() { close(done) })
	f()
	sess.Close()
	<-done
	return msgs
}

// A typed provider failure stays diagnosable through structured metadata —
// provider, status, code — while the provider's own response text, which can
// echo request or credential material, reaches neither steering (sent to the
// session's own provider) nor the warning.
func TestDescribeImage_ProviderFailureExposesOnlyStructuredCause(t *testing.T) {
	t.Parallel()
	sess := newVisionProviderFailureSession(t, visionRouteError("openai"))

	var result vision.SideChannelResult
	msgs := visionWarningMessages(sess, func() {
		result = sess.describeImageCall(context.Background(), visionImageResult())
	})
	if result.Outcome != vision.SideChannelProviderFailure {
		t.Fatalf("outcome = %v, want provider failure", result.Outcome)
	}
	for _, m := range msgs {
		if strings.Contains(m, "vision route exploded") {
			t.Fatalf("warning message = %q, want the provider's own text kept out", m)
		}
	}
	steering := vision.FailureSteering("/tmp/a.png", result)
	if !strings.Contains(steering, "status 500") {
		t.Fatalf("steering = %q, want the structured status", steering)
	}
	if strings.Contains(steering, "vision route exploded") {
		t.Fatalf("steering = %q, want the provider's own text kept out", steering)
	}
}

// A rejection that echoes credential material must not leak it into steering
// (sent to the session's provider) or the warning; the structured status still
// names the cause.
func TestDescribeImage_CredentialEchoStaysOutOfSteeringAndWarning(t *testing.T) {
	t.Parallel()
	const echoed = "sk-live-abc123"
	raw := map[string]any{"error": map[string]any{"code": "invalid_api_key"}}
	sess := newVisionProviderFailureSession(t, llm.ErrorFromHTTPStatus("openai", 401, "invalid x-api-key "+echoed, raw, nil))

	var result vision.SideChannelResult
	msgs := visionWarningMessages(sess, func() {
		result = sess.describeImageCall(context.Background(), visionImageResult())
	})
	if result.Outcome != vision.SideChannelProviderFailure {
		t.Fatalf("outcome = %v, want provider failure", result.Outcome)
	}
	steering := vision.FailureSteering("/tmp/a.png", result)
	if strings.Contains(steering, echoed) {
		t.Fatalf("steering = %q, want the echoed credential kept out", steering)
	}
	if !strings.Contains(steering, "status 401") {
		t.Fatalf("steering = %q, want the structured status", steering)
	}
	for _, m := range msgs {
		if strings.Contains(m, echoed) {
			t.Fatalf("warning message = %q, want the echoed credential kept out", m)
		}
	}
}

// An untyped error keeps the sanitized shape: request URLs and transport
// details an arbitrary error may carry must not reach the warning.
func TestDescribeImage_UntypedFailureWarningStaysSanitized(t *testing.T) {
	t.Parallel()
	sess := newVisionProviderFailureSession(t, errors.New("dial https://request.example/secret failed"))

	var result vision.SideChannelResult
	msgs := visionWarningMessages(sess, func() {
		result = sess.describeImageCall(context.Background(), visionImageResult())
	})
	if result.Outcome != vision.SideChannelProviderFailure {
		t.Fatalf("outcome = %v, want provider failure", result.Outcome)
	}
	if steering := vision.FailureSteering("/tmp/a.png", result); strings.Contains(steering, "request.example") {
		t.Fatalf("steering = %q, want the untyped error's details kept out", steering)
	}
	if slices.ContainsFunc(msgs, func(m string) bool {
		return strings.Contains(m, "request.example")
	}) {
		t.Fatalf("warning messages = %q, want the untyped error's details kept out", msgs)
	}
}

// visionChatProvider is a chat-completions gateway row with the named default
// model and declared model rows, reachable through a scripted adapter.
func visionChatProvider(name, defaultModel string, models map[string]registry.Model) registry.Provider {
	return registry.Provider{
		Surface: registry.SurfaceGeneric, Protocol: registry.ProtocolOpenAIChat,
		APIKey: "k", DefaultModel: defaultModel, InheritModels: new(false),
		Transport: registry.Transport{BaseURL: "http://" + name + ".test.invalid/v1"},
		Models:    models,
	}
}

// visionScriptedClient builds a client over r with adapters registered.
func visionScriptedClient(r *registry.Registry, adapters ...llm.ProviderAdapter) *llm.Client {
	c := llm.NewClient(llm.WithRegistry(r))
	for _, a := range adapters {
		c.Register(a)
	}
	return c
}

// newSessionWithToolResultImage builds a session over client and profile with
// one tool-result image turn already in history.
func newSessionWithToolResultImage(t *testing.T, client *llm.Client, profile *provider.Profile, cfg SessionConfig) *Session {
	t.Helper()
	sess := newSession(t, withClient(client), withProfile(profile), withConfig(cfg))
	sess.appendTurn(schema.TurnToolResults, imageToolResultMessage())
	return sess
}

// TestNativeVisionTryOnce_UnknownModalityChatModelSucceedsNatively verifies
// that an unknown-modality Chat Completions model (no InputModalities declared)
// skips the preemptive describeImageCall side-channel, delivers the tool-result
// image natively over the Chat Completions wire as a follow-up user image_url
// message, and advertises Regime 2 (PDF-only vision_prompt) for read_file.
func TestNativeVisionTryOnce_UnknownModalityChatModelSucceedsNatively(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var wireBodies []map[string]any
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"mystery-1","object":"model"}]}`))
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		callCount++
		n := callCount
		wireBodies = append(wireBodies, body)
		mu.Unlock()

		var msg map[string]any
		if n == 1 {
			msg = map[string]any{
				"role": "assistant",
				"tool_calls": []map[string]any{{
					"id":   "call_read",
					"type": "function",
					"function": map[string]any{
						"name":      "read_file",
						"arguments": `{"file_path":"pic.png","intent":"Reading image"}`,
					},
				}},
			}
		} else {
			msg = map[string]any{"role": "assistant", "content": "saw the image"}
		}
		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			delta := map[string]any{"role": "assistant"}
			finish := "stop"
			if n == 1 {
				finish = "tool_calls"
				delta["tool_calls"] = []map[string]any{{
					"index": 0,
					"id":    "call_read",
					"type":  "function",
					"function": map[string]any{
						"name":      "read_file",
						"arguments": `{"file_path":"pic.png","intent":"Reading image"}`,
					},
				}}
			} else {
				delta["content"] = "saw the image"
			}
			chunk := map[string]any{
				"id": "cmpl", "object": "chat.completion.chunk", "model": "mystery-1",
				"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
			}
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", mustJSON(t, chunk))
			return
		}
		resp := map[string]any{
			"id": "cmpl", "object": "chat.completion", "model": "mystery-1",
			"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": "stop"}},
		}
		_, _ = w.Write([]byte(mustJSON(t, resp)))
	}))
	t.Cleanup(srv.Close)

	workDir := t.TempDir()
	initGitRepo(t, workDir)
	if err := os.WriteFile(filepath.Join(workDir, "pic.png"), agenttest.PNG(t), 0o644); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	client := registryClientAt(t, stateDir, map[string]registry.Provider{
		"gw": {
			Base: "openai-compatible", APIKey: "test", DefaultModel: "mystery-1", InheritModels: new(false),
			Transport: registry.Transport{BaseURL: srv.URL},
			Models:    map[string]registry.Model{"mystery-1": {}},
		},
	}, []string{"gw"})
	sess := newSession(t,
		withClient(client),
		withProfile(resolveClientProfile(t, client, "gw/mystery-1")),
		withDir(workDir),
		withConfig(SessionConfig{StateDir: stateDir}),
	)

	// read_file must use Regime 2 (PDF-only vision_prompt), not Regime 3 (image+PDF).
	rf, ok := findToolDef(sess.ToolDefinitions(), "read_file")
	if !ok {
		t.Fatal("read_file not advertised")
	}
	wantPDFOnly := tool.DefReadFilePDFVisionOnly()
	if rf.Description != wantPDFOnly.Description {
		t.Fatalf("read_file description for unknown-modality chat model did not match Regime 2 PDF-only definition")
	}

	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "inspect pic.png", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	// Exactly 2 requests: round 0 (tool call) and round 1 (native image). Zero side-channel calls!
	if len(wireBodies) != 2 {
		t.Fatalf("wire request count = %d, want 2 (no side-channel call)", len(wireBodies))
	}
	if !chatRequestCarriesImage(wireBodies[1]) {
		t.Fatalf("round 1 chat request did not carry follow-up user image_url part: %v", wireBodies[1]["messages"])
	}
}

// TestNativeVisionTryOnce_RejectLatchesRecoversAndFreshOnModelSwitch verifies
// the full try-once -> 4xx image-unsupported -> latch -> strip + steer + retry
// -> no repeat 400 on 2nd image -> fresh attempt after SetModel lifecycle.
func TestNativeVisionTryOnce_RejectLatchesRecoversAndFreshOnModelSwitch(t *testing.T) {
	t.Parallel()
	t.Run("model", func(t *testing.T) {
		testNativeVisionRejection(t, "Invalid content type. image_url is only supported by certain models.")
	})
	t.Run("format", func(t *testing.T) {
		testNativeVisionRejection(t, "Unsupported image format")
	})
}

func testNativeVisionRejection(t *testing.T, rejection string) {
	dir := t.TempDir()
	r := visionScriptedRegistry(t, dir, map[string]registry.Provider{
		"gw": visionChatProvider("gw", "blind-unknown", map[string]registry.Model{
			"blind-unknown":  {},
			"vision-unknown": {},
		}),
	})

	var calls atomic.Int32
	var rejectedModelImageCalls atomic.Int32
	var visionModelImageCalls atomic.Int32
	adapter := &agenttest.ScriptedAdapter{
		Provider: "gw",
		FaultResponder: func(req llm.Request) error {
			hasImg := len(toolResultImages(req)) > 0 || len(userMessageImages(req)) > 0
			if req.Model == "blind-unknown" && hasImg {
				rejectedModelImageCalls.Add(1)
				return llm.ErrorFromHTTPStatus("gw", 400, rejection, nil, nil)
			}
			return nil
		},
		Responder: func(req llm.Request) llm.Response {
			if req.Model == "vision-unknown" && len(toolResultImages(req)) > 0 {
				visionModelImageCalls.Add(1)
			}
			switch calls.Add(1) {
			case 1:
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID: "call_img_1", Name: "read_file", Type: "function",
					Arguments: json.RawMessage(`{"file_path":"a.png","intent":"Reading first image"}`),
				})
			case 2:
				return agenttest.FinalResponse("recovered turn 1")
			case 3:
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID: "call_img_2", Name: "read_file", Type: "function",
					Arguments: json.RawMessage(`{"file_path":"b.png","intent":"Reading second image"}`),
				})
			case 4:
				return agenttest.FinalResponse("turn 2 no wasted 400")
			case 5:
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID: "call_img_3", Name: "read_file", Type: "function",
					Arguments: json.RawMessage(`{"file_path":"c.png","intent":"Reading third image"}`),
				})
			default:
				return agenttest.FinalResponse("turn 3 saw image natively")
			}
		},
	}

	workDir := t.TempDir()
	initGitRepo(t, workDir)
	png := agenttest.PNG(t)
	for _, name := range []string{"a.png", "b.png", "c.png"} {
		if err := os.WriteFile(filepath.Join(workDir, name), png, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	client := visionScriptedClient(r, adapter)
	prof := resolveClientProfile(t, client, "gw/blind-unknown")
	sess := newSession(t,
		withClient(client),
		withProfile(prof),
		withDir(workDir),
		withConfig(SessionConfig{
			StateDir:              dir,
			MaxToolRoundsPerInput: 2,
			ResolveProfile:        func(ref string) (*provider.Profile, error) { return provider.Resolve(r, ref) },
			testOnly:              testConfig{skipGitSnapshot: true},
		}),
	)

	ctx := t.Context()

	// Turn 1: tries image once -> 400 -> latches -> strips + steers unavailable -> retries -> succeeds
	// within the same round so MaxToolRoundsPerInput=2 is not exhausted by recovery.
	reply1, err := sess.ProcessInput(ctx, "read a.png", nil)
	if err != nil {
		t.Fatalf("Turn 1 ProcessInput: %v", err)
	}
	if reply1 != "recovered turn 1" {
		t.Fatalf("Turn 1 reply = %q, want recovered turn 1 (recovery must retry inside round 2 without tripping MaxToolRoundsPerInput)", reply1)
	}
	if got := rejectedModelImageCalls.Load(); got != 1 {
		t.Fatalf("blind-unknown image calls after turn 1 = %d, want exactly 1 (must not loop into describeImageCall)", got)
	}
	// Verify a clean steering turn was recorded for the unavailable image.
	sess.mu.Lock()
	steeringFound := false
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindImageDescription {
			steeringFound = true
			break
		}
	}
	sess.mu.Unlock()
	if !steeringFound {
		t.Fatal("expected image-description unavailable steering turn after native-image rejection recovery")
	}

	// After latch, read_file definition switches to Regime 3 (base DefReadFile).
	rf, _ := findToolDef(sess.ToolDefinitions(), "read_file")
	if rf.Description != tool.DefReadFile().Description {
		t.Fatal("read_file definition did not switch to Regime 3 after native-image latch")
	}

	// Turn 2: 2nd image read on same latched model must NOT send raw image bytes or trigger a 400.
	if _, err := sess.ProcessInput(ctx, "read b.png", nil); err != nil {
		t.Fatalf("Turn 2 ProcessInput: %v", err)
	}
	if got := rejectedModelImageCalls.Load(); got != 1 {
		t.Fatalf("blind-unknown image calls after turn 2 = %d, want still 1 (latched)", got)
	}

	// Turn 3: Switch model via SetModel -> fresh key -> tries natively and succeeds!
	if err := sess.SetModel("", "gw/vision-unknown"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if _, err := sess.ProcessInput(ctx, "read c.png", nil); err != nil {
		t.Fatalf("Turn 3 ProcessInput: %v", err)
	}
	if got := visionModelImageCalls.Load(); got < 1 {
		t.Fatalf("vision-unknown image calls = %d, want >= 1 (fresh key after SetModel)", got)
	}
	reqs := adapter.Requests()
	if last := reqs[len(reqs)-1]; last.Model != "vision-unknown" || len(toolResultImages(last)) != 3 {
		t.Fatalf("final vision-unknown request model=%q images=%d, want vision-unknown with all 3 preserved tool-result images", last.Model, len(toolResultImages(last)))
	}
}

// TestNativeVisionTryOnce_NonImage400DoesNotLatchSession verifies end-to-end
// that a non-image 400 error on a request carrying a tool-result image fails
// normally without latching the model as image-unsupported.
func TestNativeVisionTryOnce_NonImage400DoesNotLatchSession(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r := visionScriptedRegistry(t, dir, map[string]registry.Provider{
		"gw": visionChatProvider("gw", "mystery-1", map[string]registry.Model{
			"mystery-1": {},
		}),
	})
	var calls atomic.Int32
	adapter := &agenttest.ScriptedAdapter{
		Provider: "gw",
		FaultResponder: func(llm.Request) error {
			if calls.Add(1) == 1 {
				return llm.ErrorFromHTTPStatus("gw", 400, "invalid parameter: temperature", nil, nil)
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response {
			return agenttest.FinalResponse("ok")
		},
	}
	client := visionScriptedClient(r, adapter)
	prof := resolveClientProfile(t, client, "gw/mystery-1")
	sess := newSessionWithToolResultImage(t, client, prof, SessionConfig{StateDir: dir})

	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "first", nil); err == nil {
		t.Fatal("first turn unexpectedly succeeded; want non-image 400 failure")
	}
	if sess.isNativeImageUnsupported(prof) {
		t.Fatal("non-image 400 falsely latched nativeImageUnsupported")
	}
	// Subsequent turn must still carry the tool-result image natively.
	if _, err := sess.ProcessInput(ctx, "second", nil); err != nil {
		t.Fatalf("second turn ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 2 || len(toolResultImages(reqs[1])) != 1 {
		t.Fatalf("requests = %d, second turn images = %d; want 2 requests and 1 image on second turn", len(reqs), len(toolResultImages(reqs[len(reqs)-1])))
	}
}

// TestNativeVisionTryOnce_TextOnlyRowSkipsImagesUpFront verifies that a
// positively declared text-only row (InputModalities: ["text"]) strips
// tool-result image bytes up front without causing a needless 400.
func TestNativeVisionTryOnce_TextOnlyRowSkipsImagesUpFront(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r := visionScriptedRegistry(t, dir, map[string]registry.Provider{
		"gw": visionChatProvider("gw", "text-only", map[string]registry.Model{
			"text-only": {Caps: registry.Caps{InputModalities: []string{"text"}}},
		}),
	})
	adapter := &agenttest.ScriptedAdapter{
		Provider: "gw",
		FaultResponder: func(req llm.Request) error {
			if len(toolResultImages(req)) > 0 {
				return llm.ErrorFromHTTPStatus("gw", 400, "model does not support image input", nil, nil)
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response {
			return agenttest.FinalResponse("ok")
		},
	}
	client := visionScriptedClient(r, adapter)
	prof := resolveClientProfile(t, client, "gw/text-only")
	sess := newSessionWithToolResultImage(t, client, prof, SessionConfig{StateDir: dir})

	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "continue", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1 (no wasted 400)", len(reqs))
	}
	if len(toolResultImages(reqs[0])) != 0 {
		t.Fatal("text-only row received tool-result image bytes")
	}
}

// TestNativeVisionTryOnce_DistinctVisionFallbackDescribesOnReject verifies that
// when an image in history triggers a native-image rejection and a distinct
// VisionModel is configured, recovery describes the image via that distinct
// vision model (never looping back into the rejecting model), strips raw bytes,
// and retries cleanly.
func TestNativeVisionTryOnce_DistinctVisionFallbackDescribesOnReject(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r := visionScriptedRegistry(t, dir, map[string]registry.Provider{
		"gw": visionChatProvider("gw", "blind-unknown", map[string]registry.Model{
			"blind-unknown": {},
		}),
		"vis": visionChatProvider("vis", "v1", map[string]registry.Model{
			"v1": {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
		}),
	})
	gwAdapter := &agenttest.ScriptedAdapter{
		Provider: "gw",
		FaultResponder: func(req llm.Request) error {
			if len(toolResultImages(req)) > 0 {
				return llm.ErrorFromHTTPStatus("gw", 400, "model does not support multimodal image input", nil, nil)
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered with description") },
	}
	const sentinelDescription = "opaque-vision-sentinel-42"
	visAdapter := &agenttest.ScriptedAdapter{
		Provider:  "vis",
		Responder: func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant(sentinelDescription)} },
	}
	client := visionScriptedClient(r, gwAdapter, visAdapter)
	prof := resolveClientProfile(t, client, "gw/blind-unknown")
	sess := newSessionWithToolResultImage(t, client, prof, SessionConfig{StateDir: dir, VisionModel: "vis/v1"})

	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "what is in the chart?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := len(visAdapter.Requests()); got != 1 {
		t.Fatalf("distinct vision fallback calls = %d, want 1", got)
	}
	if got := len(gwAdapter.Requests()); got != 2 {
		t.Fatalf("gw calls = %d, want 2 (1 rejected with image, 1 retried without image)", got)
	}
	retryReq := gwAdapter.Requests()[1]
	if len(toolResultImages(retryReq)) != 0 {
		t.Fatal("retried request still carried tool-result image bytes")
	}
	foundDescription := false
	for _, msg := range retryReq.Messages {
		for _, part := range msg.Content {
			if part.Kind == llm.ContentText && strings.Contains(part.Text, sentinelDescription) {
				foundDescription = true
			}
		}
	}
	if !foundDescription {
		t.Fatalf("retried request omitted vision fallback description sentinel %q", sentinelDescription)
	}
}

// TestNativeVisionTryOnce_PrimaryRejectWithModelFallbackLatchesAndRetriesPrimary
// verifies that when model_fallbacks is configured and the primary rejects a
// native tool-result image with a typed 400, image recovery latches and retries
// the primary (stripped) before advancing the fallback chain, while preserving
// fallbacks for subsequent non-image failures.
func TestNativeVisionTryOnce_PrimaryRejectWithModelFallbackLatchesAndRetriesPrimary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r := visionScriptedRegistry(t, dir, map[string]registry.Provider{
		"gw": visionChatProvider("gw", "primary-blind", map[string]registry.Model{
			"primary-blind": {},
			"backup":        {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
		}),
	})
	var failPrimaryWith404 atomic.Bool
	gwAdapter := &agenttest.ScriptedAdapter{
		Provider: "gw",
		FaultResponder: func(req llm.Request) error {
			if req.Model == "primary-blind" && failPrimaryWith404.Load() {
				return llm.ErrorFromHTTPStatus("gw", 404, "model temporarily unavailable", nil, nil)
			}
			if req.Model == "primary-blind" && len(toolResultImages(req)) > 0 {
				return llm.ErrorFromHTTPStatus("gw", 400, "model does not support image input", nil, nil)
			}
			return nil
		},
		Responder: func(req llm.Request) llm.Response { return agenttest.FinalResponse(req.Model + " answered") },
	}
	client := visionScriptedClient(r, gwAdapter)
	prof := resolveClientProfile(t, client, "gw/primary-blind")
	noRetry := llm.RetryPolicy{MaxRetries: 0}
	sess := newSessionWithToolResultImage(t, client, prof,
		SessionConfig{
			StateDir:       dir,
			LLMRetryPolicy: &noRetry,
			ModelFallbacks: []string{"backup"},
		})

	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "inspect first image", nil); err != nil {
		t.Fatalf("turn 1 ProcessInput: %v", err)
	}
	if !sess.isNativeImageUnsupported(prof) {
		t.Fatal("primary was not latched as native-image-unsupported after 400 rejection")
	}
	reqs := gwAdapter.Requests()
	var primaryReqs, backupReqs []llm.Request
	for _, req := range reqs {
		if req.Model == "backup" {
			backupReqs = append(backupReqs, req)
		} else {
			primaryReqs = append(primaryReqs, req)
		}
	}
	if got := len(backupReqs); got != 0 {
		t.Fatalf("fallback calls on primary image rejection = %d, want 0 (primary should recover and retry stripped)", got)
	}
	if got := len(primaryReqs); got != 2 {
		t.Fatalf("primary calls = %d, want 2 (1 rejected with image, 1 stripped retry)", got)
	}
	if len(toolResultImages(primaryReqs[1])) != 0 {
		t.Fatal("primary retry still carried tool-result image bytes")
	}

	// Subsequent non-image 404 failure still advances to configured fallback.
	failPrimaryWith404.Store(true)
	if _, err := sess.ProcessInput(ctx, "trigger fallback on 404", nil); err != nil {
		t.Fatalf("turn 2 ProcessInput: %v", err)
	}
	var backupAfter404 int
	for _, req := range gwAdapter.Requests() {
		if req.Model == "backup" {
			backupAfter404++
		}
	}
	if backupAfter404 != 1 {
		t.Fatalf("fallback calls after non-image 404 = %d, want 1", backupAfter404)
	}
}

// TestNativeVisionTryOnce_FallbackImageRejectLatchesFallbackNotPrimary verifies
// that when a fallback entry rejects tool-result images with a typed 400, the
// fallback itself is latched and retried stripped while the primary remains
// unlatched.
func TestNativeVisionTryOnce_FallbackImageRejectLatchesFallbackNotPrimary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r := visionScriptedRegistry(t, dir, map[string]registry.Provider{
		"gw": visionChatProvider("gw", "primary", map[string]registry.Model{
			"primary":  {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
			"blind-fb": {},
		}),
	})
	gwAdapter := &agenttest.ScriptedAdapter{
		Provider: "gw",
		FaultResponder: func(req llm.Request) error {
			if req.Model == "primary" {
				return llm.ErrorFromHTTPStatus("gw", 404, "primary model unavailable", nil, nil)
			}
			if req.Model == "blind-fb" && len(toolResultImages(req)) > 0 {
				return llm.ErrorFromHTTPStatus("gw", 400, "fallback does not support image input", nil, nil)
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("fallback recovered stripped") },
	}
	client := visionScriptedClient(r, gwAdapter)
	prof := resolveClientProfile(t, client, "gw/primary")
	fbProf := resolveClientProfile(t, client, "gw/blind-fb")
	noRetry := llm.RetryPolicy{MaxRetries: 0}
	sess := newSessionWithToolResultImage(t, client, prof,
		SessionConfig{
			StateDir:       dir,
			LLMRetryPolicy: &noRetry,
			ModelFallbacks: []string{"blind-fb"},
		})

	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "fallback handles image rejection", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if sess.isNativeImageUnsupported(prof) {
		t.Fatal("primary was falsely latched when fallback rejected the image")
	}
	if !sess.isNativeImageUnsupported(fbProf) {
		t.Fatal("rejecting fallback was not latched as native-image-unsupported")
	}
	var fbReqs []llm.Request
	for _, req := range gwAdapter.Requests() {
		if req.Model == "blind-fb" {
			fbReqs = append(fbReqs, req)
		}
	}
	if got := len(fbReqs); got != 2 {
		t.Fatalf("fallback calls = %d, want 2 (1 rejected with image, 1 stripped retry)", got)
	}
	if len(toolResultImages(fbReqs[1])) != 0 {
		t.Fatal("retried fallback request still carried tool-result image bytes")
	}
	if len(fbReqs[1].Messages) <= len(fbReqs[0].Messages) {
		t.Fatalf("retried fallback messages = %d, want > %d (unavailable steering notice must accompany stripped retry)", len(fbReqs[1].Messages), len(fbReqs[0].Messages))
	}
	sess.mu.Lock()
	fallbackSteering := false
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindImageDescription {
			fallbackSteering = true
			break
		}
	}
	sess.mu.Unlock()
	if !fallbackSteering {
		t.Fatal("expected image-description unavailable steering turn when fallback rejects native image under automatic vision")
	}
	primaryCalls := 0
	for _, req := range gwAdapter.Requests() {
		if req.Model == "primary" {
			primaryCalls++
		}
	}
	if primaryCalls != 1 {
		t.Fatalf("primary calls = %d, want 1 (recovery must not re-call unavailable primary)", primaryCalls)
	}

	// Turn 2: a second image read while the primary is still unavailable and the
	// fallback is already latched must still notify the fallback that vision is
	// unavailable when stripping the undescribed image, without mutating the
	// stored transcript or making a wasted 400 request.
	secondImg := llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID: "call_img_2", Name: "read_file", Content: "[image: second.png]",
			ImageData: []byte("png-bytes-2"), ImageMediaType: "image/png",
		},
	}}}
	sess.appendTurn(schema.TurnToolResults, secondImg)
	if _, err := sess.ProcessInput(ctx, "second image on latched fallback", nil); err != nil {
		t.Fatalf("Turn 2 ProcessInput: %v", err)
	}
	fbReqs = nil
	for _, req := range gwAdapter.Requests() {
		if req.Model == "blind-fb" {
			fbReqs = append(fbReqs, req)
		}
	}
	if got := len(fbReqs); got != 3 {
		t.Fatalf("fallback calls after turn 2 = %d, want 3 (no repeat 400 on latched fallback)", got)
	}
	if len(toolResultImages(fbReqs[2])) != 0 {
		t.Fatal("latched fallback turn 2 request still carried raw image bytes")
	}
	var gotContent string
	for _, m := range fbReqs[2].Messages {
		for _, p := range m.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.ToolCallID == "call_img_2" {
				gotContent, _ = p.ToolResult.Content.(string)
			}
		}
	}
	if gotContent == "[image: second.png]" {
		t.Fatalf("latched fallback turn 2 silently stripped call_img_2 with no unavailable notice: %q", gotContent)
	}
}

func oversizedTIFFFixture(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	// Little-endian TIFF header + 2-entry IFD declaring a 5000x4000 (20 MP) raster.
	buf.Write([]byte{'I', 'I', 42, 0})
	_ = binary.Write(&buf, binary.LittleEndian, uint32(8))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
	// Tag 256 (ImageWidth) = 5000, Tag 257 (ImageLength) = 4000.
	_ = binary.Write(&buf, binary.LittleEndian, uint16(256))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(4)) // LONG
	_ = binary.Write(&buf, binary.LittleEndian, uint32(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(5000))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(257))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(4)) // LONG
	_ = binary.Write(&buf, binary.LittleEndian, uint32(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(4000))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0)) // next IFD
	data := buf.Bytes()
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format != "tiff" || cfg.Width != 5000 || cfg.Height != 4000 {
		t.Fatalf("oversizedTIFFFixture invalid: cfg=%+v format=%q err=%v", cfg, format, err)
	}
	return data
}

// TestNativeVisionTryOnce_UnencodableLegacyToolResultImageOmitted verifies that
// resuming a session with an unencodable (>16 MP) legacy TIFF tool result on an
// undeclared-modality Responses, Anthropic, or Google model omits the raster
// payload cleanly instead of failing request assembly, while preserving the
// transcript bytes on disk.
func TestNativeVisionTryOnce_UnencodableLegacyToolResultImageOmitted(t *testing.T) {
	t.Parallel()
	bigTIFF := oversizedTIFFFixture(t)
	cases := []struct {
		name     string
		provider registry.Provider
		respBody func(t *testing.T) string
	}{
		{
			name: "responses",
			provider: registry.Provider{
				Surface: registry.SurfaceGeneric, Protocol: registry.ProtocolOpenAIResponses,
				APIKey: "test", DefaultModel: "mystery-resp", InheritModels: new(false),
				Transport: registry.Transport{
					Auth:           registry.AuthBearer,
					Endpoint:       "/responses",
					StreamEndpoint: "/responses",
				},
				Models: map[string]registry.Model{"mystery-resp": {}},
			},
			respBody: func(t *testing.T) string {
				completed := mustJSON(t, map[string]any{
					"type": "response.completed",
					"response": map[string]any{
						"id": "resp_1", "status": "completed",
						"output": []any{map[string]any{
							"type": "message", "role": "assistant",
							"content": []any{map[string]any{"type": "output_text", "text": "ok"}},
						}},
					},
				})
				return "event: response.completed\ndata: " + completed + "\n\n"
			},
		},
		{
			name: "anthropic",
			provider: registry.Provider{
				Surface: registry.SurfaceGeneric, Protocol: registry.ProtocolAnthropic,
				APIKey: "test", DefaultModel: "mystery-anth", InheritModels: new(false),
				Transport: registry.Transport{
					Auth:           registry.AuthHeader,
					AuthHeader:     "x-api-key",
					Endpoint:       "/messages",
					StreamEndpoint: "/messages",
				},
				Models: map[string]registry.Model{"mystery-anth": {}},
			},
			respBody: func(t *testing.T) string {
				return strings.Join([]string{
					`event: message_start`,
					`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"mystery-anth","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
					``,
					`event: content_block_start`,
					`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
					``,
					`event: content_block_delta`,
					`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
					``,
					`event: content_block_stop`,
					`data: {"type":"content_block_stop","index":0}`,
					``,
					`event: message_delta`,
					`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
					``,
					`event: message_stop`,
					`data: {"type":"message_stop"}`,
					``,
					``,
				}, "\n")
			},
		},
		{
			name: "google",
			provider: registry.Provider{
				Surface: registry.SurfaceGeneric, Protocol: registry.ProtocolGoogle,
				APIKey: "test", DefaultModel: "gemini-3-mystery", InheritModels: new(false),
				Transport: registry.Transport{
					Auth:           registry.AuthHeader,
					AuthHeader:     "x-goog-api-key",
					Endpoint:       "/interactions",
					StreamEndpoint: "/interactions",
				},
				Models: map[string]registry.Model{"gemini-3-mystery": {}},
			},
			respBody: func(t *testing.T) string {
				done := mustJSON(t, map[string]any{
					"event_type": "interaction.completed",
					"interaction": map[string]any{
						"id": "int_1", "status": "completed",
						"steps": []any{map[string]any{
							"type":    "model_output",
							"content": []any{map[string]any{"type": "text", "text": "ok"}},
						}},
					},
				})
				return "event: interaction.completed\ndata: " + done + "\n\ndata: [DONE]\n\n"
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var gotRequest atomic.Bool
			var wireBody atomic.Value
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotRequest.Store(true)
				b, _ := io.ReadAll(r.Body)
				wireBody.Store(string(b))
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(tc.respBody(t)))
			}))
			t.Cleanup(srv.Close)

			prov := tc.provider
			prov.Transport.BaseURL = srv.URL
			stateDir := t.TempDir()
			client := registryClientAt(t, stateDir, map[string]registry.Provider{"gw": prov}, []string{"gw"})
			prof := resolveClientProfile(t, client, "gw/"+prov.DefaultModel)
			noRetry := llm.RetryPolicy{MaxRetries: 0}
			sess := newSession(t,
				withClient(client),
				withProfile(prof),
				withConfig(SessionConfig{StateDir: stateDir, LLMRetryPolicy: &noRetry}),
			)
			sess.appendTurn(schema.TurnAssistant, llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID: "call_tiff", Name: "read_file", Type: "function", Arguments: json.RawMessage(`{}`),
				}}},
			})
			sess.appendTurn(schema.TurnToolResults, llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
					ToolCallID: "call_tiff", Name: "read_file", Content: "[image: scan.tiff]",
					ImageData: bigTIFF, ImageMediaType: "image/tiff",
				}}},
			})

			if _, err := sess.ProcessInput(t.Context(), "continue", nil); err != nil {
				t.Fatalf("ProcessInput failed on legacy 20MP TIFF tool result: %v", err)
			}
			if !gotRequest.Load() {
				t.Fatal("expected request to reach provider after omitting unencodable legacy TIFF")
			}
			body, _ := wireBody.Load().(string)
			if !strings.Contains(body, "scan.tiff") || strings.Contains(body, "image/tiff") {
				t.Fatalf("wire body must keep tool result text and omit unencodable image/tiff, got %q", body)
			}
			// Verify original transcript bytes stay intact.
			sess.mu.Lock()
			var preserved []byte
			for _, turn := range sess.history {
				if turn.Kind == schema.TurnToolResults {
					for _, p := range turn.Message.Content {
						if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.ToolCallID == "call_tiff" {
							preserved = p.ToolResult.ImageData
						}
					}
				}
			}
			sess.mu.Unlock()
			if !bytes.Equal(preserved, bigTIFF) {
				t.Fatalf("transcript ImageData len = %d, want preserved %d bytes", len(preserved), len(bigTIFF))
			}
		})
	}
}
