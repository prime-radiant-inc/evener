package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

const (
	// MaxUntrustedSchemaBytes bounds caller- or model-supplied JSON schemas.
	MaxUntrustedSchemaBytes = 64 << 10
	// MaxUntrustedSchemaDepth bounds JSON container nesting in untrusted schemas.
	MaxUntrustedSchemaDepth = 16
	// MaxRegistrySchemaBytes matches tool.MaxToolArgumentBytes so large valid
	// MCP or plugin tool schemas compile while still rejecting unbounded blobs.
	MaxRegistrySchemaBytes = 2 << 20
)

var (
	// ErrExternalSchemaRef reports that a JSON Schema tried to load an external
	// resource URL (file://, http://, https://, or any unregistered URI).
	ErrExternalSchemaRef = errors.New("external JSON schema references are disallowed")
	// ErrSchemaTooLarge reports that a JSON Schema exceeded its byte limit.
	ErrSchemaTooLarge = errors.New("JSON schema exceeds maximum byte size")
	// ErrSchemaTooDeep reports that an untrusted JSON Schema exceeded its nesting depth limit.
	ErrSchemaTooDeep = errors.New("JSON schema exceeds maximum nesting depth")
)

// NewClosedSchemaCompiler returns a Draft 2020-12 jsonschema compiler whose
// LoadURL hook rejects every external URL scheme (including file://, http://,
// and https://). Local in-document references (#/$defs/...) and the library's
// embedded standard meta-schemas continue to resolve without external I/O.
func NewClosedSchemaCompiler() *jsonschema.Compiler {
	c := jsonschema.NewCompiler()
	c.Draft = jsonschema.Draft2020
	c.LoadURL = func(rawURL string) (io.ReadCloser, error) {
		return nil, fmt.Errorf("%w: %s", ErrExternalSchemaRef, rawURL)
	}
	return c
}

func validateUntrustedJSONSchemaBounds(raw []byte) error {
	if len(raw) > MaxUntrustedSchemaBytes {
		return fmt.Errorf("%w: %d bytes exceeds %d", ErrSchemaTooLarge, len(raw), MaxUntrustedSchemaBytes)
	}
	if !WithinJSONDepth(raw, MaxUntrustedSchemaDepth) {
		return fmt.Errorf("%w: depth exceeds %d", ErrSchemaTooDeep, MaxUntrustedSchemaDepth)
	}
	return nil
}

func validateRegistryJSONSchemaBounds(raw []byte) error {
	if len(raw) > MaxRegistrySchemaBytes {
		return fmt.Errorf("%w: %d bytes exceeds %d", ErrSchemaTooLarge, len(raw), MaxRegistrySchemaBytes)
	}
	return nil
}

// CompileUntrustedJSONSchema validates untrusted size and depth bounds and
// compiles raw with a closed Draft 2020-12 compiler.
func CompileUntrustedJSONSchema(uri string, raw []byte) (*jsonschema.Schema, error) {
	if err := validateUntrustedJSONSchemaBounds(raw); err != nil {
		return nil, err
	}
	return compileClosedJSONSchema(uri, raw)
}

// CompileRegistryJSONSchema validates the registry byte cap and compiles raw
// with a closed Draft 2020-12 compiler.
func CompileRegistryJSONSchema(uri string, raw []byte) (*jsonschema.Schema, error) {
	if err := validateRegistryJSONSchemaBounds(raw); err != nil {
		return nil, err
	}
	return compileClosedJSONSchema(uri, raw)
}

func compileClosedJSONSchema(uri string, raw []byte) (schema *jsonschema.Schema, err error) {
	defer func() {
		if r := recover(); r != nil {
			schema = nil
			err = fmt.Errorf("schema compilation panicked: %v", r)
		}
	}()

	c := NewClosedSchemaCompiler()
	if err := c.AddResource(uri, bytes.NewReader(raw)); err != nil {
		return nil, err
	}
	return c.Compile(uri)
}

// WithinJSONDepth reports whether raw's JSON object and array nesting stays
// within maxDepth without decoding values. Callers still rely on a JSON
// decoder or schema compiler for full syntax validation; this pass only
// rejects an otherwise bounded input that exceeds the structural depth cap.
func WithinJSONDepth(raw []byte, maxDepth int) bool {
	depth := 0
	inString := false
	escaped := false
	for _, b := range raw {
		switch b {
		case '\\':
			if inString {
				escaped = !escaped
			}
			continue
		case '"':
			if !escaped {
				inString = !inString
			}
			escaped = false
			continue
		default:
			escaped = false
		}
		if inString {
			continue
		}
		switch b {
		case '{', '[':
			depth++
			if depth > maxDepth {
				return false
			}
		case '}', ']':
			depth--
		}
	}
	return true
}

// SchemaAllowsObjectRoot reports whether a JSON object can satisfy schema at
// its root. Routes whose structured-output fallback downgrades json_schema to
// json_object share this predicate with singlecall so both agree on which
// schemas require prompt-only instructions instead of json_object mode.
//
// A $ref inside a cycle is assumed true while its own target is walked, and a
// ref evaluated under that assumption can record true before the assumption
// is disproved. A false answer is always sound, because assumptions only
// widen answers toward true. Each walk therefore starts from the refs earlier
// walks proved false, and the walks repeat until no new ref is proved false;
// then every recorded answer is consistent with every other.
func SchemaAllowsObjectRoot(schema map[string]any) bool {
	provedFalse := map[string]bool{}
	for {
		refResults := map[string]bool{}
		for ref := range provedFalse {
			refResults[ref] = false
		}
		allowed := schemaNodeAllowsObjectRoot(schema, schema, refResults)
		proved := false
		for ref, refAllowed := range refResults {
			if !refAllowed && !provedFalse[ref] {
				provedFalse[ref] = true
				proved = true
			}
		}
		if !proved {
			return allowed
		}
	}
}

// schemaNodeAllowsObjectRoot walks cur with refResults holding each local
// $ref's answer for this walk, so a def reached by many paths is evaluated
// once. A ref is recorded as true before its target is walked, so a cycle back
// to it adds no constraint.
func schemaNodeAllowsObjectRoot(root, cur map[string]any, refResults map[string]bool) bool {
	if cur == nil {
		return true
	}
	if rawType, exists := cur["type"]; exists {
		if !schemaTypeAllowsObject(rawType) {
			return false
		}
	}
	if constVal, exists := cur["const"]; exists {
		decoded, ok := decodeSchemaJSONValue(constVal)
		if !ok {
			return false
		}
		if _, isObj := decoded.(map[string]any); !isObj {
			return false
		}
	}
	if rawEnum, exists := cur["enum"]; exists {
		if members, ok := decodeSchemaJSONArray(rawEnum); ok && len(members) > 0 {
			if !slices.ContainsFunc(members, func(v any) bool { _, isObj := v.(map[string]any); return isObj }) {
				return false
			}
		}
	}
	for _, unionKey := range []string{"anyOf", "oneOf"} {
		if rawUnion, exists := cur[unionKey]; exists {
			if branches, ok := decodeSchemaBranches(rawUnion); ok && len(branches) > 0 {
				if !slices.ContainsFunc(branches, func(b map[string]any) bool {
					return schemaNodeAllowsObjectRoot(root, b, refResults)
				}) {
					return false
				}
			}
		}
	}
	if rawAllOf, exists := cur["allOf"]; exists {
		if branches, ok := decodeSchemaBranches(rawAllOf); ok {
			for _, b := range branches {
				if !schemaNodeAllowsObjectRoot(root, b, refResults) {
					return false
				}
			}
		}
	}
	if ref, ok := cur["$ref"].(string); ok && strings.HasPrefix(ref, "#/") {
		allowed, seen := refResults[ref]
		if !seen {
			refResults[ref] = true
			allowed = true
			if target := resolveLocalSchemaJSONPointer(root, ref); target != nil {
				allowed = schemaNodeAllowsObjectRoot(root, target, refResults)
			}
			refResults[ref] = allowed
		}
		if !allowed {
			return false
		}
	}
	return true
}

func schemaTypeAllowsObject(raw any) bool {
	decoded, ok := decodeSchemaJSONValue(raw)
	if !ok {
		return false
	}
	switch t := decoded.(type) {
	case string:
		return t == "object"
	case []any:
		return slices.Contains(t, any("object"))
	default:
		return false
	}
}

func decodeSchemaJSONValue(value any) (any, bool) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	var decoded any
	dec := json.NewDecoder(bytes.NewReader(encoded))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		return nil, false
	}
	return decoded, true
}

func decodeSchemaJSONArray(raw any) ([]any, bool) {
	if raw == nil {
		return nil, false
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, false
	}
	var decoded []any
	dec := json.NewDecoder(bytes.NewReader(encoded))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		return nil, false
	}
	return decoded, true
}

func decodeSchemaBranches(raw any) ([]map[string]any, bool) {
	switch list := raw.(type) {
	case []any:
		out := make([]map[string]any, 0, len(list))
		for _, item := range list {
			branch, ok := item.(map[string]any)
			if !ok || branch == nil {
				return nil, false
			}
			out = append(out, branch)
		}
		return out, true
	case []map[string]any:
		for _, branch := range list {
			if branch == nil {
				return nil, false
			}
		}
		return list, true
	default:
		return nil, false
	}
}

func resolveLocalSchemaJSONPointer(root map[string]any, ref string) map[string]any {
	if !strings.HasPrefix(ref, "#/") {
		return nil
	}
	var cur any = root
	for part := range strings.SplitSeq(ref[2:], "/") {
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		next, exists := m[part]
		if !exists {
			return nil
		}
		cur = next
	}
	target, _ := cur.(map[string]any)
	return target
}
