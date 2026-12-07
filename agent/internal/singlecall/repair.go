package singlecall

import (
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/internal/runetrim"
)

const (
	simpleSchemaMaxStringLength = 280
	simpleSchemaMaxObjectFields = 3
	maxRepairPrevReplyBytes     = 16 << 10
)

// IsSimpleOutputSchema reports whether schema describes a small, fixed-shape
// classification or scalar extraction output (bare enum, boolean, integer,
// number, short bounded string <= 280 chars, or a flat object of 1..3 such
// scalar fields) suitable for automatic fast-tier model routing.
func IsSimpleOutputSchema(schema map[string]any) bool {
	if len(schema) == 0 || hasSchemaCombinators(schema) {
		return false
	}
	if isSimplePrimitiveSchema(schema) {
		return true
	}
	typ, _ := schema["type"].(string)
	if typ != "object" {
		return false
	}
	if _, hasPattern := schema["patternProperties"]; hasPattern {
		return false
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok || len(props) == 0 || len(props) > simpleSchemaMaxObjectFields {
		return false
	}
	for _, rawProp := range props {
		propSchema, ok := rawProp.(map[string]any)
		if !ok || !isSimplePrimitiveSchema(propSchema) {
			return false
		}
	}
	return true
}

func hasSchemaCombinators(schema map[string]any) bool {
	for _, key := range []string{"$ref", "oneOf", "anyOf", "allOf", "not"} {
		if _, exists := schema[key]; exists {
			return true
		}
	}
	return false
}

func isSimplePrimitiveSchema(schema map[string]any) bool {
	if len(schema) == 0 || hasSchemaCombinators(schema) {
		return false
	}
	if rawEnum, ok := schema["enum"].([]any); ok && len(rawEnum) > 0 {
		for _, v := range rawEnum {
			switch v.(type) {
			case string, bool, float64, int, int64, nil:
			default:
				return false
			}
		}
		return true
	}
	typ, _ := schema["type"].(string)
	switch typ {
	case "boolean", "integer", "number":
		return true
	case "string":
		maxLen, ok := schemaNumericInt(schema["maxLength"])
		return ok && maxLen > 0 && maxLen <= simpleSchemaMaxStringLength
	default:
		return false
	}
}

func schemaNumericInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}

// coerceLosslessToSchema applies narrow, lossless formatting normalizations
// (trimmed/case-folded unambiguous enum matches, "true"/"false" booleans, and
// numeric strings such as "$1,234.50" or "7") without ever clipping ranges or
// dropping unknown fields. The caller always re-validates the returned value
// against the compiled JSON Schema.
func coerceLosslessToSchema(val any, schema map[string]any) (any, bool) {
	if len(schema) == 0 {
		return val, false
	}
	if rawEnum, ok := schema["enum"].([]any); ok && len(rawEnum) > 0 {
		if s, isStr := val.(string); isStr {
			if matched, ok := matchEnumString(s, rawEnum); ok && matched != s {
				return matched, true
			}
		}
		return val, false
	}

	typ, _ := schema["type"].(string)
	switch typ {
	case "boolean":
		if s, ok := val.(string); ok {
			switch strings.ToLower(strings.TrimSpace(s)) {
			case "true":
				return true, true
			case "false":
				return false, true
			}
		}
	case "number", "integer":
		if s, ok := val.(string); ok {
			if n, ok := parseLosslessNumber(s, typ == "integer"); ok {
				return n, true
			}
		}
	case "object":
		m, ok := val.(map[string]any)
		if !ok {
			return val, false
		}
		props, ok := schema["properties"].(map[string]any)
		if !ok {
			return val, false
		}
		var cloned map[string]any
		changed := false
		for k, propRaw := range props {
			propSchema, ok := propRaw.(map[string]any)
			if !ok {
				continue
			}
			cur, exists := m[k]
			if !exists {
				continue
			}
			next, c := coerceLosslessToSchema(cur, propSchema)
			if !c {
				continue
			}
			if !changed {
				cloned = maps.Clone(m)
				changed = true
			}
			cloned[k] = next
		}
		if changed {
			return cloned, true
		}
	case "array":
		arr, ok := val.([]any)
		if !ok {
			return val, false
		}
		itemSchema, ok := schema["items"].(map[string]any)
		if !ok {
			return val, false
		}
		var cloned []any
		changed := false
		for i, item := range arr {
			next, c := coerceLosslessToSchema(item, itemSchema)
			if !c {
				continue
			}
			if !changed {
				cloned = slices.Clone(arr)
				changed = true
			}
			cloned[i] = next
		}
		if changed {
			return cloned, true
		}
	}
	return val, false
}

func matchEnumString(raw string, enumVals []any) (string, bool) {
	norm := strings.TrimSpace(raw)
	norm = strings.TrimRight(norm, ".")
	norm = strings.TrimSpace(norm)
	if norm == "" {
		return "", false
	}
	var match string
	matches := 0
	for _, ev := range enumVals {
		es, ok := ev.(string)
		if !ok {
			continue
		}
		if es == raw {
			return es, true
		}
		if strings.EqualFold(es, norm) {
			match = es
			matches++
		}
	}
	if matches == 1 {
		return match, true
	}
	return "", false
}

func parseLosslessNumber(raw string, requireInteger bool) (float64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	neg := false
	switch {
	case strings.HasPrefix(s, "-$"):
		neg = true
		s = strings.TrimSpace(s[2:])
	case strings.HasPrefix(s, "+$"):
		s = strings.TrimSpace(s[2:])
	case strings.HasPrefix(s, "$"):
		s = strings.TrimSpace(s[1:])
	}
	if strings.Contains(s, ",") {
		// Accept commas only as valid 3-digit English thousands groups on the
		// integer part (e.g. "1,234" or "12,345,678.50"), never European decimals
		// like "1,5" or malformed "1,2,3".
		intPart := s
		suffix := ""
		if idx := strings.IndexAny(s, ".eE"); idx >= 0 {
			intPart = s[:idx]
			suffix = s[idx:]
			if strings.Contains(suffix, ",") {
				return 0, false
			}
		}
		signPrefix := ""
		if strings.HasPrefix(intPart, "+") || strings.HasPrefix(intPart, "-") {
			signPrefix = intPart[:1]
			intPart = intPart[1:]
		}
		groups := strings.Split(intPart, ",")
		if len(groups) < 2 || len(groups[0]) < 1 || len(groups[0]) > 3 || !isASCIIDigits(groups[0]) || groups[0][0] == '0' {
			return 0, false
		}
		for _, g := range groups[1:] {
			if len(g) != 3 || !isASCIIDigits(g) {
				return 0, false
			}
		}
		s = signPrefix + strings.Join(groups, "") + suffix
	}
	if neg {
		s = "-" + s
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	if requireInteger && math.Trunc(n) != n {
		return 0, false
	}
	return n, true
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func clipRepairReply(s string) string {
	if len(s) <= maxRepairPrevReplyBytes {
		return s
	}
	return runetrim.Cut(s, maxRepairPrevReplyBytes) + "\n...[truncated]"
}
