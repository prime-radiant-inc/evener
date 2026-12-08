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

// isReservedWorkspaceGlobal reports names that must not be promoted onto
// __evener_ws__, because cells run inside `with (__evener_ws__)` and binding
// one of these names shadows the runtime API for the rest of the session.
func isReservedWorkspaceGlobal(name string) bool {
	if strings.HasPrefix(name, "__evener") || name == "__cellSettled" || name == "__hostCall" || name == "__hostCallSync" {
		return true
	}
	switch name {
	case "tools", "artifacts", "llm", "agents", "workspace",
		"phase", "communicate", "console", "store", "load", "exit",
		"fs", "path", "Buffer", "process", "require":
		return true
	}
	return false
}

// builtinModuleGlobal reports the pre-bound runtime global a built-in Node
// module maps onto ("" when the module has none, such as fs/promises).
func builtinModuleGlobal(module string) string {
	switch module {
	case "fs", "node:fs":
		return "fs"
	case "path", "node:path":
		return "path"
	case "buffer", "node:buffer":
		return "Buffer"
	case "process", "node:process":
		return "process"
	}
	return ""
}

// isBuiltinNodeModule reports whether require()/import of module resolves
// inside the run_code runtime.
func isBuiltinNodeModule(module string) bool {
	switch module {
	case "fs", "node:fs", "fs/promises", "node:fs/promises",
		"path", "node:path", "buffer", "node:buffer", "process", "node:process":
		return true
	}
	return false
}

const builtinNodeModulesList = "fs, node:fs, fs/promises, node:fs/promises, path, node:path, buffer, node:buffer, process, node:process"

// moduleFromLiteral extracts the module name from a plain single- or
// double-quoted string literal token, reporting false for anything with an
// escape so only statically resolvable names take the module paths.
func moduleFromLiteral(lit string) (string, bool) {
	if len(lit) < 2 {
		return "", false
	}
	q := lit[0]
	if (q != '\'' && q != '"') || lit[len(lit)-1] != q {
		return "", false
	}
	body := lit[1 : len(lit)-1]
	if strings.ContainsRune(body, '\\') {
		return "", false
	}
	return body, true
}

// CompileCellMapped promotes top-level declarations into the persistent
// workspace object, wraps the cell body in an async IIFE with both synchronous
// `try { ... } finally { globalThis.__cellSettled = true; }` and outer
// `.then/.catch` settlement latches, and returns lineMap, where
// lineMap[compiledLine] (1-based) is the corresponding 1-based line number in
// the original cell code, or 0 for synthetic wrapper preamble/epilogue lines.
func CompileCellMapped(code string) (string, []int, error) {
	hoisted, hoistedLines, body, bodyLines, err := compileCellBodyMapped(code)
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
	edits          []spanEdit
	hoisted        strings.Builder
	hoistedLn      []int
	hoistedVars    []string
	hoistedVarSeen map[string]bool
}

func (e *cellEditor) recordHoistedVar(rawName, decoded string) error {
	if isReservedWorkspaceGlobal(decoded) {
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
func compileCellBodyMapped(code string) (string, []int, string, []int, error) {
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
		lang:      lang,
		code:      code,
		wrapped:   wrapped,
		prefixLen: len(parsePrefix),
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
		if isReservedWorkspaceGlobal(decoded) {
			return reservedGlobalBindingError{name: decoded}
		}
		start, end := e.span(stmt)
		if start < 0 || end > len(e.code) || start >= end {
			return nil
		}
		fnSrc := e.code[start:end]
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
		if isReservedWorkspaceGlobal(decoded) {
			return reservedGlobalBindingError{name: decoded}
		}
		start, end := e.span(stmt)
		if start < 0 || end > len(e.code) || start >= end {
			return nil
		}
		e.addEdit(start, start, ";("+wsIdent+"."+rawName+" = ")
		e.addEdit(end, end, ");")
		return nil

	case "lexical_declaration", "variable_declaration":
		return e.rewriteVarDecl(stmt, true)

	case "import_statement":
		// ESM import of a built-in Node module, rewritten to require(...).
		return e.rewriteImportStatement(stmt)

	default:
		return e.walkCellStmt(stmt, true)
	}
}

func (e *cellEditor) rewriteVarDecl(stmt *gotreesitter.Node, inBlock bool) error {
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
				if isReservedWorkspaceGlobal(decoded) {
					return reservedGlobalBindingError{name: decoded}
				}
				idStart, idEnd := e.span(nameNode)
				e.addEdit(idStart, idEnd, "("+wsIdent+"."+rawName+" = undefined)")
			}
			continue
		}
		if isRedundantBuiltinRequireDecl(e, nameNode, valNode) {
			// `const fs = require('fs')` and friends bind a name the runtime
			// global already provides. Consume and drop the declarator only
			// when the initializer is exactly that require call, so it neither
			// rejects the cell nor pollutes the workspace snapshot; any other
			// initializer binds a different value and keeps the reserved-global
			// rejection inside rewriteBindingPattern.
			dStart, dEnd := e.span(decl)
			e.addEdit(dStart, dEnd, "void 0")
			continue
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

// isRedundantBuiltinRequireDecl reports whether the declarator binds a
// reserved runtime global to exactly the built-in module value that global
// already holds (`const fs = require('fs')`,
// `const Buffer = require('buffer').Buffer`), so the declarator can be
// dropped instead of rejected. Any longer initializer — a bracket access, a
// logical continuation, an arithmetic operand — binds a different value and
// must be rejected instead.
func isRedundantBuiltinRequireDecl(e *cellEditor, nameNode, valNode *gotreesitter.Node) bool {
	if nameNode.Type(e.lang) != "identifier" {
		return false
	}
	decoded := decodeJSIdent(nameNode.Text(e.wrapped))
	if !isReservedWorkspaceGlobal(decoded) {
		return false
	}
	call, member := valNode, ""
	if valNode.Type(e.lang) == "member_expression" {
		// A non-computed member expression carries exactly two named
		// children, object then property (the property aliased to
		// property_identifier), which is the shape `require('buffer').Buffer`
		// parses to.
		obj, prop := valNode.NamedChild(0), valNode.NamedChild(1)
		if obj == nil || prop == nil {
			return false
		}
		call, member = obj, prop.Text(e.wrapped)
	}
	if call.Type(e.lang) != "call_expression" {
		return false
	}
	fn := call.ChildByFieldName("function", e.lang)
	if fn == nil || fn.Type(e.lang) != "identifier" || fn.Text(e.wrapped) != "require" {
		return false
	}
	args := call.ChildByFieldName("arguments", e.lang)
	if args == nil || args.NamedChildCount() != 1 {
		return false
	}
	lit := args.NamedChild(0)
	if lit == nil || lit.Type(e.lang) != "string" {
		return false
	}
	module, ok := moduleFromLiteral(lit.Text(e.wrapped))
	if !ok || !isBuiltinNodeModule(module) {
		return false
	}
	switch decoded {
	case "fs", "path", "process":
		// require('fs').promises binds a different value; only the bare module
		// re-binds the global.
		return member == "" && builtinModuleGlobal(module) == decoded
	case "Buffer":
		// require('buffer') is the module namespace; only .Buffer is the class.
		return member == "Buffer" && builtinModuleGlobal(module) == "Buffer"
	}
	return false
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
		} else if isReservedWorkspaceGlobal(decoded) {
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
		} else if isReservedWorkspaceGlobal(decoded) {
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

// importSpec is one binding an ESM import declares: local is the bound name
// and imported the exported name it aliases ("" for default and namespace
// imports, which bind the module object).
type importSpec struct {
	local    string
	imported string
}

// rewriteImportStatement rewrites a top-level ESM import of a built-in Node
// module: bindings that name a pre-bound runtime global are dropped, every
// other binding is promoted onto the workspace from require(<module>), and an
// import of any other module is a compile-time SyntaxError naming the
// built-ins. An import whose source is not a statically resolvable plain
// string is left verbatim so QuickJS reports the exact SyntaxError.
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
		case "string":
			source = ch
		}
	}
	if source == nil {
		return nil
	}
	moduleLit := source.Text(e.wrapped)
	module, ok := moduleFromLiteral(moduleLit)
	if !ok {
		return nil
	}
	if !isBuiltinNodeModule(module) {
		return fmt.Errorf("SyntaxError: import of module %q is not available inside run_code (built-in modules: %s)", module, builtinNodeModulesList)
	}

	var specs []importSpec
	if clause != nil {
		for i := range clause.NamedChildCount() {
			ch := clause.NamedChild(i)
			if ch == nil || ch.IsExtra() {
				continue
			}
			switch ch.Type(e.lang) {
			case "identifier":
				// Default import binds the module object.
				specs = append(specs, importSpec{local: ch.Text(e.wrapped)})
			case "namespace_import":
				if id := ch.NamedChild(0); id != nil && id.Type(e.lang) == "identifier" {
					specs = append(specs, importSpec{local: id.Text(e.wrapped)})
				}
			case "named_imports":
				for j := range ch.NamedChildCount() {
					sp := ch.NamedChild(j)
					if sp == nil || sp.Type(e.lang) != "import_specifier" {
						continue
					}
					imported := ""
					local := ""
					if n := sp.NamedChild(0); n != nil && n.Type(e.lang) == "identifier" {
						imported = n.Text(e.wrapped)
						local = imported
					}
					if sp.NamedChildCount() > 1 {
						if a := sp.NamedChild(1); a != nil && a.Type(e.lang) == "identifier" {
							local = a.Text(e.wrapped)
						}
					}
					if local == "" {
						continue
					}
					specs = append(specs, importSpec{local: local, imported: imported})
				}
			}
		}
	}

	var exprs []string
	for _, spec := range specs {
		decoded := decodeJSIdent(spec.local)
		if isReservedWorkspaceGlobal(decoded) {
			// A default or namespace import of the matching built-in re-binds
			// the same runtime global, so the binding is dropped; `{ Buffer }`
			// from 'buffer' is the one named form that is equivalent. Every
			// other named import aliased onto a reserved name (e.g.
			// `import { promises as fs }`) binds a different value and is
			// rejected rather than silently re-bound.
			if (spec.imported == "" || (spec.imported == "Buffer" && decoded == "Buffer")) &&
				builtinModuleGlobal(module) == decoded {
				continue
			}
			return reservedGlobalBindingError{name: decoded}
		}
		access := "require(" + moduleLit + ")"
		if spec.imported != "" {
			access += "." + spec.imported
		}
		exprs = append(exprs, "("+wsIdent+"."+spec.local+" = "+access+")")
	}
	repl := ";"
	if len(exprs) > 0 {
		repl = ";(" + strings.Join(exprs, ", ") + ");"
	}
	// Keep 1:1 line numbers for the statements that follow, exactly like the
	// function-declaration rewrite pads its replacement.
	repl += strings.Repeat("\n", strings.Count(e.code[start:end], "\n"))
	e.addEdit(start, end, repl)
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
		return e.rewriteVarDecl(stmt, inBlock)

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
	if len(e.edits) == 0 {
		return e.code
	}
	slices.SortFunc(e.edits, func(a, b spanEdit) int {
		if c := cmp.Compare(a.start, b.start); c != 0 {
			return c
		}
		if c := cmp.Compare(a.end, b.end); c != 0 {
			return c
		}
		return cmp.Compare(a.order, b.order)
	})
	var b strings.Builder
	b.Grow(len(e.code) + len(e.edits)*24)
	cursor := 0
	for _, ed := range e.edits {
		if ed.start < cursor {
			continue
		}
		b.WriteString(e.code[cursor:ed.start])
		b.WriteString(ed.text)
		cursor = ed.end
	}
	b.WriteString(e.code[cursor:])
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
