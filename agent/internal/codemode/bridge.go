package codemode

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
)

//go:embed bootstrap.js
var embeddedBootstrapJS string

const (
	// DefaultMaxUncompressedOutputBytes caps total streamed cell_output bytes
	// accepted per cell before dropping excess output with a truncation marker (8 MiB).
	DefaultMaxUncompressedOutputBytes = 8 << 20

	// DefaultOutputTokens is the default projected output token budget for run_code.
	DefaultOutputTokens = 4_000

	// MaxCellOutputTokens is the hard ceiling for per-cell max_output_tokens so
	// callers cannot bypass output projection caps into conversation context.
	MaxCellOutputTokens = 16_000

	// DefaultTimeoutMS is the default per-cell execution timeout (5 minutes).
	DefaultTimeoutMS = 300_000

	// MaxTimeoutMS is the upper bound for per-cell execution timeout (30 minutes).
	MaxTimeoutMS = 1_800_000

	// MaxSleepMS caps a single host-backed sleep/setTimeout delay (10 minutes).
	MaxSleepMS = 600_000

	// DefaultCancelDrainTimeout bounds how long the host waits for a worker to
	// settle after cancel_cell before discarding the worker.
	DefaultCancelDrainTimeout = 500 * time.Millisecond

	// ManifestMaxChars bounds the compact L2 variable manifest footer appended
	// to run_code outputs.
	ManifestMaxChars = 500

	// maxRecordedPhases caps in-memory phase records retained per cell so
	// repeated phase() calls in a loop cannot grow host RAM unboundedly.
	maxRecordedPhases = 256

	// maxPhaseLabelBytes caps each recorded phase label in UTF-8 bytes.
	maxPhaseLabelBytes = 256
)

// CellLimits configures per-cell execution and ingress bounds. Zero fields
// fall back to Default* constants.
type CellLimits struct {
	MaxOutstandingHostCalls    int
	MaxUncompressedOutputBytes int64
	DefaultOutputTokens        int
	MaxOutputTokens            int
	DefaultTimeoutMS           int
	MaxTimeoutMS               int
	CancelDrainTimeout         time.Duration
}

func (l CellLimits) withDefaults() CellLimits {
	if l.MaxOutstandingHostCalls <= 0 {
		l.MaxOutstandingHostCalls = codemodewire.MaxOutstandingHostCalls
	}
	if l.MaxUncompressedOutputBytes <= 0 {
		l.MaxUncompressedOutputBytes = DefaultMaxUncompressedOutputBytes
	}
	if l.DefaultOutputTokens <= 0 {
		l.DefaultOutputTokens = DefaultOutputTokens
	}
	if l.MaxOutputTokens <= 0 {
		l.MaxOutputTokens = MaxCellOutputTokens
	}
	if l.DefaultTimeoutMS <= 0 {
		l.DefaultTimeoutMS = DefaultTimeoutMS
	}
	if l.MaxTimeoutMS <= 0 {
		l.MaxTimeoutMS = MaxTimeoutMS
	}
	if l.CancelDrainTimeout <= 0 {
		l.CancelDrainTimeout = DefaultCancelDrainTimeout
	}
	return l
}

// BridgeHost provides the session-side callbacks invoked by ExecuteCell.
type BridgeHost interface {
	OnPhase(phase string, timestampMS int64)
	OnLog(message, phase string)
	RetainArtifact(data []byte) (string, error)
}

// CellRequest configures one run_code cell execution over an acquired WorkerLease.
type CellRequest struct {
	CellID          string
	OuterCallID     string
	CellGen         uint64
	Code            string
	TimeoutMS       int
	MaxOutputTokens int
	OutputLimit     schema.ToolOutputLimit

	Lease     *WorkerLease
	Host      BridgeHost
	Workspace *WorkspaceStore
	Limits    CellLimits
	Clock     clock.Clock
}

// CellResult carries the projected output, structured execution evidence,
// workspace checkpoint generation, and worker disposition produced by
// ExecuteCell.
type CellResult struct {
	OK                    bool
	Status                string // "completed" | "error" | "timeout" | "canceled"
	Output                string
	FullOutput            string
	ErrorCode             string
	ErrorMessage          string
	WorkspaceGenID        string
	WorkspaceManifest     string
	DurationMS            int64
	DiscardWorker         bool
	OutputCappedAtIngress bool
	Truncated             bool
	TruncatedBy           tool.TruncationReason
	RetentionFailed       bool
	RetainedArtifactRef   string
	Evidence              schema.CodeCallEvidence
}

// BuildInitOptions constructs cold-worker InitOptions containing the embedded
// bootstrap JS and, when store holds an active head, its workspace snapshot
// and streaming blob restoration closure.
func BuildInitOptions(store *WorkspaceStore) (InitOptions, error) {
	opts := InitOptions{
		Payload: codemodewire.InitPayload{
			BootstrapJS: embeddedBootstrapJS,
		},
	}
	if store == nil {
		return opts, nil
	}
	genID, snap, err := store.ActiveHead()
	if err != nil {
		return InitOptions{}, err
	}
	if genID == "" || len(snap) == 0 {
		return opts, nil
	}
	refs := extractSnapshotBlobRefs(snap)
	opts.Payload.WorkspaceSnapshot = snap
	if len(refs) == 0 {
		return opts, nil
	}
	ids := make([]string, len(refs))
	for i, ref := range refs {
		ids[i] = ref.ID
	}
	opts.Payload.BlobIDs = ids
	opts.StreamBlobs = func(ctx context.Context, writeFrame func(codemodewire.Frame) error, epoch uint64) error {
		for _, ref := range refs {
			if ctx != nil && ctx.Err() != nil {
				return ctx.Err()
			}
			data, err := store.ReadBlob(ref.ID)
			if err != nil {
				return err
			}
			total := len(data)
			seq := 0
			for offset := 0; offset < total || seq == 0; {
				if ctx != nil && ctx.Err() != nil {
					return ctx.Err()
				}
				end := min(offset+codemodewire.MaxBlobChunkBytes, total)
				chunk := data[offset:end]
				offset = end
				frame, err := codemodewire.NewFrame(codemodewire.FrameBlobChunk, epoch, 0, "", codemodewire.BlobChunkPayload{
					BlobID:     ref.ID,
					Kind:       ref.Kind,
					Seq:        seq,
					DataBase64: base64.StdEncoding.EncodeToString(chunk),
					TotalBytes: total,
					EOF:        offset >= total,
				})
				if err != nil {
					return err
				}
				if err := writeFrame(frame); err != nil {
					return err
				}
				seq++
			}
		}
		return nil
	}
	return opts, nil
}

type blobRestoreRef struct {
	ID   string
	Kind string
}

func extractSnapshotBlobRefs(snap []byte) []blobRestoreRef {
	var env struct {
		Blobs []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"blobs"`
	}
	if json.Unmarshal(snap, &env) != nil || len(env.Blobs) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(env.Blobs))
	refs := make([]blobRestoreRef, 0, len(env.Blobs))
	for _, b := range env.Blobs {
		if b.ID == "" || seen[b.ID] {
			continue
		}
		kind := b.Kind
		if kind == "" {
			kind = "string"
		}
		seen[b.ID] = true
		refs = append(refs, blobRestoreRef{ID: b.ID, Kind: kind})
	}
	return refs
}

// rewriteSnapshotBlobIDs replaces worker-local blob IDs in the structured-clone
// snapshot with daemon-computed SHA-256 hashes while preserving all unrelated
// JSON keys and values verbatim (so unpaired UTF-16 surrogate escapes like
// \ud83d emitted by QuickJS are never decoded into U+FFFD).
func rewriteSnapshotBlobIDs(snap []byte, idToHash map[string]string) ([]byte, error) {
	if len(idToHash) == 0 {
		return snap, nil
	}
	if !json.Valid(snap) {
		return nil, errors.New("decode snapshot for blob hash rewrite: invalid JSON")
	}
	allPlainASCII := true
	for id := range idToHash {
		for i := range len(id) {
			c := id[i]
			if c < 0x20 || c >= 0x7f || c == '"' || c == '\\' {
				allPlainASCII = false
				break
			}
		}
		if !allPlainASCII {
			break
		}
	}
	out, err := rewriteRawJSONValue(snap, idToHash, false, true, allPlainASCII)
	if err != nil {
		return nil, fmt.Errorf("decode snapshot for blob hash rewrite: %w", err)
	}
	return out, nil
}

type rawJSONPair struct {
	rawKey []byte
	rawVal []byte
}

func containsAnyBlobID(raw []byte, idToHash map[string]string) bool {
	for id := range idToHash {
		if bytes.Contains(raw, []byte(id)) {
			return true
		}
	}
	return false
}

func rewriteRawJSONValue(raw []byte, idToHash map[string]string, inBlobsArray, isRoot, allPlainASCII bool) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return raw, nil
	}
	if allPlainASCII && !containsAnyBlobID(trimmed, idToHash) {
		return trimmed, nil
	}
	switch trimmed[0] {
	case '[':
		elems, err := splitRawJSONArray(trimmed)
		if err != nil {
			return nil, err
		}
		var b bytes.Buffer
		b.WriteByte('[')
		for i, elem := range elems {
			if i > 0 {
				b.WriteByte(',')
			}
			rewritten, err := rewriteRawJSONValue(elem, idToHash, inBlobsArray, false, allPlainASCII)
			if err != nil {
				return nil, err
			}
			b.Write(rewritten)
		}
		b.WriteByte(']')
		return b.Bytes(), nil

	case '{':
		pairs, err := splitRawJSONObject(trimmed)
		if err != nil {
			return nil, err
		}
		isBlobRef := false
		if !inBlobsArray {
			for _, p := range pairs {
				if bytes.Equal(p.rawKey, []byte(`"$t"`)) && bytes.Equal(bytes.TrimSpace(p.rawVal), []byte(`"blob"`)) {
					isBlobRef = true
					break
				}
			}
		}
		var b bytes.Buffer
		b.WriteByte('{')
		for i, p := range pairs {
			if i > 0 {
				b.WriteByte(',')
			}
			b.Write(p.rawKey)
			b.WriteByte(':')
			val := bytes.TrimSpace(p.rawVal)
			replaceID := (inBlobsArray && bytes.Equal(p.rawKey, []byte(`"id"`))) ||
				(isBlobRef && (bytes.Equal(p.rawKey, []byte(`"blob_id"`)) || bytes.Equal(p.rawKey, []byte(`"id"`))))
			if replaceID && len(val) > 0 && val[0] == '"' {
				var id string
				if json.Unmarshal(val, &id) == nil {
					if hash, mapped := idToHash[id]; mapped {
						enc, err := json.Marshal(hash)
						if err != nil {
							return nil, err
						}
						b.Write(enc)
						continue
					}
				}
			}
			childInBlobs := isRoot && bytes.Equal(p.rawKey, []byte(`"blobs"`))
			rewritten, err := rewriteRawJSONValue(val, idToHash, childInBlobs, false, allPlainASCII)
			if err != nil {
				return nil, err
			}
			b.Write(rewritten)
		}
		b.WriteByte('}')
		return b.Bytes(), nil

	default:
		return trimmed, nil
	}
}

func skipJSONWS(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func skipJSONString(b []byte, i int) (int, error) {
	if i >= len(b) || b[i] != '"' {
		return 0, errors.New("expected JSON string")
	}
	i++
	for i < len(b) {
		switch b[i] {
		case '\\':
			i += 2
		case '"':
			return i + 1, nil
		default:
			i++
		}
	}
	return 0, errors.New("unterminated JSON string")
}

func skipJSONValue(b []byte, i int) (int, error) {
	i = skipJSONWS(b, i)
	if i >= len(b) {
		return 0, errors.New("unexpected end of JSON")
	}
	switch b[i] {
	case '"':
		return skipJSONString(b, i)
	case '{', '[':
		depth := 0
		for i < len(b) {
			switch b[i] {
			case '"':
				next, err := skipJSONString(b, i)
				if err != nil {
					return 0, err
				}
				i = next
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, nil
				}
			}
			i++
		}
		return 0, errors.New("unterminated JSON composite")
	default:
		for i < len(b) {
			switch b[i] {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				return i, nil
			}
			i++
		}
		return i, nil
	}
}

func splitRawJSONArray(b []byte) ([][]byte, error) {
	if len(b) < 2 || b[0] != '[' || b[len(b)-1] != ']' {
		return nil, errors.New("invalid JSON array")
	}
	i := skipJSONWS(b, 1)
	if i < len(b) && b[i] == ']' {
		return nil, nil
	}
	var out [][]byte
	for i < len(b) {
		start := i
		end, err := skipJSONValue(b, start)
		if err != nil {
			return nil, err
		}
		out = append(out, b[start:end])
		i = skipJSONWS(b, end)
		if i >= len(b) {
			return nil, errors.New("unterminated JSON array")
		}
		if b[i] == ']' {
			return out, nil
		}
		if b[i] != ',' {
			return nil, errors.New("expected ',' in JSON array")
		}
		i = skipJSONWS(b, i+1)
	}
	return nil, errors.New("unterminated JSON array")
}

func splitRawJSONObject(b []byte) ([]rawJSONPair, error) {
	if len(b) < 2 || b[0] != '{' || b[len(b)-1] != '}' {
		return nil, errors.New("invalid JSON object")
	}
	i := skipJSONWS(b, 1)
	if i < len(b) && b[i] == '}' {
		return nil, nil
	}
	var out []rawJSONPair
	for i < len(b) {
		keyStart := i
		keyEnd, err := skipJSONString(b, keyStart)
		if err != nil {
			return nil, err
		}
		i = skipJSONWS(b, keyEnd)
		if i >= len(b) || b[i] != ':' {
			return nil, errors.New("expected ':' in JSON object")
		}
		valStart := skipJSONWS(b, i+1)
		valEnd, err := skipJSONValue(b, valStart)
		if err != nil {
			return nil, err
		}
		out = append(out, rawJSONPair{
			rawKey: b[keyStart:keyEnd],
			rawVal: b[valStart:valEnd],
		})
		i = skipJSONWS(b, valEnd)
		if i >= len(b) {
			return nil, errors.New("unterminated JSON object")
		}
		if b[i] == '}' {
			return out, nil
		}
		if b[i] != ',' {
			return nil, errors.New("expected ',' in JSON object")
		}
		i = skipJSONWS(b, i+1)
	}
	return nil, errors.New("unterminated JSON object")
}

type frameRead struct {
	frame codemodewire.Frame
	err   error
}

type hostReply struct {
	reqID   string
	payload codemodewire.HostResponsePayload
}

type blobUploadResult struct {
	hash    string
	bytes   int64
	created bool
	err     error
}

type inboundBlobStream struct {
	pw      *io.PipeWriter
	done    chan blobUploadResult
	nextSeq int
	closed  bool
}

// ExecuteCell runs one JavaScript cell on req.Lease, multiplexing streamed
// output, blob uploads, and host calls (`phase`, `log`, `sleep`), then stages
// the resulting workspace generation and projects the output within budget.
func ExecuteCell(outerTurnCtx context.Context, req CellRequest) CellResult {
	if outerTurnCtx == nil {
		outerTurnCtx = context.Background()
	}
	clk := req.Clock
	if clk == nil {
		clk = clock.Real()
	}
	limits := req.Limits.withDefaults()
	startTime := clk.Now()

	res := CellResult{
		Evidence: schema.CodeCallEvidence{
			OuterCallID: req.OuterCallID,
			CellID:      req.CellID,
		},
	}
	failCell := func(code, msg string, discard bool) CellResult {
		res.Status = "error"
		res.DiscardWorker = discard
		res.ErrorCode = code
		res.ErrorMessage = msg
		res.Output = msg
		res.FullOutput = msg
		res.Evidence.Status = res.Status
		return res
	}
	if req.Lease == nil || req.Host == nil {
		return failCell("unavailable", "code worker lease or bridge host unavailable", false)
	}

	timeoutMS := req.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = limits.DefaultTimeoutMS
	}
	timeoutMS = min(timeoutMS, limits.MaxTimeoutMS)

	maxOutputTokens := req.MaxOutputTokens
	if maxOutputTokens <= 0 {
		maxOutputTokens = limits.DefaultOutputTokens
	}
	maxOutputTokens = min(maxOutputTokens, limits.MaxOutputTokens)

	cellGen := req.CellGen
	if cellGen == 0 {
		cellGen = 1
	}
	epoch := req.Lease.WorkerEpoch()
	evalReqID := fmt.Sprintf("cell_%d_%d", epoch, cellGen)

	cellCtx, cellCancel := context.WithCancel(outerTurnCtx)

	evalFrame, err := codemodewire.NewFrame(codemodewire.FrameEvalCell, epoch, cellGen, evalReqID, codemodewire.EvalCellPayload{
		Code: req.Code,
	})
	if err != nil {
		cellCancel()
		return failCell("protocol_error", err.Error(), false)
	}
	if err := req.Lease.WriteFrame(evalFrame); err != nil {
		cellCancel()
		return failCell(classifyLeaseError(err), err.Error(), true)
	}

	cellTimer := clk.NewTimer(time.Duration(timeoutMS) * time.Millisecond)
	var timedOutFlag atomic.Bool
	timerStop := make(chan struct{})
	timerDone := make(chan struct{})
	go func() {
		defer close(timerDone)
		select {
		case <-cellTimer.C():
			timedOutFlag.Store(true)
			cellCancel()
		case <-timerStop:
		}
	}()

	frameCh := make(chan frameRead, 32)
	stopRead := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			f, readErr := req.Lease.ReadFrame()
			if readErr != nil {
				select {
				case frameCh <- frameRead{err: readErr}:
				case <-stopRead:
				}
				return
			}
			select {
			case frameCh <- frameRead{frame: f}:
			case <-stopRead:
				return
			}
			if f.Type == codemodewire.FrameCellDone && f.WorkerEpoch == epoch && f.CellGen == cellGen {
				return
			}
		}
	}()

	replyCh := make(chan hostReply, limits.MaxOutstandingHostCalls+8)
	loopDone := make(chan struct{})
	var hostCallWG sync.WaitGroup
	var blobWG sync.WaitGroup

	var stateMu sync.Mutex
	phaseRing := make([]schema.CodePhaseRecord, 0, maxRecordedPhases)
	phaseHead := 0
	omittedPhases := 0
	recordPhase := func(phase string, tsMS int64) {
		rec := schema.CodePhaseRecord{
			Phase:       clampPhaseLabel(phase),
			TimestampMS: tsMS,
		}
		stateMu.Lock()
		if len(phaseRing) < maxRecordedPhases {
			phaseRing = append(phaseRing, rec)
		} else {
			phaseRing[phaseHead] = rec
			phaseHead = (phaseHead + 1) % maxRecordedPhases
			omittedPhases++
		}
		stateMu.Unlock()
	}
	snapshotPhases := func() ([]schema.CodePhaseRecord, int) {
		stateMu.Lock()
		defer stateMu.Unlock()
		if len(phaseRing) == 0 {
			return nil, omittedPhases
		}
		out := make([]schema.CodePhaseRecord, 0, len(phaseRing))
		if phaseHead == 0 {
			out = append(out, phaseRing...)
		} else {
			out = append(out, phaseRing[phaseHead:]...)
			out = append(out, phaseRing[:phaseHead]...)
		}
		return out, omittedPhases
	}
	inFlightLabels := make(map[string]string)
	trackInFlight := func(reqID, label string) func() {
		stateMu.Lock()
		inFlightLabels[reqID] = label
		stateMu.Unlock()
		return func() {
			stateMu.Lock()
			delete(inFlightLabels, reqID)
			stateMu.Unlock()
		}
	}
	snapshotInFlightLabels := func() []string {
		stateMu.Lock()
		defer stateMu.Unlock()
		out := make([]string, 0, len(inFlightLabels))
		for _, label := range inFlightLabels {
			out = append(out, label)
		}
		return out
	}

	var outputBuf strings.Builder
	var outputBytes int64
	var outputCapped bool
	var inFlight int

	blobStreams := make(map[string]*inboundBlobStream)
	completedBlobs := make(map[string]string) // workerBlobID -> daemon SHA-256 hex
	var newlyPublishedBlobs []string
	var totalBlobBytes int64
	var blobUploadErr error

	closeAllBlobStreams := func(abortErr error) {
		for _, bs := range blobStreams {
			if !bs.closed {
				bs.closed = true
				_ = bs.pw.CloseWithError(abortErr)
			}
		}
		blobWG.Wait()
		// Drain any upload goroutines that finished publishing before abort so
		// orphaned blobs from aborted cells are still cleaned up.
		for _, bs := range blobStreams {
			select {
			case upload := <-bs.done:
				if upload.err == nil && upload.created && upload.hash != "" {
					newlyPublishedBlobs = append(newlyPublishedBlobs, upload.hash)
				}
			default:
			}
		}
	}

	sendReply := func(reqID string, payload codemodewire.HostResponsePayload) {
		select {
		case replyCh <- hostReply{reqID: reqID, payload: payload}:
		case <-cellCtx.Done():
		case <-loopDone:
		}
	}

	writeHostResponse := func(rep hostReply) error {
		frame, err := codemodewire.NewFrame(codemodewire.FrameHostResponse, epoch, cellGen, rep.reqID, rep.payload)
		if err != nil {
			return err
		}
		err = req.Lease.WriteFrame(frame)
		if errors.Is(err, codemodewire.ErrFrameTooLarge) {
			fallback := codemodewire.HostResponsePayload{
				OK: false,
				Error: &codemodewire.HostError{
					Name:    "ToolError",
					Code:    "response_too_large",
					Message: fmt.Sprintf("host response exceeded wire frame limit (%d bytes)", codemodewire.MaxFrameBytes),
				},
			}
			frame, err = codemodewire.NewFrame(codemodewire.FrameHostResponse, epoch, cellGen, rep.reqID, fallback)
			if err != nil {
				return err
			}
			return req.Lease.WriteFrame(frame)
		}
		return err
	}

	handleBlobChunk := func(ch codemodewire.BlobChunkPayload) {
		if blobUploadErr != nil || req.Workspace == nil {
			return
		}
		if ch.BlobID == "" {
			blobUploadErr = errors.New("codemode: empty blob_id in blob_chunk")
			return
		}
		raw, err := base64.StdEncoding.DecodeString(ch.DataBase64)
		if err != nil {
			blobUploadErr = fmt.Errorf("decode blob %q chunk %d: %w", ch.BlobID, ch.Seq, err)
			return
		}
		totalBlobBytes += int64(len(raw))
		if totalBlobBytes > MaxBlobBytes {
			blobUploadErr = ErrBlobQuotaExceeded
			return
		}
		bs, ok := blobStreams[ch.BlobID]
		if !ok {
			if ch.Seq != 0 {
				blobUploadErr = fmt.Errorf("out-of-order blob %q chunk seq %d", ch.BlobID, ch.Seq)
				return
			}
			pr, pw := io.Pipe()
			done := make(chan blobUploadResult, 1)
			bs = &inboundBlobStream{pw: pw, done: done}
			blobStreams[ch.BlobID] = bs
			blobWG.Go(func() {
				hash, written, created, putErr := req.Workspace.putBlobStreamTracked(pr, MaxBlobBytes)
				_ = pr.Close()
				done <- blobUploadResult{hash: hash, bytes: written, created: created, err: putErr}
			})
		}
		if ch.Seq != bs.nextSeq {
			blobUploadErr = fmt.Errorf("out-of-order blob %q chunk seq %d want %d", ch.BlobID, ch.Seq, bs.nextSeq)
			return
		}
		bs.nextSeq++
		if len(raw) > 0 {
			if _, err := bs.pw.Write(raw); err != nil {
				blobUploadErr = err
				return
			}
		}
		if ch.EOF {
			bs.closed = true
			_ = bs.pw.Close()
			upload := <-bs.done
			if upload.err != nil {
				blobUploadErr = upload.err
				return
			}
			completedBlobs[ch.BlobID] = upload.hash
			if upload.created {
				newlyPublishedBlobs = append(newlyPublishedBlobs, upload.hash)
			}
		}
	}

	dispatchHostCall := func(frame codemodewire.Frame) {
		var hc codemodewire.HostCallPayload
		if err := codemodewire.DecodePayload(frame, &hc); err != nil {
			_ = writeHostResponse(hostReply{
				reqID: frame.ReqID,
				payload: codemodewire.HostResponsePayload{
					OK:    false,
					Error: &codemodewire.HostError{Name: "HostError", Code: "bad_request", Message: err.Error()},
				},
			})
			return
		}

		// Synchronous, non-blocking metadata/control methods execute immediately
		// without consuming an in-flight goroutine slot.
		switch hc.Method {
		case "phase":
			var args struct {
				Phase string `json:"phase"`
			}
			_ = json.Unmarshal(hc.Args, &args)
			tsMS := clk.Now().UnixMilli()
			recordPhase(args.Phase, tsMS)
			req.Host.OnPhase(args.Phase, tsMS)
			_ = writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(map[string]any{"phase": args.Phase})})
			return
		case "log":
			var args struct {
				Message string `json:"message"`
				Phase   string `json:"phase"`
			}
			_ = json.Unmarshal(hc.Args, &args)
			req.Host.OnLog(args.Message, args.Phase)
			_ = writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(true)})
			return
		}

		// Enforce max_outstanding_host_calls BEFORE spawning any async goroutine.
		if inFlight >= limits.MaxOutstandingHostCalls {
			_ = writeHostResponse(hostReply{
				reqID:   frame.ReqID,
				payload: limitErrorResponse("max_outstanding_host_calls", fmt.Sprintf("max outstanding host calls (%d) exceeded", limits.MaxOutstandingHostCalls)),
			})
			return
		}

		switch hc.Method {
		case "sleep":
			var args struct {
				MS float64 `json:"ms"`
			}
			if err := json.Unmarshal(hc.Args, &args); err != nil {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: toolErrorResponse("sleep", "validation", err.Error()),
				})
				return
			}
			if math.IsNaN(args.MS) || math.IsInf(args.MS, 0) || args.MS < 0 || args.MS > MaxSleepMS {
				_ = writeHostResponse(hostReply{
					reqID:   frame.ReqID,
					payload: toolErrorResponse("sleep", "validation", fmt.Sprintf("sleep ms must be between 0 and %d", MaxSleepMS)),
				})
				return
			}
			delayMS := int64(args.MS)
			if delayMS == 0 {
				_ = writeHostResponse(hostReply{reqID: frame.ReqID, payload: okJSONResponse(map[string]any{"slept_ms": 0})})
				return
			}
			inFlight++
			hostCallWG.Go(func() {
				untrack := trackInFlight(frame.ReqID, "sleep")
				defer untrack()
				t := clk.NewTimer(time.Duration(delayMS) * time.Millisecond)
				defer t.Stop()
				select {
				case <-t.C():
					sendReply(frame.ReqID, okJSONResponse(map[string]any{"slept_ms": delayMS}))
				case <-cellCtx.Done():
					sendReply(frame.ReqID, toolErrorResponse("sleep", "canceled", cellCtx.Err().Error()))
				}
			})

		default:
			_ = writeHostResponse(hostReply{
				reqID: frame.ReqID,
				payload: codemodewire.HostResponsePayload{
					OK:    false,
					Error: &codemodewire.HostError{Name: "HostError", Code: "unknown_method", Message: fmt.Sprintf("unknown host method %q", hc.Method)},
				},
			})
		}
	}

	var (
		donePayload   codemodewire.CellDonePayload
		gotCellDone   bool
		pipeErr       error
		timedOut      bool
		outerCanceled bool
	)

loop:
	for {
		select {
		case fr := <-frameCh:
			if fr.err != nil {
				pipeErr = fr.err
				break loop
			}
			f := fr.frame
			if f.WorkerEpoch != epoch || f.CellGen != cellGen {
				continue
			}
			switch f.Type {
			case codemodewire.FrameCellOutput:
				var out codemodewire.CellOutputPayload
				if codemodewire.DecodePayload(f, &out) == nil {
					appendBoundedOutput(&outputBuf, &outputBytes, &outputCapped, limits.MaxUncompressedOutputBytes, out.Data, out.Continuation)
				}
			case codemodewire.FrameBlobChunk:
				var ch codemodewire.BlobChunkPayload
				if err := codemodewire.DecodePayload(f, &ch); err != nil {
					blobUploadErr = err
				} else {
					handleBlobChunk(ch)
				}
			case codemodewire.FrameHostCall:
				dispatchHostCall(f)
			case codemodewire.FrameCellDone:
				if err := codemodewire.DecodePayload(f, &donePayload); err != nil {
					pipeErr = err
				} else {
					gotCellDone = true
				}
				break loop
			}

		case rep := <-replyCh:
			if inFlight > 0 {
				inFlight--
			}
			if err := writeHostResponse(rep); err != nil {
				switch {
				case timedOutFlag.Load():
					timedOut = true
				case outerTurnCtx.Err() != nil:
					outerCanceled = true
				default:
					pipeErr = err
				}
				break loop
			}

		case <-cellCtx.Done():
			if timedOutFlag.Load() {
				timedOut = true
			} else {
				outerCanceled = true
			}
			break loop
		}
	}

	// Settlement fence: immediately cancel all in-flight host calls and close
	// the loop signal so host-call goroutines cannot block on replyCh.
	cancelledInFlight := snapshotInFlightLabels()
	close(loopDone)
	close(timerStop)
	cellTimer.Stop()
	cellCancel()
	<-timerDone

	// If the worker has not yet sent cell_done (timeout or cancel), send
	// cancel_cell and drain up to CancelDrainTimeout; discard the worker on
	// any timeout/cancel so partial mutations to pre-existing workspace keys
	// can never leak into a later cell.
	discardWorker := timedOut || outerCanceled
	var cancelWriteDone chan struct{}
	if !gotCellDone && pipeErr == nil {
		reason := "canceled"
		if timedOut {
			reason = "timeout"
		}
		if cancelFrame, err := codemodewire.NewFrame(codemodewire.FrameCancelCell, epoch, cellGen, evalReqID, codemodewire.CancelCellPayload{Reason: reason}); err == nil {
			cancelWriteDone = make(chan struct{})
			go func() {
				defer close(cancelWriteDone)
				_ = req.Lease.WriteFrame(cancelFrame)
			}()
		}
		drainTimer := clk.NewTimer(limits.CancelDrainTimeout)
	drain:
		for {
			select {
			case fr := <-frameCh:
				if fr.err != nil {
					discardWorker = true
					break drain
				}
				if fr.frame.Type == codemodewire.FrameCellDone && fr.frame.WorkerEpoch == epoch && fr.frame.CellGen == cellGen {
					_ = codemodewire.DecodePayload(fr.frame, &donePayload)
					gotCellDone = true
					break drain
				}
			case <-drainTimer.C():
				discardWorker = true
				break drain
			}
		}
		drainTimer.Stop()
	}

	// Stop accepting frames from the reader goroutine before discarding so a
	// full frameCh can never deadlock the reader during teardown.
	close(stopRead)

	if pipeErr != nil || req.Lease.RSSKilled() || !gotCellDone {
		discardWorker = true
	}

	// Unblock reader goroutine (stdout) and any blocked cancel_cell write (stdin)
	// by discarding the worker before joining.
	if discardWorker {
		req.Lease.Discard()
	}

	// Join every goroutine before returning.
	if cancelWriteDone != nil {
		<-cancelWriteDone
	}
	closeAllBlobStreams(context.Canceled)
	hostCallWG.Wait()
	<-readerDone

	durMS := max(clk.Now().Sub(startTime).Milliseconds(), 0)
	res.DurationMS = durMS
	res.DiscardWorker = discardWorker
	res.OutputCappedAtIngress = outputCapped

	res.Evidence.Phases, res.Evidence.OmittedCalls = snapshotPhases()

	switch {
	case timedOut:
		res.OK = false
		res.Status = "timeout"
		res.ErrorCode = "timeout"
		res.ErrorMessage = fmt.Sprintf("code cell timed out after %d ms", timeoutMS)
	case outerCanceled:
		res.OK = false
		res.Status = "canceled"
		res.ErrorCode = "canceled"
		if err := outerTurnCtx.Err(); err != nil {
			res.ErrorMessage = err.Error()
		} else {
			res.ErrorMessage = "code cell canceled"
		}
	case pipeErr != nil:
		res.OK = false
		res.Status = "error"
		res.ErrorCode = classifyLeaseError(pipeErr)
		res.ErrorMessage = pipeErr.Error()
		if stderrTail := strings.TrimSpace(req.Lease.StderrTail()); stderrTail != "" {
			res.ErrorMessage += "\nworker stderr:\n" + stderrTail
		}
	case !donePayload.OK:
		res.OK = false
		res.Status = "error"
		res.ErrorCode = donePayload.ErrorCode
		if res.ErrorCode == "" {
			res.ErrorCode = codemodewire.ErrCodeRuntime
		}
		res.ErrorMessage = donePayload.Error
		if res.ErrorMessage == "" {
			res.ErrorMessage = "code cell failed"
		}
	default:
		res.OK = true
		res.Status = "completed"
	}

	if !res.OK {
		res.ErrorMessage = FormatCellError(CellErrorContext{
			Code:              req.Code,
			ErrorCode:         res.ErrorCode,
			ErrorMessage:      res.ErrorMessage,
			TimeoutMS:         timeoutMS,
			CancelledInFlight: cancelledInFlight,
		})
	}

	// Stage immutable workspace generation on clean success.
	var checkpointWarning string
	if res.OK && req.Workspace != nil && len(donePayload.WorkspaceSnapshot) > 0 {
		if blobUploadErr != nil {
			checkpointWarning = fmt.Sprintf("[workspace checkpoint skipped: %v]", blobUploadErr)
		} else {
			var hashes []string
			missingBlob := false
			for _, workerID := range donePayload.BlobIDs {
				hash, ok := completedBlobs[workerID]
				if !ok {
					missingBlob = true
					checkpointWarning = fmt.Sprintf("[workspace checkpoint skipped: missing uploaded blob %q]", workerID)
					break
				}
				hashes = append(hashes, hash)
			}
			if !missingBlob {
				rewritten, err := rewriteSnapshotBlobIDs(donePayload.WorkspaceSnapshot, completedBlobs)
				if err != nil {
					checkpointWarning = fmt.Sprintf("[workspace checkpoint skipped: %v]", err)
				} else if genID, err := req.Workspace.StageGeneration(rewritten, hashes); err != nil {
					checkpointWarning = fmt.Sprintf("[workspace checkpoint skipped: %v]", err)
				} else {
					res.WorkspaceGenID = genID
				}
			}
		}
	} else if donePayload.CheckpointError != "" {
		checkpointWarning = fmt.Sprintf("[workspace checkpoint skipped: %s]", donePayload.CheckpointError)
	}
	if res.WorkspaceGenID == "" && req.Workspace != nil && len(newlyPublishedBlobs) > 0 {
		req.Workspace.cleanupUnstagedBlobs(newlyPublishedBlobs)
	}

	rawOutput, wasCapped := buildRawCellOutput(outputBuf.String(), donePayload, res, outputCapped, checkpointWarning, limits.MaxUncompressedOutputBytes)
	res.OutputCappedAtIngress = wasCapped
	res.FullOutput = rawOutput

	manifestText := FormatWorkspaceManifest(donePayload.Manifest, ManifestMaxChars)
	res.WorkspaceManifest = manifestText

	maxChars := maxOutputTokens * 4
	if req.OutputLimit.MaxChars > 0 && req.OutputLimit.MaxChars < maxChars {
		maxChars = req.OutputLimit.MaxChars
	}
	projected, retainedRef, retentionFailed, truncatedBy := projectCellOutput(rawOutput, maxChars, req.OutputLimit, manifestText, req.Host.RetainArtifact)
	res.RetainedArtifactRef = retainedRef
	res.RetentionFailed = retentionFailed
	res.Truncated = truncatedBy != "" || wasCapped
	if truncatedBy != "" {
		res.TruncatedBy = truncatedBy
	} else if wasCapped {
		res.TruncatedBy = tool.TruncatedByChars
	}
	res.Output = projected

	res.Evidence.DurationMS = durMS
	res.Evidence.Status = res.Status
	res.Evidence.WorkspaceGenID = res.WorkspaceGenID
	res.Evidence.WorkspaceManifest = manifestText
	return res
}

func clampPhaseLabel(phase string) string {
	cut := runetrim.Cut(phase, maxPhaseLabelBytes)
	if len(cut) < len(phase) {
		return strings.Clone(cut)
	}
	return cut
}

func appendBoundedOutput(buf *strings.Builder, current *int64, capped *bool, maxBytes int64, chunk string, continuation bool) {
	if len(chunk) == 0 {
		return
	}
	if buf.Len() > 0 && !continuation {
		if *current+1 <= maxBytes {
			buf.WriteByte('\n')
			*current++
		} else {
			*capped = true
			return
		}
	}
	if *current >= maxBytes {
		*capped = true
		return
	}
	rem := maxBytes - *current
	if int64(len(chunk)) <= rem {
		buf.WriteString(chunk)
		*current += int64(len(chunk))
		return
	}
	trimmed := runetrim.Cut(chunk, int(rem))
	buf.WriteString(trimmed)
	*current += int64(len(trimmed))
	*capped = true
}

const ingressCapMarker = "[cell output capped at 8 MiB ingress limit; excess output dropped]"

func buildRawCellOutput(streamed string, done codemodewire.CellDonePayload, res CellResult, capped bool, checkpointWarning string, maxBytes int64) (string, bool) {
	var tailParts []string
	if res.OK {
		if len(done.Result) > 0 {
			tailParts = append(tailParts, string(done.Result))
		} else if done.ResultText != "" && done.ResultText != "undefined" {
			tailParts = append(tailParts, done.ResultText)
		}
	} else if res.ErrorMessage != "" {
		tailParts = append(tailParts, res.ErrorMessage)
	}
	if checkpointWarning != "" {
		tailParts = append(tailParts, checkpointWarning)
	}

	parts := make([]string, 0, 2+len(tailParts))
	if streamed != "" {
		parts = append(parts, streamed)
	}
	if capped {
		parts = append(parts, ingressCapMarker)
	}
	parts = append(parts, tailParts...)

	totalLen := 0
	for i, p := range parts {
		if i > 0 {
			totalLen++
		}
		totalLen += len(p)
	}
	if maxBytes > 0 && int64(totalLen) > maxBytes {
		trailerParts := make([]string, 0, 1+len(tailParts))
		trailerParts = append(trailerParts, ingressCapMarker)
		trailerParts = append(trailerParts, tailParts...)
		trailerStr := strings.Join(trailerParts, "\n")
		if streamed == "" {
			return runetrim.Cut(trailerStr, int(maxBytes)), true
		}
		trailer := "\n" + trailerStr
		if len(trailer) >= int(maxBytes) {
			return runetrim.Cut(trailerStr, int(maxBytes)), true
		}
		bodyBudget := int(maxBytes) - len(trailer)
		return runetrim.Cut(streamed, bodyBudget) + trailer, true
	}
	return strings.Join(parts, "\n"), capped
}

func appendManifestFooter(body, footer string) string {
	if footer == "" {
		return body
	}
	if body != "" && !strings.HasSuffix(body, "\n") {
		return body + "\n" + footer
	}
	return body + footer
}

func projectCellOutput(raw string, maxChars int, outLimit schema.ToolOutputLimit, manifestText string, retain func([]byte) (string, error)) (projected, artifactRef string, retentionFailed bool, truncatedBy tool.TruncationReason) {
	if maxChars <= 0 {
		maxChars = DefaultOutputTokens * 4
	}

	footer := ""
	bodyLimit := maxChars
	if manifestText != "" {
		sepLen := 0
		if raw != "" && !strings.HasSuffix(raw, "\n") {
			sepLen = 1
		}
		if len(raw)+sepLen+len(manifestText) <= maxChars {
			footer = manifestText
			bodyLimit = maxChars - sepLen - len(footer)
		} else if maxChars > len(manifestText)+160 {
			footer = manifestText
			bodyLimit = maxChars - 1 - len(footer)
		}
	}

	needsLineLimit := outLimit.MaxLines > 0 && strings.Count(raw, "\n")+1 > outLimit.MaxLines
	needsCharLimit := len(raw) > bodyLimit
	if !needsCharLimit && !needsLineLimit {
		return appendManifestFooter(raw, footer), "", false, ""
	}

	var retentionNote string
	var compactNotice string
	if retain != nil {
		ref, err := retain([]byte(raw))
		if err != nil {
			retentionFailed = true
			retentionNote = fmt.Sprintf("[retention_failed: %v]", err)
			compactNotice = "[truncated; retention_failed]"
		} else if ref != "" {
			artifactRef = ref
			retentionNote = fmt.Sprintf("[full output retained: %s]", ref)
			compactNotice = fmt.Sprintf("[truncated; %s]", ref)
		}
	}
	if compactNotice == "" {
		compactNotice = "[truncated]"
	}

	noteReserve := 0
	if retentionNote != "" {
		noteReserve = len(retentionNote) + 1
	}

	source := raw
	reason := tool.TruncatedByChars
	if needsLineLimit {
		cut, lineReason := tool.ApplyOutputLimit(raw, schema.ToolOutputLimit{
			MaxLines: outLimit.MaxLines,
			Strategy: outLimit.Strategy,
		})
		if lineReason != "" {
			source = cut
			reason = lineReason
		}
		if len(source)+noteReserve <= bodyLimit {
			body := source
			if retentionNote != "" {
				if body != "" && !strings.HasSuffix(body, "\n") {
					body += "\n"
				}
				body += retentionNote
			}
			return appendManifestFooter(body, footer), artifactRef, retentionFailed, reason
		}
		// Line-limited output still exceeds byte budget; fall through to
		// byte-bounded projection on the line-limited text.
		reason = tool.TruncatedByChars
	}

	if outLimit.Strategy != "" && outLimit.Strategy != schema.TruncHeadTail {
		// Reserve space for both the retention notice and tool.ApplyOutputLimit's
		// truncation marker (~80 bytes) so the assembled output fits <= bodyLimit.
		const strategyMarkerSlack = 80
		applyChars := bodyLimit - noteReserve - strategyMarkerSlack
		if applyChars >= 24 {
			cut, stratReason := tool.ApplyOutputLimit(source, schema.ToolOutputLimit{
				MaxChars: applyChars,
				MaxLines: outLimit.MaxLines,
				Strategy: outLimit.Strategy,
			})
			if stratReason != "" {
				reason = stratReason
			}
			maxCutBytes := max(bodyLimit-noteReserve, 0)
			if len(cut) > maxCutBytes {
				if outLimit.Strategy == schema.TruncTail {
					cut = runetrim.TrimLeadingPartialString(cut[len(cut)-maxCutBytes:])
				} else {
					cut = runetrim.Cut(cut, maxCutBytes)
				}
			}
			body := cut
			if retentionNote != "" {
				if body != "" && !strings.HasSuffix(body, "\n") {
					body += "\n"
				}
				body += retentionNote
			}
			return appendManifestFooter(body, footer), artifactRef, retentionFailed, reason
		}
	}

	// Reserve exact space for the omission marker and retention note so the
	// projected string never exceeds bodyLimit (and total <= maxChars).
	var maxMarker string
	switch outLimit.Strategy {
	case schema.TruncTail:
		maxMarker = fmt.Sprintf("... [%d bytes omitted] ...\n", len(source))
	case schema.TruncHead, schema.TruncHeadCount:
		maxMarker = fmt.Sprintf("\n... [%d bytes omitted] ...", len(source))
	default:
		maxMarker = fmt.Sprintf("\n... [%d bytes omitted] ...\n", len(source))
	}
	overhead := len(maxMarker) + noteReserve
	previewBudget := bodyLimit - overhead
	if previewBudget < 24 || len(source) <= previewBudget {
		if len(source)+noteReserve <= bodyLimit {
			body := source
			if retentionNote != "" {
				if body != "" && !strings.HasSuffix(body, "\n") {
					body += "\n"
				}
				body += retentionNote
			}
			return appendManifestFooter(body, footer), artifactRef, retentionFailed, reason
		}
		if len(compactNotice) >= bodyLimit {
			return appendManifestFooter(runetrim.Cut(compactNotice, bodyLimit), footer), artifactRef, retentionFailed, reason
		}
		headBudget := bodyLimit - len(compactNotice) - 1
		if headBudget <= 0 {
			return appendManifestFooter(compactNotice, footer), artifactRef, retentionFailed, reason
		}
		var preview string
		if outLimit.Strategy == schema.TruncTail {
			preview = runetrim.TrimLeadingPartialString(source[len(source)-min(headBudget, len(source)):])
		} else {
			preview = runetrim.Cut(source, headBudget)
		}
		if preview == "" {
			return appendManifestFooter(compactNotice, footer), artifactRef, retentionFailed, reason
		}
		if outLimit.Strategy == schema.TruncTail {
			return appendManifestFooter(compactNotice+"\n"+preview, footer), artifactRef, retentionFailed, reason
		}
		return appendManifestFooter(preview+"\n"+compactNotice, footer), artifactRef, retentionFailed, reason
	}

	var b strings.Builder
	switch outLimit.Strategy {
	case schema.TruncTail:
		tailStart := max(len(source)-previewBudget, 0)
		tail := runetrim.TrimLeadingPartialString(source[tailStart:])
		omitted := max(len(source)-len(tail), 0)
		fmt.Fprintf(&b, "... [%d bytes omitted] ...\n", omitted)
		if retentionNote != "" {
			b.WriteString(retentionNote)
			b.WriteByte('\n')
		}
		b.WriteString(tail)
	case schema.TruncHead, schema.TruncHeadCount:
		head := runetrim.Cut(source, previewBudget)
		omitted := max(len(source)-len(head), 0)
		b.WriteString(head)
		fmt.Fprintf(&b, "\n... [%d bytes omitted] ...", omitted)
		if retentionNote != "" {
			b.WriteByte('\n')
			b.WriteString(retentionNote)
		}
	default:
		headLen := (previewBudget * 6) / 10
		tailLen := previewBudget - headLen
		head := runetrim.Cut(source, headLen)
		tailStart := max(len(source)-tailLen, len(head))
		tail := runetrim.TrimLeadingPartialString(source[tailStart:])
		omitted := max(len(source)-len(tail)-len(head), 0)
		b.WriteString(head)
		fmt.Fprintf(&b, "\n... [%d bytes omitted] ...\n", omitted)
		if retentionNote != "" {
			b.WriteString(retentionNote)
			b.WriteByte('\n')
		}
		b.WriteString(tail)
	}
	return appendManifestFooter(b.String(), footer), artifactRef, retentionFailed, reason
}

// FormatWorkspaceManifest renders a compact L2 variable manifest footer capped
// at maxChars, marking functions/closures/promises as live-only.
func FormatWorkspaceManifest(entries []codemodewire.ManifestEntry, maxChars int) string {
	if len(entries) == 0 {
		return ""
	}
	if maxChars <= 0 {
		maxChars = ManifestMaxChars
	}
	var b strings.Builder
	b.WriteString("[workspace] ")
	for i, e := range entries {
		var item string
		if e.LiveOnly {
			item = fmt.Sprintf("%s:%s(live-only)", e.Name, e.Type)
		} else if e.Preview != "" {
			prev := e.Preview
			if len(prev) > 40 {
				prev = runetrim.Cut(prev, 40) + "..."
			}
			item = fmt.Sprintf("%s:%s=%s", e.Name, e.Type, prev)
		} else {
			item = fmt.Sprintf("%s:%s", e.Name, e.Type)
		}
		sep := ""
		if i > 0 {
			sep = ", "
		}
		if b.Len()+len(sep)+len(item) > maxChars-16 {
			fmt.Fprintf(&b, ", +%d more", len(entries)-i)
			break
		}
		b.WriteString(sep)
		b.WriteString(item)
	}
	return b.String()
}

func okJSONResponse(val any) codemodewire.HostResponsePayload {
	raw, err := json.Marshal(val)
	if err != nil {
		return codemodewire.HostResponsePayload{
			OK:    false,
			Error: &codemodewire.HostError{Name: "HostError", Code: "marshal_error", Message: err.Error()},
		}
	}
	return codemodewire.HostResponsePayload{OK: true, Result: raw}
}

func toolErrorResponse(toolName, code, msg string) codemodewire.HostResponsePayload {
	if code == "" {
		code = "tool_error"
	}
	env := map[string]any{
		"__evener_tool_error__": true,
		"tool":                  toolName,
	}
	raw, _ := json.Marshal(env)
	return codemodewire.HostResponsePayload{
		OK: false,
		Error: &codemodewire.HostError{
			Name:              "ToolError",
			Code:              code,
			Message:           msg,
			StructuredContent: raw,
		},
	}
}

func limitErrorResponse(code, msg string) codemodewire.HostResponsePayload {
	return codemodewire.HostResponsePayload{
		OK: false,
		Error: &codemodewire.HostError{
			Name:    "LimitError",
			Code:    code,
			Message: msg,
		},
	}
}

func classifyLeaseError(err error) string {
	switch {
	case errors.Is(err, ErrWorkerRSSExceeded):
		return "rss_exceeded"
	case errors.Is(err, codemodewire.ErrFrameTooLarge):
		return "frame_too_large"
	case errors.Is(err, ErrDaemonRestartRequired):
		return "daemon_restart_required"
	default:
		return "worker_error"
	}
}
