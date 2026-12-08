package codeworker

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const wsIdent = "__evener_ws__"

type reservedGlobalBindingError struct {
	name string
}

func (e reservedGlobalBindingError) Error() string {
	return fmt.Sprintf("SyntaxError: cannot declare top-level binding %q — it is a reserved Code Mode runtime global; rename your variable (e.g. %q)", e.name, e.name+"Val")
}

// isReservedWorkspaceGlobal reports names that must not be promoted onto
// __evener_ws__, because cells run inside `with (__evener_ws__)` and binding
// one of these names shadows the runtime API for the rest of the session.
func isReservedWorkspaceGlobal(name string) bool {
	if strings.HasPrefix(name, "__evener") || name == "__cellSettled" || name == "__hostCall" {
		return true
	}
	switch name {
	case "tools", "artifacts", "llm", "agents", "workspace",
		"phase", "communicate", "console", "store", "load", "exit":
		return true
	}
	return false
}

// CompileCellMapped promotes top-level declarations into the persistent
// workspace object, wraps the cell body in an async IIFE with both synchronous
// `try { ... } finally { globalThis.__cellSettled = true; }` and outer
// `.then/.catch` settlement latches, and returns lineMap, where
// lineMap[compiledLine] (1-based) is the corresponding 1-based line number in
// the original cell code, or 0 for synthetic wrapper preamble/epilogue lines.
func CompileCellMapped(code string) (string, []int, error) {
	hoisted, hoistedLines, body, bodyLines, err := promoteTopLevelDeclarationsMapped(code)
	if err != nil {
		return "", nil, err
	}

	// Preamble is 5 lines:
	//   1: (async function(__evener_ws__) {
	//   2: var __evener_pending_ret__ = false;
	//   3: function __evener_ret__(v) { ... }
	//   4: with (__evener_ws__) {
	//   5: try {
	body = rewriteCellReturns(body)
	lineMap := make([]int, 1, 6+len(hoistedLines)+len(bodyLines)+14)
	lineMap = append(lineMap, 0, 0, 0, 0, 0)

	var b strings.Builder
	b.Grow(len(hoisted) + len(body) + 768)
	b.WriteString("(function(")
	b.WriteString(wsIdent)
	b.WriteString(") { const __evener_my_cell__ = (globalThis.__evener_active_cell__ = (globalThis.__evener_active_cell__ || 0) + 1); return (async function() {\nvar __evener_pending_ret__ = false;\nfunction __evener_ret__(v) { __evener_pending_ret__ = v != null && (typeof v === \"object\" || typeof v === \"function\") && typeof v.then === \"function\"; return v; }\nwith (")
	b.WriteString(wsIdent)
	b.WriteString(") {\ntry {\n")
	if hoisted != "" {
		b.WriteString(hoisted)
		lineMap = append(lineMap, hoistedLines...)
		if !strings.HasSuffix(hoisted, "\n") {
			b.WriteByte('\n')
		}
	}
	b.WriteString(body)
	lineMap = append(lineMap, bodyLines...)
	if body != "" && !strings.HasSuffix(body, "\n") {
		b.WriteByte('\n')
	}
	const epiloguePrefix = "} catch (__evener_e__) {\n__evener_pending_ret__ = false;\nthrow __evener_e__;\n} finally {\nif (!__evener_pending_ret__ && globalThis.__evener_active_cell__ === __evener_my_cell__) globalThis.__cellSettled = true;\n}\n}\n})().then(\nfunction(__evener_res__) {\nif (globalThis.__evener_active_cell__ !== __evener_my_cell__) return;\nglobalThis.__cellSettled = true;\nglobalThis.__evenerFinishResolve__(__evener_res__);\n},\nfunction(__evener_err__) {\nif (globalThis.__evener_active_cell__ !== __evener_my_cell__) return;\nglobalThis.__cellSettled = true;\nglobalThis.__evenerFinishReject__(__evener_err__);\n}\n);\n})(globalThis."
	const epilogueSuffix = ");\n"
	b.WriteString(epiloguePrefix)
	b.WriteString(wsIdent)
	b.WriteString(epilogueSuffix)
	epilogueLines := strings.Count(epiloguePrefix, "\n") + strings.Count(epilogueSuffix, "\n")
	for range epilogueLines {
		lineMap = append(lineMap, 0)
	}
	return b.String(), lineMap, nil
}

var (
	quickjsStackFrameRe = regexp.MustCompile(`^\s*at\s+([^\s(]+)\s+(\((<eval>|<input>|<bootstrap>):(\d+)(:\d+)?\))\s*$`)
	quickjsStackLocRe   = regexp.MustCompile(`\((?:<eval>|<input>):(\d+)(:\d+)?\)`)
)

func isBootstrapStackFrame(fnName, source string) bool {
	if source == "<bootstrap>" {
		return true
	}
	switch fnName {
	case "ToolError", "SchemaValidationError", "LimitError":
		return true
	}
	return strings.HasPrefix(fnName, "__evener")
}

// RemapCellStack rewrites QuickJS (<eval>:LINE[:COL]) stack frame locations
// back to original 1-based cell line numbers as (cell:LINE[:COL]), dropping
// internal bootstrap frames, out-of-range eval frames, and synthetic wrapper
// preamble/epilogue frames that map to line 0.
func RemapCellStack(errMsg string, lineMap []int) string {
	if errMsg == "" || len(lineMap) == 0 {
		return errMsg
	}
	lines := strings.Split(errMsg, "\n")
	out := make([]string, 0, len(lines))
	for i, line := range lines {
		if i == 0 {
			out = append(out, line)
			continue
		}
		if fm := quickjsStackFrameRe.FindStringSubmatchIndex(line); fm != nil {
			fnName := line[fm[2]:fm[3]]
			source := line[fm[6]:fm[7]]
			if isBootstrapStackFrame(fnName, source) {
				continue
			}
			compiledLine, err := strconv.Atoi(line[fm[8]:fm[9]])
			if err != nil || compiledLine <= 0 || compiledLine >= len(lineMap) {
				// Out-of-range <eval>/<input> line numbers belong to bootstrap code, not this cell.
				continue
			}
			origLine := lineMap[compiledLine]
			if origLine <= 0 {
				continue
			}
			col := ""
			if fm[10] >= 0 && fm[11] >= 0 {
				col = line[fm[10]:fm[11]]
			}
			out = append(out, line[:fm[4]]+fmt.Sprintf("(cell:%d%s)", origLine, col)+line[fm[5]:])
			continue
		}
		m := quickjsStackLocRe.FindStringSubmatchIndex(line)
		if m == nil {
			out = append(out, line)
			continue
		}
		compiledLine, err := strconv.Atoi(line[m[2]:m[3]])
		if err != nil || compiledLine <= 0 || compiledLine >= len(lineMap) {
			out = append(out, line)
			continue
		}
		origLine := lineMap[compiledLine]
		if origLine <= 0 {
			// Drop synthetic wrapper preamble/epilogue stack frames.
			continue
		}
		col := ""
		if m[4] >= 0 && m[5] >= 0 {
			col = line[m[4]:m[5]]
		}
		remapped := line[:m[0]] + fmt.Sprintf("(cell:%d%s)", origLine, col) + line[m[1]:]
		out = append(out, remapped)
	}
	return strings.Join(out, "\n")
}

func computeLineStarts(src string) []int {
	starts := []int{0}
	for i := range len(src) {
		if src[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

func lineAtOffset(starts []int, offset int) int {
	idx := sort.Search(len(starts), func(i int) bool {
		return starts[i] > offset
	})
	if idx <= 0 {
		return 1
	}
	return idx
}

type tokenKind int

const (
	tokEOF tokenKind = iota
	tokIdent
	tokNumber
	tokString
	tokTemplate     // `...` with no interpolation
	tokTemplateHead // `...${
	tokTemplateMid  // }...${
	tokTemplateTail // }...`
	tokRegex
	tokPunct
)

type jsToken struct {
	kind          tokenKind
	text          string
	start         int
	end           int
	nlBefore      bool
	closesControl bool // true for ')' that closed if/while/for/with condition
}

type delimFrame struct {
	ch        byte // '{', '(', '[', '`' (for template ${)
	isControl bool
}

func tokenizeJS(src string) ([]jsToken, error) {
	var toks []jsToken
	var stack []delimFrame
	n := len(src)
	i := 0
	nlBefore := false

	prevAllowsRegex := func() bool {
		if len(toks) == 0 {
			return true
		}
		prev := toks[len(toks)-1]
		switch prev.kind {
		case tokTemplateHead, tokTemplateMid:
			return true
		case tokIdent:
			// Member names such as `portfolio.return` are property accesses, not statement keywords.
			if len(toks) >= 2 && toks[len(toks)-2].kind == tokPunct &&
				(toks[len(toks)-2].text == "." || toks[len(toks)-2].text == "?.") {
				return false
			}
			switch prev.text {
			case "return", "throw", "case", "in", "of", "instanceof",
				"typeof", "void", "delete", "new", "yield", "await",
				"else", "do", "export", "default":
				return true
			}
			return false
		case tokPunct:
			switch prev.text {
			case "]", "++", "--":
				return false
			case ")":
				return prev.closesControl
			}
			return true
		default:
			return false
		}
	}

	scanTemplateChunk := func(start int, head bool) error {
		// i points right after opening '`' (if head) or '}' (if continuation).
		for i < n {
			c := src[i]
			if c == '\\' {
				i += 2
				if i > n {
					return errors.New("SyntaxError: unterminated template literal")
				}
				continue
			}
			if c == '`' {
				i++
				kind := tokTemplateTail
				if head {
					kind = tokTemplate
				}
				toks = append(toks, jsToken{kind: kind, text: src[start:i], start: start, end: i, nlBefore: nlBefore})
				nlBefore = false
				return nil
			}
			if c == '$' && i+1 < n && src[i+1] == '{' {
				i += 2
				kind := tokTemplateMid
				if head {
					kind = tokTemplateHead
				}
				toks = append(toks, jsToken{kind: kind, text: src[start:i], start: start, end: i, nlBefore: nlBefore})
				nlBefore = false
				stack = append(stack, delimFrame{ch: '`'})
				return nil
			}
			i++
		}
		return errors.New("SyntaxError: unterminated template literal")
	}

	for i < n {
		c := src[i]
		// Whitespace
		if c == ' ' || c == '\t' || c == '\v' || c == '\f' {
			i++
			continue
		}
		if c == '\n' || c == '\r' {
			nlBefore = true
			i++
			continue
		}
		// Unicode line separators U+2028 / U+2029 or NBSP
		if c >= 0x80 {
			r, sz := utf8.DecodeRuneInString(src[i:])
			if r == '\u2028' || r == '\u2029' {
				nlBefore = true
				i += sz
				continue
			}
			if r == '\u00a0' || r == '\ufeff' {
				i += sz
				continue
			}
		}

		// Line comment
		if c == '/' && i+1 < n && src[i+1] == '/' {
			i += 2
			for i < n && src[i] != '\n' && src[i] != '\r' {
				i++
			}
			continue
		}
		// Block comment
		if c == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			closed := false
			for i+1 < n {
				if src[i] == '\n' || src[i] == '\r' {
					nlBefore = true
				}
				if src[i] == '*' && src[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, errors.New("SyntaxError: unterminated block comment")
			}
			continue
		}

		// String literals
		if c == '\'' || c == '"' {
			start := i
			quote := c
			i++
			closed := false
			for i < n {
				ch := src[i]
				if ch == '\\' {
					i += 2
					continue
				}
				if ch == '\n' || ch == '\r' {
					return nil, errors.New("SyntaxError: unterminated string literal")
				}
				if ch == quote {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, errors.New("SyntaxError: unterminated string literal")
			}
			toks = append(toks, jsToken{kind: tokString, text: src[start:i], start: start, end: i, nlBefore: nlBefore})
			nlBefore = false
			continue
		}

		// Template literal start
		if c == '`' {
			start := i
			i++
			if err := scanTemplateChunk(start, true); err != nil {
				return nil, err
			}
			continue
		}

		// Regex literal (when '/' is not division)
		if c == '/' && prevAllowsRegex() {
			start := i
			i++
			inClass := false
			closed := false
			for i < n {
				ch := src[i]
				if ch == '\\' {
					i += 2
					continue
				}
				if ch == '\n' || ch == '\r' {
					return nil, errors.New("SyntaxError: unterminated regular expression")
				}
				if ch == '[' {
					inClass = true
				} else if ch == ']' {
					inClass = false
				} else if ch == '/' && !inClass {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, errors.New("SyntaxError: unterminated regular expression")
			}
			for i < n && isASCIIAlpha(src[i]) {
				i++
			}
			toks = append(toks, jsToken{kind: tokRegex, text: src[start:i], start: start, end: i, nlBefore: nlBefore})
			nlBefore = false
			continue
		}

		// Number literal
		if isASCIIDigit(c) || (c == '.' && i+1 < n && isASCIIDigit(src[i+1])) {
			start := i
			if c == '0' && i+1 < n && (src[i+1] == 'x' || src[i+1] == 'X' || src[i+1] == 'b' || src[i+1] == 'B' || src[i+1] == 'o' || src[i+1] == 'O') {
				i += 2
				for i < n && (isHexDigit(src[i]) || src[i] == '_') {
					i++
				}
			} else {
				for i < n && (isASCIIDigit(src[i]) || src[i] == '_') {
					i++
				}
				if i < n && src[i] == '.' {
					i++
					for i < n && (isASCIIDigit(src[i]) || src[i] == '_') {
						i++
					}
				}
				if i < n && (src[i] == 'e' || src[i] == 'E') {
					i++
					if i < n && (src[i] == '+' || src[i] == '-') {
						i++
					}
					for i < n && (isASCIIDigit(src[i]) || src[i] == '_') {
						i++
					}
				}
			}
			if i < n && src[i] == 'n' {
				i++
			}
			toks = append(toks, jsToken{kind: tokNumber, text: src[start:i], start: start, end: i, nlBefore: nlBefore})
			nlBefore = false
			continue
		}

		// Identifier / keyword
		if isIdentStart(src, i) {
			start := i
			_, sz := utf8.DecodeRuneInString(src[i:])
			i += sz
			for i < n && isIdentPart(src, i) {
				_, sz = utf8.DecodeRuneInString(src[i:])
				i += sz
			}
			toks = append(toks, jsToken{kind: tokIdent, text: src[start:i], start: start, end: i, nlBefore: nlBefore})
			nlBefore = false
			continue
		}

		// Closing '}' might resume a template literal.
		if c == '}' {
			if len(stack) == 0 {
				return nil, errors.New("SyntaxError: unexpected token '}'")
			}
			top := stack[len(stack)-1]
			if top.ch == '`' {
				stack = stack[:len(stack)-1]
				start := i
				i++
				if err := scanTemplateChunk(start, false); err != nil {
					return nil, err
				}
				continue
			}
			if top.ch != '{' {
				return nil, errors.New("SyntaxError: unexpected token '}'")
			}
			stack = stack[:len(stack)-1]
			toks = append(toks, jsToken{kind: tokPunct, text: "}", start: i, end: i + 1, nlBefore: nlBefore})
			nlBefore = false
			i++
			continue
		}

		if c == '{' {
			stack = append(stack, delimFrame{ch: '{'})
			toks = append(toks, jsToken{kind: tokPunct, text: "{", start: i, end: i + 1, nlBefore: nlBefore})
			nlBefore = false
			i++
			continue
		}
		if c == '(' {
			isCtrl := false
			if len(toks) > 0 && toks[len(toks)-1].kind == tokIdent {
				switch toks[len(toks)-1].text {
				case "if", "while", "for", "with", "switch", "catch":
					if len(toks) < 2 || toks[len(toks)-2].text != "." {
						isCtrl = true
					}
				case "await":
					// `for await (...)` is a control-flow header, not a method call.
					if len(toks) >= 2 && toks[len(toks)-2].kind == tokIdent && toks[len(toks)-2].text == "for" &&
						(len(toks) < 3 || toks[len(toks)-3].text != ".") {
						isCtrl = true
					}
				}
			}
			stack = append(stack, delimFrame{ch: '(', isControl: isCtrl})
			toks = append(toks, jsToken{kind: tokPunct, text: "(", start: i, end: i + 1, nlBefore: nlBefore})
			nlBefore = false
			i++
			continue
		}
		if c == ')' {
			if len(stack) == 0 || stack[len(stack)-1].ch != '(' {
				return nil, errors.New("SyntaxError: unexpected token ')'")
			}
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			toks = append(toks, jsToken{kind: tokPunct, text: ")", start: i, end: i + 1, nlBefore: nlBefore, closesControl: top.isControl})
			nlBefore = false
			i++
			continue
		}
		if c == '[' {
			stack = append(stack, delimFrame{ch: '['})
			toks = append(toks, jsToken{kind: tokPunct, text: "[", start: i, end: i + 1, nlBefore: nlBefore})
			nlBefore = false
			i++
			continue
		}
		if c == ']' {
			if len(stack) == 0 || stack[len(stack)-1].ch != '[' {
				return nil, errors.New("SyntaxError: unexpected token ']'")
			}
			stack = stack[:len(stack)-1]
			toks = append(toks, jsToken{kind: tokPunct, text: "]", start: i, end: i + 1, nlBefore: nlBefore})
			nlBefore = false
			i++
			continue
		}

		// Multi-character punctuators
		start := i
		punct := matchPunct(src[i:])
		i += len(punct)
		toks = append(toks, jsToken{kind: tokPunct, text: punct, start: start, end: i, nlBefore: nlBefore})
		nlBefore = false
	}

	if len(stack) > 0 {
		return nil, fmt.Errorf("SyntaxError: unexpected end of input (unclosed '%c')", stack[len(stack)-1].ch)
	}
	toks = append(toks, jsToken{kind: tokEOF, start: n, end: n, nlBefore: nlBefore})
	return toks, nil
}

func matchPunct(s string) string {
	if len(s) >= 4 && s[:4] == ">>>=" {
		return ">>>="
	}
	if len(s) >= 3 {
		switch s[:3] {
		case "===", "!==", ">>>", "<<=", ">>=", "**=", "&&=", "||=", "??=", "...":
			return s[:3]
		}
	}
	if len(s) >= 2 {
		switch s[:2] {
		case "==", "!=", "<=", ">=", "<<", ">>", "**", "&&", "||", "??",
			"++", "--", "=>", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=":
			return s[:2]
		case "?.":
			if len(s) < 3 || !isASCIIDigit(s[2]) {
				return "?."
			}
		}
	}
	return s[:1]
}

func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }
func isASCIIAlpha(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') }
func isHexDigit(b byte) bool {
	return isASCIIDigit(b) || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isIdentStart(s string, i int) bool {
	b := s[i]
	if isASCIIAlpha(b) || b == '_' || b == '$' {
		return true
	}
	if b >= 0x80 {
		r, _ := utf8.DecodeRuneInString(s[i:])
		return r != utf8.RuneError && r != '\u2028' && r != '\u2029' && r != '\u00a0' && r != '\ufeff'
	}
	return false
}

func isIdentPart(s string, i int) bool {
	return isASCIIDigit(s[i]) || isIdentStart(s, i)
}

type cellParser struct {
	src          string
	lineStarts   []int
	toks         []jsToken
	pos          int
	hoisted      strings.Builder
	hoistedLines []int
	body         strings.Builder
	bodyLines    []int
}

func (p *cellParser) appendSection(dst *strings.Builder, lines *[]int, startTok int, text string) {
	orig := 1
	if startTok >= 0 && startTok < len(p.toks) {
		orig = lineAtOffset(p.lineStarts, p.toks[startTok].start)
	}
	dst.WriteString(text)
	if !strings.HasSuffix(text, "\n") {
		dst.WriteByte('\n')
	}
	trimmed := strings.TrimSuffix(text, "\n")
	count := strings.Count(trimmed, "\n") + 1
	for k := range count {
		*lines = append(*lines, orig+k)
	}
}

func (p *cellParser) appendHoisted(startTok int, text string) {
	p.appendSection(&p.hoisted, &p.hoistedLines, startTok, text)
}

func (p *cellParser) appendBody(startTok int, text string) {
	p.appendSection(&p.body, &p.bodyLines, startTok, text)
}

func promoteTopLevelDeclarationsMapped(code string) (string, []int, string, []int, error) {
	toks, err := tokenizeJS(code)
	if err != nil {
		return "", nil, "", nil, err
	}
	p := &cellParser{src: code, lineStarts: computeLineStarts(code), toks: toks}
	for p.cur().kind != tokEOF {
		if err := p.parseTopLevelStatement(); err != nil {
			return "", nil, "", nil, err
		}
	}
	return p.hoisted.String(), p.hoistedLines, p.body.String(), p.bodyLines, nil
}

// rewriteCellReturns wraps return expressions belonging to the cell's top-level
// async IIFE (skipping nested function, arrow, class, and object method bodies)
// in __evener_ret__((...)) without altering line numbers. That lets the cell's
// finally block defer __cellSettled when a promise/thenable is returned directly
// while preserving synchronous fencing for plain returns.
func rewriteCellReturns(src string) string {
	if !strings.Contains(src, "return") {
		return src
	}
	toks, err := tokenizeJS(src)
	if err != nil {
		return src
	}
	p := &cellParser{src: src, toks: toks}
	var out strings.Builder
	copied := 0
	for p.cur().kind != tokEOF {
		t := p.cur()
		prev := p.peek(-1)
		afterMember := prev.kind == tokPunct && (prev.text == "." || prev.text == "?.")

		// Skip nested function bodies completely (ignore object property keys like `{ function: ... }`).
		if t.kind == tokIdent && t.text == "function" && !afterMember {
			next := p.peek(1)
			if next.kind != tokPunct || next.text != ":" {
				p.pos++
				if p.cur().kind == tokPunct && p.cur().text == "*" {
					p.pos++
				}
				if p.cur().kind == tokIdent {
					p.pos++
				}
				if p.cur().kind == tokPunct && p.cur().text == "(" {
					if p.skipBalanced() != nil {
						break
					}
				}
				if p.cur().kind == tokPunct && p.cur().text == "{" {
					if p.skipBalanced() != nil {
						break
					}
				}
				continue
			}
		}

		// Skip class declaration/expression bodies completely (ignore object
		// property keys `{ class: ... }` and method names `{ class() {} }`).
		if t.kind == tokIdent && t.text == "class" && !afterMember {
			next := p.peek(1)
			if next.kind == tokIdent || (next.kind == tokPunct && next.text == "{") {
				p.pos++
				for p.cur().kind != tokEOF {
					ct := p.cur()
					if ct.kind == tokPunct && ct.text == "{" {
						if p.skipBalanced() != nil {
							return src
						}
						break
					}
					if ct.kind == tokPunct && (ct.text == "(" || ct.text == "[") {
						if p.skipBalanced() != nil {
							return src
						}
						continue
					}
					p.pos++
				}
				continue
			}
		}

		// Skip arrow function block bodies completely.
		if t.kind == tokPunct && t.text == "=>" {
			p.pos++
			if p.cur().kind == tokPunct && p.cur().text == "{" {
				if p.skipBalanced() != nil {
					break
				}
			}
			continue
		}

		// Skip object/shorthand method bodies: `)` not closing a control header followed by `{`.
		if t.kind == tokPunct && t.text == ")" && !t.closesControl && p.peek(1).kind == tokPunct && p.peek(1).text == "{" {
			p.pos++
			if p.skipBalanced() != nil {
				break
			}
			continue
		}

		// Rewrite top-level cell `return <expr>`.
		if t.kind == tokIdent && t.text == "return" && !afterMember {
			next := p.peek(1)
			// Skip object/iterator shorthand methods named `return(...) { ... }`.
			if next.kind == tokPunct && next.text == "(" {
				saved := p.pos
				p.pos++ // now at '('
				if p.skipBalanced() == nil && p.cur().kind == tokPunct && p.cur().text == "{" {
					if p.skipBalanced() != nil {
						break
					}
					continue
				}
				p.pos = saved
			}
			isPropKey := next.kind == tokPunct && next.text == ":"
			isBare := next.kind == tokEOF || next.nlBefore || (next.kind == tokPunct && (next.text == ";" || next.text == "}"))
			if !isPropKey && !isBare {
				exprStartTok := p.pos + 1
				p.pos = exprStartTok
				p.scanExpression(false)
				exprEndTok := p.pos
				if exprEndTok > exprStartTok {
					exprStartByte := toks[exprStartTok].start
					exprEndByte := toks[exprEndTok-1].end
					out.WriteString(src[copied:exprStartByte])
					out.WriteString("__evener_ret__((")
					out.WriteString(src[exprStartByte:exprEndByte])
					out.WriteString("))")
					copied = exprEndByte
				}
				continue
			}
		}

		p.pos++
	}
	if copied == 0 {
		return src
	}
	out.WriteString(src[copied:])
	return out.String()
}

func (p *cellParser) cur() jsToken {
	if p.pos >= len(p.toks) {
		return jsToken{kind: tokEOF, start: len(p.src), end: len(p.src)}
	}
	return p.toks[p.pos]
}

func (p *cellParser) peek(offset int) jsToken {
	idx := p.pos + offset
	if idx < 0 || idx >= len(p.toks) {
		return jsToken{kind: tokEOF, start: len(p.src), end: len(p.src)}
	}
	return p.toks[idx]
}

func (p *cellParser) slice(startTok, endTok int) string {
	if startTok >= endTok || startTok >= len(p.toks) {
		return ""
	}
	s := p.toks[startTok].start
	e := p.toks[endTok-1].end
	return p.src[s:e]
}

// skipBalanced advances from an opening '(', '[', '{', or tokTemplateHead to
// the token immediately after its matching closing delimiter.
func (p *cellParser) skipBalanced() error {
	depth := 0
	for p.cur().kind != tokEOF {
		t := p.cur()
		if t.kind == tokTemplateHead || (t.kind == tokPunct && (t.text == "(" || t.text == "[" || t.text == "{")) {
			depth++
		} else if t.kind == tokTemplateTail || (t.kind == tokPunct && (t.text == ")" || t.text == "]" || t.text == "}")) {
			depth--
			p.pos++
			if depth == 0 {
				return nil
			}
			continue
		}
		p.pos++
	}
	return errors.New("SyntaxError: unexpected end of input")
}

func (p *cellParser) parseTopLevelStatement() error {
	t := p.cur()
	if t.kind == tokPunct && t.text == ";" {
		p.appendBody(p.pos, ";")
		p.pos++
		return nil
	}

	// Hoisted function declaration: [async] function [*] <name>(...) { ... }
	if p.isFunctionDecl() {
		return p.parseFunctionDecl()
	}

	// Class declaration: class <name> [extends ...] { ... }
	if t.kind == tokIdent && t.text == "class" && p.peek(1).kind == tokIdent && p.peek(1).text != "extends" {
		return p.parseClassDecl()
	}

	// Variable declaration: const / let / var
	if p.isVarDecl() {
		return p.parseVarDecl()
	}

	// Control-flow / block statements copied verbatim without descending into nested declarations.
	return p.copyUntilStmtEnd()
}

func (p *cellParser) isFunctionDecl() bool {
	idx := p.pos
	if p.toks[idx].kind == tokIdent && p.toks[idx].text == "async" {
		next := p.peek(1)
		if next.nlBefore || next.kind != tokIdent || next.text != "function" {
			return false
		}
		idx++
	}
	if p.toks[idx].kind != tokIdent || p.toks[idx].text != "function" {
		return false
	}
	idx++
	if idx < len(p.toks) && p.toks[idx].kind == tokPunct && p.toks[idx].text == "*" {
		idx++
	}
	return idx < len(p.toks) && p.toks[idx].kind == tokIdent
}

func (p *cellParser) parseFunctionDecl() error {
	start := p.pos
	if p.cur().text == "async" {
		p.pos++
	}
	p.pos++ // function
	if p.cur().kind == tokPunct && p.cur().text == "*" {
		p.pos++
	}
	name := p.cur().text
	if isReservedWorkspaceGlobal(name) {
		return reservedGlobalBindingError{name: name}
	}
	p.pos++ // name
	if p.cur().kind != tokPunct || p.cur().text != "(" {
		// Fall back to verbatim copy so QuickJS reports exact SyntaxError.
		p.pos = start
		return p.copyUntilStmtEnd()
	}
	if err := p.skipBalanced(); err != nil {
		return err
	}
	if p.cur().kind != tokPunct || p.cur().text != "{" {
		p.pos = start
		return p.copyUntilStmtEnd()
	}
	if err := p.skipBalanced(); err != nil {
		return err
	}
	fnSrc := p.slice(start, p.pos)
	p.appendHoisted(start, wsIdent+"."+name+" = "+fnSrc+";")
	return nil
}

func (p *cellParser) parseClassDecl() error {
	start := p.pos
	p.pos++ // class
	name := p.cur().text
	if isReservedWorkspaceGlobal(name) {
		return reservedGlobalBindingError{name: name}
	}
	p.pos++ // name
	// Scan until top-level '{' opening the class body.
	for p.cur().kind != tokEOF {
		t := p.cur()
		if t.kind == tokPunct && t.text == "{" {
			if err := p.skipBalanced(); err != nil {
				return err
			}
			clsSrc := p.slice(start, p.pos)
			p.appendBody(start, ";("+wsIdent+"."+name+" = "+clsSrc+");")
			return nil
		}
		if t.kind == tokPunct && (t.text == "(" || t.text == "[") || t.kind == tokTemplateHead {
			if err := p.skipBalanced(); err != nil {
				return err
			}
			continue
		}
		p.pos++
	}
	p.pos = start
	return p.copyUntilStmtEnd()
}

func (p *cellParser) isVarDecl() bool {
	t := p.cur()
	if t.kind != tokIdent {
		return false
	}
	switch t.text {
	case "const", "var":
		return true
	case "let":
		next := p.peek(1)
		if next.kind == tokIdent {
			return true
		}
		if next.kind == tokPunct && (next.text == "{" || next.text == "[") {
			return true
		}
		return false
	default:
		return false
	}
}

// writeGapNewlines emits the exact number of source newlines between prevEnd
// and nextStart so compiled declarations preserve 1:1 line numbers with source.
func (p *cellParser) writeGapNewlines(b *strings.Builder, prevEnd, nextStart int) {
	if prevEnd < 0 || nextStart <= prevEnd || nextStart > len(p.src) {
		return
	}
	for range strings.Count(p.src[prevEnd:nextStart], "\n") {
		b.WriteByte('\n')
	}
}

func (p *cellParser) parseVarDecl() error {
	declStart := p.pos
	declKind := p.cur().text // const, let, var
	lastEnd := p.cur().end
	p.pos++ // consume keyword

	var b strings.Builder
	b.WriteString(";(")
	first := true
	for {
		if !first {
			b.WriteString(", ")
		}
		first = false
		p.writeGapNewlines(&b, lastEnd, p.cur().start)

		patStr, simpleIdent, err := p.parseBindingPattern()
		if err != nil {
			if _, ok := errors.AsType[reservedGlobalBindingError](err); ok {
				return err
			}
			// Fall back to verbatim slice so QuickJS surfaces the exact SyntaxError.
			p.pos = declStart
			return p.copyUntilStmtEnd()
		}
		patEnd := p.toks[p.pos-1].end

		if p.cur().kind == tokPunct && p.cur().text == "=" {
			p.pos++ // consume '='
			initStart := p.pos
			p.scanExpression(true)
			b.WriteByte('(')
			b.WriteString(patStr)
			b.WriteString(" = ")
			if initStart < p.pos {
				p.writeGapNewlines(&b, patEnd, p.toks[initStart].start)
				b.WriteString(p.slice(initStart, p.pos))
				lastEnd = p.toks[p.pos-1].end
			} else {
				lastEnd = patEnd
			}
			b.WriteByte(')')
		} else if simpleIdent != "" && declKind != "const" {
			if declKind == "var" {
				fmt.Fprintf(&b, "(%q in %s ? undefined : (%s.%s = undefined))", simpleIdent, wsIdent, wsIdent, simpleIdent)
			} else {
				b.WriteByte('(')
				b.WriteString(patStr)
				b.WriteString(" = undefined)")
			}
			lastEnd = patEnd
		} else {
			// Initializer-less const declarations (e.g. `const x;`) and
			// initializer-less destructuring declarations (`let [x];`, `var { a };`)
			// are SyntaxErrors in JS.
			if declKind == "const" {
				return errors.New("SyntaxError: missing initializer in const declaration")
			}
			return errors.New("SyntaxError: missing initializer in destructuring declaration")
		}

		if p.cur().kind == tokPunct && p.cur().text == "," {
			p.pos++
			continue
		}
		if p.cur().kind == tokPunct && p.cur().text == ";" {
			p.pos++
		}
		break
	}

	b.WriteString(");")
	p.appendBody(declStart, b.String())
	return nil
}

// parseBindingPattern rewrites a binding identifier, object pattern, or array
// pattern so every bound identifier targets __evener_ws__.<ident>.
func (p *cellParser) parseBindingPattern() (rewritten string, simpleIdent string, err error) {
	t := p.cur()
	if t.kind == tokIdent {
		if isReservedWorkspaceGlobal(t.text) {
			return "", "", reservedGlobalBindingError{name: t.text}
		}
		p.pos++
		return wsIdent + "." + t.text, t.text, nil
	}
	if t.kind == tokPunct && t.text == "{" {
		s, err := p.parseObjectPattern()
		return s, "", err
	}
	if t.kind == tokPunct && t.text == "[" {
		s, err := p.parseArrayPattern()
		return s, "", err
	}
	return "", "", fmt.Errorf("SyntaxError: expected binding pattern, got %q", t.text)
}

func (p *cellParser) parseObjectPattern() (string, error) {
	lastEnd := p.cur().end
	p.pos++ // consume '{'
	var b strings.Builder
	b.WriteByte('{')
	first := true
	for p.cur().kind != tokEOF {
		if p.cur().kind == tokPunct && p.cur().text == "}" {
			p.writeGapNewlines(&b, lastEnd, p.cur().start)
			p.pos++
			b.WriteByte('}')
			return b.String(), nil
		}
		if !first {
			b.WriteString(", ")
		}
		first = false
		p.writeGapNewlines(&b, lastEnd, p.cur().start)

		// Rest property: ...ident
		if p.cur().kind == tokPunct && p.cur().text == "..." {
			restEnd := p.cur().end
			p.pos++
			b.WriteString("...")
			p.writeGapNewlines(&b, restEnd, p.cur().start)
			sub, _, err := p.parseBindingPattern()
			if err != nil {
				return "", err
			}
			b.WriteString(sub)
			lastEnd = p.toks[p.pos-1].end
			if p.cur().kind == tokPunct && p.cur().text == "," {
				p.pos++
			}
			continue
		}

		// Computed property key: [expr]: pattern [= default]
		if p.cur().kind == tokPunct && p.cur().text == "[" {
			kStart := p.pos
			if err := p.skipBalanced(); err != nil {
				return "", err
			}
			b.WriteString(p.slice(kStart, p.pos))
			lastEnd = p.toks[p.pos-1].end
			if p.cur().kind != tokPunct || p.cur().text != ":" {
				return "", errors.New("SyntaxError: expected ':' after computed property in destructuring")
			}
			p.pos++
			b.WriteString(": ")
			p.writeGapNewlines(&b, lastEnd, p.cur().start)
			sub, _, err := p.parseBindingPattern()
			if err != nil {
				return "", err
			}
			b.WriteString(sub)
			lastEnd = p.toks[p.pos-1].end
			if p.cur().kind == tokPunct && p.cur().text == "=" {
				p.pos++
				dStart := p.pos
				p.scanPatternDefault('}')
				b.WriteString(" = ")
				if dStart < p.pos {
					p.writeGapNewlines(&b, lastEnd, p.toks[dStart].start)
					b.WriteString(p.slice(dStart, p.pos))
					lastEnd = p.toks[p.pos-1].end
				}
			}
			if p.cur().kind == tokPunct && p.cur().text == "," {
				p.pos++
			}
			continue
		}

		// String, number, or identifier property key
		keyTok := p.cur()
		if keyTok.kind != tokIdent && keyTok.kind != tokString && keyTok.kind != tokNumber {
			return "", fmt.Errorf("SyntaxError: unexpected property key %q in object destructuring", keyTok.text)
		}
		p.pos++
		lastEnd = keyTok.end

		if p.cur().kind == tokPunct && p.cur().text == ":" {
			// Explicit key: pattern [= default]
			p.pos++
			b.WriteString(keyTok.text)
			b.WriteString(": ")
			p.writeGapNewlines(&b, lastEnd, p.cur().start)
			sub, _, err := p.parseBindingPattern()
			if err != nil {
				return "", err
			}
			b.WriteString(sub)
			lastEnd = p.toks[p.pos-1].end
		} else if keyTok.kind == tokIdent {
			// Shorthand { a } or { a = def }
			if isReservedWorkspaceGlobal(keyTok.text) {
				return "", reservedGlobalBindingError{name: keyTok.text}
			}
			b.WriteString(keyTok.text)
			b.WriteString(": ")
			b.WriteString(wsIdent)
			b.WriteByte('.')
			b.WriteString(keyTok.text)
		} else {
			return "", errors.New("SyntaxError: expected ':' after literal key in object destructuring")
		}

		if p.cur().kind == tokPunct && p.cur().text == "=" {
			p.pos++
			dStart := p.pos
			p.scanPatternDefault('}')
			b.WriteString(" = ")
			if dStart < p.pos {
				p.writeGapNewlines(&b, lastEnd, p.toks[dStart].start)
				b.WriteString(p.slice(dStart, p.pos))
				lastEnd = p.toks[p.pos-1].end
			}
		}
		if p.cur().kind == tokPunct && p.cur().text == "," {
			p.pos++
		}
	}
	return "", errors.New("SyntaxError: unterminated object destructuring pattern")
}

func (p *cellParser) parseArrayPattern() (string, error) {
	lastEnd := p.cur().end
	p.pos++ // consume '['
	var b strings.Builder
	b.WriteByte('[')
	for p.cur().kind != tokEOF {
		if p.cur().kind == tokPunct && p.cur().text == "]" {
			p.writeGapNewlines(&b, lastEnd, p.cur().start)
			p.pos++
			b.WriteByte(']')
			return b.String(), nil
		}
		// Elision [ , b ]
		if p.cur().kind == tokPunct && p.cur().text == "," {
			p.writeGapNewlines(&b, lastEnd, p.cur().start)
			lastEnd = p.cur().end
			p.pos++
			b.WriteString(", ")
			continue
		}
		p.writeGapNewlines(&b, lastEnd, p.cur().start)
		// Rest element [...rest]
		if p.cur().kind == tokPunct && p.cur().text == "..." {
			restEnd := p.cur().end
			p.pos++
			b.WriteString("...")
			p.writeGapNewlines(&b, restEnd, p.cur().start)
			sub, _, err := p.parseBindingPattern()
			if err != nil {
				return "", err
			}
			b.WriteString(sub)
			lastEnd = p.toks[p.pos-1].end
			if p.cur().kind == tokPunct && p.cur().text == "," {
				p.writeGapNewlines(&b, lastEnd, p.cur().start)
				lastEnd = p.cur().end
				p.pos++
				b.WriteString(", ")
			}
			continue
		}
		sub, _, err := p.parseBindingPattern()
		if err != nil {
			return "", err
		}
		b.WriteString(sub)
		lastEnd = p.toks[p.pos-1].end
		if p.cur().kind == tokPunct && p.cur().text == "=" {
			p.pos++
			dStart := p.pos
			p.scanPatternDefault(']')
			b.WriteString(" = ")
			if dStart < p.pos {
				p.writeGapNewlines(&b, lastEnd, p.toks[dStart].start)
				b.WriteString(p.slice(dStart, p.pos))
				lastEnd = p.toks[p.pos-1].end
			}
		}
		if p.cur().kind == tokPunct && p.cur().text == "," {
			p.writeGapNewlines(&b, lastEnd, p.cur().start)
			lastEnd = p.cur().end
			p.pos++
			b.WriteString(", ")
		}
	}
	return "", errors.New("SyntaxError: unterminated array destructuring pattern")
}

// scanPatternDefault scans a destructuring default-value expression until ','
// or the enclosing closing delimiter ('}' or ']') at relative depth 0.
func (p *cellParser) scanPatternDefault(closeCh byte) {
	for p.cur().kind != tokEOF {
		t := p.cur()
		if t.kind == tokPunct && (t.text == "," || (len(t.text) == 1 && t.text[0] == closeCh)) {
			return
		}
		if t.kind == tokTemplateHead || (t.kind == tokPunct && (t.text == "(" || t.text == "[" || t.text == "{")) {
			_ = p.skipBalanced()
			continue
		}
		p.pos++
	}
}

// scanExpression scans a top-level expression stopping at ';', EOF, (optionally ','),
// or an ASI newline boundary at depth 0.
func (p *cellParser) scanExpression(stopAtComma bool) {
	hasPrev := false
	var prev jsToken
	for p.cur().kind != tokEOF {
		t := p.cur()
		if t.kind == tokPunct && (t.text == ";" || t.text == "}" || t.text == ")" || t.text == "]") {
			return
		}
		if stopAtComma && t.kind == tokPunct && t.text == "," {
			return
		}
		if hasPrev && t.nlBefore && tokenEndsExpression(prev) && !tokenContinuesExpression(t) {
			return
		}
		if t.kind == tokTemplateHead || (t.kind == tokPunct && (t.text == "(" || t.text == "[" || t.text == "{")) {
			_ = p.skipBalanced()
			prev = p.toks[p.pos-1]
			hasPrev = true
			continue
		}
		prev = t
		hasPrev = true
		p.pos++
	}
}

func (p *cellParser) copyUntilStmtEnd() error {
	start := p.pos
	if err := p.skipStatement(); err != nil {
		return err
	}
	p.appendBody(start, p.slice(start, p.pos))
	return nil
}

// skipStatement advances past one complete JS statement (including control-flow
// headers and nested blocks) so top-level scanning resumes cleanly at the next
// top-level statement boundary.
func (p *cellParser) skipStatement() error {
	t := p.cur()
	if t.kind == tokEOF {
		return nil
	}
	if t.kind == tokPunct && t.text == ";" {
		p.pos++
		return nil
	}
	if t.kind == tokPunct && t.text == "{" {
		return p.skipBalanced()
	}
	// Labeled statement: label: <stmt>
	if t.kind == tokIdent && p.peek(1).kind == tokPunct && p.peek(1).text == ":" {
		p.pos += 2
		return p.skipStatement()
	}
	if t.kind == tokIdent {
		switch t.text {
		case "if":
			p.pos++
			if p.cur().kind == tokPunct && p.cur().text == "(" {
				if err := p.skipBalanced(); err != nil {
					return err
				}
			}
			if err := p.skipStatement(); err != nil {
				return err
			}
			if p.cur().kind == tokIdent && p.cur().text == "else" {
				p.pos++
				return p.skipStatement()
			}
			return nil
		case "for":
			p.pos++
			if p.cur().kind == tokIdent && p.cur().text == "await" {
				p.pos++
			}
			if p.cur().kind == tokPunct && p.cur().text == "(" {
				if err := p.skipBalanced(); err != nil {
					return err
				}
			}
			return p.skipStatement()
		case "while", "with":
			p.pos++
			if p.cur().kind == tokPunct && p.cur().text == "(" {
				if err := p.skipBalanced(); err != nil {
					return err
				}
			}
			return p.skipStatement()
		case "do":
			p.pos++
			if err := p.skipStatement(); err != nil {
				return err
			}
			if p.cur().kind == tokIdent && p.cur().text == "while" {
				p.pos++
				if p.cur().kind == tokPunct && p.cur().text == "(" {
					if err := p.skipBalanced(); err != nil {
						return err
					}
				}
			}
			if p.cur().kind == tokPunct && p.cur().text == ";" {
				p.pos++
			}
			return nil
		case "switch":
			p.pos++
			if p.cur().kind == tokPunct && p.cur().text == "(" {
				if err := p.skipBalanced(); err != nil {
					return err
				}
			}
			if p.cur().kind == tokPunct && p.cur().text == "{" {
				return p.skipBalanced()
			}
			return nil
		case "try":
			p.pos++
			if p.cur().kind == tokPunct && p.cur().text == "{" {
				if err := p.skipBalanced(); err != nil {
					return err
				}
			}
			if p.cur().kind == tokIdent && p.cur().text == "catch" {
				p.pos++
				if p.cur().kind == tokPunct && p.cur().text == "(" {
					if err := p.skipBalanced(); err != nil {
						return err
					}
				}
				if p.cur().kind == tokPunct && p.cur().text == "{" {
					if err := p.skipBalanced(); err != nil {
						return err
					}
				}
			}
			if p.cur().kind == tokIdent && p.cur().text == "finally" {
				p.pos++
				if p.cur().kind == tokPunct && p.cur().text == "{" {
					return p.skipBalanced()
				}
			}
			return nil
		case "return", "throw", "break", "continue":
			p.pos++
			// return/throw/break/continue followed by newline triggers ASI immediately.
			if p.cur().kind == tokEOF || p.cur().nlBefore {
				return nil
			}
			if p.cur().kind == tokPunct && p.cur().text == ";" {
				p.pos++
				return nil
			}
			p.scanExpression(false)
			if p.cur().kind == tokPunct && p.cur().text == ";" {
				p.pos++
			}
			return nil
		}
	}

	// Generic expression statement.
	p.scanExpression(false)
	if p.cur().kind == tokPunct && p.cur().text == ";" {
		p.pos++
	}
	return nil
}

func tokenEndsExpression(tok jsToken) bool {
	switch tok.kind {
	case tokNumber, tokString, tokTemplate, tokTemplateTail, tokRegex:
		return true
	case tokPunct:
		switch tok.text {
		case ")", "]", "}", "++", "--":
			return true
		}
		return false
	case tokIdent:
		switch tok.text {
		case "return", "throw", "case", "in", "of", "instanceof",
			"typeof", "void", "delete", "new", "yield", "await",
			"else", "do", "const", "let", "var", "function", "class",
			"if", "for", "while", "switch", "try", "catch", "finally":
			return false
		}
		return true
	default:
		return false
	}
}

func tokenContinuesExpression(tok jsToken) bool {
	switch tok.kind {
	case tokTemplate, tokTemplateHead:
		return true
	case tokIdent:
		return tok.text == "in" || tok.text == "instanceof"
	case tokPunct:
		switch tok.text {
		case ".", "?.", "[", "(", "=>",
			"=", "+=", "-=", "*=", "/=", "%=", "**=", "<<=", ">>=", ">>>=",
			"&=", "|=", "^=", "&&=", "||=", "??=",
			"+", "-", "*", "/", "%", "**",
			"&", "|", "^", "&&", "||", "??",
			"?", ":", "==", "===", "!=", "!==",
			"<", "<=", ">", ">=", "<<", ">>", ">>>":
			return true
		}
		return false
	default:
		return false
	}
}
