package codeworker

import (
	"testing"
	"unicode/utf8"
)

// FuzzCompileCellAndRemapStack exercises JS cell compilation, top-level binding
// rewriting, reserved-global rejection, and stack-frame line remapping against
// arbitrary user source and error strings (including column-less stack frames).
func FuzzCompileCellAndRemapStack(f *testing.F) {
	f.Add("const x = 1;\nreturn x + 1;", "ReferenceError: y is not defined\n    at <eval> (<eval>:4:12)\n    at <eval> (<eval>:5)")
	f.Add("const tools = 1;", "SyntaxError: bad")
	f.Add("async function foo() { return await tools.list(); }\nreturn foo();", "Error: boom\n    at foo (<input>:10)")
	f.Add("", "")

	f.Fuzz(func(t *testing.T, code, errMsg string) {
		compiled, lineMap, err := CompileCellMapped(code)
		if err == nil {
			if utf8.ValidString(code) && !utf8.ValidString(compiled) {
				t.Fatalf("CompileCellMapped produced invalid UTF-8 from valid code")
			}
			remapped := RemapCellStack(errMsg, lineMap)
			if utf8.ValidString(errMsg) && !utf8.ValidString(remapped) {
				t.Fatalf("RemapCellStack produced invalid UTF-8 from valid error")
			}
		}
		_ = RemapCellStack(errMsg, nil)
	})
}
