package singlecall

import (
	"encoding/json"
	"testing"
	"unicode/utf8"
)

// FuzzValidateResponseJSON exercises the singlecall structured-output decode,
// fence-stripping, schema compilation, lossless coercion, and repair clipping
// paths against arbitrary schema and response inputs.
func FuzzValidateResponseJSON(f *testing.F) {
	f.Add(
		[]byte(`{"type":"object","required":["ok","count","label"],"additionalProperties":false,"properties":{"ok":{"type":"boolean"},"count":{"type":"integer"},"label":{"type":"string","enum":["low","high"]}}}`),
		[]byte("```json\n{\"ok\":\"true\",\"count\":\"$1,234\",\"label\":\" HIGH. \"}\n```"),
	)
	f.Add(
		[]byte(`{"type":"number"}`),
		[]byte(`"-$12,345.50"`),
	)
	f.Add(
		[]byte(`{"type":"object","properties":{"items":{"type":"array","items":{"type":"integer"}}}}`),
		[]byte(`{"items":["1","2,000","3"]}`),
	)
	f.Add(
		[]byte(`{"$ref":"https://example.com/evil.json"}`),
		[]byte(`{}`),
	)
	f.Add(
		[]byte(`{"type":"string","maxLength":32}`),
		[]byte("not json at all"),
	)

	f.Fuzz(func(t *testing.T, schemaJSON, responseBytes []byte) {
		rawText := string(responseBytes)

		clipped := clipRepairReply(rawText)
		if utf8.ValidString(rawText) && !utf8.ValidString(clipped) {
			t.Fatalf("clipRepairReply produced invalid UTF-8 from valid input")
		}
		if len(clipped) > maxRepairPrevReplyBytes+len("\n...[truncated]") {
			t.Fatalf("clipRepairReply exceeded bound: %d bytes", len(clipped))
		}

		if stripped := stripSingleJSONFence(rawText); len(stripped) > len(rawText) {
			t.Fatalf("stripSingleJSONFence grew input from %d to %d bytes", len(rawText), len(stripped))
		}

		var schema map[string]any
		if err := json.Unmarshal(schemaJSON, &schema); err != nil || schema == nil {
			return
		}
		_ = IsSimpleOutputSchema(schema)

		compiled, wire, err := compileSchema(schema)
		if err != nil {
			return
		}
		if compiled == nil || wire == nil {
			t.Fatalf("compileSchema succeeded with nil compiled=%v wire=%v", compiled == nil, wire == nil)
		}

		val, err := validateResponseJSON(rawText, compiled, wire)
		if err != nil {
			return
		}
		if err := compiled.Validate(val); err != nil {
			t.Fatalf("validateResponseJSON returned value failing compiled.Validate: %v", err)
		}
		if coerced, changed := coerceLosslessToSchema(val, wire); changed {
			if err := compiled.Validate(coerced); err != nil {
				t.Fatalf("re-coercing valid value broke schema validation: %v", err)
			}
		}
	})
}
