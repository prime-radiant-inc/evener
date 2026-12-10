package tool

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/schema"
)

const (
	truncMaxLineRunes = 256
	truncMaxJSONBytes = 8 << 20
	truncMaxJSONDepth = 1024
	truncMaxJSONKeys  = 12
)

var (
	notableLineRe   = regexp.MustCompile(`(?i)(?:\b(?:fail|error|panic|fatal|traceback|exception)\b|(?:error|exception):)`)
	grepRowPrefixRe = regexp.MustCompile(`^(?:"(?:\\.|[^"\\\n])*"[:-]\d+[:-]|\d+[:-]|[^:\n]+:\d+:|.+?-\d+-)`)
)

// OmittedSlice returns the omitted byte range of full for strategy given head
// and tail keep lengths, clamped to valid bounds.
func OmittedSlice(full string, strategy schema.TruncationStrategy, headKeepBytes, tailKeepBytes int) string {
	n := len(full)
	head, tail := min(max(headKeepBytes, 0), n), min(max(tailKeepBytes, 0), n)
	switch strategy {
	case schema.TruncHead:
		return full[head:]
	case schema.TruncTail:
		return full[:n-tail]
	default:
		return full[head:max(n-tail, head)]
	}
}

// ExtractNotableMiddleLines scans omitted line-by-line for failure markers,
// skipping lines already visible in visibleEnds before capping at 256 UTF-8 runes
// within maxLines and maxBytes.
func ExtractNotableMiddleLines(omitted string, maxLines, maxBytes int, visibleEnds ...string) []string {
	return extractNotableMiddleLines(omitted, maxLines, maxBytes, false, visibleEnds...)
}

// ExtractNotableGrepMiddleLines behaves like ExtractNotableMiddleLines, but for
// grep output rows ("path:line:text" / "line:text") matches failure markers in
// the row text after the path and line number while keeping the full row.
func ExtractNotableGrepMiddleLines(omitted string, maxLines, maxBytes int, visibleEnds ...string) []string {
	return extractNotableMiddleLines(omitted, maxLines, maxBytes, true, visibleEnds...)
}

func extractNotableMiddleLines(omitted string, maxLines, maxBytes int, grepRows bool, visibleEnds ...string) []string {
	if omitted == "" || maxLines <= 0 || maxBytes <= 0 {
		return nil
	}
	var out []string
	seen := make(map[string]struct{}, min(maxLines, 16))
	for rest, used := omitted, 0; rest != "" && len(out) < maxLines && used < maxBytes; {
		var rawLine string
		rawLine, rest, _ = strings.Cut(rest, "\n")
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}
		prefixLen := 0
		if grepRows {
			if p := grepRowPrefixRe.FindStringIndex(trimmed); p != nil {
				prefixLen = p[1]
			}
		}
		loc := notableLineRe.FindStringIndex(trimmed[prefixLen:])
		if loc == nil || containsTrimmedLine(visibleEnds, trimmed) {
			continue
		}
		capped := capNotableLine(trimmed, prefixLen+loc[0], prefixLen+loc[1], truncMaxLineRunes)
		if _, dup := seen[capped]; dup {
			continue
		}
		sep := min(len(out), 1)
		if used+sep+len(capped) > maxBytes {
			if len(out) == 0 {
				if cut := runetrim.Cut(capped, maxBytes); cut != "" {
					out = append(out, cut)
				}
			}
			break
		}
		seen[capped] = struct{}{}
		out = append(out, capped)
		used += sep + len(capped)
	}
	return out
}

func containsTrimmedLine(sections []string, target string) bool {
	for _, sec := range sections {
		if sec == "" || !strings.Contains(sec, target) {
			continue
		}
		for line := range strings.SplitSeq(sec, "\n") {
			if strings.TrimSpace(line) == target {
				return true
			}
		}
	}
	return false
}

func capNotableLine(s string, matchStart, matchEnd, maxRunes int) string {
	if len(s) <= maxRunes*utf8.UTFMax && utf8.RuneCountInString(s) <= maxRunes {
		return strings.ToValidUTF8(s, "\uFFFD")
	}
	if matchEnd <= maxRunes*utf8.UTFMax && utf8.RuneCountInString(s[:matchEnd]) <= maxRunes {
		return strings.ToValidUTF8(TruncateRunes(s[:min(len(s), maxRunes*utf8.UTFMax)], maxRunes-1), "\uFFFD") + "…"
	}
	lo, hi := max(0, matchStart-maxRunes/2), min(len(s), matchEnd+maxRunes*2)
	for hi < len(s) && hi > lo && !utf8.RuneStart(s[hi]) {
		hi--
	}
	return "…" + strings.ToValidUTF8(TruncateRunes(runetrim.TrimLeadingPartialString(s[lo:hi]), maxRunes-2), "\uFFFD") + "…"
}

// SummarizeJSONShape streams top-level JSON tokens to summarize valid JSON
// objects and arrays, guarding against >8 MiB inputs and deep nesting.
func SummarizeJSONShape(full string) string {
	if len(full) > truncMaxJSONBytes {
		return ""
	}
	trimmed := strings.TrimSpace(full)
	if len(trimmed) < 2 ||
		((trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}') && (trimmed[0] != '[' || trimmed[len(trimmed)-1] != ']')) {
		return ""
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return ""
	}
	var summary string
	switch tok {
	case json.Delim('{'):
		keys, total, kErr := readObjectKeys(dec, 1)
		if kErr != nil {
			return ""
		}
		summary = "JSON object (empty)"
		if total > 0 {
			summary = fmt.Sprintf("JSON object (keys: %s)", formatKeyList(keys, total))
		}
	case json.Delim('['):
		count, item0Total, item0Keys, aErr := readArrayShape(dec)
		if aErr != nil {
			return ""
		}
		summary = fmt.Sprintf("JSON array (%d items)", count)
		if len(item0Keys) > 0 {
			summary = fmt.Sprintf("JSON array (%d items; item keys: %s)", count, formatKeyList(item0Keys, item0Total))
		}
	}
	if _, err := dec.Token(); err != io.EOF {
		return ""
	}
	return summary
}

func readArrayShape(dec *json.Decoder) (count, item0Total int, item0Keys []string, err error) {
	for {
		tok, tErr := dec.Token()
		if tErr != nil || tok == json.Delim(']') {
			return count, item0Total, item0Keys, tErr
		}
		if count++; count == 1 && tok == json.Delim('{') {
			item0Keys, item0Total, err = readObjectKeys(dec, 2)
		} else {
			err = skipJSONVal(dec, tok, 2)
		}
		if err != nil {
			return 0, 0, nil, err
		}
	}
}

func readObjectKeys(dec *json.Decoder, depth int) (keys []string, total int, err error) {
	for {
		tok, tErr := dec.Token()
		if tErr != nil || tok == json.Delim('}') {
			return keys, total, tErr
		}
		key, ok := tok.(string)
		if !ok {
			return nil, 0, io.ErrUnexpectedEOF
		}
		if total++; len(keys) < truncMaxJSONKeys {
			keys = append(keys, key)
		}
		valTok, vErr := dec.Token()
		if vErr != nil {
			return nil, 0, vErr
		}
		if err := skipJSONVal(dec, valTok, depth); err != nil {
			return nil, 0, err
		}
	}
}

func skipJSONVal(dec *json.Decoder, tok json.Token, depth int) error {
	d, isDelim := tok.(json.Delim)
	if !isDelim {
		return nil
	}
	if (d != '{' && d != '[') || depth >= truncMaxJSONDepth {
		return io.ErrUnexpectedEOF
	}
	for open := 1; open > 0; {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		switch t {
		case json.Delim('{'), json.Delim('['):
			if open++; depth+open > truncMaxJSONDepth {
				return io.ErrUnexpectedEOF
			}
		case json.Delim('}'), json.Delim(']'):
			open--
		}
	}
	return nil
}

func formatKeyList(keys []string, total int) string {
	quoted := make([]string, len(keys))
	for i, k := range keys {
		quoted[i] = strconv.Quote(k)
	}
	s := strings.Join(quoted, ", ")
	if total > len(keys) {
		return fmt.Sprintf("%s, +%d more", s, total-len(keys))
	}
	return s
}

// FormatTruncationHints formats optional JSON shape and notable middle failure
// lines within maxBytes (if maxBytes > 0).
func FormatTruncationHints(jsonShape string, notable []string, maxBytes int) string {
	if jsonShape == "" && len(notable) == 0 {
		return ""
	}
	var b strings.Builder
	if jsonShape != "" {
		b.WriteString("Shape: " + jsonShape + "\n")
	}
	if len(notable) > 0 {
		b.WriteString("Notable middle lines:\n")
		b.WriteString(strings.Join(notable, "\n"))
		b.WriteByte('\n')
	}
	out := b.String()
	if maxBytes > 0 && len(out) > maxBytes {
		if maxBytes == 1 {
			return ""
		}
		return strings.TrimRight(runetrim.Cut(out, maxBytes-1), "\n") + "\n"
	}
	return out
}
