package responses

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/internal/openaichat"
	"primeradiant.com/evener/llm/registry"
)

func TestToResponsesResponseFormat_NegotiateStrictAndFallback(t *testing.T) {
	t.Parallel()

	t.Run("strict expressible schema emits strict true with StrictifyJSONSchema copy", func(t *testing.T) {
		t.Parallel()
		schema := map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"zeta":  map[string]any{"const": "fixed"},
				"alpha": map[string]any{"type": "string"},
			},
			"required": []any{"zeta", "alpha"},
		}
		req := userReq("hi")
		req.ResponseFormat = &llm.ResponseFormat{
			Type:            "json_schema",
			JSONSchema:      schema,
			NegotiateStrict: true,
		}
		res := resolved(func(c *registry.Caps) { c.StructuredOutput = new(true) })
		body := build(t, req, res)
		if gotInst, _ := body["instructions"].(string); gotInst != "be terse" {
			t.Fatalf("expected original instructions unchanged on native json_schema, got %q", gotInst)
		}
		text, ok := body["text"].(map[string]any)
		if !ok {
			t.Fatalf("body[text] = %T, want map[string]any", body["text"])
		}
		m, ok := text["format"].(map[string]any)
		if !ok {
			t.Fatalf("text.format = %T, want map[string]any", text["format"])
		}
		if m["type"] != "json_schema" || m["name"] != "output" || m["strict"] != true {
			t.Fatalf("text.format = %#v, want json_schema strict=true", m)
		}
		wireSchema, ok := m["schema"].(map[string]any)
		if !ok {
			t.Fatalf("schema = %T, want map[string]any", m["schema"])
		}
		if wireSchema["additionalProperties"] != false {
			t.Fatalf("additionalProperties = %#v, want false", wireSchema["additionalProperties"])
		}
		if !reflect.DeepEqual(wireSchema["required"], []string{"alpha", "zeta"}) {
			t.Fatalf("required = %#v, want sorted [alpha zeta]", wireSchema["required"])
		}
		wireProps := wireSchema["properties"].(map[string]any)
		if wireProps["zeta"].(map[string]any)["type"] != "string" {
			t.Fatalf("StrictifyJSONSchema must supply derived type on copy: %#v", wireProps["zeta"])
		}
		origProps := schema["properties"].(map[string]any)
		if _, mutated := origProps["zeta"].(map[string]any)["type"]; mutated {
			t.Fatalf("NegotiateStrict mutated caller schema in place: %#v", schema)
		}
	})

	t.Run("closed empty object emits strict true with properties and required injected", func(t *testing.T) {
		t.Parallel()
		schema := map[string]any{
			"type":                 "object",
			"additionalProperties": false,
		}
		format, _, err := toResponsesResponseFormat(llm.ResponseFormat{
			Type:            "json_schema",
			JSONSchema:      schema,
			NegotiateStrict: true,
		}, true)
		if err != nil {
			t.Fatalf("toResponsesResponseFormat returned error: %v", err)
		}
		m := format.(map[string]any)
		if m["strict"] != true {
			t.Fatalf("strict = %#v, want true", m["strict"])
		}
		wireSchema := m["schema"].(map[string]any)
		if wireSchema["additionalProperties"] != false {
			t.Fatalf("additionalProperties = %#v, want false", wireSchema["additionalProperties"])
		}
		if _, hasProps := wireSchema["properties"]; !hasProps {
			t.Fatalf("StrictifyJSONSchema must populate properties: %#v", wireSchema)
		}
		if _, hasReq := wireSchema["required"]; !hasReq {
			t.Fatalf("StrictifyJSONSchema must populate required: %#v", wireSchema)
		}
	})

	t.Run("optional property not in required emits strict false with original schema", func(t *testing.T) {
		t.Parallel()
		schema := map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"required_field": map[string]any{"type": "string"},
				"optional_field": map[string]any{"type": "integer"},
			},
			"required": []string{"required_field"},
		}
		req := userReq("hi")
		req.ResponseFormat = &llm.ResponseFormat{
			Type:            "json_schema",
			JSONSchema:      schema,
			Strict:          true,
			NegotiateStrict: true,
		}
		res := resolved(func(c *registry.Caps) { c.StructuredOutput = new(true) })
		body := build(t, req, res)
		if gotInst, _ := body["instructions"].(string); gotInst != "be terse" {
			t.Fatalf("expected original instructions unchanged on native json_schema, got %q", gotInst)
		}
		text := body["text"].(map[string]any)
		m := text["format"].(map[string]any)
		if m["type"] != "json_schema" || m["strict"] != false {
			t.Fatalf("text.format = %#v, want json_schema strict=false", m)
		}
		if !reflect.DeepEqual(m["schema"], schema) {
			t.Fatalf("non-strict fallback must preserve original schema: got %#v, want %#v", m["schema"], schema)
		}
	})

	t.Run("structured false object root downgrades to json_object with schema instruction", func(t *testing.T) {
		t.Parallel()
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"sentinel_field_r2": map[string]any{"type": "string"},
			},
			"required": []string{"sentinel_field_r2"},
		}
		format, instr, err := toResponsesResponseFormat(llm.ResponseFormat{
			Type:            "json_schema",
			JSONSchema:      schema,
			NegotiateStrict: true,
		}, false)
		if err != nil {
			t.Fatalf("toResponsesResponseFormat returned error: %v", err)
		}
		m := format.(map[string]any)
		if m["type"] != "json_object" {
			t.Fatalf("format = %#v, want json_object", m)
		}
		if instr == "" || !strings.Contains(instr, "sentinel_field_r2") {
			t.Fatalf("schema instruction missing schema payload: %q", instr)
		}
		if len(instr) > 16*1024 {
			t.Fatalf("schema instruction len = %d, exceeds 16 KiB", len(instr))
		}

		// Verify buildBody injects instruction into top-level instructions.
		req := userReq("hi")
		req.ResponseFormat = &llm.ResponseFormat{
			Type:            "json_schema",
			JSONSchema:      schema,
			NegotiateStrict: true,
		}
		body := build(t, req, resolved(func(c *registry.Caps) { c.StructuredOutput = new(false) }))
		gotInstr, _ := body["instructions"].(string)
		if !strings.HasPrefix(gotInstr, "be terse\n\n") || !strings.Contains(gotInstr, "sentinel_field_r2") {
			t.Fatalf("instructions = %q, want caller prefix plus schema instruction", gotInstr)
		}
		gotFmt := body["text"].(map[string]any)["format"].(map[string]any)
		if gotFmt["type"] != "json_object" {
			t.Fatalf("text.format = %#v, want json_object", gotFmt)
		}

		// Verify Codex Lite places the augmented instructions in the developer input item.
		liteBody := build(t, req, resolved(func(c *registry.Caps) {
			codexLiteCaps(c)
			c.StructuredOutput = new(false)
		}))
		if liteBody["instructions"] != "" {
			t.Fatalf("lite instructions = %#v, want empty string", liteBody["instructions"])
		}
		devItem := liteBody["input"].([]any)[1].(map[string]any)
		devText := devItem["content"].([]any)[0].(map[string]any)["text"].(string)
		if !strings.HasPrefix(devText, "be terse\n\n") || !strings.Contains(devText, "sentinel_field_r2") {
			t.Fatalf("lite developer message = %q, want caller prefix plus schema instruction", devText)
		}
	})

	t.Run("structured false object root caps oversized schema instruction at 16 KiB", func(t *testing.T) {
		t.Parallel()
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"big": map[string]any{
					"type":        "string",
					"description": strings.Repeat("é", 12000),
				},
			},
		}
		_, instr, err := toResponsesResponseFormat(llm.ResponseFormat{
			Type:            "json_schema",
			JSONSchema:      schema,
			NegotiateStrict: true,
		}, false)
		if err != nil {
			t.Fatalf("toResponsesResponseFormat returned error: %v", err)
		}
		if len(instr) > 16*1024 {
			t.Fatalf("schema instruction len = %d, want <= 16384", len(instr))
		}
		if !utf8.ValidString(instr) {
			t.Fatal("truncated schema instruction is not valid UTF-8")
		}
	})

	t.Run("structured false array root returns ConfigurationError before dispatch", func(t *testing.T) {
		t.Parallel()
		arraySchema := map[string]any{
			"type":  "array",
			"items": map[string]any{"type": "string"},
		}
		_, _, err := toResponsesResponseFormat(llm.ResponseFormat{
			Type:            "json_schema",
			JSONSchema:      arraySchema,
			NegotiateStrict: true,
		}, false)
		if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
			t.Fatalf("err = %T (%v), want *llm.ConfigurationError", err, err)
		}

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		req := userReq("hi")
		req.ResponseFormat = &llm.ResponseFormat{
			Type:            "json_schema",
			JSONSchema:      arraySchema,
			NegotiateStrict: true,
		}
		res := liveRes(srv, func(c *registry.Caps) { c.StructuredOutput = new(false) })
		_, err = (&Protocol{Client: srv.Client()}).Complete(context.Background(), req, res)
		cfgErr, ok := errors.AsType[*llm.ConfigurationError](err)
		if !ok {
			t.Fatalf("Complete err = %T (%v), want *llm.ConfigurationError", err, err)
		}
		if cfgErr.Provider() != res.Instance {
			t.Fatalf("ConfigurationError.Provider() = %q, want %q", cfgErr.Provider(), res.Instance)
		}
		if hits.Load() != 0 {
			t.Fatalf("HTTP hits = %d, want 0 (must fail before dispatch)", hits.Load())
		}
	})

	t.Run("structured false preserves legacy fallback without NegotiateStrict and accepts local ref object root", func(t *testing.T) {
		t.Parallel()
		refObjSchema := map[string]any{
			"$ref": "#/$defs/Answer",
			"$defs": map[string]any{
				"Answer": map[string]any{
					"type":       "object",
					"properties": map[string]any{"sentinel_resp_ref": map[string]any{"type": "string"}},
				},
			},
		}
		fmtObj, instr, err := toResponsesResponseFormat(llm.ResponseFormat{
			Type:       "json_schema",
			JSONSchema: refObjSchema,
		}, false)
		fmtMap, _ := fmtObj.(map[string]any)
		if err != nil || fmtMap["type"] != "json_object" || instr != "" {
			t.Fatalf("legacy fallback = (%#v, %q, %v), want (json_object, empty instr, nil)", fmtObj, instr, err)
		}

		fmtObj, instr, err = toResponsesResponseFormat(llm.ResponseFormat{
			Type:            "json_schema",
			JSONSchema:      refObjSchema,
			NegotiateStrict: true,
		}, false)
		fmtMap, _ = fmtObj.(map[string]any)
		if err != nil || fmtMap["type"] != "json_object" || !strings.Contains(instr, "sentinel_resp_ref") {
			t.Fatalf("negotiated ref object fallback = (%#v, %q, %v), want (json_object, schema instr, nil)", fmtObj, instr, err)
		}

		_, _, err = toResponsesResponseFormat(llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: map[string]any{
				"$ref": "#/$defs/Label",
				"$defs": map[string]any{
					"Label": map[string]any{"type": "string"},
				},
			},
			NegotiateStrict: true,
		}, false)
		if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
			t.Fatalf("local $ref to string err = %T (%v), want *llm.ConfigurationError", err, err)
		}
	})

	t.Run("structured false classifies typed const/enum by JSON encoding and checks anyOf branches", func(t *testing.T) {
		t.Parallel()

		// Typed map[string]string const encodes as a JSON object -> allowed.
		fmtObj, instr, err := toResponsesResponseFormat(llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: map[string]any{
				"const": map[string]string{"status": "ok"},
			},
			NegotiateStrict: true,
		}, false)
		fmtMap, _ := fmtObj.(map[string]any)
		if err != nil || fmtMap["type"] != "json_object" || !strings.Contains(instr, `"status":"ok"`) {
			t.Fatalf("typed map const = (%#v, %q, %v), want json_object with bounded instruction", fmtObj, instr, err)
		}

		// Typed slice enum containing an object -> allowed.
		fmtObj, instr, err = toResponsesResponseFormat(llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: map[string]any{
				"enum": []map[string]string{{"kind": "a"}},
			},
			NegotiateStrict: true,
		}, false)
		fmtMap, _ = fmtObj.(map[string]any)
		if err != nil || fmtMap["type"] != "json_object" || !strings.Contains(instr, `"kind":"a"`) {
			t.Fatalf("typed slice enum = (%#v, %q, %v), want json_object with bounded instruction", fmtObj, instr, err)
		}

		// anyOf with only string and array branches excludes objects -> rejected before dispatch.
		_, _, err = toResponsesResponseFormat(llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: map[string]any{
				"anyOf": []map[string]any{
					{"type": "string"},
					{"type": "array", "items": map[string]any{"type": "string"}},
				},
			},
			NegotiateStrict: true,
		}, false)
		if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
			t.Fatalf("anyOf string|array err = %T (%v), want *llm.ConfigurationError", err, err)
		}

		// anyOf containing an object branch -> allowed.
		fmtObj, instr, err = toResponsesResponseFormat(llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: map[string]any{
				"anyOf": []any{
					map[string]any{"type": "string"},
					map[string]any{"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}},
				},
			},
			NegotiateStrict: true,
		}, false)
		fmtMap, _ = fmtObj.(map[string]any)
		if err != nil || fmtMap["type"] != "json_object" || !strings.Contains(instr, `"ok"`) {
			t.Fatalf("anyOf string|object = (%#v, %q, %v), want json_object with bounded instruction", fmtObj, instr, err)
		}

		// json.RawMessage encoding "object" -> allowed; encoding "string" -> rejected.
		fmtObj, instr, err = toResponsesResponseFormat(llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: map[string]any{
				"type":       json.RawMessage(`"object"`),
				"properties": map[string]any{"raw_ok": map[string]any{"type": "boolean"}},
			},
			NegotiateStrict: true,
		}, false)
		fmtMap, _ = fmtObj.(map[string]any)
		if err != nil || fmtMap["type"] != "json_object" || !strings.Contains(instr, `"raw_ok"`) {
			t.Fatalf("json.RawMessage object type = (%#v, %q, %v), want json_object with bounded instruction", fmtObj, instr, err)
		}
		_, _, err = toResponsesResponseFormat(llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: map[string]any{
				"type": json.RawMessage(`"string"`),
			},
			NegotiateStrict: true,
		}, false)
		if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
			t.Fatalf("json.RawMessage string type err = %T (%v), want *llm.ConfigurationError", err, err)
		}

		// oneOf with only string and array excludes objects -> rejected; with object branch -> allowed.
		_, _, err = toResponsesResponseFormat(llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: map[string]any{
				"oneOf": []map[string]any{
					{"type": "string"},
					{"type": "array", "items": map[string]any{"type": "string"}},
				},
			},
			NegotiateStrict: true,
		}, false)
		if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
			t.Fatalf("oneOf string|array err = %T (%v), want *llm.ConfigurationError", err, err)
		}
		fmtObj, instr, err = toResponsesResponseFormat(llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: map[string]any{
				"oneOf": []map[string]any{
					{"type": "string"},
					{"type": "object", "properties": map[string]any{"oneof_ok": map[string]any{"type": "boolean"}}},
				},
			},
			NegotiateStrict: true,
		}, false)
		fmtMap, _ = fmtObj.(map[string]any)
		if err != nil || fmtMap["type"] != "json_object" || !strings.Contains(instr, `"oneof_ok"`) {
			t.Fatalf("oneOf string|object = (%#v, %q, %v), want json_object with bounded instruction", fmtObj, instr, err)
		}

		// allOf with a non-object branch excludes objects -> rejected.
		_, _, err = toResponsesResponseFormat(llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: map[string]any{
				"allOf": []map[string]any{
					{"type": "object"},
					{"type": "string"},
				},
			},
			NegotiateStrict: true,
		}, false)
		if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
			t.Fatalf("allOf object&string err = %T (%v), want *llm.ConfigurationError", err, err)
		}
	})

	t.Run("BuildBody rejects cyclic Go response schema with provider-attributed ErrCyclicSchema", func(t *testing.T) {
		t.Parallel()
		cyclic := map[string]any{"type": "object"}
		cyclic["properties"] = map[string]any{"self": cyclic}
		req := userReq("hi")
		req.ResponseFormat = &llm.ResponseFormat{
			Type:            "json_schema",
			JSONSchema:      cyclic,
			NegotiateStrict: true,
		}
		res := resolved(func(c *registry.Caps) { c.StructuredOutput = new(true) })
		body, err := (&Protocol{}).BuildBody(llm.ShapeRequest(req, res), res)
		if body != nil {
			t.Fatalf("expected nil body on cyclic schema, got %#v", body)
		}
		cfgErr, ok := errors.AsType[*llm.ConfigurationError](err)
		if !ok || !errors.Is(err, openaichat.ErrCyclicSchema) || cfgErr.Provider() != res.Instance {
			t.Fatalf("BuildBody cyclic err = %T (%v) provider=%q, want *llm.ConfigurationError wrapping ErrCyclicSchema for %q", err, err, cfgErr.Provider(), res.Instance)
		}
	})
}
