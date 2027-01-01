package replay

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// imageByteToolResultMessage builds one tool-result message holding an image
// for each call ID, in request order.
func imageByteToolResultMessage(callIDs []string, data []byte) llm.Message {
	m := llm.Message{Role: llm.RoleTool}
	for _, id := range callIDs {
		m.Content = append(m.Content, llm.ContentPart{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: id, Name: "read_file", Content: id,
				ImageData: data, ImageMediaType: "image/png",
			},
		})
	}
	return m
}

// imageByteRequestToolIDs lists the tool-result image call IDs a request still
// carries after omission.
func imageByteRequestToolIDs(messages []llm.Message) []string {
	var ids []string
	for _, m := range messages {
		for _, p := range m.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil && len(p.ToolResult.ImageData) > 0 &&
				llm.IsImageMediaType(p.ToolResult.ImageMediaType) {
				ids = append(ids, p.ToolResult.ToolCallID)
			}
		}
	}
	return ids
}

func TestImageByteRetryProtectsUserAndNewestToolImage(t *testing.T) {
	t.Parallel()
	const protocol = registry.ProtocolAnthropic
	toolData := make([]byte, 400)
	userData := make([]byte, 1000)
	messages := []llm.Message{
		imageAttachmentUserMessage("look", userData),
		imageByteToolResultMessage([]string{"call_1", "call_2", "call_3", "call_4"}, toolData),
	}
	for _, tc := range []struct {
		name     string
		used     int
		limit    int
		wantIDs  []string
		wantOmit int
	}{
		{"drops enough for excess", 2600, 1800, []string{"call_3", "call_4"}, 2},
		{"protects newest tool image", 2600, 1, []string{"call_4"}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			request := llm.Request{Messages: append([]llm.Message(nil), messages...)}
			retry := NewImageByteRetry(protocol, request.Messages, nil)
			omitted, ok := retry.Next(t.Context(), &request, tc.used, tc.limit, true)
			if !ok {
				t.Fatal("image byte rejection did not produce a smaller request")
			}
			if got := imageByteRequestToolIDs(request.Messages); !slices.Equal(got, tc.wantIDs) {
				t.Fatalf("request tool images = %v, want %v", got, tc.wantIDs)
			}
			if got := inlineUserImagePayloads(request.Messages); len(got) != 1 || !bytes.Equal(got[0], userData) {
				t.Fatalf("request user images = %d, want the protected attachment retained", len(got))
			}
			if len(omitted) != tc.wantOmit {
				t.Fatalf("omitted tool images = %d, want %d", len(omitted), tc.wantOmit)
			}
		})
	}

	userOnly := llm.Request{Messages: []llm.Message{imageAttachmentUserMessage("album", userData)}}
	before := &userOnly.Messages[0]
	retry := NewImageByteRetry(protocol, userOnly.Messages, nil)
	if _, ok := retry.Next(t.Context(), &userOnly, 1000, 1, true); ok {
		t.Fatal("user-only images produced a smaller request")
	}
	if &userOnly.Messages[0] != before {
		t.Fatal("refused retry copied the request messages")
	}
}

func TestImageByteRetryCumulativeDropsAndRetryLimit(t *testing.T) {
	t.Parallel()
	const protocol = registry.ProtocolAnthropic
	data := make([]byte, 100)
	request := llm.Request{Messages: []llm.Message{
		imageAttachmentUserMessage("look", make([]byte, 100)),
		imageByteToolResultMessage([]string{"call_1", "call_2", "call_3", "call_4", "call_5", "call_6"}, data),
	}}
	retry := NewImageByteRetry(protocol, request.Messages, nil)
	for want := 1; want <= 3; want++ {
		omitted, ok := retry.Next(t.Context(), &request, 700, 600, true)
		if !ok {
			t.Fatalf("retry %d did not shrink the request", want)
		}
		if len(omitted) != want {
			t.Fatalf("retry %d omitted %d tool images, want %d cumulative", want, len(omitted), want)
		}
		if got := imageByteRequestToolIDs(request.Messages); len(got) != 6-want || !slices.Contains(got, "call_6") {
			t.Fatalf("retry %d kept tool images %v, want the newest retained", want, got)
		}
	}
	if _, ok := retry.Next(t.Context(), &request, 700, 600, true); ok {
		t.Fatal("retry beyond the three-smaller-request limit shrank the request")
	}
	if got, want := imageByteRequestToolIDs(request.Messages), []string{"call_4", "call_5", "call_6"}; !slices.Equal(got, want) {
		t.Fatalf("tool images after the limit = %v, want %v", got, want)
	}
}

func TestImageByteRetryCancellationLeavesRequestUncloned(t *testing.T) {
	t.Parallel()
	const protocol = registry.ProtocolAnthropic
	data := make([]byte, 400)
	toolMessage := imageByteToolResultMessage([]string{"call_1", "call_2", "call_3", "call_4"}, data)
	messages := []llm.Message{imageAttachmentUserMessage("look", make([]byte, 1000)), toolMessage}
	request := llm.Request{Messages: messages}
	contentBefore := request.Messages[1].Content
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	retry := NewImageByteRetry(protocol, request.Messages, nil)
	if _, ok := retry.Next(ctx, &request, 2600, 1, true); ok {
		t.Fatal("canceled retry shrank the request")
	}
	if &request.Messages[0] != &messages[0] || &request.Messages[1].Content[0] != &contentBefore[0] {
		t.Fatal("canceled retry cloned the request messages")
	}
	if got := len(imageByteRequestToolIDs(request.Messages)); got != 4 {
		t.Fatalf("canceled retry left %d tool images, want 4", got)
	}

	if _, ok := retry.Next(t.Context(), &request, 2600, 1800, true); !ok {
		t.Fatal("live retry after cancellation did not shrink the request")
	}
	if got, want := imageByteRequestToolIDs(request.Messages), []string{"call_3", "call_4"}; !slices.Equal(got, want) {
		t.Fatalf("tool images after cancellation = %v, want %v", got, want)
	}
}

func TestImageByteRetryPrimaryMergesOmittedImagesWithoutMutatingPrevious(t *testing.T) {
	t.Parallel()
	const protocol = registry.ProtocolAnthropic
	data := make([]byte, 100)
	messages := []llm.Message{
		imageAttachmentUserMessage("look", make([]byte, 100)),
		imageByteToolResultMessage([]string{"call_1", "call_2", "call_3", "call_4"}, data),
	}
	previousEntry := toolImageOmission{
		original:  &llm.ToolResultData{ToolCallID: "call_1", Content: "previous original"},
		projected: &llm.ToolResultData{ToolCallID: "call_1", Content: "previous projected"},
	}
	previousOnly := toolImageOmission{
		original:  &llm.ToolResultData{ToolCallID: "call_old", Content: "old original"},
		projected: &llm.ToolResultData{ToolCallID: "call_old", Content: "old projected"},
	}
	previous := OmittedToolImages{"call_1": previousEntry, "call_old": previousOnly}

	primaryRequest := llm.Request{Messages: append([]llm.Message(nil), messages...)}
	primaryRetry := NewImageByteRetry(protocol, primaryRequest.Messages, previous)
	omitted, ok := primaryRetry.Next(t.Context(), &primaryRequest, 500, 300, true)
	if !ok {
		t.Fatal("primary image byte rejection did not produce a smaller request")
	}
	if len(omitted) != 3 {
		t.Fatalf("primary omissions = %d, want call_1, call_2 and call_old", len(omitted))
	}
	if omitted["call_1"] != previousEntry {
		t.Fatal("primary merge replaced the previous omission for a repeated call ID")
	}
	if omitted["call_old"] != previousOnly {
		t.Fatal("primary merge dropped a previous omission")
	}
	if _, ok := omitted["call_2"]; !ok {
		t.Fatal("primary merge dropped the newly omitted image")
	}
	if len(previous) != 2 {
		t.Fatalf("previous omissions mutated to %d entries, want 2", len(previous))
	}
	if _, leaked := previous["call_2"]; leaked {
		t.Fatal("primary merge mutated the previous omission map")
	}
	if got, want := imageByteRequestToolIDs(primaryRequest.Messages), []string{"call_3", "call_4"}; !slices.Equal(got, want) {
		t.Fatalf("primary tool images = %v, want %v", got, want)
	}

	fallbackRequest := llm.Request{Messages: append([]llm.Message(nil), messages...)}
	fallbackRetry := NewImageByteRetry(protocol, fallbackRequest.Messages, previous)
	fallbackOmitted, ok := fallbackRetry.Next(t.Context(), &fallbackRequest, 500, 300, false)
	if !ok {
		t.Fatal("fallback image byte rejection did not produce a smaller request")
	}
	if _, ok := fallbackOmitted["call_2"]; ok {
		t.Fatal("non-primary retry merged newly omitted images into the primary map")
	}
	if len(previous) != 2 {
		t.Fatalf("non-primary retry mutated previous omissions to %d entries, want 2", len(previous))
	}
	if got, want := imageByteRequestToolIDs(fallbackRequest.Messages), []string{"call_3", "call_4"}; !slices.Equal(got, want) {
		t.Fatalf("fallback tool images = %v, want %v", got, want)
	}
}

func TestImageByteRetryRemembersSuccessfulCutoff(t *testing.T) {
	t.Parallel()
	const protocol = registry.ProtocolAnthropic
	data := make([]byte, 100)
	messages := []llm.Message{
		imageAttachmentUserMessage("look", make([]byte, 100)),
		imageByteToolResultMessage([]string{"call_1", "call_2", "call_3", "call_4", "call_5"}, data),
	}
	request := llm.Request{Messages: append([]llm.Message(nil), messages...)}
	retry := NewImageByteRetry(protocol, request.Messages, nil)
	if _, ok := retry.Next(t.Context(), &request, 600, 400, true); !ok {
		t.Fatal("image byte rejection did not produce a smaller request")
	}

	var media Media
	target := registry.Resolved{Instance: "anthropic", ModelID: "budget-test"}
	if _, known := media.ImageBudget(target); known {
		t.Fatal("image budget recorded before a successful retry")
	}
	if dropped := retry.RememberImageBudget(&media, target, 400); dropped != 2 {
		t.Fatalf("successful cutoff dropped %d tool images, want 2", dropped)
	}
	budget, known := media.ImageBudget(target)
	if !known {
		t.Fatal("successful retry did not remember its budget")
	}
	if budget.limit != 400 {
		t.Fatalf("remembered limit = %d, want 400", budget.limit)
	}
	if len(budget.tools) != 3 || len(budget.users) != 1 {
		t.Fatalf("remembered budget has %d tools and %d users, want 3 and 1", len(budget.tools), len(budget.users))
	}
	for i, wantID := range []string{"call_3", "call_4", "call_5"} {
		if budget.tools[i].callID != wantID {
			t.Fatalf("remembered tool %d = %q, want %q", i, budget.tools[i].callID, wantID)
		}
	}

	projected, omitted := budget.Project(protocol, messages)
	if got, want := imageByteRequestToolIDs(projected), []string{"call_3", "call_4", "call_5"}; !slices.Equal(got, want) {
		t.Fatalf("projected tool images = %v, want the remembered suffix %v", got, want)
	}
	if len(omitted) != 2 {
		t.Fatalf("projected omissions = %d, want the 2 images before the cutoff", len(omitted))
	}
	if _, known := media.ImageBudget(registry.Resolved{Instance: "other", ModelID: "budget-test"}); known {
		t.Fatal("remembered budget applied to another target")
	}
}
