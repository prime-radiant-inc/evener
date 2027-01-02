package tool

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// The tool-argument decoders split into a strict family (a present value of the
// wrong shape is rejected) and a lenient family (it reads as absent). These
// tables pin which inputs each family accepts so consolidating the helpers
// cannot change what a model may send.

func samePtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func TestOptionalStringArg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    map[string]any
		want    string
		wantErr bool
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "string", args: map[string]any{"k": "v"}, want: "v"},
		{name: "number", args: map[string]any{"k": 3.0}, wantErr: true},
		{name: "bool", args: map[string]any{"k": true}, wantErr: true},
		{name: "array", args: map[string]any{"k": []any{"v"}}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := OptionalStringArg(tt.args, "k")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestOptionalBoolArg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    map[string]any
		want    *bool
		wantErr bool
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "true", args: map[string]any{"k": true}, want: new(true)},
		{name: "false", args: map[string]any{"k": false}, want: new(false)},
		{name: "string", args: map[string]any{"k": "true"}, wantErr: true},
		{name: "number", args: map[string]any{"k": 1.0}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := OptionalBoolArg(tt.args, "k")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !samePtr(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestOptionalWholeIntArg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    map[string]any
		want    *int
		wantErr bool
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "zero", args: map[string]any{"k": 0.0}, want: new(0)},
		{name: "whole", args: map[string]any{"k": 7.0}, want: new(7)},
		{name: "fractional", args: map[string]any{"k": 1.5}, wantErr: true},
		{name: "negative", args: map[string]any{"k": -1.0}, wantErr: true},
		{name: "nan", args: map[string]any{"k": math.NaN()}, wantErr: true},
		{name: "infinity", args: map[string]any{"k": math.Inf(1)}, wantErr: true},
		{name: "string", args: map[string]any{"k": "3"}, wantErr: true},
		{name: "native int is not a decoded JSON number", args: map[string]any{"k": 3}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := OptionalWholeIntArg(tt.args, "k")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !samePtr(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestOptionalTimeArg(t *testing.T) {
	t.Parallel()

	want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		name    string
		args    map[string]any
		want    *time.Time
		wantErr bool
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "blank", args: map[string]any{"k": "  "}},
		{name: "rfc3339", args: map[string]any{"k": "2026-01-02T03:04:05Z"}, want: &want},
		{name: "not a timestamp", args: map[string]any{"k": "yesterday"}, wantErr: true},
		{name: "number", args: map[string]any{"k": 5.0}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := OptionalTimeArg(tt.args, "k")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if (got == nil) != (tt.want == nil) || (got != nil && !got.Equal(*tt.want)) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLenientStringArg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args map[string]any
		want string
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "number reads as empty", args: map[string]any{"k": 3.0}},
		{name: "string", args: map[string]any{"k": "v"}, want: "v"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := StringArg(tt.args, "k"); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLenientOptionalIntArg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args map[string]any
		want *int
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "string reads as absent", args: map[string]any{"k": "3"}},
		{name: "native int is not a decoded JSON number", args: map[string]any{"k": 3}},
		{name: "whole", args: map[string]any{"k": 3.0}, want: new(3)},
		{name: "fractional truncates", args: map[string]any{"k": 1.9}, want: new(1)},
		{name: "negative", args: map[string]any{"k": -4.0}, want: new(-4)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := OptionalIntArg(tt.args, "k"); !samePtr(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLenientBoolArg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args map[string]any
		want bool
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "true", args: map[string]any{"k": true}, want: true},
		{name: "false", args: map[string]any{"k": false}},
		{name: "string reads as false", args: map[string]any{"k": "true"}},
		{name: "number reads as false", args: map[string]any{"k": 1.0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := BoolArg(tt.args, "k"); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLenientIntArg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    map[string]any
		want    int
		present bool
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "float whole", args: map[string]any{"k": 4.0}, want: 4, present: true},
		{name: "float fractional truncates", args: map[string]any{"k": 1.5}, want: 1, present: true},
		{name: "negative", args: map[string]any{"k": -2.0}, want: -2, present: true},
		{name: "native int", args: map[string]any{"k": 4}, want: 4, present: true},
		{name: "string reads as absent", args: map[string]any{"k": "3"}},
		{name: "bool reads as absent", args: map[string]any{"k": true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, present := IntArg(tt.args, "k")
			if got != tt.want || present != tt.present {
				t.Fatalf("got (%d, %v), want (%d, %v)", got, present, tt.want, tt.present)
			}
		})
	}
}

func TestStringListArg(t *testing.T) {
	t.Parallel()

	identity := func(s string) (string, error) { return s, nil }
	tests := []struct {
		name    string
		args    map[string]any
		want    []string
		wantErr bool
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}, wantErr: true},
		{name: "empty array", args: map[string]any{"k": []any{}}, want: []string{}},
		{name: "not an array", args: map[string]any{"k": "running"}, wantErr: true},
		{name: "native string slice is not decoded JSON", args: map[string]any{"k": []string{"running"}}, wantErr: true},
		{name: "non-string element", args: map[string]any{"k": []any{1.0}}, wantErr: true},
		{name: "keeps order", args: map[string]any{"k": []any{"completed", "running"}}, want: []string{"completed", "running"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := StringListArg(tt.args, "k", identity)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if (got == nil) != (tt.want == nil) || len(got) != len(tt.want) {
				t.Fatalf("got %#v, want %#v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("got %#v, want %#v", got, tt.want)
				}
			}
		})
	}
}

func TestStringListArgRejectsElementParseFailure(t *testing.T) {
	t.Parallel()

	_, err := StringListArg(map[string]any{"k": []any{"ok", "bogus"}}, "k", func(s string) (string, error) {
		if s == "bogus" {
			return "", errTestRejected
		}
		return s, nil
	})
	if !errors.Is(err, errTestRejected) {
		t.Fatalf("err = %v, want errTestRejected", err)
	}
}

var errTestRejected = errors.New("rejected")

func TestDispatchedResultAcceptsReadableRasterFormats(t *testing.T) {
	tests := []struct {
		name          string
		mediaType     string
		wantMediaType string
		data          []byte
	}{
		{name: "PNG", mediaType: "image/png", wantMediaType: "image/png", data: encodeRasterFixture(t, "png")},
		{name: "JPEG", mediaType: "image/jpeg", wantMediaType: "image/jpeg", data: encodeRasterFixture(t, "jpeg")},
		{name: "GIF", mediaType: "image/gif", wantMediaType: "image/gif", data: encodeRasterFixture(t, "gif")},
		{name: "WebP", mediaType: "image/webp", wantMediaType: "image/webp", data: decodeRasterFixture(t, "UklGRjAAAABXRUJQVlA4ICQAAABwAQCdASoBAAEAAgA0JYwCdAGIQAD++ZNsGW2xURhNJHYAAAA=")},
		{name: "BMP", mediaType: "image/bmp", wantMediaType: "image/bmp", data: decodeRasterFixture(t, "Qk06AAAAAAAAADYAAAAoAAAAAQAAAAEAAAABABgAAAAAAAQAAAAAAAAAAAAAAAAAAAAAAAAAMCAQAA==")},
		{name: "TIFF", mediaType: "image/tiff", wantMediaType: "image/tiff", data: decodeRasterFixture(t, "SUkqAAgAAAAJAAABAwABAAAAAQAAAAEBAwABAAAAAQAAAAIBAwADAAAAegAAAAMBAwABAAAAAQAAAAYBAwABAAAAAgAAABEBBAABAAAAgAAAABUBAwABAAAAAwAAABYBBAABAAAAAQAAABcBBAABAAAAAwAAAAAAAAAIAAgACAAQIDA=")},
		{name: "MislabeledPNG", mediaType: "text/plain", wantMediaType: "image/png", data: encodeRasterFixture(t, "png")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := dispatchedResult("image_fixture", "call", schema.ToolOutputLimit{}, ImageResult{
				Text:      "read image",
				Data:      test.data,
				MediaType: test.mediaType,
			}, nil)
			if result.IsError {
				t.Fatalf("valid raster was rejected: %s", result.FullOutput)
			}
			if !bytes.Equal(result.ImageData, test.data) || result.ImageMediaType != test.wantMediaType {
				t.Fatalf("image result = data %d bytes, media type %q", len(result.ImageData), result.ImageMediaType)
			}
		})
	}
}

func encodeRasterFixture(t *testing.T, format string) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.RGBA{R: 0x10, G: 0x20, B: 0x30, A: 0xff})
	var data bytes.Buffer
	var err error
	switch format {
	case "png":
		err = png.Encode(&data, img)
	case "jpeg":
		err = jpeg.Encode(&data, img, nil)
	case "gif":
		err = gif.Encode(&data, img, nil)
	default:
		t.Fatalf("unsupported raster fixture format %q", format)
	}
	if err != nil {
		t.Fatalf("encode %s fixture: %v", format, err)
	}
	return data.Bytes()
}

func decodeRasterFixture(t *testing.T, encoded string) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode raster fixture: %v", err)
	}
	return data
}

// SynthesizedCallID must never reissue an id. The predecessor minted
// "call_<argHash>_<n>" from a process-scoped counter, so a resumed session
// whose first unnamed call repeated the previous process's first unnamed call's
// arguments minted the same call_<hash>_1 and collided with an id already
// recorded. A UUIDv7 payload (identifier.NewSyntheticCallID) carries no process
// state to reset, so it cannot collide across restarts. A restart cannot be
// simulated in-process; the closest cheap check is that the minter never
// repeats itself over many calls and that every id is a well-formed synthetic
// call id.
func TestSynthesizedCallID_NeverRepeatsAndValidates(t *testing.T) {
	t.Parallel()
	const n = 2000
	seen := make(map[string]struct{}, n)
	for i := range n {
		id := SynthesizedCallID()
		if err := identifier.ValidateSyntheticCallID(id); err != nil {
			t.Fatalf("SynthesizedCallID() = %q, not a valid synthetic call id: %v", id, err)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("SynthesizedCallID() repeated %q after %d calls", id, i)
		}
		seen[id] = struct{}{}
	}
}

func TestWithoutIntentParameterRemovesFromRequired(t *testing.T) {
	cases := []struct {
		name         string
		def          llm.ToolDefinition
		wantType     string
		wantRequired []string
	}{
		{
			name: "[]any required branch",
			def: llm.ToolDefinition{
				Name: "t",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"intent": map[string]any{"type": "string"},
						"foo":    map[string]any{"type": "string"},
					},
					"required": []any{"intent", "foo"},
				},
			},
			wantType:     "[]any",
			wantRequired: []string{"foo"},
		},
		{
			name: "[]string required branch",
			def: llm.ToolDefinition{
				Name: "t",
				Parameters: map[string]any{
					"type":       "object",
					"properties": map[string]any{"intent": map[string]any{"type": "string"}},
					"required":   []string{"intent", "bar"},
				},
			},
			wantType:     "[]string",
			wantRequired: []string{"bar"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := WithoutIntentParameter(tc.def)
			props, _ := got.Parameters["properties"].(map[string]any)
			if _, ok := props["intent"]; ok {
				t.Fatal("intent should be removed from properties")
			}
			switch tc.wantType {
			case "[]any":
				req, ok := got.Parameters["required"].([]any)
				if !ok {
					t.Fatalf("required should stay []any, got %T", got.Parameters["required"])
				}
				if len(req) != 1 || req[0] != tc.wantRequired[0] {
					t.Fatalf("required = %v, want %v", req, tc.wantRequired)
				}
			case "[]string":
				req, ok := got.Parameters["required"].([]string)
				if !ok {
					t.Fatalf("required should stay []string, got %T", got.Parameters["required"])
				}
				if !reflect.DeepEqual(req, tc.wantRequired) {
					t.Fatalf("required = %v, want %v", req, tc.wantRequired)
				}
			}
		})
	}
}

func TestParseImageResultFormats(t *testing.T) {
	body := base64.StdEncoding.EncodeToString([]byte("PNGDATA"))
	cases := []struct {
		name    string
		path    string
		input   string
		wantNil bool
		wantMT  string
	}{
		{name: "valid png", path: "x.png", input: "[image: a chart]\n" + body, wantNil: false, wantMT: "image/png"},
		{name: "unknown extension falls back to png", path: "x.unknownext", input: "[image: a chart]\n" + body, wantNil: false, wantMT: "image/png"},
		{name: "not an image", path: "x.png", input: "plain text output", wantNil: true},
		{name: "no newline", path: "x.png", input: "[image: no newline here", wantNil: true},
		{name: "bad base64", path: "x.png", input: "[image: bad]\n!!!not base64!!!", wantNil: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseImageResult(tc.path, tc.input)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("expected nil, got %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatal("expected non-nil ImageResult")
			}
			if string(got.Data) != "PNGDATA" {
				t.Fatalf("Data = %q, want PNGDATA", string(got.Data))
			}
			if got.MediaType != tc.wantMT {
				t.Fatalf("MediaType = %q, want %q", got.MediaType, tc.wantMT)
			}
			if got.Text != "[image: a chart]" {
				t.Fatalf("Text = %q", got.Text)
			}
		})
	}
}

func TestParseDocumentResultFormats(t *testing.T) {
	body := base64.StdEncoding.EncodeToString([]byte("PDFDATA"))
	cases := []struct {
		name    string
		path    string
		input   string
		wantNil bool
		wantMT  string
	}{
		{name: "valid pdf", path: "x.pdf", input: "[document: a report]\n" + body, wantNil: false, wantMT: "application/pdf"},
		{name: "unknown extension falls back to pdf", path: "x.noext", input: "[document: a report]\n" + body, wantNil: false, wantMT: "application/pdf"},
		{name: "not a document", path: "x.pdf", input: "plain text", wantNil: true},
		{name: "no newline", path: "x.pdf", input: "[document: no newline", wantNil: true},
		{name: "bad base64", path: "x.pdf", input: "[document: bad]\n!!!not base64!!!", wantNil: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseDocumentResult(tc.path, tc.input)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("expected nil, got %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatal("expected non-nil ImageResult")
			}
			if string(got.Data) != "PDFDATA" {
				t.Fatalf("Data = %q, want PDFDATA", string(got.Data))
			}
			if got.MediaType != tc.wantMT {
				t.Fatalf("MediaType = %q, want %q", got.MediaType, tc.wantMT)
			}
		})
	}
}

func TestRegisterRejectsInvalidNameAndMissingExecutor(t *testing.T) {
	r := NewRegistry()

	err := r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: ""},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "ok", nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "tool name") {
		t.Fatalf("expected tool-name error, got %v", err)
	}

	err = r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: "bad name"},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "ok", nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("expected invalid-name error, got %v", err)
	}

	err = r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: "no_exec", Description: "x"},
	})
	if err == nil || !strings.Contains(err.Error(), "missing executor") {
		t.Fatalf("expected missing-executor error, got %v", err)
	}
}

func TestRegisterBridgesExecuteAndAppliesDefaultLimit(t *testing.T) {
	r := NewRegistry()
	if err := r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: "apply_patch", Description: "x"},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "bridged", nil
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	got := r.Get("apply_patch")
	if got == nil {
		t.Fatal("tool not registered")
	}
	want := defaultToolLimit("apply_patch")
	if got.Limit != want {
		t.Fatalf("Limit = %+v, want %+v", got.Limit, want)
	}
	if got.Execute == nil {
		t.Fatal("Execute should be bridged from Exec")
	}
	out, err := got.Execute(context.Background(), map[string]any{})
	if err != nil {
		t.Fatalf("bridged Execute: %v", err)
	}
	if out != "bridged" {
		t.Fatalf("bridged Execute output = %v, want bridged", out)
	}
}

func TestCompileSchemaNilParametersReturnsNonNilSchema(t *testing.T) {
	s, err := compileSchema(nil)
	if err != nil {
		t.Fatalf("compileSchema(nil): %v", err)
	}
	if s == nil {
		t.Fatal("compileSchema(nil) returned nil schema")
	}
}

func TestCompileSchemaNonObjectRootErrorNamesRootType(t *testing.T) {
	_, err := compileSchema(map[string]any{"type": "string"})
	if err == nil {
		t.Fatal("compileSchema accepted a non-object root type")
	}
	if !strings.Contains(err.Error(), "root type must be") {
		t.Fatalf("compileSchema error = %q, want it to name the root type requirement", err.Error())
	}
}

type normalizeAskUserCase struct {
	name       string
	input      map[string]any
	want       map[string]any
	wantFields map[string]any
	unchanged  map[string]any
}

func TestNormalizeAskUserArgs(t *testing.T) {
	valid := []normalizeAskUserCase{
		{
			name: "batch form",
			input: map[string]any{
				"questions": []any{
					map[string]any{
						"question": "Which?",
						"options":  []any{map[string]any{"label": "A", "description": "first"}},
					},
				},
			},
			want: map[string]any{
				"questions": []any{
					map[string]any{
						"question": "Which?",
						"options":  []any{map[string]any{"label": "A", "description": "first"}},
					},
				},
			},
			unchanged: map[string]any{
				"questions": []any{
					map[string]any{
						"question": "Which?",
						"options":  []any{map[string]any{"label": "A", "description": "first"}},
					},
				},
			},
		},
		{
			name: "shorthand form",
			input: map[string]any{
				"question": "Which one?",
				"options": []any{
					map[string]any{"label": "A", "description": "first"},
					map[string]any{"label": "B", "description": "second"},
				},
				"why":           "need to know",
				"if_unanswered": "skip",
				"multi_select":  true,
				"header":        "Choose",
			},
			want: map[string]any{
				"questions": []any{
					map[string]any{
						"question": "Which one?",
						"options": []any{
							map[string]any{"label": "A", "description": "first"},
							map[string]any{"label": "B", "description": "second"},
						},
						"why":           "need to know",
						"if_unanswered": "skip",
						"multi_select":  true,
						"header":        "Choose",
					},
				},
			},
			unchanged: map[string]any{
				"question": "Which one?",
				"options": []any{
					map[string]any{"label": "A", "description": "first"},
					map[string]any{"label": "B", "description": "second"},
				},
				"why":           "need to know",
				"if_unanswered": "skip",
				"multi_select":  true,
				"header":        "Choose",
			},
		},
		{
			name: "minimal shorthand drops empty optionals",
			input: map[string]any{
				"question":      "q",
				"options":       []any{},
				"why":           "",
				"if_unanswered": "",
				"multi_select":  false,
				"header":        "",
			},
			want: map[string]any{
				"questions": []any{
					map[string]any{"question": "q", "options": []any{}},
				},
			},
			unchanged: map[string]any{
				"question":      "q",
				"options":       []any{},
				"why":           "",
				"if_unanswered": "",
				"multi_select":  false,
				"header":        "",
			},
		},
		{
			name: "shorthand preserves extra top-level keys",
			input: map[string]any{
				"question":    "Which?",
				"options":     []any{map[string]any{"label": "A", "description": "first"}},
				"intent":      "clarify option choice",
				"extra_field": "preserved",
			},
			wantFields: map[string]any{
				"intent":      "clarify option choice",
				"extra_field": "preserved",
			},
		},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			out, err := NormalizeAskUserArgs(tc.input)
			if err != nil {
				t.Fatalf("NormalizeAskUserArgs: %v", err)
			}
			if tc.want != nil && !reflect.DeepEqual(out, tc.want) {
				t.Fatalf("normalized to %#v, want %#v", out, tc.want)
			}
			for field, want := range tc.wantFields {
				if out[field] != want {
					t.Fatalf("out[%s] = %v, want %q", field, out[field], want)
				}
			}
			if tc.unchanged != nil && !reflect.DeepEqual(tc.input, tc.unchanged) {
				t.Fatalf("normalization mutated input: got %#v, want original %#v", tc.input, tc.unchanged)
			}
		})
	}

	invalid := []struct {
		name string
		args map[string]any
		want string
	}{
		{
			name: "both forms",
			args: map[string]any{"questions": []any{}, "question": "q"},
			want: "both 'questions' and 'question'",
		},
		{
			name: "shorthand without options",
			args: map[string]any{"question": "q"},
			want: "'options' is required",
		},
		{
			name: "neither form",
			args: map[string]any{},
			want: "'questions' is required",
		},
		{
			name: "options without question",
			args: map[string]any{"options": []any{map[string]any{"label": "A"}}},
			want: "'questions' is required",
		},
		{
			name: "batch plus top-level options",
			args: map[string]any{"questions": []any{}, "options": []any{}},
			want: "'questions' is required",
		},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeAskUserArgs(tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("NormalizeAskUserArgs() = (%#v, %v), want nil and error containing %q", got, err, tc.want)
			}
			if got != nil {
				t.Fatalf("invalid arguments returned %#v, want nil", got)
			}
		})
	}
}
