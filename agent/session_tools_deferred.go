package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/llm"
)

func (s *Session) resultToolOwnsToolSearch() bool {
	return s != nil && s.resultToolName() == "tool_search"
}

func (s *Session) ensureToolSearchRegisteredLocked() bool {
	if s == nil || s.reg == nil || s.resultToolOwnsToolSearch() {
		return false
	}
	if slices.Contains(s.cfg.spawn.deniedToolNames, "tool_search") {
		s.reg.Remove("tool_search")
		return false
	}
	if s.reg.Get("tool_search") != nil {
		return true
	}
	register := s.reg.Register
	if s.cfg.testOnly.registerTool != nil {
		register = func(rt tool.RegisteredTool) error {
			return s.cfg.testOnly.registerTool(s.reg, rt)
		}
	}
	if err := register(tool.RegisteredTool{
		Definition: tool.DefToolSearch(),
		ReadOnly:   true,
		Exec:       s.execToolSearch,
	}); err != nil {
		return false
	}
	if lim, ok := s.cfg.ToolOutputLimits["tool_search"]; ok {
		s.reg.OverrideLimits(map[string]schema.ToolOutputLimit{"tool_search": lim})
	}
	return s.reg.Get("tool_search") != nil
}

// mergePreloadTools returns saved plus any additional non-empty tool names from
// extra, deduplicated while preserving order.
func mergePreloadTools(saved, extra []string) []string {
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

func (s *Session) isDeferredTool(canonicalName string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isDeferredToolLocked(canonicalName)
}

// deferredToolDefinitionLocked returns the live provider-facing schema for an
// advertised deferred tool stub. Caller holds s.mu.
func (s *Session) deferredToolDefinitionLocked(name string) (llm.ToolDefinition, bool) {
	if s == nil {
		return llm.ToolDefinition{}, false
	}
	return s.toolAdvert.deferredDefinition(name)
}

// advertisedPreloadedToolNameLocked reports the provider-visible wire name of an
// advertised preloaded tool in the advertised list. Caller holds s.mu.
func (s *Session) advertisedPreloadedToolNameLocked(canonical string, nameMap map[string]string) (string, bool) {
	if _, deferred := s.toolAdvert.deferredDefinition(canonical); deferred {
		return "", false
	}
	for _, td := range s.toolAdvert.advertised {
		if canonicalToolName(td.Name, nameMap) == canonical {
			return td.Name, true
		}
	}
	return "", false
}

// wireDeferredToolDef renders a deferred tool's full schema in its
// provider-visible wire form with the required intent parameter, matching
// preloaded work tools.
func wireDeferredToolDef(td llm.ToolDefinition, nameMap map[string]string) llm.ToolDefinition {
	wired := tool.WithIntentParameterRequired(td)
	wired.Name = providerToolName(wired.Name, nameMap)
	return wired
}

type liveToolSchema struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

func encodeLiveToolSchema(td llm.ToolDefinition) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(liveToolSchema{Name: td.Name, Description: td.Description, Parameters: td.Parameters}); err != nil {
		return ""
	}
	return strings.TrimSpace(buf.String())
}

func (s *Session) toolSearchOutputLimitsLocked() (maxChars, maxLines int) {
	if rt := s.reg.Get("tool_search"); rt != nil {
		return rt.Limit.MaxChars, rt.Limit.MaxLines
	}
	lim := s.cfg.ToolOutputLimits["tool_search"]
	return lim.MaxChars, lim.MaxLines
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
		items[i] = encodeLiveToolSchema(td)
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

func (s *Session) execToolSearch(_ context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
	reqNames := parseToolSearchNames(args)
	query := strings.TrimSpace(tool.StringArg(args, "query"))

	s.mu.Lock()
	defer s.mu.Unlock()

	nameMap := s.toolNameMap()
	if !s.toolAdvert.hasDeferredTools() {
		return tool.StateResult{Output: "No deferred tools are registered in this session."}, nil
	}

	type deferredEntry struct {
		canonical string
		wire      string
		def       llm.ToolDefinition
	}
	entries := make([]deferredEntry, 0, len(s.toolAdvert.deferredFull))
	for canonical, def := range s.toolAdvert.deferredFull {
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
		return tool.StateResult{Output: strings.TrimSpace(b.String())}, nil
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
		canonical := canonicalToolName(raw, nameMap)
		if def, ok := s.deferredToolDefinitionLocked(canonical); ok {
			addMatch(canonical, def)
			continue
		}
		if visible, ok := s.advertisedPreloadedToolNameLocked(canonical, nameMap); ok {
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
	if s.partitionsMCPIntoRunCodeForDefs(s.toolAdvert.advertised, nameMap) {
		mcpHint = " MCP server tools live inside run_code: call await tools.search(query) or tools.list() inside run_code."
	}

	if len(matched) == 0 {
		if len(unknown) > 0 {
			return tool.StateResult{
				Output:  fmt.Sprintf("tool_search: unknown tool(s) %s (available deferred tools: %s).%s", strings.Join(unknown, ", "), strings.Join(visibleNames, ", "), mcpHint),
				IsError: true,
			}, nil
		}
		if len(alreadyPreloaded) > 0 {
			return tool.StateResult{
				Output: "Already preloaded in full (call directly): " + strings.Join(alreadyPreloaded, ", "),
			}, nil
		}
		return tool.StateResult{
			Output: fmt.Sprintf("No deferred tools matched %q. Available deferred tools: %s.%s", query, strings.Join(visibleNames, ", "), mcpHint),
		}, nil
	}

	var suffixLines []string
	if len(alreadyPreloaded) > 0 {
		suffixLines = append(suffixLines, "Already preloaded in full (call directly): "+strings.Join(alreadyPreloaded, ", "))
	}
	if len(unknown) > 0 {
		suffixLines = append(suffixLines, fmt.Sprintf("Unknown tool(s): %s (available deferred tools: %s)", strings.Join(unknown, ", "), strings.Join(visibleNames, ", ")))
	}
	maxChars, maxLines := s.toolSearchOutputLimitsLocked()
	output := fitToolSearchOutput(matched, suffixLines, maxChars, maxLines)
	return tool.StateResult{Output: output}, nil
}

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

func schemaKeysForPart(keys []string) *[]string {
	if len(keys) == 0 {
		return nil
	}
	return &keys
}

// schemaKeyVisibleOrPendingLocked reports whether the latest complete
// disclosure of canonical in retained model context or the pending steering
// queue is exactly key. Caller holds s.mu.
func (s *Session) schemaKeyVisibleOrPendingLocked(canonical, key string) bool {
	for i := range slices.Backward(s.inbox.steeringQueue) {
		if queued, ok := latestSchemaKeyForName(s.inbox.steeringQueue[i].SchemaDisclosureKeys, canonical); ok {
			return queued == key
		}
	}
	for i := range slices.Backward(s.history) {
		parts := s.history[i].Message.Content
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

// missingDeferredSchemaLocked returns the exact rendered item and key if the
// current deferred definition needs delivery. Caller holds s.mu.
func (s *Session) missingDeferredSchemaLocked(canonical string) (string, string) {
	def, ok := s.deferredToolDefinitionLocked(canonical)
	if !ok {
		return "", ""
	}
	item := encodeLiveToolSchema(def)
	key := schemaKeyForItem(canonical, []byte(item))
	if item == "" || s.schemaKeyVisibleOrPendingLocked(canonical, key) {
		return "", ""
	}
	return item, key
}

// automaticDeferredSchemaDisclosures selects the named tools whose current
// full definition is missing or stale in retained model context and not
// already queued. claimed deduplicates one combined notice across triggers.
func (s *Session) automaticDeferredSchemaDisclosures(names []string, claimed map[string]bool) ([]string, []string) {
	if s == nil || len(names) == 0 {
		return nil, nil
	}
	if claimed == nil {
		claimed = make(map[string]bool)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var items, keys []string
	for _, name := range names {
		if name == "" || claimed[name] {
			continue
		}
		claimed[name] = true
		if item, key := s.missingDeferredSchemaLocked(name); item != "" {
			items = append(items, item)
			keys = append(keys, key)
		}
	}
	return items, keys
}

const deferredSchemaNoticeHeading = "Deferred tool schemas (call these tools directly by name):\n"

func formatDeferredToolItemsWithLead(leadNote string, items []string) string {
	if len(items) == 0 {
		return ""
	}
	body := deferredSchemaNoticeHeading + "[" + strings.Join(items, ",") + "]"
	if leadNote != "" {
		body = leadNote + "\n" + body
	}
	return systemNotification(body)
}

func (s *Session) discloseAutomaticDeferredTools(leadNote string, names []string, claimed map[string]bool) (string, []string) {
	items, keys := s.automaticDeferredSchemaDisclosures(names, claimed)
	return formatDeferredToolItemsWithLead(leadNote, items), keys
}

// delegateStarterKitTools are disclosed to every delegate child before its
// first turn: a fresh child's history is empty, so the per-round disclosure
// triggers have nothing to fire on until its first calls have already gone
// out. These three are the ones a delegate reliably reaches for first — its
// memory context and the status note it owes its parent — so preloading them
// spares a cold start the tool_search round trips.
var delegateStarterKitTools = []string{"memory_read", "memory_search", "notes_agent_set"}

// delegateStarterKitLead introduces a boot notice whose items include the
// starter kit. It names no specific tool category — sessions differ in
// which kit tools exist (a child may carry no memory tools), so the notice's
// items carry the specifics.
const delegateStarterKitLead = "Preloaded ahead of your next call: the deferred tools your input names, plus the delegate starter kit."

// delegateRevivalLead introduces a preseed notice whose items are only the
// tools the input named: the kit's schemas are already retained from the
// first preseed, so claiming them again would misdescribe the notice.
const delegateRevivalLead = "Preloaded ahead of your next call: the deferred tools your input names."

// appendDelegateStarterKitDisclosure appends a machinery turn BEFORE the
// caller appends the delegate's first input, so the schemas of the deferred
// tools the input names, plus the starter kit, are already retained when the
// first model turn runs — and the assignment remains the newest user message
// a fresh delegate sees. discloseAutomaticDeferredTools drops names that are
// not deferred tools in this session and skips schemas already visible in
// retained context, so a revival preseed appends nothing new.
func (s *Session) appendDelegateStarterKitDisclosure(input string) {
	names := append([]string(nil), delegateStarterKitTools...)
	names = append(names, s.deferredToolNamesMentionedIn(input)...)
	items, keys := s.automaticDeferredSchemaDisclosures(names, nil)
	if len(items) == 0 {
		return
	}
	// The lead must describe the notice that rides with it: claim the starter
	// kit only when one of its tools actually produced an item. A revival
	// preseed finds the kit's schemas still visible, so its notice carries
	// only the newly named tools.
	lead := delegateRevivalLead
	joined := strings.Join(items, ",")
	for _, name := range delegateStarterKitTools {
		if strings.Contains(joined, `"name":"`+name+`"`) {
			lead = delegateStarterKitLead
			break
		}
	}
	note := formatDeferredToolItemsWithLead(lead, items)
	s.appendKeyedNotificationTurn(note, keys, "delegate starter kit disclosure failed")
}

// deferredToolNamesMentionedIn returns the canonical names of this session's
// deferred tools that appear as whole words in text, sorted so the notice is
// deterministic. A near-miss token ("job_lists") never matches.
func (s *Session) deferredToolNamesMentionedIn(text string) []string {
	if s == nil || strings.TrimSpace(text) == "" {
		return nil
	}
	s.mu.Lock()
	if !s.toolAdvert.hasDeferredTools() {
		s.mu.Unlock()
		return nil
	}
	deferred := make(map[string]bool, len(s.toolAdvert.deferredFull))
	for name := range s.toolAdvert.deferredFull {
		deferred[name] = true
	}
	s.mu.Unlock()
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

// deferredToolsCalledOrDisclosedInLocked returns the canonical names of
// deferred tools whose calls or keyed schema disclosures appear in history,
// deduplicated in first-seen order. Caller holds s.mu. A fold can remove the
// turns that carried these tools' schema disclosures, so the fold captures
// this set before it runs. Counting keyed disclosures keeps a tool
// redisclosed across repeated folds after its original call is gone.
func (s *Session) deferredToolsCalledOrDisclosedInLocked(history *[]schema.Turn) []string {
	if s == nil || history == nil {
		return nil
	}
	// No deferred tools in this session means no deferred tool calls in any
	// history: skip the scan entirely (compaction stages it on every fold).
	if !s.toolAdvert.hasDeferredTools() {
		return nil
	}
	nameMap := s.toolNameMap()
	seen := make(map[string]bool)
	var names []string
	record := func(canonical string) {
		if canonical == "" || seen[canonical] {
			return
		}
		if _, ok := s.deferredToolDefinitionLocked(canonical); !ok {
			return
		}
		seen[canonical] = true
		names = append(names, canonical)
	}
	for _, turn := range *history {
		for _, part := range turn.Message.Content {
			// A live round records the assistant's call before dispatch, and the
			// fold cutoff preserves the call with its result (summarize_fold.go
			// pairs them), so the call part is the durable record of use.
			if part.Kind == llm.ContentToolCall && part.ToolCall != nil {
				record(canonicalToolName(part.ToolCall.Name, nameMap))
			}
			// Keyed disclosures cover tools disclosed without a call (starter
			// kit, tool_search) and the re-disclosures repeated folds emit.
			if part.SchemaDisclosureKeys != nil {
				for _, key := range *part.SchemaDisclosureKeys {
					record(schemaKeyName(key))
				}
			}
		}
	}
	return names
}

// foldedSchemaRedisclosureLead introduces the post-fold re-disclosure notice:
// the fold removed the earlier teaching, the tools remain callable.
const foldedSchemaRedisclosureLead = "Compaction folded away the schemas this session had already shown for tools you used; they are still available — call them directly by name:"

// appendFoldedSchemaRedisclosure appends the full schemas of deferred tools
// a fold may have made invisible as a machinery turn in resident history, so
// the request being prepared — not just the next round's — carries them and
// the model's next call does not fail prevalidation first. The flush runs
// after the fold's publication, so discloseAutomaticDeferredTools filters
// against the folded history: a fold that hid nothing appends nothing.
func (s *Session) appendFoldedSchemaRedisclosure(names []string) {
	if s == nil || len(names) == 0 {
		return
	}
	note, keys := s.discloseAutomaticDeferredTools(foldedSchemaRedisclosureLead, names, nil)
	if note == "" {
		return
	}
	s.appendKeyedNotificationTurn(note, keys, "post-compaction tool schema re-disclosure failed")
}

// appendKeyedNotificationTurn appends a machinery notification turn carrying
// keyed deferred-tool schema items directly to resident history, so the next
// request snapshot carries it — even one being prepared when the append
// lands (a fold's flush, a delegate preseed).
func (s *Session) appendKeyedNotificationTurn(note string, keys []string, failLabel string) {
	// The message is identical to what a queued disclosure would deliver
	// (steeringMessageToLLM owns the keyed-notification shape), but the turn
	// is appended directly so it is retained immediately.
	msg := s.steeringMessageToLLM(steeringMessage{
		Text:                 note,
		Kind:                 events.SteeringKindNotification,
		SchemaDisclosureKeys: keys,
	})
	turn := schema.NewTurn(schema.TurnSteering, msg)
	turn.SteeringKind = events.SteeringKindNotification
	if err := s.appendTurnAfterTranscriptWrite(turn,
		func() error { return s.writeTranscriptSyncedLocked(turn) },
		func() { s.history = append(s.history, turn) },
	); err != nil {
		s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("%s: %v", failLabel, err)})
	}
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

// Only notices with keys from their producer reach this parser.
func noticeSchemaItems(text string) []json.RawMessage {
	var items []json.RawMessage
	for _, block := range strings.Split(text, deferredSchemaNoticeHeading)[1:] {
		items = append(items, completeSchemaItems(block)...)
	}
	return items
}

func (s *Session) schemaKeysInRenderedTextLocked(output string) []string {
	nameMap := s.toolNameMap()
	var keys []string
	for _, raw := range completeSchemaItems(output) {
		var def struct{ Name string }
		if json.Unmarshal(raw, &def) != nil || def.Name == "" {
			continue
		}
		canonical := canonicalToolName(def.Name, nameMap)
		if _, ok := s.deferredToolDefinitionLocked(canonical); !ok {
			continue
		}
		keys = append(keys, schemaKeyForItem(canonical, raw))
	}
	return keys
}

// resolveToolRoundSchemas records explicit lookups before deciding whether
// sibling argument recoveries need to deliver another copy.
func (s *Session) resolveToolRoundSchemas(calls []llm.ToolCallData, results []tool.ExecResult) {
	if len(calls) == 0 || len(results) == 0 {
		return
	}
	batch := make(map[string]bool)
	s.mu.Lock()
	nameMap := s.toolNameMap()
	for i := range results {
		if i < len(calls) && !s.resultToolOwnsToolSearch() && !results[i].IsError && canonicalToolName(calls[i].Name, nameMap) == "tool_search" {
			results[i].SchemaDisclosureKeys = s.schemaKeysInRenderedTextLocked(results[i].Output)
		}
		for _, key := range results[i].SchemaDisclosureKeys {
			batch[key] = true
		}
	}
	var steerItems, steerKeys []string
	for i := range min(len(calls), len(results)) {
		if !results[i].DeferredSchemaRecovery || results[i].CallID == "" {
			continue
		}
		steer := results[i].DeferredSchemaRecoverySteer
		results[i].DeferredSchemaRecovery = false
		item, key := s.missingDeferredSchemaLocked(canonicalToolName(calls[i].Name, nameMap))
		if item == "" || batch[key] {
			continue
		}
		batch[key] = true
		if steer {
			steerItems = append(steerItems, item)
			steerKeys = append(steerKeys, key)
			continue
		}
		notice := formatDeferredToolItemsWithLead("", []string{item})
		results[i].Output += "\n" + notice
		results[i].FullOutput += "\n" + notice
		results[i].SchemaDisclosureKeys = append(results[i].SchemaDisclosureKeys, key)
	}
	s.mu.Unlock()
	if len(steerItems) > 0 {
		notice := formatDeferredToolItemsWithLead("", steerItems)
		if err := s.steerKindWithSchemaKeys(notice, events.SteeringKindNotification, steerKeys); err != nil {
			s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("deferred tool schema disclosure failed: %v", err)})
		}
	}
}

var skillDeferredToolGroups = map[string][]string{
	skill.RunningJobsSkillName:        {"job_watch", "job_status", "job_stop", "job_list"},
	skill.UsingWorktreesSkillName:     {"manage_worktree"},
	skill.ReadingTranscriptsSkillName: {"read_transcript", "find_session_transcripts"},
	"doctoring-evener":                {"doctor_evener"},
	skill.GardeningMemorySkillName:    {"memory_read", "memory_write", "memory_edit", "memory_delete", "memory_search"},
}

func (s *Session) steerToolRoundSchemaDisclosures(d toolRoundDisclosures) {
	if s == nil || s.reg == nil {
		return
	}
	claimed := make(map[string]bool)
	var keys, blocks []string
	add := func(lead string, names []string) {
		if note, got := s.discloseAutomaticDeferredTools(lead, names, claimed); note != "" {
			keys = append(keys, got...)
			blocks = append(blocks, note)
		}
	}
	for _, skillName := range d.skillNames {
		add("", skillDeferredToolGroups[skillName])
	}
	var jobTools []string
	if d.needDelegateSend {
		jobTools = append(jobTools, "delegate_send")
	}
	if d.guideWants[0] {
		jobTools = append(jobTools, skillDeferredToolGroups[skill.RunningJobsSkillName]...)
	}
	if len(jobTools) > 0 {
		add(d.jobLeadNote, jobTools)
	}
	if d.needReadTranscript {
		add("", []string{"read_transcript"})
	}
	if len(blocks) == 0 {
		return
	}
	kind := events.SteeringKindTranscriptPointer
	if d.guideWants[0] || d.needDelegateSend || len(d.skillNames) > 0 {
		kind = events.SteeringKindNotification
	}
	if err := s.steerKindWithSchemaKeys(strings.Join(blocks, "\n"), kind, keys); err != nil {
		s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("deferred tool schema disclosure failed: %v", err)})
	}
}
