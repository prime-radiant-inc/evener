package codeworker

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/odvcencio/gotreesitter"
	jsgrammar "github.com/odvcencio/gotreesitter/grammars/javascript"
)

const wsIdent = "__evener_ws__"

var (
	jsParserOnce sync.Once
	jsLang       *gotreesitter.Language
	jsParserPool *gotreesitter.ParserPool
)

func getJSParser() (*gotreesitter.Language, *gotreesitter.ParserPool) {
	jsParserOnce.Do(func() {
		jsLang = jsgrammar.Language()
		jsParserPool = gotreesitter.NewParserPool(jsLang)
	})
	return jsLang, jsParserPool
}

type reservedGlobalBindingError struct {
	name string
}

func (e reservedGlobalBindingError) Error() string {
	return fmt.Sprintf("SyntaxError: cannot declare top-level binding %q — it is a reserved Code Mode runtime global; rename your variable (e.g. %q)", e.name, e.name+"Val")
}

func isCoreReservedWorkspaceGlobal(name string) bool {
	if strings.HasPrefix(name, "__evener") || name == "__cellSettled" || name == "__hostCall" || name == "__hostCallSync" {
		return true
	}
	switch name {
	case "tools", "artifacts", "llm", "agents", "workspace",
		"phase", "communicate", "console", "store", "load", "exit":
		return true
	}
	return false
}

func isOptionalNodeGlobalName(name string) bool {
	switch name {
	case "fs", "path", "Buffer", "process", "require":
		return true
	}
	return false
}

// builtinNodeModule is one built-in Node module: global is the pre-bound
// runtime global it maps onto ("" when it has none, such as fs/promises), and
// globalIsMember marks modules whose global is a namespace member
// (require('buffer').Buffer), not the module object.
type builtinNodeModule struct {
	module         string
	global         string
	globalIsMember bool
}

// builtinNodeModules is the single ordered table driving every built-in module decision.
var builtinNodeModules = []builtinNodeModule{
	{"fs", "fs", false},
	{"node:fs", "fs", false},
	{"fs/promises", "", false},
	{"node:fs/promises", "", false},
	{"path", "path", false},
	{"node:path", "path", false},
	{"buffer", "Buffer", true},
	{"node:buffer", "Buffer", true},
	{"process", "process", false},
	{"node:process", "process", false},
}

// lookupBuiltinNodeModule resolves a module name against the built-in table.
func lookupBuiltinNodeModule(module string) (builtinNodeModule, bool) {
	for _, m := range builtinNodeModules {
		if m.module == module {
			return m, true
		}
	}
	return builtinNodeModule{}, false
}

// matchesGlobal reports whether binding decodedLocal to decodedMember ("" for
// the module object itself) reproduces the pre-bound runtime global.
func (m builtinNodeModule) matchesGlobal(decodedLocal, decodedMember string) bool {
	if decodedMember == "" {
		return !m.globalIsMember && decodedLocal == m.global
	}
	return m.globalIsMember && decodedMember == m.global && decodedLocal == m.global
}

// moduleFromLiteral extracts the module name from a single- or double-quoted
// ECMAScript string literal, decoding standard, hex (\xXX), 4-digit (\uXXXX +
// surrogate pairs), and braced (\u{X...}) Unicode escapes.
func moduleFromLiteral(lit string) (string, bool) {
	if len(lit) < 2 {
		return "", false
	}
	q := lit[0]
	if (q != '\'' && q != '"') || lit[len(lit)-1] != q {
		return "", false
	}
	body := lit[1 : len(lit)-1]
	if !strings.ContainsRune(body, '\\') {
		if strings.ContainsAny(body, "\r\n") {
			return "", false
		}
		return body, true
	}
	var b strings.Builder
	b.Grow(len(body))
	for i := 0; i < len(body); {
		c := body[i]
		if c == '\n' || c == '\r' {
			return "", false
		}
		if c != '\\' {
			r, w := utf8.DecodeRuneInString(body[i:])
			if r == utf8.RuneError && w == 1 {
				return "", false
			}
			b.WriteRune(r)
			i += w
			continue
		}
		i++
		if i >= len(body) {
			return "", false
		}
		switch esc := body[i]; esc {
		case '\n':
			i++
		case '\r':
			i++
			if i < len(body) && body[i] == '\n' {
				i++
			}
		case 'n':
			b.WriteByte('\n')
			i++
		case 'r':
			b.WriteByte('\r')
			i++
		case 't':
			b.WriteByte('\t')
			i++
		case 'b':
			b.WriteByte('\b')
			i++
		case 'f':
			b.WriteByte('\f')
			i++
		case 'v':
			b.WriteByte('\v')
			i++
		case '0':
			if i+1 < len(body) && body[i+1] >= '0' && body[i+1] <= '9' {
				return "", false
			}
			b.WriteByte(0)
			i++
		case '1', '2', '3', '4', '5', '6', '7', '8', '9':
			return "", false
		case 'x':
			if i+3 > len(body) {
				return "", false
			}
			v, err := strconv.ParseUint(body[i+1:i+3], 16, 8)
			if err != nil {
				return "", false
			}
			b.WriteRune(rune(v))
			i += 3
		case 'u':
			if i+1 < len(body) && body[i+1] == '{' {
				end := strings.IndexByte(body[i+2:], '}')
				if end <= 0 {
					return "", false
				}
				v, err := strconv.ParseUint(body[i+2:i+2+end], 16, 32)
				if err != nil || v > utf8.MaxRune || !utf8.ValidRune(rune(v)) {
					return "", false
				}
				b.WriteRune(rune(v))
				i += 2 + end + 1
			} else {
				if i+5 > len(body) {
					return "", false
				}
				v, err := strconv.ParseUint(body[i+1:i+5], 16, 16)
				if err != nil {
					return "", false
				}
				i += 5
				r := rune(v)
				if utf16.IsSurrogate(r) {
					if r >= 0xDC00 || i+6 > len(body) || body[i] != '\\' || body[i+1] != 'u' {
						return "", false
					}
					v2, err2 := strconv.ParseUint(body[i+2:i+6], 16, 16)
					if err2 != nil || v2 < 0xDC00 || v2 > 0xDFFF {
						return "", false
					}
					r = utf16.DecodeRune(r, rune(v2))
					i += 6
				}
				b.WriteRune(r)
			}
		default:
			r, w := utf8.DecodeRuneInString(body[i:])
			if r == utf8.RuneError && w == 1 {
				return "", false
			}
			if r != '\u2028' && r != '\u2029' {
				b.WriteRune(r)
			}
			i += w
		}
	}
	return b.String(), true
}

// CompileCellMapped promotes top-level declarations into the persistent
// workspace object, wraps the cell body in an async IIFE with both synchronous
// `try { ... } finally { globalThis.__cellSettled = true; }` and outer
// `.then/.catch` settlement latches, and returns lineMap, where
// lineMap[compiledLine] (1-based) is the corresponding 1-based line number in
// the original cell code, or 0 for synthetic wrapper preamble/epilogue lines.
func CompileCellMapped(code string) (string, []int, error) {
	return CompileCellMappedWithGlobals(code, nil)
}

// CompileCellMappedWithGlobals is CompileCellMapped with optional runtime-installed
// Node globals (fs, path, Buffer, process, require) reserved and eligible for
// redundant-binding elision and ESM import compilation.
func CompileCellMappedWithGlobals(code string, nodeGlobals map[string]bool) (string, []int, error) {
	hoisted, hoistedLines, body, bodyLines, err := compileCellBodyMapped(code, nodeGlobals)
	if err != nil {
		return "", nil, err
	}

	// Preamble is 5 lines:
	//   1: (function(__evener_ws__) { ... return (async function() {
	//   2: var __evener_pending_ret__ = false;
	//   3: function __evener_ret__(v) { ... }
	//   4: with (__evener_ws__) {
	//   5: try {
	lineMap := make([]int, 1, 6+len(hoistedLines)+len(bodyLines)+14)
	lineMap = append(lineMap, 0, 0, 0, 0, 0)

	var b strings.Builder
	b.Grow(len(hoisted) + len(body) + 1024)
	b.WriteString("(function(")
	b.WriteString(wsIdent)
	b.WriteString(") { const __evener_my_cell__ = (globalThis.__evener_active_cell__ = (globalThis.__evener_active_cell__ || 0) + 1); ")
	if nodeGlobals["require"] {
		// The lazily created namespace copies own property descriptors instead
		// of reading values, so a getter member (process.platform) never fires
		// outside a cell: it would make a host call no reader is attached to.
		b.WriteString("const __evener_P__ = Promise, __evener_Obj__ = Object, __evener_req__ = globalThis.require; function __evener_ns__(m) { const ns = __evener_Obj__.defineProperties(__evener_Obj__.create(null), __evener_Obj__.getOwnPropertyDescriptors(m)); __evener_Obj__.defineProperty(ns, \"default\", { value: m, enumerable: true, configurable: true, writable: true }); return ns; } function __evener_imp__(s, o) { try { if (o !== undefined && (o === null || typeof o !== \"object\")) throw new TypeError(\"import() options must be an object\"); if (o != null && o.with !== undefined && (o.with === null || typeof o.with !== \"object\" || __evener_Obj__.keys(o.with).length > 0)) throw new TypeError(\"import() attributes are not supported\"); const spec = `${s}`; const m = __evener_req__(spec); const reg = globalThis.__evenerBuiltinModules__; if (reg == null) return __evener_P__.resolve(m); const esmKey = \"esm:\" + spec; if (!__evener_Obj__.prototype.hasOwnProperty.call(reg, esmKey)) reg[esmKey] = __evener_ns__(m); return __evener_P__.resolve(reg[esmKey]); } catch (e) { return __evener_P__.reject(e); } } ")
	}
	b.WriteString("return (async function() {\nvar __evener_pending_ret__ = false;\nfunction __evener_ret__(v) { __evener_pending_ret__ = v != null && (typeof v === \"object\" || typeof v === \"function\") && typeof v.then === \"function\"; return v; }\nwith (")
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

type spanEdit struct {
	start int
	end   int
	order int
	text  string
}

type cellEditor struct {
	lang           *gotreesitter.Language
	code           string
	wrapped        []byte
	prefixLen      int
	nodeGlobals    map[string]bool
	edits          []spanEdit
	hoisted        strings.Builder
	hoistedLn      []int
	hoistedVars    []string
	hoistedVarSeen map[string]bool
	cellLocalSeen  map[string]bool
}

func (e *cellEditor) isReservedWorkspaceGlobal(name string) bool {
	if isCoreReservedWorkspaceGlobal(name) {
		return true
	}
	return isOptionalNodeGlobalName(name) && e.nodeGlobals[name]
}

func (e *cellEditor) recordHoistedVar(rawName, decoded string) error {
	if e.isReservedWorkspaceGlobal(decoded) {
		return reservedGlobalBindingError{name: decoded}
	}
	if e.hoistedVarSeen[decoded] {
		return nil
	}
	if e.hoistedVarSeen == nil {
		e.hoistedVarSeen = make(map[string]bool)
	}
	e.hoistedVarSeen[decoded] = true
	e.hoistedVars = append(e.hoistedVars, fmt.Sprintf("if (!(%q in %s)) %s.%s = undefined;", decoded, wsIdent, wsIdent, rawName))
	return nil
}

func (e *cellEditor) recordCellLocal(rawName, decoded string) {
	if e.cellLocalSeen[decoded] {
		return
	}
	if e.cellLocalSeen == nil {
		e.cellLocalSeen = make(map[string]bool)
	}
	e.cellLocalSeen[decoded] = true
	e.hoistedVars = append(e.hoistedVars, "let "+rawName+";")
}

func (e *cellEditor) span(n *gotreesitter.Node) (int, int) {
	return int(n.StartByte()) - e.prefixLen, int(n.EndByte()) - e.prefixLen
}

func (e *cellEditor) addEdit(start, end int, text string) {
	if start < 0 {
		start = 0
	}
	if end < start {
		end = start
	}
	if end > len(e.code) {
		end = len(e.code)
	}
	e.edits = append(e.edits, spanEdit{
		start: start,
		end:   end,
		order: len(e.edits),
		text:  text,
	})
}

func identityLineMap(code string) []int {
	if code == "" {
		return nil
	}
	trimmed := strings.TrimSuffix(code, "\n")
	count := strings.Count(trimmed, "\n") + 1
	lines := make([]int, count)
	for i := range count {
		lines[i] = i + 1
	}
	return lines
}

// compileCellBodyMapped parses the cell as an async function body using
// tree-sitter's ECMAScript grammar and rewrites only top-level workspace
// declarations and cell-level return statements using exact CST byte spans.
func compileCellBodyMapped(code string, nodeGlobals map[string]bool) (string, []int, string, []int, error) {
	bodyLines := identityLineMap(code)
	if strings.TrimSpace(code) == "" {
		return "", nil, code, bodyLines, nil
	}

	const parsePrefix = "async function __evener_cell__() {\n"
	const parseSuffix = "\n}"
	wrapped := []byte(parsePrefix + code + parseSuffix)
	lang, pool := getJSParser()
	tree, err := pool.Parse(wrapped)
	if err != nil || tree == nil {
		return "", nil, "", nil, errors.New("SyntaxError: failed to parse JavaScript cell")
	}
	root := tree.RootNode()
	if root == nil || root.HasErrorOrMissing() {
		return "", nil, "", nil, formatSyntaxError(root, len(parsePrefix))
	}

	var fnDecl *gotreesitter.Node
	topCount := 0
	for i := range root.NamedChildCount() {
		ch := root.NamedChild(i)
		if ch == nil || ch.IsExtra() {
			continue
		}
		topCount++
		fnDecl = ch
	}
	if topCount != 1 || fnDecl == nil || fnDecl.Type(lang) != "function_declaration" {
		return "", nil, "", nil, errors.New("SyntaxError: unexpected token in JavaScript cell")
	}
	body := fnDecl.ChildByFieldName("body", lang)
	if body == nil || body.Type(lang) != "statement_block" || int(body.EndByte()) != len(wrapped) {
		// Cell prematurely closed __evener_cell__() with an unmatched '}'.
		return "", nil, "", nil, errors.New("SyntaxError: unmatched delimiter in JavaScript cell")
	}

	ed := &cellEditor{
		lang:        lang,
		code:        code,
		wrapped:     wrapped,
		prefixLen:   len(parsePrefix),
		nodeGlobals: nodeGlobals,
	}
	for i := range body.NamedChildCount() {
		stmt := body.NamedChild(i)
		if stmt == nil || stmt.IsExtra() {
			continue
		}
		if err := ed.rewriteTopLevelStmt(stmt); err != nil {
			return "", nil, "", nil, err
		}
	}

	var hoisted strings.Builder
	var hoistedLines []int
	if len(ed.hoistedVars) > 0 {
		hoisted.WriteString(strings.Join(ed.hoistedVars, " "))
		hoisted.WriteByte('\n')
		hoistedLines = append(hoistedLines, 0)
	}
	if ed.hoisted.Len() > 0 {
		hoisted.WriteString(ed.hoisted.String())
		hoistedLines = append(hoistedLines, ed.hoistedLn...)
	}

	return hoisted.String(), hoistedLines, ed.apply(), bodyLines, nil
}

func (e *cellEditor) rewriteTopLevelStmt(stmt *gotreesitter.Node) error {
	switch stmt.Type(e.lang) {
	case "function_declaration", "generator_function_declaration":
		nameNode := stmt.ChildByFieldName("name", e.lang)
		if nameNode == nil {
			return nil
		}
		rawName := nameNode.Text(e.wrapped)
		decoded := decodeJSIdent(rawName)
		if e.isReservedWorkspaceGlobal(decoded) {
			return reservedGlobalBindingError{name: decoded}
		}
		start, end := e.span(stmt)
		if start < 0 || end > len(e.code) || start >= end {
			return nil
		}
		fnSrc := e.rewriteSubtreeDynamicImports(stmt, start, end)
		origLine := 1 + strings.Count(e.code[:start], "\n")
		e.hoisted.WriteString(wsIdent)
		e.hoisted.WriteByte('.')
		e.hoisted.WriteString(rawName)
		e.hoisted.WriteString(" = ")
		e.hoisted.WriteString(fnSrc)
		e.hoisted.WriteString(";\n")
		fnLines := strings.Count(fnSrc, "\n") + 1
		for k := range fnLines {
			e.hoistedLn = append(e.hoistedLn, origLine+k)
		}
		// Leave an empty statement at the original declaration site so neighboring
		// semicolon-free statements stay separated while preserving 1:1 line numbers.
		e.addEdit(start, end, ";"+strings.Repeat("\n", fnLines-1))
		return nil

	case "class_declaration":
		nameNode := stmt.ChildByFieldName("name", e.lang)
		if nameNode == nil {
			return nil
		}
		rawName := nameNode.Text(e.wrapped)
		decoded := decodeJSIdent(rawName)
		if e.isReservedWorkspaceGlobal(decoded) {
			return reservedGlobalBindingError{name: decoded}
		}
		start, end := e.span(stmt)
		if start < 0 || end > len(e.code) || start >= end {
			return nil
		}
		e.addEdit(start, start, ";("+wsIdent+"."+rawName+" = ")
		e.collectDynamicImportEdits(stmt, e.addEdit)
		e.addEdit(end, end, ");")
		return nil

	case "lexical_declaration", "variable_declaration":
		if err := e.rewriteVarDecl(stmt, true, true); err != nil {
			return err
		}
		e.collectDynamicImportEdits(stmt, e.addEdit)
		return nil

	case "import_statement":
		return e.rewriteImportStatement(stmt)

	default:
		if err := e.walkCellStmt(stmt, true); err != nil {
			return err
		}
		e.collectDynamicImportEdits(stmt, e.addEdit)
		return nil
	}
}

func (e *cellEditor) rewriteVarDecl(stmt *gotreesitter.Node, inBlock, topLevel bool) error {
	if stmt.ChildCount() == 0 {
		return nil
	}
	kwNode := stmt.Child(0)
	kind := kwNode.Type(e.lang) // "const", "let", "var"
	if kind != "const" && kind != "let" && kind != "var" {
		return nil
	}
	kwStart, kwEnd := e.span(kwNode)
	stmtStart, stmtEnd := e.span(stmt)
	if kwStart < 0 || stmtEnd > len(e.code) || stmtStart >= stmtEnd {
		return nil
	}

	hasSemi := false
	if last := stmt.Child(stmt.ChildCount() - 1); last != nil && last.Type(e.lang) == ";" {
		hasSemi = true
	}

	var decls []*gotreesitter.Node
	var declEnd int
	anyInit := false
	for i := range stmt.NamedChildCount() {
		decl := stmt.NamedChild(i)
		if decl == nil || decl.IsExtra() || decl.Type(e.lang) != "variable_declarator" {
			continue
		}
		decls = append(decls, decl)
		_, declEnd = e.span(decl)
		if decl.ChildByFieldName("value", e.lang) != nil {
			anyInit = true
		}
	}
	if len(decls) == 0 || declEnd <= kwEnd {
		return nil
	}

	// Cell-scoped `var` bindings hoist to the enclosing cell before body execution,
	// initializing missing workspace entries to undefined while preserving existing values.
	if kind == "var" && !anyInit {
		for _, decl := range decls {
			nameNode := decl.ChildByFieldName("name", e.lang)
			if nameNode == nil {
				continue
			}
			if nameNode.Type(e.lang) != "identifier" {
				return errors.New("SyntaxError: missing initializer in destructuring declaration")
			}
			rawName := nameNode.Text(e.wrapped)
			if err := e.recordHoistedVar(rawName, decodeJSIdent(rawName)); err != nil {
				return err
			}
		}
		repl := "void 0" + strings.Repeat("\n", strings.Count(e.code[kwStart:declEnd], "\n"))
		if !hasSemi {
			repl += ";"
		}
		e.addEdit(kwStart, declEnd, repl)
		return nil
	}

	openTok := "("
	if inBlock {
		openTok = ";("
	}
	e.addEdit(kwStart, kwEnd, openTok)
	for _, decl := range decls {
		nameNode := decl.ChildByFieldName("name", e.lang)
		valNode := decl.ChildByFieldName("value", e.lang)
		if nameNode == nil {
			continue
		}
		if valNode == nil {
			if kind == "const" {
				return errors.New("SyntaxError: missing initializer in const declaration")
			}
			if nameNode.Type(e.lang) != "identifier" {
				return errors.New("SyntaxError: missing initializer in destructuring declaration")
			}
			rawName := nameNode.Text(e.wrapped)
			decoded := decodeJSIdent(rawName)
			if kind == "var" {
				if err := e.recordHoistedVar(rawName, decoded); err != nil {
					return err
				}
				idStart, idEnd := e.span(nameNode)
				e.addEdit(idStart, idEnd, "void 0")
			} else {
				if e.isReservedWorkspaceGlobal(decoded) {
					return reservedGlobalBindingError{name: decoded}
				}
				idStart, idEnd := e.span(nameNode)
				e.addEdit(idStart, idEnd, "("+wsIdent+"."+rawName+" = undefined)")
			}
			continue
		}
		if topLevel && kind == "const" {
			switch e.classifyBuiltinConstDecl(nameNode, valNode) {
			case builtinDeclDrop:
				// `const fs = require('fs')` re-binds a name the runtime global
				// already provides: drop the declarator without polluting the snapshot.
				dStart, dEnd := e.span(decl)
				e.addEdit(dStart, dEnd, "void 0"+strings.Repeat("\n", strings.Count(e.code[dStart:dEnd], "\n")))
				continue
			case builtinDeclEvalAndDrop:
				dStart, dEnd := e.span(decl)
				valStart, valEnd := e.span(valNode)
				if dStart >= 0 && dStart <= valStart && valStart <= valEnd && valEnd <= dEnd {
					e.addEdit(dStart, valStart, "void ("+strings.Repeat("\n", strings.Count(e.code[dStart:valStart], "\n")))
					e.addEdit(valEnd, dEnd, strings.Repeat("\n", strings.Count(e.code[valEnd:dEnd], "\n"))+")")
					continue
				}
			case builtinDeclCellLocal:
				rawName := nameNode.Text(e.wrapped)
				e.recordCellLocal(rawName, decodeJSIdent(rawName))
				continue
			}
		}
		if err := e.rewriteBindingPattern(nameNode, kind == "var"); err != nil {
			return err
		}
	}
	closeTok := ");"
	if hasSemi {
		closeTok = ")"
	}
	e.addEdit(declEnd, declEnd, closeTok)
	return nil
}

func soleNamedChild(n *gotreesitter.Node) *gotreesitter.Node {
	if n == nil {
		return nil
	}
	var only *gotreesitter.Node
	count := 0
	for i := range n.NamedChildCount() {
		if ch := n.NamedChild(i); ch != nil && !ch.IsExtra() {
			only, count = ch, count+1
		}
	}
	if count != 1 {
		return nil
	}
	return only
}

func unparenthesized(n *gotreesitter.Node, lang *gotreesitter.Language) *gotreesitter.Node {
	for n != nil && n.Type(lang) == "parenthesized_expression" {
		n = firstNamedChild(n, lang)
	}
	return n
}

func (e *cellEditor) builtinModuleLiteral(n *gotreesitter.Node) (builtinNodeModule, bool) {
	if n == nil || n.Type(e.lang) != "string" {
		return builtinNodeModule{}, false
	}
	module, ok := moduleFromLiteral(n.Text(e.wrapped))
	if !ok {
		return builtinNodeModule{}, false
	}
	return lookupBuiltinNodeModule(module)
}

// builtinRequireCall reports whether node is exactly `require('<built-in module>')`,
// comments aside, returning the module entry.
func (e *cellEditor) builtinRequireCall(node *gotreesitter.Node) (builtinNodeModule, bool) {
	if !e.nodeGlobals["require"] || node == nil || node.Type(e.lang) != "call_expression" {
		return builtinNodeModule{}, false
	}
	fn := node.ChildByFieldName("function", e.lang)
	if fn == nil || fn.Type(e.lang) != "identifier" || fn.Text(e.wrapped) != "require" {
		return builtinNodeModule{}, false
	}
	return e.builtinModuleLiteral(soleNamedChild(node.ChildByFieldName("arguments", e.lang)))
}

// isEmptyDynamicImportOptions reports whether opt is `{}` or `{ with: {} }`
// (the vacuous import-options object literals Node accepts on built-ins).
func (e *cellEditor) isEmptyDynamicImportOptions(opt *gotreesitter.Node) bool {
	opt = unparenthesized(opt, e.lang)
	if opt == nil || opt.Type(e.lang) != "object" {
		return false
	}
	only := soleNamedChild(opt)
	if only == nil {
		for i := range opt.NamedChildCount() {
			if ch := opt.NamedChild(i); ch != nil && !ch.IsExtra() {
				return false
			}
		}
		return true
	}
	if only.Type(e.lang) != "pair" {
		return false
	}
	key := only.ChildByFieldName("key", e.lang)
	val := unparenthesized(only.ChildByFieldName("value", e.lang), e.lang)
	if key == nil || val == nil || val.Type(e.lang) != "object" {
		return false
	}
	keyName := ""
	switch key.Type(e.lang) {
	case "property_identifier":
		keyName = decodeJSIdent(key.Text(e.wrapped))
	case "string":
		s, ok := moduleFromLiteral(key.Text(e.wrapped))
		if !ok {
			return false
		}
		keyName = s
	default:
		return false
	}
	if keyName != "with" {
		return false
	}
	for i := range val.NamedChildCount() {
		if ch := val.NamedChild(i); ch != nil && !ch.IsExtra() {
			return false
		}
	}
	return true
}

// builtinResolvedModuleExpr reports whether node evaluates via `require('<builtin>')`
// or `await import('<builtin>'[, { with: {} }])` to a supported built-in Node
// module object, returning (mod, isAwaitImport, ok).
func (e *cellEditor) builtinResolvedModuleExpr(node *gotreesitter.Node) (builtinNodeModule, bool, bool) {
	node = unparenthesized(node, e.lang)
	if mod, ok := e.builtinRequireCall(node); ok {
		return mod, false, true
	}
	if !e.nodeGlobals["require"] || node == nil || node.Type(e.lang) != "await_expression" {
		return builtinNodeModule{}, false, false
	}
	inner := unparenthesized(firstNamedChild(node, e.lang), e.lang)
	if inner == nil || inner.Type(e.lang) != "call_expression" {
		return builtinNodeModule{}, false, false
	}
	fn := inner.ChildByFieldName("function", e.lang)
	if fn == nil || fn.Type(e.lang) != "import" {
		return builtinNodeModule{}, false, false
	}
	args := inner.ChildByFieldName("arguments", e.lang)
	if args == nil {
		return builtinNodeModule{}, false, false
	}
	var argList []*gotreesitter.Node
	for i := range args.NamedChildCount() {
		if ch := args.NamedChild(i); ch != nil && !ch.IsExtra() {
			argList = append(argList, ch)
		}
	}
	if len(argList) == 0 || len(argList) > 2 {
		return builtinNodeModule{}, false, false
	}
	if len(argList) == 2 && !e.isEmptyDynamicImportOptions(argList[1]) {
		return builtinNodeModule{}, false, false
	}
	mod, ok := e.builtinModuleLiteral(argList[0])
	return mod, true, ok
}

func (e *cellEditor) collectDynamicImportEdits(node *gotreesitter.Node, record func(start, end int, text string)) {
	if !e.nodeGlobals["require"] || node == nil || node.IsExtra() {
		return
	}
	switch node.Type(e.lang) {
	case "import_statement", "string", "string_fragment":
		return
	case "call_expression":
		fn := node.ChildByFieldName("function", e.lang)
		if fn != nil && fn.Type(e.lang) == "import" {
			args := node.ChildByFieldName("arguments", e.lang)
			hasValidArgs := false
			if args != nil {
				count := 0
				spread := false
				for i := range args.NamedChildCount() {
					if ch := args.NamedChild(i); ch != nil && !ch.IsExtra() {
						count++
						if ch.Type(e.lang) == "spread_element" {
							spread = true
						}
					}
				}
				hasValidArgs = count >= 1 && !spread
			}
			if hasValidArgs {
				fnStart, fnEnd := e.span(fn)
				if fnStart >= 0 && fnEnd <= len(e.code) && fnStart < fnEnd {
					record(fnStart, fnEnd, "__evener_imp__")
				}
			}
		}
	}
	for i := range node.NamedChildCount() {
		e.collectDynamicImportEdits(node.NamedChild(i), record)
	}
}

func (e *cellEditor) rewriteSubtreeDynamicImports(stmt *gotreesitter.Node, baseStart, baseEnd int) string {
	raw := e.code[baseStart:baseEnd]
	var localEdits []spanEdit
	e.collectDynamicImportEdits(stmt, func(start, end int, text string) {
		if start < baseStart || end > baseEnd || start > end {
			return
		}
		localEdits = append(localEdits, spanEdit{
			start: start - baseStart,
			end:   end - baseStart,
			order: len(localEdits),
			text:  text,
		})
	})
	return applySpanEdits(raw, localEdits)
}

type builtinDeclAction uint8

const (
	builtinDeclNone builtinDeclAction = iota
	builtinDeclDrop
	builtinDeclEvalAndDrop
	builtinDeclCellLocal
)

// classifyBuiltinConstDecl classifies a top-level const declarator targeting a
// reserved runtime global: drop when equivalent to require(), evaluate-and-drop
// when equivalent to await import() (.default or member), or bind cell-locally
// when await import() produces a distinct ESM namespace carrying .default.
func (e *cellEditor) classifyBuiltinConstDecl(nameNode, valNode *gotreesitter.Node) builtinDeclAction {
	valNode = unparenthesized(valNode, e.lang)
	if valNode == nil {
		return builtinDeclNone
	}
	if nameNode.Type(e.lang) == "identifier" {
		decoded := decodeJSIdent(nameNode.Text(e.wrapped))
		if !e.isReservedWorkspaceGlobal(decoded) {
			return builtinDeclNone
		}
		call, member, hasMember := valNode, "", false
		switch valNode.Type(e.lang) {
		case "member_expression":
			obj := valNode.ChildByFieldName("object", e.lang)
			prop := valNode.ChildByFieldName("property", e.lang)
			if obj == nil || prop == nil {
				return builtinDeclNone
			}
			call, member, hasMember = obj, decodeJSIdent(prop.Text(e.wrapped)), true
		case "subscript_expression":
			obj := valNode.ChildByFieldName("object", e.lang)
			idx := valNode.ChildByFieldName("index", e.lang)
			if obj == nil || idx == nil || idx.Type(e.lang) != "string" {
				return builtinDeclNone
			}
			m, ok := moduleFromLiteral(idx.Text(e.wrapped))
			if !ok {
				return builtinDeclNone
			}
			call, member, hasMember = obj, m, true
		}
		mod, isAwaitImport, ok := e.builtinResolvedModuleExpr(call)
		if !ok {
			return builtinDeclNone
		}
		if isAwaitImport {
			if !hasMember {
				if decoded == mod.global && isOptionalNodeGlobalName(decoded) {
					return builtinDeclCellLocal
				}
				return builtinDeclNone
			}
			if member == "default" && !mod.globalIsMember && decoded == mod.global {
				return builtinDeclEvalAndDrop
			}
			if mod.matchesGlobal(decoded, member) {
				return builtinDeclEvalAndDrop
			}
			return builtinDeclNone
		}
		if mod.matchesGlobal(decoded, member) {
			return builtinDeclDrop
		}
		return builtinDeclNone
	}
	if nameNode.Type(e.lang) == "object_pattern" {
		mod, isAwaitImport, ok := e.builtinResolvedModuleExpr(valNode)
		if !ok {
			return builtinDeclNone
		}
		bound := soleNamedChild(nameNode)
		if bound == nil {
			return builtinDeclNone
		}
		switch bound.Type(e.lang) {
		case "shorthand_property_identifier_pattern":
			if mod.globalIsMember && e.isReservedWorkspaceGlobal(mod.global) &&
				decodeJSIdent(bound.Text(e.wrapped)) == mod.global {
				if isAwaitImport {
					return builtinDeclEvalAndDrop
				}
				return builtinDeclDrop
			}
		case "pair_pattern":
			if !isAwaitImport || mod.globalIsMember || !e.isReservedWorkspaceGlobal(mod.global) {
				return builtinDeclNone
			}
			key := bound.ChildByFieldName("key", e.lang)
			val := bound.ChildByFieldName("value", e.lang)
			if key == nil || val == nil || val.Type(e.lang) != "identifier" || decodeJSIdent(val.Text(e.wrapped)) != mod.global {
				return builtinDeclNone
			}
			switch key.Type(e.lang) {
			case "property_identifier":
				if decodeJSIdent(key.Text(e.wrapped)) == "default" {
					return builtinDeclEvalAndDrop
				}
			case "string":
				k, ok := moduleFromLiteral(key.Text(e.wrapped))
				if ok && k == "default" {
					return builtinDeclEvalAndDrop
				}
			}
		}
	}
	return builtinDeclNone
}

func (e *cellEditor) rewriteForVarInit(stmt *gotreesitter.Node) error {
	if stmt.ChildCount() == 0 {
		return nil
	}
	kwNode := stmt.Child(0)
	if kwNode.Type(e.lang) != "var" {
		return nil
	}
	kwStart, kwEnd := e.span(kwNode)
	var decls []*gotreesitter.Node
	var declEnd int
	anyInit := false
	for i := range stmt.NamedChildCount() {
		decl := stmt.NamedChild(i)
		if decl == nil || decl.IsExtra() || decl.Type(e.lang) != "variable_declarator" {
			continue
		}
		decls = append(decls, decl)
		_, declEnd = e.span(decl)
		if decl.ChildByFieldName("value", e.lang) != nil {
			anyInit = true
		}
	}
	if len(decls) == 0 || declEnd <= kwEnd {
		return nil
	}
	if !anyInit {
		for _, decl := range decls {
			nameNode := decl.ChildByFieldName("name", e.lang)
			if nameNode == nil {
				continue
			}
			if nameNode.Type(e.lang) != "identifier" {
				return errors.New("SyntaxError: missing initializer in destructuring declaration")
			}
			rawName := nameNode.Text(e.wrapped)
			if err := e.recordHoistedVar(rawName, decodeJSIdent(rawName)); err != nil {
				return err
			}
		}
		e.addEdit(kwStart, declEnd, strings.Repeat("\n", strings.Count(e.code[kwStart:declEnd], "\n")))
		return nil
	}
	e.addEdit(kwStart, kwEnd, "(")
	for _, decl := range decls {
		nameNode := decl.ChildByFieldName("name", e.lang)
		valNode := decl.ChildByFieldName("value", e.lang)
		if nameNode == nil {
			continue
		}
		if valNode == nil {
			if nameNode.Type(e.lang) != "identifier" {
				return errors.New("SyntaxError: missing initializer in destructuring declaration")
			}
			rawName := nameNode.Text(e.wrapped)
			if err := e.recordHoistedVar(rawName, decodeJSIdent(rawName)); err != nil {
				return err
			}
			idStart, idEnd := e.span(nameNode)
			e.addEdit(idStart, idEnd, "void 0")
			continue
		}
		if err := e.rewriteBindingPattern(nameNode, true); err != nil {
			return err
		}
	}
	e.addEdit(declEnd, declEnd, ")")
	return nil
}

func (e *cellEditor) rewriteBindingPattern(node *gotreesitter.Node, recordVar bool) error {
	if node == nil || node.IsExtra() {
		return nil
	}
	switch node.Type(e.lang) {
	case "identifier":
		rawName := node.Text(e.wrapped)
		decoded := decodeJSIdent(rawName)
		if recordVar {
			if err := e.recordHoistedVar(rawName, decoded); err != nil {
				return err
			}
		} else if e.isReservedWorkspaceGlobal(decoded) {
			return reservedGlobalBindingError{name: decoded}
		}
		start, end := e.span(node)
		e.addEdit(start, end, wsIdent+"."+rawName)
		return nil

	case "shorthand_property_identifier_pattern":
		rawName := node.Text(e.wrapped)
		decoded := decodeJSIdent(rawName)
		if recordVar {
			if err := e.recordHoistedVar(rawName, decoded); err != nil {
				return err
			}
		} else if e.isReservedWorkspaceGlobal(decoded) {
			return reservedGlobalBindingError{name: decoded}
		}
		start, end := e.span(node)
		e.addEdit(start, end, rawName+": "+wsIdent+"."+rawName)
		return nil

	case "pair_pattern":
		return e.rewriteBindingPattern(node.ChildByFieldName("value", e.lang), recordVar)

	case "object_assignment_pattern", "assignment_pattern":
		return e.rewriteBindingPattern(node.ChildByFieldName("left", e.lang), recordVar)

	case "object_pattern", "array_pattern", "rest_pattern":
		for i := range node.NamedChildCount() {
			ch := node.NamedChild(i)
			if ch == nil || ch.IsExtra() {
				continue
			}
			if err := e.rewriteBindingPattern(ch, recordVar); err != nil {
				return err
			}
		}
		return nil

	default:
		return nil
	}
}

// importSpec is one binding an ESM import declares: local is the bound name,
// imported is the decoded export name ("" for module-object bindings: default,
// namespace, and `{ default as x }` / `{ "default" as x }`), and access is the
// single-line member expression ("" for module-object bindings, ".ident" or
// "[\"...\"]" for named bindings).
type importSpec struct {
	local    string
	imported string
	access   string
}

// errBuiltinImportOnly reports an import whose module cannot resolve to a
// supported built-in Node module, naming them.
func errBuiltinImportOnly(source string) error {
	names := make([]string, len(builtinNodeModules))
	for i, m := range builtinNodeModules {
		names[i] = m.module
	}
	return fmt.Errorf("SyntaxError: import of module %s is not available inside run_code (built-in modules: %s)", source, strings.Join(names, ", "))
}

// firstNamedChild returns the first named, non-extra child of n, or nil
// (comments are named but extra).
func firstNamedChild(n *gotreesitter.Node, lang *gotreesitter.Language) *gotreesitter.Node {
	for i := range n.NamedChildCount() {
		ch := n.NamedChild(i)
		if ch != nil && !ch.IsExtra() {
			return ch
		}
	}
	return nil
}

// importSpecs extracts the bindings an import_clause declares. Comments are
// named-but-extra nodes that may sit anywhere between the clause's tokens, so
// lookups filter them instead of trusting positions. An exported name may be
// the anonymous `default` token or a string literal (an ES2022 string export
// name, dereferenced through bracket access).
func (e *cellEditor) importSpecs(clause *gotreesitter.Node) ([]importSpec, error) {
	var specs []importSpec
	for i := range clause.NamedChildCount() {
		ch := clause.NamedChild(i)
		if ch == nil || ch.IsExtra() {
			continue
		}
		switch ch.Type(e.lang) {
		case "identifier":
			specs = append(specs, importSpec{local: ch.Text(e.wrapped)})
		case "namespace_import":
			if id := firstNamedChild(ch, e.lang); id != nil && id.Type(e.lang) == "identifier" {
				specs = append(specs, importSpec{local: id.Text(e.wrapped)})
			}
		case "named_imports":
			for j := range ch.NamedChildCount() {
				sp := ch.NamedChild(j)
				if sp == nil || sp.IsExtra() || sp.Type(e.lang) != "import_specifier" {
					continue
				}
				name := sp.ChildByFieldName("name", e.lang)
				if name == nil {
					continue
				}
				nameText := name.Text(e.wrapped)
				local := ""
				if alias := sp.ChildByFieldName("alias", e.lang); alias != nil {
					local = alias.Text(e.wrapped)
				}
				if name.Type(e.lang) == "string" {
					imported, ok := moduleFromLiteral(nameText)
					if !ok || local == "" {
						return nil, errBuiltinImportOnly(nameText)
					}
					if imported == "default" {
						specs = append(specs, importSpec{local: local})
					} else {
						specs = append(specs, importSpec{local: local, imported: imported, access: "[" + strconv.Quote(imported) + "]"})
					}
					continue
				}
				imported := decodeJSIdent(nameText)
				if local == "" {
					local = nameText
				}
				if imported == "default" {
					specs = append(specs, importSpec{local: local})
				} else {
					specs = append(specs, importSpec{local: local, imported: imported, access: "." + imported})
				}
			}
		}
	}
	return specs, nil
}

// rewriteImportStatement rewrites a top-level ESM import of a built-in Node
// module: bindings that re-bind exactly a runtime global are dropped, every
// other binding is hoisted above the cell body from require(<module>) (ESM
// import hoisting), and any other module or non-plain-string source is a
// compile-time SyntaxError naming the built-ins.
func (e *cellEditor) rewriteImportStatement(stmt *gotreesitter.Node) error {
	start, end := e.span(stmt)
	if start < 0 || end > len(e.code) || start >= end {
		return nil
	}
	var clause, source *gotreesitter.Node
	for i := range stmt.NamedChildCount() {
		ch := stmt.NamedChild(i)
		if ch == nil || ch.IsExtra() {
			continue
		}
		switch ch.Type(e.lang) {
		case "import_clause":
			clause = ch
		case "string", "template_string":
			source = ch
		}
	}
	if source == nil {
		return errBuiltinImportOnly("<non-string>")
	}
	moduleLit := source.Text(e.wrapped)
	mod, modOK := e.builtinModuleLiteral(source)
	if !e.nodeGlobals["require"] || !modOK {
		return errBuiltinImportOnly(moduleLit)
	}

	var specs []importSpec
	if clause != nil {
		var importErr error
		specs, importErr = e.importSpecs(clause)
		if importErr != nil {
			return importErr
		}
	}

	var hoistParts []string
	for _, spec := range specs {
		decoded := decodeJSIdent(spec.local)
		if e.isReservedWorkspaceGlobal(decoded) {
			if !mod.matchesGlobal(decoded, spec.imported) {
				return reservedGlobalBindingError{name: decoded}
			}
			continue
		}
		hoistParts = append(hoistParts, "("+wsIdent+"."+spec.local+" = require('"+mod.module+"')"+spec.access+")")
	}
	// Replace the original import span with an empty statement plus newline
	// padding so preceding semicolon-free lines keep a statement boundary and
	// subsequent line numbers remain 1:1.
	e.addEdit(start, end, ";"+strings.Repeat("\n", strings.Count(e.code[start:end], "\n")))
	if len(hoistParts) > 0 {
		e.hoisted.WriteString(";(" + strings.Join(hoistParts, ", ") + ");\n")
		e.hoistedLn = append(e.hoistedLn, 1+strings.Count(e.code[:start], "\n"))
	}
	return nil
}

// walkCellStmt walks statement structure only (never descending into functions,
// arrows, classes, or object methods), promoting cell-scoped `var` bindings and
// wrapping every cell-level `return <expr>` in `__evener_ret__((...))`.
func (e *cellEditor) walkCellStmt(stmt *gotreesitter.Node, inBlock bool) error {
	if stmt == nil || stmt.IsExtra() {
		return nil
	}
	switch stmt.Type(e.lang) {
	case "variable_declaration":
		return e.rewriteVarDecl(stmt, inBlock, false)

	case "return_statement":
		for i := range stmt.NamedChildCount() {
			ch := stmt.NamedChild(i)
			if ch == nil || ch.IsExtra() {
				continue
			}
			start, end := e.span(ch)
			e.addEdit(start, start, "__evener_ret__((")
			e.addEdit(end, end, "))")
			return nil
		}

	case "statement_block", "switch_body", "switch_default":
		for i := range stmt.NamedChildCount() {
			if err := e.walkCellStmt(stmt.NamedChild(i), true); err != nil {
				return err
			}
		}

	case "else_clause":
		for i := range stmt.NamedChildCount() {
			if err := e.walkCellStmt(stmt.NamedChild(i), false); err != nil {
				return err
			}
		}

	case "switch_case":
		for i := range stmt.ChildCount() {
			if stmt.FieldNameForChild(i, e.lang) == "body" {
				if err := e.walkCellStmt(stmt.Child(i), true); err != nil {
					return err
				}
			}
		}

	case "if_statement":
		if err := e.walkCellStmt(stmt.ChildByFieldName("consequence", e.lang), false); err != nil {
			return err
		}
		return e.walkCellStmt(stmt.ChildByFieldName("alternative", e.lang), false)

	case "for_statement":
		if init := stmt.ChildByFieldName("initializer", e.lang); init != nil && init.Type(e.lang) == "variable_declaration" {
			if err := e.rewriteForVarInit(init); err != nil {
				return err
			}
		}
		return e.walkCellStmt(stmt.ChildByFieldName("body", e.lang), false)

	case "for_in_statement":
		var varNode *gotreesitter.Node
		for i := range stmt.ChildCount() {
			ch := stmt.Child(i)
			if ch != nil && ch.Type(e.lang) == "var" {
				varNode = ch
				break
			}
		}
		if varNode != nil {
			if left := stmt.ChildByFieldName("left", e.lang); left != nil {
				varStart, varEnd := e.span(varNode)
				e.addEdit(varStart, varEnd, "")
				if err := e.rewriteBindingPattern(left, true); err != nil {
					return err
				}
			}
		}
		return e.walkCellStmt(stmt.ChildByFieldName("body", e.lang), false)

	case "while_statement", "do_statement", "with_statement", "labeled_statement":
		return e.walkCellStmt(stmt.ChildByFieldName("body", e.lang), false)

	case "switch_statement", "catch_clause", "finally_clause":
		return e.walkCellStmt(stmt.ChildByFieldName("body", e.lang), true)

	case "try_statement":
		if err := e.walkCellStmt(stmt.ChildByFieldName("body", e.lang), true); err != nil {
			return err
		}
		if err := e.walkCellStmt(stmt.ChildByFieldName("handler", e.lang), true); err != nil {
			return err
		}
		return e.walkCellStmt(stmt.ChildByFieldName("finalizer", e.lang), true)
	}
	return nil
}

func (e *cellEditor) apply() string {
	return applySpanEdits(e.code, e.edits)
}

func applySpanEdits(src string, edits []spanEdit) string {
	if len(edits) == 0 {
		return src
	}
	slices.SortFunc(edits, func(a, b spanEdit) int {
		if c := cmp.Compare(a.start, b.start); c != 0 {
			return c
		}
		if c := cmp.Compare(a.end, b.end); c != 0 {
			return c
		}
		return cmp.Compare(a.order, b.order)
	})
	var b strings.Builder
	b.Grow(len(src) + len(edits)*24)
	cursor := 0
	for _, ed := range edits {
		if ed.start < cursor {
			continue
		}
		b.WriteString(src[cursor:ed.start])
		b.WriteString(ed.text)
		cursor = ed.end
	}
	b.WriteString(src[cursor:])
	return b.String()
}

// decodeJSIdent resolves Unicode escape sequences (\uXXXX / \u{X...}) in JS
// identifiers so reserved-global checks cannot be bypassed with escaped names.
func decodeJSIdent(raw string) string {
	if !strings.Contains(raw, `\u`) {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); {
		if raw[i] == '\\' && i+1 < len(raw) && raw[i+1] == 'u' {
			if i+2 < len(raw) && raw[i+2] == '{' {
				if end := strings.IndexByte(raw[i+3:], '}'); end > 0 {
					if v, err := strconv.ParseUint(raw[i+3:i+3+end], 16, 32); err == nil {
						b.WriteRune(rune(v))
						i += 3 + end + 1
						continue
					}
				}
			} else if i+6 <= len(raw) {
				if v, err := strconv.ParseUint(raw[i+2:i+6], 16, 32); err == nil {
					b.WriteRune(rune(v))
					i += 6
					continue
				}
			}
		}
		b.WriteByte(raw[i])
		i++
	}
	return b.String()
}

func formatSyntaxError(root *gotreesitter.Node, prefixLen int) error {
	if errNode := findFirstErrorNode(root); errNode != nil {
		pt := errNode.StartPoint()
		// parsePrefix is 1 line ("async function __evener_cell__() {\n"), so cell line == pt.Row.
		line := int(pt.Row)
		if int(errNode.StartByte()) < prefixLen || line < 1 {
			line = 1
		}
		return fmt.Errorf("SyntaxError: unexpected syntax at cell:%d:%d", line, pt.Column+1)
	}
	return errors.New("SyntaxError: invalid JavaScript in cell")
}

func findFirstErrorNode(n *gotreesitter.Node) *gotreesitter.Node {
	if n == nil || !n.HasErrorOrMissing() {
		return nil
	}
	if n.IsError() || n.IsMissing() {
		return n
	}
	for i := range n.ChildCount() {
		if found := findFirstErrorNode(n.Child(i)); found != nil {
			return found
		}
	}
	return n
}
