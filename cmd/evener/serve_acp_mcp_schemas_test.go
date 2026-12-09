//go:build unix

package main

import (
	"encoding/json"
	"slices"
	"testing"
)

// The ten surface tools each advertise a typed input schema naming the
// argument fields its handler reads, with the field types it decodes. A bare
// {"type": "object"} tells a client nothing about the arguments, so this pin
// holds every tool to the contract its handler enforces:
//
//	notes_read       {}
//	notes_agent_set  {"note": string}
//	urls_add         {"url": string, "label": string}
//	urls_remove      {"id": string}
//	task_list        {"add": array, "update": array}
//	memory_read      {"file_path": string, "offset": integer, "limit": integer, "scope": string}
//	memory_search    {"pattern": string, "path": string, "glob_filter": string,
//	                  "case_insensitive": boolean, "max_results": integer,
//	                  "context_lines": integer, "output_mode": string, "scope": string}
//	memory_write     {"file_path": string, "when": string, "body": string, "scope": string}
//	memory_edit      {"file_path": string, "edits": array, "scope": string}
//	memory_delete    {"file_path": string, "scope": string}
//
// memory_read stays text-only: the surface never takes vision_prompt or pages.
// task_list never takes reasoning_effort, because an ACP worker has no
// provider profiles to choose an override for. Both omissions are pinned
// beside the shapes, not instead of them.

// acpMCPSchemaExpectation is one tool's argument contract: every property its
// handler reads and the JSON type each property carries. The property set is
// not exhaustive by type alone (an extra property would still be refused at
// the handler), so the test also pins the forbidden names and the required
// list's shape.
type acpMCPSchemaExpectation struct {
	properties map[string]string
	required   []string
	forbidden  []string
}

var acpMCPSchemaExpectations = map[string]acpMCPSchemaExpectation{
	"notes_read": {properties: map[string]string{}},
	"notes_agent_set": {
		properties: map[string]string{
			"note": "string",
		},
		required: []string{"note"},
	},
	"urls_add": {properties: map[string]string{
		"url":   "string",
		"label": "string",
	}},
	"urls_remove": {properties: map[string]string{
		"id": "string",
	}},
	"task_list": {properties: map[string]string{
		"add":    "array",
		"update": "array",
	}, forbidden: []string{"reasoning_effort"}},
	"memory_read": {properties: map[string]string{
		"file_path": "string",
		"offset":    "integer",
		"limit":     "integer",
		"scope":     "string",
	}, forbidden: []string{"vision_prompt", "pages"}},
	"memory_search": {properties: map[string]string{
		"pattern":          "string",
		"path":             "string",
		"glob_filter":      "string",
		"case_insensitive": "boolean",
		"max_results":      "integer",
		"context_lines":    "integer",
		"output_mode":      "string",
		"scope":            "string",
	}},
	"memory_write": {
		properties: map[string]string{
			"file_path": "string",
			"when":      "string",
			"body":      "string",
			"scope":     "string",
		},
		required: []string{"file_path", "when", "body", "scope"},
	},
	"memory_edit": {properties: map[string]string{
		"file_path": "string",
		"edits":     "array",
		"scope":     "string",
	}},
	"memory_delete": {properties: map[string]string{
		"file_path": "string",
		"scope":     "string",
	}},
}

// TestServeACPMCPToolsAdvertiseTypedArgumentSchemas pins each of the ten
// advertised tools to a typed input schema: an object whose expected argument
// properties carry their decoded JSON types, whose required names all exist as
// properties, and whose handler-refused names stay absent.
func TestServeACPMCPToolsAdvertiseTypedArgumentSchemas(t *testing.T) {
	_, _, _, session := bootMCPSurface(t, "mcp-task-surface")

	raw, class, code := session.call(5, "tools/list", map[string]any{}, mcpHelperCallWait)
	if class != mcpReplyResult {
		t.Fatalf("tools/list outcome = %q with code %d, want a result", class, code)
	}
	var listed struct {
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"inputSchema"` //nolint:tagliatelle // the MCP tools/list wire key is camelCase
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("tools/list is not a tool list: %v", err)
	}
	schemas := make(map[string]json.RawMessage, len(listed.Tools))
	for _, tool := range listed.Tools {
		schemas[tool.Name] = tool.InputSchema
	}
	for _, name := range mcpHelperToolNames {
		t.Run(name, func(t *testing.T) {
			schema, ok := schemas[name]
			if !ok {
				t.Fatalf("tools/list advertises no %s input schema", name)
			}
			requireTypedArgumentSchema(t, name, schema, acpMCPSchemaExpectations[name])
		})
	}
}

// requireTypedArgumentSchema pins one tool's schema shape.
func requireTypedArgumentSchema(t *testing.T, name string, schema json.RawMessage, want acpMCPSchemaExpectation) {
	t.Helper()
	fields := objectFields(t, name+" input schema", schema)
	if got := schemaType(t, name+" input schema type", fields["type"]); got != "object" {
		t.Fatalf("%s input schema type = %q, want object", name, got)
	}
	properties := objectFields(t, name+" input schema properties", fields["properties"])
	for property, wantType := range want.properties {
		raw, ok := properties[property]
		if !ok {
			t.Fatalf("%s input schema has no %q property, want the handler's argument fields", name, property)
		}
		propertyFields := objectFields(t, name+" input schema property "+property, raw)
		if got := schemaType(t, name+" input schema property "+property+" type", propertyFields["type"]); got != wantType {
			t.Fatalf("%s input schema property %q type = %q, want %q", name, property, got, wantType)
		}
	}
	for _, forbidden := range want.forbidden {
		if _, ok := properties[forbidden]; ok {
			t.Fatalf("%s input schema carries a %q property, want it omitted", name, forbidden)
		}
		if _, ok := fields[forbidden]; ok {
			t.Fatalf("%s input schema carries a top-level %q entry, want it omitted", name, forbidden)
		}
	}
	var required []string
	if rawRequired, ok := fields["required"]; ok {
		if err := json.Unmarshal(rawRequired, &required); err != nil {
			t.Fatalf("%s input schema required is not a string list: %v", name, err)
		}
		for _, property := range required {
			if _, ok := properties[property]; !ok {
				t.Fatalf("%s input schema requires %q, which is not one of its properties", name, property)
			}
		}
	}
	for _, wantReq := range want.required {
		if !slices.Contains(required, wantReq) {
			t.Fatalf("%s input schema required = %v, want %q required", name, required, wantReq)
		}
	}
}

// objectFields decodes one JSON object level, failing on a non-object.
func objectFields(t *testing.T, label string, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	if len(raw) == 0 || string(raw) == "null" {
		t.Fatalf("%s is absent", label)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("%s is not an object: %v", label, err)
	}
	return fields
}

// schemaType decodes one schema keyword that should name a JSON type.
func schemaType(t *testing.T, label string, raw json.RawMessage) string {
	t.Helper()
	if len(raw) == 0 {
		t.Fatalf("%s is absent", label)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err == nil {
		return value
	}
	// A schema type may be a union (task_list's update depends_on is
	// ["array", "null"]); report the first member rather than failing the
	// shape on a union.
	var values []string
	if err := json.Unmarshal(raw, &values); err != nil || len(values) == 0 {
		t.Fatalf("%s is neither a type string nor a non-empty type list: %s", label, raw)
	}
	return values[0]
}

// TestServeACPMCPTaskListSchemaOmitsReasoningEffortAtEveryLevel pins the
// deeper omission the flat shape test cannot reach: the reasoning_effort
// override is absent from both nested task_list item schemas, because the ACP
// worker has no provider profiles.
func TestServeACPMCPTaskListSchemaOmitsReasoningEffortAtEveryLevel(t *testing.T) {
	_, _, _, session := bootMCPSurface(t, "mcp-task-surface")

	raw, class, code := session.call(5, "tools/list", map[string]any{}, mcpHelperCallWait)
	if class != mcpReplyResult {
		t.Fatalf("tools/list outcome = %q with code %d, want a result", class, code)
	}
	var listed struct {
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"inputSchema"` //nolint:tagliatelle // the MCP tools/list wire key is camelCase
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("tools/list is not a tool list: %v", err)
	}
	var schema json.RawMessage
	for _, tool := range listed.Tools {
		if tool.Name == "task_list" {
			schema = tool.InputSchema
		}
	}
	if len(schema) == 0 {
		t.Fatalf("tools/list advertises no task_list input schema")
	}
	fields := objectFields(t, "task_list input schema", schema)
	properties := objectFields(t, "task_list input schema properties", fields["properties"])
	for _, collection := range []string{"add", "update"} {
		rawCollection, ok := properties[collection]
		if !ok {
			t.Fatalf("task_list schema has no %q array, want the mutation fields", collection)
		}
		collectionFields := objectFields(t, "task_list "+collection+" schema", rawCollection)
		items := objectFields(t, "task_list "+collection+" items", collectionFields["items"])
		itemProperties := objectFields(t, "task_list "+collection+" items properties", items["properties"])
		if _, ok := itemProperties["reasoning_effort"]; ok {
			t.Fatalf("task_list %s items carry a reasoning_effort property, want it omitted", collection)
		}
	}
}
