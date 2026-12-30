package model

import (
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/schema"
)

// StreamToolCall tracks the arguments and preview of one call in one response.
// The caller resolves the provider's name and decides which calls to preview.
type StreamToolCall struct {
	Name       string
	args       strings.Builder
	decoder    communicatePreviewDecoder
	shown      string
	suppressed bool
}

// AddArguments consumes a nonempty delta or the provider's final argument text.
// Final arguments can replace rather than extend the streamed prefix. Decoder
// offsets and suppression belong to the old text, but the visible prefix stays.
func (c *StreamToolCall) AddArguments(args []byte, final bool) {
	if final {
		c.args.Reset()
		c.decoder = communicatePreviewDecoder{}
		c.suppressed = false
	}
	c.args.Write(args)
}

// PreviewUpdate describes the change to the visible preview, if any.
type PreviewUpdate struct {
	Start      bool
	Delta      string
	QuietReset bool
}

// Preview produces only extensions of the visible text. A quiet yield can
// retract a preview when its next field arrives after the content.
func (c *StreamToolCall) Preview(final bool) PreviewUpdate {
	if c.suppressed {
		return PreviewUpdate{}
	}
	args := c.args.String()
	wasFound, wasClosed := c.decoder.found, c.decoder.closed
	c.decoder.field = "content"
	message, ok := c.decoder.message(args)
	if (!wasFound || (c.decoder.closed && !wasClosed) || final) && isQuietCommunicatePreviewArgs(args) {
		c.suppressed = true
		reset := c.shown != ""
		c.shown = ""
		return PreviewUpdate{QuietReset: reset}
	}
	prev := c.shown
	if !ok || len(message) <= len(prev) || !strings.HasPrefix(message, prev) {
		return PreviewUpdate{}
	}
	if prev == "" && strings.TrimSpace(message) == "" {
		return PreviewUpdate{}
	}
	c.shown = message
	return PreviewUpdate{Start: prev == "", Delta: message[len(prev):]}
}

func isQuietCommunicatePreviewArgs(raw string) bool {
	for _, field := range partialJSONStringFields(raw) {
		if field.Key == "next" {
			return strings.TrimSpace(field.Value) == schema.CommunicateNextLogQuietlyAndEndTurn
		}
	}
	return false
}

// communicatePreviewDecoder decodes one call's preview message incrementally.
//
// Decoding only the newly appended bytes avoids rescanning the entire message
// per token. Each chunk ends where scanPartialJSONStringBody can finish. A split
// escape or surrogate pair stays buffered and is retried with the next delta.
type communicatePreviewDecoder struct {
	field string

	// bodyStart is the offset in the accumulated argument text where the
	// message's string body begins, valid once found is true. It does not move
	// after that, so the key search runs once per call rather than per delta.
	bodyStart int
	found     bool

	// read is how many bytes of the argument text this decoder has consumed
	// from bodyStart onward.
	read int
	// tail is the consumed-but-undecodable suffix: the start of an escape whose
	// remaining bytes have not arrived.
	tail string
	// closed is true once the value's closing quote was decoded, so later deltas
	// belong to other fields.
	closed bool
	// decoded is the message text decoded so far.
	decoded strings.Builder
}

// message returns the decoded message after consuming raw, which must be the
// complete accumulated argument text for the call.
func (d *communicatePreviewDecoder) message(raw string) (string, bool) {
	if !d.found {
		key := `"` + d.field + `"`
		_, rest, ok := strings.Cut(raw, key)
		if !ok {
			return "", false
		}
		colon := strings.Index(rest, ":")
		if colon < 0 {
			return "", false
		}
		rest = strings.TrimLeft(rest[colon+1:], " \t\r\n")
		if !strings.HasPrefix(rest, `"`) {
			return "", false
		}
		d.found = true
		d.bodyStart = len(raw) - len(rest) + 1
		d.read = 0
	}

	if d.closed {
		// The value already ended. Later deltas belong to other fields, so they
		// must not be decoded into this message.
		return d.decoded.String(), true
	}
	body := raw[d.bodyStart:]
	// d.read counts bytes of body consumed INCLUDING the buffered tail: the tail
	// bytes have been fed to the scanner and must not be fed again.
	if len(body) > d.read {
		// Decode the buffered tail plus the bytes not yet seen, as one string: the
		// split must see the joined text, because an escape can be incomplete only
		// once the new bytes are appended to the tail. Splitting the new bytes alone
		// would call a tail-plus-fragment decodable and drop the escape.
		chunk, rest := splitDecodableEscape(d.tail + body[d.read:])
		value, _, terminated := scanPartialJSONStringBody(chunk)
		d.decoded.WriteString(value)
		d.tail = rest
		// Everything consumed is read; rest is the undecodable suffix and stays
		// pending, but its bytes are already accounted for in read.
		d.read = len(body)
		if terminated {
			d.closed = true
		}
	}
	return d.decoded.String(), true
}

// splitDecodableEscape splits s at the first backslash whose escape cannot be
// decoded from s alone, returning the decodable prefix and the incomplete tail.
// An incomplete tail is the beginning of an escape split across deltas: a lone
// backslash, or a \u with fewer than six bytes, extended to twelve when the
// leading code unit announces a surrogate pair.
func splitDecodableEscape(s string) (chunk, tail string) {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			// A complete escape is skipped whole, so an escaped quote is never
			// mistaken for the closing quote and an escape is never handed to the
			// scanner half-fed.
			n, ok := escapeWidth(s[i:])
			if !ok {
				return s[:i], s[i:]
			}
			i += n - 1
		case '"':
			// The value's closing quote ends the body; everything after it
			// belongs to other fields. It stays IN the chunk so the scanner sees
			// the termination and stops, rather than running on into the next
			// field's bytes.
			return s[:i+1], ""
		}
	}
	return s, ""
}

// escapeWidth returns how many bytes one JSON escape at s[0] ('\\') occupies,
// and ok=false when s does not yet hold the whole escape.
//
// Width is measured by the decoders the scanner itself uses, not by a second
// reading of the grammar, so a split can never call an escape complete that the
// scanner then refuses to decode.
func escapeWidth(s string) (int, bool) {
	if len(s) < 2 {
		return 0, false
	}
	if s[1] == 'u' {
		_, tail, ok := unquoteJSONUnicodeEscape(s)
		if !ok {
			return 0, false
		}
		return len(s) - len(tail), true
	}
	if s[1] == '/' {
		// JSON allows a solidus to be escaped, and scanPartialJSONStringBody
		// accepts it, but strconv.UnquoteChar is a Go rune unquoter and rejects
		// it. Without this case the splitter would read \/ as an incomplete
		// escape and buffer it forever, freezing the preview at the bytes before
		// it.
		return 2, true
	}
	_, _, tail, err := strconv.UnquoteChar(s, '"')
	if err != nil {
		return 0, false
	}
	return len(s) - len(tail), true
}
