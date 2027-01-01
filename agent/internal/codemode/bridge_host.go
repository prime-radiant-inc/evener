package codemode

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/retainedoutput"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/wirenames"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcripttool"
	"primeradiant.com/evener/llm"
)

const (
	defaultArtifactReadBytes = 256 << 10
	// MaxArtifactReadBytes caps one artifacts.read page at 512 KiB so even worst-case
	// 6x JSON escaping (\u003c on every byte) stays at 3 MiB, safely under the 4 MiB
	// bridge wire frame cap without a separate JSON page-fitting binary search.
	MaxArtifactReadBytes     = 512 << 10
	defaultArtifactLineCount = 500
	maxArtifactLineCount     = 5000
)

type bridgeHost struct {
	rt           *Runtime
	outerTurnCtx context.Context
	outerCallID  string
	cellID       string
	scheduler    *NestedCallScheduler
}

// NewBridgeHost constructs a BridgeHost bound to one run_code cell invocation.
func (r *Runtime) NewBridgeHost(outerTurnCtx context.Context, outerCallID, cellID string, sched *NestedCallScheduler) BridgeHost {
	if outerTurnCtx == nil {
		outerTurnCtx = context.Background()
	}
	if sched == nil {
		sched = &NestedCallScheduler{}
	}
	return &bridgeHost{
		rt:           r,
		outerTurnCtx: outerTurnCtx,
		outerCallID:  outerCallID,
		cellID:       cellID,
		scheduler:    sched,
	}
}

func (h *bridgeHost) outerCtx() context.Context {
	if h != nil && h.outerTurnCtx != nil {
		return h.outerTurnCtx
	}
	return context.Background()
}

// checkCellFence enforces post-tool hook stops (when checkHookStop is true),
// session-close / outer-turn cancellation, and per-call context cancellation.
func (h *bridgeHost) checkCellFence(ctx context.Context, checkHookStop bool) (hookStopped bool, cancelErr error) {
	if checkHookStop && h.rt.host.IsToolHookStopped() {
		return true, nil
	}
	if err := h.rt.host.AbortIfClosing(h.outerCtx()); err != nil {
		return false, err
	}
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	return false, nil
}

// EnqueueTool reserves a FIFO slot in the cell's NestedCallScheduler
// synchronously upon host_call arrival so concurrent Promise.all tool calls
// preserve arrival-ordered read-after-write barriers regardless of Go goroutine
// scheduling order.
func (h *bridgeHost) EnqueueTool(name string) any {
	if h == nil || h.rt == nil || h.rt.host == nil || h.scheduler == nil {
		return nil
	}
	canonical := h.rt.host.CanonicalToolName(name)
	registered, ok := h.rt.host.LookupTool(canonical)
	if !ok || IsForbiddenTool(canonical, h.rt.host.ResultToolName()) {
		return nil
	}
	return h.scheduler.Enqueue(registered.ReadOnly)
}

func (h *bridgeHost) ExecTool(ctx context.Context, req BridgeToolRequest) BridgeToolResult {
	ticket, _ := req.OrderTicket.(*NestedCallTicket)
	out := h.rt.ExecNestedTool(ctx, h.outerTurnCtx, h.outerCallID, h.cellID, req.PauseTimer, NestedToolRequest{
		CallID:        req.CallID,
		Tool:          req.Name,
		Args:          req.Args,
		Phase:         req.Phase,
		Scheduler:     h.scheduler,
		Ticket:        ticket,
		ExtendTimeout: req.ExtendTimeout,
		OnHookStop:    req.OnHookStop,
	})
	res := out.BridgeToolResult
	res.StructuredError = out.Result.StructuredValue
	res.BreakerHint = out.Result.BreakerHint
	if out.OK {
		if out.Result.StructuredValue != nil {
			res.Value = AttachArtifactRefToStructuredValue(out.Result.StructuredValue, out.ArtifactRef)
		} else {
			envelope := map[string]any{
				"text":      out.Result.Output,
				"truncated": out.Result.Truncated,
			}
			if out.ArtifactRef != "" {
				envelope["artifactRef"] = out.ArtifactRef
			}
			res.Value = envelope
		}
	}
	return res
}

// ArtifactOp executes artifacts.stat/read/lines/search/list/last routed through
// shared read_transcript admission (registry presence, PreToolUse/PostToolUse
// hooks under canonical tool name "read_transcript", and ref validation) so
// policies denying or rewriting read_transcript apply identically.
func (h *bridgeHost) ArtifactOp(ctx context.Context, req BridgeArtifactRequest) (any, error) {
	ticket, _ := req.OrderTicket.(*NestedCallTicket)
	r := h.rt
	if r == nil || r.host == nil {
		return nil, &ArtifactHostError{Code: CodeErrRejected, Message: "session unavailable"}
	}
	checkFences := func() error {
		hookStopped, cancelErr := h.checkCellFence(ctx, true)
		if hookStopped {
			return &ArtifactHostError{Code: CodeErrHookStopped, Message: "artifact read fenced after post-tool hook requested stop"}
		}
		if cancelErr != nil {
			return &ArtifactHostError{Code: CodeErrCanceled, Message: cancelErr.Error()}
		}
		return nil
	}
	if err := checkFences(); err != nil {
		return nil, err
	}
	if _, ok := r.host.LookupTool("read_transcript"); !ok {
		return nil, &ArtifactHostError{Code: CodeErrRejected, Message: "read_transcript is not authorized in this session"}
	}
	if ticket != nil {
		if err := ticket.Await(ctx); err != nil {
			return nil, &ArtifactHostError{Code: CodeErrCanceled, Message: err.Error()}
		}
	} else if h.scheduler != nil {
		releaseSched, err := h.scheduler.Admit(ctx, true)
		if err != nil {
			return nil, &ArtifactHostError{Code: CodeErrCanceled, Message: err.Error()}
		}
		defer releaseSched()
	}
	// Re-check fences after waiting in the FIFO scheduler.
	if err := checkFences(); err != nil {
		return nil, err
	}
	if err := r.host.AdmitToolExecution(h.outerCtx()); err != nil {
		return nil, &ArtifactHostError{Code: CodeErrCanceled, Message: err.Error()}
	}

	req.Ref = strings.TrimSpace(req.Ref)
	if req.Op != "list" && req.Op != "last" {
		req.Ref = NormalizeArtifactsRef(req.Ref)
	}

	innerCallID := strings.TrimSpace(req.CallID)
	if innerCallID == "" {
		innerCallID = "code-" + ulid.Make().String()
	}
	if req.Op == "search" && req.IgnoreCase && req.Pattern != "" {
		req.Pattern = "(?i)" + req.Pattern
		req.IgnoreCase = false
	}
	dispatchCtx := r.host.NestedDispatchContext(ctx, NestedCallContext{
		OuterTurnCtx: h.outerTurnCtx,
		OuterCallID:  h.outerCallID,
		InnerCallID:  innerCallID,
		CellID:       h.cellID,
	})
	var preResolved *ResultEntry
	var backingRef string
	var resolveErr error
	if req.Op == "last" || (req.Op != "list" && IsSelectorArtifactsRef(req.Ref)) {
		preResolved, backingRef, resolveErr = r.resolveSelectorForArtifactOp(req.Op, req.Ref)
	}

	hookArgs, initialHookRef := req.ReadTranscriptHookInput(preResolved, backingRef)
	rawArgs, _ := json.Marshal(hookArgs)
	call := llm.ToolCallData{ID: innerCallID, Name: "read_transcript", Type: "function", Arguments: rawArgs}
	if early, changed := r.host.RunPreToolHooks(dispatchCtx, &call, toolexec.PrepareResult{Call: call}); early != nil {
		return nil, &ArtifactHostError{Code: CodeErrRejected, Message: early.Output}
	} else if changed {
		if resolveErr != nil {
			return nil, &ArtifactHostError{Code: CodeErrValidation, Message: "invalid_request: PreToolUse updatedInput cannot rewrite an unresolved selector"}
		}
		var backingPtr *string
		if preResolved != nil {
			backingPtr = &backingRef
		}
		if err := req.ApplyHookUpdatedInput(backingPtr, initialHookRef, call.Arguments); err != nil {
			return nil, &ArtifactHostError{Code: CodeErrValidation, Message: err.Error()}
		}
	}
	if err := checkFences(); err != nil {
		return nil, err
	}
	if resolveErr != nil {
		return nil, resolveErr
	}
	if req.Op != "list" && preResolved == nil && !IsConcreteArtifactsRef(req.Ref) {
		return nil, &ArtifactHostError{Code: CodeErrValidation, Message: `invalid_request: artifact ref must be a valid artifact:<id>, job:<job_id>, call:<tool_call_id>, or "last"/"last:<tool>"`}
	}
	ref := req.Ref

	r.host.EmitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID: h.outerCallID,
		InnerCallID: innerCallID,
		CellID:      h.cellID,
		Kind:        "tool",
		Name:        "read_transcript",
		Intent:      "artifacts." + req.Op + " " + ref,
		Phase:       req.Phase,
		Status:      "started",
	})

	startTime := r.host.Clock().Now()
	val, opErr := r.execArtifactReadOp(ctx, ref, req, preResolved, backingRef)
	durMS := max(r.host.Clock().Now().Sub(startTime).Milliseconds(), 0)

	var encodedOut string
	if opErr == nil {
		if encoded, err := json.Marshal(val); err == nil {
			encodedOut = string(encoded)
		}
	}
	var hostErr *ArtifactHostError
	isValidationErr := errors.As(opErr, &hostErr) && hostErr.Code == CodeErrValidation
	if !isValidationErr && r.host.HasPostToolHooks() {
		execRes := tool.ExecResult{
			ToolName:   "read_transcript",
			CallID:     innerCallID,
			DurationMS: durMS,
			IsError:    opErr != nil,
		}
		if opErr != nil {
			execRes.Output = opErr.Error()
			execRes.FullOutput = opErr.Error()
			execRes.Err = opErr
		} else if encodedOut != "" {
			execRes.Output = encodedOut
			execRes.FullOutput = encodedOut
		}

		earlyPost, hookStopped, hookStopReason := r.host.RunPostToolHooksWithStatus(dispatchCtx, call, execRes)
		if hookStopped && req.OnHookStop != nil {
			req.OnHookStop(hookStopReason)
		}
		if earlyPost != nil && opErr == nil {
			opErr = &ArtifactHostError{Code: CodeErrRejected, Message: earlyPost.Output}
		}
	}

	endStatus := "completed"
	endErr := ""
	if opErr != nil {
		endStatus = "error"
		endErr = opErr.Error()
	}
	r.host.EmitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID: h.outerCallID,
		InnerCallID: innerCallID,
		CellID:      h.cellID,
		Kind:        "tool",
		Name:        "read_transcript",
		Intent:      "artifacts." + req.Op + " " + ref,
		Phase:       req.Phase,
		Status:      endStatus,
		DurationMS:  durMS,
		Error:       endErr,
	})
	r.host.NotifyNestedToolWatch("read_transcript", innerCallID, call.Arguments, encodedOut, endErr, nil)

	if opErr != nil {
		return nil, opErr
	}
	return val, nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (cr ctxReader) Read(p []byte) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	return cr.r.Read(p)
}

type ctxReaderAt struct {
	ctx context.Context
	r   io.ReaderAt
}

func (cr ctxReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	return cr.r.ReadAt(p, off)
}

type ctxSearchSource struct {
	ctx context.Context
	src retainedoutput.SearchSource
}

func (s ctxSearchSource) ReadWindow(offset int64, maxBytes int) (jobstore.OutputWindowSnapshot, error) {
	if err := s.ctx.Err(); err != nil {
		return jobstore.OutputWindowSnapshot{}, err
	}
	return s.src.ReadWindow(offset, maxBytes)
}

func artifactReadHostError(err error) *ArtifactHostError {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &ArtifactHostError{Code: CodeErrCanceled, Message: err.Error()}
	}
	return &ArtifactHostError{Code: CodeErrToolError, Message: err.Error()}
}

func readArtifactUTF8SafePage(ctx context.Context, reader io.ReaderAt, retainedStart, total, offset int64, maxBytes int) (retainedoutput.Page, error) {
	ra := ctxReaderAt{ctx: ctx, r: reader}
	page, err := retainedoutput.ReadPageWithMaxBytes(ra, retainedStart, total, offset, maxBytes)
	if err != nil {
		return retainedoutput.Page{}, artifactReadHostError(err)
	}
	// When paging across a valid UTF-8 stream (not at EOF), trim a split
	// trailing multibyte rune so consecutive UTF-8 pages concatenate cleanly;
	// mid-rune starts or binary bytes stay lossless base64 from retainedoutput.ReadPage.
	if page.Encoding == "base64" && page.Continuation != nil {
		if raw, decErr := base64.StdEncoding.DecodeString(page.Data); decErr == nil && len(raw) > 0 {
			trimmed := runetrim.TrimTrailingPartial(raw)
			switch {
			case len(trimmed) > 0 && len(trimmed) < len(raw) && utf8.Valid(trimmed):
				page, err = retainedoutput.ReadPageWithMaxBytes(ra, retainedStart, total, offset, len(trimmed))
				if err != nil {
					return retainedoutput.Page{}, artifactReadHostError(err)
				}
			case len(trimmed) == 0 && !utf8.FullRune(raw):
				// Tiny maxBytes smaller than one leading multibyte rune: expand up to UTFMax
				// so UTF-8 paging still advances by one complete character.
				if runePage, rErr := retainedoutput.ReadPageWithMaxBytes(ra, retainedStart, total, offset, utf8.UTFMax); rErr == nil {
					var runeRaw []byte
					if runePage.Encoding == "utf8" {
						runeRaw = []byte(runePage.Data)
					} else if d, dErr := base64.StdEncoding.DecodeString(runePage.Data); dErr == nil {
						runeRaw = d
					}
					if _, sz := utf8.DecodeRune(runeRaw); sz > 0 && utf8.Valid(runeRaw[:sz]) {
						if exact, eErr := retainedoutput.ReadPageWithMaxBytes(ra, retainedStart, total, offset, sz); eErr == nil {
							page = exact
						}
					}
				}
			}
		}
	}
	return page, nil
}

func formatArtifactReadResult(page retainedoutput.Page) map[string]any {
	res := map[string]any{
		"data":        page.Data,
		"encoding":    page.Encoding,
		"offsetBytes": page.OffsetBytes,
		"bytesRead":   int(page.BytesReturned),
		"totalBytes":  page.TotalBytes,
		"eof":         page.Continuation == nil,
	}
	if page.Continuation != nil {
		res["continuation"] = map[string]any{
			"offsetBytes": page.Continuation.OffsetBytes,
		}
	}
	return res
}

func formatArtifactSearchResult(env retainedoutput.SearchEnvelope, baseLine int) map[string]any {
	matches := make([]ArtifactSearchMatch, 0, len(env.Matches))
	for _, m := range env.Matches {
		matches = append(matches, ArtifactSearchMatch{
			Line:       baseLine + 1 + m.LineOffset,
			ByteOffset: m.LineStartByte,
			Text:       m.Line,
			Before:     m.Before,
			After:      m.After,
		})
	}
	truncated := !env.SearchComplete || len(env.SkippedOversized) > 0
	res := map[string]any{
		"matches":   matches,
		"truncated": truncated,
	}
	if env.Continuation != nil {
		res["continuation"] = map[string]any{
			"offsetBytes": env.Continuation.OffsetBytes,
		}
	}
	if len(env.SkippedOversized) > 0 {
		skipped := make([]map[string]any, 0, len(env.SkippedOversized))
		for _, sk := range env.SkippedOversized {
			skipped = append(skipped, map[string]any{
				"startByte": sk.StartByte,
				"endByte":   sk.EndByte,
			})
		}
		res["skippedOversized"] = skipped
		res["hint"] = "oversized line(s) were skipped; use artifacts.read(ref, { offsetBytes, maxBytes }) to inspect those byte ranges"
	}
	return res
}

func openResolvedArtifactsSource(deps *transcripttool.Sources, preResolved *ResultEntry, effectiveRef string) (artifactsSource, int64, error) {
	if effectiveRef == "" && preResolved != nil {
		return closeWrapReaderAt{strings.NewReader(preResolved.Output)}, int64(len(preResolved.Output)), nil
	}
	return openArtifactsReader(deps, effectiveRef)
}

func readResolvedArtifactPage(
	ctx context.Context,
	deps *transcripttool.Sources,
	preResolved *ResultEntry,
	effectiveRef string,
	req BridgeArtifactRequest,
	maxBytes int,
) (retainedoutput.Page, int64, error) {
	if IsCanonicalJobRef(effectiveRef) {
		jobID, target, meta, err := OpenJobRetainedTarget(deps, effectiveRef)
		if err != nil {
			return retainedoutput.Page{}, 0, err
		}
		offset, err := resolveJobLifetimeOffset(jobID, meta, req)
		if err != nil {
			return retainedoutput.Page{}, 0, err
		}
		snapshot, err := (ctxSearchSource{ctx: ctx, src: target}).ReadWindow(offset, max(maxBytes, utf8.UTFMax))
		if err != nil {
			return retainedoutput.Page{}, 0, artifactReadHostError(err)
		}
		page, err := readArtifactUTF8SafePage(ctx, bytes.NewReader(snapshot.Content), snapshot.Start, snapshot.TotalBytes, offset, maxBytes)
		if err != nil {
			return retainedoutput.Page{}, 0, err
		}
		return page, snapshot.TotalBytes, nil
	}
	reader, total, err := openResolvedArtifactsSource(deps, preResolved, effectiveRef)
	if err != nil {
		return retainedoutput.Page{}, 0, err
	}
	defer func() { _ = reader.Close() }()
	offset := req.OffsetBytes
	if offset < 0 || offset > total {
		return retainedoutput.Page{}, 0, &ArtifactHostError{
			Code:    CodeErrValidation,
			Message: fmt.Sprintf("invalid_request: offsetBytes %d out of range [0,%d]", offset, total),
		}
	}
	page, err := readArtifactUTF8SafePage(ctx, reader, 0, total, offset, maxBytes)
	if err != nil {
		return retainedoutput.Page{}, 0, err
	}
	return page, total, nil
}

func searchResolvedArtifact(
	ctx context.Context,
	deps *transcripttool.Sources,
	preResolved *ResultEntry,
	effectiveRef string,
	req BridgeArtifactRequest,
) (map[string]any, error) {
	if req.Pattern == "" {
		return nil, &ArtifactHostError{Code: CodeErrValidation, Message: "invalid_request: pattern is required"}
	}
	pat := req.Pattern
	if req.IgnoreCase {
		pat = "(?i)" + pat
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return nil, &ArtifactHostError{Code: CodeErrValidation, Message: fmt.Sprintf("invalid_request: invalid RE2 pattern: %v", err)}
	}
	limit := req.Limit
	if limit <= 0 {
		limit = retainedoutput.MaxMatches
	}
	if limit > retainedoutput.MaxMatches {
		limit = retainedoutput.MaxMatches
	}
	ctxLines := min(max(req.ContextLines, 0), 10)

	var (
		src         retainedoutput.SearchSource
		startOff    int64
		skipPartial bool
		deferEOF    bool
		baseLine    int
	)
	if IsCanonicalJobRef(effectiveRef) {
		jobID, target, meta, err := OpenJobRetainedTarget(deps, effectiveRef)
		if err != nil {
			return nil, err
		}
		startOff, err = resolveJobLifetimeOffset(jobID, meta, req)
		if err != nil {
			return nil, err
		}
		if startOff > meta.RetainedStart {
			rAt := &jobRetainedReaderAt{source: target, base: meta.RetainedStart, total: meta.TotalBytes}
			baseLine, err = CountNewlinesBefore(ctx, ctxReader{ctx: ctx, r: io.NewSectionReader(rAt, 0, startOff-meta.RetainedStart)})
			if err != nil {
				return nil, artifactReadHostError(err)
			}
		}
		src = target
		skipPartial = meta.RetainedStartPartial && startOff == meta.RetainedStart
		deferEOF = target.Record != nil && !target.Record.Status.IsTerminal()
	} else {
		reader, total, err := openResolvedArtifactsSource(deps, preResolved, effectiveRef)
		if err != nil {
			return nil, err
		}
		defer func() { _ = reader.Close() }()
		if req.OffsetBytes < 0 || req.OffsetBytes > total {
			return nil, &ArtifactHostError{
				Code:    CodeErrValidation,
				Message: fmt.Sprintf("invalid_request: offsetBytes %d out of range [0,%d]", req.OffsetBytes, total),
			}
		}
		startOff = req.OffsetBytes
		if startOff > 0 {
			baseLine, err = CountNewlinesBefore(ctx, ctxReader{ctx: ctx, r: io.NewSectionReader(reader, 0, startOff)})
			if err != nil {
				return nil, artifactReadHostError(err)
			}
		}
		src = transcripttool.ArtifactSearchSource{Reader: reader, Total: total}
	}

	env, err := retainedoutput.Search(
		ctxSearchSource{ctx: ctx, src: src},
		retainedoutput.SearchOptions{
			Ctx:               ctx,
			Regexp:            re,
			StartOffset:       startOff,
			MaxMatches:        limit,
			ContextLines:      ctxLines,
			SkipPartialPrefix: skipPartial,
			DeferEOFFragment:  deferEOF,
		},
	)
	if err != nil {
		return nil, artifactReadHostError(err)
	}
	if env.SkippedPartialPrefix {
		baseLine++
	}
	return formatArtifactSearchResult(env, baseLine), nil
}

func (r *Runtime) execArtifactReadOp(ctx context.Context, ref string, req BridgeArtifactRequest, preResolved *ResultEntry, backingRef string) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, &ArtifactHostError{Code: CodeErrCanceled, Message: err.Error()}
	}
	deps := r.host.TranscriptSources()
	effectiveRef := ""
	switch {
	case preResolved != nil && backingRef != "":
		effectiveRef = NormalizeArtifactsRef(backingRef)
	case preResolved == nil:
		effectiveRef = NormalizeArtifactsRef(ref)
	}

	switch req.Op {
	case "list":
		entries, visible := r.ListOuterToolResults(req.Limit)
		out := make([]map[string]any, 0, len(entries))
		for _, e := range entries {
			out = append(out, e.ListValue())
		}
		return map[string]any{"entries": out, "truncated": visible > len(out)}, nil
	case "last":
		if preResolved == nil {
			return nil, &ArtifactHostError{Code: CodeErrToolError, Message: fmt.Sprintf("invalid_request: no captured non-error outer tool result matches %q", lastRefLabel(ref))}
		}
		out := preResolved.LastValue()
		if effectiveRef != "" || req.OffsetSet || req.OffsetBytes > 0 {
			page, totalBytes, err := readResolvedArtifactPage(ctx, deps, preResolved, effectiveRef, req, ResultEntryInlineCap)
			if err != nil {
				return nil, err
			}
			if effectiveRef != "" {
				out["handle"] = effectiveRef
			}
			out["bytes"] = int(totalBytes)
			out["data"], out["encoding"], out["truncated"] = page.Data, page.Encoding, page.Continuation != nil
		}
		return out, nil

	case "read":
		maxBytes := req.MaxBytes
		if maxBytes <= 0 {
			maxBytes = defaultArtifactReadBytes
		}
		if maxBytes > MaxArtifactReadBytes {
			maxBytes = MaxArtifactReadBytes
		}
		page, _, err := readResolvedArtifactPage(ctx, deps, preResolved, effectiveRef, req, maxBytes)
		if err != nil {
			return nil, err
		}
		return formatArtifactReadResult(page), nil

	case "search":
		return searchResolvedArtifact(ctx, deps, preResolved, effectiveRef, req)
	}

	reader, total, err := openResolvedArtifactsSource(deps, preResolved, effectiveRef)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()

	switch req.Op {
	case "stat":
		linesCount, err := CountReaderLines(ctx, ctxReader{ctx: ctx, r: io.NewSectionReader(ctxReaderAt{ctx: ctx, r: reader}, 0, total)})
		if err != nil {
			return nil, artifactReadHostError(err)
		}
		return map[string]any{
			"ref":   ref,
			"bytes": total,
			"lines": linesCount,
		}, nil

	case "lines":
		startLine := req.StartLine
		if startLine <= 0 {
			startLine = 1
		}
		count := req.Count
		if count <= 0 {
			count = defaultArtifactLineCount
		}
		if count > maxArtifactLineCount {
			count = maxArtifactLineCount
		}
		selected, totalLines, clippedLines, eof, err := ReadArtifactLineWindow(ctx, ctxReader{ctx: ctx, r: io.NewSectionReader(ctxReaderAt{ctx: ctx, r: reader}, 0, total)}, startLine, count)
		if err != nil {
			return nil, artifactReadHostError(err)
		}
		res := map[string]any{
			"lines":      selected,
			"startLine":  startLine,
			"totalLines": totalLines,
			"eof":        eof,
		}
		if len(clippedLines) > 0 {
			res["truncated"] = true
			res["clippedLines"] = clippedLines
			res["hint"] = "one or more returned lines were clipped to fit line/frame limits; use artifacts.read(ref, { offsetBytes, maxBytes }) to read their complete content"
		}
		return res, nil

	default:
		return nil, &ArtifactHostError{Code: CodeErrValidation, Message: fmt.Sprintf("invalid_request: unsupported artifact op %q", req.Op)}
	}
}

// ArtifactSearchMatch represents one match returned by artifacts.search.
type ArtifactSearchMatch struct {
	Line       int      `json:"line"`
	ByteOffset int64    `json:"byteOffset"` //nolint:tagliatelle // JS artifacts.search() match contract is camelCase
	Text       string   `json:"text"`
	Before     []string `json:"before,omitempty"`
	After      []string `json:"after,omitempty"`
}

func (h *bridgeHost) LLMQuery(ctx context.Context, req BridgeLLMRequest) BridgeLLMResult {
	r := h.rt
	intent := req.Intent
	if intent == "" {
		intent = "llm.query"
	}
	r.host.EmitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID: h.outerCallID,
		InnerCallID: req.QueryID,
		CellID:      h.cellID,
		Kind:        "llm",
		Name:        "llm.query",
		Intent:      intent,
		Phase:       req.Phase,
		Status:      "started",
	})

	maxRepairs := 1
	if req.Repair != nil && !*req.Repair {
		maxRepairs = 0
	}

	res := r.host.CompleteSingleShot(ctx, singlecall.Request{
		Prompt:           req.Prompt,
		System:           req.System,
		Model:            req.Model,
		ReasoningEffort:  req.ReasoningEffort,
		DefaultLowEffort: strings.TrimSpace(req.ReasoningEffort) == "",
		Schema:           req.Schema,
		MaxTokens:        req.MaxTokens,
		MaxSchemaRepairs: maxRepairs,
		QueryID:          req.QueryID,
		CellID:           h.cellID,
		ParentCallID:     h.outerCallID,
	})
	out := BridgeLLMResult{
		Text:           res.Text,
		Data:           res.Data,
		HasSchema:      req.Schema != nil,
		RequestedRoute: res.RequestedRoute,
		ActualRoute:    res.ActualRoute,
		AttemptGroupID: res.AttemptGroupID,
		Usage:          res.Usage,
		DurationMS:     res.DurationMS,
		Err:            res.Err,
	}

	endStatus := "completed"
	endErr := ""
	if out.Err != nil {
		endStatus = "error"
		endErr = out.Err.Error()
	}
	r.host.EmitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID: h.outerCallID,
		InnerCallID: req.QueryID,
		CellID:      h.cellID,
		Kind:        "llm",
		Name:        out.ActualRoute,
		Intent:      intent,
		Phase:       req.Phase,
		Status:      endStatus,
		DurationMS:  out.DurationMS,
		Error:       endErr,
	})

	return out
}

func (h *bridgeHost) agentsHost() (AgentHost, error) {
	if h.rt == nil || h.rt.agents == nil {
		return nil, ErrAgentsUnavailable
	}
	return h.rt.agents, nil
}

func (h *bridgeHost) AgentRun(ctx context.Context, req BridgeAgentRunRequest) (BridgeAgentResult, error) {
	host, err := h.agentsHost()
	if err != nil {
		return BridgeAgentResult{}, err
	}
	return host.Run(ctx, h.outerTurnCtx, h.outerCallID, h.cellID, req)
}

func (h *bridgeHost) AgentSpawn(ctx context.Context, req BridgeAgentRunRequest) (BridgeAgentSpawnResult, error) {
	host, err := h.agentsHost()
	if err != nil {
		return BridgeAgentSpawnResult{}, err
	}
	return host.Spawn(ctx, h.outerTurnCtx, h.outerCallID, h.cellID, req)
}

func (h *bridgeHost) AgentSend(ctx context.Context, req BridgeAgentSendRequest) (BridgeAgentResult, error) {
	host, err := h.agentsHost()
	if err != nil {
		return BridgeAgentResult{}, err
	}
	return host.Send(ctx, h.outerTurnCtx, h.outerCallID, h.cellID, req)
}

func (h *bridgeHost) AgentWait(ctx context.Context, id string) (BridgeAgentResult, error) {
	host, err := h.agentsHost()
	if err != nil {
		return BridgeAgentResult{}, err
	}
	return host.Wait(ctx, id)
}

func (h *bridgeHost) AgentStop(ctx context.Context, id string) (any, error) {
	host, err := h.agentsHost()
	if err != nil {
		return nil, err
	}
	return host.Stop(ctx, id)
}

func (h *bridgeHost) OnPhase(phase string, _ int64) {
	h.rt.host.EmitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID: h.outerCallID,
		CellID:      h.cellID,
		Kind:        "phase",
		Name:        phase,
		Intent:      phase,
		Phase:       phase,
		Status:      "started",
	})
}

func (h *bridgeHost) OnLog(message, phase string) {
	h.rt.host.EmitCodeCallActivity(events.CodeCallActivityData{
		OuterCallID: h.outerCallID,
		CellID:      h.cellID,
		Kind:        "log",
		Intent:      message,
		Phase:       phase,
		Status:      "completed",
	})
}

func (h *bridgeHost) RetainArtifact(data []byte) (string, error) {
	if h.rt == nil || h.rt.host == nil {
		return "", errors.New("artifact store unavailable")
	}
	return h.rt.host.PutArtifactBytes(data)
}

// PrepareOuterToolResult builds and retains the bounded-ring entry for one
// settled outer tool call when run_code is available. Callers must check
// session closing state atomically before calling RecordOuterToolResult.
func (r *Runtime) PrepareOuterToolResult(call llm.ToolCallData, originalArgs json.RawMessage, res tool.ExecResult, artifactRef string) (ResultEntry, bool) {
	if r == nil || r.host == nil || call.ID == "" {
		return ResultEntry{}, false
	}
	if _, ok := r.host.LookupTool("run_code"); !ok {
		return ResultEntry{}, false
	}
	entry, retainOutput, record := BuildResultEntry(
		call,
		toolcatalog.CanonicalName(call.Name, r.host.ToolNameMap()),
		originalArgs,
		res,
		artifactRef,
	)
	if !record {
		return ResultEntry{}, false
	}
	if retainOutput != "" {
		ref, err := r.host.PutArtifact(retainOutput)
		if err != nil || ref == "" {
			return ResultEntry{}, false
		}
		entry.SetArtifactRef(ref)
	}
	return entry, true
}

// LastOuterToolResult resolves the newest non-error, non-excluded outer result.
func (r *Runtime) LastOuterToolResult(toolFilter string) (ResultEntry, bool) {
	if r == nil || r.host == nil {
		return ResultEntry{}, false
	}
	toolFilter = wirenames.Canonical(toolcatalog.CanonicalName(toolFilter, r.host.ToolNameMap()))
	resultTool := r.host.ResultToolName()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.outerToolResultHistory.Last(toolFilter, resultTool)
}

// ListOuterToolResults returns visible ring entries newest-first plus total
// visible count.
func (r *Runtime) ListOuterToolResults(limit int) ([]ResultEntry, int) {
	if r == nil {
		return nil, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.outerToolResultHistory.List(limit)
}

func lastRefLabel(filter string) string {
	if filter == "" {
		return "last"
	}
	return "last:" + filter
}

func (r *Runtime) resolveSelectorForArtifactOp(op, ref string) (*ResultEntry, string, error) {
	switch {
	case op == "last":
		entry, ok := r.LastOuterToolResult(ref)
		if !ok {
			return nil, "", &ArtifactHostError{
				Code:    CodeErrToolError,
				Message: fmt.Sprintf("invalid_request: no captured non-error outer tool result matches %q", lastRefLabel(ref)),
			}
		}
		return &entry, NormalizeArtifactsRef(entry.Ref), nil
	case op != "list" && IsSelectorArtifactsRef(ref):
		entry, err := r.resolveOuterToolResultRef(ref)
		if err != nil {
			return nil, "", err
		}
		return &entry, NormalizeArtifactsRef(entry.Ref), nil
	}
	return nil, "", nil
}

func (r *Runtime) resolveOuterToolResultRef(ref string) (ResultEntry, error) {
	if id, ok := strings.CutPrefix(ref, "call:"); ok {
		id = strings.TrimSpace(id)
		r.mu.Lock()
		entry, found := r.outerToolResultHistory.ByCall(id)
		r.mu.Unlock()
		if !found {
			return ResultEntry{}, &ArtifactHostError{Code: CodeErrToolError, Message: "invalid_request: call:" + id + " is not in this session's tool-result window (it predates resume, was evicted, or never ran)"}
		}
		if entry.Excluded {
			return ResultEntry{}, &ArtifactHostError{Code: CodeErrPolicyDenied, Message: "policy_denied: that tool result carries private evidence and is not available to artifacts.*"}
		}
		return entry, nil
	}
	filter := ""
	if ref != "last" {
		if rest, isLast := strings.CutPrefix(ref, "last:"); isLast {
			filter = strings.TrimSpace(rest)
		} else {
			return ResultEntry{}, &ArtifactHostError{Code: CodeErrValidation, Message: `invalid_request: artifact ref must be artifact:<id>, job:<job_id>, call:<tool_call_id>, or "last"/"last:<tool>"`}
		}
	}
	entry, ok := r.LastOuterToolResult(filter)
	if !ok {
		return ResultEntry{}, &ArtifactHostError{Code: CodeErrToolError, Message: fmt.Sprintf("invalid_request: no captured non-error outer tool result matches %q", lastRefLabel(filter))}
	}
	return entry, nil
}

type artifactsSource interface {
	io.ReaderAt
	io.Closer
}

type closeWrapReaderAt struct{ io.ReaderAt }

func (closeWrapReaderAt) Close() error { return nil }

// openArtifactsReader opens a concrete artifact:<id> or job:<job_id> ref to a
// bounded reader plus total size.
func openArtifactsReader(deps *transcripttool.Sources, ref string) (artifactsSource, int64, error) {
	if transcripttool.ValidArtifactRef(ref) {
		reader, total, err := transcripttool.OpenArtifact(deps, ref)
		if err != nil {
			return nil, 0, &ArtifactHostError{Code: CodeErrToolError, Message: err.Error()}
		}
		return reader, total, nil
	}
	if norm := NormalizeArtifactsRef(ref); IsCanonicalJobRef(norm) {
		rAt, window, err := openJobRetainedReader(deps, norm)
		if err != nil {
			return nil, 0, err
		}
		return closeWrapReaderAt{rAt}, window, nil
	}
	return nil, 0, &ArtifactHostError{Code: CodeErrValidation, Message: `invalid_request: artifact ref must be a concrete artifact:<id> or job:<job_id>`}
}

// jobRetainedReaderAt adapts a job's retained output window to io.ReaderAt
// anchored at retainedStart.
type jobRetainedReaderAt struct {
	source jobview.RetainedTarget
	base   int64
	total  int64
}

// NewJobRetainedReaderAt adapts a job's retained output window to io.ReaderAt
// anchored at base with EOF at total.
func NewJobRetainedReaderAt(source jobview.RetainedTarget, base, total int64) io.ReaderAt {
	return &jobRetainedReaderAt{source: source, base: base, total: total}
}

func (r *jobRetainedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("jobRetainedReaderAt.ReadAt: negative offset")
	}
	if len(p) == 0 {
		return 0, nil
	}
	rem := r.total - r.base - off
	if rem <= 0 {
		return 0, io.EOF
	}
	want := int(min(int64(len(p)), rem))
	snap, err := r.source.ReadWindow(r.base+off, want)
	if err != nil {
		return 0, err
	}
	n := copy(p[:want], snap.Content)
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// OpenJobRetainedTarget flushes jobID and opens its retained output target and
// metadata snapshot.
func OpenJobRetainedTarget(deps *transcripttool.Sources, ref string) (string, jobview.RetainedTarget, jobstore.OutputSnapshot, error) {
	if deps == nil {
		return "", jobview.RetainedTarget{}, jobstore.OutputSnapshot{}, &ArtifactHostError{Code: CodeErrToolError, Message: "job transcript unavailable: session state is not readable"}
	}
	jobID, err := transcripttool.ParseJobID(NormalizeArtifactsRef(ref))
	if err != nil {
		return "", jobview.RetainedTarget{}, jobstore.OutputSnapshot{}, &ArtifactHostError{Code: CodeErrValidation, Message: err.Error()}
	}
	if err := deps.FlushJob(jobID); err != nil {
		return "", jobview.RetainedTarget{}, jobstore.OutputSnapshot{}, &ArtifactHostError{Code: CodeErrToolError, Message: err.Error()}
	}
	target, err := jobview.LocateRetainedTarget(deps.StateDir, jobID)
	if err != nil {
		return "", jobview.RetainedTarget{}, jobstore.OutputSnapshot{}, &ArtifactHostError{Code: CodeErrToolError, Message: err.Error()}
	}
	meta, err := target.ReadMetadata()
	if err != nil {
		return "", jobview.RetainedTarget{}, jobstore.OutputSnapshot{}, &ArtifactHostError{Code: CodeErrToolError, Message: err.Error()}
	}
	return jobID, target, meta, nil
}

func resolveJobLifetimeOffset(jobID string, meta jobstore.OutputSnapshot, req BridgeArtifactRequest) (int64, error) {
	if !req.OffsetSet && req.OffsetBytes == 0 {
		return meta.RetainedStart, nil
	}
	offset := req.OffsetBytes
	if offset < 0 {
		return 0, &ArtifactHostError{
			Code:    CodeErrValidation,
			Message: fmt.Sprintf("invalid_request: offsetBytes %d is out of range; valid byte interval is [%d,%d]", offset, meta.RetainedStart, meta.TotalBytes),
		}
	}
	if offset < meta.RetainedStart {
		return 0, &ArtifactHostError{
			Code:    CodeErrToolError,
			Message: fmt.Sprintf("output_unavailable: job %q offset %d is no longer retained; first available offset is %d", jobID, offset, meta.RetainedStart),
		}
	}
	if offset > meta.TotalBytes {
		return 0, &ArtifactHostError{
			Code:    CodeErrValidation,
			Message: fmt.Sprintf("invalid_request: offsetBytes %d is beyond EOF %d; valid byte interval is [%d,%d]", offset, meta.TotalBytes, meta.RetainedStart, meta.TotalBytes),
		}
	}
	return offset, nil
}

func openJobRetainedReader(deps *transcripttool.Sources, ref string) (io.ReaderAt, int64, error) {
	_, target, meta, err := OpenJobRetainedTarget(deps, ref)
	if err != nil {
		return nil, 0, err
	}
	return &jobRetainedReaderAt{source: target, base: meta.RetainedStart, total: meta.TotalBytes}, meta.TotalBytes - meta.RetainedStart, nil
}

type preparedFSWrite struct {
	bytes                 []byte
	appendMode, exclusive bool
	perm                  fs.FileMode
	explicitPerm          bool
}

func prepareFSWrite(req codemodewire.FSCallPayload) (preparedFSWrite, error) {
	if req.Data != "" && req.DataB64 != "" {
		return preparedFSWrite{}, FSCodeErr("EINVAL", "specify either data or data_base64, not both")
	}
	var data []byte
	if req.DataB64 != "" {
		var err error
		if data, err = base64.StdEncoding.DecodeString(req.DataB64); err != nil {
			return preparedFSWrite{}, FSCodeErr("EINVAL", "data_base64 is not valid base64")
		}
	} else if req.Encoding == "" || strings.EqualFold(req.Encoding, "utf8") || strings.EqualFold(req.Encoding, "utf-8") {
		data = []byte(req.Data)
	} else {
		return preparedFSWrite{}, FSCodeErr("EINVAL", "unsupported encoding '"+req.Encoding+"'")
	}
	flag := req.Flag
	if flag == "" {
		if flag = "w"; req.Op == "appendFile" {
			flag = "a"
		}
	}
	switch flag {
	case "w", "w+", "wx", "wx+", "a", "a+", "ax", "ax+":
	default:
		return preparedFSWrite{}, FSCodeErr("EINVAL", "unsupported fs flag '"+req.Flag+"'")
	}
	perm, explicitPerm, err := parseFSMode(req.Mode, 0o666)
	if err != nil {
		return preparedFSWrite{}, err
	}
	return preparedFSWrite{bytes: data, appendMode: flag[0] == 'a', exclusive: len(flag) >= 2 && flag[1] == 'x', perm: perm, explicitPerm: explicitPerm}, nil
}

func parseFSMode(mode *uint32, defaultPerm fs.FileMode) (fs.FileMode, bool, error) {
	if mode == nil {
		return defaultPerm, false, nil
	}
	if *mode > 0o7777 {
		return 0, false, FSCodeErr("EINVAL", "mode out of range")
	}
	return fs.FileMode(*mode), true, nil
}

func buildFSHookCall(callID, class, pathKey, path, newPath string, content *string) llm.ToolCallData {
	hookArgs := map[string]any{pathKey: path}
	if content != nil {
		hookArgs["content"] = *content
	}
	if newPath != "" {
		hookArgs["new_path"] = newPath
	}
	rawArgs, _ := json.Marshal(hookArgs)
	return llm.ToolCallData{ID: callID, Name: class, Type: "function", Arguments: rawArgs}
}

func (r *Runtime) runFSPreHook(ctx context.Context, callID, class, op, pathKey, path string, content *string) (string, bool, llm.ToolCallData, error) {
	hookCall := buildFSHookCall(callID, class, pathKey, path, "", content)
	early, updatedInput := r.host.RunPreToolHooksWithUpdated(ctx, &hookCall, toolexec.PrepareResult{Call: hookCall})
	if early != nil {
		return "", false, hookCall, FSCodeErr("EACCES", early.Output)
	}
	if len(updatedInput) == 0 {
		return path, false, hookCall, nil
	}
	var updated map[string]any
	if err := json.Unmarshal(hookCall.Arguments, &updated); err != nil {
		return "", false, hookCall, FSCodeErr("EINVAL", "PreToolUse updatedInput is not a JSON object")
	}
	for k, v := range updated {
		if k == pathKey || (k == "content" && content != nil) {
			continue
		}
		if v != nil {
			return "", false, hookCall, FSCodeErr("EACCES", "PreToolUse hook imposed range/options on "+class+" that raw fs."+op+" cannot honor; use tools."+class+" instead")
		}
	}
	if raw, ok := updated[pathKey]; ok {
		if path, ok = raw.(string); !ok || strings.TrimSpace(path) == "" {
			return "", false, hookCall, FSCodeErr("EINVAL", "PreToolUse updatedInput."+pathKey+" must be a non-empty string")
		}
	}
	contentUpdated := false
	if _, hasContentUpdate := updatedInput["content"]; hasContentUpdate && content != nil {
		raw := updated["content"]
		str, ok := raw.(string)
		if !ok {
			return "", false, hookCall, FSCodeErr("EINVAL", "PreToolUse updatedInput.content must be a string")
		}
		*content = str
		contentUpdated = true
	}
	return path, contentUpdated, hookCall, nil
}

// FSOp executes one confined Node fs operation from a run_code cell with
// tool-class admission, PreToolUse/PostToolUse hooks, and read-rail parity.
func (h *bridgeHost) FSOp(ctx context.Context, req BridgeFSRequest) (any, error) {
	ticket, _ := req.OrderTicket.(*NestedCallTicket)
	payload := req.Payload
	r := h.rt
	if r == nil || r.host == nil {
		return nil, FSCodeErr("EACCES", "session unavailable for fs."+payload.Op)
	}
	class, known := codemodewire.FSClass(payload.Op)
	if !known {
		return nil, FSCodeErr("EINVAL", "unknown fs operation "+payload.Op)
	}
	// An empty or whitespace-only path names no entry at all: exists answers
	// false and every other op reports it missing, before hooks or any
	// filesystem touch.
	path := payload.Path
	if (payload.Op != "cwd" && strings.TrimSpace(path) == "") || (payload.Op == "rename" && strings.TrimSpace(payload.NewPath) == "") {
		if payload.Op == "exists" {
			return json.RawMessage(`{"exists":false}`), nil
		}
		_, err := FSResult(payload.Op, "", nil, os.ErrNotExist)
		return nil, err
	}

	checkFence := func() error {
		hookStopped, cancelErr := h.checkCellFence(ctx, class != "")
		if hookStopped {
			return FSCodeErr("EACCES", "fs."+payload.Op+" fenced after post-tool hook requested stop")
		}
		if cancelErr != nil {
			return FSCodeErr("ECANCELED", cancelErr.Error())
		}
		return nil
	}
	if err := checkFence(); err != nil {
		return nil, err
	}
	if class != "" {
		if _, ok := r.host.LookupTool(class); !ok {
			return nil, FSCodeErr("EACCES", class+" is not authorized in this session, so fs."+payload.Op+" is unavailable")
		}
	}

	var writePrep preparedFSWrite
	isWriteContent := payload.Op == "writeFile" || payload.Op == "appendFile"
	if isWriteContent {
		var err error
		if writePrep, err = prepareFSWrite(payload); err != nil {
			return nil, err
		}
	} else if payload.Op == "mkdir" {
		var err error
		if writePrep.perm, writePrep.explicitPerm, err = parseFSMode(payload.Mode, 0o777); err != nil {
			return nil, err
		}
	}

	if ticket != nil {
		if err := ticket.Await(ctx); err != nil {
			return nil, FSCodeErr("ECANCELED", err.Error())
		}
	} else if class != "" && h.scheduler != nil {
		isReadOnly := class != "write_file"
		releaseSched, err := h.scheduler.Admit(ctx, isReadOnly)
		if err != nil {
			return nil, FSCodeErr("ECANCELED", err.Error())
		}
		defer releaseSched()
	}
	if err := checkFence(); err != nil {
		return nil, err
	}
	if class != "" {
		if err := r.host.AdmitToolExecution(h.outerCtx()); err != nil {
			return nil, FSCodeErr("ECANCELED", err.Error())
		}
	}

	innerCallID := strings.TrimSpace(req.CallID)
	if innerCallID == "" {
		innerCallID = "code-" + ulid.Make().String()
	}
	dispatchCtx := r.host.NestedDispatchContext(ctx, NestedCallContext{
		OuterTurnCtx: h.outerTurnCtx,
		OuterCallID:  h.outerCallID,
		InnerCallID:  innerCallID,
		CellID:       h.cellID,
	})

	hasPostHooks := class != "" && r.host.HasPostToolHooks()
	var call llm.ToolCallData
	if class != "" {
		var preErr error
		call, path, payload.NewPath, preErr = h.runFSOpPreToolHooks(dispatchCtx, innerCallID, class, payload, isWriteContent, &writePrep, hasPostHooks)
		if preErr != nil {
			return nil, preErr
		}
		if err := checkFence(); err != nil {
			return nil, err
		}
	}

	var activity events.CodeCallActivityData
	if class != "" {
		intent := "fs." + payload.Op
		if path != "" {
			intent += " " + path
		}
		activity = events.CodeCallActivityData{
			OuterCallID: h.outerCallID,
			InnerCallID: innerCallID,
			CellID:      h.cellID,
			Kind:        "tool",
			Name:        class,
			Intent:      intent,
			Status:      "started",
		}
		r.host.EmitCodeCallActivity(activity)
	}

	startTime := r.host.Clock().Now()
	rawVal, opErr := r.execFSOp(ctx, payload, path, writePrep)
	durMS := max(r.host.Clock().Now().Sub(startTime).Milliseconds(), 0)

	fsErr, hasFSErr := errors.AsType[*FSHostError](opErr)
	isValidationErr := hasFSErr && fsErr.Code == "EINVAL"
	if hasPostHooks && !isValidationErr {
		execRes := tool.ExecResult{ToolName: class, CallID: innerCallID, DurationMS: durMS, IsError: opErr != nil, Err: opErr}
		if opErr != nil {
			execRes.Output, execRes.FullOutput = opErr.Error(), opErr.Error()
		} else {
			outStr := string(rawVal)
			execRes.Output, execRes.FullOutput = outStr, outStr
		}
		earlyPost, hookStopped, hookStopReason := r.host.RunPostToolHooksWithStatus(dispatchCtx, call, execRes)
		if hookStopped && req.OnHookStop != nil {
			req.OnHookStop(hookStopReason)
		}
		if earlyPost != nil && opErr == nil {
			rawVal = nil
			opErr = FSCodeErr("EACCES", earlyPost.Output)
		}
	}

	if class != "" {
		activity.Status = "completed"
		activity.DurationMS = durMS
		if opErr != nil {
			activity.Status = "error"
			activity.Error = opErr.Error()
		}
		r.host.EmitCodeCallActivity(activity)
	}
	if opErr != nil {
		return nil, opErr
	}
	return rawVal, nil
}

// runFSOpPreToolHooks runs the PreToolUse hooks for one fs operation, under
// the canonical tool class its admission rides on so a hook sees the same
// input shape a read_file, list_dir, or write_file tool call produces. A deny
// or stop decision refuses the operation with EACCES before the filesystem is
// touched; a hook that rewrites the input can retarget paths or write content,
// while any non-nil extra key (range, filter, or other option raw fs cannot
// apply) is refused with EACCES rather than silently dropped. When no
// PreToolUse hook is registered it skips hook dispatch and only builds the
// ToolCallData when a post-tool hook needs it.
func (h *bridgeHost) runFSOpPreToolHooks(ctx context.Context, innerCallID, class string, req codemodewire.FSCallPayload, isWriteContent bool, writePrep *preparedFSWrite, needCallForPost bool) (llm.ToolCallData, string, string, error) {
	hasPre := h.rt.host.HasPreToolHooks()
	if !hasPre && !needCallForPost {
		return llm.ToolCallData{}, req.Path, req.NewPath, nil
	}
	pathKey := "file_path"
	if class == "list_dir" {
		pathKey = "path"
	}
	var writeContent string
	var contentPtr *string
	if isWriteContent {
		writeContent = string(writePrep.bytes)
		contentPtr = &writeContent
	}
	if !hasPre {
		call := buildFSHookCall(innerCallID, class, pathKey, req.Path, req.NewPath, contentPtr)
		return call, req.Path, req.NewPath, nil
	}
	path, contentUpdated, call, err := h.rt.runFSPreHook(ctx, innerCallID, class, req.Op, pathKey, req.Path, contentPtr)
	if err != nil {
		return call, "", "", err
	}
	if contentUpdated && contentPtr != nil {
		writePrep.bytes = []byte(*contentPtr)
	}
	newPath := req.NewPath
	if req.Op == "rename" {
		newPath, _, _, err = h.rt.runFSPreHook(ctx, innerCallID+"-dst", class, req.Op, "file_path", req.NewPath, nil)
		if err != nil {
			return call, "", "", err
		}
		call = buildFSHookCall(innerCallID, class, pathKey, path, newPath, nil)
	}
	return call, path, newPath, nil
}

func (r *Runtime) execFSWriteOp(env execenv.ExecutionEnvironment, req codemodewire.FSCallPayload, path string, wp preparedFSWrite) (json.RawMessage, error) {
	nm, ok := env.(execenv.NodeFileMutator)
	if !ok {
		return nil, FSCodeErr("EOPNOTSUPP", "this execution environment does not support fs."+req.Op)
	}
	var warn string
	var err error
	switch req.Op {
	case "writeFile", "appendFile":
		if wp.appendMode {
			existed, wasRead := env.FileExists(path), r.host.WasFileRead(env, path)
			if existed && !wasRead {
				warn = r.host.ReadBeforeWriteWarningMsg()
			}
			if err = nm.AppendNodeFile(path, wp.bytes, wp.perm, wp.explicitPerm, wp.exclusive); err == nil {
				if !existed || wasRead {
					r.host.TrackFileChange(path, false)
				} else {
					r.host.ClearSubtreeReadState(env, path)
				}
			}
		} else {
			warn = r.host.ReadBeforeWriteWarning(env, path)
			if err = nm.WriteNodeFile(path, wp.bytes, wp.perm, wp.explicitPerm, wp.exclusive); err == nil {
				r.host.TrackFileChange(path, false)
			}
		}
	case "mkdir":
		err = nm.MkdirNode(path, wp.perm, wp.explicitPerm, req.Recursive)
	case "unlink", "rm":
		if req.Op == "unlink" {
			err = nm.UnlinkNode(path)
		} else {
			err = nm.RmNode(path, req.Recursive, req.Force)
		}
		if err == nil {
			r.host.ClearSubtreeReadState(env, path)
		}
	case "rename":
		warn = r.host.ReadBeforeWriteWarning(env, req.NewPath)
		wasSrcRead := r.host.WasFileRead(env, path)
		if err = nm.RenameNode(path, req.NewPath); err == nil {
			r.host.ClearSubtreeReadState(env, path)
			r.host.ClearSubtreeReadState(env, req.NewPath)
			if wasSrcRead {
				r.host.TrackFileChange(req.NewPath, false)
			}
		}
	}
	if err != nil {
		return FSResult(req.Op, path, nil, err)
	}
	if warn != "" {
		return FSResult(req.Op, path, map[string]any{"warning": warn}, nil)
	}
	return FSResult(req.Op, path, map[string]any{}, nil)
}

// execFSOp performs req's filesystem operation on the session's current
// environment, tracking reads on the read-before-write guard, and returns the
// pre-encoded JSON result payload.
func (r *Runtime) execFSOp(ctx context.Context, req codemodewire.FSCallPayload, path string, writePrep preparedFSWrite) (json.RawMessage, error) {
	env := r.host.CurrentEnv()
	if env == nil {
		return nil, FSCodeErr("EACCES", "execution environment unavailable for fs."+req.Op)
	}
	switch req.Op {
	case "writeFile", "appendFile", "mkdir", "unlink", "rm", "rename":
		return r.execFSWriteOp(env, req, path, writePrep)
	}
	encoded, err := FSReadOp(ctx, env, req, path)
	if err != nil {
		return nil, err
	}
	if req.Op == "readFile" {
		r.host.TrackReadFile(path)
	}
	return encoded, nil
}
