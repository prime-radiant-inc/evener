package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/oklog/ulid/v2"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/llm"
)

// resolveCodeWorkerPool resolves the shared root-tree code worker pool for a
// session and reports whether this session owns pool-wide teardown.
//
// When cfg.CodeMode is enabled and cfg.CodeWorkerCommand is configured (and no
// pool was supplied or inherited), it wires a real SpawnFn wrapped in
// sandbox.NewCodeWorkerWrapper over execenv.PipeArgvExecutor with a scrubbed
// environment and build identity. When CodeWorkerCommand is empty in library or
// test usage without an injected pool SpawnFn, SpawnFn stays nil so run_code is
// omitted rather than launching the host embedding binary.
func resolveCodeWorkerPool(cfg SessionConfig, env execenv.ExecutionEnvironment) (pool *codemode.WorkerPool, owns bool) {
	if cfg.codeWorkerPoolInherited {
		return cfg.codeWorkerPool, false
	}
	if cfg.codeWorkerPool != nil {
		return cfg.codeWorkerPool, true
	}
	poolCfg := codemode.PoolConfig{Clock: cfg.clock}
	if cfg.CodeMode && len(cfg.CodeWorkerCommand) > 0 {
		if pipeExec, ok := env.(execenv.PipeArgvExecutor); ok {
			exePath := strings.TrimSpace(cfg.CodeWorkerCommand[0])
			if exePath != "" {
				var facts sandbox.HostFacts
				if cfg.testOnly.sandboxProber != nil {
					facts = cfg.testOnly.sandboxProber.Probe()
				} else {
					facts = sandbox.RealProber{}.Probe()
				}
				wrapper, err := sandbox.NewCodeWorkerWrapper(facts, exePath)
				if err == nil {
					argv := append([]string(nil), cfg.CodeWorkerCommand...)
					if len(argv) == 1 {
						argv = append(argv, "_code-worker")
					}
					scrubbedEnv := []string{"GOMEMLIMIT=128MiB", "TZ=UTC"}
					poolCfg.SpawnFn = codemode.NewWorkerCommandSpawnFn(pipeExec, wrapper, argv, scrubbedEnv)
					poolCfg.BuildID = codemodewire.BuildIdentity(buildinfo.VersionLong(), exePath)
				}
			}
		}
	}
	return codemode.NewWorkerPool(poolCfg), true
}

// canRunCode reports whether run_code is enabled AND backed by a configured
// worker spawn capability.
func (s *Session) canRunCode() bool {
	if s == nil || !s.cfg.CodeMode {
		return false
	}
	return s.codeWorkerPool != nil && s.codeWorkerPool.HasSpawnFn()
}

const runCodeDescription = `Run plain ES2020 async JavaScript in a sandboxed, persistent QuickJS workspace (no TypeScript, Node globals, filesystem, network, or ES module imports; top-level await/return; structured-cloneable const/let/var bindings and store/load values survive turns, worker eviction, and compaction, while functions and closures live only for the warm worker lifetime; helpers include phase, log, sleep, setTimeout, lines, grepLines, and workspace.keys()/reset()).`

func defRunCode() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        "run_code",
		Description: runCodeDescription,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"code": map[string]any{
					"type":        "string",
					"description": "Plain async JS body (no TS annotations or code fences); use explicit return or text() for output.",
				},
				"timeout_ms": map[string]any{
					"type":        "integer",
					"description": "Optional execution timeout in milliseconds (default 300000, max 1800000).",
				},
				"max_output_tokens": map[string]any{
					"type":        "integer",
					"description": "Optional output projection budget in tokens (default 4000, max 16000).",
				},
			},
			"required": []any{"code"},
		},
	}
}

func registerCodeModeTools(reg *tool.Registry, s *Session) error {
	if !s.canRunCode() {
		return nil
	}
	return reg.Register(tool.RegisteredTool{
		Definition: defRunCode(),
		Limit:      schema.ToolOutputLimit{MaxChars: codemode.MaxCellOutputTokens * 4, Strategy: schema.TruncHeadTail},
		ReadOnly:   false,
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return s.execRunCode(ctx, args)
		},
	})
}

func (s *Session) execRunCode(outerTurnCtx context.Context, args map[string]any) (any, error) {
	if !s.canRunCode() {
		return nil, errors.New("run_code is unavailable in this session")
	}
	code, _ := args["code"].(string)
	if strings.TrimSpace(code) == "" {
		return nil, errors.New("code must be a non-empty string")
	}
	timeoutMS := 0
	if v := optionalIntArg(args, "timeout_ms"); v != nil {
		timeoutMS = *v
	}
	maxOutputTokens := 0
	if v := optionalIntArg(args, "max_output_tokens"); v != nil {
		maxOutputTokens = *v
	}
	var toolLimit schema.ToolOutputLimit
	if rt := s.reg.Get("run_code"); rt != nil {
		toolLimit = rt.Limit
	}
	maxOutputChars := toolLimit.MaxChars

	outerCallID, _ := outerTurnCtx.Value(ctxToolCallID).(string)
	cellGen := s.codeCellSeq.Add(1)
	cellID := "cell_" + ulid.Make().String()

	ws := s.codeWorkspaceStore()
	lease, err := s.codeWorkerPool.AcquireWithInit(outerTurnCtx, s.id, func(initCtx context.Context) (codemode.InitOptions, error) {
		return codemode.BuildInitOptions(ws)
	})
	if err != nil {
		return nil, fmt.Errorf("acquire code worker: %w", err)
	}

	host := &sessionCodeBridgeHost{
		session:     s,
		outerCallID: outerCallID,
		cellID:      cellID,
	}

	cellRes := codemode.ExecuteCell(outerTurnCtx, codemode.CellRequest{
		CellID:          cellID,
		OuterCallID:     outerCallID,
		CellGen:         cellGen,
		Code:            code,
		TimeoutMS:       timeoutMS,
		MaxOutputTokens: maxOutputTokens,
		MaxOutputChars:  maxOutputChars,
		Lease:           lease,
		Host:            host,
		Workspace:       ws,
		Clock:           s.sclock(),
	})

	if cellRes.DiscardWorker {
		lease.Discard()
	} else {
		lease.Release()
	}

	output := cellRes.Output
	truncated := cellRes.RetainedArtifactRef != "" || cellRes.OutputCappedAtIngress || cellRes.RetentionFailed
	var truncatedBy tool.TruncationReason
	if truncated {
		truncatedBy = tool.TruncatedByChars
	}
	if toolLimit.MaxLines > 0 || (toolLimit.Strategy != "" && toolLimit.Strategy != schema.TruncHeadTail) {
		effectiveLimit := toolLimit
		tokenBudgetChars := codemode.DefaultOutputTokens * 4
		if maxOutputTokens > 0 {
			tokenBudgetChars = min(maxOutputTokens, codemode.MaxCellOutputTokens) * 4
		}
		if effectiveLimit.MaxChars <= 0 || tokenBudgetChars < effectiveLimit.MaxChars {
			effectiveLimit.MaxChars = tokenBudgetChars
		}
		if cut, reason := tool.ApplyOutputLimit(cellRes.FullOutput, effectiveLimit); reason != "" {
			truncated = true
			truncatedBy = reason
			note := ""
			if ref := cellRes.RetainedArtifactRef; ref != "" {
				note = fmt.Sprintf("[full output retained: %s]", ref)
			} else if ref, rErr := host.RetainArtifact([]byte(cellRes.FullOutput)); rErr != nil {
				note = fmt.Sprintf("[retention_failed: %v]", rErr)
			} else if ref != "" {
				note = fmt.Sprintf("[full output retained: %s]", ref)
			}
			var b strings.Builder
			b.WriteString(cut)
			if note != "" {
				if cut != "" && !strings.HasSuffix(cut, "\n") {
					b.WriteByte('\n')
				}
				b.WriteString(note)
			}
			if cellRes.WorkspaceManifest != "" {
				if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
					b.WriteByte('\n')
				}
				b.WriteString(cellRes.WorkspaceManifest)
			}
			output = b.String()
		}
	}

	ev := cellRes.Evidence.Clone()
	outerRes := tool.ExecResult{
		ToolName:         "run_code",
		CallID:           outerCallID,
		Output:           output,
		FullOutput:       cellRes.FullOutput,
		Truncated:        truncated,
		TruncatedBy:      truncatedBy,
		IsError:          !cellRes.OK,
		DurationMS:       cellRes.DurationMS,
		CodeCallEvidence: &ev,
	}
	return outerRes, nil
}

func (s *Session) emitCodeCallActivity(ev events.CodeCallActivityData) {
	if s == nil {
		return
	}
	s.emit(ev)
	if ev.Status == "started" && ev.Intent != "" {
		if intentLine := appwire.Excerpt(ev.Intent, appwire.MaxIntentRunes); intentLine != "" {
			s.noteParentJobIntent(intentLine)
		}
	}
}

type sessionCodeBridgeHost struct {
	session     *Session
	outerCallID string
	cellID      string
}

func (h *sessionCodeBridgeHost) OnPhase(phase string, _ int64) {
	h.session.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID: h.outerCallID,
		CellID:      h.cellID,
		Kind:        "phase",
		Name:        phase,
		Intent:      phase,
		Phase:       phase,
		Status:      "started",
	})
}

func (h *sessionCodeBridgeHost) OnLog(message, phase string) {
	h.session.emitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID: h.outerCallID,
		CellID:      h.cellID,
		Kind:        "log",
		Intent:      message,
		Phase:       phase,
		Status:      "completed",
	})
}

func (h *sessionCodeBridgeHost) RetainArtifact(data []byte) (string, error) {
	if h.session == nil || h.session.artifactStore == nil {
		return "", artifactstore.ErrExpired
	}
	return h.session.artifactStore.Put(data)
}
