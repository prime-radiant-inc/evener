package appwire

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

func TestVoicePresentationNormalizationRetainsEvidence(t *testing.T) {
	raw := []byte(`[{"type":"text","text":"  second one\n","voicePresentation":{"version":1,"deliveryId":"delivery","bindingId":"binding","epoch":"epoch","instanceId":"instance","canonicalSourceItemId":"source","originatingRequestId":"request","frontierId":"frontier","runGeneration":1,"presentationGeneration":1,"generatedTranscript":"second then first","sampleRateHz":24000,"items":[{"responseId":"response","itemId":"item","generatedSamples":24,"queuedSamples":12,"playedSamples":0}]}}]`)
	var items []InputItem
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatal(err)
	}
	normalized, err := NormalizeMutationInput(items)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(normalized.Items)
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]json.RawMessage
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0]["voicePresentation"] == nil {
		t.Fatalf("evidence dropped: %s", data)
	}
	if normalized.Items[0].Text != "  second one\n" {
		t.Fatal("text changed")
	}
}

func TestVoicePresentationBoundsAndIsolation(t *testing.T) {
	valid := func() *VoicePresentationContext {
		return &VoicePresentationContext{Version: 1, DeliveryID: "delivery", BindingID: "binding", Epoch: "epoch", InstanceID: "instance", CanonicalSourceItemID: "source", OriginatingRequestID: "request", FrontierID: "frontier", SampleRateHz: 24000, Items: []VoicePresentationItem{{ResponseID: "response", ItemID: "item", GeneratedSamples: 3, QueuedSamples: 2, PlayedSamples: 1}}}
	}
	cases := map[string]func(*VoicePresentationContext){
		"version":       func(v *VoicePresentationContext) { v.Version = 2 },
		"rate":          func(v *VoicePresentationContext) { v.SampleRateHz = 16000 },
		"identity":      func(v *VoicePresentationContext) { v.DeliveryID = strings.Repeat("a", 513) },
		"identity-utf8": func(v *VoicePresentationContext) { v.Epoch = string([]byte{255}) },
		"transcript": func(v *VoicePresentationContext) {
			v.GeneratedTranscript = strings.Repeat("a", 16385)
			v.TranscriptTruncated = true
		},
		"transcript-utf8": func(v *VoicePresentationContext) { v.GeneratedTranscript = string([]byte{255}) },
		"negative":        func(v *VoicePresentationContext) { v.Items[0].PlayedSamples = -1 },
		"played":          func(v *VoicePresentationContext) { v.Items[0].PlayedSamples = 3 },
		"queued":          func(v *VoicePresentationContext) { v.Items[0].QueuedSamples = 4 },
		"duplicate":       func(v *VoicePresentationContext) { v.Items = append(v.Items, v.Items[0]) },
		"items": func(v *VoicePresentationContext) {
			for i := range 32 {
				v.Items = append(v.Items, VoicePresentationItem{ResponseID: "r", ItemID: strconv.Itoa(i)})
			}
		},
		"serialized": func(v *VoicePresentationContext) { v.GeneratedTranscript = strings.Repeat("\x00", 16384) },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			v := valid()
			change(v)
			if err := ValidateVoicePresentation(v); err == nil {
				t.Fatal("accepted invalid evidence")
			}
		})
	}
	v := valid()
	v.GeneratedTranscript = strings.Repeat("é", 8192)
	v.TranscriptTruncated = true
	items := []InputItem{{Type: "text", Text: "opaque-719", VoicePresentation: v}}
	normalized, err := NormalizeMutationInput(items)
	if err != nil {
		t.Fatal(err)
	}
	v.Items[0].PlayedSamples = 0
	v.GeneratedTranscript = "changed"
	if normalized.Items[0].VoicePresentation.Items[0].PlayedSamples != 1 || len(normalized.Items[0].VoicePresentation.GeneratedTranscript) != 16384 {
		t.Fatal("normalization retained caller aliases")
	}
	for _, shape := range [][]InputItem{
		{{Type: "text", Text: " ", VoicePresentation: valid()}},
		{{Type: "image", VoicePresentation: valid()}},
		{{Type: "skill", Name: "x", VoicePresentation: valid()}},
		{{Type: "text", Text: "opaque-719", VoicePresentation: valid()}, {Type: "text", Text: "opaque-831"}},
	} {
		if _, err := NormalizeMutationInput(shape); err == nil {
			t.Fatal("accepted invalid attachment shape")
		}
	}
	for _, method := range []string{"turn/queue", "turn/drainAsSteer", "thread/start", ""} {
		if err := ValidateVoicePresentationInput(normalized.Items, method, "human", "instance"); err == nil {
			t.Fatalf("unsupported ingress accepted %s", method)
		}
	}
	for _, actor := range []string{"manager", ""} {
		if err := ValidateVoicePresentationInput(normalized.Items, "turn/start", actor, "instance"); err == nil {
			t.Fatal("nonhuman evidence accepted")
		}
	}
	if err := ValidateVoicePresentationInput(normalized.Items, "turn/start", "human", "other"); err == nil {
		t.Fatal("wrong instance accepted")
	}
}

func TestVoicePresentationRejectsInvalidWireUTF8(t *testing.T) {
	data := append([]byte(`{"type":"text","text":"opaque-719","voicePresentation":{"generatedTranscript":"`), 255)
	data = append(data, []byte(`"}}`)...)
	var item InputItem
	if err := json.Unmarshal(data, &item); err == nil {
		t.Fatal("invalid UTF-8 evidence was replaced during wire decoding")
	}
}

func TestVoicePresentationInputNormalization(t *testing.T) {
	t.Parallel()
	for _, method := range []string{MethodTurnStart, MethodTurnSteer} {
		t.Run(method, func(t *testing.T) {
			items := voicePresentationInputFixture()
			input, err := NormalizeVoicePresentationInput(items, method, "human", "instance-719")
			if err != nil {
				t.Fatal(err)
			}
			if !input.HasContent() || len(input.Items) != 1 || input.Items[0].Text != items[0].Text {
				t.Fatalf("normalized input lost text: %+v", input)
			}
			items[0].Text = "changed-831"
			items[0].VoicePresentation.Items[0].PlayedSamples = 0
			items[0].VoicePresentation.GeneratedTranscript = "changed-831"
			if input.Items[0].Text == items[0].Text || input.Items[0].VoicePresentation.Items[0].PlayedSamples != 1 || input.Items[0].VoicePresentation.GeneratedTranscript == items[0].VoicePresentation.GeneratedTranscript {
				t.Fatal("normalization retained caller aliases")
			}
			input.Items[0].VoicePresentation.Items[0].QueuedSamples = 3
			if items[0].VoicePresentation.Items[0].QueuedSamples != 2 {
				t.Fatal("normalized evidence mutation changed caller input")
			}
		})
	}
	input, err := NormalizeVoicePresentationInput([]InputItem{{Type: "text", Text: " "}, {Type: "skill", Name: "  skill-719  "}}, "", "", "")
	if err != nil || len(input.Items) != 1 || input.Items[0].Type != "skill" || input.Items[0].Name != "skill-719" || !input.HasContent() {
		t.Fatalf("nonvoice normalization changed: %+v, %v", input, err)
	}
}

func TestVoicePresentationInputNormalizationRejectsInvalid(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		method   string
		actor    string
		instance string
		change   func([]InputItem)
	}{
		{name: "method", method: "turn/queue", actor: "human", instance: "instance-719"},
		{name: "actor", method: MethodTurnStart, actor: "manager", instance: "instance-719"},
		{name: "instance", method: MethodTurnStart, actor: "human", instance: "other-831"},
		{name: "blank", method: MethodTurnStart, actor: "human", instance: "instance-719", change: func(items []InputItem) { items[0].Text = " " }},
		{name: "samples", method: MethodTurnStart, actor: "human", instance: "instance-719", change: func(items []InputItem) { items[0].VoicePresentation.Items[0].PlayedSamples = 4 }},
		{name: "nonvoice-shape", change: func(items []InputItem) { items[0] = InputItem{Type: "unsupported"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := voicePresentationInputFixture()
			if tc.change != nil {
				tc.change(items)
			}
			input, err := NormalizeVoicePresentationInput(items, tc.method, tc.actor, tc.instance)
			if err == nil || input.Items != nil || input.HasContent() {
				t.Fatalf("invalid input not rejected atomically: %+v, %v", input, err)
			}
			if err := ValidateVoicePresentationInput(items, tc.method, tc.actor, tc.instance); err == nil {
				t.Fatal("validation wrapper accepted invalid input")
			}
		})
	}
}

func voicePresentationInputFixture() []InputItem {
	return []InputItem{{Type: "text", Text: "  opaque-719\n", VoicePresentation: &VoicePresentationContext{
		Version: 1, DeliveryID: "delivery-719", BindingID: "binding-719", Epoch: "epoch-719", InstanceID: "instance-719",
		CanonicalSourceItemID: "source-719", OriginatingRequestID: "request-719", FrontierID: "frontier-719",
		GeneratedTranscript: "transcript-719", SampleRateHz: 24000,
		Items: []VoicePresentationItem{{ResponseID: "response-719", ItemID: "item-719", GeneratedSamples: 3, QueuedSamples: 2, PlayedSamples: 1}},
	}}}
}
