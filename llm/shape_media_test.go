package llm

// Regression tests for the shared-shaping half of #4217: a direct Client
// caller must not send tool-result media the resolved row cannot see, and a
// target-metadata refresh that changes that visibility must invalidate a
// recorded estimate.

import (
	"testing"

	"primeradiant.com/evener/llm/registry"
)

func TestShapeRequestDropsToolResultMediaTheRowCannotSee(t *testing.T) {
	t.Parallel()
	req := Request{Messages: []Message{{Role: RoleTool, Content: []ContentPart{{
		Kind: ContentToolResult,
		ToolResult: &ToolResultData{
			ToolCallID: "c1", Content: "[image: chart.png]",
			ImageData: []byte("png-bytes"), ImageMediaType: "image/png",
		},
	}}}}}
	blind := registry.Resolved{
		Protocol: registry.ProtocolOpenAIChat,
		Caps:     registry.Caps{InputModalities: []string{"text"}},
	}
	out := ShapeRequest(req, blind)
	if len(out.Messages[0].Content[0].ToolResult.ImageData) != 0 {
		t.Fatal("a blind row's shaped request kept tool-result image bytes")
	}
	if len(req.Messages[0].Content[0].ToolResult.ImageData) == 0 {
		t.Fatal("shaping mutated the caller's request")
	}
	if got := out.Messages[0].Content[0].ToolResult.Content; got != "[image: chart.png]" {
		t.Fatalf("shaping lost the tool result's text: %v", got)
	}
	seeing := registry.Resolved{
		Protocol: registry.ProtocolAnthropic,
		Caps:     registry.Caps{InputModalities: []string{"text", "image"}},
	}
	kept := ShapeRequest(req, seeing)
	if len(kept.Messages[0].Content[0].ToolResult.ImageData) == 0 {
		t.Fatal("an image-capable row lost its tool-result bytes")
	}
	for _, chatRow := range []registry.Resolved{
		{Protocol: registry.ProtocolOpenAIChat, Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
		{Protocol: registry.ProtocolOpenAIChat},
	} {
		if got := ShapeRequest(req, chatRow); len(got.Messages[0].Content[0].ToolResult.ImageData) == 0 {
			t.Fatalf("chat row %+v lost its tool-result image bytes", chatRow.Caps.InputModalities)
		}
	}
}

func TestEstimatorTargetsEquivalentComparesToolResultImageVisibility(t *testing.T) {
	t.Parallel()
	base := registry.Resolved{Instance: "gw", ModelID: "m", Protocol: registry.ProtocolAnthropic}
	blind, seeing := base, base
	blind.Caps.InputModalities = []string{"text"}
	seeing.Caps.InputModalities = []string{"text", "image"}
	if EstimatorTargetsEquivalent(blind, seeing) {
		t.Fatal("targets that differ in tool-result image visibility compared equivalent")
	}
}

// TestEstimatorTargetsEquivalentComparesToolResultDocumentVisibility pins #6076:
// a metadata refresh that changes whether an Anthropic row sees a PDF tool
// result changes what the estimator prices, so the cached measurement must be
// invalidated in both directions. The two rows carry the same protocol and image
// facts; only the effective PDF-delivery predicate differs.
func TestEstimatorTargetsEquivalentComparesToolResultDocumentVisibility(t *testing.T) {
	t.Parallel()
	base := registry.Resolved{Instance: "gw", ModelID: "m", Protocol: registry.ProtocolAnthropic}
	blind, capable := base, base
	blind.Caps.InputModalities = []string{"text", "image"}
	capable.Caps.InputModalities = []string{"text", "image", "pdf"}
	if RowSeesToolResultMedia(blind, "application/pdf") {
		t.Fatal("document-blind row still sees a PDF tool result; the fixture does not exercise the predicate")
	}
	if !RowSeesToolResultMedia(capable, "application/pdf") {
		t.Fatal("document-capable row does not see a PDF tool result; the fixture does not exercise the predicate")
	}
	if EstimatorTargetsEquivalent(capable, blind) {
		t.Fatal("a refresh from document-capable to document-blind compared equivalent")
	}
	if EstimatorTargetsEquivalent(blind, capable) {
		t.Fatal("a refresh from document-blind to document-capable compared equivalent")
	}
	if !EstimatorTargetsEquivalent(capable, capable) {
		t.Fatal("identical document-capable rows compared different")
	}
}

// EstimatorTargetsEquivalent reports whether two resolved rows are one
// estimator target: it compares every model, capability, and media-visibility
// fact the local estimator reads.
func TestEstimatorTargetsEquivalentFields(t *testing.T) {
	base := registry.Resolved{Instance: "gateway", ModelID: "gateway-zz", Protocol: registry.ProtocolOpenAIChat}
	otherModel := base
	otherModel.ModelID = "gateway-aa"
	otherFamily := base
	otherFamily.Model.Family = "claude"
	declared, undeclared := true, false
	multimodalBase := base
	multimodalBase.Caps = registry.Caps{MultimodalToolResults: &declared}
	multimodalSame := multimodalBase
	multimodalSame.Caps.MultimodalToolResults = &declared
	multimodalOther := multimodalBase
	multimodalOther.Caps.MultimodalToolResults = &undeclared
	on, off := true, false
	withoutThinkingText := base
	withoutThinkingText.Caps.ThinkingAsText = &off
	withThinkingText := base
	withThinkingText.Caps.ThinkingAsText = &on
	low, high := "low", "high"
	withLowDetail := base
	withLowDetail.Caps.ImageDetail = &low
	withHighDetail := base
	withHighDetail.Caps.ImageDetail = &high
	visionBase := registry.Resolved{Instance: "gw", ModelID: "m", Protocol: registry.ProtocolAnthropic}
	imageBlind, imageSeeing := visionBase, visionBase
	imageBlind.Caps.InputModalities = []string{"text"}
	imageSeeing.Caps.InputModalities = []string{"text", "image"}
	documentBase := registry.Resolved{Instance: "gw", ModelID: "m", Protocol: registry.ProtocolAnthropic}
	documentBlind, documentCapable := documentBase, documentBase
	documentBlind.Caps.InputModalities = []string{"text", "image"}
	documentCapable.Caps.InputModalities = []string{"text", "image", "pdf"}
	if RowSeesToolResultMedia(documentBlind, "application/pdf") {
		t.Fatal("document-blind row still sees a PDF tool result; the fixture does not exercise the predicate")
	}
	if !RowSeesToolResultMedia(documentCapable, "application/pdf") {
		t.Fatal("document-capable row does not see a PDF tool result; the fixture does not exercise the predicate")
	}

	cases := []struct {
		name string
		a, b registry.Resolved
		want bool
	}{
		{name: "identical rows are one estimator target", a: base, b: base, want: true},
		{name: "rows with different model ids are different estimator targets", a: base, b: otherModel, want: false},
		{name: "rows with different model families are different estimator targets", a: base, b: otherFamily, want: false},
		{name: "rows agreeing on MultimodalToolResults are one estimator target", a: multimodalBase, b: multimodalSame, want: true},
		{name: "rows disagreeing on MultimodalToolResults are different estimator targets", a: multimodalBase, b: multimodalOther, want: false},
		{name: "rows disagreeing on ThinkingAsText are different estimator targets", a: withoutThinkingText, b: withThinkingText, want: false},
		{name: "rows disagreeing on ImageDetail are different estimator targets", a: withHighDetail, b: withLowDetail, want: false},
		{name: "rows differing in tool-result image visibility are different estimator targets", a: imageBlind, b: imageSeeing, want: false},
		{name: "document-capable to document-blind refresh is a different estimator target", a: documentCapable, b: documentBlind, want: false},
		{name: "document-blind to document-capable refresh is a different estimator target", a: documentBlind, b: documentCapable, want: false},
		{name: "identical document-capable rows are one estimator target", a: documentCapable, b: documentCapable, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EstimatorTargetsEquivalent(tc.a, tc.b); got != tc.want {
				t.Fatalf("EstimatorTargetsEquivalent = %v, want %v", got, tc.want)
			}
		})
	}
}
