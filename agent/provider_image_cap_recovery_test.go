package agent

// These journeys pin #8569: a vision session that accumulates more tool-result
// images than its provider accepts per request must evict the oldest image
// bytes within the same tool round, keep every result's text and the transcript
// bytes, and keep delivering later images natively.

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/model"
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
	png := agenttest.PNG(t)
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

func imageCapLimitFault(limit int) func(llm.Request) error {
	return imageCapFault(limit, func(got int) string {
		return fmt.Sprintf("too many images: max %d images per request, got %d", limit, got)
	})
}

func imageBudgetRejection(used, limit int) error {
	body := fmt.Sprintf(`{"error":{"message":"images normalize to %d bytes, over this endpoint's %d-byte request budget"}}`, used, limit)
	return llm.ClassifyHTTPError("messages.create", 413, nil, []byte(body), registry.Resolved{Instance: "anthropic"})
}

func newAnthropicImageAdapter(profile *provider.Profile, fault func(llm.Request) error, responder func(llm.Request) llm.Response) *agenttest.ScriptedAdapter {
	return &agenttest.ScriptedAdapter{
		Provider:       profile.ID(),
		FaultResponder: fault,
		Responder:      responder,
	}
}

func newImageCapSession(t *testing.T, fault func(llm.Request) error) (*Session, *agenttest.ScriptedAdapter, *provider.Profile) {
	t.Helper()
	profile := newAnthropicProfile("claude-opus-4-6")
	adapter := newAnthropicImageAdapter(profile, fault, func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	sess := newSession(t, withProfile(profile), withAdapter(adapter),
		withConfig(SessionConfig{MaxToolRoundsPerInput: 1}))
	return sess, adapter, profile
}

func newImageCapGatewaySession(t *testing.T, defaultModel, fallback string, models map[string]registry.Model, fault func(llm.Request) error) (*Session, *agenttest.ScriptedAdapter) {
	t.Helper()
	dir := t.TempDir()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(dir),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"gw": {
				Surface: registry.SurfaceGeneric, Protocol: registry.ProtocolOpenAIChat,
				APIKey: "k", DefaultModel: defaultModel, InheritModels: new(false),
				Transport: registry.Transport{BaseURL: "http://gw.test.invalid/v1"},
				Models:    models,
			},
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	gwAdapter := &agenttest.ScriptedAdapter{
		Provider:       "gw",
		FaultResponder: fault,
		Responder:      func(req llm.Request) llm.Response { return agenttest.FinalResponse(req.Model + " answered") },
	}
	client := llm.NewClient(llm.WithRegistry(r))
	client.Register(gwAdapter)
	prof, err := provider.Resolve(r, "gw/"+defaultModel)
	if err != nil {
		t.Fatal(err)
	}
	noRetry := llm.RetryPolicy{MaxRetries: 0}
	sess := newSession(t, withClient(client), withProfile(prof),
		withConfig(SessionConfig{
			StateDir:              dir,
			MaxToolRoundsPerInput: 1,
			LLMRetryPolicy:        &noRetry,
			ModelFallbacks:        []string{fallback},
		}))
	return sess, gwAdapter
}

// TestProviderImageCapRecoveryEvictsOldestAcrossTurns is the reproduced defect:
// 18 accumulated read_file images make the provider reject the request, and the
// oldest two must leave the retry while the newest 16 and every text result
// stay. A later turn adding a 19th image evicts the next oldest.
func TestProviderImageCapRecoveryEvictsOldestAcrossTurns(t *testing.T) {
	t.Parallel()
	sess, adapter, profile := newImageCapSession(t, imageCapLimitFault(16))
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
		tr := findToolResult(reqs[1], evicted)
		if tr == nil {
			t.Fatalf("retry dropped the evicted result %s instead of keeping its text", evicted)
		}
		if len(tr.ImageData) != 0 {
			t.Fatalf("retry still carried evicted image %s", evicted)
		}
	}
	for _, kept := range []string{"call_img_3", "call_img_18"} {
		tr := findToolResult(reqs[1], kept)
		if tr == nil || len(tr.ImageData) == 0 {
			t.Fatalf("retry lost kept image %s", kept)
		}
	}
	if tr := findToolResult(reqs[1], "call_img_1"); tr != nil {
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
	if tr := findToolResult(reqs[3], "call_img_3"); tr == nil || len(tr.ImageData) != 0 {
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
	sess, adapter, _ := newImageCapSession(t, imageCapLimitFault(16))
	png := agenttest.PNG(t)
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
	sess, adapter, profile := newImageCapSession(t, imageCapLimitFault(16))
	png := agenttest.PNG(t)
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

// A generic request-size error, invalid parameter or auth failure does not
// justify evicting tool-result images.
func TestProviderImageCapRecoveryIgnoresUnrelatedRejections(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		status  int
		message string
	}{
		{name: "invalid parameter", status: 400, message: "invalid parameter: temperature"},
		{name: "authentication", status: 401, message: "invalid api key"},
		{name: "generic payload rejection", status: 413, message: "payload too large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess, adapter, _ := newImageCapSession(t, func(llm.Request) error {
				return llm.ErrorFromHTTPStatus("anthropic", tc.status, tc.message, nil, nil)
			})
			if tc.status == 413 {
				// Isolate image retries from ordinary context compaction.
				sess.strategy = nil
				sess.contextMgr = nil
			}
			sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 1, 18))

			ctx := t.Context()
			if _, err := sess.ProcessInput(ctx, "go", nil); err == nil {
				t.Fatalf("%v unexpectedly succeeded", tc.message)
			}
			reqs := adapter.Requests()
			if len(reqs) != 1 {
				t.Fatalf("requests = %d, want 1 (unrelated rejection must not trigger image eviction)", len(reqs))
			}
			if _, _, ids := imageCapRequest(reqs[0]); len(ids) != 18 {
				t.Fatalf("rejected tool images = %d, want 18", len(ids))
			}
		})
	}
}

// TestProviderImageCapRecoveryPreservesPendingToolPreview pins that an
// image-cap retry keeps any one-turn uncached tool preview (e.g. a grep result
// from the same tool batch) instead of discarding it down to its compact digest.
func TestProviderImageCapRecoveryPreservesPendingToolPreview(t *testing.T) {
	t.Parallel()
	const previewSentinel = "FULL_GREP_PREVIEW_MATCH_LINE_8685"
	sess, adapter, _ := newImageCapSession(t, imageCapLimitFault(16))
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
	tr := findToolResult(reqs[1], "call_grep_1")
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
	fault := func(req llm.Request) error {
		if total, _, _ := imageCapRequest(req); req.Model == "primary" && total > 16 {
			return llm.ErrorFromHTTPStatus("gw", 400, fmt.Sprintf("too many images: max 16 images per request, got %d", total), nil, nil)
		}
		return nil
	}
	sess, gwAdapter := newImageCapGatewaySession(t, "primary", "backup", map[string]registry.Model{
		"primary": {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
		"backup":  {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
	}, fault)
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
	fault := func(req llm.Request) error {
		if req.Model == "text-primary" {
			return llm.ErrorFromHTTPStatus("gw", 404, "model temporarily unavailable", nil, nil)
		}
		if total, _, _ := imageCapRequest(req); req.Model == "vision-fallback" && total > 16 {
			return llm.ErrorFromHTTPStatus("gw", 400, fmt.Sprintf("too many images: max 16 images per request, got %d", total), nil, nil)
		}
		return nil
	}
	sess, gwAdapter := newImageCapGatewaySession(t, "text-primary", "vision-fallback", map[string]registry.Model{
		"text-primary":    {Caps: registry.Caps{InputModalities: []string{"text"}}},
		"vision-fallback": {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
	}, fault)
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

func TestImageByteBudgetAcrossTurns(t *testing.T) {
	t.Parallel()
	const used, limit = 31563895, 31457280
	batch := imageCapToolResults(t, 1, 65)
	png := padBytes(batch.Content[0].ToolResult.ImageData, used/65)
	for _, p := range batch.Content {
		p.ToolResult.ImageData = png
	}
	batch.Content[0].ToolResult.ImageData = padBytes(png, len(png)+used%65)
	original := batch.Content[0].ToolResult.Content.(string)
	var dispatched []int
	sess, adapter, _ := newImageCapSession(t, func(req llm.Request) error {
		var n int
		for _, m := range req.Messages {
			for _, p := range m.Content {
				if p.ToolResult != nil {
					n += len(p.ToolResult.ImageData)
				}
				if p.Image != nil {
					n += len(p.Image.Data)
				}
			}
		}
		dispatched = append(dispatched, n)
		if n > limit {
			return imageBudgetRejection(n, limit)
		}
		return nil
	})
	collect := drainEvents(sess)
	sess.appendTurn(schema.TurnToolResults, batch)
	for _, input := range []string{"first", "follow-up", "new image"} {
		if input == "new image" {
			next := imageCapToolResults(t, 66, 66)
			next.Content[0].ToolResult.ImageData = png
			sess.appendTurn(schema.TurnToolResults, next)
			sess.appendTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
				{Kind: llm.ContentImage, Image: &llm.ImageData{Data: png, MediaType: "image/png"}},
			}})
		}
		if _, err := sess.ProcessInput(t.Context(), input, nil); err != nil {
			t.Fatalf("%s: %v; image bytes dispatched: %v", input, err, dispatched)
		}
	}
	reqs := adapter.Requests()
	if len(reqs) != 4 || dispatched[0] != used {
		t.Fatalf("dispatched bytes = %v, want one rejection at %d, one retry and two fitting follow-ups", dispatched, used)
	}
	for i, want := range []string{imageCapIDs(1, 65), imageCapIDs(2, 65), imageCapIDs(2, 65), imageCapIDs(4, 66)} {
		_, users, ids := imageCapRequest(reqs[i])
		if strings.Join(ids, ",") != want || (i == 3 && users != 1) {
			t.Fatalf("request %d: user images %d, tool images %v, want %s", i, users, ids, want)
		}
	}
	if got := imageCapHistoryToolImages(sess); got != 66 {
		t.Fatalf("history has %d tool images, want 66", got)
	}
	for _, req := range reqs[1:] {
		tr := findToolResult(req, "call_img_1")
		if tr == nil || len(tr.ImageData) != 0 || tr.ImageMediaType != "" {
			t.Fatal("request lost the result or retained its image")
		}
		text, ok := tr.Content.(string)
		if !ok || !strings.HasPrefix(text, original) || len(text) == len(original) {
			t.Fatal("model did not receive the original result text with an omission note")
		}
	}
	sess.Close()
	if warnings := warningEvents(collect()); len(warnings) != 1 || warnings[0].Code != "image_byte_budget" {
		t.Fatalf("want one recovery notice, got %+v", warnings)
	}
}

func TestImageByteBudgetRemembersOnlyThisTarget(t *testing.T) {
	t.Parallel()
	primary := newAnthropicProfile("claude-opus-4-6")
	const backup = "claude-opus-4-5"
	unavailable := false
	fault := func(req llm.Request) error {
		if req.Model == backup {
			return nil
		}
		if unavailable {
			return llm.ErrorFromHTTPStatus(req.Provider, 404, "model unavailable", nil, nil)
		}
		// All 65 local images fit. The provider's normalized total doesn't.
		if n, _, _ := imageCapRequest(req); n > 64 {
			return imageBudgetRejection(10001, 10000)
		}
		return nil
	}
	adapter := newAnthropicImageAdapter(primary, fault, func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	sess := newSession(t, withProfile(primary), withAdapter(adapter), withConfig(SessionConfig{
		MaxToolRoundsPerInput: 1, ModelFallbacks: []string{backup},
	}))
	sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 1, 65))
	for i := range 3 {
		unavailable = i == 2
		if _, err := sess.ProcessInput(t.Context(), "continue", nil); err != nil {
			t.Fatal(err)
		}
	}
	reqs := adapter.Requests()
	if len(reqs) != 5 || reqs[4].Model != backup {
		t.Fatalf("got %d calls, want one recovery, a follow-up and one fallback", len(reqs))
	}
	for i, want := range []int{65, 64, 64, 64, 65} {
		if n, _, _ := imageCapRequest(reqs[i]); n != want {
			t.Fatalf("%s request %d sent %d images, want %d", reqs[i].Model, i, n, want)
		}
	}
}

func TestImageByteBudgetGrowingBatch(t *testing.T) {
	t.Parallel()
	// The endpoint expands the user image and compresses the tool PNGs.
	// Each newly appended image fits locally but displaces one older image.
	var counts []int
	sess, adapter, _ := newImageCapSession(t, func(req llm.Request) error {
		_, users, ids := imageCapRequest(req)
		counts = append(counts, len(ids))
		if used := users*500000 + len(ids)*100; used > 506400 {
			return imageBudgetRejection(used, 506400)
		}
		return nil
	})
	png := padBytes(agenttest.PNG(t), 4096)
	sess.appendTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: png, MediaType: "image/png"}},
	}})
	first := 1
	for last := 65; last <= 68; last++ {
		batch := imageCapToolResults(t, first, last)
		for _, p := range batch.Content {
			p.ToolResult.ImageData = png
		}
		sess.appendTurn(schema.TurnToolResults, batch)
		if _, err := sess.ProcessInput(t.Context(), "inspect", nil); err != nil {
			t.Fatalf("batch through %d: %v; tool images sent %v", last, err, counts)
		}
		reqs := adapter.Requests()
		_, users, ids := imageCapRequest(reqs[len(reqs)-1])
		if users != 1 || strings.Join(ids, ",") != imageCapIDs(last-63, last) {
			t.Fatalf("batch through %d: user images %d, tools %v", last, users, ids)
		}
		first = last + 1
	}
	for _, count := range counts {
		if count > 65 {
			t.Fatalf("previously omitted images returned: %v", counts)
		}
	}
}

func TestImageByteBudgetBeforeTokenAdmission(t *testing.T) {
	t.Parallel()
	const measured, nearLimit = 18000, 30000
	png := task4LargePNG()
	profile := newAnthropicProfile("claude-opus-4-6")
	row := profile.Resolved()
	row.Caps.MaxInputTokens = new(32000)
	fault := func(req llm.Request) error {
		if n, _, _ := imageCapRequest(req); n > 2 {
			return imageBudgetRejection(n*len(png), 2*len(png))
		}
		return nil
	}
	responder := func(req llm.Request) llm.Response {
		resp := agenttest.FinalResponse("ok")
		resp.Usage.InputTokens = measured
		if findToolResult(req, "call_img_40") != nil {
			resp.Usage.InputTokens = nearLimit
		}
		return resp
	}
	adapter := newAnthropicImageAdapter(profile, fault, responder)
	sess := newSession(t, withProfile(profile.WithResolved(row)), withAdapter(adapter), withConfig(SessionConfig{MaxToolRoundsPerInput: 1}))
	if _, err := sess.ProcessInput(t.Context(), "start", nil); err != nil {
		t.Fatal(err)
	}
	for _, batch := range []llm.Message{imageCapToolResults(t, 1, 9), imageCapToolResults(t, 10, 40)} {
		for _, part := range batch.Content {
			part.ToolResult.ImageData = png
		}
		sess.appendTurn(schema.TurnToolResults, batch)
		if _, err := sess.ProcessInput(t.Context(), "inspect", nil); err != nil {
			t.Fatalf("batch size %d: %v", len(batch.Content), err)
		}
	}
	reqs := adapter.Requests()
	if len(reqs) != 4 {
		t.Fatalf("sent %d requests, want a measured turn, one rejection, a retry and a fitting request", len(reqs))
	}
	if retry, rejected := reqs[2].FullHistoryInputTokensEstimate, reqs[1].FullHistoryInputTokensEstimate; retry <= measured || retry >= rejected {
		t.Fatalf("retry must charge the measured prefix and smaller tail: prefix=%d, rejected=%d, retry=%d", measured, rejected, retry)
	}
	if _, _, ids := imageCapRequest(reqs[3]); strings.Join(ids, ",") != imageCapIDs(39, 40) {
		t.Fatalf("admitted images %v, want 39 and 40", ids)
	}
	if got := reqs[3].FullHistoryInputTokensEstimate; got <= measured || got > *row.Caps.MaxInputTokens {
		t.Fatalf("full estimate %d must include the measured prefix and fit the input limit", got)
	}
	// A new screenshot replaces one already included in the provider count.
	// There is room for the added text, but not a third screenshot.
	next := imageCapToolResults(t, 41, 41)
	next.Content[0].ToolResult.ImageData = png
	sess.appendTurn(schema.TurnToolResults, next)
	for _, input := range []string{"inspect", "continue"} {
		if _, err := sess.ProcessInput(t.Context(), input, nil); err != nil {
			t.Fatal(err)
		}
	}
	reqs = adapter.Requests()
	if len(reqs) != 6 {
		t.Fatalf("sent %d requests, want one per follow-up", len(reqs))
	}
	for _, req := range reqs[4:] {
		if _, _, ids := imageCapRequest(req); strings.Join(ids, ",") != imageCapIDs(40, 41) || req.FullHistoryInputTokensEstimate <= nearLimit {
			t.Fatalf("images %v, estimate %d: expected 40 and 41 with the measured prefix and added text", ids, req.FullHistoryInputTokensEstimate)
		}
	}
}

func TestImageByteBudgetTerminalFallback(t *testing.T) {
	t.Parallel()
	primary := newAnthropicProfile("claude-opus-4-6")
	const backup = "claude-opus-4-5"
	const used, limit = 31563895, 31457280
	fault := func(req llm.Request) error {
		if req.Model == backup {
			return imageBudgetRejection(used, limit)
		}
		return llm.ErrorFromHTTPStatus(req.Provider, 404, "model unavailable", nil, nil)
	}
	adapter := newAnthropicImageAdapter(primary, fault, nil)
	sess := newSession(t, withProfile(primary), withAdapter(adapter), withConfig(SessionConfig{ModelFallbacks: []string{backup}}))
	batch := imageCapToolResults(t, 1, 1)
	batch.Content = append(batch.Content, documentToolResultMessage("pdf").Content...)
	sess.appendTurn(schema.TurnToolResults, batch)
	_, err := sess.ProcessInput(t.Context(), "inspect", nil)
	if got, maxBytes, ok := model.ImageByteRejection(err); !ok || got != used || maxBytes != limit {
		t.Fatalf("want the fallback's image budget rejection, got %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 2 || reqs[0].Model != primary.Model() || reqs[1].Model != backup {
		t.Fatalf("got %d requests, want one primary and one fallback", len(reqs))
	}
	if n, _, _ := imageCapRequest(reqs[1]); n != 1 || !docRejectionHasDocument(reqs[1]) || !sessionHistoryHasDocument(sess) {
		t.Fatal("fallback must preserve the newest tool image and the unrelated document")
	}
}

func TestImageByteBudgetStopsAfterThreeSmallerRetries(t *testing.T) {
	t.Parallel()
	sess, adapter, _ := newImageCapSession(t, func(llm.Request) error {
		return imageBudgetRejection(10001, 10000)
	})
	sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 1, 8))
	_, err := sess.ProcessInput(t.Context(), "inspect", nil)
	if e, ok := errors.AsType[llm.Error](err); !ok || e.StatusCode() != 413 {
		t.Fatalf("want the provider's terminal rejection, got %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 4 {
		t.Fatalf("got %d requests, want initial plus three smaller attempts", len(reqs))
	}
	for i, req := range reqs {
		if _, _, ids := imageCapRequest(req); strings.Join(ids, ",") != imageCapIDs(i+1, 8) {
			t.Fatalf("request %d sent %v", i, ids)
		}
	}
}
