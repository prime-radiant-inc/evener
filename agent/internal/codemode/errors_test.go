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
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/schema"
)

func TestFormatCellError_SourceExcerptAndAmbientHints(t *testing.T) {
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

	t.Run("ambient Node/FS globals and import syntax include bridge namespace hint", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			code    string
			errCode string
			errMsg  string
		}{
			{"fs", "fs.readFileSync('x')", codemodewire.ErrCodeRuntime, "ReferenceError: 'fs' is not defined\n    at <anonymous> (cell:1)"},
			{"require", "const x = require('fs')", codemodewire.ErrCodeRuntime, "ReferenceError: 'require' is not defined\n    at <anonymous> (cell:1)"},
			{"process", "return process.env.HOME", codemodewire.ErrCodeRuntime, "ReferenceError: 'process' is not defined\n    at <anonymous> (cell:1)"},
			{"fetch", "await fetch('https://example.com')", codemodewire.ErrCodeRuntime, "ReferenceError: 'fetch' is not defined\n    at <anonymous> (cell:1)"},
			{"Buffer", "Buffer.from('abc')", codemodewire.ErrCodeRuntime, "ReferenceError: 'Buffer' is not defined\n    at <anonymous> (cell:1)"},
			{"import", "import fs from 'fs';", codemodewire.ErrCodeSyntax, "SyntaxError: unexpected token 'import'"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got := FormatCellError(CellErrorContext{
					Code:         tc.code,
					ErrorCode:    tc.errCode,
					ErrorMessage: tc.errMsg,
				})
				for _, ns := range []string{"tools.*", "artifacts.*", "llm.*", "agents.*"} {
					if !strings.Contains(got, ns) {
						t.Fatalf("case %s missing bridge namespace %q:\n%s", tc.name, ns, got)
					}
				}
			})
		}
	})

	t.Run("ambient Node/FS hint appears immediately after error header and before source excerpt", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			code   string
			errMsg string
		}{
			{"Buffer", "const a = 1;\nconst b = Buffer.from('hi');\nreturn b;", "ReferenceError: 'Buffer' is not defined\n    at <anonymous> (cell:2:11)"},
			{"require", "const a = 1;\nconst fs = require('fs');\nreturn fs;", "ReferenceError: 'require' is not defined\n    at <anonymous> (cell:2:12)"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got := FormatCellError(CellErrorContext{
					Code:         tc.code,
					ErrorCode:    codemodewire.ErrCodeRuntime,
					ErrorMessage: tc.errMsg,
				})
				lines := strings.Split(got, "\n")
				hintLineIdx := -1
				excerptLineIdx := -1
				for i, ln := range lines {
					if hintLineIdx < 0 && strings.Contains(ln, "tools.*") && strings.Contains(ln, "artifacts.*") {
						hintLineIdx = i
					}
					if excerptLineIdx < 0 && strings.HasPrefix(ln, "> 2 |") {
						excerptLineIdx = i
					}
				}
				if hintLineIdx != 1 {
					t.Fatalf("case %s hint line index = %d, want 1 (immediately after error header):\n%s", tc.name, hintLineIdx, got)
				}
				if excerptLineIdx <= hintLineIdx {
					t.Fatalf("case %s source excerpt line index = %d, want > hint line index %d:\n%s", tc.name, excerptLineIdx, hintLineIdx, got)
				}
			})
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

					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
						OK: true,
					})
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

		// 1. Unknown tool carries top BM25 match and tools.describe("<match>") suggestion.
		if unknownResp.OK || unknownResp.Error == nil {
			t.Fatalf("expected unknown tool error, got %+v", unknownResp)
		}
		if !strings.Contains(unknownResp.Error.Message, "mcp__github__list_pull_requests") ||
			!strings.Contains(unknownResp.Error.Message, `tools.describe("mcp__github__list_pull_requests")`) {
			t.Fatalf("unknown tool error missing BM25 suggestion / tools.describe hint:\n%s", unknownResp.Error.Message)
		}

		// 2. Validation error appends inline .d.ts signature for read_file.
		if validationResp.OK || validationResp.Error == nil {
			t.Fatalf("expected validation error, got %+v", validationResp)
		}
		if !strings.Contains(validationResp.Error.Message, "declare function read_file(") ||
			!strings.Contains(validationResp.Error.Message, "file_path: string") {
			t.Fatalf("validation error missing inline .d.ts signature:\n%s", validationResp.Error.Message)
		}

		// 3. SchemaValidationError includes validation detail AND bounded <=200-char raw reply preview.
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

	t.Run("timeout error includes limit, remaining budget, cancelled in-flight calls, partial output, and launched handles", func(t *testing.T) {
		t.Parallel()
		inFlightReady := make(chan struct{})
		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "timeout-diag-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("timeout-diag-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					// Emit partial output.
					out, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
						Channel: "log",
						Data:    "partial-progress-marker",
					})
					_ = send(out)

					// Launch one completed call returning a handle.
					hcLaunch, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_launch", codemodewire.HostCallPayload{
						Method: "tool",
						Args:   json.RawMessage(`{"name":"shell","args":{"command":"sleep 10"}}`),
					})
					_ = send(hcLaunch)
					_, _ = fr.ReadFrame()

					// Launch a slow in-flight tool that will be cancelled by cell timeout.
					hcSlow, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_slow", codemodewire.HostCallPayload{
						Method: "tool",
						Args:   json.RawMessage(`{"name":"read_file","args":{"file_path":"slow.txt"}}`),
					})
					_ = send(hcSlow)

					// Wait for cancel_cell then reply cell_done.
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

		budget := NewRootCodeBudget(BudgetConfig{
			MaxLLMQueries: 10,
			MaxAgentRuns:  5,
			MaxTokens:     50_000,
		})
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

		res := ExecuteCell(context.Background(), CellRequest{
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
			Budget:  budget,
		})

		<-inFlightReady
		if res.OK || res.Status != "timeout" {
			t.Fatalf("expected timeout, got ok=%v status=%q", res.OK, res.Status)
		}
		for _, want := range []string{
			"partial-progress-marker",
			"job_bg_77",
			"tool:read_file",
			"50000",
			"60",
		} {
			if !strings.Contains(res.Output, want) {
				t.Fatalf("timeout output missing %q:\n%s", want, res.Output)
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
		if !strings.Contains(got, "String.raw") || !strings.Contains(got, "template literals") {
			t.Fatalf("expected template-literal escaping hint, got:\n%s", got)
		}
	})

	t.Run("ReferenceError on Scala interpolation line inside template literal gets escaping hint", func(t *testing.T) {
		t.Parallel()
		code := "const src = `\nprintln(s\"diff=${got.diff(want)}\")\n`;"
		got := FormatCellError(CellErrorContext{
			Code:         code,
			ErrorCode:    codemodewire.ErrCodeRuntime,
			ErrorMessage: "ReferenceError: 'got' is not defined\n    at <anonymous> (cell:2:18)",
		})
		if !strings.Contains(got, "String.raw") {
			t.Fatalf("expected template-literal hint on ${...} ReferenceError, got:\n%s", got)
		}
	})

	t.Run("TypeError not a function on double-backtick line gets escaping hint", func(t *testing.T) {
		t.Parallel()
		code := "const doc = `\nstate machine (``initial_state``)\n`;"
		got := FormatCellError(CellErrorContext{
			Code:         code,
			ErrorCode:    codemodewire.ErrCodeRuntime,
			ErrorMessage: "TypeError: not a function\n    at <anonymous> (cell:2:17)",
		})
		if !strings.Contains(got, "String.raw") {
			t.Fatalf("expected template-literal hint on backtick TypeError, got:\n%s", got)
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
