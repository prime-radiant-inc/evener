package agent

// These journeys pin #8569: a vision session that accumulates more tool-result
// images than its provider accepts per request must evict the oldest image
// bytes within the same tool round, keep every result's text and the transcript
// bytes, and keep delivering later images natively.

import (
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// imageCapToolResults returns a tool-results turn carrying one PNG tool result
// per call ID in [first, last]. Every result keeps distinct text so the request
// can prove which images survived without relying on the (identical) bytes.
func imageCapToolResults(t *testing.T, first, last int) llm.Message {
	t.Helper()
	png := validPNGFixture(t)
	m := llm.Message{Role: llm.RoleTool}
	for i := first; i <= last; i++ {
		m.Content = append(m.Content, llm.ContentPart{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID:     fmt.Sprintf("call_img_%d", i),
				Name:           "read_file",
				Content:        fmt.Sprintf("[image: %d.png]", i),
				ImageData:      png,
				ImageMediaType: "image/png",
			},
		})
	}
	return m
}

func imageCapIDs(first, last int) string {
	ids := make([]string, 0, last-first+1)
	for i := first; i <= last; i++ {
		ids = append(ids, fmt.Sprintf("call_img_%d", i))
	}
	return strings.Join(ids, ",")
}

// imageCapRequest counts the images a request carries and lists its tool-result
// image call IDs in request order (oldest first).
func imageCapRequest(req llm.Request) (total, user int, toolIDs []string) {
	for _, m := range req.Messages {
		for _, p := range m.Content {
			switch p.Kind {
			case llm.ContentImage:
				if p.Image != nil {
					total++
					user++
				}
			case llm.ContentToolResult:
				if p.ToolResult != nil && len(p.ToolResult.ImageData) > 0 && llm.IsImageMediaType(p.ToolResult.ImageMediaType) {
					total++
					toolIDs = append(toolIDs, p.ToolResult.ToolCallID)
				}
			}
		}
	}
	return total, user, toolIDs
}

func imageCapToolResult(req llm.Request, callID string) *llm.ToolResultData {
	for _, m := range req.Messages {
		for _, p := range m.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.ToolCallID == callID {
				return p.ToolResult
			}
		}
	}
	return nil
}

// imageCapHistoryToolImages counts the tool-result image bytes still in the
// transcript, which eviction must never remove.
func imageCapHistoryToolImages(sess *Session) int {
	count := 0
	for _, turn := range sess.history {
		for _, p := range turn.Message.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil && len(p.ToolResult.ImageData) > 0 &&
				llm.IsImageMediaType(p.ToolResult.ImageMediaType) {
				count++
			}
		}
	}
	return count
}

// imageCapFault rejects any request carrying more than max images the way the
// live gateway did.
func imageCapFault(limit int, message func(got int) string) func(llm.Request) error {
	return func(req llm.Request) error {
		if total, _, _ := imageCapRequest(req); total > limit {
			return llm.ErrorFromHTTPStatus("anthropic", 400, message(total), nil, nil)
		}
		return nil
	}
}

func newImageCapSession(t *testing.T, fault func(llm.Request) error) (*Session, *agenttest.ScriptedAdapter, *provider.Profile) {
	t.Helper()
	adapter := &agenttest.ScriptedAdapter{
		Provider:       "anthropic",
		FaultResponder: fault,
		Responder:      func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") },
	}
	profile := newAnthropicProfile("claude-opus-4-6")
	sess := newSession(t, withProfile(profile), withAdapter(adapter),
		withConfig(SessionConfig{MaxToolRoundsPerInput: 1}))
	return sess, adapter, profile
}

// TestProviderImageCapRecoveryEvictsOldestAcrossTurns is the reproduced defect:
// 18 accumulated read_file images make the provider reject the request, and the
// oldest two must leave the retry while the newest 16 and every text result
// stay. A later turn adding a 19th image evicts the next oldest.
func TestProviderImageCapRecoveryEvictsOldestAcrossTurns(t *testing.T) {
	t.Parallel()
	sess, adapter, profile := newImageCapSession(t, imageCapFault(16, func(got int) string {
		return fmt.Sprintf("too many images: max 16 images per request, got %d", got)
	}))
	sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 1, 18))

	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "first", nil); err != nil {
		t.Fatalf("first ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("first turn requests = %d, want the rejection and its same-round retry", len(reqs))
	}
	if total, _, _ := imageCapRequest(reqs[0]); total != 18 {
		t.Fatalf("first request images = %d, want 18", total)
	}
	total, _, ids := imageCapRequest(reqs[1])
	if total != 16 {
		t.Fatalf("retry images = %d, want 16", total)
	}
	if got := strings.Join(ids, ","); got != imageCapIDs(3, 18) {
		t.Fatalf("retry tool images = %s, want the newest 16 (%s)", got, imageCapIDs(3, 18))
	}
	for _, evicted := range []string{"call_img_1", "call_img_2"} {
		tr := imageCapToolResult(reqs[1], evicted)
		if tr == nil {
			t.Fatalf("retry dropped the evicted result %s instead of keeping its text", evicted)
		}
		if len(tr.ImageData) != 0 {
			t.Fatalf("retry still carried evicted image %s", evicted)
		}
	}
	for _, kept := range []string{"call_img_3", "call_img_18"} {
		tr := imageCapToolResult(reqs[1], kept)
		if tr == nil || len(tr.ImageData) == 0 {
			t.Fatalf("retry lost kept image %s", kept)
		}
	}
	if tr := imageCapToolResult(reqs[1], "call_img_1"); tr != nil {
		if text, _ := tr.Content.(string); text != "[image: 1.png]" {
			t.Fatalf("evicted result text = %q, want it intact", text)
		}
	}
	if sess.isNativeImageUnsupported(profile) {
		t.Fatal("image-count rejection latched nativeImageUnsupported; the model does support vision")
	}
	if got := imageCapHistoryToolImages(sess); got != 18 {
		t.Fatalf("transcript tool images = %d, want 18 (eviction must keep the bytes)", got)
	}

	// A later turn adding the 19th image evicts the next oldest.
	sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 19, 19))
	if _, err := sess.ProcessInput(ctx, "second", nil); err != nil {
		t.Fatalf("second ProcessInput: %v", err)
	}
	reqs = adapter.Requests()
	if len(reqs) != 4 {
		t.Fatalf("requests after second turn = %d, want 4", len(reqs))
	}
	if _, _, ids := imageCapRequest(reqs[2]); strings.Join(ids, ",") != imageCapIDs(3, 19) {
		t.Fatalf("second turn first request images = %v, want calls 3..19", ids)
	}
	total, _, ids = imageCapRequest(reqs[3])
	if total != 16 || strings.Join(ids, ",") != imageCapIDs(4, 19) {
		t.Fatalf("second turn retry = %d images %v, want 16 newest (calls 4..19)", total, ids)
	}
	if tr := imageCapToolResult(reqs[3], "call_img_3"); tr == nil || len(tr.ImageData) != 0 {
		t.Fatal("the 19th image did not evict the next oldest (call_img_3)")
	}
	if got := imageCapHistoryToolImages(sess); got != 19 {
		t.Fatalf("transcript tool images = %d, want 19", got)
	}
}

// TestProviderImageCapCountsUserImages pins that user image parts consume the
// same per-request budget, so 2 user images plus 15 tool images over a 16-image
// cap evicts exactly one tool-result image.
func TestProviderImageCapCountsUserImages(t *testing.T) {
	t.Parallel()
	sess, adapter, _ := newImageCapSession(t, imageCapFault(16, func(got int) string {
		return fmt.Sprintf("too many images: max 16 images per request, got %d", got)
	}))
	png := validPNGFixture(t)
	sess.appendTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "two pictures"},
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: png, MediaType: "image/png"}},
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: png, MediaType: "image/png"}},
	}})
	sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 1, 15))

	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "go", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want the rejection and its same-round retry", len(reqs))
	}
	if total, user, tool := imageCapRequest(reqs[0]); total != 17 || user != 2 || len(tool) != 15 {
		t.Fatalf("first request = %d images (%d user, %d tool), want 17 (2 user, 15 tool)", total, user, len(tool))
	}
	total, user, ids := imageCapRequest(reqs[1])
	if total != 16 || user != 2 || strings.Join(ids, ",") != imageCapIDs(2, 15) {
		t.Fatalf("retry = %d images (%d user) %v, want 16 total, 2 user, tool calls 2..15", total, user, ids)
	}
	if got := imageCapHistoryToolImages(sess); got != 15 {
		t.Fatalf("transcript tool images = %d, want 15", got)
	}
}

// TestProviderImageCapRecoveryWithoutNumberDropsOldestHalf pins that a
// rejection stating no cap still converges, by dropping half of the
// tool-result images.
func TestProviderImageCapRecoveryWithoutNumberDropsOldestHalf(t *testing.T) {
	t.Parallel()
	sess, adapter, profile := newImageCapSession(t, imageCapFault(16, func(int) string {
		return "too many images"
	}))
	sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 1, 18))

	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "go", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want the rejection and its same-round retry", len(reqs))
	}
	total, _, ids := imageCapRequest(reqs[1])
	if total != 9 || strings.Join(ids, ",") != imageCapIDs(10, 18) {
		t.Fatalf("retry = %d images %v, want the newest 9 (calls 10..18)", total, ids)
	}
	if sess.isNativeImageUnsupported(profile) {
		t.Fatal("unnumbered image-count rejection latched nativeImageUnsupported")
	}
}

// TestProviderImageCapRecoveryWithoutToolImagesFailsWithoutRetry pins that
// user-only images cannot be evicted, so the session fails instead of looping.
func TestProviderImageCapRecoveryWithoutToolImagesFailsWithoutRetry(t *testing.T) {
	t.Parallel()
	sess, adapter, profile := newImageCapSession(t, imageCapFault(16, func(got int) string {
		return fmt.Sprintf("too many images: max 16 images per request, got %d", got)
	}))
	png := validPNGFixture(t)
	m := llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "album"}}}
	for range 18 {
		m.Content = append(m.Content, llm.ContentPart{Kind: llm.ContentImage, Image: &llm.ImageData{Data: png, MediaType: "image/png"}})
	}
	sess.appendTurn(schema.TurnUserInput, m)

	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "go", nil); err == nil {
		t.Fatal("user-only images over the cap unexpectedly succeeded; there is nothing to evict")
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("requests = %d, want 1 (no eviction retry without tool-result images)", got)
	}
	if sess.isNativeImageUnsupported(profile) {
		t.Fatal("user-only image-count rejection latched nativeImageUnsupported")
	}
}

// TestProviderImageCapRecoveryIgnoresUnrelatedRejections pins that a permanent
// invalid-request error and an auth failure do not trigger image eviction.
func TestProviderImageCapRecoveryIgnoresUnrelatedRejections(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		status  int
		message string
	}{
		{name: "invalid parameter", status: 400, message: "invalid parameter: temperature"},
		{name: "authentication", status: 401, message: "invalid api key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess, adapter, _ := newImageCapSession(t, func(llm.Request) error {
				return llm.ErrorFromHTTPStatus("anthropic", tc.status, tc.message, nil, nil)
			})
			sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 1, 18))

			ctx := t.Context()
			if _, err := sess.ProcessInput(ctx, "go", nil); err == nil {
				t.Fatalf("%v unexpectedly succeeded", tc.message)
			}
			if got := len(adapter.Requests()); got != 1 {
				t.Fatalf("requests = %d, want 1 (unrelated rejection must not trigger image eviction)", got)
			}
		})
	}
}

// TestImageCountLimitDetection pins the rejection classifier: it recognizes the
// cap phrasings providers use, parses a stated cap, and never reads a
// capability rejection into a count limit.
func TestImageCountLimitDetection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		message string
		wantMax int
		want    bool
	}{
		{name: "unnumbered", message: "too many images", want: true},
		{name: "observed gateway", message: "lunaroute error (status=400): chat.completions(stream) failed: too many images: max 16 images per request, got 18", wantMax: 16, want: true},
		{name: "at most", message: "at most 8 images per request", wantMax: 8, want: true},
		{name: "more than", message: "model does not support more than 1 image per request", wantMax: 1, want: true},
		{name: "maximum of", message: "maximum of 4 images", wantMax: 4, want: true},
		{name: "limit of", message: "limit of 10 images", wantMax: 10, want: true},
		{name: "maximum number of", message: "request exceeds the maximum number of images", want: true},
		{name: "after noun", message: "maximum number of images: 16", wantMax: 16, want: true},
		{name: "max_images snake", message: "max_images=16 exceeded", wantMax: 16, want: true},
		{name: "too_many_images code", message: "code too_many_images", want: true},
		{name: "invalid image number", message: "invalid image: 400"},
		{name: "decode image bytes", message: "failed to decode image: 12345 bytes"},
		{name: "invalid parameter", message: "invalid parameter: temperature"},
		{name: "image normalization", message: "image normalization failed"},
		{name: "minimum", message: "request requires more than 1 image"},
		{name: "image too large", message: "image exceeds maximum dimensions"},
		{name: "context length", message: "maximum context length exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := llm.ErrorFromHTTPStatus("anthropic", 400, tc.message, nil, nil)
			maxImages, ok := imageCountLimit(err)
			if ok != tc.want || maxImages != tc.wantMax {
				t.Fatalf("imageCountLimit(%q) = (%d, %v), want (%d, %v)", tc.message, maxImages, ok, tc.wantMax, tc.want)
			}
			if isUnsupportedImageRejection(err) {
				t.Fatalf("isUnsupportedImageRejection(%q) = true; a cap or unrelated error is not a vision-capability rejection", tc.message)
			}
		})
	}
}

// TestRecoverToolResultImageCapDoesNotRetry pins that retryable classes, auth
// failures, unrelated invalid requests, and requests with no evictable
// tool-result image never trigger the eviction retry.
func TestRecoverToolResultImageCapDoesNotRetry(t *testing.T) {
	t.Parallel()
	req := llm.Request{Messages: []llm.Message{imageCapToolResults(t, 1, 1)}}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "rate limit", err: llm.ErrorFromHTTPStatus("gw", 429, "too many images: max 16 images per request", nil, nil)},
		{name: "server", err: llm.ErrorFromHTTPStatus("gw", 500, "too many images: max 16 images per request", nil, nil)},
		{name: "auth", err: llm.ErrorFromHTTPStatus("gw", 401, "too many images: max 16 images per request", nil, nil)},
		{name: "unrelated 400", err: llm.ErrorFromHTTPStatus("gw", 400, "invalid parameter: temperature", nil, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if (&Session{}).recoverToolResultImageCap(tc.err, req) {
				t.Fatalf("recoverToolResultImageCap(%v) retried; want false", tc.err)
			}
		})
	}

	userOnly := llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: []byte("png-bytes"), MediaType: "image/png"}},
	}}}}
	capErr := llm.ErrorFromHTTPStatus("gw", 400, "too many images: max 16 images per request", nil, nil)
	if (&Session{}).recoverToolResultImageCap(capErr, userOnly) {
		t.Fatal("recoverToolResultImageCap retried user-only images; there is nothing evictable")
	}
}

// TestProviderImageCapRecoveryPreservesPendingToolPreview pins that an
// image-cap retry keeps any one-turn uncached tool preview (e.g. a grep result
// from the same tool batch) instead of discarding it down to its compact digest.
func TestProviderImageCapRecoveryPreservesPendingToolPreview(t *testing.T) {
	t.Parallel()
	const previewSentinel = "FULL_GREP_PREVIEW_MATCH_LINE_8685"
	sess, adapter, _ := newImageCapSession(t, imageCapFault(16, func(got int) string {
		return fmt.Sprintf("too many images: max 16 images per request, got %d", got)
	}))
	batch := imageCapToolResults(t, 1, 18)
	batch.Content = append(batch.Content, llm.ContentPart{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID: "call_grep_1",
			Name:       "grep",
			Content:    "compact grep digest",
		},
	})
	sess.appendTurn(schema.TurnToolResults, batch)
	sess.mu.Lock()
	sess.pendingToolPreviews = map[string]string{"call_grep_1": previewSentinel}
	sess.mu.Unlock()

	if _, err := sess.ProcessInput(t.Context(), "go", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2 (rejection + same-round retry)", len(reqs))
	}
	if total, _, _ := imageCapRequest(reqs[1]); total != 16 {
		t.Fatalf("retry images = %d, want 16", total)
	}
	tr := imageCapToolResult(reqs[1], "call_grep_1")
	if tr == nil {
		t.Fatal("retry missing call_grep_1 result")
	}
	if text, _ := tr.Content.(string); text != previewSentinel {
		t.Fatalf("retry lost pending tool preview: got %q, want %q", text, previewSentinel)
	}
}

// TestProviderImageCapRecoveryWithModelFallbackRetriesPrimaryFirst pins that
// when model_fallbacks is configured and the primary rejects a request for
// carrying too many images, recovery evicts the oldest images and retries the
// primary instead of walking to the fallback model.
func TestProviderImageCapRecoveryWithModelFallbackRetriesPrimaryFirst(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(dir),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"gw": {
				Surface: registry.SurfaceGeneric, Protocol: registry.ProtocolOpenAIChat,
				APIKey: "k", DefaultModel: "primary", InheritModels: new(false),
				Transport: registry.Transport{BaseURL: "http://gw.test.invalid/v1"},
				Models: map[string]registry.Model{
					"primary": {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
					"backup":  {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
				},
			},
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	gwAdapter := &agenttest.ScriptedAdapter{
		Provider: "gw",
		FaultResponder: func(req llm.Request) error {
			if total, _, _ := imageCapRequest(req); req.Model == "primary" && total > 16 {
				return llm.ErrorFromHTTPStatus("gw", 400, fmt.Sprintf("too many images: max 16 images per request, got %d", total), nil, nil)
			}
			return nil
		},
		Responder: func(req llm.Request) llm.Response { return agenttest.FinalResponse(req.Model + " answered") },
	}
	client := llm.NewClient(llm.WithRegistry(r))
	client.Register(gwAdapter)
	prof, err := provider.Resolve(r, "gw/primary")
	if err != nil {
		t.Fatal(err)
	}
	noRetry := llm.RetryPolicy{MaxRetries: 0}
	sess := newSession(t, withClient(client), withProfile(prof),
		withConfig(SessionConfig{
			StateDir:              dir,
			MaxToolRoundsPerInput: 1,
			LLMRetryPolicy:        &noRetry,
			ModelFallbacks:        []string{"backup"},
		}))
	sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 1, 18))

	if _, err := sess.ProcessInput(t.Context(), "inspect frames", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := gwAdapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2 (primary rejection + reduced primary retry)", len(reqs))
	}
	for i, req := range reqs {
		if req.Model != "primary" {
			t.Fatalf("request %d routed to %q, want primary (backup must receive 0 requests)", i, req.Model)
		}
	}
	if total, _, ids := imageCapRequest(reqs[1]); total != 16 || strings.Join(ids, ",") != imageCapIDs(3, 18) {
		t.Fatalf("primary retry = %d images %v, want 16 newest (calls 3..18)", total, ids)
	}
}

// TestProviderImageCapRecoveryFromVisionFallbackAfterTextPrimaryFailure pins
// that when an unavailable text-only primary falls back to a vision fallback
// whose image-cap 400 rejects 18 tool-result images, callModelWithFallback
// returns the rejected fallback request so same-round recovery evicts the two
// oldest images and the retry succeeds on the vision fallback.
func TestProviderImageCapRecoveryFromVisionFallbackAfterTextPrimaryFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(dir),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"gw": {
				Surface: registry.SurfaceGeneric, Protocol: registry.ProtocolOpenAIChat,
				APIKey: "k", DefaultModel: "text-primary", InheritModels: new(false),
				Transport: registry.Transport{BaseURL: "http://gw.test.invalid/v1"},
				Models: map[string]registry.Model{
					"text-primary":    {Caps: registry.Caps{InputModalities: []string{"text"}}},
					"vision-fallback": {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
				},
			},
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	gwAdapter := &agenttest.ScriptedAdapter{
		Provider: "gw",
		FaultResponder: func(req llm.Request) error {
			if req.Model == "text-primary" {
				return llm.ErrorFromHTTPStatus("gw", 404, "model temporarily unavailable", nil, nil)
			}
			if total, _, _ := imageCapRequest(req); req.Model == "vision-fallback" && total > 16 {
				return llm.ErrorFromHTTPStatus("gw", 400, fmt.Sprintf("too many images: max 16 images per request, got %d", total), nil, nil)
			}
			return nil
		},
		Responder: func(req llm.Request) llm.Response { return agenttest.FinalResponse(req.Model + " answered") },
	}
	client := llm.NewClient(llm.WithRegistry(r))
	client.Register(gwAdapter)
	prof, err := provider.Resolve(r, "gw/text-primary")
	if err != nil {
		t.Fatal(err)
	}
	noRetry := llm.RetryPolicy{MaxRetries: 0}
	sess := newSession(t, withClient(client), withProfile(prof),
		withConfig(SessionConfig{
			StateDir:              dir,
			MaxToolRoundsPerInput: 1,
			LLMRetryPolicy:        &noRetry,
			ModelFallbacks:        []string{"vision-fallback"},
		}))
	sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 1, 18))

	if _, err := sess.ProcessInput(t.Context(), "inspect frames", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	var fbReqs []llm.Request
	for _, req := range gwAdapter.Requests() {
		if req.Model == "vision-fallback" {
			fbReqs = append(fbReqs, req)
		}
	}
	if len(fbReqs) != 2 {
		t.Fatalf("vision-fallback requests = %d, want 2 (18-image rejection + 16-image retry)", len(fbReqs))
	}
	if total, _, _ := imageCapRequest(fbReqs[0]); total != 18 {
		t.Fatalf("first fallback request images = %d, want 18", total)
	}
	if total, _, ids := imageCapRequest(fbReqs[1]); total != 16 || strings.Join(ids, ",") != imageCapIDs(3, 18) {
		t.Fatalf("retry fallback request = %d images %v, want 16 newest (calls 3..18)", total, ids)
	}
}
