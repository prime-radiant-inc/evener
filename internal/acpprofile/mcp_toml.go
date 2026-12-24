package acpprofile

import (
	"bytes"
	"strings"
)

// patchMCPModeTOML surgically updates [mcp.<id>] mode in raw TOML bytes while
// leaving comments, commented-out sections, sibling tables, and formatting
// intact. ok is false when [mcp.<id>] is represented in a non-standard table
// form (such as an inline table under [mcp]) that cannot be edited line-by-line.
func patchMCPModeTOML(raw []byte, id, mode string, hadBlock bool) ([]byte, bool) {
	newline := "\n"
	if bytes.Contains(raw, []byte("\r\n")) {
		newline = "\r\n"
	}
	text := string(raw)
	hadTrailingNewline := strings.HasSuffix(text, "\n")
	trimmed := strings.TrimSuffix(text, newline)
	if trimmed == text {
		trimmed = strings.TrimSuffix(text, "\n")
	}
	var lines []string
	if len(raw) > 0 {
		lines = strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n")
	}

	headerIdx := -1
	sectionEnd := len(lines)
	multiline := ""
	for i, line := range lines {
		if multiline != "" {
			multiline = advanceTOMLMultiline(line, multiline)
			continue
		}
		if segs, isArray, isHeader := parseTOMLTableHeader(line); isHeader {
			if headerIdx >= 0 {
				sectionEnd = i
				break
			}
			if !isArray && len(segs) == 2 && segs[0] == "mcp" && segs[1] == id {
				headerIdx = i
			}
		}
		multiline = advanceTOMLMultiline(line, "")
	}

	if headerIdx < 0 {
		if hadBlock {
			// The block exists via inline-table or dotted-key syntax rather than
			// a standard [mcp.<id>] header; caller falls back to structured encode.
			return nil, false
		}
		if mode != MCPModeFull {
			return raw, true
		}
		var out bytes.Buffer
		out.Write(raw)
		if len(raw) > 0 {
			if !hadTrailingNewline {
				out.WriteString(newline)
			}
			if !bytes.HasSuffix(out.Bytes(), []byte(newline+newline)) {
				out.WriteString(newline)
			}
		}
		out.WriteString("[mcp.")
		out.WriteString(id)
		out.WriteString("]")
		out.WriteString(newline)
		out.WriteString(`mode = "full"`)
		out.WriteString(newline)
		return out.Bytes(), true
	}

	modeLineIdx := -1
	hasOtherKeys := false
	lastKeyOrHeaderIdx := headerIdx
	multiline = ""
	for i := headerIdx + 1; i < sectionEnd; i++ {
		line := lines[i]
		if multiline != "" {
			multiline = advanceTOMLMultiline(line, multiline)
			continue
		}
		key, isKey := parseTOMLAssignmentKey(line)
		nextMultiline := advanceTOMLMultiline(line, "")
		if isKey {
			if key == "mode" {
				if nextMultiline != "" {
					// Multiline value on mode: let structured fallback handle it.
					return nil, false
				}
				modeLineIdx = i
			} else {
				hasOtherKeys = true
			}
			lastKeyOrHeaderIdx = i
		}
		multiline = nextMultiline
	}

	switch mode {
	case MCPModeFull:
		if modeLineIdx >= 0 {
			lines[modeLineIdx] = replaceTOMLModeValue(lines[modeLineIdx], MCPModeFull)
		} else {
			insertAt := lastKeyOrHeaderIdx + 1
			lines = append(lines[:insertAt], append([]string{`mode = "full"`}, lines[insertAt:]...)...)
		}
	case MCPModeTraditional:
		if modeLineIdx < 0 {
			return nil, false
		}
		lines = append(lines[:modeLineIdx], lines[modeLineIdx+1:]...)
		if !hasOtherKeys {
			// Remove the now-empty [mcp.<id>] header so decodeMCPBlock never sees
			// an empty table; keep any comments that lived under it.
			lines = append(lines[:headerIdx], lines[headerIdx+1:]...)
			// Clean up one redundant blank separator line left behind when the
			// removed header sat between sections or at the end of the file.
			if headerIdx > 0 && strings.TrimSpace(lines[headerIdx-1]) == "" &&
				(headerIdx >= len(lines) || strings.TrimSpace(lines[headerIdx]) == "") {
				lines = append(lines[:headerIdx-1], lines[headerIdx:]...)
			}
		}
	}

	if len(lines) == 0 {
		return nil, true
	}
	joined := strings.Join(lines, newline)
	if hadTrailingNewline || len(raw) == 0 {
		joined += newline
	}
	return []byte(joined), true
}

// parseTOMLTableHeader parses a [a.b] or [[a.b]] table header line outside
// multiline strings.
func parseTOMLTableHeader(line string) (segments []string, isArray bool, ok bool) {
	s := strings.TrimSpace(stripTOMLComment(line))
	if !strings.HasPrefix(s, "[") {
		return nil, false, false
	}
	if strings.HasPrefix(s, "[[") {
		if !strings.HasSuffix(s, "]]") {
			return nil, false, false
		}
		isArray = true
		s = strings.TrimSpace(s[2 : len(s)-2])
	} else {
		if !strings.HasSuffix(s, "]") {
			return nil, false, false
		}
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if s == "" {
		return nil, false, false
	}
	segs, ok := splitTOMLKeyPath(s)
	return segs, isArray, ok
}

// parseTOMLAssignmentKey returns the leading bare/quoted key of a single-key
// assignment line (`key = ...`). Dotted keys return ok=false so they stay
// untouched by single-key matching.
func parseTOMLAssignmentKey(line string) (string, bool) {
	s := strings.TrimSpace(stripTOMLComment(line))
	if s == "" || strings.HasPrefix(s, "[") {
		return "", false
	}
	eq := indexOutsideQuotes(s, '=')
	if eq <= 0 {
		return "", false
	}
	segs, ok := splitTOMLKeyPath(strings.TrimSpace(s[:eq]))
	if !ok || len(segs) != 1 {
		return "", false
	}
	return segs[0], true
}

// replaceTOMLModeValue preserves leading indentation and any trailing comment
// on an existing `mode = ...` line while setting its value to mode.
func replaceTOMLModeValue(line, mode string) string {
	indentLen := len(line) - len(strings.TrimLeft(line, " \t"))
	indent := line[:indentLen]
	comment := ""
	if idx := indexTOMLComment(line); idx >= 0 {
		// Preserve whitespace immediately before `#` when present.
		ws := idx
		for ws > indentLen && (line[ws-1] == ' ' || line[ws-1] == '\t') {
			ws--
		}
		comment = line[ws:]
	}
	return indent + `mode = "` + mode + `"` + comment
}

func stripTOMLComment(line string) string {
	if idx := indexTOMLComment(line); idx >= 0 {
		return line[:idx]
	}
	return line
}

func indexTOMLComment(line string) int {
	return indexOutsideQuotes(line, '#')
}

func indexOutsideQuotes(s string, target byte) int {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if quote == '"' && c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == target {
			return i
		}
	}
	return -1
}

// splitTOMLKeyPath splits a TOML dotted key (`mcp.pi`, `mcp."pi"`, etc.).
func splitTOMLKeyPath(s string) ([]string, bool) {
	var segs []string
	i := 0
	for {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			return nil, false
		}
		var seg string
		switch s[i] {
		case '"':
			i++
			var b strings.Builder
			closed := false
			for i < len(s) {
				if s[i] == '\\' && i+1 < len(s) {
					i++
					b.WriteByte(s[i])
					i++
					continue
				}
				if s[i] == '"' {
					i++
					closed = true
					break
				}
				b.WriteByte(s[i])
				i++
			}
			if !closed {
				return nil, false
			}
			seg = b.String()
		case '\'':
			i++
			start := i
			for i < len(s) && s[i] != '\'' {
				i++
			}
			if i >= len(s) {
				return nil, false
			}
			seg = s[start:i]
			i++
		default:
			start := i
			for i < len(s) && s[i] != '.' && s[i] != ' ' && s[i] != '\t' {
				i++
			}
			seg = s[start:i]
			if seg == "" {
				return nil, false
			}
		}
		segs = append(segs, seg)
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			return segs, true
		}
		if s[i] != '.' {
			return nil, false
		}
		i++
	}
}

// advanceTOMLMultiline tracks triple-quoted TOML multiline string state across
// lines so headers or keys inside multiline literals are never misparsed.
func advanceTOMLMultiline(line, delim string) string {
	for i := 0; i < len(line); {
		if delim != "" {
			if delim == `"""` && line[i] == '\\' && i+1 < len(line) {
				i += 2
				continue
			}
			if strings.HasPrefix(line[i:], delim) {
				i += 3
				delim = ""
				continue
			}
			i++
			continue
		}
		switch line[i] {
		case '#':
			return ""
		case '"':
			if strings.HasPrefix(line[i:], `"""`) {
				delim = `"""`
				i += 3
				continue
			}
			i++
			for i < len(line) {
				if line[i] == '\\' && i+1 < len(line) {
					i += 2
					continue
				}
				if line[i] == '"' {
					i++
					break
				}
				i++
			}
		case '\'':
			if strings.HasPrefix(line[i:], `'''`) {
				delim = `'''`
				i += 3
				continue
			}
			i++
			for i < len(line) && line[i] != '\'' {
				i++
			}
			if i < len(line) {
				i++
			}
		default:
			i++
		}
	}
	return delim
}
