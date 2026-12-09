package codeworker

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"modernc.org/quickjs"
	"primeradiant.com/evener/agent/codemodewire"
)

const (
	defaultMemoryLimitBytes      = 256 << 20
	maxCellOutputChunkBytes      = 256 << 10
	maxInlineCellDoneResultBytes = 1 << 20
)

type cellOutcome struct {
	settled    bool
	ok         bool
	resultJSON json.RawMessage
	resultText string
	errorCode  string
	errorMsg   string
}

type pendingHostCall struct {
	resolve quickjs.Value
	reject  quickjs.Value
}

type readResult struct {
	frame codemodewire.Frame
	err   error
}

type worker struct {
	vm                   *quickjs.VM
	out                  io.Writer
	outMu                sync.Mutex
	buildID              string
	workerEpoch          uint64
	cellSettledAtom      quickjs.Atom
	memoryLimitBytes     uint64
	checkpointGraphLimit int
	checkpointNodeLimit  int
	blobSpillThreshold   int
	maxTotalBlobBytes    int

	activeCellGen   uint64
	activeCellReqID string
	cellSettled     bool
	nextHostCallSeq uint64
	outcome         cellOutcome

	pendingHostCalls  map[string]*pendingHostCall
	shutdownRequested bool

	// incoming mirrors the channel Run hands to readLoop, so a sync host call can block on it from inside a VM callback.
	incoming chan readResult
	// deferredFrames parks async responses that arrive while a __hostCallSync
	// callback blocks the VM goroutine: resolving them mid-callback would
	// re-enter QuickJS, so the evalCell loop delivers them instead.
	deferredFrames []codemodewire.Frame
	// incomingErr holds a non-EOF read-loop error observed by a sync host call, so Run reports it.
	incomingErr error
	// installedNodeGlobals records which optional Node runtime globals
	// (fs, path, Buffer, process, require) BootstrapJS installed at init.
	installedNodeGlobals map[string]bool

	// Coordinates frame-reader cancel_cell arrival (including cancels arriving
	// before evalCell starts) with the VM goroutine's goroutine-safe
	// vm.Interrupt() driver.
	cancelMu        sync.Mutex
	cancelActiveGen uint64
	cancelledGens   map[uint64]bool
	cancelShutdown  bool
	cancelNotify    chan struct{}
}

// Run executes the _code-worker NDJSON-RPC loop over in/out until shutdown or EOF.
// stdout (out) is strictly reserved for NDJSON-RPC frames.
func Run(in io.Reader, out io.Writer, buildID string) error {
	vm, err := quickjs.NewVM()
	if err != nil {
		return fmt.Errorf("create quickjs vm: %w", err)
	}
	defer func() { _ = vm.Close() }()

	// Hard QuickJS heap cap (256 MiB) and slot-based stack limit (0 retains
	// libquickjs's safe default MaxStackSlots=5000, preventing Go goroutine
	// stack overflow). Never register qjs:os or qjs:std.
	vm.SetMemoryLimit(defaultMemoryLimitBytes)
	vm.SetMaxStackSize(0)

	atom, err := vm.NewAtom("__cellSettled")
	if err != nil {
		return fmt.Errorf("create __cellSettled atom: %w", err)
	}

	w := &worker{
		vm:                   vm,
		out:                  out,
		buildID:              buildID,
		cellSettledAtom:      atom,
		memoryLimitBytes:     defaultMemoryLimitBytes,
		checkpointGraphLimit: codemodewire.MaxCheckpointGraphBytes,
		checkpointNodeLimit:  codemodewire.MaxCheckpointNodes,
		blobSpillThreshold:   codemodewire.BlobSpillThreshold,
		maxTotalBlobBytes:    codemodewire.MaxTotalBlobBytes,
		cellSettled:          true,
		pendingHostCalls:     make(map[string]*pendingHostCall),
		cancelledGens:        make(map[uint64]bool),
		cancelNotify:         make(chan struct{}, 1),
	}

	if err := w.registerBindings(); err != nil {
		return fmt.Errorf("register quickjs bindings: %w", err)
	}
	if _, err := vm.Eval(cloneBootstrapJS, quickjs.EvalGlobal); err != nil {
		return fmt.Errorf("evaluate clone bootstrap: %w", err)
	}

	fr := codemodewire.NewFrameReader(in, codemodewire.MaxFrameBytes)
	if err := w.performHandshake(fr); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}

	incoming := make(chan readResult, 64)
	w.incoming = incoming
	go w.readLoop(fr, incoming)

	for {
		if w.shutdownRequested {
			// hostCallSync records only real (non-EOF) read-loop errors.
			if w.incomingErr != nil {
				return w.incomingErr
			}
			return nil
		}
		res, ok := <-incoming
		if !ok {
			return nil
		}
		if res.err != nil {
			if errors.Is(res.err, io.EOF) {
				return nil
			}
			return res.err
		}
		frame := res.frame
		switch frame.Type {
		case codemodewire.FrameShutdown:
			return nil
		case codemodewire.FrameEvalCell:
			if frame.WorkerEpoch != w.workerEpoch {
				continue
			}
			if err := w.evalCell(frame); err != nil {
				return err
			}
		case codemodewire.FrameCancelCell, codemodewire.FrameHostResponse:
			// Ignore stale control/response frames arriving outside an active cell.
		}
	}
}

func (w *worker) registerBindings() error {
	// Register __hostCall via RegisterFunc (NEVER RegisterHostFunc, which turns
	// returned quickjs.Value structs into empty {} objects).
	if err := w.vm.RegisterFunc("__hostCall", func(args ...quickjs.Value) quickjs.Value {
		pc, err := w.vm.NewPromiseCapability()
		if err != nil {
			return quickjs.UndefinedValue
		}

		reject := func(msg string) quickjs.Value {
			_, _ = pc.Reject.Call(quickjs.UndefinedValue, msg)
			pc.Resolve.Free()
			pc.Reject.Free()
			return pc.Promise
		}

		// Settlement fence checked BEFORE emitting any host_call frame.
		if w.cellFenced() {
			return reject("cell already settled")
		}

		if len(w.pendingHostCalls) >= codemodewire.MaxOutstandingHostCalls {
			return reject("max outstanding host calls exceeded")
		}

		method := ""
		if len(args) >= 1 {
			if v, err := args[0].Any(); err == nil {
				if s, ok := v.(string); ok {
					method = s
				}
			}
		}
		if method == "" {
			return reject("host call method must be a non-empty string")
		}

		argsRaw := json.RawMessage(`{}`)
		if len(args) >= 2 && !args[1].IsUndefined() {
			if v, err := args[1].Any(); err == nil {
				switch x := v.(type) {
				case string:
					argsRaw = hostCallArgJSON(x)
				case nil:
					argsRaw = json.RawMessage(`null`)
				default:
					if b, mErr := args[1].MarshalJSON(); mErr == nil && len(b) > 0 {
						argsRaw = b
					}
				}
			}
		}

		w.nextHostCallSeq++
		cellGen := w.activeCellGen // dynamic active cellGen for retained closures
		reqID := fmt.Sprintf("hc_%d_%d", cellGen, w.nextHostCallSeq)
		w.pendingHostCalls[reqID] = &pendingHostCall{
			resolve: pc.Resolve,
			reject:  pc.Reject,
		}

		if err := w.sendFrame(codemodewire.FrameHostCall, cellGen, reqID, codemodewire.HostCallPayload{
			Method: method,
			Args:   argsRaw,
		}); err != nil {
			delete(w.pendingHostCalls, reqID)
			return reject(err.Error())
		}
		return pc.Promise
	}, false); err != nil {
		return err
	}

	// __hostCallSync is the synchronous host-call RPC: one host_call frame,
	// then block until its own response, a cancel, or shutdown. It runs inside
	// vm.EvalValue/ExecutePendingJobs so it must never re-enter the VM; other
	// in-flight async responses park on deferredFrames for the evalCell loop.
	if err := w.vm.RegisterFunc("__hostCallSync", func(method, payloadJSON string) string {
		return w.hostCallSync(method, payloadJSON)
	}, false); err != nil {
		return err
	}

	if err := w.vm.RegisterFunc("__cellEmitOutput__", func(channel, data string) {
		if w.cellFenced() {
			return
		}
		_ = w.emitChunkedCellOutput(w.activeCellGen, w.activeCellReqID, channel, data)
	}, false); err != nil {
		return err
	}

	if err := w.vm.RegisterFunc("__evenerOnCellResolve__", func(jsonStr, textStr string) {
		if w.outcome.settled {
			return
		}
		w.cellSettled = true
		w.outcome = cellOutcome{
			settled:    true,
			ok:         true,
			resultText: textStr,
		}
		if jsonStr != "" {
			w.outcome.resultJSON = json.RawMessage(jsonStr)
		}
	}, false); err != nil {
		return err
	}

	if err := w.vm.RegisterFunc("__evenerOnCellReject__", func(code, formatted string) {
		if w.outcome.settled {
			return
		}
		w.cellSettled = true
		if code == "" {
			code = codemodewire.ErrCodeRuntime
		}
		w.outcome = cellOutcome{
			settled:   true,
			ok:        false,
			errorCode: code,
			errorMsg:  formatted,
		}
	}, false); err != nil {
		return err
	}

	return nil
}

func (w *worker) performHandshake(fr *codemodewire.FrameReader) error {
	f, err := fr.ReadFrame()
	if err != nil {
		return err
	}
	fail := func(code string, err error) error {
		_ = w.sendFrame(codemodewire.FrameReady, 0, f.ReqID, codemodewire.ReadyPayload{
			OK:              false,
			ProtocolVersion: codemodewire.ProtocolVersion,
			BuildID:         w.buildID,
			ErrorCode:       code,
			Error:           err.Error(),
		})
		return err
	}
	if f.Type != codemodewire.FrameInit {
		return fail(codemodewire.ErrCodeProtocolMismatch, fmt.Errorf("expected init frame, got %q", f.Type))
	}

	w.workerEpoch = f.WorkerEpoch

	var initPayload codemodewire.InitPayload
	if err := codemodewire.DecodePayload(f, &initPayload); err != nil {
		return fail(codemodewire.ErrCodeProtocolMismatch, err)
	}

	if initPayload.ProtocolVersion != codemodewire.ProtocolVersion {
		return fail(codemodewire.ErrCodeProtocolMismatch, fmt.Errorf("protocol version mismatch: host=%d worker=%d", initPayload.ProtocolVersion, codemodewire.ProtocolVersion))
	}

	if initPayload.BuildID != w.buildID {
		return fail(codemodewire.ErrCodeBuildMismatch, fmt.Errorf("build identity mismatch: host=%q worker=%q", initPayload.BuildID, w.buildID))
	}

	if initPayload.MemoryLimitBytes > 0 {
		w.memoryLimitBytes = initPayload.MemoryLimitBytes
		w.vm.SetMemoryLimit(uintptr(w.memoryLimitBytes))
	}
	if initPayload.CheckpointGraphLimitBytes > 0 {
		w.checkpointGraphLimit = initPayload.CheckpointGraphLimitBytes
	}
	if initPayload.CheckpointNodeLimit > 0 {
		w.checkpointNodeLimit = initPayload.CheckpointNodeLimit
	}
	if initPayload.BlobSpillThresholdBytes > 0 {
		w.blobSpillThreshold = initPayload.BlobSpillThresholdBytes
	}
	if initPayload.MaxTotalBlobBytes > 0 {
		w.maxTotalBlobBytes = initPayload.MaxTotalBlobBytes
	}

	if initPayload.BootstrapJS != "" {
		if _, err := w.vm.Eval(initPayload.BootstrapJS, quickjs.EvalGlobal); err != nil {
			return fail(codemodewire.ErrCodeRestoreFailed, fmt.Errorf("bootstrap_js failed: %w", err))
		}
		w.installedNodeGlobals = w.probeInstalledNodeGlobals()
	}
	if _, err := w.vm.Eval(`delete globalThis.__evenerTakeBootstrapCodecs__;`, quickjs.EvalGlobal); err != nil {
		return fail(codemodewire.ErrCodeRestoreFailed, fmt.Errorf("clear bootstrap codec handoff: %w", err))
	}

	blobs, err := w.readInitBlobs(fr, initPayload.BlobIDs)
	if err != nil {
		return fail(codemodewire.ErrCodeRestoreFailed, err)
	}

	var manifest []codemodewire.ManifestEntry
	if len(initPayload.WorkspaceSnapshot) > 0 {
		manifest, err = w.restoreWorkspace(initPayload.WorkspaceSnapshot, blobs)
		if err != nil {
			return fail(codemodewire.ErrCodeRestoreFailed, err)
		}
	}

	ready := codemodewire.ReadyPayload{
		OK:              true,
		ProtocolVersion: codemodewire.ProtocolVersion,
		BuildID:         w.buildID,
		Manifest:        manifest,
	}
	err = w.sendFrame(codemodewire.FrameReady, 0, f.ReqID, ready)
	if errors.Is(err, codemodewire.ErrFrameTooLarge) && len(ready.Manifest) > 0 {
		ready.Manifest = boundManifestEntries(ready.Manifest, maxCellDoneManifestBytes)
		return w.sendFrame(codemodewire.FrameReady, 0, f.ReqID, ready)
	}
	return err
}

func (w *worker) readInitBlobs(fr *codemodewire.FrameReader, expectedIDs []string) (map[string]restoredBlob, error) {
	if len(expectedIDs) == 0 {
		return nil, nil
	}
	type pendingBlob struct {
		buf     *bytes.Buffer
		kind    string
		nextSeq int
	}
	pending := make(map[string]*pendingBlob, len(expectedIDs))
	for _, id := range expectedIDs {
		pending[id] = &pendingBlob{}
	}
	result := make(map[string]restoredBlob, len(expectedIDs))
	totalBytes := 0

	for len(pending) > 0 {
		f, err := fr.ReadFrame()
		if err != nil {
			return nil, fmt.Errorf("read init blob_chunk: %w", err)
		}
		if f.Type != codemodewire.FrameBlobChunk {
			return nil, fmt.Errorf("expected blob_chunk during init restore, got %q", f.Type)
		}
		if f.WorkerEpoch != w.workerEpoch {
			return nil, fmt.Errorf("blob_chunk epoch mismatch: got %d want %d", f.WorkerEpoch, w.workerEpoch)
		}
		var ch codemodewire.BlobChunkPayload
		if err := codemodewire.DecodePayload(f, &ch); err != nil {
			return nil, err
		}
		pb, ok := pending[ch.BlobID]
		if !ok {
			return nil, fmt.Errorf("unexpected blob_id %q during init restore", ch.BlobID)
		}
		if ch.Seq != pb.nextSeq {
			return nil, fmt.Errorf("out-of-order blob_chunk for %q: got seq %d want %d", ch.BlobID, ch.Seq, pb.nextSeq)
		}
		pb.nextSeq++
		raw, err := base64.StdEncoding.DecodeString(ch.DataBase64)
		if err != nil {
			return nil, fmt.Errorf("decode blob %q chunk %d: %w", ch.BlobID, ch.Seq, err)
		}
		totalBytes += len(raw)
		if totalBytes > w.maxTotalBlobBytes {
			return nil, fmt.Errorf("init blobs exceed max total byte cap (%d)", w.maxTotalBlobBytes)
		}
		if pb.buf == nil {
			buf := &bytes.Buffer{}
			if ch.TotalBytes > 0 {
				buf.Grow(min(ch.TotalBytes, w.maxTotalBlobBytes-totalBytes+len(raw)))
			}
			pb.buf = buf
			pb.kind = ch.Kind
		}
		pb.buf.Write(raw)
		if ch.EOF {
			result[ch.BlobID] = restoredBlob{
				kind: pb.kind,
				data: pb.buf.Bytes(),
			}
			delete(pending, ch.BlobID)
		}
	}
	return result, nil
}

func (w *worker) readLoop(fr *codemodewire.FrameReader, out chan<- readResult) {
	defer close(out)
	for {
		f, err := fr.ReadFrame()
		if err != nil {
			w.recordShutdown()
			out <- readResult{err: err}
			return
		}
		if f.Type == codemodewire.FrameShutdown {
			w.recordShutdown()
		}
		if f.Type == codemodewire.FrameCancelCell && f.WorkerEpoch == w.workerEpoch && f.CellGen != 0 {
			w.recordCancel(f.CellGen)
		}
		out <- readResult{frame: f}
	}
}

func (w *worker) evalCell(frame codemodewire.Frame) error {
	var payload codemodewire.EvalCellPayload
	if err := codemodewire.DecodePayload(frame, &payload); err != nil {
		return w.sendFrame(codemodewire.FrameCellDone, frame.CellGen, frame.ReqID, codemodewire.CellDonePayload{
			OK:        false,
			ErrorCode: codemodewire.ErrCodeSyntax,
			Error:     err.Error(),
		})
	}

	cellGen := frame.CellGen
	w.activeCellGen = cellGen
	w.activeCellReqID = frame.ReqID
	w.cellSettled = false
	w.outcome = cellOutcome{}

	w.cancelMu.Lock()
	w.cancelActiveGen = cellGen
	alreadyCancelled := w.cancelShutdown || (cellGen != 0 && w.cancelledGens[cellGen])
	w.cancelMu.Unlock()

	defer func() {
		w.markSettled()
		w.cancelMu.Lock()
		w.cancelActiveGen = 0
		delete(w.cancelledGens, cellGen)
		w.cancelMu.Unlock()
		w.activeCellGen = 0
		w.activeCellReqID = ""
		w.freePendingHostCalls()
		w.deferredFrames = nil
	}()

	preKeys := w.snapshotWorkspaceKeySet()
	_, _ = w.vm.Call("__evenerResetCellPhase__")

	if alreadyCancelled {
		if w.isShutdownPending() {
			w.shutdownRequested = true
			return nil
		}
		return w.finishAfterCancel(frame, preKeys)
	}

	var (
		compiled string
		lineMap  []int
		err      error
	)
	if len(w.installedNodeGlobals) == 0 {
		compiled, lineMap, err = CompileCellMapped(payload.Code)
	} else {
		compiled, lineMap, err = CompileCellMappedWithGlobals(payload.Code, w.installedNodeGlobals)
	}
	if err != nil {
		w.markSettled()
		return w.sendCellDoneBounded(cellGen, frame.ReqID, codemodewire.CellDonePayload{
			OK:        false,
			ErrorCode: codemodewire.ErrCodeSyntax,
			Error:     err.Error(),
			Manifest:  w.currentManifest(),
		})
	}

	w.setJSCellSettled(false)

	pVal, evalErr := w.evalValueInterruptible(cellGen, compiled)
	if evalErr != nil {
		if w.isShutdownPending() {
			w.shutdownRequested = true
			return nil
		}
		if w.isCancelled(cellGen) || isInterruptError(evalErr) {
			return w.finishAfterCancel(frame, preKeys)
		}
		return w.finishAfterEvalError(frame, preKeys, evalErr, lineMap)
	}
	defer pVal.Free()

	for {
		if w.isShutdownPending() {
			w.shutdownRequested = true
			return nil
		}
		if w.isCancelled(cellGen) {
			return w.finishAfterCancel(frame, preKeys)
		}
		_, drainErr := w.drainJobsInterruptible(cellGen)
		if w.isShutdownPending() {
			w.shutdownRequested = true
			return nil
		}
		if w.isCancelled(cellGen) || isInterruptError(drainErr) {
			return w.finishAfterCancel(frame, preKeys)
		}
		if drainErr != nil && !w.outcome.settled {
			return w.finishAfterEvalError(frame, preKeys, drainErr, lineMap)
		}

		if w.outcome.settled {
			break
		}

		// Deliver one parked response per loop iteration so drainJobsInterruptible
		// and the settlement check run before any subsequent parked reply, letting
		// settlement reject remaining calls instead of resolving them late.
		if len(w.deferredFrames) > 0 {
			df := w.deferredFrames[0]
			if len(w.deferredFrames) == 1 {
				w.deferredFrames = nil
			} else {
				w.deferredFrames = w.deferredFrames[1:]
			}
			w.deliverHostResponse(df)
			continue
		}

		// Unsettled-promise deadlock detection: queue drained with zero in-flight host calls.
		if len(w.pendingHostCalls) == 0 {
			w.markSettled()
			return w.sendCellDoneBounded(cellGen, frame.ReqID, codemodewire.CellDonePayload{
				OK:        false,
				ErrorCode: codemodewire.ErrCodeUnsettledPromise,
				Error:     "unsettled_promise: cell Promise never settled with zero pending host calls",
				Manifest:  w.currentManifest(),
			})
		}

		res, ok := <-w.incoming
		if !ok || res.err != nil {
			if res.err != nil && !errors.Is(res.err, io.EOF) {
				return res.err
			}
			w.shutdownRequested = true
			return nil
		}
		inFrame := res.frame
		switch inFrame.Type {
		case codemodewire.FrameCancelCell:
			if inFrame.WorkerEpoch == w.workerEpoch && inFrame.CellGen == cellGen {
				return w.finishAfterCancel(frame, preKeys)
			}
		case codemodewire.FrameShutdown:
			w.shutdownRequested = true
			return nil
		case codemodewire.FrameHostResponse:
			if inFrame.WorkerEpoch != w.workerEpoch || inFrame.CellGen != cellGen {
				continue
			}
			w.deliverHostResponse(inFrame)
		}
	}

	// Cell settled cleanly via outer .then/.catch. Fence off any remaining
	// in-flight host calls and drain permitted rejection microtasks before snapshotting.
	w.markSettled()
	w.rejectPendingHostCalls("cell settled")
	drainErr := w.drainSettledMicrotasks()
	if drainErr != nil {
		w.shutdownRequested = true
		if w.outcome.ok {
			return w.sendCellDoneBounded(cellGen, frame.ReqID, codemodewire.CellDonePayload{
				OK:        false,
				ErrorCode: classifyGoError(drainErr),
				Error:     fmt.Sprintf("microtask drain failed: %v", drainErr),
			})
		}
	}

	if !w.outcome.ok {
		errMsg := RemapCellStack(w.outcome.errorMsg, lineMap)
		var manifest []codemodewire.ManifestEntry
		if drainErr != nil {
			errMsg = fmt.Sprintf("%s (microtask drain failed: %v)", errMsg, drainErr)
		} else {
			if w.outcome.errorCode == codemodewire.ErrCodeOOM {
				w.rollbackAddedWorkspaceKeys(preKeys)
			}
			manifest = w.currentManifest()
		}
		return w.sendCellDoneBounded(cellGen, frame.ReqID, codemodewire.CellDonePayload{
			OK:        false,
			ErrorCode: w.outcome.errorCode,
			Error:     errMsg,
			Manifest:  manifest,
		})
	}

	donePayload := codemodewire.CellDonePayload{
		OK:         true,
		Result:     w.outcome.resultJSON,
		ResultText: w.outcome.resultText,
	}
	// Stream large return values through bounded cell_output chunks so cell_done
	// stays well below MaxFrameBytes even alongside a 2 MiB workspace snapshot.
	if len(donePayload.Result) > maxInlineCellDoneResultBytes || len(donePayload.ResultText) > maxInlineCellDoneResultBytes {
		streamText := string(donePayload.Result)
		if streamText == "" {
			streamText = donePayload.ResultText
		}
		if streamText != "" {
			if err := w.emitChunkedCellOutput(cellGen, frame.ReqID, "result", streamText); err != nil {
				return err
			}
		}
		donePayload.Result = nil
		donePayload.ResultText = ""
	}
	if w.isShutdownPending() {
		w.shutdownRequested = true
		return nil
	}
	if w.isCancelled(cellGen) {
		return w.finishAfterCancel(frame, preKeys)
	}
	if !payload.SkipSnapshot {
		snap, blobIDs, manifest, cpErr, err := w.snapshotAndStreamBlobs(cellGen, frame.ReqID)
		if w.isShutdownPending() {
			w.shutdownRequested = true
			return nil
		}
		if w.isCancelled(cellGen) {
			return w.finishAfterCancel(frame, preKeys)
		}
		if err != nil {
			return err
		}
		donePayload.WorkspaceSnapshot = snap
		donePayload.BlobIDs = blobIDs
		donePayload.Manifest = manifest
		donePayload.CheckpointError = cpErr
	} else {
		donePayload.Manifest = w.currentManifest()
	}
	if w.isShutdownPending() {
		w.shutdownRequested = true
		return nil
	}
	if w.isCancelled(cellGen) {
		return w.finishAfterCancel(frame, preKeys)
	}

	return w.sendCellDoneBounded(cellGen, frame.ReqID, donePayload)
}

const (
	maxCellDoneErrorBytes    = 256 << 10
	maxCellDoneManifestBytes = 256 << 10
)

func truncateUTF8Bytes(s string, maxBytes int, suffix string) string {
	if len(s) <= maxBytes {
		return s
	}
	budget := max(maxBytes-len(suffix), 0)
	for budget > 0 && !utf8.RuneStart(s[budget]) {
		budget--
	}
	return s[:budget] + suffix
}

func boundManifestEntries(manifest []codemodewire.ManifestEntry, maxBytes int) []codemodewire.ManifestEntry {
	if len(manifest) == 0 {
		return manifest
	}
	used := 2
	out := make([]codemodewire.ManifestEntry, 0, min(len(manifest), 64))
	for i, entry := range manifest {
		b, err := codemodewire.MarshalNoEscapeHTML(entry)
		if err != nil {
			continue
		}
		if used+len(b)+1 > maxBytes {
			omitted := len(manifest) - i
			out = append(out, codemodewire.ManifestEntry{
				Name:    "...",
				Type:    "truncated",
				Preview: fmt.Sprintf("... (%d additional workspace entries omitted to fit wire limit)", omitted),
			})
			break
		}
		out = append(out, entry)
		used += len(b) + 1
	}
	return out
}

func (w *worker) sendCellDoneBounded(cellGen uint64, reqID string, done codemodewire.CellDonePayload) error {
	if len(done.Error) > maxCellDoneErrorBytes {
		done.Error = truncateUTF8Bytes(done.Error, maxCellDoneErrorBytes, "\n... [error truncated to fit wire frame limit]")
	}
	err := w.sendFrame(codemodewire.FrameCellDone, cellGen, reqID, done)
	if !errors.Is(err, codemodewire.ErrFrameTooLarge) {
		return err
	}
	if len(done.Manifest) > 0 {
		done.Manifest = boundManifestEntries(done.Manifest, maxCellDoneManifestBytes)
		err = w.sendFrame(codemodewire.FrameCellDone, cellGen, reqID, done)
		if !errors.Is(err, codemodewire.ErrFrameTooLarge) {
			return err
		}
	}
	if len(done.WorkspaceSnapshot) > 0 {
		done.WorkspaceSnapshot = nil
		done.BlobIDs = nil
		done.CheckpointError = fmt.Sprintf("checkpoint_limit_exceeded: cell_done frame exceeded %d byte wire limit", codemodewire.MaxFrameBytes)
		err = w.sendFrame(codemodewire.FrameCellDone, cellGen, reqID, done)
		if !errors.Is(err, codemodewire.ErrFrameTooLarge) {
			return err
		}
	}
	done.Result = nil
	done.ResultText = ""
	done.Manifest = nil
	done.Error = truncateUTF8Bytes(done.Error, 16<<10, "\n... [truncated]")
	return w.sendFrame(codemodewire.FrameCellDone, cellGen, reqID, done)
}

func (w *worker) finishAfterCancel(frame codemodewire.Frame, preKeys map[string]bool) error {
	w.markSettled()
	w.rejectPendingHostCalls("cell cancelled")
	if drainErr := w.drainSettledMicrotasks(); drainErr != nil {
		w.shutdownRequested = true
		return w.sendCellDoneBounded(frame.CellGen, frame.ReqID, codemodewire.CellDonePayload{
			OK:        false,
			ErrorCode: codemodewire.ErrCodeInterrupted,
			Error:     fmt.Sprintf("InternalError: interrupted (microtask drain failed: %v)", drainErr),
		})
	}
	w.rollbackAddedWorkspaceKeys(preKeys)
	return w.sendCellDoneBounded(frame.CellGen, frame.ReqID, codemodewire.CellDonePayload{
		OK:        false,
		ErrorCode: codemodewire.ErrCodeInterrupted,
		Error:     "InternalError: interrupted",
		Manifest:  w.currentManifest(),
	})
}

func (w *worker) finishAfterEvalError(frame codemodewire.Frame, preKeys map[string]bool, err error, lineMap []int) error {
	w.markSettled()
	code := classifyGoError(err)
	w.rejectPendingHostCalls("cell failed")
	errMsg := RemapCellStack(formatGoError(err), lineMap)
	var manifest []codemodewire.ManifestEntry
	if drainErr := w.drainSettledMicrotasks(); drainErr != nil {
		w.shutdownRequested = true
		errMsg = fmt.Sprintf("%s (microtask drain failed: %v)", errMsg, drainErr)
	} else {
		if code == codemodewire.ErrCodeOOM {
			w.rollbackAddedWorkspaceKeys(preKeys)
		}
		manifest = w.currentManifest()
	}
	return w.sendCellDoneBounded(frame.CellGen, frame.ReqID, codemodewire.CellDonePayload{
		OK:        false,
		ErrorCode: code,
		Error:     errMsg,
		Manifest:  manifest,
	})
}

func (w *worker) evalValueInterruptible(cellGen uint64, js string) (quickjs.Value, error) {
	if w.isCancelled(cellGen) {
		return quickjs.Value{}, errors.New("InternalError: interrupted")
	}
	stop := w.startInterruptDriver(cellGen)
	defer stop()
	return w.vm.EvalValue(js, quickjs.EvalGlobal)
}

func (w *worker) drainJobsInterruptible(cellGen uint64) (int, error) {
	if w.isCancelled(cellGen) {
		return 0, errors.New("InternalError: interrupted")
	}
	stop := w.startInterruptDriver(cellGen)
	defer stop()
	return w.vm.ExecutePendingJobs()
}

// startInterruptDriver ensures that even if cancel_cell arrives concurrently
// right before quickjs's enter() clears the interrupt flag, vm.Interrupt() is
// re-asserted until the active VM call returns.
func (w *worker) startInterruptDriver(cellGen uint64) func() {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			if w.isCancelled(cellGen) {
				w.vm.Interrupt()
				select {
				case <-done:
					return
				case <-time.After(time.Millisecond):
				}
				continue
			}
			select {
			case <-done:
				return
			case <-w.cancelNotify:
			}
		}
	})
	return func() {
		close(done)
		wg.Wait()
	}
}

func (w *worker) deliverHostResponse(frame codemodewire.Frame) {
	pc, ok := w.pendingHostCalls[frame.ReqID]
	if !ok {
		return
	}
	delete(w.pendingHostCalls, frame.ReqID)
	defer func() {
		pc.resolve.Free()
		pc.reject.Free()
	}()

	var resp codemodewire.HostResponsePayload
	if err := codemodewire.DecodePayload(frame, &resp); err != nil {
		_, _ = pc.reject.Call(quickjs.UndefinedValue, err.Error())
		return
	}

	if resp.OK {
		if len(resp.Result) == 0 {
			_, _ = pc.resolve.Call(quickjs.UndefinedValue, quickjs.UndefinedValue)
			return
		}
		val, err := w.vm.CallValue("__evenerParseJSON__", string(resp.Result))
		if err != nil {
			_, _ = pc.reject.Call(quickjs.UndefinedValue, err.Error())
			return
		}
		defer val.Free()
		_, _ = pc.resolve.Call(quickjs.UndefinedValue, val)
		return
	}

	name := "HostError"
	code := ""
	msg := "host call failed"
	structured := ""
	if resp.Error != nil {
		if resp.Error.Name != "" {
			name = resp.Error.Name
		}
		code = resp.Error.Code
		if resp.Error.Message != "" {
			msg = resp.Error.Message
		}
		if len(resp.Error.StructuredContent) > 0 {
			structured = string(resp.Error.StructuredContent)
		}
	}
	errVal, err := w.vm.CallValue("__evenerMakeHostError__", name, code, msg, structured)
	if err != nil {
		_, _ = pc.reject.Call(quickjs.UndefinedValue, msg)
		return
	}
	defer errVal.Free()
	_, _ = pc.reject.Call(quickjs.UndefinedValue, errVal)
}

// syncHostCallEnvelopeError builds the local failure envelope a sync host call
// answers with, keeping the HostResponsePayload shape bootstrap.js decodes.
func syncHostCallEnvelopeError(code, message string) string {
	// This payload shape always marshals; the wire path below uses the same
	// no-HTML-escape encoder every other frame uses.
	b, _ := codemodewire.MarshalNoEscapeHTML(codemodewire.HostResponsePayload{
		OK:    false,
		Error: &codemodewire.HostError{Name: "HostError", Code: code, Message: message},
	})
	return string(b)
}

// hostCallArgJSON coerces a raw payload string for both bindings: valid JSON passes through, other strings are quoted, empty is {}.
func hostCallArgJSON(raw string) json.RawMessage {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return json.RawMessage(`{}`)
	}
	if json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed)
	}
	if quoted, err := json.Marshal(raw); err == nil {
		return quoted
	}
	return json.RawMessage(`{}`)
}

// cellFenced reports whether the active cell is settled or cancelled — the fence every VM-to-host emission checks.
func (w *worker) cellFenced() bool {
	return w.cellSettled || w.activeCellGen == 0 || w.isCancelled(w.activeCellGen) || w.isJSCellSettled()
}

func (w *worker) probeInstalledNodeGlobals() map[string]bool {
	val, err := w.vm.Eval(`(() => {
		const out = [];
		for (const k of ["fs", "path", "Buffer", "process", "require"]) {
			if (typeof globalThis[k] !== "undefined") out.push(k);
		}
		return JSON.stringify(out);
	})()`, quickjs.EvalGlobal)
	if err != nil {
		return nil
	}
	var names []string
	if s, ok := val.(string); ok {
		_ = json.Unmarshal([]byte(s), &names)
	}
	if len(names) == 0 {
		return nil
	}
	installed := make(map[string]bool, len(names))
	for _, name := range names {
		installed[name] = true
	}
	return installed
}

// hostCallSync performs one synchronous host-call RPC on the VM goroutine.
func (w *worker) hostCallSync(method, payloadJSON string) string {
	if strings.TrimSpace(method) == "" {
		return syncHostCallEnvelopeError("bad_request", "host call method must be a non-empty string")
	}
	// Same settlement fence as the async binding, and a hard requirement here:
	// nobody would answer, and the VM goroutine would block forever.
	if w.cellFenced() {
		return syncHostCallEnvelopeError("cell_settled", "cell already settled")
	}
	if len(w.pendingHostCalls) >= codemodewire.MaxOutstandingHostCalls {
		return syncHostCallEnvelopeError("max_outstanding_host_calls", fmt.Sprintf("max outstanding host calls (%d) exceeded", codemodewire.MaxOutstandingHostCalls))
	}
	cellGen := w.activeCellGen
	w.nextHostCallSeq++
	reqID := fmt.Sprintf("hcs_%d_%d", cellGen, w.nextHostCallSeq)
	if err := w.sendFrame(codemodewire.FrameHostCall, cellGen, reqID, codemodewire.HostCallPayload{
		Method: method,
		Args:   hostCallArgJSON(payloadJSON),
	}); err != nil {
		return syncHostCallEnvelopeError("send_failed", err.Error())
	}
	for {
		res, ok := <-w.incoming
		if !ok || res.err != nil {
			if res.err != nil && !errors.Is(res.err, io.EOF) {
				w.incomingErr = res.err
			}
			w.shutdownRequested = true
			return syncHostCallEnvelopeError("worker_input_closed", "worker input closed")
		}
		switch res.frame.Type {
		case codemodewire.FrameHostResponse:
			f := res.frame
			if f.WorkerEpoch == w.workerEpoch && f.CellGen == cellGen && f.ReqID == reqID {
				if len(f.Payload) == 0 {
					return `{"ok":true}`
				}
				return string(f.Payload)
			}
			// Park only same-epoch, same-generation responses for in-flight async calls of this cell.
			if f.WorkerEpoch != w.workerEpoch || f.CellGen != cellGen {
				continue
			}
			if _, pending := w.pendingHostCalls[f.ReqID]; pending {
				w.deferredFrames = append(w.deferredFrames, f)
			}
			// Responses for unknown reqIDs are stale; the evalCell loop drops
			// them the same way.
		case codemodewire.FrameCancelCell:
			if res.frame.WorkerEpoch == w.workerEpoch && res.frame.CellGen == cellGen {
				return syncHostCallEnvelopeError(codemodewire.ErrCodeInterrupted, "InternalError: interrupted")
			}
		case codemodewire.FrameShutdown:
			w.shutdownRequested = true
			return syncHostCallEnvelopeError("worker_shutdown", "worker shutting down")
		}
	}
}

func (w *worker) rejectPendingHostCalls(reason string) {
	for id, pc := range w.pendingHostCalls {
		delete(w.pendingHostCalls, id)
		_, _ = pc.reject.Call(quickjs.UndefinedValue, reason)
		pc.resolve.Free()
		pc.reject.Free()
	}
}

func (w *worker) freePendingHostCalls() {
	for id, pc := range w.pendingHostCalls {
		delete(w.pendingHostCalls, id)
		pc.resolve.Free()
		pc.reject.Free()
	}
}

func (w *worker) drainSettledMicrotasks() error {
	_ = w.vm.SetEvalTimeout(50 * time.Millisecond)
	_, err := w.vm.ExecutePendingJobs()
	_ = w.vm.SetEvalTimeout(0)
	return err
}

func (w *worker) markSettled() {
	w.cellSettled = true
	w.setJSCellSettled(true)
}

func (w *worker) setJSCellSettled(settled bool) {
	g := w.vm.GlobalObject()
	defer g.Free()
	_ = w.vm.SetProperty(g, w.cellSettledAtom, settled)
}

func (w *worker) isJSCellSettled() bool {
	g := w.vm.GlobalObject()
	defer g.Free()
	v, err := w.vm.GetProperty(g, w.cellSettledAtom)
	if err != nil {
		return true
	}
	b, _ := v.(bool)
	return b
}

func (w *worker) recordShutdown() {
	w.cancelMu.Lock()
	w.cancelShutdown = true
	active := w.cancelActiveGen != 0
	w.cancelMu.Unlock()
	if active {
		w.vm.Interrupt()
		select {
		case w.cancelNotify <- struct{}{}:
		default:
		}
	}
}

func (w *worker) isShutdownPending() bool {
	w.cancelMu.Lock()
	s := w.cancelShutdown
	w.cancelMu.Unlock()
	return s
}

func (w *worker) recordCancel(cellGen uint64) {
	w.cancelMu.Lock()
	w.cancelledGens[cellGen] = true
	active := w.cancelActiveGen == cellGen
	w.cancelMu.Unlock()
	if active {
		w.vm.Interrupt()
		select {
		case w.cancelNotify <- struct{}{}:
		default:
		}
	}
}

func (w *worker) isCancelled(cellGen uint64) bool {
	w.cancelMu.Lock()
	c := w.cancelShutdown || (cellGen != 0 && w.cancelledGens[cellGen])
	w.cancelMu.Unlock()
	return c
}

func (w *worker) snapshotWorkspaceKeySet() map[string]bool {
	rawAny, err := w.vm.Call("__evenerWsKeys__")
	if err != nil {
		return nil
	}
	rawStr, ok := rawAny.(string)
	if !ok {
		return nil
	}
	var keys []string
	if err := json.Unmarshal([]byte(rawStr), &keys); err != nil {
		return nil
	}
	set := make(map[string]bool, len(keys))
	for _, k := range keys {
		set[k] = true
	}
	return set
}

func (w *worker) rollbackAddedWorkspaceKeys(preKeys map[string]bool) {
	cur := w.snapshotWorkspaceKeySet()
	if len(cur) == 0 {
		return
	}
	var toDelete []string
	for k := range cur {
		if !preKeys[k] {
			toDelete = append(toDelete, k)
		}
	}
	if len(toDelete) == 0 {
		return
	}
	b, err := json.Marshal(toDelete)
	if err != nil {
		return
	}
	_, _ = w.vm.Call("__evenerDeleteWsKeys__", string(b))
}

func (w *worker) emitChunkedCellOutput(cellGen uint64, reqID, channel, data string) error {
	if len(data) <= maxCellOutputChunkBytes {
		return w.sendFrame(codemodewire.FrameCellOutput, cellGen, reqID, codemodewire.CellOutputPayload{
			Channel: channel,
			Data:    data,
		})
	}
	continuation := false
	for len(data) > 0 {
		n := min(len(data), maxCellOutputChunkBytes)
		if n < len(data) {
			for n > 0 && !utf8.RuneStart(data[n]) {
				n--
			}
			if n == 0 {
				_, n = utf8.DecodeRuneInString(data)
			}
		}
		if err := w.sendFrame(codemodewire.FrameCellOutput, cellGen, reqID, codemodewire.CellOutputPayload{
			Channel:      channel,
			Data:         data[:n],
			Continuation: continuation,
		}); err != nil {
			return err
		}
		continuation = true
		data = data[n:]
	}
	return nil
}

func (w *worker) sendFrame(typ codemodewire.FrameType, cellGen uint64, reqID string, payload any) error {
	f, err := codemodewire.NewFrame(typ, w.workerEpoch, cellGen, reqID, payload)
	if err != nil {
		return err
	}
	w.outMu.Lock()
	defer w.outMu.Unlock()
	return codemodewire.WriteFrame(w.out, f)
}

func isInterruptError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "interrupted")
}

func classifyGoError(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	switch {
	case strings.Contains(s, "stack overflow"):
		return codemodewire.ErrCodeStackOverflow
	case strings.Contains(s, "out of memory") || s == "OOM":
		return codemodewire.ErrCodeOOM
	case strings.Contains(s, "interrupted"):
		return codemodewire.ErrCodeInterrupted
	case strings.HasPrefix(s, "SyntaxError:"):
		return codemodewire.ErrCodeSyntax
	default:
		return codemodewire.ErrCodeRuntime
	}
}

func formatGoError(err error) string {
	if err == nil {
		return ""
	}
	if qErr, ok := errors.AsType[*quickjs.Error](err); ok {
		header := qErr.Error()
		if qErr.Name != "" && qErr.Message != "" {
			header = qErr.Name + ": " + qErr.Message
		}
		if qErr.Stack != "" {
			stack := qErr.Stack
			if len(stack) > codemodewire.MaxStackTraceBytes {
				stack = stack[:codemodewire.MaxStackTraceBytes]
			}
			return header + "\n" + stack
		}
		return header
	}
	return err.Error()
}
