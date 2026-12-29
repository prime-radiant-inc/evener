package transcriptview

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/tool/wirenames"
)

// parseArgs decodes tool-call arguments into a map, or nil on any error.
func parseArgs(args json.RawMessage) map[string]any {
	if len(args) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(args, &m); err != nil {
		return nil
	}
	return m
}

// scalarString renders a JSON scalar (string/number/bool) as a string. It
// returns "" for objects, arrays, and null so callers never dump structured
// payloads (e.g. file contents) into a summary.
func scalarString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return formatNumber(x)
	case json.Number:
		return x.String()
	default:
		return ""
	}
}

// formatNumber renders a JSON number without a trailing ".0" for integers.
func formatNumber(f float64) string {
	if f == float64(int64(f)) {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// extractRenderedEditOps decodes a stored edit_file call's edit operations from
// canonical edits[] or falls back to historical top-level fields.
func extractRenderedEditOps(m map[string]any) []execenv.FileEdit {
	if raw, hasEdits := m["edits"]; hasEdits {
		items, ok := raw.([]any)
		if !ok || len(items) == 0 {
			return nil
		}
		ops := make([]execenv.FileEdit, 0, len(items))
		for _, item := range items {
			obj, ok := item.(map[string]any)
			if !ok {
				return nil
			}
			oldStr, okOld := obj["old_string"].(string)
			newStr, okNew := obj["new_string"].(string)
			if !okOld || !okNew {
				return nil
			}
			replaceAll, _ := obj["replace_all"].(bool)
			ops = append(ops, execenv.FileEdit{OldString: oldStr, NewString: newStr, ReplaceAll: replaceAll})
		}
		return ops
	}
	return []execenv.FileEdit{{
		OldString:  scalarString(m["old_string"]),
		NewString:  scalarString(m["new_string"]),
		ReplaceAll: scalarString(m["replace_all"]) == "true",
	}}
}

// editFileSummary renders the single-edit summary or the batch aggregate.
func editFileSummary(path string, edits []execenv.FileEdit) string {
	if len(edits) == 0 {
		return path
	}
	if len(edits) == 1 {
		s := fmt.Sprintf("%s (replace %d→%d chars", path, len(edits[0].OldString), len(edits[0].NewString))
		if edits[0].ReplaceAll {
			s += ", all"
		}
		return s + ")"
	}
	oldChars, newChars := 0, 0
	for _, edit := range edits {
		oldChars += len(edit.OldString)
		newChars += len(edit.NewString)
	}
	return fmt.Sprintf("%s (%d edits, replace %d→%d chars)", path, len(edits), oldChars, newChars)
}

// toolInputSummary returns a one-line, bounded summary of a tool call's input
// per the known-tool list in spec §Tool Call Condensation. It never emits full
// file contents or full edit strings. Unknown tools fall back to up to three
// safe scalar arguments.
func toolInputSummary(name string, args json.RawMessage) string {
	m := parseArgs(args)
	// Non-object JSON (rejected-call raw bytes, or valid non-object args)
	// falls through to a bounded raw rendering instead of an empty summary.
	if m == nil && len(args) > 0 {
		return runetrim.OneLine(runetrim.TruncRunes(string(args), 120))
	}
	get := func(key string) string {
		if m == nil {
			return ""
		}
		if v, ok := m[key]; ok {
			return scalarString(v)
		}
		return ""
	}

	canonical := wirenames.Canonical(name)
	var summary string
	switch canonical {
	case "shell":
		summary = runetrim.TruncRunes(get("command"), 120)

	case "read_file":
		s := get("file_path")
		var rangeParts []string
		if offset, ok := m["offset"]; ok {
			rangeParts = append(rangeParts, "offset "+scalarString(offset))
		}
		if limit, ok := m["limit"]; ok {
			rangeParts = append(rangeParts, "limit "+scalarString(limit))
		}
		if len(rangeParts) > 0 {
			s += " (" + strings.Join(rangeParts, ", ") + ")"
		}
		summary = s

	case "write_file":
		path := get("file_path")
		content := get("content")
		if _, hasContent := m["content"]; !hasContent {
			content = get("contents")
		}
		summary = fmt.Sprintf("%s (%d bytes)", path, len(content))

	case "edit_file":
		summary = editFileSummary(get("file_path"), extractRenderedEditOps(m))

	case "grep":
		summary = joinSummary(quoteIfSet(get("pattern")), pathSegment(get("path")))

	case "glob":
		summary = joinSummary(quoteIfSet(get("pattern")), pathSegment(get("path")))

	case "web_fetch":
		summary = joinSummary(hostOf(get("url")), quoteIfSet(get("question")))

	case "web_search":
		summary = quoteIfSet(get("query"))

	case "delegate":
		// Older transcripts carry the brief under the retired task key;
		// display only, invocation validation stays prompt-only.
		brief := get("prompt")
		if brief == "" {
			brief = get("task")
		}
		parts := []string{runetrim.TruncRunes(brief, 80)}
		if at := get("agent_type"); at != "" {
			parts = append(parts, "type="+at)
		}
		if mw := get("max_wait_ms"); mw != "" && mw != "0" {
			parts = append(parts, "max_wait_ms="+mw)
		}
		summary = joinSummary(parts...)

	case "job_send_message":
		summary = joinSummary(get("target"), quoteIfSet(runetrim.TruncRunes(get("message"), 80)))

	case "delegate_send":
		// Older transcripts carry the payload under the contents alias or the
		// retired message key; display only, invocation validation stays prompt-only.
		payload := get("content")
		if payload == "" {
			payload = get("contents")
		}
		if payload == "" {
			payload = get("message")
		}
		summary = joinSummary(get("to"), quoteIfSet(runetrim.TruncRunes(payload, 80)))

	case "use_skill":
		summary = joinSummary(get("skill_name"), get("doc"))

	default:
		return unknownToolSummary(m)
	}
	if summary == "" && name != canonical && len(m) > 0 {
		return unknownToolSummary(m)
	}
	return summary
}

// unknownToolSummary lists up to three scalar arguments of an unknown tool, in
// sorted key order for determinism. Object/array/null values are skipped.
func unknownToolSummary(m map[string]any) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var parts []string
	for _, k := range keys {
		s := scalarString(m[k])
		if s == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%s", k, runetrim.TruncRunes(s, 60)))
		if len(parts) == 3 {
			break
		}
	}
	return joinSummary(parts...)
}

// joinSummary joins non-empty segments with " ".
func joinSummary(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " ")
}

// pathSegment formats an optional path argument as "in <path>".
func pathSegment(path string) string {
	if path == "" {
		return ""
	}
	return "in " + path
}

// quoteIfSet wraps a non-empty string in backticks.
func quoteIfSet(s string) string {
	if s == "" {
		return ""
	}
	return "`" + s + "`"
}

// hostOf returns the host of a URL, falling back to the raw string if it does
// not parse. Per spec web_fetch summarizes host, not the full URL.
func hostOf(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	return u.Host
}
