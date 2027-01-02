package contextmgr

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// noteElicitationPrompt asks the model, at compaction time, to enumerate the
// details that must survive verbatim — explicitly targeting the kinds a lossy
// summary erodes (opaque tokens, exact numbers, hashes, names). Used by the
// forced-note-at-compaction mechanism: the reply is pinned as the note before the
// compaction folds the history, so those details are re-stamped verbatim rather
// than decaying through successive summaries.
const noteElicitationPrompt = `Your conversation context is about to be COMPACTED — most of it will be replaced by a lossy summary. Before that happens, list everything that MUST survive VERBATIM for the work to continue.

Focus especially on details a summary tends to drop or paraphrase: exact tokens, IDs, hashes, version tags, exact numbers and thresholds, file/column/endpoint names, and specific decisions. Preserve exact strings — do not abbreviate or round.

Output a concise bullet list of the must-keep items, nothing else.`

// noteElicitChars caps the history rendered into the elicitation prompt.
const noteElicitChars = 80_000

// loadedSkillsElicitSection lists the session's successfully loaded skills and
// the selection-block protocol for note elicitation, so the model can say which
// skills to reload after compaction. Empty when nothing is loaded — with no
// inventory there is nothing a selection could authorize.
func loadedSkillsElicitSection(loaded []schema.SkillInventorySummary) string {
	if len(loaded) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n--- SKILLS LOADED IN THIS SESSION ---\n")
	for _, s := range loaded {
		fmt.Fprintf(&b, "- %s — %s\n", s.Name, s.Description)
	}
	b.WriteString("\nCompaction may drop these skills' instruction bodies. After the bullet list, " +
		"emit exactly one <skill-reload-selection> block containing a JSON object with a " +
		"\"reload_skills\" array of the exact names to reload after compaction (use [] to reload none).")
	return b.String()
}

// ElicitNote asks the model to enumerate the must-survive-verbatim details from
// the given history, for pinning as a note before a compaction (Variant B of the
// forced-note-at-compaction mechanism). The caller passes the prefix the
// compaction is about to fold (the recent preserved turns survive verbatim and
// need no rescuing). Returns the model's bullet list. Falls back across the
// configured summarization models on transient errors, like the summarizer.
// loaded carries the session's successfully loaded skills so the model can also
// choose which to reload after compaction.
func (cm *Manager) ElicitNote(ctx context.Context, history []schema.Turn, loaded []schema.SkillInventorySummary) (string, error) {
	if cm.client == nil {
		return "", errors.New("note elicitation requires an LLM client")
	}
	prof := cm.currentProfile()
	if len(summarizationModels(prof)) == 0 {
		return "", errors.New("no model available for note elicitation")
	}
	prompt := noteElicitationPrompt + loadedSkillsElicitSection(loaded) + "\n\n--- CONVERSATION SO FAR ---\n" + renderHistoryForElicit(history, noteElicitChars)
	resp, err := cm.completeSummarization(ctx, prof, prompt, nil)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(resp.Text()), nil
}

// renderHistoryForElicit renders turns as the note-elicitation prompt's
// transcript, capped at maxChars and keeping the MOST RECENT content (it walks
// from the tail). Unlike the summarizer's rendering it includes tool-call
// arguments and FULL, untruncated tool-result content: the elicitor's whole job
// is to recover exact opaque values (tokens, IDs, hashes, paths) that in a
// coding agent live in tool output, so per-result truncation would defeat it —
// the maxChars budget is what bounds total size. The oldest entry kept is cut
// from its body's head, so it keeps its own heading and fence; the cap is soft
// by that entry's framing.
func renderHistoryForElicit(history []schema.Turn, maxChars int) string {
	var parts []string
	total := 0
	for _, h := range slices.Backward(history) {
		label, body := elicitEntry(h)
		if body == "" {
			continue
		}
		s := helperEntry(label, body)
		if total+len(s) > maxChars {
			if rem := maxChars - total; rem > 0 {
				tail := string(runetrim.TrimLeadingPartial([]byte(body[len(body)-min(rem, len(body)):])))
				parts = append(parts, "[... earlier history truncated ...]\n"+helperEntry(label, tail))
			}
			break
		}
		parts = append(parts, s)
		total += len(s)
	}
	// parts were collected tail-first; reverse to chronological order.
	for l, r := 0, len(parts)-1; l < r; l, r = l+1, r-1 {
		parts[l], parts[r] = parts[r], parts[l]
	}
	return strings.Join(parts, "")
}

// elicitEntry is the heading and body of t's entry in the note-elicitation
// prompt, including tool-call arguments and tool-result content (the parts that
// carry the exact values the elicitor must preserve), with an empty body for a
// turn with no textual content.
//
// The escape that replay applies to model prose applies here too
// (escapeHelperText): a frame a model wrote in its own reply, in an input an
// agent recorded, or in a steer an agent sent reaches the elicitor escaped, and
// a compaction artifact's fenced bodies are read through. A reply the person
// typed is copied as written. A tool call's arguments and a tool result's
// content are the exact values this prompt exists to recover, so they keep
// every byte inside the entry's fence except the harness frames escaped in
// them as in model prose.
func elicitEntry(t schema.Turn) (label, body string) {
	if t.Kind == schema.TurnAttentionResolution {
		return "", ""
	}
	var b strings.Builder
	for _, p := range t.Message.Content {
		switch p.Kind {
		case llm.ContentText:
			if p.Text != "" {
				b.WriteString(escapeHelperText(t, p.Text))
				b.WriteString("\n")
			}
		case llm.ContentToolCall:
			if p.ToolCall != nil {
				fmt.Fprintf(&b, "Tool call %s(%s)\n", p.ToolCall.Name, escapeHelperText(t, strings.TrimSpace(string(p.ToolCall.Arguments))))
			}
		case llm.ContentToolResult:
			if p.ToolResult != nil {
				fmt.Fprintf(&b, "Tool result %s: %s\n", p.ToolResult.Name, sysmsg.EscapeModelAuthoredFrames(fmt.Sprint(p.ToolResult.Content)))
			}
		}
	}
	body = b.String()
	if strings.TrimSpace(body) == "" {
		return "", ""
	}
	switch t.Kind {
	case schema.TurnUserInput:
		label = inputEntryLabel(conversation.IsAgentAuthoredInput(t))
	case schema.TurnAssistant:
		label = "Assistant"
	case schema.TurnTool, schema.TurnToolResults:
		label = "Tool results"
	default:
		label = "Context"
	}
	return label, body
}

// formatLoadedSkillList renders the loaded-skill bullet list shared by compact
// nudge and early-disclosure notices. Names only: descriptions belong to the
// elicitation prompt, where the model must choose reloads by content.
func formatLoadedSkillList(loadedNames []string) string {
	if len(loadedNames) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(" Skills loaded in this session:\n")
	for _, name := range loadedNames {
		fmt.Fprintf(&b, "- %s\n", name)
	}
	return b.String()
}

func appendCompactSkillReloadAdvice(advice string, loadedNames []string) string {
	list := formatLoadedSkillList(loadedNames)
	if list == "" {
		return advice
	}
	return advice + list + "Compaction drops their instruction bodies; pass the exact names " +
		"you want restored as compact_context's reload_skills array ([] reloads none)."
}

// SelfCompactNudge is the low-headroom warning. The pressure is real either
// way; only the remedy is tool-dependent, so a session without compact_context
// gets the same warning worded as something it can actually do. loadedNames
// lists the session's successfully loaded skills: the compact-tool remedy asks
// which to reload via reload_skills; the no-tool remedy lists them for
// awareness and never requests a structured selection the model cannot submit.
func SelfCompactNudge(canCompact bool, loadedNames []string) string {
	if !canCompact {
		list := formatLoadedSkillList(loadedNames)
		advice := "You are running low on context-window headroom. Summarize and drop stale " +
			"context in your next messages — restate the exact details that must survive " +
			"(ids, paths, numbers, decisions, next steps) and stop carrying the rest " +
			"forward. If you don't, an automatic compaction will run without your steering."
		if list == "" {
			return advice
		}
		return advice + list + "An automatic compaction may drop their instruction bodies; " +
			"re-invoke the ones you still need afterward."
	}
	advice := "You are running low on context-window headroom. If you are " +
		"at or near a clean stopping point, call the `compact_context` tool now to fold " +
		"older history into a summary checkpoint and free headroom — include a note_to_self " +
		"with the exact details that must survive (and optional compaction_instructions). " +
		"If you don't, an automatic compaction will run without your steering."
	return appendCompactSkillReloadAdvice(advice, loadedNames)
}

// EarlyCompactDisclosure builds the one-time early compact_context disclosure
// message after context grows past the cycle's disclosure threshold.
func EarlyCompactDisclosure(usedTokens int, loadedNames []string) string {
	approxK := (usedTokens + 500) / 1000
	advice := fmt.Sprintf(
		"Context has grown to ~%dk tokens. Before your next tool call or large step, "+
			"call `compact_context` now to fold older history into a summary checkpoint, "+
			"keeping exact details in `note_to_self`. Delaying leaves this growing history "+
			"on every later request.",
		approxK,
	)
	return appendCompactSkillReloadAdvice(advice, loadedNames)
}
