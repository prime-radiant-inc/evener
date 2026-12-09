package codemode

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/codemodewire"
)

func TestFormatCellError_SourceExcerptAndHints(t *testing.T) {
	t.Parallel()

	t.Run("renders 3-line source excerpt with line-number gutter from original cell line", func(t *testing.T) {
		t.Parallel()
		code := strings.Join([]string{
			"// line 1",
			"const a = 1;",
			"const b = 2;",
			"const bad = missingSymbol + a;",
			"return bad + b;",
		}, "\n")
		formatted := FormatCellError(CellErrorContext{
			Code:         code,
			ErrorCode:    codemodewire.ErrCodeRuntime,
			ErrorMessage: "ReferenceError: 'missingSymbol' is not defined\n    at <anonymous> (cell:4)",
		})
		for _, want := range []string{
			"3 | const b = 2;",
			"> 4 | const bad = missingSymbol + a;",
			"5 | return bad + b;",
		} {
			if !strings.Contains(formatted, want) {
				t.Fatalf("formatted error missing excerpt line %q:\n%s", want, formatted)
			}
		}
	})

	t.Run("ambient Node/FS globals and import syntax emit a sandbox hint immediately after header", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			code    string
			errCode string
			errMsg  string
			hasLine bool
		}{
			{"fs", "const a = 1;\nfs.readFileSync('x');", codemodewire.ErrCodeRuntime, "ReferenceError: 'fs' is not defined\n    at <anonymous> (cell:2:1)", true},
			{"require", "const a = 1;\nconst fs = require('fs');", codemodewire.ErrCodeRuntime, "ReferenceError: 'require' is not defined\n    at <anonymous> (cell:2:12)", true},
			{"process", "return process.env.HOME", codemodewire.ErrCodeRuntime, "ReferenceError: 'process' is not defined\n    at <anonymous> (cell:1)", false},
			{"fetch", "await fetch('https://example.com')", codemodewire.ErrCodeRuntime, "ReferenceError: 'fetch' is not defined\n    at <anonymous> (cell:1)", false},
			{"Buffer", "const a = 1;\nconst b = Buffer.from('hi');", codemodewire.ErrCodeRuntime, "ReferenceError: 'Buffer' is not defined\n    at <anonymous> (cell:2:11)", true},
			{"import", "import fs from 'fs';", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token 'import'", false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got := FormatCellError(CellErrorContext{
					Code:         tc.code,
					ErrorCode:    tc.errCode,
					ErrorMessage: tc.errMsg,
				})
				lines := strings.Split(got, "\n")
				if len(lines) < 2 || !strings.HasPrefix(lines[1], "Hint:") {
					t.Fatalf("case %s expected Hint line immediately after error header:\n%s", tc.name, got)
				}
				if tc.hasLine {
					excerptIdx := -1
					for i, ln := range lines {
						if strings.HasPrefix(ln, "> 2 |") {
							excerptIdx = i
							break
						}
					}
					if excerptIdx <= 1 {
						t.Fatalf("case %s expected source excerpt after hint line (excerptIdx=%d):\n%s", tc.name, excerptIdx, got)
					}
				}
			})
		}
	})

	t.Run("timeout and limit errors append limit diagnostics and sorted cancelled in-flight calls", func(t *testing.T) {
		t.Parallel()
		got := FormatCellError(CellErrorContext{
			Code:              "await sleep(60000);",
			ErrorCode:         "timeout",
			ErrorMessage:      "code cell timed out after 5000 ms",
			TimeoutMS:         5000,
			CancelledInFlight: []string{"sleep", "alpha"},
		})
		for _, want := range []string{"[limit_diagnostics]", "limit=timeout_ms=5000", "cancelled_in_flight=[alpha, sleep]"} {
			if !strings.Contains(got, want) {
				t.Fatalf("formatted timeout error missing %q:\n%s", want, got)
			}
		}
	})
}

func TestFormatCellError_TemplateLiteralEscapingHint(t *testing.T) {
	t.Parallel()

	t.Run("unterminated template literal gets escaping hint", func(t *testing.T) {
		t.Parallel()
		got := FormatCellError(CellErrorContext{
			Code:         "const s = `hello ${world`;",
			ErrorCode:    codemodewire.ErrCodeSyntax,
			ErrorMessage: "SyntaxError: unterminated template literal",
		})
		if !strings.Contains(got, "String.raw") {
			t.Fatalf("expected String.raw hint, got:\n%s", got)
		}
	})

	t.Run("ReferenceError on interpolation line inside template literal gets escaping hint", func(t *testing.T) {
		t.Parallel()
		code := "const src = `\nprintln(s\"diff=${got.diff(want)}\")\n`;"
		got := FormatCellError(CellErrorContext{
			Code:         code,
			ErrorCode:    codemodewire.ErrCodeRuntime,
			ErrorMessage: "ReferenceError: 'got' is not defined\n    at <anonymous> (cell:2:18)",
		})
		if !strings.Contains(got, "String.raw") {
			t.Fatalf("expected String.raw hint on ${...} ReferenceError, got:\n%s", got)
		}
	})

	t.Run("TypeError on double-backtick line gets escaping hint", func(t *testing.T) {
		t.Parallel()
		code := "const doc = `\nstate machine (``initial_state``)\n`;"
		got := FormatCellError(CellErrorContext{
			Code:         code,
			ErrorCode:    codemodewire.ErrCodeRuntime,
			ErrorMessage: "TypeError: not a function\n    at <anonymous> (cell:2:17)",
		})
		if !strings.Contains(got, "String.raw") {
			t.Fatalf("expected String.raw hint on backtick TypeError, got:\n%s", got)
		}
	})

	t.Run("ordinary ReferenceError without template literal omits template hint", func(t *testing.T) {
		t.Parallel()
		code := "const x = unknownVar + 1;\nreturn x;"
		got := FormatCellError(CellErrorContext{
			Code:         code,
			ErrorCode:    codemodewire.ErrCodeRuntime,
			ErrorMessage: "ReferenceError: 'unknownVar' is not defined\n    at <anonymous> (cell:1:11)",
		})
		if strings.Contains(got, "String.raw") {
			t.Fatalf("unexpected template-literal hint on ordinary ReferenceError:\n%s", got)
		}
	})
}
