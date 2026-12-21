package appwire

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
)

func TestNormalizeMutationInputFileItem(t *testing.T) {
	data := []byte("a,b\n")
	metadata := map[string]string{"marker": "2", "size": "4"}
	normalized, err := NormalizeMutationInput([]InputItem{
		{Type: "file", Name: "  report.csv  ", MediaType: "text/csv", Data: data, Metadata: metadata},
		{Type: "file", Name: "empty.txt", Data: []byte{}},
	})
	if err != nil {
		t.Fatalf("NormalizeMutationInput: %v", err)
	}
	if len(normalized.Items) != 2 {
		t.Fatalf("normalized items = %#v", normalized.Items)
	}
	file := normalized.Items[0]
	if file.Type != "file" || file.Name != "report.csv" || file.MediaType != "text/csv" ||
		!slices.Equal(file.Data, []byte("a,b\n")) || file.Metadata["marker"] != "2" || file.Metadata["size"] != "4" {
		t.Fatalf("normalized file item = %#v", file)
	}
	if empty := normalized.Items[1]; empty.Name != "empty.txt" || len(empty.Data) != 0 {
		t.Fatalf("normalized empty file item = %#v", empty)
	}
	data[0] = 'X'
	metadata["marker"] = "9"
	if normalized.Items[0].Data[0] != 'a' || normalized.Items[0].Metadata["marker"] != "2" {
		t.Fatalf("normalized file item aliases caller: %#v", normalized.Items[0])
	}
}

func TestNormalizeMutationInputProjectedFileItem(t *testing.T) {
	sha := "492d5ea496056f1a6a6592241032fab764c321596317930b4fa0e1e8bc3b7470"
	// A daemon's file projection carries the staged attachment reference and
	// content hash beside the marker and byte count. The display-only path is
	// stripped before the wire; the content hash is accepted on resend.
	projected := InputItem{
		Type: "file", Name: "review.csv", MediaType: "text/csv", Data: []byte("a,b\n"),
		Metadata: map[string]string{"marker": "2", "size": "4", "sha": sha},
	}
	normalized, err := NormalizeMutationInput([]InputItem{projected})
	if err != nil {
		t.Fatalf("NormalizeMutationInput: %v", err)
	}
	if len(normalized.Items) != 1 {
		t.Fatalf("normalized items = %#v", normalized.Items)
	}
	file := normalized.Items[0]
	if file.Metadata["marker"] != "2" || file.Metadata["size"] != "4" || file.Metadata["sha"] != sha {
		t.Fatalf("normalized projected file metadata = %#v", file.Metadata)
	}
}

func TestNormalizeMutationInputFileItemRejections(t *testing.T) {
	for name, item := range map[string]InputItem{
		"blank name":            {Type: "file", Name: "  "},
		"text":                  {Type: "file", Name: "a.txt", Text: "body"},
		"url":                   {Type: "file", Name: "a.txt", URL: "https://example.test/a.txt"},
		"path":                  {Type: "file", Name: "a.txt", Path: "/etc/passwd"},
		"mentions":              {Type: "file", Name: "a.txt", Mentions: []InputMention{{Kind: "skill", Name: "pkg:probe"}}},
		"voice presentation":    {Type: "file", Name: "a.txt", VoicePresentation: &VoicePresentationContext{}},
		"extra metadata key":    {Type: "file", Name: "a.txt", Metadata: map[string]string{"source": "picker"}},
		"zero marker":           {Type: "file", Name: "a.txt", Metadata: map[string]string{"marker": "0"}},
		"negative marker":       {Type: "file", Name: "a.txt", Metadata: map[string]string{"marker": "-1"}},
		"non-numeric marker":    {Type: "file", Name: "a.txt", Metadata: map[string]string{"marker": "two"}},
		"fractional marker":     {Type: "file", Name: "a.txt", Metadata: map[string]string{"marker": "1.5"}},
		"negative size":         {Type: "file", Name: "a.txt", Metadata: map[string]string{"size": "-1"}},
		"non-numeric size":      {Type: "file", Name: "a.txt", Metadata: map[string]string{"size": "two"}},
		"short sha":             {Type: "file", Name: "a.txt", Metadata: map[string]string{"sha": "abc123"}},
		"uppercase sha":         {Type: "file", Name: "a.txt", Metadata: map[string]string{"sha": "492D5EA496056F1A6A6592241032FAB764C321596317930B4FA0E1E8BC3B7470"}},
		"non-hex sha":           {Type: "file", Name: "a.txt", Metadata: map[string]string{"sha": "492d5ea496056f1a6a6592241032fab764c321596317930b4fa0e1e8bc3b747g"}},
		"oversize file payload": {Type: "file", Name: "big.bin", Data: make([]byte, MaxFileInputBytes+1)},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NormalizeMutationInput([]InputItem{item}); err == nil {
				t.Fatalf("NormalizeMutationInput accepted file item with %s", name)
			}
		})
	}
}

func TestNormalizeMutationInputImageMarker(t *testing.T) {
	normalized, err := NormalizeMutationInput([]InputItem{{
		Type: "image", MediaType: "image/png", Data: []byte{1},
		Metadata: map[string]string{"marker": "3"},
	}})
	if err != nil {
		t.Fatalf("NormalizeMutationInput: %v", err)
	}
	if normalized.Items[0].Metadata["marker"] != "3" {
		t.Fatalf("normalized image marker = %#v", normalized.Items[0].Metadata)
	}
	for name, marker := range map[string]string{"zero": "0", "negative": "-2", "non-numeric": "one"} {
		t.Run(name, func(t *testing.T) {
			_, err := NormalizeMutationInput([]InputItem{{
				Type: "image", Data: []byte{1},
				Metadata: map[string]string{"marker": marker},
			}})
			if err == nil {
				t.Fatalf("NormalizeMutationInput accepted image marker %q", marker)
			}
		})
	}
}

func TestValidateFileInputSupport(t *testing.T) {
	file := []InputItem{{Type: "file", Name: "report.csv", Data: []byte("a")}}
	text := []InputItem{{Type: "text", Text: "REQUEST_55a"}}
	mixed := []InputItem{{Type: "text", Text: "REQUEST_55a"}, {Type: "file", Name: "report.csv"}}
	if err := ValidateFileInputSupport(file, true); err != nil {
		t.Fatalf("supported file input rejected: %v", err)
	}
	if err := ValidateFileInputSupport(text, false); err != nil {
		t.Fatalf("text input rejected without file support: %v", err)
	}
	if err := ValidateFileInputSupport(nil, false); err != nil {
		t.Fatalf("empty input rejected without file support: %v", err)
	}
	if err := ValidateFileInputSupport(file, false); err == nil {
		t.Fatal("file input accepted without file support")
	}
	if err := ValidateFileInputSupport(mixed, false); err == nil {
		t.Fatal("mixed input with file item accepted without file support")
	}
}

func TestValidateMutationStatusParamsCapsClientMutationIDs(t *testing.T) {
	ids := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("mut-%d", i)
		}
		return out
	}
	if err := ValidateMutationStatusParams(MutationStatusParams{Ref: "local:th", ClientMutationIDs: ids(64)}); err != nil {
		t.Fatalf("64 ids rejected: %v", err)
	}
	err := ValidateMutationStatusParams(MutationStatusParams{Ref: "local:th", ClientMutationIDs: ids(65)})
	var wire WireError
	if !errors.As(err, &wire) || wire.Code != CodeInvalidParams {
		t.Fatalf("65 ids error = %T (%v), want an InvalidParams WireError", err, err)
	}
}

func TestNormalizeMutationInputRejectsNonCanonicalTypes(t *testing.T) {
	for _, itemType := range []string{"", "input_text", "input_image", "audio"} {
		t.Run(itemType, func(t *testing.T) {
			if _, err := NormalizeMutationInput([]InputItem{{Type: itemType, Text: "legacy"}}); err == nil {
				t.Fatalf("NormalizeMutationInput accepted type %q", itemType)
			}
		})
	}
}

func TestNormalizeMutationInputPreservesCanonicalPayload(t *testing.T) {
	input := []InputItem{
		{Type: "text", Text: " \n "},
		{Type: "text", Text: "canonical text"},
		{Type: "image", MediaType: "image/png", Data: []byte{1, 2, 3}, Name: "proof.png", Metadata: map[string]string{"source": "test"}},
	}
	normalized, err := NormalizeMutationInput(input)
	if err != nil {
		t.Fatalf("NormalizeMutationInput: %v", err)
	}
	if !normalized.HasContent() || len(normalized.Items) != 2 {
		t.Fatalf("normalized input = %#v", normalized.Items)
	}
	text, image := normalized.Items[0], normalized.Items[1]
	if text.Type != "text" || text.Text != "canonical text" ||
		image.Type != "image" || image.MediaType != "image/png" || image.Name != "proof.png" ||
		!slices.Equal(image.Data, []byte{1, 2, 3}) || image.Metadata["source"] != "test" {
		t.Fatalf("normalized input = %#v", normalized.Items)
	}
	input[2].Data[0] = 9
	input[2].Metadata["source"] = "mutated"
	if normalized.Items[1].Data[0] != 1 || normalized.Items[1].Metadata["source"] != "test" {
		t.Fatalf("normalized input aliases caller: %#v", normalized.Items[1])
	}
}

func TestNormalizeMutationInputSkillSelection(t *testing.T) {
	want := []InputItem{{Type: "text", Text: "REQUEST_55a"}, {Type: "skill", Name: "pkg:probe"},
		{Type: "image", MediaType: "image/png", Data: []byte{1, 2}}}
	got, err := NormalizeMutationInput(want)
	if err != nil {
		t.Fatal(err)
	}
	if !got.HasContent() || !reflect.DeepEqual(got.Items, want) {
		t.Fatalf("input=%#v", got.Items)
	}
	only, err := NormalizeMutationInput(want[1:2])
	if err != nil || !only.HasContent() {
		t.Fatalf("skill-only=%#v error=%v", only, err)
	}
}

func TestSkillInputRejectsRawPathAndBody(t *testing.T) {
	for _, raw := range []string{
		`{"type":"skill","name":"pkg:probe","path":""}`,
		`{"type":"skill","name":"pkg:probe","body":"BODY_55a"}`,
		`{"type":"skill","name":"pkg:probe","text":""}`,
	} {
		var item InputItem
		if err := json.Unmarshal([]byte(raw), &item); err == nil {
			t.Fatalf("accepted=%s", raw)
		}
	}
}

func TestSkillInputUnmarshalAcceptsOnlyTypeAndName(t *testing.T) {
	var item InputItem
	if err := json.Unmarshal([]byte(`{"type":"skill","name":"pkg:probe"}`), &item); err != nil {
		t.Fatalf("canonical skill item rejected: %v", err)
	}
	if !reflect.DeepEqual(item, InputItem{Type: "skill", Name: "pkg:probe"}) {
		t.Fatalf("decoded skill item = %#v", item)
	}
	// A missing name is a normalization-time validation, not a decode error:
	// the raw-key contract only rejects non-{type,name} fields.
	var unnamed InputItem
	if err := json.Unmarshal([]byte(`{"type":"skill"}`), &unnamed); err != nil {
		t.Fatalf("nameless skill item failed decode: %v", err)
	}
	if unnamed.Type != "skill" || unnamed.Name != "" {
		t.Fatalf("nameless skill item = %#v", unnamed)
	}
}

func TestNormalizeMutationInputSkillRejectsForbiddenStructFields(t *testing.T) {
	for name, item := range map[string]InputItem{
		"text":      {Type: "skill", Name: "pkg:probe", Text: "BODY_55a"},
		"url":       {Type: "skill", Name: "pkg:probe", URL: "file:///skill"},
		"mediaType": {Type: "skill", Name: "pkg:probe", MediaType: "image/png"},
		"data":      {Type: "skill", Name: "pkg:probe", Data: []byte{1}},
		"path":      {Type: "skill", Name: "pkg:probe", Path: "/skills/probe/SKILL.md"},
		"metadata":  {Type: "skill", Name: "pkg:probe", Metadata: map[string]string{"k": "v"}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NormalizeMutationInput([]InputItem{item}); err == nil {
				t.Fatalf("NormalizeMutationInput accepted skill item with populated %s field", name)
			}
		})
	}
}

func TestNormalizeMutationInputSkillNameValidation(t *testing.T) {
	for _, name := range []string{"", "   ", "\t\n"} {
		if _, err := NormalizeMutationInput([]InputItem{{Type: "skill", Name: name}}); err == nil {
			t.Fatalf("NormalizeMutationInput accepted blank skill name %q", name)
		}
	}
	normalized, err := NormalizeMutationInput([]InputItem{{Type: "skill", Name: "  pkg:probe  "}})
	if err != nil {
		t.Fatalf("NormalizeMutationInput: %v", err)
	}
	if len(normalized.Items) != 1 || normalized.Items[0].Name != "pkg:probe" {
		t.Fatalf("trimmed skill name = %#v", normalized.Items)
	}
}

func TestNormalizeMutationInputSkillDuplicatesRetained(t *testing.T) {
	// Duplicate selections are an invocation-policy question, which stays a
	// consumption-time check: normalization only enforces shape, so canonical
	// duplicates pass through unchanged.
	input := []InputItem{
		{Type: "skill", Name: "pkg:probe"},
		{Type: "skill", Name: "pkg:probe"},
		{Type: "skill", Name: "pkg:other"},
	}
	normalized, err := NormalizeMutationInput(input)
	if err != nil {
		t.Fatalf("NormalizeMutationInput: %v", err)
	}
	if !normalized.HasContent() || !reflect.DeepEqual(normalized.Items, input) {
		t.Fatalf("duplicate skill selections = %#v", normalized.Items)
	}
}

func TestValidateSkillInputSupport(t *testing.T) {
	skill := []InputItem{{Type: "skill", Name: "pkg:probe"}}
	text := []InputItem{{Type: "text", Text: "REQUEST_55a"}}
	mixed := []InputItem{{Type: "text", Text: "REQUEST_55a"}, {Type: "skill", Name: "pkg:probe"}}
	if err := ValidateSkillInputSupport(skill, true); err != nil {
		t.Fatalf("supported skill input rejected: %v", err)
	}
	if err := ValidateSkillInputSupport(text, false); err != nil {
		t.Fatalf("text input rejected without skill support: %v", err)
	}
	if err := ValidateSkillInputSupport(nil, false); err != nil {
		t.Fatalf("empty input rejected without skill support: %v", err)
	}
	if err := ValidateSkillInputSupport(skill, false); err == nil {
		t.Fatal("skill input accepted without skill support")
	}
	if err := ValidateSkillInputSupport(mixed, false); err == nil {
		t.Fatal("mixed input with skill item accepted without skill support")
	}
}

func TestSkillInputNonSkillDecodingUnchanged(t *testing.T) {
	// Unknown raw keys on non-skill items keep their ordinary
	// json.Unmarshal semantics: silently ignored, exactly as before the
	// skill-specific raw-key check existed.
	var text InputItem
	if err := json.Unmarshal([]byte(`{"type":"text","text":"hi","body":"BODY_55a"}`), &text); err != nil {
		t.Fatalf("text item with unknown raw key failed decode: %v", err)
	}
	if !reflect.DeepEqual(text, InputItem{Type: "text", Text: "hi"}) {
		t.Fatalf("text item = %#v", text)
	}
	var image InputItem
	if err := json.Unmarshal([]byte(`{"type":"image","mediaType":"image/png","data":"AQI=","path":""}`), &image); err != nil {
		t.Fatalf("image item with unknown raw key failed decode: %v", err)
	}
	if image.Type != "image" || image.MediaType != "image/png" || !slices.Equal(image.Data, []byte{1, 2}) || image.Path != "" {
		t.Fatalf("image item = %#v", image)
	}
	var untyped InputItem
	if err := json.Unmarshal([]byte(`{"name":"n"}`), &untyped); err != nil {
		t.Fatalf("typeless item failed decode: %v", err)
	}
	if !reflect.DeepEqual(untyped, InputItem{Name: "n"}) {
		t.Fatalf("typeless item = %#v", untyped)
	}
}

func TestInputBearingParamsDecodeSkillSelection(t *testing.T) {
	for _, decoder := range inputBearingParamsDecoders() {
		t.Run(decoder.name, func(t *testing.T) {
			items, err := decoder.decode(`{"input":[{"type":"text","text":"REQUEST_55a"},{"type":"skill","name":"pkg:probe"}]}`)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			want := []InputItem{{Type: "text", Text: "REQUEST_55a"}, {Type: "skill", Name: "pkg:probe"}}
			if !reflect.DeepEqual(items, want) {
				t.Fatalf("decoded input = %#v", items)
			}
			// Skill-only selections decode on every input-bearing method.
			items, err = decoder.decode(`{"input":[{"type":"skill","name":"pkg:probe"}]}`)
			if err != nil {
				t.Fatalf("decode skill-only: %v", err)
			}
			if !reflect.DeepEqual(items, []InputItem{{Type: "skill", Name: "pkg:probe"}}) {
				t.Fatalf("skill-only input = %#v", items)
			}
		})
	}
}

func TestInputBearingParamsRejectRawSkillBodyAndPath(t *testing.T) {
	for _, raw := range []string{
		`{"input":[{"type":"skill","name":"pkg:probe","body":"BODY_55a"}]}`,
		`{"input":[{"type":"skill","name":"pkg:probe","path":"/skills/probe/SKILL.md"}]}`,
		`{"input":[{"type":"skill","name":"pkg:probe","text":"REQUEST_55a"}]}`,
	} {
		for _, decoder := range inputBearingParamsDecoders() {
			if _, err := decoder.decode(raw); err == nil {
				t.Fatalf("%s accepted %s", decoder.name, raw)
			}
		}
	}
}

func inputBearingParamsDecoders() []struct {
	name   string
	decode func(raw string) ([]InputItem, error)
} {
	return []struct {
		name   string
		decode func(raw string) ([]InputItem, error)
	}{
		{"ThreadStartParams", func(raw string) ([]InputItem, error) {
			var params ThreadStartParams
			if err := json.Unmarshal([]byte(raw), &params); err != nil {
				return nil, err
			}
			return params.Input, nil
		}},
		{"TurnStartParams", func(raw string) ([]InputItem, error) {
			var params TurnStartParams
			if err := json.Unmarshal([]byte(raw), &params); err != nil {
				return nil, err
			}
			return params.Input, nil
		}},
		{"TurnSteerParams", func(raw string) ([]InputItem, error) {
			var params TurnSteerParams
			if err := json.Unmarshal([]byte(raw), &params); err != nil {
				return nil, err
			}
			return params.Input, nil
		}},
		{"TurnQueueParams", func(raw string) ([]InputItem, error) {
			var params TurnQueueParams
			if err := json.Unmarshal([]byte(raw), &params); err != nil {
				return nil, err
			}
			return params.Input, nil
		}},
		{"TurnDrainAsSteerParams", func(raw string) ([]InputItem, error) {
			var params TurnDrainAsSteerParams
			if err := json.Unmarshal([]byte(raw), &params); err != nil {
				return nil, err
			}
			return params.Input, nil
		}},
	}
}
