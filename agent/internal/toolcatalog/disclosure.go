package toolcatalog

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"iter"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

const schemaKeySeparator = "\x00"

// schemaKeyForItem identifies one exact rendered definition. The canonical
// name keeps lookups for different tools distinct; the digest covers the
// provider-facing name, description, and parameters the model receives.
func schemaKeyForItem(canonical string, item []byte) string {
	sum := sha256.Sum256(item)
	return canonical + schemaKeySeparator + hex.EncodeToString(sum[:])
}

func schemaKeyName(key string) string {
	name, _, _ := strings.Cut(key, schemaKeySeparator)
	return name
}

func latestSchemaKeyForName(keys []string, canonical string) (string, bool) {
	for _, key := range slices.Backward(keys) {
		if schemaKeyName(key) == canonical {
			return key, true
		}
	}
	return "", false
}

// Only the latest disclosure of the same tool counts. A newer revision
// supersedes any earlier match, even when the live definition reverts.
func schemaKeyVisibleOrPending(canonical, key string, pending iter.Seq[[]string], history []schema.Turn) bool {
	for keys := range pending {
		if queued, ok := latestSchemaKeyForName(keys, canonical); ok {
			return queued == key
		}
	}
	for i := range slices.Backward(history) {
		parts := history[i].Message.Content
		for j := range slices.Backward(parts) {
			if keys := parts[j].SchemaDisclosureKeys; keys != nil {
				if visible, ok := latestSchemaKeyForName(*keys, canonical); ok {
					return visible == key
				}
			}
		}
	}
	return false
}

// MissingSchema returns the rendered item and key if the live deferred
// definition needs delivery. Pending entries arrive newest first, ahead
// of the retained history.
func MissingSchema(canonical string, def llm.ToolDefinition, pending iter.Seq[[]string], history []schema.Turn) (string, string) {
	item := EncodeLiveToolSchema(def)
	key := schemaKeyForItem(canonical, []byte(item))
	if item == "" || schemaKeyVisibleOrPending(canonical, key, pending, history) {
		return "", ""
	}
	return item, key
}

// completeSchemaItems reads the array at its start, stopping at a clipped
// item without crediting it as a delivery.
func completeSchemaItems(array string) []json.RawMessage {
	if !strings.HasPrefix(array, "[") {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(array))
	_, _ = dec.Token()
	var out []json.RawMessage
	for dec.More() {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			break
		}
		out = append(out, raw)
	}
	return out
}

// NoticeSchemaItems returns complete items in producer order. Only notices
// with keys from their producer reach this parser.
func NoticeSchemaItems(text, heading string) []json.RawMessage {
	var items []json.RawMessage
	for _, block := range strings.Split(text, heading)[1:] {
		items = append(items, completeSchemaItems(block)...)
	}
	return items
}

// SearchDisclosureKeys identifies complete deferred schemas in a rendered
// tool_search result by their delivered bytes, not the current definition.
func (a Advertisement) SearchDisclosureKeys(output string, nameMap map[string]string) []string {
	var keys []string
	for _, raw := range completeSchemaItems(output) {
		var def struct{ Name string }
		if json.Unmarshal(raw, &def) != nil || def.Name == "" {
			continue
		}
		canonical := CanonicalName(def.Name, nameMap)
		if _, ok := a.DeferredDefinition(canonical); !ok {
			continue
		}
		keys = append(keys, schemaKeyForItem(canonical, raw))
	}
	return keys
}

// DeferredToolsInHistory returns deferred tools in first-seen order. Keyed
// disclosures keep tools visible across folds even after the call is gone
// or when a starter kit or tool_search disclosed a tool never called.
func (a Advertisement) DeferredToolsInHistory(history []schema.Turn, nameMap map[string]string) []string {
	seen := make(map[string]bool)
	var names []string
	record := func(canonical string) {
		if canonical == "" || seen[canonical] {
			return
		}
		if _, ok := a.DeferredDefinition(canonical); !ok {
			return
		}
		seen[canonical] = true
		names = append(names, canonical)
	}
	for _, turn := range history {
		for _, part := range turn.Message.Content {
			// A live round records the call before dispatch, and the fold
			// cutoff preserves the call with its result.
			if part.Kind == llm.ContentToolCall && part.ToolCall != nil {
				record(CanonicalName(part.ToolCall.Name, nameMap))
			}
			if part.SchemaDisclosureKeys != nil {
				for _, key := range *part.SchemaDisclosureKeys {
					record(schemaKeyName(key))
				}
			}
		}
	}
	return names
}
