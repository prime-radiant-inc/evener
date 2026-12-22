package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/schema"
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

	t.Run("raw shell or Python pastes get tools.shell hint instead of ES module import hint", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			code string
		}{
			{"python_heredoc", "python3 - <<'EOF'\nimport numpy as np\nprint(np.zeros(2))\nEOF"},
			{"python_dash_py_heredoc", "python3 - <<'PY'\nimport os\nprint(1)\nPY"},
			{"python_dash_double_quoted_heredoc", "python3 - <<\"END\"\nimport sys\nprint(2)\nEND"},
			{"python_dash_bare", "python -\nimport sys"},
			{"shebang", "#!/usr/bin/env python3\nimport sys\nprint(sys.version)"},
			{"bash_cmd", "bash -lc 'echo ok'"},
			{"pytest_cmd", "pytest -q tests/"},
			{"cargo_cmd", "cargo test --workspace"},
			{"go_test_cmd", "go test ./..."},
			{"bare_heredoc", "cat <<EOF\nimport foo\nEOF"},
			{"cat_backslash_heredoc", "cat <<\\SCRIPT\nimport foo\nSCRIPT"},
			{"cat_tab_heredoc", "cat <<-SCRIPT\n\timport foo\n\tSCRIPT"},
			{"cat_spaced_single_quoted_heredoc", "cat << 'PY'\nimport os\nprint(1)\nPY"},
			{"python_spaced_double_quoted_heredoc", "python3 - << \"END\"\nimport sys\nEND"},
			{"cat_tab_spaced_heredoc", "cat <<- 'PY'\n\timport os\n\tPY"},
			{"tee_spaced_double_quoted_heredoc", "tee out.py << \"END\"\nimport sys\nEND"},
			{"cat_nospace_single_quoted_heredoc", "cat<<'PY'\nimport sys\nPY"},
			{"cat_nospace_bare_heredoc", "cat<<EOF\nhello\nEOF"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got := FormatCellError(CellErrorContext{
					Code:         tc.code,
					ErrorCode:    codemodewire.ErrCodeSyntax,
					ErrorMessage: "SyntaxError: unexpected syntax at cell:1:11",
				})
				if !strings.Contains(got, "tools.shell") {
					t.Fatalf("case %s missing tools.shell guidance:\n%s", tc.name, got)
				}
				if strings.Contains(got, "ES module") {
					t.Fatalf("case %s misfired ES module import hint:\n%s", tc.name, got)
				}
			})
		}
	})

	t.Run("raw shell heredoc failing with runtime ReferenceError gets tools.shell hint", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name   string
			code   string
			errMsg string
		}{
			{"bare_heredoc_runtime", "cat <<EOF\nhello\nEOF", "ReferenceError: 'cat' is not defined\n    at <anonymous> (cell:1:1)"},
			{"single_quoted_heredoc_runtime", "cat <<'EOF'\nhello\nEOF", "ReferenceError: 'cat' is not defined\n    at <anonymous> (cell:1:1)"},
			{"double_quoted_heredoc_runtime", "cat <<\"EOF\"\nhello\nEOF", "ReferenceError: 'cat' is not defined\n    at <anonymous> (cell:1:1)"},
			{"tab_stripped_heredoc_runtime", "cat <<-EOF\n\thello\n\tEOF", "ReferenceError: 'cat' is not defined\n    at <anonymous> (cell:1:1)"},
			{"cat_nospace_single_quoted_heredoc_runtime", "cat<<'PY'\nimport sys\nPY", "ReferenceError: 'cat' is not defined\n    at <anonymous> (cell:1:1)"},
			{"cat_nospace_bare_heredoc_runtime", "cat<<EOF\nhello\nEOF", "ReferenceError: 'cat' is not defined\n    at <anonymous> (cell:1:1)"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got := FormatCellError(CellErrorContext{
					Code:         tc.code,
					ErrorCode:    codemodewire.ErrCodeRuntime,
					ErrorMessage: tc.errMsg,
				})
				if !strings.Contains(got, "tools.shell") {
					t.Fatalf("case %s missing tools.shell guidance:\n%s", tc.name, got)
				}
				lines := strings.Split(got, "\n")
				if len(lines) < 2 || !strings.HasPrefix(lines[1], "Hint:") {
					t.Fatalf("case %s expected Hint line immediately after error header:\n%s", tc.name, got)
				}
			})
		}
	})

	t.Run("valid JS patterns and runtime JSON.parse SyntaxError do not false-positive raw shell paste hint", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			code    string
			errCode string
			errMsg  string
		}{
			{"runtime_json_parse", "python3 -c 'ok'\nJSON.parse('{bad}')", codemodewire.ErrCodeRuntime, "SyntaxError: unexpected token in JSON"},
			{"js_const_heredoc", "const x = await tools.shell({ command: \"cat <<'EOF'\\nhi\\nEOF\", intent: 'x' });\nreturn x;", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token"},
			{"js_return_prefix", "return python3 + 1;", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token"},
			{"js_comment_prefix", "// python3 -c 'hi'\nconst x = {;", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token"},
			{"js_bitshift_heredoc", "1<<EOF\nconst x = {;", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token"},
			{"js_tools_shell_call", "tools.shell({command: \"cat <<'EOF'\"})\nconst x = {;", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token"},
			{"js_python_assign", "python = 1 +;\n", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token"},
			{"js_sh_minus_c", "sh - c +;\n", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token"},
			{"js_bash_op", "bash + 1 =;\n", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token"},
			{"js_python_minus_num", "python - 1 +;\n", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token"},
			{"js_const_bitshift_eof", "const EOF = 2; const x = 1 << EOF;\nreturn JSON.parse(\"{\");", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token"},
			{"js_const_tools_shell_py_heredoc", "const r = await tools.shell({command: \"python3 - <<'PY'\\nprint(1)\\nPY\"});\nconst x = {;", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token"},
			{"js_bitshift_no_closing_delim", "flags << END;\nconst x = {;", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token"},
			{"js_assign_shift_no_closing_delim", "x = a << PY\nconst y = {;", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token"},
			{"js_const_shift_with_py_line", "const x = 1 << PY\nPY", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token"},
			{"js_flags_shift_spaced_no_closing_delim", "flags << MASK\nconst y = {;", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token"},
			{"runtime_ref_assign_shift_with_delim_line", "x = missingVar << PY\nPY", codemodewire.ErrCodeRuntime, "ReferenceError: 'missingVar' is not defined"},
			{"runtime_ref_const_shift_with_delim_line", "const PY = 1;\nconst x = missingVar << PY;\nPY", codemodewire.ErrCodeRuntime, "ReferenceError: 'missingVar' is not defined"},
			{"runtime_ref_nospace_assign_shift_with_delim_line", "x=missingVar<<PY\nPY", codemodewire.ErrCodeRuntime, "ReferenceError: 'missingVar' is not defined"},
			{"js_nospace_assign_shift_with_delim_line", "x=1<<PY\nPY", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token"},
			{"js_nospace_const_shift_with_delim_line", "const x=1<<PY\nPY", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token"},
			{"runtime_ref_shell_prefix_without_heredoc", "python - 1", codemodewire.ErrCodeRuntime, "ReferenceError: 'python' is not defined"},
			{"runtime_typeerror_not_undefined_name", "cat <<EOF\nhello\nEOF", codemodewire.ErrCodeRuntime, "TypeError: not a function"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got := FormatCellError(CellErrorContext{
					Code:         tc.code,
					ErrorCode:    tc.errCode,
					ErrorMessage: tc.errMsg,
				})
				if strings.Contains(got, "not shell or Python") {
					t.Fatalf("case %s falsely emitted raw shell/Python paste hint:\n%s", tc.name, got)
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

func TestCodeModeBridge_SelfCorrectingErrorEnrichment(t *testing.T) {
	t.Parallel()

	catalog := NewCatalog([]CatalogEntry{
		{
			CanonicalName:  "mcp__github__list_pull_requests",
			NormalizedName: "mcp__github__list_pull_requests",
			Summary:        "List pull requests for a GitHub repository.",
			Parameters: map[string]any{
				"type":     "object",
				"required": []any{"owner", "repo"},
				"properties": map[string]any{
					"owner": map[string]any{"type": "string"},
					"repo":  map[string]any{"type": "string"},
				},
			},
		},
		{
			CanonicalName:  "mcp__github__get_pull_request",
			NormalizedName: "mcp__github__get_pull_request",
			Summary:        "Get details for a single GitHub pull request.",
			Parameters:     map[string]any{"type": "object"},
		},
		{
			CanonicalName:  "read_file",
			NormalizedName: "read_file",
			Summary:        "Read file contents from workspace.",
			Parameters: map[string]any{
				"type":     "object",
				"required": []any{"file_path"},
				"properties": map[string]any{
					"file_path": map[string]any{"type": "string"},
					"offset":    map[string]any{"type": "integer"},
				},
			},
		},
	})

	t.Run("unknown tool returns top BM25 matches and tools.describe hint; validation error appends inline .d.ts", func(t *testing.T) {
		t.Parallel()
		var unknownResp, validationResp, schemaResp codemodewire.HostResponsePayload

		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "err-enrich-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("err-enrich-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					call := func(reqID, method string, args any) codemodewire.HostResponsePayload {
						raw, _ := json.Marshal(args)
						hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, reqID, codemodewire.HostCallPayload{
							Method: method,
							Args:   raw,
						})
						_ = send(hc)
						rf, _ := fr.ReadFrame()
						var hr codemodewire.HostResponsePayload
						_ = codemodewire.DecodePayload(rf, &hr)
						return hr
					}

					unknownResp = call("hc_unk", "tool", map[string]any{"name": "list_pull_requests", "args": map[string]any{}})
					validationResp = call("hc_val", "tool", map[string]any{"name": "read_file", "args": map[string]any{}})
					schemaResp = call("hc_schema", "llm_query", map[string]any{
						"prompt": "return json",
						"schema": map[string]any{"type": "object", "required": []any{"status"}},
					})

					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: true})
					_ = send(done)
				}), nil
			},
		})
		defer pool.Close()

		longReply := strings.Repeat("Z", 400)
		host := &stubBridgeHost{
			execTool: func(ctx context.Context, req BridgeToolRequest) BridgeToolResult {
				if req.Name == "read_file" {
					return BridgeToolResult{
						OK:           false,
						ErrorCode:    "validation",
						ErrorMessage: "missing required property file_path",
						Record:       schema.CodeToolCallRecord{Tool: "read_file", OK: false, ErrorCode: "validation"},
					}
				}
				return BridgeToolResult{
					OK:           false,
					ErrorCode:    "rejected",
					ErrorMessage: "unknown tool " + req.Name,
					Record:       schema.CodeToolCallRecord{Tool: req.Name, OK: false, ErrorCode: "rejected"},
				}
			},
			llmQuery: func(ctx context.Context, req BridgeLLMRequest) BridgeLLMResult {
				return BridgeLLMResult{
					Text: longReply,
					Err:  &singlecall.SchemaValidationError{Stage: "validate", Err: errors.New("missing properties: 'status'")},
				}
			},
		}

		lease, err := pool.Acquire(context.Background(), "sess-enrich")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Release()

		_ = ExecuteCell(context.Background(), CellRequest{
			CellID:  "cell-enrich",
			CellGen: 1,
			Code:    "return 1",
			Lease:   lease,
			Host:    host,
			Catalog: catalog,
		})

		if unknownResp.OK || unknownResp.Error == nil {
			t.Fatalf("expected unknown tool error, got %+v", unknownResp)
		}
		if !strings.Contains(unknownResp.Error.Message, "mcp__github__list_pull_requests") ||
			!strings.Contains(unknownResp.Error.Message, `tools.describe("mcp__github__list_pull_requests")`) {
			t.Fatalf("unknown tool error missing BM25 suggestion / tools.describe hint:\n%s", unknownResp.Error.Message)
		}

		if validationResp.OK || validationResp.Error == nil {
			t.Fatalf("expected validation error, got %+v", validationResp)
		}
		if !strings.Contains(validationResp.Error.Message, "declare function read_file(") ||
			!strings.Contains(validationResp.Error.Message, "file_path: string") {
			t.Fatalf("validation error missing inline .d.ts signature:\n%s", validationResp.Error.Message)
		}

		if schemaResp.OK || schemaResp.Error == nil || schemaResp.Error.Name != "SchemaValidationError" {
			t.Fatalf("expected SchemaValidationError, got %+v", schemaResp)
		}
		if !strings.Contains(schemaResp.Error.Message, "status") {
			t.Fatalf("SchemaValidationError missing validation path detail:\n%s", schemaResp.Error.Message)
		}
		var scMeta struct {
			Stage      string `json:"stage"`
			RawPreview string `json:"raw_preview"`
		}
		if err := json.Unmarshal(schemaResp.Error.StructuredContent, &scMeta); err != nil {
			t.Fatalf("decode SchemaValidationError structured_content: %v", err)
		}
		if scMeta.RawPreview == "" || len(scMeta.RawPreview) > MaxSchemaReplyPreviewChars {
			t.Fatalf("SchemaValidationError raw_preview len = %d, want in (0, %d]", len(scMeta.RawPreview), MaxSchemaReplyPreviewChars)
		}
	})

	t.Run("validation error on aliased tool resolves canonical name for inline .d.ts", func(t *testing.T) {
		t.Parallel()
		aliasCat := NewCatalog([]CatalogEntry{
			{
				CanonicalName:  "shell",
				WireName:       "shell",
				NormalizedName: "shell",
				Summary:        "Run a shell command.",
				Parameters: map[string]any{
					"type":     "object",
					"required": []any{"command"},
					"properties": map[string]any{
						"command": map[string]any{"type": "string"},
					},
				},
			},
		})
		var aliasValResp codemodewire.HostResponsePayload
		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "alias-val-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("alias-val-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					raw, _ := json.Marshal(map[string]any{"name": "run_shell_command", "args": map[string]any{"timeout_ms": 1000}})
					hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_alias", codemodewire.HostCallPayload{
						Method: "tool",
						Args:   raw,
					})
					_ = send(hc)
					rf, _ := fr.ReadFrame()
					_ = codemodewire.DecodePayload(rf, &aliasValResp)
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: true})
					_ = send(done)
				}), nil
			},
		})
		defer pool.Close()

		host := &stubBridgeHost{
			execTool: func(ctx context.Context, req BridgeToolRequest) BridgeToolResult {
				return BridgeToolResult{
					OK:           false,
					ErrorCode:    "validation",
					ErrorMessage: "additional properties 'timeout_ms' not allowed",
					Record:       schema.CodeToolCallRecord{Tool: "shell", OK: false, ErrorCode: "validation"},
				}
			},
		}
		lease, err := pool.Acquire(context.Background(), "sess-alias-val")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Release()
		_ = ExecuteCell(context.Background(), CellRequest{
			CellID: "cell-alias-val", CellGen: 1, Code: "return 1",
			Lease: lease, Host: host, Catalog: aliasCat,
		})
		if aliasValResp.OK || aliasValResp.Error == nil || !strings.Contains(aliasValResp.Error.Message, "declare function shell(") {
			t.Fatalf("aliased validation error missing canonical .d.ts signature: %+v", aliasValResp)
		}
	})

	t.Run("timeout error includes limit, cancelled in-flight calls, partial output, and launched handles", func(t *testing.T) {
		t.Parallel()
		inFlightReady := make(chan struct{})
		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "timeout-diag-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("timeout-diag-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					out, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
						Channel: "log",
						Data:    "partial-progress-marker",
					})
					_ = send(out)

					hcLaunch, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_launch", codemodewire.HostCallPayload{
						Method: "tool",
						Args:   json.RawMessage(`{"name":"shell","args":{"command":"sleep 10"}}`),
					})
					_ = send(hcLaunch)
					_, _ = fr.ReadFrame()

					hcSlow, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_slow", codemodewire.HostCallPayload{
						Method: "tool",
						Args:   json.RawMessage(`{"name":"read_file","args":{"file_path":"slow.txt"}}`),
					})
					_ = send(hcSlow)

					for {
						rf, err := fr.ReadFrame()
						if err != nil {
							return
						}
						if rf.Type == codemodewire.FrameCancelCell {
							done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
								OK:        false,
								ErrorCode: codemodewire.ErrCodeInterrupted,
								Error:     "InternalError: interrupted",
							})
							_ = send(done)
							return
						}
					}
				}), nil
			},
		})
		defer pool.Close()

		host := &stubBridgeHost{
			execTool: func(ctx context.Context, req BridgeToolRequest) BridgeToolResult {
				if req.Name == "shell" {
					return BridgeToolResult{
						OK:             true,
						Value:          map[string]any{"job_id": "job_bg_77"},
						LaunchedHandle: "job_bg_77",
						Record:         schema.CodeToolCallRecord{Tool: "shell", OK: true, LaunchedHandle: "job_bg_77"},
					}
				}
				close(inFlightReady)
				<-ctx.Done()
				return BridgeToolResult{OK: false, ErrorCode: "canceled", ErrorMessage: ctx.Err().Error()}
			},
		}

		lease, err := pool.Acquire(context.Background(), "sess-timeout-diag")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Release()

		clk := agenttest.NewFakeClock()
		resCh := make(chan CellResult, 1)
		go func() {
			resCh <- ExecuteCell(context.Background(), CellRequest{
				CellID:    "cell-timeout-diag",
				CellGen:   1,
				Code:      "await tools.read_file({file_path: 'slow.txt'})",
				TimeoutMS: 60,
				Limits: CellLimits{
					CancelDrainTimeout: 200 * time.Millisecond,
				},
				Lease:   lease,
				Host:    host,
				Catalog: catalog,
				Clock:   clk,
			})
		}()

		select {
		case <-inFlightReady:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for in-flight tool call")
		}
		clk.Advance(60 * time.Millisecond)

		var res CellResult
		select {
		case res = <-resCh:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for ExecuteCell after fake-clock timeout")
		}
		if res.OK || res.Status != "timeout" {
			t.Fatalf("expected timeout, got ok=%v status=%q", res.OK, res.Status)
		}
		for _, want := range []string{
			"partial-progress-marker",
			"job_bg_77",
			"tool:read_file",
			"60",
		} {
			if !strings.Contains(res.Output, want) {
				t.Fatalf("timeout output missing %q:\n%s", want, res.Output)
			}
		}
	})
}

func TestIsTemplateLiteralEscapeError_QuickJSUnexpectedSyntaxWithBacktick(t *testing.T) {
	t.Parallel()
	if !isTemplateLiteralEscapeError("SyntaxError: unexpected syntax at cell:1:14", "const s = `a ${b}`", 1) {
		t.Fatal("unexpected-syntax error containing a template literal was not classified as a template escape error")
	}
	if isTemplateLiteralEscapeError("SyntaxError: unexpected syntax at cell:1:29", "const x = ;", 1) {
		t.Fatal("unexpected-syntax error without a template literal was classified as a template escape error")
	}
	// A backtick elsewhere on the reported line is not evidence that the
	// reported syntax error came from template-literal escaping.
	far := "const s = `ok`; const broken = 1; const stillBroken = ;"
	if isTemplateLiteralEscapeError("SyntaxError: unexpected syntax at cell:1:55", far, 1) {
		t.Fatal("unexpected-syntax error far from the line's backtick was classified as a template escape error")
	}
}
