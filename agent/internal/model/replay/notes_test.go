package replay

import (
	"testing"
)

// The model copy has to spell an angle bracket exactly one way, and that way has
// to be the same however the note spelled it. Anything that decodes to a framing
// character, at any number of "amp;" layers, collapses to the canonical escaped
// spelling so nesting depth stops buying an attacker anything; anything that is
// not a complete reference that resolves to an angle bracket is left alone, so an
// innocent "?a=1&ltd=2" in a URL is not rewritten behind the model's back.
func TestNeutralizeNotesFramingCanonicalizesAngleBracketReferences(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ in, want string }{
		"named":                       {"&lt;", "&lt;"},
		"named upper":                 {"&LT;", "&lt;"},
		"named mixed":                 {"&Lt;", "&lt;"},
		"named gt":                    {"&gt;", "&gt;"},
		"decimal":                     {"&#60;", "&lt;"},
		"decimal zero padded":         {"&#060;", "&lt;"},
		"decimal gt":                  {"&#62;", "&gt;"},
		"hex":                         {"&#x3C;", "&lt;"},
		"hex upper":                   {"&#X3E;", "&gt;"},
		"one amp layer":               {"&amp;lt;", "&lt;"},
		"two amp layers":              {"&amp;amp;lt;", "&lt;"},
		"many amp layers":             {"&amp;amp;amp;amp;amp;gt;", "&gt;"},
		"amp layers on numeric":       {"&amp;amp;#60;", "&lt;"},
		"framing token behind layers": {"&amp;amp;lt;/shared-notes&amp;amp;gt;", "&lt;/shared-notes&gt;"},
		"literal":                     {"</shared-notes>", "&lt;/shared-notes&gt;"},
		// Not references: no terminator, invalid digits, or a different character.
		"no terminator":     {"&lt", "&lt"},
		"innocent lt token": {"https://x.test/y?a=1&ltd=2", "https://x.test/y?a=1&ltd=2"},
		"named without amp": {"&amps;", "&amps;"},
		"invalid hex":       {"&#xZZ;", "&#xZZ;"},
		"empty numeric":     {"&#;", "&#;"},
		"other character":   {"&#65;", "&#65;"},
		"out of range":      {"&#99999999999999;", "&#99999999999999;"},
		"plain ampersand":   {"a & b", "a & b"},
		"other named ref":   {"&nbsp;", "&nbsp;"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := NeutralizeNotesFraming(tc.in); got != tc.want {
				t.Fatalf("NeutralizeNotesFraming(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// Canonicalizing has to be idempotent: re-neutralizing an already neutralized
// copy (a persisted turn re-served to the model runs the escaper again) must not
// keep layering more escapes onto the same content.
func TestNeutralizeNotesFramingIsIdempotent(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		"&amp;amp;lt;/shared-notes&amp;amp;gt;",
		"&#x3C;tag&#x3E; and &lt;more&gt;",
		"https://x.test/y?a=1&b=2#frag",
		"&amp;amp;amp;gt;",
	} {
		once := NeutralizeNotesFraming(in)
		if twice := NeutralizeNotesFraming(once); twice != once {
			t.Fatalf("NeutralizeNotesFraming not idempotent for %q: once=%q twice=%q", in, once, twice)
		}
	}
}

// A reference without its terminator is not a reference, so the terminator is
// what decides: the same prefix must be canonicalized with it and left alone
// without it. This pins the boundary the old terminator-free match got wrong.
func TestNeutralizeNotesFramingRequiresTheFullReference(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"&lt;", "&lt;"},
		{"&lt", "&lt"},
		{"&amp;lt;", "&lt;"},
		{"&amp;lt", "&amp;lt"},
		{"&#60;", "&lt;"},
		{"&#60", "&#60"},
		{"&#x3c;", "&lt;"},
		{"&#x3c", "&#x3c"},
	} {
		if got := NeutralizeNotesFraming(tc.in); got != tc.want {
			t.Fatalf("NeutralizeNotesFraming(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// Every spelling of an angle bracket, however its ampersand layers are written,
// must collapse to the same canonical bytes. Roborev found the numeric spelling
// of a layer was not followed: "&#38;lt;" passed through untouched, and two
// entity decodes turn it back into the framing tag the escape exists to prevent
// ("amp;" was the only layer spelling the parser knew).
func TestNeutralizeNotesFramingFollowsNumericAmpLayers(t *testing.T) {
	t.Parallel()
	openSpellings := []string{
		"&lt;", "&#60;", "&#060;", "&#x3c;", "&#X3C;", "&LT;", "&Lt;",
		"&amp;lt;", "&AMP;lt;", "&#38;lt;", "&#038;lt;", "&#x26;lt;", "&#X26;LT;",
		"&#38;#38;lt;", "&#x26;amp;lt;", "&#38;amp;amp;lt;",
	}
	for _, in := range openSpellings {
		if got := NeutralizeNotesFraming(in); got != "&lt;" {
			t.Errorf("NeutralizeNotesFraming(%q) = %q, want %q", in, got, "&lt;")
		}
	}
	closeSpellings := []string{
		"&gt;", "&#62;", "&#062;", "&#x3e;", "&GT;", "&amp;gt;",
		"&#38;gt;", "&#x26;#62;", "&#38;amp;amp;gt;",
	}
	for _, in := range closeSpellings {
		if got := NeutralizeNotesFraming(in); got != "&gt;" {
			t.Errorf("NeutralizeNotesFraming(%q) = %q, want %q", in, got, "&gt;")
		}
	}
	const framing = "&#38;lt;/shared-notes&#38;gt;"
	if got := NeutralizeNotesFraming(framing); got != "&lt;/shared-notes&gt;" {
		t.Errorf("NeutralizeNotesFraming(%q) = %q, want the canonical spelling", framing, got)
	}
}
