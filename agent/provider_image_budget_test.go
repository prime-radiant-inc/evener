package agent

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func imageBudgetRejection(used, limit int) error {
	body := fmt.Sprintf(`{"error":{"message":"images normalize to %d bytes, over this endpoint's %d-byte request budget"}}`, used, limit)
	return llm.ClassifyHTTPError("messages.create", 413, nil, []byte(body), registry.Resolved{Instance: "anthropic"})
}

func TestImageByteBudgetRecognition(t *testing.T) {
	t.Parallel()
	wrapped := fmt.Errorf("send: %w", imageBudgetRejection(31563895, 31457280))
	if used, limit, ok := imageByteRejection(wrapped); !ok || used != 31563895 || limit != 31457280 {
		t.Fatalf("budget = %d/%d, recognized = %t", used, limit, ok)
	}
	for _, err := range []error{
		imageBudgetRejection(100, 101), imageBudgetRejection(100, 0),
		llm.ErrorFromHTTPStatus("test", 400, wrapped.Error(), nil, nil),
		llm.ErrorFromHTTPStatus("test", 413, "image too large: 10000 bytes", nil, nil),
		llm.ErrorFromHTTPStatus("test", 413, "request exceeds 10000-byte request budget", nil, nil),
	} {
		if _, _, ok := imageByteRejection(err); ok {
			t.Errorf("unexpected image budget for %v", err)
		}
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
	adapter := &agenttest.ScriptedAdapter{
		Provider: primary.ID(),
		FaultResponder: func(req llm.Request) error {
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
		},
		Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") },
	}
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
	png := padBytes(validPNGFixture(t), 4096)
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
	adapter := &agenttest.ScriptedAdapter{
		Provider: profile.ID(),
		FaultResponder: func(req llm.Request) error {
			if n, _, _ := imageCapRequest(req); n > 2 {
				return imageBudgetRejection(n*len(png), 2*len(png))
			}
			return nil
		},
		Responder: func(req llm.Request) llm.Response {
			resp := agenttest.FinalResponse("ok")
			resp.Usage.InputTokens = measured
			if findToolResult(req, "call_img_40") != nil {
				resp.Usage.InputTokens = nearLimit
			}
			return resp
		},
	}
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
	adapter := &agenttest.ScriptedAdapter{
		Provider: primary.ID(),
		FaultResponder: func(req llm.Request) error {
			if req.Model == backup {
				return imageBudgetRejection(used, limit)
			}
			return llm.ErrorFromHTTPStatus(req.Provider, 404, "model unavailable", nil, nil)
		},
	}
	sess := newSession(t, withProfile(primary), withAdapter(adapter), withConfig(SessionConfig{ModelFallbacks: []string{backup}}))
	batch := imageCapToolResults(t, 1, 1)
	batch.Content = append(batch.Content, documentToolResultMessage("pdf").Content...)
	sess.appendTurn(schema.TurnToolResults, batch)
	_, err := sess.ProcessInput(t.Context(), "inspect", nil)
	if got, maxBytes, ok := imageByteRejection(err); !ok || got != used || maxBytes != limit {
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
