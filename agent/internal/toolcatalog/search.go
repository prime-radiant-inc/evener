package toolcatalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/llm"
)

const (
	// DeferredSchemaNoticeHeading introduces automatic deferred-tool schema notices.
	DeferredSchemaNoticeHeading = "Deferred tool schemas (call these tools directly by name):\n"

	// DelegateStarterKitLead introduces a boot notice whose items include the
	// starter kit. It names no specific tool category — sessions differ in
	// which kit tools exist, so the notice's items carry the specifics.
	DelegateStarterKitLead = "Preloaded ahead of your next call: the deferred tools your input names, plus the delegate starter kit."

	// DelegateRevivalLead introduces a preseed notice whose items are only the
	// tools the input named: the kit's schemas are already retained from the
	// first preseed, so claiming them again would misdescribe the notice.
	DelegateRevivalLead = "Preloaded ahead of your next call: the deferred tools your input names."

	// FoldedSchemaRedisclosureLead introduces the post-fold re-disclosure notice:
	// the fold removed the earlier teaching, the tools remain callable.
	FoldedSchemaRedisclosureLead = "Compaction folded away the schemas this session had already shown for tools you used; they are still available — call them directly by name:"
)

// DelegateStarterKitTools are disclosed to every delegate child before its
// first turn so a cold start avoids tool_search round trips for common context
// and status-note tools.
var DelegateStarterKitTools = []string{"memory_read", "memory_search", "notes_agent_set"}

// SkillDeferredToolGroups maps skill names to the deferred tools disclosed
// alongside them.
var SkillDeferredToolGroups = map[string][]string{
	skill.RunningJobsSkillName:        {"job_watch", "job_status", "job_stop", "job_list"},
	skill.UsingWorktreesSkillName:     {"manage_worktree"},
	skill.ReadingTranscriptsSkillName: {"read_transcript", "find_session_transcripts"},
	"doctoring-evener":                {"doctor_evener"},
	skill.GardeningMemorySkillName:    {"memory_read", "memory_write", "memory_edit", "memory_delete", "memory_search"},
}

// SearchSnapshot is the immutable, lock-free snapshot passed to SearchDeferred
// so tool_search never holds Session.mu while encoding or fitting JSON schemas.
type SearchSnapshot struct {
	Advert       Advertisement
	NameMap      map[string]string
	MCPInRunCode bool
	MaxChars     int
	MaxLines     int
}

// SearchHost supplies a lock-free SearchSnapshot to the tool_search handler.
// Implementations own their own locking.
type SearchHost interface {
	SearchSnapshot() SearchSnapshot
}

// RegisterSearch registers tool_search backed by host.
func RegisterSearch(reg *tool.Registry, register func(*tool.Registry, tool.RegisteredTool) error, host SearchHost) error {
	return register(reg, tool.RegisteredTool{
		Definition: tool.DefToolSearch(),
		ReadOnly:   true,
		Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return SearchDeferred(host.SearchSnapshot(), args), nil
		},
	})
}

// MergePreloadTools returns saved plus any additional non-empty tool names from
// extra, deduplicated while preserving order.
func MergePreloadTools(saved, extra []string) []string {
	merged := make([]string, 0, len(saved)+len(extra))
	seen := make(map[string]bool, len(saved)+len(extra))
	for _, list := range [][]string{saved, extra} {
		for _, raw := range list {
			name := strings.TrimSpace(raw)
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			merged = append(merged, name)
		}
	}
	return merged
}

// FormatDeferredToolItemsWithLead wraps serialized deferred-tool schema items
// in a system notification block.
func FormatDeferredToolItemsWithLead(leadNote string, items []string) string {
	if len(items) == 0 {
		return ""
	}
	body := DeferredSchemaNoticeHeading + "[" + strings.Join(items, ",") + "]"
	if leadNote != "" {
		body = leadNote + "\n" + body
	}
	return sysmsg.Notification(body)
}

// MentionedDeferredTools returns the canonical names of deferred tools in
// advert that appear as whole words in text, sorted deterministically.
func MentionedDeferredTools(advert Advertisement, text string) []string {
	if !advert.HasDeferredTools() || strings.TrimSpace(text) == "" {
		return nil
	}
	deferred := make(map[string]bool, len(advert.DeferredFull))
	for name := range advert.DeferredFull {
		deferred[name] = true
	}
	// The brief can be kilobytes and the catalog is a handful of names, so
	// test each token against the small set instead of materializing the
	// brief's vocabulary.
	var mentioned []string
	for _, token := range strings.FieldsFunc(text, func(r rune) bool {
		return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if deferred[token] {
			delete(deferred, token) // a name appears once however often it is named
			mentioned = append(mentioned, token)
		}
	}
	slices.Sort(mentioned)
	return mentioned
}

func withinToolSearchLimits(s string, maxChars, maxLines int) bool {
	if maxChars > 0 && utf8.RuneCountInString(s) > maxChars {
		return false
	}
	if maxLines > 0 && strings.Count(s, "\n")+1 > maxLines {
		return false
	}
	return true
}

func fitToolSearchOutput(matched []llm.ToolDefinition, suffixLines []string, maxChars, maxLines int) string {
	items := make([]string, len(matched))
	for i, td := range matched {
		items[i] = EncodeLiveToolSchema(td)
	}
	appendSuffixes := func(base string) string {
		out := base
		for _, line := range suffixLines {
			if cand := out + "\n" + line; withinToolSearchLimits(cand, maxChars, maxLines) {
				out = cand
			}
		}
		return out
	}
	if base := "[" + strings.Join(items, ",") + "]"; withinToolSearchLimits(base, maxChars, maxLines) {
		return appendSuffixes(base)
	}
	const omittedPrefix = "\nOmitted due to output limit (look up in a smaller follow-up call): "
	canAddOmittedLine := maxLines <= 0 || maxLines >= 2
	var chosenJSON, omittedWire []string
	for i, td := range matched {
		candOut := "[" + strings.Join(append(slices.Clone(chosenJSON), items[i]), ",") + "]"
		if canAddOmittedLine {
			candOmitted := slices.Clone(omittedWire)
			for _, rem := range matched[i+1:] {
				candOmitted = append(candOmitted, rem.Name)
			}
			if len(candOmitted) > 0 {
				candOut += omittedPrefix + strings.Join(candOmitted, ", ")
			}
		}
		if withinToolSearchLimits(candOut, maxChars, maxLines) {
			chosenJSON = append(chosenJSON, items[i])
		} else {
			omittedWire = append(omittedWire, td.Name)
		}
	}
	if len(chosenJSON) == 0 {
		msg := "Omitted due to output limit: " + strings.Join(omittedWire, ", ")
		if maxChars > 0 {
			msg = fmt.Sprintf("Omitted due to output limit (%d chars): %s", maxChars, strings.Join(omittedWire, ", "))
		}
		return appendSuffixes(msg)
	}
	out := "[" + strings.Join(chosenJSON, ",") + "]"
	if len(omittedWire) > 0 {
		if cand := out + omittedPrefix + strings.Join(omittedWire, ", "); withinToolSearchLimits(cand, maxChars, maxLines) {
			out = cand
		}
	}
	return appendSuffixes(out)
}

func parseToolSearchNames(args map[string]any) []string {
	raw, ok := args["names"]
	if !ok || raw == nil {
		return nil
	}
	var out []string
	switch v := raw.(type) {
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
	case []string:
		for _, s := range v {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

// SearchDeferred executes one tool_search lookup against an immutable snapshot.
func SearchDeferred(snap SearchSnapshot, args map[string]any) tool.StateResult {
	reqNames := parseToolSearchNames(args)
	query := strings.TrimSpace(tool.StringArg(args, "query"))

	if !snap.Advert.HasDeferredTools() {
		return tool.StateResult{Output: "No deferred tools are registered in this session."}
	}

	type deferredEntry struct {
		canonical string
		wire      string
		def       llm.ToolDefinition
	}
	entries := make([]deferredEntry, 0, len(snap.Advert.DeferredFull))
	for canonical, def := range snap.Advert.DeferredFull {
		entries = append(entries, deferredEntry{
			canonical: canonical,
			wire:      def.Name,
			def:       def,
		})
	}
	slices.SortFunc(entries, func(a, b deferredEntry) int {
		return strings.Compare(a.wire, b.wire)
	})

	// List all deferred tools with 1-line summaries when query is omitted or "all" and no names are given.
	if len(reqNames) == 0 && (query == "" || strings.EqualFold(query, "all")) {
		var b strings.Builder
		b.WriteString("Deferred tools (call directly by name, or pass names=[...] to tool_search for full schemas):\n")
		for _, e := range entries {
			firstLine, _, _ := strings.Cut(strings.TrimSpace(e.def.Description), "\n")
			fmt.Fprintf(&b, "- %s: %s\n", e.wire, firstLine)
		}
		return tool.StateResult{Output: strings.TrimSpace(b.String())}
	}

	var matched []llm.ToolDefinition
	seenMatched := make(map[string]bool)
	addMatch := func(canonical string, def llm.ToolDefinition) {
		if seenMatched[canonical] {
			return
		}
		seenMatched[canonical] = true
		matched = append(matched, def)
	}

	var alreadyPreloaded []string
	var unknown []string
	for _, raw := range reqNames {
		canonical := CanonicalName(raw, snap.NameMap)
		if def, ok := snap.Advert.DeferredDefinition(canonical); ok {
			addMatch(canonical, def)
			continue
		}
		if visible, ok := snap.Advert.PreloadedWireName(canonical, snap.NameMap); ok {
			if !slices.Contains(alreadyPreloaded, visible) {
				alreadyPreloaded = append(alreadyPreloaded, visible)
			}
			continue
		}
		if !slices.Contains(unknown, raw) {
			unknown = append(unknown, raw)
		}
	}

	if query != "" && !strings.EqualFold(query, "all") {
		qLower := strings.ToLower(query)
		tokens := strings.Fields(qLower)
		matchAll := func(haystack string) bool {
			if strings.Contains(haystack, qLower) {
				return true
			}
			if len(tokens) <= 1 {
				return false
			}
			for _, tok := range tokens {
				if !strings.Contains(haystack, tok) {
					return false
				}
			}
			return true
		}
		queryMatched := 0
		for _, e := range entries {
			haystack := strings.ToLower(e.wire + " " + e.canonical + " " + e.def.Description)
			if matchAll(haystack) {
				addMatch(e.canonical, e.def)
				queryMatched++
			}
		}
		if queryMatched == 0 && len(tokens) > 1 {
			for _, e := range entries {
				haystack := strings.ToLower(e.wire + " " + e.canonical + " " + e.def.Description)
				for _, tok := range tokens {
					if strings.Contains(haystack, tok) {
						addMatch(e.canonical, e.def)
						break
					}
				}
			}
		}
	}

	visibleNames := make([]string, len(entries))
	for i, e := range entries {
		visibleNames[i] = e.wire
	}

	mcpHint := ""
	if snap.MCPInRunCode {
		mcpHint = " MCP server tools live inside run_code: call await tools.search(query) or tools.list() inside run_code."
	}

	if len(matched) == 0 {
		if len(unknown) > 0 {
			return tool.StateResult{
				Output:  fmt.Sprintf("tool_search: unknown tool(s) %s (available deferred tools: %s).%s", strings.Join(unknown, ", "), strings.Join(visibleNames, ", "), mcpHint),
				IsError: true,
			}
		}
		if len(alreadyPreloaded) > 0 {
			return tool.StateResult{
				Output: "Already preloaded in full (call directly): " + strings.Join(alreadyPreloaded, ", "),
			}
		}
		return tool.StateResult{
			Output: fmt.Sprintf("No deferred tools matched %q. Available deferred tools: %s.%s", query, strings.Join(visibleNames, ", "), mcpHint),
		}
	}

	var suffixLines []string
	if len(alreadyPreloaded) > 0 {
		suffixLines = append(suffixLines, "Already preloaded in full (call directly): "+strings.Join(alreadyPreloaded, ", "))
	}
	if len(unknown) > 0 {
		suffixLines = append(suffixLines, fmt.Sprintf("Unknown tool(s): %s (available deferred tools: %s)", strings.Join(unknown, ", "), strings.Join(visibleNames, ", ")))
	}
	output := fitToolSearchOutput(matched, suffixLines, snap.MaxChars, snap.MaxLines)
	return tool.StateResult{Output: output}
}
