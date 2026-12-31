package replay

import (
	"encoding/json"
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// The literal framing shared-notes blocks are rendered with. Kept as constants
// so the escaping helper can re-frame a raw block exactly as the renderer wrote
// it, without parsing attacker-influenced text.
const (
	NotesBlockOpen  = "<shared-notes>\n"
	NotesBlockClose = "</shared-notes>"
)

// NotesURLAddedPrefix opens the tool output of urls_add ahead of the rendered
// Link: line. Shared between the tool handler and self-echo classification;
// the Link line is the first line, and transient notes may follow it.
const NotesURLAddedPrefix = "URL added: "

type parsedNotesContext struct {
	human string
	agent string
	links map[string]string
}

func parseNotesField(lines []string, start int, prefix string) (string, int) {
	field := []string{strings.TrimPrefix(lines[start], prefix)}
	i := start + 1
	for i < len(lines) && (lines[i] == "" || strings.HasPrefix(lines[i], "  ")) {
		field = append(field, strings.TrimPrefix(lines[i], "  "))
		i++
	}
	return strings.Join(field, "\n"), i
}

func parseNotesContextBlock(block string) (parsedNotesContext, bool) {
	if block == NotesClearedBlock {
		return parsedNotesContext{}, true
	}
	inner, ok := strings.CutPrefix(block, NotesBlockOpen)
	if !ok {
		return parsedNotesContext{}, false
	}
	body, ok := strings.CutSuffix(inner, NotesBlockClose)
	if !ok {
		return parsedNotesContext{}, false
	}
	body = NeutralizeNotesFraming(strings.TrimSuffix(body, "\n"))
	if body == "" {
		return parsedNotesContext{}, true
	}
	var out parsedNotesContext
	lines := strings.Split(body, "\n")
	for i := 0; i < len(lines); {
		line := lines[i]
		switch {
		case strings.HasPrefix(line, "Human: "):
			out.human, i = parseNotesField(lines, i, "Human: ")
		case strings.HasPrefix(line, "Agent: "):
			out.agent, i = parseNotesField(lines, i, "Agent: ")
		case strings.HasPrefix(line, "Link: "):
			id := extractNotesLinkID(line)
			if id == "" {
				id = line
			}
			if out.links == nil {
				out.links = make(map[string]string)
			}
			out.links[id] = line
			i++
		default:
			return parsedNotesContext{}, false
		}
	}
	return out, true
}

func extractNotesLinkID(line string) string {
	idx := strings.LastIndex(line, " [id: ")
	if idx < 0 || !strings.HasSuffix(line, "]") {
		return ""
	}
	return line[idx+len(" [id: ") : len(line)-1]
}

// IsNotesSelfEchoTurn reports whether history[idx] is a TurnNotesContext turn
// whose entire diff from the prior post-compaction projection was authored by
// the immediately preceding tool round's notes_agent_set, urls_add, or
// urls_remove calls, with no concurrent human note or URL mutation and no
// intervening compaction fold boundary.
func IsNotesSelfEchoTurn(history []schema.Turn, idx int) bool {
	if idx < 0 || idx >= len(history) || history[idx].Kind != schema.TurnNotesContext {
		return false
	}
	curr, ok := parseNotesContextBlock(history[idx].Message.Text())
	if !ok {
		return false
	}
	compIdx := LatestContextBoundaryIndex(history[:idx])
	trIdx := -1
scanRound:
	for j := idx - 1; j > compIdx; j-- {
		t := history[j]
		if t.Kind.TranscriptOnly() {
			continue
		}
		switch t.Kind {
		case schema.TurnSteering:
			if (conversation.SteeringOrigin{Kind: t.SteeringKind}).IsHumanNoteSteer(t.Message.Text()) {
				return false
			}
		case schema.TurnHookCompleted, schema.TurnAttentionResolution, schema.TurnEnvironment, schema.TurnMemoryContext:
		case schema.TurnToolResults:
			trIdx = j
			break scanRound
		default:
			return false
		}
	}
	if trIdx < 0 {
		return false
	}
	if compIdx >= 0 {
		comp := history[compIdx]
		tr := history[trIdx]
		notes := history[idx]
		if tr.OriginalOrdinal != nil && notes.OriginalOrdinal == nil {
			return false
		}
		if !comp.Timestamp.IsZero() && !tr.Timestamp.IsZero() && !notes.Timestamp.IsZero() &&
			tr.Timestamp.Before(comp.Timestamp) && !notes.Timestamp.Before(comp.Timestamp) {
			return false
		}
	}

	hasAgentNoteSet := false
	var addedLinks map[string]bool
	var removedIDs map[string]bool
	var removeCallIDs map[string]bool

	for _, p := range history[trIdx].Message.Content {
		if p.Kind != llm.ContentToolResult || p.ToolResult == nil || p.ToolResult.IsError {
			continue
		}
		switch p.ToolResult.Name {
		case "notes_agent_set":
			hasAgentNoteSet = true
		case "urls_add":
			text, _ := p.ToolResult.Content.(string)
			if line, ok := strings.CutPrefix(strings.TrimSpace(text), NotesURLAddedPrefix); ok {
				line, _, _ = strings.Cut(line, "\n")
				if addedLinks == nil {
					addedLinks = make(map[string]bool)
				}
				addedLinks[NeutralizeNotesFraming(line)] = true
			}
		case "urls_remove":
			if removedIDs == nil {
				removedIDs = make(map[string]bool)
			}
			if removeCallIDs == nil {
				removeCallIDs = make(map[string]bool)
			}
			if p.ToolResult.ToolCallID != "" {
				removeCallIDs[p.ToolResult.ToolCallID] = true
			}
			if len(p.ToolResult.ToolState) > 0 {
				var st struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(p.ToolResult.ToolState, &st) == nil && st.ID != "" {
					removedIDs[st.ID] = true
				}
			}
		}
	}

	if len(removeCallIDs) > 0 {
		for j := trIdx - 1; j > compIdx; j-- {
			if history[j].Kind != schema.TurnAssistant {
				continue
			}
			for _, p := range history[j].Message.Content {
				if p.Kind != llm.ContentToolCall || p.ToolCall == nil || p.ToolCall.Name != "urls_remove" {
					continue
				}
				if !removeCallIDs[p.ToolCall.ID] {
					continue
				}
				var args struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(p.ToolCall.Arguments, &args) == nil && args.ID != "" {
					removedIDs[args.ID] = true
				}
			}
			break
		}
	}

	if !hasAgentNoteSet && len(addedLinks) == 0 && len(removedIDs) == 0 {
		return false
	}

	var prev parsedNotesContext
	for j := trIdx - 1; j > compIdx; j-- {
		if history[j].Kind != schema.TurnNotesContext {
			continue
		}
		var prevOK bool
		prev, prevOK = parseNotesContextBlock(history[j].Message.Text())
		if !prevOK {
			return false
		}
		break
	}

	if curr.human != prev.human {
		return false
	}
	if curr.agent != prev.agent && !hasAgentNoteSet {
		return false
	}
	for id, line := range curr.links {
		if prev.links[id] != line && !addedLinks[line] {
			return false
		}
	}
	for id := range prev.links {
		if _, stillPresent := curr.links[id]; !stillPresent && !removedIDs[id] {
			return false
		}
	}
	return true
}

// notesAngleBrackets escapes the literal spelling of the two framing characters.
var notesAngleBrackets = strings.NewReplacer("<", "&lt;", ">", "&gt;")

// NeutralizeNotesFraming removes every way content could forge the block's framing
// or terminate it from inside: the literal angle brackets, and the character
// references that decode back into them. Every other byte passes through untouched
// — html.EscapeString would also rewrite "&" and the quote characters, handing the
// model a URL like "...?a=1&amp;b=2" that neither notes_read nor the UI would ever
// show it.
//
// References are canonicalized rather than escaped one layer deeper. Escaping the
// leading "&" only ever buys the next decode layer, so a note could always spell a
// tag behind one layer more than the escaper had seen; canonicalizing gives the
// copy exactly one spelling per angle bracket, whatever the input spelling and
// however many "amp;" layers it carried, and makes the pass idempotent. A reader
// that decodes one layer still sees what it saw before for a literal "<", which is
// the property this escape has always had.
func NeutralizeNotesFraming(content string) string {
	// References first: canonicalizing them leaves nothing that decodes to an angle
	// bracket, and this runs before the literal pass so its own "&lt;" output is
	// not escaped a second time.
	return notesAngleBrackets.Replace(canonicalizeNotesAngleBracketReferences(content))
}

// canonicalizeNotesAngleBracketReferences rewrites every complete character
// reference that resolves to an angle bracket into the canonical escaped spelling
// of that angle bracket ("&lt;" or "&gt;"). Text that is not such a reference is
// copied byte for byte, so an innocent "?a=1&ltd=2" in a URL reaches the model
// exactly as it was stored.
func canonicalizeNotesAngleBracketReferences(content string) string {
	if !strings.Contains(content, "&") {
		return content
	}
	var canonical strings.Builder
	canonical.Grow(len(content))
	for i := 0; i < len(content); {
		if content[i] == '&' {
			if bracket, size, ok := parseNotesAngleBracketReference(content[i:]); ok {
				if bracket == '<' {
					canonical.WriteString("&lt;")
				} else {
					canonical.WriteString("&gt;")
				}
				i += size
				continue
			}
		}
		canonical.WriteByte(content[i])
		i++
	}
	return canonical.String()
}

// parseNotesAngleBracketReference parses one complete character reference at the
// start of s, which must begin with "&", and reports the angle bracket it resolves
// to together with the number of bytes the reference occupied.
//
// A reference is "&", any number of ampersand layers, then a base followed by the
// terminating ";": the named references lt/gt (HTML named references are
// case-insensitive, so "&LT;" and "&Lt;" count too), or a numeric reference of
// decimal or "x"/"X" hex digits ("&#60;", "&#060;", "&#x3c;", "&#X3C;"). A layer
// may itself be spelled numerically, which is why notesAmpLayerWidth exists. The
// terminator is required, the digits have to parse and stay in range, and the
// resolved value has to be an angle bracket: anything else is ordinary text that
// happens to contain an "&", and rewriting it would hand the model text the user
// never wrote.
func parseNotesAngleBracketReference(s string) (bracket rune, size int, ok bool) {
	rest := s[1:]
	size = 1
	for {
		width, layer := notesAmpLayerWidth(rest)
		if !layer {
			break
		}
		rest = rest[width:]
		size += width
	}
	switch {
	case len(rest) >= 3 && strings.EqualFold(rest[:3], "lt;"):
		return '<', size + 3, true
	case len(rest) >= 3 && strings.EqualFold(rest[:3], "gt;"):
		return '>', size + 3, true
	case strings.HasPrefix(rest, "#"):
		if value, width, valid := parseNotesNumericReference(rest[1:], size+1); valid && (value == '<' || value == '>') {
			return value, width, true
		}
	}
	return 0, 0, false
}

// notesAmpLayerWidth reports the width of an ampersand-encoding layer at the
// start of s: the named reference "amp;" in any case, or a complete numeric
// reference resolving to "&" ("&#38;", "&#038;", "&#x26;", "&#X26;"). The
// numeric spelling counts because "&#38;lt;" decodes to "&lt;" and then to "<",
// so following only the named spelling left a whole spelling of a framing tag
// passing through untouched (roborev's finding on the round that introduced
// this parser).
func notesAmpLayerWidth(s string) (int, bool) {
	if len(s) >= 4 && strings.EqualFold(s[:4], "amp;") {
		return 4, true
	}
	if strings.HasPrefix(s, "#") {
		if value, width, ok := parseNotesNumericReference(s[1:], 1); ok && value == '&' {
			return width, true
		}
	}
	return 0, false
}

// parseNotesNumericReference parses the digits of a numeric character reference
// and its required terminator, afterHash pointing just past the "#" and size
// counting the bytes consumed before them. It resolves any in-range value and
// leaves which values are in scope to the caller.
func parseNotesNumericReference(afterHash string, size int) (value rune, consumed int, ok bool) {
	base := 10
	digits := afterHash
	if len(digits) > 0 && (digits[0] == 'x' || digits[0] == 'X') {
		base = 16
		digits = digits[1:]
		size++
	}
	end := 0
	for end < len(digits) && isNotesReferenceDigit(digits[end], base) {
		end++
	}
	if end == 0 || end >= len(digits) || digits[end] != ';' {
		return 0, 0, false
	}
	parsed, err := strconv.ParseUint(digits[:end], base, 32)
	if err != nil {
		return 0, 0, false
	}
	return rune(parsed), size + end + 1, true
}

// isNotesReferenceDigit reports whether c is a digit of base 10 or 16.
func isNotesReferenceDigit(c byte, base int) bool {
	switch {
	case c >= '0' && c <= '9':
		return true
	case base == 16 && c >= 'a' && c <= 'f':
		return true
	case base == 16 && c >= 'A' && c <= 'F':
		return true
	}
	return false
}

// EscapeNotesContextBlock returns the model-facing copy of a rendered
// shared-notes block. It is the single definition of the framing-escape contract:
// the renderer applies it to the live copy, and every path that puts a persisted
// (raw) block back into model context applies it to that turn — a restored
// transcript turn or a forked delegate's inherited prefix. The framing tags sit at
// fixed ends of the block and the content between them is neutralized (see
// NeutralizeNotesFraming), so the block can be neither terminated nor re-opened
// from inside. Text that is not a rendered block is neutralized whole rather than
// passed through raw.
func EscapeNotesContextBlock(block string) string {
	inner, ok := strings.CutPrefix(block, NotesBlockOpen)
	if ok {
		if body, closed := strings.CutSuffix(inner, NotesBlockClose); closed {
			return NotesBlockOpen + NeutralizeNotesFraming(body) + NotesBlockClose
		}
	}
	return NeutralizeNotesFraming(block)
}

// NotesClearedBlock is the explicit empty snapshot maybeAppendNotesContext
// appends when the store transitions to empty after having held content. A
// removal that empties the last populated field (final URL removed while both
// notes are empty, a note cleared while nothing else is set) must still reach
// the next model request as a turn: history is append-only and the model
// never re-reads the store, so without this the stale pre-removal snapshot
// would stand as the model's latest truth. Distinct from "" (never
// populated: project nothing) so the fill→remove-all→next-request sequence
// shows empty rather than stale rows.
const NotesClearedBlock = NotesBlockOpen + "(empty — all shared notes and links cleared)\n" + NotesBlockClose
