package codemodewire

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/internal/linecap"
)

const (
	// ProtocolVersion is the NDJSON-RPC wire protocol version verified during init.
	ProtocolVersion = 1

	// MaxFrameBytes bounds every single NDJSON-RPC line in both directions (4 MiB).
	MaxFrameBytes = 4 << 20

	// MaxCheckpointGraphBytes bounds inline structured-clone snapshot JSON (2 MiB).
	MaxCheckpointGraphBytes = 2 << 20

	// MaxCheckpointNodes bounds total visited graph nodes during serialization/restoration.
	MaxCheckpointNodes = 100_000

	// BlobSpillThreshold is the UTF-8/byte size above which strings and Uint8Arrays
	// spill through blob_chunk frames instead of embedding inline (256 KiB).
	BlobSpillThreshold = 256 << 10

	// MaxBlobChunkBytes bounds the raw payload size per blob_chunk frame (256 KiB).
	MaxBlobChunkBytes = 256 << 10

	// MaxTotalBlobBytes bounds aggregate spilled blob bytes streamed in one restore/save (64 MiB).
	MaxTotalBlobBytes = 64 << 20

	// MaxStackTraceBytes bounds QuickJS stack trace text in formatted cell errors.
	MaxStackTraceBytes = 4096

	// MaxOutstandingHostCalls bounds concurrent in-flight host_call RPCs per cell.
	MaxOutstandingHostCalls = 32
)

// FrameType identifies the kind of NDJSON-RPC message on the worker pipe.
type FrameType string

const (
	FrameInit         FrameType = "init"
	FrameReady        FrameType = "ready"
	FrameEvalCell     FrameType = "eval_cell"
	FrameHostCall     FrameType = "host_call"
	FrameHostResponse FrameType = "host_response"
	FrameCellOutput   FrameType = "cell_output"
	FrameBlobChunk    FrameType = "blob_chunk"
	FrameCancelCell   FrameType = "cancel_cell"
	FrameCellDone     FrameType = "cell_done"
	FrameShutdown     FrameType = "shutdown"
)

// Structured error codes carried on ReadyPayload and CellDonePayload.
const (
	ErrCodeProtocolMismatch = "protocol_mismatch"
	ErrCodeBuildMismatch    = "build_mismatch"
	ErrCodeRestoreFailed    = "restore_failed"
	ErrCodeSyntax           = "syntax_error"
	ErrCodeRuntime          = "runtime_error"
	ErrCodeStackOverflow    = "stack_overflow"
	ErrCodeOOM              = "oom"
	ErrCodeInterrupted      = "interrupted"
	ErrCodeUnsettledPromise = "unsettled_promise"
	ErrCodeCheckpointLimit  = "checkpoint_limit"
)

// MethodFS is the host_call method carrying one confined Node fs operation
// from a run_code cell (ops: readFile, writeFile, appendFile, readdir, stat,
// lstat, exists, mkdir, rm, unlink, rename, realpath, cwd).
const MethodFS = "fs"

// FSClass maps a MethodFS operation onto the canonical tool class its
// admission and scheduling ride on. ok is false for an unknown operation; an
// ok op with an empty class ("cwd") needs no tool admission.
func FSClass(op string) (class string, ok bool) {
	switch op {
	case "readFile", "stat", "lstat", "exists", "realpath":
		return "read_file", true
	case "readdir":
		return "list_dir", true
	case "writeFile", "appendFile", "mkdir", "rm", "unlink", "rename":
		return "write_file", true
	case "cwd":
		return "", true
	}
	return "", false
}

// ErrFrameTooLarge is returned when an inbound NDJSON frame exceeds MaxFrameBytes.
var ErrFrameTooLarge = errors.New("codemodewire: frame exceeds max byte limit")

// Frame is the multiplexed NDJSON-RPC envelope exchanged between host and worker.
type Frame struct {
	Type        FrameType       `json:"type"`
	WorkerEpoch uint64          `json:"worker_epoch,omitempty"`
	CellGen     uint64          `json:"cell_gen,omitempty"`
	ReqID       string          `json:"req_id,omitempty"`
	Payload     json.RawMessage `json:"payload,omitempty"`
}

// InitPayload is sent by the host as the mandatory first frame on a new worker.
type InitPayload struct {
	ProtocolVersion           int             `json:"protocol_version"`
	BuildID                   string          `json:"build_id"`
	BootstrapJS               string          `json:"bootstrap_js,omitempty"`
	WorkspaceSnapshot         json.RawMessage `json:"workspace_snapshot,omitempty"`
	BlobIDs                   []string        `json:"blob_ids,omitempty"`
	MemoryLimitBytes          uint64          `json:"memory_limit_bytes,omitempty"`
	CheckpointGraphLimitBytes int             `json:"checkpoint_graph_limit_bytes,omitempty"`
	CheckpointNodeLimit       int             `json:"checkpoint_node_limit,omitempty"`
	BlobSpillThresholdBytes   int             `json:"blob_spill_threshold_bytes,omitempty"`
	MaxTotalBlobBytes         int             `json:"max_total_blob_bytes,omitempty"`
}

// ManifestEntry describes one top-level workspace binding in the L2 variable manifest.
type ManifestEntry struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	LiveOnly bool   `json:"live_only,omitempty"`
	Preview  string `json:"preview,omitempty"`
}

// ReadyPayload is returned by the worker in response to init.
type ReadyPayload struct {
	OK              bool            `json:"ok"`
	ProtocolVersion int             `json:"protocol_version"`
	BuildID         string          `json:"build_id"`
	ErrorCode       string          `json:"error_code,omitempty"`
	Error           string          `json:"error,omitempty"`
	Manifest        []ManifestEntry `json:"manifest,omitempty"`
}

// EvalCellPayload asks the worker to execute one async JS cell.
type EvalCellPayload struct {
	Code         string `json:"code"`
	SkipSnapshot bool   `json:"skip_snapshot,omitempty"`
}

// HostCallPayload is emitted by the worker when JS invokes a host capability.
type HostCallPayload struct {
	Method string          `json:"method"`
	Args   json.RawMessage `json:"args,omitempty"`
}

// FSCallPayload is the args of a MethodFS host call. Mode is a pointer so an
// explicit zero mode is distinguishable from an omitted mode.
type FSCallPayload struct {
	Op        string  `json:"op"`
	Path      string  `json:"path"`
	NewPath   string  `json:"new_path,omitempty"`
	Data      string  `json:"data,omitempty"`
	DataB64   string  `json:"data_base64,omitempty"`
	Encoding  string  `json:"encoding,omitempty"`
	Flag      string  `json:"flag,omitempty"`
	Mode      *uint32 `json:"mode,omitempty"`
	Recursive bool    `json:"recursive,omitempty"`
	Force     bool    `json:"force,omitempty"`
}

// HostError carries structured error metadata from host back to JS Promises.
type HostError struct {
	Name              string          `json:"name,omitempty"`
	Code              string          `json:"code,omitempty"`
	Message           string          `json:"message,omitempty"`
	StructuredContent json.RawMessage `json:"structured_content,omitempty"`
}

// HostResponsePayload delivers the settled result of a host_call back to the worker.
type HostResponsePayload struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *HostError      `json:"error,omitempty"`
}

// CellOutputPayload streams text/log output produced while evaluating a cell.
// Continuation is true for chunks 1..N of a single chunked emission so the host
// concatenates them verbatim instead of inserting an inter-emission newline.
type CellOutputPayload struct {
	Channel      string `json:"channel"`
	Data         string `json:"data"`
	Continuation bool   `json:"continuation,omitempty"`
}

// BlobChunkPayload streams spilled string or Uint8Array bytes between host and worker.
type BlobChunkPayload struct {
	BlobID     string `json:"blob_id"`
	Kind       string `json:"kind"`
	Seq        int    `json:"seq"`
	DataBase64 string `json:"data_base64"`
	TotalBytes int    `json:"total_bytes,omitempty"`
	EOF        bool   `json:"eof,omitempty"`
}

// CancelCellPayload asks the worker to interrupt an active cell via VM.Interrupt().
type CancelCellPayload struct {
	Reason string `json:"reason,omitempty"`
}

// CellDonePayload marks completion of an eval_cell request.
type CellDonePayload struct {
	OK                bool            `json:"ok"`
	Result            json.RawMessage `json:"result,omitempty"`
	ResultText        string          `json:"result_text,omitempty"`
	ErrorCode         string          `json:"error_code,omitempty"`
	Error             string          `json:"error,omitempty"`
	WorkspaceSnapshot json.RawMessage `json:"workspace_snapshot,omitempty"`
	BlobIDs           []string        `json:"blob_ids,omitempty"`
	Manifest          []ManifestEntry `json:"manifest,omitempty"`
	CheckpointError   string          `json:"checkpoint_error,omitempty"`
}

// ShutdownPayload requests clean termination of the worker process.
type ShutdownPayload struct {
	Reason string `json:"reason,omitempty"`
}

// BuildIdentity returns a deterministic build identity for the init handshake.
// When versionLong represents an unstamped dev or dirty build and exePath is
// statable, it appends the binary's size and modification timestamp so an
// in-place rebuild is detected cleanly.
func BuildIdentity(versionLong, exePath string) string {
	base := strings.TrimSpace(versionLong)
	if base == "" {
		base = "dev"
	}
	isDevOrDirty := strings.HasPrefix(base, "dev") || strings.Contains(base, "-dirty")
	if !isDevOrDirty || exePath == "" {
		return base
	}
	target := exePath
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil && resolved != "" {
		target = resolved
	}
	info, err := os.Stat(target)
	if err != nil {
		return base
	}
	return fmt.Sprintf("%s|size=%d|mtime=%d", base, info.Size(), info.ModTime().UnixNano())
}

// MarshalNoEscapeHTML encodes v as compact JSON without Go's default HTML
// escaping of '<', '>', and '&', preventing 6x expansion on XML/HTML payloads
// sent over the bounded wire protocol or persisted in workspace snapshots.
func MarshalNoEscapeHTML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

// NewFrame encodes payload into a Frame envelope without HTML escaping.
func NewFrame(typ FrameType, epoch, cellGen uint64, reqID string, payload any) (Frame, error) {
	var raw json.RawMessage
	if payload != nil {
		b, err := MarshalNoEscapeHTML(payload)
		if err != nil {
			return Frame{}, fmt.Errorf("marshal %s payload: %w", typ, err)
		}
		raw = b
	}
	return Frame{
		Type:        typ,
		WorkerEpoch: epoch,
		CellGen:     cellGen,
		ReqID:       reqID,
		Payload:     raw,
	}, nil
}

// DecodePayload unmarshals a frame's JSON payload into dst.
func DecodePayload(f Frame, dst any) error {
	if len(f.Payload) == 0 {
		return nil
	}
	if err := json.Unmarshal(f.Payload, dst); err != nil {
		return fmt.Errorf("decode %s payload: %w", f.Type, err)
	}
	return nil
}

// WriteFrame marshals and writes one NDJSON frame terminated by '\n' without
// HTML escaping. Frames larger than MaxFrameBytes are refused before writing.
func WriteFrame(w io.Writer, f Frame) error {
	b, err := MarshalNoEscapeHTML(f)
	if err != nil {
		return fmt.Errorf("marshal frame %s: %w", f.Type, err)
	}
	if len(b)+1 > MaxFrameBytes {
		return fmt.Errorf("%w: %d > %d", ErrFrameTooLarge, len(b)+1, MaxFrameBytes)
	}
	b = append(b, '\n')
	_, err = w.Write(b)
	return err
}

// FrameReader reads newline-delimited JSON frames with a strict per-line byte bound
// enforced before buffering past the limit.
type FrameReader struct {
	br       *bufio.Reader
	maxBytes int
}

// NewFrameReader constructs a bounded NDJSON reader.
func NewFrameReader(r io.Reader, maxBytes int) *FrameReader {
	if maxBytes <= 0 {
		maxBytes = MaxFrameBytes
	}
	bufSize := max(min(maxBytes, 64<<10), 4096)
	return &FrameReader{
		br:       bufio.NewReaderSize(r, bufSize),
		maxBytes: maxBytes,
	}
}

// ReadFrame reads and decodes the next non-empty NDJSON frame.
func (r *FrameReader) ReadFrame() (Frame, error) {
	for {
		line, _, consumed, err := linecap.ReadLine(context.Background(), r.br, r.maxBytes)
		if errors.Is(err, linecap.ErrTooLong) || (err == nil && consumed > int64(r.maxBytes)) {
			return Frame{}, fmt.Errorf("%w: exceeds %d bytes", ErrFrameTooLarge, r.maxBytes)
		}
		if err != nil {
			return Frame{}, err
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var f Frame
		if err := json.Unmarshal(line, &f); err != nil {
			return Frame{}, fmt.Errorf("decode frame: %w", err)
		}
		return f, nil
	}
}
