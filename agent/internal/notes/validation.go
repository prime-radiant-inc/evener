package notes

import (
	"strings"
	"unicode"

	"primeradiant.com/evener/agent/internal/lineend"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/schema"
)

const (
	sessionNoteMaxRunes = 1000
	sessionURLMax       = 50
	sessionURLMaxLen    = 2048
	sessionLabelMaxLen  = 280
)

// normalizeLabel normalizes a URL label, which is single-line: it strips
// terminal control characters, collapses every run of whitespace (newlines
// included) to one space, and clamps the result with clampNoteRunes.
//
// The strip runs before the collapse and leaves the whitespace controls for it:
// stripping those first would join words ("a\nb" would store "ab"), and
// stripping after the collapse would leave a double space wherever a control sat
// between two spaces ("a \x1b b" would store "a  b"). What the strip removes is
// what the collapse cannot consume — ESC, DEL, the C1 introducers — which carry
// no meaning as note content while stored notes, labels, and URLs are printed by
// terminals (the TUI details drawer, the transcript's human-note echo, the notes
// tool output).
func normalizeLabel(text string) string {
	text = stripNoteControls(text)
	return clampNoteRunes(strings.Join(strings.Fields(text), " "))
}

// clampNoteRunes cuts text to at most sessionNoteMaxRunes Unicode characters.
func clampNoteRunes(text string) string {
	runes := []rune(text)
	if len(runes) > sessionNoteMaxRunes {
		return string(runes[:sessionNoteMaxRunes])
	}
	return text
}

// NormalizeWhiteboard is the rule for both session whiteboards, which are short
// texts in lines (the agent's is a paragraph, a "Now:" line and "Next:" lines).
// It strips terminal controls as normalizeLabel does, turns CRLF and CR into LF,
// collapses whitespace within each line to single spaces and trims the line,
// drops leading and trailing blank lines, keeps at most one blank line in a
// row, and clamps to sessionNoteMaxRunes Unicode characters, trimming a space or
// line break the clamp leaves at the end. The result normalizes to itself.
func NormalizeWhiteboard(text string) string {
	text = stripNoteControls(text)
	text = lineend.Normalize(text)
	var lines []string
	blankPending := false
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.Join(strings.Fields(line), " ")
		if line == "" {
			// Only a blank line between two text lines survives, so one at the
			// start is never pending and one at the end is never written.
			blankPending = len(lines) > 0
			continue
		}
		if blankPending {
			lines = append(lines, "")
			blankPending = false
		}
		lines = append(lines, line)
	}
	// The joined lines never end in a space or line break, but a clamp can cut
	// at one; trimming it keeps the stored value normalizing to itself, so an
	// unchanged re-save does not count as an edit.
	return strings.TrimRight(clampNoteRunes(strings.Join(lines, "\n")), " \n")
}

// stripNoteControls removes every non-whitespace control character from text
// bound for stored notes state or a terminal, leaving the whitespace controls
// to the caller's collapse. It is the write-path rule and the load-path rule in
// one place: values persisted before the strip existed are normalized when they
// are read back again (the restore path, the mutation-snapshot load, and the
// roster's own reader), so a legacy note cannot reach a terminal.
func stripNoteControls(text string) string {
	if !strings.ContainsFunc(text, isNoteControl) {
		return text
	}
	return strings.Map(func(r rune) rune {
		if isNoteControl(r) {
			return -1
		}
		return r
	}, text)
}

// sanitizeRestoredURLs normalizes a persisted URL list on load. Labels are note
// text and are normalized like one, and a URL's own control characters are
// stripped: canonicalSessionURL refuses such input today, so only rows written
// before that check can carry any.
func sanitizeRestoredURLs(urls []schema.SessionURL) []schema.SessionURL {
	if len(urls) == 0 {
		return nil
	}
	sanitized := make([]schema.SessionURL, 0, len(urls))
	for _, entry := range urls {
		// A URL and its id are single tokens printed inline by the drawer and the
		// notes tool output, and neither ever went through the note collapse, so
		// every control goes here, whitespace controls included — the note rule
		// leaves those back for a collapse that these values never see.
		entry.URL = StripDisplayControls(entry.URL)
		entry.ID = StripDisplayControls(entry.ID)
		// Only controls are removed on the way in: the load path must not reshape
		// what was persisted (a label already carries the write path's collapse).
		entry.Label = runetrim.StripTextControls(entry.Label)
		sanitized = append(sanitized, entry)
	}
	return sanitized
}

// StripDisplayControls removes every control character from a value displayed as
// a single token (a URL, an entry id): unlike stripNoteControls it keeps nothing
// back for a whitespace collapse, because there are no meaningful whitespace runs
// to preserve in those values.
func StripDisplayControls(text string) string {
	if !strings.ContainsFunc(text, unicode.IsControl) {
		return text
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, text)
}

// isNoteControl reports whether r is a control character the whitespace collapse
// cannot consume: C0 apart from the whitespace controls, DEL, and C1 apart from
// the C1 whitespace (NEL), which strings.Fields collapses like any other space.
func isNoteControl(r rune) bool {
	return unicode.IsControl(r) && !unicode.IsSpace(r)
}
