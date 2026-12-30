package notes

import (
	"strings"
	"testing"
	"unicode"
)

// Stored notes text is rendered by terminals: the TUI details drawer prints the
// human note, the agent note, and every URL line, the transcript echoes the
// human-note steering message, and the notes tool prints its own output.
// Anywhere the text carries the control characters a terminal executes, an OSC
// or CSI sequence in a note, label, or URL could retitle, recolor, or reposition
// the terminal that displays it.
func TestNormalizeLabelStripsTerminalControlSequences(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ in, want string }{
		"CSI color":            {"safe \x1b[31mred\x1b[0m text", "safe [31mred[0m text"},
		"OSC title with BEL":   {"\x1b]0;owned\x07after", "]0;ownedafter"},
		"bare BEL":             {"ding\x07dong", "dingdong"},
		"C1 CSI":               {"c1 \u009b31m red", "c1 31m red"},
		"DEL":                  {"del\x7feted", "deleted"},
		"backspaces":           {"a\x08\x08\x08b", "ab"},
		"NUL":                  {"a\x00b", "ab"},
		"control plus newline": {"line1\nline2\x1btail", "line1 line2tail"},
		"controls only":        {"\x1b\x07\x7f", ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := normalizeLabel(tc.in); got != tc.want {
				t.Fatalf("normalizeLabel(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// A URL is printed by terminals (the TUI details drawer and the notes tool
// output) and sent to the model, so the stored URL must not be able to carry a
// control sequence either. url.Parse only rejects ASCII controls; a C1 control
// such as U+009B (CSI) is a multi-byte rune it accepts and keeps in RawQuery, so
// the raw input has to be scanned before parsing rather than trusted to the
// parser.
func TestCanonicalSessionURLRejectsControlCharacters(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"C1 CSI in query": "https://x.test/y?q=\u009b31m",
		"C1 CSI in path":  "https://x.test/\u009b31m",
		"C1 OSC in query": "https://x.test/y?q=\u009d0;owned",
		"BEL in query":    "https://x.test/y?q=\x07",
		"DEL in path":     "https://x.test/y\x7f",
		"escape in path":  "https://x.test/y\x1b[31m",
		"bare file path":  "a\u009bb.md",
		"file URL":        "file:///tmp/a\u009bb.md",
		"control in host": "https://x.te\u009bst/",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := canonicalSessionURL(in, "/tmp/proj")
			if err == nil {
				t.Fatalf("canonicalSessionURL(%q) = %q, want a control-character rejection", in, got)
			}
			for _, r := range err.Error() {
				if unicode.IsControl(r) {
					t.Fatalf("rejection error %q carries control rune %U", err.Error(), r)
				}
			}
		})
	}

	// Percent-encoded bytes are ordinary text by the time they are stored, so a
	// caller that means to name such a URL still can.
	got, err := canonicalSessionURL("https://x.test/y?q=%C2%9B", "/tmp/proj")
	if err != nil {
		t.Fatalf("percent-encoded URL rejected: %v", err)
	}
	for _, r := range got {
		if unicode.IsControl(r) {
			t.Fatalf("canonicalSessionURL stored %q with control rune %U", got, r)
		}
	}
}

// Stripping controls must not break the collapse's single-space invariant: a
// control sitting between two spaces disappears, and the caller sees one space.
// Stripping after the collapse (as this fix first did) turns "a \x1b b" into
// "a  b", which is text the user never wrote.
func TestNormalizeLabelKeepsSingleSpacesWhenStrippingControls(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"control between spaces":   "a \x1b b",
		"controls between spaces":  "a \x1b\x07 b",
		"C1 between spaces":        "a \u009b b",
		"control at the end":       "a \x1b",
		"control at the start":     "\x1b a",
		"control between newlines": "a\n\x1b\nb",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			got := normalizeLabel(in)
			for _, r := range got {
				if unicode.IsControl(r) {
					t.Fatalf("normalizeLabel(%q) = %q carries control rune %U", in, got, r)
				}
			}
			if strings.Contains(got, "  ") {
				t.Fatalf("normalizeLabel(%q) = %q left a double space", in, got)
			}
			// The whiteboard rule holds the same invariant inside each line; the
			// newline is the one control it keeps.
			board := NormalizeWhiteboard(in)
			for _, r := range board {
				if unicode.IsControl(r) && r != '\n' {
					t.Fatalf("NormalizeWhiteboard(%q) = %q carries control rune %U", in, board, r)
				}
			}
			if strings.Contains(board, "  ") {
				t.Fatalf("NormalizeWhiteboard(%q) = %q left a double space", in, board)
			}
		})
	}
	if got := normalizeLabel("a \x1b b"); got != "a b" {
		t.Fatalf("normalizeLabel(%q) = %q, want %q", "a \x1b b", got, "a b")
	}
	// A label is single-line: its collapse owns the whitespace controls, so
	// newlines become spaces. A whiteboard keeps them.
	if got := normalizeLabel("a\nb"); got != "a b" {
		t.Fatalf("normalizeLabel(%q) = %q, want %q", "a\nb", got, "a b")
	}
	if got := NormalizeWhiteboard("a\nb"); got != "a\nb" {
		t.Fatalf("NormalizeWhiteboard(%q) = %q, want %q", "a\nb", got, "a\nb")
	}
}
