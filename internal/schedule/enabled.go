package schedule

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"

	"primeradiant.com/evener/execsupport/fsatomic"
)

var errUnterminatedMultiline = errors.New("unterminated multiline string")

// SetEnabledFile patches only the root-level `enabled` value in the TOML file
// at path, preserving all other bytes (comments, whitespace, layout). When a
// file omits the root `enabled` key and enabled is false, it inserts a root
// `enabled = false` line without disturbing existing bytes.
func SetEnabledFile(path string, enabled bool) error {
	src, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	perm := os.FileMode(stateFileMode)
	if info, statErr := os.Stat(path); statErr == nil && info.Mode().Perm() != 0 {
		perm = info.Mode().Perm()
	}

	out, changed, err := patchEnabledTOML(src, enabled)
	if err != nil {
		return fmt.Errorf("patch enabled in %s: %w", path, err)
	}
	if !changed {
		return nil
	}
	if err := fsatomic.Write(path, out, perm); err != nil && !errors.Is(err, fsatomic.ErrPublished) {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// ReadRootEnabled lexically reads an explicit root-level `enabled` boolean
// from the TOML file at path without parsing the whole file. It returns nil
// when the file cannot be read or contains no valid root boolean `enabled` key,
// and tolerates syntax errors on unrelated root lines so a broken file with
// `enabled = false` still disables its job.
func ReadRootEnabled(path string) *bool {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	match, err := findRootEnabled(src, true)
	if err != nil || !match.found || match.malformed {
		return nil
	}
	v := match.value
	return &v
}

type rootEnabledMatch struct {
	found            bool
	malformed        bool
	valStart, valEnd int
	value            bool
	firstTableOffset int
}

func findRootEnabled(src []byte, tolerant bool) (rootEnabledMatch, error) {
	i := 0
	if bytes.HasPrefix(src, []byte{0xEF, 0xBB, 0xBF}) {
		i = 3
	}

	firstTableOffset := -1
	for i < len(src) {
		lineStart := i
		i = skipHorizWS(src, i)
		if i >= len(src) {
			break
		}
		if src[i] == '\n' || src[i] == '\r' {
			i = skipNewline(src, i)
			continue
		}
		if src[i] == '#' {
			i = skipNewline(src, skipToEOL(src, i))
			continue
		}
		if src[i] == '[' {
			firstTableOffset = lineStart
			break
		}

		key, isDotted, next, err := scanTOMLKey(src, i)
		if err != nil {
			if tolerant {
				i = skipNewline(src, skipToEOL(src, lineStart))
				continue
			}
			return rootEnabledMatch{}, err
		}
		pos := skipHorizWS(src, next)
		if pos >= len(src) || src[pos] != '=' {
			if tolerant {
				i = skipNewline(src, skipToEOL(src, lineStart))
				continue
			}
			return rootEnabledMatch{}, errors.New("expected '=' after key")
		}
		valStart := skipHorizWS(src, pos+1)
		valEnd, err := scanTOMLValue(src, valStart)
		if err != nil {
			if tolerant {
				if !isDotted && key == "enabled" {
					return rootEnabledMatch{
						found:            true,
						malformed:        true,
						valStart:         valStart,
						valEnd:           trimTrailingHorizWS(src, valStart, skipToEOL(src, lineStart)),
						firstTableOffset: -1,
					}, nil
				}
				if errors.Is(err, errUnterminatedMultiline) {
					// An unterminated multiline string consumes the rest of the
					// file; stop scanning so body lines cannot look like root
					// keys, and place any Disable insertion before this line.
					firstTableOffset = lineStart
					break
				}
				i = skipNewline(src, skipToEOL(src, lineStart))
				continue
			}
			return rootEnabledMatch{}, err
		}

		if !isDotted && key == "enabled" {
			trail := skipHorizWS(src, valEnd)
			cleanTrail := trail >= len(src) || src[trail] == '\r' || src[trail] == '\n' || src[trail] == '#'
			cur := string(src[valStart:valEnd])
			if cleanTrail && (cur == "true" || cur == "false") {
				return rootEnabledMatch{
					found:            true,
					valStart:         valStart,
					valEnd:           valEnd,
					value:            cur == "true",
					firstTableOffset: -1,
				}, nil
			}
			if !tolerant {
				return rootEnabledMatch{}, fmt.Errorf("root enabled value %q is not a boolean", cur)
			}
			replaceEnd := valEnd
			if !cleanTrail {
				eol := skipToEOL(src, valEnd)
				stop := eol
				if idx := bytes.IndexByte(src[valEnd:eol], '#'); idx >= 0 {
					stop = valEnd + idx
				}
				replaceEnd = trimTrailingHorizWS(src, valStart, stop)
			}
			return rootEnabledMatch{
				found:            true,
				malformed:        true,
				valStart:         valStart,
				valEnd:           replaceEnd,
				firstTableOffset: -1,
			}, nil
		}

		i = skipNewline(src, skipToEOL(src, valEnd))
	}

	return rootEnabledMatch{firstTableOffset: firstTableOffset}, nil
}

func patchEnabledTOML(src []byte, enabled bool) ([]byte, bool, error) {
	// Disabling tolerates syntax errors on unrelated root lines so a broken
	// file can still be disabled without altering the user's broken edit.
	match, err := findRootEnabled(src, !enabled)
	if err != nil {
		return nil, false, err
	}
	if match.found {
		if !match.malformed && match.value == enabled {
			return src, false, nil
		}
		want := "false"
		if enabled {
			want = "true"
		}
		out := make([]byte, 0, len(src)-(match.valEnd-match.valStart)+len(want))
		out = append(out, src[:match.valStart]...)
		out = append(out, want...)
		out = append(out, src[match.valEnd:]...)
		return out, true, nil
	}

	// No root `enabled` key exists. Omitting `enabled` already defaults to true.
	if enabled {
		return src, false, nil
	}

	eol := "\n"
	if bytes.Contains(src, []byte("\r\n")) {
		eol = "\r\n"
	}
	insertion := "enabled = false" + eol

	firstTableOffset := match.firstTableOffset
	if firstTableOffset >= 0 {
		prefix := ""
		if firstTableOffset > 0 && src[firstTableOffset-1] != '\n' {
			prefix = eol
		}
		out := make([]byte, 0, len(src)+len(prefix)+len(insertion))
		out = append(out, src[:firstTableOffset]...)
		out = append(out, prefix...)
		out = append(out, insertion...)
		out = append(out, src[firstTableOffset:]...)
		return out, true, nil
	}

	prefix := ""
	if len(src) > 0 && src[len(src)-1] != '\n' {
		prefix = eol
	}
	out := make([]byte, 0, len(src)+len(prefix)+len(insertion))
	out = append(out, src...)
	out = append(out, prefix...)
	out = append(out, insertion...)
	return out, true, nil
}

func scanTOMLKey(src []byte, start int) (first string, dotted bool, end int, err error) {
	seg, pos, err := scanTOMLKeySegment(src, start)
	if err != nil {
		return "", false, 0, err
	}
	first = seg
	for {
		wsEnd := skipHorizWS(src, pos)
		if wsEnd < len(src) && src[wsEnd] == '.' {
			dotted = true
			nextStart := skipHorizWS(src, wsEnd+1)
			_, pos, err = scanTOMLKeySegment(src, nextStart)
			if err != nil {
				return "", false, 0, err
			}
			continue
		}
		return first, dotted, pos, nil
	}
}

func scanTOMLKeySegment(src []byte, start int) (string, int, error) {
	if start >= len(src) {
		return "", 0, errors.New("unexpected end of input while scanning key")
	}
	switch src[start] {
	case '"':
		end, err := scanBasicString(src, start)
		if err != nil {
			return "", 0, err
		}
		unquoted, err := strconv.Unquote(string(src[start:end]))
		if err != nil {
			// Fall back to raw key bytes so unrelated quoted TOML keys with
			// escapes strconv.Unquote rejects still advance past the key.
			return string(src[start+1 : end-1]), end, nil //nolint:nilerr // deliberate fallback for unrelated quoted keys
		}
		return unquoted, end, nil
	case '\'':
		end, err := scanLiteralString(src, start)
		if err != nil {
			return "", 0, err
		}
		return string(src[start+1 : end-1]), end, nil
	default:
		i := start
		for i < len(src) && isBareKeyChar(src[i]) {
			i++
		}
		if i == start {
			return "", 0, fmt.Errorf("invalid key character %q", src[start])
		}
		return string(src[start:i]), i, nil
	}
}

func isBareKeyChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

func scanTOMLValue(src []byte, start int) (int, error) {
	if start >= len(src) {
		return 0, errors.New("missing value")
	}
	switch src[start] {
	case '"':
		if start+2 < len(src) && src[start+1] == '"' && src[start+2] == '"' {
			return scanMultilineBasicString(src, start)
		}
		return scanBasicString(src, start)
	case '\'':
		if start+2 < len(src) && src[start+1] == '\'' && src[start+2] == '\'' {
			return scanMultilineLiteralString(src, start)
		}
		return scanLiteralString(src, start)
	case '[':
		return scanBracketed(src, start, '[', ']')
	case '{':
		return scanBracketed(src, start, '{', '}')
	default:
		i := start
		for i < len(src) {
			switch src[i] {
			case ' ', '\t', '#', '\r', '\n':
				return i, nil
			}
			i++
		}
		return i, nil
	}
}

func scanBasicString(src []byte, start int) (int, error) {
	i := start + 1
	for i < len(src) {
		switch src[i] {
		case '\\':
			if i+1 >= len(src) || src[i+1] == '\n' || src[i+1] == '\r' {
				return 0, errors.New("unterminated basic string")
			}
			i += 2
		case '"':
			return i + 1, nil
		case '\n', '\r':
			return 0, errors.New("unterminated basic string")
		default:
			i++
		}
	}
	return 0, errors.New("unterminated basic string")
}

func scanLiteralString(src []byte, start int) (int, error) {
	i := start + 1
	for i < len(src) {
		switch src[i] {
		case '\'':
			return i + 1, nil
		case '\n', '\r':
			return 0, errors.New("unterminated literal string")
		default:
			i++
		}
	}
	return 0, errors.New("unterminated literal string")
}

func scanMultilineBasicString(src []byte, start int) (int, error) {
	i := start + 3
	for i < len(src) {
		if src[i] == '\\' {
			i += 2
			continue
		}
		if src[i] == '"' && i+2 < len(src) && src[i+1] == '"' && src[i+2] == '"' {
			q := 3
			for i+q < len(src) && src[i+q] == '"' && q < 5 {
				q++
			}
			return i + q, nil
		}
		i++
	}
	return 0, fmt.Errorf("%w: basic", errUnterminatedMultiline)
}

func scanMultilineLiteralString(src []byte, start int) (int, error) {
	i := start + 3
	for i < len(src) {
		if src[i] == '\'' && i+2 < len(src) && src[i+1] == '\'' && src[i+2] == '\'' {
			q := 3
			for i+q < len(src) && src[i+q] == '\'' && q < 5 {
				q++
			}
			return i + q, nil
		}
		i++
	}
	return 0, fmt.Errorf("%w: literal", errUnterminatedMultiline)
}

func scanBracketed(src []byte, start int, openCh, closeCh byte) (int, error) {
	depth := 1
	i := start + 1
	for i < len(src) {
		ch := src[i]
		switch {
		case ch == '#' && openCh == '[':
			i = skipToEOL(src, i)
		case ch == '"' && i+2 < len(src) && src[i+1] == '"' && src[i+2] == '"':
			next, err := scanMultilineBasicString(src, i)
			if err != nil {
				return 0, err
			}
			i = next
		case ch == '\'' && i+2 < len(src) && src[i+1] == '\'' && src[i+2] == '\'':
			next, err := scanMultilineLiteralString(src, i)
			if err != nil {
				return 0, err
			}
			i = next
		case ch == '"':
			next, err := scanBasicString(src, i)
			if err != nil {
				return 0, err
			}
			i = next
		case ch == '\'':
			next, err := scanLiteralString(src, i)
			if err != nil {
				return 0, err
			}
			i = next
		case ch == openCh:
			depth++
			i++
		case ch == closeCh:
			depth--
			i++
			if depth == 0 {
				return i, nil
			}
		default:
			i++
		}
	}
	return 0, fmt.Errorf("unterminated %c...%c", openCh, closeCh)
}

func trimTrailingHorizWS(src []byte, start, end int) int {
	for end > start && (src[end-1] == ' ' || src[end-1] == '\t') {
		end--
	}
	return end
}

func skipHorizWS(src []byte, i int) int {
	for i < len(src) && (src[i] == ' ' || src[i] == '\t') {
		i++
	}
	return i
}

func skipToEOL(src []byte, i int) int {
	for i < len(src) && src[i] != '\n' && src[i] != '\r' {
		i++
	}
	return i
}

func skipNewline(src []byte, i int) int {
	if i < len(src) && src[i] == '\r' {
		i++
	}
	if i < len(src) && src[i] == '\n' {
		i++
	}
	return i
}
